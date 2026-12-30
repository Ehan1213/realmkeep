//go:build e2e

package e2e_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/ansible"
	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/discord"
	"github.com/Ehan1213/realmkeep/internal/docker"
	"github.com/Ehan1213/realmkeep/internal/doctor"
	"github.com/Ehan1213/realmkeep/internal/profile"
	"github.com/Ehan1213/realmkeep/internal/query"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/updates"
	"github.com/Ehan1213/realmkeep/internal/web"
	"github.com/bwmarrin/discordgo"
	"github.com/klauspost/compress/zstd"
)

// --- Mock Discord Session ---

type mockDiscordSession struct {
	mu sync.Mutex

	opened    bool
	closed    bool
	nextMsgID int

	commands  []*discordgo.ApplicationCommand
	responses []*discordgo.InteractionResponse
	followups []*discordgo.WebhookParams
	sentMsgs  []sentChannelMsg
	edited    []*discordgo.MessageEdit
	pinned    []string
	channels  map[string][]*discordgo.Message
}

type sentChannelMsg struct {
	ChannelID string
	Msg       *discordgo.MessageSend
}

var _ discord.Session = (*mockDiscordSession)(nil)

func newMockDiscordSession() *mockDiscordSession {
	return &mockDiscordSession{
		channels: make(map[string][]*discordgo.Message),
	}
}

func (m *mockDiscordSession) Open() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opened = true
	return nil
}

func (m *mockDiscordSession) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *mockDiscordSession) ApplicationCommandBulkOverwrite(_ string, _ string, cmds []*discordgo.ApplicationCommand, _ ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commands = append([]*discordgo.ApplicationCommand(nil), cmds...)
	return cmds, nil
}

func (m *mockDiscordSession) InteractionRespond(_ *discordgo.Interaction, resp *discordgo.InteractionResponse, _ ...discordgo.RequestOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.responses = append(m.responses, resp)
	return nil
}

func (m *mockDiscordSession) FollowupMessageCreate(_ *discordgo.Interaction, _ bool, data *discordgo.WebhookParams, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.followups = append(m.followups, data)
	return &discordgo.Message{ID: "followup-1"}, nil
}

func (m *mockDiscordSession) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextMsgID++
	id := fmt.Sprintf("msg-%d", m.nextMsgID)
	m.sentMsgs = append(m.sentMsgs, sentChannelMsg{ChannelID: channelID, Msg: data})
	msg := &discordgo.Message{
		ID:         id,
		ChannelID:  channelID,
		Content:    data.Content,
		Embeds:     data.Embeds,
		Components: data.Components,
	}
	m.channels[channelID] = append(m.channels[channelID], msg)
	return msg, nil
}

func (m *mockDiscordSession) ChannelMessageEditComplex(edit *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.edited = append(m.edited, edit)
	return &discordgo.Message{ID: edit.ID, ChannelID: edit.Channel}, nil
}

func (m *mockDiscordSession) ChannelMessagePin(_ string, messageID string, _ ...discordgo.RequestOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pinned = append(m.pinned, messageID)
	return nil
}

func (m *mockDiscordSession) ChannelMessages(channelID string, _ int, _, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*discordgo.Message(nil), m.channels[channelID]...), nil
}

func (m *mockDiscordSession) AddHandler(_ interface{}) func() {
	return func() {}
}

func (m *mockDiscordSession) lastResponse() *discordgo.InteractionResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.responses) == 0 {
		return nil
	}
	return m.responses[len(m.responses)-1]
}

func (m *mockDiscordSession) followupCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.followups)
}

func (m *mockDiscordSession) lastFollowup() *discordgo.WebhookParams {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.followups) == 0 {
		return nil
	}
	return m.followups[len(m.followups)-1]
}

func (m *mockDiscordSession) alertMessages(channelID string) []sentChannelMsg {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []sentChannelMsg
	for _, s := range m.sentMsgs {
		if s.ChannelID == channelID {
			out = append(out, s)
		}
	}
	return out
}

// --- Test Helpers ---

func locateDummyBinary(t *testing.T) string {
	t.Helper()
	p := strings.TrimSpace(os.Getenv("REALMKEEP_DUMMY_BIN"))
	if p == "" {
		p = filepath.Join("..", "bin", "dummy-game")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("resolve dummy binary path: %v", err)
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		t.Fatalf("dummy-game binary not found at %q (run `make build-dummy` or `make test-e2e`): %v", abs, err)
	}
	return abs
}

func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free tcp port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func newHTTPClient(t *testing.T, followRedirects bool) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	client := &http.Client{
		Jar:     jar,
		Timeout: 30 * time.Second,
	}
	if !followRedirects {
		client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return client
}

