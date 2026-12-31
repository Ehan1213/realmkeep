package web_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/mcp"
	"github.com/Ehan1213/realmkeep/internal/profile"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/trace"
	"github.com/Ehan1213/realmkeep/internal/tunnel"
	"github.com/Ehan1213/realmkeep/internal/web"
	"golang.org/x/crypto/bcrypt"
)

func TestHealthzEndpoint(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	svc, err := core.NewService(core.Dependencies{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	srv := web.NewServer("127.0.0.1:0", "test-v0", svc)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if payload["status"] != "ok" || payload["version"] != "test-v0" {
		t.Fatalf("unexpected healthz payload: %+v", payload)
	}
}

func TestNilServiceHealthzAndIndex(t *testing.T) {
	srv := web.NewServer("127.0.0.1:0", "test-nil", nil)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for /healthz with nil svc, got %d", rec.Code)
	}

	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for / with nil svc, got %d", rec2.Code)
	}
}

type fakeDockerRunner struct {
	mu      sync.Mutex
	logs    map[string]string
	state   map[string]string
	started int
}

func newFakeDockerRunner() *fakeDockerRunner {
	return &fakeDockerRunner{
		logs:  make(map[string]string),
		state: make(map[string]string),
	}
}

func (f *fakeDockerRunner) Deploy(_ context.Context, req core.DeployRequest) (*core.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.state[req.InstanceID]; !ok {
		f.state[req.InstanceID] = "created"
	}
	return &core.ContainerInfo{
		ID:          "ctr-" + req.InstanceID,
		Name:        req.InstanceID,
		ImageDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		State:       f.state[req.InstanceID],
	}, nil
}

func (f *fakeDockerRunner) Start(_ context.Context, instanceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state[instanceID] = "running"
	f.started++
	if f.logs[instanceID] == "" {
		f.logs[instanceID] = "[server] started successfully\n"
	}
	return nil
}

func (f *fakeDockerRunner) Stop(_ context.Context, instanceID string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state[instanceID] = "exited"
	return nil
}

func (f *fakeDockerRunner) Restart(_ context.Context, instanceID string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state[instanceID] = "running"
	f.logs[instanceID] += "[server] restarted\n"
	return nil
}

func (f *fakeDockerRunner) Remove(_ context.Context, instanceID string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.state, instanceID)
	return nil
}

func (f *fakeDockerRunner) Inspect(_ context.Context, instanceID string) (*core.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.state[instanceID]
	if st == "" {
		st = "running"
	}
	return &core.ContainerInfo{
		ID:     "ctr-" + instanceID,
		State:  st,
		Health: "healthy",
	}, nil
}

func (f *fakeDockerRunner) Stats(_ context.Context, _ string) (*core.ContainerStats, error) {
	return &core.ContainerStats{CPUPercent: 12.5, MemoryUsageMB: 512, MemoryLimitMB: 4096}, nil
}

func (f *fakeDockerRunner) Logs(_ context.Context, instanceID string, _ core.LogOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	content := f.logs[instanceID]
	f.mu.Unlock()
	return io.NopCloser(strings.NewReader(content)), nil
}

func (f *fakeDockerRunner) Exec(_ context.Context, _ string, _ []string) (*core.ExecResult, error) {
	return &core.ExecResult{ExitCode: 0, Stdout: "ok"}, nil
}

func (f *fakeDockerRunner) PullImage(_ context.Context, _ string) (string, error) {
	return "sha256:2222222222222222222222222222222222222222222222222222222222222222", nil
}

type fakeAnsibleRunner struct {
	mu       sync.Mutex
	runs     int
	requests []core.ProvisionRequest
}

func (a *fakeAnsibleRunner) Run(_ context.Context, req core.ProvisionRequest, out io.Writer) (*core.ProvisionResult, error) {
	a.mu.Lock()
	a.runs++
	a.requests = append(a.requests, req)
	a.mu.Unlock()
	if out != nil {
		_, _ = io.WriteString(out, "TASK [firewall : enable ufw]\nPLAY RECAP : ok=3 changed=1 failed=0\n")
	}
	return &core.ProvisionResult{Succeeded: true, Changed: 1, Failed: 0}, nil
}

func (a *fakeAnsibleRunner) runCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runs
}

func (a *fakeAnsibleRunner) lastRequest() core.ProvisionRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.requests) == 0 {
		return core.ProvisionRequest{}
	}
	return a.requests[len(a.requests)-1]
}

func (a *fakeAnsibleRunner) CleanupKeys(_ context.Context) error { return nil }

type fakeDoctorRunner struct {
	calls int
}

func (d *fakeDoctorRunner) Run(_ context.Context, hostID string) (*core.DoctorReport, error) {
	d.calls++
	return &core.DoctorReport{
		HostID:      hostID,
		GeneratedAt: time.Now().UTC(),
		Checks: []core.DoctorCheckResult{
			{ID: "cgnat", Name: "CGNAT & Public IP", Status: core.DoctorPass, Summary: "No CGNAT detected"},
			{ID: "firewall", Name: "UFW & DOCKER-USER Isolation", Status: core.DoctorPass, Summary: "UFW active"},
		},
	}, nil
}

type fakeQueryAndOverride struct {
	mu       sync.Mutex
	manual   map[string]int
	hasMan   map[string]bool
	defaultN int
}

func newFakeQueryAndOverride() *fakeQueryAndOverride {
	return &fakeQueryAndOverride{
		manual:   make(map[string]int),
		hasMan:   make(map[string]bool),
		defaultN: 2,
	}
}

func (q *fakeQueryAndOverride) QueryPlayers(_ context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.hasMan[target.InstanceID] {
		return &core.PlayerStatus{
			Online:      q.manual[target.InstanceID],
			Max:         8,
			Source:      "manual",
			CollectedAt: time.Now().UTC(),
		}, nil
	}
	return &core.PlayerStatus{
		Online:      q.defaultN,
		Max:         20,
		Source:      "slp",
		CollectedAt: time.Now().UTC(),
	}, nil
}

func (q *fakeQueryAndOverride) SetManualCount(instanceID string, count int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.manual[instanceID] = count
	q.hasMan[instanceID] = true
}

func (q *fakeQueryAndOverride) ClearManualCount(instanceID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.manual, instanceID)
	delete(q.hasMan, instanceID)
}

type testHarness struct {
	t          *testing.T
	tmpDir     string
	store      *store.SQLiteStore
	traceStore *trace.RingStore
	svc        *core.Service
	srv        *web.Server
	docker     *fakeDockerRunner
	ansible    *fakeAnsibleRunner
	doctor     *fakeDoctorRunner
	query      *fakeQueryAndOverride

	botStatus       web.BotStatus
	botRestartCalls int
	selfUpdateCalls int
	probeCalls      int
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "games")
	backupDir := filepath.Join(tmpDir, "backups")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cat, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("catalog.NewRegistry: %v", err)
	}

	dk := newFakeDockerRunner()
	ans := &fakeAnsibleRunner{}
	doc := &fakeDoctorRunner{}
	qry := newFakeQueryAndOverride()
	prof := &profile.FixtureProfiler{
		ProfileData: core.HostProfile{
			Hostname:   "test-host",
			OSVersion:  "Ubuntu 24.04",
			CPUModel:   "Ryzen 7",
			CPUCores:   8,
			RAMTotalMB: 16384,
		},
	}
	bkpDest := &backup.LocalDestination{
		BaseDir:        backupDir,
		MinFreePercent: 0.1,
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			return 100 << 30, 80 << 30, nil
		},
		ChownFunc: func(_ string, _, _ int) error { return nil },
	}

	traceStore := trace.NewRingStore(200, nil, false)

	svc, err := core.NewService(core.Dependencies{
		Store:          st,
		Profiler:       prof,
		Docker:         dk,
		Ansible:        ans,
		Doctor:         doc,
		Query:          qry,
		PlayerOverride: qry,
		Catalog:        cat,
		BackupDest:     bkpDest,
		TraceStore:     traceStore,
		ChownFunc:      func(_ string, _, _ int) error { return nil },
		DiskFreeFunc: func(_ string) (uint64, uint64, error) {
			return 100 << 30, 80 << 30, nil
		},
		StartupTimeout:  2 * time.Second,
		HealthPollEvery: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("core.NewService: %v", err)
	}

	h := &testHarness{
		t:          t,
		tmpDir:     tmpDir,
		store:      st,
		traceStore: traceStore,
		svc:        svc,
		docker:     dk,
		ansible:    ans,
		doctor:     doc,
		query:      qry,
		botStatus: web.BotStatus{
			Connected:       true,
			GuildID:         "guild-live-1",
			StatusChannelID: "chan-live-1",
			Source:          "settings",
			UpdatedAt:       time.Now().UTC(),
		},
	}

	srv := web.NewServerWithDeps("127.0.0.1:0", "v1.0.0-test", svc, web.WebDeps{
		HostID:         "local",
		Profiler:       prof,
		Doctor:         doc,
		Catalog:        cat,
		EventTickEvery: 20 * time.Millisecond,
		PortProbeFunc: func(_ context.Context, _ string, _ int, _ string) (bool, error) {
			h.probeCalls++
			return true, nil
		},
		BotRestartFunc: func(_ context.Context) error {
			h.botRestartCalls++
			return nil
		},
		BotStatusFunc: func() web.BotStatus {
			return h.botStatus
		},
		SelfUpdateFunc: func(_ context.Context) error {
			h.selfUpdateCalls++
			return nil
		},
	})
	h.srv = srv
	return h
}

func (h *testHarness) seedCompletedSetup(password string) *http.Cookie {
	h.t.Helper()
	ctx := context.Background()
	dataPath := filepath.Join(h.tmpDir, "games")
	backupPath := filepath.Join(h.tmpDir, "backups")

	if err := h.svc.RegisterHost(ctx, core.Actor{Type: core.ActorSystem, ID: "test"}, &core.Host{
		ID:         "local",
		Name:       "test-host",
		Hostname:   "test-host",
		OSVersion:  "Ubuntu 24.04",
		CPUModel:   "Ryzen 7",
		CPUCores:   8,
		RAMTotalMB: 16384,
		DataPath:   dataPath,
		BackupPath: backupPath,
		IsLocal:    true,
	}); err != nil {
		h.t.Fatalf("RegisterHost: %v", err)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, s := range []core.Setting{
		{Key: "auth.admin_password_hash", Value: string(hash)},
		{Key: "auth.token_version", Value: "1"},
		{Key: "setup.completed", Value: "true"},
	} {
		if err := h.svc.SetSetting(ctx, core.Actor{Type: core.ActorSystem, ID: "test"}, s); err != nil {
			h.t.Fatalf("SetSetting %s: %v", s.Key, err)
		}
	}

	return h.loginCookie(password)
}

func (h *testHarness) loginCookie(password string) *http.Cookie {
	h.t.Helper()
	form := url.Values{"password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		h.t.Fatalf("expected 303 on login, got %d (%s)", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "realmkeep_session" {
			return c
		}
	}
	h.t.Fatal("missing realmkeep_session cookie on login")
	return nil
}

