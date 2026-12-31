package mcp

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const (
	// DefaultSkillsRepo is the GitHub repository hosting release skill packs.
	DefaultSkillsRepo = "Ehan1213/realmkeep"
	// SkillsArchiveName is the release asset filename for the companion skills bundle.
	SkillsArchiveName = "realmkeep-skills.tar.gz"
	// ChecksumsAssetName is the release asset filename containing SHA-256 checksums.
	ChecksumsAssetName = "SHA256SUMS"

	skillsVersionFile    = ".realmkeep-skills-version"
	maxSkillsArchiveSize = 16 << 20 // 16 MiB compressed download cap
	maxSkillsExtractSize = 64 << 20 // 64 MiB decompressed cap
	maxSkillsFileCount   = 1000

	defaultSkillsRetries    = 3
	defaultSkillsBackoff    = 2 * time.Second
	defaultHealthPollEvery  = 500 * time.Millisecond
	defaultHealthWaitWindow = 60 * time.Second
)

// SkillsInfo describes the on-disk installation state of the companion skills bundle.
type SkillsInfo struct {
	Installed bool     `json:"installed"`
	Version   string   `json:"version,omitempty"`
	Path      string   `json:"path"`
	Files     []string `json:"files,omitempty"`
}

// DefaultSkillsURL returns the GitHub release download URL for realmkeep-skills.tar.gz.
func DefaultSkillsURL(version string) string {
	return releaseAssetURL(DefaultSkillsRepo, version, SkillsArchiveName)
}

// DefaultChecksumsURL returns the GitHub release download URL for SHA256SUMS.
func DefaultChecksumsURL(version string) string {
	return releaseAssetURL(DefaultSkillsRepo, version, ChecksumsAssetName)
}

func releaseAssetURL(repo, version, asset string) string {
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if repo == "" {
		repo = DefaultSkillsRepo
	}
	v := strings.TrimSpace(version)
	if v == "" || strings.EqualFold(v, "dev") || strings.EqualFold(v, "latest") {
		return fmt.Sprintf("https://github.com/%s/releases/latest/download/%s", repo, asset)
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	return fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, v, asset)
}

// SkillsManager manages on-demand downloading, SHA-256 verification, and safe extraction
// of the companion realmkeep-skills.tar.gz bundle into DestDir.
type SkillsManager struct {
	DestDir         string
	Version         string
	ArchiveURL      string
	ChecksumsURL    string
	ExpectedSHA256  string
	HTTPClient      *http.Client
	MaxRetries      int
	InitialBackoff  time.Duration
	HealthPollEvery time.Duration
	HealthTimeout   time.Duration
}

// NewSkillsManager constructs a SkillsManager targeting destDir for the given release version.
func NewSkillsManager(destDir, version string) *SkillsManager {
	return &SkillsManager{
		DestDir:         destDir,
		Version:         strings.TrimSpace(version),
		MaxRetries:      defaultSkillsRetries,
		InitialBackoff:  defaultSkillsBackoff,
		HealthPollEvery: defaultHealthPollEvery,
		HealthTimeout:   defaultHealthWaitWindow,
	}
}

