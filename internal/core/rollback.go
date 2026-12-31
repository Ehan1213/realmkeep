package core

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxUploadBytes     int64 = 512 << 20 // 512 MiB upload cap
	maxDecompressBytes int64 = 4 << 30   // 4 GiB decompression cap
)

// UpdateInstance pulls the latest container image, re-deploys, and restarts with bounded auto-rollback.
func (s *Service) UpdateInstance(ctx context.Context, actor Actor, instanceID string) (*Instance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}
	if s.docker() == nil {
		return nil, fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}

	initial, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	checkPath := strings.TrimSpace(inst.DataDir)
	if checkPath == "" {
		if host, hErr := s.deps.Store.GetHost(ctx, inst.HostID); hErr == nil && host != nil {
			checkPath = host.DataPath
		}
	}
	if checkPath != "" {
		if err := s.checkDiskHeadroom(ctx, checkPath); err != nil {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.update", "instance", inst.ID, "error", err.Error(), nil)
			return nil, err
		}
	}

	return s.applyChangeWithRollbackLocked(ctx, actor, inst, BackupKindPreUpdate, "pre-update", "instance.update", func(cur *Instance) error {
		cur.Status = StatusUpdating
		_ = s.deps.Store.UpdateInstance(ctx, cur)

		if cur.Image != "" {
			digest, pullErr := s.docker().PullImage(ctx, cur.Image)
			if pullErr != nil {
				return pullErr
			}
			if digest != "" {
				cur.ImageDigest = digest
			}
		}
		if cur.AvailableVersion != "" {
			cur.CurrentVersion = cur.AvailableVersion
			cur.AvailableVersion = ""
			cur.UpdateAvailable = false
			cur.ApplyUpdateWhenEmpty = false
		}
		return nil
	})
}

// UpdateInstanceConfig validates and applies new config/env maps, re-renders compose.yml,
// and restarts with bounded auto-rollback on startup crash.
func (s *Service) UpdateInstanceConfig(ctx context.Context, actor Actor, instanceID string, cfg map[string]string, env map[string]string) (*Instance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}
	if s.docker() == nil {
		return nil, fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}

	initial, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	if cfg != nil && s.deps.Catalog != nil {
		if err := s.deps.Catalog.ValidateConfig(initial.GameID, cfg); err != nil {
			_ = s.RecordAudit(ctx, actor, initial.HostID, initial.ID, "instance.config_update", "instance", initial.ID, "error", err.Error(), nil)
			return nil, err
		}
	}

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	checkPath := strings.TrimSpace(inst.DataDir)
	if checkPath == "" {
		if host, hErr := s.deps.Store.GetHost(ctx, inst.HostID); hErr == nil && host != nil {
			checkPath = host.DataPath
		}
	}
	if checkPath != "" {
		if err := s.checkDiskHeadroom(ctx, checkPath); err != nil {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.config_update", "instance", inst.ID, "error", err.Error(), nil)
			return nil, err
		}
	}

	return s.applyChangeWithRollbackLocked(ctx, actor, inst, BackupKindPreConfig, "pre-config", "instance.config_update", func(cur *Instance) error {
		if cfg != nil {
			raw, err := marshalStringMap(cfg)
			if err != nil {
				return fmt.Errorf("marshal config: %w", err)
			}
			cur.ConfigJSON = raw
		}
		if env != nil {
			raw, err := marshalStringMap(env)
			if err != nil {
				return fmt.Errorf("marshal env: %w", err)
			}
			cur.EnvJSON = raw
		}
		if v := strings.TrimSpace(firstNonEmpty(cfg["VERSION"], env["VERSION"])); v != "" {
			cur.CurrentVersion = v
		}
		return nil
	})
}

// UploadMod sanitizes filename, saves a pre-mod checkpoint, writes the mod file into
// <data_dir>/<mod_dir> with UID/GID 1000, and restarts through bounded auto-rollback.
func (s *Service) UploadMod(ctx context.Context, actor Actor, instanceID, filename string, content io.Reader) (*Instance, error) {
	if strings.TrimSpace(instanceID) == "" || content == nil {
		return nil, fmt.Errorf("%w: instance_id and content are required", ErrInvalidInput)
	}
	if s.deps.Catalog == nil {
		return nil, fmt.Errorf("%w: catalog provider not configured", ErrNotImplemented)
	}
	if s.docker() == nil {
		return nil, fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}

	safeName, err := sanitizeUploadFilename(filename)
	if err != nil {
		return nil, err
	}

	initial, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	manifest, err := s.deps.Catalog.GetGame(initial.GameID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(manifest.ModDir) == "" {
		return nil, fmt.Errorf("%w: game %s does not define a mod_dir", ErrInvalidInput, initial.GameID)
	}

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	checkPath := strings.TrimSpace(inst.DataDir)
	if checkPath == "" {
		if host, hErr := s.deps.Store.GetHost(ctx, inst.HostID); hErr == nil && host != nil {
			checkPath = host.DataPath
		}
	}
	if checkPath != "" {
		if err := s.checkDiskHeadroom(ctx, checkPath); err != nil {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.mod_upload", "instance", inst.ID, "error", err.Error(), nil)
			return nil, err
		}
	}

	return s.applyChangeWithRollbackLocked(ctx, actor, inst, BackupKindPreMod, "pre-mod", "instance.mod_upload", func(cur *Instance) error {
		modDir := filepath.Join(cur.DataDir, filepath.FromSlash(manifest.ModDir))
		if err := os.MkdirAll(modDir, 0o755); err != nil {
			return fmt.Errorf("create mod dir: %w", err)
		}
		if err := s.chown(modDir, 1000, 1000); err != nil {
			return fmt.Errorf("chown mod dir: %w", err)
		}

		dstPath := filepath.Join(modDir, safeName)
		rel, err := filepath.Rel(modDir, dstPath)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: unsafe mod filename %q", ErrInvalidInput, filename)
		}
		if err := rejectSymlinkPath(dstPath); err != nil {
			return err
		}

		f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return fmt.Errorf("create mod file: %w", err)
		}
		n, copyErr := io.Copy(f, io.LimitReader(content, maxUploadBytes+1))
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(dstPath)
			return fmt.Errorf("write mod file: %w", copyErr)
		}
		if closeErr != nil {
			_ = os.Remove(dstPath)
			return fmt.Errorf("close mod file: %w", closeErr)
		}
		if n > maxUploadBytes {
			_ = os.Remove(dstPath)
			return fmt.Errorf("%w: mod upload exceeds %d bytes limit", ErrInvalidInput, maxUploadBytes)
		}
		if err := s.chown(dstPath, 1000, 1000); err != nil {
			return fmt.Errorf("chown mod file: %w", err)
		}
		return nil
	})
}

