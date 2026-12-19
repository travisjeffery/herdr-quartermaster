-- Task names in the store schema (GitHub issue 434, step B3): the columns,
-- view columns, constraints and the one stored kind value that still carry
-- the old word, plus the event payloads the triggers build.
--
-- Executed under SET LOCAL ROLE qm_owner, which owns every object renamed
-- here. The whole migration is one transaction (applyOneMigration), so a
-- store is either at 14 with the old names or at 15 with the new ones.
--
-- This is the one step of the rename that cannot run beside an older build.
-- A column has one name, so a binary from before this migration fails its
-- task and delegation queries against a migrated store, and this build
-- fails the same queries against a store still at 14. Stop everything that
-- talks to the store, take a backup, install, run `quartermaster store
-- migrate`, then start everything again. Rolling back means restoring that
-- backup and the older binary together; there is no down migration, because
-- the rows written after the rename would have to go somewhere.
--
-- Nothing hashed moves. Backup parity hashes each row's composite text,
-- which carries values in column order and no column names, and a rename
-- changes neither. Plan, job and request digests hash JSON the Go code
-- builds, not column names (see internal/compatjson). The exceptions are
-- honest ones: schema_migrations gains this row, and a distill proposal
-- whose kind said harness_bead now says harness_task, so those two tables
-- digest differently after the migration than before it. A backup's parity
-- manifest is still checked against its own archive, which is what
-- restore-verify compares.
--
-- The JSON already stored keeps whatever key the build that wrote it used.
-- Event payloads, plan JSON and result JSON from before B2 still say "bead",
-- and their readers accept either spelling; rewriting them here would change
-- rows the event log calls append-only for no gain. What changes is what the
-- triggers write next: migrations 0012 and 0013 built their subject with the
-- old key, which B2 missed because its guard skips this directory, so task.*
-- and decision.* events went on naming their task the old way after every
-- Go writer had stopped.

-- 1. Columns. Grants, defaults, checks and indexes follow a renamed column
-- in PostgreSQL, so nothing has to be re-granted.
ALTER TABLE qm_core.tasks RENAME COLUMN bead_kind TO task_kind;
ALTER TABLE qm_core.delegations RENAME COLUMN beads TO tasks;
ALTER TABLE qm_core.delegation_events RENAME COLUMN beads TO tasks;
ALTER TABLE qm_core.store_import_runs RENAME COLUMN source_beads_fingerprint TO source_tasks_fingerprint;

-- 2. View columns. A view's output names are its own, so ready_tasks (SELECT
-- t.*) and tasks_v keep saying bead_kind until they are renamed here. The
-- check keeps this correct on a PostgreSQL that does propagate the name.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_attribute
                WHERE attrelid = 'qm_core.ready_tasks'::pg_catalog.regclass
                  AND attname = 'bead_kind' AND NOT attisdropped) THEN
        ALTER VIEW qm_core.ready_tasks RENAME COLUMN bead_kind TO task_kind;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_attribute
                WHERE attrelid = 'qm_views.tasks_v'::pg_catalog.regclass
                  AND attname = 'bead_kind' AND NOT attisdropped) THEN
        ALTER VIEW qm_views.tasks_v RENAME COLUMN bead_kind TO task_kind;
    END IF;
END
$$;

-- 3. Constraint names. PostgreSQL 18 catalogues NOT NULL constraints and
-- earlier versions do not, and the store supports 16+, so each rename runs
-- only where the constraint exists under that name.
DO $$
DECLARE
    r RECORD;
BEGIN
    FOR r IN
        SELECT * FROM (VALUES
            ('qm_core.tasks', 'tasks_bead_kind_check', 'tasks_task_kind_check'),
            ('qm_core.tasks', 'tasks_bead_kind_not_null', 'tasks_task_kind_not_null'),
            ('qm_core.delegations', 'delegations_beads_not_null', 'delegations_tasks_not_null'),
            ('qm_core.delegation_events', 'delegation_events_beads_not_null', 'delegation_events_tasks_not_null'),
            ('qm_core.store_import_runs', 'store_import_runs_source_beads_fingerprint_not_null', 'store_import_runs_source_tasks_fingerprint_not_null')
        ) AS v(tbl, old_name, new_name)
    LOOP
        IF EXISTS (SELECT 1 FROM pg_catalog.pg_constraint
                    WHERE conrelid = r.tbl::pg_catalog.regclass AND conname = r.old_name) THEN
            EXECUTE pg_catalog.format('ALTER TABLE %s RENAME CONSTRAINT %I TO %I',
                                      r.tbl, r.old_name, r.new_name);
        END IF;
    END LOOP;
END
$$;

-- 4. The one stored value. No live code writes distill proposals any more,
-- but the rows and their check constraint are still there, and a kind that
-- names a harness task should say so. UNIQUE (kind, normalized_key) cannot
-- collide: the old check never allowed the new spelling.
ALTER TABLE qm_core.distill_proposals DROP CONSTRAINT distill_proposals_kind_check;
UPDATE qm_core.distill_proposals SET kind = 'harness_task' WHERE kind = 'harness_bead';
ALTER TABLE qm_core.distill_proposals
    ADD CONSTRAINT distill_proposals_kind_check
    CHECK (kind IN ('memory','harness_task','verifier_allow','operator_pref'));

-- 5. What the triggers write next. These are migration 0012's
-- append_task_event and 0013's decision_event with the subject key renamed
-- and nothing else touched: same SECURITY DEFINER, same pg_temp-last
-- search_path, same qualified names, same exception guard. CREATE OR REPLACE
-- keeps the grants and the revocations both migrations set.
CREATE OR REPLACE FUNCTION qm_core.append_task_event(p_kind pg_catalog.text, p_task pg_catalog.text, p_data pg_catalog.jsonb)
RETURNS pg_catalog.void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    IF p_task IS NULL OR p_task = ''::pg_catalog.text
       OR NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = p_task) THEN
        RETURN;
    END IF;
    PERFORM qm_core.append_operator_event(p_kind, p_task, pg_catalog.jsonb_build_object('task', p_task), p_data);
END;
$$;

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
        pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object('task', NEW.task_id, 'decision', NEW.id)),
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
