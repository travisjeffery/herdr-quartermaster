package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestTaskIDMatchesLegacyPrefix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		id     string
		prefix string
		want   bool
	}{
		{"simple match", "proj-abc12", "proj", true},
		{"simple child match", "proj-abc12.1", "proj", true},
		{"nested child match", "proj-abc12.1.23", "proj", true},
		{"numeric short id", "proj-01234", "proj", true},
		{"trailing dash in prefix normalized", "proj-abc12", "proj-", true},
		{"fallback t prefix rejected", "t-abc12", "proj", false},
		{"repo key prefix rejected", "infra-abc12", "proj", false},
		{"hyphenated extra segment rejected", "proj-infra-abc12", "proj", false},
		{"hyphenated extra segment child rejected", "proj-infra-abc12.1", "proj", false},
		{"case mismatch rejected", "PROJ-abc12", "proj", false},
		{"uppercase short id rejected", "proj-ABC12", "proj", false},
		{"hyphenated legacy prefix match", "my-proj-abc12", "my-proj", true},
		{"hyphenated legacy prefix child match", "my-proj-abc12.2", "my-proj", true},
		{"hyphenated legacy prefix extra segment rejected", "my-proj-sub-abc12", "my-proj", false},
		{"hyphenated legacy prefix truncated rejected", "my-abc12", "my-proj", false},
		{"case-sensitive custom prefix match", "MyProj-abc12", "MyProj", true},
		{"case-sensitive custom prefix mismatch", "myproj-abc12", "MyProj", false},
		{"empty short id rejected", "proj-", "proj", false},
		{"missing dash rejected", "proj", "proj", false},
		{"trailing dot rejected", "proj-abc12.", "proj", false},
		{"empty dot segment rejected", "proj-abc12..1", "proj", false},
		{"non-numeric child segment rejected", "proj-abc12.foo", "proj", false},
		{"empty id rejected", "", "proj", false},
		{"empty prefix rejected", "proj-abc12", "", false},
		{"dash-only prefix rejected", "proj-abc12", "---", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := TaskIDMatchesLegacyPrefix(tc.id, tc.prefix); got != tc.want {
				t.Fatalf("TaskIDMatchesLegacyPrefix(%q, %q) = %v, want %v", tc.id, tc.prefix, got, tc.want)
			}
		})
	}
}

func TestDiffAutonomySnapshots(t *testing.T) {
	t.Parallel()

	intPtr := func(v int) *int { return &v }
	t1 := time.Date(2026, 12, 13, 1, 2, 3, 456789000, time.UTC)
	t1Nano := t1.Add(42 * time.Nanosecond) // truncates to same microsecond
	t2 := t1.Add(5 * time.Minute)

	base := RollbackAutonomySnapshot{
		Level:   intPtr(5),
		Stopped: true,
		Leases: map[string]store.AutonomyLease{
			"":           {Level: 8, Until: t2, Prev: intPtr(5)},
			"proj-abc12": {Level: 8, Until: t2, Prev: intPtr(4)},
		},
		Breakers: map[string]store.AutonomyBreaker{
			"":           {At: t1, Reason: "global breaker"},
			"proj-abc12": {At: t1, Reason: "3 failed checks"},
		},
	}
	sameMicro := RollbackAutonomySnapshot{
		Level:   intPtr(5),
		Stopped: true,
		Leases: map[string]store.AutonomyLease{
			"":           {Level: 8, Until: t2, Prev: intPtr(5)},
			"proj-abc12": {Level: 8, Until: t2, Prev: intPtr(4)},
		},
		Breakers: map[string]store.AutonomyBreaker{
			"":           {At: t1Nano, Reason: "global breaker"},
			"proj-abc12": {At: t1Nano, Reason: "3 failed checks"},
		},
	}

	if diffs := DiffAutonomySnapshots(RollbackAutonomySnapshot{}, RollbackAutonomySnapshot{}); len(diffs) != 0 {
		t.Fatalf("empty snapshots should match, got %v", diffs)
	}
	if diffs := DiffAutonomySnapshots(base, sameMicro); len(diffs) != 0 {
		t.Fatalf("equal snapshots (microsecond-normalized) should match, got %v", diffs)
	}

	// Stop mismatch.
	other := base
	other.Stopped = false
	if diffs := DiffAutonomySnapshots(base, other); len(diffs) != 1 || !strings.Contains(diffs[0], "stopped:") {
		t.Fatalf("stopped diff = %v", diffs)
	}

	// Level mismatch (value vs unset).
	other = base
	other.Level = nil
	if diffs := DiffAutonomySnapshots(base, other); len(diffs) != 1 || !strings.Contains(diffs[0], "level:") {
		t.Fatalf("level diff = %v", diffs)
	}

	// Missing breaker in legacy.
	other = base
	other.Breakers = map[string]store.AutonomyBreaker{"": base.Breakers[""]}
	if diffs := DiffAutonomySnapshots(base, other); len(diffs) != 1 || !strings.Contains(diffs[0], "breaker proj-abc12: present in postgres") {
		t.Fatalf("breaker missing diff = %v", diffs)
	}

	// Differing lease prev.
	other = base
	other.Leases = map[string]store.AutonomyLease{
		"":           base.Leases[""],
		"proj-abc12": {Level: 8, Until: t2, Prev: nil},
	}
	if diffs := DiffAutonomySnapshots(base, other); len(diffs) != 1 || !strings.Contains(diffs[0], "lease proj-abc12:") {
		t.Fatalf("lease diff = %v", diffs)
	}
}

