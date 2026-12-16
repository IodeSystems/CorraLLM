package api

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/iodesystems/gwag/v2/gw/gat"
)

// BuildGateway registers every corrallm operation once against a gat gateway
// and finalizes it: each op is reachable over REST (huma) on router, and over
// GraphQL at POST {prefix}/graphql with the SDL at GET {prefix}/schema/graphql.
// The same typed handler backs every transport. RegisterHuma builds the GraphQL
// schema, so GraphQLSDL() is valid on the returned gateway.
//
// Passing a fresh *Handlers{} (no deps) is valid for schema dumping — the
// registration only reflects handler signatures, it does not invoke them.
func BuildGateway(router chi.Router, h *Handlers) (*gat.Gateway, error) {
	humaAPI := humachi.New(router, huma.DefaultConfig("corrallm", "0.1.0"))
	g, err := gat.New()
	if err != nil {
		return nil, err
	}
	// Emit Long (int64) as a JSON string for a uniform id contract in the UI.
	g.LongAsNumber(false)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "health",
		Method:      http.MethodGet,
		Path:        "/api/v1/health",
		Summary:     "Liveness probe + build version.",
		Tags:        []string{"meta"},
	}, h.Health)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "configSummary",
		Method:      http.MethodGet,
		Path:        "/api/v1/config/summary",
		Summary:     "Names declared in the loaded config (servers, models, groups).",
		Tags:        []string{"meta"},
	}, h.ConfigSummary)

	// Toolchain (P25b). Read-only: a build is minutes long and needs a job with
	// a streamed log, not a request somebody's browser holds open — that is a
	// follow-up, and `corrallm tools build` covers it meanwhile.
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolStates",
		Method:      http.MethodGet,
		Path:        "/api/v1/tools",
		Summary:     "What tool is installed on which host, at what version, and how far behind its pin.",
		Tags:        []string{"toolchain"},
	}, h.ToolStates)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolPreflight",
		Method:      http.MethodPost,
		Path:        "/api/v1/tools/preflight",
		Summary:     "Can a host build this tool, and what is missing. Compiles nothing.",
		Tags:        []string{"toolchain"},
	}, h.ToolPreflight)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolResolve",
		Method:      http.MethodPost,
		Path:        "/api/v1/tools/resolve",
		Summary:     "What ${tool:x} expands to on a host. Spawns nothing.",
		Tags:        []string{"toolchain"},
	}, h.ToolResolve)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolBuildStart",
		Method:      http.MethodPost,
		Path:        "/api/v1/tools/build",
		Summary:     "Start a tool build. One at a time — a build takes every core on the box.",
		Tags:        []string{"toolchain"},
	}, h.ToolBuildStart)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolBuildStatus",
		Method:      http.MethodGet,
		Path:        "/api/v1/tools/build",
		Summary:     "The running build (or the last finished one) with its log.",
		Tags:        []string{"toolchain"},
	}, h.ToolBuildStatus)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolBuildHistory",
		Method:      http.MethodGet,
		Path:        "/api/v1/tools/builds",
		Summary:     "Past builds, which survive the restart that ends an in-memory one.",
		Tags:        []string{"toolchain"},
	}, h.ToolBuildHistory)

	// Holding a tool still, in the two ways that differ: a PIN is configuration
	// and survives every later build (including a scheduled one, which is the
	// failure it prevents); ACTIVATE repoints one host's bin/ at a build it
	// already has, in a second and with no compiler.
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolPin",
		Method:      http.MethodPost,
		Path:        "/api/v1/tools/pin",
		Summary:     "Hold a tool at one commit, or release it back to its tracked ref.",
		Tags:        []string{"toolchain"},
	}, h.ToolPin)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolInstalledBuilds",
		Method:      http.MethodGet,
		Path:        "/api/v1/tools/installed",
		Summary:     "Builds already on a host, which it can be switched between without compiling.",
		Tags:        []string{"toolchain"},
	}, h.ToolInstalledBuilds)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolActivate",
		Method:      http.MethodPost,
		Path:        "/api/v1/tools/activate",
		Summary:     "Point a host's tool at one of its installed builds. A rename, not a rebuild.",
		Tags:        []string{"toolchain"},
	}, h.ToolActivate)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "toolBuildLog",
		Method:      http.MethodGet,
		Path:        "/api/v1/tools/builds/{id}/log",
		Summary:     "One past build's captured output.",
		Tags:        []string{"toolchain"},
	}, h.ToolBuildLog)

	// Configuration history. This is the undo now that config.yml is gone.
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "configHistory",
		Method:      http.MethodGet,
		Path:        "/api/v1/config/history",
		Summary:     "Recorded configuration revisions, newest first.",
		Tags:        []string{"meta"},
	}, h.ConfigHistory)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "configRevision",
		Method:      http.MethodGet,
		Path:        "/api/v1/config/history/{id}",
		Summary:     "One revision's configuration as YAML.",
		Tags:        []string{"meta"},
	}, h.ConfigRevision)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "configExport",
		Method:      http.MethodGet,
		Path:        "/api/v1/config/export",
		Summary:     "The current configuration as YAML — the readable copy of the database.",
		Tags:        []string{"meta"},
	}, h.ConfigExport)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "configRestore",
		Method:      http.MethodPost,
		Path:        "/api/v1/config/restore",
		Summary:     "Make an earlier revision current. Validated, and recorded as a new revision.",
		Tags:        []string{"meta"},
	}, h.ConfigRestore)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "recentActivity",
		Method:      http.MethodGet,
		Path:        "/api/v1/activity",
		Summary:     "Most recent proxied-request records (dwell/tokens/$).",
		Tags:        []string{"observability"},
	}, h.RecentActivity)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "activityDetail",
		Method:      http.MethodGet,
		Path:        "/api/v1/activity/detail",
		Summary:     "One activity row with captured request/response payloads (P10c).",
		Tags:        []string{"observability"},
	}, h.ActivityDetail)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "activityByRequest",
		Method:      http.MethodGet,
		Path:        "/api/v1/activity/by-request",
		Summary:     "Every activity row of one request id (X-Corrallm-Request-Id), payloads included, oldest first: which backend, build and weights served it (servedDigest).",
		Tags:        []string{"observability"},
	}, h.ActivityByRequest)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "generation",
		Method:      http.MethodGet,
		Path:        "/api/v1/generation",
		Summary:     "One generation in OpenRouter's shape ({\"data\":{...}}), by the reply body's id or the X-Corrallm-Request-Id: what answered, every attempt (provider_responses), tokens and cost. Metadata only.",
		Tags:        []string{"observability"},
	}, h.Generation)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "utilization",
		Method:      http.MethodGet,
		Path:        "/api/v1/utilization",
		Summary:     "Per-model pressure: slots in use, queue, promises made, and estimated vs measured wait.",
		Tags:        []string{"observability"},
	}, h.Utilization)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "slotLoad",
		Method:      http.MethodGet,
		Path:        "/api/v1/utilization/slot-load",
		Summary:     "Per local model: aggregate tok/s, slot occupancy and queue wait, now and over the last 1 and 15 minutes.",
		Tags:        []string{"observability"},
	}, h.SlotLoad)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "serviceProfiles",
		Method:      http.MethodGet,
		Path:        "/api/v1/utilization/profiles",
		Summary:     "Per-caller service-time distribution: how long each caller's work occupies a slot, and how variable.",
		Tags:        []string{"observability"},
	}, h.ServiceProfiles)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "retryPromises",
		Method:      http.MethodGet,
		Path:        "/api/v1/activity/promises",
		Summary:     "Callers we told to come back later, when they are due, and whether they returned.",
		Tags:        []string{"observability"},
	}, h.RetryPromises)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "journeys",
		Method:      http.MethodGet,
		Path:        "/api/v1/activity/journeys",
		Summary:     "One caller's attempts grouped by ticket: how many rejections it took, and whether they ever got an answer.",
		Tags:        []string{"observability"},
	}, h.Journeys)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "overview",
		Method:      http.MethodGet,
		Path:        "/api/v1/overview",
		Summary:     "Model/lane definitions and declared system capacity.",
		Tags:        []string{"observability"},
	}, h.Overview)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "loadModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/models/load",
		Summary:     "Warm a model on demand (spawn its first spawnable backend).",
		Tags:        []string{"control"},
	}, h.LoadModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "startBenchRun",
		Method:      http.MethodPost,
		Path:        "/api/v1/bench/run",
		Summary:     "Spawn llm-bench. Queues for admission like any other caller: holds no lease, evicts nothing, locks nobody out.",
		Tags:        []string{"control"},
	}, h.StartBenchRun)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchStatus",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/status",
		Summary:     "Progress and captured output of the current or last bench run.",
		Tags:        []string{"observability"},
	}, h.BenchStatus)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "cancelBenchRun",
		Method:      http.MethodPost,
		Path:        "/api/v1/bench/cancel",
		Summary:     "Stop an in-flight bench run.",
		Tags:        []string{"control"},
	}, h.CancelBenchRun)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "publishBenchResult",
		Method:      http.MethodPost,
		Path:        "/api/v1/measurements/result",
		Summary:     "Publish one model's aggregate outcome from a bench run (llm-bench).",
		Tags:        []string{"control"},
	}, h.PublishBenchResult)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "publishBenchProbeResults",
		Method:      http.MethodPost,
		Path:        "/api/v1/measurements/probes",
		Summary:     "Publish a bench run's per-probe detail, including skipped probes (llm-bench).",
		Tags:        []string{"control"},
	}, h.PublishBenchProbeResults)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchProbeCatalog",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/probes/catalog",
		Summary:     "Which probes EXIST and would run — the library, not results. Includes ones that fail to load.",
		Tags:        []string{"observability"},
	}, h.BenchProbeCatalog)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchProbes",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/probes",
		Summary:     "One model's last bench run broken out by capability, probe by probe.",
		Tags:        []string{"observability"},
	}, h.BenchProbesByCapability)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "requestOverhead",
		Method:      http.MethodGet,
		Path:        "/api/v1/overhead",
		Summary:     "Queue + load time corrallm added to one caller's requests to one model in a window.",
		Tags:        []string{"observability"},
	}, h.RequestOverhead)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchRuns",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/runs",
		Summary:     "Index of benchmark runs, newest first — what has been measured and when.",
		Tags:        []string{"observability"},
	}, h.BenchRuns)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchRunDetail",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/run",
		Summary:     "What one run did: every model in it, probe by probe (optionally one model).",
		Tags:        []string{"observability"},
	}, h.BenchRunDetail)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchProbeHistory",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/probe/history",
		Summary:     "One probe across every model and run that ran it, plus its description.",
		Tags:        []string{"observability"},
	}, h.BenchProbeHistory)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "freeRoster",
		Method:      http.MethodGet,
		Path:        "/api/v1/free-roster",
		Summary:     "Each provider's currently-free model roster (P16e).",
		Tags:        []string{"observability"},
	}, h.FreeRoster)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "quotaLedger",
		Method:      http.MethodGet,
		Path:        "/api/v1/quota",
		Summary:     "Free-tier budget ledger: each remote backend's remaining rate-limit budget (P16).",
		Tags:        []string{"observability"},
	}, h.QuotaLedger)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "providerBilling",
		Method:      http.MethodGet,
		Path:        "/api/v1/billing",
		Summary:     "What each provider billed this month versus what corrallm recorded, per model and day.",
		Tags:        []string{"observability"},
	}, h.ProviderBilling)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "cacheReport",
		Method:      http.MethodGet,
		Path:        "/api/v1/cache-report",
		Summary:     "Why a model's prompt cache missed in a window, by class, with recommended flag changes (text only).",
		Tags:        []string{"observability"},
	}, h.CacheReport)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "spend",
		Method:      http.MethodGet,
		Path:        "/api/v1/spend",
		Summary:     "Claude spend this month: the ledger estimate, any real figure given, and the budget left.",
		Tags:        []string{"observability"},
	}, h.SpendReport)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "spendReconcile",
		Method:      http.MethodPost,
		Path:        "/api/v1/spend/reconcile",
		Summary:     "Give the real figure off the provider's console. Only spend after it is estimated.",
		Tags:        []string{"control"},
	}, h.SpendReconcile)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "spendBudget",
		Method:      http.MethodPost,
		Path:        "/api/v1/spend/budgets",
		Summary:     "Add, change or remove a timed budget: dollars on a provider, past its hard limit, until an expiry.",
		Tags:        []string{"control"},
	}, h.SpendBudget)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "spendTokens",
		Method:      http.MethodGet,
		Path:        "/api/v1/spend/tokens",
		Summary:     "List cost tokens. A token is never shown again after it is made.",
		Tags:        []string{"observability"},
	}, h.SpendTokens)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "spendTokenCreate",
		Method:      http.MethodPost,
		Path:        "/api/v1/spend/tokens",
		Summary:     "Make a cost token: it reads GET /v1/spend and nothing else.",
		Tags:        []string{"control"},
	}, h.SpendTokenCreate)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "spendTokenRevoke",
		Method:      http.MethodPost,
		Path:        "/api/v1/spend/tokens/revoke",
		Summary:     "End a cost token.",
		Tags:        []string{"control"},
	}, h.SpendTokenRevoke)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchArmMatrix",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/arms",
		Summary:     "A/B arms compared across every model that ran them, paired per probe.",
		Tags:        []string{"observability"},
	}, h.BenchArmMatrix)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchProbeDetail",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/probe/detail",
		Summary:     "One probe's stage-by-stage metrics and check verdicts — why it scored what it did.",
		Tags:        []string{"observability"},
	}, h.BenchProbeDetail)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchTranscript",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/probe/transcript",
		Summary:     "One probe's recorded conversation, read from the run's artifacts on disk.",
		Tags:        []string{"observability"},
	}, h.BenchTranscript)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchJournal",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/probe/journal",
		Summary:     "One probe's tool-call journal, including bait and poisoned-result flags.",
		Tags:        []string{"observability"},
	}, h.BenchJournal)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchCapabilityMatrix",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/capabilities",
		Summary:     "Models ranked within each capability — the comparison a run-wide pass rate cannot make.",
		Tags:        []string{"observability"},
	}, h.BenchCapabilityMatrix)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchResults",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/results",
		Summary:     "Latest bench result per model, or one model's history.",
		Tags:        []string{"observability"},
	}, h.BenchResults)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "benchPlan",
		Method:      http.MethodGet,
		Path:        "/api/v1/bench/plan",
		Summary:     "Which models lack measurement data, and what to run for them.",
		Tags:        []string{"observability"},
	}, h.BenchPlan)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "unloadAllModels",
		Method:      http.MethodPost,
		Path:        "/api/v1/models/unload-all",
		Summary:     "Evict every evictable resident (calibration primitive; pinned/in-flight are reported as skipped).",
		Tags:        []string{"control"},
	}, h.UnloadAllModels)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "publishTuneProfile",
		Method:      http.MethodPost,
		Path:        "/api/v1/measurements/tune",
		Summary:     "Publish an externally-measured VRAM profile (llm-bench).",
		Tags:        []string{"control"},
	}, h.PublishTuneProfile)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "publishVerifiedCapability",
		Method:      http.MethodPost,
		Path:        "/api/v1/measurements/capability",
		Summary:     "Publish an OBSERVED capability verdict (llm-bench).",
		Tags:        []string{"control"},
	}, h.PublishVerifiedCapability)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "unloadModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/models/unload",
		Summary:     "Evict a model's resident backends (refuses pinned / in-flight).",
		Tags:        []string{"control"},
	}, h.UnloadModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "listProviders",
		Method:      http.MethodGet,
		Path:        "/api/v1/providers",
		Summary:     "Every provider with its accounts, plus the NAMES held in the credential store (never the values).",
		Tags:        []string{"config"},
	}, h.ListProviders)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "listProviderPresets",
		Method:      http.MethodGet,
		Path:        "/api/v1/providers/presets",
		Summary:     "Known OpenAI-compatible endpoints, with the host/basePath/auth a form would otherwise have to look up.",
		Tags:        []string{"config"},
	}, h.ListProviderPresets)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "browseCatalog",
		Method:      http.MethodGet,
		Path:        "/api/v1/providers/catalog",
		Summary:     "Enumerate one credential's /v1/models live, annotated with what has already been decided about each row.",
		Tags:        []string{"config"},
	}, h.BrowseCatalog)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "upsertProvider",
		Method:      http.MethodPut,
		Path:        "/api/v1/providers",
		Summary:     "Create or replace a provider and its accounts. Credentials carry a secretRef, never a secret.",
		Tags:        []string{"config"},
	}, h.UpsertProvider)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "addRemoteModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/providers/remote-model",
		Summary:     "Serve one model from an OpenAI-compatible endpoint: provider, key reference, budget and price in one edit.",
		Tags:        []string{"config"},
	}, h.AddRemoteModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "previewRemoteModels",
		Method:      http.MethodPost,
		Path:        "/api/v1/providers/remote-models",
		Summary:     "List an endpoint's /v1/models before it is configured, with context windows and prices where reported.",
		Tags:        []string{"config"},
	}, h.PreviewRemoteModels)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setSecret",
		Method:      http.MethodPost,
		Path:        "/api/v1/secrets",
		Summary:     "Write one entry into the credential store. WRITE-ONLY: no endpoint ever returns a secret's value.",
		Tags:        []string{"config"},
	}, h.SetSecret)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "listSelections",
		Method:      http.MethodGet,
		Path:        "/api/v1/selections",
		Summary:     "Every model assigned off a provider's directory, with its lane and priority.",
		Tags:        []string{"config"},
	}, h.ListSelections)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "assignModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/selections",
		Summary:     "Select a model off a provider's directory, optionally into a lane at a priority. Idempotent — re-assigning moves it.",
		Tags:        []string{"config"},
	}, h.AssignModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "unassignModel",
		Method:      http.MethodDelete,
		Path:        "/api/v1/selections",
		Summary:     "Drop a selection. For a directory-chosen model this takes it out of service; for a placement-only row it drops the lane placement.",
		Tags:        []string{"config"},
	}, h.UnassignModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setModelQueueDepth",
		Method:      http.MethodPost,
		Path:        "/api/v1/models/{name}/queue-depth",
		Summary:     "Give one model its own queue limit (0 clears it, returning the model to the box-wide limit).",
		Tags:        []string{"config"},
	}, h.SetModelQueueDepth)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "localServerProbe",
		Method:      http.MethodGet,
		Path:        "/api/v1/servers/local",
		Summary:     "What adding this machine as a server would write (name, pools, and a reserve per pool for what other processes use plus a buffer), and the server already declared for it, if any.",
		Tags:        []string{"config"},
	}, h.LocalServerProbe)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "addLocalServer",
		Method:      http.MethodPost,
		Path:        "/api/v1/servers/local",
		Summary:     "Declare this machine as a server, sized from its own GPU and memory probe or as the body edits that proposal, so spawned models have somewhere to run. Returns the existing one when there is one.",
		Tags:        []string{"config"},
	}, h.AddLocalServer)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setServerEphemeral",
		Method:      http.MethodPost,
		Path:        "/api/v1/servers/{name}/ephemeral",
		Summary:     "Mark a machine as one that comes and goes (a laptop): while it is not reporting in it reads as away, not as a fault. Scheduling is unchanged.",
		Tags:        []string{"config"},
	}, h.SetServerEphemeral)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setModelMaxWait",
		Method:      http.MethodPost,
		Path:        "/api/v1/models/{name}/max-wait",
		Summary:     "Give one model its own longest queue wait (empty clears it, returning the model to the box-wide wait).",
		Tags:        []string{"config"},
	}, h.SetModelMaxWait)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "warningPrefs",
		Method:      http.MethodGet,
		Path:        "/api/v1/warnings/prefs",
		Summary:     "Dashboard warnings the operator has hidden or given a threshold.",
		Tags:        []string{"observability"},
	}, h.WarningPrefs)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "suppressWarning",
		Method:      http.MethodPost,
		Path:        "/api/v1/warnings/suppress",
		Summary:     "Hide one dashboard warning for a while or for good, or show it again. Changes nothing the box does.",
		Tags:        []string{"observability"},
	}, h.SuppressWarning)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setWarningThreshold",
		Method:      http.MethodPost,
		Path:        "/api/v1/warnings/threshold",
		Summary:     "Set what a box-wide dashboard warning must reach before it is raised (0 = default). Changes nothing the box does.",
		Tags:        []string{"observability"},
	}, h.SetWarningThreshold)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "pauseModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/models/pause",
		Summary:     "Take a model out of service: unload it and never load it again until resumed (or until resumeAt).",
		Tags:        []string{"control"},
	}, h.PauseModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "unpauseModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/models/unpause",
		Summary:     "Return a paused model to service (reloading it if it is pinned).",
		Tags:        []string{"control"},
	}, h.UnpauseModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "pauseExtension",
		Method:      http.MethodPost,
		Path:        "/api/v1/extensions/pause",
		Summary:     "Take an extension (and every model it provides) out of service until resumed.",
		Tags:        []string{"control"},
	}, h.PauseExtension)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "unpauseExtension",
		Method:      http.MethodPost,
		Path:        "/api/v1/extensions/unpause",
		Summary:     "Return a paused extension and all its models to service.",
		Tags:        []string{"control"},
	}, h.UnpauseExtension)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "loadExtension",
		Method:      http.MethodPost,
		Path:        "/api/v1/extensions/load",
		Summary:     "Start an extension's process (loads every model it provides).",
		Tags:        []string{"control"},
	}, h.LoadExtension)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "unloadExtension",
		Method:      http.MethodPost,
		Path:        "/api/v1/extensions/unload",
		Summary:     "Stop an extension (drains in-flight requests; unloads every model it provides).",
		Tags:        []string{"control"},
	}, h.UnloadExtension)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "extensions",
		Method:      http.MethodGet,
		Path:        "/api/v1/extensions",
		Summary:     "Declared extensions, the models they provide, and process state.",
		Tags:        []string{"observability"},
	}, h.Extensions)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "modelLogs",
		Method:      http.MethodGet,
		Path:        "/api/v1/models/logs",
		Summary:     "Recent stdout/stderr of a spawned backend.",
		Tags:        []string{"observability"},
	}, h.ModelLogs)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "residency",
		Method:      http.MethodGet,
		Path:        "/api/v1/residency",
		Summary:     "Server pool budgets/usage and currently resident backends.",
		Tags:        []string{"observability"},
	}, h.Residency)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "usageRollup",
		Method:      http.MethodGet,
		Path:        "/api/v1/usage/rollup",
		Summary:     "Per-model usage rollup (requests/tokens/dwell/$) over a window.",
		Tags:        []string{"observability"},
	}, h.UsageRollup)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "usageSeries",
		Method:      http.MethodGet,
		Path:        "/api/v1/usage/series",
		Summary:     "Per-key usage time-series (requests/$/energy/dwell), bucketed.",
		Tags:        []string{"observability"},
	}, h.UsageSeries)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "usageSeriesByModel",
		Method:      http.MethodGet,
		Path:        "/api/v1/usage/series-by-model",
		Summary:     "Per-served-model usage time-series, optionally scoped to one caller key.",
		Tags:        []string{"observability"},
	}, h.UsageSeriesByModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "queueDepth",
		Method:      http.MethodGet,
		Path:        "/api/v1/usage/queue-depth",
		Summary:     "Sampled per-lane queue depth (active/waiting) over time.",
		Tags:        []string{"observability"},
	}, h.QueueDepth)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "usageSeriesByGroup",
		Method:      http.MethodGet,
		Path:        "/api/v1/usage/series-by-group",
		Summary:     "Per-priority-group usage time-series (for starvation watch).",
		Tags:        []string{"observability"},
	}, h.UsageSeriesByGroup)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "gpuUtilization",
		Method:      http.MethodGet,
		Path:        "/api/v1/usage/gpu-utilization",
		Summary:     "Per-GPU-pool busy share and time to first token (queue / load / active), bucketed.",
		Tags:        []string{"observability"},
	}, h.GPUUtilization)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "usageByKey",
		Method:      http.MethodGet,
		Path:        "/api/v1/usage/by-key",
		Summary:     "Per-caller-key usage rollup (requests/tokens/dwell/$/energy).",
		Tags:        []string{"observability"},
	}, h.UsageByKey)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "keys",
		Method:      http.MethodGet,
		Path:        "/api/v1/keys",
		Summary:     "Caller keys: configured lanes plus keys seen in traffic but never assigned.",
		Tags:        []string{"observability"},
	}, h.Keys)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "groups",
		Method:      http.MethodGet,
		Path:        "/api/v1/groups",
		Summary:     "Priority groups + live per-backend admission load.",
		Tags:        []string{"observability"},
	}, h.Groups)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "entryYaml",
		Method:      http.MethodGet,
		Path:        "/api/v1/config/{kind}/{name}/yaml",
		Summary:     "One model, server or lane as YAML, for editing.",
		Tags:        []string{"config"},
	}, h.EntryYAML)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "putEntryYaml",
		Method:      http.MethodPut,
		Path:        "/api/v1/config/{kind}/{name}/yaml",
		Summary:     "Replace a model, server or lane from YAML; validated against the whole config.",
		Tags:        []string{"config"},
	}, h.PutEntryYAML)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "deleteEntry",
		Method:      http.MethodDelete,
		Path:        "/api/v1/config/{kind}/{name}",
		Summary:     "Remove a model, server or lane.",
		Tags:        []string{"config"},
	}, h.DeleteEntry)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "upsertModel",
		Method:      http.MethodPut,
		Path:        "/api/v1/config/models/{name}",
		Summary:     "Create or replace a model; validates, writes and applies it live.",
		Tags:        []string{"config"},
	}, h.UpsertModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "modelSpec",
		Method:      http.MethodGet,
		Path:        "/api/v1/config/models/{name}/spec",
		Summary:     "One model in the shape the form edits, plus the fields the form does not cover.",
		Tags:        []string{"config"},
	}, h.GetModelSpec)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "probeModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/config/models/{name}/probe",
		Summary:     "Ask a CONFIGURED model what it can do — context, slots, modalities, tools, measured footprint. Leaves it as it found it.",
		Tags:        []string{"config"},
	}, h.ProbeModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "probeCapability",
		Method:      http.MethodPost,
		Path:        "/api/v1/config/models/{name}/probe-capability",
		Summary:     "Run the manual reasoning-effect probe: walk the effort ladder, measure reasoning tokens, store the probed facts. Remote models only. Spends paid tokens.",
		Tags:        []string{"config"},
	}, h.ProbeCapability)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "trialModel",
		Method:      http.MethodPost,
		Path:        "/api/v1/config/models/trial",
		Summary:     "Spawn an uncommitted cmd, report every stage and log line, then tear it down. Writes nothing.",
		Tags:        []string{"config"},
	}, h.TrialModel)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "updateNotes",
		Method:      http.MethodPut,
		Path:        "/api/v1/config/notes/{kind}/{name}",
		Summary:     "Set the notes kept with a model, server or lane.",
		Tags:        []string{"config"},
	}, h.UpdateNotes)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "agentEnroll",
		Method:      http.MethodPost,
		Path:        "/api/v1/agents/enroll",
		Summary:     "Attach a machine using a one-time enrollment token; creates its server entry.",
		Tags:        []string{"agents"},
	}, h.AgentEnroll)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "mintEnrollmentToken",
		Method:      http.MethodPost,
		Path:        "/api/v1/agents/tokens",
		Summary:     "Mint a one-time enrollment token (admin).",
		Tags:        []string{"agents"},
	}, h.MintEnrollmentToken)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "agentHeartbeat",
		Method:      http.MethodPost,
		Path:        "/api/v1/agents/heartbeat",
		Summary:     "An agent reports that it is alive (authenticated by its own per-server token).",
		Tags:        []string{"agents"},
	}, h.AgentHeartbeat)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "cancelRequest",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/cancel",
		Summary:     "Cancel one in-flight request (queued, loading or streaming).",
		Tags:        []string{"control"},
	}, h.CancelRequest)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "activeRequests",
		Method:      http.MethodGet,
		Path:        "/api/v1/active",
		Summary:     "In-flight requests (queued / loading / streaming).",
		Tags:        []string{"observability"},
	}, h.ActiveRequests)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "reservations",
		Method:      http.MethodGet,
		Path:        "/api/v1/reservations",
		Summary:     "Live slot reservations (interactive-headroom leases).",
		Tags:        []string{"observability"},
	}, h.Reservations)

	// Requests (P62): access requests, minted keys, value adds and who may
	// file. Admin only — the page shows keys.
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "listRequests",
		Method:      http.MethodGet,
		Path:        "/api/v1/requests",
		Summary:     "Access requests (pending first), every managed key with spend, budgets, value adds and expiry, and the filing rules.",
		Tags:        []string{"requests"},
	}, h.ListRequests)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "approveRequest",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/approve",
		Summary:     "Approve a pending access request as edited; returns the issued key for a request for a new one.",
		Tags:        []string{"requests"},
	}, h.ApproveRequest)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "denyRequest",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/deny",
		Summary:     "Deny a pending access request.",
		Tags:        []string{"requests"},
	}, h.DenyRequest)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "updateManagedKey",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/keys/update",
		Summary:     "Change a key's label, group, credentials, mint permission, budgets and expiry.",
		Tags:        []string{"requests"},
	}, h.UpdateManagedKey)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "createKey",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/keys/create",
		Summary:     "Make a key from scratch (label, group, allow patterns with budgets, expiry). It starts switched OFF.",
		Tags:        []string{"requests"},
	}, h.CreateKey)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "managedKeyAction",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/keys/action",
		Summary:     "Switch a key off or on (configured or minted; it stays listed), or delete a minted one.",
		Tags:        []string{"requests"},
	}, h.ManagedKeyAction)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "editValueAdd",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/value-adds",
		Summary:     "Add, change or remove a one-time value add on a key.",
		Tags:        []string{"requests"},
	}, h.EditValueAdd)
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setRequestRules",
		Method:      http.MethodPost,
		Path:        "/api/v1/requests/rules",
		Summary:     "Replace who may file access requests: subnets, shared tokens, dashboard users.",
		Tags:        []string{"requests"},
	}, h.SetRequestRules)

	// Access: users, roles and the identity provider. Admin only; the viewer
	// gate in auth.Middleware refuses the writes before they get here.
	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "listAccess",
		Method:      http.MethodGet,
		Path:        "/api/v1/access",
		Summary:     "Dashboard users with roles and last sign-in, the identity provider (secret reference only) and the admin token setting.",
		Tags:        []string{"access"},
	}, h.ListAccess)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "upsertUser",
		Method:      http.MethodPut,
		Path:        "/api/v1/access/users",
		Summary:     "Add a dashboard user or change their role (admin | viewer).",
		Tags:        []string{"access"},
	}, h.UpsertUser)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "removeUser",
		Method:      http.MethodPost,
		Path:        "/api/v1/access/users/remove",
		Summary:     "Remove a dashboard user and revoke their sessions.",
		Tags:        []string{"access"},
	}, h.RemoveUser)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "revokeUserSessions",
		Method:      http.MethodPost,
		Path:        "/api/v1/access/users/revoke",
		Summary:     "Sign a user out everywhere: every session issued until now stops working.",
		Tags:        []string{"access"},
	}, h.RevokeUserSessions)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setIdentityProvider",
		Method:      http.MethodPut,
		Path:        "/api/v1/access/provider",
		Summary:     "Set the OpenID Connect provider: issuer, client ID, optional client secret reference, enabled.",
		Tags:        []string{"access"},
	}, h.SetIdentityProvider)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "testIdentityProvider",
		Method:      http.MethodPost,
		Path:        "/api/v1/access/provider/test",
		Summary:     "Fetch an issuer's discovery document and report the endpoints found. Sends no credentials.",
		Tags:        []string{"access"},
	}, h.TestIdentityProvider)

	gat.Register(humaAPI, g, huma.Operation{
		OperationID: "setAdminToken",
		Method:      http.MethodPost,
		Path:        "/api/v1/access/admin-token",
		Summary:     "Enable or disable the admin token. Disabling is accepted only from an SSO admin session.",
		Tags:        []string{"access"},
	}, h.SetAdminToken)

	// Finalize: ingest the OpenAPI doc, build the GraphQL schema, mount
	// /api/graphql + /api/schema/*.
	if err := gat.RegisterHuma(humaAPI, g, "/api"); err != nil {
		return nil, err
	}
	return g, nil
}
