package postgres

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func TestAuthorityWitnessMaintenanceFrontier(t *testing.T) {
	// Separate test mounts exercise topology checks, not physical durability.
	d, err := os.MkdirTemp("/dev/shm", "qmw")
	if err != nil {
		t.Skip("second fixture filesystem unavailable")
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	c := newAuthTestCluster(t)
	ctx := context.Background()
	env := c.newEnv(t, time.Now().UTC().Truncate(time.Microsecond))
	w, err := waitauthority.InitFileWitness(waitauthority.FileWitnessOptions{Dir: filepath.Join(d, "w"), ProtectedPaths: []string{c.pg.pgData}}, env.seed, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, env.store, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.RecordWitnessEnrollment(ctx, w.ID(), "fixture"); err != nil {
		t.Fatal(err)
	}
	check := func(dir string) (waitauthority.ContinuityResult, error) {
		tx, err := c.admin.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		return VerifyAuthorityFrontier(ctx, tx, dir)
	}
	if r, err := check(w.Dir()); err != nil || !r.Verified() || r.WitnessFrontierPos != 1 {
		t.Fatalf("frontier: %+v, %v", r, err)
	}
	if r, err := check(filepath.Join(d, "absent")); err == nil || r.Verified() {
		t.Fatalf("missing witness: %+v, %v", r, err)
	}
	if err := e.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, "fixture"); err != nil {
		t.Fatal(err)
	}
	if r, err := check(w.Dir()); err == nil || r.Status != waitauthority.ContinuityStopped {
		t.Fatalf("stopped frontier: %+v, %v", r, err)
	}
}
