-- Decisions: one row per call waiting on the operator, with a stable ID and
-- a recorded outcome.
--
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by
-- qm_owner. The ticker reconciles the set of open decisions into this table
-- (new ones are inserted, ones that are gone without an answer are marked
-- withdrawn) and every answer path records who answered and how. The row is
-- a ledger of what was asked and what came of it; the task notes, the plan
-- journal and the proposal store remain the record of the work itself.
--
-- A decision's ID is derived from the installation, its kind, its task and
-- its subject, so a snapshot can name a decision before its row exists and
-- IDs do not change when the row is written.

CREATE TABLE IF NOT EXISTS qm_core.decisions (
    id           TEXT PRIMARY KEY CHECK (id ~ '^dec-[0-9a-f]{12}$'),
    kind         TEXT NOT NULL
                 CHECK (kind IN ('prompt','plan','critical','decide','proposal','run','question','merge','result')),
    task_id      TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    -- What the decision is about, beyond its task: a prompt or question
    -- hash, a plan digest, a proposal ID, a delegation ID, or a pull request
    -- URL and head commit.
    subject      TEXT NOT NULL DEFAULT '' CHECK (length(subject) <= 512),
    class        INTEGER NOT NULL DEFAULT -1 CHECK (class BETWEEN -1 AND 9),
    state        TEXT NOT NULL DEFAULT 'open'
                 CHECK (state IN ('open','answered','withdrawn','expired')),
    question     TEXT NOT NULL DEFAULT '' CHECK (length(question) <= 2000),
    answer       TEXT NOT NULL DEFAULT '' CHECK (length(answer) <= 2000),
    answered_by  TEXT NOT NULL DEFAULT '' CHECK (length(answered_by) <= 128),
    via          TEXT NOT NULL DEFAULT '' CHECK (length(via) <= 256),
    opened_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at  TIMESTAMPTZ,
    CHECK ((state = 'open') = (resolved_at IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_decisions_open
    ON qm_core.decisions (opened_at) WHERE state = 'open';
CREATE INDEX IF NOT EXISTS idx_decisions_task
    ON qm_core.decisions (task_id) WHERE task_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_decisions_resolved
    ON qm_core.decisions (resolved_at DESC) WHERE resolved_at IS NOT NULL;

-- decision.opened, decision.answered, decision.withdrawn and decision.expired
-- go to the event log in the transaction that changes the row, through the
-- appender of migration 0012. The trigger function is SECURITY DEFINER for
-- the reason given there (the appender is the owner's alone to call) and
-- follows the same rules: pg_temp last in search_path, every name qualified,
-- and its whole body in one exception block so that a failure to write an
-- event never fails the write to the ledger.
--
-- The data carries identifiers only: never the question or the answer text.
-- Its keys are chosen so that nothing reading decision.answered events as
-- answer receipts (a suspended worker's resume looks for receipt,
-- obligation, answer_text and ran_line) can take one for a receipt.
CREATE OR REPLACE FUNCTION qm_core.decision_event() RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    v_kind pg_catalog.text;
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.state IS NOT DISTINCT FROM NEW.state THEN
        RETURN NULL;
    END IF;
    v_kind := CASE NEW.state
        WHEN 'open' THEN 'decision.opened'
        WHEN 'answered' THEN 'decision.answered'
        WHEN 'withdrawn' THEN 'decision.withdrawn'
        WHEN 'expired' THEN 'decision.expired'
    END;
    IF v_kind IS NULL THEN
        RETURN NULL;
    END IF;
    PERFORM qm_core.append_operator_event(
        v_kind,
        NEW.task_id,
        pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object('bead', NEW.task_id, 'decision', NEW.id)),
        pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
            'decision', NEW.id,
            'decision_kind', NEW.kind,
            'class', NEW.class,
            'state', NEW.state,
            'by', NULLIF(qm_core.event_ident(NEW.answered_by), ''::pg_catalog.text)))
    );
    RETURN NULL;
EXCEPTION WHEN OTHERS THEN
    RAISE WARNING 'qm_core.decision_event dropped: % (SQLSTATE %)', SQLERRM, SQLSTATE;
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS trg_decisions_event ON qm_core.decisions;
CREATE CONSTRAINT TRIGGER trg_decisions_event
    AFTER INSERT OR UPDATE ON qm_core.decisions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION qm_core.decision_event();

REVOKE ALL ON qm_core.decisions FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.decision_event() FROM PUBLIC;

-- qm_app (the ticker, the web server, the coordinator's CLI) keeps the
-- ledger. Rows are never deleted. qm_worker has no part in it: a worker
-- neither answers a decision nor reads who did.
GRANT SELECT, INSERT, UPDATE ON qm_core.decisions TO qm_app;
GRANT SELECT ON qm_core.decisions TO qm_backup;
