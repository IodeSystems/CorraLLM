package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Tool build history.
//
// The Builder keeps the running job and the last finished one in memory, which
// is right for a live modal and useless the moment the daemon restarts — and
// this daemon restarts on every deploy. "Did that build work?" is asked hours
// later, usually after several restarts, and the in-memory answer is gone by
// then. So a build is also a historical fact, like a bench run and unlike a
// capability verdict.
//
// The log is stored WITH the row rather than in a side table. It is the reason
// anybody opens an old build, it is bounded by the ring the Builder already
// keeps, and splitting it would buy a join for no benefit.
const toolBuildSchema = `
CREATE TABLE IF NOT EXISTS tool_build (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    tool        TEXT    NOT NULL,
    host        TEXT    NOT NULL,
    status      TEXT    NOT NULL,            -- running | ok | failed | interrupted
    started_at  INTEGER NOT NULL,            -- unix millis
    finished_at INTEGER NOT NULL DEFAULT 0,  -- 0 while running
    skipped     INTEGER NOT NULL DEFAULT 0,  -- stamp matched; nothing compiled
    version     TEXT    NOT NULL DEFAULT '',
    stamp       TEXT    NOT NULL DEFAULT '',
    error       TEXT    NOT NULL DEFAULT '',
    log         TEXT    NOT NULL DEFAULT '',
    runner      TEXT    NOT NULL DEFAULT ''   -- corrallm version that ran the build
);
CREATE INDEX IF NOT EXISTS idx_tool_build_started ON tool_build(started_at);
CREATE INDEX IF NOT EXISTS idx_tool_build_target ON tool_build(tool, host, started_at);

`

// Tool holds: a request that the scheduled swap of a tool wait for a while.
//
// A separate table from tool_build because it holds a different fact with a
// different lifetime: a build row is a record of something that happened and is
// pruned by age, while a hold is a request that is still in force and is swept
// the moment it expires. Keeping them apart is what lets a hold be answered by
// one query on the hot path — the watcher asks "is anything holding this tool"
// once per slot, not by scanning build history.
const toolHoldSchema = `
CREATE TABLE IF NOT EXISTS tool_hold (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    tool       TEXT    NOT NULL,
    host       TEXT    NOT NULL,             -- a server name, or HostEvery
    holder     TEXT    NOT NULL DEFAULT '',  -- who took it
    reason     TEXT    NOT NULL DEFAULT '',
    taken_at   INTEGER NOT NULL,             -- unix millis
    expires_at INTEGER NOT NULL              -- unix millis; always finite
);
CREATE INDEX IF NOT EXISTS idx_tool_hold_tool ON tool_hold(tool, host);
`

// HostEvery is the host value of a hold standing on every host declaring the
// tool. It is a phrase that cannot collide with a server name, and it is what
// `tools list` prints for a general hold.
const HostEvery = "every host"

// ToolHold is one standing hold: a request that the daily scheduled swap for
// a tool wait, taken by whoever needs the engine stable (a benchmark driver,
// an operator) and always self-expiring.
//
// The hold is a stored fact, not an in-memory one, because it has to survive
// the daemon restart (this daemon restarts on every deploy — a hold that died
// with the process would swap mid-benchmark anyway) and be visible to the CLI,
// which is a different process.
type ToolHold struct {
	ID        int64
	Tool      string
	// Host scopes the hold to one host, or HostEvery for every host
	// declaring the tool. It is never the empty string: `tools list` prints
	// the scope in a table cell, and a blank cell reads as a rendering bug
	// rather than as "everywhere". Callers that pass "" are read as HostEvery.
	Host      string
	Holder    string
	Reason    string
	TakenAt   time.Time
	ExpiresAt time.Time
}

// ToolBuild is one persisted build.
type ToolBuild struct {
	ID         int64
	Tool       string
	Host       string
	Status     string
	StartedAt  time.Time
	FinishedAt time.Time
	Skipped    bool
	Version    string
	Stamp      string
	Error      string
	Log        string
	// Runner is the corrallm version that ran the build, "" for rows from
	// before it was recorded.
	Runner string
}

