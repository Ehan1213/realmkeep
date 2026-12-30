package discord

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/bwmarrin/discordgo"
)

const (
	customIDWakePrefix = "rk:wake:"
	customIDJoinPrefix = "rk:join:"
	commandOpTimeout   = 2 * time.Minute
	slowAckWarnMs      = 1500
)

type interactionCtx struct {
	traceID    string
	receivedAt time.Time
	actorID    string
	guildID    string
	channelID  string
	ixType     string // "application_command" or "message_component"
	targetKey  string // "command" or "custom_id"
	targetVal  string // command name or custom_id
	instanceID string
	hostID     string
}

func (ix *interactionCtx) baseFields() map[string]string {
	f := map[string]string{
		"type":       ix.ixType,
		"user_id":    ix.actorID,
		"guild_id":   ix.guildID,
		"channel_id": ix.channelID,
	}
	if ix.targetKey != "" && ix.targetVal != "" {
		f[ix.targetKey] = ix.targetVal
	}
	return f
}

func interactionTraceID(ic *discordgo.InteractionCreate) string {
	if ic != nil && ic.Interaction != nil {
		if id := strings.TrimSpace(ic.ID); id != "" {
			return "ix-" + id
		}
	}
	return fmt.Sprintf("ix-%d", time.Now().UTC().UnixNano())
}

// SlashCommands returns the 8 Discord application commands registered by RealmKeep.
func SlashCommands() []*discordgo.ApplicationCommand {
	serverOptOptional := &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionString,
		Name:        "server",
		Description: "Server slug (optional; shows all if omitted)",
		Required:    false,
	}
	serverOptRequired := &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionString,
		Name:        "server",
		Description: "Server slug",
		Required:    true,
	}

	return []*discordgo.ApplicationCommand{
		{
			Name:        "status",
			Description: "Show server status, player counts, RAM headroom, and update badges",
			Options:     []*discordgo.ApplicationCommandOption{serverOptOptional},
		},
		{
			Name:        "join",
			Description: "Get connection details (address, port, version, modpack) for a server",
			Options:     []*discordgo.ApplicationCommandOption{serverOptRequired},
		},
		{
			Name:        "start",
			Description: "Wake a stopped game server",
			Options:     []*discordgo.ApplicationCommandOption{serverOptRequired},
		},
		{
			Name:        "stop",
			Description: "Stop a game server (requires 0 online players unless @Admin forces)",
			Options: []*discordgo.ApplicationCommandOption{
				serverOptRequired,
				{
					Type:        discordgo.ApplicationCommandOptionBoolean,
					Name:        "force",
					Description: "Force stop even if players are online (@Admin only)",
					Required:    false,
				},
			},
		},
		{
			Name:        "restart",
			Description: "Restart a game server (@Admin only)",
			Options:     []*discordgo.ApplicationCommandOption{serverOptRequired},
		},
		{
			Name:        "backup",
			Description: "Create an immediate backup of a game server (@Admin only)",
			Options: []*discordgo.ApplicationCommandOption{
				serverOptRequired,
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "tag",
					Description: "Optional backup tag",
					Required:    false,
				},
			},
		},
		{
			Name:        "update",
			Description: "Update a game server with automatic rollback protection (@Admin only)",
			Options:     []*discordgo.ApplicationCommandOption{serverOptRequired},
		},
		{
			Name:        "rcon",
			Description: "Execute an RCON / admin console command on a server (@Admin only)",
			Options: []*discordgo.ApplicationCommandOption{
				serverOptRequired,
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "command",
					Description: "Command to execute",
					Required:    true,
				},
			},
		},
	}
}

