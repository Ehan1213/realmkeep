package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/doctor"
	"github.com/Ehan1213/realmkeep/internal/iso"
	"github.com/Ehan1213/realmkeep/internal/query"
	"github.com/Ehan1213/realmkeep/internal/selfupdate"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/updates"
	"github.com/Ehan1213/realmkeep/internal/usb"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

type kvSliceFlag []string

func (k *kvSliceFlag) String() string {
	return strings.Join(*k, ",")
}

func (k *kvSliceFlag) Set(val string) error {
	if !strings.Contains(val, "=") {
		return fmt.Errorf("expected key=value, got %q", val)
	}
	*k = append(*k, val)
	return nil
}

// parseFlagsFlexible allows flags to appear before or after positional arguments.
func parseFlagsFlexible(fs *flag.FlagSet, args []string) error {
	boolFlags := make(map[string]bool)
	valueFlags := make(map[string]bool)
	type boolFlag interface {
		IsBoolFlag() bool
	}
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			boolFlags[f.Name] = true
		} else {
			valueFlags[f.Name] = true
		}
	})

	var reordered []string
	var positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if eqIdx := strings.IndexByte(name, '='); eqIdx >= 0 {
			reordered = append(reordered, arg)
			continue
		}
		if boolFlags[name] {
			reordered = append(reordered, arg)
			continue
		}
		if valueFlags[name] {
			reordered = append(reordered, arg)
			if i+1 < len(args) {
				i++
				reordered = append(reordered, args[i])
			}
			continue
		}
		// Unknown or help flag; let fs.Parse report it naturally.
		reordered = append(reordered, arg)
	}

	return fs.Parse(append(reordered, positionals...))
}

func explicitFlags(fs *flag.FlagSet) map[string]bool {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		set[f.Name] = true
	})
	return set
}

type cliServiceBundle struct {
	store *store.SQLiteStore
	svc   *core.Service
}

func (b *cliServiceBundle) close() {
	if b != nil && b.store != nil {
		_ = b.store.Close()
	}
}

func openCLIService(ctx context.Context, cfg config.RuntimeConfig, profileFixture, simBinary string) (*cliServiceBundle, error) {
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}

	profiler, err := buildProfiler(profileFixture)
	if err != nil {
		_ = st.Close()
		return nil, err
	}

	fw := &doctor.UFWFirewall{}
	pubIPFn := doctor.DefaultPublicIPFunc(nil)
	doc := &doctor.Runner{
		Firewall:      fw,
		Store:         st,
		PublicIPFunc:  pubIPFn,
		PortProbeFunc: doctor.DefaultPortProbeFunc(pubIPFn),
	}

	cat, err := catalog.NewRegistry()
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("load catalog: %w", err)
	}

	queryRouter := query.NewRouter()
	backupDir := filepath.Join(cfg.DataDir, "backups")
	if h, hErr := st.GetHost(ctx, cfg.HostID); hErr == nil && h != nil && strings.TrimSpace(h.BackupPath) != "" {
		if !cfg.DevMode && cfg.DataDir == "/srv/realmkeep" {
			backupDir = h.BackupPath
		}
	}

	dockerRunner := buildDockerRunner(cfg.DataDir, simBinary)
	setWorkDirsFromInstances(ctx, st, dockerRunner)

	svc, err := core.NewService(core.Dependencies{
		Store:          st,
		Profiler:       profiler,
		Docker:         dockerRunner,
		Firewall:       fw,
		Query:          queryRouter,
		UpdateChecker:  updates.NewChecker(),
		BackupDest:     &backup.LocalDestination{BaseDir: backupDir},
		Catalog:        cat,
		Translator:     diagnose.NewTranslator(),
		Doctor:         doc,
		LogIngestor:    queryRouter,
		PlayerOverride: queryRouter,
	})
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("init service: %w", err)
	}

	return &cliServiceBundle{store: st, svc: svc}, nil
}

