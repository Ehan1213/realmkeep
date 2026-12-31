package core_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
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

	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/profile"
	"github.com/Ehan1213/realmkeep/internal/store"
)

// --- Test Doubles ---

type fakeContainer struct {
	workDir     string
	composeYAML []byte
	info        core.ContainerInfo
	logs        []string
	failDeploy  bool
}

type fakeDocker struct {
	mu          sync.Mutex
	containers  map[string]*fakeContainer
	deployErr   error
	pullErr     error
	stopErr     error
	pullDigest  string
	execResults []*core.ExecResult
	execCmds    [][]string
	logOpts     []core.LogOptions
	onStart     func(instanceID string, c *fakeContainer) error
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		containers: make(map[string]*fakeContainer),
		pullDigest: "sha256:" + strings.Repeat("a", 64),
	}
}

func (f *fakeDocker) Deploy(_ context.Context, req core.DeployRequest) (*core.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deployErr != nil {
		return nil, f.deployErr
	}
	if err := os.MkdirAll(req.WorkDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, "compose.yml"), req.ComposeYAML, 0o640); err != nil {
		return nil, err
	}
	c := &fakeContainer{
		workDir:     req.WorkDir,
		composeYAML: append([]byte(nil), req.ComposeYAML...),
		info: core.ContainerInfo{
			ID:          "ctr-" + req.InstanceID,
			Name:        "realmkeep-" + req.InstanceID,
			ImageDigest: f.pullDigest,
			State:       "created",
			Health:      "none",
		},
	}
	if existing, ok := f.containers[req.InstanceID]; ok {
		c.logs = existing.logs
	}
	f.containers[req.InstanceID] = c
	cp := c.info
	return &cp, nil
}

func (f *fakeDocker) Start(_ context.Context, instanceID string) error {
	f.mu.Lock()
	c, ok := f.containers[instanceID]
	onStart := f.onStart
	f.mu.Unlock()
	if !ok {
		return core.ErrNotFound
	}
	if onStart != nil {
		f.mu.Lock()
		err := onStart(instanceID, c)
		f.mu.Unlock()
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// Default behavior: inspect composeYAML for SIM_CRASH_ON_START or CRASH_MOD
	composeStr := string(c.composeYAML)
	if strings.Contains(composeStr, `SIM_CRASH_ON_START: "true"`) {
		c.info.State = "exited"
		c.info.ExitCode = 137
		c.info.OOMKilled = true
		c.info.Health = "unhealthy"
		c.logs = append(c.logs, "FATAL: Out of memory: Killed process (exit 137)")
		return nil
	}
	c.info.State = "running"
	c.info.ExitCode = 0
	c.info.OOMKilled = false
	c.info.Health = "healthy"
	c.info.StartedAt = time.Now().UTC()
	return nil
}

func (f *fakeDocker) Stop(_ context.Context, instanceID string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopErr != nil {
		return f.stopErr
	}
	c, ok := f.containers[instanceID]
	if !ok {
		return core.ErrNotFound
	}
	c.info.State = "exited"
	c.info.ExitCode = 0
	c.info.Health = "none"
	c.info.FinishedAt = time.Now().UTC()
	return nil
}

func (f *fakeDocker) Restart(ctx context.Context, instanceID string, timeout time.Duration) error {
	if err := f.Stop(ctx, instanceID, timeout); err != nil {
		return err
	}
	return f.Start(ctx, instanceID)
}

func (f *fakeDocker) Remove(_ context.Context, instanceID string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, instanceID)
	return nil
}

func (f *fakeDocker) Inspect(_ context.Context, instanceID string) (*core.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[instanceID]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := c.info
	return &cp, nil
}

func (f *fakeDocker) Stats(_ context.Context, instanceID string) (*core.ContainerStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[instanceID]; !ok {
		return nil, core.ErrNotFound
	}
	return &core.ContainerStats{CPUPercent: 1.5, MemoryUsageMB: 512, MemoryLimitMB: 4096}, nil
}

func (f *fakeDocker) Logs(_ context.Context, instanceID string, opts core.LogOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	f.logOpts = append(f.logOpts, opts)
	c, ok := f.containers[instanceID]
	if !ok {
		f.mu.Unlock()
		return nil, core.ErrNotFound
	}
	lines := append([]string(nil), c.logs...)
	f.mu.Unlock()

	if opts.Tail > 0 && len(lines) > opts.Tail {
		lines = lines[len(lines)-opts.Tail:]
	}
	body := strings.Join(lines, "\n")
	if body != "" {
		body += "\n"
	}
	return io.NopCloser(strings.NewReader(body)), nil
}

func (f *fakeDocker) Exec(_ context.Context, instanceID string, cmd []string) (*core.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[instanceID]; !ok {
		return nil, core.ErrNotFound
	}
	f.execCmds = append(f.execCmds, append([]string(nil), cmd...))
	if len(f.execResults) > 0 {
		res := f.execResults[0]
		f.execResults = f.execResults[1:]
		return res, nil
	}
	return &core.ExecResult{ExitCode: 0, Stdout: "ok"}, nil
}

func (f *fakeDocker) PullImage(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pullErr != nil {
		return "", f.pullErr
	}
	return f.pullDigest, nil
}

type fakeQuery struct {
	mu      sync.Mutex
	players map[string]int
	targets []core.QueryTarget
	err     error
}

func newFakeQuery() *fakeQuery {
	return &fakeQuery{players: make(map[string]int)}
}

func (q *fakeQuery) set(instanceID string, count int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.players[instanceID] = count
}

func (q *fakeQuery) QueryPlayers(_ context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	metaCopy := make(map[string]string, len(target.Meta))
	for k, v := range target.Meta {
		metaCopy[k] = v
	}
	target.Meta = metaCopy
	q.targets = append(q.targets, target)
	if q.err != nil {
		return nil, q.err
	}
	return &core.PlayerStatus{
		Online:      q.players[target.InstanceID],
		Max:         20,
		Source:      "fake",
		CollectedAt: time.Now().UTC(),
	}, nil
}

type fakeUpdateChecker struct {
	mu      sync.Mutex
	updates map[string]*core.UpdateStatus
	targets []core.UpdateTarget
}

func newFakeUpdateChecker() *fakeUpdateChecker {
	return &fakeUpdateChecker{updates: make(map[string]*core.UpdateStatus)}
}

func (u *fakeUpdateChecker) CheckUpdate(_ context.Context, target core.UpdateTarget) (*core.UpdateStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.targets = append(u.targets, target)
	if st, ok := u.updates[target.InstanceID]; ok {
		cp := *st
		return &cp, nil
	}
	return &core.UpdateStatus{
		CurrentVersion:  target.CurrentVersion,
		LatestVersion:   target.CurrentVersion,
		UpdateAvailable: false,
		CheckedAt:       time.Now().UTC(),
	}, nil
}

type fakeNotifier struct {
	name   string
	mu     sync.Mutex
	events []core.NotificationEvent
}

func (n *fakeNotifier) Name() string { return n.name }

func (n *fakeNotifier) Send(_ context.Context, ev core.NotificationEvent) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, ev)
	return nil
}

func (n *fakeNotifier) list() []core.NotificationEvent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]core.NotificationEvent(nil), n.events...)
}

type fakeLogIngestor struct {
	mu     sync.Mutex
	lines  map[string][]string
	resets []string
}

func (l *fakeLogIngestor) IngestLine(instanceID, line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lines == nil {
		l.lines = make(map[string][]string)
	}
	l.lines[instanceID] = append(l.lines[instanceID], line)
}

func (l *fakeLogIngestor) Reset(instanceID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.resets = append(l.resets, instanceID)
	delete(l.lines, instanceID)
}

type fakePlayerOverride struct {
	mu     sync.Mutex
	counts map[string]int
}

func (p *fakePlayerOverride) SetManualCount(instanceID string, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts == nil {
		p.counts = make(map[string]int)
	}
	p.counts[instanceID] = count
}

func (p *fakePlayerOverride) ClearManualCount(instanceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.counts, instanceID)
}

type fakeDoctor struct {
	report *core.DoctorReport
}

func (d *fakeDoctor) Run(_ context.Context, hostID string) (*core.DoctorReport, error) {
	if d.report != nil {
		return d.report, nil
	}
	return &core.DoctorReport{
		HostID: hostID,
		Checks: []core.DoctorCheckResult{{ID: "firewall", Status: core.DoctorPass, Summary: "ok"}},
	}, nil
}

type fakeAnsible struct{}

func (a *fakeAnsible) Run(_ context.Context, _ core.ProvisionRequest, _ io.Writer) (*core.ProvisionResult, error) {
	return &core.ProvisionResult{Succeeded: true, Changed: 2}, nil
}
func (a *fakeAnsible) CleanupKeys(_ context.Context) error { return nil }

// --- Test Harness Helper ---

type testEnv struct {
	ctx        context.Context
	tmpDir     string
	store      *store.SQLiteStore
	catalog    *catalog.Registry
	docker     *fakeDocker
	query      *fakeQuery
	updates    *fakeUpdateChecker
	notifier   *fakeNotifier
	backupDest *backup.LocalDestination
	ingestor   *fakeLogIngestor
	override   *fakePlayerOverride
	svc        *core.Service
	chownCalls []string
	diskMu     sync.Mutex
	diskTotal  uint64
	diskFree   uint64
	nowMu      sync.Mutex
	nowTime    time.Time
}

