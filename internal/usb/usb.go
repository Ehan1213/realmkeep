package usb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const flashChunkSize = 4 * 1024 * 1024 // 4 MiB sector-aligned chunks

// Drive describes a detected removable USB block device suitable for flashing.
type Drive struct {
	DevicePath    string   `json:"device_path"`
	RawDevicePath string   `json:"raw_device_path,omitempty"`
	Name          string   `json:"name"`
	Model         string   `json:"model,omitempty"`
	Vendor        string   `json:"vendor,omitempty"`
	SizeBytes     uint64   `json:"size_bytes"`
	Transport     string   `json:"transport,omitempty"`
	Removable     bool     `json:"removable"`
	MountPoints   []string `json:"mount_points,omitempty"`
}

// Label returns a human-readable summary of the drive for prompts and listings.
func (d Drive) Label() string {
	desc := strings.TrimSpace(strings.TrimSpace(d.Vendor) + " " + strings.TrimSpace(d.Model))
	if desc == "" {
		desc = "USB Drive"
	}
	if d.SizeBytes > 0 {
		return fmt.Sprintf("%s — %s (%s)", d.DevicePath, desc, FormatSize(d.SizeBytes))
	}
	return fmt.Sprintf("%s — %s", d.DevicePath, desc)
}

// TargetWritePath returns the optimal raw device path for writing (e.g. /dev/rdiskN on macOS).
func (d Drive) TargetWritePath() string {
	if strings.TrimSpace(d.RawDevicePath) != "" {
		return d.RawDevicePath
	}
	return d.DevicePath
}

// Progress reports flashing progress to callers.
type Progress struct {
	Phase        string  // "writing" or "verifying"
	BytesDone    int64
	TotalBytes   int64
	Percent      float64
	BytesPerSec  float64
}

// FlashOptions configures FlashISO.
type FlashOptions struct {
	ISOPath        string
	DevicePath     string
	Verify         bool
	WiFi           *WiFiConfig
	InstallConfig  *InstallConfig
	ProgressFn     func(Progress)
	SkipDriveCheck bool // For unit tests writing to a temporary file instead of a real USB block device.
}

// FlashResult summarizes a completed ISO flash.
type FlashResult struct {
	DevicePath           string        `json:"device_path"`
	BytesWritten         int64         `json:"bytes_written"`
	SHA256               string        `json:"sha256"`
	Verified             bool          `json:"verified"`
	WiFiWritten          bool          `json:"wifi_written,omitempty"`
	InstallConfigWritten bool          `json:"install_config_written,omitempty"`
	Duration             time.Duration `json:"duration"`
}

// ListRemovableDrives detects removable USB storage drives on the current host,
// excluding internal OS/system disks.
func ListRemovableDrives(ctx context.Context) ([]Drive, error) {
	return listRemovableDrives(ctx)
}