// ImportWorld validates a world save archive (.zip, .tar.gz/.tgz, or .tar.zst) against
// zip-slip and manifest SaveImport rules, saves a checkpoint, extracts into <data_dir>/<target_subdir>
// with UID/GID 1000, updates the world name config key if detected, and restarts through auto-rollback.
func (s *Service) ImportWorld(ctx context.Context, actor Actor, instanceID, filename string, content io.Reader) (*Instance, *SaveValidationResult, error) {
	if strings.TrimSpace(instanceID) == "" || content == nil {
		return nil, nil, fmt.Errorf("%w: instance_id and content are required", ErrInvalidInput)
	}
	if s.deps.Catalog == nil {
		return nil, nil, fmt.Errorf("%w: catalog provider not configured", ErrNotImplemented)
	}
	if s.docker() == nil {
		return nil, nil, fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}

	archiveKind, err := detectArchiveKind(filename)
	if err != nil {
		return nil, nil, err
	}

	initial, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, nil, err
	}
	manifest, err := s.deps.Catalog.GetGame(initial.GameID)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(manifest.SaveImport.TargetSubdir) == "" {
		return nil, nil, fmt.Errorf("%w: game %s does not define save_import.target_subdir", ErrInvalidInput, initial.GameID)
	}

	checkPath := strings.TrimSpace(initial.DataDir)
	if checkPath == "" {
		if host, hErr := s.deps.Store.GetHost(ctx, initial.HostID); hErr == nil && host != nil {
			checkPath = host.DataPath
		}
	}
	if checkPath != "" {
		if err := s.checkDiskHeadroom(ctx, checkPath); err != nil {
			_ = s.RecordAudit(ctx, actor, initial.HostID, initial.ID, "instance.world_import", "instance", initial.ID, "error", err.Error(), nil)
			return nil, nil, err
		}
	}

	tmpDir, err := os.MkdirTemp("", "realmkeep-import-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tmpArchivePath := filepath.Join(tmpDir, "upload"+archiveKind)
	if err := spoolUploadFile(tmpArchivePath, content, maxUploadBytes); err != nil {
		return nil, nil, err
	}

	var paths []string
	var zstStagingDir string

	switch archiveKind {
	case ".zip":
		paths, err = inspectZipArchive(tmpArchivePath, maxDecompressBytes)
	case ".tar.gz":
		paths, err = inspectTarGzArchive(tmpArchivePath, maxDecompressBytes)
	case ".tar.zst":
		if s.deps.BackupDest == nil {
			return nil, nil, fmt.Errorf("%w: backup destination required to extract .tar.zst world archives", ErrNotImplemented)
		}
		zstStagingDir = filepath.Join(tmpDir, "staging")
		if err = s.deps.BackupDest.Restore(ctx, BackupRestoreRequest{
			ArchivePath: tmpArchivePath,
			TargetDir:   zstStagingDir,
			UID:         1000,
			GID:         1000,
		}); err == nil {
			paths, err = collectRelativeFilePaths(zstStagingDir)
		}
	}
	if err != nil {
		_ = s.RecordAudit(ctx, actor, initial.HostID, initial.ID, "instance.world_import", "instance", initial.ID, "error", err.Error(), nil)
		return nil, nil, err
	}

	valRes, err := s.deps.Catalog.ValidateSaveFiles(initial.GameID, paths)
	if err != nil {
		return nil, nil, err
	}
	if !valRes.Valid {
		err = fmt.Errorf("%w: invalid world save archive: %s", ErrInvalidInput, valRes.Reason)
		_ = s.RecordAudit(ctx, actor, initial.HostID, initial.ID, "instance.world_import", "instance", initial.ID, "error", err.Error(), nil)
		return nil, valRes, err
	}

	stripPrefix := detectSingleLeadingDir(paths)

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, valRes, err
	}

	updatedInst, err := s.applyChangeWithRollbackLocked(ctx, actor, inst, BackupKindPreMod, "pre-world", "instance.world_import", func(cur *Instance) error {
		cleanDataDir, err := filepath.Abs(filepath.Clean(cur.DataDir))
		if err != nil {
			return fmt.Errorf("resolve data dir: %w", err)
		}
		targetDir := filepath.Join(cleanDataDir, filepath.FromSlash(manifest.SaveImport.TargetSubdir))
		if err := ensureOwnedDirHierarchy(cleanDataDir, targetDir, s.chown); err != nil {
			return fmt.Errorf("prepare target world dir: %w", err)
		}
		if err := rejectSymlinksInDir(targetDir); err != nil {
			return err
		}
		if err := cleanDirContents(targetDir); err != nil {
			return fmt.Errorf("clean target world dir: %w", err)
		}
		if err := s.chown(targetDir, 1000, 1000); err != nil {
			return fmt.Errorf("chown target world dir: %w", err)
		}

		switch archiveKind {
		case ".zip":
			if err := extractZipArchive(tmpArchivePath, targetDir, stripPrefix, maxDecompressBytes, s.chown); err != nil {
				return err
			}
		case ".tar.gz":
			if err := extractTarGzArchive(tmpArchivePath, targetDir, stripPrefix, maxDecompressBytes, s.chown); err != nil {
				return err
			}
		case ".tar.zst":
			srcDir := zstStagingDir
			if stripPrefix != "" {
				srcDir = filepath.Join(zstStagingDir, filepath.FromSlash(stripPrefix))
			}
			if err := copyDirContents(srcDir, targetDir, s.chown); err != nil {
				return err
			}
		}

		switch cur.GameID {
		case "minecraft":
			if manifest.SaveImport.WorldNameConfigKey != "" {
				cfgMap := parseStringMap(cur.ConfigJSON)
				cfgMap[manifest.SaveImport.WorldNameConfigKey] = filepath.Base(targetDir)
				raw, err := marshalStringMap(cfgMap)
				if err != nil {
					return err
				}
				cur.ConfigJSON = raw
			}
		case "palworld":
			worldName := filepath.Base(targetDir)
			if worldName == "" || worldName == "." || worldName == string(filepath.Separator) {
				worldName = "ImportedWorld"
			}
			if manifest.SaveImport.WorldNameConfigKey != "" {
				cfgMap := parseStringMap(cur.ConfigJSON)
				cfgMap[manifest.SaveImport.WorldNameConfigKey] = worldName
				raw, err := marshalStringMap(cfgMap)
				if err != nil {
					return err
				}
				cur.ConfigJSON = raw
			}
			if err := updatePalworldDedicatedServerName(cleanDataDir, worldName, s.chown); err != nil {
				return fmt.Errorf("update palworld GameUserSettings.ini: %w", err)
			}
		default:
			if valRes.DetectedWorld != "" && manifest.SaveImport.WorldNameConfigKey != "" {
				cfgMap := parseStringMap(cur.ConfigJSON)
				cfgMap[manifest.SaveImport.WorldNameConfigKey] = valRes.DetectedWorld
				raw, err := marshalStringMap(cfgMap)
				if err != nil {
					return err
				}
				cur.ConfigJSON = raw
			}
		}
		return nil
	})
	return updatedInst, valRes, err
}