func setupTestEnv(t *testing.T, hostRAMMB int64) *testEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}

	fd := newFakeDocker()
	fq := newFakeQuery()
	fu := newFakeUpdateChecker()
	fn := &fakeNotifier{name: "discord"}
	fi := &fakeLogIngestor{}
	fo := &fakePlayerOverride{}

	env := &testEnv{
		ctx:       ctx,
		tmpDir:    tmpDir,
		store:     st,
		catalog:   reg,
		docker:    fd,
		query:     fq,
		updates:   fu,
		notifier:  fn,
		ingestor:  fi,
		override:  fo,
		diskTotal: 100 << 30, // 100 GiB
		diskFree:  60 << 30,  // 60 GiB (40% used)
		nowTime:   time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
	}

	bkpDir := filepath.Join(tmpDir, "backups")
	bkp := &backup.LocalDestination{
		BaseDir: bkpDir,
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			env.diskMu.Lock()
			defer env.diskMu.Unlock()
			return env.diskTotal, env.diskFree, nil
		},
		ChownFunc: func(_ string, _, _ int) error { return nil },
	}
	env.backupDest = bkp

	var chownMu sync.Mutex
	svc, err := core.NewService(core.Dependencies{
		Store: st,
		Profiler: &profile.FixtureProfiler{
			ProfileData: core.HostProfile{
				Hostname:   "test-host",
				OSVersion:  "Ubuntu 24.04",
				CPUModel:   "Test CPU",
				CPUCores:   8,
				RAMTotalMB: hostRAMMB,
			},
		},
		Docker:         fd,
		Ansible:        &fakeAnsible{},
		Query:          fq,
		UpdateChecker:  fu,
		BackupDest:     bkp,
		Notifiers:      []core.Notifier{fn},
		Catalog:        reg,
		Translator:     diagnose.NewTranslator(),
		Doctor:         &fakeDoctor{},
		LogIngestor:    fi,
		PlayerOverride: fo,
		DiskFreeFunc: func(_ string) (uint64, uint64, error) {
			env.diskMu.Lock()
			defer env.diskMu.Unlock()
			return env.diskTotal, env.diskFree, nil
		},
		ChownFunc: func(p string, uid, gid int) error {
			if uid != 1000 || gid != 1000 {
				t.Errorf("unexpected chown uid/gid %d:%d on %s", uid, gid, p)
			}
			chownMu.Lock()
			env.chownCalls = append(env.chownCalls, p)
			chownMu.Unlock()
			return nil
		},
		StartupTimeout:  500 * time.Millisecond,
		HealthPollEvery: 5 * time.Millisecond,
		IdlePollEvery:   15 * time.Millisecond,
		UpdatePollEvery: 20 * time.Millisecond,
		NowFunc: func() time.Time {
			env.nowMu.Lock()
			defer env.nowMu.Unlock()
			return env.nowTime
		},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	env.svc = svc

	dataPath := filepath.Join(tmpDir, "games")
	err = svc.RegisterHost(ctx, core.Actor{Type: core.ActorCLI, ID: "admin"}, &core.Host{
		ID:         "local",
		Name:       "local",
		Hostname:   "test-host",
		RAMTotalMB: hostRAMMB,
		DataPath:   dataPath,
		BackupPath: bkpDir,
		IsLocal:    true,
	})
	if err != nil {
		t.Fatalf("register host: %v", err)
	}

	return env
}

// --- Tests ---

func TestDeployInstance_PortsOwnershipAndFailureCleanup(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "alice"}

	// 1. Minecraft deploy: internal RCON port MUST bind 127.0.0.1, ChownFunc called with 1000:1000.
	mc, mcPorts, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:      "local",
		Slug:        "mc-main",
		GameID:      "minecraft",
		DisplayName: "MC Main",
		Config:      map[string]string{"EULA": "TRUE"},
	})
	if err != nil {
		t.Fatalf("deploy minecraft: %v", err)
	}
	if len(mcPorts) != 2 {
		t.Fatalf("expected 2 minecraft ports, got %d", len(mcPorts))
	}
	for _, p := range mcPorts {
		if p.Purpose == "rcon" && p.BindAddr != "127.0.0.1" {
			t.Fatalf("expected rcon bind_addr 127.0.0.1, got %q", p.BindAddr)
		}
		if p.Purpose == "game" && p.BindAddr != "0.0.0.0" {
			t.Fatalf("expected game bind_addr 0.0.0.0, got %q", p.BindAddr)
		}
	}
	if len(env.chownCalls) == 0 {
		t.Fatalf("expected ChownFunc to be invoked for data dir")
	}

	// 2. Collision rejection when deploying second Minecraft without port overrides.
	_, _, err = env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "mc-conflict",
		GameID: "minecraft",
		Config: map[string]string{"EULA": "TRUE"},
	})
	if !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate default ports, got %v", err)
	}

	// 3. Auto-pick unused ports when PortOverrides[purpose] == 0.
	mc2, mc2Ports, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:        "local",
		Slug:          "mc-auto",
		GameID:        "minecraft",
		Config:        map[string]string{"EULA": "TRUE"},
		PortOverrides: map[string]int{"game": 0, "rcon": 0},
	})
	if err != nil {
		t.Fatalf("deploy minecraft with auto port pick: %v", err)
	}
	for _, p := range mc2Ports {
		if p.Purpose == "game" && p.HostPort == 25565 {
			t.Fatalf("expected auto-picked game port != 25565, got %d", p.HostPort)
		}
		if p.Purpose == "rcon" && (p.HostPort == 25575 || p.BindAddr != "127.0.0.1") {
			t.Fatalf("expected auto-picked rcon port != 25575 on 127.0.0.1, got %+v", p)
		}
	}
	_ = mc2

	// 4. Dragonwilds exact_port_match enforcement & required OWNER_ID validation.
	_, _, err = env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "dw-no-owner",
		GameID: "dragonwilds",
	})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for missing OWNER_ID, got %v", err)
	}

	_, _, err = env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:        "local",
		Slug:          "dw-bad-port",
		GameID:        "dragonwilds",
		Config:        map[string]string{"OWNER_ID": "76561198000000000"},
		PortOverrides: map[string]int{"game": 7778},
	})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for non-exact dragonwilds port override, got %v", err)
	}

	dw, dwPorts, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "dw-ok",
		GameID: "dragonwilds",
		Config: map[string]string{"OWNER_ID": "76561198000000000"},
	})
	if err != nil {
		t.Fatalf("deploy dragonwilds: %v", err)
	}
	for _, p := range dwPorts {
		if !p.ExactPortMatch || p.HostPort != p.ContainerPort {
			t.Fatalf("expected exact port match for dragonwilds, got %+v", p)
		}
	}
	_ = dw

	// 5. Failed Docker.Deploy MUST clean up partial SQLite instances & port_allocations rows!
	env.docker.deployErr = errors.New("simulated compose failure")
	_, _, err = env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:        "local",
		Slug:          "mc-fail-deploy",
		GameID:        "minecraft",
		Config:        map[string]string{"EULA": "TRUE"},
		PortOverrides: map[string]int{"game": 25570, "rcon": 25580},
	})
	if err == nil {
		t.Fatalf("expected deploy failure")
	}
	env.docker.deployErr = nil

	if _, getErr := env.store.GetInstanceBySlug(env.ctx, "local", "mc-fail-deploy"); !errors.Is(getErr, core.ErrNotFound) {
		t.Fatalf("expected failed deploy instance row to be cleaned up, got %v", getErr)
	}
	ports, err := env.store.ListPorts(env.ctx, "local")
	if err != nil {
		t.Fatalf("list ports: %v", err)
	}
	for _, p := range ports {
		if p.HostPort == 25570 || p.HostPort == 25580 {
			t.Fatalf("expected failed deploy port %d to be cleaned up", p.HostPort)
		}
	}
	_ = mc
}

func TestStartInstance_RAMEvictionAndInsufficientError(t *testing.T) {
	// 8192 MB host -> 1536 MB OS reserve -> 6656 MB usable RAM.
	env := setupTestEnv(t, 8192)
	actor := core.Actor{Type: core.ActorDiscord, ID: "discord-user"}

	instA, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "srv-a",
		GameID:           "dummy",
		RAMReservationMB: 4096,
		RAMLimitMB:       4096,
		PortOverrides:    map[string]int{"rest": 18212},
	})
	if err != nil {
		t.Fatalf("deploy srv-a: %v", err)
	}
	instB, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "srv-b",
		GameID:           "dummy",
		RAMReservationMB: 4096,
		RAMLimitMB:       4096,
		PortOverrides:    map[string]int{"rest": 18213},
	})
	if err != nil {
		t.Fatalf("deploy srv-b: %v", err)
	}

	// Start A cleanly.
	resA, err := env.svc.StartInstance(env.ctx, actor, instA.ID)
	if err != nil {
		t.Fatalf("start srv-a: %v", err)
	}
	if resA.Instance.Status != core.StatusRunning {
		t.Fatalf("expected srv-a running, got %s", resA.Instance.Status)
	}

	// With 0 players on A, starting B (4096 MB) requires 8192 > 6656 usable -> evicts A!
	env.query.set(instA.ID, 0)
	resB, err := env.svc.StartInstance(env.ctx, actor, instB.ID)
	if err != nil {
		t.Fatalf("start srv-b with eviction: %v", err)
	}
	if len(resB.EvictedSlugs) != 1 || resB.EvictedSlugs[0] != "srv-a" {
		t.Fatalf("expected srv-a evicted, got %v", resB.EvictedSlugs)
	}
	if resB.ReclaimedRAMMB != 4096 {
		t.Fatalf("expected 4096 MB reclaimed, got %d", resB.ReclaimedRAMMB)
	}
	freshA, _ := env.store.GetInstance(env.ctx, instA.ID)
	if freshA.Status != core.StatusStopped {
		t.Fatalf("expected evicted srv-a to be stopped, got %s", freshA.Status)
	}

	// Now put 2 active players on B and try to start A -> MUST return RAMInsufficientError!
	env.query.set(instB.ID, 2)
	_, err = env.svc.StartInstance(env.ctx, actor, instA.ID)
	if !errors.Is(err, core.ErrInsufficientRAM) {
		t.Fatalf("expected ErrInsufficientRAM when active players block eviction, got %v", err)
	}
	var ramErr *core.RAMInsufficientError
	if !errors.As(err, &ramErr) {
		t.Fatalf("expected *core.RAMInsufficientError, got %T", err)
	}
	if len(ramErr.Active) != 1 || ramErr.Active[0].Slug != "srv-b" || ramErr.Active[0].OnlinePlayers != 2 {
		t.Fatalf("unexpected RAMInsufficientError breakdown: %+v", ramErr)
	}

	// Verify instance.evict audit entry exists.
	audits, err := env.svc.ListAudit(env.ctx, 50)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	foundEvict := false
	for _, a := range audits {
		if a.Action == "instance.evict" && a.InstanceID == instA.ID && a.Status == "ok" {
			foundEvict = true
		}
	}
	if !foundEvict {
		t.Fatalf("expected instance.evict audit entry")
	}
}

