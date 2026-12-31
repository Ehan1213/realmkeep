package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultStartupTimeout  = 180 * time.Second
	defaultHealthPollEvery = 1 * time.Second
	defaultBackupRetention = 10
	defaultStopTimeout     = 30 * time.Second
)

type instanceSnapshot struct {
	Config      map[string]string `json:"config"`
	Env         map[string]string `json:"env"`
	Image       string            `json:"image"`
	ImageDigest string            `json:"image_digest"`
}

// DeployInstance validates the game manifest and config, allocates ports, writes compose.yml,
// prepares the data directory with UID/GID 1000, deploys via Docker, and optionally starts the instance.
func (s *Service) DeployInstance(ctx context.Context, actor Actor, req DeployInstanceRequest) (*Instance, []PortAllocation, error) {
	if strings.TrimSpace(req.HostID) == "" || strings.TrimSpace(req.Slug) == "" || strings.TrimSpace(req.GameID) == "" {
		return nil, nil, fmt.Errorf("%w: host_id, slug, and game_id are required", ErrInvalidInput)
	}
	if !isValidSlug(req.Slug) {
		return nil, nil, fmt.Errorf("%w: invalid instance slug %q", ErrInvalidInput, req.Slug)
	}
	if s.deps.Catalog == nil {
		return nil, nil, fmt.Errorf("%w: catalog provider not configured", ErrNotImplemented)
	}
	if s.docker() == nil {
		return nil, nil, fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}

	host, err := s.deps.Store.GetHost(ctx, req.HostID)
	if err != nil {
		return nil, nil, err
	}
	manifest, err := s.deps.Catalog.GetGame(req.GameID)
	if err != nil {
		return nil, nil, err
	}
	if err := s.deps.Catalog.ValidateConfig(req.GameID, req.Config); err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, "", "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, err
	}

	baseDataPath := strings.TrimSpace(host.DataPath)
	if baseDataPath == "" {
		baseDataPath = "/srv/realmkeep/games"
	}
	if err := s.checkDiskHeadroom(ctx, baseDataPath); err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, "", "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, err
	}

	inst, allocs, err := s.deployInstanceLocked(ctx, actor, req, host, manifest, baseDataPath)
	if err != nil {
		return nil, nil, err
	}

	if req.StartAfterDeploy {
		res, startErr := s.StartInstance(ctx, actor, inst.ID)
		if fresh, getErr := s.deps.Store.GetInstance(ctx, inst.ID); getErr == nil {
			inst = fresh
		} else if res != nil && res.Instance != nil {
			inst = res.Instance
		}
		if startErr != nil {
			return inst, allocs, startErr
		}
	}

	return inst, allocs, nil
}

func (s *Service) deployInstanceLocked(
	ctx context.Context,
	actor Actor,
	req DeployInstanceRequest,
	_ *Host,
	manifest *GameManifest,
	baseDataPath string,
) (*Instance, []PortAllocation, error) {
	mu := s.hostLock(req.HostID)
	mu.Lock()
	defer mu.Unlock()

	if _, err := s.deps.Store.GetInstanceBySlug(ctx, req.HostID, req.Slug); err == nil {
		return nil, nil, fmt.Errorf("%w: instance slug %q already exists on host %q", ErrConflict, req.Slug, req.HostID)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, nil, err
	}

	existingPorts, err := s.deps.Store.ListPorts(ctx, req.HostID)
	if err != nil {
		return nil, nil, err
	}

	instID := newID("inst")
	isCustom := strings.EqualFold(strings.TrimSpace(manifest.ID), "custom") ||
		(strings.TrimSpace(manifest.Image) == "" && strings.TrimSpace(req.Config["IMAGE"]) != "")

	image := strings.TrimSpace(manifest.Image)
	if isCustom {
		customImage := strings.TrimSpace(req.Config["IMAGE"])
		if customImage == "" {
			err := fmt.Errorf("%w: config field \"IMAGE\" is required for %s", ErrInvalidInput, manifest.ID)
			_ = s.RecordAudit(ctx, actor, req.HostID, "", "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
			return nil, nil, err
		}
		image = customImage
	}

	manifestForPorts := manifest
	if len(manifest.Ports) == 0 && strings.TrimSpace(req.Config["PORTS"]) != "" {
		customSpecs, parseErr := parseCustomPortSpecs(req.Config["PORTS"])
		if parseErr != nil {
			_ = s.RecordAudit(ctx, actor, req.HostID, "", "instance.deploy", "instance", req.Slug, "error", parseErr.Error(), nil)
			return nil, nil, parseErr
		}
		cp := *manifest
		cp.Ports = customSpecs
		manifestForPorts = &cp
	}

	allocs, err := allocatePortsForManifest(req.HostID, instID, manifestForPorts, existingPorts, req.PortOverrides)
	if err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, "", "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, err
	}

	ramReserve := req.RAMReservationMB
	if ramReserve <= 0 {
		ramReserve = manifest.RAMFormula.BaseMB
		if ramReserve <= 0 {
			ramReserve = 512
		}
	}
	ramLimit := req.RAMLimitMB
	if ramLimit <= 0 {
		ramLimit = manifest.RAMFormula.RecommendedMB
		if ramLimit < ramReserve {
			ramLimit = ramReserve
		}
	}
	cpuLimit := req.CPULimit
	if cpuLimit <= 0 {
		cpuLimit = 2.0
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = req.Slug
	}

	workDir := filepath.Join(baseDataPath, req.Slug)
	dataDir := filepath.Join(workDir, "data")

	cfgMap := cloneStringMap(req.Config)
	envMap := cloneStringMap(req.Env)
	cfgJSON, err := marshalStringMap(cfgMap)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal config: %w", err)
	}
	envJSON, err := marshalStringMap(envMap)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal env: %w", err)
	}

	inst := &Instance{
		ID:               instID,
		HostID:           req.HostID,
		Slug:             req.Slug,
		GameID:           req.GameID,
		DisplayName:      displayName,
		Image:            image,
		Status:           StatusStopped,
		DesiredState:     "stopped",
		AutoStart:        req.AutoStart,
		RAMReservationMB: ramReserve,
		RAMLimitMB:       ramLimit,
		CPULimit:         cpuLimit,
		IdleTimeoutMin:   req.IdleTimeoutMin,
		DataDir:          dataDir,
		ConfigJSON:       cfgJSON,
		EnvJSON:          envJSON,
		CurrentVersion:   strings.TrimSpace(firstNonEmpty(cfgMap["VERSION"], envMap["VERSION"])),
	}

	if err := s.deps.Store.CreateInstance(ctx, inst); err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, err
	}

	cleanupSQLite := true
	defer func() {
		if cleanupSQLite {
			_ = s.deps.Store.ReleaseInstancePorts(ctx, inst.ID)
			_ = s.deps.Store.DeleteInstance(ctx, inst.ID)
		}
	}()

	for i := range allocs {
		if err := s.deps.Store.AllocatePort(ctx, &allocs[i]); err != nil {
			_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
			return nil, nil, err
		}
	}

	composeYAML, err := s.deps.Catalog.RenderCompose(req.GameID, ComposeRenderParams{
		Instance: *inst,
		Ports:    allocs,
		Config:   cfgMap,
		Env:      envMap,
		PUID:     1000,
		PGID:     1000,
	})
	if err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, err
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, fmt.Errorf("create instance data dir: %w", err)
	}
	if err := s.chown(workDir, 1000, 1000); err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, fmt.Errorf("chown instance workdir: %w", err)
	}
	if err := s.chown(dataDir, 1000, 1000); err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, fmt.Errorf("chown instance data dir: %w", err)
	}

	info, err := s.docker().Deploy(ctx, DeployRequest{
		InstanceID:  inst.ID,
		WorkDir:     workDir,
		ComposeYAML: composeYAML,
	})
	if err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
		return nil, nil, err
	}

	if info != nil && info.ImageDigest != "" {
		inst.ImageDigest = info.ImageDigest
		if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
			_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", req.Slug, "error", err.Error(), nil)
			return nil, nil, err
		}
	}

	cleanupSQLite = false
	_ = s.RecordAudit(ctx, actor, req.HostID, inst.ID, "instance.deploy", "instance", inst.ID, "ok", fmt.Sprintf("deployed %s (%s)", inst.Slug, inst.GameID), map[string]any{
		"game_id": inst.GameID,
		"slug":    inst.Slug,
		"ports":   len(allocs),
	})
	return inst, allocs, nil
}

