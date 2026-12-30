package config_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age/armor"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/store"
	"gopkg.in/yaml.v3"
)

type stubDockerRunner struct {
	mu       sync.Mutex
	deployed map[string]core.DeployRequest
}

func newStubDockerRunner() *stubDockerRunner {
	return &stubDockerRunner{
		deployed: make(map[string]core.DeployRequest),
	}
}

func (d *stubDockerRunner) Deploy(_ context.Context, req core.DeployRequest) (*core.ContainerInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.MkdirAll(req.WorkDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, "compose.yml"), req.ComposeYAML, 0o640); err != nil {
		return nil, err
	}
	d.deployed[req.InstanceID] = req
	return &core.ContainerInfo{
		ID:          "ctr-" + req.InstanceID,
		Name:        "realmkeep-" + req.InstanceID,
		ImageDigest: "sha256:" + strings.Repeat("b", 64),
		State:       "created",
		Health:      "none",
	}, nil
}

func (d *stubDockerRunner) Start(_ context.Context, _ string) error                    { return nil }
func (d *stubDockerRunner) Stop(_ context.Context, _ string, _ time.Duration) error    { return nil }
func (d *stubDockerRunner) Restart(_ context.Context, _ string, _ time.Duration) error { return nil }
func (d *stubDockerRunner) Remove(_ context.Context, _ string, _ bool) error           { return nil }
func (d *stubDockerRunner) Inspect(_ context.Context, _ string) (*core.ContainerInfo, error) {
	return &core.ContainerInfo{State: "created"}, nil
}
func (d *stubDockerRunner) Stats(_ context.Context, _ string) (*core.ContainerStats, error) {
	return &core.ContainerStats{}, nil
}
func (d *stubDockerRunner) Logs(_ context.Context, _ string, _ core.LogOptions) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (d *stubDockerRunner) Exec(_ context.Context, _ string, _ []string) (*core.ExecResult, error) {
	return &core.ExecResult{}, nil
}
func (d *stubDockerRunner) PullImage(_ context.Context, _ string) (string, error) {
	return "sha256:" + strings.Repeat("b", 64), nil
}

func newTestService(t *testing.T) (*core.Service, *store.SQLiteStore, *stubDockerRunner) {
	t.Helper()
	ctx := context.Background()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("load catalog registry: %v", err)
	}

	docker := newStubDockerRunner()
	svc, err := core.NewService(core.Dependencies{
		Store:   st,
		Catalog: reg,
		Docker:  docker,
		ChownFunc: func(_ string, _, _ int) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("create core service: %v", err)
	}
	return svc, st, docker
}

func seedRichState(t *testing.T, svc *core.Service, dataRoot string) core.Actor {
	t.Helper()
	ctx := context.Background()
	actor := core.Actor{Type: core.ActorCLI, ID: "tester"}

	host := &core.Host{
		ID:          "host-main",
		Name:        "Homelab Box",
		Hostname:    "homelab.local",
		OSVersion:   "Ubuntu 24.04",
		CPUModel:    "AMD Ryzen 7",
		CPUCores:    16,
		RAMTotalMB:  32768,
		SwapTotalMB: 4096,
		DataPath:    filepath.Join(dataRoot, "games"),
		BackupPath:  filepath.Join(dataRoot, "backups"),
		IsLocal:     true,
	}
	if err := svc.RegisterHost(ctx, actor, host); err != nil {
		t.Fatalf("register host: %v", err)
	}

	discordCfg, _ := json.Marshal(map[string]any{
		"enabled":                true,
		"token":                  "discord-bot-super-secret",
		"guild_id":               "111222333",
		"status_channel_id":      "444555666",
		"admin_alert_channel_id": "777888999",
		"player_role_id":         "player-role",
		"admin_role_id":          "admin-role",
	})

	settings := []core.Setting{
		{Key: "auth.admin_password_hash", Value: "$2a$10$hashedpasswordvalue", Encrypted: false},
		{Key: "auth.session_secret", Value: "0123456789abcdef0123456789abcdef", Encrypted: true},
		{Key: "auth.token_version", Value: "3", Encrypted: false},
		{Key: "discord.token", Value: "legacy-discord-token", Encrypted: true},
		{Key: "discord.config_json", Value: string(discordCfg), Encrypted: false},
		{Key: "custom.api_secret", Value: "s3cr3t-val", Encrypted: false},
		{Key: "backup.retention_count", Value: "14", Encrypted: false},
		{Key: "network.ddns_domain", Value: "play.example.org", Encrypted: false},
	}
	for _, s := range settings {
		if err := svc.SetSetting(ctx, actor, s); err != nil {
			t.Fatalf("set setting %s: %v", s.Key, err)
		}
	}

	_, _, err := svc.DeployInstance(ctx, actor, core.DeployInstanceRequest{
		HostID:           host.ID,
		Slug:             "mc-survival",
		GameID:           "minecraft",
		DisplayName:      "Survival Realm",
		AutoStart:        true,
		RAMReservationMB: 2048,
		RAMLimitMB:       4096,
		CPULimit:         2.5,
		IdleTimeoutMin:   30,
		Config: map[string]string{
			"EULA":          "TRUE",
			"TYPE":          "PAPER",
			"MOTD":          "Welcome Friends",
			"MAX_PLAYERS":   "20",
			"RCON_PASSWORD": "rcon-top-secret",
		},
		Env: map[string]string{
			"SERVER_PASSWORD": "join-secret-pw",
			"ADMIN_PASSWORD":  "admin-secret-pw",
			"API_TOKEN":       "tok-12345",
			"CUSTOM_NONSEC":   "hello-world",
		},
		PortOverrides: map[string]int{
			"game": 25566,
			"rcon": 25576,
		},
	})
	if err != nil {
		t.Fatalf("deploy minecraft instance: %v", err)
	}
	return actor
}

