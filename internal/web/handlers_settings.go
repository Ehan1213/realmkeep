package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/mcp"
)

type discordConfigView struct {
	Enabled             bool   `json:"enabled"`
	Token               string `json:"token"`
	GuildID             string `json:"guild_id"`
	StatusChannelID     string `json:"status_channel_id"`
	AdminAlertChannelID string `json:"admin_alert_channel_id"`
	PlayerRoleID        string `json:"player_role_id"`
	AdminRoleID         string `json:"admin_role_id"`
}

type settingsPageData struct {
	basePageData
	Discord                 discordConfigView
	DiscordTokenDisplay     string
	RetentionCount          string
	BackupScheduleEnabled   bool
	BackupScheduleHour      int
	BackupLastScheduledDate string
	BackupHours             []int
	DiskWarnPercent         string
	DiskMinFreePercent      string
	VerboseTracing          bool
	BotStatus               *BotStatus

	MCPEnabled           bool
	MCPMode              string
	MCPTokenConfigured   bool
	MCPNewToken          string
	MCPEndpointURL       string
	MCPTokenForSnippet   string
	MCPSkillsConfigured  bool
	MCPSkillsInstalled   bool
	MCPSkillsVersion     string
	MCPSkillsPath        string
	MCPSkillsFileCount   int
	MCPClaudeDesktopJSON string
	MCPClaudeCodeCmd     string
	MCPCursorJSON        string
	MCPGenericJSON       string
}

func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	data := s.buildSettingsData(r)
	s.render(w, http.StatusOK, "settings.html", data)
}

func (s *Server) buildSettingsData(r *http.Request) settingsPageData {
	ctx := r.Context()
	hours := make([]int, 24)
	for i := range hours {
		hours[i] = i
	}
	data := settingsPageData{
		basePageData:          s.baseData(r, "settings", true),
		RetentionCount:        "10",
		BackupScheduleEnabled: true,
		BackupScheduleHour:    4,
		BackupHours:           hours,
		DiskWarnPercent:       "85",
		DiskMinFreePercent:    "10",
	}

	if raw := s.getSettingValue(ctx, "discord.config_json"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &data.Discord)
		if data.Discord.Token != "" && data.Discord.Token != config.RedactedPlaceholder {
			data.DiscordTokenDisplay = config.RedactedPlaceholder
		}
	}
	if v := strings.TrimSpace(s.getSettingValue(ctx, "backup.retention_count")); v != "" {
		data.RetentionCount = v
	}
	if v := strings.TrimSpace(s.getSettingValue(ctx, "backup.schedule_enabled")); v != "" {
		data.BackupScheduleEnabled = parseFormBool(v)
	}
	if v := strings.TrimSpace(s.getSettingValue(ctx, "backup.schedule_hour")); v != "" {
		if h, err := strconv.Atoi(v); err == nil && h >= 0 && h <= 23 {
			data.BackupScheduleHour = h
		}
	}
	data.BackupLastScheduledDate = strings.TrimSpace(s.getSettingValue(ctx, "backup.last_scheduled_date"))
	if v := strings.TrimSpace(s.getSettingValue(ctx, "disk.warn_percent")); v != "" {
		data.DiskWarnPercent = v
	}
	if v := strings.TrimSpace(s.getSettingValue(ctx, "disk.min_free_percent")); v != "" {
		data.DiskMinFreePercent = v
	}
	if s.svc != nil && s.svc.TraceStore() != nil {
		data.VerboseTracing = s.svc.VerboseTracing()
	} else if v := strings.TrimSpace(s.getSettingValue(ctx, "logging.verbose")); v != "" {
		data.VerboseTracing = parseFormBool(v)
	}
	data.BotStatus = s.currentBotStatus()

	// MCP Server & Skills state.
	data.MCPEnabled = strings.EqualFold(strings.TrimSpace(s.getSettingValue(ctx, mcp.SettingEnabled)), "true")
	data.MCPMode = mcp.NormalizeMode(s.getSettingValue(ctx, mcp.SettingMode))
	data.MCPTokenConfigured = strings.TrimSpace(s.getSettingValue(ctx, mcp.SettingTokenHash)) != ""
	data.MCPNewToken = s.consumePendingMCPToken()
	data.MCPEndpointURL = mcpEndpointURL(r)

	tokenForSnippet := "<YOUR_MCP_TOKEN>"
	if data.MCPNewToken != "" {
		tokenForSnippet = data.MCPNewToken
	}
	data.MCPTokenForSnippet = tokenForSnippet

	if s.deps.Skills != nil {
		data.MCPSkillsConfigured = true
		info := s.deps.Skills.Status()
		data.MCPSkillsInstalled = info.Installed
		data.MCPSkillsVersion = info.Version
		data.MCPSkillsPath = info.Path
		data.MCPSkillsFileCount = len(info.Files)
	} else {
		data.MCPSkillsInstalled = strings.EqualFold(strings.TrimSpace(s.getSettingValue(ctx, mcp.SettingSkillsInstalled)), "true")
	}
	if data.MCPSkillsVersion == "" {
		data.MCPSkillsVersion = strings.TrimSpace(s.getSettingValue(ctx, mcp.SettingSkillsVersion))
	}
	if data.MCPSkillsPath == "" {
		data.MCPSkillsPath = "/srv/realmkeep/skills"
	}

	data.MCPClaudeDesktopJSON = buildMCPClientJSON(data.MCPEndpointURL, tokenForSnippet, false)
	data.MCPClaudeCodeCmd = fmt.Sprintf(`claude mcp add --transport http realmkeep %s --header "Authorization: Bearer %s"`, data.MCPEndpointURL, tokenForSnippet)
	data.MCPCursorJSON = buildMCPClientJSON(data.MCPEndpointURL, tokenForSnippet, false)
	data.MCPGenericJSON = buildMCPClientJSON(data.MCPEndpointURL, tokenForSnippet, true)
	return data
}