// HandleInteraction routes Discord slash command and button component interactions.
func (b *Bot) HandleInteraction(ic *discordgo.InteractionCreate) {
	if ic == nil || ic.Interaction == nil {
		return
	}

	receivedAt := time.Now()
	traceID := interactionTraceID(ic)
	actor := actorFromInteraction(ic)

	defer func() {
		if r := recover(); r != nil {
			stack := truncate(string(debug.Stack()), 1500)
			b.emitTrace(core.TraceEvent{
				TraceID:    traceID,
				Event:      "interaction.panic",
				Level:      core.TraceLevelError,
				ActorID:    actor.ID,
				DurationMs: time.Since(receivedAt).Milliseconds(),
				Status:     "panic",
				Message:    fmt.Sprintf("Recovered panic in Discord interaction handler: %v", r),
				Error:      fmt.Sprintf("%v", r),
				Fields: map[string]string{
					"panic":      fmt.Sprintf("%v", r),
					"stack":      stack,
					"guild_id":   ic.GuildID,
					"channel_id": ic.ChannelID,
				},
			})
		}
	}()

	cfg, svc, sess, baseCtx := b.snapshotDeps()
	if sess == nil {
		return
	}

	switch ic.Type {
	case discordgo.InteractionApplicationCommand:
		data, ok := ic.Data.(discordgo.ApplicationCommandInteractionData)
		if !ok {
			b.emitTrace(core.TraceEvent{
				TraceID:    traceID,
				Event:      "interaction.received",
				Level:      core.TraceLevelWarn,
				ActorID:    actor.ID,
				DurationMs: time.Since(receivedAt).Milliseconds(),
				Status:     "invalid",
				Message:    "Ignoring slash command interaction with nil or mismatched data",
				Error:      fmt.Sprintf("unexpected interaction data type %T", ic.Data),
				Fields: map[string]string{
					"type":       "application_command",
					"user_id":    actor.ID,
					"guild_id":   ic.GuildID,
					"channel_id": ic.ChannelID,
				},
			})
			return
		}
		ix := &interactionCtx{
			traceID:    traceID,
			receivedAt: receivedAt,
			actorID:    actor.ID,
			guildID:    ic.GuildID,
			channelID:  ic.ChannelID,
			ixType:     "application_command",
			targetKey:  "command",
			targetVal:  data.Name,
		}
		b.emitTrace(core.TraceEvent{
			TraceID: ix.traceID,
			Event:   "interaction.received",
			Level:   core.TraceLevelInfo,
			ActorID: ix.actorID,
			Status:  "received",
			Message: fmt.Sprintf("Received slash command /%s", data.Name),
			Fields:  ix.baseFields(),
		})
		b.handleSlashCommand(baseCtx, cfg, svc, sess, ic, ix, data)

	case discordgo.InteractionMessageComponent:
		data, ok := ic.Data.(discordgo.MessageComponentInteractionData)
		if !ok {
			b.emitTrace(core.TraceEvent{
				TraceID:    traceID,
				Event:      "interaction.received",
				Level:      core.TraceLevelWarn,
				ActorID:    actor.ID,
				DurationMs: time.Since(receivedAt).Milliseconds(),
				Status:     "invalid",
				Message:    "Ignoring component interaction with nil or mismatched data",
				Error:      fmt.Sprintf("unexpected interaction data type %T", ic.Data),
				Fields: map[string]string{
					"type":       "message_component",
					"user_id":    actor.ID,
					"guild_id":   ic.GuildID,
					"channel_id": ic.ChannelID,
				},
			})
			return
		}
		ix := &interactionCtx{
			traceID:    traceID,
			receivedAt: receivedAt,
			actorID:    actor.ID,
			guildID:    ic.GuildID,
			channelID:  ic.ChannelID,
			ixType:     "message_component",
			targetKey:  "custom_id",
			targetVal:  data.CustomID,
		}
		b.emitTrace(core.TraceEvent{
			TraceID: ix.traceID,
			Event:   "interaction.received",
			Level:   core.TraceLevelInfo,
			ActorID: ix.actorID,
			Status:  "received",
			Message: fmt.Sprintf("Received component interaction %s", data.CustomID),
			Fields:  ix.baseFields(),
		})
		b.handleComponentInteraction(baseCtx, cfg, svc, sess, ic, ix, data)
	}
}

