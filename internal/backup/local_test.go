package backup_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/klauspost/compress/zstd"
)

type chownCall struct {
	path string
	uid  int
	gid  int
}

func writeMaliciousTarZst(t *testing.T, archivePath string, writeEntries func(tw *tar.Writer) error) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		t.Fatalf("mkdir archive parent: %v", err)
	}
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create malicious archive: %v", err)
	}
	defer f.Close()

	zw, err := zstd.NewWriter(f)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	tw := tar.NewWriter(zw)
	if err := writeEntries(tw); err != nil {
		t.Fatalf("write tar entries: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zw.Close: %v", err)
	}
}

func TestSaveOpenListRestoreRoundTripAndChown(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "source")
	backupDir := filepath.Join(tmp, "backups")
	restoreDir := filepath.Join(tmp, "restored")

	if err := os.MkdirAll(filepath.Join(srcDir, "world", "region"), 0o755); err != nil {
		t.Fatalf("mkdir source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "server.properties"), []byte("motd=RealmKeep\nmax-players=20\n"), 0o644); err != nil {
		t.Fatalf("write server.properties: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "world", "level.dat"), []byte("NBT-LEVEL-DATA"), 0o640); err != nil {
		t.Fatalf("write level.dat: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "world", "region", "r.0.0.mca"), []byte{}, 0o644); err != nil {
		t.Fatalf("write empty mca: %v", err)
	}
	if err := os.Symlink("level.dat", filepath.Join(srcDir, "world", "level.link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	var chownCalls []chownCall
	dest := &backup.LocalDestination{
		BaseDir: backupDir,
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			return 100 << 30, 50 << 30, nil // 50% free
		},
		ChownFunc: func(path string, uid, gid int) error {
			chownCalls = append(chownCalls, chownCall{path: path, uid: uid, gid: gid})
			return nil
		},
	}

	artifact, err := dest.Save(ctx, core.BackupSaveRequest{
		HostID:     "host-1",
		InstanceID: "inst-mc-1",
		Kind:       core.BackupKindPreUpdate,
		Tag:        "pre update/v1.21!",
		SourceDir:  srcDir,
	})
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	if !strings.HasSuffix(artifact.Path, ".tar.zst") {
		t.Fatalf("expected .tar.zst archive, got %q", artifact.Path)
	}
	if !strings.Contains(filepath.Base(artifact.Path), "_pre-update_pre-update-v1.21") {
		t.Fatalf("unexpected archive filename %q", filepath.Base(artifact.Path))
	}
	if artifact.SizeBytes <= 0 || artifact.SHA256 == "" {
		t.Fatalf("expected non-zero SizeBytes and SHA256, got %+v", artifact)
	}

	// Open stream and verify SHA-256 matches artifact.
	rc, err := dest.Open(ctx, artifact.Path)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	h := sha256.New()
	n, err := io.Copy(h, rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read opened archive: %v", err)
	}
	if n != artifact.SizeBytes {
		t.Fatalf("opened size %d != artifact size %d", n, artifact.SizeBytes)
	}
	if gotSum := hex.EncodeToString(h.Sum(nil)); gotSum != artifact.SHA256 {
		t.Fatalf("SHA-256 mismatch: got %s want %s", gotSum, artifact.SHA256)
	}

	// List must include the saved artifact with matching SHA-256.
	listed, err := dest.List(ctx, "host-1", "inst-mc-1")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != 1 || listed[0].Path != artifact.Path || listed[0].SHA256 != artifact.SHA256 {
		t.Fatalf("unexpected List output: %+v", listed)
	}

	// Restore with default UID/GID (0 -> 1000).
	if err := dest.Restore(ctx, core.BackupRestoreRequest{
		ArchivePath: artifact.Path,
		TargetDir:   restoreDir,
	}); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}

	gotProps, err := os.ReadFile(filepath.Join(restoreDir, "server.properties"))
	if err != nil || string(gotProps) != "motd=RealmKeep\nmax-players=20\n" {
		t.Fatalf("restored server.properties mismatch: %q err=%v", string(gotProps), err)
	}
	gotLevel, err := os.ReadFile(filepath.Join(restoreDir, "world", "level.dat"))
	if err != nil || string(gotLevel) != "NBT-LEVEL-DATA" {
		t.Fatalf("restored level.dat mismatch: %q err=%v", string(gotLevel), err)
	}
	linkDest, err := os.Readlink(filepath.Join(restoreDir, "world", "level.link"))
	if err != nil || linkDest != "level.dat" {
		t.Fatalf("restored symlink mismatch: %q err=%v", linkDest, err)
	}

	// Verify ChownFunc spy received UID/GID 1000 on target dir, subdirs, and files.
	if len(chownCalls) == 0 {
		t.Fatal("expected ChownFunc to be invoked")
	}
	seenFiles := map[string]bool{}
	for _, c := range chownCalls {
		if c.uid != 1000 || c.gid != 1000 {
			t.Fatalf("expected UID/GID 1000, got %+v", c)
		}
		seenFiles[c.path] = true
	}
	for _, expected := range []string{
		restoreDir,
		filepath.Join(restoreDir, "world"),
		filepath.Join(restoreDir, "world", "region"),
		filepath.Join(restoreDir, "server.properties"),
		filepath.Join(restoreDir, "world", "level.dat"),
	} {
		if !seenFiles[expected] {
			t.Fatalf("expected ChownFunc to be called on %q; calls=%+v", expected, chownCalls)
		}
	}
}

func TestSaveInsufficientDiskHeadroom(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "source")
	backupDir := filepath.Join(tmp, "backups")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir source: %v", err)
	}
	payload := bytes.Repeat([]byte("A"), 4096)
	if err := os.WriteFile(filepath.Join(srcDir, "world.sav"), payload, 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	t.Run("below min free percent", func(t *testing.T) {
		dest := &backup.LocalDestination{
			BaseDir:        backupDir,
			MinFreePercent: 10,
			DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
				return 1000000, 90000, nil // 9% free < 10%
			},
		}
		_, err := dest.Save(ctx, core.BackupSaveRequest{
			HostID:     "host-1",
			InstanceID: "inst-1",
			Kind:       core.BackupKindManual,
			SourceDir:  srcDir,
		})
		if !errors.Is(err, core.ErrInsufficientDisk) {
			t.Fatalf("expected ErrInsufficientDisk, got %v", err)
		}
	})

	t.Run("below 2x source bytes", func(t *testing.T) {
		dest := &backup.LocalDestination{
			BaseDir:        backupDir,
			MinFreePercent: 10,
			DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
				return 10000, 5000, nil // 50% free, but 5000 < 2 * 4096
			},
		}
		_, err := dest.Save(ctx, core.BackupSaveRequest{
			HostID:     "host-1",
			InstanceID: "inst-1",
			Kind:       core.BackupKindManual,
			SourceDir:  srcDir,
		})
		if !errors.Is(err, core.ErrInsufficientDisk) {
			t.Fatalf("expected ErrInsufficientDisk, got %v", err)
		}
	})

	listed, err := (&backup.LocalDestination{BaseDir: backupDir}).List(ctx, "host-1", "inst-1")
	if err != nil {
		t.Fatalf("List after rejected saves: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("expected 0 archives after rejected saves, got %d", len(listed))
	}
}

