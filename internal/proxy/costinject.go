package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/iodesystems/corrallm/internal/config"
)

// Where a reply's "cost" figure comes from. A caller summing them must be able
// to tell a bill from an estimate: the local figure is watts-per-token, not a
// meter reading.
const (
	costFromProvider = "provider"        // the upstream said so (OpenRouter's usage.cost)
	costFromEstimate = "estimate"        // worked out from Claude's tokens, not billed by anyone
	costFromPrices   = "price-table"     // a paid type's per-token rates
	costFromEnergy   = "energy-estimate" // this box's watts-per-token coefficients
	costFromFree     = "free-tier"       // a declared free tier: $0
	costUnpriced     = "unpriced"        // no rates and no energy figures: $0
)

// costCurrency is the unit of every reply's usage.cost: always USD.
const costCurrency = "USD"

// costContract is the /v1/capabilities entry for the usage cost fields.
var costContract = map[string]any{
	"description": "corrallm adds these fields to the `usage` object of an inference reply (streamed: the usage event), where it has a figure. An upstream's own value for a field is kept; a missing field is added.",
	"fields": map[string]string{
		"cost":          "The request's cost as a number in the currency named by cost_currency. A bill or an estimate: read cost_source.",
		"cost_source":   "Where `cost` comes from: " + costFromProvider + " (the upstream reported it, e.g. OpenRouter's usage.cost), " + costFromEstimate + " (worked out from Claude's token counts, not billed by anyone), " + costFromPrices + " (a paid type's per-token rates), " + costFromEnergy + " (this box's watts-per-token coefficients, not a meter reading), " + costFromFree + " (a declared free tier: 0), " + costUnpriced + " (no rates and no energy figures: 0).",
		"cost_currency": "The unit of `cost`. Always \"" + costCurrency + "\".",
	},
	"cost_sources": []string{costFromProvider, costFromEstimate, costFromPrices, costFromEnergy, costFromFree, costUnpriced},
}

// classCost splits a text request's $ into cached, processed and generated.
//
// Provider-reported cost wins when present (OpenRouter): treat it as the
// authoritative total, keeping the table-derived class ratio (or a token share
// when the type is unpriced).
func (p *Proxy) classCost(backend config.Model, u usage) (cCost, pCost, gCost float64) {
	proc := max(u.PromptTokens-u.CachedTokens, 0)
	cCost, pCost, gCost = p.cost.ModelUSDByClass(backend, u.CachedTokens, proc, u.CompletionTokens)
	if u.Cost > 0 {
		if s := cCost + pCost + gCost; s > 0 {
			k := u.Cost / s
			cCost, pCost, gCost = cCost*k, pCost*k, gCost*k
		} else if tot := float64(u.PromptTokens + u.CompletionTokens); tot > 0 {
			cCost = u.Cost * float64(u.CachedTokens) / tot
			pCost = u.Cost * float64(proc) / tot
			gCost = u.Cost * float64(u.CompletionTokens) / tot
		} else {
			gCost = u.Cost
		}
	}
	return cCost, pCost, gCost
}

// free reports that a request costs corrallm nothing. An estimate does not outrank
// a declared free tier, or a caller's own Claude sign-in, which that caller pays
// for: only a provider's own figure says money was spent here.
func (p *Proxy) free(backend config.Model, u usage) bool {
	if u.Cost > 0 && !u.CostEstimated {
		return false
	}
	if p.cost.NoCharge(backend) {
		return true
	}
	t, err := backend.ProxyTarget()
	return u.CostEstimated && err == nil && t != nil && t.CallerAuth
}

// replyCost is the $ the activity row records for a text request, and its
// source. The same steps as the accounting in serve, in the same order —
// costinject_test holds the two equal.
func (p *Proxy) replyCost(backend config.Model, u usage, loadCost float64) (float64, string) {
	c, pr, g := p.classCost(backend, u)
	usd := c + pr + g
	free := p.free(backend, u)
	if free {
		usd = 0
	}
	usd += loadCost
	switch {
	case free:
		return usd, costFromFree
	case u.CostEstimated:
		return usd, costFromEstimate
	case u.Cost > 0:
		return usd, costFromProvider
	case p.cost.IsPaidModel(backend):
		return usd, costFromPrices
	case usd > 0:
		return usd, costFromEnergy
	}
	return usd, costUnpriced
}

