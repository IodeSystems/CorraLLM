package proxy

import (
	"bytes"
	"container/list"
	"encoding/json"
	"net/http"
	"sync"
)

// conversationKeyOf is the conversation this request belongs to, "" when the
// request names none. The same key the slot cache restores by, and already
// hashed with the caller's identity, so one caller's stored blocks are never
// another's to read.
func conversationKeyOf(r *http.Request) string {
	if c, ok := r.Context().Value(conversationCtxKey{}).(conversation); ok {
		return c.id
	}
	return ""
}

// Signed thinking blocks across turns.
//
// Anthropic signs a thinking block and requires it back UNCHANGED when the
// conversation continues: an assistant turn that called a tool must carry the
// thinking block it thought with, or the next request is refused. OpenAI has no
// slot for a signature — the shim translates a thinking block into
// reasoning_content on the way out and drops reasoning_content on the way back
// in — so a chat caller that replays its own history loses every block Anthropic
// signed, and the conversation dies at the second tool turn.
//
// corrallm keeps them. Each signed block is stored under the conversation it
// came from and the tool_use id it preceded, and put back on the assistant
// message that called the tool. The block's text is never read: it is opaque
// bytes that must round-trip unchanged.
//
// The conversation key is slotcache's (conversation.go), which is already
// caller-scoped, so one caller's blocks are never another's.

// thinkingStoreCapacity is how many (conversation, tool_use) pairs the box keeps.
// One pair is a few hundred bytes of signature, so this is a megabyte at the
// most; past it the least recently used conversation forgets its blocks, which
// costs that conversation a tool turn and nothing else.
const thinkingStoreCapacity = 4096

// thinkingStore is a bounded LRU of signed thinking blocks. Bounded because the
// box serves many conversations and a signature is only ever worth holding for
// the conversation that produced it.
type thinkingStore struct {
	mu    sync.Mutex
	cap   int
	items map[string]*list.Element
	order *list.List
}

type thinkingItem struct {
	key   string
	value json.RawMessage
}

func newThinkingStore(capacity int) *thinkingStore {
	if capacity <= 0 {
		capacity = thinkingStoreCapacity
	}
	return &thinkingStore{cap: capacity, items: map[string]*list.Element{}, order: list.New()}
}

// thinkingKey names one assistant turn's blocks: the conversation, then the
// tool_use id the blocks preceded.
func thinkingKey(conv, toolUseID string) string { return conv + "\x00" + toolUseID }

// get returns the stored blocks, marking the key most recently used.
func (s *thinkingStore) get(key string) (json.RawMessage, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[key]
	if !ok {
		return nil, false
	}
	s.order.MoveToBack(el)
	return el.Value.(*thinkingItem).value, true
}

// put stores value under key as the most recently used entry, evicting the least
// recently used one when full. Re-putting a key already there replaces its value
// and moves it to the tail rather than evicting anything.
func (s *thinkingStore) put(key string, value json.RawMessage) {
	if s == nil || key == "" || len(value) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		el.Value.(*thinkingItem).value = value
		s.order.MoveToBack(el)
		return
	}
	for s.order.Len() >= s.cap {
		oldest := s.order.Front()
		if oldest == nil {
			break
		}
		s.order.Remove(oldest)
		delete(s.items, oldest.Value.(*thinkingItem).key)
	}
	s.items[key] = s.order.PushBack(&thinkingItem{key: key, value: value})
}

func (s *thinkingStore) len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}

// thinkingBlock is a thinking block as Anthropic signs it.
type thinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

// thinkingCapture collects the signed thinking blocks of ONE Anthropic reply
// and stores each block under the tool_use id it preceded.
//
// Two shapes arrive: an event stream, fed a chunk at a time, and a whole JSON
// body. The stream is the awkward one — a Write boundary can fall inside a
// data: line, so the partial line is held in pending until its newline arrives
// rather than parsed and lost.
type thinkingCapture struct {
	store   *thinkingStore
	conv    string
	pending []byte
	// blocks are the message's thinking blocks as they arrive, by content
	// index; ready holds the completed, signed ones in order.
	blocks map[int]*thinkingBlock
	ready  []json.RawMessage
}

func newThinkingCapture(s *thinkingStore, conv string) *thinkingCapture {
	if s == nil || conv == "" {
		return nil
	}
	return &thinkingCapture{store: s, conv: conv, blocks: map[int]*thinkingBlock{}}
}

// feed takes one Write of the event stream.
func (c *thinkingCapture) feed(b []byte) {
	if c == nil || len(b) == 0 {
		return
	}
	c.pending = append(c.pending, b...)
	for {
		i := bytes.IndexByte(c.pending, '\n')
		if i < 0 {
			return
		}
		line := c.pending[:i]
		c.pending = c.pending[i+1:]
		c.line(line)
	}
}

