package modelwatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

// Notifier is the alert sink; *alert.Notifier in production.
type Notifier interface {
	Send(key, title, body string, tags ...string)
}

// Watcher runs Check on a schedule and announces each update once per
// process: a warning in the log and, when one is configured, a push alert.
//
// Twice a day, not every few minutes. The Hub's tree listing is a few
// requests per repo, and weights move on a scale of days; the point is that a
// new pack is noticed within hours rather than by somebody reading the news.
type Watcher struct {
	Hub    Hub
	Models func() map[string]config.Model
	Alert  Notifier // nil: log only
	// Every is the check interval. Default 12h.
	Every time.Duration
	// Delay is how long after start the first check runs. Default 2m, so a
	// daemon restart (when the network may still be coming up) is not a burst
	// of "could not reach the Hub".
	Delay time.Duration
	// Tick is how often Run looks for a due check or changed sources. Default 1m.
	Tick time.Duration

	mu        sync.Mutex
	announced map[string]bool
	last      []Result
	lastAt    time.Time
}

// retryFailed is how soon a pass that could not reach the Hub is retried.
const retryFailed = time.Hour

// Run checks until ctx is cancelled.
//
// It wakes once a minute but checks only when a check is due, or when the
// set of sources changed: a reload that adds or edits a `source:` is checked
// within a minute rather than up to Every later.
func (w *Watcher) Run(ctx context.Context) {
	if w.Hub == nil || w.Models == nil {
		return
	}
	delay, every := w.Delay, w.Every
	if delay <= 0 {
		delay = 2 * time.Minute
	}
	if every <= 0 {
		every = 12 * time.Hour
	}
	tick := w.Tick
	if tick <= 0 {
		tick = time.Minute
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(delay):
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	var next time.Time
	var lastPrint string
	for {
		models := w.Models()
		fp := Fingerprint(models)
		if now := time.Now(); !now.Before(next) || fp != lastPrint {
			wait := every
			for _, r := range w.check(ctx, models) {
				if r.Status == Failed && retryFailed < wait {
					// The Hub not answering is not a reason to go 12h without knowing.
					wait = retryFailed
				}
			}
			next, lastPrint = now.Add(wait), fp
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Fingerprint identifies the set of sources in models, so a change to any of
// them is seen. Models without a source do not contribute.
func Fingerprint(models map[string]config.Model) string {
	names := make([]string, 0, len(models))
	for n, m := range models {
		if m.Source != nil {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		b, _ := json.Marshal(models[n].Source)
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", n, b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CheckNow runs one pass and announces what is new.
func (w *Watcher) CheckNow(ctx context.Context) []Result {
	return w.check(ctx, w.Models())
}

func (w *Watcher) check(ctx context.Context, models map[string]config.Model) []Result {
	res := Check(ctx, w.Hub, models)
	w.mu.Lock()
	w.last, w.lastAt = res, time.Now()
	if w.announced == nil {
		w.announced = map[string]bool{}
	}
	var fresh []Result
	for _, r := range res {
		if r.Status == Updated && !w.announced[r.Key()] {
			w.announced[r.Key()] = true
			fresh = append(fresh, r)
		}
	}
	w.mu.Unlock()

	for _, r := range res {
		if r.Status == Failed {
			// Info, not warn: the Hub being unreachable says nothing about the model.
			slog.Info("model update check could not reach the Hub", "model", r.Model, "repo", r.Repo, "err", r.Error)
		}
	}
	for _, r := range fresh {
		title, body := Describe(r)
		slog.Warn("model UPDATE available", "model", r.Model, "repo", r.Repo, "kind", r.Kind,
			"path", r.Path, "changed", strings.Join(r.Changed, ","), "detail", body)
		if w.Alert != nil {
			w.Alert.Send("modelwatch:"+r.Key(), title, body, "package")
		}
	}
	return res
}

// Last is the most recent pass and when it ran.
func (w *Watcher) Last() ([]Result, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Result(nil), w.last...), w.lastAt
}

// Describe is a one-line title and a body for an update.
func Describe(r Result) (string, string) {
	commit := ""
	if r.Commit != nil {
		commit = fmt.Sprintf(" (commit %s, %s: %q)", short(r.Commit.ID, 10), r.Commit.Date.UTC().Format("2006-01-02 15:04Z"), r.Commit.Title)
	}
	if r.Kind == "watch" {
		return fmt.Sprintf("%s: %s has new weights", r.Model, r.Repo),
			fmt.Sprintf("%s changed %d weight file(s) since the pack was downloaded: %s%s",
				r.Repo, len(r.Changed), strings.Join(r.Changed, ", "), commit)
	}
	return fmt.Sprintf("%s: new %s", r.Model, r.Path),
		fmt.Sprintf("%s/%s is now sha256 %s; this model runs %s%s",
			r.Repo, r.Path, short(r.Latest, 12), short(r.Have, 12), commit)
}

func short(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
