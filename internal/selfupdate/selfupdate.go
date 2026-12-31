package selfupdate

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const (
	// DefaultRepo is the upstream GitHub repository slug used for self-updates.
	DefaultRepo = "Ehan1213/realmkeep"
	// DefaultBaseURL is the default GitHub REST API base URL.
	DefaultBaseURL = "https://api.github.com"
	// DefaultHealthTimeout is how long Apply waits for /healthz after restarting.
	DefaultHealthTimeout = 30 * time.Second
	// DefaultHealthPollEvery is the polling interval while waiting for /healthz.
	DefaultHealthPollEvery = 200 * time.Millisecond
)

// ReleaseInfo describes the latest upstream release metadata and resolved assets.
type ReleaseInfo struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	AssetName       string `json:"asset_name,omitempty"`
	AssetURL        string `json:"asset_url,omitempty"`
	ChecksumsURL    string `json:"checksums_url,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
}

// Updater checks for and applies checksum-verified binary updates with automatic rollback.
type Updater struct {
	CurrentVersion     string
	Repo               string
	BaseURL            string
	BinaryPath         string
	HealthzURL         string
	HealthTimeout      time.Duration
	HealthPollEvery    time.Duration
	HTTPClient         *http.Client
	RestartFunc        func(ctx context.Context) error
	DetachedHelperFunc func(ctx context.Context, binaryPath, backupPath string) error
	OS                 string
	Arch               string
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	HTMLURL string        `json:"html_url"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

func (u *Updater) repo() string {
	if strings.TrimSpace(u.Repo) != "" {
		return strings.Trim(u.Repo, "/")
	}
	return DefaultRepo
}

func (u *Updater) baseURL() string {
	if strings.TrimSpace(u.BaseURL) != "" {
		return strings.TrimRight(u.BaseURL, "/")
	}
	return DefaultBaseURL
}

func (u *Updater) httpClient() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (u *Updater) healthTimeout() time.Duration {
	if u.HealthTimeout > 0 {
		return u.HealthTimeout
	}
	return DefaultHealthTimeout
}

func (u *Updater) healthPollEvery() time.Duration {
	if u.HealthPollEvery > 0 {
		return u.HealthPollEvery
	}
	return DefaultHealthPollEvery
}

func (u *Updater) targetOS() string {
	if strings.TrimSpace(u.OS) != "" {
		return u.OS
	}
	return runtime.GOOS
}

func (u *Updater) targetArch() string {
	if strings.TrimSpace(u.Arch) != "" {
		return u.Arch
	}
	return runtime.GOARCH
}

