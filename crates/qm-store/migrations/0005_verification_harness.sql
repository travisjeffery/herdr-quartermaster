-- Migration 0005: Verification harness — hashed per-dispatch session tokens,
-- typed task submissions (`quartermaster submit`), and deterministic pre-review
-- conformance gate evidence artifacts (`qm.evidence_artifacts`).

-- =========================================================================
-- 1. Hashed per-dispatch session tokens on qm.task_dispatches
-- =========================================================================
ALTER TABLE qm.task_dispatches
    ADD COLUMN IF NOT EXISTS session_token_hash TEXT NOT NULL DEFAULT ''
    CHECK (session_token_hash = '' OR session_token_hash ~ '^[0-9a-f]{64}$');

ALTER TABLE qm.task_dispatches
    ADD COLUMN IF NOT EXISTS session_role TEXT NOT NULL DEFAULT ''
    CHECK (session_role IN ('', 'worker', 'reviewer', 'operator'));

ALTER TABLE qm.task_dispatches
    ADD COLUMN IF NOT EXISTS session_review_round INTEGER
    CHECK (session_review_round IS NULL OR session_review_round > 0);

CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_task_dispatches_session_token_hash
    ON qm.task_dispatches (session_token_hash)
    WHERE session_token_hash <> '';

-- =========================================================================
-- 2. First-class typed task submissions (`qm.task_submissions`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.task_submissions (
    submission_id    TEXT PRIMARY KEY CHECK (submission_id ~ '^sub-[0-9a-f]{12}$'),
    task_id          TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    submitted_by     TEXT NOT NULL CHECK (btrim(submitted_by) <> ''),
    head_sha         TEXT NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40}$'),
    summary          TEXT NOT NULL CHECK (btrim(summary) <> ''),
    criteria_digest  TEXT NOT NULL DEFAULT '',
    context_digest   TEXT NOT NULL DEFAULT '',
    claim_fencing    BIGINT NOT NULL DEFAULT 0,
    event_id         TEXT NOT NULL CHECK (event_id ~ '^evt-[0-9a-f]{12}$'),
    event_seq        BIGINT NOT NULL UNIQUE,
    submitted_at     TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_qm_task_submissions_task_seq
    ON qm.task_submissions (task_id, event_seq DESC);

-- =========================================================================
-- 3. Deterministic gate & receipt evidence artifacts (`qm.evidence_artifacts`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.evidence_artifacts (
    artifact_id      TEXT PRIMARY KEY CHECK (artifact_id ~ '^art-[0-9a-f]{12}$'),
    task_id          TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    kind             TEXT NOT NULL CHECK (kind IN ('review_gate', 'command_receipt')),
    gate_name        TEXT NOT NULL DEFAULT '',
    head_sha         TEXT NOT NULL DEFAULT ''
                     CHECK (head_sha = '' OR head_sha ~ '^[0-9a-f]{40}$'),
    command          TEXT NOT NULL CHECK (btrim(command) <> ''),
    argv_json        JSONB NOT NULL DEFAULT '[]'::jsonb,
    exit_code        INTEGER NOT NULL,
    passed           BOOLEAN NOT NULL,
    stdout_sha256    TEXT NOT NULL CHECK (stdout_sha256 ~ '^[0-9a-f]{64}$'),
    stderr_sha256    TEXT NOT NULL CHECK (stderr_sha256 ~ '^[0-9a-f]{64}$'),
    output_snippet   TEXT NOT NULL DEFAULT '',
    duration_ms      BIGINT NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    actor            TEXT NOT NULL DEFAULT '',
    review_round     INTEGER CHECK (review_round IS NULL OR review_round > 0),
    event_id         TEXT NOT NULL CHECK (event_id ~ '^evt-[0-9a-f]{12}$'),
    recorded_at      TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_qm_evidence_artifacts_task_recorded
    ON qm.evidence_artifacts (task_id, recorded_at DESC, artifact_id DESC);

CREATE INDEX IF NOT EXISTS idx_qm_evidence_artifacts_task_head
    ON qm.evidence_artifacts (task_id, head_sha, recorded_at DESC);
