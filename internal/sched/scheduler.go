// Package sched is corrallm's admission controller. Each backend has a fixed
// number of slots (its concurrency capacity); the scheduler arbitrates those
// slots across priority groups by weighted fairshare, queues or rejects when
// saturated, and always emits informative backoff.
//
// P2 scope: request-count fairshare over per-backend slots, queue + reject
// stages. P5 adds preemption: a higher group whose stage allows `preempt` may
// cooperatively cancel an in-flight slot held by a lower, interruptible group.
// Spill/fall-through (P3) is another exit the request pipeline applies around
// this controller. Default ordering when a stage permits both preempt and spill:
// preempt first, spill (`then`) only if there is no eligible victim.
package sched

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

// ErrPreempted is the cancellation cause set on a request context when its slot
// is reclaimed by a higher-priority group. The proxy distinguishes it from a
// client cancel for logging.
var ErrPreempted = errors.New("preempted by higher-priority group")

// BackpressureError is returned when a request cannot be admitted. It carries
// the structured backoff the edge turns into 429 + Retry-After + headers.
type BackpressureError struct {
	Reason     string        // "rejected" | "queue-timeout" | "spill" | "exhausted"
	RetryAfter time.Duration // suggested wait
	Capacity   int           // backend slots
	InFlight   int           // slots currently in use
	Waiting    int           // queued requests
	// Backend is the backend that refused, so a 429 for a lane is recorded
	// against the rung that turned it away. Set by the proxy's walk, which
	// knows the candidate's name; empty from the scheduler itself.
	Backend string
}

func (e *BackpressureError) Error() string {
	return fmt.Sprintf("backpressure: %s (capacity=%d inflight=%d waiting=%d retry_after=%s)",
		e.Reason, e.Capacity, e.InFlight, e.Waiting, e.RetryAfter)
}

// Done reports a finished request's measured cost so the scheduler can charge it
// against the group's limit budgets (and, with a cost share-currency, its
// fairshare accumulator). Dwell is measured internally from the admit timestamp.
// It is passed to the release func; an unmetered release (e.g. a spill before
// serving) passes none.
type Done struct {
	CostUSD float64
	// SlotInstance and Slot name the llama.cpp slot the request ran on, for
	// slot-aware dequeue (slotpref.go). Empty instance: not known.
	SlotInstance string
	Slot         int
	// SlotSkipMax and SlotSkipWait bound how far that reorder may pass over
	// the normal pick (the model's config; zero: the defaults).
	SlotSkipMax  int
	SlotSkipWait time.Duration
	// PreferUnsettled (slotAwareDequeue) grants an unsettled waiter before one
	// whose conversation lives on another slot (slotpref.go, step b).
	PreferUnsettled bool
}

// Scheduler owns the per-backend admission state. With a config it also enforces
// per-group / per-(group×type) limit budgets over a sliding window; without one
// it is pure request-count fairshare (the P2 behavior).
type Scheduler struct {
	mu       sync.Mutex
	backends map[string]*backendState
	// cfg is swapped wholesale on reload; read via s.config(). Optional (may
	// hold nil): drives limits + share currency.
	cfg     atomic.Pointer[config.Config]
	budgets map[string][]rateEvent // "scope\x00dim" → sliding-window events
	now     func() time.Time       // injectable clock (windows, dwell, decay)

	// maxWait / maxQueueDepth are the BOX-WIDE bounds, and the fallback for any
	// model that does not override them. Read through boundsFor, never directly:
	// a model may carry its own, and the reason it may is that the depth a queue
	// can actually reach is one model's arithmetic, not the box's.
	maxWait       time.Duration // queue wait before a 429 (0 = bounded only by req ctx)
	maxQueueDepth int           // reject once this many already wait on a backend (0 = unbounded)

	// reservations holds short, renewable leases that keep slots free for a lane —
	// backend → lane → lease. A request from lane G sees effective capacity
	// capacity − Σ(slots reserved by lanes ≠ G), so batch backs off and the reserving
	// (interactive) lane gets an already-free slot without preempting.
	reservations map[string]map[string]*reservation
	maxResTTL    time.Duration // cap on a reservation lease (0 = default 5m)

	// Blue-green handoff (handoff.go). draining refuses admission and stops
	// promotion; drainCh is closed by Drain so queued waiters wake and leave.
	// hold, when non-nil, makes Admit wait until ReleaseAdmission closes it.
	draining bool
	drainCh  chan struct{}
	hold     chan struct{}
}

// ewmaAlpha weights the newest service-time sample in the per-backend dwell EWMA
// that drives Retry-After. Higher = more reactive; 0.3 tracks recent load while
// damping single-request spikes.
const ewmaAlpha = 0.3

// rateEvent is one consumption against a limit budget at a point in time.
type rateEvent struct {
	at  time.Time
	amt float64
}

// New constructs a Scheduler with no config: request-count fairshare, no limits.
func New() *Scheduler {
	return &Scheduler{
		backends:     map[string]*backendState{},
		budgets:      map[string][]rateEvent{},
		reservations: map[string]map[string]*reservation{},
		now:          time.Now,
		drainCh:      make(chan struct{}),
	}
}

// NewWithConfig constructs a Scheduler that also enforces the config's limit
// budgets, honors each group's share currency, and applies the queue bounds
// (maxWait / maxQueueDepth) from the scheduler config.
func NewWithConfig(cfg *config.Config) *Scheduler {
	s := New()
	s.cfg.Store(cfg)
	if cfg != nil {
		if d, err := time.ParseDuration(cfg.Scheduler.MaxWait); err == nil && d > 0 {
			s.maxWait = d
		}
		if cfg.Scheduler.MaxQueueDepth > 0 {
			s.maxQueueDepth = cfg.Scheduler.MaxQueueDepth
		}
	}
	return s
}