// StartInstance serializes host RAM pre-flight checks, evicts 0-player servers if needed,
// starts the container, awaits startup health, resets RollbackAttempts, and starts log tailing.
func (s *Service) StartInstance(ctx context.Context, actor Actor, instanceID string) (*StartResult, error) {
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

	evictedSlugs, reclaimedMB, err := s.preFlightRAMLocked(ctx, actor, inst)
	if err != nil {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.start", "instance", inst.ID, "error", err.Error(), nil)
		return nil, err
	}

	if err := s.startAndAwaitHealthyLocked(ctx, inst, true); err != nil {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.start", "instance", inst.ID, "error", err.Error(), nil)
		return nil, err
	}

	_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.start", "instance", inst.ID, "ok", fmt.Sprintf("started %s", inst.Slug), map[string]any{
		"evicted_slugs":    evictedSlugs,
		"reclaimed_ram_mb": reclaimedMB,
	})

	return &StartResult{
		Instance:       inst,
		EvictedSlugs:   evictedSlugs,
		ReclaimedRAMMB: reclaimedMB,
	}, nil
}

func (s *Service) preFlightRAMLocked(ctx context.Context, actor Actor, target *Instance) ([]string, int64, error) {
	host, err := s.deps.Store.GetHost(ctx, target.HostID)
	if err != nil {
		return nil, 0, err
	}
	if host.RAMTotalMB <= 0 {
		return nil, 0, nil
	}

	usableRAM := s.computeUsableRAM(host)
	instances, err := s.deps.Store.ListInstances(ctx, target.HostID)
	if err != nil {
		return nil, 0, err
	}

	var usedRAM int64
	var running []Instance
	for _, other := range instances {
		if other.ID == target.ID {
			continue
		}
		if isRAMConsumingStatus(other.Status) {
			usedRAM += other.RAMReservationMB
			running = append(running, other)
		}
	}

	availRAM := usableRAM - usedRAM
	neededRAM := target.RAMReservationMB
	if availRAM >= neededRAM {
		return nil, 0, nil
	}

	type runningInfo struct {
		inst          Instance
		onlinePlayers int
		knownZero     bool
	}

	infos := make([]runningInfo, 0, len(running))
	var evictable []runningInfo
	for _, other := range running {
		online := -1
		knownZero := false
		if s.deps.Query != nil {
			ps, qErr := s.queryInstancePlayers(ctx, &other)
			if qErr == nil && ps != nil {
				online = ps.Online
				if ps.Online == 0 {
					knownZero = true
				}
			}
		}
		ri := runningInfo{
			inst:          other,
			onlinePlayers: online,
			knownZero:     knownZero,
		}
		infos = append(infos, ri)
		if knownZero {
			evictable = append(evictable, ri)
		}
	}

	// Evict longest-idle / lowest-RAM 0-player servers first.
	sort.SliceStable(evictable, func(i, j int) bool {
		if !evictable[i].inst.UpdatedAt.Equal(evictable[j].inst.UpdatedAt) {
			return evictable[i].inst.UpdatedAt.Before(evictable[j].inst.UpdatedAt)
		}
		return evictable[i].inst.RAMReservationMB < evictable[j].inst.RAMReservationMB
	})

	var evictedSlugs []string
	var reclaimedMB int64
	evictedIDs := make(map[string]bool)

	for _, candidate := range evictable {
		if availRAM >= neededRAM {
			break
		}
		other := candidate.inst
		if err := s.evictInstanceLocked(ctx, actor, &other); err != nil {
			continue
		}
		evictedIDs[other.ID] = true
		evictedSlugs = append(evictedSlugs, other.Slug)
		reclaimedMB += other.RAMReservationMB
		availRAM += other.RAMReservationMB
	}

	if availRAM >= neededRAM {
		return evictedSlugs, reclaimedMB, nil
	}

	var active []RAMBreakdownItem
	for _, ri := range infos {
		if evictedIDs[ri.inst.ID] {
			continue
		}
		players := ri.onlinePlayers
		if players < 0 {
			players = 0
		}
		active = append(active, RAMBreakdownItem{
			InstanceID:       ri.inst.ID,
			Slug:             ri.inst.Slug,
			RAMReservationMB: ri.inst.RAMReservationMB,
			OnlinePlayers:    players,
		})
	}

	return evictedSlugs, reclaimedMB, &RAMInsufficientError{
		NeededMB:    neededRAM,
		AvailableMB: availRAM,
		Active:      active,
	}
}

