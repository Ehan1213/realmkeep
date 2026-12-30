package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// SimConfig controls the dummy-game simulator behavior via environment variables.
type SimConfig struct {
	ListenAddr       string
	DataDir          string
	FakeRAMMB        int
	GameMode         string
	ServerName       string
	AppID            string
	BuildID          string
	Version          string
	MaxPlayers       int
	StartupDelay     time.Duration
	CrashOnStart     bool
	CrashExitCode    int
	CrashReason      string
	RequireOwnerID   bool
	OwnerID          string
	AdminPassword    string
	LogWriter        io.Writer
	ExitFunc         func(code int)
	ShutdownCallback func()
}

// ConfigFromEnv populates SimConfig from environment variables with sane defaults.
func ConfigFromEnv() SimConfig {
	listenAddr := os.Getenv("SIM_LISTEN_ADDR")
	if listenAddr == "" {
		port := envOr("SIM_HTTP_PORT", "8212")
		listenAddr = ":" + port
	}

	return SimConfig{
		ListenAddr:     listenAddr,
		DataDir:        envOr("SIM_DATA_DIR", "/data"),
		FakeRAMMB:      envInt("FAKE_RAM_MB", 0),
		GameMode:       envOr("SIM_GAME_MODE", "all"),
		ServerName:     envOr("SIM_SERVER_NAME", "realmkeep-dummy"),
		AppID:          envOr("SIM_APP_ID", "2394010"),
		BuildID:        envOr("SIM_BUILD_ID", "1000001"),
		Version:        envOr("SIM_VERSION", "0.1.0"),
		MaxPlayers:     envInt("SIM_MAX_PLAYERS", 16),
		StartupDelay:   time.Duration(envInt("SIM_STARTUP_DELAY_MS", 0)) * time.Millisecond,
		CrashOnStart:   envBool("SIM_CRASH_ON_START"),
		CrashExitCode:  envInt("SIM_CRASH_EXIT_CODE", 1),
		CrashReason:    os.Getenv("SIM_CRASH_REASON"),
		RequireOwnerID: envBool("SIM_REQUIRE_OWNER_ID"),
		OwnerID:        os.Getenv("OWNER_ID"),
		AdminPassword:  os.Getenv("ADMIN_PASSWORD"),
		LogWriter:      os.Stdout,
		ExitFunc:       os.Exit,
	}
}

type simPlayer struct {
	Name        string  `json:"name"`
	AccountName string  `json:"accountName"`
	PlayerID    string  `json:"playerId"`
	UserID      string  `json:"userId"`
	IP          string  `json:"ip"`
	Ping        float64 `json:"ping"`
	LocationX   float64 `json:"location_x"`
	LocationY   float64 `json:"location_y"`
	Level       int     `json:"level"`
}

// Simulator holds the live state of the dummy game server.
type Simulator struct {
	cfg        SimConfig
	mu         sync.RWMutex
	logMu      sync.Mutex
	ramBalloon []byte
	players    []simPlayer
	nextSeq    int
	buildID    string
	version    string
	saveCount  int
	startedAt  time.Time
	readyAt    time.Time
	mux        *http.ServeMux
}

// NewSimulator initializes memory allocation, fake appmanifest, and dummy world save files.
func NewSimulator(cfg SimConfig) (*Simulator, error) {
	if cfg.LogWriter == nil {
		cfg.LogWriter = os.Stdout
	}
	if cfg.ExitFunc == nil {
		cfg.ExitFunc = os.Exit
	}
	if cfg.DataDir == "" {
		cfg.DataDir = "/data"
	}
	if cfg.AppID == "" {
		cfg.AppID = "2394010"
	}
	if cfg.BuildID == "" {
		cfg.BuildID = "1000001"
	}
	if cfg.Version == "" {
		cfg.Version = "0.1.0"
	}
	if cfg.MaxPlayers <= 0 {
		cfg.MaxPlayers = 16
	}

	now := time.Now().UTC()
	sim := &Simulator{
		cfg:       cfg,
		buildID:   cfg.BuildID,
		version:   cfg.Version,
		startedAt: now,
		readyAt:   now.Add(cfg.StartupDelay),
		mux:       http.NewServeMux(),
	}

	// Simulate RAM consumption if FAKE_RAM_MB > 0.
	if cfg.FakeRAMMB > 0 {
		sim.allocateRAM(cfg.FakeRAMMB)
	}

	if err := sim.writeAppManifestLocked(); err != nil {
		return nil, fmt.Errorf("write initial appmanifest: %w", err)
	}
	if err := sim.writeWorldSaveLocked(); err != nil {
		return nil, fmt.Errorf("write initial world save: %w", err)
	}

	sim.registerRoutes()
	sim.logf("[realmkeep-dummy] server=%s mode=%s appid=%s buildid=%s version=%s fake_ram_mb=%d data_dir=%s",
		cfg.ServerName, cfg.GameMode, cfg.AppID, sim.buildID, sim.version, cfg.FakeRAMMB, cfg.DataDir)
	return sim, nil
}

