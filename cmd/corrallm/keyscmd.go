package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/iodesystems/corrallm/internal/config"
)

// `corrallm keys …` manages the subkeys of the caller's own key (/v1/keys):
// mint one per project, change its models, budgets and expiry, switch it off,
// revoke it. Every configured key may mint; a subkey may not.

// keyView is a key as /v1/keys shows it.
type keyView struct {
	Key      string                  `json:"key"`
	Label    string                  `json:"label"`
	Models   []string                `json:"models"`
	Budgets  config.KeyBudgets       `json:"budgets"`
	Expires  string                  `json:"expires"`
	Disabled bool                    `json:"disabled"`
	Windows  map[string][]windowView `json:"windows"`
	Warnings []string                `json:"warnings"`
	ZDR      bool                    `json:"zdr"`
}

type windowView struct {
	Label   string  `json:"label"`
	Limit   float64 `json:"limit"`
	Used    float64 `json:"used"`
	Blocked bool    `json:"blocked"`
}

// accessFlags are the models/budget/expiry flags `keys mint` and `keys set`
// share.
type accessFlags struct {
	label, ttl, expires  string
	models, budgets      []string
	allModels, noBudgets bool
	noExpiry             bool
	zdr                  bool
}

func (a *accessFlags) bind(cmd *cobra.Command, forSet bool) {
	f := cmd.Flags()
	f.StringVar(&a.label, "label", "", "the key's name (required at mint, unique among your subkeys)")
	f.StringSliceVar(&a.models, "models", nil, "selectors it may see and use, comma-separated: local, proxy, provider:<name>, cred:<provider>/<name>, model:<name> (default: every model the parent may use)")
	f.StringArrayVar(&a.budgets, "budget", nil, "a budget, repeatable: "+budgetSyntax)
	f.StringVar(&a.ttl, "ttl", "", "expires this long from now: 48h, 7d")
	f.StringVar(&a.expires, "expires", "", "expiry, RFC 3339")
	f.BoolVar(&a.zdr, "zdr", false, "zero data retention: no prompt or reply of the subkey's is stored, and only ZDR-eligible models serve it (--zdr=false turns its own off; never its parent's)")
	if forSet {
		f.BoolVar(&a.allModels, "all-models", false, "remove the models filter (every model the parent may use)")
		f.BoolVar(&a.noBudgets, "no-budgets", false, "remove every budget")
		f.BoolVar(&a.noExpiry, "no-expiry", false, "remove the expiry")
	}
}

// body has only what was set. --budget replaces ALL budgets, --models the
// whole filter: the server stores each as one value.
func (a *accessFlags) body(cmd *cobra.Command) (map[string]any, error) {
	b := map[string]any{}
	ch := cmd.Flags().Changed
	if ch("label") {
		b["label"] = a.label
	}
	if ch("zdr") {
		b["zdr"] = a.zdr
	}
	switch {
	case ch("models") && ch("all-models"):
		return nil, fmt.Errorf("--models and --all-models together")
	case ch("models"):
		m, err := parseModels(a.models)
		if err != nil {
			return nil, err
		}
		b["models"] = m
	case a.allModels:
		b["models"] = []string{}
	}
	switch {
	case ch("budget") && a.noBudgets:
		return nil, fmt.Errorf("--budget and --no-budgets together")
	case ch("budget"):
		bs, err := parseBudgets(a.budgets)
		if err != nil {
			return nil, err
		}
		b["budgets"] = bs
	case a.noBudgets:
		b["budgets"] = config.KeyBudgets{}
	}
	n := 0
	for _, f := range []string{"ttl", "expires", "no-expiry"} {
		if ch(f) {
			n++
		}
	}
	if n > 1 {
		return nil, fmt.Errorf("--ttl, --expires and --no-expiry: use one")
	}
	switch {
	case ch("ttl"):
		b["ttl"] = a.ttl
	case ch("expires"):
		b["expires"] = a.expires
	case a.noExpiry:
		b["ttl"] = ""
	}
	return b, nil
}