func (m *SkillsManager) httpClient() *http.Client {
	if m != nil && m.HTTPClient != nil {
		return m.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (m *SkillsManager) archiveURL() string {
	if m != nil && strings.TrimSpace(m.ArchiveURL) != "" {
		return strings.TrimSpace(m.ArchiveURL)
	}
	v := ""
	if m != nil {
		v = m.Version
	}
	return DefaultSkillsURL(v)
}

func (m *SkillsManager) checksumsURL() string {
	if m != nil && strings.TrimSpace(m.ChecksumsURL) != "" {
		return strings.TrimSpace(m.ChecksumsURL)
	}
	if m != nil && strings.TrimSpace(m.ArchiveURL) != "" {
		// If a custom ArchiveURL is provided without ChecksumsURL or ExpectedSHA256,
		// derive sibling SHA256SUMS URL next to the archive.
		if u, err := url.Parse(strings.TrimSpace(m.ArchiveURL)); err == nil {
			u.Path = path.Join(path.Dir(u.Path), ChecksumsAssetName)
			return u.String()
		}
	}
	v := ""
	if m != nil {
		v = m.Version
	}
	return DefaultChecksumsURL(v)
}

// Status inspects the manager's DestDir and returns its current SkillsInfo.
func (m *SkillsManager) Status() SkillsInfo {
	if m == nil {
		return SkillsInfo{}
	}
	return SkillsStatus(m.DestDir)
}

// Install downloads, SHA-256 verifies, and safely extracts the skills bundle into m.DestDir.
func (m *SkillsManager) Install(ctx context.Context) (*SkillsInfo, error) {
	if m == nil || strings.TrimSpace(m.DestDir) == "" {
		return nil, fmt.Errorf("%w: skills destination directory is required", core.ErrInvalidInput)
	}
	return InstallSkillsWithClient(
		ctx,
		m.httpClient(),
		m.archiveURL(),
		m.checksumsURL(),
		m.ExpectedSHA256,
		m.DestDir,
		m.Version,
	)
}

// InstallSkills downloads archiveURL, verifies expectedSHA256 (or a sibling SHA256SUMS
// file when expectedSHA256 is empty), and safely extracts it into destDir.
func InstallSkills(ctx context.Context, archiveURL, expectedSHA256, destDir string) (*SkillsInfo, error) {
	var checksumsURL string
	if strings.TrimSpace(expectedSHA256) == "" && strings.TrimSpace(archiveURL) != "" {
		if u, err := url.Parse(strings.TrimSpace(archiveURL)); err == nil {
			u.Path = path.Join(path.Dir(u.Path), ChecksumsAssetName)
			checksumsURL = u.String()
		}
	}
	return InstallSkillsWithClient(ctx, &http.Client{Timeout: 30 * time.Second}, archiveURL, checksumsURL, expectedSHA256, destDir, "")
}

// InstallSkillsWithClient downloads, SHA-256 verifies, and safely extracts a skills archive.
func InstallSkillsWithClient(
	ctx context.Context,
	client *http.Client,
	archiveURL string,
	checksumsURL string,
	expectedSHA256 string,
	destDir string,
	version string,
) (*SkillsInfo, error) {
	archiveURL = strings.TrimSpace(archiveURL)
	destDir = strings.TrimSpace(destDir)
	if archiveURL == "" || destDir == "" {
		return nil, fmt.Errorf("%w: archive URL and destination directory are required", core.ErrInvalidInput)
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	expected := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if expected == "" {
		if strings.TrimSpace(checksumsURL) == "" {
			return nil, fmt.Errorf("%w: expected SHA-256 or checksums URL is required", core.ErrInvalidInput)
		}
		checksumBytes, err := downloadBytes(ctx, client, checksumsURL, 1<<20)
		if err != nil {
			return nil, fmt.Errorf("download checksums: %w", err)
		}
		assetName := SkillsArchiveName
		if u, err := url.Parse(archiveURL); err == nil {
			if base := path.Base(u.Path); base != "" && base != "." && base != "/" {
				assetName = base
			}
		}
		found, err := lookupSHA256Sum(checksumBytes, assetName)
		if err != nil {
			return nil, err
		}
		expected = found
	}

	if len(expected) != sha256.Size*2 {
		return nil, fmt.Errorf("%w: invalid expected SHA-256 hex length", core.ErrInvalidInput)
	}

	archiveBytes, err := downloadBytes(ctx, client, archiveURL, maxSkillsArchiveSize)
	if err != nil {
		return nil, fmt.Errorf("download skills archive: %w", err)
	}

	sum := sha256.Sum256(archiveBytes)
	actual := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return nil, fmt.Errorf("skills archive SHA-256 mismatch: got %s, want %s", actual, expected)
	}

	parentDir := filepath.Dir(filepath.Clean(destDir))
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return nil, fmt.Errorf("create skills parent dir: %w", err)
	}

	stagingDir, err := os.MkdirTemp(parentDir, ".skills-staging-*")
	if err != nil {
		return nil, fmt.Errorf("create skills staging dir: %w", err)
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	files, err := ExtractSkillsTarGz(bytes.NewReader(archiveBytes), stagingDir)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("skills archive contained no files")
	}

	ver := strings.TrimSpace(version)
	if ver == "" {
		ver = "installed"
	}
	if err := os.WriteFile(filepath.Join(stagingDir, skillsVersionFile), []byte(ver+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("write skills version marker: %w", err)
	}

	if err := swapDirectory(stagingDir, destDir); err != nil {
		return nil, fmt.Errorf("activate skills dir: %w", err)
	}
	cleanupStaging = false

	info := SkillsStatus(destDir)
	return &info, nil
}

// SkillsStatus inspects destDir and reports whether the skills bundle is installed,
// its recorded version, and the relative list of installed files.
func SkillsStatus(destDir string) SkillsInfo {
	clean := filepath.Clean(strings.TrimSpace(destDir))
	if clean == "" || clean == "." {
		return SkillsInfo{}
	}
	info := SkillsInfo{Path: clean}

	st, err := os.Stat(clean)
	if err != nil || !st.IsDir() {
		return info
	}

	if verBytes, err := os.ReadFile(filepath.Join(clean, skillsVersionFile)); err == nil {
		info.Version = strings.TrimSpace(string(verBytes))
	}

	var files []string
	_ = filepath.WalkDir(clean, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(clean, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == skillsVersionFile {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	sort.Strings(files)
	info.Files = files
	info.Installed = len(files) > 0
	return info
}

// ExtractSkillsTarGz safely extracts a gzip-compressed tar archive into destDir,
// rejecting path traversal, absolute paths, symlinks, hardlinks, special device nodes,
// and oversized archives.
func ExtractSkillsTarGz(r io.Reader, destDir string) ([]string, error) {
	if r == nil || strings.TrimSpace(destDir) == "" {
		return nil, fmt.Errorf("%w: reader and destDir are required", core.ErrInvalidInput)
	}

	absDest, err := filepath.Abs(filepath.Clean(destDir))
	if err != nil {
		return nil, fmt.Errorf("resolve dest dir: %w", err)
	}
	if err := os.MkdirAll(absDest, 0o755); err != nil {
		return nil, fmt.Errorf("create dest dir: %w", err)
	}

	gzr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("open gzip stream: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	var extracted []string
	var totalBytes int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar header: %w", err)
		}

		// Skip PAX/GNU metadata headers handled by archive/tar.
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}

		// Explicitly forbid symlinks, hardlinks, and device/FIFO nodes.
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		default:
			return nil, fmt.Errorf("unsafe tar entry %q: unsupported entry type %q", hdr.Name, string(hdr.Typeflag))
		}

		cleanRel, err := sanitizeTarEntryPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		if cleanRel == "." {
			continue
		}

		targetPath := filepath.Join(absDest, filepath.FromSlash(cleanRel))
		relCheck, err := filepath.Rel(absDest, targetPath)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
			return nil, fmt.Errorf("unsafe tar entry %q escapes destination", hdr.Name)
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return nil, fmt.Errorf("create dir %q: %w", cleanRel, err)
			}
			continue
		}

		if len(extracted) >= maxSkillsFileCount {
			return nil, fmt.Errorf("skills archive exceeds maximum file count (%d)", maxSkillsFileCount)
		}
		if hdr.Size < 0 || totalBytes+hdr.Size > maxSkillsExtractSize {
			return nil, fmt.Errorf("skills archive exceeds maximum decompressed size (%d bytes)", maxSkillsExtractSize)
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return nil, fmt.Errorf("create parent dir for %q: %w", cleanRel, err)
		}

		out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, fmt.Errorf("create file %q: %w", cleanRel, err)
		}
		remaining := maxSkillsExtractSize - totalBytes
		n, copyErr := io.Copy(out, io.LimitReader(tr, remaining+1))
		closeErr := out.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("extract file %q: %w", cleanRel, copyErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close file %q: %w", cleanRel, closeErr)
		}
		totalBytes += n
		if totalBytes > maxSkillsExtractSize {
			return nil, fmt.Errorf("skills archive exceeds maximum decompressed size (%d bytes)", maxSkillsExtractSize)
		}
		extracted = append(extracted, cleanRel)
	}

	sort.Strings(extracted)
	return extracted, nil
}

