package query

import (
	"context"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Router dispatches player-count queries to the appropriate game adapter
// (Minecraft SLP/RCON, Palworld REST, Dragonwilds log parser) and exposes
// log ingestion and manual override controls for log-tracked games.
type Router struct {
	Adapters   map[string]core.QueryClient
	LogTracker *DragonwildsLogTracker
}

// Compile-time checks that Router satisfies QueryClient, LogIngestor, ManualPlayerOverride, and PlayerTrackerResetter.
var (
	_ core.QueryClient           = (*Router)(nil)
	_ core.LogIngestor           = (*Router)(nil)
	_ core.ManualPlayerOverride  = (*Router)(nil)
	_ core.PlayerTrackerResetter = (*Router)(nil)
)

// NewRouter constructs a Router pre-wired with adapters for all catalog games.
func NewRouter() *Router {
	tracker := NewDragonwildsLogTracker()
	palworld := &PalworldClient{}
	return &Router{
		LogTracker: tracker,
		Adapters: map[string]core.QueryClient{
			"minecraft":   &MinecraftClient{},
			"palworld":    palworld,
			"dummy":       palworld,
			"dragonwilds": tracker,
		},
	}
}

// QueryPlayers delegates the query to the adapter matching target.GameID.
func (r *Router) QueryPlayers(ctx context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	if r == nil {
		return nil, core.ErrNotImplemented
	}
	if adapter, ok := r.Adapters[target.GameID]; ok && adapter != nil {
		return adapter.QueryPlayers(ctx, target)
	}
	return nil, core.ErrNotImplemented
}

// IngestLine forwards a stdout log line to the Dragonwilds log tracker.
func (r *Router) IngestLine(instanceID, line string) {
	if r == nil {
		return
	}
	if r.LogTracker != nil {
		r.LogTracker.IngestLine(instanceID, line)
		return
	}
	if ing, ok := r.Adapters["dragonwilds"].(core.LogIngestor); ok && ing != nil {
		ing.IngestLine(instanceID, line)
	}
}

// SetManualCount sets a manual player count override for an instance.
func (r *Router) SetManualCount(instanceID string, count int) {
	if r == nil {
		return
	}
	if r.LogTracker != nil {
		r.LogTracker.SetManualCount(instanceID, count)
		return
	}
	if ov, ok := r.Adapters["dragonwilds"].(core.ManualPlayerOverride); ok && ov != nil {
		ov.SetManualCount(instanceID, count)
	}
}

// ClearManualCount removes any manual player count override for an instance.
func (r *Router) ClearManualCount(instanceID string) {
	if r == nil {
		return
	}
	if r.LogTracker != nil {
		r.LogTracker.ClearManualCount(instanceID)
		return
	}
	if ov, ok := r.Adapters["dragonwilds"].(core.ManualPlayerOverride); ok && ov != nil {
		ov.ClearManualCount(instanceID)
	}
}

// Reset clears tracked log-parser player state for an instance.
func (r *Router) Reset(instanceID string) {
	if r == nil {
		return
	}
	if r.LogTracker != nil {
		r.LogTracker.Reset(instanceID)
		return
	}
	if rs, ok := r.Adapters["dragonwilds"].(core.PlayerTrackerResetter); ok && rs != nil {
		rs.Reset(instanceID)
	}
}
