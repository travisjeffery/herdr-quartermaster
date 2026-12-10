-- Least-privilege role grants, Row-Level Security, and storage-layer task
-- lifecycle/close-guard trigger.
-- Executed under SET LOCAL ROLE qm_owner so all policies, triggers, and
-- default privileges are owned by qm_owner (never droppable by qm_worker/qm_app).

-- ---------------------------------------------------------------------------
-- 1. Defense-in-depth qm_owner-owned task lifecycle & close-guard trigger
-- ---------------------------------------------------------------------------

CREATE OR REPLACE FUNCTION qm_core.guard_task_lifecycle() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status = 'closed' THEN
            IF current_user <> 'qm_authority' THEN
                RAISE EXCEPTION 'wait_authority: direct closed insert forbidden for role %', current_user
                    USING ERRCODE = '42501';
            END IF;
            IF NEW.close_admissions <= 0 THEN
                RAISE EXCEPTION 'wait_authority: closed insert requires close_admissions > 0'
                    USING ERRCODE = '42501';
            END IF;
            IF NEW.closed_at IS NULL THEN
                RAISE EXCEPTION 'wait_authority: closed insert requires non-null closed_at'
                    USING ERRCODE = '42501';
            END IF;
            IF NOT EXISTS (
                SELECT 1
                FROM qm_auth.close_proofs p
                WHERE p.task_id = NEW.id
                  AND p.task_incarnation = NEW.incarnation
            ) THEN
                RAISE EXCEPTION 'wait_authority: missing close_proof for task % incarnation %', NEW.id, NEW.incarnation
                    USING ERRCODE = '42501';
            END IF;
        END IF;
        RETURN NEW;
    END IF;

    -- TG_OP = 'UPDATE'
    IF NEW.id <> OLD.id THEN
        RAISE EXCEPTION 'wait_authority: task id is immutable (% -> %)', OLD.id, NEW.id
            USING ERRCODE = '42501';
    END IF;
    IF NEW.incarnation < OLD.incarnation THEN
        RAISE EXCEPTION 'wait_authority: task % incarnation cannot decrease (% -> %)', NEW.id, OLD.incarnation, NEW.incarnation
            USING ERRCODE = '42501';
    END IF;
    IF NEW.incarnation <> OLD.incarnation AND current_user <> 'qm_authority' THEN
        RAISE EXCEPTION 'wait_authority: incarnation change on task % requires qm_authority', NEW.id
            USING ERRCODE = '42501';
    END IF;
    IF NEW.close_admissions < OLD.close_admissions THEN
        RAISE EXCEPTION 'wait_authority: task % close_admissions cannot decrease (% -> %)', NEW.id, OLD.close_admissions, NEW.close_admissions
            USING ERRCODE = '42501';
    END IF;
    IF NEW.close_admissions <> OLD.close_admissions AND current_user <> 'qm_authority' THEN
        RAISE EXCEPTION 'wait_authority: close_admissions change on task % requires qm_authority', NEW.id
            USING ERRCODE = '42501';
    END IF;

    IF NEW.status = 'closed' AND OLD.status IS DISTINCT FROM 'closed' THEN
        IF current_user <> 'qm_authority' THEN
            RAISE EXCEPTION 'wait_authority: direct non-closed -> closed transition forbidden for role %', current_user
                USING ERRCODE = '42501';
        END IF;
        IF NEW.close_admissions <= OLD.close_admissions THEN
            RAISE EXCEPTION 'wait_authority: close transition requires incremented close_admissions'
                USING ERRCODE = '42501';
        END IF;
        IF NEW.closed_at IS NULL THEN
            RAISE EXCEPTION 'wait_authority: close transition requires non-null closed_at'
                USING ERRCODE = '42501';
        END IF;
        IF NOT EXISTS (
            SELECT 1
            FROM qm_auth.close_proofs p
            WHERE p.task_id = NEW.id
              AND p.task_incarnation = NEW.incarnation
        ) THEN
            RAISE EXCEPTION 'wait_authority: missing close_proof for task % incarnation %', NEW.id, NEW.incarnation
                USING ERRCODE = '42501';
        END IF;
    ELSIF OLD.status = 'closed' AND NEW.status <> 'closed' THEN
        IF current_user <> 'qm_authority' THEN
            RAISE EXCEPTION 'wait_authority: reopen of closed task % requires qm_authority', NEW.id
                USING ERRCODE = '42501';
        END IF;
        -- Monotonically bump incarnation without double-incrementing if the caller
        -- already advanced it, and clear prior close metadata so old proofs can
        -- never authorize closing the reopened incarnation.
        IF NEW.incarnation <= OLD.incarnation THEN
            NEW.incarnation := OLD.incarnation + 1;
        END IF;
        NEW.closed_at := NULL;
        NEW.close_reason := '';
        NEW.last_close_eval_state := '';
    ELSIF OLD.status = 'closed' AND NEW.status = 'closed' THEN
        IF current_user <> 'qm_authority' THEN
            RAISE EXCEPTION 'wait_authority: updating closed task % requires qm_authority', NEW.id
                USING ERRCODE = '42501';
        END IF;
        IF NEW.incarnation <> OLD.incarnation THEN
            RAISE EXCEPTION 'wait_authority: cannot change incarnation while task % remains closed', NEW.id
                USING ERRCODE = '42501';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_tasks_guard_lifecycle ON qm_core.tasks;
