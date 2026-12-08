package toolchain

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Builder runs tool builds as a background job with ONE slot.
//
// One at a time, globally, and that is a decision rather than a simplification.
// A build saturates a machine — `cmake --build --parallel $(nproc)` takes every
// core — so two at once finish later than two in sequence and make each other's
// timings meaningless. It also makes the question the UI has to answer small:
// there is a build or there isn't, and the modal never has to explain which of
// several it is showing.
//
// The last finished job is kept after it ends, because "did that work?" is
// asked minutes later, usually by somebody who closed the modal. Losing the
// result the moment it completes would mean rerunning a 20-minute build to find
// out how the last one went.
type Builder struct {
	Reg *Registry
	// History persists builds so they survive a restart. Nil keeps everything
	// in memory, which is what tests want and what a daemon with no store gets.
	//
	// An interface rather than *store.Store so this package stays unaware of
	// persistence: a build is a process and a log, and where the record ends up
	// is somebody else's decision.
	History BuildHistory

	// Runner is this corrallm's version, recorded on every build so a hold on a
	// rolled-back commit can lift once corrallm itself has changed.
	Runner string

	// Check, when set, runs something real on the build a job just activated.
	// A failure puts bin/ back on the build that was active before, so a build
	// becomes current only if it works. ran=false means nothing could be run
	// (no idle model uses the tool there, no free room): the new build stays,
	// and the log says it went unchecked. A function rather than a
	// *proc.Manager so this package stays unaware of spawning.
	Check func(ctx context.Context, tool, host string, log io.Writer) (ran bool, err error)

	// Bench, when set, measures the new build (nextDir) against the one it
	// replaces (prevDir) after Check passes. Same ran/err contract as Check: a
	// failure with ran=true puts bin/ back on the previous build. release lifts
	// whatever the benchmark holds (paused models) and is called only AFTER
	// that decision, so nothing respawns on a build about to be rolled back.
	Bench func(ctx context.Context, tool, host, prevDir, nextDir string, log io.Writer) (release func(), ran bool, err error)

	mu      sync.Mutex
	current *Job
	last    *Job
	seq     int
	// base parents every build's context; Stop cancels it. Lazily made so a
	// Builder literal needs no constructor.
	base     context.Context
	stopBase context.CancelFunc
}

// baseCtx returns the context every build runs under.
func (b *Builder) baseCtx() context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.base == nil {
		b.base, b.stopBase = context.WithCancel(context.Background())
	}
	return b.base
}

// Stop cancels the running build and every later one. For a daemon handing
// over to its successor: a build is a job, and jobs die with the process
// that started them — killed now (its process group with it) rather than
// orphaned when this process exits, still compiling into a bin/ the
// successor may be serving from.
func (b *Builder) Stop() {
	b.baseCtx()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopBase()
}

// BuildHistory is the persistence a Builder needs, and no more.
//
// Start returns an opaque id handed back to Finish. The UI reads history
// straight from the store; the scheduler reads only the newest build, through
// the optional BuildLookup.
type BuildHistory interface {
	Start(ctx context.Context, tool, host, runner string, at time.Time) (int64, error)
	Finish(ctx context.Context, id int64, status string, finishedAt time.Time,
		skipped bool, version, stamp, errMsg, log string) error
}

// BuildRecord is what the scheduler needs to know about a past build.
type BuildRecord struct {
	StartedAt time.Time
	Status    string // running | ok | failed | interrupted
	Stamp     string // "head=<sha> patches=… archs=…"; set on a rolled-back build too
	Runner    string // corrallm version that ran it; "" when unknown
}

// BuildLookup is optional on a BuildHistory: the newest build of tool on host.
// The watcher uses it so "already built in today's slot" and "this commit was
// rolled back" survive a restart.
type BuildLookup interface {
	LastBuild(ctx context.Context, tool, host string) (BuildRecord, bool, error)
}

// ToolHold is a standing hold on a tool: a request from whoever needs the
// engine to stay put — a benchmark driver, an operator — that the scheduled
// swap wait until it ends. A hold always ends on its own; ExpiresAt is when.
type ToolHold struct {
	Holder    string
	Reason    string
	ExpiresAt time.Time
}

// HoldLookup answers whether a hold stands on a tool on a host. It is a
// dependency of the Watcher, not of the Builder, so it is a field on the
// watcher rather than part of BuildHistory: nil means holds are not in play
// and the scheduled swap proceeds as it always has. internal/toolchain does
// not import internal/store — internal/api carries the adapter, the same way
// it carries BuildHistoryStore.
type HoldLookup interface {
	ToolHoldStanding(ctx context.Context, tool, host string) (ToolHold, bool, error)
}

