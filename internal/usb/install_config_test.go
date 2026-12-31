package usb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestEncodeDecodeInstallConfigTrailer(t *testing.T) {
	t.Run("full config round-trip", func(t *testing.T) {
		cfg := InstallConfig{
			Hostname:              "guild-server-01",
			StorageMode:           StorageHDDOnly,
			MCPInstallMode:        MCPInstallOperator,
			BackupScheduleEnabled: boolPtr(true),
		}
		trailer, err := EncodeInstallConfigTrailer(cfg)
		if err != nil {
			t.Fatalf("EncodeInstallConfigTrailer: %v", err)
		}
		if len(trailer) != InstallConfigTrailerSize {
			t.Fatalf("trailer len = %d, want %d", len(trailer), InstallConfigTrailerSize)
		}
		if !bytes.HasPrefix(trailer, []byte(InstallConfigTrailerMagic)) {
			t.Fatalf("trailer missing magic prefix")
		}
		if trailer[len(trailer)-1] != 0 {
			t.Fatalf("expected NUL padding at end of trailer")
		}

		decoded, err := DecodeInstallConfigTrailer(trailer)
		if err != nil {
			t.Fatalf("DecodeInstallConfigTrailer: %v", err)
		}
		if decoded.Hostname != cfg.Hostname ||
			decoded.StorageMode != cfg.StorageMode ||
			decoded.MCPInstallMode != cfg.MCPInstallMode ||
			decoded.BackupScheduleEnabled == nil ||
			*decoded.BackupScheduleEnabled != true {
			t.Fatalf("decoded = %+v, want %+v", decoded, cfg)
		}
	})

	t.Run("backups false preserved", func(t *testing.T) {
		cfg := InstallConfig{
			Hostname:              "realmkeep",
			StorageMode:           StorageAuto,
			MCPInstallMode:        MCPInstallNone,
			BackupScheduleEnabled: boolPtr(false),
		}
		trailer, err := EncodeInstallConfigTrailer(cfg)
		if err != nil {
			t.Fatalf("EncodeInstallConfigTrailer: %v", err)
		}
		decoded, err := DecodeInstallConfigTrailer(trailer)
		if err != nil {
			t.Fatalf("DecodeInstallConfigTrailer: %v", err)
		}
		if decoded.BackupScheduleEnabled == nil || *decoded.BackupScheduleEnabled != false {
			t.Fatalf("expected BackupScheduleEnabled=false, got %v", decoded.BackupScheduleEnabled)
		}
	})

	t.Run("minimal empty config round-trip", func(t *testing.T) {
		trailer, err := EncodeInstallConfigTrailer(InstallConfig{})
		if err != nil {
			t.Fatalf("EncodeInstallConfigTrailer: %v", err)
		}
		decoded, err := DecodeInstallConfigTrailer(trailer)
		if err != nil {
			t.Fatalf("DecodeInstallConfigTrailer: %v", err)
		}
		if decoded.Hostname != "" || decoded.StorageMode != "" || decoded.MCPInstallMode != "" || decoded.BackupScheduleEnabled != nil {
			t.Fatalf("expected empty decoded config, got %+v", decoded)
		}
	})

	t.Run("checksum tamper rejected", func(t *testing.T) {
		cfg := InstallConfig{
			Hostname:              "mybox",
			StorageMode:           StorageAuto,
			MCPInstallMode:        MCPInstallReadOnly,
			BackupScheduleEnabled: boolPtr(true),
		}
		trailer, err := EncodeInstallConfigTrailer(cfg)
		if err != nil {
			t.Fatalf("EncodeInstallConfigTrailer: %v", err)
		}
		corrupted := append([]byte(nil), trailer...)
		idx := bytes.Index(corrupted, []byte(`"mybox"`))
		if idx < 0 {
			t.Fatalf("could not locate hostname in encoded trailer")
		}
		corrupted[idx+1] = 'x' // mutate hostname without updating sha256
		if _, err := DecodeInstallConfigTrailer(corrupted); err == nil {
			t.Fatalf("expected checksum mismatch error")
		}
	})

	t.Run("missing magic rejected", func(t *testing.T) {
		if _, err := DecodeInstallConfigTrailer([]byte("NOT_CONFIG_MAGIC\n{}")); err == nil {
			t.Fatalf("expected error for missing magic header")
		}
	})

	t.Run("missing newline rejected", func(t *testing.T) {
		raw := append([]byte(InstallConfigTrailerMagic), []byte(`{"hostname":"a"}`)...)
		if _, err := DecodeInstallConfigTrailer(raw); err == nil {
			t.Fatalf("expected error for non-newline-terminated JSON")
		}
	})

	t.Run("offset alignment", func(t *testing.T) {
		for _, isoSize := range []int64{1, 65536, WiFiTrailerAlign, WiFiTrailerAlign + 1} {
			got := InstallConfigTrailerOffset(isoSize)
			want := WiFiTrailerOffset(isoSize) + WiFiTrailerSize
			if got != want {
				t.Fatalf("InstallConfigTrailerOffset(%d) = %d, want %d", isoSize, got, want)
			}
		}
	})
}

