package web

import "testing"

func TestParseMemoryMB(t *testing.T) {
	tests := []struct {
		name    string
		val     string
		unit    string
		want    int64
		wantErr bool
	}{
		{"integer GB", "4", "GB", 4096, false},
		{"decimal GB", "4.5", "GB", 4608, false},
		{"lowercase gib", "2.5", "gib", 2560, false},
		{"integer MB", "512", "MB", 512, false},
		{"lowercase mib", "768", "mib", 768, false},
		{"empty unit defaults to MB", "1024", "", 1024, false},
		{"decimal MB rounds", "512.6", "MB", 513, false},
		{"whitespace trimmed", "  6  ", " gb ", 6144, false},
		{"zero rejected", "0", "GB", 0, true},
		{"negative rejected", "-2", "GB", 0, true},
		{"NaN rejected", "NaN", "GB", 0, true},
		{"Inf rejected", "Inf", "GB", 0, true},
		{"neg Inf rejected", "-Inf", "MB", 0, true},
		{"empty value rejected", "", "GB", 0, true},
		{"non-numeric rejected", "abc", "MB", 0, true},
		{"unknown unit rejected", "4", "TB", 0, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseMemoryMB(tc.val, tc.unit)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseMemoryMB(%q, %q) expected error, got %d", tc.val, tc.unit, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseMemoryMB(%q, %q) unexpected error: %v", tc.val, tc.unit, err)
			}
			if got != tc.want {
				t.Fatalf("parseMemoryMB(%q, %q) = %d, want %d", tc.val, tc.unit, got, tc.want)
			}
		})
	}
}

func TestSplitMemoryInput(t *testing.T) {
	tests := []struct {
		mb       int64
		wantVal  string
		wantUnit string
	}{
		{0, "0", "MB"},
		{512, "512", "MB"},
		{1024, "1", "GB"},
		{1536, "1.5", "GB"},
		{2048, "2", "GB"},
		{2560, "2.5", "GB"},
		{4096, "4", "GB"},
		{6144, "6", "GB"},
		{8192, "8", "GB"},
		{12288, "12", "GB"},
		{16384, "16", "GB"},
		{1280, "1.25", "GB"},
		{1500, "1500", "MB"},
		{3000, "3000", "MB"},
	}

	for _, tc := range tests {
		val, unit := splitMemoryInput(tc.mb)
		if val != tc.wantVal || unit != tc.wantUnit {
			t.Errorf("splitMemoryInput(%d) = (%q, %q), want (%q, %q)", tc.mb, val, unit, tc.wantVal, tc.wantUnit)
		}
	}
}

func TestFormatMBHuman(t *testing.T) {
	tests := []struct {
		mb   int64
		want string
	}{
		{0, "0 MB"},
		{-100, "0 MB"},
		{512, "512 MB"},
		{1024, "1 GB"},
		{2560, "2.5 GB"},
		{4096, "4 GB"},
		{6144, "6 GB"},
		{1280, "1.25 GB"},
		{1500, "1.5 GB"},
	}

	for _, tc := range tests {
		if got := formatMBHuman(tc.mb); got != tc.want {
			t.Errorf("formatMBHuman(%d) = %q, want %q", tc.mb, got, tc.want)
		}
	}
}

func TestFormatBytesHuman(t *testing.T) {
	tests := []struct {
		b    int64
		want string
	}{
		{0, "0 B"},
		{-5, "0 B"},
		{512, "512 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1024 * 1024, "1.0 MB"},
		{5 * 1024 * 1024 / 2, "2.5 MB"},
		{1024 * 1024 * 1024, "1.0 GB"},
		{3 * 1024 * 1024 * 1024 / 2, "1.5 GB"},
	}

	for _, tc := range tests {
		if got := formatBytesHuman(tc.b); got != tc.want {
			t.Errorf("formatBytesHuman(%d) = %q, want %q", tc.b, got, tc.want)
		}
	}
}
