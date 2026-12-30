//go:build realgames

package e2e_test

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/docker"
	"github.com/Ehan1213/realmkeep/internal/query"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/klauspost/compress/zstd"
	"gopkg.in/yaml.v3"
)

const defaultSmokeGames = "minecraft,palworld,dragonwilds"

var smokeActor = core.Actor{Type: core.ActorCLI, ID: "realgames-smoke"}

// wantGame checks REALMKEEP_SMOKE_GAMES (defaulting to minecraft,palworld,dragonwilds)
// and skips the current test if game is not enabled.
func wantGame(t *testing.T, game string) bool {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("REALMKEEP_SMOKE_GAMES"))
	if raw == "" {
		raw = defaultSmokeGames
	}
	target := strings.ToLower(strings.TrimSpace(game))
	for _, part := range strings.Split(raw, ",") {
		if strings.ToLower(strings.TrimSpace(part)) == target {
			return true
		}
	}
	t.Skipf("skipping %s (not in REALMKEEP_SMOKE_GAMES=%q)", game, raw)
	return false
}

func isPullOnly() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("REALMKEEP_SMOKE_PULL_ONLY"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func envDurationSeconds(key string, defaultSec int) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return time.Duration(defaultSec) * time.Second
}

func envIntPositive(key string) (int, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// requireDocker verifies that the Docker daemon and Docker Compose plugin are reachable.
func requireDocker(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "docker", "info")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Docker daemon is unavailable (`docker info` failed: %v)\nOutput:\n%s", err, strings.TrimSpace(string(out)))
	}

	composeCmd := exec.CommandContext(ctx, "docker", "compose", "version")
	composeOut, composeErr := composeCmd.CombinedOutput()
	if composeErr != nil {
		t.Fatalf("Docker Compose plugin is unavailable (`docker compose version` failed: %v)\nOutput:\n%s", composeErr, strings.TrimSpace(string(composeOut)))
	}
	t.Logf("Docker pre-flight OK (%s)", strings.TrimSpace(string(composeOut)))
}

func pickAvailableTCPPort(t *testing.T, preferred int) int {
	t.Helper()
	if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferred)); err == nil {
		_ = ln.Close()
		return preferred
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free tcp port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	t.Logf("preferred TCP port %d is busy; using free port %d", preferred, port)
	return port
}

func pickAvailableUDPPort(t *testing.T, preferred int) int {
	t.Helper()
	if pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", preferred)); err == nil {
		_ = pc.Close()
		return preferred
	}
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("pick free udp port: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	t.Logf("preferred UDP port %d is busy; using free port %d", preferred, port)
	return port
}

type trackedDeployment struct {
	slug       string
	instanceID string
	workDir    string
}

type smokeHarness struct {
	t          *testing.T
	baseDir    string
	gamesDir   string
	backupsDir string
	store      *store.SQLiteStore
	catalog    *catalog.Registry
	docker     *docker.Runner
	query      *query.Router
	backupDest *backup.LocalDestination
	translator *diagnose.Translator
	svc        *core.Service

	mu          sync.Mutex
	deployments []trackedDeployment
}

func newSmokeHarness(t *testing.T, startupTimeout time.Duration) *smokeHarness {
	t.Helper()

	var baseDir string
	if customRoot := strings.TrimSpace(os.Getenv("REALMKEEP_SMOKE_DIR")); customRoot != "" {
		if err := os.MkdirAll(customRoot, 0o755); err != nil {
			t.Fatalf("mkdir REALMKEEP_SMOKE_DIR %q: %v", customRoot, err)
		}
		dir, err := os.MkdirTemp(customRoot, "realmkeep-smoke-*")
		if err != nil {
			t.Fatalf("mkdtemp under REALMKEEP_SMOKE_DIR: %v", err)
		}
		baseDir = dir
		t.Cleanup(func() { _ = os.RemoveAll(baseDir) })
	} else {
		baseDir = t.TempDir()
	}

	// Ensure containers running as UID/GID 1000 can traverse bind-mounted temp directories.
	_ = os.Chmod(baseDir, 0o755)

	dbPath := filepath.Join(baseDir, "realmkeep.db")
	gamesDir := filepath.Join(baseDir, "games")
	backupsDir := filepath.Join(baseDir, "backups")
	for _, dir := range []string{gamesDir, backupsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		_ = os.Chmod(dir, 0o755)
		if os.Geteuid() == 0 {
			_ = os.Chown(dir, 1000, 1000)
		}
	}

	ctx := context.Background()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cat, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("catalog.NewRegistry: %v", err)
	}

	dockerRunner := docker.NewRunner()
	dockerRunner.BaseDataDir = gamesDir

	queryRouter := query.NewRouter()
	backupDest := &backup.LocalDestination{
		BaseDir:         backupsDir,
		MinFreePercent:  1.0,
		MaxRestoreBytes: 20 << 30, // 20 GiB cap so full SteamCMD data dirs restore cleanly
	}
	translator := diagnose.NewTranslator()

	svc, err := core.NewService(core.Dependencies{
		Store:           st,
		Docker:          dockerRunner,
		Query:           queryRouter,
		BackupDest:      backupDest,
		Catalog:         cat,
		Translator:      translator,
		LogIngestor:     queryRouter,
		PlayerOverride:  queryRouter,
		StartupTimeout:  startupTimeout,
		HealthPollEvery: 1 * time.Second,
	})
	if err != nil {
		t.Fatalf("core.NewService: %v", err)
	}

	// Keep real disk headroom checks enabled while avoiding false failures on dev drives at ~90% usage.
	if err := svc.SetSetting(ctx, smokeActor, core.Setting{
		Key:   "disk.min_free_percent",
		Value: "1",
	}); err != nil {
		t.Fatalf("set disk.min_free_percent: %v", err)
	}

	if err := svc.RegisterHost(ctx, smokeActor, &core.Host{
		ID:          "local",
		Name:        "smoke-host",
		Hostname:    "smoke-host",
		OSVersion:   "Ubuntu 24.04 LTS",
		CPUCores:    8,
		RAMTotalMB:  32768,
		SwapTotalMB: 4096,
		DataPath:    gamesDir,
		BackupPath:  backupsDir,
		IsLocal:     true,
	}); err != nil {
		t.Fatalf("RegisterHost: %v", err)
	}

	h := &smokeHarness{
		t:          t,
		baseDir:    baseDir,
		gamesDir:   gamesDir,
		backupsDir: backupsDir,
		store:      st,
		catalog:    cat,
		docker:     dockerRunner,
		query:      queryRouter,
		backupDest: backupDest,
		translator: translator,
		svc:        svc,
	}

	// Always tear down every deployed Compose project and container even on failure or timeout.
	t.Cleanup(func() {
		h.cleanupContainers()
	})

	return h
}