func TestRollbackSchemaTimestampCoverage(t *testing.T) {
	pg := startEphemeralPG(t, pgClusterOpts{})
	db := pg.migrateAndSeedIdentity(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	covered := map[string]bool{}
	for _, s := range rollbackCoreWriteTimestampSources {
		for _, c := range s.Cols {
			covered[s.Schema+"."+s.Table+"."+c] = true
		}
	}
	for _, s := range rollbackAuthWriteTimestampSources {
		for _, c := range s.Cols {
			covered[s.Schema+"."+s.Table+"."+c] = true
		}
	}

	// Explicit non-write timestamp columns: future deadlines/expirations, copied
	// task timestamps, and store metadata/barrier bookkeeping tables.
	nonWrite := map[string]bool{
		"qm_core.store_identity.created_at":                   true,
		"qm_core.schema_migrations.applied_at":                true,
		"qm_core.store_import_runs.started_at":                true,
		"qm_core.store_import_runs.completed_at":              true,
		"qm_core.store_incarnation.bound_at":                  true,
		"qm_core.restore_barriers.opened_at":                  true,
		"qm_core.restore_barriers.updated_at":                 true,
		"qm_core.restore_barriers.released_at":                true,
		"qm_core.tap_nonce_windows.window_start":              true,
		"qm_core.tap_nonce_windows.window_end":                true,
		"qm_core.tap_nonce_windows.created_at":                true,
		"qm_core.tasks.defer_until":                           true,
		"qm_core.delegations.deadline":                        true,
		"qm_core.verify_marks.task_updated_at":                true,
		"qm_core.autonomy_leases.until_at":                    true,
		"qm_core.signals.expires_at":                          true,
		"qm_core.resource_leases.expires_at":                  true,
		"qm_core.watches.next_check_at":                       true,
		"qm_core.timers.due_at":                               true,
		"qm_core.task_snoozes.until_at":                       true,
		"qm_core.task_snoozes.task_updated_at":                true,
		"qm_core.tap_used_nonces.expires_at":                  true,
		"qm_auth.installations.witness_time_high_water_floor": true,
		"qm_auth.decisions.expires_at":                        true,
		"qm_auth.decisions.absolute_use_until_cap":            true,
		"qm_auth.receipts.use_until":                          true,
		"qm_auth.effect_slots.use_until":                      true,
		"qm_auth.challenges.expires_at":                       true,
		"qm_auth.deliveries.not_after":                        true,
		"qm_auth.verifier_verdicts.freshness_until":           true,
	}

	rows, err := db.Pool().Query(ctx, `
		SELECT c.table_schema, c.table_name, c.column_name
		FROM information_schema.columns c
		JOIN information_schema.tables t
		  ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema IN ('qm_core', 'qm_auth')
		  AND t.table_type = 'BASE TABLE'
		  AND c.data_type = 'timestamp with time zone'
		ORDER BY 1, 2, 3`)
	if err != nil {
		t.Fatalf("query schema timestamp columns: %v", err)
	}
	defer rows.Close()

	var uncovered []string
	seen := map[string]bool{}
	for rows.Next() {
		var sch, tbl, col string
		if err := rows.Scan(&sch, &tbl, &col); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		key := sch + "." + tbl + "." + col
		seen[key] = true
		if !covered[key] && !nonWrite[key] {
			uncovered = append(uncovered, key)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate columns: %v", err)
	}
	if len(uncovered) > 0 {
		t.Fatalf("schema TIMESTAMPTZ columns missing from rollback write-timestamp tracking: %v", uncovered)
	}
	for key := range covered {
		if !seen[key] {
			t.Errorf("covered write-timestamp entry %q does not exist in schema", key)
		}
	}
}

func TestReadAutonomySnapshotAndRoleBoundaries(t *testing.T) {
	pg := startEphemeralPG(t, pgClusterOpts{})
	adminDB := pg.migrateAndSeedIdentity(t)
	appDB := pg.openRole(t, RoleApp)
	backupDB := pg.openRole(t, RoleBackup)
	roDB := pg.openRole(t, RoleReadOnly)
	workerDB := pg.openRole(t, RoleWorker)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ops := NewOpsStore(appDB, OperationalOptions{})
	lvl := 4
	prev := 5
	now := time.Now().UTC().Truncate(time.Microsecond)
	wantUntil := now.Add(2 * time.Hour)
	wantBreakerAt := now.Add(-20 * time.Minute)

	// Set stop latch before SaveAutonomy and insert a breaker directly to verify
	// ReadAutonomySnapshot reads breakers/leases even when updated_at = '-infinity'.
	if err := ops.SetAutonomyStopped(ctx, true, now.Add(-18*time.Minute)); err != nil {
		t.Fatalf("SetAutonomyStopped: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx,
		`INSERT INTO qm_core.autonomy_breakers (scope, at, reason) VALUES ('*', $1, 'early breaker')`,
		wantBreakerAt); err != nil {
		t.Fatalf("insert breaker before SaveAutonomy: %v", err)
	}
	earlySnap, err := ReadAutonomySnapshot(ctx, appDB)
	if err != nil {
		t.Fatalf("ReadAutonomySnapshot before SaveAutonomy: %v", err)
	}
	if !earlySnap.Stopped || earlySnap.HasSavedState || len(earlySnap.Breakers) != 1 || earlySnap.Breakers[""].Reason != "early breaker" {
		t.Fatalf("early ReadAutonomySnapshot = %+v, want stopped=true saved=false global breaker", earlySnap)
	}

	// Now save full autonomy posture with global + scoped leases and breakers.
	if err := ops.SaveAutonomy(ctx, store.AutonomyState{
		Level: &lvl,
		Leases: map[string]store.AutonomyLease{
			"":           {Level: 8, Until: wantUntil, Prev: &prev},
			"proj-abc12": {Level: 8, Until: wantUntil, Prev: &lvl},
		},
		Breakers: map[string]store.AutonomyBreaker{
			"":           {At: wantBreakerAt, Reason: "global breaker"},
			"proj-abc12": {At: wantBreakerAt, Reason: "3 failed checks"},
		},
	}); err != nil {
		t.Fatalf("SaveAutonomy: %v", err)
	}

	for _, pair := range []struct {
		name string
		db   *DB
	}{
		{"admin", adminDB},
		{"qm_app", appDB},
		{"qm_backup", backupDB},
	} {
		got, err := ReadAutonomySnapshot(ctx, pair.db)
		if err != nil {
			t.Fatalf("ReadAutonomySnapshot(%s): %v", pair.name, err)
		}
		if !got.HasConfig || !got.HasSavedState || !got.Stopped || got.Level == nil || *got.Level != lvl {
			t.Fatalf("ReadAutonomySnapshot(%s) header = %+v", pair.name, got)
		}
		if len(got.Leases) != 2 || got.Leases[""].Level != 8 || got.Leases["proj-abc12"].Level != 8 {
			t.Fatalf("ReadAutonomySnapshot(%s) leases = %+v", pair.name, got.Leases)
		}
		if len(got.Breakers) != 2 || got.Breakers[""].Reason != "global breaker" || got.Breakers["proj-abc12"].Reason != "3 failed checks" {
			t.Fatalf("ReadAutonomySnapshot(%s) breakers = %+v", pair.name, got.Breakers)
		}
	}

	// Least-privilege roles without autonomy SELECT must fail closed.
	for _, pair := range []struct {
		name string
		db   *DB
	}{
		{"qm_readonly", roDB},
		{"qm_worker", workerDB},
	} {
		if _, err := ReadAutonomySnapshot(ctx, pair.db); err == nil {
			t.Fatalf("ReadAutonomySnapshot(%s) unexpectedly succeeded", pair.name)
		}
		if _, err := InspectRollbackState(ctx, pair.db, RollbackInspectOptions{}); err == nil {
			t.Fatalf("InspectRollbackState(%s) unexpectedly succeeded", pair.name)
		}
	}
}

func TestInspectRollbackStateIsolatedCluster(t *testing.T) {
	pg := startEphemeralPG(t, pgClusterOpts{})
	adminDB := pg.migrateAndSeedIdentity(t)
	appDB := pg.openRole(t, RoleApp)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t0 := time.Now().UTC().Truncate(time.Microsecond)
	importTime := t0.Add(-30 * time.Minute)
	postTime := t0.Add(-20 * time.Minute)

	// Record a verified import run at importTime.
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.store_import_runs (
			source_beads_fingerprint, source_state_fingerprint,
			table_counts_json, parity_hashes_json, schema_epoch, verified, started_at, completed_at
		) VALUES ('b', 's', '{}'::jsonb, '{}'::jsonb, 1, true, $1, $2)`,
		importTime.Add(-time.Minute), importTime); err != nil {
		t.Fatalf("insert store_import_runs: %v", err)
	}

	// Pre-import task with foreign prefix should be ignored (created_at <= importTime).
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, created_at, updated_at)
		VALUES ('legacy-0001', 'Pre-import task', $1, $1)`, importTime.Add(-time.Hour)); err != nil {
		t.Fatalf("insert pre-import task: %v", err)
	}

	// PG-era tasks: one matching hyphenated legacy prefix, one matching child,
	// one fallback t-*, and one hyphenated non-legacy prefix my-proj-sub-*.
	for _, id := range []string{"my-proj-abc12", "my-proj-abc12.1", "t-xyz99", "my-proj-sub-def34"} {
		if _, err := adminDB.Pool().Exec(ctx, `
			INSERT INTO qm_core.tasks (id, title, created_at, updated_at)
			VALUES ($1, $2, $3, $3)`, id, "task "+id, postTime); err != nil {
			t.Fatalf("insert task %s: %v", id, err)
		}
	}

	// Jobs and delegations: one non-terminal of each + one terminal of each.
	reqJSON, _ := json.Marshal(map[string]any{"by": "operator"})
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.jobs (id, client_key, verb, target, task_id, request_json, state, terminal, created_at, updated_at)
		VALUES
		  ('job-live', 'k-live', 'STATUS', '', 'my-proj-abc12', $1, 'running', false, $2, $2),
		  ('job-done', 'k-done', 'STATUS', '', 'my-proj-abc12', $1, 'done', true, $2, $2)`,
		reqJSON, postTime); err != nil {
		t.Fatalf("insert jobs: %v", err)
	}
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.delegations (id, goal, task_id, created_by, state, terminal, created_at, updated_at)
		VALUES
		  ('dlg-live', 'active goal', 'my-proj-abc12', 'op', 'parked', false, $1, $1),
		  ('dlg-done', 'done goal', 'my-proj-abc12', 'op', 'done', true, $1, $1)`,
		postTime); err != nil {
		t.Fatalf("insert delegations: %v", err)
	}

	// Unexpired PG-era tap nonce consumed 5 minutes ago.
	nonceConsumed := t0.Add(-5 * time.Minute)
	nonceExpires := t0.Add(10 * time.Minute)
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tap_used_nonces (nonce, expires_at, consumed_at)
		VALUES ('nonce-recent', $1, $2)`, nonceExpires, nonceConsumed); err != nil {
		t.Fatalf("insert tap_used_nonces: %v", err)
	}

	// Event log row.
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.event_log_meta (id, lineage, epoch, floor_seq, updated_at)
		VALUES (1, 'lin-1', 'ep-1', 1, $1)`, postTime); err != nil {
		t.Fatalf("insert event_log_meta: %v", err)
	}
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.events (event_id, lineage, epoch, kind, payload, created_at)
		VALUES ('ev-1', 'lin-1', 'ep-1', 'task.created', '{}'::jsonb, $1)`, postTime); err != nil {
		t.Fatalf("insert events: %v", err)
	}

	// Inspect as both admin and qm_app.
	for _, pair := range []struct {
		name        string
		db          *DB
		wantCanAuth bool
	}{
		{"admin", adminDB, true},
		{"qm_app", appDB, false},
	} {
		snap, err := InspectRollbackState(ctx, pair.db, RollbackInspectOptions{
			Now:          func() time.Time { return t0 },
			LegacyPrefix: "my-proj",
		})
		if err != nil {
			t.Fatalf("InspectRollbackState(%s): %v", pair.name, err)
		}
		if snap.CanReadAuth != pair.wantCanAuth {
			t.Errorf("%s CanReadAuth = %v, want %v", pair.name, snap.CanReadAuth, pair.wantCanAuth)
		}
		if snap.CutoffSource != "latest_import_run" || snap.ImportCompletedAt == nil || !snap.ImportCompletedAt.Equal(importTime) {
			t.Errorf("%s cutoff = (%q, %v), want latest_import_run @ %v", pair.name, snap.CutoffSource, snap.ImportCompletedAt, importTime)
		}
		if len(snap.InFlightRuns) != 2 {
			t.Fatalf("%s InFlightRuns = %+v, want 2 (dlg-live, job-live)", pair.name, snap.InFlightRuns)
		}
		if snap.InFlightRuns[0].ID != "dlg-live" || snap.InFlightRuns[1].ID != "job-live" {
			t.Errorf("%s InFlightRuns IDs = %+v", pair.name, snap.InFlightRuns)
		}
		if snap.LastWriteAt == nil || !snap.LastWriteAt.Equal(nonceConsumed) || snap.LastWriteSource != "qm_core.tap_used_nonces" {
			t.Errorf("%s LastWrite = (%v, %q), want (%v, qm_core.tap_used_nonces)", pair.name, snap.LastWriteAt, snap.LastWriteSource, nonceConsumed)
		}
		if snap.ActiveTapNonceCount != 1 || snap.ActiveTapNonceMaxExp == nil || !snap.ActiveTapNonceMaxExp.Equal(nonceExpires) {
			t.Errorf("%s ActiveTapNonce = (%d, %v), want (1, %v)", pair.name, snap.ActiveTapNonceCount, snap.ActiveTapNonceMaxExp, nonceExpires)
		}
		if snap.EventMaxSeq != 1 || snap.EventEpoch != "ep-1" {
			t.Errorf("%s events = (max=%d epoch=%q), want (1, ep-1)", pair.name, snap.EventMaxSeq, snap.EventEpoch)
		}
		if snap.PGEraTaskCount != 4 {
			t.Errorf("%s PGEraTaskCount = %d, want 4", pair.name, snap.PGEraTaskCount)
		}
		if len(snap.MismatchedPrefixIDs) != 2 || snap.MismatchedPrefixIDs[0] != "my-proj-sub-def34" || snap.MismatchedPrefixIDs[1] != "t-xyz99" {
			t.Errorf("%s MismatchedPrefixIDs = %v, want [my-proj-sub-def34 t-xyz99]", pair.name, snap.MismatchedPrefixIDs)
		}
	}

	// Verify exact boundary equality (>=) on tap_used_nonces.expires_at matches
	// tap.go's now.After(exp) check: at now == expires_at the nonce is still active;
	// 1µs later it is expired.
	snapAtExp, err := InspectRollbackState(ctx, adminDB, RollbackInspectOptions{
		Now:          func() time.Time { return nonceExpires },
		LegacyPrefix: "my-proj",
	})
	if err != nil {
		t.Fatalf("InspectRollbackState at exact nonce expiry: %v", err)
	}
	if snapAtExp.ActiveTapNonceCount != 1 {
		t.Fatalf("ActiveTapNonceCount at exact expiry = %d, want 1", snapAtExp.ActiveTapNonceCount)
	}
	snapPastExp, err := InspectRollbackState(ctx, adminDB, RollbackInspectOptions{
		Now:          func() time.Time { return nonceExpires.Add(time.Microsecond) },
		LegacyPrefix: "my-proj",
	})
	if err != nil {
		t.Fatalf("InspectRollbackState past nonce expiry: %v", err)
	}
	if snapPastExp.ActiveTapNonceCount != 0 {
		t.Fatalf("ActiveTapNonceCount past expiry = %d, want 0", snapPastExp.ActiveTapNonceCount)
	}

	// Verify active restore tap-nonce window is surfaced too (open NULL window_end,
	// plus closed window_end exact boundary window_end + token_ttl >= now).
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.restore_barriers (id, state, reason, observed_incarnation, original_conn_limit)
		VALUES ('rb-0123456789abcdef', 'fenced', 'operator_fence', '{}'::jsonb, -1)`); err != nil {
		t.Fatalf("insert restore_barriers: %v", err)
	}
	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tap_nonce_windows (barrier_id, window_start, window_end, token_ttl)
		VALUES ('rb-0123456789abcdef', $1, NULL, interval '15 minutes')`, t0.Add(-10*time.Minute)); err != nil {
		t.Fatalf("insert tap_nonce_windows: %v", err)
	}
	snapWithWindow, err := InspectRollbackState(ctx, adminDB, RollbackInspectOptions{
		Now:          func() time.Time { return t0 },
		LegacyPrefix: "my-proj",
	})
	if err != nil {
		t.Fatalf("InspectRollbackState with tap window: %v", err)
	}
	if snapWithWindow.ActiveTapWindowCount != 1 {
		t.Fatalf("ActiveTapWindowCount = %d, want 1", snapWithWindow.ActiveTapWindowCount)
	}

	windowEnd := t0.Add(-15 * time.Minute)
	if _, err := adminDB.Pool().Exec(ctx, `
		UPDATE qm_core.tap_nonce_windows
		SET window_start = $1, window_end = $2
		WHERE barrier_id = 'rb-0123456789abcdef'`, windowEnd.Add(-time.Minute), windowEnd); err != nil {
		t.Fatalf("update tap_nonce_windows boundary: %v", err)
	}
	snapAtWinBoundary, err := InspectRollbackState(ctx, adminDB, RollbackInspectOptions{
		Now:          func() time.Time { return t0 },
		LegacyPrefix: "my-proj",
	})
	if err != nil {
		t.Fatalf("InspectRollbackState at exact window boundary: %v", err)
	}
	if snapAtWinBoundary.ActiveTapWindowCount != 1 {
		t.Fatalf("ActiveTapWindowCount at exact boundary = %d, want 1", snapAtWinBoundary.ActiveTapWindowCount)
	}
	snapPastWinBoundary, err := InspectRollbackState(ctx, adminDB, RollbackInspectOptions{
		Now:          func() time.Time { return t0.Add(time.Microsecond) },
		LegacyPrefix: "my-proj",
	})
	if err != nil {
		t.Fatalf("InspectRollbackState past window boundary: %v", err)
	}
	if snapPastWinBoundary.ActiveTapWindowCount != 0 {
		t.Fatalf("ActiveTapWindowCount past boundary = %d, want 0", snapPastWinBoundary.ActiveTapWindowCount)
	}
}
