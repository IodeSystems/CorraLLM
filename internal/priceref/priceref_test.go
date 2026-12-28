package priceref

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

const body = `{"data":[
 {"id":"meta/muse-glimmer-1.5","pricing":{"prompt":"0.00000029","completion":"0.0000012","input_cache_read":"0.000000039"}},
 {"id":"anthropic/claude-haiku-5.5","pricing":{"prompt":"0.0000001","completion":"0.0000005"}},
 {"id":"openrouter/auto","pricing":{"prompt":"-1","completion":"-1"}},
 {"id":"x/free:free","pricing":{"prompt":"0","completion":"0"}},
 {"id":"x/unpriced"}]}`

func TestParseKeepsListedPricesOnly(t *testing.T) {
	r, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if g := r["meta/muse-glimmer-1.5"]; g.Prompt != 0.00000029 || g.Completion != 0.0000012 || g.CacheRead != 0.000000039 {
		t.Fatalf("glimmer = %+v", g)
	}
	if _, ok := r["openrouter/auto"]; ok {
		t.Fatal("a router's varying price (-1) is no price")
	}
	if _, ok := r["x/unpriced"]; ok {
		t.Fatal("a row without prices is left out")
	}
	if _, ok := r["x/free:free"]; !ok {
		t.Fatal("a listed zero is a price")
	}
}

func TestLookupNamesTheCatalogueByPrefix(t *testing.T) {
	s := &Store{rates: map[string]Rates{}}
	s.Set(map[string]Rates{"a/b": {Prompt: 1e-6, Completion: 2e-6}, "z/free": {}}, time.Now())
	if r, ok := s.Lookup("openrouter/a/b"); !ok || r.Completion != 2e-6 {
		t.Fatalf("lookup = %+v %v", r, ok)
	}
	for _, typ := range []string{"a/b", "openrouter/", "openrouter/missing", "openrouter/z/free"} {
		if _, ok := s.Lookup(typ); ok {
			t.Errorf("%q should price nothing", typ)
		}
	}
}

func TestRefreshSavesAndLoadRestores(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the catalogue is fetched without a key")
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "prices.json")
	s := &Store{rates: map[string]Rates{}}
	s.Load(path) // nothing saved yet
	changed := 0
	s.OnChange(func() { changed++ })
	if err := s.Refresh(context.Background(), srv.Client(), srv.URL); err != nil {
		t.Fatal(err)
	}
	if changed != 1 || s.Len() != 3 || s.FetchedAt().IsZero() {
		t.Fatalf("changed=%d len=%d", changed, s.Len())
	}
	again := &Store{rates: map[string]Rates{}}
	again.Load(path)
	if _, ok := again.Lookup("openrouter/meta/muse-glimmer-1.5"); !ok || again.FetchedAt().IsZero() {
		t.Fatal("the saved prices did not load")
	}
}
