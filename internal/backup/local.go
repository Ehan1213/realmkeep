package backup

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/klauspost/compress/zstd"
)

// DefaultMinFreePercent is the default minimum free disk percentage required before creating a backup.
const DefaultMinFreePercent = 10.0

// DefaultMaxRestoreBytes is the default decompression byte cap (16 GiB) during archive restore.
const DefaultMaxRestoreBytes int64 = 16 << 30

// DefaultExcludeDirs are immutable runtime/SteamCMD directories and nested game backup folders
// excluded from local backups by default.
var DefaultExcludeDirs = []string{
	"steamapps/downloading",
	"steamapps/temp",
	"Pal/Binaries",
	"Engine",
	"linux64",
	"Pal/Saved/Backup",
}

// LocalDestination stores .tar.zst backups and tagged checkpoints on the local filesystem.
type LocalDestination struct {
	BaseDir         string
	MinFreePercent  float64
	DiskSpaceFunc   func(path string) (totalBytes, freeBytes uint64, err error)
	ChownFunc       func(path string, uid, gid int) error
	MaxRestoreBytes int64
	// ExcludePaths overrides DefaultExcludeDirs when non-nil (an explicit empty slice disables excludes).
	ExcludePaths []string
}

// Compile-time check that LocalDestination satisfies core.BackupDestination.
var _ core.BackupDestination = (*LocalDestination)(nil)

func (d *LocalDestination) Name() string {
	return "local"
}

func (d *LocalDestination) minFreePercent() float64 {
	if d.MinFreePercent <= 0 {
		return DefaultMinFreePercent
	}
	return d.MinFreePercent
}

func (d *LocalDestination) maxRestoreBytes() int64 {
	if d.MaxRestoreBytes <= 0 {
		return DefaultMaxRestoreBytes
	}
	return d.MaxRestoreBytes
}

func (d *LocalDestination) excludePaths() []string {
	if d.ExcludePaths != nil {
		return d.ExcludePaths
	}
	return DefaultExcludeDirs
}

// ExcludedPaths returns a copy of the relative directory paths excluded from backups.
func (d *LocalDestination) ExcludedPaths() []string {
	paths := d.excludePaths()
	out := make([]string, len(paths))
	copy(out, paths)
	return out
}

