# Runbook: Game Tuning

Use this runbook when adjusting RAM limits, player caps, world settings, or INI/environment options for a Realmkeep game server.

## Pre-Flight Checklist (Always Run First)

1. **Measure host headroom:** Call `get_host_profile` to inspect total RAM, available RAM, CPU cores, and disk layout (NVMe/SSD vs HDD).
2. **Audit running instances:** Call `list_instances` to see which other servers are running and how much RAM is already reserved.
3. **Inspect schema & current state:** Call `get_game_catalog` and `get_instance_status` to check valid config keys, defaults, and active player count.

## Host Headroom Rules

- Always leave **at least 1–2 GB of RAM** unallocated for Ubuntu, Docker, and the `realmkeep` daemon.
- Never size a single instance above `(Total Host RAM - OS Reserve)`.
- If total configured RAM across multiple instances exceeds host RAM, that is fine **only when they do not run simultaneously**—Realmkeep's RAM pre-flight and idle auto-stop/eviction will manage sequential starts, but active servers must fit comfortably in available RAM.

## Per-Game Sizing & Tuning Guidelines

### Minecraft (Java — `itzg/minecraft-server`)
- **RAM (`MEMORY`):**
  - Vanilla / Paper (1–5 players): `2G`–`4G`
  - Lightly modded / Fabric (5–10 players): `4G`–`6G`
  - Heavy modpacks: `6G`–`10G` (avoid over-allocating >12G unless needed; huge heaps increase GC pauses).
  - Account for ~15–25% non-heap JVM + container overhead on top of `MEMORY`.
- **Key settings:** `TYPE` (`PAPER`, `FABRIC`, `VANILLA`), `MAX_PLAYERS`, `VIEW_DISTANCE` (8–12 is ideal for low-RAM hosts), `SIMULATION_DISTANCE` (6–10), `ENABLE_AUTOPAUSE`.

### Palworld (`thijsvanloef/palworld-server-docker`)
- **RAM:** Memory-intensive; expect **8–16+ GB** depending on player count, active bases, and world age. Warn the user on 8 GB hosts before raising `PLAYERS` or base limits.
- **Key settings:** `PLAYERS`, periodic restart and scheduled backup toggles (recommended to mitigate memory growth over long uptimes), and `PalWorldSettings.ini` gameplay multipliers (XP rate, capture rate, stamina, raid settings).

### RuneScape: Dragonwilds (`rsdw-dedicated`)
- **RAM:** Follow the sizing formula **`2 GB + 1 GB per player`** (e.g., 4 players ≈ `6 GB`).
- **Key settings:**
  - `OWNER_ID` (`RSDW_OWNER_ID`) is mandatory.
  - `DefaultWorldName` for world selection.
  - **1:1 Port Mapping:** Host and container ports (`7777/udp`, `8888/udp`) must always match—do not remap them asymmetrically.

## Applying Changes Safely (Operator Mode)

1. **Check for online players:** If `get_instance_status` shows players online, warn the user that applying config changes will restart the server and wait for confirmation.
2. **Optional manual checkpoint:** For major gameplay/world-generation edits, call `backup_instance` first to create an explicit restore point.
3. **Apply validated edit:** Call `update_instance_config` with only the intended fields. Realmkeep automatically:
   - Validates the payload against the game catalog schema.
   - Creates a `pre-change` checkpoint (config + world save + prior image digest).
   - Restarts the container with a game-aware startup healthcheck.
   - **Auto-rolls back** (max 1 retry) to the checkpoint if the new config fails to start.
4. **Verify health:** Call `get_instance_status` and `get_instance_logs` to confirm the server came back healthy with the new settings applied.

> In **Advisor (`readonly`)** mode, provide the exact recommended parameter names, values, and RAM math so the admin can apply them in the Realmkeep Web UI.
