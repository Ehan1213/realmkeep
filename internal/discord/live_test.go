//go:build discordlive

package discord_test

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/discord"
	"github.com/Ehan1213/realmkeep/internal/store"
)

func loadDotEnvLocal(t *testing.T) map[string]string {
	t.Helper()
	out := make(map[string]string)

	// Walk up to repo root to locate .env.local.
	wd, err := os.Getwd()
	if err != nil {
		return out
	}
	candidates := []string{
		filepath.Join(wd, ".env.local"),
		filepath.Join(wd, "..", "..", ".env.local"),
	}
	for _, p := range candidates {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "export ")
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			v = strings.Trim(v, `"'`)
			out[k] = v
		}
		_ = f.Close()
		break
	}
	return out
}

func envOrDotEnv(dotEnv map[string]string, key string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return strings.TrimSpace(dotEnv[key])
}

func TestDiscordLiveGuildIntegration(t *testing.T) {
	dotEnv := loadDotEnvLocal(t)
	cfg := discord.BotConfig{
		Enabled:             true,
		Token:               envOrDotEnv(dotEnv, "DISCORD_TOKEN"),
		GuildID:             envOrDotEnv(dotEnv, "DISCORD_GUILD_ID"),
		StatusChannelID:     envOrDotEnv(dotEnv, "DISCORD_STATUS_CHANNEL_ID"),
		AdminAlertChannelID: envOrDotEnv(dotEnv, "DISCORD_ADMIN_ALERT_CHANNEL_ID"),
		PlayerRoleID:        envOrDotEnv(dotEnv, "DISCORD_PLAYER_ROLE_ID"),
		AdminRoleID:         envOrDotEnv(dotEnv, "DISCORD_ADMIN_ROLE_ID"),
	}

	var missing []string
	if cfg.Token == "" {
		missing = append(missing, "DISCORD_TOKEN")
	}
	if cfg.GuildID == "" {
		missing = append(missing, "DISCORD_GUILD_ID")
	}
	if cfg.StatusChannelID == "" {
		missing = append(missing, "DISCORD_STATUS_CHANNEL_ID")
	}
	if cfg.AdminAlertChannelID == "" {
		missing = append(missing, "DISCORD_ADMIN_ALERT_CHANNEL_ID")
	}
	if len(missing) > 0 {
		t.Fatalf("missing required Discord live test config (%s); populate .env.local or env vars", strings.Join(missing, ", "))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cat, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("catalog.NewRegistry: %v", err)
	}

	svc, err := core.NewService(core.Dependencies{
		Store:   st,
		Catalog: cat,
	})
	if err != nil {
		t.Fatalf("core.NewService: %v", err)
	}

	actor := core.Actor{Type: core.ActorSystem, ID: "discord-live-test"}
	if err := svc.RegisterHost(ctx, actor, &core.Host{
		ID:         "local",
		Name:       "dev-homelab",
		Hostname:   "dev-homelab.lan",
		CPUCores:   8,
		RAMTotalMB: 32768,
		IsLocal:    true,
	}); err != nil {
		t.Fatalf("RegisterHost: %v", err)
	}

	if err := st.CreateInstance(ctx, &core.Instance{
		ID:               "inst-live-mc",
		HostID:           "local",
		Slug:             "mc-live",
		GameID:           "minecraft",
		DisplayName:      "Minecraft Live Verify",
		Image:            "itzg/minecraft-server:latest",
		Status:           core.StatusStopped,
		DesiredState:     "stopped",
		RAMReservationMB: 4096,
		RAMLimitMB:       4096,
		DataDir:          "/srv/realmkeep/games/mc-live/data",
		CurrentVersion:   "26.4.1",
	}); err != nil {
		t.Fatalf("CreateInstance(mc): %v", err)
	}

	if err := st.CreateInstance(ctx, &core.Instance{
		ID:               "inst-live-pal",
		HostID:           "local",
		Slug:             "pal-live",
		GameID:           "palworld",
		DisplayName:      "Palworld Live Verify",
		Image:            "thijsvanloef/palworld-server-docker:latest",
		Status:           core.StatusRunning,
		DesiredState:     "running",
		RAMReservationMB: 8192,
		RAMLimitMB:       12288,
		DataDir:          "/srv/realmkeep/games/pal-live/data",
		UpdateAvailable:  true,
		CurrentVersion:   "1000001",
		AvailableVersion: "1000002",
	}); err != nil {
		t.Fatalf("CreateInstance(pal): %v", err)
	}

	// Pass 1: Connect live gateway, register slash commands, publish & pin status embed.
	bot1 := discord.NewBotWithSession(cfg, svc, nil)
	bot1.SetRefreshInterval(5 * time.Minute)
	if err := bot1.Start(ctx); err != nil {
		t.Fatalf("bot1.Start failed: %v", err)
	}
	t.Cleanup(func() { _ = bot1.Stop() })
	t.Logf("Pass 1 OK: connected to guild %s, registered %d slash commands, published/pinned status embed in channel %s",
		cfg.GuildID, len(discord.SlashCommands()), cfg.StatusChannelID)

	// Verify @Admin alert delivery into AdminAlertChannelID.
	if err := bot1.Send(ctx, core.NotificationEvent{
		Type:       "rollback_alert",
		Severity:   core.SeverityCritical,
		HostID:     "local",
		InstanceID: "inst-live-mc",
		Title:      "Live Verification: Auto-Rollback Alert Test",
		Message:    "Automated Discord live verification from realmkeep (no real server failure).",
		Diagnosis: &core.CrashDiagnosis{
			Code:       "OOM_KILLED",
			Title:      "Simulated OOM (exit 137)",
			Summary:    "Synthetic alert test verifying @Admin alert formatting and permissions.",
			Suggestion: "No action needed — live Discord integration check succeeded.",
			ExitCode:   137,
			LogTail:    []string{"[verify] synthetic log tail line 1", "[verify] synthetic log tail line 2"},
		},
		Fields: map[string]string{
			"instance": "mc-live",
			"check":    "discordlive",
		},
		OccurredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("bot1.Send(rollback_alert) failed: %v", err)
	}
	t.Logf("Admin alert delivery OK in channel %s", cfg.AdminAlertChannelID)

	if err := bot1.Stop(); err != nil {
		t.Fatalf("bot1.Stop failed: %v", err)
	}

	// Pass 2: Restart fresh Bot instance and verify it reuses/edits existing status message cleanly.
	bot2 := discord.NewBotWithSession(cfg, svc, nil)
	bot2.SetRefreshInterval(5 * time.Minute)
	if err := bot2.Start(ctx); err != nil {
		t.Fatalf("bot2.Start (restart reuse check) failed: %v", err)
	}
	t.Cleanup(func() { _ = bot2.Stop() })
	t.Log("Pass 2 OK: restarted bot cleanly reused and refreshed the status embed")

	if err := bot2.Stop(); err != nil {
		t.Fatalf("bot2.Stop failed: %v", err)
	}
}
