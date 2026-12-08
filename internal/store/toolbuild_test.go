package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A hold round-trips with everything an operator needs to see: the tool, the
// host it was taken for, who took it, why, and when it ends.
func TestToolHoldRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	until := time.Now().Add(6 * time.Hour).Truncate(time.Millisecond)

	id, err := s.TakeToolHold(ctx, "llama.cpp", "box1", "cli (nthalk)", "dun-vs-pi TB2 run", until)
	if err != nil {
		t.Fatal(err)
	}
	holds, err := s.ActiveToolHolds(ctx)
	if err != nil || len(holds) != 1 {
		t.Fatalf("holds=%d err=%v", len(holds), err)
	}
	got := holds[0]
	if got.ID != id || got.Tool != "llama.cpp" || got.Host != "box1" {
		t.Errorf("row = %+v", got)
	}
	if got.Holder != "cli (nthalk)" || got.Reason != "dun-vs-pi TB2 run" {
		t.Errorf("who/why lost: %+v", got)
	}
	if !got.ExpiresAt.Equal(until) {
		t.Errorf("expiry = %v, want %v", got.ExpiresAt, until)
	}
}

// A hold always expires: a request with no future end time is the daily update
// switched off, which is exactly what a hold exists to avoid.
func TestTakeToolHoldRefusesPastOrZeroExpiry(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, until := range []time.Time{time.Time{}, time.Now().Add(-time.Minute)} {
		if _, err := s.TakeToolHold(ctx, "llama.cpp", "", "cli", "x", until); err == nil {
			t.Errorf("expiry %v was accepted", until)
		}
	}
	if _, err := s.TakeToolHold(ctx, "", "", "cli", "x", time.Now().Add(time.Hour)); err == nil {
		t.Error("a hold with no tool was accepted")
	}
	holds, _ := s.ActiveToolHolds(ctx)
	if len(holds) != 0 {
		t.Errorf("refused holds were stored: %+v", holds)
	}
}

