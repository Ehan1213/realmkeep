package docker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

type recordedCmd struct {
	WorkDir string
	Name    string
	Args    []string
}

type fakeCmdResponse struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Err      error
}

type fakeCmdRunner struct {
	mu      sync.Mutex
	calls   []recordedCmd
	handler func(ctx context.Context, workDir, name string, args ...string) fakeCmdResponse
	stream  func(ctx context.Context, workDir, name string, args ...string) (io.ReadCloser, error)
}

func (f *fakeCmdRunner) Run(ctx context.Context, workDir, name string, args ...string) ([]byte, []byte, int, error) {
	f.mu.Lock()
	cp := make([]string, len(args))
	copy(cp, args)
	f.calls = append(f.calls, recordedCmd{WorkDir: workDir, Name: name, Args: cp})
	h := f.handler
	f.mu.Unlock()

	if h != nil {
		resp := h(ctx, workDir, name, args...)
		return resp.Stdout, resp.Stderr, resp.ExitCode, resp.Err
	}
	return nil, nil, 0, nil
}

func (f *fakeCmdRunner) Stream(ctx context.Context, workDir, name string, args ...string) (io.ReadCloser, error) {
	f.mu.Lock()
	cp := make([]string, len(args))
	copy(cp, args)
	f.calls = append(f.calls, recordedCmd{WorkDir: workDir, Name: name, Args: cp})
	s := f.stream
	f.mu.Unlock()

	if s != nil {
		return s(ctx, workDir, name, args...)
	}
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeCmdRunner) allCalls() []recordedCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCmd, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestRunnerDeployLifecycleAndComposeBinary(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "mc-survival")
	inspectJSON := `{
		"Id": "abc123def456",
		"Name": "/realmkeep-mc-survival",
		"Image": "sha256:11112222",
		"Config": {"Image": "itzg/minecraft-server:latest"},
		"State": {
			"Status": "created",
			"ExitCode": 0,
			"OOMKilled": false,
			"StartedAt": "0001-01-01T00:00:00Z",
			"FinishedAt": "0001-01-01T00:00:00Z",
			"Health": {"Status": "starting"}
		}
	}`

	imageInspectJSON := `[{
		"Id": "sha256:11112222",
		"RepoDigests": ["itzg/minecraft-server@sha256:abcdef0123456789"]
	}]`

	fake := &fakeCmdRunner{
		handler: func(_ context.Context, _ string, name string, args ...string) fakeCmdResponse {
			if name == "docker" && len(args) == 2 && args[0] == "inspect" {
				if args[1] == "sha256:11112222" {
					return fakeCmdResponse{Stdout: []byte(imageInspectJSON)}
				}
				return fakeCmdResponse{Stdout: []byte(inspectJSON)}
			}
			return fakeCmdResponse{}
		},
	}

	r := &Runner{
		Cmd: fake,
	}

	composeYAML := []byte("services:\n  mc-survival:\n    image: itzg/minecraft-server:latest\n    container_name: realmkeep-mc-survival\n")
	info, err := r.Deploy(context.Background(), core.DeployRequest{
		InstanceID:  "inst-1",
		WorkDir:     workDir,
		ComposeYAML: composeYAML,
		Pull:        true,
	})
	if err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}

	// Verify compose.yml permissions and contents.
	composePath := filepath.Join(workDir, "compose.yml")
	st, err := os.Stat(composePath)
	if err != nil {
		t.Fatalf("stat compose.yml: %v", err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Fatalf("expected compose.yml mode 0640, got %o", st.Mode().Perm())
	}

	if info.ID != "abc123def456" || info.Name != "realmkeep-mc-survival" || info.State != "created" || info.Health != "starting" {
		t.Fatalf("unexpected ContainerInfo: %+v", info)
	}
	if info.Image != "itzg/minecraft-server:latest" || info.ImageDigest != "itzg/minecraft-server@sha256:abcdef0123456789" {
		t.Fatalf("unexpected image fields: %+v", info)
	}
	if !info.StartedAt.IsZero() || !info.FinishedAt.IsZero() {
		t.Fatalf("expected zero timestamps for 0001-01-01, got started=%v finished=%v", info.StartedAt, info.FinishedAt)
	}

	calls := fake.allCalls()
	if len(calls) != 4 {
		t.Fatalf("expected 4 commands (pull, up --no-start --force-recreate, inspect container, inspect image), got %d: %+v", len(calls), calls)
	}
	wantPull := []string{"compose", "-f", composePath, "-p", "realmkeep-inst-1", "pull"}
	if strings.Join(calls[0].Args, " ") != strings.Join(wantPull, " ") {
		t.Fatalf("unexpected pull args: %v", calls[0].Args)
	}
	wantUp := []string{"compose", "-f", composePath, "-p", "realmkeep-inst-1", "up", "--no-start", "--force-recreate"}
	if strings.Join(calls[1].Args, " ") != strings.Join(wantUp, " ") {
		t.Fatalf("unexpected up args: %v", calls[1].Args)
	}
	if strings.Join(calls[2].Args, " ") != "inspect realmkeep-mc-survival" {
		t.Fatalf("unexpected container inspect args: %v", calls[2].Args)
	}
	if strings.Join(calls[3].Args, " ") != "inspect sha256:11112222" {
		t.Fatalf("unexpected image inspect args: %v", calls[3].Args)
	}

	// Test Start, Stop, Restart, Remove with ComposeBinary fallback.
	r.ComposeBinary = "docker-compose"
	if err := r.Start(context.Background(), "inst-1"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if err := r.Stop(context.Background(), "inst-1", 15*time.Second); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := r.Restart(context.Background(), "inst-1", 10*time.Second); err != nil {
		t.Fatalf("Restart failed: %v", err)
	}
	if err := r.Remove(context.Background(), "inst-1", true); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}

	calls = fake.allCalls()
	if calls[4].Name != "docker-compose" || calls[4].Args[len(calls[4].Args)-1] != "start" {
		t.Fatalf("unexpected Start call: %+v", calls[4])
	}
	if strings.Join(calls[5].Args, " ") != fmt.Sprintf("-f %s -p realmkeep-inst-1 stop -t 15", composePath) {
		t.Fatalf("unexpected Stop args: %v", calls[5].Args)
	}
	if strings.Join(calls[6].Args, " ") != fmt.Sprintf("-f %s -p realmkeep-inst-1 restart -t 10", composePath) {
		t.Fatalf("unexpected Restart args: %v", calls[6].Args)
	}
	if strings.Join(calls[7].Args, " ") != fmt.Sprintf("-f %s -p realmkeep-inst-1 down -v", composePath) {
		t.Fatalf("unexpected Remove args: %v", calls[7].Args)
	}
}

