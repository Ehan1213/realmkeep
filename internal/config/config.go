package config

import (
	"os"
	"path/filepath"
)

// RuntimeConfig holds daemon/CLI runtime configuration.
type RuntimeConfig struct {
	DataDir    string
	DBPath     string
	ListenAddr string
	HostID     string
	LogLevel   string
	DevMode    bool
}

// Default returns sensible defaults, honoring REALMKEEP_* environment overrides.
func Default() RuntimeConfig {
	dataDir := envOr("REALMKEEP_DATA_DIR", "/srv/realmkeep")
	dbPath := envOr("REALMKEEP_DB_PATH", filepath.Join(dataDir, "realmkeep.db"))
	listenAddr := envOr("REALMKEEP_LISTEN_ADDR", "127.0.0.1:8080")
	hostID := envOr("REALMKEEP_HOST_ID", "local")
	logLevel := envOr("REALMKEEP_LOG_LEVEL", "info")
	devMode := os.Getenv("REALMKEEP_DEV") == "1" || os.Getenv("REALMKEEP_DEV") == "true"

	return RuntimeConfig{
		DataDir:    dataDir,
		DBPath:     dbPath,
		ListenAddr: listenAddr,
		HostID:     hostID,
		LogLevel:   logLevel,
		DevMode:    devMode,
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// ExportSchema represents the portable declarative realmkeep.yaml structure
// used for machine rebuilds and replication (implemented in Phase 3 & 5).
type ExportSchema struct {
	SchemaVersion int                    `json:"schema_version" yaml:"schema_version"`
	Host          map[string]any         `json:"host,omitempty" yaml:"host,omitempty"`
	Settings      map[string]string      `json:"settings,omitempty" yaml:"settings,omitempty"`
	Instances     []map[string]any       `json:"instances,omitempty" yaml:"instances,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty" yaml:"metadata,omitempty"`
}