func resolveCLIInstance(ctx context.Context, svc *core.Service, hostID, ref string) (*core.Instance, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("%w: instance slug or id is required", core.ErrInvalidInput)
	}

	instances, err := svc.ListInstances(ctx, hostID)
	if err != nil {
		return nil, err
	}
	if len(instances) == 0 && hostID != "" {
		instances, err = svc.ListInstances(ctx, "")
		if err != nil {
			return nil, err
		}
	}

	for i := range instances {
		if instances[i].ID == ref || strings.EqualFold(instances[i].Slug, ref) {
			cp := instances[i]
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("%w: instance %q", core.ErrNotFound, ref)
}

func runProfile(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	fixturePath := os.Getenv("REALMKEEP_PROFILE_FIXTURE")
	var backupDir string
	var jsonOut, save bool

	fs := newFlagSet("profile", stderr)
	fs.StringVar(&fixturePath, "fixture", fixturePath, "Path to hardware profile fixture JSON")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	fs.BoolVar(&save, "save", false, "Persist profiled host into SQLite")
	fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	fs.StringVar(&backupDir, "backup-dir", "", "Override backup directory")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	setFlags := explicitFlags(fs)

	ctx := context.Background()
	var prof *core.HostProfile
	var rec *core.ProfileRecommendation

	if save {
		bundle, err := openCLIService(ctx, cfg, fixturePath, "")
		if err != nil {
			return err
		}
		defer bundle.close()

		prof, rec, err = bundle.svc.ProfileHost(ctx, cliActor(), cfg.HostID)
		if err != nil {
			return err
		}
		if setFlags["data-dir"] || setFlags["backup-dir"] {
			h, getErr := bundle.store.GetHost(ctx, cfg.HostID)
			if getErr != nil {
				return getErr
			}
			if setFlags["data-dir"] {
				h.DataPath = filepath.Join(cfg.DataDir, "games")
				rec.DataPath = h.DataPath
				if !setFlags["backup-dir"] {
					h.BackupPath = filepath.Join(cfg.DataDir, "backups")
					rec.BackupPath = h.BackupPath
				}
			}
			if setFlags["backup-dir"] {
				h.BackupPath = backupDir
				rec.BackupPath = h.BackupPath
			}
			if err := bundle.svc.RegisterHost(ctx, cliActor(), h); err != nil {
				return err
			}
		}
	} else {
		profiler, err := buildProfiler(fixturePath)
		if err != nil {
			return err
		}
		prof, err = profiler.Profile(ctx)
		if err != nil {
			return err
		}
		rec, err = profiler.Recommend(prof)
		if err != nil {
			return err
		}
		if setFlags["data-dir"] {
			rec.DataPath = filepath.Join(cfg.DataDir, "games")
			if !setFlags["backup-dir"] {
				rec.BackupPath = filepath.Join(cfg.DataDir, "backups")
			}
		}
		if setFlags["backup-dir"] {
			rec.BackupPath = backupDir
		}
	}

	if jsonOut {
		return writeJSONOut(stdout, map[string]any{
			"profile":        prof,
			"recommendation": rec,
		})
	}

	fmt.Fprintf(stdout, "Hostname: %s\n", prof.Hostname)
	fmt.Fprintf(stdout, "OS:       %s\n", prof.OSVersion)
	fmt.Fprintf(stdout, "CPU:      %s (%d cores)\n", prof.CPUModel, prof.CPUCores)
	fmt.Fprintf(stdout, "RAM:      %d MB total (%d MB available, %d MB swap)\n", prof.RAMTotalMB, prof.RAMAvailMB, prof.SwapTotalMB)
	fmt.Fprintf(stdout, "DataPath: %s\n", rec.DataPath)
	fmt.Fprintf(stdout, "Backups:  %s\n", rec.BackupPath)
	fmt.Fprintf(stdout, "Usable:   %d MB (OS reserve: %d MB)\n", rec.UsableGameRAMMB, rec.OSReserveRAMMB)
	if save {
		fmt.Fprintf(stdout, "Saved host %q to %s\n", cfg.HostID, cfg.DBPath)
	}
	return nil
}

func runDoctor(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	var jsonOut bool

	fs := newFlagSet("doctor", stderr)
	fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", "")
	if err != nil {
		return err
	}
	defer bundle.close()

	report, err := bundle.svc.RunDoctor(ctx, cliActor(), cfg.HostID)
	if err != nil {
		return err
	}

	if jsonOut {
		return writeJSONOut(stdout, report)
	}

	fmt.Fprintf(stdout, "Doctor report for host %q:\n", report.HostID)
	for _, chk := range report.Checks {
		fmt.Fprintf(stdout, "  [%-4s] %-26s %s\n", strings.ToUpper(string(chk.Status)), chk.Name, chk.Summary)
		if chk.Suggestion != "" {
			fmt.Fprintf(stdout, "         suggestion: %s\n", chk.Suggestion)
		}
	}
	return nil
}

func runDeploy(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
	var gameID, slug, name string
	var ramMB, ramLimitMB int64
	var cpus float64
	var idleTimeout int
	var autoStart, startAfter, jsonOut bool
	var cfgPairs, envPairs, portPairs kvSliceFlag

	fs := newFlagSet("deploy", stderr)
	fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
	fs.StringVar(&gameID, "game", "", "Catalog game ID (required)")
	fs.StringVar(&slug, "slug", "", "Instance slug (required)")
	fs.StringVar(&name, "name", "", "Display name")
	fs.Int64Var(&ramMB, "ram", 0, "RAM reservation in MB")
	fs.Int64Var(&ramLimitMB, "ram-limit", 0, "RAM hard limit in MB")
	fs.Float64Var(&cpus, "cpus", 0, "CPU limit")
	fs.IntVar(&idleTimeout, "idle-timeout", 0, "Idle auto-stop timeout in minutes")
	fs.BoolVar(&autoStart, "auto-start", false, "Start on daemon boot")
	fs.BoolVar(&startAfter, "start", false, "Start immediately after deploy")
	fs.Var(&cfgPairs, "config", "Config key=val (repeatable)")
	fs.Var(&envPairs, "env", "Environment key=val (repeatable)")
	fs.Var(&portPairs, "port", "Port override purpose=port (repeatable)")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	setFlags := explicitFlags(fs)

	if strings.TrimSpace(gameID) == "" || strings.TrimSpace(slug) == "" {
		return fmt.Errorf("%w: --game and --slug are required", core.ErrInvalidInput)
	}

	cfgMap := parseKVPairs(cfgPairs)
	envMap := parseKVPairs(envPairs)
	portMap := make(map[string]int)
	for k, v := range parseKVPairs(portPairs) {
		p, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("%w: invalid port override %s=%s", core.ErrInvalidInput, k, v)
		}
		portMap[k] = p
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", simBinary)
	if err != nil {
		return err
	}
	defer bundle.close()

	if h, hErr := bundle.store.GetHost(ctx, cfg.HostID); errors.Is(hErr, core.ErrNotFound) {
		if _, _, profErr := bundle.svc.ProfileHost(ctx, cliActor(), cfg.HostID); profErr != nil {
			hostname, _ := os.Hostname()
			if hostname == "" {
				hostname = cfg.HostID
			}
			if regErr := bundle.svc.RegisterHost(ctx, cliActor(), &core.Host{
				ID:         cfg.HostID,
				Name:       hostname,
				Hostname:   hostname,
				DataPath:   filepath.Join(cfg.DataDir, "games"),
				BackupPath: filepath.Join(cfg.DataDir, "backups"),
				IsLocal:    true,
			}); regErr != nil {
				return regErr
			}
		} else if setFlags["data-dir"] {
			if loaded, getErr := bundle.store.GetHost(ctx, cfg.HostID); getErr == nil && loaded != nil {
				loaded.DataPath = filepath.Join(cfg.DataDir, "games")
				loaded.BackupPath = filepath.Join(cfg.DataDir, "backups")
				if regErr := bundle.svc.RegisterHost(ctx, cliActor(), loaded); regErr != nil {
					return regErr
				}
			}
		}
	} else if hErr != nil {
		return hErr
	} else if setFlags["data-dir"] && h != nil {
		h.DataPath = filepath.Join(cfg.DataDir, "games")
		if strings.TrimSpace(h.BackupPath) == "" {
			h.BackupPath = filepath.Join(cfg.DataDir, "backups")
		}
		if regErr := bundle.svc.RegisterHost(ctx, cliActor(), h); regErr != nil {
			return regErr
		}
	}

	inst, allocs, err := bundle.svc.DeployInstance(ctx, cliActor(), core.DeployInstanceRequest{
		HostID:           cfg.HostID,
		Slug:             slug,
		GameID:           gameID,
		DisplayName:      name,
		AutoStart:        autoStart,
		RAMReservationMB: ramMB,
		RAMLimitMB:       ramLimitMB,
		CPULimit:         cpus,
		IdleTimeoutMin:   idleTimeout,
		Config:           cfgMap,
		Env:              envMap,
		PortOverrides:    portMap,
		StartAfterDeploy: startAfter,
	})
	if err != nil {
		return err
	}

	if jsonOut {
		return writeJSONOut(stdout, map[string]any{
			"instance": inst,
			"ports":    allocs,
		})
	}

	fmt.Fprintf(stdout, "Deployed %s (%s) id=%s status=%s\n", inst.Slug, inst.GameID, inst.ID, inst.Status)
	for _, p := range allocs {
		fmt.Fprintf(stdout, "  port %-6s %s:%d -> %d/%s\n", p.Purpose, p.BindAddr, p.HostPort, p.ContainerPort, p.Protocol)
	}
	return nil
}

func runStart(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
	var jsonOut bool

	fs := newFlagSet("start", stderr)
	fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("%w: usage: realmkeep start <slug|id>", core.ErrInvalidInput)
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", simBinary)
	if err != nil {
		return err
	}
	defer bundle.close()

	inst, err := resolveCLIInstance(ctx, bundle.svc, cfg.HostID, fs.Arg(0))
	if err != nil {
		return err
	}

	res, err := bundle.svc.StartInstance(ctx, cliActor(), inst.ID)
	if err != nil {
		return err
	}

	if jsonOut {
		return writeJSONOut(stdout, res)
	}
	fmt.Fprintf(stdout, "Started %s (%s)\n", res.Instance.Slug, res.Instance.ID)
	if len(res.EvictedSlugs) > 0 {
		fmt.Fprintf(stdout, "Evicted idle servers: %s (reclaimed %d MB RAM)\n", strings.Join(res.EvictedSlugs, ", "), res.ReclaimedRAMMB)
	}
	return nil
}

func runStop(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
	var force bool

	fs := newFlagSet("stop", stderr)
	fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
	fs.BoolVar(&force, "force", false, "Force stop even if players are online")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("%w: usage: realmkeep stop <slug|id> [--force]", core.ErrInvalidInput)
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", simBinary)
	if err != nil {
		return err
	}
	defer bundle.close()

	inst, err := resolveCLIInstance(ctx, bundle.svc, cfg.HostID, fs.Arg(0))
	if err != nil {
		return err
	}

	if err := bundle.svc.StopInstance(ctx, cliActor(), inst.ID, force); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Stopped %s (%s)\n", inst.Slug, inst.ID)
	return nil
}

func runRestart(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")

	fs := newFlagSet("restart", stderr)
	fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("%w: usage: realmkeep restart <slug|id>", core.ErrInvalidInput)
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", simBinary)
	if err != nil {
		return err
	}
	defer bundle.close()

	inst, err := resolveCLIInstance(ctx, bundle.svc, cfg.HostID, fs.Arg(0))
	if err != nil {
		return err
	}

	if err := bundle.svc.RestartInstance(ctx, cliActor(), inst.ID); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Restarted %s (%s)\n", inst.Slug, inst.ID)
	return nil
}

func runLogs(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
	tail := 100
	var follow, timestamps bool

	fs := newFlagSet("logs", stderr)
	fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
	fs.IntVar(&tail, "tail", 100, "Number of lines to tail")
	fs.BoolVar(&follow, "follow", false, "Follow log output")
	fs.BoolVar(&timestamps, "timestamps", false, "Show timestamps")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("%w: usage: realmkeep logs <slug|id> [--tail N] [--follow]", core.ErrInvalidInput)
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", simBinary)
	if err != nil {
		return err
	}
	defer bundle.close()

	inst, err := resolveCLIInstance(ctx, bundle.svc, cfg.HostID, fs.Arg(0))
	if err != nil {
		return err
	}

	rc, err := bundle.svc.InstanceLogs(ctx, inst.ID, core.LogOptions{
		Tail:       tail,
		Follow:     follow,
		Timestamps: timestamps,
	})
	if err != nil {
		return err
	}
	defer rc.Close()

	_, err = io.Copy(stdout, rc)
	return err
}

func runStatus(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
	var hostFilter string
	var jsonOut bool

	fs := newFlagSet("status", stderr)
	fs.StringVar(&hostFilter, "host", "", "Filter by host ID")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", simBinary)
	if err != nil {
		return err
	}
	defer bundle.close()

	hosts, err := bundle.svc.ListHosts(ctx)
	if err != nil {
		return err
	}
	if hostFilter != "" {
		var filtered []core.Host
		for _, h := range hosts {
			if h.ID == hostFilter {
				filtered = append(filtered, h)
			}
		}
		hosts = filtered
	}

	instances, err := bundle.svc.ListInstances(ctx, hostFilter)
	if err != nil {
		return err
	}

	type instanceStatusView struct {
		Instance core.Instance         `json:"instance"`
		Info     *core.ContainerInfo   `json:"info,omitempty"`
		Stats    *core.ContainerStats  `json:"stats,omitempty"`
		Players  *core.PlayerStatus    `json:"players,omitempty"`
		Ports    []core.PortAllocation `json:"ports,omitempty"`
	}

	views := make([]instanceStatusView, 0, len(instances))
	for _, inst := range instances {
		cur, info, stats, players, stErr := bundle.svc.GetInstanceStatus(ctx, inst.ID)
		if stErr == nil && cur != nil {
			inst = *cur
		}
		ports, _ := bundle.svc.Store().ListInstancePorts(ctx, inst.ID)
		views = append(views, instanceStatusView{
			Instance: inst,
			Info:     info,
			Stats:    stats,
			Players:  players,
			Ports:    ports,
		})
	}

	if jsonOut {
		return writeJSONOut(stdout, map[string]any{
			"hosts":     hosts,
			"instances": views,
		})
	}

	fmt.Fprintf(stdout, "Hosts (%d):\n", len(hosts))
	for _, h := range hosts {
		fmt.Fprintf(stdout, "  %-12s %-20s RAM=%dMB data=%s\n", h.ID, h.Name, h.RAMTotalMB, h.DataPath)
	}
	fmt.Fprintf(stdout, "Instances (%d):\n", len(views))
	for _, v := range views {
		playerStr := "-"
		if v.Players != nil {
			playerStr = fmt.Sprintf("%d/%d", v.Players.Online, v.Players.Max)
		}
		updStr := ""
		if v.Instance.UpdateAvailable {
			updStr = fmt.Sprintf(" [update: %s]", v.Instance.AvailableVersion)
		}
		fmt.Fprintf(stdout, "  %-16s %-12s status=%-10s ram=%dMB players=%s%s\n",
			v.Instance.Slug, v.Instance.GameID, v.Instance.Status, v.Instance.RAMReservationMB, playerStr, updStr)
	}
	return nil
}

func runBackup(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: usage: realmkeep backup <create|list|restore|delete> ...", core.ErrInvalidInput)
	}

	sub := args[0]
	rest := args[1:]
	ctx := context.Background()

	switch sub {
	case "create":
		cfg := config.Default()
		var kindStr, tag string
		var jsonOut bool
		fs := newFlagSet("backup create", stderr)
		fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
		fs.StringVar(&kindStr, "kind", string(core.BackupKindManual), "Backup kind")
		fs.StringVar(&tag, "tag", "", "Backup tag")
		fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
		fs.BoolVar(&jsonOut, "json", false, "Output JSON")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("%w: usage: realmkeep backup create <slug|id>", core.ErrInvalidInput)
		}

		bundle, err := openCLIService(ctx, cfg, "", "")
		if err != nil {
			return err
		}
		defer bundle.close()

		inst, err := resolveCLIInstance(ctx, bundle.svc, cfg.HostID, fs.Arg(0))
		if err != nil {
			return err
		}

		b, err := bundle.svc.BackupInstance(ctx, cliActor(), inst.ID, core.BackupKind(kindStr), tag)
		if err != nil {
			return err
		}
		if jsonOut {
			return writeJSONOut(stdout, b)
		}
		fmt.Fprintf(stdout, "Created backup %s (%d bytes) at %s\n", b.ID, b.SizeBytes, b.ArchivePath)
		return nil

	case "list":
		cfg := config.Default()
		var jsonOut bool
		fs := newFlagSet("backup list", stderr)
		fs.StringVar(&cfg.HostID, "host", cfg.HostID, "Host ID")
		fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
		fs.BoolVar(&jsonOut, "json", false, "Output JSON")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}

		bundle, err := openCLIService(ctx, cfg, "", "")
		if err != nil {
			return err
		}
		defer bundle.close()

		var instID string
		if fs.NArg() >= 1 {
			inst, err := resolveCLIInstance(ctx, bundle.svc, cfg.HostID, fs.Arg(0))
			if err != nil {
				return err
			}
			instID = inst.ID
		}
		list, err := bundle.svc.ListBackups(ctx, instID)
		if err != nil {
			return err
		}
		if jsonOut {
			return writeJSONOut(stdout, list)
		}
		for _, b := range list {
			fmt.Fprintf(stdout, "%-22s %-18s kind=%-10s size=%d tag=%q\n", b.ID, b.InstanceID, b.Kind, b.SizeBytes, b.Tag)
		}
		return nil

	case "restore":
		cfg := config.Default()
		simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
		fs := newFlagSet("backup restore", stderr)
		fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
		fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("%w: usage: realmkeep backup restore <backup-id>", core.ErrInvalidInput)
		}

		bundle, err := openCLIService(ctx, cfg, "", simBinary)
		if err != nil {
			return err
		}
		defer bundle.close()

		if err := bundle.svc.RestoreBackup(ctx, cliActor(), fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Restored backup %s\n", fs.Arg(0))
		return nil

	case "delete":
		cfg := config.Default()
		fs := newFlagSet("backup delete", stderr)
		fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("%w: usage: realmkeep backup delete <backup-id>", core.ErrInvalidInput)
		}

		bundle, err := openCLIService(ctx, cfg, "", "")
		if err != nil {
			return err
		}
		defer bundle.close()

		if err := bundle.svc.DeleteBackup(ctx, cliActor(), fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Deleted backup %s\n", fs.Arg(0))
		return nil

	default:
		return fmt.Errorf("unknown backup subcommand %q (expected create, list, restore, or delete)", sub)
	}
}

