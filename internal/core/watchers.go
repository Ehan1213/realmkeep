package core

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultIdlePollEvery   = 30 * time.Second
	defaultUpdatePollEvery = 30 * time.Minute
	defaultDiskPollEvery   = 5 * time.Minute
	defaultDiskWarnPercent = 85.0
	defaultBackupPollEvery = 1 * time.Minute
	defaultBackupHour      = 4
)

// CheckUpdates checks upstream versions for all instances on hostID (or all hosts if empty),
// updates instance update flags in SQLite, and emits update_available notifications on new updates.
func (s *Service) CheckUpdates(ctx context.Context, hostID string) ([]InstanceUpdateResult, error) {
	if s.deps.UpdateChecker == nil {
		return nil, fmt.Errorf("%w: update checker not configured", ErrNotImplemented)
	}

	instances, err := s.deps.Store.ListInstances(ctx, hostID)
	if err != nil {
		return nil, err
	}

	results := make([]InstanceUpdateResult, 0, len(instances))
	for _, inst := range instances {
		if ctx.Err() != nil {
			return results, ctx.Err()
		}

		var steamAppID string
		var updateMode string
		if s.deps.Catalog != nil {
			if m, err := s.deps.Catalog.GetGame(inst.GameID); err == nil && m != nil {
				steamAppID = m.SteamAppID
				updateMode = m.UpdateMode
			}
		}
		if updateMode == "none" {
			continue
		}

		cfg := parseStringMap(inst.ConfigJSON)
		env := parseStringMap(inst.EnvJSON)
		if steamAppID == "" {
			steamAppID = firstNonEmpty(cfg["SIM_APP_ID"], env["SIM_APP_ID"])
		}

		channel := "public"
		if inst.GameID == "minecraft" {
			channel = firstNonEmpty(cfg["TYPE"], env["TYPE"], "PAPER")
		}
		currentVersion := strings.TrimSpace(firstNonEmpty(inst.CurrentVersion, cfg["VERSION"], env["VERSION"]))

		status, err := s.deps.UpdateChecker.CheckUpdate(ctx, UpdateTarget{
			InstanceID:     inst.ID,
			GameID:         inst.GameID,
			DataDir:        inst.DataDir,
			CurrentVersion: currentVersion,
			SteamAppID:     steamAppID,
			Channel:        channel,
		})
		if err != nil || status == nil {
			continue
		}

		mu := s.hostLock(inst.HostID)
		mu.Lock()
		fresh, getErr := s.deps.Store.GetInstance(ctx, inst.ID)
		if getErr != nil {
			mu.Unlock()
			continue
		}
		wasAvailable := fresh.UpdateAvailable
		if fresh.CurrentVersion == "" && status.CurrentVersion != "" {
			fresh.CurrentVersion = status.CurrentVersion
		}
		fresh.AvailableVersion = status.LatestVersion
		fresh.UpdateAvailable = status.UpdateAvailable
		updErr := s.deps.Store.UpdateInstance(ctx, fresh)
		mu.Unlock()
		if updErr != nil {
			continue
		}

		if status.UpdateAvailable && !wasAvailable {
			_ = s.Notify(ctx, NotificationEvent{
				Type:       "update_available",
				Severity:   SeverityInfo,
				HostID:     inst.HostID,
				InstanceID: inst.ID,
				Title:      fmt.Sprintf("Update available for %s", inst.Slug),
				Message:    fmt.Sprintf("%s has an update available (%s -> %s).", inst.Slug, status.CurrentVersion, status.LatestVersion),
				Fields: map[string]string{
					"slug":            inst.Slug,
					"current_version": status.CurrentVersion,
					"latest_version":  status.LatestVersion,
				},
			})
		}

		results = append(results, InstanceUpdateResult{
			InstanceID: inst.ID,
			Slug:       inst.Slug,
			Status:     *status,
		})
	}

	return results, nil
}

