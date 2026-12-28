package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	shim "github.com/iodesystems/openai-claude-api-shim"
	"gopkg.in/yaml.v3"

	"github.com/iodesystems/corrallm/internal/host"
)

// Config is the corrallm domain config (the YAML file). It is the scheduler's
// declarative source of truth: served models → ordered backends, server
// capacity, priority groups, and the cost model. P0 parses and validates the
// shape; later phases give each section behavior.
//
// The schema mirrors ~/doc/plan/corrallm.md §3. Sections not yet consumed are
// still parsed so configs are forward-compatible and round-trippable.
// ClaudePrice is a model's rates in USD per million tokens. Long, when set,
// replaces them for a request whose prompt is over LongOver tokens.
type ClaudePrice struct {
	Input    float64      `yaml:"input"`
	Write5m  float64      `yaml:"write5m"`
	Write1h  float64      `yaml:"write1h"`
	Read     float64      `yaml:"read"`
	Output   float64      `yaml:"output"`
	Long     *ClaudePrice `yaml:"long,omitempty"`
	LongOver int          `yaml:"longOver,omitempty"`
}

func (p ClaudePrice) shim() shim.Price {
	out := shim.Price{Input: p.Input, Write5m: p.Write5m, Write1h: p.Write1h, Read: p.Read, Output: p.Output, LongOver: p.LongOver}
	if p.Long != nil {
		long := p.Long.shim()
		out.Long = &long
	}
	return out
}

// ClaudePrices maps a model id, or a prefix of one, to its rates.
type ClaudePrices map[string]ClaudePrice

// Shim is the table in the shim's form, nil when there is none.
func (c ClaudePrices) Shim() shim.Prices {
	if len(c) == 0 {
		return nil
	}
	out := make(shim.Prices, len(c))
	for name, p := range c {
		out[name] = p.shim()
	}
	return out
}

// LoopDetection is agentkit's loopdetector, installed on the proxy. Zero values
// take its defaults.
type LoopDetection struct {
	// Off exempts a model from the top-level setting.
	Off bool `yaml:"off,omitempty"`
	// Tolerance is the loop count at which a stream is cut. 0 is the default of
	// 3; negative only counts, for the metrics, and never cuts.
	Tolerance  int     `yaml:"tolerance,omitempty"`
	Window     int     `yaml:"window,omitempty"`
	MinShare   float64 `yaml:"minShare,omitempty"`
	Similarity float64 `yaml:"similarity,omitempty"`
	ToolWindow int     `yaml:"toolWindow,omitempty"`
	// ToolTolerance is Tolerance for repeated tool calls. 0 is Tolerance;
	// negative counts them and never cuts.
	ToolTolerance int `yaml:"toolTolerance,omitempty"`
	// SampleBytes caps the first and last repeat in the loop object (default 200).
	SampleBytes int `yaml:"sampleBytes,omitempty"`
}

// LoopDetectionFor returns what applies to a model, nil when nothing does.
func (c *Config) LoopDetectionFor(m Model) *LoopDetection {
	l := m.LoopDetection
	if l == nil {
		l = c.LoopDetection
	}
	if l == nil || l.Off {
		return nil
	}
	return l
}

type Config struct {
	// Include names further config files to merge into this one, relative to
	// THIS file's directory. Earlier entries load first; a later file's entry
	// wins a collision, and the including file wins over everything it includes
	// — the operator's own file is always the last word.
	//
	// This exists so corrallm can WRITE config without touching a file a human
	// owns. corrallm.yaml is dense with hard-won commentary; round-tripping it
	// through a YAML marshaller would silently delete all of it. A generated
	// file included from here is machine-owned end to end, and the hand-written
	// file stays hand-written.
	//
	// One level only: an included file may not itself include. Nesting buys
	// nothing here and costs a cycle detector plus an ordering rule nobody can
	// hold in their head.
	Include []string `yaml:"include,omitempty"`

	// CostPerKwh converts local energy → $ (cost model, P6).
	CostPerKwh float64 `yaml:"costPerKwh,omitempty"`

	// CostBaseline names the `commandCosts` type the dashboard's "would have
	// cost" comparison prices local traffic against — the answer to "what is
	// running this myself worth". It must be a type that declares per-token
	// rates; a local, energy-priced type would compare electricity to
	// electricity and report a saving of nothing.
	//
	// It is a CONFIG KEY rather than a constant because the honest baseline is
	// the provider the operator would otherwise have used, and nothing in the
	// code knows that. Unset, it falls back to the cheapest configured paid type
	// by generated-token rate (cost.Model.PaidTypes) — a floor rather than a
	// flattering pick, and the UI names whichever type it landed on, because an
	// unattributed "would have cost $X" says nothing.
	CostBaseline string `yaml:"costBaseline,omitempty"`

	// Thermal is the retired room-heat block. It is parsed only so a stored
	// config that still has it loads; Finalize warns once and drops it.
	Thermal any `yaml:"thermal,omitempty"`

	// Power replaces the per-token watt-hour coefficients with MEASURED power,
	// read from Prometheus. Unset, energy stays the coefficient estimate.
	Power *Power `yaml:"power,omitempty"`

	// Limits budget the WHOLE box, whatever the caller or backend. The
	// blast-radius guard: "this machine never spends more than $50/day
	// regardless of what is misconfigured below". Every narrower scope can be
	// got wrong — a template that multiplies, a provider added without a cap —
	// and this is the one that cannot be routed around.
	Limits LimitSet `yaml:"limits,omitempty"`

	// CommandCosts maps a backend `type` to its cost parameters.
	CommandCosts map[string]map[string]any `yaml:"commandCosts,omitempty"`

	// Servers declares host capacity as a vector over named memory pools.
	Servers map[string]Server `yaml:"servers,omitempty"`

	// Convert is the GLOBAL default for attachment ingestion (PDFs in chat). A
	// model's own Convert block overrides it field-by-field. Empty = built-in
	// defaults (extract text).
	Convert ConvertConfig `yaml:"convert,omitempty"`

	// Extensions are integrations that serve SEVERAL model names from ONE
	// process. oidio is the motivating case: it provides stt, diarized stt, tts
	// and realtime-stt on a single port.
	//
	// Modelling those as four independent models was wrong in a way that only
	// showed up under failure. Three of them were pure proxies at the fourth's
	// port, so they had no lifecycle of their own: kill the process and the
	// three aliases returned 502 forever, because a proxy has no cmd and cannot
	// spawn the thing it depends on. Only the one privileged member could
	// revive it. They also each carried separate residency accounting for
	// memory that is allocated exactly once.
	//
	// An extension makes the sharing explicit: one cmd, one process, one
	// reservation, and every model it provides loads and unloads with it.
	Extensions map[string]Extension `yaml:"extensions,omitempty"`

	// Models maps a served model name → exactly one serving path (a spawned cmd
	// or a proxy target) + residency policy. Fallback across models is a lane.
	Models map[string]Model `yaml:"models,omitempty"`

	// Lanes are named, ordered fallback lists over model names. Requesting a
	// lane name allows substitution across its members (walked best-quality
	// first, gated by the caller group's acceptDegrade/qualityFloor); requesting
	// a model name pins exactly that model.
	Lanes map[string]Lane `yaml:"lanes,omitempty"`

	// PriorityGroups bundle scheduling policy; a key maps to exactly one group.
	PriorityGroups map[string]PriorityGroup `yaml:"priorityGroups,omitempty"`

	// Keys maps a caller identity → what that identity may do. Written either as
	// a bare group name or as a policy naming a default group plus the groups
	// the key may escalate into; see KeyPolicy.
	Keys map[string]KeyPolicy `yaml:"keys,omitempty"`

	// UnknownKeys is the policy for callers this config has never heard of.
	//
	// It was implicit and therefore unstateable: an unrecognized key silently
	// resolved to "default", which is a POLICY (accept anyone at weight 1)
	// wearing the clothes of a fallback. Writing it down makes it reviewable,
	// and makes "should a stranger be served at all" a question the operator
	// answers rather than one the code answers by omission.
	UnknownKeys UnknownKeyPolicy `yaml:"unknownKeys,omitempty"`

	// Guardrails are the named checks a key can hold its requests to (P67);
	// see Guardrail. A key lists the ones it uses in its own `guardrails`.
	Guardrails map[string]Guardrail `yaml:"guardrails,omitempty"`

	// ClaudePrices override the shim's built-in Claude prices, by model id or
	// prefix. Anthropic reports tokens and no money, so a cost for Claude is an
	// estimate either way and is marked as one. corrallm's own, not shared with
	// dun's: either may be installed without the other.
	ClaudePrices ClaudePrices `yaml:"claudePrices,omitempty"`

	// LoopDetection watches streamed chat replies for loops (loopwatch.go). Nil
	// is off. See LoopDetection.
	LoopDetection *LoopDetection `yaml:"loopDetection,omitempty"`

	// Scheduler holds global admission knobs (queue bounds).
	Scheduler SchedulerConfig `yaml:"scheduler,omitempty"`

	// Residency holds global knobs for how long backends stay loaded.
	Residency ResidencyConfig `yaml:"residency,omitempty"`

	// Providers are top-level providers whose models own their own process —
	// `local` above all. See localprovider.go. Their models are folded into
	// Models under prefixed served names at load, so nothing downstream needs a
	// second registry.
	Providers map[string]LocalProvider `yaml:"providers,omitempty"`

	// Tools are the PROGRAMS that run the models — llama.cpp, ninfer —
	// tracked per host with their versions, and buildable on demand. See
	// tools.go. Nothing requires them: a model's cmd may go on naming an
	// absolute path forever, and every existing one does.
	Tools map[string]Tool `yaml:"tools,omitempty"`

	// Auth adds dashboard sign-in methods beside the admin token. See authcfg.go.
	Auth *Auth `yaml:"auth,omitempty"`

	// AccessRequests says who may file an access request. See accessreq.go.
	AccessRequests *AccessRequests `yaml:"accessRequests,omitempty"`

	// discovered holds models contributed at runtime by a provider's `discover`
	// block, keyed by served name. Guarded because the refresh loop writes it
	// while requests read it. Never populated by Load — the file is the static
	// truth, this is the live addition to it.
	mu         sync.RWMutex
	discovered map[string]Model
	// discoveredBy records WHICH credentials saw each discovered model.
	//
	// Two accounts of one provider do not see the same catalogue — OpenRouter's
	// /v1/models differs by key (free tier vs paid vs BYOK) — so a union would
	// offer a model on a credential that cannot serve it, and every request
	// routed there would 404. model → set of credential names.
	discoveredBy map[string]map[string]bool
	// selections are the models an operator chose off a provider's directory,
	// with where they put them. See selection.go for why they share the
	// discovered overlay rather than living beside it.
	selections []Selection
	// fetched is what each refresh last contributed, keyed by CONTRIBUTOR.
	//
	// Kept SEPARATELY from `discovered` because `discovered` is a derived union
	// of this and the selections, and a union cannot be un-merged: without the
	// inputs there was no way to withdraw one contributor without also
	// withdrawing the other's.
	//
	// The key is opaque on purpose — a virtual extension pulling from three
	// providers is three contributors, and two virtuals may legitimately pull
	// the same source. The credential rides alongside rather than being parsed
	// back out of the key.
	fetched map[string]contribution
	// bare indexes UNPREFIXED model ids to the providers claiming them, so a
	// request for `Qwen3.8-27B` can still find `local-Qwen3.8-27B`. Built at
	// load; read-only afterwards, hence no lock.
	bare map[string][]bareClaim
	// virtualMembers records which served names each virtual extension is
	// currently contributing, so a lane fed by one can be resolved without
	// re-deriving the filter against models that no longer carry its inputs.
	virtualMembers map[string][]string
}

// contribution is one refresh's output from one contributor.
type contribution struct {
	credential string
	models     map[string]Model
}

// SetDiscovered replaces the models contributed by one provider. Replacing
// wholesale (rather than merging) is what lets a model that has churned OUT of
// the provider's free set disappear on the next pass.
//
// Equivalent to SetDiscoveredFor with the provider's implicit single credential.
func (c *Config) SetDiscovered(provider string, models map[string]Model) {
	c.SetDiscoveredFor(provider, DefaultCredentialName, models)
}

// SetDiscoveredFor replaces what ONE CREDENTIAL of a provider contributes.
//
// Per credential rather than per provider because the catalogues genuinely
// differ: a free-tier key and a paid key of the same account see different
// model lists. Recording the union would offer a model on a credential that
// cannot serve it, and the walk would route there and 404 — a failure that
// looks like the provider being flaky rather than a config error.
//
// A model several credentials can serve keeps ONE served name, backed by
// several candidates; expandCredentials emits only the ones that saw it.
func (c *Config) SetDiscoveredFor(provider, credential string, models map[string]Model) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setFetchedLocked("provider\x00"+provider+"\x00"+credential, credential, models)
}

// SetVirtualModels records what one virtual extension drew from one source
// provider on one of that source's credentials.
//
// Keyed by all three because they vary independently: a virtual spanning three
// providers is three contributions, each credential of a source sees a
// different catalogue, and two virtuals may legitimately draw on the same
// source without either erasing the other.
func (c *Config) SetVirtualModels(virtual, source, credential string, models map[string]Model) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setFetchedLocked("virtual\x00"+virtual+"\x00"+source+"\x00"+credential, credential, models)
	// Recorded per virtual so a lane it feeds can list its members without
	// re-deriving the filter — Model keeps no context length or free flag, so
	// the predicate is not reconstructible after the fact.
	names := map[string]bool{}
	for key, con := range c.fetched {
		if !strings.HasPrefix(key, "virtual\x00"+virtual+"\x00") {
			continue
		}
		for name := range con.models {
			names[name] = true
		}
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	if c.virtualMembers == nil {
		c.virtualMembers = map[string][]string{}
	}
	c.virtualMembers[virtual] = out
}

func (c *Config) setFetchedLocked(key, credential string, models map[string]Model) {
	if c.fetched == nil {
		c.fetched = map[string]contribution{}
	}
	c.fetched[key] = contribution{credential: credential, models: models}
	c.rebuildDiscoveredLocked()
}

// rebuildDiscoveredLocked recomputes the runtime overlay from its two inputs:
// what refreshes fetched, and what the operator selected.
//
// A full rebuild rather than an incremental patch, because `discovered` is a
// UNION and a union cannot be un-merged. Withdrawing one contributor
// incrementally means knowing which of them put each entry there, and getting
// that bookkeeping subtly wrong is invisible — it looks like a model that
// stayed a bit too long, or vanished a bit too early. Recomputing is a few
// hundred map writes on a path that runs at refresh interval, and it is
// obviously correct.
//
// Requires c.mu held for writing.
func (c *Config) rebuildDiscoveredLocked() {
	c.discovered = make(map[string]Model, len(c.discovered))
	c.discoveredBy = make(map[string]map[string]bool, len(c.discoveredBy))
	for _, con := range c.fetched {
		credential := con.credential
		for name, m := range con.models {
			// A declared model always wins: discovery must never silently
			// redefine something the operator wrote down.
			if _, static := c.Models[name]; static {
				continue
			}
			c.discovered[name] = m
			if c.discoveredBy[name] == nil {
				c.discoveredBy[name] = map[string]bool{}
			}
			c.discoveredBy[name][credential] = true
		}
	}
	// Selections go on top: a chosen model outranks the same name arriving from
	// a filter, because the operator named an exact upstream id and the filter
	// only matched a pattern.
	c.applySelectionsLocked()
}

// DiscoveredServableBy reports whether a discovered model is reachable with the
// named credential.
func (c *Config) DiscoveredServableBy(model, credential string) bool {
	return c.discoveredServableBy(model, credential)
}

// discoveredServableBy reports whether a discovered model is reachable with the
// named credential. A model that is not discovered at all (declared, or a glob
// template) is unconstrained — this only narrows what discovery contributed.
func (c *Config) discoveredServableBy(model, credential string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	by, ok := c.discoveredBy[model]
	if !ok {
		return true
	}
	return by[credential]
}

// Discovered returns a copy of the runtime-contributed models.
func (c *Config) Discovered() map[string]Model {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]Model, len(c.discovered))
	for k, v := range c.discovered {
		out[k] = v
	}
	return out
}

// AllModels is the served registry: everything declared in the file plus
// whatever discovery has contributed. Use this anywhere the full catalog is
// meant (listings, capability views); c.Models alone omits discovered models.
//
// SERVED is the operative word, so a disabled model is not in it. Unlike a
// pause — which keeps its model listed, in state "paused", because it is
// coming back and hiding it would make it look deleted — a disabled model is
// not part of the setup, and advertising it in /v1/models would hand a client
// a name that answers 404 on the next call. Config.Models is still the whole
// document, for the editor and anything else that must see what is written
// down.
func (c *Config) AllModels() map[string]Model {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]Model, len(c.Models)+len(c.discovered))
	for k, v := range c.Models {
		if v.Disabled {
			continue
		}
		out[k] = v
	}
	for k, v := range c.discovered {
		if v.Disabled {
			continue
		}
		// Against c.Models, not against `out`: a disabled declared model is no
		// longer in `out`, and testing there would let discovery's copy of the
		// same name take its place — resurrecting precisely what was disabled.
		if _, static := c.Models[k]; !static {
			out[k] = v
		}
	}
	return out
}

// SchedulerConfig bounds queueing so saturated callers get a fast, informative
// 429 to shape against instead of a long blocking wait (the llama-swap fork's
// maxWait / maxQueueDepth contract). Zero values keep the prior behavior:
// MaxWait 0 → bounded only by the request context; MaxQueueDepth 0 → unbounded.
type SchedulerConfig struct {
	// MaxWait bounds how long a caller may sit in the queue before being handed
	// a 429 with a real Retry-After.
	//
	// It is not only a fairness knob: it is what makes "queued" distinguishable
	// from "hung" to a CLIENT. In-queue time inside an accepted request is
	// invisible from outside — it just looks like a slow response — so without
	// a bound, silence has no ceiling and no caller-side stall detection can
	// work. llm-bench's stall guard is derived from this value
	// (TestStallTimeoutClearsTheQueueBound); raising it without raising that
	// makes the bench kill healthy queued requests.
	MaxWait       string `yaml:"maxWait,omitempty"`       // e.g. "15s": queue wait before a 429
	MaxQueueDepth int    `yaml:"maxQueueDepth,omitempty"` // reject once this many already wait on a backend

	// StreamCommitAfter is how long a stream:true chat/completions request may
	// wait (queue or cold load) before corrallm commits to 200 with SSE
	// headers and starts sending keep-alive comments. Box-wide only; read
	// from the top-level scheduler block. Empty = DefaultStreamCommitAfter;
	// "off" or "0" disables the keep-alive. A refusal before this point keeps
	// its normal status code; after it, a failure is one SSE error event.
	StreamCommitAfter string `yaml:"streamCommitAfter,omitempty"`
	// StreamKeepAliveEvery is the interval between SSE comments after the
	// commit. Empty = DefaultStreamKeepAliveEvery.
	StreamKeepAliveEvery string `yaml:"streamKeepAliveEvery,omitempty"`
}

