package store

import (
	"math"
	"strconv"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Overlapping spans count once; a span across a bucket edge splits; the
// current bucket is measured over its elapsed part.
func TestBusyFractions(t *testing.T) {
	spans := []ServiceSpan{
		{StartMS: 0, EndMS: 400},
		{StartMS: 200, EndMS: 600}, // overlaps the first: union 0..600
		{StartMS: 900, EndMS: 1300},
		{StartMS: 2100, EndMS: 2200}, // in the third bucket, which ends at now=2500
	}
	frac, busy := BusyFractions(spans, 0, 1000, 3, 2500)
	want := []float64{0.7, 0.3, 0.2} // 600+100 of 1000; 300 of 1000; 100 of 500 elapsed
	for i := range want {
		if !near(frac[i], want[i]) {
			t.Errorf("bucket %d: %v, want %v", i, frac[i], want[i])
		}
	}
	if busy != 1100 {
		t.Errorf("busy %d ms, want 1100", busy)
	}
}

// Spans outside the axis are clipped, not counted.
func TestBusyFractionsClips(t *testing.T) {
	frac, busy := BusyFractions([]ServiceSpan{{StartMS: -500, EndMS: 500}, {StartMS: 1800, EndMS: 2600}}, 0, 1000, 2, 5000)
	if !near(frac[0], 0.5) || !near(frac[1], 0.2) || busy != 700 {
		t.Errorf("got %v busy %d, want [0.5 0.2] busy 700", frac, busy)
	}
}

// ts is the END stamp: the span runs back from it by dwell - queued - load,
// and active TTFT drops the queue and load. A non-streamed reply (first byte
// at the end) has no first-token figure.
func TestServiceSpans(t *testing.T) {
	st := payloadStore(t)
	for _, a := range []Activity{
		{TS: 10_000, Served: "m", Path: "/v1/chat/completions", Status: 200, DwellMS: 5000, QueuedMS: 1000, LoadMS: 500, TTFBMs: 2000},
		{TS: 20_000, Served: "m", Path: "/v1/chat/completions", Status: 200, DwellMS: 3000, TTFBMs: 2950},
		{TS: 30_000, Served: "m", Path: "/v1/chat/completions", Status: 429, DwellMS: 10},
	} {
		if err := st.InsertActivity(a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ServiceSpans(Window{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d spans, want 2 (the 429 is not served)", len(got))
	}
	a := got[0]
	if a.StartMS != 6500 || a.EndMS != 10_000 || a.ActiveTTFTMS != 500 || a.FirstByteMS != 7000 {
		t.Errorf("streamed span: %+v", a)
	}
	if got[1].ActiveTTFTMS != -1 {
		t.Errorf("non-streamed reply got a first-token figure: %+v", got[1])
	}
}

// Overlapping intervals add up; the mean is time-weighted, the peak is the
// highest sum; one ending as another starts is not counted with it; a level
// that started before the axis carries in; the current bucket is measured over
// its elapsed part.
func TestLevels(t *testing.T) {
	iv := []Level{
		{StartMS: -500, EndMS: 500, Weight: 1}, // carries in
		{StartMS: 250, EndMS: 750, Weight: 1},  // 2 at once over 250..500
		{StartMS: 500, EndMS: 1000, Weight: 1}, // starts as the first ends: still 2, not 3
		{StartMS: 2100, EndMS: 2300, Weight: 4},
	}
	mean, peak := Levels(iv, 0, 1000, 3, 2500)
	// bucket 0: 1×250 + 2×250 + 2×250 + 1×250 = 1500 over 1000
	wantMean := []float64{1.5, 0, 1.6} // bucket 2: 4×200 over 500 elapsed
	wantPeak := []float64{2, 0, 4}
	for i := range wantMean {
		if !near(mean[i], wantMean[i]) || !near(peak[i], wantPeak[i]) {
			t.Errorf("bucket %d: mean %v peak %v, want %v %v", i, mean[i], peak[i], wantMean[i], wantPeak[i])
		}
	}
}

// A start opens, a stop closes; an open instance runs to now; a failed start
// opens nothing; a stop stamped before its own start keeps it closed; an
// instance never stopped closes when its model starts again on that server.
func TestResidents(t *testing.T) {
	ev := []BackendEvent{
		{TS: 100, Model: "a", Server: "s", Instance: "a1", Kind: "start", OK: true},
		{TS: 150, Model: "a", Server: "s", Instance: "a1", Kind: "adopt", OK: true}, // same life
		{TS: 200, Model: "a", Server: "s", Instance: "a1", Kind: "stop", OK: true},
		{TS: 300, Model: "b", Server: "s", Instance: "b1", Kind: "start", OK: false},
		{TS: 400, Model: "c", Server: "s", Instance: "c1", Kind: "stop", OK: true},
		{TS: 400, Model: "c", Server: "s", Instance: "c1", Kind: "start", OK: true},
		{TS: 500, Model: "a", Server: "s", Instance: "a2", Kind: "start", OK: true}, // never stopped
		{TS: 700, Model: "a", Server: "s", Instance: "a3", Kind: "start", OK: true},
	}
	got := Residents(ev, 1000)
	want := []Resident{
		{Model: "a", Server: "s", StartMS: 100, EndMS: 200},
		{Model: "a", Server: "s", StartMS: 500, EndMS: 700},
		{Model: "a", Server: "s", StartMS: 700, EndMS: 1000},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
}

// A restarted agent's children are gone: an instance of an older life closes
// when the agent's next life shows up, even with no stop and no restart of
// that model.
func TestResidentsAgentLife(t *testing.T) {
	ev := []BackendEvent{
		{TS: 100, Model: "a", Server: "s", Instance: "h:1#b5-old", Kind: "start", OK: true},
		{TS: 200, Model: "b", Server: "s", Instance: "h:1#b6-old", Kind: "start", OK: true},
		{TS: 300, Model: "a", Server: "s", Instance: "h:1#b6-old", Kind: "adopt", OK: true}, // same life: nothing closes
		{TS: 400, Model: "c", Server: "s", Instance: "other#b1-x", Kind: "start", OK: true}, // another agent
		{TS: 500, Model: "b", Server: "s", Instance: "h:1#b1-new", Kind: "start", OK: true},
	}
	got := Residents(ev, 1000)
	ends := map[string]int64{}
	for _, r := range got {
		ends[r.Model+"@"+itoa(r.StartMS)] = r.EndMS
	}
	want := map[string]int64{"a@100": 500, "b@200": 500, "c@400": 1000, "b@500": 1000}
	for k, v := range want {
		if ends[k] != v {
			t.Errorf("%s ends %d, want %d (all: %+v)", k, ends[k], v, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %+v", got)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
