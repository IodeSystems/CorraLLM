package api

import (
	"context"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/store"
)

// GPUUtilizationInput sets the window and granularity of the GPU utilization series.
type GPUUtilizationInput struct {
	WindowHours   int   `query:"windowHours" default:"24" minimum:"1" maximum:"8760" doc:"Trailing window in hours."`
	BucketMinutes int   `query:"bucketMinutes" default:"15" minimum:"1" maximum:"1440" doc:"Bucket width in minutes."`
	FromMS        int64 `query:"from" doc:"Absolute window start, epoch ms (inclusive). Overrides windowHours."`
	ToMS          int64 `query:"to" doc:"Absolute window end, epoch ms (exclusive). Overrides windowHours."`
}

// PoolUtilization is one GPU pool's busy time and time to first token, per bucket.
type PoolUtilization struct {
	Server  string   `json:"server" doc:"Box the pool is on."`
	Pool    string   `json:"pool" doc:"Device pool (the GPU) the models' weights are placed on."`
	Models  []string `json:"models" doc:"Served models that ran on this pool in the window."`
	BusyPct float64  `json:"busyPct" doc:"Share of the window (elapsed part) at least one request was being served on this pool, 0..1."`
	// Per bucket, aligned to GPUUtilizationOutput.Buckets.
	Busy     []float64 `json:"busy" doc:"Per bucket: share of the bucket at least one request was being served, 0..1."`
	Requests []int64   `json:"requests" doc:"Per bucket: served requests that ENDED in the bucket."`
	// SERVING: busy says at least one request was in flight; these say how
	// many, against how many the models loaded on the card could take at once.
	Serving     []float64 `json:"serving" doc:"Per bucket: mean requests in flight on this pool (time-weighted)."`
	ServingPeak []int64   `json:"servingPeak" doc:"Per bucket: most requests in flight at once."`
	Slots       []int64   `json:"slots" doc:"Per bucket: most admission slots loaded at once — the maxConcurrent of each model whose backend was running on this pool."`
	TTFTN       []int64   `json:"ttftN" doc:"Per bucket: streamed requests whose first byte fell in the bucket — what the ttft* means are over."`
	QueueMS     []float64 `json:"queueMs" doc:"Per bucket: mean time in corrallm's queue before admission, ms."`
	LoadMS      []float64 `json:"loadMs" doc:"Per bucket: mean time waiting for a cold model load, ms."`
	ActiveMS    []float64 `json:"activeMs" doc:"Per bucket: mean active time to first token (prompt processing, after queue and load), ms."`
	// Window totals over the same streamed requests.
	TTFTCount   int64   `json:"ttftCount" doc:"Streamed requests with a first-token figure in the window."`
	QueueMSAvg  float64 `json:"queueMsAvg" doc:"Window mean queue time, ms."`
	ActiveMSAvg float64 `json:"activeMsAvg" doc:"Window mean active time to first token, ms."`
	TTFTMSP90   int64   `json:"ttftMsP90" doc:"Window 90th percentile of total time to first token (queue + load + active), ms."`
	ActiveMSP90 int64   `json:"activeMsP90" doc:"Window 90th percentile of active time to first token, ms."`
	TTFTMSP99   int64   `json:"ttftMsP99" doc:"Window 99th percentile of total time to first token, ms."`
	ActiveMSP99 int64   `json:"activeMsP99" doc:"Window 99th percentile of active time to first token, ms."`
	// COMPUTE, MEASURED (P56). busy says a request was in flight; this says the
	// card was running kernels, from the vendor tool sampled every 10 s.
	ComputeN   int64           `json:"computeN" doc:"Utilization samples in the window. 0 means the card reports none (macOS, an old agent) — not a measured 0%."`
	ComputePct float64         `json:"computePct" doc:"Mean sampled compute utilization over the window, percent 0..100."`
	Compute    []ComputeBucket `json:"compute" doc:"Per bucket, aligned to buckets: sampled compute utilization summary."`
}

// ComputeBucket summarises one bucket's utilization samples, in percent.
type ComputeBucket struct {
	N           int64   `json:"n" doc:"Samples in the bucket; 0 means no reading, and the other fields are 0."`
	Open        float64 `json:"open" doc:"First sample, percent."`
	High        float64 `json:"high" doc:"Highest sample, percent."`
	Low         float64 `json:"low" doc:"Lowest sample, percent."`
	Close       float64 `json:"close" doc:"Last sample, percent."`
	Mean        float64 `json:"mean" doc:"Mean of the samples, percent."`
	SlopePerMin float64 `json:"slopePerMin" doc:"Least-squares trend across the bucket, percentage points per minute. 0 under two samples."`
}

