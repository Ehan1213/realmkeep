package usb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// DefaultPrebuiltISOManifestURL is the GitHub Releases URL for the split pre-built installer ISO manifest.
const DefaultPrebuiltISOManifestURL = "https://github.com/Ehan1213/realmkeep/releases/latest/download/realmkeep-installer.iso.json"

const maxManifestBytes = 1 << 20 // 1 MiB safety limit for manifest JSON

// ISOPart describes a single sequential chunk of a split installer ISO release asset.
type ISOPart struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url,omitempty"`
}

// ISOManifest describes a split pre-built installer ISO published on GitHub Releases.
type ISOManifest struct {
	Version           string    `json:"version"`
	Filename          string    `json:"filename"`
	Size              int64     `json:"size"`
	SHA256            string    `json:"sha256"`
	UbuntuSHA256      string    `json:"ubuntu_sha256,omitempty"`
	ISOTemplateSHA256 string    `json:"iso_template_sha256,omitempty"`
	Parts             []ISOPart `json:"parts"`
}

// Validate checks that m is well-formed, safe to assemble, and has consistent sizes and hashes.
func (m *ISOManifest) Validate() error {
	if m == nil {
		return fmt.Errorf("ISO manifest is nil")
	}
	if !isSafeAssetName(m.Filename) {
		return fmt.Errorf("ISO manifest has invalid filename %q", m.Filename)
	}
	if m.Size <= 0 {
		return fmt.Errorf("ISO manifest size must be positive (got %d)", m.Size)
	}
	if !isValidSHA256Hex(m.SHA256) {
		return fmt.Errorf("ISO manifest has invalid sha256 %q", m.SHA256)
	}
	if len(m.Parts) == 0 {
		return fmt.Errorf("ISO manifest has no parts")
	}

	seen := make(map[string]struct{}, len(m.Parts))
	var sum int64
	for i, p := range m.Parts {
		if !isSafeAssetName(p.Name) {
			return fmt.Errorf("ISO manifest part[%d] has invalid name %q", i, p.Name)
		}
		if _, dup := seen[p.Name]; dup {
			return fmt.Errorf("ISO manifest contains duplicate part %q", p.Name)
		}
		seen[p.Name] = struct{}{}
		if p.Size <= 0 {
			return fmt.Errorf("ISO manifest part %q size must be positive (got %d)", p.Name, p.Size)
		}
		if !isValidSHA256Hex(p.SHA256) {
			return fmt.Errorf("ISO manifest part %q has invalid sha256 %q", p.Name, p.SHA256)
		}
		if rawURL := strings.TrimSpace(p.URL); rawURL != "" {
			u, err := url.Parse(rawURL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return fmt.Errorf("ISO manifest part %q has invalid url %q", p.Name, p.URL)
			}
		}
		sum += p.Size
	}
	if sum != m.Size {
		return fmt.Errorf("ISO manifest part sizes sum to %d, want %d", sum, m.Size)
	}
	return nil
}

func isSafeAssetName(name string) bool {
	if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
		return false
	}
	if name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return true
}

func isValidSHA256Hex(h string) bool {
	if len(h) != 64 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

func isManifestURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && u.Path != "" {
		return strings.HasSuffix(strings.ToLower(u.Path), ".json")
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(rawURL)), ".json")
}

func manifestPartURL(manifestURL, partName string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(manifestURL))
	if err != nil {
		return "", fmt.Errorf("parse manifest URL %q: %w", manifestURL, err)
	}
	u.Path = path.Join(path.Dir(u.Path), partName)
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func fetchISOManifest(ctx context.Context, manifestURL string) (*ISOManifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build manifest request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch ISO manifest %s: %w", manifestURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch ISO manifest %s: unexpected HTTP %d", manifestURL, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read ISO manifest: %w", err)
	}
	if len(raw) > maxManifestBytes {
		return nil, fmt.Errorf("ISO manifest exceeds %d bytes", maxManifestBytes)
	}

	var m ISOManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode ISO manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

func verifyFileSizeAndSHA256(filePath string, expectedSize int64, expectedSHA256 string) (bool, error) {
	st, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if st.IsDir() || st.Size() != expectedSize {
		return false, nil
	}

	f, err := os.Open(filePath)
	if err != nil {
		return false, err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expectedSHA256), nil
}