func TestSetupGateAndWizard(t *testing.T) {
	h := newTestHarness(t)

	// 1. Before setup: /healthz and /static/app.css are accessible; / redirects to /setup; /api/* returns 403.
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/app.css", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for static css, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("expected 303 -> /setup, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for /api/status before setup, got %d", rec.Code)
	}

	// 1b. Empty confirm_password is rejected.
	badConfirm := url.Values{
		"step":             {"1"},
		"password":         {"supersecret123"},
		"confirm_password": {""},
	}
	reqBadConfirm := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(badConfirm.Encode()))
	reqBadConfirm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recBadConfirm := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recBadConfirm, reqBadConfirm)
	if recBadConfirm.Code != http.StatusBadRequest || !strings.Contains(recBadConfirm.Body.String(), "Passwords do not match") {
		t.Fatalf("expected 400 when confirm_password is empty, got %d", recBadConfirm.Code)
	}

	// 2. Step 1: create admin password (and receive signed session cookie).
	form1 := url.Values{
		"step":             {"1"},
		"password":         {"supersecret123"},
		"confirm_password": {"supersecret123"},
	}
	req1 := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(form1.Encode()))
	req1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec1 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusSeeOther || rec1.Header().Get("Location") != "/setup?step=2" {
		t.Fatalf("expected 303 -> /setup?step=2, got %d loc=%q", rec1.Code, rec1.Header().Get("Location"))
	}
	var sessionCookie *http.Cookie
	for _, c := range rec1.Result().Cookies() {
		if c.Name == "realmkeep_session" {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("expected session cookie after Step 1")
	}

	// Verify bcrypt hash saved.
	st, err := h.svc.GetSetting(context.Background(), "auth.admin_password_hash")
	if err != nil || bcrypt.CompareHashAndPassword([]byte(st.Value), []byte("supersecret123")) != nil {
		t.Fatalf("admin password hash not stored properly: %v", err)
	}

	// Unauthenticated request now redirects to /login (and /api/* returns 401).
	recUnauth := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/", nil))
	if recUnauth.Code != http.StatusSeeOther || recUnauth.Header().Get("Location") != "/login" {
		t.Fatalf("expected 303 -> /login when unauthenticated, got %d", recUnauth.Code)
	}
	recAPI := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recAPI, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if recAPI.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/status, got %d", recAPI.Code)
	}

	// 3. Step 2: hardware profile & storage paths.
	req2Get := httptest.NewRequest(http.MethodGet, "/setup?step=2", nil)
	req2Get.AddCookie(sessionCookie)
	rec2Get := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec2Get, req2Get)
	if rec2Get.Code != http.StatusOK || !strings.Contains(rec2Get.Body.String(), "Ryzen 7") {
		t.Fatalf("expected Step 2 profile page with CPU model, got %d", rec2Get.Code)
	}

	form2 := url.Values{
		"step":        {"2"},
		"host_name":   {"homelab-1"},
		"data_path":   {filepath.Join(h.tmpDir, "games")},
		"backup_path": {filepath.Join(h.tmpDir, "backups")},
	}
	req2 := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(form2.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.AddCookie(sessionCookie)
	rec2 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusSeeOther || rec2.Header().Get("Location") != "/setup?step=3" {
		t.Fatalf("expected 303 -> /setup?step=3, got %d", rec2.Code)
	}

	// 4. Step 3: DDNS & Tailscale settings.
	form3 := url.Values{
		"step":              {"3"},
		"ddns_domain":       {"play.example.com"},
		"tailscale_enabled": {"true"},
		"tailscale_ip":      {"100.88.1.2"},
	}
	req3 := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(form3.Encode()))
	req3.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req3.AddCookie(sessionCookie)
	rec3 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusSeeOther || rec3.Header().Get("Location") != "/setup?step=4" {
		t.Fatalf("expected 303 -> /setup?step=4, got %d", rec3.Code)
	}

	// 5. Step 4: Provisioning + SSE stream + Complete.
	reqProv := httptest.NewRequest(http.MethodPost, "/setup/provision", nil)
	reqProv.AddCookie(sessionCookie)
	recProv := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recProv, reqProv)
	if recProv.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on provision, got %d", recProv.Code)
	}
	if h.ansible.runCount() != 1 {
		t.Fatalf("expected ansible runner called once, got %d", h.ansible.runCount())
	}
	setupProvReq := h.ansible.lastRequest()
	if setupProvReq.ExtraVars["realmkeep_data_path"] != filepath.Join(h.tmpDir, "games") {
		t.Fatalf("expected realmkeep_data_path=%q, got %#v", filepath.Join(h.tmpDir, "games"), setupProvReq.ExtraVars["realmkeep_data_path"])
	}
	if setupProvReq.ExtraVars["realmkeep_backup_path"] != filepath.Join(h.tmpDir, "backups") {
		t.Fatalf("expected realmkeep_backup_path=%q, got %#v", filepath.Join(h.tmpDir, "backups"), setupProvReq.ExtraVars["realmkeep_backup_path"])
	}
	if setupProvReq.ExtraVars["realmkeep_web_port"] != 8080 {
		t.Fatalf("expected default realmkeep_web_port=8080, got %#v", setupProvReq.ExtraVars["realmkeep_web_port"])
	}
	if setupProvReq.ExtraVars["realmkeep_enable_tailscale"] != true {
		t.Fatalf("expected realmkeep_enable_tailscale=true, got %#v", setupProvReq.ExtraVars["realmkeep_enable_tailscale"])
	}
	if setupProvReq.ExtraVars["realmkeep_ddns_domain"] != "play.example.com" {
		t.Fatalf("expected realmkeep_ddns_domain=play.example.com, got %#v", setupProvReq.ExtraVars["realmkeep_ddns_domain"])
	}
	loc := recProv.Header().Get("Location")
	_, runParam, ok := strings.Cut(loc, "run=")
	if !ok || runParam == "" {
		t.Fatalf("expected run query param in %q", loc)
	}

	reqStream := httptest.NewRequest(http.MethodGet, "/setup/provision/stream?run="+runParam, nil)
	reqStream.AddCookie(sessionCookie)
	recStream := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recStream, reqStream)
	if recStream.Code != http.StatusOK || !strings.Contains(recStream.Body.String(), "PLAY RECAP") {
		t.Fatalf("expected SSE provision output, got %d body=%s", recStream.Code, recStream.Body.String())
	}

	reqDone := httptest.NewRequest(http.MethodPost, "/setup/complete", nil)
	reqDone.AddCookie(sessionCookie)
	recDone := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recDone, reqDone)
	if recDone.Code != http.StatusSeeOther || recDone.Header().Get("Location") != "/" {
		t.Fatalf("expected 303 -> /, got %d", recDone.Code)
	}

	if st, err := h.svc.GetSetting(context.Background(), "setup.completed"); err != nil || st.Value != "true" {
		t.Fatalf("expected setup.completed=true, got %+v err=%v", st, err)
	}

	// Logout clears cookie and redirects to /login.
	reqOut := httptest.NewRequest(http.MethodPost, "/logout", nil)
	reqOut.AddCookie(sessionCookie)
	recOut := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recOut, reqOut)
	if recOut.Code != http.StatusSeeOther || recOut.Header().Get("Location") != "/login" {
		t.Fatalf("expected 303 -> /login on logout, got %d", recOut.Code)
	}
}

func TestLoginAndCookieSecurity(t *testing.T) {
	h := newTestHarness(t)
	_ = h.seedCompletedSetup("correct-horse-battery")

	// Wrong password -> 401.
	badForm := url.Values{"password": {"wrong"}}
	badReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong password, got %d", badRec.Code)
	}

	// HTTP login -> Secure=false, HttpOnly=true, SameSiteLaxMode.
	goodForm := url.Values{"password": {"correct-horse-battery"}}
	httpReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(goodForm.Encode()))
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(httpRec, httpReq)
	if httpRec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", httpRec.Code)
	}
	var httpCookie *http.Cookie
	for _, c := range httpRec.Result().Cookies() {
		if c.Name == "realmkeep_session" {
			httpCookie = c
		}
	}
	if httpCookie == nil {
		t.Fatal("missing session cookie")
	}
	if httpCookie.Secure {
		t.Fatal("expected Secure=false on plain HTTP")
	}
	if !httpCookie.HttpOnly || httpCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected cookie flags: HttpOnly=%v SameSite=%v", httpCookie.HttpOnly, httpCookie.SameSite)
	}

	// X-Forwarded-Proto: https from trusted loopback proxy -> Secure=true.
	xfpReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(goodForm.Encode()))
	xfpReq.RemoteAddr = "127.0.0.1:12345"
	xfpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	xfpReq.Header.Set("X-Forwarded-Proto", "https")
	xfpRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(xfpRec, xfpReq)
	var xfpCookie *http.Cookie
	for _, c := range xfpRec.Result().Cookies() {
		if c.Name == "realmkeep_session" {
			xfpCookie = c
		}
	}
	if xfpCookie == nil || !xfpCookie.Secure {
		t.Fatalf("expected Secure=true with X-Forwarded-Proto: https from loopback, got %+v", xfpCookie)
	}

	// X-Forwarded-Proto: https from non-loopback RemoteAddr -> Secure=false.
	spoofReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(goodForm.Encode()))
	spoofReq.RemoteAddr = "198.51.100.10:54321"
	spoofReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	spoofReq.Header.Set("X-Forwarded-Proto", "https")
	spoofRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(spoofRec, spoofReq)
	var spoofCookie *http.Cookie
	for _, c := range spoofRec.Result().Cookies() {
		if c.Name == "realmkeep_session" {
			spoofCookie = c
		}
	}
	if spoofCookie == nil || spoofCookie.Secure {
		t.Fatalf("expected Secure=false when X-Forwarded-Proto comes from non-loopback, got %+v", spoofCookie)
	}

	// TLS != nil -> Secure=true.
	tlsReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(goodForm.Encode()))
	tlsReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tlsReq.TLS = &tls.ConnectionState{}
	tlsRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(tlsRec, tlsReq)
	var tlsCookie *http.Cookie
	for _, c := range tlsRec.Result().Cookies() {
		if c.Name == "realmkeep_session" {
			tlsCookie = c
		}
	}
	if tlsCookie == nil || !tlsCookie.Secure {
		t.Fatalf("expected Secure=true with TLS, got %+v", tlsCookie)
	}
}

func TestDashboardAndSSEEvents(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	inst, _, err := h.svc.DeployInstance(context.Background(), core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-surv",
		GameID:           "minecraft",
		DisplayName:      "Survival Craft",
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("DeployInstance: %v", err)
	}

	diagBytes, _ := json.Marshal(core.CrashDiagnosis{
		Code:       "OOM_KILL",
		Title:      "Server ran out of memory",
		Summary:    "Container exited with 137",
		Suggestion: "Increase RAM limit",
		ExitCode:   137,
	})
	inst.UpdateAvailable = true
	inst.CurrentVersion = "1.21.3"
	inst.AvailableVersion = "1.21.4"
	inst.LastDiagnosisJSON = string(diagBytes)
	if err := h.store.UpdateInstance(context.Background(), inst); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on dashboard, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Survival Craft", "Update Available", "Server ran out of memory", "CGNAT &amp; Public IP"} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard missing %q", want)
		}
	}

	// Test live SSE /events stream via httptest.NewServer.
	ts := httptest.NewServer(h.srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/events", nil)
	sseReq.AddCookie(cookie)
	resp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("SSE /events request: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	var dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			dataLine = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if !strings.Contains(dataLine, "mc-surv") {
		t.Fatalf("expected SSE payload containing mc-surv, got %q", dataLine)
	}
	for _, want := range []string{`"usable_ram_mb":`, `"data_disk_summary":`, `"ram_usage_mb":512`, `"update_available":true`} {
		if !strings.Contains(dataLine, want) {
			t.Fatalf("expected SSE payload containing %s, got %q", want, dataLine)
		}
	}
}