func (h *smokeHarness) trackDeployment(slug, instanceID, workDir string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.deployments {
		if h.deployments[i].slug == slug {
			if instanceID != "" {
				h.deployments[i].instanceID = instanceID
			}
			if workDir != "" {
				h.deployments[i].workDir = workDir
			}
			return
		}
	}
	h.deployments = append(h.deployments, trackedDeployment{
		slug:       slug,
		instanceID: instanceID,
		workDir:    workDir,
	})
}

func (h *smokeHarness) cleanupContainers() {
	h.mu.Lock()
	items := append([]trackedDeployment(nil), h.deployments...)
	h.mu.Unlock()

	for _, d := range items {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		if d.workDir != "" && d.instanceID != "" {
			composeFile := filepath.Join(d.workDir, "compose.yml")
			if _, err := os.Stat(composeFile); err == nil {
				project := "realmkeep-" + d.instanceID
				cmd := exec.CommandContext(cleanCtx, "docker", "compose", "-f", composeFile, "-p", project, "down", "-v", "--remove-orphans")
				if out, err := cmd.CombinedOutput(); err != nil {
					h.t.Logf("cleanup compose down (%s): %v (%s)", project, err, strings.TrimSpace(string(out)))
				}
			}
		}
		if d.slug != "" {
			containerName := "realmkeep-" + d.slug
			cmd := exec.CommandContext(cleanCtx, "docker", "rm", "-f", "-v", containerName)
			_, _ = cmd.CombinedOutput()
		}
		cancel()
	}
}

type smokeComposeService struct {
	Image         string            `yaml:"image"`
	ContainerName string            `yaml:"container_name"`
	Restart       string            `yaml:"restart"`
	Ports         []string          `yaml:"ports"`
	Environment   map[string]string `yaml:"environment"`
	Volumes       []string          `yaml:"volumes"`
}

type smokeComposeDoc struct {
	Services map[string]smokeComposeService `yaml:"services"`
}

func readAndParseCompose(t *testing.T, workDir, slug string) (string, smokeComposeService) {
	t.Helper()
	composePath := filepath.Join(workDir, "compose.yml")
	rawBytes, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("read rendered compose.yml at %s: %v", composePath, err)
	}
	raw := string(rawBytes)
	if !strings.Contains(raw, `restart: "no"`) {
		t.Fatalf("compose.yml must enforce restart: \"no\"; got:\n%s", raw)
	}

	var doc smokeComposeDoc
	if err := yaml.Unmarshal(rawBytes, &doc); err != nil {
		t.Fatalf("parse compose.yml: %v\n%s", err, raw)
	}
	svc, ok := doc.Services[slug]
	if !ok {
		t.Fatalf("compose.yml missing service %q; services=%v\n%s", slug, doc.Services, raw)
	}
	if svc.Restart != "no" {
		t.Fatalf("expected compose service restart=\"no\", got %q", svc.Restart)
	}
	return raw, svc
}

func assertSliceContains(t *testing.T, label string, items []string, want string) {
	t.Helper()
	for _, item := range items {
		if item == want {
			return
		}
	}
	t.Fatalf("%s missing %q; got %v", label, want, items)
}

func assertSliceHasSuffix(t *testing.T, label string, items []string, suffix string) {
	t.Helper()
	for _, item := range items {
		if strings.HasSuffix(item, suffix) {
			return
		}
	}
	t.Fatalf("%s missing entry with suffix %q; got %v", label, suffix, items)
}

func assertEnvEquals(t *testing.T, env map[string]string, key, want string) {
	t.Helper()
	got, ok := env[key]
	if !ok {
		t.Fatalf("compose environment missing key %q (env=%v)", key, env)
	}
	if got != want {
		t.Fatalf("compose environment %s=%q, want %q", key, got, want)
	}
}

func buildSmokeZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %q: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func inspectTarZstEntries(t *testing.T, archivePath string) []string {
	t.Helper()
	f, err := os.Open(archivePath)
	if err != nil {
		t.Fatalf("open backup archive %s: %v", archivePath, err)
	}
	defer f.Close()

	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatalf("zstd.NewReader(%s): %v", archivePath, err)
	}
	defer zr.Close()

	tr := tar.NewReader(zr)
	var entries []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next(%s): %v", archivePath, err)
		}
		entries = append(entries, hdr.Name)
	}
	return entries
}

func tailContainerLogs(ctx context.Context, r *docker.Runner, instanceID string, tail int) []string {
	logCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rc, err := r.Logs(logCtx, instanceID, core.LogOptions{Tail: tail})
	if err != nil {
		return nil
	}
	defer rc.Close()

	var lines []string
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines
}

func streamInitialLogs(ctx context.Context, r *docker.Runner, instanceID string, wait time.Duration) ([]string, error) {
	streamCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	rc, err := r.Logs(streamCtx, instanceID, core.LogOptions{Follow: true, Tail: 100})
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	var (
		mu    sync.Mutex
		lines []string
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
		for sc.Scan() {
			line := sc.Text()
			mu.Lock()
			lines = append(lines, line)
			count := len(lines)
			mu.Unlock()
			if count >= 5 {
				cancel()
				return
			}
		}
	}()

	select {
	case <-done:
	case <-streamCtx.Done():
		_ = rc.Close()
		<-done
	}

	mu.Lock()
	defer mu.Unlock()
	return lines, nil
}

