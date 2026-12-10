-- Core task graph, store identity, migration ledger, and memories in qm_core.
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by qm_owner.

CREATE TABLE IF NOT EXISTS qm_core.store_identity (
    id                 SMALLINT PRIMARY KEY CHECK (id = 1),
    installation_id    TEXT NOT NULL CHECK (installation_id <> ''),
    history_lineage    TEXT NOT NULL CHECK (history_lineage <> ''),
    schema_epoch       BIGINT NOT NULL DEFAULT 1 CHECK (schema_epoch >= 1),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.schema_migrations (
    version            INTEGER PRIMARY KEY CHECK (version > 0),
    name               TEXT NOT NULL CHECK (name <> ''),
    checksum_sha256    TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'),
    applied_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.store_import_runs (
    id                       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_beads_fingerprint TEXT NOT NULL DEFAULT '',
    source_state_fingerprint TEXT NOT NULL DEFAULT '',
    table_counts_json        JSONB NOT NULL DEFAULT '{}'::jsonb,
    parity_hashes_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    schema_epoch             BIGINT NOT NULL DEFAULT 1 CHECK (schema_epoch >= 1),
    verified                 BOOLEAN NOT NULL DEFAULT FALSE,
    started_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at             TIMESTAMPTZ
);

-- Task IDs intentionally accept arbitrary normalized <prefix>-<short-id>,
-- dotted <parent>.<N>, cross-repo children whose prefix differs from
-- parent_id, and imported legacy IDs verbatim (no single-prefix CHECK).
CREATE TABLE IF NOT EXISTS qm_core.tasks (
    id                      TEXT PRIMARY KEY CHECK (id <> '' AND length(id) <= 128),
    title                   TEXT NOT NULL,
    description             TEXT NOT NULL DEFAULT '',
    design                  TEXT NOT NULL DEFAULT '',
    acceptance_criteria     TEXT NOT NULL DEFAULT '',
    status                  TEXT NOT NULL DEFAULT 'open'
                            CHECK (status IN ('open','in_progress','blocked','needs_me','paused','closed')),
    priority                INTEGER NOT NULL DEFAULT 2 CHECK (priority BETWEEN 0 AND 4),
    issue_type              TEXT NOT NULL DEFAULT 'task',
    bead_kind               TEXT NOT NULL DEFAULT 'task'
                            CHECK (bead_kind IN ('task','internal_review_helper','internal_council_helper')),
    assignee                TEXT NOT NULL DEFAULT '',
    parent_id               TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    incarnation             INTEGER NOT NULL DEFAULT 1 CHECK (incarnation >= 1),
    wait_gen                BIGINT NOT NULL DEFAULT 0,
    criteria_rev            INTEGER NOT NULL DEFAULT 0,
    criteria_digest         TEXT NOT NULL DEFAULT '',
    deliverable_digest      TEXT NOT NULL DEFAULT '',
    evidence_bundle_digest  TEXT NOT NULL DEFAULT '',
    verifier_context_digest TEXT NOT NULL DEFAULT '',
    defer_until             TIMESTAMPTZ,
    pinned                  BOOLEAN NOT NULL DEFAULT FALSE,
    ephemeral               BOOLEAN NOT NULL DEFAULT FALSE,
    is_template             BOOLEAN NOT NULL DEFAULT FALSE,
    close_admissions        INTEGER NOT NULL DEFAULT 0 CHECK (close_admissions >= 0),
    exempt_admissions       INTEGER NOT NULL DEFAULT 0 CHECK (exempt_admissions = 0),
    last_close_eval_state   TEXT NOT NULL DEFAULT '',
    close_reason            TEXT NOT NULL DEFAULT '',
    closed_at               TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (parent_id IS NULL OR parent_id <> id),
    -- Storage-level close invariant: closed rows must carry close admission + timestamp;
    -- non-closed rows never carry a stale closed_at timestamp.
    CHECK (status <> 'closed' OR (close_admissions > 0 AND closed_at IS NOT NULL)),
    CHECK (status = 'closed' OR closed_at IS NULL)
);

CREATE INDEX IF NOT EXISTS idx_tasks_status_prio
    ON qm_core.tasks (status, priority, created_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_tasks_parent
    ON qm_core.tasks (parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_tasks_closed_at
    ON qm_core.tasks (closed_at DESC) WHERE status = 'closed';

-- Normalized append-only task notes with per-task sequence ordering.
CREATE TABLE IF NOT EXISTS qm_core.task_notes (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id     TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    seq         INTEGER NOT NULL CHECK (seq >= 1),
    actor       TEXT NOT NULL DEFAULT '',
    body        TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (task_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_task_notes_task_seq
    ON qm_core.task_notes (task_id, seq);

CREATE TABLE IF NOT EXISTS qm_core.task_labels (
    task_id     TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    label       TEXT NOT NULL CHECK (label <> ''),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, label)
);

CREATE INDEX IF NOT EXISTS idx_task_labels_label
    ON qm_core.task_labels (label, task_id);

-- Preserves both local-task and external dependency targets.
CREATE TABLE IF NOT EXISTS qm_core.task_dependencies (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id             TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    depends_on_task_id  TEXT REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    depends_on_external TEXT,
    dep_type            TEXT NOT NULL DEFAULT 'blocks'
                        CHECK (dep_type IN ('blocks','parent-child','related','discovered-from')),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((depends_on_task_id IS NOT NULL) <> (depends_on_external IS NOT NULL)),
    CHECK (depends_on_external IS NULL OR depends_on_external <> ''),
    CHECK (depends_on_task_id IS NULL OR task_id <> depends_on_task_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_task_deps_local_uniq
    ON qm_core.task_dependencies (task_id, depends_on_task_id, dep_type)
    WHERE depends_on_task_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_task_deps_external_uniq
    ON qm_core.task_dependencies (task_id, depends_on_external, dep_type)
    WHERE depends_on_external IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_task_deps_depends_on
    ON qm_core.task_dependencies (depends_on_task_id, dep_type)
    WHERE depends_on_task_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS qm_core.memories (
    key         TEXT PRIMARY KEY CHECK (key <> ''),
    value       TEXT NOT NULL,
    updated_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Ready tasks view: open, non-ephemeral, non-template, unpinned, past defer_until,
-- and not blocked by any non-closed local dependency.
CREATE OR REPLACE VIEW qm_core.ready_tasks AS
SELECT t.*
FROM qm_core.tasks t
WHERE t.status = 'open'
  AND NOT t.ephemeral
  AND NOT t.is_template
  AND NOT t.pinned
  AND (t.defer_until IS NULL OR t.defer_until <= now())
  AND NOT EXISTS (
      SELECT 1
      FROM qm_core.task_dependencies d
      JOIN qm_core.tasks blocker ON blocker.id = d.depends_on_task_id
      WHERE d.task_id = t.id
        AND d.dep_type = 'blocks'
        AND blocker.status <> 'closed'
  );