// Defaults for the streaming keep-alive (owner design, 2026-11-20).
const (
	DefaultStreamCommitAfter    = 30 * time.Second
	DefaultStreamKeepAliveEvery = 30 * time.Second
)

// StreamKeepAlive resolves the keep-alive threshold and interval. A zero
// threshold means the keep-alive is off.
func (s SchedulerConfig) StreamKeepAlive() (after, every time.Duration) {
	after, every = DefaultStreamCommitAfter, DefaultStreamKeepAliveEvery
	switch v := strings.TrimSpace(s.StreamCommitAfter); v {
	case "":
	case "off", "0":
		after = 0
	default:
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			after = d
		}
	}
	if d, err := time.ParseDuration(strings.TrimSpace(s.StreamKeepAliveEvery)); err == nil && d > 0 {
		every = d
	}
	return after, every
}

// ResidencyConfig is the box-wide policy for loaded backends.
type ResidencyConfig struct {
	// NonECCMaxAge is the longest a spawned backend may keep its weights
	// loaded on memory without ECC before it is reloaded, as a Go duration.
	// Empty means DefaultNonECCMaxAge; "0" turns the refresh off.
	//
	// Memory without ECC can flip a bit, and a flip in loaded weights stays
	// until the model reloads. A reload reads the weights from disk again
	// (the page cache is dropped first), so the age bounds how long a flip can
	// serve. See proc's non-ECC refresh.
	NonECCMaxAge string `yaml:"nonEccMaxAge,omitempty"`
}

// DefaultNonECCMaxAge is NonECCMaxAge when unset (owner rule, 2026-10-21).
const DefaultNonECCMaxAge = 48 * time.Hour

// NonECCMaxAgeDuration resolves NonECCMaxAge: the default when empty, 0 when
// off. Validate rejects anything that does not parse, so an error here is
// treated as the default by callers that run after validation.
func (r ResidencyConfig) NonECCMaxAgeDuration() (time.Duration, error) {
	v := strings.TrimSpace(r.NonECCMaxAge)
	if v == "" {
		return DefaultNonECCMaxAge, nil
	}
	if v == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return DefaultNonECCMaxAge, fmt.Errorf("residency.nonEccMaxAge %q: %w", v, err)
	}
	if d < 0 {
		return DefaultNonECCMaxAge, fmt.Errorf("residency.nonEccMaxAge %q is negative (use 0 to turn the refresh off)", v)
	}
	return d, nil
}

// Extension is an integration corrallm hosts. The concept is deliberately OPEN:
// today an extension is a process that contributes models (`provides`), but the
// shape is meant to grow — a request/response listener or transformer, for
// instance, would be another capability declared on the same block rather than a
// parallel concept. Keep additions as new optional capability fields; do not
// narrow the type's meaning to "a process that serves models".
//
// It carries exactly the fields that describe a local lifecycle; everything
// per-model (type, quality, maxConcurrent, modalities) stays on the models it
// provides.
//
// RAMUsage is the whole extension's footprint, counted ONCE no matter how many
// of its models are in play — which is the honest accounting, since they are the
// same resident bytes.
type Extension struct {
	Cmd        string            `yaml:"cmd,omitempty"`
	Server     string            `yaml:"server,omitempty"`
	RAMUsage   map[string]string `yaml:"ramUsage,omitempty"`
	Swap       *Swap             `yaml:"swap,omitempty"`
	Proxy      yaml.Node         `yaml:"proxy,omitempty"` // the port every provided model forwards to
	Persistent bool              `yaml:"persistent,omitempty"`
	Sticky     *Sticky           `yaml:"sticky,omitempty"`

	// Notes is free-text kept ABOUT this entry, carried in config and shown in
	// the UI beside it. See Model.Notes.
	Notes string `yaml:"notes,omitempty"`

	// Virtual makes this extension satisfy the PROVIDER contract as well as
	// grouping providers: its catalogue is the union of its members', narrowed
	// by a filter, reached with whichever member's key serves the model. See
	// virtual.go — `free` is the case it exists for.
	Virtual *Virtual `yaml:"virtual,omitempty"`

	// Providers lets ONE extension span several upstreams, each with its own
	// endpoint and credentials. The free-tier aggregator is the motivating case:
	// "free" is a single integration, but Groq, Cerebras and OpenRouter are three
	// hosts with three keys, so they cannot share a proxy target.
	//
	// Served names are "<provider>-<key>", so the provider — not the extension —
	// is the prefix. Mutually exclusive with the extension-level proxy/provides
	// pair, which is the shorthand for the common single-provider case (oidio,
	// claude) and behaves exactly as if the extension declared one provider named
	// after itself.
	Providers map[string]Provider `yaml:"providers,omitempty"`

	// Provides declares the models this extension serves. The KEY is the id the
	// backend knows the model by; the SERVED name is "<extension>-<key>", so
	// oidio's `stt-diarize` is served as `oidio-stt-diarize` and the upstream
	// rewrite is implied rather than repeated.
	//
	// The models are created here because the extension is what creates them —
	// declaring them separately in `models:` and pointing each back at the
	// extension duplicated the relationship in both directions and let the two
	// disagree.
	//
	// Values carry only per-model fields (type, quality, maxConcurrent,
	// modalities …). Lifecycle belongs to the extension.
	Provides map[string]Model `yaml:"provides,omitempty"`

	// Routes are /v1 path prefixes this extension serves as an API of its own
	// (P78: /v1/files, /v1/uploads, /v1/reconstructions). corrallm streams each
	// request under a prefix to the extension's proxy port, authenticated by
	// the caller's key and scoped by X-Corrallm-Owner; it does not admit,
	// schedule or cost them. One extension per prefix; a prefix may not
	// shadow a built-in route. See proxy/extapi.go.
	Routes []string `yaml:"routes,omitempty"`

	// Lease lets the extension's own process borrow pool memory from the
	// residency ledger for work it runs outside any request (P78 §7: a COLMAP
	// GPU stage), through /api/v1/leases. nil = no leases.
	Lease *ExtensionLease `yaml:"lease,omitempty"`
}

// ExtensionLease configures an extension's pool leases.
type ExtensionLease struct {
	// Token authenticates the extension on /api/v1/leases (Bearer). ${ENV}
	// references are expanded from the credential store, then the environment.
	Token string `yaml:"token"`
	// Max caps one lease's usage per pool ("gpu1": "8GB"). A pool not named
	// here cannot be leased.
	Max map[string]string `yaml:"max"`
	// YieldGrace is how long a holder asked to yield has to release before
	// corrallm stops the extension's process group (D7). Default 60s.
	YieldGrace string `yaml:"yieldGrace,omitempty"`
}

// DefaultLeaseYieldGrace is ExtensionLease.YieldGrace when unset.
const DefaultLeaseYieldGrace = 60 * time.Second

// ExpandedToken is Token with ${ENV} references resolved.
func (l *ExtensionLease) ExpandedToken() string {
	if l == nil {
		return ""
	}
	return ExpandSecrets(l.Token)
}

// YieldGraceDuration is YieldGrace parsed, defaulted. Validated at load.
func (l *ExtensionLease) YieldGraceDuration() time.Duration {
	if l == nil || l.YieldGrace == "" {
		return DefaultLeaseYieldGrace
	}
	d, err := time.ParseDuration(l.YieldGrace)
	if err != nil || d <= 0 {
		return DefaultLeaseYieldGrace
	}
	return d
}

// MaxBytes is Max parsed. Validated at load.
func (l *ExtensionLease) MaxBytes() map[string]int64 {
	if l == nil {
		return nil
	}
	m, _ := ParseSizes(l.Max)
	return m
}

// BuiltinRoutes are the /v1 paths corrallm serves itself (proxy.Mount). An
// extension route may not equal one, contain one, or sit under one.
// proxy's TestBuiltinRoutesCoverMount keeps this list honest.
var BuiltinRoutes = []string{
	"/v1/spend",
	"/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/rerank",
	"/v1/audio/transcriptions", "/v1/audio/translations", "/v1/audio/speech",
	"/v1/images/generations", "/v1/images/segmentations",
	"/v1/realtime", "/v1/models", "/v1/messages/count_tokens", "/v1/messages",
	"/v1/tokenize", "/v1/detokenize", "/v1/props", "/v1/capabilities", "/v1/reservations", "/v1/cache/class", "/v1/reasoning",
	"/v1/keys", "/v1/keys/report", "/v1/access-requests",
}

// routesOverlap reports whether one path prefix equals, contains or sits
// under the other.
func routesOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// validateExtensionAPI checks routes and lease on every extension: shape,
// one claimant per prefix, no built-in shadowed, lease pools on the server.
func (c *Config) validateExtensionAPI() error {
	names := make([]string, 0, len(c.Extensions))
	for n := range c.Extensions {
		names = append(names, n)
	}
	sort.Strings(names)
	claimed := map[string]string{}
	for _, name := range names {
		ext := c.Extensions[name]
		if len(ext.Routes) > 0 && ext.Proxy.IsZero() {
			return fmt.Errorf("extension %q: routes need a top-level proxy (the port the routes forward to)", name)
		}
		for _, r := range ext.Routes {
			if !strings.HasPrefix(r, "/v1/") || r != path.Clean(r) || strings.ContainsAny(r, "*?#{} ") {
				return fmt.Errorf("extension %q: route %q must be a clean /v1/ path prefix (no trailing slash, no wildcard)", name, r)
			}
			for _, b := range BuiltinRoutes {
				if routesOverlap(r, b) {
					return fmt.Errorf("extension %q: route %q shadows corrallm's own %s", name, r, b)
				}
			}
			for other, owner := range claimed {
				if routesOverlap(r, other) {
					return fmt.Errorf("extension %q: route %q overlaps %q, already claimed by extension %q", name, r, other, owner)
				}
			}
			claimed[r] = name
		}
		l := ext.Lease
		if l == nil {
			continue
		}
		if ext.Cmd == "" {
			return fmt.Errorf("extension %q: lease needs a cmd and server (it borrows that server's pools)", name)
		}
		if strings.TrimSpace(l.Token) == "" {
			return fmt.Errorf("extension %q: lease.token is required", name)
		}
		if l.YieldGrace != "" {
			if d, err := time.ParseDuration(l.YieldGrace); err != nil || d <= 0 {
				return fmt.Errorf("extension %q: lease.yieldGrace %q is not a positive duration", name, l.YieldGrace)
			}
		}
		if len(l.Max) == 0 {
			return fmt.Errorf("extension %q: lease.max must name at least one pool", name)
		}
		pools := c.Servers[ext.Server].Pools
		for pool, sz := range l.Max {
			n, err := ParseSize(sz)
			if err != nil || n <= 0 {
				return fmt.Errorf("extension %q: lease.max.%s %q is not a positive size", name, pool, sz)
			}
			if _, ok := pools[pool]; !ok {
				return fmt.Errorf("extension %q: lease.max names pool %q, which server %q does not declare", name, pool, ext.Server)
			}
		}
	}
	return nil
}

// ExtensionForRoute names the extension whose routes claim urlPath, and the
// claimed prefix. ok is false when none does.
func (c *Config) ExtensionForRoute(urlPath string) (ext, prefix string, ok bool) {
	for name, e := range c.Extensions {
		for _, r := range e.Routes {
			if urlPath == r || strings.HasPrefix(urlPath, r+"/") {
				return name, r, true
			}
		}
	}
	return "", "", false
}

// ExtensionRoutes lists every claimed route prefix, sorted.
func (c *Config) ExtensionRoutes() []string {
	var out []string
	for _, e := range c.Extensions {
		out = append(out, e.Routes...)
	}
	sort.Strings(out)
	return out
}

// Provider is one upstream within an extension: an endpoint, its credentials,
// and the models reached through it.
type Provider struct {
	Proxy    yaml.Node        `yaml:"proxy,omitempty"`
	Provides map[string]Model `yaml:"provides,omitempty"`

	// Credentials are the accounts held against this endpoint. Empty means one
	// implicit credential using the provider's own proxy headers, which is
	// every config written before this existed — see CredentialList.
	Credentials []Credential `yaml:"credentials,omitempty"`

	// Limits budget every credential of this provider TOGETHER: "all my
	// OpenRouter keys combined stay under $X". A per-credential budget cannot
	// express that, and N per-credential budgets multiply instead of capping.
	Limits LimitSet `yaml:"limits,omitempty"`

	// Directory is the DEFAULT FILTER applied when someone browses this
	// provider's catalogue. It enrolls nothing.
	//
	// It used to (as `discover:`), and that was backwards: a filter over four
	// hundred models is a guess, and the models it guesses wrong about are
	// billable. Pooling across providers — the one job auto-enrolment was
	// actually wanted for — is now a virtual extension (see virtual.go), which
	// can see every member's catalogue at once instead of one at a time.
	//
	// So this is a UI convenience: open OpenRouter's directory and it starts on
	// free/text/8k+ rather than all 413 rows, and you can clear it.
	Directory *Discover `yaml:"directory,omitempty"`
	// Discover is the retired spelling, still parsed so an existing config
	// loads. It is treated as Directory and warned about at load: silently
	// reinterpreting a key that used to enrol models would be a behaviour
	// change nobody could see.
	Discover *Discover `yaml:"discover,omitempty"`

	// BarePrecedence lets this provider claim UNPREFIXED model names, the same
	// mechanism a top-level provider uses (see localprovider.go).
	//
	// Default 0: OFF. A remote provider is somebody else's endpoint, and having
	// one silently answer a bare name would route a request off this box on the
	// strength of a coincidence. A local provider defaults ON because its models
	// run here and were the unprefixed names before the rename.
	//
	// Set it to make `llama-70b` reach `groq-llama-70b`. Higher wins across
	// providers, so a number above the local default (100) takes a name away
	// from a local model of the same id — which is occasionally what you want,
	// and should have to be written down.
	BarePrecedence *int `yaml:"barePrecedence,omitempty"`

	// Manual declares that this provider's models are chosen ONE AT A TIME from
	// its directory (see selection.go) rather than written out in `provides`.
	//
	// This is the normal case now that a filter no longer enrols anything. It
	// is a flag rather than an inference because "contributes no models"
	// catches a real class of typo — a provider block that was half-written —
	// and writing the intent down keeps that check meaningful. Nothing reads it
	// at runtime: the selections do the work, and this only says they are
	// expected.
	Manual bool `yaml:"manual,omitempty"`

	// Passthrough serves every model this provider's /v1/models lists, shaped by
	// its template (see passthrough.go). Nil: only the models written down.
	Passthrough *Passthrough `yaml:"passthrough,omitempty"`

	// MaxConcurrent caps in-flight requests across ALL of this provider's models
	// together, on top of each model's own maxConcurrent. 0: no provider cap.
	MaxConcurrent int `yaml:"maxConcurrent,omitempty"`
	// Scheduler bounds the queue at that cap (maxQueueDepth, maxWait). Nil
	// inherits the box-wide values. Read only when MaxConcurrent is set.
	Scheduler *SchedulerConfig `yaml:"scheduler,omitempty"`

	// SessionAffinityHeader names a request header corrallm adds to every
	// request it forwards to THIS provider, carrying a stable per-conversation
	// id (LiteLLM: x-litellm-session-id), so the upstream can route one
	// conversation to one deployment. The value is a hash of the conversation
	// key, never the caller's key. Empty: nothing is added.
	SessionAffinityHeader string `yaml:"sessionAffinityHeader,omitempty"`

	// ZDR declares that this provider retains no prompt or reply (P86): an
	// account-level zero-data-retention agreement, or the provider's own
	// per-request flag, which corrallm then sends (OpenAI `store: false`,
	// OpenRouter `provider.zdr: true`). Only a remote marked ZDR — here or on
	// the model — may serve a ZDR request. Copied down to every model of the
	// provider as Model.ProviderZDR.
	ZDR bool `yaml:"zdr,omitempty"`
}

// Discover enumerates a provider's /v1/models and contributes the rows that
// pass Filter, each shaped by Template.
//
// Kept OUT of config load: Load must stay pure and offline, so discovery runs on
// the roster refresh loop and lands in a dynamic overlay. A provider that
// declares discover but has never refreshed contributes nothing rather than
// blocking startup.
type Discover struct {
	Filter   DiscoverFilter `yaml:"filter,omitempty"`
	Template Model          `yaml:"template,omitempty"`
	// Limit caps how many models one provider may contribute (0 = unlimited),
	// ordered by context length descending so a cap keeps the largest.
	Limit int `yaml:"limit,omitempty"`
}

// DiscoverFilter narrows a provider's catalog. Everything is optional; an empty
// filter accepts every row, which is almost never what you want from a catalog
// of hundreds.
type DiscoverFilter struct {
	// Free keeps only rows the provider offers at no cost.
	Free bool `yaml:"free,omitempty"`
	// InputModality / OutputModality must match exactly when set (e.g. "text").
	// This is what keeps a music-generation model out of a chat lane: OpenRouter
	// prices Lyria at zero, so the free test alone would enroll it.
	InputModality  string `yaml:"inputModality,omitempty"`
	OutputModality string `yaml:"outputModality,omitempty"`
	// MinContext drops rows with a smaller advertised window.
	MinContext int `yaml:"minContext,omitempty"`
	// Exclude drops any id containing one of these substrings.
	Exclude []string `yaml:"exclude,omitempty"`
}

// Admits reports whether one catalogue row passes this filter.
//
// Takes primitives rather than a freeroster.Entry so config keeps no dependency
// on the fetcher. It lives here, not next to the refresh loop, because two
// callers now ask the same question — the loop deciding what to enrol, and the
// catalogue browser marking which rows discovery would have taken anyway — and
// a browser that disagreed with the loop about the same filter would be worse
// than no marking at all.
func (f DiscoverFilter) Admits(id string, free bool, inMod, outMod string, contextLength int) bool {
	if f.Free && !free {
		return false
	}
	if f.InputModality != "" && inMod != f.InputModality {
		return false
	}
	if f.OutputModality != "" && outMod != f.OutputModality {
		return false
	}
	if f.MinContext > 0 && contextLength < f.MinContext {
		return false
	}
	for _, x := range f.Exclude {
		if x != "" && strings.Contains(id, x) {
			return false
		}
	}
	return true
}

