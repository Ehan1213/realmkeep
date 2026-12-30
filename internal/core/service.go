package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Store defines the persistence contract required by the core Service layer.
type Store interface {
	UpsertHost(ctx context.Context, host *Host) error
	GetHost(ctx context.Context, id string) (*Host, error)
	ListHosts(ctx context.Context) ([]Host, error)

	CreateInstance(ctx context.Context, inst *Instance) error
	GetInstance(ctx context.Context, id string) (*Instance, error)
	GetInstanceBySlug(ctx context.Context, hostID, slug string) (*Instance, error)
	ListInstances(ctx context.Context, hostID string) ([]Instance, error)
	UpdateInstance(ctx context.Context, inst *Instance) error
	DeleteInstance(ctx context.Context, id string) error

	AllocatePort(ctx context.Context, alloc *PortAllocation) error
	ListPorts(ctx context.Context, hostID string) ([]PortAllocation, error)
	ListInstancePorts(ctx context.Context, instanceID string) ([]PortAllocation, error)
	ReleaseInstancePorts(ctx context.Context, instanceID string) error

	CreateBackup(ctx context.Context, b *Backup) error
	GetBackup(ctx context.Context, id string) (*Backup, error)
	ListBackups(ctx context.Context, instanceID string) ([]Backup, error)
	DeleteBackup(ctx context.Context, id string) error

	SetSetting(ctx context.Context, s Setting) error
	GetSetting(ctx context.Context, key string) (*Setting, error)
	ListSettings(ctx context.Context) ([]Setting, error)

	AppendAudit(ctx context.Context, entry *AuditEntry) error
	ListAudit(ctx context.Context, limit int) ([]AuditEntry, error)
}

// Dependencies bundles the pluggable adapters injected into Service.
type Dependencies struct {
	Store         Store
	Profiler      Profiler
	Docker        DockerRunner
	Ansible       AnsibleRunner
	Firewall      Firewall
	Query         QueryClient
	UpdateChecker UpdateChecker
	BackupDest    BackupDestination
	Notifiers     []Notifier

	// Phase 1-5 additions:
	Catalog         CatalogProvider
	Translator      CrashTranslator
	Doctor          DoctorRunner
	LogIngestor     LogIngestor
	PlayerOverride  ManualPlayerOverride
	TraceStore      TraceStore
	DiskFreeFunc    func(path string) (totalBytes, freeBytes uint64, err error)
	ChownFunc       func(path string, uid, gid int) error
	StartupTimeout  time.Duration // Override for fast tests (0 => manifest default / 180s)
	HealthPollEvery time.Duration // Override for fast tests (0 => 1s)
	IdlePollEvery   time.Duration // Override for fast tests (0 => 30s)
	UpdatePollEvery time.Duration // Override for fast tests (0 => 30m)
	BackupRetention int           // Keep-last-N backups per instance (0 => 10)
	NowFunc         func() time.Time
}

// Service is the single typed business-logic boundary through which CLI, Web UI,
// Discord bot, and future MCP calls flow. Every mutating action records an audit_log entry.
type Service struct {
	mu           sync.RWMutex
	deps         Dependencies
	hostLocksMu  sync.Mutex
	hostLocks    map[string]*sync.Mutex
	logTailersMu sync.Mutex
	logTailers   map[string]context.CancelFunc
}

// NewService constructs a typed Service with the provided dependencies.
func NewService(deps Dependencies) (*Service, error) {
	if deps.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	if len(deps.Notifiers) > 0 {
		deps.Notifiers = append([]Notifier(nil), deps.Notifiers...)
	}
	return &Service{
		deps:       deps,
		hostLocks:  make(map[string]*sync.Mutex),
		logTailers: make(map[string]context.CancelFunc),
	}, nil
}

// ReplaceNotifier idempotently replaces an existing notifier matching n.Name() or appends it.
func (s *Service) ReplaceNotifier(n Notifier) {
	if n == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	name := n.Name()
	for i, existing := range s.deps.Notifiers {
		if existing != nil && existing.Name() == name {
			s.deps.Notifiers[i] = n
			return
		}
	}
	s.deps.Notifiers = append(s.deps.Notifiers, n)
}

// AddNotifier appends a notifier to the service fan-out list.
func (s *Service) AddNotifier(n Notifier) {
	if n == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deps.Notifiers = append(s.deps.Notifiers, n)
}

