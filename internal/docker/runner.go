package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"gopkg.in/yaml.v3"
)

// CmdRunner abstracts subprocess execution for Docker CLI commands.
type CmdRunner interface {
	Run(ctx context.Context, workDir, name string, args ...string) (stdout, stderr []byte, exitCode int, err error)
	Stream(ctx context.Context, workDir, name string, args ...string) (io.ReadCloser, error)
}

// ExecCmdRunner executes real OS commands via os/exec.
type ExecCmdRunner struct{}

// Compile-time check that ExecCmdRunner implements CmdRunner.
var _ CmdRunner = (*ExecCmdRunner)(nil)

// Run executes name with args inside workDir and captures stdout, stderr, and exit code.
func (e *ExecCmdRunner) Run(ctx context.Context, workDir, name string, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return stdoutBuf.Bytes(), stderrBuf.Bytes(), exitCode, err
}

// Stream starts name with args inside workDir and streams combined stdout/stderr.
func (e *ExecCmdRunner) Stream(ctx context.Context, workDir, name string, args ...string) (io.ReadCloser, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(streamCtx, name, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		cancel()
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}

	go func() {
		waitErr := cmd.Wait()
		_ = pw.CloseWithError(waitErr)
		cancel()
	}()

	return &cmdStreamReadCloser{
		ReadCloser: pr,
		cancel:     cancel,
	}, nil
}

type cmdStreamReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cmdStreamReadCloser) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

// Runner manages game containers via Docker Compose and Docker CLI.
type Runner struct {
	DockerBinary  string
	ComposeBinary string
	BaseDataDir   string
	WorkDirs      map[string]string
	Cmd           CmdRunner

	mu             sync.RWMutex
	containerNames map[string]string
	serviceNames   map[string]string
}

// Compile-time check that Runner satisfies core.DockerRunner.
var _ core.DockerRunner = (*Runner)(nil)

// NewRunner constructs a Runner with default Docker binary and ExecCmdRunner.
func NewRunner() *Runner {
	return &Runner{
		DockerBinary:   "docker",
		WorkDirs:       make(map[string]string),
		Cmd:            &ExecCmdRunner{},
		containerNames: make(map[string]string),
		serviceNames:   make(map[string]string),
	}
}

// SetWorkDir registers the working directory containing compose.yml for an instance.
func (r *Runner) SetWorkDir(instanceID, workDir string) {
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
func (r *Runner) SetWorkDirsFromInstances(instances []core.Instance) {
	for _, inst := range instances {
		id := strings.TrimSpace(inst.ID)
		dataDir := strings.TrimSpace(inst.DataDir)
		if id == "" || dataDir == "" {
			continue
		}
		r.SetWorkDir(id, filepath.Dir(filepath.Clean(dataDir)))
	}
}

func (r *Runner) dockerBin() string {
	if strings.TrimSpace(r.DockerBinary) != "" {
		return r.DockerBinary
	}
	return "docker"
}

func (r *Runner) cmdRunner() CmdRunner {
	if r.Cmd != nil {
		return r.Cmd
	}
	return &ExecCmdRunner{}
}

func (r *Runner) projectName(instanceID string) string {
	return "realmkeep-" + instanceID
}

func (r *Runner) defaultContainerName(instanceID string) string {
	return "realmkeep-" + instanceID
}

func (r *Runner) resolveWorkDir(instanceID string) (string, error) {
	if strings.TrimSpace(instanceID) == "" {
		return "", fmt.Errorf("%w: instanceID is required", core.ErrInvalidInput)
	}

	r.mu.RLock()
	workDir := ""
	if r.WorkDirs != nil {
		workDir = r.WorkDirs[instanceID]
	}
	baseDir := r.BaseDataDir
	r.mu.RUnlock()

	if workDir != "" {
		return workDir, nil
	}
	if baseDir != "" {
		candidate := filepath.Join(baseDir, instanceID)
		if _, err := os.Stat(filepath.Join(candidate, "compose.yml")); err == nil {
			return candidate, nil
		}
		if matched := findComposeWorkDir(baseDir, instanceID); matched != "" {
			r.SetWorkDir(instanceID, matched)
			return matched, nil
		}
		return candidate, nil
	}
	return "", fmt.Errorf("%w: workdir not registered for instance %q", core.ErrNotFound, instanceID)
}

func findComposeWorkDir(baseDir, instanceID string) string {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return ""
	}
	wantContainer := "realmkeep-" + instanceID
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(baseDir, entry.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "compose.yml"))
		if err != nil {
			continue
		}
		if entry.Name() == instanceID || entry.Name() == wantContainer {
			return dir
		}
		if composeMatchesInstance(raw, instanceID, wantContainer) {
			return dir
		}
	}
	return ""
}

