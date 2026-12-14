package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// upBlock and upMessage read what reached the fake Anthropic.
type upBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
	ID        string `json:"id"`
	ToolUseID string `json:"tool_use_id"`
}

type upMessage struct {
	Role    string    `json:"role"`
	Content []upBlock `json:"content"`
}

func upstreamMessages(t *testing.T, f *fakeAnthropic) []upMessage {
	t.Helper()
	b, err := json.Marshal(f.body)
	if err != nil {
		t.Fatal(err)
	}
	var up struct {
		Messages []upMessage `json:"messages"`
	}
	if err := json.Unmarshal(b, &up); err != nil {
		t.Fatalf("upstream body is not JSON: %v: %s", err, b)
	}
	return up.Messages
}

const thinkingTurn2 = `{"model":"claude","messages":[
	{"role":"system","content":"sys"},
	{"role":"user","content":"hello"},
	{"role":"assistant","content":"","tool_calls":[{"id":"toolu_9","type":"function","function":{"name":"wx","arguments":"{\"city\":\"Oslo\"}"}}]},
	{"role":"tool","tool_call_id":"toolu_9","content":"sunny"}]}`

// A conversation that calls a tool across two turns keeps the thinking block
// Anthropic signed on the first turn: the second turn's request carries it back,
// unchanged, on the assistant message that made the call. OpenAI has no slot
// for a signature, so without the store the shim's translation drops it and the
// conversation cannot continue.
func TestThinkingBlocksSurviveMultiTurnToolUse(t *testing.T) {
	f := newFakeAnthropic(t)
	r, _ := anthropicRig(t, f)

	if rec := postAnthropicChat(r, fmt.Sprintf(anthropicChatBody, `,"stream":true`)); rec.Code != http.StatusOK {
		t.Fatalf("turn 1: %d %s", rec.Code, rec.Body)
	}
	if rec := postAnthropicChat(r, thinkingTurn2); rec.Code != http.StatusOK {
		t.Fatalf("turn 2: %d %s", rec.Code, rec.Body)
	}

	var assistant []upBlock
	for _, m := range upstreamMessages(t, f) {
		if m.Role == "assistant" {
			assistant = m.Content
		}
	}
	if len(assistant) < 2 {
		t.Fatalf("the assistant turn lost blocks: %+v", assistant)
	}
	if assistant[0].Type != "thinking" || assistant[0].Thinking != "let me see" || assistant[0].Signature != "abc" {
		t.Errorf("the signed thinking block did not come back unchanged: %+v", assistant[0])
	}
	if assistant[1].Type != "tool_use" || assistant[1].ID != "toolu_9" {
		t.Errorf("the tool call is not after the thinking block: %+v", assistant[1])
	}

	// Injecting must not cost the body anything else: the tool result keeps the
	// id that ties it to the call. Re-encoding a message through a struct that
	// knows only role and content would drop it, and Anthropic would then refuse
	// the result as unmatched.
	var results []string
	for _, m := range upstreamMessages(t, f) {
		for _, b := range m.Content {
			if b.Type == "tool_result" {
				results = append(results, b.ToolUseID)
			}
		}
	}
	if len(results) != 1 || results[0] != "toolu_9" {
		t.Errorf("the tool result lost its tool_use_id: %q", results)
	}
}

// A data: line split across two Writes of the stream is not dropped: the
// accumulator holds the partial line until its newline arrives. The signature
// arrives in its own delta, so a line cut inside it is a signature that would
// otherwise be lost and the turn after it would carry no thinking block.
func TestThinkingBlocksSurviveSplitSSEWrite(t *testing.T) {
	cut := strings.Index(anthropicSSE, `"signature":"abc"`)
	if cut < 0 {
		t.Fatal("the fixture has no signature delta to split")
	}
	f := newFakeAnthropic(t)
	f.splitAt = cut + len(`"signature":`)
	r, _ := anthropicRig(t, f)

	rec := postAnthropicChat(r, fmt.Sprintf(anthropicChatBody, `,"stream":true`))
	if rec.Code != http.StatusOK {
		t.Fatalf("turn 1: %d %s", rec.Code, rec.Body)
	}
	if p := parseOpenAIStream(t, rec.Body.Bytes()); !strings.Contains(p.reasoning, "let me see") {
		t.Errorf("the split stream lost its thinking: %q", p.reasoning)
	}
	if rec := postAnthropicChat(r, thinkingTurn2); rec.Code != http.StatusOK {
		t.Fatalf("turn 2: %d %s", rec.Code, rec.Body)
	}
	for _, m := range upstreamMessages(t, f) {
		if m.Role != "assistant" || len(m.Content) == 0 {
			continue
		}
		if m.Content[0].Type != "thinking" || m.Content[0].Signature != "abc" {
			t.Fatalf("a signature split across two Writes was lost: %+v", m.Content)
		}
	}

	// The proxy may hand the writer both chunks at once, which would make the
	// run above pass whatever the accumulator does. So the split is fed to it
	// directly too: the first Write ends mid-line, the second completes it.
	s := newThinkingStore(4)
	c := newThinkingCapture(s, "conv")
	i := strings.Index(anthropicSSE, `"signature":"abc"`) + len(`"signature":`)
	c.feed([]byte(anthropicSSE[:i]))
	c.feed([]byte(anthropicSSE[i:]))
	if _, ok := s.get(thinkingKey("conv", "toolu_9")); !ok {
		t.Error("a data: line split across two Writes lost the signature")
	}
}

// The store is bounded, and re-putting a key it already holds refreshes that
// key rather than evicting: the least recently used entry goes, not the one
// just written.
func TestThinkingStoreLRUReputMovesKeyToTail(t *testing.T) {
	s := newThinkingStore(2)
	s.put("a", json.RawMessage(`[1]`))
	s.put("b", json.RawMessage(`[2]`))
	if s.len() != 2 {
		t.Fatalf("len = %d, want 2", s.len())
	}
	// Re-put "a": it is now the most recently used, and its value is replaced.
	s.put("a", json.RawMessage(`[3]`))
	if s.len() != 2 {
		t.Fatalf("re-put evicted: len = %d, want 2", s.len())
	}
	// "c" arrives and the store is full: "b" is the least recently used.
	s.put("c", json.RawMessage(`[4]`))
	if s.len() != 2 {
		t.Fatalf("len = %d, want 2", s.len())
	}
	if _, ok := s.get("b"); ok {
		t.Error("the re-put key evicted instead of the least recently used one")
	}
	for key, want := range map[string]string{"a": "[3]", "c": "[4]"} {
		got, ok := s.get(key)
		if !ok || string(got) != want {
			t.Errorf("%s = %s (%v), want %s", key, got, ok, want)
		}
	}
}