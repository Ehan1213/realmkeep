package docker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"gopkg.in/yaml.v3"
)

// ProcessSimRunner implements core.DockerRunner by parsing compose.yml and running
// a local dummy-game binary as a real OS subprocess without a Docker daemon.
type ProcessSimRunner struct {
	BinaryPath         string
	HTTPClient         *http.Client
	DefaultImageDigest string
	BaseDataDir        string
	WorkDirs           map[string]string
	ExecHandler        func(ctx context.Context, instanceID string, cmd []string) (*core.ExecResult, error)

	mu        sync.Mutex
	instances map[string]*simInstance
}

// Compile-time check that ProcessSimRunner satisfies core.DockerRunner.
var _ core.DockerRunner = (*ProcessSimRunner)(nil)

// NewProcessSimRunner constructs a ProcessSimRunner targeting binaryPath.
func NewProcessSimRunner(binaryPath string) *ProcessSimRunner {
	return &ProcessSimRunner{
		BinaryPath: binaryPath,
		HTTPClient: &http.Client{Timeout: 800 * time.Millisecond},
		WorkDirs:   make(map[string]string),
		instances:  make(map[string]*simInstance),
	}
}

// SetWorkDir registers the working directory containing compose.yml for an instance.
func (r *ProcessSimRunner) SetWorkDir(instanceID, workDir string) {
	id := strings.TrimSpace(instanceID)
	dir := strings.TrimSpace(workDir)
	if id == "" || dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.WorkDirs == nil {
		r.WorkDirs = make(map[string]string)
	}
	r.WorkDirs[id] = filepath.Clean(dir)
}

// SetWorkDirsFromInstances registers compose working directories (filepath.Dir(inst.DataDir))
// for persisted instances across daemon restarts or CLI invocations.
func (r *ProcessSimRunner) SetWorkDirsFromInstances(instances []core.Instance) {
	for _, inst := range instances {
		id := strings.TrimSpace(inst.ID)
		dataDir := strings.TrimSpace(inst.DataDir)
		if id == "" || dataDir == "" {
			continue
		}
		r.SetWorkDir(id, filepath.Dir(filepath.Clean(dataDir)))
	}
}

type simSpec struct {
	ServiceName   string
	ContainerName string
	Image         string
	DataDir       string
	Env           map[string]string
	HTTPPort      int
	BindAddr      string
	MemLimitMB    int64
}

type simInstance struct {
	mu          sync.Mutex
	id          string
	workDir     string
	spec        simSpec
	imageDigest string
	state       string // "created", "running", "exited"
	exitCode    int
	oomKilled   bool
	startedAt   time.Time
	finishedAt  time.Time
	cmd         *exec.Cmd
	doneCh      chan struct{}
	logs        *simLogBuffer
}

type simLogLine struct {
	ts   time.Time
	text string
}

type simLogBuffer struct {
	mu     sync.Mutex
	lines  []simLogLine
	closed bool
	notify chan struct{}
}

func newSimLogBuffer() *simLogBuffer {
	return &simLogBuffer{
		closed: true,
		notify: make(chan struct{}),
	}
}

func (b *simLogBuffer) reopen() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = false
	close(b.notify)
	b.notify = make(chan struct{})
}

func (b *simLogBuffer) append(ts time.Time, line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines = append(b.lines, simLogLine{ts: ts, text: line})
	close(b.notify)
	b.notify = make(chan struct{})
}

func (b *simLogBuffer) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.notify)
		b.notify = make(chan struct{})
	}
}

func (b *simLogBuffer) openReader(ctx context.Context, opts core.LogOptions) io.ReadCloser {
	b.mu.Lock()
	startIdx := 0
	if !opts.Since.IsZero() {
		for startIdx < len(b.lines) && b.lines[startIdx].ts.Before(opts.Since) {
			startIdx++
		}
	}
	if opts.Tail > 0 && len(b.lines)-startIdx > opts.Tail {
		startIdx = len(b.lines) - opts.Tail
	}
	b.mu.Unlock()

	return &simLogReader{
		ctx:        ctx,
		buf:        b,
		cursor:     startIdx,
		follow:     opts.Follow,
		timestamps: opts.Timestamps,
		closeCh:    make(chan struct{}),
	}
}

