package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/cacheattr"
	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/sched"
	"github.com/iodesystems/corrallm/internal/slotcache"
	"github.com/iodesystems/corrallm/internal/store"
)

// kvFullBody is llama-server's reply to a batch it cannot fit in the KV
// cache (format_error_response, ERROR_TYPE_SERVER).
const kvFullBody = `{"error":{"code":500,"message":"Context size has been exceeded.","type":"server_error"}}`

func TestKVFullRetriedOnceBeforeAnyByte(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(kvFullBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chatReply))
	}))
	t.Cleanup(up.Close)
	h, st := refusalRig(t, map[string]config.Model{"swift": modelTo(t, up.URL, "chat")}, nil)
	rec := post(h, "swift")
	if rec.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("status %d after %d upstream calls, want 200 after 2: %s", rec.Code, hits.Load(), rec.Body.String())
	}
	rows, _ := st.RecentActivity(store.Window{}, 10, "", "", "")
	if len(rows) != 1 || !strings.Contains(rows[0].Note, "kv-full-retried") {
		t.Fatalf("rows %+v, want one row noting kv-full-retried", rows)
	}
}

func TestKVFullSecondTimePassesThrough(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(kvFullBody))
	}))
	t.Cleanup(up.Close)
	h, _ := refusalRig(t, map[string]config.Model{"swift": modelTo(t, up.URL, "chat")}, nil)
	rec := post(h, "swift")
	if rec.Code != http.StatusInternalServerError || hits.Load() != 2 || !strings.Contains(rec.Body.String(), kvFullText) {
		t.Fatalf("status %d after %d calls, body %q: want llama-server's 500 after 2", rec.Code, hits.Load(), rec.Body.String())
	}
}

// Once a stream started the error event is the caller's: no retry.
func TestKVFullAfterStreamStartNotRetried(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"o\"}}]}\n\n"))
		_, _ = w.Write([]byte("error: " + kvFullBody + "\n\n"))
	}))
	t.Cleanup(up.Close)
	h, _ := refusalRig(t, map[string]config.Model{"swift": modelTo(t, up.URL, "chat")}, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swift","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Corrallm-Key", "k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if hits.Load() != 1 || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), kvFullText) {
		t.Fatalf("status %d after %d calls, body %q: want the stream and its error passed through once", rec.Code, hits.Load(), rec.Body.String())
	}
}

// Another 500 is not the KV-full one: passed through, not retried.
func TestOther500NotRetried(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":500,"message":"Compute error.","type":"server_error"}}`))
	}))
	t.Cleanup(up.Close)
	h, _ := refusalRig(t, map[string]config.Model{"swift": modelTo(t, up.URL, "chat")}, nil)
	if rec := post(h, "swift"); rec.Code != http.StatusInternalServerError || hits.Load() != 1 {
		t.Fatalf("status %d after %d calls, want 500 after 1", rec.Code, hits.Load())
	}
}

// Two requests whose asks do not fit the pool together are served one at a
// time although the model has two slots; the second is noted as held.
func TestKVPoolSerializesOverPool(t *testing.T) {
	var cur, peak atomic.Int32
	gate := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-gate
		cur.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chatReply))
	}))
	t.Cleanup(up.Close)
	m := modelTo(t, up.URL, "chat")
	m.MaxConcurrent = 2
	m.KVPool = &config.KVPool{Tokens: 100, ReserveTokens: 50} // ~70 each: two do not fit
	h, st := refusalRig(t, map[string]config.Model{"swift": m}, nil)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i] = post(h, "swift").Code }()
	}
	deadline := time.Now().Add(2 * time.Second)
	for cur.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // a second request, if admitted, would arrive now
	close(gate)
	wg.Wait()
	if codes[0] != 200 || codes[1] != 200 || peak.Load() != 1 {
		t.Fatalf("codes %v, peak concurrency %d: want 200s, one at a time", codes, peak.Load())
	}
	rows, _ := st.RecentActivity(store.Window{}, 10, "", "", "")
	held := 0
	for _, r := range rows {
		if strings.Contains(r.Note, "kv-pool-held") {
			held++
		}
	}
	if held != 1 {
		t.Errorf("%d rows note kv-pool-held, want 1: %+v", held, rows)
	}
}

func TestKVAskEstimate(t *testing.T) {
	p := &Proxy{}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	body := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("x", 4000) + `"}]}`)
	m := config.Model{KVPool: &config.KVPool{Tokens: 188416}}
	if a := p.kvAsk(r, config.Model{}, body); a != nil {
		t.Fatalf("no kvPool: ask %+v, want nil", a)
	}
	a := p.kvAsk(r, m, body)
	prompt := kvTokens(len(body))
	if a.Tokens != prompt+config.DefaultKVReserveTokens || a.Pool != 188416 || a.Bypass != config.DefaultKVBypassFor {
		t.Errorf("ask %+v, want %d + default reserve, pool 188416, default bypass", a, prompt)
	}
	small := []byte(`{"max_tokens":100,"messages":[]}`)
	if a := p.kvAsk(r, m, small); a.Tokens != kvTokens(len(small))+100 {
		t.Errorf("max_tokens 100: %d, want prompt + 100", a.Tokens)
	}
	m.ContextPerRequest = 500
	if a := p.kvAsk(r, m, body); a.Tokens != 500 {
		t.Errorf("contextPerRequest 500: %d, want the cap", a.Tokens)
	}
}

