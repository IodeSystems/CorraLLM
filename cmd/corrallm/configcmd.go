package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/iodesystems/corrallm/internal/configdb"

	_ "modernc.org/sqlite"
)

// openConfigDB opens the database configuration now lives in.
//
// Read-write on purpose even for export: the schema is applied on open, and a
// brand-new database that cannot be initialised would fail with something far
// less obvious than "cannot create tables".
func openConfigDB(dbPath string) (*sql.DB, *configdb.Source, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, nil, err
	}
	if err := configdb.Apply(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, &configdb.Source{DB: db}, nil
}

// DefaultConfigPath is where corrallm keeps the config it OWNS.
//
// A per-user path rather than the working directory, because a managed config
// is not a project file: it follows the daemon, not the checkout it happened to
// be started from.
func DefaultConfigPath() string {
	if p := os.Getenv("CORRALLM_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "./corrallm.yaml"
	}
	return filepath.Join(home, ".corrallm", "config.yml")
}

// The config subcommands. Configuration lives in SQLite; these are how it gets
// in and out in a form a human can read.
//
// `import` is GONE. It converted a hand-written config into a managed FILE,
// carrying comments across as notes — useful when a file was the destination,
// and pointless once nothing reads one. `config load` is the replacement: it
// parses a YAML config and stores it. Comments still do not survive, but they
// never did.
func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Inspect and manage corrallm's configuration"}

	var pathDB string
	pathCmd := &cobra.Command{
		Use:   "path",
		Short: "Print where the configuration lives",
		Long: "Prints the database holding the configuration.\n\n" +
			"It used to print a YAML file. That file no longer exists — config lives in\n" +
			"SQLite — and printing a path nothing reads is how somebody ends up editing it\n" +
			"and wondering why nothing changed. Use `config export` for a readable copy.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := derivePaths(defaultHome(), "", pathDB)
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), p.db)
			return nil
		},
	}
	pathCmd.Flags().StringVar(&pathDB, "db", "", "override the database path")
	var dbPath string
	var exportOut string
	exportCmd := &cobra.Command{
		Use:   "export",
		Short: "Write the stored configuration out as YAML",
		Long: "Renders the configuration held in the database as YAML.\n\n" +
			"This is the escape hatch. Config lives in SQLite, which is not readable with a\n" +
			"text editor and not diffable in git; an export is how you take a backup, review\n" +
			"a change, or move a config to another machine. It exports what was STORED rather\n" +
			"than what was resolved, so the output can be imported again — an export you\n" +
			"cannot re-import is a backup of nothing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := derivePaths(defaultHome(), "", dbPath)
			db, src, err := openConfigDB(p.db)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			out, err := src.ExportYAML(cmd.Context())
			if err != nil {
				return err
			}
			if exportOut == "" || exportOut == "-" {
				_, err = cmd.OutOrStdout().Write(out)
				return err
			}
			if err := os.WriteFile(exportOut, out, 0o600); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s (%d bytes)\n", exportOut, len(out))
			return nil
		},
	}
	exportCmd.Flags().StringVar(&exportOut, "out", "", "write here instead of stdout")
	exportCmd.Flags().StringVar(&dbPath, "db", "", "database holding the config")

	var loadDB string
	var loadForce bool
	loadCmd := &cobra.Command{
		Use:   "load <config.yaml>",
		Short: "Replace the stored configuration with a YAML file",
		Long: "Parses, validates and stores a YAML config, REPLACING what is there.\n\n" +
			"The inverse of export, and the way to restore a backup or move a config between\n" +
			"machines. Validation happens before anything is written: an invalid config is\n" +
			"refused rather than stored and discovered at the next restart.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := derivePaths(defaultHome(), "", loadDB)
			db, src, err := openConfigDB(p.db)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			empty, err := configdb.IsEmpty(cmd.Context(), db)
			if err != nil {
				return err
			}
			if !empty && !loadForce {
				return fmt.Errorf("the database already holds a configuration; pass --force to replace it (export it first if you want a copy)")
			}
			c, err := src.ImportFile(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "stored %s — %d models, %d servers, %d lanes\n",
				args[0], len(c.AllModels()), len(c.Servers), len(c.Lanes))
			return nil
		},
	}
	loadCmd.Flags().StringVar(&loadDB, "db", "", "database to store the config in")
	loadCmd.Flags().BoolVar(&loadForce, "force", false, "replace an existing stored configuration")

	var histDB string
	var histLimit int
	histCmd := &cobra.Command{
		Use:   "history",
		Short: "List recorded configuration revisions, newest first",
		Long: "Every save records what the configuration became.\n\n" +
			"This is what a rewritten file could never answer: what did this look like\n" +
			"yesterday, and what changed it. Use `config show <id>` to read one and\n" +
			"`config restore <id>` to make it current again.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := derivePaths(defaultHome(), "", histDB)
			db, _, err := openConfigDB(p.db)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			revs, err := configdb.Revisions(cmd.Context(), db, histLimit)
			if err != nil {
				return err
			}
			if len(revs) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "no revisions recorded yet")
				return nil
			}
			for _, r := range revs {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-6d %s  %6dB  %s\n",
					r.ID, r.At.Format("2006-01-02 15:04:05"), r.Size, r.Note)
			}
			return nil
		},
	}
	histCmd.Flags().StringVar(&histDB, "db", "", "database holding the config")
	histCmd.Flags().IntVar(&histLimit, "limit", 20, "how many revisions to list")

	var showDB string
	showCmd := &cobra.Command{
		Use:   "show <revision-id>",
		Short: "Print one recorded revision as YAML",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var id int64
			if _, err := fmt.Sscanf(args[0], "%d", &id); err != nil {
				return fmt.Errorf("revision id must be a number: %q", args[0])
			}
			p := derivePaths(defaultHome(), "", showDB)
			db, _, err := openConfigDB(p.db)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			y, err := configdb.RevisionYAML(cmd.Context(), db, id)
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), y)
			return err
		},
	}
	showCmd.Flags().StringVar(&showDB, "db", "", "database holding the config")

	var restoreDB string
	restoreCmd := &cobra.Command{
		Use:   "restore <revision-id>",
		Short: "Make an earlier revision the current configuration",
		Long: "Restores a recorded revision.\n\n" +
			"The restore is itself a change: it is validated like any other save, and\n" +
			"recorded as a NEW revision rather than rewinding the history. A revision that\n" +
			"is no longer valid — it names a server that has since been removed — is\n" +
			"refused rather than restored into a daemon that cannot run it.\n\n" +
			"A running daemon does not notice by itself: `corrallm service reload`\n" +
			"(SIGHUP to the main process only — signalling the whole service would stop every backend too).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var id int64
			if _, err := fmt.Sscanf(args[0], "%d", &id); err != nil {
				return fmt.Errorf("revision id must be a number: %q", args[0])
			}
			p := derivePaths(defaultHome(), "", restoreDB)
			db, src, err := openConfigDB(p.db)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			if err := src.Restore(cmd.Context(), id); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"restored revision %d — `corrallm service reload` to pick it up\n", id)
			return nil
		},
	}
	restoreCmd.Flags().StringVar(&restoreDB, "db", "", "database holding the config")

	cmd.AddCommand(pathCmd, exportCmd, loadCmd, histCmd, showCmd, restoreCmd, newSecretCmd())
	return cmd
}
