package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/config"
)

func pauseCfg() *config.Config {
	return &config.Config{Models: map[string]config.Model{"m1": {Cmd: "x"}}}
}

func TestPauseCommandsWired(t *testing.T) {
	for _, n := range []string{"pause", "unpause"} {
		if c, _, err := newRoot().Find([]string{n}); err != nil || c.Name() != n {
			t.Fatalf("%s not found: %v", n, err)
		}
	}
	c, _, _ := newRoot().Find([]string{"pause"})
	for _, f := range []string{"for", "until", "reason", "list"} {
		if c.Flags().Lookup(f) == nil {
			t.Errorf("no --%s", f)
		}
	}
}

func TestResolveResumeAt(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	if at, err := resolveResumeAt(30*time.Minute, "", now); err != nil || !at.Equal(now.Add(30*time.Minute)) {
		t.Errorf("--for: %v %v", at, err)
	}
	if at, err := resolveResumeAt(0, "2026-11-27T15:00:00Z", now); err != nil || at.Hour() != 15 {
		t.Errorf("--until: %v %v", at, err)
	}
	if at, err := resolveResumeAt(0, "", now); err != nil || !at.IsZero() {
		t.Errorf("indefinite: %v %v", at, err)
	}
	for _, c := range []struct {
		d time.Duration
		u string
	}{{time.Minute, "2026-11-27T15:00:00Z"}, {0, "tomorrow"}, {0, "2026-11-27T11:00:00Z"}, {-time.Minute, ""}} {
		if _, err := resolveResumeAt(c.d, c.u, now); err == nil {
			t.Errorf("%v %q accepted", c.d, c.u)
		}
	}
}

func TestPauseUnpauseViaDB(t *testing.T) {
	st := memStore(t)
	cfg := pauseCfg()
	var out bytes.Buffer
	reloads := 0
	reload := func() error { reloads++; return nil }
	now := time.Now()

	if err := pauseViaDB(&out, cfg, st, "nope", pauseOpts{Reload: reload, Now: now}); err == nil {
		t.Fatal("unknown model accepted")
	}
	if rows, _ := st.LoadPauses(); len(rows) != 0 || reloads != 0 {
		t.Fatal("unknown model wrote or reloaded")
	}

	o := pauseOpts{For: time.Hour, Reload: reload, Now: now}
	for i := 0; i < 2; i++ { // idempotent
		if err := pauseViaDB(&out, cfg, st, "m1", o); err != nil {
			t.Fatal(err)
		}
	}
	rows, _ := st.LoadPauses()
	if len(rows) != 1 || rows[0].Target != "m1" || !strings.HasPrefix(rows[0].Reason, "cli") ||
		rows[0].ResumeAtMS != now.Add(time.Hour).UnixMilli() {
		t.Fatalf("rows = %+v", rows)
	}
	var lst bytes.Buffer
	if err := listPauses(&lst, st, now); err != nil || !strings.Contains(lst.String(), "m1") {
		t.Errorf("list: %q %v", lst.String(), err)
	}

	if err := unpauseViaDB(&out, cfg, st, "m1", reload); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.LoadPauses(); len(rows) != 0 {
		t.Fatalf("row survived unpause: %+v", rows)
	}
	before := reloads
	out.Reset()
	if err := unpauseViaDB(&out, cfg, st, "m1", reload); err != nil || !strings.Contains(out.String(), "no stored pause") || reloads != before {
		t.Errorf("unpause of unpaused: %q %v", out.String(), err)
	}
	if err := unpauseViaDB(&out, cfg, st, "nope", reload); err == nil {
		t.Error("unpause unknown accepted")
	}
	// A failed reload still leaves the row, and says so.
	out.Reset()
	if err := pauseViaDB(&out, cfg, st, "m1", pauseOpts{Reload: func() error { return errors.New("x") }, Now: now}); err != nil ||
		!strings.Contains(out.String(), "service reload") {
		t.Errorf("reload failure: %q %v", out.String(), err)
	}
}
