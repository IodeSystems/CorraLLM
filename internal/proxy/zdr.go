package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/iodesystems/agentkit/llm"
	"github.com/iodesystems/corrallm/internal/config"
)

// Zero data retention (P86, owner 11-23).
//
// A request runs under ZDR when its key is marked `zdr` (a child inherits its
// parent's and cannot turn it off), or when its body carries OpenRouter's
// field `provider: {"zdr": true}` or `provider: {"data_collection": "deny"}`.
// Effective ZDR = key OR request: a request cannot turn a key's ZDR off.
//
// A ZDR request persists no content anywhere corrallm writes:
//   - no activity_payload row (request, reply, upstream headers); the
//     activity row keeps metadata and activity.zdr = 1;
//   - no slot-cache save of its conversation (swapSlot);
//   - no prompt or reply text in an activity error (loop-cut sample,
//     backend error text) or a log line;
//   - so nothing for the corpora that read activity_payload.
//
// It runs only where its content is not retained: a local model whose
// command does not write prompts to disk (--log-prompts-dir), or a remote
// model whose provider or model entry is marked `zdr: true`. corrallm then
// sends that provider's own flag where one exists (zdrUpstreamBody). Anything
// else is refused with 403 zdr_unavailable before any upstream call; a lane
// skips its non-ZDR members rather than failing over to them.
//
// NOT covered, by design: llama.cpp's in-memory prompt cache (--cache-ram)
// and KV slots hold the conversation in RAM/VRAM until evicted or the process
// exits. Volatile, never written to disk, allowed.

// HeaderZDR is on every reply of a request that ran under ZDR.
const HeaderZDR = "X-Corrallm-ZDR"

type zdrCtxKey struct{}

func withZDR(ctx context.Context) context.Context { return context.WithValue(ctx, zdrCtxKey{}, true) }

// zdrFrom reports whether the request runs under ZDR. The guard calls
// corrallm makes on a request's behalf inherit it through the context.
func zdrFrom(ctx context.Context) bool {
	v, _ := ctx.Value(zdrCtxKey{}).(bool)
	return v
}

// requestZDR reports whether a JSON body asks for ZDR with OpenRouter's
// provider preferences: provider.zdr true, or provider.data_collection "deny".
func requestZDR(body []byte) bool {
	if !bytes.Contains(body, []byte(`"provider"`)) {
		return false
	}
	var probe struct {
		Provider *struct {
			ZDR            *bool  `json:"zdr"`
			DataCollection string `json:"data_collection"`
		} `json:"provider"`
	}
	if json.Unmarshal(body, &probe) != nil || probe.Provider == nil {
		return false
	}
	return (probe.Provider.ZDR != nil && *probe.Provider.ZDR) ||
		strings.EqualFold(strings.TrimSpace(probe.Provider.DataCollection), "deny")
}

// logsPrompts reports whether a local backend's command writes every prompt
// to disk (llama-server --log-prompts-dir, or its env form).
func logsPrompts(m config.Model) bool {
	cmds := []string{m.Cmd}
	for _, pl := range m.Placements {
		cmds = append(cmds, pl.Cmd)
	}
	for _, c := range cmds {
		if strings.Contains(c, "--log-prompts-dir") || strings.Contains(c, "LLAMA_ARG_LOG_PROMPTS_DIR") {
			return true
		}
	}
	return false
}

// zdrEligible reports whether m may serve a ZDR request.
func zdrEligible(m config.Model) bool {
	if logsPrompts(m) {
		return false
	}
	if !isRemote(m) {
		return true
	}
	return m.ZDR || m.ProviderZDR
}

// filterByZDR keeps the candidates that may serve a ZDR request. Like
// filterBySensitive there is no keep-all fallback: an empty result is the
// refusal.
func filterByZDR(cands []config.Candidate) []config.Candidate {
	kept := make([]config.Candidate, 0, len(cands))
	for _, c := range cands {
		if zdrEligible(c.Model) {
			kept = append(kept, c)
		}
	}
	return kept
}

// maxZDRNames bounds the eligible-model list a refusal carries.
const maxZDRNames = 20

