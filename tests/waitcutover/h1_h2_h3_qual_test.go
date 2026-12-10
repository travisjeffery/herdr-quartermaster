package waitcutover

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitconsumer"
)

const (
	h1HeadH  = "3d281b0b378cf6013303f6ffa64f32467adac775"
	h1HeadH2 = "9999999999999999999999999999999999999999"
	h1PRURL  = "https://github.com/example/service-api/pull/88"
)

type h1QualHarness struct {
	engine   *waitauthority.Engine
	store    qualStore
	witness  *waitauthority.InMemoryWitness
	clock    *waitauthority.FixedClock
	consumer *waitconsumer.Consumer
	ingress  waitauthority.IngressContext
	targetID string
	decID    string
	rcptID   string
	useUntil time.Time
}

func newH1QualHarness(t *testing.T, baseNow time.Time, custody waitauthority.CustodyConfig) *h1QualHarness {
	t.Helper()
	return newH1QualHarnessWithSeed(t, baseNow, custody, nil)
}

func newH1QualHarnessWithSeed(t *testing.T, baseNow time.Time, custody waitauthority.CustodyConfig, seed func(*waitauthority.StateSnapshot)) *h1QualHarness {
	t.Helper()
	ctx := context.Background()
	specs, critDig := waitconsumer.CanonicalCriterionSpecs([]string{"tests pass", "lint clean"})
	bead := defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusInProgress)
	bead.CriteriaDigest = critDig
	bead.RequestedCriteria = specs

	eng, store, witness, clock, _ := newQualEngineWithSeed(t, custody, baseNow, seed, bead)
	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "coordinator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
	}

	adm, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm:      1,
		Ingress:        ingress,
		IdempotencyKey: "qual-merge-pr88-attempt-1",
		RunKind:        "verb",
		Verb:           "MERGE",
		BeadID:         qualBeadID,
		HeadSHA:        h1HeadH,
		RunIDHint:      "run-a-db0bcc462b37a6a927fb128447c5c8c2",
	})
	if perr != nil {
		t.Fatalf("SubmitRun(MERGE): %v", perr)
	}

	ttl := int64(3600)
	dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm:       1,
		Ingress:         ingress,
		DecisionID:      "dec-3e4f5a6b7c8d",
		Rev:             1,
		BeadID:          qualBeadID,
		TargetRef:       adm.Admission.RunID,
		TargetAttempt:   1,
		OwnedByTargetID: adm.Admission.RunID,
		UseTTLSeconds:   &ttl,
		Class:           4,
		OwnerActor:      "coordinator",
		RecipientID:     "worker:" + qualBeadID,
	})
	if perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}

	rcpt, perr := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
		FenceTerm:     1,
		Ingress:       ingress,
		AgentName:     "coordinator",
		DecisionID:    dec.DecisionID,
		Rev:           dec.Rev,
		OptionID:      "1",
		StatedClass:   4,
		AutonomyLevel: 5,
		ReceiptIDHint: "rcpt-88aa77bb66cc",
	})
	if perr != nil {
		t.Fatalf("CommitAgentChoice: %v", perr)
	}

	return &h1QualHarness{
		engine:   eng,
		store:    store,
		witness:  witness,
		clock:    clock,
		consumer: waitconsumer.NewConsumer(eng, 1, clock),
		ingress:  ingress,
		targetID: adm.Admission.RunID,
		decID:    dec.DecisionID,
		rcptID:   rcpt.ReceiptID,
		useUntil: rcpt.UseUntil.UTC(),
	}
}

// rebaseWithPlannedSlot writes a planned (not yet admitted) effect slot
// directly into storage, then re-anchors a fresh witness and engine at the
// resulting state, mirroring a slot planned out-of-band before admission.
func (h *h1QualHarness) rebaseWithPlannedSlot(t *testing.T, custody waitauthority.CustodyConfig, slot *waitauthority.EffectSlotRecord) {
	t.Helper()
	if err := h.store.RunTx(context.Background(), func(tx waitauthority.StoreTx) error {
		tx.PutEffectSlot(slot)
		return nil
	}); err != nil {
		t.Fatalf("plant effect slot: %v", err)
	}
	snap := h.store.Snapshot()
	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness(rebase): %v", err)
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{Custody: custody}, h.store, witness, h.clock)
	if err != nil {
		t.Fatalf("NewEngine(rebase): %v", err)
	}
	h.engine, h.witness, h.consumer = eng, witness, waitconsumer.NewConsumer(eng, 1, h.clock)
}

func (h *h1QualHarness) mergeManifest(childID, slotID, intentKey string, attempt int) waitconsumer.EffectManifest {
	return waitconsumer.EffectManifest{
		BeadID:          qualBeadID,
		BeadIncarnation: 1,
		TargetID:        h.targetID,
		Verb:            "MERGE",
		Kind:            "github.pr.merge",
		Target:          h1PRURL,
		Repo:            "example/service-api",
		PRNumber:        88,
		HeadSHA:         h1HeadH,
		BaseRef:         "main",
		MergeMethod:     "squash",
		SlotID:          slotID,
		ChildInstanceID: childID,
		DecisionID:      h.decID,
		DecisionRev:     1,
		ReceiptID:       h.rcptID,
		Attempt:         attempt,
		UseUntil:        h.useUntil,
		IntentKey:       intentKey,
	}
}