func TestFullTier2E2ELifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dummyBin := locateDummyBinary(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "realmkeep.db")
	gamesDir := filepath.Join(tmpDir, "games")
	backupsDir := filepath.Join(tmpDir, "backups")
	authKeysPath := filepath.Join(tmpDir, "ssh", "authorized_keys")
	if err := os.MkdirAll(gamesDir, 0o755); err != nil {
		t.Fatalf("mkdir gamesDir: %v", err)
	}
	if err := os.MkdirAll(backupsDir, 0o755); err != nil {
		t.Fatalf("mkdir backupsDir: %v", err)
	}

	// Mock SteamCMD API server for update detection.
	var latestBuildID atomic.Value
	latestBuildID.Store("1000001")
	steamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"2394010": map[string]any{
					"depots": map[string]any{
						"branches": map[string]any{
							"public": map[string]any{
								"buildid": latestBuildID.Load().(string),
							},
						},
					},
				},
			},
		})
	}))
	defer steamSrv.Close()

	// Real SQLite store.
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Real catalog, diagnose, backup, query router, updates checker, and ProcessSimRunner.
	cat, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("catalog.NewRegistry: %v", err)
	}
	simRunner := docker.NewProcessSimRunner(dummyBin)
	backupDest := &backup.LocalDestination{
		BaseDir: backupsDir,
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			return 500 << 30, 400 << 30, nil
		},
	}
	queryRouter := query.NewRouter()
	steamChecker := &updates.SteamACFChecker{SteamCMDURL: steamSrv.URL}
	updChecker := &updates.Checker{
		Adapters: map[string]core.UpdateChecker{
			"dummy":       steamChecker,
			"palworld":    steamChecker,
			"dragonwilds": steamChecker,
		},
	}

	// Fake clock for fast deterministic idle auto-stop testing.
	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFunc := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		fakeNow = fakeNow.Add(d)
	}

	// Mocked Ansible runner proving 2x idempotency + loopback key restriction + defer cleanup + boot sweep.
	var ansibleRuns int32
	var seenLoopbackRestriction bool
	ansibleRunner := &ansible.DisposableRunner{
		PinnedImageDigest:  ansible.DefaultPinnedImageDigest,
		AuthorizedKeysPath: authKeysPath,
		ExecFunc: func(_ context.Context, name string, args []string, out io.Writer) (int, error) {
			runNum := atomic.AddInt32(&ansibleRuns, 1)
			rawKeys, err := os.ReadFile(authKeysPath)
			if err != nil {
				return 1, fmt.Errorf("read authorized_keys during ansible run: %w", err)
			}
			if strings.Contains(string(rawKeys), `from="127.0.0.1,::1"`) &&
				strings.Contains(string(rawKeys), "realmkeep-ephemeral-") {
				seenLoopbackRestriction = true
			}
			if runNum == 1 {
				_, _ = fmt.Fprintln(out, "127.0.0.1 : ok=6 changed=6 unreachable=0 failed=0")
			} else {
				_, _ = fmt.Fprintln(out, "127.0.0.1 : ok=6 changed=0 unreachable=0 failed=0")
			}
			return 0, nil
		},
	}

	// Simulate leftover key from crash before daemon boot and verify CleanupKeys sweeps it.
	if err := os.MkdirAll(filepath.Dir(authKeysPath), 0o700); err != nil {
		t.Fatalf("mkdir ssh dir: %v", err)
	}
	if err := os.WriteFile(authKeysPath, []byte("ssh-ed25519 AAAAExistingUser user@workstation\nfrom=\"127.0.0.1,::1\" ssh-ed25519 AAAAStale realmkeep-ephemeral-deadbeef\n"), 0o600); err != nil {
		t.Fatalf("seed authorized_keys: %v", err)
	}
	if err := ansibleRunner.CleanupKeys(ctx); err != nil {
		t.Fatalf("CleanupKeys: %v", err)
	}
	afterSweep, err := os.ReadFile(authKeysPath)
	if err != nil {
		t.Fatalf("read authorized_keys after sweep: %v", err)
	}
	if strings.Contains(string(afterSweep), "realmkeep-ephemeral-") || !strings.Contains(string(afterSweep), "user@workstation") {
		t.Fatalf("unexpected authorized_keys after boot sweep:\n%s", string(afterSweep))
	}

	// Profile fixture (1792 MB RAM => 1536 MB OS reserve => 256 MB usable game RAM for deterministic eviction).
	profiler := &profile.FixtureProfiler{
		ProfileData: core.HostProfile{
			Hostname:    "e2e-homelab",
			OSVersion:   "Ubuntu 24.04.1 LTS",
			CPUModel:    "AMD Ryzen 5 5600G",
			CPUCores:    8,
			RAMTotalMB:  1792,
			RAMAvailMB:  1500,
			SwapTotalMB: 2048,
			BlockDevices: []core.BlockDevice{
				{Name: "nvme0n1", Path: "/dev/nvme0n1", Rotational: false, Transport: "nvme", MountPoint: "/"},
				{Name: "sda", Path: "/dev/sda", Rotational: true, Transport: "sata", MountPoint: "/mnt/hdd"},
			},
		},
	}

	fw := &doctor.UFWFirewall{
		CmdFunc: func(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
			if name == "ufw" && len(args) > 0 && args[0] == "status" {
				return []byte("Status: active\n"), nil, 0, nil
			}
			if name == "iptables" {
				return []byte("Chain DOCKER-USER (1 references)\ntarget prot opt source destination\nDROP all -- 0.0.0.0/0 0.0.0.0/0\n"), nil, 0, nil
			}
			return nil, nil, 0, nil
		},
	}
	docRunner := &doctor.Runner{
		Firewall: fw,
		Store:    st,
		LocalIPsFunc: func() ([]string, error) {
			return []string{"192.168.1.50/24"}, nil
		},
		PublicIPFunc: func(_ context.Context) (string, error) {
			return "203.0.113.10", nil
		},
		PortProbeFunc: func(_ context.Context, _ string, _ int, _ string) (bool, error) {
			return true, nil
		},
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			return 500 << 30, 400 << 30, nil
		},
		BlockDevicesFunc: func(_ context.Context) ([]core.BlockDevice, error) {
			return profiler.ProfileData.BlockDevices, nil
		},
		CmdFunc: func(_ context.Context, name string, _ ...string) ([]byte, []byte, int, error) {
			if name == "smartctl" {
				return []byte(`{"smart_status":{"passed":true}}`), nil, 0, nil
			}
			return nil, nil, 0, nil
		},
	}

	mockDiscordSess := newMockDiscordSession()
	botCfg := discord.BotConfig{
		Enabled:             true,
		Token:               "Bot fake-e2e-token",
		GuildID:             "guild-e2e",
		StatusChannelID:     "ch-status",
		AdminAlertChannelID: "ch-alerts",
		PlayerRoleID:        "role-player",
		AdminRoleID:         "role-admin",
	}
	bot := discord.NewBotWithSession(botCfg, nil, mockDiscordSess)

	svc, err := core.NewService(core.Dependencies{
		Store:           st,
		Profiler:        profiler,
		Docker:          simRunner,
		Ansible:         ansibleRunner,
		Firewall:        fw,
		Query:           queryRouter,
		UpdateChecker:   updChecker,
		BackupDest:      backupDest,
		Notifiers:       []core.Notifier{bot},
		Catalog:         cat,
		Translator:      diagnose.NewTranslator(),
		Doctor:          docRunner,
		LogIngestor:     queryRouter,
		PlayerOverride:  queryRouter,
		StartupTimeout:  8 * time.Second,
		HealthPollEvery: 50 * time.Millisecond,
		IdlePollEvery:   40 * time.Millisecond,
		UpdatePollEvery: 10 * time.Minute,
		NowFunc:         nowFunc,
		DiskFreeFunc: func(_ string) (uint64, uint64, error) {
			return 500 << 30, 400 << 30, nil
		},
	})
	if err != nil {
		t.Fatalf("core.NewService: %v", err)
	}
	bot.SetService(svc)
	bot.SetRefreshInterval(10 * time.Minute)
	svc.StartWatchers(ctx)

	webSrv := web.NewServerWithDeps("127.0.0.1:0", "e2e-test", svc, web.WebDeps{
		HostID:         "local",
		Profiler:       profiler,
		Doctor:         docRunner,
		Catalog:        cat,
		EventTickEvery: 200 * time.Millisecond,
	})
	httpSrv := httptest.NewServer(webSrv.Handler())
	defer httpSrv.Close()

	// Ensure any started dummy-game processes are removed at test end.
	t.Cleanup(func() {
		instances, _ := st.ListInstances(context.Background(), "")
		for _, inst := range instances {
			_ = simRunner.Remove(context.Background(), inst.ID, true)
		}
	})

	// =========================================================================
	// PILLAR 1: First-boot Web UI setup wizard + bcrypt login + Ansible 2x idempotency + loopback key cleanup
	// =========================================================================
	noRedirClient := newHTTPClient(t, false)
	client := newHTTPClient(t, true)

	// Unauthenticated root before setup redirects to /setup; API returns 403.
	resp, err := noRedirClient.Get(httpSrv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/setup" {
		t.Fatalf("expected 303 redirect to /setup before setup, got %d (%s)", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Step 1: Set admin password.
	resp, err = client.PostForm(httpSrv.URL+"/setup", url.Values{
		"step":             {"1"},
		"password":         {"e2e-admin-pass"},
		"confirm_password": {"e2e-admin-pass"},
	})
	if err != nil {
		t.Fatalf("POST /setup step 1: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after step 1, got %d", resp.StatusCode)
	}

	// Verify bcrypt login works and wrong password fails.
	noAuthClient := newHTTPClient(t, false)
	badLogin, err := noAuthClient.PostForm(httpSrv.URL+"/login", url.Values{"password": {"wrong-pass"}})
	if err != nil {
		t.Fatalf("POST /login wrong: %v", err)
	}
	_ = badLogin.Body.Close()
	if badLogin.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad login, got %d", badLogin.StatusCode)
	}

	goodLogin, err := noAuthClient.PostForm(httpSrv.URL+"/login", url.Values{"password": {"e2e-admin-pass"}})
	if err != nil {
		t.Fatalf("POST /login valid: %v", err)
	}
	_ = goodLogin.Body.Close()
	if goodLogin.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 on valid login, got %d", goodLogin.StatusCode)
	}

	// Step 2: Configure host paths inside tmpDir.
	resp, err = client.PostForm(httpSrv.URL+"/setup", url.Values{
		"step":        {"2"},
		"host_name":   {"e2e-node"},
		"data_path":   {gamesDir},
		"backup_path": {backupsDir},
	})
	if err != nil {
		t.Fatalf("POST /setup step 2: %v", err)
	}
	_ = resp.Body.Close()

	// Ensure host keeps 1792 MB RAM from profile step.
	hostRec, err := st.GetHost(ctx, "local")
	if err != nil {
		t.Fatalf("GetHost(local): %v", err)
	}
	if hostRec.RAMTotalMB != 1792 {
		t.Fatalf("expected host RAM 1792 MB, got %d", hostRec.RAMTotalMB)
	}

	// Step 3: Save DDNS + Tailscale settings.
	resp, err = client.PostForm(httpSrv.URL+"/setup", url.Values{
		"step":              {"3"},
		"ddns_domain":       {"e2e-realm.duckdns.org"},
		"tailscale_enabled": {"true"},
		"tailscale_ip":      {"100.88.1.2"},
	})
	if err != nil {
		t.Fatalf("POST /setup step 3: %v", err)
	}
	_ = resp.Body.Close()

	// Step 4: Provision via Web UI (Run 1) + 2nd run via Service (proving 2x idempotency).
	provReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/setup/provision", nil)
	provReq.Header.Set("Accept", "application/json")
	provResp, err := client.Do(provReq)
	if err != nil {
		t.Fatalf("POST /setup/provision: %v", err)
	}
	var provBody struct {
		RunID string   `json:"run_id"`
		Done  bool     `json:"done"`
		Error string   `json:"error"`
		Lines []string `json:"lines"`
	}
	_ = json.NewDecoder(provResp.Body).Decode(&provBody)
	_ = provResp.Body.Close()
	if provResp.StatusCode != http.StatusOK || provBody.Error != "" {
		t.Fatalf("provision run 1 failed: status=%d body=%+v", provResp.StatusCode, provBody)
	}
	if !seenLoopbackRestriction {
		t.Fatalf("expected ephemeral SSH key to be restricted with from=\"127.0.0.1,::1\"")
	}
	afterRun1, _ := os.ReadFile(authKeysPath)
	if strings.Contains(string(afterRun1), "realmkeep-ephemeral-") {
		t.Fatalf("ephemeral SSH key leaked after Ansible run 1:\n%s", string(afterRun1))
	}

	// Second provisioning run proves idempotency (changed=0, failed=0).
	var provOut2 bytes.Buffer
	res2, err := svc.ProvisionHost(ctx, core.Actor{Type: core.ActorSystem, ID: "e2e"}, core.ProvisionRequest{
		HostID:   "local",
		Playbook: "site.yml",
	}, &provOut2)
	if err != nil {
		t.Fatalf("provision run 2: %v", err)
	}
	if !res2.Succeeded || res2.Changed != 0 || res2.Failed != 0 {
		t.Fatalf("expected idempotent 2nd run (changed=0, failed=0), got %+v", res2)
	}

	resp, err = client.PostForm(httpSrv.URL+"/setup/complete", url.Values{})
	if err != nil {
		t.Fatalf("POST /setup/complete: %v", err)
	}
	_ = resp.Body.Close()

	// =========================================================================
	// PILLAR 2: Profiling + Doctor checks + catalog deploy + port allocation (loopback + exact port match)
	// =========================================================================
	// Verify loopback RCON binding for Minecraft and exact_port_match for Dragonwilds.
	mcInst, mcPorts, err := svc.DeployInstance(ctx, core.Actor{Type: core.ActorCLI, ID: "e2e"}, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-verify",
		GameID:           "minecraft",
		DisplayName:      "MC Verify",
		RAMReservationMB: 128,
		RAMLimitMB:       256,
		Config:           map[string]string{"EULA": "TRUE"},
	})
	if err != nil {
		t.Fatalf("deploy minecraft: %v", err)
	}
	var mcRCONFound bool
	for _, p := range mcPorts {
		if p.Purpose == "rcon" {
			mcRCONFound = true
			if p.BindAddr != "127.0.0.1" {
				t.Fatalf("minecraft rcon port must bind 127.0.0.1, got %q", p.BindAddr)
			}
		}
	}
	if !mcRCONFound {
		t.Fatalf("expected minecraft rcon port allocation")
	}

	dwInst, dwPorts, err := svc.DeployInstance(ctx, core.Actor{Type: core.ActorCLI, ID: "e2e"}, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "dw-verify",
		GameID:           "dragonwilds",
		DisplayName:      "DW Verify",
		RAMReservationMB: 128,
		RAMLimitMB:       256,
		Config:           map[string]string{"OWNER_ID": "76561198000000001"},
	})
	if err != nil {
		t.Fatalf("deploy dragonwilds: %v", err)
	}
	for _, p := range dwPorts {
		if !p.ExactPortMatch || p.HostPort != p.ContainerPort {
			t.Fatalf("expected dragonwilds exact_port_match port, got %+v", p)
		}
	}

	docReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/network/doctor", nil)
	docReq.Header.Set("Accept", "application/json")
	docResp, err := client.Do(docReq)
	if err != nil {
		t.Fatalf("POST /network/doctor: %v", err)
	}
	var docReport core.DoctorReport
	_ = json.NewDecoder(docResp.Body).Decode(&docReport)
	_ = docResp.Body.Close()
	if docResp.StatusCode != http.StatusOK || len(docReport.Checks) != 5 {
		t.Fatalf("unexpected doctor report: status=%d report=%+v", docResp.StatusCode, docReport)
	}
	for _, chk := range docReport.Checks {
		if chk.Status != core.DoctorPass {
			t.Fatalf("expected doctor check %s to PASS, got %s (%s)", chk.ID, chk.Status, chk.Summary)
		}
	}

	// Clean up non-started catalog verification instances so they don't clutter later steps.
	_ = svc.DeleteInstance(ctx, core.Actor{Type: core.ActorSystem, ID: "e2e"}, mcInst.ID, true)
	_ = svc.DeleteInstance(ctx, core.Actor{Type: core.ActorSystem, ID: "e2e"}, dwInst.ID, true)

	// Deploy two live dummy-game instances via Web UI JSON API.
	portA := reserveFreeTCPPort(t)
	portB := reserveFreeTCPPort(t)

	deployViaWeb := func(req core.DeployInstanceRequest) *core.Instance {
		body, _ := json.Marshal(req)
		httpReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/instances", bytes.NewReader(body))
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json")
		r, err := client.Do(httpReq)
		if err != nil {
			t.Fatalf("POST /instances (%s): %v", req.Slug, err)
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(r.Body)
			t.Fatalf("POST /instances (%s) status=%d body=%s", req.Slug, r.StatusCode, string(raw))
		}
		var out core.Instance
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatalf("decode deployed instance: %v", err)
		}
		return &out
	}

	realmA := deployViaWeb(core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "realm-a",
		GameID:           "dummy",
		DisplayName:      "Realm Alpha",
		RAMReservationMB: 160,
		RAMLimitMB:       256,
		IdleTimeoutMin:   0,
		Config: map[string]string{
			"SIM_SERVER_NAME": "RealmAlpha",
			"ADMIN_PASSWORD":  "secret",
			"FAKE_RAM_MB":     "16",
			"SIM_BUILD_ID":    "1000001",
		},
		PortOverrides:    map[string]int{"rest": portA},
		StartAfterDeploy: true,
	})
	if realmA.Status != core.StatusRunning {
		t.Fatalf("expected realm-a running after deploy, got %s", realmA.Status)
	}

	portsA, err := st.ListInstancePorts(ctx, realmA.ID)
	if err != nil || len(portsA) != 1 || portsA[0].BindAddr != "127.0.0.1" || portsA[0].HostPort != portA {
		t.Fatalf("unexpected port allocation for realm-a: %+v (err=%v)", portsA, err)
	}

	realmB := deployViaWeb(core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "realm-b",
		GameID:           "dummy",
		DisplayName:      "Realm Beta",
		RAMReservationMB: 160,
		RAMLimitMB:       256,
		IdleTimeoutMin:   1,
		Config: map[string]string{
			"SIM_SERVER_NAME": "RealmBeta",
			"ADMIN_PASSWORD":  "secret",
			"FAKE_RAM_MB":     "16",
			"SIM_BUILD_ID":    "1000001",
		},
		PortOverrides:    map[string]int{"rest": portB},
		StartAfterDeploy: false,
	})

	// =========================================================================
	// PILLAR 3: Live dummy-game lifecycle, active-player refusal, RAM eviction, idle auto-stop, update detection
	// =========================================================================
	baseURLA := fmt.Sprintf("http://127.0.0.1:%d", portA)

	// Join player Alice on realm-a.
	joinResp, err := http.Post(baseURLA+"/sim/join?name=Alice", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /sim/join: %v", err)
	}
	_ = joinResp.Body.Close()

	// Stopping realm-a while Alice is online MUST refuse with ErrPlayersOnline.
	if err := svc.StopInstance(ctx, core.Actor{Type: core.ActorCLI, ID: "e2e"}, realmA.ID, false); !errors.Is(err, core.ErrPlayersOnline) {
		t.Fatalf("expected ErrPlayersOnline stopping realm-a with Alice online, got %v", err)
	}

	// Starting realm-b while realm-a has Alice online MUST fail with ErrInsufficientRAM (160 + 160 > 256).
	if _, err := svc.StartInstance(ctx, core.Actor{Type: core.ActorCLI, ID: "e2e"}, realmB.ID); !errors.Is(err, core.ErrInsufficientRAM) {
		t.Fatalf("expected ErrInsufficientRAM while realm-a has active player, got %v", err)
	}

	// Alice leaves realm-a -> now 0 players.
	leaveResp, err := http.Post(baseURLA+"/sim/leave?name=Alice", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /sim/leave: %v", err)
	}
	_ = leaveResp.Body.Close()

	// Starting realm-b now evicts 0-player realm-a and succeeds!
	startResB, err := svc.StartInstance(ctx, core.Actor{Type: core.ActorCLI, ID: "e2e"}, realmB.ID)
	if err != nil {
		t.Fatalf("StartInstance(realm-b) after Alice left: %v", err)
	}
	if len(startResB.EvictedSlugs) != 1 || startResB.EvictedSlugs[0] != "realm-a" || startResB.ReclaimedRAMMB != 160 {
		t.Fatalf("expected realm-a eviction (160 MB), got %+v", startResB)
	}

	// Verify idle auto-stop on realm-b (IdleTimeoutMin=1) using fake clock.
	time.Sleep(100 * time.Millisecond) // Let idle watcher record initial idleSince timestamp.
	advanceClock(2 * time.Minute)
	waitUntil(t, 5*time.Second, "realm-b idle auto-stop", func() bool {
		cur, err := st.GetInstance(ctx, realmB.ID)
		return err == nil && cur.Status == core.StatusStopped
	})

	// Start realm-a again and test update detection via mock SteamCMD.
	if _, err := svc.StartInstance(ctx, core.Actor{Type: core.ActorCLI, ID: "e2e"}, realmA.ID); err != nil {
		t.Fatalf("restart realm-a: %v", err)
	}
	latestBuildID.Store("1000002")
	updResults, err := svc.CheckUpdates(ctx, "local")
	if err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	var foundUpdateA bool
	for _, r := range updResults {
		if r.Slug == "realm-a" && r.Status.UpdateAvailable && r.Status.LatestVersion == "1000002" {
			foundUpdateA = true
		}
	}
	if !foundUpdateA {
		t.Fatalf("expected update available (1000001 -> 1000002) for realm-a, got %+v", updResults)
	}

	// Verify Web UI dashboard shows Update Available badge.
	dashResp, err := client.Get(httpSrv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	dashHTML, _ := io.ReadAll(dashResp.Body)
	_ = dashResp.Body.Close()
	if !strings.Contains(string(dashHTML), "Update Available") {
		t.Fatalf("expected dashboard HTML to contain Update Available badge")
	}

	// =========================================================================
	// PILLAR 4: Crash (exit 137 / OWNER_ID) -> bounded auto-rollback (max 1) + Web banner + @Admin Discord alert
	// =========================================================================
	// Start Discord bot before crash so @Admin alert delivery is verified live.
	if err := bot.Start(ctx); err != nil {
		t.Fatalf("bot.Start: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	// Bad config update 1: triggers exit 137 (OOM_KILLED). Auto-rollback should restore healthy config & restart.
	cfgForm := url.Values{
		"cfg_SIM_SERVER_NAME":     {"BrokenRealm"},
		"cfg_ADMIN_PASSWORD":      {"secret"},
		"cfg_FAKE_RAM_MB":         {"16"},
		"cfg_SIM_BUILD_ID":        {"1000001"},
		"cfg_SIM_CRASH_ON_START":  {"true"},
		"cfg_SIM_CRASH_EXIT_CODE": {"137"},
		"cfg_SIM_CRASH_REASON":    {"oom"},
	}
	cfgReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/instances/"+realmA.ID+"/config", strings.NewReader(cfgForm.Encode()))
	cfgReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cfgReq.Header.Set("Accept", "application/json")
	cfgResp, err := client.Do(cfgReq)
	if err != nil {
		t.Fatalf("POST config crash 1: %v", err)
	}
	_ = cfgResp.Body.Close()
	if cfgResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on rolled-back config failure, got %d", cfgResp.StatusCode)
	}

	freshA, err := st.GetInstance(ctx, realmA.ID)
	if err != nil {
		t.Fatalf("GetInstance(realm-a) after rollback: %v", err)
	}
	if freshA.Status != core.StatusRunning || freshA.RollbackAttempts != 1 {
		t.Fatalf("expected realm-a running with RollbackAttempts=1 after auto-rollback, got status=%s attempts=%d", freshA.Status, freshA.RollbackAttempts)
	}
	if !strings.Contains(freshA.ConfigJSON, "RealmAlpha") {
		t.Fatalf("expected config restored to RealmAlpha after rollback, got %s", freshA.ConfigJSON)
	}
	if !strings.Contains(freshA.LastDiagnosisJSON, "OOM_KILLED") {
		t.Fatalf("expected OOM_KILLED diagnosis stored, got %s", freshA.LastDiagnosisJSON)
	}

	// Verify Web UI renders plain-English crash/diagnosis banner.
	detailResp, err := client.Get(httpSrv.URL + "/instances/" + realmA.ID)
	if err != nil {
		t.Fatalf("GET instance detail: %v", err)
	}
	detailHTML, _ := io.ReadAll(detailResp.Body)
	_ = detailResp.Body.Close()
	if !strings.Contains(string(detailHTML), "Server ran out of memory") {
		t.Fatalf("expected plain-English OOM crash banner on instance detail page")
	}

	// Verify @Admin Discord alert was sent.
	alerts := mockDiscordSess.alertMessages("ch-alerts")
	if len(alerts) == 0 || !strings.Contains(alerts[len(alerts)-1].Msg.Content, "<@&role-admin>") {
		t.Fatalf("expected @Admin Discord alert in ch-alerts, got %+v", alerts)
	}

	// Bad config update 2: missing OWNER_ID -> RollbackAttempts already == 1, MUST stop at StatusCrashed without looping!
	_, err = svc.UpdateInstanceConfig(ctx, core.Actor{Type: core.ActorWeb, ID: "admin"}, realmA.ID, map[string]string{
		"SIM_SERVER_NAME":      "MissingOwnerRealm",
		"ADMIN_PASSWORD":       "secret",
		"FAKE_RAM_MB":          "16",
		"SIM_REQUIRE_OWNER_ID": "true",
		"OWNER_ID":             "",
	}, nil)
	if err == nil {
		t.Fatalf("expected error on 2nd consecutive crash")
	}
	crashedA, _ := st.GetInstance(ctx, realmA.ID)
	if crashedA.Status != core.StatusCrashed || crashedA.RollbackAttempts != 1 {
		t.Fatalf("expected bounded rollback stop at StatusCrashed with attempts=1, got status=%s attempts=%d", crashedA.Status, crashedA.RollbackAttempts)
	}
	if !strings.Contains(crashedA.LastDiagnosisJSON, "MISSING_OWNER_ID") {
		t.Fatalf("expected MISSING_OWNER_ID diagnosis, got %s", crashedA.LastDiagnosisJSON)
	}

	// Restore valid config via Store/Service checkpoint and explicitly start to reset RollbackAttempts=0.
	if err := svc.RestoreBackup(ctx, core.Actor{Type: core.ActorWeb, ID: "admin"}, crashedA.LastCheckpointID); err != nil {
		t.Fatalf("RestoreBackup checkpoint: %v", err)
	}

	// =========================================================================
	// PILLAR 5: Discord [▶ Wake Server], [📋 Join Info] ephemeral Join Card, and @Player/@Admin RBAC
	// =========================================================================
	if len(mockDiscordSess.commands) != 8 {
		t.Fatalf("expected 8 slash commands registered, got %d", len(mockDiscordSess.commands))
	}
	if len(mockDiscordSess.pinned) == 0 {
		t.Fatalf("expected live status embed to be pinned")
	}

	// Unprivileged user clicking [▶ Wake Server] is denied.
	bot.HandleInteraction(&discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:      "ic-wake-unauth",
			Type:    discordgo.InteractionMessageComponent,
			GuildID: "guild-e2e",
			Member: &discordgo.Member{
				User:  &discordgo.User{ID: "u-guest", Username: "Guest"},
				Roles: []string{},
			},
			Data: discordgo.MessageComponentInteractionData{
				CustomID:      "rk:wake:realm-a",
				ComponentType: discordgo.ButtonComponent,
			},
		},
	})
	if resp := mockDiscordSess.lastResponse(); resp == nil || !strings.Contains(resp.Data.Content, "Permission denied") {
		t.Fatalf("expected permission denied for unauthorized wake button, got %+v", resp)
	}

	// @Player clicking [▶ Wake Server] wakes realm-a.
	prevFollowups := mockDiscordSess.followupCount()
	bot.HandleInteraction(&discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:      "ic-wake-player",
			Type:    discordgo.InteractionMessageComponent,
			GuildID: "guild-e2e",
			Member: &discordgo.Member{
				User:  &discordgo.User{ID: "u-player", Username: "Bob"},
				Roles: []string{"role-player"},
			},
			Data: discordgo.MessageComponentInteractionData{
				CustomID:      "rk:wake:realm-a",
				ComponentType: discordgo.ButtonComponent,
			},
		},
	})
	waitUntil(t, 10*time.Second, "discord wake followup", func() bool {
		return mockDiscordSess.followupCount() > prevFollowups
	})
	fu := mockDiscordSess.lastFollowup()
	if fu == nil || !strings.Contains(fu.Content, "Started") {
		t.Fatalf("expected wake followup confirmation, got %+v", fu)
	}
	wokenA, _ := st.GetInstance(ctx, realmA.ID)
	if wokenA.Status != core.StatusRunning || wokenA.RollbackAttempts != 0 {
		t.Fatalf("expected realm-a running with reset RollbackAttempts=0 after manual wake, got status=%s attempts=%d", wokenA.Status, wokenA.RollbackAttempts)
	}

	// @Player clicking [📋 Join Info] gets ephemeral Join Card with DDNS domain.
	bot.HandleInteraction(&discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:      "ic-join-player",
			Type:    discordgo.InteractionMessageComponent,
			GuildID: "guild-e2e",
			Member: &discordgo.Member{
				User:  &discordgo.User{ID: "u-player", Username: "Bob"},
				Roles: []string{"role-player"},
			},
			Data: discordgo.MessageComponentInteractionData{
				CustomID:      "rk:join:realm-a",
				ComponentType: discordgo.ButtonComponent,
			},
		},
	})
	joinAck := mockDiscordSess.lastResponse()
	if joinAck == nil || joinAck.Type != discordgo.InteractionResponseDeferredChannelMessageWithSource || joinAck.Data == nil || joinAck.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatalf("expected immediate ephemeral deferred ACK for Join Card, got %+v", joinAck)
	}
	joinFollowup := mockDiscordSess.lastFollowup()
	if joinFollowup == nil || joinFollowup.Flags&discordgo.MessageFlagsEphemeral == 0 || len(joinFollowup.Embeds) == 0 {
		t.Fatalf("expected ephemeral Join Card embed in followup, got %+v", joinFollowup)
	}
	joinEmbedBytes, _ := json.Marshal(joinFollowup.Embeds[0])
	if !strings.Contains(string(joinEmbedBytes), "e2e-realm.duckdns.org") {
		t.Fatalf("expected DDNS domain in Join Card embed, got %s", string(joinEmbedBytes))
	}

	// @Player trying /backup (@Admin only) is denied.
	bot.HandleInteraction(&discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:      "ic-backup-player",
			Type:    discordgo.InteractionApplicationCommand,
			GuildID: "guild-e2e",
			Member: &discordgo.Member{
				User:  &discordgo.User{ID: "u-player", Username: "Bob"},
				Roles: []string{"role-player"},
			},
			Data: discordgo.ApplicationCommandInteractionData{
				Name: "backup",
				Options: []*discordgo.ApplicationCommandInteractionDataOption{
					{Name: "server", Type: discordgo.ApplicationCommandOptionString, Value: "realm-a"},
				},
			},
		},
	})
	if resp := mockDiscordSess.lastResponse(); resp == nil || !strings.Contains(resp.Data.Content, "Permission denied") {
		t.Fatalf("expected permission denied for @Player calling /backup, got %+v", resp)
	}

	// Join a player on realm-a, confirm @Player /stop is denied, and @Admin /stop force:true succeeds.
	joinResp2, err := http.Post(baseURLA+"/sim/join?name=Charlie", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /sim/join Charlie: %v", err)
	}
	_ = joinResp2.Body.Close()

	prevFollowups = mockDiscordSess.followupCount()
	bot.HandleInteraction(&discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:      "ic-stop-player",
			Type:    discordgo.InteractionApplicationCommand,
			GuildID: "guild-e2e",
			Member: &discordgo.Member{
				User:  &discordgo.User{ID: "u-player", Username: "Bob"},
				Roles: []string{"role-player"},
			},
			Data: discordgo.ApplicationCommandInteractionData{
				Name: "stop",
				Options: []*discordgo.ApplicationCommandInteractionDataOption{
					{Name: "server", Type: discordgo.ApplicationCommandOptionString, Value: "realm-a"},
				},
			},
		},
	})
	waitUntil(t, 5*time.Second, "player stop refusal followup", func() bool {
		return mockDiscordSess.followupCount() > prevFollowups
	})
	if fu := mockDiscordSess.lastFollowup(); fu == nil || !strings.Contains(strings.ToLower(fu.Content), "denied") {
		t.Fatalf("expected @Player stop refusal while players online, got %+v", fu)
	}

	prevFollowups = mockDiscordSess.followupCount()
	bot.HandleInteraction(&discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:      "ic-stop-admin-force",
			Type:    discordgo.InteractionApplicationCommand,
			GuildID: "guild-e2e",
			Member: &discordgo.Member{
				User:  &discordgo.User{ID: "u-admin", Username: "Admin"},
				Roles: []string{"role-admin"},
			},
			Data: discordgo.ApplicationCommandInteractionData{
				Name: "stop",
				Options: []*discordgo.ApplicationCommandInteractionDataOption{
					{Name: "server", Type: discordgo.ApplicationCommandOptionString, Value: "realm-a"},
					{Name: "force", Type: discordgo.ApplicationCommandOptionBoolean, Value: true},
				},
			},
		},
	})
	waitUntil(t, 5*time.Second, "admin force stop followup", func() bool {
		return mockDiscordSess.followupCount() > prevFollowups
	})
	stoppedA, _ := st.GetInstance(ctx, realmA.ID)
	if stoppedA.Status != core.StatusStopped {
		t.Fatalf("expected realm-a stopped after @Admin force stop, got %s", stoppedA.Status)
	}

	// =========================================================================
	// PILLAR 6: Backup creation (.tar.zst), Web UI download, restore, and age-encrypted export/import rebuild
	// =========================================================================
	sentinelPath := filepath.Join(stoppedA.DataDir, "world", "e2e_sentinel.txt")
	if err := os.MkdirAll(filepath.Dir(sentinelPath), 0o755); err != nil {
		t.Fatalf("mkdir world dir: %v", err)
	}
	if err := os.WriteFile(sentinelPath, []byte("e2e-golden-world-data\n"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	bkpForm := url.Values{
		"instance_id": {realmA.ID},
		"kind":        {"manual"},
		"tag":         {"e2e-golden"},
	}
	bkpReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/backups/create", strings.NewReader(bkpForm.Encode()))
	bkpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bkpReq.Header.Set("Accept", "application/json")
	bkpResp, err := client.Do(bkpReq)
	if err != nil {
		t.Fatalf("POST /backups/create: %v", err)
	}
	var createdBackup core.Backup
	_ = json.NewDecoder(bkpResp.Body).Decode(&createdBackup)
	_ = bkpResp.Body.Close()
	if bkpResp.StatusCode != http.StatusCreated || createdBackup.ID == "" {
		t.Fatalf("unexpected backup create response: status=%d backup=%+v", bkpResp.StatusCode, createdBackup)
	}

	// Download .tar.zst via Web UI and verify it decodes cleanly as a tar.zst containing world/e2e_sentinel.txt.
	dlResp, err := client.Get(httpSrv.URL + "/backups/" + createdBackup.ID + "/download")
	if err != nil {
		t.Fatalf("GET backup download: %v", err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || len(dlBytes) == 0 {
		t.Fatalf("unexpected backup download status=%d size=%d", dlResp.StatusCode, len(dlBytes))
	}
	zr, err := zstd.NewReader(bytes.NewReader(dlBytes))
	if err != nil {
		t.Fatalf("zstd.NewReader on downloaded backup: %v", err)
	}
	tr := tar.NewReader(zr)
	var sawSentinel bool
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next on downloaded backup: %v", err)
		}
		if strings.HasSuffix(hdr.Name, "world/e2e_sentinel.txt") {
			sawSentinel = true
		}
	}
	zr.Close()
	if !sawSentinel {
		t.Fatalf("downloaded .tar.zst backup missing world/e2e_sentinel.txt")
	}

	// Corrupt/remove sentinel on disk, then restore via Web UI.
	if err := os.Remove(sentinelPath); err != nil {
		t.Fatalf("remove sentinel: %v", err)
	}
	restReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/backups/"+createdBackup.ID+"/restore", nil)
	restReq.Header.Set("Accept", "application/json")
	restResp, err := client.Do(restReq)
	if err != nil {
		t.Fatalf("POST backup restore: %v", err)
	}
	_ = restResp.Body.Close()
	if restResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on backup restore, got %d", restResp.StatusCode)
	}
	restoredSentinel, err := os.ReadFile(sentinelPath)
	if err != nil || string(restoredSentinel) != "e2e-golden-world-data\n" {
		t.Fatalf("expected restored sentinel file, got %q (err=%v)", string(restoredSentinel), err)
	}

	// Export age-encrypted realmkeep.yaml via Web UI.
	expForm := url.Values{
		"include_secrets": {"true"},
		"passphrase":      {"e2e-age-passphrase"},
	}
	expResp, err := client.PostForm(httpSrv.URL+"/settings/export", expForm)
	if err != nil {
		t.Fatalf("POST /settings/export: %v", err)
	}
	exportedAge, _ := io.ReadAll(expResp.Body)
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusOK || !strings.Contains(string(exportedAge), "-----BEGIN AGE ENCRYPTED FILE-----") {
		t.Fatalf("expected age-encrypted export from Web UI, got status=%d body=%s", expResp.StatusCode, string(exportedAge))
	}

	// Rebuild into a brand-new SQLite store and core.Service from the age-encrypted export.
	rebuiltDir := t.TempDir()
	rebuiltDB := filepath.Join(rebuiltDir, "rebuilt.db")
	rebuiltStore, err := store.Open(ctx, rebuiltDB)
	if err != nil {
		t.Fatalf("store.Open rebuilt: %v", err)
	}
	defer rebuiltStore.Close()

	rebuiltSim := docker.NewProcessSimRunner(dummyBin)
	rebuiltSvc, err := core.NewService(core.Dependencies{
		Store:   rebuiltStore,
		Docker:  rebuiltSim,
		Catalog: cat,
	})
	if err != nil {
		t.Fatalf("rebuilt NewService: %v", err)
	}

	impRes, err := config.ImportYAML(ctx, rebuiltSvc, core.Actor{Type: core.ActorCLI, ID: "e2e-rebuild"}, exportedAge, "e2e-age-passphrase")
	if err != nil {
		t.Fatalf("config.ImportYAML(age): %v", err)
	}
	if impRes.HostID != "local" || len(impRes.InstancesDeployed) != 2 {
		t.Fatalf("unexpected rebuilt ImportResult: %+v", impRes)
	}
	rebuiltDDNS, err := rebuiltStore.GetSetting(ctx, "network.ddns_domain")
	if err != nil || rebuiltDDNS.Value != "e2e-realm.duckdns.org" {
		t.Fatalf("expected rebuilt ddns setting, got %+v (err=%v)", rebuiltDDNS, err)
	}
	rebuiltA, err := rebuiltStore.GetInstanceBySlug(ctx, "local", "realm-a")
	if err != nil || !strings.Contains(rebuiltA.ConfigJSON, "RealmAlpha") {
		t.Fatalf("expected rebuilt realm-a config, got %+v (err=%v)", rebuiltA, err)
	}

	// Verify audit trail captured CLI, Web, Discord, and System actors.
	audits, err := st.ListAudit(ctx, 200)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	seenActors := make(map[core.ActorType]bool)
	for _, a := range audits {
		seenActors[a.ActorType] = true
	}
	for _, want := range []core.ActorType{core.ActorCLI, core.ActorWeb, core.ActorDiscord, core.ActorSystem} {
		if !seenActors[want] {
			t.Fatalf("expected audit_log entries from actor_type=%q; seen=%+v", want, seenActors)
		}
	}
}
