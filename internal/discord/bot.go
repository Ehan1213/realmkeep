package discord

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/bwmarrin/discordgo"
)

const defaultStatusRefreshInterval = 30 * time.Second

// BotConfig holds Discord integration settings persisted via Web UI.
type BotConfig struct {
	Enabled             bool   `json:"enabled"`
	Token               string `json:"token"`
	GuildID             string `json:"guild_id"`
	StatusChannelID     string `json:"status_channel_id"`
	AdminAlertChannelID string `json:"admin_alert_channel_id"`
	PlayerRoleID        string `json:"player_role_id"`
	AdminRoleID         string `json:"admin_role_id"`
}

// Bot wraps the embedded Discord session, serves slash commands and button interactions,
// maintains the pinned live status embed, and implements core.Notifier for @Admin alerts.
type Bot struct {
	mu              sync.Mutex
	statusMu        sync.Mutex
	cfg             BotConfig
	svc             *core.Service
	sess            Session
	started         bool
	statusMsgID     string
	refreshInterval time.Duration
	removeHandler   func()
	runCtx          context.Context
	cancel          context.CancelFunc
	loopDone        chan struct{}
}

// Compile-time check that Bot satisfies core.Notifier.
var _ core.Notifier = (*Bot)(nil)

// NewBot constructs an embedded Discord bot adapter with no active session yet.
func NewBot(cfg BotConfig) *Bot {
	return &Bot{
		cfg:             cfg,
		refreshInterval: defaultStatusRefreshInterval,
	}
}

// NewBotWithSession constructs an embedded Discord bot wired to a core.Service and Session.
func NewBotWithSession(cfg BotConfig, svc *core.Service, sess Session) *Bot {
	return &Bot{
		cfg:             cfg,
		svc:             svc,
		sess:            sess,
		refreshInterval: defaultStatusRefreshInterval,
	}
}

// SetService injects or updates the core.Service used by command handlers and status rendering.
func (b *Bot) SetService(svc *core.Service) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.svc = svc
}

// SetRefreshInterval overrides how often Start refreshes the pinned live status embed.
func (b *Bot) SetRefreshInterval(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if d > 0 {
		b.refreshInterval = d
	}
}

func (b *Bot) Name() string {
	return "discord"
}

// Start opens the Discord gateway session, registers all 8 slash commands,
// publishes/updates and pins the live status embed, and runs the periodic refresh loop.
func (b *Bot) Start(ctx context.Context) error {
	b.mu.Lock()
	if !b.cfg.Enabled {
		b.mu.Unlock()
		return nil
	}
	if b.started {
		b.mu.Unlock()
		return nil
	}

	sess := b.sess
	if sess == nil {
		created, err := NewDiscordGoSession(b.cfg.Token)
		if err != nil {
			b.mu.Unlock()
			return err
		}
		sess = created
		b.sess = created
	}

	removeFn := sess.AddHandler(func(_ *discordgo.Session, ic *discordgo.InteractionCreate) {
		b.HandleInteraction(ic)
	})

	if err := sess.Open(); err != nil {
		if removeFn != nil {
			removeFn()
		}
		b.mu.Unlock()
		return fmt.Errorf("open discord session: %w", err)
	}

	appID := resolveSessionAppID(sess)
	if _, err := sess.ApplicationCommandBulkOverwrite(appID, b.cfg.GuildID, SlashCommands()); err != nil {
		if removeFn != nil {
			removeFn()
		}
		_ = sess.Close()
		b.mu.Unlock()
		return fmt.Errorf("register discord slash commands: %w", err)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)

	b.started = true
	b.removeHandler = removeFn
	b.runCtx = runCtx
	b.cancel = cancel
	b.loopDone = nil
	interval := b.refreshInterval
	if interval <= 0 {
		interval = defaultStatusRefreshInterval
	}
	b.mu.Unlock()

	if err := b.RefreshStatus(runCtx); err != nil {
		_ = b.Stop()
		return fmt.Errorf("publish live status embed: %w", err)
	}

	b.mu.Lock()
	if !b.started || b.cancel == nil {
		b.mu.Unlock()
		return nil
	}
	loopDone := make(chan struct{})
	b.loopDone = loopDone
	b.mu.Unlock()

	go b.refreshLoop(runCtx, interval, loopDone)
	return nil
}

// Stop cancels background status refreshes, unregisters handlers, and closes the session.
func (b *Bot) Stop() error {
	b.mu.Lock()
	cancel := b.cancel
	loopDone := b.loopDone
	removeFn := b.removeHandler
	sess := b.sess

	b.cancel = nil
	b.loopDone = nil
	b.removeHandler = nil
	b.runCtx = nil
	b.started = false
	b.sess = nil
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if loopDone != nil {
		<-loopDone
	}
	if removeFn != nil {
		removeFn()
	}
	if sess != nil {
		return sess.Close()
	}
	return nil
}

