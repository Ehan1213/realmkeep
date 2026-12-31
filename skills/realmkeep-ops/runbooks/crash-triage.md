# Runbook: Crash Triage

Use this runbook when a game server fails to start, exits unexpectedly, crash-loops, or triggers an automatic rollback.

## Triage Workflow

1. **Check instance state:** Call `get_instance_status` to confirm the current state, exit code, player count, and whether an automatic rollback already restored the previous checkpoint.
2. **Run deterministic diagnosis:** Call `diagnose_instance` first. Realmkeep maps common failure modes directly to structured diagnosis codes and plain-English suggestions.
3. **Inspect logs if needed:** Call `get_instance_logs` to review the redacted log tail around the failure timestamp.
4. **Check host resources & backups:** Call `get_host_profile` (for RAM/disk pressure), `list_instances` (for competing servers or port collisions), and `list_backups` (to confirm recent `pre-update` / `pre-change` checkpoints exist).

## Common Crash Codes & Remediation

### `OOM_KILLED` (Exit Code `137` / `OutOfMemoryError`)
- **Cause:** The Linux OOM killer or game runtime terminated the container because it exceeded its container memory cap or exhausted host RAM.
- **Check:** Call `get_host_profile` and `list_instances` to compare total host RAM against all running instances.
- **Fix:**
  - Stop an idle 0-player server (`stop_instance`) to reclaim RAM, or
  - Adjust the instance memory setting within host headroom using `update_instance_config` (see [game-tuning.md](game-tuning.md)), or
  - For Minecraft, ensure container memory limit leaves ~15–25% headroom above the JVM heap (`MEMORY`).

### `MISSING_OWNER_ID` (RuneScape: Dragonwilds)
- **Cause:** RuneScape: Dragonwilds requires `OWNER_ID` (`RSDW_OWNER_ID`) to be set to a valid Epic Online Services (EOS) Player ID before the dedicated server will boot.
- **Fix:** Ask the admin for their EOS Player ID and set `OWNER_ID` via `update_instance_config` (Operator mode) or the Realmkeep Web UI, then restart the instance.

### `EULA_NOT_ACCEPTED` (Minecraft)
- **Cause:** `itzg/minecraft-server` refuses to start until the Mojang EULA is accepted.
- **Fix:** Confirm the user agrees to the Minecraft EULA, then set `EULA=TRUE` via `update_instance_config` (Operator mode) or the Web UI and start the instance.

### `JAVA_VERSION_MISMATCH` (`UnsupportedClassVersionError` / class file version)
- **Cause:** The Minecraft server JAR or an installed mod/plugin requires a different Java runtime version than the configured container image tag.
- **Fix:** Check `get_game_catalog` and `get_instance_logs` for the required Java version (for example, Java 21 for modern Minecraft 1.20.5+ vs Java 17/8 for older modpacks). Align the image tag or server/modpack version via `update_instance_config` (or advise the admin to update the modpack in the Web UI).

### `PORT_IN_USE` (`Address already in use` / `BindException`)
- **Cause:** Another instance or host service is already bound to the configured game, query, or RCON port.
- **Fix:** Call `list_instances` to spot port conflicts. Remember that **RuneScape: Dragonwilds requires 1:1 matching host and container ports** (`7777/udp`, `8888/udp`). Reassign the conflicting port or stop the conflicting instance.

### `PERMISSION_DENIED` (`EACCES` / `PUID`/`PGID`)
- **Cause:** The container cannot read or write files under its world/data mount (`/srv/realmkeep/games/<instance>/data`).
- **Fix:** Realmkeep standardizes ownership on `PUID=1000` and `PGID=1000` (`realmkeep:realmkeep`). This commonly happens after manually copying world files onto the host. Advise the admin to re-import the world through the Web UI's **Import Existing World** dropzone (which automatically fixes ownership) or fix ownership on the host to `1000:1000`.

### `DISK_FULL` (`ENOSPC`)
- **Cause:** The host data or backup volume ran out of free space.
- **Fix:** Call `run_network_doctor` to check disk utilization and `list_backups` to inspect archive accumulation. Advise pruning old backups or freeing disk space before restarting.

### `UNKNOWN_CRASH`
- **Cause:** Unrecognized crash, corrupt mod/plugin, or bad world save.
- **Fix:**
  1. Read the full redacted tail from `get_instance_logs` for stack traces, missing dependencies, or corrupt chunk/save errors.
  2. Check `list_backups` to see if Realmkeep already created a `pre-update` or `pre-change` checkpoint.
  3. If an automatic rollback already restored the last known good state, report the exact failure from the logs before attempting another change. Do not loop retries.