func TestInstallConfigValidation(t *testing.T) {
	validHostnames := []string{
		"a",
		"realmkeep",
		"my-server-01",
		strings.Repeat("a", 63),
	}
	for _, h := range validHostnames {
		if err := ValidateHostname(h); err != nil {
			t.Errorf("ValidateHostname(%q) unexpected error: %v", h, err)
		}
	}

	invalidHostnames := []string{
		"",
		"-leading",
		"trailing-",
		"UpperCase",
		"has_underscore",
		"has.dot",
		"has space",
		strings.Repeat("a", 64),
	}
	for _, h := range invalidHostnames {
		if err := ValidateHostname(h); err == nil {
			t.Errorf("ValidateHostname(%q) expected error, got nil", h)
		}
		if _, err := EncodeInstallConfigTrailer(InstallConfig{Hostname: h}); h != "" && err == nil {
			t.Errorf("EncodeInstallConfigTrailer with invalid hostname %q expected error", h)
		}
	}

	if _, err := EncodeInstallConfigTrailer(InstallConfig{StorageMode: "nvme_only"}); err == nil {
		t.Fatalf("expected error for invalid storage_mode")
	}
	if _, err := EncodeInstallConfigTrailer(InstallConfig{MCPInstallMode: "admin"}); err == nil {
		t.Fatalf("expected error for invalid mcp_install_mode")
	}
}

