package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/bwmarrin/discordgo"
)

const (
	statusEmbedFooter          = "RealmKeep Status"
	statusQueryTimeout         = 1500 * time.Millisecond
	discordMaxMessageRunes     = 2000
	discordMaxEmbedTitleRunes  = 256
	discordMaxEmbedDescRunes   = 4096
	discordMaxEmbedFields      = 25
	discordMaxFieldNameRunes   = 256
	discordMaxFieldValueRunes  = 1024
	discordMaxButtonLabelRunes = 80
	discordMaxCustomIDBytes    = 100
	emptyEmbedFieldFallback    = "—"
)

func (b *Bot) buildStatusPayload(ctx context.Context, svc *core.Service) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	return b.buildStatusPayloadFiltered(ctx, svc, "", "")
}

func (b *Bot) buildFilteredStatusEmbed(ctx context.Context, svc *core.Service, filterSlug, traceID string) *discordgo.MessageEmbed {
	embed, _ := b.buildStatusPayloadFiltered(ctx, svc, filterSlug, traceID)
	return embed
}

func (b *Bot) buildStatusPayloadFiltered(ctx context.Context, svc *core.Service, filterSlug, traceID string) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	if ctx == nil {
		ctx = context.Background()
	}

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
	for _, inst := range filtered {
		if inst.Status == core.StatusRunning {
			anyRunning = true
		}
		if inst.Status == core.StatusCrashed {
			anyCrashed = true
		}
	}

	displayed := filtered
	if len(displayed) > discordMaxEmbedFields {
		displayed = filtered[:discordMaxEmbedFields]
	}

	playerTexts := b.queryRunningPlayersBounded(ctx, svc, displayed, traceID)

	fields := make([]*discordgo.MessageEmbedField, 0, len(displayed))
	for _, inst := range displayed {
		playerText := "0/0"
		if p, ok := playerTexts[inst.ID]; ok && p != "" {
			playerText = p
		}

		name := fmt.Sprintf("%s (%s)", fallbackStr(inst.DisplayName, inst.Slug), fallbackStr(inst.Slug, inst.ID))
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

		fields = append(fields, safeEmbedField(name, val, true))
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
	} else if len(filtered) > len(displayed) {
		desc += fmt.Sprintf("\nShowing first %d of %d servers.", len(displayed), len(filtered))
	}

	embed := &discordgo.MessageEmbed{
		Title:       truncate("RealmKeep Server Status", discordMaxEmbedTitleRunes),
		Description: truncate(desc, discordMaxEmbedDescRunes),
		Color:       color,
		Fields:      fields,
		Footer:      &discordgo.MessageEmbedFooter{Text: statusEmbedFooter},
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}

	components := buildStatusComponents(filtered)
	return embed, components
}