func (d *LocalDestination) diskSpace(path string) (uint64, uint64, error) {
	if d.DiskSpaceFunc != nil {
		return d.DiskSpaceFunc(path)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize, nil
}

func (d *LocalDestination) chown(path string, uid, gid int) error {
	if d.ChownFunc != nil {
		return d.ChownFunc(path, uid, gid)
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Chown(path, uid, gid)
}

func (d *LocalDestination) lchown(path string, uid, gid int) error {
	if d.ChownFunc != nil {
		return d.ChownFunc(path, uid, gid)
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(path, uid, gid)
}

// Save streams req.SourceDir into a compressed .tar.zst archive under BaseDir/<instanceID>/.
func (d *LocalDestination) Save(ctx context.Context, req core.BackupSaveRequest) (*core.BackupArtifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.BaseDir) == "" {
		return nil, fmt.Errorf("%w: backup BaseDir is required", core.ErrInvalidInput)
	}
	if err := validateInstanceID(req.InstanceID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.SourceDir) == "" {
		return nil, fmt.Errorf("%w: source directory is required", core.ErrInvalidInput)
	}

	srcInfo, err := os.Stat(req.SourceDir)
	if err != nil {
		return nil, fmt.Errorf("stat source dir: %w", err)
	}
	if !srcInfo.IsDir() {
		return nil, fmt.Errorf("%w: source path %q is not a directory", core.ErrInvalidInput, req.SourceDir)
	}

	excludes := d.excludePaths()
	estimatedBytes, err := estimateDirBytes(ctx, req.SourceDir, excludes)
	if err != nil {
		return nil, fmt.Errorf("estimate source size: %w", err)
	}

	destDir := filepath.Join(d.BaseDir, req.InstanceID)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("create backup directory: %w", err)
	}

	totalBytes, freeBytes, err := d.diskSpace(destDir)
	if err != nil {
		return nil, fmt.Errorf("check disk space: %w", err)
	}
	minPct := d.minFreePercent()
	if totalBytes == 0 {
		return nil, fmt.Errorf("%w: total disk capacity is zero", core.ErrInsufficientDisk)
	}
	freePct := (float64(freeBytes) / float64(totalBytes)) * 100.0
	if freePct < minPct {
		return nil, fmt.Errorf("%w: free disk %.2f%% is below required %.2f%%", core.ErrInsufficientDisk, freePct, minPct)
	}
	if estimatedBytes > 0 {
		if uint64(estimatedBytes) > math.MaxUint64/2 || freeBytes < 2*uint64(estimatedBytes) {
			return nil, fmt.Errorf("%w: free bytes %d is less than 2x estimated source bytes %d", core.ErrInsufficientDisk, freeBytes, estimatedBytes)
		}
	}

	now := time.Now().UTC()
	kindStr := sanitizeSegment(string(req.Kind))
	if kindStr == "" {
		kindStr = string(core.BackupKindManual)
	}
	fileName := fmt.Sprintf("%s_%s", now.Format("20060102T150405.000000000Z"), kindStr)
	if tagStr := sanitizeSegment(req.Tag); tagStr != "" {
		fileName += "_" + tagStr
	}
	finalPath := filepath.Join(destDir, fileName+".tar.zst")

	tmpFile, err := os.CreateTemp(destDir, ".tmp-*.tar.zst")
	if err != nil {
		return nil, fmt.Errorf("create temp archive: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTemp := true
	defer func() {
		if cleanupTemp {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	cw := &countingWriter{}
	mw := io.MultiWriter(tmpFile, hasher, cw)

	zw, err := zstd.NewWriter(mw)
	if err != nil {
		return nil, fmt.Errorf("init zstd writer: %w", err)
	}
	tw := tar.NewWriter(zw)

	if err := writeDirToTar(ctx, tw, req.SourceDir, excludes); err != nil {
		_ = tw.Close()
		_ = zw.Close()
		return nil, err
	}

	if err := tw.Close(); err != nil {
		_ = zw.Close()
		return nil, fmt.Errorf("close tar writer: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("close zstd writer: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return nil, fmt.Errorf("sync archive: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp archive: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, fmt.Errorf("finalize archive: %w", err)
	}
	cleanupTemp = false

	return &core.BackupArtifact{
		Path:      finalPath,
		SizeBytes: cw.n,
		SHA256:    hex.EncodeToString(hasher.Sum(nil)),
		CreatedAt: now,
	}, nil
}

// Restore extracts a .tar.zst archive into req.TargetDir after strict zip-slip,
// symlink-escape, device-node, and decompression-bomb checks.
func (d *LocalDestination) Restore(ctx context.Context, req core.BackupRestoreRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(req.ArchivePath) == "" {
		return fmt.Errorf("%w: archive path is required", core.ErrInvalidInput)
	}
	if strings.TrimSpace(req.TargetDir) == "" {
		return fmt.Errorf("%w: target directory is required", core.ErrInvalidInput)
	}

	uid := req.UID
	if uid <= 0 {
		uid = 1000
	}
	gid := req.GID
	if gid <= 0 {
		gid = 1000
	}

	cleanTarget, err := filepath.Abs(filepath.Clean(req.TargetDir))
	if err != nil {
		return fmt.Errorf("resolve target dir: %w", err)
	}

	maxBytes := d.maxRestoreBytes()

	// Pass 1: validate every tar entry and decompression cap before modifying TargetDir.
	if err := validateArchive(ctx, req.ArchivePath, cleanTarget, maxBytes); err != nil {
		return err
	}

	// Pass 2: extract validated entries into TargetDir and enforce ownership.
	if err := os.MkdirAll(cleanTarget, 0o755); err != nil {
		return fmt.Errorf("create target dir: %w", err)
	}
	if err := d.chown(cleanTarget, uid, gid); err != nil {
		return fmt.Errorf("chown target dir: %w", err)
	}

	f, err := os.Open(req.ArchivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	zr, err := zstd.NewReader(f)
	if err != nil {
		return fmt.Errorf("open zstd reader: %w", err)
	}
	defer zr.Close()

	lr := &bombLimitReader{r: zr, max: maxBytes}
	tr := tar.NewReader(lr)

	type dirModeEntry struct {
		path string
		mode fs.FileMode
	}
	var dirModes []dirModeEntry

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}

		cleaned, dstPath, err := validateTarHeader(cleanTarget, hdr)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if cleaned == "." {
				continue
			}
			if err := d.ensureParentDir(cleanTarget, filepath.Dir(dstPath), uid, gid); err != nil {
				return err
			}
			if err := d.ensureDir(dstPath, uid, gid); err != nil {
				return err
			}
			if mode := fs.FileMode(hdr.Mode) & 0o777; mode != 0 {
				dirModes = append(dirModes, dirModeEntry{path: dstPath, mode: mode})
			}

		case tar.TypeReg, tar.TypeRegA:
			if err := d.ensureParentDir(cleanTarget, filepath.Dir(dstPath), uid, gid); err != nil {
				return err
			}
			if err := rejectSymlinkTarget(dstPath); err != nil {
				return err
			}
			mode := fs.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return fmt.Errorf("create restored file %q: %w", dstPath, err)
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("write restored file %q: %w", dstPath, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close restored file %q: %w", dstPath, closeErr)
			}
			if err := os.Chmod(dstPath, mode); err != nil {
				return fmt.Errorf("chmod restored file %q: %w", dstPath, err)
			}
			if err := d.chown(dstPath, uid, gid); err != nil {
				return fmt.Errorf("chown restored file %q: %w", dstPath, err)
			}

		case tar.TypeSymlink:
			if err := d.ensureParentDir(cleanTarget, filepath.Dir(dstPath), uid, gid); err != nil {
				return err
			}
			_ = os.Remove(dstPath)
			if err := os.Symlink(filepath.FromSlash(hdr.Linkname), dstPath); err != nil {
				return fmt.Errorf("create symlink %q: %w", dstPath, err)
			}
			if err := d.lchown(dstPath, uid, gid); err != nil {
				return fmt.Errorf("chown symlink %q: %w", dstPath, err)
			}

		case tar.TypeLink:
			if err := d.ensureParentDir(cleanTarget, filepath.Dir(dstPath), uid, gid); err != nil {
				return err
			}
			linkTarget := filepath.Clean(filepath.Join(cleanTarget, filepath.FromSlash(hdr.Linkname)))
			if err := rejectSymlinkTarget(linkTarget); err != nil {
				return err
			}
			_ = os.Remove(dstPath)
			if err := os.Link(linkTarget, dstPath); err != nil {
				return fmt.Errorf("create hardlink %q: %w", dstPath, err)
			}
			if err := d.chown(dstPath, uid, gid); err != nil {
				return fmt.Errorf("chown hardlink %q: %w", dstPath, err)
			}
		}
	}

	// Apply directory permissions deepest-first after all files are extracted.
	for i := len(dirModes) - 1; i >= 0; i-- {
		if err := os.Chmod(dirModes[i].path, dirModes[i].mode); err != nil {
			return fmt.Errorf("chmod restored dir %q: %w", dirModes[i].path, err)
		}
	}

	return nil
}

// List returns stored backup artifacts for instanceID (or all instances if empty), newest first.
func (d *LocalDestination) List(ctx context.Context, _ string, instanceID string) ([]core.BackupArtifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.BaseDir) == "" {
		return nil, fmt.Errorf("%w: backup BaseDir is required", core.ErrInvalidInput)
	}

	scanDir := d.BaseDir
	if instanceID != "" {
		if err := validateInstanceID(instanceID); err != nil {
			return nil, err
		}
		scanDir = filepath.Join(d.BaseDir, instanceID)
	}

	if _, err := os.Stat(scanDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	var artifacts []core.BackupArtifact
	err := filepath.WalkDir(scanDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".tmp-") || !strings.HasSuffix(name, ".tar.zst") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return err
		}
		artifacts = append(artifacts, core.BackupArtifact{
			Path:      path,
			SizeBytes: info.Size(),
			SHA256:    sum,
			CreatedAt: info.ModTime().UTC(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(artifacts, func(i, j int) bool {
		if !artifacts[i].CreatedAt.Equal(artifacts[j].CreatedAt) {
			return artifacts[i].CreatedAt.After(artifacts[j].CreatedAt)
		}
		return artifacts[i].Path > artifacts[j].Path
	})
	return artifacts, nil
}

// Delete removes an archive inside BaseDir.
func (d *LocalDestination) Delete(ctx context.Context, archivePath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := d.resolveArchiveInBase(archivePath)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %v", core.ErrNotFound, err)
		}
		return err
	}
	return nil
}

// Open opens an archive inside BaseDir for streaming/download.
func (d *LocalDestination) Open(ctx context.Context, archivePath string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := d.resolveArchiveInBase(archivePath)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %v", core.ErrNotFound, err)
		}
		return nil, err
	}
	return f, nil
}

// PruneRetention deletes the oldest non-pinned backups exceeding keepLast from both
// LocalDestination and the metadata Store, returning the deleted backup IDs.
func (d *LocalDestination) PruneRetention(ctx context.Context, st core.Store, instanceID string, keepLast int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("%w: store is required", core.ErrInvalidInput)
	}
	if err := validateInstanceID(instanceID); err != nil {
		return nil, err
	}
	if keepLast < 0 {
		return nil, fmt.Errorf("%w: keepLast must be >= 0", core.ErrInvalidInput)
	}

	backups, err := st.ListBackups(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	nonPinned := make([]core.Backup, 0, len(backups))
	for _, b := range backups {
		if isPinnedBackup(b) {
			continue
		}
		nonPinned = append(nonPinned, b)
	}

	sort.SliceStable(nonPinned, func(i, j int) bool {
		if !nonPinned[i].CreatedAt.Equal(nonPinned[j].CreatedAt) {
			return nonPinned[i].CreatedAt.After(nonPinned[j].CreatedAt)
		}
		return nonPinned[i].ID > nonPinned[j].ID
	})

	if len(nonPinned) <= keepLast {
		return nil, nil
	}

	var deleted []string
	for _, b := range nonPinned[keepLast:] {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		if b.ArchivePath != "" {
			if err := d.Delete(ctx, b.ArchivePath); err != nil && !errors.Is(err, core.ErrNotFound) {
				return deleted, err
			}
		}
		if err := st.DeleteBackup(ctx, b.ID); err != nil {
			return deleted, err
		}
		deleted = append(deleted, b.ID)
	}

	return deleted, nil
}

func isPinnedBackup(b core.Backup) bool {
	tag := strings.ToLower(strings.TrimSpace(b.Tag))
	return tag == "pinned" || strings.HasPrefix(tag, "pinned-") || strings.HasPrefix(tag, "pinned:")
}

func (d *LocalDestination) resolveArchiveInBase(archivePath string) (string, error) {
	if strings.TrimSpace(d.BaseDir) == "" {
		return "", fmt.Errorf("%w: backup BaseDir is required", core.ErrInvalidInput)
	}
	if strings.TrimSpace(archivePath) == "" {
		return "", fmt.Errorf("%w: archive path is required", core.ErrInvalidInput)
	}
	absBase, err := filepath.Abs(filepath.Clean(d.BaseDir))
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(filepath.Clean(archivePath))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: archive path %q escapes BaseDir", core.ErrInvalidInput, archivePath)
	}
	return absTarget, nil
}

func (d *LocalDestination) ensureParentDir(root, dir string, uid, gid int) error {
	if dir == root {
		return nil
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: parent directory %q escapes target", core.ErrInvalidInput, dir)
	}
	if rel == "." {
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := root
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := d.ensureDir(cur, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

func (d *LocalDestination) ensureDir(dir string, uid, gid int) error {
	info, err := os.Lstat(dir)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing to traverse symlink directory %q", core.ErrInvalidInput, dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: path %q exists and is not a directory", core.ErrInvalidInput, dir)
		}
		return d.chown(dir, uid, gid)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return fmt.Errorf("create dir %q: %w", dir, err)
	}
	return d.chown(dir, uid, gid)
}

func rejectSymlinkTarget(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing to write through symlink %q", core.ErrInvalidInput, path)
	}
	return nil
}

func validateArchive(ctx context.Context, archivePath, cleanTarget string, maxBytes int64) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	zr, err := zstd.NewReader(f)
	if err != nil {
		return fmt.Errorf("open zstd reader: %w", err)
	}
	defer zr.Close()

	lr := &bombLimitReader{r: zr, max: maxBytes}
	tr := tar.NewReader(lr)

	var totalContentBytes int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		if _, _, err := validateTarHeader(cleanTarget, hdr); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			if hdr.Size < 0 {
				return fmt.Errorf("%w: negative tar entry size for %q", core.ErrInvalidInput, hdr.Name)
			}
			if hdr.Size > maxBytes-totalContentBytes {
				return fmt.Errorf("%w: archive exceeds max restore size (%d bytes)", core.ErrInvalidInput, maxBytes)
			}
			totalContentBytes += hdr.Size
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return fmt.Errorf("validate tar payload %q: %w", hdr.Name, err)
			}
		}
	}
	return nil
}

