package tunnel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type recordedCall struct {
	name string
	args []string
}

type mockRunner struct {
	calls []recordedCall
	fn    func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func (m *mockRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cp := make([]string, len(args))
	copy(cp, args)
	m.calls = append(m.calls, recordedCall{name: name, args: cp})
	if m.fn != nil {
		return m.fn(ctx, name, args...)
	}
	return nil, nil
}

func TestParseClaimURL(t *testing.T) {
	tests := []struct {
		name string
		logs string
		want string
	}{
		{
			name: "empty logs",
			logs: "",
			want: "",
		},
		{
			name: "no claim url",
			logs: "2026-01-01 INFO playit agent started\ntunnel connected",
			want: "",
		},
		{
			name: "single claim url",
			logs: "Visit https://playit.gg/claim/abc123XYZ to claim your agent",
			want: "https://playit.gg/claim/abc123XYZ",
		},
		{
			name: "multiple claim urls returns latest",
			logs: "old: https://playit.gg/claim/first_code-1\nnew: https://playit.gg/claim/second_code-2\n",
			want: "https://playit.gg/claim/second_code-2",
		},
		{
			name: "ansi escape codes and trailing punctuation",
			logs: "\x1b[32mClaim URL: (https://playit.gg/claim/ansi_Test-99).\x1b[0m",
			want: "https://playit.gg/claim/ansi_Test-99",
		},
		{
			name: "ansi escape code immediately after url",
			logs: "\x1b[1;36mhttps://playit.gg/claim/code123\x1b[0m!",
			want: "https://playit.gg/claim/code123",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseClaimURL(tc.logs)
			if got != tc.want {
				t.Fatalf("ParseClaimURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlayitManager_SecretPath(t *testing.T) {
	mgr := NewPlayitManager("/var/lib/realmkeep", &mockRunner{})
	want := filepath.Join("/var/lib/realmkeep", "playit", "playit.toml")
	if got := mgr.SecretPath(); got != want {
		t.Fatalf("SecretPath() = %q, want %q", got, want)
	}
}

func TestPlayitManager_Start(t *testing.T) {
	dataDir := t.TempDir()
	playitDir := filepath.Join(dataDir, "playit")

	runner := &mockRunner{
		fn: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "docker" || len(args) == 0 {
				return nil, errors.New("unexpected command")
			}
			switch args[0] {
			case "rm":
				return []byte("Error response from daemon: No such container: realmkeep-playit"), errors.New("exit status 1")
			case "run":
				return []byte("container-id-123\n"), nil
			case "inspect":
				return []byte("true\n"), nil
			case "logs":
				return []byte("Open https://playit.gg/claim/startCode_42 to link agent\n"), nil
			default:
				return nil, errors.New("unexpected docker subcommand")
			}
		},
	}

	mgr := NewPlayitManager(dataDir, runner)
	status, err := mgr.Start(context.Background())
	if err != nil {
		t.Fatalf("Start() unexpected error: %v", err)
	}

	info, err := os.Stat(playitDir)
	if err != nil {
		t.Fatalf("expected playit dir %q to exist: %v", playitDir, err)
	}
	if !info.IsDir() {
		t.Fatalf("expected %q to be a directory", playitDir)
	}

	if !status.Running {
		t.Fatalf("expected status.Running to be true")
	}
	if status.ClaimURL != "https://playit.gg/claim/startCode_42" {
		t.Fatalf("status.ClaimURL = %q, want %q", status.ClaimURL, "https://playit.gg/claim/startCode_42")
	}
	if status.SecretConfigured {
		t.Fatalf("expected status.SecretConfigured to be false")
	}
	if status.LastError != "" {
		t.Fatalf("expected empty status.LastError, got %q", status.LastError)
	}

	if len(runner.calls) != 4 {
		t.Fatalf("expected 4 docker calls, got %d: %+v", len(runner.calls), runner.calls)
	}

	wantRm := []string{"rm", "-f", PlayitContainerName}
	if !reflect.DeepEqual(runner.calls[0].args, wantRm) {
		t.Fatalf("call[0] args = %v, want %v", runner.calls[0].args, wantRm)
	}

	wantRun := []string{
		"run",
		"-d",
		"--name", PlayitContainerName,
		"--network", "host",
		"--restart", "unless-stopped",
		"-v", playitDir + ":/etc/playit",
		"-e", "SECRET_PATH=/etc/playit/playit.toml",
		PlayitImage,
	}
	if !reflect.DeepEqual(runner.calls[1].args, wantRun) {
		t.Fatalf("call[1] args = %v, want %v", runner.calls[1].args, wantRun)
	}
}

func TestPlayitManager_StartRunError(t *testing.T) {
	dataDir := t.TempDir()
	runner := &mockRunner{
		fn: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "run" {
				return []byte("docker: daemon not running"), errors.New("exit status 125")
			}
			return nil, nil
		},
	}

	mgr := NewPlayitManager(dataDir, runner)
	_, err := mgr.Start(context.Background())
	if err == nil {
		t.Fatal("expected error when docker run fails, got nil")
	}
}

func TestPlayitManager_Stop(t *testing.T) {
	t.Run("removes running container", func(t *testing.T) {
		runner := &mockRunner{
			fn: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte(PlayitContainerName + "\n"), nil
			},
		}
		mgr := NewPlayitManager(t.TempDir(), runner)
		if err := mgr.Stop(context.Background()); err != nil {
			t.Fatalf("Stop() unexpected error: %v", err)
		}
		if len(runner.calls) != 1 || !reflect.DeepEqual(runner.calls[0].args, []string{"rm", "-f", PlayitContainerName}) {
			t.Fatalf("unexpected docker calls: %+v", runner.calls)
		}
	})

	t.Run("treats no such container as nil error", func(t *testing.T) {
		runner := &mockRunner{
			fn: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("Error response from daemon: No such container: realmkeep-playit"), errors.New("exit status 1")
			},
		}
		mgr := NewPlayitManager(t.TempDir(), runner)
		if err := mgr.Stop(context.Background()); err != nil {
			t.Fatalf("Stop() expected nil for missing container, got: %v", err)
		}
	})

	t.Run("returns other docker errors", func(t *testing.T) {
		runner := &mockRunner{
			fn: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("permission denied"), errors.New("exit status 1")
			},
		}
		mgr := NewPlayitManager(t.TempDir(), runner)
		if err := mgr.Stop(context.Background()); err == nil {
			t.Fatal("Stop() expected error, got nil")
		}
	})
}

