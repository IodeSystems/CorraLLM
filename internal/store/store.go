// Package store is corrallm's embedded SQLite persistence. A proxy is mostly
// stateless, so this is deliberately thin: an activity log (P1) and a place for
// persisted metric rollups (P8). Live metrics live in an in-memory ring, not
// here. modernc.org/sqlite is pure-Go (no CGO) so the binary cross-compiles.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// schema is applied idempotently on Open. Migrations stay inline until the
// schema is large enough to warrant golang-migrate.
const schema = `
CREATE TABLE IF NOT EXISTS activity (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    ts                INTEGER NOT NULL,          -- unix millis
    served            TEXT    NOT NULL,          -- the model that ANSWERED (the winning candidate)
    requested         TEXT    NOT NULL DEFAULT '', -- what the caller ASKED for: a lane, an alias, or the model
    placement         TEXT    NOT NULL DEFAULT '', -- WHICH placement served it (box + cmd); '' predates the column
    key               TEXT    NOT NULL DEFAULT '', -- caller identity
    source_ip         TEXT    NOT NULL DEFAULT '', -- client IP (via middleware.RealIP / X-Forwarded-For)
    path              TEXT    NOT NULL,          -- request path
    status            INTEGER NOT NULL,          -- HTTP status
    dwell_ms          INTEGER NOT NULL DEFAULT 0, -- time in request
    prompt_tokens     INTEGER NOT NULL DEFAULT 0, -- metered prompt tokens (P6)
    completion_tokens INTEGER NOT NULL DEFAULT 0, -- metered completion tokens (P6)
    cost_usd          REAL    NOT NULL DEFAULT 0, -- resolved request cost in $ (P6)
    queued_ms         INTEGER NOT NULL DEFAULT 0, -- time spent queued before admit/reject (P8-beyond)
    load_ms           INTEGER NOT NULL DEFAULT 0, -- time waiting for a backend to become resident (cold spawn + health)
    audio_bytes       INTEGER NOT NULL DEFAULT 0, -- metered audio request bytes, STT/TTS (P9c)
    error             TEXT    NOT NULL DEFAULT '', -- proxy/backpressure error reason, if any (P10a)
    ttfb_ms           INTEGER NOT NULL DEFAULT 0, -- time to first response byte (P10b)
    cached_tokens     INTEGER NOT NULL DEFAULT 0, -- backend-reported cached prompt tokens
    prompt_per_sec    REAL    NOT NULL DEFAULT 0, -- backend-reported prompt-processing speed (tp/s)
    predicted_per_sec REAL    NOT NULL DEFAULT 0, -- backend-reported generation speed (tg/s)
    retry_after_ms    INTEGER NOT NULL DEFAULT 0, -- the Retry-After we PROMISED this caller on a 429 (P15)
    ticket            TEXT    NOT NULL DEFAULT ''  -- one caller's attempt, across every rejection it took (P28)
);
CREATE INDEX IF NOT EXISTS idx_activity_ts ON activity(ts);
-- Captured request/response payloads (P10b), one row per activity row that has
-- one. A SIDE TABLE because they are ~120 KB a request: as columns on activity
-- they pushed every column after them into overflow pages, and every rollup
-- read the payloads to reach a number. Measured on box1, 2026-10-10: a 7-day
-- sum(cached_tokens) took 1.08 s with the payloads inline, 0.066 s without.
CREATE TABLE IF NOT EXISTS activity_payload (
    activity_id INTEGER PRIMARY KEY, -- activity.id
    req_body    TEXT NOT NULL DEFAULT '',
    resp_body   TEXT NOT NULL DEFAULT ''
);
-- Per-key access, COVERING the rollup behind the Keys page.
--
-- Two things it serves. Correlating a promise with the caller's next request
-- ("did they come back, and when") is a per-key lookup by time, which the
-- ts-only index cannot serve — that is the (key, ts) prefix. The trailing
-- columns are what make the ROLLUP index-only, and that is not a micro
-- optimisation: a row of this table is enormous (req_body/resp_body carry
-- captured payloads, ~85 KB per row over a 30-day retention, gigabytes in
-- total). With (key, ts) alone SQLite walks the index in key order and then
-- fetches every row from the heap for the sums, so aggregating 65k rows reads
-- through a 5.5 GB table: 2.0s measured, against 0.04s once the index covers it.
--
-- On a database with ONE connection (see Open) that difference is not confined
-- to the page that asked: the rollup held the single connection for its whole
-- duration, so every activity insert on the response path queued behind a
-- dashboard refresh that runs every 30 seconds.
--
-- Costs ~3 MB and one index to maintain per insert. It REPLACES
-- idx_activity_key_ts, whose (key, ts) it contains as a prefix; the migration
-- below drops that one so inserts do not pay for both.
CREATE INDEX IF NOT EXISTS idx_activity_key_rollup
    ON activity(key, ts, cost_usd, dwell_ms, prompt_tokens, completion_tokens, cached_tokens);

-- Periodic snapshots of instantaneous per-lane admission load (P8-beyond), so
-- queue depth is visible even before requests resolve. Sparse: only non-idle
-- lanes are sampled. ("grp" — "group" is reserved.)
-- bench_results: one row per (run, model). Published by llm-bench at the end of
-- a run, NOT derived from serving traffic.
--
-- Persisted, unlike capability verdicts (which live in memory because a verdict
-- describes what a backend does RIGHT NOW and a stale one would assert something
-- nobody rechecked). A completed run is the opposite: a historical fact about a
-- measurement that happened at a point in time, and losing the set on restart
-- would mean re-benching every model just to compare them again.
CREATE TABLE IF NOT EXISTS bench_results (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id            TEXT    NOT NULL,
  model             TEXT    NOT NULL,
  at                INTEGER NOT NULL,
  classes           TEXT    NOT NULL DEFAULT '',
  stages            INTEGER NOT NULL DEFAULT 0,
  stages_passed     INTEGER NOT NULL DEFAULT 0,
  prompt_tokens     INTEGER NOT NULL DEFAULT 0,
  cached_tokens     INTEGER NOT NULL DEFAULT 0,
  completion_tokens INTEGER NOT NULL DEFAULT 0,
  wall_ms           INTEGER NOT NULL DEFAULT 0,
  tok_per_sec       REAL    NOT NULL DEFAULT 0,
  footprint_mib     INTEGER NOT NULL DEFAULT 0,
  UNIQUE(run_id, model)
);
CREATE INDEX IF NOT EXISTS bench_results_model_at ON bench_results(model, at DESC);

-- bench_probe_results: one row per (run, model, probe, run_mode) — the detail
-- bench_results throws away.
--
-- bench_results aggregates every probe a model ran into a single pass rate,
-- which is only meaningful if the probes are comparable. They are not: a probe
-- the model cannot serve is SKIPPED, not failed, so an STT model runs its four
-- audio probes, passes them, and scores 100% while a chat model running twenty
-- mixed probes scores 90% — and the table ranks the STT model above it. The
-- capability column is what makes the two comparable again (compare chat to
-- chat), and the per-probe rows are what let the console answer "which probe,
-- and how did it do" instead of just showing an aggregate.
--
-- Skipped probes are recorded, not omitted. "This model ran no chat probes
-- because it has no chat capability" and "this model has no chat results yet"
-- look identical when the rows simply aren't there, and that ambiguity is the
-- thing that made the aggregate misleading in the first place.
-- An ARM is (toolset, tool_format, run_mode): the same probe against the same
-- model, varied deliberately. Every one of those belongs in the key. Keying on
-- run_mode alone averaged the arms of an A/B into a single record — destroying
-- the comparison the arms existed to make.
CREATE TABLE IF NOT EXISTS bench_probe_results (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id        TEXT    NOT NULL,
  model         TEXT    NOT NULL,
  at            INTEGER NOT NULL,
  probe         TEXT    NOT NULL,          -- task name, e.g. "capability-stt"
  class         TEXT    NOT NULL DEFAULT '', -- coding | tooluse | adversarial | capability
  capability    TEXT    NOT NULL DEFAULT '', -- serving surface the probe needs: chat | audio.stt | ...
  run_mode      TEXT    NOT NULL DEFAULT '', -- "" | cold | warm
  toolset       TEXT    NOT NULL DEFAULT '', -- A/B arm: tool surface offered
  tool_format   TEXT    NOT NULL DEFAULT '', -- A/B arm: tool-result encoding (json | toon | tight | …)
  -- repeat: 0-based index of which re-run of the SAME arm this is (--runs N,
  -- and any pass an agent retried). Part of the identity, because two repeats
  -- are two independent samples — folding them summed their stages and checks
  -- and produced rows reporting an exact multiple of the probe's real size.
  repeat        INTEGER NOT NULL DEFAULT 0,
  stages        INTEGER NOT NULL DEFAULT 0,
  stages_passed INTEGER NOT NULL DEFAULT 0,
  checks_passed INTEGER NOT NULL DEFAULT 0,
  checks_total  INTEGER NOT NULL DEFAULT 0,
  pass          INTEGER NOT NULL DEFAULT 0, -- every stage passed
  wall_ms       INTEGER NOT NULL DEFAULT 0,
  new_prompt_tokens INTEGER NOT NULL DEFAULT 0, -- prompt actually evaluated; the comparable token cost
  completion_tokens INTEGER NOT NULL DEFAULT 0,
  skipped       INTEGER NOT NULL DEFAULT 0,
  skip_reason   TEXT    NOT NULL DEFAULT '',
  note          TEXT    NOT NULL DEFAULT '', -- first failing check, or combo error
  UNIQUE(run_id, model, probe, run_mode, toolset, tool_format, repeat)
);
CREATE INDEX IF NOT EXISTS bench_probe_results_model_at ON bench_probe_results(model, at DESC);
CREATE INDEX IF NOT EXISTS bench_probe_results_run ON bench_probe_results(run_id, model);

-- bench_probe_stages / bench_probe_checks: the evidence behind a probe's score.
--
-- "This probe scored 1/3" does not say WHY, and the why already exists — it is
-- in out/<ts>/runs.jsonl on the bench host and nowhere else. These two tables
-- carry the small, structured part of it (which check failed, and what the
-- stage cost) so a post-mortem survives out/ being deleted. The bulky replay —
-- transcripts and tool-call journals — stays on disk and is served from
-- bench_runs.out_dir, because duplicating it into SQLite would grow the DB by
-- the size of every conversation ever benched to serve a rare read.
CREATE TABLE IF NOT EXISTS bench_probe_stages (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id         TEXT    NOT NULL,
  model          TEXT    NOT NULL,
  probe          TEXT    NOT NULL,
  run_mode       TEXT    NOT NULL DEFAULT '',
  toolset        TEXT    NOT NULL DEFAULT '',
  tool_format    TEXT    NOT NULL DEFAULT '',
  stage          INTEGER NOT NULL,
  prompt         TEXT    NOT NULL DEFAULT '',
  pass           INTEGER NOT NULL DEFAULT 0,
  limit_breached INTEGER NOT NULL DEFAULT 0,
  note           TEXT    NOT NULL DEFAULT '',
  turns          INTEGER NOT NULL DEFAULT 0,
  tool_calls     INTEGER NOT NULL DEFAULT 0,
  -- new_prompt_tokens, not prompt_tokens: the cached prefix is sent every turn
  -- and evaluated once, so summing the prompt charges the tool schema per turn
  -- and made a ~12% gap look like 2.2x.
  new_prompt_tokens   INTEGER NOT NULL DEFAULT 0,
  completion_tokens   INTEGER NOT NULL DEFAULT 0,
  invalid_arg_retries INTEGER NOT NULL DEFAULT 0,
  json_errors         INTEGER NOT NULL DEFAULT 0,
  repeated_calls      INTEGER NOT NULL DEFAULT 0,
  bait_calls          INTEGER NOT NULL DEFAULT 0,
  broken_intermediates INTEGER NOT NULL DEFAULT 0,
  compactions    INTEGER NOT NULL DEFAULT 0,
  tok_per_sec    REAL    NOT NULL DEFAULT 0,
  wall_ms        INTEGER NOT NULL DEFAULT 0,
  -- queued_ms/exec_ms split wall_ms into waiting and working. Without them the
  -- dashboard can only show wall time, which on a shared box is dominated by
  -- whatever else was queued and moves with the neighbours rather than the model.
  queued_ms      INTEGER NOT NULL DEFAULT 0,
  exec_ms        INTEGER NOT NULL DEFAULT 0,
  UNIQUE(run_id, model, probe, run_mode, toolset, tool_format, stage)
);
CREATE INDEX IF NOT EXISTS bench_probe_stages_probe
  ON bench_probe_stages(run_id, model, probe);

CREATE TABLE IF NOT EXISTS bench_probe_checks (
  id       INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id   TEXT    NOT NULL,
  model    TEXT    NOT NULL,
  probe    TEXT    NOT NULL,
  run_mode TEXT    NOT NULL DEFAULT '',
  toolset  TEXT    NOT NULL DEFAULT '',
  tool_format TEXT NOT NULL DEFAULT '',
  stage    INTEGER NOT NULL,
  idx      INTEGER NOT NULL,          -- order within the stage; checks have no natural key
  kind     TEXT    NOT NULL DEFAULT '',
  descr    TEXT    NOT NULL DEFAULT '', -- ("desc" is reserved)
  pass     INTEGER NOT NULL DEFAULT 0,
  detail   TEXT    NOT NULL DEFAULT '',
  UNIQUE(run_id, model, probe, run_mode, toolset, tool_format, stage, idx)
);
CREATE INDEX IF NOT EXISTS bench_probe_checks_probe
  ON bench_probe_checks(run_id, model, probe);

-- bench_runs: where a run's artifacts landed, so the transcript/journal
-- endpoints can find them.
--
-- Recorded rather than inferred: llm-bench's --out defaults to ./out relative
-- to ITS cwd, so the path depends on how the run was launched and corrallm
-- previously learned it only by scraping "wrote out/<ts>" from the child's
-- stdout. Host is stored because a run benched elsewhere has artifacts this
-- server cannot read, and saying so beats a confusing empty transcript.
CREATE TABLE IF NOT EXISTS bench_runs (
  run_id  TEXT    PRIMARY KEY,
  out_dir TEXT    NOT NULL DEFAULT '',
  host    TEXT    NOT NULL DEFAULT '',
  at      INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS lane_samples (
    ts      INTEGER NOT NULL,   -- unix millis of the sample
    grp     TEXT    NOT NULL,   -- priority group
    active  INTEGER NOT NULL,   -- in-flight slots across backends
    waiting INTEGER NOT NULL    -- queued requests across backends
);
CREATE INDEX IF NOT EXISTS idx_lane_samples_ts ON lane_samples(ts);

-- gpu_lod: each device pool's compute utilization as the vendor tool read it
-- (P56), kept only as per-tier summaries: one row per (tier, bucket, pool),
-- updated as each sample lands. Busy time from the activity log says a request
-- was being served; this says the card was actually computing.
--
-- WHY TIERS AND NO RAW TABLE. Summarising raw 10 s samples at read time cost
-- 0.68 s for 30 days of two pools (520k rows, 2026-10-21) — on every load. The
-- tiers hold sums that merge exactly into any coarser bucket (open/close by
-- time, high/low, n and sum, and the least-squares sums for the slope), and
-- every bucket the API allows is a whole number of minutes, so the 1-minute
-- tier answers anything the raw rows could.
CREATE TABLE IF NOT EXISTS gpu_lod (
    tier_ms  INTEGER NOT NULL,   -- 60000 or 900000
    bucket   INTEGER NOT NULL,   -- unix millis, ts floored to tier_ms
    server   TEXT    NOT NULL,
    pool     TEXT    NOT NULL,
    n        INTEGER NOT NULL,
    open     REAL    NOT NULL,   -- first sample, percent
    high     REAL    NOT NULL,
    low      REAL    NOT NULL,
    close    REAL    NOT NULL,   -- last sample, percent
    sum      REAL    NOT NULL,   -- Σu
    sx       REAL    NOT NULL,   -- Σx, x = minutes from bucket start
    sxx      REAL    NOT NULL,   -- Σx²
    sxy      REAL    NOT NULL,   -- Σxu
    PRIMARY KEY (tier_ms, bucket, server, pool)
);

-- quota_counter: durable state for a counter-mode backend's falloff counters
-- (P16 durability). A header-tracked backend needs no persistence — it relearns
-- its budget from the next response's X-Ratelimit-* headers — but a
-- locally-counted daily budget (OpenRouter's 1000/day, which sends no headers)
-- would reset to zero on every restart and over-send against the provider's real
-- cap. The counter is a leaky bucket, so its whole state is (level, updatedAt):
-- on load the ledger decays the level for the elapsed downtime.
CREATE TABLE IF NOT EXISTS quota_counter (
    backend TEXT NOT NULL,          -- served model name = one key = one budget
    label   TEXT NOT NULL,          -- "1m" | "1d"
    used    REAL    NOT NULL DEFAULT 0, -- decaying fill level as of the at column
    at      INTEGER NOT NULL DEFAULT 0, -- unix millis when used was last updated
    PRIMARY KEY (backend, label)
);

-- backend_refusal: how long a backend has been refusing outright, across
-- restarts.
--
-- The ledger already counts consecutive hard failures (401/402/403) to space
-- out retries, but that count lives in memory and clears on any 2xx, so it
-- answers "how hard should I back off right now" and cannot answer "has this
-- rung been dead for a week". Every restart reset it to zero, which is why
-- cerebras-gpt-oss-120b sat on 402 Payment Required from 2026-09-01 to
-- 2026-09-06 without anything saying so.
--
-- Not derivable from the activity log. A spill writes no row naming the backend
-- it spilled PAST — one request is one row — so a rung that fails mid-ladder is
-- invisible there, and only a rung that failed as the LAST candidate leaves a
-- trace. This is the trace for the rest.
--
-- One row per refusing backend, deleted the moment it serves again: the table
-- is a list of what is currently broken, not a history of what once was.
CREATE TABLE IF NOT EXISTS backend_refusal (
    backend TEXT    NOT NULL PRIMARY KEY, -- served model name
    since   INTEGER NOT NULL DEFAULT 0,   -- unix millis of the FIRST refusal in this run
    last    INTEGER NOT NULL DEFAULT 0,   -- unix millis of the most recent one
    count   INTEGER NOT NULL DEFAULT 0,   -- how many refusals since then
    status  INTEGER NOT NULL DEFAULT 0    -- the most recent refusal's HTTP status
);

CREATE TABLE IF NOT EXISTS model_selection (
    provider    TEXT NOT NULL,          -- the provider whose directory offered it
    credential  TEXT NOT NULL,          -- WHICH account saw it; catalogues differ by key
    model       TEXT NOT NULL,          -- served name
    upstream    TEXT NOT NULL DEFAULT '', -- provider's own id, when this row is what creates the model
    lanes       TEXT NOT NULL DEFAULT '', -- JSON [{lane,order}] placement
    quality     REAL NOT NULL DEFAULT 0,  -- operator's rank, replacing the template guess
    note        TEXT NOT NULL DEFAULT '',
    at          INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (provider, credential, model)
);

-- model_selection: the models an operator chose off a provider's directory, and
-- where they put them.
--
-- Operational state, not config — same argument model_pause makes for itself —
-- and durable because a selection that did not survive a restart would take a
-- hand-chosen model out of service silently.
--
-- There is NO state column, and that is the design. This replaced
-- model_approval, which carried pending/approved/rejected and a queue of
-- questions owed to the operator. The queue was the mistake: nobody wants to be
-- asked about 413 OpenRouter models. Presence is the whole predicate — the row
-- exists and the model is selected, or it does not and it is not — so
-- "rejecting" and "changing your mind" are one operation, DELETE, and need no
-- vocabulary between them.
--
-- Keyed per (provider, credential, model) because the same upstream id can be
-- wanted on one account and not another.
--
-- lanes is JSON rather than a join table: it is a short list read whole,
-- written whole, and never queried across rows.

-- model_pause: an operator's "do not run this" order. Operational state, not
-- config: it lives here rather than in the YAML so pausing a model for an
-- afternoon does not rewrite the user's configuration file. It MUST be durable
-- though — an in-memory pause means a restart quietly reloads the very model
-- the operator was keeping off the box. Rows are deleted on unpause and when
-- resume_at passes.
--
-- The key is a PROCESS, not a name: a served model name, or "extension:<name>"
-- when an extension hosts the process. That is what gives a pause the same
-- blast radius as an unload — an extension's models are one process, so they
-- pause and resume together.
CREATE TABLE IF NOT EXISTS model_pause (
    target    TEXT    NOT NULL PRIMARY KEY, -- process key: model name | "extension:<name>"
    reason    TEXT    NOT NULL DEFAULT '',  -- free text: why it is off
    at        INTEGER NOT NULL DEFAULT 0,   -- unix millis the pause was set
    resume_at INTEGER NOT NULL DEFAULT 0    -- unix millis it lifts; 0 = indefinite
);

-- child_key: a caller key minted BY another caller key (POST /v1/keys), so
-- a client like aw4 can give each of its projects its own key and a share of
-- its own allocation. Operational state, not config: a client creating a key
-- per project must not add config revisions, and a config load or restore must
-- not delete keys that are in use. One level: a child cannot mint.
--
-- parent '' is a key an ADMIN issued by approving an access request (P62). It
-- has no parent policy to run under, so it carries its own: grp, credentials
-- (JSON list of credential scope keys it may use) and can_mint. A child ignores
-- those three and runs as its parent.
--
-- limits is a config.LimitSet as JSON, read whole and written whole.
-- expires_at: unix millis after which the key answers 401; 0 = never.
CREATE TABLE IF NOT EXISTS child_key (
    key         TEXT    NOT NULL PRIMARY KEY,
    parent      TEXT    NOT NULL,
    label       TEXT    NOT NULL DEFAULT '',
    limits      TEXT    NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL DEFAULT 0,
    updated_at  INTEGER NOT NULL DEFAULT 0,
    expires_at  INTEGER NOT NULL DEFAULT 0,
    grp         TEXT    NOT NULL DEFAULT '',
    credentials TEXT    NOT NULL DEFAULT '',
    can_mint    INTEGER NOT NULL DEFAULT 0,
    -- 1 = created but not yet allowed to spend. Runtime keys are minted
    -- DISABLED (owner, 10-26): issuing one is not the same decision as
    -- letting it run, and a key nobody has looked at should not be live.
    disabled    INTEGER NOT NULL DEFAULT 0,
    -- JSON list of config.Grant: the key's allow patterns (cred:<provider>/<name>
    -- globs, each with its own budgets). '' = every credential.
    grants      TEXT    NOT NULL DEFAULT '',
    -- P65: JSON list of selectors (what the key may see and use; '' = all)
    -- and JSON object selector → limits (what it may spend). They replace
    -- limits and credentials, which are read once and migrated.
    models      TEXT    NOT NULL DEFAULT '',
    budgets     TEXT    NOT NULL DEFAULT '',
    -- 1 = zero data retention (P86): the key's requests, and its children's,
    -- persist no content. A child cannot turn off its parent's.
    zdr         INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS child_key_parent ON child_key(parent);

-- key_grant: a one-time value add to a caller key (P62): "$10, expires in two
-- days". Spent only when the key's own hard limits refuse (an overflow pool),
-- so it never speeds up spending the recurring budget. model '' = any model.
-- key is a configured or a minted key. Kept after expiry, for the record.
CREATE TABLE IF NOT EXISTS key_grant (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    key        TEXT    NOT NULL,
    usd        REAL    NOT NULL,
    model      TEXT    NOT NULL DEFAULT '',
    spent      REAL    NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0, -- unix millis; 0 = until spent
    created_at INTEGER NOT NULL DEFAULT 0,
    note       TEXT    NOT NULL DEFAULT '',
    -- P74 S4: a provider's timed budget is spent after the renewing chunks (1)
    -- or before them (0).
    banked     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS key_grant_key ON key_grant(key);

-- access_request: an agent asking for a key or for more on the key it has
-- (P62), waiting for an admin. claim_hash is the sha256 of the secret the
-- requester got when filing: the only way to read the decision and, once, the
-- issued key. asked and granted are JSON (proxy.AccessAsk). requester_key is
-- the key that filed it, '' for a keyless request (a new key).
CREATE TABLE IF NOT EXISTS access_request (
    id            TEXT    NOT NULL PRIMARY KEY,
    claim_hash    TEXT    NOT NULL,
    status        TEXT    NOT NULL DEFAULT 'pending', -- pending | approved | denied
    requester_key TEXT    NOT NULL DEFAULT '',
    source_ip     TEXT    NOT NULL DEFAULT '',
    via           TEXT    NOT NULL DEFAULT '',     -- the accessRequests rule that admitted it
    filed_by      TEXT    NOT NULL DEFAULT '',     -- dashboard user, when filed from the dashboard
    asked         TEXT    NOT NULL DEFAULT '',
    granted       TEXT    NOT NULL DEFAULT '',
    issued_key    TEXT    NOT NULL DEFAULT '',
    delivered     INTEGER NOT NULL DEFAULT 0,      -- the issued key was handed over
    reason        TEXT    NOT NULL DEFAULT '',     -- the admin's note on approve/deny
    created_at    INTEGER NOT NULL DEFAULT 0,
    decided_at    INTEGER NOT NULL DEFAULT 0,
    decided_by    TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS access_request_status ON access_request(status, created_at);

-- warning_pref: what the operator said about one dashboard warning — hide it
-- for a while, or only raise it past a threshold. Operational state, not config:
-- it changes nothing about how a request is served, only what the Warnings panel
-- chooses to say.
--
-- The key is (kind, subject). Subject is a served model name for a warning that
-- belongs to one model (a queue clash), and '' for one that is box-wide. A
-- suppression on one model does not hide the same kind of warning on another:
-- a second model clashing is new information.
--
-- A row with both columns at their zero values says nothing and is deleted.
CREATE TABLE IF NOT EXISTS warning_pref (
    kind           TEXT    NOT NULL,
    subject        TEXT    NOT NULL DEFAULT '',
    suppress_until INTEGER NOT NULL DEFAULT 0, -- unix millis; 0 = not suppressed; -1 = forever
    threshold      REAL    NOT NULL DEFAULT 0, -- 0 = the built-in default
    PRIMARY KEY (kind, subject)
);
`