// ReconcileAutoStart inspects all instances on boot to clear any stale RAM-consuming
// statuses when containers are not actually running, then sequentially reconciles
// auto_start=true instances through StartInstance (enforcing RAM pre-flight limits)
// and re-attaches log tailers for genuinely running log-parser instances.
func (s *Service) ReconcileAutoStart(ctx context.Context) error {
	instances, err := s.deps.Store.ListInstances(ctx, "")
	if err != nil {
		return err
	}

	// Pass 1: Clear stale running/starting/updating/rolling_back statuses when Docker
	// reports the container is not running (e.g., after an abrupt host reboot).
	if d := s.docker(); d != nil {
		for i := range instances {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			inst := &instances[i]
			if !isRAMConsumingStatus(inst.Status) {
				continue
			}
			info, inspectErr := d.Inspect(ctx, inst.ID)
			if inspectErr != nil || info == nil || info.State != "running" {
				mu := s.hostLock(inst.HostID)
				mu.Lock()
				if fresh, getErr := s.deps.Store.GetInstance(ctx, inst.ID); getErr == nil && isRAMConsumingStatus(fresh.Status) {
					fresh.Status = StatusStopped
					fresh.DesiredState = "stopped"
					if updErr := s.deps.Store.UpdateInstance(ctx, fresh); updErr == nil {
						*inst = *fresh
					}
				}
				mu.Unlock()
			}
		}
	}

	// Pass 2: Sequentially start auto_start=true instances and attach log tailers.
	systemActor := Actor{Type: ActorSystem, ID: "auto-start"}
	for _, inst := range instances {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if inst.Status == StatusRunning {
			s.maybeStartLogTailer(ctx, &inst)
			continue
		}

		if !inst.AutoStart {
			continue
		}

		if _, err := s.StartInstance(ctx, systemActor, inst.ID); err != nil {
			_ = s.RecordAudit(ctx, systemActor, inst.HostID, inst.ID, "instance.auto_start", "instance", inst.ID, "error",
				fmt.Sprintf("auto-start skipped for %s: %v", inst.Slug, err), nil,
			)
		}
	}
	return nil
}

// StartWatchers launches background loops for idle auto-stop, periodic update checks /
// apply_update_when_empty, disk headroom monitoring, and automated scheduled daily backups
// until ctx is cancelled.
func (s *Service) StartWatchers(ctx context.Context) {
	idleEvery := s.deps.IdlePollEvery
	if idleEvery <= 0 {
		idleEvery = defaultIdlePollEvery
	}

	updateEvery := s.deps.UpdatePollEvery
	if updateEvery <= 0 {
		updateEvery = defaultUpdatePollEvery
	}

	diskEvery := defaultDiskPollEvery
	if s.deps.IdlePollEvery > 0 {
		diskEvery = s.deps.IdlePollEvery
	}

	go s.runIdleWatcher(ctx, idleEvery)
	go s.runUpdateWatcher(ctx, updateEvery)
	go s.runDiskWatcher(ctx, diskEvery)
	go s.runBackupWatcher(ctx, defaultBackupPollEvery)
	go func() {
		<-ctx.Done()
		s.stopAllLogTailers()
	}()
}

func (s *Service) runIdleWatcher(ctx context.Context, pollEvery time.Duration) {
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()

	idleSince := make(map[string]time.Time)
	idleActor := Actor{Type: ActorSystem, ID: "idle-watcher"}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			instances, err := s.deps.Store.ListInstances(ctx, "")
			if err != nil {
				continue
			}

			now := s.now()
			seen := make(map[string]bool, len(instances))
			for _, inst := range instances {
				seen[inst.ID] = true
				if inst.Status != StatusRunning || inst.IdleTimeoutMin <= 0 {
					delete(idleSince, inst.ID)
					continue
				}
				if s.deps.Query == nil {
					continue
				}
				ps, err := s.queryInstancePlayers(ctx, &inst)
				if err != nil || ps == nil || ps.Online > 0 {
					delete(idleSince, inst.ID)
					continue
				}

				t0, ok := idleSince[inst.ID]
				if !ok {
					idleSince[inst.ID] = now
					continue
				}
				if now.Sub(t0) >= time.Duration(inst.IdleTimeoutMin)*time.Minute {
					if stopErr := s.StopInstance(ctx, idleActor, inst.ID, false); stopErr == nil {
						delete(idleSince, inst.ID)
					}
				}
			}

			for id := range idleSince {
				if !seen[id] {
					delete(idleSince, id)
				}
			}
		}
	}
}

