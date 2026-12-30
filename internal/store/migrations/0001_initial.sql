-- 0001_initial.sql: Initial realmkeep SQLite schema.
-- All resource tables are keyed by host_id to support future multi-host expansion without rewrites.

CREATE TABLE IF NOT EXISTS hosts (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    hostname      TEXT NOT NULL DEFAULT '',
    os_version    TEXT NOT NULL DEFAULT '',
    cpu_model     TEXT NOT NULL DEFAULT '',
    cpu_cores     INTEGER NOT NULL DEFAULT 0,
    ram_total_mb  INTEGER NOT NULL DEFAULT 0,
    swap_total_mb INTEGER NOT NULL DEFAULT 0,
    data_path     TEXT NOT NULL DEFAULT '/srv/realmkeep/games',
    backup_path   TEXT NOT NULL DEFAULT '/srv/realmkeep/backups',
    is_local      INTEGER NOT NULL DEFAULT 1 CHECK (is_local IN (0, 1)),
    profile_json  TEXT NOT NULL DEFAULT '{}',
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS instances (
    id                      TEXT PRIMARY KEY,
    host_id                 TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    slug                    TEXT NOT NULL,
    game_id                 TEXT NOT NULL,
    display_name            TEXT NOT NULL,
    image                   TEXT NOT NULL,
    image_digest            TEXT NOT NULL DEFAULT '',
    status                  TEXT NOT NULL DEFAULT 'stopped',
    desired_state           TEXT NOT NULL DEFAULT 'stopped' CHECK (desired_state IN ('running', 'stopped')),
    auto_start              INTEGER NOT NULL DEFAULT 0 CHECK (auto_start IN (0, 1)),
    ram_reservation_mb      INTEGER NOT NULL DEFAULT 0,
    ram_limit_mb            INTEGER NOT NULL DEFAULT 0,
    cpu_limit               REAL NOT NULL DEFAULT 0,
    idle_timeout_min        INTEGER NOT NULL DEFAULT 0,
    data_dir                TEXT NOT NULL,
    config_json             TEXT NOT NULL DEFAULT '{}',
    env_json                TEXT NOT NULL DEFAULT '{}',
    current_version         TEXT NOT NULL DEFAULT '',
    available_version       TEXT NOT NULL DEFAULT '',
    update_available        INTEGER NOT NULL DEFAULT 0 CHECK (update_available IN (0, 1)),
    apply_update_when_empty INTEGER NOT NULL DEFAULT 0 CHECK (apply_update_when_empty IN (0, 1)),
    rollback_attempts       INTEGER NOT NULL DEFAULT 0,
    last_checkpoint_id      TEXT NOT NULL DEFAULT '',
    last_error              TEXT NOT NULL DEFAULT '',
    last_diagnosis_json     TEXT NOT NULL DEFAULT '',
    created_at              TEXT NOT NULL,
    updated_at              TEXT NOT NULL,
    UNIQUE (host_id, slug)
);

CREATE INDEX IF NOT EXISTS idx_instances_host_id ON instances(host_id);

CREATE TABLE IF NOT EXISTS port_allocations (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id          TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    instance_id      TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
    purpose          TEXT NOT NULL,
    protocol         TEXT NOT NULL CHECK (protocol IN ('tcp', 'udp')),
    host_port        INTEGER NOT NULL CHECK (host_port BETWEEN 1 AND 65535),
    container_port   INTEGER NOT NULL CHECK (container_port BETWEEN 1 AND 65535),
    bind_addr        TEXT NOT NULL DEFAULT '0.0.0.0',
    exact_port_match INTEGER NOT NULL DEFAULT 0 CHECK (exact_port_match IN (0, 1)),
    created_at       TEXT NOT NULL,
    UNIQUE (host_id, protocol, host_port),
    CHECK (exact_port_match = 0 OR host_port = container_port)
);

CREATE INDEX IF NOT EXISTS idx_port_allocations_instance_id ON port_allocations(instance_id);

CREATE TABLE IF NOT EXISTS backups (
    id                   TEXT PRIMARY KEY,
    host_id              TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    instance_id          TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
    kind                 TEXT NOT NULL CHECK (kind IN ('manual', 'scheduled', 'pre-stop', 'pre-update', 'pre-mod', 'pre-config')),
    tag                  TEXT NOT NULL DEFAULT '',
    archive_path         TEXT NOT NULL,
    size_bytes           INTEGER NOT NULL DEFAULT 0,
    sha256               TEXT NOT NULL DEFAULT '',
    image_digest         TEXT NOT NULL DEFAULT '',
    config_snapshot_json TEXT NOT NULL DEFAULT '{}',
    status               TEXT NOT NULL DEFAULT 'completed' CHECK (status IN ('completed', 'failed', 'restored')),
    notes                TEXT NOT NULL DEFAULT '',
    created_at           TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_backups_instance_created ON backups(instance_id, created_at DESC);

CREATE TABLE IF NOT EXISTS settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    encrypted  INTEGER NOT NULL DEFAULT 0 CHECK (encrypted IN (0, 1)),
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audit_log (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp    TEXT NOT NULL,
    host_id      TEXT NOT NULL DEFAULT '',
    instance_id  TEXT NOT NULL DEFAULT '',
    actor_type   TEXT NOT NULL CHECK (actor_type IN ('cli', 'web', 'discord', 'system', 'mcp')),
    actor_id     TEXT NOT NULL,
    action       TEXT NOT NULL,
    target_type  TEXT NOT NULL,
    target_id    TEXT NOT NULL,
    status       TEXT NOT NULL CHECK (status IN ('ok', 'error', 'denied')),
    summary      TEXT NOT NULL DEFAULT '',
    details_json TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_audit_log_timestamp ON audit_log(timestamp DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_audit_log_instance ON audit_log(instance_id);