// SetDocker swaps the active DockerRunner implementation safely.
func (s *Service) SetDocker(d DockerRunner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deps.Docker = d
}

func (s *Service) docker() DockerRunner {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deps.Docker
}

func (s *Service) hostLock(hostID string) *sync.Mutex {
	s.hostLocksMu.Lock()
	defer s.hostLocksMu.Unlock()
	if s.hostLocks == nil {
		s.hostLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := s.hostLocks[hostID]
	if !ok {
		mu = &sync.Mutex{}
		s.hostLocks[hostID] = mu
	}
	return mu
}

// RecordAudit writes an audit entry to SQLite.
func (s *Service) RecordAudit(ctx context.Context, actor Actor, hostID, instanceID, action, targetType, targetID, status, summary string, details any) error {
	var detailsJSON string
	if details != nil {
		b, err := json.Marshal(details)
		if err != nil {
			return fmt.Errorf("marshal audit details: %w", err)
		}
		detailsJSON = string(b)
	}
	if actor.Type == "" {
		actor.Type = ActorSystem
	}
	if actor.ID == "" {
		actor.ID = "system"
	}
	return s.deps.Store.AppendAudit(ctx, &AuditEntry{
		Timestamp:   time.Now().UTC(),
		HostID:      hostID,
		InstanceID:  instanceID,
		ActorType:   actor.Type,
		ActorID:     actor.ID,
		Action:      action,
		TargetType:  targetType,
		TargetID:    targetID,
		Status:      status,
		Summary:     summary,
		DetailsJSON: detailsJSON,
	})
}

// RegisterHost persists a host record and writes an audit log entry.
func (s *Service) RegisterHost(ctx context.Context, actor Actor, host *Host) error {
	if host == nil || host.ID == "" || host.Name == "" {
		return fmt.Errorf("%w: host id and name are required", ErrInvalidInput)
	}
	if err := s.deps.Store.UpsertHost(ctx, host); err != nil {
		_ = s.RecordAudit(ctx, actor, host.ID, "", "host.register", "host", host.ID, "error", err.Error(), nil)
		return err
	}
	return s.RecordAudit(ctx, actor, host.ID, "", "host.register", "host", host.ID, "ok", fmt.Sprintf("registered host %s", host.Name), map[string]any{
		"hostname":    host.Hostname,
		"ram_mb":      host.RAMTotalMB,
		"data_path":   host.DataPath,
		"backup_path": host.BackupPath,
	})
}

// ProfileHost runs hardware profiling, computes recommendations, updates the host record if hostID is set, and records an audit entry.
func (s *Service) ProfileHost(ctx context.Context, actor Actor, hostID string) (*HostProfile, *ProfileRecommendation, error) {
	if s.deps.Profiler == nil {
		return nil, nil, fmt.Errorf("%w: profiler not configured", ErrNotImplemented)
	}
	prof, err := s.deps.Profiler.Profile(ctx)
	if err != nil {
		_ = s.RecordAudit(ctx, actor, hostID, "", "host.profile", "host", hostID, "error", err.Error(), nil)
		return nil, nil, err
	}
	rec, err := s.deps.Profiler.Recommend(prof)
	if err != nil {
		_ = s.RecordAudit(ctx, actor, hostID, "", "host.profile", "host", hostID, "error", err.Error(), nil)
		return nil, nil, err
	}

	if hostID != "" {
		profJSONBytes, err := json.Marshal(prof)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal host profile: %w", err)
		}
		existing, getErr := s.deps.Store.GetHost(ctx, hostID)
		if getErr != nil && !errors.Is(getErr, ErrNotFound) {
			return nil, nil, getErr
		}
		var host *Host
		if existing != nil {
			host = existing
		} else {
			name := prof.Hostname
			if name == "" {
				name = hostID
			}
			host = &Host{
				ID:      hostID,
				Name:    name,
				IsLocal: true,
			}
		}
		host.Hostname = prof.Hostname
		host.OSVersion = prof.OSVersion
		host.CPUModel = prof.CPUModel
		host.CPUCores = prof.CPUCores
		host.RAMTotalMB = prof.RAMTotalMB
		host.SwapTotalMB = prof.SwapTotalMB
		host.ProfileJSON = string(profJSONBytes)
		if host.DataPath == "" {
			host.DataPath = rec.DataPath
		}
		if host.BackupPath == "" {
			host.BackupPath = rec.BackupPath
		}
		if err := s.deps.Store.UpsertHost(ctx, host); err != nil {
			_ = s.RecordAudit(ctx, actor, hostID, "", "host.profile", "host", hostID, "error", err.Error(), nil)
			return nil, nil, err
		}
	}

	targetID := hostID
	if targetID == "" {
		targetID = prof.Hostname
	}
	_ = s.RecordAudit(ctx, actor, hostID, "", "host.profile", "host", targetID, "ok", fmt.Sprintf("profiled host (%d MB RAM, %d cores)", prof.RAMTotalMB, prof.CPUCores), map[string]any{
		"usable_ram_mb": rec.UsableGameRAMMB,
		"data_path":     rec.DataPath,
		"backup_path":   rec.BackupPath,
	})
	return prof, rec, nil
}

