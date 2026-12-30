package discord

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/bwmarrin/discordgo"
)

const (
	customIDWakePrefix = "rk:wake:"
	customIDJoinPrefix = "rk:join:"
	commandOpTimeout   = 2 * time.Minute
)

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

	cfg, svc, sess, baseCtx := b.snapshotDeps()
	if sess == nil {
		return
	}

	switch ic.Type {
	case discordgo.InteractionApplicationCommand:
		b.handleSlashCommand(baseCtx, cfg, svc, sess, ic)
	case discordgo.InteractionMessageComponent:
		b.handleComponentInteraction(baseCtx, cfg, svc, sess, ic)
	}
}

func (b *Bot) handleSlashCommand(baseCtx context.Context, cfg BotConfig, svc *core.Service, sess Session, ic *discordgo.InteractionCreate) {
	data := ic.ApplicationCommandData()
	switch data.Name {
	case "status":
		if !hasPlayerAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Player or @Admin role is required to view server status.")
			return
		}
		if svc == nil {
			respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
			return
		}
		serverSlug := stringOption(data.Options, "server")
		embed := b.buildFilteredStatusEmbed(baseCtx, svc, serverSlug)
		respondEmbed(sess, ic.Interaction, embed, false)

	case "join":
		if !hasPlayerAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Player or @Admin role is required to view join info.")
			return
		}
		b.handleJoin(baseCtx, svc, sess, ic, stringOption(data.Options, "server"))

	case "start":
		if !hasPlayerAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Player or @Admin role is required to start servers.")
			return
		}
		b.handleWake(baseCtx, svc, sess, ic, stringOption(data.Options, "server"))

	case "stop":
		if !hasPlayerAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Player or @Admin role is required to stop servers.")
			return
		}
		force := boolOption(data.Options, "force")
		if force && !hasAdminAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Admin role is required to force-stop a server.")
			return
		}
		b.handleStop(baseCtx, cfg, svc, sess, ic, stringOption(data.Options, "server"), force)

	case "restart":
		if !hasAdminAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Admin role is required to use `/restart`.")
			return
		}
		b.handleRestart(baseCtx, svc, sess, ic, stringOption(data.Options, "server"))

	case "backup":
		if !hasAdminAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Admin role is required to use `/backup`.")
			return
		}
		b.handleBackup(baseCtx, svc, sess, ic, stringOption(data.Options, "server"), stringOption(data.Options, "tag"))

	case "update":
		if !hasAdminAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Admin role is required to use `/update`.")
			return
		}
		b.handleUpdate(baseCtx, svc, sess, ic, stringOption(data.Options, "server"))

	case "rcon":
		if !hasAdminAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Admin role is required to use `/rcon`.")
			return
		}
		b.handleRCON(baseCtx, svc, sess, ic, stringOption(data.Options, "server"), stringOption(data.Options, "command"))

	default:
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Unknown command `/%s`.", data.Name))
	}
}

func (b *Bot) handleComponentInteraction(baseCtx context.Context, cfg BotConfig, svc *core.Service, sess Session, ic *discordgo.InteractionCreate) {
	data := ic.MessageComponentData()
	switch {
	case strings.HasPrefix(data.CustomID, customIDWakePrefix):
		if !hasPlayerAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Player or @Admin role is required to wake a server.")
			return
		}
		slug := strings.TrimPrefix(data.CustomID, customIDWakePrefix)
		b.handleWake(baseCtx, svc, sess, ic, slug)

	case strings.HasPrefix(data.CustomID, customIDJoinPrefix):
		if !hasPlayerAccess(cfg, ic.Member) {
			respondPermissionDenied(sess, ic.Interaction, "@Player or @Admin role is required to view join info.")
			return
		}
		slug := strings.TrimPrefix(data.CustomID, customIDJoinPrefix)
		b.handleJoin(baseCtx, svc, sess, ic, slug)

	default:
		respondEphemeralText(sess, ic.Interaction, "Unknown button action.")
	}
}

