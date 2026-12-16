package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/sched"
	"github.com/iodesystems/corrallm/internal/store"
)

// KV-POOL ADMISSION, proxy side (sched/kvpool.go has the rule).
//
// kvAsk sizes a request's KV need before admission; the reply's KV-full
// failure is re-queued once (kvFull).

// kvBytesPerToken sizes a body in tokens for KV admission. Measured over 14
// days of Swift traffic: actual bytes/token p5 3.10, p50 3.66, p95 3.93, so
// bytesPerTokenEstimate (4) under-counted the prompt 95 % of the time, the p95
// by 9.1k tokens. 3.3 sits between p5 and p50. KV only: bytesPerTokenEstimate
// feeds other features (the reasoning budget) and stays as it is.
const kvBytesPerToken = 3.3

// kvTokens is n body bytes in tokens at kvBytesPerToken.
func kvTokens(n int) int { return int(float64(n) / kvBytesPerToken) }

// kvAsk is the request's expected KV need on a model with kvPool, nil
// without one. Prompt: when the conversation's previous turn (prompt +
// completion) and its body size are known and the body grew, the previous
// context plus the growth in tokens; else the larger of the body in tokens and
// the previous context. Output reserve: min(max_tokens or max_completion_tokens
// when sent, kvPool.reserveTokens). The sum is capped at contextPerRequest,
// which llama-server enforces per slot (--kv-unified-per-slot), so no request
// needs more.
func (p *Proxy) kvAsk(r *http.Request, backend config.Model, body []byte) *sched.KVAsk {
	k := backend.KVPool
	if k == nil {
		return nil
	}
	// Images priced by their pixels, not their base64 (imagesize.go).
	size := estBodyBytes(body, kvBytesPerToken)
	est := kvTokens(size)
	prompt, prevCtx, prevBody, usedPrev := est, 0, 0, false
	if c, ok := r.Context().Value(conversationCtxKey{}).(conversation); ok {
		prevCtx, prevBody = p.cacheTracker.LastContext(c.id, time.Now().UnixMilli())
		switch {
		case prevCtx > 0 && prevBody > 0 && prevBody <= size:
			prompt, usedPrev = prevCtx+kvTokens(size-prevBody), true
		case prevCtx > prompt:
			prompt, usedPrev = prevCtx, true
		}
	}
	reserve := k.Reserve()
	mt := requestMaxTokens(body)
	if mt > 0 && mt < reserve {
		reserve = mt
	}
	need := prompt + reserve
	capped := false
	if backend.ContextPerRequest > 0 && need > backend.ContextPerRequest {
		need, capped = backend.ContextPerRequest, true
	}
	return &sched.KVAsk{Tokens: need, Pool: k.Tokens, Bypass: k.Bypass(), Account: sched.KVAccount{
		BodyBytes: len(body), BodyEst: est, PrevCtx: prevCtx, PrevBodyBytes: prevBody, UsedPrev: usedPrev, Prompt: prompt,
		Reserve: reserve, MaxTokens: mt, Uncapped: prompt + reserve, Capped: capped}}
}

// kvHold is the KV pool's hold of a request on one backend: the sum over the
// attempts on it (a KV-full retry asks again on the same backend). The walk
// moving to another backend starts it over, so the figure belongs to the
// backend that is logged, as the charge does.
type kvHold struct {
	by string // the backend of the last attempt
	d  time.Duration
}

func (h *kvHold) add(backend string, d time.Duration) {
	if backend != h.by {
		h.by, h.d = backend, 0
	}
	h.d += d
}

// kvRow is the activity_kv row of a request charged by a, from what the reply
// reported. nil without an ask. heldFor is the pool's hold on the logged
// backend, summed over its attempts (a KV-full retry asks again); status and errText are the reply's, for
// the context-window refusal; kvFullSeen is that the reply carried llama-server's
// KV-full text.
func kvRow(a *sched.KVAsk, u usage, heldFor time.Duration, retried, kvFullSeen bool, status int, errText string) *store.KVRow {
	if a == nil {
		return nil
	}
	c := a.Account
	k := &store.KVRow{Charged: a.Tokens, PromptEst: c.Prompt, BodyEst: c.BodyEst, PrevCtx: c.PrevCtx, PrevBodyBytes: c.PrevBodyBytes, UsedPrev: c.UsedPrev,
		Reserve: c.Reserve, MaxTokens: c.MaxTokens, Uncapped: c.Uncapped, Capped: c.Capped, BodyBytes: c.BodyBytes,
		HoldMS: heldFor.Milliseconds(), KVFull: kvFullOutcome(retried, kvFullSeen)}
	k.SetUsage(u.PromptTokens, u.CompletionTokens)
	if status == http.StatusBadRequest {
		k.CapReq, k.CapLimit = parseContextRefusal(errText)
	}
	return k
}