func TestKVAskAccount(t *testing.T) {
	p := &Proxy{}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	body := []byte(`{"max_tokens":100,"messages":[{"role":"user","content":"` + strings.Repeat("x", 4000) + `"}]}`)
	m := config.Model{KVPool: &config.KVPool{Tokens: 188416}, ContextPerRequest: 500}
	c := p.kvAsk(r, m, body).Account
	est := kvTokens(len(body))
	if c.BodyBytes != len(body) || c.BodyEst != est || c.Prompt != est || c.UsedPrev || c.Reserve != 100 ||
		c.MaxTokens != 100 || c.Uncapped != est+100 || !c.Capped {
		t.Errorf("account %+v, want body %d est %d reserve 100 max_tokens 100 uncapped %d capped", c, len(body), est, est+100)
	}
}

func TestKVRowOutcomesAndRefusal(t *testing.T) {
	a := &sched.KVAsk{Tokens: 1000, Account: sched.KVAccount{Prompt: 800, Reserve: 200}}
	cases := []struct {
		retried, seen bool
		want          string
	}{
		{false, false, store.KVFullNone}, {true, false, store.KVFullRetriedOK},
		{true, true, store.KVFullRetriedFailed}, {false, true, store.KVFullMidStream},
	}
	for _, c := range cases {
		if got := kvRow(a, usage{}, 0, c.retried, c.seen, 200, "").KVFull; got != c.want {
			t.Errorf("retried %v seen %v: %q, want %q", c.retried, c.seen, got, c.want)
		}
	}
	k := kvRow(a, usage{PromptTokens: 700, CompletionTokens: 600}, 2*time.Second, false, false, 200, "")
	if !k.Measured || k.Overshoot != 300 || k.HoldMS != 2000 {
		t.Errorf("row %+v, want overshoot +300, hold 2000", k)
	}
	k = kvRow(a, usage{PromptTokens: 100, CompletionTokens: 50}, 0, false, false, 200, "")
	if k.Overshoot != -850 {
		t.Errorf("overshoot %d, want -850 (over-charged)", k.Overshoot)
	}
	k = kvRow(a, usage{}, 0, false, false, 400, "request (89653 tokens) exceeds the available context size (86016 tokens)")
	if k.Measured || k.CapReq != 89653 || k.CapLimit != 86016 {
		t.Errorf("refusal row %+v, want unmeasured, cap 89653 / 86016", k)
	}
	if k := kvRow(a, usage{}, 0, false, false, 200, "request (1 tokens) exceeds the available context size (2 tokens)"); k.CapReq != 0 {
		t.Errorf("a 200 is not a refusal: %+v", k)
	}
	if kvRow(nil, usage{}, 0, false, false, 200, "") != nil {
		t.Error("no ask: want nil row")
	}
}

// End to end: the row of a KV-full retry carries the outcome, the charge and
// the reply's usage; ZDR keeps the numbers.
func TestKVRowPersistedOnRetry(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(kvFullBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(chatReply))
	}))
	t.Cleanup(up.Close)
	m := modelTo(t, up.URL, "chat")
	m.KVPool = &config.KVPool{Tokens: 100000, ReserveTokens: 50}
	h, st := refusalRig(t, map[string]config.Model{"swift": m}, nil)
	if rec := post(h, "swift"); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	rows, err := st.KVRows("swift", 0, time.Now().Add(time.Hour).UnixMilli())
	if err != nil || len(rows) != 1 {
		t.Fatalf("kv rows %+v err %v, want 1", rows, err)
	}
	k := rows[0]
	if k.KVFull != store.KVFullRetriedOK || k.Reserve != 50 || k.Charged != k.PromptEst+50 || k.BodyBytes == 0 ||
		!k.Measured || k.PromptTokens != 1 || k.CompletionTokens != 1 || k.Overshoot != 2-k.Charged {
		t.Errorf("kv row %+v", k)
	}
}