func TestRestoreRejectsMaliciousArchives(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name  string
		write func(tw *tar.Writer) error
	}{
		{
			name: "zip-slip dotdot",
			write: func(tw *tar.Writer) error {
				if err := tw.WriteHeader(&tar.Header{
					Name:     "safe.txt",
					Mode:     0o644,
					Size:     4,
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				if _, err := tw.Write([]byte("good")); err != nil {
					return err
				}
				if err := tw.WriteHeader(&tar.Header{
					Name:     "../escape.txt",
					Mode:     0o644,
					Size:     4,
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				_, err := tw.Write([]byte("evil"))
				return err
			},
		},
		{
			name: "nested zip-slip",
			write: func(tw *tar.Writer) error {
				if err := tw.WriteHeader(&tar.Header{
					Name:     "sub/../../escape.txt",
					Mode:     0o644,
					Size:     4,
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				_, err := tw.Write([]byte("evil"))
				return err
			},
		},
		{
			name: "absolute path",
			write: func(tw *tar.Writer) error {
				if err := tw.WriteHeader(&tar.Header{
					Name:     "/etc/passwd",
					Mode:     0o644,
					Size:     4,
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				_, err := tw.Write([]byte("root"))
				return err
			},
		},
		{
			name: "escaping relative symlink",
			write: func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{
					Name:     "sub/badlink",
					Linkname: "../../etc/shadow",
					Mode:     0o777,
					Typeflag: tar.TypeSymlink,
				})
			},
		},
		{
			name: "absolute symlink",
			write: func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{
					Name:     "abslink",
					Linkname: "/etc/passwd",
					Mode:     0o777,
					Typeflag: tar.TypeSymlink,
				})
			},
		},
		{
			name: "escaping hardlink",
			write: func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{
					Name:     "badhard",
					Linkname: "../outside.txt",
					Mode:     0o644,
					Typeflag: tar.TypeLink,
				})
			},
		},
		{
			name: "char device node",
			write: func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{
					Name:     "devnull",
					Mode:     0o666,
					Typeflag: tar.TypeChar,
					Devmajor: 1,
					Devminor: 3,
				})
			},
		},
		{
			name: "fifo node",
			write: func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{
					Name:     "pipe",
					Mode:     0o644,
					Typeflag: tar.TypeFifo,
				})
			},
		},
		{
			name: "decompression bomb cap",
			write: func(tw *tar.Writer) error {
				payload := bytes.Repeat([]byte("Z"), 4096)
				if err := tw.WriteHeader(&tar.Header{
					Name:     "bomb.bin",
					Mode:     0o644,
					Size:     int64(len(payload)),
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				_, err := tw.Write(payload)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			archivePath := filepath.Join(tmp, "malicious.tar.zst")
			targetDir := filepath.Join(tmp, "target")
			writeMaliciousTarZst(t, archivePath, tc.write)

			dest := &backup.LocalDestination{
				BaseDir:         tmp,
				MaxRestoreBytes: 1024, // small cap to exercise bomb protection
				ChownFunc:       func(_ string, _, _ int) error { return nil },
			}
			err := dest.Restore(ctx, core.BackupRestoreRequest{
				ArchivePath: archivePath,
				TargetDir:   targetDir,
				UID:         1000,
				GID:         1000,
			})
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if _, statErr := os.Stat(targetDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected targetDir not to be created on failed validation, got statErr=%v", statErr)
			}
		})
	}
}