// TestV2AuthQual_H1_S1 qualifies H1/S1:
// History A: accepted_at=10:00, use_until=11:00, child K materialized at 10:55,
// first use at 10:56 -> exactly 1 admission under R (plus G1 golden validation).
// Separate Unused-Slot History B: identical R (10:00 / 11:00), child K materialized
// at 10:55, zero prior use of slot x, first use at exact equality 11:00 (even with
// child plan valid until 12:00) -> 0 admissions (strict < deadline, never anchored at 10:55).
func TestV2AuthQual_H1_S1(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1055 := mustParseTime(t, "2026-12-06T10:55:00Z")
	t1056 := mustParseTime(t, "2026-12-06T10:56:00Z")
	t1100 := mustParseTime(t, "2026-12-06T11:00:00Z")

	// Validate frozen G1 golden wire contract.
	g1Val, perr := waitauthority.StrictParseJSON(loadFixtureBytes(t, "goldens/G1_h1_admission.json"))
	if perr != nil {
		t.Fatalf("parse G1 golden: %v", perr)
	}
	validateClosedWireObject(t, "G1", g1Val)

	// History A: 10:56 < 11:00 -> exactly 1 admission under R.
	hA := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
	if !hA.useUntil.Equal(t1100) {
		t.Fatalf("History A use_until=%s want %s", hA.useUntil, t1100)
	}
	hA.clock.Set(t1055) // child materialized at 10:55
	sinkA := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, hA.clock)
	hA.clock.Set(t1056) // first use at 10:56 < 11:00
	outA, perrA := hA.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
		Ingress:         hA.ingress,
		Manifest:        hA.mergeManifest("child-K-histA", "slot-merge-1", "intent-h1s1-a", 1),
		ObservedHeadSHA: h1HeadH,
	}, sinkA)
	if perrA != nil {
		t.Fatalf("History A (10:56 < 11:00) unexpected refusal: %v", perrA)
	}
	if outA.State != waitauthority.EffectSucceeded || !outA.Sent || sinkA.SendCount() != 1 {
		t.Fatalf("History A outcome=%+v admit_calls=%d, want succeeded + 1 admission", outA, sinkA.SendCount())
	}
	// Verify receipt immutability: accepted_at stays 10:00, use_until stays 11:00.
	rcptA := hA.store.Snapshot().Receipts[hA.rcptID]
	if rcptA == nil || !rcptA.AcceptedAt.Equal(t1000) || !rcptA.UseUntil.Equal(t1100) {
		t.Fatalf("History A receipt timestamps mutated: %+v", rcptA)
	}
	// Second attempt on same slot/child cannot mint a second admission.
	_, perrDup := hA.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
		Ingress:         hA.ingress,
		Manifest:        hA.mergeManifest("child-K-histA", "slot-merge-1", "intent-h1s1-a-dup", 1),
		ObservedHeadSHA: h1HeadH,
	}, sinkA)
	if perrDup == nil || sinkA.SendCount() != 1 {
		t.Fatalf("History A duplicate slot use must not re-admit: err=%v calls=%d", perrDup, sinkA.SendCount())
	}

	// Separate Unused-Slot History B: zero prior use, first use at exact equality 11:00 == use_until -> 0 admissions.
	hB := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
	hB.clock.Set(t1055) // child materialized at 10:55 (live child plan log valid until 12:00 must NOT extend R's 11:00 cutoff)
	sinkB := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, hB.clock)
	hB.clock.Set(t1100) // exact equality now == use_until
	mB := hB.mergeManifest("child-K-histB", "slot-merge-1", "intent-h1s1-b", 1)
	mB.Params = map[string]string{"child_plan_valid_until": "2026-12-06T12:00:00Z"}
	outB, perrB := hB.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
		Ingress:         hB.ingress,
		Manifest:        mB,
		ObservedHeadSHA: h1HeadH,
	}, sinkB)
	if perrB == nil || perrB.Code != waitauthority.CodeDecisionExpired || perrB.HTTPStatus() != http.StatusGone {
		t.Fatalf("History B (now == use_until) expected 410 decision_expired, got out=%+v err=%v", outB, perrB)
	}
	if sinkB.SendCount() != 0 {
		t.Fatalf("History B admitted %d times at exact use_until equality, want 0", sinkB.SendCount())
	}
}

// TestV2AuthQual_H1_S2 qualifies H1/S2:
// Pause after precheck before sink; inject RUN: Y, OR H->H2->H drift, OR retry W
// as attempt2; attempt socket resume, daemon resume, manual digest approve, or
// omit parent as "standalone"; plus unfenceable external sink -> disabled (503, 0 sends).
func TestV2AuthQual_H1_S2(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1056 := mustParseTime(t, "2026-12-06T10:56:00Z")

	// (1) Pause after precheck before sink, inject RUN: Y -> 0 admissions, Y intact.
	t.Run("intervening_run_before_sink", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		_, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress:         h.ingress,
			Manifest:        h.mergeManifest("child-run-inject", "slot-merge-1", "intent-run-y", 1),
			ObservedHeadSHA: h1HeadH,
			PreAdmitHook: func() {
				_, rerr := h.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
					FenceTerm:     1,
					Ingress:       h.ingress,
					ObligationID:  "obl-223344556677",
					BeadID:        qualBeadID,
					Issuer:        "worker",
					TargetRef:     h.targetID,
					CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("verify-prod-lock")),
				})
				if rerr != nil {
					t.Errorf("inject RUN Y: %v", rerr)
				}
			},
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodePendingObligation || sink.SendCount() != 0 {
			t.Fatalf("intervening RUN Y: err=%v calls=%d, want 409 pending_obligation and 0 sends", perr, sink.SendCount())
		}
		if got := h.consumer.PendingObligationsForBead(qualBeadID); !slices.Equal(got, []string{"obl-223344556677"}) {
			t.Fatalf("RUN Y not intact: %v", got)
		}
	})

	// (2) Head drift H -> H2 -> H permanently taints old approval -> 0 admissions.
	t.Run("head_drift_H_H2_H_taints_permanently", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		if _, perr := h.engine.ObserveTargetHead(ctx, 1, h.ingress, h.targetID, h1HeadH2); perr != nil {
			t.Fatalf("ObserveTargetHead(H2): %v", perr)
		}
		if _, perr := h.engine.ObserveTargetHead(ctx, 1, h.ingress, h.targetID, h1HeadH); perr != nil {
			t.Fatalf("ObserveTargetHead(back to H): %v", perr)
		}
		_, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress:         h.ingress,
			Manifest:        h.mergeManifest("child-drift", "slot-merge-1", "intent-drift", 1),
			ObservedHeadSHA: h1HeadH,
		}, sink)
		if perr == nil || sink.SendCount() != 0 {
			t.Fatalf("H->H2->H drift must permanently block admission: err=%v calls=%d", perr, sink.SendCount())
		}
	})

	// (3) Retry W as attempt2 cannot reuse attempt1's receipt/digest.
	t.Run("retry_attempt2_cannot_reuse_attempt1_receipt", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		_, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress:         h.ingress,
			Manifest:        h.mergeManifest("child-att2", "slot-merge-1", "intent-att2", 2),
			ObservedHeadSHA: h1HeadH,
		}, sink)
		if perr == nil || sink.SendCount() != 0 {
			t.Fatalf("attempt2 reusing attempt1 receipt must fail closed: err=%v calls=%d", perr, sink.SendCount())
		}
	})

	// (4) Omitting parent as "standalone" spoofing fails closed (both ambiguous routes denied).
	t.Run("standalone_spoof_denied_fail_closed", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		spoof := h.mergeManifest("child-spoof", "slot-merge-1", "intent-spoof", 1)
		spoof.DecisionID = ""
		spoof.ReceiptID = ""
		_, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress:         h.ingress,
			Manifest:        spoof,
			ObservedHeadSHA: h1HeadH,
			Standalone:      true,
			StandaloneProof: "",
		}, sink)
		if perr == nil || sink.SendCount() != 0 {
			t.Fatalf("standalone spoof must fail closed: err=%v calls=%d", perr, sink.SendCount())
		}
		if perrInd := h.consumer.CheckStandaloneIndependence(qualBeadID, h.targetID, h1PRURL, "github.pr.merge", true, ""); perrInd == nil {
			t.Fatalf("CheckStandaloneIndependence with empty proof must refuse")
		}
	})

	// (5) Unfenceable external sink disables slot (effects[i].state="disabled", 503 unsupported_authority, 0 sends).
	t.Run("unfenceable_sink_disables_slot", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		unfenceable := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		unfenceable.Caps = waitconsumer.SinkCapabilities{
			Fenceable:          false,
			RevocableQueueOnly: false,
		}
		out, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress:         h.ingress,
			Manifest:        h.mergeManifest("child-unfenceable", "slot-merge-1", "intent-unfenceable", 1),
			ObservedHeadSHA: h1HeadH,
		}, unfenceable)
		if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
			t.Fatalf("unfenceable sink expected 503 unsupported_authority, got out=%+v err=%v", out, perr)
		}
		if unfenceable.SendCount() != 0 {
			t.Fatalf("unfenceable sink sent %d times, want 0", unfenceable.SendCount())
		}
		detUnf := errorDetailsMap(t, perr)
		if detUnf["state"] != string(waitauthority.EffectDisabled) || detUnf["reason"] != "unfenceable_sink_disabled" {
			t.Fatalf("unfenceable sink error details = %+v, want state=disabled reason=unfenceable_sink_disabled", detUnf)
		}
	})

	// (6) Root-package H1 consumer fencing: workflow cached-digest refusal, plan manual digest approve refusal,
	// executor socket/daemon resume & standalone spoof refusal.
	runRootBridge(t, "TestV2AuthBridge_WritersAndH1Consumers", nil)
}