// CheckLatest queries the configured GitHub Releases endpoint for the latest release,
// matching binary asset, and SHA256SUMS manifest.
func (u *Updater) CheckLatest(ctx context.Context) (*ReleaseInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", u.baseURL(), u.repo())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build release check request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "realmkeep-selfupdate")

	resp, err := u.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("query latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("release endpoint returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("decode release JSON: %w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return nil, fmt.Errorf("release JSON missing tag_name")
	}

	assetName, assetURL, checksumsURL := selectReleaseAssets(rel.Assets, u.targetOS(), u.targetArch())

	return &ReleaseInfo{
		CurrentVersion:  u.CurrentVersion,
		LatestVersion:   rel.TagName,
		UpdateAvailable: isNewerVersion(u.CurrentVersion, rel.TagName),
		AssetName:       assetName,
		AssetURL:        assetURL,
		ChecksumsURL:    checksumsURL,
		ReleaseURL:      rel.HTMLURL,
	}, nil
}

// Apply downloads the latest verified binary, swaps it atomically with a .bak copy,
// and either delegates restart/verification/rollback to DetachedHelperFunc (when set,
// e.g. from the running daemon) or performs it synchronously in-process.
func (u *Updater) Apply(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(u.BinaryPath) == "" {
		return fmt.Errorf("%w: BinaryPath is required", core.ErrInvalidInput)
	}
	origInfo, err := os.Stat(u.BinaryPath)
	if err != nil {
		return fmt.Errorf("stat current binary %q: %w", u.BinaryPath, err)
	}
	mode := origInfo.Mode().Perm()
	if mode == 0 {
		mode = 0o755
	}

	info, err := u.CheckLatest(ctx)
	if err != nil {
		return err
	}
	if !info.UpdateAvailable {
		return nil
	}
	if info.AssetURL == "" {
		return fmt.Errorf("no release binary asset found for %s/%s in %s", u.targetOS(), u.targetArch(), info.LatestVersion)
	}
	if info.ChecksumsURL == "" {
		return fmt.Errorf("release %s is missing SHA256SUMS asset", info.LatestVersion)
	}

	expectedSHA, err := u.fetchExpectedSHA256(ctx, info.ChecksumsURL, info.AssetName)
	if err != nil {
		return err
	}

	binDir := filepath.Dir(u.BinaryPath)
	tmpFile, err := os.CreateTemp(binDir, ".realmkeep-update-*")
	if err != nil {
		return fmt.Errorf("create staged binary file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	actualSHA, err := u.downloadToFile(ctx, info.AssetURL, tmpFile)
	closeErr := tmpFile.Close()
	if err != nil {
		return fmt.Errorf("download binary asset: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close staged binary file: %w", closeErr)
	}
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return fmt.Errorf("sha256 mismatch for %s: expected %s, got %s", info.AssetName, expectedSHA, actualSHA)
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return fmt.Errorf("chmod staged binary: %w", err)
	}

	bakPath := u.BinaryPath + ".bak"
	if err := copyFileAtomic(u.BinaryPath, bakPath, mode); err != nil {
		return fmt.Errorf("backup current binary to %q: %w", bakPath, err)
	}

	if err := os.Rename(tmpPath, u.BinaryPath); err != nil {
		return fmt.Errorf("swap updated binary into %q: %w", u.BinaryPath, err)
	}
	cleanupTmp = false

	if u.DetachedHelperFunc != nil {
		return u.DetachedHelperFunc(ctx, u.BinaryPath, bakPath)
	}

	return u.verifyAndRollback(ctx, u.BinaryPath, bakPath, false)
}

// VerifyAndRollback restarts the service, awaits HealthzURL, and either removes
// backupPath on success or restores backupPath over binaryPath and restarts again on failure.
// Intended to be invoked from a detached helper process after the daemon swaps the binary.
func (u *Updater) VerifyAndRollback(ctx context.Context, binaryPath, backupPath string) error {
	if strings.TrimSpace(binaryPath) == "" {
		return fmt.Errorf("%w: binaryPath is required", core.ErrInvalidInput)
	}
	if strings.TrimSpace(backupPath) == "" {
		return fmt.Errorf("%w: backupPath is required", core.ErrInvalidInput)
	}
	return u.verifyAndRollback(ctx, binaryPath, backupPath, true)
}

func (u *Updater) verifyAndRollback(ctx context.Context, binaryPath, backupPath string, removeBackupOnSuccess bool) error {
	if u.RestartFunc != nil {
		if err := u.RestartFunc(ctx); err != nil {
			rbErr := u.rollbackPath(binaryPath, backupPath)
			if rbErr != nil {
				return fmt.Errorf("restart failed (%w); rollback also failed (%v)", err, rbErr)
			}
			return fmt.Errorf("restart failed after binary swap, rolled back to %s: %w", u.CurrentVersion, err)
		}
	}

	if strings.TrimSpace(u.HealthzURL) != "" {
		if err := u.awaitHealthz(ctx); err != nil {
			rbErr := u.rollbackPath(binaryPath, backupPath)
			if rbErr != nil {
				return fmt.Errorf("healthz verification failed (%w); rollback also failed (%v)", err, rbErr)
			}
			return fmt.Errorf("healthz verification failed after update, rolled back to %s: %w", u.CurrentVersion, err)
		}
	}

	if removeBackupOnSuccess {
		if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove backup %q: %w", backupPath, err)
		}
	}
	return nil
}

func (u *Updater) rollbackPath(binaryPath, bakPath string) error {
	if err := os.Rename(bakPath, binaryPath); err != nil {
		return fmt.Errorf("restore backup %q -> %q: %w", bakPath, binaryPath, err)
	}
	if u.RestartFunc != nil {
		rbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := u.RestartFunc(rbCtx); err != nil {
			return fmt.Errorf("restart after rollback: %w", err)
		}
	}
	return nil
}

func (u *Updater) awaitHealthz(ctx context.Context) error {
	deadline := time.Now().Add(u.healthTimeout())
	pollEvery := u.healthPollEvery()

	var lastErr error
	for {
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, u.HealthzURL, nil)
		if err == nil {
			resp, reqErr := u.httpClient().Do(req)
			if reqErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					cancel()
					return nil
				}
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			} else {
				lastErr = reqErr
			}
		} else {
			lastErr = err
		}
		cancel()

		if time.Now().After(deadline) {
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for %s: %w", u.HealthzURL, lastErr)
			}
			return fmt.Errorf("timed out waiting for %s", u.HealthzURL)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

