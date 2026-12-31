package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckLatestUpToDateAndUpdateAvailable(t *testing.T) {
	var tag string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/Ehan1213/realmkeep/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": tag,
			"html_url": srv.URL + "/releases/" + tag,
			"assets": []map[string]string{
				{"name": "realmkeep-linux-amd64", "browser_download_url": srv.URL + "/dl/realmkeep-linux-amd64"},
				{"name": "SHA256SUMS", "browser_download_url": srv.URL + "/dl/SHA256SUMS"},
			},
		})
	}))
	defer srv.Close()

	tag = "v1.2.0"
	u := &Updater{
		CurrentVersion: "v1.2.0",
		BaseURL:        srv.URL,
		OS:             "linux",
		Arch:           "amd64",
	}

	info, err := u.CheckLatest(context.Background())
	if err != nil {
		t.Fatalf("CheckLatest: %v", err)
	}
	if info.UpdateAvailable {
		t.Fatalf("expected UpdateAvailable=false for v1.2.0 == v1.2.0")
	}
	if info.AssetName != "realmkeep-linux-amd64" || info.ChecksumsURL == "" {
		t.Fatalf("unexpected asset selection: %+v", info)
	}

	tag = "v1.3.0"
	info, err = u.CheckLatest(context.Background())
	if err != nil {
		t.Fatalf("CheckLatest newer: %v", err)
	}
	if !info.UpdateAvailable || info.LatestVersion != "v1.3.0" {
		t.Fatalf("expected UpdateAvailable=true for v1.3.0, got %+v", info)
	}
}

func TestApplyVerifiedSuccess(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "realmkeep")
	oldContent := []byte("realmkeep-v1.0.0")
	newContent := []byte("realmkeep-v1.1.0-verified")
	if err := os.WriteFile(binPath, oldContent, 0o755); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(newContent)
	sumHex := hex.EncodeToString(sum[:])

	var healthy atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Ehan1213/realmkeep/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.1.0",
				"assets": []map[string]string{
					{"name": "realmkeep-linux-amd64", "browser_download_url": srv.URL + "/dl/realmkeep-linux-amd64"},
					{"name": "SHA256SUMS", "browser_download_url": srv.URL + "/dl/SHA256SUMS"},
				},
			})
		case "/dl/SHA256SUMS":
			fmt.Fprintf(w, "%s  realmkeep-linux-amd64\n", sumHex)
		case "/dl/realmkeep-linux-amd64":
			_, _ = w.Write(newContent)
		case "/healthz":
			if !healthy.Load() {
				http.Error(w, "starting", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var restartCalls int
	u := &Updater{
		CurrentVersion:  "v1.0.0",
		BaseURL:         srv.URL,
		BinaryPath:      binPath,
		HealthzURL:      srv.URL + "/healthz",
		HealthTimeout:   2 * time.Second,
		HealthPollEvery: 20 * time.Millisecond,
		OS:              "linux",
		Arch:            "amd64",
		RestartFunc: func(_ context.Context) error {
			restartCalls++
			// Become healthy right after restart is triggered.
			healthy.Store(true)
			return nil
		},
	}

	if err := u.Apply(context.Background()); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if restartCalls != 1 {
		t.Fatalf("expected 1 restart call, got %d", restartCalls)
	}

	gotBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBin) != string(newContent) {
		t.Fatalf("binary content = %q, want %q", gotBin, newContent)
	}

	gotBak, err := os.ReadFile(binPath + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBak) != string(oldContent) {
		t.Fatalf("backup content = %q, want %q", gotBak, oldContent)
	}
}

