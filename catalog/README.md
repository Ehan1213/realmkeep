# Game Server Catalog

Each subdirectory under `catalog/` defines a supported v1 dedicated game server with:

- `manifest.yaml` — game metadata, port rules (including `127.0.0.1` loopback bindings and `exact_port_match` constraints), RAM formulas, player query mode, update source, 80/20 config schema, and save-import validation rules (`level.dat`, `Level.sav`, `.sav`).
- `compose.yml.tmpl` — Go `text/template` Docker Compose definition enforcing `restart: "no"` (or bounded `on-failure:3`), standardized `PUID`/`PGID` (`1000`), and loopback-bound internal management ports.

## Planned v1 Entries (Phase 1)

| Directory | Game | Upstream Image |
| :--- | :--- | :--- |
| `catalog/minecraft/` | Minecraft (Java) | `itzg/minecraft-server` |
| `catalog/palworld/` | Palworld | `thijsvanloef/palworld-server-docker` |
| `catalog/dragonwilds/` | RuneScape: Dragonwilds | `ghcr.io/runescape/rsdw-dedicated` |