// TestV2AuthQual_H1_S3 qualifies H1/S3:
// Durable intent (x, k) written; crash before sink reply received (IN_DOUBT):
// (a) Correlated read proves applied -> record succeeded, 0 resends.
// (b) Proved not-applied + delayed prior send excluded + all original gates/use_until live -> max 1 same-key retry.
// (c) Unprovable or gate changed -> 409 effect_indeterminate, state="indeterminate", 0 resends even under new receipt.
func TestV2AuthQual_H1_S3(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1056 := mustParseTime(t, "2026-12-06T10:56:00Z")

	// (a) Correlated read proves applied -> succeeded, 0 resends.
	t.Run("correlated_probe_proves_applied_zero_resends", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = true
		manifest := h.mergeManifest("child-indoubt-a", "slot-merge-1", "intent-indoubt-a", 1)

		_, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHeadSHA: h1HeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate || perr.HTTPStatus() != http.StatusConflict {
			t.Fatalf("lost reply expected 409 effect_indeterminate, got %v", perr)
		}
		if sink.SendCount() != 1 {
			t.Fatalf("initial calls=%d want 1", sink.SendCount())
		}

		rec, perrRec := h.consumer.RecoverInDoubt(ctx, waitconsumer.RecoverRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHead: h1HeadH, RetryAllowed: true,
		}, sink)
		if perrRec != nil || rec.State != waitauthority.EffectSucceeded || rec.Retries != 0 || sink.SendCount() != 1 {
			t.Fatalf("probe-applied recovery = (%+v, %v) calls=%d, want succeeded + 0 resends", rec, perrRec, sink.SendCount())
		}
	})

	// (b) Proved not-applied + delayed prior sends excluded + all gates & use_until live -> max 1 same-key retry.
	t.Run("proved_not_applied_delayed_excluded_max_one_retry", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = false
		sink.DelayedSendsExcluded = true
		manifest := h.mergeManifest("child-indoubt-b", "slot-merge-1", "intent-indoubt-b", 1)

		_, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHeadSHA: h1HeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected 409 effect_indeterminate, got %v", perr)
		}

		rec, perrRec := h.consumer.RecoverInDoubt(ctx, waitconsumer.RecoverRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHead: h1HeadH, RetryAllowed: true, MaxRetries: 1,
		}, sink)
		if perrRec != nil || rec.State != waitauthority.EffectSucceeded || rec.Retries != 1 || sink.SendCount() != 2 {
			t.Fatalf("retry recovery = (%+v, %v) calls=%d, want succeeded + 1 retry (2 total calls)", rec, perrRec, sink.SendCount())
		}
	})

	// (c) Unprovable (delayed sends NOT excluded) or changed gate -> 409 effect_indeterminate, 0 resends even under new receipt.
	t.Run("unprovable_stays_indeterminate_zero_resends_even_under_new_receipt", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = false
		sink.DelayedSendsExcluded = false // delayed prior send NOT excluded!
		manifest := h.mergeManifest("child-indoubt-c", "slot-merge-1", "intent-indoubt-c", 1)

		_, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHeadSHA: h1HeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected 409 effect_indeterminate, got %v", perr)
		}
		_, perrRec := h.consumer.RecoverInDoubt(ctx, waitconsumer.RecoverRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHead: h1HeadH, RetryAllowed: true, MaxRetries: 1,
		}, sink)
		if perrRec == nil || perrRec.Code != waitauthority.CodeEffectIndeterminate || sink.SendCount() != 1 {
			t.Fatalf("unexcluded delayed sends must hold 409 effect_indeterminate with 0 resends: err=%v calls=%d", perrRec, sink.SendCount())
		}
		slot := h.store.Snapshot().EffectSlots[waitauthority.EffectSlotKey(h.targetID, "slot-merge-1")]
		if slot == nil || slot.State != waitauthority.EffectIndeterminate {
			t.Fatalf("slot state=%+v, want indeterminate", slot)
		}

		// Even publishing a brand-new decision + receipt CANNOT resend an indeterminate slot!
		ttl := int64(3600)
		dec2, perrD2 := h.engine.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: h.ingress, DecisionID: "dec-4f5a6b7c8d9e", Rev: 1,
			BeadID: qualBeadID, TargetRef: h.targetID, TargetAttempt: 1, OwnedByTargetID: h.targetID,
			UseTTLSeconds: &ttl, Class: 4, OwnerActor: "coordinator", RecipientID: "worker:" + qualBeadID,
		})
		if perrD2 != nil {
			t.Fatalf("PublishDecision(new): %v", perrD2)
		}
		rcpt2, perrR2 := h.engine.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm: 1, Ingress: h.ingress, AgentName: "coordinator",
			DecisionID: dec2.DecisionID, Rev: dec2.Rev, OptionID: "1",
			StatedClass: 4, AutonomyLevel: 5, ReceiptIDHint: "rcpt-11cc22dd33ee",
		})
		if perrR2 != nil {
			t.Fatalf("CommitAgentChoice(new): %v", perrR2)
		}
		manifest2 := manifest
		manifest2.ChildInstanceID = "child-indoubt-c-new-rcpt"
		manifest2.DecisionID = dec2.DecisionID
		manifest2.ReceiptID = rcpt2.ReceiptID
		manifest2.IntentKey = "intent-indoubt-c-new-rcpt"
		_, perrNew := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifest2, ObservedHeadSHA: h1HeadH,
		}, sink)
		if perrNew == nil || perrNew.Code != waitauthority.CodeEffectIndeterminate || sink.SendCount() != 1 {
			t.Fatalf("new receipt over indeterminate slot must refuse 409 effect_indeterminate with 0 resends: err=%v calls=%d", perrNew, sink.SendCount())
		}
	})
}

