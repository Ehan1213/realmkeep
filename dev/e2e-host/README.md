# RealmKeep Systemd E2E Host Container

This directory provides a Docker-based Ubuntu 24.04 systemd appliance host (`systemd` + `sshd` + `ufw` + `iptables` + `docker.io` + `realmkeep.service`) for integration testing outside of a full KVM VM.

## Contents

- `Dockerfile`: Ubuntu 24.04 image with systemd PID 1, OpenSSH, UFW, iptables, Docker, and `/usr/local/bin/realmkeep`.
- `realmkeep.service`: systemd unit running `/usr/local/bin/realmkeep serve`.

## Usage

1. Build the `realmkeep` Linux binary first:
   ```bash
   make build
   ```
2. Build the host image from the repository root:
   ```bash
   docker build -f dev/e2e-host/Dockerfile -t realmkeep/e2e-host:dev .
   ```
3. Run with systemd and cgroups enabled (privileged or DinD environment required):
   ```bash
   docker run -d --name realmkeep-host \
     --privileged \
     --cgroupns=private \
     --tmpfs /run \
     --tmpfs /run/lock \
     -p 8080:8080 \
     realmkeep/e2e-host:dev
   ```
4. Check daemon health:
   ```bash
   curl -fsS http://127.0.0.1:8080/healthz
   ```