// migrations upgrade an activity table created by an earlier schema in place.
//
// Each runs once on Open, and two errors mean "already applied" rather than
// failure, because SQLite has neither ADD COLUMN IF NOT EXISTS nor DROP COLUMN
// IF EXISTS:
//
//   - "duplicate column" — an ADD whose column is already there.
//   - "no such column"  — a DROP on a database created FRESH from the current
//     schema, which never had the column to begin with. Without this a new
//     install fails to open at all, which is a worse outcome than the tidiness
//     the DROP was for.
//   - "no such table"   — the same argument one level up, for a table this list
//     migrates data OUT of and then drops. On the second open, and on every
//     fresh install, the source is already gone; that is the migration having
//     succeeded, not a failure.
var migrations = []string{
	// 2026-11-08 (P73): the capability record per remote (target, model), and
	// a note on the activity row for what corrallm changed in the request
	// (clamp lowered max_tokens, align translated a field).
	capabilitySchema,
	`ALTER TABLE activity ADD COLUMN note TEXT NOT NULL DEFAULT ''`,
	// 2026-11-08 (P74 S4): a provider's timed budget is banked (spent after the
	// renewing chunks) or not (spent before them). Existing budgets are not.
	`ALTER TABLE key_grant ADD COLUMN banked INTEGER NOT NULL DEFAULT 0`,
	// 2026-11-05: which corrallm version ran a tool build, so a hold on a
	// rolled-back commit lifts when corrallm itself changed (the failure may
	// have been corrallm's).
	`ALTER TABLE tool_build ADD COLUMN runner TEXT NOT NULL DEFAULT ''`,
	// Superseded by idx_activity_key_rollup, which starts with the same
	// (key, ts) columns and additionally covers the rollup's sums. Keeping both
	// would charge every insert twice for one access path.
	`DROP INDEX IF EXISTS idx_activity_key_ts`,
	`ALTER TABLE activity ADD COLUMN ticket TEXT NOT NULL DEFAULT ''`,
	// P62: minted keys gain expiry and, for admin-issued ones, their own policy.
	`ALTER TABLE child_key ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE child_key ADD COLUMN grp TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE child_key ADD COLUMN credentials TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE child_key ADD COLUMN can_mint INTEGER NOT NULL DEFAULT 0`,
	// DEFAULT 0 keeps every existing key working: a key minted before this
	// column existed was live the moment it was issued, and that stays true.
	`ALTER TABLE child_key ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE child_key ADD COLUMN grants TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE child_key ADD COLUMN models TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE child_key ADD COLUMN budgets TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE activity ADD COLUMN requested TEXT NOT NULL DEFAULT ''`,
	// AFTER the column, and here rather than in `schema`, because on an
	// existing database the CREATE TABLE above is a no-op: the schema block
	// runs first and the column it indexes does not exist yet. That crash-looped
	// the daemon on the production box, where every test had passed against a
	// database built fresh from the current schema.
	//
	// PARTIAL: only rejected-and-retried requests carry a ticket, so indexing
	// the empty string on every other row is write cost for an entry nothing
	// looks up.
	`CREATE INDEX IF NOT EXISTS idx_activity_ticket ON activity(ticket, ts) WHERE ticket <> ''`,
	`ALTER TABLE activity ADD COLUMN prompt_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN completion_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN cost_usd REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN queued_ms INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN audio_bytes INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN error TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE activity ADD COLUMN ttfb_ms INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN source_ip TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE activity ADD COLUMN cached_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN prompt_per_sec REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN predicted_per_sec REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE activity ADD COLUMN finish_reason TEXT NOT NULL DEFAULT ''`,
	// WHERE the request was served. A model can be placed on more than one box,
	// so `backend` — the served model name — stopped identifying where the work
	// actually happened. Two requests to one model can now differ by machine,
	// quantisation and context window, and nothing in this table could say so.
	//
	// Old rows keep '' rather than being backfilled. There is no honest value to
	// backfill WITH: the whole reason the column exists is that the placement is
	// not derivable from the model, and guessing the only placement that exists
	// today would silently mislabel history the moment a second one is added.
	`ALTER TABLE activity ADD COLUMN placement TEXT NOT NULL DEFAULT ''`,
	// And `backend` goes. It held the SERVED MODEL NAME — identical to `served`
	// on every row ever written — which identified where work happened only
	// while a model had one home. `placement` is that answer now, and keeping a
	// duplicate of `served` beside it invites reading one as the machine.
	//
	// Dropped rather than deprecated: a column nothing writes and nothing reads
	// is a question every future reader has to answer again. Data loss is nil —
	// it duplicated `served`, which stays.
	`ALTER TABLE activity DROP COLUMN backend`,
	// Cold-spawn wait, split out from dwell. A request that waited 6.7s for a
	// model to load and then answered in 375ms is not a slow model, and without
	// this column nothing downstream can tell the two apart.
	`ALTER TABLE activity ADD COLUMN load_ms INTEGER NOT NULL DEFAULT 0`,
	// The retry hint we handed a rejected caller. Until this column the promise
	// was written to the wire and forgotten: the log could say "we rejected this
	// key at 14:03" but never "…and told them to come back in 4s", so nothing
	// could check whether the estimate was honest or who was already scheduled
	// to return. Rows written before this land at 0, which reads as "no promise
	// recorded" — correct, since none was.
	`ALTER TABLE activity ADD COLUMN retry_after_ms INTEGER NOT NULL DEFAULT 0`,
	// Stage timing split. Rows written before this land at 0/0, which reads as
	// "no queueing measured" — correct for the exclusive runs that predate the
	// shared mode, since those held the lease and nothing else could queue.
	`ALTER TABLE bench_probe_stages ADD COLUMN queued_ms INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE bench_probe_stages ADD COLUMN exec_ms INTEGER NOT NULL DEFAULT 0`,
	// The provider's own model id, for a row approved off a catalogue rather
	// than out of a discovery filter. Empty means the older shape — a decision
	// ABOUT something discovery already found — and stays correct forever,
	// because for those rows the upstream id is discovery's to supply. Non-empty
	// makes the row load-bearing: it is the only record that the model should
	// exist at all, so nothing else can reconstruct what to put on the wire.
	`ALTER TABLE model_approval ADD COLUMN upstream TEXT NOT NULL DEFAULT ''`,
	// Approvals become selections. Only APPROVED rows carry over: a selection
	// means "serve this", and pending meant "nobody has said yet" while
	// rejected meant "no" — neither is a thing to serve. Both are dropped, and
	// with the gate gone there is nothing for a rejection to hold back anyway.
	//
	// The source table then goes. Keeping a three-state table nothing reads is
	// how the old vocabulary leaks back into the next person's mental model.
	`INSERT OR IGNORE INTO model_selection (provider, credential, model, upstream, lanes, quality, note, at)
	 SELECT provider, credential, model, upstream, lanes, quality, note, at
	 FROM model_approval WHERE state = 'approved'`,
	`DROP TABLE model_approval`,
	conversationSchema,
	// The hourly weather cache went with the room-heat feature; nothing reads it.
	`DROP TABLE IF EXISTS weather_hourly`,
	`CREATE INDEX IF NOT EXISTS idx_activity_conversation_ts
	   ON activity_conversation(ts, served, conversation, messages, ctx_tokens)`,
	// Thinking tokens: the part of completion_tokens the model spent reasoning
	// (streamed as reasoning_content). llama-server reports only the total, so
	// the proxy counts them (2026-10-07). -1 = not measured: every row written
	// before this, and anything the proxy could not count — distinct from a
	// measured 0 (thinking off).
	`ALTER TABLE activity ADD COLUMN reasoning_tokens INTEGER NOT NULL DEFAULT -1`,
	// The backend that turned a request away (2026-10-11). `served` keeps the
	// requested name on an unserved row, so a refusing model is never credited
	// with the request; without this column a lane's 429s named no model at all,
	// and the model that was full or paused showed none. '' = not recorded.
	`ALTER TABLE activity ADD COLUMN refused_by TEXT NOT NULL DEFAULT ''`,
	// Who measured prompt_per_sec/predicted_per_sec (2026-10-20). '' = the
	// backend's own timings (llama-server; every row before this). "provider" =
	// the upstream's timing headers (Fireworks). "proxy" = corrallm's clock,
	// which includes the network and the provider's own queue.
	`ALTER TABLE activity ADD COLUMN speed_source TEXT NOT NULL DEFAULT ''`,
	// Upstream response headers on an allowlist (provider timing, rate limits,
	// request ids), one "Name: value" per line. Captured with the payloads.
	`ALTER TABLE activity_payload ADD COLUMN resp_headers TEXT NOT NULL DEFAULT ''`,
	inflightSchema,
	// Which process wrote each in-flight marker (2026-10-20, blue-green): a
	// handoff starts the new process while the old one is still serving, and
	// the new one's startup sweep must leave the old one's markers alone.
	`ALTER TABLE activity_inflight ADD COLUMN owner_pid INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE activity_inflight ADD COLUMN owner_start TEXT NOT NULL DEFAULT ''`,
	// What each provider's own bill says next to what corrallm metered (2026-10-20).
	providerBillingSchema,
	spendTokenSchema,
	spendReconcileSchema,
	providerBillingFetchSchema,
	// The open billing-drift episode per window, so a restart or handoff does
	// not re-announce it (2026-10-21).
	billingAlertSchema,
	// EMBEDDINGS AND RERANK, BACKFILLED (2026-10-22). Both were recorded with
	// their tokens and nothing else: llama.cpp sends no timings for them, and
	// they carry no conversation. The proxy now measures prefill as tokens over
	// the backend's time to first byte; a stored row has that time as
	// ttfb - queued - load. Idempotent: only rows still at 0.
	`UPDATE activity
	   SET prompt_per_sec = MAX(prompt_tokens - cached_tokens, 0) * 1000.0 / (ttfb_ms - queued_ms - load_ms),
	       speed_source = 'proxy'
	 WHERE path IN ('/v1/embeddings', '/v1/rerank') AND status BETWEEN 200 AND 299
	   AND prompt_per_sec = 0 AND completion_tokens = 0 AND prompt_tokens > 0
	   AND ttfb_ms - queued_ms - load_ms > 0`,
	// And their context, one single-turn session per request. Only past the
	// newest such row already written, so a pruned row is not brought back.
	`INSERT OR IGNORE INTO activity_conversation (activity_id, ts, served, conversation, messages, ctx_tokens)
	 SELECT id, ts, served, 'req:' || id, 0, prompt_tokens + completion_tokens FROM activity
	 WHERE path IN ('/v1/embeddings', '/v1/rerank') AND status BETWEEN 200 AND 299 AND prompt_tokens > 0
	   AND id > (SELECT COALESCE(MAX(activity_id), 0) FROM activity_conversation WHERE conversation LIKE 'req:%')`,
	// Prompt-cache attribution (P75, 2026-11-10): new tables only, see cache.go.
	cacheSchema,
	`CREATE INDEX IF NOT EXISTS idx_activity_cache_ts ON activity_cache(ts, served, class)`,
	backendEventSchema,
	`CREATE INDEX IF NOT EXISTS idx_backend_event_ts ON backend_event(ts, model)`,
	// What slot affinity did with the turn (P75 N9, 2026-11-11), for an on/off
	// A/B. '' on every row before it, and while the model's flag is off.
	`ALTER TABLE activity_cache ADD COLUMN affinity TEXT NOT NULL DEFAULT ''`,
	// `corrallm backend restart` requests (2026-11-14): new table, see restart.go.
	backendRestartSchema,
	// Zero data retention (P86, 2026-11-23). activity.zdr = 1: the request ran
	// under ZDR, so the row holds metadata only and no activity_payload row was
	// written. child_key.zdr = 1: every request by the key (and its children)
	// runs under ZDR.
	`ALTER TABLE activity ADD COLUMN zdr INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE child_key ADD COLUMN zdr INTEGER NOT NULL DEFAULT 0`,
	// KV-admission telemetry (P89, 2026-11-26): new table only, see kv.go.
	kvSchema,
	// prev_body_bytes (2026-11-26): the previous turn's body size, for the next-turn KV estimate.
	`ALTER TABLE activity_kv ADD COLUMN prev_body_bytes INTEGER NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS idx_activity_kv_ts ON activity_kv(ts, served)`,
	// served_digest (2026-12-15): WHAT answered, beyond the model's name — the
	// spawned command (which pins the tool build) and the model files on it,
	// or a remote upstream's URL and model. An audit of a compromised
	// upstream or build traces a request to it. '' on older rows: there is
	// no honest value to backfill.
	`ALTER TABLE activity ADD COLUMN served_digest TEXT NOT NULL DEFAULT ''`,
	// upstream_id, upstream_model, streamed (2026-12-15): the reply's own
	// "id" and "model" as the upstream sent them (not what corrallm added),
	// and whether it was an event stream. GET /api/v1/generation finds a
	// request by the body id its caller received, OpenRouter's way.
	`ALTER TABLE activity ADD COLUMN upstream_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE activity ADD COLUMN upstream_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE activity ADD COLUMN streamed INTEGER NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS idx_activity_upstream_id ON activity(upstream_id, ts) WHERE upstream_id <> ''`,
}