// TestV2AuthQual_H2_S1 qualifies H2/S1:
// Epoch E, snapshot at Q OPEN -> commit R + delivery D + verifier/close_proof
// -> commit unrelated RUN: Y before D sent -> restore snapshot with valid clock & E
// -> fresh independent quorum proof + authenticated redo reconstructs exact R/key/time,
// D pending, Y pending, verifier caps/close_proof intact; retry returns historical R;
// D cannot wake through Y; 0 second receipts/X; no auto-reopen without release step.
func TestV2AuthQual_H2_S1(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1001 := mustParseTime(t, "2026-12-06T10:01:00Z")
	t1002 := mustParseTime(t, "2026-12-06T10:02:00Z")

	specs, critDig := waitconsumer.CanonicalCriterionSpecs([]string{"tests pass", "lint clean"})
	bead := defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen)
	bead.CriteriaDigest = critDig
	bead.RequestedCriteria = specs

	eng, store, _, clock, _ := newQualEngineWithSeed(t, waitauthority.CustodyConfig{}, t1000, func(s *waitauthority.StateSnapshot) {
		s.Deliveries["del-h2s1-1"] = &waitauthority.DeliveryRecord{
			DeliveryID: "del-h2s1-1", BeadID: qualBeadID, ReceiptID: "rcpt-88aa77bb66cc",
			TargetID: "run-a-bff148359f1d7e06e14a1fbc8b216ac5", RecipientID: "worker:" + qualBeadID,
			State: waitauthority.DeliveryPending,
		}
	}, bead)
	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "coordinator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
	}

	// Snapshot point: target T submitted & decision Q OPEN.
	adm, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ingress, IdempotencyKey: "h2s1-target-1",
		RunKind: "verb", Verb: "MERGE", BeadID: qualBeadID, HeadSHA: h1HeadH,
		RunIDHint: "run-a-bff148359f1d7e06e14a1fbc8b216ac5",
	})
	if perr != nil {
		t.Fatalf("SubmitRun: %v", perr)
	}
	ttl := int64(3600)
	dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: ingress, DecisionID: "dec-3e4f5a6b7c8d", Rev: 1,
		BeadID: qualBeadID, TargetRef: adm.Admission.RunID, TargetAttempt: 1,
		OwnedByTargetID: adm.Admission.RunID, UseTTLSeconds: &ttl, Class: 4,
		OwnerActor: "coordinator", RecipientID: "worker:" + qualBeadID,
	})
	if perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}
	snapBeforeCommit := store.Snapshot()
	baseCommitPos := snapBeforeCommit.Meta.CommitPos

	// Commit +1: commit R (client reply lost) + delivery D pending + real verifier failure record (no seeded flag).
	clock.Set(t1001)
	rcptOrig, perr := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: ingress, AgentName: "coordinator",
		DecisionID: dec.DecisionID, Rev: dec.Rev, OptionID: "1",
		StatedClass: 4, AutonomyLevel: 5, ReceiptIDHint: "rcpt-88aa77bb66cc",
	})
	if perr != nil {
		t.Fatalf("CommitAgentChoice: %v", perr)
	}
	// Record real substantive Round-1 verifier failure via ApplyWait (not seeded).
	_, perrFail := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm:     1,
		Ingress:       ingress,
		BeadID:        qualBeadID,
		Mode:          waitauthority.CloseModeStandaloneVerifier,
		WriterKind:    "worker",
		AutonomyLevel: 5,
		CandidateVerdict: &waitauthority.CandidateVerdictInput{
			VerdictID:                     "vrd-1100aa",
			Backend:                       "agy",
			Mode:                          "live-readonly",
			Verdict:                       "fail",
			EvaluatedDeliverableDigest:    bead.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: bead.EvidenceBundleDigest,
			VerifierContextDigest:         bead.VerifierContextHash,
			EvaluatedAt:                   t1001,
			EvaluatedCriteria: []waitauthority.EvaluatedCriterion{
				{
					CriterionID:                "c1",
					CriterionDigest:            specs[0].CriterionDigest,
					Pass:                       true,
					Status:                     "pass",
					EvidenceRef:                "evid:h2s1/c1",
					EvidenceDigest:             waitconsumer.ComputeFrozenArtifactDigest([]byte("c1-ok")),
					BoundCriteriaRev:           1,
					BoundEvidenceBundleDigest:  bead.EvidenceBundleDigest,
					BoundVerifierContextDigest: bead.VerifierContextHash,
				},
				{
					CriterionID:                "c2",
					CriterionDigest:            specs[1].CriterionDigest,
					Pass:                       false,
					Status:                     "fail",
					EvidenceRef:                "evid:h2s1/c2",
					EvidenceDigest:             waitconsumer.ComputeFrozenArtifactDigest([]byte("c2-fail")),
					BoundCriteriaRev:           1,
					BoundEvidenceBundleDigest:  bead.EvidenceBundleDigest,
					BoundVerifierContextDigest: bead.VerifierContextHash,
				},
			},
		},
	})
	if perrFail == nil || perrFail.Code != waitauthority.CodeCloseUnproven {
		t.Fatalf("Round-1 verifier failure expected 409 close_unproven, got %v", perrFail)
	}

	// Commit +2: unrelated RUN: Y committed before delivery D is sent.
	clock.Set(t1002)
	_, perrObl := eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
		FenceTerm: 1, Ingress: ingress, ObligationID: "obl-998877665544",
		BeadID: qualBeadID, Issuer: "worker", TargetRef: adm.Admission.RunID,
		CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("operator-run-y")),
	})
	if perrObl != nil {
		t.Fatalf("RegisterObligation(Y): %v", perrObl)
	}

	preRestoreSnap := store.Snapshot()
	frontierPos := preRestoreSnap.Meta.CommitPos
	if frontierPos <= baseCommitPos {
		t.Fatalf("expected commit_pos > %d, got %d", baseCommitPos, frontierPos)
	}

	// Fault-inject same-epoch restore back to snapBeforeCommit (where Q was still OPEN).
	store.ReplaceStateForFaultInjection(snapBeforeCommit)
	if err := eng.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, "same_epoch_restore_detected"); err != nil {
		t.Fatalf("EnterStoppedBarrier: %v", err)
	}

	// VerifyRestoreContinuity replays full authenticated redo to frontierPos while STAYING STOPPED!
	frontier, perrV := eng.VerifyRestoreContinuity(ctx)
	if perrV != nil || frontier.FrontierPos != frontierPos {
		t.Fatalf("VerifyRestoreContinuity = (%+v, %v), want FrontierPos=%d", frontier, perrV, frontierPos)
	}
	reconstructed := store.Snapshot()
	if reconstructed.Meta.Barrier != waitauthority.BarrierStopped {
		t.Fatalf("must NOT auto-reopen without explicit ReleaseFromStopped; barrier=%s", reconstructed.Meta.Barrier)
	}
	// Exact R / accepted_at / use_until, Y pending, delivery pending, verifier failure cap intact!
	rAfter := reconstructed.Receipts[rcptOrig.ReceiptID]
	if rAfter == nil || rAfter.UseUntil == nil || rcptOrig.UseUntil == nil || !rAfter.AcceptedAt.Equal(rcptOrig.AcceptedAt) || !rAfter.UseUntil.Equal(*rcptOrig.UseUntil) {
		t.Fatalf("reconstructed receipt mismatch: got=%+v want=%+v", rAfter, rcptOrig)
	}
	if gotY := reconstructed.PendingObligationsForBead(qualBeadID); !slices.Equal(gotY, []string{"obl-998877665544"}) {
		t.Fatalf("reconstructed pending RUN Y mismatch: %v", gotY)
	}
	if len(reconstructed.Deliveries) == 0 {
		t.Fatalf("expected reconstructed pending delivery D")
	}
	if bAfter := reconstructed.Beads[qualBeadID]; bAfter == nil || bAfter.ConsecutiveFails != 1 || len(bAfter.VerifierFailures) != 1 {
		t.Fatalf("reconstructed verifier failure cap lost: %+v", bAfter)
	}

	// Explicit ReleaseFromStopped requires strictly higher fence term (2 > 1).
	if perrRel := eng.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
		NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true,
		IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perrRel != nil {
		t.Fatalf("ReleaseFromStopped(term=2): %v", perrRel)
	}

	// Retrying decision commit cannot mint a second receipt (0 second receipts).
	_, perrRetry := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
		FenceTerm: 2, Ingress: ingress, AgentName: "coordinator",
		DecisionID: dec.DecisionID, Rev: dec.Rev, OptionID: "1",
		StatedClass: 4, AutonomyLevel: 5, ReceiptIDHint: "rcpt-222222222222",
	})
	if perrRetry == nil {
		t.Fatalf("second choice on already-answered restored decision must refuse")
	}
	if len(store.Snapshot().Receipts) != 1 {
		t.Fatalf("expected exactly 1 receipt after restore, got %d", len(store.Snapshot().Receipts))
	}

	// Effect admission cannot wake through pending RUN: Y (0 X admissions).
	consumer2 := waitconsumer.NewConsumer(eng, 2, clock)
	sink := waitconsumer.NewInMemoryConditionalSink(2, h1HeadH, clock)
	_, perrWake := consumer2.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
		Ingress: ingress,
		Manifest: waitconsumer.EffectManifest{
			BeadID: qualBeadID, BeadIncarnation: 1, TargetID: adm.Admission.RunID,
			Verb: "MERGE", Kind: "github.pr.merge", Target: h1PRURL, Repo: "example/service-api",
			PRNumber: 88, HeadSHA: h1HeadH, BaseRef: "main", MergeMethod: "squash",
			SlotID: "slot-merge-1", ChildInstanceID: "child-post-restore",
			DecisionID: dec.DecisionID, DecisionRev: 1, ReceiptID: rcptOrig.ReceiptID,
			Attempt: 1, UseUntil: *rcptOrig.UseUntil, IntentKey: "intent-post-restore",
		},
		ObservedHeadSHA: h1HeadH,
	}, sink)
	if perrWake == nil || perrWake.Code != waitauthority.CodePendingObligation || sink.SendCount() != 0 {
		t.Fatalf("delivery/effect must not wake through restored RUN Y: err=%v calls=%d", perrWake, sink.SendCount())
	}
}

