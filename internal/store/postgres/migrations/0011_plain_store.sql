-- Plain store: drop the wait-authority layer (task close guard, row-level
-- security, the qm_auth custody schema and the restore/reopen barrier) and
-- grant the operational roles plain read/write access to qm_core.tasks.
--
-- Executed under SET LOCAL ROLE qm_owner, which owns every object dropped
-- here. The qm_authority role itself is retired outside this migration, on
-- the bootstrap connection (it needs CREATEROLE).
--
-- Every statement is idempotent so a cluster at any earlier migration can
-- apply it, and data in qm_core is untouched.

-- 1. Task lifecycle guard and row-level security.
DROP TRIGGER IF EXISTS trg_tasks_guard_lifecycle ON qm_core.tasks;
DROP FUNCTION IF EXISTS qm_core.guard_task_lifecycle();

DROP POLICY IF EXISTS tasks_owner_select ON qm_core.tasks;
DROP POLICY IF EXISTS tasks_worker_select ON qm_core.tasks;
DROP POLICY IF EXISTS tasks_worker_insert ON qm_core.tasks;
DROP POLICY IF EXISTS tasks_worker_update ON qm_core.tasks;
DROP POLICY IF EXISTS tasks_app_select ON qm_core.tasks;
DROP POLICY IF EXISTS tasks_app_insert ON qm_core.tasks;
DROP POLICY IF EXISTS tasks_app_update ON qm_core.tasks;
DROP POLICY IF EXISTS tasks_authority_all ON qm_core.tasks;
ALTER TABLE qm_core.tasks NO FORCE ROW LEVEL SECURITY;
ALTER TABLE qm_core.tasks DISABLE ROW LEVEL SECURITY;

-- 2. The custody schema and the view over it.
DROP VIEW IF EXISTS qm_views.authority_summary_v;
DROP SCHEMA IF EXISTS qm_auth CASCADE;

-- 3. The restore/reopen barrier.
DROP TRIGGER IF EXISTS trg_tap_nonce_restore_window ON qm_core.tap_used_nonces;
DROP FUNCTION IF EXISTS qm_core.reject_tap_nonce_in_restore_window();
DROP FUNCTION IF EXISTS qm_core.set_reopen_connection_limit(integer);
DROP FUNCTION IF EXISTS qm_core.live_store_incarnation();
DROP TABLE IF EXISTS qm_core.tap_nonce_windows;
DROP TABLE IF EXISTS qm_core.restore_barriers;
DROP TABLE IF EXISTS qm_core.store_incarnation;

-- 4. Plain task access for the operational roles: close and reopen are
-- ordinary updates now.
GRANT SELECT, INSERT, UPDATE ON qm_core.tasks TO qm_app, qm_worker;
