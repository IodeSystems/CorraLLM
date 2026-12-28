// Package proxy is corrallm's OpenAI-compatible passthrough. It resolves the
// served model and caller group from a request, acquires a fairshare slot
// (sched), ensures the backend is ready (proc), reverse-proxies to it, and logs
// the request. Saturation yields 429 + informative backoff.
//
// It routes a served model to its FIRST backend only; ordered-list fall-through
// across types is P3 — this package is the request edge those phases wrap.
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	shim "github.com/iodesystems/openai-claude-api-shim"

	"github.com/iodesystems/corrallm/internal/alert"
	"github.com/iodesystems/corrallm/internal/cacheattr"
	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/cost"
	"github.com/iodesystems/corrallm/internal/events"
	"github.com/iodesystems/corrallm/internal/freeroster"
	"github.com/iodesystems/corrallm/internal/metrics"
	"github.com/iodesystems/corrallm/internal/priceref"
	"github.com/iodesystems/corrallm/internal/proc"
	"github.com/iodesystems/corrallm/internal/quota"
	"github.com/iodesystems/corrallm/internal/sched"
	"github.com/iodesystems/corrallm/internal/slotcache"
	"github.com/iodesystems/corrallm/internal/store"
)

// Proxy is the inference edge handler.
type Proxy struct {
	// cfg is swapped wholesale on reload; read it through p.config(), never as a
	// bare field, or the atomic is defeated. See proc.Manager.cfg.
	cfg    atomic.Pointer[config.Config]
	mgr    *proc.Manager
	sched  *sched.Scheduler
	store  *store.Store
	cost   *cost.Model
	events *events.Broker // optional: live UI events (P8-beyond)

	// children is the child-key roster (childkeys.go); seedMu serialises
	// seedQuota, which a config reload and a /v1/keys write can both run.
	children childRoster
	grants   grantBook
	seedMu   sync.Mutex

	// slots keeps one conversation per backend slot on disk (nil = off). See
	// slots.go and internal/slotcache.
	slots *slotcache.Manager

	// thinking keeps the signed thinking blocks of Anthropic conversations for
	// their next tool turn (thinking.go). Bounded LRU; never persists.
	thinking *thinkingStore

	// replay holds each backend build's reasoning-replay verdict, applied on
	// the final hop (replayadapt.go).
	replay replayState
	// thinkingOff: which builds are Basalt, for an "off" request's budget (thinkingoff.go).
	thinkingOff thinkingOffState

	// cacheTracker attributes each local chat turn's prompt-cache misses
	// (P75, conversation.go). nil = off.
	cacheTracker *cacheattr.Tracker
	cachePoller  *cacheattr.Poller

	// slotWarn remembers the last config/detected slot mismatch logged per
	// model, so the warning fires once per change (detectedslots.go).
	slotWarnMu sync.Mutex
	slotWarn   map[string][2]int

	// budgetLog is the last time a reasoning-budget line was logged per
	// kind+key+model (budgetLogEvery).
	budgetLog sync.Map

	// slotAff is the per-model llama.cpp slot occupancy for slot affinity
	// (P75 N9, slotaffinity.go). Used only for models with slotAffinity on.
	slotAff slotAssigner

	started int64 // unix seconds at construction — the catalog's "created"

	requestTimeout     time.Duration                          // 0 = no corrallm-imposed deadline (defer to client + backend)
	capturePayloads    bool                                   // capture req/resp payloads onto the activity row (P10b)
	trustedCaller      func(r *http.Request, key string) bool // passes credential allowlists; see SetTrustedCaller
	requestFiler       func(r *http.Request) config.Filer     // who is filing an access request; see SetRequestFiler
	priorityCaller     func(key string) bool                  // heads the admission queue; see SetPriorityCaller
	alert              *alert.Notifier                        // operator push alerts; nil drops them
	realtimeIdle       time.Duration                          // 0 = no idle reap of a realtime ws session (P9e)
	realtimeMaxSession time.Duration                          // 0 = no max-duration reap of a realtime ws session (P9e)
	convertEnabled     bool                                   // master switch for chat attachment ingestion (P13)
	convertGlobal      config.ConvertConfig                   // global default; per-model `convert:` overrides it

	rrMu sync.Mutex
	rr   map[string]uint64 // per-served-model round-robin counter

	// inflight is the live-request registry (see inflight.go): what the box is
	// doing right now, as opposed to the activity log's finished requests.
	inflightMu  sync.Mutex
	inflight    map[int64]*inflightEntry
	inflightSeq int64

	// successor is where a draining process forwards what it will not serve
	// (handoff.go); nil until it hands over.
	successor atomic.Pointer[url.URL]
	handing   atomic.Int64 // requests being forwarded to it now
	// successorToken is stamped on forwards; predecessorToken is what a
	// forward to this process must carry to be believed (handedWait).
	successorToken   atomic.Pointer[string]
	predecessorToken atomic.Pointer[string]

	// quota is the P16 free-tier budget ledger: it learns each remote backend's
	// remaining rate-limit budget from the X-Ratelimit-* headers on its responses.
	quota *quota.Ledger
	// roster holds each provider's currently-free model set (P16e), refreshed
	// periodically so a churned-out free model is skipped proactively.
	roster *freeroster.Roster

	// refusing mirrors the backend_refusal table so clearing a streak costs a
	// map lookup on the hot path instead of a DELETE on every served request.
	// The table is the truth; this is the index that keeps consulting it cheap.
	refusingMu sync.Mutex
	refusing   map[string]bool

	// caps is the capability-record registry (capability.go, P73).
	caps capRegistry
}

// noteRefusal records that a backend refused outright (401/402/403), starting
// the clock the first time.
//
// Separate from the ledger's hard-fail counter, which exists to space out
// retries and clears on any success: that answers "how hard should I back off",
// this answers "how long has this rung been dead". The ledger's count also
// lives only in memory, so a restart forgot it — which is how a backend refused
// for five days without anything saying so.
func (p *Proxy) noteRefusal(backend string, status int) {
	if p.store == nil {
		return
	}
	p.refusingMu.Lock()
	if p.refusing == nil {
		p.refusing = map[string]bool{}
	}
	was := p.refusing[backend]
	p.refusing[backend] = true
	p.refusingMu.Unlock()
	if !was {
		p.alert.Send("refusing/"+backend, backend+" refused a request",
			fmt.Sprintf("**%s** answered **%d** (%s). corrallm will not report it again until it serves.",
				backend, status, http.StatusText(status)), "warning")
	}
	if err := p.store.NoteBackendRefusal(backend, status, time.Now().UnixMilli()); err != nil {
		slog.Warn("could not record backend refusal", "backend", backend, "err", err)
	}
}

// clearRefusal forgets a backend's streak once it serves again. A no-op — and
// no database work — for the overwhelming majority of requests, which are from
// backends that were never refusing.
func (p *Proxy) clearRefusal(backend string) {
	if p.store == nil {
		return
	}
	p.refusingMu.Lock()
	was := p.refusing[backend]
	if was {
		delete(p.refusing, backend)
	}
	p.refusingMu.Unlock()
	if !was {
		return
	}
	p.alert.Forget("refusing/" + backend)
	p.alert.Send("serving/"+backend, backend+" is serving again", "**"+backend+"** answered a request successfully.", "white_check_mark")
	if err := p.store.ClearBackendRefusal(backend); err != nil {
		slog.Warn("could not clear backend refusal", "backend", backend, "err", err)
	}
}

// loadRefusals primes the in-memory mirror from the table at boot, so a streak
// that began before a restart is still cleared by the first success after it.
func (p *Proxy) loadRefusals() {
	if p.store == nil {
		return
	}
	rows, err := p.store.RefusingBackends()
	if err != nil {
		slog.Warn("could not load backend refusals", "err", err)
		return
	}
	p.refusingMu.Lock()
	defer p.refusingMu.Unlock()
	p.refusing = make(map[string]bool, len(rows))
	for _, r := range rows {
		p.refusing[r.Backend] = true
	}
}

// RosterSnapshot returns each provider's currently-free model roster (P16e).
func (p *Proxy) RosterSnapshot() []freeroster.ProviderView {
	if p.roster == nil {
		return nil
	}
	return p.roster.Snapshot()
}

// HasRosterRefresh reports whether any backend opted into roster refresh, so the
// poller is only started when it has work.
func (p *Proxy) HasRosterRefresh() bool {
	for _, m := range p.config().Models {
		if m.FreeTier != nil && m.FreeTier.Refresh {
			return true
		}
	}
	// A virtual pool rides the same loop, and needs it even when nothing is
	// declared: the pool's entire membership comes from the refresh, so without
	// this the loop never starts and the pool is permanently empty.
	return len(p.config().VirtualTargets()) > 0 || len(p.config().PassthroughTargets()) > 0
}

// RefreshRoster does one refresh pass: for each refresh-opted backend, pull its
// provider's /v1/models, record the free set, and mark the backend stale if its
// own model has churned out of it (so the selector routes around it). A fetch
// error leaves the prior roster and staleness untouched — a transient failure
// must not strand every free model.
func (p *Proxy) RefreshRoster(ctx context.Context) {
	if p.roster == nil {
		return
	}
	hc := &http.Client{Timeout: 20 * time.Second}
	for name, m := range p.config().Models {
		if m.FreeTier == nil || !m.FreeTier.Refresh {
			continue
		}
		tgt, err := m.ProxyTarget()
		if err != nil {
			continue
		}
		provider := m.FreeTier.Provider
		if provider == "" {
			provider = name
		}
		modelsURL := strings.TrimRight(tgt.URL.String(), "/") + tgt.BasePath + "/v1/models"
		free, ferr := freeroster.FetchFree(ctx, hc, modelsURL, tgt.Headers)
		p.roster.Set(provider, free, ferr, time.Now())
		if ferr != nil {
			slog.Warn("roster refresh failed", "provider", provider, "err", ferr)
			continue
		}
		isFree, known := p.roster.Has(provider, tgt.Model)
		if known && !isFree {
			p.quota.SetStale(name, true)
			slog.Warn("free model churned out of roster — marking stale", "backend", name, "model", tgt.Model)
		} else {
			p.quota.SetStale(name, false)
		}
	}
	p.refreshVirtual(ctx, hc)
	p.refreshPassthrough(ctx, hc)
}

// refreshPassthrough serves every row of each passthrough provider's catalogue,
// one contribution per (provider, credential), because each key sees its own
// list. A fetch error keeps that credential's last rows: an outage must not
// take models away that were serving a minute ago.
func (p *Proxy) refreshPassthrough(ctx context.Context, hc *http.Client) {
	cfg := p.config()
	for _, t := range cfg.PassthroughTargets() {
		if t.Target.AuthTokenCommand != "" {
			// The token is minted per request; a catalogue read has no hook for it.
			slog.Warn("passthrough: a credential with authTokenCommand cannot list its catalogue", "provider", t.Provider, "credential", t.Credential)
			continue
		}
		modelsURL := strings.TrimRight(t.Target.URL.String(), "/") + t.Target.BasePath + "/v1/models"
		cat, err := freeroster.FetchCatalog(ctx, hc, modelsURL, t.Target.Headers)
		if err != nil {
			slog.Warn("passthrough: catalogue fetch failed", "provider", t.Provider, "credential", t.Credential, "err", err)
			continue
		}
		models := make(map[string]config.Model, len(cat))
		unpriced := 0
		for _, e := range cat {
			served, m, ok := cfg.PassthroughModelFor(t, config.CatalogRow{ID: e.ID, Free: e.Free, PromptUSD: e.PromptUSD, CompletionUSD: e.CompletionUSD})
			if !ok {
				unpriced++
				continue
			}
			models[served] = m
		}
		cfg.SetDiscoveredFor(t.Provider, t.Credential, models)
		slog.Info("passthrough refreshed", "provider", t.Provider, "credential", t.Credential,
			"models", len(models), "unpriced_left_out", unpriced)
	}
}

// poolCandidate is one catalogue row and the (virtual, source, credential) it
// came from.
type poolCandidate struct {
	Target config.VirtualTarget
	Entry  freeroster.Entry
}

// selectPool applies a pool's filter and cap across every member's rows at
// once. Pure and deterministic, so it is unit-tested without any network.
//
// The cap is filled ROUND-ROBIN across members, each member's rows ordered by
// context descending. A single global sort was the obvious thing and it was
// wrong: it ranks on a field members do not all report. DeepInfra's /v1/models
// carries neither pricing nor context_length — 185 rows, every one of them
// context 0 — so under a global sort it lands at the bottom and any cap
// excludes it entirely. That is the same "one member crowds out the rest"
// failure the global cap existed to prevent, arriving through the ordering
// instead of the counting.
//
// Round-robin gives every member a fair share of a capped pool and degrades
// sanely when a member reports nothing useful to rank by.
func selectPool(cands []poolCandidate, spec *config.Virtual) []poolCandidate {
	f := spec.Filter
	bySource := map[string][]poolCandidate{}
	var sources []string
	for _, c := range cands {
		e := c.Entry
		if !f.Admits(e.ID, e.Free, e.InputModality, e.OutputModality, e.ContextLength) {
			continue
		}
		if _, seen := bySource[c.Target.Source]; !seen {
			sources = append(sources, c.Target.Source)
		}
		bySource[c.Target.Source] = append(bySource[c.Target.Source], c)
	}
	// Sources in a fixed order, and each source's rows largest-window first, so
	// a pool assembled from maps is reproducible between refreshes — routing
	// that reshuffles is routing nobody can reason about.
	sort.Strings(sources)
	for _, s := range sources {
		rows := bySource[s]
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Entry.ContextLength != rows[j].Entry.ContextLength {
				return rows[i].Entry.ContextLength > rows[j].Entry.ContextLength
			}
			return rows[i].Entry.ID < rows[j].Entry.ID
		})
		bySource[s] = rows
	}
	out := make([]poolCandidate, 0, len(cands))
	for round := 0; ; round++ {
		added := false
		for _, s := range sources {
			rows := bySource[s]
			if round >= len(rows) {
				continue
			}
			if spec.Limit > 0 && len(out) >= spec.Limit {
				return out
			}
			out = append(out, rows[round])
			added = true
		}
		if !added {
			return out
		}
	}
}

// refreshVirtual rebuilds each virtual extension's pool: fetch every member
// provider's catalogue, keep the rows the pool's filter admits, cap the POOL as
// a whole, and contribute what survives.
//
// One pass per virtual rather than per provider, because the cap is a property
// of the pool. Capping each member separately would let one verbose provider
// crowd out the rest, and "the twelve best free models available to me" is not
// answerable one catalogue at a time.
//
// A fetch error drops only the failing (source, credential) from this round and
// leaves its previous contribution in place: a transient outage at one provider
// must not empty a pool the others are still serving.
func (p *Proxy) refreshVirtual(ctx context.Context, hc *http.Client) {
	byVirtual := map[string][]config.VirtualTarget{}
	var order []string
	for _, vt := range p.config().VirtualTargets() {
		if _, seen := byVirtual[vt.Virtual]; !seen {
			order = append(order, vt.Virtual)
		}
		byVirtual[vt.Virtual] = append(byVirtual[vt.Virtual], vt)
	}
	for _, name := range order {
		targets := byVirtual[name]
		// Every candidate row across every member, tagged with where it came
		// from so the cap can be applied once and the survivors handed back to
		// the right contributor.
		var pool []poolCandidate
		fetched := map[string]bool{} // (source,credential) that answered
		spec := targets[0].Spec
		for _, vt := range targets {
			modelsURL := strings.TrimRight(vt.Target.URL.String(), "/") + vt.Target.BasePath + "/v1/models"
			cat, err := freeroster.FetchCatalog(ctx, hc, modelsURL, vt.Target.Headers)
			if err != nil {
				slog.Warn("virtual pool: member fetch failed", "virtual", name,
					"source", vt.Source, "credential", vt.Credential, "err", err)
				continue
			}
			fetched[vt.Source+"\x00"+vt.Credential] = true
			for _, e := range cat {
				pool = append(pool, poolCandidate{Target: vt, Entry: e})
			}
		}
		pool = selectPool(pool, spec)
		kept := map[string]map[string]config.Model{} // (source,credential) -> models
		for k := range fetched {
			kept[k] = map[string]config.Model{} // answered but contributed nothing
		}
		cfg := p.config()
		for _, c := range pool {
			served, m := cfg.VirtualModelFor(c.Target, c.Entry.ID)
			kept[c.Target.Source+"\x00"+c.Target.Credential][served] = m
		}
		total := 0
		for k, models := range kept {
			source, credential, _ := strings.Cut(k, "\x00")
			cfg.SetVirtualModels(name, source, credential, models)
			total += len(models)
		}
		slog.Info("virtual pool refreshed", "virtual", name, "models", total,
			"members", len(fetched), "of", len(targets))
	}
}

// QuotaSnapshot returns the current free-tier budget ledger (P16), for the
// observability API. Empty until a remote backend has been called.
func (p *Proxy) QuotaSnapshot() []quota.Entry {
	if p.quota == nil {
		return nil
	}
	return p.quota.Snapshot()
}

// Config returns the config in force now, which follows reloads. For background
// jobs that must not hold on to the config they started with.
func (p *Proxy) Config() *config.Config { return p.config() }

// RaiseSpendFloor lifts a budget scope's calendar-window spend to a figure the
// provider billed (see quota.Ledger.RaiseCalendarFloor). Returns the amount
// added; 0 when nothing was raised or the scope has no such window.
func (p *Proxy) RaiseSpendFloor(scope, unit string, usd float64) float64 {
	if p.quota == nil {
		return 0
	}
	return p.quota.RaiseCalendarFloor(scope, config.DimUSD, unit, usd)
}

// New constructs a Proxy.
func New(cfg *config.Config, mgr *proc.Manager, sc *sched.Scheduler, st *store.Store) *Proxy {
	p := &Proxy{mgr: mgr, sched: sc, store: st, cost: cost.NewModel(cfg),
		started: time.Now().Unix(), rr: map[string]uint64{}, capturePayloads: true,
		convertEnabled: true, convertGlobal: config.DefaultConvert(),
		quota: quota.New(), roster: freeroster.New(),
		thinking: newThinkingStore(thinkingStoreCapacity)}
	p.cfg.Store(cfg)
	// Attach durable storage for the falloff counters BEFORE seeding limits, so a
	// counter-mode window resumes its persisted level across a restart instead of
	// resetting to zero and over-sending against the provider's real daily cap.
	if st != nil {
		p.quota.UseStore(quotaCounterStore{st})
	}
	// A refusal streak outlives a restart on purpose — that is the whole point
	// of persisting it — so the mirror has to be primed, or the first success
	// after a restart would not know there was anything to clear.
	p.loadRefusals()
	p.loadCapabilities()
	p.loadChildKeys()
	p.loadGrants()
	p.seedQuota(cfg)
	return p
}

// seedQuota registers every declared budget with the ledger. At construction
// and again on every config change, so an edited limit applies without a
// restart; a window that keeps its label keeps its level.
func (p *Proxy) seedQuota(cfg *config.Config) {
	if p.quota == nil {
		return
	}
	p.seedMu.Lock()
	defer p.seedMu.Unlock()
	declared := map[string]bool{}
	setLimits := func(scope string, ls []config.Limit) {
		declared[scope] = true
		p.quota.SetLimits(scope, ls)
	}
	// Seed the ledger from each free-tier backend's config (P16): a self-cap for
	// header-tracked backends, and the provider limits for counter-mode ones (no
	// rate-limit headers, so budget is counted locally).
	for name, m := range cfg.Models {
		if m.FreeTier == nil {
			continue
		}
		if m.FreeTier.Cap.Requests > 0 || m.FreeTier.Cap.Tokens > 0 {
			p.quota.SetCap(name, m.FreeTier.Cap.Requests, m.FreeTier.Cap.Tokens)
		}
		if len(m.FreeTier.Limits) > 0 {
			setLimits(name, m.FreeTier.Limits)
		}
	}
	// Credential budgets are registered per (provider, credential) rather than
	// per model: one key is one budget however many of its models get routed to.
	// Provider and global budgets sit above them in the same ledger — it does
	// not care what a key means, so the cascade is a loop, not a new mechanism.
	for _, ext := range cfg.Extensions {
		for pn, pv := range ext.Providers {
			for _, cr := range pv.Credentials {
				if len(cr.Limits) > 0 {
					setLimits(cr.ScopeKey(pn), cr.Limits)
				}
			}
			if len(pv.Limits) > 0 {
				setLimits(config.ProviderScopeKey(pn), pv.Limits)
			}
		}
	}
	if len(cfg.Limits) > 0 {
		setLimits(config.GlobalScopeKey, cfg.Limits)
	}
	// Caller allocations (P56): the same ledger, keyed by who is asking rather
	// than by what answers. Child keys' too (childkeys.go).
	for key, kp := range cfg.Keys {
		seedCallerBudgets(setLimits, key, kp.Budgets)
	}
	for _, ck := range p.children.of("") {
		seedCallerBudgets(setLimits, ck.Key, ck.budgets)
	}
	// A scope whose limits were removed stops counting.
	p.quota.DropLimitsExcept(declared)
}

// quotaCounterStore adapts *store.Store to quota.CounterStore, converting the
// unix-millis timestamps the store persists to the time.Time the ledger uses.
type quotaCounterStore struct{ st *store.Store }

func (q quotaCounterStore) AddQuotaCounter(backend, label string, amt, limit float64, dur time.Duration, periodStart, at time.Time) (float64, error) {
	return q.st.AddQuotaCounter(backend, label, amt, limit, dur.Milliseconds(), unixMSOrZero(periodStart), at.UnixMilli())
}

func (q quotaCounterStore) SetQuotaCounter(backend, label string, level float64, at time.Time) error {
	return q.st.SaveQuotaCounter(backend, label, level, at.UnixMilli())
}

func (q quotaCounterStore) RaiseQuotaCounter(backend, label string, floor float64, periodStart, at time.Time) (float64, error) {
	return q.st.RaiseQuotaCounter(backend, label, floor, unixMSOrZero(periodStart), at.UnixMilli())
}

// unixMSOrZero maps the zero time (no calendar period) to 0, not to the
// large negative millis time.Time{}.UnixMilli() is.
func unixMSOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func (q quotaCounterStore) LoadQuotaCounters() ([]quota.PersistedCounter, error) {
	rows, err := q.st.LoadQuotaCounters()
	if err != nil {
		return nil, err
	}
	out := make([]quota.PersistedCounter, len(rows))
	for i, r := range rows {
		out[i] = quota.PersistedCounter{Backend: r.Backend, Label: r.Label, Used: r.Used, At: time.UnixMilli(r.AtMS)}
	}
	return out, nil
}

// payloadCap bounds a captured RESPONSE payload (P10b) — enough to see a reply
// head or an error; binary audio is summarized to a size, never stored raw.
const payloadCap = 4 << 10 // 4 KiB

// reqBodyCap bounds a captured REQUEST payload. Much larger than payloadCap so a
// full agentic request (system + tool schemas + multi-turn history + tool
// results) stays VALID JSON and can be replayed in the console — a 4 KiB
// truncation left it unparseable, so replay fell back to dumping raw text. A
// request over this cap still truncates (replay then degrades to raw), so the
// cap is generous. Env override: CORRALLM_REQBODY_CAP (bytes).
var reqBodyCap = envInt("CORRALLM_REQBODY_CAP", 256<<10) // 256 KiB

// envInt reads a positive integer env var, else the default.
func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// SetCapturePayloads toggles per-request payload capture (P10b). Payloads are
// admin-gated and pruned with the activity log, but they are user data — disable
// this where prompts must not be persisted.
func (p *Proxy) SetCapturePayloads(on bool) { p.capturePayloads = on }

// SetConvert configures chat attachment ingestion (P13): `enabled` is the master
// switch; `global` is the default ConvertConfig (built from flags + the config's
// top-level `convert:`), which a model's own `convert:` block overrides per field.
func (p *Proxy) SetConvert(enabled bool, global config.ConvertConfig) {
	p.convertEnabled = enabled
	p.convertGlobal = global
}

// capturePayload renders a payload for storage: binary bodies become a
// "<content-type, N bytes>" summary (never stored raw); text is truncated to
// `cap` bytes. Returns "" when capture is disabled.
func (p *Proxy) capturePayload(data []byte, binary bool, contentType string, cap int) string {
	if !p.capturePayloads {
		return ""
	}
	if binary {
		ct, _, _ := strings.Cut(contentType, ";")
		if ct = strings.TrimSpace(ct); ct == "" {
			ct = "binary"
		}
		return fmt.Sprintf("<%s, %d bytes>", ct, len(data))
	}
	if len(data) > cap {
		return fmt.Sprintf("%s…(+%d bytes truncated)", data[:cap], len(data)-cap)
	}
	return string(data)
}

// SetAlerter sets where operator alerts go (provider refusals, spend caps).
// nil drops them.
func (p *Proxy) SetAlerter(n *alert.Notifier) { p.alert = n }

// SetTrustedCaller sets who passes every credential allowlist: corrallm's own
// callers (the running benchmark, an admin's dashboard Test tab). Spend limits
// still apply to them. nil = nobody.
func (p *Proxy) SetTrustedCaller(f func(r *http.Request, key string) bool) { p.trustedCaller = f }

// SetPriorityCaller sets whose requests go to the head of a model's admission
// queue (sched.WithPriority): the running benchmark, so contention does not
// distort what it measures. It does not preempt and does not skip limits.
// nil = nobody.
func (p *Proxy) SetPriorityCaller(f func(key string) bool) { p.priorityCaller = f }

// admitCtx is the context a request is admitted under: aged by its ticket, and
// marked priority for a priority caller.
func (p *Proxy) admitCtx(ctx context.Context, r *http.Request, key string) context.Context {
	ctx = agedCtx(ctx, r)
	if p.priorityCaller != nil && p.priorityCaller(key) {
		ctx = sched.WithPriority(ctx)
	}
	return ctx
}

// SetBroker attaches an events broker so the request path can push live updates
// (a new activity record, a "state changed" ping). Optional; nil disables it.
func (p *Proxy) SetBroker(b *events.Broker) { p.events = b }

// SetRequestTimeout sets the max wall-clock corrallm allows one proxied request
// before it cancels the upstream (logged 504). 0 (default) imposes NO corrallm
// deadline — the request lives as long as the client holds the connection and the
// backend keeps it open (the backend's own timeout governs). A short cap here
// turns long-but-valid requests (big prompts, image data) into spurious failures,
// so prefer 0 unless you specifically want a ceiling.
func (p *Proxy) SetRequestTimeout(d time.Duration) { p.requestTimeout = d }

// SetRealtimeTimeouts bounds realtime (/v1/realtime) WebSocket sessions (P9e):
// idle reaps a session after that long with no bytes either way; maxSession caps
// total duration. Either 0 disables that check. A reaped session frees its slot
// and logs 408 with the reason.
func (p *Proxy) SetRealtimeTimeouts(idle, maxSession time.Duration) {
	p.realtimeIdle, p.realtimeMaxSession = idle, maxSession
}

