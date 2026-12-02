// Package slotcache trades disk for VRAM.
//
// A llama.cpp backend keeps one conversation's KV cache per slot. With
// `--parallel 1` — which is what a 27B model on a 32 GB card can afford — two
// callers interleaving different conversations evict each other's prefix, and
// every switch re-reads the incoming prompt from scratch. Measured on box1 on
// 2026-09-05: reuse fell from 96% to 57% over four hours, requests went from
// re-reading ~1,500 prompt tokens to ~17,000, and mean time answering went 4.5 s
// → 10.8 s. Nothing was broken; the box was just doing the same work repeatedly.
//
// More slots is the textbook fix and costs KV memory the card does not have.
// This is the other lever: llama.cpp can write a slot's KV to disk and read it
// back, so a conversation that leaves the slot can return without being
// reprocessed. Measured against the production backend, same day:
//
//	save     19,639 tokens → 740 MB in 643 ms
//	restore  740 MB back in 331 ms
//	proof    the resent prompt reported 13,274 of 13,278 tokens cached
//
// A switch therefore costs ~0.97 s of backend time against ~10.9 s to reprocess
// the same prefix — 11x — and the state is 36.8 KB per token, so a 50k-token
// session is 1.9 GB. Disk is the cheap resource here; that is the whole idea.
//
// WHAT THIS PACKAGE DOES NOT DO: decide when to switch. It is the mechanism —
// name a conversation, save one, restore one, and keep the disk from filling.
// The policy lives with whoever owns the request path.
package slotcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ConversationHeader lets a caller NAME the conversation a request belongs to,
// which is strictly better than corrallm guessing.
//
// The guess below reads the conversation's head — the system block and the first
// turn — because those do not change as it grows. Except in exactly the case
// this whole package exists for: a client that PRUNES the head of a long
// conversation to stay inside the context window changes those very messages, so
// the inferred key changes, the saved state is orphaned, and the request is
// reprocessed. The mechanism would miss the case it was built for.
//
// A declared id has none of that: it survives pruning, summarisation, and a
// changed tool list. It is still namespaced by the caller, so naming somebody
// else's conversation gets you your own state and not theirs.
const ConversationHeader = "X-Corrallm-Conversation"

// PromptCacheKey is OpenAI's request field naming the conversation for prompt
// caching. Read from the body only; the body goes upstream unchanged, field
// included.
const PromptCacheKey = "prompt_cache_key"

// declaredFields are the standard body fields a caller can name its
// conversation with. Add a field here and to declaredID, nowhere else.
type declaredFields struct {
	PromptCacheKey string `json:"prompt_cache_key"`
}

// declaredID is the conversation the caller named, in order: the body's
// prompt_cache_key, then the ConversationHeader value; "" when neither is
// set (the key is then inferred from the conversation's head).
func declaredID(f declaredFields, header string) string {
	if v := strings.TrimSpace(f.PromptCacheKey); v != "" {
		return v
	}
	return strings.TrimSpace(header)
}

// declaredKey is the key of a named conversation, hashed with the caller for
// the same reason the inferred key is: one caller's states are not another's
// to address, however they spell the id.
func declaredKey(caller, id string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, caller)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, "declared:")
	_, _ = io.WriteString(h, id)
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// Key identifies one conversation's state, and getting it wrong has two
// different costs.
//
// Too broad and two conversations share a file: the restore puts somebody
// else's context in the slot, which is both wrong and a LEAK — a KV cache is
// the other conversation's content in another form. So the caller's identity is
// part of the key, always, and a state is never restored for a caller who did
// not create it.
//
// Too narrow and it changes every turn, which is the same as having no cache at
// all: the point is that turn N+1 of a conversation finds what turn N left.
// So the key is the conversation's HEAD — the parts that do not change as it
// grows — not the whole prompt.
func Key(caller, declared string, body []byte) (string, bool) {
	var req struct {
		Messages []headMessage `json:"messages"`
		declaredFields
	}
	decoded := len(body) > 0 && json.Unmarshal(body, &req) == nil
	if id := declaredID(req.declaredFields, declared); id != "" {
		return declaredKey(caller, id), true
	}
	if !decoded {
		return "", false
	}
	return keyOf(caller, req.Messages)
}