func verifyBackupAndRestoreRoundTrip(
	t *testing.T,
	ctx context.Context,
	h *smokeHarness,
	inst *core.Instance,
	sentinelRelPath string,
	requiredArchiveSuffixes []string,
) {
	t.Helper()

	sentinelPath := filepath.Join(inst.DataDir, filepath.FromSlash(sentinelRelPath))
	const sentinelPayload = "realmkeep-realgames-smoke-sentinel\n"
	if err := os.MkdirAll(filepath.Dir(sentinelPath), 0o755); err != nil {
		t.Fatalf("mkdir sentinel parent: %v", err)
	}
	if err := os.WriteFile(sentinelPath, []byte(sentinelPayload), 0o644); err != nil {
		t.Fatalf("write sentinel %s: %v", sentinelPath, err)
	}

	bkp, err := h.svc.BackupInstance(ctx, smokeActor, inst.ID, core.BackupKindManual, "smoke-roundtrip")
	if err != nil {
		t.Fatalf("BackupInstance(%s): %v", inst.Slug, err)
	}
	if bkp.ArchivePath == "" || bkp.SizeBytes <= 0 {
		t.Fatalf("invalid backup artifact: %+v", bkp)
	}
	if _, err := os.Stat(bkp.ArchivePath); err != nil {
		t.Fatalf("backup archive missing at %s: %v", bkp.ArchivePath, err)
	}

	entries := inspectTarZstEntries(t, bkp.ArchivePath)
	assertSliceHasSuffix(t, "backup archive entries", entries, filepath.ToSlash(sentinelRelPath))
	for _, wantSuffix := range requiredArchiveSuffixes {
		assertSliceHasSuffix(t, "backup archive entries", entries, wantSuffix)
	}
	t.Logf("backup verified: %s (%d bytes, %d entries)", filepath.Base(bkp.ArchivePath), bkp.SizeBytes, len(entries))

	// Stop the server before mutating files and restoring.
	if err := h.svc.StopInstance(ctx, smokeActor, inst.ID, true); err != nil {
		t.Fatalf("StopInstance before restore: %v", err)
	}

	if err := os.Remove(sentinelPath); err != nil {
		t.Fatalf("remove sentinel %s: %v", sentinelPath, err)
	}
	if _, err := os.Stat(sentinelPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sentinel deleted before restore, got err=%v", err)
	}

	if err := h.svc.RestoreBackup(ctx, smokeActor, bkp.ID); err != nil {
		t.Fatalf("RestoreBackup(%s): %v", bkp.ID, err)
	}

	restored, err := os.ReadFile(sentinelPath)
	if err != nil {
		t.Fatalf("read restored sentinel %s: %v", sentinelPath, err)
	}
	if string(restored) != sentinelPayload {
		t.Fatalf("restored sentinel mismatch: got %q, want %q", string(restored), sentinelPayload)
	}
	t.Logf("restore verified: %s recovered cleanly", sentinelRelPath)
}