// costWindow is how much of a non-streamed body is held back to find its usage
// object in. Usage sits at the end of every shape seen (OpenAI, llama.cpp,
// whose keys are alphabetical) except llama.cpp's rerank, where only "results"
// follows it.
const costWindow = 64 << 10

// costWriter adds corrallm's figure for the request to the usage object the
// caller receives: "cost" in USD, "cost_source" and "cost_currency". OpenRouter already sends
// usage.cost, so one client parser reads every model's cost.
//
// IT SITS OUTSIDE statusCapture, like the STT writers: the capture keeps the
// BACKEND's body, so metering never reads corrallm's own figure back as a
// provider-reported cost.
//
// An event stream is passed through a line at a time (an SSE data line is one
// whole JSON value), so nothing is delayed past the end of the line it is in.
// A JSON body streams through except its last costWindow bytes, which finish
// rewrites. Anything else — an error, a compressed body, another type — goes
// through untouched.
type costWriter struct {
	http.ResponseWriter
	price func(usage) (float64, string)
	// reasoning is the thinking-token count the activity row records; added as
	// usage.completion_tokens_details.reasoning_tokens (OpenAI's field) when
	// the upstream did not send one. nil or !ok adds nothing: an unmeasured
	// count must not read as 0.
	reasoning func(usage) (int, bool)
	// anthropicUsage returns the full Anthropic usage object as JSON for the
	// extra `anthropic_usage` field, or nil when the backend is not Anthropic
	// or no usage was measured.
	anthropicUsage func() []byte

	decided bool
	sse     bool // line mode, else window mode
	active  bool
	held    []byte
	// flushed is true once window mode has written part of the body: the
	// head is gone, so the identity (below) cannot be added any more.
	flushed bool
	// provider and requestID are what the reply's identity (withIdentity)
	// adds: X-Corrallm-Served and X-Corrallm-Request-Id as they stand when
	// the reply starts. "" adds nothing.
	provider, requestID string
}

func (c *costWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 {
		c.ResponseWriter.WriteHeader(code)
		return
	}
	if !c.decided {
		c.decided = true
		h := c.Header()
		ct := h.Get("Content-Type")
		if code >= 200 && code < 300 && h.Get("Content-Encoding") == "" {
			switch {
			case strings.HasPrefix(ct, "text/event-stream"):
				c.active, c.sse = true, true
			case isJSONContentType(ct):
				c.active = true
			}
		}
		if c.active {
			// The backend's length described the backend's body.
			h.Del("Content-Length")
			c.provider, c.requestID = h.Get(HeaderServed), h.Get(HeaderRequestID)
		}
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *costWriter) Write(b []byte) (int, error) {
	if !c.decided {
		c.WriteHeader(http.StatusOK)
	}
	if !c.active {
		return c.ResponseWriter.Write(b)
	}
	c.held = append(c.held, b...)
	var out []byte
	if c.sse {
		i := bytes.LastIndexByte(c.held, '\n')
		if i < 0 {
			return len(b), nil
		}
		out = c.costLines(c.held[:i+1])
		c.held = append([]byte(nil), c.held[i+1:]...)
	} else {
		if len(c.held) <= 2*costWindow {
			return len(b), nil
		}
		cut := len(c.held) - costWindow
		out = c.held[:cut]
		c.flushed = true
		c.held = append([]byte(nil), c.held[cut:]...)
	}
	if _, err := c.ResponseWriter.Write(out); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *costWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// finish writes what is held, with the cost added. Safe on any exit path.
func (c *costWriter) finish() {
	if !c.active || len(c.held) == 0 {
		return
	}
	held := c.held
	c.held = nil
	if c.sse {
		held = c.costLines(held)
	} else {
		if u, ok := usageIn(held); ok {
			held = c.withCost(held, u)
		}
		if !c.flushed {
			held = c.withIdentity(held)
		}
	}
	_, _ = c.ResponseWriter.Write(held)
	c.Flush()
}

// costLines adds the cost to each SSE data line that carries a usage object,
// and the reply's identity to every data line.
func (c *costWriter) costLines(b []byte) []byte {
	if !bytes.Contains(b, []byte(`"usage"`)) && c.provider == "" && c.requestID == "" {
		return b
	}
	var out []byte
	for len(b) > 0 {
		line := b
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line = b[:i+1]
		}
		b = b[len(line):]
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
			var r struct {
				Usage   *usage  `json:"usage"`
				Timings timings `json:"timings"`
			}
			if bytes.Contains(data, []byte(`"usage"`)) && json.Unmarshal(bytes.TrimSpace(data), &r) == nil && r.Usage != nil {
				line = c.withCost(line, mergeTimings(*r.Usage, r.Timings))
			}
			line = c.withIdentity(line)
		}
		out = append(out, line...)
	}
	return out
}

