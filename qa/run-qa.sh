#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONTROL_PORT="${QA_CONTROL_PORT:-19090}"
TELECINE_BIN="${ROOT_DIR}/bin/telecine"
SANDBOX_BIN="${ROOT_DIR}/bin/qa-sandbox"
SANDBOX_PID=""

# The work dir is deleted on exit, so it must be a directory this run
# creates. QA_WORK_DIR may name a new path, or an empty directory, which is
# kept; never ".", ".." or a directory that already holds files.
WORK_DIR_CREATED=""
if [[ -n "${QA_WORK_DIR:-}" ]]; then
  WORK_DIR="${QA_WORK_DIR}"
  case "/${WORK_DIR%/}" in
    */. | */..)
      echo "[qa] Refusing QA_WORK_DIR=${QA_WORK_DIR}: . and .. are not scratch directories" >&2
      exit 2
      ;;
  esac
  if [[ -e "${WORK_DIR}" ]]; then
    if [[ ! -d "${WORK_DIR}" || -n "$(ls -A -- "${WORK_DIR}")" ]]; then
      echo "[qa] Refusing QA_WORK_DIR=${QA_WORK_DIR}: it exists and is not an empty directory" >&2
      exit 2
    fi
  else
    mkdir -p -- "${WORK_DIR}"
    WORK_DIR_CREATED=1
  fi
else
  WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/telecine-qa-XXXXXX")"
  WORK_DIR_CREATED=1
fi
# Absolute, so the sandbox, doctor and the Node runner (which runs from
# ROOT_DIR) all see the same directory however QA_WORK_DIR was given.
WORK_DIR="$(CDPATH= cd -- "${WORK_DIR}" >/dev/null && pwd)"

cleanup() {
  if [[ -n "${SANDBOX_PID}" ]] && kill -0 "${SANDBOX_PID}" 2>/dev/null; then
    kill -TERM "${SANDBOX_PID}" 2>/dev/null || true
    wait "${SANDBOX_PID}" 2>/dev/null || true
  fi
  if [[ -z "${QA_KEEP_WORK_DIR:-}" && -n "${WORK_DIR_CREATED}" ]]; then
    rm -rf -- "${WORK_DIR}"
  fi
}
trap cleanup EXIT INT TERM

if [[ ! -f "${ROOT_DIR}/internal/webui/dist/index.html" ]]; then
  echo "[qa] Building Web UI bundle..."
  (cd "${ROOT_DIR}/web" && pnpm install --frozen-lockfile && pnpm build)
fi

echo "[qa] Building Telecine and sandbox binaries..."
(cd "${ROOT_DIR}" && go build -o "${TELECINE_BIN}" ./cmd/telecine && go build -o "${SANDBOX_BIN}" ./qa/sandbox)

SANDBOX_STDOUT="${WORK_DIR}/sandbox.stdout"
SANDBOX_STDERR="${WORK_DIR}/sandbox.stderr"

echo "[qa] Starting Telecine QA sandbox (work-dir=${WORK_DIR}, control-port=${CONTROL_PORT})..."
# From ROOT_DIR, where the journey runner and so doctor run too, so telecine
# and doctor resolve a relative path in the sandbox config the same way.
cd -- "${ROOT_DIR}"
# Started directly, not through go run or a subshell, so SANDBOX_PID is the
# sandbox itself and cleanup's SIGTERM stops it and the telecine it supervises.
"${SANDBOX_BIN}" \
  --work-dir "${WORK_DIR}" \
  --telecine-bin "${TELECINE_BIN}" \
  --control-port "${CONTROL_PORT}" \
  >"${SANDBOX_STDOUT}" 2>"${SANDBOX_STDERR}" &
SANDBOX_PID=$!

READY_LINE=""
for _ in $(seq 1 300); do
  if ! kill -0 "${SANDBOX_PID}" 2>/dev/null; then
    echo "[qa] Sandbox exited prematurely:" >&2
    cat "${SANDBOX_STDERR}" >&2 || true
    exit 1
  fi
  if grep -q '^READY ' "${SANDBOX_STDOUT}" 2>/dev/null; then
    READY_LINE="$(grep '^READY ' "${SANDBOX_STDOUT}" | head -n 1)"
    break
  fi
  sleep 0.1
done

if [[ -z "${READY_LINE}" ]]; then
  echo "[qa] Timed out waiting for sandbox READY line" >&2
  cat "${SANDBOX_STDERR}" >&2 || true
  exit 1
fi

READY_JSON="${READY_LINE#READY }"
echo "[qa] Sandbox ready: ${READY_JSON}"

export QA_CONTROL_URL="http://127.0.0.1:${CONTROL_PORT}"
export QA_READY_JSON="${READY_JSON}"
export QA_TELECINE_BIN="${TELECINE_BIN}"
export QA_DATA_DIR="${WORK_DIR}/config"

echo "[qa] Running user journeys..."
(cd "${ROOT_DIR}" && node web/scripts/qa-user-journeys.mjs)