func (s *Service) applyChangeWithRollbackLocked(
	ctx context.Context,
	actor Actor,
	inst *Instance,
	checkpointKind BackupKind,
	checkpointTag string,
	auditAction string,
	applyFn func(cur *Instance) error,
) (*Instance, error) {
	origSnapshot := buildSnapshotJSON(inst)
	origStatus := inst.Status
	origDesired := inst.DesiredState
	wasStopped := false

	s.stopLogTailer(inst.ID)
	s.resetPlayerTracker(inst.ID)
	if inst.Status == StatusRunning || inst.Status == StatusStarting {
		preHooksRan := s.runPreBackupHooks(ctx, inst)
		stopped := false
		if preHooksRan {
			defer func() {
				if !stopped {
					s.runPostBackupHooks(ctx, inst)
				}
			}()
		}
		if err := s.docker().Stop(ctx, inst.ID, defaultStopTimeout); err != nil && !errors.Is(err, ErrNotFound) {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, auditAction, "instance", inst.ID, "error", err.Error(), nil)
			return inst, err
		}
		stopped = true
		wasStopped = true
		inst.Status = StatusStopped
		inst.DesiredState = "stopped"
		_ = s.deps.Store.UpdateInstance(ctx, inst)
	}

	var checkpoint *Backup
	if s.deps.BackupDest != nil {
		bkp, err := s.createBackupRecord(ctx, inst, checkpointKind, checkpointTag, fmt.Sprintf("automatic checkpoint before %s", auditAction))
		if err != nil {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, auditAction, "instance", inst.ID, "error", err.Error(), nil)
			return inst, err
		}
		checkpoint = bkp
		inst.LastCheckpointID = bkp.ID
		if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
			return inst, err
		}
	}

	if err := applyFn(inst); err != nil {
		// Restore metadata snapshot and ensure Status is never left as StatusUpdating.
		applySnapshotToInstance(inst, origSnapshot)
		if wasStopped {
			inst.Status = StatusStopped
			inst.DesiredState = "stopped"
		} else if origStatus == StatusUpdating || origStatus == StatusRollingBack || origStatus == "" {
			inst.Status = StatusStopped
			inst.DesiredState = "stopped"
		} else {
			inst.Status = origStatus
			inst.DesiredState = origDesired
		}
		inst.LastError = err.Error()
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, auditAction, "instance", inst.ID, "error", err.Error(), nil)
		return inst, err
	}

	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, auditAction, "instance", inst.ID, "error", err.Error(), nil)
		return inst, err
	}

	if err := s.redeployComposeLocked(ctx, inst); err != nil {
		return s.handleChangeFailureLocked(ctx, actor, inst, checkpoint, origSnapshot, auditAction, nil, err)
	}

	inst.Status = StatusStarting
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return inst, err
	}

	if err := s.docker().Start(ctx, inst.ID); err != nil {
		return s.handleChangeFailureLocked(ctx, actor, inst, checkpoint, origSnapshot, auditAction, nil, err)
	}

	info, err := s.awaitHealthy(ctx, inst)
	if err != nil {
		return s.handleChangeFailureLocked(ctx, actor, inst, checkpoint, origSnapshot, auditAction, info, err)
	}

	inst.Status = StatusRunning
	inst.DesiredState = "running"
	inst.LastError = ""
	inst.LastDiagnosisJSON = ""
	if info != nil && info.ImageDigest != "" {
		inst.ImageDigest = info.ImageDigest
	}
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return inst, err
	}

	s.maybeStartLogTailer(ctx, inst)
	_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, auditAction, "instance", inst.ID, "ok", fmt.Sprintf("applied %s on %s", auditAction, inst.Slug), map[string]any{
		"checkpoint_id": inst.LastCheckpointID,
	})
	return inst, nil
}

