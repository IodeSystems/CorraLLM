package toolchain

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeclaredCheckStageRunsFromTheDeclaredSuite is the project's declared
// check — `go vet ./...` — run from inside the declared suite.
//
// The check runs only at hand-off, so a session whose hand-off the stage
// refuses could read the refusal and had no trigger that ran vet on its own
// tree: the suite ran only `go test`, and the check-on-main ran only on main.
// The suite already shells out to the toolchain (the spinup and bench tests
// both `go build`), so the stage belongs here: one test, run by every suite
// run, that fails with vet's own diagnostics. A refused session then iterates
// with test.run instead of burning hand-offs.
//
// Both halves of the stage are asserted, because a check that cannot fail
// proves nothing:
//
//   - on a deliberately broken fixture the stage's diagnostics reach the test:
//     vet exits non-zero and its printf finding names the fixture's file and
//     the mismatched verb. If the stage went silent on broken code — vet
//     downgraded, the fixture not analyzed, the command mis-wired — this fails.
//   - on the real tree the stage reports nothing: exit 0 and empty output.
//
// A nested go that cannot run vet at all (no go on PATH, a module that will
// not load) fails this test loudly rather than passing vacuously: only an
// ExitError is treated as a result, and both subtests fail on anything else.
//
// It lives in this package as the suite's attestation of the Go toolchain's
// own check stage; the tree has no repository-self-check package, and the
// test needs no code from this one.
func TestDeclaredCheckStageRunsFromTheDeclaredSuite(t *testing.T) {
	t.Run("a broken fixture draws the stage's diagnostics", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "go.mod"), "module vetfixture\n\ngo 1.21\n")
		// The file compiles — Sprintf takes any — so only vet's printf
		// analyzer catches the %d verb against a string argument.
		writeFile(t, filepath.Join(dir, "bad.go"), `package vetfixture

import "fmt"

func SprintfWithWrongVerb() string {
	return fmt.Sprintf("%d", "not a number")
}
`)
		res := runVetStage(t, dir)
		if res.exit == 0 {
			t.Fatalf("the stage accepted the broken fixture (exit 0):\n%s", res.text)
		}
		if !strings.Contains(res.text, "Sprintf format") || !strings.Contains(res.text, "bad.go") {
			t.Fatalf("the stage failed on the fixture without printf diagnostics:\n%s", res.text)
		}
	})

	t.Run("the real tree draws nothing", func(t *testing.T) {
		res := runVetStage(t, moduleRoot(t))
		if res.exit != 0 || strings.TrimSpace(res.text) != "" {
			t.Fatalf("go vet ./... on the real tree must be silent; exit %d, output:\n%s", res.exit, res.text)
		}
	})
}

// vetResult is what one run of the stage produced: its exit status and its
// combined output.
type vetResult struct {
	exit int
	text string
}

// runVetStage runs the declared check's stage — `go vet ./...`, the exact
// command the project's check declares — in dir. A go that cannot run at all
// is a test failure, not a result: only an ExitError (vet found something, or
// go errored) comes back, and the caller reads exit and output.
func runVetStage(t *testing.T, dir string) vetResult {
	t.Helper()
	cmd := exec.Command("go", "vet", "./...")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("could not run the declared check's stage in %s: %v\n%s", dir, err, out)
	}
	return vetResult{exit: cmd.ProcessState.ExitCode(), text: string(out)}
}

// moduleRoot is the checkout's module root: the nearest ancestor of the test's
// working directory holding a go.mod. `go test` runs each package's tests in
// the package directory, so walking up is how the stage reaches the whole tree.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod above %s: the suite is running outside a module", dir)
		}
		dir = parent
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
