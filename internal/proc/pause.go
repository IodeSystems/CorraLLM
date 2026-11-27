package proc

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
)

// pauseSweepInterval is how often expired pauses are retired in the background.
//
// Every read path expires a pause lazily (see lookupPause), so the sweeper is
// not what makes a resume correct — it is what makes a resume HAPPEN for
// something nothing asks for. A persistent model is loaded by Preload and then
// never requested by name, so without a sweep a "pause until 09:00" on a pinned
// embedder would sit unloaded until the next restart or the next unrelated
// request. 30s is well under the granularity anyone picks in a datetime field.
const pauseSweepInterval = 30 * time.Second

// extPrefix marks a pause (and a process key) that addresses an extension
// rather than a single model. Same namespace as config.Model.ProcKey, and
// collision-free for the same reason: a model may not be named after an
// extension, and a served name containing a colon is not addressable.
const extPrefix = "extension:"

// repinAttempts bounds the re-warm of a pinned process after a resume. The
// backoff doubles from 1s, so five attempts span ~31s — comfortably past
// evictGrace (15s), which is the window the retry exists to cover. See repin.
const repinAttempts = 5

// Pause is an operator's "do not run this" order, optionally expiring.
//
// It is deliberately NOT config: pausing is operational state (a GPU is needed
// elsewhere, a backend is misbehaving), not declared intent, and writing it into
// the YAML would churn the user's file for something that is often undone within
// the hour. It is persisted to the store instead, so it survives a restart —
// the failure mode of an in-memory pause is the worst one available: the
// operator pauses a model, corrallm restarts, and the model they were keeping
// off the box quietly loads itself again.
//
// A pause addresses a PROCESS, not a name. That is what gives it the same blast
// radius as an unload: an extension hosts several models in one process, so
// pausing any of them keys on "extension:<name>" and takes all of them out of
// service together. Pausing three of four models and leaving the process up for
// the fourth would be a pause that frees nothing, which is the opposite of why
// anyone reaches for it.
type Pause struct {
	// Key is the process this pause applies to: a served model name, or
	// "extension:<name>". Identical to config.Model.ProcKey for that model.
	Key    string    `json:"key"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
	// ResumeAt is when the pause lifts on its own. Zero means indefinite —
	// only an explicit unpause clears it.
	ResumeAt time.Time `json:"resumeAt"`
}

// Extension returns the extension this pause addresses, and whether it is an
// extension pause at all.
func (p Pause) Extension() (string, bool) {
	name, ok := strings.CutPrefix(p.Key, extPrefix)
	return name, ok
}

// Label is the human name of what was paused — the extension, or the model.
func (p Pause) Label() string {
	if name, ok := p.Extension(); ok {
		return name
	}
	return p.Key
}

// Expired reports whether a timed pause has run out as of now.
func (p Pause) Expired(now time.Time) bool {
	return !p.ResumeAt.IsZero() && !now.Before(p.ResumeAt)
}

// PersistedPause is one stored pause row, in the wire shape the store speaks.
type PersistedPause struct {
	Target     string // process key: a model name, or "extension:<name>"
	Reason     string
	AtMS       int64
	ResumeAtMS int64 // 0 = indefinite
}

// PauseStore persists pauses so they survive a restart. Kept as an interface
// here (rather than importing the store package) for the same reason
// quota.CounterStore is: the process manager has no business knowing about
// SQLite, and tests want a memory-only manager.
type PauseStore interface {
	LoadPauses() ([]PersistedPause, error)
	SavePause(target, reason string, atMS, resumeAtMS int64) error
	DeletePause(target string) error
	// DeleteStalePause removes the row only if it is still the one with this
	// at/resume_at, so cleaning up an expired pause cannot delete a fresh row
	// written by `corrallm pause` in the meantime.
	DeleteStalePause(target string, atMS, resumeAtMS int64) error
}

// UsePauseStore attaches durable storage and restores any live pauses.
//
// Call it BEFORE Preload, or a paused persistent model loads at boot and is
// only unloaded once something notices — which for a pinned model is never.
// Pauses that already expired while corrallm was down are dropped here rather
// than resurrected. A load error leaves the manager unpaused rather than
// failing boot: refusing to start because the pause table is unreadable trades
// a small correctness loss for a total outage.
func (m *Manager) UsePauseStore(s PauseStore) {
	if s == nil {
		return
	}
	rows, err := s.LoadPauses()
	if err != nil {
		slog.Warn("pause: restore failed, starting unpaused", "err", err)
		rows = nil
	}
	now := time.Now()

	m.mu.Lock()
	m.pauseStore = s
	if m.paused == nil {
		m.paused = map[string]Pause{}
	}
	var stale []PersistedPause
	for _, r := range rows {
		p := Pause{Key: r.Target, Reason: r.Reason, At: time.UnixMilli(r.AtMS)}
		if r.ResumeAtMS > 0 {
			p.ResumeAt = time.UnixMilli(r.ResumeAtMS)
		}
		if p.Expired(now) {
			stale = append(stale, r)
			continue
		}
		m.paused[r.Target] = p
	}
	restored := len(m.paused)
	m.mu.Unlock()

	for _, r := range stale {
		if err := s.DeleteStalePause(r.Target, r.AtMS, r.ResumeAtMS); err != nil {
			slog.Warn("pause: dropping expired pause failed", "target", r.Target, "err", err)
		}
	}
	if restored > 0 {
		slog.Info("pause: restored", "targets", restored)
	}
}

// pauseError is the refusal EnsureReady returns for a paused process.
//
// Permanent, so a lane's walk spills to the next member instead of queueing on
// it. The caller normally never sees this: the proxy filters paused candidates
// out first and answers 429 + Retry-After itself (proxy.writePaused). This is
// the backstop for a pause that lands while a request is already past that
// filter, which then fails like any exhausted walk.
func pauseError(name string, p Pause) *CapacityError {
	var reason string
	if ext, ok := p.Extension(); ok {
		reason = fmt.Sprintf("model %q is paused: its extension %q is paused", name, ext)
	} else {
		reason = fmt.Sprintf("model %q is paused", name)
	}
	if p.Reason != "" {
		reason += ": " + p.Reason
	}
	if !p.ResumeAt.IsZero() {
		reason += fmt.Sprintf(" (until %s)", p.ResumeAt.Format(time.RFC3339))
	}
	return &CapacityError{Permanent: true, Reason: reason}
}

// lookupPause returns a live pause for a process key, retiring it in place if
// it expired. Caller holds m.mu. The bool reports whether a store delete is
// owed (done by the caller after unlocking — that is a database write, not a
// map edit).
func (m *Manager) lookupPause(key string, now time.Time) (live Pause, ok bool, expired Pause, owed bool) {
	p, ok := m.paused[key]
	if !ok {
		return Pause{}, false, Pause{}, false
	}
	if p.Expired(now) {
		delete(m.paused, key)
		return Pause{}, false, p, true
	}
	return p, true, Pause{}, false
}

// dropPersisted removes the row of an EXPIRED pause, logging rather than
// propagating: the in-memory state is already correct and the row is a
// durability detail. It deletes only a row that still carries this pause's
// at/resume_at, so a fresh row written since (by `corrallm pause`) survives.
func (m *Manager) dropPersisted(p Pause) {
	m.mu.Lock()
	s := m.pauseStore
	m.mu.Unlock()
	if s == nil {
		return
	}
	var resumeMS int64
	if !p.ResumeAt.IsZero() {
		resumeMS = p.ResumeAt.UnixMilli()
	}
	if err := s.DeleteStalePause(p.Key, p.At.UnixMilli(), resumeMS); err != nil {
		slog.Warn("pause: delete failed", "target", p.Key, "err", err)
	}
}

// pauseByKey is the one lookup every read goes through. An expired pause is
// retired here, which is what makes a resume time take effect without a timer.
func (m *Manager) pauseByKey(key string) (Pause, bool) {
	m.mu.Lock()
	p, ok, gone, owed := m.lookupPause(key, time.Now())
	m.mu.Unlock()
	if owed {
		m.dropPersisted(gone)
	}
	return p, ok
}

// PauseOf returns the pause keeping a served model out of service, or false.
// For an extension-hosted model that is its EXTENSION's pause — one process,
// one pause, so every sibling reports the same thing.
func (m *Manager) PauseOf(model string) (Pause, bool) {
	return m.pauseByKey(m.procKey(model))
}

// PauseOfExtension returns an extension's pause, or false.
func (m *Manager) PauseOfExtension(ext string) (Pause, bool) {
	return m.pauseByKey(extPrefix + ext)
}

// IsPaused is the hot-path predicate behind candidate filtering.
func (m *Manager) IsPaused(model string) bool {
	_, ok := m.PauseOf(model)
	return ok
}

// Pauses lists every active pause, sorted by key.
func (m *Manager) Pauses() []Pause {
	now := time.Now()
	m.mu.Lock()
	out := make([]Pause, 0, len(m.paused))
	var owed []Pause
	for key, p := range m.paused {
		if p.Expired(now) {
			delete(m.paused, key)
			owed = append(owed, p)
			continue
		}
		out = append(out, p)
	}
	m.mu.Unlock()
	for _, p := range owed {
		m.dropPersisted(p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// PauseResult reports what a pause actually did to the running process.
type PauseResult struct {
	// Target is the process key that was paused — "extension:<name>" when the
	// model asked for is hosted, so the caller can tell the operator that more
	// than the model they named went out of service.
	Target string
	// Affected lists every served model this pause took out of service. One
	// entry for an ordinary model; all of them for an extension.
	Affected []string
	// Evicted is how many processes went immediately (0 if nothing was
	// resident, or if it is draining in-flight work instead).
	Evicted int
	// Draining is true when in-flight requests are being finished before the
	// process goes.
	Draining bool
	// Skipped explains why the process is still up despite the pause. Empty
	// when there was nothing in the way.
	Skipped string
}

// PauseModel takes a model out of service: it will not be spawned by a request,
// a lane fall-through, an explicit load, or boot preload until it is unpaused or
// resumeAt passes. Its running process is unloaded — draining in-flight work
// rather than killing it, exactly like UnloadModel.
//
// An extension-hosted model pauses its whole EXTENSION, taking every sibling
// with it, because they are one process (see Pause). The result names what was
// actually affected so the caller can say so.
//
// resumeAt must be in the future; zero means indefinite.
func (m *Manager) PauseModel(model, reason string, resumeAt time.Time) (PauseResult, error) {
	cfg := m.config()
	if cfg == nil {
		return PauseResult{}, fmt.Errorf("unknown model %q", model)
	}
	if _, ok := cfg.Models[model]; !ok {
		return PauseResult{}, fmt.Errorf("unknown model %q", model)
	}
	return m.pauseKey(m.procKey(model), reason, resumeAt)
}

// PauseExtension takes an extension out of service, addressed by its own name
// rather than by one of the models it happens to provide. Every model it
// provides is refused for as long as it holds.
func (m *Manager) PauseExtension(ext, reason string, resumeAt time.Time) (PauseResult, error) {
	cfg := m.config()
	if cfg == nil {
		return PauseResult{}, fmt.Errorf("unknown extension %q", ext)
	}
	if _, ok := cfg.Extensions[ext]; !ok {
		return PauseResult{}, fmt.Errorf("unknown extension %q", ext)
	}
	return m.pauseKey(extPrefix+ext, reason, resumeAt)
}

// pauseKey is the shared body: record the order, persist it, unload the process.
//
// Unlike UnloadModel this does NOT refuse a persistent (pinned) process. A pin
// says "keep this warm under memory pressure", which is a scheduling
// preference; a pause is an explicit operator order, and honouring the pin
// would make pausing a pinned model a no-op — the one case where an operator
// most needs it to work. (oidio is pinned, so without this, pausing any audio
// model would do nothing at all.)
func (m *Manager) pauseKey(key, reason string, resumeAt time.Time) (PauseResult, error) {
	now := time.Now()
	if !resumeAt.IsZero() && !resumeAt.After(now) {
		return PauseResult{}, fmt.Errorf("resume time %s is not in the future", resumeAt.Format(time.RFC3339))
	}

	// One pause operation at a time, so SyncPauses (which reads the rows) never
	// interleaves with the row-then-memory update below.
	m.pauseOps.Lock()
	defer m.pauseOps.Unlock()

	p := Pause{Key: key, Reason: reason, At: now, ResumeAt: resumeAt}
	m.mu.Lock()
	s := m.pauseStore
	m.mu.Unlock()

	// ROW FIRST, and a failed write fails the pause. A pause that exists only
	// in memory would be lifted by the next reload (SyncPauses treats "no row"
	// as "unpaused") and lost on restart, so it must not exist.
	if s != nil {
		var resumeMS int64
		if !resumeAt.IsZero() {
			resumeMS = resumeAt.UnixMilli()
		}
		if err := s.SavePause(key, reason, now.UnixMilli(), resumeMS); err != nil {
			return PauseResult{}, fmt.Errorf("pause not applied: could not persist it: %w", err)
		}
	}
	m.mu.Lock()
	if m.paused == nil {
		m.paused = map[string]Pause{}
	}
	m.paused[key] = p
	m.mu.Unlock()

	res := PauseResult{Target: key, Affected: m.ServedBy(key)}
	slog.Info("pause: paused", "target", key, "models", res.Affected, "reason", reason, "until", resumeAt)

	n, err := m.unloadKey(key, p.Label(), true, "pause:"+reason)
	if err != nil {
		// unloadKey's only remaining error with force is "already draining"; a
		// pause must not fail because an unload was already underway.
		res.Skipped = err.Error()
		return res, nil
	}
	if n == 0 {
		// Either it was not resident, or it went to draining. Distinguish so the
		// operator knows whether the GPU is free yet.
		m.mu.Lock()
		proc := m.procs[key]
		m.mu.Unlock()
		if proc != nil && proc.Draining() {
			res.Draining = true
		}
	}
	res.Evicted = n
	return res, nil
}

// ServedBy lists the served models a process key covers, sorted. One entry for
// an ordinary model; every provided model for an extension.
func (m *Manager) ServedBy(key string) []string {
	if ext, ok := strings.CutPrefix(key, extPrefix); ok {
		if cfg := m.config(); cfg != nil {
			return cfg.ExtensionModels(ext)
		}
		return nil
	}
	return []string{key}
}

// UnpauseModel lifts the pause covering a model — which for a hosted model is
// its extension's, so every sibling comes back with it. It reports whether
// anything was actually paused.
func (m *Manager) UnpauseModel(ctx context.Context, model string) (bool, error) {
	cfg := m.config()
	if cfg == nil {
		return false, fmt.Errorf("unknown model %q", model)
	}
	if _, ok := cfg.Models[model]; !ok {
		return false, fmt.Errorf("unknown model %q", model)
	}
	return m.unpauseKey(ctx, m.procKey(model))
}

// UnpauseExtension returns an extension to service, addressed by its own name.
func (m *Manager) UnpauseExtension(ctx context.Context, ext string) (bool, error) {
	cfg := m.config()
	if cfg == nil {
		return false, fmt.Errorf("unknown extension %q", ext)
	}
	if _, ok := cfg.Extensions[ext]; !ok {
		return false, fmt.Errorf("unknown extension %q", ext)
	}
	return m.unpauseKey(ctx, extPrefix+ext)
}

// unpauseKey clears a pause and re-warms the process if it is pinned, since
// nothing else will ever ask for a pinned process by name — Preload is the only
// thing that loads one, and it already ran at boot.
func (m *Manager) unpauseKey(ctx context.Context, key string) (bool, error) {
	m.pauseOps.Lock()
	defer m.pauseOps.Unlock()
	m.mu.Lock()
	_, was := m.paused[key]
	s := m.pauseStore
	m.mu.Unlock()
	if !was {
		return false, nil
	}
	// Row first: if it cannot be removed the pause stays, in memory and on
	// disk alike, rather than coming back at the next reload or restart.
	if s != nil {
		if err := s.DeletePause(key); err != nil {
			return false, fmt.Errorf("unpause not applied: could not remove the stored pause: %w", err)
		}
	}
	m.mu.Lock()
	delete(m.paused, key)
	m.mu.Unlock()
	slog.Info("pause: resumed", "target", key)
	m.repin(ctx, key)
	return true, nil
}

// repin re-warms a pinned process whose pause just lifted. Best-effort and
// asynchronous: a failure is logged exactly as Preload's is, and must not make
// the unpause itself fail.
func (m *Manager) repin(ctx context.Context, key string) {
	cfg := m.config()
	if cfg == nil {
		return
	}
	// Any model of an extension reaches the same process, and Effective()
	// overlays the extension's cmd/persistence onto it — so one served name is
	// enough to warm either kind of process.
	served := m.ServedBy(key)
	if len(served) == 0 {
		return
	}
	name := served[0]
	mdl, ok := cfg.Effective(name)
	// Disabled included: EnsureReady refuses it anyway, but going that far
	// would log a "re-pin failed" warning for a model nobody expects back —
	// resuming a pause on something that has since left the setup is a no-op,
	// not a failure.
	if !ok || !mdl.Persistent || mdl.Disabled || mdl.Cmd == "" {
		return
	}
	// Detach from the caller's context. An unpause arrives on an HTTP request
	// whose context is canceled the instant the response is written, and this
	// re-warm outlives it by design — a cold load takes seconds to minutes.
	// Observed live: the spawn completed anyway (EnsureReady had already
	// started the load goroutine) but the wait was canceled, so every resume of
	// a pinned process logged a failure it had not actually suffered. Values
	// are kept, cancellation is not; Shutdown still reaps the process group.
	ctx = context.WithoutCancel(ctx)
	go func() {
		// Retry, because the first attempt races the teardown of the process
		// this pause just evicted.
		//
		// Eviction is asynchronous (SIGTERM, then up to evictGrace before
		// SIGKILL), so a resume issued seconds after the pause can reach the
		// spawn while the old process still holds a resource the new one needs
		// — a port, or a fixed systemd unit name. Observed live: a backend
		// spawned with `systemd-run --unit=oidio` failed with "Unit oidio.scope
		// was already loaded", exited 1, and the pinned extension stayed down
		// with nothing to retry it, since nothing ever requests a pinned
		// process by name.
		//
		// The window is bounded by evictGrace, so the backoff is sized to
		// outlast it. A model that genuinely cannot start still gives up, and
		// says so once rather than looping.
		delay := time.Second
		for attempt := 1; ; attempt++ {
			_, done, _, err := m.EnsureReady(ctx, name, mdl, nil, nil)
			if err == nil {
				done()
				slog.Info("pause: pinned process reloaded after resume", "target", key, "attempts", attempt)
				return
			}
			// A pause set again while this was retrying wins: the operator's
			// newer decision must not be undone by an older resume's retry.
			if _, paused := m.pauseByKey(key); paused {
				slog.Info("pause: abandoning reload, paused again", "target", key)
				return
			}
			if attempt >= repinAttempts {
				slog.Warn("pause: reload of pinned process after resume failed",
					"target", key, "attempts", attempt, "err", err)
				return
			}
			slog.Info("pause: reload after resume failed, retrying",
				"target", key, "attempt", attempt, "in", delay, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay *= 2
		}
	}()
}

// StartPauseSweeper retires expired pauses in the background until ctx is done.
//
// Reads expire pauses lazily already; this exists so a process that nothing
// requests still comes back at its resume time — see pauseSweepInterval.
func (m *Manager) StartPauseSweeper(ctx context.Context) {
	go func() {
		t := time.NewTicker(pauseSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.sweepPauses(ctx)
			}
		}
	}()
}

// sweepPauses expires timed pauses that have come due and re-warms any pinned
// processes among them.
func (m *Manager) sweepPauses(ctx context.Context) {
	m.pauseOps.Lock()
	defer m.pauseOps.Unlock()
	now := time.Now()
	m.mu.Lock()
	var due []Pause
	for key, p := range m.paused {
		if p.Expired(now) {
			delete(m.paused, key)
			due = append(due, p)
		}
	}
	m.mu.Unlock()
	for _, p := range due {
		m.dropPersisted(p)
		slog.Info("pause: expired, resumed", "target", p.Key)
		m.repin(ctx, p.Key)
	}
}

// SyncPauses makes the in-memory pauses match the durable rows, applying each
// difference the way the API op would. It is the daemon's half of
// `corrallm pause|unpause`, which writes model_pause directly (the admin token
// may be disabled) and then asks for a reload.
//
//   - A row with no live pause (or a different one) becomes a pause. A newly
//     paused process goes through unloadKey with force, exactly as pauseKey:
//     in-flight requests finish, then it goes.
//   - A live pause with no row is lifted and a pinned process re-warmed, as
//     unpauseKey does. The row is already gone, so nothing is deleted.
//   - A row already past its resume time is deleted, not applied.
//
// It holds pauseOps, as every pause operation does, and those write the row
// before memory, so a pause cannot exist without its row (a failed write fails
// the pause). "No row" therefore means "not paused".
func (m *Manager) SyncPauses(ctx context.Context) {
	// Serialized with every other pause operation, which each write the row
	// before memory, so "no row" reliably means "not paused".
	m.pauseOps.Lock()
	defer m.pauseOps.Unlock()
	m.mu.Lock()
	s := m.pauseStore
	m.mu.Unlock()
	if s == nil {
		return
	}
	readAt := time.Now()
	rows, err := s.LoadPauses()
	if err != nil {
		slog.Warn("pause: sync failed, keeping current pauses", "err", err)
		return
	}
	want := make(map[string]Pause, len(rows))
	var stale []Pause
	for _, r := range rows {
		p := Pause{Key: r.Target, Reason: r.Reason, At: time.UnixMilli(r.AtMS)}
		if r.ResumeAtMS > 0 {
			p.ResumeAt = time.UnixMilli(r.ResumeAtMS)
		}
		if p.Expired(readAt) {
			stale = append(stale, p)
			continue
		}
		want[r.Target] = p
	}

	var added, lifted []string
	m.mu.Lock()
	if m.paused == nil {
		m.paused = map[string]Pause{}
	}
	for key, p := range want {
		old, was := m.paused[key]
		m.paused[key] = p
		if !was || old.Expired(readAt) {
			added = append(added, key)
		}
	}
	for key := range m.paused {
		if _, ok := want[key]; !ok {
			delete(m.paused, key)
			lifted = append(lifted, key)
		}
	}
	m.mu.Unlock()
	sort.Strings(added)
	sort.Strings(lifted)

	for _, p := range stale {
		m.dropPersisted(p)
	}
	for _, key := range added {
		p := want[key]
		slog.Info("pause: paused by sync", "target", key, "reason", p.Reason, "until", p.ResumeAt)
		if _, err := m.unloadKey(key, p.Label(), true, "pause:"+p.Reason); err != nil {
			slog.Info("pause: sync unload skipped", "target", key, "why", err)
		}
	}
	for _, key := range lifted {
		slog.Info("pause: resumed by sync", "target", key)
		m.repin(ctx, key)
	}
}