// usageIn reads the usage (and llama.cpp's sibling timings) from the end of a
// JSON body: the LAST top-level-looking "usage" object, the one extractUsage
// would find.
func usageIn(b []byte) (usage, bool) {
	var u usage
	s, e, ok := objectAfter(b, "usage")
	if !ok || json.Unmarshal(b[s:e], &u) != nil {
		return usage{}, false
	}
	var t timings
	if s, e, ok := objectAfter(b, "timings"); ok {
		_ = json.Unmarshal(b[s:e], &t)
	}
	return mergeTimings(u, t), true
}

// objectAfter finds the last `"key": {…}` in b and returns the object's span.
// A key inside a JSON string cannot match: its quotes would be escaped.
func objectAfter(b []byte, key string) (int, int, bool) {
	i := bytes.LastIndex(b, []byte(`"`+key+`"`))
	if i < 0 {
		return 0, 0, false
	}
	j := i + len(key) + 2
	for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\n' || b[j] == '\r') {
		j++
	}
	if j >= len(b) || b[j] != ':' {
		return 0, 0, false
	}
	j++
	for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\n' || b[j] == '\r') {
		j++
	}
	if j >= len(b) || b[j] != '{' {
		return 0, 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(b[j:]))
	var raw json.RawMessage
	if dec.Decode(&raw) != nil {
		return 0, 0, false
	}
	return j, j + int(dec.InputOffset()), true
}

// withCost inserts "cost", "cost_source" and "cost_currency" before the usage object's closing
// brace. An upstream's own "cost" is kept (it is what the figure is); only the
// source is added. The reasoning count goes into completion_tokens_details,
// created when absent; an upstream's own reasoning_tokens is kept.
func (c *costWriter) withCost(b []byte, u usage) []byte {
	s, e, ok := objectAfter(b, "usage")
	if !ok {
		return b
	}
	var have map[string]json.RawMessage
	if json.Unmarshal(b[s:e], &have) != nil {
		return b
	}
	usd, source := c.price(u)
	var add []string
	if _, ok := have["cost"]; !ok {
		// 10 significant digits: float sums print as 0.0000009380000000000001.
		add = append(add, `"cost":`+strconv.FormatFloat(usd, 'g', 10, 64))
	}
	if _, ok := have["cost_source"]; !ok {
		add = append(add, `"cost_source":"`+source+`"`)
	}
	// The unit of "cost", whoever supplied the figure.
	if _, ok := have["cost_currency"]; !ok {
		add = append(add, `"cost_currency":"`+costCurrency+`"`)
	}
	// anthropic_usage carries the full Anthropic usage object so a meter that
	// prices cache writes (5m/1h) and thinking tokens can read them without a
	// second call. Nil for non-Anthropic backends.
	if c.anthropicUsage != nil {
		if au := c.anthropicUsage(); len(au) > 0 {
			if _, ok := have["anthropic_usage"]; !ok {
				add = append(add, `"anthropic_usage":`+string(au))
			}
		}
	}
	// nestAt/nest: an insertion into an existing completion_tokens_details.
	nestAt, nest := -1, ""
	if c.reasoning != nil {
		if n, ok := c.reasoning(u); ok {
			field := `"reasoning_tokens":` + strconv.Itoa(n)
			raw, has := have["completion_tokens_details"]
			var det map[string]json.RawMessage
			switch {
			case !has:
				add = append(add, `"completion_tokens_details":{`+field+`}`)
			case json.Unmarshal(raw, &det) == nil && det != nil:
				if _, ok := det["reasoning_tokens"]; !ok {
					if _, de, ok := objectAfter(b[s:e], "completion_tokens_details"); ok {
						nestAt, nest = s+de-1, field
						if len(det) > 0 {
							nest = "," + field
						}
					}
				}
			}
		}
	}
	if len(add) == 0 && nestAt < 0 {
		return b
	}
	ins := strings.Join(add, ",")
	if len(have) > 0 && ins != "" {
		ins = "," + ins
	}
	closeAt := e - 1 // the object's closing brace
	out := make([]byte, 0, len(b)+len(ins)+len(nest))
	if nestAt >= 0 {
		out = append(out, b[:nestAt]...)
		out = append(out, nest...)
		out = append(out, b[nestAt:closeAt]...)
	} else {
		out = append(out, b[:closeAt]...)
	}
	out = append(out, ins...)
	return append(out, b[closeAt:]...)
}

