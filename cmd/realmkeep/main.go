package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/web"
)

// Set via -ldflags during release builds.
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "realmkeep: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}

	switch args[0] {
	case "serve":
		return runServe(args[1:])
	case "version", "--version", "-v":
		fmt.Printf("realmkeep %s\n", version)
		return nil
	case "help", "--help", "-h":
		printUsage()
		return nil
	case "profile", "doctor", "deploy", "start", "stop", "restart", "logs", "status", "backup", "iso", "self-update":
		fmt.Printf("realmkeep %s: command scaffolded (implementation scheduled in upcoming phases)\n", args[0])
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runServe(args []string) error {
	cfg := config.Default()

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Base data directory")
	fs.StringVar(&cfg.DBPath, "db", cfg.DBPath, "SQLite database path")
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address")
	fs.BoolVar(&cfg.DevMode, "dev", cfg.DevMode, "Enable local development mode")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	svc, err := core.NewService(core.Dependencies{Store: st})
	if err != nil {
		return fmt.Errorf("init service: %w", err)
	}

	srv := web.NewServer(cfg.ListenAddr, version, svc)
	logger.Info("starting realmkeep daemon",
		"version", version,
		"listen", cfg.ListenAddr,
		"db", cfg.DBPath,
		"dev", cfg.DevMode,
	)

	if err := srv.ListenAndServe(ctx); err != nil {
		return fmt.Errorf("http server: %w", err)
	}
	logger.Info("realmkeep daemon stopped cleanly")
	return nil
}

func printUsage() {
	fmt.Print(`realmkeep — Ubuntu homelab & dedicated game server appliance

Usage:
  realmkeep <command> [flags]

Commands:
  serve         Run the realmkeep daemon and embedded Web UI
  profile       Profile host hardware and recommend paths/RAM limits (Phase 1)
  doctor        Check CGNAT, port reachability, UFW/DOCKER-USER, and disk health (Phase 1)
  deploy        Deploy a game server from the catalog (Phase 1)
  start         Start a game server instance (Phase 1)
  stop          Stop a game server instance (Phase 1)
  restart       Restart a game server instance (Phase 1)
  logs          Stream game server container logs (Phase 1)
  status        Show host and instance status (Phase 1)
  backup        Create or manage local world backups (Phase 1)
  iso           Generate an Ubuntu Server LTS Autoinstall seed ISO (Phase 5)
  self-update   Update realmkeep binary with automatic rollback (Phase 5)
  version       Print realmkeep version
`)
}
