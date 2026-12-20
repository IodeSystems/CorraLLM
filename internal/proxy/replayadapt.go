package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iodesystems/agentkit/adapt"
	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
)

// Reasoning replay, adapted on the final hop (owner, 2026-12-19).
//
// A client sends the best request: its assistant messages carry their earlier
// reasoning (reasoning_content, reasoning, reasoning_details). corrallm is the
// one place that knows which backend, which build, will read it, so it adjusts
// the request here, from agentkit/adapt's verdict for that backend:
//
//	renders       kept: the template puts it in the prompt
//	requires_all  kept: the API refuses a tool turn without it
//	ignores       dropped: the prompt is the same either way, so only bytes go
//	refuses       dropped: the backend would answer 400
//	unknown       kept: the best request, unchanged
//
// A verdict is keyed on the served name AND the served digest (the spawned
// command, which pins the tool build, plus the model files; HeaderServedDigest),
// so a new build, new weights or a new command make the old verdict stop
// applying. A local backend's verdict comes from its own GET /props (the
// template caps flag, else the template), else a two-request probe sent to the
// backend directly; a remote one's from agentkit's family table, until a 4xx
// teaches a refusal. Learning runs beside traffic, never in front of it: the
// first request to an unknown build goes as sent.
//
// The reply says what was done in HeaderReasoning, and the activity row's note
// names a drop, so the effect can be queried per member.

// HeaderReasoning is what corrallm did with the request's replayed reasoning:
// "kept" or "dropped", then the verdict and what it rests on. Absent when the
// request carried none.
const HeaderReasoning = "X-Corrallm-Reasoning"

// replayState is the Proxy's verdicts and the learning in flight.
type replayState struct {
	cache    adapt.Cache
	learning sync.Map // name + "\x00" + digest -> struct{}: one learn per build
	seen     sync.Map // name -> *replaySeen: what the stage did, since start
}

// replaySeen counts what the stage did for one served name since start, so
// GET /v1/reasoning shows whether replay reaches a backend at all.
type replaySeen struct {
	kept, dropped atomic.Int64
	mu            sync.Mutex
	last          string // the last header value
	lastAt        time.Time
}

func (s *replayState) count(name, header string, dropped bool) {
	v, _ := s.seen.LoadOrStore(name, &replaySeen{})
	rs := v.(*replaySeen)
	if dropped {
		rs.dropped.Add(1)
	} else {
		rs.kept.Add(1)
	}
	rs.mu.Lock()
	rs.last, rs.lastAt = header, time.Now()
	rs.mu.Unlock()
}

// replayLearnTimeout bounds one learn: the /props read and the probe's two
// one-token requests. A backend busy past this teaches nothing this time.
const replayLearnTimeout = 2 * time.Minute

// carriesReplay reports whether a chat body may carry replayed reasoning: the
// cheap test before any parse.
func carriesReplay(body []byte) bool {
	return bytes.Contains(body, []byte(`"reasoning`))
}

// replayVerdict is the verdict for name served by pr. With nothing learned for
// this build it starts learning (once per build) and answers from the family
// table meanwhile.
func (p *Proxy) replayVerdict(name string, backend config.Model, pr *proc.Process) adapt.Verdict {
	fp := adapt.Fingerprint(servedDigest(backend, pr))
	if v, ok := p.replay.cache.Get(name, fp); ok {
		return v
	}
	p.learnReplay(name, backend, pr, fp)
	return adapt.ReplayFromFamily(firstNonEmpty(backend.Upstream, name))
}

// learnReplay learns name's verdict for build fp in the background: a local
// backend's /props, else the probe. A remote backend is not asked: it has no
// /props, and a probe would spend. Once per (name, fp) per process.
func (p *Proxy) learnReplay(name string, backend config.Model, pr *proc.Process, fp adapt.Fingerprint) {
	if pr == nil || pr.Target == nil || pr.Target.URL == nil || isRemote(backend) || fp == "" {
		return
	}
	if _, loaded := p.replay.learning.LoadOrStore(name+"\x00"+string(fp), struct{}{}); loaded {
		return
	}
	base := strings.TrimRight(pr.Target.URL.String(), "/")
	model := firstNonEmpty(upstreamID(backend, pr), name)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), replayLearnTimeout)
		defer cancel()
		v := replayFromBackend(ctx, base, model)
		if !v.Known() {
			// Nothing decided; let a later request on this build try again.
			p.replay.learning.Delete(name + "\x00" + string(fp))
			return
		}
		v.Fingerprint = fp
		if p.replay.cache.Put(name, v) {
			slog.Info("reasoning replay learned", "model", name, "replay", string(v.Replay),
				"source", string(v.Source), "evidence", v.Evidence, "digest", string(fp))
		}
	}()
}

