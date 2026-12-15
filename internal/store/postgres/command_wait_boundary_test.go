package postgres

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func TestCommandWaitBoundary(t *testing.T) {
	// As in TestAuthorityWitnessMaintenanceFrontier, this is a second fixture
	// filesystem, not evidence of any particular installation's durability.
	d, err := os.MkdirTemp("/dev/shm", "qmw")
	if err != nil {
		t.Skip("second fixture filesystem unavailable")
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	c := newAuthTestCluster(t)
	const task = "sample-a"
	env := c.newEnv(t, now, authTestBead(task, waitauthority.BeadStatusNeedsMe), authTestBead("sample-b", waitauthority.BeadStatusOpen))
	w, err := waitauthority.InitFileWitness(waitauthority.FileWitnessOptions{Dir: filepath.Join(d, "w"), ProtectedPaths: []string{c.pg.pgData}}, env.seed, now)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, env.store, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.RecordWitnessEnrollment(ctx, w.ID(), "fixture"); err != nil {
		t.Fatal(err)
	}

	ref := CommandWaitRef{
		InstallationID: c.pg.installationID, HistoryLineage: c.pg.historyLineage, Epoch: 1, FenceTerm: 1,
		TaskID: task, Incarnation: 1, ObligationID: "obl-000000000001", ObligationVersion: 1, CreatedCommitPos: 2,
		TargetRef: "target-a", TargetAttempt: 1, DecisionID: "dec-000000000001", DecisionRev: 1,
	}
	cmd := []byte("inspect sample A")
	ts, err := NewTaskStore(c.workerDB, TaskStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.AddNote(ctx, task, "fixture", "RUN: inspect sample A\nQUESTION: Keep it?"); err != nil {
		t.Fatal(err)
	}
	capture := func(dir string) (*CommandWaitBoundary, error) {
		return CaptureCommandWaitBoundary(ctx, c.admin, dir, ref, cmd)
	}
	if b, err := capture(w.Dir()); !errors.Is(err, store.ErrConflict) || b != nil {
		t.Fatalf("note-only wait: %v, %v", b, err)
	}
	register := func(taskID, oblID string) *waitauthority.ObligationRecord {
		t.Helper()
		r, perr := eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: authTestIngress(), BeadID: taskID, ObligationID: oblID,
			TargetRef: ref.TargetRef, CommandDigest: waitauthority.SHA256Digest(cmd), Issuer: "fixture",
		})
		if perr != nil {
			t.Fatal(perr)
		}
		return r
	}
	ref.CreatedCommitPos = int64(register(task, ref.ObligationID).CreatedCommitPos)
	_, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: authTestIngress(), BeadID: task, DecisionID: ref.DecisionID, Rev: 1,
		TargetRef: ref.TargetRef, TargetAttempt: 1, OwnerActor: "fixture", AuthDigest: waitauthority.SHA256Digest([]byte("terms")),
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if b, err := capture(filepath.Join(d, "absent")); !errors.Is(err, store.ErrUnavailable) || b != nil {
		t.Fatalf("missing witness: %v, %v", b, err)
	}
	b, err := capture(w.Dir())
	if err != nil {
		t.Fatal(err)
	}
	atCapture := env.store.Snapshot()
	// An independent directory initialized from matching rows is not the
	// witness enrolled in this installation.
	other, err := waitauthority.InitFileWitness(waitauthority.FileWitnessOptions{
		Dir: filepath.Join(d, "other"), ProtectedPaths: []string{c.pg.pgData},
	}, atCapture, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if fresh, err := capture(other.Dir()); !errors.Is(err, store.ErrUnavailable) || fresh != nil {
		t.Fatalf("unenrolled witness: %v, %v", fresh, err)
	}
	recheck := func(want error) {
		t.Helper()
		if err := b.RecheckPresentation(ctx); !errors.Is(err, want) {
			t.Fatalf("recheck: got %v, want %v", err, want)
		}
	}
	recheck(ErrUnwitnessedWaitPresentation)
	ops := NewOpsStore(c.appDB, OperationalOptions{})
	if err := ops.SaveQuestionCard(ctx, store.QuestionCard{Version: 1, Bead: task, Question: "Another presentation?"}); err != nil {
		t.Fatal(err)
	}
	recheck(store.ErrConflict)
	if err := ops.ClearQuestionCard(ctx, task); err != nil {
		t.Fatal(err)
	}
	recheck(ErrUnwitnessedWaitPresentation) // never accepts an equal-value revert
	if !atCapture.Equal(env.store.Snapshot()) {
		t.Fatal("sampling or core-only edit changed authority")
	}

	// An unrelated sealed commit conservatively invalidates the old sample.
	register("sample-b", "obl-000000000002")
	recheck(store.ErrConflict)
	// Simulate an older database using the existing disposable-store restore
	// fixture, keeping the independent file witness at the newer position.
	if err := env.store.ReplaceStateForFaultInjection(ctx, atCapture); err != nil {
		t.Fatal(err)
	}
	obs, err := env.store.ObserveCommandWait(ctx, ref, cmd)
	if err != nil || obs != b.initial.observation {
		t.Fatalf("expected original local observation after restore: %+v, %v", obs, err)
	}
	if err := b.RecheckPresentation(ctx); !errors.Is(err, store.ErrUnavailable) || !strings.Contains(err.Error(), "(behind)") {
		t.Fatalf("rollback: %v", err)
	}
	if fresh, err := capture(w.Dir()); !errors.Is(err, store.ErrUnavailable) || fresh != nil {
		t.Fatalf("created a new baseline on rollback: %v, %v", fresh, err)
	}
	if !atCapture.Equal(env.store.Snapshot()) {
		t.Fatal("read-only comparison modified or repaired the restored authority")
	}
}
