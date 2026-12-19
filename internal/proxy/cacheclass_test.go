package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/iodesystems/corrallm/internal/config"
)

func TestStripCacheClassKeepsLocalDropsRemote(t *testing.T) {
	mk := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set(HeaderCacheClass, "protected")
		r.Header.Set(HeaderCacheProtect, "600")
		r.Header.Set(HeaderCacheTag, "aw4-1")
		return r
	}
	local, _ := url.Parse("http://127.0.0.1:5824")
	r := mk()
	stripCacheClass(r, &config.ProxyTarget{URL: local})
	if r.Header.Get(HeaderCacheClass) != "protected" || r.Header.Get(HeaderCacheTag) != "aw4-1" {
		t.Fatalf("a local backend lost the cache class headers: %v", r.Header)
	}
	remote, _ := url.Parse("https://openrouter.ai")
	r = mk()
	stripCacheClass(r, &config.ProxyTarget{URL: remote})
	for _, h := range []string{HeaderCacheClass, HeaderCacheProtect, HeaderCacheTag} {
		if r.Header.Get(h) != "" {
			t.Fatalf("%s reached a remote provider", h)
		}
	}
}

func TestCacheClassRefusesBadRequests(t *testing.T) {
	p := &Proxy{}
	for _, c := range []struct{ method, body, want string }{
		{http.MethodGet, "", "use POST"},
		{http.MethodPost, `{}`, "name a session or a tag"},
		{http.MethodPost, `{"session":"s","class":"gold"}`, "class:"},
		{http.MethodPost, `not json`, "body:"},
	} {
		w := httptest.NewRecorder()
		p.handleCacheClass(w, httptest.NewRequest(c.method, "/v1/cache/class", strings.NewReader(c.body)))
		if w.Code/100 != 4 || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %q: %d %s, want a 4xx naming %q", c.method, c.body, w.Code, w.Body.String(), c.want)
		}
	}
}
