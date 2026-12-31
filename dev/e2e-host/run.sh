#!/usr/bin/env bash
set -euo pipefail

# Boots a privileged Ubuntu 24.04 systemd container running realmkeep.service,
# verifies /healthz, runs `realmkeep doctor`, and optionally checks 2x Ansible
# provisioning idempotency when --with-ansible is passed or the pinned
# creator-ee image is already present locally.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
GO_BIN="${GO:-go}"
IMAGE_TAG="${REALMKEEP_E2E_HOST_IMAGE:-realmkeep/e2e-host:dev}"
CONTAINER_NAME="${REALMKEEP_E2E_HOST_CONTAINER:-realmkeep-e2e-host-$$}"
HOST_PORT="${REALMKEEP_E2E_HOST_PORT:-18088}"
TIMEOUT_SEC="${REALMKEEP_E2E_HOST_TIMEOUT:-90}"
DEFAULT_ANSIBLE_IMAGE="quay.io/ansible/creator-ee@sha256:335246cec55cde727eba150a4bcaa735bb2bc51d24d7410ff26a512f83871877"
ANSIBLE_IMAGE="${REALMKEEP_ANSIBLE_IMAGE_DIGEST:-${DEFAULT_ANSIBLE_IMAGE}}"

WITH_ANSIBLE="auto"
for arg in "$@"; do
  case "${arg}" in
    --with-ansible)
      WITH_ANSIBLE="yes"
      ;;
    --no-ansible)
      WITH_ANSIBLE="no"
      ;;
    *)
      echo "usage: $0 [--with-ansible|--no-ansible]" >&2
      exit 2
      ;;
  esac
done

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker is required" >&2
  exit 1
fi

cleanup() {
  local rc=$?
  if [[ ${rc} -ne 0 ]]; then
    echo "==> E2E host container failed (exit ${rc}); collecting journal/service logs..." >&2
    docker exec "${CONTAINER_NAME}" journalctl -u realmkeep.service --no-pager -n 100 >&2 || true
  fi
  docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "==> Building linux realmkeep binary..."
mkdir -p "${ROOT_DIR}/bin"
VERSION="$(git -C "${ROOT_DIR}" describe --tags --always --dirty 2>/dev/null || echo dev)"
CGO_ENABLED=0 GOOS=linux "${GO_BIN}" build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o "${ROOT_DIR}/bin/realmkeep" ./cmd/realmkeep

echo "==> Building ${IMAGE_TAG} image..."
docker build -f "${ROOT_DIR}/dev/e2e-host/Dockerfile" -t "${IMAGE_TAG}" "${ROOT_DIR}"

echo "==> Starting privileged systemd container ${CONTAINER_NAME} on 127.0.0.1:${HOST_PORT}..."
docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
docker run -d \
  --name "${CONTAINER_NAME}" \
  --privileged \
  --cgroupns=private \
  --tmpfs /run \
  --tmpfs /run/lock \
  -p "127.0.0.1:${HOST_PORT}:8080" \
  "${IMAGE_TAG}" >/dev/null

echo "==> Waiting up to ${TIMEOUT_SEC}s for http://127.0.0.1:${HOST_PORT}/healthz..."
DEADLINE=$(( $(date +%s) + TIMEOUT_SEC ))
until curl -fsS "http://127.0.0.1:${HOST_PORT}/healthz" >/dev/null 2>&1; do
  if [[ "$(docker inspect -f '{{.State.Running}}' "${CONTAINER_NAME}" 2>/dev/null || echo false)" != "true" ]]; then
    echo "error: container ${CONTAINER_NAME} exited unexpectedly" >&2
    docker logs "${CONTAINER_NAME}" >&2 || true
    exit 1
  fi
  if [[ $(date +%s) -ge ${DEADLINE} ]]; then
    echo "error: timed out waiting for /healthz on 127.0.0.1:${HOST_PORT}" >&2
    exit 1
  fi
  sleep 2
done

echo "==> /healthz is healthy. Running realmkeep doctor inside container..."
docker exec "${CONTAINER_NAME}" realmkeep doctor

run_ansible="false"
if [[ "${WITH_ANSIBLE}" == "yes" ]]; then
  run_ansible="true"
elif [[ "${WITH_ANSIBLE}" == "auto" ]]; then
  if docker image inspect "${ANSIBLE_IMAGE}" >/dev/null 2>&1; then
    run_ansible="true"
  else
    echo "==> Skipping Ansible idempotency check (${ANSIBLE_IMAGE} not cached locally; pass --with-ansible to force)."
  fi
fi

if [[ "${run_ansible}" == "true" ]]; then
  if ! docker image inspect "${ANSIBLE_IMAGE}" >/dev/null 2>&1; then
    echo "==> Pulling ${ANSIBLE_IMAGE}..."
    docker pull "${ANSIBLE_IMAGE}"
  fi

  SSH_PORT="$(docker port "${CONTAINER_NAME}" 22/tcp 2>/dev/null || true)"
  TMP_WORK="$(mktemp -d)"
  trap 'rm -rf "${TMP_WORK}"; cleanup' EXIT

  ssh-keygen -t ed25519 -N "" -f "${TMP_WORK}/id_ed25519" >/dev/null
  chmod 0600 "${TMP_WORK}/id_ed25519"
  docker exec -i "${CONTAINER_NAME}" bash -lc \
    'mkdir -p /root/.ssh && chmod 0700 /root/.ssh && cat >> /root/.ssh/authorized_keys && chmod 0600 /root/.ssh/authorized_keys' \
    < "${TMP_WORK}/id_ed25519.pub"

  cp -r "${ROOT_DIR}/internal/ansible/playbooks" "${TMP_WORK}/playbooks"
  CONTAINER_IP="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${CONTAINER_NAME}")"
  if [[ -z "${CONTAINER_IP}" ]]; then
    echo "error: could not determine container IP for ${CONTAINER_NAME}" >&2
    exit 1
  fi
  cat > "${TMP_WORK}/inventory.ini" <<EOF
[all]
target ansible_host=${CONTAINER_IP} ansible_port=22 ansible_user=root ansible_ssh_private_key_file=/work/id_ed25519 ansible_ssh_common_args='-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o IdentitiesOnly=yes -o BatchMode=yes'
EOF

  echo "==> Ansible pass 1 (apply site.yml)..."
  docker run --rm --user 0:0 --network bridge -e ANSIBLE_NOCOLOR=1 \
    -v "${TMP_WORK}:/work:ro" \
    "${ANSIBLE_IMAGE}" \
    ansible-playbook -i /work/inventory.ini /work/playbooks/site.yml

  echo "==> Ansible pass 2 (idempotency check: expect changed=0 failed=0)..."
  PASS2_OUT="$(docker run --rm --user 0:0 --network bridge -e ANSIBLE_NOCOLOR=1 \
    -v "${TMP_WORK}:/work:ro" \
    "${ANSIBLE_IMAGE}" \
    ansible-playbook -i /work/inventory.ini /work/playbooks/site.yml 2>&1)"
  echo "${PASS2_OUT}"
  if ! echo "${PASS2_OUT}" | grep -Eq 'ok=[0-9]+\s+changed=0\s+unreachable=0\s+failed=0'; then
    echo "error: Ansible pass 2 was not idempotent (expected changed=0 unreachable=0 failed=0)" >&2
    exit 1
  fi
  echo "==> Ansible 2x idempotency check passed."
fi

echo "==> E2E host container check succeeded."
