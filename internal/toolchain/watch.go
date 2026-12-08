package toolchain

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

// Watcher is the scheduled drift check.
//
// Everything else in this package answers a question somebody asked. Without
// this, a pin only rots in public: llama.cpp ships several builds a day, and
// "how far behind are we" was answered exclusively by a human opening the
// Tooling panel or running `corrallm tools list`. A pin nobody looks at is a
// pin nobody knows is stale.
//
// CHECKING IS ON BY DEFAULT AND BUILDING IS NOT, and the asymmetry is the whole
// design. A check is one `git ls-remote` per tool — cheap enough that doing it
// unasked is uncontroversial. A build is ten to twenty minutes of every core and
// the GPU, and it REPLACES the binary that resident models are running on. That
// stays a decision somebody makes, per tool, with `rebuild: true`.
type Watcher struct {
	// Reg answers what is installed where. Required.
	Reg *Registry
	// Builder runs an opted-in rebuild. Nil means checks still run and drift is
	// still reported, but nothing is ever built — which is what a daemon with no
	// build slot should do, rather than refusing to check at all.
	Builder *Builder

	// Tick is how often the loop wakes to see what has come due. It is NOT the
	// check interval: that is per tool, from `check:`. Default watchTick.
	Tick time.Duration
	// Now is injectable so a test can drive a 6h cadence without waiting 6h.
	Now func() time.Time
	// Holds answers whether a standing hold defers the swap. Nil means holds
	// are not in play — the daily slot swaps as it always has. A hold is how a
	// benchmark driver keeps an engine from changing under a run it measures.
	Holds HoldLookup

	mu    sync.Mutex
	last  map[string]time.Time // tool -> when it was last checked
	slots map[string]time.Time // tool@host -> the daily slot that started a build
}

// watchTick is how often the loop looks for due tools.
//
// A minute, against check intervals measured in hours: the tick only decides
// how late a check can be, and waking once a minute to compare a few timestamps
// costs nothing. Making it the check interval instead would mean a config
// reload that shortens `check:` does not take effect until the old, longer
// interval has elapsed.
const watchTick = time.Minute

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) tick() time.Duration {
	if w.Tick > 0 {
		return w.Tick
	}
	return watchTick
}

// Run drives the check loop until ctx is cancelled.
//
// The first pass happens one tick in, not immediately at boot. Agents are still
// connecting in the first seconds of a restart, and a check that runs then
// reports "unreachable" for hosts that are merely not up yet — which is a false
// drift alarm in the log every time the daemon restarts.
func (w *Watcher) Run(ctx context.Context) {
	if w.Reg == nil {
		return
	}
	t := time.NewTicker(w.tick())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		w.CheckDue(ctx)
	}
}

// CheckDue runs one pass: every tool whose cadence has elapsed. Exported so a
// test drives it directly rather than racing a ticker.
func (w *Watcher) CheckDue(ctx context.Context) {
	cfg := w.Reg.Cfg()
	if cfg == nil {
		return
	}
	names := make([]string, 0, len(cfg.Tools))
	for name := range cfg.Tools {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		t := cfg.Tools[name]
		every, on := config.CheckIntervalOf(t)
		if !on {
			continue
		}
		// A rebuild slot makes the check due at that time too, or the daily
		// build would wait for whichever 6h check happens to land after it.
		slot, hasSlot := config.RebuildSlot(t, w.now())
		if !w.due(name, every, slot, hasSlot && t.Rebuild) {
			continue
		}
		// Stamped BEFORE the survey, not after. A host behind a VPN can take the
		// probe timeout to answer; stamping afterwards would measure the cadence
		// from the end of a slow check and quietly stretch it.
		w.stamp(name)
		w.checkTool(ctx, name, t)
	}
}

func (w *Watcher) due(tool string, every time.Duration, slot time.Time, hasSlot bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	last, seen := w.last[tool]
	if !seen {
		// Never checked in this process. Due now — a restart is exactly when
		// somebody wants to know what drifted while it was down.
		return true
	}
	if hasSlot && last.Before(slot) {
		return true
	}
	return w.now().Sub(last) >= every
}

