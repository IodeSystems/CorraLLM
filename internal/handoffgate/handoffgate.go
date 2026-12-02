// Package handoffgate is the pre-handoff gate: a branch that has no commits of
// its own relative to base is refused at hand-off, because the work then exists
// only as uncommitted files in the tree and nothing a reviewer can read would
// land. The gate names what is missing so the refusal tells the dev exactly
// what to commit.
package handoffgate

import (
	"fmt"
	"os/exec"
	"strings"
)

// Result is the gate's verdict on one hand-off.
type Result struct {
	// Allowed is true when the branch has at least one commit of its own and
	// the hand-off may proceed.
	Allowed bool
	// CommitCount is the number of commits on the branch above base.
	CommitCount int
	// Missing names the work that has no commit: the uncommitted and untracked
	// files. Populated on a refusal; empty when the branch has commits.
	Missing []string
	// Message is the human-readable refusal, ready to show a dev.
	Message string
}

// Evaluate is the decision, separated from the git plumbing so the composition
// — count + uncommitted files in, verdict out — is testable without a repo.
//
// A branch with one or more commits of its own is allowed. A branch with zero
// commits is refused, and the refusal names the uncommitted files (the work
// that should be committed), or the absence of them when the tree is clean.
func Evaluate(commitCount int, uncommitted []string) Result {
	if commitCount > 0 {
		return Result{Allowed: true, CommitCount: commitCount}
	}

	r := Result{Allowed: false, CommitCount: 0, Missing: uncommitted}
	switch len(uncommitted) {
	case 0:
		r.Message = "hand-off refused: the branch has no commits of its own and the tree is clean — there is no work to hand off"
	default:
		r.Message = fmt.Sprintf("hand-off refused: the branch has 0 commits of its own relative to base; commit the %d file(s) that exist only uncommitted:\n%s",
			len(uncommitted), indent("\n"+strings.Join(uncommitted, "\n"), "\t"))
	}
	return r
}

// Check gathers the two facts — commits above base, and uncommitted files —
// from the repo at dir and passes them to Evaluate. branch and base are refs
// (e.g. HEAD and main); an empty branch means HEAD.
func Check(dir, branch, base string) (Result, error) {
	if branch == "" {
		branch = "HEAD"
	}
	if base == "" {
		base = "main"
	}

	count, err := commitCount(dir, base, branch)
	if err != nil {
		return Result{}, fmt.Errorf("handoffgate: count commits: %w", err)
	}
	uncommitted, err := uncommittedFiles(dir)
	if err != nil {
		return Result{}, fmt.Errorf("handoffgate: list uncommitted files: %w", err)
	}

	return Evaluate(count, uncommitted), nil
}

// commitCount returns how many commits are on branch above base.
func commitCount(dir, base, branch string) (int, error) {
	out, err := git(dir, "rev-list", "--count", base+".."+branch)
	if err != nil {
		return 0, err
	}
	n, err := parseInt(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", out, err)
	}
	return n, nil
}

// uncommittedFiles returns the paths that are modified, staged, or untracked —
// the work that has no commit yet.
func uncommittedFiles(dir string) ([]string, error) {
	out, err := git(dir, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		// Porcelain line: XY <path>. Renames are "R  old -> new"; the part after
		// the space is the current path, which is what a dev would commit.
		path := strings.TrimSpace(line[2:])
		if i := strings.Index(path, " -> "); i >= 0 {
			path = path[i+4:]
		}
		files = append(files, path)
	}
	return files, nil
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		// exec.ExitError keeps stderr on .Stderr; surface it.
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = prefix + l
		}
	}
	return strings.Join(lines, "\n")
}
