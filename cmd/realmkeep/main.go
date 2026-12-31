package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/ansible"
	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/discord"
	"github.com/Ehan1213/realmkeep/internal/docker"
	"github.com/Ehan1213/realmkeep/internal/doctor"
	"github.com/Ehan1213/realmkeep/internal/mcp"
	"github.com/Ehan1213/realmkeep/internal/profile"
	"github.com/Ehan1213/realmkeep/internal/query"
	"github.com/Ehan1213/realmkeep/internal/selfupdate"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/trace"
	"github.com/Ehan1213/realmkeep/internal/tunnel"
	"github.com/Ehan1213/realmkeep/internal/updates"
	"github.com/Ehan1213/realmkeep/internal/usb"
	"github.com/Ehan1213/realmkeep/internal/web"
)

// Set via -ldflags during release builds.
var version = "dev"

func main() {
	if err := runWithIO(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "realmkeep: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	return runWithIO(args, os.Stdout, os.Stderr)
}

func runWithIO(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stdout)
		return nil
	}

	switch args[0] {
	case "serve":
		return runServe(args[1:], stdout, stderr)
	case "profile":
		return runProfile(args[1:], stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr)
	case "deploy":
		return runDeploy(args[1:], stdout, stderr)
	case "start":
		return runStart(args[1:], stdout, stderr)
	case "stop":
		return runStop(args[1:], stdout, stderr)
	case "restart":
		return runRestart(args[1:], stdout, stderr)
	case "logs":
		return runLogs(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "backup":
		return runBackup(args[1:], stdout, stderr)
	case "export":
		return runExport(args[1:], stdout, stderr)
	case "import":
		return runImport(args[1:], stdout, stderr)
	case "iso":
		return runISO(args[1:], false, stdout, stderr)
	case "usb":
		return runISO(args[1:], true, stdout, stderr)
	case "self-update":
		return runSelfUpdate(args[1:], stdout, stderr)
	case "reset-password":
		return runResetPassword(args[1:], stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "realmkeep %s\n", version)
		return nil
	case "help", "--help", "-h":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runServe(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	profileFixture := os.Getenv("REALMKEEP_PROFILE_FIXTURE")
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
	restartCmd := os.Getenv("REALMKEEP_RESTART_CMD")

	fs := newFlagSet("serve", stderr)
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address")
	fs.StringVar(&cfg.HostID, "host-id", cfg.HostID, "Local host ID")
	fs.BoolVar(&cfg.DevMode, "dev", cfg.DevMode, "Enable local development mode")
	fs.StringVar(&profileFixture, "profile-fixture", profileFixture, "Path to hardware profile fixture JSON (dev mode)")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary for process-backed simulation")
	fs.StringVar(&restartCmd, "restart-cmd", restartCmd, "Command used to restart the daemon after self-update")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	profiler, err := buildProfiler(profileFixture)
	if err != nil {
		return err
	}

	fw := &doctor.UFWFirewall{}
	pubIPFn := doctor.DefaultPublicIPFunc(nil)
	portProbeFn := doctor.DefaultPortProbeFunc(pubIPFn)
	doc := &doctor.Runner{
		Firewall:      fw,
		Store:         st,
		PublicIPFunc:  pubIPFn,
		PortProbeFunc: portProbeFn,
	}

	cat, err := catalog.NewRegistry()
	if err != nil {
		return fmt.Errorf("load catalog: %w", err)
	}

	dockerRunner := buildDockerRunner(cfg.DataDir, simBinary)
	setWorkDirsFromInstances(ctx, st, dockerRunner)
	ansibleRunner := ansible.NewDisposableRunner()
	queryRouter := query.NewRouter()
	updateChecker := updates.NewChecker()
	backupDest := &backup.LocalDestination{
		BaseDir: filepath.Join(cfg.DataDir, "backups"),
	}
	translator := diagnose.NewTranslator()

	binPath, _ := os.Executable()
	healthzURL := buildHealthzURL(cfg.ListenAddr)
	updater := &selfupdate.Updater{
		CurrentVersion:     version,
		BinaryPath:         binPath,
		HealthzURL:         healthzURL,
		RestartFunc:        buildRestartFunc(restartCmd),
		DetachedHelperFunc: buildDetachedHelperFunc(healthzURL, restartCmd),
	}

	traceStore := trace.NewRingStore(1000, logger, cfg.DevMode)

	svc, err := core.NewService(core.Dependencies{
		Store:          st,
		Profiler:       profiler,
		Docker:         dockerRunner,
		Ansible:        ansibleRunner,
		Firewall:       fw,
		Query:          queryRouter,
		UpdateChecker:  updateChecker,
		BackupDest:     backupDest,
		Catalog:        cat,
		Translator:     translator,
		Doctor:         doc,
		LogIngestor:    queryRouter,
		PlayerOverride: queryRouter,
		TraceStore:     traceStore,
	})
	if err != nil {
		return fmt.Errorf("init service: %w", err)
	}

	applyVerboseTracingSetting(ctx, svc, cfg.DevMode)
	applyInstallConfigOnFirstBoot(ctx, svc, cfg.DataDir, logger)

	if err := ansibleRunner.CleanupKeys(ctx); err != nil {
		logger.Warn("ephemeral ssh key sweep failed on boot", "err", err)
	}

	bootActor := core.Actor{Type: core.ActorSystem, ID: "daemon-boot"}
	if _, err := st.GetHost(ctx, cfg.HostID); errors.Is(err, core.ErrNotFound) {
		if _, _, profErr := svc.ProfileHost(ctx, bootActor, cfg.HostID); profErr != nil {
			logger.Warn("best-effort local host profiling failed on boot", "host_id", cfg.HostID, "err", profErr)
		} else if cfg.DevMode {
			if h, hErr := st.GetHost(ctx, cfg.HostID); hErr == nil && h != nil {
				h.DataPath = filepath.Join(cfg.DataDir, "games")
				h.BackupPath = filepath.Join(cfg.DataDir, "backups")
				_ = svc.RegisterHost(ctx, bootActor, h)
			}
		}
	}
	if h, err := st.GetHost(ctx, cfg.HostID); err == nil && h != nil && strings.TrimSpace(h.BackupPath) != "" {
		if !cfg.DevMode && cfg.DataDir == "/srv/realmkeep" {
			backupDest.BaseDir = h.BackupPath
		}
	}

	discordMgr := &discordManager{
		ctx:     ctx,
		svc:     svc,
		logger:  logger,
		devMode: cfg.DevMode,
	}
	if err := discordMgr.reload(ctx); err != nil {
		logger.Warn("initial discord bot startup failed", "err", err)
	}
	defer discordMgr.stop()

	if err := svc.ReconcileAutoStart(ctx); err != nil {
		logger.Warn("auto-start reconciliation encountered error", "err", err)
	}
	svc.StartWatchers(ctx)

	playitMgr := tunnel.NewPlayitManager(cfg.DataDir, nil)
	reconcilePlayitOnBoot(ctx, svc, playitMgr, logger)

	mcpServer := mcp.NewServer(svc, mcp.ServerOptions{
		Version:    version,
		HostID:     cfg.HostID,
		Catalog:    cat,
		Translator: translator,
	})
	skillsMgr := mcp.NewSkillsManager(filepath.Join(cfg.DataDir, "skills"), version)

	webDeps := web.WebDeps{
		HostID:         cfg.HostID,
		DevMode:        cfg.DevMode,
		Profiler:       profiler,
		Doctor:         doc,
		Catalog:        cat,
		Playit:         playitMgr,
		MCP:            mcpServer,
		Skills:         skillsMgr,
		PortProbeFunc:  portProbeFn,
		BotRestartFunc: discordMgr.reload,
		BotStatusFunc:  discordMgr.botStatus,
		SelfUpdateFunc: updater.Apply,
	}
	srv := web.NewServerWithDeps(cfg.ListenAddr, version, svc, webDeps)

	logger.Info("starting realmkeep daemon",
		"version", version,
		"listen", cfg.ListenAddr,
		"db", cfg.DBPath,
		"host_id", cfg.HostID,
		"dev", cfg.DevMode,
		"sim_mode", simBinary != "",
	)

	go func() {
		_ = mcp.ReconcileSkillsAfterHealthz(ctx, svc, skillsMgr, healthzURL, logger)
	}()

	if err := srv.ListenAndServe(ctx); err != nil {
		return fmt.Errorf("http server: %w", err)
	}
	logger.Info("realmkeep daemon stopped cleanly")
	return nil
}

func applyVerboseTracingSetting(ctx context.Context, svc *core.Service, defaultVerbose bool) {
	if svc == nil {
		return
	}
	if stVal, err := svc.GetSetting(ctx, "logging.verbose"); err == nil && stVal != nil {
		switch strings.ToLower(strings.TrimSpace(stVal.Value)) {
		case "true", "1", "yes", "on":
			svc.SetVerboseTracing(true)
			return
		case "false", "0", "no", "off":
			svc.SetVerboseTracing(false)
			return
		}
	}
	svc.SetVerboseTracing(defaultVerbose)
}

const settingInstallConfigApplied = "install_config.applied"

func applyInstallConfigOnFirstBoot(ctx context.Context, svc *core.Service, dataDir string, logger *slog.Logger) {
	paths := []string{"/etc/realmkeep/install-config.json"}
	if strings.TrimSpace(dataDir) != "" {
		paths = append(paths, filepath.Join(dataDir, "install-config.json"))
	}
	applyInstallConfigFromPaths(ctx, svc, paths, logger)
}

func applyInstallConfigFromPaths(ctx context.Context, svc *core.Service, paths []string, logger *slog.Logger) {
	if svc == nil {
		return
	}
	if applied, err := svc.GetSetting(ctx, settingInstallConfigApplied); err == nil && applied != nil && strings.EqualFold(strings.TrimSpace(applied.Value), "true") {
		return
	}

	var (
		raw        []byte
		sourcePath string
	)
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		b, err := os.ReadFile(p)
		if err == nil {
			raw = b
			sourcePath = p
			break
		}
	}
	if len(raw) == 0 {
		return
	}

	var ic usb.InstallConfig
	if err := json.Unmarshal(raw, &ic); err != nil {
		if logger != nil {
			logger.Warn("failed to parse install-config.json", "path", sourcePath, "err", err)
		}
		return
	}
	if err := ic.Validate(); err != nil {
		if logger != nil {
			logger.Warn("invalid install-config.json", "path", sourcePath, "err", err)
		}
		return
	}

	bootActor := core.Actor{Type: core.ActorSystem, ID: "daemon-boot"}
	if ic.BackupScheduleEnabled != nil {
		val := "false"
		if *ic.BackupScheduleEnabled {
			val = "true"
		}
		if err := svc.SetSetting(ctx, bootActor, core.Setting{
			Key:   "backup.schedule_enabled",
			Value: val,
		}); err != nil && logger != nil {
			logger.Warn("failed to seed backup.schedule_enabled from install-config.json", "err", err)
		}
	}

	mcpMode := mcp.ModeReadOnly
	if ic.MCPInstallMode == usb.MCPInstallOperator {
		mcpMode = mcp.ModeOperator
	}
	skillsRequested := "false"
	if ic.MCPInstallMode != "" && ic.MCPInstallMode != usb.MCPInstallNone {
		skillsRequested = "true"
	}

	seedSettings := []core.Setting{
		{Key: mcp.SettingEnabled, Value: "false"},
		{Key: mcp.SettingMode, Value: mcpMode},
		{Key: mcp.SettingSkillsRequested, Value: skillsRequested},
		{Key: settingInstallConfigApplied, Value: "true"},
	}
	for _, st := range seedSettings {
		if err := svc.SetSetting(ctx, bootActor, st); err != nil && logger != nil {
			logger.Warn("failed to seed setting from install-config.json", "key", st.Key, "err", err)
		}
	}

	details := map[string]any{
		"source":           sourcePath,
		"mcp_mode":         mcpMode,
		"skills_requested": skillsRequested == "true",
	}
	if ic.BackupScheduleEnabled != nil {
		details["backup_schedule_enabled"] = *ic.BackupScheduleEnabled
	}
	_ = svc.RecordAudit(ctx, bootActor, "", "", "install_config.applied", "settings", "install_config", "ok", "seeded first-boot settings from "+sourcePath, details)
	if logger != nil {
		logger.Info("applied first-boot install-config.json",
			"path", sourcePath,
			"mcp_mode", mcpMode,
			"skills_requested", skillsRequested,
		)
	}
}

func reconcilePlayitOnBoot(ctx context.Context, svc *core.Service, playit web.PlayitController, logger *slog.Logger) {
	if svc == nil || playit == nil {
		return
	}
	stVal, err := svc.GetSetting(ctx, "network.playit_enabled")
	if err != nil || stVal == nil || !strings.EqualFold(strings.TrimSpace(stVal.Value), "true") {
		return
	}
	if playit.Status(ctx).Running {
		return
	}
	if _, err := playit.Start(ctx); err != nil {
		if logger != nil {
			logger.Warn("playit.gg tunnel reconciliation failed on boot", "err", err)
		}
		return
	}
	if logger != nil {
		logger.Info("reconciled playit.gg tunnel on boot")
	}
}

type discordManager struct {
	mu         sync.Mutex
	ctx        context.Context
	svc        *core.Service
	logger     *slog.Logger
	devMode    bool
	envFile    string
	newBotFunc func(discord.BotConfig, *core.Service) *discord.Bot
	bot        *discord.Bot
	status     web.BotStatus
}

func (m *discordManager) botStatus() web.BotStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.Source == "" {
		return web.BotStatus{
			Connected: false,
			Source:    "disabled",
			UpdatedAt: m.status.UpdatedAt,
		}
	}
	return m.status
}

