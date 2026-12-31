# `realmkeep`

Turn an old PC into an ultra-low-overhead Ubuntu homelab & dedicated game server appliance (**Minecraft**, **Palworld**, **RuneScape: Dragonwilds**, or any **Custom Docker Server**) — built as a single static Go binary with an embedded Web UI, embedded Discord bot, disposable Ansible hardening, automatic checkpoints/rollback, and unattended USB rebuilds.

See [homelab_roadmap.md](./homelab_roadmap.md) for the complete architecture and design invariants.

---

## Install

**Ubuntu Server LTS (full appliance + Docker + systemd service):**

```bash
curl --proto '=https' --tlsv1.2 -LsSf https://github.com/Ehan1213/realmkeep/releases/latest/download/realmkeep-installer.sh | sudo bash
```

*(Optional: replace `sudo bash` with `sudo REALMKEEP_INSTALL_SKILLS=1 bash` to also install the companion AI skills pack to `/srv/realmkeep/skills`.)*

**Go (`go install`, requires Go 1.26+):**

```bash
# USB creator & flasher (Windows / macOS / Linux)
go install github.com/Ehan1213/realmkeep/cmd/realmkeep-usb@latest

# Full realmkeep CLI & daemon
go install github.com/Ehan1213/realmkeep/cmd/realmkeep@latest
```

---

## Quickstart: Turn an Old PC Into a Gaming Server (~10 Minutes)

### Option 1: Built-In USB Creator & Flasher (Recommended — Zero Extra Tools)

No Rufus, balenaEtcher, or `xorriso` required. Works on **Windows, macOS, and Linux**:

