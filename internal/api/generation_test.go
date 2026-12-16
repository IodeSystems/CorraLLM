package api

import (
	"encoding/json"
	"testing"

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