func (m *discordManager) reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.bot != nil {
		_ = m.bot.Stop()
		m.bot = nil
	}

	now := time.Now().UTC()
	var (
		cfg    discord.BotConfig
		source string
	)

	st, err := m.svc.GetSetting(ctx, "discord.config_json")
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		m.svc.ReplaceNotifier(discord.NewBot(discord.BotConfig{Enabled: false}))
		m.status = web.BotStatus{
			Connected: false,
			Source:    "disabled",
			LastError: err.Error(),
			UpdatedAt: now,
		}
		m.svc.RecordTrace(core.TraceEvent{
			Source:  "discord",
			Event:   "bot.config_load_failed",
			Level:   core.TraceLevelError,
			Status:  "error",
			Message: "failed to read discord.config_json from store",
			Error:   err.Error(),
		})
		return err
	}

	if errors.Is(err, core.ErrNotFound) || st == nil || strings.TrimSpace(st.Value) == "" {
		if m.devMode || isTruthyEnv(os.Getenv("REALMKEEP_DISCORD_ENV_FALLBACK")) {
			envCfg, ok := loadDiscordConfigFromEnv(m.envFile)
			if ok {
				cfg = envCfg
				source = "env"
				if m.logger != nil {
					m.logger.Info("discord bot configured from .env.local/env (dev mode)",
						"guild_id", cfg.GuildID,
						"status_channel_id", cfg.StatusChannelID,
					)
				}
				m.svc.RecordTrace(core.TraceEvent{
					Source:  "discord",
					Event:   "bot.config_env_fallback",
					Level:   core.TraceLevelInfo,
					Status:  "ok",
					Message: "discord bot configured from .env.local/env (dev mode)",
					Fields: map[string]string{
						"source":            "env",
						"guild_id":          cfg.GuildID,
						"status_channel_id": cfg.StatusChannelID,
					},
				})
			}
		}
		if source == "" {
			m.svc.ReplaceNotifier(discord.NewBot(discord.BotConfig{Enabled: false}))
			m.status = web.BotStatus{
				Connected: false,
				Source:    "disabled",
				UpdatedAt: now,
			}
			if m.logger != nil {
				m.logger.Info("discord bot not configured; configure in /settings or .env.local (dev mode)")
			}
			m.svc.RecordTrace(core.TraceEvent{
				Source:  "discord",
				Event:   "bot.unconfigured",
				Level:   core.TraceLevelInfo,
				Status:  "disabled",
				Message: "discord bot not configured",
			})
			return nil
		}
	} else {
		if err := json.Unmarshal([]byte(st.Value), &cfg); err != nil {
			m.svc.ReplaceNotifier(discord.NewBot(discord.BotConfig{Enabled: false}))
			m.status = web.BotStatus{
				Connected: false,
				Source:    "settings",
				LastError: err.Error(),
				UpdatedAt: now,
			}
			m.svc.RecordTrace(core.TraceEvent{
				Source:  "discord",
				Event:   "bot.config_decode_failed",
				Level:   core.TraceLevelError,
				Status:  "error",
				Message: "failed to decode discord.config_json",
				Error:   err.Error(),
			})
			return fmt.Errorf("decode discord.config_json: %w", err)
		}
		source = "settings"
		if !cfg.Enabled {
			m.svc.ReplaceNotifier(discord.NewBot(discord.BotConfig{Enabled: false}))
			m.status = web.BotStatus{
				Connected:       false,
				GuildID:         cfg.GuildID,
				StatusChannelID: cfg.StatusChannelID,
				Source:          "disabled",
				UpdatedAt:       now,
			}
			if m.logger != nil {
				m.logger.Info("discord bot disabled in settings", "guild_id", cfg.GuildID)
			}
			m.svc.RecordTrace(core.TraceEvent{
				Source:  "discord",
				Event:   "bot.disabled",
				Level:   core.TraceLevelInfo,
				Status:  "disabled",
				Message: "discord bot disabled in settings",
				Fields: map[string]string{
					"guild_id": cfg.GuildID,
				},
			})
			return nil
		}
	}

	var bot *discord.Bot
	if m.newBotFunc != nil {
		bot = m.newBotFunc(cfg, m.svc)
	} else {
		bot = discord.NewBotWithSession(cfg, m.svc, nil)
	}

	runCtx := m.ctx
	if runCtx == nil {
		runCtx = ctx
	}
	if err := bot.Start(runCtx); err != nil {
		m.svc.ReplaceNotifier(discord.NewBot(discord.BotConfig{Enabled: false}))
		m.status = web.BotStatus{
			Connected:       false,
			GuildID:         cfg.GuildID,
			StatusChannelID: cfg.StatusChannelID,
			Source:          source,
			LastError:       err.Error(),
			UpdatedAt:       time.Now().UTC(),
		}
		m.svc.RecordTrace(core.TraceEvent{
			Source:  "discord",
			Event:   "bot.start_failed",
			Level:   core.TraceLevelError,
			Status:  "error",
			Message: "discord bot startup failed",
			Error:   err.Error(),
			Fields: map[string]string{
				"source":            source,
				"guild_id":          cfg.GuildID,
				"status_channel_id": cfg.StatusChannelID,
			},
		})
		return err
	}

	m.svc.ReplaceNotifier(bot)
	m.bot = bot
	m.status = web.BotStatus{
		Connected:       true,
		GuildID:         cfg.GuildID,
		StatusChannelID: cfg.StatusChannelID,
		Source:          source,
		UpdatedAt:       time.Now().UTC(),
	}
	if m.logger != nil {
		m.logger.Info("discord bot started",
			"guild_id", cfg.GuildID,
			"status_channel_id", cfg.StatusChannelID,
			"source", source,
		)
	}
	m.svc.RecordTrace(core.TraceEvent{
		Source:  "discord",
		Event:   "bot.started",
		Level:   core.TraceLevelInfo,
		Status:  "ok",
		Message: "discord bot started",
		Fields: map[string]string{
			"source":            source,
			"guild_id":          cfg.GuildID,
			"status_channel_id": cfg.StatusChannelID,
		},
	})
	return nil
}