// maxBuildLogBytes caps what is written per build.
//
// A CUDA build emits megabytes, nearly all of it nvcc warnings about somebody
// else's headers, and the tail is what diagnoses a failure. Storing the whole
// thing would put tens of megabytes of noise in a database whose whole point is
// being small.
const maxBuildLogBytes = 256 * 1024

// StartToolBuild records a build as it begins and returns its row id.
//
// Written at START, not only at completion, so a build killed by a restart
// leaves evidence. Without it, deploying mid-build makes twenty minutes of work
// vanish with no trace that it ever ran.
func (s *Store) StartToolBuild(ctx context.Context, tool, host string, at time.Time) (int64, error) {
	return s.StartToolBuildBy(ctx, tool, host, "", at)
}

// StartToolBuildBy is StartToolBuild recording which corrallm version runs it.
func (s *Store) StartToolBuildBy(ctx context.Context, tool, host, runner string, at time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO tool_build (tool, host, status, started_at, runner) VALUES (?, ?, 'running', ?, ?)`,
		tool, host, at.UnixMilli(), runner)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishToolBuild records the outcome.
func (s *Store) FinishToolBuild(ctx context.Context, id int64, b ToolBuild) error {
	log := b.Log
	if len(log) > maxBuildLogBytes {
		// Keep the TAIL: cmake's error is within a few lines of the end, and a
		// truncated head loses exactly the part worth reading.
		log = "… earlier output trimmed …\n" + log[len(log)-maxBuildLogBytes:]
	}
	skipped := 0
	if b.Skipped {
		skipped = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE tool_build SET status=?, finished_at=?, skipped=?, version=?, stamp=?, error=?, log=? WHERE id=?`,
		b.Status, b.FinishedAt.UnixMilli(), skipped, b.Version, b.Stamp, b.Error, log, id)
	return err
}

// InterruptStaleToolBuilds marks builds still flagged running as interrupted.
//
// Called at startup. A build is a child of this process, so a restart kills it
// — a row left saying "running" would be a lie that never resolves, and the UI
// would show a spinner for a build that died days ago.
func (s *Store) InterruptStaleToolBuilds(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE tool_build SET status='interrupted', finished_at=?, error=?
		 WHERE status='running'`,
		time.Now().UnixMilli(),
		"the daemon restarted while this build was running, which kills it")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecentToolBuilds returns the most recent builds, newest first. Optionally
// scoped to one tool/host pair; empty strings mean "any".
func (s *Store) RecentToolBuilds(ctx context.Context, tool, host string, limit int) ([]ToolBuild, error) {
	if limit <= 0 {
		limit = 20
	}
	q := `SELECT id, tool, host, status, started_at, finished_at, skipped, version, stamp, error, runner
	      FROM tool_build`
	var where []string
	var args []any
	if strings.TrimSpace(tool) != "" {
		where = append(where, "tool = ?")
		args = append(args, tool)
	}
	if strings.TrimSpace(host) != "" {
		where = append(where, "host = ?")
		args = append(args, host)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY started_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []ToolBuild
	for rows.Next() {
		var b ToolBuild
		var started, finished, skipped int64
		if err := rows.Scan(&b.ID, &b.Tool, &b.Host, &b.Status, &started, &finished,
			&skipped, &b.Version, &b.Stamp, &b.Error, &b.Runner); err != nil {
			return nil, err
		}
		b.StartedAt = time.UnixMilli(started)
		if finished > 0 {
			b.FinishedAt = time.UnixMilli(finished)
		}
		b.Skipped = skipped != 0
		out = append(out, b)
	}
	return out, rows.Err()
}

// ToolBuildLog returns one build's captured output.
//
// Separate from the listing on purpose: a history table of twenty builds would
// otherwise carry twenty logs, which is megabytes to render a list of dates.
func (s *Store) ToolBuildLog(ctx context.Context, id int64) (string, error) {
	var log string
	err := s.db.QueryRowContext(ctx, `SELECT log FROM tool_build WHERE id = ?`, id).Scan(&log)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return log, err
}

// holdHost normalises a host scope to what is stored: an empty scope means
// every host, and is stored as HostEvery so the stored value is never blank.
func holdHost(host string) string {
	if strings.TrimSpace(host) == "" {
		return HostEvery
	}
	return host
}

// TakeToolHold records a hold deferring the scheduled swap of a tool.
//
// The expiry is always finite: a hold that never expires is the daily update
// switched off, which is precisely what a hold exists to avoid being. An empty
// host scopes the hold to every host declaring the tool.
func (s *Store) TakeToolHold(ctx context.Context, tool, host, holder, reason string, until time.Time) (int64, error) {
	if strings.TrimSpace(tool) == "" {
		return 0, fmt.Errorf("hold needs a tool")
	}
	if until.IsZero() || !until.After(time.Now()) {
		return 0, fmt.Errorf("hold expiry %s is not in the future", until.Format(time.RFC3339))
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO tool_hold (tool, host, holder, reason, taken_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		tool, holdHost(host), holder, reason, time.Now().UnixMilli(), until.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ActiveToolHolds returns the standing holds, soonest to expire first.
//
// Expired rows are swept on the way: a hold is only ever a request to defer,
// so its past expiry has already answered — the watcher acts on that — and
// leaving the rows to accumulate would make `tools list` render holds that
// ended hours ago.
func (s *Store) ActiveToolHolds(ctx context.Context) ([]ToolHold, error) {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM tool_hold WHERE expires_at <= ?`, time.Now().UnixMilli()); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tool, host, holder, reason, taken_at, expires_at
		   FROM tool_hold ORDER BY expires_at ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ToolHold
	for rows.Next() {
		var h ToolHold
		var taken, until int64
		if err := rows.Scan(&h.ID, &h.Tool, &h.Host, &h.Holder, &h.Reason, &taken, &until); err != nil {
			return nil, err
		}
		h.TakenAt = time.UnixMilli(taken)
		h.ExpiresAt = time.UnixMilli(until)
		out = append(out, h)
	}
	return out, rows.Err()
}

