package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/discord"
	"github.com/Ehan1213/realmkeep/internal/docker"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/trace"
	"github.com/bwmarrin/discordgo"
)

func TestCLIVersionAndHelp(t *testing.T) {
	var out, errBuf bytes.Buffer
	if err := runWithIO([]string{"version"}, &out, &errBuf); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	if !strings.Contains(out.String(), "realmkeep ") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"--help"}, &out, &errBuf); err != nil {
		t.Fatalf("help failed: %v", err)
	}
	for _, cmd := range []string{"serve", "profile", "doctor", "deploy", "export", "import", "iso", "self-update"} {
		if !strings.Contains(out.String(), cmd) {
			t.Fatalf("help output missing %q:\n%s", cmd, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{"no-such-cmd"}, &out, &errBuf); err == nil {
		t.Fatalf("expected error for unknown command")
	}
}

func TestCLIProfileFixtureJSONAndSave(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "dev", "fixtures", "32gb-nvme-hdd.json")
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "realmkeep.db")

	var out, errBuf bytes.Buffer
	err := runWithIO([]string{
		"profile",
		"--fixture", fixturePath,
		"--json",
	}, &out, &errBuf)
	if err != nil {
		t.Fatalf("profile --fixture --json failed: %v (stderr=%s)", err, errBuf.String())
	}

	var parsed struct {
		Profile        core.HostProfile           `json:"profile"`
		Recommendation core.ProfileRecommendation `json:"recommendation"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal profile JSON: %v\noutput:\n%s", err, out.String())
	}
	if parsed.Profile.Hostname != "homelab-tower-32gb" || parsed.Profile.RAMTotalMB != 32768 {
		t.Fatalf("unexpected fixture profile: %+v", parsed.Profile)
	}
	if parsed.Recommendation.BackupPath != "/mnt/hdd/realmkeep/backups" {
		t.Fatalf("expected HDD backup path recommendation, got %q", parsed.Recommendation.BackupPath)
	}

	out.Reset()
	errBuf.Reset()
	err = runWithIO([]string{
		"profile",
		"--fixture", fixturePath,
		"--save",
		"--host", "local",
		"--db", dbPath,
		"--data-dir", tmpDir,
	}, &out, &errBuf)
	if err != nil {
		t.Fatalf("profile --save failed: %v (stderr=%s)", err, errBuf.String())
	}

	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	h, err := st.GetHost(context.Background(), "local")
	if err != nil {
		t.Fatalf("GetHost(local): %v", err)
	}
	if h.Hostname != "homelab-tower-32gb" || h.RAMTotalMB != 32768 {
		t.Fatalf("persisted host mismatch: %+v", h)
	}

	audits, err := st.ListAudit(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	var foundProfileAudit bool
	for _, a := range audits {
		if a.ActorType == core.ActorCLI && a.Action == "host.profile" {
			foundProfileAudit = true
			break
		}
	}
	if !foundProfileAudit {
		t.Fatalf("expected CLI audit entry for host.profile, got %+v", audits)
	}
}

func TestCLIISOGeneration(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "realmkeep.yaml")
	if err := os.WriteFile(cfgPath, []byte("schema_version: 1\n"), 0o644); err != nil {
		t.Fatalf("write sample config: %v", err)
	}

	isoPath := filepath.Join(tmpDir, "out", "seed.iso")
	var out, errBuf bytes.Buffer
	err := runWithIO([]string{
		"iso",
		"--out", isoPath,
		"--hostname", "cli-test-host",
		"--user", "realmkeep",
		"--ssh-key", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestCLI cli@test",
		"--config", cfgPath,
		"--binary-url", "https://example.invalid/realmkeep",
	}, &out, &errBuf)
	if err != nil {
		t.Fatalf("iso command failed: %v (stderr=%s)", err, errBuf.String())
	}

	raw, err := os.ReadFile(isoPath)
	if err != nil {
		t.Fatalf("read generated iso: %v", err)
	}
	if len(raw) < 21*2048 || len(raw)%2048 != 0 {
		t.Fatalf("unexpected ISO size %d", len(raw))
	}

	// Primary Volume Descriptor at sector 16 (offset 32768): "CD001" + Volume ID "CIDATA".
	pvd := raw[16*2048 : 17*2048]
	if string(pvd[1:6]) != "CD001" {
		t.Fatalf("missing CD001 signature in PVD")
	}
	if strings.TrimSpace(string(pvd[40:72])) != "CIDATA" {
		t.Fatalf("expected Volume ID CIDATA, got %q", string(pvd[40:72]))
	}
	if !bytes.Contains(raw, []byte("local-hostname: cli-test-host")) {
		t.Fatalf("ISO missing rendered meta-data hostname")
	}
	if !bytes.Contains(raw, []byte("#cloud-config")) {
		t.Fatalf("ISO missing rendered user-data header")
	}
}

func TestCLIExportImportAndBackupRoundTrip(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "dev", "fixtures", "32gb-nvme-hdd.json")
	tmpDir := t.TempDir()
	srcDB := filepath.Join(tmpDir, "src.db")
	srcData := filepath.Join(tmpDir, "src-data")

	// 1. Seed source DB with host via profile --save, overriding DataPath to tmpDir so deploy writes inside tmpDir.
	var out, errBuf bytes.Buffer
	if err := runWithIO([]string{
		"profile",
		"--fixture", fixturePath,
		"--save",
		"--host", "local",
		"--db", srcDB,
		"--data-dir", srcData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("profile --save: %v", err)
	}

	st, err := store.Open(context.Background(), srcDB)
	if err != nil {
		t.Fatalf("store.Open src: %v", err)
	}
	h, err := st.GetHost(context.Background(), "local")
	if err != nil {
		t.Fatalf("GetHost: %v", err)
	}
	h.DataPath = filepath.Join(srcData, "games")
	h.BackupPath = filepath.Join(srcData, "backups")
	if err := st.UpsertHost(context.Background(), h); err != nil {
		t.Fatalf("UpsertHost: %v", err)
	}
	if err := st.SetSetting(context.Background(), core.Setting{
		Key:   "network.ddns_domain",
		Value: "cli.example.duckdns.org",
	}); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	_ = st.Close()

	// 2. Deploy an instance through CLI `deploy` using ProcessSimRunner stub.
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{
		"deploy",
		"--host", "local",
		"--game", "dummy",
		"--slug", "alpha-dummy",
		"--name", "Alpha Dummy",
		"--ram", "64",
		"--config", "SIM_SERVER_NAME=AlphaWorld",
		"--config", "ADMIN_PASSWORD=supersecret",
		"--port", "rest=18212",
		"--sim-binary", "/bin/true",
		"--db", srcDB,
		"--data-dir", srcData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("deploy failed: %v (stderr=%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "Deployed alpha-dummy") {
		t.Fatalf("unexpected deploy output: %q", out.String())
	}

	// 3. Check `status --json`.
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{
		"status",
		"--host", "local",
		"--json",
		"--sim-binary", "/bin/true",
		"--db", srcDB,
		"--data-dir", srcData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(out.String(), "alpha-dummy") {
		t.Fatalf("status JSON missing alpha-dummy:\n%s", out.String())
	}

	// 4. Create, list, and delete a backup via CLI.
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{
		"backup", "create", "alpha-dummy",
		"--host", "local",
		"--tag", "cli-snap",
		"--json",
		"--db", srcDB,
		"--data-dir", srcData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("backup create failed: %v (stderr=%s)", err, errBuf.String())
	}
	var createdBkp core.Backup
	if err := json.Unmarshal(out.Bytes(), &createdBkp); err != nil {
		t.Fatalf("unmarshal backup JSON: %v", err)
	}
	if createdBkp.ID == "" || createdBkp.SizeBytes <= 0 {
		t.Fatalf("invalid created backup: %+v", createdBkp)
	}

	out.Reset()
	if err := runWithIO([]string{
		"backup", "list", "alpha-dummy",
		"--host", "local",
		"--db", srcDB,
		"--data-dir", srcData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("backup list failed: %v", err)
	}
	if !strings.Contains(out.String(), createdBkp.ID) {
		t.Fatalf("backup list missing %s:\n%s", createdBkp.ID, out.String())
	}

	out.Reset()
	if err := runWithIO([]string{
		"backup", "delete", createdBkp.ID,
		"--db", srcDB,
		"--data-dir", srcData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("backup delete failed: %v", err)
	}

	// 5. Export age-encrypted YAML and import into a fresh DB.
	exportPath := filepath.Join(tmpDir, "realmkeep.yaml.age")
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{
		"export",
		"--host", "local",
		"--out", exportPath,
		"--include-secrets",
		"--passphrase", "cli-roundtrip-pass",
		"--db", srcDB,
		"--data-dir", srcData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("export failed: %v", err)
	}

	exportedBytes, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatalf("read exported file: %v", err)
	}
	if !strings.Contains(string(exportedBytes), "-----BEGIN AGE ENCRYPTED FILE-----") {
		t.Fatalf("expected age armored export, got:\n%s", string(exportedBytes))
	}

	// Prepare fresh target data directory by rewriting paths or importing into fresh DB.
	dstDB := filepath.Join(tmpDir, "dst.db")
	dstData := filepath.Join(tmpDir, "dst-data")
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{
		"import",
		"--file", exportPath,
		"--passphrase", "cli-roundtrip-pass",
		"--sim-binary", "/bin/true",
		"--json",
		"--db", dstDB,
		"--data-dir", dstData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("import failed: %v (stderr=%s)", err, errBuf.String())
	}

	var impRes struct {
		HostID            string   `json:"HostID"`
		SettingsRestored  int      `json:"SettingsRestored"`
		InstancesDeployed []string `json:"InstancesDeployed"`
	}
	if err := json.Unmarshal(out.Bytes(), &impRes); err != nil {
		t.Fatalf("unmarshal import JSON: %v", err)
	}
	if impRes.HostID != "local" || len(impRes.InstancesDeployed) != 1 || impRes.InstancesDeployed[0] != "alpha-dummy" {
		t.Fatalf("unexpected import result: %+v", impRes)
	}

	dstStore, err := store.Open(context.Background(), dstDB)
	if err != nil {
		t.Fatalf("open dst store: %v", err)
	}
	defer dstStore.Close()

	ddns, err := dstStore.GetSetting(context.Background(), "network.ddns_domain")
	if err != nil || ddns.Value != "cli.example.duckdns.org" {
		t.Fatalf("expected restored ddns setting, got %+v (err=%v)", ddns, err)
	}
	rebuiltInst, err := dstStore.GetInstanceBySlug(context.Background(), "local", "alpha-dummy")
	if err != nil {
		t.Fatalf("GetInstanceBySlug in rebuilt DB: %v", err)
	}
	if !strings.Contains(rebuiltInst.ConfigJSON, "AlphaWorld") {
		t.Fatalf("expected restored config in rebuilt instance: %s", rebuiltInst.ConfigJSON)
	}
}

func TestCLIProfileAndDeployPathOverridesAndWorkDirPriming(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "dev", "fixtures", "32gb-nvme-hdd.json")
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "realmkeep.db")
	overrideData := filepath.Join(tmpDir, "custom-data")
	overrideBackup := filepath.Join(tmpDir, "custom-backups")

	var out, errBuf bytes.Buffer
	if err := runWithIO([]string{
		"profile",
		"--fixture", fixturePath,
		"--save",
		"--host", "local",
		"--db", dbPath,
		"--data-dir", overrideData,
		"--backup-dir", overrideBackup,
	}, &out, &errBuf); err != nil {
		t.Fatalf("profile --save with overrides failed: %v (stderr=%s)", err, errBuf.String())
	}

	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	h, err := st.GetHost(context.Background(), "local")
	if err != nil {
		t.Fatalf("GetHost(local): %v", err)
	}
	if h.DataPath != filepath.Join(overrideData, "games") || h.BackupPath != overrideBackup {
		t.Fatalf("expected overridden paths (%s, %s), got (%s, %s)",
			filepath.Join(overrideData, "games"), overrideBackup, h.DataPath, h.BackupPath)
	}
	_ = st.Close()

	// Deploy directly on a fresh DB without prior `profile --save` using `--data-dir`.
	freshDB := filepath.Join(tmpDir, "fresh.db")
	freshData := filepath.Join(tmpDir, "fresh-data")
	out.Reset()
	errBuf.Reset()
	if err := runWithIO([]string{
		"deploy",
		"--host", "local",
		"--game", "dummy",
		"--slug", "primed-dummy",
		"--sim-binary", "/bin/true",
		"--db", freshDB,
		"--data-dir", freshData,
	}, &out, &errBuf); err != nil {
		t.Fatalf("deploy on unprofiled host failed: %v (stderr=%s)", err, errBuf.String())
	}

	freshStore, err := store.Open(context.Background(), freshDB)
	if err != nil {
		t.Fatalf("store.Open fresh: %v", err)
	}
	defer freshStore.Close()

	freshHost, err := freshStore.GetHost(context.Background(), "local")
	if err != nil {
		t.Fatalf("GetHost fresh: %v", err)
	}
	if freshHost.DataPath != filepath.Join(freshData, "games") {
		t.Fatalf("expected auto-registered host DataPath=%q, got %q", filepath.Join(freshData, "games"), freshHost.DataPath)
	}

	// Verify setWorkDirsFromInstances primes both docker.Runner and ProcessSimRunner from SQLite.
	dr := docker.NewRunner()
	setWorkDirsFromInstances(context.Background(), freshStore, dr)
	inst, err := freshStore.GetInstanceBySlug(context.Background(), "local", "primed-dummy")
	if err != nil {
		t.Fatalf("GetInstanceBySlug: %v", err)
	}
	expectedWorkDir := filepath.Join(freshData, "games", "primed-dummy")
	if got := dr.WorkDirs[inst.ID]; got != expectedWorkDir {
		t.Fatalf("expected primed WorkDirs[%s]=%q, got %q", inst.ID, expectedWorkDir, got)
	}

	sim := docker.NewProcessSimRunner("/bin/true")
	setWorkDirsFromInstances(context.Background(), freshStore, sim)
	info, err := sim.Inspect(context.Background(), inst.ID)
	if err != nil {
		t.Fatalf("expected primed ProcessSimRunner to inspect %s without prior Deploy call: %v", inst.ID, err)
	}
	if info.State != "created" {
		t.Fatalf("expected primed sim instance state=created, got %q", info.State)
	}
}

func TestCLISelfUpdateWithRestartCmd(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "realmkeep")
	origBytes := []byte("realmkeep-old-binary-v0.1.0")
	newBytes := []byte("realmkeep-new-binary-v9.9.9")
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatalf("write original binary: %v", err)
	}

	sum := sha256.Sum256(newBytes)
	sumHex := hex.EncodeToString(sum[:])
	assetName := fmt.Sprintf("realmkeep-%s-%s", runtime.GOOS, runtime.GOARCH)
	markerPath := filepath.Join(tmpDir, "restarted.marker")

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Ehan1213/realmkeep/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v9.9.9",
				"html_url": srvURL + "/release",
				"assets": []map[string]any{
					{"name": assetName, "browser_download_url": srvURL + "/download/" + assetName},
					{"name": "SHA256SUMS", "browser_download_url": srvURL + "/download/SHA256SUMS"},
				},
			})
		case "/download/" + assetName:
			_, _ = w.Write(newBytes)
		case "/download/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s  %s\n", sumHex, assetName)
		case "/healthz":
			if _, err := os.Stat(markerPath); err != nil {
				http.Error(w, "restarting", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var out, errBuf bytes.Buffer
	err := runWithIO([]string{
		"self-update",
		"--yes",
		"--repo", "Ehan1213/realmkeep",
		"--base-url", srv.URL,
		"--binary", binPath,
		"--healthz-url", srv.URL + "/healthz",
		"--restart-cmd", "touch " + markerPath,
	}, &out, &errBuf)
	if err != nil {
		t.Fatalf("self-update --yes --restart-cmd failed: %v (stderr=%s)", err, errBuf.String())
	}

	gotBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read updated binary: %v", err)
	}
	if !bytes.Equal(gotBytes, newBytes) {
		t.Fatalf("expected updated binary bytes, got %q", string(gotBytes))
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("expected restart command to create marker %q: %v", markerPath, err)
	}

	// Verify failing restart command rolls binary back to original bytes.
	binRollback := filepath.Join(tmpDir, "realmkeep-rb")
	if err := os.WriteFile(binRollback, origBytes, 0o755); err != nil {
		t.Fatalf("write rollback test binary: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	err = runWithIO([]string{
		"self-update",
		"--yes",
		"--repo", "Ehan1213/realmkeep",
		"--base-url", srv.URL,
		"--binary", binRollback,
		"--restart-cmd", "exit 1",
	}, &out, &errBuf)
	if err == nil {
		t.Fatalf("expected self-update error when restart command fails")
	}
	afterRB, err := os.ReadFile(binRollback)
	if err != nil {
		t.Fatalf("read rolled back binary: %v", err)
	}
	if !bytes.Equal(afterRB, origBytes) {
		t.Fatalf("expected rollback to original binary bytes, got %q", string(afterRB))
	}
}

func TestCLIErrorHandling(t *testing.T) {
	var out, errBuf bytes.Buffer
	cases := [][]string{
		{"deploy"},
		{"start"},
		{"stop"},
		{"restart"},
		{"logs"},
		{"backup"},
		{"backup", "unknown"},
		{"import"},
	}
	for _, args := range cases {
		out.Reset()
		errBuf.Reset()
		if err := runWithIO(args, &out, &errBuf); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

type stubDiscordSession struct {
	openErr error
	closed  bool
}

func (s *stubDiscordSession) Open() error  { return s.openErr }
func (s *stubDiscordSession) Close() error { s.closed = true; return nil }
func (s *stubDiscordSession) ApplicationCommandBulkOverwrite(_ string, _ string, cmds []*discordgo.ApplicationCommand, _ ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error) {
	return cmds, nil
}
func (s *stubDiscordSession) InteractionRespond(_ *discordgo.Interaction, _ *discordgo.InteractionResponse, _ ...discordgo.RequestOption) error {
	return nil
}
func (s *stubDiscordSession) FollowupMessageCreate(_ *discordgo.Interaction, _ bool, _ *discordgo.WebhookParams, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	return &discordgo.Message{ID: "msg-1"}, nil
}
func (s *stubDiscordSession) ChannelMessageSendComplex(_ string, _ *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	return &discordgo.Message{ID: "msg-status"}, nil
}
func (s *stubDiscordSession) ChannelMessageEditComplex(_ *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	return &discordgo.Message{ID: "msg-status"}, nil
}
func (s *stubDiscordSession) ChannelMessagePin(_, _ string, _ ...discordgo.RequestOption) error {
	return nil
}
func (s *stubDiscordSession) ChannelMessages(_ string, _ int, _, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	return nil, nil
}
func (s *stubDiscordSession) AddHandler(_ interface{}) func() { return func() {} }
func (s *stubDiscordSession) ApplicationID() string           { return "app-test" }
func (s *stubDiscordSession) BotUserID() string               { return "bot-test" }

func TestVerboseTracingBootSettingAndDiscordManagerFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ts := trace.NewRingStore(100, logger, false)

	svc, err := core.NewService(core.Dependencies{
		Store:      st,
		TraceStore: ts,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Default falls back to devMode when logging.verbose is not stored.
	applyVerboseTracingSetting(ctx, svc, true)
	if !svc.VerboseTracing() {
		t.Fatal("expected verbose tracing=true from devMode default")
	}
	applyVerboseTracingSetting(ctx, svc, false)
	if svc.VerboseTracing() {
		t.Fatal("expected verbose tracing=false from devMode default")
	}

	// Stored logging.verbose overrides devMode default.
	_ = svc.SetSetting(ctx, core.Actor{Type: core.ActorSystem, ID: "test"}, core.Setting{
		Key:   "logging.verbose",
		Value: "true",
	})
	applyVerboseTracingSetting(ctx, svc, false)
	if !svc.VerboseTracing() {
		t.Fatal("expected stored logging.verbose=true to override devMode=false")
	}

	// Test discordManager dev-mode .env.local fallback.
	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, ".env.local")
	secretToken := "super-secret-discord-bot-token-999"
	envContent := fmt.Sprintf("# dev discord config\nDISCORD_TOKEN=%q\nDISCORD_GUILD_ID=guild-dev-42\nDISCORD_STATUS_CHANNEL_ID=chan-status-9\n", secretToken)
	if err := os.WriteFile(envPath, []byte(envContent), 0o600); err != nil {
		t.Fatalf("write .env.local: %v", err)
	}

	// 1. Failing bot.Start keeps disabled notifier, sets Connected=false + LastError, and records trace.
	failMgr := &discordManager{
		ctx:     ctx,
		svc:     svc,
		logger:  logger,
		devMode: true,
		envFile: envPath,
		newBotFunc: func(cfg discord.BotConfig, s *core.Service) *discord.Bot {
			return discord.NewBotWithSession(cfg, s, &stubDiscordSession{openErr: errors.New("gateway boom")})
		},
	}
	if err := failMgr.reload(ctx); err == nil {
		t.Fatal("expected reload error when bot.Start fails")
	}
	stFail := failMgr.botStatus()
	if stFail.Connected || stFail.Source != "env" || !strings.Contains(stFail.LastError, "gateway boom") {
		t.Fatalf("unexpected failed bot status: %+v", stFail)
	}
	// Disabled notifier should silently accept Notify without returning session error.
	if err := svc.Notify(ctx, core.NotificationEvent{Type: "test", Title: "t"}); err != nil {
		t.Fatalf("expected disabled notifier after failed Start, got Notify err=%v", err)
	}
	traces := svc.ListTraces(core.TraceFilter{Source: "discord", Event: "bot.start_failed"})
	if len(traces) == 0 {
		t.Fatal("expected bot.start_failed trace event recorded")
	}

	// 2. Successful .env.local dev-mode start sets Connected=true and NEVER logs the token.
	okMgr := &discordManager{
		ctx:     ctx,
		svc:     svc,
		logger:  logger,
		devMode: true,
		envFile: envPath,
		newBotFunc: func(cfg discord.BotConfig, s *core.Service) *discord.Bot {
			return discord.NewBotWithSession(cfg, s, &stubDiscordSession{})
		},
	}
	if err := okMgr.reload(ctx); err != nil {
		t.Fatalf("expected dev .env.local reload to succeed, got %v", err)
	}
	defer okMgr.stop()

	stOK := okMgr.botStatus()
	if !stOK.Connected || stOK.Source != "env" || stOK.GuildID != "guild-dev-42" || stOK.StatusChannelID != "chan-status-9" || stOK.LastError != "" {
		t.Fatalf("unexpected connected bot status: %+v", stOK)
	}
	if strings.Contains(logBuf.String(), secretToken) {
		t.Fatal("discord token leaked into daemon logs!")
	}
	if !strings.Contains(logBuf.String(), "discord bot configured from .env.local/env (dev mode)") {
		t.Fatalf("expected dev mode env fallback log message, got:\n%s", logBuf.String())
	}
}