// Mount registers the OpenAI-compatible inference routes plus the untracked
// non-inference passthrough on r. The route set mirrors the OpenAI surface
// corrallm fronts (chat/completions, completions, embeddings, rerank, audio,
// models). The audio routes (P9a) carry a multipart/form-data body whose model
// is a form field, not JSON — handleInference forks on content-type.
func (p *Proxy) Mount(mux interface {
	Handle(pattern string, h http.Handler)
}) {
	// Pool leases for an extension's own process (P78 §7). Authenticated by
	// the extension's lease.token inside the handler; auth.Middleware lets
	// the path through for that reason.
	mux.Handle("/api/v1/leases", http.HandlerFunc(p.handleLeases))
	mux.Handle("/api/v1/leases/*", http.HandlerFunc(p.handleLeases))
	// The one route a cost token opens; everything after this refuses one.
	mux.Handle("/v1/spend", http.HandlerFunc(p.handleSpend))
	mux = spendTokenGuard{mux}
	for _, path := range []string{
		"/v1/chat/completions",
		"/v1/completions",
		"/v1/embeddings",
		"/v1/rerank",
		"/v1/audio/transcriptions", // STT (parakeet); multipart in, JSON/SSE out
		"/v1/audio/translations",   // STT → English; same shape
		"/v1/audio/speech",         // TTS (kokoro); JSON in, binary audio out
		// Text-to-image (P9h). sd-server (stable-diffusion.cpp) already speaks
		// this shape, so corrallm FORWARDS it rather than adapting anything.
		// Mounted here and not as its own edge precisely so it inherits what
		// every other inference route gets: an admission slot, fairshare,
		// residency, cost and an activity row.
		"/v1/images/generations",
		// Segmentation (P78 B2): JSON in (base64 image + prompts), JSON out
		// (COCO RLE masks), served by a hosted extension shim. Same door as
		// image generation; gated on Emits(mask) below.
		"/v1/images/segmentations",
	} {
		mux.Handle(path, http.HandlerFunc(p.handleInference))
	}
	// /v1/realtime (P9e): live transcription over WebSocket. A SEPARATE edge from
	// handleInference — it must NOT buffer the body; it upgrades the connection and
	// proxies bytes both ways for the session's lifetime. Model comes from ?model=.
	mux.Handle("/v1/realtime", http.HandlerFunc(p.handleRealtime))
	// /v1/models is a catalog response synthesized from config, not proxied.
	mux.Handle("/v1/models", http.HandlerFunc(p.handleModels))
	mux.Handle("/v1/models/*", http.HandlerFunc(p.handleModel))
	// /v1/messages/count_tokens (Anthropic's shape) is metadata, not inference —
	// mounted outside handleInference so it never takes an admission slot. See
	// handleCountTokens.
	mux.Handle("/v1/messages/count_tokens", http.HandlerFunc(p.handleCountTokens))
	// /v1/messages: Anthropic's Messages API in front of every model, through
	// the inference walk (messages.go).
	mux.Handle("/v1/messages", http.HandlerFunc(p.handleMessages))
	// /v1/tokenize, /v1/detokenize: vLLM's and llama.cpp's shapes, untracked
	// for the same reason (tokenize.go). Also at the root, where vLLM has them.
	for _, pre := range []string{"/v1", ""} {
		mux.Handle(pre+"/tokenize", http.HandlerFunc(p.handleTokenize))
		mux.Handle(pre+"/detokenize", http.HandlerFunc(p.handleDetokenize))
		// /v1/props?model=: the backend's llama-server /props (props.go). Also
		// at the root, where llama-server has it (ahead of the web UI's "/*").
		mux.Handle(pre+"/props", http.HandlerFunc(p.handleProps))
	}
	// /v1/capabilities is a public, self-describing manifest (endpoints + models by
	// capability + lanes + examples) — point an LLM/client at it to build a
	// compatible client. Synthesized from config; never exposes API keys.
	mux.Handle("/v1/capabilities", http.HandlerFunc(p.handleCapabilities))
	// /v1/reservations lets a keyed caller lease slots on a model for its lane so
	// interactive work has headroom against saturating batch. Short, renewable,
	// auto-expiring. POST create/renew, DELETE release, GET list.
	mux.Handle("/v1/reservations", http.HandlerFunc(p.handleReservations))
	// /v1/cache/class re-classes a session's conversations on the running
	// local backends: a finished session releases them (cacheclass.go).
	mux.Handle("/v1/cache/class", http.HandlerFunc(p.handleCacheClass))
	mux.Handle("/v1/reasoning", http.HandlerFunc(p.handleReasoning))
	// /v1/keys: a configured key mints and manages child keys, each with a
	// share of its allocation (childkeys.go).
	mux.Handle("/v1/keys", http.HandlerFunc(p.handleKeys))
	// /v1/keys/report: the per-child usage report, scoped to the caller
	// (keyreport.go). Mounted before the /v1/keys/* wildcard so it wins.
	mux.Handle("/v1/keys/report", http.HandlerFunc(p.handleKeyReport))
	mux.Handle("/v1/keys/*", http.HandlerFunc(p.handleKeys))
	mux.Handle("/v1/access-requests", http.HandlerFunc(p.handleAccessRequests))
	mux.Handle("/v1/access-requests/*", http.HandlerFunc(p.handleAccessRequests))
	// Non-inference UI/passthrough: /upstream/<model>/… serves UNTRACKED once
	// the backend is up — it must not consume admission/concurrency (the
	// gatedPaths lesson, structural here). No activity log, no scheduling.
	// Wildcard so chi matches the whole subtree.
	mux.Handle("/upstream/*", http.HandlerFunc(p.handleUpstream))
	// Extension APIs (P78 §10): each prefix an extension's `routes:` claims,
	// streamed to it (extapi.go). Mounted from the config at boot: a route
	// added by a reload is served after the next restart.
	for _, route := range p.config().ExtensionRoutes() {
		mux.Handle(route, http.HandlerFunc(p.handleExtensionAPI))
		mux.Handle(route+"/*", http.HandlerFunc(p.handleExtensionAPI))
	}
}

// unknownKeyMsg is the refusal when unknownKeys.allow is false.
const unknownKeyMsg = "unrecognized or missing caller key: this corrallm requires keys to be " +
	"assigned a priority group before it will serve them"

// writeJSONError answers with OpenAI's error envelope, and with a Content-Type
// that says so.
//
// http.Error stamps text/plain on whatever it is given, so every hand-built
// envelope on these paths went out labelled as prose — the body parsed, the
// header said not to try. A client that switches on Content-Type saw a string
// where the contract promises an object.
//
// type is the OpenAI field, not decoration: it and message are what a client
// branches on. param and code stay absent rather than guessed — an absent
// field is honest about what corrallm knows, an empty one is a claim.
func writeJSONError(w http.ResponseWriter, status int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":{"message":`+jsonString(msg)+`,"type":`+jsonString(kind)+`}}`)
}