func TestCSRFProtection(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	// Cross-origin Origin header -> 403.
	form := url.Values{"enabled": {"true"}}
	reqBadOrigin := httptest.NewRequest(http.MethodPost, "/traces/verbose", strings.NewReader(form.Encode()))
	reqBadOrigin.Host = "panel.local:8080"
	reqBadOrigin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	reqBadOrigin.AddCookie(cookie)
	recBadOrigin := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recBadOrigin, reqBadOrigin)
	if recBadOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", recBadOrigin.Code)
	}

	// Cross-site Sec-Fetch-Site header -> 403.
	reqCrossSite := httptest.NewRequest(http.MethodPost, "/traces/verbose", strings.NewReader(form.Encode()))
	reqCrossSite.Host = "panel.local:8080"
	reqCrossSite.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	reqCrossSite.AddCookie(cookie)
	recCrossSite := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recCrossSite, reqCrossSite)
	if recCrossSite.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site POST, got %d", recCrossSite.Code)
	}

	// Same-origin POST succeeds.
	reqSameOrigin := httptest.NewRequest(http.MethodPost, "/traces/verbose", strings.NewReader(form.Encode()))
	reqSameOrigin.Host = "panel.local:8080"
	reqSameOrigin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSameOrigin.Header.Set("Origin", "http://panel.local:8080")
	reqSameOrigin.Header.Set("Sec-Fetch-Site", "same-origin")
	reqSameOrigin.AddCookie(cookie)
	recSameOrigin := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recSameOrigin, reqSameOrigin)
	if recSameOrigin.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for same-origin POST, got %d", recSameOrigin.Code)
	}

	// Cross-origin GET is allowed.
	reqGet := httptest.NewRequest(http.MethodGet, "/", nil)
	reqGet.Host = "panel.local:8080"
	reqGet.Header.Set("Origin", "https://evil.example")
	reqGet.Header.Set("Sec-Fetch-Site", "cross-site")
	reqGet.AddCookie(cookie)
	recGet := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 for cross-origin GET, got %d", recGet.Code)
	}
}

func TestInstanceDeployConfigWorldModAndPlayerOverride(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	// GET /instances/new renders catalog options.
	reqNew := httptest.NewRequest(http.MethodGet, "/instances/new?game=minecraft", nil)
	reqNew.AddCookie(cookie)
	recNew := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recNew, reqNew)
	if recNew.Code != http.StatusOK || !strings.Contains(recNew.Body.String(), "Minecraft (Java)") {
		t.Fatalf("expected catalog form on /instances/new, got %d", recNew.Code)
	}

	// POST /instances deploys minecraft instance.
	form := url.Values{
		"game_id":            {"minecraft"},
		"slug":               {"mc-one"},
		"display_name":       {"MC One"},
		"cfg_EULA":           {"TRUE"},
		"cfg_TYPE":           {"PAPER"},
		"cfg_VERSION":        {"LATEST"},
		"cfg_MEMORY":         {"4G"},
		"start_after_deploy": {"true"},
	}
	reqCreate := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(form.Encode()))
	reqCreate.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqCreate.AddCookie(cookie)
	recCreate := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on instance create, got %d (%s)", recCreate.Code, recCreate.Body.String())
	}

	inst, err := h.store.GetInstanceBySlug(context.Background(), "local", "mc-one")
	if err != nil {
		t.Fatalf("GetInstanceBySlug: %v", err)
	}

	// Edit config via raw editor.
	rawForm := url.Values{
		"mode":       {"raw"},
		"raw_config": {"EULA=TRUE\nTYPE=PAPER\nMOTD=Updated MOTD\n"},
		"raw_env":    {"EXTRA_FLAG=yes\n"},
	}
	reqCfg := httptest.NewRequest(http.MethodPost, "/instances/"+inst.ID+"/config", strings.NewReader(rawForm.Encode()))
	reqCfg.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqCfg.AddCookie(cookie)
	recCfg := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recCfg, reqCfg)
	if recCfg.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on config update, got %d (%s)", recCfg.Code, recCfg.Body.String())
	}
	updated, _ := h.store.GetInstance(context.Background(), inst.ID)
	if !strings.Contains(updated.ConfigJSON, "Updated MOTD") {
		t.Fatalf("expected Updated MOTD in ConfigJSON, got %s", updated.ConfigJSON)
	}

	// Empty raw_config preserves existing config keys unless clear_config is explicitly set.
	emptyRawForm := url.Values{
		"mode":       {"raw"},
		"raw_config": {"   \n"},
		"raw_env":    {""},
	}
	reqEmptyCfg := httptest.NewRequest(http.MethodPost, "/instances/"+inst.ID+"/config", strings.NewReader(emptyRawForm.Encode()))
	reqEmptyCfg.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqEmptyCfg.AddCookie(cookie)
	recEmptyCfg := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recEmptyCfg, reqEmptyCfg)
	if recEmptyCfg.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on empty raw config submit, got %d (%s)", recEmptyCfg.Code, recEmptyCfg.Body.String())
	}
	afterEmpty, _ := h.store.GetInstance(context.Background(), inst.ID)
	if !strings.Contains(afterEmpty.ConfigJSON, "Updated MOTD") || !strings.Contains(afterEmpty.EnvJSON, "EXTRA_FLAG") {
		t.Fatalf("expected existing config/env preserved on empty raw submit, cfg=%s env=%s", afterEmpty.ConfigJSON, afterEmpty.EnvJSON)
	}

	// SSE Logs endpoint.
	reqLogs := httptest.NewRequest(http.MethodGet, "/instances/"+inst.ID+"/logs", nil)
	reqLogs.AddCookie(cookie)
	recLogs := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recLogs, reqLogs)
	if recLogs.Code != http.StatusOK || !strings.Contains(recLogs.Body.String(), "started successfully") {
		t.Fatalf("expected SSE logs output, got %d body=%s", recLogs.Code, recLogs.Body.String())
	}

	// World import: valid zip with level.dat.
	validZip := buildZipBytes(t, map[string]string{
		"coolworld/level.dat":      "NBT-WORLD-DATA",
		"coolworld/region/r.0.mca": "REGION",
	})
	recWorldOK := postMultipartFile(t, h.srv.Handler(), cookie, "/instances/"+inst.ID+"/import-world", "file", "coolworld.zip", validZip, nil)
	if recWorldOK.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on valid world import, got %d (%s)", recWorldOK.Code, recWorldOK.Body.String())
	}
	extracted, err := os.ReadFile(filepath.Join(inst.DataDir, "world", "level.dat"))
	if err != nil || string(extracted) != "NBT-WORLD-DATA" {
		t.Fatalf("expected extracted level.dat, got %q err=%v", string(extracted), err)
	}

	// World import: invalid zip (missing level.dat) rejected.
	invalidZip := buildZipBytes(t, map[string]string{
		"readme.txt": "not a minecraft world",
	})
	recWorldBad := postMultipartFile(t, h.srv.Handler(), cookie, "/instances/"+inst.ID+"/import-world", "file", "bad.zip", invalidZip, nil)
	if recWorldBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid world save, got %d", recWorldBad.Code)
	}

	// World import: zip-slip entry rejected.
	slipZip := buildZipBytes(t, map[string]string{
		"../../etc/passwd": "root:x:0:0",
		"level.dat":        "NBT",
	})
	recSlip := postMultipartFile(t, h.srv.Handler(), cookie, "/instances/"+inst.ID+"/import-world", "file", "slip.zip", slipZip, nil)
	if recSlip.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on zip-slip archive, got %d", recSlip.Code)
	}

	// Mod upload.
	recMod := postMultipartFile(t, h.srv.Handler(), cookie, "/instances/"+inst.ID+"/mods", "file", "sodium.jar", []byte("FAKE-JAR"), nil)
	if recMod.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on mod upload, got %d (%s)", recMod.Code, recMod.Body.String())
	}
	modBytes, err := os.ReadFile(filepath.Join(inst.DataDir, "mods", "sodium.jar"))
	if err != nil || string(modBytes) != "FAKE-JAR" {
		t.Fatalf("expected uploaded mod in mods dir, err=%v", err)
	}

	// Missing-file mod upload on existing instance returns 400; on non-existent instance returns 404.
	var emptyMP bytes.Buffer
	emptyMW := multipart.NewWriter(&emptyMP)
	_ = emptyMW.WriteField("note", "no file attached")
	_ = emptyMW.Close()

	reqModMissing := httptest.NewRequest(http.MethodPost, "/instances/"+inst.ID+"/mods", bytes.NewReader(emptyMP.Bytes()))
	reqModMissing.Header.Set("Content-Type", emptyMW.FormDataContentType())
	reqModMissing.AddCookie(cookie)
	recModMissing := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recModMissing, reqModMissing)
	if recModMissing.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on missing mod file for existing instance, got %d", recModMissing.Code)
	}

	reqModNotFound := httptest.NewRequest(http.MethodPost, "/instances/does-not-exist/mods", bytes.NewReader(emptyMP.Bytes()))
	reqModNotFound.Header.Set("Content-Type", emptyMW.FormDataContentType())
	reqModNotFound.AddCookie(cookie)
	recModNotFound := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recModNotFound, reqModNotFound)
	if recModNotFound.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing mod file for non-existent instance, got %d (%s)", recModNotFound.Code, recModNotFound.Body.String())
	}

	// Dragonwilds instance + manual player count override & reset.
	dwInst, _, err := h.svc.DeployInstance(context.Background(), core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "dw-1",
		GameID:           "dragonwilds",
		DisplayName:      "Dragonwilds",
		Config:           map[string]string{"OWNER_ID": "steam-123"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy dragonwilds: %v", err)
	}

	reqDW := httptest.NewRequest(http.MethodGet, "/instances/"+dwInst.ID, nil)
	reqDW.AddCookie(cookie)
	recDW := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recDW, reqDW)
	if recDW.Code != http.StatusOK || !strings.Contains(recDW.Body.String(), "Manual Player Count Override") {
		t.Fatalf("expected manual player override section on dragonwilds detail, got %d", recDW.Code)
	}

	setOv := url.Values{"action": {"set"}, "count": {"5"}}
	reqOv := httptest.NewRequest(http.MethodPost, "/instances/"+dwInst.ID+"/players/override", strings.NewReader(setOv.Encode()))
	reqOv.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqOv.AddCookie(cookie)
	recOv := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recOv, reqOv)
	if recOv.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on player override set, got %d", recOv.Code)
	}
	ps, _ := h.query.QueryPlayers(context.Background(), core.QueryTarget{InstanceID: dwInst.ID})
	if ps.Online != 5 || ps.Source != "manual" {
		t.Fatalf("expected manual count 5, got %+v", ps)
	}

	clrOv := url.Values{"action": {"clear"}}
	reqClr := httptest.NewRequest(http.MethodPost, "/instances/"+dwInst.ID+"/players/override", strings.NewReader(clrOv.Encode()))
	reqClr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqClr.AddCookie(cookie)
	recClr := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recClr, reqClr)
	if recClr.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on player override clear, got %d", recClr.Code)
	}
	psAfter, _ := h.query.QueryPlayers(context.Background(), core.QueryTarget{InstanceID: dwInst.ID})
	if psAfter.Source == "manual" {
		t.Fatalf("expected manual override cleared, got %+v", psAfter)
	}
}

