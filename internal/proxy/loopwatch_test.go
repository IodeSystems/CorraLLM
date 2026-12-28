package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/iodesystems/agentkit/llm"
	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
	"github.com/iodesystems/corrallm/internal/sched"
	"github.com/iodesystems/corrallm/internal/store"
)

func loopSentence(i int) string {
	return fmt.Sprintf("Looking again at subject %d of the backlog, it blocks nothing urgent so it stays where it is for now. ", i%30)
}

// loopRig serves a backend that thinks in a cycle until it is hung up on, or for
// max events, then finishes.
func loopRig(t *testing.T, cfg *config.LoopDetection, max int) (string, *atomic.Int64) {
	return loopRigFor(t, cfg, nil, max)
}

func loopRigFor(t *testing.T, global, perModel *config.LoopDetection, max int) (string, *atomic.Int64) {
	t.Helper()
	treatAsRemote(t)
	sent := new(atomic.Int64)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for i := range max {
			if r.Context().Err() != nil {
				return
			}
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"fw\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":%q}}]}\n\n", loopSentence(i))
			fl.Flush()
			sent.Store(int64(i + 1))
			time.Sleep(time.Millisecond)
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(up.Close)
	return mountLoopProxy(t, up.URL, global, perModel), sent
}

func mountLoopProxy(t *testing.T, target string, global, perModel *config.LoopDetection) string {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr := proc.NewManager(&config.Config{})
	t.Cleanup(mgr.Shutdown)
	r := chi.NewRouter()
	model := modelTo(t, target, "chat")
	model.LoopDetection = perModel
	New(&config.Config{
		Models:         map[string]config.Model{"fw": model},
		PriorityGroups: map[string]config.PriorityGroup{"default": {Weight: 1}},
		Keys:           map[string]config.KeyPolicy{"k": {Group: "default"}},
		LoopDetection:  global,
	}, mgr, sched.New(), st).Mount(r)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL
}

// fixedBackend answers every request with body, through a proxy watching streams.
func fixedBackend(t *testing.T, contentType, body string) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(up.Close)
	return mountLoopProxy(t, up.URL, &config.LoopDetection{}, nil)
}

func streamChat(t *testing.T, url string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions",
		strings.NewReader(`{"model":"fw","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`))
	req.Header.Set("X-Corrallm-Key", "k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return withoutIdentity(string(b))
}

func TestALoopingStreamIsEndedAndTheBackendHungUpOn(t *testing.T) {
	url, sent := loopRig(t, &config.LoopDetection{}, 2000)
	out := streamChat(t, url)
	if !strings.Contains(out, `"finish_reason":"content_filter"`) || !strings.HasSuffix(strings.TrimSpace(out), "data: [DONE]") {
		t.Fatalf("stream did not end with the cut: ...%s", out[max(0, len(out)-300):])
	}
	if !strings.Contains(out, `"kind":"cycle"`) {
		t.Errorf("no loop object: ...%s", out[max(0, len(out)-300):])
	}
	for _, field := range []string{`"first":"Looking again`, `"last":"Looking again`, `"trailing":`} {
		if !strings.Contains(out, field) {
			t.Errorf("loop object lacks %s: ...%s", field, out[max(0, len(out)-500):])
		}
	}
	if sent.Load() > 500 {
		t.Errorf("backend sent %d events before it stopped", sent.Load())
	}
}

