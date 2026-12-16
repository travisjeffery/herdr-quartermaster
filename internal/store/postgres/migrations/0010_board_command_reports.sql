-- Board command reports (profile board-report/1).
--
-- qm_auth.board_wait_heads holds the witness-sealed head of each armed Board
-- wait; qm_auth.board_report_challenges and qm_auth.board_reports hold the
-- one-use challenges and the immutable reports. record_json is the exact
-- authority record; the scalar columns must agree with it (checked on load).
--
-- While a head is active, its obligation pending and its paired choice open,
-- qm_core.board_wait_guard() refuses every non-authority write to the wait's
-- presentation inputs (title, status, incarnation, notes, question card). An
-- operator who needs to edit such a wait retires the head first; the obligation
-- version is then no longer reportable through the Board.
--
-- Nothing here enables reporting: without a storage-owner policy no head can
-- be armed, so the guard never fires.
--
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by qm_owner.

CREATE TABLE IF NOT EXISTS qm_auth.board_wait_heads (
    obligation_id      TEXT NOT NULL CHECK (obligation_id ~ '^obl-[0-9a-f]{12}$'),
    obligation_version INTEGER NOT NULL CHECK (obligation_version >= 1),
    task_id            TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation   INTEGER NOT NULL CHECK (task_incarnation >= 1),
    decision_id        TEXT NOT NULL,
    decision_rev       INTEGER NOT NULL CHECK (decision_rev >= 1),
    state              TEXT NOT NULL CHECK (state IN ('active', 'retired', 'reported')),
    wait_rev           BIGINT NOT NULL CHECK (wait_rev >= 1),
    import_source_key  TEXT,
    record_json        JSONB NOT NULL,
    PRIMARY KEY (obligation_id, obligation_version)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_board_wait_heads_import_source
    ON qm_auth.board_wait_heads (import_source_key) WHERE import_source_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_board_wait_heads_active_task
    ON qm_auth.board_wait_heads (task_id) WHERE state = 'active';

CREATE TABLE IF NOT EXISTS qm_auth.board_report_challenges (
    challenge_id       TEXT PRIMARY KEY CHECK (challenge_id ~ '^chg-[0-9a-f]{12}$'),
    obligation_id      TEXT NOT NULL,
    obligation_version INTEGER NOT NULL,
    spent              BOOLEAN NOT NULL DEFAULT FALSE,
    record_json        JSONB NOT NULL,
    FOREIGN KEY (obligation_id, obligation_version)
        REFERENCES qm_auth.board_wait_heads (obligation_id, obligation_version)
);

CREATE TABLE IF NOT EXISTS qm_auth.board_reports (
    obligation_id      TEXT NOT NULL,
    obligation_version INTEGER NOT NULL,
    challenge_id       TEXT NOT NULL UNIQUE REFERENCES qm_auth.board_report_challenges (challenge_id),
    record_json        JSONB NOT NULL,
    PRIMARY KEY (obligation_id, obligation_version),
    FOREIGN KEY (obligation_id, obligation_version)
        REFERENCES qm_auth.board_wait_heads (obligation_id, obligation_version)
);

-- Only the authority writes these tables. Reports are append-only.
REVOKE ALL ON qm_auth.board_wait_heads, qm_auth.board_report_challenges, qm_auth.board_reports FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON qm_auth.board_wait_heads, qm_auth.board_report_challenges TO qm_authority;
GRANT SELECT, INSERT ON qm_auth.board_reports TO qm_authority;
GRANT SELECT ON qm_auth.board_wait_heads, qm_auth.board_report_challenges, qm_auth.board_reports TO qm_backup;

-- Definer-rights lookup so writers without qm_auth access can be refused.
CREATE OR REPLACE FUNCTION qm_core.board_wait_guarded(p_task_id TEXT) RETURNS BOOLEAN
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog AS $$
    SELECT EXISTS (
        SELECT 1
        FROM qm_auth.board_wait_heads h
        JOIN qm_auth.obligations o
          ON o.obligation_id = h.obligation_id AND o.version = h.obligation_version
        JOIN qm_auth.decisions d
          ON d.decision_id = h.decision_id AND d.rev = h.decision_rev
        WHERE h.task_id = p_task_id
          AND h.state = 'active'
          AND o.state = 'pending'
          AND d.state = 'open'
    )
$$;
REVOKE ALL ON FUNCTION qm_core.board_wait_guarded(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION qm_core.board_wait_guarded(TEXT) TO qm_app, qm_worker, qm_authority;

CREATE OR REPLACE FUNCTION qm_core.board_wait_guard() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
DECLARE
    tid     TEXT;
    old_tid TEXT;
BEGIN
    IF current_user <> 'qm_authority' THEN
        IF TG_TABLE_NAME = 'tasks' THEN
            IF NEW.title IS DISTINCT FROM OLD.title
               OR NEW.status IS DISTINCT FROM OLD.status
               OR NEW.incarnation IS DISTINCT FROM OLD.incarnation THEN
                tid := OLD.id;
            END IF;
        ELSIF TG_OP = 'INSERT' THEN
            tid := NEW.task_id;
        ELSIF TG_OP = 'DELETE' THEN
            tid := OLD.task_id;
        ELSE
            tid := NEW.task_id;
            old_tid := OLD.task_id;
        END IF;
        IF (tid IS NOT NULL AND qm_core.board_wait_guarded(tid))
           OR (old_tid IS NOT NULL AND old_tid IS DISTINCT FROM tid AND qm_core.board_wait_guarded(old_tid)) THEN
            RAISE EXCEPTION 'board_wait: task % has an armed Board command wait; retire it before changing what the Board displays', COALESCE(tid, old_tid)
                USING ERRCODE = '42501';
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_tasks_board_wait_guard ON qm_core.tasks;
CREATE TRIGGER trg_tasks_board_wait_guard
    BEFORE UPDATE ON qm_core.tasks
    FOR EACH ROW EXECUTE FUNCTION qm_core.board_wait_guard();

DROP TRIGGER IF EXISTS trg_task_notes_board_wait_guard ON qm_core.task_notes;
CREATE TRIGGER trg_task_notes_board_wait_guard
    BEFORE INSERT OR UPDATE OR DELETE ON qm_core.task_notes
    FOR EACH ROW EXECUTE FUNCTION qm_core.board_wait_guard();

DROP TRIGGER IF EXISTS trg_question_cards_board_wait_guard ON qm_core.question_cards;
CREATE TRIGGER trg_question_cards_board_wait_guard
    BEFORE INSERT OR UPDATE OR DELETE ON qm_core.question_cards
    FOR EACH ROW EXECUTE FUNCTION qm_core.board_wait_guard();
