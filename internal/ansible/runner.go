package ansible

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"golang.org/x/crypto/ssh"
)

//go:embed playbooks
var PlaybooksFS embed.FS

// DefaultPinnedImageDigest is the default digest-pinned Ansible execution environment image
// (quay.io/ansible/creator-ee:v24.2.0 multi-arch manifest list for linux/amd64 & linux/arm64).
const DefaultPinnedImageDigest = "quay.io/ansible/creator-ee@sha256:335246cec55cde727eba150a4bcaa735bb2bc51d24d7410ff26a512f83871877"

const ephemeralKeyPrefix = "realmkeep-ephemeral-"

var (
	pinnedDigestRegexp = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
	playRecapRegexp    = regexp.MustCompile(`ok=\d+\s+changed=(\d+)\s+unreachable=(\d+)\s+failed=(\d+)`)
)

// DisposableRunner runs embedded Ansible playbooks inside a digest-pinned container
// over ephemeral loopback SSH (127.0.0.1), cleaning up keys via defer and boot sweep.
type DisposableRunner struct {
	PinnedImageDigest  string
	AuthorizedKeysPath string
	SSHUser            string
	SSHPort            int
	ExecFunc           func(ctx context.Context, name string, args []string, out io.Writer) (int, error)

	keysMu sync.Mutex
}

// Compile-time check that DisposableRunner satisfies core.AnsibleRunner.
var _ core.AnsibleRunner = (*DisposableRunner)(nil)

// NewDisposableRunner returns a DisposableRunner preconfigured with DefaultPinnedImageDigest
// (or REALMKEEP_ANSIBLE_IMAGE_DIGEST if set in the environment).
func NewDisposableRunner() *DisposableRunner {
	digest := strings.TrimSpace(os.Getenv("REALMKEEP_ANSIBLE_IMAGE_DIGEST"))
	if digest == "" {
		digest = DefaultPinnedImageDigest
	}
	return &DisposableRunner{
		PinnedImageDigest: digest,
	}
}

// ValidateImageDigest enforces strict <image>@sha256:<64 lowercase hex chars> formatting.
func ValidateImageDigest(digest string) error {
	if !pinnedDigestRegexp.MatchString(digest) {
		return fmt.Errorf("%w: pinned image digest %q must match <image>@sha256:<64 lowercase hex chars>", core.ErrInvalidInput, digest)
	}
	return nil
}

func (r *DisposableRunner) effectiveDigest() (string, error) {
	digest := strings.TrimSpace(r.PinnedImageDigest)
	if digest == "" {
		digest = DefaultPinnedImageDigest
	}
	if err := ValidateImageDigest(digest); err != nil {
		return "", err
	}
	return digest, nil
}

func (r *DisposableRunner) authorizedKeysPath() (string, error) {
	if strings.TrimSpace(r.AuthorizedKeysPath) != "" {
		return r.AuthorizedKeysPath, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		u, uErr := user.Current()
		if uErr == nil && strings.TrimSpace(u.HomeDir) != "" {
			home = u.HomeDir
		} else {
			if err == nil {
				err = uErr
			}
			if err == nil {
				err = errors.New("empty home directory")
			}
			return "", fmt.Errorf("resolve user home dir for authorized_keys: %w", err)
		}
	}
	return filepath.Join(home, ".ssh", "authorized_keys"), nil
}