type simLogReader struct {
	ctx        context.Context
	buf        *simLogBuffer
	cursor     int
	follow     bool
	timestamps bool
	pending    []byte
	closeOnce  sync.Once
	closeCh    chan struct{}
}

func (r *simLogReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		select {
		case <-r.closeCh:
			return 0, io.EOF
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		default:
		}

		r.buf.mu.Lock()
		if r.cursor < len(r.buf.lines) {
			line := r.buf.lines[r.cursor]
			r.cursor++
			r.buf.mu.Unlock()
			if r.timestamps {
				r.pending = []byte(line.ts.UTC().Format(time.RFC3339Nano) + " " + line.text + "\n")
			} else {
				r.pending = []byte(line.text + "\n")
			}
			break
		}
		closed := r.buf.closed
		ch := r.buf.notify
		r.buf.mu.Unlock()

		if !r.follow || closed {
			return 0, io.EOF
		}

		select {
		case <-ch:
		case <-r.closeCh:
			return 0, io.EOF
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}

	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *simLogReader) Close() error {
	r.closeOnce.Do(func() {
		close(r.closeCh)
	})
	return nil
}

// Deploy writes compose.yml, parses env/ports/volumes, and registers the simulated container.
func (r *ProcessSimRunner) Deploy(ctx context.Context, req core.DeployRequest) (*core.ContainerInfo, error) {
	if strings.TrimSpace(req.InstanceID) == "" {
		return nil, fmt.Errorf("%w: instance_id is required", core.ErrInvalidInput)
	}
	if strings.TrimSpace(req.WorkDir) == "" {
		return nil, fmt.Errorf("%w: work_dir is required", core.ErrInvalidInput)
	}
	if len(req.ComposeYAML) == 0 {
		return nil, fmt.Errorf("%w: compose_yaml is required", core.ErrInvalidInput)
	}

	if err := os.MkdirAll(req.WorkDir, 0o755); err != nil {
		return nil, fmt.Errorf("create workdir %s: %w", req.WorkDir, err)
	}
	composePath := filepath.Join(req.WorkDir, "compose.yml")
	if err := os.WriteFile(composePath, req.ComposeYAML, 0o640); err != nil {
		return nil, fmt.Errorf("write compose.yml: %w", err)
	}

	spec, err := parseSimCompose(req.ComposeYAML, req.WorkDir, req.InstanceID)
	if err != nil {
		return nil, err
	}
	if spec.DataDir != "" {
		if err := os.MkdirAll(spec.DataDir, 0o755); err != nil {
			return nil, fmt.Errorf("create data dir %s: %w", spec.DataDir, err)
		}
	}

	r.mu.Lock()
	if r.instances == nil {
		r.instances = make(map[string]*simInstance)
	}
	existing := r.instances[req.InstanceID]
	r.mu.Unlock()

	if existing != nil {
		_ = r.stopInstance(ctx, existing, 3*time.Second)
	}

	digest := r.DefaultImageDigest
	if digest == "" && spec.Image != "" {
		if strings.Contains(spec.Image, "@sha256:") {
			digest = spec.Image
		} else {
			digest = spec.Image + "@sha256:" + strings.Repeat("0", 64)
		}
	}

	inst := &simInstance{
		id:          req.InstanceID,
		workDir:     req.WorkDir,
		spec:        spec,
		imageDigest: digest,
		state:       "created",
		logs:        newSimLogBuffer(),
	}

	r.mu.Lock()
	if r.instances == nil {
		r.instances = make(map[string]*simInstance)
	}
	if r.WorkDirs == nil {
		r.WorkDirs = make(map[string]string)
	}
	r.WorkDirs[req.InstanceID] = filepath.Clean(req.WorkDir)
	r.instances[req.InstanceID] = inst
	r.mu.Unlock()

	return r.inspectInstance(inst), nil
}