func TestExportYAML_RedactedUnencrypted(t *testing.T) {
	ctx := context.Background()
	svc, st, _ := newTestService(t)
	seedRichState(t, svc, t.TempDir())

	raw, err := config.ExportYAML(ctx, st, "", config.ExportOptions{IncludeSecrets: false})
	if err != nil {
		t.Fatalf("ExportYAML failed: %v", err)
	}

	if strings.Contains(string(raw), "discord-bot-super-secret") ||
		strings.Contains(string(raw), "rcon-top-secret") ||
		strings.Contains(string(raw), "$2a$10$hashedpasswordvalue") ||
		strings.Contains(string(raw), "0123456789abcdef") ||
		strings.Contains(string(raw), "join-secret-pw") ||
		strings.Contains(string(raw), "admin-secret-pw") ||
		strings.Contains(string(raw), "tok-12345") {
		t.Fatalf("redacted export leaked secret:\n%s", string(raw))
	}

	var parsed config.ExportSchema
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal exported yaml: %v", err)
	}
	if parsed.SchemaVersion != 1 {
		t.Fatalf("expected schema_version 1, got %d", parsed.SchemaVersion)
	}
	if parsed.Host["id"] != "host-main" || parsed.Host["name"] != "Homelab Box" {
		t.Fatalf("unexpected exported host: %+v", parsed.Host)
	}

	for _, key := range []string{
		"auth.admin_password_hash",
		"auth.session_secret",
		"auth.token_version",
		"discord.token",
		"custom.api_secret",
	} {
		if got := parsed.Settings[key]; got != config.RedactedPlaceholder {
			t.Fatalf("expected setting %q to be %q, got %q", key, config.RedactedPlaceholder, got)
		}
	}

	if got := parsed.Settings["backup.retention_count"]; got != "14" {
		t.Fatalf("expected non-secret setting preserved, got %q", got)
	}
	if got := parsed.Settings["network.ddns_domain"]; got != "play.example.org" {
		t.Fatalf("expected ddns setting preserved, got %q", got)
	}

	var discordObj map[string]any
	if err := json.Unmarshal([]byte(parsed.Settings["discord.config_json"]), &discordObj); err != nil {
		t.Fatalf("unmarshal redacted discord.config_json: %v", err)
	}
	if discordObj["token"] != config.RedactedPlaceholder {
		t.Fatalf("expected discord.config_json token to be redacted, got %v", discordObj["token"])
	}
	if discordObj["guild_id"] != "111222333" || discordObj["status_channel_id"] != "444555666" || discordObj["enabled"] != true {
		t.Fatalf("expected non-token discord fields intact, got %+v", discordObj)
	}

	if len(parsed.Instances) != 1 {
		t.Fatalf("expected 1 exported instance, got %d", len(parsed.Instances))
	}
	inst := parsed.Instances[0]
	if inst["slug"] != "mc-survival" || inst["game_id"] != "minecraft" || inst["auto_start"] != true {
		t.Fatalf("unexpected instance metadata: %+v", inst)
	}

	cfgBytes, _ := yaml.Marshal(inst["config"])
	var cfgMap map[string]string
	_ = yaml.Unmarshal(cfgBytes, &cfgMap)
	if cfgMap["RCON_PASSWORD"] != config.RedactedPlaceholder {
		t.Fatalf("expected RCON_PASSWORD redacted, got %q", cfgMap["RCON_PASSWORD"])
	}
	if cfgMap["MOTD"] != "Welcome Friends" || cfgMap["EULA"] != "TRUE" {
		t.Fatalf("expected non-secret instance config intact, got %+v", cfgMap)
	}

	envBytes, _ := yaml.Marshal(inst["env"])
	var envMap map[string]string
	_ = yaml.Unmarshal(envBytes, &envMap)
	for _, k := range []string{"SERVER_PASSWORD", "ADMIN_PASSWORD", "API_TOKEN"} {
		if envMap[k] != config.RedactedPlaceholder {
			t.Fatalf("expected env %s redacted, got %q", k, envMap[k])
		}
	}
	if envMap["CUSTOM_NONSEC"] != "hello-world" {
		t.Fatalf("expected CUSTOM_NONSEC preserved, got %q", envMap["CUSTOM_NONSEC"])
	}
}