func (w *Watcher) stamp(tool string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[string]time.Time{}
	}
	w.last[tool] = w.now()
}

// LastChecked reports when each tool was last checked in this process.
func (w *Watcher) LastChecked() map[string]time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]time.Time, len(w.last))
	for k, v := range w.last {
		out[k] = v
	}
	return out
}

// checkTool surveys one tool across its declared hosts and acts on drift.
//
// Concurrent across hosts for the same reason SurveyAll is: a survey is
// dominated by waiting on machines that may be asleep, and doing them in
// sequence makes one unreachable laptop delay every other host's check.
func (w *Watcher) checkTool(ctx context.Context, name string, t config.Tool) {
	hosts := make([]string, 0, len(t.Hosts))
	for h := range t.Hosts {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)

	states := make([]State, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func(i int, h string) {
			defer wg.Done()
			states[i] = w.Reg.Survey(ctx, name, h)
		}(i, h)
	}
	wg.Wait()

	for _, st := range states {
		w.report(ctx, name, t, st)
	}
}

// report logs what a survey found and starts a rebuild when one is warranted.
func (w *Watcher) report(ctx context.Context, name string, t config.Tool, st State) {
	switch {
	case st.Error != "":
		// A failure to ASK, not a statement about the tool. Logged at info: a
		// laptop that is closed is the common case, and warning about it every
		// six hours trains people to ignore the log.
		slog.Info("tool check could not reach a host",
			"tool", name, "host", st.Host, "err", st.Error)
		return
	case st.Probe != nil && !st.Probe.Present:
		slog.Info("tool is declared but not installed", "tool", name, "host", st.Host)
		return
	case st.Drift == nil:
		return
	case st.Drift.Error != "":
		slog.Info("tool drift check failed", "tool", name, "host", st.Host, "err", st.Drift.Error)
		return
	case !st.Drift.Behind:
		return
	}

	// Drift, demonstrated. Upstream.Behind is false whenever either side is
	// unknown, so reaching here means both revisions were actually established.
	slog.Warn("tool is BEHIND its pin",
		"tool", name, "host", st.Host, "ref", st.Drift.Ref,
		"local", st.Drift.Local, "upstream", st.Drift.RemoteHead,
		"patchesChanged", st.Drift.PatchesChanged, "rebuild", t.Rebuild)

	if !t.Rebuild {
		return
	}
	if st.Adopted {
		// An adopted entry points at an install corrallm does not own — ml-kit's
		// tree, a Homebrew prefix, somebody's checkout. Building there would
		// `git clean -xdf` a directory this daemon was never given.
		slog.Warn("not rebuilding an ADOPTED tool; drift is reported only",
			"tool", name, "host", st.Host)
		return
	}
	if w.Builder == nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !w.mayBuild(ctx, name, t, st) {
		return
	}
	j, err := w.Builder.Start(name, st.Host, false)
	if err != nil {
		// Almost always "a build is already running". Not an error worth
		// escalating: the slot is busy and this tool comes due again.
		slog.Info("scheduled rebuild not started", "tool", name, "host", st.Host, "err", err)
		return
	}
	if slot, ok := config.RebuildSlot(t, w.now()); ok {
		w.takeSlot(name, st.Host, slot)
	}
	slog.Warn("scheduled rebuild STARTED", "tool", name, "host", st.Host, "job", j.ID)
}