// LastBuild is the newest build of tool on host: from the store when it can
// answer, else this process's last job.
func (b *Builder) LastBuild(ctx context.Context, tool, host string) (BuildRecord, bool) {
	if l, ok := b.History.(BuildLookup); ok {
		if r, found, err := l.LastBuild(ctx, tool, host); err == nil {
			return r, found
		} else {
			slog.Warn("could not read the last tool build", "tool", tool, "host", host, "err", err)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, j := range []*Job{b.current, b.last} {
		if j != nil && j.Tool == tool && j.Host == host {
			s := j.Snapshot()
			return BuildRecord{StartedAt: s.StartedAt, Status: s.Status, Stamp: s.Stamp, Runner: b.Runner}, true
		}
	}
	return BuildRecord{}, false
}

// StampHead is the head= field of a build stamp, "" when absent.
func StampHead(stamp string) string {
	for _, f := range strings.Fields(stamp) {
		if h, ok := strings.CutPrefix(f, "head="); ok {
			return h
		}
	}
	return ""
}

// Job is one build, running or finished.
type Job struct {
	ID   string `json:"id"`
	Tool string `json:"tool"`
	Host string `json:"host"`
	// Status is "running", "ok" or "failed".
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt,omitempty"`
	// Skipped means the stamp already matched, so nothing was compiled. Worth
	// reporting rather than hiding: a build that "finished" in two seconds
	// should be explicable.
	Skipped bool   `json:"skipped"`
	Version string `json:"version,omitempty"`
	Stamp   string `json:"stamp,omitempty"`
	Error   string `json:"error,omitempty"`

	// rowID is this job's history row, 0 when nothing is persisting.
	rowID int64

	mu  sync.Mutex
	log []string
	// total counts every line EVER appended, which the retained ring does not.
	// A client polling by index needs absolute positions, or it silently
	// re-reads or skips lines once trimming starts.
	total int
}

// maxLogLines bounds a job's retained output.
//
// A CUDA build emits tens of thousands of lines, nearly all of them nvcc
// warnings about somebody else's headers. The tail is what diagnoses a failure
// — cmake's error is within a few lines of the end — so keeping the last couple
// of thousand costs little and loses nothing that was going to be read.
const maxLogLines = 2000

func (j *Job) appendLine(s string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.log = append(j.log, s)
	j.total++
	if len(j.log) > maxLogLines {
		j.log = j.log[len(j.log)-maxLogLines:]
	}
}

// LogFrom returns lines from index `from` onward, plus the total line count.
//
// Indexed rather than whole-log so the UI can poll for what it has not seen.
// The count is the total EVER appended, not the retained length, so a client
// that falls behind a trimmed ring is told to resync instead of silently
// receiving the wrong lines.
func (j *Job) LogFrom(from int) (lines []string, total int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	total = j.total
	if from < 0 {
		from = 0
	}
	// Where the retained window starts in absolute terms.
	base := j.total - len(j.log)
	if from < base {
		from = base
	}
	i := from - base
	if i > len(j.log) {
		i = len(j.log)
	}
	out := make([]string, len(j.log)-i)
	copy(out, j.log[i:])
	return out, total
}

// Snapshot copies a job without its log, safe to marshal.
func (j *Job) Snapshot() Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	return Job{
		ID: j.ID, Tool: j.Tool, Host: j.Host, Status: j.Status,
		StartedAt: j.StartedAt, FinishedAt: j.FinishedAt,
		Skipped: j.Skipped, Version: j.Version, Stamp: j.Stamp, Error: j.Error,
	}
}

// Elapsed is how long the job ran, or has been running.
func (j *Job) Elapsed() time.Duration {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.FinishedAt.IsZero() {
		return time.Since(j.StartedAt)
	}
	return j.FinishedAt.Sub(j.StartedAt)
}

// Start begins a build, refusing if one is already running.
//
// The refusal names what is running, because "busy" without saying what is the
// most annoying possible answer when the thing running is a 20-minute compile
// somebody else started.
func (b *Builder) Start(tool, host string, force bool) (*Job, error) {
	if b.Reg == nil {
		return nil, fmt.Errorf("no toolchain registry configured")
	}

	b.mu.Lock()
	if b.current != nil {
		cur := b.current
		b.mu.Unlock()
		return nil, fmt.Errorf("a build is already running: %s on %s, started %s ago — one at a time, because a build takes every core on the box",
			cur.Tool, cur.Host, cur.Elapsed().Round(time.Second))
	}
	b.seq++
	j := &Job{
		ID:        fmt.Sprintf("b%d", b.seq),
		Tool:      tool,
		Host:      host,
		Status:    "running",
		StartedAt: time.Now(),
	}
	b.current = j
	b.mu.Unlock()

	// Recorded as it BEGINS, so a build killed by a restart leaves evidence
	// rather than vanishing along with twenty minutes of work.
	if b.History != nil {
		if id, err := b.History.Start(context.Background(), j.Tool, j.Host, b.Runner, j.StartedAt); err != nil {
			slog.Warn("could not record the start of a tool build", "tool", j.Tool, "host", j.Host, "err", err)
		} else {
			j.rowID = id
		}
	}

	go b.run(j, force)
	return j, nil
}

// run performs the build and files the result.
//
// The Builder's own context (see Stop), NOT the request's: the HTTP call that
// started this returns immediately, and tying a 20-minute compile to a
// connection that has already closed would cancel every build the moment its
// modal was dismissed.
func (b *Builder) run(j *Job, force bool) {
	ctx, cancel := context.WithTimeout(b.baseCtx(), Timeout(VerbBuild))
	defer cancel()

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		// cmake and nvcc emit long lines; the default 64K token limit would
		// error out mid-build and silently truncate the log from there on.
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			j.appendLine(strings.TrimRight(sc.Text(), "\r"))
		}
	}()

	// What is serving now, so a build that fails its check can be put back,
	// and what it links, so the new one can be compared.
	var prev string
	var prevLibs []string
	if l, err := b.Reg.Builds(ctx, j.Tool, j.Host); err == nil {
		prev = l.Active
		for _, e := range l.Builds {
			if e.ID == prev {
				prevLibs = e.Libs
			}
		}
	}
	res, err := b.Reg.Build(ctx, j.Tool, j.Host, force, pw)
	if err == nil && res != nil && !res.Skipped {
		b.diffLibs(ctx, j, prev, prevLibs, res.ID, pw)
		if b.Check != nil {
			err = b.check(j, res.ID, prev, pw)
		}
		if err == nil && b.Bench != nil {
			err = b.bench(j, res.ID, prev, pw)
		}
	}
	_ = pw.Close()
	<-done

	j.mu.Lock()
	j.FinishedAt = time.Now()
	// The stamp is kept on a failure too: a build that compiled and was then
	// rolled back names the commit the watcher must hold back from.
	if res != nil {
		j.Skipped, j.Version, j.Stamp = res.Skipped, res.Version, res.Stamp
	}
	if err != nil {
		j.Status, j.Error = "failed", err.Error()
	} else {
		j.Status = "ok"
	}
	j.mu.Unlock()
	if err != nil {
		slog.Error("TOOL BUILD FAILED — the previous build keeps serving",
			"tool", j.Tool, "host", j.Host, "job", j.ID, "commit", StampHead(j.Stamp), "err", err)
	}

	b.mu.Lock()
	b.last, b.current = j, nil
	b.mu.Unlock()

	if b.History != nil && j.rowID != 0 {
		snap := j.Snapshot()
		lines, _ := j.LogFrom(0)
		if err := b.History.Finish(context.Background(), j.rowID, snap.Status, snap.FinishedAt,
			snap.Skipped, snap.Version, snap.Stamp, snap.Error, strings.Join(lines, "\n")); err != nil {
			slog.Warn("could not record the result of a tool build",
				"tool", j.Tool, "host", j.Host, "err", err)
		}
	}
}

