package core

import "time"

// Host represents a managed Ubuntu Server machine. All state is keyed by host_id
// so multi-node expansion requires no schema rewrites.
type Host struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Hostname    string    `json:"hostname"`
	OSVersion   string    `json:"os_version"`
	CPUModel    string    `json:"cpu_model"`
	CPUCores    int       `json:"cpu_cores"`
	RAMTotalMB  int64     `json:"ram_total_mb"`
	SwapTotalMB int64     `json:"swap_total_mb"`
	DataPath    string    `json:"data_path"`
	BackupPath  string    `json:"backup_path"`
	IsLocal     bool      `json:"is_local"`
	ProfileJSON string    `json:"profile_json,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// BlockDevice describes a storage device detected on a host (NVMe/SSD vs HDD).
type BlockDevice struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Model      string `json:"model"`
	SizeBytes  int64  `json:"size_bytes"`
	Rotational bool   `json:"rotational"` // false = NVMe/SSD, true = HDD
	Transport  string `json:"transport"`  // nvme, sata, scsi, virtio, etc.
	MountPoint string `json:"mount_point,omitempty"`
	FSType     string `json:"fstype,omitempty"`
	FreeBytes  int64  `json:"free_bytes,omitempty"`
}

// NetworkInterface describes a host NIC detected during profiling.
type NetworkInterface struct {
	Name      string   `json:"name"`
	MAC       string   `json:"mac,omitempty"`
	Addresses []string `json:"addresses"`
	SpeedMbps int      `json:"speed_mbps,omitempty"`
	IsUp      bool     `json:"is_up"`
}

// HostProfile captures native Linux hardware & storage measurements.
type HostProfile struct {
	Hostname      string             `json:"hostname"`
	OSVersion     string             `json:"os_version"`
	KernelVersion string             `json:"kernel_version,omitempty"`
	CPUModel      string             `json:"cpu_model"`
	CPUCores      int                `json:"cpu_cores"`
	RAMTotalMB    int64              `json:"ram_total_mb"`
	RAMAvailMB    int64              `json:"ram_avail_mb"`
	SwapTotalMB   int64              `json:"swap_total_mb"`
	BlockDevices  []BlockDevice      `json:"block_devices"`
	Interfaces    []NetworkInterface `json:"interfaces"`
	CollectedAt   time.Time          `json:"collected_at"`
}

// GameResourceCap defines recommended resource limits for a game on a given host.
type GameResourceCap struct {
	GameID           string  `json:"game_id"`
	RAMReservationMB int64   `json:"ram_reservation_mb"`
	RAMLimitMB       int64   `json:"ram_limit_mb"`
	CPULimit         float64 `json:"cpu_limit"`
	Warning          string  `json:"warning,omitempty"`
}

// ProfileRecommendation contains suggested paths and resource caps derived from a HostProfile.
type ProfileRecommendation struct {
	DataPath        string                     `json:"data_path"`
	BackupPath      string                     `json:"backup_path"`
	OSReserveRAMMB  int64                      `json:"os_reserve_ram_mb"`
	UsableGameRAMMB int64                      `json:"usable_game_ram_mb"`
	GameCaps        map[string]GameResourceCap `json:"game_caps"`
	Notes           []string                   `json:"notes,omitempty"`
}

// InstanceStatus represents the lifecycle state of a game server instance.
type InstanceStatus string

const (
	StatusStopped     InstanceStatus = "stopped"
	StatusStarting    InstanceStatus = "starting"
	StatusRunning     InstanceStatus = "running"
	StatusStopping    InstanceStatus = "stopping"
	StatusUpdating    InstanceStatus = "updating"
	StatusRollingBack InstanceStatus = "rolling_back"
	StatusCrashed     InstanceStatus = "crashed"
	StatusUnknown     InstanceStatus = "unknown"
)

// Instance represents a deployed dedicated game server instance.
type Instance struct {
	ID                   string         `json:"id"`
	HostID               string         `json:"host_id"`
	Slug                 string         `json:"slug"`
	GameID               string         `json:"game_id"`
	DisplayName          string         `json:"display_name"`
	Image                string         `json:"image"`
	ImageDigest          string         `json:"image_digest,omitempty"`
	Status               InstanceStatus `json:"status"`
	DesiredState         string         `json:"desired_state"` // "running" | "stopped"
	AutoStart            bool           `json:"auto_start"`
	RAMReservationMB     int64          `json:"ram_reservation_mb"`
	RAMLimitMB           int64          `json:"ram_limit_mb"`
	CPULimit             float64        `json:"cpu_limit"`
	IdleTimeoutMin       int            `json:"idle_timeout_min"`
	DataDir              string         `json:"data_dir"`
	ConfigJSON           string         `json:"config_json"`
	EnvJSON              string         `json:"env_json"`
	CurrentVersion       string         `json:"current_version,omitempty"`
	AvailableVersion     string         `json:"available_version,omitempty"`
	UpdateAvailable      bool           `json:"update_available"`
	ApplyUpdateWhenEmpty bool           `json:"apply_update_when_empty"`
	RollbackAttempts     int            `json:"rollback_attempts"`
	LastCheckpointID     string         `json:"last_checkpoint_id,omitempty"`
	LastError            string         `json:"last_error,omitempty"`
	LastDiagnosisJSON    string         `json:"last_diagnosis_json,omitempty"`
	CreatedAt            time.Time      `json:"created_at"`
	UpdatedAt            time.Time      `json:"updated_at"`
}

// PortAllocation records a port reserved for an instance on a host.
// Internal-only ports (RCON 25575, Palworld REST 8212) must bind strictly to 127.0.0.1.
type PortAllocation struct {
	ID             int64     `json:"id"`
	HostID         string    `json:"host_id"`
	InstanceID     string    `json:"instance_id"`
	Purpose        string    `json:"purpose"`  // e.g., "game", "query", "rcon", "rest"
	Protocol       string    `json:"protocol"` // "tcp" | "udp"
	HostPort       int       `json:"host_port"`
	ContainerPort  int       `json:"container_port"`
	BindAddr       string    `json:"bind_addr"` // "0.0.0.0" | "127.0.0.1"
	ExactPortMatch bool      `json:"exact_port_match"`
	CreatedAt      time.Time `json:"created_at"`
}

// BackupKind classifies why a backup or checkpoint was created.
type BackupKind string

const (
	BackupKindManual    BackupKind = "manual"
	BackupKindScheduled BackupKind = "scheduled"
	BackupKindPreStop   BackupKind = "pre-stop"
	BackupKindPreUpdate BackupKind = "pre-update"
	BackupKindPreMod    BackupKind = "pre-mod"
	BackupKindPreConfig BackupKind = "pre-config"
)

// Backup represents a local archive (.tar.zst) or tagged auto-rollback checkpoint.
type Backup struct {
	ID                 string     `json:"id"`
	HostID             string     `json:"host_id"`
	InstanceID         string     `json:"instance_id"`
	Kind               BackupKind `json:"kind"`
	Tag                string     `json:"tag,omitempty"`
	ArchivePath        string     `json:"archive_path"`
	SizeBytes          int64      `json:"size_bytes"`
	SHA256             string     `json:"sha256,omitempty"`
	ImageDigest        string     `json:"image_digest,omitempty"`
	ConfigSnapshotJSON string     `json:"config_snapshot_json,omitempty"`
	Status             string     `json:"status"` // "completed" | "failed" | "restored"
	Notes              string     `json:"notes,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
}

