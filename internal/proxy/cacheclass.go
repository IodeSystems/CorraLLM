package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
)

// Cache classes (Basalt's serve/api/cache_class.py): a request's say in how
// its conversation's park leaves the backend's conversation cache. corrallm
// passes the headers through to a local backend and keeps them from a remote
// provider, where they mean nothing and say something about the caller.
//
//	X-Cache-Class: ephemeral | normal | protected
//	X-Cache-Protect: seconds a protected claim lasts (the backend caps it at 1800)
//	X-Cache-Tag: the session its parks belong to (default: the backend's session id)
//
// POST /v1/cache/class {"session"|"tag", "class", "protect_s"} re-classes a
// session's conversations on every running local backend: "ephemeral" (the
// default) is a release, so a finished session's parks leave first and are
// never written to disk.
const (
	HeaderCacheClass   = "X-Cache-Class"
	HeaderCacheProtect = "X-Cache-Protect"
	HeaderCacheTag     = "X-Cache-Tag"
)

// stripCacheClass drops the cache-class headers from a request bound for a
// target that is not on this machine.
func stripCacheClass(req *http.Request, t *config.ProxyTarget) {
	if t == nil || t.URL == nil || config.IsLocalHost(t.URL.Hostname()) {
		return
	}
	req.Header.Del(HeaderCacheClass)
	req.Header.Del(HeaderCacheProtect)
	req.Header.Del(HeaderCacheTag)
}

type cacheClassReq struct {
	Session  string   `json:"session,omitempty"`
	Tag      string   `json:"tag,omitempty"`
	Class    string   `json:"class,omitempty"`
	ProtectS *float64 `json:"protect_s,omitempty"`
}

type cacheClassRow struct {
	Model   string `json:"model"`
	Changed int    `json:"changed"`
	Error   string `json:"error,omitempty"`
}

// cacheClassTargets is every running local backend's base URL, by model name.
// Nothing is loaded for this: a backend that is not running holds nothing.
func (p *Proxy) cacheClassTargets() map[string]string {
	cfg := p.config()
	out := map[string]string{}
	for _, rm := range p.mgr.Snapshot().Models {
		if rm.Remote || rm.State != string(proc.StateReady) {
			continue
		}
		m, ok := cfg.Models[rm.ModelName]
		if !ok || isRemote(m) {
			continue
		}
		t, err := m.ProxyTarget()
		if err != nil || t == nil || t.URL == nil {
			continue
		}
		out[rm.ModelName] = strings.TrimRight(t.URL.String(), "/") + t.BasePath
	}
	return out
}

var cacheClassClient = &http.Client{Timeout: 90 * time.Second}

func (p *Proxy) handleCacheClass(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "use POST")
		return
	}
	var q cacheClassReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&q); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "body: "+err.Error())
		return
	}
	if q.Session == "" && q.Tag == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "name a session or a tag")
		return
	}
	switch q.Class {
	case "":
		q.Class = "ephemeral"
	case "ephemeral", "normal", "protected":
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "class: ephemeral, normal or protected")
		return
	}
	body, _ := json.Marshal(q)
	rows := []cacheClassRow{}
	changed := 0
	for name, base := range p.cacheClassTargets() {
		row := cacheClassRow{Model: name}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, base+"/v1/cache/class", bytes.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := cacheClassClient.Do(req)
		if err != nil {
			row.Error = err.Error()
			rows = append(rows, row)
			continue
		}
		var got struct {
			Changed int `json:"changed"`
		}
		ok := resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&got) == nil
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			continue // a backend without cache classes holds nothing to re-class
		}
		if !ok {
			row.Error = "backend answered " + resp.Status
		}
		row.Changed = got.Changed
		changed += got.Changed
		rows = append(rows, row)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"class": q.Class, "changed": changed, "models": rows})
}
