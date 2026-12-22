-- Clean-slate Rust v1 Quartermaster schema (`qm`).
-- Core relational design:
--   - First-class `tasks.repo` column and flat opaque IDs (`t-<6 base36>`,
--     while accepting imported historical IDs verbatim).
--   - Parent/child hierarchy lives solely on `tasks.parent_id` (no duplicated
--     `parent-child` edges in `task_dependencies`).
--   - Fenced task claims (`claimed_by`, `claim_fencing`, `claimed_at`,
--     `claim_expires_at`) decoupled from lifecycle status.
--   - Unified task holds (`hold_reason`, `hold_by`, `hold_until`, `held_at`)
--     replacing `paused`, `task_holds`, `defer_until`, and `pinned`.
--   - Structural close proof: closing requires `close_verdict_id` referencing
--     `qm.close_verdicts(id)` rather than a counter or role trigger.
--   - Pure relational `qm.leases` (no JSON blob duplication).
--   - Single canonical append-only `qm.events` audit & reactive stream with
--     one `NOTIFY qm_events` trigger (no separate `journal_entries` or
--     per-noun `*_events` tables).

CREATE SCHEMA IF NOT EXISTS qm;

CREATE TABLE IF NOT EXISTS qm.schema_migrations (
    version          INTEGER PRIMARY KEY CHECK (version > 0),
    name             TEXT NOT NULL CHECK (name <> ''),
    checksum_sha256  TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'),
    applied_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Verification / attestation / operator close proof referenced by closed tasks.
CREATE TABLE IF NOT EXISTS qm.close_verdicts (
    id           TEXT PRIMARY KEY CHECK (id ~ '^vrd-[0-9a-f]{12}$'),
    task_id      TEXT NOT NULL CHECK (task_id <> '' AND length(task_id) <= 128),
    kind         TEXT NOT NULL CHECK (kind IN ('verified','attested','operator','legacy_import')),
    actor        TEXT NOT NULL DEFAULT '',
    reason       TEXT NOT NULL DEFAULT '',
    evidence     JSONB NOT NULL DEFAULT '{}'::jsonb,
    verified_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_qm_close_verdicts_task
    ON qm.close_verdicts (task_id, verified_at DESC);

CREATE TABLE IF NOT EXISTS qm.tasks (
    id                   TEXT PRIMARY KEY CHECK (id <> '' AND length(id) <= 128),
    title                TEXT NOT NULL CHECK (title <> ''),
    description          TEXT NOT NULL DEFAULT '',
    design               TEXT NOT NULL DEFAULT '',
    acceptance_criteria  TEXT NOT NULL DEFAULT '',
    status               TEXT NOT NULL DEFAULT 'open'
                         CHECK (status IN ('open','in_progress','blocked','needs_me','closed')),
    priority             INTEGER NOT NULL DEFAULT 2 CHECK (priority BETWEEN 0 AND 4),
    issue_type           TEXT NOT NULL DEFAULT 'task' CHECK (issue_type <> ''),
    task_kind            TEXT NOT NULL DEFAULT 'task'
                         CHECK (task_kind IN ('task','internal_review_helper','internal_council_helper')),
    repo                 TEXT CHECK (repo IS NULL OR repo <> ''),
    parent_id            TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    incarnation          INTEGER NOT NULL DEFAULT 1 CHECK (incarnation >= 1),

    -- Fenced ownership claim (decoupled from lifecycle status).
    claimed_by           TEXT NOT NULL DEFAULT '',
    claim_fencing        BIGINT NOT NULL DEFAULT 0 CHECK (claim_fencing >= 0),
    claimed_at           TIMESTAMPTZ,
    claim_expires_at     TIMESTAMPTZ,

    -- Unified scheduling hold (replaces paused, task_holds, defer_until, pinned).
    hold_reason          TEXT NOT NULL DEFAULT '',
    hold_by              TEXT NOT NULL DEFAULT '',
    hold_until           TIMESTAMPTZ,
    held_at              TIMESTAMPTZ,

    -- Structural close proof.
    close_verdict_id     TEXT REFERENCES qm.close_verdicts(id),
    close_reason         TEXT NOT NULL DEFAULT '',
    closed_at            TIMESTAMPTZ,

    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),

    CHECK (parent_id IS NULL OR parent_id <> id),
    CHECK ((claimed_by = '') = (claimed_at IS NULL)),
    CHECK (claimed_by <> '' OR claim_expires_at IS NULL),
    CHECK (held_at IS NOT NULL OR (hold_reason = '' AND hold_by = '' AND hold_until IS NULL)),
    CHECK (status <> 'closed' OR (closed_at IS NOT NULL AND close_verdict_id IS NOT NULL)),
    CHECK (status = 'closed' OR (closed_at IS NULL AND close_verdict_id IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_qm_tasks_status_prio
    ON qm.tasks (status, priority, created_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_qm_tasks_repo
    ON qm.tasks (repo) WHERE repo IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_qm_tasks_parent
    ON qm.tasks (parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_qm_tasks_closed_at
    ON qm.tasks (closed_at DESC) WHERE status = 'closed';
CREATE INDEX IF NOT EXISTS idx_qm_tasks_held
    ON qm.tasks (held_at) WHERE held_at IS NOT NULL;

-- Append-only per-task notes with contiguous sequence numbers.
-- Empty bodies are permitted on imported legacy line-split notes; new writes
-- reject blank bodies in the store layer.
CREATE TABLE IF NOT EXISTS qm.task_notes (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id     TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    seq         INTEGER NOT NULL CHECK (seq >= 1),
    actor       TEXT NOT NULL DEFAULT '',
    body        TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (task_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_qm_task_notes_task_seq
    ON qm.task_notes (task_id, seq);

CREATE TABLE IF NOT EXISTS qm.task_labels (
    task_id     TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    label       TEXT NOT NULL CHECK (label <> ''),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, label)
);

CREATE INDEX IF NOT EXISTS idx_qm_task_labels_label
    ON qm.task_labels (label, task_id);

-- Local and external task dependency edges (blocks, related, discovered-from).
CREATE TABLE IF NOT EXISTS qm.task_dependencies (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id             TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    depends_on_task_id  TEXT REFERENCES qm.tasks(id) ON DELETE CASCADE,
    depends_on_external TEXT,
    dep_type            TEXT NOT NULL DEFAULT 'blocks'
                        CHECK (dep_type IN ('blocks','related','discovered-from')),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((depends_on_task_id IS NOT NULL) <> (depends_on_external IS NOT NULL)),
    CHECK (depends_on_external IS NULL OR depends_on_external <> ''),
    CHECK (depends_on_task_id IS NULL OR task_id <> depends_on_task_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_task_deps_local_uniq
    ON qm.task_dependencies (task_id, depends_on_task_id, dep_type)
    WHERE depends_on_task_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_task_deps_external_uniq
    ON qm.task_dependencies (task_id, depends_on_external, dep_type)
    WHERE depends_on_external IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_qm_task_deps_depends_on
    ON qm.task_dependencies (depends_on_task_id, dep_type)
    WHERE depends_on_task_id IS NOT NULL;

-- Pure relational step-scoped resource leases with monotonic fencing tokens.
CREATE TABLE IF NOT EXISTS qm.leases (
    resource        TEXT PRIMARY KEY CHECK (resource ~ '^[a-z][a-z0-9_.:/-]{0,95}$'),
    lease_id        TEXT NOT NULL CHECK (lease_id ~ '^lse-[0-9a-f]{12}$'),
    holder_task_id  TEXT NOT NULL CHECK (holder_task_id <> '' AND length(holder_task_id) <= 128),
    fencing         BIGINT NOT NULL CHECK (fencing >= 1),
    state           TEXT NOT NULL CHECK (state IN ('held','released','expired')),
    purpose         TEXT NOT NULL DEFAULT '' CHECK (length(purpose) <= 200),
    ttl_seconds     BIGINT NOT NULL CHECK (ttl_seconds BETWEEN 60 AND 86400),
    acquired_at     TIMESTAMPTZ NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    renewed_at      TIMESTAMPTZ,
    ended_at        TIMESTAMPTZ,
    end_reason      TEXT NOT NULL DEFAULT '',
    actor           TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((state = 'held') = (ended_at IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_qm_leases_lease_id
    ON qm.leases (lease_id);
CREATE INDEX IF NOT EXISTS idx_qm_leases_active
    ON qm.leases (expires_at) WHERE state = 'held';

-- Operational idempotency keys bound to versioned canonical request digests.
CREATE TABLE IF NOT EXISTS qm.idempotency_keys (
    family          TEXT NOT NULL CHECK (family <> ''),
    client_key      TEXT NOT NULL CHECK (client_key <> ''),
    schema_v        INTEGER NOT NULL DEFAULT 1 CHECK (schema_v >= 1),
    request_digest  TEXT NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    object_id       TEXT NOT NULL DEFAULT '',
    result_json     JSONB NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (family, client_key)
);

-- Single canonical append-only audit & reactive event log.
CREATE TABLE IF NOT EXISTS qm.events (
    seq          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    event_id     TEXT NOT NULL UNIQUE CHECK (event_id ~ '^evt-[0-9a-f]{12}$'),
    schema_v     INTEGER NOT NULL DEFAULT 1 CHECK (schema_v >= 1),
    kind         TEXT NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$'),
    entity_type  TEXT NOT NULL CHECK (entity_type <> ''),
    entity_id    TEXT NOT NULL CHECK (entity_id <> ''),
    actor        TEXT NOT NULL DEFAULT '',
    payload      JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_qm_events_entity_seq
    ON qm.events (entity_type, entity_id, seq);
CREATE INDEX IF NOT EXISTS idx_qm_events_kind_seq
    ON qm.events (kind, seq);

CREATE OR REPLACE FUNCTION qm.notify_event_insert() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    PERFORM pg_catalog.pg_notify(
        'qm_events',
        NEW.seq::text || ':' || pg_catalog.left(NEW.kind, 64) || ':' || pg_catalog.left(NEW.entity_id, 128)
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_qm_events_notify ON qm.events;
CREATE TRIGGER trg_qm_events_notify
    AFTER INSERT ON qm.events
    FOR EACH ROW EXECUTE FUNCTION qm.notify_event_insert();

-- Operator decision ledger.
CREATE TABLE IF NOT EXISTS qm.decisions (
    id                    TEXT PRIMARY KEY CHECK (id ~ '^dec-[0-9a-f]{12}$'),
    kind                  TEXT NOT NULL
                          CHECK (kind IN ('prompt','plan','critical','decide','proposal','run','question','merge','result')),
    task_id               TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    subject               TEXT NOT NULL DEFAULT '' CHECK (length(subject) <= 512),
    class                 INTEGER NOT NULL DEFAULT -1 CHECK (class BETWEEN -1 AND 9),
    state                 TEXT NOT NULL DEFAULT 'open'
                          CHECK (state IN ('open','answered','withdrawn','expired')),
    question              TEXT NOT NULL DEFAULT '' CHECK (length(question) <= 2000),
    answer                TEXT NOT NULL DEFAULT '' CHECK (length(answer) <= 2000),
    answered_by           TEXT NOT NULL DEFAULT '' CHECK (length(answered_by) <= 128),
    via                   TEXT NOT NULL DEFAULT '' CHECK (length(via) <= 256),
    opened_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at           TIMESTAMPTZ,
    deadline_fired_at     TIMESTAMPTZ,
    deadline_outcome      TEXT NOT NULL DEFAULT '' CHECK (length(deadline_outcome) <= 500),
    deadline_canceled_at  TIMESTAMPTZ,
    deadline_canceled_by  TEXT NOT NULL DEFAULT '' CHECK (length(deadline_canceled_by) <= 128),
    CHECK ((state = 'open') = (resolved_at IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_qm_decisions_open
    ON qm.decisions (opened_at) WHERE state = 'open';
CREATE INDEX IF NOT EXISTS idx_qm_decisions_task
    ON qm.decisions (task_id) WHERE task_id IS NOT NULL;

-- Review loops and per-round verdict history.
CREATE TABLE IF NOT EXISTS qm.review_loops (
    task_id                TEXT PRIMARY KEY REFERENCES qm.tasks(id) ON DELETE CASCADE,
    reviewer_task_id       TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    reviewer_role          TEXT NOT NULL DEFAULT '',
    reviewer_spawned       BOOLEAN NOT NULL DEFAULT FALSE,
    spawned_reviewers      TEXT[] NOT NULL DEFAULT '{}',
    pending_resolve_tasks  TEXT[] NOT NULL DEFAULT '{}',
    max_rounds             INTEGER NOT NULL DEFAULT 0 CHECK (max_rounds >= 0),
    state                  TEXT NOT NULL
                           CHECK (state IN ('','pending','can_merge','changes_requested','escalated')),
    current_round          INTEGER NOT NULL DEFAULT 0 CHECK (current_round >= 0),
    last_head_sha          TEXT NOT NULL DEFAULT '',
    passed_head_sha        TEXT NOT NULL DEFAULT '',
    notified_head_sha      TEXT NOT NULL DEFAULT '',
    skipped_head_sha       TEXT NOT NULL DEFAULT '',
    skipped_gate           TEXT NOT NULL DEFAULT '',
    escalated_at           TIMESTAMPTZ,
    escalated_why          TEXT NOT NULL DEFAULT '',
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm.review_rounds (
    id                      BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id                 TEXT NOT NULL REFERENCES qm.review_loops(task_id) ON DELETE CASCADE,
    round                   INTEGER NOT NULL CHECK (round >= 1),
    head_sha                TEXT NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40}$'),
    pr_url                  TEXT NOT NULL DEFAULT '',
    reviewer_task_id        TEXT NOT NULL DEFAULT '',
    reviewer_role           TEXT NOT NULL DEFAULT '',
    matched_security_paths  TEXT[] NOT NULL DEFAULT '{}',
    requested_at            TIMESTAMPTZ NOT NULL,
    requested_by            TEXT NOT NULL DEFAULT '',
    verdict                 TEXT NOT NULL DEFAULT '' CHECK (verdict IN ('','can_merge','cannot_merge')),
    summary                 TEXT NOT NULL DEFAULT '',
    findings_json           JSONB NOT NULL DEFAULT '[]'::jsonb,
    later_items             TEXT[] NOT NULL DEFAULT '{}',
    verdict_at              TIMESTAMPTZ,
    verdict_by              TEXT NOT NULL DEFAULT '',
    routed_at               TIMESTAMPTZ,
    route_result            TEXT NOT NULL DEFAULT '',
    UNIQUE (task_id, round),
    UNIQUE (task_id, head_sha)
);

-- Recurring schedule run watermarks.
CREATE TABLE IF NOT EXISTS qm.schedule_runs (
    name          TEXT PRIMARY KEY,
    last_eval_at  TIMESTAMPTZ,
    last_outcome  TEXT NOT NULL DEFAULT '',
    last_task_id  TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    state_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Ready tasks view: open, not held (or timed hold expired), and not blocked
-- by any non-closed local `blocks` dependency.
CREATE OR REPLACE VIEW qm.ready_tasks AS
SELECT t.*
FROM qm.tasks t
WHERE t.status = 'open'
  AND (t.held_at IS NULL OR (t.hold_until IS NOT NULL AND t.hold_until <= now()))
  AND NOT EXISTS (
      SELECT 1
      FROM qm.task_dependencies d
      JOIN qm.tasks blocker ON blocker.id = d.depends_on_task_id
      WHERE d.task_id = t.id
        AND d.dep_type = 'blocks'
        AND blocker.status <> 'closed'
  );
