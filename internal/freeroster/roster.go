// Package freeroster keeps the set of models a provider currently offers for
// free, refreshed periodically (P16e). A provider's :free roster churns —
// OpenRouter adds and drops free models — so a statically-configured free model
// can silently go paid (402) or vanish (404). Error-spill catches that
// reactively; this catches it PROACTIVELY: a model that has left the roster is
// marked stale and the selector routes around it before a request hits it.
package freeroster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Roster holds each provider's currently-free model ids. Safe for concurrent use.
type Roster struct {
	mu         sync.RWMutex
	byProvider map[string]*providerRoster
}

type providerRoster struct {
	free      map[string]bool
	fetchedAt time.Time
	err       string
}

// New builds an empty roster.
func New() *Roster { return &Roster{byProvider: map[string]*providerRoster{}} }

// Set records a provider's free set (or a fetch error, leaving the prior set in
// place so a transient fetch failure does not wrongly strand every model).
func (r *Roster) Set(provider string, freeIDs []string, err error, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pr := r.byProvider[provider]
	if pr == nil {
		pr = &providerRoster{free: map[string]bool{}}
		r.byProvider[provider] = pr
	}
	pr.fetchedAt = now
	if err != nil {
		pr.err = err.Error()
		return
	}
	pr.err = ""
	pr.free = make(map[string]bool, len(freeIDs))
	for _, id := range freeIDs {
		pr.free[id] = true
	}
}

// Has reports whether a model is free for a provider. known is false when the
// provider has never been fetched (or the last fetch errored and left no set),
// so a caller can distinguish "confirmed gone" from "don't know yet" and avoid
// stranding a model on missing data.
func (r *Roster) Has(provider, id string) (free, known bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	pr := r.byProvider[provider]
	if pr == nil || len(pr.free) == 0 {
		return false, false
	}
	return pr.free[id], true
}