func (b *Bot) handleJoin(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, serverRef string) {
	if svc == nil {
		respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
		return
	}
	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err))
		return
	}

	embed := b.buildJoinCardEmbed(baseCtx, svc, inst)
	respondEmbed(sess, ic.Interaction, embed, true)
}

func (b *Bot) handleWake(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, serverRef string) {
	if svc == nil {
		respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
		return
	}
	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err))
		return
	}

	if err := deferEphemeral(sess, ic.Interaction); err != nil {
		return
	}

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	res, err := svc.StartInstance(opCtx, actorFromInteraction(ic), inst.ID)
	if err != nil {
		var ramErr *core.RAMInsufficientError
		if errors.As(err, &ramErr) {
			sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Cannot wake **%s**: insufficient host RAM (%s).", inst.DisplayName, ramErr.Error()), true)
		} else {
			sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Failed to wake **%s**: %v", inst.DisplayName, err), true)
		}
		_ = b.RefreshStatus(baseCtx)
		return
	}

	msg := fmt.Sprintf("Started **%s** (`%s`).", res.Instance.DisplayName, res.Instance.Slug)
	if len(res.EvictedSlugs) > 0 {
		msg += fmt.Sprintf("\nEvicted idle 0-player server(s): `%s` (reclaimed %d MB RAM).", strings.Join(res.EvictedSlugs, "`, `"), res.ReclaimedRAMMB)
	}
	sendFollowupText(sess, ic.Interaction, msg, true)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleStop(baseCtx context.Context, cfg BotConfig, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, serverRef string, force bool) {
	if svc == nil {
		respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
		return
	}
	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err))
		return
	}

	if err := deferEphemeral(sess, ic.Interaction); err != nil {
		return
	}

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	if err := svc.StopInstance(opCtx, actorFromInteraction(ic), inst.ID, force); err != nil {
		if errors.Is(err, core.ErrPlayersOnline) {
			if hasAdminAccess(cfg, ic.Member) {
				sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Denied stopping **%s**: %v. Re-run with `force:true` to force-stop.", inst.DisplayName, err), true)
			} else {
				sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Permission denied: **%s** cannot be stopped by `@Player` while players are online (%v). An `@Admin` must use `/stop force:true`.", inst.DisplayName, err), true)
			}
		} else {
			sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Failed to stop **%s**: %v", inst.DisplayName, err), true)
		}
		_ = b.RefreshStatus(baseCtx)
		return
	}

	suffix := ""
	if force {
		suffix = " (forced)"
	}
	sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Stopped **%s** (`%s`)%s.", inst.DisplayName, inst.Slug, suffix), true)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleRestart(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, serverRef string) {
	if svc == nil {
		respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
		return
	}
	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err))
		return
	}

	if err := deferEphemeral(sess, ic.Interaction); err != nil {
		return
	}

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	if err := svc.RestartInstance(opCtx, actorFromInteraction(ic), inst.ID); err != nil {
		sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Failed to restart **%s**: %v", inst.DisplayName, err), true)
		_ = b.RefreshStatus(baseCtx)
		return
	}

	sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Restarted **%s** (`%s`).", inst.DisplayName, inst.Slug), true)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleBackup(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, serverRef, tag string) {
	if svc == nil {
		respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
		return
	}
	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err))
		return
	}

	if err := deferEphemeral(sess, ic.Interaction); err != nil {
		return
	}

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	bkp, err := svc.BackupInstance(opCtx, actorFromInteraction(ic), inst.ID, core.BackupKindManual, strings.TrimSpace(tag))
	if err != nil {
		sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Backup failed for **%s**: %v", inst.DisplayName, err), true)
		return
	}

	sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Created backup `%s` for **%s** (%d bytes).", bkp.ID, inst.DisplayName, bkp.SizeBytes), true)
}