// ReconcileSkillsAfterHealthz waits for healthzURL to return HTTP 200 OK and then
// downloads, verifies, and extracts the companion skills bundle if (and only if)
// mcp.skills_requested == "true" and the skills pack is not already installed.
func ReconcileSkillsAfterHealthz(
	ctx context.Context,
	svc *core.Service,
	mgr *SkillsManager,
	healthzURL string,
	logger *slog.Logger,
) error {
	if svc == nil || mgr == nil {
		return nil
	}

	requested := getSettingVal(ctx, svc, SettingSkillsRequested)
	if !strings.EqualFold(strings.TrimSpace(requested), "true") {
		return nil
	}

	installedFlag := strings.EqualFold(strings.TrimSpace(getSettingVal(ctx, svc, SettingSkillsInstalled)), "true")
	if installedFlag && mgr.Status().Installed {
		return nil
	}

	if err := waitForHealthz(ctx, mgr, healthzURL); err != nil {
		recordSkillsFailure(ctx, svc, logger, fmt.Sprintf("wait for healthz failed: %v", err))
		return err
	}

	retries := mgr.MaxRetries
	if retries <= 0 {
		retries = defaultSkillsRetries
	}
	backoff := mgr.InitialBackoff
	if backoff <= 0 {
		backoff = defaultSkillsBackoff
	}

	var lastErr error
	var info *SkillsInfo
	for attempt := 1; attempt <= retries; attempt++ {
		info, lastErr = mgr.Install(ctx)
		if lastErr == nil {
			break
		}
		if logger != nil {
			logger.Warn("skills install attempt failed", "attempt", attempt, "max_retries", retries, "err", lastErr)
		}
		if attempt < retries {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				recordSkillsFailure(ctx, svc, logger, ctx.Err().Error())
				return ctx.Err()
			case <-timer.C:
			}
			backoff *= 2
		}
	}

	if lastErr != nil {
		recordSkillsFailure(ctx, svc, logger, lastErr.Error())
		return lastErr
	}

	_ = svc.SetSetting(ctx, core.Actor{Type: core.ActorSystem, ID: "skills-reconciler"}, core.Setting{
		Key:   SettingSkillsInstalled,
		Value: "true",
	})
	if info != nil && info.Version != "" {
		_ = svc.SetSetting(ctx, core.Actor{Type: core.ActorSystem, ID: "skills-reconciler"}, core.Setting{
			Key:   SettingSkillsVersion,
			Value: info.Version,
		})
	}
	fileCount := 0
	if info != nil {
		fileCount = len(info.Files)
	}
	msg := fmt.Sprintf("installed companion skills bundle (%d files) into %s", fileCount, mgr.DestDir)
	_ = svc.RecordAudit(ctx, core.Actor{Type: core.ActorSystem, ID: "skills-reconciler"}, "", "", "mcp.skills.install", "skills", mgr.DestDir, "ok", msg, map[string]any{
		"files": fileCount,
	})
	svc.RecordTrace(core.TraceEvent{
		Timestamp: time.Now().UTC(),
		Source:    "mcp",
		Event:     "skills.install",
		Level:     core.TraceLevelInfo,
		ActorID:   "skills-reconciler",
		Status:    "ok",
		Message:   msg,
	})
	if logger != nil {
		logger.Info("installed companion skills bundle", "path", mgr.DestDir, "files", fileCount)
	}
	return nil
}

