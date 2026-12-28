// Package cost converts a request's resource use into dollars. Everything in
// corrallm's cost model resolves to $: local backends bill energy (token work →
// kWh × costPerKwh), paid backends bill extracted usage × a cost factor, and a
// cold load bills its swap energy. The typed Model is built once from the parsed
// (but otherwise untyped) commandCosts config and is read on every metered
// request.
package cost

import (
	"sort"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/priceref"
)

// Model is the cost model resolved from config: a $/kWh rate plus per-backend-
// type coefficients. It is immutable after NewModel and safe for concurrent use.
type Model struct {
	costPerKwh float64
	byType     map[string]typeCost
}

// typeCost holds the cost coefficients for one backend `type`. A type is treated
// as paid iff it declares a costFactor; otherwise it bills local energy. The
// "WattsPerToken" coefficients are watt-hours per token despite the config name
// — they multiply token counts directly into Wh, matching the plan's arithmetic.
type typeCost struct {
	genWhPerTok  float64 // completion-token generation energy (Wh/token)
	procWhPerTok float64 // prompt-token processing energy (Wh/token)
	costFactor   float64 // paid: $ per token of extracted usage (>0 ⇒ paid type)

	// Per-class paid rates ($/token) for the cached/processed/generated cost
	// split. Each falls back to costFactor when unset (cached → processed rate),
	// so a legacy single-factor config is unchanged.
	genFactor    float64 // paid: $ per generated (completion) token
	procFactor   float64 // paid: $ per processed (uncached prompt) token
	cachedFactor float64 // paid: $ per cached prompt token (cache-read)

	// Audio coefficients (P9c). Audio replies carry no token usage, so audio
	// requests are costed by byte size: a paid type bills audioUSDPerMiB, a local
	// type bills audioWhPerMiB (processing energy → kWh × costPerKwh).
	audioWhPerMiB  float64 // local: processing energy per MiB of audio (Wh/MiB)
	audioUSDPerMiB float64 // paid: $ per MiB of audio (>0 ⇒ paid audio type)

	// Image coefficients (P9h). Same structure as the audio pair — a paid rate,
	// else local energy → kWh × costPerKwh — but the UNIT is one generated
	// image, not a byte. Audio bytes track the work because a second of speech
	// is a fixed number of samples either way; a PNG's size tracks the picture's
	// entropy, not the diffusion that made it, so a flat image and a detailed
	// one at identical steps and resolution would bill an order of magnitude
	// apart for the same GPU-seconds. Per image is what the request asks for
	// (`n`) and what every paid provider charges by.
	imageWhPerImage  float64 // local: generation energy per image (Wh/image)
	imageUSDPerImage float64 // paid: $ per generated image (>0 ⇒ paid image type)

	// ref: the rates are a public catalogue's listed price (priceref), named by
	// a model rather than written in commandCosts. Such a type prices the
	// models that name it and is never the window's default baseline.
	ref bool
}

// NewModel builds the cost model from config. Unknown/missing coefficients are
// zero — an unpriced type simply costs $0, never an error.
// A nil config yields a model that prices nothing — the same answer an unpriced
// type already gets, and the honest one for a Handlers constructed without a
// config. It is a constructor, not a validator: refusing here would only move
// the panic.
func NewModel(c *config.Config) *Model {
	if c == nil {
		return &Model{byType: map[string]typeCost{}}
	}
	m := &Model{costPerKwh: c.CostPerKwh, byType: map[string]typeCost{}}
	for typ, params := range c.CommandCosts {
		tc := typeCost{
			genWhPerTok:    toFloat(params["generateWattsPerToken"]),
			procWhPerTok:   toFloat(params["processWattsPerToken"]),
			audioWhPerMiB:  toFloat(params["audioWhPerMiB"]),
			audioUSDPerMiB: toFloat(params["audioUSDPerMiB"]),

			imageWhPerImage:  toFloat(params["imageWhPerImage"]),
			imageUSDPerImage: toFloat(params["imageUSDPerImage"]),
		}
		// Paid factors are nested under <type>.extract. costFactor is the legacy
		// single rate; the per-class rates enable the cost breakdown.
		if extract, ok := params["extract"].(map[string]any); ok {
			tc.costFactor = toFloat(extract["costFactor"])
			tc.genFactor = toFloat(extract["generateCostFactor"])
			tc.procFactor = toFloat(extract["processCostFactor"])
			tc.cachedFactor = toFloat(extract["cachedCostFactor"])
		}
		m.byType[typ] = tc
	}
	// Types a model names that commandCosts does not write out: a catalogue's
	// listed price (priceref). commandCosts wins for a name it has.
	for _, mod := range c.AllModels() {
		for _, typ := range []string{mod.Type, mod.CostEquivalent} {
			if _, have := m.byType[typ]; have {
				continue
			}
			if r, ok := priceref.Default.Lookup(typ); ok {
				cached := r.CacheRead
				if cached <= 0 {
					cached = r.Prompt
				}
				m.byType[typ] = typeCost{procFactor: r.Prompt, genFactor: r.Completion, cachedFactor: cached, ref: true}
			}
		}
	}
	return m
}

