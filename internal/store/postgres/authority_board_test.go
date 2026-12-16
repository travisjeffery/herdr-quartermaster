package postgres

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Synthetic fixtures on a disposable cluster. Command strings are never run.
var (
	boardPGCmd   = []byte("sample-tool check --mode=old")
	boardPGOther = []byte("sample-tool check --mode=new")
)

const (
	boardPGTask = "sample-a"
	boardPGObl  = "obl-000000000001"
	boardPGDec  = "dec-000000000001"
	boardPGChan = "board-op-1"
)

func boardPGKey(label string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("board-pg-test-key:" + label))
	return ed25519.NewKeyFromSeed(seed[:])
}

type boardPGPolicy struct {
	mu sync.Mutex
	p  *waitauthority.BoardReportPolicy
}

func (b *boardPGPolicy) BoardReportPolicy(context.Context) (*waitauthority.BoardReportPolicy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.p == nil {
		return nil, errors.New("disabled")
	}
	return b.p, nil
}

func (b *boardPGPolicy) set(t *testing.T, inst, lineage string, gen uint64, signer ed25519.PrivateKey) {
	t.Helper()
	pub := signer.Public().(ed25519.PublicKey)
	raw, err := json.Marshal(map[string]any{
		"profile": waitauthority.BoardReportProfile, "scope": "human_command_report",
		"installation_id": inst, "history_lineage": lineage, "generation": gen,
		"channels": []map[string]any{{
			"channel_id": boardPGChan, "principal": "operator",
			"ed25519_public_key": base64.StdEncoding.EncodeToString(pub), "fingerprint": waitauthority.SHA256Digest(pub),
			"not_before": "2000-01-01T00:00:00Z", "not_after": "2100-01-01T00:00:00Z", "enabled": true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := waitauthority.ParseBoardReportPolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.p = p
	b.mu.Unlock()
}

type boardPGEnv struct {
	t      *testing.T
	ctx    context.Context
	c      *authTestCluster
	env    *authTestEnv
	eng    *waitauthority.Engine
	policy *boardPGPolicy
	signer ed25519.PrivateKey
	tasks  *TaskStore
	ops    *OpsStore
	snap0  *waitauthority.StateSnapshot
}

// newBoardPGEnv seeds one needs_me task with a RUN note, registers its command
// and publishes the paired choice through an engine sealed against an enrolled
// file witness on a second fixture filesystem.
func newBoardPGEnv(t *testing.T, c *authTestCluster, withPolicy, structured bool) *boardPGEnv {
	t.Helper()
	d, err := os.MkdirTemp("/dev/shm", "qmb")
	if err != nil {
		t.Skip("second fixture filesystem unavailable")
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env := c.newEnv(t, now, authTestBead(boardPGTask, waitauthority.BeadStatusNeedsMe))
	w, err := waitauthority.InitFileWitness(waitauthority.FileWitnessOptions{Dir: filepath.Join(d, "w"), ProtectedPaths: []string{c.pg.pgData}}, env.seed, now)
	if err != nil {
		t.Fatal(err)
	}
	b := &boardPGEnv{t: t, ctx: ctx, c: c, env: env, policy: &boardPGPolicy{}, signer: boardPGKey("signer-1")}
	cfg := waitauthority.EngineConfig{}
	if withPolicy {
		b.policy.set(t, c.pg.installationID, c.pg.historyLineage, 1, b.signer)
		cfg.BoardReportPolicy = b.policy
	}
	enroll, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, env.store, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	if perr := enroll.RecordWitnessEnrollment(ctx, w.ID(), "fixture"); perr != nil {
		t.Fatal(perr)
	}
	cfg.RequireWitnessEnrollment = true
	if b.eng, err = waitauthority.NewEngine(cfg, env.store, w, nil); err != nil {
		t.Fatal(err)
	}
	if b.tasks, err = NewTaskStore(c.workerDB, TaskStoreOptions{}); err != nil {
		t.Fatal(err)
	}
	b.ops = NewOpsStore(c.appDB, OperationalOptions{})
	if _, err := b.tasks.AddNote(ctx, boardPGTask, "fixture", "RUN: sample-tool check --mode=old\nQUESTION: Keep the old mode?"); err != nil {
		t.Fatal(err)
	}
	if structured {
		if _, perr := b.eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{FenceTerm: 1, Ingress: authTestIngress(),
			BeadID: boardPGTask, ObligationID: boardPGObl, TargetRef: "target-a", CommandDigest: waitauthority.SHA256Digest(boardPGCmd), Issuer: "fixture"}); perr != nil {
			t.Fatal(perr)
		}
		if _, perr := b.eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{FenceTerm: 1, Ingress: authTestIngress(),
			BeadID: boardPGTask, DecisionID: boardPGDec, Rev: 1, TargetRef: "target-a", TargetAttempt: 1, OwnerActor: "fixture",
			AuthDigest: waitauthority.SHA256Digest([]byte("terms"))}); perr != nil {
			t.Fatal(perr)
		}
	}
	b.snap0 = env.store.Snapshot()
	return b
}

func (b *boardPGEnv) arm() (*waitauthority.BoardWaitRecord, *waitauthority.ProtocolError) {
	return b.eng.ArmBoardWait(b.ctx, waitauthority.ArmBoardWaitRequest{FenceTerm: 1, Ingress: authTestIngress(), TaskID: boardPGTask,
		ObligationID: boardPGObl, ObligationVersion: 1, DecisionID: boardPGDec, DecisionRev: 1, Command: boardPGCmd, Actor: "storage-owner"})
}

func (b *boardPGEnv) present() (*waitauthority.BoardWaitPresentation, *waitauthority.ProtocolError) {
	return b.eng.PresentBoardWait(b.ctx, 1, authTestIngress(), boardPGObl, 1)
}

func (b *boardPGEnv) issue(sel waitauthority.BoardReportSelection, outcome string) (*waitauthority.BoardReportChallenge, *waitauthority.ProtocolError) {
	return b.eng.IssueBoardReportChallenge(b.ctx, waitauthority.IssueBoardReportChallengeRequest{FenceTerm: 1, Ingress: authTestIngress(),
		OperatorChannelID: boardPGChan, Selection: sel, AttemptedCommand: boardPGCmd, Outcome: outcome, Summary: "unknown mode",
		HumanReportedAt: time.Now().Add(-2 * time.Second)})
}

func (b *boardPGEnv) commit(chg *waitauthority.BoardReportChallenge) (*waitauthority.CommitBoardReportResponse, *waitauthority.ProtocolError) {
	b.t.Helper()
	pre, perr := chg.SigningInput().ValidateAndBuildPreimage()
	if perr != nil {
		b.t.Fatal(perr)
	}
	return b.eng.CommitBoardReport(b.ctx, waitauthority.CommitBoardReportRequest{FenceTerm: 1, Ingress: authTestIngress(),
		ChallengeID: chg.ChallengeID, Body: chg.Body, HumanReportedAt: chg.HumanReportedAt, Signature: ed25519.Sign(b.signer, pre)})
}

func (b *boardPGEnv) count(table string) int {
	b.t.Helper()
	var n int
	if err := b.c.admin.Pool().QueryRow(b.ctx, `SELECT count(*) FROM qm_auth.`+table).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func wantGuarded(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if err == nil || !strings.Contains(err.Error(), "board_wait") || (errors.As(err, &pgErr) && pgErr.Code != "42501") {
		t.Fatalf("expected the Board wait guard, got %v", err)
	}
}

func TestBoardCommandReportPostgres(t *testing.T) {
	c := newAuthTestCluster(t)

	t.Run("disabled by default", func(t *testing.T) {
		b := newBoardPGEnv(t, c, false, true)
		_, perr := b.arm()
		if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority {
			t.Fatalf("arm without policy: %v", perr)
		}
		if b.count("board_wait_heads") != 0 || !b.env.store.Snapshot().Equal(b.snap0) {
			t.Fatal("disabled reporting wrote state")
		}
		// No head, so ordinary note writes are unaffected.
		if _, err := b.tasks.AddNote(b.ctx, boardPGTask, "worker", "still working"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("text-only wait is unsupported", func(t *testing.T) {
		b := newBoardPGEnv(t, c, true, false)
		_, perr := b.arm()
		if perr == nil || perr.Message != waitauthority.NoVerifiableOccurrenceMessage {
			t.Fatalf("text-only arm: %v", perr)
		}
		if b.count("board_wait_heads") != 0 || b.count("board_report_challenges") != 0 {
			t.Fatal("text-only wait got Board state")
		}
	})

	t.Run("report records outcome only", func(t *testing.T) {
		b := newBoardPGEnv(t, c, true, true)
		head, perr := b.arm()
		if perr != nil {
			t.Fatal(perr)
		}
		if head.Selection.Origin != waitauthority.BoardOriginNative {
			t.Fatalf("origin %q", head.Selection.Origin)
		}
		// Every presentation input is guarded while the wait is armed.
		_, err := b.tasks.AddNote(b.ctx, boardPGTask, "worker", "RUN: sample-tool check --mode=new")
		wantGuarded(t, err)
		wantGuarded(t, b.ops.SaveQuestionCard(b.ctx, store.QuestionCard{Version: 1, Bead: boardPGTask, Question: "Another presentation?"}))
		_, err = c.workerDB.Pool().Exec(b.ctx, `UPDATE qm_core.tasks SET status='in_progress' WHERE id=$1`, boardPGTask)
		wantGuarded(t, err)
		_, err = c.appDB.Pool().Exec(b.ctx, `UPDATE qm_core.tasks SET title='renamed' WHERE id=$1`, boardPGTask)
		wantGuarded(t, err)
		_, err = c.appDB.Pool().Exec(b.ctx, `DELETE FROM qm_core.task_notes WHERE task_id=$1`, boardPGTask)
		if err == nil {
			t.Fatal("note delete allowed")
		}
		// Workers and the app cannot read or write Board authority rows.
		for _, db := range []*DB{c.workerDB, c.appDB} {
			if _, err := db.Pool().Exec(b.ctx, `SELECT 1 FROM qm_auth.board_reports`); err == nil {
				t.Fatal("non-authority role read board reports")
			}
		}

		p, perr := b.present()
		if perr != nil {
			t.Fatal(perr)
		}
		if p.Command != string(boardPGCmd) {
			t.Fatalf("displayed %q", p.Command)
		}
		chg, perr := b.issue(p.Selection, waitauthority.BoardOutcomeFailure)
		if perr != nil {
			t.Fatal(perr)
		}
		resp, perr := b.commit(chg)
		if perr != nil {
			t.Fatal(perr)
		}
		if resp.Stored.Body.Outcome != waitauthority.BoardOutcomeFailure {
			t.Fatalf("stored %+v", resp.Stored)
		}
		snap, err := b.env.store.LoadSnapshot(b.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if snap.Obligations[boardPGObl].State != waitauthority.ObligationResolved ||
			snap.Decisions[waitauthority.DecisionKey(boardPGDec, 1)].State != waitauthority.DecisionOpen ||
			snap.Decisions[waitauthority.DecisionKey(boardPGDec, 1)].ReceiptID != "" || len(snap.Receipts) != 0 || len(snap.Outbox) != 0 {
			t.Fatalf("report changed more than the obligation: %+v", snap.Decisions)
		}
		if status, inc, _, _, _ := b.env.taskRow(t, boardPGTask); status != "needs_me" || inc != 1 {
			t.Fatalf("task moved to %s#%d", status, inc)
		}
		if b.count("board_reports") != 1 {
			t.Fatal("report row missing")
		}
		// Replays are refused as spent.
		if _, perr := b.commit(chg); perr == nil || perr.Code != waitauthority.CodeNonceSpent {
			t.Fatalf("replay: %v", perr)
		}
		// The guard lifts once the obligation is no longer pending.
		if _, err := b.tasks.AddNote(b.ctx, boardPGTask, "worker", "note after report"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("concurrent conflicting submissions", func(t *testing.T) {
		b := newBoardPGEnv(t, c, true, true)
		if _, perr := b.arm(); perr != nil {
			t.Fatal(perr)
		}
		p, perr := b.present()
		if perr != nil {
			t.Fatal(perr)
		}
		var chgs []*waitauthority.BoardReportChallenge
		for _, o := range []string{waitauthority.BoardOutcomeFailure, waitauthority.BoardOutcomeSuccess} {
			chg, perr := b.issue(p.Selection, o)
			if perr != nil {
				t.Fatal(perr)
			}
			chgs = append(chgs, chg)
		}
		var (
			wg   sync.WaitGroup
			wins atomic.Int64
		)
		for i := 0; i < 8; i++ {
			chg := chgs[i%2]
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, perr := b.commit(chg); perr == nil {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 || b.count("board_reports") != 1 {
			t.Fatalf("wins=%d reports=%d", wins.Load(), b.count("board_reports"))
		}
		var spent int
		if err := c.admin.Pool().QueryRow(b.ctx, `SELECT count(*) FROM qm_auth.board_report_challenges WHERE spent`).Scan(&spent); err != nil || spent != 1 {
			t.Fatalf("spent=%d %v", spent, err)
		}
	})

	t.Run("restored state refuses", func(t *testing.T) {
		b := newBoardPGEnv(t, c, true, true)
		if _, perr := b.arm(); perr != nil {
			t.Fatal(perr)
		}
		p, perr := b.present()
		if perr != nil {
			t.Fatal(perr)
		}
		chg, perr := b.issue(p.Selection, waitauthority.BoardOutcomeFailure)
		if perr != nil {
			t.Fatal(perr)
		}
		atChallenge := b.env.store.Snapshot()
		// A witnessed retire advances the revision; then the database is
		// restored to the earlier rows, leaving the witness at the newer frontier.
		if _, perr := b.eng.RetireBoardWait(b.ctx, 1, authTestIngress(), boardPGObl, 1, "storage-owner"); perr != nil {
			t.Fatal(perr)
		}
		if err := b.env.store.ReplaceStateForFaultInjection(b.ctx, atChallenge); err != nil {
			t.Fatal(err)
		}
		if _, perr := b.commit(chg); perr == nil {
			t.Fatal("restored challenge redeemed")
		}
		if _, perr := b.issue(p.Selection, waitauthority.BoardOutcomeFailure); perr == nil {
			t.Fatal("restored selection issued a fresh challenge")
		}
		if _, perr := b.present(); perr == nil {
			t.Fatal("restored selection presented")
		}
		var resolved int
		if err := c.admin.Pool().QueryRow(b.ctx, `SELECT count(*) FROM qm_auth.obligations WHERE state<>'pending'`).Scan(&resolved); err != nil || resolved != 0 {
			t.Fatalf("restored state resolved an obligation: %d %v", resolved, err)
		}
	})

	t.Run("core edit by maintenance is detected", func(t *testing.T) {
		b := newBoardPGEnv(t, c, true, true)
		if _, perr := b.arm(); perr != nil {
			t.Fatal(perr)
		}
		p, perr := b.present()
		if perr != nil {
			t.Fatal(perr)
		}
		chg, perr := b.issue(p.Selection, waitauthority.BoardOutcomeFailure)
		if perr != nil {
			t.Fatal(perr)
		}
		// A superuser write bypassing the guard (for example a partial restore of
		// core rows) changes the recomputed presentation; nothing re-baselines it.
		// Non-superuser roles cannot make this edit at all (see above).
		tx, err := c.admin.Pool().Begin(b.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{`SET LOCAL session_replication_role = replica`,
			`UPDATE qm_core.task_notes SET body = body || ' (edited)' WHERE task_id='` + boardPGTask + `'`} {
			if _, err := tx.Exec(b.ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(b.ctx); err != nil {
			t.Fatal(err)
		}
		_, perr = b.commit(chg)
		if perr == nil || perr.Details["reason"] != "stale_selection" {
			t.Fatalf("edited presentation: %v", perr)
		}
		_ = boardPGOther
	})
}