// withStreamUsage asks for the usage chunk on a streamed request that did not
// say. llama.cpp (and OpenAI's own API) send a stream's usage only when asked
// with stream_options.include_usage; OpenRouter always sends it. A client
// written for OpenRouter therefore saw no cost from corrallm on any stream
// (owner 10-27). The usage chunk is part of the OpenAI stream contract — a
// chunk with empty choices — so a client that did not ask can still parse it.
// An explicit include_usage, true or false, is the caller's and is kept.
func withStreamUsage(body []byte) ([]byte, bool) {
	var probe struct {
		Stream        bool `json:"stream"`
		StreamOptions *struct {
			IncludeUsage *bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if json.Unmarshal(body, &probe) != nil || !probe.Stream {
		return body, false
	}
	if probe.StreamOptions != nil && probe.StreamOptions.IncludeUsage != nil {
		return body, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body, false
	}
	opts := map[string]json.RawMessage{}
	if raw, ok := m["stream_options"]; ok {
		_ = json.Unmarshal(raw, &opts)
	}
	opts["include_usage"] = json.RawMessage("true")
	b, err := json.Marshal(opts)
	if err != nil {
		return body, false
	}
	m["stream_options"] = b
	out, err := json.Marshal(m)
	if err != nil {
		return body, false
	}
	return out, true
}

// identityContract is the /v1/capabilities entry for the reply identity.
var identityContract = map[string]any{
	"description": "corrallm adds these top-level fields to an inference reply's JSON (streamed: every event), OpenRouter's way, where the upstream sent none. An upstream's own value is never replaced: a lane routed to OpenRouter keeps OpenRouter's.",
	"fields": map[string]string{
		"provider": "The model that answered: the lane member, as X-Corrallm-Served.",
		"id":       "Only where the upstream sent no id: the request id (X-Corrallm-Request-Id). Either id finds the request at GET /api/v1/generation?id=.",
	},
}

// withIdentity adds "provider" (the served model) and, on a completion
// whose upstream sent no "id", "id" (the request id) as the first keys of
// the top-level JSON object in b: a whole JSON body, or one SSE "data:"
// line. Only a whole object is changed: a body over 2*costWindow, whose head
// went out before its keys could all be read, gets none, so an upstream's
// own provider is never doubled. Anything not an object goes through.
func (c *costWriter) withIdentity(b []byte) []byte {
	if c.provider == "" && c.requestID == "" {
		return b
	}
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	if rest, ok := bytes.CutPrefix(b[i:], []byte("data:")); ok {
		i = len(b) - len(rest)
		for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
			i++
		}
	}
	if i >= len(b) || b[i] != '{' {
		return b
	}
	have, complete := topLevelKeys(b[i:])
	if !complete {
		return b
	}
	var add []string
	if _, ok := have["provider"]; !ok && c.provider != "" {
		v, _ := json.Marshal(c.provider)
		add = append(add, `"provider":`+string(v))
	}
	if _, ok := have["id"]; !ok && c.requestID != "" {
		if _, ok := have["choices"]; ok {
			v, _ := json.Marshal(c.requestID)
			add = append(add, `"id":`+string(v))
		}
	}
	if len(add) == 0 {
		return b
	}
	ins := strings.Join(add, ",")
	if len(have) > 0 {
		ins += ","
	}
	out := make([]byte, 0, len(b)+len(ins))
	out = append(out, b[:i+1]...)
	out = append(out, ins...)
	return append(out, b[i+1:]...)
}

// topLevelKeys reads the keys of the JSON object b starts with. complete is
// false when b ends (or breaks) before the object closes.
func topLevelKeys(b []byte) (map[string]struct{}, bool) {
	keys := map[string]struct{}{}
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return keys, false
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return keys, false
		}
		k, ok := t.(string)
		if !ok {
			return keys, false
		}
		keys[k] = struct{}{}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return keys, false
		}
	}
	if _, err := dec.Token(); err != nil {
		return keys, false
	}
	return keys, true
}
