package core

import (
	"context"
	"encoding/json"
	"fmt"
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
}

// Service is the single typed business-logic boundary through which CLI, Web UI,
// Discord bot, and future MCP calls flow. Every mutating action records an audit_log entry.
type Service struct {
	deps Dependencies
}

// NewService constructs a typed Service with the provided dependencies.
func NewService(deps Dependencies) (*Service, error) {
	if deps.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	return &Service{deps: deps}, nil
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

// Notify fans out a NotificationEvent to all configured notifiers.
func (s *Service) Notify(ctx context.Context, event NotificationEvent) error {
	if event.OccurredAt.IsZero() {
		event.OccurredAt = time.Now().UTC()
	}
	var firstErr error
	for _, n := range s.deps.Notifiers {
		if n == nil {
			continue
		}
		if err := n.Send(ctx, event); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("notifier %s: %w", n.Name(), err)
		}
	}
	return firstErr
}
