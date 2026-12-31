package ansible

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
)

func TestValidateImageDigest(t *testing.T) {
	if strings.HasSuffix(DefaultPinnedImageDigest, strings.Repeat("0", 64)) {
		t.Fatalf("DefaultPinnedImageDigest must not be an all-zeros placeholder: %q", DefaultPinnedImageDigest)
	}
	valid := []string{
		DefaultPinnedImageDigest,
		"ghcr.io/ansible/runner@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"localhost:5000/org/ee:v1@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	for _, d := range valid {
		if err := ValidateImageDigest(d); err != nil {
			t.Fatalf("expected valid digest %q, got error: %v", d, err)
		}
	}

	invalid := []string{
		"",
		"quay.io/ansible/creator-ee:latest",
		"quay.io/ansible/creator-ee@sha256:1234",
		"quay.io/ansible/creator-ee@sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"quay.io/ansible/creator-ee@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdeg",
		"@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"quay.io/ansible/creator-ee@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef trailing",
	}
	for _, d := range invalid {
		if err := ValidateImageDigest(d); err == nil {
			t.Fatalf("expected invalid digest %q to fail validation", d)
		} else if !errors.Is(err, core.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for %q, got %v", d, err)
		}
	}
}

func TestEmbeddedPlaybooksReadable(t *testing.T) {
	expected := []string{
		"playbooks/site.yml",
		"playbooks/roles/base/tasks/main.yml",
		"playbooks/roles/firewall/tasks/main.yml",
		"playbooks/roles/docker_hardening/tasks/main.yml",
		"playbooks/roles/storage/tasks/main.yml",
		"playbooks/roles/tailscale/tasks/main.yml",
		"playbooks/roles/ddns/tasks/main.yml",
	}
	for _, p := range expected {
		data, err := fs.ReadFile(PlaybooksFS, p)
		if err != nil {
			t.Fatalf("read embedded %s: %v", p, err)
		}
		if len(data) == 0 {
			t.Fatalf("embedded %s is empty", p)
		}
	}

	dockerTasks, _ := fs.ReadFile(PlaybooksFS, "playbooks/roles/docker_hardening/tasks/main.yml")
	if !strings.Contains(string(dockerTasks), `"max-size": "10m"`) || !strings.Contains(string(dockerTasks), `"max-file": "3"`) {
		t.Fatalf("docker_hardening tasks missing expected log rotation limits")
	}
	fwTasks, _ := fs.ReadFile(PlaybooksFS, "playbooks/roles/firewall/tasks/main.yml")
	if !strings.Contains(string(fwTasks), "DOCKER-USER") {
		t.Fatalf("firewall tasks missing DOCKER-USER chain configuration")
	}
	if strings.Contains(string(fwTasks), "community.general.ufw") {
		t.Fatalf("firewall tasks must not depend on community.general.ufw")
	}
	sitePlaybook, _ := fs.ReadFile(PlaybooksFS, "playbooks/site.yml")
	if !strings.Contains(string(sitePlaybook), "/srv/realmkeep/games") {
		t.Fatalf("site.yml missing /srv/realmkeep/games default data_path")
	}
	if !strings.Contains(string(sitePlaybook), "web_port:") {
		t.Fatalf("site.yml missing web_port variable")
	}
}

func TestDisposableRunnerSuccessAndKeyCleanup(t *testing.T) {
	tmp := t.TempDir()
	authKeys := filepath.Join(tmp, "authorized_keys")
	existingKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExistingUserKey user@laptop\n"
	if err := os.WriteFile(authKeys, []byte(existingKey), 0o600); err != nil {
		t.Fatal(err)
	}

	var seenKeyLine string
	var seenArgs []string
	var seenMountContents bool

	runner := &DisposableRunner{
		PinnedImageDigest:  DefaultPinnedImageDigest,
		AuthorizedKeysPath: authKeys,
		SSHUser:            "realmkeep",
		SSHPort:            2222,
		ExecFunc: func(_ context.Context, name string, args []string, out io.Writer) (int, error) {
			if name != "docker" {
				t.Fatalf("expected docker binary, got %q", name)
			}
			seenArgs = append([]string(nil), args...)

			rawKeys, err := os.ReadFile(authKeys)
			if err != nil {
				t.Fatalf("read authorized_keys during run: %v", err)
			}
			for _, line := range strings.Split(string(rawKeys), "\n") {
				if strings.Contains(line, ephemeralKeyPrefix) {
					seenKeyLine = line
				}
			}

			// Verify mounted /work dir contains key, inventory, extra_vars, and playbooks.
			for _, a := range args {
				if strings.HasSuffix(a, ":/work:ro") {
					hostWorkDir := strings.TrimSuffix(a, ":/work:ro")
					if info, err := os.Stat(filepath.Join(hostWorkDir, "id_ed25519")); err == nil && info.Mode().Perm() == 0o600 {
						if _, err := os.Stat(filepath.Join(hostWorkDir, "playbooks", "site.yml")); err == nil {
							inv, _ := os.ReadFile(filepath.Join(hostWorkDir, "inventory.ini"))
							if strings.Contains(string(inv), "127.0.0.1") &&
								strings.Contains(string(inv), "ansible_port=2222") &&
								strings.Contains(string(inv), "-o IdentitiesOnly=yes") &&
								strings.Contains(string(inv), "-o BatchMode=yes") {
								seenMountContents = true
							}
						}
					}
				}
			}

			_, _ = io.WriteString(out, "PLAY RECAP *********************************************************************\n")
			_, _ = io.WriteString(out, "127.0.0.1                  : ok=14   changed=5    unreachable=0    failed=0    skipped=1\n")
			return 0, nil
		},
	}

	var outBuf bytes.Buffer
	res, err := runner.Run(context.Background(), core.ProvisionRequest{
		HostID:    "host-1",
		Playbook:  "site.yml",
		Tags:      []string{"base", "firewall"},
		ExtraVars: map[string]any{"realmkeep_data_path": "/srv/data"},
		CheckMode: true,
	}, &outBuf)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Succeeded || res.Changed != 5 || res.Failed != 0 {
		t.Fatalf("unexpected ProvisionResult: %+v", res)
	}
	if !seenMountContents {
		t.Fatalf("expected temp work dir with 0600 private key, inventory, and embedded playbooks")
	}
	if !strings.HasPrefix(seenKeyLine, `from="127.0.0.1,::1",no-agent-forwarding,no-X11-forwarding,no-port-forwarding ssh-ed25519 `) {
		t.Fatalf("unexpected ephemeral authorized_keys prefix: %q", seenKeyLine)
	}
	if !strings.Contains(strings.Join(seenArgs, " "), "--user 0:0") {
		t.Fatalf("missing --user 0:0 docker arg: %v", seenArgs)
	}
	if !strings.Contains(strings.Join(seenArgs, " "), "--network host") || !strings.Contains(strings.Join(seenArgs, " "), DefaultPinnedImageDigest) {
		t.Fatalf("missing expected docker args: %v", seenArgs)
	}
	if !strings.Contains(strings.Join(seenArgs, " "), "-e ANSIBLE_NOCOLOR=1") {
		t.Fatalf("missing ANSIBLE_NOCOLOR=1 docker arg: %v", seenArgs)
	}
	if !strings.Contains(strings.Join(seenArgs, " "), "--check") || !strings.Contains(strings.Join(seenArgs, " "), "--tags base,firewall") {
		t.Fatalf("missing check/tags args: %v", seenArgs)
	}

	// Verify defer removed ephemeral key while preserving existing user key.
	after, err := os.ReadFile(authKeys)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != existingKey {
		t.Fatalf("expected authorized_keys restored to %q, got %q", existingKey, string(after))
	}
}

func TestDisposableRunnerRemovesKeyOnError(t *testing.T) {
	tmp := t.TempDir()
	authKeys := filepath.Join(tmp, "authorized_keys")
	existingKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKeepMe user@host\n"
	if err := os.WriteFile(authKeys, []byte(existingKey), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &DisposableRunner{
		PinnedImageDigest:  DefaultPinnedImageDigest,
		AuthorizedKeysPath: authKeys,
		ExecFunc: func(_ context.Context, _ string, _ []string, out io.Writer) (int, error) {
			_, _ = io.WriteString(out, "PLAY RECAP *********************************************************************\n")
			_, _ = io.WriteString(out, "127.0.0.1                  : ok=3    changed=1    unreachable=0    failed=2\n")
			return 2, nil
		},
	}

	res, err := runner.Run(context.Background(), core.ProvisionRequest{HostID: "host-1"}, io.Discard)
	if err == nil {
		t.Fatalf("expected error on non-zero exit code")
	}
	if res == nil || res.Succeeded || res.Changed != 1 || res.Failed != 2 {
		t.Fatalf("expected parsed failure recap, got %+v", res)
	}

	after, err := os.ReadFile(authKeys)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), ephemeralKeyPrefix) {
		t.Fatalf("ephemeral key leaked after error: %q", string(after))
	}
	if string(after) != existingKey {
		t.Fatalf("expected existing key preserved, got %q", string(after))
	}
}