func TestBackupsCreateDownloadRestoreDelete(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	inst, _, err := h.svc.DeployInstance(context.Background(), core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:      "local",
		Slug:        "bkp-mc",
		GameID:      "minecraft",
		DisplayName: "Backup MC",
	})
	if err != nil {
		t.Fatal(err)
	}

	worldFile := filepath.Join(inst.DataDir, "world-marker.txt")
	if err := os.WriteFile(worldFile, []byte("original-state-v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create backup via HTTP POST.
	form := url.Values{"instance_id": {inst.ID}, "tag": {"pinned"}}
	reqCreate := httptest.NewRequest(http.MethodPost, "/backups/create", strings.NewReader(form.Encode()))
	reqCreate.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqCreate.AddCookie(cookie)
	recCreate := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on backup create, got %d (%s)", recCreate.Code, recCreate.Body.String())
	}

	backups, err := h.svc.ListBackups(context.Background(), inst.ID)
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %d err=%v", len(backups), err)
	}
	bkp := backups[0]

	// Download .tar.zst.
	reqDL := httptest.NewRequest(http.MethodGet, "/backups/"+bkp.ID+"/download", nil)
	reqDL.AddCookie(cookie)
	recDL := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recDL, reqDL)
	if recDL.Code != http.StatusOK || recDL.Header().Get("Content-Type") != "application/zstd" || recDL.Body.Len() == 0 {
		t.Fatalf("unexpected download response: code=%d ct=%q len=%d", recDL.Code, recDL.Header().Get("Content-Type"), recDL.Body.Len())
	}

	// Mutate DataDir then restore via HTTP POST.
	if err := os.WriteFile(worldFile, []byte("corrupted-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	reqRest := httptest.NewRequest(http.MethodPost, "/backups/"+bkp.ID+"/restore", nil)
	reqRest.AddCookie(cookie)
	recRest := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recRest, reqRest)
	if recRest.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on backup restore, got %d (%s)", recRest.Code, recRest.Body.String())
	}
	restored, err := os.ReadFile(worldFile)
	if err != nil || string(restored) != "original-state-v1" {
		t.Fatalf("expected restored content original-state-v1, got %q err=%v", string(restored), err)
	}

	// Delete backup.
	reqDel := httptest.NewRequest(http.MethodPost, "/backups/"+bkp.ID+"/delete", nil)
	reqDel.AddCookie(cookie)
	recDel := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on backup delete, got %d", recDel.Code)
	}
	if _, err := h.store.GetBackup(context.Background(), bkp.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected backup deleted, got err=%v", err)
	}
}

func TestNetworkPortsDoctorAndProbe(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	_, _, err := h.svc.DeployInstance(context.Background(), core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:      "local",
		Slug:        "net-mc",
		GameID:      "minecraft",
		DisplayName: "Net MC",
	})
	if err != nil {
		t.Fatal(err)
	}

	reqNet := httptest.NewRequest(http.MethodGet, "/network", nil)
	reqNet.AddCookie(cookie)
	recNet := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recNet, reqNet)
	if recNet.Code != http.StatusOK || !strings.Contains(recNet.Body.String(), "Internal (127.0.0.1)") {
		t.Fatalf("expected internal bind badge on /network, got %d", recNet.Code)
	}

	reqDoc := httptest.NewRequest(http.MethodPost, "/network/doctor", nil)
	reqDoc.AddCookie(cookie)
	recDoc := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recDoc, reqDoc)
	if recDoc.Code != http.StatusOK || h.doctor.calls != 1 || !strings.Contains(recDoc.Body.String(), "No CGNAT detected") {
		t.Fatalf("expected doctor results, got %d calls=%d", recDoc.Code, h.doctor.calls)
	}

	probeForm := url.Values{"port": {"25565"}, "protocol": {"tcp"}}
	reqProbe := httptest.NewRequest(http.MethodPost, "/network/probe", strings.NewReader(probeForm.Encode()))
	reqProbe.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqProbe.AddCookie(cookie)
	recProbe := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recProbe, reqProbe)
	if recProbe.Code != http.StatusOK || h.probeCalls != 1 || !strings.Contains(recProbe.Body.String(), "is reachable") {
		t.Fatalf("expected probe reachable banner, got %d calls=%d", recProbe.Code, h.probeCalls)
	}
}

func TestSettingsDiscordExportImportAndSelfUpdate(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	_, _, err := h.svc.DeployInstance(context.Background(), core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:      "local",
		Slug:        "exp-mc",
		GameID:      "minecraft",
		DisplayName: "Export MC",
		Config:      map[string]string{"RCON_PASSWORD": "super-secret-rcon"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Save Discord + retention settings -> triggers BotRestartFunc.
	form := url.Values{
		"discord_enabled":                {"true"},
		"discord_token":                  {"discord-secret-token-xyz"},
		"discord_guild_id":               {"guild-1"},
		"discord_status_channel_id":      {"chan-status"},
		"discord_admin_alert_channel_id": {"chan-alert"},
		"discord_player_role_id":         {"role-player"},
		"discord_admin_role_id":          {"role-admin"},
		"backup_retention_count":         {"12"},
		"disk_warn_percent":              {"80"},
		"disk_min_free_percent":          {"15"},
	}
	reqSave := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	reqSave.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSave.AddCookie(cookie)
	recSave := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recSave, reqSave)
	if recSave.Code != http.StatusSeeOther || h.botRestartCalls != 1 {
		t.Fatalf("expected 303 and BotRestartFunc called, got %d calls=%d", recSave.Code, h.botRestartCalls)
	}

	// Export redacted YAML.
	reqExpRed := httptest.NewRequest(http.MethodPost, "/settings/export", strings.NewReader(url.Values{}.Encode()))
	reqExpRed.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqExpRed.AddCookie(cookie)
	recExpRed := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recExpRed, reqExpRed)
	if recExpRed.Code != http.StatusOK {
		t.Fatalf("expected 200 on redacted export, got %d", recExpRed.Code)
	}
	redBody := recExpRed.Body.String()
	if strings.Contains(redBody, "discord-secret-token-xyz") || strings.Contains(redBody, "super-secret-rcon") {
		t.Fatal("redacted export leaked secret token or password")
	}
	if !strings.Contains(redBody, config.RedactedPlaceholder) {
		t.Fatalf("expected %s in redacted export", config.RedactedPlaceholder)
	}

	// Export age-encrypted YAML with secrets.
	expEncForm := url.Values{
		"include_secrets": {"true"},
		"passphrase":      {"age-pass-123"},
	}
	reqExpEnc := httptest.NewRequest(http.MethodPost, "/settings/export", strings.NewReader(expEncForm.Encode()))
	reqExpEnc.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqExpEnc.AddCookie(cookie)
	recExpEnc := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recExpEnc, reqExpEnc)
	if recExpEnc.Code != http.StatusOK {
		t.Fatalf("expected 200 on encrypted export, got %d", recExpEnc.Code)
	}
	ageData := recExpEnc.Body.Bytes()
	if !strings.Contains(string(ageData), "BEGIN AGE ENCRYPTED FILE") {
		t.Fatalf("expected age armored export, got %s", string(ageData))
	}

	// Import encrypted YAML into a fresh harness via HTTP POST /settings/import.
	h2 := newTestHarness(t)
	cookie2 := h2.seedCompletedSetup("pw123456")
	recImp := postMultipartFile(t, h2.srv.Handler(), cookie2, "/settings/import", "file", "realmkeep.yaml.age", ageData, map[string]string{
		"passphrase": "age-pass-123",
	})
	if recImp.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on settings import, got %d (%s)", recImp.Code, recImp.Body.String())
	}
	if h2.botRestartCalls != 1 {
		t.Fatalf("expected POST /settings/import to trigger BotRestartFunc once, got %d", h2.botRestartCalls)
	}
	importedInst, err := h2.store.GetInstanceBySlug(context.Background(), "local", "exp-mc")
	if err != nil || !strings.Contains(importedInst.ConfigJSON, "super-secret-rcon") {
		t.Fatalf("expected imported instance with decrypted secret, inst=%+v err=%v", importedInst, err)
	}

	// Self-update trigger.
	reqUpd := httptest.NewRequest(http.MethodPost, "/settings/self-update", nil)
	reqUpd.AddCookie(cookie)
	recUpd := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recUpd, reqUpd)
	if recUpd.Code != http.StatusSeeOther || h.selfUpdateCalls != 1 {
		t.Fatalf("expected 303 and SelfUpdateFunc called, got %d calls=%d", recUpd.Code, h.selfUpdateCalls)
	}
}

func TestNetworkProvisionFromDashboardAndSSE(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	// Dashboard exposes the Run Host Hardening button pointing at /network/provision.
	reqDash := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDash.AddCookie(cookie)
	recDash := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recDash, reqDash)
	if recDash.Code != http.StatusOK || !strings.Contains(recDash.Body.String(), `action="/network/provision"`) {
		t.Fatalf("expected dashboard to expose /network/provision button, status=%d", recDash.Code)
	}

	// Trigger host hardening from /network/provision.
	reqProv := httptest.NewRequest(http.MethodPost, "/network/provision", nil)
	reqProv.AddCookie(cookie)
	recProv := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recProv, reqProv)
	if recProv.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 from /network/provision, got %d", recProv.Code)
	}
	loc := recProv.Header().Get("Location")
	if !strings.HasPrefix(loc, "/network?run=") {
		t.Fatalf("expected redirect to /network?run=..., got %q", loc)
	}
	runID := strings.TrimPrefix(loc, "/network?run=")

	// Verify /network?run=<id> renders the provisioning output.
	reqNet := httptest.NewRequest(http.MethodGet, loc, nil)
	reqNet.AddCookie(cookie)
	recNet := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recNet, reqNet)
	if recNet.Code != http.StatusOK || !strings.Contains(recNet.Body.String(), "Provisioning completed") {
		t.Fatalf("expected /network?run=... to render provisioning output, status=%d", recNet.Code)
	}

	// Verify SSE stream endpoint replays output and closes cleanly with done event.
	reqSSE := httptest.NewRequest(http.MethodGet, "/network/provision/stream?run="+runID, nil)
	reqSSE.AddCookie(cookie)
	recSSE := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recSSE, reqSSE)
	if recSSE.Code != http.StatusOK || !strings.Contains(recSSE.Body.String(), "event: done") {
		t.Fatalf("expected 200 SSE stream with done event, status=%d body=%s", recSSE.Code, recSSE.Body.String())
	}
}