CREATE TRIGGER trg_tasks_guard_lifecycle
    BEFORE INSERT OR UPDATE ON qm_core.tasks
    FOR EACH ROW EXECUTE FUNCTION qm_core.guard_task_lifecycle();

-- ---------------------------------------------------------------------------
-- 2. Row-Level Security on qm_core.tasks (FORCE RLS enabled)
-- ---------------------------------------------------------------------------

ALTER TABLE qm_core.tasks ENABLE ROW LEVEL SECURITY;
ALTER TABLE qm_core.tasks FORCE ROW LEVEL SECURITY;

-- qm_owner needs SELECT policy so qm_owner-owned views (qm_core.ready_tasks,
-- qm_views.*) remain readable under FORCE ROW LEVEL SECURITY.
DROP POLICY IF EXISTS tasks_owner_select ON qm_core.tasks;
CREATE POLICY tasks_owner_select ON qm_core.tasks
    FOR SELECT TO qm_owner USING (TRUE);

DROP POLICY IF EXISTS tasks_worker_select ON qm_core.tasks;
CREATE POLICY tasks_worker_select ON qm_core.tasks
    FOR SELECT TO qm_worker USING (TRUE);

DROP POLICY IF EXISTS tasks_worker_insert ON qm_core.tasks;
CREATE POLICY tasks_worker_insert ON qm_core.tasks
    FOR INSERT TO qm_worker
    WITH CHECK (status <> 'closed' AND close_admissions = 0 AND bead_kind = 'task');

-- Column-level privileges forbid qm_worker from touching close_admissions,
-- closed_at, close_reason, incarnation, or bead_kind; USING/WITH CHECK allow
-- updating active (including reopened) tasks while blocking closed rows.
DROP POLICY IF EXISTS tasks_worker_update ON qm_core.tasks;
CREATE POLICY tasks_worker_update ON qm_core.tasks
    FOR UPDATE TO qm_worker
    USING (status <> 'closed')
    WITH CHECK (status <> 'closed');

DROP POLICY IF EXISTS tasks_app_select ON qm_core.tasks;
CREATE POLICY tasks_app_select ON qm_core.tasks
    FOR SELECT TO qm_app USING (TRUE);

DROP POLICY IF EXISTS tasks_app_insert ON qm_core.tasks;
CREATE POLICY tasks_app_insert ON qm_core.tasks
    FOR INSERT TO qm_app
    WITH CHECK (status <> 'closed' AND close_admissions = 0);

DROP POLICY IF EXISTS tasks_app_update ON qm_core.tasks;
CREATE POLICY tasks_app_update ON qm_core.tasks
    FOR UPDATE TO qm_app
    USING (status <> 'closed')
    WITH CHECK (status <> 'closed');

DROP POLICY IF EXISTS tasks_authority_all ON qm_core.tasks;
CREATE POLICY tasks_authority_all ON qm_core.tasks
    FOR ALL TO qm_authority
    USING (TRUE)
    WITH CHECK (TRUE);

-- ---------------------------------------------------------------------------
-- 3. Schema, table, column, sequence, and function privileges
-- ---------------------------------------------------------------------------

REVOKE ALL ON SCHEMA qm_core, qm_auth, qm_views FROM PUBLIC;
REVOKE ALL ON SCHEMA qm_core, qm_auth, qm_views FROM qm_authority, qm_app, qm_worker, qm_backup, qm_readonly;
REVOKE ALL ON ALL TABLES IN SCHEMA qm_core, qm_auth, qm_views FROM PUBLIC, qm_authority, qm_app, qm_worker, qm_backup, qm_readonly;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA qm_core, qm_auth, qm_views FROM PUBLIC, qm_authority, qm_app, qm_worker, qm_backup, qm_readonly;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA qm_core, qm_auth, qm_views FROM PUBLIC, qm_authority, qm_app, qm_worker, qm_backup, qm_readonly;

