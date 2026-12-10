-- Operational Quartermaster tables and LISTEN/NOTIFY wakeup triggers in qm_core.
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by qm_owner.

-- Sequenced protocol event log and stream metadata.
CREATE TABLE IF NOT EXISTS qm_core.events (
    seq         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    event_id    TEXT NOT NULL DEFAULT '',
    lineage     TEXT NOT NULL,
    epoch       TEXT NOT NULL,
    kind        TEXT NOT NULL,
    audience    TEXT NOT NULL DEFAULT '',
    audiences   TEXT[] NOT NULL DEFAULT '{}',
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    run_id      TEXT NOT NULL DEFAULT '',
    actor       TEXT NOT NULL DEFAULT '',
    payload     JSONB NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_events_task_seq
    ON qm_core.events (task_id, seq) WHERE task_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_events_kind_seq
    ON qm_core.events (kind, seq);
CREATE INDEX IF NOT EXISTS idx_events_audiences
    ON qm_core.events USING GIN (audiences);

CREATE TABLE IF NOT EXISTS qm_core.event_log_meta (
    id                SMALLINT PRIMARY KEY CHECK (id = 1),
    lineage           TEXT NOT NULL DEFAULT '',
    epoch             TEXT NOT NULL DEFAULT '',
    floor_seq         BIGINT NOT NULL DEFAULT 1 CHECK (floor_seq >= 1),
    notify_count      BIGINT NOT NULL DEFAULT 0 CHECK (notify_count >= 0),
    notify_synced_seq BIGINT NOT NULL DEFAULT 0 CHECK (notify_synced_seq >= 0),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Delegations and append-only delegation events.
CREATE TABLE IF NOT EXISTS qm_core.delegations (
    id          TEXT PRIMARY KEY,
    client_key  TEXT,
    goal        TEXT NOT NULL,
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    created_by  TEXT NOT NULL,
    state       TEXT NOT NULL
                CHECK (state IN ('queued','running','parked','done','blocked','needs_tj')),
    terminal    BOOLEAN NOT NULL DEFAULT FALSE,
    canceled    BOOLEAN NOT NULL DEFAULT FALSE,
    notified    BOOLEAN NOT NULL DEFAULT FALSE,
    summary     TEXT NOT NULL DEFAULT '',
    beads       TEXT[] NOT NULL DEFAULT '{}',
    error_text  TEXT NOT NULL DEFAULT '',
    result_json JSONB,
    deadline    TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_delegations_client_key
    ON qm_core.delegations (client_key)
    WHERE client_key IS NOT NULL AND client_key <> '';
CREATE INDEX IF NOT EXISTS idx_delegations_state
    ON qm_core.delegations (state, updated_at DESC);

CREATE TABLE IF NOT EXISTS qm_core.delegation_events (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    delegation_id TEXT NOT NULL REFERENCES qm_core.delegations(id) ON DELETE CASCADE,
    at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    state         TEXT NOT NULL DEFAULT '',
    canceled      BOOLEAN NOT NULL DEFAULT FALSE,
    notified      BOOLEAN NOT NULL DEFAULT FALSE,
    amended       BOOLEAN NOT NULL DEFAULT FALSE,
    summary       TEXT NOT NULL DEFAULT '',
    beads         TEXT[] NOT NULL DEFAULT '{}',
    error_text    TEXT NOT NULL DEFAULT '',
    by_actor      TEXT NOT NULL DEFAULT '',
    result_json   JSONB
);

CREATE INDEX IF NOT EXISTS idx_delegation_events_dlg
    ON qm_core.delegation_events (delegation_id, id);

-- Async coordinator jobs, events, answer claims, and task holds.
CREATE TABLE IF NOT EXISTS qm_core.jobs (
    id           TEXT PRIMARY KEY,
    client_key   TEXT NOT NULL UNIQUE,
    verb         TEXT NOT NULL CHECK (verb IN ('MERGE','DISPATCH','CLOSE','HOLD','RESUME','STATUS','STOP','ANSWER')),
    target       TEXT NOT NULL DEFAULT '',
    task_id      TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    request_json JSONB NOT NULL,
    state        TEXT NOT NULL CHECK (state IN ('queued','running','parked','done','blocked','needs_tj')),
    terminal     BOOLEAN NOT NULL DEFAULT FALSE,
    canceled     BOOLEAN NOT NULL DEFAULT FALSE,
    attempts     INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    result_json  JSONB,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at  TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_jobs_state
    ON qm_core.jobs (state, updated_at DESC);

CREATE TABLE IF NOT EXISTS qm_core.job_events (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job_id     TEXT NOT NULL REFERENCES qm_core.jobs(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL,
    payload    JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_job_events_job
    ON qm_core.job_events (job_id, id);

CREATE TABLE IF NOT EXISTS qm_core.job_answer_claims (
    claim_digest TEXT PRIMARY KEY,
    kind         TEXT NOT NULL DEFAULT '',
    hash         TEXT NOT NULL DEFAULT '',
    job_id       TEXT NOT NULL REFERENCES qm_core.jobs(id),
    task_id      TEXT NOT NULL REFERENCES qm_core.tasks(id),
    claimed_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.task_holds (
    task_id    TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    job_id     TEXT REFERENCES qm_core.jobs(id) ON DELETE SET NULL,
    reason     TEXT NOT NULL DEFAULT '',
    by_actor   TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Operational idempotency keys for RunStore (distinct from qm_auth.idempotency_keys
-- so qm_app never needs privileges on qm_auth).
CREATE TABLE IF NOT EXISTS qm_core.idempotency_keys (
    family         TEXT NOT NULL CHECK (family <> ''),
    client_key     TEXT NOT NULL CHECK (client_key <> ''),
    version        INTEGER NOT NULL DEFAULT 1,
    request_digest TEXT NOT NULL,
    object_id      TEXT NOT NULL DEFAULT '',
    state          TEXT NOT NULL CHECK (state IN ('pending','done')),
    result_json    JSONB,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    done_at        TIMESTAMPTZ,
    PRIMARY KEY (family, client_key)
);

-- Transactional worker outbox and delivery ledger.
CREATE TABLE IF NOT EXISTS qm_core.outbox_messages (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    host         TEXT NOT NULL DEFAULT 'local',
    agent_name   TEXT NOT NULL,
    kind         TEXT NOT NULL CHECK (kind IN ('brief','autonomy')),
    body         TEXT NOT NULL,
    delivered_at TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_outbox_messages_pending
    ON qm_core.outbox_messages (host, agent_name, kind)
    WHERE delivered_at IS NULL;

CREATE TABLE IF NOT EXISTS qm_core.outbox_channel_cursors (
    channel    TEXT PRIMARY KEY,
    cursor     TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.outbox_ledger_entries (
    channel              TEXT NOT NULL,
    item_id              TEXT NOT NULL,
    last_reported_status TEXT NOT NULL,
    first_reported_at    TIMESTAMPTZ NOT NULL,
    last_reported_at     TIMESTAMPTZ NOT NULL,
    day_count            INTEGER NOT NULL CHECK (day_count >= 1),
    content_hash         TEXT NOT NULL,
    PRIMARY KEY (channel, item_id)
) WITH (fillfactor = 80);

-- Review loops and per-round verdict ledger (native head-SHA deduplication).
CREATE TABLE IF NOT EXISTS qm_core.review_loops (
    task_id               TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    reviewer_task_id      TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    reviewer_role         TEXT NOT NULL DEFAULT '',
    reviewer_spawned      BOOLEAN NOT NULL DEFAULT FALSE,
    spawned_reviewers     TEXT[] NOT NULL DEFAULT '{}',
    pending_resolve_tasks TEXT[] NOT NULL DEFAULT '{}',
    max_rounds            INTEGER NOT NULL DEFAULT 0 CHECK (max_rounds >= 0),
    state                 TEXT NOT NULL CHECK (state IN ('pending','can_merge','changes_requested','escalated')),
    current_round         INTEGER NOT NULL DEFAULT 0 CHECK (current_round >= 0),
    last_head_sha         TEXT NOT NULL DEFAULT '',
    passed_head_sha       TEXT NOT NULL DEFAULT '',
    notified_head_sha     TEXT NOT NULL DEFAULT '',
    skipped_head_sha      TEXT NOT NULL DEFAULT '',
    skipped_gate          TEXT NOT NULL DEFAULT '',
    escalated_at          TIMESTAMPTZ,
    escalated_why         TEXT NOT NULL DEFAULT '',
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.review_rounds (
    id                     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id                TEXT NOT NULL REFERENCES qm_core.review_loops(task_id) ON DELETE CASCADE,
    round                  INTEGER NOT NULL CHECK (round >= 1),
    head_sha               TEXT NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40}$'),
    pr_url                 TEXT NOT NULL DEFAULT '',
    reviewer_task_id       TEXT NOT NULL DEFAULT '',
    reviewer_role          TEXT NOT NULL DEFAULT '',
    matched_security_paths TEXT[] NOT NULL DEFAULT '{}',
    requested_at           TIMESTAMPTZ NOT NULL,
    requested_by           TEXT NOT NULL DEFAULT '',
    verdict                TEXT NOT NULL DEFAULT '' CHECK (verdict IN ('','can_merge','cannot_merge')),
    summary                TEXT NOT NULL DEFAULT '',
    findings_json          JSONB NOT NULL DEFAULT '[]'::jsonb,
    later_items            TEXT[] NOT NULL DEFAULT '{}',
    verdict_at             TIMESTAMPTZ,
    verdict_by             TEXT NOT NULL DEFAULT '',
    routed_at              TIMESTAMPTZ,
    route_result           TEXT NOT NULL DEFAULT '',
    UNIQUE (task_id, round),
    UNIQUE (task_id, head_sha)
);

-- Staleness verify marks and repo head cache.
CREATE TABLE IF NOT EXISTS qm_core.verify_marks (
    task_id           TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    task_updated_at   TIMESTAMPTZ NOT NULL,
    linear_updated    TEXT NOT NULL DEFAULT '',
    prs_fingerprint   TEXT NOT NULL DEFAULT '',
    main_head_sha     TEXT NOT NULL DEFAULT '',
    description_snap  TEXT NOT NULL DEFAULT '',
    inputs_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    evidence_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    line              TEXT NOT NULL DEFAULT '',
    acted             TEXT NOT NULL DEFAULT '',
    rejected          TEXT[] NOT NULL DEFAULT '{}',
    rejected_count    INTEGER NOT NULL DEFAULT 0 CHECK (rejected_count >= 0),
    full_at           TIMESTAMPTZ NOT NULL,
    checked_at        TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS qm_core.verify_repos (
    repo_slug         TEXT PRIMARY KEY,
    head_sha          TEXT NOT NULL,
    searched_at       TIMESTAMPTZ NOT NULL
);

-- Closed-loop distillation queue and scan watermark.
CREATE TABLE IF NOT EXISTS qm_core.distill_proposals (
    id                TEXT PRIMARY KEY,
    kind              TEXT NOT NULL CHECK (kind IN ('memory','harness_bead','verifier_allow','operator_pref')),
    status            TEXT NOT NULL CHECK (status IN ('pending','approved','applied','dismissed')),
    class             INTEGER NOT NULL CHECK (class BETWEEN 0 AND 9),
    signal            TEXT NOT NULL,
    normalized_key    TEXT NOT NULL,
    summary           TEXT NOT NULL,
    occurrences       INTEGER NOT NULL DEFAULT 1 CHECK (occurrences >= 1),
    first_seen        TIMESTAMPTZ NOT NULL,
    last_seen         TIMESTAMPTZ NOT NULL,
    source_tasks      TEXT[] NOT NULL DEFAULT '{}',
    evidence          TEXT[] NOT NULL DEFAULT '{}',
    seen_fingerprints TEXT[] NOT NULL DEFAULT '{}',
    action_json       JSONB NOT NULL,
    approved_at       TIMESTAMPTZ,
    approved_by       TEXT NOT NULL DEFAULT '',
    approved_via      TEXT NOT NULL DEFAULT '',
    applied_at        TIMESTAMPTZ,
    applied_result    TEXT NOT NULL DEFAULT '',
    dismissed_at      TIMESTAMPTZ,
    dismissed_by      TEXT NOT NULL DEFAULT '',
    dismissed_via     TEXT NOT NULL DEFAULT '',
    dismiss_reason    TEXT NOT NULL DEFAULT '',
    UNIQUE (kind, normalized_key)
);

CREATE TABLE IF NOT EXISTS qm_core.distill_scan_state (
    id           SMALLINT PRIMARY KEY CHECK (id = 1),
    last_scan_at TIMESTAMPTZ
);

-- Pre-scrubbed friction reports.
CREATE TABLE IF NOT EXISTS qm_core.friction_reports (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    category    TEXT NOT NULL CHECK (category IN ('env','tooling','harness','docs','ci','other')),
    summary     TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT '',
    tool        TEXT NOT NULL DEFAULT '',
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    role        TEXT NOT NULL DEFAULT '',
    source      TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_friction_at
    ON qm_core.friction_reports (at DESC);
CREATE INDEX IF NOT EXISTS idx_friction_fingerprint
    ON qm_core.friction_reports (fingerprint, at DESC);

-- Inbox items and desk event/cursor/escalation tables.
CREATE TABLE IF NOT EXISTS qm_core.inbox_items (
    id          TEXT PRIMARY KEY,
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    kind        TEXT NOT NULL,
    summary     TEXT NOT NULL DEFAULT '',
    clears_json JSONB,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    archived_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_inbox_items_active
    ON qm_core.inbox_items (created_at) WHERE archived_at IS NULL;

CREATE TABLE IF NOT EXISTS qm_core.desk_events (
    id            TEXT PRIMARY KEY,
    kind          TEXT NOT NULL,
    task_id       TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    delegation_id TEXT NOT NULL DEFAULT '',
    payload_json  JSONB NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    archived_at   TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_desk_events_active
    ON qm_core.desk_events (created_at) WHERE archived_at IS NULL;

CREATE TABLE IF NOT EXISTS qm_core.desk_escalations (
    id          SMALLINT PRIMARY KEY CHECK (id = 1),
    version     INTEGER NOT NULL DEFAULT 1,
    seen_json   JSONB NOT NULL DEFAULT '{}'::jsonb,
    routed_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.desk_cursors (
    id             SMALLINT PRIMARY KEY CHECK (id = 1),
    version        INTEGER NOT NULL DEFAULT 1,
    last_unix_nano BIGINT NOT NULL DEFAULT 0,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Ticker metadata and per-task snapshots (fillfactor=80 for HOT updates).
CREATE TABLE IF NOT EXISTS qm_core.ticker_meta (
    id             SMALLINT PRIMARY KEY CHECK (id = 1),
    last_tick      TIMESTAMPTZ,
    intervals_json JSONB,
    state_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
) WITH (fillfactor = 80);

CREATE TABLE IF NOT EXISTS qm_core.ticker_snapshots (
    task_id       TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    snapshot_json JSONB NOT NULL,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
) WITH (fillfactor = 80);

-- Autonomy dial configuration, temporary leases, and circuit breakers.
CREATE TABLE IF NOT EXISTS qm_core.autonomy_config (
    id         SMALLINT PRIMARY KEY CHECK (id = 1),
    level      INTEGER CHECK (level IS NULL OR level BETWEEN 0 AND 9),
    stopped    BOOLEAN NOT NULL DEFAULT FALSE,
    stopped_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.autonomy_leases (
    scope      TEXT PRIMARY KEY CHECK (scope <> ''),
    level      INTEGER NOT NULL CHECK (level BETWEEN 0 AND 9),
    until_at   TIMESTAMPTZ NOT NULL,
    prev_level INTEGER CHECK (prev_level IS NULL OR prev_level BETWEEN 0 AND 9),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.autonomy_breakers (
    scope  TEXT PRIMARY KEY CHECK (scope <> ''),
    at     TIMESTAMPTZ NOT NULL,
    reason TEXT NOT NULL DEFAULT ''
);

-- Append-only audit journal.
CREATE TABLE IF NOT EXISTS qm_core.journal_entries (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind             TEXT NOT NULL,
    task_id          TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    class            INTEGER NOT NULL DEFAULT 0,
    action           TEXT NOT NULL DEFAULT '',
    amount           TEXT NOT NULL DEFAULT '',
    pass             BOOLEAN NOT NULL DEFAULT FALSE,
    text             TEXT NOT NULL DEFAULT '',
    verifier_context TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_journal_entries_at
    ON qm_core.journal_entries (at DESC);
CREATE INDEX IF NOT EXISTS idx_journal_entries_task
    ON qm_core.journal_entries (task_id, at DESC) WHERE task_id IS NOT NULL;

-- Question cards and task milestones.
CREATE TABLE IF NOT EXISTS qm_core.question_cards (
    task_id      TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    version      INTEGER NOT NULL DEFAULT 1,
    hash         TEXT NOT NULL,
    question     TEXT NOT NULL,
    details      TEXT NOT NULL DEFAULT '',
    critical     BOOLEAN NOT NULL DEFAULT FALSE,
    class        INTEGER NOT NULL CHECK (class BETWEEN 0 AND 9),
    class_reason TEXT NOT NULL DEFAULT '',
    card_json    JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.task_milestones (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id       TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    version       INTEGER NOT NULL DEFAULT 1,
    phase         TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'ok',
    summary       TEXT NOT NULL,
    evidence_json JSONB,
    at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_task_milestones_task
    ON qm_core.task_milestones (task_id, id);

-- Worker messages and delivery event logs.
CREATE TABLE IF NOT EXISTS qm_core.worker_messages (
    id           TEXT PRIMARY KEY,
    client_key   TEXT,
    to_task_id   TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    urgency      TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL,
    message_json JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_worker_messages_state
    ON qm_core.worker_messages (state, created_at);

CREATE TABLE IF NOT EXISTS qm_core.worker_message_events (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    message_id TEXT NOT NULL REFERENCES qm_core.worker_messages(id) ON DELETE CASCADE,
    at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    state      TEXT NOT NULL,
    transport  TEXT NOT NULL DEFAULT '',
    reason     TEXT NOT NULL DEFAULT '',
    by_actor   TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_worker_message_events_msg
    ON qm_core.worker_message_events (message_id, id);

-- Sequenced per-(task, name) signals.
CREATE TABLE IF NOT EXISTS qm_core.signals (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    signal_id     TEXT NOT NULL DEFAULT '',
    task_id       TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    name          TEXT NOT NULL CHECK (name <> ''),
    seq           BIGINT NOT NULL CHECK (seq >= 1),
    value         TEXT NOT NULL,
    source        TEXT NOT NULL DEFAULT '',
    by_json       JSONB,
    evidence_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    note          TEXT NOT NULL DEFAULT '',
    expires_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (task_id, name, seq)
);

CREATE INDEX IF NOT EXISTS idx_signals_task_name_seq
    ON qm_core.signals (task_id, name, seq DESC);

-- Resource leases with monotonic fencing token and event history.
CREATE TABLE IF NOT EXISTS qm_core.resource_leases (
    resource       TEXT PRIMARY KEY CHECK (resource <> ''),
    lease_id       TEXT NOT NULL DEFAULT '',
    holder_task_id TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    fencing        BIGINT NOT NULL DEFAULT 0 CHECK (fencing >= 0),
    state          TEXT NOT NULL DEFAULT '',
    expires_at     TIMESTAMPTZ,
    lease_json     JSONB,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.resource_lease_events (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    resource       TEXT NOT NULL REFERENCES qm_core.resource_leases(resource) ON DELETE CASCADE,
    at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    event          TEXT NOT NULL,
    lease_id       TEXT NOT NULL DEFAULT '',
    holder_task_id TEXT NOT NULL DEFAULT '',
    fencing        BIGINT NOT NULL DEFAULT 0 CHECK (fencing >= 0),
    payload_json   JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX IF NOT EXISTS idx_resource_lease_events_res
    ON qm_core.resource_lease_events (resource, id);

-- Watches, timers, schedules, snoozes, and source health.
CREATE TABLE IF NOT EXISTS qm_core.watches (
    id            TEXT PRIMARY KEY,
    task_id       TEXT REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL,
    status        TEXT NOT NULL,
    config_json   JSONB NOT NULL,
    next_check_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_watches_status_next
    ON qm_core.watches (status, next_check_at);

CREATE TABLE IF NOT EXISTS qm_core.timers (
    id          TEXT PRIMARY KEY,
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    due_at      TIMESTAMPTZ NOT NULL,
    status      TEXT NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    fired_at    TIMESTAMPTZ,
    canceled_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_timers_status_due
    ON qm_core.timers (status, due_at);

CREATE TABLE IF NOT EXISTS qm_core.schedule_runs (
    name         TEXT PRIMARY KEY,
    last_eval_at TIMESTAMPTZ,
    last_outcome TEXT NOT NULL DEFAULT '',
    last_task_id TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    state_json   JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.task_snoozes (
    task_id         TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    until_at        TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    task_updated_at TIMESTAMPTZ,
    asked_hash      TEXT NOT NULL DEFAULT '',
    reason          TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_task_snoozes_until
    ON qm_core.task_snoozes (until_at);

CREATE TABLE IF NOT EXISTS qm_core.source_health (
    source               TEXT PRIMARY KEY,
    state                TEXT NOT NULL CHECK (state IN ('healthy','degraded','stale')),
    last_ok_at           TIMESTAMPTZ,
    last_error_at        TIMESTAMPTZ,
    last_error           TEXT NOT NULL DEFAULT '',
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    bookmark_frozen      BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
) WITH (fillfactor = 80);

-- Execution plans, workflows, and councils.
CREATE TABLE IF NOT EXISTS qm_core.execution_plans (
    digest     TEXT PRIMARY KEY,
    task_id    TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    actor      TEXT NOT NULL DEFAULT '',
    source     TEXT NOT NULL DEFAULT '',
    plan_json  JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.execution_plan_events (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    digest       TEXT NOT NULL REFERENCES qm_core.execution_plans(digest) ON DELETE CASCADE,
    at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind         TEXT NOT NULL,
    payload_json JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX IF NOT EXISTS idx_execution_plan_events_digest
    ON qm_core.execution_plan_events (digest, id);

CREATE TABLE IF NOT EXISTS qm_core.workflows (
    id         TEXT PRIMARY KEY,
    task_id    TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    digest     TEXT NOT NULL DEFAULT '',
    spec_json  JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.workflow_events (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    workflow_id  TEXT NOT NULL REFERENCES qm_core.workflows(id) ON DELETE CASCADE,
    at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind         TEXT NOT NULL,
    payload_json JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX IF NOT EXISTS idx_workflow_events_wf
    ON qm_core.workflow_events (workflow_id, id);

CREATE TABLE IF NOT EXISTS qm_core.councils (
    id         TEXT PRIMARY KEY,
    task_id    TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    panel      TEXT NOT NULL DEFAULT '',
    phase      TEXT NOT NULL DEFAULT '',
    state_json JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.council_members (
    council_id     TEXT NOT NULL REFERENCES qm_core.councils(id) ON DELETE CASCADE,
    role           TEXT NOT NULL,
    label          TEXT NOT NULL DEFAULT '',
    helper_task_id TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    status         TEXT NOT NULL DEFAULT '',
    member_json    JSONB NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (council_id, role)
);

-- Single-use tap replay protection nonces (signing keys stay outside PGDATA).
-- Explicitly excluded from qm_views.
CREATE TABLE IF NOT EXISTS qm_core.tap_used_nonces (
    nonce       TEXT PRIMARY KEY CHECK (nonce <> ''),
    expires_at  TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_tap_used_nonces_expires
    ON qm_core.tap_used_nonces (expires_at);

-- Notification, desktop, inbox runner, digest, and layer-2 dialog state.
CREATE TABLE IF NOT EXISTS qm_core.notify_deliveries (
    id         SMALLINT PRIMARY KEY CHECK (id = 1),
    version    INTEGER NOT NULL DEFAULT 1,
    state_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.desktop_notifications (
    id           SMALLINT PRIMARY KEY CHECK (id = 1),
    version      INTEGER NOT NULL DEFAULT 1,
    journal_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.inbox_runner_state (
    id         SMALLINT PRIMARY KEY CHECK (id = 1),
    version    INTEGER NOT NULL DEFAULT 1,
    state_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.digest_state (
    id         SMALLINT PRIMARY KEY CHECK (id = 1),
    at         TIMESTAMPTZ,
    state_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_core.layer2_decisions (
    hash           TEXT PRIMARY KEY CHECK (hash <> ''),
    dialog_json    JSONB NOT NULL,
    answer_json    JSONB,
    raised_count   INTEGER NOT NULL DEFAULT 0 CHECK (raised_count >= 0),
    raised_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_raised_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Transactional LISTEN/NOTIFY wakeups (small, strictly secret-free payloads).
CREATE OR REPLACE FUNCTION qm_core.notify_event_insert() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    PERFORM pg_catalog.pg_notify(
        'qm_events',
        NEW.seq::text || ':' || pg_catalog.left(NEW.kind, 64) || ':' || pg_catalog.left(COALESCE(NEW.task_id, ''), 128)
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_events_notify ON qm_core.events;
CREATE TRIGGER trg_events_notify
    AFTER INSERT ON qm_core.events
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_event_insert();

CREATE OR REPLACE FUNCTION qm_core.notify_ticker_task() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM NEW.status THEN
        PERFORM pg_catalog.pg_notify(
            'qm_ticker',
            'task:' || pg_catalog.left(NEW.id, 128) || ':' || NEW.status
        );
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_tasks_notify_ticker ON qm_core.tasks;
CREATE TRIGGER trg_tasks_notify_ticker
    AFTER INSERT OR UPDATE OF status ON qm_core.tasks
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_ticker_task();

CREATE OR REPLACE FUNCTION qm_core.notify_ticker_job() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF NEW.state = 'queued' AND (TG_OP = 'INSERT' OR OLD.state IS DISTINCT FROM NEW.state) THEN
        PERFORM pg_catalog.pg_notify('qm_ticker', 'job:' || pg_catalog.left(NEW.id, 64));
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_jobs_notify_ticker ON qm_core.jobs;
CREATE TRIGGER trg_jobs_notify_ticker
    AFTER INSERT OR UPDATE OF state ON qm_core.jobs
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_ticker_job();

CREATE OR REPLACE FUNCTION qm_core.notify_ticker_delegation() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF NEW.state = 'queued' AND (TG_OP = 'INSERT' OR OLD.state IS DISTINCT FROM NEW.state) THEN
        PERFORM pg_catalog.pg_notify('qm_ticker', 'delegation:' || pg_catalog.left(NEW.id, 64));
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_delegations_notify_ticker ON qm_core.delegations;
CREATE TRIGGER trg_delegations_notify_ticker
    AFTER INSERT OR UPDATE OF state ON qm_core.delegations
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_ticker_delegation();

CREATE OR REPLACE FUNCTION qm_core.notify_ticker_outbox() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF NEW.delivered_at IS NULL THEN
        PERFORM pg_catalog.pg_notify(
            'qm_ticker',
            'outbox:' || pg_catalog.left(NEW.host, 48) || ':' || pg_catalog.left(NEW.agent_name, 64)
        );
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_outbox_notify_ticker ON qm_core.outbox_messages;
CREATE TRIGGER trg_outbox_notify_ticker
    AFTER INSERT ON qm_core.outbox_messages
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_ticker_outbox();

CREATE OR REPLACE FUNCTION qm_core.notify_ticker_signal() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    PERFORM pg_catalog.pg_notify(
        'qm_ticker',
        'signal:' || pg_catalog.left(NEW.task_id, 64) || ':' || pg_catalog.left(NEW.name, 48)
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_signals_notify_ticker ON qm_core.signals;
CREATE TRIGGER trg_signals_notify_ticker
    AFTER INSERT ON qm_core.signals
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_ticker_signal();

CREATE OR REPLACE FUNCTION qm_core.notify_ticker_lease() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF OLD.state IS DISTINCT FROM NEW.state THEN
        PERFORM pg_catalog.pg_notify(
            'qm_ticker',
            'lease:' || pg_catalog.left(NEW.resource, 64) || ':' || pg_catalog.left(NEW.state, 32)
        );
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_leases_notify_ticker ON qm_core.resource_leases;
CREATE TRIGGER trg_leases_notify_ticker
    AFTER UPDATE OF state ON qm_core.resource_leases
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_ticker_lease();