// headMessage is the part of a message the inferred key reads.
type headMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// keyOf is the inferred key over decoded messages.
func keyOf(caller string, msgs []headMessage) (string, bool) {
	if len(msgs) == 0 {
		return "", false
	}
	h := sha256.New()
	// The caller, so one caller's state is never handed to another.
	_, _ = io.WriteString(h, caller)
	_, _ = h.Write([]byte{0})
	// The head of the conversation: every leading system message, plus the first
	// non-system message. A coding agent sends the same system prompt for every
	// task, so the system block alone would collide across tasks; the first user
	// turn is what makes them different, and it is also the one message that
	// never changes as the conversation grows.
	seenFirstTurn := false
	for _, m := range msgs {
		if m.Role == "system" && !seenFirstTurn {
			_, _ = io.WriteString(h, m.Role)
			_, _ = h.Write(m.Content)
			continue
		}
		if !seenFirstTurn {
			_, _ = io.WriteString(h, m.Role)
			_, _ = h.Write(m.Content)
			seenFirstTurn = true
			break
		}
	}
	if !seenFirstTurn {
		// System messages only: not a conversation yet, and two callers priming
		// with the same system block would collide on an empty tail.
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil))[:32], true
}

// Messages counts the turns a chat request carries, or 0 when it carries none
// or does not parse.
//
// Beside Key because the two together say where a request sits in its
// conversation: the key names the conversation, the count says how far along
// it is. A count that goes DOWN under the same key is a new run of it — the
// same task restarted, or the caller compacting its history.
func Messages(body []byte) int {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return 0
	}
	return len(req.Messages)
}

// Client talks to one llama.cpp backend's slot endpoints.
type Client struct {
	// BaseURL is the backend's own address, e.g. http://127.0.0.1:5802.
	BaseURL string
	HTTP    *http.Client
}

type slotResult struct {
	NSaved    int64 `json:"n_saved"`
	NRestored int64 `json:"n_restored"`
	NWritten  int64 `json:"n_written"`
	NRead     int64 `json:"n_read"`
	Timings   struct {
		SaveMS    float64 `json:"save_ms"`
		RestoreMS float64 `json:"restore_ms"`
	} `json:"timings"`
}

func (c *Client) do(ctx context.Context, slot int, action, filename string) (*slotResult, error) {
	if c.BaseURL == "" {
		return nil, fmt.Errorf("slotcache: no backend address")
	}
	body, _ := json.Marshal(map[string]string{"filename": filename})
	url := fmt.Sprintf("%s/slots/%d?action=%s", strings.TrimRight(c.BaseURL, "/"), slot, action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Minute}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		// The backend says why — "slot is busy", "file not found", or the flag
		// was never passed. Pass it through: a caller that cannot tell those
		// apart will retry the one that can never work.
		return nil, fmt.Errorf("slotcache: %s returned %d: %s", action, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out slotResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("slotcache: %s: unreadable reply: %w", action, err)
	}
	return &out, nil
}

// Save writes the slot's current KV to the store under key. Returns the tokens
// and bytes written.
func (c *Client) Save(ctx context.Context, slot int, key string) (tokens, written int64, err error) {
	r, err := c.do(ctx, slot, "save", key+".bin")
	if err != nil {
		return 0, 0, err
	}
	return r.NSaved, r.NWritten, nil
}

// Restore reads a saved state back into the slot.
func (c *Client) Restore(ctx context.Context, slot int, key string) (tokens, read int64, err error) {
	r, err := c.do(ctx, slot, "restore", key+".bin")
	if err != nil {
		return 0, 0, err
	}
	return r.NRestored, r.NRead, nil
}