func TestRunnerInspectFallbackAndArrayParsing(t *testing.T) {
	baseDir := t.TempDir()
	instDir := filepath.Join(baseDir, "inst-2")
	if err := os.MkdirAll(instDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "compose.yml"), []byte("services:\n  pal:\n    image: pal:latest\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	inspectArr := `[{
		"Id": "cid-999",
		"Name": "/realmkeep-inst-2-pal-1",
		"Image": "pal:latest",
		"Config": {"Image": ""},
		"State": {
			"Status": "exited",
			"ExitCode": 137,
			"OOMKilled": true,
			"StartedAt": "2026-01-01T10:00:00Z",
			"FinishedAt": "2026-01-01T10:05:00Z"
		}
	}]`

	fake := &fakeCmdRunner{
		handler: func(_ context.Context, _ string, name string, args ...string) fakeCmdResponse {
			if name == "docker" && args[0] == "inspect" && args[len(args)-1] == "realmkeep-inst-2" {
				return fakeCmdResponse{Stderr: []byte("No such object"), ExitCode: 1, Err: fmt.Errorf("exit 1")}
			}
			if name == "docker" && args[0] == "compose" && args[len(args)-1] == "-q" {
				return fakeCmdResponse{Stdout: []byte("cid-999\n")}
			}
			if name == "docker" && args[0] == "inspect" && args[len(args)-1] == "cid-999" {
				return fakeCmdResponse{Stdout: []byte(inspectArr)}
			}
			return fakeCmdResponse{}
		},
	}

	r := &Runner{
		BaseDataDir: baseDir,
		Cmd:         fake,
	}

	info, err := r.Inspect(context.Background(), "inst-2")
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if info.State != "exited" || info.ExitCode != 137 || !info.OOMKilled || info.Health != "none" || info.Image != "pal:latest" {
		t.Fatalf("unexpected inspect info: %+v", info)
	}
	if info.StartedAt.IsZero() || info.FinishedAt.IsZero() {
		t.Fatalf("expected parsed StartedAt and FinishedAt, got %+v", info)
	}
}

func TestRunnerStatsLogsExecAndPullImage(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "mc")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "compose.yml"), []byte("services:\n  minecraft:\n    image: itzg/minecraft-server:latest\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	fake := &fakeCmdRunner{
		handler: func(_ context.Context, _ string, name string, args ...string) fakeCmdResponse {
			if name == "docker" && len(args) > 0 && args[0] == "stats" {
				return fakeCmdResponse{Stdout: []byte(`{"CPUPerc":"42.50%","MemUsage":"1.5GiB / 4GiB"}` + "\n")}
			}
			if name == "docker" && len(args) > 0 && args[0] == "compose" && len(args) >= 7 && args[5] == "exec" {
				return fakeCmdResponse{Stdout: []byte("There are 2 of a max of 20 players online"), ExitCode: 0}
			}
			if name == "docker" && len(args) > 0 && args[0] == "pull" {
				return fakeCmdResponse{Stdout: []byte("Pull complete")}
			}
			if name == "docker" && len(args) > 0 && args[0] == "inspect" {
				return fakeCmdResponse{Stdout: []byte(`[{"Id":"sha256:abc","RepoDigests":["itzg/minecraft-server@sha256:deadbeef"]}]`)}
			}
			return fakeCmdResponse{}
		},
		stream: func(_ context.Context, _ string, _ string, _ ...string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("line1\nline2\n")), nil
		},
	}

	r := &Runner{
		WorkDirs: map[string]string{"inst-mc": workDir},
		Cmd:      fake,
	}

	stats, err := r.Stats(context.Background(), "inst-mc")
	if err != nil {
		t.Fatalf("Stats failed: %v", err)
	}
	if stats.CPUPercent != 42.5 || stats.MemoryUsageMB != 1536 || stats.MemoryLimitMB != 4096 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	since := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	rc, err := r.Logs(context.Background(), "inst-mc", core.LogOptions{
		Follow:     true,
		Tail:       50,
		Since:      since,
		Timestamps: true,
	})
	if err != nil {
		t.Fatalf("Logs failed: %v", err)
	}
	logBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	if string(logBytes) != "line1\nline2\n" {
		t.Fatalf("unexpected logs: %q", string(logBytes))
	}

	execRes, err := r.Exec(context.Background(), "inst-mc", []string{"rcon-cli", "list"})
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if execRes.ExitCode != 0 || !strings.Contains(execRes.Stdout, "2 of a max of 20") {
		t.Fatalf("unexpected execRes: %+v", execRes)
	}

	digest, err := r.PullImage(context.Background(), "itzg/minecraft-server:latest")
	if err != nil {
		t.Fatalf("PullImage failed: %v", err)
	}
	if digest != "itzg/minecraft-server@sha256:deadbeef" {
		t.Fatalf("unexpected digest: %q", digest)
	}

	calls := fake.allCalls()
	wantStats := []string{"stats", "--no-stream", "--format", "{{json .}}", "realmkeep-inst-mc"}
	if strings.Join(calls[0].Args, " ") != strings.Join(wantStats, " ") {
		t.Fatalf("unexpected stats args: %v", calls[0].Args)
	}
	logCall := calls[1]
	wantLogs := []string{"logs", "--follow", "--tail", "50", "--since", since.Format(time.RFC3339Nano), "--timestamps", "realmkeep-inst-mc"}
	if strings.Join(logCall.Args, " ") != strings.Join(wantLogs, " ") {
		t.Fatalf("unexpected logs args: %v", logCall.Args)
	}
	execCall := calls[2]
	wantExec := []string{"compose", "-f", filepath.Join(workDir, "compose.yml"), "-p", "realmkeep-inst-mc", "exec", "-T", "minecraft", "rcon-cli", "list"}
	if strings.Join(execCall.Args, " ") != strings.Join(wantExec, " ") {
		t.Fatalf("unexpected exec args: %v", execCall.Args)
	}
	inspectCall := calls[4]
	wantInspect := []string{"inspect", "itzg/minecraft-server:latest"}
	if strings.Join(inspectCall.Args, " ") != strings.Join(wantInspect, " ") {
		t.Fatalf("unexpected pull inspect args: %v", inspectCall.Args)
	}
}

func TestRunnerExecNonZeroLogsFallbackAndStableContainerName(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "mc-slug")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	composeYAML := "services:\n  mc-slug:\n    image: itzg/minecraft-server:latest\n    container_name: realmkeep-mc-slug\n"
	if err := os.WriteFile(filepath.Join(workDir, "compose.yml"), []byte(composeYAML), 0o640); err != nil {
		t.Fatal(err)
	}

	fake := &fakeCmdRunner{
		handler: func(_ context.Context, _ string, name string, args ...string) fakeCmdResponse {
			if name == "docker" && len(args) >= 6 && args[0] == "compose" && args[5] == "exec" {
				return fakeCmdResponse{
					Stdout:   []byte("partial output"),
					Stderr:   []byte("rcon connection refused"),
					ExitCode: 2,
					Err:      fmt.Errorf("exit status 2"),
				}
			}
			if name == "docker" && len(args) >= 6 && args[0] == "compose" && args[5] == "ps" {
				return fakeCmdResponse{Stdout: []byte("ephemeral-cid-42\n")}
			}
			if name == "docker" && len(args) == 2 && args[0] == "inspect" && args[1] == "realmkeep-mc-slug" {
				return fakeCmdResponse{Stderr: []byte("No such object"), ExitCode: 1, Err: fmt.Errorf("exit 1")}
			}
			if name == "docker" && len(args) == 2 && args[0] == "inspect" && args[1] == "ephemeral-cid-42" {
				return fakeCmdResponse{Stdout: []byte(`[{"Id":"ephemeral-cid-42","Name":"/realmkeep-mc-slug","Config":{"Image":"itzg/minecraft-server:latest"},"State":{"Status":"running"}}]`), ExitCode: 0}
			}
			return fakeCmdResponse{}
		},
		stream: func(_ context.Context, _ string, name string, args ...string) (io.ReadCloser, error) {
			if name == "docker" && len(args) >= 2 && args[0] == "logs" && args[len(args)-1] == "realmkeep-mc-slug" {
				return nil, fmt.Errorf("no such container")
			}
			if name == "docker" && len(args) >= 2 && args[0] == "logs" && args[len(args)-1] == "ephemeral-cid-42" {
				return io.NopCloser(strings.NewReader("fallback log line\n")), nil
			}
			return nil, fmt.Errorf("unexpected stream call: %s %v", name, args)
		},
	}

	r := &Runner{
		WorkDirs: map[string]string{"inst-mc": workDir},
		Cmd:      fake,
	}

	// Exec non-zero exit must return BOTH ExecResult and non-nil error.
	res, err := r.Exec(context.Background(), "inst-mc", []string{"rcon-cli", "save-all", "flush"})
	if err == nil {
		t.Fatalf("expected non-nil error for non-zero Exec exit code")
	}
	if res == nil || res.ExitCode != 2 || res.Stdout != "partial output" || res.Stderr != "rcon connection refused" {
		t.Fatalf("expected ExecResult populated on non-zero exit, got %+v", res)
	}

	// Inspect fallback must NOT overwrite the stable realmkeep-mc-slug container name.
	if _, err := r.Inspect(context.Background(), "inst-mc"); err != nil {
		t.Fatalf("Inspect fallback failed: %v", err)
	}
	if got := r.targetContainer("inst-mc", workDir); got != "realmkeep-mc-slug" {
		t.Fatalf("targetContainer was clobbered by ephemeral ID: got %q, want realmkeep-mc-slug", got)
	}

	// Logs must fall back to composeContainerID when docker logs <name> fails.
	rc, err := r.Logs(context.Background(), "inst-mc", core.LogOptions{Tail: 20})
	if err != nil {
		t.Fatalf("Logs fallback failed: %v", err)
	}
	out, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read fallback logs: %v", err)
	}
	if string(out) != "fallback log line\n" {
		t.Fatalf("unexpected fallback logs: %q", string(out))
	}
}

func buildDummyGameBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "dummy-game")
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	cmd := exec.Command(goBin, "build", "-o", binPath, "../../dev/dummy-game")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build dummy-game: %v\n%s", err, string(out))
	}
	return binPath
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestProcessSimRunnerLifecycleAndLogs(t *testing.T) {
	binPath := buildDummyGameBinary(t)
	sim := NewProcessSimRunner(binPath)

	port := freeTCPPort(t)
	workDir := t.TempDir()
	dataDir := filepath.Join(workDir, "data")

	composeYAML := fmt.Sprintf(`services:
  sim-test:
    image: realmkeep/dummy-game:dev
    container_name: realmkeep-sim-test
    restart: "no"
    ports:
      - "127.0.0.1:%d:8212/tcp"
    environment:
      PUID: "1000"
      PGID: "1000"
      SIM_DATA_DIR: "/data"
      SIM_SERVER_NAME: "unit-sim"
      FAKE_RAM_MB: "8"
      ADMIN_PASSWORD: "secret"
    volumes:
      - "%s:/data"
    mem_limit: "64m"
