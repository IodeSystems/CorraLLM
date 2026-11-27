package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/iodesystems/corrallm/internal/config"
	"github.com/iodesystems/corrallm/internal/service"
	"github.com/iodesystems/corrallm/internal/store"
)

// newPauseCmds is `corrallm pause` and `corrallm unpause`: take a model out of
// service and back, without the admin token (it may be disabled). Like `spend`
// they write the database directly and ask the daemon to reload; the daemon
// applies the difference as the API op would (proc.Manager.SyncPauses).
func newPauseCmds() (*cobra.Command, *cobra.Command) {
	var (
		forDur time.Duration
		until  string
		reason string
		list   bool
		unit   string
	)
	reload := func() error {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		return exec.Command(self, "service", "reload", "--name", unit).Run()
	}
	pause := &cobra.Command{
		Use:   "pause <model> [--for 30m | --until RFC3339] [--reason text]",
		Short: "Take a model out of service (drains in-flight requests, then unloads)",
		Long: "Take a model out of service through the running daemon, without the admin token.\n\n" +
			"The pause is written to the database and the daemon reloaded (SIGHUP to its\n" +
			"main pid only). The daemon then does what the API pause does: new requests\n" +
			"are refused or fall through to another lane member, in-flight requests\n" +
			"finish, and the backend is unloaded after the last one. Without --for or\n" +
			"--until the pause lasts until `corrallm unpause`. A model hosted by an\n" +
			"extension pauses the whole extension.\n\n" +
			"--list shows the pauses now stored.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, st, done, err := spendDB(cmd.Context())
			if err != nil {
				return err
			}
			defer done()
			if list {
				if len(args) != 0 {
					return errors.New("--list takes no model")
				}
				return listPauses(cmd.OutOrStdout(), st, time.Now())
			}
			if len(args) != 1 {
				return errors.New("pause needs a model name (or --list)")
			}
			return pauseViaDB(cmd.OutOrStdout(), cfg, st, args[0], pauseOpts{
				For: forDur, Until: until, Reason: reason, Reload: reload, Now: time.Now(),
			})
		},
	}
	f := pause.Flags()
	f.DurationVar(&forDur, "for", 0, "pause for this long, e.g. 30m")
	f.StringVar(&until, "until", "", "pause until this RFC3339 time")
	f.StringVar(&reason, "reason", "", "why (default: cli, with your user name)")
	f.BoolVar(&list, "list", false, "list stored pauses")
	f.StringVar(&unit, "name", service.DefaultName, "the daemon's service name (without .service)")

	unpause := &cobra.Command{
		Use:   "unpause <model>",
		Short: "Return a paused model to service (re-warms it when it is pinned or keepWarm)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, st, done, err := spendDB(cmd.Context())
			if err != nil {
				return err
			}
			defer done()
			return unpauseViaDB(cmd.OutOrStdout(), cfg, st, args[0], reload)
		},
	}
	unpause.Flags().StringVar(&unit, "name", service.DefaultName, "the daemon's service name (without .service)")
	return pause, unpause
}

type pauseOpts struct {
	For    time.Duration
	Until  string
	Reason string
	Reload func() error
	Now    time.Time
}

// pauseTarget validates a served model name as the API does (exact, in the
// config) and returns the process key a pause is stored under.
func pauseTarget(cfg *config.Config, model string) (string, error) {
	m, ok := cfg.Models[model]
	if !ok {
		return "", fmt.Errorf("unknown model %q", model)
	}
	return m.ProcKey(model), nil
}

// resolveResumeAt turns --for / --until into a resume time; zero is indefinite.
func resolveResumeAt(forDur time.Duration, until string, now time.Time) (time.Time, error) {
	if forDur != 0 && until != "" {
		return time.Time{}, errors.New("use --for or --until, not both")
	}
	if forDur < 0 {
		return time.Time{}, errors.New("--for must be positive")
	}
	var at time.Time
	switch {
	case forDur > 0:
		at = now.Add(forDur)
	case until != "":
		t, err := time.Parse(time.RFC3339, until)
		if err != nil {
			return time.Time{}, fmt.Errorf("bad --until %q: %w", until, err)
		}
		at = t
	}
	if !at.IsZero() && !at.After(now) {
		return time.Time{}, fmt.Errorf("resume time %s is not in the future", at.Format(time.RFC3339))
	}
	return at, nil
}

func defaultPauseReason() string {
	who := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		who = u.Username
	}
	if who == "" {
		return "cli"
	}
	return "cli (" + who + ")"
}

func pauseViaDB(out io.Writer, cfg *config.Config, st *store.Store, model string, o pauseOpts) error {
	key, err := pauseTarget(cfg, model)
	if err != nil {
		return err
	}
	resumeAt, err := resolveResumeAt(o.For, o.Until, o.Now)
	if err != nil {
		return err
	}
	reason := o.Reason
	if reason == "" {
		reason = defaultPauseReason()
	}
	var resumeMS int64
	if !resumeAt.IsZero() {
		resumeMS = resumeAt.UnixMilli()
	}
	if err := st.SavePause(key, reason, o.Now.UnixMilli(), resumeMS); err != nil {
		return fmt.Errorf("recording the pause: %w", err)
	}
	until := "until unpaused"
	if !resumeAt.IsZero() {
		until = "until " + resumeAt.Format(time.RFC3339)
	}
	_, _ = fmt.Fprintf(out, "paused %s %s (%s)\n", key, until, reason)
	if err := o.Reload(); err != nil {
		_, _ = fmt.Fprintln(out, "stored; the daemon has not read it: run `corrallm service reload`")
	}
	return nil
}

func unpauseViaDB(out io.Writer, cfg *config.Config, st *store.Store, model string, reload func() error) error {
	key, err := pauseTarget(cfg, model)
	if err != nil {
		return err
	}
	rows, err := st.LoadPauses()
	if err != nil {
		return err
	}
	was := false
	for _, r := range rows {
		was = was || r.Target == key
	}
	if !was {
		_, _ = fmt.Fprintf(out, "no stored pause for %s (nothing to lift)\n", key)
		return nil
	}
	if err := st.DeletePause(key); err != nil {
		return fmt.Errorf("clearing the pause: %w", err)
	}
	_, _ = fmt.Fprintf(out, "unpaused %s\n", key)
	if err := reload(); err != nil {
		_, _ = fmt.Fprintln(out, "stored; the daemon has not read it: run `corrallm service reload`")
	}
	return nil
}

func listPauses(out io.Writer, st *store.Store, now time.Time) error {
	rows, err := st.LoadPauses()
	if err != nil {
		return err
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Target < rows[j].Target })
	n := 0
	for _, r := range rows {
		until := "until unpaused"
		if r.ResumeAtMS > 0 {
			if !time.UnixMilli(r.ResumeAtMS).After(now) {
				continue
			}
			until = "until " + time.UnixMilli(r.ResumeAtMS).Format(time.RFC3339)
		}
		n++
		_, _ = fmt.Fprintf(out, "%s\t%s\t%s\tsince %s\n", r.Target, until, r.Reason, time.UnixMilli(r.AtMS).Format(time.RFC3339))
	}
	if n == 0 {
		_, _ = fmt.Fprintln(out, "nothing is paused")
	}
	return nil
}