func TestStartInstance_ConcurrentSerializationNoOvercommit(t *testing.T) {
	// 8192 MB host -> 6656 MB usable RAM.
	// Two 4096 MB instances with active players cannot both run simultaneously (8192 > 6656).
	env := setupTestEnv(t, 8192)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	i1, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "conc-1",
		GameID:           "dummy",
		RAMReservationMB: 4096,
		PortOverrides:    map[string]int{"rest": 18231},
	})
	if err != nil {
		t.Fatalf("deploy conc-1: %v", err)
	}
	i2, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "conc-2",
		GameID:           "dummy",
		RAMReservationMB: 4096,
		PortOverrides:    map[string]int{"rest": 18232},
	})
	if err != nil {
		t.Fatalf("deploy conc-2: %v", err)
	}
	// Mark both as having 1 player so neither is evictable once running.
	env.query.set(i1.ID, 1)
	env.query.set(i2.ID, 1)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, id := range []string{i1.ID, i2.ID} {
		wg.Add(1)
		go func(instID string) {
			defer wg.Done()
			_, startErr := env.svc.StartInstance(env.ctx, actor, instID)
			errs <- startErr
		}(id)
	}
	wg.Wait()
	close(errs)

	var successes, ramFailures int
	for e := range errs {
		if e == nil {
			successes++
		} else if errors.Is(e, core.ErrInsufficientRAM) {
			ramFailures++
		} else {
			t.Fatalf("unexpected concurrent start error: %v", e)
		}
	}
	if successes != 1 || ramFailures != 1 {
		t.Fatalf("expected exactly 1 success and 1 ErrInsufficientRAM, got successes=%d ramFailures=%d", successes, ramFailures)
	}
}

func TestStopInstance_RefusesPlayersOnlineAndForcesWhenRequested(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorDiscord, ID: "player1"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-play",
		GameID:           "dummy",
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy+start: %v", err)
	}

	env.query.set(inst.ID, 3)
	err = env.svc.StopInstance(env.ctx, actor, inst.ID, false)
	if !errors.Is(err, core.ErrPlayersOnline) {
		t.Fatalf("expected ErrPlayersOnline when stopping without force, got %v", err)
	}

	// Audit log should record denied stop.
	audits, _ := env.svc.ListAudit(env.ctx, 20)
	foundDenied := false
	for _, a := range audits {
		if a.Action == "instance.stop" && a.Status == "denied" && a.InstanceID == inst.ID {
			foundDenied = true
		}
	}
	if !foundDenied {
		t.Fatalf("expected denied stop audit entry")
	}

	// Force stop succeeds and creates pre-stop backup.
	if err := env.svc.StopInstance(env.ctx, core.Actor{Type: core.ActorWeb, ID: "admin"}, inst.ID, true); err != nil {
		t.Fatalf("force stop: %v", err)
	}
	fresh, _ := env.store.GetInstance(env.ctx, inst.ID)
	if fresh.Status != core.StatusStopped {
		t.Fatalf("expected stopped status, got %s", fresh.Status)
	}
	backups, _ := env.svc.ListBackups(env.ctx, inst.ID)
	if len(backups) == 0 || backups[0].Kind != core.BackupKindPreStop {
		t.Fatalf("expected pre-stop backup created, got %+v", backups)
	}
}

func TestAutoRollback_CrashExit137AndMaxOneRetryCap(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "rb-test",
		GameID:           "dummy",
		Config:           map[string]string{"SIM_SERVER_NAME": "healthy-world", "SIM_CRASH_ON_START": "false"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy+start: %v", err)
	}

	// Seed a world file in DataDir before bad update.
	worldFile := filepath.Join(inst.DataDir, "world", "level.dat")
	if err := os.MkdirAll(filepath.Dir(worldFile), 0o755); err != nil {
		t.Fatalf("mkdir world: %v", err)
	}
	if err := os.WriteFile(worldFile, []byte("GOOD_WORLD_DATA"), 0o644); err != nil {
		t.Fatalf("write level.dat: %v", err)
	}

	// 1. Trigger a bad config causing exit 137 / OOMKilled.
	rbInst, err := env.svc.UpdateInstanceConfig(env.ctx, actor, inst.ID, map[string]string{
		"SIM_SERVER_NAME":    "bad-world",
		"SIM_CRASH_ON_START": "true",
	}, nil)
	if err == nil {
		t.Fatalf("expected error from failed config update that triggered rollback")
	}
	if rbInst.Status != core.StatusRunning {
		t.Fatalf("expected rolled-back instance to be running, got %s", rbInst.Status)
	}
	if rbInst.RollbackAttempts != 1 {
		t.Fatalf("expected RollbackAttempts == 1, got %d", rbInst.RollbackAttempts)
	}
	if !strings.Contains(rbInst.ConfigJSON, "healthy-world") {
		t.Fatalf("expected restored ConfigJSON to contain healthy-world, got %s", rbInst.ConfigJSON)
	}
	if !strings.Contains(rbInst.LastDiagnosisJSON, "OOM_KILLED") {
		t.Fatalf("expected OOM_KILLED diagnosis, got %s", rbInst.LastDiagnosisJSON)
	}
	rawWorld, err := os.ReadFile(worldFile)
	if err != nil || string(rawWorld) != "GOOD_WORLD_DATA" {
		t.Fatalf("expected world file restored, got %q err=%v", string(rawWorld), err)
	}

	events := env.notifier.list()
	if len(events) != 1 || events[0].Type != "rollback_alert" || events[0].Severity != core.SeverityCritical || events[0].Diagnosis == nil {
		t.Fatalf("expected 1 critical rollback_alert notification with diagnosis, got %+v", events)
	}

	// 2. Second consecutive crash MUST hit max-1-retry cap and stop at StatusCrashed without looping.
	crashedInst, err := env.svc.UpdateInstanceConfig(env.ctx, actor, inst.ID, map[string]string{
		"SIM_SERVER_NAME":    "bad-world-2",
		"SIM_CRASH_ON_START": "true",
	}, nil)
	if err == nil {
		t.Fatalf("expected error on second consecutive crash")
	}
	if crashedInst.Status != core.StatusCrashed {
		t.Fatalf("expected StatusCrashed after max rollback cap, got %s", crashedInst.Status)
	}
	if crashedInst.RollbackAttempts != 1 {
		t.Fatalf("expected RollbackAttempts to remain capped at 1, got %d", crashedInst.RollbackAttempts)
	}

	// 3. Explicit manual healthy start resets RollbackAttempts to 0.
	// Fix config manually in store or via compose before normal StartInstance.
	crashedInst.ConfigJSON = `{"SIM_SERVER_NAME":"healthy-world","SIM_CRASH_ON_START":"false"}`
	if err := env.store.UpdateInstance(env.ctx, crashedInst); err != nil {
		t.Fatalf("update crashed config: %v", err)
	}
	ports, _ := env.store.ListInstancePorts(env.ctx, crashedInst.ID)
	composeYAML, err := env.catalog.RenderCompose(crashedInst.GameID, core.ComposeRenderParams{
		Instance: *crashedInst,
		Ports:    ports,
		Config:   map[string]string{"SIM_SERVER_NAME": "healthy-world", "SIM_CRASH_ON_START": "false"},
		PUID:     1000,
		PGID:     1000,
	})
	if err != nil {
		t.Fatalf("render compose: %v", err)
	}
	_, _ = env.docker.Deploy(env.ctx, core.DeployRequest{
		InstanceID:  crashedInst.ID,
		WorkDir:     filepath.Dir(crashedInst.DataDir),
		ComposeYAML: composeYAML,
	})
	startRes, err := env.svc.StartInstance(env.ctx, actor, crashedInst.ID)
	if err != nil {
		t.Fatalf("manual recovery start: %v", err)
	}
	if startRes.Instance.RollbackAttempts != 0 {
		t.Fatalf("expected explicit healthy start to reset RollbackAttempts to 0, got %d", startRes.Instance.RollbackAttempts)
	}
}

func TestUploadModAndImportWorld_ValidationAndRollback(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-mod",
		GameID:           "minecraft",
		Config:           map[string]string{"EULA": "TRUE"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc: %v", err)
	}

	// UploadMod valid file
	if _, err := env.svc.UploadMod(env.ctx, actor, mc.ID, "fabric-api.jar", strings.NewReader("JARBYTES")); err != nil {
		t.Fatalf("upload mod: %v", err)
	}
	modPath := filepath.Join(mc.DataDir, "mods", "fabric-api.jar")
	if _, err := os.Stat(modPath); err != nil {
		t.Fatalf("expected uploaded mod at %s: %v", modPath, err)
	}

	// UploadMod rollback removes newly uploaded bad mod when container crashes on restart!
	env.docker.onStart = func(_ string, c *fakeContainer) error {
		if _, err := os.Stat(filepath.Join(mc.DataDir, "mods", "crash-mod.jar")); err == nil {
			c.info.State = "exited"
			c.info.ExitCode = 1
			c.info.Health = "unhealthy"
			c.logs = append(c.logs, "UnsupportedClassVersionError: bad java version")
			return nil
		}
		c.info.State = "running"
		c.info.ExitCode = 0
		c.info.Health = "healthy"
		return nil
	}
	rbModInst, err := env.svc.UploadMod(env.ctx, actor, mc.ID, "crash-mod.jar", strings.NewReader("BADJAR"))
	if err == nil {
		t.Fatalf("expected UploadMod to trigger rollback on startup crash")
	}
	if rbModInst.Status != core.StatusRunning || rbModInst.RollbackAttempts != 1 {
		t.Fatalf("expected rolled back running state, got status=%s attempts=%d", rbModInst.Status, rbModInst.RollbackAttempts)
	}
	if _, err := os.Stat(filepath.Join(mc.DataDir, "mods", "crash-mod.jar")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected crash-mod.jar to be removed on rollback, got err=%v", err)
	}
	if _, err := os.Stat(modPath); err != nil {
		t.Fatalf("expected prior fabric-api.jar preserved after rollback, got %v", err)
	}
	env.docker.onStart = nil

	// Reset rollback attempts via StartInstance
	_, err = env.svc.StartInstance(env.ctx, actor, mc.ID)
	if err != nil {
		t.Fatalf("reset start: %v", err)
	}

	// ImportWorld rejects zip-slip archive
	zipSlipBuf := buildZipBytes(t, map[string]string{
		"../../etc/passwd": "nope",
		"level.dat":        "ok",
	})
	if _, _, err := env.svc.ImportWorld(env.ctx, actor, mc.ID, "evil.zip", bytes.NewReader(zipSlipBuf)); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected zip-slip archive rejection, got %v", err)
	}

	// ImportWorld rejects archive missing level.dat
	missingLevelZip := buildZipBytes(t, map[string]string{
		"readme.txt": "hello",
	})
	if _, valRes, err := env.svc.ImportWorld(env.ctx, actor, mc.ID, "invalid.zip", bytes.NewReader(missingLevelZip)); !errors.Is(err, core.ErrInvalidInput) || valRes == nil || valRes.Valid {
		t.Fatalf("expected invalid world archive rejection, got valRes=%+v err=%v", valRes, err)
	}

	// Seed a stale file in world/ to verify ImportWorld cleans targetDir before extracting.
	stalePath := filepath.Join(mc.DataDir, "world", "stale_old_chunk.dat")
	if err := os.MkdirAll(filepath.Dir(stalePath), 0o755); err != nil {
		t.Fatalf("mkdir stale world dir: %v", err)
	}
	if err := os.WriteFile(stalePath, []byte("STALE"), 0o644); err != nil {
		t.Fatalf("write stale file: %v", err)
	}

	// ImportWorld accepts valid .tar.gz with single wrapper folder, strips double-nesting, cleans stale files, and sets LEVEL=world.
	validTarGz := buildTarGzBytes(t, map[string]string{
		"my-realm/level.dat": "LEVEL_DATA",
	})
	importedInst, valRes, err := env.svc.ImportWorld(env.ctx, actor, mc.ID, "world.tar.gz", bytes.NewReader(validTarGz))
	if err != nil {
		t.Fatalf("import valid tar.gz world: %v", err)
	}
	if !valRes.Valid || valRes.DetectedWorld != "my-realm" {
		t.Fatalf("expected detected world my-realm, got %+v", valRes)
	}
	if !strings.Contains(importedInst.ConfigJSON, `"LEVEL":"world"`) {
		t.Fatalf("expected LEVEL config updated to world, got %s", importedInst.ConfigJSON)
	}
	if _, err := os.Stat(filepath.Join(mc.DataDir, "world", "level.dat")); err != nil {
		t.Fatalf("expected un-nested level.dat at world/level.dat: %v", err)
	}
	if _, err := os.Stat(stalePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale file to be removed before extracting imported world, got err=%v", err)
	}

	// ImportWorld accepts valid .tar.zst via BackupDest.Restore delegation
	zstSrcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(zstSrcDir, "level.dat"), []byte("ZST_LEVEL"), 0o644); err != nil {
		t.Fatalf("write zst level.dat: %v", err)
	}
	zstArt, err := env.backupDest.Save(env.ctx, core.BackupSaveRequest{
		HostID:     "local",
		InstanceID: "zst-stage",
		Kind:       core.BackupKindManual,
		SourceDir:  zstSrcDir,
	})
	if err != nil {
		t.Fatalf("create .tar.zst fixture: %v", err)
	}
	zstFile, err := os.Open(zstArt.Path)
	if err != nil {
		t.Fatalf("open .tar.zst fixture: %v", err)
	}
	defer zstFile.Close()
	if _, valZst, err := env.svc.ImportWorld(env.ctx, actor, mc.ID, "world.tar.zst", zstFile); err != nil || !valZst.Valid {
		t.Fatalf("import valid .tar.zst world: val=%+v err=%v", valZst, err)
	}
}