// Store is the directory of saved states, and the thing that keeps them from
// eating the disk.
//
// NAMESPACED BY BACKEND IDENTITY, and that is not tidiness. A saved state is
// KV for one model at one context size built by one command; restoring it into
// a different backend is meaningless at best. The namespace is a hash of what
// the backend IS, so a re-quantised model or a changed cmd simply finds no
// files rather than finding wrong ones.
type Store struct {
	Dir string
	// MaxBytes caps the whole store. Zero means 20 GB — roughly ten 50k-token
	// sessions at the measured 36.8 KB per token.
	MaxBytes int64
}

const defaultMaxBytes = 20 << 30

// Namespace derives the per-backend subdirectory from what the backend is.
func Namespace(model, cmd string, ctxSize int) string {
	h := sha256.Sum256([]byte(model + "\x00" + cmd + "\x00" + fmt.Sprint(ctxSize)))
	return hex.EncodeToString(h[:])[:16]
}

// FLAT, AND NOT BY PREFERENCE. llama.cpp validates the filename it is handed and
// refuses anything containing a path separator — a subdirectory per backend
// returns `{"error":"Invalid filename"}` on every save and restore, which would
// have made this whole package silently inert. The namespace is therefore a
// filename PREFIX, not a directory.
func name(model, namespace, key string) string { return filePrefix(model) + namespace + "-" + key }

// SweepOthers deletes every state for a model EXCEPT the namespace given.
//
// A namespace is a hash of what the backend is, so any edit to its command —
// a new quantisation, a flag added or removed — makes every state already on
// disk unreachable. Correct, and it leaves them there: 16 files and 10 GB were
// orphaned by removing one flag, and with a 200 GB cap they would sit until
// eviction happened to reach them. Eviction is oldest-first, so it would take
// them eventually and by accident; this takes them on purpose, the first time a
// backend swaps after the change.
//
// Files are named <model>~<namespace>-<key>.bin so a model's own states can be
// found without reading a hash back.
func (s *Store) SweepOthers(model, keep string) (removed int, freed int64) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return 0, 0
	}
	prefix := filePrefix(model)
	for _, e := range entries {
		n := e.Name()
		if !strings.HasPrefix(n, prefix) || !strings.HasSuffix(n, ".bin") {
			continue
		}
		if strings.HasPrefix(n, prefix+keep+"-") {
			continue // the live namespace
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if err := os.Remove(filepath.Join(s.Dir, n)); err == nil {
			removed++
			freed += fi.Size()
		}
	}
	return removed, freed
}

// filePrefix keeps a model's states identifiable on disk. A served name can
// carry anything a config author typed, so it is reduced to what a filename can
// hold without becoming a path.
func filePrefix(model string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_':
			return r
		default:
			return '-'
		}
	}, model)
	if len(safe) > 40 {
		safe = safe[:40]
	}
	return safe + "~"
}

// Path is where a key's file lives for one backend.
func (s *Store) Path(model, namespace, key string) string {
	return filepath.Join(s.Dir, name(model, namespace, key)+".bin")
}

// Has reports whether a state exists, and touches it so eviction sees it as
// recently used. A read that does not update recency evicts the file somebody
// is about to ask for.
func (s *Store) Has(model, namespace, key string) bool {
	p := s.Path(model, namespace, key)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return false
	}
	// BOTH times, and mtime is the one that counts: Evict sorts on ModTime
	// because Go's FileInfo does not expose atime portably. Touching only atime
	// left recency unchanged and the store evicted exactly the state somebody was
	// about to ask for — caught by the test below, not in production.
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	// A live turn re-uses this conversation: it is not closed any more, so it
	// goes back to being a live state for the next eviction pass.
	_ = os.Remove(p + evictableSuffix)
	return true
}