func (b *Bot) emitRBAC(ix *interactionCtx, requiredRole string, allowed bool, reason string) {
	fields := ix.baseFields()
	fields["required_role"] = requiredRole
	if allowed {
		b.emitTrace(core.TraceEvent{
			TraceID: ix.traceID,
			Event:   "interaction.rbac",
			Level:   core.TraceLevelDebug,
			ActorID: ix.actorID,
			Status:  "allow",
			Message: fmt.Sprintf("RBAC allowed (%s)", requiredRole),
			Fields:  fields,
		})
		return
	}
	b.emitTrace(core.TraceEvent{
		TraceID: ix.traceID,
		Event:   "interaction.rbac",
		Level:   core.TraceLevelWarn,
		ActorID: ix.actorID,
		Status:  "deny",
		Message: "RBAC denied: " + reason,
		Fields:  fields,
	})
}

func (b *Bot) emitHandlerStart(ix *interactionCtx, extra map[string]string) {
	fields := ix.baseFields()
	for k, v := range extra {
		fields[k] = v
	}
	b.emitTrace(core.TraceEvent{
		TraceID:    ix.traceID,
		Event:      "interaction.handler.start",
		Level:      core.TraceLevelDebug,
		HostID:     ix.hostID,
		InstanceID: ix.instanceID,
		ActorID:    ix.actorID,
		Status:     "running",
		Message:    fmt.Sprintf("Executing interaction handler for %s", ix.targetVal),
		Fields:     fields,
	})
}

func (b *Bot) emitHandlerDone(ix *interactionCtx, status string, err error) {
	level := core.TraceLevelInfo
	errStr := ""
	if err != nil {
		level = core.TraceLevelError
		errStr = err.Error()
		if status == "" || status == "ok" {
			status = "error"
		}
	}
	if status == "" {
		status = "ok"
	}
	b.emitTrace(core.TraceEvent{
		TraceID:    ix.traceID,
		Event:      "interaction.handler.done",
		Level:      level,
		HostID:     ix.hostID,
		InstanceID: ix.instanceID,
		ActorID:    ix.actorID,
		DurationMs: time.Since(ix.receivedAt).Milliseconds(),
		Status:     status,
		Message:    fmt.Sprintf("Completed interaction %s (%s)", ix.targetVal, status),
		Error:      errStr,
		Fields:     ix.baseFields(),
	})
}