func TestListDeleteOpenAndPruneRetention(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "realmkeep.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	host := &core.Host{
		ID:         "host-1",
		Name:       "homelab",
		Hostname:   "homelab.local",
		OSVersion:  "Ubuntu 24.04",
		CPUModel:   "Ryzen",
		CPUCores:   8,
		RAMTotalMB: 16384,
		DataPath:   filepath.Join(tmp, "data"),
		BackupPath: filepath.Join(tmp, "backups"),
		IsLocal:    true,
	}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatalf("UpsertHost: %v", err)
	}
	inst := &core.Instance{
		ID:          "inst-1",
		HostID:      host.ID,
		Slug:        "mc-main",
		GameID:      "minecraft",
		DisplayName: "MC Main",
		Image:       "itzg/minecraft-server:latest",
		DataDir:     filepath.Join(tmp, "data", "mc-main"),
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	srcDir := filepath.Join(tmp, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "world.dat"), []byte("save-data"), 0o644); err != nil {
		t.Fatalf("write save-data: %v", err)
	}

	dest := &backup.LocalDestination{
		BaseDir: host.BackupPath,
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			return 100 << 30, 50 << 30, nil
		},
	}

	// Create 5 backups: 1 pinned (oldest) + 4 regular.
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	specs := []struct {
		id      string
		tag     string
		created time.Time
	}{
		{id: "bk-pinned", tag: "pinned", created: baseTime},
		{id: "bk-1", tag: "", created: baseTime.Add(1 * time.Hour)},
		{id: "bk-2", tag: "", created: baseTime.Add(2 * time.Hour)},
		{id: "bk-3", tag: "nightly", created: baseTime.Add(3 * time.Hour)},
		{id: "bk-4", tag: "", created: baseTime.Add(4 * time.Hour)},
	}

	for _, sp := range specs {
		art, err := dest.Save(ctx, core.BackupSaveRequest{
			HostID:     host.ID,
			InstanceID: inst.ID,
			Kind:       core.BackupKindManual,
			Tag:        sp.tag,
			SourceDir:  srcDir,
		})
		if err != nil {
			t.Fatalf("Save %s: %v", sp.id, err)
		}
		if err := st.CreateBackup(ctx, &core.Backup{
			ID:          sp.id,
			HostID:      host.ID,
			InstanceID:  inst.ID,
			Kind:        core.BackupKindManual,
			Tag:         sp.tag,
			ArchivePath: art.Path,
			SizeBytes:   art.SizeBytes,
			SHA256:      art.SHA256,
			CreatedAt:   sp.created,
		}); err != nil {
			t.Fatalf("CreateBackup %s: %v", sp.id, err)
		}
	}

	// Verify List sees all 5 archives.
	artifacts, err := dest.List(ctx, host.ID, inst.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(artifacts) != 5 {
		t.Fatalf("expected 5 artifacts before prune, got %d", len(artifacts))
	}

	// Prune keeping last 2 non-pinned backups => bk-1 and bk-2 should be deleted; bk-pinned, bk-3, bk-4 kept.
	deleted, err := dest.PruneRetention(ctx, st, inst.ID, 2)
	if err != nil {
		t.Fatalf("PruneRetention: %v", err)
	}
	if len(deleted) != 2 || deleted[0] != "bk-2" || deleted[1] != "bk-1" {
		t.Fatalf("expected deleted [bk-2 bk-1], got %v", deleted)
	}

	remainingBackups, err := st.ListBackups(ctx, inst.ID)
	if err != nil {
		t.Fatalf("store.ListBackups: %v", err)
	}
	if len(remainingBackups) != 3 {
		t.Fatalf("expected 3 remaining backups in store, got %d", len(remainingBackups))
	}
	kept := map[string]bool{}
	for _, b := range remainingBackups {
		kept[b.ID] = true
	}
	if !kept["bk-pinned"] || !kept["bk-3"] || !kept["bk-4"] {
		t.Fatalf("unexpected remaining backup IDs: %+v", kept)
	}

	remainingArtifacts, err := dest.List(ctx, host.ID, inst.ID)
	if err != nil {
		t.Fatalf("List after prune: %v", err)
	}
	if len(remainingArtifacts) != 3 {
		t.Fatalf("expected 3 remaining archive files on disk, got %d", len(remainingArtifacts))
	}

	// Delete and Open path-escape guards.
	if err := dest.Delete(ctx, filepath.Join(tmp, "outside.tar.zst")); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on escaping Delete, got %v", err)
	}
	if _, err := dest.Open(ctx, filepath.Join(tmp, "outside.tar.zst")); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on escaping Open, got %v", err)
	}
	if err := dest.Delete(ctx, remainingArtifacts[0].Path); err != nil {
		t.Fatalf("Delete valid archive: %v", err)
	}
	if err := dest.Delete(ctx, remainingArtifacts[0].Path); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second Delete, got %v", err)
	}
}