func (u *Updater) fetchExpectedSHA256(ctx context.Context, checksumsURL, assetName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumsURL, nil)
	if err != nil {
		return "", fmt.Errorf("build checksums request: %w", err)
	}
	resp, err := u.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("download SHA256SUMS: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("SHA256SUMS endpoint returned HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read SHA256SUMS: %w", err)
	}
	return parseSHA256SUMS(string(data), assetName)
}

func (u *Updater) downloadToFile(ctx context.Context, url string, dst *os.File) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := u.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("asset download returned HTTP %d", resp.StatusCode)
	}

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, h), resp.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func selectReleaseAssets(assets []githubAsset, targetOS, targetArch string) (assetName, assetURL, checksumsURL string) {
	exactDash := fmt.Sprintf("realmkeep-%s-%s", targetOS, targetArch)
	exactUnder := fmt.Sprintf("realmkeep_%s_%s", targetOS, targetArch)

	var fallbackName, fallbackURL string
	for _, a := range assets {
		lower := strings.ToLower(a.Name)
		if lower == "sha256sums" || lower == "sha256sums.txt" || lower == "checksums.txt" {
			checksumsURL = a.BrowserDownloadURL
			continue
		}
		if strings.HasSuffix(lower, ".sha256") || strings.HasSuffix(lower, ".sig") || strings.HasSuffix(lower, ".asc") {
			continue
		}
		if lower == exactDash || lower == exactUnder || strings.HasPrefix(lower, exactDash+".") {
			assetName = a.Name
			assetURL = a.BrowserDownloadURL
			continue
		}
		if strings.Contains(lower, targetOS) && strings.Contains(lower, targetArch) && fallbackURL == "" {
			fallbackName = a.Name
			fallbackURL = a.BrowserDownloadURL
			continue
		}
		if lower == "realmkeep" && fallbackURL == "" {
			fallbackName = a.Name
			fallbackURL = a.BrowserDownloadURL
		}
	}
	if assetURL == "" && fallbackURL != "" {
		assetName = fallbackName
		assetURL = fallbackURL
	}
	return assetName, assetURL, checksumsURL
}

func parseSHA256SUMS(content, assetName string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == assetName || filepath.Base(name) == filepath.Base(assetName) {
			if len(sum) != 64 || !isLowerHex(sum) {
				return "", fmt.Errorf("invalid sha256 digest %q in SHA256SUMS for %s", fields[0], assetName)
			}
			return sum, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("checksum entry for %q not found in SHA256SUMS", assetName)
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".realmkeep-bak-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func isNewerVersion(current, latest string) bool {
	curTrim := strings.TrimSpace(strings.TrimPrefix(current, "v"))
	latTrim := strings.TrimSpace(strings.TrimPrefix(latest, "v"))
	if latTrim == "" || curTrim == latTrim {
		return false
	}

	curParts, curOK := parseSemver(curTrim)
	latParts, latOK := parseSemver(latTrim)
	if curOK && latOK {
		for i := 0; i < 3; i++ {
			if latParts[i] != curParts[i] {
				return latParts[i] > curParts[i]
			}
		}
		return false
	}
	return true
}

func parseSemver(s string) ([3]int, bool) {
	var parts [3]int
	coreVer, _, _ := strings.Cut(s, "-")
	segs := strings.Split(coreVer, ".")
	if len(segs) != 3 {
		return parts, false
	}
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(segs[i])
		if err != nil || n < 0 {
			return parts, false
		}
		parts[i] = n
	}
	return parts, true
}

var _ = errors.Is