// isGate reports a provider-wide gate key (config.ProviderGateKey), which
// admits requests a model slot already admitted.
func isGate(key string) bool { return strings.HasPrefix(key, config.ProviderGatePrefix) }

// boundsFor resolves the queue bounds for one model: its own override where it
// has one, the box-wide values otherwise.
//
// Falls back to the scalars rather than re-parsing the global config every call,
// so a Scheduler built by New() (no config — most tests, and the agent path)
// behaves exactly as before.
func (s *Scheduler) boundsFor(model string) (time.Duration, int) {
	maxWait, depth := s.maxWait, s.maxQueueDepth
	cfg := s.config()
	if cfg == nil {
		return maxWait, depth
	}
	if isGate(model) {
		sc := cfg.ProviderSchedulerFor(model)
		if d, err := time.ParseDuration(sc.MaxWait); err == nil && d > 0 {
			maxWait = d
		}
		if sc.MaxQueueDepth > 0 {
			depth = sc.MaxQueueDepth
		}
		return maxWait, depth
	}
	m, ok := cfg.ServedModel(model) // a passthrough model's bounds come from its template
	if !ok || m.Scheduler == nil {
		return maxWait, depth
	}
	if m.Scheduler.MaxWait != "" {
		if d, err := time.ParseDuration(m.Scheduler.MaxWait); err == nil && d > 0 {
			maxWait = d
		}
	}
	if m.Scheduler.MaxQueueDepth > 0 {
		depth = m.Scheduler.MaxQueueDepth
	}
	return maxWait, depth
}

type backendState struct {
	capacity    int
	active      int            // slots in use, foreign included
	foreign     int            // of active, held by another process (SetForeign)
	groupActive map[string]int // in-flight slots per group (request-count numerator)
	slots       []*slot        // active slots, for victim selection
	waiters     []*waiter      // queued, picked by preempt-priority then weighted fairshare
	// share is a per-group decaying accumulator of the group's recent dwell/cost
	// consumption — the fairshare numerator under a dwell|cost share currency.
	share   map[string]float64
	shareAt map[string]time.Time // last update, for exponential decay
	// ewmaDwell is the EWMA of measured service time (seconds) on this backend —
	// the basis for an honest Retry-After. 0 until the first request completes.
	ewmaDwell float64
	// KV-pool admission (kvpool.go). kvPool is the last pool an ask named (0:
	// no ask seen), kvInService the sum of in-service asks, kvPeak its high
	// mark, kvHolds the requests the pool held (kvHoldsUnlogged: since the
	// last log line, kvLogAt).
	kvPool          int
	kvInService     int
	kvPeak          int
	kvHolds         int64
	kvHoldsUnlogged int64
	kvLogAt         time.Time
}

// slot is one in-flight admission. cancel reclaims the request when the slot is
// preempted; preempting marks a slot already chosen as a victim so concurrent
// preemptors don't double-target it.
type slot struct {
	group         string
	backendType   string
	weight        int
	interruptible bool
	currency      string // fairshare currency: requests (default) | dwell | cost
	// since is when this caller's ATTEMPT began — earlier than this request if
	// it is a retry carrying a ticket we minted on an earlier rejection. Zero
	// for a first attempt, which is the majority and behaves as it always has.
	since      time.Time
	admitAt    time.Time
	cancel     context.CancelCauseFunc
	preempting bool
	// priority queues ahead of every normal waiter (see priority.go).
	priority bool
	// hint is the llama.cpp slot this request would rather have (slotpref.go).
	hint *SlotHint
	// kv is the request's expected KV need (kvpool.go); nil: not tracked.
	kv *KVAsk
}

type waiter struct {
	slot    *slot
	preempt bool          // jumps the queue (it freed a slot by preempting)
	ready   chan struct{} // signaled when this waiter is granted a slot
	// bumped is closed when a MORE deserving arrival takes this waiter's queue
	// slot. The queue is a scarce resource, so admission to it follows the same
	// fairshare rule as admission to a slot; without that, arrival order
	// silently outranks priority.
	//
	// bumpErr is built by the displacing arrival, which holds the lock and can
	// therefore price Retry-After off the real queue state. Computing it later
	// from the bumped goroutine would need the lock again and would read a
	// queue that has already moved on.
	bumped  chan struct{}
	bumpErr *BackpressureError
	// queuedAt and skipped bound slot-aware dequeue (slotpref.go).
	queuedAt time.Time
	skipped  int
	// kvHeldAt is when the KV pool first held this waiter (kvpool.go).
	kvHeldAt time.Time
}