func TestProvisionExtraVarsSetupAndNetwork(t *testing.T) {
	h := newTestHarness(t)
	// Replace server with an explicit non-default listen port to verify addr port parsing.
	h.srv = web.NewServerWithDeps("0.0.0.0:9090", "v1.0.0-test", h.svc, web.WebDeps{
		HostID:         "local",
		Doctor:         h.doctor,
		EventTickEvery: 20 * time.Millisecond,
	})
	cookie := h.seedCompletedSetup("pw123456")

	ctx := context.Background()
	actor := core.Actor{Type: core.ActorSystem, ID: "test"}
	if err := h.svc.SetSetting(ctx, actor, core.Setting{Key: "network.tailscale_enabled", Value: "true"}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.SetSetting(ctx, actor, core.Setting{Key: "network.ddns_domain", Value: "games.example.org"}); err != nil {
		t.Fatal(err)
	}

	// Allocate both public and loopback ports; loopback ports must be excluded from realmkeep_allowed_ports.
	inst, _, err := h.svc.DeployInstance(ctx, actor, core.DeployInstanceRequest{
		HostID:      "local",
		Slug:        "prov-mc",
		GameID:      "minecraft",
		DisplayName: "Provision MC",
	})
	if err != nil {
		t.Fatalf("DeployInstance: %v", err)
	}
	if err := h.store.AllocatePort(ctx, &core.PortAllocation{
		HostID:        "local",
		InstanceID:    inst.ID,
		Purpose:       "query",
		Protocol:      "udp",
		HostPort:      25566,
		ContainerPort: 25566,
		BindAddr:      "0.0.0.0",
	}); err != nil {
		t.Fatalf("AllocatePort udp: %v", err)
	}
	if err := h.store.AllocatePort(ctx, &core.PortAllocation{
		HostID:        "local",
		InstanceID:    inst.ID,
		Purpose:       "internal-v6",
		Protocol:      "tcp",
		HostPort:      25576,
		ContainerPort: 25576,
		BindAddr:      "::1",
	}); err != nil {
		t.Fatalf("AllocatePort ::1: %v", err)
	}

	wantAllowed := []map[string]any{
		{"port": 25565, "proto": "tcp", "comment": "game"},
		{"port": 25566, "proto": "udp", "comment": "query"},
	}

	assertExtraVars := func(t *testing.T, req core.ProvisionRequest, wantTS bool, wantDDNS string) {
		t.Helper()
		if req.Playbook != "site.yml" || req.HostID != "local" {
			t.Fatalf("unexpected ProvisionRequest header: %+v", req)
		}
		ev := req.ExtraVars
		if ev["realmkeep_data_path"] != filepath.Join(h.tmpDir, "games") {
			t.Fatalf("realmkeep_data_path mismatch: got %#v", ev["realmkeep_data_path"])
		}
		if ev["realmkeep_backup_path"] != filepath.Join(h.tmpDir, "backups") {
			t.Fatalf("realmkeep_backup_path mismatch: got %#v", ev["realmkeep_backup_path"])
		}
		if ev["realmkeep_web_port"] != 9090 {
			t.Fatalf("realmkeep_web_port mismatch: got %#v, want 9090", ev["realmkeep_web_port"])
		}
		if ev["realmkeep_enable_tailscale"] != wantTS {
			t.Fatalf("realmkeep_enable_tailscale mismatch: got %#v, want %v", ev["realmkeep_enable_tailscale"], wantTS)
		}
		if ev["realmkeep_ddns_domain"] != wantDDNS {
			t.Fatalf("realmkeep_ddns_domain mismatch: got %#v, want %q", ev["realmkeep_ddns_domain"], wantDDNS)
		}
		if !reflect.DeepEqual(ev["realmkeep_allowed_ports"], wantAllowed) {
			t.Fatalf("realmkeep_allowed_ports mismatch:\n got: %#v\nwant: %#v", ev["realmkeep_allowed_ports"], wantAllowed)
		}
	}

	// 1. POST /setup/provision populates ExtraVars accurately.
	reqSetup := httptest.NewRequest(http.MethodPost, "/setup/provision", nil)
	reqSetup.AddCookie(cookie)
	recSetup := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recSetup, reqSetup)
	if recSetup.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on /setup/provision, got %d", recSetup.Code)
	}
	if h.ansible.runCount() != 1 {
		t.Fatalf("expected 1 ansible run after /setup/provision, got %d", h.ansible.runCount())
	}
	assertExtraVars(t, h.ansible.lastRequest(), true, "games.example.org")

	// 2. Update settings and trigger POST /network/provision.
	if err := h.svc.SetSetting(ctx, actor, core.Setting{Key: "network.tailscale_enabled", Value: "false"}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.SetSetting(ctx, actor, core.Setting{Key: "network.ddns_domain", Value: ""}); err != nil {
		t.Fatal(err)
	}

	reqNet := httptest.NewRequest(http.MethodPost, "/network/provision", nil)
	reqNet.AddCookie(cookie)
	recNet := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recNet, reqNet)
	if recNet.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on /network/provision, got %d", recNet.Code)
	}
	if h.ansible.runCount() != 2 {
		t.Fatalf("expected 2 ansible runs after /network/provision, got %d", h.ansible.runCount())
	}
	assertExtraVars(t, h.ansible.lastRequest(), false, "")
}

func TestTracesHTMLJSONSSEVerboseAndClear(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	// Unauthenticated access to /traces is gated.
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequest(http.MethodGet, "/traces", nil)
	reqUnauth.Header.Set("Accept", "application/json")
	h.srv.Handler().ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated JSON /traces, got %d", recUnauth.Code)
	}

	// Verify /settings displays BotStatus badge and /traces?source=discord link.
	reqSettingsGet := httptest.NewRequest(http.MethodGet, "/settings", nil)
	reqSettingsGet.AddCookie(cookie)
	recSettingsGet := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recSettingsGet, reqSettingsGet)
	if recSettingsGet.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /settings, got %d", recSettingsGet.Code)
	}
	settingsBody := recSettingsGet.Body.String()
	for _, want := range []string{"guild-live-1", "/traces?source=discord", "logging_verbose", "Connected"} {
		if !strings.Contains(settingsBody, want) {
			t.Fatalf("GET /settings missing %q", want)
		}
	}

	// Toggle logging.verbose ON via POST /settings and verify svc.VerboseTracing() + SQLite.
	if h.svc.VerboseTracing() {
		t.Fatal("expected verbose tracing initially false")
	}
	settingsForm := url.Values{
		"discord_enabled":        {"false"},
		"logging_verbose":        {"true"},
		"backup_retention_count": {"10"},
		"disk_warn_percent":      {"85"},
		"disk_min_free_percent":  {"10"},
	}
	reqSettingsPost := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(settingsForm.Encode()))
	reqSettingsPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSettingsPost.AddCookie(cookie)
	recSettingsPost := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recSettingsPost, reqSettingsPost)
	if recSettingsPost.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on POST /settings, got %d (%s)", recSettingsPost.Code, recSettingsPost.Body.String())
	}
	if !h.svc.VerboseTracing() {
		t.Fatal("expected svc.VerboseTracing() == true after POST /settings logging_verbose=true")
	}
	stVerbose, err := h.svc.GetSetting(context.Background(), "logging.verbose")
	if err != nil || stVerbose.Value != "true" {
		t.Fatalf("expected logging.verbose=true in SQLite, got %+v err=%v", stVerbose, err)
	}

	// Seed trace events across sources and levels.
	h.svc.RecordTrace(core.TraceEvent{
		Source:  "discord",
		Event:   "interaction.received",
		Level:   core.TraceLevelDebug,
		TraceID: "tr-disc-1",
		Message: "received /status slash command",
	})
	h.svc.RecordTrace(core.TraceEvent{
		Source:  "discord",
		Event:   "bot.ready",
		Level:   core.TraceLevelInfo,
		TraceID: "tr-disc-2",
		Message: "gateway connected",
	})
	h.svc.RecordTrace(core.TraceEvent{
		Source:  "lifecycle",
		Event:   "instance.start",
		Level:   core.TraceLevelWarn,
		TraceID: "tr-life-1",
		Message: "slow startup",
	})

	// GET /traces HTML view.
	reqHTML := httptest.NewRequest(http.MethodGet, "/traces", nil)
	reqHTML.AddCookie(cookie)
	recHTML := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /traces HTML, got %d", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	for _, want := range []string{"Live Operational Traces", "interaction.received", "gateway connected", "data-sse-traces"} {
		if !strings.Contains(htmlBody, want) {
			t.Fatalf("GET /traces HTML missing %q", want)
		}
	}

	// GET /traces JSON with ?source=discord&level=debug filtering.
	reqJSON := httptest.NewRequest(http.MethodGet, "/traces?source=discord&level=debug", nil)
	reqJSON.Header.Set("Accept", "application/json")
	reqJSON.AddCookie(cookie)
	recJSON := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recJSON, reqJSON)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /traces JSON, got %d", recJSON.Code)
	}
	var tracesResp struct {
		Verbose   bool              `json:"verbose"`
		BotStatus *web.BotStatus    `json:"bot_status"`
		Events    []core.TraceEvent `json:"events"`
	}
	if err := json.Unmarshal(recJSON.Body.Bytes(), &tracesResp); err != nil {
		t.Fatalf("unmarshal /traces JSON: %v", err)
	}
	if !tracesResp.Verbose {
		t.Fatal("expected verbose=true in /traces JSON")
	}
	if tracesResp.BotStatus == nil || !tracesResp.BotStatus.Connected || tracesResp.BotStatus.GuildID != "guild-live-1" {
		t.Fatalf("unexpected bot_status in /traces JSON: %+v", tracesResp.BotStatus)
	}
	if len(tracesResp.Events) != 2 {
		t.Fatalf("expected 2 discord events (debug+info), got %d: %+v", len(tracesResp.Events), tracesResp.Events)
	}
	for _, ev := range tracesResp.Events {
		if ev.Source != "discord" {
			t.Fatalf("expected only discord events, got %+v", ev)
		}
	}

	// GET /traces/stream SSE delivery of newly recorded TraceEvents.
	ts := httptest.NewServer(h.srv.Handler())
	defer ts.Close()

	sseCtx, sseCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/traces/stream?source=discord&backlog=0", nil)
	sseReq.AddCookie(cookie)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("GET /traces/stream: %v", err)
	}
	defer sseResp.Body.Close()

	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	gotLive := make(chan core.TraceEvent, 1)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				var ev core.TraceEvent
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
					gotLive <- ev
					return
				}
			}
		}
	}()

	// Emit a non-matching event first, then a matching discord live event.
	h.svc.RecordTrace(core.TraceEvent{
		Source:  "web",
		Event:   "ignored.event",
		Level:   core.TraceLevelInfo,
		Message: "should be filtered out",
	})
	h.svc.RecordTrace(core.TraceEvent{
		Source:  "discord",
		Event:   "command.start",
		Level:   core.TraceLevelInfo,
		TraceID: "tr-live-sse",
		Message: "starting server from discord",
	})

	select {
	case ev := <-gotLive:
		if ev.Source != "discord" || ev.Event != "command.start" || ev.TraceID != "tr-live-sse" {
			t.Fatalf("unexpected SSE trace event: %+v", ev)
		}
	case <-sseCtx.Done():
		t.Fatal("timed out waiting for live SSE trace event")
	}
	sseCancel()

	// POST /traces/verbose disables verbose tracing and persists logging.verbose=false.
	vbForm := url.Values{"enabled": {"false"}}
	reqVB := httptest.NewRequest(http.MethodPost, "/traces/verbose", strings.NewReader(vbForm.Encode()))
	reqVB.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqVB.Header.Set("Accept", "application/json")
	reqVB.AddCookie(cookie)
	recVB := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recVB, reqVB)
	if recVB.Code != http.StatusOK {
		t.Fatalf("expected 200 on POST /traces/verbose JSON, got %d (%s)", recVB.Code, recVB.Body.String())
	}
	if h.svc.VerboseTracing() {
		t.Fatal("expected svc.VerboseTracing() == false after POST /traces/verbose enabled=false")
	}
	stVerboseAfter, err := h.svc.GetSetting(context.Background(), "logging.verbose")
	if err != nil || stVerboseAfter.Value != "false" {
		t.Fatalf("expected logging.verbose=false in SQLite, got %+v err=%v", stVerboseAfter, err)
	}

	// POST /traces/clear empties the ring buffer.
	reqClr := httptest.NewRequest(http.MethodPost, "/traces/clear", nil)
	reqClr.Header.Set("Accept", "application/json")
	reqClr.AddCookie(cookie)
	recClr := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recClr, reqClr)
	if recClr.Code != http.StatusOK {
		t.Fatalf("expected 200 on POST /traces/clear JSON, got %d", recClr.Code)
	}
	if remaining := h.svc.ListTraces(core.TraceFilter{}); len(remaining) != 0 {
		t.Fatalf("expected empty trace buffer after clear, got %d events", len(remaining))
	}
}

