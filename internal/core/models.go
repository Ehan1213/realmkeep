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

// GameManifest defines a supported game in catalog/<game>/manifest.yaml.
type GameManifest struct {
	ID                string         `json:"id" yaml:"id"`
	Name              string         `json:"name" yaml:"name"`
	Description       string         `json:"description" yaml:"description"`
	Image             string         `json:"image" yaml:"image"`
	SteamAppID        string         `json:"steam_app_id,omitempty" yaml:"steam_app_id,omitempty"`
	QueryMode         string         `json:"query_mode" yaml:"query_mode"`   // "slp" | "rest" | "log-parser" | "dummy"
	UpdateMode        string         `json:"update_mode" yaml:"update_mode"` // "mojang-papermc" | "steam-acf" | "none"
	StartupTimeoutSec int            `json:"startup_timeout_sec" yaml:"startup_timeout_sec"`
	RAMFormula        RAMFormula     `json:"ram_formula" yaml:"ram_formula"`
	Ports             []PortSpec     `json:"ports" yaml:"ports"`
	ConfigSchema      []ConfigField  `json:"config_schema" yaml:"config_schema"`
	PreBackupHooks    []string       `json:"pre_backup_hooks,omitempty" yaml:"pre_backup_hooks,omitempty"`
	PostBackupHooks   []string       `json:"post_backup_hooks,omitempty" yaml:"post_backup_hooks,omitempty"`
	SaveImport        SaveImportRule `json:"save_import" yaml:"save_import"`
	ModDir            string         `json:"mod_dir,omitempty" yaml:"mod_dir,omitempty"`
	JoinNotes         string         `json:"join_notes,omitempty" yaml:"join_notes,omitempty"`
}

// RAMFormula describes recommended and warning memory thresholds for a game.
type RAMFormula struct {
	BaseMB        int64  `json:"base_mb" yaml:"base_mb"`
	PerPlayerMB   int64  `json:"per_player_mb" yaml:"per_player_mb"`
	RecommendedMB int64  `json:"recommended_mb" yaml:"recommended_mb"`
	WarningBelow  int64  `json:"warning_below_mb" yaml:"warning_below_mb"`
	WarningText   string `json:"warning_text,omitempty" yaml:"warning_text,omitempty"`
}

// PortSpec defines a port requirement in a game manifest.
type PortSpec struct {
	Purpose        string `json:"purpose" yaml:"purpose"`   // "game" | "query" | "rcon" | "rest"
	Protocol       string `json:"protocol" yaml:"protocol"` // "tcp" | "udp"
	ContainerPort  int    `json:"container_port" yaml:"container_port"`
	DefaultHost    int    `json:"default_host" yaml:"default_host"`
	Internal       bool   `json:"internal" yaml:"internal"`                 // true => BindAddr MUST be "127.0.0.1"
	ExactPortMatch bool   `json:"exact_port_match" yaml:"exact_port_match"` // true => HostPort == ContainerPort
}

// ConfigField describes an 80/20 configuration field in a game manifest.
type ConfigField struct {
	Key      string   `json:"key" yaml:"key"`
	Label    string   `json:"label" yaml:"label"`
	Type     string   `json:"type" yaml:"type"` // "string" | "int" | "bool" | "enum" | "password"
	Required bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Default  string   `json:"default,omitempty" yaml:"default,omitempty"`
	Options  []string `json:"options,omitempty" yaml:"options,omitempty"`
	Help     string   `json:"help,omitempty" yaml:"help,omitempty"`
	EnvVar   string   `json:"env_var,omitempty" yaml:"env_var,omitempty"`
	Advanced bool     `json:"advanced,omitempty" yaml:"advanced,omitempty"`
}

// SaveImportRule defines validation and placement rules for uploaded world saves.
type SaveImportRule struct {
	RequiredFiles      []string `json:"required_files,omitempty" yaml:"required_files,omitempty"`
	RequiredExtensions []string `json:"required_extensions,omitempty" yaml:"required_extensions,omitempty"`
	TargetSubdir       string   `json:"target_subdir" yaml:"target_subdir"`
	WorldNameConfigKey string   `json:"world_name_config_key,omitempty" yaml:"world_name_config_key,omitempty"`
}

// ComposeRenderParams provides inputs for rendering a game's compose.yml.tmpl.
type ComposeRenderParams struct {
	Instance Instance
	Ports    []PortAllocation
	Config   map[string]string
	Env      map[string]string
	PUID     int
	PGID     int
}

// SaveValidationResult reports whether an uploaded world save satisfies a game's import rules.
type SaveValidationResult struct {
	Valid         bool   `json:"valid"`
	MatchedFile   string `json:"matched_file,omitempty"`
	DetectedWorld string `json:"detected_world,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// DoctorStatus classifies a single diagnostic check outcome.
type DoctorStatus string

const (
	DoctorPass DoctorStatus = "pass"
	DoctorWarn DoctorStatus = "warn"
	DoctorFail DoctorStatus = "fail"
	DoctorSkip DoctorStatus = "skip"
)

// DoctorCheckResult represents a single check in a DoctorReport.
type DoctorCheckResult struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Status     DoctorStatus `json:"status"`
	Summary    string       `json:"summary"`
	Suggestion string       `json:"suggestion,omitempty"`
}

// DoctorReport aggregates all checks from a diagnostic run.
type DoctorReport struct {
	HostID      string              `json:"host_id"`
	Checks      []DoctorCheckResult `json:"checks"`
	GeneratedAt time.Time           `json:"generated_at"`
}

// DeployInstanceRequest defines inputs for Service.DeployInstance.
type DeployInstanceRequest struct {
	HostID           string            `json:"host_id"`
	Slug             string            `json:"slug"`
	GameID           string            `json:"game_id"`
	DisplayName      string            `json:"display_name"`
	AutoStart        bool              `json:"auto_start"`
	RAMReservationMB int64             `json:"ram_reservation_mb,omitempty"`
	RAMLimitMB       int64             `json:"ram_limit_mb,omitempty"`
	CPULimit         float64           `json:"cpu_limit,omitempty"`
	IdleTimeoutMin   int               `json:"idle_timeout_min,omitempty"`
	Config           map[string]string `json:"config,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	PortOverrides    map[string]int    `json:"port_overrides,omitempty"`
	StartAfterDeploy bool              `json:"start_after_deploy"`
}

// StartResult reports start outcome including any evicted idle servers.
type StartResult struct {
	Instance       *Instance `json:"instance"`
	EvictedSlugs   []string  `json:"evicted_slugs,omitempty"`
	ReclaimedRAMMB int64     `json:"reclaimed_ram_mb,omitempty"`
}

// InstanceUpdateResult pairs an instance identifier with its UpdateStatus.
type InstanceUpdateResult struct {
	InstanceID string       `json:"instance_id"`
	Slug       string       `json:"slug"`
	Status     UpdateStatus `json:"status"`
}

// RAMBreakdownItem describes an active instance occupying RAM.
type RAMBreakdownItem struct {
	InstanceID       string `json:"instance_id"`
	Slug             string `json:"slug"`
	RAMReservationMB int64  `json:"ram_reservation_mb"`
	OnlinePlayers    int    `json:"online_players"`
}
