package core

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultIdlePollEvery   = 30 * time.Second
	defaultUpdatePollEvery = 30 * time.Minute
	defaultDiskPollEvery   = 5 * time.Minute
	defaultDiskWarnPercent = 85.0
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
// apply_update_when_empty, and disk headroom monitoring until ctx is cancelled.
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

	for {
		select {
		case <-ctx.Done():
			return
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