func (s *Service) computeUsableRAM(host *Host) int64 {
	if s.deps.Profiler != nil {
		rec, err := s.deps.Profiler.Recommend(&HostProfile{
			Hostname:    host.Hostname,
			OSVersion:   host.OSVersion,
			CPUModel:    host.CPUModel,
			CPUCores:    host.CPUCores,
			RAMTotalMB:  host.RAMTotalMB,
			SwapTotalMB: host.SwapTotalMB,
		})
		if err == nil && rec != nil {
			return rec.UsableGameRAMMB
		}
	}
	osReserve := int64(2048)
	if host.RAMTotalMB <= 8192 {
		osReserve = 1536
	}
	usable := host.RAMTotalMB - osReserve
	if usable < 0 {
		return 0
	}
	return usable
}

func (s *Service) evictInstanceLocked(ctx context.Context, actor Actor, inst *Instance) error {
	s.stopLogTailer(inst.ID)
	s.resetPlayerTracker(inst.ID)

	preHooksRan := s.runPreBackupHooks(ctx, inst)
	stopped := false
	if preHooksRan {
		defer func() {
			if !stopped {
				s.runPostBackupHooks(ctx, inst)
			}
		}()
	}

	if err := s.docker().Stop(ctx, inst.ID, defaultStopTimeout); err != nil {
		return err
	}
	stopped = true

	if s.deps.BackupDest != nil && inst.DataDir != "" {
		if _, err := os.Stat(inst.DataDir); err == nil {
			_, _ = s.createBackupRecord(ctx, inst, BackupKindPreStop, "pre-evict", "pre-eviction checkpoint")
		}
	}

	inst.Status = StatusStopped
	inst.DesiredState = "stopped"
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return err
	}

	_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.evict", "instance", inst.ID, "ok",
		fmt.Sprintf("evicted idle 0-player instance %s to reclaim %d MB RAM", inst.Slug, inst.RAMReservationMB),
		map[string]any{"reclaimed_mb": inst.RAMReservationMB},
	)
	return nil
}

func (s *Service) startAndAwaitHealthyLocked(ctx context.Context, inst *Instance, resetRollback bool) error {
	inst.Status = StatusStarting
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return err
	}

	if err := s.docker().Start(ctx, inst.ID); err != nil {
		_ = s.recordCrashDiagnosis(ctx, inst, nil, err.Error())
		inst.Status = StatusCrashed
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		return err
	}

	info, err := s.awaitHealthy(ctx, inst)
	if err != nil {
		_ = s.recordCrashDiagnosis(ctx, inst, info, err.Error())
		inst.Status = StatusCrashed
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		return err
	}

	inst.Status = StatusRunning
	inst.DesiredState = "running"
	inst.LastError = ""
	inst.LastDiagnosisJSON = ""
	if resetRollback {
		inst.RollbackAttempts = 0
	}
	if info != nil && info.ImageDigest != "" {
		inst.ImageDigest = info.ImageDigest
	}
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return err
	}

	s.maybeStartLogTailer(ctx, inst)
	return nil
}

func (s *Service) awaitHealthy(ctx context.Context, inst *Instance) (*ContainerInfo, error) {
	timeout := s.startupTimeout(inst.GameID)
	pollEvery := s.deps.HealthPollEvery
	if pollEvery <= 0 {
		pollEvery = defaultHealthPollEvery
	}

	deadline := time.Now().Add(timeout)
	var lastInfo *ContainerInfo

	for {
		info, err := s.docker().Inspect(ctx, inst.ID)
		if err == nil && info != nil {
			lastInfo = info
			if info.State == "exited" || info.State == "dead" {
				if info.ExitCode != 0 || info.OOMKilled {
					return info, fmt.Errorf("container crashed during startup (state=%s exit=%d oom=%t)", info.State, info.ExitCode, info.OOMKilled)
				}
				return info, fmt.Errorf("container exited unexpectedly during startup (state=%s exit=%d)", info.State, info.ExitCode)
			}
			if info.State == "running" && (info.Health == "healthy" || info.Health == "none" || info.Health == "") {
				return info, nil
			}
		}

		if time.Now().After(deadline) {
			return lastInfo, fmt.Errorf("startup healthcheck timed out after %s", timeout)
		}

		timer := time.NewTimer(pollEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return lastInfo, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Service) startupTimeout(gameID string) time.Duration {
	if s.deps.StartupTimeout > 0 {
		return s.deps.StartupTimeout
	}
	if s.deps.Catalog != nil {
		if m, err := s.deps.Catalog.GetGame(gameID); err == nil && m.StartupTimeoutSec > 0 {
			return time.Duration(m.StartupTimeoutSec) * time.Second
		}
	}
	return defaultStartupTimeout
}

// StopInstance checks online players unless force is true, stops log tailing,
// creates a pre-stop backup if configured, stops the container, and updates state.
func (s *Service) StopInstance(ctx context.Context, actor Actor, instanceID string, force bool) error {
	if strings.TrimSpace(instanceID) == "" {
		return fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}
	if s.docker() == nil {
		return fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}

	initial, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}

	if !force && s.deps.Query != nil && inst.Status == StatusRunning {
		ps, qErr := s.queryInstancePlayers(ctx, inst)
		if qErr == nil && ps != nil && ps.Online > 0 {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.stop", "instance", inst.ID, "denied",
				fmt.Sprintf("refused stop: %d player(s) online", ps.Online),
				map[string]any{"online_players": ps.Online},
			)
			return fmt.Errorf("%w: %d player(s) online", ErrPlayersOnline, ps.Online)
		}
	}

	wasRunning := inst.Status == StatusRunning
	s.stopLogTailer(inst.ID)
	s.resetPlayerTracker(inst.ID)

	preHooksRan := false
	stopped := false
	if wasRunning {
		preHooksRan = s.runPreBackupHooks(ctx, inst)
		if preHooksRan {
			defer func() {
				if !stopped {
					s.runPostBackupHooks(ctx, inst)
				}
			}()
		}
	}

	if err := s.docker().Stop(ctx, inst.ID, defaultStopTimeout); err != nil && !errors.Is(err, ErrNotFound) {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.stop", "instance", inst.ID, "error", err.Error(), nil)
		return err
	}
	stopped = true

	if wasRunning && s.deps.BackupDest != nil && inst.DataDir != "" {
		if _, err := os.Stat(inst.DataDir); err == nil {
			_, _ = s.createBackupRecord(ctx, inst, BackupKindPreStop, "pre-stop", "pre-stop checkpoint")
		}
	}

	inst.Status = StatusStopped
	inst.DesiredState = "stopped"
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return err
	}

	return s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.stop", "instance", inst.ID, "ok", fmt.Sprintf("stopped %s", inst.Slug), map[string]any{
		"force": force,
	})
}

