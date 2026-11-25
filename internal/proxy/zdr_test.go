package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
	"github.com/iodesystems/corrallm/internal/sched"
	"github.com/iodesystems/corrallm/internal/store"
)

// zdrUpstream is a fake backend that records the bodies it receives.
type zdrUpstream struct {
	mu     sync.Mutex
	bodies []map[string]any
	srv    *httptest.Server
}

func newZDRUpstream(t *testing.T) *zdrUpstream {
	u := &zdrUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		u.mu.Lock()
		u.bodies = append(u.bodies, m)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"the secret reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *zdrUpstream) hits() int { u.mu.Lock(); defer u.mu.Unlock(); return len(u.bodies) }
func (u *zdrUpstream) last() map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.bodies) == 0 {
		return nil
	}
	return u.bodies[len(u.bodies)-1]
}

// zdrRig: remote = Type "remote" (isRemote overridden), keys "k" (plain) and
// "zk" (zdr).
func zdrRig(t *testing.T, models map[string]config.Model, lanes map[string]config.Lane) (http.Handler, *store.Store) {
	t.Helper()
	prev := isRemote
	isRemote = func(m config.Model) bool { return m.Type == "remote" }
	t.Cleanup(func() { isRemote = prev })
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr := proc.NewManager(&config.Config{})
	t.Cleanup(mgr.Shutdown)
	cfg := &config.Config{
		Models: models, Lanes: lanes,
		PriorityGroups: map[string]config.PriorityGroup{"default": {Weight: 1}},
		Keys: map[string]config.KeyPolicy{
			"k":  {Group: "default"},
			"zk": {Group: "default", ZDR: true},
		},
	}
	r := chi.NewRouter()
	New(cfg, mgr, sched.New(), st).Mount(r)
	return r, st
}

func zdrPost(h http.Handler, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Corrallm-Key", key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func chatBody(model, extra string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"the secret prompt"}]` + extra + `}`
}

