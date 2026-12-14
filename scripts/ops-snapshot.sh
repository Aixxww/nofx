#!/usr/bin/env bash
# scripts/ops-snapshot.sh — Atomic online SQLite backup & pre-restart stderr log archive.
#
# Preserves Docker container stdout/stderr logs (including stdlib log.Printf
# [FLOW-TELEMETRY] and [418-BAN] history that Docker wipes on container
# recreation) and takes a lock-safe online SQLite snapshot via `VACUUM INTO`
# verified with `PRAGMA integrity_check == "ok"`.
#
# Usage:
#   EVIDENCE_RETENTION_FREEZE=1 ./scripts/ops-snapshot.sh \
#     --container nofx-trading \
#     --data-dir /root/nofx/data \
#     --keep 7

set -euo pipefail
umask 077

CONTAINER="nofx-trading"
DATA_DIR="/root/nofx/data"
CONTAINER_DATA_DIR="/app/data"
KEEP=7
ENV_FILE=""

usage() {
  cat <<'EOF'
Usage: ops-snapshot.sh [OPTIONS]

Options:
  --container <name>           Docker container name (default: nofx-trading)
  --data-dir <path>            Host data directory bind-mounted to /app/data (default: /root/nofx/data)
  --container-data-dir <path>  In-container data directory (default: /app/data)
  --keep <N>                   Number of recent backups/logs to retain when EVIDENCE_RETENTION_FREEZE != 1 (default: 7)
  --env-file <path>            Optional path to .env for DATA_ENCRYPTION_KEY SHA-256 prefix16 pairing (default: <data-dir>/../.env)
  -h, --help                   Show this help message

Environment:
  EVIDENCE_RETENTION_FREEZE=1  Disable rotation/deletion of older backups (recommended during audit/cutover windows)
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --container)
      [ "$#" -ge 2 ] || { echo "ERROR: --container requires a value" >&2; exit 2; }
      CONTAINER="$2"
      shift 2
      ;;
    --container=*)
      CONTAINER="${1#*=}"
      shift
      ;;
    --data-dir)
      [ "$#" -ge 2 ] || { echo "ERROR: --data-dir requires a value" >&2; exit 2; }
      DATA_DIR="$2"
      shift 2
      ;;
    --data-dir=*)
      DATA_DIR="${1#*=}"
      shift
      ;;
    --container-data-dir)
      [ "$#" -ge 2 ] || { echo "ERROR: --container-data-dir requires a value" >&2; exit 2; }
      CONTAINER_DATA_DIR="$2"
      shift 2
      ;;
    --container-data-dir=*)
      CONTAINER_DATA_DIR="${1#*=}"
      shift
      ;;
    --keep)
      [ "$#" -ge 2 ] || { echo "ERROR: --keep requires a value" >&2; exit 2; }
      KEEP="$2"
      shift 2
      ;;
    --keep=*)
      KEEP="${1#*=}"
      shift
      ;;
    --env-file)
      [ "$#" -ge 2 ] || { echo "ERROR: --env-file requires a value" >&2; exit 2; }
      ENV_FILE="$2"
      shift 2
      ;;
    --env-file=*)
      ENV_FILE="${1#*=}"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [ -z "${CONTAINER}" ]; then
  echo "ERROR: --container cannot be empty" >&2
  exit 2
fi
if [ -z "${DATA_DIR}" ] || [ -z "${CONTAINER_DATA_DIR}" ]; then
  echo "ERROR: --data-dir and --container-data-dir cannot be empty" >&2
  exit 2
fi
if ! [[ "${KEEP}" =~ ^[1-9][0-9]*$ ]]; then
  echo "ERROR: --keep must be a positive integer >= 1 (got '${KEEP}')" >&2
  exit 2
fi

case "${DATA_DIR}:${CONTAINER_DATA_DIR}" in
  *"'"*|*$'\n'*|*$'\r'*)
    echo "ERROR: data directory paths must not contain quotes or control characters" >&2
    exit 2
    ;;
esac