func (s *Server) setPendingMCPToken(token string) {
	s.mu.Lock()
	s.pendingMCPToken = token
	s.mu.Unlock()
}

func (s *Server) consumePendingMCPToken() string {
	s.mu.Lock()
	tok := s.pendingMCPToken
	s.pendingMCPToken = ""
	s.mu.Unlock()
	return tok
}

func mcpEndpointURL(r *http.Request) string {
	scheme := "http"
	if isHTTPSRequest(r) {
		scheme = "https"
	}
	host := ""
	if r != nil {
		host = strings.TrimSpace(r.Host)
	}
	if host == "" {
		host = "realmkeep.local:8080"
	}
	return fmt.Sprintf("%s://%s/mcp", scheme, host)
}

func buildMCPClientJSON(endpointURL, token string, includeType bool) string {
	entry := map[string]any{
		"url": endpointURL,
		"headers": map[string]string{
			"Authorization": "Bearer " + token,
		},
	}
	if includeType {
		entry["type"] = "http"
	}
	doc := map[string]any{
		"mcpServers": map[string]any{
			"realmkeep": entry,
		},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(b)
}

func (s *Server) handleSettingsMCPPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Invalid MCP settings form"
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}

	enabled := parseFormBool(r.FormValue("mcp_enabled"))
	enabledVal := "false"
	if enabled {
		enabledVal = "true"
	}
	mode := mcp.NormalizeMode(r.FormValue("mcp_mode"))

	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   mcp.SettingEnabled,
		Value: enabledVal,
	}); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Failed to save MCP enabled setting: " + err.Error()
		s.render(w, http.StatusInternalServerError, "settings.html", data)
		return
	}
	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   mcp.SettingMode,
		Value: mode,
	}); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Failed to save MCP mode setting: " + err.Error()
		s.render(w, http.StatusInternalServerError, "settings.html", data)
		return
	}

	tokenGenerated := false
	var generatedToken string
	if enabled && strings.TrimSpace(s.getSettingValue(ctx, mcp.SettingTokenHash)) == "" {
		tok, err := mcp.RotateToken(ctx, s.svc, webActor())
		if err != nil {
			if wantsJSON(r) {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			data := s.buildSettingsData(r)
			data.FlashError = "MCP settings saved, but failed to generate bearer token: " + err.Error()
			s.render(w, http.StatusInternalServerError, "settings.html", data)
			return
		}
		tokenGenerated = true
		generatedToken = tok
	}

	s.svc.RecordTrace(core.TraceEvent{
		Source:  "web",
		Event:   "settings.mcp_updated",
		Level:   core.TraceLevelInfo,
		ActorID: webActor().ID,
		Status:  "ok",
		Message: "updated MCP server settings via web UI",
		Fields: map[string]string{
			"mcp_enabled":     enabledVal,
			"mcp_mode":        mode,
			"token_generated": strconv.FormatBool(tokenGenerated),
		},
	})

	if wantsJSON(r) {
		resp := map[string]any{
			"enabled":         enabled,
			"mode":            mode,
			"token_generated": tokenGenerated,
		}
		if tokenGenerated {
			resp["token"] = generatedToken
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	msg := "MCP settings saved"
	if tokenGenerated {
		s.setPendingMCPToken(generatedToken)
		msg = "MCP server enabled and bearer token generated"
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleSettingsMCPTokenPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	plaintext, err := mcp.RotateToken(ctx, s.svc, webActor())
	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildSettingsData(r)
		data.FlashError = "Failed to generate MCP bearer token: " + err.Error()
		s.render(w, http.StatusInternalServerError, "settings.html", data)
		return
	}

	s.svc.RecordTrace(core.TraceEvent{
		Source:  "web",
		Event:   "settings.mcp_token_rotated",
		Level:   core.TraceLevelInfo,
		ActorID: webActor().ID,
		Status:  "ok",
		Message: "rotated MCP bearer token via web UI",
	})

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"token": plaintext})
		return
	}

	s.setPendingMCPToken(plaintext)
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("MCP bearer token generated. Copy it now — it will not be shown again."), http.StatusSeeOther)
}

func (s *Server) handleSettingsMCPSkillsPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.Skills == nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "skills manager not configured"})
			return
		}
		data := s.buildSettingsData(r)
		data.FlashError = "Skills manager is not configured in this daemon"
		s.render(w, http.StatusNotImplemented, "settings.html", data)
		return
	}

	info, err := s.deps.Skills.Install(ctx)
	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildSettingsData(r)
		data.FlashError = "Skills pack install failed: " + err.Error()
		s.render(w, http.StatusUnprocessableEntity, "settings.html", data)
		return
	}

	_ = s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   mcp.SettingSkillsRequested,
		Value: "true",
	})
	_ = s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   mcp.SettingSkillsInstalled,
		Value: "true",
	})
	if info != nil && strings.TrimSpace(info.Version) != "" {
		_ = s.svc.SetSetting(ctx, webActor(), core.Setting{
			Key:   mcp.SettingSkillsVersion,
			Value: strings.TrimSpace(info.Version),
		})
	}

	fileCount := 0
	if info != nil {
		fileCount = len(info.Files)
	}
	s.svc.RecordTrace(core.TraceEvent{
		Source:  "web",
		Event:   "settings.mcp_skills_installed",
		Level:   core.TraceLevelInfo,
		ActorID: webActor().ID,
		Status:  "ok",
		Message: fmt.Sprintf("installed MCP skills pack (%d files)", fileCount),
		Fields: map[string]string{
			"files": strconv.Itoa(fileCount),
		},
	})

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, info)
		return
	}
	msg := fmt.Sprintf("Skills pack installed (%d files)", fileCount)
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleSettingsPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Invalid settings form"
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}

	var existingDiscord discordConfigView
	if raw := s.getSettingValue(ctx, "discord.config_json"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &existingDiscord)
	}

	token := strings.TrimSpace(r.FormValue("discord_token"))
	if token == "" || token == config.RedactedPlaceholder {
		token = existingDiscord.Token
	}

	cfg := discordConfigView{
		Enabled:             parseFormBool(r.FormValue("discord_enabled")),
		Token:               token,
		GuildID:             strings.TrimSpace(r.FormValue("discord_guild_id")),
		StatusChannelID:     strings.TrimSpace(r.FormValue("discord_status_channel_id")),
		AdminAlertChannelID: strings.TrimSpace(r.FormValue("discord_admin_alert_channel_id")),
		PlayerRoleID:        strings.TrimSpace(r.FormValue("discord_player_role_id")),
		AdminRoleID:         strings.TrimSpace(r.FormValue("discord_admin_role_id")),
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusInternalServerError, "settings.html", data)
		return
	}

	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:       "discord.config_json",
		Value:     string(cfgBytes),
		Encrypted: true,
	}); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusInternalServerError, "settings.html", data)
		return
	}

	if v := strings.TrimSpace(r.FormValue("backup_retention_count")); v != "" {
		if n, convErr := strconv.Atoi(v); convErr != nil || n < 1 {
			data := s.buildSettingsData(r)
			data.FlashError = "Backup retention count must be >= 1"
			s.render(w, http.StatusBadRequest, "settings.html", data)
			return
		}
		if err := s.svc.SetSetting(ctx, webActor(), core.Setting{Key: "backup.retention_count", Value: v}); err != nil {
			data := s.buildSettingsData(r)
			data.FlashError = "Failed to save backup retention count: " + err.Error()
			s.render(w, http.StatusInternalServerError, "settings.html", data)
			return
		}
	}
	schedEnabled := "false"
	if parseFormBool(r.FormValue("backup_schedule_enabled")) {
		schedEnabled = "true"
	}
	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{Key: "backup.schedule_enabled", Value: schedEnabled}); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Failed to save daily backup schedule toggle: " + err.Error()
		s.render(w, http.StatusInternalServerError, "settings.html", data)
		return
	}
	if v := strings.TrimSpace(r.FormValue("backup_schedule_hour")); v != "" {
		if h, convErr := strconv.Atoi(v); convErr != nil || h < 0 || h > 23 {
			data := s.buildSettingsData(r)
			data.FlashError = "Daily backup hour must be between 0 and 23"
			s.render(w, http.StatusBadRequest, "settings.html", data)
			return
		}
		if err := s.svc.SetSetting(ctx, webActor(), core.Setting{Key: "backup.schedule_hour", Value: v}); err != nil {
			data := s.buildSettingsData(r)
			data.FlashError = "Failed to save daily backup hour: " + err.Error()
			s.render(w, http.StatusInternalServerError, "settings.html", data)
			return
		}
	}
	if v := strings.TrimSpace(r.FormValue("disk_warn_percent")); v != "" {
		if n, convErr := strconv.ParseFloat(v, 64); convErr != nil || n <= 0 || n > 100 {
			data := s.buildSettingsData(r)
			data.FlashError = "Disk warn percent must be between 1 and 100"
			s.render(w, http.StatusBadRequest, "settings.html", data)
			return
		}
		if err := s.svc.SetSetting(ctx, webActor(), core.Setting{Key: "disk.warn_percent", Value: v}); err != nil {
			data := s.buildSettingsData(r)
			data.FlashError = "Failed to save disk warn percent: " + err.Error()
			s.render(w, http.StatusInternalServerError, "settings.html", data)
			return
		}
	}
	if v := strings.TrimSpace(r.FormValue("disk_min_free_percent")); v != "" {
		if n, convErr := strconv.ParseFloat(v, 64); convErr != nil || n < 0 || n > 100 {
			data := s.buildSettingsData(r)
			data.FlashError = "Minimum free disk percent must be between 0 and 100"
			s.render(w, http.StatusBadRequest, "settings.html", data)
			return
		}
		if err := s.svc.SetSetting(ctx, webActor(), core.Setting{Key: "disk.min_free_percent", Value: v}); err != nil {
			data := s.buildSettingsData(r)
			data.FlashError = "Failed to save minimum free disk percent: " + err.Error()
			s.render(w, http.StatusInternalServerError, "settings.html", data)
			return
		}
	}

	verbose := parseFormBool(r.FormValue("logging_verbose"))
	verboseVal := "false"
	if verbose {
		verboseVal = "true"
	}
	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   "logging.verbose",
		Value: verboseVal,
	}); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusInternalServerError, "settings.html", data)
		return
	}
	s.svc.SetVerboseTracing(verbose)

	s.svc.RecordTrace(core.TraceEvent{
		Source:  "web",
		Event:   "settings.updated",
		Level:   core.TraceLevelInfo,
		ActorID: webActor().ID,
		Status:  "ok",
		Message: "updated settings via web UI",
		Fields: map[string]string{
			"discord_enabled": strconv.FormatBool(cfg.Enabled),
			"logging_verbose": verboseVal,
		},
	})

	if s.deps.BotRestartFunc != nil {
		if err := s.deps.BotRestartFunc(ctx); err != nil {
			data := s.buildSettingsData(r)
			data.FlashError = "Settings saved, but Discord bot restart failed: " + err.Error()
			s.render(w, http.StatusUnprocessableEntity, "settings.html", data)
			return
		}
	}

	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("Settings saved"), http.StatusSeeOther)
}