func TestExportImportYAML_AgeEncryptedRoundTripAndWrongPassphrase(t *testing.T) {
	ctx := context.Background()
	srcSvc, srcStore, _ := newTestService(t)
	srcRoot := t.TempDir()
	seedRichState(t, srcSvc, srcRoot)

	passphrase := "correct-horse-battery-staple"
	encrypted, err := config.ExportYAML(ctx, srcStore, "host-main", config.ExportOptions{
		IncludeSecrets: true,
		Passphrase:     passphrase,
	})
	if err != nil {
		t.Fatalf("encrypted ExportYAML failed: %v", err)
	}

	if !bytes.Contains(encrypted, []byte(armor.Header)) {
		t.Fatalf("expected age armored header, got:\n%s", string(encrypted))
	}
	if bytes.Contains(encrypted, []byte("Homelab Box")) || bytes.Contains(encrypted, []byte("discord-bot-super-secret")) {
		t.Fatalf("encrypted payload should not contain plaintext")
	}

	dstSvc, dstStore, dstDocker := newTestService(t)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	if _, err := config.ImportYAML(ctx, dstSvc, actor, encrypted, ""); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty passphrase, got %v", err)
	}
	if _, err := config.ImportYAML(ctx, dstSvc, actor, encrypted, "wrong-passphrase"); err == nil {
		t.Fatalf("expected decryption failure with wrong passphrase")
	}

	res, err := config.ImportYAML(ctx, dstSvc, actor, encrypted, passphrase)
	if err != nil {
		t.Fatalf("ImportYAML with correct passphrase failed: %v", err)
	}
	if res.HostID != "host-main" {
		t.Fatalf("expected HostID host-main, got %q", res.HostID)
	}
	if res.SettingsRestored != 8 {
		t.Fatalf("expected 8 settings restored, got %d", res.SettingsRestored)
	}
	if len(res.InstancesDeployed) != 1 || res.InstancesDeployed[0] != "mc-survival" {
		t.Fatalf("expected mc-survival deployed, got %+v", res.InstancesDeployed)
	}

	// Verify secrets were faithfully restored.
	authHash, err := dstStore.GetSetting(ctx, "auth.admin_password_hash")
	if err != nil || authHash.Value != "$2a$10$hashedpasswordvalue" {
		t.Fatalf("expected auth.admin_password_hash restored, got %+v (err=%v)", authHash, err)
	}
	discordSetting, err := dstStore.GetSetting(ctx, "discord.config_json")
	if err != nil {
		t.Fatalf("get discord.config_json: %v", err)
	}
	var discordObj map[string]any
	if err := json.Unmarshal([]byte(discordSetting.Value), &discordObj); err != nil {
		t.Fatalf("unmarshal restored discord.config_json: %v", err)
	}
	if discordObj["token"] != "discord-bot-super-secret" {
		t.Fatalf("expected discord token restored, got %v", discordObj["token"])
	}

	// Verify instance, ports, compose file, and audit log.
	inst, err := dstStore.GetInstanceBySlug(ctx, "host-main", "mc-survival")
	if err != nil {
		t.Fatalf("get imported instance: %v", err)
	}
	if inst.DisplayName != "Survival Realm" || !inst.AutoStart || inst.IdleTimeoutMin != 30 {
		t.Fatalf("unexpected imported instance fields: %+v", inst)
	}
	var cfgMap map[string]string
	_ = json.Unmarshal([]byte(inst.ConfigJSON), &cfgMap)
	if cfgMap["RCON_PASSWORD"] != "rcon-top-secret" {
		t.Fatalf("expected RCON_PASSWORD restored, got %q", cfgMap["RCON_PASSWORD"])
	}

	ports, err := dstStore.ListInstancePorts(ctx, inst.ID)
	if err != nil || len(ports) != 2 {
		t.Fatalf("expected 2 ports allocated, got %d (err=%v)", len(ports), err)
	}
	portByPurpose := map[string]core.PortAllocation{}
	for _, p := range ports {
		portByPurpose[p.Purpose] = p
	}
	if portByPurpose["game"].HostPort != 25566 || portByPurpose["rcon"].HostPort != 25576 || portByPurpose["rcon"].BindAddr != "127.0.0.1" {
		t.Fatalf("unexpected restored port allocations: %+v", portByPurpose)
	}
	if len(dstDocker.deployed) != 1 {
		t.Fatalf("expected docker Deploy called once, got %d", len(dstDocker.deployed))
	}

	// Re-importing the same YAML should cleanly skip the existing instance.
	res2, err := config.ImportYAML(ctx, dstSvc, actor, encrypted, passphrase)
	if err != nil {
		t.Fatalf("second ImportYAML failed: %v", err)
	}
	if len(res2.InstancesDeployed) != 0 || len(res2.InstancesSkipped) != 1 || res2.InstancesSkipped[0] != "mc-survival" {
		t.Fatalf("expected mc-survival skipped on re-import, got %+v", res2)
	}

	audits, err := dstStore.ListAudit(ctx, 50)
	if err != nil || len(audits) == 0 {
		t.Fatalf("expected audit log entries for import, got %d (err=%v)", len(audits), err)
	}
}