func (s *Simulator) allocateRAM(mb int) {
	size := mb * 1024 * 1024
	buf := make([]byte, size)
	// Touch one byte per 4 KiB page so OS RSS reflects the allocation.
	for i := 0; i < size; i += 4096 {
		buf[i] = byte(i%251 + 1)
	}
	s.ramBalloon = buf
}

// AllocatedRAMBytes returns the number of bytes allocated by FAKE_RAM_MB.
func (s *Simulator) AllocatedRAMBytes() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.ramBalloon)
}

// CheckStartupCrash evaluates startup crash conditions and invokes ExitFunc if triggered.
// Returns true if a startup crash occurred.
func (s *Simulator) CheckStartupCrash() bool {
	if s.cfg.RequireOwnerID && strings.TrimSpace(s.cfg.OwnerID) == "" {
		s.emitCrashLog("owner_id")
		s.cfg.ExitFunc(1)
		return true
	}
	if s.cfg.CrashOnStart {
		code := s.cfg.CrashExitCode
		if code == 0 {
			code = 1
		}
		reason := s.cfg.CrashReason
		if reason == "" && code == 137 {
			reason = "oom"
		}
		s.emitCrashLog(reason)
		s.cfg.ExitFunc(code)
		return true
	}
	return false
}

// Handler returns the HTTP handler for the simulator and mock game APIs.
func (s *Simulator) Handler() http.Handler {
	return s.mux
}

// ManifestPath returns the path to the generated fake appmanifest_*.acf file.
func (s *Simulator) ManifestPath() string {
	return filepath.Join(s.cfg.DataDir, "steamapps", fmt.Sprintf("appmanifest_%s.acf", s.cfg.AppID))
}

// WorldDir returns the path to the dummy /data/world save directory.
func (s *Simulator) WorldDir() string {
	return filepath.Join(s.cfg.DataDir, "world")
}

func (s *Simulator) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /sim/status", s.handleStatus)
	s.mux.HandleFunc("POST /sim/join", s.handleJoin)
	s.mux.HandleFunc("POST /sim/leave", s.handleLeave)
	s.mux.HandleFunc("POST /sim/crash", s.handleCrash)
	s.mux.HandleFunc("POST /sim/bump-version", s.handleBumpVersion)
	s.mux.HandleFunc("POST /sim/save", s.handleSave)

	// Mock Palworld REST API endpoints.
	s.mux.HandleFunc("GET /v1/api/players", s.requirePalworldAuth(s.handlePalworldPlayers))
	s.mux.HandleFunc("GET /v1/api/info", s.requirePalworldAuth(s.handlePalworldInfo))
	s.mux.HandleFunc("POST /v1/api/save", s.requirePalworldAuth(s.handleSave))
	s.mux.HandleFunc("POST /v1/api/shutdown", s.requirePalworldAuth(s.handlePalworldShutdown))
}