// Prepare makes the store directory. llama.cpp writes into --slot-save-path
// itself, so it has to exist before a save is asked for.
func (s *Store) Prepare(string) error {
	return os.MkdirAll(s.Dir, 0o700)
}

type entry struct {
	path      string
	size      int64
	atime     time.Time
	evictable bool
}

// evictableSuffix marks a saved state to be evicted before any live state: a
// released conversation's prefix. It is a sidecar next to the .bin, not a state
// itself — the walk counts .bin files only, so a marker is never restored or
// evicted as if it were a conversation.
const evictableSuffix = ".evictable"

// MarkEvictable marks a saved state to be evicted before any live state — a
// released conversation, whose caller has said it is closed. Evict removes it
// on the next pass, even when the store is not over its cap, so a live request
// finds the slot free. Marking a key with no saved state is a no-op: a release
// of an unknown key succeeds without effect.
func (s *Store) MarkEvictable(model, namespace, key string) error {
	p := s.Path(model, namespace, key)
	if fi, err := os.Stat(p); err != nil || fi.IsDir() {
		return nil // nothing saved to mark
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(p+evictableSuffix, nil, 0o600)
}

// UnmarkEvictable clears a state's evictable-first marker. The marker is gone
// on a restore (Has) and on eviction, so this exists for a caller that wants to
// keep a conversation live again without waiting for one of those.
func (s *Store) UnmarkEvictable(model, namespace, key string) {
	_ = os.Remove(s.Path(model, namespace, key) + evictableSuffix)
}

// IsEvictable reports whether a state is marked to be evicted before any live
// one.
func (s *Store) IsEvictable(model, namespace, key string) bool {
	_, err := os.Stat(s.Path(model, namespace, key) + evictableSuffix)
	return err == nil
}

// Evict removes evictable-first states, then deletes least-recently-used live
// states until the store is under its cap. Returns how many files went and how
// many bytes that freed. A marked state is removed even when the store is under
// its cap: a released conversation's prefix is the one a live request should
// take the slot from, and it should not sit there until the disk fills.
func (s *Store) Evict() (removed int, freed int64, err error) {
	max := s.MaxBytes
	if max <= 0 {
		max = defaultMaxBytes
	}
	var all []entry
	var total int64
	err = filepath.Walk(s.Dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || !strings.HasSuffix(p, ".bin") {
			return nil //nolint:nilerr // a vanished file is not this walk's problem
		}
		_, merr := os.Stat(p + evictableSuffix)
		all = append(all, entry{path: p, size: fi.Size(), atime: fi.ModTime(), evictable: merr == nil})
		total += fi.Size()
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	// Marked states first, LRU within each group: a released conversation is
	// evicted before a live one, and among live ones the oldest goes first.
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].evictable != all[j].evictable {
			return all[i].evictable
		}
		return all[i].atime.Before(all[j].atime)
	})
	for _, e := range all {
		if !e.evictable && total <= max {
			break
		}
		if err := os.Remove(e.path); err != nil {
			continue
		}
		_ = os.Remove(e.path + evictableSuffix)
		total -= e.size
		freed += e.size
		removed++
	}
	return removed, freed, nil
}

