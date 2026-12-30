package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/bwmarrin/discordgo"
)

const statusEmbedFooter = "RealmKeep Status"

func (b *Bot) buildStatusPayload(ctx context.Context, svc *core.Service) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	return b.buildStatusPayloadFiltered(ctx, svc, "")
}

func (b *Bot) buildFilteredStatusEmbed(ctx context.Context, svc *core.Service, filterSlug string) *discordgo.MessageEmbed {
	embed, _ := b.buildStatusPayloadFiltered(ctx, svc, filterSlug)
	return embed
}

func (b *Bot) buildStatusPayloadFiltered(ctx context.Context, svc *core.Service, filterSlug string) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	var instances []core.Instance
	var hosts []core.Host
	if svc != nil {
		if list, err := svc.ListInstances(ctx, ""); err == nil {
			instances = list
		}
		if hList, err := svc.ListHosts(ctx); err == nil {
			hosts = hList
		}
	}

	sort.Slice(instances, func(i, j int) bool {
		return instances[i].Slug < instances[j].Slug
	})

	usableRAMMB := computeTotalUsableRAM(hosts)
	var usedRAMMB int64
	for _, inst := range instances {
		if isRAMConsuming(inst.Status) {
			usedRAMMB += inst.RAMReservationMB
		}
	}
	headroomMB := usableRAMMB - usedRAMMB
	if headroomMB < 0 {
		headroomMB = 0
	}

	var filtered []core.Instance
	filter := strings.TrimSpace(filterSlug)
	for _, inst := range instances {
		if filter != "" && !strings.EqualFold(inst.Slug, filter) && inst.ID != filter {
			continue
		}
		filtered = append(filtered, inst)
	}

	color := 0x5865f2
	anyRunning := false
	anyCrashed := false
	fields := make([]*discordgo.MessageEmbedField, 0, len(filtered))

	for _, inst := range filtered {
		if inst.Status == core.StatusRunning {
			anyRunning = true
		}
		if inst.Status == core.StatusCrashed {
			anyCrashed = true
		}

		playerText := "0/0"
		if inst.Status == core.StatusRunning && svc != nil {
			if _, _, _, ps, err := svc.GetInstanceStatus(ctx, inst.ID); err == nil && ps != nil {
				playerText = fmt.Sprintf("%d/%d", ps.Online, ps.Max)
			}
		}

		name := fmt.Sprintf("%s (%s)", inst.DisplayName, inst.Slug)
		if inst.UpdateAvailable {
			name += " [Update Available]"
		}

		val := fmt.Sprintf("Status: %s\nPlayers: `%s`\nRAM: `%d MB`", formatStatusLabel(inst.Status), playerText, inst.RAMReservationMB)
		if inst.UpdateAvailable {
			if inst.AvailableVersion != "" {
				val += fmt.Sprintf("\nUpdate Available: `%s -> %s`", fallbackStr(inst.CurrentVersion, "current"), inst.AvailableVersion)
			} else {
				val += "\nUpdate Available"
			}
		}
		if inst.Status == core.StatusCrashed && inst.LastError != "" {
			val += fmt.Sprintf("\nError: %s", truncate(inst.LastError, 160))
		}

		fields = append(fields, &discordgo.MessageEmbedField{
			Name:   truncate(name, 256),
			Value:  truncate(val, 1024),
			Inline: true,
		})
	}

	if anyCrashed {
		color = 0xe74c3c
	} else if anyRunning {
		color = 0x2ecc71
	}

	desc := fmt.Sprintf("Host RAM Headroom: **%d / %d MB** used (%d MB free)", usedRAMMB, usableRAMMB, headroomMB)
	if len(filtered) == 0 {
		if filter != "" {
			desc += fmt.Sprintf("\nNo server matching `%s`.", filter)
		} else {
			desc += "\nNo game servers deployed yet."
		}
	}

	embed := &discordgo.MessageEmbed{
		Title:       "RealmKeep Server Status",
		Description: desc,
		Color:       color,
		Fields:      fields,
		Footer:      &discordgo.MessageEmbedFooter{Text: statusEmbedFooter},
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}

	components := buildStatusComponents(filtered)
	return embed, components
}

