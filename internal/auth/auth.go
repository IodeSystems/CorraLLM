// Package auth gates corrallm's management surface. A single admin token (read
// from, or generated into, <home>/admin.token) protects everything under /api/
// — the dashboard's GraphQL/REST ops and the load/unload control mutations. The
// OpenAI inference proxy (/v1/…) and the model web UIs (/upstream/…) are NOT
// gated here: those callers authenticate by their own API key (fairshare
// identity), and /health stays open for liveness probes.
//
// A person can also reach /api/ with an SSO session from an OpenID Connect
// sign-in (oidc.go, enabled by auth.oidc in config). The admin token keeps
// working beside it, for scripts and for recovery when the provider is down.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// CookieName carries the admin token for browser clients — EventSource (SSE)
// can't set an Authorization header, so the dashboard also sends it as a cookie.
const CookieName = "corrallm_token"

// LoadOrCreateToken returns the admin token at path, generating and writing a
// fresh 256-bit hex token (0600) if the file is missing or empty. The returned
// bool reports whether it was newly created (so the caller can log it once).
func LoadOrCreateToken(path string) (token string, created bool, err error) {
	if b, rerr := os.ReadFile(path); rerr == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, false, nil
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", false, fmt.Errorf("generate admin token: %w", err)
	}
	t := hex.EncodeToString(raw)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, fmt.Errorf("create token dir: %w", err)
	}
	if err := os.WriteFile(path, []byte(t+"\n"), 0o600); err != nil {
		return "", false, fmt.Errorf("write admin token: %w", err)
	}
	return t, true, nil
}

// agentPaths are /api/ routes that carry their OWN credential and must not be
// gated on the admin token.
//
// An agent is not an operator. Handing every attached machine the credential
// that can unload models, cancel requests and start bench runs — just so it can
// say "I am alive" — would make the blast radius of one compromised agent the
// whole daemon. These routes authenticate against that server's own agent token
// inside the handler instead.
var agentPaths = []string{
	"/api/v1/agents/heartbeat",
	// Enrollment is how a machine with NO credential attaches. Requiring the
	// admin token here would defeat the purpose: the enrolling machine would
	// need the credential that can unload models and cancel requests, and the
	// one-time token exists precisely so it does not.
	"/api/v1/agents/enroll",
}

func selfAuthenticating(path string) bool {
	for _, p := range agentPaths {
		if path == p {
			return true
		}
	}
	// Pool leases (P78 §7) are called by an extension's own process with its
	// per-extension lease token, checked in the handler. Exactly the
	// collection or ONE id segment: no "/" or dot segment that a router
	// could resolve somewhere else.
	if path == leasePath {
		return true
	}
	id, ok := strings.CutPrefix(path, leasePath+"/")
	return ok && id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

const leasePath = "/api/v1/leases"

// callerKeyPaths are the /api routes a gateway caller key may read on its own
// behalf when the request carries no admin credential: the handler then
// authenticates the key and answers only for that key's requests. GET only.
var callerKeyPaths = map[string]bool{
	"/api/v1/generation": true,
}

type callerKeyAuthKey struct{}

// CallerKeyAuth reports that the middleware let r through to a callerKeyPaths
// handler with no admin or session identity: the handler must authenticate a
// caller key and scope its answer to it. False under --insecure (no gate) and
// for an admin or session caller.
func CallerKeyAuth(ctx context.Context) bool {
	v, _ := ctx.Value(callerKeyAuthKey{}).(bool)
	return v
}

// Middleware gates /api/ requests on the admin token (Authorization: Bearer, or
// the CookieName cookie) or, when sso is non-nil, a valid SSO session cookie.
// All other paths pass through untouched, as do the agent routes, which verify
// their own per-server credential.
//
// The resolved Identity rides in the request context. A viewer session is
// refused any request readOnly does not clear, with 403 — here, before any
// handler, so a write route added later is covered without opting in.
func Middleware(token string, sso *SSO) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/api/") || selfAuthenticating(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			if sso.tokenOn() && authorized(r, token) {
				// Re-issue the cookie whenever a Bearer request arrives without a
				// matching one. The dashboard holds the token in localStorage and
				// MIRRORS it into a cookie, because EventSource cannot set headers
				// — so /api/v1/events is cookie-only. Those two stores expire
				// differently: a session cookie dies with the browser while
				// localStorage does not, leaving a signed-in dashboard whose live
				// stream 401s forever with no way to notice or recover.
				//
				// Refreshing it here means any authenticated call heals the
				// mismatch, and the client no longer has to keep them in step.
				refreshCookie(w, r, token)
				next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), Identity{Role: RoleAdmin})))
				return
			}
			if id, ok := sso.Session(r); ok && sameOrigin(r) {
				if id.Role != RoleAdmin && !readOnly(r) {
					denyReadOnly(w)
					return
				}
				next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
				return
			}
			if callerKeyPaths[r.URL.Path] && r.Method == http.MethodGet {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKeyAuthKey{}, true)))
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="corrallm"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"auth","message":"admin token required"}}`))
		})
	}
}

// DashboardAdmin reports whether r comes from a signed-in admin dashboard:
// the admin-token cookie (while the token is enabled) or an admin SSO session
// from the same origin. Cookies only — the Bearer slot on /v1 is the caller's
// corrallm key, not a dashboard credential.
func DashboardAdmin(r *http.Request, token string, sso *SSO) bool {
	if sso.tokenOn() && token != "" {
		if c, err := r.Cookie(CookieName); err == nil && tokenEqual(c.Value, token) {
			return true
		}
	}
	if id, ok := sso.Session(r); ok && id.Role == RoleAdmin && sameOrigin(r) {
		return true
	}
	return false
}

// authorized reports whether r presents the admin token (constant-time compared).
func authorized(r *http.Request, token string) bool {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		if tokenEqual(strings.TrimPrefix(h, "Bearer "), token) {
			return true
		}
	}
	if c, err := r.Cookie(CookieName); err == nil {
		return tokenEqual(c.Value, token)
	}
	return false
}

func tokenEqual(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// sameOrigin refuses a session-cookie request a browser marked as coming from
// another site. The session cookie is SameSite=Lax, which still rides along on
// a cross-site top-level GET; this closes that for /api. Absent (non-browser
// clients) and "none" (typed into the address bar) pass.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return false
}

// CallerKeyAuthContextForTest marks ctx as the middleware does for a caller
// key on a callerKeyPaths route. For other packages' tests.
func CallerKeyAuthContextForTest(ctx context.Context) context.Context {
	return context.WithValue(ctx, callerKeyAuthKey{}, true)
}