func TestPlayitManager_Status(t *testing.T) {
	t.Run("stopped cleanly when container missing", func(t *testing.T) {
		runner := &mockRunner{
			fn: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("Error: No such object: realmkeep-playit"), errors.New("exit status 1")
			},
		}
		mgr := NewPlayitManager(t.TempDir(), runner)
		status := mgr.Status(context.Background())

		if status.Running {
			t.Fatal("expected Running == false")
		}
		if status.ClaimURL != "" {
			t.Fatalf("expected empty ClaimURL, got %q", status.ClaimURL)
		}
		if status.SecretConfigured {
			t.Fatal("expected SecretConfigured == false")
		}
		if status.LastError != "" {
			t.Fatalf("expected empty LastError, got %q", status.LastError)
		}
	})

	t.Run("running with claim url", func(t *testing.T) {
		runner := &mockRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				switch args[0] {
				case "inspect":
					return []byte("true\n"), nil
				case "logs":
					return []byte("claim at https://playit.gg/claim/run_url-1\n"), nil
				default:
					return nil, errors.New("unexpected call")
				}
			},
		}
		mgr := NewPlayitManager(t.TempDir(), runner)
		status := mgr.Status(context.Background())

		if !status.Running {
			t.Fatal("expected Running == true")
		}
		if status.ClaimURL != "https://playit.gg/claim/run_url-1" {
			t.Fatalf("ClaimURL = %q, want %q", status.ClaimURL, "https://playit.gg/claim/run_url-1")
		}
		if status.SecretConfigured {
			t.Fatal("expected SecretConfigured == false")
		}
		if status.LastError != "" {
			t.Fatalf("expected empty LastError, got %q", status.LastError)
		}
	})

	t.Run("running with playit.toml present", func(t *testing.T) {
		dataDir := t.TempDir()
		playitDir := filepath.Join(dataDir, "playit")
		if err := os.MkdirAll(playitDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(playitDir, "playit.toml"), []byte("secret_key = \"abc\"\n"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}

		runner := &mockRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				switch args[0] {
				case "inspect":
					return []byte("true\n"), nil
				case "logs":
					return []byte("tunnel ready\n"), nil
				default:
					return nil, errors.New("unexpected call")
				}
			},
		}
		mgr := NewPlayitManager(dataDir, runner)
		status := mgr.Status(context.Background())

		if !status.Running {
			t.Fatal("expected Running == true")
		}
		if !status.SecretConfigured {
			t.Fatal("expected SecretConfigured == true")
		}
		if status.ClaimURL != "" {
			t.Fatalf("expected empty ClaimURL, got %q", status.ClaimURL)
		}
		if status.LastError != "" {
			t.Fatalf("expected empty LastError, got %q", status.LastError)
		}
	})

	t.Run("docker inspect failure records concise LastError", func(t *testing.T) {
		runner := &mockRunner{
			fn: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("Cannot connect to the Docker daemon at unix:///var/run/docker.sock\nIs the docker daemon running?"), errors.New("exit status 1")
			},
		}
		mgr := NewPlayitManager(t.TempDir(), runner)
		status := mgr.Status(context.Background())

		if status.Running {
			t.Fatal("expected Running == false")
		}
		wantErr := "Cannot connect to the Docker daemon at unix:///var/run/docker.sock"
		if status.LastError != wantErr {
			t.Fatalf("LastError = %q, want %q", status.LastError, wantErr)
		}
	})
}