// Admit acquires a slot on the named backend for a request in group (with
// weight, interruptible), honoring stage when the backend is saturated. On
// success it returns a release func that MUST be called when the request
// finishes, plus a request context that is canceled (cause ErrPreempted) if the
// slot is later preempted — the caller proxies under it so a preemption aborts
// the upstream stream. On saturation it returns a *BackpressureError.
func (s *Scheduler) Admit(ctx context.Context, backend, backendType string, capacity int, group string, weight int, interruptible bool, stage config.Stage) (release func(...Done), reqCtx context.Context, err error) {
	if weight < 1 {
		weight = 1
	}
	if err := s.awaitHold(ctx); err != nil {
		return nil, nil, err
	}
	reqCtx, cancel := context.WithCancelCause(ctx)
	now := s.now()

	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		cancel(nil)
		return nil, nil, ErrDraining
	}
	bs := s.backends[backend]
	if bs == nil {
		bs = &backendState{capacity: capacity, groupActive: map[string]int{},
			share: map[string]float64{}, shareAt: map[string]time.Time{}}
		s.backends[backend] = bs
	}
	// Capacity can only grow within a process (config reload may raise it).
	if capacity > bs.capacity {
		bs.capacity = capacity
	}
	// Resolved once, here, so both paths that can queue — the preempt waiter and
	// the ordinary one — bound themselves by the same numbers for this model.
	modelMaxWait, modelDepth := s.boundsFor(backend)

	sl := &slot{group: group, backendType: backendType, weight: weight,
		interruptible: interruptible, currency: s.shareCurrency(group), cancel: cancel,
		since: waitingSince(ctx), priority: priorityFrom(ctx), hint: slotHintFrom(ctx), kv: kvAskFrom(ctx)}

	// Over a per-group / per-(group×type) limit budget? Preemption can't free a
	// budget, so an over-budget request advances (spill) if the stage allows,
	// else backs off with the time until the window frees. (Capacity saturation
	// below keeps the full preempt/queue/reject sequence.)
	// A provider gate is a second slot for a request the model already
	// admitted; its budgets were checked and charged there.
	gate := isGate(backend)
	if gate {
		sl.kv = nil // the model's admission counted it; a gate is not a KV pool
	}
	if over, retry := s.overBudgetLocked(now, group, backendType); over && !gate {
		if spills(stage) {
			be := bs.backpressure("spill")
			s.mu.Unlock()
			cancel(nil)
			return nil, nil, be
		}
		be := bs.backpressure("over-budget")
		be.RetryAfter = retry
		s.mu.Unlock()
		cancel(nil)
		return nil, nil, be
	}

	// Effective capacity for this lane = physical slots minus what OTHER lanes have
	// reserved. The reserving lane sees full capacity (its own reservation doesn't
	// count against it), so it gets an already-free slot; other lanes saturate early.
	if bs.active < s.effCapLocked(bs, backend, group, now) {
		if bs.kvAdmitsArrivalLocked(sl, now) {
			bs.grant(sl, now)
			if !gate {
				s.recordAdmitLocked(now, group, backendType)
			}
			s.mu.Unlock()
			return s.releaser(backend, sl), reqCtx, nil
		}
		// A slot is free but the KV pool is short (or a held waiter's bypass
		// window ran out): queue whatever the stage says (kvpool.go).
		w := &waiter{slot: sl, ready: make(chan struct{}), bumped: make(chan struct{}), queuedAt: now}
		if !bs.kvFitsLocked(sl) {
			bs.kvHoldLocked(backend, w, now)
		}
		bs.waiters = append(bs.waiters, w)
		s.mu.Unlock()
		return s.wait(ctx, backend, w, reqCtx, modelMaxWait)
	}

	// Saturated. Preempt takes precedence over spill: if the stage allows it and
	// an eligible victim exists, cancel the victim and queue ahead of fairshare to
	// receive the slot it frees. With no victim, fall back to `then`/queue/reject.
	if stage.Preempt {
		if victim := bs.pickVictim(weight); victim != nil {
			victim.cancel(ErrPreempted)
			w := &waiter{slot: sl, preempt: true, ready: make(chan struct{}), queuedAt: now}
			bs.waiters = append(bs.waiters, w)
			s.mu.Unlock()
			return s.wait(ctx, backend, w, reqCtx, modelMaxWait)
		}
		// No victim — honor the follow-up verb, else queue/reject below.
		switch {
		case spills(stage):
			be := bs.backpressure("spill")
			s.mu.Unlock()
			cancel(nil)
			return nil, nil, be
		case stage.Queue || stage.Then == "queue":
			// fall through to the wait path below
		default:
			be := bs.backpressureFor(now, sl, "rejected")
			s.mu.Unlock()
			cancel(nil)
			return nil, nil, be
		}
	} else {
		// No preempt: the existing P2/P3 exits.
		switch {
		case stage.Queue:
			// fall through to the wait path below
		case stage.Spill || stage.FallThrough:
			be := bs.backpressure("spill")
			s.mu.Unlock()
			cancel(nil)
			return nil, nil, be
		default:
			be := bs.backpressureFor(now, sl, "rejected")
			s.mu.Unlock()
			cancel(nil)
			return nil, nil, be
		}
	}

	// Bound the queue: once maxQueueDepth callers already wait, reject fast with an
	// informative 429 so the caller can shape, rather than block (the fork's
	// maxQueueDepth contract). Preempt waiters above bypass this — they freed a slot.
	var victim *waiter
	if modelDepth > 0 && bs.queuedAhead(sl) >= modelDepth {
		// A full queue used to reject the NEWCOMER unconditionally, so a queue
		// held by low-priority waiters blocked a higher-priority arrival purely
		// because they got there first. Arrival order outranking fairshare is
		// the one thing a fairshare scheduler must not do.
		//
		// Compare on the same ratio that grants slots. If the arrival is
		// strictly more deserving than the least deserving waiter, that waiter
		// is bumped — it gets a 429 with a real Retry-After, exactly as if it
		// had timed out. Otherwise the arrival is rejected as before.
		//
		// Within a group the numerator is identical, so a fresh newcomer is
		// never strictly better than its own peers. An aged ticket can be (see
		// aging.go): a caller that already timed out displaces a fresher peer.
		//
		// A priority arrival bumps nobody: it is here only because priority
		// waiters alone fill the queue, and those are FIFO among themselves.
		if !sl.priority {
			victim = bs.pickBumpable(s.now(), sl)
		}
		if victim == nil {
			be := bs.backpressureFor(now, sl, "rejected")
			s.mu.Unlock()
			cancel(nil)
			return nil, nil, be
		}
		bs.removeWaiter(victim)
	}

	w := &waiter{slot: sl, ready: make(chan struct{}), bumped: make(chan struct{}), queuedAt: now}
	bs.waiters = append(bs.waiters, w)
	if victim != nil {
		// Priced after the arrival joins: it outranks the victim, so it is one
		// of the waiters the victim would return behind.
		victim.bumpErr = bs.backpressureFor(now, victim.slot, "bumped")
		close(victim.bumped)
	}
	s.mu.Unlock()
	return s.wait(ctx, backend, w, reqCtx, modelMaxWait)
}

