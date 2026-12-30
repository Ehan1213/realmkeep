package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
	_ "modernc.org/sqlite"
)

// Compile-time check that SQLiteStore satisfies core.Store.
var _ core.Store = (*SQLiteStore)(nil)

// SQLiteStore implements core.Store backed by SQLite (pure Go, no CGO).
type SQLiteStore struct {
	db *sql.DB
}

// Open opens (or creates) a SQLite database at path, configures pragmas, and runs migrations.
// Use ":memory:" for ephemeral test databases.
func Open(ctx context.Context, path string) (*SQLiteStore, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: database path is required", core.ErrInvalidInput)
	}
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, fmt.Errorf("create db parent dir: %w", err)
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}

	// Single connection eliminates SQLITE_BUSY write contention and works identically for :memory:.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA busy_timeout = 5000;",
	}
	if path != ":memory:" {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL;")
	}
	pragmas = append(pragmas,
		"PRAGMA foreign_keys = ON;",
		"PRAGMA synchronous = NORMAL;",
	)
	for _, p := range pragmas {
		if err := retryOnBusy(ctx, func() error {
			_, err := db.ExecContext(ctx, p)
			return err
		}); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec pragma %q: %w", p, err)
		}
	}

	s := &SQLiteStore{db: db}
	if err := s.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying *sql.DB for advanced queries or diagnostics.
func (s *SQLiteStore) DB() *sql.DB {
	return s.db
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "CHECK constraint failed") ||
		strings.Contains(msg, "FOREIGN KEY constraint failed")
}

func isBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_locked")
}