// RunDoctor executes diagnostic checks for hostID and records an audit entry.
func (s *Service) RunDoctor(ctx context.Context, actor Actor, hostID string) (*DoctorReport, error) {
	if s.deps.Doctor == nil {
		return nil, fmt.Errorf("%w: doctor runner not configured", ErrNotImplemented)
	}
	report, err := s.deps.Doctor.Run(ctx, hostID)
	if err != nil {
		_ = s.RecordAudit(ctx, actor, hostID, "", "host.doctor", "host", hostID, "error", err.Error(), nil)
		return nil, err
	}
	_ = s.RecordAudit(ctx, actor, hostID, "", "host.doctor", "host", hostID, "ok", fmt.Sprintf("completed %d doctor checks", len(report.Checks)), nil)
	return report, nil
}

// ProvisionHost executes Ansible host hardening/provisioning and records an audit entry.
func (s *Service) ProvisionHost(ctx context.Context, actor Actor, req ProvisionRequest, out io.Writer) (*ProvisionResult, error) {
	if s.deps.Ansible == nil {
		return nil, fmt.Errorf("%w: ansible runner not configured", ErrNotImplemented)
	}
	res, err := s.deps.Ansible.Run(ctx, req, out)
	if err != nil {
		_ = s.RecordAudit(ctx, actor, req.HostID, "", "host.provision", "host", req.HostID, "error", err.Error(), map[string]any{
			"playbook":   req.Playbook,
			"check_mode": req.CheckMode,
		})
		return res, err
	}
	status := "ok"
	if res != nil && !res.Succeeded {
		status = "error"
	}
	_ = s.RecordAudit(ctx, actor, req.HostID, "", "host.provision", "host", req.HostID, status, fmt.Sprintf("provisioned host %s", req.HostID), map[string]any{
		"playbook":   req.Playbook,
		"check_mode": req.CheckMode,
		"succeeded":  res != nil && res.Succeeded,
		"changed":    res.Changed,
		"failed":     res.Failed,
	})
	return res, nil
}

// SetSetting persists a setting in SQLite and records an audit entry.
func (s *Service) SetSetting(ctx context.Context, actor Actor, st Setting) error {
	if strings.TrimSpace(st.Key) == "" {
		return fmt.Errorf("%w: setting key is required", ErrInvalidInput)
	}
	if err := s.deps.Store.SetSetting(ctx, st); err != nil {
		_ = s.RecordAudit(ctx, actor, "", "", "setting.set", "setting", st.Key, "error", err.Error(), nil)
		return err
	}
	auditVal := st.Value
	if st.Encrypted || isSensitiveKey(st.Key) {
		auditVal = "<REDACTED>"
	}
	return s.RecordAudit(ctx, actor, "", "", "setting.set", "setting", st.Key, "ok", fmt.Sprintf("updated setting %s", st.Key), map[string]any{
		"value":     auditVal,
		"encrypted": st.Encrypted,
	})
}

// GetSetting retrieves a setting by key.
func (s *Service) GetSetting(ctx context.Context, key string) (*Setting, error) {
	return s.deps.Store.GetSetting(ctx, key)
}

// ListSettings returns all stored settings.
func (s *Service) ListSettings(ctx context.Context) ([]Setting, error) {
	return s.deps.Store.ListSettings(ctx)
}

// ListHosts returns all registered hosts.
func (s *Service) ListHosts(ctx context.Context) ([]Host, error) {
	return s.deps.Store.ListHosts(ctx)
}

