-- Migration 0002: store-and-forward sibling messaging lite.
--
-- The store record IS the message: nothing exists only in a pane, no daemon
-- polls or delivers messages, and deadlines settle lazily on the next read or
-- write that touches either task.

CREATE TABLE IF NOT EXISTS qm.messages (
    id                 TEXT PRIMARY KEY CHECK (id ~ '^msg-[0-9a-f]{12}$'),
    kind               TEXT NOT NULL
                       CHECK (kind IN (
                           'tell',
                           'question',
                           'review_question',
                           'broadcast',
                           'file_claim',
                           'handoff',
                           'interface_proposal'
                       )),
    state              TEXT NOT NULL
                       CHECK (state IN (
                           'open',
                           'acknowledged',
                           'answered',
                           'defaulted',
                           'withdrawn',
                           'granted',
                           'picked_up',
                           'expired'
                       )),
    from_task_id       TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    from_actor         TEXT NOT NULL DEFAULT '' CHECK (length(from_actor) <= 128),
    to_task_id         TEXT NOT NULL REFERENCES qm.tasks(id) ON DELETE CASCADE,
    reply_to_id        TEXT REFERENCES qm.messages(id) ON DELETE SET NULL,
    body               TEXT NOT NULL CHECK (body <> '' AND length(body) <= 16000),
    default_action     TEXT NOT NULL DEFAULT '' CHECK (length(default_action) <= 2000),
    answer_body        TEXT NOT NULL DEFAULT '' CHECK (length(answer_body) <= 8000),
    answered_by        TEXT NOT NULL DEFAULT '' CHECK (length(answered_by) <= 128),
    answered_at        TIMESTAMPTZ,
    late_answer_body   TEXT NOT NULL DEFAULT '' CHECK (length(late_answer_body) <= 8000),
    late_answered_by   TEXT NOT NULL DEFAULT '' CHECK (length(late_answered_by) <= 128),
    late_answered_at   TIMESTAMPTZ,
    deadline_at        TIMESTAMPTZ,
    settled_at         TIMESTAMPTZ,
    picked_up_by_task  TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    picked_up_by_actor TEXT NOT NULL DEFAULT '' CHECK (length(picked_up_by_actor) <= 128),
    picked_up_at       TIMESTAMPTZ,
    lease_resource     TEXT NOT NULL DEFAULT '',
    lease_id           TEXT NOT NULL DEFAULT '',
    round_key          TEXT NOT NULL DEFAULT '',
    metadata           JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),

    CHECK (
        kind NOT IN ('question', 'review_question', 'interface_proposal')
        OR (default_action <> '' AND deadline_at IS NOT NULL)
    ),
    CHECK (state <> 'answered' OR answered_at IS NOT NULL),
    CHECK (state <> 'picked_up' OR picked_up_at IS NOT NULL)
);

CREATE INDEX IF NOT EXISTS idx_qm_messages_to_task
    ON qm.messages (to_task_id, state, created_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_qm_messages_from_task
    ON qm.messages (from_task_id, state, created_at DESC, id)
    WHERE from_task_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_qm_messages_kind_state
    ON qm.messages (kind, state, deadline_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_messages_review_round_uniq
    ON qm.messages (round_key)
    WHERE kind = 'review_question' AND round_key <> '';