func (s *Service) runUpdateWatcher(ctx context.Context, pollEvery time.Duration) {
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()

	updateActor := Actor{Type: ActorSystem, ID: "update-watcher"}

	// Trigger an initial non-blocking update check shortly after daemon boot
	// without duplicating the first tick when pollEvery is already short (e.g. tests).
	const bootUpdateCheckDelay = 5 * time.Second
	var initCh <-chan time.Time
	if pollEvery > bootUpdateCheckDelay {
		initTimer := time.NewTimer(bootUpdateCheckDelay)
		defer initTimer.Stop()
		initCh = initTimer.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-initCh:
			initCh = nil
			if s.deps.UpdateChecker != nil {
				_, _ = s.CheckUpdates(ctx, "")
			}
		case <-ticker.C:
			if s.deps.UpdateChecker != nil {
				_, _ = s.CheckUpdates(ctx, "")
			}

			instances, err := s.deps.Store.ListInstances(ctx, "")
			if err != nil {
				continue
			}
			for _, inst := range instances {
				if ctx.Err() != nil {
					return
				}
				if !inst.UpdateAvailable || !inst.ApplyUpdateWhenEmpty {
					continue
				}
				if inst.Status == StatusRunning {
					if s.deps.Query == nil {
						continue
					}
					ps, err := s.queryInstancePlayers(ctx, &inst)
					if err != nil || ps == nil || ps.Online > 0 {
						continue
					}
				}
				_, _ = s.UpdateInstance(ctx, updateActor, inst.ID)
			}
		}
	}
}

func (s *Service) runDiskWatcher(ctx context.Context, pollEvery time.Duration) {
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()

	warned := make(map[string]bool)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			warnPct := defaultDiskWarnPercent
			if st, err := s.deps.Store.GetSetting(ctx, "disk.warn_percent"); err == nil && st != nil {
				if v, err := strconv.ParseFloat(strings.TrimSpace(st.Value), 64); err == nil && v > 0 && v <= 100 {
					warnPct = v
				}
			}

			hosts, err := s.deps.Store.ListHosts(ctx)
			if err != nil {
				continue
			}

			for _, host := range hosts {
				seenPaths := make(map[string]bool)
				for _, rawPath := range []string{host.DataPath, host.BackupPath} {
					p := strings.TrimSpace(rawPath)
					if p == "" {
						continue
					}
					clean := filepath.Clean(p)
					if seenPaths[clean] {
						continue
					}
					seenPaths[clean] = true

					total, free, err := s.diskSpace(clean)
					if err != nil || total == 0 {
						continue
					}

					usedPct := (1.0 - float64(free)/float64(total)) * 100.0
					key := host.ID + ":" + clean

					if usedPct >= warnPct {
						if !warned[key] {
							warned[key] = true
							_ = s.Notify(ctx, NotificationEvent{
								Type:     "disk_warning",
								Severity: SeverityWarning,
								HostID:   host.ID,
								Title:    fmt.Sprintf("Disk headroom warning on %s", host.Name),
								Message:  fmt.Sprintf("Volume %s is %.1f%% full (threshold %.0f%%).", clean, usedPct, warnPct),
								Fields: map[string]string{
									"path":         clean,
									"used_percent": fmt.Sprintf("%.1f", usedPct),
									"warn_percent": fmt.Sprintf("%.0f", warnPct),
								},
							})
						}
					} else {
						warned[key] = false
					}
				}
			}
		}
	}
}