func (m *discordManager) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bot != nil {
		_ = m.bot.Stop()
		m.bot = nil
	}
	m.status.Connected = false
	m.status.UpdatedAt = time.Now().UTC()
}

func isTruthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func loadDiscordConfigFromEnv(envFile string) (discord.BotConfig, bool) {
	if strings.TrimSpace(envFile) == "" {
		envFile = ".env.local"
	}
	fileVals := parseDotEnvFile(envFile)
	getVal := func(key string) string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
		return strings.TrimSpace(fileVals[key])
	}

	token := getVal("DISCORD_TOKEN")
	guildID := getVal("DISCORD_GUILD_ID")
	if token == "" || guildID == "" {
		return discord.BotConfig{}, false
	}
	return discord.BotConfig{
		Enabled:             true,
		Token:               token,
		GuildID:             guildID,
		StatusChannelID:     getVal("DISCORD_STATUS_CHANNEL_ID"),
		AdminAlertChannelID: getVal("DISCORD_ADMIN_ALERT_CHANNEL_ID"),
		PlayerRoleID:        getVal("DISCORD_PLAYER_ROLE_ID"),
		AdminRoleID:         getVal("DISCORD_ADMIN_ROLE_ID"),
	}, true
}

func parseDotEnvFile(path string) map[string]string {
	out := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if key == "" {
			continue
		}
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		out[key] = val
	}
	return out
}

