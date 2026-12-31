# Runbook: Network Doctor

Use this runbook when players cannot connect, after changing routers/ISPs, or when investigating firewall, port, or disk warnings.

## Workflow

1. Call `run_network_doctor` for the target host (discover the `host_id` with `list_hosts` if needed).
2. Call `list_instances` to cross-reference allocated game ports and running state.
3. Review each check result (`pass`, `warn`, `fail`, `skip`) using the guidance below.

## Interpreting `run_network_doctor` Checks

### 1. `cgnat` — CGNAT & Public IP
- **What it checks:** Detects whether the host/WAN sits behind Carrier-Grade NAT (`100.64.0.0/10` / RFC 6598) or whether public IP reachability is blocked by upstream ISP NAT.
- **If `warn` or `fail` (CGNAT detected):**
  - Standard router port forwarding **will not work** for inbound internet connections.
  - Recommend one of two safe paths depending on who is connecting:
    - **Playit.gg:** Best for exposing **game ports only** (`25565/tcp`, `8211/udp`, `7777/udp`, etc.) to friends without requiring friends to install a VPN client.
    - **Tailscale:** Best for small trusted friend groups and **private admin access** (zero port forwarding, works reliably through CGNAT).

### 2. `ports` — External Port Reachability
- **What it checks:** Probes whether allocated public game ports are reachable from outside the LAN.
- **Common causes of `warn` / `fail`:**
  - The game server is currently stopped (nothing listening on the port)—verify with `list_instances` first.
  - Missing or mismatched router port-forwarding rules (check TCP vs UDP):
    - **Minecraft:** `25565/tcp` public (`25575/tcp` RCON stays `127.0.0.1` only)
    - **Palworld:** `8211/udp` and `27015/udp` public (`8212/tcp` REST stays `127.0.0.1` only)
    - **RuneScape: Dragonwilds:** `7777/udp` and `8888/udp` public (**host and container ports must match 1:1**)
  - Double NAT (ISP modem/router in front of a second router) or CGNAT.

### 3. `firewall` — UFW & `DOCKER-USER` Integrity
- **What it checks:** Verifies UFW is active and the `DOCKER-USER` iptables chain is properly enforced so Docker port publishing cannot silently bypass UFW.
- **If `warn` or `fail`:**
  - **Never** recommend disabling UFW.
  - Advise the admin to re-run Realmkeep's host provisioning from the Web UI so Ansible reconciles UFW and `DOCKER-USER` rules cleanly.
  - Confirm internal-only ports (`25575/tcp` RCON, `8212/tcp` Palworld REST) remain bound strictly to `127.0.0.1`.

### 4. `disk` & `smart` — Storage Headroom & Drive Health
- **`disk` (`warn` / `fail`):** Realmkeep alerts above **85% disk usage**. Call `list_backups` and recommend pruning old backups or moving archives to a larger backup volume before starting new backups or SteamCMD updates.
- **`smart` (`warn` / `fail`):** Indicates drive SMART warnings or failing sectors. Recommend immediately running `backup_instance` (Operator mode) or downloading backups from the Web UI and preparing a replacement drive.

## Critical Security Rule: Keep `/mcp` and Web UI Private

- Realmkeep's Web UI and `/mcp` endpoint (default port `8080/tcp`) are designed for **LAN and Tailscale access only**.
- **Never** advise port-forwarding `8080/tcp` on a home router.
- **Never** expose `/mcp` or the Web UI through Playit.gg or any public tunnel.
- For remote administration or remote AI client access, always recommend **Tailscale** with a scoped MCP bearer token.