func (s *Service) handleChangeFailureLocked(
	ctx context.Context,
	actor Actor,
	inst *Instance,
	checkpoint *Backup,
	origSnapshot string,
	auditAction string,
	inspectInfo *ContainerInfo,
	cause error,
) (*Instance, error) {
	logTail := s.collectLogTail(ctx, inst.ID, 50)
	if inspectInfo == nil {
		if info, err := s.docker().Inspect(ctx, inst.ID); err == nil {
			inspectInfo = info
		}
	}
	_ = s.docker().Stop(ctx, inst.ID, 10*time.Second)

	diag := s.recordCrashDiagnosisWithTail(ctx, inst, inspectInfo, cause.Error(), logTail)
	_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, auditAction, "instance", inst.ID, "error", cause.Error(), map[string]any{
		"diagnosis_code": diagCode(diag),
	})

	if inst.RollbackAttempts >= 1 {
		inst.Status = StatusCrashed
		inst.DesiredState = "stopped"
		_ = s.deps.Store.UpdateInstance(ctx, inst)

		_ = s.Notify(ctx, NotificationEvent{
			Type:       "rollback_alert",
			Severity:   SeverityCritical,
			HostID:     inst.HostID,
			InstanceID: inst.ID,
			Title:      fmt.Sprintf("Instance %s crashed (rollback limit reached)", inst.Slug),
			Message:    fmt.Sprintf("%s failed on %s and automatic rollback limit (1) was already reached.", auditAction, inst.Slug),
			Diagnosis:  diag,
			Fields: map[string]string{
				"slug":              inst.Slug,
				"rollback_attempts": fmt.Sprintf("%d", inst.RollbackAttempts),
			},
		})
		_ = s.RecordAudit(ctx, Actor{Type: ActorSystem, ID: "auto-rollback"}, inst.HostID, inst.ID, "instance.rollback", "instance", inst.ID, "denied",
			"max rollback attempts reached; marked crashed", map[string]any{"rollback_attempts": inst.RollbackAttempts},
		)
		return inst, fmt.Errorf("startup failed after %s and max rollback attempts (%d) reached: %w", auditAction, inst.RollbackAttempts, cause)
	}

	inst.Status = StatusRollingBack
	inst.RollbackAttempts++
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return inst, err
	}

	if checkpoint != nil && s.deps.BackupDest != nil {
		if err := s.restoreArchiveClean(ctx, checkpoint.ArchivePath, inst.DataDir); err != nil {
			inst.Status = StatusCrashed
			inst.DesiredState = "stopped"
			_ = s.deps.Store.UpdateInstance(ctx, inst)
			_ = s.RecordAudit(ctx, Actor{Type: ActorSystem, ID: "auto-rollback"}, inst.HostID, inst.ID, "instance.rollback", "instance", inst.ID, "error", err.Error(), nil)
			return inst, fmt.Errorf("restore checkpoint %s failed: %w (cause: %v)", checkpoint.ID, err, cause)
		}
		if !applySnapshotToInstance(inst, checkpoint.ConfigSnapshotJSON) {
			applySnapshotToInstance(inst, origSnapshot)
		}
	} else {
		applySnapshotToInstance(inst, origSnapshot)
	}

	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return inst, err
	}

	if err := s.redeployComposeLocked(ctx, inst); err != nil {
		inst.Status = StatusCrashed
		inst.DesiredState = "stopped"
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		_ = s.RecordAudit(ctx, Actor{Type: ActorSystem, ID: "auto-rollback"}, inst.HostID, inst.ID, "instance.rollback", "instance", inst.ID, "error", err.Error(), nil)
		return inst, fmt.Errorf("redeploy rollback failed: %w (cause: %v)", err, cause)
	}

	// Start restored configuration WITHOUT resetting RollbackAttempts.
	if err := s.docker().Start(ctx, inst.ID); err != nil {
		inst.Status = StatusCrashed
		inst.DesiredState = "stopped"
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		_ = s.RecordAudit(ctx, Actor{Type: ActorSystem, ID: "auto-rollback"}, inst.HostID, inst.ID, "instance.rollback", "instance", inst.ID, "error", err.Error(), nil)
		return inst, fmt.Errorf("start rollback failed: %w (cause: %v)", err, cause)
	}

	if _, rbHealthErr := s.awaitHealthy(ctx, inst); rbHealthErr != nil {
		inst.Status = StatusCrashed
		inst.DesiredState = "stopped"
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		_ = s.Notify(ctx, NotificationEvent{
			Type:       "rollback_alert",
			Severity:   SeverityCritical,
			HostID:     inst.HostID,
			InstanceID: inst.ID,
			Title:      fmt.Sprintf("Rollback failed for %s", inst.Slug),
			Message:    fmt.Sprintf("Auto-rollback for %s failed to become healthy: %v", inst.Slug, rbHealthErr),
			Diagnosis:  diag,
		})
		_ = s.RecordAudit(ctx, Actor{Type: ActorSystem, ID: "auto-rollback"}, inst.HostID, inst.ID, "instance.rollback", "instance", inst.ID, "error", rbHealthErr.Error(), nil)
		return inst, fmt.Errorf("rollback healthcheck failed: %w (cause: %v)", rbHealthErr, cause)
	}

	inst.Status = StatusRunning
	inst.DesiredState = "running"
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return inst, err
	}

	s.maybeStartLogTailer(ctx, inst)

	_ = s.Notify(ctx, NotificationEvent{
		Type:       "rollback_alert",
		Severity:   SeverityCritical,
		HostID:     inst.HostID,
		InstanceID: inst.ID,
		Title:      fmt.Sprintf("Auto-rollback triggered for %s", inst.Slug),
		Message:    fmt.Sprintf("%s failed on %s (%v); automatically rolled back to prior healthy checkpoint.", auditAction, inst.Slug, cause),
		Diagnosis:  diag,
		Fields: map[string]string{
			"slug":              inst.Slug,
			"checkpoint_id":     inst.LastCheckpointID,
			"rollback_attempts": fmt.Sprintf("%d", inst.RollbackAttempts),
		},
	})
	_ = s.RecordAudit(ctx, Actor{Type: ActorSystem, ID: "auto-rollback"}, inst.HostID, inst.ID, "instance.rollback", "instance", inst.ID, "ok",
		fmt.Sprintf("rolled back %s to checkpoint %s", inst.Slug, inst.LastCheckpointID),
		map[string]any{"checkpoint_id": inst.LastCheckpointID, "rollback_attempts": inst.RollbackAttempts},
	)

	return inst, fmt.Errorf("%s failed and rolled back to checkpoint %s: %w", auditAction, inst.LastCheckpointID, cause)
}