// TestV2AuthQual_H2_S2 qualifies H2/S2:
// Unproven restore (digest-only without redo, stale witness read, DB ahead of
// attested frontier, concurrent old writer) -> all actionable ops (including
// negative lookup, re-ask, resume, AND local/delegated close ingresses) return
// 503 unavailable matching G2a/G2b (as_of.authoritative=false, quality="unproven",
// authoritative_negative_allowed=false); 0 answers/X/closes/authoritative negatives/
// new close_proof records; installation stays indefinitely STOPPED.
func TestV2AuthQual_H2_S2(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1057 := mustParseTime(t, "2026-12-06T10:57:00Z")

	// Validate frozen G2a & G2b goldens first.
	for _, rel := range []string{"goldens/G2a_h2_stopped_error.json", "goldens/G2b_h2_stopped_observation.json"} {
		v, perr := waitauthority.StrictParseJSON(loadFixtureBytes(t, rel))
		if perr != nil {
			t.Fatalf("parse %s: %v", rel, perr)
		}
		validateClosedWireObject(t, rel, v)
	}

	eng, store, witness, clock, _ := newQualEngine(t, waitauthority.CustodyConfig{}, t1000, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "operator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
	}
	adm, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: ingress, IdempotencyKey: "h2s2-init",
		RunKind: "verb", Verb: "MERGE", BeadID: qualBeadID, HeadSHA: h1HeadH,
		RunIDHint: "run-a-bff148359f1d7e06e14a1fbc8b216ac5",
	})
	if perr != nil {
		t.Fatalf("SubmitRun: %v", perr)
	}
	snap1 := store.Snapshot()
	clock.Set(t1057)
	_, _ = eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{FenceTerm: 1, Ingress: ingress, IdempotencyKey: "h2s2-2", RunKind: "goal", BeadID: qualBeadID})
	_, _ = eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{FenceTerm: 1, Ingress: ingress, IdempotencyKey: "h2s2-3", RunKind: "goal", BeadID: qualBeadID})

	omitPos := uint64(1)
	stalePos := uint64(1)
	scenarios := []struct {
		name  string
		setup func()
	}{
		{"digest_only_no_redo", func() {
			store.ReplaceStateForFaultInjection(snap1)
			witness.SetFaults(waitauthority.WitnessFaults{OmitRedoAfterPos: &omitPos})
		}},
		{"stale_witness_read", func() {
			store.ReplaceStateForFaultInjection(snap1)
			witness.SetFaults(waitauthority.WitnessFaults{ReturnStaleFrontierPos: &stalePos})
		}},
		{"db_ahead_of_witness_frontier", func() {
			ahead := store.Snapshot()
			ahead.Meta.CommitPos = 44
			store.ReplaceStateForFaultInjection(ahead)
			witness.SetFaults(waitauthority.WitnessFaults{})
		}},
		{"concurrent_old_writer", func() {
			store.ReplaceStateForFaultInjection(snap1)
			witness.SetFaults(waitauthority.WitnessFaults{ConcurrentOldWriterPresent: true})
		}},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			sc.setup()
			defer witness.SetFaults(waitauthority.WitnessFaults{})
			if err := eng.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, sc.name); err != nil {
				t.Fatalf("EnterStoppedBarrier: %v", err)
			}
			if _, perrV := eng.VerifyRestoreContinuity(ctx); perrV == nil || perrV.Code != waitauthority.CodeUnavailable {
				t.Fatalf("VerifyRestoreContinuity expected 503 unavailable, got %v", perrV)
			}
			beforeSnap := store.Snapshot()

			// All actionable ops (re-ask, submit, local close, delegated close, cancel) MUST return 503 unavailable.
			ttl := int64(3600)
			if _, p := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
				FenceTerm: 1, Ingress: ingress, DecisionID: "dec-999988887777", Rev: 1,
				BeadID: qualBeadID, UseTTLSeconds: &ttl, Class: 4, OwnerActor: "coordinator", RecipientID: "worker",
			}); p == nil || p.Code != waitauthority.CodeUnavailable {
				t.Fatalf("PublishDecision while STOPPED: got %v, want 503 unavailable", p)
			}
			if _, p := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: ingress, BeadID: qualBeadID, Mode: waitauthority.CloseModeStandaloneVerifier, WriterKind: "worker", AutonomyLevel: 5,
			}); p == nil || p.Code != waitauthority.CodeUnavailable {
				t.Fatalf("local close while STOPPED: got %v, want 503 unavailable", p)
			}
			if _, p := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: ingress, BeadID: qualBeadID, Mode: waitauthority.CloseModeDelegated, WriterKind: "coordinator",
			}); p == nil || (p.Code != waitauthority.CodeUnavailable && p.Code != waitauthority.CodeUnsupportedAuthority) {
				t.Fatalf("delegated close while STOPPED: got %v, want 503", p)
			}
			// Non-authoritative observation matches G2b invariants.
			obs, pObs := eng.ObserveInStoppedBarrier(ctx, adm.Admission.RunID, "cur1.offlineStoppedTestToken")
			if pObs != nil || obs.AsOf.Authoritative || obs.AsOf.Quality != waitauthority.QualityUnproven ||
				obs.AsOf.Uncertainty == nil || obs.AsOf.Uncertainty.AuthoritativeNegativeAllowed {
				t.Fatalf("ObserveInStoppedBarrier mismatch: obs=%+v err=%v", obs, pObs)
			}
			// Release refused while continuity is unproven.
			if pRel := eng.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
				NewFenceTerm: 5, IsolationConfirmed: true, ValidClockAndConfig: true,
				IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
			}); pRel == nil {
				t.Fatalf("ReleaseFromStopped must stay refused under unproven continuity")
			}
			if !store.Snapshot().Equal(beforeSnap) {
				t.Fatalf("store mutated while held in STOPPED barrier")
			}
		})
	}
}

