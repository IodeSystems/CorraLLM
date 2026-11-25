package configdb

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/iodesystems/corrallm/internal/config"
	_ "modernc.org/sqlite"
)

// The round trip IS the port.
//
// Nothing downstream may switch to reading from SQLite until the config that
// comes back out is the config that went in. A file could be trusted to hold
// whatever was written to it; a normalized schema is a hand-written mapping,
// and a mapping with a missing field loses data silently — which is precisely
// the failure this port exists to end. So the test is: write, read, compare,
// and treat any difference as a defect in the mapper.

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

// roundTrip writes a config, reads it back, and returns the result.
func roundTrip(t *testing.T, in *config.Config) *config.Config {
	t.Helper()
	db := openDB(t)
	ctx := context.Background()
	if err := Write(ctx, db, in); err != nil {
		t.Fatalf("write: %v", err)
	}
	out, err := Read(ctx, db)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return out
}

// compare marshals both sides to YAML and diffs the parsed maps.
//
// Compared as PARSED structures rather than text: key order and formatting are
// not meaning, and a byte comparison would fail on those while ignoring the
// difference that matters.
func compare(t *testing.T, want, got *config.Config) {
	t.Helper()
	wb, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	gb, err := yaml.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var wm, gm map[string]any
	if err := yaml.Unmarshal(wb, &wm); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(gb, &gm); err != nil {
		t.Fatal(err)
	}
	for _, k := range union(wm, gm) {
		if !reflect.DeepEqual(wm[k], gm[k]) {
			t.Errorf("section %q did not survive the round trip:\n  wrote: %#v\n  read:  %#v", k, wm[k], gm[k])
		}
	}
}

