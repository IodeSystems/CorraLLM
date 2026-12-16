package api

// generation.go — GET /api/v1/generation?id=, OpenRouter's lookup of one
// generation (https://openrouter.ai/docs/api/api-reference/generations/get-generation),
// in its shape, so a client written for OpenRouter (agentkit's
// Client.Generation) reads corrallm's the same way.
//
// The id is either the body "id" the caller received (the upstream's own, or
// the request id corrallm put there when the upstream sent none) or the
// X-Corrallm-Request-Id. Metadata only, never payloads: what served it, the
// attempts it took, tokens, cost. Fields corrallm does not know are omitted.

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/corrallm/internal/auth"
	"github.com/iodesystems/corrallm/internal/store"
)

// GenerationInput is OpenRouter's query: one id.
type GenerationInput struct {
	ID string `query:"id" required:"true" maxLength:"256" doc:"The reply body's id, or the X-Corrallm-Request-Id."`
	// A caller key (without an admin credential) sees only its own requests.
	CorrallmKey   string `header:"X-Corrallm-Key" doc:"A caller key: answers only for that key's requests. Or send it as Authorization: Bearer."`
	Authorization string `header:"Authorization" hidden:"true"`
}

// GenerationProviderResponse is one attempt: an answer, a refusal, a fail-over.
type GenerationProviderResponse struct {
	EndpointID     string `json:"endpoint_id,omitempty" doc:"What answered: X-Corrallm-Served-Digest (the backend's command and model files, or the remote upstream). Absent on an attempt nothing answered."`
	ID             string `json:"id,omitempty" doc:"The upstream's own id for its reply."`
	ModelPermaslug string `json:"model_permaslug" doc:"The upstream's model name, as its reply gave it; else the member's name."`
	ProviderName   string `json:"provider_name" doc:"The lane member (corrallm model) of this attempt: the one that answered, or the one that refused."`
	Status         int    `json:"status" doc:"The HTTP status of this attempt."`
	Latency        int64  `json:"latency" doc:"Milliseconds this attempt took."`
}

// Generation is OpenRouter's generation record, as far as corrallm knows it.
type Generation struct {
	ID                     string                       `json:"id" doc:"The body id the caller received: the upstream's, else the request id."`
	RequestID              string                       `json:"request_id" doc:"X-Corrallm-Request-Id: every attempt of this request carries it."`
	UpstreamID             string                       `json:"upstream_id,omitempty" doc:"The upstream's own id for the reply."`
	Model                  string                       `json:"model" doc:"The model that answered, as the upstream named it; else the member's name."`
	ProviderName           *string                      `json:"provider_name" doc:"The lane member (corrallm model) that answered, as X-Corrallm-Served; null when nothing did."`
	Router                 string                       `json:"router,omitempty" doc:"The lane or alias the caller asked for, when it is not the model that answered."`
	APIType                string                       `json:"api_type" doc:"completions, embeddings, rerank, image, tts or stt, from the route."`
	CreatedAt              string                       `json:"created_at" doc:"When the request's first attempt arrived, ISO 8601."`
	Streamed               bool                         `json:"streamed"`
	FinishReason           string                       `json:"finish_reason,omitempty"`
	NativeFinishReason     string                       `json:"native_finish_reason,omitempty"`
	TokensPrompt           int                          `json:"tokens_prompt"`
	TokensCompletion       int                          `json:"tokens_completion"`
	NativeTokensPrompt     int                          `json:"native_tokens_prompt"`
	NativeTokensCompletion int                          `json:"native_tokens_completion"`
	NativeTokensCached     int                          `json:"native_tokens_cached"`
	NativeTokensReasoning  *int                         `json:"native_tokens_reasoning,omitempty" doc:"Absent when unmeasured."`
	Latency                int64                        `json:"latency" doc:"Milliseconds the answering attempt took."`
	TotalCost              float64                      `json:"total_cost" doc:"USD over every attempt (usage.cost's figure; read usage.cost_source on the reply for bill vs estimate)."`
	Usage                  float64                      `json:"usage" doc:"Same as total_cost."`
	ProviderResponses      []GenerationProviderResponse `json:"provider_responses" doc:"Every attempt, oldest first."`
}

// GenerationOutput is OpenRouter's envelope: {"data": {...}}.
type GenerationOutput struct {
	Body struct {
		Data Generation `json:"data"`
	}
}

