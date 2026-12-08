package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
	"github.com/iodesystems/corrallm/internal/sched"
	"github.com/iodesystems/corrallm/internal/store"
)

const testTemplate = "{%- for m in messages %}{{ m.reasoning_content }}{% endfor %}"

// fakeProps answers GET /props as llama-server does; anything else is 404.
func fakeProps(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"chat_template":               testTemplate,
			"default_generation_settings": map[string]any{"n_ctx": 131072},
			"total_slots":                 16,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fakeNoProps is a backend without the route: its 404 is plain text.
func fakeNoProps(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	return srv
}

func propsRig(t *testing.T, models map[string]config.Model, lanes map[string]config.Lane) http.Handler {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr := proc.NewManager(&config.Config{})
	t.Cleanup(mgr.Shutdown)
	cfg := &config.Config{
		Models:         models,
		Lanes:          lanes,
		PriorityGroups: map[string]config.PriorityGroup{"default": {Weight: 1}},
		Keys: map[string]config.KeyPolicy{
			"all":  {Group: "default"},
			"only": {Group: "default", Models: []string{"model:other"}}, // as config load normalizes "other"
		},
	}
	r := chi.NewRouter()
	New(cfg, mgr, sched.New(), st).Mount(r)
	// the web UI's catch-all, as main.go mounts it last: /props must not reach it
	r.Handle("/*", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>spa</html>"))
	}))
	return r
}

func getProps(t *testing.T, h http.Handler, path, key string) (int, string, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: not JSON (%d %s): %s", path, rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	return rec.Code, rec.Header().Get("Content-Type"), out
}

func TestPropsPassesTheBackendsReplyThrough(t *testing.T) {
	h := propsRig(t, map[string]config.Model{"m": modelTo(t, fakeProps(t).URL, "chat")}, nil)
	for _, path := range []string{"/v1/props?model=m", "/props?model=m"} {
		code, ct, out := getProps(t, h, path, "all")
		if code != 200 || out["chat_template"] != testTemplate || out["total_slots"] != 16.0 {
			t.Fatalf("%s: %d %v", path, code, out)
		}
		if dgs, _ := out["default_generation_settings"].(map[string]any); dgs["n_ctx"] != 131072.0 {
			t.Fatalf("%s: n_ctx = %v", path, out["default_generation_settings"])
		}
		if ct != "application/json; charset=utf-8" {
			t.Fatalf("%s: Content-Type %q, want the backend's", path, ct)
		}
	}
}

func TestPropsRefusals(t *testing.T) {
	props := fakeProps(t).URL
	h := propsRig(t, map[string]config.Model{
		"m":     modelTo(t, props, "chat"),
		"other": modelTo(t, props, "chat"),
		"bare":  modelTo(t, fakeNoProps(t).URL, "chat"),
	}, map[string]config.Lane{"lane": {Members: []config.LaneMember{{Model: "m"}, {Model: "other"}}}})
	for _, c := range []struct {
		path, key string
		code      int
	}{
		{"/v1/props", "all", 400},            // no model: never a guess
		{"/props", "all", 400},               // ... and not the web UI at the root
		{"/v1/props?model=nope", "all", 404}, // unknown model
		{"/v1/props?model=lane", "all", 400}, // lane: members' templates differ
		{"/v1/props?model=m", "only", 403},   // the key's models do not reach m
		{"/v1/props?model=other", "only", 200},
		{"/v1/props?model=bare", "all", 404}, // backend without /props
	} {
		code, _, out := getProps(t, h, c.path, c.key)
		if code != c.code {
			t.Errorf("%s as %s: %d %v, want %d", c.path, c.key, code, out, c.code)
		}
		if c.code != 200 {
			if e, _ := out["error"].(map[string]any); e == nil || e["message"] == "" {
				t.Errorf("%s: error body %v, want {error: {message}}", c.path, out)
			}
		}
	}
}

func TestPropsRemoteIsNotFound(t *testing.T) {
	treatAsRemote(t)
	h := propsRig(t, map[string]config.Model{"fw": modelTo(t, "http://127.0.0.1:9", "chat")}, nil)
	if code, _, out := getProps(t, h, "/v1/props?model=fw", "all"); code != 404 {
		t.Fatalf("%d %v, want 404", code, out)
	}
}

func TestPropsRejectsPost(t *testing.T) {
	h := propsRig(t, map[string]config.Model{"m": modelTo(t, fakeProps(t).URL, "chat")}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/props?model=m", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d, want 405", rec.Code)
	}
}
