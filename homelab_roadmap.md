# `realmkeep` — Formal Architecture & Implementation Roadmap

> [!NOTE]
> This roadmap locks in the architecture and phased build plan for **`realmkeep`**: an opinionated, ultra-low-overhead Ubuntu homelab & dedicated game server appliance (**Minecraft**, **Palworld**, **RuneScape: Dragonwilds**) built as a single Go binary with an embedded Web UI, embedded Discord bot, disposable Ansible provisioning, and reproducible machine rebuilds.

---

## 1. Guiding Principles & Non-Goals

* **Ultra-low host overhead:** Single static Go binary (`realmkeep`) handling CLI, embedded HTMX/SSE Web UI, SQLite state, and embedded `discordgo` bot (~15–25 MB RAM idle, ~0% idle CPU, zero persistent Python or Node.js runtime on the host).
* **Opinionated by default, escape hatches where needed:** Targets **Ubuntu Server LTS** and proven community Docker images, while keeping raw INI/env editing and file uploads accessible.
* **Daemon as resource & safety arbiter:** Game containers never auto-start blindly on boot; `realmkeep` enforces profiled RAM guardrails, disk checks, idle eviction, and **automatic rollback** when an update or mod change fails startup.
* **Friend-first UX:** Friends never need Web UI accounts or memorized CLI syntax—clickable Discord buttons and ephemeral Join Cards handle waking servers and joining worlds.
* **Single host in v1, multi-host ready:** All data models and Ansible inventory generation are keyed by `host_id` so multi-node support can be added later without schema rewrites.
* **Explicit v1 non-goals:** Arbitrary Linux distros, PXE/iPXE netboot servers, multi-user Web UI RBAC, embedded LLM chat UIs, and general media/homelab app catalogs.

---

## 2. System Architecture

```mermaid
flowchart TD
    WS["Workstation CLI (curl + realmkeep iso)"] -->|"Generates CIDATA seed ISO + optional realmkeep.yaml"| ISO["Ubuntu Server LTS Autoinstall USB/ISO"]
    ISO -->|"Installs minimal Ubuntu + Docker + realmkeep.service"| HOST

    subgraph HOST["Ubuntu Server Host"]
        BIN["realmkeep Daemon (Single Go Binary)"]
        DB[("SQLite State + Audit Log")]
        UI["Embedded Web UI (HTMX + SSE, LAN/Tailscale)"]
        BOT["Embedded Discord Bot (discordgo + Buttons)"]
        ANS["Disposable Ansible Container (ephemeral loopback SSH)"]
        GAMES["Game Containers (Minecraft / Palworld / Dragonwilds)"]
        BK["Local Archives (.tar.zst + Auto-Checkpoints)"]

        BIN --- DB
        BIN --- UI
        BIN --- BOT
        BIN -->|"Spawns per run & removes key"| ANS
        ANS -->|"Configures UFW, DOCKER-USER, UID 1000, log rotation, DDNS/Tailscale"| HOST
        BIN -->|"Docker API / Compose + log parser + crash translator + update checker"| GAMES
        BIN -->|"Pre-stop / pre-change checkpoint & auto-rollback"| BK
    end

    ADMIN["Admin Browser (LAN / Tailscale)"] --> UI
    FRIENDS["Friends (@Player / @Admin Roles)"] -->|"Buttons, Join Cards & Slash Commands"| BOT
```

---

## 3. Core Design Invariants (Blindspot Mitigations)

> [!IMPORTANT]
> These seven invariants must be enforced from Phase 1 onward so security, stability, and upgrades never require retrofitting.