// ProviderView is a provider's roster for the API.
type ProviderView struct {
	Provider  string   `json:"provider"`
	Free      []string `json:"free"`
	Count     int      `json:"count"`
	FetchedAt int64    `json:"fetchedAt,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// Snapshot returns each provider's roster for display, provider-sorted.
func (r *Roster) Snapshot() []ProviderView {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ProviderView, 0, len(r.byProvider))
	for name, pr := range r.byProvider {
		ids := make([]string, 0, len(pr.free))
		for id := range pr.free {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		v := ProviderView{Provider: name, Free: ids, Count: len(ids), Error: pr.err}
		if !pr.fetchedAt.IsZero() {
			v.FetchedAt = pr.fetchedAt.Unix()
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

// FetchFree GETs an OpenAI-compatible /v1/models endpoint (base URL + auth
// header) and returns the ids that are free — either a ":free" id suffix or
// pricing prompt/completion both "0". The two signals normally agree; either is
// sufficient (see the OpenRouter research).
func FetchFree(ctx context.Context, hc *http.Client, modelsURL string, headers map[string]string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("models endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return parseFree(body)
}

func parseFree(body []byte) ([]string, error) {
	var doc struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("parse models: %w", err)
	}
	var free []string
	for _, m := range doc.Data {
		if hasFreeSuffix(m.ID) || (m.Pricing.Prompt == "0" && m.Pricing.Completion == "0") {
			free = append(free, m.ID)
		}
	}
	return free, nil
}

func hasFreeSuffix(id string) bool {
	const s = ":free"
	return len(id) >= len(s) && id[len(id)-len(s):] == s
}

// Entry is one catalog row, carrying the fields discovery needs to decide
// whether a model belongs in a chat lane. FetchFree answers "is it free"; this
// answers "what is it".
type Entry struct {
	ID             string
	Free           bool
	InputModality  string // e.g. "text", "text+image"; empty when unreported
	OutputModality string
	ContextLength  int
	// Name/Description are the provider's own human labels, empty on the many
	// endpoints that report neither. Discovery ignores them; a person choosing
	// a model off a catalogue of three hundred ids cannot.
	Name        string
	Description string
	// PromptUSD/CompletionUSD are dollars per TOKEN as the provider advertises
	// them (OpenRouter's own unit), or 0 when unpriced. Kept as parsed numbers
	// rather than the raw strings so a UI can sort by cost — the reason to look
	// at a catalogue at all is usually "what does this one cost".
	PromptUSD     float64
	CompletionUSD float64
}

// FetchCatalog GETs an OpenAI-compatible /v1/models and returns every row with
// the signals discovery filters on. Separate from FetchFree because staleness
// checking only needs ids, while discovery must exclude non-chat models: the
// zero-price test alone admits OpenRouter's music-generation and router
// pseudo-models, and enrolling a music model as a chat backend is worse than
// missing a free one.
func FetchCatalog(ctx context.Context, hc *http.Client, modelsURL string, headers map[string]string) ([]Entry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("models endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return parseCatalog(body)
}

// catalogRow is one /v1/models row in any of the shapes providers send. The
// OpenAI spec defines only id; everything else is a vendor extension, so each
// field below names who sends it.
type catalogRow struct {
	ID          string `json:"id"`
	Name        string `json:"name"`         // OpenRouter
	DisplayName string `json:"display_name"` // Anthropic, Together
	Desc        string `json:"description"`
	Pricing     struct {
		Prompt     any `json:"prompt"`     // OpenRouter: $/token, as a string
		Completion any `json:"completion"` // OpenRouter
		Input      any `json:"input"`      // Together: $/1M tokens, as a number
		Output     any `json:"output"`     // Together
	} `json:"pricing"`
	ContextLength  int `json:"context_length"`   // OpenRouter, Together, Fireworks
	ContextWindow  int `json:"context_window"`   // Groq
	MaxModelLen    int `json:"max_model_len"`    // vLLM
	MaxInputTokens int `json:"max_input_tokens"` // Anthropic
	Architecture   struct {
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
		Modality         string   `json:"modality"` // legacy "text->text"
	} `json:"architecture"`
}

// num reads a price that may be a JSON string or number; ok is false when
// absent or unparseable, which is distinct from a listed price of 0.
func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil
	}
	return 0, false
}

func parseCatalog(body []byte) ([]Entry, error) {
	var doc struct {
		Data []catalogRow `json:"data"`
	}
	// Together returns a bare array instead of {"data": [...]}.
	if t := strings.TrimSpace(string(body)); strings.HasPrefix(t, "[") {
		if err := json.Unmarshal(body, &doc.Data); err != nil {
			return nil, fmt.Errorf("parse models: %w", err)
		}
	} else if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("parse models: %w", err)
	}
	out := make([]Entry, 0, len(doc.Data))
	for _, m := range doc.Data {
		e := Entry{
			ID:          m.ID,
			Name:        m.Name,
			Description: m.Desc,
		}
		if e.Name == "" {
			e.Name = m.DisplayName
		}
		for _, n := range []int{m.ContextLength, m.ContextWindow, m.MaxModelLen, m.MaxInputTokens} {
			if n > 0 {
				e.ContextLength = n
				break
			}
		}
		// Unparseable or absent pricing lands at 0, which reads as "unpriced".
		// Free needs a LISTED zero for both, which absent pricing is not.
		p, pok := num(m.Pricing.Prompt)
		c, cok := num(m.Pricing.Completion)
		if !pok && !cok {
			// Together lists dollars per million; Entry is dollars per token.
			p, pok = num(m.Pricing.Input)
			c, cok = num(m.Pricing.Output)
			p, c = p/1e6, c/1e6
		}
		e.PromptUSD, e.CompletionUSD = p, c
		e.Free = hasFreeSuffix(m.ID) || (pok && cok && p == 0 && c == 0)
		e.InputModality = strings.Join(m.Architecture.InputModalities, "+")
		e.OutputModality = strings.Join(m.Architecture.OutputModalities, "+")
		// Older payloads report only "text->text"; split it so one filter works
		// against both shapes.
		if e.InputModality == "" && m.Architecture.Modality != "" {
			if in, out, ok := strings.Cut(m.Architecture.Modality, "->"); ok {
				e.InputModality, e.OutputModality = in, out
			}
		}
		out = append(out, e)
	}
	return out, nil
}
