package cost

import (
	"math"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/priceref"
)

func model() *Model {
	return NewModel(&config.Config{
		CostPerKwh: 0.14,
		CommandCosts: map[string]map[string]any{
			"local": {
				"generateWattsPerToken": 0.9,
				"processWattsPerToken":  0.3,
			},
			"claude": {
				"extract": map[string]any{"costFactor": 0.8},
			},
		},
	})
}

func approx(t *testing.T, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestLocalEnergyUSD(t *testing.T) {
	// (500·0.9 + 1000·0.3) = 750 Wh = 0.75 kWh × $0.14 = $0.105.
	approx(t, model().RequestUSD("local", 1000, 500), 0.105)
}

func TestPaidExtractionUSD(t *testing.T) {
	// (1000 + 500) tokens × 0.8 = 1200.
	approx(t, model().RequestUSD("claude", 1000, 500), 1200)
}

func TestUnknownTypeIsFree(t *testing.T) {
	approx(t, model().RequestUSD("mystery", 1000, 500), 0)
}

func TestSwapUSD(t *testing.T) {
	// 18s × 300W = 5400 Ws = 1.5 Wh = 0.0015 kWh × $0.14 = $0.00021.
	approx(t, model().SwapUSD(18, 300), 0.00021)
}

func TestSwapWithoutWattsIsFree(t *testing.T) {
	approx(t, model().SwapUSD(18, 0), 0)
}

func TestIntCoefficientsParse(t *testing.T) {
	// YAML may decode whole numbers as int when the target is `any`.
	m := NewModel(&config.Config{
		CostPerKwh: 1,
		CommandCosts: map[string]map[string]any{
			"local": {"generateWattsPerToken": 1000, "processWattsPerToken": 0},
		},
	})
	// 1 token · 1000 Wh = 1 kWh × $1 = $1.
	approx(t, m.RequestUSD("local", 0, 1), 1)
}

// TestAudioRequestUSD: audio is costed by byte size (P9c). A local type bills
// processing energy (audioWhPerMiB → kWh × costPerKwh); a paid type bills
// audioUSDPerMiB directly; an unpriced type is $0.
func TestAudioRequestUSD(t *testing.T) {
	m := NewModel(&config.Config{
		CostPerKwh: 0.14,
		CommandCosts: map[string]map[string]any{
			"stt":     {"audioWhPerMiB": 10},    // local energy basis
			"stt-api": {"audioUSDPerMiB": 0.05}, // paid $ basis
		},
	})
	const mib = 1 << 20
	// Local: 2 MiB · 10 Wh/MiB = 20 Wh = 0.02 kWh × $0.14 = $0.0028.
	approx(t, m.AudioRequestUSD("stt", 2*mib), 0.0028)
	// Paid: 3 MiB · $0.05 = $0.15.
	approx(t, m.AudioRequestUSD("stt-api", 3*mib), 0.15)
	// Unpriced type → $0.
	approx(t, m.AudioRequestUSD("local", 5*mib), 0)
	// Zero bytes → $0.
	approx(t, m.AudioRequestUSD("stt", 0), 0)
}

func TestAModelsOwnPriceBeatsItsType(t *testing.T) {
	m := NewModel(&config.Config{CommandCosts: map[string]map[string]any{
		"paid": {"extract": map[string]any{"costFactor": 1.0}},
	}})
	b := config.Model{Type: "paid", Price: &config.Price{InputPerM: 2, OutputPerM: 8}}
	c, p, g := m.ModelUSDByClass(b, 1_000_000, 1_000_000, 1_000_000)
	if c != 2 || p != 2 || g != 8 {
		t.Errorf("cached/processed/generated = %v/%v/%v, want 2/2/8 (cached falls back to input)", c, p, g)
	}
	if !m.IsPaidModel(config.Model{Type: "unpriced", Price: &config.Price{}}) {
		t.Error("a $0 price is a price, not an energy estimate")
	}
	if c, p, g := m.ModelUSDByClass(config.Model{Type: "paid"}, 1, 1, 1); c != 1 || p != 1 || g != 1 {
		t.Errorf("no price: want the type's rates, got %v/%v/%v", c, p, g)
	}
}

// A model may name a catalogue's listed price as its type (its bill) or its
// costEquivalent (its "would have cost"); the rates come from priceref, and
// such a type is never the window's default baseline.
func TestCatalogueTypesPriceTheModelsThatNameThem(t *testing.T) {
	prev := priceref.Default
	t.Cleanup(func() { priceref.Default = prev })
	priceref.Default = &priceref.Store{}
	priceref.Default.Set(map[string]priceref.Rates{
		"meta/muse-glimmer-1.5":      {Prompt: 0.29e-6, Completion: 1.2e-6, CacheRead: 0.039e-6},
		"anthropic/claude-haiku-5.5": {Prompt: 0.1e-6, Completion: 0.5e-6},
	}, time.Now())
	m := NewModel(&config.Config{
		CostPerKwh: 0.14,
		CommandCosts: map[string]map[string]any{
			"local":  {"generateWattsPerToken": 0.00015},
			"sonnet": {"extract": map[string]any{"processCostFactor": 2e-6, "generateCostFactor": 1e-5}},
		},
		Models: map[string]config.Model{
			"glimmer": {Type: "local", CostEquivalent: "openrouter/meta/muse-glimmer-1.5"},
			"haiku":   {Type: "openrouter/anthropic/claude-haiku-5.5"},
			"gone":    {Type: "openrouter/not/listed"},
		},
	})
	c, p, g := m.RequestUSDByClass("openrouter/meta/muse-glimmer-1.5", 1e6, 1e6, 1e6)
	approx(t, c, 0.039)
	approx(t, p, 0.29)
	approx(t, g, 1.2)
	// No listed cache-read price: a cached token bills as prompt.
	c, _, _ = m.RequestUSDByClass("openrouter/anthropic/claude-haiku-5.5", 1e6, 0, 0)
	approx(t, c, 0.1)
	if !m.IsPaidType("openrouter/anthropic/claude-haiku-5.5") || m.IsPaidType("openrouter/not/listed") {
		t.Fatal("paid types")
	}
	if got := m.PaidTypes(); len(got) != 1 || got[0] != "sonnet" {
		t.Fatalf("default baselines = %v, want only the configured sonnet", got)
	}
}
