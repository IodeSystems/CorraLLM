package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// GET /api/v1/generation without an admin credential reaches its handler
// marked for a caller-key check; nothing else under /api does.
func TestCallerKeyPathFallsThroughMarked(t *testing.T) {
	var marked, reached bool
	var id bool
	h := Middleware("admin-secret", nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached, marked = true, CallerKeyAuth(r.Context())
		_, id = IdentityFrom(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	do := func(method, path, bearer string) int {
		reached, marked, id = false, false, false
		r := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do(http.MethodGet, "/api/v1/generation?id=x", "some-caller-key"); c != 200 || !reached || !marked || id {
		t.Errorf("caller key GET: %d reached %v marked %v identity %v, want through, marked, no identity", c, reached, marked, id)
	}
	if c := do(http.MethodGet, "/api/v1/generation?id=x", "admin-secret"); c != 200 || marked || !id {
		t.Errorf("admin GET: %d marked %v identity %v, want the admin identity, unmarked", c, marked, id)
	}
	if c := do(http.MethodPost, "/api/v1/generation", "some-caller-key"); c != http.StatusUnauthorized || reached {
		t.Errorf("caller key POST = %d (reached %v), want 401", c, reached)
	}
	for _, p := range []string{"/api/v1/activity/by-request?id=x", "/api/v1/activity", "/api/v1/generation/x"} {
		if c := do(http.MethodGet, p, "some-caller-key"); c != http.StatusUnauthorized || reached {
			t.Errorf("caller key on %s = %d, want 401: only the generation route takes a caller key", p, c)
		}
	}
}
