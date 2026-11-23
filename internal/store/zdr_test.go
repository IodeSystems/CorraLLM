package store

import "testing"

// A ZDR row (P86) keeps its metadata and the zdr marker, and no payload is
// written for it, even when the caller of InsertActivity left bodies on it.
func TestZDRRowWritesNoPayload(t *testing.T) {
	st := openTest(t)
	id, err := st.InsertActivityID(Activity{TS: 1000, Served: "m", Key: "k", Path: "/v1/chat/completions",
		Status: 200, PromptTokens: 10, CompletionTokens: 2, ZDR: true,
		ReqBody: `{"messages":[{"role":"user","content":"secret"}]}`, RespBody: "secret reply", RespHeaders: "X-Id: 1"})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM activity_payload WHERE activity_id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("activity_payload rows = %d, want 0", n)
	}
	got, err := st.ActivityByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ZDR || got.ReqBody != "" || got.RespBody != "" || got.PromptTokens != 10 || got.Status != 200 {
		t.Errorf("row = %+v", got)
	}
	rows, err := st.RecentActivity(Window{}, 10, "", "", "")
	if err != nil || len(rows) != 1 || !rows[0].ZDR {
		t.Errorf("recent = %+v, %v", rows, err)
	}
}

// Without ZDR the payload is written as before.
func TestNonZDRRowKeepsItsPayload(t *testing.T) {
	st := openTest(t)
	id, err := st.InsertActivityID(Activity{TS: 1000, Served: "m", Path: "/v1/chat/completions", Status: 200, ReqBody: "req"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.ActivityByID(id)
	if err != nil || got.ZDR || got.ReqBody != "req" {
		t.Errorf("row = %+v, %v", got, err)
	}
}

func TestChildKeyZDRSurvivesTheStore(t *testing.T) {
	st := openTest(t)
	if err := st.SaveChildKey(ChildKey{Key: "ck-1", Parent: "p", ZDR: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveChildKey(ChildKey{Key: "ck-2", Parent: "p"}); err != nil {
		t.Fatal(err)
	}
	ks, err := st.LoadChildKeys()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, k := range ks {
		got[k.Key] = k.ZDR
	}
	if !got["ck-1"] || got["ck-2"] {
		t.Errorf("zdr = %v", got)
	}
}