// RequestUSD is the dollar cost of one served request on a backend of the given
// type. Paid types bill extracted usage (prompt+completion tokens) × costFactor;
// local types bill energy: (completion·genWh + prompt·procWh) Wh → kWh ×
// costPerKwh. An unknown/unpriced type costs $0.
func (m *Model) RequestUSD(typ string, promptTokens, completionTokens int) float64 {
	c, p, g := m.RequestUSDByClass(typ, 0, promptTokens, completionTokens)
	return c + p + g
}

// CostPerKwh is the configured electricity rate, $ per kWh. Reporting an energy
// cost without it is reporting a number with no basis: kWh × $/kWh is the whole
// derivation, and a reader who cannot see the rate cannot check the dollars.
func (m *Model) CostPerKwh() float64 { return m.costPerKwh }

// IsPaidType reports whether a backend type bills a provider's per-token rates
// rather than this fleet's electricity. The same predicate RequestUSDByClass
// branches on, exported because the difference is not cosmetic: energy and a
// provider's invoice are different kinds of money, and a total over both is
// neither.
func (m *Model) IsPaidType(typ string) bool { return m.byType[typ].paid() }

// NoCharge reports whether a backend bills NOTHING AT ALL: a remote the
// operator has declared a free tier for, on a type that names no per-token
// rates.
//
// This is a third answer to "what kind of money is this", and it is not
// expressible as a rate. A type with all-zero factors is not "free" — paid()
// reads it as unpriced and RequestUSDByClass then bills it as LOCAL ENERGY, so
// an all-zero declaration produces this box's watt-hour coefficients applied to
// somebody else's hardware, which is the very mistake this predicate exists to
// stop.
//
// WHY `freeTier` IS THE DECLARATION. config.Model.FreeTier already means exactly
// this ("marks a remote backend as a P16 free-tier member … nil for local/paid
// models") and the proxy already reads it as the free/paid boundary — a hard
// 401/402/403 from a FreeTier backend takes it out of rotation, because a free
// tier answering "payment required" has stopped being one. A second,
// cost-shaped field answering the same question is how two answers drift apart.
// It is also the right GRANULARITY: a provider serves free and paid models at
// once, so "this provider is free" would mis-bill the paid ones, which is the
// bug rather than the fix.
//
// The paid test comes first and is not a formality. A `freeTier` block may carry
// a `usd` spend cap (config.FreeTier.Limits), so the block alone cannot assert
// $0; what asserts it is the block PLUS a type that names no rate. A backend
// whose type does name rates is paid, whatever else is declared about it.
func (m *Model) NoCharge(b config.Model) bool {
	return b.FreeTier != nil && b.Remote() && !m.IsPaidModel(b)
}

// IsPaidModel reports a backend that bills per token: its own price, or a paid
// type. A price of all zeros is still a price (a free catalogue row): $0, said
// by the provider, not an energy estimate.
func (m *Model) IsPaidModel(b config.Model) bool {
	return b.Price != nil || m.IsPaidType(b.Type)
}

// ModelUSDByClass is RequestUSDByClass for one backend: its own price when it
// has one, else its type's.
func (m *Model) ModelUSDByClass(b config.Model, cached, processed, generated int) (cachedUSD, processedUSD, generatedUSD float64) {
	if p := b.Price; p != nil {
		cr := p.CachedPerM
		if cr == 0 {
			cr = p.InputPerM
		}
		return float64(cached) * cr / 1e6, float64(processed) * p.InputPerM / 1e6, float64(generated) * p.OutputPerM / 1e6
	}
	return m.RequestUSDByClass(b.Type, cached, processed, generated)
}

// PaidTypes lists the configured types that bill per token, sorted cheapest
// first by generated-token rate. The order is the whole point: it is what a
// "would have cost" comparison defaults to, and defaulting to the cheapest
// alternative makes the claimed saving a floor rather than a flattering pick.
func (m *Model) PaidTypes() []string {
	out := make([]string, 0, len(m.byType))
	for typ, tc := range m.byType {
		if tc.paid() && !tc.ref {
			out = append(out, typ)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		gi, gj := m.byType[out[i]].generateRate(), m.byType[out[j]].generateRate()
		if gi != gj {
			return gi < gj
		}
		return out[i] < out[j]
	})
	return out
}

