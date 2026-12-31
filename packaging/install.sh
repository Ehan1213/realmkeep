#!/usr/bin/env bash
set -euo pipefail

# Realmkeep Ubuntu Server LTS installer.
# Downloads the latest GitHub release binary, verifies its SHA256SUMS entry,
# installs /usr/local/bin/realmkeep, creates directories, and enables realmkeep.service.

REPO="${REALMKEEP_REPO:-Ehan1213/realmkeep}"
INSTALL_BIN="${REALMKEEP_INSTALL_BIN:-/usr/local/bin/realmkeep}"
SERVICE_PATH="${REALMKEEP_SERVICE_PATH:-/etc/systemd/system/realmkeep.service}"
DATA_DIR="${REALMKEEP_DATA_DIR:-/srv/realmkeep}"
VERSION="${REALMKEEP_VERSION:-latest}"
INSTALL_SKILLS="${REALMKEEP_INSTALL_SKILLS:-0}"

if [[ "${EUID}" -ne 0 ]]; then
  echo "error: please run as root (e.g. sudo bash install.sh)" >&2
  exit 1
fi

for cmd in curl sha256sum install; do
  if ! command -v "${cmd}" >/dev/null 2>&1; then
    echo "error: required command '${cmd}' not found" >&2
    exit 1
  fi
done

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
if [[ "${OS}" != "linux" ]]; then
  echo "error: unsupported OS '${OS}'; Realmkeep supports Ubuntu Server LTS (linux)" >&2
  exit 1
fi

RAW_ARCH="$(uname -m)"
case "${RAW_ARCH}" in
  x86_64|amd64)
    ARCH="amd64"
    ;;
  aarch64|arm64)
    ARCH="arm64"
    ;;
  *)
    echo "error: unsupported architecture '${RAW_ARCH}' (supported: amd64, arm64)" >&2
    exit 1
    ;;
esac

ASSET_NAME="realmkeep-${OS}-${ARCH}"
if [[ "${VERSION}" == "latest" ]]; then
  BASE_URL="https://github.com/${REPO}/releases/latest/download"
else
  BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "==> Downloading ${ASSET_NAME} and SHA256SUMS from ${BASE_URL}..."
curl -fsSL -o "${TMP_DIR}/${ASSET_NAME}" "${BASE_URL}/${ASSET_NAME}"
curl -fsSL -o "${TMP_DIR}/SHA256SUMS" "${BASE_URL}/SHA256SUMS"

echo "==> Verifying SHA256 checksum..."
EXPECTED_LINE="$(grep -E "[[:space:]\*]${ASSET_NAME}\$" "${TMP_DIR}/SHA256SUMS" | head -n 1 || true)"
if [[ -z "${EXPECTED_LINE}" ]]; then
  echo "error: checksum entry for '${ASSET_NAME}' not found in SHA256SUMS" >&2
  exit 1
fi
EXPECTED_SUM="$(echo "${EXPECTED_LINE}" | awk '{print tolower($1)}')"
ACTUAL_SUM="$(sha256sum "${TMP_DIR}/${ASSET_NAME}" | awk '{print tolower($1)}')"
if [[ "${EXPECTED_SUM}" != "${ACTUAL_SUM}" ]]; then
  echo "error: SHA256 mismatch for ${ASSET_NAME} (expected ${EXPECTED_SUM}, got ${ACTUAL_SUM})" >&2
  exit 1
fi
echo "==> Checksum verified (${ACTUAL_SUM})."

echo "==> Installing binary to ${INSTALL_BIN}..."
install -m 0755 "${TMP_DIR}/${ASSET_NAME}" "${INSTALL_BIN}"

if ! command -v docker >/dev/null 2>&1; then
  echo "==> Docker not found; installing Docker Engine via get.docker.com..."
  curl -fsSL https://get.docker.com | sh
fi

if command -v apt-get >/dev/null 2>&1 && ! command -v avahi-daemon >/dev/null 2>&1; then
  echo "==> Installing avahi-daemon for http://$(hostname).local:8080 discovery..."
  DEBIAN_FRONTEND=noninteractive apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq avahi-daemon >/dev/null || true