func (s *Service) redeployComposeLocked(ctx context.Context, inst *Instance) error {
	if s.deps.Catalog == nil || s.docker() == nil {
		return nil
	}
	ports, err := s.deps.Store.ListInstancePorts(ctx, inst.ID)
	if err != nil {
		return err
	}
	cfgMap := parseStringMap(inst.ConfigJSON)
	envMap := parseStringMap(inst.EnvJSON)
	composeYAML, err := s.deps.Catalog.RenderCompose(inst.GameID, ComposeRenderParams{
		Instance: *inst,
		Ports:    ports,
		Config:   cfgMap,
		Env:      envMap,
		PUID:     1000,
		PGID:     1000,
	})
	if err != nil {
		return err
	}
	workDir := filepath.Dir(inst.DataDir)
	if err := os.MkdirAll(inst.DataDir, 0o755); err != nil {
		return err
	}
	_, err = s.docker().Deploy(ctx, DeployRequest{
		InstanceID:  inst.ID,
		WorkDir:     workDir,
		ComposeYAML: composeYAML,
	})
	return err
}

type backupExcludeReporter interface {
	ExcludedPaths() []string
}

func (s *Service) restoreArchiveClean(ctx context.Context, archivePath, targetDir string) error {
	cleanTarget := filepath.Clean(targetDir)
	backupOld := cleanTarget + ".pre-restore-tmp"
	_ = os.RemoveAll(backupOld)

	hadExisting := false
	if _, err := os.Stat(cleanTarget); err == nil {
		if err := os.Rename(cleanTarget, backupOld); err == nil {
			hadExisting = true
		}
	}

	if err := os.MkdirAll(cleanTarget, 0o755); err != nil {
		if hadExisting {
			_ = os.Rename(backupOld, cleanTarget)
		}
		return err
	}
	_ = s.chown(cleanTarget, 1000, 1000)

	err := s.deps.BackupDest.Restore(ctx, BackupRestoreRequest{
		ArchivePath: archivePath,
		TargetDir:   cleanTarget,
		UID:         1000,
		GID:         1000,
	})
	if err != nil {
		_ = os.RemoveAll(cleanTarget)
		if hadExisting {
			_ = os.Rename(backupOld, cleanTarget)
		}
		return err
	}
	if hadExisting {
		if reporter, ok := s.deps.BackupDest.(backupExcludeReporter); ok {
			if preserveErr := s.preserveExcludedDirs(backupOld, cleanTarget, reporter.ExcludedPaths()); preserveErr != nil {
				_ = os.RemoveAll(cleanTarget)
				_ = os.Rename(backupOld, cleanTarget)
				return preserveErr
			}
		}
		_ = os.RemoveAll(backupOld)
	}
	return nil
}