// handleInference resolves the served model from the JSON body's "model" field,
// ensures its first backend is ready, and reverse-proxies the (buffered) body.
func (p *Proxy) handleInference(w http.ResponseWriter, r *http.Request) {
	// Handed over: the successor serves everything that arrives from now on.
	if p.draining() && p.handOver(w, r, "", nil, 0) {
		return
	}
	// Time this request already spent in a predecessor that handed it over.
	handed := p.handedWait(r)
	// Audio routes (P9a/P9b). STT (transcriptions/translations) takes a multipart
	// upload — raise the body cap for the audio file (parakeet caps it at 25 MiB).
	// TTS (speech) is JSON-in/binary-out, so it keeps the default cap but still
	// meters as audio (by output bytes — see below).
	audio := strings.HasPrefix(r.URL.Path, "/v1/audio/")
	tts := r.URL.Path == "/v1/audio/speech"
	// Text-to-image (P9h): JSON in, JSON out, but the out is megabytes of
	// base64 and carries no usage block — so it is metered and captured like
	// TTS rather than like chat. Default body cap: the request is a prompt and
	// a few numbers.
	image := r.URL.Path == "/v1/images/generations"
	// Segmentation (P78 B2): costed as ONE generated image (the type's
	// imageWhPerImage) per successful request, whatever the prompt count; the
	// body is an image in base64 and the reply is RLE masks, so the capture
	// is summarized on 2xx like images.
	segment := r.URL.Path == "/v1/images/segmentations"
	maxBody := int64(32 << 20)
	if audio && !tts {
		maxBody = 64 << 20
	}
	// Read ONE byte past the cap, so a body that hits it is distinguishable
	// from one that merely ends there.
	//
	// It used to read exactly maxBody and never look. A 76.8 MB wav then
	// reached the backend as a multipart body cut off mid-part, and the caller
	// got `400 "not multipart"` from inside a process it has never heard of —
	// measured on the wire against a real 44-minute hearing. That is the exact
	// late failure this layer exists to remove, and it arrived as a complaint
	// about the wrong thing: the upload was not malformed, it was truncated
	// HERE and then described by somebody else.
	//
	// It matters more now that --transcode-audio-max-seconds is 3600. The two
	// caps bound different bodies — this one what ARRIVES, that one what is
	// PRODUCED — and a duration cap that admits longer audio admits larger
	// uploads to carry it.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	_ = r.Body.Close()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "read body")
		return
	}
	if int64(len(body)) > maxBody {
		msg := fmt.Sprintf("request body is larger than the %d MiB limit on %s", maxBody>>20, r.URL.Path)
		slog.Warn("body over cap", "path", r.URL.Path, "capBytes", maxBody)
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", msg)
		return
	}
	// As it arrived, for a handoff to forward (handOver): everything below
	// may rewrite both, and the successor must see the original.
	arrivedBody, arrivedCT := body, r.Header.Get("Content-Type")
	// Resolve the served model + stream flag. JSON bodies carry both as top-level
	// fields; multipart audio carries them as form fields. The buffered body is
	// replayed to the upstream intact either way.
	served, streaming := resolveRequest(r, body)
	if served == "" {
		http.Error(w, `{"error":{"message":"missing \"model\""}}`, http.StatusBadRequest)
		return
	}
	// Which name was asked for, and the id every row of this request carries
	// (activity.ticket), on every reply from here on — refusals included. The
	// model that answered (HeaderServed) is added in ModifyResponse, once one
	// has. See stampRequestID for why the id is not the row's own id.
	r, reqID := stampRequestID(r)
	w.Header().Set(HeaderRequested, served)
	w.Header().Set(HeaderRequestID, reqID)
	cands, ok := p.config().ResolveServed(served)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "invalid_request_error", p.noSuchModel(served))
		return
	}

	// Shifted back by the predecessor's share, so every dwell and TTFB below
	// is the caller's whole wait, not just this process's part of it.
	start := time.Now().Add(-handed)
	// Capture the request payload once (available on every exit path). STT uploads
	// are multipart/binary → summarized to a size, not stored raw. Captured BEFORE
	// PDF conversion so the activity row holds the (small) original, not the
	// document text injected below.
	reqBody := p.capturePayload(body, audio && !tts, r.Header.Get("Content-Type"), reqBodyCap)

	// PDF conversion (P13): replace each PDF content part with extracted text or
	// page images per the strategy (built-in default text ← global ← the first
	// lane member's convert.pdf; "off" converts nothing). Done once here (not per
	// backend in the loop); a no-op when there are no PDFs.
	//
	// A backend that reads PDFs natively (readsPDFNatively: api anthropic) gets
	// rawBody instead, whatever the strategy says (owner, 2026-11-06) — chosen
	// per candidate in the walk, because a lane may mix Claude with a local
	// fallback. When every candidate is native, nothing is converted at all.
	rawBody := body
	if p.convertEnabled && r.URL.Path == "/v1/chat/completions" && !allReadPDFNatively(cands) {
		// Resolve the per-model ingestion config (global default ← model's override).
		eff := p.config().ConvertFor(p.convertGlobal, served)
		if nb, n := convertChatPDFs(r.Context(), body, eff); n > 0 {
			body = nb
		}
	}
	// Audio transcode-in (P35 phase 1): an STT backend may read only some
	// containers, and an OpenAI client sends whatever it has. Convert only when
	// the backend has said it cannot take what arrived — see audio.go for why
	// the answer comes from ModalitySpec.Formats and not a new concept.
	//
	// HERE, beside the PDF rewrite, for the same two reasons and one more.
	// Once rather than per candidate in the fall-through loop; against the
	// first lane member, as ConvertFor resolves; and BEFORE admission, because
	// the three refusals below are validation — a caller whose file was never
	// going to be servable must not queue behind a saturated backend first to
	// find that out. The cost of that placement is named rather than hidden:
	// a request that is later refused for capacity has already spent its
	// transcode, and will spend it again when the caller retries.
	var transcodeMS int64
	if audioUploadRoute(r.URL.Path) {
		eff := p.config().ConvertFor(p.convertGlobal, served)
		if eff.AudioEnabled() {
			t0 := time.Now()
			nb, nct, terr := transcodeAudioUpload(r.Context(), body, r.Header.Get("Content-Type"),
				p.audioFormatsFor(p.config(), served), eff)
			switch {
			case terr != nil:
				var te *transcodeError
				status := http.StatusBadRequest
				msg := terr.Error()
				if errors.As(terr, &te) {
					status = te.status
				}
				slog.Warn("audio transcode refused", "model", served, "status", status, "err", msg)
				writeJSONError(w, status, "invalid_request_error", msg)
				return
			case nb != nil:
				transcodeMS = time.Since(t0).Milliseconds()
				// One line per actual transcode, at info: this is CPU spent on
				// a caller's latency, and an unexplained pause is the kind of
				// mystery the timing headers exist to stop creating.
				slog.Info("audio transcoded", "model", served, "inBytes", len(body),
					"outBytes", len(nb), "ms", transcodeMS)
				body, r.ContentLength = nb, int64(len(nb))
				r.Header.Set("Content-Type", nct)
			}
		}
	}
	// Remap-out, the canonical STT body (P35 §12). The caller's
	// response_format, include[] and known_speaker_names[] are read ONCE here,
	// beside the transcode and for the same three reasons: once rather than per
	// candidate, against the request as it arrived, and BEFORE admission —
	// refusing at the door beats accepting and failing after the queue (§9.0b).
	//
	// The upstream request is then normalised to a single response_format. See
	// sttUpstreamFormat: `diarized_json` is corrallm's name and oidio silently
	// answers its model default for a format it does not know, which is exactly
	// the silently-wrong failure this layer exists to end.
	//
	// METERING BILLS THE CALLER'S UPLOAD, NOT CORRALLM'S REWRITE. The transcode
	// above deliberately moves the meter — those bytes are what the backend
	// really processed. This rewrite only adds a form field the caller did not
	// send, and charging for it would bill a caller for corrallm's own
	// compatibility layer. audioBillBytes holds the pre-rewrite size; 0 means
	// nothing was rewritten and len(body) is the answer.
	var sttReq sttRequest
	var sttJoin sttDiarizeJoin
	audioBillBytes := 0
	if audioUploadRoute(r.URL.Path) {
		q, refusal := parseSTTRequest(body, r.Header.Get("Content-Type"))
		if refusal != nil {
			slog.Warn("stt request refused", "model", served, "param", refusal.param)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(refusal.status)
			_, _ = w.Write(sttErrorBody(refusal))
			return
		}
		sttReq = q
		sttReq.Stream = streaming
		if sttReq.remaps() {
			if nb, nct, ok := rewriteSTTUpstream(body, r.Header.Get("Content-Type")); ok {
				audioBillBytes = len(body)
				body, r.ContentLength = nb, int64(len(nb))
				r.Header.Set("Content-Type", nct)
			}
			// The two-call diarized join (P35 §12.9(e) RULE 2, sttdiarize.go).
			// Armed HERE, beside the other request-side rewrites and for the
			// same reasons, but the CALL itself happens in the response path —
			// after the transcription body is complete, so two compute buffers
			// are never live at once on a backend that allocates per request.
			//
			// Opt-in per backend and per request: a model that declares no
			// diarizationPath gets the zero value and nothing changes for it,
			// and a caller who asked for no speakers never pays for a second
			// pass over the audio.
			sttJoin.Path = p.sttDiarizePath(p.config(), served)
			if sttJoin.wanted(sttReq) {
				// The backend's fused diarizer pass is about to be superseded,
				// so stop paying for it. Measured: this is what makes the
				// second call cost +13% rather than +69%.
				if nb, nct, ok := stripDiarizationFlag(body, r.Header.Get("Content-Type")); ok {
					if audioBillBytes == 0 {
						audioBillBytes = len(body)
					}
					body, r.ContentLength = nb, int64(len(nb))
					r.Header.Set("Content-Type", nct)
				}
			}
		}
	}
	// Per-mode sampler substitution: a reasoning model wants different sampling
	// while thinking than while not, the backend was launched with only one set,
	// and the caller can flip the mode per request. Fills in ONLY what the
	// caller left unset. Same placement as the PDF rewrite and for the same
	// reason — once here, not per backend in the fall-through loop.
	// The credential may carry a `:group` suffix asking for a weighting. Resolve
	// splits it: `key` is the identity everything downstream attributes to, so a
	// caller that runs in three groups still rolls up as one tenant.
	//
	// Resolved HERE, before the body rewrites, because the sampler now depends on
	// who is asking and not only on which model answered: an agentic caller and a
	// person at a chat window want opposite things from the same model.
	caller := p.resolveCaller(callerKey(r))
	// Zero data retention (zdr.go): the key's, or the body's provider
	// preferences, or inherited from the request a guard call is made for.
	// From here every row this request writes is metadata only (logReq).
	zdr := zdrFrom(r.Context()) || caller.ZDR || requestZDR(arrivedBody)
	if zdr {
		reqBody = ""
		r = r.WithContext(withZDR(r.Context()))
		w.Header().Set(HeaderZDR, "1")
	}
	// Which conversation this turn belongs to, for the activity row. The same
	// key the slot cache restores by, so "this conversation" means one thing
	// across the box. Into the context rather than threaded through every
	// logReq call site, as the ticket rides the headers.
	//
	// Session affinity (provider sessionAffinityHeader): the same conversation
	// key, for /v1/messages too (the Anthropic body also has `messages`). Its
	// own context key so the activity row's conversation is unchanged.
	//
	// ONE decode of the body for both, and for the prompt-cache tracker's
	// block hashes (slotcache.Inspect).
	if r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/messages" {
		if turn, ok := slotcache.Inspect(caller.Key, r.Header.Get(slotcache.ConversationHeader), body); ok {
			ctx := context.WithValue(r.Context(), affinityCtxKey{}, sessionAffinityValue(turn.Key))
			if r.URL.Path == "/v1/chat/completions" {
				ctx = context.WithValue(ctx, conversationCtxKey{}, conversation{turn.Key, turn.Messages, &turn, estBodyBytes(body, kvBytesPerToken)})
			}
			r = r.WithContext(ctx)
		}
	}

	if r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/completions" {
		if nb, did := withStreamUsage(body); did {
			body = nb
		}
	}
	// Only impose a deadline when one is configured. A fixed cap here would turn
	// long-but-valid requests (big prompts, image data on a 27B/220k-ctx model)
	// into spurious timeouts — the regression that surfaced as 502s in production.
	ctx := r.Context()
	cancel := func() {}
	if p.requestTimeout > 0 {
		ctx, cancel = context.WithTimeout(r.Context(), p.requestTimeout)
	}
	defer cancel()

	key, groupName, group, recognized := caller.Key, caller.GroupName, caller.Group, caller.Recognized
	if caller.Denied {
		// Served in the key's own group rather than refused: failing a request
		// over a weighting is worse than serving it at the weight the key is
		// entitled to. Said out loud so a caller asking for something it may not
		// have finds out, instead of being quietly downgraded forever.
		w.Header().Set(HeaderGroupDenied, caller.Requested)
	}
	if msg := p.revokedKey(caller); msg != "" {
		openAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "", msg)
		return
	}
	if !recognized && !p.config().UnknownKeys.Allowed() {
		// Refusing a stranger is a POLICY, off by default: corrallm has always
		// served any key, and an operator who turns this on is choosing to.
		// 401 rather than 429 — this is not backpressure and no amount of
		// retrying fixes it; the caller needs an operator, and the message
		// says so rather than leaving them to retry into a wall.
		openAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "", unknownKeyMsg)
		return
	}
	weight := group.EffectiveWeight()

	// Guardrails on what the request adds (P67), before it queues: a refused
	// request must not wait behind a saturated backend to find that out.
	// The request stages of the chain (chain.go): guard-in.
	bodyStages, writerStages := candidateChain()
	gc := &chainCtx{p: p, w: w, r: r, caller: caller, served: served, body: body}
	if _, refused := runBody(bodyStages, gc, true); refused != nil {
		refused.write(w)
		p.logReq(r, store.Activity{Served: served, Requested: served, Key: caller.Key,
			Path: r.URL.Path, Status: refused.status, DwellMS: time.Since(start).Milliseconds(), Error: refused.msg,
			ReqBody: reqBody, RetryAfterMS: refused.retryAfterMS})
		return
	}
	guards := gc.guards

	// A cancellable context wrapping the request's own, so an operator can abort
	// this request from ANY state. Derived here rather than at admission
	// because a request wedged in a queue has no slot and no backend to be
	// addressed by, and is exactly the one worth being able to kill.
	ctx, cancelReq := context.WithCancelCause(ctx)
	defer cancelReq(nil)

	// Register as live BEFORE admission: a request queued behind a saturated
	// backend, or waiting out a cold load, is precisely the one you want to see
	// on the dashboard — and it never reaches the activity log until it ends.
	retryable := retryableRequest(r)
	live := p.beginInflight(r, served, groupName, key, streaming, retryable, cancelReq)
	defer p.endInflight(live)

	// Walk the served name's candidates in order (a lane's members, or the one
	// pinned model; rr within a cost-equivalent `type`, ordered across types).
	// For each: take a slot or honor the group's saturation stage for that type —
	// spill/fallThrough advances to the next candidate; queue waits; reject is
	// terminal. A candidate that won't become ready also spills.
	// Quality-degrade fall-through (P7): walk best-quality-first, keeping only
	// the tiers this group accepts. A non-degrading group sees only the top tier,
	// so saturation there backs off (per its stage) instead of spilling onto a
	// worse model; a degrading group walks down to its floor.
	// P16 quota-aware selection, applied BEFORE quality gating: drop free-tier
	// backends the ledger knows are exhausted/cooling from the candidate set, so
	// an out-of-budget top-quality remote does not pin the quality ceiling and
	// shut out a lower local floor. (A late filter could not fix this — the
	// quality gate below would already have excluded the floor.) Locals are
	// always Available; if every candidate is filtered out, all are kept so a
	// free-only lane tries for the real 429 over a blind 503.
	// P16 privacy tiering: a request marked sensitive (X-Corrallm-Sensitive) may
	// only reach backends safe for its data — local models (own box) and remotes
	// flagged freeTier.private (contractually don't train). Applied before quality
	// gating for the same reason as the quota filter, and with NO keep-all
	// fallback: a sensitive request must refuse rather than leak, so an empty
	// result is a real "no privacy-safe backend" answer, not a reason to relax.
	// Paused models are out of service by operator order — the most absolute of
	// the filters, so it runs first. A lane falls through to its unpaused
	// members; a lane (or a directly-named model) with nothing left is a 503,
	// not backpressure: a pause is a decision, not congestion, and there is no
	// retry interval that would be honest for one.
	// THE ROUTE SAYS WHAT IT NEEDS BACK, and a model either returns it or does
	// not (P9h). /v1/images/generations requires out:image. A vision chat model
	// takes images and returns text, so it fails this without any rule naming
	// vision — which is the whole reason the check is on IO rather than on a
	// capability string. See config.IO.
	//
	// Enforced HERE and not on every route, deliberately. The other surfaces
	// have always forwarded whatever model they were handed and tightening them
	// is a separate, behaviour-changing slice; routeEmits is the map that slice
	// would fill in. This route is gated now because getting it wrong is not
	// free: the audio routes front the SAME llama-server a chat request would
	// have reached, so a misroute costs one 404 from a resident process, while
	// /v1/images/generations fronts sd-server — a different binary — and a chat
	// model sent here pays an admission slot, an eviction and a multi-GB cold
	// load before llama-server 404s on a path it has never served.
	//
	// 400, not 404: the model exists and is spelled right. Not 503: nothing is
	// congested and no amount of retrying makes a chat model paint.
	if want, gated := routeEmits[r.URL.Path]; gated {
		kept := p.filterByOutput(cands, want)
		if len(kept) == 0 {
			io := p.modelIO(cands[0])
			msg := fmt.Sprintf("model %q returns %v, and %s returns %q; "+
				"it accepts %v, which is not the same thing as producing one",
				served, io.Out, r.URL.Path, want, io.In)
			http.Error(w, `{"error":{"message":"`+msg+`"}}`, http.StatusBadRequest)
			p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
				Status: http.StatusBadRequest, DwellMS: time.Since(start).Milliseconds(),
				Error: "model does not return " + want, ReqBody: reqBody})
			return
		}
		cands = kept
	}
	if kept := p.filterByPaused(cands); len(kept) != len(cands) {
		if len(kept) == 0 {
			// cands, NOT kept: the pauses that produced this 429 are the ones
			// on the candidates just filtered OUT, so the resume time has to be
			// read before the list is narrowed.
			p.writePaused(w, r, served, key, cands, start, reqBody)
			return
		}
		cands = kept
	}
	if isSensitive(r) {
		cands = filterBySensitive(cands)
		if len(cands) == 0 {
			http.Error(w, "no privacy-safe backend available for a sensitive request", http.StatusServiceUnavailable)
			p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
				Status: http.StatusServiceUnavailable, DwellMS: time.Since(start).Milliseconds(),
				Error: "no private backend for sensitive request", ReqBody: reqBody})
			return
		}
	}
	// ZDR (zdr.go): only models that retain nothing. Before access and
	// budgets for the reason sensitive is: no keep-all fallback, and a lane
	// skips its other members instead of failing over to them.
	if zdr {
		if kept := filterByZDR(cands); len(kept) == 0 {
			msg := p.writeZDRUnavailable(w, served)
			p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
				Status: http.StatusForbidden, DwellMS: time.Since(start).Milliseconds(),
				Error: "zdr_unavailable: " + msg})
			return
		} else {
			cands = kept
		}
	}
	if kept := filterByCallerAuth(r, cands); len(kept) == 0 {
		writeJSONError(w, http.StatusUnauthorized, "authentication_error",
			"model \""+served+"\" uses the caller's own Anthropic sign-in: send it in Authorization (or x-api-key) and your corrallm key in X-Corrallm-Key")
		p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
			Status: http.StatusUnauthorized, DwellMS: time.Since(start).Milliseconds(),
			Error: "no caller credential for callerAuth", ReqBody: reqBody})
		return
	} else {
		cands = kept
	}
	// Permission before budget: refusing a caller a model it may not use is
	// not a capacity question, and gating on budget first would let an
	// exhausted-but-permitted model mask a forbidden one.
	if kept, why := p.filterByAccess(r, cands, caller); len(kept) == 0 {
		// 403, not 503: retrying will not help, the key does not reach it.
		writeJSONError(w, http.StatusForbidden, "permission_error", why)
		p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
			Status: http.StatusForbidden, DwellMS: time.Since(start).Milliseconds(),
			Error: "not permitted: " + why, ReqBody: reqBody})
		return
	} else {
		cands = kept
	}
	// The caller's own budgets (and its parent's) before any backend's. A
	// budget on one selector drops only what it names, so a lane can still
	// serve from another member.
	if kept, full, wait := p.filterByKeyBudgets(cands, caller); len(kept) == 0 {
		p.writeAllocationExhausted(w, r, served, caller, full, wait, start, reqBody)
		return
	} else {
		cands = kept
	}
	if kept, wait := p.filterByQuota(cands); len(kept) == 0 {
		p.writeBudgetExhausted(w, r, served, key, cands, wait, start, reqBody)
		return
	} else {
		cands = kept
	}
	topQuality := config.MaxQuality(cands)
	ordered := orderCandidates(cands, p.nextRR(served))
	walk := ordered[:0:0]
	for _, idx := range ordered {
		if group.AcceptsQuality(cands[idx].Model.Quality, topQuality) {
			walk = append(walk, idx)
		}
	}
	// preferResident (best-effort-for-what's-loaded): float already-warm backends
	// to the front of the walk, keeping quality order within each partition. The
	// loop below then serves on a resident backend (EnsureReady returns loaded)
	// without cold-loading a bigger tier; only if none is resident does it fall to
	// the normal quality-first cold-load ladder. Lets a latency lane ride whatever
	// chat model is hot instead of re-hogging the box.
	if group.PreferResident {
		walk = partitionResident(walk, cands, p.residentBackends())
	}
	// bestBP is the most OPTIMISTIC backpressure seen while walking candidates —
	// the smallest Retry-After, i.e. the soonest anything in the lane could
	// serve. Keeping the last one instead would report whichever backend
	// happened to be tried last, which is arbitrary: a saturated-but-live model
	// that frees a slot in 2s is a better answer than a cold one 30s from
	// resident. Only if EVERY candidate is permanently unusable do we 503.
	var bestBP *sched.BackpressureError
	// SSE keep-alive (ssekeepalive.go): a stream still waiting after
	// scheduler.streamCommitAfter commits to 200 and gets SSE comments; a
	// failure after that is one SSE error event. From here, not earlier:
	// every refusal above is fast and keeps its status code.
	if after, every := p.config().Scheduler.StreamKeepAlive(); after > 0 {
		servedOne := ""
		if len(walk) == 1 {
			servedOne = cands[walk[0]].Name
		}
		if ka, kr := newSSEKeepAlive(w, r, streaming, after, every, servedOne); ka != nil {
			w, r = ka, kr
			defer ka.finish()
		}
	}
	ka := keepAliveFrom(r)
	// lastHardFail is what the most recent backend SAID when it refused, kept so
	// the row a person reads can carry it.
	//
	// A spill is invisible by construction: the walk moves to the next candidate
	// and, if the list runs out, the caller gets "no backend available" — a
	// statement about corrallm, when the truth was "Cerebras answered 402". That
	// reason existed only in a log line, so the activity row asserted the box had
	// nothing to offer while the actual problem was an unpaid account (live box,
	// 2026-09-06: 8 rows over five days, all saying `no backend available`).
	var lastHardFail string
	// Cumulative across the spill walk, not just the terminal backend.
	//
	// These were per-candidate assignments, which under-reported whenever a
	// request queued on one backend, spilled, and queued again: only the last
	// wait survived. That is wrong in the activity log and actively misleading
	// in the headers below, where a client subtracts them from its own wall
	// clock to recover execution time — under-reporting the overhead inflates
	// the execution time it computes.
	queuedMS := handed.Milliseconds() // time blocked in admission control, the predecessor's included
	var loadMS int64                  // time waiting for a backend to be spawned/resident

	// kvRetried: this request was re-queued once after the backend's KV-full
	// failure (kvpool.go); a second one goes to the caller.
	kvRetried := false
	var kvHeld kvHold // the KV pool's hold on the backend of the last attempt
	for wi := 0; wi < len(walk); wi++ {
		idx := walk[wi]
		cand := cands[idx]
		backend := cand.Model
		name := cand.Name
		stage := group.StageFor(backend.Type)
		lastCand := wi == len(walk)-1

		ka.setPhase(phaseQueued)
		admitStart := time.Now()
		// group.Interruptible OR the request's own opt-in. A caller can only
		// widen this, never narrow it — see retryableRequest.
		// Slot-aware dequeue (sched/slotpref.go): nil unless slotAffinity or
		// slotAwareDequeue.
		slotHint := p.slotHint(r, backend)
		// KV-pool admission (sched/kvpool.go): nil unless kvPool.
		kvAsk := p.kvAsk(r, backend, body)
		release, reqCtx, err := p.admit(sched.WithKVAsk(sched.WithSlotHint(p.admitCtx(ctx, r, key), slotHint), kvAsk), name, backend, groupName, weight, group.Interruptible || retryable, stage)
		queuedMS += time.Since(admitStart).Milliseconds() // ~0 unless this stage queued
		kvHeld.add(name, kvAsk.HeldFor())
		if errors.Is(err, sched.ErrDraining) {
			if p.handOver(w, r, arrivedCT, arrivedBody, time.Since(start)) {
				return // queued here when this process handed over
			}
			p.refuseUnhanded(w, r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
				DwellMS: time.Since(start).Milliseconds(), QueuedMS: queuedMS, LoadMS: loadMS, ReqBody: reqBody})
			return
		}
		if err == nil {
			// A slot was taken — lanes load changed. markInflight publishes, so
			// the two live views (lanes + active requests) refresh together.
			p.markInflight(live, inflightLoading, name)
		}
		if err != nil {
			var bp *sched.BackpressureError
			if errors.As(err, &bp) {
				if bp.Reason == "spill" {
					bestBP = keepSoonest(bestBP, bp)
					continue // advance to the next backend
				}
				// rejected or queue-timeout → terminal backoff.
				promised := writeBackpressure(w, bp, ensureTicket(r))
				p.logReq(r, store.Activity{Served: served, Requested: served, RefusedBy: refusedBy(bp), Key: key, Path: r.URL.Path,
					Status: http.StatusTooManyRequests, DwellMS: time.Since(start).Milliseconds(),
					QueuedMS: queuedMS, LoadMS: loadMS, Error: bp.Reason, ReqBody: reqBody,
					RetryAfterMS: promised})
				return
			}
			p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
				Status: 499, DwellMS: time.Since(start).Milliseconds(), QueuedMS: queuedMS, LoadMS: loadMS,
				Error: queuedCancelReason(err), ReqBody: reqBody}) // queued then client gave up
			return
		}

		// Free the admission slot on EVERY exit path, panic included.
		// httputil.ReverseProxy raises http.ErrAbortHandler when the
		// client disconnects mid-response (a ragtag request hitting its
		// timeout); net/http recovers that panic SILENTLY, which skipped
		// the explicit release() below and leaked the slot — bs.active
		// stuck at capacity, every later request queue-timing-out forever
		// against an idle backend. releaser is sync.Once, so the explicit
		// release(Done{cost}) on the success path still records cost and
		// this deferred call is then a no-op.
		defer release()

		// THE IN-FLIGHT MARKER: from here a restart or crash would otherwise
		// lose this request without a trace — the activity row is written only
		// at the end. The marker is turned into a row by whichever log below
		// completes it (InflightID), or into a cut row by the startup sweep.
		// Placed before EnsureReady so a minutes-long cold load is covered too.
		// Best effort: a failed write costs the marker, never the request.
		var markerID int64
		defer func() { p.dropRowMarker(markerID) }() // a path that logs nothing, or panics
		markerID = p.markRow(r, store.Activity{Served: name, Requested: served, Key: key,
			Path: r.URL.Path, QueuedMS: queuedMS})
		takeMarker := func() int64 { id := markerID; markerID = 0; return id }

		// Proxy under reqCtx so a later preemption (cause ErrPreempted) aborts the
		// upstream stream and frees this slot.
		ka.setPhase(phaseLoading)
		loadStart := time.Now()
		pr, done, loaded, err := p.mgr.EnsureReady(proc.WithRequester(reqCtx, key), name, backend, cand.Sticky, cand.Credential)
		if errors.Is(err, proc.ErrDraining) {
			// Admitted here, but the backend is not resident and this process
			// may not spawn it: the successor loads and serves it.
			release()
			p.dropRowMarker(takeMarker())
			if p.handOver(w, r, arrivedCT, arrivedBody, time.Since(start)) {
				return
			}
		}
		// WHERE this was served. A model can be placed on more than one box, so
		// the served name no longer says which machine, quantisation or context
		// window handled the request — and a latency figure that could have come
		// from either of two placements is not a measurement of anything.
		placement := pr.Placement()
		// What answered, beyond its name: set on the reply and the row only
		// once an upstream has responded (answered below), as HeaderServed.
		digest := servedDigest(backend, pr)
		answered := false
		loadMS += time.Since(loadStart).Milliseconds() // ~0 when already resident
		if err != nil {
			release()
			// Doesn't fit + can't evict, or won't come up → spill to next backend.
			// A TRANSIENT capacity miss (a resident is inside its protection
			// window and about to become evictable) is backpressure, not a
			// fault: record it so an exhausted walk answers 429 + Retry-After
			// rather than a bare 503. Permanent misses (won't fit even fully
			// evicted) and spawn failures record nothing and stay 503.
			var ce *proc.CapacityError
			if errors.As(err, &ce) && !ce.Permanent {
				bestBP = keepSoonest(bestBP, &sched.BackpressureError{
					Reason:     "capacity",
					RetryAfter: ce.RetryAfter,
					Backend:    name,
				})
			}
			slog.Warn("backend unavailable, spilling", "backend", name, "err", err)
			p.dropRowMarker(takeMarker())
			p.markInflight(live, inflightQueued, "") // back to the walk, no backend held
			continue
		}
		// Drop the residency ref on EVERY exit path, panic included — the same
		// ErrAbortHandler lesson as the admission slot above: a client abort
		// mid-stream panics out of ServeHTTP, net/http recovers it silently, and
		// the inline done() below never runs. A leaked ref makes the model
		// permanently unevictable (observed: refs=1 450s after last use, starving
		// every other model with ErrNoCapacity). done is sync.Once-guarded, so
		// the inline call on the success path stays a cheap no-op here.
		defer done()

		// SWAP THE SLOT'S CONVERSATION, if this backend keeps one and a different
		// conversation is arriving. Here and not earlier: the admission slot is
		// held, so the backend's slot is ours to save and restore without racing
		// a request that is mid-answer.
		//
		// Cost when it acts: ~0.97 s of backend time against ~10.9 s to reprocess
		// the same prefix (measured 2026-09-05). Cost when it does not: one map
		// lookup. Every failure inside is survivable — the request proceeds either
		// way, at worst as slowly as it would have without any of this.
		// This candidate's body: the PDF-converted one, or the original for a
		// backend that reads PDFs natively (see the conversion above).
		candBody := body
		if pr.Target != nil && pr.Target.API == config.APIAnthropic {
			candBody = rawBody
		}
		p.swapSlot(reqCtx, pr.Target, name, backend, key, r, candBody)

		// The candidate stages of the chain (chain.go): this backend's body.
		c := &chainCtx{p: p, w: w, r: r, caller: caller, served: served, body: candBody, guards: guards, zdr: zdr,
			name: name, backend: backend, pr: pr, candBody: candBody, streaming: streaming, image: image, segment: segment, audio: audio,
			sttReq: sttReq, sttJoin: sttJoin, live: live, cancelReq: cancelReq}
		if kvAsk != nil && kvAsk.Held.Load() {
			c.notes = append(c.notes, fmt.Sprintf("kv-pool-held need=%d pool=%d", kvAsk.Tokens, kvAsk.Pool))
		}
		if kvRetried {
			c.notes = append(c.notes, "kv-full-retried")
		}
		if _, refused := runBody(bodyStages, c, false); refused != nil {
			// The deferred release()/done() free the slot and the ref.
			refused.write(w)
			p.logReq(r, store.Activity{Served: name, Requested: served, Placement: placement, Key: key, Path: r.URL.Path,
				Status: refused.status, DwellMS: time.Since(start).Milliseconds(),
				QueuedMS: queuedMS, LoadMS: loadMS, Error: refused.msg, ReqBody: reqBody,
				Note: strings.Join(c.notes, "; "), InflightID: takeMarker()})
			return
		}
		outBody := c.body
		anthropic, messages, nativeMessages := c.anthropic(), c.messages(), c.nativeMessages()
		// SLOT AFFINITY (slotaffinity.go): after every body stage, so the
		// client-sent id_slot check sees what the backend will get. The lease
		// is released as soon as the backend has answered (below), and by the
		// defer on any other exit, panic included.
		outBody, lease := p.assignSlot(r, pr, name, backend, outBody, c.chatReply() && !c.anthropicTarget(), slotHint)
		releaseSlot := lease.release
		defer releaseSlot()
		r.Body = io.NopCloser(bytes.NewReader(outBody))
		r.ContentLength = int64(len(outBody))
		// Replayable, so localTransport can resend it after a stale keep-alive.
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(outBody)), nil }
		p.markInflight(live, inflightStreaming, name)
		// A cold load this request triggered bills its swap energy to it.
		var loadCost float64
		if loaded && backend.Swap != nil {
			loadCost = p.cost.SwapUSD(backend.Swap.LoadSeconds, backend.Swap.LoadWatts)
		}
		// The writer stages of the chain (chain.go), backend outward.
		c.loadCost = loadCost
		dst := wrapWriters(writerStages.forPath(c), c, w)
		aw, mw, sc, lw, gw, cw, sttRemap, sttSSE := c.aw, c.mw, c.sc, c.lw, c.gw, c.cw, c.sttRemap, c.sttSSE
		tee, mgw := c.tee, c.mgw
		// Capture the proxy error so the activity log can say WHY a request failed
		// (P10a) and map it to an honest status: a canceled connection (client or an
		// upstream front-proxy giving up) is 499, not a backend 502; corrallm's own
		// deadline is 504; a genuine backend dial/transport error stays 502.
		rp := newReverseProxy(pr.Target)
		// Fold this response's rate-limit headers into the quota ledger (P16).
		// A no-op for local backends (no such headers); learns a remote's
		// remaining budget for the selector to route on. On a HARD failure from a
		// free-tier remote (401/402/403 — auth or billing, which a retry won't fix)
		// take it out of rotation and abort with errBackendDown so the loop spills
		// to the next candidate rather than returning the error to the caller.
		isFree := backend.FreeTier != nil
		hardFailStatus := 0
		// A remote API's own 429/503: corrallm pauses the backend, makes sure the
		// caller gets a Retry-After, and tries the next candidate if one is left.
		remote := isRemote(backend)
		if !remote {
			rp.Transport = localTransport // one retry for a stale keep-alive (staleconn.go)
		}
		upstreamRefusal := 0
		fundsNote := "" // set when the refusal was a billing one
		var coolTo time.Time
		upstreamStart := time.Now()
		var upHeaders http.Header // the upstream's own headers, before ours are added
		rp.ModifyResponse = func(resp *http.Response) error {
			upHeaders = resp.Header.Clone()
			// The local backend's KV pool ran out (kvpool.go): nothing has
			// reached the caller, so re-queue once.
			if !remote && !kvRetried && peekKVFull(resp) {
				return errKVFull
			}
			// Timing breakdown, so a caller can recover EXECUTION time from its
			// own wall clock. A benchmark measuring a busy box otherwise reports
			// scheduler queueing and cold loads as if the model were slow — the
			// numbers move with the neighbours, not the model.
			//
			// Set here rather than after the body: ModifyResponse runs before
			// anything reaches the client, which is the last point a streaming
			// response can still take headers. Total execution is therefore not
			// available (the body has not been streamed yet) and is deliberately
			// not offered — the client subtracts these from its own total, which
			// works for streaming and non-streaming alike.
			setTimingHeaders(resp.Header, queuedMS, loadMS, time.Since(upstreamStart).Milliseconds(), transcodeMS)
			// The member that answered. Here and not before the request, so a
			// lane member that refuses and is spilled past (this function
			// returns errBackendDown, and its headers are discarded) never
			// names itself. Requested and the request id are already on w;
			// an upstream corrallm's own copies would be ADDED beside them by
			// the reverse proxy, so they are dropped.
			resp.Header.Del(HeaderRequested)
			resp.Header.Del(HeaderRequestID)
			resp.Header.Del(HeaderZDR) // an upstream corrallm's; ours is on w
			resp.Header.Set(HeaderServed, name)
			answered = true
			if c.reasoningHeader != "" {
				resp.Header.Set(HeaderReasoning, c.reasoningHeader)
			} else {
				resp.Header.Del(HeaderReasoning) // an upstream corrallm's describes its own hop
			}
			if digest != "" {
				resp.Header.Set(HeaderServedDigest, digest)
			} else {
				resp.Header.Del(HeaderServedDigest) // an upstream corrallm's names its own backend
			}
			resp.Header.Del(HeaderSlot) // an upstream corrallm's slot is not ours
			if v := lease.header(); v != "" {
				resp.Header.Set(HeaderSlot, v)
			}
			for _, sc := range cand.QuotaScopes(p.config()) {
				p.quota.ObserveResponse(sc, resp.StatusCode, resp.Header)
			}
			if isFree && isHardFail(resp.StatusCode) {
				hardFailStatus = resp.StatusCode
				p.quota.MarkDown(name) // exponential backoff lives in the ledger
				return errBackendDown
			}
			if remote && strings.EqualFold(resp.Header.Get("X-Ratelimit-Over-Limit"), "yes") {
				p.alert.Send("overlimit/"+name, name+": provider reports over limit",
					fmt.Sprintf("**%s** answered with `x-ratelimit-over-limit: yes` (status %d). Expect 429s.", name, resp.StatusCode), "warning")
			}
			// The account corrallm pays with is out of funds (fundsrefusal.go):
			// spill to the next candidate, or answer 402 upstream_funds_exhausted.
			if remote {
				provider := backend.ProviderName
				if provider == "" {
					provider = name
				}
				if fr, ok := peekFunds(resp, provider); ok {
					p.alertFunds(fr)
					if !lastCand {
						upstreamRefusal, fundsNote, coolTo = fr.Status, fr.Message(), time.Now()
						return errBackendDown
					}
					c.rewrote = true
					fr.rewrite(resp)
					return nil
				}
			}
			if remote && isHardFail(resp.StatusCode) {
				p.noteRefusal(name, resp.StatusCode) // paid key: alert, no spill
			}
			if remote && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable ||
				resp.StatusCode == statusOverloaded) {
				upstreamRefusal = resp.StatusCode
				anthropicResetAsRetryAfter(resp.Header)
				fallback := 15 * time.Second // 503: load shedding, usually brief
				if resp.StatusCode == http.StatusTooManyRequests {
					fallback = time.Minute
				}
				if p.quota != nil {
					coolTo = p.quota.CoolFor(name, resp.Header, fallback)
				} else {
					coolTo = time.Now().Add(fallback)
				}
				if resp.Header.Get("Retry-After") == "" {
					resp.Header.Set("Retry-After", strconv.Itoa(retryAfterSecs(time.Until(coolTo))))
				}
				p.noteRefusal(name, resp.StatusCode)
				if !lastCand {
					return errBackendDown
				}
			}
			return nil
		}
		var proxyErr error
		rp.ErrorHandler = func(rw http.ResponseWriter, _ *http.Request, err error) {
			proxyErr = err
			if errors.Is(err, errBackendDown) || errors.Is(err, errKVFull) {
				return // spill or KV retry: write nothing, the walk loop moves on
			}
			code := http.StatusBadGateway
			switch {
			case errors.Is(err, context.Canceled):
				code = 499
			case errors.Is(err, context.DeadlineExceeded):
				code = http.StatusGatewayTimeout
			case !remote && backendRestarting(err, pr):
				// Nothing of the reply reached the caller: the local backend
				// is stopping or not listening. Retryable, not a fault.
				writeBackendRestarting(rw, name, err)
				return
			}
			rw.WriteHeader(code)
		}
		// Only the outgoing request's path changes; r keeps
		// /v1/chat/completions for the row.
		upReq := r.WithContext(reqCtx)
		if anthropic {
			u := *upReq.URL
			u.Path, u.RawPath = "/v1/messages", ""
			upReq.URL = &u
		}
		if nativeMessages {
			upReq = upReq.WithContext(context.WithValue(upReq.Context(), nativeMessagesKey{}, true))
		} else if messages {
			u := *upReq.URL
			u.Path, u.RawPath = "/v1/chat/completions", ""
			upReq.URL = &u
		}
		ka.setPhase(phaseUpstream)
		aborted := serveCatchingAbort(rp, dst, upReq)
		releaseSlot() // the backend is done with the slot: stream ended, error, or cancel
		// THE SECOND UPSTREAM CALL (P35 §12.9(e) RULE 2, sttdiarize.go): the
		// caller asked for speaker labels and this backend serves them from a
		// separate endpoint whose answer corrallm joins to the transcription
		// itself, rather than trusting what the backend fused onto its own
		// words. Measured +13% wall on a NeMo backend, because the
		// transcription leg no longer runs the diarizer at all.
		//
		// HERE — after the transcription response is complete, and BEFORE
		// done() — and both halves of that are the design:
		//
		//   - after, so the backend is never asked to hold two compute buffers
		//     at once. On a backend that allocates per request and retains the
		//     buffer (NeMo-Speech.cpp: ~3.6 GiB above weights, and an abort,
		//     not a 500, when it cannot get more) a concurrent second call is
		//     the difference between a slow answer and a dead server.
		//   - before, so the residency ref and the admission slot are both
		//     still held: the model cannot be evicted between the two calls,
		//     and a maxConcurrent:1 backend does not see a neighbour's request
		//     land in the gap.
		//
		// A FAILURE HERE IS CARRIED, NOT SWALLOWED. remapTranscription turns
		// it into a 502 naming the endpoint, because falling back to the fused
		// labels would serve the known-bad answer under the good one's name.
		if sttRemap != nil && sttJoin.wanted(sttReq) && sc.code == http.StatusOK && !errors.Is(proxyErr, errBackendDown) {
			// Built HERE and not before the request, so the audio is copied a
			// second time only for a transcription that actually succeeded —
			// on an hour of 16 kHz wav that copy is 115 MB. `outBody` is the
			// body this candidate sent (after transcode-in, the upstream
			// format rewrite and the model rewrite) and the proxy read from a
			// reader over it rather than consuming it.
			diarBody, diarCT, built := diarizationBody(outBody, r.Header.Get("Content-Type"))
			if !built {
				sttRemap.join.Err = errors.New("the upload could not be re-read for the diarization call")
			} else {
				dctx, dcancel := context.WithTimeout(reqCtx, diarizeTimeout)
				t0 := time.Now()
				raw, derr := fetchDiarization(dctx, pr.Target, sttJoin.Path, diarBody, diarCT)
				dcancel()
				sttRemap.join.Raw, sttRemap.join.Err = raw, derr
				slog.Info("stt diarization call", "model", name, "path", sttJoin.Path,
					"ms", time.Since(t0).Milliseconds(), "bytes", len(raw), "err", derr)
			}
		}
		done()
		// KV-full retry: the backend failed the batch for lack of KV before
		// any byte reached the caller. Back into the queue, same backend,
		// once; the admission's KV count now sees what else is in service.
		if errors.Is(proxyErr, errKVFull) && !sc.wroteHeader {
			release()
			kvRetried = true
			slog.Warn("backend KV cache full, re-queueing once", "backend", name, "error", kvFullText,
				"kv_need", kvNeed(kvAsk), "key", key)
			p.dropRowMarker(takeMarker())
			p.markInflight(live, inflightQueued, "")
			wi-- // the same candidate again
			continue
		}
		// Hard-fail spill: the response was aborted before anything reached the
		// client (wroteHeader guards that), so free the slot and try the next
		// candidate — a free-only lane with one broken key still serves from
		// another backend instead of surfacing a 402/403.
		if errors.Is(proxyErr, errBackendDown) && !sc.wroteHeader {
			release()
			if upstreamRefusal != 0 {
				// The upstream's own refusal, recorded as its own row so the log
				// shows the provider said no before another model answered.
				slog.Warn("remote backend refused, trying the next candidate", "backend", name, "status", upstreamRefusal)
				lastHardFail = fmt.Sprintf("%s refused with %d", name, upstreamRefusal)
				p.logReq(r, store.Activity{Served: name, Requested: served, RefusedBy: name, Key: key, Path: r.URL.Path,
					Status: upstreamRefusal, DwellMS: time.Since(start).Milliseconds(), QueuedMS: queuedMS,
					Error: spillNote(upstreamRefusal, fundsNote), ReqBody: reqBody,
					RespHeaders: keptHeaders(upHeaders), RetryAfterMS: time.Until(coolTo).Milliseconds(),
					Note: strings.Join(c.notes, "; "), InflightID: takeMarker()})
				p.markInflight(live, inflightQueued, "")
				continue
			}
			slog.Warn("free-tier backend hard-failed, spilling", "backend", name, "status", hardFailStatus)
			lastHardFail = fmt.Sprintf("%s refused with %d", name, hardFailStatus)
			p.noteRefusal(name, hardFailStatus)
			p.dropRowMarker(takeMarker()) // logs no row of its own, as before
			p.markInflight(live, inflightQueued, "")
			continue
		}
		// Past the spill check: this response is the one the caller gets, so the
		// held body is released now — as events if it parsed, verbatim if not —
		// and a passed-through event stream gets the terminator the route
		// promises whether or not the backend sent one.
		// Backend outward, as candidateChain orders the writers: each finish
		// writes through the writers outside it. anthropicWriter is inside
		// loop and guard-out, messagesWriter outside them. On native
		// /v1/messages the tee is inside the guard hold.
		if aw != nil {
			aw.finish()
		}
		if lw != nil {
			lw.release()
		}
		if tee != nil {
			tee.finish()
		}
		// After the shim, whose finish writes the translated body through it,
		// and before the cost, whose finish reads what this one released.
		if gw != nil {
			gw.finish()
		}
		if mgw != nil {
			mgw.finish()
		}
		if mw != nil {
			mw.finish()
		}
		// After the shim, whose finish writes the translated body through it.
		if cw != nil {
			cw.finish()
		}
		// The remap releases first: its output is what the SSE writer reads.
		if sttRemap != nil {
			sttRemap.finish()
			switch {
			case sttRemap.refused:
				slog.Debug("stt remap refused", "model", name, "format", sttReq.Format)
			case sttRemap.remapped:
				slog.Debug("stt body remapped", "model", name, "format", sttReq.Format,
					"backendBytes", sc.written, "includeBackend", sttReq.IncludeBackend)
			}
		}
		if sttSSE != nil {
			sttSSE.finish()
			switch {
			case sttSSE.synthesized:
				slog.Debug("stt stream synthesized", "model", name, "path", r.URL.Path,
					"bodyBytes", sc.written)
			case sttSSE.normalized:
				// A real stream that ended without the route's terminator
				// (oidio-stt does). One output contract, P35 §9.0b/§12.10.2.
				slog.Debug("stt stream terminated", "model", name, "path", r.URL.Path,
					"backendSentDone", sttSSE.sawDone)
			}
		}
		// The capability record learns from the backend's own answer (raw
		// tap). Never a resend: the caller already has it.
		if proxyErr == nil {
			c.learn(upHeaders)
			if c.tap != nil && !c.rewrote && c.reasoningHeader != "" {
				p.learnReplayRefusal(name, digest, c.tap.code, c.tap.body, c.body)
			}
		}
		status := sc.code
		errReason := ""
		if proxyErr != nil {
			errReason = proxyErr.Error()
		}
		if errors.Is(context.Cause(reqCtx), sched.ErrPreempted) {
			status, errReason = 499, "preempted" // slot reclaimed by a higher-priority group mid-request
		}
		if lw != nil {
			lw.done(name)
			if lw.cut != nil {
				// The caller got a finished stream, so the row says 200 and why.
				status, errReason, aborted = http.StatusOK, "loop cut: the model "+lw.cut.String(), false
				if zdr {
					errReason = "loop cut: the model " + zdrCutText(lw.cut) // the sample is reply text
				}
			}
		}
		if aborted && errReason == "" {
			errReason = "stream cut: the upstream broke off"
			if r.Context().Err() != nil {
				errReason = "stream cut: the caller hung up"
			}
		}
		guardRefused, guardStatus, streamEnd := (*guardVerdict)(nil), 0, "content_filter"
		if gw != nil {
			guardRefused, guardStatus = gw.Refused, gw.Status
		}
		if mgw != nil {
			guardRefused, guardStatus, streamEnd = mgw.Refused, mgw.Status, "stop_reason refusal"
		}
		if guardRefused != nil && errReason == "" {
			v := *guardRefused
			errReason, _ = guardrailFailBody(v, "tool_calls")
			if v.Unavailable != "" {
				errReason = fmt.Sprintf("guardrail %q could not check the tool calls: %s", v.Name, v.Unavailable)
			}
			if guardStatus != 0 {
				status = guardStatus
			} else {
				errReason += "; the stream ended with " + streamEnd
			}
		}
		var retryAfterMS int64
		if upstreamRefusal != 0 && errReason == "" {
			errReason = fmt.Sprintf("upstream %d", upstreamRefusal)
			retryAfterMS = max(time.Until(coolTo).Milliseconds(), 0)
		}
		// A backend's own 4xx/5xx with nothing above to say why: keep its
		// message. Without it a llama-server "request (89653 tokens) exceeds the
		// available context size (86016 tokens)" was a bare 400 in the activity
		// table, and only the journal said what happened.
		if errReason == "" && status >= 400 {
			errReason = upstreamErrorText(sc.buf)
			if zdr && errReason != "" {
				// A backend's error may quote the prompt or the reply.
				errReason = fmt.Sprintf("upstream %d (error text not stored: zdr)", status)
			}
		}
		// Meter the served request and resolve it to $ via the backend's cost
		// class. Audio routes carry no token usage, so they cost by byte size
		// (P9c/P9b, file-bytes basis): STT bills the uploaded INPUT audio; TTS
		// bills the synthesized OUTPUT audio (its JSON input is tiny). Text routes
		// extract token usage from the response. A cold load triggered by this
		// request also bills its swap energy to it. The cost is reported to the
		// scheduler (limit budgets + cost share currency) at release.
		var u usage
		var finishReason, upstreamID, upstreamModel string
		var thinking int
		var thinkingMeasured bool
		var speedSource string
		var costUSD float64
		var audioBytes int64
		var cCost, pCost, gCost float64 // per-class $ (cached, processed, generated)
		images := 0
		switch {
		case image:
			// Per IMAGE, from the request's `n` (default 1) — see
			// cost.ImageRequestUSD for why not per byte. Read from the request
			// rather than counted out of the response because the response is
			// megabytes of base64 that nothing else here needs to parse, and a
			// backend that honoured `n` partially is a backend bug rather than a
			// discount. Billed only on success: a 4xx/5xx generated no pixels,
			// and unlike TTS (whose byte meter goes to ~0 by itself on an error)
			// a count taken from the request would bill the full ask for a
			// failure.
			if status >= 200 && status < 300 {
				images = imagesFromBody(body)
				costUSD = p.cost.ImageRequestUSD(backend.Type, images)
			}
		case segment:
			// Per IMAGE: a request carries 1..16, run one at a time. Prefer the
			// shim's own count; fall back to counting what the request sent.
			if status >= 200 && status < 300 {
				images = segImagesFromReply(sc.buf, sc.tail)
				if images == 0 {
					images = segImagesFromRequest(body, r.Header.Get("Content-Type"))
				}
				if images == 0 {
					images = 1 // a 2xx processed at least one image
				}
				costUSD = p.cost.ImageRequestUSD(backend.Type, images)
			}
		case tts:
			audioBytes = sc.written
			costUSD = p.cost.AudioRequestUSD(backend.Type, int(sc.written))
		case audio:
			n := len(body)
			if audioBillBytes > 0 {
				n = audioBillBytes // see the STT form rewrite: corrallm's added bytes are not the caller's
			}
			audioBytes = int64(n)
			costUSD = p.cost.AudioRequestUSD(backend.Type, n)
		default:
			u = extractUsage(sc.buf, streaming)
			if !streaming && u.PromptTokens == 0 && len(sc.tail) > 0 {
				u = usageFromTail(sc.tail)
			}
			if nativeMessages {
				u = withClaudeEstimate(u, sc.buf, streaming, p.config().ClaudePrices.Shim())
			}
			finishReason = extractFinishReason(sc.buf, streaming)
			upstreamID, upstreamModel = extractReplyIdentity(sc.buf, streaming)
			thinking, thinkingMeasured = sc.thinkingTokens(u)
			if !thinkingMeasured && u.CompletionTokensDetails.ReasoningTokens != nil {
				thinking, thinkingMeasured = *u.CompletionTokensDetails.ReasoningTokens, true
			}
			if status >= 200 && status < 300 && u.PromptPerSec == 0 && u.PredictedPerSec == 0 {
				u, speedSource = upstreamSpeeds(u, upHeaders, streaming, upstreamStart, sc.firstWrite, sc.lastWrite)
			}
			cCost, pCost, gCost = p.classCost(backend, u)
			costUSD = cCost + pCost + gCost
		}
		// A DECLARED FREE TIER CHARGES NOTHING, and this box's coefficients are
		// not its bill. Without this, a remote on an energy-priced type (every
		// pooled free model carries `type: chat`) is metered at this box's
		// watt-hours for tokens processed on somebody else's hardware — a small
		// phantom charge, and a silent mis-billing at any real rate.
		//
		// The predicate is cost.NoCharge, the same one the dashboard classifies
		// with, so a stored row and the screen reporting it cannot disagree.
		//
		// `u.Cost <= 0` keeps the provider-reported override above authoritative:
		// if the upstream says a request cost money, it costs money whatever the
		// config declares, and that is the path a `freeTier` usd cap is charged
		// through. Only the TABLE-DERIVED figure is dropped.
		if p.free(backend, u) {
			costUSD, cCost, pCost, gCost = 0, 0, 0, 0
		}
		costUSD += loadCost
		freedInst, freedSlot := lease.freed(u)
		skipMax, skipWait := backend.SlotSkipBound()
		release(sched.Done{CostUSD: costUSD, SlotInstance: freedInst, Slot: freedSlot,
			SlotSkipMax: skipMax, SlotSkipWait: skipWait, PreferUnsettled: backend.SlotAwareDequeue})

		// Charge the metered cost against this backend's declared spend windows.
		// Here rather than in ObserveResponse because cost is only knowable now:
		// the response has been read, its tokens counted and priced. A backend
		// with no usd window is a no-op, so this runs unconditionally.
		// The caller's request allocation, once per served request — not per
		// upstream attempt, and not through ObserveResponse, whose 429 handling
		// would cool the caller's scope for a backend's refusal.
		p.chargeCaller(caller, cand, costUSD)
		if p.quota != nil && costUSD > 0 {
			p.chargeScopes(cand, costUSD)
		}

		// Prometheus: meter the served request — provider×model with per-class
		// token counts and dollar cost. Text routes split cached/processed/
		// generated; audio carries no token usage (costed by bytes). A cold-load
		// swap energy cost is reported under the "load" class.
		prov := backend.Provider()
		statusStr := strconv.Itoa(status)
		metrics.Request(prov, name, statusStr)
		if image {
			metrics.Cost(prov, name, "image", costUSD)
		} else if segment {
			metrics.Cost(prov, name, "segment", costUSD)
		} else if tts || audio {
			metrics.Cost(prov, name, "audio", costUSD)
		} else {
			proc := u.PromptTokens - u.CachedTokens
			if proc < 0 {
				proc = 0
			}
			metrics.Tokens(prov, name, "cached", u.CachedTokens)
			metrics.Tokens(prov, name, "processed", proc)
			metrics.Tokens(prov, name, "generated", u.CompletionTokens)
			metrics.Cost(prov, name, "cached", cCost)
			metrics.Cost(prov, name, "processed", pCost)
			metrics.Cost(prov, name, "generated", gCost)
		}
		metrics.Cost(prov, name, "load", loadCost)

		var respBody string
		if image && status >= 200 && status < 300 {
			// A SUCCESSFUL image response is {data:[{b64_json:"iVBOR…"}]} — one
			// 1024² PNG is ~1.5 MB of base64. capturePayload would cut it at
			// payloadCap and store 4 KiB of base64 that is neither a picture nor
			// valid JSON: unviewable, unreplayable, and indistinguishable at a
			// glance from a real captured reply. Summarize instead, the way TTS
			// summarizes its binary.
			//
			// A FAILED one falls through to the normal capture on purpose. That
			// body is a small JSON error and it is the only thing in the row
			// that says what went wrong, so it is exactly what must not be
			// dropped. This is the difference from TTS, which summarizes
			// unconditionally and loses its errors.
			if p.capturePayloads {
				n := images
				if n == 0 {
					n = imagesFromBody(body)
				}
				respBody = fmt.Sprintf("<%d image(s), %d bytes>", n, sc.written)
			}
		} else if segment && status >= 200 && status < 300 {
			if p.capturePayloads {
				respBody = fmt.Sprintf("<%d image(s) segmented, %d bytes>", images, sc.written)
			}
		} else if tts {
			if p.capturePayloads {
				respBody = fmt.Sprintf("<audio, %d bytes>", sc.written)
			}
		} else {
			respBody = p.capturePayload(sc.buf, false, "", payloadCap)
		}
		var respHeaders string
		if p.capturePayloads {
			respHeaders = keptHeaders(upHeaders)
		}
		var ttfbMS int64
		if !sc.firstWrite.IsZero() {
			ttfbMS = sc.firstWrite.Sub(start).Milliseconds()
		}
		// It served, so whatever it was refusing for, it has stopped.
		if status >= 200 && status < 300 {
			p.clearRefusal(name)
		}
		// KV-pool accounting (P89). The refusal text is parsed from the raw
		// reply: errReason may be the ZDR placeholder, and the sizes are numbers.
		var kvErrText string
		kvFullSeen := kvFullReply(status, sc.buf, sc.tail)
		if kvAsk != nil && status == http.StatusBadRequest {
			kvErrText = upstreamErrorText(sc.buf)
		}
		kv := kvRow(kvAsk, u, kvHeld.d, kvRetried, kvFullSeen, status, kvErrText)
		if kv != nil {
			metrics.KV(name, kv.Overshoot, kv.Measured, kvHeld.d, kv.KVFull, kv.CapReq > 0)
		}
		act := store.Activity{
			KV:     kv,
			Served: name, Requested: served, Placement: placement, Key: key, Path: r.URL.Path, Status: status,
			ServedDigest: answeredDigest(answered, digest),
			UpstreamID:   upstreamID, UpstreamModel: upstreamModel, Streamed: streaming,
			DwellMS: time.Since(start).Milliseconds(), PromptTokens: u.PromptTokens,
			CompletionTokens: u.CompletionTokens, CachedTokens: u.CachedTokens,
			PromptPerSec: u.PromptPerSec, PredictedPerSec: u.PredictedPerSec, SpeedSource: speedSource,
			CostUSD: costUSD, QueuedMS: queuedMS, LoadMS: loadMS,
			AudioBytes: audioBytes, Error: errReason, TTFBMs: ttfbMS,
			ReqBody: reqBody, RespBody: respBody, RespHeaders: respHeaders, FinishReason: finishReason,
			RetryAfterMS:    retryAfterMS,
			ReasoningTokens: thinking, ReasoningMeasured: thinkingMeasured,
			Note: strings.Join(c.notes, "; "), InflightID: takeMarker(),
		}
		// After the reply is written, from what it reported: never changes
		// what the caller got.
		if status >= 200 && status < 300 && !aborted {
			act.Cache = p.attributeCache(r, pr, name, backend, u)
			if act.Cache != nil {
				act.Cache.Affinity = lease.outcome
			}
		}
		if id := p.logReq(r, act); act.Cache != nil && id > 0 {
			p.cacheTracker.Committed(act.Cache.Conversation, act.Cache.TS, id)
		}
		if aborted {
			// Metered and logged; now abort the connection as ReverseProxy
			// would have, so a caller still connected sees a broken stream
			// rather than a clean end to a truncated one.
			panic(http.ErrAbortHandler)
		}
		return
	}

	// Exhausted the list without serving.
	if bestBP != nil {
		bestBP.Reason = "exhausted"
		promised := writeBackpressure(w, bestBP, ensureTicket(r))
		p.logReq(r, store.Activity{Served: served, Requested: served, RefusedBy: refusedBy(bestBP), Key: key, Path: r.URL.Path,
			Status: http.StatusTooManyRequests, DwellMS: time.Since(start).Milliseconds(),
			QueuedMS: queuedMS, LoadMS: loadMS, Error: "exhausted", ReqBody: reqBody,
			RetryAfterMS: promised})
		return
	}
	http.Error(w, `{"error":{"message":"no backend available"}}`, http.StatusServiceUnavailable)
	// The row says WHY when a backend gave a reason. The wire response is left
	// alone: callers parse it, and the upstream's status is the operator's
	// business rather than something to hand every caller.
	exhaustedReason := "no backend available"
	if lastHardFail != "" {
		exhaustedReason = lastHardFail
	}
	p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
		Status: http.StatusServiceUnavailable, DwellMS: time.Since(start).Milliseconds(),
		QueuedMS: queuedMS, LoadMS: loadMS, Error: exhaustedReason, ReqBody: reqBody})
}