// UpdateResourcesRequest specifies optional post-deploy updates for an instance's
// metadata and compute resource limits. Nil fields are left unchanged.
type UpdateResourcesRequest struct {
	InstanceID       string
	DisplayName      *string
	RAMReservationMB *int64
	RAMLimitMB       *int64
	CPULimit         *float64
	IdleTimeoutMin   *int
	AutoStart        *bool
}

// UpdateInstanceResources updates instance metadata and/or compute resource limits.
// If compute limits (RAM or CPU) change, compose.yml is re-rendered and a running
// instance is safely restarted after RAM pre-flight checks.
func (s *Service) UpdateInstanceResources(ctx context.Context, actor Actor, req UpdateResourcesRequest) (*Instance, error) {
	if strings.TrimSpace(req.InstanceID) == "" {
		return nil, fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}

	initial, err := s.deps.Store.GetInstance(ctx, req.InstanceID)
	if err != nil {
		return nil, err
	}

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, req.InstanceID)
	if err != nil {
		return nil, err
	}

	computeChanged := false
	details := make(map[string]any)

	if req.DisplayName != nil {
		name := strings.TrimSpace(*req.DisplayName)
		if name == "" {
			return nil, fmt.Errorf("%w: display_name cannot be empty", ErrInvalidInput)
		}
		if name != inst.DisplayName {
			inst.DisplayName = name
			details["display_name"] = name
		}
	}
	if req.RAMReservationMB != nil {
		if *req.RAMReservationMB <= 0 {
			return nil, fmt.Errorf("%w: ram_reservation_mb must be > 0", ErrInvalidInput)
		}
		if *req.RAMReservationMB != inst.RAMReservationMB {
			inst.RAMReservationMB = *req.RAMReservationMB
			computeChanged = true
			details["ram_reservation_mb"] = *req.RAMReservationMB
		}
	}
	if req.RAMLimitMB != nil {
		if *req.RAMLimitMB <= 0 {
			return nil, fmt.Errorf("%w: ram_limit_mb must be > 0", ErrInvalidInput)
		}
		if *req.RAMLimitMB != inst.RAMLimitMB {
			inst.RAMLimitMB = *req.RAMLimitMB
			computeChanged = true
			details["ram_limit_mb"] = *req.RAMLimitMB
		}
	}
	if inst.RAMLimitMB < inst.RAMReservationMB {
		return nil, fmt.Errorf("%w: ram_limit_mb (%d) must be >= ram_reservation_mb (%d)", ErrInvalidInput, inst.RAMLimitMB, inst.RAMReservationMB)
	}
	if req.CPULimit != nil {
		if *req.CPULimit <= 0 {
			return nil, fmt.Errorf("%w: cpu_limit must be > 0", ErrInvalidInput)
		}
		if *req.CPULimit != inst.CPULimit {
			inst.CPULimit = *req.CPULimit
			computeChanged = true
			details["cpu_limit"] = *req.CPULimit
		}
	}
	if req.IdleTimeoutMin != nil {
		if *req.IdleTimeoutMin < 0 {
			return nil, fmt.Errorf("%w: idle_timeout_min must be >= 0", ErrInvalidInput)
		}
		if *req.IdleTimeoutMin != inst.IdleTimeoutMin {
			inst.IdleTimeoutMin = *req.IdleTimeoutMin
			details["idle_timeout_min"] = *req.IdleTimeoutMin
		}
	}
	if req.AutoStart != nil {
		if *req.AutoStart != inst.AutoStart {
			inst.AutoStart = *req.AutoStart
			details["auto_start"] = *req.AutoStart
		}
	}

	wasRunning := inst.Status == StatusRunning
	if computeChanged && wasRunning {
		if _, _, err := s.preFlightRAMLocked(ctx, actor, inst); err != nil {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.resources_update", "instance", inst.ID, "error", err.Error(), details)
			return nil, err
		}
	}

	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.resources_update", "instance", inst.ID, "error", err.Error(), details)
		return nil, err
	}

	details["compute_changed"] = computeChanged
	if computeChanged && s.deps.Catalog != nil && s.docker() != nil {
		if wasRunning && s.deps.BackupDest != nil && inst.DataDir != "" {
			if _, err := os.Stat(inst.DataDir); err == nil {
				_, _ = s.createBackupRecord(ctx, inst, BackupKindPreConfig, "pre-config", "pre-resource-update checkpoint")
			}
		}

		if err := s.redeployComposeLocked(ctx, inst); err != nil {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.resources_update", "instance", inst.ID, "error", err.Error(), details)
			return inst, err
		}

		if wasRunning {
			s.stopLogTailer(inst.ID)
			s.resetPlayerTracker(inst.ID)
			if err := s.docker().Stop(ctx, inst.ID, defaultStopTimeout); err != nil && !errors.Is(err, ErrNotFound) {
				_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.resources_update", "instance", inst.ID, "error", err.Error(), details)
				return inst, err
			}
			if err := s.startAndAwaitHealthyLocked(ctx, inst, false); err != nil {
				_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.resources_update", "instance", inst.ID, "error", err.Error(), details)
				return inst, err
			}
		}
	}

	_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.resources_update", "instance", inst.ID, "ok",
		fmt.Sprintf("updated resources for %s", inst.Slug), details)
	return inst, nil
}

// RestartInstance restarts an instance container, awaits health, and re-attaches log tailing.
func (s *Service) RestartInstance(ctx context.Context, actor Actor, instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}
	if s.docker() == nil {
		return fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}

	initial, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}

	s.stopLogTailer(inst.ID)
	s.resetPlayerTracker(inst.ID)
	inst.Status = StatusStarting
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return err
	}

	if err := s.docker().Restart(ctx, inst.ID, defaultStopTimeout); err != nil {
		_ = s.recordCrashDiagnosis(ctx, inst, nil, err.Error())
		inst.Status = StatusCrashed
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.restart", "instance", inst.ID, "error", err.Error(), nil)
		return err
	}

	info, err := s.awaitHealthy(ctx, inst)
	if err != nil {
		_ = s.recordCrashDiagnosis(ctx, inst, info, err.Error())
		inst.Status = StatusCrashed
		_ = s.deps.Store.UpdateInstance(ctx, inst)
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.restart", "instance", inst.ID, "error", err.Error(), nil)
		return err
	}

	inst.Status = StatusRunning
	inst.DesiredState = "running"
	inst.LastError = ""
	inst.LastDiagnosisJSON = ""
	if info != nil && info.ImageDigest != "" {
		inst.ImageDigest = info.ImageDigest
	}
	if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
		return err
	}

	s.maybeStartLogTailer(ctx, inst)
	return s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.restart", "instance", inst.ID, "ok", fmt.Sprintf("restarted %s", inst.Slug), nil)
}

