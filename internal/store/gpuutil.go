package store

import (
	"sort"
	"strings"
)

// ServiceSpan is one served request as the GPU saw it: when its backend was
// working on it, and how its time to first token splits.
//
// activity.ts is stamped when the request ENDS (proxy.log), so the busy span is
// [ts - service, ts], with service = dwell - queued - load: the time a backend
// held the request after admission and after any cold load.
type ServiceSpan struct {
	Served    string
	Placement string
	StartMS   int64 // backend began work (end - service)
	EndMS     int64 // request ended (activity.ts)
	QueuedMS  int64
	LoadMS    int64
	// ActiveTTFTMS is ttfb - queued - load: prompt processing up to the first
	// byte, with corrallm's queue and the cold load taken out. -1 when there is
	// no first-token figure: no ttfb, or a non-streamed reply, whose first byte
	// is the whole answer (ttfb within 100 ms of dwell).
	ActiveTTFTMS int64
	FirstByteMS  int64 // when the first byte reached the caller (epoch ms); 0 when ActiveTTFTMS is -1
}

// ServiceSpans returns every served request in the window (status < 400, some
// backend time), oldest first.
func (s *Store) ServiceSpans(w Window) ([]ServiceSpan, error) {
	wWhere, wArgs := w.ts()
	rows, err := s.db.Query(`
		SELECT served, placement, ts, dwell_ms, queued_ms, load_ms, ttfb_ms
		  FROM activity
		 WHERE `+wWhere+` AND status < 400 AND dwell_ms - queued_ms - load_ms > 0
		 ORDER BY ts`, wArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ServiceSpan
	for rows.Next() {
		var sp ServiceSpan
		var ts, dwell, ttfb int64
		if err := rows.Scan(&sp.Served, &sp.Placement, &ts, &dwell, &sp.QueuedMS, &sp.LoadMS, &ttfb); err != nil {
			return nil, err
		}
		sp.EndMS = ts
		sp.StartMS = ts - (dwell - sp.QueuedMS - sp.LoadMS)
		sp.ActiveTTFTMS = -1
		if ttfb > 0 && dwell-ttfb >= 100 {
			sp.ActiveTTFTMS = max(0, ttfb-sp.QueuedMS-sp.LoadMS)
			sp.FirstByteMS = ts - dwell + ttfb
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// BusyFractions unions the spans and returns, for each of n buckets starting at
// start, the fraction of the bucket at least one span covered, plus the busy
// milliseconds in total. A bucket that runs past now is measured over its
// elapsed part only, so the current bucket is not read as half idle.
//
// The union is what makes this "the GPU was busy", not "requests summed":
// two models on one card serving at once count once.
func BusyFractions(spans []ServiceSpan, start, bucketMS int64, n int, now int64) (frac []float64, busyMS int64) {
	frac = make([]float64, n)
	if n == 0 || bucketMS <= 0 {
		return frac, 0
	}
	iv := make([][2]int64, 0, len(spans))
	for _, sp := range spans {
		if sp.EndMS > sp.StartMS {
			iv = append(iv, [2]int64{sp.StartMS, sp.EndMS})
		}
	}
	sort.Slice(iv, func(i, j int) bool { return iv[i][0] < iv[j][0] })
	end := min(start+int64(n)*bucketMS, now)
	busy := make([]int64, n)
	add := func(a, b int64) {
		a, b = max(a, start), min(b, end)
		for a < b {
			i := (a - start) / bucketMS
			be := start + (i+1)*bucketMS
			seg := min(b, be) - a
			busy[i] += seg
			busyMS += seg
			a += seg
		}
	}
	var cur [2]int64
	open := false
	for _, v := range iv {
		if open && v[0] <= cur[1] {
			cur[1] = max(cur[1], v[1])
			continue
		}
		if open {
			add(cur[0], cur[1])
		}
		cur, open = v, true
	}
	if open {
		add(cur[0], cur[1])
	}
	for i := range busy {
		span := min(bucketMS, end-(start+int64(i)*bucketMS))
		if span > 0 {
			frac[i] = float64(busy[i]) / float64(span)
		}
	}
	return frac, busyMS
}

// Level is a weighted interval: something that holds Weight units over
// [StartMS, EndMS) — a request in flight (weight 1), a loaded backend's
// admission slots (weight maxConcurrent).
type Level struct {
	StartMS, EndMS int64
	Weight         float64
}

// Levels sums overlapping intervals and returns, for each of n buckets starting
// at start, the time-weighted mean of the sum and its highest value. As in
// BusyFractions, a bucket that runs past now is measured over its elapsed part.
// Where one interval ends at the instant another starts, the two are not
// counted together: the end is taken first.
func Levels(iv []Level, start, bucketMS int64, n int, now int64) (mean, peak []float64) {
	mean, peak = make([]float64, n), make([]float64, n)
	if n == 0 || bucketMS <= 0 {
		return mean, peak
	}
	end := min(start+int64(n)*bucketMS, now)
	type edge struct {
		t int64
		d float64
	}
	edges := make([]edge, 0, 2*len(iv))
	for _, v := range iv {
		if v.EndMS > v.StartMS && v.Weight != 0 {
			edges = append(edges, edge{v.StartMS, v.Weight}, edge{v.EndMS, -v.Weight})
		}
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].t != edges[j].t {
			return edges[i].t < edges[j].t
		}
		return edges[i].d < edges[j].d
	})
	weighted := make([]float64, n)
	spread := func(a, b int64, level float64) {
		a, b = max(a, start), min(b, end)
		for a < b {
			i := (a - start) / bucketMS
			be := start + (i+1)*bucketMS
			seg := min(b, be) - a
			weighted[i] += level * float64(seg)
			peak[i] = max(peak[i], level)
			a += seg
		}
	}
	level, at := 0.0, start
	for _, e := range edges {
		if e.t > at {
			spread(at, e.t, level)
			at = e.t
		}
		level += e.d
	}
	spread(at, end, level)
	for i := range weighted {
		if span := min(bucketMS, end-(start+int64(i)*bucketMS)); span > 0 {
			mean[i] = weighted[i] / float64(span)
		}
	}
	return mean, peak
}

// Resident is one backend process's life: loaded from StartMS until EndMS.
type Resident struct {
	Model, Server  string
	StartMS, EndMS int64
}

// Residents rebuilds backend lives from lifecycle events (oldest first, as
// BackendEvents returns them). A start or adopt opens an instance, a stop
// closes it. An instance still open runs to now. A failed start opens nothing,
// and a start of an instance already stopped is ignored (a crash's stop can be
// stamped first). An instance never stopped — corrallm or its agent went
// down — is closed when its model next starts on the same server, so one
// model's slots are never counted twice, or when an instance of a newer agent
// life shows up on the same agent: instance ids read "<agent>#b<n>-<life>",
// and a restarted agent's children are gone.
func Residents(events []BackendEvent, now int64) []Resident {
	type key struct{ model, server string }
	open := map[string]*Resident{}
	latest := map[key]string{}
	stopped := map[string]bool{}
	var out []Resident
	closeAt := func(inst string, t int64) {
		if r, ok := open[inst]; ok {
			r.EndMS = max(t, r.StartMS)
			out = append(out, *r)
			delete(open, inst)
		}
	}
	lives := map[string]string{} // agent -> its latest life seen
	for _, e := range events {
		if agent, life, ok := agentLife(e.Instance); ok && lives[agent] != life {
			if lives[agent] != "" {
				for inst := range open {
					if a, l, ok := agentLife(inst); ok && a == agent && l != life {
						closeAt(inst, e.TS)
					}
				}
			}
			lives[agent] = life
		}
		switch e.Kind {
		case "start", "adopt":
			if !e.OK || stopped[e.Instance] {
				continue
			}
			if _, ok := open[e.Instance]; ok {
				continue
			}
			k := key{e.Model, e.Server}
			if prev, ok := latest[k]; ok && prev != e.Instance {
				closeAt(prev, e.TS)
			}
			latest[k] = e.Instance
			open[e.Instance] = &Resident{Model: e.Model, Server: e.Server, StartMS: e.TS}
		case "stop":
			stopped[e.Instance] = true
			closeAt(e.Instance, e.TS)
		}
	}
	for _, r := range open {
		r.EndMS = max(now, r.StartMS)
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartMS < out[j].StartMS })
	return out
}

// agentLife splits an instance id "<agent>#b<n>-<life>" into the agent and the
// life it was started in. ok is false for any other shape.
func agentLife(inst string) (agent, life string, ok bool) {
	hash := strings.LastIndexByte(inst, '#')
	dash := strings.LastIndexByte(inst, '-')
	if hash < 0 || dash < hash || dash == len(inst)-1 {
		return "", "", false
	}
	return inst[:hash], inst[dash+1:], true
}