// handleRealtime is the live-transcription edge (P9e): a WebSocket session that
// streams audio in and transcripts out for its whole lifetime. It resolves the
// served model from the ?model= query (a continuous stream has no JSON body to
// read), admits one fairshare slot held for the session, ensures the backend is
// ready, then upgrades + byte-proxies until either side closes or the slot is
// preempted. corrallm stays a transparent pipe — VAD/chunking live in the backend
// (e.g. Speaches), device capture in the client.
func (p *Proxy) handleRealtime(w http.ResponseWriter, r *http.Request) {
	if p.draining() && p.handOver(w, r, "", nil, 0) {
		return
	}
	handed := p.handedWait(r)
	served := r.URL.Query().Get("model")
	if served == "" {
		http.Error(w, `{"error":{"message":"missing \"model\" query param"}}`, http.StatusBadRequest)
		return
	}
	cands, ok := p.config().ResolveServed(served)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "invalid_request_error", p.noSuchModel(served))
		return
	}

	// /v1/realtime carries two transports. A WebSocket upgrade (GET + Upgrade:
	// websocket) streams audio through corrallm (hijacked, fully metered). A POST
	// is the WebRTC SDP offer — corrallm only brokers signaling: it reverse-proxies
	// the handshake; the media then flows client↔backend directly (P2P), so there
	// are no audio bytes to meter here.
	ws := r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")

	start := time.Now().Add(-handed) // see handleInference
	key := callerKey(r)
	// Same operator-order filter as the inference path: skip paused members so
	// the walk never queues for an admission slot on a model that will not
	// serve, and 503 when the lane has nothing left.
	if kept := p.filterByPaused(cands); len(kept) == 0 {
		p.writePaused(w, r, served, key, cands, start, "")
		return
	} else {
		cands = kept
	}
	rtCaller := p.resolveCaller(key)
	if msg := p.revokedKey(rtCaller); msg != "" {
		openAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "", msg)
		return
	}
	key = rtCaller.Key
	groupName, group := rtCaller.GroupName, rtCaller.Group
	if rtCaller.Denied {
		w.Header().Set(HeaderGroupDenied, rtCaller.Requested)
	}
	weight := group.EffectiveWeight()
	// A realtime session is long-lived by construction — the request that most
	// deserves to be visible while it runs, and the one an operator is most
	// likely to need to end.
	sessCtx, cancelReq := context.WithCancelCause(r.Context())
	defer cancelReq(nil)
	r = r.WithContext(sessCtx)
	live := p.beginInflight(r, served, groupName, key, true, retryableRequest(r), cancelReq)
	defer p.endInflight(live)
	topQuality := config.MaxQuality(cands)
	ordered := orderCandidates(cands, p.nextRR(served))
	var lastBP *sched.BackpressureError
	// Cumulative across the walk, same as the chat path: a session that queued
	// on one backend, spilled and queued again must report both waits.
	queuedMS := handed.Milliseconds()
	var loadMS int64

	for _, idx := range ordered {
		cand := cands[idx]
		backend := cand.Model
		if !group.AcceptsQuality(backend.Quality, topQuality) {
			continue
		}
		name := cand.Name
		stage := group.StageFor(backend.Type)

		admitStart := time.Now()
		release, reqCtx, err := p.admit(p.admitCtx(r.Context(), r, key), name, backend, groupName, weight, group.Interruptible, stage)
		queuedMS += time.Since(admitStart).Milliseconds()
		if errors.Is(err, sched.ErrDraining) {
			if p.handOver(w, r, "", nil, time.Since(start)) {
				return // the successor takes the session
			}
			p.refuseUnhanded(w, r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
				DwellMS: time.Since(start).Milliseconds(), QueuedMS: queuedMS, LoadMS: loadMS})
			return
		}
		if err != nil {
			var bp *sched.BackpressureError
			if errors.As(err, &bp) {
				if bp.Reason == "spill" {
					lastBP = keepSoonest(lastBP, bp)
					continue
				}
				promised := writeBackpressure(w, bp, ensureTicket(r))
				p.logReq(r, store.Activity{Served: served, Requested: served, RefusedBy: refusedBy(bp), Key: key, Path: r.URL.Path,
					Status: http.StatusTooManyRequests, DwellMS: time.Since(start).Milliseconds(),
					QueuedMS: queuedMS, LoadMS: loadMS, Error: bp.Reason, RetryAfterMS: promised})
				return
			}
			p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
				Status: 499, DwellMS: time.Since(start).Milliseconds(), QueuedMS: queuedMS, LoadMS: loadMS, Error: queuedCancelReason(err)})
			return
		}
		p.markInflight(live, inflightLoading, name)

		loadStart := time.Now()
		pr, done, _, err := p.mgr.EnsureReady(proc.WithRequester(reqCtx, key), name, backend, cand.Sticky, cand.Credential)
		loadMS += time.Since(loadStart).Milliseconds()
		if err != nil {
			release()
			// Transient capacity → backpressure, same rationale as the
			// inference path above (429 + Retry-After, not a bare 503).
			var ce *proc.CapacityError
			if errors.As(err, &ce) && !ce.Permanent {
				lastBP = keepSoonest(lastBP, &sched.BackpressureError{
					Reason:     "capacity",
					RetryAfter: ce.RetryAfter,
					Backend:    name,
				})
			}
			slog.Warn("realtime backend unavailable, spilling", "backend", name, "err", err)
			p.markInflight(live, inflightQueued, "")
			continue
		}
		// Same abort-panic guard as the inference path: never leak the residency
		// ref (done is sync.Once-guarded; inline calls stay no-ops).
		defer done()

		// Rewrite the model to the id the backend knows, exactly as the
		// inference path rewrites the body — realtime carries the model in the
		// QUERY STRING, and that was never rewritten. So corrallm forwarded the
		// served name to a backend that has never heard of it and every
		// extension-provided realtime model answered 404 "has no realtime
		// transcription", while the same model worked over batch STT.
		// Both transports need it: the WebSocket upgrade and the WebRTC SDP
		// POST are both proxied straight off r.URL.
		if upstream := upstreamID(backend, pr); upstream != "" {
			q := r.URL.Query()
			q.Set("model", upstream)
			r.URL.RawQuery = q.Encode()
		}

		if !ws {
			// WebRTC signaling: reverse-proxy the SDP offer→answer. The slot is held
			// only for the handshake (the P2P media session isn't tracked here); no
			// audio traverses corrallm, so AudioBytes stays 0.
			sc := &statusCapture{ResponseWriter: w, live: live}
			newReverseProxy(pr.Target).ServeHTTP(sc, r.WithContext(reqCtx))
			done()
			status := sc.code
			if status == 0 {
				status = http.StatusOK
			}
			release(sched.Done{})
			p.logReq(r, store.Activity{Served: name, Requested: served, Key: key, Path: r.URL.Path,
				Status: status, DwellMS: time.Since(start).Milliseconds(), QueuedMS: queuedMS, LoadMS: loadMS})
			return
		}

		// Proxy the session under reqCtx so a preemption (ErrPreempted) tears down
		// the upgraded conn. Meter the audio streamed IN (client→backend bytes).
		p.markInflight(live, inflightStreaming, name)
		inBytes, reapReason, wsErr := p.proxyWebSocket(w, r, pr.Target, reqCtx)
		done()
		status, errReason := 200, ""
		switch {
		case errors.Is(context.Cause(reqCtx), sched.ErrPreempted):
			status, errReason = 499, "preempted"
		case wsErr != nil:
			status, errReason = http.StatusBadGateway, wsErr.Error()
		case reapReason != "":
			status, errReason = http.StatusRequestTimeout, reapReason // idle / max-session reaped
		}
		costUSD := p.cost.AudioRequestUSD(backend.Type, int(inBytes))
		release(sched.Done{CostUSD: costUSD})
		p.logReq(r, store.Activity{Served: name, Requested: served, Key: key, Path: r.URL.Path,
			Status: status, DwellMS: time.Since(start).Milliseconds(), QueuedMS: queuedMS, LoadMS: loadMS,
			AudioBytes: inBytes, CostUSD: costUSD, Error: errReason})
		return
	}

	if lastBP != nil {
		lastBP.Reason = "exhausted"
		promised := writeBackpressure(w, lastBP, ensureTicket(r))
		p.logReq(r, store.Activity{Served: served, Requested: served, RefusedBy: refusedBy(lastBP), Key: key, Path: r.URL.Path,
			Status: http.StatusTooManyRequests, DwellMS: time.Since(start).Milliseconds(),
			QueuedMS: queuedMS, LoadMS: loadMS, Error: "exhausted", RetryAfterMS: promised})
		return
	}
	http.Error(w, `{"error":{"message":"no backend available"}}`, http.StatusServiceUnavailable)
	p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
		Status: http.StatusServiceUnavailable, DwellMS: time.Since(start).Milliseconds(),
		QueuedMS: queuedMS, LoadMS: loadMS, Error: "no backend available"})
}

// countingWriter tallies bytes written through it (P9e session metering + idle
// detection). The counter is atomic so the reaper goroutine can read it live.
type countingWriter struct {
	w io.Writer
	n *int64
}

func (c countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	atomic.AddInt64(c.n, int64(n))
	return n, err
}

// proxyWebSocket completes a WebSocket upgrade against the target and copies bytes
// both ways until either side closes, ctx is canceled (preemption/shutdown), or the
// reaper trips (idle / max-session). Returns the client→backend byte count (audio
// in) and a reap reason ("" on a clean close or remote-driven end).
func (p *Proxy) proxyWebSocket(w http.ResponseWriter, r *http.Request, t *config.ProxyTarget, ctx context.Context) (int64, string, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return 0, "", errors.New("response writer is not a Hijacker")
	}
	backConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", t.URL.Host)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return 0, "", err
	}
	defer func() { _ = backConn.Close() }()

	// Forward the upgrade request to the backend (auth headers injected for remote).
	out := r.Clone(ctx)
	out.URL.Scheme, out.URL.Host, out.Host = t.URL.Scheme, t.URL.Host, t.URL.Host
	for k, v := range t.Headers {
		out.Header.Set(k, v)
	}
	if err := out.Write(backConn); err != nil {
		http.Error(w, "backend write", http.StatusBadGateway)
		return 0, "", err
	}
	backRd := bufio.NewReader(backConn)
	resp, err := http.ReadResponse(backRd, out)
	if err != nil {
		http.Error(w, "backend read", http.StatusBadGateway)
		return 0, "", err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		// Backend declined the upgrade — relay its response verbatim and stop.
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		_ = resp.Body.Close()
		return 0, "", fmt.Errorf("backend refused upgrade: %s", resp.Status)
	}

	cliConn, cliRW, err := hj.Hijack()
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = cliConn.Close() }()
	// Complete the handshake to the client (101 + the backend's upgrade headers).
	if _, err := fmt.Fprint(cliConn, "HTTP/1.1 101 Switching Protocols\r\n"); err != nil {
		return 0, "", err
	}
	_ = resp.Header.Write(cliConn)
	if _, err := fmt.Fprint(cliConn, "\r\n"); err != nil {
		return 0, "", err
	}

	// Tear down both ends when the slot is preempted or the server shuts down.
	go func() {
		<-ctx.Done()
		_ = backConn.Close()
		_ = cliConn.Close()
	}()

	var inBytes, outBytes int64
	var reapCode int32 // 0 none · 1 idle · 2 max (atomic)
	// Reaper: close a session that goes silent (no bytes either way for
	// realtimeIdle) or runs past realtimeMaxSession, so a stuck client can't hold
	// its slot forever. Byte counts are live (countingWriter), not end-of-copy
	// totals, so the idle check sees real traffic.
	if p.realtimeIdle > 0 || p.realtimeMaxSession > 0 {
		sessionStart := time.Now()
		tick := time.Second
		if p.realtimeIdle > 0 && p.realtimeIdle < 4*time.Second {
			tick = p.realtimeIdle / 4
		}
		if tick < 20*time.Millisecond {
			tick = 20 * time.Millisecond
		}
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			tk := time.NewTicker(tick)
			defer tk.Stop()
			var lastN int64
			lastChange := sessionStart
			for {
				select {
				case <-stop:
					return
				case <-ctx.Done():
					return
				case now := <-tk.C:
					if p.realtimeMaxSession > 0 && now.Sub(sessionStart) > p.realtimeMaxSession {
						atomic.StoreInt32(&reapCode, 2)
						_ = backConn.Close()
						_ = cliConn.Close()
						return
					}
					n := atomic.LoadInt64(&inBytes) + atomic.LoadInt64(&outBytes)
					switch {
					case n != lastN:
						lastN, lastChange = n, now
					case p.realtimeIdle > 0 && now.Sub(lastChange) > p.realtimeIdle:
						atomic.StoreInt32(&reapCode, 1)
						_ = backConn.Close()
						_ = cliConn.Close()
						return
					}
				}
			}
		}()
	}

	errc := make(chan error, 2)
	go func() { _, e := io.Copy(countingWriter{backConn, &inBytes}, cliRW); errc <- e }()  // client→backend (audio)
	go func() { _, e := io.Copy(countingWriter{cliConn, &outBytes}, backRd); errc <- e }() // backend→client (transcripts)
	<-errc                                                                                 // first side closed → end the session
	_ = backConn.Close()                                                                   // unblock the other copy
	_ = cliConn.Close()
	<-errc // wait for both copies so the audio-in count is complete before we read it

	reason := ""
	switch atomic.LoadInt32(&reapCode) {
	case 1:
		reason = "idle timeout"
	case 2:
		reason = "max session"
	}
	return atomic.LoadInt64(&inBytes), reason, nil
}

// partitionResident stably splits walk into resident-first order: candidates
// whose model is in the resident set keep their relative (quality) order at the
// front, the rest follow in their original order. len<2 is returned as-is. The
// engine of preferResident.
// filterByQuota (P16) drops candidates the free-tier ledger knows are exhausted
// or cooling from a 429, so a lane routes to a backend WITH budget rather than
// eating the 429. Local backends are always Available (no rate-limit headers),
// so a lane with a local floor never empties. If the filter WOULD empty the walk
// (a free-only lane, all spent), the unfiltered walk is kept — trying an
// exhausted backend for its own honest error beats a blind 503.
// filterByPaused drops candidates an operator has taken out of service.
//
// EnsureReady refuses a paused model on its own, so this is not what enforces a
// pause — it is what keeps the enforcement from costing anything. Without it a
// request for a lane whose top member is paused takes an admission slot on that
// member first, and under a `queue` stage BLOCKS there waiting for a slot on a
// model that will never serve, before finally spilling. Filtering first makes
// the walk skip it outright.
//
// No keep-all fallback (unlike filterByQuota, deliberately): if every member of
// a lane is paused there is nothing honest left to try, and the empty result is
// the correct answer rather than a reason to relax the operator's order.
// pauseResumeIn reports how long until the SOONEST of these candidates' pauses
// lifts on its own, and whether any of them has a scheduled resume at all.
//
// The soonest, matching soonestRetryAfter's rule for the contention path: with
// a lane, service returns the moment ANY member does. A candidate paused
// indefinitely contributes nothing — it has no resume time to offer — but it
// does not veto a sibling that has one, so a lane holding both still answers
// with the sibling's.
//
// ok=false means "no honest interval exists", which is the original state:
// nothing paused, or everything paused indefinitely.
func (p *Proxy) pauseResumeIn(cands []config.Candidate, now time.Time) (time.Duration, bool) {
	var soonest time.Time
	for _, c := range cands {
		pz, ok := p.mgr.PauseOf(c.Name)
		if !ok || pz.ResumeAt.IsZero() {
			continue
		}
		if soonest.IsZero() || pz.ResumeAt.Before(soonest) {
			soonest = pz.ResumeAt
		}
	}
	if soonest.IsZero() {
		return 0, false
	}
	// Floor at a second: a pause in its final milliseconds would otherwise
	// advertise 0 and invite a hot retry loop, which is the behavior this
	// header exists to prevent.
	if d := soonest.Sub(now); d > time.Second {
		return d, true
	}
	return time.Second, true
}

// pauseRetryAfter is the longest a paused model tells callers to wait: come
// back in 30 seconds, and again after that, until the pause lifts.
//
// Was five minutes, and the time left on a timed pause when sooner. Both were
// wrong in the same way: a pause routinely ends EARLY — a build benchmark
// paused Swift for 2.3 minutes but told aw4 4, and a deploy paused it for 45
// seconds but told aw4 5 — and a caller already asleep cannot be called back.
// The model then sits idle with work waiting. A 30-second poll costs one cheap
// 429 per caller per interval; an early resume costs at most 30 seconds.
const pauseRetryAfter = 30 * time.Second

