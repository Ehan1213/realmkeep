package usb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// InstallConfigTrailerMagic identifies the start of a Realmkeep install configuration trailer block.
	InstallConfigTrailerMagic = "REALMKEEP_CONFIG_V1\n"
	// InstallConfigTrailerSize is the fixed NUL-padded size (4 KiB) of the install config trailer block.
	InstallConfigTrailerSize = 4096
)

// StorageMode controls how Ubuntu autoinstall selects the target OS disk.
type StorageMode string

const (
	// StorageAuto prefers SSDs and falls back to HDDs automatically.
	StorageAuto StorageMode = "auto"
	// StorageHDDOnly skips SSD detection and installs directly to HDD.
	StorageHDDOnly StorageMode = "hdd_only"
)

// MCPInstallMode controls whether the companion skills bundle is requested and what initial MCP mode is seeded.
type MCPInstallMode string

const (
	// MCPInstallNone skips downloading the companion skills bundle.
	MCPInstallNone MCPInstallMode = "none"
	// MCPInstallReadOnly requests the skills bundle and seeds MCP in Advisor (read-only) mode.
	MCPInstallReadOnly MCPInstallMode = "readonly"
	// MCPInstallOperator requests the skills bundle and seeds MCP in Operator mode.
	MCPInstallOperator MCPInstallMode = "operator"
)

// InstallConfig holds upfront server configuration written as a 4 KiB trailer after the Wi-Fi trailer slot.
type InstallConfig struct {
	Hostname              string         `json:"hostname,omitempty"`
	StorageMode           StorageMode    `json:"storage_mode,omitempty"`
	MCPInstallMode        MCPInstallMode `json:"mcp_install_mode,omitempty"`
	BackupScheduleEnabled *bool          `json:"backup_schedule_enabled,omitempty"`
}

type installConfigTrailerPayload struct {
	Hostname              string         `json:"hostname,omitempty"`
	StorageMode           StorageMode    `json:"storage_mode,omitempty"`
	MCPInstallMode        MCPInstallMode `json:"mcp_install_mode,omitempty"`
	BackupScheduleEnabled *bool          `json:"backup_schedule_enabled,omitempty"`
	SHA256                string         `json:"sha256"`
}

// ValidateHostname validates that hostname is an RFC 1123 lowercase label:
// 1-63 characters, lowercase alphanumeric or hyphen, with no leading or trailing hyphen.
func ValidateHostname(hostname string) error {
	if len(hostname) == 0 || len(hostname) > 63 {
		return fmt.Errorf("hostname %q must be between 1 and 63 characters", hostname)
	}
	if hostname[0] == '-' || hostname[len(hostname)-1] == '-' {
		return fmt.Errorf("hostname %q cannot start or end with a hyphen", hostname)
	}
	for i := 0; i < len(hostname); i++ {
		c := hostname[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return fmt.Errorf("hostname %q contains invalid character %q (only lowercase letters, digits, and hyphens are allowed)", hostname, c)
		}
	}
	return nil
}

// Validate checks that all populated fields in InstallConfig are valid.
func (c InstallConfig) Validate() error {
	if c.Hostname != "" {
		if err := ValidateHostname(c.Hostname); err != nil {
			return err
		}
	}
	switch c.StorageMode {
	case "", StorageAuto, StorageHDDOnly:
	default:
		return fmt.Errorf("invalid storage_mode %q (expected %q or %q)", c.StorageMode, StorageAuto, StorageHDDOnly)
	}
	switch c.MCPInstallMode {
	case "", MCPInstallNone, MCPInstallReadOnly, MCPInstallOperator:
	default:
		return fmt.Errorf("invalid mcp_install_mode %q (expected %q, %q, or %q)", c.MCPInstallMode, MCPInstallNone, MCPInstallReadOnly, MCPInstallOperator)
	}
	return nil
}

// canonicalInstallConfigJSON marshals cfg with sorted keys and compact formatting
// so Go and Python compute identical SHA-256 digests over the payload.
func canonicalInstallConfigJSON(cfg InstallConfig) ([]byte, error) {
	m := make(map[string]any, 4)
	if cfg.Hostname != "" {
		m["hostname"] = cfg.Hostname
	}
	if cfg.StorageMode != "" {
		m["storage_mode"] = string(cfg.StorageMode)
	}
	if cfg.MCPInstallMode != "" {
		m["mcp_install_mode"] = string(cfg.MCPInstallMode)
	}
	if cfg.BackupScheduleEnabled != nil {
		m["backup_schedule_enabled"] = *cfg.BackupScheduleEnabled
	}
	return json.Marshal(m)
}

func installConfigChecksum(cfg InstallConfig) (string, error) {
	canonical, err := canonicalInstallConfigJSON(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal canonical install config JSON: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// InstallConfigTrailerOffset returns the byte offset immediately after the Wi-Fi trailer slot.
func InstallConfigTrailerOffset(isoSize int64) int64 {
	return WiFiTrailerOffset(isoSize) + WiFiTrailerSize
}

// EncodeInstallConfigTrailer encodes cfg into a fixed 4096-byte NUL-padded trailer block
// prefixed with InstallConfigTrailerMagic and protected by a SHA-256 checksum over the canonical JSON payload.
func EncodeInstallConfigTrailer(cfg InstallConfig) ([]byte, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	checksum, err := installConfigChecksum(cfg)
	if err != nil {
		return nil, err
	}

	payload := installConfigTrailerPayload{
		Hostname:              cfg.Hostname,
		StorageMode:           cfg.StorageMode,
		MCPInstallMode:        cfg.MCPInstallMode,
		BackupScheduleEnabled: cfg.BackupScheduleEnabled,
		SHA256:                checksum,
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal install config trailer JSON: %w", err)
	}

	totalLen := len(InstallConfigTrailerMagic) + len(rawJSON) + 1
	if totalLen > InstallConfigTrailerSize {
		return nil, fmt.Errorf("install config trailer payload (%d bytes) exceeds maximum size of %d bytes", totalLen, InstallConfigTrailerSize)
	}

	out := make([]byte, InstallConfigTrailerSize)
	n := copy(out, InstallConfigTrailerMagic)
	n += copy(out[n:], rawJSON)
	out[n] = '\n'
	return out, nil
}

// DecodeInstallConfigTrailer parses and verifies an install config trailer block encoded by EncodeInstallConfigTrailer.
func DecodeInstallConfigTrailer(buf []byte) (*InstallConfig, error) {
	magic := []byte(InstallConfigTrailerMagic)
	if !bytes.HasPrefix(buf, magic) {
		return nil, fmt.Errorf("install config trailer magic header not found")
	}

	rest := buf[len(magic):]
	nl := bytes.IndexByte(rest, '\n')
	if nl < 0 {
		return nil, fmt.Errorf("install config trailer JSON line is not newline-terminated")
	}

	line := rest[:nl]
	var payload installConfigTrailerPayload
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode install config trailer JSON: %w", err)
	}

	cfg := InstallConfig{
		Hostname:              payload.Hostname,
		StorageMode:           payload.StorageMode,
		MCPInstallMode:        payload.MCPInstallMode,
		BackupScheduleEnabled: payload.BackupScheduleEnabled,
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid install config trailer: %w", err)
	}

	expected, err := installConfigChecksum(cfg)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(payload.SHA256), expected) {
		return nil, fmt.Errorf("install config trailer checksum mismatch (expected %s, got %s)", expected, payload.SHA256)
	}

	return &cfg, nil
}
