package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

func TestThinkingOffForBasaltSetsBudgetOne(t *testing.T) {
	for _, tc := range []struct {
		body string
		want any // reasoning_budget_tokens after; nil: unchanged body
	}{
		{`{"chat_template_kwargs":{"enable_thinking":false}}`, 1.0},
		{`{"chat_template_kwargs":{"enable_thinking":false},"reasoning_budget_tokens":0}`, 1.0},
		{`{"reasoning_budget_tokens":0}`, 1.0},
		{`{"reasoning_effort":"none"}`, 1.0},
		{`{"thinking":{"type":"disabled"}}`, 1.0},
		{`{"chat_template_kwargs":{"enable_thinking":false},"reasoning_budget_tokens":5}`, nil}, // the caller's own cap
		{`{"chat_template_kwargs":{"enable_thinking":false},"reasoning_budget_tokens":-1}`, nil},
		{`{"chat_template_kwargs":{"enable_thinking":true}}`, nil},
		{`{"reasoning_effort":"low"}`, nil},
		{`{"messages":[]}`, nil}, // no opinion: the model's default
	} {
		out, changed := thinkingOffForBasalt([]byte(tc.body))
		if tc.want == nil {
			if changed || string(out) != tc.body {
				t.Errorf("%s: changed to %s", tc.body, out)
			}
			continue
		}
		var req map[string]any
		_ = json.Unmarshal(out, &req)
		if !changed || req["reasoning_budget_tokens"] != tc.want {
			t.Errorf("%s: got %s", tc.body, out)
		}
		if kw, ok := req["chat_template_kwargs"].(map[string]any); ok && kw["enable_thinking"] != false {
			t.Errorf("%s: the off switch must stay: %s", tc.body, out)
		}
	}
}

// withThinkingOffUntil calls the stage until the learn has run.
func withThinkingOffUntil(t *testing.T, p *Proxy, body string, h http.HandlerFunc) (string, string) {
	t.Helper()
	pr := backendProc(t, h)
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, note := p.withThinkingOff([]byte(body), "local-x", config.Model{}, pr)
		if _, ok := p.isBasalt("local-x", config.Model{}, pr); ok || time.Now().After(deadline) {
			out, note = p.withThinkingOff([]byte(body), "local-x", config.Model{}, pr)
			return string(out), note
		}
		_ = out
		time.Sleep(10 * time.Millisecond)
	}
}

func TestThinkingOffOnlyOnABasaltBuild(t *testing.T) {
	localOnly(t)
	const off = `{"chat_template_kwargs":{"enable_thinking":false}}`
	props := func(js string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/props" {
				_, _ = io.WriteString(w, js)
				return
			}
			http.NotFound(w, r)
		}
	}
	out, note := withThinkingOffUntil(t, &Proxy{}, off, props(`{"build_info":"basalt 0.10.0","basalt":{"version":"0.10.0"}}`))
	if note != "thinking-off budget=1" || out != `{"chat_template_kwargs":{"enable_thinking":false},"reasoning_budget_tokens":1}` {
		t.Fatalf("basalt: %s %q", out, note)
	}
	out, note = withThinkingOffUntil(t, &Proxy{}, off, props(`{"build_info":"b1234"}`)) // llama.cpp
	if note != "" || out != off {
		t.Fatalf("llama.cpp: %s %q", out, note)
	}
	// A remote backend is never Basalt, and is not asked.
	if b, ok := (&Proxy{}).isBasalt("r", config.Model{Type: "remote"}, backendProc(t, props(`{"basalt":{}}`))); b || !ok {
		t.Fatalf("remote: basalt=%v ok=%v", b, ok)
	}
}
