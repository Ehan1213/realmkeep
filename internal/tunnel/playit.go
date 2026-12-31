package tunnel

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	PlayitContainerName = "realmkeep-playit"
	PlayitImage         = "ghcr.io/playit-cloud/playit-agent:0.15"
)

// PlayitStatus represents the current state of the managed Playit.gg tunnel container.
type PlayitStatus struct {
	Running          bool   `json:"running"`
	ClaimURL         string `json:"claim_url,omitempty"`
	SecretConfigured bool   `json:"secret_configured"`
	LastError        string `json:"last_error,omitempty"`
}

// CommandRunner executes external commands.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// PlayitManager manages the lifecycle of the Playit.gg Docker tunnel container.
type PlayitManager struct {
	dataDir string
	runner  CommandRunner
}

// NewPlayitManager creates a PlayitManager storing configuration under dataDir.
// If runner is nil, it defaults to an os/exec runner using CombinedOutput.
func NewPlayitManager(dataDir string, runner CommandRunner) *PlayitManager {
	if runner == nil {
		runner = execCommandRunner{}
	}
	return &PlayitManager{
		dataDir: dataDir,
		runner:  runner,
	}
}

// SecretPath returns the host path to the Playit secret configuration file.
func (m *PlayitManager) SecretPath() string {
	return filepath.Join(m.dataDir, "playit", "playit.toml")
}

// Start ensures the Playit config directory exists, removes any stale container,
// launches the Playit agent container, and returns its resulting status.
func (m *PlayitManager) Start(ctx context.Context) (PlayitStatus, error) {
	playitDir := filepath.Join(m.dataDir, "playit")
	if err := os.MkdirAll(playitDir, 0o700); err != nil {
		return PlayitStatus{}, fmt.Errorf("create playit directory: %w", err)
	}

	// Best-effort removal of any stopped or stale container before starting.
	_, _ = m.runner.Run(ctx, "docker", "rm", "-f", PlayitContainerName)

	out, err := m.runner.Run(
		ctx,
		"docker",
		"run",
		"-d",
		"--name", PlayitContainerName,
		"--network", "host",
		"--restart", "unless-stopped",
		"-v", playitDir+":/etc/playit",
		"-e", "SECRET_PATH=/etc/playit/playit.toml",
		PlayitImage,
	)
	if err != nil {
		return PlayitStatus{}, fmt.Errorf("start playit container: %s: %w", conciseError(out, err), err)
	}

	return m.Status(ctx), nil
}

// Stop removes the Playit container. It returns nil if the container does not exist.
func (m *PlayitManager) Stop(ctx context.Context) error {
	out, err := m.runner.Run(ctx, "docker", "rm", "-f", PlayitContainerName)
	if err == nil {
		return nil
	}
	if isNotFoundError(out, err) {
		return nil
	}
	return fmt.Errorf("stop playit container: %s: %w", conciseError(out, err), err)
}

// Status inspects the Playit secret file, container state, and recent logs.
func (m *PlayitManager) Status(ctx context.Context) PlayitStatus {
	var status PlayitStatus

	if info, err := os.Stat(m.SecretPath()); err == nil && !info.IsDir() && info.Size() > 0 {
		status.SecretConfigured = true
	}

	out, err := m.runner.Run(ctx, "docker", "inspect", "-f", "{{.State.Running}}", PlayitContainerName)
	if err != nil {
		if isNotFoundError(out, err) {
			return status
		}
		status.LastError = conciseError(out, err)
		return status
	}

	if strings.TrimSpace(string(out)) == "true" {
		status.Running = true
		logs, logErr := m.runner.Run(ctx, "docker", "logs", "--tail", "50", PlayitContainerName)
		if logErr != nil {
			status.LastError = conciseError(logs, logErr)
		} else {
			status.ClaimURL = ParseClaimURL(string(logs))
		}
	}

	return status
}

var (
	ansiEscapeRegex = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	claimURLRegex   = regexp.MustCompile(`https://playit\.gg/claim/[A-Za-z0-9_-]+`)
)

// ParseClaimURL extracts the latest Playit.gg claim URL from container logs.
func ParseClaimURL(logs string) string {
	cleaned := ansiEscapeRegex.ReplaceAllString(logs, "")
	matches := claimURLRegex.FindAllString(cleaned, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1]
}

func isNotFoundError(out []byte, err error) bool {
	combined := strings.ToLower(string(out) + " " + err.Error())
	return strings.Contains(combined, "no such container") || strings.Contains(combined, "no such object")
}

func conciseError(out []byte, err error) string {
	msg := strings.TrimSpace(string(out))
	if msg != "" {
		if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
			return strings.TrimSpace(msg[:idx])
		}
		return msg
	}
	if err != nil {
		return err.Error()
	}
	return ""
}