func TestWatchers_IdleAutoStop_UpdateApplyWhenEmpty_DiskWarning(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorCLI, ID: "admin"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "idle-srv",
		GameID:           "dummy",
		IdleTimeoutMin:   5,
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy+start: %v", err)
	}

	// Players online -> idle timer must not stop instance.
	env.query.set(inst.ID, 1)

	// Deploy upd-srv before checking updates so CurrentVersion="100" is persisted cleanly.
	updInst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "upd-srv",
		GameID:           "dummy",
		PortOverrides:    map[string]int{"rest": 18215},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy upd-srv: %v", err)
	}
	updInst.CurrentVersion = "100"
	updInst.ApplyUpdateWhenEmpty = true
	if err := env.store.UpdateInstance(env.ctx, updInst); err != nil {
		t.Fatalf("enable apply_update_when_empty: %v", err)
	}
	env.query.set(updInst.ID, 1)

	watchCtx, cancel := context.WithCancel(env.ctx)
	defer cancel()
	env.svc.StartWatchers(watchCtx)

	// Advance clock while player online -> should stay running.
	time.Sleep(40 * time.Millisecond)
	env.nowMu.Lock()
	env.nowTime = env.nowTime.Add(10 * time.Minute)
	env.nowMu.Unlock()
	time.Sleep(40 * time.Millisecond)
	fresh, _ := env.store.GetInstance(env.ctx, inst.ID)
	if fresh.Status != core.StatusRunning {
		t.Fatalf("expected server with online player to remain running, got %s", fresh.Status)
	}

	// Player leaves -> idleSince recorded, then advance clock past 5 minutes -> stops!
	env.query.set(inst.ID, 0)
	time.Sleep(40 * time.Millisecond) // allow idleSince to be recorded at current nowTime
	env.nowMu.Lock()
	env.nowTime = env.nowTime.Add(6 * time.Minute)
	env.nowMu.Unlock()

	waitUntil(t, 2*time.Second, func() bool {
		cur, err := env.store.GetInstance(env.ctx, inst.ID)
		return err == nil && cur.Status == core.StatusStopped
	}, "idle auto-stop watcher did not stop idle instance")

	// Trigger update availability while 1 player is online on upd-srv -> update waits until 0 players!
	env.updates.mu.Lock()
	env.updates.updates[updInst.ID] = &core.UpdateStatus{
		CurrentVersion:  "100",
		LatestVersion:   "200",
		UpdateAvailable: true,
		CheckedAt:       time.Now().UTC(),
	}
	env.updates.mu.Unlock()

	waitUntil(t, 2*time.Second, func() bool {
		cur, err := env.store.GetInstance(env.ctx, updInst.ID)
		return err == nil && cur.UpdateAvailable && cur.AvailableVersion == "200"
	}, "update checker did not mark UpdateAvailable")

	// Still 1 player online -> CurrentVersion must remain 100.
	time.Sleep(50 * time.Millisecond)
	curUpd, _ := env.store.GetInstance(env.ctx, updInst.ID)
	if curUpd.CurrentVersion != "100" {
		t.Fatalf("expected update not applied while players online, got version %q", curUpd.CurrentVersion)
	}

	// Player leaves -> update applied automatically!
	env.query.set(updInst.ID, 0)
	waitUntil(t, 2*time.Second, func() bool {
		cur, err := env.store.GetInstance(env.ctx, updInst.ID)
		return err == nil && !cur.UpdateAvailable && cur.CurrentVersion == "200"
	}, "apply_update_when_empty did not apply update when 0 players online")

	// Disk headroom >= 85% triggers disk_warning notification.
	env.diskMu.Lock()
	env.diskTotal = 1000
	env.diskFree = 100 // 90% used >= 85%
	env.diskMu.Unlock()
	waitUntil(t, 2*time.Second, func() bool {
		for _, ev := range env.notifier.list() {
			if ev.Type == "disk_warning" && ev.Severity == core.SeverityWarning {
				return true
			}
		}
		return false
	}, "disk headroom watcher did not emit disk_warning at 90% usage")
}

