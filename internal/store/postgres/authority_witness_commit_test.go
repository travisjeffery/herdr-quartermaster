package postgres

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// The server commits but the connection loses its reply. Subsequent calls to
// persist a SQL barrier fail until a fresh process reconnects. No changes to
// database configuration, networking or service availability are needed.
type replyLostStore struct {
	*AuthorityStore
	unavailable bool
}

func (s *replyLostStore) RunTx(ctx context.Context, fn func(waitauthority.StoreTx) error) error {
	if s.unavailable {
		return errors.New("fixture unavailable")
	}
	return s.runTx(ctx, fn, func(tx pgx.Tx, ctx context.Context) error {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		s.unavailable = true
		return errors.New("fixture lost COMMIT reply")
	})
}

func TestAuthorityWitnessUncertainSQLCommit(t *testing.T) {
	c := newAuthTestCluster(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	env := c.newEnv(t, now)
	ctx := context.Background()
	opts := waitauthority.FileWitnessOptions{Dir: filepath.Join(t.TempDir(), "wit"), ProtectedPaths: []string{c.pg.pgData}, AllowSameDevice: true}
	w, err := waitauthority.InitFileWitness(opts, env.seed, now)
	if err != nil {
		t.Fatal(err)
	}
	engine := func(s waitauthority.StorageBackend, w *waitauthority.FileWitness) *waitauthority.Engine {
		e, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, s, w, nil)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	enroller, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, env.store, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := enroller.RecordWitnessEnrollment(ctx, w.ID(), "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.admin.Pool().Exec(ctx, `INSERT INTO qm_core.tasks(id,title,created_at) VALUES ('lost-1','fixture',$1)`, now); err != nil {
		t.Fatal(err)
	}
	req := waitauthority.DirectCloseRequest{TaskID: "lost-1", Incarnation: 1, TaskCreatedAt: now, Operator: true, Actor: "fixture", Reason: "confirmed by server"}
	if _, err := engine(&replyLostStore{AuthorityStore: env.store}, w).CommitDirectClose(ctx, req); err == nil {
		t.Fatal("acknowledged unknown COMMIT")
	}
	if m := env.store.Snapshot().Meta; m.Barrier != waitauthority.BarrierActive || m.CommitPos != 2 {
		t.Fatalf("fixture did not lose the DB-only barrier: %+v", m)
	}
	fresh, err := waitauthority.OpenFileWitnessContext(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	freshStore, err := NewAuthorityStore(ctx, c.authDB, c.pg.installationID)
	if err != nil {
		t.Fatal(err)
	}
	e := engine(freshStore, fresh)
	r, latched := e.GateContinuity(ctx)
	if !latched || r.Status != waitauthority.ContinuityUnconfirmed || r.StorageStateRoot != r.WitnessFrontierRoot {
		t.Fatalf("equal roots with lost commit reply: %+v, latched=%v", r, latched)
	}
	if _, pe := e.VerifyRestoreContinuity(ctx); pe != nil {
		t.Fatal(pe)
	}
	if _, pe := e.CommitDirectClose(ctx, req); pe == nil {
		t.Fatal("second admission while stopped")
	}
	if pe := e.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{OperatorPrincipal: "fixture", NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true}); pe != nil {
		t.Fatal(pe)
	}
	if r := e.CheckContinuity(ctx); !r.Verified() || r.WitnessFrontierPos != 3 {
		t.Fatalf("release: %+v", r)
	}
	var count int
	if err := c.admin.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_auth.close_proofs WHERE task_id='lost-1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("close proofs=%d err=%v", count, err)
	}

	// The same check the runtime uses must refuse a corrupted saved root; a
	// subsequent write may not overwrite the evidence with the next valid root.
	if _, err := c.admin.Pool().Exec(ctx, `UPDATE qm_auth.installations SET state_root='fixture-mismatch'`); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.GateContinuity(ctx); r.Verified() {
		t.Fatal("accepted mismatched persisted state root")
	}
	if _, pe := e.CommitDirectClose(ctx, req); pe == nil {
		t.Fatal("admitted close with mismatched saved root")
	}
	if root, err := freshStore.StateRoot(ctx); err != nil || root != "fixture-mismatch" {
		t.Fatalf("saved root overwritten: %q %v", root, err)
	}
}
