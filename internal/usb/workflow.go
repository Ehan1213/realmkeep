package usb

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// DefaultPrebuiltISOURL is the GitHub Releases URL for the pre-built unattended installer ISO.
const DefaultPrebuiltISOURL = "https://github.com/Ehan1213/realmkeep/releases/latest/download/realmkeep-installer.iso"

// InteractiveFlashOptions configures the guided CLI USB flashing flow.
type InteractiveFlashOptions struct {
	ISOPath      string
	DevicePath   string
	Verify       bool
	AssumeYes    bool
	Interactive   bool
	WiFi          *WiFiConfig
	InstallConfig *InstallConfig
	Stdin         io.Reader
	Stdout       io.Writer
	ListDrivesFn func(context.Context) ([]Drive, error)
	FlashFn      func(context.Context, FlashOptions) (*FlashResult, error)
}

// PrintRemovableDrives lists detected removable USB drives to w.
func PrintRemovableDrives(ctx context.Context, w io.Writer, listFn func(context.Context) ([]Drive, error)) ([]Drive, error) {
	if listFn == nil {
		listFn = ListRemovableDrives
	}
	drives, err := listFn(ctx)
	if err != nil {
		return nil, err
	}
	if len(drives) == 0 {
		fmt.Fprintln(w, "No removable USB drives detected. Plug in a USB stick (8 GB+) and try again.")
		return nil, nil
	}
	fmt.Fprintf(w, "Detected removable USB drive(s) (%d):\n", len(drives))
	for i, d := range drives {
		fmt.Fprintf(w, "  [%d] %s\n", i+1, d.Label())
	}
	return drives, nil
}

// RunInteractiveFlash handles drive selection, safety confirmation, flashing with progress,
// and optional SHA-256 verification. Returns (flashed, result, error).
func RunInteractiveFlash(ctx context.Context, opts InteractiveFlashOptions) (bool, *FlashResult, error) {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	listFn := opts.ListDrivesFn
	if listFn == nil {
		listFn = ListRemovableDrives
	}
	flashFn := opts.FlashFn
	if flashFn == nil {
		flashFn = FlashISO
	}

	info, err := os.Stat(opts.ISOPath)
	if err != nil {
		return false, nil, fmt.Errorf("stat ISO %q: %w", opts.ISOPath, err)
	}
	isoSize := info.Size()

	drives, err := listFn(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("detect USB drives: %w", err)
	}

	reader := bufio.NewReader(opts.Stdin)
	var chosen *Drive

	if strings.TrimSpace(opts.DevicePath) != "" {
		d, vErr := ValidateTargetDrive(opts.DevicePath, isoSize, drives)
		if vErr != nil {
			return false, nil, vErr
		}
		chosen = d
	} else {
		if len(drives) == 0 {
			fmt.Fprintln(opts.Stdout, "\nNo removable USB drive detected.")
			fmt.Fprintf(opts.Stdout, "Plug in a USB stick and re-run with --flash, or flash %s manually.\n", opts.ISOPath)
			return false, nil, nil
		}
		if !opts.Interactive {
			return false, nil, fmt.Errorf("multiple or unspecified USB drives; pass --device <path> (run --list-usb to see eligible drives)")
		}

		fmt.Fprintln(opts.Stdout, "\nDetected removable USB drive(s):")
		for i, d := range drives {
			fmt.Fprintf(opts.Stdout, "  [%d] %s\n", i+1, d.Label())
		}
		fmt.Fprintf(opts.Stdout, "Select a USB drive to flash [1-%d, or press Enter to skip]: ", len(drives))
		line, _ := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" || strings.EqualFold(line, "0") || strings.EqualFold(line, "skip") || strings.EqualFold(line, "n") {
			return false, nil, nil
		}
		idx, convErr := strconv.Atoi(line)
		if convErr != nil || idx < 1 || idx > len(drives) {
			return false, nil, fmt.Errorf("invalid selection %q (expected 1-%d)", line, len(drives))
		}
		d, vErr := ValidateTargetDrive(drives[idx-1].DevicePath, isoSize, drives)
		if vErr != nil {
			return false, nil, vErr
		}
		chosen = d
	}

	if !opts.AssumeYes {
		if !opts.Interactive {
			return false, nil, fmt.Errorf("refusing to erase %s without confirmation (pass --yes in non-interactive mode)", chosen.DevicePath)
		}
		fmt.Fprintf(opts.Stdout, "\nWARNING: ALL DATA ON %s WILL BE PERMANENTLY ERASED!\n", chosen.Label())
		fmt.Fprintf(opts.Stdout, "Type 'yes' to flash %s (%s) to %s: ", filepath.Base(opts.ISOPath), FormatSize(uint64(isoSize)), chosen.DevicePath)
		confirm, _ := reader.ReadString('\n')
		if !strings.EqualFold(strings.TrimSpace(confirm), "yes") {
			fmt.Fprintln(opts.Stdout, "Flashing cancelled.")
			return false, nil, nil
		}
	}

	fmt.Fprintf(opts.Stdout, "\nFlashing %s to %s...\n", opts.ISOPath, chosen.DevicePath)
	lastPhase := ""
	res, err := flashFn(ctx, FlashOptions{
		ISOPath:       opts.ISOPath,
		DevicePath:    chosen.DevicePath,
		Verify:        opts.Verify,
		WiFi:          opts.WiFi,
		InstallConfig: opts.InstallConfig,
		ProgressFn: func(p Progress) {
			if lastPhase != "" && lastPhase != p.Phase {
				fmt.Fprintln(opts.Stdout)
			}
			lastPhase = p.Phase
			label := "Writing"
			if p.Phase == "verifying" {
				label = "Verifying"
			}
			mbPerSec := p.BytesPerSec / (1000.0 * 1000.0)
			fmt.Fprintf(opts.Stdout, "\r  %-9s %5.1f%% (%s / %s) — %.1f MB/s   ",
				label+":", p.Percent, FormatSize(uint64(p.BytesDone)), FormatSize(uint64(p.TotalBytes)), mbPerSec)
		},
	})
	if lastPhase != "" {
		fmt.Fprintln(opts.Stdout)
	}
	if err != nil {
		return false, nil, err
	}

	if res.Verified {
		fmt.Fprintf(opts.Stdout, "USB flash complete and verified (%s in %s)!\n", FormatSize(uint64(res.BytesWritten)), res.Duration.Round(time.Second))
	} else {
		fmt.Fprintf(opts.Stdout, "USB flash complete (%s in %s)!\n", FormatSize(uint64(res.BytesWritten)), res.Duration.Round(time.Second))
	}
	fmt.Fprintln(opts.Stdout, "Safe to unplug your USB drive now.")
	return true, res, nil
}