func waitForHealthz(ctx context.Context, mgr *SkillsManager, healthzURL string) error {
	healthzURL = strings.TrimSpace(healthzURL)
	if healthzURL == "" {
		return nil
	}
	pollEvery := mgr.HealthPollEvery
	if pollEvery <= 0 {
		pollEvery = defaultHealthPollEvery
	}
	timeout := mgr.HealthTimeout
	if timeout <= 0 {
		timeout = defaultHealthWaitWindow
	}

	client := mgr.httpClient()
	deadline := time.Now().Add(timeout)

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthzURL, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}

		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("healthz %s not ready after %s: %w", healthzURL, timeout, err)
			}
			return fmt.Errorf("healthz %s did not return 200 OK within %s", healthzURL, timeout)
		}

		timer := time.NewTimer(pollEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func recordSkillsFailure(ctx context.Context, svc *core.Service, logger *slog.Logger, errMsg string) {
	redacted := RedactLogLine(errMsg)
	_ = svc.RecordAudit(ctx, core.Actor{Type: core.ActorSystem, ID: "skills-reconciler"}, "", "", "mcp.skills.install", "skills", "skills", "error", redacted, nil)
	svc.RecordTrace(core.TraceEvent{
		Timestamp: time.Now().UTC(),
		Source:    "mcp",
		Event:     "skills.install",
		Level:     core.TraceLevelError,
		ActorID:   "skills-reconciler",
		Status:    "error",
		Message:   "failed to install companion skills bundle",
		Error:     redacted,
	})
	if logger != nil {
		logger.Warn("failed to install companion skills bundle", "err", redacted)
	}
}

func getSettingVal(ctx context.Context, svc *core.Service, key string) string {
	st, err := svc.GetSetting(ctx, key)
	if err != nil || st == nil {
		return ""
	}
	return st.Value
}

func downloadBytes(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response from %s exceeds %d byte limit", rawURL, maxBytes)
	}
	return data, nil
}