func (r *Runner) composeArgs(workDir, instanceID string, subArgs ...string) (string, []string) {
	composeFile := filepath.Join(workDir, "compose.yml")
	project := r.projectName(instanceID)
	if strings.TrimSpace(r.ComposeBinary) != "" {
		args := make([]string, 0, 4+len(subArgs))
		args = append(args, "-f", composeFile, "-p", project)
		args = append(args, subArgs...)
		return r.ComposeBinary, args
	}
	args := make([]string, 0, 5+len(subArgs))
	args = append(args, "compose", "-f", composeFile, "-p", project)
	args = append(args, subArgs...)
	return r.dockerBin(), args
}

func (r *Runner) runCompose(ctx context.Context, workDir, instanceID string, subArgs ...string) ([]byte, []byte, int, error) {
	bin, args := r.composeArgs(workDir, instanceID, subArgs...)
	return r.cmdRunner().Run(ctx, workDir, bin, args...)
}

func (r *Runner) recordComposeMetadata(instanceID string, composeYAML []byte) {
	serviceName, containerName := parseComposeMetadata(composeYAML)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.serviceNames == nil {
		r.serviceNames = make(map[string]string)
	}
	if r.containerNames == nil {
		r.containerNames = make(map[string]string)
	}
	if serviceName != "" {
		r.serviceNames[instanceID] = serviceName
	}
	if containerName != "" {
		r.containerNames[instanceID] = containerName
	}
}

func (r *Runner) ensureComposeMetadata(instanceID, workDir string) {
	r.mu.RLock()
	_, hasSvc := r.serviceNames[instanceID]
	_, hasCtr := r.containerNames[instanceID]
	r.mu.RUnlock()
	if hasSvc && hasCtr {
		return
	}
	if workDir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(workDir, "compose.yml"))
	if err != nil {
		return
	}
	r.recordComposeMetadata(instanceID, raw)
}

func (r *Runner) targetContainer(instanceID, workDir string) string {
	r.ensureComposeMetadata(instanceID, workDir)
	r.mu.RLock()
	name := ""
	if r.containerNames != nil {
		name = r.containerNames[instanceID]
	}
	r.mu.RUnlock()
	if name != "" {
		return name
	}
	return r.defaultContainerName(instanceID)
}

func (r *Runner) targetService(instanceID, workDir string) string {
	r.ensureComposeMetadata(instanceID, workDir)
	r.mu.RLock()
	svc := ""
	if r.serviceNames != nil {
		svc = r.serviceNames[instanceID]
	}
	r.mu.RUnlock()
	if svc != "" {
		return svc
	}
	return instanceID
}

type composeMetadataDoc struct {
	Services map[string]struct {
		ContainerName string `yaml:"container_name"`
		Labels        any    `yaml:"labels"`
	} `yaml:"services"`
}