// Send delivers a NotificationEvent (rollback_alert, disk_warning, update_available, etc.)
// to AdminAlertChannelID pinging AdminRoleID.
func (b *Bot) Send(_ context.Context, event core.NotificationEvent) error {
	b.mu.Lock()
	cfg := b.cfg
	sess := b.sess
	b.mu.Unlock()

	if !cfg.Enabled {
		return nil
	}
	if sess == nil {
		return errors.New("discord session is not active")
	}
	if strings.TrimSpace(cfg.AdminAlertChannelID) == "" {
		return errors.New("discord admin_alert_channel_id is not configured")
	}

	msg := buildNotificationMessage(cfg, event)
	if _, err := sess.ChannelMessageSendComplex(cfg.AdminAlertChannelID, msg); err != nil {
		return fmt.Errorf("send discord notification: %w", err)
	}
	return nil
}

// RefreshStatus publishes or updates the pinned live status embed in StatusChannelID.
func (b *Bot) RefreshStatus(ctx context.Context) error {
	b.mu.Lock()
	cfg := b.cfg
	sess := b.sess
	svc := b.svc
	b.mu.Unlock()

	if !cfg.Enabled || sess == nil || strings.TrimSpace(cfg.StatusChannelID) == "" {
		return nil
	}

	b.statusMu.Lock()
	defer b.statusMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}

	embed, components := b.buildStatusPayload(ctx, svc)

	b.mu.Lock()
	msgID := b.statusMsgID
	b.mu.Unlock()

	if msgID == "" {
		existing, err := b.findExistingStatusMessage(sess, cfg.StatusChannelID)
		if err == nil && existing != nil {
			msgID = existing.ID
			b.mu.Lock()
			b.statusMsgID = msgID
			b.mu.Unlock()
			if !existing.Pinned {
				_ = sess.ChannelMessagePin(cfg.StatusChannelID, msgID)
			}
		}
	}

	if msgID != "" {
		embeds := []*discordgo.MessageEmbed{embed}
		edit := &discordgo.MessageEdit{
			Channel:    cfg.StatusChannelID,
			ID:         msgID,
			Embeds:     &embeds,
			Components: &components,
		}
		if _, err := sess.ChannelMessageEditComplex(edit); err == nil {
			return nil
		}
		// Message may have been deleted; recreate and pin below.
		b.mu.Lock()
		b.statusMsgID = ""
		b.mu.Unlock()
	}

	sent, err := sess.ChannelMessageSendComplex(cfg.StatusChannelID, &discordgo.MessageSend{
		Embeds:     []*discordgo.MessageEmbed{embed},
		Components: components,
	})
	if err != nil {
		return err
	}
	if sent != nil && sent.ID != "" {
		b.mu.Lock()
		b.statusMsgID = sent.ID
		b.mu.Unlock()
		if err := sess.ChannelMessagePin(cfg.StatusChannelID, sent.ID); err != nil && !isDiscordMissingPermissions(err) {
			return fmt.Errorf("pin status message %s: %w", sent.ID, err)
		}
	}
	return nil
}

func isDiscordMissingPermissions(err error) bool {
	if err == nil {
		return false
	}
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Message != nil && restErr.Message.Code == discordgo.ErrCodeMissingPermissions {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "missing permissions") || strings.Contains(msg, "50013")
}

func (b *Bot) refreshLoop(ctx context.Context, interval time.Duration, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = b.RefreshStatus(ctx)
		}
	}
}

func (b *Bot) findExistingStatusMessage(sess Session, channelID string) (*discordgo.Message, error) {
	msgs, err := sess.ChannelMessages(channelID, 25, "", "", "")
	if err != nil {
		return nil, err
	}
	botUserID := resolveSessionBotUserID(sess)
	for _, m := range msgs {
		if m == nil {
			continue
		}
		if botUserID != "" && m.Author != nil && m.Author.ID != botUserID {
			continue
		}
		for _, emb := range m.Embeds {
			if emb != nil && emb.Footer != nil && emb.Footer.Text == statusEmbedFooter {
				return m, nil
			}
		}
	}
	return nil, nil
}

func (b *Bot) snapshotDeps() (BotConfig, *core.Service, Session, context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx := b.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return b.cfg, b.svc, b.sess, ctx
}

func resolveSessionAppID(sess Session) string {
	if p, ok := sess.(appIDProvider); ok {
		if id := p.ApplicationID(); id != "" {
			return id
		}
	}
	if s, ok := sess.(*discordgo.Session); ok {
		if id := resolveDiscordGoAppID(s); id != "" {
			return id
		}
	}
	return ""
}

func resolveSessionBotUserID(sess Session) string {
	if p, ok := sess.(botUserIDProvider); ok {
		if id := p.BotUserID(); id != "" {
			return id
		}
	}
	if s, ok := sess.(*discordgo.Session); ok && s.State != nil {
		s.State.RLock()
		defer s.State.RUnlock()
		if s.State.User != nil {
			return s.State.User.ID
		}
	}
	return ""
}
