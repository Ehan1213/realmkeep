package core

import (
	"context"
	"io"
	"time"
)

// Profiler inspects host hardware and storage and recommends safe resource limits.
type Profiler interface {
	Profile(ctx context.Context) (*HostProfile, error)
	Recommend(profile *HostProfile) (*ProfileRecommendation, error)
}

// DeployRequest holds the rendered Compose file and metadata required to deploy an instance.
type DeployRequest struct {
	InstanceID  string
	WorkDir     string
	ComposeYAML []byte
	Pull        bool
}

// ContainerInfo captures container lifecycle metadata returned by Docker.
type ContainerInfo struct {
	ID          string
	Name        string
	Image       string
	ImageDigest string
	State       string // created, running, exited, restarting, dead
	ExitCode    int
	OOMKilled   bool
	StartedAt   time.Time
	FinishedAt  time.Time
	Health      string // none, starting, healthy, unhealthy
}

// ContainerStats captures live resource usage for a running container.
type ContainerStats struct {
	CPUPercent    float64
	MemoryUsageMB int64
	MemoryLimitMB int64
}

// LogOptions controls container log retrieval and streaming.
type LogOptions struct {
	Follow     bool
	Tail       int
	Since      time.Time
	Timestamps bool
}

// ExecResult contains stdout/stderr and exit code from a container exec invocation.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// DockerRunner manages game containers via Docker API / Compose.
type DockerRunner interface {
	Deploy(ctx context.Context, req DeployRequest) (*ContainerInfo, error)
	Start(ctx context.Context, instanceID string) error
	Stop(ctx context.Context, instanceID string, timeout time.Duration) error
	Restart(ctx context.Context, instanceID string, timeout time.Duration) error
	Remove(ctx context.Context, instanceID string, removeVolumes bool) error
	Inspect(ctx context.Context, instanceID string) (*ContainerInfo, error)
	Stats(ctx context.Context, instanceID string) (*ContainerStats, error)
	Logs(ctx context.Context, instanceID string, opts LogOptions) (io.ReadCloser, error)
	Exec(ctx context.Context, instanceID string, cmd []string) (*ExecResult, error)
	PullImage(ctx context.Context, image string) (digest string, err error)
}

// ProvisionRequest defines inputs for a disposable Ansible provisioning run.
type ProvisionRequest struct {
	HostID    string
	Playbook  string
	Tags      []string
	ExtraVars map[string]any
	CheckMode bool
}

// ProvisionResult reports the outcome of a disposable Ansible run.
type ProvisionResult struct {
	Succeeded bool
	Changed   int
	Failed    int
	Duration  time.Duration
}

// AnsibleRunner executes playbooks inside a digest-pinned disposable container
// over ephemeral loopback SSH (127.0.0.1).
type AnsibleRunner interface {
	Run(ctx context.Context, req ProvisionRequest, out io.Writer) (*ProvisionResult, error)
	CleanupKeys(ctx context.Context) error
}

// PortRule defines a host firewall rule.
type PortRule struct {
	Port     int
	Protocol string // "tcp" | "udp"
	Action   string // "allow" | "deny"
	From     string // optional CIDR or "any"
	Comment  string
}

// FirewallCheck reports UFW and DOCKER-USER firewall integrity.
type FirewallCheck struct {
	UFWActive        bool
	DockerUserExists bool
	Issues           []string
}

// Firewall manages UFW and verifies DOCKER-USER isolation rules.
type Firewall interface {
	AllowPort(ctx context.Context, rule PortRule) error
	DenyPort(ctx context.Context, rule PortRule) error
	ListRules(ctx context.Context) ([]PortRule, error)
	VerifyDockerUserChain(ctx context.Context) (*FirewallCheck, error)
}

// QueryTarget specifies how to query an instance for online player counts.
type QueryTarget struct {
	InstanceID string
	GameID     string
	Address    string
	Port       int
	Password   string
	Meta       map[string]string
}

// PlayerInfo describes a single connected player.
type PlayerInfo struct {
	Name   string `json:"name"`
	ID     string `json:"id,omitempty"`
	PingMs int    `json:"ping_ms,omitempty"`
}

// PlayerStatus reports the active player state of a game server.
type PlayerStatus struct {
	Online      int          `json:"online"`
	Max         int          `json:"max"`
	Players     []PlayerInfo `json:"players,omitempty"`
	ServerName  string       `json:"server_name,omitempty"`
	Version     string       `json:"version,omitempty"`
	Source      string       `json:"source"` // "slp", "rcon", "rest", "log-parser", "manual"
	CollectedAt time.Time    `json:"collected_at"`
}