// checkTimeout bounds the post-build check. A model the check picks is already
// configured, so its weights are cached; this is a load, not a download.
const checkTimeout = 20 * time.Minute

// check runs Check on the build just activated, and on a failure activates
// prev again. The returned error fails the job and names both builds.
func (b *Builder) check(j *Job, id, prev string, log io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	_, _ = fmt.Fprintf(log, "=== checking %s on %s before keeping it\n", id, j.Host)
	ran, err := b.Check(ctx, j.Tool, j.Host, log)
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(log, "  check passed; %s stays active\n", id)
		return nil
	case !ran:
		_, _ = fmt.Fprintf(log, "  NOT CHECKED, %s stays active: %v\n", id, err)
		slog.Warn("a new tool build went unchecked", "tool", j.Tool, "host", j.Host, "build", id, "err", err)
		return nil
	}
	if prev == "" || prev == id {
		return fmt.Errorf("build %s failed its check and there is no previous build to return to: %w", id, err)
	}
	return b.rollback(j, id, prev, fmt.Errorf("failed its check: %w", err), log)
}

// benchTimeout bounds the benchmark: two loads and a few long requests per
// model, plus the wait for production to drain.
const benchTimeout = 45 * time.Minute

// bench measures the new build against prev and rolls back on a regression.
// Not benchmarked (no previous build, nothing to run it on) keeps the new one,
// and the log says so loudly.
func (b *Builder) bench(j *Job, id, prev string, log io.Writer) error {
	if prev == "" || prev == id {
		_, _ = fmt.Fprintf(log, "  NOT BENCHMARKED: no previous build to compare %s against\n", id)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), benchTimeout)
	defer cancel()
	prevDir, err := b.Reg.BuildDir(ctx, j.Tool, j.Host, prev)
	if err == nil {
		var nextDir string
		if nextDir, err = b.Reg.BuildDir(ctx, j.Tool, j.Host, id); err == nil {
			_, _ = fmt.Fprintf(log, "=== benchmarking %s against %s on %s\n", id, prev, j.Host)
			var release func()
			var ran bool
			release, ran, err = b.Bench(ctx, j.Tool, j.Host, prevDir, nextDir, log)
			defer release()
			switch {
			case err == nil:
				_, _ = fmt.Fprintf(log, "  benchmark passed; %s stays active\n", id)
				return nil
			case ran:
				return b.rollback(j, id, prev, err, log)
			}
		}
	}
	_, _ = fmt.Fprintf(log, "  NOT BENCHMARKED, %s stays active: %v\n", id, err)
	slog.Warn("a new tool build went unbenchmarked", "tool", j.Tool, "host", j.Host, "build", id, "err", err)
	return nil
}