// DownloadFileWithProgress downloads downloadURL atomically to destPath with human-readable progress output.
func DownloadFileWithProgress(ctx context.Context, downloadURL, destPath string, stdout io.Writer) error {
	printed := false
	err := DownloadFileWithProgressFn(ctx, downloadURL, destPath, func(p Progress) {
		if stdout == nil {
			return
		}
		mbPerSec := p.BytesPerSec / (1000.0 * 1000.0)
		if p.TotalBytes > 0 {
			fmt.Fprintf(stdout, "\r  Downloading: %5.1f%% (%s / %s) — %.1f MB/s   ",
				p.Percent, FormatSize(uint64(p.BytesDone)), FormatSize(uint64(p.TotalBytes)), mbPerSec)
		} else {
			fmt.Fprintf(stdout, "\r  Downloading: %s — %.1f MB/s   ", FormatSize(uint64(p.BytesDone)), mbPerSec)
		}
		printed = true
	})
	if stdout != nil && printed {
		fmt.Fprintln(stdout)
	}
	return err
}

// DownloadFileWithProgressFn downloads downloadURL atomically to destPath, reporting progress via progressFn.
func DownloadFileWithProgressFn(ctx context.Context, downloadURL, destPath string, progressFn func(Progress)) error {
	if dir := filepath.Dir(destPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create directory for %q: %w", destPath, err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("build download request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected HTTP %d", downloadURL, resp.StatusCode)
	}

	tmpPath := destPath + ".part"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create temp file %q: %w", tmpPath, err)
	}

	buf := make([]byte, 256*1024)
	var downloaded int64
	total := resp.ContentLength
	start := time.Now()
	lastReport := time.Time{}

	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				_ = f.Close()
				_ = os.Remove(tmpPath)
				return fmt.Errorf("write %q: %w", destPath, wErr)
			}
			downloaded += int64(n)
			if progressFn != nil && (time.Since(lastReport) >= 150*time.Millisecond || (total > 0 && downloaded >= total)) {
				elapsed := time.Since(start).Seconds()
				rate := 0.0
				if elapsed > 0 {
					rate = float64(downloaded) / elapsed
				}
				pct := 0.0
				if total > 0 {
					pct = float64(downloaded) * 100.0 / float64(total)
				}
				progressFn(Progress{
					Phase:       "downloading",
					BytesDone:   downloaded,
					TotalBytes:  total,
					Percent:     pct,
					BytesPerSec: rate,
				})
				lastReport = time.Now()
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return fmt.Errorf("read response body: %w", readErr)
		}
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("finalize %q: %w", destPath, err)
	}
	return nil
}

// OpenBrowserURL opens targetURL in the user's default desktop browser across Linux, macOS, Windows, and WSL2.
func OpenBrowserURL(targetURL string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", targetURL).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start()
	default:
		if _, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop"); err == nil {
			if p, err := exec.LookPath("wslview"); err == nil {
				return exec.Command(p, targetURL).Start()
			}
			if p, err := exec.LookPath("cmd.exe"); err == nil {
				return exec.Command(p, "/c", "start", "", targetURL).Start()
			}
		}
		if p, err := exec.LookPath("xdg-open"); err == nil {
			return exec.Command(p, targetURL).Start()
		}
		return fmt.Errorf("no browser opener found")
	}
}