1. **UFW + Docker isolation:** Bind all internal-only container ports (Minecraft RCON `25575`, Palworld REST `8212`) strictly to `127.0.0.1:<port>:<port>`. Ansible configures `DOCKER-USER` firewall rules so Docker cannot bypass UFW.
2. **Reboot OOM protection:** Game Compose templates use `restart: "no"` (or bounded `on-failure:3`). On host boot, `realmkeep.service` reconciles `auto_start` instances sequentially through the RAM headroom gate.
3. **Standardized ownership (`PUID`/`PGID`):** Ansible creates a dedicated `realmkeep` user/group (UID/GID `1000`). All game data directories under `/srv/realmkeep/games/<instance>/data` and Web UI mod/save uploads are `chown`ed consistently, with strict path-traversal and zip-slip validation.
4. **Disk & log guardrails:** Ansible configures Docker JSON log rotation (`max-size: 10m`, `max-file: 3`). The daemon checks free disk headroom before starting backups or SteamCMD downloads and alerts via UI + Discord past 85% usage.
5. **Bounded auto-rollback on failed changes:** Before any update, config edit, or mod upload, `realmkeep` creates a tagged `pre-update` / `pre-mod` checkpoint (config + world save + prior image digest). If the container crash-loops or fails its startup healthcheck (using a generous game-aware timeout so SteamCMD downloads don't false-trigger), `realmkeep` stops the broken container, **automatically restores the checkpoint** (capped at 1 rollback attempt to prevent infinite loops), restarts the last known good state, and **alerts `@Admin` in Discord** with the plain-English crash diagnosis and log tail.
6. **Loopback Ansible hardening:** Ephemeral SSH keys are written with `from="127.0.0.1,::1"` restriction, removed via `defer` after each run (and swept on daemon boot), and the Ansible container image is pinned by digest.
7. **Typed Service Layer + Audit Log:** Every mutating operation (CLI, Web UI, Discord, and opt-in MCP) flows through one typed Go service package and writes an entry to SQLite `audit_log`.

---

## 4. Key Product Differentiators (Built Into v1)

| # | Differentiator | What It Solves | Delivered In |
| :--- | :--- | :--- | :--- |
| 1 | **Clickable Discord Buttons + Ephemeral Join Card** | `[▶ Wake Server]` and `[📋 Join Info]` buttons directly on the pinned status embed; friends get current DDNS/IP, port, version, modpack link, and Dragonwilds world-search note without memorizing commands | Phase 4 |
| 2 | **Built-In Network Doctor (`realmkeep doctor`)** | Detects ISP **CGNAT**, verifies external port reachability, checks UFW/`DOCKER-USER` integrity, and monitors disk headroom + SMART health | Phase 1 & 3 |
| 3 | **Smart "Import Existing World" Dropzone** | Validates uploaded save structure (`level.dat`, `Level.sav`, `.sav`), extracts to the exact container path, fixes `PUID`/`PGID`, and updates world config automatically | Phase 3 |
| 4 | **Auto-Checkpoint + Auto-Rollback + `@Admin` Discord Alert** | Snapshots before every update/config/mod change; on crash-loop or failed healthcheck, automatically restores last known good state (max 1 retry) and pings `@Admin` in Discord with diagnosis + log tail | Phase 1, 2 & 4 |
| 5 | **Plain-English Startup Crash Translator** | Deterministic matcher translates common exit codes and logs (OOM `137`, missing Dragonwilds `OWNER_ID`, Java/EULA mismatch, port/permission errors) into actionable fixes—even with AI off | Phase 1, 3 & 4 |
| 6 | **Opt-In AI Management Layer (MCP Server + Skill Pack)** | Built-in LAN/Tailscale-only Streamable HTTP MCP server (`/mcp`, off by default, scoped bearer token, Advisor Read-Only vs Operator modes, audited to `audit_log`) plus on-demand companion `skills/` runbooks for crash triage, game tuning, and network diagnostics | Phase 3 & 5 |

---

## 5. Supported Game Catalog (v1)

| Game | Community Image | Ports & Bind Rules | Player Count Detection | Update Detection | Key Manifest & Save Import Rules |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Minecraft (Java)** | `itzg/minecraft-server` | `25565/tcp` public; `25575/tcp` `127.0.0.1` | Native SLP ping + RCON `list` | Mojang / PaperMC version API | Expose `ENABLE_AUTOPAUSE`, server type (`PAPER`/`FABRIC`/`VANILLA`), modpack URL, RCON pre-backup `save-off`/`save-all`/`save-on`; save import validates `level.dat` |
| **Palworld** | `thijsvanloef/palworld-server-docker` | `8211/udp`, `27015/udp` public; `8212/tcp` `127.0.0.1` | Built-in REST API (`/v1/api/players`) | Local `appmanifest_2394010.acf` vs Steam `buildid` | Expose built-in scheduled backup & periodic restart toggles, RAM warning thresholds (8–16+ GB); save import validates `Level.sav` |
| **RuneScape: Dragonwilds** | `ghcr.io/runescape/rsdw-dedicated` (or `indifferentbroccoli/runescape-dragonwilds-server-docker`) | `7777/udp`, `8888/udp` public (**host and container ports must match**) | Real-time container stdout log parser (join/leave) + manual override/reset | Local `appmanifest_4019830.acf` vs Steam `buildid` | Enforce required `OWNER_ID` in UI validation; enforce 1:1 port mapping; formula `2 GB + 1 GB/player`; save import validates `.sav` and updates `DefaultWorldName` |

---

## 6. Phased Implementation Roadmap

### Phase 0 — Foundation, Interfaces & Dev Harness
**Goal:** Establish the Go module, SQLite schema, typed service boundaries, and fast local dev/test loop before building features.

* **Deliverables:**
  * Repo layout (`cmd/realmkeep`, `internal/{core,profile,doctor,docker,ansible,query,updates,diagnose,backup,discord,mcp,web,store,config}`, `catalog/`, `skills/`, `dev/`).
  * Core Go interfaces (`Profiler`, `DockerRunner`, `AnsibleRunner`, `Firewall`, `QueryClient`, `UpdateChecker`, `BackupDestination`, `Notifier`).
  * SQLite migrations (`hosts`, `instances`, `port_allocations`, `backups`, `settings`, `audit_log`).
  * `dev/dummy-game` (~5 MB Alpine/Go simulator supporting `FAKE_RAM_MB`, `/sim/join`, `/sim/leave`, `/sim/crash`, Dragonwilds log emulation, mock Palworld REST, fake `appmanifest_*.acf`, and dummy `/data/world` saves).
  * `Makefile` targets (`make dev`, `make test-unit`) and hardware fixture JSONs (`8gb-tight`, `32gb-nvme-hdd`).
* **Exit Criteria:** `make test-unit` passes; `dummy-game` starts in under 2 seconds and simulates RAM allocation, player counts, crash-loops, and version bumps.

---

### Phase 1 — Host Profiler, Doctor, Game Catalog & CLI Engine
**Goal:** Make profiling, diagnostics, Compose rendering, port allocation, backups, and lifecycle management work end-to-end from the CLI.

* **Deliverables:**
  * Native Linux profiler reading CPU cores/model, RAM/swap, NICs, and block devices (`lsblk -J` distinguishing NVMe/SSD vs rotational HDD) → outputs recommended world data path, backup archive path, and per-game RAM/CPU caps.
  * **`realmkeep doctor`** diagnostic engine: detects **CGNAT**, checks external port reachability, verifies UFW + `DOCKER-USER` integrity, and checks disk free space + SMART health.
  * Manifest schema (`manifest.yaml` + `compose.yml.tmpl`) and catalog entries for **Minecraft**, **Palworld**, and **RuneScape: Dragonwilds**.
  * Central SQLite port registry (auto-assigns non-colliding ports and enforces 1:1 host/container port matching for Dragonwilds).
  * Docker Compose renderer & lifecycle controller (`deploy`, `start`, `stop`, `restart`, `logs`, `status`) + deterministic **crash-log translator** (exit `137` OOM, missing `OWNER_ID`, Java/EULA mismatch, port/permission errors).
  * Local backup engine (`.tar.zst` archives, pre/post save hooks, disk-space pre-check, keep-last-N retention, tagged `pre-update`/`pre-mod` checkpoints).
* **Exit Criteria:** `realmkeep profile`, `realmkeep doctor`, and `realmkeep deploy|start|stop|backup` operate cleanly against `dummy-game` and real local Docker containers.

---

### Phase 2 — Smart Lifecycle, RAM Reclamation, Auto-Rollback & Update Checker
**Goal:** Deliver the signature low-RAM automation, self-healing updates, and non-disruptive update signaling.

* **Deliverables:**
  * Unified player tracker:
    * Minecraft SLP/RCON query.
    * Palworld REST API client.
    * Dragonwilds real-time log stream parser (with manual override/reset API).
  * Idle auto-stop watcher: polls active instances; after *N* minutes at 0 players → graceful save → local backup → `docker compose stop`.
  * RAM pre-flight & smart eviction (serialized via per-host/instance locking): on start request, verify free host RAM against instance reservation; if insufficient and another running server has 0 players, gracefully save/backup/stop the idle server first; otherwise reject with a structured breakdown of active servers and RAM.
  * **Auto-rollback supervisor:** wraps every update, config edit, and mod upload with a pre-change checkpoint + game-aware startup healthcheck; on crash-loop/failure, automatically restores the prior checkpoint (max 1 retry), restarts the healthy version, and dispatches a structured `RollbackAlert` event with the crash diagnosis + log tail.
  * Out-of-band update checker: periodically compares local `buildid`/version against upstream SteamCMD info / Mojang & PaperMC APIs without restarting servers, setting an `update_available` badge + optional "apply when empty" queue.
* **Exit Criteria:** Automated tests against `dummy-game` verify idle auto-stop, race-free 0-player eviction, active-player rejection, failed-update auto-rollback + alert emission, and update-available detection.

---

### Phase 3 — Embedded Web UI (HTMX + SSE) & Config Replication
**Goal:** Deliver the lightweight on-server control panel, world-import UX, and portable setup export/import.

* **Deliverables:**
  * Single local admin auth (first-boot password setup, bcrypt hash, secure HTTP-only session cookie, LAN/Tailscale bind).
  * First-boot setup wizard: admin creation → hardware profile review & NVMe/HDD path selection → host networking/DDNS/Tailscale toggles → live Ansible provisioning stream.
  * Dashboard: live host CPU/RAM/disk meters, **Network Doctor** status panel, instance cards (status, player count, RAM usage, "Update Available" badge, plain-English crash/rollback banners, start/stop/backup/update controls), live container log viewer over SSE.
  * Schema-driven 80/20 game config forms + **Advanced** raw INI/env editor + **Smart "Import Existing World" & Mod Dropzone** (validates `level.dat` / `Level.sav` / `.sav`, places files safely, fixes `PUID`/`PGID` ownership, updates world name config).
  * Backup browser (list archives & auto-checkpoints, trigger manual backup, download archive in browser, manual restore/delete).
  * Router port-forwarding table + external port reachability test.
  * Declarative `realmkeep.yaml` export/import (secrets redacted or passphrase-encrypted via `age`).
  * **Opt-In AI Management Layer (MCP Server + Skill Pack):** Built-in Streamable HTTP MCP server at `/mcp` (disabled by default; LAN/Tailscale-only with scoped bearer token) supporting **Advisor / Read-Only** (default) and **Operator** (validated config edits with auto-checkpoint/rollback, start/stop/restart, backups, updates) modes, hard-blocking destructive actions (no raw shell, no world/instance wipes, no auth/firewall disabling, no secret exfiltration), logging every call to `audit_log`, paired with Web UI `/settings` controls, a **"Connect Any Agent"** setup dialog, and an on-demand `skills/` bundle (`SKILL.md` + runbooks for crash triage, game tuning, and network diagnostics).
* **Exit Criteria:** Full setup, deployment, config edit, world save import, backup download, auto-rollback banner, and `realmkeep.yaml` export/import succeed via browser with zero external frontend runtime.

---

### Phase 4 — Embedded Discord Bot (`discordgo`)
**Goal:** Give friends effortless button-driven wake-on-demand and Join Cards while alerting admins automatically on failures.

* **Deliverables:**
  * Embedded `discordgo` module configured via Web UI (Bot Token, Guild ID, Status Channel ID, Admin Alert Channel ID, `@Player` Role ID, `@Admin` Role ID).
  * **Interactive pinned live status embed:** auto-updating status card showing online/sleeping servers, player counts, host RAM headroom, and pending update badges—with clickable buttons (**`[▶ Wake Server]`**, **`[📋 Join Info]`** sending an ephemeral Join Card with DDNS/IP, port, version, modpack link, and Dragonwilds world-search note).
  * `@Player` slash commands: `/status`, `/join <server>`, `/start <server>`, `/stop <server>` (allowed only when 0 players online).
  * `@Admin` slash commands: force `/stop`, `/restart`, `/backup`, `/update`, `/rcon`.
  * **Automatic `@Admin` Discord alerts:** fires immediately on auto-rollback (including plain-English crash diagnosis + log tail), disk-usage threshold breach (>85%), or pending game updates.
* **Exit Criteria:** End-to-end tests in a private dev Discord guild verify buttons, ephemeral Join Cards, role enforcement, wake-on-demand + RAM eviction feedback, and `@Admin` auto-rollback alerts.

---

### Phase 5 — Disposable Ansible Provisioner & Ubuntu Autoinstall ISO
**Goal:** Close the loop from blank machine to running homelab in a single workflow.

* **Deliverables:**
  * Embedded Ansible playbooks (`roles/base`, `roles/firewall`, `roles/docker_hardening`, `roles/storage`, `roles/tailscale`, `roles/ddns`) executed inside a digest-pinned disposable Ansible container over ephemeral loopback SSH (`127.0.0.1`).
  * `realmkeep iso` CLI command: generates Ubuntu Server LTS Autoinstall (`cloud-init` `user-data` + `meta-data`) seed ISO that installs minimal Ubuntu, Docker Engine, `realmkeep` binary, and `realmkeep.service`, optionally embedding an exported `realmkeep.yaml`.
  * `realmkeep self-update` (CLI + Web UI button): pulls checksum-verified GitHub Release binary, atomic swap, `systemd` restart, and automatic rollback if `/healthz` fails.
  * **Tier 2 E2E harness (`dev/e2e-host/`):** Ubuntu 24.04 + `systemd` + `sshd` + `ufw` + nested `dockerd` container running `make test-e2e` (verifies first-boot wizard, Ansible idempotency across 2 consecutive runs, `dummy-game` lifecycle + auto-rollback, and `realmkeep.yaml` replication).
  * **Tier 3 ISO E2E harness (`dev/qemu/test-iso.sh`):** Headless QEMU/KVM VM with two sparse disks (NVMe + HDD) booting Ubuntu ISO + generated `seed.iso` and running the same `e2e_test.go` suite.
* **Exit Criteria:** `make test-e2e` (~45 sec) and `make test-iso` (~3–4 min) pass green end-to-end, including a full destroy-and-rebuild from an exported `realmkeep.yaml`.

---

## 7. v1.1 Milestones (Post-v1 Fast Follows)

Once v1 is stable and running on real hardware, the interfaces built in Phases 0–5 unlock two clean follow-ups:

1. **Cloud & LAN Offsite Backups (`rclone`):**
   * Implement `BackupDestination` with an `rclone` adapter supporting **OneDrive**, **Google Drive**, S3/B2, and SMB/SFTP shares configured from the Web UI.
   * Add `realmkeep backup pull` workstation CLI command for one-command LAN backup mirroring.
2. **Multi-Host Expansion (Future v2):**
   * Leverage the existing `host_id` schema and SSH-based disposable Ansible runner to register secondary Ubuntu nodes under one Web UI and Discord bot.

---

## 8. Verification Matrix

| Tier | Command | Scope Verified | Target Runtime |
| :--- | :--- | :--- | :--- |
| **Unit** | `make test-unit` | RAM/eviction math, rollback state machine, manifest rendering, port registry, Dragonwilds log parser, crash translator, `realmkeep.yaml` crypto | ~2 sec |
| **Inner Dev** | `make dev` | Hot-reloaded Go + HTMX UI, `dummy-game` containers, dev Discord server (buttons + alerts) | Instant |
| **Container E2E** | `make test-e2e` | `systemd`, first-boot wizard, disposable Ansible container (2x idempotency), UFW/`DOCKER-USER`, lifecycle, auto-rollback, backups, export/import | ~45 sec |
| **ISO VM E2E** | `make test-iso` | Real Ubuntu Subiquity Autoinstall, NVMe+HDD disk profiling, first-boot `realmkeep.service`, full `e2e_test.go` | ~3–4 min |
| **Real Game Smoke** | `make test-real-games` | Real `itzg/minecraft-server`, `palworld-server-docker`, and `rsdw-dedicated` images on a full host | ~10 min (manual/pre-release) |