// preserveExcludedDirs moves excluded runtime directories (such as Pal/Binaries, Engine, linux64)
// from the pre-restore directory back into the freshly restored target directory when they were
// omitted from the backup archive.
func (s *Service) preserveExcludedDirs(backupOld, cleanTarget string, excludedPaths []string) error {
	type movedDir struct {
		oldPath string
		newPath string
	}
	var moved []movedDir
	revert := func() {
		for i := len(moved) - 1; i >= 0; i-- {
			_ = os.Rename(moved[i].newPath, moved[i].oldPath)
		}
	}

	for _, raw := range excludedPaths {
		rel := strings.Trim(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "/")
		if rel == "" {
			continue
		}
		cleaned := filepath.Clean(filepath.FromSlash(rel))
		if cleaned == "." || cleaned == ".." || filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}

		oldPath := filepath.Join(backupOld, cleaned)
		info, err := os.Lstat(oldPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			revert()
			return fmt.Errorf("stat preserved dir %s: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}

		newPath := filepath.Join(cleanTarget, cleaned)
		if _, err := os.Lstat(newPath); err == nil {
			// The restored archive already populated this path; keep the archive copy.
			continue
		} else if !os.IsNotExist(err) {
			revert()
			return fmt.Errorf("stat target path %s: %w", rel, err)
		}

		if err := ensureOwnedDirHierarchy(cleanTarget, filepath.Dir(newPath), s.chown); err != nil {
			revert()
			return fmt.Errorf("prepare parent for preserved dir %s: %w", rel, err)
		}
		if err := os.Rename(oldPath, newPath); err != nil {
			revert()
			return fmt.Errorf("preserve excluded dir %s across restore: %w", rel, err)
		}
		moved = append(moved, movedDir{oldPath: oldPath, newPath: newPath})
	}
	return nil
}

func (s *Service) collectLogTail(ctx context.Context, instanceID string, tailLines int) []string {
	d := s.docker()
	if d == nil {
		return nil
	}
	logCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	rc, err := d.Logs(logCtx, instanceID, LogOptions{Tail: tailLines})
	if err != nil {
		return nil
	}
	defer rc.Close()

	var lines []string
	scanner := bufio.NewScanner(rc)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if len(lines) > tailLines && tailLines > 0 {
		lines = lines[len(lines)-tailLines:]
	}
	return lines
}

func (s *Service) recordCrashDiagnosis(ctx context.Context, inst *Instance, info *ContainerInfo, errMsg string) *CrashDiagnosis {
	tail := s.collectLogTail(ctx, inst.ID, 50)
	return s.recordCrashDiagnosisWithTail(ctx, inst, info, errMsg, tail)
}

func (s *Service) recordCrashDiagnosisWithTail(_ context.Context, inst *Instance, info *ContainerInfo, errMsg string, tail []string) *CrashDiagnosis {
	exitCode := 1
	oomKilled := false
	if info != nil {
		exitCode = info.ExitCode
		oomKilled = info.OOMKilled
	}
	var diag *CrashDiagnosis
	if s.deps.Translator != nil {
		diag = s.deps.Translator.Diagnose(inst.GameID, exitCode, oomKilled, tail)
	} else {
		diag = &CrashDiagnosis{
			Code:       "UNKNOWN_CRASH",
			Title:      "Server exited unexpectedly",
			Summary:    errMsg,
			Suggestion: "Inspect server logs or restore the previous checkpoint.",
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	inst.LastError = errMsg
	if raw, err := json.Marshal(diag); err == nil {
		inst.LastDiagnosisJSON = string(raw)
	}
	return diag
}

func diagCode(d *CrashDiagnosis) string {
	if d == nil {
		return ""
	}
	return d.Code
}

func sanitizeUploadFilename(filename string) (string, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(filename), "\\", "/")
	if normalized == "" || strings.ContainsRune(normalized, '\x00') {
		return "", fmt.Errorf("%w: filename is required", ErrInvalidInput)
	}
	base := path.Base(normalized)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, "/\\") {
		return "", fmt.Errorf("%w: invalid upload filename %q", ErrInvalidInput, filename)
	}
	return base, nil
}

func detectArchiveKind(filename string) (string, error) {
	lower := strings.ToLower(strings.TrimSpace(filename))
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return ".zip", nil
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return ".tar.gz", nil
	case strings.HasSuffix(lower, ".tar.zst"):
		return ".tar.zst", nil
	default:
		return "", fmt.Errorf("%w: unsupported archive format %q (expected .zip, .tar.gz, .tgz, or .tar.zst)", ErrInvalidInput, filename)
	}
}

func spoolUploadFile(dstPath string, r io.Reader, maxBytes int64) error {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create temp upload file: %w", err)
	}
	n, copyErr := io.Copy(f, io.LimitReader(r, maxBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("read upload stream: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close temp upload file: %w", closeErr)
	}
	if n > maxBytes {
		return fmt.Errorf("%w: archive upload exceeds %d bytes limit", ErrInvalidInput, maxBytes)
	}
	return nil
}

func inspectZipArchive(archivePath string, maxBytes int64) ([]string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid zip archive: %v", ErrInvalidInput, err)
	}
	defer zr.Close()

	var total uint64
	var paths []string
	for _, f := range zr.File {
		cleaned, err := validateArchiveEntryPath(f.Name, f.FileInfo().IsDir())
		if err != nil {
			return nil, err
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: symlink entry %q rejected in zip archive", ErrInvalidInput, f.Name)
		}
		if !f.FileInfo().IsDir() {
			if f.UncompressedSize64 > uint64(maxBytes)-total {
				return nil, fmt.Errorf("%w: zip archive exceeds max uncompressed size (%d bytes)", ErrInvalidInput, maxBytes)
			}
			total += f.UncompressedSize64
			paths = append(paths, cleaned)
		}
	}
	return paths, nil
}

