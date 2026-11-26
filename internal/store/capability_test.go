package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
)

// A fact stored twice under one (endpoint, model, key) keeps the latest; facts
// of another key or model stay apart.
func TestCapabilityRoundTrip(t *testing.T) {
	st := openTest(t)
	a := CapabilityFact{Endpoint: "https://api.fireworks.ai/inference", Model: "glm", Key: "reasoning.efforts.refused",
		Value: `"none"`, Source: "refused", AtMS: 1000, Evidence: "sent reasoning_effort=none → 400"}
	b := CapabilityFact{Endpoint: a.Endpoint, Model: "glm", Key: "limits.output", Value: `"4096"`, Source: "observed", AtMS: 2000}
	for _, f := range []CapabilityFact{a, b} {
		if err := st.PutCapability(f); err != nil {
			t.Fatal(err)
		}
	}
	a.Value, a.AtMS = `"minimal,none"`, 3000
	if err := st.PutCapability(a); err != nil {
		t.Fatal(err)
	}
	got, err := st.Capabilities()
	if err != nil {
		t.Fatal(err)
	}
	if want := []CapabilityFact{b, a}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v\nwant %+v", got, want)
	}
}

// Two learns of one key can arrive out of order: the older one must not
// overwrite the newer.
func TestCapabilityKeepsTheNewerFact(t *testing.T) {
	st := openTest(t)
	newer := CapabilityFact{Endpoint: "https://api.fireworks.ai/inference", Model: "glm", Key: "reasoning.efforts.refused",
		Value: `"minimal,none"`, Source: "refused", AtMS: 3000}
	older := newer
	older.Value, older.AtMS = `"none"`, 1000
	for _, f := range []CapabilityFact{newer, older} {
		if err := st.PutCapability(f); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.Capabilities()
	if err != nil {
		t.Fatal(err)
	}
	if want := []CapabilityFact{newer}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v\nwant %+v", got, want)
	}
}

// One key learned on two routes keeps both rows.
func TestCapabilityRoutesStayApart(t *testing.T) {
	st := openTest(t)
	a := CapabilityFact{Endpoint: "https://openrouter.ai/api/v1", Model: "glm", Provider: "DeepInfra",
		Key: "reasoning.efforts.refused", Value: `"max"`, Source: "refused", AtMS: 1000}
	b := a
	b.Provider, b.Value = "", `"none"`
	for _, f := range []CapabilityFact{a, b} {
		if err := st.PutCapability(f); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.Capabilities()
	if err != nil {
		t.Fatal(err)
	}
	if want := []CapabilityFact{b, a}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v\nwant %+v", got, want)
	}
}

// oldCapabilityDDL is the table as it shipped before agentkit v0.43's routes.
const oldCapabilityDDL = `
CREATE TABLE capability (
    endpoint TEXT    NOT NULL,
    model    TEXT    NOT NULL,
    key      TEXT    NOT NULL,
    value    TEXT    NOT NULL,           -- JSON
    source   TEXT    NOT NULL,
    at       INTEGER NOT NULL,           -- unix millis
    evidence TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (endpoint, model, key)
)`

// The widening keeps every stored fact, at provider "" (the one record
// agentkit kept before routes), and opening again is a no-op.
func TestCapabilityProviderMigrationPreservesRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrallm.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(oldCapabilityDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`INSERT INTO capability (endpoint, model, key, value, source, at, evidence)
VALUES ('https://api.fireworks.ai/inference','glm','reasoning.thinking_only','"true"','refused',1000,'sent none → 400')`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	want := []CapabilityFact{{Endpoint: "https://api.fireworks.ai/inference", Model: "glm", Key: "reasoning.thinking_only",
		Value: `"true"`, Source: "refused", AtMS: 1000, Evidence: "sent none → 400"}}
	for i := 0; i < 2; i++ {
		st, err := Open(context.Background(), path)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		got, err := st.Capabilities()
		_ = st.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("open %d: rows = %+v\nwant %+v", i, got, want)
		}
	}
}