// ModelSlotUsage is one local model's admission slots over the window: how
// many it had loaded, how many requests held one, and how many waited for one.
type ModelSlotUsage struct {
	Model string `json:"model" doc:"Served model."`
	// Per bucket, aligned to GPUUtilizationOutput.Buckets.
	Slots       []int64   `json:"slots" doc:"Per bucket: most admission slots loaded at once (the placement's maxConcurrent while its backend ran; 0 while unloaded)."`
	Serving     []float64 `json:"serving" doc:"Per bucket: mean requests holding a slot (time-weighted)."`
	ServingPeak []int64   `json:"servingPeak" doc:"Per bucket: most requests holding a slot at once."`
	Waiting     []float64 `json:"waiting" doc:"Per bucket: mean requests queued in corrallm for a slot (time-weighted)."`
	WaitingPeak []int64   `json:"waitingPeak" doc:"Per bucket: most requests queued at once."`
	// Window summary.
	SlotsMax    int64   `json:"slotsMax" doc:"Most slots loaded at once in the window."`
	ServingMean float64 `json:"servingMean" doc:"Mean requests holding a slot over the window (elapsed part)."`
	PeakServing int64   `json:"peakServing" doc:"Most requests holding a slot at once in the window."`
	PeakWaiting int64   `json:"peakWaiting" doc:"Most requests queued at once in the window."`
}

// GPUUtilizationOutput is a shared time axis plus one series per GPU pool.
type GPUUtilizationOutput struct {
	Body struct {
		BucketMinutes int               `json:"bucketMinutes" doc:"Effective bucket width (may be coarsened)."`
		Buckets       []int64           `json:"buckets" doc:"Bucket start times, unix millis, ascending."`
		Pools         []PoolUtilization `json:"pools" doc:"One entry per GPU pool that served anything or reported utilization in the window, busiest first."`
		SlotUsage     []ModelSlotUsage  `json:"slotUsage" doc:"One entry per local model that had slots loaded or served anything in the window, busiest first. Requests count once they finish; one still running shows when it ends."`
	}
}

