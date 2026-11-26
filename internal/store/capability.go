package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// capabilitySchema: one row per fact agentkit knows about one remote model
// (P73). endpoint is the backend's target URL normalized by agentkit
// (Client.Capabilities().Endpoint: no userinfo, query or fragment) and model
// the upstream id,
// the key of the record-only llm.Client the proxy keeps for it. provider is
// agentkit's route (llm.Capabilities.Provider: an upstream corrallm's
// X-Corrallm-Served, OpenRouter's provider, both joined "served/provider"),
// "" for a direct endpoint and for endpoint-wide facts. key is an
// agentkit Cap* key; value is the fact's value as JSON; source is agentkit's
// llm.Source (refused, observed, probed, declared). evidence is what was sent
// and what came back, short, empty when the fact has none.
const capabilitySchema = `
CREATE TABLE IF NOT EXISTS capability (
    endpoint TEXT    NOT NULL,
    model    TEXT    NOT NULL,
    provider TEXT    NOT NULL DEFAULT '',
    key      TEXT    NOT NULL,
    value    TEXT    NOT NULL,           -- JSON
    source   TEXT    NOT NULL,
    at       INTEGER NOT NULL,           -- unix millis
    evidence TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (endpoint, model, provider, key)
)`

// CapabilityFact is one row of the capability table.
type CapabilityFact struct {
	Endpoint, Model, Provider, Key string
	Value                          string // JSON
	Source                         string
	AtMS                           int64
	Evidence                       string
}

// PutCapability stores one fact, replacing the one of the same key unless the
// stored one is newer. agentkit calls OnLearn after it releases its lock, so
// two learns of one key can reach here in either order; the fact's own time
// decides, and the table keeps what the record in memory holds.
func (s *Store) PutCapability(f CapabilityFact) error {
	_, err := s.db.Exec(
		`INSERT INTO capability (endpoint, model, provider, key, value, source, at, evidence)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(endpoint, model, provider, key) DO UPDATE SET
		   value = excluded.value, source = excluded.source, at = excluded.at, evidence = excluded.evidence
		 WHERE excluded.at >= capability.at`,
		f.Endpoint, f.Model, f.Provider, f.Key, f.Value, f.Source, f.AtMS, f.Evidence)
	return err
}

// Capabilities returns every stored fact.
func (s *Store) Capabilities() ([]CapabilityFact, error) {
	rows, err := s.db.Query(`SELECT endpoint, model, provider, key, value, source, at, evidence FROM capability
	                         ORDER BY endpoint, model, provider, key`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []CapabilityFact
	for rows.Next() {
		var f CapabilityFact
		if err := rows.Scan(&f.Endpoint, &f.Model, &f.Provider, &f.Key, &f.Value, &f.Source, &f.AtMS, &f.Evidence); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// addCapabilityProvider widens the capability table's key with provider
// (agentkit v0.43 keeps one record per route), PRESERVING existing rows.
//
// A rebuild because SQLite cannot alter a PRIMARY KEY in place. Existing rows
// land at provider "": before v0.43 agentkit kept one record per (endpoint,
// model), which is what its "" record is now, so that is the record they
// came from, not a guess.
func addCapabilityProvider(ctx context.Context, db *sql.DB) error {
	var ddl string
	err := db.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type='table' AND name='capability'`).Scan(&ddl)
	if err == sql.ErrNoRows {
		return nil // fresh database; the migrations create the current shape
	}
	if err != nil {
		return fmt.Errorf("inspect capability: %w", err)
	}
	if strings.Contains(ddl, "provider") {
		return nil // already widened
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmts := []string{
		strings.Replace(capabilitySchema, "IF NOT EXISTS capability", "capability_new", 1),
		`INSERT INTO capability_new (endpoint, model, provider, key, value, source, at, evidence)
		 SELECT endpoint, model, '', key, value, source, at, evidence FROM capability`,
		`DROP TABLE capability`,
		`ALTER TABLE capability_new RENAME TO capability`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("widen capability: %w", err)
		}
	}
	return tx.Commit()
}