func TestImportYAML_PreservesExistingSecretsOnRedactedInput(t *testing.T) {
	ctx := context.Background()
	srcSvc, srcStore, _ := newTestService(t)
	seedRichState(t, srcSvc, t.TempDir())

	redactedYAML, err := config.ExportYAML(ctx, srcStore, "host-main", config.ExportOptions{IncludeSecrets: false})
	if err != nil {
		t.Fatalf("ExportYAML redacted failed: %v", err)
	}

	// Prepare destination DB with existing secrets that must NOT be overwritten by <REDACTED>.
	dstSvc, dstStore, _ := newTestService(t)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	if err := dstSvc.SetSetting(ctx, actor, core.Setting{
		Key:   "auth.admin_password_hash",
		Value: "existing-bcrypt-hash",
	}); err != nil {
		t.Fatalf("seed existing auth hash: %v", err)
	}
	if err := dstSvc.SetSetting(ctx, actor, core.Setting{
		Key:       "auth.session_secret",
		Value:     "existing-session-secret",
		Encrypted: true,
	}); err != nil {
		t.Fatalf("seed existing session secret: %v", err)
	}
	existingDiscord, _ := json.Marshal(map[string]any{
		"enabled":  false,
		"token":    "existing-discord-token",
		"guild_id": "old-guild",
	})
	if err := dstSvc.SetSetting(ctx, actor, core.Setting{
		Key:   "discord.config_json",
		Value: string(existingDiscord),
	}); err != nil {
		t.Fatalf("seed existing discord.config_json: %v", err)
	}

	res, err := config.ImportYAML(ctx, dstSvc, actor, redactedYAML, "")
	if err != nil {
		t.Fatalf("ImportYAML redacted failed: %v", err)
	}
	// 8 settings total minus 5 redacted scalars = 3 restored (discord.config_json, backup.retention_count, network.ddns_domain)
	if res.SettingsRestored != 3 {
		t.Fatalf("expected 3 non-redacted settings restored, got %d", res.SettingsRestored)
	}

	gotAuth, err := dstStore.GetSetting(ctx, "auth.admin_password_hash")
	if err != nil || gotAuth.Value != "existing-bcrypt-hash" {
		t.Fatalf("expected existing auth.admin_password_hash preserved, got %+v (err=%v)", gotAuth, err)
	}
	gotSess, err := dstStore.GetSetting(ctx, "auth.session_secret")
	if err != nil || gotSess.Value != "existing-session-secret" {
		t.Fatalf("expected existing auth.session_secret preserved, got %+v (err=%v)", gotSess, err)
	}

	gotDiscord, err := dstStore.GetSetting(ctx, "discord.config_json")
	if err != nil {
		t.Fatalf("get discord.config_json: %v", err)
	}
	var discordObj map[string]any
	if err := json.Unmarshal([]byte(gotDiscord.Value), &discordObj); err != nil {
		t.Fatalf("unmarshal discord.config_json: %v", err)
	}
	if discordObj["token"] != "existing-discord-token" {
		t.Fatalf("expected existing discord token preserved, got %v", discordObj["token"])
	}
	if discordObj["guild_id"] != "111222333" || discordObj["enabled"] != true {
		t.Fatalf("expected non-token discord fields updated from yaml, got %+v", discordObj)
	}

	// Verify redacted instance keys were stripped rather than stored as <REDACTED>.
	inst, err := dstStore.GetInstanceBySlug(ctx, "host-main", "mc-survival")
	if err != nil {
		t.Fatalf("get deployed instance: %v", err)
	}
	if strings.Contains(inst.ConfigJSON, config.RedactedPlaceholder) || strings.Contains(inst.EnvJSON, config.RedactedPlaceholder) {
		t.Fatalf("instance config/env must not store %s: cfg=%s env=%s", config.RedactedPlaceholder, inst.ConfigJSON, inst.EnvJSON)
	}

	// Also verify fresh DB without pre-existing discord.config_json does not store literal <REDACTED> token.
	freshSvc, freshStore, _ := newTestService(t)
	if _, err := config.ImportYAML(ctx, freshSvc, actor, redactedYAML, ""); err != nil {
		t.Fatalf("fresh ImportYAML redacted failed: %v", err)
	}
	freshDiscord, err := freshStore.GetSetting(ctx, "discord.config_json")
	if err != nil {
		t.Fatalf("get fresh discord.config_json: %v", err)
	}
	var freshObj map[string]any
	_ = json.Unmarshal([]byte(freshDiscord.Value), &freshObj)
	if freshObj["token"] != "" {
		t.Fatalf("expected empty token on fresh redacted import, got %q", freshObj["token"])
	}
}

