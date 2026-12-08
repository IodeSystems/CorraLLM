package toolchain

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

// fakeHolds is a HoldLookup a test drives directly: a hold stood by hand, or
// not. It returns whatever it was given without judging expiry — that judgement
// is the watcher's, and these tests are where it is checked.
type fakeHolds struct {
	mu       sync.Mutex
	standing *ToolHold
	asked    int
}

func (f *fakeHolds) ToolHoldStanding(context.Context, string, string) (ToolHold, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if f.standing == nil {
		return ToolHold{}, false, nil
	}
	return *f.standing, true, nil
}

func (f *fakeHolds) take(h ToolHold) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.standing = &h
}

// consults is how many times the watcher asked whether a hold stood.
func (f *fakeHolds) consults() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked
}

// dailySlot is the watcher every hold test drives: one tool, one host, a 06:00
// slot, and a clock the test moves by hand.
func dailySlot(t *testing.T, check string) (*Watcher, *watchRunner, *fakeHolds, *time.Time) {
	t.Helper()
	r := newWatchRunner(driftingAnswers())
	cfg := watchCfg(check, true, config.ToolHost{})
	tl := cfg.Tools["llama.cpp"]
	tl.RebuildAt = "06:00"
	cfg.Tools["llama.cpp"] = tl
	w, _ := newWatcher(cfg, r)
	holds := &fakeHolds{}
	w.Holds = holds
	loc := time.FixedZone("PST", -8*3600)
	now := time.Date(2026, 11, 6, 6, 1, 0, 0, loc) // 1h01m into the window
	w.Now = func() time.Time { return now }
	return w, r, holds, &now
}

// The unchanged path: a watcher that consults holds and finds none swaps at the
// slot exactly as before the feature existed. This is TestRebuildAtWaitsForIts
// DailySlot with a hold lookup wired in, and it fails if the watcher stops
// asking — a nil-Holds shortcut would build without consulting anything.
func TestRebuildAtSwapsWhenNoHoldStands(t *testing.T) {
	w, r, holds, now := dailySlot(t, "6h")

	// Before the slot: drift is found, nothing builds.
	early := time.Date(2026, 11, 6, 5, 0, 0, 0, now.Location())
	*now = early
	w.CheckDue(context.Background())
	noBuild(t, r, "05:00 is outside the 06:00 slot; nothing should build")

	*now = time.Date(2026, 11, 6, 6, 1, 0, 0, now.Location())
	w.CheckDue(context.Background())
	if r.saw(VerbUpstream) != 2 {
		t.Fatalf("the slot should make the check due even though check: 6h has not elapsed; upstream asked %d times",
			r.saw(VerbUpstream))
	}
	if !waitForBuild(t, r) {
		t.Fatal("no hold standing at the daily slot: the scheduled build should have started")
	}
	if n := holds.consults(); n == 0 {
		t.Fatal("the watcher never asked whether a hold stood; the daily slot must be gated on it, not merely unbuilt")
	}
}

// A hold standing when the slot arrives defers the swap. The survey still runs
// — the daemon keeps looking — but no build starts, and a second check inside
// the same window starts nothing either.
func TestHeldSlotDoesNotSwap(t *testing.T) {
	w, r, holds, now := dailySlot(t, "1m")
	// A benchmark ~20 h long: the hold outlives today's slot and the next day's.
	holds.take(ToolHold{Holder: "bench-driver", Reason: "dun-vs-pi TB2", ExpiresAt: now.Add(48 * time.Hour)})

	w.CheckDue(context.Background())
	noBuild(t, r, "a hold stands on the tool: the daily slot must not swap the engine mid-benchmark")
	if n := r.saw(VerbUpstream); n != 1 {
		t.Fatalf("the check should still survey and report drift; upstream asked %d times", n)
	}

	// A second check inside the same slot: still held, still nothing built.
	*now = now.Add(30 * time.Minute)
	w.CheckDue(context.Background())
	time.Sleep(300 * time.Millisecond)
	if n := r.saw(VerbBuild); n != 0 {
		t.Fatalf("still held inside the same slot: want 0 builds, got %d", n)
	}
	if r.saw(VerbUpstream) != 2 {
		t.Fatalf("the held slot must still be surveyed; upstream asked %d times", r.saw(VerbUpstream))
	}
	if n := holds.consults(); n < 2 {
		t.Fatalf("the watcher asked about the hold %d times across two checks; it must ask every time", n)
	}
}

// A hold ends on its own. Once its expiry is behind the clock, the next slot's
// swap runs — the deferral did not cost the day's build.
func TestHoldExpiresAndNextSlotSwaps(t *testing.T) {
	w, r, holds, now := dailySlot(t, "1m")
	// Taken for a benchmark that ends before the next day's slot.
	holds.take(ToolHold{Holder: "bench-driver", Reason: "dun-vs-pi TB2", ExpiresAt: now.Add(23 * time.Hour)})

	w.CheckDue(context.Background())
	noBuild(t, r, "the hold stands at today's slot: nothing should swap")

	// The clock passes the expiry, then arrives at the following day's slot. The
	// lookup keeps returning the row it was given — the expiry is judged here,
	// against the watcher's clock, not by the store.
	*now = now.Add(24 * time.Hour)
	w.CheckDue(context.Background())
	if !waitForBuild(t, r) {
		t.Fatal("the hold expired before this slot: the next day's swap should have run")
	}
	if n := r.saw(VerbBuild); n != 1 {
		t.Fatalf("want exactly one build after the hold expired, got %d", n)
	}
}