#!/usr/bin/env bash
set -euo pipefail

# Headless QEMU/KVM dual-disk (NVMe + rotational HDD) Ubuntu Autoinstall CIDATA ISO smoke test.
# NOTE: Requires qemu-system-x86_64, qemu-img, KVM (/dev/kvm), and an Ubuntu Server LTS ISO.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK_DIR="${REALMKEEP_QEMU_DIR:-${ROOT_DIR}/.dev-qemu}"
UBUNTU_ISO="${UBUNTU_ISO:-${WORK_DIR}/ubuntu-24.04-live-server-amd64.iso}"
SEED_ISO="${SEED_ISO:-${WORK_DIR}/seed.iso}"
NVME_IMG="${WORK_DIR}/nvme0n1.qcow2"
HDD_IMG="${WORK_DIR}/sda.qcow2"
SSH_PORT="${QEMU_SSH_PORT:-2222}"
WEB_PORT="${QEMU_WEB_PORT:-18080}"
RAM_MB="${QEMU_RAM_MB:-4096}"
CPUS="${QEMU_CPUS:-4}"
TIMEOUT_SEC="${QEMU_TIMEOUT_SEC:-900}"

if ! command -v qemu-system-x86_64 >/dev/null 2>&1; then
  echo "error: qemu-system-x86_64 is required" >&2
  exit 1
fi
if ! command -v qemu-img >/dev/null 2>&1; then
  echo "error: qemu-img is required" >&2
  exit 1
fi
if [[ ! -f "${UBUNTU_ISO}" ]]; then
  echo "error: UBUNTU_ISO not found at ${UBUNTU_ISO}" >&2
  exit 1
fi

mkdir -p "${WORK_DIR}"

SSH_KEY_FILE="${WORK_DIR}/id_ed25519"
if [[ ! -f "${SSH_KEY_FILE}" ]]; then
  ssh-keygen -t ed25519 -N "" -f "${SSH_KEY_FILE}" >/dev/null
fi
SSH_PUB_KEY="$(cat "${SSH_KEY_FILE}.pub")"

echo "==> Building realmkeep static binary and CIDATA seed ISO..."
"${ROOT_DIR}/bin/realmkeep" iso \
  --out "${SEED_ISO}" \
  --hostname "realmkeep-vm" \
  --user "realmkeep" \
  --ssh-key "${SSH_PUB_KEY}" \
  --static-binary "${ROOT_DIR}/bin/realmkeep"

rm -f "${NVME_IMG}" "${HDD_IMG}"
qemu-img create -f qcow2 "${NVME_IMG}" 24G >/dev/null
qemu-img create -f qcow2 "${HDD_IMG}" 40G >/dev/null

KVM_ARGS=()
if [[ -w /dev/kvm ]]; then
  KVM_ARGS=(-enable-kvm -cpu host)
else
  KVM_ARGS=(-cpu qemu64)
fi

LOG_FILE="${WORK_DIR}/serial.log"
rm -f "${LOG_FILE}"

echo "==> Booting QEMU dual-disk VM (NVMe + AHCI SATA HDD)..."
qemu-system-x86_64 \
  "${KVM_ARGS[@]}" \
  -m "${RAM_MB}" \
  -smp "${CPUS}" \
  -nographic \
  -serial "file:${LOG_FILE}" \
  -drive "file=${UBUNTU_ISO},media=cdrom,readonly=on" \
  -drive "file=${SEED_ISO},media=cdrom,readonly=on" \
  -drive "id=nvme0,file=${NVME_IMG},if=none,format=qcow2" \
  -device "nvme,serial=RK-NVME-001,drive=nvme0" \
  -device "ahci,id=ahci0" \
  -drive "id=hdd0,file=${HDD_IMG},if=none,format=qcow2" \
  -device "ide-hd,bus=ahci0.0,drive=hdd0,rotation_rate=7200" \
  -netdev "user,id=net0,hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22,hostfwd=tcp:127.0.0.1:${WEB_PORT}-:8080" \
  -device "virtio-net-pci,netdev=net0" &
QEMU_PID=$!

cleanup() {
  if kill -0 "${QEMU_PID}" >/dev/null 2>&1; then
    kill "${QEMU_PID}" >/dev/null 2>&1 || true
    wait "${QEMU_PID}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

echo "==> Waiting up to ${TIMEOUT_SEC}s for http://127.0.0.1:${WEB_PORT}/healthz..."
DEADLINE=$(( $(date +%s) + TIMEOUT_SEC ))
until curl -fsS "http://127.0.0.1:${WEB_PORT}/healthz" >/dev/null 2>&1; do
  if ! kill -0 "${QEMU_PID}" >/dev/null 2>&1; then
    echo "error: QEMU exited before /healthz became ready (see ${LOG_FILE})" >&2
    exit 1
  fi
  if [[ $(date +%s) -ge ${DEADLINE} ]]; then
    echo "error: timed out waiting for VM /healthz (see ${LOG_FILE})" >&2
    exit 1
  fi
  sleep 5
done

echo "==> /healthz is up! Verifying dual-disk profile via SSH..."
ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -i "${SSH_KEY_FILE}" -p "${SSH_PORT}" \
  realmkeep@127.0.0.1 "realmkeep profile --json"
echo "==> QEMU dual-disk autoinstall smoke test succeeded."