func (b *Bot) handleUpdate(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, serverRef string) {
	if svc == nil {
		respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
		return
	}
	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err))
		return
	}

	if err := deferEphemeral(sess, ic.Interaction); err != nil {
		return
	}

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	updated, err := svc.UpdateInstance(opCtx, actorFromInteraction(ic), inst.ID)
	if err != nil {
		sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Update failed for **%s**: %v", inst.DisplayName, err), true)
		_ = b.RefreshStatus(baseCtx)
		return
	}

	ver := updated.CurrentVersion
	if ver == "" {
		ver = "latest"
	}
	sendFollowupText(sess, ic.Interaction, fmt.Sprintf("Updated **%s** (`%s`) to version `%s`.", updated.DisplayName, updated.Slug, ver), true)
	_ = b.RefreshStatus(baseCtx)
}

func (b *Bot) handleRCON(baseCtx context.Context, svc *core.Service, sess Session, ic *discordgo.InteractionCreate, serverRef, rawCmd string) {
	if svc == nil {
		respondEphemeralText(sess, ic.Interaction, "RealmKeep service is not initialized.")
		return
	}
	inst, err := resolveInstance(baseCtx, svc, serverRef)
	if err != nil {
		respondEphemeralText(sess, ic.Interaction, fmt.Sprintf("Could not resolve server: %v", err))
		return
	}
	cmdParts := strings.Fields(strings.TrimSpace(rawCmd))
	if len(cmdParts) == 0 {
		respondEphemeralText(sess, ic.Interaction, "RCON command must not be empty.")
		return
	}
	if inst.GameID == "minecraft" && cmdParts[0] != "rcon-cli" {
		cmdParts = append([]string{"rcon-cli"}, cmdParts...)
	}

	if err := deferEphemeral(sess, ic.Interaction); err != nil {
		return
	}

	opCtx, cancel := context.WithTimeout(baseCtx, commandOpTimeout)
	defer cancel()

	res, err := svc.ExecRCON(opCtx, actorFromInteraction(ic), inst.ID, cmdParts)
	if err != nil {
		sendFollowupText(sess, ic.Interaction, fmt.Sprintf("RCON execution failed for **%s**: %v", inst.DisplayName, err), true)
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
	sendFollowupText(sess, ic.Interaction, fmt.Sprintf("RCON result for **%s** (exit %d):\n```\n%s\n```", inst.DisplayName, res.ExitCode, truncate(out, 1800)), true)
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
	if member == nil || strings.TrimSpace(cfg.AdminRoleID) == "" {
		return false
	}
	return memberHasRole(member, cfg.AdminRoleID)
}

func hasPlayerAccess(cfg BotConfig, member *discordgo.Member) bool {
	if hasAdminAccess(cfg, member) {
		return true
	}
	if member == nil || strings.TrimSpace(cfg.PlayerRoleID) == "" {
		return false
	}
	return memberHasRole(member, cfg.PlayerRoleID)
}

func memberHasRole(member *discordgo.Member, roleID string) bool {
	if member == nil || roleID == "" {
		return false
	}
	for _, r := range member.Roles {
		if r == roleID {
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

func respondPermissionDenied(sess Session, interaction *discordgo.Interaction, reason string) {
	_ = sess.InteractionRespond(interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: "Permission denied: " + reason,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func respondEphemeralText(sess Session, interaction *discordgo.Interaction, content string) {
	_ = sess.InteractionRespond(interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func respondEmbed(sess Session, interaction *discordgo.Interaction, embed *discordgo.MessageEmbed, ephemeral bool) {
	var flags discordgo.MessageFlags
	if ephemeral {
		flags = discordgo.MessageFlagsEphemeral
	}
	_ = sess.InteractionRespond(interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds: []*discordgo.MessageEmbed{embed},
			Flags:  flags,
		},
	})
}

func deferEphemeral(sess Session, interaction *discordgo.Interaction) error {
	return sess.InteractionRespond(interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	})
}

func sendFollowupText(sess Session, interaction *discordgo.Interaction, content string, ephemeral bool) {
	var flags discordgo.MessageFlags
	if ephemeral {
		flags = discordgo.MessageFlagsEphemeral
	}
	_, _ = sess.FollowupMessageCreate(interaction, true, &discordgo.WebhookParams{
		Content: content,
		Flags:   flags,
	})
}
