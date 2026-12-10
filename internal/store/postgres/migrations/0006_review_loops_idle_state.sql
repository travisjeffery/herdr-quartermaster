-- Allow empty pre-round marker state ('') on qm_core.review_loops so
-- ticker automated-gate skips and head notifications recorded before round 1
-- persist without violating review_loops_state_check.

ALTER TABLE qm_core.review_loops
    DROP CONSTRAINT IF EXISTS review_loops_state_check;

ALTER TABLE qm_core.review_loops
    ADD CONSTRAINT review_loops_state_check
    CHECK (state IN ('', 'pending', 'can_merge', 'changes_requested', 'escalated'));