func TestDeployMemoryUnitsAndLegacyCompat(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	// 1. memory_value=4 + memory_unit=GB -> 4096 MB reserved & limit.
	formGB := url.Values{
		"game_id":      {"dummy"},
		"slug":         {"unit-gb"},
		"display_name": {"Unit GB"},
		"memory_value": {"4"},
		"memory_unit":  {"GB"},
	}
	reqGB := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(formGB.Encode()))
	reqGB.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqGB.AddCookie(cookie)
	recGB := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recGB, reqGB)
	if recGB.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 deploying with GB memory, got %d body=%s", recGB.Code, recGB.Body.String())
	}
	instGB, err := h.store.GetInstanceBySlug(context.Background(), "local", "unit-gb")
	if err != nil {
		t.Fatalf("GetInstanceBySlug unit-gb: %v", err)
	}
	if instGB.RAMReservationMB != 4096 || instGB.RAMLimitMB != 4096 {
		t.Fatalf("expected 4096/4096 MB, got %d/%d", instGB.RAMReservationMB, instGB.RAMLimitMB)
	}

	// 2. memory_value=512 + memory_unit=MB -> 512 MB reserved & limit.
	formMB := url.Values{
		"game_id":      {"dummy"},
		"slug":         {"unit-mb"},
		"display_name": {"Unit MB"},
		"memory_value": {"512"},
		"memory_unit":  {"MB"},
		"port_rest":    {"8213"},
	}
	reqMB := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(formMB.Encode()))
	reqMB.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqMB.AddCookie(cookie)
	recMB := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recMB, reqMB)
	if recMB.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 deploying with MB memory, got %d body=%s", recMB.Code, recMB.Body.String())
	}
	instMB, err := h.store.GetInstanceBySlug(context.Background(), "local", "unit-mb")
	if err != nil {
		t.Fatalf("GetInstanceBySlug unit-mb: %v", err)
	}
	if instMB.RAMReservationMB != 512 || instMB.RAMLimitMB != 512 {
		t.Fatalf("expected 512/512 MB, got %d/%d", instMB.RAMReservationMB, instMB.RAMLimitMB)
	}

	// 3. Advanced split override on top of memory_value/memory_unit.
	formSplit := url.Values{
		"game_id":               {"dummy"},
		"slug":                  {"unit-split"},
		"display_name":          {"Unit Split"},
		"memory_value":          {"4"},
		"memory_unit":           {"GB"},
		"ram_reservation_value": {"2"},
		"ram_reservation_unit":  {"GB"},
		"port_rest":             {"8214"},
	}
	reqSplit := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(formSplit.Encode()))
	reqSplit.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSplit.AddCookie(cookie)
	recSplit := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recSplit, reqSplit)
	if recSplit.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 deploying with split override, got %d body=%s", recSplit.Code, recSplit.Body.String())
	}
	instSplit, err := h.store.GetInstanceBySlug(context.Background(), "local", "unit-split")
	if err != nil {
		t.Fatalf("GetInstanceBySlug unit-split: %v", err)
	}
	if instSplit.RAMReservationMB != 2048 || instSplit.RAMLimitMB != 4096 {
		t.Fatalf("expected 2048/4096 MB, got %d/%d", instSplit.RAMReservationMB, instSplit.RAMLimitMB)
	}

	// 4. Legacy direct ram_reservation_mb & ram_limit_mb compatibility.
	formLegacy := url.Values{
		"game_id":            {"dummy"},
		"slug":               {"unit-legacy"},
		"display_name":       {"Unit Legacy"},
		"ram_reservation_mb": {"1024"},
		"ram_limit_mb":       {"2048"},
		"port_rest":          {"8215"},
	}
	reqLegacy := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(formLegacy.Encode()))
	reqLegacy.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqLegacy.AddCookie(cookie)
	recLegacy := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recLegacy, reqLegacy)
	if recLegacy.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 deploying with legacy MB fields, got %d body=%s", recLegacy.Code, recLegacy.Body.String())
	}
	instLegacy, err := h.store.GetInstanceBySlug(context.Background(), "local", "unit-legacy")
	if err != nil {
		t.Fatalf("GetInstanceBySlug unit-legacy: %v", err)
	}
	if instLegacy.RAMReservationMB != 1024 || instLegacy.RAMLimitMB != 2048 {
		t.Fatalf("expected 1024/2048 MB, got %d/%d", instLegacy.RAMReservationMB, instLegacy.RAMLimitMB)
	}
}

func TestUpdateInstanceResources(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	inst, _, err := h.svc.DeployInstance(context.Background(), core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "res-test",
		GameID:           "dummy",
		DisplayName:      "Initial Name",
		RAMReservationMB: 1024,
		RAMLimitMB:       2048,
	})
	if err != nil {
		t.Fatalf("DeployInstance: %v", err)
	}

	form := url.Values{
		"display_name":       {"Updated Name"},
		"memory_value":       {"6"},
		"memory_unit":        {"GB"},
		"cpu_limit":          {"3.5"},
		"idle_timeout_min":   {"30"},
		"auto_start_present": {"1"},
		"auto_start":         {"true"},
	}
	req := httptest.NewRequest(http.MethodPost, "/instances/"+inst.ID+"/resources", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on POST /instances/%s/resources, got %d body=%s", inst.ID, rec.Code, rec.Body.String())
	}

	updated, err := h.store.GetInstance(context.Background(), inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if updated.DisplayName != "Updated Name" {
		t.Fatalf("expected DisplayName='Updated Name', got %q", updated.DisplayName)
	}
	if updated.RAMReservationMB != 6144 || updated.RAMLimitMB != 6144 {
		t.Fatalf("expected 6144/6144 MB, got %d/%d", updated.RAMReservationMB, updated.RAMLimitMB)
	}
	if updated.CPULimit != 3.5 {
		t.Fatalf("expected CPULimit=3.5, got %v", updated.CPULimit)
	}
	if updated.IdleTimeoutMin != 30 {
		t.Fatalf("expected IdleTimeoutMin=30, got %d", updated.IdleTimeoutMin)
	}
	if !updated.AutoStart {
		t.Fatal("expected AutoStart=true")
	}

	// Unchecking auto_start with auto_start_present=1 clears AutoStart.
	formUncheck := url.Values{
		"auto_start_present": {"1"},
	}
	req2 := httptest.NewRequest(http.MethodPost, "/instances/"+inst.ID+"/resources", strings.NewReader(formUncheck.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 unchecking auto_start, got %d", rec2.Code)
	}
	updated2, err := h.store.GetInstance(context.Background(), inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if updated2.AutoStart {
		t.Fatal("expected AutoStart=false after unchecking")
	}
}

func TestDevModeHidesDummyGame(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	// Default DevMode=false hides dummy from catalog buttons on /instances/new.
	req := httptest.NewRequest(http.MethodGet, "/instances/new", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /instances/new, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `href="/instances/new?game=dummy"`) {
		t.Fatal("expected dummy game hidden when DevMode=false")
	}

	// Explicitly requesting ?game=dummy still works.
	reqExplicit := httptest.NewRequest(http.MethodGet, "/instances/new?game=dummy", nil)
	reqExplicit.AddCookie(cookie)
	recExplicit := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recExplicit, reqExplicit)
	if recExplicit.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /instances/new?game=dummy, got %d", recExplicit.Code)
	}
	if !strings.Contains(recExplicit.Body.String(), `name="game_id" value="dummy"`) {
		t.Fatal("expected explicit ?game=dummy to render dummy deploy form")
	}

	// With DevMode=true, dummy is visible in catalog buttons.
	cat, err := catalog.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	devSrv := web.NewServerWithDeps("127.0.0.1:0", "v1.0.0-dev", h.svc, web.WebDeps{
		HostID:  "local",
		DevMode: true,
		Catalog: cat,
	})
	reqDev := httptest.NewRequest(http.MethodGet, "/instances/new", nil)
	reqDev.AddCookie(cookie)
	recDev := httptest.NewRecorder()
	devSrv.Handler().ServeHTTP(recDev, reqDev)
	if recDev.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /instances/new with DevMode=true, got %d", recDev.Code)
	}
	if !strings.Contains(recDev.Body.String(), `href="/instances/new?game=dummy"`) {
		t.Fatal("expected dummy game visible when DevMode=true")
	}
}

func TestBackupsHumanReadableSize(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")

	inst, _, err := h.svc.DeployInstance(context.Background(), core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:      "local",
		Slug:        "bkp-size",
		GameID:      "dummy",
		DisplayName: "Backup Size Test",
	})
	if err != nil {
		t.Fatalf("DeployInstance: %v", err)
	}

	b := &core.Backup{
		ID:          "bkp-human-1",
		HostID:      "local",
		InstanceID:  inst.ID,
		Kind:        core.BackupKindManual,
		Tag:         "manual",
		ArchivePath: filepath.Join(h.tmpDir, "backups", "fake.tar.zst"),
		SizeBytes:   5 * 1024 * 1024 / 2, // 2.5 MB
		Status:      "completed",
		CreatedAt:   time.Now().UTC(),
	}
	if err := h.store.CreateBackup(context.Background(), b); err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/backups", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /backups, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "2.5 MB") {
		t.Fatalf("expected human-readable size '2.5 MB' in /backups page, got:\n%s", rec.Body.String())
	}
}

type fakePlayitController struct {
	mu         sync.Mutex
	status     tunnel.PlayitStatus
	startCalls int
	stopCalls  int
}

func (f *fakePlayitController) Start(_ context.Context) (tunnel.PlayitStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	f.status = tunnel.PlayitStatus{
		Running:  true,
		ClaimURL: "https://playit.gg/claim/test-claim-abc",
	}
	return f.status, nil
}

func (f *fakePlayitController) Stop(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	f.status = tunnel.PlayitStatus{Running: false}
	return nil
}

