-- Secret-safe text redaction helper and curated read-only views in qm_views.
-- Executed under SET LOCAL ROLE qm_owner so every function and view is owned
-- by qm_owner. Every view enforces security_barrier = true and runs with
-- security_invoker = false so qm_readonly can query curated projections
-- without holding USAGE or SELECT on any raw qm_core or qm_auth table.

-- ---------------------------------------------------------------------------
-- 1. Deterministic secret redaction helper (qm_core.redact_text)
-- ---------------------------------------------------------------------------

CREATE OR REPLACE FUNCTION qm_core.redact_text(raw TEXT) RETURNS TEXT
LANGUAGE plpgsql
IMMUTABLE
STRICT
PARALLEL SAFE
SET search_path = pg_catalog AS $$
DECLARE
    s TEXT := raw;
BEGIN
    IF s = '' THEN
        RETURN '';
    END IF;

    -- Strip ANSI CSI/OSC escape sequences and non-whitespace control/bidi chars
    -- while preserving line breaks (\n, \r) and tabs (\t).
    s := pg_catalog.regexp_replace(
        s,
        E'\x1b(\\[[0-9;?]*[ -/]*[@-~]|\\][^\x07\x1b]*(\x07|\x1b\\\\))',
        '',
        'g'
    );
    s := pg_catalog.regexp_replace(
        s,
        E'[\x01-\x08\x0b\x0c\x0e-\x1f\x7f\u200b-\u200f\u202a-\u202e\u2066-\u2069\ufeff]',
        '',
        'g'
    );

    -- Redact PEM private key blocks (multiline; dot matches newlines without 'n').
    -- Keep every quantifier non-greedy in the closed-block pass so POSIX ARE
    -- stops at the first END marker, then catch any unclosed trailing PEM block.
    s := pg_catalog.regexp_replace(
        s,
        '-----BEGIN [A-Z0-9 ]*?PRIVATE KEY[A-Z0-9 ]*?-----.*?-----END [A-Z0-9 ]*?PRIVATE KEY[A-Z0-9 ]*?-----',
        '[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        '-----BEGIN [A-Z0-9 ]*?PRIVATE KEY[A-Z0-9 ]*?-----.*$',
        '[redacted]',
        'gi'
    );

    -- Redact tap links, tap URLs/paths, and Tailnet addresses/DNS names.
    s := pg_catalog.regexp_replace(
        s,
        '\ytap(?:[[:space:]]+(?:link|links|url))?[[:space:]]*[:=][[:space:]]*(?:(?:https?|wss?|ftp)://|/(?:tap|tap-links|inbox(?:/(?:plan|distill))?)/)[^[:space:]<>"''`)\]]+',
        '[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        '(?:https?|wss?|ftp)://[^[:space:]<>"''`)\]]*/(?:tap|tap-links|inbox(?:/(?:plan|distill))?)(?:/[^[:space:]<>"''`)\]]*)?',
        '[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        '(?:https?|wss?)://\[fd7a:115c:a1e0:[^\]]*\][^[:space:]<>"''`)\]]*',
        '[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        '(^|[[:space:]])/(?:tap|tap-links|inbox/(?:plan|distill))/[^[:space:]<>"''`)\]]+',
        '\1[redacted]',
        'gin'
    );
    s := pg_catalog.regexp_replace(
        s,
        '\y100\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}:[0-9]+(?:/[^[:space:]<>"''`)\]]*)?',
        '[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        '\y[a-z0-9-]+(?:\.[a-z0-9-]+)*\.ts\.net(?::[0-9]+)?(?:/[^[:space:]<>"''`)\]]*)?',
        '[redacted]',
        'gi'
    );

    -- Redact credentialed connection strings, URL userinfo, and URL query strings.
    s := pg_catalog.regexp_replace(
        s,
        '\y[a-z][a-z0-9+.-]*://[^[:space:]/@]+:[^[:space:]/@]+@[^[:space:]<>"''`)\]]+',
        '[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        '(https?://)([^/[:space:]@]+)@',
        '\1[redacted]@',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        '(https?://[^[:space:]<>"''`)\?#]+)\?[^[:space:]<>"''`)#]+',
        '\1?[redacted]',
        'gi'
    );

    -- Redact Authorization/Cookie headers, Bearer/Basic credentials, and CLI flags.
    s := pg_catalog.regexp_replace(
        s,
        E'\\y((?:proxy-)?authorization["'']?[ \t]*[:=][ \t]*(?:(?:bearer|basic|token|apikey|api-key|digest|oauth)[ \t]+)?)(?:"[^"\r\n]*"|''[^''\r\n]*''|[^ \t\r\n,;''"]+)',
        '\1[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        E'\\y((?:set-)?cookie[ \t]*:[ \t]*)[^\r\n]+',
        '\1[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        E'\\y((?:bearer|basic)[ \t]+)(?:"[^"\r\n]*"|''[^''\r\n]*''|[^ \t\r\n,;''"]+)',
        '\1[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        E'(--(?:token|api[-_]?key|apikey|password|passwd|secret|auth[-_]?token|auth|cookie|credential|private[-_]?key)(?:[ \t]+|=))(?:"[^"\r\n]*"|''[^''\r\n]*''|[^ \t\r\n,;&]+)',
        '\1[redacted]',
        'gi'
    );
    s := pg_catalog.regexp_replace(
        s,
        E'(?:--user(?:=|[ \t]+)|-u[ \t]+)(?:"[^"\r\n]*:[^"\r\n]*"|''[^''\r\n]*:[^''\r\n]*''|[^ \t\r\n:"'']+:[^ \t\r\n,;&"'']+)',
        '[redacted]',
        'gi'
    );

    -- Redact known API token prefixes, JWTs, scoped AEAD cursors, and signed 2-part tokens.
    s := pg_catalog.regexp_replace(
        s,
        '\y(?:gh[pousr]_[A-Za-z0-9_]{4,}|github_pat_[A-Za-z0-9_]{4,}|lin_api_[A-Za-z0-9_-]{4,}|lin_oauth_[A-Za-z0-9_-]{4,}|xox[baprs]-[A-Za-z0-9-]{8,}|xoxe-[A-Za-z0-9-]+|xapp-[A-Za-z0-9-]+|sk-(?:ant-|proj-)?[A-Za-z0-9._-]{10,}|sk_(?:live|test)_[A-Za-z0-9]{12,}|(?:AKIA|ASIA)[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,}|ya29\.[A-Za-z0-9._-]{20,}|glpat-[A-Za-z0-9_-]{12,}|npm_[A-Za-z0-9]{12,}|pypi-[A-Za-z0-9_-]{12,}|hf_[A-Za-z0-9]{12,}|dop_v1_[A-Za-z0-9]{12,})\y',
        '[redacted]',
        'g'
    );
    s := pg_catalog.regexp_replace(
        s,
        '\yeyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]+\y',
        '[redacted]',
        'g'
    );
    s := pg_catalog.regexp_replace(
        s,
        '\ycur1\.[A-Za-z0-9_-]{16,}\y',
        '[redacted]',
        'g'
    );
    s := pg_catalog.regexp_replace(
        s,
        '\y[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{32,}\y',
        '[redacted]',
        'g'
    );

    -- Redact key-value secret assignments (line-scoped).
    s := pg_catalog.regexp_replace(
        s,
        E'\\y([A-Za-z0-9_.-]*(?:api[_-]?key|apikey|access[_-]?key|auth[_-]?token|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|session[_-]?id|password|passwd|secret|token|credential|signature|webhook|dsn)["'']?[ \t]*[:=][ \t]*)(?:"[^"\r\n]*"|''[^''\r\n]*''|[^ \t\r\n,;&"''}]+)',
        '\1[redacted]',
        'gi'
    );

    -- Collapse adjacent duplicate [redacted] placeholders on the same line.
    s := pg_catalog.regexp_replace(
        s,
        '\[redacted\](?:[ \t]+\[redacted\])+',
        '[redacted]',
        'g'
    );

    RETURN s;
END;
$$;

-- Allow curated views (evaluated with view-owner table access and caller
-- function execute checks) to call qm_core.redact_text without granting
-- qm_readonly USAGE on schema qm_core or SELECT on any qm_core table.
REVOKE ALL ON FUNCTION qm_core.redact_text(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION qm_core.redact_text(TEXT)
    TO qm_readonly, qm_app, qm_worker, qm_authority, qm_backup;

-- ---------------------------------------------------------------------------
-- 2. Curated secret-safe views (qm_views.*)
-- ---------------------------------------------------------------------------

CREATE OR REPLACE VIEW qm_views.tasks_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT t.id,
       qm_core.redact_text(t.title) AS title,
       t.status,
       t.priority,
       t.issue_type,
       t.bead_kind,
       t.assignee,
       t.parent_id,
       t.incarnation,
       t.defer_until,
       t.pinned,
       qm_core.redact_text(t.close_reason) AS close_reason,
       t.closed_at,
       t.created_at,
       t.updated_at,
       COALESCE(
           (SELECT pg_catalog.array_agg(l.label ORDER BY l.label)
            FROM qm_core.task_labels l
            WHERE l.task_id = t.id),
           '{}'::text[]
       ) AS labels
FROM qm_core.tasks t
WHERE NOT t.ephemeral
  AND NOT t.is_template;

CREATE OR REPLACE VIEW qm_views.task_notes_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT n.id,
       n.task_id,
       n.seq,
       n.actor,
       qm_core.redact_text(n.body) AS body_redacted,
       n.created_at
FROM qm_core.task_notes n;

CREATE OR REPLACE VIEW qm_views.task_dependencies_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT task_id,
       COALESCE(depends_on_task_id, depends_on_external) AS depends_on_id,
       (depends_on_external IS NOT NULL) AS is_external,
       dep_type,
       created_at
FROM qm_core.task_dependencies;

CREATE OR REPLACE VIEW qm_views.memories_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT key,
       qm_core.redact_text(value) AS value_redacted,
       updated_by,
       updated_at
FROM qm_core.memories;

CREATE OR REPLACE VIEW qm_views.runs_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT id,
       'delegation'::text AS run_kind,
       ''::text AS verb,
       task_id,
       ''::text AS target,
       state,
       terminal,
       canceled,
       created_by AS actor,
       qm_core.redact_text(summary) AS summary_redacted,
       created_at,
       updated_at,
       finished_at,
       EXTRACT(EPOCH FROM (COALESCE(finished_at, now()) - created_at))::bigint AS duration_seconds
FROM qm_core.delegations
UNION ALL
SELECT id,
       'job'::text AS run_kind,
       verb,
       task_id,
       target,
       state,
       terminal,
       canceled,
       COALESCE(request_json->>'by', '') AS actor,
       ''::text AS summary_redacted,
       created_at,
       updated_at,
       finished_at,
       EXTRACT(EPOCH FROM (COALESCE(finished_at, now()) - created_at))::bigint AS duration_seconds
FROM qm_core.jobs;

CREATE OR REPLACE VIEW qm_views.review_loops_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT task_id,
       reviewer_task_id,
       reviewer_role,
       state,
       current_round,
       max_rounds,
       last_head_sha,
       passed_head_sha,
       escalated_at,
       updated_at
FROM qm_core.review_loops;

CREATE OR REPLACE VIEW qm_views.review_rounds_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT task_id,
       round,
       head_sha,
       qm_core.redact_text(pr_url) AS pr_url,
       reviewer_role,
       verdict,
       CASE
           WHEN pg_catalog.jsonb_typeof(findings_json) = 'array'
           THEN pg_catalog.jsonb_array_length(findings_json)
           ELSE 0
       END AS finding_count,
       requested_at,
       verdict_at,
       EXTRACT(EPOCH FROM (verdict_at - requested_at))::bigint AS turnaround_seconds
FROM qm_core.review_rounds;

CREATE OR REPLACE VIEW qm_views.friction_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT id,
       at,
       category,
       qm_core.redact_text(summary) AS summary,
       qm_core.redact_text(detail) AS detail,
       qm_core.redact_text(tool) AS tool,
       task_id,
       role,
       source,
       fingerprint
FROM qm_core.friction_reports;

CREATE OR REPLACE VIEW qm_views.distill_proposals_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT id,
       kind,
       status,
       class,
       signal,
       normalized_key,
       qm_core.redact_text(summary) AS summary,
       occurrences,
       first_seen,
       last_seen,
       source_tasks,
       approved_at,
       applied_at,
       dismissed_at
FROM qm_core.distill_proposals;

CREATE OR REPLACE VIEW qm_views.journal_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT id,
       at,
       kind,
       task_id,
       class,
       action,
       amount,
       pass,
       qm_core.redact_text(text) AS text_redacted
FROM qm_core.journal_entries;

CREATE OR REPLACE VIEW qm_views.events_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT seq,
       kind,
       task_id,
       run_id,
       actor,
       created_at
FROM qm_core.events;

CREATE OR REPLACE VIEW qm_views.verify_marks_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT task_id,
       task_updated_at,
       main_head_sha,
       qm_core.redact_text(line) AS line,
       acted,
       rejected_count,
       full_at,
       checked_at
FROM qm_core.verify_marks;

CREATE OR REPLACE VIEW qm_views.source_health_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT source,
       state,
       last_ok_at,
       last_error_at,
       qm_core.redact_text(last_error) AS last_error,
       consecutive_failures,
       bookmark_frozen
FROM qm_core.source_health;

-- Coarse, non-sensitive authority posture only (zero nonces, zero challenges,
-- zero raw receipts, zero decision payloads).
CREATE OR REPLACE VIEW qm_views.authority_summary_v
WITH (security_barrier = true, security_invoker = false) AS
SELECT i.installation_id,
       i.mode,
       i.barrier_state,
       i.commit_pos,
       i.fence_term,
       i.continuity_proved,
       i.updated_at,
       (SELECT count(*) FROM qm_auth.decisions d WHERE d.state = 'open') AS open_decisions,
       (SELECT count(*) FROM qm_auth.obligations o WHERE o.state = 'pending') AS pending_obligations
FROM qm_auth.installations i;

-- ---------------------------------------------------------------------------
-- 3. Explicit least-privilege grants on qm_views (SELECT only, never PUBLIC)
-- ---------------------------------------------------------------------------

REVOKE ALL ON ALL TABLES IN SCHEMA qm_views FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA qm_views FROM qm_readonly, qm_app, qm_worker, qm_authority, qm_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA qm_views TO qm_readonly, qm_app, qm_worker, qm_authority, qm_backup;