// Server declares a host's capacity as a vector over named memory pools.
type Server struct {
	Pools         map[string]string `yaml:"pools,omitempty"`   // pool → size (e.g. "24GB")
	Reserve       map[string]string `yaml:"reserve,omitempty"` // headroom kept free per pool
	MaxConcurrent int               `yaml:"maxConcurrent,omitempty"`

	// DevicePool names the pool that holds DEVICE (accelerator) memory on this
	// server — the pool a MEASURED footprint is charged against, and the one the
	// VRAM budget is computed for. Defaults to "gpu0", which is what the whole
	// manager hardcoded before this existed.
	//
	// It is not cosmetic. A measured footprint is written to this pool by name;
	// point it at a pool the server does not declare and every measured model
	// there is charged against a budget of zero, which surfaces as a PERMANENT
	// capacity error — a 503 that reads like a backend fault rather than a
	// pool-naming one. A unified-memory host (Apple silicon) has no discrete
	// VRAM and must set this to its single "system" pool.
	DevicePool string `yaml:"devicePool,omitempty"`

	// Devices binds a pool to the PHYSICAL card whose memory it budgets:
	// pool name → device selector (a GPU UUID, a unique prefix of one, or a PCI
	// bus id). Absent means this server has at most one device pool and needs no
	// disambiguation — every single-GPU config keeps working untouched.
	//
	// A selector rather than an index, because the two orderings a host offers
	// disagree and BOTH move when hardware changes. Adding a slower second card
	// to this box put it at nvidia-smi index 0 (lowest PCI bus — it sits behind
	// the chipset) while CUDA, and so llama.cpp, kept the original card as
	// device 0. Everything that probed "the first GPU" silently switched to
	// describing the new card: the dashboard reported a 10 GiB device under a
	// pool budgeted for 32 GiB, and the slot auto-tuner began sizing against
	// VRAM that belonged to a different piece of hardware. A UUID cannot do
	// that.
	//
	// Note what this does NOT do: it is bookkeeping, not placement. corrallm
	// does not rewrite a cmd to pin it to a card — the cmd's own device flag
	// decides where the process actually lands, and a cmd that disagrees with
	// its declared pool will be charged to the wrong ledger. Declaring the pool
	// is how you tell corrallm where you already sent it.
	Devices map[string]string `yaml:"devices,omitempty"`

	// ECC overrides whether a pool's memory is error-correcting: pool name →
	// true (ECC) or false (no ECC). A pool not listed takes what was detected:
	// nvidia-smi's ecc.mode.current for the card a device pool is bound to,
	// EDAC for system RAM on Linux, and "no ECC" for everything else (Apple
	// unified memory, an unbound pool, a probe that failed).
	//
	// It exists for when detection is wrong. It decides whether the non-ECC
	// refresh (residency.nonEccMaxAge) reloads models on the pool.
	ECC map[string]bool `yaml:"ecc,omitempty"`

	// Agent binds this server to another machine running `corrallm agent`.
	// Absent (nil) means this box, spawned locally — byte-identical to the
	// behavior every existing config already gets.
	Agent *AgentBinding `yaml:"agent,omitempty"`

	// NoProcessMemory marks a host that cannot attribute memory to a single
	// process — macOS, which has no nvidia-smi equivalent. Set by enrollment
	// from what the agent reports; settable by hand for a host corrallm has not
	// met.
	//
	// It changes a rule rather than just a measurement: on such a host a model's
	// declared ramUsage stops being advisory and becomes the ONLY size anyone
	// has, so Validate requires it. Without that requirement the model gets no
	// profile, "reserve the whole pool then measure" never measures, and the
	// host silently serves one model at a time forever.
	NoProcessMemory bool `yaml:"noProcessMemory,omitempty"`

	// Ephemeral marks a machine that comes and goes — a laptop that sleeps,
	// travels, or leaves the network. While it is not reporting in, the
	// dashboard reads it as "away", not as a fault.
	//
	// It changes what is SAID, not what is done: scheduling already skips a
	// machine that stopped reporting in, and models placed there fall through
	// to the next rung exactly as before.
	Ephemeral bool `yaml:"ephemeral,omitempty"`

	// Notes is free-text the operator keeps ABOUT this entry, carried in the
	// config and surfaced in the UI beside it.
	//
	// It exists because the hand-written config was half commentary — why a
	// model is failover rather than a degrade tier, which build trap cost a
	// day, why a limit is the number it is — and a machine-owned file written
	// by a marshaller cannot keep YAML comments. Losing that knowledge is the
	// one irreversible part of letting the GUI own config, so it becomes a
	// field rather than a comment.
	Notes string `yaml:"notes,omitempty"`
}

// AgentBinding locates the machine backing a server.
//
// Endpoints is a LIST because one agent legitimately has several addresses AT
// THE SAME TIME — a NAT/LAN address on the daemon's own network, a VPN address
// when both ends are on the VPN, and possibly an external one — and which of
// them works depends on where the daemon is sitting, not on which is "right".
// A single `url` would force a config edit every time the topology moved.
//
// Order is preference. Selection is first-listed today; per-endpoint
// reachability (probe, prefer what answers, fall through) arrives with the
// remote client, and is the reason this is a list of endpoints rather than a
// list of hostnames — each may need its own scheme and port.
type AgentBinding struct {
	Endpoints []string `yaml:"endpoints,omitempty"`
	// Token authenticates this daemon to the agent. ${ENV} is expanded at load,
	// like proxy headers — never a literal secret in tracked YAML.
	Token string `yaml:"token,omitempty"`
}

// Host returns the preferred endpoint's host[:port], or "" if none parses.
// Used to point a model's data plane at the agent's machine instead of the
// primary's loopback.
// BaseURL is the agent's own address — host AND port — which is where data-plane
// traffic is now sent, as opposed to Host() which answers only "which machine".
//
// Returns the first endpoint that parses, matching Host()'s existing choice. The
// control plane probes the full list and remembers what worked; this does not,
// so a machine whose first-listed endpoint is unreachable serves traffic through
// an address the spawner already knows is dead. Pre-existing (Host() picked the
// same way), and worth fixing by having the data plane consult the same
// reachability the RemoteHost already discovered.
func (a *AgentBinding) BaseURL() *url.URL {
	if a == nil {
		return nil
	}
	for _, e := range a.Endpoints {
		if u, err := url.Parse(strings.TrimSpace(e)); err == nil && u.Host != "" {
			c := *u
			c.Path, c.RawQuery, c.Fragment = "", "", ""
			if c.Scheme == "" {
				c.Scheme = "http"
			}
			return &c
		}
	}
	return nil
}

func (a *AgentBinding) Host() string {
	if a == nil {
		return ""
	}
	for _, e := range a.Endpoints {
		if u, err := url.Parse(strings.TrimSpace(e)); err == nil && u.Host != "" {
			return u.Hostname()
		}
	}
	return ""
}

