package usb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const (
	// WiFiTrailerMagic identifies the start of a Realmkeep Wi-Fi configuration trailer block.
	WiFiTrailerMagic = "REALMKEEP_WIFI_V1\n"
	// WiFiTrailerSize is the fixed NUL-padded size (4 KiB) of the Wi-Fi trailer block.
	WiFiTrailerSize = 4096
	// WiFiTrailerAlign is the 1 MiB alignment boundary after the ISO image where the trailer is written.
	WiFiTrailerAlign = 1024 * 1024
)

// WiFiConfig holds optional Wi-Fi credentials written as a 4 KiB trailer after the ISO image.
type WiFiConfig struct {
	SSID     string `json:"ssid"`
	Password string `json:"password,omitempty"`
}

type wifiTrailerPayload struct {
	SSID     string `json:"ssid"`
	Password string `json:"password"`
	SHA256   string `json:"sha256"`
}

func wifiConfigChecksum(ssid, password string) string {
	sum := sha256.Sum256([]byte(ssid + "\x00" + password))
	return hex.EncodeToString(sum[:])
}

// WiFiTrailerOffset returns the next 1 MiB-aligned byte offset at or after isoSize.
func WiFiTrailerOffset(isoSize int64) int64 {
	if isoSize <= 0 {
		return 0
	}
	return ((isoSize + WiFiTrailerAlign - 1) / WiFiTrailerAlign) * WiFiTrailerAlign
}

// EncodeWiFiTrailer encodes cfg into a fixed 4096-byte NUL-padded trailer block
// prefixed with WiFiTrailerMagic and protected by a SHA-256 checksum.
func EncodeWiFiTrailer(cfg WiFiConfig) ([]byte, error) {
	if strings.TrimSpace(cfg.SSID) == "" {
		return nil, fmt.Errorf("Wi-Fi SSID cannot be empty")
	}

	payload := wifiTrailerPayload{
		SSID:     cfg.SSID,
		Password: cfg.Password,
		SHA256:   wifiConfigChecksum(cfg.SSID, cfg.Password),
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal Wi-Fi trailer JSON: %w", err)
	}

	totalLen := len(WiFiTrailerMagic) + len(rawJSON) + 1
	if totalLen > WiFiTrailerSize {
		return nil, fmt.Errorf("Wi-Fi trailer payload (%d bytes) exceeds maximum size of %d bytes", totalLen, WiFiTrailerSize)
	}

	out := make([]byte, WiFiTrailerSize)
	n := copy(out, WiFiTrailerMagic)
	n += copy(out[n:], rawJSON)
	out[n] = '\n'
	return out, nil
}

// DecodeWiFiTrailer parses and verifies a Wi-Fi trailer block encoded by EncodeWiFiTrailer.
func DecodeWiFiTrailer(buf []byte) (*WiFiConfig, error) {
	magic := []byte(WiFiTrailerMagic)
	if !bytes.HasPrefix(buf, magic) {
		return nil, fmt.Errorf("Wi-Fi trailer magic header not found")
	}

	rest := buf[len(magic):]
	nl := bytes.IndexByte(rest, '\n')
	if nl < 0 {
		return nil, fmt.Errorf("Wi-Fi trailer JSON line is not newline-terminated")
	}

	line := rest[:nl]
	var payload wifiTrailerPayload
	if err := json.Unmarshal(line, &payload); err != nil {
		return nil, fmt.Errorf("decode Wi-Fi trailer JSON: %w", err)
	}
	if strings.TrimSpace(payload.SSID) == "" {
		return nil, fmt.Errorf("Wi-Fi trailer contains empty SSID")
	}

	expected := wifiConfigChecksum(payload.SSID, payload.Password)
	if !strings.EqualFold(strings.TrimSpace(payload.SHA256), expected) {
		return nil, fmt.Errorf("Wi-Fi trailer checksum mismatch (expected %s, got %s)", expected, payload.SHA256)
	}

	return &WiFiConfig{
		SSID:     payload.SSID,
		Password: payload.Password,
	}, nil
}

// RenderNetplanWiFiYAML renders a Netplan v2 configuration matching any wireless interface (wl*)
// with DHCPv4 enabled and the given SSID (and optional WPA password).
func RenderNetplanWiFiYAML(ssid, password string) string {
	var b strings.Builder
	b.WriteString("network:\n")
	b.WriteString("  version: 2\n")
	b.WriteString("  wifis:\n")
	b.WriteString("    realmkeep-wifi:\n")
	b.WriteString("      match:\n")
	b.WriteString("        name: \"wl*\"\n")
	b.WriteString("      dhcp4: true\n")
	b.WriteString("      optional: true\n")
	b.WriteString("      access-points:\n")
	if password == "" {
		fmt.Fprintf(&b, "        %s: {}\n", strconv.Quote(ssid))
	} else {
		fmt.Fprintf(&b, "        %s:\n", strconv.Quote(ssid))
		fmt.Fprintf(&b, "          password: %s\n", strconv.Quote(password))
	}
	return b.String()
}