// wait blocks until the waiter is granted a slot, maxWait elapses, or ctx ends.
func (s *Scheduler) wait(ctx context.Context, backend string, w *waiter, reqCtx context.Context, maxWait time.Duration) (func(...Done), context.Context, error) {
	// maxWait caps the queue wait so the caller gets a 429 to shape against rather
	// than blocking up to the request deadline (the fork's maxWait contract).
	// Passed in rather than read off the Scheduler because it is resolved per
	// model at admission, under the same lock that read the depth.
	var maxWaitC <-chan time.Time
	if maxWait > 0 {
		t := time.NewTimer(maxWait)
		defer t.Stop()
		maxWaitC = t.C
	}
	select {
	case <-w.ready:
		return s.releaser(backend, w.slot), reqCtx, nil
	case <-w.bumped:
		// Already removed from the queue by the arrival that displaced it, so
		// this reports rather than removes. A distinct reason: "bumped" says a
		// more deserving caller took the place, which is a different thing for
		// an operator to read than "the box never got to you".
		w.slot.cancel(nil)
		return nil, nil, w.bumpErr
	case <-maxWaitC:
		return s.giveUp(backend, w, "queue-timeout")
	case <-ctx.Done():
		// A deadline is corrallm's own request timeout: backpressure, as
		// before. Anything else is the caller leaving (client hang-up, operator
		// cancel). That is not a refusal, so it must not be logged as a 429
		// queue-timeout; the proxy logs the returned cause as 499.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return s.giveUp(backend, w, "queue-timeout")
		}
		return s.leave(backend, w, context.Cause(ctx))
	case <-s.drainCh:
		// Handed over while queued: the successor serves it. A grant that
		// raced the drain is kept — that slot is real and the request runs.
		s.mu.Lock()
		bs := s.backends[backend]
		removed := bs != nil && bs.removeWaiter(w)
		s.mu.Unlock()
		if removed {
			w.slot.cancel(nil)
			return nil, nil, ErrDraining
		}
		<-w.ready
		return s.releaser(backend, w.slot), reqCtx, nil
	}
}

// giveUp drops a waiter from the queue and returns informative backpressure. If
// the waiter was granted a slot concurrently with the give-up, the slot is
// handed back so it isn't lost.
func (s *Scheduler) giveUp(backend string, w *waiter, reason string) (func(...Done), context.Context, error) {
	s.mu.Lock()
	bs := s.backends[backend]
	if bs != nil && bs.removeWaiter(w) {
		be := bs.backpressureFor(s.now(), w.slot, reason)
		s.repromoteKVLocked(bs, backend)
		s.mu.Unlock()
		w.slot.cancel(nil)
		return nil, nil, be
	}
	s.mu.Unlock()
	s.releaser(backend, w.slot)() // already granted: release the slot we never used
	return nil, nil, &BackpressureError{Reason: reason, RetryAfter: time.Second}
}

// leave drops a waiter whose caller went away and returns cause. A grant that
// raced the cancel is handed back, as in giveUp.
func (s *Scheduler) leave(backend string, w *waiter, cause error) (func(...Done), context.Context, error) {
	s.mu.Lock()
	bs := s.backends[backend]
	removed := bs != nil && bs.removeWaiter(w)
	if removed {
		s.repromoteKVLocked(bs, backend)
	}
	s.mu.Unlock()
	if removed {
		w.slot.cancel(nil)
	} else {
		s.releaser(backend, w.slot)()
	}
	return nil, nil, cause
}

// releaser returns a one-shot release for a held slot. The optional Done carries
// the request's measured cost, charged against limit budgets (and the cost share
// accumulator); dwell is measured from the slot's admit timestamp.
// --- live-load introspection (P8) ---

// GroupLoad is one group's in-flight + queued count on a backend.
type GroupLoad struct {
	Group   string
	Active  int
	Waiting int
}

// BackendLoad is a backend's live admission load with a per-group breakdown.
type BackendLoad struct {
	Backend  string
	Capacity int
	Active   int
	Waiting  int
	Groups   []GroupLoad
	// KV-pool admission (kvpool.go), zero without a kvPool: the pool in
	// tokens, the in-service sum of asks, its peak since start, the waiters
	// the pool holds now, and the requests it held since start.
	KVPool      int
	KVInService int
	KVPeak      int
	KVHeld      int
	KVHolds     int64
	// EstWait is what a caller arriving RIGHT NOW would be told to wait if we
	// refused them — the same estimate `backpressure` puts on the wire, not a
	// second model of it. Reported whether or not the backend is saturated, so a
	// utilization view can show the cost of arriving before anyone is turned
	// away. Zero only when no request has ever completed here (no dwell sample).
	EstWait time.Duration
}