// poolNames lists a pool map's keys, sorted, for error messages.
func poolNames(pools map[string]string) []string {
	out := make([]string, 0, len(pools))
	for k := range pools {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// DevicePoolFor names the pool holding device memory on a server, defaulting to
// the historical "gpu0". An unknown server also yields the default: callers are
// on the spawn path, where the server has already been validated.
func (c *Config) DevicePoolFor(server string) string {
	if s, ok := c.Servers[server]; ok && strings.TrimSpace(s.DevicePool) != "" {
		return s.DevicePool
	}
	return "gpu0"
}

// DeviceSelectorFor names the physical card backing one pool on a server, or ""
// when the pool is not bound to a device. "" is the answer for a plain `system`
// pool and for every single-GPU config that never declared `devices:` — both
// are correct states, not missing data, so callers fall back rather than fail.
func (c *Config) DeviceSelectorFor(server, pool string) string {
	s, ok := c.Servers[server]
	if !ok {
		return ""
	}
	return strings.TrimSpace(s.Devices[pool])
}

// DevicePoolsFor lists the pools on a server that hold device memory, sorted.
//
// It is the `devices:` keys when the operator declared them, and otherwise the
// single DevicePoolFor answer — so a config that predates multi-GPU support
// reports exactly the one pool it always had.
func (c *Config) DevicePoolsFor(server string) []string {
	if s, ok := c.Servers[server]; ok && len(s.Devices) > 0 {
		return poolNames(s.Devices)
	}
	return []string{c.DevicePoolFor(server)}
}

// DevicePoolsNamedBy lists the DEVICE pools a model actually draws from on a
// server, sorted. Pools that are not device-backed (`system`) are not included,
// and neither are pools the server does not declare.
//
// The three answers mean three different things, and the caller must
// distinguish them rather than take the first element:
//
//   - one pool — the card that holds this model; the only case where a measured
//     footprint can be attributed;
//   - none — the model draws no device memory it declared (a CPU-only backend
//     such as oidio), or declares nothing at all;
//   - several — a multi-GPU split. A measurement is one number, and how it
//     divides between cards is not recoverable from it, so charging the total
//     to either pool over-commits that card by whatever the other holds.
//
// An explicit `pool:` WINS outright when it names a device pool the server
// declares. That is the whole point of the split: placement is a declaration,
// not something inferred from the shape of a size hint. ramUsage's keys remain
// the fallback so every config written before `pool:` existed means exactly what
// it always did.
//
// A declared pool the server does NOT declare is ignored here rather than
// returned — validation rejects it at load, so reaching this with a bad name
// means the config changed under a running daemon, and inventing a pool the
// ledger has no budget for is worse than falling back.
func (c *Config) DevicePoolsNamedBy(server, pool string, ramUsage map[string]string) []string {
	devPools := map[string]bool{}
	for _, p := range c.DevicePoolsFor(server) {
		devPools[p] = true
	}
	if pool = strings.TrimSpace(pool); pool != "" && devPools[pool] {
		return []string{pool}
	}
	var out []string
	for p := range ramUsage {
		if devPools[p] {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// Model is a served name with exactly ONE serving path: either a spawned local
// process (`cmd` + the port it binds in `proxy`) or a standalone proxy target
// (remote/paid endpoint, or another process's surface). The same weights served
// two ways = two models with distinct names; fallback across them is a lane.
type Model struct {
	// Disabled takes this model out of the setup. It is never resolved, never
	// spawned, never preloaded, and is not a rung of any lane — by name, by
	// alias, by lane membership, by selector, by selection, by a provider's
	// pool, or by a glob template.
	//
	// NOT A PAUSE, and the difference is the whole reason it exists. A pause is
	// OPERATIONAL state: temporary by intent, reversible, kept outside the
	// config in its own table (proc.Pause), and it deliberately nags — a paused
	// model raises a card on the fault panel because you are meant to come back
	// to it. That is right for "the GPU is needed elsewhere this afternoon" and
	// wrong for a backend whose credential was revoked in July: the card is a
	// fault nobody can act on, and it never clears, because a refusal record is
	// only cleared by a successful response and a model out of service is never
	// called.
	//
	// Disabled is a CONFIGURATION statement: "this is not part of my setup". It
	// belongs in the config document and its revision history, which is the
	// record of who decided it and when — not on a fault panel. So it is
	// silent: a disabled model raises nothing, and the refusal that prompted it
	// stops being reported (the row itself survives; see the API's Overview).
	//
	// The definition is kept intact rather than deleted, so enabling the model
	// again restores exactly what was there. That is the reason to reach for
	// this over removing the entry.
	Disabled   bool    `yaml:"disabled,omitempty"`
	Sticky     *Sticky `yaml:"sticky,omitempty"`
	Persistent bool    `yaml:"persistent,omitempty"`
	// Convert overrides the global attachment-ingestion config for this model
	// (e.g. a vision model rasterizes PDFs to images instead of extracting text).
	Convert *ConvertConfig `yaml:"convert,omitempty"`

	// Extension names the integration that provides this model. Mutually
	// exclusive with cmd/proxy/server/ramUsage/swap: those are the extension's,
	// and Resolve copies them down so the rest of the system sees an ordinary
	// model. What makes the sharing real is ProcKey, which routes every model of
	// one extension to a single Process.
	Extension string `yaml:"extension,omitempty"`

	// ProviderName is the upstream WITHIN the extension that serves this model
	// (the `providers:` key), equal to the extension name when the extension
	// declares a single implicit provider. Computed, never authored.
	//
	// Distinct from the Provider() method, which infers a provider from the proxy
	// host; this is the declared grouping.
	ProviderName string `yaml:"-"`

	// SessionAffinityHeader is the provider's setting, copied down with the
	// proxy. Computed, never authored.
	SessionAffinityHeader string `yaml:"-"`

	// ZDR marks a REMOTE model as safe for a zero-data-retention request
	// (P86); see Provider.ZDR, which sets it for every model of a provider.
	// A local model needs no mark. ProviderZDR is the provider's flag, copied
	// down. Computed, never authored.
	ZDR         bool `yaml:"zdr,omitempty"`
	ProviderZDR bool `yaml:"-"`

	// ExtensionHosted is computed, never authored: true when the extension runs a
	// local process. Only a HOSTED extension's models share a ProcKey — a remote
	// integration (Anthropic, Groq) has no process to share, and forcing them onto
	// one Process would pool their admission slots for no reason.
	ExtensionHosted bool `yaml:"-"`

	// Sampling holds this model's per-mode samplers, substituted into a chat
	// request for whichever fields the CALLER did not set. Nil = substitute
	// nothing, which is what every model did before this existed.
	//
	// Deliberately NOT merged with the cmd's own sampler flags: those are the
	// backend's floor and apply to /upstream traffic that bypasses this rewrite,
	// so keeping them independent means a direct-to-backend request still gets a
	// sane sampler rather than none.
	Sampling *SamplingConfig `yaml:"sampling,omitempty"`

	// LoopDetection replaces the top-level LoopDetection for this model, whole:
	// nothing is merged. `off: true` exempts the model from it.
	LoopDetection *LoopDetection `yaml:"loopDetection,omitempty"`

	// SlotAffinity sends each chat turn back to the llama.cpp slot that served
	// the conversation's previous turn (`id_slot` in the body), when corrallm
	// sees that slot free; otherwise to a free slot, or to none (llama.cpp
	// picks). Local llama-server backends only, and only when the slot count
	// is known (`--parallel N` / `-np N` in the cmd). Off: the request body is
	// unchanged. A client-sent id_slot is never replaced (P75 N9).
	SlotAffinity bool `yaml:"slotAffinity,omitempty"`

	// SlotAwareDequeue reorders this model's admission queue by llama.cpp
	// slot (P75, 11-14). When a request ends and names the slot it freed
	// (`id_slot` in the reply), the freed slot goes to (a) the queued turn
	// whose conversation last ran on that slot of that backend instance, else
	// (b) an unsettled turn (no slot home on that instance) ahead of one whose
	// conversation lives on another slot, else (c) the normal pick. Same group
	// only, never ahead of a preempt or priority waiter; the normal pick is
	// passed over at most SlotAwareDequeueMaxSkips times and never once it has
	// queued SlotAwareDequeueMaxWait.
	//
	// Slots are assigned as with slotAffinity: `id_slot` = the conversation's
	// slot when corrallm sees it free, else the least recently assigned free
	// slot (unsettled turns are spread, not stacked on slot 0), else none. The
	// reply carries X-Corrallm-Slot. Works only when the queue is corrallm's,
	// maxConcurrent ≤ the cmd's --parallel. Local llama-server backends with
	// a known --parallel only; elsewhere a no-op. With slotAffinity also on,
	// slotAffinity's dequeue runs (no step b) and these bounds apply to it.
	SlotAwareDequeue bool `yaml:"slotAwareDequeue,omitempty"`
	// SlotAwareDequeueMaxSkips is how many times one waiter may be passed
	// over for a slot match. 0: DefaultSlotSkipMax.
	SlotAwareDequeueMaxSkips int `yaml:"slotAwareDequeueMaxSkips,omitempty"`
	// SlotAwareDequeueMaxWait is a Go duration: a waiter queued this long is
	// never passed over. "": DefaultSlotSkipWait.
	SlotAwareDequeueMaxWait string `yaml:"slotAwareDequeueMaxWait,omitempty"`

	// KVPool turns on KV-pool admission control (P75, 11-15). A llama-server
	// with --kv-unified shares one KV pool across its --parallel slots, and
	// any slot may grow to the whole pool. On a full pool llama-server clears
	// idle slots, halves its batch down to 1, then fails EVERY request in the
	// batch ("Context size has been exceeded.", HTTP 500) and clears their
	// context. With kvPool set, corrallm sums the expected KV tokens of the
	// requests in service on this model (estimated prompt + output reserve)
	// and holds a request in the queue while that sum plus its own would pass
	// kvPool.tokens. Nil: off. Matters only when slots × the per-slot cap
	// (contextPerRequest, --kv-unified-per-slot) is more than the pool.
	KVPool *KVPool `yaml:"kvPool,omitempty"`

	// Aliases are ADDITIONAL served names that resolve to this model. They exist
	// for version cutovers: a caller that hardcodes last quarter's model id keeps
	// working while the id it names starts meaning the new model.
	//
	// An alias resolves to the CANONICAL name, unlike a glob template which keeps
	// the requested id. The difference is not cosmetic. A glob's members are
	// distinct remote models that merely share a spelling, so each deserves its
	// own metrics row; an alias is a second name for one process holding one
	// reservation, and letting it carry the requested name would split residency
	// and pool accounting across two ids for memory allocated exactly once —
	// the same mistake the Extensions comment above was written about.
	//
	// Aliases may not shadow a model or lane name (Validate rejects it). That is
	// not a limitation so much as the reason the feature is coherent: resolution
	// returns on an exact Models hit, so an alias colliding with a live model
	// would never fire, and a silently dead alias during a cutover is worse than
	// a load error. To hand an old id to a new model, RENAME the old entry — the
	// old model stays pinnable under its new name, and rollback is moving one
	// alias line between two entries.
	Aliases []string `yaml:"aliases,omitempty"`

	// Upstream is the model id the BACKEND knows this model by, when that differs
	// from the served name. corrallm is the naming authority — renaming the four
	// oidio models to oidio-* is a corrallm decision — but oidio still serves them
	// as stt/stt-diarize/tts/realtime-stt, so the name is swapped on the way out.
	//
	// Same role as a proxy object's `model:` (Groq's id rewrite), expressed on the
	// model because an extension's provided models share ONE proxy target and each
	// needs a different upstream id.
	Upstream string `yaml:"upstream,omitempty"`

	Cmd    string `yaml:"cmd,omitempty"`    // spawn it (local model); empty → pure proxy
	Server string `yaml:"server,omitempty"` // which server it draws capacity from (cmd only)

	// Placements are the ways this model can be RUN: a box plus the command
	// that runs it there. Empty means the legacy shape — cmd/server/proxy on
	// the model itself — which normalises to exactly one placement, so an
	// existing config means what it always did. See placement.go.
	//
	// The model stays the routing identity (name, quality, cost class); how it
	// gets served is separate, and there can be more than one way. Two boxes,
	// or one box running two quantisations: not interchangeable, and differing
	// in footprint, context and capability.
	Placements []Placement `yaml:"placements,omitempty"`
	// RAMUsage is an ADVISORY bootstrap hint, not a fact anything relies on.
	//
	// A measured profile supersedes it the moment one exists (see
	// proc.effectiveUsage), and a model with neither is treated as needing the
	// whole pool for one spawn so it can be measured alone. Declaring it only
	// saves that first heavy eviction.
	//
	// It is advisory because every hand-written size on this box was wrong: the
	// gpu0 pool understated the real card by 2 GB, ternary-bonsai-27b's ramUsage
	// by 7 GB, Qwen3-6-27B-MPT's by 1 GB, and nomic-embed-text's OVER-stated by
	// 262 MiB. They stayed invisible because the errors cancelled — until
	// measurement made one side honest and the arithmetic stopped working.
	RAMUsage map[string]string `yaml:"ramUsage,omitempty"` // per-pool footprint vector (cmd only)

	// Scratch lists dirs this backend writes that nothing should outlive: the
	// TMPDIR its cmd exports, a disk cache only it reads. corrallm empties each
	// before the backend starts and again once it has exited, on the host it
	// runs on, so a killed backend's temp files and a retired model's cache
	// cannot build up. A disk cache listed here does not survive a restart.
	// Only a dir corrallm made (it leaves a .corrallm-scratch file) or an empty
	// one is ever emptied; any other is reported and left alone. ~ is expanded.
	// (cmd only)
	Scratch []string `yaml:"scratch,omitempty"`

	// Pool names the DEVICE pool this model's weights live in — which card, on
	// a server that has more than one. Placement only; it says nothing about
	// size.
	//
	// Before this existed, ramUsage's KEYS were the only statement of which card
	// a model used, so the same field answered two unrelated questions. That
	// coupling had a specific failure: size became measurable (a tune profile
	// supersedes the declared number), but a model that declared no ramUsage
	// therefore declared no PLACEMENT either, and fell back to the server-wide
	// default pool. On box1 that means a measured model actually running on gpu1
	// was charged to gpu0 — inflating one budget while leaving the other looking
	// free, which is exactly how a card gets over-committed silently.
	//
	// Empty is not "unknown": it means the server-wide default, which is the
	// right and only answer on a single-GPU box. Set it when a server declares
	// `devices:` with more than one entry.
	//
	// A multi-GPU SPLIT still declares nothing here — a model spanning two cards
	// has no single pool, and ramUsage naming both remains how that is said.
	// Validation rejects a pool the server does not declare.
	Pool string `yaml:"pool,omitempty"`

	Swap  *Swap     `yaml:"swap,omitempty"`  // measured load cost (cmd only)
	Proxy yaml.Node `yaml:"proxy,omitempty"` // forward target: number | "host:port" | {host,port,headers}
	Type  string    `yaml:"type,omitempty"`  // cost class: chat | embed | openrouter | …
	// Quality is the relative rank used for lane ordering and degrade gating.
	// FLOAT, not int: a tier often has to be slotted BETWEEN two existing ones —
	// an MLX 4-bit port of a model that already sits at 2 is better than the 27B
	// at 1 and worse than the original, and "1.5" is the only honest way to say
	// so without renumbering the whole ladder. Integers keep working unchanged;
	// 1 parses as 1.0.
	//
	// Before this was a float, yaml silently TRUNCATED `quality: 1.5` to 1 and
	// validated clean, so the model quietly tied the tier below the one it was
	// meant to beat.
	Quality float64 `yaml:"quality,omitempty"`

	// CostEquivalent names the paid `commandCosts` type this model stands in
	// for — "running this here replaces what we would otherwise buy from X" —
	// and the dashboard's "would have cost" comparison prices THIS model's
	// tokens at that type's rates instead of the global CostBaseline.
	//
	// Per model because the honest comparison differs per model: a 27B
	// reasoning model judged equivalent to a frontier mid-tier model is not
	// worth what a small embedder is, and pricing both at one global rate
	// (which fell back to the cheapest paid type) undervalued the one that does
	// the real work. A judgement, not a measurement — the owner's, recorded
	// where the model is.
	//
	// Unset, or naming a type with no per-token rates, falls back to
	// CostBaseline; the API reports which type priced each row.
	CostEquivalent string `yaml:"costEquivalent,omitempty"`

	// Notes is free-text the operator keeps ABOUT this entry, carried in the
	// config and surfaced in the UI beside it.
	//
	// It exists because the hand-written config was half commentary — why a
	// model is failover rather than a degrade tier, which build trap cost a
	// day, why a limit is the number it is — and a machine-owned file written
	// by a marshaller cannot keep YAML comments. Losing that knowledge is the
	// one irreversible part of letting the GUI own config, so it becomes a
	// field rather than a comment.
	Notes string `yaml:"notes,omitempty"`

	// Source is where this model's weights were downloaded from, for the model
	// update check (internal/modelwatch). Nil: never checked. See ModelSource.
	Source *ModelSource `yaml:"source,omitempty"`

	// MaxConcurrent is the model's admission slots (the fairshare capacity
	// unit). For a local llama-server this mirrors --parallel. Default 1.
	MaxConcurrent int `yaml:"maxConcurrent,omitempty"`

	// Scheduler overrides the box-wide queue bounds for THIS model. Unset (nil)
	// inherits them, which is what almost every model should do.
	//
	// It exists because the diagnosis is per model and the setting was not. The
	// depth a queue can actually reach is capacity × maxWait / meanService — a
	// model's own numbers — so a box with one slow model and several fast ones
	// has no single correct global depth: the value that stops the slow one
	// promising a queue slot it cannot honour starts turning away callers of
	// the fast ones. The dashboard could diagnose that clash and could only
	// offer prose about it, because every fix it could name was box-wide.
	//
	// Field-by-field inheritance, and a zero field means INHERIT rather than
	// "unbounded": a model that wants no bound sets a depth larger than it can
	// reach. Making zero mean unbounded here would make the common case — an
	// override that sets one field — silently unbound the other.
	Scheduler *SchedulerConfig `yaml:"scheduler,omitempty"`

	// Price is this model's own per-token rates. It beats its type's
	// commandCosts. Nil: priced by type, as before.
	Price *Price `yaml:"price,omitempty"`

	// ContextPerRequest is the context window each REQUEST must get, in tokens.
	//
	// llama.cpp's --ctx-size is a TOTAL divided across --parallel slots, so
	// raising concurrency silently shrinks the window every request sees. That
	// inverts how anyone actually reasons about it: the context length is a
	// requirement ("this model must serve 220k-token prompts") and concurrency
	// is the free variable you discover by tuning.
	//
	// When set, corrallm computes the spawned --ctx-size as
	// ContextPerRequest * slots, so the declared window is preserved by
	// construction and SLOTS become what gets reduced under VRAM pressure. If
	// not even one slot fits, that is reported loudly rather than served
	// quietly at a shorter window.
	//
	// Unset (0) keeps llama.cpp's native meaning: whatever --ctx-size the cmd
	// says is the total, divided by slots. Existing configs are unaffected
	// until they opt in.
	ContextPerRequest int `yaml:"contextPerRequest"`
	// MaxTokens caps the completion length this (often smaller/degraded) model
	// will be asked for: when a lane request degrades onto it, its max_tokens is
	// clamped to this value (P7). 0 = no cap.
	MaxTokens int `yaml:"maxTokens,omitempty"`
	// Modalities declares the input modalities this model accepts, each with
	// optional client-facing metadata (see ModalitySpec). Keys: text|image|audio.
	// Replaces the old coarse modality bucket. Unset → inferred: {audio} for audio
	// cost types, else {text}. Note: llama.cpp auto-loads the mmproj sibling from a
	// vision repo (no --mmproj flag), so `image` is declared here, not detected.
	Modalities map[string]ModalitySpec `yaml:"modalities,omitempty"`

	// FreeTier marks a remote backend as a P16 free-tier member and carries its
	// quota policy. Nil for local/paid models. See plan/p16-free-aggregator.md.
	FreeTier *FreeTier `yaml:"freeTier,omitempty"`
}

// FreeTier is a remote free backend's quota policy (P16).
type FreeTier struct {
	// Provider is a LABEL only (display, privacy defaults) — never the budget
	// key. The budget is per backend (one definition = one key), so two keys for
	// the same provider are two independent budgets.
	Provider string `yaml:"provider,omitempty"`
	// Private excludes this backend when a request is marked sensitive (some free
	// providers train on prompts). Advisory guardrail, not a guarantee.
	Private bool `yaml:"private,omitempty"`
	// Cap self-throttles BELOW the provider's own limit — leave headroom, avoid a
	// hard 429, or be a good citizen. 0 = no cap (use the provider's full limit).
	// Applied to the same two windows the provider reports; the effective budget
	// is min(provider-remaining, cap-minus-used). Header-tracked backends only.
	Cap FreeCap `yaml:"cap,omitempty"`

	// Limits declares this backend's own budgets, counted locally rather than
	// learned from a response — for a COUNTER-MODE backend that returns no
	// X-Ratelimit-* headers (OpenRouter), and for any spend cap at all, which no
	// provider reports.
	//
	//	limits:
	//	  - {req: 20,  per: minute}
	//	  - {req: 1000, per: day}
	//	  - {usd: 200, per: month}
	//
	// The pre-list shape ({rpm: 20, rpd: 1000}) still parses — see LimitSet.
	// Any entry makes the backend counter-mode. Empty = untracked.
	//
	// This is the ONE scope keyed by BACKEND rather than by caller, which is what
	// makes "this provider never exceeds $200/month, whoever calls it" sayable;
	// a priorityGroup limit bounds a caller across every backend instead.
	Limits LimitSet `yaml:"limits,omitempty"`

	// Refresh opts this backend into P16e roster refresh: corrallm periodically
	// pulls the provider's /v1/models, and if this backend's model has churned out
	// of the free set (gone paid or removed) marks it stale so the selector routes
	// around it. For providers whose free roster is volatile (OpenRouter);
	// stable-roster providers (Groq) leave it off.
	Refresh bool `yaml:"refresh,omitempty"`
}

// FreeCap self-throttles the two rate-limit windows below the provider's limit.
type FreeCap struct {
	Requests int `yaml:"requests,omitempty"` // e.g. 800 of a provider's 1000/day
	Tokens   int `yaml:"tokens,omitempty"`   // e.g. 10000 of a provider's 12000/min
}

// FreeLimits was the pre-list shape of FreeTier.Limits. Retained only so an
// existing config parses; LimitSet.UnmarshalYAML translates it. New config
// should use the list form.
type FreeLimits struct {
	RPM int `yaml:"rpm,omitempty"` // requests per minute (e.g. OpenRouter :free = 20)
	RPD int `yaml:"rpd,omitempty"` // requests per day (50 under $10 lifetime, else 1000)
}

// ModalitySpec is optional client-facing metadata for one accepted input
// modality. Only the fields relevant to that modality are set: image uses
// maxResolution + formats, audio uses formats plus the PCM bounds below, text
// may cap generation with maxTokens; the rest stay zero and are omitted from
// output.
type ModalitySpec struct {
	MaxResolution int      `yaml:"maxResolution,omitempty" json:"maxResolution,omitempty"` // image: longest-edge px cap
	Formats       []string `yaml:"formats,omitempty" json:"formats,omitempty"`             // image/audio: accepted encodings
	MaxTokens     int      `yaml:"maxTokens,omitempty" json:"maxTokens,omitempty"`         // text: generation-length cap
	MaxCount      int      `yaml:"maxCount,omitempty" json:"maxCount,omitempty"`           // image/audio: most items of this modality in one request; 0 = not declared

	// AUDIO, ONE LEVEL BELOW THE CONTAINER (P35 phase 2). Formats names what a
	// backend's reader will OPEN; these name what it will then accept INSIDE
	// it, and the difference is not academic — NeMo-Speech.cpp opens any
	// RIFF/WAVE and then refuses everything that is not 16-bit PCM or 32-bit
	// float, mono or stereo, 8–96 kHz (src/common/audio_file.cpp:77-89). A
	// 24-bit wav satisfies `formats: [wav]` and is still unreadable, so a
	// container list alone cannot answer "can this backend ingest this file".
	//
	// EVERY ONE IS ZERO-MEANS-SILENT, exactly as Formats is. A backend that
	// declares none of them gets no constraint it did not have before, which
	// is what keeps this invisible for oidio and for every model that has
	// never been described.
	MinSampleRate int      `yaml:"minSampleRate,omitempty" json:"minSampleRate,omitempty"` // audio: Hz, inclusive; 0 = no floor
	MaxSampleRate int      `yaml:"maxSampleRate,omitempty" json:"maxSampleRate,omitempty"` // audio: Hz, inclusive; 0 = no ceiling
	MaxChannels   int      `yaml:"maxChannels,omitempty" json:"maxChannels,omitempty"`     // audio: 0 = no limit
	PCM           []string `yaml:"pcm,omitempty" json:"pcm,omitempty"`                     // audio: accepted sample encodings (s16|s24|s32|f32|f64|u8); empty = no limit

	// DiarizationPath is the backend's SEPARATE speaker-segmentation endpoint,
	// and setting it means: when the caller asks for speaker-labelled output,
	// get the speaker segments from HERE and do the word→segment join in
	// corrallm, instead of trusting whatever the backend fused onto its own
	// words (P35 §12.9(e) RULE 2).
	//
	// WHY THIS IS A DECLARATION AND NOT A BEHAVIOUR. A backend whose fused
	// output is internally consistent must keep using it: oidio's is, one call
	// is cheaper than two, and a global switch would spend a second pass over
	// the audio on every backend to fix one. So the field is empty everywhere
	// by default and nothing changes for a model that does not set it.
	//
	// WHY A BACKEND WOULD SET IT. Measured 2026-09-25 against
	// NeMo-Speech.cpp at 97a15af, on 1440 s of CC-BY AMI meeting audio
	// (test_files/diar/ami_en2002d_2132.wav, looped 24x — three speakers, real
	// overlap): /v1/audio/transcriptions?diarization=true put the first
	// 597.6 s, 1,372 words, on ONE speaker and behaved plausibly afterwards,
	// while /v1/audio/diarizations on the same file returned 491 segments
	// evenly distributed across all twelve two-minute blocks. Remapping the
	// fused body faithfully would have published that error in OpenAI's shape,
	// where nothing downstream can see it. The same two endpoints agree on
	// 97.1% of words at 720 s and on 62.1% at 1440 s, so this is a LENGTH
	// failure in the fusion and not a bad diarizer.
	//
	// It is a PATH, not a bool, because corrallm has to call it and no two
	// backends will spell it the same. Must begin with "/". The endpoint is
	// expected to take the same multipart `file` and answer
	// {"segments":[{start,end,speaker}]} — the textless shape §12.3 describes
	// and RULE 2 was written for.
	DiarizationPath string `yaml:"diarizationPath,omitempty" json:"diarizationPath,omitempty"`
}

// AudioBounded reports whether anything below the container level was declared.
// Used to decide if a wav's header is worth parsing at all: with nothing
// declared there is nothing to compare it against, and phase 1's behaviour —
// forward it — stays exactly as it was.
func (s ModalitySpec) AudioBounded() bool {
	return s.MinSampleRate > 0 || s.MaxSampleRate > 0 || s.MaxChannels > 0 || len(s.PCM) > 0
}

// KnownModalities is the accepted set of modality keys (typo guard in Validate).
var KnownModalities = map[string]bool{"text": true, "image": true, "audio": true}

// EffectiveModalities returns the model's declared modalities, or a single
// inferred default when none are configured: the input half of TypeIO(m.Type),
// or "audio" when audioDefault names an audio type TypeIO does not. Callers pass audioDefault because audio-ness lives in
// the cost model, not config.
// ProbedModalities, when set, overrides what the config declares.
//
// A package-level hook rather than a parameter because EffectiveModalities is
// called from five places across three packages, all of which want the same
// answer and none of which should have to know where it comes from. Set once at
// startup by whatever owns the probe records; nil leaves behaviour exactly as
// it was.
//
// Probed BEATS declared deliberately. A declaration is what somebody thought to
// write; a probe is what the backend said when asked. Where they disagree the
// backend is right, and treating the absence of a declaration as a negative is
// what caused vision-capable models to be skipped for vision probes — the one
// mechanism that could have established the capability was gated on someone
// having already claimed it.
var ProbedModalities func(served string) (map[string]ModalitySpec, bool)

func (m Model) EffectiveModalities(served string, audioDefault bool) map[string]ModalitySpec {
	// The served name is passed rather than stored on the Model because a Model
	// is a map VALUE — it genuinely does not know what it is called, and every
	// caller here already does.
	if ProbedModalities != nil && served != "" {
		if got, ok := ProbedModalities(served); ok && len(got) > 0 {
			return got
		}
	}
	if len(m.Modalities) > 0 {
		return m.Modalities
	}
	// Nothing declared or probed: read the INPUT half of the cost type's IO
	// (a TTS type takes text, a segmenter takes image+text). Before this the
	// default was "audio" for any audio cost type, which called a TTS model's
	// input audio. audioDefault stays as the fallback for an audio type
	// TypeIO does not name, where it is the only signal there is.
	io := TypeIO(m.Type)
	if audioDefault && io.Accepts(ModalityText) && io.Emits(ModalityText) {
		return map[string]ModalitySpec{ModalityAudio: {}}
	}
	out := make(map[string]ModalitySpec, len(io.In))
	for _, k := range io.In {
		out[k] = ModalitySpec{}
	}
	return out
}

// Defaults for the slot-aware dequeue skip bound (Model.SlotAwareDequeue).
const (
	DefaultSlotSkipMax  = 2
	DefaultSlotSkipWait = 2 * time.Second
)

// SlotSkipBound is the model's slot-aware dequeue skip bound: how many times
// one waiter may be passed over, and the queue time after which it never is.
// Unset or unparsable fields take the defaults (Validate rejects bad ones).
func (m Model) SlotSkipBound() (maxSkips int, maxWait time.Duration) {
	maxSkips, maxWait = DefaultSlotSkipMax, DefaultSlotSkipWait
	if m.SlotAwareDequeueMaxSkips > 0 {
		maxSkips = m.SlotAwareDequeueMaxSkips
	}
	if d, err := time.ParseDuration(m.SlotAwareDequeueMaxWait); err == nil && d > 0 {
		maxWait = d
	}
	return maxSkips, maxWait
}

// KVPool is a model's KV-pool admission bound (Model.KVPool).
type KVPool struct {
	// Tokens is the shared KV pool in tokens: the cmd's -c/--ctx-size with
	// --kv-unified. Required (> 0).
	Tokens int `yaml:"tokens"`
	// ReserveTokens is the output reserve each request is charged on top of
	// its prompt: min(max_tokens when the request sends one, this). 0:
	// DefaultKVReserveTokens.
	ReserveTokens int `yaml:"reserveTokens,omitempty"`
	// BypassFor is a Go duration: how long smaller requests may be admitted
	// past a queued request the pool holds back. After that no other request
	// is admitted until the held one fits. "": DefaultKVBypassFor.
	BypassFor string `yaml:"bypassFor,omitempty"`
}

// Defaults for KV-pool admission (Model.KVPool).
const (
	DefaultKVReserveTokens = 4096
	DefaultKVBypassFor     = 30 * time.Second
)

// Reserve is the output reserve, defaults applied.
func (k KVPool) Reserve() int {
	if k.ReserveTokens > 0 {
		return k.ReserveTokens
	}
	return DefaultKVReserveTokens
}

// Bypass is the bypass window, defaults applied (Validate rejects bad ones).
func (k KVPool) Bypass() time.Duration {
	if d, err := time.ParseDuration(k.BypassFor); err == nil && d > 0 {
		return d
	}
	return DefaultKVBypassFor
}

func (k KVPool) validate() error {
	if k.Tokens <= 0 {
		return fmt.Errorf("kvPool.tokens %d must be > 0 (the cmd's --ctx-size with --kv-unified)", k.Tokens)
	}
	if k.ReserveTokens < 0 {
		return fmt.Errorf("kvPool.reserveTokens %d must be ≥ 0", k.ReserveTokens)
	}
	if k.ReserveTokens >= k.Tokens {
		return fmt.Errorf("kvPool.reserveTokens %d must be < kvPool.tokens %d", k.ReserveTokens, k.Tokens)
	}
	if w := k.BypassFor; w != "" {
		if d, err := time.ParseDuration(w); err != nil || d <= 0 {
			return fmt.Errorf("kvPool.bypassFor %q must be a positive Go duration (e.g. 30s)", w)
		}
	}
	return nil
}

// Slots returns the model's concurrency capacity, defaulting to 1.
func (m Model) Slots() int {
	if m.MaxConcurrent > 0 {
		return m.MaxConcurrent
	}
	return 1
}

// Lane is a named, ordered fallback list over model names.
type Lane struct {
	Members []LaneMember `yaml:"members,omitempty"`
	// Notes is free-text kept ABOUT this lane, carried in config and shown in
	// the UI beside it. See Model.Notes.
	Notes string `yaml:"notes,omitempty"`
}

// LaneMember references a model by name, optionally overriding its residency
// stickiness when it was loaded on this lane's behalf (e.g. a fallback member
// unloads sooner than when requested directly). YAML accepts a plain string
// (`- gemma-4-12b`) or an object (`- {model: gemma-4-12b, sticky: {ttl: 120s}}`).
type LaneMember struct {
	Model  string  `yaml:"model"`
	Sticky *Sticky `yaml:"sticky,omitempty"`

	// Provider makes this member a SELECTOR rather than a name: every model
	// contributed by that provider joins the lane, resolved against the live
	// roster instead of the set that happened to exist at config load.
	//
	// Named membership cannot express a DISCOVERED model at all. Membership is
	// validated at load; discovery runs later on the refresh loop, so a
	// discovered id is always "unknown" when the check runs — which is why the
	// live config carries the note "OpenRouter's discovered models are not [lane
	// members] ... pin those by name".
	//
	// The two alternatives both make membership a NAME, and a name is exactly
	// what keeps disappearing on a roster with `refresh: true`. Tolerating
	// unknown names handles churn by going quiet, which is indistinguishable
	// from a typo; having the UI rewrite `lanes:` on every refresh puts
	// operational state in the document, which is what Pause refused to do. A
	// selector says what is WANTED, so churn stops being an event to handle.
	Provider string `yaml:"provider,omitempty"`

	// Server scopes a selector to ONE host. Without it, "the same model" on two
	// hosts is one undifferentiated pool, and a lane cannot express the thing
	// lanes exist for: try the local copy first, fall to the attached box, fall
	// to a paid remote. A local Qwen and a remote Qwen are different backends
	// with different latency, cost and failure modes — collapsing them makes
	// the fallback ladder meaningless.
	//
	// Combines with Provider: both set means both must match.
	Server string `yaml:"server,omitempty"`

	// Device scopes further, to models drawing on one memory pool of that host
	// (gpu0, gpu1, system). Two cards on one box are not interchangeable — a
	// 5090 and a 3080 differ by 3x in bandwidth — so "the local copy" is
	// sometimes a per-DEVICE statement, not a per-host one.
	Device string `yaml:"device,omitempty"`

	// MinQuality drops contributed models below this rank, so a selector does
	// not have to accept everything a provider happens to publish.
	MinQuality float64 `yaml:"minQuality,omitempty"`
}

// IsSelector reports whether this member resolves against the roster rather
// than naming one model. Any scoping field makes it one.
func (lm LaneMember) IsSelector() bool {
	return lm.Model == "" && (lm.Provider != "" || lm.Server != "" || lm.Device != "")
}

// matches reports whether a model satisfies every scope this selector declares.
// Unset fields do not constrain, so `{provider: openrouter}` still means "all of
// that provider's" and `{server: box1}` means "everything hosted here".
func (lm LaneMember) matches(m Model) bool {
	if lm.Provider != "" && m.ProviderName != lm.Provider {
		return false
	}
	if lm.Server != "" && m.Server != lm.Server {
		return false
	}
	if lm.Device != "" {
		if _, ok := m.RAMUsage[lm.Device]; !ok {
			return false
		}
	}
	return m.Quality >= lm.MinQuality
}

// selectorMembers expands one selector into concrete candidates.
//
// Ordered by quality descending, then name, so the lane's walk is deterministic
// across restarts and across a roster that gained or lost entries — an
// expansion whose order depended on map iteration would reshuffle the fallback
// ladder on every boot.
func (c *Config) selectorMembers(lm LaneMember) []Candidate {
	var out []Candidate
	add := func(name string, m Model) {
		if m.Disabled || !lm.matches(m) {
			return
		}
		out = append(out, Candidate{Name: name, Model: m, Sticky: lm.Sticky})
	}
	for name, m := range c.Models {
		add(name, m)
	}
	c.mu.RLock()
	for name, m := range c.discovered {
		if _, declared := c.Models[name]; !declared {
			add(name, m)
		}
	}
	c.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Model.Quality != out[j].Model.Quality {
			return out[i].Model.Quality > out[j].Model.Quality
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// UnmarshalYAML lets a member be a scalar model name or the object form.
func (lm *LaneMember) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		lm.Model = n.Value
		return nil
	}
	type raw LaneMember // avoid recursion
	var r raw
	if err := n.Decode(&r); err != nil {
		return err
	}
	*lm = LaneMember(r)
	return nil
}

// Candidate is one resolved serving option for a served name: the model, its
// name (process identity + audit key), and an optional lane-member sticky
// override applied when this candidate is loaded via the lane.
type Candidate struct {
	Name   string
	Model  Model
	Sticky *Sticky // nil → the model's own sticky applies

	// Credential is the account this candidate forwards with, when its provider
	// declares more than the implicit one. nil means "the model's proxy as
	// written" — every model that predates credentials, and every provider that
	// declares none.
	//
	// One served name expands to one candidate PER credential, which is what
	// makes several accounts of one provider a fallback ladder rather than
	// several served names: the walk already skips a candidate with no budget,
	// so the selector picks whichever account can still pay.
	Credential *Credential
}

// ProcKey is this candidate's process identity. Credential-backed candidates
// must not share one: they are distinct upstreams (different auth, different
// budget), and collapsing them would make the second one reuse the first's
// connection and quota.
func (c Candidate) ProcKey() string {
	if c.Credential == nil {
		return c.Name
	}
	return c.Name + "@" + c.Credential.Name
}

// QuotaKey is the budget identity to gate and charge this candidate against.
//
// A credential-backed candidate keys on its CREDENTIAL, because that is the
// level a provider actually meters: one API key's spend is one budget, however
// many of its models you route to. Keying on the served model instead splits a
// single key's quota across N discovered models and lets a per-model cap
// multiply — 12 models x $200 is a $2,400 ceiling, not a $200 one.
func (c Candidate) QuotaKey() string {
	if c.Credential == nil {
		return c.Name
	}
	return c.Credential.ScopeKey(c.Model.ProviderName)
}

// GlobalScopeKey is the budget identity of the whole box.
const GlobalScopeKey = "*"

// ProviderScopeKey is a provider's joint budget across all its credentials.
func ProviderScopeKey(provider string) string { return "prov:" + provider }

// IsProviderScope reports whether scope is a provider's own budget.
func IsProviderScope(scope string) bool { return strings.HasPrefix(scope, "prov:") }

// QuotaScopes lists every budget this candidate is charged against and gated
// on, narrowest first.
//
// A request consumes from ALL of them and is refused if ANY is exhausted,
// which is what makes the cascade a cascade rather than four independent
// counters: a credential under its own cap still cannot spend past its
// provider's, and nothing can spend past the box's.
//
// Only scopes that EXIST are returned — a config declaring no global limit does
// not get a global counter — so the cost is proportional to what was asked for.
func (c Candidate) QuotaScopes(cfg *Config) []string {
	out := []string{c.Name} // the model's own budget, which predates all of this
	if c.Credential != nil {
		out = append(out, c.Credential.ScopeKey(c.Model.ProviderName))
		if cfg != nil && c.Model.ProviderName != "" {
			if ext, ok := cfg.Extensions[c.Model.Extension]; ok {
				if pv, ok := ext.Providers[c.Model.ProviderName]; ok && len(pv.Limits) > 0 {
					out = append(out, ProviderScopeKey(c.Model.ProviderName))
				}
			}
		}
	}
	if cfg != nil && len(cfg.Limits) > 0 {
		out = append(out, GlobalScopeKey)
	}
	return out
}

// Target resolves where this candidate forwards, with its credential's headers
// merged over the provider's shared ones.
func (c Candidate) Target() (*ProxyTarget, error) {
	t, err := c.Model.ProxyTarget()
	if err != nil || c.Credential == nil {
		return t, err
	}
	merged := *t
	merged.Headers = c.Credential.ResolvedHeaders(t.Headers)
	if cmd := c.Credential.AuthTokenCommand; cmd != "" {
		merged.AuthTokenCommand = cmd
	}
	return &merged, nil
}

// expandCredentials turns one candidate into one per declared credential,
// leaving it untouched when its provider declares none. Order follows the
// config so the walk is deterministic.
func (c *Config) expandCredentials(in []Candidate) []Candidate {
	out := make([]Candidate, 0, len(in))
	for _, cand := range in {
		ext, ok := c.Extensions[cand.Model.Extension]
		if !ok || cand.Model.ProviderName == "" {
			out = append(out, cand)
			continue
		}
		pv, ok := ext.Providers[cand.Model.ProviderName]
		if !ok || len(pv.Credentials) == 0 {
			out = append(out, cand)
			continue
		}
		for i := range pv.Credentials {
			cr := pv.Credentials[i]
			// A credential that did not see this model in its own catalogue
			// cannot serve it; offering it would route a request to a 404.
			if !c.discoveredServableBy(cand.Name, cr.Name) {
				continue
			}
			dup := cand
			dup.Credential = &cr
			// No second gate here. There used to be one — a discovered model on
			// an approvalRequired credential needed a recorded yes — and it is
			// gone with the approval queue: a model is contributed by a filter
			// the operator wrote or by a selection the operator made, and both
			// are already the decision. Asking again afterwards was asking
			// twice.
			out = append(out, dup)
		}
	}
	return out
}

// ResolveServed maps a request's served name to its ordered candidates: a lane
// name yields its members (fallback allowed), a model name yields exactly that
// model (pinned). Unknown lane members are skipped (Validate rejects them at
// load; skipping keeps a hand-built Config safe).
//
// A DISABLED model is skipped on every branch below, which is what makes
// `disabled` mean what it says rather than "mostly unreachable". Resolution is
// the single funnel every serving path goes through — the request path, the
// lane walk, /v1/realtime, count_tokens, the model listing's lane expansion —
// so closing it here closes all of them, and a route added later inherits the
// rule instead of having to remember it.
//
// Skipped, not refused: a lane whose top rung is disabled falls through to the
// next one exactly as it would if that rung had never been written down, which
// is the point of taking something out of the setup. A model named DIRECTLY
// resolves to nothing — see DisabledServed for the answer a caller gets.
// laneCandidates is a lane's ladder. laneName is the lane's key; requested is
// the name the caller sent, which differs from it only for a template lane.
func (c *Config) laneCandidates(laneName string, lane Lane, requested string) ([]Candidate, bool) {
	cands := make([]Candidate, 0, len(lane.Members))
	for _, mem := range lane.Members {
		if mem.IsSelector() {
			// Explicit members keep their exact declared position; a
			// selector expands in place, so the two forms compose in one
			// ordered ladder rather than competing.
			cands = append(cands, c.selectorMembers(mem)...)
			continue
		}
		m, ok := c.Models[mem.Model]
		if !ok || m.Disabled {
			continue
		}
		name := mem.Model
		// In a template lane, a template member serves the id the caller
		// asked for: `claude-*` → [claude-sub-*, chat] sends claude-opus-5-5
		// to Anthropic as claude-opus-5-5.
		if requested != laneName && strings.Contains(name, "*") {
			name = requested
		}
		cands = append(cands, Candidate{Name: name, Model: m, Sticky: mem.Sticky})
	}
	// Models placed INTO this lane by a selection join after its declared
	// members, at the priority chosen when they were placed. Declared
	// membership is an operator's explicit ladder and keeps the front of
	// it; a selection is a later, per-model addition rather than a
	// reordering of what was written down.
	cands = append(cands, c.selectedLaneMembers(laneName)...)
	// A virtual extension's pool joins the same way, at the priority the
	// pool declares. This is what makes `model: "free"` mean "try the free
	// tier" rather than naming one provider's model.
	cands = append(cands, c.virtualLaneMembers(laneName)...)
	return c.expandCredentials(cands), len(cands) > 0
}

func (c *Config) ResolveServed(served string) ([]Candidate, bool) {
	if lane, ok := c.Lanes[served]; ok {
		return c.laneCandidates(served, lane, served)
	}
	if m, ok := c.Models[served]; ok {
		if m.Disabled {
			// Return, do NOT fall through to the branches below. An exact model
			// hit is authoritative, and continuing would let a glob template or
			// a bare-name match re-serve the very name just taken out of the
			// setup, under a definition the operator never pointed it at.
			return nil, false
		}
		return c.expandCredentials([]Candidate{{Name: served, Model: m}}), true
	}
	// An alias is a declared, exact, hand-written name, so it outranks both a
	// discovered id and a glob. It yields the CANONICAL name, not the requested
	// one, so residency and metrics stay on one id — see Model.Aliases.
	//
	// Linear over Models rather than a prebuilt index: Validate guarantees at
	// most one model claims any given alias, the map is small and static after
	// load, and the glob branch below already walks it. An index here would need
	// invalidating against discovery for no measurable gain.
	for canonical, m := range c.Models {
		if slices.Contains(m.Aliases, served) {
			if m.Disabled {
				return nil, false // same reason as the exact hit above
			}
			return c.expandCredentials([]Candidate{{Name: canonical, Model: m}}), true
		}
	}
	// Discovered models sit between the declared set and the glob templates: a
	// hand-written model still wins, but a concrete discovered id beats a
	// wildcard that merely happens to match it.
	c.mu.RLock()
	dm, dok := c.discovered[served]
	c.mu.RUnlock()
	if dok {
		// A discovered model carries `disabled` when the provider's discover
		// template sets it — a filter that contributes a whole catalogue as
		// disabled, which is the only way a model with no authored entry can
		// hold the flag.
		if dm.Disabled {
			return nil, false
		}
		return c.expandCredentials([]Candidate{{Name: served, Model: dm}}), true
	}
	// Template lanes: a lane key containing '*' is a glob pattern, checked
	// before template models — a lane is the more deliberate statement (a
	// ladder, not one forwarding rule). This is what lets Claude Code keep its
	// own model names: lane `claude-*` → [an Anthropic template, a local
	// model] serves every Claude id from Anthropic and falls back locally.
	lanePatterns := make([]string, 0)
	for name := range c.Lanes {
		if strings.Contains(name, "*") {
			lanePatterns = append(lanePatterns, name)
		}
	}
	sort.Strings(lanePatterns)
	for _, p := range lanePatterns {
		if globMatch(p, served) {
			return c.laneCandidates(p, c.Lanes[p], served)
		}
	}
	// Template models: a model key containing '*' is a glob pattern. When no
	// exact model or lane matches, a served name matching a pattern resolves to
	// that template — but the Candidate keeps the REQUESTED name (so metrics,
	// residency, and audit log the concrete id), and since a pure-proxy
	// template leaves ProxyTarget.Model empty, the requested id forwards to the
	// upstream unchanged and the provider's own model matrix validates it.
	// e.g. "claude-opus-*" catches every dated Opus variant without enumeration.
	// Deterministic by sorted pattern key when several could match.
	patterns := make([]string, 0)
	for name := range c.Models {
		if strings.Contains(name, "*") {
			patterns = append(patterns, name)
		}
	}
	sort.Strings(patterns)
	for _, p := range patterns {
		if globMatch(p, served) {
			// A disabled template takes its whole family out at once — every
			// dated Opus variant, not one spelling of one. That is what
			// disabling the entry that DEFINES them has to mean; skipping to
			// the next pattern would serve the family from a template the
			// operator did not disable and never chose for it.
			if c.Models[p].Disabled {
				return nil, false
			}
			return c.expandCredentials([]Candidate{{Name: served, Model: c.Models[p]}}), true
		}
	}
	// Bare-name precedence, LAST. Nothing explicit recognised this name, so the
	// remaining question is whether some provider offers an id spelled that way
	// unprefixed — `Qwen3.8-27B` for `local-Qwen3.8-27B`. Highest precedence
	// wins; local claims highest by default, so a name that is both local and
	// remote goes to the process already running on this box.
	//
	// It resolves to the CANONICAL served name, like an alias does, so
	// residency, metrics and quota all stay on one id rather than splitting
	// between the prefixed and bare spellings of one model.
	if canonical, ok := c.resolveBare(served); ok {
		if m, ok := c.Models[canonical]; ok && !m.Disabled {
			return c.expandCredentials([]Candidate{{Name: canonical, Model: m}}), true
		}
	}
	return nil, false
}

// DisabledServed reports whether a served name resolves to nothing BECAUSE the
// setup disabled it, rather than because nothing by that name exists.
//
// The distinction is the whole answer a caller gets. ResolveServed returns the
// same (nil, false) for both, because every ladder path wants a disabled rung
// to behave exactly like an absent one; this is what lets the one place that
// has to explain itself — the 404 — say which it was. "unknown model
// groq-gpt-oss-120b" sends an operator hunting for a typo in a name that is
// spelled correctly and sitting in their config.
//
// True for a disabled model by name or by alias, and for a lane whose every
// rung is disabled — a lane emptied that way is not an unknown lane.
func (c *Config) DisabledServed(served string) bool {
	if lane, ok := c.Lanes[served]; ok {
		if cands, ok := c.ResolveServed(served); ok && len(cands) > 0 {
			return false
		}
		// Declared members only. A rung a selector or a pool stopped
		// contributing is churn, not a decision, and calling that "disabled"
		// would blame the operator for the provider's catalogue.
		any := false
		for _, mem := range lane.Members {
			m, ok := c.Models[mem.Model]
			if !ok {
				continue
			}
			if !m.Disabled {
				return false
			}
			any = true
		}
		return any
	}
	if m, ok := c.Models[served]; ok {
		return m.Disabled
	}
	for _, m := range c.Models {
		if slices.Contains(m.Aliases, served) {
			return m.Disabled
		}
	}
	return false
}

// globMatch reports whether s matches a '*'-wildcard pattern (each '*' matches
// any run, including empty). Plain byte matching — no path/slash semantics, so
// it works on model ids like "claude-opus-5" and "vendor/model-name" alike.
func globMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s // no wildcard → exact
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}

// ConvertConfig governs how attached files (currently PDFs) in a chat request are
// ingested before reaching the model. Resolved per request as built-in defaults →
// global `convert:` → the model's `convert:`, each field overriding the last.
// Zero/empty fields inherit; OCR is a pointer so a model can force it false.
// SamplingProfile is one mode's sampler, as the model's own card states it.
//
// Every field is a POINTER because 0 is a meaningful value for most of them —
// temperature 0 is greedy, presencePenalty 0 is off, minP 0 is off — and a plain
// float could not tell "the operator set it to 0" from "the operator said
// nothing". An unset field is never sent, which is what lets a caller keep
// control of the knobs the config has no opinion about.
type SamplingProfile struct {
	Temperature      *float64 `yaml:"temperature,omitempty"`
	TopP             *float64 `yaml:"topP,omitempty"`
	TopK             *int     `yaml:"topK,omitempty"`
	MinP             *float64 `yaml:"minP,omitempty"`
	PresencePenalty  *float64 `yaml:"presencePenalty,omitempty"`
	FrequencyPenalty *float64 `yaml:"frequencyPenalty,omitempty"`
	RepeatPenalty    *float64 `yaml:"repeatPenalty,omitempty"`
}

// Empty reports whether this profile would send nothing.
func (p SamplingProfile) Empty() bool {
	return p.Temperature == nil && p.TopP == nil && p.TopK == nil && p.MinP == nil &&
		p.PresencePenalty == nil && p.FrequencyPenalty == nil && p.RepeatPenalty == nil
}

// SamplingConfig carries the per-MODE samplers for one model.
//
// It exists because a reasoning model has two right answers and the server flag
// can only hold one. Qwen3.8's card, for instance, asks for temperature 1.0 /
// top_p 0.95 / presence_penalty 0.0 while thinking and 0.7 / 0.80 / 1.5 while
// not — so a llama-server launched with one set is running the wrong sampler
// every time a caller flips the mode per request, which llama.cpp lets them do
// (chat_template_kwargs.enable_thinking overrides --reasoning).
//
// That mismatch is invisible: it degrades output, it does not error. Corrallm is
// the only component that knows both which model a request resolved to (after
// aliases, lanes and globs) and what that model's card recommends, which is why
// this lives here and not in each client.
type SamplingConfig struct {
	// Thinking and Instruct are the two modes' profiles. Either may be empty,
	// in which case nothing is substituted for that mode.
	Thinking SamplingProfile `yaml:"thinking,omitempty"`
	Instruct SamplingProfile `yaml:"instruct,omitempty"`

	// Default names the profile to use when the request expresses no opinion
	// about thinking: "instruct" (the zero value) or "thinking". It must match
	// how the backend was actually launched — a model started with
	// `--reasoning off` and a Default of "thinking" would hand every unmarked
	// request the wrong sampler, which is the exact failure this type exists to
	// prevent.
	Default string `yaml:"default,omitempty"`

	// ReasoningBudget bounds thinking as a share of the context the prompt has
	// not already used. Nil (the default) leaves it unrestricted, which is
	// llama.cpp's own default.
	ReasoningBudget *ReasoningBudget `yaml:"reasoningBudget,omitempty"`
}

// ReasoningBudget caps how long a model may think, computed per request rather
// than fixed.
//
// A fixed budget is wrong at both ends of the same model's traffic: a number
// large enough for a short question is most of the window on a 150k-token one,
// and a number safe for the long prompt makes the short one stop mid-thought.
// The proxy is the only place that can size it per request — it knows the
// model's real context (which the caller does not) and it is holding the
// request (which the backend's launch flags are not).
//
// The share is of what is LEFT after the prompt, so the arithmetic also reserves
// the answer by construction: at 0.2, thinking may use a fifth of the remaining
// window and four fifths stay available to answer with. No separate reserve to
// keep in step with it.
type ReasoningBudget struct {
	// FractionOfRemaining is the share of the unused context thinking may take,
	// 0..1. Zero disables the whole feature — an explicit "leave it
	// unrestricted" rather than "budget of nothing", which is what a 0 token
	// budget means to llama.cpp and would end reasoning immediately.
	FractionOfRemaining float64 `yaml:"fractionOfRemaining,omitempty"`
	// Min is the floor below which no budget is set at all.
	//
	// A budget of a few hundred tokens is worse than none: the model stops
	// mid-thought and answers from a truncated reasoning trace, which reads as
	// the model being stupid rather than as a limit being hit. Below this, the
	// request is left unrestricted and the context limit does its own job.
	Min int `yaml:"min,omitempty"`
	// Max caps the share on a very large window, where a fifth of the remaining
	// context can still be more thinking than any answer justifies. 0 = no cap.
	Max int `yaml:"max,omitempty"`
	// AnswerReserve is the room, in tokens, the injected budget leaves for the
	// answer under the request's max_tokens: the budget is lowered so that
	// max_tokens − budget ≥ AnswerReserve. Without it a forced </think> can
	// land on the last token and the reply is empty. 0 = the default
	// (DefaultAnswerReserve); negative = no reserve.
	AnswerReserve int `yaml:"answerReserve,omitempty"`
}

// DefaultAnswerReserve is AnswerReserve when the config leaves it unset.
const DefaultAnswerReserve = 2048

// Reserve is the effective answer reserve in tokens; 0 means none. Nil-safe:
// a model with no budget config still gets the default reserve for the
// check on a caller's own budget.
func (b *ReasoningBudget) Reserve() int {
	switch {
	case b == nil || b.AnswerReserve == 0:
		return DefaultAnswerReserve
	case b.AnswerReserve < 0:
		return 0
	}
	return b.AnswerReserve
}

// ProfileFor returns the profile for a mode: thinking when think is true.
func (s SamplingConfig) ProfileFor(think bool) SamplingProfile {
	if think {
		return s.Thinking
	}
	return s.Instruct
}

// DefaultThinking reports which mode an unmarked request gets.
func (s SamplingConfig) DefaultThinking() bool { return s.Default == "thinking" }

type ConvertConfig struct {
	PDF      string `yaml:"pdf,omitempty"`      // text | vision | off
	DPI      int    `yaml:"dpi,omitempty"`      // rasterization DPI (vision/OCR)
	Quality  int    `yaml:"quality,omitempty"`  // JPEG quality 1–100 (vision)
	Format   string `yaml:"format,omitempty"`   // jpeg | png (vision page images)
	MaxPages int    `yaml:"maxPages,omitempty"` // page cap (vision rasterize / OCR)
	MaxChars int    `yaml:"maxChars,omitempty"` // injected-text cap (text)
	OCR      *bool  `yaml:"ocr,omitempty"`      // OCR fallback for scanned PDFs (text)

	// Audio transcode-in (P35). An STT upload arrives in whatever an OpenAI
	// client had — flac/mp3/mp4/m4a/ogg/wav/webm are all in the API's own
	// documented set — and a backend may read only some of them. These live
	// here rather than in a `transcode:` block of their own because this type
	// IS corrallm's ingestion config: it already resolves defaults → global →
	// per-model through Merge and ConvertFor, and audio needs exactly that
	// resolution. A second block would be a second copy of the same machinery.
	Audio string `yaml:"audio,omitempty"` // on | off (default on)
	// AudioSampleRate is the rate of the WAV a transcode produces. 16 kHz is
	// what every ASR frontend in this class resamples to internally; raise it
	// only for a backend that demonstrably wants more, and know that the bytes
	// scale with it.
	AudioSampleRate int `yaml:"audioSampleRate,omitempty"`
	// AudioMaxSeconds is the most audio corrallm will convert in one request.
	// It is a SIZE bound wearing a duration's clothes: the product is
	// rate x 2 bytes per second, so 1800 s at 16 kHz is 57.6 MB, just inside
	// the 64 MiB cap the STT route already puts on an upload. Exceeding it is
	// refused — with the number — not truncated.
	AudioMaxSeconds int `yaml:"audioMaxSeconds,omitempty"`
}

// DefaultConvert is the built-in base every resolution starts from. Its PDF
// strategy is text; a backend that reads PDFs natively skips conversion
// whatever the strategy (proxy readsPDFNatively).
func DefaultConvert() ConvertConfig {
	on := true
	return ConvertConfig{PDF: "text", DPI: 200, Quality: 85, Format: "jpeg", MaxPages: 20, MaxChars: 400000, OCR: &on,
		Audio: "on", AudioSampleRate: 16000, AudioMaxSeconds: 1800}
}

// Merge returns c with the set (non-zero) fields of over applied on top.
func (c ConvertConfig) Merge(over ConvertConfig) ConvertConfig {
	if over.PDF != "" {
		c.PDF = over.PDF
	}
	if over.DPI != 0 {
		c.DPI = over.DPI
	}
	if over.Quality != 0 {
		c.Quality = over.Quality
	}
	if over.Format != "" {
		c.Format = over.Format
	}
	if over.MaxPages != 0 {
		c.MaxPages = over.MaxPages
	}
	if over.MaxChars != 0 {
		c.MaxChars = over.MaxChars
	}
	if over.OCR != nil {
		c.OCR = over.OCR
	}
	if over.Audio != "" {
		c.Audio = over.Audio
	}
	if over.AudioSampleRate != 0 {
		c.AudioSampleRate = over.AudioSampleRate
	}
	if over.AudioMaxSeconds != 0 {
		c.AudioMaxSeconds = over.AudioMaxSeconds
	}
	return c
}

// OCREnabled reports whether the OCR fallback is on (defaults to true if unset).
func (c ConvertConfig) OCREnabled() bool { return c.OCR == nil || *c.OCR }

// AudioEnabled reports whether the STT transcode-in layer may act.
//
// Unset reads as ON, and that is safe rather than presumptuous: the layer
// cannot fire on a backend that has not declared which audio formats it
// ingests, so "on" against today's config converts nothing at all. The switch
// exists for the operator who has declared a restriction and would still
// rather see the backend's own refusal than have corrallm intervene.
func (c ConvertConfig) AudioEnabled() bool { return !strings.EqualFold(c.Audio, "off") }

// ConvertFor resolves the effective ingestion config for a served name: the
// global default overridden by the model's own block. A lane inherits its
// first (top-preference) member's block — conversion happens once, before the
// member walk, so the primary member's needs win.
func (c *Config) ConvertFor(global ConvertConfig, served string) ConvertConfig {
	eff := global
	name := served
	if lane, ok := c.Lanes[served]; ok && len(lane.Members) > 0 {
		name = lane.Members[0].Model
	}
	m, ok := c.Models[name]
	if !ok {
		// An alias names its canonical model, so it gets that model's block
		// (callers reach Swift as local-Qwen3.8-27B). Validate guarantees at
		// most one model claims any alias.
		for _, cand := range c.Models {
			if slices.Contains(cand.Aliases, name) {
				m, ok = cand, true
				break
			}
		}
	}
	if ok && m.Convert != nil {
		eff = eff.Merge(*m.Convert)
	}
	return eff
}

// Sticky keeps a model warm after last use and resists eviction (residency, P4).
type Sticky struct {
	TTL       string `yaml:"ttl,omitempty"`
	EvictCost string `yaml:"evictCost,omitempty"` // low | medium | high

	// IdleUnload unloads a backend that has gone quiet for this long, without
	// waiting for anything else to want its memory.
	//
	// TTL alone does NOT do this. TTL is an eviction PRIORITY — sortVictims
	// puts ttl-expired processes at the front of the queue — so a model whose
	// TTL lapsed hours ago stays resident until some other model needs the
	// card. That is deliberate and mostly right: holding weights in VRAM costs
	// a couple of watts, and unloading a model that is requested again a minute
	// later pays an unload AND a cold load for nothing.
	//
	// What it costs is LATENCY PLACEMENT. When the next model finally does need
	// the card, its first request pays eviction plus cold load serially. Setting
	// idleUnload moves the eviction to a moment when nobody is waiting.
	//
	// Empty = never (the pre-existing behaviour). A value at or below TTL is
	// honoured with a warning: the backend unloads before the eviction ordering
	// ever consults its TTL, which makes the TTL moot rather than wrong.
	IdleUnload string `yaml:"idleUnload,omitempty"`

	// KeepWarm keeps the model resident but kickable. It is NOT persistent:
	// the model is still an eviction victim under capacity pressure, and
	// `corrallm backend restart` and an explicit unload still work. What it
	// adds is the way back: when the backend is down (evicted, crashed, failed
	// to start), corrallm starts it again as soon as it fits in the FREE
	// capacity of its server, without evicting anything, instead of waiting
	// for the next request to pay the cold load. Boot preloads it the same way.
	//
	// An explicit unload (API, `corrallm unload`, unload-all) stops the
	// respawns until a request loads the model again or the config reloads.
	// Eviction and crashes do not; crashes back off exponentially.
	//
	// Exclusive with IdleUnload (Validate refuses both): one says "unload when
	// quiet", the other "come back when down", and together they would unload
	// and respawn the model every idle period.
	KeepWarm bool `yaml:"keepWarm,omitempty"`
}

// validate checks the combinations a sticky block must not have. where names
// the owner for the message ("model \"x\"").
func (s *Sticky) validate(where string) error {
	if s == nil {
		return nil
	}
	if s.KeepWarm && s.IdleUnload != "" {
		return fmt.Errorf("%s: sticky.keepWarm and sticky.idleUnload are exclusive (keepWarm respawns what idleUnload unloads); set one", where)
	}
	return nil
}

// MaxQuality returns the highest Quality among the candidates (0 if none/unset)
// — the top of a served name's quality ladder (P7).
func MaxQuality(cands []Candidate) float64 {
	top := 0.0
	for _, c := range cands {
		if c.Model.Quality > top {
			top = c.Model.Quality
		}
	}
	return top
}

// Capability is the flat label for what a backend cost-class `type` serves. It
// is DERIVED from TypeIO (see iomodality.go) rather than pattern-matched here:
// the inputs/outputs pair is the real model and this string is a name for a
// point in it, kept because /v1/models, the dashboard, the bench runner and
// this config's own readers all speak it.
//
// One thing IO does not carry, and it is the reason this is not a pure
// function of TypeIO: DELIVERY. audio.stt and audio.realtime are the same IO
// (audio in, text out) served over batch HTTP and a WebSocket, so the split
// between them is a fact about the route, not about the media — checked first,
// and visible here rather than smuggled into a modality name.
func Capability(typ string) string {
	t := strings.ToLower(typ)
	if strings.Contains(t, "realtime") {
		return "audio.realtime"
	}
	return TypeIO(t).capability()
}

// ModelCapability is a served model's capability, inferred from its cost type.
func ModelCapability(m Model) string {
	return Capability(m.Type)
}

// Swap is the measured cost of loading a backend (residency input, P4). P6 adds
// LoadWatts so the load's energy can be priced (loadSeconds × loadWatts → $);
// absent, only its latency feeds scheduling.
type Swap struct {
	LoadSeconds float64 `yaml:"loadSeconds,omitempty"`
	LoadWatts   float64 `yaml:"loadWatts,omitempty"`
}

// PriorityGroup is the single policy unit (fairshare + saturation behavior).
type PriorityGroup struct {
	Weight        int               `yaml:"weight,omitempty"`
	ShareCurrency string            `yaml:"shareCurrency,omitempty"` // requests | dwell | cost
	Interruptible bool              `yaml:"interruptible,omitempty"`
	OnSaturated   map[string]Stage  `yaml:"onSaturated,omitempty"` // backend type → stage policy
	Limits        map[string]string `yaml:"limits,omitempty"`      // group-wide TCO caps
	// AcceptDegrade opts the group into quality-degrade fall-through (P7): when
	// set, the group may be served by lower-quality backends in the model's list
	// (down to QualityFloor). Default false → the group is served only by the
	// model's highest-quality tier; below that it backs off (reject/queue) rather
	// than be served a worse model.
	AcceptDegrade bool `yaml:"acceptDegrade,omitempty"`
	// QualityFloor is the lowest backend quality the group will accept when it
	// does degrade (0 = no floor). Ignored unless AcceptDegrade is set.
	QualityFloor float64 `yaml:"qualityFloor,omitempty"`
	// PreferResident makes the group best-effort against what is already loaded:
	// among the backends it accepts (quality-wise), any that are currently
	// resident (a warm process) are tried first, in quality order, before any
	// cold-load candidate. Only when no accepted backend is resident does it fall
	// to the normal quality-first cold-load ladder. Keeps a latency-sensitive lane
	// (a concierge) on whatever chat model is hot instead of cold-loading a bigger
	// one and re-hogging the box. Independent of AcceptDegrade (though pairing them
	// is what lets the lane ride a degraded-but-resident tier).
	PreferResident bool `yaml:"preferResident,omitempty"`
}

// AcceptsQuality reports whether the group may be served by a backend of quality
// q, given the model's top-tier quality. A non-degrading group accepts only the
// top tier; a degrading group accepts down to its QualityFloor (P7).
func (g PriorityGroup) AcceptsQuality(q, topQuality float64) bool {
	// A model's own top tier is always acceptable — the floor only gates
	// degrading BELOW the best when a better tier exists. Without this, a group
	// with QualityFloor>0 rejects any model whose whole ladder sits under the
	// floor (e.g. audio backends default to quality 0), emptying the walk →
	// "no backend available".
	if q >= topQuality {
		return true
	}
	if !g.AcceptDegrade {
		return false // no degrade → only the top tier
	}
	return q >= g.QualityFloor // degrade down to the floor
}

// EffectiveWeight returns the group's fairshare weight, defaulting to 1.
func (g PriorityGroup) EffectiveWeight() int {
	if g.Weight > 0 {
		return g.Weight
	}
	return 1
}

// StageFor returns the saturation stage for a backend type, falling back to the
// group's "default" stage, then to a reject stage if neither is declared.
func (g PriorityGroup) StageFor(backendType string) Stage {
	if s, ok := g.OnSaturated[backendType]; ok && !s.IsZero() {
		return s
	}
	if s, ok := g.OnSaturated["default"]; ok && !s.IsZero() {
		return s
	}
	return Stage{Reject: true}
}

// UnknownKeyPolicy governs callers whose key is not in Keys.
type UnknownKeyPolicy struct {
	// Allow, when explicitly false, refuses an unrecognized key outright
	// instead of serving it in the fallback group. Default TRUE: corrallm has
	// always accepted any key, and flipping that by omission would lock out
	// every caller on an upgrade.
	Allow *bool `yaml:"allow,omitempty"`
	// Group is where an unrecognized caller lands. Empty = "default".
	Group string `yaml:"group,omitempty"`
}

// Allowed reports whether an unrecognized key may be served.
func (p UnknownKeyPolicy) Allowed() bool { return p.Allow == nil || *p.Allow }

// FallbackGroup is the group an unrecognized caller resolves to.
func (p UnknownKeyPolicy) FallbackGroup() string {
	if p.Group != "" {
		return p.Group
	}
	return "default"
}

// ResolveGroup maps a caller key to its priority group. An empty/unknown key, or
// a key whose group is absent, resolves to the UnknownKeys fallback group
// ("default" unless configured), synthesized as weight-1 reject-on-saturation
// if the config omits it.
//
// Recognized reports whether the key was actually in Keys, so a caller can tell
// "assigned to this group" from "fell through to it" — the distinction the
// enrollment UI is built on, and one this function used to erase.
func (c *Config) ResolveGroup(key string) (name string, g PriorityGroup) {
	name, g, _ = c.resolveGroup(key)
	return name, g
}

// ResolveGroupRecognized is ResolveGroup plus whether the key was configured.
func (c *Config) ResolveGroupRecognized(key string) (string, PriorityGroup, bool) {
	return c.resolveGroup(key)
}

func (c *Config) resolveGroup(key string) (name string, g PriorityGroup, recognized bool) {
	cr := c.ResolveCaller(key)
	return cr.GroupName, cr.Group, cr.Recognized
}

// Caller is one request's resolved identity: who is asking, at which weighting,
// and whether it got the weighting it wanted.
type Caller struct {
	// Key is the caller identity with any group suffix removed. This is what
	// cost and usage attribute to: a key that can run in three groups is still
	// one tenant, and a rollup keyed on the raw credential would split its spend
	// across three rows and answer "what did this caller cost" with a third of it.
	Key string
	// GroupName is the priority group actually used.
	GroupName string
	// Group is that group's configuration.
	Group PriorityGroup
	// Requested is the group the credential asked for, empty if it named none.
	Requested string
	// Denied is true when a group was requested and refused. The request still
	// runs — in the key's default group — because failing a request outright
	// over a weighting is worse than serving it at the weight the key is
	// entitled to. Recorded so a caller asking for what it may not have is
	// visible rather than silently downgraded forever.
	Denied bool
	// Recognized reports whether the base key was actually in Keys.
	Recognized bool
	// Parent is set when Key is a child key (POST /v1/keys): the configured
	// key it was minted by, whose policy — group, escalation, thinking,
	// credential allowlists — it runs under. Key stays the child, so its
	// requests are recorded and charged as its own.
	Parent string
	// Disabled is true when the policy this caller runs under says it is
	// switched off. It carries the PARENT's answer for a child key: a child
	// runs as its parent, so switching the parent off stops everything it
	// minted, which is the only reading that cannot be worked around by
	// minting another key.
	Disabled bool
	// ZDR is true when the key, or the key that minted it, is marked zdr
	// (P86). A child ORs its own flag onto its parent's: it cannot turn its
	// parent's off.
	ZDR bool
}

// PolicyKey is the key whose configured policy applies: the parent for a
// child key, else the key itself.
func (c Caller) PolicyKey() string {
	if c.Parent != "" {
		return c.Parent
	}
	return c.Key
}

// IssuedKey is what caller resolution needs of a key minted at runtime
// (child_key): the key that minted it, or "" for one an admin issued, which
// runs under its own Policy instead of a parent's.
type IssuedKey struct {
	Parent string
	Policy KeyPolicy
}

// ResolveCallerWith is ResolveCaller for a box that also has minted keys.
// issued reports a minted key. A child resolves exactly as its parent (with
// the same `:group` suffix) would, then carries the child as Key; an
// admin-issued key resolves under its own policy, as a configured key would.
func (c *Config) ResolveCallerWith(cred string, issued func(key string) (IssuedKey, bool)) Caller {
	base, group := cred, ""
	ik, ok := issued(cred)
	if !ok {
		if b, g := splitGroup(cred); g != "" {
			if k, found := issued(b); found {
				base, group, ik, ok = b, g, k, true
			}
		}
	}
	if !ok {
		return c.ResolveCaller(cred)
	}
	if ik.Parent == "" {
		return c.resolvePolicy(Caller{Key: base, Requested: group, Recognized: true}, ik.Policy)
	}
	as := ik.Parent
	if group != "" {
		as += GroupSeparator + group
	}
	var cr Caller
	if pk, found := issued(ik.Parent); found && pk.Parent == "" {
		cr = c.resolvePolicy(Caller{Key: ik.Parent, Requested: group, Recognized: true}, pk.Policy)
	} else {
		cr = c.ResolveCaller(as)
	}
	cr.Key, cr.Parent = base, ik.Parent
	cr.ZDR = cr.ZDR || ik.Policy.ZDR // the parent's ZDR, plus the child's own
	return cr
}

// ResolveCaller maps a credential — optionally carrying a `:group` suffix — to
// the identity and weighting it runs as.
//
// The whole credential is tried as a key FIRST. A key that literally contains
// the separator must keep resolving to itself, so adding this cannot change
// what any existing credential means.
func (c *Config) ResolveCaller(cred string) Caller {
	cr := Caller{Key: cred}

	pol, known := c.Keys[cred]
	if !known {
		// Not a key as written — try it as key + group.
		if base, g := splitGroup(cred); g != "" {
			if bp, ok := c.Keys[base]; ok {
				cr.Key, cr.Requested, pol, known = base, g, bp, true
			}
		}
	}
	cr.Recognized = known
	return c.resolvePolicy(cr, pol)
}

// resolvePolicy fills cr's group from the policy it runs under.
func (c *Config) resolvePolicy(cr Caller, pol KeyPolicy) Caller {
	cr.Disabled = pol.Disabled
	cr.ZDR = pol.ZDR
	cr.GroupName = pol.Group
	if cr.GroupName == "" {
		cr.GroupName = c.UnknownKeys.FallbackGroup()
	}
	// Escalate only where the key is permitted AND the group actually exists.
	// An unknown group name is a config typo, and honouring it would resolve to
	// a synthesized weight-1 group — quietly WORSE than what the caller already
	// had, which is the opposite of what it asked for.
	if cr.Requested != "" {
		_, exists := c.PriorityGroups[cr.Requested]
		if exists && pol.Permits(cr.Requested) {
			cr.GroupName = cr.Requested
		} else {
			cr.Denied = true
		}
	}

	if grp, ok := c.PriorityGroups[cr.GroupName]; ok {
		cr.Group = grp
		return cr
	}
	cr.GroupName = c.UnknownKeys.FallbackGroup()
	cr.Group = PriorityGroup{Weight: 1}
	return cr
}

var thermalWarn sync.Once

// Load reads and parses the corrallm YAML config at path. A missing file yields
// an empty (valid) config so the proxy can boot with env-only configuration.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if len(c.Include) > 0 {
		// REFUSED, not merged. `include:` existed to protect a hand-written file
		// from the daemon's rewrites — "a generated file included from here is
		// machine-owned end to end, and the hand-written file stays
		// hand-written". Config lives in the database now, so there is no
		// rewrite to protect anything from, and honouring an include would pull
		// in a file that the import then stores as if it had been written
		// inline. Flatten it and import once.
		return nil, fmt.Errorf("config %s: include: is no longer supported — config lives in the database now, "+
			"so there is no file being rewritten to protect. Merge the included file(s) %v into this one and import again",
			path, c.Include)
	}
	if err := c.Finalize(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, nil
}

// Finalize turns a PARSED config into a usable one: resolve, then validate.
//
// Exported because the config no longer arrives only from a file. Whatever the
// source — YAML on disk, or the normalized tables — the same resolution has to
// run before the same rules judge the result, and two copies of this sequence
// is how the two sources start disagreeing about what a valid config is.
//
// Order matters: resolution fills in cmd/server/proxy from an extension, and
// the model rules ("cmd set but no server") must judge the RESOLVED model, not
// the sparse one the author wrote.
func (c *Config) Finalize() error {
	if c.Thermal != nil {
		thermalWarn.Do(func() {
			slog.Warn("config `thermal:` is no longer used (room heat, weather and BTU accounting were removed); it is ignored and dropped on the next save")
		})
		c.Thermal = nil
	}
	// Before resolution and validation, because it reads the credential
	// allowlists that neither touches and rewrites key policies that Validate
	// would otherwise judge twice over (keycred.go).
	c.MigrateCredentialAllowlists()
	c.projectFirstPlacement()
	if err := c.resolveExtensions(); err != nil {
		return err
	}
	// After resolution: the migration asks which providers are remote.
	c.MigrateKeyAccess()
	return c.Validate()
}

// resolveExtensions copies each extension's lifecycle fields onto the models it
// provides, so everything downstream sees an ordinary spawned model. Sharing is
// expressed by ProcKey, not by these fields.
// projectFirstPlacement mirrors placement[0] onto the legacy model fields.
//
// Ninety-odd call sites still read Model.Cmd/Server/Proxy/RAMUsage, and they
// are the whole runtime: admission, residency, target resolution,
// reconciliation. Until those are placement-aware, a model written with a
// placements: list would validate and then fail to serve — Server would be
// empty, so it would be treated as a pure proxy with no local process.
//
// Projecting the first placement makes the new syntax work TODAY for the
// single-placement case, which is every existing config re-expressed. More than
// one placement is refused in Validate rather than silently serving only the
// first, because a config that says two boxes and quietly uses one is worse
// than a config that will not load.
func (c *Config) projectFirstPlacement() {
	for name, m := range c.Models {
		// Only a single-placement model projects. With several, the runtime
		// CHOOSES per load (proc.selectPlacement) and projecting one of them
		// onto the model would make read surfaces claim a placement that a
		// given request never used.
		if len(m.Placements) != 1 {
			continue
		}
		p := m.PlacementList()[0]
		m.Server = p.Server
		m.Cmd = p.Cmd
		m.Proxy = p.Proxy
		if len(p.RAMUsage) > 0 {
			m.RAMUsage = p.RAMUsage
		}
		if p.MaxConcurrent > 0 {
			m.MaxConcurrent = p.MaxConcurrent
		}
		if p.ContextPerRequest > 0 {
			m.ContextPerRequest = p.ContextPerRequest
		}
		if p.Swap != nil {
			m.Swap = p.Swap
		}
		c.Models[name] = m
	}
}

func (c *Config) resolveExtensions() error {
	// Counted HERE, before extension `provides` are merged in below: by the end
	// of this function c.Models holds every extension-provided model too, and
	// counting there reported "9 legacy models" for a config whose top-level
	// map was already empty — a warning that nags forever about nothing.
	legacyTopLevel := len(c.Models)
	for name, ext := range c.Extensions {
		hosted := ext.Cmd != ""
		// A hosted extension runs a process here and needs a pool to draw from. A
		// remote one is a shared endpoint + credentials, with no local lifecycle —
		// residency knobs on it would describe something that does not exist.
		if hosted && ext.Server == "" {
			return fmt.Errorf("extension %q: cmd set but no server", name)
		}
		if !hosted {
			if ext.Server != "" || len(ext.RAMUsage) > 0 || ext.Swap != nil || ext.Persistent || ext.Sticky != nil {
				return fmt.Errorf("extension %q: server/ramUsage/swap/persistent/sticky need a cmd (they describe a local process)", name)
			}
		}
		if err := ext.Sticky.validate(fmt.Sprintf("extension %q", name)); err != nil {
			return err
		}
		if _, clash := c.Models[name]; clash {
			return fmt.Errorf("extension %q: name collides with a model", name)
		}
		if ext.Virtual != nil {
			if hosted {
				return fmt.Errorf("extension %q: virtual pools remote catalogues; a cmd serves exactly one local process", name)
			}
			if err := validateVirtual(name, ext); err != nil {
				return err
			}
		}
		// `discover` no longer enrols anything. Reinterpreting it silently as a
		// directory filter would be a behaviour change with no signal — the
		// models it used to contribute would simply stop existing — so say so
		// once per provider, at load, and carry the value over.
		for pn, pv := range ext.Providers {
			if pv.Discover == nil {
				continue
			}
			if pv.Directory == nil {
				pv.Directory = pv.Discover
				ext.Providers[pn] = pv
			}
			slog.Warn("`discover` no longer enrols models — it is now the directory's default filter; rename it to `directory:`, and use a virtual extension to pool a free tier across providers",
				"extension", name, "provider", pn)
		}

		// Normalize both shapes to a provider list. The extension-level
		// proxy/provides pair is one provider named after the extension.
		provs := map[string]Provider{}
		switch {
		case len(ext.Providers) > 0:
			if !ext.Proxy.IsZero() || len(ext.Provides) > 0 {
				return fmt.Errorf("extension %q: use either providers, or a top-level proxy+provides, not both", name)
			}
			if hosted {
				return fmt.Errorf("extension %q: providers describe several upstreams; a cmd serves exactly one", name)
			}
			for pn, pv := range ext.Providers {
				if pv.Proxy.IsZero() {
					return fmt.Errorf("extension %q provider %q: needs proxy", name, pn)
				}
				// A provider is complete if it declares models, expects them to
				// be chosen off its directory, or is a member of a virtual
				// extension that pools its catalogue. A `directory` filter alone
				// is NOT enough any more — it enrols nothing, so a provider
				// carrying only that would contribute nothing and reach nothing.
				if len(pv.Provides) == 0 && !pv.Manual && ext.Virtual == nil && pv.Passthrough == nil {
					return fmt.Errorf("extension %q provider %q: contributes no models (needs provides, manual: true to choose from its directory, passthrough, or a virtual extension pooling it)", name, pn)
				}
				if pv.MaxConcurrent < 0 {
					return fmt.Errorf("extension %q provider %q: maxConcurrent %d is negative", name, pn, pv.MaxConcurrent)
				}
				if err := CheckHeaderName(pv.SessionAffinityHeader); err != nil {
					return fmt.Errorf("extension %q provider %q: sessionAffinityHeader: %w", name, pn, err)
				}
				if pt := pv.Passthrough; pt != nil {
					t := pt.Template
					if t.Cmd != "" || !t.Proxy.IsZero() || t.Server != "" || t.Extension != "" || t.Upstream != "" {
						return fmt.Errorf("extension %q provider %q: passthrough template sets cmd/proxy/server/extension/upstream; those come from the provider and the catalogue", name, pn)
					}
				}
				if err := validateCredentials(name, pn, pv); err != nil {
					return err
				}
				provs[pn] = pv
			}
		default:
			if ext.Proxy.IsZero() {
				return fmt.Errorf("extension %q: needs proxy (the target its models forward to)", name)
			}
			if len(ext.Provides) == 0 {
				// `provides` and `providers` are currently the only capabilities an
				// extension can declare. When others exist (listeners, transformers),
				// this accepts an extension that contributes no models.
				return fmt.Errorf("extension %q: declares no capabilities (provides/providers are currently the only ones)", name)
			}
			provs[name] = Provider{Proxy: ext.Proxy, Provides: ext.Provides}
		}

		if c.Models == nil {
			c.Models = map[string]Model{}
		}
		for pn, pv := range provs {
			for id, pm := range pv.Provides {
				if id == "" {
					return fmt.Errorf("extension %q provider %q: empty model id", name, pn)
				}
				if pm.Cmd != "" || !pm.Proxy.IsZero() || pm.Server != "" || len(pm.RAMUsage) > 0 ||
					pm.Swap != nil || pm.Persistent || pm.Sticky != nil || pm.Extension != "" {
					return fmt.Errorf("extension %q: model %q sets cmd/proxy/server/ramUsage/swap/persistent/sticky/extension; those belong to the extension", name, id)
				}
				served := pn + "-" + id
				if _, clash := c.Models[served]; clash {
					return fmt.Errorf("extension %q: provided model %q collides with a declared model", name, served)
				}
				pm.Extension, pm.ProviderName, pm.ExtensionHosted = name, pn, hosted
				pm.Proxy = pv.Proxy
				pm.SessionAffinityHeader = pv.SessionAffinityHeader
				pm.ProviderZDR = pv.ZDR
				if pm.Upstream == "" && hosted {
					// A hosted backend knows the model by the key. A remote provider's id
					// is arbitrary (Groq's "llama-3.3-70b-versatile"), so it must be
					// stated — either here as `upstream:` or on the proxy object.
					pm.Upstream = id
				}
				c.Models[served] = pm
			}
		}
	}
	// Top-level providers fold in BEFORE the extension check below, so their
	// models are validated on the same terms as any other declared model.
	if err := c.foldLocalProviders(); err != nil {
		return err
	}
	if err := c.validateExtensionAPI(); err != nil {
		return err
	}
	// After BOTH kinds of provider are in place, so their claims can compete.
	c.buildBareIndex()
	warnLegacyTopLevelModels(legacyTopLevel)
	for name, m := range c.Models {
		if m.Extension == "" {
			continue
		}
		if _, ok := c.Extensions[m.Extension]; !ok {
			return fmt.Errorf("model %q: unknown extension %q", name, m.Extension)
		}
	}
	return nil
}

// ServedName turns a provider's own model id into a served name under this
// provider: "nvidia/nemotron-3-super-120b-a12b:free" under provider "openrouter"
// becomes "openrouter-nvidia-nemotron-3-super-120b-a12b".
//
// The ":free" marker is dropped because it is a pricing tier, not part of the
// identity — and if the model later goes paid, the served name should not have
// to change. The original id is kept as Upstream, so what reaches the provider
// is always its own id.
func ServedName(provider, id string) string {
	n := strings.TrimSuffix(id, ":free")
	n = strings.ReplaceAll(n, "/", "-")
	n = strings.ReplaceAll(n, ":", "-")
	return provider + "-" + n
}

// Effective returns a served model as the PROCESS layer must see it: for an
// extension-provided model, the extension's lifecycle fields overlaid onto it.
//
// This overlay exists only at spawn/residency time. The stored model keeps no
// cmd, so nothing else in the system can mistake it for something it can start
// or evict on its own.
func (c *Config) Effective(served string) (Model, bool) {
	m, ok := c.Models[served]
	if !ok {
		return Model{}, false
	}
	if m.Extension == "" {
		return m, true
	}
	ext, ok := c.Extensions[m.Extension]
	if !ok || ext.Cmd == "" {
		return m, true // remote: nothing to spawn, nothing to reserve
	}
	m.Cmd, m.Server, m.RAMUsage = ext.Cmd, ext.Server, ext.RAMUsage
	m.Swap, m.Persistent, m.Sticky = ext.Swap, ext.Persistent, ext.Sticky
	return m, true
}

// ExtensionModels lists the served models an extension provides, sorted so
// callers that must pick one pick the same one every time.
func (c *Config) ExtensionModels(ext string) []string {
	var out []string
	for name, m := range c.Models {
		if m.Extension == ext {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ProcKey is the identity of the PROCESS backing a served model. Models of one
// extension share it, which is what makes them load and unload together; every
// other model is its own process and keys by its own name.
//
// The "extension:" prefix cannot collide with a model name: resolveExtensions
// rejects a model named after an extension, and a served name containing a colon
// is not addressable as a model.
func (m Model) ProcKey(served string) string {
	if m.Extension != "" && m.ExtensionHosted {
		return "extension:" + m.Extension
	}
	return served
}

// validatePool checks a declared `pool:` names a DEVICE pool that exists on the
// server it is placed on.
//
// Both halves matter and fail differently. A pool the server does not declare at
// all is a typo, and it would fall back to the server default at spawn — the
// model would run on a card nobody asked for while the config said otherwise.
// A pool that exists but is NOT device-backed (`system`) is a category error:
// placement names a card, and `system` is host RAM. Accepting it would file a
// VRAM measurement against a pool that holds none.
//
// Empty is always valid: it means the server-wide default, which is the correct
// and only answer on a single-GPU box.
func (c *Config) validatePool(model, placement, server, pool string) error {
	pool = strings.TrimSpace(pool)
	if pool == "" || server == "" {
		return nil
	}
	where := fmt.Sprintf("model %q", model)
	if placement != "" {
		where = fmt.Sprintf("model %q placement %q", model, placement)
	}
	srv, ok := c.Servers[server]
	if !ok {
		return nil // the unknown-server error is raised by the caller, and is clearer
	}
	if _, ok := srv.Pools[pool]; !ok {
		return fmt.Errorf("%s: pool %q not declared on server %q (declares %v)",
			where, pool, server, poolNames(srv.Pools))
	}
	devs := c.DevicePoolsFor(server)
	for _, d := range devs {
		if d == pool {
			return nil
		}
	}
	return fmt.Errorf("%s: pool %q on server %q is not a device pool (device pools: %v). "+
		"`pool:` names the CARD a model's weights live on; host RAM is accounted through ramUsage",
		where, pool, server, devs)
}

// Validate checks structural invariants that must hold before scheduling can
// run. P0 enforces only what's cheap and unambiguous; richer checks land with
// the phases that consume each section.
func (c *Config) Validate() error {
	if err := c.Power.validate(c.Servers); err != nil {
		return err
	}
	if err := c.AccessRequests.Validate(); err != nil {
		return err
	}
	if err := c.Auth.validate(); err != nil {
		return err
	}
	// These names are reserved inside a key policy (see KeyPolicy.UnmarshalYAML),
	// where every other name means "may escalate into that group". A priority
	// group by one of them would make the word mean two things at once, so it
	// is refused rather than silently reinterpreted — the reader of such a
	// config would have no way to tell which meaning applied. `thinking` is
	// retired but stays reserved, so an old config never reads it as a group.
	for _, reserved := range []string{"thinking", "limits", "mint", "models", "budgets", "credentials", "disabled", "label", "guardrails"} {
		if _, clash := c.PriorityGroups[reserved]; clash {
			return fmt.Errorf("priority group %q collides with the reserved key-policy field of the same name; rename the group", reserved)
		}
	}
	if err := c.validateGuardrails(); err != nil {
		return err
	}
	// A key allocation counts requests (charged as each completes) and dollars
	// (charged once metered). Nothing charges dwell seconds to a caller, so a
	// `sec` limit there would never fill.
	for key, kp := range c.Keys {
		if err := kp.Limits.ValidateKey(); err != nil {
			return fmt.Errorf("key %q limits: %w", key, err)
		}
		if err := kp.Budgets.Validate(); err != nil {
			return fmt.Errorf("key %q: %w", key, err)
		}
		for _, sel := range kp.Models {
			if err := ValidateSelector(sel); err != nil {
				return fmt.Errorf("key %q models: %w", key, err)
			}
		}
	}
	if _, err := c.Residency.NonECCMaxAgeDuration(); err != nil {
		return err
	}
	for srvName, srv := range c.Servers {
		if _, err := ParseSizes(srv.Pools); err != nil {
			return fmt.Errorf("server %q pools: %w", srvName, err)
		}
		if _, err := ParseSizes(srv.Reserve); err != nil {
			return fmt.Errorf("server %q reserve: %w", srvName, err)
		}
		// A devicePool naming a pool the server does not declare would charge
		// every measured footprint against a zero budget, and the model would go
		// permanently unschedulable with a 503 that looks like a backend fault.
		// Catch it here, where the message can say what is actually wrong.
		if dp := strings.TrimSpace(srv.DevicePool); dp != "" {
			if _, ok := srv.Pools[dp]; !ok {
				return fmt.Errorf("server %q: devicePool %q is not one of its pools %v", srvName, dp, poolNames(srv.Pools))
			}
		}
		// A devices entry has the same failure mode as devicePool one level
		// down: it names the card a pool's budget describes, so a key that is
		// not a pool binds a real GPU to a ledger nobody charges against, and
		// two pools sharing a selector double-count one card's VRAM.
		seenSel := map[string]string{}
		for pool, sel := range srv.Devices {
			if _, ok := srv.Pools[pool]; !ok {
				return fmt.Errorf("server %q: devices key %q is not one of its pools %v", srvName, pool, poolNames(srv.Pools))
			}
			sel = strings.TrimSpace(sel)
			if sel == "" {
				return fmt.Errorf("server %q: devices[%q] is empty — name the card by UUID or PCI bus id", srvName, pool)
			}
			if prev, dup := seenSel[strings.ToLower(sel)]; dup {
				return fmt.Errorf("server %q: pools %q and %q both claim device %q — one card cannot back two budgets",
					srvName, prev, pool, sel)
			}
			seenSel[strings.ToLower(sel)] = pool
		}
		// An ecc key that is not a pool would override nothing, and the
		// operator would believe a pool was covered that is not.
		for pool := range srv.ECC {
			if _, ok := srv.Pools[pool]; !ok {
				return fmt.Errorf("server %q: ecc key %q is not one of its pools %v", srvName, pool, poolNames(srv.Pools))
			}
		}
		// An agent binding that cannot be dialled is worse than none: the models
		// on that server would be admitted and then fail at spawn, one request
		// at a time. Fail at load instead.
		_ = srvName
		if a := srv.Agent; a != nil {
			if len(a.Endpoints) == 0 {
				return fmt.Errorf("server %q: agent declared with no endpoints (list at least one, e.g. http://host:6503)", srvName)
			}
			for i, e := range a.Endpoints {
				u, err := url.Parse(strings.TrimSpace(e))
				if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
					return fmt.Errorf("server %q: agent endpoint %d (%q) must be an absolute http(s) URL with a host", srvName, i, e)
				}
			}
		}
	}
	for name, m := range c.Models {
		// A serving path can now live on a PLACEMENT rather than on the model
		// itself, which is the whole point of placements: the model is the
		// routing identity and the placement says how it is served. A model
		// with placements has as many paths as it has placements.
		if m.Cmd == "" && m.Proxy.IsZero() && len(m.Placements) == 0 {
			return fmt.Errorf("model %q: needs cmd (spawned) or proxy (standalone proxy model), or a placements: list; legacy backends: lists are no longer supported — flatten to one path per model and compose fallbacks as a lane", name)
		}
		if m.Cmd != "" && m.Server == "" {
			return fmt.Errorf("model %q: cmd set but no server", name)
		}
		for _, d := range m.Scratch {
			if m.Cmd == "" {
				return fmt.Errorf("model %q: scratch is for a spawned model (cmd)", name)
			}
			if err := host.CheckScratchPath(d); err != nil {
				return fmt.Errorf("model %q: scratch: %w", name, err)
			}
		}
		if err := ValidateProxyAPI(m.Proxy); err != nil {
			return fmt.Errorf("model %q: %w", name, err)
		}
		if m.SlotAwareDequeueMaxSkips < 0 {
			return fmt.Errorf("model %q: slotAwareDequeueMaxSkips %d must be ≥ 0", name, m.SlotAwareDequeueMaxSkips)
		}
		if w := m.SlotAwareDequeueMaxWait; w != "" {
			if d, err := time.ParseDuration(w); err != nil || d <= 0 {
				return fmt.Errorf("model %q: slotAwareDequeueMaxWait %q must be a positive Go duration (e.g. 2s)", name, w)
			}
		}
		if m.KVPool != nil {
			if err := m.KVPool.validate(); err != nil {
				return fmt.Errorf("model %q: %w", name, err)
			}
		}
		if err := m.Sticky.validate(fmt.Sprintf("model %q", name)); err != nil {
			return err
		}
		if m.Cmd == "" {
			// A pure proxy model has no local lifecycle: residency knobs are
			// meaningless on it and almost certainly a config mistake.
			if m.Sticky != nil || m.Persistent || len(m.RAMUsage) > 0 || m.Swap != nil || m.Server != "" {
				return fmt.Errorf("model %q: sticky/persistent/ramUsage/swap/server only apply to cmd models", name)
			}
		}
		for k, spec := range m.Modalities {
			if !KnownModalities[k] {
				return fmt.Errorf("model %q: unknown modality %q (want text|image|audio)", name, k)
			}
			if err := validateAudioSpec(name, k, spec); err != nil {
				return err
			}
		}
		// Placement rules first: a badly-shaped placement list makes every
		// downstream check ambiguous about which placement it is complaining of.
		if err := m.ValidatePlacements(name); err != nil {
			return err
		}

		for _, pl := range m.PlacementList() {
			if pl.Server == "" {
				continue
			}
			srv, ok := c.Servers[pl.Server]
			if !ok {
				return fmt.Errorf("model %q placement %q: unknown server %q", name, pl.Name, pl.Server)
			}
			for pool := range pl.RAMUsage {
				if _, ok := srv.Pools[pool]; !ok {
					return fmt.Errorf("model %q placement %q: ramUsage pool %q not declared on server %q",
						name, pl.Name, pool, pl.Server)
				}
			}
			if err := c.validatePool(name, pl.Name, pl.Server, pl.Pool); err != nil {
				return err
			}
		}
		// NO ramUsage REQUIREMENT. It used to be mandatory on a host that
		// could not measure per-process memory, because "reserve the whole
		// pool, then measure" never reached the measuring part there and the
		// server silently became one-model-at-a-time.
		//
		// That was a workaround for a missing implementation, not a rule
		// worth keeping. Unified-memory hosts CAN attribute memory to a
		// process group — the resident set is the footprint — so the
		// measure-and-govern path works there like everywhere else, and
		// sampleVRAMPeak records the MAXIMUM observed rather than a spot
		// reading, which is what catches a backend that loads and frees an
		// mmproj mid-life.
		//
		// Requiring a hand-written number bought nothing that measurement
		// does not do better: every declaration observed in this config was
		// wrong (16GB declared against 33.7GB measured; 16GB against 23GB on
		// bonsai), and a wrong declaration is worse than an absent one
		// because absence is honest and triggers the conservative path.
		if m.Server != "" {
			srv, ok := c.Servers[m.Server]
			if !ok {
				return fmt.Errorf("model %q: unknown server %q", name, m.Server)
			}
			if _, err := ParseSizes(m.RAMUsage); err != nil {
				return fmt.Errorf("model %q ramUsage: %w", name, err)
			}
			for pool := range m.RAMUsage {
				if _, ok := srv.Pools[pool]; !ok {
					return fmt.Errorf("model %q: ramUsage pool %q not declared on server %q",
						name, pool, m.Server)
				}
			}
			if err := c.validatePool(name, "", m.Server, m.Pool); err != nil {
				return err
			}
		}
	}
	for name, lane := range c.Lanes {
		if _, clash := c.Models[name]; clash {
			return fmt.Errorf("lane %q: name collides with a model", name)
		}
		if len(lane.Members) == 0 {
			return fmt.Errorf("lane %q: no members", name)
		}
		for i, mem := range lane.Members {
			if mem.IsSelector() {
				// Deliberately NOT checked against the roster: the roster is
				// empty at load and fills on the refresh loop, which is the
				// whole reason this form exists. A selector matching nothing
				// contributes nothing, exactly like a provider that has not
				// refreshed yet.
				continue
			}
			if mem.Model == "" {
				return fmt.Errorf("lane %q member %d: needs a model name or a provider selector", name, i)
			}
			// keepWarm is about the model being down, not about how a lane
			// loaded it: the respawn reads the model's own sticky. On a member
			// override it would say something nothing acts on.
			if mem.Sticky != nil && mem.Sticky.KeepWarm {
				return fmt.Errorf("lane %q member %d: sticky.keepWarm belongs on the model %q, not on a lane member", name, i, mem.Model)
			}
			if _, ok := c.Models[mem.Model]; !ok {
				return fmt.Errorf("lane %q member %d: unknown model %q", name, i, mem.Model)
			}
		}
	}
	// A misspelled sampling default must not load. It has no error surface at
	// request time — an unrecognised value simply reads as "instruct" — so every
	// unmarked request would quietly get the wrong mode's sampler, which is the
	// precise failure this block of config exists to prevent.
	for _, name := range func() []string {
		out := make([]string, 0, len(c.Models))
		for n := range c.Models {
			out = append(out, n)
		}
		sort.Strings(out)
		return out
	}() {
		s := c.Models[name].Sampling
		if s == nil {
			continue
		}
		switch s.Default {
		case "", "instruct", "thinking":
		default:
			return fmt.Errorf("model %q: sampling.default %q must be \"instruct\" or \"thinking\"", name, s.Default)
		}
		if s.Thinking.Empty() && s.Instruct.Empty() {
			return fmt.Errorf("model %q: sampling block declares no profile; remove it or give it one", name)
		}
	}

	// Aliases are checked after models AND lanes, because an alias can collide
	// with either. Sorted so a config with two faults always reports the same
	// one — map order would otherwise make the error flap between loads and
	// send an operator chasing a moving target mid-cutover.
	claimedBy := make(map[string]string, len(c.Models))
	modelNames := make([]string, 0, len(c.Models))
	for name := range c.Models {
		modelNames = append(modelNames, name)
	}
	sort.Strings(modelNames)
	for _, name := range modelNames {
		for _, a := range c.Models[name].Aliases {
			switch {
			case a == "":
				return fmt.Errorf("model %q: empty alias", name)
			case strings.Contains(a, "*"):
				// Only a MODEL KEY may glob; alias matching is exact, so a
				// starred alias would load clean and silently never match.
				return fmt.Errorf("model %q: alias %q may not contain '*' (only a model key can be a glob template)", name, a)
			case a == name:
				return fmt.Errorf("model %q: alias %q repeats the model's own name", name, a)
			}
			if _, clash := c.Models[a]; clash {
				return fmt.Errorf("model %q: alias %q collides with a model (rename that model; resolution returns on an exact model hit, so the alias would never fire)", name, a)
			}
			if _, clash := c.Lanes[a]; clash {
				return fmt.Errorf("model %q: alias %q collides with a lane (a lane is resolved first, so the alias would never fire)", name, a)
			}
			if prev, dup := claimedBy[a]; dup {
				return fmt.Errorf("model %q: alias %q already claimed by model %q", name, a, prev)
			}
			claimedBy[a] = name
		}
	}
	for key, pol := range c.Keys {
		if _, ok := c.PriorityGroups[pol.Group]; !ok {
			return fmt.Errorf("key %q: unknown priorityGroup %q", key, pol.Group)
		}
		// A permitted group that does not exist is a typo that would otherwise
		// surface as a silent denial at request time — the key asks for the
		// weighting it was granted and is refused, with nothing saying why.
		for g := range pol.Allow {
			if _, ok := c.PriorityGroups[g]; !ok {
				return fmt.Errorf("key %q: may escalate to unknown priorityGroup %q", key, g)
			}
		}
		// Such a key still resolves (the whole-credential match runs first), but
		// it can never escalate: `k:a:b` splits to base `k:a`, so the suffix form
		// is unreachable for it. Say so at load rather than leaving a permission
		// that silently never fires.
		if len(pol.Allow) > 0 && strings.Contains(key, GroupSeparator) {
			return fmt.Errorf("key %q contains %q, so it cannot use the `key:group` form; "+
				"rename the key or drop its escalations", key, GroupSeparator)
		}
		// Allow patterns (keycred.go). Checked here rather than only at the API
		// so a hand-edited config fails at load: a pattern keeps the key off
		// every credential it does not match, so a typo in one is a lockout,
		// and finding it while the file is open beats finding it as a 403.
		if err := ValidateKeyCredentials(pol.Credentials); err != nil {
			return fmt.Errorf("key %q: %w", key, err)
		}
	}
	if err := c.validateTools(); err != nil {
		return err
	}
	if err := c.validateModelSources(); err != nil {
		return err
	}
	return nil
}

// LoadBytesForTest parses config from bytes with the same resolution Load does.
// Exported for tests in other packages that need a fully resolved Config.
func LoadBytesForTest(b []byte) (*Config, error) {
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	c.projectFirstPlacement()
	if err := c.resolveExtensions(); err != nil {
		return nil, err
	}
	c.MigrateKeyAccess()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// SchedulerFor resolves the queue bounds that apply to one model: its own
// override where it sets a field, the box-wide setting everywhere else.
//
// Resolution is field-by-field rather than whole-struct, because an override
// almost always means "this model's queue is different" and not "this model
// opts out of every bound". Replacing the struct would make setting a depth
// silently drop the wait.
//
// An unknown model resolves to the box-wide config, so a caller never has to
// check membership first.
func (c *Config) SchedulerFor(model string) SchedulerConfig {
	out := c.Scheduler
	m, ok := c.ServedModel(model) // a passthrough model's bounds come from its template
	if !ok || m.Scheduler == nil {
		return out
	}
	if m.Scheduler.MaxWait != "" {
		out.MaxWait = m.Scheduler.MaxWait
	}
	if m.Scheduler.MaxQueueDepth > 0 {
		out.MaxQueueDepth = m.Scheduler.MaxQueueDepth
	}
	return out
}

// Power is where measured watts come from: a Prometheus server and, per
// corrallm server, the queries for its cards and its whole-box draw.
//
// Measured, because the coefficients drift: they were 400 W divided by the
// token rates of the day, and two llama.cpp builds later they put generation
// at 515 W on a card capped at 400 W and prefill at half its real draw.
type Power struct {
	// Prometheus is the server's base URL, e.g. http://localhost:9090.
	Prometheus string `yaml:"prometheus"`
	// Servers maps a corrallm server name to its power queries.
	Servers map[string]ServerPower `yaml:"servers"`
}

// ServerPower is the PromQL for one box. GPU must return one series per card,
// each carrying a `uuid` label matched against the server's devices; Box
// returns one series, the box's wall draw (a UPS with only this box on it).
// Either may be empty: no GPU query leaves model energy estimated, no Box
// query leaves out the rest of the box.
type ServerPower struct {
	GPU   string `yaml:"gpu,omitempty"`
	Box   string `yaml:"box,omitempty"`
	Notes string `yaml:"notes,omitempty"`
}

func (p *Power) validate(servers map[string]Server) error {
	if p == nil {
		return nil
	}
	if strings.TrimSpace(p.Prometheus) == "" {
		return fmt.Errorf("power: prometheus URL is required")
	}
	for name, sp := range p.Servers {
		srv, ok := servers[name]
		if !ok {
			return fmt.Errorf("power: server %q is not one of the configured servers", name)
		}
		// Cards are matched to pools by UUID; without devices there is nothing
		// to match against, and every card's watts would be dropped silently.
		if sp.GPU != "" && len(srv.Devices) == 0 {
			return fmt.Errorf("power: server %q has a gpu query but no devices to match its cards to pools", name)
		}
	}
	return nil
}
