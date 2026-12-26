-- Migration 0010: Bi-temporal Memory Entity & Workstream Graph (Sprint 4)
-- Tables: qm.memory_nodes, qm.memory_edges, qm.memory_proposals.
-- Installs pg_trgm and its GIN trigram index when available on the cluster;
-- falls back cleanly to GIN tsvector + Rust trigram scoring if pg_trgm is absent.

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'pg_trgm') THEN
        CREATE EXTENSION IF NOT EXISTS pg_trgm;
    END IF;
END
$$;

CREATE TABLE IF NOT EXISTS qm.memory_nodes (
    node_id          TEXT PRIMARY KEY CHECK (node_id ~ '^mem-[0-9a-f]{12}$'),
    kind             TEXT NOT NULL CHECK (kind IN (
                         'preference','fact','person','project','repo',
                         'service','workstream','decision_precedent','playbook_note'
                     )),
    canonical_key    TEXT,
    summary          TEXT NOT NULL CHECK (summary <> '' AND length(summary) <= 280),
    body             TEXT NOT NULL DEFAULT '' CHECK (length(body) <= 4000),
    tags             TEXT[] NOT NULL DEFAULT '{}',
    status           TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','superseded','archived')),
    pinned           BOOLEAN NOT NULL DEFAULT FALSE,
    confidence       REAL NOT NULL DEFAULT 1.0 CHECK (confidence >= 0.0 AND confidence <= 1.0),
    valid_from       TIMESTAMPTZ NOT NULL DEFAULT now(),
    valid_until      TIMESTAMPTZ,
    source_event_id  TEXT,
    source_turn_id   TEXT REFERENCES qm.desk_turns(turn_id) ON DELETE SET NULL,
    created_by       TEXT NOT NULL DEFAULT 'operator' CHECK (created_by <> ''),
    source_untrusted BOOLEAN NOT NULL DEFAULT FALSE,
    access_count     BIGINT NOT NULL DEFAULT 0 CHECK (access_count >= 0),
    last_accessed_at TIMESTAMPTZ,
    search_tsv       TSVECTOR GENERATED ALWAYS AS (
                         setweight(to_tsvector('english', coalesce(canonical_key, '')), 'A') ||
                         setweight(to_tsvector('english', summary), 'A') ||
                         setweight(to_tsvector('english', body), 'B')
                     ) STORED,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_qm_memory_nodes_active_key
    ON qm.memory_nodes (canonical_key)
    WHERE canonical_key IS NOT NULL AND status = 'active';
CREATE INDEX IF NOT EXISTS idx_qm_memory_nodes_tsv
    ON qm.memory_nodes USING GIN (search_tsv);
CREATE INDEX IF NOT EXISTS idx_qm_memory_nodes_tags
    ON qm.memory_nodes USING GIN (tags);
CREATE INDEX IF NOT EXISTS idx_qm_memory_nodes_active_pinned
    ON qm.memory_nodes (pinned DESC, updated_at DESC)
    WHERE status = 'active';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm') THEN
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_qm_memory_nodes_summary_trgm ON qm.memory_nodes USING GIN (summary gin_trgm_ops)';
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_qm_memory_nodes_summary_trgm_gist ON qm.memory_nodes USING GIST (summary gist_trgm_ops)';
    END IF;
END
$$;

CREATE TABLE IF NOT EXISTS qm.memory_edges (
    src_node_id   TEXT NOT NULL REFERENCES qm.memory_nodes(node_id) ON DELETE CASCADE,
    dst_node_id   TEXT NOT NULL REFERENCES qm.memory_nodes(node_id) ON DELETE CASCADE,
    relation      TEXT NOT NULL CHECK (relation IN (
                      'relates_to','prefers','owns','applies_to',
                      'supersedes','contradicts','blocks_workstream','member_of'
                  )),
    weight        REAL NOT NULL DEFAULT 1.0 CHECK (weight > 0.0 AND weight <= 10.0),
    valid_until   TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (src_node_id, dst_node_id, relation),
    CHECK (src_node_id <> dst_node_id)
);

CREATE INDEX IF NOT EXISTS idx_qm_memory_edges_dst
    ON qm.memory_edges (dst_node_id, relation);
CREATE INDEX IF NOT EXISTS idx_qm_memory_edges_src
    ON qm.memory_edges (src_node_id, relation);

CREATE TABLE IF NOT EXISTS qm.memory_proposals (
    proposal_id      TEXT PRIMARY KEY CHECK (proposal_id ~ '^mpr-[0-9a-f]{12}$'),
    kind             TEXT NOT NULL CHECK (kind IN (
                         'preference','fact','person','project','repo',
                         'service','workstream','decision_precedent','playbook_note'
                     )),
    canonical_key    TEXT,
    summary          TEXT NOT NULL CHECK (summary <> '' AND length(summary) <= 280),
    body             TEXT NOT NULL DEFAULT '' CHECK (length(body) <= 4000),
    edges_json       JSONB NOT NULL DEFAULT '[]'::jsonb,
    supersedes_id    TEXT REFERENCES qm.memory_nodes(node_id) ON DELETE SET NULL,
    state            TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','approved','dismissed')),
    source_turn_id   TEXT REFERENCES qm.desk_turns(turn_id) ON DELETE SET NULL,
    source_untrusted BOOLEAN NOT NULL DEFAULT FALSE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_qm_memory_proposals_pending
    ON qm.memory_proposals (created_at ASC)
    WHERE state = 'pending';