// Start launches the configured dummy-game binary subprocess for instanceID.
func (r *ProcessSimRunner) Start(_ context.Context, instanceID string) error {
	if strings.TrimSpace(r.BinaryPath) == "" {
		return fmt.Errorf("%w: ProcessSimRunner.BinaryPath is empty", core.ErrInvalidInput)
	}

	inst, err := r.getInstance(instanceID)
	if err != nil {
		return err
	}

	inst.mu.Lock()
	if inst.state == "running" {
		inst.mu.Unlock()
		return nil
	}

	spec := inst.spec
	workDir := inst.workDir
	if spec.DataDir != "" {
		if err := os.MkdirAll(spec.DataDir, 0o755); err != nil {
			inst.mu.Unlock()
			return fmt.Errorf("create data dir %s: %w", spec.DataDir, err)
		}
	}

	cmd := exec.Command(r.BinaryPath)
	cmd.Dir = workDir
	cmd.Env = buildSimProcessEnv(spec)

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		inst.mu.Unlock()
		_ = pr.Close()
		_ = pw.Close()
		return fmt.Errorf("start dummy-game process: %w", err)
	}

	doneCh := make(chan struct{})
	inst.logs.reopen()
	inst.cmd = cmd
	inst.doneCh = doneCh
	inst.state = "running"
	inst.exitCode = 0
	inst.oomKilled = false
	inst.startedAt = time.Now().UTC()
	inst.finishedAt = time.Time{}
	inst.mu.Unlock()

	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			inst.logs.append(time.Now().UTC(), scanner.Text())
		}
	}()

	go func() {
		waitErr := cmd.Wait()
		_ = pw.Close()
		<-scanDone
		_ = pr.Close()
		inst.logs.close()

		code := extractProcessExitCode(waitErr)

		inst.mu.Lock()
		inst.state = "exited"
		inst.exitCode = code
		inst.oomKilled = (code == 137)
		inst.finishedAt = time.Now().UTC()
		inst.cmd = nil
		inst.mu.Unlock()

		close(doneCh)
	}()

	return nil
}

// Stop sends SIGTERM to the running subprocess and escalates to SIGKILL after timeout.
func (r *ProcessSimRunner) Stop(ctx context.Context, instanceID string, timeout time.Duration) error {
	inst, err := r.getInstance(instanceID)
	if err != nil {
		return err
	}
	return r.stopInstance(ctx, inst, timeout)
}

func (r *ProcessSimRunner) stopInstance(ctx context.Context, inst *simInstance, timeout time.Duration) error {
	inst.mu.Lock()
	if inst.state != "running" || inst.cmd == nil || inst.cmd.Process == nil {
		inst.mu.Unlock()
		return nil
	}
	proc := inst.cmd.Process
	doneCh := inst.doneCh
	inst.mu.Unlock()

	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	_ = proc.Signal(syscall.SIGTERM)

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-doneCh:
		return nil
	case <-timer.C:
		_ = proc.Signal(syscall.SIGKILL)
		<-doneCh
		return nil
	case <-ctx.Done():
		_ = proc.Signal(syscall.SIGKILL)
		<-doneCh
		return ctx.Err()
	}
}

// Restart stops and restarts the subprocess.
func (r *ProcessSimRunner) Restart(ctx context.Context, instanceID string, timeout time.Duration) error {
	if err := r.Stop(ctx, instanceID, timeout); err != nil {
		return err
	}
	return r.Start(ctx, instanceID)
}

// Remove stops the subprocess if running and deletes its state from the runner.
func (r *ProcessSimRunner) Remove(ctx context.Context, instanceID string, _ bool) error {
	inst, err := r.getInstance(instanceID)
	if err != nil {
		return err
	}
	_ = r.stopInstance(ctx, inst, 5*time.Second)

	r.mu.Lock()
	delete(r.instances, instanceID)
	delete(r.WorkDirs, instanceID)
	r.mu.Unlock()
	return nil
}