func TestReconcileAutoStart_And_AdditionalServiceMethods(t *testing.T) {
	// 8192 MB -> 6656 MB usable. First auto-start uses 4096 MB; second wants 4096 MB (exceeds remaining 2560 MB -> skipped);
	// third wants 1024 MB (fits -> started!).
	env := setupTestEnv(t, 8192)
	actor := core.Actor{Type: core.ActorCLI, ID: "admin"}

	i1, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "auto-1",
		GameID:           "dummy",
		AutoStart:        true,
		RAMReservationMB: 4096,
		PortOverrides:    map[string]int{"rest": 18221},
	})
	if err != nil {
		t.Fatalf("deploy auto-1: %v", err)
	}
	i2, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "auto-2",
		GameID:           "dummy",
		AutoStart:        true,
		RAMReservationMB: 4096,
		PortOverrides:    map[string]int{"rest": 18222},
	})
	if err != nil {
		t.Fatalf("deploy auto-2: %v", err)
	}
	i3, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "auto-3",
		GameID:           "dummy",
		AutoStart:        true,
		RAMReservationMB: 1024,
		PortOverrides:    map[string]int{"rest": 18223},
	})
	if err != nil {
		t.Fatalf("deploy auto-3: %v", err)
	}

	env.query.set(i1.ID, 1) // block eviction of auto-1 so auto-2 must be skipped
	if err := env.svc.ReconcileAutoStart(env.ctx); err != nil {
		t.Fatalf("reconcile auto start: %v", err)
	}

	s1, _ := env.store.GetInstance(env.ctx, i1.ID)
	s2, _ := env.store.GetInstance(env.ctx, i2.ID)
	s3, _ := env.store.GetInstance(env.ctx, i3.ID)
	if s1.Status != core.StatusRunning || s2.Status != core.StatusStopped || s3.Status != core.StatusRunning {
		t.Fatalf("unexpected auto-start states: s1=%s s2=%s s3=%s", s1.Status, s2.Status, s3.Status)
	}

	// ReplaceNotifier idempotency
	n1 := &fakeNotifier{name: "discord"}
	n2 := &fakeNotifier{name: "discord"}
	env.svc.ReplaceNotifier(n1)
	env.svc.ReplaceNotifier(n2)
	_ = env.svc.Notify(env.ctx, core.NotificationEvent{Type: "test", Severity: core.SeverityInfo, Title: "hi"})
	if len(n1.list()) != 0 || len(n2.list()) != 1 {
		t.Fatalf("expected ReplaceNotifier to replace in-place without duplicates: n1=%d n2=%d", len(n1.list()), len(n2.list()))
	}

	// ProfileHost, RunDoctor, ProvisionHost, SetSetting/GetSetting/ListSettings
	prof, rec, err := env.svc.ProfileHost(env.ctx, actor, "local")
	if err != nil || prof == nil || rec == nil {
		t.Fatalf("profile host: prof=%v rec=%v err=%v", prof, rec, err)
	}
	rep, err := env.svc.RunDoctor(env.ctx, actor, "local")
	if err != nil || len(rep.Checks) == 0 {
		t.Fatalf("run doctor: %v", err)
	}
	prov, err := env.svc.ProvisionHost(env.ctx, actor, core.ProvisionRequest{HostID: "local", Playbook: "site.yml"}, io.Discard)
	if err != nil || !prov.Succeeded {
		t.Fatalf("provision host: %v", err)
	}
	if err := env.svc.SetSetting(env.ctx, actor, core.Setting{Key: "auth.admin_password_hash", Value: "secret-hash", Encrypted: true}); err != nil {
		t.Fatalf("set setting: %v", err)
	}
	gotSet, err := env.svc.GetSetting(env.ctx, "auth.admin_password_hash")
	if err != nil || gotSet.Value != "secret-hash" {
		t.Fatalf("get setting: %v", err)
	}
	settings, err := env.svc.ListSettings(env.ctx)
	if err != nil || len(settings) != 1 {
		t.Fatalf("list settings: %v", err)
	}

	// Verify secret redacted in audit_log!
	audits, _ := env.svc.ListAudit(env.ctx, 50)
	for _, a := range audits {
		if a.Action == "setting.set" && strings.Contains(a.DetailsJSON, "secret-hash") {
			t.Fatalf("secret setting leaked in audit log: %s", a.DetailsJSON)
		}
	}

	// ExecRCON, BackupInstance/OpenBackup/RestoreBackup/DeleteBackup, RestartInstance, DeleteInstance
	if _, err := env.svc.ExecRCON(env.ctx, actor, i1.ID, []string{"list"}); err != nil {
		t.Fatalf("exec rcon: %v", err)
	}
	bkp, err := env.svc.BackupInstance(env.ctx, actor, i1.ID, core.BackupKindManual, "manual-test")
	if err != nil {
		t.Fatalf("backup instance: %v", err)
	}
	_, rc, err := env.svc.OpenBackup(env.ctx, bkp.ID)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	_ = rc.Close()
	if err := env.svc.RestoreBackup(env.ctx, actor, bkp.ID); err != nil {
		t.Fatalf("restore backup: %v", err)
	}
	if err := env.svc.DeleteBackup(env.ctx, actor, bkp.ID); err != nil {
		t.Fatalf("delete backup: %v", err)
	}
	if err := env.svc.RestartInstance(env.ctx, actor, i3.ID); err != nil {
		t.Fatalf("restart instance: %v", err)
	}
	if err := env.svc.DeleteInstance(env.ctx, actor, i3.ID, true); err != nil {
		t.Fatalf("delete instance: %v", err)
	}

	// Dragonwilds log-tailing & manual player override
	dw, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "dw-logs",
		GameID: "dragonwilds",
		Config: map[string]string{"OWNER_ID": "76561198000000000"},
	})
	if err != nil {
		t.Fatalf("deploy dragonwilds: %v", err)
	}
	env.docker.mu.Lock()
	env.docker.containers[dw.ID].logs = []string{"LogNet: Join succeeded: Alice"}
	env.docker.mu.Unlock()
	if _, err := env.svc.StartInstance(env.ctx, actor, dw.ID); err != nil {
		t.Fatalf("start dragonwilds: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		env.ingestor.mu.Lock()
		defer env.ingestor.mu.Unlock()
		return len(env.ingestor.lines[dw.ID]) > 0
	}, "expected log tailer to forward dragonwilds logs to LogIngestor")

	if err := env.svc.SetManualPlayerCount(env.ctx, actor, dw.ID, 4); err != nil {
		t.Fatalf("set manual player count: %v", err)
	}
	if err := env.svc.ClearManualPlayerCount(env.ctx, actor, dw.ID); err != nil {
		t.Fatalf("clear manual player count: %v", err)
	}

	// Check audit completeness for all major actions
	allAudits, _ := env.svc.ListAudit(env.ctx, 100)
	var seenActions = map[string]bool{}
	for _, a := range allAudits {
		seenActions[a.Action] = true
		var raw json.RawMessage
		if a.DetailsJSON != "" && !json.Valid([]byte(a.DetailsJSON)) {
			t.Fatalf("invalid details json in audit %d: %s", a.ID, a.DetailsJSON)
		}
		_ = raw
	}
	for _, expected := range []string{
		"host.register", "host.profile", "host.doctor", "host.provision", "setting.set",
		"instance.deploy", "instance.start", "instance.restart", "instance.delete",
		"instance.exec", "backup.create", "backup.restore", "backup.delete",
		"instance.player_override", "instance.player_override_clear",
	} {
		if !seenActions[expected] {
			t.Fatalf("missing expected audit action %q in %v", expected, seenActions)
		}
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

func buildZipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func buildTarGzBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestUpdateInstance_PullFailureDoesNotLeaveStaleUpdatingState(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "pull-fail",
		GameID:           "dummy",
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy+start: %v", err)
	}

	env.docker.mu.Lock()
	env.docker.pullErr = errors.New("registry timeout")
	env.docker.mu.Unlock()

	_, err = env.svc.UpdateInstance(env.ctx, actor, inst.ID)
	if err == nil {
		t.Fatal("expected UpdateInstance to fail when PullImage fails")
	}

	got, getErr := env.store.GetInstance(env.ctx, inst.ID)
	if getErr != nil {
		t.Fatalf("GetInstance: %v", getErr)
	}
	info, _ := env.docker.Inspect(env.ctx, inst.ID)
	if got.Status == core.StatusUpdating {
		t.Fatalf("instance stuck in StatusUpdating after PullImage failure (container state=%v)", info.State)
	}
	if got.Status == core.StatusRunning && info.State != "running" {
		t.Fatalf("DB reports running while container state is %q", info.State)
	}
}

func TestImportWorld_RejectsWritingThroughPreexistingSymlink(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-sym",
		GameID:           "minecraft",
		Config:           map[string]string{"EULA": "TRUE"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc: %v", err)
	}

	victimPath := filepath.Join(env.tmpDir, "outside_victim.txt")
	if err := os.WriteFile(victimPath, []byte("DO_NOT_OVERWRITE"), 0o644); err != nil {
		t.Fatalf("write victim: %v", err)
	}

	worldDir := filepath.Join(mc.DataDir, "world")
	if err := os.MkdirAll(worldDir, 0o755); err != nil {
		t.Fatalf("mkdir worldDir: %v", err)
	}
	if err := os.Symlink(victimPath, filepath.Join(worldDir, "level.dat")); err != nil {
		t.Fatalf("symlink level.dat: %v", err)
	}

	zipData := buildZipBytes(t, map[string]string{
		"level.dat": "PWNED_CONTENT",
	})
	_, _, err = env.svc.ImportWorld(env.ctx, actor, mc.ID, "world.zip", bytes.NewReader(zipData))
	if err == nil {
		t.Fatalf("expected ImportWorld to reject writing through pre-existing symlink")
	}

	after, readErr := os.ReadFile(victimPath)
	if readErr != nil {
		t.Fatalf("read victim: %v", readErr)
	}
	if string(after) != "DO_NOT_OVERWRITE" {
		t.Fatalf("ImportWorld overwrote symlink target outside DataDir: got %q", string(after))
	}
}

func TestDeployInstance_ConcurrentAutoPortAllocation(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
				HostID:        "local",
				Slug:          filepath.Base(t.Name()) + "-" + string(rune('a'+idx)),
				GameID:        "minecraft",
				Config:        map[string]string{"EULA": "TRUE"},
				PortOverrides: map[string]int{"game": 0, "rcon": 0},
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent DeployInstance with auto port allocation failed: %v", err)
		}
	}
}

func TestAutoRollback_RollbackItselfCrashesDoesNotLoop(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "rb-fail-self",
		GameID:           "dummy",
		Config:           map[string]string{"SIM_SERVER_NAME": "good", "SIM_CRASH_ON_START": "false"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy+start: %v", err)
	}

	// Force every Start after Stop to crash (so both the new config and the rollback crash).
	env.docker.onStart = func(_ string, c *fakeContainer) error {
		c.info.State = "exited"
		c.info.ExitCode = 1
		c.info.Health = "unhealthy"
		c.logs = append(c.logs, "fatal error during startup")
		return nil
	}

	rbInst, err := env.svc.UpdateInstanceConfig(env.ctx, actor, inst.ID, map[string]string{
		"SIM_SERVER_NAME":    "bad",
		"SIM_CRASH_ON_START": "false",
	}, nil)
	if err == nil {
		t.Fatal("expected error when both update and rollback crash")
	}
	if rbInst.Status != core.StatusCrashed {
		t.Fatalf("expected StatusCrashed when rollback itself crashes, got %s", rbInst.Status)
	}
	if rbInst.RollbackAttempts != 1 {
		t.Fatalf("expected RollbackAttempts == 1, got %d", rbInst.RollbackAttempts)
	}
	if rbInst.DesiredState != "stopped" {
		t.Fatalf("expected DesiredState == stopped, got %q", rbInst.DesiredState)
	}
}

func TestReconcileAutoStart_ClearsStaleRunningStatusBeforeBootRAMCheck(t *testing.T) {
	// 8192 MB host -> 6656 MB usable RAM.
	env := setupTestEnv(t, 8192)
	actor := core.Actor{Type: core.ActorCLI, ID: "admin"}

	// Instance A: auto_start=false, 4096 MB, stale StatusRunning in DB while container is exited.
	staleA, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "stale-a",
		GameID:           "dummy",
		AutoStart:        false,
		RAMReservationMB: 4096,
		PortOverrides:    map[string]int{"rest": 18241},
	})
	if err != nil {
		t.Fatalf("deploy stale-a: %v", err)
	}
	staleA.Status = core.StatusRunning
	staleA.DesiredState = "running"
	if err := env.store.UpdateInstance(env.ctx, staleA); err != nil {
		t.Fatalf("mark stale-a running in DB: %v", err)
	}

	// Instance B: auto_start=true, 4096 MB, also stale StatusRunning in DB while container is exited.
	autoB, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "auto-b",
		GameID:           "dummy",
		AutoStart:        true,
		RAMReservationMB: 4096,
		PortOverrides:    map[string]int{"rest": 18242},
	})
	if err != nil {
		t.Fatalf("deploy auto-b: %v", err)
	}
	autoB.Status = core.StatusRunning
	autoB.DesiredState = "running"
	if err := env.store.UpdateInstance(env.ctx, autoB); err != nil {
		t.Fatalf("mark auto-b running in DB: %v", err)
	}

	// Simulate post-reboot container states (both exited).
	env.docker.mu.Lock()
	env.docker.containers[staleA.ID].info.State = "exited"
	env.docker.containers[autoB.ID].info.State = "exited"
	env.docker.mu.Unlock()

	if err := env.svc.ReconcileAutoStart(env.ctx); err != nil {
		t.Fatalf("reconcile auto start: %v", err)
	}

	gotA, _ := env.store.GetInstance(env.ctx, staleA.ID)
	gotB, _ := env.store.GetInstance(env.ctx, autoB.ID)
	if gotA.Status != core.StatusStopped {
		t.Fatalf("expected stale-a reset to stopped, got %s", gotA.Status)
	}
	if gotB.Status != core.StatusRunning {
		t.Fatalf("expected auto-b started cleanly to running, got %s", gotB.Status)
	}
}