// DeleteInstance stops log tailing, removes the container and SQLite records, and optionally deletes files.
func (s *Service) DeleteInstance(ctx context.Context, actor Actor, instanceID string, removeFiles bool) error {
	if strings.TrimSpace(instanceID) == "" {
		return fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}

	initial, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}

	mu := s.hostLock(initial.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}

	s.stopLogTailer(inst.ID)
	s.resetPlayerTracker(inst.ID)
	if s.docker() != nil {
		if err := s.docker().Remove(ctx, inst.ID, removeFiles); err != nil && !errors.Is(err, ErrNotFound) {
			_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.delete", "instance", inst.ID, "error", err.Error(), nil)
			return err
		}
	}

	if err := s.deps.Store.ReleaseInstancePorts(ctx, inst.ID); err != nil {
		return err
	}
	if err := s.deps.Store.DeleteInstance(ctx, inst.ID); err != nil {
		return err
	}

	if removeFiles && inst.DataDir != "" {
		target := filepath.Clean(inst.DataDir)
		if filepath.Base(target) == "data" {
			target = filepath.Dir(target)
		}
		if target != "" && target != "/" && target != "." {
			_ = os.RemoveAll(target)
		}
	}

	return s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.delete", "instance", inst.ID, "ok", fmt.Sprintf("deleted instance %s", inst.Slug), map[string]any{
		"remove_files": removeFiles,
	})
}

// InstanceLogs streams or fetches container logs for instanceID.
func (s *Service) InstanceLogs(ctx context.Context, instanceID string, opts LogOptions) (io.ReadCloser, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}
	if s.docker() == nil {
		return nil, fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}
	if _, err := s.deps.Store.GetInstance(ctx, instanceID); err != nil {
		return nil, err
	}
	return s.docker().Logs(ctx, instanceID, opts)
}

// GetInstanceStatus returns the instance record along with live container info, stats, and player status.
func (s *Service) GetInstanceStatus(ctx context.Context, instanceID string) (*Instance, *ContainerInfo, *ContainerStats, *PlayerStatus, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, nil, nil, nil, fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}
	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	var info *ContainerInfo
	var stats *ContainerStats
	if d := s.docker(); d != nil {
		if i, err := d.Inspect(ctx, inst.ID); err == nil {
			info = i
		}
		if st, err := d.Stats(ctx, inst.ID); err == nil {
			stats = st
		}
	}

	var players *PlayerStatus
	if inst.Status == StatusRunning && s.deps.Query != nil {
		if ps, err := s.queryInstancePlayers(ctx, inst); err == nil {
			players = ps
		}
	}

	return inst, info, stats, players, nil
}

// ExecRCON executes a command inside the instance container and records an audit entry.
func (s *Service) ExecRCON(ctx context.Context, actor Actor, instanceID string, cmd []string) (*ExecResult, error) {
	if strings.TrimSpace(instanceID) == "" || len(cmd) == 0 {
		return nil, fmt.Errorf("%w: instance_id and command are required", ErrInvalidInput)
	}
	if s.docker() == nil {
		return nil, fmt.Errorf("%w: docker runner not configured", ErrNotImplemented)
	}
	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	res, err := s.docker().Exec(ctx, inst.ID, cmd)
	if err != nil {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.exec", "instance", inst.ID, "error", err.Error(), map[string]any{"cmd": cmd})
		return res, err
	}
	_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.exec", "instance", inst.ID, "ok", fmt.Sprintf("executed command on %s", inst.Slug), map[string]any{"cmd": cmd, "exit_code": res.ExitCode})
	return res, nil
}

// SetManualPlayerCount overrides the tracked online player count for log-tracked games.
func (s *Service) SetManualPlayerCount(ctx context.Context, actor Actor, instanceID string, count int) error {
	if count < 0 {
		return fmt.Errorf("%w: player count must be >= 0", ErrInvalidInput)
	}
	if s.deps.PlayerOverride == nil {
		return fmt.Errorf("%w: manual player override not configured", ErrNotImplemented)
	}
	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}
	s.deps.PlayerOverride.SetManualCount(inst.ID, count)
	return s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.player_override", "instance", inst.ID, "ok",
		fmt.Sprintf("set manual player count to %d for %s", count, inst.Slug),
		map[string]any{"count": count},
	)
}

// ClearManualPlayerCount clears any manual player-count override for an instance.
func (s *Service) ClearManualPlayerCount(ctx context.Context, actor Actor, instanceID string) error {
	if s.deps.PlayerOverride == nil {
		return fmt.Errorf("%w: manual player override not configured", ErrNotImplemented)
	}
	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return err
	}
	s.deps.PlayerOverride.ClearManualCount(inst.ID)
	return s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "instance.player_override_clear", "instance", inst.ID, "ok",
		fmt.Sprintf("cleared manual player count override for %s", inst.Slug), nil,
	)
}

// BackupInstance creates a backup archive and metadata record for instanceID and applies retention pruning.
func (s *Service) BackupInstance(ctx context.Context, actor Actor, instanceID string, kind BackupKind, tag string) (*Backup, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("%w: instance_id is required", ErrInvalidInput)
	}
	if s.deps.BackupDest == nil {
		return nil, fmt.Errorf("%w: backup destination not configured", ErrNotImplemented)
	}
	if kind == "" {
		kind = BackupKindManual
	}

	inst, err := s.deps.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}

	if inst.Status == StatusRunning {
		if s.runPreBackupHooks(ctx, inst) {
			defer s.runPostBackupHooks(ctx, inst)
		}
	}

	b, err := s.createBackupRecord(ctx, inst, kind, tag, "")
	if err != nil {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "backup.create", "backup", inst.ID, "error", err.Error(), nil)
		return nil, err
	}

	_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "backup.create", "backup", b.ID, "ok",
		fmt.Sprintf("created %s backup for %s", b.Kind, inst.Slug),
		map[string]any{"kind": b.Kind, "tag": b.Tag, "size_bytes": b.SizeBytes},
	)
	return b, nil
}

// ListBackups returns all backups for instanceID ordered newest-first.
func (s *Service) ListBackups(ctx context.Context, instanceID string) ([]Backup, error) {
	return s.deps.Store.ListBackups(ctx, instanceID)
}