func parseComposeMetadata(composeYAML []byte) (serviceName, containerName string) {
	if len(composeYAML) == 0 {
		return "", ""
	}
	var doc composeMetadataDoc
	if err := yaml.Unmarshal(composeYAML, &doc); err != nil || len(doc.Services) == 0 {
		return "", ""
	}
	keys := make([]string, 0, len(doc.Services))
	for k := range doc.Services {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	serviceName = keys[0]
	containerName = strings.TrimSpace(doc.Services[serviceName].ContainerName)
	return serviceName, containerName
}

func composeMatchesInstance(composeYAML []byte, instanceID, wantContainer string) bool {
	if len(composeYAML) == 0 {
		return false
	}
	var doc composeMetadataDoc
	if err := yaml.Unmarshal(composeYAML, &doc); err != nil || len(doc.Services) == 0 {
		return false
	}
	for svcName, svc := range doc.Services {
		ctrName := strings.TrimSpace(svc.ContainerName)
		if svcName == instanceID || ctrName == wantContainer || ctrName == instanceID {
			return true
		}
		labels := parseComposeLabels(svc.Labels)
		for _, key := range []string{"realmkeep.instance_id", "com.realmkeep.instance_id", "realmkeep.instance", "instance_id"} {
			if strings.TrimSpace(labels[key]) == instanceID {
				return true
			}
		}
		if strings.TrimSpace(labels["com.docker.compose.project"]) == wantContainer {
			return true
		}
	}
	return false
}

func parseComposeLabels(raw any) map[string]string {
	out := make(map[string]string)
	switch v := raw.(type) {
	case map[string]any:
		for k, val := range v {
			out[strings.TrimSpace(k)] = strings.TrimSpace(fmt.Sprintf("%v", val))
		}
	case map[any]any:
		for k, val := range v {
			out[strings.TrimSpace(fmt.Sprintf("%v", k))] = strings.TrimSpace(fmt.Sprintf("%v", val))
		}
	case []any:
		for _, item := range v {
			s := strings.TrimSpace(fmt.Sprintf("%v", item))
			if k, val, ok := strings.Cut(s, "="); ok {
				out[strings.TrimSpace(k)] = strings.TrimSpace(val)
			}
		}
	}
	return out
}

// Deploy writes compose.yml, optionally pulls the image, creates the container without starting it,
// and returns the inspected ContainerInfo.
func (r *Runner) Deploy(ctx context.Context, req core.DeployRequest) (*core.ContainerInfo, error) {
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

	r.SetWorkDir(req.InstanceID, req.WorkDir)
	r.recordComposeMetadata(req.InstanceID, req.ComposeYAML)

	if req.Pull {
		if _, stderr, code, err := r.runCompose(ctx, req.WorkDir, req.InstanceID, "pull"); err != nil || code != 0 {
			return nil, fmt.Errorf("docker compose pull failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
		}
	}

	if _, stderr, code, err := r.runCompose(ctx, req.WorkDir, req.InstanceID, "up", "--no-start", "--force-recreate"); err != nil || code != 0 {
		return nil, fmt.Errorf("docker compose up --no-start --force-recreate failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}

	return r.Inspect(ctx, req.InstanceID)
}

// Start starts an already-deployed instance container via docker compose start.
func (r *Runner) Start(ctx context.Context, instanceID string) error {
	workDir, err := r.resolveWorkDir(instanceID)
	if err != nil {
		return err
	}
	_, stderr, code, err := r.runCompose(ctx, workDir, instanceID, "start")
	if err != nil || code != 0 {
		return fmt.Errorf("docker compose start failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}
	return nil
}

// Stop stops a running instance container gracefully within timeout.
func (r *Runner) Stop(ctx context.Context, instanceID string, timeout time.Duration) error {
	workDir, err := r.resolveWorkDir(instanceID)
	if err != nil {
		return err
	}
	args := []string{"stop"}
	if timeout > 0 {
		secs := int(math.Ceil(timeout.Seconds()))
		if secs < 1 {
			secs = 1
		}
		args = append(args, "-t", strconv.Itoa(secs))
	}
	_, stderr, code, err := r.runCompose(ctx, workDir, instanceID, args...)
	if err != nil || code != 0 {
		return fmt.Errorf("docker compose stop failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}
	return nil
}

// Restart restarts an instance container gracefully within timeout.
func (r *Runner) Restart(ctx context.Context, instanceID string, timeout time.Duration) error {
	workDir, err := r.resolveWorkDir(instanceID)
	if err != nil {
		return err
	}
	args := []string{"restart"}
	if timeout > 0 {
		secs := int(math.Ceil(timeout.Seconds()))
		if secs < 1 {
			secs = 1
		}
		args = append(args, "-t", strconv.Itoa(secs))
	}
	_, stderr, code, err := r.runCompose(ctx, workDir, instanceID, args...)
	if err != nil || code != 0 {
		return fmt.Errorf("docker compose restart failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}
	return nil
}

// Remove tears down an instance's Compose stack, optionally removing named volumes.
func (r *Runner) Remove(ctx context.Context, instanceID string, removeVolumes bool) error {
	workDir, err := r.resolveWorkDir(instanceID)
	if err != nil {
		return err
	}
	args := []string{"down"}
	if removeVolumes {
		args = append(args, "-v")
	}
	_, stderr, code, err := r.runCompose(ctx, workDir, instanceID, args...)
	if err != nil || code != 0 {
		return fmt.Errorf("docker compose down failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}

	r.mu.Lock()
	delete(r.WorkDirs, instanceID)
	delete(r.containerNames, instanceID)
	delete(r.serviceNames, instanceID)
	r.mu.Unlock()
	return nil
}

func (r *Runner) composeContainerID(ctx context.Context, workDir, instanceID string) (string, error) {
	if workDir == "" {
		return "", fmt.Errorf("no workdir for compose ps")
	}
	stdout, stderr, code, err := r.runCompose(ctx, workDir, instanceID, "ps", "-a", "-q")
	if err != nil || code != 0 {
		return "", fmt.Errorf("docker compose ps -a -q failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		cid := strings.TrimSpace(line)
		if cid != "" {
			return cid, nil
		}
	}
	return "", fmt.Errorf("%w: no container found for instance %q", core.ErrNotFound, instanceID)
}

type dockerInspectPayload struct {
	ID          string   `json:"Id"`
	Name        string   `json:"Name"`
	Image       string   `json:"Image"`
	RepoDigests []string `json:"RepoDigests"`
	Config      struct {
		Image string `json:"Image"`
	} `json:"Config"`
	State struct {
		Status     string `json:"Status"`
		ExitCode   int    `json:"ExitCode"`
		OOMKilled  bool   `json:"OOMKilled"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
}

// Inspect returns container state, exit code, OOM status, health, and timestamps.
func (r *Runner) Inspect(ctx context.Context, instanceID string) (*core.ContainerInfo, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instanceID is required", core.ErrInvalidInput)
	}

	workDir, _ := r.resolveWorkDir(instanceID)
	target := r.targetContainer(instanceID, workDir)

	stdout, stderr, code, err := r.cmdRunner().Run(ctx, workDir, r.dockerBin(), "inspect", target)
	if (err != nil || code != 0) && workDir != "" {
		if cid, psErr := r.composeContainerID(ctx, workDir, instanceID); psErr == nil && cid != "" {
			stdout, stderr, code, err = r.cmdRunner().Run(ctx, workDir, r.dockerBin(), "inspect", cid)
		}
	}
	if err != nil || code != 0 {
		return nil, fmt.Errorf("docker inspect failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}

	payload, err := parseInspectJSON(stdout)
	if err != nil {
		return nil, err
	}

	health := "none"
	if payload.State.Health != nil && strings.TrimSpace(payload.State.Health.Status) != "" {
		health = strings.TrimSpace(payload.State.Health.Status)
	}

	imageName := strings.TrimSpace(payload.Config.Image)
	imageDigest := ""
	if strings.HasPrefix(payload.Image, "sha256:") {
		imageDigest = payload.Image
	}
	if imageName == "" {
		imageName = strings.TrimSpace(payload.Image)
	}
	if len(payload.RepoDigests) > 0 && strings.TrimSpace(payload.RepoDigests[0]) != "" {
		imageDigest = strings.TrimSpace(payload.RepoDigests[0])
	} else if imgRef := strings.TrimSpace(payload.Image); imgRef != "" {
		if resolved := r.resolveImageRepoDigest(ctx, workDir, imgRef); resolved != "" {
			imageDigest = resolved
		}
	}

	return &core.ContainerInfo{
		ID:          payload.ID,
		Name:        strings.TrimPrefix(payload.Name, "/"),
		Image:       imageName,
		ImageDigest: imageDigest,
		State:       strings.TrimSpace(payload.State.Status),
		ExitCode:    payload.State.ExitCode,
		OOMKilled:   payload.State.OOMKilled,
		StartedAt:   parseDockerTime(payload.State.StartedAt),
		FinishedAt:  parseDockerTime(payload.State.FinishedAt),
		Health:      health,
	}, nil
}

func (r *Runner) resolveImageRepoDigest(ctx context.Context, workDir, imageRef string) string {
	stdout, _, code, err := r.cmdRunner().Run(ctx, workDir, r.dockerBin(), "inspect", imageRef)
	if err != nil || code != 0 {
		return ""
	}
	imgPayload, err := parseInspectJSON(stdout)
	if err != nil {
		return ""
	}
	for _, d := range imgPayload.RepoDigests {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseInspectJSON(raw []byte) (*dockerInspectPayload, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty docker inspect output")
	}
	if trimmed[0] == '[' {
		var list []dockerInspectPayload
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("parse docker inspect array: %w", err)
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("%w: empty docker inspect result", core.ErrNotFound)
		}
		return &list[0], nil
	}
	var item dockerInspectPayload
	if err := json.Unmarshal(trimmed, &item); err != nil {
		return nil, fmt.Errorf("parse docker inspect object: %w", err)
	}
	return &item, nil
}

func parseDockerTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0001-01-01") {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

type dockerStatsPayload struct {
	CPUPerc  string `json:"CPUPerc"`
	MemUsage string `json:"MemUsage"`
}

// Stats queries live CPU% and memory usage/limit via docker stats --no-stream.
func (r *Runner) Stats(ctx context.Context, instanceID string) (*core.ContainerStats, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instanceID is required", core.ErrInvalidInput)
	}
	workDir, _ := r.resolveWorkDir(instanceID)
	target := r.targetContainer(instanceID, workDir)

	stdout, stderr, code, err := r.cmdRunner().Run(ctx, workDir, r.dockerBin(), "stats", "--no-stream", "--format", "{{json .}}", target)
	if (err != nil || code != 0) && workDir != "" {
		if cid, psErr := r.composeContainerID(ctx, workDir, instanceID); psErr == nil && cid != "" {
			stdout, stderr, code, err = r.cmdRunner().Run(ctx, workDir, r.dockerBin(), "stats", "--no-stream", "--format", "{{json .}}", cid)
		}
	}
	if err != nil || code != 0 {
		return nil, fmt.Errorf("docker stats failed (exit %d): %s: %w", code, strings.TrimSpace(string(stderr)), err)
	}

	line := firstNonEmptyLine(stdout)
	if line == "" {
		return nil, fmt.Errorf("empty docker stats output")
	}

	var payload dockerStatsPayload
	if err := json.Unmarshal([]byte(line), &payload); err != nil {
		return nil, fmt.Errorf("parse docker stats json: %w", err)
	}

	cpuPct, err := parsePercent(payload.CPUPerc)
	if err != nil {
		return nil, fmt.Errorf("parse CPU percentage %q: %w", payload.CPUPerc, err)
	}

	usageMB, limitMB, err := parseMemUsagePair(payload.MemUsage)
	if err != nil {
		return nil, fmt.Errorf("parse memory usage %q: %w", payload.MemUsage, err)
	}

	return &core.ContainerStats{
		CPUPercent:    cpuPct,
		MemoryUsageMB: usageMB,
		MemoryLimitMB: limitMB,
	}, nil
}

func firstNonEmptyLine(b []byte) string {
	for _, line := range strings.Split(string(b), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parsePercent(raw string) (float64, error) {
	s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "%"))
	if s == "" || s == "--" {
		return 0, nil
	}
	return strconv.ParseFloat(s, 64)
}

func parseMemUsagePair(raw string) (int64, int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "-- / --" {
		return 0, 0, nil
	}
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("unexpected mem usage format %q", raw)
	}
	usageMB, err := parseByteSizeMB(parts[0])
	if err != nil {
		return 0, 0, err
	}
	limitMB, err := parseByteSizeMB(parts[1])
	if err != nil {
		return 0, 0, err
	}
	return usageMB, limitMB, nil
}

func parseByteSizeMB(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "--" {
		return 0, nil
	}

	// Split numeric prefix from unit suffix.
	idx := 0
	for idx < len(s) {
		c := s[idx]
		if (c >= '0' && c <= '9') || c == '.' {
			idx++
			continue
		}
		break
	}
	if idx == 0 {
		return 0, fmt.Errorf("missing numeric value in %q", raw)
	}
	val, err := strconv.ParseFloat(s[:idx], 64)
	if err != nil {
		return 0, err
	}
	unit := strings.ToLower(strings.TrimSpace(s[idx:]))

	var mb float64
	switch unit {
	case "", "b":
		mb = val / (1024 * 1024)
	case "kib", "k":
		mb = val / 1024
	case "kb":
		mb = val / 1000
	case "mib", "m":
		mb = val
	case "mb":
		mb = val
	case "gib", "g":
		mb = val * 1024
	case "gb":
		mb = val * 1000
	case "tib", "t":
		mb = val * 1024 * 1024
	case "tb":
		mb = val * 1000 * 1000
	default:
		return 0, fmt.Errorf("unknown memory unit %q in %q", unit, raw)
	}
	return int64(math.Round(mb)), nil
}

// Logs streams container stdout/stderr via docker logs.
func (r *Runner) Logs(ctx context.Context, instanceID string, opts core.LogOptions) (io.ReadCloser, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instanceID is required", core.ErrInvalidInput)
	}
	workDir, _ := r.resolveWorkDir(instanceID)
	target := r.targetContainer(instanceID, workDir)

	buildArgs := func(ctr string) []string {
		args := []string{"logs"}
		if opts.Follow {
			args = append(args, "--follow")
		}
		if opts.Tail > 0 {
			args = append(args, "--tail", strconv.Itoa(opts.Tail))
		}
		if !opts.Since.IsZero() {
			args = append(args, "--since", opts.Since.UTC().Format(time.RFC3339Nano))
		}
		if opts.Timestamps {
			args = append(args, "--timestamps")
		}
		return append(args, ctr)
	}

	rc, err := r.cmdRunner().Stream(ctx, workDir, r.dockerBin(), buildArgs(target)...)
	if err != nil && workDir != "" {
		if cid, psErr := r.composeContainerID(ctx, workDir, instanceID); psErr == nil && cid != "" && cid != target {
			return r.cmdRunner().Stream(ctx, workDir, r.dockerBin(), buildArgs(cid)...)
		}
	}
	return rc, err
}

// Exec runs a command inside the instance's service container via docker compose exec -T.
func (r *Runner) Exec(ctx context.Context, instanceID string, cmd []string) (*core.ExecResult, error) {
	if len(cmd) == 0 {
		return nil, fmt.Errorf("%w: exec command cannot be empty", core.ErrInvalidInput)
	}
	workDir, err := r.resolveWorkDir(instanceID)
	if err != nil {
		return nil, err
	}
	service := r.targetService(instanceID, workDir)
	args := make([]string, 0, 3+len(cmd))
	args = append(args, "exec", "-T", service)
	args = append(args, cmd...)

	stdout, stderr, code, err := r.runCompose(ctx, workDir, instanceID, args...)
	if err != nil && code < 0 {
		return nil, fmt.Errorf("docker compose exec failed: %w", err)
	}
	res := &core.ExecResult{
		ExitCode: code,
		Stdout:   string(stdout),
		Stderr:   string(stderr),
	}
	if code != 0 {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(stdout))
		}
		if err != nil {
			if msg != "" {
				return res, fmt.Errorf("docker compose exec exited with code %d: %s: %w", code, msg, err)
			}
			return res, fmt.Errorf("docker compose exec exited with code %d: %w", code, err)
		}
		if msg != "" {
			return res, fmt.Errorf("docker compose exec exited with code %d: %s", code, msg)
		}
		return res, fmt.Errorf("docker compose exec exited with code %d", code)
	}
	if err != nil {
		return res, fmt.Errorf("docker compose exec failed: %w", err)
	}
	return res, nil
}

// PullImage pulls image and extracts RepoDigests[0] via docker inspect.
func (r *Runner) PullImage(ctx context.Context, image string) (string, error) {
	img := strings.TrimSpace(image)
	if img == "" {
		return "", fmt.Errorf("%w: image is required", core.ErrInvalidInput)
	}

	_, stderr, code, err := r.cmdRunner().Run(ctx, "", r.dockerBin(), "pull", img)
	if err != nil || code != 0 {
		return "", fmt.Errorf("docker pull %s failed (exit %d): %s: %w", img, code, strings.TrimSpace(string(stderr)), err)
	}

	stdout, stderr, code, err := r.cmdRunner().Run(ctx, "", r.dockerBin(), "inspect", img)
	if err != nil || code != 0 {
		return "", fmt.Errorf("docker inspect %s failed (exit %d): %s: %w", img, code, strings.TrimSpace(string(stderr)), err)
	}

	payload, err := parseInspectJSON(stdout)
	if err != nil {
		return "", err
	}
	if len(payload.RepoDigests) > 0 && strings.TrimSpace(payload.RepoDigests[0]) != "" {
		return strings.TrimSpace(payload.RepoDigests[0]), nil
	}
	if strings.TrimSpace(payload.ID) != "" {
		return strings.TrimSpace(payload.ID), nil
	}
	return "", nil
}