// writePaused answers a request whose every candidate is paused.
//
// 429 with a Retry-After, on every request until the pause lifts. A pause is
// how an operator borrows the card for a while — a test, a measurement — and
// the caller's job meanwhile is to wait and come back, which is exactly what a
// 429 + Retry-After tells every OpenAI client. It was a bare 503 until
// 2026-10-01, on the reasoning that a pause is a decision rather than
// congestion; in practice that read as "broken" to the caller, which then
// either gave up or retried on its own schedule.
//
// The interval is the time left on a timed pause when that is sooner than
// pauseRetryAfter, else pauseRetryAfter: a pause lifting in ten seconds says
// ten, anything longer (or indefinite) says thirty and keeps saying it.
//
// Deliberately NOT routed through writeBackpressure: that path is EWMA
// guesswork about congestion and emits the X-RateLimit-* family, neither of
// which describes a pause.
func (p *Proxy) writePaused(w http.ResponseWriter, r *http.Request, served, key string,
	cands []config.Candidate, start time.Time, reqBody string) {
	wait := pauseRetryAfter
	if d, ok := p.pauseResumeIn(cands, time.Now()); ok && d < wait {
		wait = d
	}
	secs := int(wait.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	// The first paused rung, the one the walk would have tried first, is the
	// one that refused. Its reason goes to the caller and the activity row: a
	// pause is often automatic (a build benchmark), and "paused" alone sends
	// whoever reads it looking at budgets instead.
	var refused, reason string
	for _, c := range cands {
		if pz, ok := p.mgr.PauseOf(c.Name); ok {
			refused, reason = c.Name, pz.Reason
			break
		}
	}
	msg, logged := served+" is paused", "model paused"
	if reason != "" {
		msg += ": " + reason
		logged += ": " + reason
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = fmt.Fprintf(w, `{"error":{"message":%s,"type":"paused","retry_after":%d}}`,
		jsonString(fmt.Sprintf("%s; retry after %d seconds", msg, secs)), secs)
	p.logReq(r, store.Activity{Served: served, Requested: served, RefusedBy: refused, Key: key, Path: r.URL.Path,
		Status: http.StatusTooManyRequests, DwellMS: time.Since(start).Milliseconds(),
		Error: logged, ReqBody: reqBody, RetryAfterMS: int64(secs) * 1000})
}

// writeBudgetExhausted answers a request every candidate of which is held by a
// hard limit: 429 with Retry-After, because unlike a permission this clears on
// its own as the window leaks.
func (p *Proxy) writeBudgetExhausted(w http.ResponseWriter, r *http.Request, served, key string,
	cands []config.Candidate, wait time.Duration, start time.Time, reqBody string) {
	secs := int((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	p.alert.Send("budget/"+served, served+": spend cap reached",
		fmt.Sprintf("A hard spend limit on **%s** is full. Requests are refused for %s.", served,
			(time.Duration(secs)*time.Second).String()), "money_with_wings")
	var scopes []string
	for _, c := range cands {
		scopes = append(scopes, c.QuotaScopes(p.config())...)
	}
	notes := p.budgetNotes(scopes)
	msg := fmt.Sprintf("%s: refused by a spending limit; retry after %d seconds", served, secs)
	if len(notes) > 0 {
		msg = fmt.Sprintf("%s: refused by %s. This is not your key's own limit: no request on this model is served until then.",
			served, summaries(notes))
	}
	status := refusalStatus(notes, secs, w)
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"message":%s,"type":"budget_exhausted","retry_after":%d,"budgets":%s}}`,
		jsonString(msg), secs, mustJSON(notes))
	var refused string
	if len(cands) > 0 {
		refused = cands[0].Name
	}
	p.logReq(r, store.Activity{Served: served, Requested: served, RefusedBy: refused, Key: key, Path: r.URL.Path,
		Status: status, DwellMS: time.Since(start).Milliseconds(),
		Error: "hard budget exhausted: " + msg, ReqBody: reqBody, RetryAfterMS: int64(secs) * 1000})
}

// writeAllocationExhausted refuses a caller whose own hard budget, or its
// parent's, is full (P56, P65). Same 429 shape as a backend's budget, with its
// own type so a client can tell "your key's budget is spent" from "the
// backend is out". full are the budget scopes that refused; the message names
// each one — whose, which selector, how much of how much.
func (p *Proxy) writeAllocationExhausted(w http.ResponseWriter, r *http.Request, served string, caller config.Caller,
	full []string, wait time.Duration, start time.Time, reqBody string) {
	key := caller.Key
	name := p.keyName(key)
	notes := p.budgetNotesFor(caller, full)
	msg := "this key's budget is used up (hard limit)"
	if len(notes) > 0 {
		msg = "refused by " + summaries(notes)
	}
	ask := ". Ask the owner for more with POST /v1/access-requests (see /v1/capabilities, or `corrallm request more`)."
	if caller.Parent != "" {
		ask = ". Ask the key that made this one, or the owner (`corrallm request more`)."
	}
	if wait == 0 {
		// Only a one-off (`per: total`) budget is full: it never refills, so
		// there is no retry to promise.
		p.alert.Send("allocation/"+key, name+": budget spent",
			fmt.Sprintf("Caller **%s**: %s. Its requests are refused until it gets more.", name, msg), "money_with_wings")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%s,"type":"allocation_spent","budgets":%s}}`,
			jsonString(msg+ask), mustJSON(notes))
		p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
			Status: http.StatusPaymentRequired, DwellMS: time.Since(start).Milliseconds(),
			Error: "one-off budget spent: " + msg, ReqBody: reqBody})
		return
	}
	secs := int((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	p.alert.Send("allocation/"+key, name+": allocation reached",
		fmt.Sprintf("Caller **%s**: %s. Its requests are refused for %s.", name, msg,
			(time.Duration(secs)*time.Second).String()), "money_with_wings")
	status := refusalStatus(notes, secs, w)
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"message":%s,"type":"allocation_exhausted","retry_after":%d,"budgets":%s}}`,
		jsonString(msg+ask), secs, mustJSON(notes))
	p.logReq(r, store.Activity{Served: served, Requested: served, Key: key, Path: r.URL.Path,
		Status: status, DwellMS: time.Since(start).Milliseconds(),
		Error: "key budget exhausted: " + msg, ReqBody: reqBody, RetryAfterMS: int64(secs) * 1000})
}

func (p *Proxy) filterByPaused(cands []config.Candidate) []config.Candidate {
	kept := make([]config.Candidate, 0, len(cands))
	for _, c := range cands {
		if !p.mgr.IsPaused(c.Name) {
			kept = append(kept, c)
		}
	}
	return kept
}

// routeEmits is what each gated inference route requires a model to RETURN
// (P9h). One entry today: this is the shape the rest of the surface would move
// onto, not a table that is already authoritative — see the gate in
// handleInference for why the audio and chat routes are deliberately absent.
var routeEmits = map[string]string{
	"/v1/images/generations":   config.ModalityImage,
	"/v1/images/segmentations": config.ModalityMask,
}

// modelIO is a candidate's inputs/outputs. The cost model is the one that knows
// whether a type is audio, which is what EffectiveModalities needs to default
// an undeclared, unprobed model's inputs — so this lives on the Proxy rather
// than in config.
func (p *Proxy) modelIO(c config.Candidate) config.IO {
	return config.ModelIO(c.Name, c.Model, p.cost.IsAudioType(c.Model.Type))
}

// filterByOutput keeps only the candidates that RETURN the given modality.
//
// A filter and not a single check because a lane may mix members: a lane
// holding one generator alongside chat models still answers an image request,
// on the generator, instead of being refused because its primary member was
// listed first.
func (p *Proxy) filterByOutput(cands []config.Candidate, want string) []config.Candidate {
	kept := make([]config.Candidate, 0, len(cands))
	for _, c := range cands {
		if p.modelIO(c).Emits(want) {
			kept = append(kept, c)
		}
	}
	return kept
}

// filterByQuota drops candidates out of budget. A HARD limit's candidate is
// dropped unconditionally; the soft fallback below only ever restores
// candidates that passed that check. When hard limits leave nothing, the
// result is empty and wait is the soonest any of them admits again.
func (p *Proxy) filterByQuota(cands []config.Candidate) (out []config.Candidate, wait time.Duration) {
	if p.quota == nil {
		return cands, 0
	}
	allowed := make([]config.Candidate, 0, len(cands))
	for _, c := range cands {
		blocked, until := false, time.Duration(0)
		for _, sc := range c.QuotaScopes(p.config()) {
			b, d := p.quota.HardBlocked(sc)
			if config.IsProviderScope(sc) {
				b, d = p.provBlocked(sc, c.Name) // ceilings and the chunk walk
			}
			if b {
				blocked = true
				if d > until {
					until = d
				}
			}
		}
		if !blocked {
			allowed = append(allowed, c)
		} else if wait == 0 || until < wait {
			wait = until
		}
	}
	if len(allowed) == 0 {
		return nil, wait
	}
	cands = allowed
	kept := make([]config.Candidate, 0, len(cands))
	for _, c := range cands {
		// Every scope must have room. A credential under its own cap still
		// cannot spend past its provider's, and nothing past the box's.
		ok := true
		for _, sc := range c.QuotaScopes(p.config()) {
			avail := p.quota.Available
			if config.IsProviderScope(sc) {
				avail = p.quota.CeilingAvailable // the chunks passed above
			}
			if !avail(sc) {
				ok = false
				break
			}
		}
		if ok {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return cands, 0
	}
	return kept, 0
}

func partitionResident(walk []int, cands []config.Candidate, resident map[string]bool) []int {
	if len(walk) < 2 {
		return walk
	}
	warm, cold := walk[:0:0], make([]int, 0, len(walk))
	for _, idx := range walk {
		if resident[cands[idx].Name] {
			warm = append(warm, idx)
		} else {
			cold = append(cold, idx)
		}
	}
	return append(warm, cold...)
}

// residentBackends returns the set of model names that are currently warm —
// ready or mid-load. A mid-load model counts so a preferResident group
// coalesces onto an in-flight load rather than kicking off a second cold load
// of a different tier.
func (p *Proxy) residentBackends() map[string]bool {
	out := map[string]bool{}
	for _, m := range p.mgr.Snapshot().Models {
		switch proc.State(m.State) {
		case proc.StateReady, proc.StateLoading:
			out[m.Name] = true
		}
	}
	return out
}

// orderCandidates returns candidate indices in fall-through order: highest
// quality tier first, descending (the degrade ladder, P7). Within a tier, types
// appear in first-appearance order and same-type candidates rotate by rr (round
// robin across cost-equivalent peers). Uniform quality → a single tier →
// list order with type-rr (no regression for lanes that don't use quality).
func orderCandidates(cands []config.Candidate, rr uint64) []int {
	// Keyed by float now that a tier can sit between two others (1.5). Exact
	// equality is the right test here despite these being floats: a tier key
	// comes from the same parsed config value every time, not from arithmetic,
	// so two models written `quality: 1.5` produce bit-identical keys.
	tiers := map[float64][]int{}
	var qualities []float64
	for i, c := range cands {
		if _, seen := tiers[c.Model.Quality]; !seen {
			qualities = append(qualities, c.Model.Quality)
		}
		tiers[c.Model.Quality] = append(tiers[c.Model.Quality], i)
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(qualities))) // best quality first
	out := make([]int, 0, len(cands))
	for _, q := range qualities {
		out = append(out, orderByTypeRR(tiers[q], cands, rr)...)
	}
	return out
}

// orderByTypeRR orders a single quality tier's indices: types in first-appearance
// order, same-type candidates rotated by rr.
func orderByTypeRR(idxs []int, cands []config.Candidate, rr uint64) []int {
	var typeOrder []string
	byType := map[string][]int{}
	for _, i := range idxs {
		t := cands[i].Model.Type
		if _, seen := byType[t]; !seen {
			typeOrder = append(typeOrder, t)
		}
		byType[t] = append(byType[t], i)
	}
	out := make([]int, 0, len(idxs))
	for _, tp := range typeOrder {
		s := byType[tp]
		n := len(s)
		start := int(rr % uint64(n))
		for k := 0; k < n; k++ {
			out = append(out, s[(start+k)%n])
		}
	}
	return out
}

// clampMaxTokens enforces a model's MaxTokens cap on the outgoing request body
// (P7): a present max_tokens/max_completion_tokens larger than the cap is reduced
// to it, and if neither is present the cap is set as max_tokens. Returns body
// unchanged when the model declares no cap or the body isn't JSON.
// rewriteModelField replaces the request body's top-level `model` with the
// upstream's own id. corrallm routes on the served name, but a remote provider
// only knows its own model id (Groq "llama-3.3-70b-versatile"), so the name has
// to be swapped on the way out. Same map[string]json.RawMessage approach as
// clampMaxTokens: it preserves every other field verbatim and is a no-op on a
// body that does not parse as JSON or carries no `model` (e.g. multipart audio),
// so a bad body forwards unchanged rather than being dropped.
func rewriteModelField(body []byte, upstream string) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	if _, ok := m["model"]; !ok {
		return body
	}
	nv, err := json.Marshal(upstream)
	if err != nil {
		return body
	}
	m["model"] = nv
	if out, err := json.Marshal(m); err == nil {
		return out
	}
	return body
}

// rewriteModelMultipart replaces the `model` form field of a multipart body with
// the upstream's own id, returning the rebuilt body and its new Content-Type
// (the boundary changes). Reports false and leaves the caller's body alone on
// any parse failure — forwarding an unmodified body is recoverable, corrupting
// one is not.
//
// The audio routes need this because rewriteModelField is JSON-only: an
// extension's models are served as oidio-* but oidio knows them as stt,
// stt-diarize, tts and realtime-stt, and without the swap every transcription
// got a 404 for a model the backend had never heard of.
func rewriteModelMultipart(body []byte, contentType, upstream string) ([]byte, string, bool) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", false
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, "", false
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	seen := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", false
		}
		var w io.Writer
		if fn := part.FileName(); fn != "" {
			w, err = mw.CreateFormFile(part.FormName(), fn)
		} else {
			w, err = mw.CreateFormField(part.FormName())
		}
		if err != nil {
			return nil, "", false
		}
		if part.FormName() == "model" {
			seen = true
			if _, err := io.WriteString(w, upstream); err != nil {
				return nil, "", false
			}
			// Drain so the reader advances to the next part.
			if _, err := io.Copy(io.Discard, part); err != nil {
				return nil, "", false
			}
			continue
		}
		if _, err := io.Copy(w, part); err != nil {
			return nil, "", false
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", false
	}
	if !seen {
		return nil, "", false
	}
	return out.Bytes(), mw.FormDataContentType(), true
}

func clampMaxTokens(body []byte, b config.Model) []byte {
	if b.MaxTokens <= 0 {
		return body
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	changed := false
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		raw, ok := m[field]
		if !ok {
			continue
		}
		var v float64
		if json.Unmarshal(raw, &v) == nil && int(v) > b.MaxTokens {
			m[field] = json.RawMessage(strconv.Itoa(b.MaxTokens))
			changed = true
		}
	}
	if _, ok1 := m["max_tokens"]; !ok1 {
		if _, ok2 := m["max_completion_tokens"]; !ok2 {
			m["max_tokens"] = json.RawMessage(strconv.Itoa(b.MaxTokens))
			changed = true
		}
	}
	if !changed {
		return body
	}
	if out, err := json.Marshal(m); err == nil {
		return out
	}
	return body
}

// nextRR returns the round-robin rotation counter for a served model, advancing
// it once per request so same-type backends share load.
func (p *Proxy) nextRR(served string) uint64 {
	p.rrMu.Lock()
	defer p.rrMu.Unlock()
	v := p.rr[served]
	p.rr[served] = v + 1
	return v
}

// noSuchModel is what to tell a caller whose served name will not be served.
//
// 404 for both, because neither names anything this box will serve — but they
// are different problems and the message has to say which. A disabled model is
// spelled correctly and sitting in the operator's config; reporting it as
// "unknown model" sends them hunting for a typo that is not there, which is the
// two days this whole change exists to stop repeating.
//
// 404 and not 503, deliberately. A 503 says the thing exists and may come back,
// which invites a retry; a disabled model comes back when somebody edits the
// config and not before. That is also what separates it from a pause, which
// answers 429 + Retry-After (writePaused) because a pause is a temporary state
// with an end.
func (p *Proxy) noSuchModel(served string) string {
	if p.config().DisabledServed(served) {
		return "model \"" + served + "\" is disabled in this configuration"
	}
	return "unknown model \"" + served + "\""
}

// handleUpstream proxies /upstream/<model>/<rest> to a LOCAL backend, stripping
// the prefix. Untracked: no model resolution from body, no activity log.
func (p *Proxy) handleUpstream(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/upstream/")
	served, tail, _ := strings.Cut(rest, "/")
	model, ok := p.config().Models[served]
	// Disabled checked here and not left to EnsureReady: this door bypasses
	// resolution entirely, and EnsureReady's refusal would surface as "backend
	// unavailable", a 503 about capacity for something that is a config
	// decision.
	if !ok || model.Disabled {
		writeJSONError(w, http.StatusNotFound, "invalid_request_error", p.noSuchModel(served))
		return
	}
	// Not for a remote model. This door skips the credential allowlist, the
	// spend limits and the activity log, so through it any caller could spend
	// a paid provider key with nothing recorded. It exists for a local
	// backend's own endpoints (llama.cpp /tokenize, /props).
	if isRemote(model) {
		writeJSONError(w, http.StatusForbidden, "invalid_request_error",
			"model \""+served+"\" is a remote provider; /upstream/ is only for local backends")
		return
	}
	pr, done, _, err := p.mgr.EnsureReady(r.Context(), served, model, nil, nil)
	if err != nil {
		http.Error(w, "backend unavailable", http.StatusServiceUnavailable)
		return
	}
	defer done()
	r.URL.Path = "/" + tail
	newReverseProxy(pr.Target).ServeHTTP(w, r)
}

// withSampling applies a model's sampling profile and reasoning budget to a
// chat body bound for it. Per candidate, not per requested name: a profile
// belongs to the MODEL. Keyed on the requested name, it was skipped for every
// alias and lane — 98% of the Swift model's traffic in the week to 10-27.
func (p *Proxy) withSampling(body []byte, backend config.Model, name string, caller config.Caller) ([]byte, []string) {
	if backend.Sampling == nil {
		return body, nil
	}
	var notes []string
	// The caller's own budget, before corrallm adds one: an explicit choice
	// is never changed, only reported.
	if left, short := callerAnswerRoom(body, backend.Sampling); short {
		notes = append(notes, fmt.Sprintf("reasoning-budget-short answer_room=%d", left))
		if p.budgetLogDue("short", caller.Key, name) {
			slog.Warn(fmt.Sprintf("reasoning budget leaves %d tokens for the answer", left),
				"key", caller.Key, "model", name, "answerReserve", backend.Sampling.ReasoningBudget.Reserve())
		}
	}
	if nb, did := applySamplingProfile(body, backend.Sampling); did {
		body = nb
		slog.Debug("sampling profile applied", "model", name)
	}
	// AFTER the profile, because it only applies to a request that is going
	// to think, and the profile is what settles that. Sized from the context
	// the prompt has not used — the proxy is the only party holding both
	// numbers: the caller does not know the model's window, and the launch
	// flag cannot see the request.
	if nb, did, clamp := applyReasoningBudget(body, backend.Sampling, backend.ContextPerRequest); did {
		body = nb
		slog.Debug("reasoning budget set", "model", name, "bodyBytes", len(body))
		if clamp != nil {
			notes = append(notes, fmt.Sprintf("reasoning-budget-clamped from=%d to=%d", clamp.From, clamp.To))
			if p.budgetLogDue("clamp", caller.Key, name) {
				slog.Info("reasoning budget clamped to keep answer reserve", "key", caller.Key, "model", name,
					"from", clamp.From, "to", clamp.To, "maxTokens", clamp.MaxTokens)
			}
		}
	}
	return body, notes
}

// budgetLogEvery is how often one kind of reasoning-budget line is logged per
// key and model. Every request still gets its activity note.
const budgetLogEvery = 10 * time.Minute

func (p *Proxy) budgetLogDue(kind, key, model string) bool {
	k := kind + "\x00" + key + "\x00" + model
	now := time.Now()
	if v, ok := p.budgetLog.Load(k); ok && now.Sub(v.(time.Time)) < budgetLogEvery {
		return false
	}
	p.budgetLog.Store(k, now)
	return true
}

// handleCountTokens answers POST /v1/messages/count_tokens (Anthropic's shape;
// Claude Code calls it).
//
// UNTRACKED, and that is the design. Counting tokens runs no inference, holds no
// GPU, and costs nothing; putting it through handleInference would make it take
// an admission slot and queue behind saturated work. A caller that sizes a
// prompt BEFORE deciding whether to send it would then be blocked by exactly the
// backlog it was trying to measure against. Same reasoning that makes
// handleUpstream untracked.
//
// A model Anthropic serves (`api: anthropic`) gets the request forwarded, with
// the caller's own credential under callerAuth. Any other model, and a lane,
// gets an estimate (messages.go): a lane's members have different
// tokenizers, and Claude Code only needs the size roughly.
//
// The model is resolved through ResolveServed, so a glob template
// (`claude-haiku-*`) matches the concrete dated id a caller asks for. The body
// is forwarded UNCHANGED unless the target names an explicit upstream id — for
// the Anthropic passthrough `upstream` is deliberately unset so the provider's
// own model matrix validates the id, and rewriting it here would break every
// dated variant.
func (p *Proxy) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "unreadable body")
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Model) == "" {
		writeAnthropicError(w, http.StatusBadRequest, `body must be JSON with a "model" field`)
		return
	}
	cands, ok := p.config().ResolveServed(req.Model)
	if !ok || len(cands) == 0 {
		writeAnthropicError(w, http.StatusNotFound, p.noSuchModel(req.Model))
		return
	}
	var target *config.ProxyTarget
	if len(cands) == 1 && isRemote(cands[0].Model) {
		if t, err := cands[0].Model.ProxyTarget(); err == nil && t != nil && t.URL != nil {
			target = t
		}
	}
	if target == nil {
		// "estimated" marks it: a count from no tokenizer must not pass for one.
		jsonResp(w, http.StatusOK, map[string]any{"input_tokens": shim.EstimateTokens(body), "estimated": true})
		return
	}
	if target.Model != "" {
		body = rewriteModelField(body, target.Model)
	}
	if k := r.Header.Get("X-Api-Key"); k != "" && r.Header.Get("X-Corrallm-Key") == "" && r.Header.Get("Authorization") == "" {
		r.Header.Del("X-Api-Key") // corrallm's key, not Anthropic's
	}
	r = r.WithContext(context.WithValue(r.Context(), nativeMessagesKey{}, true))
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	newReverseProxy(target).ServeHTTP(w, r)
}

// handleModels returns an OpenAI-style catalog of served models, enriched with
// corrallm metadata (extra fields — OpenAI clients ignore unknown keys): the
// quality/type/backend shape from config plus live state + context length from
// the residency snapshot. Standard fields (id/object/created/owned_by) keep it
// drop-in compatible.
func (p *Proxy) handleModels(w http.ResponseWriter, req *http.Request) {
	p.serveModels(w, req, "")
}

// handleModel serves GET /v1/models/{id}: one entry of the list. {id} may be a
// model, a lane, or an alias; an alias answers with its target's entry under the
// target's real id. 404 for an unknown or unreachable id.
func (p *Proxy) handleModel(w http.ResponseWriter, req *http.Request) {
	id, err := url.PathUnescape(strings.TrimPrefix(req.URL.Path, "/v1/models/"))
	if err != nil || id == "" {
		jsonErr(w, http.StatusNotFound, "model not found")
		return
	}
	cfg := p.config()
	only := id
	_, isModel := cfg.AllModels()[id]
	_, isLane := cfg.Lanes[id]
	if !isModel && !isLane {
		cands, ok := cfg.ResolveServed(id)
		if !ok || len(cands) == 0 {
			jsonErr(w, http.StatusNotFound, "model not found: "+id)
			return
		}
		only = cands[0].Name
	}
	p.serveModels(w, req, only)
}

// serveModels writes the catalog. With only set it writes that one entry as a
// bare object (404 when absent or not usable by the caller).
func (p *Proxy) serveModels(w http.ResponseWriter, req *http.Request, only string) {
	// A key lists only what its `models` let it use (P65), as the request
	// path would admit it: a model the key cannot reach is not offered.
	caller := p.resolveCaller(callerKey(req))
	usable := func(cands []config.Candidate) []config.Candidate {
		kept, _ := p.filterByAccess(req, cands, caller)
		return kept
	}
	// First resident backend per BACKING PROCESS → live state + parsed context
	// length. Keyed by ProcKey, not ModelName: oidio's four models are one
	// process, and keying by name reported whichever one spawned it as ready
	// while its siblings read "absent" off the same live process.
	resident := map[string]proc.ResidentModel{}
	for _, m := range p.mgr.Snapshot().Models {
		if _, ok := resident[m.ProcKey]; !ok {
			resident[m.ProcKey] = m
		}
	}

	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
		// corrallm metadata
		State   string  `json:"state"`             // absent|loading|ready|idle|evicting|proxy|paused
		Quality float64 `json:"quality,omitempty"` // quality tier (lane: top tier); fractional tiers are legal
		Type    string  `json:"type,omitempty"`    // cost class
		Kind    string  `json:"kind"`              // model|lane
		// Remote: served by a host we do not run (no local process, non-loopback
		// target). Kind stays "model" — it IS a model, and clients filter on
		// kind to separate models from lanes — so the distinction rides here.
		Remote  bool     `json:"remote,omitempty"`
		Members []string `json:"members,omitempty"` // lane member model names, in fallback order
		// ZDR: a zero-data-retention request (zdr.go) may be served here. A
		// model: zdrEligible (local and not logging prompts, or a remote that
		// declares ZDR). A lane: some member is; ZDRMembers names them, in
		// fallback order, since a ZDR request routes only to those.
		ZDR           bool     `json:"zdr"`
		ZDRMembers    []string `json:"zdr_members,omitempty"`
		Persistent    bool     `json:"persistent,omitempty"`     // pinned + preloaded
		ContextLength int      `json:"context_length,omitempty"` // one request's window: n_ctx (if resident), capped by contextPerRequest
		Slots         int      `json:"slots,omitempty"`          // admission concurrency the scheduler grants (AdmitSlots): config maxConcurrent, else the backend's total_slots
		// CacheSlots: conversations guaranteed to stay warm (slots + host
		// prompt-cache entries that fit even at the per-slot context cap).
		// CacheSlotsTypical: the same at the hour's mean entry size. Both
		// detected from the running llama-server; absent when unknown.
		CacheSlots        int `json:"cache_slots,omitempty"`
		CacheSlotsTypical int `json:"cache_slots_typical,omitempty"`
		// Aliases: other names that resolve to this model (config `aliases`).
		// A request naming one is served by this entry; the entry's id stays
		// canonical. Absent when there are none. Lanes carry none.
		Aliases []string `json:"aliases,omitempty"`
		// Modalities: accepted input modalities keyed by name (text|image|audio),
		// each with optional metadata (image maxResolution/formats, text maxTokens).
		Modalities map[string]config.ModalitySpec `json:"modalities"`
		// Outputs: what the model RETURNS (text|image|audio|vector|ranking).
		// Beside `modalities` and not folded into it, because the field above
		// answers only "what does it accept" and reading it as the whole story
		// is what makes a vision model look like an image generator. `outputs`
		// is inferred from the cost type — see config.TypeIO.
		Outputs []string `json:"outputs"`
		// OutputFormats: the encodings of an output modality where corrallm
		// defines them, e.g. {"mask":["rle","png"]}. Beside `outputs` the way
		// `formats` sits inside an input modality. Absent when none is defined.
		OutputFormats map[string][]string `json:"output_formats,omitempty"`
		Capability    string              `json:"capability"` // chat|embeddings|audio.stt|audio.tts|image.generate|rerank
		// Embedded so its thinking_* fields sit beside context_length. Absent
		// when the config does not say.
		*modelReasoning
		// Capabilities: the capability record of a remote model (P73), keyed
		// by agentkit's Cap* keys. Absent when there is none.
		Capabilities map[string]CapView `json:"capabilities,omitempty"`
	}
	// Data starts non-nil so an empty config serialises as [] rather than null.
	// OpenAI clients iterate the list without a nil check, and a fresh install
	// — the one case where the list IS empty — is exactly when someone is
	// pointing a client at it for the first time.
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list", Data: []model{}}

	// AllModels, not cfg.Models: a discovered model is served, so it must be
	// listed. Omitting it would leave callers unable to find models the gateway
	// will happily route to.
	all := p.config().AllModels()
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		mc := all[name]
		if cands, ok := p.config().ResolveServed(name); ok && len(usable(cands)) == 0 {
			continue
		}
		e := model{
			ID: name, Object: "model", Created: p.started, OwnedBy: "corrallm",
			State: "absent", Quality: mc.Quality, Type: mc.Type, Kind: "model",
			Persistent:     mc.Persistent,
			ZDR:            zdrEligible(mc),
			Slots:          p.AdmitSlots(name, mc), // what sched.Admit grants (see admit)
			Aliases:        mc.Aliases,
			Modalities:     mc.EffectiveModalities(name, p.cost.IsAudioType(mc.Type)),
			Outputs:        config.ModelIO(name, mc, p.cost.IsAudioType(mc.Type)).Out,
			OutputFormats:  config.TypeOutputFormats(mc.Type),
			Capability:     config.ModelCapability(mc),
			modelReasoning: reasoningOf(mc),
			Capabilities:   p.capabilitiesOf(name, mc),
		}
		// A remote model has no residency to report. It used to inherit the
		// process state, which latched to "ready" on the first request and never
		// left — describing an unreachable upstream as loaded. "proxy" is the
		// honest answer: reachability is per-request, not a residency fact.
		if mc.Remote() {
			e.Remote, e.State = true, "proxy"
		} else if r, ok := resident[mc.ProcKey(name)]; ok {
			e.State = r.State
		}
		e.ContextLength = requestWindow(mc, name, resident)
		if c, ok := p.DetectedCapacity(name, mc); ok {
			e.CacheSlots, e.CacheSlotsTypical = c.CacheSlots, c.CacheSlotsTypical
		}
		// Paused outranks everything above: "absent" would say a request could
		// load it, and an extension's paused model would otherwise inherit its
		// still-running sibling's "ready". The model stays LISTED — it is still
		// a configured model, and hiding it would make a paused model look
		// deleted — but its state says why it will not serve.
		if p.mgr.IsPaused(name) {
			e.State = "paused"
		}
		out.Data = append(out.Data, e)
	}

	// Lanes list alongside models: requesting a lane name allows fallback across
	// its members, so clients can target policy ("chat") instead of a model.
	laneNames := make([]string, 0, len(p.config().Lanes))
	for name := range p.config().Lanes {
		laneNames = append(laneNames, name)
	}
	sort.Strings(laneNames)
	for _, name := range laneNames {
		cands, _ := p.config().ResolveServed(name)
		if cands = usable(cands); len(cands) == 0 {
			continue
		}
		members := make([]string, 0, len(cands))
		// Lane modalities/capability follow the PRIMARY member: a lane advertises
		// what its first-choice model accepts (a fallback may support less).
		var modalities map[string]config.ModalitySpec
		var outputs []string
		var outputFormats map[string][]string
		var reasoning *modelReasoning
		laneCtx := 0
		capability, state := "chat", "absent"
		var zdrMembers []string
		for i, c := range cands {
			members = append(members, c.Name)
			if zdrEligible(c.Model) {
				zdrMembers = append(zdrMembers, c.Name)
			}
			if i == 0 {
				capability = config.ModelCapability(c.Model)
				reasoning = reasoningOf(c.Model)
				modalities = c.Model.EffectiveModalities(c.Name, p.cost.IsAudioType(c.Model.Type))
				outputs = p.modelIO(c).Out
				outputFormats = config.TypeOutputFormats(c.Model.Type)
			}
			// A remote member contributes "proxy", not residency; a real resident
			// member's state outranks it, since that one is measurably up.
			if c.Model.Remote() {
				if state == "absent" {
					state = "proxy"
				}
				continue
			}
			// A lane request may land on any member, so the lane's window is
			// the smallest one a member states.
			if n := requestWindow(c.Model, c.Name, resident); n > 0 && (laneCtx == 0 || n < laneCtx) {
				laneCtx = n
			}
			if r, ok := resident[c.Model.ProcKey(c.Name)]; ok && (state == "absent" || state == "proxy") {
				state = r.State
			}
		}
		laneSlots, laneCache, laneTypical := 0, 0, 0
		if len(cands) > 0 {
			laneSlots = p.AdmitSlots(cands[0].Name, cands[0].Model) // primary member's admitted capacity
			if c, ok := p.DetectedCapacity(cands[0].Name, cands[0].Model); ok {
				laneCache, laneTypical = c.CacheSlots, c.CacheSlotsTypical
			}
		}
		out.Data = append(out.Data, model{
			ID: name, Object: "model", Created: p.started, OwnedBy: "corrallm",
			State: state, Quality: config.MaxQuality(cands), Kind: "lane",
			Members: members, Slots: laneSlots, CacheSlots: laneCache, CacheSlotsTypical: laneTypical, Modalities: modalities, Outputs: outputs, OutputFormats: outputFormats, Capability: capability,
			modelReasoning: reasoning, ContextLength: laneCtx,
			ZDR: len(zdrMembers) > 0, ZDRMembers: zdrMembers,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	if only != "" {
		for _, e := range out.Data {
			if e.ID == only {
				_ = json.NewEncoder(w).Encode(e)
				return
			}
		}
		jsonErr(w, http.StatusNotFound, "model not found: "+only)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

// requestWindow is the context one request may use: n_ctx if resident, capped
// by contextPerRequest. With a shared KV pool n_ctx is the POOL, not what one
// request may use, and a remote model has no n_ctx, so contextPerRequest is
// its only source. A caller sizes its compaction from this number. 0 = unknown.
func requestWindow(mc config.Model, name string, resident map[string]proc.ResidentModel) int {
	n := 0
	if r, ok := resident[mc.ProcKey(name)]; ok && !mc.Remote() {
		n = r.NCtx
	}
	if mc.ContextPerRequest > 0 && (n == 0 || mc.ContextPerRequest < n) {
		n = mc.ContextPerRequest
	}
	return n
}

// modelReasoning is a model's thinking in /v1/models, so a caller can show
// what "send nothing" gets and which modes it may ask for. A request still
// decides for itself with chat_template_kwargs.enable_thinking and
// reasoning_budget_tokens.
type modelReasoning struct {
	ThinkingDefault string   `json:"thinking_default"`          // on|off: what a request that says nothing gets
	ThinkingModes   []string `json:"thinking_modes"`            // on|off: what a request may ask for
	ThinkingEffort  string   `json:"thinking_effort,omitempty"` // --reasoning-effort, if launched with one
	// ThinkingBudget is the cap corrallm adds to a thinking request that
	// sends no reasoning_budget_tokens: fraction of the context the prompt
	// leaves, at least min (else no cap), at most max (0 = none), and at
	// most max_tokens − answer_reserve.
	ThinkingBudget *modelReasoningBudget `json:"thinking_budget,omitempty"`
}

type modelReasoningBudget struct {
	FractionOfRemaining float64 `json:"fraction_of_remaining"`
	Min                 int     `json:"min,omitempty"`
	Max                 int     `json:"max,omitempty"`
	// AnswerReserve is the tokens the injected budget leaves under max_tokens
	// for the answer (effective value; 0 = none).
	AnswerReserve int `json:"answer_reserve"`
}

var (
	reReasoningFlag   = regexp.MustCompile(`(?:^|\s)--reasoning\s+(on|off)(?:\s|$)`)
	reReasoningEffort = regexp.MustCompile(`(?:^|\s)--reasoning-effort\s+(\S+)`)
)

// reasoningOf reads the sampling config first: it is the default the proxy
// samples by (an unset default there is off). A model without one falls back
// to its --reasoning flag. A mode is offered when the sampling config has a
// profile for it, because that is what the proxy can switch to per request;
// the default is always offered.
func reasoningOf(mc config.Model) *modelReasoning {
	r := &modelReasoning{}
	if mc.Sampling != nil {
		r.ThinkingDefault = "off"
		if mc.Sampling.DefaultThinking() {
			r.ThinkingDefault = "on"
		}
	} else if m := reReasoningFlag.FindStringSubmatch(mc.Cmd); m != nil {
		r.ThinkingDefault = m[1]
	} else {
		return nil
	}
	for _, mode := range []string{"off", "on"} {
		offered := mode == r.ThinkingDefault
		if mc.Sampling != nil && !mc.Sampling.ProfileFor(mode == "on").Empty() {
			offered = true
		}
		if offered {
			r.ThinkingModes = append(r.ThinkingModes, mode)
		}
	}
	if m := reReasoningEffort.FindStringSubmatch(mc.Cmd); m != nil {
		r.ThinkingEffort = m[1]
	}
	if mc.Sampling != nil && mc.Sampling.ReasoningBudget != nil && mc.Sampling.ReasoningBudget.FractionOfRemaining > 0 {
		b := mc.Sampling.ReasoningBudget
		r.ThinkingBudget = &modelReasoningBudget{FractionOfRemaining: b.FractionOfRemaining, Min: b.Min, Max: b.Max,
			AnswerReserve: b.Reserve()}
	}
	return r
}

// handleCapabilities returns the public self-describing manifest: the OpenAI
// surface corrallm fronts, the served models grouped by capability, the fairshare
// lanes (policy only — never the keys), and a runnable example per endpoint with
// real model names substituted. Synthesized from config; safe to expose.
func (p *Proxy) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	scheme, ws := "http", "ws"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme, ws = "https", "wss"
	}
	base := scheme + "://" + r.Host
	wsBase := ws + "://" + r.Host

	// Group served names by capability — lanes first (clients should prefer the
	// policy name; fallback is the point), then pinned models.
	byCap := map[string][]string{}
	cfgLanes := make([]string, 0, len(p.config().Lanes))
	for name := range p.config().Lanes {
		cfgLanes = append(cfgLanes, name)
	}
	sort.Strings(cfgLanes)
	for _, name := range cfgLanes {
		if cands, ok := p.config().ResolveServed(name); ok {
			c := config.ModelCapability(cands[0].Model)
			byCap[c] = append(byCap[c], name)
		}
	}
	names := make([]string, 0, len(p.config().Models))
	for name := range p.config().Models {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		c := config.ModelCapability(p.config().Models[name])
		byCap[c] = append(byCap[c], name)
	}
	pick := func(caps ...string) string {
		for _, c := range caps {
			if len(byCap[c]) > 0 {
				return byCap[c][0]
			}
		}
		return "<your-model>"
	}
	// Batch STT (/v1/audio/transcriptions) and realtime STT (/v1/realtime ws) are
	// distinct capabilities — audio.stt vs audio.realtime — so each endpoint lists
	// only the models that serve it. No "modes" field; the cost type decides.
	sttBatch := byCap["audio.stt"]
	sttRealtime := byCap["audio.realtime"]
	first := func(xs []string, fallback string) string {
		if len(xs) > 0 {
			return xs[0]
		}
		return fallback
	}

	jsonExample := func(path string, body map[string]any) map[string]any {
		b, _ := json.Marshal(body)
		return map[string]any{
			"curl": fmt.Sprintf("curl -sS %s%s -H 'Authorization: Bearer <key>' -H 'Content-Type: application/json' -d '%s'", base, path, b),
			"body": body,
		}
	}

	chatM, embM, ttsM := pick("chat"), pick("embeddings"), pick("audio.tts")
	imgM := pick("image.generate")
	segM := pick("image.segment")
	sttM := first(sttBatch, pick("audio.stt"))        // batch example (transcriptions)
	rtM := first(sttRealtime, pick("audio.realtime")) // realtime example (ws)
	type endpoint struct {
		Path       string `json:"path"`
		Method     string `json:"method"`
		Capability string `json:"capability"`
		// Accepts/Emits are what this ROUTE takes and returns, in corrallm's
		// modality vocabulary. The route stating its own IO is what lets a
		// client match models to it without decoding a capability string:
		// /v1/images/generations emits image, and a model whose `outputs` on
		// /v1/models contains image serves it. A vision chat model ACCEPTS
		// image and emits text, so it matches the chat routes and not this one
		// — the distinction a single capability name cannot make.
		Accepts     []string       `json:"accepts,omitempty"`
		Emits       []string       `json:"emits,omitempty"`
		Description string         `json:"description"`
		Models      []string       `json:"models,omitempty"`
		Streaming   bool           `json:"streaming,omitempty"`
		Example     map[string]any `json:"example,omitempty"`
	}
	// endpointRow is endpoint plus the wire formats, as media types: what the
	// body may be sent as and what comes back. `accepts`/`emits` are modality
	// words and cannot say multipart vs JSON in, or JSON vs audio vs SSE out.
	// An empty request list means the route reads no body. Filled for every row
	// from routeContentTypes.
	type endpointRow struct {
		endpoint
		RequestContentTypes  []string `json:"request_content_types"`
		ResponseContentTypes []string `json:"response_content_types"`
	}
	txt := []string{config.ModalityText}
	img := []string{config.ModalityImage}
	aud := []string{config.ModalityAudio}
	vec := []string{config.ModalityVector}
	rank := []string{config.ModalityRanking}
	// Chat takes images too — on a vision model. The route accepting a modality
	// and a given model accepting it are different claims, which is why
	// /v1/models carries the per-model answer.
	txtImg := []string{config.ModalityImage, config.ModalityText}
	endpoints := []endpoint{
		{"/v1/chat/completions", "POST", "chat", txtImg, txt, "OpenAI chat completions; set \"stream\":true for SSE token streaming.", byCap["chat"], true,
			jsonExample("/v1/chat/completions", map[string]any{"model": chatM, "messages": []map[string]string{{"role": "user", "content": "Hello"}}})},
		{"/v1/completions", "POST", "chat", txt, txt, "Legacy text completions.", byCap["chat"], true,
			jsonExample("/v1/completions", map[string]any{"model": chatM, "prompt": "Hello"})},
		{"/v1/embeddings", "POST", "embeddings", txt, vec, "Text embeddings.", byCap["embeddings"], false,
			jsonExample("/v1/embeddings", map[string]any{"model": embM, "input": "Hello world"})},
		{"/v1/rerank", "POST", "rerank", txt, rank, "Rerank documents against a query.", byCap["rerank"], false,
			jsonExample("/v1/rerank", map[string]any{"model": pick("rerank", "chat"), "query": "what is corrallm", "documents": []string{"a proxy", "a database"}})},
		{"/v1/audio/transcriptions", "POST", "audio.stt", aud, txt, "Speech-to-text (OpenAI-compatible). multipart/form-data upload. corrallm publishes ONE transcription shape and maps every backend onto it (P35 §12), so the body you get is corrallm's and not the backend's: read the response_format note before the diarization one. response_format json | verbose_json | diarized_json | text | srt | vtt, plus stream.", sttBatch, true,
			map[string]any{
				"curl": fmt.Sprintf("curl -sS %s/v1/audio/transcriptions -H 'Authorization: Bearer <key>' -F model=%s -F file=@examples/audio/speech.wav", base, sttM),
				// A real, shipped sample: the manifest previously pointed at a
				// `speech.wav` that existed nowhere, so the example documenting
				// OpenAI compatibility could not actually be run.
				"sample": "examples/audio/speech.wav (16-bit PCM WAV, mono 24kHz) — generated by this stack's own TTS and transcribes back to its source sentence",
				"note":   "multipart/form-data: model + file fields",
				// NORMATIVE, not descriptive (P35 §9.0b): this sentence is the
				// route's output contract, and a client is entitled to hold
				// corrallm to it. It has to be exact for two reasons. A caller
				// cannot tell from the wire that the stream it is reading was
				// assembled after the fact and would otherwise conclude
				// corrallm's STT is incremental; and the route has TWO
				// producers behind it, which until §12.10.2 terminated
				// differently.
				"streaming": "stream=true returns text/event-stream, and ONE event contract whichever model answers: zero or more `transcript.text.delta` (each a `delta` string, plus `segment_id` when the response is speaker-labelled), a `transcript.text.segment` per diarized segment (id/start/end/text/speaker, the speaker being the same ordinal label the non-streaming body carries — see the diarization note), then exactly one `transcript.text.done` carrying the whole transcript, terminated by `data: [DONE]`. `[DONE]` IS ALWAYS THE LAST FRAME — use it as your end-of-stream test. The `{type:duration,seconds}` usage block on `transcript.text.done` is OPTIONAL: present only when the backend measured the audio duration, absent otherwise, and never computed by corrallm. No `logprobs` and no `languages`: no backend here reports them, and an absent field must not be read as a value. TWO PRODUCERS SIT BEHIND THIS ONE CONTRACT, and which one served you is visible only in timing. A backend that really streams (oidio-stt, the non-diarize path) has its events forwarded byte for byte and unbuffered; corrallm only ADDS the `transcript.text.done` and `[DONE]` it left out, never a second one it already sent. A backend that ignores the flag and answers with a finished body (oidio-stt-diarize) has the events SYNTHESISED from it — and for that half THE LATENCY BENEFIT IS A FICTION: the whole transcript exists before the first event is sent, there is no progressive delivery, and time-to-first-event equals time-to-whole-answer. What stream=true buys is one client code path, not speed. It is also LOSSY against the same request without the flag: the event schema has no carrier for `language`, `task`, `words[]` or oidio's `speakers[]` voiceprints, so those are dropped. Set stream=false to keep them. Not applicable to /v1/audio/speech, which returns binary audio rather than events.",
				// THE PREMISE OF THE OLD NOTE EXPIRED, and the note went with
				// it. It said the shape was the BACKEND's and that corrallm
				// forwarded the STT body verbatim, which was true when it was
				// written and stopped being true the moment the remap shipped.
				// It also carried the second of this manifest's three false
				// claims — a `num_speakers` nothing returns — which is why the
				// retraction is still spelled out below rather than deleted.
				//
				// NORMATIVE (P35 §9.0b, §9.0c). The body on this route is
				// corrallm's published shape, not a forwarded backend body,
				// and every sentence below was checked against the wire on
				// 2026-09-23 through a second daemon in front of the live
				// oidio. The claim it REPLACES was false in the way this
				// manifest has been false three times before: it described
				// oidio's raw body as what a caller receives, which stopped
				// being true the moment the remap shipped.
				"response_format": "ONE SHAPE, WHICHEVER MODEL ANSWERS. `json` (the default) returns `{\"text\":\"…\"}` and NOTHING ELSE — no speaker, no segments, no sidecar, on any model, including a diarizing one. `verbose_json` returns `{task, language?, duration, text, segments[], words[]?, usage?}`. `diarized_json` (OpenAI's `gpt-4o-transcribe-diarize` format) returns the same with `speaker` REQUIRED on every segment. `text`, `srt` and `vtt` are plain text forms and are forwarded from the backend UNCHANGED — corrallm does not normalise what a backend writes inside a subtitle cue (oidio prefixes \"Speaker 1:\", which is its spelling and not corrallm's). FIELD RULES, and they are rules rather than observations: `segments[].id` is a STRING everywhere, streaming and not. `words[].end` is OMITTED when the backend does not report when a word ended — never computed from the next word's start, never null. `usage` is `{type:\"duration\",seconds}` and is present only when the backend MEASURED the audio; absent otherwise. `language` is OPTIONAL for the same reason: present only when the backend IDENTIFIED a language or the caller named one in the `language` form field, absent otherwise, and never guessed by corrallm. oidio reports one on every transcription; a NeMo-Speech.cpp model echoes only what the caller sent, so it answers with no `language` key at all unless you sent one — do not read the absent field as a value. A field a model cannot answer is ABSENT, never null and never a placeholder: `segments[]` from a non-diarizing model carries no `speaker` key at all. There is no `num_speakers` and there will not be: count the distinct `segments[].speaker`. REFUSALS, all 400 with an OpenAI-shaped error naming the parameter: `diarized_json` to a model that returns no speaker labels (the caller asked for speakers; a 200 without them is a lie, so use verbose_json instead); `include[]` with any value but `backend`; a non-empty `known_speaker_names[]` — the name is reserved under OpenAI's spelling and the mechanism is NOT implemented, because no backend corrallm fronts maps a name onto a voice. WHAT CORRALLM ASKS THE BACKEND FOR: `verbose_json`, on every one of the three canonical formats, and then projects down. A backend that only speaks its own default for an unknown format therefore never sees one.",
				"diarization":     "WHO SPOKE, in corrallm's vocabulary. `segments[].speaker` and `words[].speaker` are ORDINAL LABELS — \"A\", \"B\", \"C\", … by order of first appearance in the transcript — and they are STABLE WITHIN ONE RESPONSE AND EXPLICITLY NOT ACROSS CALLS. \"A\" in two responses is two different assertions; nothing here makes a speaker identity persist, and no field in this body should be used as a database key. Past 26 speakers the labels continue \"AA\", \"AB\", … \"AZ\", \"BA\", … \"ZZ\", \"AAA\" (bijective base-26, spreadsheet columns) — that is a rule in the schema, not a runtime surprise, and it is the only label form this route emits. THE BACKEND'S OWN IDENTIFIERS ARE NOT IN THE DEFAULT BODY: oidio mints a fresh speaker UUID on every request (three calls on one file gave three different ones), and a shape that invites a client to key on a value that changes every call manufactures bugs. Pass `include[]=backend` to get them: the response then carries a `backend` object, namespaced by the model that produced it, holding whatever the canonical has no home for — for oidio that is `speakers:[{uuid, label, embedding:[512 floats], similarity:{uuid:cosine}, clean_seconds, total_seconds, blended?}]`, with `label` as the back-reference from the voiceprint to \"A\". MEASURED on a 2.56 s single-speaker file: 665 bytes without the sidecar, 6,097 with it — roughly 5.4 KB per speaker, scaling with speaker count and not with audio length, which is why it is opt-in and why `json` never carries it. Backend request args oidio accepts and corrallm forwards untouched: speaker_confidence, known_speakers, cluster_threshold, num_clusters, speaker_merge_threshold, speaker_min_duration, speaker_rescue_confidence, unattributed_fragments, timestamp_granularities[]. These are oidio's names, not OpenAI's, and a fleet serving something else will not have them.",
				// NORMATIVE (P35 §9.0b): the manifest is what a client is
				// entitled to rely on, and a caller paying for a second pass
				// over their audio has to be able to find out. Every number
				// here was measured on 2026-09-25 against NeMo-Speech.cpp at
				// 97a15af on an RTX 3080, using 720 s and 1440 s of CC-BY AMI
				// meeting audio (the 60 s excerpt NeMo ships in
				// test_files/diar, looped).
				"speaker_cost": "SOME MODELS COST TWO UPSTREAM CALLS FOR SPEAKER LABELS, and which ones is visible on /v1/models: a model whose modalities.audio carries a `diarizationPath` serves speaker segments from a SEPARATE endpoint, and corrallm calls it and does the word→segment join itself rather than trusting what the backend fused onto its own words. It does that because on at least one backend the fused answer is WRONG ON LONG AUDIO in a way nothing downstream can see: measured 2026-09-25 on 1440 s of CC-BY AMI meeting audio, NeMo-Speech.cpp's transcription+diarization put the first 597.6 s — 1,372 words — on a single speaker, while its own diarization endpoint returned 491 segments spread evenly across the whole recording. The two agree on 97.1% of words at 720 s and on 62.1% at 1440 s. WHAT IT COSTS YOU: +13% wall clock, not +100% — 36.4 s becomes 41.7 s on 1440 s of audio end to end — because the transcription call no longer runs the backend's diarizer at all. The two calls are strictly SEQUENTIAL, never concurrent, so the backend is never asked to hold two compute buffers at once. YOU PAY IT ONLY WHEN YOU ASK FOR SPEAKERS: response_format=diarized_json, or a backend's own diarization flag on verbose_json. Plain `json` and plain `verbose_json` make one call, as they always did. IF THE SECOND CALL FAILS the request is refused 502 naming the endpoint — corrallm does not quietly fall back to the fused labels it went to this trouble to avoid. A model with no `diarizationPath` (oidio's, and every model that has not opted in) is untouched by all of this: one call, the backend's own fused answer, exactly as before.",
			}},
		// Streaming is true for the same reason as transcriptions and under the
		// same contract: the two routes were answered together (§9.1) and
		// normalised together (§12.10.2).
		{"/v1/audio/translations", "POST", "audio.stt", aud, txt, "Speech-to-English translation; same shape as transcriptions.", sttBatch, true,
			map[string]any{
				"curl":            fmt.Sprintf("curl -sS %s/v1/audio/translations -H 'Authorization: Bearer <key>' -F model=%s -F file=@examples/audio/speech.wav", base, sttM),
				"streaming":       "The same single SSE contract as /v1/audio/transcriptions, terminator included: read that note. Where the backend does not stream, the same fiction applies — the body is complete before the first event is sent.",
				"response_format": "The same canonical body as /v1/audio/transcriptions, field for field, including the ordinal speaker labels and the include[]=backend sidecar: read that note.",
			}},
		{"/v1/audio/speech", "POST", "audio.tts", txt, aud, "Text-to-speech; returns binary audio (audio/mpeg by default).", byCap["audio.tts"], true,
			map[string]any{"curl": fmt.Sprintf("curl -sS %s/v1/audio/speech -H 'Authorization: Bearer <key>' -H 'Content-Type: application/json' -d '{\"model\":\"%s\",\"input\":\"Hello from corrallm\",\"voice\":\"af_heart\"}' --output speech.mp3", base, ttsM),
				"body": map[string]any{"model": ttsM, "input": "Hello from corrallm", "voice": "af_heart", "response_format": "mp3"}}},
		{"/v1/images/generations", "POST", "image.generate", txt, img, "Text-to-image. Returns OpenAI's {\"data\":[{\"b64_json\":\"…\"}]}; forwarded verbatim from the backend (stable-diffusion.cpp's sd-server already speaks this shape). Not streaming — one generation holds its fairshare slot for the whole run, which is tens of seconds of GPU. Only models that EMIT image are accepted; anything else is refused 400 at the door rather than cold-loaded first.", byCap["image.generate"], false,
			map[string]any{
				"curl":     fmt.Sprintf("curl -sS %s/v1/images/generations -H 'Authorization: Bearer <key>' -H 'Content-Type: application/json' -d '{\"model\":\"%s\",\"prompt\":\"a red fox in snow, studio lighting\",\"n\":1,\"size\":\"1024x1024\"}'", base, imgM),
				"body":     map[string]any{"model": imgM, "prompt": "a red fox in snow, studio lighting", "n": 1, "size": "1024x1024"},
				"decode":   fmt.Sprintf("curl -sS %s/v1/images/generations -H 'Authorization: Bearer <key>' -H 'Content-Type: application/json' -d '{\"model\":\"%s\",\"prompt\":\"a red fox in snow\"}' | jq -r '.data[0].b64_json' | base64 -d > image.png", base, imgM),
				"metering": "Billed per generated image (the request's `n`, default 1), not per byte — a PNG's size measures the picture, not the diffusion. Successful responses are NOT captured to the activity log: the row records a `<N image(s), M bytes>` summary instead, because 4 KiB of truncated base64 is neither viewable nor valid JSON. A failed response IS captured, whole.",
				"note":     "Matching is on OUTPUT: a model serves this route iff its `outputs` on /v1/models contains \"image\". A vision chat model has \"image\" in its `modalities` (what it ACCEPTS) and \"text\" in its `outputs`, so it is refused here — accepting a picture and producing one are different claims. Outputs are inferred from the model's cost type, which must name a generator (`diffusion`, `txt2img`, `sdxl`).",
			}},
		{"/v1/images/segmentations", "POST", "image.segment", []string{config.ModalityImage, config.ModalityText}, []string{config.ModalityMask}, "Image segmentation (SAM 3.1), in the shape of /v1/images/edits: JSON or multipart/form-data. `image` is one image or `image[]` up to 16 (JSON: data URL, base64 or http(s) URL; multipart: file parts). `prompt` is the concept text (every instance is returned); `boxes` [[x0,y0,x1,y1]] are exemplars of that concept; `points` [{x,y,label}] alone select ONE object. `prompt` is optional if boxes or points are given; points cannot be combined with prompt or boxes. Out: {created, data:[{index, width, height, segments:[{score, box, area, mask}]}], usage:{images, masks}}. Images run one at a time inside one request, which holds its fairshare slot for the whole run. Only models that EMIT mask are accepted; anything else is refused 400 at the door rather than cold-loaded first.", byCap["image.segment"], false,
			map[string]any{
				"curl":           fmt.Sprintf("curl -sS %s/v1/images/segmentations -H 'Authorization: Bearer <key>' -H 'Content-Type: application/json' -d '{\"model\":\"%s\",\"image\":\"data:image/jpeg;base64,<base64>\",\"prompt\":\"wheel\",\"boxes\":[[120,340,260,470]]}'", base, segM),
				"curl_multipart": fmt.Sprintf("curl -sS %s/v1/images/segmentations -H 'Authorization: Bearer <key>' -F model=%s -F 'image[]=@a.jpg' -F 'image[]=@b.jpg' -F prompt=wheel -F 'boxes=[[[120,340,260,470]],[]]' -F response_format=png", base, segM),
				"body": map[string]any{"model": segM, "image": "data:image/jpeg;base64,<base64>", "prompt": "wheel",
					"boxes": [][]float64{{120, 340, 260, 470}}, "n": 100, "threshold": 0.5, "response_format": "rle"},
				"response": map[string]any{"created": 1763140000, "data": []map[string]any{{"index": 0, "width": 1920, "height": 1080,
					"segments": []map[string]any{{"score": 0.93, "box": []float64{118, 339, 263, 471}, "area": 14211,
						"mask": map[string]any{"format": "rle", "size": []int{1080, 1920}, "counts": "Yh`06Sf0..."}}}}},
					"usage": map[string]any{"images": 1, "masks": 1}},
				"coordinates": "ONE PIXEL FRAME PER IMAGE. Coordinates are pixels of the image AFTER EXIF orientation is applied (the upright image a browser shows); each response `data[i].width`/`height` is that image's frame, so check it against yours. Origin is the top-left corner of the top-left pixel; x right, y down; floats allowed; pixel (i, j) covers [i, i+1) x [j, j+1). A point is {x, y, label}: 0 <= x <= width, 0 <= y <= height, label 1 = include and 0 = exclude (integers only). A box is [x0, y0, x1, y1], corners not centre-size, x0 < x1 and y0 < y1, inside [0, width] x [0, height]; edges are exclusive, so a box on whole pixels covers exactly those pixels. Normalized (0..1) coordinates are NOT accepted. An out-of-range value is refused 400 with `param` naming the path (e.g. points[0].x, boxes[1][0][2]); it is never clamped. Outputs use the same frame: `box` is [x0, y0, x1, y1] pixels.",
				"per_image":   "points and boxes apply to EVERY image when given flat ([{x,y,label}] / [[x0,y0,x1,y1]]), each checked against that image's own size. To differ per image give one list per image, exactly as many as images, [] for none: points [[{...}],[]], boxes [[[...]],[[...],[...]]]. Mixing the two forms, or a wrong count, is 400 with param points / boxes. In multipart, points and boxes are form fields holding that JSON; n and threshold are text numbers.",
				"masks":       "`n` = max segments per image (1..1000, default 100, highest scores kept); `threshold` 0..1 (default 0.5). `response_format`: `rle` (default) gives mask {format:\"rle\", size:[height,width], counts} (COCO RLE, column-major, pycocotools-compatible); `png` gives {format:\"png\", b64_json} (8-bit greyscale, 255 inside, image-sized); `polygon` is refused 400 param response_format, code unsupported_value.",
				"limits":      "Request body 32 MiB (413 request_too_large past it, so 16 large images may not fit: send fewer, smaller or by URL). At most 16 images, 64 points and 16 boxes per image, prompt up to 256 chars. Decoded image at most 4096x4096 (400 image_too_large). Image URLs are fetched by the shim, public addresses only, 32 MiB, 20 s (400 image_url_forbidden / image_fetch_failed); JPEG/PNG/WebP only. The shim, not corrallm, validates the fields and returns the 400s as {error:{message,type:invalid_request_error,param,code}}.",
				"metering":    "Billed PER IMAGE (the type's imageWhPerImage x images) on a successful request: the response's `usage.images`, else the count of images in the request. A refused request bills nothing. The activity row stores a `<N image(s) segmented, M bytes>` summary on success and the full body on failure.",
				"note":        "Matching is on OUTPUT: a model serves this route iff its `outputs` on /v1/models contains \"mask\". Outputs are inferred from the model's cost type, which must name a segmenter (`segment`).",
			}},
		{"/v1/realtime", "GET", "audio.stt", aud, txt, "Live transcription over WebSocket (OpenAI Realtime transcription schema). Holds one fairshare slot for the session.", sttRealtime, true,
			map[string]any{
				"ws_url":   fmt.Sprintf("%s/v1/realtime?model=%s&intent=transcription", wsBase, rtM),
				"protocol": "OpenAI Realtime transcription schema. Send PCM16 mono @ 24kHz, base64-encoded inside JSON frames.",
				"flow": []string{
					"connect with header `Authorization: Bearer <key>` → receive {\"type\":\"session.created\"}",
					"send {\"type\":\"session.update\",\"session\":{\"input_audio_transcription\":{\"model\":\"" + rtM + "\"},\"turn_detection\":{\"type\":\"server_vad\"}}}",
					"stream repeatedly: {\"type\":\"input_audio_buffer.append\",\"audio\":\"<base64 pcm16@24k>\"}",
					"receive {\"type\":\"conversation.item.input_audio_transcription.completed\",\"transcript\":\"...\"}",
				},
			}},
		{"/v1/messages", "POST", "chat", txtImg, txt, "Anthropic Messages API (streamed or not) in front of every chat model: point Claude Code at this base URL (ANTHROPIC_BASE_URL) and set ANTHROPIC_MODEL / ANTHROPIC_SMALL_FAST_MODEL to a model or lane here — unknown claude-* names are 404. A model whose proxy is `api: anthropic` gets the request as sent; any other model gets it translated to chat completions and back (tools, tool results, images, thinking). A lane [claude, local] serves Claude until Anthropic refuses (429/503/529), then the same request goes to the next member. Send your key as x-api-key or Authorization: Bearer; with a Claude subscription (proxy callerAuth: true) send the corrallm key in X-Corrallm-Key (ANTHROPIC_CUSTOM_HEADERS) so the sign-in token goes to Anthropic. POST /v1/messages/count_tokens: forwarded for an Anthropic model, else an estimate marked \"estimated\": true.", byCap["chat"], true,
			jsonExample("/v1/messages", map[string]any{"model": chatM, "max_tokens": 256, "messages": []map[string]string{{"role": "user", "content": "Hello"}}})},
		{"/v1/tokenize", "POST", "meta", txt, nil, "Count and list the tokens of a prompt. vLLM shape {model, prompt | messages} → {count, max_model_len, tokens}; messages are rendered through the model's chat template first. llama.cpp shape {model, content} → llama.cpp's reply. A local model answers from its own tokenizer and is loaded if needed; a remote model gets an estimate (characters/4) marked \"estimated\": true, with no token ids. POST /v1/detokenize {model, tokens} → {prompt, content} (local models only). A lane is refused: name one model.", nil, false,
			jsonExample("/v1/tokenize", map[string]any{"model": chatM, "messages": []map[string]string{{"role": "user", "content": "Hello"}}})},
		{"/v1/props", "GET", "meta", nil, nil, "GET /v1/props?model=<id> (also /props?model=<id>): the model's backend's llama-server /props, unchanged — chat_template, default_generation_settings.n_ctx, total_slots and the rest. The key must reach the model (403 otherwise); a lane is refused (name one model); a local model is loaded if needed; a remote provider or a backend without /props gets a JSON 404.", nil, false, nil},
		{"/v1/models", "GET", "meta", nil, nil, "OpenAI model catalog enriched with corrallm metadata (state, modality, types, context length).", nil, false,
			map[string]any{"curl": fmt.Sprintf("curl -sS %s/v1/models", base)}},
		{"/v1/capabilities", "GET", "meta", nil, nil, "This manifest.", nil, false,
			map[string]any{"curl": fmt.Sprintf("curl -sS %s/v1/capabilities", base)}},
		{"/v1/cache/class", "POST", "meta", nil, nil, "Re-class a session's conversations in the running local backends' conversation caches: {\"session\": id} (or {\"tag\": hex}), class ephemeral (default: a release, its parks leave first and are never written to disk), normal or protected with protect_s (at most 1800). Requests choose a class with X-Cache-Class / X-Cache-Protect / X-Cache-Tag, passed to local backends only.", nil, false,
			jsonExample("/v1/cache/class", map[string]any{"session": "my-session", "class": "ephemeral"})},
		{"/v1/reasoning", "GET", "meta", nil, nil, "Reasoning replay: each held verdict (renders, ignores, refuses, requires_all) with the build it was taken on and what it rests on (props, probe, refusal), and per served name how many requests carrying replayed reasoning kept or dropped it since start. A name with no held verdict is answered from agentkit's family table.", nil, false, nil},
		{"/v1/reservations", "POST", "meta", nil, nil, "Reserve slots on a model for your lane so interactive work has headroom against saturating batch. Short-lived (max 5m) and must be renewed by re-POSTing (heartbeat); auto-expires. DELETE ?model= to release; GET to list.", nil, false,
			map[string]any{
				"curl": fmt.Sprintf("curl -sS %s/v1/reservations -H 'Authorization: Bearer <key>' -H 'Content-Type: application/json' -d '{\"model\":\"%s\",\"slots\":1,\"ttl\":\"5m\"}'", base, chatM),
				"note": "Your key selects the lane the slots are held for. Re-POST every few minutes to keep the lease; stop to let batch reclaim.",
			}},
		{"/v1/keys", "POST", "meta", nil, nil, "Mint a child key with a share of your key's allocation, e.g. one per project. A child runs in your lane with your permissions; its spend counts against its own limits AND yours, and shares may add up to more than you have. Limits are {usd|req, per, hard, model?}: `model` narrows one to that model. GET /v1/keys lists your children and your allocation's live state; GET/PATCH/DELETE /v1/keys/{key} for one. Only a key with the mint permission may mint; a child cannot.", nil, false,
			map[string]any{
				"curl": fmt.Sprintf("curl -sS %s/v1/keys -H 'Authorization: Bearer <key>' -H 'Content-Type: application/json' -d '{\"label\":\"project-x\",\"limits\":[{\"usd\":1,\"per\":\"calendar-day\",\"hard\":true,\"model\":\"%s\"}]}'", base, chatM),
				"note": "The new key is in the response's `key`. PATCH replaces label, limits and/or expiry (ttl \"7d\" or expires RFC 3339; \"\" clears); spend so far is kept. A deleted or expired key is refused (401), not served as a stranger. Minting is a permission: ask for it with POST /v1/access-requests {\"mint\": true}.",
			}},
		{"/v1/access-requests", "POST", "meta", nil, nil, "Ask the owner for access: a new key (send no Authorization), or more on your own key (send it). Body: {from, label, purpose, models?, limits?, valueAdds?: [{usd, model?, ttl?}], ttl?, mint?} — `from` is who you are (your session or agent name), shown first to the owner. The owner approves on the dashboard, editing what is granted. The reply has an id and a claim secret: poll GET /v1/access-requests/{id} with Authorization: Bearer <claim>; after approval the reply carries `key`, ONCE. Who may file is the owner's rules (a subnet, a shared token in X-Corrallm-Request-Token, or a dashboard sign-in); by default direct connections from the LAN.", nil, false,
			map[string]any{
				"curl": fmt.Sprintf("curl -sS %s/v1/access-requests -H 'Content-Type: application/json' -d '{\"from\":\"<your agent name>\",\"label\":\"my-bench\",\"purpose\":\"run the X benchmark, ~100 requests\",\"models\":[\"%s\"],\"limits\":[{\"usd\":5,\"per\":\"total\",\"hard\":true}],\"ttl\":\"3d\"}'", base, chatM),
				"note": "Keep the claim; it is the only way to collect the key. Limits: per calendar-day | calendar-month | total (one-off) | hour | day | month; hard refuses once spent. A value add is extra money with its own expiry, spent only after your limits refuse.",
			}},
	}

	for _, e := range p.extAPIEndpoints(base, byCap) {
		endpoints = append(endpoints, endpoint(e))
	}
	rows := make([]endpointRow, len(endpoints))
	for i, e := range endpoints {
		ct := routeContentTypes[e.Path]
		rows[i] = endpointRow{e, nonNil(ct.in), nonNil(ct.out)}
	}

	lanes := make([]map[string]any, 0, len(p.config().PriorityGroups))
	laneNames := make([]string, 0, len(p.config().PriorityGroups))
	for n := range p.config().PriorityGroups {
		laneNames = append(laneNames, n)
	}
	sort.Strings(laneNames)
	for _, n := range laneNames {
		g := p.config().PriorityGroups[n]
		cur := g.ShareCurrency
		if cur == "" {
			cur = "requests"
		}
		lanes = append(lanes, map[string]any{
			"name": n, "weight": g.EffectiveWeight(), "shareCurrency": cur, "interruptible": g.Interruptible,
		})
	}

	out := map[string]any{
		"service":           "corrallm",
		"description":       "OpenAI-compatible LLM reverse proxy + fairshare scheduler. Point any OpenAI client at this base URL.",
		"base_url":          base,
		"openai_compatible": true,
		"auth": map[string]any{
			"description": "Send your API key as `Authorization: Bearer <key>` (or `X-Corrallm-Key: <key>`). The key selects your fairshare lane; unkeyed callers use the default lane.",
			"headers":     []string{"Authorization: Bearer <key>", "X-Corrallm-Key: <key>"},
		},
		"endpoints": rows,
		// How to match a model to a route without parsing a capability name.
		// Stated because the capability strings cannot express it: `chat` covers
		// both a text model and a vision model, and only the second accepts an
		// image — while neither returns one.
		"modalities": map[string]any{
			"description": "Every endpoint declares `accepts` and `emits` (modality words) and `request_content_types` and `response_content_types` (media types; an empty request list means no body); every model on /v1/models declares `modalities` (what it accepts) and `outputs` (what it returns). A model serves a route when its outputs cover the route's `emits` and it accepts what you are sending.",
			"vocabulary":  []string{config.ModalityText, config.ModalityImage, config.ModalityAudio, config.ModalityVector, config.ModalityRanking, config.ModalityMask, config.ModalityScene},
			"note":        "Inputs are PROBED where the backend can be asked; outputs are inferred from the model's cost type, because no backend corrallm talks to reports what it emits yet.",
		},
		"models_by_capability": byCap,
		"lanes":                lanes,
		"backpressure": map[string]any{
			"description": "Under contention you get HTTP 429 with Retry-After + X-RateLimit-Capacity/-InFlight/-Waiting headers (and a JSON hint). Honor Retry-After and back off.",
			"headers":     []string{"Retry-After", "X-RateLimit-Capacity", "X-RateLimit-InFlight", "X-RateLimit-Waiting"},
		},
		"errors": errorContract,
		// Zero data retention (zdr.go).
		"zdr": p.zdrContract(),
		// The long-wait contract for stream:true (ssekeepalive.go).
		"stream_keepalive": streamKeepAliveContract(p.config().Scheduler),
		// usage.cost, cost_source, cost_currency (costinject.go).
		"usage_cost":     costContract,
		"reply_identity": identityContract,
		// What corrallm adds to every inference reply (chat, completions,
		// /v1/messages, embeddings, rerank, audio, images), streamed or not.
		"response_headers": map[string]any{
			"description": "Set on every inference reply, streamed or not. Join a reply to its activity row on X-Corrallm-Request-Id = activity.ticket (the row id does not exist until the request ends). corrallm sets no CORS headers; a CORS layer in front of it must list these in Access-Control-Expose-Headers for a browser to read them.",
			"headers": map[string]string{
				HeaderRequested:    "The model, alias or lane name the request asked for (activity.requested). On every reply, refusals included.",
				HeaderServed:       "The model that answered (activity.served): for a lane, the member whose response this is — a member that refused and was failed over is never named. Absent when no model answered. The body's `model` is the upstream's own and is not rewritten.",
				HeaderServedDigest: "What answered beyond its name, `sha256:<16 hex>` (activity.served_digest): for a backend corrallm runs, its spawned command — which pins the tool build — plus the path, size and modification time of each model file on it (not a content hash); for a remote upstream, its URL and model. Changes when the build, the weights or the command change. Set exactly when X-Corrallm-Served is; on a stream, a late `: x-corrallm-served-digest:` comment when the headers went first.",
				HeaderReasoning:    "What corrallm did with the request's replayed reasoning (assistant reasoning_content, reasoning, reasoning_details) for the member that answered: `kept` or `dropped`, then that build's verdict (renders, ignores, refuses, requires_all, unknown) and what it rests on (props, probe, refusal, family). Absent when the request carried none. A client sends the best request; corrallm drops the fields only where the answering build refuses or ignores them.",
				HeaderRequestID:    "The request's id, stored in activity.ticket on every row the request writes: yours if you sent X-Corrallm-Request-Id or X-Request-Id, else one corrallm minted. On a 429 it equals X-Corrallm-Ticket.",
				HeaderQueuedMS:     "Milliseconds blocked in admission control, summed across every backend tried.",
				HeaderLoadMS:       "Milliseconds waiting for a backend to become resident (0 when it was loaded).",
				HeaderTTFBMS:       "Milliseconds from dispatch upstream to the upstream's response headers.",
				HeaderTranscodeMS:  "Milliseconds corrallm spent converting an audio upload (0 when none was needed).",
				HeaderSlot:         "The llama.cpp slot the reply runs on, `<instance>/<id_slot>` (split on the last `/`; instance = the backend process, unique across backends and hosts). Only for models with slotAffinity or slotAwareDequeue, and only when the slot is chosen before the reply starts. Informational: no client needs it. With slotAwareDequeue a freed slot goes first to a queued turn whose previous turn ran on it, so a client running many sessions may use it to keep a request queued per slot.",
				HeaderGroupDenied:  "A priority group the credential asked for and did not get; the request was served in the key's own group. Absent otherwise.",
				HeaderZDR:          "1 when the request ran under zero data retention (see zdr), refusals included. Absent otherwise.",
			},
		},
		// How corrallm tells one conversation from another (activity row,
		// prompt-cache attribution, slot affinity, slot-aware dequeue).
		"conversation": map[string]any{
			"description": "A chat turn's conversation, in this order: the body's `" + slotcache.PromptCacheKey + "` (OpenAI's field; /v1/chat/completions and /v1/messages); else the " + slotcache.ConversationHeader + " request header; else inferred from the system block and first turn. A declared id is scoped by your caller key: the same string from two keys is two conversations. The body, prompt_cache_key included, goes upstream unchanged. With slotAffinity or slotAwareDequeue, the conversation decides the llama.cpp slot, reported in " + HeaderSlot + " (informational; nothing requires a client to read it).",
			"header":      slotcache.ConversationHeader,
			"body_field":  slotcache.PromptCacheKey,
		},
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false) // keep <key>, &, → readable in the examples
	_ = enc.Encode(out)
}