// DeleteBackup removes both the archive on disk and its metadata row in SQLite.
func (s *Service) DeleteBackup(ctx context.Context, actor Actor, backupID string) error {
	b, err := s.deps.Store.GetBackup(ctx, backupID)
	if err != nil {
		return err
	}
	if s.deps.BackupDest != nil && b.ArchivePath != "" {
		if err := s.deps.BackupDest.Delete(ctx, b.ArchivePath); err != nil && !errors.Is(err, ErrNotFound) {
			_ = s.RecordAudit(ctx, actor, b.HostID, b.InstanceID, "backup.delete", "backup", backupID, "error", err.Error(), nil)
			return err
		}
	}
	if err := s.deps.Store.DeleteBackup(ctx, backupID); err != nil {
		return err
	}
	return s.RecordAudit(ctx, actor, b.HostID, b.InstanceID, "backup.delete", "backup", backupID, "ok", fmt.Sprintf("deleted backup %s", backupID), nil)
}

// OpenBackup opens a backup archive stream for download.
func (s *Service) OpenBackup(ctx context.Context, backupID string) (*Backup, io.ReadCloser, error) {
	if s.deps.BackupDest == nil {
		return nil, nil, fmt.Errorf("%w: backup destination not configured", ErrNotImplemented)
	}
	b, err := s.deps.Store.GetBackup(ctx, backupID)
	if err != nil {
		return nil, nil, err
	}
	rc, err := s.deps.BackupDest.Open(ctx, b.ArchivePath)
	if err != nil {
		return nil, nil, err
	}
	return b, rc, nil
}

// RestoreBackup stops the instance if running, restores the backup archive to DataDir,
// restores any saved config/image snapshot, re-renders compose.yml, and records an audit entry.
func (s *Service) RestoreBackup(ctx context.Context, actor Actor, backupID string) error {
	if s.deps.BackupDest == nil {
		return fmt.Errorf("%w: backup destination not configured", ErrNotImplemented)
	}
	b, err := s.deps.Store.GetBackup(ctx, backupID)
	if err != nil {
		return err
	}
	inst, err := s.deps.Store.GetInstance(ctx, b.InstanceID)
	if err != nil {
		return err
	}

	mu := s.hostLock(inst.HostID)
	mu.Lock()
	defer mu.Unlock()

	inst, err = s.deps.Store.GetInstance(ctx, b.InstanceID)
	if err != nil {
		return err
	}

	if inst.Status == StatusRunning && s.docker() != nil {
		s.stopLogTailer(inst.ID)
		s.resetPlayerTracker(inst.ID)
		if err := s.docker().Stop(ctx, inst.ID, defaultStopTimeout); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		inst.Status = StatusStopped
		inst.DesiredState = "stopped"
		if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
			return err
		}
	}

	if err := s.restoreArchiveClean(ctx, b.ArchivePath, inst.DataDir); err != nil {
		_ = s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "backup.restore", "backup", backupID, "error", err.Error(), nil)
		return err
	}

	if applySnapshotToInstance(inst, b.ConfigSnapshotJSON) {
		if err := s.deps.Store.UpdateInstance(ctx, inst); err != nil {
			return err
		}
		if s.deps.Catalog != nil && s.docker() != nil {
			_ = s.redeployComposeLocked(ctx, inst)
		}
	}

	return s.RecordAudit(ctx, actor, inst.HostID, inst.ID, "backup.restore", "backup", backupID, "ok", fmt.Sprintf("restored backup %s for %s", backupID, inst.Slug), nil)
}

func (s *Service) createBackupRecord(ctx context.Context, inst *Instance, kind BackupKind, tag, notes string) (*Backup, error) {
	if s.deps.BackupDest == nil {
		return nil, fmt.Errorf("%w: backup destination not configured", ErrNotImplemented)
	}
	if err := os.MkdirAll(inst.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("ensure data dir: %w", err)
	}

	snapJSON := buildSnapshotJSON(inst)
	artifact, err := s.deps.BackupDest.Save(ctx, BackupSaveRequest{
		HostID:     inst.HostID,
		InstanceID: inst.ID,
		Kind:       kind,
		Tag:        tag,
		SourceDir:  inst.DataDir,
	})
	if err != nil {
		return nil, err
	}

	b := &Backup{
		ID:                 newID("bkp"),
		HostID:             inst.HostID,
		InstanceID:         inst.ID,
		Kind:               kind,
		Tag:                tag,
		ArchivePath:        artifact.Path,
		SizeBytes:          artifact.SizeBytes,
		SHA256:             artifact.SHA256,
		ImageDigest:        inst.ImageDigest,
		ConfigSnapshotJSON: snapJSON,
		Status:             "completed",
		Notes:              notes,
		CreatedAt:          artifact.CreatedAt,
	}
	if err := s.deps.Store.CreateBackup(ctx, b); err != nil {
		return nil, err
	}

	s.pruneBackups(ctx, inst)
	return b, nil
}

