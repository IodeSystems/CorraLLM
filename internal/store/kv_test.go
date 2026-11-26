package store

import "testing"

func TestKVRowRoundTripAndPrune(t *testing.T) {
	s := openTestStore(t)
	k := &KVRow{Charged: 9000, PromptEst: 800, BodyEst: 700, PrevCtx: 800, UsedPrev: true, Reserve: 8192,
		MaxTokens: 0, Uncapped: 8992, BodyBytes: 2800, PrevBodyBytes: 2000, HoldMS: 1500, KVFull: KVFullRetriedOK}
	k.SetUsage(20000, 3000)
	if !k.Measured || k.Overshoot != 14000 {
		t.Fatalf("SetUsage: measured %v overshoot %d, want true 14000", k.Measured, k.Overshoot)
	}
	// ZDR keeps the numeric row.
	if _, err := s.InsertActivityID(Activity{TS: 1000, Served: "swift", Path: "/v1/chat/completions", Status: 200, ZDR: true, KV: k}); err != nil {
		t.Fatal(err)
	}
	// No usage: overshoot stays NULL, kv_full defaults to none.
	u := &KVRow{Charged: 500, Capped: true, CapReq: 90000, CapLimit: 86016}
	u.SetUsage(0, 0)
	if _, err := s.InsertActivityID(Activity{TS: 2000, Served: "swift", Path: "/v1/chat/completions", Status: 400, KV: u}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.KVRows("swift", 0, 10000)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows %v err %v, want 2", rows, err)
	}
	a, b := rows[0], rows[1]
	if a.Charged != 9000 || !a.UsedPrev || !a.Measured || a.Overshoot != 14000 || a.HoldMS != 1500 || a.PrevBodyBytes != 2000 || a.KVFull != KVFullRetriedOK {
		t.Errorf("row a %+v", a)
	}
	if b.Measured || b.KVFull != KVFullNone || !b.Capped || b.CapReq != 90000 || b.CapLimit != 86016 {
		t.Errorf("row b %+v", b)
	}
	if n, _ := s.KVRows("other", 0, 10000); len(n) != 0 {
		t.Errorf("other model's rows: %v", n)
	}
	if _, err := s.PruneActivity(1500); err != nil {
		t.Fatal(err)
	}
	if rows, _ := s.KVRows("", 0, 10000); len(rows) != 1 || rows[0].TS != 2000 {
		t.Errorf("after prune: %+v, want only the ts=2000 row", rows)
	}
}
