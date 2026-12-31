package usb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestDownloadPrebuiltISO_MultipartStreamAndCache(t *testing.T) {
	part0 := bytes.Repeat([]byte("PART-ZERO-DATA-0123456789abcdef"), 1024)
	part1 := bytes.Repeat([]byte("PART-ONE-BLOCK-fedcba9876543210"), 1536)
	part2 := []byte("FINAL-TAIL-CHUNK")
	fullISO := append(append(append([]byte(nil), part0...), part1...), part2...)

	manifest := ISOManifest{
		Version:  "v1.0.0",
		Filename: "realmkeep-installer.iso",
		Size:     int64(len(fullISO)),
		SHA256:   sha256Hex(fullISO),
		Parts: []ISOPart{
			{Name: "realmkeep-installer.iso.part00", Size: int64(len(part0)), SHA256: sha256Hex(part0)},
			{Name: "realmkeep-installer.iso.part01", Size: int64(len(part1)), SHA256: sha256Hex(part1)},
			{Name: "realmkeep-installer.iso.part02", Size: int64(len(part2)), SHA256: sha256Hex(part2)},
		},
	}

	var partHits atomic.Int64
	var curManifest atomic.Value
	curManifest.Store(manifest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest/download/realmkeep-installer.iso.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(curManifest.Load())
		case "/releases/latest/download/realmkeep-installer.iso.part00":
			partHits.Add(1)
			_, _ = w.Write(part0)
		case "/releases/latest/download/realmkeep-installer.iso.part01":
			partHits.Add(1)
			_, _ = w.Write(part1)
		case "/releases/latest/download/realmkeep-installer.iso.part02":
			partHits.Add(1)
			_, _ = w.Write(part2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	manifestURL := srv.URL + "/releases/latest/download/realmkeep-installer.iso.json"
	destPath := filepath.Join(t.TempDir(), "realmkeep", "realmkeep-installer.iso")

	// 1. Fresh multi-part streaming download with progress reporting.
	var lastProgress Progress
	var progressCount int
	cached, err := DownloadPrebuiltISOFn(context.Background(), manifestURL, destPath, func(p Progress) {
		lastProgress = p
		progressCount++
	})
	if err != nil {
		t.Fatalf("first DownloadPrebuiltISOFn: %v", err)
	}
	if cached {
		t.Fatal("expected cached=false on initial download")
	}
	if partHits.Load() != 3 {
		t.Fatalf("expected 3 part downloads, got %d", partHits.Load())
	}
	if progressCount == 0 || lastProgress.BytesDone != int64(len(fullISO)) || lastProgress.TotalBytes != int64(len(fullISO)) || lastProgress.Phase != "downloading" {
		t.Fatalf("unexpected progress updates: count=%d last=%+v", progressCount, lastProgress)
	}
	gotData, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read destPath: %v", err)
	}
	if !bytes.Equal(gotData, fullISO) {
		t.Fatal("assembled ISO bytes do not match expected payload")
	}
	if _, err := os.Stat(destPath + ".part"); !os.IsNotExist(err) {
		t.Fatalf("expected temp .part file to be removed, stat err=%v", err)
	}

	// 2. Second call hits cache without downloading any part.
	partHits.Store(0)
	cached, err = DownloadPrebuiltISOFn(context.Background(), manifestURL, destPath, nil)
	if err != nil {
		t.Fatalf("second DownloadPrebuiltISOFn: %v", err)
	}
	if !cached {
		t.Fatal("expected cached=true on matching size and SHA-256")
	}
	if partHits.Load() != 0 {
		t.Fatalf("expected 0 part downloads on cache hit, got %d", partHits.Load())
	}

	// 3. Manifest hash change invalidates cache and re-downloads parts.
	updatedPart2 := []byte("UPDATED-TAIL-NEW")
	updatedISO := append(append(append([]byte(nil), part0...), part1...), updatedPart2...)
	updatedManifest := ISOManifest{
		Version:  "v1.0.1",
		Filename: "realmkeep-installer.iso",
		Size:     int64(len(updatedISO)),
		SHA256:   sha256Hex(updatedISO),
		Parts: []ISOPart{
			{Name: "realmkeep-installer.iso.part00", Size: int64(len(part0)), SHA256: sha256Hex(part0)},
			{Name: "realmkeep-installer.iso.part01", Size: int64(len(part1)), SHA256: sha256Hex(part1)},
			{Name: "realmkeep-installer.iso.part02", Size: int64(len(updatedPart2)), SHA256: sha256Hex(updatedPart2)},
		},
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realmkeep-installer.iso.json":
			_ = json.NewEncoder(w).Encode(updatedManifest)
		case "/realmkeep-installer.iso.part00":
			_, _ = w.Write(part0)
		case "/realmkeep-installer.iso.part01":
			_, _ = w.Write(part1)
		case "/realmkeep-installer.iso.part02":
			_, _ = w.Write(updatedPart2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()

	cached, err = DownloadPrebuiltISOFn(context.Background(), srv2.URL+"/realmkeep-installer.iso.json", destPath, nil)
	if err != nil {
		t.Fatalf("cache invalidation DownloadPrebuiltISOFn: %v", err)
	}
	if cached {
		t.Fatal("expected cached=false when manifest hash changed")
	}
	gotUpdated, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read updated destPath: %v", err)
	}
	if !bytes.Equal(gotUpdated, updatedISO) {
		t.Fatal("updated ISO bytes do not match new manifest payload")
	}
}

func TestDownloadPrebuiltISO_TamperedPartRejected(t *testing.T) {
	part0 := []byte("valid-part-zero-bytes")
	part1 := []byte("valid-part-one-bytes")
	tampered := []byte("BAD!!-part-one-bytes")
	fullISO := append(append([]byte(nil), part0...), part1...)

	manifest := ISOManifest{
		Version:  "v1.0.0",
		Filename: "realmkeep-installer.iso",
		Size:     int64(len(fullISO)),
		SHA256:   sha256Hex(fullISO),
		Parts: []ISOPart{
			{Name: "realmkeep-installer.iso.part00", Size: int64(len(part0)), SHA256: sha256Hex(part0)},
			{Name: "realmkeep-installer.iso.part01", Size: int64(len(part1)), SHA256: sha256Hex(part1)},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realmkeep-installer.iso.json":
			_ = json.NewEncoder(w).Encode(manifest)
		case "/realmkeep-installer.iso.part00":
			_, _ = w.Write(part0)
		case "/realmkeep-installer.iso.part01":
			_, _ = w.Write(tampered)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	destPath := filepath.Join(t.TempDir(), "realmkeep-installer.iso")
	_, err := DownloadPrebuiltISOFn(context.Background(), srv.URL+"/realmkeep-installer.iso.json", destPath, nil)
	if err == nil {
		t.Fatal("expected error for tampered part")
	}
	if !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
	}
	if _, statErr := os.Stat(destPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected destPath not to exist after failed verification, err=%v", statErr)
	}
	if _, statErr := os.Stat(destPath + ".part"); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp .part file to be cleaned up, err=%v", statErr)
	}
}

func TestDownloadPrebuiltISO_DirectISOFallback(t *testing.T) {
	payload := bytes.Repeat([]byte("DIRECT-ISO-PAYLOAD"), 512)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/custom.iso" {
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	destPath := filepath.Join(t.TempDir(), "custom.iso")
	var sawProgress bool
	cached, err := DownloadPrebuiltISOFn(context.Background(), srv.URL+"/custom.iso", destPath, func(p Progress) {
		sawProgress = true
	})
	if err != nil {
		t.Fatalf("direct ISO DownloadPrebuiltISOFn: %v", err)
	}
	if cached {
		t.Fatal("expected cached=false for direct .iso URL")
	}
	if !sawProgress {
		t.Fatal("expected progress callback for direct .iso download")
	}
	got, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read direct ISO: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("direct ISO payload mismatch")
	}
}

func TestISOManifestValidate(t *testing.T) {
	goodHash := strings.Repeat("a", 64)
	cases := []struct {
		name    string
		m       ISOManifest
		wantErr bool
	}{
		{
			name: "valid",
			m: ISOManifest{
				Filename: "realmkeep-installer.iso",
				Size:     100,
				SHA256:   goodHash,
				Parts:    []ISOPart{{Name: "p0", Size: 100, SHA256: goodHash}},
			},
		},
		{
			name: "traversal part name",
			m: ISOManifest{
				Filename: "realmkeep-installer.iso",
				Size:     100,
				SHA256:   goodHash,
				Parts:    []ISOPart{{Name: "../evil", Size: 100, SHA256: goodHash}},
			},
			wantErr: true,
		},
		{
			name: "size sum mismatch",
			m: ISOManifest{
				Filename: "realmkeep-installer.iso",
				Size:     100,
				SHA256:   goodHash,
				Parts:    []ISOPart{{Name: "p0", Size: 99, SHA256: goodHash}},
			},
			wantErr: true,
		},
		{
			name: "duplicate part",
			m: ISOManifest{
				Filename: "realmkeep-installer.iso",
				Size:     100,
				SHA256:   goodHash,
				Parts: []ISOPart{
					{Name: "p0", Size: 50, SHA256: goodHash},
					{Name: "p0", Size: 50, SHA256: goodHash},
				},
			},
			wantErr: true,
		},
		{
			name: "no parts",
			m: ISOManifest{
				Filename: "realmkeep-installer.iso",
				Size:     100,
				SHA256:   goodHash,
			},
			wantErr: true,
		},
		{
			name: "invalid part url scheme",
			m: ISOManifest{
				Filename: "realmkeep-installer.iso",
				Size:     100,
				SHA256:   goodHash,
				Parts:    []ISOPart{{Name: "p0", Size: 100, SHA256: goodHash, URL: "file:///etc/passwd"}},
			},
			wantErr: true,
		},
		{
			name: "valid explicit part url",
			m: ISOManifest{
				Filename: "realmkeep-installer.iso",
				Size:     100,
				SHA256:   goodHash,
				Parts:    []ISOPart{{Name: "p0", Size: 100, SHA256: goodHash, URL: "https://github.com/Ehan1213/realmkeep/releases/download/v1.0.0/p0"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.m.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestDownloadPrebuiltISO_ExplicitPartURLs(t *testing.T) {
	part0 := bytes.Repeat([]byte("X"), 4096)
	part1 := bytes.Repeat([]byte("Y"), 2048)
	full := append(append([]byte(nil), part0...), part1...)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0.1/realmkeep-installer.iso.json":
			m := ISOManifest{
				Version:           "v1.0.1",
				Filename:          "realmkeep-installer.iso",
				Size:              int64(len(full)),
				SHA256:            sha256Hex(full),
				UbuntuSHA256:      strings.Repeat("1", 64),
				ISOTemplateSHA256: strings.Repeat("2", 64),
				Parts: []ISOPart{
					{Name: "realmkeep-installer.iso.part00", Size: int64(len(part0)), SHA256: sha256Hex(part0), URL: srv.URL + "/v1.0.0/realmkeep-installer.iso.part00"},
					{Name: "realmkeep-installer.iso.part01", Size: int64(len(part1)), SHA256: sha256Hex(part1), URL: srv.URL + "/v1.0.0/realmkeep-installer.iso.part01"},
				},
			}
			_ = json.NewEncoder(w).Encode(m)
		case "/v1.0.0/realmkeep-installer.iso.part00":
			_, _ = w.Write(part0)
		case "/v1.0.0/realmkeep-installer.iso.part01":
			_, _ = w.Write(part1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "realmkeep-installer.iso")
	cached, err := DownloadPrebuiltISOFn(context.Background(), srv.URL+"/v1.0.1/realmkeep-installer.iso.json", dest, nil)
	if err != nil {
		t.Fatalf("DownloadPrebuiltISOFn failed: %v", err)
	}
	if cached {
		t.Fatal("expected cached=false on first download")
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read assembled ISO: %v", err)
	}
	if !bytes.Equal(got, full) {
		t.Fatal("assembled ISO payload mismatch")
	}
}
