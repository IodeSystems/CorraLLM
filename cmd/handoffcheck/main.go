// Command handoffcheck is the pre-handoff gate: it refuses a branch that has
// no commits of its own relative to base, naming the uncommitted files that
// are the only trace of the work. It is invoked by scripts/handoff-check.sh,
// which is wired into the Makefile so the declared check surface runs it.
//
// Usage: handoffcheck [branch] [base]
//
// branch defaults to HEAD, base to main. Exit 0 allows the hand-off; exit 1
// refuses it and prints the refusal on stdout so a reviewer reads what is
// missing.
package main

import (
	"fmt"
	"os"

	"github.com/iodesystems/corrallm/internal/handoffgate"
)

func main() {
	branch := "HEAD"
	base := "main"
	if len(os.Args) > 1 && os.Args[1] != "" {
		branch = os.Args[1]
	}
	if len(os.Args) > 2 && os.Args[2] != "" {
		base = os.Args[2]
	}

	// The gate runs wherever it is invoked from; the repo root is where git
	// finds the refs.
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "handoffcheck: %v\n", err)
		os.Exit(2)
	}

	r, err := handoffgate.Check(dir, branch, base)
	if err != nil {
		// Not a refusal: the check itself failed (no git, bad ref). Distinguish
		// it from a refusal so a broken check does not pass as a clean tree.
		fmt.Fprintf(os.Stderr, "handoffcheck: %v\n", err)
		os.Exit(2)
	}

	if !r.Allowed {
		fmt.Println(r.Message)
		os.Exit(1)
	}
	os.Exit(0)
}