func (b *Bot) handleSlashCommand(
	baseCtx context.Context,
	cfg BotConfig,
	svc *core.Service,
	sess Session,
	ic *discordgo.InteractionCreate,
	ix *interactionCtx,
	data discordgo.ApplicationCommandInteractionData,
) {
	switch data.Name {
	case "status":
		if !hasPlayerAccess(cfg, ic.Member) {
			reason := "@Player or @Admin role is required to view server status."
			b.emitRBAC(ix, "player", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "player", true, "")
		if svc == nil {
			err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
			b.emitHandlerDone(ix, "error", err)
			return
		}
		if err := b.deferPublic(ix, sess, ic.Interaction); err != nil {
			b.emitHandlerDone(ix, "error", err)
			return
		}
		serverSlug := stringOption(data.Options, "server")
		b.emitHandlerStart(ix, map[string]string{"server": serverSlug})
		embed := b.buildFilteredStatusEmbed(baseCtx, svc, serverSlug, ix.traceID)
		err := b.sendFollowupEmbed(ix, sess, ic.Interaction, embed, false)
		b.emitHandlerDone(ix, "ok", err)

	case "join":
		if !hasPlayerAccess(cfg, ic.Member) {
			reason := "@Player or @Admin role is required to view join info."
			b.emitRBAC(ix, "player", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "player", true, "")
		b.handleJoin(baseCtx, svc, sess, ic, ix, stringOption(data.Options, "server"))

	case "start":
		if !hasPlayerAccess(cfg, ic.Member) {
			reason := "@Player or @Admin role is required to start servers."
			b.emitRBAC(ix, "player", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "player", true, "")
		b.handleWake(baseCtx, svc, sess, ic, ix, stringOption(data.Options, "server"))

	case "stop":
		if !hasPlayerAccess(cfg, ic.Member) {
			reason := "@Player or @Admin role is required to stop servers."
			b.emitRBAC(ix, "player", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		force := boolOption(data.Options, "force")
		if force && !hasAdminAccess(cfg, ic.Member) {
			reason := "@Admin role is required to force-stop a server."
			b.emitRBAC(ix, "admin", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		reqRole := "player"
		if force {
			reqRole = "admin"
		}
		b.emitRBAC(ix, reqRole, true, "")
		b.handleStop(baseCtx, cfg, svc, sess, ic, ix, stringOption(data.Options, "server"), force)

	case "restart":
		if !hasAdminAccess(cfg, ic.Member) {
			reason := "@Admin role is required to use `/restart`."
			b.emitRBAC(ix, "admin", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "admin", true, "")
		b.handleRestart(baseCtx, svc, sess, ic, ix, stringOption(data.Options, "server"))

	case "backup":
		if !hasAdminAccess(cfg, ic.Member) {
			reason := "@Admin role is required to use `/backup`."
			b.emitRBAC(ix, "admin", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "admin", true, "")
		b.handleBackup(baseCtx, svc, sess, ic, ix, stringOption(data.Options, "server"), stringOption(data.Options, "tag"))

	case "update":
		if !hasAdminAccess(cfg, ic.Member) {
			reason := "@Admin role is required to use `/update`."
			b.emitRBAC(ix, "admin", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "admin", true, "")
		b.handleUpdate(baseCtx, svc, sess, ic, ix, stringOption(data.Options, "server"))

	case "rcon":
		if !hasAdminAccess(cfg, ic.Member) {
			reason := "@Admin role is required to use `/rcon`."
			b.emitRBAC(ix, "admin", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "admin", true, "")
		b.handleRCON(baseCtx, svc, sess, ic, ix, stringOption(data.Options, "server"), stringOption(data.Options, "command"))

	default:
		err := b.respondEphemeralText(ix, sess, ic.Interaction, fmt.Sprintf("Unknown command `/%s`.", data.Name))
		b.emitHandlerDone(ix, "unknown", err)
	}
}

func (b *Bot) handleComponentInteraction(
	baseCtx context.Context,
	cfg BotConfig,
	svc *core.Service,
	sess Session,
	ic *discordgo.InteractionCreate,
	ix *interactionCtx,
	data discordgo.MessageComponentInteractionData,
) {
	switch {
	case strings.HasPrefix(data.CustomID, customIDWakePrefix):
		if !hasPlayerAccess(cfg, ic.Member) {
			reason := "@Player or @Admin role is required to wake a server."
			b.emitRBAC(ix, "player", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "player", true, "")
		slug := strings.TrimPrefix(data.CustomID, customIDWakePrefix)
		b.handleWake(baseCtx, svc, sess, ic, ix, slug)

	case strings.HasPrefix(data.CustomID, customIDJoinPrefix):
		if !hasPlayerAccess(cfg, ic.Member) {
			reason := "@Player or @Admin role is required to view join info."
			b.emitRBAC(ix, "player", false, reason)
			_ = b.respondPermissionDenied(ix, sess, ic.Interaction, reason)
			b.emitHandlerDone(ix, "denied", nil)
			return
		}
		b.emitRBAC(ix, "player", true, "")
		slug := strings.TrimPrefix(data.CustomID, customIDJoinPrefix)
		b.handleJoin(baseCtx, svc, sess, ic, ix, slug)

	default:
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "Unknown button action.")
		b.emitHandlerDone(ix, "unknown", err)
	}
}

func (b *Bot) handleJoin(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, ix *interactionCtx, serverRef string) {
	if svc == nil {
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
		b.emitHandlerDone(ix, "error", err)
		return
	}
	if err := b.deferEphemeral(ix, sess, ic.Interaction); err != nil {
		b.emitHandlerDone(ix, "error", err)
		return
	}
	b.emitHandlerStart(ix, map[string]string{"server": serverRef})

	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}
	ix.instanceID = inst.ID
	ix.hostID = inst.HostID

	embed := b.buildJoinCardEmbed(baseCtx, svc, inst)
	followupErr := b.sendFollowupEmbed(ix, sess, ic.Interaction, embed, true)
	b.emitHandlerDone(ix, "ok", followupErr)
}

func (b *Bot) handleWake(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, ix *interactionCtx, serverRef string) {
	if svc == nil {
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
		b.emitHandlerDone(ix, "error", err)
		return
	}
	if err := b.deferEphemeral(ix, sess, ic.Interaction); err != nil {
		b.emitHandlerDone(ix, "error", err)
		return
	}
	b.emitHandlerStart(ix, map[string]string{"server": serverRef})

	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}
	ix.instanceID = inst.ID
	ix.hostID = inst.HostID

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	res, err := svc.StartInstance(opCtx, actorFromInteraction(ic), inst.ID)
	if err != nil {
		var ramErr *core.RAMInsufficientError
		if errors.As(err, &ramErr) {
			_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Cannot wake **%s**: insufficient host RAM (%s).", inst.DisplayName, ramErr.Error()), true)
		} else {
			_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Failed to wake **%s**: %v", inst.DisplayName, err), true)
		}
		b.emitHandlerDone(ix, "error", err)
		_ = b.RefreshStatus(baseCtx)
		return
	}

	msg := fmt.Sprintf("Started **%s** (`%s`).", res.Instance.DisplayName, res.Instance.Slug)
	if len(res.EvictedSlugs) > 0 {
		msg += fmt.Sprintf("\nEvicted idle 0-player server(s): `%s` (reclaimed %d MB RAM).", strings.Join(res.EvictedSlugs, "`, `"), res.ReclaimedRAMMB)
	}
	followupErr := b.sendFollowupText(ix, sess, ic.Interaction, msg, true)
	b.emitHandlerDone(ix, "ok", followupErr)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleStop(baseCtx context.Context, cfg BotConfig, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, ix *interactionCtx, serverRef string, force bool) {
	if svc == nil {
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
		b.emitHandlerDone(ix, "error", err)
		return
	}
	if err := b.deferEphemeral(ix, sess, ic.Interaction); err != nil {
		b.emitHandlerDone(ix, "error", err)
		return
	}
	b.emitHandlerStart(ix, map[string]string{
		"server": serverRef,
		"force":  strconv.FormatBool(force),
	})

	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}
	ix.instanceID = inst.ID
	ix.hostID = inst.HostID

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	if err := svc.StopInstance(opCtx, actorFromInteraction(ic), inst.ID, force); err != nil {
		if errors.Is(err, core.ErrPlayersOnline) {
			if hasAdminAccess(cfg, ic.Member) {
				_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Denied stopping **%s**: %v. Re-run with `force:true` to force-stop.", inst.DisplayName, err), true)
			} else {
				_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Permission denied: **%s** cannot be stopped by `@Player` while players are online (%v). An `@Admin` must use `/stop force:true`.", inst.DisplayName, err), true)
			}
		} else {
			_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Failed to stop **%s**: %v", inst.DisplayName, err), true)
		}
		b.emitHandlerDone(ix, "error", err)
		_ = b.RefreshStatus(baseCtx)
		return
	}

	suffix := ""
	if force {
		suffix = " (forced)"
	}
	followupErr := b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Stopped **%s** (`%s`)%s.", inst.DisplayName, inst.Slug, suffix), true)
	b.emitHandlerDone(ix, "ok", followupErr)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleRestart(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, ix *interactionCtx, serverRef string) {
	if svc == nil {
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
		b.emitHandlerDone(ix, "error", err)
		return
	}
	if err := b.deferEphemeral(ix, sess, ic.Interaction); err != nil {
		b.emitHandlerDone(ix, "error", err)
		return
	}
	b.emitHandlerStart(ix, map[string]string{"server": serverRef})

	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}
	ix.instanceID = inst.ID
	ix.hostID = inst.HostID

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	if err := svc.RestartInstance(opCtx, actorFromInteraction(ic), inst.ID); err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Failed to restart **%s**: %v", inst.DisplayName, err), true)
		b.emitHandlerDone(ix, "error", err)
		_ = b.RefreshStatus(baseCtx)
		return
	}

	followupErr := b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Restarted **%s** (`%s`).", inst.DisplayName, inst.Slug), true)
	b.emitHandlerDone(ix, "ok", followupErr)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleBackup(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, ix *interactionCtx, serverRef, tag string) {
	if svc == nil {
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
		b.emitHandlerDone(ix, "error", err)
		return
	}
	if err := b.deferEphemeral(ix, sess, ic.Interaction); err != nil {
		b.emitHandlerDone(ix, "error", err)
		return
	}
	b.emitHandlerStart(ix, map[string]string{
		"server": serverRef,
		"tag":    strings.TrimSpace(tag),
	})

	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}
	ix.instanceID = inst.ID
	ix.hostID = inst.HostID

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	bkp, err := svc.BackupInstance(opCtx, actorFromInteraction(ic), inst.ID, core.BackupKindManual, strings.TrimSpace(tag))
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Backup failed for **%s**: %v", inst.DisplayName, err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}

	followupErr := b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Created backup `%s` for **%s** (%d bytes).", bkp.ID, inst.DisplayName, bkp.SizeBytes), true)
	b.emitHandlerDone(ix, "ok", followupErr)
}

func (b *Bot) handleUpdate(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, ix *interactionCtx, serverRef string) {
	if svc == nil {
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
		b.emitHandlerDone(ix, "error", err)
		return
	}
	if err := b.deferEphemeral(ix, sess, ic.Interaction); err != nil {
		b.emitHandlerDone(ix, "error", err)
		return
	}
	b.emitHandlerStart(ix, map[string]string{"server": serverRef})

	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}
	ix.instanceID = inst.ID
	ix.hostID = inst.HostID

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	updated, err := svc.UpdateInstance(opCtx, actorFromInteraction(ic), inst.ID)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Update failed for **%s**: %v", inst.DisplayName, err), true)
		b.emitHandlerDone(ix, "error", err)
		_ = b.RefreshStatus(baseCtx)
		return
	}

	ver := updated.CurrentVersion
	if ver == "" {
		ver = "latest"
	}
	followupErr := b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Updated **%s** (`%s`) to version `%s`.", updated.DisplayName, updated.Slug, ver), true)
	b.emitHandlerDone(ix, "ok", followupErr)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleRCON(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, ix *interactionCtx, serverRef, rawCmd string) {
	if svc == nil {
		err := b.respondEphemeralText(ix, sess, ic.Interaction, "RealmKeep service is not initialized.")
		b.emitHandlerDone(ix, "error", err)
		return
	}
	if err := b.deferEphemeral(ix, sess, ic.Interaction); err != nil {
		b.emitHandlerDone(ix, "error", err)
		return
	}
	b.emitHandlerStart(ix, map[string]string{"server": serverRef})

	cmdParts := strings.Fields(strings.TrimSpace(rawCmd))
	if len(cmdParts) == 0 {
		err := fmt.Errorf("%w: rcon command must not be empty", core.ErrInvalidInput)
		_ = b.sendFollowupText(ix, sess, ic.Interaction, "RCON command must not be empty.", true)
		b.emitHandlerDone(ix, "error", err)
		return
	}

	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}
	ix.instanceID = inst.ID
	ix.hostID = inst.HostID

	if inst.GameID == "minecraft" && cmdParts[0] != "rcon-cli" {
		cmdParts = append([]string{"rcon-cli"}, cmdParts...)
	}

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	res, err := svc.ExecRCON(opCtx, actorFromInteraction(ic), inst.ID, cmdParts)
	if err != nil {
		_ = b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("RCON execution failed for **%s**: %v", inst.DisplayName, err), true)
		b.emitHandlerDone(ix, "error", err)
		return
	}

	out := strings.TrimSpace(res.Stdout)
	if res.Stderr != "" {
		if out != "" {
			out += "\n"
		}
		out += strings.TrimSpace(res.Stderr)
	}
	if out == "" {
		out = fmt.Sprintf("(exit code %d, no output)", res.ExitCode)
	}
	followupErr := b.sendFollowupText(ix, sess, ic.Interaction, fmt.Sprintf("RCON result for **%s** (exit %d):\n```\n%s\n```", inst.DisplayName, res.ExitCode, truncate(out, 1800)), true)
	b.emitHandlerDone(ix, "ok", followupErr)
}

func resolveInstance(ctx context.Context, svc *core.Service, serverRef string) (*core.Instance, error) {
	instances, err := svc.ListInstances(ctx, "")
	if err != nil {
		return nil, err
	}
	if len(instances) == 0 {
		return nil, core.ErrNotFound
	}
	ref := strings.TrimSpace(serverRef)
	if ref == "" {
		if len(instances) == 1 {
			cp := instances[0]
			return &cp, nil
		}
		return nil, fmt.Errorf("%w: server slug is required", core.ErrInvalidInput)
	}
	for i := range instances {
		if strings.EqualFold(instances[i].Slug, ref) || instances[i].ID == ref {
			cp := instances[i]
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("%w: server %q", core.ErrNotFound, ref)
}

func hasAdminAccess(cfg BotConfig, member *discordgo.Member) bool {
	adminRole := strings.TrimSpace(cfg.AdminRoleID)
	if member == nil || adminRole == "" {
		return false
	}
	return memberHasRole(member, adminRole)
}

func hasPlayerAccess(cfg BotConfig, member *discordgo.Member) bool {
	if hasAdminAccess(cfg, member) {
		return true
	}
	playerRole := strings.TrimSpace(cfg.PlayerRoleID)
	if member == nil || playerRole == "" {
		return false
	}
	return memberHasRole(member, playerRole)
}

func memberHasRole(member *discordgo.Member, roleID string) bool {
	want := strings.TrimSpace(roleID)
	if member == nil || want == "" {
		return false
	}
	for _, r := range member.Roles {
		if strings.TrimSpace(r) == want {
			return true
		}
	}
	return false
}

func actorFromInteraction(ic *discordgo.InteractionCreate) core.Actor {
	actorID := "discord"
	if ic != nil {
		if ic.Member != nil && ic.Member.User != nil {
			if ic.Member.User.ID != "" {
				actorID = ic.Member.User.ID
			} else if ic.Member.User.Username != "" {
				actorID = ic.Member.User.Username
			}
		} else if ic.User != nil {
			if ic.User.ID != "" {
				actorID = ic.User.ID
			} else if ic.User.Username != "" {
				actorID = ic.User.Username
			}
		}
	}
	return core.Actor{
		Type: core.ActorDiscord,
		ID:   actorID,
	}
}

func stringOption(opts []*discordgo.ApplicationCommandInteractionDataOption, name string) string {
	for _, opt := range opts {
		if opt != nil && opt.Name == name && opt.Type == discordgo.ApplicationCommandOptionString {
			if s, ok := opt.Value.(string); ok {
				return s
			}
		}
	}
	return ""
}

func boolOption(opts []*discordgo.ApplicationCommandInteractionDataOption, name string) bool {
	for _, opt := range opts {
		if opt != nil && opt.Name == name && opt.Type == discordgo.ApplicationCommandOptionBoolean {
			if v, ok := opt.Value.(bool); ok {
				return v
			}
		}
	}
	return false
}

func (b *Bot) interactionRespond(
	ix *interactionCtx,
	sess Session,
	interaction *discordgo.Interaction,
	kind string,
	resp *discordgo.InteractionResponse,
) error {
	err := sess.InteractionRespond(interaction, resp)
	ackMs := time.Since(ix.receivedAt).Milliseconds()

	level := core.TraceLevelDebug
	status := "ok"
	errStr := ""
	msg := fmt.Sprintf("Interaction ACK (%s) in %dms", kind, ackMs)
	if err != nil {
		level = core.TraceLevelError
		status = "error"
		errStr = err.Error()
		msg = fmt.Sprintf("Interaction ACK (%s) failed after %dms", kind, ackMs)
	} else if ackMs > slowAckWarnMs {
		level = core.TraceLevelWarn
		msg = fmt.Sprintf("Slow interaction ACK (%s) took %dms (>%dms)", kind, ackMs, slowAckWarnMs)
	}

	fields := ix.baseFields()
	fields["kind"] = kind
	fields["ack_ms"] = strconv.FormatInt(ackMs, 10)

	b.emitTrace(core.TraceEvent{
		TraceID:    ix.traceID,
		Event:      "interaction.ack",
		Level:      level,
		HostID:     ix.hostID,
		InstanceID: ix.instanceID,
		ActorID:    ix.actorID,
		DurationMs: ackMs,
		Status:     status,
		Message:    msg,
		Error:      errStr,
		Fields:     fields,
	})
	return err
}

func (b *Bot) respondPermissionDenied(ix *interactionCtx, sess Session, interaction *discordgo.Interaction, reason string) error {
	return b.interactionRespond(ix, sess, interaction, "permission_denied", &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: truncate("Permission denied: "+reason, discordMaxMessageRunes),
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func (b *Bot) respondEphemeralText(ix *interactionCtx, sess Session, interaction *discordgo.Interaction, content string) error {
	return b.interactionRespond(ix, sess, interaction, "ephemeral_text", &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: truncate(content, discordMaxMessageRunes),
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func (b *Bot) deferPublic(ix *interactionCtx, sess Session, interaction *discordgo.Interaction) error {
	return b.interactionRespond(ix, sess, interaction, "defer_public", &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: 0,
		},
	})
}

func (b *Bot) deferEphemeral(ix *interactionCtx, sess Session, interaction *discordgo.Interaction) error {
	return b.interactionRespond(ix, sess, interaction, "defer_ephemeral", &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	})
}

func (b *Bot) sendFollowup(
	ix *interactionCtx,
	sess Session,
	interaction *discordgo.Interaction,
	kind string,
	ephemeral bool,
	params *discordgo.WebhookParams,
) error {
	start := time.Now()
	_, err := sess.FollowupMessageCreate(interaction, true, params)
	durMs := time.Since(start).Milliseconds()

	level := core.TraceLevelDebug
	status := "ok"
	errStr := ""
	msg := fmt.Sprintf("Sent interaction followup (%s)", kind)
	if err != nil {
		level = core.TraceLevelError
		status = "error"
		errStr = err.Error()
		msg = fmt.Sprintf("Failed to send interaction followup (%s)", kind)
	}

	fields := ix.baseFields()
	fields["kind"] = kind
	fields["ephemeral"] = strconv.FormatBool(ephemeral)

	b.emitTrace(core.TraceEvent{
		TraceID:    ix.traceID,
		Event:      "interaction.followup",
		Level:      level,
		HostID:     ix.hostID,
		InstanceID: ix.instanceID,
		ActorID:    ix.actorID,
		DurationMs: durMs,
		Status:     status,
		Message:    msg,
		Error:      errStr,
		Fields:     fields,
	})
	return err
}

func (b *Bot) sendFollowupText(ix *interactionCtx, sess Session, interaction *discordgo.Interaction, content string, ephemeral bool) error {
	var flags discordgo.MessageFlags
	if ephemeral {
		flags = discordgo.MessageFlagsEphemeral
	}
	return b.sendFollowup(ix, sess, interaction, "text", ephemeral, &discordgo.WebhookParams{
		Content: truncate(content, discordMaxMessageRunes),
		Flags:   flags,
	})
}

func (b *Bot) sendFollowupEmbed(ix *interactionCtx, sess Session, interaction *discordgo.Interaction, embed *discordgo.MessageEmbed, ephemeral bool) error {
	var flags discordgo.MessageFlags
	if ephemeral {
		flags = discordgo.MessageFlagsEphemeral
	}
	return b.sendFollowup(ix, sess, interaction, "embed", ephemeral, &discordgo.WebhookParams{
		Embeds: []*discordgo.MessageEmbed{embed},
		Flags:  flags,
	})
}