func TestApplyRejectsSHA256MismatchWithoutTouchingBinary(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "realmkeep")
	oldContent := []byte("realmkeep-v1.0.0-intact")
	if err := os.WriteFile(binPath, oldContent, 0o755); err != nil {
		t.Fatal(err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Ehan1213/realmkeep/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.1.0",
				"assets": []map[string]string{
					{"name": "realmkeep-linux-amd64", "browser_download_url": srv.URL + "/dl/realmkeep-linux-amd64"},
					{"name": "SHA256SUMS", "browser_download_url": srv.URL + "/dl/SHA256SUMS"},
				},
			})
		case "/dl/SHA256SUMS":
			fmt.Fprintf(w, "%s  realmkeep-linux-amd64\n", strings.Repeat("a", 64))
		case "/dl/realmkeep-linux-amd64":
			_, _ = w.Write([]byte("corrupted-payload"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var restartCalled bool
	u := &Updater{
		CurrentVersion: "v1.0.0",
		BaseURL:        srv.URL,
		BinaryPath:     binPath,
		HealthzURL:     srv.URL + "/healthz",
		OS:             "linux",
		Arch:           "amd64",
		RestartFunc: func(_ context.Context) error {
			restartCalled = true
			return nil
		},
	}

	err := u.Apply(context.Background())
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	if restartCalled {
		t.Fatalf("RestartFunc must not be called on checksum mismatch")
	}

	gotBin, _ := os.ReadFile(binPath)
	if string(gotBin) != string(oldContent) {
		t.Fatalf("current binary was modified on checksum mismatch")
	}
	if _, statErr := os.Stat(binPath + ".bak"); !os.IsNotExist(statErr) {
		t.Fatalf(".bak should not be created when checksum verification fails")
	}
}

func TestApplyRollsBackOnHealthzFailure(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "realmkeep")
	oldContent := []byte("realmkeep-v1.0.0-good")
	badContent := []byte("realmkeep-v1.1.0-broken")
	if err := os.WriteFile(binPath, oldContent, 0o755); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(badContent)
	sumHex := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Ehan1213/realmkeep/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.1.0",
				"assets": []map[string]string{
					{"name": "realmkeep-linux-amd64", "browser_download_url": srv.URL + "/dl/realmkeep-linux-amd64"},
					{"name": "SHA256SUMS", "browser_download_url": srv.URL + "/dl/SHA256SUMS"},
				},
			})
		case "/dl/SHA256SUMS":
			fmt.Fprintf(w, "%s  realmkeep-linux-amd64\n", sumHex)
		case "/dl/realmkeep-linux-amd64":
			_, _ = w.Write(badContent)
		case "/healthz":
			http.Error(w, "crash loop", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var binaryAtEachRestart []string
	u := &Updater{
		CurrentVersion:  "v1.0.0",
		BaseURL:         srv.URL,
		BinaryPath:      binPath,
		HealthzURL:      srv.URL + "/healthz",
		HealthTimeout:   120 * time.Millisecond,
		HealthPollEvery: 25 * time.Millisecond,
		OS:              "linux",
		Arch:            "amd64",
		RestartFunc: func(_ context.Context) error {
			b, err := os.ReadFile(binPath)
			if err != nil {
				return err
			}
			binaryAtEachRestart = append(binaryAtEachRestart, string(b))
			return nil
		},
	}

	err := u.Apply(context.Background())
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected rollback error on healthz failure, got %v", err)
	}
	if len(binaryAtEachRestart) != 2 {
		t.Fatalf("expected 2 RestartFunc calls (apply + rollback), got %d", len(binaryAtEachRestart))
	}
	if binaryAtEachRestart[0] != string(badContent) {
		t.Fatalf("first restart saw %q, want %q", binaryAtEachRestart[0], badContent)
	}
	if binaryAtEachRestart[1] != string(oldContent) {
		t.Fatalf("rollback restart saw %q, want %q", binaryAtEachRestart[1], oldContent)
	}

	finalBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(finalBin) != string(oldContent) {
		t.Fatalf("final binary = %q, want rolled-back %q", finalBin, oldContent)
	}
}

