#!/usr/bin/env bash
set -euo pipefail

export TMPDIR="${TMPDIR:-/data/tmp}"

SRC_PGHOST="${PGHOST:-/run/user/1000/qm-pg}"
SRC_DB="quartermaster"
SCRATCH_DIR="${QM_PG_SCRATCH_DIR:-${TMPDIR}/qm-pg-phase0}"
SCRATCH_PGDATA="${SCRATCH_DIR}/data"
SCRATCH_SOCK="${SCRATCH_DIR}/sock"
SCRATCH_LOG="${SCRATCH_DIR}/postgres.log"

if [[ "${1:-}" == "--stop" ]]; then
  if [[ -f "${SCRATCH_PGDATA}/postmaster.pid" ]]; then
    pg_ctl -D "$SCRATCH_PGDATA" -m fast stop
  else
    echo "Scratch Postgres is not running (${SCRATCH_PGDATA})"
  fi
  exit 0
fi

TARGET_DB="${1:-${QM_CLONE_DB:-quartermaster_phase0}}"

if [[ -z "$TARGET_DB" || "$TARGET_DB" == "quartermaster" ]]; then
  echo "error: refusing to overwrite live database 'quartermaster' (target='$TARGET_DB')" >&2
  exit 1
fi

if [[ ! "$TARGET_DB" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ]]; then
  echo "error: invalid target database identifier: '$TARGET_DB'" >&2
  exit 1
fi

# The live quartermaster-postgres cluster's pg_hba.conf rejects local
# connections to any database other than quartermaster, postgres, and
# replication. Unless TARGET_PGHOST is explicitly provided, restore into an
# isolated scratch Postgres instance under $SCRATCH_DIR so the live cluster
# remains strictly read-only.
if [[ -n "${TARGET_PGHOST:-}" ]]; then
  DEST_PGHOST="$TARGET_PGHOST"
else
  DEST_PGHOST="$SCRATCH_SOCK"
  mkdir -p "$SCRATCH_DIR" "$SCRATCH_SOCK"
  chmod 700 "$SCRATCH_SOCK"

  if [[ ! -f "${SCRATCH_PGDATA}/PG_VERSION" ]]; then
    initdb -D "$SCRATCH_PGDATA" \
      --encoding=UTF8 \
      --locale=C.UTF-8 \
      --auth-local=peer \
      --auth-host=reject >/dev/null
    cat >>"${SCRATCH_PGDATA}/postgresql.conf" <<EOF
listen_addresses = ''
unix_socket_directories = '${SCRATCH_SOCK}'
EOF
    cat >"${SCRATCH_PGDATA}/pg_hba.conf" <<'EOF'
local   all   all   peer
EOF
  fi

  if ! pg_isready -h "$DEST_PGHOST" -q; then
    pg_ctl -D "$SCRATCH_PGDATA" -l "$SCRATCH_LOG" -w start >/dev/null
  fi

  has_qm_owner="$(psql -h "$DEST_PGHOST" -X -A -t -q -d postgres \
    -c "SELECT count(*) FROM pg_roles WHERE rolname = 'qm_owner';")"
  if [[ "$has_qm_owner" == "0" ]]; then
    current_user="$(id -un)"
    pg_dumpall --roles-only -h "$SRC_PGHOST" -l postgres \
      | grep -v -E "^CREATE ROLE ${current_user};$" \
      | psql -h "$DEST_PGHOST" -X -v ON_ERROR_STOP=1 -q -d postgres >/dev/null
  fi
fi

psql -h "$DEST_PGHOST" -X -v ON_ERROR_STOP=1 -q -d postgres \
  -c "DROP DATABASE IF EXISTS \"${TARGET_DB}\" WITH (FORCE);" \
  -c "CREATE DATABASE \"${TARGET_DB}\";"

pg_dump -h "$SRC_PGHOST" -d "$SRC_DB" \
  | psql -h "$DEST_PGHOST" -X -v ON_ERROR_STOP=1 -q -d "$TARGET_DB" >/dev/null

echo "Cloned ${SRC_DB} (PGHOST=${SRC_PGHOST}) -> ${TARGET_DB} (QM_PG_SOCKET=${DEST_PGHOST})"
psql -h "$DEST_PGHOST" -X -v ON_ERROR_STOP=1 -d "$TARGET_DB" -c "
SELECT 'qm_core.schema_migrations' AS table_name, count(*) AS row_count FROM qm_core.schema_migrations
UNION ALL
SELECT 'qm_core.tasks', count(*) FROM qm_core.tasks
UNION ALL
SELECT 'qm_core.execution_plans', count(*) FROM qm_core.execution_plans;
"
