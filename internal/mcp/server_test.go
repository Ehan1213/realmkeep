package mcp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/trace"
)

// --- Test Fakes ---

type fakeDocker struct {
	state       string
	exitCode    int
	oomKilled   bool
	logsText    string
	startCalls  int
	stopCalls   int
	restartCall int
	pullCalls   int
}

func (f *fakeDocker) Deploy(_ context.Context, _ core.DeployRequest) (*core.ContainerInfo, error) {
	return &core.ContainerInfo{ID: "ctr-1", State: "created", ImageDigest: "sha256:abc"}, nil
}

func (f *fakeDocker) Start(_ context.Context, _ string) error {
	f.startCalls++
	f.state = "running"
	return nil
}

func (f *fakeDocker) Stop(_ context.Context, _ string, _ time.Duration) error {
	f.stopCalls++
	f.state = "exited"
	return nil
}

func (f *fakeDocker) Restart(_ context.Context, _ string, _ time.Duration) error {
	f.restartCall++
	f.state = "running"
	return nil
}

func (f *fakeDocker) Remove(_ context.Context, _ string, _ bool) error { return nil }

func (f *fakeDocker) Inspect(_ context.Context, _ string) (*core.ContainerInfo, error) {
	st := f.state
	if st == "" {
		st = "running"
	}
	return &core.ContainerInfo{
		ID:          "ctr-1",
		Name:        "rk-test",
		State:       st,
		ExitCode:    f.exitCode,
		OOMKilled:   f.oomKilled,
		Health:      "healthy",
		ImageDigest: "sha256:updated",
	}, nil
}

func (f *fakeDocker) Stats(_ context.Context, _ string) (*core.ContainerStats, error) {
	return &core.ContainerStats{CPUPercent: 12.5, MemoryUsageMB: 1024, MemoryLimitMB: 4096}, nil
}

func (f *fakeDocker) Logs(_ context.Context, _ string, _ core.LogOptions) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(f.logsText)), nil
}

func (f *fakeDocker) Exec(_ context.Context, _ string, _ []string) (*core.ExecResult, error) {
	return &core.ExecResult{ExitCode: 0}, nil
}

func (f *fakeDocker) PullImage(_ context.Context, _ string) (string, error) {
	f.pullCalls++
	return "sha256:newdigest", nil
}

type fakeDoctor struct{}

func (f *fakeDoctor) Run(_ context.Context, hostID string) (*core.DoctorReport, error) {
	return &core.DoctorReport{
		HostID: hostID,
		Checks: []core.DoctorCheckResult{
			{ID: "ufw", Name: "UFW Firewall", Status: core.DoctorPass, Summary: "UFW active"},
		},
		GeneratedAt: time.Now().UTC(),
	}, nil
}

type fakeBackupDest struct{}

func (f *fakeBackupDest) Name() string { return "fake-local" }

