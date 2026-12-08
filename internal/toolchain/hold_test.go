package toolchain

import (
	"context"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/store"
)

// A hold defers only the SCHEDULED swap. The manual path — `tools build`, and
// whoever drives reg.Build — never consults the hold: with a hold standing on
// the tool, a manual build starts and completes, and leaves the hold standing
// for the schedule to honour.
//
// The test composes the two halves rather than testing either alone: the hold
// lives in the store (proved in internal/store), and the manual path must go on
// ignoring it (this file). The store import here is deliberate — it is the only
// way to make the "as today" claim fail if someone later wires a hold check
// into Registry.Build.
func TestManualBuildIsNeverHeld(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	until := time.Now().Add(20 * time.Hour)
	if _, err := st.TakeToolHold(ctx, "llama.cpp", "box1", "cli (nthalk)", "dun-vs-pi TB2 run", until); err != nil {
		t.Fatal(err)
	}
	// The hold really stands before the build — otherwise the test would pass
	// by proving nothing was held.
	if _, standing, err := st.ToolHoldStanding(ctx, "llama.cpp", "box1"); err != nil || !standing {
		t.Fatalf("fixture hold is not standing: %v", err)
	}

	f := &fakeRunner{answers: map[Verb]any{
		VerbPreflight: Preflight{OK: true, Runnable: true},
		VerbBuild:     Build{OK: true, Head: "abc123", Version: "10380 (abc123)", Seconds: 700},
	}}
	reg := testRegistry(cfgWith(map[string]config.ToolHost{"box1": {}}), f)

	res, err := reg.Build(ctx, "llama.cpp", "box1", false, nil)
	if err != nil {
		t.Fatalf("manual build refused while a hold stands: %v", err)
	}
	if !res.OK || res.Version != "10380 (abc123)" {
		t.Errorf("build did not complete: %+v", res)
	}
	if len(f.calls) != 2 || f.calls[0] != VerbPreflight || f.calls[1] != VerbBuild {
		t.Errorf("manual path asked the host %v, want [preflight build]", f.calls)
	}

	// A manual build ignores the hold; it does not consume it. The hold must
	// still stand for the schedule after the build finishes.
	if _, standing, err := st.ToolHoldStanding(ctx, "llama.cpp", "box1"); err != nil || !standing {
		t.Error("manual build removed or consumed the standing hold")
	}
}