func buildProfiler(fixturePath string) (core.Profiler, error) {
	if strings.TrimSpace(fixturePath) != "" {
		p, err := profile.LoadFixture(fixturePath)
		if err != nil {
			return nil, err
		}
		return &profile.FixtureProfiler{ProfileData: *p}, nil
	}
	return profile.NewLinuxProfiler(), nil
}

func buildDockerRunner(dataDir, simBinary string) core.DockerRunner {
	if strings.TrimSpace(simBinary) != "" {
		return docker.NewProcessSimRunner(simBinary)
	}
	r := docker.NewRunner()
	r.BaseDataDir = filepath.Join(dataDir, "games")
	return r
}

func setWorkDirsFromInstances(ctx context.Context, st core.Store, runner core.DockerRunner) {
	if st == nil || runner == nil {
		return
	}
	instances, err := st.ListInstances(ctx, "")
	if err != nil {
		return
	}
	for _, inst := range instances {
		workDir := resolveInstanceWorkDir(ctx, st, inst)
		if workDir == "" {
			continue
		}
		switch r := runner.(type) {
		case *docker.Runner:
			r.SetWorkDir(inst.ID, workDir)
		case *docker.ProcessSimRunner:
			composePath := filepath.Join(workDir, "compose.yml")
			if raw, readErr := os.ReadFile(composePath); readErr == nil && len(raw) > 0 {
				_, _ = r.Deploy(ctx, core.DeployRequest{
					InstanceID:  inst.ID,
					WorkDir:     workDir,
					ComposeYAML: raw,
				})
			}
		}
	}
}