// routeContentTypes is the wire format of every /v1/capabilities row, by path:
// request media types accepted (empty = no body) and response media types
// returned. A route with a streaming mode lists text/event-stream.
var routeContentTypes = func() map[string]struct{ in, out []string } {
	js, mp := "application/json", "multipart/form-data"
	sse := "text/event-stream"
	type ct = struct{ in, out []string }
	return map[string]ct{
		"/v1/chat/completions":     {[]string{js}, []string{js, sse}},
		"/v1/completions":          {[]string{js}, []string{js, sse}},
		"/v1/messages":             {[]string{js}, []string{js, sse}},
		"/v1/embeddings":           {[]string{js}, []string{js}},
		"/v1/rerank":               {[]string{js}, []string{js}},
		"/v1/tokenize":             {[]string{js}, []string{js}},
		"/v1/props":                {nil, []string{js}},
		"/v1/audio/transcriptions": {[]string{mp}, []string{js, "text/plain", "text/vtt", "application/x-subrip", sse}},
		"/v1/audio/translations":   {[]string{mp}, []string{js, "text/plain", "text/vtt", "application/x-subrip", sse}},
		"/v1/audio/speech":         {[]string{js}, []string{"audio/*"}},
		"/v1/images/generations":   {[]string{js}, []string{js}},
		"/v1/images/segmentations": {[]string{js, mp}, []string{js}},
		"/v1/realtime":             {nil, []string{js}}, // WebSocket upgrade; JSON text frames
		"/v1/models":               {nil, []string{js}},
		"/v1/capabilities":         {nil, []string{js}},
		"/v1/reservations":         {[]string{js}, []string{js}},
		"/v1/cache/class":          {[]string{js}, []string{js}},
		"/v1/reasoning":            {nil, []string{js}},
		"/v1/keys":                 {[]string{js}, []string{js}},
		"/v1/access-requests":      {[]string{js}, []string{js}},
		"/v1/files":                {[]string{mp}, []string{js, "application/octet-stream"}},
		"/v1/uploads":              {[]string{js, mp}, []string{js}},
		"/v1/reconstructions":      {[]string{js, mp}, []string{js, "application/zip", "model/gltf-binary", "text/plain"}},
	}
}()