// SchedSnapshot is the live admission state across all touched backends.
type SchedSnapshot struct {
	Backends []BackendLoad
}

// Snapshot returns a stable (sorted) view of per-backend admission load and the
// per-group active/waiting breakdown — the read surface behind the P8 lanes view.
// Only backends that have seen traffic appear (state is created lazily on Admit).
func (s *Scheduler) Snapshot() SchedSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	var snap SchedSnapshot
	for name, bs := range s.backends {
		if isGate(name) {
			continue // not a backend: counting it would count each request twice
		}
		bl := BackendLoad{
			Backend: name, Capacity: bs.capacity, Active: bs.active, Waiting: len(bs.waiters),
			// Reuses backpressure's own arithmetic rather than restating it here:
			// the moment a read view computes the estimate its own way, the number
			// an operator sees stops being the number callers are given.
			EstWait: bs.backpressure("").RetryAfter,
			KVPool:  bs.kvPool, KVInService: bs.kvInService, KVPeak: bs.kvPeak, KVHolds: bs.kvHolds,
		}
		for _, w := range bs.waiters {
			if !w.kvHeldAt.IsZero() {
				bl.KVHeld++
			}
		}
		waitByGroup := map[string]int{}
		for _, w := range bs.waiters {
			waitByGroup[w.slot.group]++
		}
		groups := map[string]struct{}{}
		for g := range bs.groupActive {
			groups[g] = struct{}{}
		}
		for g := range waitByGroup {
			groups[g] = struct{}{}
		}
		for g := range groups {
			bl.Groups = append(bl.Groups, GroupLoad{Group: g, Active: bs.groupActive[g], Waiting: waitByGroup[g]})
		}
		sort.Slice(bl.Groups, func(i, j int) bool { return bl.Groups[i].Group < bl.Groups[j].Group })
		snap.Backends = append(snap.Backends, bl)
	}
	sort.Slice(snap.Backends, func(i, j int) bool { return snap.Backends[i].Backend < snap.Backends[j].Backend })
	return snap
}

// ShareCurrency reports the configured fairshare currency for a group
// (requests|dwell|cost), defaulting to requests. Exposed for the UI.
func (s *Scheduler) ShareCurrency(group string) string { return s.shareCurrency(group) }

func (s *Scheduler) releaser(backend string, sl *slot) func(...Done) {
	var once sync.Once
	return func(d ...Done) {
		once.Do(func() {
			var cost float64
			var done Done
			if len(d) > 0 {
				cost, done = d[0].CostUSD, d[0]
			}
			s.mu.Lock()
			bs := s.backends[backend]
			if bs == nil {
				s.mu.Unlock()
				return
			}
			now := s.now()
			dwell := now.Sub(sl.admitAt).Seconds()
			bs.observeDwell(dwell)
			bs.active--
			bs.groupActive[sl.group]--
			if bs.groupActive[sl.group] <= 0 {
				delete(bs.groupActive, sl.group)
			}
			bs.removeSlot(sl)
			bs.kvReleaseLocked(sl)
			gate := isGate(backend)
			if !gate {
				s.recordReleaseLocked(now, sl.group, sl.backendType, dwell, cost)
			}
			bs.addShare(now, sl, dwell, cost)
			// Charge each promoted (queued) request against its requests budget —
			// the direct-grant path charges at admit, the queue path here.
			for _, ps := range s.promoteFreed(bs, backend, now, done) {
				if !gate {
					s.recordAdmitLocked(now, ps.group, ps.backendType)
				}
			}
			s.mu.Unlock()
			sl.cancel(nil) // free the request context (no-op if already canceled)
		})
	}
}

// grant claims a slot (caller holds s.mu).
func (bs *backendState) grant(sl *slot, now time.Time) {
	sl.admitAt = now
	bs.kvGrantLocked(sl, now)
	bs.active++
	bs.groupActive[sl.group]++
	bs.slots = append(bs.slots, sl)
}

// promote fills free slots from the queue: preempt waiters first (they each
// freed a slot to get here), then the most under-served group by weighted
// fairshare (min active/weight) — a weight-10 group holds ~10× a weight-1 group's
// slots under sustained contention. Reservation-aware: a non-preempt waiter is
// only granted a slot its lane may use (not one reserved by another lane), so
// freed batch slots don't refill a reserved segment.
func (s *Scheduler) promote(bs *backendState, backend string, now time.Time) []*slot {
	return s.promoteFreed(bs, backend, now, Done{})
}

// promoteFreed is promote after a release that says which llama.cpp slot it
// freed: the first grant may go to the waiter that slot suits (slotpref.go).
func (s *Scheduler) promoteFreed(bs *backendState, backend string, now time.Time, freed Done) []*slot {
	// A draining process grants nothing more; its waiters leave with
	// ErrDraining (see wait). Without this a release would hand its slot to
	// a queued request and the successor could not count it.
	if s.draining {
		return nil
	}
	var granted []*slot
	for len(bs.waiters) > 0 {
		idx := s.pickGrantableWaiter(bs, backend, now)
		if idx < 0 {
			break // remaining waiters are all reserved out of the free slots
		}
		if len(granted) == 0 {
			idx = s.preferFreedSlot(bs, backend, now, idx, freed)
		}
		if idx = s.kvPickLocked(bs, backend, now, idx); idx < 0 {
			break // the KV pool holds the rest (kvpool.go)
		}
		w := bs.waiters[idx]
		bs.waiters = append(bs.waiters[:idx], bs.waiters[idx+1:]...)
		bs.grant(w.slot, now)
		granted = append(granted, w.slot)
		close(w.ready)
	}
	return granted
}

