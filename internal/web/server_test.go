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
	"github.com/Ehan1213/realmkeep/internal/profile"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/trace"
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

	// X-Forwarded-Proto: https -> Secure=true.
	xfpReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(goodForm.Encode()))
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
		t.Fatalf("expected Secure=true with X-Forwarded-Proto: https, got %+v", xfpCookie)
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