// paid reports whether this type declares any per-token rate. A type is paid iff
// it names one; otherwise it bills local energy.
func (c typeCost) paid() bool {
	return c.costFactor > 0 || c.genFactor > 0 || c.procFactor > 0 || c.cachedFactor > 0
}

// generateRate is the $/token charged for a generated token, after the
// costFactor fallback — the class that dominates a chat bill.
func (c typeCost) generateRate() float64 {
	if c.genFactor > 0 {
		return c.genFactor
	}
	return c.costFactor
}

// RequestUSDByClass splits one text request's cost into (cached, processed,
// generated) dollars. Paid types bill each class at its per-token rate (per-class
// rates fall back to costFactor; cached falls back to the processed rate). Local
// types bill energy: processed prompt and generated completion tokens at their
// Wh/token → kWh × costPerKwh; cached prompt tokens are ~free (served from the KV
// cache, no recompute). An unpriced type costs $0.
func (m *Model) RequestUSDByClass(typ string, cached, processed, generated int) (cachedUSD, processedUSD, generatedUSD float64) {
	tc := m.byType[typ]
	if tc.paid() {
		pf := tc.procFactor
		if pf == 0 {
			pf = tc.costFactor
		}
		gf := tc.genFactor
		if gf == 0 {
			gf = tc.costFactor
		}
		cf := tc.cachedFactor
		if cf == 0 {
			cf = pf // cached defaults to the processed-input rate until a cache rate is set
		}
		return float64(cached) * cf, float64(processed) * pf, float64(generated) * gf
	}
	processedUSD = float64(processed) * tc.procWhPerTok / 1000 * m.costPerKwh
	generatedUSD = float64(generated) * tc.genWhPerTok / 1000 * m.costPerKwh
	return 0, processedUSD, generatedUSD
}

// AudioRequestUSD is the dollar cost of one audio request (STT/TTS) on a backend
// of the given type, costed by byte size (P9c, file-bytes basis — audio replies
// carry no token usage). A paid type bills audioUSDPerMiB; a local type bills the
// processing energy audioWhPerMiB → kWh × costPerKwh. An unpriced type costs $0.
func (m *Model) AudioRequestUSD(typ string, bytes int) float64 {
	tc := m.byType[typ]
	mib := float64(bytes) / (1 << 20)
	if tc.audioUSDPerMiB > 0 {
		return mib * tc.audioUSDPerMiB
	}
	return mib * tc.audioWhPerMiB / 1000 * m.costPerKwh
}

// IsAudioType reports whether a backend type is an audio type — i.e. it declares
// audio cost coefficients (P9d modality inference). A model is "audio" iff any of
// its backends use such a type; the catalog/UI flag it from this.
func (m *Model) IsAudioType(typ string) bool {
	tc := m.byType[typ]
	return tc.audioWhPerMiB > 0 || tc.audioUSDPerMiB > 0
}

// ImageRequestUSD is the dollar cost of one image-generation request on a
// backend of the given type, costed per generated image (P9h — an image reply
// carries no token usage and its byte size measures the picture rather than the
// work). A paid type bills imageUSDPerImage; a local type bills the generation
// energy imageWhPerImage → kWh × costPerKwh. An unpriced type costs $0.
func (m *Model) ImageRequestUSD(typ string, images int) float64 {
	if images <= 0 {
		return 0
	}
	tc := m.byType[typ]
	n := float64(images)
	if tc.imageUSDPerImage > 0 {
		return n * tc.imageUSDPerImage
	}
	return n * tc.imageWhPerImage / 1000 * m.costPerKwh
}

// No IsImageType mirroring IsAudioType, deliberately. IsAudioType exists to
// DEFAULT an undeclared model's input modality to "audio", and the equivalent
// default for an image generator is wrong: a text-to-image model's input is
// text. What a model returns is answered by config.TypeIO, which reads the
// type name; adding a second, cost-shaped answer to the same question is how
// the two drift apart.

// SwapUSD is the dollar cost of one cold load: load energy (loadSeconds ×
// loadWatts → Wh) → kWh × costPerKwh. With no loadWatts configured it is $0 —
// the load's latency still feeds scheduling; only its energy is unpriced.
func (m *Model) SwapUSD(loadSeconds, loadWatts float64) float64 {
	wh := loadSeconds * loadWatts / 3600 // watt-seconds → Wh
	return wh / 1000 * m.costPerKwh
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}