func (r *DisposableRunner) sshUser() string {
	if strings.TrimSpace(r.SSHUser) != "" {
		return r.SSHUser
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "root"
}

func (r *DisposableRunner) sshPort() int {
	if r.SSHPort > 0 {
		return r.SSHPort
	}
	return 22
}

// Run executes an embedded Ansible playbook inside a digest-pinned container over loopback SSH.
func (r *DisposableRunner) Run(ctx context.Context, req core.ProvisionRequest, out io.Writer) (res *core.ProvisionResult, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if out == nil {
		out = io.Discard
	}

	digest, err := r.effectiveDigest()
	if err != nil {
		return nil, err
	}

	playbookRel, err := resolvePlaybookPath(req.Playbook)
	if err != nil {
		return nil, err
	}

	authKeysPath, err := r.authorizedKeysPath()
	if err != nil {
		return nil, err
	}

	privPEM, pubAuthorized, marker, err := generateEphemeralKeypair()
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral ssh keypair: %w", err)
	}

	// Restrict ephemeral key strictly to loopback (127.0.0.1, ::1) with no forwarding.
	authorizedLine := fmt.Sprintf(
		`from="127.0.0.1,::1",no-agent-forwarding,no-X11-forwarding,no-port-forwarding %s %s`,
		pubAuthorized,
		marker,
	)

	if err := r.appendAuthorizedKey(authKeysPath, authorizedLine); err != nil {
		return nil, fmt.Errorf("install ephemeral ssh key: %w", err)
	}
	defer func() {
		if rmErr := r.removeAuthorizedKeyMarker(authKeysPath, marker); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup ephemeral ssh key: %w", rmErr))
		}
	}()

	tmpDir, err := os.MkdirTemp("", "realmkeep-ansible-*")
	if err != nil {
		return nil, fmt.Errorf("create temp workspace: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod temp workspace: %w", err)
	}

	keyPath := filepath.Join(tmpDir, "id_ed25519")
	if err := os.WriteFile(keyPath, privPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write ephemeral private key: %w", err)
	}

	playbooksOut := filepath.Join(tmpDir, "playbooks")
	if err := extractPlaybooks(playbooksOut); err != nil {
		return nil, fmt.Errorf("extract embedded playbooks: %w", err)
	}

	inventoryPath := filepath.Join(tmpDir, "inventory.ini")
	inventoryContent := fmt.Sprintf(
		"[all]\n127.0.0.1 ansible_host=127.0.0.1 ansible_port=%d ansible_user=%s ansible_ssh_private_key_file=/work/id_ed25519 ansible_ssh_common_args='-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o IdentitiesOnly=yes -o BatchMode=yes'\n",
		r.sshPort(),
		r.sshUser(),
	)
	if err := os.WriteFile(inventoryPath, []byte(inventoryContent), 0o600); err != nil {
		return nil, fmt.Errorf("write inventory: %w", err)
	}

	extraVars := req.ExtraVars
	if extraVars == nil {
		extraVars = map[string]any{}
	}
	extraVarsJSON, err := json.Marshal(extraVars)
	if err != nil {
		return nil, fmt.Errorf("marshal extra vars: %w", err)
	}
	extraVarsPath := filepath.Join(tmpDir, "extra_vars.json")
	if err := os.WriteFile(extraVarsPath, extraVarsJSON, 0o600); err != nil {
		return nil, fmt.Errorf("write extra vars: %w", err)
	}

	args := []string{
		"run",
		"--rm",
		"--user", "0:0",
		"--network", "host",
		"-e", "ANSIBLE_NOCOLOR=1",
		"-v", tmpDir + ":/work:ro",
		digest,
		"ansible-playbook",
		"-i", "/work/inventory.ini",
		path.Join("/work/playbooks", playbookRel),
		"-e", "@/work/extra_vars.json",
	}
	if req.CheckMode {
		args = append(args, "--check")
	}
	if len(req.Tags) > 0 {
		args = append(args, "--tags", strings.Join(req.Tags, ","))
	}

	execFn := r.ExecFunc
	if execFn == nil {
		execFn = defaultExecFunc
	}

	var captured bytes.Buffer
	tee := io.MultiWriter(out, &captured)

	start := time.Now()
	exitCode, execErr := execFn(ctx, "docker", args, tee)
	duration := time.Since(start)

	changed, failed := ParsePlayRecap(captured.String())
	succeeded := execErr == nil && exitCode == 0 && failed == 0

	res = &core.ProvisionResult{
		Succeeded: succeeded,
		Changed:   changed,
		Failed:    failed,
		Duration:  duration,
	}

	if execErr != nil {
		return res, execErr
	}
	if exitCode != 0 {
		return res, fmt.Errorf("ansible container exited with status %d", exitCode)
	}
	if failed > 0 {
		return res, fmt.Errorf("ansible playbook reported %d failed/unreachable task(s)", failed)
	}
	return res, nil
}

