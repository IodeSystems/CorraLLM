package proxy

import (
	"io"
	"net/http"
	"strings"
)

// GET /v1/props?model=<id> (also /props?model=<id>, where llama-server has it):
// the model's backend's own /props, unchanged — llama.cpp's and basalt's
// {chat_template, default_generation_settings: {n_ctx, ...}, total_slots, ...}.
// Clients read the chat template from it (does the model want its reasoning
// sent back inside a tool-calling turn?) and the backend's context window.
//
// The caller's key must reach the model, as for inference (403 otherwise). One
// model, not a lane: lane members have different templates. A local model is
// loaded if it is not, as /v1/tokenize does. A remote provider, or a backend
// with no /props route, gets a JSON 404 saying so.
//
// Untracked, as /v1/tokenize is: no admission slot, no activity row, no spend.
// Without ?model= the request is refused (400) rather than guessing — at the
// root that is also what keeps /props from falling through to the web UI.
func (p *Proxy) handleProps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "use GET")
		return
	}
	served := strings.TrimSpace(r.URL.Query().Get("model"))
	if served == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"name the model: GET "+r.URL.Path+"?model=<id>")
		return
	}
	cands, ok := p.config().ResolveServed(served)
	if !ok || len(cands) == 0 || cands[0].Model.Disabled {
		writeJSONError(w, http.StatusNotFound, "not_found_error", p.noSuchModel(served))
		return
	}
	if len(cands) > 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"props needs a model, not a lane: "+served+" has members with different chat templates")
		return
	}
	if kept, why := p.filterByAccess(r, cands, p.resolveCaller(callerKey(r))); len(kept) == 0 {
		writeJSONError(w, http.StatusForbidden, "permission_error", why)
		return
	}
	name, m := cands[0].Name, cands[0].Model
	if isRemote(m) {
		writeJSONError(w, http.StatusNotFound, "not_found_error",
			"model \""+name+"\" is a remote provider; it has no /props")
		return
	}
	base, done, ok := p.tokenizerTarget(w, r, name, m)
	if !ok {
		return
	}
	defer done()
	forwardProps(w, r, name, base)
}

// forwardProps copies the backend's GET /props reply. A backend without the
// route (404, 405, or a 2xx that is not JSON) gets corrallm's JSON 404.
func forwardProps(w http.ResponseWriter, r *http.Request, name, base string) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/props", nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "server_error", "backend /props: "+err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()
	ct := resp.Header.Get("Content-Type")
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed ||
		(resp.StatusCode/100 == 2 && !strings.Contains(ct, "json")):
		writeJSONError(w, http.StatusNotFound, "not_found_error",
			"model \""+name+"\"'s backend has no /props")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}
