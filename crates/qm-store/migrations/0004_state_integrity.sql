-- Migration 0004: Structured review escalation reason and kind-specific
-- message state integrity constraints.
--
-- Eliminates magic-string prose matching against `escalated_why`
-- ("awaiting operator attestation") by adding a typed `escalation_reason`
-- column to `qm.review_loops`, and enforces kind-specific legal states on
-- `qm.messages` at the storage layer.

-- =========================================================================
-- 1. Structured escalation_reason on qm.review_loops
-- =========================================================================
ALTER TABLE qm.review_loops
    ADD COLUMN IF NOT EXISTS escalation_reason TEXT NOT NULL DEFAULT ''
    CHECK (escalation_reason IN ('', 'awaiting_attestation', 'max_rounds_reached', 'other'));

UPDATE qm.review_loops
SET escalation_reason = CASE
    WHEN state <> 'escalated' THEN ''
    WHEN btrim(escalated_why) = 'awaiting operator attestation' THEN 'awaiting_attestation'
    WHEN btrim(escalated_why) LIKE 'round cap%' THEN 'max_rounds_reached'
    ELSE 'other'
END
WHERE (state = 'escalated' AND escalation_reason = '')
   OR (state <> 'escalated' AND escalation_reason <> '');

ALTER TABLE qm.review_loops
    DROP CONSTRAINT IF EXISTS chk_qm_review_loops_escalation_reason;
ALTER TABLE qm.review_loops
    ADD CONSTRAINT chk_qm_review_loops_escalation_reason
    CHECK ((state = 'escalated') = (escalation_reason <> ''));

-- =========================================================================
-- 2. Kind-specific legal state constraints on qm.messages
-- =========================================================================
ALTER TABLE qm.messages
    DROP CONSTRAINT IF EXISTS chk_qm_messages_kind_state;
ALTER TABLE qm.messages
    ADD CONSTRAINT chk_qm_messages_kind_state
    CHECK (
        (kind = 'tell' AND state IN ('open', 'acknowledged', 'withdrawn'))
        OR (kind IN ('question', 'review_question', 'interface_proposal')
            AND state IN ('open', 'answered', 'defaulted', 'withdrawn'))
        OR (kind = 'broadcast' AND state IN ('open', 'withdrawn', 'expired'))
        OR (kind = 'file_claim' AND state IN ('granted', 'withdrawn', 'expired'))
        OR (kind = 'handoff' AND state IN ('open', 'picked_up', 'withdrawn', 'expired'))
    );
