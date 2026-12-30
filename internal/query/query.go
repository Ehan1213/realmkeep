package query

import (
	"context"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Router dispatches player-count queries to the appropriate game adapter
// (Minecraft SLP/RCON, Palworld REST, Dragonwilds log parser) in Phase 2.
type Router struct {
	Adapters map[string]core.QueryClient
}

// Compile-time check that Router satisfies core.QueryClient.
var _ core.QueryClient = (*Router)(nil)

func (r *Router) QueryPlayers(ctx context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	if adapter, ok := r.Adapters[target.GameID]; ok && adapter != nil {
		return adapter.QueryPlayers(ctx, target)
	}
	return nil, core.ErrNotImplemented
}
