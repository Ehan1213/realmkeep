package discord

import (
	"context"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// BotConfig holds Discord integration settings persisted via Web UI (Phase 4).
type BotConfig struct {
	Enabled             bool
	Token               string
	GuildID             string
	StatusChannelID     string
	AdminAlertChannelID string
	PlayerRoleID        string
	AdminRoleID         string
}

// Bot wraps the embedded discordgo session and implements core.Notifier for @Admin alerts.
// Full implementation lands in Phase 4.
type Bot struct {
	cfg BotConfig
}

// Compile-time check that Bot satisfies core.Notifier.
var _ core.Notifier = (*Bot)(nil)

// NewBot constructs an embedded Discord bot adapter.
func NewBot(cfg BotConfig) *Bot {
	return &Bot{cfg: cfg}
}

func (b *Bot) Name() string {
	return "discord"
}

func (b *Bot) Send(_ context.Context, _ core.NotificationEvent) error {
	if !b.cfg.Enabled {
		return nil
	}
	return core.ErrNotImplemented
}