// queryRunningPlayersBounded queries player counts concurrently for all running instances
// under a strict 1.5s timeout so slow Docker stats / player queries cannot block status embeds.
func (b *Bot) queryRunningPlayersBounded(ctx context.Context, svc *core.Service, instances []core.Instance, traceID string) map[string]string {
	out := make(map[string]string)
	if svc == nil || len(instances) == 0 {
		return out
	}

	var running []core.Instance
	for _, inst := range instances {
		if inst.Status == core.StatusRunning {
			running = append(running, inst)
		}
	}
	if len(running) == 0 {
		return out
	}

	queryStart := time.Now()
	queryCtx, cancel := context.WithTimeout(ctx, statusQueryTimeout)
	defer cancel()

	var mu sync.Mutex
	results := make(map[string]string, len(running))
	var wg sync.WaitGroup

	for _, inst := range running {
		wg.Add(1)
		go func(instanceID string) {
			defer wg.Done()
			if _, _, _, ps, err := svc.GetInstanceStatus(queryCtx, instanceID); err == nil && ps != nil {
				mu.Lock()
				results[instanceID] = fmt.Sprintf("%d/%d", ps.Online, ps.Max)
				mu.Unlock()
			}
		}(inst.ID)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	timedOut := false
	select {
	case <-done:
	case <-queryCtx.Done():
		timedOut = true
	}

	mu.Lock()
	for k, v := range results {
		out[k] = v
	}
	responded := len(out)
	mu.Unlock()

	status := "ok"
	if timedOut {
		status = "timeout"
	}
	b.emitTrace(core.TraceEvent{
		TraceID:    traceID,
		Event:      "status.query",
		Level:      core.TraceLevelDebug,
		DurationMs: time.Since(queryStart).Milliseconds(),
		Status:     status,
		Message:    fmt.Sprintf("Queried player counts for %d running server(s)", len(running)),
		Fields: map[string]string{
			"running_count":   strconv.Itoa(len(running)),
			"responded_count": strconv.Itoa(responded),
			"timed_out":       strconv.FormatBool(timedOut),
		},
	})

	return out
}

func buildStatusComponents(instances []core.Instance) []discordgo.MessageComponent {
	if len(instances) == 0 {
		// Must be a non-nil empty slice: MessageEdit marshals a nil slice as
		// "components": null, which Discord treats as "leave unchanged" and
		// would leave stale Wake/Join buttons on the status message.
		return []discordgo.MessageComponent{}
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
						Label:    truncate(wakeLabel, discordMaxButtonLabelRunes),
						Style:    discordgo.SuccessButton,
						CustomID: capBytesUTF8(customIDWakePrefix+inst.Slug, discordMaxCustomIDBytes),
						Disabled: inst.Status == core.StatusRunning || inst.Status == core.StatusStarting,
					},
					discordgo.Button{
						Label:    truncate(joinLabel, discordMaxButtonLabelRunes),
						Style:    discordgo.SecondaryButton,
						CustomID: capBytesUTF8(customIDJoinPrefix+inst.Slug, discordMaxCustomIDBytes),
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
					Label:    truncate("▶ Wake "+inst.Slug, discordMaxButtonLabelRunes),
					Style:    discordgo.SuccessButton,
					CustomID: capBytesUTF8(customIDWakePrefix+inst.Slug, discordMaxCustomIDBytes),
					Disabled: inst.Status == core.StatusRunning || inst.Status == core.StatusStarting,
				},
				discordgo.Button{
					Label:    truncate("📋 Join "+inst.Slug, discordMaxButtonLabelRunes),
					Style:    discordgo.SecondaryButton,
					CustomID: capBytesUTF8(customIDJoinPrefix+inst.Slug, discordMaxCustomIDBytes),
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
		safeEmbedField("Server", inst.DisplayName, true),
		safeEmbedField("Game", inst.GameID, true),
		safeEmbedField("Status", formatStatusLabel(inst.Status), true),
		safeEmbedField("Address", fmt.Sprintf("`%s`", connectStr), true),
		safeEmbedField("Version", fmt.Sprintf("`%s`", version), true),
	}
	if portStr != "" {
		fields = append(fields, safeEmbedField("Port", fmt.Sprintf("`%s`", portStr), true))
	}
	if modpack != "" {
		fields = append(fields, safeEmbedField("Modpack", modpack, false))
	}
	if strings.EqualFold(inst.GameID, "dragonwilds") {
		worldName := firstNonEmptyStr(cfg["DefaultWorldName"], cfg["SERVER_NAME"], inst.DisplayName)
		fields = append(fields, safeEmbedField(
			"How to Join (Dragonwilds)",
			fmt.Sprintf("In RuneScape: Dragonwilds, search the in-game server list for **%s** (world/server name) to connect.", worldName),
			false,
		))
	}

	return &discordgo.MessageEmbed{
		Title:       truncate(fmt.Sprintf("Join Info: %s", fallbackStr(inst.DisplayName, inst.Slug)), discordMaxEmbedTitleRunes),
		Description: truncate(fmt.Sprintf("Connection details for `%s`", fallbackStr(inst.Slug, inst.ID)), discordMaxEmbedDescRunes),
		Color:       0x3498db,
		Fields:      fields,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}
}

func buildNotificationMessage(cfg BotConfig, event core.NotificationEvent) *discordgo.MessageSend {
	var content string
	var allowed *discordgo.MessageAllowedMentions
	adminRoleID := strings.TrimSpace(cfg.AdminRoleID)
	if adminRoleID != "" {
		content = fmt.Sprintf("<@&%s>", adminRoleID)
		allowed = &discordgo.MessageAllowedMentions{
			Roles: []string{adminRoleID},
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

	fields := make([]*discordgo.MessageEmbedField, 0, minInt(len(event.Fields)+4, discordMaxEmbedFields))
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
			fields = append(fields, safeEmbedField(k, event.Fields[k], true))
		}
	}

	if event.Diagnosis != nil {
		d := event.Diagnosis
		diagTitle := d.Title
		if d.Code != "" {
			diagTitle = fmt.Sprintf("[%s] %s", d.Code, d.Title)
		}
		if len(fields) < discordMaxEmbedFields {
			fields = append(fields, safeEmbedField("Diagnosis", diagTitle, false))
		}
		if d.Summary != "" && len(fields) < discordMaxEmbedFields {
			fields = append(fields, safeEmbedField("Summary", d.Summary, false))
		}
		if d.Suggestion != "" && len(fields) < discordMaxEmbedFields {
			fields = append(fields, safeEmbedField("Suggested Action", d.Suggestion, false))
		}
		if len(d.LogTail) > 0 && len(fields) < discordMaxEmbedFields {
			joined := strings.Join(d.LogTail, "\n")
			tailBlock := fmt.Sprintf("```\n%s\n```", truncate(joined, 1000))
			fields = append(fields, safeEmbedField("Log Tail", tailBlock, false))
		}
	}

	ts := event.OccurredAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	embed := &discordgo.MessageEmbed{
		Title:       truncate(title, discordMaxEmbedTitleRunes),
		Description: truncate(event.Message, discordMaxEmbedDescRunes),
		Color:       color,
		Fields:      fields,
		Timestamp:   ts.UTC().Format(time.RFC3339),
	}

	return &discordgo.MessageSend{
		Content:         truncate(content, discordMaxMessageRunes),
		Embeds:          []*discordgo.MessageEmbed{embed},
		AllowedMentions: allowed,
	}
}

func safeEmbedField(name, value string, inline bool) *discordgo.MessageEmbedField {
	n := fallbackStr(strings.TrimSpace(name), emptyEmbedFieldFallback)
	v := fallbackStr(strings.TrimSpace(value), emptyEmbedFieldFallback)
	return &discordgo.MessageEmbedField{
		Name:   truncate(n, discordMaxFieldNameRunes),
		Value:  truncate(v, discordMaxFieldValueRunes),
		Inline: inline,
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
		return fallbackStr(string(st), emptyEmbedFieldFallback)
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

// truncate limits s to at most maxRunes Unicode code points, never splitting a UTF-8 rune.
func truncate(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

// capBytesUTF8 truncates s to at most maxBytes bytes without splitting any multi-byte UTF-8 rune.
func capBytesUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
