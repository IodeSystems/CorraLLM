package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iodesystems/corrallm/internal/host"
)

type exitingHandle struct{ done chan struct{} }

func (h exitingHandle) ID() string                      { return "pgid:1" }
func (h exitingHandle) Done() <-chan struct{}           { return h.done }
func (h exitingHandle) Err() error                      { return nil }
func (h exitingHandle) Signal(host.Sig) error           { return nil }
func (h exitingHandle) Alive() bool                     { return false }
func (h exitingHandle) MemoryMiB() (int, error)         { return 0, nil }
func (h exitingHandle) MemoryOnMiB(string) (int, error) { return 0, nil }

// An adopted backend's scratch is emptied when it exits, before its Done.
func TestAdoptedBackendScratchIsEmptiedBeforeDone(t *testing.T) {
	d := filepath.Join(t.TempDir(), "x", "tmp")
	host.PrepareScratch([]string{d}, nil)
	left := filepath.Join(d, "left")
	if err := os.WriteFile(left, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	inner := exitingHandle{done: make(chan struct{})}
	h := withScratchCleared(inner, []string{d}, nil)
	close(inner.done)
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done never closed")
	}
	if _, err := os.Stat(left); err == nil {
		t.Fatal("scratch not emptied before Done")
	}
}
