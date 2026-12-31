package web

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// parseMemoryMB parses a numeric value string and unit ("GB", "GiB", "MB", "MiB", or "")
// into rounded megabytes (MiB). Rejects non-positive, NaN, Inf, or unknown units.
func parseMemoryMB(valStr, unitStr string) (int64, error) {
	s := strings.TrimSpace(valStr)
	if s == "" {
		return 0, fmt.Errorf("memory value is required")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory value %q", valStr)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, fmt.Errorf("memory value must be a positive number")
	}

	unit := strings.ToUpper(strings.TrimSpace(unitStr))
	switch unit {
	case "GB", "GIB":
		mb := math.Round(v * 1024)
		if mb < 1 {
			return 0, fmt.Errorf("memory value is too small")
		}
		return int64(mb), nil
	case "MB", "MIB", "":
		mb := math.Round(v)
		if mb < 1 {
			return 0, fmt.Errorf("memory value is too small")
		}
		return int64(mb), nil
	default:
		return 0, fmt.Errorf("unsupported memory unit %q (use GB or MB)", unitStr)
	}
}

// splitMemoryInput splits a megabyte value into a clean display value and unit
// ("GB" or "MB") suitable for paired numeric + unit selector inputs.
func splitMemoryInput(mb int64) (value string, unit string) {
	if mb >= 1024 && mb%256 == 0 {
		gb := float64(mb) / 1024.0
		formatted := strconv.FormatFloat(gb, 'f', -1, 64)
		return formatted, "GB"
	}
	return strconv.FormatInt(mb, 10), "MB"
}

// formatMBHuman formats megabytes into a concise human-readable string,
// e.g. 4096 -> "4 GB", 2560 -> "2.5 GB", 512 -> "512 MB", 0 -> "0 MB".
func formatMBHuman(mb int64) string {
	if mb <= 0 {
		return "0 MB"
	}
	if mb >= 1024 {
		if mb%1024 == 0 {
			return fmt.Sprintf("%d GB", mb/1024)
		}
		gb := float64(mb) / 1024.0
		if mb%256 == 0 {
			s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", gb), "0"), ".")
			return s + " GB"
		}
		return fmt.Sprintf("%.1f GB", gb)
	}
	return fmt.Sprintf("%d MB", mb)
}

// formatBytesHuman formats a byte count into B, KB, MB, or GB (1 decimal for KB/MB/GB).
func formatBytesHuman(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b < kib:
		return fmt.Sprintf("%d B", b)
	case b < mib:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(kib))
	case b < gib:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mib))
	default:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(gib))
	}
}