func TestDisposableRunnerRejectsUnpinnedDigestBeforeTouchingKeys(t *testing.T) {
	tmp := t.TempDir()
	authKeys := filepath.Join(tmp, "authorized_keys")

	runner := &DisposableRunner{
		PinnedImageDigest:  "quay.io/ansible/creator-ee:latest",
		AuthorizedKeysPath: authKeys,
		ExecFunc: func(_ context.Context, _ string, _ []string, _ io.Writer) (int, error) {
			t.Fatal("ExecFunc must not be invoked when digest is unpinned")
			return 0, nil
		},
	}

	_, err := runner.Run(context.Background(), core.ProvisionRequest{HostID: "host-1"}, io.Discard)
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput, got %v", err)
	}
	if _, statErr := os.Stat(authKeys); !os.IsNotExist(statErr) {
		t.Fatalf("expected authorized_keys not to be created on digest failure")
	}
}

func TestCleanupKeysSweep(t *testing.T) {
	tmp := t.TempDir()
	authKeys := filepath.Join(tmp, "authorized_keys")
	content := strings.Join([]string{
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOne keep@host",
		`from="127.0.0.1,::1",no-agent-forwarding,no-X11-forwarding,no-port-forwarding ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIStale1 realmkeep-ephemeral-deadbeef`,
		`from="127.0.0.1,::1" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIStale2 realmkeep-ephemeral-cafebabe`,
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITwo keep2@host",
		"",
	}, "\n")
	if err := os.WriteFile(authKeys, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &DisposableRunner{AuthorizedKeysPath: authKeys}
	if err := runner.CleanupKeys(context.Background()); err != nil {
		t.Fatalf("CleanupKeys failed: %v", err)
	}

	got, err := os.ReadFile(authKeys)
	if err != nil {
		t.Fatal(err)
	}
	want := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOne keep@host\nssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITwo keep2@host\n"
	if string(got) != want {
		t.Fatalf("CleanupKeys got:\n%s\nwant:\n%s", string(got), want)
	}

	// Missing file should succeed cleanly.
	missingRunner := &DisposableRunner{AuthorizedKeysPath: filepath.Join(tmp, "nonexistent")}
	if err := missingRunner.CleanupKeys(context.Background()); err != nil {
		t.Fatalf("CleanupKeys on missing file failed: %v", err)
	}
}

func TestParsePlayRecap(t *testing.T) {
	recap := `
TASK [base : Ensure realmkeep user] ********************************************
changed: [127.0.0.1]

PLAY RECAP *********************************************************************
127.0.0.1                  : ok=10   changed=3    unreachable=1    failed=2    skipped=0    rescued=0    ignored=0
`
	changed, failed := ParsePlayRecap(recap)
	if changed != 3 || failed != 3 {
		t.Fatalf("got changed=%d failed=%d, want changed=3 failed=3", changed, failed)
	}
}

func TestNewDisposableRunnerEnvOverride(t *testing.T) {
	custom := "quay.io/ansible/creator-ee@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	t.Setenv("REALMKEEP_ANSIBLE_IMAGE_DIGEST", custom)
	r := NewDisposableRunner()
	if r.PinnedImageDigest != custom {
		t.Fatalf("got %q, want %q", r.PinnedImageDigest, custom)
	}
}

func TestAuthorizedKeysPathFallbackWithoutHomeEnv(t *testing.T) {
	t.Setenv("HOME", "")
	r := &DisposableRunner{}
	p, err := r.authorizedKeysPath()
	if err != nil {
		t.Fatalf("expected fallback to user.Current().HomeDir, got error: %v", err)
	}
	if !strings.HasSuffix(p, filepath.Join(".ssh", "authorized_keys")) {
		t.Fatalf("unexpected authorized_keys path: %q", p)
	}
}

func TestDisposableRunnerJoinsDeferredCleanupError(t *testing.T) {
	tmp := t.TempDir()
	authKeys := filepath.Join(tmp, "authorized_keys")

	runner := &DisposableRunner{
		PinnedImageDigest:  DefaultPinnedImageDigest,
		AuthorizedKeysPath: authKeys,
		ExecFunc: func(_ context.Context, _ string, _ []string, out io.Writer) (int, error) {
			// Replace authorized_keys file with a directory so deferred cleanup fails.
			if err := os.Remove(authKeys); err != nil {
				t.Fatalf("remove authKeys: %v", err)
			}
			if err := os.Mkdir(authKeys, 0o700); err != nil {
				t.Fatalf("mkdir authKeys: %v", err)
			}
			_, _ = io.WriteString(out, "PLAY RECAP *********************************************************************\n")
			_, _ = io.WriteString(out, "127.0.0.1                  : ok=5    changed=0    unreachable=0    failed=0\n")
			return 0, nil
		},
	}

	_, err := runner.Run(context.Background(), core.ProvisionRequest{HostID: "host-1"}, io.Discard)
	if err == nil {
		t.Fatalf("expected deferred cleanup error to be returned from Run")
	}
	if !strings.Contains(err.Error(), "cleanup ephemeral ssh key") {
		t.Fatalf("expected cleanup error message, got: %v", err)
	}
}
