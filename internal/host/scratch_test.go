package host

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// A scratch dir is made and marked before the spawn, and what the last
// backend left in it (a killed one's temp files) is gone.
func TestPrepareMakesMarksAndEmpties(t *testing.T) {
	d := filepath.Join(t.TempDir(), "a", "tmp")
	PrepareScratch([]string{d}, nil)
	if !exists(filepath.Join(d, ScratchMarker)) {
		t.Fatal("no marker")
	}
	write(t, filepath.Join(d, "basalt-vision-x", "req.sve"))
	PrepareScratch([]string{d}, nil)
	if exists(filepath.Join(d, "basalt-vision-x")) || !exists(filepath.Join(d, ScratchMarker)) {
		t.Fatal("not emptied, or the marker went too")
	}
}

// A dir corrallm did not make is never emptied, whatever it holds.
func TestADirWithoutTheMarkerIsLeftAlone(t *testing.T) {
	d := filepath.Join(t.TempDir(), "models", "glimmer")
	write(t, filepath.Join(d, "weights.gguf"))
	var out bytes.Buffer
	PrepareScratch([]string{d}, &out)
	ClearScratch([]string{d}, &out)
	if !exists(filepath.Join(d, "weights.gguf")) {
		t.Fatal("deleted a dir corrallm does not own")
	}
	if !strings.Contains(out.String(), "left alone") {
		t.Fatalf("not reported: %q", out.String())
	}
}

func TestClearDoesNotMakeAMissingDir(t *testing.T) {
	d := filepath.Join(t.TempDir(), "x", "never")
	ClearScratch([]string{d}, nil)
	if exists(d) {
		t.Fatal("clear made the dir")
	}
}

func TestCheckScratchPathRefusesBroadPaths(t *testing.T) {
	home, _ := os.UserHomeDir()
	for _, p := range []string{"", "rel/dir", "/", "/tmp", "~", "~/", home, filepath.Dir(home)} {
		if CheckScratchPath(p) == nil {
			t.Errorf("%q accepted", p)
		}
	}
	for _, p := range []string{"/dev/shm/corrallm-glimmer", "~/models-nvme/glimmer/conv-cache"} {
		if err := CheckScratchPath(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
}

// A spawned backend's scratch is emptied before Done, so a respawn that waits
// for Done gets a clean dir that is not emptied under it.
func TestLocalEmptiesScratchBeforeDone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh")
	}
	d := filepath.Join(t.TempDir(), "b", "tmp")
	old := CheckPortFree
	CheckPortFree = false
	t.Cleanup(func() { CheckPortFree = old })
	h, err := NewLocal("t").Start(Spec{Name: "t", Cmd: "echo hi > " + filepath.Join(d, "left"), Out: &bytes.Buffer{}, Scratch: []string{d}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("did not exit")
	}
	if exists(filepath.Join(d, "left")) {
		t.Fatal("the backend's file outlived it")
	}
	if !exists(filepath.Join(d, ScratchMarker)) {
		t.Fatal("the marker should stay")
	}
}