// rollback puts prev back after id failed, and returns the error that fails
// the job, naming both builds.
func (b *Builder) rollback(j *Job, id, prev string, cause error, log io.Writer) error {
	actx, acancel := context.WithTimeout(context.Background(), Timeout(VerbActivate))
	defer acancel()
	if _, aerr := b.Reg.Activate(actx, j.Tool, j.Host, prev); aerr != nil {
		return fmt.Errorf("build %s failed (%v), and rolling back to %s failed too: %w", id, cause, prev, aerr)
	}
	_, _ = fmt.Fprintf(log, "  rolled back to %s\n", prev)
	return fmt.Errorf("build %s rolled back to %s: %w", id, prev, cause)
}

// diffLibs logs what the new build loads that the previous one did not, and
// the reverse. Informational: the benchmark is what decides. But a changed
// libcublas next to a failed benchmark is the diagnosis, in the same log.
func (b *Builder) diffLibs(ctx context.Context, j *Job, prev string, prevLibs []string, id string, log io.Writer) {
	l, err := b.Reg.Builds(ctx, j.Tool, j.Host)
	if err != nil || prev == "" || prev == id {
		return
	}
	var next []string
	for _, e := range l.Builds {
		if e.ID == id {
			next = e.Libs
		}
	}
	if len(next) == 0 || len(prevLibs) == 0 {
		_, _ = fmt.Fprintf(log, "=== libraries: not recorded for %s or %s; not compared\n", prev, id)
		return
	}
	gone, added := setDiff(prevLibs, next), setDiff(next, prevLibs)
	if len(gone)+len(added) == 0 {
		_, _ = fmt.Fprintf(log, "=== libraries: same as %s\n", prev)
		return
	}
	_, _ = fmt.Fprintf(log, "=== libraries CHANGED since %s:\n", prev)
	for _, s := range gone {
		_, _ = fmt.Fprintf(log, "  - %s\n", s)
	}
	for _, s := range added {
		_, _ = fmt.Fprintf(log, "  + %s\n", s)
	}
	slog.Warn("a new tool build links different libraries", "tool", j.Tool, "host", j.Host,
		"build", id, "previous", prev, "removed", gone, "added", added)
}

// setDiff is a minus b, in a's order.
func setDiff(a, b []string) []string {
	in := make(map[string]bool, len(b))
	for _, s := range b {
		in[s] = true
	}
	var out []string
	for _, s := range a {
		if !in[s] {
			out = append(out, s)
		}
	}
	return out
}

// State returns the running job (if any) and the last finished one.
func (b *Builder) State() (current, last *Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current, b.last
}

// Find returns a job by id, current or last. Nil when neither matches — a job
// older than the last one is genuinely gone, and saying so beats returning the
// wrong one.
func (b *Builder) Find(id string) *Job {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current != nil && b.current.ID == id {
		return b.current
	}
	if b.last != nil && b.last.ID == id {
		return b.last
	}
	return nil
}