func (s *Service) pruneBackups(ctx context.Context, inst *Instance) {
	if s.deps.BackupDest == nil {
		return
	}
	keepLast := s.deps.BackupRetention
	if keepLast <= 0 {
		keepLast = defaultBackupRetention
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

func (s *Service) runPreBackupHooks(ctx context.Context, inst *Instance) bool {
	if s.deps.Catalog == nil || s.docker() == nil {
		return false
	}
	m, err := s.deps.Catalog.GetGame(inst.GameID)
	if err != nil {
		return false
	}
	ran := false
	for _, hook := range m.PreBackupHooks {
		fields := strings.Fields(hook)
		if len(fields) == 0 {
			continue
		}
		if res, execErr := s.docker().Exec(ctx, inst.ID, fields); execErr == nil && (res == nil || res.ExitCode == 0) {
			ran = true
		}
	}
	return ran
}

func (s *Service) runPostBackupHooks(ctx context.Context, inst *Instance) {
	if s.deps.Catalog == nil || s.docker() == nil {
		return
	}
	m, err := s.deps.Catalog.GetGame(inst.GameID)
	if err != nil {
		return
	}
	postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, hook := range m.PostBackupHooks {
		fields := strings.Fields(hook)
		if len(fields) == 0 {
			continue
		}
		_, _ = s.docker().Exec(postCtx, inst.ID, fields)
	}
}

func (s *Service) resetPlayerTracker(instanceID string) {
	if instanceID == "" {
		return
	}
	if r, ok := s.deps.LogIngestor.(PlayerTrackerResetter); ok && r != nil {
		r.Reset(instanceID)
		return
	}
	if r, ok := s.deps.Query.(PlayerTrackerResetter); ok && r != nil {
		r.Reset(instanceID)
	}
}

func (s *Service) manifestConfigDefaults(gameID string) map[string]string {
	defaults := make(map[string]string)
	if s.deps.Catalog == nil {
		return defaults
	}
	m, err := s.deps.Catalog.GetGame(gameID)
	if err != nil || m == nil {
		return defaults
	}
	for _, f := range m.ConfigSchema {
		if strings.TrimSpace(f.Default) == "" {
			continue
		}
		defaults[f.Key] = f.Default
		if f.EnvVar != "" {
			defaults[f.EnvVar] = f.Default
		}
	}
	return defaults
}

func (s *Service) maybeStartLogTailer(_ context.Context, inst *Instance) {
	if s.deps.LogIngestor == nil || s.docker() == nil {
		return
	}
	if s.deps.Catalog != nil {
		m, err := s.deps.Catalog.GetGame(inst.GameID)
		if err != nil || m.QueryMode != "log-parser" {
			return
		}
	} else if inst.GameID != "dragonwilds" {
		return
	}

	s.stopLogTailer(inst.ID)
	tailCtx, cancel := context.WithCancel(context.Background())

	s.logTailersMu.Lock()
	if s.logTailers == nil {
		s.logTailers = make(map[string]context.CancelFunc)
	}
	s.logTailers[inst.ID] = cancel
	s.logTailersMu.Unlock()

	instanceID := inst.ID
	d := s.docker()
	ingestor := s.deps.LogIngestor
	since := time.Now().UTC()

	go func() {
		rc, err := d.Logs(tailCtx, instanceID, LogOptions{Follow: true, Since: since})
		if err != nil {
			cancel()
			return
		}
		defer rc.Close()

		scanner := bufio.NewScanner(rc)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			if tailCtx.Err() != nil {
				return
			}
			ingestor.IngestLine(instanceID, scanner.Text())
		}
	}()
}

func (s *Service) stopLogTailer(instanceID string) {
	s.logTailersMu.Lock()
	cancel, ok := s.logTailers[instanceID]
	if ok {
		delete(s.logTailers, instanceID)
	}
	s.logTailersMu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

func (s *Service) stopAllLogTailers() {
	s.logTailersMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.logTailers))
	for id, cancel := range s.logTailers {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
		delete(s.logTailers, id)
	}
	s.logTailersMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Service) queryInstancePlayers(ctx context.Context, inst *Instance) (*PlayerStatus, error) {
	if s.deps.Query == nil {
		return nil, fmt.Errorf("%w: query client not configured", ErrNotImplemented)
	}
	ports, err := s.deps.Store.ListInstancePorts(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	cfg := parseStringMap(inst.ConfigJSON)
	env := parseStringMap(inst.EnvJSON)
	defaults := s.manifestConfigDefaults(inst.GameID)

	portByPurpose := make(map[string]PortAllocation, len(ports))
	for _, p := range ports {
		portByPurpose[strings.ToLower(p.Purpose)] = p
	}

	var port int
	var password string
	meta := make(map[string]string)

	switch inst.GameID {
	case "minecraft":
		if p, ok := portByPurpose["game"]; ok {
			port = p.HostPort
		}
		if p, ok := portByPurpose["rcon"]; ok {
			meta["rcon_port"] = strconv.Itoa(p.HostPort)
		}
		if pw := firstNonEmpty(cfg["RCON_PASSWORD"], env["RCON_PASSWORD"], defaults["RCON_PASSWORD"]); pw != "" {
			meta["rcon_password"] = pw
			password = pw
		}
	case "palworld", "dummy":
		if p, ok := portByPurpose["rest"]; ok {
			port = p.HostPort
		} else if p, ok := portByPurpose["game"]; ok {
			port = p.HostPort
		}
		password = firstNonEmpty(cfg["ADMIN_PASSWORD"], env["ADMIN_PASSWORD"], defaults["ADMIN_PASSWORD"])
		if mp := firstNonEmpty(cfg["MAX_PLAYERS"], env["MAX_PLAYERS"], cfg["PLAYERS"], env["PLAYERS"], defaults["MAX_PLAYERS"], defaults["PLAYERS"]); mp != "" {
			meta["max_players"] = mp
		}
	default:
		if p, ok := portByPurpose["query"]; ok {
			port = p.HostPort
		} else if p, ok := portByPurpose["game"]; ok {
			port = p.HostPort
		} else if p, ok := portByPurpose["rest"]; ok {
			port = p.HostPort
		}
		password = firstNonEmpty(cfg["ADMIN_PASSWORD"], env["ADMIN_PASSWORD"], cfg["RCON_PASSWORD"], env["RCON_PASSWORD"], defaults["ADMIN_PASSWORD"], defaults["RCON_PASSWORD"])
		if mp := firstNonEmpty(cfg["MAX_PLAYERS"], env["MAX_PLAYERS"], defaults["MAX_PLAYERS"]); mp != "" {
			meta["max_players"] = mp
		}
	}

	return s.deps.Query.QueryPlayers(ctx, QueryTarget{
		InstanceID: inst.ID,
		GameID:     inst.GameID,
		Address:    "127.0.0.1",
		Port:       port,
		Password:   password,
		Meta:       meta,
	})
}

func parseCustomPortSpecs(raw string) ([]PortSpec, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	var specs []PortSpec
	seen := make(map[string]bool)

	for _, f := range fields {
		entry := strings.TrimSpace(f)
		if entry == "" {
			continue
		}

		internal := false
		if strings.HasSuffix(strings.ToLower(entry), ":internal") {
			internal = true
			entry = strings.TrimSpace(entry[:len(entry)-len(":internal")])
		}

		proto := "tcp"
		if idx := strings.LastIndexByte(entry, '/'); idx >= 0 {
			proto = strings.ToLower(strings.TrimSpace(entry[idx+1:]))
			entry = strings.TrimSpace(entry[:idx])
		}
		if proto != "tcp" && proto != "udp" {
			return nil, fmt.Errorf("%w: invalid port protocol %q in %q (expected tcp or udp)", ErrInvalidInput, proto, f)
		}

		var hostPort, containerPort int
		var err error
		if idx := strings.IndexByte(entry, ':'); idx >= 0 {
			hostStr := strings.TrimSpace(entry[:idx])
			containerStr := strings.TrimSpace(entry[idx+1:])
			hostPort, err = strconv.Atoi(hostStr)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid host port %q in %q", ErrInvalidInput, hostStr, f)
			}
			containerPort, err = strconv.Atoi(containerStr)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid container port %q in %q", ErrInvalidInput, containerStr, f)
			}
		} else {
			port, convErr := strconv.Atoi(entry)
			if convErr != nil {
				return nil, fmt.Errorf("%w: invalid port %q in %q", ErrInvalidInput, entry, f)
			}
			hostPort = port
			containerPort = port
		}

		if hostPort <= 0 || hostPort > 65535 || containerPort <= 0 || containerPort > 65535 {
			return nil, fmt.Errorf("%w: port out of range (1-65535) in %q", ErrInvalidInput, f)
		}

		prefix := "custom"
		if internal {
			prefix = "internal"
		}
		purpose := fmt.Sprintf("%s-%d-%s", prefix, containerPort, proto)
		if seen[purpose] {
			purpose = fmt.Sprintf("%s-%d-%d-%s", prefix, hostPort, containerPort, proto)
		}
		seen[purpose] = true

		specs = append(specs, PortSpec{
			Purpose:       purpose,
			Protocol:      proto,
			ContainerPort: containerPort,
			DefaultHost:   hostPort,
			Internal:      internal,
		})
	}

	return specs, nil
}

