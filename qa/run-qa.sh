#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONTROL_PORT="${QA_CONTROL_PORT:-19090}"
TELECINE_BIN="${ROOT_DIR}/bin/telecine"
SANDBOX_BIN="${ROOT_DIR}/bin/qa-sandbox"
SANDBOX_PID=""

# Only a scratch dir this run makes with mktemp is deleted on exit. A
# QA_WORK_DIR the caller names is never deleted, however its path resolves;
# it is created if absent, and ".", ".." and a directory that already holds
# files are refused so a run does not mix its files into the caller's.
SCRATCH_WORK_DIR=""
if [[ -n "${QA_WORK_DIR:-}" ]]; then
  case "/${QA_WORK_DIR%/}" in
    */. | */..)
      echo "[qa] Refusing QA_WORK_DIR=${QA_WORK_DIR}: . and .. are not scratch directories" >&2
      exit 2
      ;;
  esac
  if [[ -e "${QA_WORK_DIR}" && ( ! -d "${QA_WORK_DIR}" || -n "$(ls -A -- "${QA_WORK_DIR}")" ) ]]; then
    echo "[qa] Refusing QA_WORK_DIR=${QA_WORK_DIR}: it exists and is not an empty directory" >&2
    exit 2
  fi
  mkdir -p -- "${QA_WORK_DIR}"
  # Absolute and physical (as is the scratch dir below), so the sandbox,
  # doctor and the Node runner (which runs from ROOT_DIR) all see the same
  # directory.
  WORK_DIR="$(CDPATH='' cd -P -- "${QA_WORK_DIR}" >/dev/null && pwd -P)"
  echo "[qa] Using QA_WORK_DIR ${WORK_DIR}; it is kept after the run"
else
  SCRATCH_WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/telecine-qa-XXXXXX")"
  WORK_DIR="$(CDPATH='' cd -P -- "${SCRATCH_WORK_DIR}" >/dev/null && pwd -P)"
fi

cleanup() {
  if [[ -n "${SANDBOX_PID}" ]] && kill -0 "${SANDBOX_PID}" 2>/dev/null; then
    kill -TERM "${SANDBOX_PID}" 2>/dev/null || true
    wait "${SANDBOX_PID}" 2>/dev/null || true
  fi
  if [[ -z "${QA_KEEP_WORK_DIR:-}" && -n "${SCRATCH_WORK_DIR}" ]]; then
    rm -rf -- "${SCRATCH_WORK_DIR}"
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
