-- Migration 0006: Frontier capabilities (T3.1 command receipts, T3.2
-- speculative multi-candidate dispatch, T3.3 task traces / offline replay evals,
-- T3.4 rich checkpoint/resume handoffs).

-- =========================================================================
-- 1. Cryptographic receipt digest & working directory on qm.evidence_artifacts
-- =========================================================================
ALTER TABLE qm.evidence_artifacts
    ADD COLUMN IF NOT EXISTS cwd TEXT NOT NULL DEFAULT '';

ALTER TABLE qm.evidence_artifacts
    ADD COLUMN IF NOT EXISTS receipt_sha256 TEXT NOT NULL DEFAULT ''
    CHECK (receipt_sha256 = '' OR receipt_sha256 ~ '^[0-9a-f]{64}$');

-- =========================================================================
-- 2. Speculative multi-candidate runs (`qm.candidate_runs`, `qm.candidates`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.candidate_runs (
    run_id              TEXT PRIMARY KEY CHECK (run_id ~ '^cnd-[0-9a-f]{12}$'),
    task_id             TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    state               TEXT NOT NULL CHECK (state IN (
        'running', 'gating', 'reviewing', 'selected', 'failed', 'canceled'
    )),
    candidate_count     INTEGER NOT NULL CHECK (candidate_count >= 2 AND candidate_count <= 8),
    winner_candidate_id TEXT,
    reviewer_pane_id    TEXT NOT NULL DEFAULT '',
    reviewer_agent_name TEXT NOT NULL DEFAULT '',
    actor               TEXT NOT NULL DEFAULT '',
    event_id            TEXT NOT NULL CHECK (event_id ~ '^evt-[0-9a-f]{12}$'),
    created_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL,
    completed_at        TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_qm_candidate_runs_task_created
    ON qm.candidate_runs (task_id, created_at DESC, run_id DESC);

CREATE TABLE IF NOT EXISTS qm.candidates (
    candidate_id        TEXT PRIMARY KEY CHECK (candidate_id ~ '^cand-[0-9a-f]{12}$'),
    run_id              TEXT NOT NULL REFERENCES qm.candidate_runs(run_id) ON DELETE CASCADE,
    task_id             TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    candidate_index     INTEGER NOT NULL CHECK (candidate_index >= 1 AND candidate_index <= 8),
    agent_name          TEXT NOT NULL CHECK (btrim(agent_name) <> ''),
    agent_kind          TEXT NOT NULL CHECK (btrim(agent_kind) <> ''),
    model               TEXT,
    workspace_id        TEXT NOT NULL DEFAULT '',
    pane_id             TEXT NOT NULL DEFAULT '',
    tab_id              TEXT,
    worktree_path       TEXT NOT NULL DEFAULT '',
    branch              TEXT NOT NULL DEFAULT '',
    head_sha            TEXT NOT NULL DEFAULT ''
                        CHECK (head_sha = '' OR head_sha ~ '^[0-9a-f]{40}$'),
    state               TEXT NOT NULL CHECK (state IN (
        'launching', 'running', 'gate_passed', 'gate_failed',
        'winner', 'eliminated', 'cleaned', 'failed'
    )),
    gate_passed         BOOLEAN,
    gate_summary        TEXT NOT NULL DEFAULT '',
    gate_artifact_ids   JSONB NOT NULL DEFAULT '[]'::jsonb,
    session_token_hash  TEXT NOT NULL DEFAULT ''
                        CHECK (session_token_hash = '' OR session_token_hash ~ '^[0-9a-f]{64}$'),
    dispatch_event_id   TEXT,
    created_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL,
    UNIQUE (run_id, candidate_index)
);

CREATE INDEX IF NOT EXISTS idx_qm_candidates_task_created
    ON qm.candidates (task_id, created_at DESC, candidate_index ASC);

CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_candidates_session_token_hash
    ON qm.candidates (session_token_hash)
    WHERE session_token_hash <> '';