// QueryClient retrieves online player counts for a specific game protocol.
type QueryClient interface {
	QueryPlayers(ctx context.Context, target QueryTarget) (*PlayerStatus, error)
}

// UpdateTarget specifies what local installation to check against upstream versions.
type UpdateTarget struct {
	InstanceID     string
	GameID         string
	DataDir        string
	CurrentVersion string
	SteamAppID     string
	Channel        string // e.g., "PAPER", "FABRIC", "VANILLA", "public"
}

// UpdateStatus describes whether a newer game server version is available upstream.
type UpdateStatus struct {
	CurrentVersion  string    `json:"current_version"`
	LatestVersion   string    `json:"latest_version"`
	UpdateAvailable bool      `json:"update_available"`
	ReleaseURL      string    `json:"release_url,omitempty"`
	CheckedAt       time.Time `json:"checked_at"`
}

// UpdateChecker checks upstream sources (SteamCMD, Mojang, PaperMC) without restarting servers.
type UpdateChecker interface {
	CheckUpdate(ctx context.Context, target UpdateTarget) (*UpdateStatus, error)
}

// BackupSaveRequest instructs a BackupDestination to store an archive.
type BackupSaveRequest struct {
	HostID     string
	InstanceID string
	Kind       BackupKind
	Tag        string
	SourceDir  string
	Metadata   map[string]string
}

// BackupRestoreRequest instructs a BackupDestination to restore an archive to a target directory.
type BackupRestoreRequest struct {
	ArchivePath string
	TargetDir   string
	UID         int
	GID         int
}

// BackupArtifact describes a stored backup archive.
type BackupArtifact struct {
	Path      string
	SizeBytes int64
	SHA256    string
	CreatedAt time.Time
}

// BackupDestination abstracts backup storage (local .tar.zst in v1; rclone in v1.1).
type BackupDestination interface {
	Name() string
	Save(ctx context.Context, req BackupSaveRequest) (*BackupArtifact, error)
	Restore(ctx context.Context, req BackupRestoreRequest) error
	List(ctx context.Context, hostID, instanceID string) ([]BackupArtifact, error)
	Delete(ctx context.Context, archivePath string) error
	Open(ctx context.Context, archivePath string) (io.ReadCloser, error)
}

// NotificationSeverity classifies alert urgency.
type NotificationSeverity string

const (
	SeverityInfo     NotificationSeverity = "info"
	SeverityWarning  NotificationSeverity = "warning"
	SeverityCritical NotificationSeverity = "critical"
)

// NotificationEvent is dispatched to Notifiers (e.g., Discord @Admin alerts).
type NotificationEvent struct {
	Type       string               `json:"type"` // e.g., "rollback_alert", "disk_warning", "update_available"
	Severity   NotificationSeverity `json:"severity"`
	HostID     string               `json:"host_id,omitempty"`
	InstanceID string               `json:"instance_id,omitempty"`
	Title      string               `json:"title"`
	Message    string               `json:"message"`
	Diagnosis  *CrashDiagnosis      `json:"diagnosis,omitempty"`
	Fields     map[string]string    `json:"fields,omitempty"`
	OccurredAt time.Time            `json:"occurred_at"`
}

// Notifier delivers alerts and lifecycle notifications (e.g., Discord bot).
type Notifier interface {
	Name() string
	Send(ctx context.Context, event NotificationEvent) error
}

// CatalogProvider supplies game manifests, config validation, save validation, and Compose rendering.
type CatalogProvider interface {
	GetGame(gameID string) (*GameManifest, error)
	ListGames() ([]GameManifest, error)
	RenderCompose(gameID string, params ComposeRenderParams) ([]byte, error)
	ValidateConfig(gameID string, cfg map[string]string) error
	ValidateSaveFiles(gameID string, paths []string) (*SaveValidationResult, error)
}

// CrashTranslator translates container exit status and logs into plain-English diagnoses.
type CrashTranslator interface {
	Diagnose(gameID string, exitCode int, oomKilled bool, logTail []string) *CrashDiagnosis
}

// DoctorRunner executes host networking, firewall, disk, and SMART diagnostic checks.
type DoctorRunner interface {
	Run(ctx context.Context, hostID string) (*DoctorReport, error)
}

// LogIngestor feeds container stdout lines into a log-based player tracker (e.g. Dragonwilds).
type LogIngestor interface {
	IngestLine(instanceID, line string)
}

// ManualPlayerOverride supports manual player-count overrides and resets for log-tracked games.
type ManualPlayerOverride interface {
	SetManualCount(instanceID string, count int)
	ClearManualCount(instanceID string)
}

// PlayerTrackerResetter clears tracked player state for an instance when stopped, restarted, or evicted.
type PlayerTrackerResetter interface {
	Reset(instanceID string)
}
