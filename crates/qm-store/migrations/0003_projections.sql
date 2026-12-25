-- Migration 0003: Transactional materialized projections, missing indexes,
-- live dispatch exclusivity, and fixed `qm.ready_tasks` view.
--
-- Keeps `qm.events` strictly as the immutable append-only audit/replay stream
-- while maintaining compact, indexed relational projections updated inside the
-- same write transactions:
--   1. qm.task_dispatches          (replaces task.dispatched / dispatch_failed scans + enforces live pane/worktree exclusivity)
--   2. qm.task_cleanup_state       (replaces DISTINCT ON task.cleanup scans over all closed history)
--   3. qm.task_verification_state  (replaces LATERAL verification event scans + N+1 note reloads)
--   4. qm.task_schedule_alerts     (replaces LATERAL schedule.stuck / stuck_cleared scans)
--   5. qm.message_deliveries       (replaces mutating qm.messages.metadata JSONB + eliminates broadcast row locks)

-- =========================================================================
-- 1. qm.task_dispatches
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.task_dispatches (
    event_id            TEXT PRIMARY KEY CHECK (event_id ~ '^evt-[0-9a-f]{12}$'),
    event_seq           BIGINT NOT NULL UNIQUE,
    task_id             TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    mode                TEXT NOT NULL CHECK (mode IN ('work','verify')),
    state               TEXT NOT NULL CHECK (state IN ('launching','active','failed','detached','cleaned')),
    actor               TEXT NOT NULL DEFAULT '',
    agent_name          TEXT NOT NULL DEFAULT '',
    agent_kind          TEXT NOT NULL DEFAULT '',
    model               TEXT,
    workspace_id        TEXT NOT NULL DEFAULT '',
    pane_id             TEXT NOT NULL DEFAULT '',
    tab_id              TEXT,
    worktree_path       TEXT NOT NULL DEFAULT '',
    worktree_path_norm  TEXT NOT NULL DEFAULT '',
    branch              TEXT NOT NULL DEFAULT '',
    claim_fencing       BIGINT NOT NULL DEFAULT 0,
    retries_json        JSONB NOT NULL DEFAULT '{}'::jsonb,
    dispatched_at       TIMESTAMPTZ NOT NULL,
    ended_at            TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_qm_task_dispatches_task_seq
    ON qm.task_dispatches (task_id, event_seq DESC);
CREATE INDEX IF NOT EXISTS idx_qm_task_dispatches_task_mode_seq
    ON qm.task_dispatches (task_id, mode, event_seq DESC)
    WHERE state <> 'failed';
CREATE INDEX IF NOT EXISTS idx_qm_task_dispatches_pane_seq
    ON qm.task_dispatches (pane_id, event_seq DESC)
    WHERE pane_id <> '' AND state <> 'failed';
CREATE INDEX IF NOT EXISTS idx_qm_task_dispatches_state
    ON qm.task_dispatches (state, task_id, event_seq DESC);

-- Backfill qm.task_dispatches from historical task.dispatched & task.dispatch_failed events.
WITH raw_dispatches AS (
    SELECT
        e.event_id,
        e.seq AS event_seq,
        e.entity_id AS task_id,
        CASE WHEN COALESCE(e.payload->>'mode', 'work') = 'verify' THEN 'verify' ELSE 'work' END AS mode,
        e.kind,
        e.actor,
        COALESCE(e.payload->>'agent_name', '') AS agent_name,
        COALESCE(e.payload->>'agent_kind', '') AS agent_kind,
        NULLIF(btrim(COALESCE(e.payload->>'model', '')), '') AS model,
        COALESCE(e.payload->>'workspace_id', '') AS workspace_id,
        COALESCE(e.payload->>'pane_id', '') AS pane_id,
        NULLIF(btrim(COALESCE(e.payload->>'tab_id', '')), '') AS tab_id,
        COALESCE(e.payload->>'worktree_path', '') AS worktree_path,
        CASE
            WHEN btrim(COALESCE(e.payload->>'worktree_path', '')) = '' THEN ''
            WHEN btrim(COALESCE(e.payload->>'worktree_path', '')) ~ '^/+$' THEN '/'
            ELSE regexp_replace(regexp_replace(btrim(COALESCE(e.payload->>'worktree_path', '')), '/+', '/', 'g'), '/$', '')
        END AS worktree_path_norm,
        COALESCE(e.payload->>'branch', '') AS branch,
        COALESCE(NULLIF(e.payload->>'claim_fencing', '')::bigint, 0) AS claim_fencing,
        COALESCE(e.payload->'retries', '{}'::jsonb) AS retries_json,
        e.created_at AS dispatched_at,
        t.status AS task_status,
        t.closed_at AS task_closed_at
    FROM qm.events e
    JOIN qm.tasks t ON t.id = e.entity_id
    WHERE e.entity_type = 'task'
      AND e.kind IN ('task.dispatched', 'task.dispatch_failed')
),
task_lifecycle AS (
    SELECT
        rd.*,
        (
            SELECT MIN(c.created_at)
            FROM qm.events c
            WHERE c.entity_type = 'task'
              AND c.entity_id = rd.task_id
              AND c.kind = 'task.closed'
              AND c.seq > rd.event_seq
        ) AS closed_event_at,
        (
            SELECT MIN(cl.created_at)
            FROM qm.events cl
            WHERE cl.entity_type = 'task'
              AND cl.entity_id = rd.task_id
              AND cl.kind = 'task.cleanup'
              AND cl.seq > rd.event_seq
              AND COALESCE(cl.payload->>'outcome', '') IN ('cleaned', 'already_clean')
        ) AS cleaned_event_at,
        (
            SELECT MIN(nd.dispatched_at)
            FROM raw_dispatches nd
            WHERE nd.task_id = rd.task_id
              AND nd.kind = 'task.dispatched'
              AND nd.event_seq > rd.event_seq
              AND (nd.mode = rd.mode OR (rd.pane_id <> '' AND nd.pane_id = rd.pane_id))
        ) AS superseded_at
    FROM raw_dispatches rd
),
initial_state AS (
    SELECT
        tl.event_id,
        tl.event_seq,
        tl.task_id,
        tl.mode,
        CASE
            WHEN tl.kind = 'task.dispatch_failed' THEN 'failed'
            WHEN tl.cleaned_event_at IS NOT NULL THEN 'cleaned'
            WHEN tl.closed_event_at IS NOT NULL THEN 'detached'
            WHEN tl.superseded_at IS NOT NULL THEN 'detached'
            WHEN tl.task_status = 'closed' THEN 'detached'
            ELSE 'active'
        END AS state,
        tl.actor,
        tl.agent_name,
        tl.agent_kind,
        tl.model,
        tl.workspace_id,
        tl.pane_id,
        tl.tab_id,
        tl.worktree_path,
        tl.worktree_path_norm,
        tl.branch,
        tl.claim_fencing,
        tl.retries_json,
        tl.dispatched_at,
        CASE
            WHEN tl.kind = 'task.dispatch_failed' THEN tl.dispatched_at
            WHEN tl.cleaned_event_at IS NOT NULL THEN
                COALESCE(LEAST(tl.closed_event_at, tl.superseded_at), tl.closed_event_at, tl.superseded_at, tl.cleaned_event_at)
            WHEN tl.closed_event_at IS NOT NULL AND tl.superseded_at IS NOT NULL THEN
                LEAST(tl.closed_event_at, tl.superseded_at)
            WHEN tl.closed_event_at IS NOT NULL THEN tl.closed_event_at
            WHEN tl.superseded_at IS NOT NULL THEN tl.superseded_at
            WHEN tl.task_status = 'closed' THEN COALESCE(tl.task_closed_at, tl.dispatched_at)
            ELSE NULL
        END AS ended_at
    FROM task_lifecycle tl
),
dedup_live AS (
    SELECT
        s.*,
        CASE
            WHEN s.state = 'active' AND s.pane_id <> '' THEN
                ROW_NUMBER() OVER (PARTITION BY s.pane_id ORDER BY s.event_seq DESC)
            ELSE 1
        END AS pane_rn,
        CASE
            WHEN s.state = 'active' AND s.mode = 'work' AND s.worktree_path_norm <> '' AND s.worktree_path_norm <> '.' THEN
                ROW_NUMBER() OVER (PARTITION BY s.worktree_path_norm ORDER BY s.event_seq DESC)
            ELSE 1
        END AS wt_rn
    FROM initial_state s
)
INSERT INTO qm.task_dispatches (
    event_id, event_seq, task_id, mode, state, actor, agent_name, agent_kind,
    model, workspace_id, pane_id, tab_id, worktree_path, worktree_path_norm,
    branch, claim_fencing, retries_json, dispatched_at, ended_at
)
SELECT
    event_id,
    event_seq,
    task_id,
    mode,
    CASE WHEN state = 'active' AND (pane_rn > 1 OR wt_rn > 1) THEN 'detached' ELSE state END,
    actor,
    agent_name,
    agent_kind,
    model,
    workspace_id,
    pane_id,
    tab_id,
    worktree_path,
    worktree_path_norm,
    branch,
    claim_fencing,
    retries_json,
    dispatched_at,
    CASE WHEN state = 'active' AND (pane_rn > 1 OR wt_rn > 1) THEN dispatched_at ELSE ended_at END
FROM dedup_live
ON CONFLICT (event_id) DO NOTHING;

-- Unique partial indexes enforcing exclusive live pane & worktree bindings.
CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_dispatches_live_pane
    ON qm.task_dispatches (pane_id)
    WHERE state IN ('launching','active') AND pane_id <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_dispatches_live_worktree
    ON qm.task_dispatches (worktree_path_norm)
    WHERE state IN ('launching','active') AND mode = 'work'
      AND worktree_path_norm <> '' AND worktree_path_norm <> '.';

-- =========================================================================
-- 2. qm.task_cleanup_state
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.task_cleanup_state (
    task_id                  TEXT PRIMARY KEY REFERENCES qm.tasks(id) ON DELETE CASCADE,
    event_id                 TEXT NOT NULL CHECK (event_id ~ '^evt-[0-9a-f]{12}$'),
    event_seq                BIGINT NOT NULL,
    actor                    TEXT NOT NULL DEFAULT '',
    latest_dispatch_event_id TEXT,
    outcome                  TEXT NOT NULL
                             CHECK (outcome IN (
                                 'cleaned','already_clean','preserved',
                                 'skipped_live_worker','partial','failed',
                                 'no_dispatch','dry_run'
                             )),
    fingerprint_json         JSONB,
    pending_reason           TEXT,
    payload_json             JSONB NOT NULL DEFAULT '{}'::jsonb,
    cleaned_at               TIMESTAMPTZ NOT NULL,
    updated_at               TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_qm_task_cleanup_pending
    ON qm.task_cleanup_state (updated_at DESC, task_id ASC)
    WHERE outcome IN ('skipped_live_worker', 'partial', 'failed');

INSERT INTO qm.task_cleanup_state (
    task_id, event_id, event_seq, actor, latest_dispatch_event_id,
    outcome, fingerprint_json, pending_reason, payload_json,
    cleaned_at, updated_at
)
SELECT DISTINCT ON (e.entity_id)
    e.entity_id AS task_id,
    e.event_id,
    e.seq AS event_seq,
    e.actor,
    NULLIF(btrim(COALESCE(e.payload->>'dispatch_event_id', '')), '') AS latest_dispatch_event_id,
    CASE
        WHEN COALESCE(e.payload->>'outcome', '') IN (
            'cleaned','already_clean','preserved',
            'skipped_live_worker','partial','failed',
            'no_dispatch','dry_run'
        ) THEN e.payload->>'outcome'
        ELSE 'failed'
    END AS outcome,
    NULL::jsonb AS fingerprint_json,
    NULL::text AS pending_reason,
    e.payload AS payload_json,
    e.created_at AS cleaned_at,
    e.created_at AS updated_at
FROM qm.events e
JOIN qm.tasks t ON t.id = e.entity_id
WHERE e.entity_type = 'task'
  AND e.kind = 'task.cleanup'
ORDER BY e.entity_id, e.seq DESC
ON CONFLICT (task_id) DO NOTHING;

-- =========================================================================
-- 3. qm.task_verification_state
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.task_verification_state (
    task_id                    TEXT PRIMARY KEY REFERENCES qm.tasks(id) ON DELETE CASCADE,
    latest_event_seq           BIGINT NOT NULL,
    latest_event_id            TEXT NOT NULL CHECK (latest_event_id ~ '^evt-[0-9a-f]{12}$'),
    latest_event_kind          TEXT NOT NULL
                               CHECK (latest_event_kind IN (
                                   'task.verify_failed',
                                   'task.verify_unverifiable',
                                   'task.verify_weak',
                                   'task.closed'
                               )),
    latest_outcome             TEXT NOT NULL
                               CHECK (latest_outcome IN (
                                   'failed','unverifiable','weak','closed'
                               )),
    latest_actor               TEXT NOT NULL DEFAULT '',
    latest_created_at          TIMESTAMPTZ NOT NULL,
    latest_record_json         JSONB,
    context_digest             TEXT,
    awaiting_attestation       BOOLEAN NOT NULL DEFAULT FALSE,
    standing_failure_event_id  TEXT,
    standing_failure_digest    TEXT,
    updated_at                 TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_qm_task_verification_awaiting
    ON qm.task_verification_state (latest_created_at ASC, task_id ASC)
    WHERE awaiting_attestation = TRUE;

WITH latest_ver AS (
    SELECT DISTINCT ON (e.entity_id)
        e.entity_id AS task_id,
        e.seq AS latest_event_seq,
        e.event_id AS latest_event_id,
        e.kind AS latest_event_kind,
        CASE e.kind
            WHEN 'task.verify_failed' THEN 'failed'
            WHEN 'task.verify_unverifiable' THEN 'unverifiable'
            WHEN 'task.verify_weak' THEN 'weak'
            ELSE 'closed'
        END AS latest_outcome,
        e.actor AS latest_actor,
        e.created_at AS latest_created_at,
        CASE WHEN e.kind = 'task.closed' THEN NULL ELSE e.payload END AS latest_record_json,
        NULLIF(btrim(COALESCE(e.payload->>'context_digest', '')), '') AS context_digest,
        CASE
            WHEN e.kind = 'task.verify_unverifiable'
                 AND COALESCE((e.payload->>'awaiting_attestation')::boolean, FALSE) = TRUE
            THEN TRUE
            ELSE FALSE
        END AS awaiting_attestation
    FROM qm.events e
    JOIN qm.tasks t ON t.id = e.entity_id
    WHERE e.entity_type = 'task'
      AND e.kind IN ('task.verify_failed', 'task.verify_unverifiable', 'task.verify_weak', 'task.closed')
    ORDER BY e.entity_id, e.seq DESC
),
last_closed AS (
    SELECT entity_id AS task_id, MAX(seq) AS last_closed_seq
    FROM qm.events
    WHERE entity_type = 'task' AND kind = 'task.closed'
    GROUP BY entity_id
),
standing_fail AS (
    SELECT DISTINCT ON (e.entity_id)
        e.entity_id AS task_id,
        e.event_id AS standing_failure_event_id,
        NULLIF(btrim(COALESCE(e.payload->>'context_digest', '')), '') AS standing_failure_digest
    FROM qm.events e
    LEFT JOIN last_closed lc ON lc.task_id = e.entity_id
    WHERE e.entity_type = 'task'
      AND e.kind = 'task.verify_failed'
      AND e.seq > COALESCE(lc.last_closed_seq, 0)
    ORDER BY e.entity_id, e.seq DESC
)
INSERT INTO qm.task_verification_state (
    task_id, latest_event_seq, latest_event_id, latest_event_kind,
    latest_outcome, latest_actor, latest_created_at, latest_record_json,
    context_digest, awaiting_attestation,
    standing_failure_event_id, standing_failure_digest, updated_at
)
SELECT
    lv.task_id,
    lv.latest_event_seq,
    lv.latest_event_id,
    lv.latest_event_kind,
    lv.latest_outcome,
    lv.latest_actor,
    lv.latest_created_at,
    lv.latest_record_json,
    lv.context_digest,
    lv.awaiting_attestation,
    CASE WHEN lv.latest_event_kind = 'task.closed' THEN NULL ELSE sf.standing_failure_event_id END,
    CASE WHEN lv.latest_event_kind = 'task.closed' THEN NULL ELSE sf.standing_failure_digest END,
    lv.latest_created_at
FROM latest_ver lv
LEFT JOIN standing_fail sf ON sf.task_id = lv.task_id
ON CONFLICT (task_id) DO NOTHING;

-- =========================================================================
-- 4. qm.task_schedule_alerts
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.task_schedule_alerts (
    task_id        TEXT PRIMARY KEY REFERENCES qm.tasks(id) ON DELETE CASCADE,
    schedule_name  TEXT NOT NULL DEFAULT '',
    reason_code    TEXT NOT NULL DEFAULT '',
    summary        TEXT NOT NULL DEFAULT '',
    active         BOOLEAN NOT NULL DEFAULT FALSE,
    event_id       TEXT NOT NULL CHECK (event_id ~ '^evt-[0-9a-f]{12}$'),
    event_seq      BIGINT NOT NULL,
    detected_at    TIMESTAMPTZ NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_qm_task_schedule_alerts_active
    ON qm.task_schedule_alerts (schedule_name ASC, task_id ASC)
    WHERE active = TRUE;

WITH latest_alert AS (
    SELECT DISTINCT ON (e.entity_id)
        e.entity_id AS task_id,
        e.kind,
        e.event_id,
        e.seq AS event_seq,
        e.payload,
        e.created_at
    FROM qm.events e
    JOIN qm.tasks t ON t.id = e.entity_id
    WHERE e.entity_type = 'task'
      AND e.kind IN ('schedule.stuck', 'schedule.stuck_cleared')
    ORDER BY e.entity_id, e.seq DESC
),
last_stuck AS (
    SELECT DISTINCT ON (e.entity_id)
        e.entity_id AS task_id,
        COALESCE(e.payload->>'schedule_name', '') AS schedule_name,
        COALESCE(e.payload->>'reason_code', '') AS reason_code,
        COALESCE(e.payload->>'summary', '') AS summary,
        e.created_at AS detected_at
    FROM qm.events e
    WHERE e.entity_type = 'task'
      AND e.kind = 'schedule.stuck'
    ORDER BY e.entity_id, e.seq DESC
)
INSERT INTO qm.task_schedule_alerts (
    task_id, schedule_name, reason_code, summary, active,
    event_id, event_seq, detected_at, updated_at
)
SELECT
    la.task_id,
    CASE WHEN la.kind = 'schedule.stuck'
         THEN COALESCE(la.payload->>'schedule_name', '')
         ELSE COALESCE(ls.schedule_name, '')
    END AS schedule_name,
    CASE WHEN la.kind = 'schedule.stuck'
         THEN COALESCE(la.payload->>'reason_code', '')
         ELSE COALESCE(ls.reason_code, '')
    END AS reason_code,
    CASE WHEN la.kind = 'schedule.stuck'
         THEN COALESCE(la.payload->>'summary', '')
         ELSE COALESCE(ls.summary, '')
    END AS summary,
    (la.kind = 'schedule.stuck') AS active,
    la.event_id,
    la.event_seq,
    CASE WHEN la.kind = 'schedule.stuck'
         THEN la.created_at
         ELSE COALESCE(ls.detected_at, la.created_at)
    END AS detected_at,
    la.created_at AS updated_at
FROM latest_alert la
LEFT JOIN last_stuck ls ON ls.task_id = la.task_id
ON CONFLICT (task_id) DO NOTHING;

-- =========================================================================
-- 5. qm.message_deliveries
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.message_deliveries (
    message_id     TEXT NOT NULL REFERENCES qm.messages(id) ON DELETE CASCADE,
    recipient_key  TEXT NOT NULL CHECK (recipient_key <> ''),
    channel        TEXT NOT NULL CHECK (channel IN ('hook_inbound','hook_answer')),
    delivered_at   TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (message_id, recipient_key, channel)
);

CREATE INDEX IF NOT EXISTS idx_qm_message_deliveries_recipient
    ON qm.message_deliveries (recipient_key, channel, message_id);

-- Backfill hook_inbound deliveries from legacy qm.messages.metadata JSONB.
INSERT INTO qm.message_deliveries (message_id, recipient_key, channel, delivered_at)
SELECT
    m.id,
    kv.key,
    'hook_inbound',
    COALESCE(
        CASE WHEN kv.value ~ '^\d{4}-\d{2}-\d{2}T' THEN kv.value::timestamptz ELSE NULL END,
        m.updated_at
    )
FROM qm.messages m,
     LATERAL jsonb_each_text(
         CASE
             WHEN jsonb_typeof(m.metadata->'hook_delivered_by_task') = 'object'
             THEN m.metadata->'hook_delivered_by_task'
             ELSE '{}'::jsonb
         END
     ) AS kv(key, value)
WHERE btrim(kv.key) <> ''
ON CONFLICT (message_id, recipient_key, channel) DO NOTHING;

-- Backfill hook_answer deliveries from legacy qm.messages.metadata JSONB.
INSERT INTO qm.message_deliveries (message_id, recipient_key, channel, delivered_at)
SELECT
    m.id,
    kv.key,
    'hook_answer',
    COALESCE(
        CASE WHEN kv.value ~ '^\d{4}-\d{2}-\d{2}T' THEN kv.value::timestamptz ELSE NULL END,
        m.updated_at
    )
FROM qm.messages m,
     LATERAL jsonb_each_text(
         CASE
             WHEN jsonb_typeof(m.metadata->'answer_hook_delivered_by_task') = 'object'
             THEN m.metadata->'answer_hook_delivered_by_task'
             ELSE '{}'::jsonb
         END
     ) AS kv(key, value)
WHERE btrim(kv.key) <> ''
ON CONFLICT (message_id, recipient_key, channel) DO NOTHING;

-- =========================================================================
-- 6. Missing operational indexes
-- =========================================================================
CREATE INDEX IF NOT EXISTS idx_qm_messages_lease_id
    ON qm.messages (lease_id)
    WHERE lease_id <> '';

CREATE INDEX IF NOT EXISTS idx_qm_events_lease_id
    ON qm.events ((payload->>'lease_id'), seq DESC)
    WHERE entity_type = 'lease';

-- =========================================================================
-- 7. Fixed qm.ready_tasks view (T1.4)
--    Respects external: blockers, active claims, parent/ancestor holds or
--    blocked status, and excludes internal helper task kinds.
-- =========================================================================
CREATE OR REPLACE VIEW qm.ready_tasks AS
SELECT t.*
FROM qm.tasks t
WHERE t.status = 'open'
  AND t.task_kind = 'task'
  AND (t.claimed_by = '' OR (t.claim_expires_at IS NOT NULL AND t.claim_expires_at <= now()))
  AND (t.held_at IS NULL OR (t.hold_until IS NOT NULL AND t.hold_until <= now()))
  AND NOT EXISTS (
      SELECT 1
      FROM qm.task_dependencies d
      LEFT JOIN qm.tasks blocker ON blocker.id = d.depends_on_task_id
      WHERE d.task_id = t.id
        AND d.dep_type = 'blocks'
        AND (
            d.depends_on_external IS NOT NULL
            OR blocker.status IS DISTINCT FROM 'closed'
        )
  )
  AND NOT EXISTS (
      WITH RECURSIVE ancestors(id, parent_id, status, held_at, hold_until, depth, path) AS (
          SELECT p.id, p.parent_id, p.status, p.held_at, p.hold_until, 1, ARRAY[t.id, p.id]
          FROM qm.tasks p
          WHERE p.id = t.parent_id
          UNION ALL
          SELECT p.id, p.parent_id, p.status, p.held_at, p.hold_until, a.depth + 1, a.path || p.id
          FROM ancestors a
          JOIN qm.tasks p ON p.id = a.parent_id
          WHERE a.depth < 32
            AND NOT (p.id = ANY(a.path))
      )
      SELECT 1
      FROM ancestors a
      WHERE (a.held_at IS NOT NULL AND (a.hold_until IS NULL OR a.hold_until > now()))
         OR a.status = 'blocked'
  );