func TestExportAndImportErrorsAndDefaultConfig(t *testing.T) {
	ctx := context.Background()
	svc, st, _ := newTestService(t)
	actor := core.Actor{Type: core.ActorCLI, ID: "tester"}

	if _, err := config.ExportYAML(ctx, nil, "", config.ExportOptions{}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for nil store, got %v", err)
	}
	if _, err := config.ExportYAML(ctx, st, "", config.ExportOptions{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty store, got %v", err)
	}

	if _, err := config.ImportYAML(ctx, nil, actor, []byte("schema_version: 1"), ""); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for nil service, got %v", err)
	}
	if _, err := config.ImportYAML(ctx, svc, actor, nil, ""); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty yaml, got %v", err)
	}
	if _, err := config.ImportYAML(ctx, svc, actor, []byte("schema_version: 99\n"), ""); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for unsupported schema_version, got %v", err)
	}

	t.Setenv("REALMKEEP_DATA_DIR", "/tmp/rk-test")
	t.Setenv("REALMKEEP_LISTEN_ADDR", "0.0.0.0:9090")
	t.Setenv("REALMKEEP_DEV", "true")
	cfg := config.Default()
	if cfg.DataDir != "/tmp/rk-test" || cfg.ListenAddr != "0.0.0.0:9090" || !cfg.DevMode {
		t.Fatalf("unexpected Default() config: %+v", cfg)
	}
}

func TestImportYAML_TamperedAndTruncatedAgeArmor(t *testing.T) {
	ctx := context.Background()
	srcSvc, srcStore, _ := newTestService(t)
	seedRichState(t, srcSvc, t.TempDir())

	passphrase := "tamper-test-pass"
	encrypted, err := config.ExportYAML(ctx, srcStore, "host-main", config.ExportOptions{
		IncludeSecrets: true,
		Passphrase:     passphrase,
	})
	if err != nil {
		t.Fatalf("ExportYAML: %v", err)
	}

	dstSvc, _, _ := newTestService(t)
	actor := core.Actor{Type: core.ActorCLI, ID: "tester"}

	// 1. Flip a character inside the armored payload body (after header, before footer).
	tampered := append([]byte(nil), encrypted...)
	idx := bytes.Index(tampered, []byte("-----END AGE ENCRYPTED FILE-----"))
	if idx < 40 {
		t.Fatalf("unexpected armored layout")
	}
	pos := idx - 10
	if tampered[pos] == 'A' {
		tampered[pos] = 'B'
	} else {
		tampered[pos] = 'A'
	}
	if _, err := config.ImportYAML(ctx, dstSvc, actor, tampered, passphrase); err == nil {
		t.Fatal("expected ImportYAML to fail on tampered age armor")
	}

	// 2. Truncated armor without END footer.
	truncated := encrypted[:len(encrypted)/2]
	if _, err := config.ImportYAML(ctx, dstSvc, actor, truncated, passphrase); err == nil {
		t.Fatal("expected ImportYAML to fail on truncated age armor")
	}
}