// pickGrantableWaiter chooses the next waiter that can actually take a free slot,
// or -1 if none. Preempt waiters go first in FIFO order — each already freed a
// slot by preempting, so it REPLACES (net active unchanged) and is bounded by
// physical capacity, not the reservation. Priority waiters next, FIFO (see
// priority.go). Otherwise the most under-served group by
// min(numerator/weight) wins, but only among lanes with room under their effective
// capacity (a lane can't fill slots reserved by another lane). Caller holds s.mu.
func (s *Scheduler) pickGrantableWaiter(bs *backendState, backend string, now time.Time) int {
	return s.pickGrantableWaiterIf(bs, backend, now, nil)
}

// pickGrantableWaiterIf is pickGrantableWaiter over the waiters ok accepts
// (nil: all). Caller holds s.mu.
func (s *Scheduler) pickGrantableWaiterIf(bs *backendState, backend string, now time.Time, ok func(*waiter) bool) int {
	for i, w := range bs.waiters {
		if w.preempt && bs.active < bs.capacity && (ok == nil || ok(w)) {
			return i
		}
	}
	// Priority waiters next, FIFO, each within its lane's effective capacity.
	for i, w := range bs.waiters {
		if w.slot.priority && !w.preempt && bs.active < s.effCapLocked(bs, backend, w.slot.group, now) && (ok == nil || ok(w)) {
			return i
		}
	}
	currency := bs.queueCurrency()
	bestIdx := -1
	for i, w := range bs.waiters {
		if w.preempt || bs.active >= s.effCapLocked(bs, backend, w.slot.group, now) || (ok != nil && !ok(w)) {
			continue
		}
		if bestIdx < 0 || bs.moreDeserving(now, currency, w.slot, bs.waiters[bestIdx].slot) {
			bestIdx = i
		}
	}
	return bestIdx
}

// ratio is how deserving a slot is: fairshare numerator over weight (LOWER is
// better), discounted by how long the attempt has been going.
//
// Every pick goes through here. When only some of them aged, queue admission
// and slot admission would rank the same two requests differently — a waiter
// could be bumped out of the queue by an arrival it would have beaten to the
// next free slot.
func (bs *backendState) ratio(now time.Time, currency string, sl *slot) float64 {
	w := sl.weight
	if w <= 0 {
		w = 1
	}
	return bs.numerator(now, currency, sl.group) / float64(w) / agingBoost(now, sl.since)
}

// moreDeserving is the full comparison: lower ratio first, and on a TIE the
// attempt that started earlier.
//
// The tie-break is not a nicety, it is the case aging exists for. Two callers
// in the same group with nothing in flight both have numerator 0, so their
// ratios are 0 no matter how long either has been trying — a discount cannot
// separate them, and the pick falls back to list order. That is precisely the
// one-slot starvation: every time the rejected caller returns, somebody's fresh
// request scores identically and arrival order decides against it.
//
// A slot with no recorded start is treated as beginning NOW, so two fresh
// requests still fall back to arrival order and nothing changes for them.
func (bs *backendState) moreDeserving(now time.Time, currency string, a, b *slot) bool {
	ra, rb := bs.ratio(now, currency, a), bs.ratio(now, currency, b)
	if ra != rb {
		return ra < rb
	}
	return attemptStart(now, a).Before(attemptStart(now, b))
}

func attemptStart(now time.Time, sl *slot) time.Time {
	if sl.since.IsZero() {
		return now
	}
	return sl.since
}

// pickBumpable returns the queued waiter a new arrival should displace, or nil
// if the arrival is not more deserving than anyone waiting.
//
// Same ratio the grant path uses (numerator/weight, lower is better), so queue
// admission and slot admission cannot disagree about who deserves what.
//
// Never bumps a preempt waiter: it freed a slot by being preempted and is owed
// the place. Never bumps a priority waiter either (see priority.go).
// Strictly-greater comparison means ties never bump, which is what keeps
// same-group arrivals from displacing their own peers.
func (bs *backendState) pickBumpable(now time.Time, arriving *slot) *waiter {
	currency := bs.queueCurrency()
	mine := bs.ratio(now, currency, arriving)
	var victim *waiter
	worst := mine
	for _, w := range bs.waiters {
		if w.preempt || w.slot.priority {
			continue
		}
		if r := bs.ratio(now, currency, w.slot); r > worst {
			worst, victim = r, w
		}
	}
	return victim
}

// pickWaiter is the reservation-agnostic fairshare pick (preempt FIFO, then min
// numerator/weight) over ALL waiters — the pure priority logic, exercised
// directly by tests. promote uses pickGrantableWaiter, which layers the
// per-lane effective-capacity filter on top. Caller holds s.mu.
func (bs *backendState) pickWaiter(now time.Time) int {
	for i, w := range bs.waiters {
		if w.preempt {
			return i
		}
	}
	for i, w := range bs.waiters {
		if w.slot.priority {
			return i
		}
	}
	currency := bs.queueCurrency()
	bestIdx := 0
	for i, w := range bs.waiters {
		if i == 0 {
			continue
		}
		if bs.moreDeserving(now, currency, w.slot, bs.waiters[bestIdx].slot) {
			bestIdx = i
		}
	}
	return bestIdx
}

