package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/store"
	"github.com/iodesystems/corrallm/internal/toolchain"
)

// `corrallm tools` shows the hold: the tool, who took it, why, and until when.
// This is the composition of the two halves the feature is made of — the hold
// in the store (round-tripped in internal/store) and the rendering over the
// listing's states — so it drives both: a hold is taken through the store API
// and the tools-list rendering runs over SurveyAll-shaped states.
//
// The absence case is asserted too: once the hold is lifted, the same rendering
// shows an empty HOLD column. A column that is always filled proves nothing.
func TestToolsListShowsAStandingHold(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	until := time.Now().Add(20 * time.Hour).Truncate(time.Minute)
	id, err := st.TakeToolHold(ctx, "llama.cpp", "", "cli (nthalk)", "dun-vs-pi TB2 run", until)
	if err != nil {
		t.Fatal(err)
	}

	// SurveyAll-shaped states: one tool on one host, probed, with drift.
	states := []toolchain.State{{
		Tool: "llama.cpp", Host: "box1", Declared: true,
		Probe: &toolchain.Probe{Present: true, Version: "10380 (abc123)", Source: "binary"},
		Drift: &toolchain.Upstream{Ref: "master", RemoteHead: "def4567", Local: "abc123"},
	}}
	cfg := &config.Config{Tools: map[string]config.Tool{
		"llama.cpp": {URL: "https://example.invalid/llama.cpp.git", Ref: "master"},
	}}

	// Positive case: the HOLD cell carries all four facts.
	holds := holdsFor(ctx, st, states, cfg)
	var buf bytes.Buffer
	printToolStates(&buf, states, holds)
	out := buf.String()
	for _, want := range []string{
		"llama.cpp",                // the tool
		"cli (nthalk)",             // who took it
		"dun-vs-pi TB2 run",        // the reason
		until.Format("2006-01-02 15:04"), // the expiry
	} {
		if !strings.Contains(out, want) {
			t.Errorf("tools list missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "held by") {
		t.Errorf("HOLD cell does not read as a hold:\n%s", out)
	}

	// Absence case: lift the hold, and the column goes empty.
	if err := st.CancelToolHold(ctx, id); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	printToolStates(&buf, states, holdsFor(ctx, st, states, cfg))
	out = buf.String()
	if strings.Contains(out, "held") || strings.Contains(out, "dun-vs-pi") {
		t.Errorf("HOLD column still shows the hold after it was lifted:\n%s", out)
	}
}