// ToolHoldStanding reports the standing hold on a tool on a host, if any.
//
// A host-specific hold and a general one both count; the more specific one
// wins when both stand, so a caller rendering "the hold on this tool here"
// names the one that was actually taken for this box.
func (s *Store) ToolHoldStanding(ctx context.Context, tool, host string) (ToolHold, bool, error) {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM tool_hold WHERE tool = ? AND expires_at <= ?`, tool, time.Now().UnixMilli()); err != nil {
		return ToolHold{}, false, err
	}
	general := holdHost("")
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tool, host, holder, reason, taken_at, expires_at
		   FROM tool_hold
		  WHERE tool = ? AND (host = ? OR host = ?)
		  ORDER BY (host = ?) DESC, expires_at ASC`,
		tool, general, host, host)
	if err != nil {
		return ToolHold{}, false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return ToolHold{}, false, err
		}
		return ToolHold{}, false, nil
	}
	var h ToolHold
	var taken, until int64
	if err := rows.Scan(&h.ID, &h.Tool, &h.Host, &h.Holder, &h.Reason, &taken, &until); err != nil {
		return ToolHold{}, false, err
	}
	h.TakenAt = time.UnixMilli(taken)
	h.ExpiresAt = time.UnixMilli(until)
	return h, true, nil
}

// CancelToolHold lifts a standing hold by id, before its expiry.
//
// The id is what identifies it: two holds on the same tool may legitimately
// stand (one general, one host-specific), and "cancel the hold" naming neither
// would cancel the wrong one.
func (s *Store) CancelToolHold(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tool_hold WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return fmt.Errorf("no hold %d", id)
	}
	return err
}

// PruneToolBuilds keeps the newest `keep` rows and deletes the rest.
func (s *Store) PruneToolBuilds(ctx context.Context, keep int) (int64, error) {
	if keep <= 0 {
		keep = 100
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM tool_build WHERE id NOT IN (
		    SELECT id FROM tool_build ORDER BY started_at DESC LIMIT ?
		 )`, keep)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
