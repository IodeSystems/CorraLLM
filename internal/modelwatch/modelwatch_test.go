package modelwatch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

const (
	shaOld = "40f7b2c0449eef1bc0d4002776a88d307df57a3ed9e11b0bddf198e9a153dee9"
	shaNew = "82d6bdee6ec49ecf56ba38c55265d698d0954070ca8089c368820c14bfdd9371"
)

func day(d int) time.Time { return time.Date(2026, 12, d, 12, 0, 0, 0, time.UTC) }

type file struct {
	path, sha string
	commit    Commit
}

// fakeHub serves the two Hub API calls from an in-memory repo set, a page of
// pageSize entries at a time with a Link header, as the real Hub does.
func fakeHub(t *testing.T, repos map[string][]file, revs map[string]time.Time, pageSize int) (*HF, *int) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		if ua := r.Header.Get("User-Agent"); ua != "corrallm-modelwatch" {
			t.Errorf("User-Agent %q", ua)
		}
		p := strings.TrimPrefix(r.URL.Path, "/api/models/")
		if repo, ok := strings.CutSuffix(p, "/tree/main"); ok {
			files, found := repos[repo]
			if !found {
				http.Error(w, `{"error":"Repository not found"}`, http.StatusNotFound)
				return
			}
			start := 0
			_, _ = fmt.Sscan(r.URL.Query().Get("cursor"), &start)
			end := min(start+pageSize, len(files))
			if end < len(files) {
				w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?recursive=true&expand=true&cursor=%d>; rel="next"`, r.Host, r.URL.Path, end))
			}
			var out []map[string]any
			for _, f := range files[start:end] {
				e := map[string]any{"type": "file", "path": f.path, "oid": "blob", "lastCommit": f.commit}
				if f.sha != "" {
					e["lfs"] = map[string]any{"oid": f.sha, "size": 1}
				}
				out = append(out, e)
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		if repo, rev, ok := strings.Cut(p, "/revision/"); ok {
			d, found := revs[repo+"@"+rev]
			if !found {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": rev, "lastModified": d})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return &HF{BaseURL: srv.URL, Client: srv.Client()}, &calls
}

func qwen4Repos(packSHA string) map[string][]file {
	return map[string][]file{
		"jesdga/Qwen4-35B-A3B-Basalt": {
			{path: "README.md", commit: Commit{ID: "card", Title: "Card", Date: day(6)}},
			{path: "Qwen4-35B-A3B-NVFP4.basalt", sha: packSHA, commit: Commit{ID: "1b3070221a", Title: "New pack", Date: day(5)}},
		},
		"Qwen/Qwen4-35B-A3B": {
			{path: "README.md", commit: Commit{ID: "e45bb9529f", Title: "Update MTP weights (1207)", Date: day(7)}},
			{path: "model-00001-of-00002.safetensors", sha: shaOld, commit: Commit{ID: "init", Title: "init commit", Date: day(3)}},
			{path: "model-00002-of-00002.safetensors", sha: shaNew, commit: Commit{ID: "e45bb9529f", Title: "Update MTP weights (1207)", Date: day(7)}},
		},
	}
}

func qwen4Model(sha, rev string, watch ...string) map[string]config.Model {
	return map[string]config.Model{
		"local-qwen4-35b-a3b": {Cmd: "basalt serve", Source: &config.ModelSource{
			HF: "jesdga/Qwen4-35B-A3B-Basalt", Revision: rev,
			Files: []config.ModelSourceFile{{Path: "Qwen4-35B-A3B-NVFP4.basalt", SHA256: sha}},
			Watch: watch,
		}},
		"local-no-source": {Cmd: "llama-server"},
	}
}

func byKind(res []Result, kind, repo string) Result {
	for _, r := range res {
		if r.Kind == kind && r.Repo == repo {
			return r
		}
	}
	return Result{}
}

// The case that motivated the package: the pack was repacked under the same
// file name, and the base checkpoint's MTP shard changed after our download.
func TestAReplacedPackAndANewBaseShardAreBothUpdates(t *testing.T) {
	hub, _ := fakeHub(t, qwen4Repos(shaNew), map[string]time.Time{"jesdga/Qwen4-35B-A3B-Basalt@85d2c8607e": day(4)}, 50)
	res := Check(context.Background(), hub, qwen4Model(shaOld, "85d2c8607e", "Qwen/Qwen4-35B-A3B"))
	if len(res) != 2 {
		t.Fatalf("want 2 results (a model without source is skipped), got %d: %+v", len(res), res)
	}
	f := byKind(res, "file", "jesdga/Qwen4-35B-A3B-Basalt")
	if f.Status != Updated || f.Latest != shaNew || f.Have != shaOld || f.Commit == nil || f.Commit.ID != "1b3070221a" {
		t.Fatalf("file: %+v", f)
	}
	w := byKind(res, "watch", "Qwen/Qwen4-35B-A3B")
	if w.Status != Updated || len(w.Changed) != 1 || w.Changed[0] != "model-00002-of-00002.safetensors" {
		t.Fatalf("watch: %+v", w)
	}
	if w.Commit == nil || w.Commit.ID != "e45bb9529f" {
		t.Fatalf("watch commit: %+v", w.Commit)
	}
}

// A card edit moves the repo's head and the README's lastCommit; neither is new weights.
func TestACardOnlyCommitIsNotAnUpdate(t *testing.T) {
	repos := qwen4Repos(shaOld)
	repos["Qwen/Qwen4-35B-A3B"][2].commit = Commit{ID: "init", Date: day(3)} // only README moved, on day 7
	hub, _ := fakeHub(t, repos, map[string]time.Time{"jesdga/Qwen4-35B-A3B-Basalt@85d2c8607e": day(4)}, 50)
	res := Check(context.Background(), hub, qwen4Model(shaOld, "85d2c8607e", "Qwen/Qwen4-35B-A3B"))
	for _, r := range res {
		if r.Status != Current {
			t.Fatalf("%s %s: %s, want current: %+v", r.Kind, r.Repo, r.Status, r)
		}
	}
}

func TestWithoutAHashOrABaselineTheCheckSaysItCannotTell(t *testing.T) {
	hub, _ := fakeHub(t, qwen4Repos(shaNew), nil, 50)
	res := Check(context.Background(), hub, qwen4Model("", "", "Qwen/Qwen4-35B-A3B"))
	f := byKind(res, "file", "jesdga/Qwen4-35B-A3B-Basalt")
	if f.Status != Unknown || f.Latest != shaNew {
		t.Fatalf("file: %+v", f)
	}
	w := byKind(res, "watch", "Qwen/Qwen4-35B-A3B")
	if w.Status != Unknown || !strings.Contains(w.Error, "no source.revision") {
		t.Fatalf("watch: %+v", w)
	}
}

func TestARenamedFileIsMissingAndAnUnknownRepoIsAnError(t *testing.T) {
	hub, _ := fakeHub(t, qwen4Repos(shaNew), nil, 50)
	m := qwen4Model(shaOld, "")
	m["local-qwen4-35b-a3b"].Source.Files[0].Path = "Qwen4-35B-A3B-NVFP4-old.basalt"
	m["local-gone"] = config.Model{Cmd: "x", Source: &config.ModelSource{HF: "nobody/gone",
		Files: []config.ModelSourceFile{{Path: "a.gguf"}}}}
	res := Check(context.Background(), hub, m)
	if r := byKind(res, "file", "jesdga/Qwen4-35B-A3B-Basalt"); r.Status != Missing {
		t.Fatalf("renamed: %+v", r)
	}
	if r := byKind(res, "file", "nobody/gone"); r.Status != Failed || !strings.Contains(r.Error, "404") {
		t.Fatalf("unknown repo: %+v", r)
	}
}

func TestTheTreeIsReadAcrossPagesAndOncePerRepo(t *testing.T) {
	repos := qwen4Repos(shaOld)
	hub, calls := fakeHub(t, repos, map[string]time.Time{"jesdga/Qwen4-35B-A3B-Basalt@85d2c8607e": day(4)}, 1)
	m := qwen4Model(shaOld, "85d2c8607e", "Qwen/Qwen4-35B-A3B")
	twin := m["local-qwen4-35b-a3b"]
	m["local-qwen4-twin"] = twin // a second model on the same repos
	res := Check(context.Background(), hub, m)
	if w := byKind(res, "watch", "Qwen/Qwen4-35B-A3B"); w.Status != Updated {
		t.Fatalf("the changed shard is on the last page: %+v", w)
	}
	// 2 pages + 3 pages of trees, listed once each, + 1 revision per model.
	if *calls != 2+3+2 {
		t.Fatalf("Hub calls = %d, want 7", *calls)
	}
}

type sink struct{ titles []string }

func (s *sink) Send(_, title, _ string, _ ...string) { s.titles = append(s.titles, title) }

func TestTheWatcherAnnouncesEachUpdateOnce(t *testing.T) {
	repos := qwen4Repos(shaNew)
	hub, _ := fakeHub(t, repos, map[string]time.Time{"jesdga/Qwen4-35B-A3B-Basalt@85d2c8607e": day(4)}, 50)
	s := &sink{}
	w := &Watcher{Hub: hub, Alert: s, Models: func() map[string]config.Model {
		return qwen4Model(shaOld, "85d2c8607e", "Qwen/Qwen4-35B-A3B")
	}}
	w.CheckNow(context.Background())
	w.CheckNow(context.Background())
	if len(s.titles) != 2 {
		t.Fatalf("want one alert per update over two passes, got %v", s.titles)
	}
	// The pack moves again: that is news.
	repos["jesdga/Qwen4-35B-A3B-Basalt"][1].sha = strings.Repeat("a", 64)
	w.CheckNow(context.Background())
	if len(s.titles) != 3 || !strings.Contains(s.titles[2], "Qwen4-35B-A3B-NVFP4.basalt") {
		t.Fatalf("a second repack is a new alert: %v", s.titles)
	}
	if res, at := w.Last(); len(res) != 2 || at.IsZero() {
		t.Fatalf("Last: %d results at %v", len(res), at)
	}
}

// A reload that adds a source must be checked soon, not a full interval later.
func TestRunChecksAgainWhenTheSourcesChange(t *testing.T) {
	hub, calls := fakeHub(t, qwen4Repos(shaNew), map[string]time.Time{"jesdga/Qwen4-35B-A3B-Basalt@85d2c8607e": day(4)}, 50)
	var mu sync.Mutex
	models := map[string]config.Model{"local-x": {Cmd: "x"}}
	w := &Watcher{Hub: hub, Delay: time.Millisecond, Tick: 5 * time.Millisecond, Every: time.Hour,
		Models: func() map[string]config.Model { mu.Lock(); defer mu.Unlock(); return models }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, at := w.Last(); !at.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no first pass")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if res, _ := w.Last(); len(res) != 0 || *calls != 0 {
		t.Fatalf("no sources yet: %d results, %d calls", len(res), *calls)
	}
	mu.Lock()
	models = qwen4Model(shaOld, "85d2c8607e", "Qwen/Qwen4-35B-A3B")
	mu.Unlock()
	for {
		if res, _ := w.Last(); len(res) == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a new source was not checked before the interval")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTheFingerprintIgnoresModelsWithoutASource(t *testing.T) {
	a := qwen4Model(shaOld, "85d2c8607e")
	b := qwen4Model(shaOld, "85d2c8607e")
	b["local-another"] = config.Model{Cmd: "y"}
	if Fingerprint(a) != Fingerprint(b) {
		t.Fatal("a model without a source changed the fingerprint")
	}
	b["local-qwen4-35b-a3b"].Source.Files[0].SHA256 = shaNew
	if Fingerprint(a) == Fingerprint(b) {
		t.Fatal("a changed sha256 did not change the fingerprint")
	}
}
