package modelwatch

import (
	"context"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

// Status is the outcome of one check.
type Status string

const (
	// Current: the repo has exactly what this model runs.
	Current Status = "current"
	// Updated: the repo has newer weights than this model runs.
	Updated Status = "updated"
	// Unknown: no local hash (or no baseline revision) is recorded, so the
	// repo's state is shown but cannot be called newer or not.
	Unknown Status = "unknown"
	// Missing: the file is no longer in the repo (renamed or removed).
	Missing Status = "missing"
	// Failed: the Hub could not be asked.
	Failed Status = "error"
)

// Result is one file of a model's source, or one watched repo.
type Result struct {
	Model string `json:"model"`
	Repo  string `json:"repo"`
	// Kind is "file" (a file the model runs) or "watch" (a repo it is built from).
	Kind   string `json:"kind"`
	Path   string `json:"path,omitempty"`
	Status Status `json:"status"`
	// Have and Latest are sha256s for a file; empty for a watched repo.
	Have   string `json:"have,omitempty"`
	Latest string `json:"latest,omitempty"`
	// Changed are a watched repo's weight files changed since the baseline.
	Changed []string `json:"changed,omitempty"`
	// Since is the baseline a watched repo is compared against.
	Since *time.Time `json:"since,omitempty"`
	// Commit is the newest commit behind an update (or the file's last commit).
	Commit *Commit `json:"commit,omitempty"`
	Error  string  `json:"error,omitempty"`
}

// Key names the update a Result reports, so it is announced once: the same
// file at the same new hash, or the same repo at the same newest commit.
func (r Result) Key() string {
	k := r.Model + "\x00" + r.Kind + "\x00" + r.Repo + "\x00" + r.Path + "\x00" + r.Latest
	if r.Commit != nil {
		k += "\x00" + r.Commit.ID
	}
	return k
}

// weightExts are the files a watched repo's change must touch to count.
var weightExts = map[string]bool{
	".safetensors": true, ".gguf": true, ".bin": true, ".pt": true, ".pth": true, ".basalt": true,
}

func isWeight(p string) bool { return weightExts[strings.ToLower(path.Ext(p))] }

// Hub is what Check needs from the Hub; *HF in production.
type Hub interface {
	Tree(ctx context.Context, repo string) ([]Entry, error)
	RevisionDate(ctx context.Context, repo, rev string) (string, time.Time, error)
}

// Check compares every model that declares a Source against the Hub. Each
// repo is listed once per call however many models share it. Results are
// sorted by model, then kind, then repo and path.
func Check(ctx context.Context, hub Hub, models map[string]config.Model) []Result {
	trees := map[string][]Entry{}
	treeErr := map[string]error{}
	tree := func(repo string) ([]Entry, error) {
		if t, ok := trees[repo]; ok {
			return t, nil
		}
		if err, ok := treeErr[repo]; ok {
			return nil, err
		}
		t, err := hub.Tree(ctx, repo)
		if err != nil {
			treeErr[repo] = err
			return nil, err
		}
		trees[repo] = t
		return t, nil
	}

	names := make([]string, 0, len(models))
	for n, m := range models {
		if m.Source != nil {
			names = append(names, n)
		}
	}
	sort.Strings(names)

	var out []Result
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		src := models[name].Source
		for _, f := range src.Files {
			out = append(out, checkFile(name, src.HF, f, tree))
		}
		if len(src.Watch) == 0 {
			continue
		}
		var since *time.Time
		var sinceErr string
		if src.Revision != "" {
			if _, t, err := hub.RevisionDate(ctx, src.HF, src.Revision); err != nil {
				sinceErr = err.Error()
			} else {
				since = &t
			}
		}
		for _, w := range src.Watch {
			out = append(out, checkWatch(name, w, since, sinceErr, tree))
		}
	}
	return out
}

func checkFile(model, repo string, f config.ModelSourceFile, tree func(string) ([]Entry, error)) Result {
	r := Result{Model: model, Repo: repo, Kind: "file", Path: f.Path, Have: f.SHA256}
	entries, err := tree(repo)
	if err != nil {
		r.Status, r.Error = Failed, err.Error()
		return r
	}
	for _, e := range entries {
		if e.Type != "file" || e.Path != f.Path {
			continue
		}
		r.Latest, r.Commit = e.SHA256(), e.LastCommit
		switch {
		case r.Latest == "":
			// A small git-stored file has no sha256 on the Hub; only its blob id.
			r.Status, r.Error = Unknown, "the Hub stores this file in git, not LFS, so it has no sha256 to compare"
		case f.SHA256 == "":
			r.Status = Unknown
		case f.SHA256 == r.Latest:
			r.Status = Current
		default:
			r.Status = Updated
		}
		return r
	}
	r.Status = Missing
	return r
}

func checkWatch(model, repo string, since *time.Time, sinceErr string, tree func(string) ([]Entry, error)) Result {
	r := Result{Model: model, Repo: repo, Kind: "watch", Since: since}
	entries, err := tree(repo)
	if err != nil {
		r.Status, r.Error = Failed, err.Error()
		return r
	}
	var newest *Commit
	for _, e := range entries {
		if e.Type != "file" || !isWeight(e.Path) || e.LastCommit == nil {
			continue
		}
		if newest == nil || e.LastCommit.Date.After(newest.Date) {
			c := *e.LastCommit
			newest = &c
		}
		if since != nil && e.LastCommit.Date.After(*since) {
			r.Changed = append(r.Changed, e.Path)
		}
	}
	sort.Strings(r.Changed)
	switch {
	case since == nil:
		r.Status, r.Commit = Unknown, newest
		if sinceErr != "" {
			r.Error = "baseline revision: " + sinceErr
		} else {
			r.Error = "no source.revision recorded, so there is no baseline to compare against"
		}
	case len(r.Changed) > 0:
		r.Status = Updated
		// The newest commit among the CHANGED files, which is newest overall.
		r.Commit = newest
	default:
		r.Status, r.Commit = Current, newest
	}
	return r
}