func TestKVRowContextRefusal(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"request (89653 tokens) exceeds the available context size (86016 tokens)","type":"exceed_context_size_error"}}`))
	}))
	t.Cleanup(up.Close)
	m := modelTo(t, up.URL, "chat")
	m.KVPool = &config.KVPool{Tokens: 100000}
	h, st := refusalRig(t, map[string]config.Model{"swift": m}, nil)
	if rec := post(h, "swift"); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	rows, _ := st.KVRows("swift", 0, time.Now().Add(time.Hour).UnixMilli())
	if len(rows) != 1 || rows[0].CapReq != 89653 || rows[0].CapLimit != 86016 || rows[0].Measured {
		t.Fatalf("kv rows %+v, want one refusal 89653 / 86016", rows)
	}
}

func TestKVFullReply(t *testing.T) {
	errJSON := []byte(`{"error":{"code":500,"message":"Context size has been exceeded.","type":"server_error"}}`)
	sseErr := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: " + string(errJSON) + "\n\n")
	quoted := []byte(`{"choices":[{"message":{"content":"The server said: Context size has been exceeded."}}]}`)
	quotedSSE := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Context size has been exceeded.\"}}]}\n\n")
	cases := []struct {
		name      string
		status    int
		buf, tail []byte
		want      bool
	}{
		{"500 json error", 500, errJSON, nil, true},
		{"200 sse error frame in buf", 200, sseErr, nil, true},
		{"200 sse error frame in tail", 200, []byte("data: {}\n\n"), sseErr, true},
		{"200 quoted in content", 200, quoted, nil, false},
		{"200 quoted in sse delta", 200, quotedSSE, nil, false},
		{"200 no text", 200, []byte(`{"ok":1}`), nil, false},
	}
	for _, c := range cases {
		if got := kvFullReply(c.status, c.buf, c.tail); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestKVHoldPerBackend(t *testing.T) {
	var h kvHold
	h.add("a", 2*time.Second) // a fallback walk: a held it, then spilled
	h.add("b", time.Second)   // b's first attempt
	h.add("b", 3*time.Second) // b's KV-full retry, same backend
	if h.by != "b" || h.d != 4*time.Second {
		t.Errorf("hold %+v, want b's 4s only", h)
	}
	h.add("c", 0)
	if h.d != 0 {
		t.Errorf("hold %v after moving to c, want 0", h.d)
	}
}

// kvAskAfter is the ask for body on a conversation whose previous turn
// (body prevBody bytes, ctx tokens) the tracker holds; prevBody 0 = the turn is
// unknown to it.
func kvAskAfter(t *testing.T, conv string, prevBody, ctx int, body []byte) *sched.KVAsk {
	t.Helper()
	p := &Proxy{cacheTracker: cacheattr.NewTracker(0, nil)}
	turn, ok := slotcache.Inspect("k", conv, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	if !ok {
		t.Fatal("no turn")
	}
	if ctx > 0 {
		p.cacheTracker.Observe(cacheattr.Obs{Served: "swift", Instance: "i", Slot: -1, TS: time.Now().UnixMilli(),
			PromptTokens: ctx - 100, CompletionTokens: 100, BodyBytes: prevBody, Turn: &turn})
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r = r.WithContext(context.WithValue(r.Context(), conversationCtxKey{}, conversation{id: turn.Key, turn: &turn, bodyBytes: len(body)}))
	return p.kvAsk(r, config.Model{KVPool: &config.KVPool{Tokens: 188416}}, body)
}

func TestKVAskMultiTurn(t *testing.T) {
	body := []byte(`{"max_tokens":100,"messages":[{"role":"user","content":"` + strings.Repeat("x", 6000) + `"}]}`)
	n := len(body)
	// Known previous body, smaller: previous context + the growth in tokens.
	a := kvAskAfter(t, "c1", n-3300, 50000, body)
	if want := 50000 + kvTokens(3300); a.Account.Prompt != want || !a.Account.UsedPrev || a.Account.PrevBodyBytes != n-3300 || a.Tokens != want+100 {
		t.Errorf("delta: %+v tokens %d, want prompt %d from prev + growth", a.Account, a.Tokens, want)
	}
	// Previous body unknown (seeded): the larger of body estimate and previous context.
	a = kvAskAfter(t, "c2", 0, 50000, body)
	if a.Account.Prompt != 50000 || !a.Account.UsedPrev || a.Account.PrevBodyBytes != 0 {
		t.Errorf("no prev body, big ctx: %+v, want prompt 50000 (max)", a.Account)
	}
	a = kvAskAfter(t, "c3", 0, 500, body)
	if est := kvTokens(n); a.Account.Prompt != est || a.Account.UsedPrev {
		t.Errorf("no prev body, small ctx: %+v, want body estimate %d", a.Account, est)
	}
	// Previous body larger than this one (a compacted conversation): the max rule.
	a = kvAskAfter(t, "c4", n+5000, 50000, body)
	if a.Account.Prompt != 50000 || !a.Account.UsedPrev {
		t.Errorf("shrunk body: %+v, want prompt 50000 (max)", a.Account)
	}
	// No previous turn at all.
	a = kvAskAfter(t, "c5", 0, 0, body)
	if a.Account.Prompt != kvTokens(n) || a.Account.UsedPrev || a.Account.PrevCtx != 0 {
		t.Errorf("first turn: %+v, want body estimate", a.Account)
	}
}