// Inspect returns current process lifecycle state and polls /healthz when running.
func (r *ProcessSimRunner) Inspect(_ context.Context, instanceID string) (*core.ContainerInfo, error) {
	inst, err := r.getInstance(instanceID)
	if err != nil {
		return nil, err
	}
	return r.inspectInstance(inst), nil
}

func (r *ProcessSimRunner) inspectInstance(inst *simInstance) *core.ContainerInfo {
	inst.mu.Lock()
	info := &core.ContainerInfo{
		ID:          "sim-" + inst.id,
		Name:        inst.spec.ContainerName,
		Image:       inst.spec.Image,
		ImageDigest: inst.imageDigest,
		State:       inst.state,
		ExitCode:    inst.exitCode,
		OOMKilled:   inst.oomKilled,
		StartedAt:   inst.startedAt,
		FinishedAt:  inst.finishedAt,
		Health:      "none",
	}
	httpPort := inst.spec.HTTPPort
	inst.mu.Unlock()

	if info.State == "running" {
		if httpPort > 0 {
			info.Health = r.probeHealth(httpPort)
		} else {
			info.Health = "healthy"
		}
	}
	return info
}

func (r *ProcessSimRunner) probeHealth(port int) string {
	client := r.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 800 * time.Millisecond}
	}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return "starting"
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return "healthy"
	}
	return "starting"
}

// Stats returns simulated memory usage and limits from the parsed compose specification.
func (r *ProcessSimRunner) Stats(_ context.Context, instanceID string) (*core.ContainerStats, error) {
	inst, err := r.getInstance(instanceID)
	if err != nil {
		return nil, err
	}

	inst.mu.Lock()
	running := inst.state == "running"
	limitMB := inst.spec.MemLimitMB
	fakeRAMRaw := inst.spec.Env["FAKE_RAM_MB"]
	inst.mu.Unlock()

	if !running {
		return &core.ContainerStats{MemoryLimitMB: limitMB}, nil
	}

	usageMB := int64(16)
	if n, err := strconv.ParseInt(strings.TrimSpace(fakeRAMRaw), 10, 64); err == nil && n > 0 {
		usageMB = n
	}

	return &core.ContainerStats{
		CPUPercent:    0.5,
		MemoryUsageMB: usageMB,
		MemoryLimitMB: limitMB,
	}, nil
}

// Logs streams captured stdout/stderr lines from the subprocess.
func (r *ProcessSimRunner) Logs(ctx context.Context, instanceID string, opts core.LogOptions) (io.ReadCloser, error) {
	inst, err := r.getInstance(instanceID)
	if err != nil {
		return nil, err
	}
	return inst.logs.openReader(ctx, opts), nil
}

// Exec executes a command against the simulated instance.
func (r *ProcessSimRunner) Exec(ctx context.Context, instanceID string, cmd []string) (*core.ExecResult, error) {
	if len(cmd) == 0 {
		return nil, fmt.Errorf("%w: exec command cannot be empty", core.ErrInvalidInput)
	}
	inst, err := r.getInstance(instanceID)
	if err != nil {
		return nil, err
	}
	if r.ExecHandler != nil {
		return r.ExecHandler(ctx, instanceID, cmd)
	}

	inst.mu.Lock()
	spec := inst.spec
	workDir := inst.workDir
	inst.mu.Unlock()

	bin := cmd[0]
	args := cmd[1:]
	if bin == "--healthcheck" && r.BinaryPath != "" {
		bin = r.BinaryPath
		args = cmd
	}

	c := exec.CommandContext(ctx, bin, args...)
	c.Dir = workDir
	c.Env = buildSimProcessEnv(spec)
	var outBuf, errBuf bytes.Buffer
	c.Stdout = &outBuf
	c.Stderr = &errBuf
	runErr := c.Run()
	code := extractProcessExitCode(runErr)
	if runErr != nil && code < 0 {
		return nil, runErr
	}
	return &core.ExecResult{
		ExitCode: code,
		Stdout:   outBuf.String(),
		Stderr:   errBuf.String(),
	}, nil
}

