#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

PGHOST="${PGHOST:-/run/user/1000/qm-pg}"
SRC_DB="quartermaster"
OUT_PATH="${REPO_ROOT}/crates/qm-store/tests/fixtures/store_snapshot.json"

mkdir -p "$(dirname "$OUT_PATH")"

tmp_file="$(mktemp "${OUT_PATH}.XXXXXX")"
trap 'rm -f "$tmp_file"' EXIT

PGHOST="$PGHOST" PGOPTIONS='-c default_transaction_read_only=on' \
  psql -X -A -t -q -v ON_ERROR_STOP=1 -d "$SRC_DB" >"$tmp_file" <<'SQL'
SELECT jsonb_pretty(
  jsonb_build_object(
    'schema_migrations', COALESCE(
      (SELECT jsonb_agg(version ORDER BY version ASC) FROM qm_core.schema_migrations),
      '[]'::jsonb
    ),
    'counts', jsonb_build_object(
      'tasks', (SELECT count(*) FROM qm_core.tasks),
      'task_notes', (SELECT count(*) FROM qm_core.task_notes),
      'execution_plans', (SELECT count(*) FROM qm_core.execution_plans),
      'delegations', (SELECT count(*) FROM qm_core.delegations),
      'review_loops', (SELECT count(*) FROM qm_core.review_loops),
      'resource_leases', (SELECT count(*) FROM qm_core.resource_leases),
      'memories', (SELECT count(*) FROM qm_core.memories)
    ),
    'recent_tasks', COALESCE(
      (
        SELECT jsonb_agg(
          jsonb_build_object(
            'id', t.id,
            'status', t.status,
            'title', t.title
          )
          ORDER BY t.created_at DESC, t.id DESC
        )
        FROM (
          SELECT id, status, title, created_at
          FROM qm_core.tasks
          ORDER BY created_at DESC, id DESC
          LIMIT 10
        ) t
      ),
      '[]'::jsonb
    )
  )
);
SQL

mv "$tmp_file" "$OUT_PATH"
echo "Wrote ${OUT_PATH}"