// DownloadPrebuiltISO downloads the pre-built installer ISO (supporting both split .json manifests
// and direct .iso URLs) to destPath with human-readable progress output.
// Returns cached=true if destPath already existed and matched the manifest's size and SHA-256.
func DownloadPrebuiltISO(ctx context.Context, downloadURL, destPath string, stdout io.Writer) (bool, error) {
	printed := false
	cached, err := DownloadPrebuiltISOFn(ctx, downloadURL, destPath, func(p Progress) {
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
	return cached, err
}

// DownloadPrebuiltISOFn downloads a pre-built installer ISO to destPath, reporting unified progress via progressFn.
// If downloadURL ends with ".json", it fetches and validates the ISOManifest, returns cached=true immediately if
// destPath already matches size and SHA-256, and otherwise streams all parts sequentially into destPath.part,
// verifying each part's SHA-256 and the full ISO SHA-256 before atomically renaming to destPath.
// For non-.json URLs, it falls back cleanly to DownloadFileWithProgressFn.
func DownloadPrebuiltISOFn(ctx context.Context, downloadURL, destPath string, progressFn func(Progress)) (bool, error) {
	if !isManifestURL(downloadURL) {
		return false, DownloadFileWithProgressFn(ctx, downloadURL, destPath, progressFn)
	}

	manifest, err := fetchISOManifest(ctx, downloadURL)
	if err != nil {
		return false, err
	}

	if ok, err := verifyFileSizeAndSHA256(destPath, manifest.Size, manifest.SHA256); err == nil && ok {
		return true, nil
	}

	if dir := filepath.Dir(destPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false, fmt.Errorf("create directory for %q: %w", destPath, err)
		}
	}

	tmpPath := destPath + ".part"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return false, fmt.Errorf("create temp file %q: %w", tmpPath, err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	buf := make([]byte, 256*1024)
	fullHasher := sha256.New()
	var totalWritten int64
	start := time.Now()
	lastReport := time.Time{}

	report := func(force bool) {
		if progressFn == nil {
			return
		}
		if !force && time.Since(lastReport) < 150*time.Millisecond {
			return
		}
		elapsed := time.Since(start).Seconds()
		rate := 0.0
		if elapsed > 0 {
			rate = float64(totalWritten) / elapsed
		}
		pct := float64(totalWritten) * 100.0 / float64(manifest.Size)
		progressFn(Progress{
			Phase:       "downloading",
			BytesDone:   totalWritten,
			TotalBytes:  manifest.Size,
			Percent:     pct,
			BytesPerSec: rate,
		})
		lastReport = time.Now()
	}

	for _, part := range manifest.Parts {
		partURL := strings.TrimSpace(part.URL)
		if partURL == "" {
			var err error
			partURL, err = manifestPartURL(downloadURL, part.Name)
			if err != nil {
				cleanup()
				return false, err
			}
		}
		if err := streamManifestPart(ctx, partURL, part, f, fullHasher, buf, &totalWritten, manifest.Size, report); err != nil {
			cleanup()
			return false, err
		}
	}

	if totalWritten != manifest.Size {
		cleanup()
		return false, fmt.Errorf("assembled ISO size mismatch: got %d bytes, want %d", totalWritten, manifest.Size)
	}
	gotFullHash := hex.EncodeToString(fullHasher.Sum(nil))
	if !strings.EqualFold(gotFullHash, manifest.SHA256) {
		cleanup()
		return false, fmt.Errorf("assembled ISO SHA-256 mismatch: got %s, want %s", gotFullHash, strings.ToLower(manifest.SHA256))
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("close %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("finalize %q: %w", destPath, err)
	}
	report(true)
	return false, nil
}

func streamManifestPart(
	ctx context.Context,
	partURL string,
	part ISOPart,
	dst io.Writer,
	fullHasher io.Writer,
	buf []byte,
	totalWritten *int64,
	totalSize int64,
	report func(force bool),
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, partURL, nil)
	if err != nil {
		return fmt.Errorf("build request for part %s: %w", part.Name, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download part %s: %w", part.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download part %s: unexpected HTTP %d", part.Name, resp.StatusCode)
	}

	partHasher := sha256.New()
	limited := io.LimitReader(resp.Body, part.Size+1)
	var partWritten int64

	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, err := dst.Write(chunk); err != nil {
				return fmt.Errorf("write part %s: %w", part.Name, err)
			}
			_, _ = partHasher.Write(chunk)
			_, _ = fullHasher.Write(chunk)
			partWritten += int64(n)
			*totalWritten += int64(n)
			if partWritten > part.Size {
				return fmt.Errorf("part %s exceeds declared size %d bytes", part.Name, part.Size)
			}
			report(*totalWritten >= totalSize)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read part %s: %w", part.Name, readErr)
		}
	}

	if partWritten != part.Size {
		return fmt.Errorf("part %s size mismatch: got %d bytes, want %d", part.Name, partWritten, part.Size)
	}
	gotHash := hex.EncodeToString(partHasher.Sum(nil))
	if !strings.EqualFold(gotHash, part.SHA256) {
		return fmt.Errorf("part %s SHA-256 mismatch: got %s, want %s", part.Name, gotHash, strings.ToLower(part.SHA256))
	}
	return nil
}
