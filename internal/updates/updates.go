package updates

import (
	"context"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Checker coordinates out-of-band update detection across Mojang/PaperMC and SteamCMD sources.
// Full implementation lands in Phase 2.
type Checker struct {
	Adapters map[string]core.UpdateChecker
}

// Compile-time check that Checker satisfies core.UpdateChecker.
var _ core.UpdateChecker = (*Checker)(nil)

func (c *Checker) CheckUpdate(ctx context.Context, target core.UpdateTarget) (*core.UpdateStatus, error) {
	if adapter, ok := c.Adapters[target.GameID]; ok && adapter != nil {
		return adapter.CheckUpdate(ctx, target)
	}
	return nil, core.ErrNotImplemented
}
