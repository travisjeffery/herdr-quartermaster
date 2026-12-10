-- Normalized wait-authority schema in qm_auth.
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by qm_owner.

CREATE TABLE IF NOT EXISTS qm_auth.installations (
    installation_id               TEXT PRIMARY KEY CHECK (installation_id <> ''),
    history_lineage               TEXT NOT NULL CHECK (history_lineage <> ''),
    epoch                         BIGINT NOT NULL CHECK (epoch >= 0),
    mode                          TEXT NOT NULL CHECK (mode IN ('local_store','legacy_tap_v1','authoritative_v2')),
    min_version                   INTEGER NOT NULL DEFAULT 1,
    fence_term                    BIGINT NOT NULL DEFAULT 0 CHECK (fence_term >= 0),
    commit_pos                    BIGINT NOT NULL DEFAULT 0 CHECK (commit_pos >= 0),
    barrier_state                 TEXT NOT NULL DEFAULT 'active'
                                  CHECK (barrier_state IN ('active','stopped','quarantined')),
    uncertainty_code              TEXT NOT NULL DEFAULT '',
    uncertainty_reason            TEXT NOT NULL DEFAULT '',
    continuity_proved             BOOLEAN NOT NULL DEFAULT FALSE,
    witness_fence_term_floor      BIGINT NOT NULL DEFAULT 0 CHECK (witness_fence_term_floor >= 0),
    witness_time_high_water_floor TIMESTAMPTZ,
    last_time_high_water          TIMESTAMPTZ NOT NULL DEFAULT now(),
    state_root                    TEXT NOT NULL DEFAULT '',
    updated_at                    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_auth.commits (
    installation_id TEXT NOT NULL REFERENCES qm_auth.installations(installation_id),
    commit_pos      BIGINT NOT NULL CHECK (commit_pos >= 0),
    fence_term      BIGINT NOT NULL CHECK (fence_term >= 0),
    prev_state_root TEXT NOT NULL,
    new_state_root  TEXT NOT NULL,
    operation       TEXT NOT NULL,
    committed_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (installation_id, commit_pos)
);

-- Authority-only per-task metadata paired with qm_core.tasks so qm_worker and
-- qm_app never read or mutate authority bookkeeping fields.
CREATE TABLE IF NOT EXISTS qm_auth.task_authority (
    task_id                   TEXT PRIMARY KEY REFERENCES qm_core.tasks(id),
    write_stamp               TEXT NOT NULL DEFAULT '',
    recipient_incarnation     INTEGER NOT NULL DEFAULT 0 CHECK (recipient_incarnation >= 0),
    requested_criteria_json   JSONB NOT NULL DEFAULT '[]'::jsonb,
    noted_prs                 TEXT[] NOT NULL DEFAULT '{}',
    holds_json                JSONB NOT NULL DEFAULT '[]'::jsonb,
    active_decision_id        TEXT NOT NULL DEFAULT '',
    consecutive_fails         INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_fails >= 0),
    max_verifier_rounds       INTEGER NOT NULL DEFAULT 0 CHECK (max_verifier_rounds >= 0),
    verifier_failures_json    JSONB NOT NULL DEFAULT '[]'::jsonb,
    latest_verifier_pass_json JSONB,
    updated_at                TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_auth.decisions (
    decision_id              TEXT NOT NULL,
    rev                      INTEGER NOT NULL CHECK (rev >= 1),
    task_id                  TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation         INTEGER NOT NULL CHECK (task_incarnation >= 1),
    target_ref               TEXT NOT NULL,
    target_attempt           INTEGER NOT NULL,
    target_cancel_gen        BIGINT NOT NULL,
    auth_digest              TEXT NOT NULL,
    canonical_terms_bytes    BYTEA,
    terms_json               JSONB,
    state                    TEXT NOT NULL
                             CHECK (state IN ('open','answered','superseded','withdrawn','expired','target_canceled')),
    expires_at               TIMESTAMPTZ,
    use_ttl_seconds          BIGINT,
    absolute_use_until_cap   TIMESTAMPTZ,
    owner_actor              TEXT NOT NULL,
    recipient_id             TEXT NOT NULL DEFAULT '',
    allowed_text_mode        TEXT NOT NULL,
    human_only               BOOLEAN NOT NULL DEFAULT FALSE,
    critical                 BOOLEAN NOT NULL DEFAULT FALSE,
    class                    INTEGER NOT NULL CHECK (class BETWEEN 0 AND 9),
    receipt_id               TEXT NOT NULL DEFAULT '',
    superseded_by_decision   TEXT NOT NULL DEFAULT '',
    superseded_by_rev        INTEGER NOT NULL DEFAULT 0,
    disposition_hold_reason  TEXT NOT NULL DEFAULT '',
    owned_by_target_id       TEXT NOT NULL DEFAULT '',
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (decision_id, rev)
);

CREATE INDEX IF NOT EXISTS idx_auth_decisions_task
    ON qm_auth.decisions (task_id, state);

CREATE TABLE IF NOT EXISTS qm_auth.receipts (
    receipt_id             TEXT PRIMARY KEY,
    installation_id        TEXT NOT NULL REFERENCES qm_auth.installations(installation_id),
    history_lineage        TEXT NOT NULL,
    epoch                  BIGINT NOT NULL CHECK (epoch >= 0),
    decision_id            TEXT NOT NULL,
    rev                    INTEGER NOT NULL,
    task_id                TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation       INTEGER NOT NULL CHECK (task_incarnation >= 1),
    target_ref             TEXT NOT NULL,
    auth_digest            TEXT NOT NULL,
    disposition            TEXT NOT NULL,
    choice_tag             TEXT NOT NULL,
    option_id              TEXT,
    option_or_text_digest  TEXT,
    comment_present        BOOLEAN NOT NULL DEFAULT FALSE,
    comment_text           TEXT,
    comment_digest         TEXT,
    successor_terms_digest TEXT,
    reason_text            TEXT,
    reason_digest          TEXT,
    chooser_json           JSONB NOT NULL,
    auth_mode              TEXT NOT NULL,
    accepted_at            TIMESTAMPTZ NOT NULL,
    use_until              TIMESTAMPTZ,
    commit_pos             BIGINT NOT NULL CHECK (commit_pos >= 0),
    FOREIGN KEY (decision_id, rev) REFERENCES qm_auth.decisions(decision_id, rev)
);

CREATE INDEX IF NOT EXISTS idx_auth_receipts_decision
    ON qm_auth.receipts (decision_id, rev);
CREATE INDEX IF NOT EXISTS idx_auth_receipts_task
    ON qm_auth.receipts (task_id);

CREATE TABLE IF NOT EXISTS qm_auth.targets (
    target_id              TEXT PRIMARY KEY,
    run_id                 TEXT NOT NULL UNIQUE,
    run_kind               TEXT NOT NULL,
    verb                   TEXT NOT NULL DEFAULT '',
    task_id                TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation       INTEGER NOT NULL CHECK (task_incarnation >= 1),
    attempt                INTEGER NOT NULL DEFAULT 1,
    cancel_gen             BIGINT NOT NULL DEFAULT 0,
    state                  TEXT NOT NULL,
    terminal               BOOLEAN NOT NULL DEFAULT FALSE,
    canceled               BOOLEAN NOT NULL DEFAULT FALSE,
    parent_run_id          TEXT NOT NULL DEFAULT '',
    root_run_id            TEXT NOT NULL DEFAULT '',
    depth                  INTEGER NOT NULL DEFAULT 0,
    slot                   TEXT NOT NULL DEFAULT '',
    trigger_decision_id    TEXT NOT NULL DEFAULT '',
    trigger_receipt_id     TEXT NOT NULL DEFAULT '',
    trigger_slot_id        TEXT NOT NULL DEFAULT '',
    head_sha               TEXT NOT NULL DEFAULT '',
    head_drifted           BOOLEAN NOT NULL DEFAULT FALSE,
    effect_manifest_digest TEXT NOT NULL DEFAULT '',
    checked_preview_digest TEXT NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at            TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_auth_targets_task
    ON qm_auth.targets (task_id);

CREATE TABLE IF NOT EXISTS qm_auth.effect_slots (
    target_id         TEXT NOT NULL REFERENCES qm_auth.targets(target_id),
    slot_id           TEXT NOT NULL,
    -- Enforces global non-reusable child_instance_id natively.
    child_instance_id TEXT NOT NULL UNIQUE,
    task_id           TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation  INTEGER NOT NULL CHECK (task_incarnation >= 1),
    attempt           INTEGER NOT NULL,
    decision_id       TEXT NOT NULL,
    decision_rev      INTEGER NOT NULL,
    receipt_id        TEXT NOT NULL REFERENCES qm_auth.receipts(receipt_id),
    kind              TEXT NOT NULL,
    target            TEXT NOT NULL,
    head_sha          TEXT NOT NULL DEFAULT '',
    use_until         TIMESTAMPTZ NOT NULL,
    use_gen           BIGINT NOT NULL DEFAULT 0,
    state             TEXT NOT NULL,
    provenance        TEXT NOT NULL,
    intent_key        TEXT NOT NULL DEFAULT '',
    evidence          TEXT,
    fence_term        BIGINT NOT NULL CHECK (fence_term >= 0),
    sink_fenceable    BOOLEAN NOT NULL DEFAULT FALSE,
    invalidated       BOOLEAN NOT NULL DEFAULT FALSE,
    invalid_reason    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (target_id, slot_id)
);

CREATE INDEX IF NOT EXISTS idx_auth_effect_slots_task
    ON qm_auth.effect_slots (task_id);

-- Tracks claimed child_instance_ids independently so global non-reusability
-- holds even before or after slot mutations.
CREATE TABLE IF NOT EXISTS qm_auth.used_child_instances (
    child_instance_id TEXT PRIMARY KEY CHECK (child_instance_id <> ''),
    slot_key          TEXT NOT NULL,
    claimed_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm_auth.obligations (
    obligation_id           TEXT PRIMARY KEY,
    version                 INTEGER NOT NULL DEFAULT 1,
    task_id                 TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation        INTEGER NOT NULL CHECK (task_incarnation >= 1),
    kind                    TEXT NOT NULL,
    state                   TEXT NOT NULL CHECK (state IN ('pending','resolved','abandoned')),
    issuer                  TEXT NOT NULL,
    target_ref              TEXT NOT NULL,
    command_digest          TEXT NOT NULL,
    evidence_requirement    TEXT NOT NULL DEFAULT '',
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_commit_pos      BIGINT NOT NULL DEFAULT 0 CHECK (created_commit_pos >= 0),
    resolved_at             TIMESTAMPTZ,
    human_reported_at       TIMESTAMPTZ,
    reported_outcome_digest TEXT NOT NULL DEFAULT '',
    reporter_json           JSONB
);

CREATE INDEX IF NOT EXISTS idx_auth_obligations_pending
    ON qm_auth.obligations (task_id) WHERE state = 'pending';

CREATE TABLE IF NOT EXISTS qm_auth.challenges (
    challenge_id                   TEXT PRIMARY KEY,
    scope                          TEXT NOT NULL
                                   CHECK (scope IN ('human_choice','human_command_report','human_eval')),
    nonce                          TEXT NOT NULL,
    channel_mechanism              TEXT NOT NULL,
    operator_channel_id            TEXT NOT NULL,
    issued_at                      TIMESTAMPTZ NOT NULL,
    expires_at                     TIMESTAMPTZ NOT NULL,
    installation_id                TEXT NOT NULL,
    history_lineage                TEXT NOT NULL,
    task_id                        TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation               INTEGER NOT NULL CHECK (task_incarnation >= 1),
    bindings_json                  JSONB NOT NULL DEFAULT '{}'::jsonb,
    expected_successor_terms_bytes BYTEA,
    spent                          BOOLEAN NOT NULL DEFAULT FALSE,
    spent_at                       TIMESTAMPTZ,
    spent_by_receipt_id            TEXT NOT NULL DEFAULT '',
    spent_by_attestation_id        TEXT NOT NULL DEFAULT '',
    CHECK (NOT spent OR spent_at IS NOT NULL)
);

CREATE INDEX IF NOT EXISTS idx_auth_challenges_task
    ON qm_auth.challenges (task_id);

CREATE TABLE IF NOT EXISTS qm_auth.submissions (
    submission_id    TEXT PRIMARY KEY,
    task_id          TEXT NOT NULL REFERENCES qm_core.tasks(id),
    decision_id      TEXT NOT NULL DEFAULT '',
    decision_rev     INTEGER NOT NULL DEFAULT 0,
    target_id        TEXT NOT NULL DEFAULT '',
    principal_id     TEXT NOT NULL,
    idempotency_hash TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('pending','accepted','canceled')),
    receipt_id       TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_auth_submissions_task
    ON qm_auth.submissions (task_id);

CREATE TABLE IF NOT EXISTS qm_auth.deliveries (
    delivery_id           TEXT PRIMARY KEY,
    task_id               TEXT NOT NULL REFERENCES qm_core.tasks(id),
    decision_id           TEXT NOT NULL DEFAULT '',
    receipt_id            TEXT NOT NULL DEFAULT '',
    target_id             TEXT NOT NULL DEFAULT '',
    recipient_id          TEXT NOT NULL,
    state                 TEXT NOT NULL CHECK (state IN ('pending','claimed','delivered','suppressed','unknown')),
    not_after             TIMESTAMPTZ,
    acked_at              TIMESTAMPTZ,
    reconciliation_marker TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_auth_deliveries_task
    ON qm_auth.deliveries (task_id);

CREATE TABLE IF NOT EXISTS qm_auth.cancellations (
    cancel_id        TEXT PRIMARY KEY,
    target_kind      TEXT NOT NULL,
    target_id        TEXT NOT NULL,
    task_id          TEXT NOT NULL REFERENCES qm_core.tasks(id),
    incarnation      INTEGER NOT NULL CHECK (incarnation >= 1),
    expected_stamp   TEXT NOT NULL DEFAULT '',
    principal_id     TEXT NOT NULL,
    reason           TEXT NOT NULL,
    idempotency_hash TEXT NOT NULL,
    disposition      TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_auth_cancellations_task
    ON qm_auth.cancellations (task_id);

CREATE TABLE IF NOT EXISTS qm_auth.idempotency_keys (
    key_hash         TEXT PRIMARY KEY,
    lineage          TEXT NOT NULL,
    principal_id     TEXT NOT NULL,
    family           TEXT NOT NULL,
    client_key       TEXT NOT NULL,
    request_digest   TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('pending','done','tombstone')),
    run_id           TEXT NOT NULL DEFAULT '',
    run_kind         TEXT NOT NULL DEFAULT '',
    response_json    JSONB,
    tombstone_state  TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    done_at          TIMESTAMPTZ,
    UNIQUE (lineage, principal_id, family, client_key)
);

-- DEFERRABLE INITIALLY IMMEDIATE FK allows qm_authority to atomically insert a
-- pre-closed task (e.g. import_legacy_closed) and its close_proof in one tx
-- while still validating every FK before COMMIT.
CREATE TABLE IF NOT EXISTS qm_auth.close_proofs (
    id                     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id                TEXT NOT NULL REFERENCES qm_core.tasks(id) DEFERRABLE INITIALLY IMMEDIATE,
    task_incarnation       INTEGER NOT NULL CHECK (task_incarnation >= 1),
    close_mode             TEXT NOT NULL
                           CHECK (close_mode IN (
                               'direct_local_operator',
                               'standalone_verifier_cli',
                               'helper_cleanup',
                               'import_legacy_closed'
                           )),
    eval_state             TEXT NOT NULL,
    commit_pos             BIGINT NOT NULL CHECK (commit_pos >= 0),
    fence_term             BIGINT NOT NULL CHECK (fence_term >= 0),
    criteria_rev           INTEGER NOT NULL DEFAULT 0,
    criteria_digest        TEXT NOT NULL DEFAULT '',
    verifier_status        TEXT NOT NULL DEFAULT 'not_run' CHECK (verifier_status IN ('pass','fail','not_run')),
    helper_artifact_sha256 TEXT NOT NULL DEFAULT '',
    proof_json             JSONB NOT NULL,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_auth_close_proofs_task
    ON qm_auth.close_proofs (task_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_auth_close_proofs_task_incarnation
    ON qm_auth.close_proofs (task_id, task_incarnation);

CREATE TABLE IF NOT EXISTS qm_auth.verifier_verdicts (
    verdict_id              TEXT PRIMARY KEY,
    task_id                 TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation        INTEGER NOT NULL CHECK (task_incarnation >= 1),
    round                   INTEGER NOT NULL,
    outcome                 TEXT NOT NULL CHECK (outcome IN ('pass','fail','not_run')),
    backend                 TEXT NOT NULL,
    evidence_bundle_digest  TEXT NOT NULL,
    verifier_context_digest TEXT NOT NULL,
    verdict_json            JSONB NOT NULL,
    evaluated_at            TIMESTAMPTZ NOT NULL,
    freshness_until         TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_auth_verifier_verdicts_task
    ON qm_auth.verifier_verdicts (task_id, evaluated_at DESC);

CREATE TABLE IF NOT EXISTS qm_auth.audit_log (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    commit_pos  BIGINT NOT NULL CHECK (commit_pos >= 0),
    operation   TEXT NOT NULL,
    actor       TEXT NOT NULL,
    object_id   TEXT NOT NULL,
    outcome     TEXT NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_auth_audit_log_commit_pos
    ON qm_auth.audit_log (commit_pos, id);

CREATE TABLE IF NOT EXISTS qm_auth.outbox (
    outbox_id  TEXT PRIMARY KEY CHECK (outbox_id <> ''),
    sink       TEXT NOT NULL,
    object_id  TEXT NOT NULL,
    payload    TEXT NOT NULL,
    acked      BOOLEAN NOT NULL DEFAULT FALSE,
    acked_at   TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