// queueCurrency is the currency to compare waiters in: the shared dwell|cost
// currency if every waiter agrees, else requests. Caller holds s.mu.
func (bs *backendState) queueCurrency() string {
	c := ""
	for _, w := range bs.waiters {
		switch w.slot.currency {
		case "dwell", "cost":
			if c == "" {
				c = w.slot.currency
			} else if c != w.slot.currency {
				return "requests"
			}
		default:
			return "requests"
		}
	}
	if c == "" {
		return "requests"
	}
	return c
}

// numerator is a group's fairshare load in the given (queue-wide) currency.
// Caller holds s.mu.
func (bs *backendState) numerator(now time.Time, currency, group string) float64 {
	switch currency {
	case "dwell", "cost":
		return bs.decayedShare(now, group)
	default: // requests
		return float64(bs.groupActive[group])
	}
}

// pickVictim selects an in-flight slot to preempt for a preemptor of the given
// weight: an interruptible slot of a strictly lower-weight group, preferring the
// lowest weight, skipping slots already targeted. It marks the chosen slot so a
// concurrent preemptor won't reuse it. Caller holds s.mu.
func (bs *backendState) pickVictim(preemptorWeight int) *slot {
	var best *slot
	for _, sl := range bs.slots {
		if sl.preempting || !sl.interruptible || sl.weight >= preemptorWeight {
			continue
		}
		if best == nil || sl.weight < best.weight {
			best = sl
		}
	}
	if best != nil {
		best.preempting = true
	}
	return best
}

// removeWaiter drops w from the queue; returns false if it was already granted
// (no longer in the queue). Caller holds s.mu.
func (bs *backendState) removeWaiter(w *waiter) bool {
	for i, x := range bs.waiters {
		if x == w {
			bs.waiters = append(bs.waiters[:i], bs.waiters[i+1:]...)
			return true
		}
	}
	return false
}

// removeSlot drops sl from the active set. Caller holds s.mu.
func (bs *backendState) removeSlot(sl *slot) {
	for i, x := range bs.slots {
		if x == sl {
			bs.slots = append(bs.slots[:i], bs.slots[i+1:]...)
			return
		}
	}
}

// observeDwell folds a finished request's service time into the backend's dwell
// EWMA (caller holds s.mu).
func (bs *backendState) observeDwell(dwell float64) {
	if dwell < 0 {
		dwell = 0
	}
	if bs.ewmaDwell == 0 {
		bs.ewmaDwell = dwell // seed with the first sample
		return
	}
	bs.ewmaDwell = ewmaAlpha*dwell + (1-ewmaAlpha)*bs.ewmaDwell
}

// backpressure snapshots the current pressure into an error for a caller that
// would wait behind the whole queue (caller holds s.mu). See backpressureAhead.
func (bs *backendState) backpressure(reason string) *BackpressureError {
	return bs.backpressureAhead(reason, len(bs.waiters))
}

// backpressureFor is backpressure for one known caller: Retry-After counts only
// the waiters that will be granted before it on its return (caller holds s.mu).
//
// The whole queue is the wrong count once ranks differ. A waiter that times
// out with an aged ticket outranks fresher waiters behind it, and on its
// immediate return it is granted before them — counting them overstates its
// wait by a full round each. Ahead means: a preempt waiter (always granted
// first), or one at least as deserving. Ties count as ahead because the grant
// pick breaks them by list order, and a returning caller joins at the end.
func (bs *backendState) backpressureFor(now time.Time, sl *slot, reason string) *BackpressureError {
	currency := bs.queueCurrency()
	ahead := 0
	for _, w := range bs.waiters {
		if w.slot == sl {
			continue
		}
		if w.preempt || !bs.moreDeserving(now, currency, sl, w.slot) {
			ahead++
		}
	}
	return bs.backpressureAhead(reason, ahead)
}

// backpressureAhead estimates the wait as the caller's queue position in
// "rounds" (ceil((ahead+1)/capacity)) times the measured per-request service
// time (dwell EWMA) — an honest hint. Before any request completes (no EWMA
// yet) it falls back to ~1s per round. Waiting still reports the whole queue.
func (bs *backendState) backpressureAhead(reason string, ahead int) *BackpressureError {
	waiting := len(bs.waiters)
	rounds := math.Ceil(float64(ahead+1) / float64(maxInt(bs.capacity, 1)))
	per := bs.ewmaDwell
	if per <= 0 {
		per = 1 // no service-time sample yet
	}
	retry := time.Duration(rounds * per * float64(time.Second))
	if retry < time.Second {
		retry = time.Second
	}
	return &BackpressureError{
		Reason:     reason,
		RetryAfter: retry,
		Capacity:   bs.capacity,
		InFlight:   bs.active,
		Waiting:    waiting,
	}
}

// spills reports whether a stage's follow-up advances to the next backend.
func spills(stage config.Stage) bool {
	return stage.Spill || stage.FallThrough || stage.Then == "fallThrough" || stage.Then == "spill"
}

// shareHalfLife is the decay constant for the dwell/cost fairshare accumulator:
// a group's recent consumption halves every interval, so it is forgiven over
// time rather than penalized forever.
const shareHalfLife = 30 * time.Second

// shareCurrency returns a group's fairshare currency (requests | dwell | cost),
// defaulting to requests.
func (s *Scheduler) shareCurrency(group string) string {
	if s.config() == nil {
		return "requests"
	}
	switch c := s.config().PriorityGroups[group].ShareCurrency; c {
	case "dwell", "cost":
		return c
	default:
		return "requests"
	}
}