func runExport(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	var hostID, outPath, passphrase string
	var includeSecrets bool

	fs := newFlagSet("export", stderr)
	fs.StringVar(&hostID, "host", "", "Host ID (defaults to first host)")
	fs.StringVar(&outPath, "out", "realmkeep.yaml", "Output file path (or '-' for stdout)")
	fs.BoolVar(&includeSecrets, "include-secrets", false, "Include secrets instead of redacting")
	fs.StringVar(&passphrase, "passphrase", "", "Optional age encryption passphrase")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", "")
	if err != nil {
		return err
	}
	defer bundle.close()

	data, err := config.ExportYAML(ctx, bundle.store, hostID, config.ExportOptions{
		IncludeSecrets: includeSecrets,
		Passphrase:     passphrase,
	})
	if err != nil {
		return err
	}

	if outPath == "-" {
		_, err = stdout.Write(data)
		return err
	}

	perm := os.FileMode(0o644)
	if includeSecrets || passphrase != "" {
		perm = 0o600
	}
	if err := os.WriteFile(outPath, data, perm); err != nil {
		return fmt.Errorf("write export file %q: %w", outPath, err)
	}
	fmt.Fprintf(stdout, "Exported configuration to %s (%d bytes)\n", outPath, len(data))
	return nil
}

