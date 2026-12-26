-- Migration 0007: Core assistant threads, idempotent inputs, turns,
-- render-only UI stream events, and disposable-session carry/foldback state.
-- Completed parallel-lane summaries live in qm.desk_carry.pending_foldbacks (JSONB).

CREATE TABLE IF NOT EXISTS qm.desk_threads (
    thread_id     TEXT PRIMARY KEY CHECK (thread_id ~ '^thr-[0-9a-f]{12}$'),
    title         TEXT NOT NULL DEFAULT 'Main',
    stream_id     TEXT NOT NULL CHECK (stream_id ~ '^str-[0-9a-f]{12}$'),
    runner_kind   TEXT NOT NULL DEFAULT 'agy' CHECK (runner_kind IN ('agy', 'pi')),
    model         TEXT NOT NULL DEFAULT '',
    lane_epoch    BIGINT NOT NULL DEFAULT 0 CHECK (lane_epoch >= 0),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS qm.desk_inputs (
    input_id            TEXT PRIMARY KEY CHECK (input_id <> '' AND length(input_id) <= 128),
    thread_id           TEXT NOT NULL REFERENCES qm.desk_threads(thread_id) ON DELETE CASCADE,
    client_id           TEXT NOT NULL DEFAULT '' CHECK (length(client_id) <= 128),
    source              TEXT NOT NULL CHECK (source IN ('operator', 'automated')),
    mode                TEXT NOT NULL DEFAULT 'normal' CHECK (mode IN ('normal', 'queue', 'parallel')),
    lane                TEXT NOT NULL DEFAULT 'main',
    state               TEXT NOT NULL CHECK (state IN (
                            'admitted','queued','steering','running',
                            'completed','canceled','uncertain','reconciled'
                        )),
    text_body           TEXT NOT NULL DEFAULT '' CHECK (length(text_body) <= 32000),
    payload_sha256      TEXT NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
    reply_to_json       JSONB,
    attachment_ids      JSONB NOT NULL DEFAULT '[]'::jsonb,
    turn_id             TEXT,
    causation_event_id  TEXT,
    root_correlation_id TEXT NOT NULL DEFAULT '',
    causal_depth        INTEGER NOT NULL DEFAULT 0 CHECK (causal_depth >= 0),
    reconcile_note      TEXT NOT NULL DEFAULT '',
    admitted_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at          TIMESTAMPTZ,
    ended_at            TIMESTAMPTZ,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_qm_desk_inputs_thread_state
    ON qm.desk_inputs (thread_id, state, admitted_at ASC);
CREATE INDEX IF NOT EXISTS idx_qm_desk_inputs_uncertain
    ON qm.desk_inputs (admitted_at ASC) WHERE state = 'uncertain';

CREATE TABLE IF NOT EXISTS qm.desk_turns (
    turn_id             TEXT PRIMARY KEY CHECK (turn_id ~ '^(trn|code)-[0-9a-f]{12}$'),
    thread_id           TEXT NOT NULL REFERENCES qm.desk_threads(thread_id) ON DELETE CASCADE,
    lane                TEXT NOT NULL DEFAULT 'main',
    lane_epoch          BIGINT NOT NULL CHECK (lane_epoch >= 1),
    runner_kind         TEXT NOT NULL CHECK (runner_kind IN ('agy', 'pi', 'fast_path')),
    model               TEXT NOT NULL DEFAULT '',
    runner_session_id   TEXT NOT NULL DEFAULT '',
    state               TEXT NOT NULL CHECK (state IN (
                            'assembling','streaming','tool_wait','settling',
                            'completed','aborted','uncertain'
                        )),
    assistant_text      TEXT NOT NULL DEFAULT '',
    tool_summary_json   JSONB NOT NULL DEFAULT '[]'::jsonb,
    causation_event_id  TEXT,
    root_correlation_id TEXT NOT NULL DEFAULT '',
    causal_depth        INTEGER NOT NULL DEFAULT 0 CHECK (causal_depth >= 0),
    input_tokens        BIGINT NOT NULL DEFAULT 0,
    output_tokens       BIGINT NOT NULL DEFAULT 0,
    started_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_at            TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_qm_desk_turns_thread_started
    ON qm.desk_turns (thread_id, started_at DESC);

CREATE TABLE IF NOT EXISTS qm.desk_stream_events (
    seq          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    stream_id    TEXT NOT NULL CHECK (stream_id ~ '^str-[0-9a-f]{12}$'),
    thread_id    TEXT NOT NULL REFERENCES qm.desk_threads(thread_id) ON DELETE CASCADE,
    kind         TEXT NOT NULL CHECK (kind IN (
                     'input_admitted','input_state','turn_start','turn_end',
                     'assistant_thinking_delta','assistant_text_delta','assistant_message',
                     'tool_start','tool_end','session_rotated','handoff_refs','daemon_notice'
                 )),
    lane         TEXT NOT NULL DEFAULT 'main',
    turn_id      TEXT,
    input_id     TEXT,
    payload_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_qm_desk_stream_events_stream_seq
    ON qm.desk_stream_events (stream_id, seq ASC);

CREATE TABLE IF NOT EXISTS qm.desk_carry (
    thread_id            TEXT PRIMARY KEY REFERENCES qm.desk_threads(thread_id) ON DELETE CASCADE,
    operator_exchanges   JSONB NOT NULL DEFAULT '[]'::jsonb,
    latest_automated     JSONB,
    pending_foldbacks    JSONB NOT NULL DEFAULT '[]'::jsonb,
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