`, port, dataDir)

	ctx := context.Background()
	info, err := sim.Deploy(ctx, core.DeployRequest{
		InstanceID:  "sim-1",
		WorkDir:     workDir,
		ComposeYAML: []byte(composeYAML),
	})
	if err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}
	if info.State != "created" || info.Name != "realmkeep-sim-test" {
		t.Fatalf("unexpected initial info: %+v", info)
	}

	if err := sim.Start(ctx, "sim-1"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		_ = sim.Stop(context.Background(), "sim-1", 2*time.Second)
	})

	// Poll Inspect until healthy.
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err = sim.Inspect(ctx, "sim-1")
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		if info.State == "running" && info.Health == "healthy" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for dummy-game healthy state; last=%+v", info)
		}
		time.Sleep(50 * time.Millisecond)
	}

	stats, err := sim.Stats(ctx, "sim-1")
	if err != nil {
		t.Fatalf("Stats failed: %v", err)
	}
	if stats.MemoryUsageMB != 8 || stats.MemoryLimitMB != 64 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	execRes, err := sim.Exec(ctx, "sim-1", []string{"--healthcheck"})
	if err != nil {
		t.Fatalf("Exec --healthcheck failed: %v", err)
	}
	if execRes.ExitCode != 0 {
		t.Fatalf("expected --healthcheck exit 0, got %d", execRes.ExitCode)
	}

	// Verify data volume extracted & populated by dummy-game.
	if _, err := os.Stat(filepath.Join(dataDir, "steamapps", "appmanifest_2394010.acf")); err != nil {
		t.Fatalf("expected appmanifest inside host dataDir: %v", err)
	}

	// Stream live logs while triggering a player join.
	logCtx, logCancel := context.WithCancel(ctx)
	defer logCancel()
	rc, err := sim.Logs(logCtx, "sim-1", core.LogOptions{Follow: true, Tail: 10})
	if err != nil {
		t.Fatalf("Logs failed: %v", err)
	}
	defer rc.Close()

	joinedCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(rc)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, "LogNet: Join succeeded: Alice") {
				joinedCh <- line
				return
			}
		}
	}()

	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/sim/join?name=Alice", port), "application/json", nil)
	if err != nil {
		t.Fatalf("POST /sim/join failed: %v", err)
	}
	_ = resp.Body.Close()

	select {
	case line := <-joinedCh:
		if !strings.Contains(line, "Alice") {
			t.Fatalf("unexpected log line: %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for streamed join log line")
	}
	logCancel()

	if err := sim.Stop(ctx, "sim-1", 3*time.Second); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	stoppedInfo, err := sim.Inspect(ctx, "sim-1")
	if err != nil {
		t.Fatalf("Inspect after Stop failed: %v", err)
	}
	if stoppedInfo.State != "exited" || stoppedInfo.ExitCode != 0 || stoppedInfo.OOMKilled {
		t.Fatalf("unexpected stopped info: %+v", stoppedInfo)
	}
}

func TestProcessSimRunnerStartupCrashOOM(t *testing.T) {
	binPath := buildDummyGameBinary(t)
	sim := NewProcessSimRunner(binPath)

	port := freeTCPPort(t)
	workDir := t.TempDir()
	dataDir := filepath.Join(workDir, "data")

	composeYAML := fmt.Sprintf(`services:
  sim-oom:
    image: realmkeep/dummy-game:dev
    container_name: realmkeep-sim-oom
    ports:
      - "127.0.0.1:%d:8212/tcp"
    environment:
      SIM_DATA_DIR: "/data"
      SIM_CRASH_ON_START: "true"
      SIM_CRASH_EXIT_CODE: "137"
      SIM_CRASH_REASON: "oom"
    volumes:
      - "%s:/data"
