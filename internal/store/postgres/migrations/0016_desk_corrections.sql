-- What a desk turn needs to know about calls that are already settled: why
-- a decision came out the way it did, and the corrections the operator has
-- been asked to keep but has not approved yet.
--
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by
-- qm_owner.
--
-- decisions.reason is the words that came with an answer: the operator's
-- note on a choice, or their free text when that was the answer, the reason
-- a coordinator or a deadline gave for a routine one, and the reason a task
-- was closed under. It is sanitized to one line the way question and answer
-- already are, and it stays out of the event log for the reason given in
-- 0013: events carry identifiers, never what anybody wrote. Rows answered
-- before this migration keep an empty reason, because nobody recorded one.
--
-- memory_proposals holds a lesson somebody proposed and nobody has approved.
-- It is deliberately not qm_core.memories: a proposal reaches no worker's
-- prime and no memory search, and only an explicit accept, in one
-- transaction, writes the memory. Dropped proposals stay, so the same
-- correction is not proposed again in slightly different words.

ALTER TABLE qm_core.decisions
    ADD COLUMN IF NOT EXISTS reason TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 2000);

CREATE TABLE IF NOT EXISTS qm_core.memory_proposals (
    id          TEXT PRIMARY KEY CHECK (id ~ '^mp-[0-9a-z]+$'),
    key         TEXT NOT NULL CHECK (key <> '' AND length(key) <= 200),
    value       TEXT NOT NULL CHECK (value <> '' AND length(value) <= 8000),
    -- What the operator overrode or turned down, in a line: the context a
    -- later reader needs to judge the lesson, and nothing more.
    reason      TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 1000),
    status      TEXT NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending','accepted','dropped')),
    proposed_by TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at TIMESTAMPTZ,
    resolved_by TEXT NOT NULL DEFAULT '',
    CHECK ((status = 'pending') = (resolved_at IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_memory_proposals_pending
    ON qm_core.memory_proposals (created_at) WHERE status = 'pending';

REVOKE ALL ON qm_core.memory_proposals FROM PUBLIC;

-- The desk proposes as qm_worker, the same role the memory command already
-- writes memories as, and the operator's accept runs through that command
-- too. Rows are never deleted: a dropped proposal is what stops the same
-- correction coming back.
GRANT SELECT, INSERT, UPDATE ON qm_core.memory_proposals TO qm_app, qm_worker;
GRANT SELECT ON qm_core.memory_proposals TO qm_backup;