1. Download **`realmkeep-usb`** for your OS from [GitHub Releases](https://github.com/Ehan1213/realmkeep/releases/latest) (or run `realmkeep usb` if you already have `realmkeep` installed).
2. Plug a blank USB drive (8 GB+) into your computer and launch `realmkeep-usb`. On Windows, it **auto-elevates via UAC**; on Linux/macOS, it displays a root notice if not run with `sudo`. Its interactive **Bubble Tea TUI** guides you through:
   - Choosing **Ethernet (Recommended)** or **Wi-Fi** — Wi-Fi credentials are appended directly to the USB via a pure-Go config trailer, with no `xorriso` required
   - **Configure Your Server** upfront — pick a custom server name (`http://<name>.local:8080`), **Storage** mode (`Auto` SSD-first vs `HDD only`), opt-in **AI Management** (MCP + skills pack), and **Automated Daily Backups**
   - Selecting your removable USB drive from a safe drive picker (refusing internal OS drives) and typing `yes` to confirm erasing it
   - Watching live progress as it downloads the pre-built unattended `realmkeep-installer.iso`, flashes the drive, and verifies the SHA-256 checksum
3. Unplug the USB, plug it into your old PC (with Ethernet if selected), power it on, and boot from USB. Walk away for ~10 minutes — the universal autoinstaller automatically:
   - Installs minimal Ubuntu Server 24.04 LTS onto your NVMe/SSD, with **automatic HDD-only fallback** on older PCs without an SSD
   - Formats and mounts any blank secondary rotational HDD at `/mnt/hdd` for backups
   - Installs Docker Engine, UFW (`22/tcp`, `8080/tcp`, `5353/udp`), `avahi-daemon` (mDNS), `realmkeep.service`, and a ready banner on the PC's screen showing its LAN IP
4. Once the old PC boots up, `realmkeep-usb` **automatically opens `http://<name>.local:8080`** (default `http://realmkeep.local:8080`) in your browser. Walk through the **4-step plain-English setup wizard** and click one of the **empty-state game cards** to deploy your first server!

> **First-Run OS Security Note (unsigned release binaries):**
> - **Windows SmartScreen:** Click *More info → Run anyway*
> - **macOS Gatekeeper:** Right-click → *Open* (or run `xattr -dr com.apple.quarantine ./realmkeep-usb`)

*(Power users: `realmkeep usb --list-usb`, `realmkeep usb --device /dev/sdX --yes`, `--storage-mode hdd_only`, `--mcp-mode readonly`, `--daily-backups=false`, `--ssh-key "$(cat ~/.ssh/id_ed25519.pub)"`, `--config realmkeep.yaml`, or `realmkeep iso` for a lightweight `seed.iso`.)*

### Option 2: Existing Ubuntu Server LTS Host (One Command)

Already running Ubuntu Server LTS? Install `realmkeep`, Docker Engine, `avahi-daemon`, and `realmkeep.service` in one line:

```bash
curl --proto '=https' --tlsv1.2 -LsSf https://github.com/Ehan1213/realmkeep/releases/latest/download/realmkeep-installer.sh | sudo bash
```

*(Optional: replace `sudo bash` with `sudo REALMKEEP_INSTALL_SKILLS=1 bash` to also install the companion AI skills pack to `/srv/realmkeep/skills`.)*

Then open **`http://<hostname>.local:8080`** (or `http://<lan-ip>:8080`).

---

## Key Features (v1.0)

- **Single Static Go Binary (~15–25 MB RAM idle):** Embedded Web UI (HTMX + SSE, zero external frontend build), SQLite state + audit log, and embedded `discordgo` bot.
- **Simple, Generic Web UI:** Paired `GB`/`MB` memory inputs with one-click presets and host headroom hints, automatic Minecraft JVM `MEMORY` sizing, post-deploy resource editing, live SSE console logs (pause, filter, copy, download), drag-and-drop world/mod uploads, and a **Custom Docker Server** adapter for any game image.
- **Smart Lifecycle & Self-Healing Updates:** RAM pre-flight & automatic idle 0-player server eviction, `.tar.zst` pre-change checkpoints, bounded auto-rollback on startup crash-loops, plain-English crash translator, and out-of-band update detection.
- **Friend-First Discord Bot:** Pinned auto-updating live status embed with **`[▶ Wake Server]`** and **`[📋 Join Info]`** buttons (ephemeral Join Cards), `@Player`/`@Admin` RBAC slash commands, and automatic `@Admin` rollback/disk/update alerts.
- **Opt-In AI Management (MCP Server + On-Demand Skills Pack):** Built-in Streamable HTTP JSON-RPC 2.0 server at `/mcp` (disabled by default), **Advisor (Read-Only)** vs **Operator** mode, scoped Bearer token (auto-generated on first enable), LAN/Tailscale-only guidance, and a **"Connect Any Agent"** dialog in `/settings`.
- **Zero-Port-Forwarding Remote Access:** Opt-in **Playit.gg** tunnel (with clickable claim URL & explicit third-party notice) and **Tailscale** auth-key provisioning — no router port-forwarding required.
- **Automated Daily Backups:** Enabled by default at 4:00 AM local time (configurable in `/settings`) with `.tar.zst` compression and retention pruning.
- **Noob-Friendly Recovery:** Built-in `realmkeep reset-password` CLI command (hashes new password and invalidates old sessions) and step-by-step Discord Bot setup guide in `/settings`.
- **Disposable Ansible Hardening & Network Doctor:** Runs digest-pinned Ansible over an ephemeral loopback SSH key (`127.0.0.1`) to configure UFW, `DOCKER-USER` isolation, Docker log rotation, and UID/GID 1000 ownership; `realmkeep doctor` checks CGNAT, external TCP/UDP port reachability, firewall integrity, disk headroom, and SMART health.
- **Reproducible Rebuilds & Self-Updates:** Export `age`-encrypted `realmkeep.yaml` configs and apply checksum-verified GitHub Releases with detached `/healthz` verification and automatic rollback.

---

## Development & Verification

```bash
make build              # Build bin/realmkeep, bin/realmkeep-usb, and bin/dummy-game (with version ldflags)
make dev                # Run local daemon against .dev-data on http://127.0.0.1:8080
make test-unit          # Unit tests across all 23 Go packages (including internal/mcp) with -race
make test-e2e           # Tier 2 in-process E2E suite (wizard, lifecycle, rollback, export/import)
make test-e2e-container # Tier 2 real Ubuntu 24.04 systemd + doctor + 2x Ansible idempotency
make test-iso           # Tier 3 headless QEMU/KVM dual-disk (NVMe+HDD) Ubuntu Autoinstall VM
make test-discord-live  # Live Discord dev-guild integration test (loads .env.local)
make test-real-games    # Tier 5 real Minecraft / Palworld / Dragonwilds Docker smoke tests
```

### Measured Verification Timings (WSL2, AMD Ryzen 5 7640U, KVM enabled)

| Tier | Command | Measured Runtime | Scope Verified |
| :--- | :--- | :--- | :--- |
| **Static Check** | `make vet` | ~1s | Full codebase + `e2e` build tag |
| **Unit (`-race`)** | `make test-unit` | ~57s (mostly `age` crypto tests; ~24s web) | All 23 Go packages (including `internal/mcp`): RAM/units, rollback, catalog, ISO, web CSRF/SSE, Discord |
| **In-Process E2E** | `make test-e2e` | ~20s | First-boot wizard, `dummy-game` eviction/idle-stop, auto-rollback, encrypted rebuild |
| **Systemd + Ansible E2E** | `make test-e2e-container` | ~41s | Real Ubuntu 24.04 systemd container, `/healthz`, `doctor` public IP, Ansible Pass 1 → Pass 2 (`changed=0`) |
| **Live Discord Guild** | `make test-discord-live` | ~5.6s | 8 slash commands, pinned status embed, admin alert, restart embed reuse |
| **Autoinstall VM E2E** | `make test-iso` | ~11m 13s | Real Ubuntu 24.04 UEFI NVMe + 7200 RPM HDD install (incl. security updates + Docker), `/healthz`, SSH `profile` + `doctor` |
