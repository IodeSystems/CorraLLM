package proxy

import (
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"testing"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/proc"
)

// An audit of a compromised upstream or build needs, per reply, WHAT answered
// beyond the model's name, and the row to find it by later.

func TestServedDigestOnABufferedLaneReply(t *testing.T) {
	r, st := laneRig(t)
	rec := askFor(t, r, "chat")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	d := rec.Header().Get(HeaderServedDigest)
	if !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+16 {
		t.Fatalf("%s = %q, want sha256:<16 hex>", HeaderServedDigest, d)
	}
	row := onlyRow(t, st)
	if row.ServedDigest != d {
		t.Errorf("row served_digest = %q, reply said %q", row.ServedDigest, d)
	}
	got, err := st.ActivityByTicket(rec.Header().Get(HeaderRequestID), 10)
	if err != nil || len(got) != 1 || got[0].ServedDigest != d {
		t.Errorf("by request id: %v %+v, want the one row with digest %q", err, got, d)
	}
}

func TestServedDigestOnAStreamedReply(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(up.Close)
	h, st := refusalRig(t, map[string]config.Model{"m": modelTo(t, up.URL, "chat")},
		map[string]config.Lane{"ab": {Members: []config.LaneMember{{Model: "m"}}}})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"ab","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("X-Corrallm-Key", "k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	d := rec.Header().Get(HeaderServedDigest)
	if d == "" {
		// Headers went before the upstream answered: the late comment.
		for _, l := range strings.Split(rec.Body.String(), "\n") {
			if v, ok := strings.CutPrefix(l, ": x-corrallm-served-digest: "); ok {
				d = v
			}
		}
	}
	rows := rowsOf(t, st)
	if !strings.HasPrefix(d, "sha256:") || len(rows) != 1 || rows[0].ServedDigest != d {
		t.Errorf("digest %q, rows %+v: want the reply and its row to carry one digest", d, rows)
	}
}

// Two upstreams are two digests: the digest names which one answered.
func TestServedDigestTellsUpstreamsApart(t *testing.T) {
	a := servedDigestFor(t, "http://a.example/v1", "m1")
	b := servedDigestFor(t, "http://b.example/v1", "m1")
	c := servedDigestFor(t, "http://a.example/v1", "m2")
	if a == b || a == c || b == c {
		t.Errorf("digests %q %q %q: want three different", a, b, c)
	}
	if a != servedDigestFor(t, "http://a.example/v1", "m1") {
		t.Error("the same upstream gave two digests")
	}
}

func servedDigestFor(t *testing.T, url, upstream string) string {
	t.Helper()
	u, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	m := modelTo(t, url, "chat")
	m.Upstream = upstream
	return servedDigest(m, &proc.Process{Target: &config.ProxyTarget{URL: u}})
}