// The whole chain: what corrallm sends at a cut is what an agentkit client needs
// to treat it as a cut.
func TestAnAgentkitClientReadsACorrallmCut(t *testing.T) {
	url, _ := loopRig(t, &config.LoopDetection{}, 2000)
	c := llm.NewClient(url+"/v1", "k", "fw")
	ch, err := c.ChatStream(context.Background(), []llm.Message{{Role: "user", Content: "go"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var last llm.StreamChunk
	for chunk := range ch {
		if chunk.Done {
			last = chunk
		}
	}
	if last.StopReason != llm.StopReasonRepetition || last.Repetition == nil || last.Repetition.Where != llm.ChannelReasoning {
		t.Fatalf("final chunk = %+v", last)
	}
}

func TestNegativeToleranceOnlyCounts(t *testing.T) {
	url, sent := loopRig(t, &config.LoopDetection{Tolerance: -1}, 300)
	out := streamChat(t, url)
	if strings.Contains(out, "content_filter") || sent.Load() != 300 {
		t.Fatalf("a count-only detector changed the stream: sent %d", sent.Load())
	}
	if !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Error("the backend's own ending was lost")
	}
	// The finding goes to the caller even though nothing was cut, on the event
	// that ended the reply, in JSON that still parses.
	var last string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `"finish_reason"`) {
			last = strings.TrimPrefix(line, "data: ")
		}
	}
	var ev struct {
		Loop *llm.RepetitionInfo `json:"loop"`
	}
	if err := json.Unmarshal([]byte(last), &ev); err != nil {
		t.Fatalf("final event: %v: %s", err, last)
	}
	if ev.Loop == nil || ev.Loop.Kind != "cycle" || ev.Loop.Reps < 3 {
		t.Errorf("loop = %+v", ev.Loop)
	}
}

func TestAQuietStreamCarriesNoLoopObject(t *testing.T) {
	treatAsRemote(t)
	url := fixedBackend(t, "text/event-stream",
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"+
			"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]")
	out := streamChat(t, url)
	if strings.Contains(out, `"loop"`) || !strings.HasSuffix(strings.TrimSpace(out), "data: [DONE]") {
		t.Fatalf("out = %s", out)
	}
}

func TestAnErrorBodyPassesThrough(t *testing.T) {
	treatAsRemote(t)
	url := fixedBackend(t, "application/json", `{"error":{"message":"no newline here"}}`)
	if out := streamChat(t, url); !strings.Contains(out, "no newline here") {
		t.Fatalf("out = %q", out)
	}
}

func TestWithoutConfigNothingIsWatched(t *testing.T) {
	url, sent := loopRig(t, nil, 300)
	if out := streamChat(t, url); strings.Contains(out, "content_filter") || sent.Load() != 300 {
		t.Fatal("the stream was changed with no loopDetection set")
	}
}

func TestAModelCanTuneOrLeaveTheTopLevelSetting(t *testing.T) {
	url, sent := loopRigFor(t, &config.LoopDetection{}, &config.LoopDetection{Off: true}, 300)
	if out := streamChat(t, url); strings.Contains(out, "content_filter") || sent.Load() != 300 {
		t.Fatal("a model with off: true was cut")
	}
	url, sent = loopRigFor(t, &config.LoopDetection{Tolerance: -1}, &config.LoopDetection{}, 300)
	if out := streamChat(t, url); !strings.Contains(out, "content_filter") {
		t.Fatalf("a model's own setting did not replace the top level: sent %d", sent.Load())
	}
	url, sent = loopRigFor(t, nil, &config.LoopDetection{}, 300)
	if out := streamChat(t, url); !strings.Contains(out, "content_filter") {
		t.Fatalf("a model's own setting did not apply alone: sent %d", sent.Load())
	}
}

func TestRequestHistoryReadsBothContentShapes(t *testing.T) {
	tc := llm.ToolCall{ID: "a"}
	tc.Function.Name = "read"
	body, _ := json.Marshal(map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": "one"}, {"type": "text", "text": "two"}}},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []llm.ToolCall{tc}},
		map[string]any{"role": "tool", "content": "done", "tool_call_id": "a"},
	}})
	h := requestHistory(body)
	if len(h) != 3 || h[0].Content != "onetwo" || h[1].ToolCalls[0].Function.Name != "read" || h[2].ToolCallID != "a" {
		t.Fatalf("history = %+v", h)
	}
	if requestHistory([]byte("not json")) != nil {
		t.Error("a body that is not JSON must give no history")
	}
}

