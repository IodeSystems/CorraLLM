package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
)

const replayBody = `{"model":"m","messages":[{"role":"user","content":"x"},` +
	`{"role":"assistant","content":"","reasoning_content":"plan","tool_calls":[{"id":"c","type":"function","function":{"name":"ls","arguments":"{}"}}]},` +
	`{"role":"tool","tool_call_id":"c","content":"a"}]}`

func localOnly(t *testing.T) {
	prev := isRemote
	isRemote = func(m config.Model) bool { return m.Type == "remote" }
	t.Cleanup(func() { isRemote = prev })
}

func backendProc(t *testing.T, h http.Handler) *proc.Process {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return &proc.Process{Name: "b#0", Target: &config.ProxyTarget{URL: u}}
}

// adaptUntil calls adaptReplay until the header starts with want: learning runs
// in the background, so the first call answers before it is done.
func adaptUntil(t *testing.T, p *Proxy, name string, pr *proc.Process, want string) (out []byte, header, note string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, header, note = p.adaptReplay([]byte(replayBody), name, config.Model{}, pr)
		if strings.HasPrefix(header, want) || time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReplayPropsIgnoresDropsOnFinalHop(t *testing.T) {
	localOnly(t)
	pr := backendProc(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			_, _ = io.WriteString(w, `{"chat_template":"{{ message.content }}","chat_template_caps":{"supports_preserve_reasoning":false}}`)
			return
		}
		http.NotFound(w, r)
	}))
	p := &Proxy{}
	out, header, _ := p.adaptReplay([]byte(replayBody), "local-x", config.Model{}, pr)
	if !strings.HasPrefix(header, "kept") || string(out) != replayBody {
		t.Fatalf("first request, nothing learned yet: %q", header)
	}
	out, header, note := adaptUntil(t, p, "local-x", pr, "dropped")
	if header != "dropped; ignores (props)" {
		t.Fatalf("header = %q", header)
	}
	if strings.Contains(string(out), "reasoning_content") || !strings.Contains(string(out), "tool_calls") {
		t.Fatalf("body = %s", out)
	}
	if !strings.Contains(note, "reasoning_content") {
		t.Fatalf("note = %q", note)
	}
}

func TestReplayProbeRendersKeeps(t *testing.T) {
	localOnly(t)
	var probes atomic.Int32
	pr := backendProc(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		probes.Add(1)
		b, _ := io.ReadAll(r.Body)
		n := 689
		if strings.Contains(string(b), "reasoning_content") {
			n = 706
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"usage": map[string]any{"prompt_tokens": n}})
	}))
	p := &Proxy{}
	_, header, _ := adaptUntil(t, p, "local-y", pr, "kept; renders")
	if header != "kept; renders (probe)" {
		t.Fatalf("header = %q", header)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("probe requests = %d, want 2", got)
	}
	for i := 0; i < 5; i++ {
		p.adaptReplay([]byte(replayBody), "local-y", config.Model{}, pr)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("the verdict was not cached: %d probe requests", got)
	}
}

func TestReplayRefusalLearnedPerBuild(t *testing.T) {
	localOnly(t)
	// A backend that answers nothing useful: no /props, no usage.
	pr := backendProc(t, http.NotFoundHandler())
	p := &Proxy{}
	digest := servedDigest(config.Model{}, pr)
	p.learnReplayRefusal("local-z", digest, 400,
		[]byte(`{"error":{"message":"Unrecognized request argument supplied: reasoning_content"}}`), []byte(replayBody))
	_, header, _ := p.adaptReplay([]byte(replayBody), "local-z", config.Model{}, pr)
	if header != "dropped; refuses (refusal)" {
		t.Fatalf("header = %q", header)
	}
	// Another build under the same name: the refusal was about the old one.
	other := backendProc(t, http.NotFoundHandler())
	if _, header, _ = p.adaptReplay([]byte(replayBody), "local-z", config.Model{}, other); !strings.HasPrefix(header, "kept") {
		t.Fatalf("a refusal on one build applied to another: %q", header)
	}
}

func TestReplayFamilyForRemote(t *testing.T) {
	localOnly(t)
	pr := backendProc(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a remote backend was asked %s", r.URL.Path)
	}))
	p := &Proxy{}
	_, header, _ := p.adaptReplay([]byte(replayBody), "r1", config.Model{Type: "remote", Upstream: "deepseek-r1-distill"}, pr)
	if header != "dropped; refuses (family)" {
		t.Fatalf("header = %q", header)
	}
	time.Sleep(50 * time.Millisecond) // a stray learn would hit the handler above
}

func TestReasoningEndpointShowsVerdictsAndCounts(t *testing.T) {
	localOnly(t)
	pr := backendProc(t, http.NotFoundHandler())
	p := &Proxy{}
	digest := servedDigest(config.Model{}, pr)
	p.learnReplayRefusal("local-z", digest, 400,
		[]byte(`{"error":{"message":"Unrecognized request argument supplied: reasoning_content"}}`), []byte(replayBody))
	p.adaptReplay([]byte(replayBody), "local-z", config.Model{}, pr)
	p.adaptReplay([]byte(replayBody), "local-z", config.Model{}, pr)

	rec := httptest.NewRecorder()
	p.handleReasoning(rec, httptest.NewRequest(http.MethodGet, "/v1/reasoning", nil))
	var got struct {
		Verdicts []replayVerdictView `json:"verdicts"`
		Requests []replaySeenView    `json:"requests"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if len(got.Verdicts) != 1 || got.Verdicts[0].Replay != "refuses" || got.Verdicts[0].Source != "refusal" ||
		got.Verdicts[0].Fingerprint != digest {
		t.Fatalf("verdicts = %+v", got.Verdicts)
	}
	if len(got.Requests) != 1 || got.Requests[0].Dropped != 2 || got.Requests[0].Kept != 0 ||
		got.Requests[0].Last != "dropped; refuses (refusal)" {
		t.Fatalf("requests = %+v", got.Requests)
	}
	rec = httptest.NewRecorder()
	p.handleReasoning(rec, httptest.NewRequest(http.MethodPost, "/v1/reasoning", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", rec.Code)
	}
}
