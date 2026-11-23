package slotcache

import (
	"context"
	"strings"
	"testing"
)

// Vacate (zero data retention) saves the outgoing conversation and leaves the
// slot recorded as holding nothing, so the ZDR conversation that takes the slot
// is never saved by the next Swap.
func TestVacateNeverSavesTheZDRConversation(t *testing.T) {
	m := &Manager{Store: &Store{Dir: t.TempDir()}}
	f := &fakeBackend{}
	c := f.server(t)
	ctx := context.Background()

	m.Swap(ctx, c, "b1", "ns", "conv-a") // conv-a resident, nothing saved
	if what := m.Vacate(ctx, c, "b1", "ns"); what == "" {
		t.Fatal("conv-a was resident and should have been saved")
	}
	if len(f.calls) != 1 || !strings.HasSuffix(f.calls[0], "-conv-a.bin") || !strings.HasPrefix(f.calls[0], "save:") {
		t.Fatalf("calls = %v, want one save of conv-a", f.calls)
	}
	// The ZDR conversation ran in the slot. Another ZDR request saves nothing,
	// and the next ordinary conversation saves nothing either.
	if what := m.Vacate(ctx, c, "b1", "ns"); what != "" {
		t.Errorf("second vacate did %q", what)
	}
	m.Swap(ctx, c, "b1", "ns", "conv-b")
	for _, call := range f.calls[1:] {
		if strings.HasPrefix(call, "save:") {
			t.Errorf("the slot holding the zdr conversation was saved: %v", f.calls)
		}
	}
}