func TestRealGameMinecraft(t *testing.T) {
	if !wantGame(t, "minecraft") {
		return
	}
	requireDocker(t)

	pullOnly := isPullOnly()
	mcTimeout := envDurationSeconds("REALMKEEP_MC_TIMEOUT_SEC", 300)
	ctx, cancel := context.WithTimeout(context.Background(), mcTimeout+3*time.Minute)
	defer cancel()

	h := newSmokeHarness(t, mcTimeout)
	manifest, err := h.catalog.GetGame("minecraft")
	if err != nil {
		t.Fatalf("GetGame(minecraft): %v", err)
	}

	t.Logf("pulling image %s...", manifest.Image)
	if digest, err := h.docker.PullImage(ctx, manifest.Image); err != nil {
		t.Fatalf("PullImage(%s): %v", manifest.Image, err)
	} else {
		t.Logf("pulled %s (digest=%s)", manifest.Image, digest)
	}

	gamePort := pickAvailableTCPPort(t, 25665)
	rconPort := pickAvailableTCPPort(t, 25675)
	slug := fmt.Sprintf("smoke-mc-%d", time.Now().Unix()%100000)
	h.trackDeployment(slug, "", filepath.Join(h.gamesDir, slug))

	inst, allocs, err := h.svc.DeployInstance(ctx, smokeActor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             slug,
		GameID:           "minecraft",
		DisplayName:      "Smoke Minecraft",
		RAMReservationMB: 1536,
		RAMLimitMB:       2048,
		CPULimit:         2.0,
		Config: map[string]string{
			"TYPE":          "VANILLA",
			"EULA":          "TRUE",
			"MEMORY":        "1G",
			"RCON_PASSWORD": "smoke-rcon-pass",
			"MOTD":          "Realmkeep Real Game Smoke",
		},
		PortOverrides: map[string]int{
			"game": gamePort,
			"rcon": rconPort,
		},
	})
	if err != nil {
		t.Fatalf("DeployInstance(minecraft): %v", err)
	}
	workDir := filepath.Dir(inst.DataDir)
	h.trackDeployment(slug, inst.ID, workDir)

	var foundRCON bool
	for _, p := range allocs {
		if p.Purpose == "rcon" {
			foundRCON = true
			if p.BindAddr != "127.0.0.1" || p.HostPort != rconPort || p.ContainerPort != 25575 {
				t.Fatalf("unexpected minecraft rcon allocation: %+v", p)
			}
		}
	}
	if !foundRCON {
		t.Fatalf("expected minecraft rcon port allocation, got %+v", allocs)
	}

	_, composeSvc := readAndParseCompose(t, workDir, slug)
	assertSliceContains(t, "minecraft compose ports", composeSvc.Ports, fmt.Sprintf("127.0.0.1:%d:25575/tcp", rconPort))
	assertEnvEquals(t, composeSvc.Environment, "PUID", "1000")
	assertEnvEquals(t, composeSvc.Environment, "PGID", "1000")
	assertEnvEquals(t, composeSvc.Environment, "EULA", "TRUE")
	assertEnvEquals(t, composeSvc.Environment, "RCON_PASSWORD", "smoke-rcon-pass")

	if pullOnly {
		t.Logf("REALMKEEP_SMOKE_PULL_ONLY=1: verifying container boot and log stream without full server init")
		if err := h.docker.Start(ctx, inst.ID); err != nil {
			t.Fatalf("docker.Start(minecraft): %v", err)
		}
		info, err := h.docker.Inspect(ctx, inst.ID)
		if err != nil || info.State != "running" {
			t.Fatalf("expected running container in pull-only mode, info=%+v err=%v", info, err)
		}
		lines, logErr := streamInitialLogs(ctx, h.docker, inst.ID, 15*time.Second)
		if logErr != nil || len(lines) == 0 {
			t.Fatalf("expected container boot logs in pull-only mode, lines=%d err=%v", len(lines), logErr)
		}
		t.Logf("pull-only boot OK (%d log lines; first=%q)", len(lines), lines[0])
		if err := h.docker.Stop(ctx, inst.ID, 15*time.Second); err != nil {
			t.Fatalf("docker.Stop(minecraft): %v", err)
		}
		if err := h.svc.DeleteInstance(ctx, smokeActor, inst.ID, true); err != nil {
			t.Fatalf("DeleteInstance(minecraft): %v", err)
		}
		return
	}

	t.Logf("starting real Minecraft container %s (timeout=%s)...", inst.Slug, mcTimeout)
	if _, err := h.svc.StartInstance(ctx, smokeActor, inst.ID); err != nil {
		logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
		t.Fatalf("StartInstance(minecraft) failed: %v\nRecent container logs:\n%s", err, strings.Join(logs, "\n"))
	}

	// Verify container reports healthy.
	info, err := h.docker.Inspect(ctx, inst.ID)
	if err != nil {
		t.Fatalf("docker.Inspect(minecraft): %v", err)
	}
	if info.State != "running" || info.Health != "healthy" {
		t.Fatalf("expected minecraft running+healthy, got state=%q health=%q", info.State, info.Health)
	}

	// Poll until real Minecraft SLP query succeeds with 0 players and valid server info.
	var slpStatus *core.PlayerStatus
	slpDeadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(slpDeadline) {
		ps, qErr := h.query.QueryPlayers(ctx, core.QueryTarget{
			InstanceID: inst.ID,
			GameID:     "minecraft",
			Address:    "127.0.0.1",
			Port:       gamePort,
			Password:   "smoke-rcon-pass",
			Meta: map[string]string{
				"rcon_port":     strconv.Itoa(rconPort),
				"rcon_password": "smoke-rcon-pass",
			},
		})
		if qErr == nil && ps != nil && ps.Max > 0 {
			slpStatus = ps
			break
		}
		time.Sleep(2 * time.Second)
	}
	if slpStatus == nil {
		t.Fatalf("timed out waiting for Minecraft SLP/RCON query on 127.0.0.1:%d", gamePort)
	}
	if slpStatus.Online != 0 || slpStatus.Max <= 0 {
		t.Fatalf("unexpected Minecraft player status: %+v", slpStatus)
	}
	t.Logf("Minecraft query OK: source=%s online=%d/%d version=%q motd=%q", slpStatus.Source, slpStatus.Online, slpStatus.Max, slpStatus.Version, slpStatus.ServerName)

	// Also verify Service.GetInstanceStatus populates live PlayerStatus.
	_, _, _, svcPlayers, err := h.svc.GetInstanceStatus(ctx, inst.ID)
	if err != nil || svcPlayers == nil || svcPlayers.Online != 0 {
		t.Fatalf("GetInstanceStatus(minecraft) players=%+v err=%v", svcPlayers, err)
	}

	// Verify loopback RCON query path directly as well.
	rconStatus, err := h.query.QueryPlayers(ctx, core.QueryTarget{
		InstanceID: inst.ID,
		GameID:     "minecraft",
		Address:    "127.0.0.1",
		Port:       gamePort,
		Password:   "smoke-rcon-pass",
		Meta: map[string]string{
			"rcon_port":     strconv.Itoa(rconPort),
			"rcon_password": "smoke-rcon-pass",
			"prefer_rcon":   "true",
		},
	})
	if err != nil || rconStatus == nil || rconStatus.Online != 0 || rconStatus.Source != "rcon" {
		t.Fatalf("direct RCON query failed: status=%+v err=%v", rconStatus, err)
	}

	// Run a real RCON command via Service.ExecRCON.
	execRes, err := h.svc.ExecRCON(ctx, smokeActor, inst.ID, []string{"rcon-cli", "list"})
	if err != nil {
		t.Fatalf("ExecRCON(rcon-cli list): %v", err)
	}
	if execRes.ExitCode != 0 || !strings.Contains(strings.ToLower(execRes.Stdout), "players online") {
		t.Fatalf("unexpected ExecRCON result: exit=%d stdout=%q stderr=%q", execRes.ExitCode, execRes.Stdout, execRes.Stderr)
	}
	t.Logf("ExecRCON list OK: %s", strings.TrimSpace(execRes.Stdout))

	// Flush world to disk so level.dat is guaranteed present before backup.
	_, _ = h.svc.ExecRCON(ctx, smokeActor, inst.ID, []string{"rcon-cli", "save-all"})
	time.Sleep(2 * time.Second)

	// Verify real .tar.zst backup contains level.dat + sentinel, delete sentinel, restore, verify sentinel back.
	verifyBackupAndRestoreRoundTrip(t, ctx, h, inst, "world/realmkeep_smoke_sentinel.txt", []string{"level.dat"})

	// Test ImportWorld with a zipped full Minecraft world directory (smoke_world/...) plus a smoke marker.
	worldDir := filepath.Join(inst.DataDir, "world")
	worldFiles := map[string][]byte{
		"smoke_world/smoke_marker.txt": []byte("imported-smoke-world\n"),
	}
	if err := filepath.WalkDir(worldDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(worldDir, p)
		if err != nil {
			return err
		}
		if filepath.Base(rel) == "session.lock" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		worldFiles["smoke_world/"+filepath.ToSlash(rel)] = raw
		return nil
	}); err != nil {
		t.Fatalf("collect real world dir %s: %v", worldDir, err)
	}
	if _, ok := worldFiles["smoke_world/level.dat"]; !ok {
		t.Fatalf("expected level.dat inside real world dir %s", worldDir)
	}
	worldZip := buildSmokeZip(t, worldFiles)

	importedInst, valRes, err := h.svc.ImportWorld(ctx, smokeActor, inst.ID, "smoke_world.zip", bytes.NewReader(worldZip))
	if err != nil {
		logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
		diagJSON := ""
		if importedInst != nil {
			diagJSON = importedInst.LastDiagnosisJSON
		}
		t.Fatalf("ImportWorld(minecraft) failed: %v\nDiagnosis:\n%s\nLogs:\n%s", err, diagJSON, strings.Join(logs, "\n"))
	}
	if valRes == nil || !valRes.Valid || valRes.DetectedWorld != "smoke_world" {
		t.Fatalf("unexpected ImportWorld validation result: %+v", valRes)
	}
	if !strings.Contains(importedInst.ConfigJSON, `"LEVEL":"world"`) {
		t.Fatalf("expected LEVEL=world in ConfigJSON, got %s", importedInst.ConfigJSON)
	}

	placedLevelDat := filepath.Join(inst.DataDir, filepath.FromSlash(manifest.SaveImport.TargetSubdir), "level.dat")
	if _, err := os.Stat(placedLevelDat); err != nil {
		t.Fatalf("expected imported level.dat at %s: %v", placedLevelDat, err)
	}
	placedMarker := filepath.Join(inst.DataDir, filepath.FromSlash(manifest.SaveImport.TargetSubdir), "smoke_marker.txt")
	if _, err := os.Stat(placedMarker); err != nil {
		t.Fatalf("expected imported smoke_marker.txt at %s: %v", placedMarker, err)
	}
	t.Logf("ImportWorld verified: placed %s and %s", placedLevelDat, placedMarker)

	// Cleanly stop and remove the container.
	if err := h.svc.StopInstance(ctx, smokeActor, inst.ID, false); err != nil {
		t.Fatalf("StopInstance(minecraft): %v", err)
	}
	if err := h.svc.DeleteInstance(ctx, smokeActor, inst.ID, true); err != nil {
		t.Fatalf("DeleteInstance(minecraft): %v", err)
	}
}