func TestDeployAndUpdateInstance_DiskHeadroomCheck(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	if err := env.svc.SetSetting(env.ctx, actor, core.Setting{
		Key:   "disk.min_free_percent",
		Value: "15",
	}); err != nil {
		t.Fatalf("set disk.min_free_percent: %v", err)
	}

	// 12% free < 15% threshold -> DeployInstance must fail with ErrInsufficientDisk.
	env.diskMu.Lock()
	env.diskTotal = 1000
	env.diskFree = 120
	env.diskMu.Unlock()

	_, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "disk-fail-deploy",
		GameID: "dummy",
	})
	if !errors.Is(err, core.ErrInsufficientDisk) {
		t.Fatalf("expected ErrInsufficientDisk on DeployInstance, got %v", err)
	}

	// Restore headroom to 50% -> DeployInstance succeeds.
	env.diskMu.Lock()
	env.diskFree = 500
	env.diskMu.Unlock()

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "disk-fail-update",
		GameID:           "dummy",
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy with healthy disk: %v", err)
	}

	// Drop headroom to 10% (< 15%) -> UpdateInstance must fail with ErrInsufficientDisk without stopping server.
	env.diskMu.Lock()
	env.diskFree = 100
	env.diskMu.Unlock()

	_, err = env.svc.UpdateInstance(env.ctx, actor, inst.ID)
	if !errors.Is(err, core.ErrInsufficientDisk) {
		t.Fatalf("expected ErrInsufficientDisk on UpdateInstance, got %v", err)
	}
	got, _ := env.store.GetInstance(env.ctx, inst.ID)
	if got.Status != core.StatusRunning {
		t.Fatalf("expected server to remain running when UpdateInstance fails disk pre-check, got %s", got.Status)
	}
}

func TestQueryInstancePlayers_ManifestDefaultsAndCurrentVersion(t *testing.T) {
	env := setupTestEnv(t, 32768)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	// 1. Minecraft with explicit VERSION and default RCON_PASSWORD.
	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-def",
		GameID:           "minecraft",
		Config:           map[string]string{"EULA": "TRUE", "VERSION": "1.21.3"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc: %v", err)
	}
	if mc.CurrentVersion != "1.21.3" {
		t.Fatalf("expected CurrentVersion=1.21.3 at deploy time, got %q", mc.CurrentVersion)
	}

	// 2. Palworld with empty config -> falls back to manifest ADMIN_PASSWORD & MAX_PLAYERS defaults.
	pal, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "pal-def",
		GameID:           "palworld",
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy palworld: %v", err)
	}

	// 3. Dragonwilds with OWNER_ID only -> populates meta["max_players"] from manifest default.
	dw, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "dw-def",
		GameID:           "dragonwilds",
		Config:           map[string]string{"OWNER_ID": "eos-owner-1"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy dragonwilds: %v", err)
	}

	env.query.mu.Lock()
	env.query.targets = nil
	env.query.mu.Unlock()

	if _, _, _, _, err := env.svc.GetInstanceStatus(env.ctx, mc.ID); err != nil {
		t.Fatalf("status mc: %v", err)
	}
	if _, _, _, _, err := env.svc.GetInstanceStatus(env.ctx, pal.ID); err != nil {
		t.Fatalf("status pal: %v", err)
	}
	if _, _, _, _, err := env.svc.GetInstanceStatus(env.ctx, dw.ID); err != nil {
		t.Fatalf("status dw: %v", err)
	}

	env.query.mu.Lock()
	targets := append([]core.QueryTarget(nil), env.query.targets...)
	env.query.mu.Unlock()
	if len(targets) != 3 {
		t.Fatalf("expected 3 query targets, got %d", len(targets))
	}
	if targets[0].Password != "realmkeep-rcon" || targets[0].Meta["rcon_password"] != "realmkeep-rcon" {
		t.Fatalf("expected minecraft default RCON_PASSWORD, got %+v", targets[0])
	}
	if targets[1].Password != "realmkeep-admin" || targets[1].Meta["max_players"] != "16" {
		t.Fatalf("expected palworld default ADMIN_PASSWORD and max_players=16, got %+v", targets[1])
	}
	if targets[2].Meta["max_players"] != "8" {
		t.Fatalf("expected dragonwilds default max_players=8, got %+v", targets[2])
	}

	// Verify CheckUpdates falls back to config VERSION if inst.CurrentVersion is empty.
	mc.CurrentVersion = ""
	if err := env.store.UpdateInstance(env.ctx, mc); err != nil {
		t.Fatalf("clear CurrentVersion: %v", err)
	}
	env.updates.mu.Lock()
	env.updates.targets = nil
	env.updates.mu.Unlock()

	if _, err := env.svc.CheckUpdates(env.ctx, "local"); err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	foundMCVersion := false
	env.updates.mu.Lock()
	for _, ut := range env.updates.targets {
		if ut.InstanceID == mc.ID && ut.CurrentVersion == "1.21.3" {
			foundMCVersion = true
		}
	}
	env.updates.mu.Unlock()
	if !foundMCVersion {
		t.Fatalf("expected CheckUpdates to pass config VERSION 1.21.3 when CurrentVersion is empty")
	}
}

func TestImportWorld_PalworldAndDragonwildsUnnestingAndGameUserSettings(t *testing.T) {
	env := setupTestEnv(t, 32768)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	// Palworld import with single wrapper dir ABCDEF1234/Level.sav.
	pal, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "pal-imp",
		GameID:           "palworld",
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy palworld: %v", err)
	}
	palZip := buildZipBytes(t, map[string]string{
		"ABCDEF1234/Level.sav":              "PAL-LEVEL",
		"ABCDEF1234/Players/00000001.sav":   "PAL-PLAYER",
	})
	updatedPal, valPal, err := env.svc.ImportWorld(env.ctx, actor, pal.ID, "palworld.zip", bytes.NewReader(palZip))
	if err != nil || !valPal.Valid {
		t.Fatalf("import palworld world: val=%+v err=%v", valPal, err)
	}
	if !strings.Contains(updatedPal.ConfigJSON, `"DEDICATED_SERVER_NAME":"ImportedWorld"`) {
		t.Fatalf("expected DEDICATED_SERVER_NAME=ImportedWorld, got %s", updatedPal.ConfigJSON)
	}
	levelSavPath := filepath.Join(pal.DataDir, "Pal", "Saved", "SaveGames", "0", "ImportedWorld", "Level.sav")
	if raw, err := os.ReadFile(levelSavPath); err != nil || string(raw) != "PAL-LEVEL" {
		t.Fatalf("expected un-nested Palworld Level.sav at %s, got %q err=%v", levelSavPath, string(raw), err)
	}
	iniPath := filepath.Join(pal.DataDir, "Pal", "Saved", "Config", "LinuxServer", "GameUserSettings.ini")
	iniRaw, err := os.ReadFile(iniPath)
	if err != nil {
		t.Fatalf("read GameUserSettings.ini: %v", err)
	}
	if !strings.Contains(string(iniRaw), "DedicatedServerName=ImportedWorld") {
		t.Fatalf("expected DedicatedServerName=ImportedWorld in GameUserSettings.ini, got:\n%s", string(iniRaw))
	}

	// Verify existing GameUserSettings.ini updates DedicatedServerName in-place without losing other settings.
	if err := os.WriteFile(iniPath, []byte("[/Script/Pal.PalGameLocalSettings]\nDedicatedServerName=OLD_SAVE_ID\nAudioVolume=0.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.svc.ImportWorld(env.ctx, actor, pal.ID, "palworld2.zip", bytes.NewReader(palZip)); err != nil {
		t.Fatalf("re-import palworld world: %v", err)
	}
	iniRaw2, _ := os.ReadFile(iniPath)
	if !strings.Contains(string(iniRaw2), "DedicatedServerName=ImportedWorld") || !strings.Contains(string(iniRaw2), "AudioVolume=0.5") || strings.Contains(string(iniRaw2), "OLD_SAVE_ID") {
		t.Fatalf("unexpected updated GameUserSettings.ini:\n%s", string(iniRaw2))
	}

	// Dragonwilds import with wrapper dir SaveGames/MyWorld.sav.
	dw, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "dw-imp",
		GameID:           "dragonwilds",
		Config:           map[string]string{"OWNER_ID": "eos-owner-2"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy dragonwilds: %v", err)
	}
	dwZip := buildZipBytes(t, map[string]string{
		"SaveGames/MyWorld.sav": "DW-WORLD-SAVE",
	})
	updatedDW, valDW, err := env.svc.ImportWorld(env.ctx, actor, dw.ID, "dw.zip", bytes.NewReader(dwZip))
	if err != nil || !valDW.Valid {
		t.Fatalf("import dragonwilds world: val=%+v err=%v", valDW, err)
	}
	if !strings.Contains(updatedDW.ConfigJSON, `"DefaultWorldName":"MyWorld"`) {
		t.Fatalf("expected DefaultWorldName=MyWorld, got %s", updatedDW.ConfigJSON)
	}
	dwSavPath := filepath.Join(dw.DataDir, "RSDragonwilds", "Saved", "SaveGames", "MyWorld.sav")
	if raw, err := os.ReadFile(dwSavPath); err != nil || string(raw) != "DW-WORLD-SAVE" {
		t.Fatalf("expected un-nested Dragonwilds save at %s, got %q err=%v", dwSavPath, string(raw), err)
	}
}

type hookOrderBackupDest struct {
	core.BackupDestination
	onSave func(req core.BackupSaveRequest) error
}

func (h *hookOrderBackupDest) Save(ctx context.Context, req core.BackupSaveRequest) (*core.BackupArtifact, error) {
	if h.onSave != nil {
		if err := h.onSave(req); err != nil {
			return nil, err
		}
	}
	return h.BackupDestination.Save(ctx, req)
}