func (s *Server) handleSettingsExportPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Invalid export form"
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}

	includeSecrets := parseFormBool(r.FormValue("include_secrets"))
	passphrase := r.FormValue("passphrase")
	hostID := ""
	if h, err := s.resolveHost(ctx); err == nil && h != nil {
		hostID = h.ID
	}

	raw, err := config.ExportYAML(ctx, s.svc.Store(), hostID, config.ExportOptions{
		IncludeSecrets: includeSecrets,
		Passphrase:     passphrase,
	})
	if err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusUnprocessableEntity, "settings.html", data)
		return
	}

	filename := "realmkeep.yaml"
	contentType := "application/x-yaml; charset=utf-8"
	if passphrase != "" {
		filename = "realmkeep.yaml.age"
		contentType = "text/plain; charset=utf-8"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleSettingsImportPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, maxYAMLImportBytes)

	if err := r.ParseMultipartForm(4 << 20); err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Failed to parse import upload: " + err.Error()
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, _, err := openFirstMultipartFile(r, "file", "config_file")
	if err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxYAMLImportBytes+1))
	if err != nil {
		data := s.buildSettingsData(r)
		data.FlashError = "Read import file: " + err.Error()
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}
	if int64(len(raw)) > maxYAMLImportBytes {
		data := s.buildSettingsData(r)
		data.FlashError = "Import file exceeds size limit"
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}

	passphrase := r.FormValue("passphrase")
	res, err := config.ImportYAML(ctx, s.svc, webActor(), raw, passphrase)
	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildSettingsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusBadRequest, "settings.html", data)
		return
	}

	if v := strings.TrimSpace(s.getSettingValue(ctx, "logging.verbose")); v != "" {
		s.svc.SetVerboseTracing(parseFormBool(v))
	}

	var botReloadErr error
	if s.deps.BotRestartFunc != nil {
		botReloadErr = s.deps.BotRestartFunc(ctx)
	}

	s.svc.RecordTrace(core.TraceEvent{
		Source:  "web",
		Event:   "settings.imported",
		Level:   core.TraceLevelInfo,
		HostID:  res.HostID,
		ActorID: webActor().ID,
		Status:  "ok",
		Message: fmt.Sprintf("imported configuration for host %s", res.HostID),
		Fields: map[string]string{
			"settings_restored":  strconv.Itoa(res.SettingsRestored),
			"instances_deployed": strconv.Itoa(len(res.InstancesDeployed)),
			"instances_skipped":  strconv.Itoa(len(res.InstancesSkipped)),
		},
	})

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, res)
		return
	}
	if botReloadErr != nil {
		data := s.buildSettingsData(r)
		data.FlashError = fmt.Sprintf("Imported host %s, but Discord bot reload failed: %v", res.HostID, botReloadErr)
		s.render(w, http.StatusUnprocessableEntity, "settings.html", data)
		return
	}
	msg := fmt.Sprintf("Imported host %s (%d settings, %d deployed, %d skipped)",
		res.HostID, res.SettingsRestored, len(res.InstancesDeployed), len(res.InstancesSkipped))
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleSettingsSelfUpdatePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.SelfUpdateFunc == nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "self-update runner not configured"})
			return
		}
		data := s.buildSettingsData(r)
		data.FlashError = "Self-update runner is not configured in this daemon"
		s.render(w, http.StatusNotImplemented, "settings.html", data)
		return
	}

	if err := s.deps.SelfUpdateFunc(ctx); err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildSettingsData(r)
		data.FlashError = "Self-update failed: " + err.Error()
		s.render(w, http.StatusUnprocessableEntity, "settings.html", data)
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("Self-update completed"), http.StatusSeeOther)
}