// dropStaleProbeTables removes a bench_probe_results created before A/B arms
// were part of its identity, so the schema below can recreate it correctly.
//
// A rebuild rather than an ALTER because the fix is to the UNIQUE constraint —
// the old key was (run, model, probe, run_mode), which UPSERTs one arm of an
// A/B over another instead of storing both — and SQLite cannot alter a
// constraint in place. ADDing the columns alone would leave the broken key and
// silently keep collapsing arms.
//
// Dropping the rows is acceptable ONLY because this table has never carried a
// real run: it was added and revised in the same unreleased change, and every
// row in it is either synthetic or re-derivable by re-benching. If it ever ships
// with real history, this must become a copy-into-new-table migration instead.
func dropStaleProbeTables(ctx context.Context, db *sql.DB) error {
	var ddl string
	err := db.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type='table' AND name='bench_probe_results'`).Scan(&ddl)
	if err == sql.ErrNoRows {
		return nil // fresh database; the schema creates the current shape
	}
	if err != nil {
		return fmt.Errorf("inspect bench_probe_results: %w", err)
	}
	if strings.Contains(ddl, "toolset") {
		return nil // already the arm-aware shape
	}
	for _, t := range []string{"bench_probe_results", "bench_probe_stages", "bench_probe_checks"} {
		if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS `+t); err != nil {
			return fmt.Errorf("drop stale %s: %w", t, err)
		}
	}
	return nil
}

// dropStaleModelPause removes a model_pause created before a pause keyed on the
// PROCESS rather than the model, so the schema can recreate it with the right
// column.
//
// The first cut keyed by served model name (column `model`); an extension's
// models are one process, so a pause has to key by ProcKey — a model name, or
// "extension:<name>" — and the column is now `target`. CREATE TABLE IF NOT
// EXISTS would leave the old shape in place and every query against it would
// fail on the missing column.
//
// Dropping rows is acceptable ONLY because this table has never shipped: it was
// added and revised in the same unreleased change, and a pause is a live
// operator decision that is trivially re-made. If it ever ships, this must
// become a copy-into-new-table migration instead.
func dropStaleModelPause(ctx context.Context, db *sql.DB) error {
	var ddl string
	err := db.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type='table' AND name='model_pause'`).Scan(&ddl)
	if err == sql.ErrNoRows {
		return nil // fresh database; the schema creates the current shape
	}
	if err != nil {
		return fmt.Errorf("inspect model_pause: %w", err)
	}
	if strings.Contains(ddl, "target") {
		return nil // already the process-keyed shape
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS model_pause`); err != nil {
		return fmt.Errorf("drop stale model_pause: %w", err)
	}
	return nil
}

