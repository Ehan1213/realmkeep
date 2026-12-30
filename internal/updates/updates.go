package updates

import (
	"context"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Checker coordinates out-of-band update detection across Mojang/PaperMC/Fabric
// and SteamCMD/ACF sources without restarting running servers.
type Checker struct {
	Adapters map[string]core.UpdateChecker
}

// Compile-time check that Checker satisfies core.UpdateChecker.
var _ core.UpdateChecker = (*Checker)(nil)

// NewChecker constructs a Checker pre-wired with adapters for all catalog games.
func NewChecker() *Checker {
	steam := &SteamACFChecker{}
	return &Checker{
		Adapters: map[string]core.UpdateChecker{
			"minecraft":   &MinecraftChecker{},
			"palworld":    steam,
			"dragonwilds": steam,
			"dummy":       steam,
		},
	}
}

// CheckUpdate routes update detection to the adapter matching target.GameID.
func (c *Checker) CheckUpdate(ctx context.Context, target core.UpdateTarget) (*core.UpdateStatus, error) {
	if c == nil {
		return nil, core.ErrNotImplemented
	}
	if adapter, ok := c.Adapters[target.GameID]; ok && adapter != nil {
		return adapter.CheckUpdate(ctx, target)
	}
	return nil, core.ErrNotImplemented
}