// Generation looks a request up by its body id or request id. An admin (or a
// dashboard session) sees any request; a caller key, only its own: another
// key's id answers 404, as an unknown one does, so existence is not told.
func (h *Handlers) Generation(ctx context.Context, in *GenerationInput) (*GenerationOutput, error) {
	ownKey := ""
	if auth.CallerKeyAuth(ctx) {
		if h.Proxy == nil {
			return nil, huma.Error401Unauthorized("a caller key corrallm knows is required")
		}
		hdr := http.Header{}
		hdr.Set("X-Corrallm-Key", in.CorrallmKey)
		hdr.Set("Authorization", in.Authorization)
		key, refused := h.Proxy.AuthenticateCaller(hdr)
		if refused != "" {
			return nil, huma.Error401Unauthorized(refused)
		}
		ownKey = key
	}
	rows, err := h.Store.ActivityByTicket(in.ID, activityByRequestLimit)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		t, err := h.Store.ActivityByUpstreamID(in.ID)
		if err != nil {
			return nil, err
		}
		if rows, err = h.Store.ActivityByTicket(t, activityByRequestLimit); err != nil {
			return nil, err
		}
	}
	if ownKey != "" {
		for _, a := range rows {
			if a.Key != ownKey {
				rows = nil
				break
			}
		}
	}
	if len(rows) == 0 {
		return nil, huma.Error404NotFound("no generation with that id (it may be older than the activity retention)")
	}
	out := &GenerationOutput{}
	out.Body.Data = generationOf(rows)
	return out, nil
}

// generationOf folds one request's rows (oldest first) into its record.
func generationOf(rows []store.Activity) Generation {
	g := Generation{
		RequestID: rows[0].Ticket,
		CreatedAt: time.UnixMilli(rows[0].TS).UTC().Format("2006-01-02T15:04:05.000Z"),
		APIType:   apiTypeOf(rows[0].Path),
	}
	var won *store.Activity
	for i := range rows {
		a := &rows[i]
		g.TotalCost += a.CostUSD
		name := a.Served
		if a.RefusedBy != "" {
			name = a.RefusedBy
		}
		g.ProviderResponses = append(g.ProviderResponses, GenerationProviderResponse{
			EndpointID: a.ServedDigest, ID: a.UpstreamID,
			ModelPermaslug: firstNonEmpty(a.UpstreamModel, name), ProviderName: name,
			Status: a.Status, Latency: a.DwellMS,
		})
		if a.ServedDigest != "" && a.Status >= 200 && a.Status < 300 {
			won = a
		}
	}
	g.Usage = g.TotalCost
	last := &rows[len(rows)-1]
	g.ID = firstNonEmpty(last.UpstreamID, g.RequestID)
	g.Model = firstNonEmpty(last.UpstreamModel, last.Served)
	if won == nil {
		return g
	}
	served := won.Served
	g.ProviderName = &served
	g.ID = firstNonEmpty(won.UpstreamID, g.RequestID)
	g.UpstreamID = won.UpstreamID
	g.Model = firstNonEmpty(won.UpstreamModel, won.Served)
	if won.Requested != "" && won.Requested != won.Served {
		g.Router = won.Requested
	}
	g.Streamed = won.Streamed
	g.FinishReason, g.NativeFinishReason = won.FinishReason, won.FinishReason
	g.TokensPrompt, g.TokensCompletion = won.PromptTokens, won.CompletionTokens
	g.NativeTokensPrompt, g.NativeTokensCompletion = won.PromptTokens, won.CompletionTokens
	g.NativeTokensCached = won.CachedTokens
	if won.ReasoningMeasured {
		n := won.ReasoningTokens
		g.NativeTokensReasoning = &n
	}
	g.Latency = won.DwellMS
	return g
}

// apiTypeOf is OpenRouter's api_type for a route.
func apiTypeOf(path string) string {
	switch {
	case strings.Contains(path, "/embeddings"):
		return "embeddings"
	case strings.Contains(path, "/rerank"):
		return "rerank"
	case strings.Contains(path, "/images"):
		return "image"
	case strings.Contains(path, "/audio/speech"):
		return "tts"
	case strings.Contains(path, "/audio/"):
		return "stt"
	}
	return "completions"
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