// mayBuild applies the three limits on a scheduled build: a standing hold on
// the tool, the daily slot (rebuildAt), and the hold on a commit that was
// already rolled back.
//
// The rollback hold applies with or without a slot. Without it, a commit that
// failed the benchmark is rebuilt, benchmarked and rolled back again at every
// check until upstream moves — each round a ~2.5 min production pause for a
// known answer. It lifts by itself when upstream moves past that commit; a
// manual build is never held.
func (w *Watcher) mayBuild(ctx context.Context, name string, t config.Tool, st State) bool {
	now := w.now()
	// A standing hold comes first because it overrides every reason to build.
	// 2026-12-06: the 04:10 slot swapped basalt mid-benchmark, so a 20 h
	// benchmark's results split at the swap and comparisons across it were
	// confounded. Deferring costs nothing the next slot cannot recover: the
	// build is not started, no slot is taken and no history row is written, so
	// the following slot's swap runs as soon as the hold ends.
	if w.heldBy(ctx, name, st.Host, now) {
		return false
	}
	last, found := w.Builder.LastBuild(ctx, name, st.Host)
	if slot, ok := config.RebuildSlot(t, now); ok {
		next := slot.AddDate(0, 0, 1)
		if now.Sub(slot) > config.RebuildWindow {
			slog.Info("drift found; the scheduled build waits for its daily slot",
				"tool", name, "host", st.Host, "next", next.Format(time.RFC3339))
			return false
		}
		if w.slotTaken(name, st.Host, slot) || (found && !last.StartedAt.Before(slot)) {
			slog.Info("today's scheduled build already ran; the next waits for its daily slot",
				"tool", name, "host", st.Host, "next", next.Format(time.RFC3339))
			return false
		}
	}
	if found && last.Status == "failed" && sameCommit(StampHead(last.Stamp), st.Drift.RemoteHead) {
		// The failure may have been corrallm's own (2026-11-05: a reconcile race
		// reaped the benchmark trial). A different corrallm since then is worth
		// one more attempt; the same corrallm on the same commit is not.
		if last.Runner != w.Builder.Runner {
			slog.Warn("hold lifted: corrallm changed since the rolled-back build; trying the commit again",
				"tool", name, "host", st.Host, "commit", st.Drift.RemoteHead,
				"failedUnder", last.Runner, "now", w.Builder.Runner)
			return true
		}
		slog.Warn("HELD BACK: upstream is still at the commit whose build was rolled back; waiting for a newer one",
			"tool", name, "host", st.Host, "commit", st.Drift.RemoteHead)
		return false
	}
	return true
}

// sameCommit compares two shas that may be abbreviated differently.
func sameCommit(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return strings.HasPrefix(b, a)
}

// heldBy reports a standing hold on the tool: somebody has asked for the
// engine to stay put, and the ask has not expired.
//
// The expiry is judged against w.now() rather than trusted from the lookup.
// The store sweeps expired rows with the real clock, and this daemon may read
// one whose expiry passed a moment ago (or whose row is judged by a clock of
// its own in a test) — a hold that has ended must not keep deferring a slot.
// A hold we cannot READ is not a hold: refusing to build on a store error
// would turn a database hiccup into a silently stopped update channel, so the
// swap proceeds and the failure is logged.
func (w *Watcher) heldBy(ctx context.Context, tool, host string, now time.Time) bool {
	if w.Holds == nil {
		return false
	}
	h, standing, err := w.Holds.ToolHoldStanding(ctx, tool, host)
	if err != nil {
		slog.Warn("could not read the tool hold; building as if none stood",
			"tool", tool, "host", host, "err", err)
		return false
	}
	if !standing || !h.ExpiresAt.After(now) {
		return false
	}
	slog.Info("HELD: a hold stands on the tool; the scheduled swap waits for it to end",
		"tool", tool, "host", host, "heldBy", h.Holder, "reason", h.Reason,
		"until", h.ExpiresAt.Format(time.RFC3339))
	return true
}

// slotTaken and takeSlot remember, in this process, which daily slot already
// started a build. The store says the same across restarts (LastBuild); this
// covers a builder with no store and the moment before its row is written.
func (w *Watcher) slotTaken(tool, host string, slot time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.slots[tool+"@"+host].Before(slot)
}

func (w *Watcher) takeSlot(tool, host string, slot time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.slots == nil {
		w.slots = map[string]time.Time{}
	}
	w.slots[tool+"@"+host] = slot
}