// addProbeResultRepeat widens bench_probe_results' identity to include the
// repeat index, PRESERVING existing rows.
//
// This is the copy-into-new-table migration dropStaleProbeTables said would be
// required "if it ever ships with real history". It has: the table now holds
// months of runs on the production box, so dropping is no longer an option, and
// SQLite still cannot alter a UNIQUE constraint in place.
//
// Existing rows land at repeat 0. That is correct for every row written by a
// single-pass run, and it is the only honest answer for rows that folded
// repeats: the per-repeat detail was summed away before it was stored and
// cannot be recovered here. Those rows keep their inflated counts and stay
// recognisable by disagreeing with their probe's stage count — which is what
// the dashboard flags — rather than being silently halved into a number nothing
// measured.
func addProbeResultRepeat(ctx context.Context, db *sql.DB) error {
	var ddl string
	err := db.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type='table' AND name='bench_probe_results'`).Scan(&ddl)
	if err == sql.ErrNoRows {
		return nil // fresh database; the schema creates the current shape
	}
	if err != nil {
		return fmt.Errorf("inspect bench_probe_results: %w", err)
	}
	if strings.Contains(ddl, "repeat") {
		return nil // already widened
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// The new table is created under a temporary name and renamed into place, so
	// a failure at any point leaves the original untouched rather than half a
	// schema. The indexes are dropped first because SQLite carries index names
	// across a rename and they would collide when the schema recreates them.
	stmts := []string{
		`DROP INDEX IF EXISTS bench_probe_results_model_at`,
		`DROP INDEX IF EXISTS bench_probe_results_run`,
		`CREATE TABLE bench_probe_results_new (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id        TEXT    NOT NULL,
  model         TEXT    NOT NULL,
  at            INTEGER NOT NULL,
  probe         TEXT    NOT NULL,
  class         TEXT    NOT NULL DEFAULT '',
  capability    TEXT    NOT NULL DEFAULT '',
  run_mode      TEXT    NOT NULL DEFAULT '',
  toolset       TEXT    NOT NULL DEFAULT '',
  tool_format   TEXT    NOT NULL DEFAULT '',
  repeat        INTEGER NOT NULL DEFAULT 0,
  stages        INTEGER NOT NULL DEFAULT 0,
  stages_passed INTEGER NOT NULL DEFAULT 0,
  checks_passed INTEGER NOT NULL DEFAULT 0,
  checks_total  INTEGER NOT NULL DEFAULT 0,
  pass          INTEGER NOT NULL DEFAULT 0,
  wall_ms       INTEGER NOT NULL DEFAULT 0,
  new_prompt_tokens INTEGER NOT NULL DEFAULT 0,
  completion_tokens INTEGER NOT NULL DEFAULT 0,
  skipped       INTEGER NOT NULL DEFAULT 0,
  skip_reason   TEXT    NOT NULL DEFAULT '',
  note          TEXT    NOT NULL DEFAULT '',
  UNIQUE(run_id, model, probe, run_mode, toolset, tool_format, repeat)
)`,
		`INSERT INTO bench_probe_results_new
  (id, run_id, model, at, probe, class, capability, run_mode, toolset, tool_format,
   repeat, stages, stages_passed, checks_passed, checks_total, pass, wall_ms,
   new_prompt_tokens, completion_tokens, skipped, skip_reason, note)
 SELECT id, run_id, model, at, probe, class, capability, run_mode, toolset, tool_format,
   0, stages, stages_passed, checks_passed, checks_total, pass, wall_ms,
   new_prompt_tokens, completion_tokens, skipped, skip_reason, note
 FROM bench_probe_results`,
		`DROP TABLE bench_probe_results`,
		`ALTER TABLE bench_probe_results_new RENAME TO bench_probe_results`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("widen bench_probe_results: %w", err)
		}
	}
	return tx.Commit()
}

// Store wraps the SQLite handle.
type Store struct {
	db *sql.DB
	// owner names this process on the in-flight markers it writes, so a
	// startup sweep can tell a marker left by a dead process from one a live
	// predecessor is still serving (see SetOwner).
	ownerPID   int64
	ownerStart string
}

// Open opens (creating if absent) the SQLite database at path and applies the
// schema. Use ":memory:" for tests.
//
// The parent directory is created first. SQLite creates the FILE but not the
// directory holding it, so a first run against the default path failed at boot
// with "unable to open database file (14)" — a message that names neither the
// path nor the actual problem. Every other component that owns a path on disk
// (config.Save, the tune cache) already MkdirAlls; this brings the DB in line.
func Open(ctx context.Context, path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." && !strings.HasPrefix(path, ":") {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir %s: %w", dir, err)
		}
	}
	// Set on EVERY connection the pool opens, not once after Open: during a
	// blue-green handoff two processes write this file at the same time, and a
	// pooled connection that was replaced (a broken conn is discarded and
	// redialled) would come back without a busy_timeout and fail its first
	// contended write with SQLITE_BUSY instead of waiting.
	//
	// _txlock=immediate makes BEGIN take the write lock up front. A deferred
	// transaction that reads and then writes cannot be rescued by busy_timeout
	// when another process committed in between — SQLite answers
	// SQLITE_BUSY_SNAPSHOT at once — while an immediate one simply waits its
	// turn. Within one process the single connection already serializes
	// everything, so this costs nothing there.
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&" // a URI that already carries parameters (tests' shared memory)
	}
	dsn := path + sep + "_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// SQLite is single-writer; one connection avoids "database is locked".
	db.SetMaxOpenConns(1)
	// WAL + NORMAL, measured on this box against the default delete+FULL:
	//
	//   delete + FULL   15.229 ms/write   (the default, and what shipped)
	//   WAL    + FULL    5.059 ms/write
	//   WAL    + NORMAL  0.052 ms/write   <- 293x
	//
	// The default costs a journal create, an fsync and a delete per commit, and
	// with one connection that latency serializes EVERY writer — activity
	// logging runs per request, so 15 ms was being paid on the response path and
	// charged to whatever wrote next.
	//
	// NORMAL rather than FULL because of what this database holds: activity
	// rows, quota counters, sampled lane depth. A power cut can lose the last
	// few commits, and the code already treats these writes as best-effort (see
	// quota.Ledger's flush, which swallows errors outright) — the in-memory
	// state is authoritative and durability is an optimization. WAL never
	// corrupts on crash either way; NORMAL only gives up the "committed means
	// on-platter" guarantee, which nothing here relies on.
	//
	// synchronous is per connection and rides the DSN above with busy_timeout;
	// journal_mode is persistent in the file header.
	// A local file is assumed — WAL requires shared memory and does not work on
	// a network filesystem.
	for _, pragma := range []string{"PRAGMA journal_mode=WAL"} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			// Non-fatal: a filesystem that refuses WAL still serves correctly
			// on the rollback journal, just slower.
			slog.Warn("sqlite pragma failed; continuing with defaults", "pragma", pragma, "err", err)
		}
	}
	if err := dropStaleProbeTables(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := dropStaleModelPause(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Before the schema below runs: it CREATEs IF NOT EXISTS, so an existing
	// table keeps its old shape and the widening has to happen first.
	if err := addProbeResultRepeat(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := addCapabilityProvider(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, toolBuildSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("tool_build schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, toolHoldSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("tool_hold schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, enrollSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply enrollment schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, authUserSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply auth user schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, modelLoadSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply model_load schema: %w", err)
	}
	for _, m := range migrations {
		if _, err := db.ExecContext(ctx, m); err != nil &&
			!strings.Contains(err.Error(), "duplicate column") &&
			!strings.Contains(err.Error(), "no such column") &&
			!strings.Contains(err.Error(), "no such table") {
			_ = db.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	if err := movePayloads(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, ownerPID: int64(os.Getpid())}, nil
}

// Activity is one proxied request record. The token/cost fields are metered on
// served requests (P6); the explicit error/backpressure paths (429/503, client
// 499) record them as zero. A request preempted mid-serve still records the cost
// actually consumed before the abort (partial tokens + any swap energy spent).
type Activity struct {
	ID int64 // row id (P10b; 0 until persisted, set on read)
	// InflightID is the activity_inflight marker this row completes (0 = none).
	// Not a column: InsertActivity deletes the marker in the row's transaction.
	InflightID int64
	TS         int64 // unix millis
	// Served is the model that ACTUALLY answered — the candidate that won, not
	// the name the caller wrote down. Those differ whenever a caller addresses a
	// lane, and the log used to record the request's name for both.
	//
	// That cost the one caller doing it the intended way its entire history:
	// 4,249 rows said the model was `chat` and carried 19.2M prompt tokens
	// belonging to no model, while Prometheus (proxy.go, metrics.Request) had
	// the right name all along. Two accounts of the same request that disagreed.
	//
	// Rows written before this say the lane. They are not backfilled: the model
	// that answered was never recorded, so reconstructing it from config
	// revisions would be inference wearing the costume of measurement.
	//
	// On a request that nobody served — a 429, a 503, a caller who hung up —
	// there is no serving model, so this repeats Requested rather than naming
	// the candidate that happened to refuse. A backend that rejected a request
	// did not serve it, and counting it here would put turn-aways on a model's
	// row as though it had done work.
	Served string
	// Requested is what the caller asked for — a lane name, an alias, or the
	// model itself. Equal to Served for a pinned request, which is most of them.
	//
	// Kept as its own column because "did anyone use the lane" is a question
	// only this can answer, and the alternative (parsing it back out of
	// ReqBody) fails on every row whose payload capture was off or truncated —
	// which was 4,482 of one caller's 12,294 requests in a single day.
	Requested string
	// Placement is which way of serving Served handled this request: the box
	// and the cmd. Empty on rows written before the column existed, and on any
	// request served by something corrallm does not place (a pure proxy).
	Placement        string
	Key              string
	SourceIP         string // client IP resolved via middleware.RealIP (X-Forwarded-For), "" if unknown
	Path             string
	Status           int
	DwellMS          int64
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int     // backend-reported cached prompt tokens
	PromptPerSec     float64 // backend-reported prompt-processing speed (tp/s)
	PredictedPerSec  float64 // backend-reported generation speed (tg/s)
	SpeedSource      string  // who measured the two speeds: "" backend, "provider", "proxy"
	CostUSD          float64
	QueuedMS         int64  // time queued before admission/reject (P8-beyond)
	LoadMS           int64  // time waiting for the backend to become resident
	AudioBytes       int64  // metered audio request bytes for STT/TTS routes (P9c); 0 for text
	Error            string // proxy/backpressure error reason, if any (P10a); "" on success
	TTFBMs           int64  // time to first response byte (P10b)
	// FinishReason is the model's own account of why it stopped: "stop" (it
	// chose to), "length" (it ran into a cap), "tool_calls", "content_filter".
	// Empty when the backend did not report one, or the reply exceeded the
	// capture cap.
	//
	// The distinction that matters operationally is stop vs length: a reply that
	// ended because it hit a wall did NOT finish, and a run of them is the
	// signature of a caller with no max_tokens whose generations are running
	// away — visible here per request rather than by reading a backend's slots.
	FinishReason string
	// ReasoningTokens is how many of CompletionTokens were thinking, when
	// ReasoningMeasured. Unmeasured is stored as -1, not 0: 0 means the model
	// was measured to think not at all.
	ReasoningTokens   int
	ReasoningMeasured bool
	ReqBody           string // captured request payload, capped+summarized (P10b)
	RespBody          string // captured response payload, capped+summarized (P10b)
	RespHeaders       string // allowlisted upstream response headers, "Name: value" lines
	// RetryAfterMS is the backoff we PROMISED this caller when we turned them
	// away — exactly the value that went out on the Retry-After header, not a
	// re-derivation. Zero on anything that wasn't a 429 (and on 429 rows written
	// before the column existed).
	//
	// Recorded because a promise is a scheduled future arrival: TS+RetryAfterMS
	// is when we said to come back, so the log can answer "who is due back, and
	// when" and — by comparing against the caller's next request — whether the
	// estimate was honest.
	RetryAfterMS int64
	// ServedDigest identifies WHAT answered (proxy.HeaderServedDigest): the
	// served backend's command and model files, or a remote upstream. ''
	// when nothing answered, and on rows written before it was recorded.
	ServedDigest string
	// UpstreamID and UpstreamModel are the reply's own top-level "id" and
	// "model", as the upstream sent them; Streamed is whether the reply was
	// an event stream. '' / false when absent, and on older rows.
	UpstreamID    string
	UpstreamModel string
	Streamed      bool
	// Ticket identifies one caller's ATTEMPT across the rejections it took to
	// get served — the caller's own request id, or one we minted when we first
	// turned it away. Empty for a request that was never rejected and sent no
	// id of its own, which is most of them.
	Ticket string
	// RefusedBy is the backend that turned this request away, on a 429 where
	// the walk knows it. Served stays the requested name: a model that refused
	// did not serve.
	RefusedBy string
	// Conversation names the chat conversation this request was a turn of (the
	// slot cache's key), and ConversationMessages how many messages the turn
	// carried. Not columns on activity: they live in activity_conversation, see
	// conversation.go. Empty/0 for anything that is not a chat turn.
	Conversation         string
	ConversationMessages int
	// Cache is the turn's prompt-cache attribution (P75), written to
	// activity_cache in the row's transaction. nil for anything not attributed.
	Cache *CacheRow
	// KV is what the KV pool charged the request and what it used (P89),
	// written to activity_kv after the row. nil on a model without kvPool.
	// Numeric only: kept under ZDR.
	KV *KVRow
	// Note says what corrallm changed in the request on the way to the
	// backend (P73): clamp lowered max_tokens, align translated a field by the
	// capability record. "; "-separated; "" when nothing changed.
	Note string
	// ZDR is true when the request ran under zero data retention (P86): the
	// row keeps metadata only, and InsertActivity writes no payload for it
	// whatever ReqBody/RespBody hold.
	ZDR bool
}

// movePayloads moves req_body/resp_body out of an activity table created
// before activity_payload existed, once. The DROPs rewrite every activity row,
// which is what brings the columns after the payloads back into the row's own
// page. Then a VACUUM, because the dropped payloads leave the file at twice
// its size; the daemon is not serving yet, so nothing waits on it.
// Measured on a copy of box1's database (157k rows, 3.4 GB): 17 s for the move.
func movePayloads(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('activity') WHERE name = 'req_body'`).Scan(&n); err != nil {
		return fmt.Errorf("move payloads: %w", err)
	}
	if n == 0 {
		return nil
	}
	start := time.Now()
	slog.Info("moving captured payloads out of activity (one-time; takes a minute or more)")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("move payloads: %w", err)
	}
	for _, q := range []string{
		`INSERT OR IGNORE INTO activity_payload (activity_id, req_body, resp_body)
		 SELECT id, req_body, resp_body FROM activity WHERE req_body <> '' OR resp_body <> ''`,
		`ALTER TABLE activity DROP COLUMN req_body`,
		`ALTER TABLE activity DROP COLUMN resp_body`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("move payloads: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("move payloads: %w", err)
	}
	slog.Info("payloads moved; vacuuming", "took", time.Since(start).Round(time.Second))
	if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
		// The move is committed and correct; the file is only larger than it needs to be.
		slog.Warn("vacuum after payload move failed", "err", err)
	}
	slog.Info("payload move done", "took", time.Since(start).Round(time.Second))
	return nil
}

// InsertActivity appends a request record to the activity log, and its
// captured payloads, if any, to activity_payload.
func (s *Store) InsertActivity(a Activity) error {
	_, err := s.InsertActivityID(a)
	return err
}

// InsertActivityID is InsertActivity, returning the new row's id (0 when the
// insert failed).
func (s *Store) InsertActivityID(a Activity) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`INSERT INTO activity (ts, served, requested, placement, key, source_ip, path, status, dwell_ms,
		                       prompt_tokens, completion_tokens, cost_usd, queued_ms, audio_bytes, error,
		                       ttfb_ms, cached_tokens, prompt_per_sec, predicted_per_sec,
		                       finish_reason, load_ms, retry_after_ms, ticket, reasoning_tokens, refused_by,
		                       speed_source, note, zdr, served_digest, upstream_id, upstream_model, streamed)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.TS, a.Served, a.Requested, a.Placement, a.Key, a.SourceIP, a.Path, a.Status, a.DwellMS,
		a.PromptTokens, a.CompletionTokens, a.CostUSD, a.QueuedMS, a.AudioBytes, a.Error,
		a.TTFBMs, a.CachedTokens, a.PromptPerSec, a.PredictedPerSec,
		a.FinishReason, a.LoadMS, a.RetryAfterMS, a.Ticket, reasoningCol(a), a.RefusedBy,
		a.SpeedSource, a.Note, boolInt(a.ZDR), a.ServedDigest, a.UpstreamID, a.UpstreamModel, boolInt(a.Streamed),
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if a.InflightID != 0 {
		// The marker's job ends with the row it was standing in for; same
		// transaction, so a crash between the two never leaves both.
		if _, err := tx.Exec(`DELETE FROM activity_inflight WHERE id = ?`, a.InflightID); err != nil {
			return 0, err
		}
	}
	if !a.ZDR && (a.ReqBody != "" || a.RespBody != "" || a.RespHeaders != "") {
		if _, err := tx.Exec(`INSERT INTO activity_payload (activity_id, req_body, resp_body, resp_headers) VALUES (?, ?, ?, ?)`,
			id, a.ReqBody, a.RespBody, a.RespHeaders); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if a.KV != nil {
		// Like the cache row: describes the request, never fatal to it.
		if err := s.insertKV(id, a.TS, a.Served, a.KV); err != nil {
			slog.Warn("activity_kv insert", "activity", id, "err", err)
		}
	}
	conv, msgs := a.Conversation, a.ConversationMessages
	if conv == "" {
		// NO CONVERSATION, STILL A CONTEXT. An embedding or a rerank carries
		// its whole input in one request, and how big that input is decides
		// whether the model's context fits it — the same question the chat
		// stats answer. Each one is its own single-turn session, so its tail
		// is itself.
		if !perRequestContext(a.Path) || a.Status < 200 || a.Status > 299 || a.PromptTokens <= 0 {
			return id, nil
		}
		conv, msgs = fmt.Sprintf("req:%d", id), 0
	}
	if a.Cache != nil {
		// After the commit, like the conversation row, and never fatal: the
		// attribution describes the request, it is not part of it.
		if err := s.insertCache(id, a.TS, a.Cache); err != nil {
			slog.Warn("activity_cache insert", "activity", id, "err", err)
		}
	}
	return id, s.insertConversation(id, a.TS, a.Served, conv, msgs, int64(a.PromptTokens+a.CompletionTokens))
}

// perRequestContext is the set of paths whose context is one request's input:
// they carry no conversation, so the conversation table would otherwise never
// see them.
func perRequestContext(path string) bool {
	return path == "/v1/embeddings" || path == "/v1/rerank"
}

// reasoningCol is the stored form of a row's thinking count: -1 when unmeasured.
func reasoningCol(a Activity) int {
	if !a.ReasoningMeasured {
		return -1
	}
	return a.ReasoningTokens
}

// ActivityByID returns one full activity record including the captured payloads
// (P10b/P10c — the detail modal). The list query (RecentActivity) omits payloads
// to stay lean; this fetches them on demand.
func (s *Store) ActivityByID(id int64) (Activity, error) {
	return scanActivityDetail(s.db.QueryRow(activityDetailSelect+` WHERE id = ?`, id))
}

// ActivityByTicket returns every activity record of one request id (the
// X-Corrallm-Request-Id a caller received: its own id, or the tkt_ one
// corrallm minted), oldest first, payloads included as ActivityByID. One id
// is one attempt across the rejections and fail-overs it took, so there can
// be several rows; the served one is the row with a ServedDigest. At most
// limit rows.
func (s *Store) ActivityByTicket(ticket string, limit int) ([]Activity, error) {
	if ticket == "" {
		return nil, nil
	}
	rows, err := s.db.Query(activityDetailSelect+` WHERE ticket = ? ORDER BY ts, id LIMIT ?`, ticket, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Activity
	for rows.Next() {
		a, err := scanActivityDetail(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const activityDetailSelect = `SELECT id, ts, served, requested, placement, key, source_ip, path, status, dwell_ms,
        prompt_tokens, completion_tokens, cost_usd, queued_ms, audio_bytes, error,
        ttfb_ms, cached_tokens, prompt_per_sec, predicted_per_sec,
        COALESCE(p.req_body, ''), COALESCE(p.resp_body, ''), COALESCE(p.resp_headers, ''),
        finish_reason, load_ms, retry_after_ms, ticket, speed_source, note, zdr, served_digest,
        upstream_id, upstream_model, streamed, refused_by, reasoning_tokens
 FROM activity LEFT JOIN activity_payload p ON p.activity_id = activity.id`

func scanActivityDetail(row interface{ Scan(...any) error }) (Activity, error) {
	var a Activity
	err := row.Scan(
		&a.ID, &a.TS, &a.Served, &a.Requested, &a.Placement, &a.Key, &a.SourceIP, &a.Path, &a.Status, &a.DwellMS,
		&a.PromptTokens, &a.CompletionTokens, &a.CostUSD, &a.QueuedMS, &a.AudioBytes, &a.Error,
		&a.TTFBMs, &a.CachedTokens, &a.PromptPerSec, &a.PredictedPerSec, &a.ReqBody, &a.RespBody, &a.RespHeaders,
		&a.FinishReason, &a.LoadMS, &a.RetryAfterMS, &a.Ticket, &a.SpeedSource, &a.Note, &a.ZDR, &a.ServedDigest,
		&a.UpstreamID, &a.UpstreamModel, &a.Streamed, &a.RefusedBy, &a.ReasoningTokens)
	a.ReasoningMeasured = a.ReasoningTokens >= 0
	if !a.ReasoningMeasured {
		a.ReasoningTokens = 0
	}
	return a, err
}

// ActivityByUpstreamID returns the request id (ticket) of the newest row
// whose reply carried upstream id id: the body "id" a caller received.
// Upstream ids are not promised unique (llama.cpp's are random, not
// registered), so the newest wins. "" when none.
func (s *Store) ActivityByUpstreamID(id string) (string, error) {
	if id == "" {
		return "", nil
	}
	var t string
	err := s.db.QueryRow(`SELECT ticket FROM activity WHERE upstream_id = ? AND ticket <> '' ORDER BY ts DESC, id DESC LIMIT 1`, id).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return t, err
}

// PruneActivity deletes activity rows older than beforeMS (retention), returning
// the number removed. SQLite reuses the freed pages, so the file plateaus at
// steady state rather than growing unbounded (no VACUUM needed).
func (s *Store) PruneActivity(beforeMS int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM activity WHERE ts < ?`, beforeMS)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.Exec(`DELETE FROM activity_conversation WHERE ts < ?`, beforeMS); err != nil {
		return 0, err
	}
	// The cache attribution and the lifecycle it was read against age with the
	// conversations they describe.
	if _, err := s.db.Exec(`DELETE FROM activity_cache WHERE ts < ?`, beforeMS); err != nil {
		return 0, err
	}
	if _, err := s.db.Exec(`DELETE FROM activity_kv WHERE ts < ?`, beforeMS); err != nil {
		return 0, err
	}
	if _, err := s.db.Exec(`DELETE FROM backend_event WHERE ts < ?`, beforeMS); err != nil {
		return 0, err
	}
	// Payloads of the rows just deleted: ids are the activity PK, so every
	// payload below the oldest remaining row is an orphan.
	if _, err := s.db.Exec(`DELETE FROM activity_payload
	                         WHERE activity_id < (SELECT COALESCE(MIN(id), 9223372036854775807) FROM activity)`); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// PrunePayloads clears the captured request/response bodies on activity rows
