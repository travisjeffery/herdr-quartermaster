-- Harness activity feed: one short, secret-free row per hook event that a
-- worker's harness (Claude Code, Codex, pi) reports through
-- `quartermaster activity emit`. Rows are telemetry, not authority: task_id
-- carries no foreign key (a hook may name a task this store never saw) and
-- rows older than the retention window are pruned by the ticker.
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by qm_owner.

CREATE TABLE IF NOT EXISTS qm_core.activity_events (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    task_id    TEXT CHECK (task_id IS NULL OR (task_id <> '' AND pg_catalog.length(task_id) <= 128)),
    pane       TEXT CHECK (pane IS NULL OR (pane <> '' AND pg_catalog.length(pane) <= 128)),
    session_id TEXT NOT NULL CHECK (session_id <> '' AND pg_catalog.length(session_id) <= 128),
    harness    TEXT NOT NULL CHECK (harness IN ('claude', 'codex', 'pi', 'other')),
    kind       TEXT NOT NULL CHECK (kind IN (
        'session_start', 'prompt', 'tool_start', 'tool_end',
        'waiting_on_user', 'stop', 'notification', 'session_end'
    )),
    tool       TEXT CHECK (tool IS NULL OR pg_catalog.length(tool) <= 128),
    summary    TEXT NOT NULL DEFAULT '' CHECK (pg_catalog.length(summary) <= 320),
    cwd        TEXT NOT NULL DEFAULT '' CHECK (pg_catalog.length(cwd) <= 1024)
);

CREATE INDEX IF NOT EXISTS idx_activity_events_at
    ON qm_core.activity_events (at);
CREATE INDEX IF NOT EXISTS idx_activity_events_session
    ON qm_core.activity_events (session_id, harness, id DESC);
CREATE INDEX IF NOT EXISTS idx_activity_events_task
    ON qm_core.activity_events (task_id, id DESC)
    WHERE task_id IS NOT NULL;

-- A wakeup only (never data): readers re-query the table.
CREATE OR REPLACE FUNCTION qm_core.notify_activity_event() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    PERFORM pg_catalog.pg_notify(
        'qm_activity',
        NEW.id::text || ':' || NEW.kind
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_activity_events_notify ON qm_core.activity_events;
CREATE TRIGGER trg_activity_events_notify
    AFTER INSERT ON qm_core.activity_events
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_activity_event();

REVOKE ALL ON qm_core.activity_events FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.notify_activity_event() FROM PUBLIC;

-- qm_app records and reads activity and prunes it past retention; a remote
-- worker (qm_worker) may only record and read it.
GRANT SELECT, INSERT, DELETE ON qm_core.activity_events TO qm_app;
GRANT SELECT, INSERT ON qm_core.activity_events TO qm_worker;
GRANT SELECT ON qm_core.activity_events TO qm_backup;
GRANT USAGE, SELECT ON SEQUENCE qm_core.activity_events_id_seq TO qm_app, qm_worker;
GRANT EXECUTE ON FUNCTION qm_core.notify_activity_event() TO qm_app, qm_worker;