// decayedShare returns a group's share accumulator decayed to now. Caller holds s.mu.
func (bs *backendState) decayedShare(now time.Time, group string) float64 {
	v := bs.share[group]
	if v == 0 {
		return 0
	}
	elapsed := now.Sub(bs.shareAt[group]).Seconds()
	return v * math.Pow(0.5, elapsed/shareHalfLife.Seconds())
}

// addShare folds a finished request's dwell/cost into its group's accumulator
// (no-op under the requests currency). Caller holds s.mu.
func (bs *backendState) addShare(now time.Time, sl *slot, dwell, cost float64) {
	var amt float64
	switch sl.currency {
	case "dwell":
		amt = dwell
	case "cost":
		amt = cost
	default:
		return
	}
	bs.share[sl.group] = bs.decayedShare(now, sl.group) + amt
	bs.shareAt[sl.group] = now
}

// limitsFor returns the per-group and per-(group×type) limit specs. Caller holds s.mu.
func (s *Scheduler) limitsFor(group, backendType string) (groupLimits, stageLimits map[string]string) {
	if s.config() == nil {
		return nil, nil
	}
	g := s.config().PriorityGroups[group]
	return g.Limits, g.StageFor(backendType).Limits
}

// overBudgetLocked reports whether group is over any per-group or per-(group×type)
// limit budget, and the suggested wait until the binding window frees. Caller
// holds s.mu.
func (s *Scheduler) overBudgetLocked(now time.Time, group, backendType string) (bool, time.Duration) {
	gl, sl := s.limitsFor(group, backendType)
	if over, retry := s.overScopeLocked(now, group+"\x00", gl); over {
		return true, retry
	}
	return s.overScopeLocked(now, group+"\x00"+backendType+"\x00", sl)
}

func (s *Scheduler) overScopeLocked(now time.Time, prefix string, limits map[string]string) (bool, time.Duration) {
	over := false
	var retry time.Duration
	// Check every dimension (map order is nondeterministic) and report the
	// longest wait — the request can't proceed until the bindingest window frees.
	for dim, spec := range limits {
		r, err := config.ParseRate(dim, spec)
		if err != nil {
			continue // malformed specs are ignored, not fatal
		}
		sum, oldest := s.windowLocked(now, prefix+dim, r.Window)
		if sum >= r.Amount {
			over = true
			if d := r.Window - now.Sub(oldest); d > retry {
				retry = d
			}
		}
	}
	if over && retry < time.Second {
		retry = time.Second
	}
	return over, retry
}

// recordAdmitLocked charges one request against any configured requests budget.
func (s *Scheduler) recordAdmitLocked(now time.Time, group, backendType string) {
	gl, sl := s.limitsFor(group, backendType)
	if _, ok := gl["requests"]; ok {
		s.chargeLocked(now, group+"\x00requests", 1)
	}
	if _, ok := sl["requests"]; ok {
		s.chargeLocked(now, group+"\x00"+backendType+"\x00requests", 1)
	}
}

// recordReleaseLocked charges a finished request's dwell + cost against any
// configured dwell/cost budgets.
func (s *Scheduler) recordReleaseLocked(now time.Time, group, backendType string, dwell, cost float64) {
	gl, sl := s.limitsFor(group, backendType)
	for _, e := range []struct {
		dim string
		amt float64
	}{{"dwell", dwell}, {"cost", cost}} {
		if _, ok := gl[e.dim]; ok {
			s.chargeLocked(now, group+"\x00"+e.dim, e.amt)
		}
		if _, ok := sl[e.dim]; ok {
			s.chargeLocked(now, group+"\x00"+backendType+"\x00"+e.dim, e.amt)
		}
	}
}

// chargeLocked appends a consumption event. Caller holds s.mu.
func (s *Scheduler) chargeLocked(now time.Time, key string, amt float64) {
	s.budgets[key] = append(s.budgets[key], rateEvent{at: now, amt: amt})
}

// windowLocked prunes events outside the trailing window and returns the
// surviving sum and the oldest surviving timestamp. Caller holds s.mu.
func (s *Scheduler) windowLocked(now time.Time, key string, window time.Duration) (sum float64, oldest time.Time) {
	cutoff := now.Add(-window)
	ev := s.budgets[key]
	kept := ev[:0]
	for _, e := range ev {
		if e.at.After(cutoff) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		delete(s.budgets, key)
		return 0, now
	}
	s.budgets[key] = kept
	oldest = kept[0].at
	for _, e := range kept {
		sum += e.amt
		if e.at.Before(oldest) {
			oldest = e.at
		}
	}
	return sum, oldest
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// config returns the scheduler's current config (may be nil). Read through this
// rather than the field: the pointer is swapped on reload.
func (s *Scheduler) config() *config.Config {
	return s.cfg.Load()
}

// SetConfig swaps in a reloaded config and re-reads the queue bounds.
//
// Capacity is deliberately NOT lowered here: sched grows capacity within a
// process but never shrinks it, because in-flight admissions were granted
// against the old ceiling and revoking them mid-flight would reject work that
// is already running.
func (s *Scheduler) SetConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	s.cfg.Store(cfg)
	if d, err := time.ParseDuration(cfg.Scheduler.MaxWait); err == nil && d > 0 {
		s.maxWait = d
	}
	if cfg.Scheduler.MaxQueueDepth > 0 {
		s.maxQueueDepth = cfg.Scheduler.MaxQueueDepth
	}
}
