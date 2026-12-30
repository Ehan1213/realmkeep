package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDummyGameStartupRAMPlayersLogsManifestAndCrash(t *testing.T) {
	start := time.Now()
	dataDir := t.TempDir()
	logs := &safeBuffer{}
	exitCh := make(chan int, 1)

	sim, err := NewSimulator(SimConfig{
		DataDir:       dataDir,
		FakeRAMMB:     8,
		GameMode:      "all",
		ServerName:    "test-realm",
		AppID:         "4019830",
		BuildID:       "2000100",
		Version:       "1.0.0",
		MaxPlayers:    8,
		AdminPassword: "secret",
		LogWriter:     logs,
		ExitFunc: func(code int) {
			exitCh <- code
		},
	})
	if err != nil {
		t.Fatalf("NewSimulator failed: %v", err)
	}

	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("expected startup < 2s, took %v", elapsed)
	}

	if got := sim.AllocatedRAMBytes(); got != 8*1024*1024 {
		t.Fatalf("expected 8 MiB allocated, got %d bytes", got)
	}

	// Verify dummy /data/world save files exist.
	for _, f := range []string{"level.dat", "Level.sav", "DragonwildsWorld.sav", "world_state.json"} {
		if _, err := os.Stat(filepath.Join(sim.WorldDir(), f)); err != nil {
			t.Fatalf("expected world file %s to exist: %v", f, err)
		}
	}

	// Verify initial fake appmanifest_*.acf.
	manifestBytes, err := os.ReadFile(sim.ManifestPath())
	if err != nil {
		t.Fatalf("read appmanifest: %v", err)
	}
	if !strings.Contains(string(manifestBytes), `"buildid"		"2000100"`) {
		t.Fatalf("unexpected manifest content:\n%s", string(manifestBytes))
	}

	srv := httptest.NewServer(sim.Handler())
	defer srv.Close()

	// Healthcheck.
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Player join & leave + Dragonwilds log emulation.
	joinResp, err := http.Post(srv.URL+"/sim/join?name=Ehan", "application/json", nil)
	if err != nil || joinResp.StatusCode != http.StatusOK {
		t.Fatalf("sim/join failed: resp=%v err=%v", joinResp, err)
	}
	_ = joinResp.Body.Close()

	// Palworld REST API requires auth when ADMIN_PASSWORD is set.
	unauthResp, err := http.Get(srv.URL + "/v1/api/players")
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %v err=%v", unauthResp, err)
	}
	_ = unauthResp.Body.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/api/players", nil)
	req.SetBasicAuth("admin", "secret")
	palResp, err := http.DefaultClient.Do(req)
	if err != nil || palResp.StatusCode != http.StatusOK {
		t.Fatalf("palworld players query failed: resp=%v err=%v", palResp, err)
	}
	var palBody struct {
		Players []simPlayer `json:"players"`
	}
	if err := json.NewDecoder(palResp.Body).Decode(&palBody); err != nil {
		t.Fatalf("decode palworld players: %v", err)
	}
	_ = palResp.Body.Close()
	if len(palBody.Players) != 1 || palBody.Players[0].Name != "Ehan" {
		t.Fatalf("expected [Ehan], got %+v", palBody.Players)
	}

	leaveResp, err := http.Post(srv.URL+"/sim/leave?name=Ehan", "application/json", nil)
	if err != nil || leaveResp.StatusCode != http.StatusOK {
		t.Fatalf("sim/leave failed: resp=%v err=%v", leaveResp, err)
	}
	_ = leaveResp.Body.Close()

	logText := logs.String()
	if !strings.Contains(logText, "[Dragonwilds] Player joined: Ehan") ||
		!strings.Contains(logText, "[Dragonwilds] Player left: Ehan") {
		t.Fatalf("expected Dragonwilds join/leave logs, got:\n%s", logText)
	}

	// Version bump updates appmanifest_*.acf.
	bumpResp, err := http.Post(srv.URL+"/sim/bump-version?buildid=2000101&version=1.1.0", "application/json", nil)
	if err != nil || bumpResp.StatusCode != http.StatusOK {
		t.Fatalf("sim/bump-version failed: resp=%v err=%v", bumpResp, err)
	}
	_ = bumpResp.Body.Close()

	updatedManifest, err := os.ReadFile(sim.ManifestPath())
	if err != nil {
		t.Fatalf("read updated appmanifest: %v", err)
	}
	if !strings.Contains(string(updatedManifest), `"buildid"		"2000101"`) {
		t.Fatalf("expected updated buildid 2000101, got:\n%s", string(updatedManifest))
	}

	// Simulated OOM crash triggers exit 137 + deterministic OOM log.
	crashResp, err := http.Post(srv.URL+"/sim/crash?reason=oom", "application/json", nil)
	if err != nil || crashResp.StatusCode != http.StatusAccepted {
		t.Fatalf("sim/crash failed: resp=%v err=%v", crashResp, err)
	}
	_ = crashResp.Body.Close()

	select {
	case exitCode := <-exitCh:
		if exitCode != 137 {
			t.Fatalf("expected exitCode=137, got code=%d", exitCode)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for simulated crash exit")
	}
	if !strings.Contains(logs.String(), "Out of memory") {
		t.Fatalf("expected OOM log entry, got:\n%s", logs.String())
	}
}

func TestDummyGameStartupCrashMissingOwnerID(t *testing.T) {
	var logs bytes.Buffer
	var exitCode int
	sim, err := NewSimulator(SimConfig{
		DataDir:        t.TempDir(),
		GameMode:       "dragonwilds",
		RequireOwnerID: true,
		LogWriter:      &logs,
		ExitFunc:       func(code int) { exitCode = code },
	})
	if err != nil {
		t.Fatalf("NewSimulator: %v", err)
	}
	if !sim.CheckStartupCrash() {
		t.Fatal("expected CheckStartupCrash to return true")
	}
	if exitCode != 1 || !strings.Contains(logs.String(), "OWNER_ID") {
		t.Fatalf("expected OWNER_ID crash exit 1, got code=%d logs=%s", exitCode, logs.String())
	}
}
