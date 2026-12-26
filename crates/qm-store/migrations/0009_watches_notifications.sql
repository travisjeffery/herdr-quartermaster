-- Migration 0009: Unified watch engine, routines, watch evaluations,
-- coalesced notification episodes, and W3C Web Push subscriptions.

-- =========================================================================
-- 1. Declarative watches & cron routines (`qm.watches`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.watches (
    watch_id              TEXT PRIMARY KEY CHECK (watch_id ~ '^wtc-[0-9a-f]{12}$'),
    label                 TEXT NOT NULL CHECK (label <> '' AND length(label) <= 256),
    probe_kind            TEXT NOT NULL CHECK (probe_kind IN (
                              'gh_pr','gh_run','gh_release','slack_thread',
                              'linear_issue','gmail_query','http','task_state','cron_routine'
                          )),
    probe_spec_json       JSONB NOT NULL,
    state                 TEXT NOT NULL CHECK (state IN (
                              'armed','evaluating','snoozed','triggered',
                              'cooling_down','expired','paused','canceled','failed_backoff'
                          )),
    on_trigger            TEXT NOT NULL DEFAULT 'wake_assistant'
                          CHECK (on_trigger IN ('notify_only','wake_assistant','wake_worker','dispatch_routine')),
    interval_secs         INTEGER NOT NULL DEFAULT 300 CHECK (interval_secs >= 30),
    max_triggers          INTEGER CHECK (max_triggers IS NULL OR max_triggers >= 1),
    trigger_count         INTEGER NOT NULL DEFAULT 0 CHECK (trigger_count >= 0),
    wake_window_json      JSONB, -- {"tz":"America/Toronto","start":"08:00","end":"22:00"}
    cursor_json           JSONB NOT NULL DEFAULT '{}'::jsonb,
    eval_fencing          BIGINT NOT NULL DEFAULT 0 CHECK (eval_fencing >= 0),
    consecutive_failures  INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    last_error            TEXT NOT NULL DEFAULT '',
    task_id               TEXT REFERENCES qm.tasks(id) ON DELETE SET NULL,
    source_turn_id        TEXT REFERENCES qm.desk_turns(turn_id) ON DELETE SET NULL,
    root_correlation_id   TEXT NOT NULL DEFAULT '',
    causal_depth          INTEGER NOT NULL DEFAULT 0 CHECK (causal_depth >= 0),
    next_check_at         TIMESTAMPTZ NOT NULL,
    snoozed_until         TIMESTAMPTZ,
    expires_at            TIMESTAMPTZ,
    last_checked_at       TIMESTAMPTZ,
    last_triggered_at     TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Atomic max_triggers guard at SQL level.
    CHECK (max_triggers IS NULL OR trigger_count <= max_triggers)
);

CREATE INDEX IF NOT EXISTS idx_qm_watches_due
    ON qm.watches (next_check_at ASC)
    WHERE state IN ('armed', 'cooling_down', 'failed_backoff');

CREATE INDEX IF NOT EXISTS idx_qm_watches_snoozed
    ON qm.watches (snoozed_until ASC)
    WHERE state = 'snoozed';

CREATE INDEX IF NOT EXISTS idx_qm_watches_expiry
    ON qm.watches (expires_at ASC)
    WHERE expires_at IS NOT NULL AND state IN ('armed','cooling_down','snoozed','failed_backoff');

CREATE INDEX IF NOT EXISTS idx_qm_watches_task
    ON qm.watches (task_id)
    WHERE task_id IS NOT NULL AND state NOT IN ('triggered', 'expired', 'canceled');

-- =========================================================================
-- 2. Watch evaluation receipts & audit history (`qm.watch_evaluations`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.watch_evaluations (
    eval_id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    watch_id           TEXT NOT NULL REFERENCES qm.watches(watch_id) ON DELETE CASCADE,
    outcome            TEXT NOT NULL CHECK (outcome IN ('not_met','triggered','snoozed','error','expired')),
    evidence_json      JSONB NOT NULL DEFAULT '{}'::jsonb,
    artifact_id        TEXT REFERENCES qm.evidence_artifacts(artifact_id),
    trigger_event_id   TEXT,
    duration_ms        INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    evaluated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_qm_watch_evaluations_watch_time
    ON qm.watch_evaluations (watch_id, evaluated_at DESC, eval_id DESC);

-- =========================================================================
-- 3. Coalesced notification episodes (`qm.notification_episodes`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.notification_episodes (
    episode_id         TEXT PRIMARY KEY CHECK (episode_id ~ '^ntf-[0-9a-f]{12}$'),
    dedupe_key         TEXT NOT NULL CHECK (dedupe_key <> '' AND length(dedupe_key) <= 256),
    category           TEXT NOT NULL CHECK (category IN ('approval','needs_you','problem','watch','done')),
    urgency            TEXT NOT NULL CHECK (urgency IN ('critical','normal','low')),
    state              TEXT NOT NULL CHECK (state IN (
                           'detected','held_quiet','attempting','submitted','failed','unknown','superseded','canceled'
                       )),
    title              TEXT NOT NULL CHECK (title <> '' AND length(title) <= 256),
    body               TEXT NOT NULL DEFAULT '',
    click_path         TEXT NOT NULL DEFAULT '/desk',
    attempts           INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_retry_at      TIMESTAMPTZ,
    source_event_id    TEXT,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_notification_active_dedupe
    ON qm.notification_episodes (dedupe_key)
    WHERE state IN ('detected', 'held_quiet', 'attempting', 'failed');

CREATE INDEX IF NOT EXISTS idx_qm_notification_due
    ON qm.notification_episodes (next_retry_at ASC)
    WHERE state IN ('detected', 'held_quiet', 'failed') AND next_retry_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_qm_notification_recent
    ON qm.notification_episodes (created_at DESC, episode_id DESC);

-- =========================================================================
-- 4. W3C Web Push subscriptions (`qm.push_subscriptions`)
-- =========================================================================
CREATE TABLE IF NOT EXISTS qm.push_subscriptions (
    sub_id             TEXT PRIMARY KEY CHECK (sub_id ~ '^psb-[0-9a-f]{12}$'),
    device_name        TEXT NOT NULL CHECK (device_name <> '' AND length(device_name) <= 128),
    endpoint           TEXT NOT NULL UNIQUE CHECK (endpoint <> ''),
    p256dh             TEXT NOT NULL CHECK (p256dh <> ''),
    auth_secret        TEXT NOT NULL CHECK (auth_secret <> ''),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_success_at    TIMESTAMPTZ
);