// PullImage returns a deterministic digest for image without contacting a Docker registry.
func (r *ProcessSimRunner) PullImage(_ context.Context, image string) (string, error) {
	img := strings.TrimSpace(image)
	if img == "" {
		return "", fmt.Errorf("%w: image is required", core.ErrInvalidInput)
	}
	if r.DefaultImageDigest != "" {
		return r.DefaultImageDigest, nil
	}
	if strings.Contains(img, "@sha256:") {
		return img, nil
	}
	return img + "@sha256:" + strings.Repeat("0", 64), nil
}

func (r *ProcessSimRunner) getInstance(instanceID string) (*simInstance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instance_id is required", core.ErrInvalidInput)
	}
	r.mu.Lock()
	inst := r.instances[instanceID]
	workDir := ""
	if r.WorkDirs != nil {
		workDir = r.WorkDirs[instanceID]
	}
	baseDir := r.BaseDataDir
	r.mu.Unlock()

	if inst != nil {
		return inst, nil
	}

	if workDir == "" && baseDir != "" {
		candidate := filepath.Join(baseDir, instanceID)
		if _, err := os.Stat(filepath.Join(candidate, "compose.yml")); err == nil {
			workDir = candidate
		} else if matched := findComposeWorkDir(baseDir, instanceID); matched != "" {
			workDir = matched
		}
	}

	if workDir != "" {
		composePath := filepath.Join(workDir, "compose.yml")
		if raw, err := os.ReadFile(composePath); err == nil {
			spec, parseErr := parseSimCompose(raw, workDir, instanceID)
			if parseErr != nil {
				return nil, parseErr
			}
			digest := r.DefaultImageDigest
			if digest == "" && spec.Image != "" {
				if strings.Contains(spec.Image, "@sha256:") {
					digest = spec.Image
				} else {
					digest = spec.Image + "@sha256:" + strings.Repeat("0", 64)
				}
			}
			loaded := &simInstance{
				id:          instanceID,
				workDir:     workDir,
				spec:        spec,
				imageDigest: digest,
				state:       "created",
				logs:        newSimLogBuffer(),
			}
			r.mu.Lock()
			if existing := r.instances[instanceID]; existing != nil {
				r.mu.Unlock()
				return existing, nil
			}
			if r.instances == nil {
				r.instances = make(map[string]*simInstance)
			}
			if r.WorkDirs == nil {
				r.WorkDirs = make(map[string]string)
			}
			r.WorkDirs[instanceID] = workDir
			r.instances[instanceID] = loaded
			r.mu.Unlock()
			return loaded, nil
		}
	}

	return nil, fmt.Errorf("%w: simulated instance %q not found", core.ErrNotFound, instanceID)
}

type simComposeFile struct {
	Services map[string]simComposeService `yaml:"services"`
}

type simComposeService struct {
	Image         string   `yaml:"image"`
	ContainerName string   `yaml:"container_name"`
	Ports         []string `yaml:"ports"`
	Environment   any      `yaml:"environment"`
	Volumes       []string `yaml:"volumes"`
	MemLimit      string   `yaml:"mem_limit"`
}