`, port, dataDir)

	ctx := context.Background()
	if _, err := sim.Deploy(ctx, core.DeployRequest{
		InstanceID:  "sim-oom",
		WorkDir:     workDir,
		ComposeYAML: []byte(composeYAML),
	}); err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}

	if err := sim.Start(ctx, "sim-oom"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var info *core.ContainerInfo
	for {
		var err error
		info, err = sim.Inspect(ctx, "sim-oom")
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		if info.State == "exited" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for crash exit; last=%+v", info)
		}
		time.Sleep(30 * time.Millisecond)
	}

	if info.ExitCode != 137 || !info.OOMKilled || info.Health != "none" {
		t.Fatalf("expected exit 137 and OOMKilled=true, got %+v", info)
	}

	rc, err := sim.Logs(ctx, "sim-oom", core.LogOptions{Follow: false})
	if err != nil {
		t.Fatalf("Logs failed: %v", err)
	}
	raw, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !strings.Contains(string(raw), "Out of memory") {
		t.Fatalf("expected OOM crash log, got %q", string(raw))
	}
}

func TestExecCmdRunnerRunAndStream(t *testing.T) {
	r := &ExecCmdRunner{}
	stdout, stderr, code, err := r.Run(context.Background(), "", "sh", "-c", "printf 'out'; printf 'err' >&2; exit 3")
	if err == nil || code != 3 {
		t.Fatalf("expected exit 3, got code=%d err=%v", code, err)
	}
	if string(stdout) != "out" || string(stderr) != "err" {
		t.Fatalf("unexpected outputs: stdout=%q stderr=%q", string(stdout), string(stderr))
	}

	rc, err := r.Stream(context.Background(), "", "sh", "-c", "printf 'stream-line\\n'")
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if string(data) != "stream-line\n" {
		t.Fatalf("unexpected streamed data: %q", string(data))
	}
}

func TestProcessSimRunnerStartingDelayRestartRemoveAndPull(t *testing.T) {
	binPath := buildDummyGameBinary(t)
	sim := NewProcessSimRunner(binPath)

	port := freeTCPPort(t)
	workDir := t.TempDir()
	dataDir := filepath.Join(workDir, "data")

	composeYAML := fmt.Sprintf(`services:
  sim-delay:
    image: realmkeep/dummy-game:dev
    container_name: realmkeep-sim-delay
    ports:
      - "127.0.0.1:%d:8212/tcp"
    environment:
      - SIM_DATA_DIR=/data
      - SIM_STARTUP_DELAY_MS=350
    volumes:
      - "%s:/data"
