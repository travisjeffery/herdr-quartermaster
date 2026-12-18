-- Optional decision deadlines ([decisions] deadline_hours): when the
-- ticker acted on a decision's deadline and what it did, and whether the
-- operator canceled the deadline for it.
--
-- Executed under SET LOCAL ROLE qm_owner. A deadline fires at most once per
-- decision (deadline_fired_at stays set when a decision is withdrawn and
-- reopened). These columns change no state, so they raise no event.

ALTER TABLE qm_core.decisions
    ADD COLUMN IF NOT EXISTS deadline_fired_at    TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS deadline_outcome     TEXT NOT NULL DEFAULT '' CHECK (length(deadline_outcome) <= 500),
    ADD COLUMN IF NOT EXISTS deadline_canceled_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS deadline_canceled_by TEXT NOT NULL DEFAULT '' CHECK (length(deadline_canceled_by) <= 128);