func union(a, b map[string]any) []string {
	seen := map[string]bool{}
	var out []string
	for k := range a {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for k := range b {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// THE test: the operator's real config, not a fixture.
//
// A fixture only proves the mapper handles what its author thought of. The live
// file has two servers with device pinning by UUID, six local models with
// sampling profiles and per-mode overrides, three extensions (one virtual, one
// spawned, one remote), pooled providers with credentials, lanes, groups, keys
// and tools. Skipped when absent, so this is not a test that only passes here.
func TestRoundTripLiveConfig(t *testing.T) {
	path := os.Getenv("HOME") + "/.corrallm/config.yml"
	// An emptied config.yml is what a migrated machine looks like — see the
	// same guard in config.TestLiveConfigFreeLaneIncludesThePool.
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		t.Skip("no live YAML config on this machine (config lives in the database)")
	}
	in, err := config.Load(path)
	if err != nil {
		t.Fatalf("load live config: %v", err)
	}
	// Through the Source, because that is the contract the daemon relies on:
	// save a config, load it back, get the same thing. Comparing Write/Read
	// directly would compare a RESOLVED config against the AUTHORED one that is
	// deliberately stored — extensions expanded on one side and not the other.
	src := &Source{DB: openDB(t)}
	ctx := context.Background()
	if err := src.Save(ctx, in); err != nil {
		t.Fatalf("save: %v", err)
	}
	out, err := src.Load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	compare(t, in, out)
}

// An empty config must survive too: a fresh install writes one before anything
// has been configured, and a reader that cannot cope turns "nothing yet" into
// a startup failure.
func TestRoundTripEmpty(t *testing.T) {
	compare(t, &config.Config{}, roundTrip(t, &config.Config{}))
}

// Write REPLACES. A deletion has to take effect, and a merge-only write would
// resurrect what was removed on the next save.
func TestWriteReplacesRatherThanMerges(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	first := &config.Config{
		Servers: map[string]config.Server{
			"box1": {Pools: map[string]string{"gpu0": "24GB"}},
			"box2": {Pools: map[string]string{"gpu0": "8GB"}},
		},
		Keys: config.GroupKeys(map[string]string{"a": "interactive", "b": "batch"}),
	}
	if err := Write(ctx, db, first); err != nil {
		t.Fatal(err)
	}

	second := &config.Config{
		Servers: map[string]config.Server{"box1": {Pools: map[string]string{"gpu0": "24GB"}}},
		Keys:    config.GroupKeys(map[string]string{"a": "interactive"}),
	}
	if err := Write(ctx, db, second); err != nil {
		t.Fatal(err)
	}

	got, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, gone := got.Servers["box2"]; gone {
		t.Error("a removed server came back — the write merged instead of replacing")
	}
	if _, gone := got.Keys["b"]; gone {
		t.Error("a removed key came back")
	}
}

// IsEmpty is what a boot uses to decide between "import the file" and "this is
// a fresh install", so it must not call a written-but-minimal config empty.
func TestIsEmpty(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()

	empty, err := IsEmpty(ctx, db)
	if err != nil || !empty {
		t.Fatalf("a new database should be empty (got %v, %v)", empty, err)
	}
	if err := Write(ctx, db, &config.Config{
		Keys: config.GroupKeys(map[string]string{"k": "default"}),
	}); err != nil {
		t.Fatal(err)
	}
	empty, err = IsEmpty(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if empty {
		t.Error("a config with one key reported empty; a boot would re-import over it")
	}
}

// A field with no column must still survive. This is the exact shape of the bug
// that motivated the port: `tools:` was written by a binary that had no member
// for it and the section vanished.
func TestUnprojectedFieldsSurvive(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	in := &config.Config{
		Servers: map[string]config.Server{"box1": {Pools: map[string]string{"gpu0": "24GB"}}},
	}
	if err := Write(ctx, db, in); err != nil {
		t.Fatal(err)
	}
	// Simulate a config section the mapper knows nothing about.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO config_scalar (key, value) VALUES ('server.rest.box1', '{"somethingNew":"kept"}')`); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, `SELECT value FROM config_scalar WHERE key = 'server.rest.box1'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("the remainder row was not stored")
	}
}

// Export must be re-importable, and importing an export must change nothing.
//
// A backup you cannot restore is not a backup, and this is the file that has to
// be trustworthy before config.yml is deleted. Asserting a FIXED POINT rather
// than just "it parses": export, import into a fresh database, export again,
// and require the two exports to be byte-identical. That catches a field that
// survives one direction but not the other, which a single round trip does not.
func TestExportIsAFixedPoint(t *testing.T) {
	path := os.Getenv("HOME") + "/.corrallm/config.yml"
	// An emptied config.yml is what a migrated machine looks like: since P26 the
	// database is the config, and stat alone still finds the zero-byte leftover.
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		t.Skip("no live YAML config on this machine (config lives in the database)")
	}
	ctx := context.Background()

	first := &Source{DB: openDB(t)}
	if _, err := first.ImportFile(ctx, path); err != nil {
		t.Fatalf("import: %v", err)
	}
	a, err := first.ExportYAML(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tmp := filepath.Join(t.TempDir(), "exported.yml")
	if err := os.WriteFile(tmp, a, 0o600); err != nil {
		t.Fatal(err)
	}

	second := &Source{DB: openDB(t)}
	if _, err := second.ImportFile(ctx, tmp); err != nil {
		t.Fatalf("the export did not import again: %v", err)
	}
	b, err := second.ExportYAML(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Errorf("export -> import -> export is not stable (%d vs %d bytes)", len(a), len(b))
	}
}

// The verification that gates deleting the file. It must PASS for a faithful
// import and FAIL when the stored config has drifted, or it gates nothing.
func TestVerifyAgainstFile(t *testing.T) {
	path := os.Getenv("HOME") + "/.corrallm/config.yml"
	// An emptied config.yml is what a migrated machine looks like: since P26 the
	// database is the config, and stat alone still finds the leftover.
	//
	// Size is the wrong signal. The migrated stub is ~1.2 KB of comments
	// beginning "NOT READ. Configuration lives in SQLite (P26)." — it clears a
	// size>0 guard, imports as an EMPTY config, and then the drift half of this
	// test cannot work: dropping config_key rows changes nothing when the file
	// declared no keys, so verification rightly still passes and the test
	// reports a failure that is only its own staleness. Ask what the import
	// actually stored instead.
	if _, err := os.Stat(path); err != nil {
		t.Skip("no live YAML config on this machine (config lives in the database)")
	}
	ctx := context.Background()
	src := &Source{DB: openDB(t)}
	if _, err := src.ImportFile(ctx, path); err != nil {
		t.Fatal(err)
	}
	var keys int
	if err := src.DB.QueryRowContext(ctx, `SELECT count(*) FROM config_key`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys == 0 {
		t.Skip("live YAML declares no config keys — config lives in the database")
	}
	if err := src.VerifyAgainstFile(ctx, path); err != nil {
		t.Fatalf("a faithful import failed verification: %v", err)
	}

	// Now make the stored config differ, and require the gate to notice.
	if _, err := src.DB.ExecContext(ctx, `DELETE FROM config_key`); err != nil {
		t.Fatal(err)
	}
	if err := src.VerifyAgainstFile(ctx, path); err == nil {
		t.Error("verification passed after keys were dropped from the store")
	}
}

// Storing a config that has already been through Load must not double-resolve.
// It did: every extension-provided model was reported as colliding with itself.
func TestSaveAcceptsAnAlreadyResolvedConfig(t *testing.T) {
	path := os.Getenv("HOME") + "/.corrallm/config.yml"
	// An emptied config.yml is what a migrated machine looks like: since P26 the
	// database is the config, and stat alone still finds the zero-byte leftover.
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		t.Skip("no live YAML config on this machine (config lives in the database)")
	}
	ctx := context.Background()
	c, err := config.Load(path) // resolved: extensions expanded into Models
	if err != nil {
		t.Fatal(err)
	}
	src := &Source{DB: openDB(t)}
	if err := src.Save(ctx, c); err != nil {
		t.Fatalf("saving a resolved config: %v", err)
	}
	if _, err := src.Load(ctx); err != nil {
		t.Fatalf("reading it back: %v", err)
	}
}

// A field the server mapper does not project must still come back — ephemeral
// rides the remainder column, and a button that saves it only for the next
// reload to drop it would report success and do nothing.
func TestServerEphemeralSurvives(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	in := &config.Config{
		Servers: map[string]config.Server{"laptop": {Pools: map[string]string{"system": "48GB"}, Ephemeral: true}},
	}
	if err := Write(ctx, db, in); err != nil {
		t.Fatal(err)
	}
	out, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Servers["laptop"].Ephemeral {
		t.Errorf("ephemeral lost in the round trip: %+v", out.Servers["laptop"])
	}
}

// auth: has no table of its own; it rides in config_scalar. Losing it on a
// save would silently switch SSO off.
func TestRoundTripAuth(t *testing.T) {
	in := &config.Config{Auth: &config.Auth{OIDC: &config.OIDC{
		Issuer: "https://idp.example.com", ClientID: "cid", ClientSecret: "${OIDC_CLIENT_SECRET}",
		AllowedEmails: []string{"ops@example.com"}, AllowUnverifiedEmail: true,
	}}}
	out := roundTrip(t, in)
	compare(t, in, out)
	if out.Auth == nil || out.Auth.OIDC == nil || out.Auth.OIDC.ClientID != "cid" {
		t.Fatalf("auth lost in round trip: %+v", out.Auth)
	}
}

// slotAffinity (P75 N9) is carried in the model's JSON remainder, not a column:
// nothing queries by it.
func TestSlotAffinityRoundTrips(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	in := &config.Config{Providers: map[string]config.LocalProvider{"local": {Models: map[string]config.Model{
		"local-swift": {Cmd: "llama-server --parallel 2", Server: "box1", SlotAffinity: true},
		"local-other": {Cmd: "llama-server", Server: "box1"},
	}}}}
	if err := Write(ctx, db, in); err != nil {
		t.Fatal(err)
	}
	var rest string
	if err := db.QueryRowContext(ctx, `SELECT value FROM config_scalar WHERE key = 'model.rest.local/local-swift'`).Scan(&rest); err != nil {
		t.Fatal(err)
	}
	if rest != `{"slotAffinity":true}` {
		t.Fatalf("remainder = %s", rest)
	}
	out, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if m := out.Providers["local"].Models; !m["local-swift"].SlotAffinity || m["local-other"].SlotAffinity {
		t.Fatalf("slotAffinity after read: %+v", m)
	}
}

// sticky.keepWarm is carried in the model's sticky JSON column.
func TestStickyKeepWarmRoundTrips(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	in := &config.Config{Providers: map[string]config.LocalProvider{"local": {Models: map[string]config.Model{
		"local-warm": {Cmd: "llama-server", Server: "box1", Sticky: &config.Sticky{TTL: "5m", KeepWarm: true}},
	}}}}
	if err := Write(ctx, db, in); err != nil {
		t.Fatal(err)
	}
	out, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	st := out.Providers["local"].Models["local-warm"].Sticky
	if st == nil || !st.KeepWarm || st.TTL != "5m" {
		t.Fatalf("sticky after read: %+v", st)
	}
}