// kvFullOutcome classifies a request's brush with the backend's KV-full
// failure: retried is that it was re-queued once; seen that the final reply
// carried the failure. A first failure before any byte is always retried, so
// an unretried one reached the caller mid-stream.
func kvFullOutcome(retried, seen bool) string {
	switch {
	case retried && seen:
		return store.KVFullRetriedFailed
	case retried:
		return store.KVFullRetriedOK
	case seen:
		return store.KVFullMidStream
	}
	return store.KVFullNone
}

// contextRefusal matches llama-server's refusal of a request larger than the
// window of its slot: "request (89653 tokens) exceeds the available context
// size (86016 tokens)".
var contextRefusal = regexp.MustCompile(`request \((\d+) tokens?\) exceeds the available context size \((\d+) tokens?\)`)

// parseContextRefusal is the requested size and the window in a context-size
// refusal's text; 0, 0 when text is not one.
func parseContextRefusal(text string) (requested, limit int) {
	m := contextRefusal.FindStringSubmatch(text)
	if m == nil {
		return 0, 0
	}
	requested, _ = strconv.Atoi(m[1])
	limit, _ = strconv.Atoi(m[2])
	return requested, limit
}

// requestMaxTokens is the body's max_tokens, else max_completion_tokens; 0
// when neither is a positive number.
func requestMaxTokens(body []byte) int {
	var q struct {
		MaxTokens           *int `json:"max_tokens"`
		MaxCompletionTokens *int `json:"max_completion_tokens"`
	}
	if json.Unmarshal(body, &q) != nil {
		return 0
	}
	switch {
	case q.MaxTokens != nil && *q.MaxTokens > 0:
		return *q.MaxTokens
	case q.MaxCompletionTokens != nil && *q.MaxCompletionTokens > 0:
		return *q.MaxCompletionTokens
	}
	return 0
}

// kvFullText is the error llama-server sends every request in a batch it
// cannot fit in the KV cache even at batch size 1, after clearing idle slots
// (server-context.cpp decode(): n_batch == 1 && ret == 1). It is a
// server_error, HTTP 500, as a JSON body before the first token, or as an SSE
// error event once a stream started (that one is passed through).
const kvFullText = "Context size has been exceeded."

// errKVFull is returned from ModifyResponse for a local backend's KV-full 500
// that may be retried: nothing reached the caller, so the walk re-queues the
// request once on the same backend.
var errKVFull = errors.New("backend KV cache full")

// kvFullPeekLimit bounds how much of a 500 body is read to classify it.
const kvFullPeekLimit = 4 << 10

// peekKVFull reports whether resp is llama-server's KV-full failure. The
// peeked bytes are put back, so a reply that is not one passes through whole.
func peekKVFull(resp *http.Response) bool {
	if resp.StatusCode != http.StatusInternalServerError || resp.Body == nil || resp.Header.Get("Content-Encoding") != "" {
		return false
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, kvFullPeekLimit))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	return strings.Contains(upstreamErrorText(head), kvFullText)
}

// kvFullReply reports whether a reply (status, the captured head buf and end
// tail) carried llama-server's KV-full failure in its error shape: a status of
// 400 or more with the text in the error body, or an SSE data frame holding an
// error object once a stream started (the status is 200 then). The text alone
// is not enough: a 200 reply may quote it as content.
func kvFullReply(status int, buf, tail []byte) bool {
	if !bytes.Contains(buf, []byte(kvFullText)) && !bytes.Contains(tail, []byte(kvFullText)) {
		return false
	}
	if status >= http.StatusBadRequest {
		return true
	}
	for _, part := range [][]byte{buf, tail} {
		for _, line := range bytes.Split(part, []byte("\n")) {
			frame, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
			if !ok || !bytes.Contains(frame, []byte(kvFullText)) {
				continue
			}
			var f struct {
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(frame, &f) == nil && len(f.Error) > 0 && strings.Contains(upstreamErrorText(frame), kvFullText) {
				return true
			}
		}
	}
	return false
}

// kvNeed is a's tokens for a log line; 0 without an ask.
func kvNeed(a *sched.KVAsk) int {
	if a == nil {
		return 0
	}
	return a.Tokens
}