func resolveInstanceWorkDir(ctx context.Context, st core.Store, inst core.Instance) string {
	if cleanData := strings.TrimSpace(inst.DataDir); cleanData != "" {
		cleanData = filepath.Clean(cleanData)
		if filepath.Base(cleanData) == "data" {
			return filepath.Dir(cleanData)
		}
		parent := filepath.Dir(cleanData)
		if _, err := os.Stat(filepath.Join(parent, "compose.yml")); err == nil {
			return parent
		}
		return cleanData
	}
	if inst.HostID != "" && inst.Slug != "" {
		if h, err := st.GetHost(ctx, inst.HostID); err == nil && h != nil && strings.TrimSpace(h.DataPath) != "" {
			return filepath.Join(h.DataPath, inst.Slug)
		}
	}
	return ""
}

func resolveRestartCmd(explicit string) string {
	if cmd := strings.TrimSpace(explicit); cmd != "" {
		return cmd
	}
	if env := strings.TrimSpace(os.Getenv("REALMKEEP_RESTART_CMD")); env != "" {
		return env
	}
	if os.Geteuid() == 0 {
		if _, err := os.Stat("/run/systemd/system"); err == nil {
			if _, err := exec.LookPath("systemctl"); err == nil {
				return "systemctl restart realmkeep.service"
			}
		}
	}
	return ""
}

