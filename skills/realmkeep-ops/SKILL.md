---
name: realmkeep-ops
description: Operate and troubleshoot a Realmkeep dedicated game server appliance (Minecraft, Palworld, RuneScape: Dragonwilds) via its built-in MCP server.
---

# Realmkeep Ops Skill

Use this skill when interacting with a **Realmkeep** host through its built-in Streamable HTTP MCP server (`/mcp`).

Realmkeep is a single-binary Ubuntu Server LTS game server appliance managing Docker-based dedicated servers (**Minecraft**, **Palworld**, **RuneScape: Dragonwilds**) with RAM headroom guardrails, deterministic crash diagnostics, network health checks, and automatic pre-change checkpoints with rollback.

## MCP Tools

Realmkeep exposes two tool tiers depending on the mode configured in the Web UI (`/settings`):

### Advisor / Read-Only Mode (`readonly`, default)
| Tool | Purpose |
| :--- | :--- |
| `list_hosts` | List registered Realmkeep hosts and basic status. |
| `get_host_profile` | Inspect CPU, total/available RAM, swap, NICs, and NVMe/SSD vs HDD storage layout. |
| `list_instances` | List all game server instances, statuses, games, ports, and player counts. |
| `get_instance_status` | Get detailed runtime status, health, memory usage, players, and pending update state for one instance. |
| `get_instance_logs` | Fetch a bounded, secret-redacted container log tail for an instance. |
| `diagnose_instance` | Run Realmkeep's deterministic crash translator against an instance's exit code, OOM status, and logs. |
| `run_network_doctor` | Run host network, firewall (`UFW`/`DOCKER-USER`), CGNAT, port reachability, disk, and SMART checks. |
| `list_backups` | List local `.tar.zst` backups and automatic `pre-update` / `pre-change` checkpoints for an instance. |
| `get_game_catalog` | Inspect supported games, config schemas, default ports, and resource recommendations. |

### Operator Mode (`operator`, explicit opt-in)
Includes all Advisor tools above plus:

| Tool | Purpose |
| :--- | :--- |
| `start_instance` | Start a stopped instance (enforces RAM headroom and idle-eviction checks). |
| `stop_instance` | Gracefully save and stop a running instance. |
| `restart_instance` | Gracefully restart an instance. |
| `backup_instance` | Create a manual `.tar.zst` checkpoint backup for an instance. |
| `update_instance_config` | Apply schema-validated config changes wrapped in an automatic pre-change checkpoint and auto-rollback. |
| `apply_instance_update` | Apply a pending game/image update wrapped in an automatic pre-update checkpoint and auto-rollback. |

## Safety Rules

1. **Inspect before acting:** Always call read-only tools (`list_instances`, `get_instance_status`, `get_host_profile`) before proposing or executing any state change.
2. **Respect active players:** Check player count with `get_instance_status` before calling `stop_instance`, `restart_instance`, `update_instance_config`, or `apply_instance_update`. Ask the user for explicit confirmation if players are currently online.
3. **Respect mode boundaries:** If the server is in `readonly` (Advisor) mode, do not attempt Operator tools. Provide clear recommendations or exact steps the admin can take in the Realmkeep Web UI.
4. **Hard-blocked actions:** Realmkeep never exposes raw shell/exec, world deletion/wipes, instance deletion, authentication/password changes, firewall disabling, or secret export over MCP. Never suggest workarounds that weaken host security (such as disabling UFW).
5. **Keep `/mcp` private:** The Web UI and `/mcp` endpoint (port `8080/tcp`) must remain **LAN / Tailscale-only**. Never recommend port-forwarding `8080` or tunneling `/mcp` through Playit.gg.
6. **Audit trail:** Every MCP tool call is recorded in Realmkeep's SQLite `audit_log`. Keep calls purposeful and avoid unnecessary repeated mutations.
7. **Secrets:** Never ask for or echo passwords, bearer tokens, Discord tokens, or backup passphrases.

## Runbooks

Consult the matching runbook before diagnosing or tuning a server:

- **Server crashes, crash-loops, or failed startups:** Read [runbooks/crash-triage.md](runbooks/crash-triage.md)
- **RAM allocation, player limits, or game INI/env tuning:** Read [runbooks/game-tuning.md](runbooks/game-tuning.md)
- **Connectivity issues, CGNAT, firewall, port forwarding, or disk/SMART warnings:** Read [runbooks/network-doctor.md](runbooks/network-doctor.md)