// A converted /v1/messages stream is watched too: the loop writer reads the
// backend's chat stream inside messagesWriter, and the cut reaches the caller
// as a well-formed Messages ending with the loop object on message_delta.
func TestALoopingConvertedMessagesStreamIsCut(t *testing.T) {
	url, sent := loopRig(t, &config.LoopDetection{}, 2000)
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/messages",
		strings.NewReader(`{"model":"fw","max_tokens":1000,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", "k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	out := string(b)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	if sent.Load() > 500 {
		t.Errorf("backend sent %d events before it stopped", sent.Load())
	}
	if strings.Contains(out, "[DONE]") || strings.Contains(out, "chat.completion.chunk") {
		t.Errorf("chat events reached a Messages caller: ...%s", out[max(0, len(out)-300):])
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "event: message_stop\ndata: {\"type\":\"message_stop\"}") {
		t.Fatalf("stream does not end with message_stop: ...%s", out[max(0, len(out)-300):])
	}
	var delta struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Loop *llm.RepetitionInfo `json:"loop"`
	}
	for _, ev := range strings.Split(out, "\n\n") {
		if data, ok := strings.CutPrefix(ev, "event: message_delta\ndata: "); ok {
			if err := json.Unmarshal([]byte(data), &delta); err != nil {
				t.Fatalf("message_delta: %v: %s", err, data)
			}
		}
	}
	if delta.Delta.StopReason != "refusal" {
		t.Errorf("stop_reason = %q, want refusal", delta.Delta.StopReason)
	}
	if delta.Loop == nil || delta.Loop.Kind != "cycle" || delta.Loop.Where != llm.ChannelReasoning {
		t.Errorf("loop on message_delta = %+v", delta.Loop)
	}
}

// A data: line split across two Writes must be reassembled from l.line
// before it is forwarded or fed to the detector: the first fragment goes
// out as nothing, and the completed line goes out and is recorded whole,
// exactly as an unsplit feed.
func TestLoopWriterSplitLineAcrossWrites(t *testing.T) {
	const line = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"fw\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello world\"}}]}\n\n"
	const data = "{\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"fw\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello world\"}}]}"
	feed := func(split bool) (*httptest.ResponseRecorder, *loopWriter, string) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "text/event-stream")
		lw := newLoopWriter(rec, &config.LoopDetection{}, nil, func() {})
		if !split {
			if n, err := lw.Write([]byte(line)); err != nil || n != len(line) {
				t.Fatalf("unsplit Write = %d, %v", n, err)
			}
			return rec, lw, ""
		}
		// Inside the JSON payload, inside the content string.
		cut := strings.Index(line, `"hello world"`) + len(`"hello`)
		if cut <= len("data: ") || cut >= len(line) {
			t.Fatalf("cut %d is not inside the payload of %q", cut, line)
		}
		if n, err := lw.Write([]byte(line[:cut])); err != nil || n != cut {
			t.Fatalf("first fragment Write = %d, %v", n, err)
		}
		afterFirst := rec.Body.String()
		if n, err := lw.Write([]byte(line[cut:])); err != nil || n != len(line)-cut {
			t.Fatalf("second fragment Write = %d, %v", n, err)
		}
		return rec, lw, afterFirst
	}
	wholeRec, whole, _ := feed(false)
	splitRec, split, afterFirst := feed(true)
	if afterFirst != "" {
		t.Errorf("first fragment was forwarded half-parsed: %q", afterFirst)
	}
	if got := splitRec.Body.String(); got != line {
		t.Errorf("split downstream = %q, want %q", got, line)
	}
	if got := wholeRec.Body.String(); got != line {
		t.Errorf("unsplit downstream = %q, want %q", got, line)
	}
	if string(split.first) != data || string(whole.first) != data {
		t.Errorf("detector first = %q (split) / %q (unsplit), want %q", split.first, whole.first, data)
	}
	if len(split.line) != 0 || len(whole.line) != 0 {
		t.Errorf("partial line not consumed: split %q, unsplit %q", split.line, whole.line)
	}
}