// lastRow is the newest activity row with its payload.
func lastRow(t *testing.T, st *store.Store) store.Activity {
	t.Helper()
	rows, err := st.RecentActivity(store.Window{}, 1, "", "", "")
	if err != nil || len(rows) == 0 {
		t.Fatalf("no activity row: %v", err)
	}
	a, err := st.ActivityByID(rows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func assertZDRRow(t *testing.T, rec *httptest.ResponseRecorder, a store.Activity) {
	t.Helper()
	if rec.Header().Get(HeaderZDR) != "1" {
		t.Errorf("%s = %q, want 1", HeaderZDR, rec.Header().Get(HeaderZDR))
	}
	if !a.ZDR {
		t.Errorf("row not marked zdr: %+v", a)
	}
	if a.ReqBody != "" || a.RespBody != "" || a.RespHeaders != "" {
		t.Errorf("payload stored under zdr: req=%q resp=%q", a.ReqBody, a.RespBody)
	}
	if strings.Contains(a.Error, "secret") || strings.Contains(a.Note, "secret") {
		t.Errorf("content in row text: %+v", a)
	}
}

func TestZDRKeySkipsThePayload(t *testing.T) {
	up := newZDRUpstream(t)
	h, st := zdrRig(t, map[string]config.Model{"loc": modelTo(t, up.srv.URL, "chat")}, nil)
	rec := zdrPost(h, "zk", chatBody("loc", ""))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	a := lastRow(t, st)
	assertZDRRow(t, rec, a)
	if a.PromptTokens != 5 || a.CompletionTokens != 3 || a.Served != "loc" || a.Key != "zk" {
		t.Errorf("metadata lost: %+v", a)
	}
}

// Without ZDR nothing changes: the payload is captured, no header, no marker,
// and the body reaches the backend as sent.
func TestNonZDRRequestIsUnchanged(t *testing.T) {
	up := newZDRUpstream(t)
	h, st := zdrRig(t, map[string]config.Model{"loc": modelTo(t, up.srv.URL, "chat")}, nil)
	rec := zdrPost(h, "k", chatBody("loc", ""))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	a := lastRow(t, st)
	if a.ZDR || rec.Header().Get(HeaderZDR) != "" {
		t.Errorf("zdr applied to a plain request")
	}
	if !strings.Contains(a.ReqBody, "the secret prompt") || !strings.Contains(a.RespBody, "the secret reply") {
		t.Errorf("payload not captured: req=%q resp=%q", a.ReqBody, a.RespBody)
	}
	if _, ok := up.last()["store"]; ok {
		t.Errorf("store added to a plain request: %v", up.last())
	}
}

func TestZDRRequestFieldSkipsThePayload(t *testing.T) {
	for _, extra := range []string{`,"provider":{"zdr":true}`, `,"provider":{"data_collection":"deny"}`} {
		up := newZDRUpstream(t)
		h, st := zdrRig(t, map[string]config.Model{"loc": modelTo(t, up.srv.URL, "chat")}, nil)
		rec := zdrPost(h, "k", chatBody("loc", extra))
		if rec.Code != 200 {
			t.Fatalf("%s: status %d", extra, rec.Code)
		}
		assertZDRRow(t, rec, lastRow(t, st))
		// corrallm's fields are not forwarded to a non-OpenRouter upstream.
		if _, ok := up.last()["provider"]; ok {
			t.Errorf("%s: provider forwarded: %v", extra, up.last())
		}
	}
}

// A request cannot turn its key's ZDR off.
func TestRequestCannotTurnOffKeyZDR(t *testing.T) {
	up := newZDRUpstream(t)
	h, st := zdrRig(t, map[string]config.Model{"loc": modelTo(t, up.srv.URL, "chat")}, nil)
	rec := zdrPost(h, "zk", chatBody("loc", `,"provider":{"zdr":false,"data_collection":"allow"}`))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	assertZDRRow(t, rec, lastRow(t, st))
}

// A child of a ZDR key runs under ZDR, and its parent cannot PATCH it off.
func TestChildOfZDRKeyInheritsIt(t *testing.T) {
	up := newZDRUpstream(t)
	h, st := zdrRig(t, map[string]config.Model{"loc": modelTo(t, up.srv.URL, "chat")}, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/keys", strings.NewReader(`{"label":"proj"}`))
	req.Header.Set("Authorization", "Bearer zk")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint: %d %s", rec.Code, rec.Body)
	}
	var child struct {
		Key string `json:"key"`
		ZDR bool   `json:"zdr"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &child)
	if !child.ZDR {
		t.Errorf("minted view does not show zdr: %s", rec.Body)
	}
	out := zdrPost(h, child.Key, chatBody("loc", ""))
	if out.Code != 200 {
		t.Fatalf("child request: %d", out.Code)
	}
	assertZDRRow(t, out, lastRow(t, st))

	req = httptest.NewRequest(http.MethodPatch, "/v1/keys/"+child.Key, strings.NewReader(`{"zdr":false}`))
	req.Header.Set("Authorization", "Bearer zk")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("PATCH zdr:false under a zdr parent = %d, want 400", rec.Code)
	}
}

// A remote not marked zdr is refused before any upstream call, and nothing is
// billed.
func TestZDRRefusesANonZDRRemote(t *testing.T) {
	up := newZDRUpstream(t)
	h, st := zdrRig(t, map[string]config.Model{
		"far": modelTo(t, up.srv.URL, "remote"),
		"loc": modelTo(t, up.srv.URL, "chat"),
	}, nil)
	rec := zdrPost(h, "zk", chatBody("far", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403: %s", rec.Code, rec.Body)
	}
	var e struct {
		Error struct{ Type, Code, Message string }
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Error.Type != "zdr_unavailable" || e.Error.Code != "zdr_unavailable" || !strings.Contains(e.Error.Message, "loc") {
		t.Errorf("error = %+v", e.Error)
	}
	if up.hits() != 0 {
		t.Errorf("upstream called %d times", up.hits())
	}
	a := lastRow(t, st)
	assertZDRRow(t, rec, a)
	if a.Status != 403 || a.CostUSD != 0 || a.PromptTokens != 0 {
		t.Errorf("row = %+v", a)
	}
}

// A zdr-marked remote is served, and gets the provider's own flag.
func TestZDRRemoteGetsTheProviderFlag(t *testing.T) {
	prev := providerOf
	t.Cleanup(func() { providerOf = prev })
	for _, tc := range []struct {
		provider string
		check    func(map[string]any) bool
	}{
		// Only corrallm's fields go; a caller's other provider preferences
		// pass through as they always did.
		{"openai", func(b map[string]any) bool { return b["store"] == false && noZDRFields(b) }},
		{"openrouter", func(b map[string]any) bool {
			p, _ := b["provider"].(map[string]any)
			return p["zdr"] == true && p["order"] != nil && b["store"] == nil
		}},
		{"anthropic", func(b map[string]any) bool { return b["store"] == nil && noZDRFields(b) }},
	} {
		providerOf = func(config.Model) string { return tc.provider }
		up := newZDRUpstream(t)
		m := modelTo(t, up.srv.URL, "remote")
		m.ProviderZDR = true
		h, st := zdrRig(t, map[string]config.Model{"far": m}, nil)
		rec := zdrPost(h, "k", chatBody("far", `,"provider":{"zdr":true,"order":["x"]}`))
		if rec.Code != 200 {
			t.Fatalf("%s: status %d %s", tc.provider, rec.Code, rec.Body)
		}
		if !tc.check(up.last()) {
			t.Errorf("%s: upstream body = %v", tc.provider, up.last())
		}
		assertZDRRow(t, rec, lastRow(t, st))
	}
}

func noZDRFields(b map[string]any) bool {
	p, _ := b["provider"].(map[string]any)
	_, z := p["zdr"]
	_, d := p["data_collection"]
	return !z && !d && p["order"] != nil
}

// A lane under ZDR skips its non-ZDR member instead of failing over to it;
// without ZDR the same lane serves from the remote as before.
func TestZDRLaneSkipsNonZDRMembers(t *testing.T) {
	far, loc := newZDRUpstream(t), newZDRUpstream(t)
	h, st := zdrRig(t, map[string]config.Model{
		"far": modelTo(t, far.srv.URL, "remote"),
		"loc": modelTo(t, loc.srv.URL, "chat"),
	}, map[string]config.Lane{"chat": {Members: []config.LaneMember{{Model: "far"}, {Model: "loc"}}}})
	rec := zdrPost(h, "zk", chatBody("chat", ""))
	if rec.Code != 200 || rec.Header().Get(HeaderServed) != "loc" {
		t.Fatalf("status %d served %q", rec.Code, rec.Header().Get(HeaderServed))
	}
	if far.hits() != 0 {
		t.Errorf("non-zdr member called %d times", far.hits())
	}
	assertZDRRow(t, rec, lastRow(t, st))

	rec = zdrPost(h, "k", chatBody("chat", ""))
	if rec.Code != 200 || rec.Header().Get(HeaderServed) != "far" {
		t.Errorf("plain request: status %d served %q, want far", rec.Code, rec.Header().Get(HeaderServed))
	}
}

// A local backend that writes prompts to disk is not ZDR-eligible; neither is
// an unmarked remote.
func TestZDREligibility(t *testing.T) {
	prev := isRemote
	isRemote = func(m config.Model) bool { return m.Type == "remote" }
	t.Cleanup(func() { isRemote = prev })
	for _, tc := range []struct {
		m    config.Model
		want bool
	}{
		{config.Model{Type: "chat", Cmd: "llama-server -m x.gguf"}, true},
		{config.Model{Type: "chat", Cmd: "llama-server -m x.gguf --log-prompts-dir /var/p"}, false},
		{config.Model{Type: "chat", Cmd: "LLAMA_ARG_LOG_PROMPTS_DIR=/p llama-server"}, false},
		{config.Model{Type: "chat", Placements: []config.Placement{{Server: "a", Cmd: "llama-server --log-prompts-dir /p"}}}, false},
		{config.Model{Type: "remote"}, false},
		{config.Model{Type: "remote", ZDR: true}, true},
		{config.Model{Type: "remote", ProviderZDR: true}, true},
	} {
		if got := zdrEligible(tc.m); got != tc.want {
			t.Errorf("%+v: eligible = %v, want %v", tc.m, got, tc.want)
		}
	}
}

// The slot cache never saves a ZDR conversation (slots.go → Vacate).
func TestZDRSkipsSlotSave(t *testing.T) {
	var mu sync.Mutex
	var actions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		actions = append(actions, r.URL.Query().Get("action"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"n_saved":1,"n_written":1}`))
	}))
	t.Cleanup(srv.Close)
	p := &Proxy{}
	p.SetSlotCache(t.TempDir(), 1<<30)
	tgt, err := config.Model{Proxy: modelTo(t, srv.URL, "chat").Proxy}.ProxyTarget()
	if err != nil {
		t.Fatal(err)
	}
	backend := config.Model{Cmd: "llama-server"}
	big := `{"model":"m","messages":[{"role":"system","content":"` + strings.Repeat("s", minSlotBytes) + `"},{"role":"user","content":"x"}]}`
	req := func(zdr bool) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(big))
		r.Header.Set("Content-Type", "application/json")
		if zdr {
			r = r.WithContext(withZDR(r.Context()))
		}
		return r
	}
	ctx := context.Background()
	p.swapSlot(ctx, tgt, "m", backend, "k1", req(false), []byte(big)) // conv A resident
	p.swapSlot(ctx, tgt, "m", backend, "k2", req(true), []byte(big))  // ZDR: saves A, marks empty
	p.swapSlot(ctx, tgt, "m", backend, "k3", req(false), []byte(big)) // must not save the ZDR one
	mu.Lock()
	defer mu.Unlock()
	saves := 0
	for _, a := range actions {
		if a == "save" {
			saves++
		}
	}
	if saves != 1 {
		t.Errorf("slot actions = %v, want exactly one save (conversation A's)", actions)
	}
}