func (f *fakePlayitController) Status(_ context.Context) tunnel.PlayitStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func TestNoobV1FeaturesWebUI(t *testing.T) {
	h := newTestHarness(t)
	playit := &fakePlayitController{}
	srv := web.NewServerWithDeps("127.0.0.1:0", "v1.0.0-test", h.svc, web.WebDeps{
		HostID:  "local",
		DevMode: false,
		Doctor:  h.doctor,
		Playit:  playit,
	})
	h.srv = srv
	cookie := h.seedCompletedSetup("pw123456")

	// 1. Dashboard empty state shows "Launch Your First Game Server" cards (and hides dummy when DevMode=false).
	reqDash := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDash.AddCookie(cookie)
	recDash := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDash, reqDash)
	if recDash.Code != http.StatusOK {
		t.Fatalf("GET / expected 200, got %d", recDash.Code)
	}
	dashBody := recDash.Body.String()
	for _, want := range []string{"Launch Your First Game Server", "/instances/new?game=minecraft", "/instances/new?game=palworld", "/instances/new?game=dragonwilds", "/instances/new?game=custom"} {
		if !strings.Contains(dashBody, want) {
			t.Fatalf("empty dashboard missing %q", want)
		}
	}
	if strings.Contains(dashBody, "/instances/new?game=dummy") {
		t.Fatal("empty dashboard should hide dummy game when DevMode=false")
	}

	// 2. /instances/new defaults auto_start and start_after_deploy to checked.
	reqNew := httptest.NewRequest(http.MethodGet, "/instances/new?game=minecraft", nil)
	reqNew.AddCookie(cookie)
	recNew := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNew, reqNew)
	if recNew.Code != http.StatusOK {
		t.Fatalf("GET /instances/new expected 200, got %d", recNew.Code)
	}
	newBody := recNew.Body.String()
	if !strings.Contains(newBody, `name="auto_start" value="true" checked`) || !strings.Contains(newBody, `name="start_after_deploy" value="true" checked`) {
		t.Fatalf("expected auto_start and start_after_deploy checked by default in /instances/new")
	}

	// 3. Playit.gg disclaimer + enable/disable flow on /network.
	reqNet := httptest.NewRequest(http.MethodGet, "/network", nil)
	reqNet.AddCookie(cookie)
	recNet := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNet, reqNet)
	if !strings.Contains(recNet.Body.String(), "independent third-party service outside Realmkeep") {
		t.Fatal("expected Playit.gg third-party disclaimer on /network")
	}

	enableForm := url.Values{"action": {"enable"}}
	reqPlayitOn := httptest.NewRequest(http.MethodPost, "/network/playit", strings.NewReader(enableForm.Encode()))
	reqPlayitOn.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqPlayitOn.AddCookie(cookie)
	recPlayitOn := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPlayitOn, reqPlayitOn)
	if recPlayitOn.Code != http.StatusSeeOther || playit.startCalls != 1 {
		t.Fatalf("expected 303 and startCalls=1, got code=%d calls=%d", recPlayitOn.Code, playit.startCalls)
	}

	recNetAfter := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNetAfter, reqNet)
	if !strings.Contains(recNetAfter.Body.String(), "https://playit.gg/claim/test-claim-abc") {
		t.Fatal("expected Playit.gg claim URL rendered on /network after enable")
	}

	disableForm := url.Values{"action": {"disable"}}
	reqPlayitOff := httptest.NewRequest(http.MethodPost, "/network/playit", strings.NewReader(disableForm.Encode()))
	reqPlayitOff.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqPlayitOff.AddCookie(cookie)
	recPlayitOff := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPlayitOff, reqPlayitOff)
	if recPlayitOff.Code != http.StatusSeeOther || playit.stopCalls != 1 {
		t.Fatalf("expected 303 and stopCalls=1, got code=%d calls=%d", recPlayitOff.Code, playit.stopCalls)
	}

	// 4. Tailscale Auth Key saved encrypted and passed to Ansible ExtraVars.
	tsForm := url.Values{
		"step":               {"3"},
		"tailscale_enabled":  {"true"},
		"tailscale_auth_key": {"tskey-auth-secret-999"},
	}
	reqTS := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(tsForm.Encode()))
	reqTS.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqTS.AddCookie(cookie)
	recTS := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recTS, reqTS)
	if recTS.Code != http.StatusSeeOther {
		t.Fatalf("POST /setup step=3 expected 303, got %d", recTS.Code)
	}
	stKey, err := h.svc.GetSetting(context.Background(), "network.tailscale_auth_key")
	if err != nil || stKey == nil || stKey.Value != "tskey-auth-secret-999" || !stKey.Encrypted {
		t.Fatalf("expected encrypted network.tailscale_auth_key, got %+v err=%v", stKey, err)
	}

	reqProv := httptest.NewRequest(http.MethodPost, "/network/provision", nil)
	reqProv.Header.Set("Accept", "application/json")
	reqProv.AddCookie(cookie)
	recProv := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recProv, reqProv)
	if recProv.Code != http.StatusOK {
		t.Fatalf("POST /network/provision expected 200, got %d", recProv.Code)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.ansible.runCount() > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if lastReq := h.ansible.lastRequest(); lastReq.ExtraVars["realmkeep_tailscale_auth_key"] != "tskey-auth-secret-999" {
		t.Fatalf("expected realmkeep_tailscale_auth_key in Ansible ExtraVars, got %+v", lastReq.ExtraVars)
	}

	// 5. Settings page shows Discord setup guide + Automated Daily Backups controls and saves schedule.
	reqSet := httptest.NewRequest(http.MethodGet, "/settings", nil)
	reqSet.AddCookie(cookie)
	recSet := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSet, reqSet)
	if recSet.Code != http.StatusOK {
		t.Fatalf("GET /settings expected 200, got %d", recSet.Code)
	}
	setBody := recSet.Body.String()
	if !strings.Contains(setBody, "How to create your Discord Bot") || !strings.Contains(setBody, "Automated Daily Backups") {
		t.Fatal("expected Discord setup guide and Automated Daily Backups controls on /settings")
	}

	saveForm := url.Values{
		"backup_retention_count":  {"7"},
		"backup_schedule_enabled": {"true"},
		"backup_schedule_hour":    {"2"},
	}
	reqSave := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(saveForm.Encode()))
	reqSave.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSave.AddCookie(cookie)
	recSave := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSave, reqSave)
	if recSave.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings expected 303, got %d (%s)", recSave.Code, recSave.Body.String())
	}
	if stH, err := h.svc.GetSetting(context.Background(), "backup.schedule_hour"); err != nil || stH == nil || stH.Value != "2" {
		t.Fatalf("expected backup.schedule_hour=2, got %+v err=%v", stH, err)
	}
}

func TestLoginForgotHintAndInstanceJoinBox(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")
	ctx := context.Background()

	// 1. GET /login includes the collapsible forgot-password CLI hint.
	recLogin := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recLogin, httptest.NewRequest(http.MethodGet, "/login", nil))
	if recLogin.Code != http.StatusOK {
		t.Fatalf("GET /login expected 200, got %d", recLogin.Code)
	}
	if !strings.Contains(recLogin.Body.String(), "sudo realmkeep reset-password") {
		t.Fatal("GET /login missing sudo realmkeep reset-password hint")
	}

	// 2. Deploy an instance and verify fallback Share With Friends box before DDNS is configured.
	inst, _, err := h.svc.DeployInstance(ctx, core.Actor{Type: core.ActorCLI, ID: "test"}, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-join",
		GameID:           "minecraft",
		DisplayName:      "Friends Craft",
		StartAfterDeploy: false,
	})
	if err != nil {
		t.Fatalf("DeployInstance: %v", err)
	}

	reqNoHost := httptest.NewRequest(http.MethodGet, "/instances/"+inst.ID, nil)
	reqNoHost.AddCookie(cookie)
	recNoHost := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recNoHost, reqNoHost)
	if recNoHost.Code != http.StatusOK {
		t.Fatalf("GET /instances/%s expected 200, got %d", inst.ID, recNoHost.Code)
	}
	noHostBody := recNoHost.Body.String()
	for _, want := range []string{"Share With Friends", "Home Network (LAN)", ":25565", "Copy LAN Address", "data-copy=", `href="/network"`} {
		if !strings.Contains(noHostBody, want) {
			t.Fatalf("instance detail (without PublicHost) missing %q in:\n%s", want, noHostBody)
		}
	}

	// 3. With network.ddns_domain set and status=starting, verify Join Address copy button and starting banner.
	if err := h.svc.SetSetting(ctx, core.Actor{Type: core.ActorSystem, ID: "test"}, core.Setting{
		Key:   "network.ddns_domain",
		Value: "play.example.com",
	}); err != nil {
		t.Fatalf("SetSetting network.ddns_domain: %v", err)
	}
	inst.Status = core.StatusStarting
	if err := h.store.UpdateInstance(ctx, inst); err != nil {
		t.Fatalf("UpdateInstance: %v", err)
	}

	reqDetail := httptest.NewRequest(http.MethodGet, "/instances/"+inst.ID, nil)
	reqDetail.AddCookie(cookie)
	recDetail := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recDetail, reqDetail)
	if recDetail.Code != http.StatusOK {
		t.Fatalf("GET /instances/%s expected 200, got %d", inst.ID, recDetail.Code)
	}
	detailBody := recDetail.Body.String()
	for _, want := range []string{
		"Share With Friends",
		"play.example.com:25565",
		"Copy Join Address",
		"Server is starting up",
	} {
		if !strings.Contains(detailBody, want) {
			t.Fatalf("instance detail missing %q", want)
		}
	}
}

func buildZipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func postMultipartFile(t *testing.T, handler http.Handler, cookie *http.Cookie, targetURL, fieldName, filename string, content []byte, extraFields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range extraFields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	fw, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, targetURL, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

type fakeSkillsController struct {
	mu           sync.Mutex
	info         mcp.SkillsInfo
	installCalls int
	installErr   error
}

func (f *fakeSkillsController) Install(_ context.Context) (*mcp.SkillsInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installCalls++
	if f.installErr != nil {
		return nil, f.installErr
	}
	f.info = mcp.SkillsInfo{
		Installed: true,
		Version:   "v1.0.0-test",
		Path:      "/tmp/test-skills",
		Files:     []string{"realmkeep-ops/SKILL.md", "realmkeep-ops/runbooks/crash-triage.md"},
	}
	cp := f.info
	return &cp, nil
}

func (f *fakeSkillsController) Status() mcp.SkillsInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info
}