// ValidateTargetDrive verifies that devicePath is in the detected removable USB drives list,
// does not contain critical system mountpoints, and is large enough for isoSize.
func ValidateTargetDrive(devicePath string, isoSize int64, drives []Drive) (*Drive, error) {
	target := strings.TrimSpace(devicePath)
	if target == "" {
		return nil, fmt.Errorf("target USB device path is required")
	}
	if isoSize <= 0 {
		return nil, fmt.Errorf("ISO file is empty")
	}

	var matched *Drive
	for i := range drives {
		d := drives[i]
		if strings.EqualFold(d.DevicePath, target) ||
			(d.RawDevicePath != "" && strings.EqualFold(d.RawDevicePath, target)) ||
			(d.Name != "" && strings.EqualFold(d.Name, target)) {
			cp := d
			matched = &cp
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("refusing to flash %q: device is not a detected removable USB drive (run with --list-usb to see eligible USB drives)", devicePath)
	}

	for _, mp := range matched.MountPoints {
		if isCriticalMountPoint(mp) {
			return nil, fmt.Errorf("refusing to flash %q: device has system mountpoint %q", matched.DevicePath, mp)
		}
	}

	if matched.SizeBytes > 0 && uint64(isoSize) > matched.SizeBytes {
		return nil, fmt.Errorf("ISO size (%s) exceeds USB drive %s capacity (%s)",
			FormatSize(uint64(isoSize)), matched.DevicePath, FormatSize(matched.SizeBytes))
	}

	return matched, nil
}

// FlashISO writes opts.ISOPath directly to the target removable USB drive, syncs buffers,
// and optionally verifies the written bytes against the ISO SHA-256 checksum.
func FlashISO(ctx context.Context, opts FlashOptions) (*FlashResult, error) {
	if strings.TrimSpace(opts.ISOPath) == "" {
		return nil, fmt.Errorf("ISO path is required")
	}
	info, err := os.Stat(opts.ISOPath)
	if err != nil {
		return nil, fmt.Errorf("stat ISO %q: %w", opts.ISOPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("ISO path %q is a directory", opts.ISOPath)
	}
	isoSize := info.Size()
	if isoSize <= 0 {
		return nil, fmt.Errorf("ISO file %q is empty", opts.ISOPath)
	}

	var wifiTrailer []byte
	var trailerOffset int64
	requiredSize := isoSize
	if opts.WiFi != nil && strings.TrimSpace(opts.WiFi.SSID) != "" {
		var err error
		wifiTrailer, err = EncodeWiFiTrailer(*opts.WiFi)
		if err != nil {
			return nil, fmt.Errorf("encode Wi-Fi trailer: %w", err)
		}
		trailerOffset = WiFiTrailerOffset(isoSize)
		if end := trailerOffset + int64(len(wifiTrailer)); end > requiredSize {
			requiredSize = end
		}
	}

	var installConfigTrailer []byte
	var installConfigOffset int64
	if opts.InstallConfig != nil {
		var err error
		installConfigTrailer, err = EncodeInstallConfigTrailer(*opts.InstallConfig)
		if err != nil {
			return nil, fmt.Errorf("encode install config trailer: %w", err)
		}
		installConfigOffset = InstallConfigTrailerOffset(isoSize)
		if end := installConfigOffset + int64(len(installConfigTrailer)); end > requiredSize {
			requiredSize = end
		}
	}

	var drive *Drive
	writePath := strings.TrimSpace(opts.DevicePath)
	if !opts.SkipDriveCheck {
		drives, err := ListRemovableDrives(ctx)
		if err != nil {
			return nil, fmt.Errorf("detect USB drives: %w", err)
		}
		drive, err = ValidateTargetDrive(opts.DevicePath, requiredSize, drives)
		if err != nil {
			return nil, err
		}
		writePath = drive.TargetWritePath()
		if err := prepareTargetDevice(ctx, *drive); err != nil {
			return nil, fmt.Errorf("prepare USB device %s: %w", drive.DevicePath, err)
		}
	}
	if writePath == "" {
		return nil, fmt.Errorf("target device path is required")
	}

	start := time.Now()

	src, err := os.Open(opts.ISOPath)
	if err != nil {
		return nil, fmt.Errorf("open ISO %q: %w", opts.ISOPath, err)
	}
	defer src.Close()

	dstFlags := os.O_WRONLY
	if opts.SkipDriveCheck {
		dstFlags |= os.O_CREATE | os.O_TRUNC
	}
	dst, err := os.OpenFile(writePath, dstFlags, 0o644)
	if err != nil {
		if IsPermissionError(err) {
			return nil, fmt.Errorf("permission denied opening %s (re-run with sudo on Linux/macOS or as Administrator on Windows): %w", writePath, err)
		}
		return nil, fmt.Errorf("open target device %q: %w", writePath, err)
	}

	hasher := sha256.New()
	buf := make([]byte, flashChunkSize)
	var written int64
	lastReport := time.Time{}

	for {
		if err := ctx.Err(); err != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("flash cancelled: %w", err)
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, wErr := dst.Write(chunk); wErr != nil {
				_ = dst.Close()
				return nil, fmt.Errorf("write to %s at offset %d: %w", writePath, written, wErr)
			}
			_, _ = hasher.Write(chunk)
			written += int64(n)

			if opts.ProgressFn != nil && (time.Since(lastReport) >= 150*time.Millisecond || written >= isoSize) {
				elapsed := time.Since(start).Seconds()
				rate := 0.0
				if elapsed > 0 {
					rate = float64(written) / elapsed
				}
				opts.ProgressFn(Progress{
					Phase:       "writing",
					BytesDone:   written,
					TotalBytes:  isoSize,
					Percent:     float64(written) * 100.0 / float64(isoSize),
					BytesPerSec: rate,
				})
				lastReport = time.Now()
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("read ISO %q: %w", opts.ISOPath, readErr)
		}
	}

	if wifiTrailer != nil {
		if _, err := dst.Seek(trailerOffset, io.SeekStart); err != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("seek to Wi-Fi trailer offset %d on %s: %w", trailerOffset, writePath, err)
		}
		if _, err := dst.Write(wifiTrailer); err != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("write Wi-Fi trailer to %s at offset %d: %w", writePath, trailerOffset, err)
		}
	}

	if installConfigTrailer != nil {
		if _, err := dst.Seek(installConfigOffset, io.SeekStart); err != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("seek to install config trailer offset %d on %s: %w", installConfigOffset, writePath, err)
		}
		if _, err := dst.Write(installConfigTrailer); err != nil {
			_ = dst.Close()
			return nil, fmt.Errorf("write install config trailer to %s at offset %d: %w", writePath, installConfigOffset, err)
		}
	}

	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return nil, fmt.Errorf("sync target device %s: %w", writePath, err)
	}
	if err := dst.Close(); err != nil {
		return nil, fmt.Errorf("close target device %s: %w", writePath, err)
	}

	expectedSum := hex.EncodeToString(hasher.Sum(nil))
	verified := false

	if opts.Verify {
		if err := verifyWrittenBytes(ctx, writePath, written, expectedSum, opts.ProgressFn); err != nil {
			return nil, err
		}
		if wifiTrailer != nil {
			if err := verifyWiFiTrailer(writePath, trailerOffset, wifiTrailer); err != nil {
				return nil, err
			}
		}
		if installConfigTrailer != nil {
			if err := verifyInstallConfigTrailer(writePath, installConfigOffset, installConfigTrailer); err != nil {
				return nil, err
			}
		}
		verified = true
	}

	if !opts.SkipDriveCheck && drive != nil {
		_ = finalizeTargetDevice(ctx, *drive)
	}

	displayDev := opts.DevicePath
	if drive != nil {
		displayDev = drive.DevicePath
	}

	return &FlashResult{
		DevicePath:           displayDev,
		BytesWritten:         written,
		SHA256:               expectedSum,
		Verified:             verified,
		WiFiWritten:          wifiTrailer != nil,
		InstallConfigWritten: installConfigTrailer != nil,
		Duration:             time.Since(start),
	}, nil
}