-- qm_auth: exclusively qm_authority (read/write, no DELETE) + qm_backup (SELECT only).
GRANT USAGE ON SCHEMA qm_auth TO qm_authority, qm_backup;
GRANT SELECT, INSERT, UPDATE ON ALL TABLES IN SCHEMA qm_auth TO qm_authority;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA qm_auth TO qm_authority;
GRANT SELECT ON ALL TABLES IN SCHEMA qm_auth TO qm_backup;
GRANT SELECT ON ALL SEQUENCES IN SCHEMA qm_auth TO qm_backup;

-- qm_views: read-only surface accessible to qm_readonly and operational roles.
GRANT USAGE ON SCHEMA qm_views TO qm_readonly, qm_app, qm_worker, qm_authority, qm_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA qm_views TO qm_readonly, qm_app, qm_worker, qm_authority, qm_backup;

-- qm_core schema usage (explicitly denied to qm_readonly).
GRANT USAGE ON SCHEMA qm_core TO qm_authority, qm_app, qm_worker, qm_backup;

-- qm_backup: full read-only snapshot access across qm_core (with BYPASSRLS on role).
GRANT SELECT ON ALL TABLES IN SCHEMA qm_core TO qm_backup;
GRANT SELECT ON ALL SEQUENCES IN SCHEMA qm_core TO qm_backup;

-- qm_authority: reads qm_core, owns closed/reopen transitions on tasks (gated by trigger),
-- and may append notes/events/journal and maintain task labels/deps.
GRANT SELECT ON ALL TABLES IN SCHEMA qm_core TO qm_authority;
GRANT INSERT, UPDATE ON qm_core.tasks TO qm_authority;
GRANT INSERT ON qm_core.task_notes, qm_core.events, qm_core.journal_entries TO qm_authority;
GRANT INSERT, UPDATE, DELETE ON qm_core.task_labels, qm_core.task_dependencies TO qm_authority;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA qm_core TO qm_authority;

-- qm_app: operational coordinator/ticker/executor/board access; zero access to qm_auth,
-- zero DELETE on tasks, zero writes to close/authority columns or migration/identity metadata.
GRANT SELECT ON qm_core.store_identity, qm_core.schema_migrations, qm_core.store_import_runs, qm_core.ready_tasks TO qm_app;

GRANT SELECT ON qm_core.tasks TO qm_app;
GRANT INSERT (
    id, title, description, design, acceptance_criteria, status, priority,
    issue_type, bead_kind, assignee, parent_id, wait_gen, criteria_rev,
    criteria_digest, deliverable_digest, evidence_bundle_digest,
    verifier_context_digest, defer_until, pinned, ephemeral, is_template
) ON qm_core.tasks TO qm_app;
GRANT UPDATE (
    title, description, design, acceptance_criteria, status, priority,
    issue_type, assignee, parent_id, wait_gen, criteria_rev,
    criteria_digest, deliverable_digest, evidence_bundle_digest,
    verifier_context_digest, defer_until, pinned, updated_at
) ON qm_core.tasks TO qm_app;

-- Append-only logs for qm_app (SELECT + INSERT only).
GRANT SELECT, INSERT ON
    qm_core.task_notes,
    qm_core.events,
    qm_core.journal_entries,
    qm_core.friction_reports,
    qm_core.delegation_events,
    qm_core.job_events,
    qm_core.task_milestones,
    qm_core.worker_message_events,
    qm_core.signals,
    qm_core.resource_lease_events,
    qm_core.execution_plan_events,
    qm_core.workflow_events
TO qm_app;

-- Mutable operational tables for qm_app.
GRANT SELECT, INSERT, UPDATE, DELETE ON
    qm_core.task_labels,
    qm_core.task_dependencies,
    qm_core.memories,
    qm_core.event_log_meta,
    qm_core.delegations,
    qm_core.jobs,
    qm_core.job_answer_claims,
    qm_core.task_holds,
    qm_core.idempotency_keys,
    qm_core.outbox_messages,
    qm_core.outbox_channel_cursors,
    qm_core.outbox_ledger_entries,
    qm_core.review_loops,
    qm_core.review_rounds,
    qm_core.verify_marks,
    qm_core.verify_repos,
    qm_core.distill_proposals,
    qm_core.distill_scan_state,
    qm_core.inbox_items,
    qm_core.desk_events,
    qm_core.desk_escalations,
    qm_core.desk_cursors,
    qm_core.ticker_meta,
    qm_core.ticker_snapshots,
    qm_core.autonomy_config,
    qm_core.autonomy_leases,
    qm_core.autonomy_breakers,
    qm_core.question_cards,
    qm_core.worker_messages,
    qm_core.resource_leases,
    qm_core.watches,
    qm_core.timers,
    qm_core.schedule_runs,
    qm_core.task_snoozes,
    qm_core.source_health,
    qm_core.execution_plans,
    qm_core.workflows,
    qm_core.councils,
    qm_core.council_members,
    qm_core.tap_used_nonces,
    qm_core.notify_deliveries,
    qm_core.desktop_notifications,
    qm_core.inbox_runner_state,
    qm_core.digest_state,
    qm_core.layer2_decisions