func TestRealGamePalworld(t *testing.T) {
	if !wantGame(t, "palworld") {
		return
	}
	requireDocker(t)

	pullOnly := isPullOnly()
	steamTimeout := envDurationSeconds("REALMKEEP_STEAM_TIMEOUT_SEC", 600)
	ctx, cancel := context.WithTimeout(context.Background(), steamTimeout+5*time.Minute)
	defer cancel()

	h := newSmokeHarness(t, steamTimeout)
	manifest, err := h.catalog.GetGame("palworld")
	if err != nil {
		t.Fatalf("GetGame(palworld): %v", err)
	}

	t.Logf("pulling image %s...", manifest.Image)
	if digest, err := h.docker.PullImage(ctx, manifest.Image); err != nil {
		t.Fatalf("PullImage(%s): %v", manifest.Image, err)
	} else {
		t.Logf("pulled %s (digest=%s)", manifest.Image, digest)
	}

	gamePort := pickAvailableUDPPort(t, 18211)
	queryPort := pickAvailableUDPPort(t, 27115)
	restPort := pickAvailableTCPPort(t, 18212)
	slug := fmt.Sprintf("smoke-pal-%d", time.Now().Unix()%100000)
	h.trackDeployment(slug, "", filepath.Join(h.gamesDir, slug))

	inst, allocs, err := h.svc.DeployInstance(ctx, smokeActor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             slug,
		GameID:           "palworld",
		DisplayName:      "Smoke Palworld",
		RAMReservationMB: 4096,
		RAMLimitMB:       8192,
		CPULimit:         2.0,
		Config: map[string]string{
			"ADMIN_PASSWORD":   "smoke-pal-pass",
			"SERVER_NAME":      "realmkeep-smoke",
			"REST_API_ENABLED": "true",
			"UPDATE_ON_BOOT":   "true",
		},
		PortOverrides: map[string]int{
			"game":  gamePort,
			"query": queryPort,
			"rest":  restPort,
		},
	})
	if err != nil {
		t.Fatalf("DeployInstance(palworld): %v", err)
	}
	workDir := filepath.Dir(inst.DataDir)
	h.trackDeployment(slug, inst.ID, workDir)

	var foundREST bool
	for _, p := range allocs {
		if p.Purpose == "rest" {
			foundREST = true
			if p.BindAddr != "127.0.0.1" || p.HostPort != restPort || p.ContainerPort != 8212 {
				t.Fatalf("unexpected palworld rest allocation: %+v", p)
			}
		}
	}
	if !foundREST {
		t.Fatalf("expected palworld rest port allocation, got %+v", allocs)
	}

	_, composeSvc := readAndParseCompose(t, workDir, slug)
	assertSliceContains(t, "palworld compose ports", composeSvc.Ports, fmt.Sprintf("127.0.0.1:%d:8212/tcp", restPort))
	assertEnvEquals(t, composeSvc.Environment, "PUID", "1000")
	assertEnvEquals(t, composeSvc.Environment, "PGID", "1000")
	if strings.TrimSpace(composeSvc.Environment["PLAYERS"]) == "" {
		t.Fatalf("palworld compose.yml must define PLAYERS env var; got env=%v", composeSvc.Environment)
	}

	if pullOnly {
		t.Logf("REALMKEEP_SMOKE_PULL_ONLY=1: verifying Palworld entrypoint boots SteamCMD cleanly")
		if err := h.docker.Start(ctx, inst.ID); err != nil {
			t.Fatalf("docker.Start(palworld): %v", err)
		}
		info, err := h.docker.Inspect(ctx, inst.ID)
		if err != nil || info.State != "running" {
			logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 40)
			t.Fatalf("expected running Palworld container in pull-only mode, info=%+v err=%v\nLogs:\n%s", info, err, strings.Join(logs, "\n"))
		}
		lines, logErr := streamInitialLogs(ctx, h.docker, inst.ID, 20*time.Second)
		if logErr != nil || len(lines) == 0 {
			t.Fatalf("expected Palworld SteamCMD boot logs in pull-only mode, lines=%d err=%v", len(lines), logErr)
		}
		t.Logf("pull-only Palworld boot OK (%d log lines; first=%q)", len(lines), lines[0])

		// Re-inspect after boot snippet to ensure entrypoint did not crash immediately.
		infoAfter, err := h.docker.Inspect(ctx, inst.ID)
		if err != nil || infoAfter.State != "running" {
			logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 40)
			t.Fatalf("Palworld container exited during pull-only boot: info=%+v err=%v\nLogs:\n%s", infoAfter, err, strings.Join(logs, "\n"))
		}
		if err := h.docker.Stop(ctx, inst.ID, 20*time.Second); err != nil {
			t.Fatalf("docker.Stop(palworld): %v", err)
		}

		verifyBackupAndRestoreRoundTrip(t, ctx, h, inst, "Pal/Saved/SaveGames/0/realmkeep_smoke_sentinel.txt", nil)

		palSaveZip := buildSmokeZip(t, map[string][]byte{
			"SmokePalWorld/Level.sav": []byte("GVAS-SMOKE-PALWORLD-SAVE"),
		})
		if infoAfter.Health == "none" || infoAfter.Health == "" {
			imported, valRes, err := h.svc.ImportWorld(ctx, smokeActor, inst.ID, "pal_smoke.zip", bytes.NewReader(palSaveZip))
			if err != nil {
				t.Fatalf("ImportWorld(palworld): %v", err)
			}
			if valRes == nil || !valRes.Valid || valRes.DetectedWorld != "SmokePalWorld" {
				t.Fatalf("unexpected palworld ImportWorld result: %+v", valRes)
			}
			placedSav := filepath.Join(inst.DataDir, filepath.FromSlash(manifest.SaveImport.TargetSubdir), "Level.sav")
			if _, err := os.Stat(placedSav); err != nil {
				t.Fatalf("expected imported Level.sav at %s: %v", placedSav, err)
			}
			t.Logf("Palworld ImportWorld verified (pull-only): %s (config=%s)", placedSav, imported.ConfigJSON)
			_ = h.svc.StopInstance(ctx, smokeActor, inst.ID, true)
		} else {
			valRes, err := h.catalog.ValidateSaveFiles("palworld", []string{"SmokePalWorld/Level.sav"})
			if err != nil || !valRes.Valid {
				t.Fatalf("ValidateSaveFiles(palworld) failed: res=%+v err=%v", valRes, err)
			}
		}

		if err := h.svc.DeleteInstance(ctx, smokeActor, inst.ID, true); err != nil {
			t.Fatalf("DeleteInstance(palworld): %v", err)
		}
		return
	}

	t.Logf("starting real Palworld container %s (SteamCMD timeout=%s)...", inst.Slug, steamTimeout)
	if _, err := h.svc.StartInstance(ctx, smokeActor, inst.ID); err != nil {
		logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
		t.Fatalf("StartInstance(palworld) failed: %v\nRecent container logs:\n%s", err, strings.Join(logs, "\n"))
	}

	// Poll until Palworld REST API /v1/api/players responds cleanly or SteamCMD timeout expires.
	var restStatus *core.PlayerStatus
	pollDeadline := time.Now().Add(steamTimeout)
	lastProgressLog := time.Now()
	for time.Now().Before(pollDeadline) {
		info, inspErr := h.docker.Inspect(ctx, inst.ID)
		if inspErr == nil && (info.State == "exited" || info.State == "dead") {
			logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
			diag := h.translator.Diagnose("palworld", info.ExitCode, info.OOMKilled, logs)
			t.Fatalf("Palworld container crashed (exit=%d oom=%t diagnosis=%s: %s)\nLogs:\n%s",
				info.ExitCode, info.OOMKilled, diag.Code, diag.Summary, strings.Join(logs, "\n"))
		}

		ps, qErr := h.query.QueryPlayers(ctx, core.QueryTarget{
			InstanceID: inst.ID,
			GameID:     "palworld",
			Address:    "127.0.0.1",
			Port:       restPort,
			Password:   "smoke-pal-pass",
		})
		if qErr == nil && ps != nil {
			restStatus = ps
			break
		}

		if time.Since(lastProgressLog) >= 30*time.Second {
			tail := tailContainerLogs(ctx, h.docker, inst.ID, 3)
			t.Logf("waiting for Palworld REST API on 127.0.0.1:%d (last logs: %q)...", restPort, strings.Join(tail, " | "))
			lastProgressLog = time.Now()
		}
		time.Sleep(5 * time.Second)
	}

	if restStatus == nil {
		logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 40)
		t.Fatalf("timed out after %s waiting for Palworld REST API /v1/api/players on 127.0.0.1:%d\nLogs:\n%s",
			steamTimeout, restPort, strings.Join(logs, "\n"))
	}
	if restStatus.Online != 0 || restStatus.Source != "rest" {
		t.Fatalf("unexpected Palworld REST status: %+v", restStatus)
	}
	t.Logf("Palworld REST API OK: online=%d version=%q name=%q", restStatus.Online, restStatus.Version, restStatus.ServerName)

	// Backup / Restore round-trip.
	verifyBackupAndRestoreRoundTrip(t, ctx, h, inst, "Pal/Saved/SaveGames/0/realmkeep_smoke_sentinel.txt", nil)

	// World import test with a valid Level.sav archive.
	palSaveZip := buildSmokeZip(t, map[string][]byte{
		"SmokePalWorld/Level.sav": []byte("GVAS-SMOKE-PALWORLD-SAVE"),
	})
	importedInst, valRes, err := h.svc.ImportWorld(ctx, smokeActor, inst.ID, "pal_smoke.zip", bytes.NewReader(palSaveZip))
	if err != nil {
		logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
		t.Fatalf("ImportWorld(palworld) failed: %v\nLogs:\n%s", err, strings.Join(logs, "\n"))
	}
	if valRes == nil || !valRes.Valid || valRes.DetectedWorld != "SmokePalWorld" {
		t.Fatalf("unexpected Palworld ImportWorld validation result: %+v", valRes)
	}
	placedSav := filepath.Join(inst.DataDir, filepath.FromSlash(manifest.SaveImport.TargetSubdir), "Level.sav")
	if _, err := os.Stat(placedSav); err != nil {
		t.Fatalf("expected imported Level.sav at %s: %v", placedSav, err)
	}
	t.Logf("Palworld ImportWorld verified: %s (config=%s)", placedSav, importedInst.ConfigJSON)

	// Cleanly stop and remove the container.
	if err := h.svc.StopInstance(ctx, smokeActor, inst.ID, true); err != nil {
		t.Fatalf("StopInstance(palworld): %v", err)
	}
	if err := h.svc.DeleteInstance(ctx, smokeActor, inst.ID, true); err != nil {
		t.Fatalf("DeleteInstance(palworld): %v", err)
	}
}

