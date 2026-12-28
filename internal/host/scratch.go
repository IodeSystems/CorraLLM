package host

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ScratchMarker is the file corrallm leaves in a scratch dir it owns. Only a
// dir that carries it, or is empty, is ever emptied: a scratch entry that
// names a dir corrallm did not make (a typo, a home dir, a models dir) is
// refused and left alone, whatever it holds.
const ScratchMarker = ".corrallm-scratch"

// Scratch dirs are what a backend writes and nothing should outlive: its
// TMPDIR, a disk cache only it reads. A backend killed mid-request leaves its
// temp files behind, and a model that stops being used leaves its cache
// behind for good; corrallm empties every one before the backend starts and
// again once it has exited, so neither can build up.

// PrepareScratch makes each dir exist, empty and marked as corrallm's, before
// a spawn. A dir corrallm does not own is reported to out and left as it is.
func PrepareScratch(dirs []string, out io.Writer) {
	for _, d := range dirs {
		if err := emptyScratch(d, true); err != nil {
			report(out, err)
		}
	}
}

// ClearScratch empties each dir corrallm owns after the backend has exited.
// The dir and its marker stay, so the next spawn knows it as corrallm's.
func ClearScratch(dirs []string, out io.Writer) {
	for _, d := range dirs {
		if err := emptyScratch(d, false); err != nil {
			report(out, err)
		}
	}
}

func report(out io.Writer, err error) {
	if out != nil {
		_, _ = fmt.Fprintf(out, "corrallm: scratch: %v\n", err)
	}
}

// CheckScratchPath refuses a path that is not one dir of its own: relative,
// the root, a home dir or anything above one. It is the validation a config
// gets; the marker is the check at the moment of deletion.
func CheckScratchPath(p string) error {
	p = expandHome(p)
	if !filepath.IsAbs(p) {
		return fmt.Errorf("%q is not an absolute path", p)
	}
	c := filepath.Clean(p)
	if c == "/" || strings.Count(c, "/") < 2 {
		return fmt.Errorf("%q is too near the root to be a backend's own dir", p)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if h := filepath.Clean(home); c == h || strings.HasPrefix(h+"/", c+"/") {
			return fmt.Errorf("%q is a home dir or above one", p)
		}
	}
	return nil
}

func emptyScratch(dir string, create bool) error {
	if err := CheckScratchPath(dir); err != nil {
		return err
	}
	dir = filepath.Clean(expandHome(dir))
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		if !create {
			return nil
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return mark(dir)
	}
	if err != nil {
		return err
	}
	owned := len(ents) == 0
	for _, e := range ents {
		if e.Name() == ScratchMarker {
			owned = true
		}
	}
	if !owned {
		return fmt.Errorf("%s holds %d entries and no %s: not corrallm's, left alone", dir, len(ents), ScratchMarker)
	}
	var firstErr error
	for _, e := range ents {
		if e.Name() == ScratchMarker {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := mark(dir); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func mark(dir string) error {
	f := filepath.Join(dir, ScratchMarker)
	if _, err := os.Stat(f); err == nil {
		return nil
	}
	return os.WriteFile(f, []byte("corrallm empties this dir before its backend starts and after it exits.\n"), 0o600)
}