func (f *fakeBackupDest) Save(_ context.Context, req core.BackupSaveRequest) (*core.BackupArtifact, error) {
	return &core.BackupArtifact{
		Path:      "/tmp/fake-backup-" + req.InstanceID + ".tar.zst",
		SizeBytes: 12345,
		SHA256:    strings.Repeat("a", 64),
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (f *fakeBackupDest) Restore(_ context.Context, _ core.BackupRestoreRequest) error { return nil }
func (f *fakeBackupDest) List(_ context.Context, _, _ string) ([]core.BackupArtifact, error) {
	return nil, nil
}
func (f *fakeBackupDest) Delete(_ context.Context, _ string) error { return nil }
func (f *fakeBackupDest) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

type testEnv struct {
	svc    *core.Service
	srv    *Server
	docker *fakeDocker
	traces *trace.RingStore
	token  string
	hostID string
	instID string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cat, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("catalog registry: %v", err)
	}

	dk := &fakeDocker{
		state: "stopped",
		logsText: strings.Join([]string{
			"2026-12-30T10:00:00Z INFO starting server",
			"2026-12-30T10:00:01Z WARN Authorization: Bearer super-secret-jwt-token",
			"2026-12-30T10:00:02Z DEBUG RCON_PASSWORD=my-rcon-secret DISCORD_TOKEN=bot-secret-xyz",
			"2026-12-30T10:00:03Z DEBUG age key AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
			"2026-12-30T10:00:04Z ERROR java.lang.OutOfMemoryError: Java heap space",
		}, "\n"),
	}
	tr := trace.NewRingStore(100, nil, false)

	dataDir := t.TempDir()
	svc, err := core.NewService(core.Dependencies{
		Store:           st,
		Docker:          dk,
		Doctor:          &fakeDoctor{},
		BackupDest:      &fakeBackupDest{},
		Catalog:         cat,
		Translator:      diagnose.NewTranslator(),
		TraceStore:      tr,
		HealthPollEvery: 5 * time.Millisecond,
		StartupTimeout:  2 * time.Second,
		DiskFreeFunc: func(string) (uint64, uint64, error) {
			return 100 << 30, 50 << 30, nil
		},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	profJSON, _ := json.Marshal(core.HostProfile{
		Hostname:   "realmkeep-box",
		OSVersion:  "Ubuntu 24.04",
		CPUModel:   "AMD Ryzen 5",
		CPUCores:   8,
		RAMTotalMB: 16384,
		RAMAvailMB: 12000,
	})
	host := &core.Host{
		ID:          "local",
		Name:        "realmkeep-box",
		Hostname:    "realmkeep-box",
		OSVersion:   "Ubuntu 24.04",
		CPUModel:    "AMD Ryzen 5",
		CPUCores:    8,
		RAMTotalMB:  16384,
		DataPath:    dataDir,
		BackupPath:  filepath.Join(dataDir, "backups"),
		IsLocal:     true,
		ProfileJSON: string(profJSON),
	}
	if err := svc.RegisterHost(ctx, core.Actor{Type: core.ActorSystem, ID: "test"}, host); err != nil {
		t.Fatalf("register host: %v", err)
	}

	instDataDir := filepath.Join(dataDir, "mc-main", "data")
	if err := os.MkdirAll(instDataDir, 0o755); err != nil {
		t.Fatalf("mkdir inst data: %v", err)
	}
	inst := &core.Instance{
		ID:               "inst-mc-1",
		HostID:           "local",
		Slug:             "mc-main",
		GameID:           "minecraft",
		DisplayName:      "Main SMP",
		Image:            "itzg/minecraft-server:latest",
		Status:           core.StatusStopped,
		DesiredState:     "stopped",
		RAMReservationMB: 2048,
		RAMLimitMB:       4096,
		CPULimit:         2.0,
		DataDir:          instDataDir,
		ConfigJSON:       `{"EULA":"TRUE","MAX_PLAYERS":"10","RCON_PASSWORD":"super-secret-rcon-pw","MOTD":"Welcome"}`,
		EnvJSON:          `{"DISCORD_TOKEN":"secret-discord-token-123","CUSTOM_FLAG":"ok"}`,
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("create instance: %v", err)
	}

	// Create a backup with a secret in ConfigSnapshotJSON to ensure list_backups does not leak it.
	if err := st.CreateBackup(ctx, &core.Backup{
		ID:                 "bkp-1",
		HostID:             "local",
		InstanceID:         inst.ID,
		Kind:               core.BackupKindManual,
		Tag:                "initial",
		ArchivePath:        "/tmp/bkp-1.tar.zst",
		SizeBytes:          4096,
		SHA256:             strings.Repeat("b", 64),
		ConfigSnapshotJSON: `{"config":{"RCON_PASSWORD":"super-secret-rcon-pw"}}`,
		Status:             "completed",
		CreatedAt:          time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create backup: %v", err)
	}

	token, err := RotateToken(ctx, svc, core.Actor{Type: core.ActorWeb, ID: "admin"})
	if err != nil {
		t.Fatalf("rotate token: %v", err)
	}

	srv := NewServer(svc, ServerOptions{
		Version: "1.0.0-test",
		HostID:  "local",
		Catalog: cat,
	})

	return &testEnv{
		svc:    svc,
		srv:    srv,
		docker: dk,
		traces: tr,
		token:  token,
		hostID: host.ID,
		instID: inst.ID,
	}
}

func (e *testEnv) setEnabled(t *testing.T, enabled bool) {
	t.Helper()
	val := "false"
	if enabled {
		val = "true"
	}
	if err := e.svc.SetSetting(context.Background(), core.Actor{Type: core.ActorWeb, ID: "admin"}, core.Setting{
		Key:   SettingEnabled,
		Value: val,
	}); err != nil {
		t.Fatalf("set enabled: %v", err)
	}
}

func (e *testEnv) setMode(t *testing.T, mode string) {
	t.Helper()
	if err := e.svc.SetSetting(context.Background(), core.Actor{Type: core.ActorWeb, ID: "admin"}, core.Setting{
		Key:   SettingMode,
		Value: mode,
	}); err != nil {
		t.Fatalf("set mode: %v", err)
	}
}

func (e *testEnv) postRPC(t *testing.T, method string, params any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://realmkeep.local:8080/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func decodeRPCResponse(t *testing.T, rec *httptest.ResponseRecorder) rpcResponse {
	t.Helper()
	var resp rpcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rpc response (body=%q): %v", rec.Body.String(), err)
	}
	return resp
}

// --- Security & Protocol Tests ---

func TestMCPDisabledReturns404(t *testing.T) {
	env := newTestEnv(t)

	rec := env.postRPC(t, "initialize", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when disabled, got %d", rec.Code)
	}

	// Even GET returns 404 when disabled.
	req := httptest.NewRequest(http.MethodGet, "http://realmkeep.local:8080/mcp", nil)
	recGet := httptest.NewRecorder()
	env.srv.ServeHTTP(recGet, req)
	if recGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on GET when disabled, got %d", recGet.Code)
	}
}

func TestMCPMethodNotAllowed(t *testing.T) {
	env := newTestEnv(t)
	env.setEnabled(t, true)

	req := httptest.NewRequest(http.MethodGet, "http://realmkeep.local:8080/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+env.token)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /mcp, got %d", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
		t.Fatalf("expected Allow: POST, got %q", allow)
	}
}

func TestMCPAuthBearerToken(t *testing.T) {
	env := newTestEnv(t)
	env.setEnabled(t, true)

	cases := []struct {
		name string
		auth string
	}{
		{"missing header", ""},
		{"wrong scheme", "Basic dXNlcjpwYXNz"},
		{"wrong token", "Bearer rk_mcp_deadbeef"},
		{"empty bearer", "Bearer "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.postRPC(t, "ping", nil, map[string]string{"Authorization": tc.auth})
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d (body=%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestMCPOriginCSRFRejection(t *testing.T) {
	env := newTestEnv(t)
	env.setEnabled(t, true)

	// Foreign Origin -> 403
	rec := env.postRPC(t, "ping", nil, map[string]string{"Origin": "https://evil.example.com"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for foreign origin, got %d", rec.Code)
	}

	// Origin: null -> 403
	recNull := env.postRPC(t, "ping", nil, map[string]string{"Origin": "null"})
	if recNull.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for null origin, got %d", recNull.Code)
	}

	// Sec-Fetch-Site: cross-site -> 403
	recCross := env.postRPC(t, "ping", nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if recCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site Sec-Fetch-Site, got %d", recCross.Code)
	}

	// Same-host Origin -> 200
	recSame := env.postRPC(t, "ping", nil, map[string]string{"Origin": "http://realmkeep.local:8080"})
	if recSame.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-host origin, got %d", recSame.Code)
	}
}

func TestMCPInitializeAndNotifications(t *testing.T) {
	env := newTestEnv(t)
	env.setEnabled(t, true)

	rec := env.postRPC(t, "initialize", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeRPCResponse(t, rec)
	if resp.Error != nil {
		t.Fatalf("unexpected rpc error: %+v", resp.Error)
	}
	resMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resp.Result)
	}
	if resMap["protocolVersion"] != ProtocolVersion {
		t.Fatalf("unexpected protocolVersion: %v", resMap["protocolVersion"])
	}
	serverInfo := resMap["serverInfo"].(map[string]any)
	if serverInfo["name"] != "realmkeep" || serverInfo["version"] != "1.0.0-test" {
		t.Fatalf("unexpected serverInfo: %+v", serverInfo)
	}

	// notifications/initialized -> 202 Accepted
	raw := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	req := httptest.NewRequest(http.MethodPost, "http://realmkeep.local:8080/mcp", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+env.token)
	recNotif := httptest.NewRecorder()
	env.srv.ServeHTTP(recNotif, req)
	if recNotif.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for notifications/initialized, got %d", recNotif.Code)
	}
}

func TestMCPToolsListFilteringAndHardBlockedAbsent(t *testing.T) {
	env := newTestEnv(t)
	env.setEnabled(t, true)

	getToolNames := func() map[string]bool {
		rec := env.postRPC(t, "tools/list", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/list status=%d", rec.Code)
		}
		resp := decodeRPCResponse(t, rec)
		resMap := resp.Result.(map[string]any)
		rawTools := resMap["tools"].([]any)
		names := make(map[string]bool, len(rawTools))
		for _, item := range rawTools {
			m := item.(map[string]any)
			names[m["name"].(string)] = true
		}
		return names
	}

	readOnlyTools := []string{
		"list_hosts", "get_host_profile", "list_instances", "get_instance_status",
		"get_instance_logs", "diagnose_instance", "run_network_doctor", "list_backups", "get_game_catalog",
	}
	operatorTools := []string{
		"start_instance", "stop_instance", "restart_instance",
		"backup_instance", "update_instance_config", "apply_instance_update",
	}
	hardBlocked := []string{
		"exec", "shell", "rcon_exec", "delete_instance", "wipe_world", "world_delete",
		"change_password", "reset_password", "disable_firewall", "export_secrets",
	}

	// Default mode is readonly.
	roNames := getToolNames()
	if len(roNames) != len(readOnlyTools) {
		t.Fatalf("expected %d read-only tools, got %d: %v", len(readOnlyTools), len(roNames), roNames)
	}
	for _, name := range readOnlyTools {
		if !roNames[name] {
			t.Errorf("missing read-only tool %q", name)
		}
	}
	for _, name := range operatorTools {
		if roNames[name] {
			t.Errorf("operator tool %q must not appear in readonly mode", name)
		}
	}

	// Switch to operator mode.
	env.setMode(t, ModeOperator)
	opNames := getToolNames()
	if len(opNames) != len(readOnlyTools)+len(operatorTools) {
		t.Fatalf("expected %d operator tools, got %d", len(readOnlyTools)+len(operatorTools), len(opNames))
	}
	for _, name := range append(readOnlyTools, operatorTools...) {
		if !opNames[name] {
			t.Errorf("missing tool %q in operator mode", name)
		}
	}
	for _, name := range hardBlocked {
		if opNames[name] {
			t.Errorf("hard-blocked tool %q must never be registered", name)
		}
	}
}

func TestMCPReadOnlyToolsAuditAndSecretRedaction(t *testing.T) {
	env := newTestEnv(t)
	env.setEnabled(t, true)
	env.setMode(t, ModeReadOnly)

	callTool := func(name string, args map[string]any) string {
		t.Helper()
		rec := env.postRPC(t, "tools/call", map[string]any{
			"name":      name,
			"arguments": args,
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("tool %s HTTP status=%d", name, rec.Code)
		}
		resp := decodeRPCResponse(t, rec)
		if resp.Error != nil {
			t.Fatalf("tool %s rpc error: %+v", name, resp.Error)
		}
		resMap := resp.Result.(map[string]any)
		if isErr, _ := resMap["isError"].(bool); isErr {
			t.Fatalf("tool %s returned isError=true: %+v", name, resMap)
		}
		content := resMap["content"].([]any)
		return content[0].(map[string]any)["text"].(string)
	}

	forbiddenSecrets := []string{
		"super-secret-rcon-pw",
		"secret-discord-token-123",
		"super-secret-jwt-token",
		"my-rcon-secret",
		"bot-secret-xyz",
		"AGE-SECRET-KEY-1QQQ",
	}
	assertNoSecrets := func(toolName, output string) {
		t.Helper()
		for _, sec := range forbiddenSecrets {
			if strings.Contains(output, sec) {
				t.Fatalf("tool %s leaked secret %q in output:\n%s", toolName, sec, output)
			}
		}
	}

	outHosts := callTool("list_hosts", nil)
	if !strings.Contains(outHosts, "realmkeep-box") {
		t.Fatalf("list_hosts missing host: %s", outHosts)
	}

	outProf := callTool("get_host_profile", map[string]any{"host_id": "local"})
	if !strings.Contains(outProf, "AMD Ryzen 5") {
		t.Fatalf("get_host_profile missing CPU: %s", outProf)
	}

	outInsts := callTool("list_instances", nil)
	assertNoSecrets("list_instances", outInsts)
	if !strings.Contains(outInsts, "<REDACTED>") {
		t.Fatalf("expected <REDACTED> in list_instances config/env: %s", outInsts)
	}

	outStatus := callTool("get_instance_status", map[string]any{"instance_id": "mc-main"})
	assertNoSecrets("get_instance_status", outStatus)

	outLogs := callTool("get_instance_logs", map[string]any{"instance_id": env.instID, "tail": 50})
	assertNoSecrets("get_instance_logs", outLogs)
	if !strings.Contains(outLogs, "<REDACTED>") {
		t.Fatalf("expected redacted markers in logs: %s", outLogs)
	}

	outDiag := callTool("diagnose_instance", map[string]any{"instance_id": env.instID})
	assertNoSecrets("diagnose_instance", outDiag)
	if !strings.Contains(outDiag, "OOM_KILLED") {
		t.Fatalf("expected OOM_KILLED diagnosis, got: %s", outDiag)
	}

	outDoctor := callTool("run_network_doctor", nil)
	if !strings.Contains(outDoctor, "UFW Firewall") {
		t.Fatalf("unexpected doctor output: %s", outDoctor)
	}

	outBackups := callTool("list_backups", map[string]any{"instance_id": env.instID})
	assertNoSecrets("list_backups", outBackups)
	if !strings.Contains(outBackups, "bkp-1") {
		t.Fatalf("list_backups missing bkp-1: %s", outBackups)
	}

	outCatalog := callTool("get_game_catalog", map[string]any{"game_id": "minecraft"})
	if !strings.Contains(outCatalog, "minecraft") {
		t.Fatalf("get_game_catalog missing minecraft: %s", outCatalog)
	}

	// Verify audit_log has ActorMCP entries for read-only tool calls.
	audits, err := env.svc.ListAudit(context.Background(), 50)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	mcpActions := make(map[string]bool)
	for _, a := range audits {
		if a.ActorType == core.ActorMCP && a.Status == "ok" {
			mcpActions[a.Action] = true
		}
	}
	for _, expected := range []string{
		"mcp.tool.list_hosts",
		"mcp.tool.get_instance_logs",
		"mcp.tool.diagnose_instance",
		"mcp.tool.get_game_catalog",
	} {
		if !mcpActions[expected] {
			t.Errorf("missing ActorMCP audit entry for %s", expected)
		}
	}
}

func TestMCPOperatorToolsRejectedInReadOnlyAndAllowedInOperator(t *testing.T) {
	env := newTestEnv(t)
	env.setEnabled(t, true)
	env.setMode(t, ModeReadOnly)

	// Operator tool must be rejected in readonly mode.
	rec := env.postRPC(t, "tools/call", map[string]any{
		"name":      "start_instance",
		"arguments": map[string]any{"instance_id": env.instID},
	}, nil)
	resp := decodeRPCResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != errCodeForbidden {
		t.Fatalf("expected forbidden rpc error in readonly mode, got %+v", resp)
	}
	if env.docker.startCalls != 0 {
		t.Fatalf("docker Start should not have been called in readonly mode")
	}

	// Hard-blocked tool must be rejected even in operator mode.
	env.setMode(t, ModeOperator)
	recBlocked := env.postRPC(t, "tools/call", map[string]any{
		"name":      "delete_instance",
		"arguments": map[string]any{"instance_id": env.instID},
	}, nil)
	respBlocked := decodeRPCResponse(t, recBlocked)
	if respBlocked.Error == nil || respBlocked.Error.Code != errCodeMethodNotFound {
		t.Fatalf("expected method not found for hard-blocked tool, got %+v", respBlocked)
	}

	// Operator tools succeed in operator mode.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"start_instance", map[string]any{"instance_id": env.instID}},
		{"restart_instance", map[string]any{"instance_id": env.instID}},
		{"backup_instance", map[string]any{"instance_id": env.instID, "tag": "mcp-test"}},
		{"update_instance_config", map[string]any{
			"instance_id": env.instID,
			"config":      map[string]string{"MAX_PLAYERS": "20", "RCON_PASSWORD": "<REDACTED>"},
		}},
		{"apply_instance_update", map[string]any{"instance_id": env.instID}},
		{"stop_instance", map[string]any{"instance_id": env.instID, "force": true}},
	} {
		recOp := env.postRPC(t, "tools/call", map[string]any{
			"name":      tc.name,
			"arguments": tc.args,
		}, nil)
		respOp := decodeRPCResponse(t, recOp)
		if respOp.Error != nil {
			t.Fatalf("operator tool %s failed with rpc error: %+v", tc.name, respOp.Error)
		}
		resMap := respOp.Result.(map[string]any)
		if isErr, _ := resMap["isError"].(bool); isErr {
			t.Fatalf("operator tool %s returned isError=true: %+v", tc.name, resMap)
		}
	}

	// Confirm update_instance_config preserved existing RCON_PASSWORD when "<REDACTED>" was sent.
	inst, err := env.svc.Store().GetInstance(context.Background(), env.instID)
	if err != nil {
		t.Fatalf("get instance: %v", err)
	}
	cfg := parseJSONMap(inst.ConfigJSON)
	if cfg["MAX_PLAYERS"] != "20" {
		t.Fatalf("expected MAX_PLAYERS=20, got %q", cfg["MAX_PLAYERS"])
	}
	if cfg["RCON_PASSWORD"] != "super-secret-rcon-pw" {
		t.Fatalf("expected existing RCON_PASSWORD preserved, got %q", cfg["RCON_PASSWORD"])
	}
}

// --- Skills Manager Tests ---

func buildTarGz(t *testing.T, entries []struct {
	name     string
	body     string
	typeflag byte
	linkname string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if tf == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", e.name, err)
		}
		if tf == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write tar body %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestDefaultSkillsURL(t *testing.T) {
	if got := DefaultSkillsURL("dev"); !strings.Contains(got, "/releases/latest/download/realmkeep-skills.tar.gz") {
		t.Fatalf("unexpected dev url: %s", got)
	}
	if got := DefaultSkillsURL("1.0.0"); !strings.Contains(got, "/releases/download/v1.0.0/realmkeep-skills.tar.gz") {
		t.Fatalf("unexpected 1.0.0 url: %s", got)
	}
	if got := DefaultChecksumsURL("v1.2.3"); !strings.Contains(got, "/releases/download/v1.2.3/SHA256SUMS") {
		t.Fatalf("unexpected checksums url: %s", got)
	}
}

func TestExtractSkillsTarGzSecurity(t *testing.T) {
	badCases := []struct {
		name     string
		entry    string
		typeflag byte
		linkname string
	}{
		{"parent traversal", "../escape.txt", tar.TypeReg, ""},
		{"nested traversal", "skills/../../escape.txt", tar.TypeReg, ""},
		{"absolute path", "/etc/evil.txt", tar.TypeReg, ""},
		{"backslash traversal", `skills\..\evil.txt`, tar.TypeReg, ""},
		{"symlink rejected", "skills/link", tar.TypeSymlink, "/etc/passwd"},
		{"hardlink rejected", "skills/hardlink", tar.TypeLink, "skills/SKILL.md"},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			archive := buildTarGz(t, []struct {
				name     string
				body     string
				typeflag byte
				linkname string
			}{
				{name: tc.entry, body: "boom", typeflag: tc.typeflag, linkname: tc.linkname},
			})
			dest := filepath.Join(t.TempDir(), "skills")
			if _, err := ExtractSkillsTarGz(bytes.NewReader(archive), dest); err == nil {
				t.Fatalf("expected extraction error for %s, got nil", tc.name)
			}
		})
	}
}

func TestSkillsInstallAndVerifyChecksum(t *testing.T) {
	archive := buildTarGz(t, []struct {
		name     string
		body     string
		typeflag byte
		linkname string
	}{
		{name: "realmkeep-ops/", typeflag: tar.TypeDir},
		{name: "realmkeep-ops/SKILL.md", body: "# Realmkeep Ops\n"},
		{name: "realmkeep-ops/runbooks/crash-triage.md", body: "# Crash Triage\n"},
	})
	sum := sha256.Sum256(archive)
	goodHex := hex.EncodeToString(sum[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realmkeep-skills.tar.gz":
			_, _ = w.Write(archive)
		case "/SHA256SUMS":
			_, _ = w.Write([]byte(goodHex + "  realmkeep-skills.tar.gz\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	// 1. Install via sibling SHA256SUMS lookup.
	dest := filepath.Join(t.TempDir(), "skills")
	mgr := NewSkillsManager(dest, "v1.0.0")
	mgr.ArchiveURL = ts.URL + "/realmkeep-skills.tar.gz"
	mgr.HTTPClient = ts.Client()

	info, err := mgr.Install(context.Background())
	if err != nil {
		t.Fatalf("install skills: %v", err)
	}
	if !info.Installed || info.Version != "v1.0.0" || len(info.Files) != 2 {
		t.Fatalf("unexpected SkillsInfo: %+v", info)
	}

	// 2. Reject SHA-256 mismatch.
	mgrBad := NewSkillsManager(filepath.Join(t.TempDir(), "skills-bad"), "v1.0.0")
	mgrBad.ArchiveURL = ts.URL + "/realmkeep-skills.tar.gz"
	mgrBad.ExpectedSHA256 = strings.Repeat("0", 64)
	mgrBad.HTTPClient = ts.Client()
	if _, err := mgrBad.Install(context.Background()); err == nil {
		t.Fatalf("expected checksum mismatch error, got nil")
	}
}

func TestReconcileSkillsAfterHealthz(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	archive := buildTarGz(t, []struct {
		name     string
		body     string
		typeflag byte
		linkname string
	}{
		{name: "realmkeep-ops/SKILL.md", body: "# Realmkeep Ops\n"},
	})
	sum := sha256.Sum256(archive)
	goodHex := hex.EncodeToString(sum[:])

	var healthzHits atomic.Int32
	var downloadHits atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if healthzHits.Add(1) < 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/realmkeep-skills.tar.gz":
			downloadHits.Add(1)
			_, _ = w.Write(archive)
		case "/SHA256SUMS":
			_, _ = w.Write([]byte(goodHex + "  realmkeep-skills.tar.gz\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	dest := filepath.Join(t.TempDir(), "skills")
	mgr := NewSkillsManager(dest, "v1.0.0")
	mgr.ArchiveURL = ts.URL + "/realmkeep-skills.tar.gz"
	mgr.HTTPClient = ts.Client()
	mgr.HealthPollEvery = 5 * time.Millisecond
	mgr.HealthTimeout = 2 * time.Second
	mgr.InitialBackoff = 5 * time.Millisecond

	// 1. Not requested -> returns immediately with zero HTTP calls.
	if err := ReconcileSkillsAfterHealthz(ctx, env.svc, mgr, ts.URL+"/healthz", nil); err != nil {
		t.Fatalf("reconcile when not requested: %v", err)
	}
	if healthzHits.Load() != 0 || downloadHits.Load() != 0 {
		t.Fatalf("expected zero HTTP calls when not requested, got healthz=%d download=%d", healthzHits.Load(), downloadHits.Load())
	}

	// 2. Opt in -> waits for /healthz 200 OK, downloads, installs, sets mcp.skills_installed=true.
	if err := env.svc.SetSetting(ctx, core.Actor{Type: core.ActorSystem, ID: "test"}, core.Setting{
		Key:   SettingSkillsRequested,
		Value: "true",
	}); err != nil {
		t.Fatalf("set skills_requested: %v", err)
	}
	if err := ReconcileSkillsAfterHealthz(ctx, env.svc, mgr, ts.URL+"/healthz", nil); err != nil {
		t.Fatalf("reconcile when requested: %v", err)
	}
	if healthzHits.Load() < 2 {
		t.Fatalf("expected at least 2 healthz polls, got %d", healthzHits.Load())
	}
	if downloadHits.Load() != 1 {
		t.Fatalf("expected 1 archive download, got %d", downloadHits.Load())
	}
	st, err := env.svc.GetSetting(ctx, SettingSkillsInstalled)
	if err != nil || st == nil || st.Value != "true" {
		t.Fatalf("expected mcp.skills_installed=true, got %+v (err=%v)", st, err)
	}
	if !mgr.Status().Installed {
		t.Fatalf("expected skills dir to be installed")
	}

	// 3. Re-running reconciler is a no-op once installed.
	if err := ReconcileSkillsAfterHealthz(ctx, env.svc, mgr, ts.URL+"/healthz", nil); err != nil {
		t.Fatalf("reconcile second run: %v", err)
	}
	if downloadHits.Load() != 1 {
		t.Fatalf("expected no second download after install, got %d", downloadHits.Load())
	}
}