`, port, dataDir)

	ctx := context.Background()
	digest, err := sim.PullImage(ctx, "realmkeep/dummy-game:dev")
	if err != nil {
		t.Fatalf("PullImage failed: %v", err)
	}
	if !strings.HasPrefix(digest, "realmkeep/dummy-game:dev@sha256:") {
		t.Fatalf("unexpected PullImage digest: %q", digest)
	}

	if _, err := sim.Deploy(ctx, core.DeployRequest{
		InstanceID:  "sim-delay",
		WorkDir:     workDir,
		ComposeYAML: []byte(composeYAML),
	}); err != nil {
		t.Fatalf("Deploy failed: %v", err)
	}
	t.Cleanup(func() {
		_ = sim.Remove(context.Background(), "sim-delay", false)
	})

	if err := sim.Start(ctx, "sim-delay"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Immediately inspect: should be running & starting before 350ms delay completes.
	info, err := sim.Inspect(ctx, "sim-delay")
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if info.State != "running" || info.Health != "starting" {
		t.Fatalf("expected State=running, Health=starting during startup delay, got %+v", info)
	}

	// Wait for healthy.
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err = sim.Inspect(ctx, "sim-delay")
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		if info.Health == "healthy" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for healthy; last=%+v", info)
		}
		time.Sleep(40 * time.Millisecond)
	}

	// Restart and ensure it comes back healthy.
	if err := sim.Restart(ctx, "sim-delay", 2*time.Second); err != nil {
		t.Fatalf("Restart failed: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		info, err = sim.Inspect(ctx, "sim-delay")
		if err != nil {
			t.Fatalf("Inspect after restart failed: %v", err)
		}
		if info.State == "running" && info.Health == "healthy" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for healthy after restart; last=%+v", info)
		}
		time.Sleep(40 * time.Millisecond)
	}

	if err := sim.Remove(ctx, "sim-delay", false); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	if _, err := sim.Inspect(ctx, "sim-delay"); err == nil {
		t.Fatalf("expected NotFound after Remove")
	}
}

func TestRunnerSetWorkDirsFromInstancesAndBaseDirScan(t *testing.T) {
	baseDataPath := t.TempDir()
	slugWorkDir := filepath.Join(baseDataPath, "mc-survival")
	instDataDir := filepath.Join(slugWorkDir, "data")
	if err := os.MkdirAll(instDataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(slugWorkDir, "compose.yml")
	composeYAML := []byte("services:\n  mc-survival:\n    image: itzg/minecraft-server:latest\n    container_name: realmkeep-mc-survival\n")
	if err := os.WriteFile(composePath, composeYAML, 0o640); err != nil {
		t.Fatal(err)
	}

	inspectJSON := `{
		"Id": "ctr-uuid-123",
		"Name": "/realmkeep-mc-survival",
		"Config": {"Image": "itzg/minecraft-server:latest"},
		"State": {"Status": "running", "ExitCode": 0, "OOMKilled": false}
	}`

	fake := &fakeCmdRunner{
		handler: func(_ context.Context, _ string, name string, args ...string) fakeCmdResponse {
			if name == "docker" && len(args) > 0 && args[0] == "inspect" {
				return fakeCmdResponse{Stdout: []byte(inspectJSON)}
			}
			return fakeCmdResponse{}
		},
	}

	// Brand-new Runner simulating daemon restart / separate CLI invocation.
	r := &Runner{Cmd: fake}
	r.SetWorkDirsFromInstances([]core.Instance{
		{ID: "uuid-123", Slug: "mc-survival", DataDir: instDataDir},
	})

	ctx := context.Background()
	if err := r.Start(ctx, "uuid-123"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if err := r.Stop(ctx, "uuid-123", 5*time.Second); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	info, err := r.Inspect(ctx, "uuid-123")
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if info.ID != "ctr-uuid-123" || info.Name != "realmkeep-mc-survival" || info.State != "running" {
		t.Fatalf("unexpected Inspect info: %+v", info)
	}

	calls := fake.allCalls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 calls, got %d: %+v", len(calls), calls)
	}
	if calls[0].WorkDir != slugWorkDir || calls[0].Args[2] != composePath {
		t.Fatalf("expected Start to use %s / %s, got workDir=%s args=%v", slugWorkDir, composePath, calls[0].WorkDir, calls[0].Args)
	}
	if calls[1].WorkDir != slugWorkDir || calls[1].Args[2] != composePath {
		t.Fatalf("expected Stop to use %s / %s, got workDir=%s args=%v", slugWorkDir, composePath, calls[1].WorkDir, calls[1].Args)
	}
	if calls[2].Args[len(calls[2].Args)-1] != "realmkeep-mc-survival" {
		t.Fatalf("expected Inspect target realmkeep-mc-survival, got args=%v", calls[2].Args)
	}

	// Also verify BaseDataDir subdirectory scan fallback when container_name matches realmkeep-<instanceID>.
	scanDir := t.TempDir()
	otherSlugDir := filepath.Join(scanDir, "custom-slug")
	if err := os.MkdirAll(otherSlugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scanComposePath := filepath.Join(otherSlugDir, "compose.yml")
	if err := os.WriteFile(scanComposePath, []byte("services:\n  svc:\n    image: alpine:latest\n    container_name: realmkeep-inst-scan\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	fake2 := &fakeCmdRunner{}
	r2 := &Runner{BaseDataDir: scanDir, Cmd: fake2}
	if err := r2.Start(ctx, "inst-scan"); err != nil {
		t.Fatalf("BaseDataDir scan Start failed: %v", err)
	}
	scanCalls := fake2.allCalls()
	if len(scanCalls) != 1 || scanCalls[0].WorkDir != otherSlugDir || scanCalls[0].Args[2] != scanComposePath {
		t.Fatalf("expected BaseDataDir scan to resolve %s, got %+v", scanComposePath, scanCalls)
	}

	// Verify BaseDataDir scan also matches compose.yml labels (realmkeep.instance_id).
	labelDir := filepath.Join(scanDir, "labeled-slug")
	if err := os.MkdirAll(labelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	labelComposePath := filepath.Join(labelDir, "compose.yml")
	if err := os.WriteFile(labelComposePath, []byte("services:\n  game:\n    image: alpine:latest\n    labels:\n      realmkeep.instance_id: inst-labeled\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	fake3 := &fakeCmdRunner{}
	r3 := &Runner{BaseDataDir: scanDir, Cmd: fake3}
	if err := r3.Start(ctx, "inst-labeled"); err != nil {
		t.Fatalf("BaseDataDir label scan Start failed: %v", err)
	}
	labelCalls := fake3.allCalls()
	if len(labelCalls) != 1 || labelCalls[0].WorkDir != labelDir || labelCalls[0].Args[2] != labelComposePath {
		t.Fatalf("expected BaseDataDir label scan to resolve %s, got %+v", labelComposePath, labelCalls)
	}
}

func TestProcessSimRunnerSetWorkDirsFromInstances(t *testing.T) {
	binPath := buildDummyGameBinary(t)
	port := freeTCPPort(t)
	baseDataPath := t.TempDir()
	slugWorkDir := filepath.Join(baseDataPath, "dummy-slug")
	instDataDir := filepath.Join(slugWorkDir, "data")

	composeYAML := fmt.Sprintf(`services:
  dummy-slug:
    image: realmkeep/dummy-game:dev
    container_name: realmkeep-dummy-slug
    ports:
      - "127.0.0.1:%d:8212/tcp"
    environment:
      SIM_DATA_DIR: "/data"
      SIM_SERVER_NAME: "restarted-sim"
    volumes:
      - "%s:/data"
