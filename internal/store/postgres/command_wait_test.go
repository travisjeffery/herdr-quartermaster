package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func TestObserveCommandWait(t *testing.T) {
	c := newAuthTestCluster(t)
	ctx := context.Background()
	const id = "sample-a"
	command := []byte("inspect sample A")
	env := c.newEnv(t, authTestTime(t, "2026-01-02T03:04:05Z"), authTestBead(id, waitauthority.BeadStatusNeedsMe))
	ref := CommandWaitRef{InstallationID: c.pg.installationID, HistoryLineage: c.pg.historyLineage, Epoch: 1, FenceTerm: 1,
		TaskID: id, Incarnation: 1, ObligationID: "obl-000000000001", ObligationVersion: 1, CreatedCommitPos: 1,
		TargetRef: "target-a", TargetAttempt: 1, DecisionID: "dec-000000000001", DecisionRev: 1}
	refused := func(r CommandWaitRef, b []byte) {
		t.Helper()
		obs, err := env.store.ObserveCommandWait(ctx, r, b)
		if !errors.Is(err, store.ErrConflict) || obs != (CommandWaitObservation{}) {
			t.Fatalf("wanted conflict and empty observation, got %+v, %v", obs, err)
		}
	}
	read := func() CommandWaitObservation {
		t.Helper()
		obs, err := env.store.ObserveCommandWait(ctx, ref, command)
		if err != nil {
			t.Fatal(err)
		}
		return obs
	}
	tasks, err := NewTaskStore(c.workerDB, TaskStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Restoring identical note text without structured authority rows cannot match.
	if _, err := tasks.AddNote(ctx, id, "fixture", "RUN: inspect sample A\nQUESTION: Keep it?"); err != nil {
		t.Fatal(err)
	}
	refused(ref, command)
	register := func(obl string) *waitauthority.ObligationRecord {
		t.Helper()
		r, perr := env.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{FenceTerm: 1, Ingress: authTestIngress(), BeadID: id, ObligationID: obl, TargetRef: ref.TargetRef, CommandDigest: waitauthority.SHA256Digest(command), Issuer: "fixture"})
		if perr != nil {
			t.Fatal(perr)
		}
		return r
	}
	ref.CreatedCommitPos = int64(register(ref.ObligationID).CreatedCommitPos)
	refused(ref, command) // no open decision
	_, perr := env.engine.PublishDecision(ctx, waitauthority.PublishDecisionRequest{FenceTerm: 1, Ingress: authTestIngress(), BeadID: id, DecisionID: ref.DecisionID, Rev: 1, TargetRef: ref.TargetRef, TargetAttempt: 1, OwnerActor: "fixture", AuthDigest: waitauthority.SHA256Digest([]byte("terms"))})
	if perr != nil {
		t.Fatal(perr)
	}
	before := env.store.Snapshot()
	obs := read()
	if obs.LocalCommitPos != int64(before.Meta.CommitPos) || obs.CoreDigest == "" || obs.LocalStateRoot == "" {
		t.Fatalf("missing observation: %+v", obs)
	}
	refused(ref, []byte("inspect sample B"))
	refused(ref, []byte("inspect sample A\n"))
	for name, mutate := range map[string]func(*CommandWaitRef){
		"installation": func(r *CommandWaitRef) { r.InstallationID += "-other" }, "lineage": func(r *CommandWaitRef) { r.HistoryLineage += "-other" },
		"epoch": func(r *CommandWaitRef) { r.Epoch++ }, "fence": func(r *CommandWaitRef) { r.FenceTerm++ }, "task": func(r *CommandWaitRef) { r.TaskID = "sample-b" },
		"incarnation": func(r *CommandWaitRef) { r.Incarnation++ }, "obligation": func(r *CommandWaitRef) { r.ObligationID = "obl-000000000002" },
		"version": func(r *CommandWaitRef) { r.ObligationVersion++ }, "creation": func(r *CommandWaitRef) { r.CreatedCommitPos++ },
		"target": func(r *CommandWaitRef) { r.TargetRef = "target-b" }, "attempt": func(r *CommandWaitRef) { r.TargetAttempt++ },
		"decision": func(r *CommandWaitRef) { r.DecisionID = "dec-000000000002" }, "revision": func(r *CommandWaitRef) { r.DecisionRev++ },
	} {
		t.Run(name, func(t *testing.T) {
			r := ref
			mutate(&r)
			got, err := env.store.ObserveCommandWait(ctx, r, command)
			if !errors.Is(err, store.ErrConflict) || got != (CommandWaitObservation{}) {
				t.Fatalf("wanted conflict, got %+v, %v", got, err)
			}
		})
	}
	if !before.Equal(env.store.Snapshot()) {
		t.Fatal("observing changed authority state")
	}

	// Materialize the same normalized authority snapshot in a separate target
	// store. Matching its rows does not establish a certified source→target
	// mapping. Even the core projection can match without any such certificate.
	t.Run("carried structured rows are observations only", func(t *testing.T) {
		dst := newAuthTestCluster(t)
		st, err := NewAuthorityStore(ctx, dst.authDB, dst.pg.installationID)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SeedSnapshot(ctx, before); err != nil {
			t.Fatal(err)
		}
		ts, err := NewTaskStore(dst.workerDB, TaskStoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ts.AddNote(ctx, id, "fixture", "RUN: inspect sample A\nQUESTION: Keep it?"); err != nil {
			t.Fatal(err)
		}
		got, err := st.ObserveCommandWait(ctx, ref, command)
		if err != nil || got != obs {
			t.Fatalf("copied rows: %+v, %v; want %+v", got, err, obs)
		}
	})

	ops := NewOpsStore(c.appDB, OperationalOptions{})
	card := store.QuestionCard{Bead: id, Version: 1, Question: "Keep it?", Details: "first"}
	if err := ops.SaveQuestionCard(ctx, card); err != nil {
		t.Fatal(err)
	}
	first := read()
	card.Details = "second"
	if err := ops.SaveQuestionCard(ctx, card); err != nil {
		t.Fatal(err)
	}
	second := read()
	if first.CoreDigest == second.CoreDigest || first.CoreDigest == obs.CoreDigest || second.LocalStateRoot != obs.LocalStateRoot || second.LocalCommitPos != obs.LocalCommitPos {
		t.Fatal("card-only edit must change the core observation independently of authority position")
	}
	// Reverting core rows alone reproduces an old observation. It must never be used as proof of continuity.
	if err := ops.ClearQuestionCard(ctx, id); err != nil {
		t.Fatal(err)
	}
	if read() != obs {
		t.Fatal("core projection did not revert")
	}
	if _, err := tasks.AddNote(ctx, id, "fixture", "additional input"); err != nil {
		t.Fatal(err)
	}
	if read().CoreDigest == obs.CoreDigest {
		t.Fatal("note not covered")
	}
	register("obl-000000000002")
	refused(ref, command) // even byte-identical commands cannot disambiguate occurrences
}