func TestApplyDelegatesToDetachedHelperFunc(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "realmkeep")
	oldContent := []byte("realmkeep-v1.0.0")
	newContent := []byte("realmkeep-v1.2.0-detached")
	if err := os.WriteFile(binPath, oldContent, 0o755); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(newContent)
	sumHex := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Ehan1213/realmkeep/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.2.0",
				"assets": []map[string]string{
					{"name": "realmkeep-linux-amd64", "browser_download_url": srv.URL + "/dl/realmkeep-linux-amd64"},
					{"name": "SHA256SUMS", "browser_download_url": srv.URL + "/dl/SHA256SUMS"},
				},
			})
		case "/dl/SHA256SUMS":
			fmt.Fprintf(w, "%s  realmkeep-linux-amd64\n", sumHex)
		case "/dl/realmkeep-linux-amd64":
			_, _ = w.Write(newContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var helperCalled bool
	var gotBinArg, gotBakArg string
	var restartCalled bool
	u := &Updater{
		CurrentVersion: "v1.0.0",
		BaseURL:        srv.URL,
		BinaryPath:     binPath,
		HealthzURL:     srv.URL + "/healthz",
		OS:             "linux",
		Arch:           "amd64",
		RestartFunc: func(_ context.Context) error {
			restartCalled = true
			return nil
		},
		DetachedHelperFunc: func(_ context.Context, binaryPath, backupPath string) error {
			helperCalled = true
			gotBinArg = binaryPath
			gotBakArg = backupPath
			return nil
		},
	}

	if err := u.Apply(context.Background()); err != nil {
		t.Fatalf("Apply with DetachedHelperFunc failed: %v", err)
	}
	if !helperCalled {
		t.Fatalf("expected DetachedHelperFunc to be invoked")
	}
	if restartCalled {
		t.Fatalf("RestartFunc must not be invoked in-process when DetachedHelperFunc is set")
	}
	if gotBinArg != binPath || gotBakArg != binPath+".bak" {
		t.Fatalf("unexpected helper args: bin=%q bak=%q", gotBinArg, gotBakArg)
	}
	gotBin, _ := os.ReadFile(binPath)
	if string(gotBin) != string(newContent) {
		t.Fatalf("expected swapped binary %q, got %q", newContent, gotBin)
	}
	gotBak, _ := os.ReadFile(binPath + ".bak")
	if string(gotBak) != string(oldContent) {
		t.Fatalf("expected backup binary %q, got %q", oldContent, gotBak)
	}
}

func TestVerifyAndRollbackSuccessRemovesBackup(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "realmkeep")
	bakPath := binPath + ".bak"
	if err := os.WriteFile(binPath, []byte("new-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bakPath, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && healthy.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "unhealthy", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	var restarts int
	u := &Updater{
		CurrentVersion:  "v1.0.0",
		HealthzURL:      srv.URL + "/healthz",
		HealthTimeout:   2 * time.Second,
		HealthPollEvery: 20 * time.Millisecond,
		RestartFunc: func(_ context.Context) error {
			restarts++
			healthy.Store(true)
			return nil
		},
	}

	if err := u.VerifyAndRollback(context.Background(), binPath, bakPath); err != nil {
		t.Fatalf("VerifyAndRollback success failed: %v", err)
	}
	if restarts != 1 {
		t.Fatalf("expected 1 restart, got %d", restarts)
	}
	if _, err := os.Stat(bakPath); !os.IsNotExist(err) {
		t.Fatalf("expected backup %q to be removed on success, stat err=%v", bakPath, err)
	}
	gotBin, _ := os.ReadFile(binPath)
	if string(gotBin) != "new-bin" {
		t.Fatalf("expected new binary intact, got %q", gotBin)
	}
}

func TestVerifyAndRollbackRestoresBackupOnFailure(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "realmkeep")
	bakPath := binPath + ".bak"
	if err := os.WriteFile(binPath, []byte("broken-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bakPath, []byte("good-old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "crash", http.StatusInternalServerError)
	}))
	defer srv.Close()

	var seen []string
	u := &Updater{
		CurrentVersion:  "v1.0.0",
		HealthzURL:      srv.URL + "/healthz",
		HealthTimeout:   120 * time.Millisecond,
		HealthPollEvery: 20 * time.Millisecond,
		RestartFunc: func(_ context.Context) error {
			b, err := os.ReadFile(binPath)
			if err != nil {
				return err
			}
			seen = append(seen, string(b))
			return nil
		},
	}

	err := u.VerifyAndRollback(context.Background(), binPath, bakPath)
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	if len(seen) != 2 || seen[0] != "broken-bin" || seen[1] != "good-old-bin" {
		t.Fatalf("unexpected restart sequence: %+v", seen)
	}
	gotBin, _ := os.ReadFile(binPath)
	if string(gotBin) != "good-old-bin" {
		t.Fatalf("expected restored binary, got %q", gotBin)
	}
}
