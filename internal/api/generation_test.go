package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/corrallm/internal/auth"
	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
	"github.com/iodesystems/corrallm/internal/proxy"
	"github.com/iodesystems/corrallm/internal/sched"
	"github.com/iodesystems/corrallm/internal/store"
)

func TestGenerationOfARefusalThenAnAnswer(t *testing.T) {
	rows := []store.Activity{
		{TS: 1765800000000, Ticket: "tkt_a", Served: "coding", Requested: "coding", RefusedBy: "or-qwen", Status: 429, DwellMS: 4, Path: "/v1/chat/completions"},
		{TS: 1765800000010, Ticket: "tkt_a", Served: "local-qwen4", Requested: "coding", Status: 200, DwellMS: 900,
			ServedDigest: "sha256:86bb3b0bef01dbbe", UpstreamID: "chatcmpl-9", UpstreamModel: "qwen4-35b-a3b", Streamed: true,
			PromptTokens: 30, CompletionTokens: 5, CachedTokens: 10, ReasoningTokens: 2, ReasoningMeasured: true,
			FinishReason: "stop", CostUSD: 0.001, Path: "/v1/chat/completions"},
	}
	g := generationOf(rows)
	if g.ID != "chatcmpl-9" || g.RequestID != "tkt_a" || g.UpstreamID != "chatcmpl-9" || g.Model != "qwen4-35b-a3b" ||
		g.ProviderName == nil || *g.ProviderName != "local-qwen4" || g.Router != "coding" || !g.Streamed ||
		g.TokensPrompt != 30 || g.NativeTokensCached != 10 || g.NativeTokensReasoning == nil || *g.NativeTokensReasoning != 2 ||
		g.TotalCost != 0.001 || g.APIType != "completions" || g.CreatedAt != "2025-12-15T12:00:00.000Z" {
		b, _ := json.Marshal(g)
		t.Errorf("generation = %s", b)
	}
	if len(g.ProviderResponses) != 2 {
		t.Fatalf("provider_responses = %+v, want both attempts", g.ProviderResponses)
	}
	r0, r1 := g.ProviderResponses[0], g.ProviderResponses[1]
	if r0.ProviderName != "or-qwen" || r0.Status != 429 || r0.EndpointID != "" {
		t.Errorf("refusal = %+v, want or-qwen 429 with no endpoint", r0)
	}
	if r1.ProviderName != "local-qwen4" || r1.Status != 200 || r1.EndpointID != "sha256:86bb3b0bef01dbbe" || r1.ModelPermaslug != "qwen4-35b-a3b" || r1.ID != "chatcmpl-9" {
		t.Errorf("answer = %+v", r1)
	}
}

func TestGenerationNobodyAnswered(t *testing.T) {
	g := generationOf([]store.Activity{{TS: 1, Ticket: "tkt_b", Served: "coding", Status: 503}})
	b, _ := json.Marshal(g)
	if g.ProviderName != nil || g.ID != "tkt_b" || len(g.ProviderResponses) != 1 {
		t.Errorf("unanswered = %s", b)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if v, ok := m["provider_name"]; !ok || v != nil {
		t.Errorf("provider_name = %v (present %v), want null as OpenRouter", v, ok)
	}
}

// A caller key sees its own requests and no one else's; an unknown or
// missing key sees nothing; an admin sees all.
func TestGenerationScopedToTheCallersKey(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Keys: map[string]config.KeyPolicy{"alice": {}, "bob": {}}}
	mgr := proc.NewManager(cfg)
	t.Cleanup(mgr.Shutdown)
	h := &Handlers{Store: st, Proxy: proxy.New(cfg, mgr, sched.New(), st)}
	for _, a := range []store.Activity{
		{TS: 1, Key: "alice", Ticket: "tkt_a", Served: "m", Status: 200, ServedDigest: "sha256:aa", UpstreamID: "chatcmpl-a", Path: "/v1/chat/completions"},
		{TS: 2, Key: "bob", Ticket: "tkt_b", Served: "m", Status: 200, ServedDigest: "sha256:bb", Path: "/v1/chat/completions"},
	} {
		if err := st.InsertActivity(a); err != nil {
			t.Fatal(err)
		}
	}
	keyCtx := auth.CallerKeyAuthContextForTest(context.Background())
	get := func(ctx context.Context, in GenerationInput) (*GenerationOutput, int) {
		out, err := h.Generation(ctx, &in)
		if err == nil {
			return out, 200
		}
		var se huma.StatusError
		if errors.As(err, &se) {
			return nil, se.GetStatus()
		}
		t.Fatalf("error %v", err)
		return nil, 0
	}
	if out, c := get(keyCtx, GenerationInput{ID: "chatcmpl-a", CorrallmKey: "alice"}); c != 200 || out.Body.Data.RequestID != "tkt_a" {
		t.Errorf("alice by her body id: %d", c)
	}
	if _, c := get(keyCtx, GenerationInput{ID: "tkt_a", Authorization: "Bearer alice"}); c != 200 {
		t.Errorf("alice by bearer: %d, want 200", c)
	}
	if _, c := get(keyCtx, GenerationInput{ID: "tkt_a", CorrallmKey: "bob"}); c != 404 {
		t.Errorf("bob asking for alice's: %d, want 404", c)
	}
	if _, c := get(keyCtx, GenerationInput{ID: "tkt_b", CorrallmKey: "mallory"}); c != 401 {
		t.Errorf("unknown key: %d, want 401", c)
	}
	if _, c := get(keyCtx, GenerationInput{ID: "tkt_b"}); c != 401 {
		t.Errorf("no key: %d, want 401", c)
	}
	if _, c := get(context.Background(), GenerationInput{ID: "tkt_b"}); c != 200 {
		t.Errorf("admin (no caller-key mark): %d, want 200", c)
	}
}
