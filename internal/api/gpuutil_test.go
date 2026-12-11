package api

import (
	"context"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/store"
)

// Two models on one pool serving at once count once toward busy; a model with
// no pool (a pure proxy) is left out; TTFT splits into queue and active.
func TestGPUUtilization(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now().UnixMilli()
	for _, a := range []store.Activity{
		// big: served now-60s..now-30s (30 s), ttfb 12 s of which 10 s queued.
		{TS: now - 30_000, Served: "big", Path: "/v1/chat/completions", Status: 200, DwellMS: 40_000, QueuedMS: 10_000, TTFBMs: 12_000},
		// small, same pool, overlapping now-50s..now-40s: adds nothing to busy.
		{TS: now - 40_000, Served: "small", Path: "/v1/chat/completions", Status: 200, DwellMS: 10_000, TTFBMs: 1_000},
		{TS: now - 20_000, Served: "remote", Path: "/v1/chat/completions", Status: 200, DwellMS: 5_000, TTFBMs: 500},
	} {
		if err := st.InsertActivity(a); err != nil {
			t.Fatal(err)
		}
	}
	// big (4 slots) loaded the whole hour; small (1 slot, the default) only
	// from now-55s; a lease, not a configured model, adds nothing.
	for _, e := range []store.BackendEvent{
		{TS: now - 2*3600_000, Model: "big", Server: "box1", Instance: "b1", Kind: "start", OK: true},
		{TS: now - 55_000, Model: "small", Server: "box1", Instance: "s1", Kind: "start", OK: true},
		{TS: now - 55_000, Model: "lease:x", Server: "box1", Instance: "l1", Kind: "start", OK: true},
	} {
		if err := st.InsertBackendEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Models: map[string]config.Model{
		"big":    {Server: "box1", Pool: "gpu0", Cmd: "x", MaxConcurrent: 4},
		"small":  {Server: "box1", Pool: "gpu0", Cmd: "x"},
		"remote": {},
	}}
	h := &Handlers{Store: st, Cfg: cfg}
	out, err := h.GPUUtilization(context.Background(), &GPUUtilizationInput{WindowHours: 1, BucketMinutes: 60})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Body.Pools) != 1 {
		t.Fatalf("pools %+v, want only box1/gpu0", out.Body.Pools)
	}
	p := out.Body.Pools[0]
	if p.Server != "box1" || p.Pool != "gpu0" || len(p.Models) != 2 {
		t.Errorf("pool %+v", p)
	}
	var busy float64
	for _, b := range p.Busy {
		busy += b
	}
	if busy <= 0 {
		t.Errorf("no busy share: %v", p.Busy)
	}
	var peakServing, slots int64
	for i := range p.Slots {
		peakServing = max(peakServing, p.ServingPeak[i])
		slots = max(slots, p.Slots[i])
	}
	if peakServing != 2 || slots != 5 {
		t.Errorf("serving peak %d slots %d, want 2 in flight of 5 loaded", peakServing, slots)
	}
	if p.TTFTCount != 2 || p.QueueMSAvg != 5_000 || p.ActiveMSAvg != 1_500 {
		t.Errorf("ttft count %d queue %v active %v, want 2 / 5000 / 1500", p.TTFTCount, p.QueueMSAvg, p.ActiveMSAvg)
	}
	// Per model: big has 4 slots, one request held one, one waited 10 s;
	// small has 1 slot and one request; remote has no pool and no row.
	byModel := map[string]ModelSlotUsage{}
	for _, u := range out.Body.SlotUsage {
		byModel[u.Model] = u
	}
	if len(byModel) != 2 {
		t.Fatalf("slot usage %+v, want big and small only", out.Body.SlotUsage)
	}
	if b := byModel["big"]; b.SlotsMax != 4 || b.PeakServing != 1 || b.PeakWaiting != 1 || b.ServingMean <= 0 {
		t.Errorf("big %+v, want 4 slots, peak 1 serving, peak 1 waiting", b)
	}
	if s := byModel["small"]; s.SlotsMax != 1 || s.PeakServing != 1 || s.PeakWaiting != 0 {
		t.Errorf("small %+v, want 1 slot, peak 1 serving, none waiting", s)
	}
	if out.Body.SlotUsage[0].Model != "big" {
		t.Errorf("busiest first: %s", out.Body.SlotUsage[0].Model)
	}
}