func (s *Simulator) requirePalworldAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AdminPassword != "" {
			_, pass, ok := r.BasicAuth()
			if !ok || pass != s.cfg.AdminPassword {
				w.Header().Set("WWW-Authenticate", `Basic realm="Palworld REST API"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, r)
	}
}

func (s *Simulator) isReady() bool {
	return !time.Now().UTC().Before(s.readyAt)
}

func (s *Simulator) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	if !s.isReady() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "starting"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Simulator) snapshotLocked() map[string]any {
	names := make([]string, 0, len(s.players))
	for _, p := range s.players {
		names = append(names, p.Name)
	}
	return map[string]any{
		"ready":            s.isReady(),
		"game_mode":        s.cfg.GameMode,
		"server_name":      s.cfg.ServerName,
		"allocated_ram_mb": len(s.ramBalloon) / (1024 * 1024),
		"player_count":     len(s.players),
		"max_players":      s.cfg.MaxPlayers,
		"players":          names,
		"app_id":           s.cfg.AppID,
		"build_id":         s.buildID,
		"version":          s.version,
		"save_count":       s.saveCount,
		"data_dir":         s.cfg.DataDir,
		"world_dir":        s.WorldDir(),
		"manifest_path":    s.ManifestPath(),
		"started_at":       s.startedAt.Format(time.RFC3339),
	}
}

func (s *Simulator) handleStatus(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	snap := s.snapshotLocked()
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Simulator) handleJoin(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" && r.Body != nil {
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		name = strings.TrimSpace(body.Name)
	}

	s.mu.Lock()
	s.nextSeq++
	if name == "" {
		name = fmt.Sprintf("Player-%d", s.nextSeq)
	}
	p := simPlayer{
		Name:        name,
		AccountName: strings.ToLower(name),
		PlayerID:    fmt.Sprintf("uid_%04d", s.nextSeq),
		UserID:      fmt.Sprintf("steam_%08d", 76561190+s.nextSeq),
		IP:          "127.0.0.1",
		Ping:        18.5,
		Level:       1,
	}
	s.players = append(s.players, p)
	count := len(s.players)
	snap := s.snapshotLocked()
	s.mu.Unlock()

	// Dragonwilds-compatible stdout join logs.
	s.logf("LogNet: Join succeeded: %s", p.Name)
	s.logf("[Dragonwilds] Player joined: %s (online: %d/%d)", p.Name, count, s.cfg.MaxPlayers)

	writeJSON(w, http.StatusOK, snap)
}

func (s *Simulator) handleLeave(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" && r.Body != nil {
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		name = strings.TrimSpace(body.Name)
	}

	s.mu.Lock()
	var removed string
	if len(s.players) > 0 {
		idx := len(s.players) - 1
		if name != "" {
			idx = -1
			for i, p := range s.players {
				if p.Name == name {
					idx = i
					break
				}
			}
		}
		if idx >= 0 {
			removed = s.players[idx].Name
			s.players = append(s.players[:idx], s.players[idx+1:]...)
		}
	}
	count := len(s.players)
	snap := s.snapshotLocked()
	s.mu.Unlock()

	if removed != "" {
		// Dragonwilds-compatible stdout leave logs.
		s.logf("LogNet: UChannel::Close: Player %s disconnected", removed)
		s.logf("[Dragonwilds] Player left: %s (online: %d/%d)", removed, count, s.cfg.MaxPlayers)
	}

	writeJSON(w, http.StatusOK, snap)
}

func (s *Simulator) handleCrash(w http.ResponseWriter, r *http.Request) {
	code := 1
	reason := strings.TrimSpace(r.URL.Query().Get("reason"))
	if rawCode := strings.TrimSpace(r.URL.Query().Get("code")); rawCode != "" {
		if parsed, err := strconv.Atoi(rawCode); err == nil {
			code = parsed
		}
	}
	if r.Body != nil {
		var body struct {
			Code   int    `json:"code"`
			Reason string `json:"reason"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			if body.Code != 0 {
				code = body.Code
			}
			if body.Reason != "" {
				reason = body.Reason
			}
		}
	}
	if reason == "oom" && code == 1 {
		code = 137
	}

	s.emitCrashLog(reason)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"crashing": true,
		"code":     code,
		"reason":   reason,
	})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	s.cfg.ExitFunc(code)
}