func TestBackupQuiescencePostHooksDeferredAndTrackerReset(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	var backupStateAtSave string
	var failSave bool
	wrappedDest := &hookOrderBackupDest{
		BackupDestination: env.backupDest,
		onSave: func(req core.BackupSaveRequest) error {
			if info, err := env.docker.Inspect(env.ctx, req.InstanceID); err == nil {
				backupStateAtSave = info.State
			}
			if failSave {
				return errors.New("simulated backup disk error")
			}
			return nil
		},
	}

	// Build a service wired with wrappedDest to observe exact ordering.
	svc, err := core.NewService(core.Dependencies{
		Store:          env.store,
		Docker:         env.docker,
		Query:          env.query,
		BackupDest:     wrappedDest,
		Catalog:        env.catalog,
		LogIngestor:    env.ingestor,
		PlayerOverride: env.override,
		DiskFreeFunc:   func(_ string) (uint64, uint64, error) { return 100 << 30, 80 << 30, nil },
		ChownFunc:      func(_ string, _, _ int) error { return nil },
		StartupTimeout: 500 * time.Millisecond,
		HealthPollEvery: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	mc, _, err := svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-hooks",
		GameID:           "minecraft",
		Config:           map[string]string{"EULA": "TRUE"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc: %v", err)
	}

	// 1. Live BackupInstance failure MUST still run post_backup_hooks (save-on) via defer!
	failSave = true
	env.docker.mu.Lock()
	env.docker.execCmds = nil
	env.docker.mu.Unlock()
	if _, err := svc.BackupInstance(env.ctx, actor, mc.ID, core.BackupKindManual, "fail-test"); err == nil {
		t.Fatal("expected BackupInstance to fail on simulated backup error")
	}
	failSave = false
	env.docker.mu.Lock()
	execs := append([][]string(nil), env.docker.execCmds...)
	env.docker.mu.Unlock()
	sawSaveOff, sawSaveOn := false, false
	for _, cmd := range execs {
		joined := strings.Join(cmd, " ")
		if strings.Contains(joined, "save-off") {
			sawSaveOff = true
		}
		if strings.Contains(joined, "save-on") {
			sawSaveOn = true
		}
	}
	if !sawSaveOff || !sawSaveOn {
		t.Fatalf("expected both save-off and deferred save-on on backup error, got execs=%v", execs)
	}

	// 2. StopInstance must run docker.Stop BEFORE taking the pre-stop backup (state == "exited").
	backupStateAtSave = ""
	if err := svc.StopInstance(env.ctx, actor, mc.ID, true); err != nil {
		t.Fatalf("StopInstance: %v", err)
	}
	if backupStateAtSave != "exited" {
		t.Fatalf("expected pre-stop backup to run AFTER docker.Stop (state=exited), got state=%q", backupStateAtSave)
	}

	// 3. Dragonwilds log tailer passes non-zero Since and Stop/Restart reset the tracker.
	dw, _, err := svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "dw-reset",
		GameID:           "dragonwilds",
		Config:           map[string]string{"OWNER_ID": "eos-reset-1"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy dw: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		env.docker.mu.Lock()
		defer env.docker.mu.Unlock()
		for _, opt := range env.docker.logOpts {
			if opt.Follow && !opt.Since.IsZero() {
				return true
			}
		}
		return false
	}, "expected maybeStartLogTailer to pass Follow=true and non-zero Since to docker.Logs")

	env.ingestor.mu.Lock()
	env.ingestor.resets = nil
	env.ingestor.mu.Unlock()

	if err := svc.RestartInstance(env.ctx, actor, dw.ID); err != nil {
		t.Fatalf("RestartInstance dw: %v", err)
	}
	if err := svc.StopInstance(env.ctx, actor, dw.ID, true); err != nil {
		t.Fatalf("StopInstance dw: %v", err)
	}

	env.ingestor.mu.Lock()
	resets := append([]string(nil), env.ingestor.resets...)
	env.ingestor.mu.Unlock()
	if len(resets) < 2 || resets[0] != dw.ID || resets[1] != dw.ID {
		t.Fatalf("expected PlayerTrackerResetter.Reset called on restart and stop for %s, got %v", dw.ID, resets)
	}
}

func TestDeployCustomInstanceDynamicImageAndPorts(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	// Missing IMAGE must fail.
	if _, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "custom-missing-img",
		GameID: "custom",
		Config: map[string]string{"PORTS": "7777:7777/udp"},
	}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for missing IMAGE, got %v", err)
	}

	// Invalid PORTS must fail.
	if _, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "custom-bad-port",
		GameID: "custom",
		Config: map[string]string{
			"IMAGE": "cm2network/valheim:latest",
			"PORTS": "99999:7777/udp",
		},
	}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid port, got %v", err)
	}

	inst, allocs, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID: "local",
		Slug:   "custom-valheim",
		GameID: "custom",
		Config: map[string]string{
			"IMAGE":     "cm2network/valheim:latest",
			"PORTS":     "2456:2456/udp, 2457:2457/tcp, 9000:9000/tcp:internal",
			"DATA_PATH": "/config",
			"COMMAND":   "./start.sh",
		},
		Env: map[string]string{
			"SERVER_NAME": "My Valheim",
		},
		RAMReservationMB: 2048,
		RAMLimitMB:       4096,
		CPULimit:         2.0,
	})
	if err != nil {
		t.Fatalf("DeployInstance(custom) error = %v", err)
	}
	if inst.Image != "cm2network/valheim:latest" {
		t.Fatalf("inst.Image = %q, want cm2network/valheim:latest", inst.Image)
	}
	if len(allocs) != 3 {
		t.Fatalf("expected 3 port allocations, got %d: %+v", len(allocs), allocs)
	}
	var sawUDP, sawTCP, sawInternal bool
	for _, p := range allocs {
		switch p.ContainerPort {
		case 2456:
			sawUDP = p.Protocol == "udp" && p.HostPort == 2456 && p.BindAddr == "0.0.0.0"
		case 2457:
			sawTCP = p.Protocol == "tcp" && p.HostPort == 2457 && p.BindAddr == "0.0.0.0"
		case 9000:
			sawInternal = p.Protocol == "tcp" && p.HostPort == 9000 && p.BindAddr == "127.0.0.1"
		}
	}
	if !sawUDP || !sawTCP || !sawInternal {
		t.Fatalf("unexpected port allocations: %+v", allocs)
	}

	env.docker.mu.Lock()
	ctr := env.docker.containers[inst.ID]
	composeStr := string(ctr.composeYAML)
	env.docker.mu.Unlock()
	for _, want := range []string{
		`image: "cm2network/valheim:latest"`,
		`command: "./start.sh"`,
		`"0.0.0.0:2456:2456/udp"`,
		`"127.0.0.1:9000:9000/tcp"`,
		`:/config"`,
		`SERVER_NAME: "My Valheim"`,
	} {
		if !strings.Contains(composeStr, want) {
			t.Errorf("expected compose YAML to contain %s, got:\n%s", want, composeStr)
		}
	}
}

func TestUpdateInstanceResources(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-resize",
		GameID:           "minecraft",
		DisplayName:      "Initial MC",
		RAMReservationMB: 2048,
		RAMLimitMB:       3072,
		CPULimit:         2.0,
		IdleTimeoutMin:   15,
		AutoStart:        false,
		Config:           map[string]string{"EULA": "TRUE", "MEMORY": "auto"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("DeployInstance: %v", err)
	}

	// Capture initial started_at so we can verify metadata-only edits do NOT restart.
	env.docker.mu.Lock()
	initialStart := env.docker.containers[inst.ID].info.StartedAt
	env.docker.mu.Unlock()

	time.Sleep(15 * time.Millisecond)

	// 1. Metadata-only update: must NOT restart container.
	newName := "Renamed MC"
	newIdle := 45
	newAuto := true
	updated, err := env.svc.UpdateInstanceResources(env.ctx, actor, core.UpdateResourcesRequest{
		InstanceID:     inst.ID,
		DisplayName:    &newName,
		IdleTimeoutMin: &newIdle,
		AutoStart:      &newAuto,
	})
	if err != nil {
		t.Fatalf("UpdateInstanceResources(metadata): %v", err)
	}
	if updated.DisplayName != "Renamed MC" || updated.IdleTimeoutMin != 45 || !updated.AutoStart {
		t.Fatalf("unexpected metadata update result: %+v", updated)
	}
	env.docker.mu.Lock()
	afterMetaStart := env.docker.containers[inst.ID].info.StartedAt
	env.docker.mu.Unlock()
	if !afterMetaStart.Equal(initialStart) {
		t.Fatalf("metadata-only update should not restart container (started_at changed from %v to %v)", initialStart, afterMetaStart)
	}

	// 2. Invalid resource values rejected.
	badLimit := int64(1024)
	if _, err := env.svc.UpdateInstanceResources(env.ctx, actor, core.UpdateResourcesRequest{
		InstanceID: inst.ID,
		RAMLimitMB: &badLimit,
	}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for RAMLimitMB < RAMReservationMB, got %v", err)
	}
	badCPU := float64(0)
	if _, err := env.svc.UpdateInstanceResources(env.ctx, actor, core.UpdateResourcesRequest{
		InstanceID: inst.ID,
		CPULimit:   &badCPU,
	}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for CPULimit=0, got %v", err)
	}

	// 3. RAM/CPU change on running instance: re-renders compose.yml and restarts cleanly.
	newRes := int64(2560)
	newLim := int64(4096)
	newCPU := 3.5
	resized, err := env.svc.UpdateInstanceResources(env.ctx, actor, core.UpdateResourcesRequest{
		InstanceID:       inst.ID,
		RAMReservationMB: &newRes,
		RAMLimitMB:       &newLim,
		CPULimit:         &newCPU,
	})
	if err != nil {
		t.Fatalf("UpdateInstanceResources(compute): %v", err)
	}
	if resized.Status != core.StatusRunning {
		t.Fatalf("expected running after resize, got %s", resized.Status)
	}
	if resized.RAMReservationMB != 2560 || resized.RAMLimitMB != 4096 || resized.CPULimit != 3.5 {
		t.Fatalf("unexpected compute fields: %+v", resized)
	}

	env.docker.mu.Lock()
	afterResizeStart := env.docker.containers[inst.ID].info.StartedAt
	composeStr := string(env.docker.containers[inst.ID].composeYAML)
	env.docker.mu.Unlock()
	if !afterResizeStart.After(initialStart) {
		t.Fatalf("expected container restart on compute change (initial=%v after=%v)", initialStart, afterResizeStart)
	}
	for _, want := range []string{
		`mem_limit: "4096m"`,
		`mem_reservation: "2560m"`,
		`cpus: 3.5`,
		`MEMORY: "3G"`,
	} {
		if !strings.Contains(composeStr, want) {
			t.Errorf("expected resized compose YAML to contain %s, got:\n%s", want, composeStr)
		}
	}
}

func TestMinecraftAutoMemoryOnDeploy(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-auto-mem",
		GameID:           "minecraft",
		RAMReservationMB: 2048,
		RAMLimitMB:       3584,
		CPULimit:         2.0,
		Config:           map[string]string{"EULA": "TRUE", "MEMORY": "auto"},
	})
	if err != nil {
		t.Fatalf("DeployInstance(mc-auto-mem): %v", err)
	}

	env.docker.mu.Lock()
	composeStr := string(env.docker.containers[inst.ID].composeYAML)
	env.docker.mu.Unlock()
	if !strings.Contains(composeStr, `MEMORY: "2560M"`) {
		t.Fatalf("expected auto-derived MEMORY: \"2560M\" for 3584MB limit, got:\n%s", composeStr)
	}
}