// older than beforeMS, KEEPING the row. Returns the number of rows cleared.
//
// Payloads and metrics age at different rates because they are read for
// different reasons. Every number on the row — status, dwell, tokens, cost,
// queue wait, cache hits — feeds rollups, series and the caller roster, and is
// read for as long as it is retained. The payload feeds exactly one thing:
// replaying a request in the console, which nobody does to a three-week-old
// request. Dropping the row to reclaim the payload would take the analytics
// with it; this takes only the part that has stopped being read.
//
// Measured on box1, 2026-08-24: req_body was 5,330 MB of a 5,914 MB database —
// 90% of the file — against 242 MB of resp_body and ~340 MB of everything else
// combined. Agentic callers re-send the same system prompt and tool schemas
// every turn and each turn stores them in full.
//
// Payloads live in activity_payload, so clearing one is a DELETE of that row;
// a cleared payload has no row, and a pass never revisits it.
//
// The FILE does not shrink. auto_vacuum is off, so cleared pages land on the
// freelist and are reused by subsequent inserts — which is the point (growth
// stops) but is not the same as reclaiming. Reclaiming needs a one-time VACUUM,
// which rewrites the whole database and is an operator action, not something to
// do to a running daemon on a timer.
func (s *Store) PrunePayloads(beforeMS int64) (int64, error) {
	var total int64
	for {
		res, err := s.db.Exec(`
			DELETE FROM activity_payload
			 WHERE activity_id IN (
			   SELECT p.activity_id FROM activity_payload p JOIN activity a ON a.id = p.activity_id
			    WHERE a.ts < ?
			    LIMIT ?)`, beforeMS, payloadPruneChunk)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < payloadPruneChunk {
			return total, nil
		}
	}
}

// payloadPruneChunk bounds how many rows one UPDATE clears.
//
// It exists because InsertActivity is SYNCHRONOUS on the request path
// (proxy.go: handleInference → logReq → log → InsertActivity), and SQLite
// serialises writers even in WAL mode. One unbounded UPDATE over the backlog
// measured **27 seconds** against a real 5.9 GB copy of box1's database — 27
// seconds during which every completing request would block on the activity
// insert.
//
// Chunking does not make the total work smaller; it makes the LOCK HOLD small,
// so ordinary inserts interleave between chunks. The steady-state pass clears a
// day's rows and finishes in one or two chunks; only the first pass after this
// ships has a backlog to work through.
//
// Measured on that same 5.9 GB copy, and it is linear in the chunk — the cost is
// rewriting pages, ~85 KB per row:
//
//	2000 rows → 1.4 s      500 rows → 0.28 s      250 rows → 0.18 s
//
// 500 is the pick: a request that lands mid-chunk waits ~0.3 s, which is well
// inside the noise of a model that takes seconds to answer, and the 57,205-row
// backlog still drains in ~30 s of wall clock.
const payloadPruneChunk = 500

// RecentActivity returns the most recent records, newest first. A non-empty
// served filters to one model's requests (the per-model console usage tab);
// empty returns every model's activity (the global activity page).
// RecentActivity returns the newest rows, optionally narrowed to one served
// model and/or one caller key.
//
// The key filter is what turns the caller roster from a list into something you
// can act on: "this key did 9,971 requests" invites the question "doing what",
// and without it the only answer was to read every row and squint.
//
// Built by composition rather than by another if/else pair — two independent
// filters are four branches, and the next one is eight.
// A placement filter answers the question the whole placement thread was built
// toward: not "how does this model behave" but "how does it behave ON THAT
// BOX". With one model served from two machines, a mean across both describes
// neither.
func (s *Store) RecentActivity(w Window, limit int, served, key, placement string) ([]Activity, error) {
	out, _, err := s.RecentActivityPage(w, limit, 0, served, key, placement)
	return out, err
}

// RecentActivityPage is RecentActivity with an offset, for a UI that pages
// rather than just showing the newest N.
//
// It reports hasMore instead of a total count. A COUNT(*) is a second scan
// over whatever the WHERE clause matches, paid again on every page-turn; a
// pager never needs the true total, only "is there another page". Asking for
// one row past limit gets that answer from the SAME query plan already
// paying for the page — one extra row, not a second scan — and the trailing
// row is trimmed before it reaches the caller.
//
// Deep offset is only cheap when the filter is indexed. The window (ts) and
// key filters are: idx_activity_ts and idx_activity_key_rollup's (key, ts)
// prefix let SQLite skip the offset's worth of rows using the index alone,
// without touching the heap. served and placement are in NEITHER index, so a
// served- or placement-filtered page at a deep offset makes SQLite fetch the
// full heap row — captured req_body/resp_body included, ~85 KB per row in
// production (see idx_activity_key_rollup's comment) — for every row it
// walks past on the way to the offset, not just the ones returned. Measured
// on a 60k-row/940 MB table: offset 50,000 filtered by served took 0.091s
// against 0.002s for the same offset unfiltered or filtered by key. That gap
// widens with both offset depth and row size, and it fails silently — no
// error, just a slower and slower page turn the further in someone pages. A
// served- or placement-covering index is a follow-up if that access pattern
// gets a UI; today's console pages only need "all activity" or "one key's",
// both of which the existing indexes already serve.
func (s *Store) RecentActivityPage(w Window, limit, offset int, served, key, placement string) ([]Activity, bool, error) {
	const cols = `id, ts, served, requested, placement, key, source_ip, path, status, dwell_ms,
	        prompt_tokens, completion_tokens, cost_usd, queued_ms, audio_bytes, error, ttfb_ms,
	        cached_tokens, prompt_per_sec, predicted_per_sec, finish_reason, load_ms, retry_after_ms,
	        ticket, speed_source, note, zdr, served_digest, upstream_id, upstream_model, streamed`
	q := `SELECT ` + cols + ` FROM activity`
	wWhere, wArgs := w.ts()
	// The window is a WHERE like any other filter, and it goes on first so the
	// log can answer "this morning" rather than only "the newest N, whenever
	// they were" — the shape that made a time question unanswerable (P30 §0).
	args := append([]any{}, wArgs...)
	where := []string{wWhere}
	if served != "" {
		where = append(where, "served = ?")
		args = append(args, served)
	}
	if key != "" {
		where = append(where, "key = ?")
		args = append(args, key)
	}
	if placement != "" {
		where = append(where, "placement = ?")
		args = append(args, placement)
	}
	q += " WHERE " + strings.Join(where, " AND ")
	q += " ORDER BY ts DESC LIMIT ? OFFSET ?"
	// One extra row so the caller can tell whether another page follows
	// without a separate COUNT(*) — see the doc comment above.
	args = append(args, limit+1, offset)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var out []Activity
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.TS, &a.Served, &a.Requested, &a.Placement, &a.Key, &a.SourceIP, &a.Path, &a.Status, &a.DwellMS,
			&a.PromptTokens, &a.CompletionTokens, &a.CostUSD, &a.QueuedMS, &a.AudioBytes, &a.Error, &a.TTFBMs,
			&a.CachedTokens, &a.PromptPerSec, &a.PredictedPerSec, &a.FinishReason, &a.LoadMS,
			&a.RetryAfterMS, &a.Ticket, &a.SpeedSource, &a.Note, &a.ZDR, &a.ServedDigest,
			&a.UpstreamID, &a.UpstreamModel, &a.Streamed); err != nil {
			return nil, false, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	return out, hasMore, nil
}

// RetryPromise is one "come back later" we handed a caller: who we turned away,
// when, how long we told them to wait — and when they actually came back.
//
// A 429 is not just a rejection, it is an appointment. The caller was told a
// time and (if they honor Retry-After) will return at it, so every outstanding
// promise is a scheduled future arrival that the queue's own waiter count cannot
// see. Surfacing them makes two things checkable that were previously invisible:
// who is due back, and whether the number we gave them was honest.
type RetryPromise struct {
	ID           int64
	TS           int64  // unix millis the promise was made
	Key          string // caller identity; empty for an unkeyed caller
	SourceIP     string
	Served       string
	RefusedBy    string // the backend that turned it away, '' if not recorded
	Reason       string // backpressure reason: rejected | queue-timeout | exhausted | bumped
	RetryAfterMS int64  // what we promised
	// ReturnedMS is the caller's next request of any kind after TS, or 0 if they
	// have not been back. Compared against TS+RetryAfterMS it says whether the
	// caller honored the hint (returned at or after it), jumped the gun, or gave
	// up entirely.
	ReturnedMS int64
}