// DropNamespace removes every state for one backend — what to call when a
// backend goes away, because its states can never be restored into anything
// else and would otherwise sit there until eviction gets to them.
func (s *Store) DropNamespace(namespace string) error {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), namespace+"-") && strings.HasSuffix(e.Name(), ".bin") {
			if err := os.Remove(filepath.Join(s.Dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Manager decides nothing about scheduling and everything about safety.
//
// One backend, one slot, many conversations: it remembers which conversation is
// resident, and when a different one arrives it saves what is there and restores
// what is coming — under a lock, so two requests can never be doing that to the
// same slot at once.
//
// EVERY FAILURE IS SURVIVABLE BY DESIGN. A save that fails costs the outgoing
// conversation its cache; a restore that fails costs the incoming one a reprocess.
// Both are what happens today, every time, without this. So nothing here returns
// an error to the request path: it reports what it did, and the request proceeds
// either way. The one thing it must never do is leave the slot holding a
// conversation it will later claim is a different one.
type Manager struct {
	Store *Store
	// Slot is the llama.cpp slot id. One, because this exists for --parallel 1.
	Slot int
	// Timeout bounds a save or a restore. Measured at 0.6 s and 0.3 s for a
	// 740 MB state; a bound well above that turns a hung backend into a slow
	// request rather than a stuck one.
	Timeout time.Duration

	mu          sync.Mutex
	resident    map[string]string // backend id -> conversation key
	unsupported map[string]bool   // backend id -> "asked once, it cannot do this"
	swept       map[string]bool   // backend id -> "already dropped its stale namespaces"
}

// Swap makes key the resident conversation on a backend, saving whatever was
// there. It returns a short description of what happened, for the log, and
// whether the incoming conversation's cache was restored.
func (m *Manager) Swap(ctx context.Context, c *Client, backendID, namespace, key string) (what string, restored bool) {
	if m == nil || m.Store == nil || key == "" {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unsupported[backendID] {
		return "", false
	}
	if m.resident == nil {
		m.resident = map[string]string{}
		m.unsupported = map[string]bool{}
		m.swept = map[string]bool{}
	}
	if m.resident[backendID] == key {
		return "", false // already here; the backend's own prefix cache handles it
	}
	// First swap for this backend since the daemon started: drop states left by a
	// PREVIOUS shape of it. An edited cmd changes the namespace, so those can
	// never be restored — removing one flag from box1's model orphaned 16 files
	// and 10 GB, which then sat waiting for eviction to happen upon them.
	if !m.swept[backendID] {
		m.swept[backendID] = true
		if n, freed := m.Store.SweepOthers(backendID, namespace); n > 0 {
			what = fmt.Sprintf("dropped %d state(s) from an older shape of this backend, freeing %d MB", n, freed>>20)
		}
	}
	if err := m.Store.Prepare(namespace); err != nil {
		return "store unavailable: " + err.Error(), false
	}

	timeout := m.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	// Save the outgoing conversation FIRST. Doing it after the restore would
	// write the state we just loaded under the previous conversation's name — the
	// one bug in here that corrupts rather than merely slows.
	if prev := m.resident[backendID]; prev != "" {
		sctx, cancel := context.WithTimeout(ctx, timeout)
		_, _, err := c.Save(sctx, m.Slot, name(backendID, namespace, prev))
		cancel()
		if err != nil {
			// A backend without --slot-save-path says so on the first attempt.
			// Ask once, then stop asking: a per-request error on a backend that
			// can never do this is noise in every log line.
			if isUnsupported(err) {
				m.unsupported[backendID] = true
				return "backend cannot save slots", false
			}
			if what != "" {
				what += "; "
			}
			what += "save failed: " + err.Error()
		}
	}

	// The slot no longer holds what it held, whether or not the save worked.
	m.resident[backendID] = key

	if !m.Store.Has(backendID, namespace, key) {
		return what, false
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	_, _, err := c.Restore(rctx, m.Slot, name(backendID, namespace, key))
	cancel()
	if err != nil {
		if isUnsupported(err) {
			m.unsupported[backendID] = true
			return "backend cannot restore slots", false
		}
		return "restore failed: " + err.Error(), false
	}
	if _, _, err := m.Store.Evict(); err != nil {
		return "restored, but eviction failed: " + err.Error(), true
	}
	return "restored", true
}

// Vacate saves the backend's resident conversation, if any, and records the
// slot as holding nothing to save. For a request whose conversation must never
// reach disk (zero data retention): the next Swap finds no resident and saves
// nothing. It restores nothing. what is a short description, "" when nothing
// happened.
func (m *Manager) Vacate(ctx context.Context, c *Client, backendID, namespace string) (what string) {
	if m == nil || m.Store == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unsupported[backendID] {
		return ""
	}
	prev := m.resident[backendID]
	if prev == "" {
		return ""
	}
	delete(m.resident, backendID)
	if err := m.Store.Prepare(namespace); err != nil {
		return "store unavailable: " + err.Error()
	}
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	_, _, err := c.Save(sctx, m.Slot, name(backendID, namespace, prev))
	cancel()
	if err != nil {
		if isUnsupported(err) {
			m.unsupported[backendID] = true
			return "backend cannot save slots"
		}
		return "save failed: " + err.Error()
	}
	return "saved the outgoing conversation; the zdr one is not saved"
}

// Forget drops a backend's resident marker — call it when a backend stops, so
// the next request does not try to save a slot that belongs to a process which
// no longer exists.
func (m *Manager) Forget(backendID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.resident, backendID)
	delete(m.unsupported, backendID)
}

// isUnsupported spots a backend that was started without --slot-save-path.
// llama.cpp answers 501 for that, and there is no point asking it again.
func isUnsupported(err error) bool {
	s := err.Error()
	return strings.Contains(s, "returned 501") || strings.Contains(s, "slot save is not supported")
}

// BlockSize is the span of one prefix hash in Turn.Blocks.
const BlockSize = 1024

// Turn is one chat request's shape: its conversation key, its message count,
// and what the prompt-cache tracker compares with the previous turn.
type Turn struct {
	Key      string
	Messages int
	// Chars is the length of the hashed stream: the tools, then each message's
	// role and content, image and audio data replaced by a short digest so a
	// picture does not count as thousands of characters.
	Chars int
	// Blocks holds one hash per BlockSize chars of that stream; the last one
	// covers a partial block.
	Blocks []uint64
	// Ends[i] is the stream offset where segment i ends; Roles[i] names it
	// ("tools", or the message's role). Segment 0 is the tools when there are
	// any.
	Ends  []int
	Roles []string
	// LastUserStart is the stream offset where the last user message starts,
	// -1 when there is none.
	LastUserStart int
	// Tools reports that segment 0 is the tools.
	Tools bool
}

// Inspect reads a chat body once: the conversation key (exactly Key's:
// declaredID, else inferred), the
// message count (exactly Messages'), and the block hashes of the prompt
// stream. ok is false for a body that carries no conversation.
//
// ONE DECODE. The request path used to decode the body four times (Key and
// Messages, for the activity row and again for session affinity), which at a
// 600 KB agent prompt is most of the cost; the hashing added here is cheaper
// than one of them (BenchmarkInspect600KB).
func Inspect(caller, declared string, body []byte) (t Turn, ok bool) {
	t.LastUserStart = -1
	var req struct {
		Messages []inspectMessage `json:"messages"`
		Tools    json.RawMessage  `json:"tools"`
		declaredFields
	}
	decoded := json.Unmarshal(body, &req) == nil
	if id := declaredID(req.declaredFields, declared); id != "" {
		t.Key = declaredKey(caller, id)
	} else {
		if !decoded {
			return Turn{}, false
		}
		head := make([]headMessage, 0, 2)
		for _, m := range req.Messages {
			head = append(head, headMessage{Role: m.Role, Content: m.Content})
			if m.Role != "system" {
				break
			}
		}
		if t.Key, ok = keyOf(caller, head); !ok {
			return Turn{}, false
		}
	}
	if !decoded {
		return t, true // declared, unreadable: a key and nothing to compare
	}
	t.Messages = len(req.Messages)
	b := blockHasher{blocks: make([]uint64, 0, len(body)/BlockSize+2)}
	b.h.SetSeed(hashSeed)
	nseg := len(req.Messages)
	if t.Tools = len(req.Tools) > 0 && string(req.Tools) != "null"; t.Tools {
		nseg++
	}
	t.Ends = make([]int, 0, nseg)
	t.Roles = make([]string, 0, nseg)
	if t.Tools {
		b.writeString("tools\x00")
		b.write(req.Tools)
		t.Ends, t.Roles = append(t.Ends, b.total), append(t.Roles, "tools")
	}
	for _, m := range req.Messages {
		if m.Role == "user" {
			t.LastUserStart = b.total
		}
		b.writeString(m.Role)
		b.writeString("\x00")
		writeContent(&b, m.Content)
		if len(m.ToolCalls) > 0 {
			b.writeString("\x00")
			b.write(m.ToolCalls)
		}
		if len(m.ToolCallID) > 0 {
			b.writeString("\x00")
			b.write(m.ToolCallID)
		}
		b.writeString("\x01")
		t.Ends, t.Roles = append(t.Ends, b.total), append(t.Roles, m.Role)
	}
	b.finish()
	t.Chars, t.Blocks = b.total, b.blocks
	return t, true
}

// inspectMessage is what of a message reaches the prompt. reasoning_content
// is left out: templates drop it from history, so a client that stops sending
// it has not changed the prompt.
type inspectMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls"`
	ToolCallID json.RawMessage `json:"tool_call_id"`
}

var hashSeed = maphash.MakeSeed()

// writeContent hashes a message's content. A parts array has its image and
// audio parts replaced by a digest: the pixels are not characters, and counting
// a 2 MB base64 image as 2 MB of prompt would make every estimate derived from
// chars meaningless.
func writeContent(b *blockHasher, c json.RawMessage) {
	if len(c) == 0 || c[0] != '[' {
		b.write(c)
		return
	}
	var parts []json.RawMessage
	if json.Unmarshal(c, &parts) != nil {
		b.write(c)
		return
	}
	for _, p := range parts {
		if bytes.Contains(p, []byte(`"image_url"`)) || bytes.Contains(p, []byte(`"input_audio"`)) {
			b.writeString(fmt.Sprintf("<media:%016x>", maphash.Bytes(hashSeed, p)))
			continue
		}
		b.write(p)
	}
}

// blockHasher hashes a stream in BlockSize blocks without copying it.
type blockHasher struct {
	h      maphash.Hash
	n      int // bytes in the current block
	total  int
	blocks []uint64
}

func (b *blockHasher) write(p []byte) {
	for len(p) > 0 {
		k := min(BlockSize-b.n, len(p))
		_, _ = b.h.Write(p[:k])
		b.advance(k)
		p = p[k:]
	}
}

func (b *blockHasher) writeString(s string) {
	for len(s) > 0 {
		k := min(BlockSize-b.n, len(s))
		_, _ = b.h.WriteString(s[:k])
		b.advance(k)
		s = s[k:]
	}
}

func (b *blockHasher) advance(k int) {
	b.n += k
	b.total += k
	if b.n == BlockSize {
		b.blocks = append(b.blocks, b.h.Sum64())
		b.h.Reset()
		b.n = 0
	}
}

func (b *blockHasher) finish() {
	if b.n > 0 {
		b.blocks = append(b.blocks, b.h.Sum64())
	}
}

// MatchChars is how many leading chars of cur equal prev's, to BlockSize
// resolution, and which segment of cur the match ends in (-1 when cur matched
// whole).
func MatchChars(prevBlocks []uint64, prevChars int, cur Turn) (chars, segment int) {
	k := 0
	for k < len(prevBlocks) && k < len(cur.Blocks) && prevBlocks[k] == cur.Blocks[k] {
		k++
	}
	chars = min(k*BlockSize, prevChars, cur.Chars)
	if chars >= cur.Chars {
		return chars, -1
	}
	for i, end := range cur.Ends {
		if chars < end {
			return chars, i
		}
	}
	return chars, -1
}