for seg in ${DATA_DIR//\// } ${CONTAINER_DATA_DIR//\// }; do
  if [ "${seg}" = ".." ]; then
    echo "ERROR: path traversal ('..') is not allowed in data directory paths" >&2
    exit 2
  fi
done

DATA_DIR="${DATA_DIR%/}"
CONTAINER_DATA_DIR="${CONTAINER_DATA_DIR%/}"
if [ -z "${ENV_FILE}" ]; then
  ENV_FILE="$(dirname "${DATA_DIR}")/.env"
fi

BACKUP_DIR="${DATA_DIR}/backups"
CONTAINER_DB="${CONTAINER_DATA_DIR}/data.db"
CONTAINER_BACKUP_DIR="${CONTAINER_DATA_DIR}/backups"

mkdir -p -m 700 "${BACKUP_DIR}"
chmod 700 "${BACKUP_DIR}" 2>/dev/null || true

TS="$(date -u +%Y%m%dT%H%M%SZ)"
if [ -e "${BACKUP_DIR}/data_${TS}.db" ] || [ -e "${BACKUP_DIR}/container_${TS}.log" ]; then
  TS="${TS}_$$"
fi

LOG_ARCHIVE="${BACKUP_DIR}/container_${TS}.log"
HOST_BACKUP_DB="${BACKUP_DIR}/data_${TS}.db"
CONTAINER_BACKUP_DB="${CONTAINER_BACKUP_DIR}/data_${TS}.db"
META_FILE="${HOST_BACKUP_DB}.meta.json"

compute_key_fingerprint() {
  local env_path="$1"
  if [ ! -r "${env_path}" ]; then
    printf ''
    return 0
  fi
  local raw_line raw_val
  raw_line="$(grep -E '^[[:space:]]*(export[[:space:]]+)?DATA_ENCRYPTION_KEY=' "${env_path}" | tail -n 1 || true)"
  if [ -z "${raw_line}" ]; then
    printf ''
    return 0
  fi
  raw_val="${raw_line#*=}"
  # Trim leading/trailing whitespace and optional matching single/double quotes.
  raw_val="$(printf '%s' "${raw_val}" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
  if [[ "${raw_val}" =~ ^\"(.*)\"$ ]]; then
    raw_val="${BASH_REMATCH[1]}"
  elif [[ "${raw_val}" =~ ^\'(.*)\'$ ]]; then
    raw_val="${BASH_REMATCH[1]}"
  fi
  if [ -z "${raw_val}" ]; then
    printf ''
    return 0
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    printf 'nofx-key-id-v1:%s' "${raw_val}" | sha256sum | awk '{print substr($1, 1, 16)}'
  elif command -v shasum >/dev/null 2>&1; then
    printf 'nofx-key-id-v1:%s' "${raw_val}" | shasum -a 256 | awk '{print substr($1, 1, 16)}'
  elif command -v openssl >/dev/null 2>&1; then
    printf 'nofx-key-id-v1:%s' "${raw_val}" | openssl dgst -sha256 -r | awk '{print substr($1, 1, 16)}'
  else
    printf ''
  fi
}

echo "[ops-snapshot] Archiving container logs for '${CONTAINER}' -> ${LOG_ARCHIVE}"
docker logs "${CONTAINER}" > "${LOG_ARCHIVE}" 2>&1
chmod 600 "${LOG_ARCHIVE}"

FLOW_TELEM_LINES="$(grep -cF '[FLOW-TELEMETRY]' "${LOG_ARCHIVE}" || true)"
BAN_418_LINES="$(grep -cF '[418-BAN]' "${LOG_ARCHIVE}" || true)"
echo "[ops-snapshot] Log archive saved ([FLOW-TELEMETRY]=${FLOW_TELEM_LINES}, [418-BAN]=${BAN_418_LINES})"

echo "[ops-snapshot] Creating online SQLite snapshot via VACUUM INTO -> ${CONTAINER_BACKUP_DB}"
docker exec "${CONTAINER}" mkdir -p -m 700 "${CONTAINER_BACKUP_DIR}"
docker exec "${CONTAINER}" sqlite3 "${CONTAINER_DB}" ".timeout 30000" "VACUUM INTO '${CONTAINER_BACKUP_DB}';"

echo "[ops-snapshot] Verifying PRAGMA integrity_check on ${CONTAINER_BACKUP_DB}"
INTEGRITY_CHECK="$(docker exec "${CONTAINER}" sqlite3 "${CONTAINER_BACKUP_DB}" "PRAGMA integrity_check;" | tr -d '\r')"
if [ "${INTEGRITY_CHECK}" != "ok" ]; then
  echo "ERROR: SQLite backup failed PRAGMA integrity_check: ${INTEGRITY_CHECK}" >&2
  rm -f -- "${HOST_BACKUP_DB}" 2>/dev/null || true
  docker exec "${CONTAINER}" rm -f -- "${CONTAINER_BACKUP_DB}" 2>/dev/null || true
  exit 1
fi

chmod 600 "${HOST_BACKUP_DB}" 2>/dev/null || docker exec "${CONTAINER}" chmod 600 "${CONTAINER_BACKUP_DB}" 2>/dev/null || true

KEY_FP="$(compute_key_fingerprint "${ENV_FILE}")"
FREEZE_FLAG="${EVIDENCE_RETENTION_FREEZE:-0}"
CREATED_UTC="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
SOURCE_DB_BYTES=0
if [ -f "${DATA_DIR}/data.db" ]; then
  SOURCE_DB_BYTES="$(wc -c < "${DATA_DIR}/data.db" | tr -d '[:space:]')"
fi

cat > "${META_FILE}" <<EOF
{
  "created_at_utc": "${CREATED_UTC}",
  "container": "${CONTAINER}",
  "source_db_bytes": ${SOURCE_DB_BYTES},
  "backup_db": "${HOST_BACKUP_DB}",
  "log_archive": "${LOG_ARCHIVE}",
  "integrity_check": "ok",
  "flow_telemetry_lines": ${FLOW_TELEM_LINES},
  "ban_418_lines": ${BAN_418_LINES},
  "evidence_retention_freeze": "${FREEZE_FLAG}",
  "data_key_sha256_prefix16": "${KEY_FP}"
}
EOF
chmod 600 "${META_FILE}"

echo "[ops-snapshot] Verified integrity_check=ok (key_fp=${KEY_FP:-none}, meta=${META_FILE})"

if [ "${FREEZE_FLAG}" = "1" ]; then
  echo "[ops-snapshot] EVIDENCE_RETENTION_FREEZE=1 -> skipping backup rotation"
else
  shopt -s nullglob
  db_files=( "${BACKUP_DIR}"/data_*.db )
  if (( ${#db_files[@]} > KEEP )); then
    mapfile -t sorted_dbs < <(printf '%s\n' "${db_files[@]}" | LC_ALL=C sort)
    remove_count=$(( ${#sorted_dbs[@]} - KEEP ))
    for (( i=0; i<remove_count; i++ )); do
      old_db="${sorted_dbs[$i]}"
      echo "[ops-snapshot] Rotating old DB snapshot: ${old_db}"
      rm -f -- "${old_db}" "${old_db}.meta.json"
    done
  fi

  log_files=( "${BACKUP_DIR}"/container_*.log )
  if (( ${#log_files[@]} > KEEP )); then
    mapfile -t sorted_logs < <(printf '%s\n' "${log_files[@]}" | LC_ALL=C sort)
    remove_count=$(( ${#sorted_logs[@]} - KEEP ))
    for (( i=0; i<remove_count; i++ )); do
      old_log="${sorted_logs[$i]}"
      echo "[ops-snapshot] Rotating old container log archive: ${old_log}"
      rm -f -- "${old_log}"
    done
  fi
  shopt -u nullglob
fi

echo "[ops-snapshot] Snapshot complete: db=${HOST_BACKUP_DB} log=${LOG_ARCHIVE}"
