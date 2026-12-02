package handoffgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestZeroCommitGate is the composition test for the D7 gate: a branch with 0
// commits of its own relative to base is refused at hand-off, and the refusal
// names the missing work. It drives the whole path — Check reads the two facts
// from git (commits above base, uncommitted files) and hands them to Evaluate,
// which renders the verdict — against a real repository, asserting both the
// positive case (a branch with commits is allowed) and the empty/absence cases
// (0 commits with uncommitted files, and 0 commits with a clean tree).
func TestZeroCommitGate(t *testing.T) {
	repo := gitRepo(t)

	// Base: one commit on main. This is the cut point a task branch is
	// measured against.
	commitFile(t, repo, "base.txt", "base\n")

	// --- positive: the branch has a commit of its own → allowed.
	gitc(t, repo, "checkout", "-b", "task")
	commitFile(t, repo, "work.txt", "work\n")

	r, err := Check(repo, "task", "main")
	if err != nil {
		t.Fatalf("Check (positive): %v", err)
	}
	if !r.Allowed {
		t.Fatalf("expected a branch with a commit to be allowed, got refusal: %s", r.Message)
	}
	if r.CommitCount != 1 {
		t.Errorf("CommitCount = %d, want 1", r.CommitCount)
	}
	if len(r.Missing) != 0 {
		t.Errorf("Missing = %v on an allowed hand-off, want empty", r.Missing)
	}

	// --- empty case: the branch has 0 commits of its own, and the work exists
	// only uncommitted in the tree → refused, naming the files.
	gitc(t, repo, "checkout", "main")
	gitc(t, repo, "branch", "-D", "task")
	gitc(t, repo, "checkout", "-b", "task2")
	writeFile(t, repo, "untracked.txt", "only in the tree\n")
	writeFile(t, repo, "base.txt", "base\nchanged\n")

	r, err = Check(repo, "task2", "main")
	if err != nil {
		t.Fatalf("Check (uncommitted): %v", err)
	}
	if r.Allowed {
		t.Fatalf("expected a 0-commit branch to be refused, got allowed")
	}
	if r.CommitCount != 0 {
		t.Errorf("CommitCount = %d, want 0", r.CommitCount)
	}
	for _, f := range []string{"base.txt", "untracked.txt"} {
		if !contains(r.Missing, f) {
			t.Errorf("refusal does not name %q; named: %v", f, r.Missing)
		}
		if !strings.Contains(r.Message, f) {
			t.Errorf("refusal message does not name %q:\n%s", f, r.Message)
		}
	}

	// --- absence case: 0 commits and a clean tree → refused, naming that
	// there is nothing to hand off. Restore the tree first: the files above are
	// untracked/modified at repo level, so they survive the branch switch.
	gitc(t, repo, "checkout", "main")
	gitc(t, repo, "branch", "-D", "task2")
	gitc(t, repo, "checkout", "-q", "--", "base.txt")
	run(t, repo, "rm", "-f", filepath.Join(repo, "untracked.txt"))

	r, err = Check(repo, "main", "main")
	if err != nil {
		t.Fatalf("Check (clean): %v", err)
	}
	if r.Allowed {
		t.Fatalf("expected a 0-commit clean branch to be refused, got allowed")
	}
	if len(r.Missing) != 0 {
		t.Errorf("Missing = %v on a clean tree, want empty", r.Missing)
	}
	if !strings.Contains(r.Message, "no commits") {
		t.Errorf("refusal message should say there are no commits:\n%s", r.Message)
	}
}

// TestEvaluateNamesTheMissingWork checks the decision on its own: the refusal
// names the uncommitted files, and an allowed verdict carries no names.
func TestEvaluateNamesTheMissingWork(t *testing.T) {
	if r := Evaluate(3, nil); !r.Allowed {
		t.Errorf("Evaluate(3, nil) should allow")
	}
	r := Evaluate(0, []string{"a.go", "b.txt"})
	if r.Allowed {
		t.Fatalf("Evaluate(0, files) should refuse")
	}
	for _, f := range []string{"a.go", "b.txt"} {
		if !strings.Contains(r.Message, f) {
			t.Errorf("refusal should name %q:\n%s", f, r.Message)
		}
	}
	if len(r.Missing) != 2 {
		t.Errorf("Missing = %v, want the two files", r.Missing)
	}
}

// --- git helpers for a throwaway repo in t.TempDir().

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q", "-b", "main")
	run(t, dir, "git", "config", "user.email", "test@example.com")
	run(t, dir, "git", "config", "user.name", "test")
	return dir
}

// gitc runs a git command in dir, failing the test on a non-zero exit.
func gitc(t *testing.T, dir string, args ...string) {
	t.Helper()
	run(t, dir, "git", args...)
}

func run(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
}

func writeFile(t *testing.T, dir, path, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitFile(t *testing.T, dir, path, content string) {
	t.Helper()
	writeFile(t, dir, path, content)
	gitc(t, dir, "add", "-A")
	gitc(t, dir, "commit", "-q", "-m", "add "+path)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