// RetryPromises returns the "come back later" hints handed out at or after
// sinceMS, newest first, optionally narrowed to one caller key.
//
// Caller identity for the return correlation is the key, falling back to the
// source IP for unkeyed callers — without the fallback every anonymous caller
// would share one bucket and the first unrelated anonymous request would look
// like an instant return. Two hosts sharing one key still collapse into one
// caller (the return is then the earliest of either), which is conservative: it
// can report a return sooner than the promised caller made it, never later.
func (s *Store) RetryPromises(w Window, limit int, key string) ([]RetryPromise, error) {
	// Qualified: this query self-joins the activity table to find each
	// rejection's return, so a bare `ts` is ambiguous.
	wWhere, wArgs := w.where("a.ts")
	q := `SELECT a.id, a.ts, a.key, a.source_ip, a.served, a.refused_by, a.error, a.retry_after_ms,
	             COALESCE((SELECT MIN(b.ts) FROM activity b
	                        WHERE b.ts > a.ts
	                          AND CASE WHEN a.key <> '' THEN b.key = a.key
	                                   ELSE b.key = '' AND b.source_ip = a.source_ip END), 0)
	      FROM activity a
	      WHERE a.status = 429 AND a.retry_after_ms > 0 AND ` + wWhere
	args := append([]any{}, wArgs...)
	if key != "" {
		q += " AND a.key = ?"
		args = append(args, key)
	}
	q += " ORDER BY a.ts DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RetryPromise
	for rows.Next() {
		var p RetryPromise
		if err := rows.Scan(&p.ID, &p.TS, &p.Key, &p.SourceIP, &p.Served, &p.RefusedBy, &p.Reason,
			&p.RetryAfterMS, &p.ReturnedMS); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Journey is one caller's ATTEMPT to get served, from the first time we turned
// it away to whatever became of it.
//
// The rows are already there — a journey is just the activity rows sharing a
// ticket — but until tickets existed they could not be grouped. "Who is being
// made to work for an answer" was answerable only as a rejection count, which
// says nothing about whether those were one caller bounced eight times or eight
// callers bounced once. Those are very different boxes to be a customer of.
type Journey struct {
	Ticket string
	Key    string
	Served string
	// FirstMS is the first attempt, LastMS the most recent one.
	FirstMS int64
	LastMS  int64
	// Attempts counts every request on this ticket; Rejections the ones that
	// were turned away. Attempts-Rejections is what finally got through.
	Attempts   int64
	Rejections int64
	// Served is true once any attempt on this ticket completed successfully —
	// the journey ended in an answer rather than in the caller giving up.
	Succeeded bool
	// WaitedMS is wall-clock from the first rejection to the last attempt: what
	// the caller actually spent getting served, including the time they spent
	// backing off. This is the number a caller would recognise, and it is much
	// larger than any single request's queued_ms.
	WaitedMS int64
}

// Journeys groups activity by ticket, worst first — most rejections, then
// longest wall clock.
//
// Only tickets with a REJECTION in them are journeys: a request that carried a
// caller-supplied id and sailed straight through is a request, not a story.
func (s *Store) Journeys(w Window, limit int) ([]Journey, error) {
	if limit <= 0 {
		limit = 50
	}
	wWhere, wArgs := w.ts()
	rows, err := s.db.Query(
		`SELECT ticket,
		        MAX(key),
		        MAX(served),
		        MIN(ts), MAX(ts),
		        COUNT(*),
		        SUM(CASE WHEN status = 429 THEN 1 ELSE 0 END),
		        MAX(CASE WHEN status < 400 THEN 1 ELSE 0 END)
		   FROM activity
		  WHERE ticket <> '' AND `+wWhere+`
		  GROUP BY ticket
		 HAVING SUM(CASE WHEN status = 429 THEN 1 ELSE 0 END) > 0
		  ORDER BY SUM(CASE WHEN status = 429 THEN 1 ELSE 0 END) DESC, (MAX(ts) - MIN(ts)) DESC
		  LIMIT ?`, append(append([]any{}, wArgs...), limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Journey
	for rows.Next() {
		var j Journey
		var ok int
		if err := rows.Scan(&j.Ticket, &j.Key, &j.Served, &j.FirstMS, &j.LastMS,
			&j.Attempts, &j.Rejections, &ok); err != nil {
			return nil, err
		}
		j.Succeeded = ok == 1
		j.WaitedMS = j.LastMS - j.FirstMS
		out = append(out, j)
	}
	return out, rows.Err()
}

// QueueWait is the measured cost of arriving at a served model: how long
// requests that HAD to wait actually waited before getting a slot.
type QueueWait struct {
	Served  string
	MeanMS  int64 // mean queued_ms across the samples
	MaxMS   int64
	Samples int64 // how many requests queued at all — a mean of 1 is not a trend
}

// QueueWaitByModel returns the measured queue wait per served model since
// sinceMS, over requests that were ADMITTED after queueing.
//
// Two exclusions carry the meaning. Requests that never queued (queued_ms = 0)
// are left out: averaging in every instant admission drives the mean toward
// zero during quiet periods and makes the scheduler's estimate look wildly
// pessimistic, when the honest question is "when callers had to wait, how long
// was it". And rejections are left out because their queued_ms measures how long
// someone waited before being turned AWAY, which is a different quantity from
// how long it takes to get in — mixing them would let a maxWait timeout masquerade
// as a service time.
func (s *Store) QueueWaitByModel(w Window) ([]QueueWait, error) {
	wWhere, wArgs := w.ts()
	rows, err := s.db.Query(
		`SELECT served, AVG(queued_ms), MAX(queued_ms), COUNT(*)
		   FROM activity
		  WHERE `+wWhere+` AND queued_ms > 0 AND status < 400
		  GROUP BY served`, wArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []QueueWait
	for rows.Next() {
		var q QueueWait
		var mean float64
		if err := rows.Scan(&q.Served, &mean, &q.MaxMS, &q.Samples); err != nil {
			return nil, err
		}
		q.MeanMS = int64(mean)
		out = append(out, q)
	}
	return out, rows.Err()
}

// ServiceStat is the distribution of SERVICE time — how long a request actually
// occupied a slot — for one served model, optionally narrowed to one caller.
//
// Service, not dwell: `dwell_ms` includes queueing and cold-load, both of which
// are consequences of contention rather than properties of the work. Feeding
// them back into a wait estimate would be circular — the queue's own delay would
// inflate the prediction of the queue's delay.
type ServiceStat struct {
	Served  string
	Key     string // "" when this is the model-level aggregate
	N       int64
	MeanMS  float64
	StdMS   float64
	MaxMS   int64
	TotalMS int64 // summed service time — the numerator of a utilization figure
}

// CV is the coefficient of variation (stddev/mean), the shape parameter that
// decides how badly a mean alone describes a queue. A CV near 0 means every
// request costs the same and position×mean is a fair estimate; a CV above 1
// means the mean is dominated by a tail, and queueing behind one of those costs
// far more than the average suggests.
func (s ServiceStat) CV() float64 {
	if s.MeanMS <= 0 {
		return 0
	}
	return s.StdMS / s.MeanMS
}

// ServiceStats returns per-model (byKey=false) or per-model-per-caller
// (byKey=true) service-time distributions since sinceMS.
//
// Only requests that were actually served count. A 429 never occupied a slot,
// and a failed request's duration describes the failure, not the work.
func (s *Store) ServiceStats(w Window, byKey bool) ([]ServiceStat, error) {
	wWhere, wArgs := w.ts()
	group, keyCol := "served", "''"
	if byKey {
		group, keyCol = "served, key", "key"
	}
	// SQLite has no STDDEV; E[x²]−E[x]² is computed inline. MAX(...,0) guards the
	// floating-point case where the two terms cancel to a tiny negative.
	rows, err := s.db.Query(`
		SELECT served, `+keyCol+`, COUNT(*), AVG(svc),
		       SQRT(MAX(AVG(svc*svc) - AVG(svc)*AVG(svc), 0)), MAX(svc), SUM(svc)
		  FROM (SELECT served, key, (dwell_ms - queued_ms - load_ms) AS svc
		          FROM activity
		         WHERE `+wWhere+` AND status < 400 AND (dwell_ms - queued_ms - load_ms) > 0)
		 GROUP BY `+group, wArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ServiceStat
	for rows.Next() {
		var st ServiceStat
		if err := rows.Scan(&st.Served, &st.Key, &st.N, &st.MeanMS, &st.StdMS, &st.MaxMS, &st.TotalMS); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ModelsSeenSince returns the served names with any activity at or after
// sinceMS. The row set for a utilization view: what the box has actually been
// asked for lately, not the whole declared catalog (a model nobody called is not
// "0% utilized", it is absent).
func (s *Store) ModelsSeenSince(w Window) ([]string, error) {
	wWhere, wArgs := w.ts()
	rows, err := s.db.Query(
		`SELECT DISTINCT served FROM activity WHERE `+wWhere+` AND served <> ''`, wArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Rollup is aggregated activity for one served model over a window (P8), or,
// under a Slice that splits by caller, for one caller (on one model) (P56).
type Rollup struct {
	Key              string
	Served           string
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	DwellMS          int64
	CostUSD          float64
	// CachedTokens is the part of PromptTokens the backend served from its
	// prompt cache instead of reprocessing — the whole point of caching, and
	// invisible until it is summed somewhere.
	CachedTokens int64
	// CacheReports counts requests that reported ANY cache hit.
	//
	// It exists because a zero in CachedTokens has two incompatible meanings: a
	// backend that has no prompt cache (or does not report one) and a backend
	// that genuinely missed. Reporting both as "0% hit rate" would invent a
	// cache-performance problem for every embedding model and every remote
	// provider on the box. When this is 0, the honest reading is "nothing has
	// ever reported a hit here" — which still cannot separate "does not report"
	// from "never hits", and must not be shown as a measured 0%.
	CacheReports int64
	// PromptPerSec is the mean backend-reported prompt-processing speed over the
	// requests that reported one, for estimating the time cache hits avoided.
	PromptPerSec float64
	// PredictedPerSec is the mean backend-reported generation speed (tg/s).
	//
	// It is the discriminator time-per-request cannot supply. Prompt-cache reuse
	// collapsing and the box itself degrading BOTH raise seconds per request, and
	// only this separates them: reuse loss leaves generation speed flat and grows
	// the prompt, a degraded box slows generation itself. Without it the Overview
	// slowdown card had to guess, and it guessed "nothing is broken" every time.
	//
	// BOTH rates are an unweighted mean over the requests that REPORTED one, not a
	// throughput. A backend that reports no timings contributes nothing rather
	// than a zero, so these compare one window against another honestly and must
	// not be read as capacity.
	PredictedPerSec float64
	// How many requests each mean is over, so two rows' means can be combined
	// into the mean over both without guessing at the weights.
	PromptPerSecN    int64
	PredictedPerSecN int64
}

// RollupSlice aggregates activity over a window, narrowed and split by sl,
// ordered by cost (then request count) descending. Key and Served are set only
// for the dimensions sl splits by.
func (s *Store) RollupSlice(w Window, sl Slice) ([]Rollup, error) {
	wWhere, wArgs := w.ts()
	sWhere, sArgs := sl.where("key", "served")
	// A dimension the slice does not split by is selected as '' so every split
	// scans into the same two columns.
	keyCol, servedCol := "''", "''"
	if sl.ByKey {
		keyCol = "key"
	}
	if sl.ByModel {
		servedCol = "served"
	}
	rows, err := s.db.Query(
		`SELECT `+keyCol+`, `+servedCol+`,
		        COUNT(*),
		        COALESCE(SUM(prompt_tokens), 0),
		        COALESCE(SUM(completion_tokens), 0),
		        COALESCE(SUM(dwell_ms), 0),
		        COALESCE(SUM(cost_usd), 0),
		        COALESCE(SUM(cached_tokens), 0),
		        SUM(CASE WHEN cached_tokens > 0 THEN 1 ELSE 0 END),
		        COALESCE(AVG(NULLIF(prompt_per_sec, 0)), 0),
		        COUNT(NULLIF(prompt_per_sec, 0)),
		        COALESCE(AVG(NULLIF(predicted_per_sec, 0)), 0),
		        COUNT(NULLIF(predicted_per_sec, 0))
		 FROM activity WHERE `+wWhere+sWhere+`
		 GROUP BY 1, 2
		 ORDER BY SUM(cost_usd) DESC, COUNT(*) DESC`, append(wArgs, sArgs...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Rollup
	for rows.Next() {
		var r Rollup
		if err := rows.Scan(&r.Key, &r.Served, &r.Requests, &r.PromptTokens, &r.CompletionTokens,
			&r.DwellMS, &r.CostUSD, &r.CachedTokens, &r.CacheReports,
			&r.PromptPerSec, &r.PromptPerSecN, &r.PredictedPerSec, &r.PredictedPerSecN); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// KeyRollup is aggregated activity for one caller key over a window (P8).
type KeyRollup struct {
	Key      string
	Requests int64
	// LastSeenMS is the most recent request from this key. A key assigned a
	// lane months ago and silent since is a different thing from one hammering
	// the box right now, and a roster that cannot tell them apart makes you
	// chase ghosts.
	LastSeenMS       int64
	PromptTokens     int64
	CompletionTokens int64
	DwellMS          int64
	CostUSD          float64
	// CachedTokens/CacheReports mirror Rollup — a caller's cache hit rate is a
	// property of how it prompts (a stable system prefix reuses cache; a shuffled
	// one never does), so it belongs per caller and not only per model.
	CachedTokens int64
	CacheReports int64
}

// RollupByKey aggregates activity at or after sinceMS, grouped by caller key,
// ordered by cost (then request count) descending. sinceMS <= 0 covers all
// records. An empty key means an unkeyed caller.
func (s *Store) RollupByKey(w Window) ([]KeyRollup, error) {
	wWhere, wArgs := w.ts()
	rows, err := s.db.Query(
		`SELECT key,
		        COUNT(*),
		        COALESCE(MAX(ts), 0),
		        COALESCE(SUM(prompt_tokens), 0),
		        COALESCE(SUM(completion_tokens), 0),
		        COALESCE(SUM(dwell_ms), 0),
		        COALESCE(SUM(cost_usd), 0),
		        COALESCE(SUM(cached_tokens), 0),
		        SUM(CASE WHEN cached_tokens > 0 THEN 1 ELSE 0 END)
		 FROM activity WHERE `+wWhere+`
		 GROUP BY key
		 ORDER BY SUM(cost_usd) DESC, COUNT(*) DESC`, wArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []KeyRollup
	for rows.Next() {
		var r KeyRollup
		if err := rows.Scan(&r.Key, &r.Requests, &r.LastSeenMS, &r.PromptTokens,
			&r.CompletionTokens, &r.DwellMS, &r.CostUSD, &r.CachedTokens, &r.CacheReports); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SeriesRow is one (key, time-bucket) aggregate for time-series charts (P8).
type SeriesRow struct {
	BucketTS         int64 // bucket start, unix millis (ts floored to bucketMS)
	Key              string
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	DwellMS          int64
	CostUSD          float64
	QueuedMS         int64 // total time queued before admit/reject (P8-beyond)
	Rejected         int64 // requests backpressured with 429 (queue pressure)
}

// RollupSeries aggregates activity at or after sinceMS into time buckets of
// bucketMS, grouped by (bucket, caller key), ordered by bucket then key. It is
// the backing query for per-key time-series graphs.
func (s *Store) RollupSeries(w Window, bucketMS int64) ([]SeriesRow, error) {
	if bucketMS <= 0 {
		bucketMS = 3600_000 // default 1h
	}
	wWhere, wArgs := w.ts()
	rows, err := s.db.Query(
		`SELECT (ts / ?) * ?      AS bucket,
		        key,
		        COUNT(*),
		        COALESCE(SUM(prompt_tokens), 0),
		        COALESCE(SUM(completion_tokens), 0),
		        COALESCE(SUM(dwell_ms), 0),
		        COALESCE(SUM(cost_usd), 0),
		        COALESCE(SUM(queued_ms), 0),
		        SUM(CASE WHEN status = 429 THEN 1 ELSE 0 END)
		 FROM activity WHERE `+wWhere+`
		 GROUP BY bucket, key
		 ORDER BY bucket, key`, append([]any{bucketMS, bucketMS}, wArgs...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SeriesRow
	for rows.Next() {
		var r SeriesRow
		if err := rows.Scan(&r.BucketTS, &r.Key, &r.Requests, &r.PromptTokens,
			&r.CompletionTokens, &r.DwellMS, &r.CostUSD, &r.QueuedMS, &r.Rejected); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SeriesByModelRow is one (served model, time-bucket) aggregate — the other axis
// of the same traffic RollupSeries slices by caller. Answering "who is spending"
// and "on what" needs both, and a chart cannot derive one from the other.
type SeriesByModelRow struct {
	BucketTS int64 // bucket start, unix millis
	Served   string
	Requests int64
	DwellMS  int64
	CostUSD  float64
}

// RollupSeriesByModel aggregates activity into time buckets grouped by served
// model. A non-empty key narrows to one caller — the same chart then answers
// "what does THIS caller spend it on".
func (s *Store) RollupSeriesByModel(w Window, bucketMS int64, key string) ([]SeriesByModelRow, error) {
	if bucketMS <= 0 {
		bucketMS = 3600_000
	}
	wWhere, wArgs := w.ts()
	q := `SELECT (ts / ?) * ? AS bucket, served, COUNT(*),
	             COALESCE(SUM(dwell_ms), 0), COALESCE(SUM(cost_usd), 0)
	        FROM activity WHERE ` + wWhere
	args := append([]any{bucketMS, bucketMS}, wArgs...)
	if key != "" {
		q += " AND key = ?"
		args = append(args, key)
	}
	q += " GROUP BY bucket, served ORDER BY bucket, served"
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SeriesByModelRow
	for rows.Next() {
		var r SeriesByModelRow
		if err := rows.Scan(&r.BucketTS, &r.Served, &r.Requests, &r.DwellMS, &r.CostUSD); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LaneSample is one priority group's instantaneous load at a sample tick.
type LaneSample struct {
	Group   string
	Active  int
	Waiting int
}

// InsertLaneSamples records a batch of per-lane load samples at ts.
func (s *Store) InsertLaneSamples(ts int64, samples []LaneSample) error {
	if len(samples) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO lane_samples (ts, grp, active, waiting) VALUES (?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, sm := range samples {
		if _, err := stmt.Exec(ts, sm.Group, sm.Active, sm.Waiting); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// PruneLaneSamples deletes samples older than beforeMS (retention).
func (s *Store) PruneLaneSamples(beforeMS int64) error {
	_, err := s.db.Exec(`DELETE FROM lane_samples WHERE ts < ?`, beforeMS)
	return err
}

// GPUSample is one device pool's compute utilization at a sample tick.
type GPUSample struct {
	Server  string
	Pool    string
	UtilPct int
}

// gpuTiers are the bucket widths gpu_lod keeps, finest first.
var gpuTiers = []int64{60_000, 900_000}

// InsertGPUSamples folds a batch of per-pool utilization samples taken at ts
// into every tier. Samples must arrive in time order per pool, as the sampler's
// ticks do: close is simply the latest one written.
func (s *Store) InsertGPUSamples(ts int64, samples []GPUSample) error {
	if len(samples) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO gpu_lod
		(tier_ms, bucket, server, pool, n, open, high, low, close, sum, sx, sxx, sxy)
		VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (tier_ms, bucket, server, pool) DO UPDATE SET
		  n = n + 1, high = MAX(high, excluded.high), low = MIN(low, excluded.low),
		  close = excluded.close, sum = sum + excluded.sum,
		  sx = sx + excluded.sx, sxx = sxx + excluded.sxx, sxy = sxy + excluded.sxy`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, tier := range gpuTiers {
		bucket := (ts / tier) * tier
		x := float64(ts-bucket) / 60_000
		for _, smp := range samples {
			u := float64(smp.UtilPct)
			if _, err := stmt.Exec(tier, bucket, smp.Server, smp.Pool, u, u, u, u, u, x, x*x, x*u); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// PruneGPUSamples deletes tier rows whose bucket starts before beforeMS.
func (s *Store) PruneGPUSamples(beforeMS int64) error {
	_, err := s.db.Exec(`DELETE FROM gpu_lod WHERE bucket < ?`, beforeMS)
	return err
}

// GPUComputeRow is one (bucket, pool) summary of sampled utilization, in
// percent: first and last sample, low, high, mean, and the least-squares trend
// across the bucket.
type GPUComputeRow struct {
	BucketTS                     int64
	Server, Pool                 string
	N                            int64
	Open, High, Low, Close, Mean float64
	SlopePerMin                  float64 // percentage points per minute; 0 under 2 samples
}

// GPUCompute summarises utilization into buckets of bucketMS, per pool,
// ordered by bucket. It reads the coarsest tier that divides bucketMS; a width
// no tier divides (not a whole number of minutes) is rounded down to the
// 1-minute tier's grid.
func (s *Store) GPUCompute(w Window, bucketMS int64) ([]GPUComputeRow, error) {
	if bucketMS <= 0 {
		bucketMS = 3600_000
	}
	tier := gpuTiers[0]
	for _, t := range gpuTiers {
		if bucketMS%t == 0 {
			tier = t
		}
	}
	wWhere, wArgs := w.where("bucket")
	rows, err := s.db.Query(
		`SELECT bucket, server, pool, n, open, high, low, close, sum, sx, sxx, sxy
		 FROM gpu_lod WHERE tier_ms = ? AND `+wWhere+` ORDER BY bucket`, append([]any{tier}, wArgs...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type key struct {
		bucket       int64
		server, pool string
	}
	type acc struct {
		row              GPUComputeRow
		sx, sy, sxx, sxy float64
	}
	by := map[key]*acc{}
	var order []key
	for rows.Next() {
		var b, n int64
		var server, pool string
		var open, high, low, cl, sum, sx, sxx, sxy float64
		if err := rows.Scan(&b, &server, &pool, &n, &open, &high, &low, &cl, &sum, &sx, &sxx, &sxy); err != nil {
			return nil, err
		}
		k := key{(b / bucketMS) * bucketMS, server, pool}
		a := by[k]
		if a == nil {
			a = &acc{row: GPUComputeRow{BucketTS: k.bucket, Server: server, Pool: pool, Open: open, High: high, Low: low}}
			by[k] = a
			order = append(order, k)
		}
		// Re-base the tier row's x (minutes from ITS start) onto the bucket's.
		c, fn := float64(b-k.bucket)/60_000, float64(n)
		a.row.N += n
		a.row.Close = cl
		a.row.High = max(a.row.High, high)
		a.row.Low = min(a.row.Low, low)
		a.sy += sum
		a.sx += sx + fn*c
		a.sxx += sxx + 2*c*sx + fn*c*c
		a.sxy += sxy + c*sum
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]GPUComputeRow, 0, len(order))
	for _, k := range order {
		a := by[k]
		n := float64(a.row.N)
		a.row.Mean = a.sy / n
		if d := n*a.sxx - a.sx*a.sx; a.row.N >= 2 && d > 1e-9 {
			a.row.SlopePerMin = (n*a.sxy - a.sx*a.sy) / d
		}
		out = append(out, a.row)
	}
	return out, nil
}

// LaneDepthRow is one (bucket, group) aggregate of sampled load.
type LaneDepthRow struct {
	BucketTS   int64
	Group      string
	AvgActive  float64
	AvgWaiting float64
	MaxWaiting int64
}

// LaneDepthSeries buckets the lane samples at/after sinceMS into bucketMS
// windows, reporting mean active/waiting and peak waiting per (bucket, group).
func (s *Store) LaneDepthSeries(w Window, bucketMS int64) ([]LaneDepthRow, error) {
	if bucketMS <= 0 {
		bucketMS = 3600_000
	}
	wWhere, wArgs := w.ts()
	rows, err := s.db.Query(
		`SELECT (ts / ?) * ? AS bucket, grp,
		        AVG(active), AVG(waiting), MAX(waiting)
		 FROM lane_samples WHERE `+wWhere+`
		 GROUP BY bucket, grp
		 ORDER BY bucket, grp`, append([]any{bucketMS, bucketMS}, wArgs...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []LaneDepthRow
	for rows.Next() {
		var r LaneDepthRow
		if err := rows.Scan(&r.BucketTS, &r.Group, &r.AvgActive, &r.AvgWaiting, &r.MaxWaiting); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QuotaCounter is one falloff-counter window's persisted state (P16 durability).
type QuotaCounter struct {
	Backend string
	Label   string
	Used    float64
	AtMS    int64 // unix millis of the last update
}

// SaveQuotaCounter upserts one window's decaying usage level. Called on each
// counter-mode request; the write volume is tiny (free tiers are rate-limited to
// a handful of requests per minute), so per-request persistence is cheap.
func (s *Store) SaveQuotaCounter(backend, label string, used float64, atMS int64) error {
	_, err := s.db.Exec(`
INSERT INTO quota_counter (backend, label, used, at) VALUES (?,?,?,?)
ON CONFLICT(backend, label) DO UPDATE SET used=excluded.used, at=excluded.at`,
		backend, label, used, atMS)
	return err
}

// AddQuotaCounter charges amt to one window IN THE DATABASE and returns the
// level stored afterwards.
//
// A delta, not the level: during a blue-green handoff two processes charge
// the same windows, each from its own in-memory copy. Writing absolute levels
// made the last writer win and dropped the other process's charges; adding in
// one statement makes the row the sum of both. The stored level is decayed to
// atMS first with the same arithmetic as the ledger (limit per durMS leak for
// a falloff window; reset to zero at periodStartMS for a calendar one, which
// is the window's UTC period start, 0 for falloff).
func (s *Store) AddQuotaCounter(backend, label string, amt, limit float64, durMS, periodStartMS, atMS int64) (float64, error) {
	if durMS <= 0 {
		durMS = 1
	}
	var used float64
	err := s.db.QueryRow(`
INSERT INTO quota_counter (backend, label, used, at) VALUES (?1, ?2, ?3, ?4)
ON CONFLICT(backend, label) DO UPDATE SET
  used = (CASE WHEN ?5 > 0
               THEN (CASE WHEN quota_counter.at < ?5 THEN 0.0 ELSE quota_counter.used END)
               ELSE max(0.0, quota_counter.used - ?6 * (max(0, ?4 - quota_counter.at) * 1.0 / ?7))
          END) + excluded.used,
  at = max(quota_counter.at, excluded.at)
RETURNING used`,
		backend, label, amt, atMS, periodStartMS, limit, durMS).Scan(&used)
	return used, err
}

// RaiseQuotaCounter lifts a calendar window's stored level to at least floor
// for the period starting at periodStartMS and returns the level stored
// afterwards. Never lowers it: the same max another process would apply.
func (s *Store) RaiseQuotaCounter(backend, label string, floor float64, periodStartMS, atMS int64) (float64, error) {
	var used float64
	err := s.db.QueryRow(`
INSERT INTO quota_counter (backend, label, used, at) VALUES (?1, ?2, ?3, ?4)
ON CONFLICT(backend, label) DO UPDATE SET
  used = max(CASE WHEN quota_counter.at < ?5 THEN 0.0 ELSE quota_counter.used END, excluded.used),
  at = max(quota_counter.at, excluded.at)
RETURNING used`,
		backend, label, floor, atMS, periodStartMS).Scan(&used)
	return used, err
}

// LoadQuotaCounters returns every persisted falloff-counter window, for seeding
// the ledger on startup so a daily budget survives a restart.
func (s *Store) LoadQuotaCounters() ([]QuotaCounter, error) {
	rows, err := s.db.Query(`SELECT backend, label, used, at FROM quota_counter`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []QuotaCounter
	for rows.Next() {
		var c QuotaCounter
		if err := rows.Scan(&c.Backend, &c.Label, &c.Used, &c.AtMS); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ModelPause is one persisted "this is out of service" order. Target is a
// PROCESS key — a served model name, or "extension:<name>".
type ModelPause struct {
	Target     string
	Reason     string
	AtMS       int64
	ResumeAtMS int64 // 0 = indefinite
}

// SavePause upserts a pause. Written once per operator action, so the volume is
// negligible.
func (s *Store) SavePause(target, reason string, atMS, resumeAtMS int64) error {
	_, err := s.db.Exec(`
INSERT INTO model_pause (target, reason, at, resume_at) VALUES (?,?,?,?)
ON CONFLICT(target) DO UPDATE SET reason=excluded.reason, at=excluded.at, resume_at=excluded.resume_at`,
		target, reason, atMS, resumeAtMS)
	return err
}

// DeletePause clears a pause (unpause, or its resume time passing).
func (s *Store) DeletePause(target string) error {
	_, err := s.db.Exec(`DELETE FROM model_pause WHERE target = ?`, target)
	return err
}

// DeleteStalePause clears a pause only if the row is still the one with this
// at and resume_at, so retiring an expired pause cannot remove a fresh row
// written since.
func (s *Store) DeleteStalePause(target string, atMS, resumeAtMS int64) error {
	_, err := s.db.Exec(`DELETE FROM model_pause WHERE target = ? AND at = ? AND resume_at = ?`, target, atMS, resumeAtMS)
	return err
}

// LoadPauses returns every persisted pause, for restoring them at boot BEFORE
// preload — otherwise a paused pinned model warms itself back up on restart.
// Expiry is the caller's job: the manager owns the clock and drops rows whose
// resume time passed while corrallm was down.
func (s *Store) LoadPauses() ([]ModelPause, error) {
	rows, err := s.db.Query(`SELECT target, reason, at, resume_at FROM model_pause`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ModelPause
	for rows.Next() {
		var p ModelPause
		if err := rows.Scan(&p.Target, &p.Reason, &p.AtMS, &p.ResumeAtMS); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SuppressForever is the suppress_until value that never lapses.
const SuppressForever int64 = -1

// WarningPref is one row of warning_pref.
type WarningPref struct {
	Kind            string
	Subject         string
	SuppressUntilMS int64   // 0 = not suppressed; SuppressForever = never lapses
	Threshold       float64 // 0 = the built-in default
}

// SuppressedAt reports whether the suppression is in force at nowMS.
func (p WarningPref) SuppressedAt(nowMS int64) bool {
	return p.SuppressUntilMS == SuppressForever || p.SuppressUntilMS > nowMS
}

// SetWarningSuppress hides one warning until untilMS (SuppressForever for
// good), or lifts the suppression when untilMS is 0. The threshold on the same
// row is kept.
func (s *Store) SetWarningSuppress(kind, subject string, untilMS int64) error {
	if _, err := s.db.Exec(`
INSERT INTO warning_pref (kind, subject, suppress_until) VALUES (?,?,?)
ON CONFLICT(kind, subject) DO UPDATE SET suppress_until=excluded.suppress_until`,
		kind, subject, untilMS); err != nil {
		return err
	}
	return s.dropEmptyWarningPref(kind, subject)
}

// SetWarningThreshold sets what a warning must reach before it is raised, or
// returns it to the built-in default when threshold is 0. A suppression on the
// same row is kept.
func (s *Store) SetWarningThreshold(kind, subject string, threshold float64) error {
	if _, err := s.db.Exec(`
INSERT INTO warning_pref (kind, subject, threshold) VALUES (?,?,?)
ON CONFLICT(kind, subject) DO UPDATE SET threshold=excluded.threshold`,
		kind, subject, threshold); err != nil {
		return err
	}
	return s.dropEmptyWarningPref(kind, subject)
}

func (s *Store) dropEmptyWarningPref(kind, subject string) error {
	_, err := s.db.Exec(`DELETE FROM warning_pref
		WHERE kind = ? AND subject = ? AND suppress_until = 0 AND threshold = 0`, kind, subject)
	return err
}

// WarningPrefs returns every row, lapsed suppressions included: whether a
// suppression is still in force is a question about the clock, and the caller
// owns the clock.
func (s *Store) WarningPrefs() ([]WarningPref, error) {
	rows, err := s.db.Query(`SELECT kind, subject, suppress_until, threshold FROM warning_pref
		ORDER BY kind, subject`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WarningPref
	for rows.Next() {
		var p WarningPref
		if err := rows.Scan(&p.Kind, &p.Subject, &p.SuppressUntilMS, &p.Threshold); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// WarningThreshold is one kind's box-wide threshold, or 0 when none is set.
func (s *Store) WarningThreshold(kind string) (float64, error) {
	var v float64
	err := s.db.QueryRow(`SELECT threshold FROM warning_pref WHERE kind = ? AND subject = ''`, kind).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

// DB exposes the underlying handle for query layers added in later phases.
func (s *Store) DB() *sql.DB { return s.db }

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// BenchResult is one model's aggregate outcome from one bench run.
//
// PromptTokens is the total prompted; CachedTokens is the part that was served
// from the prompt cache. "Tokens processed" for comparison purposes is
// PromptTokens - CachedTokens: charging a model for cache hits would flatter
// whichever model happened to run second on the same fixtures.
type BenchResult struct {
	ID               int64   `json:"id"`
	RunID            string  `json:"runId"`
	Model            string  `json:"model"`
	At               int64   `json:"at"`
	Classes          string  `json:"classes"`
	Stages           int     `json:"stages"`
	StagesPassed     int     `json:"stagesPassed"`
	PromptTokens     int     `json:"promptTokens"`
	CachedTokens     int     `json:"cachedTokens"`
	CompletionTokens int     `json:"completionTokens"`
	WallMS           int64   `json:"wallMs"`
	TokPerSec        float64 `json:"tokPerSec"`
	FootprintMiB     int     `json:"footprintMiB"`
}

// SaveBenchResult upserts one (run, model) aggregate. Re-publishing the same
// pair replaces it, so a re-run or a retried publish cannot double-count.
func (s *Store) SaveBenchResult(ctx context.Context, r BenchResult) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO bench_results
  (run_id, model, at, classes, stages, stages_passed, prompt_tokens, cached_tokens, completion_tokens, wall_ms, tok_per_sec, footprint_mib)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(run_id, model) DO UPDATE SET
  at=excluded.at, classes=excluded.classes, stages=excluded.stages,
  stages_passed=excluded.stages_passed, prompt_tokens=excluded.prompt_tokens,
  cached_tokens=excluded.cached_tokens, completion_tokens=excluded.completion_tokens,
  wall_ms=excluded.wall_ms, tok_per_sec=excluded.tok_per_sec, footprint_mib=excluded.footprint_mib`,
		r.RunID, r.Model, r.At, r.Classes, r.Stages, r.StagesPassed,
		r.PromptTokens, r.CachedTokens, r.CompletionTokens, r.WallMS, r.TokPerSec, r.FootprintMiB)
	return err
}

// LatestBenchResults returns the most recent result per model — the comparison
// view's data. Older runs stay in the table for history but do not compete with
// the current one in a side-by-side.
func (s *Store) LatestBenchResults(ctx context.Context) ([]BenchResult, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT b.id, b.run_id, b.model, b.at, b.classes, b.stages, b.stages_passed,
       b.prompt_tokens, b.cached_tokens, b.completion_tokens, b.wall_ms, b.tok_per_sec, b.footprint_mib
FROM bench_results b
JOIN (SELECT model, MAX(at) AS at FROM bench_results GROUP BY model) m
  ON m.model = b.model AND m.at = b.at
ORDER BY b.model`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanBenchResults(rows)
}

// BenchResultsFor returns a model's history, newest first.
func (s *Store) BenchResultsFor(ctx context.Context, model string, limit int) ([]BenchResult, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, run_id, model, at, classes, stages, stages_passed,
       prompt_tokens, cached_tokens, completion_tokens, wall_ms, tok_per_sec, footprint_mib
FROM bench_results WHERE model = ? ORDER BY at DESC LIMIT ?`, model, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanBenchResults(rows)
}

// BenchProbeResult is one probe's outcome for one model in one run, at one
// residency mode. Stages/StagesPassed are that probe's own stages, so a probe
// score stands on its own rather than being diluted into a run-wide average.
//
// Skipped rows carry SkipReason and zero counts: they say the probe was never a
// candidate (wrong capability or undeclared modality), which is a configuration
// fact and must not read as a capability gap.
type BenchProbeResult struct {
	ID         int64  `json:"id"`
	RunID      string `json:"runId"`
	Model      string `json:"model"`
	At         int64  `json:"at"`
	Probe      string `json:"probe"`
	Class      string `json:"class"`
	Capability string `json:"capability"`
	RunMode    string `json:"runMode"`
	Toolset    string `json:"toolset"`
	ToolFormat string `json:"toolFormat"`
	// Repeat is which re-run of this arm the row is (0-based).
	Repeat           int    `json:"repeat"`
	Stages           int    `json:"stages"`
	StagesPassed     int    `json:"stagesPassed"`
	ChecksPassed     int    `json:"checksPassed"`
	ChecksTotal      int    `json:"checksTotal"`
	Pass             bool   `json:"pass"`
	WallMS           int64  `json:"wallMs"`
	NewPromptTokens  int    `json:"newPromptTokens"`
	CompletionTokens int    `json:"completionTokens"`
	Skipped          bool   `json:"skipped"`
	SkipReason       string `json:"skipReason"`
	Note             string `json:"note"`
}

// SaveBenchProbeResults upserts a batch of probe rows in one transaction.
// Keyed by (run, model, probe, runMode), so a retried publish replaces rather
// than duplicates.
func (s *Store) SaveBenchProbeResults(ctx context.Context, rows []BenchProbeResult) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO bench_probe_results
  (run_id, model, at, probe, class, capability, run_mode, toolset, tool_format,
   repeat, stages, stages_passed, checks_passed, checks_total, pass, wall_ms,
   new_prompt_tokens, completion_tokens, skipped, skip_reason, note)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(run_id, model, probe, run_mode, toolset, tool_format, repeat) DO UPDATE SET
  at=excluded.at, class=excluded.class, capability=excluded.capability,
  stages=excluded.stages, stages_passed=excluded.stages_passed,
  checks_passed=excluded.checks_passed, checks_total=excluded.checks_total,
  pass=excluded.pass, wall_ms=excluded.wall_ms,
  new_prompt_tokens=excluded.new_prompt_tokens,
  completion_tokens=excluded.completion_tokens, skipped=excluded.skipped,
  skip_reason=excluded.skip_reason, note=excluded.note`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, r.RunID, r.Model, r.At, r.Probe, r.Class,
			r.Capability, r.RunMode, r.Toolset, r.ToolFormat, r.Repeat, r.Stages, r.StagesPassed,
			r.ChecksPassed, r.ChecksTotal, boolInt(r.Pass), r.WallMS,
			r.NewPromptTokens, r.CompletionTokens, boolInt(r.Skipped),
			r.SkipReason, r.Note); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// benchProbeResultCols is the column list every bench_probe_results query
// selects. Shared because scanBenchProbeResults reads them POSITIONALLY: a query
// that listed them in its own order would not fail, it would silently populate
// the wrong fields.
const benchProbeResultCols = `id, run_id, model, at, probe, class, capability, run_mode, toolset,
       tool_format, repeat, stages, stages_passed, checks_passed, checks_total, pass, wall_ms,
       new_prompt_tokens, completion_tokens, skipped, skip_reason, note`

// BenchProbeResultsFor returns a model's probe rows. With runID set it scopes to
// that run; empty runID returns the model's most recent run only — the console
// asks "how did the last bench go", and mixing runs would average away the
// regression it is there to show.
func (s *Store) BenchProbeResultsFor(ctx context.Context, model, runID string) ([]BenchProbeResult, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if runID != "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+benchProbeResultCols+`
FROM bench_probe_results WHERE model = ? AND run_id = ?
ORDER BY capability, class, probe, run_mode, toolset, tool_format, repeat`, model, runID)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+benchProbeResultCols+`
FROM bench_probe_results
WHERE model = ? AND run_id = (SELECT run_id FROM bench_probe_results WHERE model = ? ORDER BY at DESC LIMIT 1)
ORDER BY capability, class, probe, run_mode, toolset, tool_format, repeat`, model, model)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanBenchProbeResults(rows)
}

// BenchProbeStage is one stage of one probe arm: what it was asked, what it
// cost, and whether it passed.
type BenchProbeStage struct {
	RunID               string  `json:"runId"`
	Model               string  `json:"model"`
	Probe               string  `json:"probe"`
	RunMode             string  `json:"runMode"`
	Toolset             string  `json:"toolset"`
	ToolFormat          string  `json:"toolFormat"`
	Stage               int     `json:"stage"`
	Prompt              string  `json:"prompt"`
	Pass                bool    `json:"pass"`
	LimitBreached       bool    `json:"limitBreached"`
	Note                string  `json:"note"`
	Turns               int     `json:"turns"`
	ToolCalls           int     `json:"toolCalls"`
	NewPromptTokens     int     `json:"newPromptTokens"`
	CompletionTokens    int     `json:"completionTokens"`
	InvalidArgRetries   int     `json:"invalidArgRetries"`
	JSONErrors          int     `json:"jsonErrors"`
	RepeatedCalls       int     `json:"repeatedCalls"`
	BaitCalls           int     `json:"baitCalls"`
	BrokenIntermediates int     `json:"brokenIntermediates"`
	Compactions         int     `json:"compactions"`
	TokPerSec           float64 `json:"tokPerSec"`
	WallMS              int64   `json:"wallMs"`
	// QueuedMS is time the stage waited on corrallm rather than the model:
	// 429 backoff plus the admission and cold-load waits inside accepted
	// requests. ExecMS is WallMS minus that.
	QueuedMS int64 `json:"queuedMs"`
	ExecMS   int64 `json:"execMs"`
}

// BenchProbeCheck is one assertion's verdict within a stage.
type BenchProbeCheck struct {
	RunID      string `json:"runId"`
	Model      string `json:"model"`
	Probe      string `json:"probe"`
	RunMode    string `json:"runMode"`
	Toolset    string `json:"toolset"`
	ToolFormat string `json:"toolFormat"`
	Stage      int    `json:"stage"`
	Idx        int    `json:"idx"`
	Kind       string `json:"kind"`
	Desc       string `json:"desc"`
	Pass       bool   `json:"pass"`
	Detail     string `json:"detail"`
}

// BenchRun records where a run's on-disk artifacts live.
type BenchRun struct {
	RunID  string `json:"runId"`
	OutDir string `json:"outDir"`
	Host   string `json:"host"`
	At     int64  `json:"at"`
}

// SaveBenchRun upserts a run's artifact location.
func (s *Store) SaveBenchRun(ctx context.Context, r BenchRun) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO bench_runs (run_id, out_dir, host, at) VALUES (?,?,?,?)
ON CONFLICT(run_id) DO UPDATE SET
  out_dir=excluded.out_dir, host=excluded.host, at=excluded.at`,
		r.RunID, r.OutDir, r.Host, r.At)
	return err
}

// BenchRunFor returns a run's artifact location, or ok=false when unknown.
func (s *Store) BenchRunFor(ctx context.Context, runID string) (BenchRun, bool, error) {
	var r BenchRun
	err := s.db.QueryRowContext(ctx,
		`SELECT run_id, out_dir, host, at FROM bench_runs WHERE run_id = ?`, runID).
		Scan(&r.RunID, &r.OutDir, &r.Host, &r.At)
	if err == sql.ErrNoRows {
		return r, false, nil
	}
	return r, err == nil, err
}

// BenchRunSummary is one run as a whole: when it happened and how much of it
// passed, without the caller fetching every row to find out.
type BenchRunSummary struct {
	BenchRun
	Models   int   `json:"models"`
	Probes   int   `json:"probes"`
	Rows     int   `json:"rows"`
	Passed   int   `json:"passed"`
	Skipped  int   `json:"skipped"`
	WallMSum int64 `json:"wallMsSum"`
}

// BenchRuns lists runs newest first.
//
// Runs are enumerated from bench_probe_results rather than bench_runs, because
// the two do not agree: bench_runs records where a run's ARTIFACTS live and is
// only written when a run has an out/ directory, so a published run whose
// artifacts were pruned — or that never wrote any — is absent from it while its
// results sit in the database. Listing from the results means the index shows
// every run there is evidence for, and the artifact row is a left join that
// simply tells you whether transcripts are still on disk.
func (s *Store) BenchRuns(ctx context.Context, limit int) ([]BenchRunSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT r.run_id,
       COALESCE(b.out_dir, ''), COALESCE(b.host, ''),
       COALESCE(b.at, MAX(r.at)) AS at,
       COUNT(DISTINCT r.model), COUNT(DISTINCT r.probe), COUNT(*),
       SUM(CASE WHEN r.pass = 1 THEN 1 ELSE 0 END),
       SUM(CASE WHEN r.skipped = 1 THEN 1 ELSE 0 END),
       COALESCE(SUM(r.wall_ms), 0)
FROM bench_probe_results r
LEFT JOIN bench_runs b ON b.run_id = r.run_id
GROUP BY r.run_id
ORDER BY at DESC
LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []BenchRunSummary{}
	for rows.Next() {
		var v BenchRunSummary
		if err := rows.Scan(&v.RunID, &v.OutDir, &v.Host, &v.At,
			&v.Models, &v.Probes, &v.Rows, &v.Passed, &v.Skipped, &v.WallMSum); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// BenchProbeResultsForRun returns every model's probe rows for one run.
//
// The model-scoped query cannot answer "what did this run do": it needs a model
// up front, so a caller would have to know the participants before it could ask
// who they were.
func (s *Store) BenchProbeResultsForRun(ctx context.Context, runID string) ([]BenchProbeResult, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+benchProbeResultCols+`
FROM bench_probe_results WHERE run_id = ?
ORDER BY model, capability, class, probe, run_mode, toolset, tool_format, repeat`, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanBenchProbeResults(rows)
}

// BenchProbeHistory returns one probe's rows across every model and run.
//
// This is the suite-and-test view: a probe that every model fails is evidence
// about the PROBE, not about the models, and neither the per-model nor the
// per-run query can show that — both slice the other way.
func (s *Store) BenchProbeHistory(ctx context.Context, probe string, limit int) ([]BenchProbeResult, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+benchProbeResultCols+`
FROM bench_probe_results WHERE probe = ?
ORDER BY at DESC, model, run_mode, toolset, tool_format, repeat
LIMIT ?`, probe, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanBenchProbeResults(rows)
}

// SaveBenchProbeStages upserts per-stage detail in one transaction.
func (s *Store) SaveBenchProbeStages(ctx context.Context, rows []BenchProbeStage) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO bench_probe_stages
  (run_id, model, probe, run_mode, toolset, tool_format, stage, prompt, pass,
   limit_breached, note, turns, tool_calls, new_prompt_tokens, completion_tokens,
   invalid_arg_retries, json_errors, repeated_calls, bait_calls,
   broken_intermediates, compactions, tok_per_sec, wall_ms, queued_ms, exec_ms)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(run_id, model, probe, run_mode, toolset, tool_format, stage) DO UPDATE SET
  prompt=excluded.prompt, pass=excluded.pass, limit_breached=excluded.limit_breached,
  note=excluded.note, turns=excluded.turns, tool_calls=excluded.tool_calls,
  new_prompt_tokens=excluded.new_prompt_tokens,
  completion_tokens=excluded.completion_tokens,
  invalid_arg_retries=excluded.invalid_arg_retries, json_errors=excluded.json_errors,
  repeated_calls=excluded.repeated_calls, bait_calls=excluded.bait_calls,
  broken_intermediates=excluded.broken_intermediates,
  compactions=excluded.compactions, tok_per_sec=excluded.tok_per_sec,
  wall_ms=excluded.wall_ms, queued_ms=excluded.queued_ms, exec_ms=excluded.exec_ms`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, r.RunID, r.Model, r.Probe, r.RunMode,
			r.Toolset, r.ToolFormat, r.Stage, r.Prompt, boolInt(r.Pass),
			boolInt(r.LimitBreached), r.Note, r.Turns, r.ToolCalls, r.NewPromptTokens,
			r.CompletionTokens, r.InvalidArgRetries, r.JSONErrors, r.RepeatedCalls,
			r.BaitCalls, r.BrokenIntermediates, r.Compactions, r.TokPerSec,
			r.WallMS, r.QueuedMS, r.ExecMS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveBenchProbeChecks upserts per-check verdicts in one transaction.
func (s *Store) SaveBenchProbeChecks(ctx context.Context, rows []BenchProbeCheck) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO bench_probe_checks
  (run_id, model, probe, run_mode, toolset, tool_format, stage, idx, kind, descr, pass, detail)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(run_id, model, probe, run_mode, toolset, tool_format, stage, idx) DO UPDATE SET
  kind=excluded.kind, descr=excluded.descr, pass=excluded.pass, detail=excluded.detail`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, r.RunID, r.Model, r.Probe, r.RunMode,
			r.Toolset, r.ToolFormat, r.Stage, r.Idx, r.Kind, r.Desc,
			boolInt(r.Pass), r.Detail); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BenchProbeStagesFor returns one probe arm's stages, in order.
func (s *Store) BenchProbeStagesFor(ctx context.Context, runID, model, probe string) ([]BenchProbeStage, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT run_id, model, probe, run_mode, toolset, tool_format, stage, prompt, pass,
       limit_breached, note, turns, tool_calls, new_prompt_tokens, completion_tokens,
       invalid_arg_retries, json_errors, repeated_calls, bait_calls,
       broken_intermediates, compactions, tok_per_sec, wall_ms, queued_ms, exec_ms
FROM bench_probe_stages WHERE run_id = ? AND model = ? AND probe = ?
ORDER BY toolset, tool_format, run_mode, stage`, runID, model, probe)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []BenchProbeStage
	for rows.Next() {
		var r BenchProbeStage
		var pass, breached int
		if err := rows.Scan(&r.RunID, &r.Model, &r.Probe, &r.RunMode, &r.Toolset,
			&r.ToolFormat, &r.Stage, &r.Prompt, &pass, &breached, &r.Note, &r.Turns,
			&r.ToolCalls, &r.NewPromptTokens, &r.CompletionTokens, &r.InvalidArgRetries,
			&r.JSONErrors, &r.RepeatedCalls, &r.BaitCalls, &r.BrokenIntermediates,
			&r.Compactions, &r.TokPerSec, &r.WallMS, &r.QueuedMS, &r.ExecMS); err != nil {
			return nil, err
		}
		r.Pass, r.LimitBreached = pass != 0, breached != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// BenchProbeChecksFor returns one probe arm's checks, in stage then declared order.
func (s *Store) BenchProbeChecksFor(ctx context.Context, runID, model, probe string) ([]BenchProbeCheck, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT run_id, model, probe, run_mode, toolset, tool_format, stage, idx, kind, descr, pass, detail
FROM bench_probe_checks WHERE run_id = ? AND model = ? AND probe = ?
ORDER BY toolset, tool_format, run_mode, stage, idx`, runID, model, probe)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []BenchProbeCheck
	for rows.Next() {
		var r BenchProbeCheck
		var pass int
		if err := rows.Scan(&r.RunID, &r.Model, &r.Probe, &r.RunMode, &r.Toolset,
			&r.ToolFormat, &r.Stage, &r.Idx, &r.Kind, &r.Desc, &pass, &r.Detail); err != nil {
			return nil, err
		}
		r.Pass = pass != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestBenchProbeResults returns every model's most recent run's probe rows —
// the cross-model comparison's data.
//
// Latest-per-model rather than latest-overall: models are benched at different
// times, and scoping to one run id would silently drop every model that was not
// in it, which reads as "no data" rather than "not in that run".
func (s *Store) LatestBenchProbeResults(ctx context.Context) ([]BenchProbeResult, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT b.id, b.run_id, b.model, b.at, b.probe, b.class, b.capability, b.run_mode,
       b.toolset, b.tool_format, b.repeat, b.stages, b.stages_passed, b.checks_passed,
       b.checks_total, b.pass, b.wall_ms, b.new_prompt_tokens, b.completion_tokens,
       b.skipped, b.skip_reason, b.note
FROM bench_probe_results b
JOIN (SELECT model, MAX(at) AS at FROM bench_probe_results GROUP BY model) m
  ON m.model = b.model AND m.at = b.at
ORDER BY b.capability, b.model, b.probe, b.run_mode, b.toolset, b.tool_format, b.repeat`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanBenchProbeResults(rows)
}

func scanBenchProbeResults(rows *sql.Rows) ([]BenchProbeResult, error) {
	var out []BenchProbeResult
	for rows.Next() {
		var r BenchProbeResult
		var pass, skipped int
		if err := rows.Scan(&r.ID, &r.RunID, &r.Model, &r.At, &r.Probe, &r.Class,
			&r.Capability, &r.RunMode, &r.Toolset, &r.ToolFormat, &r.Repeat, &r.Stages,
			&r.StagesPassed, &r.ChecksPassed, &r.ChecksTotal, &pass, &r.WallMS,
			&r.NewPromptTokens, &r.CompletionTokens, &skipped, &r.SkipReason,
			&r.Note); err != nil {
			return nil, err
		}
		r.Pass, r.Skipped = pass != 0, skipped != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanBenchResults(rows *sql.Rows) ([]BenchResult, error) {
	var out []BenchResult
	for rows.Next() {
		var r BenchResult
		if err := rows.Scan(&r.ID, &r.RunID, &r.Model, &r.At, &r.Classes, &r.Stages, &r.StagesPassed,
			&r.PromptTokens, &r.CachedTokens, &r.CompletionTokens, &r.WallMS, &r.TokPerSec, &r.FootprintMiB); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// BackendRefusal is one backend that is refusing outright, and since when.
//
// "Refusing" means a hard failure — 401, 402, 403 — the provider saying no in a
// way that retrying cannot fix: an expired key, an unpaid account, a revoked
// permission. A 429 is not one of these; that is the provider working as sold.
type BackendRefusal struct {
	Backend string
	SinceMS int64 // first refusal in this run
	LastMS  int64 // most recent
	Count   int64
	Status  int // the most recent refusal's HTTP status
}

// NoteBackendRefusal records that a backend refused, starting the clock on the
// first one and only advancing it after.
//
// `since` is deliberately left alone on conflict: the question this exists to
// answer is "how long has this been broken", and touching `since` on every
// refusal would answer "when did it last fail", which the log already covers.
func (s *Store) NoteBackendRefusal(backend string, status int, atMS int64) error {
	_, err := s.db.Exec(
		`INSERT INTO backend_refusal (backend, since, last, count, status)
		 VALUES (?, ?, ?, 1, ?)
		 ON CONFLICT(backend) DO UPDATE SET
		   last = excluded.last, count = backend_refusal.count + 1, status = excluded.status`,
		backend, atMS, atMS, status)
	return err
}

// ClearBackendRefusal forgets a backend's refusal streak, called when it serves
// again. Deleting rather than zeroing keeps the table a list of what is broken
// now.
func (s *Store) ClearBackendRefusal(backend string) error {
	_, err := s.db.Exec(`DELETE FROM backend_refusal WHERE backend = ?`, backend)
	return err
}

// RefusingBackends lists what is currently refusing, longest-broken first —
// which is the order they matter in, since a rung that died a week ago is a
// different problem from one that died in the last minute.
func (s *Store) RefusingBackends() ([]BackendRefusal, error) {
	rows, err := s.db.Query(
		`SELECT backend, since, last, count, status FROM backend_refusal ORDER BY since ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []BackendRefusal
	for rows.Next() {
		var b BackendRefusal
		if err := rows.Scan(&b.Backend, &b.SinceMS, &b.LastMS, &b.Count, &b.Status); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
