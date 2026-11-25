package configdb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/iodesystems/corrallm/internal/config"
)

// querier is whatever can run SQL: a *sql.DB or a *sql.Tx.
//
// It exists so a READ can happen inside the same transaction as the write that
// follows it. Config edits are read-modify-write, and with the read outside the
// transaction two concurrent edits both start from the same base and the later
// one silently discards the earlier — which is the bug this whole seam exists
// to close, not a theoretical one.
type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// Apply creates the config tables, history included. Idempotent, like every
// other schema here.
//
// History is not optional and not a separate step. Save records a revision on
// every write, so a database with the config tables but not the revision table
// is a Source that fails on its first save — which is exactly what happened
// when this was two calls and a test helper only made the first one.
func Apply(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("config schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, historySchema); err != nil {
		return fmt.Errorf("config history schema: %w", err)
	}
	for _, m := range migrations {
		// "duplicate column" means the ADD already ran. SQLite has no
		// ADD COLUMN IF NOT EXISTS, and CREATE TABLE IF NOT EXISTS above is a
		// no-op on an existing database — so without this list a new column
		// exists only on fresh installs and every write on the production box
		// fails with "no such column". Same lesson as internal/store.
		if _, err := db.ExecContext(ctx, m); err != nil &&
			!strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("config migrate: %w", err)
		}
	}
	return nil
}

// migrations upgrade config tables created by an earlier schema in place. Each
// runs on every Apply and is written to be harmless when already applied.
var migrations = []string{
	`ALTER TABLE config_key ADD COLUMN allow TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN thinking TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN limits_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN mint INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE config_key ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE config_key ADD COLUMN credentials_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN models_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN budgets_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN label TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN guardrails_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE config_key ADD COLUMN zdr INTEGER NOT NULL DEFAULT 0`,
	// DEFAULT 0 is what makes this safe on the live database: every model
	// already stored comes back enabled, which is what it was.
	`ALTER TABLE config_model ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`,
}

// Write replaces the stored configuration with c.
//
// ONE TRANSACTION, and the whole set is rewritten inside it. A file could not be
// half-written; neither can this. Replacing rather than merging is what makes a
// deletion work at all — a model removed from c has to disappear, and a
// merge-only write would resurrect it on every save.
func Write(ctx context.Context, db *sql.DB, c *config.Config) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := writeTx(ctx, tx, c); err != nil {
		return err
	}
	return tx.Commit()
}

// writeTx replaces the stored configuration inside a caller's transaction.
func writeTx(ctx context.Context, tx querier, c *config.Config) error {
	// Store what was AUTHORED. A config that has been through Load carries every
	// extension-provided and provider-folded model in Models; persisting those
	// makes the next read fail on "collides with a declared model". The file
	// writer has always applied this rule — the database has to apply the same
	// one, or the two disagree about what a saved config contains.
	c = config.ForWriting(c)

	for _, t := range allTables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+t); err != nil {
			return fmt.Errorf("clear %s: %w", t, err)
		}
	}

	if err := writeScalars(ctx, tx, c); err != nil {
		return err
	}
	if err := writeServers(ctx, tx, c); err != nil {
		return err
	}
	if err := writeModels(ctx, tx, c); err != nil {
		return err
	}
	if err := writeLanes(ctx, tx, c); err != nil {
		return err
	}
	if err := writeGroups(ctx, tx, c); err != nil {
		return err
	}
	if err := writeKeys(ctx, tx, c); err != nil {
		return err
	}
	if err := writeTools(ctx, tx, c); err != nil {
		return err
	}
	if err := writeExtensions(ctx, tx, c); err != nil {
		return err
	}
	return writeProviders(ctx, tx, c)
}

// Read assembles a Config from the tables.
//
// It returns the config as WRITTEN, not as resolved: extensions are not
// expanded into models and nothing is validated here. That is deliberate — the
// file path does resolution and validation in config.Load, after parsing, and
// doing it in two places is how the two drift.
func Read(ctx context.Context, db querier) (*config.Config, error) {
	c := &config.Config{}
	if err := readScalars(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readServers(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readModels(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readLanes(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readGroups(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readKeys(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readTools(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readExtensions(ctx, db, c); err != nil {
		return nil, err
	}
	if err := readProviders(ctx, db, c); err != nil {
		return nil, err
	}
	return c, nil
}

// IsEmpty reports whether any configuration has been stored.
//
// The question a boot asks: an empty database with a file present is the
// one-time import, and an empty database with no file is a fresh install.
func IsEmpty(ctx context.Context, db querier) (bool, error) {
	for _, t := range allTables {
		rows, err := db.QueryContext(ctx, "SELECT COUNT(*) FROM "+t)
		if err != nil {
			return false, err
		}
		var n int
		if rows.Next() {
			if err := rows.Scan(&n); err != nil {
				_ = rows.Close()
				return false, err
			}
		}
		if err := rows.Close(); err != nil {
			return false, err
		}
		if n > 0 {
			return false, nil
		}
	}
	return true, nil
}

// allTables is every table Write owns, and the set IsEmpty inspects. Listed
// once so a new table cannot be added to the schema and forgotten by the
// clear-and-replace — which would leave stale rows a save was supposed to drop.
var allTables = []string{
	"config_scalar",
	"config_server",
	"config_server_pool",
	"config_server_device",
	"config_model",
	"config_lane",
	"config_lane_member",
	"config_group",
	"config_key",
	"config_tool",
	"config_tool_host",
	"config_extension",
	"config_provider",
	"config_local_provider",
}

// --- scalars ---------------------------------------------------------------

// The top-level singletons. Each is stored under its yaml key so the table
// reads like the file it replaces, and so adding one needs no schema change.
//
// The whole-config map is produced once and drained: every section with its own
// table is removed as it is written, and whatever is LEFT is the set of
// scalars. That way a new top-level field is persisted the day it is added
// rather than silently dropped — the exact failure that motivated this port.
var sectionKeys = []string{
	"include", "servers", "models", "lanes", "priorityGroups",
	"keys", "tools", "extensions", "providers",
}

func writeScalars(ctx context.Context, tx querier, c *config.Config) error {
	m, err := toMap(c)
	if err != nil {
		return err
	}
	for _, k := range sectionKeys {
		delete(m, k)
	}
	for k, v := range m {
		blob, err := takeJSONValue(v)
		if err != nil {
			return fmt.Errorf("scalar %s: %w", k, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO config_scalar (key, value) VALUES (?, ?)`, k, blob); err != nil {
			return fmt.Errorf("write scalar %s: %w", k, err)
		}
	}
	return nil
}

func readScalars(ctx context.Context, db querier, c *config.Config) error {
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM config_scalar`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	m := map[string]any{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		if err := putJSON(m, k, v); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(m) == 0 {
		return nil
	}
	return fromMap(m, c)
}