func TestFlashISOWithInstallConfigTrailers(t *testing.T) {
	payload := bytes.Repeat([]byte("REALMKEEP-ISO-DATA-0123456789ABC"), 2048) // 64 KiB
	expectedHashBytes := sha256.Sum256(payload)
	expectedHash := hex.EncodeToString(expectedHashBytes[:])

	t.Run("wifi alone", func(t *testing.T) {
		tmp := t.TempDir()
		isoPath := filepath.Join(tmp, "test.iso")
		targetPath := filepath.Join(tmp, "wifi-only.img")
		if err := os.WriteFile(isoPath, payload, 0o644); err != nil {
			t.Fatal(err)
		}

		res, err := FlashISO(context.Background(), FlashOptions{
			ISOPath:        isoPath,
			DevicePath:     targetPath,
			Verify:         true,
			WiFi:           &WiFiConfig{SSID: "OnlyWiFi", Password: "secret"},
			SkipDriveCheck: true,
		})
		if err != nil {
			t.Fatalf("FlashISO: %v", err)
		}
		if !res.Verified || !res.WiFiWritten || res.InstallConfigWritten || res.SHA256 != expectedHash {
			t.Fatalf("unexpected FlashResult: %+v", res)
		}
	})

	t.Run("install config alone", func(t *testing.T) {
		tmp := t.TempDir()
		isoPath := filepath.Join(tmp, "test.iso")
		targetPath := filepath.Join(tmp, "config-only.img")
		if err := os.WriteFile(isoPath, payload, 0o644); err != nil {
			t.Fatal(err)
		}

		cfg := &InstallConfig{
			Hostname:              "gamebox",
			StorageMode:           StorageHDDOnly,
			MCPInstallMode:        MCPInstallReadOnly,
			BackupScheduleEnabled: boolPtr(false),
		}
		res, err := FlashISO(context.Background(), FlashOptions{
			ISOPath:        isoPath,
			DevicePath:     targetPath,
			Verify:         true,
			InstallConfig:  cfg,
			SkipDriveCheck: true,
		})
		if err != nil {
			t.Fatalf("FlashISO: %v", err)
		}
		if !res.Verified || res.WiFiWritten || !res.InstallConfigWritten || res.SHA256 != expectedHash {
			t.Fatalf("unexpected FlashResult: %+v", res)
		}

		data, err := os.ReadFile(targetPath)
		if err != nil {
			t.Fatal(err)
		}
		wantOffset := InstallConfigTrailerOffset(int64(len(payload)))
		if int64(len(data)) != wantOffset+InstallConfigTrailerSize {
			t.Fatalf("flashed image size = %d, want %d", len(data), wantOffset+InstallConfigTrailerSize)
		}
		decoded, err := DecodeInstallConfigTrailer(data[wantOffset:])
		if err != nil {
			t.Fatalf("DecodeInstallConfigTrailer: %v", err)
		}
		if decoded.Hostname != "gamebox" || decoded.StorageMode != StorageHDDOnly || decoded.MCPInstallMode != MCPInstallReadOnly || decoded.BackupScheduleEnabled == nil || *decoded.BackupScheduleEnabled != false {
			t.Fatalf("decoded config mismatch: %+v", decoded)
		}
	})

	t.Run("wifi and install config together", func(t *testing.T) {
		tmp := t.TempDir()
		isoPath := filepath.Join(tmp, "test.iso")
		targetPath := filepath.Join(tmp, "both.img")
		if err := os.WriteFile(isoPath, payload, 0o644); err != nil {
			t.Fatal(err)
		}

		wifiCfg := &WiFiConfig{SSID: "DualBand", Password: "pw123"}
		installCfg := &InstallConfig{
			Hostname:              "lan-party",
			StorageMode:           StorageAuto,
			MCPInstallMode:        MCPInstallOperator,
			BackupScheduleEnabled: boolPtr(true),
		}
		res, err := FlashISO(context.Background(), FlashOptions{
			ISOPath:        isoPath,
			DevicePath:     targetPath,
			Verify:         true,
			WiFi:           wifiCfg,
			InstallConfig:  installCfg,
			SkipDriveCheck: true,
		})
		if err != nil {
			t.Fatalf("FlashISO: %v", err)
		}
		if !res.Verified || !res.WiFiWritten || !res.InstallConfigWritten || res.SHA256 != expectedHash {
			t.Fatalf("unexpected FlashResult: %+v", res)
		}

		data, err := os.ReadFile(targetPath)
		if err != nil {
			t.Fatal(err)
		}
		wifiOffset := WiFiTrailerOffset(int64(len(payload)))
		cfgOffset := InstallConfigTrailerOffset(int64(len(payload)))

		gotWiFi, err := DecodeWiFiTrailer(data[wifiOffset : wifiOffset+WiFiTrailerSize])
		if err != nil {
			t.Fatalf("DecodeWiFiTrailer: %v", err)
		}
		if gotWiFi.SSID != wifiCfg.SSID || gotWiFi.Password != wifiCfg.Password {
			t.Fatalf("decoded Wi-Fi = %+v, want %+v", gotWiFi, wifiCfg)
		}

		gotCfg, err := DecodeInstallConfigTrailer(data[cfgOffset : cfgOffset+InstallConfigTrailerSize])
		if err != nil {
			t.Fatalf("DecodeInstallConfigTrailer: %v", err)
		}
		if gotCfg.Hostname != installCfg.Hostname ||
			gotCfg.StorageMode != installCfg.StorageMode ||
			gotCfg.MCPInstallMode != installCfg.MCPInstallMode ||
			gotCfg.BackupScheduleEnabled == nil ||
			*gotCfg.BackupScheduleEnabled != true {
			t.Fatalf("decoded InstallConfig = %+v, want %+v", gotCfg, installCfg)
		}
	})
}