`, port, instDataDir)

	ctx := context.Background()
	sim1 := NewProcessSimRunner(binPath)
	if _, err := sim1.Deploy(ctx, core.DeployRequest{
		InstanceID:  "inst-uuid-9",
		WorkDir:     slugWorkDir,
		ComposeYAML: []byte(composeYAML),
	}); err != nil {
		t.Fatalf("initial Deploy failed: %v", err)
	}

	// Simulate fresh ProcessSimRunner after daemon restart / CLI subcommand.
	sim2 := NewProcessSimRunner(binPath)
	sim2.SetWorkDirsFromInstances([]core.Instance{
		{ID: "inst-uuid-9", Slug: "dummy-slug", DataDir: instDataDir},
	})

	if err := sim2.Start(ctx, "inst-uuid-9"); err != nil {
		t.Fatalf("Start on fresh ProcessSimRunner failed: %v", err)
	}
	t.Cleanup(func() {
		_ = sim2.Stop(context.Background(), "inst-uuid-9", 2*time.Second)
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := sim2.Inspect(ctx, "inst-uuid-9")
		if err != nil {
			t.Fatalf("Inspect failed: %v", err)
		}
		if info.State == "running" && info.Health == "healthy" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for healthy state; last=%+v", info)
		}
		time.Sleep(40 * time.Millisecond)
	}

	if err := sim2.Stop(ctx, "inst-uuid-9", 3*time.Second); err != nil {
		t.Fatalf("Stop on fresh ProcessSimRunner failed: %v", err)
	}
}