func parseSimCompose(composeYAML []byte, workDir, instanceID string) (simSpec, error) {
	var doc simComposeFile
	if err := yaml.Unmarshal(composeYAML, &doc); err != nil {
		return simSpec{}, fmt.Errorf("%w: invalid compose YAML: %v", core.ErrInvalidInput, err)
	}
	if len(doc.Services) == 0 {
		return simSpec{}, fmt.Errorf("%w: compose YAML defines no services", core.ErrInvalidInput)
	}

	keys := make([]string, 0, len(doc.Services))
	for k := range doc.Services {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	svcName := keys[0]
	svc := doc.Services[svcName]

	ctrName := strings.TrimSpace(svc.ContainerName)
	if ctrName == "" {
		ctrName = "realmkeep-" + instanceID
	}

	envMap := parseComposeEnv(svc.Environment)
	dataDir := parseComposeDataDir(svc.Volumes, workDir)
	if dataDir == "" {
		dataDir = filepath.Join(workDir, "data")
	}

	httpPort, bindAddr := parseComposeHTTPPort(svc.Ports)
	var memLimitMB int64
	if strings.TrimSpace(svc.MemLimit) != "" {
		if parsed, err := parseByteSizeMB(svc.MemLimit); err == nil {
			memLimitMB = parsed
		}
	}

	return simSpec{
		ServiceName:   svcName,
		ContainerName: ctrName,
		Image:         strings.TrimSpace(svc.Image),
		DataDir:       dataDir,
		Env:           envMap,
		HTTPPort:      httpPort,
		BindAddr:      bindAddr,
		MemLimitMB:    memLimitMB,
	}, nil
}

func parseComposeEnv(raw any) map[string]string {
	out := make(map[string]string)
	switch v := raw.(type) {
	case map[string]any:
		for k, val := range v {
			out[k] = fmt.Sprintf("%v", val)
		}
	case map[any]any:
		for k, val := range v {
			out[fmt.Sprintf("%v", k)] = fmt.Sprintf("%v", val)
		}
	case []any:
		for _, item := range v {
			s := fmt.Sprintf("%v", item)
			if k, val, ok := strings.Cut(s, "="); ok {
				out[strings.TrimSpace(k)] = val
			}
		}
	}
	return out
}

func parseComposeDataDir(volumes []string, workDir string) string {
	for _, entry := range volumes {
		parts := strings.Split(entry, ":")
		if len(parts) < 2 {
			continue
		}
		hostPath := strings.TrimSpace(parts[0])
		if hostPath == "" {
			continue
		}
		if !filepath.IsAbs(hostPath) {
			hostPath = filepath.Join(workDir, hostPath)
		}
		return filepath.Clean(hostPath)
	}
	return ""
}

func parseComposeHTTPPort(ports []string) (hostPort int, bindAddr string) {
	firstTCP := 0
	firstBind := "127.0.0.1"

	for _, raw := range ports {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		proto := "tcp"
		if base, p, ok := strings.Cut(s, "/"); ok {
			s = base
			proto = strings.ToLower(strings.TrimSpace(p))
		}
		parts := strings.Split(s, ":")
		var addr string
		var hp, cp int
		switch len(parts) {
		case 3:
			addr = strings.TrimSpace(parts[0])
			hp, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
			cp, _ = strconv.Atoi(strings.TrimSpace(parts[2]))
		case 2:
			addr = "0.0.0.0"
			hp, _ = strconv.Atoi(strings.TrimSpace(parts[0]))
			cp, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
		case 1:
			addr = "0.0.0.0"
			hp, _ = strconv.Atoi(strings.TrimSpace(parts[0]))
			cp = hp
		}
		if hp <= 0 {
			continue
		}
		if cp == 8212 && proto == "tcp" {
			return hp, addr
		}
		if proto == "tcp" && firstTCP == 0 {
			firstTCP = hp
			if addr != "" {
				firstBind = addr
			}
		}
	}
	if firstTCP > 0 {
		return firstTCP, firstBind
	}
	return 0, "127.0.0.1"
}

func buildSimProcessEnv(spec simSpec) []string {
	envMap := make(map[string]string)
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "TZ"} {
		if val, ok := os.LookupEnv(key); ok {
			envMap[key] = val
		}
	}
	for k, v := range spec.Env {
		envMap[k] = v
	}
	if spec.DataDir != "" {
		envMap["SIM_DATA_DIR"] = spec.DataDir
	}
	if spec.HTTPPort > 0 {
		portStr := strconv.Itoa(spec.HTTPPort)
		envMap["SIM_HTTP_PORT"] = portStr
		if spec.BindAddr == "127.0.0.1" {
			envMap["SIM_LISTEN_ADDR"] = "127.0.0.1:" + portStr
		} else {
			envMap["SIM_LISTEN_ADDR"] = ":" + portStr
		}
	}

	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

func extractProcessExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exitErr.ExitCode()
	}
	return -1
}
