package discord

import (
	"errors"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"
)

// Session abstracts *discordgo.Session for gateway lifecycle, slash command registration,
// interaction responses, channel messages, and event handler registration.
type Session interface {
	Open() error
	Close() error
	ApplicationCommandBulkOverwrite(appID string, guildID string, commands []*discordgo.ApplicationCommand, options ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error)
	InteractionRespond(interaction *discordgo.Interaction, resp *discordgo.InteractionResponse, options ...discordgo.RequestOption) error
	FollowupMessageCreate(interaction *discordgo.Interaction, wait bool, data *discordgo.WebhookParams, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageEditComplex(m *discordgo.MessageEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessagePin(channelID, messageID string, options ...discordgo.RequestOption) error
	ChannelMessages(channelID string, limit int, beforeID, afterID, aroundID string, options ...discordgo.RequestOption) ([]*discordgo.Message, error)
	AddHandler(handler interface{}) func()
}

// Compile-time check that *discordgo.Session satisfies Session.
var _ Session = (*discordgo.Session)(nil)

type appIDProvider interface {
	ApplicationID() string
}

type botUserIDProvider interface {
	BotUserID() string
}

type discordGoSession struct {
	*discordgo.Session
}

var (
	_ Session           = (*discordGoSession)(nil)
	_ appIDProvider     = (*discordGoSession)(nil)
	_ botUserIDProvider = (*discordGoSession)(nil)
)

// NewDiscordGoSession constructs a live Session backed by discordgo.
func NewDiscordGoSession(token string) (Session, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil, errors.New("discord bot token is required")
	}
	if !strings.HasPrefix(trimmed, "Bot ") && !strings.HasPrefix(trimmed, "Bearer ") {
		trimmed = "Bot " + trimmed
	}

	s, err := discordgo.New(trimmed)
	if err != nil {
		return nil, fmt.Errorf("create discordgo session: %w", err)
	}
	s.Identify.Intents = discordgo.IntentsGuilds
	return &discordGoSession{Session: s}, nil
}

func (d *discordGoSession) ApplicationID() string {
	return resolveDiscordGoAppID(d.Session)
}

func (d *discordGoSession) BotUserID() string {
	if d == nil || d.Session == nil || d.Session.State == nil {
		return ""
	}
	d.Session.State.RLock()
	defer d.Session.State.RUnlock()
	if d.Session.State.User != nil {
		return d.Session.State.User.ID
	}
	return ""
}

func (d *discordGoSession) ApplicationCommandBulkOverwrite(
	appID string,
	guildID string,
	commands []*discordgo.ApplicationCommand,
	options ...discordgo.RequestOption,
) ([]*discordgo.ApplicationCommand, error) {
	appID = strings.TrimSpace(appID)
	guildID = strings.TrimSpace(guildID)
	if appID == "" {
		appID = d.ApplicationID()
	}
	if appID == "" {
		if app, err := d.Session.Application("@me"); err == nil && app != nil {
			appID = app.ID
		}
	}
	return d.Session.ApplicationCommandBulkOverwrite(appID, guildID, commands, options...)
}

func resolveDiscordGoAppID(s *discordgo.Session) string {
	if s == nil || s.State == nil {
		return ""
	}
	s.State.RLock()
	defer s.State.RUnlock()
	if s.State.Application != nil && s.State.Application.ID != "" {
		return s.State.Application.ID
	}
	if s.State.User != nil && s.State.User.ID != "" {
		return s.State.User.ID
	}
	return ""
}