func (s *Service) runBackupWatcher(ctx context.Context, pollEvery time.Duration) {
	if pollEvery <= 0 {
		pollEvery = defaultBackupPollEvery
	}
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.RunScheduledBackupsOnce(ctx); err != nil && ctx.Err() == nil {
				log.Printf("backup-watcher: scheduled backup pass failed: %v", err)
			}
		}
	}
}

// RunScheduledBackupsOnce evaluates the daily backup schedule settings and, if due for
// the current day, creates a scheduled backup for each instance whose DataDir exists on disk.
func (s *Service) RunScheduledBackupsOnce(ctx context.Context) error {
	if s.deps.BackupDest == nil {
		return nil
	}

	// backup.schedule_enabled defaults to "true" when empty/unset; only disabled on explicit "false" / "0".
	if st, err := s.deps.Store.GetSetting(ctx, "backup.schedule_enabled"); err == nil && st != nil {
		v := strings.ToLower(strings.TrimSpace(st.Value))
		if v == "false" || v == "0" {
			return nil
		}
	}

	// backup.schedule_hour defaults to 4 (04:00 local time), valid 0..23.
	scheduleHour := defaultBackupHour
	if st, err := s.deps.Store.GetSetting(ctx, "backup.schedule_hour"); err == nil && st != nil {
		if v, convErr := strconv.Atoi(strings.TrimSpace(st.Value)); convErr == nil && v >= 0 && v <= 23 {
			scheduleHour = v
		}
	}

	now := s.now()
	if now.Hour() < scheduleHour {
		return nil
	}

	today := now.Format("2006-01-02")
	if st, err := s.deps.Store.GetSetting(ctx, "backup.last_scheduled_date"); err == nil && st != nil {
		if strings.TrimSpace(st.Value) == today {
			return nil
		}
	}

	retentionOverride := 0
	if st, err := s.deps.Store.GetSetting(ctx, "backup.retention_count"); err == nil && st != nil {
		if v, convErr := strconv.Atoi(strings.TrimSpace(st.Value)); convErr == nil && v > 0 {
			retentionOverride = v
		}
	}

	instances, err := s.deps.Store.ListInstances(ctx, "")
	if err != nil {
		return err
	}

	backupActor := Actor{Type: ActorSystem, ID: "backup-watcher"}
	for _, inst := range instances {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.TrimSpace(inst.DataDir) == "" {
			continue
		}
		if _, statErr := os.Stat(inst.DataDir); statErr != nil {
			continue
		}

		if _, bkpErr := s.BackupInstance(ctx, backupActor, inst.ID, BackupKindScheduled, "daily"); bkpErr != nil {
			log.Printf("backup-watcher: scheduled backup failed for %s (%s): %v", inst.Slug, inst.ID, bkpErr)
			continue
		}

		if retentionOverride > 0 {
			s.pruneBackupsToLimit(ctx, &inst, retentionOverride)
		}
	}

	return s.deps.Store.SetSetting(ctx, Setting{
		Key:   "backup.last_scheduled_date",
		Value: today,
	})
}

func (s *Service) pruneBackupsToLimit(ctx context.Context, inst *Instance, keepLast int) {
	if s.deps.BackupDest == nil || keepLast <= 0 {
		return
	}
	backups, err := s.deps.Store.ListBackups(ctx, inst.ID)
	if err != nil {
		return
	}
	var nonPinned []Backup
	for _, b := range backups {
		if b.ID == inst.LastCheckpointID {
			continue
		}
		tag := strings.ToLower(strings.TrimSpace(b.Tag))
		if tag == "pinned" || strings.HasPrefix(tag, "pinned-") || strings.HasPrefix(tag, "pinned:") {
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
		return
	}
	for _, b := range nonPinned[keepLast:] {
		if b.ArchivePath != "" {
			_ = s.deps.BackupDest.Delete(ctx, b.ArchivePath)
		}
		_ = s.deps.Store.DeleteBackup(ctx, b.ID)
	}
}
