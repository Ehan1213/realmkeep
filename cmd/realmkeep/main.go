package main

import (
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

	"github.com/Ehan1213/realmkeep/internal/ansible"
	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/discord"
	"github.com/Ehan1213/realmkeep/internal/docker"
	"github.com/Ehan1213/realmkeep/internal/doctor"
	"github.com/Ehan1213/realmkeep/internal/profile"
	"github.com/Ehan1213/realmkeep/internal/query"
	"github.com/Ehan1213/realmkeep/internal/selfupdate"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/updates"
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
		return runISO(args[1:], stdout, stderr)
	case "self-update":
		return runSelfUpdate(args[1:], stdout, stderr)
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
	doc := &doctor.Runner{
		Firewall: fw,
		Store:    st,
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
	updater := &selfupdate.Updater{
		CurrentVersion: version,
		BinaryPath:     binPath,
		HealthzURL:     buildHealthzURL(cfg.ListenAddr),
		RestartFunc:    buildRestartFunc(restartCmd),
	}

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
	})
	if err != nil {
		return fmt.Errorf("init service: %w", err)
	}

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
		ctx:    ctx,
		svc:    svc,
		logger: logger,
	}
	if err := discordMgr.reload(ctx); err != nil {
		logger.Warn("initial discord bot startup failed", "err", err)
	}
	defer discordMgr.stop()

	if err := svc.ReconcileAutoStart(ctx); err != nil {
		logger.Warn("auto-start reconciliation encountered error", "err", err)
	}
	svc.StartWatchers(ctx)

	webDeps := web.WebDeps{
		HostID:         cfg.HostID,
		Profiler:       profiler,
		Doctor:         doc,
		Catalog:        cat,
		BotRestartFunc: discordMgr.reload,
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

	if err := srv.ListenAndServe(ctx); err != nil {
		return fmt.Errorf("http server: %w", err)
	}
	logger.Info("realmkeep daemon stopped cleanly")
	return nil
}

type discordManager struct {
	mu     sync.Mutex
	ctx    context.Context
	svc    *core.Service
	logger *slog.Logger
	bot    *discord.Bot
}

func (m *discordManager) reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.bot != nil {
		_ = m.bot.Stop()
		m.bot = nil
	}

	st, err := m.svc.GetSetting(ctx, "discord.config_json")
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		return err
	}

	var cfg discord.BotConfig
	if strings.TrimSpace(st.Value) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(st.Value), &cfg); err != nil {
		return fmt.Errorf("decode discord.config_json: %w", err)
	}
	if !cfg.Enabled {
		m.svc.ReplaceNotifier(discord.NewBot(discord.BotConfig{Enabled: false}))
		return nil
	}

	bot := discord.NewBotWithSession(cfg, m.svc, nil)
	m.svc.ReplaceNotifier(bot)
	runCtx := m.ctx
	if runCtx == nil {
		runCtx = ctx
	}
	if err := bot.Start(runCtx); err != nil {
		return err
	}
	m.bot = bot
	if m.logger != nil {
		m.logger.Info("discord bot started", "guild_id", cfg.GuildID)
	}
	return nil
}

func (m *discordManager) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bot != nil {
		_ = m.bot.Stop()
		m.bot = nil
	}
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
  iso           Generate an Ubuntu Server LTS Autoinstall CIDATA seed ISO
  self-update   Check for and apply verified binary self-updates
  version       Print realmkeep version
`)
}