TO qm_app;

GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA qm_core TO qm_app;

-- qm_worker: narrow task graph & worker-scoped operational writes only;
-- zero access to qm_auth, events, autonomy, outbox, tap nonces, or close columns.
GRANT SELECT ON qm_core.store_identity, qm_core.schema_migrations, qm_core.ready_tasks TO qm_worker;

GRANT SELECT ON qm_core.tasks TO qm_worker;
GRANT INSERT (
    id, title, description, design, acceptance_criteria, status, priority,
    issue_type, assignee, parent_id, defer_until
) ON qm_core.tasks TO qm_worker;
GRANT UPDATE (
    title, description, design, acceptance_criteria, status, priority,
    issue_type, assignee, parent_id, defer_until, updated_at
) ON qm_core.tasks TO qm_worker;

GRANT SELECT, INSERT ON
    qm_core.task_notes,
    qm_core.friction_reports,
    qm_core.signals,
    qm_core.resource_lease_events,
    qm_core.task_milestones
TO qm_worker;

GRANT SELECT, INSERT, DELETE ON
    qm_core.task_labels,
    qm_core.task_dependencies
TO qm_worker;

GRANT SELECT, INSERT, UPDATE ON
    qm_core.resource_leases
TO qm_worker;

GRANT SELECT, INSERT, UPDATE, DELETE ON
    qm_core.memories,
    qm_core.question_cards
TO qm_worker;

GRANT USAGE, SELECT ON SEQUENCE
    qm_core.task_notes_id_seq,
    qm_core.task_dependencies_id_seq,
    qm_core.friction_reports_id_seq,
    qm_core.signals_id_seq,
    qm_core.resource_lease_events_id_seq,
    qm_core.task_milestones_id_seq
TO qm_worker;

-- Explicit trigger function execute grants (denied to qm_readonly and qm_backup).
GRANT EXECUTE ON FUNCTION qm_core.guard_task_lifecycle() TO qm_authority, qm_app, qm_worker;
GRANT EXECUTE ON FUNCTION qm_core.notify_event_insert() TO qm_authority, qm_app;
GRANT EXECUTE ON FUNCTION qm_core.notify_ticker_task() TO qm_authority, qm_app, qm_worker;
GRANT EXECUTE ON FUNCTION qm_core.notify_ticker_job() TO qm_authority, qm_app;
GRANT EXECUTE ON FUNCTION qm_core.notify_ticker_delegation() TO qm_authority, qm_app;
GRANT EXECUTE ON FUNCTION qm_core.notify_ticker_outbox() TO qm_authority, qm_app;
GRANT EXECUTE ON FUNCTION qm_core.notify_ticker_signal() TO qm_authority, qm_app, qm_worker;
GRANT EXECUTE ON FUNCTION qm_core.notify_ticker_lease() TO qm_authority, qm_app, qm_worker;

-- Default privileges for future migrations run as qm_owner (e.g. curated views in qm_views).
ALTER DEFAULT PRIVILEGES FOR ROLE qm_owner IN SCHEMA qm_views
    GRANT SELECT ON TABLES TO qm_readonly, qm_app, qm_worker, qm_authority, qm_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE qm_owner IN SCHEMA qm_core
    GRANT SELECT ON TABLES TO qm_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE qm_owner IN SCHEMA qm_core
    GRANT SELECT ON SEQUENCES TO qm_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE qm_owner IN SCHEMA qm_auth
    GRANT SELECT ON TABLES TO qm_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE qm_owner IN SCHEMA qm_auth
    GRANT SELECT ON SEQUENCES TO qm_backup;
ALTER DEFAULT PRIVILEGES FOR ROLE qm_owner IN SCHEMA qm_auth
    GRANT SELECT, INSERT, UPDATE ON TABLES TO qm_authority;
ALTER DEFAULT PRIVILEGES FOR ROLE qm_owner IN SCHEMA qm_auth
    GRANT USAGE, SELECT ON SEQUENCES TO qm_authority;