// ListInstances returns all instances for a host (or all hosts if hostID is empty).
func (s *Service) ListInstances(ctx context.Context, hostID string) ([]Instance, error) {
	return s.deps.Store.ListInstances(ctx, hostID)
}

// ListAudit returns the most recent audit log entries.
func (s *Service) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	return s.deps.Store.ListAudit(ctx, limit)
}

// Store exposes the underlying store for read-only inspection or lower-level coordination.
func (s *Service) Store() Store {
	return s.deps.Store
}

// TraceStore exposes the configured TraceStore, if any.
func (s *Service) TraceStore() TraceStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deps.TraceStore
}

// RecordTrace records a structured trace event if a TraceStore is configured.
func (s *Service) RecordTrace(ev TraceEvent) {
	ts := s.TraceStore()
	if ts == nil {
		return
	}
	ts.Record(ev)
}

// ListTraces returns matching trace events in chronological order, or nil if no TraceStore is configured.
func (s *Service) ListTraces(filter TraceFilter) []TraceEvent {
	ts := s.TraceStore()
	if ts == nil {
		return nil
	}
	return ts.List(filter)
}

// SubscribeTraces subscribes to live matching trace events.
// If no TraceStore is configured, it returns an already-closed channel and a no-op cancel function.
func (s *Service) SubscribeTraces(filter TraceFilter) (<-chan TraceEvent, func()) {
	ts := s.TraceStore()
	if ts == nil {
		ch := make(chan TraceEvent)
		close(ch)
		return ch, func() {}
	}
	return ts.Subscribe(filter)
}

// VerboseTracing reports whether verbose debug tracing is currently enabled.
func (s *Service) VerboseTracing() bool {
	ts := s.TraceStore()
	if ts == nil {
		return false
	}
	return ts.Verbose()
}

// SetVerboseTracing toggles verbose debug tracing at runtime if a TraceStore is configured.
func (s *Service) SetVerboseTracing(enabled bool) {
	ts := s.TraceStore()
	if ts == nil {
		return
	}
	ts.SetVerbose(enabled)
}

// Notify fans out a NotificationEvent to all configured notifiers.
func (s *Service) Notify(ctx context.Context, event NotificationEvent) error {
	if event.OccurredAt.IsZero() {
		event.OccurredAt = time.Now().UTC()
	}
	s.mu.RLock()
	notifiers := append([]Notifier(nil), s.deps.Notifiers...)
	s.mu.RUnlock()

	var firstErr error
	for _, n := range notifiers {
		if n == nil {
			continue
		}
		if err := n.Send(ctx, event); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("notifier %s: %w", n.Name(), err)
		}
	}
	return firstErr
}

func (s *Service) chown(path string, uid, gid int) error {
	if s.deps.ChownFunc != nil {
		return s.deps.ChownFunc(path, uid, gid)
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Chown(path, uid, gid)
}

const defaultMinFreePercent = 10.0

func (s *Service) diskSpace(path string) (uint64, uint64, error) {
	if s.deps.DiskFreeFunc != nil {
		return s.deps.DiskFreeFunc(path)
	}
	target := filepath.Clean(path)
	for {
		if _, err := os.Stat(target); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, 0, err
		}
		parent := filepath.Dir(target)
		if parent == target {
			break
		}
		target = parent
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize, nil
}

func (s *Service) checkDiskHeadroom(ctx context.Context, path string) error {
	minFreePct := defaultMinFreePercent
	if st, err := s.deps.Store.GetSetting(ctx, "disk.min_free_percent"); err == nil && st != nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(st.Value), 64); err == nil && v >= 0 && v <= 100 {
			minFreePct = v
		}
	}
	total, free, err := s.diskSpace(path)
	if err != nil {
		return fmt.Errorf("check disk space for %s: %w", path, err)
	}
	if total == 0 {
		return fmt.Errorf("%w: total disk capacity on %s is zero", ErrInsufficientDisk, path)
	}
	freePct := (float64(free) / float64(total)) * 100.0
	if freePct < minFreePct {
		return fmt.Errorf("%w: free disk %.2f%% on %s is below required %.2f%%", ErrInsufficientDisk, freePct, path, minFreePct)
	}
	return nil
}

func (s *Service) now() time.Time {
	if s.deps.NowFunc != nil {
		return s.deps.NowFunc()
	}
	return time.Now()
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UTC().UnixNano())
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.Contains(lower, "password") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "token") ||
		strings.Contains(lower, "key")
}