func lookupSHA256Sum(checksums []byte, filename string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(checksums))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		name = strings.TrimPrefix(name, "./")
		if name == filename || path.Base(name) == filename {
			if len(hash) != sha256.Size*2 {
				return "", fmt.Errorf("invalid sha256 hash format for %s", filename)
			}
			return hash, nil
		}
	}
	return "", fmt.Errorf("checksum for %q not found in SHA256SUMS", filename)
}

func sanitizeTarEntryPath(name string) (string, error) {
	if strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("unsafe tar entry %q: NUL byte", name)
	}
	if strings.Contains(name, "\\") {
		return "", fmt.Errorf("unsafe tar entry %q: backslash not allowed", name)
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("unsafe tar entry %q: absolute path not allowed", name)
	}
	cleaned := path.Clean(name)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("unsafe tar entry %q: path traversal not allowed", name)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return "", fmt.Errorf("unsafe tar entry %q: path traversal not allowed", name)
		}
	}
	return cleaned, nil
}

func swapDirectory(stagingDir, destDir string) error {
	cleanDest := filepath.Clean(destDir)
	backupDir := cleanDest + ".prev"
	_ = os.RemoveAll(backupDir)

	hadExisting := false
	if _, err := os.Stat(cleanDest); err == nil {
		if err := os.Rename(cleanDest, backupDir); err != nil {
			return err
		}
		hadExisting = true
	}

	if err := os.Rename(stagingDir, cleanDest); err != nil {
		if hadExisting {
			_ = os.Rename(backupDir, cleanDest)
		}
		return err
	}
	if hadExisting {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}