// Setting is a key-value configuration record persisted in SQLite.
type Setting struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Encrypted bool      `json:"encrypted"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ActorType identifies the surface that initiated an operation.
type ActorType string

const (
	ActorCLI     ActorType = "cli"
	ActorWeb     ActorType = "web"
	ActorDiscord ActorType = "discord"
	ActorSystem  ActorType = "system"
	ActorMCP     ActorType = "mcp"
)

// Actor identifies who performed an audited action.
type Actor struct {
	Type ActorType `json:"type"`
	ID   string    `json:"id"`
}

// AuditEntry records every mutating operation routed through the typed service layer.
type AuditEntry struct {
	ID          int64     `json:"id"`
	Timestamp   time.Time `json:"timestamp"`
	HostID      string    `json:"host_id,omitempty"`
	InstanceID  string    `json:"instance_id,omitempty"`
	ActorType   ActorType `json:"actor_type"`
	ActorID     string    `json:"actor_id"`
	Action      string    `json:"action"`
	TargetType  string    `json:"target_type"`
	TargetID    string    `json:"target_id"`
	Status      string    `json:"status"` // "ok" | "error" | "denied"
	Summary     string    `json:"summary"`
	DetailsJSON string    `json:"details_json,omitempty"`
}

// CrashDiagnosis is a deterministic plain-English diagnosis of a container failure.
type CrashDiagnosis struct {
	Code       string   `json:"code"`
	Title      string   `json:"title"`
	Summary    string   `json:"summary"`
	Suggestion string   `json:"suggestion"`
	ExitCode   int      `json:"exit_code"`
	LogTail    []string `json:"log_tail,omitempty"`
}
