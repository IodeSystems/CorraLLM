// Package priceref prices a model against a public catalogue's listed rates
// (owner, 2026-12-27).
//
// A cost type named "openrouter/<model id>" (for example
// "openrouter/meta/muse-glimmer-1.5") is not written out in commandCosts: its
// per-token rates come from OpenRouter's public GET /api/v1/models, which needs
// no key and is sent nothing about the caller. A model names one as its `type`
// to be billed at that listed price (a remote API whose rates nobody typed in),
// or as its `costEquivalent` to have the "would have cost" comparison priced at
// it (a local model against the same model hosted elsewhere).
//
// The catalogue is kept on disk and refreshed once a day, so prices are known
// at start and an offline box keeps the last ones. A name the catalogue does
// not list prices nothing, like any unpriced type.
package priceref

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Prefix marks a cost type priced from the OpenRouter catalogue.
const Prefix = "openrouter/"

// CatalogURL is OpenRouter's public model list.
const CatalogURL = "https://openrouter.ai/api/v1/models"

// RefreshEvery is how often the catalogue is fetched again.
const RefreshEvery = 24 * time.Hour

// Rates are a model's listed prices, in dollars per token.
type Rates struct {
	Prompt     float64 `json:"prompt"`
	Completion float64 `json:"completion"`
	CacheRead  float64 `json:"cacheRead"` // 0: unlisted, so a cached token bills as prompt
}

// Store is the catalogue's prices by model id.
type Store struct {
	mu        sync.RWMutex
	rates     map[string]Rates
	fetchedAt time.Time
	path      string
	onChange  []func()
}

// Default is the process's catalogue.
var Default = &Store{rates: map[string]Rates{}}

// ID reports the catalogue model id a cost type names, and whether it names
// one.
func ID(typ string) (string, bool) {
	id, ok := strings.CutPrefix(typ, Prefix)
	return id, ok && id != ""
}

// Lookup returns the listed rates of a cost type named Prefix + id.
func (s *Store) Lookup(typ string) (Rates, bool) {
	id, ok := ID(typ)
	if !ok {
		return Rates{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.rates[id]
	return r, ok && (r.Prompt > 0 || r.Completion > 0)
}

// FetchedAt is when the prices held were fetched (zero: never).
func (s *Store) FetchedAt() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.fetchedAt
}

// Len is how many models the catalogue holds.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.rates)
}

// OnChange registers f to run after new prices are taken in.
func (s *Store) OnChange(f func()) {
	s.mu.Lock()
	s.onChange = append(s.onChange, f)
	s.mu.Unlock()
}

type fileDoc struct {
	FetchedAt time.Time        `json:"fetchedAt"`
	Rates     map[string]Rates `json:"rates"`
}

// Load reads the prices saved at path, and keeps path for later saves. A
// missing or unreadable file leaves the store empty.
func (s *Store) Load(path string) {
	s.mu.Lock()
	s.path = path
	s.mu.Unlock()
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var d fileDoc
	if json.Unmarshal(b, &d) != nil || len(d.Rates) == 0 {
		return
	}
	s.Set(d.Rates, d.FetchedAt)
}

// Set replaces the prices held, as a fetch or a load does, and runs the
// OnChange hooks.
func (s *Store) Set(r map[string]Rates, at time.Time) {
	s.mu.Lock()
	s.rates, s.fetchedAt = r, at
	hooks := append([]func(){}, s.onChange...)
	s.mu.Unlock()
	for _, f := range hooks {
		f()
	}
}

// Refresh fetches the catalogue, takes its prices in and saves them.
func (s *Store) Refresh(ctx context.Context, hc *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("catalogue returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	rates, err := Parse(body)
	if err != nil {
		return err
	}
	if len(rates) == 0 {
		return fmt.Errorf("catalogue lists no priced models")
	}
	now := time.Now()
	s.Set(rates, now)
	s.mu.RLock()
	path := s.path
	s.mu.RUnlock()
	if path != "" {
		if b, err := json.Marshal(fileDoc{FetchedAt: now, Rates: rates}); err == nil {
			tmp := path + ".tmp"
			if os.MkdirAll(filepath.Dir(path), 0o755) == nil && os.WriteFile(tmp, b, 0o644) == nil {
				_ = os.Rename(tmp, path)
			}
		}
	}
	return nil
}

// Run refreshes the catalogue now when the saved prices are older than
// RefreshEvery, then every RefreshEvery, until ctx ends. A failed fetch keeps
// the prices held and tries again in an hour. Nothing is fetched while need
// reports false (no model names a catalogue price); it is asked again hourly.
func (s *Store) Run(ctx context.Context, hc *http.Client, need func() bool) {
	wait := time.Duration(0)
	if at := s.FetchedAt(); !at.IsZero() {
		if age := time.Since(at); age < RefreshEvery {
			wait = RefreshEvery - age
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if need != nil && !need() {
			wait = time.Hour
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, time.Minute)
		err := s.Refresh(fctx, hc, CatalogURL)
		cancel()
		if err != nil {
			slog.Warn("openrouter prices not refreshed; the prices held stay", "err", err, "held", s.Len())
			wait = time.Hour
			continue
		}
		slog.Info("openrouter prices refreshed", "models", s.Len())
		wait = RefreshEvery
	}
}

// Parse reads a /api/v1/models body: per-token prices as OpenRouter lists them
// (decimal strings), keyed by model id. A row without both prices is left out.
func Parse(body []byte) (map[string]Rates, error) {
	var doc struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				Prompt     any `json:"prompt"`
				Completion any `json:"completion"`
				CacheRead  any `json:"input_cache_read"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("parse catalogue: %w", err)
	}
	out := make(map[string]Rates, len(doc.Data))
	for _, m := range doc.Data {
		p, pok := num(m.Pricing.Prompt)
		c, cok := num(m.Pricing.Completion)
		if m.ID == "" || !pok || !cok || p < 0 || c < 0 {
			continue // OpenRouter lists -1 for a router whose price varies
		}
		cr, _ := num(m.Pricing.CacheRead)
		if cr < 0 {
			cr = 0
		}
		out[m.ID] = Rates{Prompt: p, Completion: c, CacheRead: cr}
	}
	return out, nil
}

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

// Named reports the catalogue ids that types names, the prices a config asks
// for.
func Named(types ...string) []string {
	var out []string
	for _, t := range types {
		if id, ok := ID(t); ok {
			out = append(out, id)
		}
	}
	return out
}