// An expired hold is not standing. Reading the holds sweeps it, so neither the
// listing nor a per-tool lookup can return a hold whose time is past.
func TestExpiredHoldIsNotStanding(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if _, err := s.TakeToolHold(ctx, "llama.cpp", "box1", "cli", "ran late",
		time.Now().Add(50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)

	holds, err := s.ActiveToolHolds(ctx)
	if err != nil || len(holds) != 0 {
		t.Fatalf("expired hold listed: %d (%v)", len(holds), err)
	}
	if _, standing, err := s.ToolHoldStanding(ctx, "llama.cpp", "box1"); err != nil || standing {
		t.Errorf("expired hold reported standing: %v (%v)", standing, err)
	}
}

// A host-specific hold wins over a general one for that host; a different host
// sees the general one.
func TestToolHoldStandingPrefersHostSpecific(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	until := time.Now().Add(time.Hour)
	if _, err := s.TakeToolHold(ctx, "llama.cpp", "", "cli", "all boxes", until); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TakeToolHold(ctx, "llama.cpp", "box1", "cli", "bench on box1", until); err != nil {
		t.Fatal(err)
	}

	got, standing, err := s.ToolHoldStanding(ctx, "llama.cpp", "box1")
	if err != nil || !standing {
		t.Fatalf("standing=%v err=%v", standing, err)
	}
	if got.Reason != "bench on box1" {
		t.Errorf("host-specific hold lost: %+v", got)
	}
	got, standing, _ = s.ToolHoldStanding(ctx, "llama.cpp", "box2")
	if !standing || got.Reason != "all boxes" {
		t.Errorf("general hold not seen from box2: %+v standing=%v", got, standing)
	}
	if _, standing, _ = s.ToolHoldStanding(ctx, "ninfer", "box1"); standing {
		t.Error("a hold on another tool was reported")
	}
}

// A general hold — one taken with no host — stands on every host, and is stored
// so: the stored scope is never the empty string, because the listing prints it
// in a table cell.
func TestGeneralHoldIsStoredAsHostEvery(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	until := time.Now().Add(time.Hour)
	if _, err := s.TakeToolHold(ctx, "llama.cpp", "", "cli", "dun-vs-pi TB2", until); err != nil {
		t.Fatal(err)
	}
	holds, err := s.ActiveToolHolds(ctx)
	if err != nil || len(holds) != 1 {
		t.Fatalf("holds=%d err=%v", len(holds), err)
	}
	if holds[0].Host != HostEvery {
		t.Errorf("general hold scope = %q, want %q", holds[0].Host, HostEvery)
	}
	for _, host := range []string{"box1", "box2", ""} {
		got, standing, err := s.ToolHoldStanding(ctx, "llama.cpp", host)
		if err != nil || !standing || got.ID != holds[0].ID {
			t.Errorf("host %q: standing=%v err=%v", host, standing, err)
		}
	}
}

// Cancelling names the row by id and only that row.
func TestCancelToolHold(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	until := time.Now().Add(time.Hour)
	id, _ := s.TakeToolHold(ctx, "llama.cpp", "", "cli", "x", until)
	other, _ := s.TakeToolHold(ctx, "ninfer", "", "cli", "y", until)

	if err := s.CancelToolHold(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelToolHold(ctx, id); err == nil {
		t.Error("cancelling a hold twice did not say so")
	}
	holds, _ := s.ActiveToolHolds(ctx)
	if len(holds) != 1 || holds[0].ID != other {
		t.Errorf("after cancel: %+v", holds)
	}
}

// openTestStore is an in-memory store, matching what the rest of this package's
// tests do inline.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestToolBuildRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	start := time.Now().Add(-3 * time.Minute)

	id, err := s.StartToolBuild(ctx, "llama.cpp", "box1", start)
	if err != nil {
		t.Fatal(err)
	}

	// Visible as running BEFORE it finishes — that is the point of writing at
	// start rather than only at completion.
	rows, err := s.RecentToolBuilds(ctx, "", "", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	if rows[0].Status != "running" || !rows[0].FinishedAt.IsZero() {
		t.Errorf("in-flight row = %+v", rows[0])
	}

	fin := start.Add(193 * time.Second)
	if err := s.FinishToolBuild(ctx, id, ToolBuild{
		Status: "ok", FinishedAt: fin, Version: "build 10497", Stamp: "head=abc archs=86;120",
		Log: "configuring\ncompiling\ndone",
	}); err != nil {
		t.Fatal(err)
	}

	rows, _ = s.RecentToolBuilds(ctx, "llama.cpp", "box1", 10)
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	got := rows[0]
	if got.Status != "ok" || got.Version != "build 10497" {
		t.Errorf("finished row = %+v", got)
	}
	if d := got.FinishedAt.Sub(got.StartedAt); d != 193*time.Second {
		t.Errorf("elapsed = %v, want 193s", d)
	}
	// The listing must not carry logs: twenty builds would be megabytes to
	// render a list of dates.
	if got.Log != "" {
		t.Errorf("listing carried a log (%d bytes); fetch it per build", len(got.Log))
	}

	log, err := s.ToolBuildLog(ctx, id)
	if err != nil || !strings.Contains(log, "compiling") {
		t.Errorf("log = %q err=%v", log, err)
	}
}

// A build is a child of the daemon, so a restart kills it. A row left saying
// "running" is a lie that never resolves — and a spinner in the UI for a build
// that died days ago.
func TestInterruptStaleToolBuilds(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, err := s.StartToolBuild(ctx, "ninfer", "box1", time.Now()); err != nil {
		t.Fatal(err)
	}
	n, err := s.InterruptStaleToolBuilds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("settled %d rows, want 1", n)
	}

	rows, _ := s.RecentToolBuilds(ctx, "", "", 10)
	if rows[0].Status != "interrupted" {
		t.Errorf("status = %q, want interrupted", rows[0].Status)
	}
	if rows[0].FinishedAt.IsZero() {
		t.Error("an interrupted build still has no end time, so it reads as running forever")
	}
	if !strings.Contains(rows[0].Error, "restart") {
		t.Errorf("error does not say why: %q", rows[0].Error)
	}

	// Idempotent: a second startup must not re-settle what it already settled.
	if n, _ := s.InterruptStaleToolBuilds(ctx); n != 0 {
		t.Errorf("re-settled %d already-interrupted rows", n)
	}
}

// The tail is what diagnoses a failure — cmake's error is within a few lines of
// the end — so an oversized log must lose its head, not its end.
func TestOversizedLogKeepsTheTail(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	id, _ := s.StartToolBuild(ctx, "llama.cpp", "box1", time.Now())

	big := strings.Repeat("noise\n", maxBuildLogBytes/6+2000) + "FATAL: the actual error"
	if err := s.FinishToolBuild(ctx, id, ToolBuild{
		Status: "failed", FinishedAt: time.Now(), Error: "build failed", Log: big,
	}); err != nil {
		t.Fatal(err)
	}

	log, err := s.ToolBuildLog(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(log, "FATAL: the actual error") {
		t.Error("the end of the log was trimmed away — that is the part worth keeping")
	}
	if !strings.Contains(log, "trimmed") {
		t.Error("truncation is silent; a reader cannot tell the log is partial")
	}
	if len(log) > maxBuildLogBytes+200 {
		t.Errorf("stored %d bytes, cap is %d", len(log), maxBuildLogBytes)
	}
}

func TestPruneKeepsNewest(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	for i := range 10 {
		if _, err := s.StartToolBuild(ctx, "llama.cpp", "box1", base.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PruneToolBuilds(ctx, 4); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.RecentToolBuilds(ctx, "", "", 50)
	if len(rows) != 4 {
		t.Fatalf("kept %d rows, want 4", len(rows))
	}
	// Newest first, and the newest are what survived.
	if !rows[0].StartedAt.After(rows[3].StartedAt) {
		t.Error("ordering is not newest-first")
	}
}

func TestToolBuildRecordsItsRunner(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if _, err := s.StartToolBuildBy(ctx, "llama.cpp", "box1", "v0.1.0-85", time.Now()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.RecentToolBuilds(ctx, "llama.cpp", "box1", 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if rows[0].Runner != "v0.1.0-85" {
		t.Errorf("runner = %q", rows[0].Runner)
	}
}

// The hold tests in this file exercise the standing-hold API in toolbuild.go
// that the CLI and the watcher share: a hold must always expire, a general
// hold must be distinguishable from a host-specific one, and an expired row
// must never be reported as standing.
