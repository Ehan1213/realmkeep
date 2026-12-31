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
  echo "warning: /dev/kvm is not writable by $(id -un); falling back to slow software emulation (run 'sudo chmod 666 /dev/kvm' or add user to kvm group for ~3-4m KVM speed)" >&2
  KVM_ARGS=(-cpu qemu64)
fi

LOG_FILE="${WORK_DIR}/serial.log"
INSTALL_LOG="${WORK_DIR}/install.log"
rm -f "${LOG_FILE}" "${INSTALL_LOG}"

# Extract casper/vmlinuz and casper/initrd from the Ubuntu ISO so we can pass
# `autoinstall console=ttyS0,115200n8` directly to the kernel without GRUB UI.
VMLINUZ="${WORK_DIR}/vmlinuz"
INITRD="${WORK_DIR}/initrd"
if [[ ! -f "${VMLINUZ}" || ! -f "${INITRD}" ]]; then
  echo "==> Extracting casper/vmlinuz and casper/initrd from ${UBUNTU_ISO}..."
  python3 - "${UBUNTU_ISO}" "${VMLINUZ}" "${INITRD}" <<'PYEOF'
import struct, sys

iso_path, out_vmlinuz, out_initrd = sys.argv[1:4]

def read_dir(f, lba, size):
    f.seek(lba * 2048)
    data = f.read(size)
    pos = 0
    entries = {}
    while pos < len(data):
        length = data[pos]
        if length == 0:
            pos = ((pos // 2048) + 1) * 2048
            continue
        rec = data[pos:pos+length]
        ext_lba = struct.unpack("<I", rec[2:6])[0]
        ext_size = struct.unpack("<I", rec[10:14])[0]
        name_len = rec[32]
        name = rec[33:33+name_len].decode("latin1").split(";")[0].rstrip(".").lower()
        entries[name] = (ext_lba, ext_size)
        pos += length
    return entries

def extract(f, lba, size, dest):
    f.seek(lba * 2048)
    rem = size
    with open(dest, "wb") as out:
        while rem > 0:
            chunk = f.read(min(rem, 1024 * 1024))
            if not chunk:
                break
            out.write(chunk)
            rem -= len(chunk)

with open(iso_path, "rb") as f:
    f.seek(16 * 2048)
    pvd = f.read(2048)
    assert pvd[0] == 1 and pvd[1:6] == b"CD001", "invalid ISO9660 PVD"
    root_rec = pvd[156:190]
    root_lba = struct.unpack("<I", root_rec[2:6])[0]
    root_size = struct.unpack("<I", root_rec[10:14])[0]
    root = read_dir(f, root_lba, root_size)
    casper_lba, casper_size = root["casper"]
    casper = read_dir(f, casper_lba, casper_size)
    extract(f, *casper["vmlinuz"], out_vmlinuz)
    extract(f, *casper["initrd"], out_initrd)
PYEOF
fi

OVMF_ARGS=()
if [[ -f /usr/share/OVMF/OVMF_CODE_4M.fd && -f /usr/share/OVMF/OVMF_VARS_4M.fd ]]; then
  OVMF_VARS="${WORK_DIR}/OVMF_VARS.fd"
  cp /usr/share/OVMF/OVMF_VARS_4M.fd "${OVMF_VARS}"
  OVMF_ARGS=(
    -machine q35
    -drive "if=pflash,format=raw,readonly=on,file=/usr/share/OVMF/OVMF_CODE_4M.fd"
    -drive "if=pflash,format=raw,file=${OVMF_VARS}"
  )
fi

QEMU_PID=""
cleanup() {
  if [[ -n "${QEMU_PID}" ]] && kill -0 "${QEMU_PID}" >/dev/null 2>&1; then
    kill "${QEMU_PID}" >/dev/null 2>&1 || true
    wait "${QEMU_PID}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

echo "==> Stage 1: Running unattended Ubuntu Autoinstall to NVMe (log: ${INSTALL_LOG})..."
timeout "${TIMEOUT_SEC}" qemu-system-x86_64 \
  "${KVM_ARGS[@]}" \
  "${OVMF_ARGS[@]}" \
  -m "${RAM_MB}" \
  -smp "${CPUS}" \
  -no-reboot \
  -display none \
  -monitor none \
  -serial "file:${INSTALL_LOG}" \
  -kernel "${VMLINUZ}" \
  -initrd "${INITRD}" \
  -append "autoinstall console=ttyS0,115200n8 ---" \
  -device "ahci,id=ahci0" \
  -drive "id=cd0,file=${UBUNTU_ISO},if=none,media=cdrom,readonly=on" \
  -device "ide-cd,bus=ahci0.0,drive=cd0" \
  -drive "id=cd1,file=${SEED_ISO},if=none,media=cdrom,readonly=on" \
  -device "ide-cd,bus=ahci0.1,drive=cd1" \
  -drive "id=nvme0,file=${NVME_IMG},if=none,format=qcow2" \
  -device "nvme,serial=RK-NVME-001,drive=nvme0" \
  -drive "id=hdd0,file=${HDD_IMG},if=none,format=qcow2" \
  -device "ide-hd,bus=ahci0.2,drive=hdd0,rotation_rate=7200" \
  -netdev "user,id=net0,hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22,hostfwd=tcp:127.0.0.1:${WEB_PORT}-:8080" \
  -device "virtio-net-pci,netdev=net0" </dev/null

echo "==> Stage 2: Booting installed dual-disk VM from NVMe (log: ${LOG_FILE})..."
qemu-system-x86_64 \
  "${KVM_ARGS[@]}" \
  "${OVMF_ARGS[@]}" \
  -m "${RAM_MB}" \
  -smp "${CPUS}" \
  -display none \
  -monitor none \
  -serial "file:${LOG_FILE}" \
  -drive "id=nvme0,file=${NVME_IMG},if=none,format=qcow2" \
  -device "nvme,serial=RK-NVME-001,drive=nvme0" \
  -device "ahci,id=ahci0" \
  -drive "id=hdd0,file=${HDD_IMG},if=none,format=qcow2" \
  -device "ide-hd,bus=ahci0.2,drive=hdd0,rotation_rate=7200" \
  -netdev "user,id=net0,hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22,hostfwd=tcp:127.0.0.1:${WEB_PORT}-:8080" \
  -device "virtio-net-pci,netdev=net0" </dev/null &
QEMU_PID=$!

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
PROFILE_JSON="$(ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -i "${SSH_KEY_FILE}" -p "${SSH_PORT}" \
  realmkeep@127.0.0.1 "realmkeep profile --json")"
echo "${PROFILE_JSON}"

echo "==> Asserting DataPath targets NVMe and BackupPath targets rotational HDD..."
if command -v python3 >/dev/null 2>&1; then
  printf '%s' "${PROFILE_JSON}" | python3 -c '
import json, sys

data = json.load(sys.stdin)
devices = (data.get("profile") or {}).get("block_devices") or []
rec = data.get("recommendation") or {}
data_path = rec.get("data_path") or ""
backup_path = rec.get("backup_path") or ""

def match_device(path):
    best = None
    best_len = -1
    for d in devices:
        mp = (d.get("mount_point") or "").rstrip("/")
        if not mp:
            mp = "/"
        if path == mp or path.startswith(mp.rstrip("/") + "/") or mp == "/":
            if len(mp) > best_len:
                best = d
                best_len = len(mp)
    return best

nvme_dev = match_device(data_path)
hdd_dev = match_device(backup_path)
if not data_path or data_path.startswith("/boot") or nvme_dev is None or nvme_dev.get("rotational") is not False:
    raise SystemExit(f"expected DataPath ({data_path!r}) on non-rotational NVMe/SSD device (not /boot), got {nvme_dev!r}")
if not backup_path or hdd_dev is None or hdd_dev.get("rotational") is not True:
    raise SystemExit(f"expected BackupPath ({backup_path!r}) on rotational HDD device, got {hdd_dev!r}")
nvme_path = nvme_dev.get("path")
nvme_tr = nvme_dev.get("transport")
nvme_rot = nvme_dev.get("rotational")
hdd_path = hdd_dev.get("path")
hdd_tr = hdd_dev.get("transport")
hdd_rot = hdd_dev.get("rotational")
print(f"OK: DataPath={data_path} -> {nvme_path} (transport={nvme_tr}, rotational={nvme_rot})")
print(f"OK: BackupPath={backup_path} -> {hdd_path} (transport={hdd_tr}, rotational={hdd_rot})")
'
elif command -v jq >/dev/null 2>&1; then
  DATA_PATH="$(printf '%s' "${PROFILE_JSON}" | jq -r '.recommendation.data_path // empty')"
  BACKUP_PATH="$(printf '%s' "${PROFILE_JSON}" | jq -r '.recommendation.backup_path // empty')"
  NVME_MATCH="$(printf '%s' "${PROFILE_JSON}" | jq -r --arg p "${DATA_PATH}" '
    [.profile.block_devices[] | select((.mount_point // "/") as $mp | ($p == $mp) or ($p | startswith(($mp | rtrimstr("/")) + "/")) or ($mp == "/"))]
    | max_by((.mount_point // "/") | length) | select(.rotational == false) | .path // empty')"
  HDD_MATCH="$(printf '%s' "${PROFILE_JSON}" | jq -r --arg p "${BACKUP_PATH}" '
    [.profile.block_devices[] | select((.mount_point // "/") as $mp | ($p == $mp) or ($p | startswith(($mp | rtrimstr("/")) + "/")) or ($mp == "/"))]
    | max_by((.mount_point // "/") | length) | select(.rotational == true) | .path // empty')"
  if [[ -z "${DATA_PATH}" || -z "${NVME_MATCH}" ]]; then
    echo "error: DataPath (${DATA_PATH}) does not target a non-rotational NVMe/SSD device" >&2
    exit 1
  fi
  if [[ -z "${BACKUP_PATH}" || -z "${HDD_MATCH}" ]]; then
    echo "error: BackupPath (${BACKUP_PATH}) does not target a rotational HDD device" >&2
    exit 1
  fi
  echo "OK: DataPath=${DATA_PATH} -> ${NVME_MATCH}, BackupPath=${BACKUP_PATH} -> ${HDD_MATCH}"
else
  echo "error: python3 or jq is required to assert dual-disk profile mapping" >&2
  exit 1
fi

echo "==> Verifying realmkeep doctor on booted VM..."
ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -i "${SSH_KEY_FILE}" -p "${SSH_PORT}" \
  realmkeep@127.0.0.1 "realmkeep doctor"
echo "==> QEMU dual-disk autoinstall smoke test succeeded."