func (s *Simulator) handleBumpVersion(w http.ResponseWriter, r *http.Request) {
	newBuild := strings.TrimSpace(r.URL.Query().Get("buildid"))
	newVer := strings.TrimSpace(r.URL.Query().Get("version"))
	if r.Body != nil {
		var body struct {
			BuildID string `json:"build_id"`
			Version string `json:"version"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			if body.BuildID != "" {
				newBuild = body.BuildID
			}
			if body.Version != "" {
				newVer = body.Version
			}
		}
	}

	s.mu.Lock()
	if newBuild == "" {
		if n, err := strconv.Atoi(s.buildID); err == nil {
			newBuild = strconv.Itoa(n + 1)
		} else {
			newBuild = s.buildID + ".1"
		}
	}
	s.buildID = newBuild
	if newVer != "" {
		s.version = newVer
	}
	err := s.writeAppManifestLocked()
	if err == nil {
		err = s.writeWorldSaveLocked()
	}
	snap := s.snapshotLocked()
	s.mu.Unlock()

	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.logf("[realmkeep-dummy] bumped buildid=%s version=%s", newBuild, s.version)
	writeJSON(w, http.StatusOK, snap)
}

func (s *Simulator) handleSave(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	err := s.writeWorldSaveLocked()
	snap := s.snapshotLocked()
	s.mu.Unlock()

	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.logf("[realmkeep-dummy] world saved (save_count=%v)", snap["save_count"])
	writeJSON(w, http.StatusOK, map[string]any{"status": "saved", "save_count": snap["save_count"]})
}

func (s *Simulator) handlePalworldPlayers(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	players := make([]simPlayer, len(s.players))
	copy(players, s.players)
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{"players": players})
}

func (s *Simulator) handlePalworldInfo(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	ver := s.version
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":     ver,
		"servername":  s.cfg.ServerName,
		"description": "realmkeep dummy-game simulator",
	})
}

func (s *Simulator) handlePalworldShutdown(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	_ = s.writeWorldSaveLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"status": "shutting_down"})
	if s.cfg.ShutdownCallback != nil {
		go s.cfg.ShutdownCallback()
	}
}

func (s *Simulator) writeAppManifestLocked() error {
	manifestPath := s.ManifestPath()
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		return err
	}
	content := fmt.Sprintf(`"AppState"
{
	"appid"		"%s"
	"Universe"		"1"
	"name"		"%s"
	"StateFlags"		"4"
	"installdir"		"dummy-game"
	"LastUpdated"		"%d"
	"buildid"		"%s"
}
`, s.cfg.AppID, s.cfg.ServerName, time.Now().UTC().Unix(), s.buildID)
	return os.WriteFile(manifestPath, []byte(content), 0o644)
}

func (s *Simulator) writeWorldSaveLocked() error {
	worldDir := s.WorldDir()
	if err := os.MkdirAll(worldDir, 0o755); err != nil {
		return err
	}
	s.saveCount++

	statePayload, err := json.MarshalIndent(map[string]any{
		"server_name":  s.cfg.ServerName,
		"app_id":       s.cfg.AppID,
		"build_id":     s.buildID,
		"version":      s.version,
		"player_count": len(s.players),
		"save_count":   s.saveCount,
		"saved_at":     time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return err
	}

	files := map[string][]byte{
		"level.dat":            []byte("DUMMY_MINECRAFT_LEVEL_DAT\n"),
		"Level.sav":            []byte("DUMMY_PALWORLD_LEVEL_SAV\n"),
		"DragonwildsWorld.sav": []byte("DUMMY_DRAGONWILDS_WORLD_SAV\n"),
		"world_state.json":     statePayload,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(worldDir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (s *Simulator) emitCrashLog(reason string) {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "oom":
		s.logf("FATAL: Out of memory: Killed process (exit 137)")
	case "owner_id":
		s.logf("ERROR: Missing required environment variable OWNER_ID for RuneScape: Dragonwilds dedicated server")
	case "eula":
		s.logf("ERROR: You need to agree to the EULA in order to run the server. Set EULA=TRUE.")
	case "port":
		s.logf("ERROR: Failed to bind port: address already in use")
	case "permission":
		s.logf("ERROR: Permission denied writing to /data/world (check PUID/PGID ownership)")
	default:
		s.logf("FATAL: Simulated server crash triggered (reason=%q)", reason)
	}
}

func (s *Simulator) logf(format string, args ...any) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	_, _ = fmt.Fprintf(s.cfg.LogWriter, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func envBool(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes"
}

func main() {
	// Built-in lightweight healthcheck subcommand for container HEALTHCHECK without curl/wget.
	if len(os.Args) > 1 && os.Args[1] == "--healthcheck" {
		port := envOr("SIM_HTTP_PORT", "8212")
		resp, err := http.Get("http://127.0.0.1:" + port + "/healthz")
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		os.Exit(0)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := ConfigFromEnv()
	cfg.ShutdownCallback = stop

	sim, err := NewSimulator(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dummy-game init failed: %v\n", err)
		os.Exit(1)
	}
	if sim.CheckStartupCrash() {
		return
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           sim.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		sim.logf("[realmkeep-dummy] listening on %s", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		sim.logf("[realmkeep-dummy] received shutdown signal, saving world...")
		sim.mu.Lock()
		_ = sim.writeWorldSaveLocked()
		sim.mu.Unlock()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if err != nil {
			fmt.Fprintf(os.Stderr, "dummy-game server error: %v\n", err)
			os.Exit(1)
		}
	}
}
