-- Restore/reopen barrier.
--
-- qm_core.store_incarnation binds the store to the PostgreSQL cluster
-- incarnation it was last released on: the cluster system identifier, the WAL
-- timeline, and the OID of the store_incarnation table itself. Crash recovery
-- keeps all three. A dump restore into a new cluster, a pg_restore that
-- recreates the tables, and archive recovery that ends on a new timeline each
-- change at least one, so writer roles refuse to connect until the explicit
-- reopen procedure verifies the restored data and rebinds.
--
-- qm_core.restore_barriers records every barrier; at most one is open.
-- qm_core.tap_nonce_windows rejects tap nonces whose token validity window
-- overlaps an uncovered restore interval.
--
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by qm_owner.

CREATE TABLE IF NOT EXISTS qm_core.store_incarnation (
    id                SMALLINT PRIMARY KEY CHECK (id = 1),
    system_identifier TEXT NOT NULL CHECK (system_identifier ~ '^[0-9]+$'),
    timeline_id       BIGINT NOT NULL CHECK (timeline_id >= 1),
    anchor_oid        BIGINT NOT NULL CHECK (anchor_oid > 0),
    barrier_id        TEXT NOT NULL DEFAULT '',
    bound_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The live incarnation of the connected database. pg_current_wal_lsn() fails
-- during recovery, so a standby never reports an incarnation.
CREATE OR REPLACE FUNCTION qm_core.live_store_incarnation()
RETURNS TABLE (system_identifier TEXT, timeline_id BIGINT, anchor_oid BIGINT)
LANGUAGE sql STABLE
SET search_path = pg_catalog AS $$
    SELECT s.system_identifier::text,
           ('x' || substr(pg_walfile_name(pg_current_wal_lsn()), 1, 8))::bit(32)::bigint,
           'qm_core.store_incarnation'::regclass::oid::bigint
    FROM pg_control_system() s
$$;

-- ALTER DATABASE is utility SQL and does not accept bind parameters. Bind
-- the limit to an integer and quote only the server's current database name.
-- Invoker rights: no role gains ALTER DATABASE from this function.
CREATE FUNCTION qm_core.set_reopen_connection_limit(n integer) RETURNS void
LANGUAGE plpgsql SECURITY INVOKER SET search_path = pg_catalog AS $$
BEGIN
    EXECUTE format('ALTER DATABASE %I CONNECTION LIMIT %s', current_database(), n);
END
$$;
REVOKE ALL ON FUNCTION qm_core.set_reopen_connection_limit(integer) FROM PUBLIC;

CREATE TABLE IF NOT EXISTS qm_core.restore_barriers (
    id                   TEXT PRIMARY KEY CHECK (id ~ '^rb-[0-9a-f]{16}$'),
    state                TEXT NOT NULL
                         CHECK (state IN ('fenced', 'refused', 'verified', 'released')),
    reason               TEXT NOT NULL
                         CHECK (reason IN ('operator_fence', 'incarnation_changed', 'incarnation_unbound')),
    detail               TEXT NOT NULL DEFAULT '',
    observed_incarnation JSONB NOT NULL,
    cap_stamp            TEXT NOT NULL DEFAULT '',
    original_conn_limit  INTEGER NOT NULL CHECK (original_conn_limit >= -1),
    bound_incarnation    JSONB,
    frontier_sha256      TEXT NOT NULL DEFAULT ''
                         CHECK (frontier_sha256 = '' OR frontier_sha256 ~ '^[0-9a-f]{64}$'),
    verify_report        JSONB,
    release_report       JSONB,
    opened_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    released_at          TIMESTAMPTZ,
    CHECK ((state = 'released') = (released_at IS NOT NULL)),
    CHECK (state <> 'released' OR (frontier_sha256 <> '' AND release_report IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_restore_barriers_one_open
    ON qm_core.restore_barriers ((true)) WHERE state <> 'released';

CREATE TABLE IF NOT EXISTS qm_core.tap_nonce_windows (
    barrier_id   TEXT PRIMARY KEY REFERENCES qm_core.restore_barriers(id),
    window_start TIMESTAMPTZ NOT NULL,
    -- NULL while release has not yet been observed committed: fail closed.
    window_end   TIMESTAMPTZ,
    token_ttl    INTERVAL NOT NULL CHECK (token_ttl > interval '0'),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (window_end >= window_start)
);

-- A tap token is valid over [expires_at - token_ttl, expires_at]. A nonce whose
-- validity overlaps an uncovered restore window may already have been spent in
-- the lost interval, so the insert is skipped and the consumer reports it as
-- already spent.
CREATE OR REPLACE FUNCTION qm_core.reject_tap_nonce_in_restore_window() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM qm_core.tap_nonce_windows w
        WHERE NEW.expires_at >= w.window_start
          AND (w.window_end IS NULL OR NEW.expires_at - w.token_ttl <= w.window_end)
    ) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END
$$;

DROP TRIGGER IF EXISTS trg_tap_nonce_restore_window ON qm_core.tap_used_nonces;
CREATE TRIGGER trg_tap_nonce_restore_window
    BEFORE INSERT ON qm_core.tap_used_nonces
    FOR EACH ROW EXECUTE FUNCTION qm_core.reject_tap_nonce_in_restore_window();

-- Writer roles read the binding and open barriers in their connect gate; only
-- the maintenance path (cluster admin) writes them.
REVOKE ALL ON qm_core.store_incarnation, qm_core.restore_barriers, qm_core.tap_nonce_windows
    FROM PUBLIC, qm_authority, qm_app, qm_worker, qm_readonly;
-- Gate clients need no frontier digests, hook reports or breaker scopes.
GRANT SELECT (id, system_identifier, timeline_id, anchor_oid) ON qm_core.store_incarnation TO qm_authority, qm_app, qm_worker;
GRANT SELECT (id, state, reason, opened_at) ON qm_core.restore_barriers TO qm_authority, qm_app, qm_worker;
GRANT SELECT ON qm_core.tap_nonce_windows TO qm_app;

REVOKE ALL ON FUNCTION qm_core.live_store_incarnation() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION qm_core.live_store_incarnation() TO qm_authority, qm_app, qm_worker, qm_backup;
REVOKE ALL ON FUNCTION qm_core.reject_tap_nonce_in_restore_window() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION qm_core.reject_tap_nonce_in_restore_window() TO qm_app;

-- Bootstrap only a new installation. An existing store without a prior
-- binding is ambiguous (it may be an older restore), so it stays unbound.
-- Never infer permission to reopen from the restored database alone.
INSERT INTO qm_core.store_incarnation (id, system_identifier, timeline_id, anchor_oid, barrier_id)
SELECT 1, i.system_identifier, i.timeline_id, i.anchor_oid, ''
FROM qm_core.live_store_incarnation() i
WHERE NOT EXISTS (SELECT 1 FROM qm_core.store_identity)
ON CONFLICT (id) DO NOTHING;