// replayFromBackend asks one local backend: its /props first, then the probe.
func replayFromBackend(ctx context.Context, base, model string) adapt.Verdict {
	if body, ok := getReplayJSON(ctx, base+"/props"); ok {
		if v := adapt.ReplayFromProps(body); v.Known() {
			return v
		}
	}
	v, err := adapt.ProbeReplay(ctx, model, func(ctx context.Context, body []byte) (adapt.ProbeResult, error) {
		return postProbe(ctx, base+"/v1/chat/completions", body)
	})
	if err != nil {
		slog.Debug("reasoning replay probe", "base", base, "err", err)
		return adapt.Verdict{}
	}
	return v
}

func getReplayJSON(ctx context.Context, url string) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return b, err == nil
}

func postProbe(ctx context.Context, url string, body []byte) (adapt.ProbeResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return adapt.ProbeResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return adapt.ProbeResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var u struct {
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(b, &u)
	return adapt.ProbeResult{Status: resp.StatusCode, Body: b, PromptTokens: u.Usage.PromptTokens,
		Fingerprint: adapt.FromHeader(resp.Header)}, nil
}

// adaptReplay is the chain stage: the body adjusted to the backend's verdict,
// the header value, and the note for the activity row ("" when nothing was
// dropped).
func (p *Proxy) adaptReplay(body []byte, name string, backend config.Model, pr *proc.Process) (out []byte, header, note string) {
	v := p.replayVerdict(name, backend, pr)
	out, changes := adapt.Request(body, v)
	verdict := string(v.Replay)
	if verdict == "" {
		verdict = "unknown"
	}
	if v.Source != "" {
		verdict += " (" + string(v.Source) + ")"
	}
	if len(changes) == 0 {
		p.replay.count(name, "kept; "+verdict, false)
		return out, "kept; " + verdict, ""
	}
	p.replay.count(name, "dropped; "+verdict, true)
	return out, "dropped; " + verdict, "reasoning " + changes[0].What + ": " + changes[0].Why
}

// learnReplayRefusal records a 4xx that names the replayed field, against the
// build that answered, so the next request to it goes without the field.
func (p *Proxy) learnReplayRefusal(name, digest string, status int, respBody, sent []byte) {
	if status/100 != 4 || !carriesReplay(sent) {
		return
	}
	v := adapt.ReplayFromRefusal(status, respBody, sent)
	if !v.Known() {
		return
	}
	v.Fingerprint = adapt.Fingerprint(digest)
	if p.replay.cache.Put(name, v) {
		slog.Info("reasoning replay learned", "model", name, "replay", string(v.Replay),
			"source", string(v.Source), "evidence", v.Evidence, "digest", digest)
	}
}

// replayVerdictView is one held verdict, as GET /v1/reasoning shows it.
type replayVerdictView struct {
	Model       string    `json:"model"`
	Replay      string    `json:"replay"`
	Source      string    `json:"source"`
	Evidence    string    `json:"evidence,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	At          time.Time `json:"at,omitzero"`
}

// replaySeenView is what the stage did for one served name since start.
type replaySeenView struct {
	Model   string    `json:"model"`
	Kept    int64     `json:"kept"`
	Dropped int64     `json:"dropped"`
	Last    string    `json:"last"`
	LastAt  time.Time `json:"last_at"`
}

// handleReasoning answers GET /v1/reasoning: each held verdict (the build it
// was taken on, what it rests on) and, per served name, how many requests
// carrying replayed reasoning kept or dropped it since start. A name with no
// held verdict is answered from agentkit's family table on each request.
func (p *Proxy) handleReasoning(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "use GET")
		return
	}
	verdicts := []replayVerdictView{}
	for name, v := range p.replay.cache.All() {
		verdicts = append(verdicts, replayVerdictView{Model: name, Replay: string(v.Replay), Source: string(v.Source),
			Evidence: v.Evidence, Fingerprint: string(v.Fingerprint), At: v.At})
	}
	sort.Slice(verdicts, func(i, j int) bool { return verdicts[i].Model < verdicts[j].Model })
	seen := []replaySeenView{}
	p.replay.seen.Range(func(k, v any) bool {
		rs := v.(*replaySeen)
		rs.mu.Lock()
		last, at := rs.last, rs.lastAt
		rs.mu.Unlock()
		seen = append(seen, replaySeenView{Model: k.(string), Kept: rs.kept.Load(), Dropped: rs.dropped.Load(), Last: last, LastAt: at})
		return true
	})
	sort.Slice(seen, func(i, j int) bool { return seen[i].Model < seen[j].Model })
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"verdicts": verdicts, "requests": seen})
}