func TestRestoreRejectsAdditionalEdgeCases(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name  string
		write func(tw *tar.Writer) error
	}{
		{
			name: "backslash traversal",
			write: func(tw *tar.Writer) error {
				if err := tw.WriteHeader(&tar.Header{
					Name:     `sub\..\..\escape.txt`,
					Mode:     0o644,
					Size:     4,
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				_, err := tw.Write([]byte("evil"))
				return err
			},
		},
		{
			name: "symlink directory traversed by subsequent regular file",
			write: func(tw *tar.Writer) error {
				if err := tw.WriteHeader(&tar.Header{
					Name:     "sub",
					Linkname: ".",
					Mode:     0o777,
					Typeflag: tar.TypeSymlink,
				}); err != nil {
					return err
				}
				if err := tw.WriteHeader(&tar.Header{
					Name:     "sub/file.txt",
					Mode:     0o644,
					Size:     4,
					Typeflag: tar.TypeReg,
				}); err != nil {
					return err
				}
				_, err := tw.Write([]byte("data"))
				return err
			},
		},
		{
			name: "hardlink targeting symlink",
			write: func(tw *tar.Writer) error {
				if err := tw.WriteHeader(&tar.Header{
					Name:     "sym",
					Linkname: "real.txt",
					Mode:     0o777,
					Typeflag: tar.TypeSymlink,
				}); err != nil {
					return err
				}
				return tw.WriteHeader(&tar.Header{
					Name:     "hard",
					Linkname: "sym",
					Mode:     0o644,
					Typeflag: tar.TypeLink,
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			archivePath := filepath.Join(tmp, "edge.tar.zst")
			targetDir := filepath.Join(tmp, "target")
			writeMaliciousTarZst(t, archivePath, tc.write)

			dest := &backup.LocalDestination{
				BaseDir:   tmp,
				ChownFunc: func(_ string, _, _ int) error { return nil },
			}
			if err := dest.Restore(ctx, core.BackupRestoreRequest{
				ArchivePath: archivePath,
				TargetDir:   targetDir,
			}); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	t.Run("corrupted zstd archive", func(t *testing.T) {
		tmp := t.TempDir()
		badPath := filepath.Join(tmp, "corrupt.tar.zst")
		if err := os.WriteFile(badPath, []byte("not-a-valid-zstd-stream"), 0o644); err != nil {
			t.Fatal(err)
		}
		dest := &backup.LocalDestination{
			BaseDir:   tmp,
			ChownFunc: func(_ string, _, _ int) error { return nil },
		}
		if err := dest.Restore(ctx, core.BackupRestoreRequest{
			ArchivePath: badPath,
			TargetDir:   filepath.Join(tmp, "target"),
		}); err == nil {
			t.Fatal("expected error restoring corrupted .tar.zst")
		}
	})
}

func TestSave_DefaultExcludesAbsoluteSymlinksAndResilience(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "source")
	backupDir := filepath.Join(tmp, "backups")
	restoreDir := filepath.Join(tmp, "restored")

	if backup.DefaultMaxRestoreBytes != 16<<30 {
		t.Fatalf("expected DefaultMaxRestoreBytes == 16 GiB, got %d", backup.DefaultMaxRestoreBytes)
	}

	// Create real save data + excluded SteamCMD/UE5 runtime dirs + absolute & escaping symlinks.
	for _, rel := range []string{
		"Pal/Saved/SaveGames/0/ImportedWorld",
		"steamapps/downloading",
		"steamapps/temp",
		"Pal/Binaries/Linux",
		"Engine/Binaries",
		"linux64",
		"Pal/Saved/Backup/local",
	} {
		if err := os.MkdirAll(filepath.Join(srcDir, rel), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
	}
	if err := os.WriteFile(filepath.Join(srcDir, "Pal/Saved/SaveGames/0/ImportedWorld/Level.sav"), []byte("PAL-SAVE"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Large files inside excluded directories should neither be archived nor count toward estimate.
	bigJunk := bytes.Repeat([]byte("X"), 64*1024)
	for _, rel := range []string{
		"steamapps/downloading/dl.bin",
		"steamapps/temp/tmp.bin",
		"Pal/Binaries/Linux/PalServer",
		"Engine/Binaries/engine.so",
		"linux64/steamclient.so",
		"Pal/Saved/Backup/local/old.zip",
	} {
		if err := os.WriteFile(filepath.Join(srcDir, rel), bigJunk, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Absolute symlink and escaping relative symlink must be skipped during Save() so Restore() succeeds!
	if err := os.Symlink("/etc/hosts", filepath.Join(srcDir, "abs_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside", filepath.Join(srcDir, "escape_link")); err != nil {
		t.Fatal(err)
	}
	// Safe internal relative symlink must still be preserved.
	if err := os.Symlink("Level.sav", filepath.Join(srcDir, "Pal/Saved/SaveGames/0/ImportedWorld/Level.link")); err != nil {
		t.Fatal(err)
	}

	dest := &backup.LocalDestination{
		BaseDir: backupDir,
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			// Only 8 KiB free (enough for 8-byte PAL-SAVE, far less than 2x 384 KiB excluded junk).
			return 16 * 1024, 8 * 1024, nil
		},
		ChownFunc: func(_ string, _, _ int) error { return nil },
	}

	art, err := dest.Save(ctx, core.BackupSaveRequest{
		HostID:     "host-1",
		InstanceID: "pal-1",
		Kind:       core.BackupKindManual,
		SourceDir:  srcDir,
	})
	if err != nil {
		t.Fatalf("Save with excluded dirs and absolute symlinks failed: %v", err)
	}

	if err := dest.Restore(ctx, core.BackupRestoreRequest{
		ArchivePath: art.Path,
		TargetDir:   restoreDir,
	}); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}

	gotSave, err := os.ReadFile(filepath.Join(restoreDir, "Pal/Saved/SaveGames/0/ImportedWorld/Level.sav"))
	if err != nil || string(gotSave) != "PAL-SAVE" {
		t.Fatalf("expected Level.sav restored, got %q err=%v", string(gotSave), err)
	}
	linkTarget, err := os.Readlink(filepath.Join(restoreDir, "Pal/Saved/SaveGames/0/ImportedWorld/Level.link"))
	if err != nil || linkTarget != "Level.sav" {
		t.Fatalf("expected safe relative symlink preserved, got %q err=%v", linkTarget, err)
	}
	for _, mustNotExist := range []string{
		"steamapps/downloading",
		"steamapps/temp",
		"Pal/Binaries",
		"Engine",
		"linux64",
		"Pal/Saved/Backup",
		"abs_link",
		"escape_link",
	} {
		if _, err := os.Lstat(filepath.Join(restoreDir, mustNotExist)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %q to be excluded/skipped, got stat err=%v", mustNotExist, err)
		}
	}

	// Explicitly empty ExcludePaths disables default excludes.
	destNoExcl := &backup.LocalDestination{
		BaseDir:      backupDir,
		ExcludePaths: []string{},
		DiskSpaceFunc: func(_ string) (uint64, uint64, error) {
			return 100 << 30, 50 << 30, nil
		},
		ChownFunc: func(_ string, _, _ int) error { return nil },
	}
	artAll, err := destNoExcl.Save(ctx, core.BackupSaveRequest{
		HostID:     "host-1",
		InstanceID: "pal-all",
		Kind:       core.BackupKindManual,
		SourceDir:  srcDir,
	})
	if err != nil {
		t.Fatalf("Save with ExcludePaths=[] failed: %v", err)
	}
	restoreAll := filepath.Join(tmp, "restored-all")
	if err := destNoExcl.Restore(ctx, core.BackupRestoreRequest{
		ArchivePath: artAll.Path,
		TargetDir:   restoreAll,
	}); err != nil {
		t.Fatalf("Restore all failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(restoreAll, "Engine/Binaries/engine.so")); err != nil {
		t.Fatalf("expected Engine file included when ExcludePaths is empty slice, got err=%v", err)
	}
}