func validateTarHeader(cleanTarget string, hdr *tar.Header) (string, string, error) {
	if hdr == nil || hdr.Name == "" {
		return "", "", fmt.Errorf("%w: empty tar entry name", core.ErrInvalidInput)
	}
	if strings.ContainsRune(hdr.Name, '\x00') {
		return "", "", fmt.Errorf("%w: invalid NUL byte in tar entry name", core.ErrInvalidInput)
	}
	if strings.HasPrefix(hdr.Name, "/") || strings.HasPrefix(hdr.Name, "\\") || filepath.IsAbs(hdr.Name) {
		return "", "", fmt.Errorf("%w: absolute path %q rejected", core.ErrInvalidInput, hdr.Name)
	}
	if hasDotDotSegment(hdr.Name) {
		return "", "", fmt.Errorf("%w: path traversal %q rejected", core.ErrInvalidInput, hdr.Name)
	}

	cleaned := filepath.Clean(filepath.FromSlash(hdr.Name))
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || filepath.IsAbs(cleaned) {
		return "", "", fmt.Errorf("%w: path traversal %q rejected", core.ErrInvalidInput, hdr.Name)
	}
	if cleaned == "." && hdr.Typeflag != tar.TypeDir {
		return "", "", fmt.Errorf("%w: non-directory root entry %q rejected", core.ErrInvalidInput, hdr.Name)
	}

	dstPath := filepath.Join(cleanTarget, cleaned)
	rel, err := filepath.Rel(cleanTarget, dstPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: entry %q escapes target directory", core.ErrInvalidInput, hdr.Name)
	}

	switch hdr.Typeflag {
	case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		return cleaned, dstPath, nil
	case tar.TypeSymlink:
		if hdr.Linkname == "" || strings.ContainsRune(hdr.Linkname, '\x00') {
			return "", "", fmt.Errorf("%w: invalid symlink target for %q", core.ErrInvalidInput, hdr.Name)
		}
		if strings.HasPrefix(hdr.Linkname, "/") || strings.HasPrefix(hdr.Linkname, "\\") || filepath.IsAbs(hdr.Linkname) {
			return "", "", fmt.Errorf("%w: absolute symlink target %q rejected", core.ErrInvalidInput, hdr.Linkname)
		}
		resolved := filepath.Clean(filepath.Join(filepath.Dir(dstPath), filepath.FromSlash(hdr.Linkname)))
		relLink, err := filepath.Rel(cleanTarget, resolved)
		if err != nil || relLink == ".." || strings.HasPrefix(relLink, ".."+string(filepath.Separator)) {
			return "", "", fmt.Errorf("%w: symlink %q -> %q escapes target directory", core.ErrInvalidInput, hdr.Name, hdr.Linkname)
		}
		return cleaned, dstPath, nil
	case tar.TypeLink:
		if hdr.Linkname == "" || strings.ContainsRune(hdr.Linkname, '\x00') {
			return "", "", fmt.Errorf("%w: invalid hardlink target for %q", core.ErrInvalidInput, hdr.Name)
		}
		if strings.HasPrefix(hdr.Linkname, "/") || strings.HasPrefix(hdr.Linkname, "\\") || filepath.IsAbs(hdr.Linkname) {
			return "", "", fmt.Errorf("%w: absolute hardlink target %q rejected", core.ErrInvalidInput, hdr.Linkname)
		}
		if hasDotDotSegment(hdr.Linkname) {
			return "", "", fmt.Errorf("%w: hardlink path traversal %q rejected", core.ErrInvalidInput, hdr.Linkname)
		}
		resolved := filepath.Clean(filepath.Join(cleanTarget, filepath.FromSlash(hdr.Linkname)))
		relLink, err := filepath.Rel(cleanTarget, resolved)
		if err != nil || relLink == "." || relLink == ".." || strings.HasPrefix(relLink, ".."+string(filepath.Separator)) {
			return "", "", fmt.Errorf("%w: hardlink %q -> %q escapes target directory", core.ErrInvalidInput, hdr.Name, hdr.Linkname)
		}
		return cleaned, dstPath, nil
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		return "", "", fmt.Errorf("%w: special device/fifo entry %q rejected", core.ErrInvalidInput, hdr.Name)
	default:
		return "", "", fmt.Errorf("%w: unsupported tar entry type %q for %q", core.ErrInvalidInput, hdr.Typeflag, hdr.Name)
	}
}