fi

echo "==> Ensuring realmkeep directories exist..."
mkdir -p "${DATA_DIR}/games" "${DATA_DIR}/backups" /var/lib/realmkeep /etc/realmkeep

if [[ "${INSTALL_SKILLS}" == "1" || "${INSTALL_SKILLS}" == "true" ]]; then
  if ! command -v tar >/dev/null 2>&1; then
    echo "error: required command 'tar' not found for REALMKEEP_INSTALL_SKILLS=1" >&2
    exit 1
  fi
  SKILLS_ASSET="realmkeep-skills.tar.gz"
  echo "==> Downloading ${SKILLS_ASSET} from ${BASE_URL}..."
  curl -fsSL -o "${TMP_DIR}/${SKILLS_ASSET}" "${BASE_URL}/${SKILLS_ASSET}"
  echo "==> Verifying SHA256 checksum for ${SKILLS_ASSET}..."
  SKILLS_EXPECTED_LINE="$(grep -E "[[:space:]\*]${SKILLS_ASSET}\$" "${TMP_DIR}/SHA256SUMS" | head -n 1 || true)"
  if [[ -z "${SKILLS_EXPECTED_LINE}" ]]; then
    echo "error: checksum entry for '${SKILLS_ASSET}' not found in SHA256SUMS" >&2
    exit 1
  fi
  SKILLS_EXPECTED_SUM="$(echo "${SKILLS_EXPECTED_LINE}" | awk '{print tolower($1)}')"
  SKILLS_ACTUAL_SUM="$(sha256sum "${TMP_DIR}/${SKILLS_ASSET}" | awk '{print tolower($1)}')"
  if [[ "${SKILLS_EXPECTED_SUM}" != "${SKILLS_ACTUAL_SUM}" ]]; then
    echo "error: SHA256 mismatch for ${SKILLS_ASSET} (expected ${SKILLS_EXPECTED_SUM}, got ${SKILLS_ACTUAL_SUM})" >&2
    exit 1
  fi
  echo "==> Installing companion skills pack to ${DATA_DIR}/skills..."
  mkdir -p "${DATA_DIR}/skills"
  tar -xzf "${TMP_DIR}/${SKILLS_ASSET}" -C "${DATA_DIR}/skills"
fi

if [[ ! -f "${SERVICE_PATH}" ]]; then
  echo "==> Installing systemd unit to ${SERVICE_PATH}..."
  cat > "${SERVICE_PATH}" <<EOF
[Unit]
Description=Realmkeep Game Server Appliance Daemon
Documentation=https://github.com/${REPO}
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
ExecStart=${INSTALL_BIN} serve --data-dir ${DATA_DIR} --db ${DATA_DIR}/realmkeep.db --listen 0.0.0.0:8080
Restart=on-failure
RestartSec=5
TimeoutStopSec=30
LimitNOFILE=1048576

NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=${DATA_DIR} /var/lib/realmkeep /etc/realmkeep $(dirname "${INSTALL_BIN}")

[Install]
WantedBy=multi-user.target
EOF
  chmod 0644 "${SERVICE_PATH}"
fi

if command -v ufw >/dev/null 2>&1 && ufw status | grep -qi "Status: active"; then
  ufw allow 8080/tcp >/dev/null || true
  ufw allow 5353/udp >/dev/null || true
fi

if command -v systemctl >/dev/null 2>&1; then
  echo "==> Enabling docker, avahi-daemon, and realmkeep.service..."
  systemctl daemon-reload
  systemctl enable --now docker || true
  systemctl enable --now avahi-daemon >/dev/null 2>&1 || true
  systemctl enable realmkeep.service
  systemctl restart realmkeep.service
fi

HOST_SHORT="$(hostname -s 2>/dev/null || echo realmkeep)"
LAN_IP="$(hostname -I 2>/dev/null | awk '{print $1}' || true)"
echo "==> Realmkeep installed successfully!"
echo "    Open the dashboard at: http://${HOST_SHORT}.local:8080"
if [[ -n "${LAN_IP}" ]]; then
  echo "    Or by IP address:      http://${LAN_IP}:8080"
fi
