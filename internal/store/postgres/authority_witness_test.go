package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// TestAuthorityWitnessDirectClose seals direct task closes through the
// qm_authority AuthorityStore against a durable FileWitness outside PGDATA and
// checks the normalized rows, the commit log, the witness frontier, pre-seal
// rejections, and tamper detection.
func TestAuthorityWitnessDirectClose(t *testing.T) {
	c := newAuthTestCluster(t)
	c.reset(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	now := time.Date(2026, 4, 2, 9, 30, 0, 0, time.UTC)
	// wt-3 sits at incarnation 2, so a close sealed for incarnation 1 is stale.
	for id, inc := range map[string]int{"wt-1": 1, "wt-2": 1, "wt-3": 2} {
		if _, err := c.admin.Pool().Exec(ctx, `INSERT INTO qm_core.tasks (id, title, incarnation, created_at) VALUES ($1, $1, $2, $3)`, id, inc, now); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	clock := waitauthority.NewFixedClock(now)
	st, err := NewAuthorityStore(ctx, c.authDB, c.pg.installationID)
	if err != nil {
		t.Fatal(err)
	}
	seed := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: c.pg.installationID, HistoryLineage: c.pg.historyLineage,
		Mode: waitauthority.AuthorityGradeAuthoritativeV2, MinVersion: waitauthority.ProtocolVersion,
		Epoch: 1, FenceTerm: 1, Barrier: waitauthority.BarrierActive, LastTimeHighWater: now,
	})
	if err := st.SeedSnapshot(ctx, seed); err != nil {
		t.Fatalf("SeedSnapshot: %v", err)
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	wopts := waitauthority.FileWitnessOptions{
		Dir:             filepath.Join(root, "witness"),
		ProtectedPaths:  []string{c.pg.pgData},
		AllowSameDevice: true,
	}
	if _, err := waitauthority.InitFileWitness(waitauthority.FileWitnessOptions{
		Dir: filepath.Join(c.pg.pgData, "witness"), ProtectedPaths: []string{c.pg.pgData}, AllowSameDevice: true,
	}, seed, now); !errors.Is(err, waitauthority.ErrWitnessNotIndependent) {
		t.Fatalf("witness inside PGDATA err = %v, want ErrWitnessNotIndependent", err)
	}
	loaded, err := st.LoadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wit, err := waitauthority.InitFileWitness(wopts, loaded, now)
	if err != nil {
		t.Fatalf("InitFileWitness: %v", err)
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, st, wit, clock)
	if err != nil {
		t.Fatal(err)
	}

	if _, perr := eng.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{TaskID: "wt-1", TaskCreatedAt: now, Incarnation: 1, Operator: true, Actor: "alice", Reason: "shipped"}); perr != nil {
		t.Fatalf("close wt-1: %v", perr)
	}
	clock.Set(now.Add(time.Minute))
	if _, perr := eng.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{TaskID: "wt-2", TaskCreatedAt: now, Incarnation: 1, Actor: "verifier", Reason: "verified"}); perr != nil {
		t.Fatalf("close wt-2: %v", perr)
	}

	var (
		status, eval string
		admissions   int
		closedAt     time.Time
	)
	if err := c.admin.Pool().QueryRow(ctx, `SELECT status, close_admissions, last_close_eval_state, closed_at FROM qm_core.tasks WHERE id = 'wt-1'`).
		Scan(&status, &admissions, &eval, &closedAt); err != nil {
		t.Fatal(err)
	}
	if status != store.StatusClosed || admissions != 1 || eval != waitauthority.DirectCloseEvalOperator || !closedAt.Equal(now) {
		t.Fatalf("wt-1 row = %s/%d/%s/%s", status, admissions, eval, closedAt)
	}
	var (
		mode, path, by string
		pos, term      int64
	)
	if err := c.admin.Pool().QueryRow(ctx, `SELECT close_mode, commit_pos, fence_term, proof_json->>'authority_path', proof_json->>'by'
		FROM qm_auth.close_proofs WHERE task_id = 'wt-2'`).Scan(&mode, &pos, &term, &path, &by); err != nil {
		t.Fatal(err)
	}
	if mode != waitauthority.DirectCloseModeVerifier || pos != 2 || term != 1 || path != authDirectClosePath || by != "verifier" {
		t.Fatalf("wt-2 proof = %s pos %d term %d path %s by %s", mode, pos, term, path, by)
	}
	commits, err := st.CommitLog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 2 || commits[0].Operation != waitauthority.OperationDirectClose || commits[1].PrevStateRoot != commits[0].NewStateRoot {
		t.Fatalf("commit log = %+v", commits)
	}
	fr, err := wit.ReadBarrier(ctx, c.pg.installationID, c.pg.historyLineage)
	if err != nil {
		t.Fatal(err)
	}
	dbRoot, err := st.StateRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fr.FrontierPos != 2 || fr.FrontierStateRoot != commits[1].NewStateRoot || dbRoot != fr.FrontierStateRoot {
		t.Fatalf("witness frontier %d %s vs commit log %s vs installation %s", fr.FrontierPos, fr.FrontierStateRoot, commits[1].NewStateRoot, dbRoot)
	}
	if res := eng.CheckContinuity(ctx); !res.Verified() {
		t.Fatalf("CheckContinuity = %+v", res)
	}

	// Pre-seal storage rejections abort cleanly: no witness append, ACTIVE.
	for _, tc := range []struct {
		req  waitauthority.DirectCloseRequest
		code waitauthority.Code
	}{
		{waitauthority.DirectCloseRequest{TaskID: "wt-1", Incarnation: 1, Operator: true}, waitauthority.CodeInvalidTransition},
		{waitauthority.DirectCloseRequest{TaskID: "wt-3", Incarnation: 1, Operator: true}, waitauthority.CodeInvalidTransition},
		{waitauthority.DirectCloseRequest{TaskID: "wt-missing", Incarnation: 1, Operator: true}, waitauthority.CodeInvalidRequest},
	} {
		if _, perr := eng.CommitDirectClose(ctx, tc.req); perr == nil || perr.Code != tc.code {
			t.Fatalf("close %+v = %v, want %s", tc.req, perr, tc.code)
		}
	}
	if res := eng.CheckContinuity(ctx); !res.Verified() || res.WitnessFrontierPos != 2 {
		t.Fatalf("after rejections: %+v, want verified at 2", res)
	}

	// Rewriting a sealed proof's content is a root mismatch; rewriting its
	// columns so they disagree with the record is a corrupt load. Both refuse.
	if _, err := c.admin.Pool().Exec(ctx, `UPDATE qm_auth.close_proofs SET proof_json = jsonb_set(proof_json, '{record,reason}', '"forged"') WHERE task_id = 'wt-1'`); err != nil {
		t.Fatal(err)
	}
	if res := eng.CheckContinuity(ctx); res.Status != waitauthority.ContinuityUnavailable {
		t.Fatalf("inconsistent sealed reason: %+v, want unavailable", res)
	}
	if _, err := c.admin.Pool().Exec(ctx, `UPDATE qm_auth.close_proofs SET proof_json = jsonb_set(proof_json, '{record,reason}', '"shipped"'), commit_pos = 7 WHERE task_id = 'wt-1'`); err != nil {
		t.Fatal(err)
	}
	if res := eng.CheckContinuity(ctx); res.Status != waitauthority.ContinuityUnavailable || !strings.Contains(res.Reason, "disagree") {
		t.Fatalf("forged column: %+v, want unavailable/corrupt", res)
	}
	if _, err := c.admin.Pool().Exec(ctx, `UPDATE qm_auth.close_proofs SET commit_pos = 1 WHERE task_id = 'wt-1'`); err != nil {
		t.Fatal(err)
	}
	if res := eng.CheckContinuity(ctx); !res.Verified() {
		t.Fatalf("after undoing tamper: %+v", res)
	}

	// Unsealed close proofs (legacy rows without the marker) stay outside the
	// authority snapshot and leave the root unchanged.
	if _, err := c.authDB.Pool().Exec(ctx, `INSERT INTO qm_auth.close_proofs (task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term, verifier_status, proof_json)
		VALUES ('wt-3', 2, 'direct_local_operator', 'operator_eval', 0, 0, 'not_run', '{"task_id":"wt-3"}')`); err != nil {
		t.Fatal(err)
	}
	if res := eng.CheckContinuity(ctx); !res.Verified() {
		t.Fatalf("legacy unsealed proof changed continuity: %+v", res)
	}

	// A second "process" (its own witness handle and engine) checking
	// continuity while the first seals closes must never observe an in-flight
	// commit as a gap: both reads happen under the storage owner's lock.
	const n = 12
	for i := range n {
		id := fmt.Sprintf("wc-%d", i)
		if _, err := c.admin.Pool().Exec(ctx, `INSERT INTO qm_core.tasks (id, title, created_at) VALUES ($1, $1, $2)`, id, now); err != nil {
			t.Fatal(err)
		}
	}
	wit2, err := waitauthority.OpenFileWitness(wopts)
	if err != nil {
		t.Fatal(err)
	}
	st2, err := NewAuthorityStore(ctx, c.authDB, c.pg.installationID)
	if err != nil {
		t.Fatal(err)
	}
	eng2, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, st2, wit2, clock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for i := range n {
			if _, perr := eng.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{TaskID: fmt.Sprintf("wc-%d", i), TaskCreatedAt: now, Incarnation: 1, Operator: true}); perr != nil {
				done <- perr
				return
			}
		}
		done <- nil
	}()
	checks := 0
	for finished := false; !finished; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("concurrent close: %v", err)
			}
			finished = true
		default:
		}
		if res := eng2.CheckContinuity(ctx); !res.Verified() {
			t.Fatalf("continuity observed mid-commit: %+v", res)
		}
		checks++
	}
	if res := eng2.CheckContinuity(ctx); !res.Verified() || res.WitnessFrontierPos != 2+n {
		t.Fatalf("after concurrent closes (%d checks): %+v", checks, res)
	}
}