func hasDotDotSegment(p string) bool {
	parts := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for _, part := range parts {
		if part == ".." {
			return true
		}
	}
	return false
}

func validateInstanceID(instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return fmt.Errorf("%w: instanceID is required", core.ErrInvalidInput)
	}
	if instanceID == "." || instanceID == ".." || strings.ContainsAny(instanceID, "/\\\x00") {
		return fmt.Errorf("%w: invalid instanceID %q", core.ErrInvalidInput, instanceID)
	}
	return nil
}

func sanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
			lastDash = false
		case r == '.':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-.")
	if len(out) > 64 {
		out = strings.Trim(out[:64], "-.")
	}
	return out
}

func isExcludedRelPath(relSlash string, excludes []string) bool {
	if len(excludes) == 0 {
		return false
	}
	norm := strings.Trim(relSlash, "/")
	if norm == "" || norm == "." {
		return false
	}
	for _, raw := range excludes {
		ex := strings.Trim(filepath.ToSlash(filepath.Clean(raw)), "/")
		if ex == "" || ex == "." {
			continue
		}
		if norm == ex || strings.HasPrefix(norm, ex+"/") {
			return true
		}
	}
	return false
}

func estimateDirBytes(ctx context.Context, root string, excludes []string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel != "." && isExcludedRelPath(filepath.ToSlash(rel), excludes) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func writeDirToTar(ctx context.Context, tw *tar.Writer, sourceDir string, excludes []string) error {
	cleanSource, err := filepath.Abs(filepath.Clean(sourceDir))
	if err != nil {
		return err
	}
	return filepath.WalkDir(cleanSource, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(cleanSource, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if isExcludedRelPath(relSlash, excludes) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		mode := info.Mode()
		if !info.IsDir() && !mode.IsRegular() && mode&os.ModeSymlink == 0 {
			return nil
		}

		if mode&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			// Skip absolute symlinks and symlinks that escape sourceDir so Restore()
			// will never reject a backup produced by Save().
			if strings.HasPrefix(linkTarget, "/") || strings.HasPrefix(linkTarget, "\\") || filepath.IsAbs(linkTarget) {
				return nil
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(path), filepath.FromSlash(linkTarget)))
			if relLink, relErr := filepath.Rel(cleanSource, resolved); relErr != nil || relLink == ".." || strings.HasPrefix(relLink, ".."+string(filepath.Separator)) {
				return nil
			}
			hdr, err := tar.FileInfoHeader(info, linkTarget)
			if err != nil {
				return err
			}
			hdr.Name = relSlash
			hdr.Format = tar.FormatPAX
			return tw.WriteHeader(hdr)
		}

		if info.IsDir() {
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = relSlash
			if !strings.HasSuffix(hdr.Name, "/") {
				hdr.Name += "/"
			}
			hdr.Format = tar.FormatPAX
			return tw.WriteHeader(hdr)
		}

		// Regular file: open and re-stat before writing tar header so vanished or
		// concurrently growing/shrinking live files never corrupt or abort the archive.
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !fi.Mode().IsRegular() {
			_ = f.Close()
			return nil
		}

		size := fi.Size()
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			_ = f.Close()
			return err
		}
		hdr.Name = relSlash
		hdr.Size = size
		hdr.Format = tar.FormatPAX

		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			return err
		}

		written, copyErr := io.Copy(tw, io.LimitReader(f, size))
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if written < size {
			if _, padErr := io.CopyN(tw, zeroReader{}, size-written); padErr != nil {
				return padErr
			}
		}
		if closeErr != nil {
			return closeErr
		}
		return nil
	})
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type countingWriter struct {
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

type bombLimitReader struct {
	r    io.Reader
	max  int64
	read int64
}

func (b *bombLimitReader) Read(p []byte) (int, error) {
	if b.read > b.max {
		return 0, fmt.Errorf("%w: decompressed stream exceeds max restore size (%d bytes)", core.ErrInvalidInput, b.max)
	}
	remaining := b.max - b.read
	if int64(len(p)) > remaining+1 {
		p = p[:remaining+1]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	if b.read > b.max {
		return n, fmt.Errorf("%w: decompressed stream exceeds max restore size (%d bytes)", core.ErrInvalidInput, b.max)
	}
	return n, err
}