func TestScheduledBackups_DailyScheduleIdempotencyRetentionAndDisable(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorWeb, ID: "admin"}

	setNow := func(ts time.Time) {
		env.nowMu.Lock()
		env.nowTime = ts
		env.nowMu.Unlock()
	}

	instWithData, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:        "local",
		Slug:          "sched-ok",
		GameID:        "dummy",
		PortOverrides: map[string]int{"rest": 18290},
	})
	if err != nil {
		t.Fatalf("deploy sched-ok: %v", err)
	}
	if err := os.WriteFile(filepath.Join(instWithData.DataDir, "world.dat"), []byte("WORLD"), 0o644); err != nil {
		t.Fatalf("seed world.dat: %v", err)
	}

	instMissingDir, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:        "local",
		Slug:          "sched-missing",
		GameID:        "dummy",
		PortOverrides: map[string]int{"rest": 18291},
	})
	if err != nil {
		t.Fatalf("deploy sched-missing: %v", err)
	}
	if err := os.RemoveAll(instMissingDir.DataDir); err != nil {
		t.Fatalf("remove missing instance data dir: %v", err)
	}

	// Configure retention_count=2 while leaving schedule_enabled and schedule_hour unset
	// to verify defaults (enabled=true, hour=4).
	if err := env.svc.SetSetting(env.ctx, actor, core.Setting{
		Key:   "backup.retention_count",
		Value: "2",
	}); err != nil {
		t.Fatalf("set backup.retention_count: %v", err)
	}

	// 1. Before schedule_hour (03:30): must NOT run backups.
	setNow(time.Date(2026, 12, 30, 3, 30, 0, 0, time.Local))
	if err := env.svc.RunScheduledBackupsOnce(env.ctx); err != nil {
		t.Fatalf("RunScheduledBackupsOnce(03:30): %v", err)
	}
	if bkps, err := env.svc.ListBackups(env.ctx, instWithData.ID); err != nil || len(bkps) != 0 {
		t.Fatalf("expected 0 backups before schedule_hour, got len=%d err=%v", len(bkps), err)
	}
	if _, err := env.svc.GetSetting(env.ctx, "backup.last_scheduled_date"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected backup.last_scheduled_date unset before schedule_hour, got err=%v", err)
	}

	// 2. At/after schedule_hour (04:05): creates scheduled backup for existing DataDir,
	// skips missing DataDir, and records backup.last_scheduled_date.
	setNow(time.Date(2026, 12, 30, 4, 5, 0, 0, time.Local))
	if err := env.svc.RunScheduledBackupsOnce(env.ctx); err != nil {
		t.Fatalf("RunScheduledBackupsOnce(04:05 day 1): %v", err)
	}
	day1Backups, err := env.svc.ListBackups(env.ctx, instWithData.ID)
	if err != nil {
		t.Fatalf("ListBackups(day 1): %v", err)
	}
	if len(day1Backups) != 1 {
		t.Fatalf("expected 1 scheduled backup on day 1, got %d", len(day1Backups))
	}
	if day1Backups[0].Kind != core.BackupKindScheduled || day1Backups[0].Tag != "daily" {
		t.Fatalf("expected kind=%q tag=%q, got kind=%q tag=%q", core.BackupKindScheduled, "daily", day1Backups[0].Kind, day1Backups[0].Tag)
	}
	if missingBkps, err := env.svc.ListBackups(env.ctx, instMissingDir.ID); err != nil || len(missingBkps) != 0 {
		t.Fatalf("expected 0 backups for instance with missing DataDir, got len=%d err=%v", len(missingBkps), err)
	}
	lastDate, err := env.svc.GetSetting(env.ctx, "backup.last_scheduled_date")
	if err != nil || lastDate == nil || lastDate.Value != "2026-12-30" {
		t.Fatalf("expected backup.last_scheduled_date=2026-12-30, got %+v err=%v", lastDate, err)
	}
	day1ID := day1Backups[0].ID
	day1Archive := day1Backups[0].ArchivePath

	// 3. Running again on the same day (05:00): idempotent, must NOT create a second backup.
	setNow(time.Date(2026, 12, 30, 5, 0, 0, 0, time.Local))
	if err := env.svc.RunScheduledBackupsOnce(env.ctx); err != nil {
		t.Fatalf("RunScheduledBackupsOnce(05:00 same day): %v", err)
	}
	sameDayBackups, err := env.svc.ListBackups(env.ctx, instWithData.ID)
	if err != nil {
		t.Fatalf("ListBackups(same day): %v", err)
	}
	if len(sameDayBackups) != 1 || sameDayBackups[0].ID != day1ID {
		t.Fatalf("expected same-day run to be idempotent, got %+v", sameDayBackups)
	}

	// 4. Next day at 04:05: creates another backup; Day 3 enforces backup.retention_count=2.
	setNow(time.Date(2026, 12, 31, 4, 5, 0, 0, time.Local))
	if err := env.svc.RunScheduledBackupsOnce(env.ctx); err != nil {
		t.Fatalf("RunScheduledBackupsOnce(04:05 day 2): %v", err)
	}
	day2Backups, err := env.svc.ListBackups(env.ctx, instWithData.ID)
	if err != nil {
		t.Fatalf("ListBackups(day 2): %v", err)
	}
	if len(day2Backups) != 2 {
		t.Fatalf("expected 2 backups after day 2, got %d", len(day2Backups))
	}
	if st, err := env.svc.GetSetting(env.ctx, "backup.last_scheduled_date"); err != nil || st.Value != "2026-12-31" {
		t.Fatalf("expected backup.last_scheduled_date=2026-12-31, got %+v err=%v", st, err)
	}

	setNow(time.Date(2027, 1, 1, 4, 5, 0, 0, time.Local))
	if err := env.svc.RunScheduledBackupsOnce(env.ctx); err != nil {
		t.Fatalf("RunScheduledBackupsOnce(04:05 day 3): %v", err)
	}
	day3Backups, err := env.svc.ListBackups(env.ctx, instWithData.ID)
	if err != nil {
		t.Fatalf("ListBackups(day 3): %v", err)
	}
	if len(day3Backups) != 2 {
		t.Fatalf("expected retention_count=2 to prune day 3 backups to 2, got %d", len(day3Backups))
	}
	for _, b := range day3Backups {
		if b.ID == day1ID {
			t.Fatalf("expected oldest backup %s to be pruned by retention_count=2", day1ID)
		}
	}
	if _, statErr := os.Stat(day1Archive); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected pruned archive %s to be deleted from disk, got err=%v", day1Archive, statErr)
	}

	// 5. When backup.schedule_enabled="false": must NOT run backups even at 04:05 on a new day.
	if err := env.svc.SetSetting(env.ctx, actor, core.Setting{
		Key:   "backup.schedule_enabled",
		Value: "false",
	}); err != nil {
		t.Fatalf("disable backup.schedule_enabled: %v", err)
	}
	setNow(time.Date(2027, 1, 2, 4, 5, 0, 0, time.Local))
	if err := env.svc.RunScheduledBackupsOnce(env.ctx); err != nil {
		t.Fatalf("RunScheduledBackupsOnce(disabled): %v", err)
	}
	day4Backups, err := env.svc.ListBackups(env.ctx, instWithData.ID)
	if err != nil {
		t.Fatalf("ListBackups(day 4): %v", err)
	}
	if len(day4Backups) != 2 || day4Backups[0].ID != day3Backups[0].ID || day4Backups[1].ID != day3Backups[1].ID {
		t.Fatalf("expected no new backup when schedule_enabled=false, got %+v", day4Backups)
	}
	if st, err := env.svc.GetSetting(env.ctx, "backup.last_scheduled_date"); err != nil || st.Value != "2027-01-01" {
		t.Fatalf("expected backup.last_scheduled_date unchanged at 2027-01-01 when disabled, got %+v err=%v", st, err)
	}
}

func TestRestoreBackupPreservesExcludedRuntimeDirs(t *testing.T) {
	env := setupTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorCLI, ID: "test-restore-exclude"}

	inst, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "pal-restore-test",
		GameID:           "palworld",
		DisplayName:      "Palworld Restore Test",
		RAMReservationMB: 4096,
		RAMLimitMB:       6144,
		CPULimit:         2.0,
		StartAfterDeploy: false,
	})
	if err != nil {
		t.Fatalf("DeployInstance: %v", err)
	}

	// Populate both save data (backed up) and excluded runtime binaries (Pal/Binaries, Engine, linux64).
	savePath := filepath.Join(inst.DataDir, "Pal", "Saved", "SaveGames", "0", "Level.sav")
	binPath := filepath.Join(inst.DataDir, "Pal", "Binaries", "Linux", "PalServer-Linux-Shipping")
	enginePath := filepath.Join(inst.DataDir, "Engine", "Binaries", "lib.so")
	linux64Path := filepath.Join(inst.DataDir, "linux64", "steamclient.so")

	for p, body := range map[string]string{
		savePath:    "good-save-v1",
		binPath:     "palworld-binary-payload",
		enginePath:  "engine-lib-payload",
		linux64Path: "steamclient-payload",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	bkp, err := env.svc.BackupInstance(env.ctx, actor, inst.ID, core.BackupKindManual, "before-mutation")
	if err != nil {
		t.Fatalf("BackupInstance: %v", err)
	}

	// Mutate save data and add a stale non-excluded file that should be removed on restore.
	if err := os.WriteFile(savePath, []byte("corrupted-save-v2"), 0o644); err != nil {
		t.Fatalf("mutate save: %v", err)
	}
	staleFile := filepath.Join(inst.DataDir, "Pal", "Saved", "stale.tmp")
	if err := os.WriteFile(staleFile, []byte("stale"), 0o644); err != nil {
		t.Fatalf("write stale file: %v", err)
	}

	if err := env.svc.RestoreBackup(env.ctx, actor, bkp.ID); err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}

	// Save file must be restored to v1.
	gotSave, err := os.ReadFile(savePath)
	if err != nil || string(gotSave) != "good-save-v1" {
		t.Fatalf("savePath = %q (err=%v), want good-save-v1", string(gotSave), err)
	}
	// Stale non-excluded file must be gone.
	if _, err := os.Stat(staleFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale file removed after restore, got err=%v", err)
	}
	// Excluded runtime directories must be preserved across restore!
	for p, want := range map[string]string{
		binPath:     "palworld-binary-payload",
		enginePath:  "engine-lib-payload",
		linux64Path: "steamclient-payload",
	} {
		got, err := os.ReadFile(p)
		if err != nil || string(got) != want {
			t.Fatalf("preserved runtime file %s = %q (err=%v), want %q", p, string(got), err, want)
		}
	}
}