// GPUUtilization reports, per GPU pool, how much of the time something was
// being served (the union of request service spans, so two models on one card
// at once count once) and how time to first token splits into corrallm's
// queue, cold load, and active prompt processing.
//
// A request is attributed to the pool of the placement that served it (or the
// model's only placement for rows older than the placement column). Models
// corrallm does not run (pure proxies) have no pool and are left out.
func (h *Handlers) GPUUtilization(_ context.Context, in *GPUUtilizationInput) (*GPUUtilizationOutput, error) {
	now := time.Now().UnixMilli()
	w := windowOf(in.FromMS, in.ToMS, seriesMinutes(in.WindowHours))
	buckets, _, bucketMS := seriesAxis(w, in.BucketMinutes, now)
	spans, err := h.Store.ServiceSpans(w)
	if err != nil {
		return nil, err
	}
	byPool := spansByPool(h.config(), spans)

	out := &GPUUtilizationOutput{}
	out.Body.BucketMinutes = int(bucketMS / 60_000)
	out.Body.Buckets = buckets
	if len(buckets) == 0 {
		return out, nil
	}
	start, n := buckets[0], len(buckets)
	from := w.FromMS
	if from <= 0 || from < start {
		from = start
	}
	to := w.ToMS
	if to <= 0 || to > now {
		to = now
	}
	pos := func(t int64) int {
		if t < start {
			return -1
		}
		i := int((t - start) / bucketMS)
		if i >= n {
			return -1
		}
		return i
	}
	compute, err := h.Store.GPUCompute(store.Window{FromMS: start, ToMS: w.ToMS}, bucketMS)
	if err != nil {
		return nil, err
	}
	computeBy := map[poolKey][]store.GPUComputeRow{}
	for _, c := range compute {
		k := poolKey{c.Server, c.Pool}
		computeBy[k] = append(computeBy[k], c)
		// A card computing with nothing served through corrallm (a bench, a
		// process outside it) still gets a row.
		if _, ok := byPool[k]; !ok {
			byPool[k] = nil
		}
	}
	events, err := h.Store.BackendEvents("", 0, to+1)
	if err != nil {
		return nil, err
	}
	residents := residentSlots(h.config(), store.Residents(events, now))
	slotsBy := map[poolKey][]store.Level{}
	for _, r := range residents {
		slotsBy[r.pool] = append(slotsBy[r.pool], r.Level)
	}
	out.Body.SlotUsage = slotUsage(h.config(), spans, residents, start, to, bucketMS, n, now)
	for k, lv := range slotsBy {
		// A model loaded and idle still gets a row: its slots stood empty.
		inWindow := false
		for _, l := range lv {
			inWindow = inWindow || (l.EndMS > start && l.StartMS < to)
		}
		if _, ok := byPool[k]; !ok && inWindow {
			byPool[k] = nil
		}
	}
	for k, sps := range byPool {
		frac, busyMS := store.BusyFractions(sps, start, bucketMS, n, now)
		inFlight := make([]store.Level, 0, len(sps))
		for _, sp := range sps {
			inFlight = append(inFlight, store.Level{StartMS: sp.StartMS, EndMS: sp.EndMS, Weight: 1})
		}
		serving, servingPeak := store.Levels(inFlight, start, bucketMS, n, now)
		_, slots := store.Levels(slotsBy[k], start, bucketMS, n, now)
		p := PoolUtilization{
			Server: k.server, Pool: k.pool, Busy: frac, Compute: make([]ComputeBucket, n),
			Serving: serving, ServingPeak: toInts(servingPeak), Slots: toInts(slots),
			Requests: make([]int64, n), TTFTN: make([]int64, n),
			QueueMS: make([]float64, n), LoadMS: make([]float64, n), ActiveMS: make([]float64, n),
		}
		if to > from {
			p.BusyPct = float64(busyMS) / float64(to-from)
		}
		models := map[string]bool{}
		var totals, actives []int64
		var qSum, aSum int64
		for _, sp := range sps {
			models[sp.Served] = true
			if i := pos(sp.EndMS); i >= 0 {
				p.Requests[i]++
			}
			if sp.ActiveTTFTMS < 0 {
				continue
			}
			i := pos(sp.FirstByteMS)
			if i < 0 {
				continue
			}
			p.TTFTN[i]++
			p.QueueMS[i] += float64(sp.QueuedMS)
			p.LoadMS[i] += float64(sp.LoadMS)
			p.ActiveMS[i] += float64(sp.ActiveTTFTMS)
			totals = append(totals, sp.QueuedMS+sp.LoadMS+sp.ActiveTTFTMS)
			actives = append(actives, sp.ActiveTTFTMS)
			qSum += sp.QueuedMS
			aSum += sp.ActiveTTFTMS
		}
		for i := range p.TTFTN {
			if c := float64(p.TTFTN[i]); c > 0 {
				p.QueueMS[i] /= c
				p.LoadMS[i] /= c
				p.ActiveMS[i] /= c
			}
		}
		if c := int64(len(totals)); c > 0 {
			p.TTFTCount = c
			p.QueueMSAvg = float64(qSum) / float64(c)
			p.ActiveMSAvg = float64(aSum) / float64(c)
			p.TTFTMSP90, p.TTFTMSP99 = rankP90P99(totals)
			p.ActiveMSP90, p.ActiveMSP99 = rankP90P99(actives)
		}
		var sum float64
		for _, c := range computeBy[k] {
			i := pos(c.BucketTS)
			if i < 0 {
				continue
			}
			p.Compute[i] = ComputeBucket{N: c.N, Open: c.Open, High: c.High, Low: c.Low,
				Close: c.Close, Mean: c.Mean, SlopePerMin: c.SlopePerMin}
			p.ComputeN += c.N
			sum += c.Mean * float64(c.N)
		}
		if p.ComputeN > 0 {
			p.ComputePct = sum / float64(p.ComputeN)
		}
		for m := range models {
			p.Models = append(p.Models, m)
		}
		sort.Strings(p.Models)
		out.Body.Pools = append(out.Body.Pools, p)
	}
	sort.Slice(out.Body.Pools, func(i, j int) bool { return out.Body.Pools[i].BusyPct > out.Body.Pools[j].BusyPct })
	return out, nil
}

// rankP90P99 is the nearest-rank 90th and 99th percentiles. Sorts v.
func rankP90P99(v []int64) (p90, p99 int64) {
	slices.Sort(v)
	at := func(q float64) int64 { return v[min(len(v)-1, int(q*float64(len(v))))] }
	return at(0.9), at(0.99)
}

type poolKey struct{ server, pool string }

func toInts(v []float64) []int64 {
	out := make([]int64, len(v))
	for i, x := range v {
		out[i] = int64(math.Round(x))
	}
	return out
}

// residentSlot is a running backend's admission slots, on its model and pool.
type residentSlot struct {
	model string
	pool  poolKey
	store.Level
}

