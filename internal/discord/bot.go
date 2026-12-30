package discord

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

func normalizeBotConfig(cfg BotConfig) BotConfig {
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.GuildID = strings.TrimSpace(cfg.GuildID)
	cfg.StatusChannelID = strings.TrimSpace(cfg.StatusChannelID)
	cfg.AdminAlertChannelID = strings.TrimSpace(cfg.AdminAlertChannelID)
	cfg.PlayerRoleID = strings.TrimSpace(cfg.PlayerRoleID)
	cfg.AdminRoleID = strings.TrimSpace(cfg.AdminRoleID)
	return cfg
}

// Bot wraps the embedded Discord session, serves slash commands and button interactions,
// maintains the pinned live status embed, and implements core.Notifier for @Admin alerts.
type Bot struct {
	mu              sync.Mutex
	statusMu        sync.Mutex
	cfg             BotConfig
	svc             *core.Service
	sess            Session
	trace           core.TraceSink
	starting        bool
	started         bool
	connected       atomic.Bool
	statusMsgID     string
	statusPinned    bool
	refreshInterval time.Duration
	removeHandlers  []func()
	runCtx          context.Context
	cancel          context.CancelFunc
	loopDone        chan struct{}
}

// Compile-time check that Bot satisfies core.Notifier.
var _ core.Notifier = (*Bot)(nil)

// NewBot constructs an embedded Discord bot adapter with no active session yet.
func NewBot(cfg BotConfig) *Bot {
	return &Bot{
		cfg:             normalizeBotConfig(cfg),
		refreshInterval: defaultStatusRefreshInterval,
	}
}

// NewBotWithSession constructs an embedded Discord bot wired to a core.Service and Session.
func NewBotWithSession(cfg BotConfig, svc *core.Service, sess Session) *Bot {
	return &Bot{
		cfg:             normalizeBotConfig(cfg),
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

// SetTraceSink sets a dedicated structured trace sink for the Discord bot.
// When unset (nil), the bot automatically falls back to svc.TraceStore() if configured.
func (b *Bot) SetTraceSink(sink core.TraceSink) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trace = sink
}

// SetRefreshInterval overrides how often Start refreshes the pinned live status embed.
func (b *Bot) SetRefreshInterval(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if d > 0 {
		b.refreshInterval = d
	}
}

// Started reports whether the bot has completed startup and is currently running.
func (b *Bot) Started() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.started
}

// Connected reports whether the Discord gateway connection is currently active.
func (b *Bot) Connected() bool {
	return b.connected.Load()
}

func (b *Bot) Name() string {
	return "discord"
}

func (b *Bot) activeTraceSink() core.TraceSink {
	b.mu.Lock()
	sink := b.trace
	svc := b.svc
	b.mu.Unlock()

	if sink != nil {
		return sink
	}
	if svc != nil {
		if ts := svc.TraceStore(); ts != nil {
			return ts
		}
	}
	return nil
}

func (b *Bot) emitTrace(ev core.TraceEvent) {
	sink := b.activeTraceSink()
	if sink == nil {
		return
	}
	if strings.TrimSpace(ev.Source) == "" {
		ev.Source = "discord"
	}
	sink.Record(ev)
}