// CleanupKeys sweeps any leftover realmkeep-ephemeral- lines from AuthorizedKeysPath.
func (r *DisposableRunner) CleanupKeys(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	authKeysPath, err := r.authorizedKeysPath()
	if err != nil {
		return err
	}
	return r.removeAuthorizedKeyMarker(authKeysPath, ephemeralKeyPrefix)
}

func (r *DisposableRunner) appendAuthorizedKey(authKeysPath, line string) error {
	r.keysMu.Lock()
	defer r.keysMu.Unlock()

	dir := filepath.Dir(authKeysPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	existing, err := os.ReadFile(authKeysPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	var buf bytes.Buffer
	if len(existing) > 0 {
		buf.Write(existing)
		if existing[len(existing)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	buf.WriteString(line)
	buf.WriteByte('\n')

	return os.WriteFile(authKeysPath, buf.Bytes(), 0o600)
}

func (r *DisposableRunner) removeAuthorizedKeyMarker(authKeysPath, marker string) error {
	r.keysMu.Lock()
	defer r.keysMu.Unlock()

	data, err := os.ReadFile(authKeysPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	lines := strings.Split(string(data), "\n")
	kept := make([]string, 0, len(lines))
	changed := false
	for i, line := range lines {
		// Preserve trailing empty element behavior cleanly.
		if i == len(lines)-1 && line == "" {
			continue
		}
		if strings.Contains(line, marker) {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	if !changed {
		return nil
	}

	var out string
	if len(kept) > 0 {
		out = strings.Join(kept, "\n") + "\n"
	}
	return os.WriteFile(authKeysPath, []byte(out), 0o600)
}

func generateEphemeralKeypair() (privPEM []byte, pubAuthorized string, marker string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, "", "", err
	}
	privBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return nil, "", "", err
	}

	var idBytes [8]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, "", "", err
	}
	marker = ephemeralKeyPrefix + hex.EncodeToString(idBytes[:])
	pubAuthorized = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	return pem.EncodeToMemory(privBlock), pubAuthorized, marker, nil
}

func resolvePlaybookPath(requested string) (string, error) {
	p := strings.TrimSpace(requested)
	if p == "" {
		p = "site.yml"
	}
	p = strings.TrimPrefix(p, "playbooks/")
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || path.IsAbs(cleaned) {
		return "", fmt.Errorf("%w: invalid playbook path %q", core.ErrInvalidInput, requested)
	}
	if _, err := fs.Stat(PlaybooksFS, path.Join("playbooks", cleaned)); err != nil {
		return "", fmt.Errorf("%w: embedded playbook %q not found: %v", core.ErrInvalidInput, cleaned, err)
	}
	return cleaned, nil
}

func extractPlaybooks(destDir string) error {
	return fs.WalkDir(PlaybooksFS, "playbooks", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("playbooks", filepath.FromSlash(p))
		if err != nil {
			return err
		}
		target := destDir
		if rel != "." {
			target = filepath.Join(destDir, rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		content, err := fs.ReadFile(PlaybooksFS, p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, content, 0o600)
	})
}

func defaultExecFunc(ctx context.Context, name string, args []string, out io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = out
	cmd.Stderr = out
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return -1, err
}

// ParsePlayRecap extracts total changed and failed+unreachable counts from Ansible PLAY RECAP output.
func ParsePlayRecap(output string) (changed int, failed int) {
	matches := playRecapRegexp.FindAllStringSubmatch(output, -1)
	for _, m := range matches {
		if len(m) != 4 {
			continue
		}
		c, _ := strconv.Atoi(m[1])
		u, _ := strconv.Atoi(m[2])
		f, _ := strconv.Atoi(m[3])
		changed += c
		failed += u + f
	}
	return changed, failed
}