func verifyInstallConfigTrailer(path string, offset int64, expected []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s for install config trailer verification: %w", path, err)
	}
	defer f.Close()

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("seek to install config trailer offset %d on %s: %w", offset, path, err)
	}

	buf := make([]byte, len(expected))
	if _, err := io.ReadFull(f, buf); err != nil {
		return fmt.Errorf("read install config trailer from %s at offset %d: %w", path, offset, err)
	}
	if !bytes.Equal(buf, expected) {
		return fmt.Errorf("install config trailer verification failed for %s: written bytes mismatch", path)
	}
	if _, err := DecodeInstallConfigTrailer(buf); err != nil {
		return fmt.Errorf("install config trailer verification failed for %s: %w", path, err)
	}
	return nil
}

func verifyWiFiTrailer(path string, offset int64, expected []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s for Wi-Fi trailer verification: %w", path, err)
	}
	defer f.Close()

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("seek to Wi-Fi trailer offset %d on %s: %w", offset, path, err)
	}

	buf := make([]byte, len(expected))
	if _, err := io.ReadFull(f, buf); err != nil {
		return fmt.Errorf("read Wi-Fi trailer from %s at offset %d: %w", path, offset, err)
	}
	if !bytes.Equal(buf, expected) {
		return fmt.Errorf("Wi-Fi trailer verification failed for %s: written bytes mismatch", path)
	}
	if _, err := DecodeWiFiTrailer(buf); err != nil {
		return fmt.Errorf("Wi-Fi trailer verification failed for %s: %w", path, err)
	}
	return nil
}

func verifyWrittenBytes(ctx context.Context, path string, totalBytes int64, expectedSHA256 string, progressFn func(Progress)) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s for verification: %w", path, err)
	}
	defer f.Close()

	start := time.Now()
	hasher := sha256.New()
	buf := make([]byte, flashChunkSize)
	var readTotal int64
	lastReport := time.Time{}

	for readTotal < totalBytes {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("verification cancelled: %w", err)
		}
		toRead := int64(len(buf))
		if rem := totalBytes - readTotal; rem < toRead {
			toRead = rem
		}
		n, readErr := io.ReadFull(f, buf[:toRead])
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
			readTotal += int64(n)
			if progressFn != nil && (time.Since(lastReport) >= 150*time.Millisecond || readTotal >= totalBytes) {
				elapsed := time.Since(start).Seconds()
				rate := 0.0
				if elapsed > 0 {
					rate = float64(readTotal) / elapsed
				}
				progressFn(Progress{
					Phase:       "verifying",
					BytesDone:   readTotal,
					TotalBytes:  totalBytes,
					Percent:     float64(readTotal) * 100.0 / float64(totalBytes),
					BytesPerSec: rate,
				})
				lastReport = time.Now()
			}
		}
		if readErr != nil {
			return fmt.Errorf("read %s during verification at offset %d: %w", path, readTotal, readErr)
		}
	}

	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != expectedSHA256 {
		return fmt.Errorf("verification failed for %s: SHA-256 mismatch (expected %s, got %s)", path, expectedSHA256, actual)
	}
	return nil
}

// IsPermissionError reports whether err indicates insufficient privileges to access a block device.
func IsPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission)
}

// FormatSize formats a byte count into a human-friendly decimal size (e.g. "32.0 GB", "1.8 GB").
func FormatSize(bytes uint64) string {
	const (
		kb = 1000.0
		mb = 1000.0 * kb
		gb = 1000.0 * mb
		tb = 1000.0 * gb
	)
	f := float64(bytes)
	switch {
	case f >= tb:
		return fmt.Sprintf("%.1f TB", f/tb)
	case f >= gb:
		return fmt.Sprintf("%.1f GB", f/gb)
	case f >= mb:
		return fmt.Sprintf("%.1f MB", f/mb)
	case f >= kb:
		return fmt.Sprintf("%.1f KB", f/kb)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func isCriticalMountPoint(mp string) bool {
	m := strings.TrimSpace(mp)
	if m == "" {
		return false
	}
	switch m {
	case "/", "/boot", "/boot/efi", "/home", "/var", "/usr", "/etc", "[SWAP]":
		return true
	}
	upper := strings.ToUpper(m)
	if upper == "C:" || upper == "C:\\" {
		return true
	}
	return false
}