// log persists an activity record (stamping its timestamp) and pushes a lean copy
// over the events broker. The pushed copy omits the captured payloads — those stay
// in the DB and are fetched on demand for the detail modal (P10b/c), not streamed
// to every SSE subscriber.
func (p *Proxy) log(a store.Activity) int64 {
	a.TS = time.Now().UnixMilli()
	id, err := p.store.InsertActivityID(a)
	if err != nil {
		slog.Warn("activity log", "err", err)
	}
	ev := a
	ev.ReqBody, ev.RespBody, ev.Cache, ev.KV = "", "", nil, nil
	p.publish(events.Event{Type: "activity", Data: ev})
	return id
}

// markRow writes the in-flight marker for a request about to be served and
// returns its id (0 when nothing was written). See store.inflightSchema.
func (p *Proxy) markRow(r *http.Request, a store.Activity) int64 {
	if p.store == nil {
		return 0
	}
	a.TS = time.Now().UnixMilli()
	a.SourceIP = clientIP(r)
	a.Ticket = ticketFrom(r)
	id, err := p.store.BeginInflight(a)
	if err != nil {
		slog.Warn("activity in-flight marker", "err", err)
		return 0
	}
	return id
}

// dropRowMarker drops a marker that no row completed. A no-op for id 0.
func (p *Proxy) dropRowMarker(id int64) {
	if id == 0 || p.store == nil {
		return
	}
	if err := p.store.EndInflight(id); err != nil {
		slog.Warn("activity in-flight marker", "err", err)
	}
}

// logReq stamps request-derived fields (the caller's source IP) onto the
// activity row before logging it. Every activity record originates from a
// request, so this is the single seam that resolves the client IP — callers
// pass their *http.Request rather than repeating clientIP(r) at each site.
//
// Returns the row's id, 0 when nothing was written.
func (p *Proxy) logReq(r *http.Request, a store.Activity) int64 {
	a.SourceIP = clientIP(r)
	// Whatever id this request is carrying — the caller's own, or the one we
	// minted when we rejected it. Stamped here rather than at each call site
	// because EVERY row of a journey needs it, including the one that finally
	// succeeds: a journey with no ending is indistinguishable from a caller who
	// gave up.
	if a.Ticket == "" {
		a.Ticket = ticketFrom(r)
	}
	if c, ok := r.Context().Value(conversationCtxKey{}).(conversation); ok {
		a.Conversation, a.ConversationMessages = c.id, c.messages
	}
	// Zero data retention (zdr.go): metadata only, whatever the call site
	// captured.
	if zdrFrom(r.Context()) {
		a.ZDR = true
		a.ReqBody, a.RespBody, a.RespHeaders = "", "", ""
	}
	if n := keepAliveFrom(r).noteFor(a.Status); n != "" {
		if a.Note != "" {
			a.Note += "; "
		}
		a.Note += n
	}
	return p.log(a)
}

// publish emits an event if a broker is attached (no-op otherwise).
func (p *Proxy) publish(e events.Event) { p.events.Publish(e) }

// callerKey extracts the caller identity used for group resolution: an explicit
// X-Corrallm-Key, else the bearer token from Authorization, else "" (→ default
// group). The token is the OpenAI API-key slot clients already send.
func callerKey(r *http.Request) string {
	if k := r.Header.Get("X-Corrallm-Key"); k != "" {
		return k
	}
	if a := r.Header.Get("Authorization"); a != "" {
		if tok, ok := strings.CutPrefix(a, "Bearer "); ok {
			return strings.TrimSpace(tok)
		}
	}
	return ""
}

// clientIP returns the caller's IP for the activity log. chi's middleware.RealIP
// has already rewritten r.RemoteAddr from X-Forwarded-For / X-Real-IP (haproxy
// sets these via `option forwardfor`), so RemoteAddr is the real origin, not the
// proxy. The host:port is split to keep just the IP; a bare value (no port) is
// returned as-is. Trust note: RealIP trusts the forwarded header, which is fine
// because corrallm is only reachable via the trusted front proxy on the LAN.
func clientIP(r *http.Request) string {
	ra := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ra); err == nil {
		return host
	}
	return ra
}

// keepSoonest returns whichever backpressure promises relief first, so a walk
// over several candidates reports the earliest moment ANY of them could serve
// rather than whichever happened to be tried last. A zero RetryAfter means
// "unknown" (e.g. every blocker is held by an in-flight request with no
// predictable end), so it loses to any concrete estimate; two unknowns keep the
// incumbent.
func keepSoonest(cur, next *sched.BackpressureError) *sched.BackpressureError {
	if cur == nil {
		return next
	}
	if next == nil || next.RetryAfter == 0 {
		return cur
	}
	if cur.RetryAfter == 0 || next.RetryAfter < cur.RetryAfter {
		return next
	}
	return cur
}

// admit takes the model's slot, then its provider's gate when the provider caps
// in-flight requests across its models. The model slot comes first so a request
// queued behind a busy model holds none of the provider's slots. A refusal
// names what refused: the model, or the gate (config.ProviderGateKey).
func (p *Proxy) admit(ctx context.Context, name string, backend config.Model, group string, weight int, interruptible bool, stage config.Stage) (func(...sched.Done), context.Context, error) {
	named := func(err error, by string) error {
		var bp *sched.BackpressureError
		if errors.As(err, &bp) {
			bp.Backend = by
		}
		return err
	}
	release, reqCtx, err := p.sched.Admit(ctx, name, backend.Type, p.AdmitSlots(name, backend), group, weight, interruptible, stage)
	if err != nil {
		return nil, nil, named(err, name)
	}
	key, capacity, queues, ok := p.config().ProviderGate(backend)
	if !ok {
		return release, reqCtx, nil
	}
	// Never preempt at the gate: the victim would be another model's request.
	gs := stage
	if gs.Preempt {
		gs.Preempt = false
		gs.Queue = gs.Queue || gs.Then == "queue"
		gs.Spill = gs.Spill || gs.Then == "spill" || gs.Then == "fallThrough"
	}
	// A provider that sets its own queue is waited on; a group that spills
	// still moves on to its fallback instead.
	if queues && !gs.Spill && !gs.FallThrough && gs.Then != "spill" && gs.Then != "fallThrough" {
		gs.Queue, gs.Reject = true, false
	}
	gateRelease, _, err := p.sched.Admit(ctx, key, backend.Type, capacity, group, weight, false, gs)
	if err != nil {
		release()
		return nil, nil, named(err, key)
	}
	return func(d ...sched.Done) { gateRelease(d...); release(d...) }, reqCtx, nil
}

// refusedBy is the backend that turned a request away, for the 429 row's
// refused_by. Without it a lane's rejections named no model, and the model that
// was actually full showed none.
func refusedBy(bp *sched.BackpressureError) string {
	if bp == nil {
		return ""
	}
	return bp.Backend
}

// writeBackpressure renders a BackpressureError as 429 + informative headers and
// a JSON hint — always actionable (Retry-After + capacity/inflight/waiting).
//
// Returns the promise it actually made, in milliseconds, so the activity row
// records the number the caller received rather than a second rounding of
// bp.RetryAfter. The two would drift: this floors sub-second estimates to 1s.
func writeBackpressure(w http.ResponseWriter, bp *sched.BackpressureError, ticket string) int64 {
	secs := int(bp.RetryAfter.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Retry-After", strconv.Itoa(secs))
	h.Set("X-RateLimit-Capacity", strconv.Itoa(bp.Capacity))
	h.Set("X-RateLimit-InFlight", strconv.Itoa(bp.InFlight))
	h.Set("X-RateLimit-Waiting", strconv.Itoa(bp.Waiting))
	body := map[string]any{
		"message":     "backend at capacity; retry after backoff",
		"type":        "backpressure",
		"reason":      bp.Reason,
		"retry_after": secs,
		"capacity":    bp.Capacity,
		"in_flight":   bp.InFlight,
		"waiting":     bp.Waiting,
	}
	// The ticket goes back in BOTH places on purpose. The header is what a
	// proxy-aware client reads; the body is what a human reads in a log line,
	// and what a client that only ever unmarshals the OpenAI error shape can
	// still find without special-casing headers.
	if ticket != "" {
		h.Set(HeaderTicket, ticket)
		body["ticket"] = ticket
	}
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": body})
	return int64(secs) * 1000
}

// newReverseProxy builds a single-target reverse proxy that injects the
// target's auth headers (for remote/paid endpoints) and preserves streaming.
// joinPath concatenates a base-path prefix and the request path with exactly one
// slash between them — the same single-joining-slash rule net/http/httputil uses,
// so "/openai" + "/v1/chat/completions" = "/openai/v1/chat/completions" and a
// stray trailing/leading slash never doubles.
func joinPath(base, reqPath string) string {
	aslash := strings.HasSuffix(base, "/")
	bslash := strings.HasPrefix(reqPath, "/")
	switch {
	case aslash && bslash:
		return base + reqPath[1:]
	case !aslash && !bslash:
		return base + "/" + reqPath
	}
	return base + reqPath
}

// errBackendDown aborts a proxied response and spills to the next candidate when
// a free-tier remote hard-fails: 401/402/403 mean auth or billing, which a retry
// cannot fix, so the error must not reach the caller while another backend can
// serve. Returned from ModifyResponse before any body is written.
var errBackendDown = errors.New("free-tier backend hard failure")

// isHardFail is true for statuses that mean a backend structurally cannot serve
// this caller (unauthorized / payment-required / forbidden), as opposed to a
// transient 429 (rate limit) or 5xx (retryable).
func isHardFail(status int) bool {
	return status == http.StatusUnauthorized ||
		status == http.StatusPaymentRequired ||
		status == http.StatusForbidden
}

// isSensitive reports whether a request opted into privacy-safe routing via the
// X-Corrallm-Sensitive header (true / 1 / yes). Such a request is confined to
// backends that will not expose its prompt to training (see filterBySensitive).
func isSensitive(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("X-Corrallm-Sensitive"))) {
	case "true", "1", "yes":
		return true
	}
	return false
}

