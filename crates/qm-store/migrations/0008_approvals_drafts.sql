-- Migration 0008: Approval boundary, draft-before-send actions (`qm.draft_actions`),
-- WebAuthn passkey credentials (`qm.webauthn_credentials`), operator sessions
-- (`qm.desk_auth_sessions`), and `external_delivery` / `watch_probe` evidence artifacts.

-- =========================================================================
-- 1. Extend qm.evidence_artifacts for external_delivery & watch_probe receipts
-- =========================================================================
ALTER TABLE qm.evidence_artifacts
    DROP CONSTRAINT IF EXISTS evidence_artifacts_kind_check;

ALTER TABLE qm.evidence_artifacts
    ADD CONSTRAINT evidence_artifacts_kind_check
    CHECK (kind IN ('review_gate', 'command_receipt', 'external_delivery', 'watch_probe'));

-- External delivery and watch probe receipts may originate outside a specific
-- Quartermaster task (e.g. an ad-hoc Slack/email draft from assistant chat).
-- Keep task_id mandatory for review_gate and command_receipt rows.
ALTER TABLE qm.evidence_artifacts
    ALTER COLUMN task_id DROP NOT NULL;

ALTER TABLE qm.evidence_artifacts
    DROP CONSTRAINT IF EXISTS evidence_artifacts_task_id_kind_check;

ALTER TABLE qm.evidence_artifacts
    ADD CONSTRAINT evidence_artifacts_task_id_kind_check
    CHECK (kind NOT IN ('review_gate', 'command_receipt') OR task_id IS NOT NULL);

-- =========================================================================
-- 2. Draft-before-send external action ledger (`qm.draft_actions`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.draft_actions (
    draft_id              TEXT PRIMARY KEY CHECK (draft_id ~ '^drf-[0-9a-f]{12}$'),
    connector             TEXT NOT NULL CHECK (connector IN ('slack','github','linear','notion','gmail','quartermaster')),
    action_kind           TEXT NOT NULL CHECK (action_kind <> ''),
    risk_class            INTEGER NOT NULL CHECK (risk_class BETWEEN 4 AND 9),
    state                 TEXT NOT NULL CHECK (state IN (
                              'pending_review','approved','sending','sent',
                              'send_uncertain','rejected','expired','canceled','failed'
                          )),
    revision              INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    target_summary        TEXT NOT NULL CHECK (target_summary <> '' AND length(target_summary) <= 512),
    payload_json          JSONB NOT NULL,
    payload_sha256        TEXT NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
    rationale             TEXT NOT NULL DEFAULT '' CHECK (length(rationale) <= 2000),
    source_turn_id        TEXT REFERENCES qm.desk_turns(turn_id) ON DELETE SET NULL,
    task_id               TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    approved_by           TEXT NOT NULL DEFAULT '',
    approved_via          TEXT NOT NULL DEFAULT '',
    approved_digest       TEXT NOT NULL DEFAULT '',
    approved_at           TIMESTAMPTZ,
    webauthn_challenge_id TEXT NOT NULL DEFAULT '',
    send_fencing          BIGINT NOT NULL DEFAULT 0 CHECK (send_fencing >= 0),
    attempt_started_at    TIMESTAMPTZ,
    delivery_artifact_id  TEXT REFERENCES qm.evidence_artifacts(artifact_id),
    error_detail          TEXT NOT NULL DEFAULT '',
    expires_at            TIMESTAMPTZ NOT NULL,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Invariant I1: impossible to enter approved/sending/sent without human approval
    -- bound to the exact current payload_sha256.
    CHECK (state NOT IN ('approved','sending','sent') OR (approved_at IS NOT NULL AND approved_digest = payload_sha256)),
    -- Class 9 actions are forbidden and can never reach approved/sending/sent.
    CHECK (risk_class <> 9 OR state NOT IN ('approved','sending','sent'))
);

CREATE INDEX IF NOT EXISTS idx_qm_draft_actions_pending
    ON qm.draft_actions (risk_class DESC, created_at ASC)
    WHERE state IN ('pending_review', 'send_uncertain');

CREATE INDEX IF NOT EXISTS idx_qm_draft_actions_state_updated
    ON qm.draft_actions (state, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_qm_draft_actions_expires
    ON qm.draft_actions (expires_at ASC)
    WHERE state = 'pending_review';

-- =========================================================================
-- 3. W3C WebAuthn passkey credentials & operator sessions
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.webauthn_credentials (
    credential_id  TEXT PRIMARY KEY CHECK (credential_id <> ''),
    label          TEXT NOT NULL CHECK (label <> '' AND length(label) <= 256),
    passkey_json   JSONB NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at   TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS qm.desk_auth_sessions (
    session_token_hash TEXT PRIMARY KEY CHECK (session_token_hash ~ '^[0-9a-f]{64}$'),
    credential_id      TEXT NOT NULL REFERENCES qm.webauthn_credentials(credential_id) ON DELETE CASCADE,
    device_name        TEXT NOT NULL DEFAULT '',
    login_name         TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at         TIMESTAMPTZ NOT NULL,
    revoked_at         TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_qm_desk_auth_sessions_active
    ON qm.desk_auth_sessions (expires_at DESC)
    WHERE revoked_at IS NULL;