func (c *thinkingCapture) line(line []byte) {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		return
	}
	var e struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Content struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"content_block"`
		Delta struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
		} `json:"delta"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &e) != nil {
		return
	}
	switch e.Type {
	case "content_block_start":
		switch e.Content.Type {
		case "thinking":
			c.blocks[e.Index] = &thinkingBlock{Type: "thinking"}
		case "tool_use":
			// The blocks thought before this call belong to it.
			c.pair(e.Content.ID)
		}
	case "content_block_delta":
		b, ok := c.blocks[e.Index]
		if !ok {
			return
		}
		switch e.Delta.Type {
		case "thinking_delta":
			b.Thinking += e.Delta.Thinking
		case "signature_delta":
			b.Signature += e.Delta.Signature
		}
	case "content_block_stop":
		b, ok := c.blocks[e.Index]
		if !ok {
			return
		}
		delete(c.blocks, e.Index)
		// A block with no signature is not one Anthropic signed; sending it
		// back would be refused, so it is not worth keeping.
		if b.Signature != "" {
			if v := thinkingJSON(thinkingBlock(*b)); len(v) > 0 {
				c.ready = append(c.ready, v)
			}
		}
	}
}

// pair stores the message's completed thinking blocks under a tool_use id.
func (c *thinkingCapture) pair(toolUseID string) {
	if toolUseID == "" || len(c.ready) == 0 {
		return
	}
	c.store.put(thinkingKey(c.conv, toolUseID), blocksJSON(c.ready))
	c.ready = nil
}

// storeJSON keeps the signed blocks of a whole Messages reply body, for a reply
// that arrived as JSON rather than as a stream.
func (c *thinkingCapture) storeJSON(body []byte) {
	if c == nil {
		return
	}
	storeSignedThinking(c.store, c.conv, body)
}

// storeSignedThinking keeps the pairs of a whole Messages reply body.
func storeSignedThinking(s *thinkingStore, conv string, body []byte) {
	if s == nil || conv == "" {
		return
	}
	for id, blocks := range signedThinkingOf(body) {
		s.put(thinkingKey(conv, id), blocks)
	}
}

// signedThinkingOf pairs the signed thinking blocks of a Messages reply with
// the tool_use id each one preceded. A reply with no tool call has nothing to
// pair, and so no entry.
func signedThinkingOf(body []byte) map[string]json.RawMessage {
	var r struct {
		Content []struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
			ID        string `json:"id"`
		} `json:"content"`
	}
	if json.Unmarshal(body, &r) != nil {
		return nil
	}
	var ready []json.RawMessage
	out := map[string]json.RawMessage{}
	for _, b := range r.Content {
		switch b.Type {
		case "thinking":
			if b.Signature != "" {
				ready = append(ready, thinkingJSON(thinkingBlock{Type: "thinking", Thinking: b.Thinking, Signature: b.Signature}))
			}
		case "tool_use":
			if b.ID != "" && len(ready) > 0 {
				out[b.ID] = blocksJSON(ready)
				ready = nil
			}
		}
	}
	return out
}

// injectStoredThinking puts the conversation's signed thinking blocks back on
// the assistant messages that called a tool.
//
// Gated on a tool_result being in the body: that is the shape Anthropic refuses
// without the blocks, and the only one where a stored block can be the right
// one. An assistant message that already carries a thinking block is left
// alone — the caller brought its own.
func injectStoredThinking(body []byte, s *thinkingStore, conv string) []byte {
	if s == nil || conv == "" || !bytes.Contains(body, []byte(`"tool_result"`)) {
		return body
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return body
	}
	raw, ok := top["messages"]
	if !ok {
		return body
	}
	// Each message stays its own bytes: only the ones this function rewrites
	// are re-encoded, and then only their content field, so every field it does
	// not know about — tool_call_id above all — survives untouched.
	var msgs []json.RawMessage
	if json.Unmarshal(raw, &msgs) != nil {
		return body
	}
	changed := false
	for i := range msgs {
		var m struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(msgs[i], &m) != nil || m.Role != "assistant" {
			continue
		}
		at, id, sawThinking := firstToolUse(m.Content)
		if sawThinking || at < 0 {
			continue
		}
		stored, ok := s.get(thinkingKey(conv, id))
		if !ok {
			continue
		}
		var blocks []json.RawMessage
		if json.Unmarshal(stored, &blocks) != nil || len(blocks) == 0 {
			continue
		}
		out := make([]json.RawMessage, 0, len(blocks)+len(m.Content))
		out = append(out, blocks...)
		out = append(out, m.Content...)
		nb, err := json.Marshal(out)
		if err != nil {
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(msgs[i], &obj) != nil {
			continue
		}
		obj["content"] = nb
		with, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		msgs[i] = with
		changed = true
	}
	if !changed {
		return body
	}
	nb, err := json.Marshal(msgs)
	if err != nil {
		return body
	}
	top["messages"] = nb
	out, err := json.Marshal(top)
	if err != nil {
		return body
	}
	return out
}

// firstToolUse reports where the assistant message's first tool_use block is,
// its id, and whether the message already carries a thinking block.
func firstToolUse(content []json.RawMessage) (at int, id string, sawThinking bool) {
	at = -1
	for i, raw := range content {
		var b struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		}
		if json.Unmarshal(raw, &b) != nil {
			continue
		}
		switch b.Type {
		case "thinking":
			sawThinking = true
		case "tool_use":
			if at < 0 && b.ID != "" {
				at, id = i, b.ID
			}
		}
	}
	return at, id, sawThinking
}

func blocksJSON(blocks []json.RawMessage) json.RawMessage {
	b, err := json.Marshal(blocks)
	if err != nil {
		return nil
	}
	return b
}

func thinkingJSON(b thinkingBlock) json.RawMessage {
	out, err := json.Marshal(b)
	if err != nil {
		return nil
	}
	return out
}