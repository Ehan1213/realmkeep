# `realmkeep`

An opinionated, ultra-low-overhead Ubuntu homelab & dedicated game server appliance (**Minecraft**, **Palworld**, **RuneScape: Dragonwilds**) built as a single static Go binary with an embedded HTMX/SSE Web UI, embedded Discord bot, disposable Ansible provisioning, and reproducible machine rebuilds.

See [homelab_roadmap.md](./homelab_roadmap.md) for the complete architecture and phased implementation plan.

## Phase 0 Quickstart

```bash
# Run unit tests
make test-unit

# Build realmkeep and dummy-game binaries
make build

# Run the local realmkeep daemon on http://127.0.0.1:8080
make dev

# Run the dummy-game simulator locally on http://127.0.0.1:8212
make dev-dummy

# Build the ~5 MB Alpine/Go dummy-game container image
make dummy-image
```