// residentSlots turns backend lives into admission slots over time: a running
// backend holds its placement's maxConcurrent (the model's when the placement
// sets none, 1 when neither does) on the pool that placement names. Backends of
// models no longer configured, or on no pool (leases, pure proxies), are left
// out.
func residentSlots(cfg *config.Config, rs []store.Resident) []residentSlot {
	var out []residentSlot
	if cfg == nil {
		return out
	}
	for _, r := range rs {
		m, ok := cfg.Models[r.Model]
		if !ok {
			continue
		}
		for _, pl := range m.PlacementList() {
			if pl.Server != r.Server || pl.Pool == "" {
				continue
			}
			slots := pl.MaxConcurrent
			if slots <= 0 {
				slots = m.MaxConcurrent
			}
			if slots <= 0 {
				slots = 1
			}
			out = append(out, residentSlot{r.Model, poolKey{pl.Server, pl.Pool},
				store.Level{StartMS: r.StartMS, EndMS: r.EndMS, Weight: float64(slots)}})
			break
		}
	}
	return out
}

// slotUsage is each local model's slots, requests holding one, and requests
// queued for one, per bucket. Only models corrallm runs on a pool count: a
// remote provider has no slots to fill.
func slotUsage(cfg *config.Config, spans []store.ServiceSpan, residents []residentSlot,
	start, to, bucketMS int64, n int, now int64) []ModelSlotUsage {
	if cfg == nil || n == 0 {
		return nil
	}
	slotsOf := map[string][]store.Level{}
	for _, r := range residents {
		if r.EndMS > start && r.StartMS < to {
			slotsOf[r.model] = append(slotsOf[r.model], r.Level)
		}
	}
	serving := map[string][]store.Level{}
	waiting := map[string][]store.Level{}
	for _, sp := range spans {
		m, ok := cfg.Models[sp.Served]
		if !ok || !hasPool(m) {
			continue
		}
		serving[sp.Served] = append(serving[sp.Served], store.Level{StartMS: sp.StartMS, EndMS: sp.EndMS, Weight: 1})
		if sp.QueuedMS > 0 {
			// Arrival is start - load - queue; the queue ends where the load begins.
			q0 := sp.StartMS - sp.LoadMS - sp.QueuedMS
			waiting[sp.Served] = append(waiting[sp.Served], store.Level{StartMS: q0, EndMS: q0 + sp.QueuedMS, Weight: 1})
		}
	}
	names := map[string]bool{}
	for m := range slotsOf {
		names[m] = true
	}
	for m := range serving {
		names[m] = true
	}
	elapsed := float64(to - start)
	var out []ModelSlotUsage
	for name := range names {
		u := ModelSlotUsage{Model: name}
		_, slots := store.Levels(slotsOf[name], start, bucketMS, n, now)
		mean, peak := store.Levels(serving[name], start, bucketMS, n, now)
		wMean, wPeak := store.Levels(waiting[name], start, bucketMS, n, now)
		u.Slots, u.Serving, u.ServingPeak = toInts(slots), mean, toInts(peak)
		u.Waiting, u.WaitingPeak = wMean, toInts(wPeak)
		var held float64
		for i := range n {
			u.SlotsMax = max(u.SlotsMax, u.Slots[i])
			u.PeakServing = max(u.PeakServing, u.ServingPeak[i])
			u.PeakWaiting = max(u.PeakWaiting, u.WaitingPeak[i])
			b0 := start + int64(i)*bucketMS
			b1 := min(b0+bucketMS, to)
			if b1 > b0 {
				held += mean[i] * float64(b1-b0)
			}
		}
		if elapsed > 0 {
			u.ServingMean = held / elapsed
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServingMean != out[j].ServingMean {
			return out[i].ServingMean > out[j].ServingMean
		}
		return out[i].Model < out[j].Model
	})
	return out
}

func hasPool(m config.Model) bool {
	for _, pl := range m.PlacementList() {
		if pl.Pool != "" {
			return true
		}
	}
	return false
}

// spansByPool groups service spans by the GPU pool that served them: the pool
// of the placement that served the request, or the model's only placement for
// rows older than the placement column. Models corrallm does not run (pure
// proxies) have no pool and are left out.
func spansByPool(cfg *config.Config, spans []store.ServiceSpan) map[poolKey][]store.ServiceSpan {
	byPool := map[poolKey][]store.ServiceSpan{}
	if cfg == nil {
		return byPool
	}
	for _, sp := range spans {
		m, ok := cfg.Models[sp.Served]
		if !ok {
			continue
		}
		pl, ok := m.PlacementNamed(sp.Placement)
		if !ok {
			list := m.PlacementList()
			if len(list) == 0 {
				continue
			}
			pl = list[0]
		}
		if pl.Pool == "" {
			continue
		}
		k := poolKey{pl.Server, pl.Pool}
		byPool[k] = append(byPool[k], sp)
	}
	return byPool
}