func buildStatusComponents(instances []core.Instance) []discordgo.MessageComponent {
	if len(instances) == 0 {
		return nil
	}

	const maxRows = 5
	single := len(instances) == 1
	rows := make([]discordgo.MessageComponent, 0, minInt(len(instances), maxRows))

	if len(instances) <= maxRows {
		for _, inst := range instances {
			wakeLabel := "▶ Wake Server"
			joinLabel := "📋 Join Info"
			if !single {
				wakeLabel = fmt.Sprintf("▶ Wake Server (%s)", inst.Slug)
				joinLabel = fmt.Sprintf("📋 Join Info (%s)", inst.Slug)
			}
			rows = append(rows, discordgo.ActionsRow{
				Components: []discordgo.MessageComponent{
					discordgo.Button{
						Label:    truncate(wakeLabel, 80),
						Style:    discordgo.SuccessButton,
						CustomID: customIDWakePrefix + inst.Slug,
						Disabled: inst.Status == core.StatusRunning || inst.Status == core.StatusStarting,
					},
					discordgo.Button{
						Label:    truncate(joinLabel, 80),
						Style:    discordgo.SecondaryButton,
						CustomID: customIDJoinPrefix + inst.Slug,
					},
				},
			})
		}
		return rows
	}

	// More than 5 servers: pack 2 servers (4 buttons) per row, up to 5 rows (10 servers).
	for i := 0; i < len(instances) && len(rows) < maxRows; i += 2 {
		btns := make([]discordgo.MessageComponent, 0, 4)
		for j := i; j < i+2 && j < len(instances); j++ {
			inst := instances[j]
			btns = append(btns,
				discordgo.Button{
					Label:    truncate("▶ Wake "+inst.Slug, 80),
					Style:    discordgo.SuccessButton,
					CustomID: customIDWakePrefix + inst.Slug,
					Disabled: inst.Status == core.StatusRunning || inst.Status == core.StatusStarting,
				},
				discordgo.Button{
					Label:    truncate("📋 Join "+inst.Slug, 80),
					Style:    discordgo.SecondaryButton,
					CustomID: customIDJoinPrefix + inst.Slug,
				},
			)
		}
		rows = append(rows, discordgo.ActionsRow{Components: btns})
	}
	return rows
}

func (b *Bot) buildJoinCardEmbed(ctx context.Context, svc *core.Service, inst *core.Instance) *discordgo.MessageEmbed {
	address := resolveJoinAddress(ctx, svc, inst.HostID)
	portStr := resolvePublicGamePort(ctx, svc, inst.ID)
	connectStr := address
	if portStr != "" {
		connectStr = fmt.Sprintf("%s:%s", address, portStr)
	}

	cfg := decodeJSONMap(inst.ConfigJSON)
	env := decodeJSONMap(inst.EnvJSON)

	version := firstNonEmptyStr(inst.CurrentVersion, cfg["VERSION"], env["VERSION"], "latest")
	modpack := firstNonEmptyStr(cfg["MODPACK"], env["MODPACK"])

	fields := []*discordgo.MessageEmbedField{
		{
			Name:   "Server",
			Value:  inst.DisplayName,
			Inline: true,
		},
		{
			Name:   "Game",
			Value:  inst.GameID,
			Inline: true,
		},
		{
			Name:   "Status",
			Value:  formatStatusLabel(inst.Status),
			Inline: true,
		},
		{
			Name:   "Address",
			Value:  fmt.Sprintf("`%s`", connectStr),
			Inline: true,
		},
		{
			Name:   "Version",
			Value:  fmt.Sprintf("`%s`", version),
			Inline: true,
		},
	}
	if portStr != "" {
		fields = append(fields, &discordgo.MessageEmbedField{
			Name:   "Port",
			Value:  fmt.Sprintf("`%s`", portStr),
			Inline: true,
		})
	}
	if modpack != "" {
		fields = append(fields, &discordgo.MessageEmbedField{
			Name:   "Modpack",
			Value:  modpack,
			Inline: false,
		})
	}
	if strings.EqualFold(inst.GameID, "dragonwilds") {
		worldName := firstNonEmptyStr(cfg["DefaultWorldName"], cfg["SERVER_NAME"], inst.DisplayName)
		fields = append(fields, &discordgo.MessageEmbedField{
			Name:   "How to Join (Dragonwilds)",
			Value:  fmt.Sprintf("In RuneScape: Dragonwilds, search the in-game server list for **%s** (world/server name) to connect.", worldName),
			Inline: false,
		})
	}

	return &discordgo.MessageEmbed{
		Title:       fmt.Sprintf("Join Info: %s", inst.DisplayName),
		Description: fmt.Sprintf("Connection details for `%s`", inst.Slug),
		Color:       0x3498db,
		Fields:      fields,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}
}