func buildRestartFunc(explicitCmd string) func(context.Context) error {
	return func(ctx context.Context) error {
		cmdStr := resolveRestartCmd(explicitCmd)
		if cmdStr == "" {
			return fmt.Errorf("self-update restart command not configured (pass --restart-cmd or set REALMKEEP_RESTART_CMD)")
		}
		cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
		out, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return fmt.Errorf("restart command %q failed (%w): %s", cmdStr, err, msg)
			}
			return fmt.Errorf("restart command %q failed: %w", cmdStr, err)
		}
		return nil
	}
}

func buildDetachedHelperFunc(healthzURL, explicitRestartCmd string) func(context.Context, string, string) error {
	return func(ctx context.Context, binaryPath, backupPath string) error {
		helperArgs := []string{
			"self-update",
			"--apply-helper",
			"--binary", binaryPath,
			"--backup", backupPath,
		}
		if strings.TrimSpace(healthzURL) != "" {
			helperArgs = append(helperArgs, "--healthz-url", healthzURL)
		}
		if cmdStr := resolveRestartCmd(explicitRestartCmd); cmdStr != "" {
			helperArgs = append(helperArgs, "--restart-cmd", cmdStr)
		}

		// Under systemd, run in a transient scope/unit so restarting
		// realmkeep.service does not SIGTERM the healthz/rollback helper.
		if os.Geteuid() == 0 {
			if _, err := os.Stat("/run/systemd/system"); err == nil {
				if srPath, err := exec.LookPath("systemd-run"); err == nil {
					unitName := fmt.Sprintf("realmkeep-selfupdate-%d", time.Now().UnixNano())
					srArgs := append([]string{"--no-block", "--collect", "--unit=" + unitName, "--", binaryPath}, helperArgs...)
					cmd := exec.CommandContext(ctx, srPath, srArgs...)
					if out, err := cmd.CombinedOutput(); err != nil {
						return fmt.Errorf("launch detached self-update unit: %w (%s)", err, strings.TrimSpace(string(out)))
					}
					return nil
				}
			}
		}

		cmd := exec.Command(binaryPath, helperArgs...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("launch detached self-update helper: %w", err)
		}
		_ = cmd.Process.Release()
		return nil
	}
}

