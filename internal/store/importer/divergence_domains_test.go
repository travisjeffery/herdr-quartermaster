package importer_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
)

func TestDetectDivergenceMutateOneRowPerDomain(t *testing.T) {
	ctx := context.Background()

	type domainMutationCase struct {
		domain       string
		noiseDefault bool
		allowExtra   []string
		wantCreated  int
		wantUpdated  int
		wantDeleted  int
		mutate       func(t *testing.T, pool *pgxpool.Pool, now time.Time)
	}

	execSQL := func(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
		t.Helper()
		tag, err := pool.Exec(ctx, sql, args...)
		if err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
		if tag.RowsAffected() == 0 {
			t.Fatalf("mutation affected 0 rows: %s", sql)
		}
	}

	cases := []domainMutationCase{
		// Core task graph & memories
		{
			domain:      "tasks",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.tasks SET title = 'mutated-title' WHERE id = (SELECT min(id) FROM qm_core.tasks WHERE status <> 'closed')`)
			},
		},
		{
			domain:      "task_notes",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.task_notes (task_id, seq, actor, body, created_at)
					SELECT id, COALESCE((SELECT max(seq) FROM qm_core.task_notes WHERE task_id = t.id), 0) + 1, 'op', 'post-cutover note', $1
					FROM qm_core.tasks t ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "task_labels",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.task_labels (task_id, label, created_at)
					SELECT id, 'post-cutover-label', $1 FROM qm_core.tasks ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "task_dependencies",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.task_dependencies (task_id, depends_on_external, dep_type, created_at)
					SELECT id, 'external:example/repo#999', 'related', $1 FROM qm_core.tasks ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "memories",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.memories SET value = 'mutated-memory' WHERE key = (SELECT min(key) FROM qm_core.memories)`)
			},
		},

		// Events & event_log_meta
		{
			domain:      "events",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.events (event_id, lineage, epoch, kind, audience, audiences, run_id, actor, payload, created_at)
					SELECT 'evt-post', lineage, epoch, 'run.updated', 'desk', ARRAY['desk'], '', 'op', '{"kind":"run.updated"}'::jsonb, $1
					FROM qm_core.event_log_meta WHERE id = 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "event_log_meta",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.event_log_meta SET epoch = 'ep-reopen-mutated' WHERE id = 1`)
			},
		},

		// Delegations & jobs
		{
			domain:      "delegations",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.delegations SET summary = 'mutated-summary' WHERE id = (SELECT min(id) FROM qm_core.delegations)`)
			},
		},
		{
			domain:      "delegation_events",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.delegation_events (delegation_id, at, state, summary, by_actor)
					SELECT id, $1, 'running', 'post-cutover', 'op' FROM qm_core.delegations ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "jobs",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.jobs SET attempts = attempts + 1 WHERE id = (SELECT min(id) FROM qm_core.jobs)`)
			},
		},
		{
			domain:      "job_events",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.job_events (job_id, kind, payload, created_at)
					SELECT id, 'progress', '{"kind":"progress"}'::jsonb, $1 FROM qm_core.jobs ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "job_answer_claims",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.job_answer_claims SET hash = hash || '-mut' WHERE claim_digest = (SELECT min(claim_digest) FROM qm_core.job_answer_claims)`)
			},
		},
		{
			domain:      "task_holds",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.task_holds SET reason = 'mutated-hold' WHERE task_id = (SELECT min(task_id) FROM qm_core.task_holds)`)
			},
		},
		{
			domain:      "idempotency_keys",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.idempotency_keys SET object_id = object_id || '-mut' WHERE (family, client_key) = (SELECT family, client_key FROM qm_core.idempotency_keys ORDER BY family, client_key LIMIT 1)`)
			},
		},

		// Outbox
		{
			domain:      "outbox_messages",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `UPDATE qm_core.outbox_messages SET delivered_at = $1 WHERE id = (SELECT min(id) FROM qm_core.outbox_messages)`, now.Add(time.Minute))
			},
		},
		{
			domain:      "outbox_channel_cursors",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.outbox_channel_cursors SET cursor = cursor || '-mut' WHERE channel = (SELECT min(channel) FROM qm_core.outbox_channel_cursors)`)
			},
		},
		{
			domain:      "outbox_ledger_entries",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.outbox_ledger_entries SET day_count = day_count + 1 WHERE (channel, item_id) = (SELECT channel, item_id FROM qm_core.outbox_ledger_entries ORDER BY channel, item_id LIMIT 1)`)
			},
		},

		// Review, verify, distill, friction
		{
			domain:      "review_loops",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.review_loops SET escalated_why = 'mutated' WHERE task_id = (SELECT min(task_id) FROM qm_core.review_loops)`)
			},
		},
		{
			domain:      "review_rounds",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.review_rounds SET summary = 'mutated-round' WHERE id = (SELECT min(id) FROM qm_core.review_rounds)`)
			},
		},
		{
			domain:      "verify_marks",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.verify_marks SET line = 'mutated-line' WHERE task_id = (SELECT min(task_id) FROM qm_core.verify_marks)`)
			},
		},
		{
			domain:      "verify_repos",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.verify_repos SET head_sha = 'ffffffffffffffffffffffffffffffffffffffff' WHERE repo_slug = (SELECT min(repo_slug) FROM qm_core.verify_repos)`)
			},
		},
		{
			domain:      "distill_proposals",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.distill_proposals SET occurrences = occurrences + 1 WHERE id = (SELECT min(id) FROM qm_core.distill_proposals)`)
			},
		},
		{
			domain:      "distill_scan_state",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `UPDATE qm_core.distill_scan_state SET last_scan_at = $1 WHERE id = 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "friction_reports",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.friction_reports (at, category, summary, fingerprint) VALUES ($1, 'tooling', 'post-cutover friction', 'fp-post')`, now.Add(time.Minute))
			},
		},

		// Inbox, desk, ticker
		{
			domain:      "inbox_items",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.inbox_items SET summary = 'mutated-inbox' WHERE id = (SELECT min(id) FROM qm_core.inbox_items)`)
			},
		},
		{
			domain:      "desk_events",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.desk_events SET kind = kind || '_mut' WHERE id = (SELECT min(id) FROM qm_core.desk_events)`)
			},
		},
		{
			domain:      "desk_escalations",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.desk_escalations SET version = version + 1 WHERE id = 1`)
			},
		},
		{
			domain:      "desk_cursors",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.desk_cursors SET last_unix_nano = last_unix_nano + 1 WHERE id = 1`)
			},
		},
		{
			domain:       "ticker_heartbeat",
			noiseDefault: true,
			wantUpdated:  1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `UPDATE qm_core.ticker_meta SET last_tick = $1 WHERE id = 1`, now.Add(2*time.Minute))
			},
		},
		{
			domain:      "ticker_state",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.ticker_meta SET state_json = jsonb_set(state_json, '{login}', '"mutated-login"'::jsonb) WHERE id = 1`)
			},
		},
		{
			domain:      "ticker_snapshots",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.ticker_snapshots SET snapshot_json = jsonb_set(snapshot_json, '{agent_status}', '"mutated"'::jsonb) WHERE task_id = (SELECT min(task_id) FROM qm_core.ticker_snapshots)`)
			},
		},

		// Autonomy
		{
			domain:      "autonomy_config",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.autonomy_config SET stopped = NOT stopped WHERE id = 1`)
			},
		},
		{
			domain:      "autonomy_leases",
			wantDeleted: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `DELETE FROM qm_core.autonomy_leases WHERE scope = (SELECT min(scope) FROM qm_core.autonomy_leases)`)
			},
		},
		{
			domain:      "autonomy_breakers",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.autonomy_breakers (scope, at, reason) VALUES ('post-breaker', $1, 'tripped')`, now.Add(time.Minute))
			},
		},

		// Journal, cards, milestones, worker messages, signals, leases
		{
			domain:      "journal_entries",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.journal_entries (at, kind, class, action, pass, text) VALUES ($1, 'auto', 2, 'push', true, 'post')`, now.Add(time.Minute))
			},
		},
		{
			domain:      "question_cards",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.question_cards SET details = 'mutated-details' WHERE task_id = (SELECT min(task_id) FROM qm_core.question_cards)`)
			},
		},
		{
			domain:      "task_milestones",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.task_milestones (task_id, version, phase, status, summary, at)
					SELECT id, 1, 'verified', 'ok', 'post-cutover milestone', $1 FROM qm_core.tasks ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "worker_messages",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.worker_messages SET state = 'delivered' WHERE id = (SELECT min(id) FROM qm_core.worker_messages)`)
			},
		},
		{
			domain:      "worker_message_events",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.worker_message_events (message_id, at, state, transport, reason, by_actor)
					SELECT id, $1, 'delivered', 'direct', 'post', 'op' FROM qm_core.worker_messages ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "signals",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.signals SET note = 'mutated-signal' WHERE id = (SELECT min(id) FROM qm_core.signals)`)
			},
		},
		{
			domain:      "resource_leases",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.resource_leases SET fencing = fencing + 1 WHERE resource = (SELECT min(resource) FROM qm_core.resource_leases)`)
			},
		},
		{
			domain:      "resource_lease_events",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.resource_lease_events (resource, at, event, lease_id, fencing, payload_json)
					SELECT resource, $1, 'renewed', lease_id, fencing + 1, '{"event":"renewed"}'::jsonb FROM qm_core.resource_leases ORDER BY resource ASC LIMIT 1`, now.Add(time.Minute))
			},
		},

		// Watches, timers, schedules, snoozes, source_health
		{
			domain:      "watches",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.watches SET status = 'paused' WHERE id = (SELECT min(id) FROM qm_core.watches)`)
			},
		},
		{
			domain:      "timers",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.timers SET reason = 'mutated-timer' WHERE id = (SELECT min(id) FROM qm_core.timers)`)
			},
		},
		{
			domain:      "schedule_runs",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.schedule_runs SET last_outcome = 'mutated' WHERE name = (SELECT min(name) FROM qm_core.schedule_runs)`)
			},
		},
		{
			domain:      "task_snoozes",
			wantDeleted: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `DELETE FROM qm_core.task_snoozes WHERE task_id = (SELECT min(task_id) FROM qm_core.task_snoozes)`)
			},
		},
		{
			domain:       "source_health",
			noiseDefault: true,
			wantUpdated:  1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.source_health SET consecutive_failures = consecutive_failures + 1 WHERE source = (SELECT min(source) FROM qm_core.source_health)`)
			},
		},

		// Plans, workflows, councils, tap nonces, singletons, layer2, restore barriers
		{
			domain:      "execution_plans",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.execution_plans SET source = 'mutated' WHERE digest = (SELECT min(digest) FROM qm_core.execution_plans)`)
			},
		},
		{
			domain:      "execution_plan_events",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.execution_plan_events (digest, at, kind, payload_json)
					SELECT digest, $1, 'checked', '{"kind":"checked"}'::jsonb FROM qm_core.execution_plans ORDER BY digest ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "workflows",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.workflows SET digest = digest || '-mut' WHERE id = (SELECT min(id) FROM qm_core.workflows)`)
			},
		},
		{
			domain:      "workflow_events",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.workflow_events (workflow_id, at, kind, payload_json)
					SELECT id, $1, 'step', '{"kind":"step"}'::jsonb FROM qm_core.workflows ORDER BY id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "councils",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.councils SET phase = 'mutated-phase' WHERE id = (SELECT min(id) FROM qm_core.councils)`)
			},
		},
		{
			domain:      "council_members",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.council_members SET status = status || '-mutated' WHERE (council_id, role) = (SELECT council_id, role FROM qm_core.council_members ORDER BY council_id, role LIMIT 1)`)
			},
		},
		{
			domain:      "tap_used_nonces",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.tap_used_nonces (nonce, expires_at, consumed_at) VALUES ('post-cutover-nonce', $1, $2)`, now.Add(15*time.Minute), now.Add(time.Minute))
			},
		},
		{
			domain:      "notify_deliveries",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.notify_deliveries SET version = version + 1 WHERE id = 1`)
			},
		},
		{
			domain:      "desktop_notifications",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.desktop_notifications SET version = version + 1 WHERE id = 1`)
			},
		},
		{
			domain:      "inbox_runner_state",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.inbox_runner_state SET version = version + 1 WHERE id = 1`)
			},
		},
		{
			domain:      "digest_state",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `UPDATE qm_core.digest_state SET at = $1 WHERE id = 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "layer2_decisions",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_core.layer2_decisions SET raised_count = raised_count + 1 WHERE hash = (SELECT min(hash) FROM qm_core.layer2_decisions)`)
			},
		},
		{
			domain:      "restore_barriers",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.restore_barriers (id, state, reason, observed_incarnation, original_conn_limit)
					VALUES ('rb-0123456789abcdef', 'fenced', 'operator_fence', '{"timeline_id":1}'::jsonb, -1)`)
			},
		},
		{
			domain:      "tap_nonce_windows",
			allowExtra:  []string{"restore_barriers"},
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_core.restore_barriers (id, state, reason, observed_incarnation, original_conn_limit)
					VALUES ('rb-fedcba9876543210', 'fenced', 'operator_fence', '{"timeline_id":1}'::jsonb, -1)`)
				execSQL(t, pool, `INSERT INTO qm_core.tap_nonce_windows (barrier_id, window_start, token_ttl)
					VALUES ('rb-fedcba9876543210', $1, interval '15 minutes')`, now.Add(time.Minute))
			},
		},

		// WaitAuthority tables (qm_auth.*)
		{
			domain:      "auth_installations",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.installations SET uncertainty_reason = 'mutated' WHERE installation_id = (SELECT min(installation_id) FROM qm_auth.installations)`)
			},
		},
		{
			domain:      "auth_commits",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_auth.commits (installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at)
					SELECT installation_id, commit_pos + 1, fence_term, state_root, 'sha256:post', 'post_op', $1
					FROM qm_auth.installations ORDER BY installation_id ASC LIMIT 1`, now.Add(time.Minute))
			},
		},
		{
			domain:      "auth_task_authority",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.task_authority SET consecutive_fails = consecutive_fails + 1 WHERE task_id = (SELECT min(task_id) FROM qm_auth.task_authority)`)
			},
		},
		{
			domain:      "auth_decisions",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.decisions SET disposition_hold_reason = 'mutated' WHERE (decision_id, rev) = (SELECT decision_id, rev FROM qm_auth.decisions ORDER BY decision_id, rev LIMIT 1)`)
			},
		},
		{
			domain:      "auth_receipts",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.receipts SET comment_present = NOT comment_present WHERE receipt_id = (SELECT min(receipt_id) FROM qm_auth.receipts)`)
			},
		},
		{
			domain:      "auth_targets",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.targets SET head_drifted = NOT head_drifted WHERE target_id = (SELECT min(target_id) FROM qm_auth.targets)`)
			},
		},
		{
			domain:      "auth_effect_slots",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.effect_slots SET invalid_reason = 'mutated' WHERE (target_id, slot_id) = (SELECT target_id, slot_id FROM qm_auth.effect_slots ORDER BY target_id, slot_id LIMIT 1)`)
			},
		},
		{
			domain:      "auth_used_child_instances",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `INSERT INTO qm_auth.used_child_instances (child_instance_id, slot_key) VALUES ('child-post-1', 'tgt-1/slot-post')`)
			},
		},
		{
			domain:      "auth_obligations",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.obligations SET evidence_requirement = 'mutated' WHERE obligation_id = (SELECT min(obligation_id) FROM qm_auth.obligations)`)
			},
		},
		{
			domain:      "auth_challenges",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.challenges SET operator_channel_id = operator_channel_id || '-mut' WHERE challenge_id = (SELECT min(challenge_id) FROM qm_auth.challenges)`)
			},
		},
		{
			domain:      "auth_submissions",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.submissions SET state = 'canceled' WHERE submission_id = (SELECT min(submission_id) FROM qm_auth.submissions)`)
			},
		},
		{
			domain:      "auth_deliveries",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.deliveries SET reconciliation_marker = 'mutated' WHERE delivery_id = (SELECT min(delivery_id) FROM qm_auth.deliveries)`)
			},
		},
		{
			domain:      "auth_cancellations",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.cancellations SET reason = 'mutated-cancel' WHERE cancel_id = (SELECT min(cancel_id) FROM qm_auth.cancellations)`)
			},
		},
		{
			domain:      "auth_idempotency_keys",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.idempotency_keys SET tombstone_state = 'mutated' WHERE key_hash = (SELECT min(key_hash) FROM qm_auth.idempotency_keys)`)
			},
		},
		{
			domain:      "auth_close_proofs",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `INSERT INTO qm_auth.close_proofs (task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term, verifier_status, proof_json)
					SELECT id, incarnation, 'direct_local_operator', 'human_evaluated', 1, 1, 'pass', '{"mode":"post"}'::jsonb
					FROM qm_core.tasks ORDER BY id ASC LIMIT 1`)
			},
		},
		{
			domain:      "auth_verifier_verdicts",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_auth.verifier_verdicts
					(verdict_id, task_id, task_incarnation, round, outcome, backend, evidence_bundle_digest, verifier_context_digest, verdict_json, evaluated_at, freshness_until)
					SELECT 'verd-post-1', id, incarnation, 1, 'pass', 'local', 'sha256:ev', 'sha256:ctx', '{"outcome":"pass"}'::jsonb, $1, $2
					FROM qm_core.tasks ORDER BY id ASC LIMIT 1`, now.Add(time.Minute), now.Add(time.Hour))
			},
		},
		{
			domain:      "auth_audit_log",
			wantCreated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, now time.Time) {
				execSQL(t, pool, `INSERT INTO qm_auth.audit_log (commit_pos, operation, actor, object_id, outcome, reason, recorded_at)
					VALUES (99, 'post_op', 'op', 'obj-1', 'ok', 'post', $1)`, now.Add(time.Minute))
			},
		},
		{
			domain:      "auth_outbox",
			wantUpdated: 1,
			mutate: func(t *testing.T, pool *pgxpool.Pool, _ time.Time) {
				execSQL(t, pool, `UPDATE qm_auth.outbox SET acked = NOT acked WHERE outbox_id = (SELECT min(outbox_id) FROM qm_auth.outbox)`)
			},
		},
	}

	// Guard: verify the test matrix covers 100% of all registered divergence domains.
	allDomains := importer.AllDivergenceDomains()
	seen := map[string]bool{}
	for _, tc := range cases {
		if seen[tc.domain] {
			t.Fatalf("duplicate test case for domain %q", tc.domain)
		}
		seen[tc.domain] = true
	}
	for _, d := range allDomains {
		if !seen[d] {
			t.Fatalf("missing per-domain mutation test case for domain %q", d)
		}
	}
	if len(cases) != len(allDomains) {
		t.Fatalf("mutation test cases = %d, registered domains = %d", len(cases), len(allDomains))
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.domain, func(t *testing.T) {
			fx := importFixtureForDivergence(t)
			tc.mutate(t, testCluster.adminDB.Pool(), fx.now)

			rep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
				FromBeads:    fx.beadsDir,
				FromState:    fx.stateDir,
				BeadsReader:  fx.reader,
				AllowDomains: tc.allowExtra,
			})
			if err != nil {
				t.Fatalf("DetectDivergence(%s): %v", tc.domain, err)
			}

			if tc.noiseDefault {
				if !rep.OK || rep.HasSubstantiveDrift || !rep.HasAllowlistedNoise {
					t.Fatalf("noise domain %s: expected OK=true + allowlisted noise only, got OK=%v sub=%v noise=%v",
						tc.domain, rep.OK, rep.Summary.SubstantiveDivergedNames, rep.Summary.AllowlistedDivergedNames)
				}
				if !slices.Equal(rep.Summary.AllowlistedDivergedNames, []string{tc.domain}) {
					t.Fatalf("noise domain %s: allowlisted names = %v, want [%s]", tc.domain, rep.Summary.AllowlistedDivergedNames, tc.domain)
				}
				got := rep.AllowlistedDomains[0]
				if got.CreatedCount != tc.wantCreated || got.UpdatedCount != tc.wantUpdated || got.DeletedCount != tc.wantDeleted {
					t.Fatalf("noise domain %s counts = +%d ~%d -%d, want +%d ~%d -%d",
						tc.domain, got.CreatedCount, got.UpdatedCount, got.DeletedCount,
						tc.wantCreated, tc.wantUpdated, tc.wantDeleted)
				}
				// Also verify NoDefaultAllowlist surfaces it as the sole substantive domain.
				strict, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
					FromBeads:          fx.beadsDir,
					FromState:          fx.stateDir,
					BeadsReader:        fx.reader,
					NoDefaultAllowlist: true,
				})
				if err != nil {
					t.Fatalf("DetectDivergence(%s, NoDefaultAllowlist): %v", tc.domain, err)
				}
				if strict.OK || !slices.Equal(strict.Summary.SubstantiveDivergedNames, []string{tc.domain}) {
					t.Fatalf("noise domain %s with NoDefaultAllowlist: OK=%v sub=%v, want [%s]",
						tc.domain, strict.OK, strict.Summary.SubstantiveDivergedNames, tc.domain)
				}
				return
			}

			if rep.OK || !rep.HasSubstantiveDrift {
				t.Fatalf("domain %s: expected substantive drift, got OK=%v sub=%v noise=%v",
					tc.domain, rep.OK, rep.Summary.SubstantiveDivergedNames, rep.Summary.AllowlistedDivergedNames)
			}
			if !slices.Equal(rep.Summary.SubstantiveDivergedNames, []string{tc.domain}) {
				t.Fatalf("domain %s: substantive diverged names = %v, want exactly [%s]",
					tc.domain, rep.Summary.SubstantiveDivergedNames, tc.domain)
			}
			got := rep.SubstantiveDomains[0]
			if got.CreatedCount != tc.wantCreated || got.UpdatedCount != tc.wantUpdated || got.DeletedCount != tc.wantDeleted {
				t.Fatalf("domain %s counts = +%d ~%d -%d, want +%d ~%d -%d",
					tc.domain, got.CreatedCount, got.UpdatedCount, got.DeletedCount,
					tc.wantCreated, tc.wantUpdated, tc.wantDeleted)
			}
		})
	}
}
