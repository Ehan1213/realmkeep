package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/usb"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "realmkeep-usb: %v\n", err)
		pauseOnError(os.Stderr)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	var isoPath, prebuiltURL, devicePath, hostname, wifiSSID, wifiPassword string
	var storageMode, mcpMode string
	var listUSB, verifyFlash, assumeYes, noWait, noTUI, showVersion, dailyBackups bool

	fs := flag.NewFlagSet("realmkeep-usb", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&isoPath, "iso", "", "Path to an existing realmkeep-installer.iso (downloads latest release if omitted)")
	fs.StringVar(&prebuiltURL, "url", usb.DefaultPrebuiltISOManifestURL, "Pre-built realmkeep-installer.iso manifest (.json) or direct ISO download URL")
	fs.StringVar(&devicePath, "device", "", "Target removable USB device path (e.g. /dev/sdb, /dev/disk2, \\\\.\\PhysicalDrive2)")
	fs.StringVar(&hostname, "hostname", "realmkeep", "Server hostname for installation and browser discovery")
	fs.StringVar(&storageMode, "storage-mode", string(usb.StorageAuto), "OS disk selection mode: auto or hdd_only")
	fs.StringVar(&mcpMode, "mcp-mode", string(usb.MCPInstallNone), "AI Management (MCP + Skills) setup: none, readonly, or operator")
	fs.BoolVar(&dailyBackups, "daily-backups", true, "Enable automated daily backups at 4:00 AM")
	fs.StringVar(&wifiSSID, "wifi-ssid", "", "Optional Wi-Fi network name (SSID) to embed as a trailer on the USB drive")
	fs.StringVar(&wifiPassword, "wifi-password", "", "Optional Wi-Fi password for --wifi-ssid (leave empty for open networks)")
	fs.BoolVar(&listUSB, "list-usb", false, "List detected removable USB drives and exit")
	fs.BoolVar(&verifyFlash, "verify", true, "Verify written USB bytes via SHA-256 after flashing")
	fs.BoolVar(&assumeYes, "yes", false, "Skip interactive confirmation prompt before erasing the USB drive")
	fs.BoolVar(&noWait, "no-wait", false, "Exit after flashing instead of waiting for the server to boot")
	fs.BoolVar(&noTUI, "no-tui", false, "Disable the interactive TUI and use plain CLI output")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if showVersion {
		fmt.Fprintf(stdout, "realmkeep-usb %s\n", version)
		return nil
	}

	cleanHost := strings.ToLower(strings.TrimSpace(hostname))
	if cleanHost == "" {
		cleanHost = "realmkeep"
	}
	installCfg := &usb.InstallConfig{
		Hostname:              cleanHost,
		StorageMode:           usb.StorageMode(strings.TrimSpace(storageMode)),
		MCPInstallMode:        usb.MCPInstallMode(strings.TrimSpace(mcpMode)),
		BackupScheduleEnabled: &dailyBackups,
	}
	if err := installCfg.Validate(); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if listUSB {
		_, err := usb.PrintRemovableDrives(ctx, stdout, nil)
		return err
	}

	// Default to the interactive Bubble Tea TUI when no non-interactive flags are passed and attached to a TTY.
	if !noTUI && strings.TrimSpace(devicePath) == "" && isTerminal(stdout) && isTerminal(os.Stdin) {
		return runTUI(ctx, tuiOptions{
			ISOPath:        isoPath,
			PrebuiltURL:    prebuiltURL,
			Hostname:       cleanHost,
			StorageMode:    installCfg.StorageMode,
			MCPInstallMode: installCfg.MCPInstallMode,
			DailyBackups:   dailyBackups,
			VerifyFlash:    verifyFlash,
			NoWait:         noWait,
			WiFiSSID:       wifiSSID,
			WiFiPass:       wifiPassword,
		})
	}

	fmt.Fprintln(stdout, "=== Realmkeep USB Creator ===")
	fmt.Fprintln(stdout, "Turn an old PC into a dedicated game server in ~10 minutes.")

	var wifiCfg *usb.WiFiConfig
	if strings.TrimSpace(wifiSSID) != "" {
		wifiCfg = &usb.WiFiConfig{
			SSID:     strings.TrimSpace(wifiSSID),
			Password: wifiPassword,
		}
	}

	if strings.TrimSpace(isoPath) == "" {
		cacheDir, err := os.UserCacheDir()
		if err != nil || strings.TrimSpace(cacheDir) == "" {
			cacheDir = os.TempDir()
		}
		isoPath = filepath.Join(cacheDir, "realmkeep", "realmkeep-installer.iso")
		fmt.Fprintln(stdout, "Checking/downloading Realmkeep unattended installer ISO...")
		cached, err := usb.DownloadPrebuiltISO(ctx, prebuiltURL, isoPath, stdout)
		if err != nil {
			return fmt.Errorf("download installer ISO: %w", err)
		}
		if cached {
			if st, statErr := os.Stat(isoPath); statErr == nil {
				fmt.Fprintf(stdout, "Using verified cached installer ISO: %s (%s)\n", isoPath, usb.FormatSize(uint64(st.Size())))
			} else {
				fmt.Fprintf(stdout, "Using verified cached installer ISO: %s\n", isoPath)
			}
		}
	}

	flashed, _, err := usb.RunInteractiveFlash(ctx, usb.InteractiveFlashOptions{
		ISOPath:     isoPath,
		DevicePath:  devicePath,
		Verify:      verifyFlash,
		AssumeYes:   assumeYes,
		Interactive: isTerminal(stdout),
		WiFi:        wifiCfg,
		Stdin:       os.Stdin,
		Stdout:      stdout,
		FlashFn: func(ctx context.Context, opts usb.FlashOptions) (*usb.FlashResult, error) {
			opts.InstallConfig = installCfg
			return usb.FlashISO(ctx, opts)
		},
	})
	if err != nil {
		return err
	}

	dashboardURL := fmt.Sprintf("http://%s.local:8080", cleanHost)
	fmt.Fprintln(stdout, "\nNext steps:")
	if flashed {
		fmt.Fprintln(stdout, "  1. Plug the USB drive and an Ethernet cable into your old PC.")
		fmt.Fprintln(stdout, "  2. Power on the old PC and boot from USB (usually F12, F2, or Del at startup).")
		fmt.Fprintln(stdout, "  3. Wait ~10 minutes — Ubuntu, Docker, and Realmkeep install automatically.")
		fmt.Fprintf(stdout, "  4. Your browser will open %s automatically when ready.\n", dashboardURL)
	} else {
		fmt.Fprintf(stdout, "  Re-run when your USB stick is plugged in, or flash %s manually.\n", isoPath)
		return nil
	}

	if noWait {
		return nil
	}
	return waitForDashboard(ctx, dashboardURL, stdout)
}

func isTerminal(w io.Writer) bool {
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

func waitForDashboard(ctx context.Context, dashboardURL string, stdout io.Writer) error {
	healthzURL := strings.TrimRight(dashboardURL, "/") + "/healthz"
	fmt.Fprintf(stdout, "\nWaiting for %s to come online (press Ctrl+C to skip)...\n", dashboardURL)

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
			if err := usb.OpenBrowserURL(dashboardURL); err != nil {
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