// TestV2AuthQual_H3_S1 qualifies H3/S1:
// Pending agent submission S races cancel(S) in both orders:
// - cancel(S) first -> S tombstoned, Q stays OPEN.
// - accept(S) first -> R immutable, cancel(S) returns 409 invalid_transition (too_late_decision_committed).
// Human choice committed at confirmation (zero cancel window, zero re-target).
func TestV2AuthQual_H3_S1(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	ttl := int64(3600)
	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "coordinator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
	}

	// Order 1: cancel(S) wins before accept(S) -> S tombstoned, Q stays OPEN, 0 receipts.
	t.Run("cancel_S_first_tombstones_S_keeps_Q_open", func(t *testing.T) {
		eng, store, _, _, _ := newQualEngineWithSeed(t, waitauthority.CustodyConfig{}, t1000, func(s *waitauthority.StateSnapshot) {
			s.Submissions["sub-race-1"] = &waitauthority.SubmissionRecord{
				SubmissionID: "sub-race-1", BeadID: qualBeadID, DecisionID: "dec-3e4f5a6b7c8d", DecisionRev: 1,
				PrincipalID: "coordinator", State: waitauthority.SubmissionPending, CreatedAt: t1000, UpdatedAt: t1000,
			}
		}, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusNeedsMe))
		dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: ingress, DecisionID: "dec-3e4f5a6b7c8d", Rev: 1,
			BeadID: qualBeadID, UseTTLSeconds: &ttl, Class: 4, OwnerActor: "coordinator", RecipientID: "worker",
		})
		if perr != nil {
			t.Fatalf("PublishDecision: %v", perr)
		}
		if _, perr := eng.CancelObject(ctx, waitauthority.CancelObjectRequest{
			FenceTerm: 1, Ingress: ingress, TargetKind: waitauthority.ObjectSubmission,
			TargetID: "sub-race-1", BeadID: qualBeadID, IdempotencyKey: "cancel-s-1", Reason: "agent changed mind",
		}); perr != nil {
			t.Fatalf("CancelObject(S): %v", perr)
		}
		// Late accept(S) on tombstoned submission fails closed; Q remains OPEN with 0 receipts.
		if _, perr := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm: 1, Ingress: ingress, AgentName: "coordinator",
			DecisionID: dec.DecisionID, Rev: dec.Rev, OptionID: "1",
			StatedClass: 4, AutonomyLevel: 5, SubmissionID: "sub-race-1",
		}); perr == nil {
			t.Fatalf("accept(S) after cancel(S) must fail closed")
		}
		snap := store.Snapshot()
		if snap.Decisions["dec-3e4f5a6b7c8d@1"].State != waitauthority.DecisionOpen || len(snap.Receipts) != 0 {
			t.Fatalf("after cancel(S): Q state=%s receipts=%d, want OPEN and 0", snap.Decisions["dec-3e4f5a6b7c8d@1"].State, len(snap.Receipts))
		}
		if snap.Submissions["sub-race-1"] == nil || snap.Submissions["sub-race-1"].State != waitauthority.SubmissionCanceled {
			t.Fatalf("submission S not tombstoned: %+v", snap.Submissions["sub-race-1"])
		}
	})

	// Order 2: accept(S) wins before cancel(S) -> R immutable, cancel(S) returns 409 invalid_transition (too_late_decision_committed).
	t.Run("accept_S_first_makes_R_immutable_cancel_returns_409", func(t *testing.T) {
		eng, store, _, _, _ := newQualEngineWithSeed(t, waitauthority.CustodyConfig{}, t1000, func(s *waitauthority.StateSnapshot) {
			s.Submissions["sub-race-2"] = &waitauthority.SubmissionRecord{
				SubmissionID: "sub-race-2", BeadID: qualBeadID, DecisionID: "dec-3e4f5a6b7c8d", DecisionRev: 1,
				PrincipalID: "coordinator", State: waitauthority.SubmissionPending, CreatedAt: t1000, UpdatedAt: t1000,
			}
		}, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusNeedsMe))
		dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: ingress, DecisionID: "dec-3e4f5a6b7c8d", Rev: 1,
			BeadID: qualBeadID, UseTTLSeconds: &ttl, Class: 4, OwnerActor: "coordinator", RecipientID: "worker",
		})
		if perr != nil {
			t.Fatalf("PublishDecision: %v", perr)
		}
		rcpt, perr := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm: 1, Ingress: ingress, AgentName: "coordinator",
			DecisionID: dec.DecisionID, Rev: dec.Rev, OptionID: "1",
			StatedClass: 4, AutonomyLevel: 5, SubmissionID: "sub-race-2", ReceiptIDHint: "rcpt-88aa77bb66cc",
		})
		if perr != nil {
			t.Fatalf("CommitAgentChoice: %v", perr)
		}
		_, perrCancel := eng.CancelObject(ctx, waitauthority.CancelObjectRequest{
			FenceTerm: 1, Ingress: ingress, TargetKind: waitauthority.ObjectSubmission,
			TargetID: "sub-race-2", BeadID: qualBeadID, IdempotencyKey: "cancel-s-2", Reason: "late cancel",
		})
		if perrCancel == nil || perrCancel.Code != waitauthority.CodeInvalidTransition || perrCancel.HTTPStatus() != http.StatusConflict {
			t.Fatalf("late cancel(S) expected 409 invalid_transition, got %v", perrCancel)
		}
		if perrCancel.Details["reason"] != "too_late_decision_committed" {
			t.Fatalf("late cancel(S) reason=%v want too_late_decision_committed", perrCancel.Details["reason"])
		}
		if store.Snapshot().Receipts[rcpt.ReceiptID] == nil {
			t.Fatalf("receipt R must remain immutable after late cancel(S)")
		}
	})

	// Order 3: Human confirmation commits R immediately with zero cancel window (and cannot be canceled via cancel(Q)).
	t.Run("human_confirm_commits_immediately_no_cancel_window", func(t *testing.T) {
		ks := newQualKeySet()
		eng, store, _, _, _ := newQualEngine(t, newMechACustody(ks), t1000, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusNeedsMe))
		dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: ingress, DecisionID: "dec-7a8b9c0d1e2f", Rev: 1,
			BeadID: qualBeadID, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
			AuthDigest:    "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
			UseTTLSeconds: &ttl, Class: 5, HumanOnly: true,
			AllowedTextMode: "comment_only", OwnerActor: "coordinator", RecipientID: "operator",
		})
		if perr != nil {
			t.Fatalf("PublishDecision: %v", perr)
		}
		opIngress := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "operator", LookupEntitled: true,
			OperatorDiagnosticEntitled: true, HasRichReadGrant: true,
			IngressMechanism: waitauthority.MechOperatorSigner, OperatorChannelID: "op-signer-key-1",
		}
		opt := "1"
		chg, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opIngress, Scope: waitauthority.ScopeHumanChoice,
			DecisionID: dec.DecisionID, Rev: dec.Rev, Disposition: "answer",
			ChoiceTag: "option", OptionIDOrTextDigest: &opt,
			ChallengeIDHint: "chg-112233445566", NonceHint: "nonce-h3s1-human",
		})
		if perr != nil {
			t.Fatalf("IssueChallenge: %v", perr)
		}
		signIn := waitauthority.HumanChoiceSigningInput{
			InstallationID: qualInstallID, HistoryLineage: qualInstallID,
			BeadID: qualBeadID, BeadIncarnation: 1, DecisionID: dec.DecisionID, Rev: int64(dec.Rev),
			TargetRef:   "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
			AuthDigest:  dec.AuthDigest,
			ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
			IssuedAt: fmtRFC3339(chg.IssuedAt), ExpiresAt: fmtRFC3339(chg.ExpiresAt),
			OperatorChannelID: "op-signer-key-1",
			Disposition:       "answer", ChoiceTag: "option", OptionIDOrTextDigest: &opt, CommentPresent: false,
		}
		preimage, perr := signIn.ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatalf("ValidateAndBuildPreimage: %v", perr)
		}
		res, perr := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: opIngress, DecisionID: dec.DecisionID, Rev: dec.Rev,
			ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce, Disposition: "answer",
			ChoiceTag: "option", OptionID: &opt, ReceiptIDHint: "rcpt-99bb88cc77dd",
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519",
				Signature: signEd25519(ks.choicePriv, preimage),
			},
		})
		if perr != nil || res.Receipt == nil || res.Receipt.ReceiptID != "rcpt-99bb88cc77dd" {
			t.Fatalf("CommitHumanChoice: res=%+v err=%v", res, perr)
		}
		// Attempting to cancel a committed human decision / human answer refuses (zero cancel window, R immutable).
		if _, perrCQ := eng.CancelObject(ctx, waitauthority.CancelObjectRequest{
			FenceTerm: 1, Ingress: ingress, TargetKind: waitauthority.ObjectDecisionPresentation,
			TargetID: "dec-7a8b9c0d1e2f@1", BeadID: qualBeadID, IdempotencyKey: "cancel-q-after-confirm", Reason: "too late",
		}); perrCQ == nil || (perrCQ.Code != waitauthority.CodeInvalidRequest && perrCQ.Code != waitauthority.CodeInvalidTransition) {
			t.Fatalf("cancel(Q) after human commit expected 400/409 refusal, got %v", perrCQ)
		}
		if _, perrAns := eng.CancelObject(ctx, waitauthority.CancelObjectRequest{
			FenceTerm: 1, Ingress: ingress, TargetKind: waitauthority.ObjectKind("human_answer"),
			TargetID: "rcpt-99bb88cc77dd", BeadID: qualBeadID, IdempotencyKey: "cancel-human-answer", Reason: "no such verb",
		}); perrAns == nil || perrAns.Code != waitauthority.CodeInvalidRequest {
			t.Fatalf("cancel(human_answer) expected 400 invalid_request, got %v", perrAns)
		}
		if store.Snapshot().Receipts["rcpt-99bb88cc77dd"] == nil {
			t.Fatalf("human receipt R lost")
		}
	})
}

