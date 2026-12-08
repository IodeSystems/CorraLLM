package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/iodesystems/corrallm/internal/modelwatch"
)

// `corrallm models` — the model files themselves, as opposed to the tools that
// run them (`corrallm tools`).

func newModelsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "models",
		Short: "Report on local models' weights (where they came from, whether the source has newer ones)",
	}
	cmd.AddCommand(newModelsUpdatesCmd())
	return cmd
}

func newModelsUpdatesCmd() *cobra.Command {
	var configPath string
	var asJSON, all bool
	cmd := &cobra.Command{
		Use:   "updates",
		Short: "Compare each local model's `source:` with its Hugging Face repo, now",
		Long: `Compares each local model that declares a source: with Hugging Face.

A file is compared by content (the repo's sha256 against the one recorded),
so a commit that only edits the model card is not an update. A watched repo
(the checkpoint a pack is built from) counts as updated when one of its weight
files changed after the source revision's date.

Reports only; nothing is downloaded. The daemon runs the same check twice a
day and logs (and alerts, with --alert-ntfy) each update once.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := liveConfig(configPath)
			if err != nil {
				return err
			}
			models := cfg.AllModels()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			res := modelwatch.Check(ctx, modelwatch.NewHF(), models)
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}
			printModelUpdates(cmd.OutOrStdout(), res)
			if all {
				var none []string
				for n, m := range models {
					if m.Source == nil && m.Cmd != "" {
						none = append(none, n)
					}
				}
				sort.Strings(none)
				if len(none) > 0 {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nno source recorded (not checked): %s\n", strings.Join(none, ", "))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "path to the corrallm YAML config")
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	cmd.Flags().BoolVar(&all, "all", false, "also list local models that record no source")
	return cmd
}

func printModelUpdates(w io.Writer, res []modelwatch.Result) {
	if len(res) == 0 {
		_, _ = fmt.Fprintln(w, "no model declares a source: (see config.ModelSource)")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "MODEL\tKIND\tREPO\tFILE\tSTATUS\tDETAIL")
	for _, r := range res {
		file, detail := r.Path, ""
		if r.Kind == "watch" {
			file = "-"
		}
		switch r.Status {
		case modelwatch.Updated:
			_, detail = modelwatch.Describe(r)
		case modelwatch.Current:
			if r.Commit != nil {
				detail = "last change " + r.Commit.Date.UTC().Format("2006-01-02")
			}
		case modelwatch.Missing:
			detail = "not in the repo any more (renamed or removed)"
		case modelwatch.Unknown:
			detail = r.Error
			if detail == "" && r.Latest != "" {
				detail = "no sha256 recorded; the repo has " + r.Latest
			}
		case modelwatch.Failed:
			detail = r.Error
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Model, r.Kind, r.Repo, file, strings.ToUpper(string(r.Status)), detail)
	}
	_ = tw.Flush()
}