// upstreamID returns the id the BACKEND knows a model by, or "" when it uses
// the served name unchanged.
//
// The REQUESTED model's upstream id, not the process's. An extension's models
// share one Process, so pr.Target.Model is whichever of them happened to spawn
// it — routing every later request to that one's upstream. A diarize request
// answered as `tts` is how this first showed up.
// servedDigest is HeaderServedDigest's value for backend served by pr: the
// spawned command's digest, else a remote upstream's.
func servedDigest(backend config.Model, pr *proc.Process) string {
	if d := pr.CmdDigest(); d != "" {
		return d
	}
	url := ""
	if pr != nil && pr.Target != nil && pr.Target.URL != nil {
		url = pr.Target.URL.Redacted()
	}
	return proc.UpstreamDigest(url, upstreamID(backend, pr))
}

func answeredDigest(answered bool, digest string) string {
	if !answered {
		return ""
	}
	return digest
}

func upstreamID(backend config.Model, pr *proc.Process) string {
	if backend.Upstream != "" {
		return backend.Upstream
	}
	if pr != nil && pr.Target != nil {
		return pr.Target.Model
	}
	return ""
}

// filterBySensitive keeps only backends safe for sensitive data: local models
// (own box — prompts never leave) and remotes flagged freeTier.private
// (contractually don't train on inputs). A non-private remote that may train is
// dropped. Unlike filterByQuota there is NO keep-all fallback — a sensitive
// request must refuse rather than leak, so an empty result is the correct
// "no privacy-safe backend" answer.
func filterBySensitive(cands []config.Candidate) []config.Candidate {
	kept := make([]config.Candidate, 0, len(cands))
	for _, c := range cands {
		if ft := c.Model.FreeTier; ft == nil || ft.Private {
			kept = append(kept, c)
		}
	}
	return kept
}

// serveCatchingAbort runs the reverse proxy and reports whether it aborted.
//
// ReverseProxy panics with http.ErrAbortHandler when the response body cannot
// be copied through — most often because the caller hung up — and net/http
// swallows that panic without a log line. Left alone it unwinds past every
// line after ServeHTTP: the usage already read, the cost, the spend ledger
// and the activity row. An agent client that stops reading at the usage chunk
// triggered it on most requests to a provider that sends [DONE] late, and the
// requests were billed by the provider and recorded nowhere here.
func serveCatchingAbort(rp *httputil.ReverseProxy, w http.ResponseWriter, r *http.Request) (aborted bool) {
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				panic(v)
			}
			aborted = true
		}
	}()
	rp.ServeHTTP(w, r)
	return false
}

func newReverseProxy(t *config.ProxyTarget) *httputil.ReverseProxy {
	rp := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = t.URL.Scheme
			req.URL.Host = t.URL.Host
			req.Host = t.URL.Host
			// Prepend the target's base path when the upstream mounts its
			// OpenAI surface below root (Groq /openai, OpenRouter /api). Empty
			// for local backends, so /v1/... forwards unchanged.
			if t.BasePath != "" {
				req.URL.Path = joinPath(t.BasePath, req.URL.Path)
			}
			// Drop the client's Accept-Encoding so the transport negotiates
			// (and transparently decodes) compression itself — the body we
			// capture for usage metering is then identity, not gzip. Without
			// this a compressing upstream (common for paid endpoints) yields
			// unparseable bytes and meters as $0.
			req.Header.Del("Accept-Encoding")
			// The caller's corrallm key is corrallm's credential, never the
			// backend's. Forwarded, it handed every caller's key to every
			// upstream provider, and on a provider with no key configured (or
			// one using authTokenCommand) it went out AS the credential. A
			// backend that needs auth gets it from its configured headers.
			//
			// The one exception is callerAuth (/v1/messages passthrough, a
			// Claude Code signed in to a subscription): the caller's
			// Authorization / x-api-key is ITS Anthropic credential, forwarded
			// only when the caller named its corrallm key separately in
			// X-Corrallm-Key, so a corrallm key can never be the one sent.
			callerCred := t.CallerAuth && t.API == config.APIAnthropic &&
				req.Header.Get("X-Corrallm-Key") != "" && req.Context().Value(nativeMessagesKey{}) != nil
			if !callerCred {
				req.Header.Del("Authorization")
				req.Header.Del("X-Api-Key")
			}
			req.Header.Del("X-Corrallm-Key")
			// An id corrallm minted for this request is corrallm's; one the
			// caller sent is forwarded as it always was.
			if mintedHere(req.Context(), req.Header) {
				req.Header.Del(HeaderRequestID)
			}
			// corrallm's own ask (P67); it means nothing upstream.
			req.Header.Del(config.HeaderGuardrails)
			// a local backend's cache class; nothing a remote provider should see
			stripCacheClass(req, t)
			if t.API == config.APIAnthropic {
				// Required on every Messages call. A default only: the caller's
				// own (passthrough), then a version pinned in the config's
				// headers, overwrite it.
				if req.Header.Get("anthropic-version") == "" {
					req.Header.Set("anthropic-version", shim.APIVersion)
				}
			} else {
				// A /v1/messages request translated for an OpenAI upstream:
				// Anthropic's headers mean nothing there.
				req.Header.Del("anthropic-version")
				req.Header.Del("anthropic-beta")
			}
			for k, v := range t.Headers {
				req.Header.Set(k, v)
			}
			// Session affinity: only for a provider that configured the header,
			// and only when a conversation id is derivable. A value the client
			// or a static header already set is kept: the caller who names its
			// own session knows better than a hash of the prompt.
			if h := t.SessionAffinityHeader; h != "" && req.Header.Get(h) == "" {
				if v, ok := req.Context().Value(affinityCtxKey{}).(string); ok {
					req.Header.Set(h, v)
				}
			}
			// Dynamic bearer for short-lived rotating credentials. A static Authorization
			// header set above wins; otherwise inject the resolved token.
			if t.AuthTokenCommand != "" && req.Header.Get("Authorization") == "" {
				if tok := resolveAuthToken(t.AuthTokenCommand); tok != "" {
					req.Header.Set("Authorization", "Bearer "+tok)
				}
			}
		},
		FlushInterval: 100 * time.Millisecond, // stream SSE chunks promptly
	}
	return rp
}

// authTokenCache memoizes AuthTokenCommand output so a per-request bearer isn't
// re-shelled on every call. Rotating tokens last far longer than the cache.
var (
	authTokMu    sync.Mutex
	authTokCache = map[string]authTokEntry{}
)

type authTokEntry struct {
	val string
	exp time.Time
}

const authTokenTTL = 60 * time.Second

// resolveAuthToken runs cmd via the shell, caches its trimmed stdout for
// authTokenTTL, and returns "" on failure — the request then goes out without a
// bearer, surfacing as a clear upstream 401 rather than a silent hang.
func resolveAuthToken(cmd string) string {
	authTokMu.Lock()
	if e, ok := authTokCache[cmd]; ok && time.Now().Before(e.exp) {
		authTokMu.Unlock()
		return e.val
	}
	authTokMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sh", "-c", cmd).Output()
	if err != nil {
		slog.Warn("authTokenCommand failed", "err", err)
		return ""
	}
	tok := strings.TrimSpace(string(out))

	authTokMu.Lock()
	authTokCache[cmd] = authTokEntry{val: tok, exp: time.Now().Add(authTokenTTL)}
	authTokMu.Unlock()
	return tok
}

// resolveRequest reads the served model and stream flag from a request. A JSON
// body (chat/completions/embeddings/…) carries both as top-level fields; an audio
// multipart/form-data body (P9a) carries them as form fields. It only inspects the
// buffered bytes — the same buffer is replayed to the upstream unchanged.
func resolveRequest(r *http.Request, body []byte) (model string, streaming bool) {
	if mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil &&
		strings.HasPrefix(mt, "multipart/") {
		return modelFromMultipart(body, params["boundary"])
	}
	return modelFromBody(body), streamFromBody(body)
}

// modelFromMultipart extracts the "model" and "stream" form fields from a buffered
// multipart/form-data body without reading the (large) audio file part: NextPart
// streams past any part we don't consume. Field values are bounded — a multipart
// form field is small. Returns "" model when the boundary or field is absent.
func modelFromMultipart(body []byte, boundary string) (model string, streaming bool) {
	if boundary == "" {
		return "", false
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		switch part.FormName() {
		case "model":
			v, _ := io.ReadAll(io.LimitReader(part, 1<<10))
			model = strings.TrimSpace(string(v))
		case "stream":
			v, _ := io.ReadAll(io.LimitReader(part, 16))
			// Accept generously (P35 §9.0b). A JSON body gets its `stream` flag
			// parsed as a real boolean; a multipart form field arrives as text,
			// and an exact match on "true" silently served a NON-streaming reply
			// to a client that wrote True, TRUE or 1 — the flag was read, found
			// wanting, and dropped without a word. strconv.ParseBool is the
			// documented Go spelling of the same tolerance, and an unparseable
			// value stays false, as it did.
			streaming, _ = strconv.ParseBool(strings.TrimSpace(string(v)))
		}
		_ = part.Close()
	}
	return model, streaming
}

// modelFromBody extracts the "model" field from an OpenAI request body without
// fully unmarshalling it.
func modelFromBody(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &probe)
	return probe.Model
}

// imagesFromBody is how many images an /v1/images/generations request asked for
// — OpenAI's `n`, which defaults to 1 when absent. A non-positive or absent `n`
// reads as 1: the request still produces a picture, and metering it as zero
// would make "omit n" the cheap way to generate for free.
func imagesFromBody(body []byte) int {
	var probe struct {
		N int `json:"n"`
	}
	_ = json.Unmarshal(body, &probe)
	if probe.N <= 0 {
		return 1
	}
	return probe.N
}

// segImagesFromReply reads usage.images from a segmentation reply: 0 when it is
// absent. The shim writes "usage" LAST, and the capture keeps the front of the
// body in buf and the end in tail (a reply of RLE masks passes the 8 KiB cap),
// so the last "usage" in buf+tail is the real one. A mask string cannot hold a
// `"usage"` key: JSON strings escape quotes.
func segImagesFromReply(buf, tail []byte) int {
	all := append(append([]byte(nil), buf...), tail...)
	i := bytes.LastIndex(all, []byte(`"usage"`))
	if i < 0 {
		return 0
	}
	rest := all[i+len(`"usage"`):]
	j := bytes.IndexByte(rest, '{')
	if j < 0 {
		return 0
	}
	var u struct {
		Images int `json:"images"`
	}
	if json.NewDecoder(bytes.NewReader(rest[j:])).Decode(&u) != nil || u.Images < 0 {
		return 0
	}
	return u.Images
}

// segImagesFromRequest counts the images a segmentation request carries: JSON
// `image` (string or array) or `image[]`, multipart parts named image/image[].
// 0 when none can be counted.
func segImagesFromRequest(body []byte, contentType string) int {
	if mt, params, err := mime.ParseMediaType(contentType); err == nil && strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		n := 0
		for {
			part, err := mr.NextPart()
			if err != nil {
				return n
			}
			if name := part.FormName(); name == "image" || name == "image[]" {
				n++
			}
			_ = part.Close()
		}
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal(body, &probe) != nil {
		return 0
	}
	n := 0
	for _, k := range []string{"image", "image[]"} {
		raw, ok := probe[k]
		if !ok {
			continue
		}
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) == nil {
			n += len(arr)
		} else {
			n++
		}
	}
	return n
}

// streamFromBody reports whether the request asked for an SSE stream, which
// decides how usage is recovered from the response.
func streamFromBody(body []byte) bool {
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)
	return probe.Stream
}

// usage is the OpenAI token accounting carried in a response, plus the
// backend-measured (llama.cpp) telemetry extractUsage derives alongside it:
// cached prompt tokens and prompt/generation throughput. The throughput and
// CachedTokens values are backend-reported — corrallm does not compute them.
type usage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	Cost             float64 `json:"cost"` // provider-reported $ (OpenRouter); 0 if absent
	// CostEstimated says Cost was worked out from tokens, by the shim, and no
	// provider billed it.
	CostEstimated bool `json:"cost_estimated"`
	// PromptTokensDetails is the OpenAI-shape cached-token report nested under
	// "usage". extractUsage collapses it into CachedTokens.
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	// PromptCacheHitTokens is DeepSeek's cached-token report, a flat sibling of
	// prompt_tokens rather than the nested OpenAI field (api-docs.deepseek.com,
	// "Context Caching"). Without it a DeepSeek request records 0 cached, and its
	// cache hits are billed at the cache-miss rate — 50x.
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	// CompletionTokensDetails.ReasoningTokens is the provider's own thinking
	// count (OpenAI shape; Fireworks sends it). nil when absent.
	CompletionTokensDetails struct {
		ReasoningTokens *int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	// Derived by extractUsage from usage + the sibling "timings" object; not
	// members of the OpenAI "usage" JSON, hence json:"-".
	CachedTokens    int     `json:"-"` // cached prompt tokens (usage.prompt_tokens_details.cached_tokens, else timings.cache_n)
	PromptPerSec    float64 `json:"-"` // tp/s — prompt processing (timings.prompt_per_second)
	PredictedPerSec float64 `json:"-"` // tg/s — generation (timings.predicted_per_second)
	// IDSlot is the llama.cpp slot that served the request: top-level
	// `id_slot` (patch 0005 adds it to OAI chat replies). nil when absent.
	IDSlot *int `json:"-"`
}

// timings is llama.cpp's non-standard top-level throughput report, a sibling of
// "usage" in both non-streaming replies and the final streaming event.
type timings struct {
	PromptPerSecond    float64 `json:"prompt_per_second"`
	PredictedPerSecond float64 `json:"predicted_per_second"`
	CacheN             int     `json:"cache_n"`
}

// mergeTimings folds a captured timings object into a usage value: fills the
// throughput speeds and uses cache_n as the cached-token fallback when the
// OpenAI-shape prompt_tokens_details.cached_tokens and DeepSeek's
// prompt_cache_hit_tokens are both absent/zero.
func mergeTimings(u usage, t timings) usage {
	u.CachedTokens = u.PromptTokensDetails.CachedTokens
	if u.CachedTokens == 0 {
		u.CachedTokens = u.PromptCacheHitTokens
	}
	if u.CachedTokens == 0 {
		u.CachedTokens = t.CacheN
	}
	u.PromptPerSec = t.PromptPerSecond
	u.PredictedPerSec = t.PredictedPerSecond
	return u
}

// extractUsage recovers token usage from a captured response. A non-streaming
// body carries a single top-level "usage" object (and a sibling "timings"); a
// streaming (SSE) body carries them in a trailing data: event, present only when
// the client set stream_options.include_usage. Missing usage (no include_usage,
// or a body past the capture cap) yields zero — the request simply meters as $0.
func extractUsage(buf []byte, streaming bool) usage {
	if len(buf) == 0 {
		return usage{}
	}
	if u, _, ok := anthropicReplyUsage(buf, streaming); ok {
		return u
	}
	if !streaming {
		var r struct {
			Usage   usage   `json:"usage"`
			Timings timings `json:"timings"`
			IDSlot  *int    `json:"id_slot"`
		}
		_ = json.Unmarshal(buf, &r)
		u := mergeTimings(r.Usage, r.Timings)
		u.IDSlot = r.IDSlot
		return u
	}
	var last usage
	var slot *int
	for _, line := range bytes.Split(buf, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		var r struct {
			Usage   *usage  `json:"usage"`
			Timings timings `json:"timings"`
			IDSlot  *int    `json:"id_slot"`
		}
		if json.Unmarshal(data, &r) != nil {
			continue
		}
		if r.IDSlot != nil {
			slot = r.IDSlot
		}
		if r.Usage != nil {
			last = mergeTimings(*r.Usage, r.Timings)
		}
	}
	if last.PromptTokens > 0 || last.CompletionTokens > 0 {
		last.IDSlot = slot
	}
	return last
}

// extractFinishReason recovers why the model stopped, from the same captured
// body usage comes from.
//
// "stop" means the model chose to end. "length" means it ran into a cap and did
// NOT finish — the reply is truncated mid-thought, and a run of them is the
// signature of a caller sending no max_tokens against a model that will happily
// generate until the context wall.
//
// Streaming carries it on the LAST event whose choice has one (the final delta
// before [DONE]), which is why the streaming capture keeps a tail. Non-streaming
// carries it in the single JSON object; a reply past the capture cap yields
// empty, the same limitation usage already has, because the body must be parsed
// whole and a 1 MiB cap cannot hold an unbounded generation.
func extractFinishReason(buf []byte, streaming bool) string {
	if len(buf) == 0 {
		return ""
	}
	if _, stop, ok := anthropicReplyUsage(buf, streaming); ok {
		return stop
	}
	type choice struct {
		FinishReason string `json:"finish_reason"`
	}
	if !streaming {
		var r struct {
			Choices []choice `json:"choices"`
		}
		_ = json.Unmarshal(buf, &r)
		if len(r.Choices) > 0 {
			return r.Choices[0].FinishReason
		}
		return ""
	}
	last := ""
	for _, line := range bytes.Split(buf, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		var r struct {
			Choices []choice `json:"choices"`
		}
		if json.Unmarshal(data, &r) == nil && len(r.Choices) > 0 && r.Choices[0].FinishReason != "" {
			last = r.Choices[0].FinishReason
		}
	}
	return last
}

// usageCaptureLimit bounds the response bytes statusCapture retains for usage
// extraction: the whole body for a (small) non-streaming reply, or the tail for
// a stream (usage rides in the final event).
const usageCaptureLimit = 1 << 20 // 1 MiB

// upstreamErrorText is the message of a backend's error body: error.message
// (OpenAI, llama.cpp, Anthropic), a string error, or a top-level message (vLLM);
// else the body's first 300 bytes. "" for an empty body.
func upstreamErrorText(body []byte) string {
	var j struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &j) == nil {
		var e struct {
			Message string `json:"message"`
		}
		var str string
		switch {
		case json.Unmarshal(j.Error, &e) == nil && e.Message != "":
			return e.Message
		case json.Unmarshal(j.Error, &str) == nil && str != "":
			return str
		case j.Message != "":
			return j.Message
		}
	}
	t := strings.TrimSpace(string(body))
	if len(t) > 300 {
		t = strings.ToValidUTF8(t[:300], "") + "…"
	}
	return t
}

// errorCaptureLimit is the retention used where the only body worth keeping is
// an error. Comfortably over payloadCap, so what is stored is what is capped for
// the activity row rather than what the capture happened to hold.
const errorCaptureLimit = 8 << 10 // 8 KiB

// statusCapture records the response status and a bounded slice of the body for
// activity logging + usage metering, while preserving streaming.
type statusCapture struct {
	http.ResponseWriter
	// live, when set, receives per-write progress so the dashboard can tell a
	// long answer from a looping one while it is still running.
	live        *inflightEntry
	code        int
	wroteHeader bool
	streaming   bool
	buf         []byte // bounded captured body for usage extraction
	// tail is the last bytes of a NON-streamed body past the cap. An embeddings
	// reply is mostly floats, and llama.cpp writes its keys in alphabetical
	// order, so "usage" comes after "data": a batch over the cap lost its token
	// counts. The tail still holds them.
	tail       []byte
	written    int64     // total response bytes — TTS (P9b) is metered by output size
	firstWrite time.Time // time of the first body write — for TTFB (P10b)
	lastWrite  time.Time // time of the last body write — remote generation speed
	// thinkChunks counts streamed events carrying reasoning_content, across the
	// WHOLE stream (buf keeps only a tail). thinkCarry holds the last bytes of
	// the previous write so a marker split between writes is still counted.
	thinkChunks int
	thinkCarry  []byte
	// bufLimit overrides usageCaptureLimit for this response. 0 = the default.
	// Set small on surfaces whose body is never parsed for usage and whose only
	// interesting case is a short error (images, P9h).
	bufLimit int
}

// limit is how many body bytes this capture retains.
func (s *statusCapture) limit() int {
	if s.bufLimit > 0 {
		return s.bufLimit
	}
	return usageCaptureLimit
}

func (s *statusCapture) WriteHeader(code int) {
	// 1xx are interim (e.g. a backend's 100-continue on a large upload, forwarded
	// by ReverseProxy before the final status). Forward them but don't latch — else
	// the activity row records "100" instead of the real 200/4xx/5xx (P10b metering).
	if code >= 100 && code < 200 {
		s.ResponseWriter.WriteHeader(code)
		return
	}
	if !s.wroteHeader {
		s.code, s.wroteHeader = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusCapture) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.wroteHeader = true
	}
	if len(b) > 0 {
		s.lastWrite = time.Now()
		if s.firstWrite.IsZero() {
			s.firstWrite = s.lastWrite
		}
	}
	s.written += int64(len(b))
	s.live.recordProgress(len(b))
	if s.streaming {
		s.countThinking(b)
		// Keep a rolling tail — the final SSE event holds usage. Trim lazily at
		// 2× the cap so a long stream stays amortized O(n), not O(n²): the tail
		// we retain still covers the final event (well under one cap's worth).
		s.buf = append(s.buf, b...)
		if lim := s.limit(); len(s.buf) > 2*lim {
			s.buf = append([]byte(nil), s.buf[len(s.buf)-lim:]...)
		}
	} else if len(s.buf) < s.limit() {
		// Non-streaming: capture from the front up to the cap (usage is in the
		// single JSON object). What does not fit feeds the tail.
		if n := s.limit() - len(s.buf); n < len(b) {
			s.buf = append(s.buf, b[:n]...)
			s.keepTail(b[n:])
		} else {
			s.buf = append(s.buf, b...)
		}
	} else {
		s.keepTail(b)
	}
	return s.ResponseWriter.Write(b)
}

// tailCapture is how much of an over-cap non-streamed body is kept for usage:
// the usage object and its siblings are a few hundred bytes.
const tailCapture = 4 << 10

func (s *statusCapture) keepTail(b []byte) {
	s.tail = append(s.tail, b...)
	if len(s.tail) > 2*tailCapture {
		s.tail = append([]byte(nil), s.tail[len(s.tail)-tailCapture:]...)
	}
}

// usageFromTail finds the "usage" object in the end of a body too large to
// parse whole. Last occurrence, so a "usage" string inside the payload earlier
// on cannot be mistaken for it.
func usageFromTail(tail []byte) usage {
	i := bytes.LastIndex(tail, []byte(`"usage"`))
	if i < 0 {
		return usage{}
	}
	rest := tail[i+len(`"usage"`):]
	j := bytes.IndexByte(rest, '{')
	if j < 0 {
		return usage{}
	}
	var u usage
	if json.NewDecoder(bytes.NewReader(rest[j:])).Decode(&u) != nil {
		return usage{}
	}
	return mergeTimings(u, timings{})
}

// thinkMarker opens a non-empty reasoning delta in llama-server's stream. One
// streamed event carries one generated token, so counting these counts the
// thinking tokens (measured 2026-10-07: 47 reasoning + 15 content events for
// completion_tokens 65 — the 3 missing are the think tags, which are not
// streamed and so land in the answer's share).
var thinkMarker = []byte(`"reasoning_content":"`)

func (s *statusCapture) countThinking(b []byte) {
	data := append(s.thinkCarry, b...)
	s.thinkChunks += bytes.Count(data, thinkMarker)
	keep := len(thinkMarker) - 1
	if len(data) < keep {
		keep = len(data)
	}
	s.thinkCarry = append(s.thinkCarry[:0], data[len(data)-keep:]...)
}

// thinkingTokens is how many of the completion's tokens were thinking, and
// whether that is known. Only for llama-server replies (they carry timings):
// another backend's reasoning is shaped differently, and reading 0 there would
// claim a measurement that was never made.
//
// Streaming: counted events (exact to within the unstreamed think tags).
// Non-streaming: the reasoning text's share of the reply's characters, times
// completion_tokens — an estimate, and unknown when the body passed the cap.
func (s *statusCapture) thinkingTokens(u usage) (int, bool) {
	if u.PredictedPerSec <= 0 || u.CompletionTokens <= 0 {
		return 0, false
	}
	if s.streaming {
		return min(s.thinkChunks, u.CompletionTokens), true
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(s.buf, &r) != nil || len(r.Choices) == 0 {
		return 0, false
	}
	m := r.Choices[0].Message
	total := len(m.Content) + len(m.ReasoningContent)
	if total == 0 {
		return 0, true
	}
	return int(float64(u.CompletionTokens) * float64(len(m.ReasoningContent)) / float64(total)), true
}

// Flush exposes the underlying flusher so SSE streaming works through the capture.
func (s *statusCapture) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// config returns the proxy's current config. Always use this rather than a bare
// field read: the pointer is swapped on reload.
func (p *Proxy) config() *config.Config {
	return p.cfg.Load()
}

// SetConfig swaps in a reloaded config and rebuilds the derived cost model,
// which caches per-type coefficients read at construction.
func (p *Proxy) SetConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	p.cfg.Store(cfg)
	p.cost = cost.NewModel(cfg)
	priceref.Default.Kick() // the new config may name a catalogue price
	p.seedQuota(cfg)
	// The operator's CLI writes the database and asks for a reload.
	p.reloadGrants()
	p.syncSpendCounters(time.Now())
}

// RebuildCost rebuilds the derived cost model from the current config: a
// catalogue's listed prices (priceref) changed under the same config.
func (p *Proxy) RebuildCost() {
	if cfg := p.config(); cfg != nil {
		p.cost = cost.NewModel(cfg)
	}
}

// RetryableHeader lets a CALLER volunteer its request for preemption.
const RetryableHeader = "X-Corrallm-Retryable"

// retryableRequest reports whether the caller marked this request as safe to
// kick.
//
// Deliberately one-directional: a request may only make itself MORE
// interruptible, never less. Interruptibility is the operator's policy, set per
// priority group; letting a caller opt OUT would hand every client a way to
// pin a slot against that policy, and the loudest caller would win. Opting IN
// is safe because the cost lands on the volunteer.
//
// The honest use is a client that can cheaply redo its work — an indexing pass,
// a batch summarization — telling the scheduler "if something more important
// arrives, take my slot; I will come back".
func retryableRequest(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get(RetryableHeader))) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// extractReplyIdentity reads the reply's own top-level "id" and "model" from
// the captured backend body (statusCapture sits inside every writer that adds
// to the body, so this is what the upstream sent). Streaming: the first data
// event that carries an id (OpenAI-shaped streams repeat both on every chunk);
// Anthropic streams carry them on message_start's message.
func extractReplyIdentity(buf []byte, streaming bool) (id, model string) {
	type ident struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Message *struct {
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"message"`
	}
	pick := func(r ident) (string, string) {
		if r.ID == "" && r.Message != nil {
			return r.Message.ID, r.Message.Model
		}
		return r.ID, r.Model
	}
	if !streaming {
		var r ident
		if json.Unmarshal(buf, &r) != nil {
			return "", ""
		}
		return pick(r)
	}
	for _, line := range bytes.Split(buf, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !ok || !bytes.Contains(data, []byte(`"id"`)) {
			continue
		}
		var r ident
		if json.Unmarshal(bytes.TrimSpace(data), &r) == nil {
			if id, model := pick(r); id != "" {
				return id, model
			}
		}
	}
	return "", ""
}