func TestMCPSettingsTokenSkillsDialogAndEndpoint(t *testing.T) {
	h := newTestHarness(t)
	fakeSkills := &fakeSkillsController{
		info: mcp.SkillsInfo{Path: "/tmp/test-skills"},
	}
	srv := web.NewServerWithDeps("127.0.0.1:0", "v1.0.0-test", h.svc, web.WebDeps{
		HostID: "local",
		Skills: fakeSkills,
	})
	h.srv = srv
	cookie := h.seedCompletedSetup("pw123456")
	ctx := context.Background()

	// 1. /mcp is disabled by default -> 404 (not 303 redirect to /login) even without cookie.
	recDisabled := httptest.NewRecorder()
	reqDisabled := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	srv.Handler().ServeHTTP(recDisabled, reqDisabled)
	if recDisabled.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on disabled /mcp without cookie, got %d (loc=%q)", recDisabled.Code, recDisabled.Header().Get("Location"))
	}

	// 2. GET /settings renders AI Management card, Connect Any Agent dialog with dynamic host URL & all 5 clients.
	reqSet := httptest.NewRequest(http.MethodGet, "http://mybox.local:8080/settings", nil)
	reqSet.Host = "mybox.local:8080"
	reqSet.AddCookie(cookie)
	recSet := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSet, reqSet)
	if recSet.Code != http.StatusOK {
		t.Fatalf("GET /settings expected 200, got %d", recSet.Code)
	}
	body := recSet.Body.String()
	for _, want := range []string{
		"AI Management (MCP Server &amp; Skills)",
		"MCP: Disabled",
		"Skills: Not Installed",
		"Connect Any Agent",
		"http://mybox.local:8080/mcp",
		"Claude Desktop",
		"Claude Code",
		"Cursor",
		"Windsurf / Cline / Continue",
		"Antigravity / Other MCP Clients",
		"Do not forward port 8080 or expose",
		"&lt;YOUR_MCP_TOKEN&gt;",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /settings missing %q", want)
		}
	}

	// 3. POST /settings/mcp enables MCP and sets mode=operator.
	mcpForm := url.Values{
		"mcp_enabled": {"true"},
		"mcp_mode":    {"operator"},
	}
	reqSave := httptest.NewRequest(http.MethodPost, "/settings/mcp", strings.NewReader(mcpForm.Encode()))
	reqSave.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqSave.AddCookie(cookie)
	recSave := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSave, reqSave)
	if recSave.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/mcp expected 303, got %d (%s)", recSave.Code, recSave.Body.String())
	}
	if stEn, err := h.svc.GetSetting(ctx, mcp.SettingEnabled); err != nil || stEn == nil || stEn.Value != "true" {
		t.Fatalf("expected mcp.enabled=true, got %+v err=%v", stEn, err)
	}
	if stMode, err := h.svc.GetSetting(ctx, mcp.SettingMode); err != nil || stMode == nil || stMode.Value != mcp.ModeOperator {
		t.Fatalf("expected mcp.mode=operator, got %+v err=%v", stMode, err)
	}

	// 4. POST /settings/mcp/token rotates bearer token, stores encrypted hash, and displays plaintext ONCE.
	reqTok := httptest.NewRequest(http.MethodPost, "/settings/mcp/token", nil)
	reqTok.AddCookie(cookie)
	recTok := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recTok, reqTok)
	if recTok.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/mcp/token expected 303, got %d (%s)", recTok.Code, recTok.Body.String())
	}
	// Verify token is NOT in redirect URL.
	if strings.Contains(recTok.Header().Get("Location"), "rk_mcp_") {
		t.Fatalf("bearer token must not appear in redirect Location: %q", recTok.Header().Get("Location"))
	}

	// First GET /settings shows plaintext token once and injects it into snippets.
	reqSetAfterTok := httptest.NewRequest(http.MethodGet, "https://mybox.local:8080/settings", nil)
	reqSetAfterTok.Host = "mybox.local:8080"
	reqSetAfterTok.TLS = &tls.ConnectionState{}
	reqSetAfterTok.AddCookie(cookie)
	recSetAfterTok := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSetAfterTok, reqSetAfterTok)
	if recSetAfterTok.Code != http.StatusOK {
		t.Fatalf("GET /settings after token rotation expected 200, got %d", recSetAfterTok.Code)
	}
	afterTokBody := recSetAfterTok.Body.String()
	if !strings.Contains(afterTokBody, "https://mybox.local:8080/mcp") {
		t.Fatal("expected https://mybox.local:8080/mcp in Connect Any Agent dialog when TLS is active")
	}
	if !strings.Contains(afterTokBody, "MCP: Active") {
		t.Fatal("expected MCP: Active badge after enabling MCP")
	}
	idx := strings.Index(afterTokBody, "rk_mcp_")
	if idx < 0 {
		t.Fatal("expected newly generated rk_mcp_ token rendered once on GET /settings")
	}
	// Extract the 71-char token ("rk_mcp_" + 64 hex chars).
	plaintextToken := afterTokBody[idx : idx+len("rk_mcp_")+64]

	// Second GET /settings must NOT show the plaintext token again.
	reqSetSecond := httptest.NewRequest(http.MethodGet, "http://mybox.local:8080/settings", nil)
	reqSetSecond.Host = "mybox.local:8080"
	reqSetSecond.AddCookie(cookie)
	recSetSecond := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSetSecond, reqSetSecond)
	if strings.Contains(recSetSecond.Body.String(), plaintextToken) {
		t.Fatal("expected plaintext MCP token to be shown only once")
	}

	// Verify stored setting is hashed + encrypted and redacted in realmkeep.yaml export.
	stHash, err := h.svc.GetSetting(ctx, mcp.SettingTokenHash)
	if err != nil || stHash == nil || !stHash.Encrypted {
		t.Fatalf("expected encrypted mcp.token_hash setting, got %+v err=%v", stHash, err)
	}
	if stHash.Value == plaintextToken {
		t.Fatal("mcp.token_hash must store SHA-256 hash, not plaintext")
	}

	reqExp := httptest.NewRequest(http.MethodPost, "/settings/export", strings.NewReader(""))
	reqExp.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqExp.AddCookie(cookie)
	recExp := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recExp, reqExp)
	if recExp.Code != http.StatusOK {
		t.Fatalf("POST /settings/export expected 200, got %d", recExp.Code)
	}
	expBody := recExp.Body.String()
	if strings.Contains(expBody, stHash.Value) || strings.Contains(expBody, plaintextToken) {
		t.Fatal("MCP token/hash leaked into redacted realmkeep.yaml export")
	}
	if !strings.Contains(expBody, "mcp.token_hash: <REDACTED>") && !strings.Contains(expBody, `mcp.token_hash: "<REDACTED>"`) {
		t.Fatalf("expected mcp.token_hash redacted in export YAML:\n%s", expBody)
	}

	// 5. POST /settings/mcp/skills triggers on-demand install and updates SQLite settings.
	reqSkills := httptest.NewRequest(http.MethodPost, "/settings/mcp/skills", nil)
	reqSkills.AddCookie(cookie)
	recSkills := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSkills, reqSkills)
	if recSkills.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/mcp/skills expected 303, got %d (%s)", recSkills.Code, recSkills.Body.String())
	}
	if fakeSkills.installCalls != 1 {
		t.Fatalf("expected 1 skills Install call, got %d", fakeSkills.installCalls)
	}
	if stInst, err := h.svc.GetSetting(ctx, mcp.SettingSkillsInstalled); err != nil || stInst == nil || stInst.Value != "true" {
		t.Fatalf("expected mcp.skills_installed=true, got %+v err=%v", stInst, err)
	}
	if stReq, err := h.svc.GetSetting(ctx, mcp.SettingSkillsRequested); err != nil || stReq == nil || stReq.Value != "true" {
		t.Fatalf("expected mcp.skills_requested=true, got %+v err=%v", stReq, err)
	}

	// 6. /mcp auth flow without browser cookie:
	// 6a. GET /mcp -> 405 Method Not Allowed.
	recGetMCP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recGetMCP, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if recGetMCP.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET /mcp when enabled, got %d", recGetMCP.Code)
	}

	// 6b. POST /mcp without Bearer token -> 401 Unauthorized.
	recNoAuth := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recNoAuth, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)))
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on POST /mcp without token, got %d", recNoAuth.Code)
	}

	// 6c. POST /mcp with wrong Bearer token -> 401 Unauthorized.
	reqBadTok := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	reqBadTok.Header.Set("Authorization", "Bearer rk_mcp_wrongtoken")
	recBadTok := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBadTok, reqBadTok)
	if recBadTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on POST /mcp with wrong token, got %d", recBadTok.Code)
	}

	// 6d. POST /mcp with valid Bearer token -> 200 OK JSON-RPC response.
	reqGoodTok := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	reqGoodTok.Header.Set("Authorization", "Bearer "+plaintextToken)
	reqGoodTok.Header.Set("Content-Type", "application/json")
	recGoodTok := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recGoodTok, reqGoodTok)
	if recGoodTok.Code != http.StatusOK {
		t.Fatalf("expected 200 on POST /mcp with valid token, got %d (%s)", recGoodTok.Code, recGoodTok.Body.String())
	}
	if !strings.Contains(recGoodTok.Body.String(), `"realmkeep"`) {
		t.Fatalf("expected realmkeep serverInfo in /mcp initialize response, got: %s", recGoodTok.Body.String())
	}
}

func TestMCPAutoGenerateTokenOnFirstEnable(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.seedCompletedSetup("pw123456")
	ctx := context.Background()

	// 1. Enable MCP with no existing mcp.token_hash -> auto-generates token and stores pending banner.
	enableForm := url.Values{
		"mcp_enabled": {"true"},
		"mcp_mode":    {"readonly"},
	}
	reqEn := httptest.NewRequest(http.MethodPost, "/settings/mcp", strings.NewReader(enableForm.Encode()))
	reqEn.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqEn.AddCookie(cookie)
	recEn := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recEn, reqEn)
	if recEn.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/mcp expected 303, got %d (%s)", recEn.Code, recEn.Body.String())
	}
	loc := recEn.Header().Get("Location")
	if strings.Contains(loc, "rk_mcp_") {
		t.Fatalf("bearer token must not appear in redirect Location: %q", loc)
	}
	if !strings.Contains(loc, "bearer+token+generated") && !strings.Contains(loc, "bearer%20token%20generated") {
		t.Fatalf("expected auto-generated flash message in redirect Location, got %q", loc)
	}

	stHash1, err := h.svc.GetSetting(ctx, mcp.SettingTokenHash)
	if err != nil || stHash1 == nil || strings.TrimSpace(stHash1.Value) == "" {
		t.Fatalf("expected mcp.token_hash to be auto-generated, got %+v err=%v", stHash1, err)
	}

	// 2. First GET /settings displays the auto-generated token once.
	reqGet1 := httptest.NewRequest(http.MethodGet, "http://mybox.local:8080/settings", nil)
	reqGet1.Host = "mybox.local:8080"
	reqGet1.AddCookie(cookie)
	recGet1 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recGet1, reqGet1)
	if recGet1.Code != http.StatusOK {
		t.Fatalf("GET /settings expected 200, got %d", recGet1.Code)
	}
	body1 := recGet1.Body.String()
	idx := strings.Index(body1, "rk_mcp_")
	if idx < 0 {
		t.Fatal("expected auto-generated rk_mcp_ token rendered on first GET /settings")
	}
	firstToken := body1[idx : idx+len("rk_mcp_")+64]

	// 3. Second GET /settings does NOT display the token again.
	reqGet2 := httptest.NewRequest(http.MethodGet, "http://mybox.local:8080/settings", nil)
	reqGet2.Host = "mybox.local:8080"
	reqGet2.AddCookie(cookie)
	recGet2 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recGet2, reqGet2)
	if strings.Contains(recGet2.Body.String(), firstToken) {
		t.Fatal("expected auto-generated plaintext MCP token to be shown only once")
	}

	// 4. Re-saving MCP settings when a token is already configured must NOT rotate it.
	resaveForm := url.Values{
		"mcp_enabled": {"true"},
		"mcp_mode":    {"operator"},
	}
	reqResave := httptest.NewRequest(http.MethodPost, "/settings/mcp", strings.NewReader(resaveForm.Encode()))
	reqResave.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqResave.AddCookie(cookie)
	recResave := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recResave, reqResave)
	if recResave.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/mcp resave expected 303, got %d", recResave.Code)
	}
	if strings.Contains(recResave.Header().Get("Location"), "generated") {
		t.Fatalf("expected no token generation message on resave, got %q", recResave.Header().Get("Location"))
	}

	stHash2, err := h.svc.GetSetting(ctx, mcp.SettingTokenHash)
	if err != nil || stHash2 == nil || stHash2.Value != stHash1.Value {
		t.Fatalf("expected mcp.token_hash unchanged on resave: before=%q after=%+v err=%v", stHash1.Value, stHash2, err)
	}

	reqGet3 := httptest.NewRequest(http.MethodGet, "http://mybox.local:8080/settings", nil)
	reqGet3.Host = "mybox.local:8080"
	reqGet3.AddCookie(cookie)
	recGet3 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recGet3, reqGet3)
	if strings.Contains(recGet3.Body.String(), "rk_mcp_") {
		t.Fatal("expected no pending token banner after resave when token already existed")
	}
}