func buildHealthzURL(listenAddr string) string {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		return "http://127.0.0.1:8080/healthz"
	}
	if strings.HasPrefix(addr, ":") {
		return "http://127.0.0.1" + addr + "/healthz"
	}
	if strings.HasPrefix(addr, "0.0.0.0:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:") + "/healthz"
	}
	return "http://" + addr + "/healthz"
}

func cliActor() core.Actor {
	return core.Actor{
		Type: core.ActorCLI,
		ID:   currentUser(),
	}
}

func currentUser() string {
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.Username) != "" {
		return u.Username
	}
	if env := strings.TrimSpace(os.Getenv("USER")); env != "" {
		return env
	}
	return "cli"
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `realmkeep — Ubuntu homelab & dedicated game server appliance

Usage:
  realmkeep <command> [flags]

Commands:
  serve         Run the realmkeep daemon, watchers, Discord bot, and Web UI
  profile       Profile host hardware and recommend paths/RAM limits
  doctor        Check CGNAT, port reachability, UFW/DOCKER-USER, and disk/SMART health
  deploy        Deploy a game server from the catalog
  start         Start a game server instance
  stop          Stop a game server instance
  restart       Restart a game server instance
  logs          Stream or print game server container logs
  status        Show host and instance status
  backup        Create, list, restore, or delete local backups
  export        Export declarative realmkeep.yaml (optionally age-encrypted)
  import        Import declarative realmkeep.yaml into the service
  usb           Build or download an unattended installer ISO and flash it to a USB drive
  iso           Generate a CIDATA seed ISO or remaster a local Ubuntu ISO
  self-update     Check for and apply verified binary self-updates
  reset-password  Reset the Web UI admin password and invalidate existing sessions
  version         Print realmkeep version
`)
}