func buildNotificationMessage(cfg BotConfig, event core.NotificationEvent) *discordgo.MessageSend {
	var content string
	var allowed *discordgo.MessageAllowedMentions
	if strings.TrimSpace(cfg.AdminRoleID) != "" {
		content = fmt.Sprintf("<@&%s>", cfg.AdminRoleID)
		allowed = &discordgo.MessageAllowedMentions{
			Roles: []string{cfg.AdminRoleID},
		}
	}

	color := 0x3498db
	switch event.Severity {
	case core.SeverityCritical:
		color = 0xe74c3c
	case core.SeverityWarning:
		color = 0xf39c12
	}

	title := strings.TrimSpace(event.Title)
	if title == "" {
		switch event.Type {
		case "rollback_alert":
			title = "Auto-Rollback Alert"
		case "disk_warning":
			title = "Disk Space Warning"
		case "update_available":
			title = "Server Update Available"
		default:
			title = "RealmKeep Alert"
		}
	}

	fields := make([]*discordgo.MessageEmbedField, 0, len(event.Fields)+4)
	if len(event.Fields) > 0 {
		keys := make([]string, 0, len(event.Fields))
		for k := range event.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(fields) >= 20 {
				break
			}
			fields = append(fields, &discordgo.MessageEmbedField{
				Name:   truncate(k, 256),
				Value:  truncate(fallbackStr(event.Fields[k], "-"), 1024),
				Inline: true,
			})
		}
	}

	if event.Diagnosis != nil {
		d := event.Diagnosis
		diagTitle := d.Title
		if d.Code != "" {
			diagTitle = fmt.Sprintf("[%s] %s", d.Code, d.Title)
		}
		fields = append(fields, &discordgo.MessageEmbedField{
			Name:   "Diagnosis",
			Value:  truncate(diagTitle, 1024),
			Inline: false,
		})
		if d.Summary != "" {
			fields = append(fields, &discordgo.MessageEmbedField{
				Name:   "Summary",
				Value:  truncate(d.Summary, 1024),
				Inline: false,
			})
		}
		if d.Suggestion != "" {
			fields = append(fields, &discordgo.MessageEmbedField{
				Name:   "Suggested Action",
				Value:  truncate(d.Suggestion, 1024),
				Inline: false,
			})
		}
		if len(d.LogTail) > 0 {
			joined := strings.Join(d.LogTail, "\n")
			tailBlock := fmt.Sprintf("```\n%s\n```", truncate(joined, 1000))
			fields = append(fields, &discordgo.MessageEmbedField{
				Name:   "Log Tail",
				Value:  truncate(tailBlock, 1024),
				Inline: false,
			})
		}
	}

	ts := event.OccurredAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	embed := &discordgo.MessageEmbed{
		Title:       truncate(title, 256),
		Description: truncate(event.Message, 4096),
		Color:       color,
		Fields:      fields,
		Timestamp:   ts.UTC().Format(time.RFC3339),
	}

	return &discordgo.MessageSend{
		Content:         content,
		Embeds:          []*discordgo.MessageEmbed{embed},
		AllowedMentions: allowed,
	}
}

