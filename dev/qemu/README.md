# RealmKeep QEMU/KVM Autoinstall Verification Harness

This directory contains the scaffolding for full bare-metal / VM verification of `realmkeep iso` (`CIDATA` NoCloud seed generation) on a dual-disk virtual machine (NVMe SSD + rotational AHCI SATA HDD).

## Contents

- `test-iso.sh`: Headless QEMU/KVM launcher that:
  1. Generates a `CIDATA` `seed.iso` containing `user-data`, `meta-data`, and the static `realmkeep` binary.
  2. Provisions two virtual disks: a `24G` NVMe drive and a `40G` 7200 RPM SATA HDD.
  3. Boots Ubuntu Server LTS headless with user-mode NAT forwarding SSH (`2222 -> 22`) and the Web UI (`18080 -> 8080`).
  4. Waits for `/healthz` and verifies `realmkeep profile --json`.

## Prerequisites (Host with KVM)

- `qemu-system-x86_64`, `qemu-img`, `/dev/kvm`, `curl`, `ssh-keygen`, `ssh`
- Ubuntu Server 24.04 LTS ISO (`UBUNTU_ISO=/path/to/ubuntu-24.04-live-server-amd64.iso`)
- Built `bin/realmkeep` (`make build`)

## Running (when on a KVM-capable host)

```bash
UBUNTU_ISO=/path/to/ubuntu-24.04-live-server-amd64.iso ./dev/qemu/test-iso.sh
```
