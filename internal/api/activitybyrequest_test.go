package api

import (
	"context"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/corrallm/internal/store"
)

// An audit finds a reply's rows by the request id the caller received: each
// rejection and fail-over, and the answer, with what served it.
func TestActivityByRequestFindsTheAttempt(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, a := range []store.Activity{
		{TS: 1, Served: "a", Path: "/v1/chat/completions", Status: 429, Ticket: "tkt_x"},
		{TS: 2, Served: "b", Path: "/v1/chat/completions", Status: 200, Ticket: "tkt_x", ServedDigest: "sha256:0123456789abcdef"},
		{TS: 3, Served: "b", Path: "/v1/chat/completions", Status: 200, Ticket: "tkt_other"},
	} {
		if err := st.InsertActivity(a); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handlers{Store: st}
	out, err := h.ActivityByRequest(context.Background(), &ActivityByRequestInput{ID: "tkt_x"})
	if err != nil {
		t.Fatal(err)
	}
	rs := out.Body.Records
	if len(rs) != 2 || rs[0].TS != 1 || rs[1].TS != 2 {
		t.Fatalf("records %+v: want tkt_x's two rows, oldest first", rs)
	}
	if rs[1].ServedDigest != "sha256:0123456789abcdef" || rs[1].RequestID != "tkt_x" || rs[0].ServedDigest != "" {
		t.Errorf("digest/request id not carried: %+v", rs)
	}
	_, err = h.ActivityByRequest(context.Background(), &ActivityByRequestInput{ID: "tkt_none"})
	if se, ok := err.(huma.StatusError); !ok || se.GetStatus() != 404 {
		t.Errorf("unknown id: err %v, want a 404", err)
	}
}