func resolveJoinAddress(ctx context.Context, svc *core.Service, hostID string) string {
	if svc == nil {
		return "localhost"
	}
	if s, err := svc.GetSetting(ctx, "network.ddns_domain"); err == nil && s != nil && strings.TrimSpace(s.Value) != "" {
		return strings.TrimSpace(s.Value)
	}
	if s, err := svc.GetSetting(ctx, "network.tailscale_ip"); err == nil && s != nil && strings.TrimSpace(s.Value) != "" {
		return strings.TrimSpace(s.Value)
	}
	if host, err := svc.Store().GetHost(ctx, hostID); err == nil && host != nil {
		if ip := extractHostIP(host.ProfileJSON); ip != "" {
			return ip
		}
		if strings.TrimSpace(host.Hostname) != "" {
			return strings.TrimSpace(host.Hostname)
		}
	}
	return "localhost"
}

func resolvePublicGamePort(ctx context.Context, svc *core.Service, instanceID string) string {
	if svc == nil {
		return ""
	}
	ports, err := svc.Store().ListInstancePorts(ctx, instanceID)
	if err != nil || len(ports) == 0 {
		return ""
	}
	var fallback *core.PortAllocation
	for i := range ports {
		p := &ports[i]
		if p.BindAddr == "127.0.0.1" {
			continue
		}
		if strings.EqualFold(p.Purpose, "game") {
			return fmt.Sprintf("%d", p.HostPort)
		}
		if fallback == nil {
			fallback = p
		}
	}
	if fallback != nil {
		return fmt.Sprintf("%d", fallback.HostPort)
	}
	return ""
}

func extractHostIP(profileJSON string) string {
	if strings.TrimSpace(profileJSON) == "" {
		return ""
	}
	var prof core.HostProfile
	if err := json.Unmarshal([]byte(profileJSON), &prof); err != nil {
		return ""
	}
	for _, nic := range prof.Interfaces {
		if !nic.IsUp {
			continue
		}
		for _, raw := range nic.Addresses {
			ipStr := raw
			if idx := strings.IndexByte(raw, '/'); idx != -1 {
				ipStr = raw[:idx]
			}
			ip := net.ParseIP(strings.TrimSpace(ipStr))
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				return ip4.String()
			}
		}
	}
	return ""
}

func computeTotalUsableRAM(hosts []core.Host) int64 {
	var total int64
	for _, h := range hosts {
		if h.RAMTotalMB <= 0 {
			continue
		}
		reserve := int64(2048)
		if h.RAMTotalMB <= 8192 {
			reserve = 1536
		}
		usable := h.RAMTotalMB - reserve
		if usable > 0 {
			total += usable
		}
	}
	return total
}

func isRAMConsuming(st core.InstanceStatus) bool {
	switch st {
	case core.StatusRunning, core.StatusStarting, core.StatusUpdating, core.StatusRollingBack:
		return true
	default:
		return false
	}
}

func formatStatusLabel(st core.InstanceStatus) string {
	switch st {
	case core.StatusRunning:
		return "🟢 Online"
	case core.StatusStopped:
		return "🌙 Sleeping"
	case core.StatusCrashed:
		return "🔴 Crashed"
	case core.StatusStarting:
		return "🟡 Starting"
	case core.StatusUpdating:
		return "🔄 Updating"
	case core.StatusRollingBack:
		return "⏪ Rolling Back"
	default:
		return string(st)
	}
}

func decodeJSONMap(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func fallbackStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