// Start opens the Discord gateway session, registers all 8 slash commands,
// publishes/updates and pins the live status embed, and runs the periodic refresh loop.
func (b *Bot) Start(ctx context.Context) error {
	b.mu.Lock()
	if !b.cfg.Enabled {
		b.mu.Unlock()
		return nil
	}
	if b.started || b.starting {
		b.mu.Unlock()
		return nil
	}
	b.starting = true
	cfg := b.cfg
	sess := b.sess
	interval := b.refreshInterval
	b.mu.Unlock()

	b.emitTrace(core.TraceEvent{
		Event:   "gateway.starting",
		Level:   core.TraceLevelInfo,
		Status:  "starting",
		Message: "Starting Discord gateway bot",
		Fields: map[string]string{
			"guild_id":               cfg.GuildID,
			"status_channel_id":      cfg.StatusChannelID,
			"admin_alert_channel_id": cfg.AdminAlertChannelID,
			"has_player_role":        strconv.FormatBool(cfg.PlayerRoleID != ""),
			"has_admin_role":         strconv.FormatBool(cfg.AdminRoleID != ""),
		},
	})

	createdSession := false
	if sess == nil {
		created, err := NewDiscordGoSession(cfg.Token)
		if err != nil {
			b.mu.Lock()
			b.starting = false
			b.mu.Unlock()
			b.emitTrace(core.TraceEvent{
				Event:   "gateway.opened",
				Level:   core.TraceLevelError,
				Status:  "error",
				Message: "Failed to create Discord session",
				Error:   err.Error(),
			})
			return err
		}
		sess = created
		createdSession = true
		b.mu.Lock()
		b.sess = created
		b.mu.Unlock()
	}

	removeFns := b.registerGatewayHandlers(sess)

	cleanupStart := func(closeSess bool) {
		for _, fn := range removeFns {
			if fn != nil {
				fn()
			}
		}
		if closeSess && sess != nil {
			_ = sess.Close()
		}
		b.connected.Store(false)
		b.mu.Lock()
		b.starting = false
		if createdSession && b.sess == sess {
			b.sess = nil
		}
		b.mu.Unlock()
	}

	openStart := time.Now()
	if err := sess.Open(); err != nil {
		b.emitTrace(core.TraceEvent{
			Event:      "gateway.opened",
			Level:      core.TraceLevelError,
			DurationMs: time.Since(openStart).Milliseconds(),
			Status:     "error",
			Message:    "Failed to open Discord gateway session",
			Error:      err.Error(),
			Fields: map[string]string{
				"guild_id": cfg.GuildID,
			},
		})
		cleanupStart(false)
		return fmt.Errorf("open discord session: %w", err)
	}
	b.connected.Store(true)
	b.emitTrace(core.TraceEvent{
		Event:      "gateway.opened",
		Level:      core.TraceLevelInfo,
		DurationMs: time.Since(openStart).Milliseconds(),
		Status:     "ok",
		Message:    "Opened Discord gateway session",
		Fields: map[string]string{
			"guild_id": cfg.GuildID,
		},
	})

	cmdStart := time.Now()
	appID := resolveSessionAppID(sess)
	cmds := SlashCommands()
	if _, err := sess.ApplicationCommandBulkOverwrite(appID, cfg.GuildID, cmds); err != nil {
		b.emitTrace(core.TraceEvent{
			Event:      "commands.registered",
			Level:      core.TraceLevelError,
			DurationMs: time.Since(cmdStart).Milliseconds(),
			Status:     "error",
			Message:    "Failed to register Discord slash commands",
			Error:      err.Error(),
			Fields: map[string]string{
				"guild_id": cfg.GuildID,
				"app_id":   appID,
				"count":    strconv.Itoa(len(cmds)),
			},
		})
		cleanupStart(true)
		return fmt.Errorf("register discord slash commands: %w", err)
	}
	b.emitTrace(core.TraceEvent{
		Event:      "commands.registered",
		Level:      core.TraceLevelInfo,
		DurationMs: time.Since(cmdStart).Milliseconds(),
		Status:     "ok",
		Message:    fmt.Sprintf("Registered %d Discord slash commands", len(cmds)),
		Fields: map[string]string{
			"guild_id": cfg.GuildID,
			"app_id":   appID,
			"count":    strconv.Itoa(len(cmds)),
		},
	})

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	if interval <= 0 {
		interval = defaultStatusRefreshInterval
	}

	b.mu.Lock()
	b.starting = false
	b.started = true
	b.removeHandlers = removeFns
	b.runCtx = runCtx
	b.cancel = cancel
	b.loopDone = nil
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

func (b *Bot) registerGatewayHandlers(sess Session) []func() {
	var removeFns []func()
	add := func(h interface{}) {
		if fn := sess.AddHandler(h); fn != nil {
			removeFns = append(removeFns, fn)
		}
	}

	add(func(_ *discordgo.Session, ic *discordgo.InteractionCreate) {
		b.HandleInteraction(ic)
	})
	add(func(_ *discordgo.Session, r *discordgo.Ready) {
		b.connected.Store(true)
		fields := map[string]string{}
		if r != nil {
			if r.SessionID != "" {
				fields["session_id"] = r.SessionID
			}
			fields["guild_count"] = strconv.Itoa(len(r.Guilds))
			if r.User != nil {
				if r.User.ID != "" {
					fields["bot_user_id"] = r.User.ID
				}
				if r.User.Username != "" {
					fields["bot_username"] = r.User.Username
				}
			}
		}
		b.emitTrace(core.TraceEvent{
			Event:   "gateway.ready",
			Level:   core.TraceLevelInfo,
			Status:  "ready",
			Message: "Discord gateway READY received",
			Fields:  fields,
		})
	})
	add(func(_ *discordgo.Session, _ *discordgo.Connect) {
		b.connected.Store(true)
		b.emitTrace(core.TraceEvent{
			Event:   "gateway.connect",
			Level:   core.TraceLevelInfo,
			Status:  "connected",
			Message: "Discord gateway connected",
		})
	})
	add(func(_ *discordgo.Session, _ *discordgo.Disconnect) {
		b.connected.Store(false)
		b.emitTrace(core.TraceEvent{
			Event:   "gateway.disconnect",
			Level:   core.TraceLevelWarn,
			Status:  "disconnected",
			Message: "Discord gateway disconnected",
		})
	})
	add(func(_ *discordgo.Session, _ *discordgo.Resumed) {
		b.connected.Store(true)
		b.emitTrace(core.TraceEvent{
			Event:   "gateway.resumed",
			Level:   core.TraceLevelInfo,
			Status:  "resumed",
			Message: "Discord gateway session resumed",
		})
	})

	return removeFns
}

// Stop cancels background status refreshes, unregisters handlers, and closes the session.
func (b *Bot) Stop() error {
	b.mu.Lock()
	cancel := b.cancel
	loopDone := b.loopDone
	removeFns := b.removeHandlers
	sess := b.sess

	b.cancel = nil
	b.loopDone = nil
	b.removeHandlers = nil
	b.runCtx = nil
	b.starting = false
	b.started = false
	b.sess = nil
	b.mu.Unlock()

	b.connected.Store(false)

	if cancel != nil {
		cancel()
	}
	if loopDone != nil {
		<-loopDone
	}
	for _, fn := range removeFns {
		if fn != nil {
			fn()
		}
	}
	if sess != nil {
		closeStart := time.Now()
		err := sess.Close()
		ev := core.TraceEvent{
			Event:      "gateway.closed",
			Level:      core.TraceLevelInfo,
			DurationMs: time.Since(closeStart).Milliseconds(),
			Status:     "closed",
			Message:    "Closed Discord gateway session",
		}
		if err != nil {
			ev.Level = core.TraceLevelError
			ev.Status = "error"
			ev.Error = err.Error()
			ev.Message = "Error closing Discord gateway session"
		}
		b.emitTrace(ev)
		return err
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
	start := time.Now()
	channelID := strings.TrimSpace(cfg.AdminAlertChannelID)
	emitSend := func(level core.TraceLevel, status string, err error) {
		ev := core.TraceEvent{
			Event:      "notifier.send",
			Level:      level,
			HostID:     event.HostID,
			InstanceID: event.InstanceID,
			DurationMs: time.Since(start).Milliseconds(),
			Status:     status,
			Message:    fmt.Sprintf("Discord notification %s (%s)", event.Type, status),
			Fields: map[string]string{
				"event_type": event.Type,
				"channel_id": channelID,
				"severity":   string(event.Severity),
			},
		}
		if err != nil {
			ev.Error = err.Error()
		}
		b.emitTrace(ev)
	}

	if sess == nil {
		err := errors.New("discord session is not active")
		emitSend(core.TraceLevelError, "error", err)
		return err
	}
	if channelID == "" {
		err := errors.New("discord admin_alert_channel_id is not configured")
		emitSend(core.TraceLevelError, "error", err)
		return err
	}

	msg := buildNotificationMessage(cfg, event)
	if _, err := sess.ChannelMessageSendComplex(channelID, msg); err != nil {
		wrapped := fmt.Errorf("send discord notification: %w", err)
		emitSend(core.TraceLevelError, "error", wrapped)
		return wrapped
	}
	emitSend(core.TraceLevelInfo, "ok", nil)
	return nil
}

// RefreshStatus publishes or updates the pinned live status embed in StatusChannelID.
func (b *Bot) RefreshStatus(ctx context.Context) error {
	b.mu.Lock()
	cfg := b.cfg
	sess := b.sess
	svc := b.svc
	b.mu.Unlock()

	channelID := strings.TrimSpace(cfg.StatusChannelID)
	if !cfg.Enabled || sess == nil || channelID == "" {
		return nil
	}

	b.statusMu.Lock()
	defer b.statusMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}

	start := time.Now()
	b.mu.Lock()
	msgID := b.statusMsgID
	pinned := b.statusPinned
	b.mu.Unlock()

	b.emitTrace(core.TraceEvent{
		Event:   "status.refresh.start",
		Level:   core.TraceLevelDebug,
		Status:  "running",
		Message: "Refreshing live status embed",
		Fields: map[string]string{
			"channel_id":    channelID,
			"cached_msg_id": msgID,
		},
	})

	embed, components := b.buildStatusPayload(ctx, svc)

	if msgID == "" {
		existing, err := b.findExistingStatusMessage(sess, channelID)
		if err == nil && existing != nil {
			msgID = existing.ID
			pinned = existing.Pinned
			if !existing.Pinned {
				if pinErr := sess.ChannelMessagePin(channelID, msgID); pinErr == nil {
					pinned = true
				}
			}
			b.mu.Lock()
			b.statusMsgID = msgID
			b.statusPinned = pinned
			b.mu.Unlock()
		}
	}

	if msgID != "" {
		embeds := []*discordgo.MessageEmbed{embed}
		edit := &discordgo.MessageEdit{
			Channel:    channelID,
			ID:         msgID,
			Embeds:     &embeds,
			Components: &components,
		}
		if _, err := sess.ChannelMessageEditComplex(edit); err == nil {
			b.emitTrace(core.TraceEvent{
				Event:      "status.refresh.done",
				Level:      core.TraceLevelDebug,
				DurationMs: time.Since(start).Milliseconds(),
				Status:     "ok",
				Message:    "Updated existing status embed",
				Fields: map[string]string{
					"channel_id": channelID,
					"msg_id":     msgID,
					"reused":     "true",
					"pinned":     strconv.FormatBool(pinned),
				},
			})
			return nil
		}
		// Message may have been deleted; recreate and pin below.
		b.mu.Lock()
		b.statusMsgID = ""
		b.statusPinned = false
		b.mu.Unlock()
	}

	sent, err := sess.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Embeds:     []*discordgo.MessageEmbed{embed},
		Components: components,
	})
	if err != nil {
		b.emitTrace(core.TraceEvent{
			Event:      "status.refresh.done",
			Level:      core.TraceLevelError,
			DurationMs: time.Since(start).Milliseconds(),
			Status:     "error",
			Message:    "Failed to send status embed",
			Error:      err.Error(),
			Fields: map[string]string{
				"channel_id": channelID,
				"msg_id":     "",
				"reused":     "false",
				"pinned":     "false",
			},
		})
		return err
	}

	newMsgID := ""
	newPinned := false
	var pinWarnErr error
	if sent != nil && sent.ID != "" {
		newMsgID = sent.ID
		if pinErr := sess.ChannelMessagePin(channelID, sent.ID); pinErr != nil {
			if !isDiscordMissingPermissions(pinErr) {
				b.mu.Lock()
				b.statusMsgID = newMsgID
				b.statusPinned = false
				b.mu.Unlock()
				wrapped := fmt.Errorf("pin status message %s: %w", sent.ID, pinErr)
				b.emitTrace(core.TraceEvent{
					Event:      "status.refresh.done",
					Level:      core.TraceLevelError,
					DurationMs: time.Since(start).Milliseconds(),
					Status:     "error",
					Message:    "Failed to pin status embed",
					Error:      wrapped.Error(),
					Fields: map[string]string{
						"channel_id": channelID,
						"msg_id":     newMsgID,
						"reused":     "false",
						"pinned":     "false",
					},
				})
				return wrapped
			}
			pinWarnErr = pinErr
		} else {
			newPinned = true
		}
		b.mu.Lock()
		b.statusMsgID = newMsgID
		b.statusPinned = newPinned
		b.mu.Unlock()
	}

	ev := core.TraceEvent{
		Event:      "status.refresh.done",
		Level:      core.TraceLevelInfo,
		DurationMs: time.Since(start).Milliseconds(),
		Status:     "ok",
		Message:    "Published live status embed",
		Fields: map[string]string{
			"channel_id": channelID,
			"msg_id":     newMsgID,
			"reused":     "false",
			"pinned":     strconv.FormatBool(newPinned),
		},
	}
	if pinWarnErr != nil {
		ev.Level = core.TraceLevelWarn
		ev.Status = "unpinned"
		ev.Error = pinWarnErr.Error()
		ev.Message = "Published status embed without pinning (missing permissions)"
	}
	b.emitTrace(ev)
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