func extractZipArchive(archivePath, targetDir, stripPrefix string, maxBytes int64, chownFn func(string, int, int) error) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("%w: invalid zip archive: %v", ErrInvalidInput, err)
	}
	defer zr.Close()

	cleanTarget, err := filepath.Abs(filepath.Clean(targetDir))
	if err != nil {
		return err
	}

	var total int64
	for _, f := range zr.File {
		cleaned, err := validateArchiveEntryPath(f.Name, f.FileInfo().IsDir())
		if err != nil {
			return err
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink entry %q rejected", ErrInvalidInput, f.Name)
		}
		cleaned, skip := stripLeadingDir(cleaned, stripPrefix)
		if skip || cleaned == "." {
			continue
		}
		dstPath := filepath.Join(cleanTarget, filepath.FromSlash(cleaned))
		rel, err := filepath.Rel(cleanTarget, dstPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: archive entry %q escapes target dir", ErrInvalidInput, f.Name)
		}

		if f.FileInfo().IsDir() {
			if err := ensureOwnedDirHierarchy(cleanTarget, dstPath, chownFn); err != nil {
				return err
			}
			continue
		}

		if err := ensureOwnedDirHierarchy(cleanTarget, filepath.Dir(dstPath), chownFn); err != nil {
			return err
		}
		if err := rejectSymlinkPath(dstPath); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		remaining := maxBytes - total
		if remaining < 0 {
			remaining = 0
		}
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = rc.Close()
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
		closeOut := out.Close()
		closeIn := rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeOut != nil {
			return closeOut
		}
		if closeIn != nil {
			return closeIn
		}
		total += n
		if total > maxBytes {
			return fmt.Errorf("%w: archive exceeds max uncompressed size (%d bytes)", ErrInvalidInput, maxBytes)
		}
		if err := chownFn(dstPath, 1000, 1000); err != nil {
			return err
		}
	}
	return nil
}

func inspectTarGzArchive(archivePath string, maxBytes int64) ([]string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gzip archive: %v", ErrInvalidInput, err)
	}
	defer gz.Close()

	tr := tar.NewReader(&boundedReader{r: gz, max: maxBytes})
	var total int64
	var paths []string

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: invalid tar entry: %v", ErrInvalidInput, err)
		}
		cleaned, err := validateTarHeaderSafe(hdr)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			if hdr.Size < 0 || hdr.Size > maxBytes-total {
				return nil, fmt.Errorf("%w: tar.gz archive exceeds max uncompressed size (%d bytes)", ErrInvalidInput, maxBytes)
			}
			total += hdr.Size
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return nil, err
			}
			paths = append(paths, cleaned)
		}
	}
	return paths, nil
}

func extractTarGzArchive(archivePath, targetDir, stripPrefix string, maxBytes int64, chownFn func(string, int, int) error) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip archive: %v", ErrInvalidInput, err)
	}
	defer gz.Close()

	cleanTarget, err := filepath.Abs(filepath.Clean(targetDir))
	if err != nil {
		return err
	}

	tr := tar.NewReader(&boundedReader{r: gz, max: maxBytes})
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: invalid tar entry: %v", ErrInvalidInput, err)
		}
		cleaned, err := validateTarHeaderSafe(hdr)
		if err != nil {
			return err
		}
		cleaned, skip := stripLeadingDir(cleaned, stripPrefix)
		if skip || cleaned == "." {
			continue
		}
		dstPath := filepath.Join(cleanTarget, filepath.FromSlash(cleaned))
		rel, err := filepath.Rel(cleanTarget, dstPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: archive entry %q escapes target dir", ErrInvalidInput, hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureOwnedDirHierarchy(cleanTarget, dstPath, chownFn); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := ensureOwnedDirHierarchy(cleanTarget, filepath.Dir(dstPath), chownFn); err != nil {
				return err
			}
			if err := rejectSymlinkPath(dstPath); err != nil {
				return err
			}
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if err := chownFn(dstPath, 1000, 1000); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateTarHeaderSafe(hdr *tar.Header) (string, error) {
	if hdr == nil {
		return "", fmt.Errorf("%w: nil tar header", ErrInvalidInput)
	}
	isDir := hdr.Typeflag == tar.TypeDir
	cleaned, err := validateArchiveEntryPath(hdr.Name, isDir)
	if err != nil {
		return "", err
	}
	switch hdr.Typeflag {
	case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		return cleaned, nil
	case tar.TypeSymlink, tar.TypeLink:
		return "", fmt.Errorf("%w: link entry %q rejected in world archive", ErrInvalidInput, hdr.Name)
	default:
		return "", fmt.Errorf("%w: unsupported tar entry type %q for %q", ErrInvalidInput, hdr.Typeflag, hdr.Name)
	}
}

func validateArchiveEntryPath(raw string, isDir bool) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("%w: invalid empty archive entry", ErrInvalidInput)
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") {
		return "", fmt.Errorf("%w: absolute path %q rejected", ErrInvalidInput, raw)
	}
	normalized := strings.ReplaceAll(raw, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal %q rejected", ErrInvalidInput, raw)
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: path traversal %q rejected", ErrInvalidInput, raw)
	}
	if cleaned == "." && !isDir {
		return "", fmt.Errorf("%w: invalid file entry %q", ErrInvalidInput, raw)
	}
	return cleaned, nil
}