func retryOnBusy(ctx context.Context, fn func() error) error {
	const maxWait = 5 * time.Second
	deadline := time.Now().Add(maxWait)
	backoff := 10 * time.Millisecond
	for {
		err := fn()
		if err == nil || !isBusyErr(err) {
			return err
		}
		if time.Now().After(deadline) {
			return err
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 100*time.Millisecond {
			backoff *= 2
			if backoff > 100*time.Millisecond {
				backoff = 100 * time.Millisecond
			}
		}
	}
}

// UpsertHost inserts or updates a host record.
func (s *SQLiteStore) UpsertHost(ctx context.Context, host *core.Host) error {
	now := time.Now().UTC()
	if host.CreatedAt.IsZero() {
		host.CreatedAt = now
	}
	host.UpdatedAt = now
	if host.ProfileJSON == "" {
		host.ProfileJSON = "{}"
	}
	if host.DataPath == "" {
		host.DataPath = "/srv/realmkeep/games"
	}
	if host.BackupPath == "" {
		host.BackupPath = "/srv/realmkeep/backups"
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO hosts (
			id, name, hostname, os_version, cpu_model, cpu_cores,
			ram_total_mb, swap_total_mb, data_path, backup_path,
			is_local, profile_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			hostname = excluded.hostname,
			os_version = excluded.os_version,
			cpu_model = excluded.cpu_model,
			cpu_cores = excluded.cpu_cores,
			ram_total_mb = excluded.ram_total_mb,
			swap_total_mb = excluded.swap_total_mb,
			data_path = excluded.data_path,
			backup_path = excluded.backup_path,
			is_local = excluded.is_local,
			profile_json = excluded.profile_json,
			updated_at = excluded.updated_at
	`,
		host.ID, host.Name, host.Hostname, host.OSVersion, host.CPUModel, host.CPUCores,
		host.RAMTotalMB, host.SwapTotalMB, host.DataPath, host.BackupPath,
		boolToInt(host.IsLocal), host.ProfileJSON, formatTime(host.CreatedAt), formatTime(host.UpdatedAt),
	)
	return err
}

// GetHost fetches a host by ID.
func (s *SQLiteStore) GetHost(ctx context.Context, id string) (*core.Host, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, hostname, os_version, cpu_model, cpu_cores,
		       ram_total_mb, swap_total_mb, data_path, backup_path,
		       is_local, profile_json, created_at, updated_at
		FROM hosts WHERE id = ?
	`, id)

	var h core.Host
	var isLocal int
	var createdAt, updatedAt string
	err := row.Scan(
		&h.ID, &h.Name, &h.Hostname, &h.OSVersion, &h.CPUModel, &h.CPUCores,
		&h.RAMTotalMB, &h.SwapTotalMB, &h.DataPath, &h.BackupPath,
		&isLocal, &h.ProfileJSON, &createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	h.IsLocal = isLocal == 1
	h.CreatedAt = parseTime(createdAt)
	h.UpdatedAt = parseTime(updatedAt)
	return &h, nil
}

// ListHosts returns all registered hosts ordered by creation time.
func (s *SQLiteStore) ListHosts(ctx context.Context) ([]core.Host, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, hostname, os_version, cpu_model, cpu_cores,
		       ram_total_mb, swap_total_mb, data_path, backup_path,
		       is_local, profile_json, created_at, updated_at
		FROM hosts ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hosts []core.Host
	for rows.Next() {
		var h core.Host
		var isLocal int
		var createdAt, updatedAt string
		if err := rows.Scan(
			&h.ID, &h.Name, &h.Hostname, &h.OSVersion, &h.CPUModel, &h.CPUCores,
			&h.RAMTotalMB, &h.SwapTotalMB, &h.DataPath, &h.BackupPath,
			&isLocal, &h.ProfileJSON, &createdAt, &updatedAt,
		); err != nil {
			return nil, err
		}
		h.IsLocal = isLocal == 1
		h.CreatedAt = parseTime(createdAt)
		h.UpdatedAt = parseTime(updatedAt)
		hosts = append(hosts, h)
	}
	return hosts, rows.Err()
}

// CreateInstance inserts a new game server instance.
func (s *SQLiteStore) CreateInstance(ctx context.Context, inst *core.Instance) error {
	now := time.Now().UTC()
	if inst.CreatedAt.IsZero() {
		inst.CreatedAt = now
	}
	inst.UpdatedAt = now
	if inst.Status == "" {
		inst.Status = core.StatusStopped
	}
	if inst.DesiredState == "" {
		inst.DesiredState = "stopped"
	}
	if inst.ConfigJSON == "" {
		inst.ConfigJSON = "{}"
	}
	if inst.EnvJSON == "" {
		inst.EnvJSON = "{}"
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO instances (
			id, host_id, slug, game_id, display_name, image, image_digest,
			status, desired_state, auto_start, ram_reservation_mb, ram_limit_mb,
			cpu_limit, idle_timeout_min, data_dir, config_json, env_json,
			current_version, available_version, update_available, apply_update_when_empty,
			rollback_attempts, last_checkpoint_id, last_error, last_diagnosis_json,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		inst.ID, inst.HostID, inst.Slug, inst.GameID, inst.DisplayName, inst.Image, inst.ImageDigest,
		string(inst.Status), inst.DesiredState, boolToInt(inst.AutoStart), inst.RAMReservationMB, inst.RAMLimitMB,
		inst.CPULimit, inst.IdleTimeoutMin, inst.DataDir, inst.ConfigJSON, inst.EnvJSON,
		inst.CurrentVersion, inst.AvailableVersion, boolToInt(inst.UpdateAvailable), boolToInt(inst.ApplyUpdateWhenEmpty),
		inst.RollbackAttempts, inst.LastCheckpointID, inst.LastError, inst.LastDiagnosisJSON,
		formatTime(inst.CreatedAt), formatTime(inst.UpdatedAt),
	)
	if isConstraintErr(err) {
		return fmt.Errorf("%w: %v", core.ErrConflict, err)
	}
	return err
}

func scanInstance(scanner interface{ Scan(...any) error }) (*core.Instance, error) {
	var inst core.Instance
	var status string
	var autoStart, updateAvail, applyWhenEmpty int
	var createdAt, updatedAt string
	err := scanner.Scan(
		&inst.ID, &inst.HostID, &inst.Slug, &inst.GameID, &inst.DisplayName, &inst.Image, &inst.ImageDigest,
		&status, &inst.DesiredState, &autoStart, &inst.RAMReservationMB, &inst.RAMLimitMB,
		&inst.CPULimit, &inst.IdleTimeoutMin, &inst.DataDir, &inst.ConfigJSON, &inst.EnvJSON,
		&inst.CurrentVersion, &inst.AvailableVersion, &updateAvail, &applyWhenEmpty,
		&inst.RollbackAttempts, &inst.LastCheckpointID, &inst.LastError, &inst.LastDiagnosisJSON,
		&createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	inst.Status = core.InstanceStatus(status)
	inst.AutoStart = autoStart == 1
	inst.UpdateAvailable = updateAvail == 1
	inst.ApplyUpdateWhenEmpty = applyWhenEmpty == 1
	inst.CreatedAt = parseTime(createdAt)
	inst.UpdatedAt = parseTime(updatedAt)
	return &inst, nil
}

const instanceSelectCols = `
	id, host_id, slug, game_id, display_name, image, image_digest,
	status, desired_state, auto_start, ram_reservation_mb, ram_limit_mb,
	cpu_limit, idle_timeout_min, data_dir, config_json, env_json,
	current_version, available_version, update_available, apply_update_when_empty,
	rollback_attempts, last_checkpoint_id, last_error, last_diagnosis_json,
	created_at, updated_at
`

// GetInstance fetches an instance by ID.
func (s *SQLiteStore) GetInstance(ctx context.Context, id string) (*core.Instance, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+instanceSelectCols+` FROM instances WHERE id = ?`, id)
	inst, err := scanInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	return inst, err
}

// GetInstanceBySlug fetches an instance by host_id and slug.
func (s *SQLiteStore) GetInstanceBySlug(ctx context.Context, hostID, slug string) (*core.Instance, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+instanceSelectCols+` FROM instances WHERE host_id = ? AND slug = ?`, hostID, slug)
	inst, err := scanInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	return inst, err
}

// ListInstances returns instances for a host, or all instances if hostID is empty.
func (s *SQLiteStore) ListInstances(ctx context.Context, hostID string) ([]core.Instance, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if hostID == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+instanceSelectCols+` FROM instances ORDER BY created_at ASC`)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+instanceSelectCols+` FROM instances WHERE host_id = ? ORDER BY created_at ASC`, hostID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []core.Instance
	for rows.Next() {
		inst, err := scanInstance(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, *inst)
	}
	return result, rows.Err()
}

// UpdateInstance updates mutable fields on an existing instance.
func (s *SQLiteStore) UpdateInstance(ctx context.Context, inst *core.Instance) error {
	inst.UpdatedAt = time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		UPDATE instances SET
			display_name = ?, image = ?, image_digest = ?, status = ?, desired_state = ?,
			auto_start = ?, ram_reservation_mb = ?, ram_limit_mb = ?, cpu_limit = ?,
			idle_timeout_min = ?, data_dir = ?, config_json = ?, env_json = ?,
			current_version = ?, available_version = ?, update_available = ?,
			apply_update_when_empty = ?, rollback_attempts = ?, last_checkpoint_id = ?,
			last_error = ?, last_diagnosis_json = ?, updated_at = ?
		WHERE id = ?
	`,
		inst.DisplayName, inst.Image, inst.ImageDigest, string(inst.Status), inst.DesiredState,
		boolToInt(inst.AutoStart), inst.RAMReservationMB, inst.RAMLimitMB, inst.CPULimit,
		inst.IdleTimeoutMin, inst.DataDir, inst.ConfigJSON, inst.EnvJSON,
		inst.CurrentVersion, inst.AvailableVersion, boolToInt(inst.UpdateAvailable),
		boolToInt(inst.ApplyUpdateWhenEmpty), inst.RollbackAttempts, inst.LastCheckpointID,
		inst.LastError, inst.LastDiagnosisJSON, formatTime(inst.UpdatedAt),
		inst.ID,
	)
	if err != nil {
		if isConstraintErr(err) {
			return fmt.Errorf("%w: %v", core.ErrConflict, err)
		}
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// DeleteInstance removes an instance and cascades port allocations and backup rows.
func (s *SQLiteStore) DeleteInstance(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM instances WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// AllocatePort registers a port allocation for an instance, enforcing host+protocol+port uniqueness.
func (s *SQLiteStore) AllocatePort(ctx context.Context, alloc *core.PortAllocation) error {
	if alloc.CreatedAt.IsZero() {
		alloc.CreatedAt = time.Now().UTC()
	}
	if alloc.BindAddr == "" {
		alloc.BindAddr = "0.0.0.0"
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO port_allocations (
			host_id, instance_id, purpose, protocol, host_port, container_port,
			bind_addr, exact_port_match, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		alloc.HostID, alloc.InstanceID, alloc.Purpose, alloc.Protocol, alloc.HostPort,
		alloc.ContainerPort, alloc.BindAddr, boolToInt(alloc.ExactPortMatch), formatTime(alloc.CreatedAt),
	)
	if err != nil {
		if isConstraintErr(err) {
			return fmt.Errorf("%w: %v", core.ErrConflict, err)
		}
		return err
	}
	id, err := res.LastInsertId()
	if err == nil {
		alloc.ID = id
	}
	return nil
}

func scanPortAllocations(rows *sql.Rows) ([]core.PortAllocation, error) {
	var out []core.PortAllocation
	for rows.Next() {
		var p core.PortAllocation
		var exact int
		var createdAt string
		if err := rows.Scan(
			&p.ID, &p.HostID, &p.InstanceID, &p.Purpose, &p.Protocol,
			&p.HostPort, &p.ContainerPort, &p.BindAddr, &exact, &createdAt,
		); err != nil {
			return nil, err
		}
		p.ExactPortMatch = exact == 1
		p.CreatedAt = parseTime(createdAt)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPorts returns all allocated ports on a host.
func (s *SQLiteStore) ListPorts(ctx context.Context, hostID string) ([]core.PortAllocation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, host_id, instance_id, purpose, protocol, host_port, container_port,
		       bind_addr, exact_port_match, created_at
		FROM port_allocations WHERE host_id = ? ORDER BY host_port ASC, protocol ASC
	`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPortAllocations(rows)
}

// ListInstancePorts returns all allocated ports for a specific instance.
func (s *SQLiteStore) ListInstancePorts(ctx context.Context, instanceID string) ([]core.PortAllocation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, host_id, instance_id, purpose, protocol, host_port, container_port,
		       bind_addr, exact_port_match, created_at
		FROM port_allocations WHERE instance_id = ? ORDER BY host_port ASC, protocol ASC
	`, instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPortAllocations(rows)
}

// ReleaseInstancePorts deletes all port allocations belonging to an instance.
func (s *SQLiteStore) ReleaseInstancePorts(ctx context.Context, instanceID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM port_allocations WHERE instance_id = ?`, instanceID)
	return err
}

// CreateBackup records a completed or failed backup/checkpoint.
func (s *SQLiteStore) CreateBackup(ctx context.Context, b *core.Backup) error {
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now().UTC()
	}
	if b.Status == "" {
		b.Status = "completed"
	}
	if b.ConfigSnapshotJSON == "" {
		b.ConfigSnapshotJSON = "{}"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backups (
			id, host_id, instance_id, kind, tag, archive_path, size_bytes,
			sha256, image_digest, config_snapshot_json, status, notes, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		b.ID, b.HostID, b.InstanceID, string(b.Kind), b.Tag, b.ArchivePath, b.SizeBytes,
		b.SHA256, b.ImageDigest, b.ConfigSnapshotJSON, b.Status, b.Notes, formatTime(b.CreatedAt),
	)
	if isConstraintErr(err) {
		return fmt.Errorf("%w: %v", core.ErrConflict, err)
	}
	return err
}

// GetBackup fetches a backup record by ID.
func (s *SQLiteStore) GetBackup(ctx context.Context, id string) (*core.Backup, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, host_id, instance_id, kind, tag, archive_path, size_bytes,
		       sha256, image_digest, config_snapshot_json, status, notes, created_at
		FROM backups WHERE id = ?
	`, id)
	var b core.Backup
	var kind, createdAt string
	err := row.Scan(
		&b.ID, &b.HostID, &b.InstanceID, &kind, &b.Tag, &b.ArchivePath, &b.SizeBytes,
		&b.SHA256, &b.ImageDigest, &b.ConfigSnapshotJSON, &b.Status, &b.Notes, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	b.Kind = core.BackupKind(kind)
	b.CreatedAt = parseTime(createdAt)
	return &b, nil
}

// ListBackups lists backups for an instance newest-first.
func (s *SQLiteStore) ListBackups(ctx context.Context, instanceID string) ([]core.Backup, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, host_id, instance_id, kind, tag, archive_path, size_bytes,
		       sha256, image_digest, config_snapshot_json, status, notes, created_at
		FROM backups WHERE instance_id = ? ORDER BY created_at DESC
	`, instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.Backup
	for rows.Next() {
		var b core.Backup
		var kind, createdAt string
		if err := rows.Scan(
			&b.ID, &b.HostID, &b.InstanceID, &kind, &b.Tag, &b.ArchivePath, &b.SizeBytes,
			&b.SHA256, &b.ImageDigest, &b.ConfigSnapshotJSON, &b.Status, &b.Notes, &createdAt,
		); err != nil {
			return nil, err
		}
		b.Kind = core.BackupKind(kind)
		b.CreatedAt = parseTime(createdAt)
		out = append(out, b)
	}
	return out, rows.Err()
}

// DeleteBackup removes a backup metadata record by ID.
func (s *SQLiteStore) DeleteBackup(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM backups WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// SetSetting upserts a key-value setting.
func (s *SQLiteStore) SetSetting(ctx context.Context, setting core.Setting) error {
	if setting.UpdatedAt.IsZero() {
		setting.UpdatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value, encrypted, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			encrypted = excluded.encrypted,
			updated_at = excluded.updated_at
	`, setting.Key, setting.Value, boolToInt(setting.Encrypted), formatTime(setting.UpdatedAt))
	return err
}

// GetSetting retrieves a single setting by key.
func (s *SQLiteStore) GetSetting(ctx context.Context, key string) (*core.Setting, error) {
	row := s.db.QueryRowContext(ctx, `SELECT key, value, encrypted, updated_at FROM settings WHERE key = ?`, key)
	var st core.Setting
	var enc int
	var updatedAt string
	err := row.Scan(&st.Key, &st.Value, &enc, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	st.Encrypted = enc == 1
	st.UpdatedAt = parseTime(updatedAt)
	return &st, nil
}

// ListSettings returns all stored settings ordered by key.
func (s *SQLiteStore) ListSettings(ctx context.Context) ([]core.Setting, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value, encrypted, updated_at FROM settings ORDER BY key ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.Setting
	for rows.Next() {
		var st core.Setting
		var enc int
		var updatedAt string
		if err := rows.Scan(&st.Key, &st.Value, &enc, &updatedAt); err != nil {
			return nil, err
		}
		st.Encrypted = enc == 1
		st.UpdatedAt = parseTime(updatedAt)
		out = append(out, st)
	}
	return out, rows.Err()
}

// AppendAudit inserts an immutable audit log entry.
func (s *SQLiteStore) AppendAudit(ctx context.Context, entry *core.AuditEntry) error {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_log (
			timestamp, host_id, instance_id, actor_type, actor_id,
			action, target_type, target_id, status, summary, details_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		formatTime(entry.Timestamp), entry.HostID, entry.InstanceID, string(entry.ActorType), entry.ActorID,
		entry.Action, entry.TargetType, entry.TargetID, entry.Status, entry.Summary, entry.DetailsJSON,
	)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err == nil {
		entry.ID = id
	}
	return nil
}

// ListAudit returns the most recent audit entries up to limit (defaults to 100 if <= 0).
func (s *SQLiteStore) ListAudit(ctx context.Context, limit int) ([]core.AuditEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, timestamp, host_id, instance_id, actor_type, actor_id,
		       action, target_type, target_id, status, summary, details_json
		FROM audit_log
		ORDER BY timestamp DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.AuditEntry
	for rows.Next() {
		var e core.AuditEntry
		var ts, actorType string
		if err := rows.Scan(
			&e.ID, &ts, &e.HostID, &e.InstanceID, &actorType, &e.ActorID,
			&e.Action, &e.TargetType, &e.TargetID, &e.Status, &e.Summary, &e.DetailsJSON,
		); err != nil {
			return nil, err
		}
		e.Timestamp = parseTime(ts)
		e.ActorType = core.ActorType(actorType)
		out = append(out, e)
	}
	return out, rows.Err()
}