func runImport(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	simBinary := os.Getenv("REALMKEEP_SIM_BINARY")
	var filePath, passphrase string
	var jsonOut bool

	fs := newFlagSet("import", stderr)
	fs.StringVar(&filePath, "file", "", "Path to realmkeep.yaml (required)")
	fs.StringVar(&passphrase, "passphrase", "", "Decryption passphrase for age-encrypted YAML")
	fs.StringVar(&simBinary, "sim-binary", simBinary, "Path to dummy-game binary")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if strings.TrimSpace(filePath) == "" {
		return fmt.Errorf("%w: --file is required", core.ErrInvalidInput)
	}

	raw, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read import file %q: %w", filePath, err)
	}

	ctx := context.Background()
	bundle, err := openCLIService(ctx, cfg, "", simBinary)
	if err != nil {
		return err
	}
	defer bundle.close()

	res, err := config.ImportYAML(ctx, bundle.svc, cliActor(), raw, passphrase)
	if err != nil {
		return err
	}

	if jsonOut {
		return writeJSONOut(stdout, res)
	}
	fmt.Fprintf(stdout, "Imported host %s (settings=%d deployed=%d skipped=%d)\n",
		res.HostID, res.SettingsRestored, len(res.InstancesDeployed), len(res.InstancesSkipped))
	return nil
}