func rejectSymlinkPath(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing to write through symlink %q", ErrInvalidInput, path)
	}
	return nil
}

func ensureOwnedDirHierarchy(root, dir string, chownFn func(string, int, int) error) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: directory %q escapes target", ErrInvalidInput, dir)
	}
	if rel == "." {
		return nil
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: refusing to traverse symlink %q", ErrInvalidInput, cur)
			}
			if !info.IsDir() {
				return fmt.Errorf("%w: %q exists and is not a directory", ErrInvalidInput, cur)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
		} else {
			return err
		}
		if err := chownFn(cur, 1000, 1000); err != nil {
			return err
		}
	}
	return nil
}

func collectRelativeFilePaths(root string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	return paths, err
}

func copyDirContents(srcDir, dstDir string, chownFn func(string, int, int) error) error {
	cleanDst, err := filepath.Abs(filepath.Clean(dstDir))
	if err != nil {
		return err
	}
	return filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(cleanDst, rel)
		if d.IsDir() {
			return ensureOwnedDirHierarchy(cleanDst, target, chownFn)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q rejected", ErrInvalidInput, rel)
		}
		if err := ensureOwnedDirHierarchy(cleanDst, filepath.Dir(target), chownFn); err != nil {
			return err
		}
		if err := rejectSymlinkPath(target); err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeOut := out.Close()
		closeIn := in.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeOut != nil {
			return closeOut
		}
		if closeIn != nil {
			return closeIn
		}
		return chownFn(target, 1000, 1000)
	})
}

type boundedReader struct {
	r    io.Reader
	read int64
	max  int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.read >= b.max {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("%w: archive exceeds max uncompressed size (%d bytes)", ErrInvalidInput, b.max)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	rem := b.max - b.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	return n, err
}

// detectSingleLeadingDir returns the shared top-level directory prefix if every
// archive file path is nested inside that single directory (e.g. "myworld/level.dat"),
// or "" if any file is at the archive root or multiple top-level directories exist.
func detectSingleLeadingDir(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	var prefix string
	for _, raw := range paths {
		cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
		cleaned = strings.TrimPrefix(cleaned, "./")
		if cleaned == "" || cleaned == "." || cleaned == "/" {
			continue
		}
		idx := strings.IndexByte(cleaned, '/')
		if idx <= 0 {
			return ""
		}
		top := cleaned[:idx]
		if prefix == "" {
			prefix = top
		} else if top != prefix {
			return ""
		}
	}
	return prefix
}

func stripLeadingDir(cleaned, stripPrefix string) (string, bool) {
	if stripPrefix == "" {
		return cleaned, false
	}
	if cleaned == stripPrefix {
		return "", true
	}
	if strings.HasPrefix(cleaned, stripPrefix+"/") {
		stripped := strings.TrimPrefix(cleaned, stripPrefix+"/")
		if stripped == "" || stripped == "." {
			return "", true
		}
		return stripped, false
	}
	return cleaned, false
}

func rejectSymlinksInDir(dir string) error {
	if err := rejectSymlinkPath(dir); err != nil {
		return err
	}
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing to overwrite pre-existing symlink %q", ErrInvalidInput, p)
		}
		return nil
	})
}

func cleanDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// updatePalworldDedicatedServerName updates or creates
// <dataDir>/Pal/Saved/Config/LinuxServer/GameUserSettings.ini setting
// DedicatedServerName=<worldName> under [/Script/Pal.PalGameLocalSettings].
func updatePalworldDedicatedServerName(dataDir, worldName string, chownFn func(string, int, int) error) error {
	configDir := filepath.Join(dataDir, "Pal", "Saved", "Config", "LinuxServer")
	if err := ensureOwnedDirHierarchy(dataDir, configDir, chownFn); err != nil {
		return err
	}
	iniPath := filepath.Join(configDir, "GameUserSettings.ini")
	if err := rejectSymlinkPath(iniPath); err != nil {
		return err
	}

	const sectionHeader = "[/Script/Pal.PalGameLocalSettings]"
	keyLine := "DedicatedServerName=" + worldName

	var out string
	raw, err := os.ReadFile(iniPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		out = sectionHeader + "\n" + keyLine + "\n"
	} else {
		content := strings.ReplaceAll(string(raw), "\r\n", "\n")
		lines := strings.Split(content, "\n")
		replaced := false
		sectionIdx := -1
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.EqualFold(trimmed, sectionHeader) {
				sectionIdx = i
			}
			if idx := strings.IndexByte(trimmed, '='); idx > 0 && strings.EqualFold(strings.TrimSpace(trimmed[:idx]), "DedicatedServerName") {
				lines[i] = keyLine
				replaced = true
			}
		}
		if replaced {
			out = strings.Join(lines, "\n")
		} else if sectionIdx >= 0 {
			updated := make([]string, 0, len(lines)+1)
			updated = append(updated, lines[:sectionIdx+1]...)
			updated = append(updated, keyLine)
			updated = append(updated, lines[sectionIdx+1:]...)
			out = strings.Join(updated, "\n")
		} else {
			trimmed := strings.TrimRight(content, "\n")
			if trimmed == "" {
				out = sectionHeader + "\n" + keyLine + "\n"
			} else {
				out = trimmed + "\n\n" + sectionHeader + "\n" + keyLine + "\n"
			}
		}
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
	}

	if err := os.WriteFile(iniPath, []byte(out), 0o644); err != nil {
		return err
	}
	return chownFn(iniPath, 1000, 1000)
}