func newKeysCmd() *cobra.Command {
	var cf clientFlags
	cmd := &cobra.Command{
		Use:   "keys",
		Short: "Manage your key's subkeys: mint, change budgets and models, expire, revoke",
		Long: "Manages the subkeys of your own key (CORRALLM_KEY or --key-file) on a running corrallm.\n" +
			"A subkey may use only what both it and your key permit, and its requests count against\n" +
			"both its budgets and yours. Subkey budgets may add up to more than yours (your budget\n" +
			"stops the total); the server warns when they do.\n\n" +
			"Your own key's budgets are the owner's: ask with `corrallm request more`.",
	}
	cf.bind(cmd)

	call := func(c *cobra.Command, method, path string, body any) ([]byte, error) {
		key, err := cf.key(true)
		if err != nil {
			return nil, err
		}
		return apiCall(method, cf.base()+path, key, nil, body, nil)
	}

	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"info"},
		Short:   "Your key's models, budgets and spend, and every subkey (any key may run it)",
		Args:    cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			raw, err := call(c, http.MethodGet, "/v1/keys", nil)
			if err != nil {
				return err
			}
			if cf.json {
				printJSON(c.OutOrStdout(), raw)
				return nil
			}
			var out struct {
				Self struct {
					Models    []string                `json:"models"`
					Budgets   config.KeyBudgets       `json:"budgets"`
					Windows   map[string][]windowView `json:"windows"`
					Warnings  []string                `json:"warnings"`
					Expires   string                  `json:"expires"`
					ZDR       bool                    `json:"zdr"`
					ValueAdds []struct {
						USD, Spent float64
						Model      string
						Active     bool
					} `json:"valueAdds"`
				} `json:"self"`
				Keys []keyView `json:"keys"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return err
			}
			w := c.OutOrStdout()
			_, _ = fmt.Fprintln(w, "your key")
			if out.Self.ZDR {
				_, _ = fmt.Fprintln(w, "  zdr:     on (zero data retention)")
			}
			_, _ = fmt.Fprintf(w, "  models:  %s\n", modelsText(out.Self.Models))
			printBudgets(w, out.Self.Budgets, out.Self.Windows)
			for _, v := range out.Self.ValueAdds {
				if v.Active {
					_, _ = fmt.Fprintf(w, "  value add: $%.2f of $%.2f left%s\n", v.USD-v.Spent, v.USD, onModel(v.Model))
				}
			}
			if out.Self.Expires != "" {
				_, _ = fmt.Fprintf(w, "  expires: %s\n", out.Self.Expires)
			}
			for _, s := range out.Self.Warnings {
				_, _ = fmt.Fprintf(w, "  warning: %s\n", s)
			}
			printKeyAccount(w, raw)
			if len(out.Keys) == 0 {
				_, _ = fmt.Fprintln(w, "\nno subkeys (mint one with: corrallm keys mint --label NAME)")
				return nil
			}
			sort.SliceStable(out.Keys, func(i, j int) bool { return out.Keys[i].Label < out.Keys[j].Label })
			for _, k := range out.Keys {
				state := "on"
				if k.Disabled {
					state = "off"
				}
				_, _ = fmt.Fprintf(w, "\n%s  %s  (%s)\n", k.Key, firstOf(k.Label, "(no label)"), state)
				if k.ZDR {
					_, _ = fmt.Fprintln(w, "  zdr:     on (zero data retention)")
				}
				_, _ = fmt.Fprintf(w, "  models:  %s\n", modelsText(k.Models))
				printBudgets(w, k.Budgets, k.Windows)
				if k.Expires != "" {
					_, _ = fmt.Fprintf(w, "  expires: %s\n", k.Expires)
				}
			}
			return nil
		},
	}

	var ma accessFlags
	mintCmd := &cobra.Command{
		Use:   "mint",
		Short: "Mint a subkey; its key is printed alone on stdout",
		Long: "Mints a subkey of your key. It is live at once. --label is required and must be unique\n" +
			"among your subkeys. A subkey budget may not exceed your own budget for the same window.\n\n" +
			"  corrallm keys mint --label proj-a --models local,model:*deepseek* \\\n" +
			"      --budget 'model:*deepseek*=$1.70/calendar-day,hard' --ttl 30d",
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if strings.TrimSpace(ma.label) == "" {
				return fmt.Errorf("--label is required: name the subkey for what it is used for")
			}
			body, err := ma.body(c)
			if err != nil {
				return err
			}
			raw, err := call(c, http.MethodPost, "/v1/keys", body)
			if err != nil {
				return err
			}
			return printKey(c, raw, cf.json, true)
		},
	}
	ma.bind(mintCmd, false)

	var sa accessFlags
	setCmd := &cobra.Command{
		Use:   "set KEY",
		Short: "Change a subkey: label, models, budgets, expiry, zdr",
		Long: "Changes only what you pass. A budget may not exceed your own for the same window; one below\n" +
			"what the subkey already spent is allowed (it is refused until the window turns).\n" +
			"--budget replaces ALL of the subkey's budgets and --models its\n" +
			"whole filter, so list every one you want to keep.\n\n" +
			"  corrallm keys set ck-… --budget '*=$4/calendar-day' --budget 'model:*deepseek*=$2/calendar-day,hard'",
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			body, err := sa.body(c)
			if err != nil {
				return err
			}
			if len(body) == 0 {
				return fmt.Errorf("nothing to change: pass --label, --models, --budget, --ttl or another change")
			}
			raw, err := call(c, http.MethodPatch, "/v1/keys/"+url.PathEscape(args[0]), body)
			if err != nil {
				return err
			}
			return printKey(c, raw, cf.json, false)
		},
	}
	sa.bind(setCmd, true)

	var repSince, repUntil, repLast string
	reportCmd := &cobra.Command{
		Use:   "report",
		Short: "Usage per key (you, then your subkeys), broken down by served model, over a window",
		Long: "Reports the usage of your key and every subkey you minted, each as its own row broken\n" +
			"down by served model: calls, errors, model time, queued time, tokens (prompt, cached,\n" +
			"completion, reasoning), and cost.\n\n" +
			"The window is --since/--until (RFC 3339) or --last 24h / 7d (resolved here, to now\n" +
			"minus that long). Omit all three for the whole log. --last cannot mix with\n" +
			"--since or --until.\n\n" +
			"  --json passes the server's JSON through, for scripts and schedules.",
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ch := c.Flags().Changed
			if ch("last") && (ch("since") || ch("until")) {
				return fmt.Errorf("--last cannot mix with --since or --until")
			}
			since, until := repSince, repUntil
			if ch("last") {
				d, err := parseDuration(repLast)
				if err != nil {
					return fmt.Errorf("--last %q: want a duration, e.g. 24h, 7d", repLast)
				}
				now := time.Now().UTC()
				since = now.Add(-d).Format(time.RFC3339)
				until = now.Format(time.RFC3339)
			}
			q := url.Values{}
			if since != "" {
				q.Set("since", since)
			}
			if until != "" {
				q.Set("until", until)
			}
			path := "/v1/keys/report"
			if enc := q.Encode(); enc != "" {
				path += "?" + enc
			}
			raw, err := call(c, http.MethodGet, path, nil)
			if err != nil {
				return err
			}
			if cf.json {
				// Byte-for-byte: a schedule reads these rows the way it reads the
				// API, so do not re-encode them here.
				_, _ = c.OutOrStdout().Write(raw)
				return nil
			}
			var rep keyReportReply
			if err := json.Unmarshal(raw, &rep); err != nil {
				return err
			}
			printKeyReport(c.OutOrStdout(), rep)
			return nil
		},
	}
	repF := reportCmd.Flags()
	repF.StringVar(&repSince, "since", "", "window start, RFC 3339")
	repF.StringVar(&repUntil, "until", "", "window end, RFC 3339")
	repF.StringVar(&repLast, "last", "", "window, this long from now: 24h, 7d")

	toggle := func(use, short string, off bool) *cobra.Command {
		return &cobra.Command{
			Use:   use + " KEY",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				raw, err := call(c, http.MethodPatch, "/v1/keys/"+url.PathEscape(args[0]), map[string]any{"disabled": off})
				if err != nil {
					return err
				}
				return printKey(c, raw, cf.json, false)
			},
		}
	}
	revokeCmd := &cobra.Command{
		Use:   "revoke KEY",
		Short: "Delete a subkey; it answers 401 from then on",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			raw, err := call(c, http.MethodDelete, "/v1/keys/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			if cf.json {
				printJSON(c.OutOrStdout(), raw)
				return nil
			}
			_, _ = fmt.Fprintf(c.OutOrStdout(), "revoked %s\n", args[0])
			return nil
		},
	}

	cmd.AddCommand(listCmd, mintCmd, setCmd, reportCmd,
		toggle("disable", "Switch a subkey off, keeping it and its budgets", true),
		toggle("enable", "Switch a subkey back on", false),
		revokeCmd)
	return cmd
}

// printKey shows one key from a /v1/keys reply. A minted key goes alone to
// stdout so `KEY=$(corrallm keys mint …)` works; the rest goes to stderr.
func printKey(c *cobra.Command, raw []byte, asJSON, minted bool) error {
	if asJSON {
		printJSON(c.OutOrStdout(), raw)
		return nil
	}
	var k keyView
	if err := json.Unmarshal(raw, &k); err != nil {
		return err
	}
	w := c.ErrOrStderr()
	if minted {
		_, _ = fmt.Fprintln(c.OutOrStdout(), k.Key)
	} else {
		w = c.OutOrStdout()
		_, _ = fmt.Fprintln(w, k.Key)
	}
	state := "on"
	if k.Disabled {
		state = "off"
	}
	_, _ = fmt.Fprintf(w, "  label:   %s (%s)\n", firstOf(k.Label, "(none)"), state)
	if k.ZDR {
		_, _ = fmt.Fprintln(w, "  zdr:     on (zero data retention)")
	}
	_, _ = fmt.Fprintf(w, "  models:  %s\n", modelsText(k.Models))
	printBudgets(w, k.Budgets, k.Windows)
	if k.Expires != "" {
		_, _ = fmt.Fprintf(w, "  expires: %s\n", k.Expires)
	}
	for _, s := range k.Warnings {
		_, _ = fmt.Fprintf(w, "  warning: %s\n", s)
	}
	return nil
}

// printBudgets shows each budget with its window's spend.
func printBudgets(w io.Writer, b config.KeyBudgets, windows map[string][]windowView) {
	if len(b) == 0 {
		_, _ = fmt.Fprintln(w, "  budgets: none")
		return
	}
	_, _ = fmt.Fprintln(w, "  budgets:")
	for _, sel := range b.Selectors() {
		for _, l := range b[sel] {
			line := fmt.Sprintf("    %-28s %s", sel, l.Compact())
			for _, win := range windows[sel] {
				if win.Label == l.Label() {
					line += "  " + spentWords(l.Dimension(), win)
				}
			}
			_, _ = fmt.Fprintln(w, line)
		}
	}
}

func spentWords(dim string, w windowView) string {
	amt := func(n float64) string {
		if dim == config.DimUSD {
			return fmt.Sprintf("$%.2f", n)
		}
		return fmt.Sprintf("%.0f", n)
	}
	s := amt(w.Used) + " of " + amt(w.Limit) + " used"
	if w.Blocked {
		s += " — FULL"
	}
	return s
}

func onModel(m string) string {
	if m == "" {
		return ""
	}
	return " on " + strings.TrimSpace(m)
}

// keyReportReply is /v1/keys/report as the CLI sees it. The field set is the
// API's; --json passes the raw body through, so the shapes must not drift.
type keyReportReply struct {
	Window struct {
		Since string `json:"since"`
		Until string `json:"until"`
	} `json:"window"`
	Rows []struct {
		Key    string `json:"key"`
		Label  string `json:"label"`
		Models []struct {
			Served           string  `json:"served"`
			Calls            int64   `json:"calls"`
			Errors           int64   `json:"errors"`
			DwellMS          int64   `json:"dwellMs"`
			QueuedMS         int64   `json:"queuedMs"`
			PromptTokens     int64   `json:"promptTokens"`
			CachedTokens     int64   `json:"cachedTokens"`
			CompletionTokens int64   `json:"completionTokens"`
			ReasoningTokens  int64   `json:"reasoningTokens"`
			CostUSD          float64 `json:"costUsd"`
		} `json:"models"`
	} `json:"rows"`
}

// printKeyReport renders the rows: your own key first, then your subkeys,
// each with one line per served model. The order comes from the API.
func printKeyReport(w io.Writer, rep keyReportReply) {
	win := ""
	switch {
	case rep.Window.Since != "" && rep.Window.Until != "":
		win = rep.Window.Since + " → " + rep.Window.Until
	case rep.Window.Since != "":
		win = "since " + rep.Window.Since
	case rep.Window.Until != "":
		win = "until " + rep.Window.Until
	}
	if win != "" {
		_, _ = fmt.Fprintf(w, "window: %s\n\n", win)
	}
	for i, r := range rep.Rows {
		name := firstOf(r.Label, "(no label)")
		if i == 0 {
			_, _ = fmt.Fprintf(w, "you  %s\n", r.Key)
		} else {
			_, _ = fmt.Fprintf(w, "%s  %s\n", r.Key, name)
		}
		if len(r.Models) == 0 {
			_, _ = fmt.Fprintln(w, "  (no traffic in the window)")
			continue
		}
		for _, m := range r.Models {
			cacheHit := 0.0
			if m.PromptTokens > 0 {
				cacheHit = float64(m.CachedTokens) / float64(m.PromptTokens) * 100
			}
			_, _ = fmt.Fprintf(w, "  %-20s %5d calls  %4d err  dwell %s  queued %s  ",
				m.Served, m.Calls, m.Errors, durWords(m.DwellMS), durWords(m.QueuedMS))
			_, _ = fmt.Fprintf(w, "%s  cache %.0f%%  $%.4f\n",
				tokensWords(m.PromptTokens, m.CachedTokens, m.CompletionTokens, m.ReasoningTokens),
				cacheHit, m.CostUSD)
		}
	}
}

func durWords(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	return d.Round(time.Millisecond).String()
}

func tokensWords(prompt, cached, completion, reasoning int64) string {
	s := "prompt " + strconv.FormatInt(prompt, 10) + " (cached " + strconv.FormatInt(cached, 10) + ")"
	if completion > 0 {
		s += "  completion " + strconv.FormatInt(completion, 10)
	}
	if reasoning > 0 {
		s += "  reasoning " + strconv.FormatInt(reasoning, 10)
	}
	return s
}

// parseDuration is time.ParseDuration plus days: the help advertises "7d" and
// the spec names it, but Go's duration grammar stops at hours. A trailing "d"
// is N days; everything else is unchanged.
func parseDuration(s string) (time.Duration, error) {
	t := strings.TrimSpace(s)
	if n, ok := strings.CutSuffix(t, "d"); ok {
		if days, err := strconv.Atoi(n); err == nil {
			return time.Duration(days) * 24 * time.Hour, nil
		}
	}
	return time.ParseDuration(t)
}
