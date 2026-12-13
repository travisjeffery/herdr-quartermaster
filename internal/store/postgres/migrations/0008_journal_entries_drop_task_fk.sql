-- Drop the tasks(id) foreign key on qm_core.journal_entries.task_id so the
-- append-only audit journal can record non-task subjects (such as
-- 'quartermaster-exec' for Layer 2 decision answers and unknown or deleted
-- task IDs from refused tap requests) without failing with a foreign-key
-- violation.

ALTER TABLE qm_core.journal_entries
    DROP CONSTRAINT IF EXISTS journal_entries_task_id_fkey;