func TestZDRInCapabilities(t *testing.T) {
	h, _ := zdrRig(t, map[string]config.Model{"loc": {Type: "chat"}}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	var caps map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	z, _ := caps["zdr"].(map[string]any)
	ref, _ := z["refusal"].(map[string]any)
	if ref["status"] != float64(403) || ref["type"] != "zdr_unavailable" {
		t.Errorf("zdr refusal = %v", ref)
	}
	if !strings.Contains(rec.Body.String(), `"zdr_unavailable"`) {
		t.Error("errors contract lacks zdr_unavailable")
	}
}

// A backend's error text may quote the prompt: under ZDR the row keeps the
// status, not the text.
func TestZDRDropsBackendErrorText(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"failed to parse: the secret prompt"}}`))
	}))
	t.Cleanup(up.Close)
	h, st := zdrRig(t, map[string]config.Model{"loc": modelTo(t, up.URL, "chat")}, nil)
	rec := zdrPost(h, "zk", chatBody("loc", ""))
	if rec.Code != 400 {
		t.Fatalf("status %d", rec.Code)
	}
	a := lastRow(t, st)
	assertZDRRow(t, rec, a)
	if !strings.Contains(a.Error, "not stored: zdr") {
		t.Errorf("error = %q", a.Error)
	}
	// Without ZDR the text is kept, as before.
	zdrPost(h, "k", chatBody("loc", ""))
	if a := lastRow(t, st); !strings.Contains(a.Error, "secret") {
		t.Errorf("plain error = %q", a.Error)
	}
}

func TestUsageCostInCapabilities(t *testing.T) {
	h, _ := zdrRig(t, map[string]config.Model{"loc": {Type: "chat"}}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	var caps map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	u, _ := caps["usage_cost"].(map[string]any)
	f, _ := u["fields"].(map[string]any)
	for _, k := range []string{"cost", "cost_source", "cost_currency"} {
		if _, ok := f[k]; !ok {
			t.Errorf("usage_cost.fields lacks %s", k)
		}
	}
	if s, _ := f["cost_currency"].(string); !strings.Contains(s, `"USD"`) {
		t.Errorf("cost_currency doc = %q", s)
	}
}