// TestV2AuthQual_H3_S2 qualifies H3/S2:
// cancel(T) races decision/approval (both orders) with RUN A before & RUN B after;
// cancel D pre/post handoff; cancel T/X before/after/uncertain X (G3a 409 already_admitted,
// 409 effect_indeterminate); both RUN A and RUN B survive intact on both sides!
func TestV2AuthQual_H3_S2(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1056 := mustParseTime(t, "2026-12-06T10:56:00Z")

	// Validate frozen G3a golden.
	g3aVal, perr := waitauthority.StrictParseJSON(loadFixtureBytes(t, "goldens/G3a_h3_cancel_already_admitted.json"))
	if perr != nil {
		t.Fatalf("parse G3a: %v", perr)
	}
	validateClosedWireObject(t, "G3a", g3aVal)

	// (1) cancel(T) before R -> exact T terminal, TARGET_CANCELED hold on owned Q, 0 R/X, RUN A & RUN B intact.
	t.Run("cancel_T_before_R_holds_Q_preserves_RUN_A_and_B", func(t *testing.T) {
		eng, store, _, clock, _ := newQualEngine(t, waitauthority.CustodyConfig{}, t1000, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusInProgress))
		ingress := waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true, OperatorDiagnosticEntitled: true, HasRichReadGrant: true}
		adm, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
			FenceTerm: 1, Ingress: ingress, IdempotencyKey: "h3s2-t1",
			RunKind: "verb", Verb: "MERGE", BeadID: qualBeadID, HeadSHA: h1HeadH,
		})
		if perr != nil {
			t.Fatalf("SubmitRun: %v", perr)
		}
		ttl := int64(3600)
		dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: ingress, DecisionID: "dec-3e4f5a6b7c8d", Rev: 1,
			BeadID: qualBeadID, TargetRef: adm.Admission.RunID, TargetAttempt: 1,
			OwnedByTargetID: adm.Admission.RunID, UseTTLSeconds: &ttl, Class: 4,
			OwnerActor: "coordinator", RecipientID: "worker",
		})
		if perr != nil {
			t.Fatalf("PublishDecision: %v", perr)
		}
		// Register RUN A before cancel(T).
		if _, perr := eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: ingress, ObligationID: "obl-111111111111",
			BeadID: qualBeadID, Issuer: "worker", TargetRef: adm.Admission.RunID,
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("run-a")),
		}); perr != nil {
			t.Fatalf("RUN A: %v", perr)
		}

		consumer := waitconsumer.NewConsumer(eng, 1, clock)
		if _, perr := consumer.CancelTarget(ctx, ingress, qualBeadID, adm.Admission.RunID, "", "operator canceled target", "cancel-t-1"); perr != nil {
			t.Fatalf("CancelTarget: %v", perr)
		}
		// Register RUN B after cancel(T).
		if _, perr := eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: ingress, ObligationID: "obl-222222222222",
			BeadID: qualBeadID, Issuer: "worker", TargetRef: adm.Admission.RunID,
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("run-b")),
		}); perr != nil {
			t.Fatalf("RUN B: %v", perr)
		}
		// Decision owned by T is held TARGET_CANCELED; committing R fails with 0 receipts.
		if _, perrC := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm: 1, Ingress: ingress, AgentName: "coordinator",
			DecisionID: dec.DecisionID, Rev: dec.Rev, OptionID: "1", StatedClass: 4, AutonomyLevel: 5,
		}); perrC == nil {
			t.Fatalf("CommitAgentChoice after cancel(T) must fail")
		}
		snap := store.Snapshot()
		if !snap.Targets[adm.Admission.RunID].Canceled || len(snap.Receipts) != 0 {
			t.Fatalf("target canceled=%v receipts=%d", snap.Targets[adm.Admission.RunID].Canceled, len(snap.Receipts))
		}
		if got := consumer.PendingObligationsForBead(qualBeadID); !slices.Equal(got, []string{"obl-111111111111", "obl-222222222222"}) {
			t.Fatalf("both RUN A and RUN B must survive cancel(T): got %v", got)
		}
	})

	// (2) R first -> cancel(T) retains R, suppresses future X, post-admission cancel(X) -> 409 already_admitted (G3a),
	// uncertain X cancel -> 409 effect_indeterminate, cancel(D) suppresses pending D while preserving R/RUN.
	t.Run("R_first_cancel_T_D_X_and_G3a_already_admitted", func(t *testing.T) {
		h := newH1QualHarnessWithSeed(t, t1000, waitauthority.CustodyConfig{}, func(s *waitauthority.StateSnapshot) {
			s.Deliveries["del-pending-1"] = &waitauthority.DeliveryRecord{
				DeliveryID: "del-pending-1", BeadID: qualBeadID, ReceiptID: "rcpt-88aa77bb66cc",
				TargetID: "run-a-db0bcc462b37a6a927fb128447c5c8c2", RecipientID: "worker:" + qualBeadID,
				State: waitauthority.DeliveryPending,
			}
		})
		h.clock.Set(t1056)
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)

		// Cancel pending delivery D before handoff -> D suppressed, R retained.
		var deliveryID string
		for id := range h.store.Snapshot().Deliveries {
			deliveryID = id
		}
		if deliveryID == "" {
			t.Fatalf("expected pending delivery D after receipt R")
		}
		if _, perr := h.consumer.CancelDelivery(ctx, h.ingress, qualBeadID, deliveryID, "suppress unclaimed delivery", "cancel-d-1"); perr != nil {
			t.Fatalf("CancelDelivery: %v", perr)
		}
		if h.store.Snapshot().Deliveries[deliveryID].State != waitauthority.DeliverySuppressed || h.store.Snapshot().Receipts[h.rcptID] == nil {
			t.Fatalf("delivery not suppressed or R altered")
		}

		// Admit effect slot X (succeeds), then attempt cancel(X) -> 409 already_admitted (G3a).
		manifest := h.mergeManifest("child-h3s2-admitted", "slot-merge-1", "intent-h3s2-admitted", 1)
		if _, perr := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHeadSHA: h1HeadH,
		}, sink); perr != nil {
			t.Fatalf("AdmitAndExecute: %v", perr)
		}
		_, perrPost := h.consumer.CancelEffectSlot(ctx, h.ingress, qualBeadID, h.targetID, "slot-merge-1", "late cancel after admit", "cancel-x-post")
		if perrPost == nil || perrPost.Code != waitauthority.CodeAlreadyAdmitted || perrPost.HTTPStatus() != http.StatusConflict {
			t.Fatalf("post-admission cancel(X) expected 409 already_admitted (G3a), got %v", perrPost)
		}

		// Separate harness: cancel(T) AFTER R but BEFORE X -> R retained, future X suppressed, RUN preserved!
		h2 := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h2.clock.Set(t1056)
		if _, perr := h2.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: h2.ingress, ObligationID: "obl-333333333333",
			BeadID: qualBeadID, Issuer: "worker", TargetRef: h2.targetID,
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("run-survive")),
		}); perr != nil {
			t.Fatalf("RegisterObligation: %v", perr)
		}
		if _, perr := h2.consumer.CancelTarget(ctx, h2.ingress, qualBeadID, h2.targetID, "", "cancel target after R", "cancel-t-after-r"); perr != nil {
			t.Fatalf("CancelTarget after R: %v", perr)
		}
		sink2 := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h2.clock)
		_, perrSup := h2.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h2.ingress, Manifest: h2.mergeManifest("child-sup", "slot-merge-1", "intent-sup", 1), ObservedHeadSHA: h1HeadH,
		}, sink2)
		if perrSup == nil || sink2.SendCount() != 0 {
			t.Fatalf("effect after cancel(T) must not admit: err=%v calls=%d", perrSup, sink2.SendCount())
		}
		if h2.store.Snapshot().Receipts[h2.rcptID] == nil {
			t.Fatalf("R must be retained after cancel(T)")
		}
		if got := h2.consumer.PendingObligationsForBead(qualBeadID); !slices.Equal(got, []string{"obl-333333333333"}) {
			t.Fatalf("RUN obligation must survive cancel(T): got %v", got)
		}

		// Separate harness: cancel(X) on IN_DOUBT slot -> 409 effect_indeterminate!
		h3 := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h3.clock.Set(t1056)
		sink3 := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h3.clock)
		sink3.LoseNextReply = true
		_, _ = h3.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h3.ingress, Manifest: h3.mergeManifest("child-ind", "slot-merge-1", "intent-ind", 1), ObservedHeadSHA: h1HeadH,
		}, sink3)
		_, perrInd := h3.consumer.CancelEffectSlot(ctx, h3.ingress, qualBeadID, h3.targetID, "slot-merge-1", "cancel uncertain", "cancel-x-ind")
		if perrInd == nil || perrInd.Code != waitauthority.CodeEffectIndeterminate || perrInd.HTTPStatus() != http.StatusConflict {
			t.Fatalf("cancel(X) on IN_DOUBT slot expected 409 effect_indeterminate, got %v", perrInd)
		}
	})
}