const (
	ubuntu2404ReleasesBaseURL = "https://releases.ubuntu.com/24.04/"
	ubuntu2404SHA256SumsURL   = ubuntu2404ReleasesBaseURL + "SHA256SUMS"
	defaultUbuntuISOURL       = ubuntu2404ReleasesBaseURL + "ubuntu-24.04.2-live-server-amd64.iso"
)

func parseUbuntu2404LiveServerISO(sha256sums string) (string, bool) {
	bestName := ""
	bestPatch := -1
	for _, line := range strings.Split(sha256sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if strings.ContainsAny(name, `/\`) {
			continue
		}
		if !strings.HasPrefix(name, "ubuntu-24.04.") || !strings.HasSuffix(name, "-live-server-amd64.iso") {
			continue
		}
		mid := strings.TrimPrefix(name, "ubuntu-24.04.")
		mid = strings.TrimSuffix(mid, "-live-server-amd64.iso")
		if mid == "" {
			continue
		}
		patch, err := strconv.Atoi(mid)
		if err != nil || patch < 0 {
			continue
		}
		if patch > bestPatch {
			bestPatch = patch
			bestName = name
		}
	}
	if bestName == "" {
		return "", false
	}
	return bestName, true
}

func resolveLatestUbuntuISOURL(ctx context.Context, sumsURL, baseURL, fallbackURL string, client *http.Client) string {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return fallbackURL
	}
	resp, err := client.Do(req)
	if err != nil {
		return fallbackURL
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fallbackURL
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return fallbackURL
	}
	name, ok := parseUbuntu2404LiveServerISO(string(raw))
	if !ok {
		return fallbackURL
	}
	return strings.TrimRight(baseURL, "/") + "/" + name
}

func runISO(args []string, usbMode bool, stdout, stderr io.Writer) error {
	var outPath, hostname, username, sshKey, configPath, networkPath, mirror, binaryURL, staticBinary, ubuntuISO, ubuntuURL, prebuiltURL, flashDevice, wifiSSID, wifiPassword, storageMode, mcpMode string
	var dailyBackups, waitReady, noWait, listUSB, flashNow, noFlash, verifyFlash, assumeYes bool

	cmdName := "iso"
	if usbMode {
		cmdName = "usb"
	}

	fs := newFlagSet(cmdName, stderr)
	fs.StringVar(&outPath, "out", "", "Output ISO path (default: realmkeep-installer.iso for usb/all-in-one, seed.iso for seed)")
	fs.StringVar(&outPath, "o", "", "Shorthand for --out")
	fs.StringVar(&hostname, "hostname", "realmkeep", "Target system hostname")
	fs.StringVar(&storageMode, "storage-mode", string(usb.StorageAuto), "Target OS disk mode (auto or hdd_only)")
	fs.StringVar(&mcpMode, "mcp-mode", string(usb.MCPInstallNone), "Initial MCP / skills mode (none, readonly, or operator)")
	fs.BoolVar(&dailyBackups, "daily-backups", true, "Enable automated daily backups on first boot")
	fs.StringVar(&username, "user", "realmkeep", "Admin SSH username")
	fs.StringVar(&sshKey, "ssh-key", "", "Optional SSH public key string")
	fs.StringVar(&configPath, "config", "", "Optional realmkeep.yaml to embed")
	fs.StringVar(&networkPath, "network", "", "Optional netplan network-config YAML to embed")
	fs.StringVar(&mirror, "mirror", "", "Optional Ubuntu APT mirror URL")
	fs.StringVar(&binaryURL, "binary-url", "", "Optional realmkeep binary download URL")
	fs.StringVar(&staticBinary, "static-binary", "", "Optional local static realmkeep binary to bundle")
	fs.StringVar(&ubuntuISO, "ubuntu-iso", "", "Optional Ubuntu Server LTS ISO to remaster into a single bootable USB ISO (requires xorriso)")
	fs.StringVar(&ubuntuURL, "ubuntu-url", defaultUbuntuISOURL, "Ubuntu Server LTS ISO download URL used by `realmkeep usb` when no local ISO is provided")
	fs.StringVar(&prebuiltURL, "prebuilt-url", usb.DefaultPrebuiltISOManifestURL, "Pre-built realmkeep-installer.iso manifest (.json) or direct ISO download URL used when xorriso is unavailable")
	fs.BoolVar(&listUSB, "list-usb", false, "List detected removable USB drives and exit")
	fs.BoolVar(&flashNow, "flash", false, "Flash the generated ISO directly to a removable USB drive")
	fs.BoolVar(&noFlash, "no-flash", false, "Skip interactive USB flashing prompt after building the ISO")
	fs.StringVar(&flashDevice, "device", "", "Target removable USB device path to flash (implies --flash)")
	fs.StringVar(&wifiSSID, "wifi-ssid", "", "Optional Wi-Fi network name (SSID) for unattended install")
	fs.StringVar(&wifiPassword, "wifi-password", "", "Optional Wi-Fi password (WPA/WPA2)")
	fs.BoolVar(&verifyFlash, "verify", true, "Verify written USB bytes via SHA-256 after flashing")
	fs.BoolVar(&assumeYes, "yes", false, "Skip interactive confirmation prompt before erasing the target USB drive")
	fs.BoolVar(&waitReady, "wait", false, "Wait for the target machine's Web UI to come online and open it in the browser")
	fs.BoolVar(&noWait, "no-wait", false, "Exit immediately after creating/flashing the ISO without waiting to open the Web UI")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	setFlags := explicitFlags(fs)

	if listUSB {
		_, err := usb.PrintRemovableDrives(context.Background(), stdout, nil)
		return err
	}

	if strings.TrimSpace(flashDevice) != "" {
		flashNow = true
	}

	// Allow positional Ubuntu ISO argument: e.g. `realmkeep usb ubuntu.iso` or `realmkeep iso ubuntu.iso`
	if strings.TrimSpace(ubuntuISO) == "" && fs.NArg() > 0 {
		ubuntuISO = strings.TrimSpace(fs.Arg(0))
	}

	if strings.TrimSpace(outPath) == "" {
		if usbMode || strings.TrimSpace(ubuntuISO) != "" {
			outPath = "realmkeep-installer.iso"
		} else {
			outPath = "seed.iso"
		}
	}

	effectiveHostname := strings.ToLower(strings.TrimSpace(hostname))
	if effectiveHostname == "" {
		effectiveHostname = "realmkeep"
	}

	var installCfg *usb.InstallConfig
	if setFlags["storage-mode"] || setFlags["mcp-mode"] || setFlags["daily-backups"] || setFlags["hostname"] {
		backupsCopy := dailyBackups
		ic := usb.InstallConfig{
			Hostname:              effectiveHostname,
			StorageMode:           usb.StorageMode(strings.TrimSpace(storageMode)),
			MCPInstallMode:        usb.MCPInstallMode(strings.TrimSpace(mcpMode)),
			BackupScheduleEnabled: &backupsCopy,
		}
		if err := ic.Validate(); err != nil {
			return fmt.Errorf("%w: %v", core.ErrInvalidInput, err)
		}
		installCfg = &ic
	}

	dashboardURL := fmt.Sprintf("http://%s.local:8080", effectiveHostname)
	isTTY := isTerminalWriter(stdout)
	shouldWait := !noWait && (waitReady || (usbMode && isTTY))

	hasCustomSeed := strings.TrimSpace(sshKey) != "" ||
		strings.TrimSpace(configPath) != "" ||
		strings.TrimSpace(networkPath) != "" ||
		strings.TrimSpace(mirror) != "" ||
		strings.TrimSpace(binaryURL) != "" ||
		strings.TrimSpace(staticBinary) != "" ||
		effectiveHostname != "realmkeep" ||
		(strings.TrimSpace(username) != "" && strings.TrimSpace(username) != "realmkeep")

	_, xorrisoErr := exec.LookPath("xorriso")
	usePrebuilt := usbMode && strings.TrimSpace(ubuntuISO) == "" && xorrisoErr != nil && !hasCustomSeed

	if usePrebuilt {
		fmt.Fprintf(stdout, "xorriso not found locally; downloading pre-built %s...\n", filepath.Base(outPath))
		if _, err := usb.DownloadPrebuiltISO(context.Background(), prebuiltURL, outPath, stdout); err != nil {
			return fmt.Errorf("download pre-built installer ISO (install xorriso to build locally): %w", err)
		}
		if info, statErr := os.Stat(outPath); statErr == nil {
			fmt.Fprintf(stdout, "Downloaded all-in-one bootable ISO to %s (%s)\n", outPath, usb.FormatSize(uint64(info.Size())))
		}
	} else {
		if usbMode && strings.TrimSpace(ubuntuISO) == "" {
			resolved, err := resolveOrDownloadUbuntuISO(context.Background(), ubuntuURL, stdout)
			if err != nil {
				return err
			}
			ubuntuISO = resolved
		}

		buildCfg := iso.BuildConfig{
			Hostname:           hostname,
			Username:           username,
			SSHAuthorizedKey:   sshKey,
			RealmkeepBinaryURL: binaryURL,
			UbuntuMirror:       mirror,
			StaticBinaryPath:   staticBinary,
			WiFiSSID:           strings.TrimSpace(wifiSSID),
			WiFiPassword:       wifiPassword,
			InstallConfig:      installCfg,
		}

		if strings.TrimSpace(configPath) != "" {
			raw, err := os.ReadFile(configPath)
			if err != nil {
				return fmt.Errorf("read config %q: %w", configPath, err)
			}
			buildCfg.ExportedYAML = raw
		}
		if strings.TrimSpace(networkPath) != "" {
			raw, err := os.ReadFile(networkPath)
			if err != nil {
				return fmt.Errorf("read network config %q: %w", networkPath, err)
			}
			buildCfg.NetworkYAML = raw
		}

		if dir := filepath.Dir(outPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create output directory: %w", err)
			}
		}

		if strings.TrimSpace(ubuntuISO) != "" {
			if err := iso.BuildAllInOneISO(context.Background(), ubuntuISO, outPath, buildCfg); err != nil {
				return err
			}
			if info, statErr := os.Stat(outPath); statErr == nil {
				fmt.Fprintf(stdout, "Generated all-in-one bootable ISO at %s (%s)\n", outPath, usb.FormatSize(uint64(info.Size())))
			} else {
				fmt.Fprintf(stdout, "Generated all-in-one bootable ISO at %s\n", outPath)
			}
		} else {
			f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return fmt.Errorf("create iso %q: %w", outPath, err)
			}
			buildErr := iso.BuildCIDATAISO(f, buildCfg)
			closeErr := f.Close()
			if buildErr != nil {
				_ = os.Remove(outPath)
				return buildErr
			}
			if closeErr != nil {
				return closeErr
			}

			if info, statErr := os.Stat(outPath); statErr == nil {
				fmt.Fprintf(stdout, "Generated CIDATA seed ISO at %s (%d bytes)\n", outPath, info.Size())
			} else {
				fmt.Fprintf(stdout, "Generated CIDATA seed ISO at %s\n", outPath)
			}
			fmt.Fprintf(stdout, "Post-install URL: %s\n", dashboardURL)
			if shouldWait {
				return waitForDashboardAndOpenBrowser(dashboardURL, stdout)
			}
			return nil
		}
	}

	var wifiCfg *usb.WiFiConfig
	if strings.TrimSpace(wifiSSID) != "" {
		wifiCfg = &usb.WiFiConfig{
			SSID:     strings.TrimSpace(wifiSSID),
			Password: wifiPassword,
		}
	}

	flashed := false
	shouldOfferFlash := !noFlash && (flashNow || (usbMode && isTTY))
	if shouldOfferFlash {
		didFlash, _, err := usb.RunInteractiveFlash(context.Background(), usb.InteractiveFlashOptions{
			ISOPath:       outPath,
			DevicePath:    flashDevice,
			Verify:        verifyFlash,
			AssumeYes:     assumeYes,
			Interactive:   isTTY,
			WiFi:          wifiCfg,
			InstallConfig: installCfg,
			Stdin:         os.Stdin,
			Stdout:        stdout,
		})
		if err != nil {
			return err
		}
		flashed = didFlash
	}

	fmt.Fprintf(stdout, "\nNext steps:\n")
	if flashed {
		fmt.Fprintf(stdout, "  1. Plug the USB drive and an Ethernet cable into your old PC.\n")
		fmt.Fprintf(stdout, "  2. Power on the old PC and boot from the USB drive (usually F12, F2, or Del at startup).\n")
		fmt.Fprintf(stdout, "  3. Wait ~10 minutes for the unattended install to finish.\n")
		fmt.Fprintf(stdout, "  4. Dashboard URL: %s\n", dashboardURL)
	} else {
		fmt.Fprintf(stdout, "  1. Flash %s to a USB drive with `realmkeep usb --flash` (or Rufus / balenaEtcher / Raspberry Pi Imager).\n", outPath)
		fmt.Fprintf(stdout, "  2. Plug the USB drive and an Ethernet cable into your old PC and boot from USB.\n")
		fmt.Fprintf(stdout, "  3. Wait ~10 minutes for the unattended install to finish.\n")
		fmt.Fprintf(stdout, "  4. Dashboard URL: %s\n", dashboardURL)
	}

	if shouldWait {
		return waitForDashboardAndOpenBrowser(dashboardURL, stdout)
	}
	return nil
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return (st.Mode() & os.ModeCharDevice) != 0
}

func waitForDashboardAndOpenBrowser(dashboardURL string, stdout io.Writer) error {
	healthzURL := strings.TrimRight(dashboardURL, "/") + "/healthz"
	fmt.Fprintf(stdout, "\nWaiting for %s to come online (press Ctrl+C to skip)...\n", dashboardURL)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := &http.Client{Timeout: 3 * time.Second}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	check := func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthzURL, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}

	for {
		if check() {
			fmt.Fprintf(stdout, "Realmkeep is online at %s! Opening in your browser...\n", dashboardURL)
			if err := openBrowserURL(dashboardURL); err != nil {
				fmt.Fprintf(stdout, "Could not auto-open browser (%v). Open %s manually.\n", err, dashboardURL)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			fmt.Fprintf(stdout, "\nStopped waiting. Open %s once installation completes.\n", dashboardURL)
			return nil
		case <-ticker.C:
		}
	}
}

func openBrowserURL(targetURL string) error {
	return usb.OpenBrowserURL(targetURL)
}

func resolveOrDownloadUbuntuISO(ctx context.Context, downloadURL string, stdout io.Writer) (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cacheDir) == "" {
		cacheDir = os.TempDir()
	}
	cachedPath := filepath.Join(cacheDir, "realmkeep", "ubuntu-24.04-live-server-amd64.iso")

	// Reuse any local Ubuntu Server LTS ISO already on disk before downloading.
	candidates := []string{
		cachedPath,
		"ubuntu-24.04-live-server-amd64.iso",
		filepath.Join(".dev-qemu", "ubuntu-24.04-live-server-amd64.iso"),
	}
	if matches, err := filepath.Glob("ubuntu-24.04*-live-server-amd64.iso"); err == nil {
		candidates = append(candidates, matches...)
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() > 100*1024*1024 {
			fmt.Fprintf(stdout, "Using local Ubuntu Server ISO: %s\n", p)
			return p, nil
		}
	}

	if downloadURL == defaultUbuntuISOURL {
		downloadURL = resolveLatestUbuntuISOURL(ctx, ubuntu2404SHA256SumsURL, ubuntu2404ReleasesBaseURL, defaultUbuntuISOURL, nil)
	}
	if err := os.MkdirAll(filepath.Dir(cachedPath), 0o755); err != nil {
		return "", fmt.Errorf("create cache dir: %w", err)
	}
	fmt.Fprintf(stdout, "Downloading Ubuntu Server 24.04 LTS ISO to %s...\n", cachedPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("build download request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download Ubuntu ISO: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download Ubuntu ISO: unexpected HTTP %d from %s", resp.StatusCode, downloadURL)
	}

	tmpPath := cachedPath + ".part"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", fmt.Errorf("create temp ISO file: %w", err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("write Ubuntu ISO: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close Ubuntu ISO: %w", err)
	}
	if err := os.Rename(tmpPath, cachedPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("finalize Ubuntu ISO cache: %w", err)
	}
	return cachedPath, nil
}

func runSelfUpdate(args []string, stdout, stderr io.Writer) error {
	var checkOnly, yes, jsonOut, applyHelper bool
	var repo, binPath, backupPath, baseURL, healthzURL string
	restartCmd := os.Getenv("REALMKEEP_RESTART_CMD")

	fs := newFlagSet("self-update", stderr)
	fs.BoolVar(&checkOnly, "check", false, "Only check for available updates")
	fs.BoolVar(&yes, "yes", false, "Confirm applying the binary update")
	fs.BoolVar(&applyHelper, "apply-helper", false, "Internal: run detached restart, /healthz check, and rollback")
	fs.StringVar(&repo, "repo", selfupdate.DefaultRepo, "GitHub repository owner/name")
	fs.StringVar(&binPath, "binary", "", "Target binary path (defaults to current executable)")
	fs.StringVar(&backupPath, "backup", "", "Internal: backup binary path for --apply-helper rollback")
	fs.StringVar(&baseURL, "base-url", selfupdate.DefaultBaseURL, "GitHub API base URL")
	fs.StringVar(&healthzURL, "healthz-url", "", "Optional /healthz URL to verify after swap")
	fs.StringVar(&restartCmd, "restart-cmd", restartCmd, "Command used to restart the daemon after binary swap")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	if strings.TrimSpace(binPath) == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable path: %w", err)
		}
		binPath = exe
	}

	updater := &selfupdate.Updater{
		CurrentVersion: version,
		Repo:           repo,
		BaseURL:        baseURL,
		BinaryPath:     binPath,
		HealthzURL:     healthzURL,
		RestartFunc:    buildRestartFunc(restartCmd),
	}

	ctx := context.Background()
	if applyHelper {
		if strings.TrimSpace(backupPath) == "" {
			backupPath = binPath + ".bak"
		}
		return updater.VerifyAndRollback(ctx, binPath, backupPath)
	}
	info, err := updater.CheckLatest(ctx)
	if err != nil {
		return err
	}

	if checkOnly {
		if jsonOut {
			return writeJSONOut(stdout, info)
		}
		if info.UpdateAvailable {
			fmt.Fprintf(stdout, "Update available: %s -> %s (%s)\n", info.CurrentVersion, info.LatestVersion, info.AssetName)
		} else {
			fmt.Fprintf(stdout, "realmkeep %s is up to date (latest: %s)\n", info.CurrentVersion, info.LatestVersion)
		}
		return nil
	}

	if !info.UpdateAvailable {
		if jsonOut {
			return writeJSONOut(stdout, info)
		}
		fmt.Fprintf(stdout, "realmkeep %s is already up to date (latest: %s)\n", info.CurrentVersion, info.LatestVersion)
		return nil
	}

	if !yes {
		return fmt.Errorf("update %s -> %s available; pass --yes to apply", info.CurrentVersion, info.LatestVersion)
	}

	if err := updater.Apply(ctx); err != nil {
		return err
	}
	if jsonOut {
		return writeJSONOut(stdout, info)
	}
	fmt.Fprintf(stdout, "Updated realmkeep binary at %s to %s\n", binPath, info.LatestVersion)
	return nil
}

func runResetPassword(args []string, stdout, stderr io.Writer) error {
	cfg := config.Default()
	var password string

	fs := newFlagSet("reset-password", stderr)
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	fs.StringVar(&password, "password", "", "New admin password (omit for interactive hidden prompt)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	if strings.TrimSpace(password) == "" {
		fd := int(os.Stdin.Fd())
		if !term.IsTerminal(fd) {
			return fmt.Errorf("%w: --password is required when stdin is not a terminal", core.ErrInvalidInput)
		}
		fmt.Fprint(stdout, "New admin password: ")
		p1, err := term.ReadPassword(fd)
		fmt.Fprintln(stdout)
		if err != nil {
			return fmt.Errorf("read password: %w", err)
		}
		fmt.Fprint(stdout, "Confirm admin password: ")
		p2, err := term.ReadPassword(fd)
		fmt.Fprintln(stdout)
		if err != nil {
			return fmt.Errorf("read password confirmation: %w", err)
		}
		if string(p1) != string(p2) {
			return fmt.Errorf("%w: passwords do not match", core.ErrInvalidInput)
		}
		password = string(p1)
	}

	if strings.TrimSpace(password) == "" {
		return fmt.Errorf("%w: password cannot be empty", core.ErrInvalidInput)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if err := st.SetSetting(ctx, core.Setting{
		Key:   "auth.admin_password_hash",
		Value: string(hash),
	}); err != nil {
		return fmt.Errorf("save password hash: %w", err)
	}

	nextVersion := 2
	if cur, err := st.GetSetting(ctx, "auth.token_version"); err == nil && cur != nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(cur.Value)); convErr == nil && n >= 1 {
			nextVersion = n + 1
		}
	}
	if err := st.SetSetting(ctx, core.Setting{
		Key:   "auth.token_version",
		Value: strconv.Itoa(nextVersion),
	}); err != nil {
		return fmt.Errorf("bump token version: %w", err)
	}

	fmt.Fprintf(stdout, "Admin password updated and existing browser sessions invalidated (token version %d).\n", nextVersion)
	return nil
}

func parseKVPairs(items []string) map[string]string {
	out := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key != "" {
			out[key] = v
		}
	}
	return out
}

func writeJSONOut(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

var _ = errors.Is