func TestRealGameDragonwilds(t *testing.T) {
	if !wantGame(t, "dragonwilds") {
		return
	}
	requireDocker(t)

	pullOnly := isPullOnly()
	steamTimeout := envDurationSeconds("REALMKEEP_STEAM_TIMEOUT_SEC", 600)
	ctx, cancel := context.WithTimeout(context.Background(), steamTimeout+5*time.Minute)
	defer cancel()

	h := newSmokeHarness(t, steamTimeout)
	manifest, err := h.catalog.GetGame("dragonwilds")
	if err != nil {
		t.Fatalf("GetGame(dragonwilds): %v", err)
	}

	t.Logf("pulling image %s...", manifest.Image)
	if digest, err := h.docker.PullImage(ctx, manifest.Image); err != nil {
		t.Fatalf("PullImage(%s): %v", manifest.Image, err)
	} else {
		t.Logf("pulled %s (digest=%s)", manifest.Image, digest)
	}

	gamePort := 7777
	queryPort := 8888
	var portOverrides map[string]int
	if p, ok := envIntPositive("REALMKEEP_DRAGONWILDS_GAME_PORT"); ok {
		gamePort = p
		if portOverrides == nil {
			portOverrides = make(map[string]int)
		}
		portOverrides["game"] = p
	}
	if p, ok := envIntPositive("REALMKEEP_DRAGONWILDS_QUERY_PORT"); ok {
		queryPort = p
		if portOverrides == nil {
			portOverrides = make(map[string]int)
		}
		portOverrides["query"] = p
	}

	const ownerID = "00020000000000000000000000000001"
	slug := fmt.Sprintf("smoke-dw-%d", time.Now().Unix()%100000)
	h.trackDeployment(slug, "", filepath.Join(h.gamesDir, slug))

	inst, allocs, err := h.svc.DeployInstance(ctx, smokeActor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             slug,
		GameID:           "dragonwilds",
		DisplayName:      "Smoke Dragonwilds",
		RAMReservationMB: 2048,
		RAMLimitMB:       4096,
		CPULimit:         2.0,
		Config: map[string]string{
			"OWNER_ID":         ownerID,
			"SERVER_NAME":      "realmkeep-smoke",
			"DefaultWorldName": "SmokeWorld",
		},
		PortOverrides: portOverrides,
	})
	if err != nil {
		t.Fatalf("DeployInstance(dragonwilds): %v", err)
	}
	workDir := filepath.Dir(inst.DataDir)
	h.trackDeployment(slug, inst.ID, workDir)

	for _, p := range allocs {
		if !p.ExactPortMatch || p.HostPort != p.ContainerPort {
			t.Fatalf("dragonwilds port must enforce exact 1:1 mapping, got %+v", p)
		}
	}

	_, composeSvc := readAndParseCompose(t, workDir, slug)
	assertSliceContains(t, "dragonwilds compose ports", composeSvc.Ports, fmt.Sprintf("0.0.0.0:%d:%d/udp", gamePort, gamePort))
	assertSliceContains(t, "dragonwilds compose ports", composeSvc.Ports, fmt.Sprintf("0.0.0.0:%d:%d/udp", queryPort, queryPort))
	assertSliceHasSuffix(t, "dragonwilds compose volumes", composeSvc.Volumes, ":/home/steam/rsdw-dedicated")
	assertEnvEquals(t, composeSvc.Environment, "RSDW_OWNER_ID", ownerID)
	assertEnvEquals(t, composeSvc.Environment, "PUID", "1000")
	assertEnvEquals(t, composeSvc.Environment, "PGID", "1000")

	if pullOnly {
		t.Logf("REALMKEEP_SMOKE_PULL_ONLY=1: verifying Dragonwilds container starts and streams logs via docker.Logs")
		if err := h.docker.Start(ctx, inst.ID); err != nil {
			t.Fatalf("docker.Start(dragonwilds): %v", err)
		}
		info, err := h.docker.Inspect(ctx, inst.ID)
		if err != nil || info.State != "running" {
			logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 40)
			t.Fatalf("expected running Dragonwilds container in pull-only mode, info=%+v err=%v\nLogs:\n%s", info, err, strings.Join(logs, "\n"))
		}
		lines, logErr := streamInitialLogs(ctx, h.docker, inst.ID, 20*time.Second)
		if logErr != nil || len(lines) == 0 {
			t.Fatalf("expected Dragonwilds stdout logs via docker.Logs, lines=%d err=%v", len(lines), logErr)
		}
		t.Logf("pull-only Dragonwilds boot OK (%d log lines; first=%q)", len(lines), lines[0])

		if err := h.docker.Stop(ctx, inst.ID, 20*time.Second); err != nil {
			t.Fatalf("docker.Stop(dragonwilds): %v", err)
		}
		verifyBackupAndRestoreRoundTrip(t, ctx, h, inst, "RSDragonwilds/Saved/SaveGames/realmkeep_smoke_sentinel.txt", nil)

		if err := h.svc.DeleteInstance(ctx, smokeActor, inst.ID, true); err != nil {
			t.Fatalf("DeleteInstance(dragonwilds): %v", err)
		}
		return
	}

	t.Logf("starting real Dragonwilds container %s (SteamCMD timeout=%s)...", inst.Slug, steamTimeout)
	if _, err := h.svc.StartInstance(ctx, smokeActor, inst.ID); err != nil {
		logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
		t.Fatalf("StartInstance(dragonwilds) failed: %v\nRecent container logs:\n%s", err, strings.Join(logs, "\n"))
	}

	// Verify container is running and streams stdout logs through docker.Logs.
	lines, err := streamInitialLogs(ctx, h.docker, inst.ID, 30*time.Second)
	if err != nil || len(lines) == 0 {
		t.Fatalf("expected stdout logs through docker.Logs for Dragonwilds, lines=%d err=%v", len(lines), err)
	}
	t.Logf("Dragonwilds docker.Logs stream OK (%d initial lines; first=%q)", len(lines), lines[0])

	// Monitor SteamCMD boot up to steamTimeout for full server startup or steady healthy run.
	booted := false
	pollDeadline := time.Now().Add(steamTimeout)
	lastProgressLog := time.Now()
	for time.Now().Before(pollDeadline) {
		info, inspErr := h.docker.Inspect(ctx, inst.ID)
		if inspErr != nil {
			t.Fatalf("docker.Inspect(dragonwilds): %v", inspErr)
		}
		if info.State == "exited" || info.State == "dead" {
			logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
			diag := h.translator.Diagnose("dragonwilds", info.ExitCode, info.OOMKilled, logs)
			t.Fatalf("Dragonwilds container exited unexpectedly (exit=%d oom=%t diagnosis=%s: %s)\nLogs:\n%s",
				info.ExitCode, info.OOMKilled, diag.Code, diag.Summary, strings.Join(logs, "\n"))
		}

		tail := tailContainerLogs(ctx, h.docker, inst.ID, 40)
		joined := strings.ToLower(strings.Join(tail, "\n"))
		if strings.Contains(joined, "lognet") ||
			strings.Contains(joined, "fully installed") ||
			strings.Contains(joined, "listening") ||
			strings.Contains(joined, "server started") ||
			strings.Contains(joined, "rsdragonwildsserver") {
			booted = true
			t.Logf("Dragonwilds SteamCMD/server boot signal observed in logs")
			break
		}

		if time.Since(lastProgressLog) >= 30*time.Second {
			sample := tail
			if len(sample) > 3 {
				sample = sample[len(sample)-3:]
			}
			t.Logf("waiting for Dragonwilds SteamCMD boot (state=%s last logs: %q)...", info.State, strings.Join(sample, " | "))
			lastProgressLog = time.Now()
		}
		time.Sleep(5 * time.Second)
	}

	if !booted {
		t.Logf("Dragonwilds container remained running throughout %s window without explicit ready log; proceeding with inspection, world import, and backup checks", steamTimeout)
	}

	// Verify live container inspection & log-parser player status.
	_, liveInfo, _, playerStatus, err := h.svc.GetInstanceStatus(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstanceStatus(dragonwilds): %v", err)
	}
	if liveInfo == nil || liveInfo.State != "running" {
		t.Fatalf("expected live running Dragonwilds container, got %+v", liveInfo)
	}
	if playerStatus == nil || playerStatus.Source != "log-parser" || playerStatus.Online != 0 {
		t.Fatalf("unexpected Dragonwilds player status: %+v", playerStatus)
	}

	// Verify .tar.zst backup and restore round-trip.
	verifyBackupAndRestoreRoundTrip(t, ctx, h, inst, "RSDragonwilds/Saved/SaveGames/realmkeep_smoke_sentinel.txt", nil)

	// Verify .sav world import.
	dwSaveZip := buildSmokeZip(t, map[string][]byte{
		"SmokeWorld.sav": []byte("RS-DRAGONWILDS-SMOKE-SAVE"),
	})
	importedInst, valRes, err := h.svc.ImportWorld(ctx, smokeActor, inst.ID, "dragonwilds_smoke.zip", bytes.NewReader(dwSaveZip))
	if err != nil {
		logs := tailContainerLogs(context.Background(), h.docker, inst.ID, 60)
		t.Fatalf("ImportWorld(dragonwilds) failed: %v\nLogs:\n%s", err, strings.Join(logs, "\n"))
	}
	if valRes == nil || !valRes.Valid || valRes.DetectedWorld != "SmokeWorld" {
		t.Fatalf("unexpected Dragonwilds ImportWorld result: %+v", valRes)
	}
	if !strings.Contains(importedInst.ConfigJSON, `"DefaultWorldName":"SmokeWorld"`) {
		t.Fatalf("expected DefaultWorldName=SmokeWorld in ConfigJSON, got %s", importedInst.ConfigJSON)
	}
	placedSav := filepath.Join(inst.DataDir, filepath.FromSlash(manifest.SaveImport.TargetSubdir), "SmokeWorld.sav")
	if _, err := os.Stat(placedSav); err != nil {
		t.Fatalf("expected imported SmokeWorld.sav at %s: %v", placedSav, err)
	}
	t.Logf("Dragonwilds ImportWorld verified: %s", placedSav)

	// Cleanly stop and remove the container.
	if err := h.svc.StopInstance(ctx, smokeActor, inst.ID, true); err != nil {
		t.Fatalf("StopInstance(dragonwilds): %v", err)
	}
	if err := h.svc.DeleteInstance(ctx, smokeActor, inst.ID, true); err != nil {
		t.Fatalf("DeleteInstance(dragonwilds): %v", err)
	}
}
