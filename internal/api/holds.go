package api

import (
	"context"

	"github.com/iodesystems/corrallm/internal/store"
	"github.com/iodesystems/corrallm/internal/toolchain"
)

// HoldStore adapts the store to the narrow interface the Watcher wants: whether
// a hold stands on a tool on a host. internal/toolchain does not import
// internal/store, so the translation happens here, the way BuildHistoryStore
// translates build history.
type HoldStore struct{ S *store.Store }

func (h HoldStore) ToolHoldStanding(ctx context.Context, tool, host string) (toolchain.ToolHold, bool, error) {
	d, standing, err := h.S.ToolHoldStanding(ctx, tool, host)
	if err != nil || !standing {
		return toolchain.ToolHold{}, standing, err
	}
	// The store sweeps expired rows itself, so a row it returns has not ended;
	// the watcher still judges ExpiresAt against its own clock.
	return toolchain.ToolHold{Holder: d.Holder, Reason: d.Reason, ExpiresAt: d.ExpiresAt}, true, nil
}