// zdrModels lists the served models that may serve a ZDR request, sorted.
func (p *Proxy) zdrModels() []string {
	var out []string
	for name, m := range p.config().Models {
		if !m.Disabled && zdrEligible(m) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// writeZDRUnavailable refuses a ZDR request no candidate may serve: 403,
// type and code zdr_unavailable. Nothing was sent upstream.
func (p *Proxy) writeZDRUnavailable(w http.ResponseWriter, served string) string {
	names := p.zdrModels()
	more := ""
	if len(names) > maxZDRNames {
		more = fmt.Sprintf(" and %d more", len(names)-maxZDRNames)
		names = names[:maxZDRNames]
	}
	msg := fmt.Sprintf("model %q cannot serve a zero-data-retention request: it is a remote model whose provider is not marked zdr "+
		"(or a local backend that writes prompts to disk). ZDR-eligible models: %s%s", served, strings.Join(names, ", "), more)
	if len(names) == 0 {
		msg = fmt.Sprintf("model %q cannot serve a zero-data-retention request, and no model on this box can", served)
	}
	openAIError(w, http.StatusForbidden, "zdr_unavailable", "zdr_unavailable", "", msg)
	return msg
}

// providerOf is config.Model.Provider (inferred from the proxy host), a
// variable so a test can name a loopback fake "openai" or "openrouter".
var providerOf = func(m config.Model) string { return m.Provider() }

// zdrUpstreamBody shapes the JSON body bound for backend m. corrallm consumes
// provider.zdr and provider.data_collection; they are removed (and
// `provider` with them when nothing else is left) for every upstream except
// OpenRouter, which reads them. Under ZDR the provider's own flag is set:
// OpenRouter provider.zdr = true, OpenAI store = false. Anthropic, Fireworks
// and the rest have no per-request flag: their `zdr: true` in the config means
// an account-level agreement, and nothing is added. note says what changed.
func zdrUpstreamBody(body []byte, m config.Model, zdr bool) (out []byte, note string) {
	if !zdr && !bytes.Contains(body, []byte(`"provider"`)) {
		return body, ""
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return body, ""
	}
	remote := isRemote(m)
	provider := providerOf(m)
	var notes []string
	var prov map[string]json.RawMessage
	if raw, ok := top["provider"]; ok {
		_ = json.Unmarshal(raw, &prov)
	}
	switch {
	case remote && provider == "openrouter":
		if zdr {
			if prov == nil {
				prov = map[string]json.RawMessage{}
			}
			prov["zdr"] = json.RawMessage("true")
			notes = append(notes, "zdr: provider.zdr=true")
		}
	case prov != nil:
		_, a := prov["zdr"]
		_, b := prov["data_collection"]
		if a || b {
			delete(prov, "zdr")
			delete(prov, "data_collection")
			notes = append(notes, "zdr: provider fields stripped")
		}
	}
	if prov != nil {
		if len(prov) == 0 {
			delete(top, "provider")
		} else if pb, err := json.Marshal(prov); err == nil {
			top["provider"] = pb
		}
	}
	if zdr && remote && provider == "openai" {
		top["store"] = json.RawMessage("false")
		notes = append(notes, "zdr: store=false")
	}
	if len(notes) == 0 {
		return body, ""
	}
	nb, err := json.Marshal(top)
	if err != nil {
		return body, ""
	}
	return nb, strings.Join(notes, "; ")
}

// zdrCutText describes a loop cut without its sample, which is reply text.
func zdrCutText(r *llm.RepetitionInfo) string {
	if r == nil {
		return ""
	}
	if r.Period == 0 {
		return fmt.Sprintf("went round a %s loop %d times in %s (sample not stored: zdr)", r.Kind, r.Reps, r.Where)
	}
	return fmt.Sprintf("repeated a %d-character block %d times in %s (sample not stored: zdr)", r.Period, r.Reps, r.Where)
}

// zdrContract is the `zdr` entry of /v1/capabilities.
func (p *Proxy) zdrContract() map[string]any {
	return map[string]any{
		"description": "Zero data retention: a ZDR request persists no prompt or reply anywhere corrallm writes, and runs only on models that retain none.",
		"activation": map[string]any{
			"key":     "a key marked zdr (admin: config `keys.<key>.zdr: true`, or zdr on a minted key; POST/PATCH /v1/keys {\"zdr\": true} on a subkey). A subkey inherits its parent's and cannot turn it off.",
			"request": "OpenRouter's provider preferences in the body: {\"provider\": {\"zdr\": true}} or {\"provider\": {\"data_collection\": \"deny\"}}.",
			"rule":    "effective ZDR = key OR request; a request cannot turn a key's ZDR off.",
		},
		"not_stored": []string{
			"request and response bodies and upstream headers (no activity_payload row)",
			"the conversation's llama.cpp slot state (no slot-cache save to disk)",
			"prompt or reply text in the activity row's error (loop-cut samples, backend error text) and in log lines",
			"anything in the corpora built from captured payloads",
		},
		"stored":    "the activity row's metadata only: key, model, path, status, tokens, cost, timing, a conversation hash, and zdr = 1.",
		"in_memory": "llama.cpp keeps the prompt in RAM/VRAM (KV slots, the --cache-ram prompt cache) until evicted or the process exits. Volatile, never written to disk; allowed.",
		"routing": map[string]any{
			"local":        "any local model whose backend command does not write prompts to disk (--log-prompts-dir).",
			"remote":       "only a model whose provider or model entry is marked zdr: true. corrallm sends the provider's own flag: OpenAI store: false, OpenRouter provider.zdr: true. Anthropic and Fireworks have no per-request flag; their zdr: true means an account-level ZDR agreement (Fireworks: ZDR by default for open models), and nothing is added.",
			"lanes":        "a lane skips its non-ZDR members; it never fails over to one.",
			"forwarding":   "provider.zdr and provider.data_collection are removed before forwarding to any upstream but OpenRouter.",
			"eligible_now": p.zdrModels(),
		},
		"refusal": map[string]any{
			"status": http.StatusForbidden, "type": "zdr_unavailable", "code": "zdr_unavailable",
			"means": "no candidate for the requested model may serve a ZDR request; nothing was sent upstream and nothing is billed",
			"do":    "use a model from the message's ZDR-eligible list, or fail",
		},
		"header": HeaderZDR + ": 1 on every reply of a request that ran under ZDR, refusals included.",
	}
}