func allocatePortsForManifest(hostID, instanceID string, m *GameManifest, existing []PortAllocation, overrides map[string]int) ([]PortAllocation, error) {
	byPurpose := make(map[string]PortSpec, len(m.Ports))
	for _, spec := range m.Ports {
		byPurpose[strings.ToLower(spec.Purpose)] = spec
	}
	for purpose := range overrides {
		if _, ok := byPurpose[strings.ToLower(purpose)]; !ok {
			return nil, fmt.Errorf("%w: unknown port purpose %q for game %s", ErrInvalidInput, purpose, m.ID)
		}
	}

	used := make(map[string]bool, len(existing))
	for _, p := range existing {
		used[portKey(p.Protocol, p.HostPort)] = true
	}

	allocs := make([]PortAllocation, 0, len(m.Ports))
	for _, spec := range m.Ports {
		proto := strings.ToLower(spec.Protocol)
		bindAddr := "0.0.0.0"
		if spec.Internal || isInternalPurpose(spec.Purpose) {
			bindAddr = "127.0.0.1"
		}

		var override int
		hasOverride := false
		if overrides != nil {
			if v, ok := overrides[spec.Purpose]; ok {
				override = v
				hasOverride = true
			} else if v, ok := overrides[strings.ToLower(spec.Purpose)]; ok {
				override = v
				hasOverride = true
			}
		}

		var hostPort int
		if hasOverride {
			if override < 0 || override > 65535 {
				return nil, fmt.Errorf("%w: port override for %q out of range: %d", ErrInvalidInput, spec.Purpose, override)
			}
			if override == 0 {
				if spec.ExactPortMatch {
					if used[portKey(proto, spec.ContainerPort)] {
						return nil, fmt.Errorf("%w: exact-match port %d/%s is already allocated", ErrConflict, spec.ContainerPort, proto)
					}
					hostPort = spec.ContainerPort
				} else {
					start := spec.DefaultHost
					if start <= 0 {
						start = spec.ContainerPort
					}
					picked, ok := pickFreePort(proto, start, used)
					if !ok {
						return nil, fmt.Errorf("%w: no free %s port available for %q", ErrConflict, proto, spec.Purpose)
					}
					hostPort = picked
				}
			} else {
				if spec.ExactPortMatch && override != spec.ContainerPort {
					return nil, fmt.Errorf("%w: port %q requires exact_port_match (%d != %d)", ErrInvalidInput, spec.Purpose, override, spec.ContainerPort)
				}
				if used[portKey(proto, override)] {
					return nil, fmt.Errorf("%w: port %d/%s is already allocated", ErrConflict, override, proto)
				}
				hostPort = override
			}
		} else {
			candidate := spec.DefaultHost
			if spec.ExactPortMatch {
				candidate = spec.ContainerPort
			}
			if used[portKey(proto, candidate)] {
				return nil, fmt.Errorf("%w: port %d/%s is already allocated", ErrConflict, candidate, proto)
			}
			hostPort = candidate
		}

		used[portKey(proto, hostPort)] = true
		allocs = append(allocs, PortAllocation{
			HostID:         hostID,
			InstanceID:     instanceID,
			Purpose:        spec.Purpose,
			Protocol:       proto,
			HostPort:       hostPort,
			ContainerPort:  spec.ContainerPort,
			BindAddr:       bindAddr,
			ExactPortMatch: spec.ExactPortMatch,
		})
	}
	return allocs, nil
}

func pickFreePort(proto string, start int, used map[string]bool) (int, bool) {
	if start < 1024 {
		start = 1024
	}
	for port := start; port <= 65535; port++ {
		if !used[portKey(proto, port)] {
			return port, true
		}
	}
	for port := 1024; port < start; port++ {
		if !used[portKey(proto, port)] {
			return port, true
		}
	}
	return 0, false
}

func portKey(proto string, port int) string {
	return fmt.Sprintf("%s:%d", strings.ToLower(proto), port)
}

func isInternalPurpose(purpose string) bool {
	switch strings.ToLower(strings.TrimSpace(purpose)) {
	case "rcon", "rest":
		return true
	default:
		return false
	}
}

func isValidSlug(slug string) bool {
	if slug == "" || strings.Contains(slug, "..") {
		return false
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if !isAlphaNum && c != '_' && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

func isRAMConsumingStatus(st InstanceStatus) bool {
	switch st {
	case StatusRunning, StatusStarting, StatusUpdating, StatusRollingBack:
		return true
	default:
		return false
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func marshalStringMap(in map[string]string) (string, error) {
	if in == nil {
		return "{}", nil
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func parseStringMap(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func buildSnapshotJSON(inst *Instance) string {
	snap := instanceSnapshot{
		Config:      parseStringMap(inst.ConfigJSON),
		Env:         parseStringMap(inst.EnvJSON),
		Image:       inst.Image,
		ImageDigest: inst.ImageDigest,
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func applySnapshotToInstance(inst *Instance, raw string) bool {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return false
	}
	var snap instanceSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return false
	}
	if snap.Config != nil {
		if b, err := json.Marshal(snap.Config); err == nil {
			inst.ConfigJSON = string(b)
		}
	}
	if snap.Env != nil {
		if b, err := json.Marshal(snap.Env); err == nil {
			inst.EnvJSON = string(b)
		}
	}
	if snap.Image != "" {
		inst.Image = snap.Image
	}
	inst.ImageDigest = snap.ImageDigest
	return true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
