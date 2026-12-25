package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
)

// Thinking off, as Basalt takes it (owner, 2026-12-25).
//
// Some templates have no switch that turns reasoning off: Muse Glimmer's
// "off" is its lowest strength, and the model still thinks. Basalt caps that
// thinking only with a positive budget, and it reads a budget of 0 (or none) as
// no cap at all. So a request that says thinking off (enable_thinking false,
// reasoning_effort none, thinking disabled, or llama.cpp's budget 0) goes to
// Basalt with reasoning_budget_tokens 1: one token of thought, then the
// answer. On a template that really turns thinking off, Basalt applies no
// budget, so the 1 changes nothing there.
//
// Only for a Basalt build, which its own GET /props names (a "basalt" object).
// Learned per served name and digest, beside traffic, like the replay verdict:
// the first request to an unlearned build goes as sent.

// thinkingOffState is the Proxy's per-build answer to "is this Basalt".
type thinkingOffState struct {
	basalt   sync.Map // name + "\x00" + digest -> bool
	learning sync.Map // name + "\x00" + digest -> struct{}
}

// thinkingOffBudget is the budget an "off" request goes out with on Basalt.
const thinkingOffBudget = 1

// isBasalt reports whether name's build is Basalt; ok=false while unlearned,
// and then it starts learning (once per build).
func (p *Proxy) isBasalt(name string, backend config.Model, pr *proc.Process) (basalt, ok bool) {
	if pr == nil || pr.Target == nil || pr.Target.URL == nil || isRemote(backend) {
		return false, true
	}
	key := name + "\x00" + servedDigest(backend, pr)
	if v, found := p.thinkingOff.basalt.Load(key); found {
		return v.(bool), true
	}
	if _, loaded := p.thinkingOff.learning.LoadOrStore(key, struct{}{}); loaded {
		return false, false
	}
	base := strings.TrimRight(pr.Target.URL.String(), "/")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		is, decided := propsSayBasalt(ctx, base)
		if !decided {
			// No answer (busy, down): a later request tries again.
			p.thinkingOff.learning.Delete(key)
			return
		}
		p.thinkingOff.basalt.Store(key, is)
		if is {
			slog.Info("basalt build: thinking off goes out with a budget", "model", name, "budget", thinkingOffBudget)
		}
	}()
	return false, false
}

// propsSayBasalt reads base's GET /props: Basalt names itself there. A reply
// that is not a Basalt /props (a 404, another server's) decides "no";
// decided=false only when no reply came.
func propsSayBasalt(ctx context.Context, base string) (basalt, decided bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/props", nil)
	if err != nil {
		return false, true
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return false, resp.StatusCode/100 == 4
	}
	var props struct {
		Basalt map[string]any `json:"basalt"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&props)
	return err == nil && props.Basalt != nil, true
}

// thinkingOffForBasalt sets reasoning_budget_tokens to 1 on a request that
// says thinking off and has no positive budget of its own. changed=false
// leaves the body as it was.
func thinkingOffForBasalt(body []byte) ([]byte, bool) {
	var req map[string]any
	if json.Unmarshal(body, &req) != nil {
		return body, false
	}
	if think, stated := requestWantsThinking(req); !stated || think {
		return body, false
	}
	if v, present := req["reasoning_budget_tokens"]; present {
		n, isNum := v.(float64)
		if !isNum || n != 0 {
			// A positive budget is the caller's own cap; a negative one is
			// llama.cpp's "no budget sampler", a choice too.
			return body, false
		}
	}
	req["reasoning_budget_tokens"] = thinkingOffBudget
	out, err := json.Marshal(req)
	if err != nil {
		return body, false
	}
	return out, true
}

// withThinkingOff is the chain stage: the body as name's build takes thinking
// off, and the activity note when it changed.
func (p *Proxy) withThinkingOff(body []byte, name string, backend config.Model, pr *proc.Process) ([]byte, string) {
	// The body first: only an "off" request asks what the build is.
	out, changed := thinkingOffForBasalt(body)
	if !changed {
		return body, ""
	}
	if basalt, ok := p.isBasalt(name, backend, pr); !ok || !basalt {
		return body, ""
	}
	return out, "thinking-off budget=1"
}
