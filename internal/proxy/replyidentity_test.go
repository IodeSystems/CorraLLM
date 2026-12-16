package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/iodesystems/corrallm/internal/config"
)

// OpenRouter's way: a reply names its provider, and its id finds it again.

func identityWriter(provider, reqID string) *costWriter {
	return &costWriter{provider: provider, requestID: reqID}
}

func TestWithIdentityAddsWhatIsMissing(t *testing.T) {
	c := identityWriter("local-qwen4", "tkt_x")
	for _, tc := range []struct{ name, in, want string }{
		{"completion without either", `{"choices":[],"model":"q"}`, `{"provider":"local-qwen4","id":"tkt_x","choices":[],"model":"q"}`},
		{"upstream id kept", `{"id":"chatcmpl-1","choices":[]}`, `{"provider":"local-qwen4","id":"chatcmpl-1","choices":[]}`},
		{"upstream provider and id kept", `{"id":"gen-1","provider":"OpenAI","choices":[]}`, `{"id":"gen-1","provider":"OpenAI","choices":[]}`},
		{"not a completion: no id", `{"object":"list","data":[]}`, `{"provider":"local-qwen4","object":"list","data":[]}`},
		{"empty object", `{}`, `{"provider":"local-qwen4"}`},
		{"sse line", "data: {\"choices\":[{\"delta\":{}}]}\n", "data: {\"provider\":\"local-qwen4\",\"id\":\"tkt_x\",\"choices\":[{\"delta\":{}}]}\n"},
		{"sse done", "data: [DONE]\n", "data: [DONE]\n"},
		{"sse comment", ": x-corrallm-served: m\n", ": x-corrallm-served: m\n"},
		{"nested provider is not top-level", `{"choices":[{"provider":"x"}]}`, `{"provider":"local-qwen4","id":"tkt_x","choices":[{"provider":"x"}]}`},
		{"broken json untouched", `{"choices":[`, `{"choices":[`},
	} {
		if got := string(c.withIdentity([]byte(tc.in))); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	if got := string(identityWriter("", "").withIdentity([]byte(`{"choices":[]}`))); got != `{"choices":[]}` {
		t.Errorf("nothing to add changed the body: %s", got)
	}
}

func TestExtractReplyIdentity(t *testing.T) {
	if id, m := extractReplyIdentity([]byte(`{"id":"chatcmpl-9","model":"qwen4","choices":[]}`), false); id != "chatcmpl-9" || m != "qwen4" {
		t.Errorf("buffered = %q %q", id, m)
	}
	sse := "data: {\"choices\":[]}\n\ndata: {\"id\":\"c-2\",\"model\":\"qwen4\",\"choices\":[]}\n\ndata: [DONE]\n\n"
	if id, m := extractReplyIdentity([]byte(sse), true); id != "c-2" || m != "qwen4" {
		t.Errorf("streamed = %q %q", id, m)
	}
	ant := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude\"}}\n\n"
	if id, m := extractReplyIdentity([]byte(ant), true); id != "msg_1" || m != "claude" {
		t.Errorf("anthropic = %q %q", id, m)
	}
}

func ask(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Corrallm-Key", "k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestReplyNamesItsProviderBuffered(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-up","model":"qwen4-up","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`))
	}))
	t.Cleanup(up.Close)
	h, st := refusalRig(t, map[string]config.Model{"m": modelTo(t, up.URL, "chat")},
		map[string]config.Lane{"ab": {Members: []config.LaneMember{{Model: "m"}}}})
	rec := ask(t, h, `{"model":"ab","messages":[{"role":"user","content":"hi"}]}`)
	var body struct{ ID, Provider, Model string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if body.Provider != "m" || body.ID != "chatcmpl-up" || body.Model != "qwen4-up" {
		t.Errorf("body id/provider/model = %q %q %q, want the upstream's id and model, provider m", body.ID, body.Provider, body.Model)
	}
	rows := rowsOf(t, st)
	if len(rows) != 1 || rows[0].UpstreamID != "chatcmpl-up" || rows[0].UpstreamModel != "qwen4-up" || rows[0].Streamed {
		t.Errorf("rows %+v: want upstream id/model recorded, not streamed", rows)
	}
	if tk, err := st.ActivityByUpstreamID("chatcmpl-up"); err != nil || tk != rec.Header().Get(HeaderRequestID) || tk == "" {
		t.Errorf("by upstream id = %q %v, want the request id %q", tk, err, rec.Header().Get(HeaderRequestID))
	}
}

func TestReplyNamesItsProviderOnEveryChunk(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"h\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(up.Close)
	h, st := refusalRig(t, map[string]config.Model{"m": modelTo(t, up.URL, "chat")},
		map[string]config.Lane{"ab": {Members: []config.LaneMember{{Model: "m"}}}})
	rec := ask(t, h, `{"model":"ab","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	reqID := rec.Header().Get(HeaderRequestID)
	n := 0
	for _, l := range strings.Split(rec.Body.String(), "\n") {
		data, ok := strings.CutPrefix(l, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		n++
		var c struct {
			ID, Provider string
			Usage        map[string]any
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("chunk %q: %v", data, err)
		}
		if c.Provider != "m" || c.ID != reqID {
			t.Errorf("chunk %s: want provider m and id %q (the upstream sent none)", data, reqID)
		}
		if c.Usage != nil && c.Usage["cost_source"] == nil {
			t.Errorf("usage chunk lost its cost: %s", data)
		}
	}
	if n != 2 {
		t.Errorf("%d data chunks, want 2: %s", n, rec.Body)
	}
	if rows := rowsOf(t, st); len(rows) != 1 || !rows[0].Streamed || rows[0].UpstreamID != "" {
		t.Errorf("rows %+v: want one streamed row with no upstream id", rows)
	}
}

func TestReplyKeepsAnUpstreamsOwnProvider(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"gen-or\",\"provider\":\"Fireworks\",\"model\":\"qwen/qwen4\",\"choices\":[{\"delta\":{\"content\":\"h\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(up.Close)
	h, st := refusalRig(t, map[string]config.Model{"or": modelTo(t, up.URL, "chat")},
		map[string]config.Lane{"ab": {Members: []config.LaneMember{{Model: "or"}}}})
	rec := ask(t, h, `{"model":"ab","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(rec.Body.String(), `data: {"id":"gen-or","provider":"Fireworks","model":"qwen/qwen4",`) {
		t.Errorf("an upstream's own id/provider/model changed: %s", rec.Body)
	}
	if rows := rowsOf(t, st); len(rows) != 1 || rows[0].UpstreamID != "gen-or" || rows[0].UpstreamModel != "qwen/qwen4" {
		t.Errorf("rows %+v", rows)
	}
}

// A body too big to hold whole goes through without an identity rather than
// risk doubling an upstream's provider past what was held.
func TestBigBodyGoesThroughUnchanged(t *testing.T) {
	big := `{"choices":[{"message":{"content":"` + strings.Repeat("x", 3*costWindow) + `"}}],"usage":{"prompt_tokens":1}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(big))
	}))
	t.Cleanup(up.Close)
	h, _ := refusalRig(t, map[string]config.Model{"m": modelTo(t, up.URL, "chat")},
		map[string]config.Lane{"ab": {Members: []config.LaneMember{{Model: "m"}}}})
	rec := ask(t, h, `{"model":"ab","messages":[{"role":"user","content":"hi"}]}`)
	if !strings.HasPrefix(rec.Body.String(), `{"choices":`) || !json.Valid(rec.Body.Bytes()) {
		t.Errorf("big body: starts %q, valid %v", rec.Body.String()[:20], json.Valid(rec.Body.Bytes()))
	}
}

// identityRE matches what withIdentity adds: "provider", and a minted id.
var identityRE = regexp.MustCompile(`"provider":"[^"]*",?|"id":"tkt_[^"]*",?`)

// withoutIdentity takes the reply identity back out, for tests that compare
// a reply byte for byte with what the backend sent.
func withoutIdentity(s string) string { return identityRE.ReplaceAllString(s, "") }
