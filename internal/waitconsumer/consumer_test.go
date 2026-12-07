package waitconsumer

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

const (
	testHeadH  = "3d281b0b378cf6013303f6ffa64f32467adac775"
	testHeadH2 = "9999999999999999999999999999999999999999"
	testPRURL  = "https://github.com/example/service-api/pull/88"
)

type consumerFixture struct {
	engine   *waitauthority.Engine
	store    *waitauthority.MemoryStore
	witness  *waitauthority.InMemoryWitness
	clock    *waitauthority.FixedClock
	consumer *Consumer
	ingress  waitauthority.IngressContext
	targetID string
	decID    string
	rcptID   string
	useUntil time.Time
}

func newConsumerFixture(t *testing.T, baseNow time.Time, seed ...func(*waitauthority.StateSnapshot)) *consumerFixture {
	t.Helper()
	ctx := context.Background()

	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:   "inst-auth-0000000000000001",
		HistoryLineage:   "inst-auth-0000000000000001",
		Epoch:            1,
		FenceTerm:        1,
		Mode:             waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:       waitauthority.ProtocolVersion,
		Barrier:          waitauthority.BarrierActive,
		ContinuityProved: true,
	})
	specs, critDig := CanonicalCriterionSpecs([]string{"tests pass", "lint clean"})
	snap.Beads["work-0142"] = &waitauthority.BeadRecord{
		BeadID:            "work-0142",
		Kind:              waitauthority.BeadKindTask,
		Incarnation:       1,
		Status:            waitauthority.BeadStatusInProgress,
		CriteriaRev:       1,
		CriteriaDigest:    critDig,
		RequestedCriteria: specs,
		DeliverableDigest: ComputeFrozenArtifactDigest([]byte("deliverable-v1")),
	}
	for _, fn := range seed {
		if fn != nil {
			fn(snap)
		}
	}
	store := waitauthority.NewMemoryStore(snap)
	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	clock := waitauthority.NewFixedClock(baseNow)
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, store, witness, clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "coordinator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
	}

	// Submit parent target T (MERGE PR88 at head H, attempt 1).
	adm, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm:      1,
		Ingress:        ingress,
		IdempotencyKey: "run-merge-pr88-1",
		RunKind:        "verb",
		Verb:           "MERGE",
		BeadID:         "work-0142",
		HeadSHA:        testHeadH,
		RunIDHint:      "run-a-db0bcc462b37a6a927fb128447c5c8c2",
	})
	if perr != nil {
		t.Fatalf("SubmitRun: %v", perr)
	}
	targetID := adm.Admission.RunID

	// Publish decision Q bound to target T with 1h TTL (accepted_at=10:00 -> use_until=11:00).
	ttl := int64(3600)
	dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm:       1,
		Ingress:         ingress,
		DecisionID:      "dec-3e4f5a6b7c8d",
		Rev:             1,
		BeadID:          "work-0142",
		TargetRef:       targetID,
		TargetAttempt:   1,
		OwnedByTargetID: targetID,
		UseTTLSeconds:   &ttl,
		Class:           4,
		OwnerActor:      "coordinator",
		RecipientID:     "worker:work-0142",
	})
	if perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}

	// Commit receipt R at baseNow (10:00Z -> use_until = 11:00Z).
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

	return &consumerFixture{
		engine:   eng,
		store:    store,
		witness:  witness,
		clock:    clock,
		consumer: NewConsumer(eng, 1, clock),
		ingress:  ingress,
		targetID: targetID,
		decID:    dec.DecisionID,
		rcptID:   rcpt.ReceiptID,
		useUntil: rcpt.UseUntil.UTC(),
	}
}

func (f *consumerFixture) mergeManifest(childID, slotID, intentKey string, attempt int) EffectManifest {
	return EffectManifest{
		BeadID:          "work-0142",
		BeadIncarnation: 1,
		TargetID:        f.targetID,
		Verb:            "MERGE",
		Kind:            "github.pr.merge",
		Target:          testPRURL,
		Repo:            "example/service-api",
		PRNumber:        88,
		HeadSHA:         testHeadH,
		BaseRef:         "main",
		MergeMethod:     "squash",
		SlotID:          slotID,
		ChildInstanceID: childID,
		DecisionID:      f.decID,
		DecisionRev:     1,
		ReceiptID:       f.rcptID,
		Attempt:         attempt,
		UseUntil:        f.useUntil,
		IntentKey:       intentKey,
	}
}

// H1/S1: Exact admission at 10:56 (< 11:00) + SEPARATE unused-slot equality refusal at 11:00.
func TestWaitConsumer_H1S1_ExactAdmissionAndSeparateUnusedSlotEqualityRefusal(t *testing.T) {
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	// History A: child materialized at 10:55, first use at 10:56 (< use_until 11:00) -> exactly 1 admission.
	histA := newConsumerFixture(t, base)
	sinkA := NewInMemoryConditionalSink(1, testHeadH, histA.clock)
	histA.clock.Set(base.Add(56 * time.Minute)) // 10:56:00Z
	outA, perr := histA.consumer.AdmitAndExecute(context.Background(), ExecuteRequest{
		Ingress:         histA.ingress,
		Manifest:        histA.mergeManifest("child-k-a", "slot-x", "intent-a-1", 1),
		ObservedHeadSHA: testHeadH,
	}, sinkA)
	if perr != nil {
		t.Fatalf("History A (10:56) expected admission, got %v", perr)
	}
	if outA.State != waitauthority.EffectSucceeded || sinkA.SendCount() != 1 || sinkA.AppliedCount() != 1 {
		t.Fatalf("History A unexpected outcome: %+v sends=%d applied=%d", outA, sinkA.SendCount(), sinkA.AppliedCount())
	}

	// Separate Unused-Slot History B: identical R (10:00 / 11:00), ZERO prior use of slot-x,
	// first use at exact equality 11:00:00Z -> 0 admissions (410 decision_expired)!
	histB := newConsumerFixture(t, base)
	sinkB := NewInMemoryConditionalSink(1, testHeadH, histB.clock)
	histB.clock.Set(base.Add(60 * time.Minute)) // 11:00:00Z exact equality!
	outB, perr := histB.consumer.AdmitAndExecute(context.Background(), ExecuteRequest{
		Ingress:         histB.ingress,
		Manifest:        histB.mergeManifest("child-k-b", "slot-x", "intent-b-1", 1),
		ObservedHeadSHA: testHeadH,
	}, sinkB)
	if perr == nil || perr.Code != waitauthority.CodeDecisionExpired || perr.HTTPStatus() != http.StatusGone {
		t.Fatalf("History B (11:00 equality) expected 410 decision_expired, got out=%+v err=%v", outB, perr)
	}
	if sinkB.SendCount() != 0 || sinkB.AppliedCount() != 0 {
		t.Fatalf("History B must perform 0 sink sends, got sends=%d applied=%d", sinkB.SendCount(), sinkB.AppliedCount())
	}
}

// H1/S2: Intervening RUN: (even after RAN:), H->H2->H head drift, attempt2,
// duplicate child_instance_id, standalone spoof, and unfenceable/revocable-only sinks.
func TestWaitConsumer_H1S2_InterveningStateStandaloneSpoofAndUnfenceableSink(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	t.Run("intervening RUN after consent bars admission and never springs back", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		f.clock.Set(base.Add(5 * time.Minute))

		// Inject RUN: Y after receipt R while paused after precheck before sink.
		_, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        f.mergeManifest("child-run-1", "slot-1", "intent-run-1", 1),
			ObservedHeadSHA: testHeadH,
			PreAdmitHook: func() {
				_, rerr := f.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
					FenceTerm:     1,
					Ingress:       f.ingress,
					ObligationID:  "obl-223344556677",
					BeadID:        "work-0142",
					Issuer:        "coordinator",
					TargetRef:     "work-0142",
					CommandDigest: ComputeFrozenArtifactDigest([]byte("run-y")),
				})
				if rerr != nil {
					t.Errorf("RegisterObligation: %v", rerr)
				}
			},
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodePendingObligation {
			t.Fatalf("expected 409 pending_obligation, got %v", perr)
		}
		if sink.SendCount() != 0 {
			t.Fatalf("expected 0 sends, got %d", sink.SendCount())
		}
		// RUN: Y must remain intact.
		if got := f.consumer.PendingObligationsForBead("work-0142"); !slices.Equal(got, []string{"obl-223344556677"}) {
			t.Fatalf("pending obligations = %v, want [obl-223344556677]", got)
		}
	})

	t.Run("head drift H -> H2 -> H permanently invalidates approval", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		f.clock.Set(base.Add(5 * time.Minute))

		// Observe drift to H2, then revert back to H.
		if _, perr := f.engine.ObserveTargetHead(ctx, 1, f.ingress, f.targetID, testHeadH2); perr != nil {
			t.Fatalf("ObserveTargetHead(H2): %v", perr)
		}
		if _, perr := f.engine.ObserveTargetHead(ctx, 1, f.ingress, f.targetID, testHeadH); perr != nil {
			t.Fatalf("ObserveTargetHead(H): %v", perr)
		}

		// Attempting to admit after H returned MUST still fail with 0 sends.
		_, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        f.mergeManifest("child-drift-1", "slot-1", "intent-drift-1", 1),
			ObservedHeadSHA: testHeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeInvalidTransition {
			t.Fatalf("H->H2->H expected 409 invalid_transition, got %v", perr)
		}
		if sink.SendCount() != 0 {
			t.Fatalf("expected 0 sends after head drift, got %d", sink.SendCount())
		}
	})

	t.Run("attempt2 and duplicate child_instance_id refused", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		f.clock.Set(base.Add(5 * time.Minute))

		// Wrong attempt2 must refuse.
		_, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        f.mergeManifest("child-att2", "slot-1", "intent-att2", 2),
			ObservedHeadSHA: testHeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeInvalidTransition {
			t.Fatalf("attempt2 expected 409 invalid_transition, got %v", perr)
		}
		if sink.SendCount() != 0 {
			t.Fatalf("attempt2 expected 0 sends, got %d", sink.SendCount())
		}

		// First valid admission on slot-1 succeeds.
		if _, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        f.mergeManifest("child-unique-1", "slot-1", "intent-u1", 1),
			ObservedHeadSHA: testHeadH,
		}, sink); perr != nil {
			t.Fatalf("first admission failed: %v", perr)
		}

		// Reusing the same non-reusable child_instance_id on another slot MUST refuse.
		_, perr = f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        f.mergeManifest("child-unique-1", "slot-2", "intent-u2", 1),
			ObservedHeadSHA: testHeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeAlreadyAdmitted {
			t.Fatalf("duplicate child_instance_id expected 409 already_admitted, got %v", perr)
		}
		if sink.SendCount() != 1 {
			t.Fatalf("expected exactly 1 total sink send, got %d", sink.SendCount())
		}
	})

	t.Run("standalone spoof omitting parent fails closed", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		f.clock.Set(base.Add(5 * time.Minute))

		m := f.mergeManifest("child-spoof", "slot-1", "intent-spoof", 1)
		m.ReceiptID = ""
		_, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        m,
			ObservedHeadSHA: testHeadH,
			Standalone:      true,
			StandaloneProof: "claimed-standalone",
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeNotAuthorized {
			t.Fatalf("standalone spoof expected 403 not_authorized, got %v", perr)
		}
		if sink.SendCount() != 0 {
			t.Fatalf("standalone spoof expected 0 sends, got %d", sink.SendCount())
		}
	})

	t.Run("unfenceable and revocable-only sinks disable slot with 503 and 0 sends", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sink *UnfenceableSink
		}{
			{"unfenceable", &UnfenceableSink{}},
			{"revocable_queue_only", &UnfenceableSink{RevocableQueueOnly: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newConsumerFixture(t, base)
				f.clock.Set(base.Add(5 * time.Minute))
				_, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
					Ingress:         f.ingress,
					Manifest:        f.mergeManifest("child-unfence", "slot-1", "intent-unfence", 1),
					ObservedHeadSHA: testHeadH,
				}, tc.sink)
				if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
					t.Fatalf("%s expected 503 unsupported_authority, got %v", tc.name, perr)
				}
				if gotState, _ := perr.Details["state"].(string); gotState != string(waitauthority.EffectDisabled) {
					t.Fatalf("%s expected details.state=disabled, got %+v", tc.name, perr.Details)
				}
				if tc.sink.SendCount() != 0 {
					t.Fatalf("%s expected 0 sink sends, got %d", tc.name, tc.sink.SendCount())
				}
			})
		}
	})
}

// H1/S3: Lost sink reply (IN_DOUBT) correlated read-only probe, proven-applied,
// bounded single same-key retry, and unprovable/changed-gate refusal.
func TestWaitConsumer_H1S3_InDoubtCorrelatedProbeAndBoundedRetry(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	t.Run("probe proves applied -> succeeded with 0 resends", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = true
		f.clock.Set(base.Add(5 * time.Minute))

		manifest := f.mergeManifest("child-indoubt-1", "slot-1", "intent-indoubt-1", 1)
		out, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        manifest,
			ObservedHeadSHA: testHeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate || out.State != waitauthority.EffectIndeterminate {
			t.Fatalf("expected 409 effect_indeterminate, got out=%+v err=%v", out, perr)
		}
		if sink.SendCount() != 1 {
			t.Fatalf("expected 1 initial send, got %d", sink.SendCount())
		}

		// Correlated read-only probe proves applied -> records succeeded with 0 resends.
		recOut, recErr := f.consumer.RecoverInDoubt(ctx, RecoverRequest{
			Ingress:      f.ingress,
			Manifest:     manifest,
			ObservedHead: testHeadH,
			RetryAllowed: true,
			MaxRetries:   1,
		}, sink)
		if recErr != nil {
			t.Fatalf("RecoverInDoubt expected success, got %v", recErr)
		}
		if recOut.State != waitauthority.EffectSucceeded || recOut.Retries != 0 || sink.SendCount() != 1 || sink.ProbeCount() != 1 {
			t.Fatalf("unexpected recovery: out=%+v sends=%d probes=%d", recOut, sink.SendCount(), sink.ProbeCount())
		}
	})

	t.Run("probe proves not accepted + delayed sends excluded + gates live -> max 1 same-key retry", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = false
		sink.DelayedSendsExcluded = true
		f.clock.Set(base.Add(5 * time.Minute))

		manifest := f.mergeManifest("child-indoubt-2", "slot-1", "intent-indoubt-2", 1)
		_, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        manifest,
			ObservedHeadSHA: testHeadH,
		}, sink)
		if perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected 409 effect_indeterminate, got %v", perr)
		}

		recOut, recErr := f.consumer.RecoverInDoubt(ctx, RecoverRequest{
			Ingress:      f.ingress,
			Manifest:     manifest,
			ObservedHead: testHeadH,
			RetryAllowed: true,
			MaxRetries:   1,
		}, sink)
		if recErr != nil {
			t.Fatalf("RecoverInDoubt same-key retry failed: %v", recErr)
		}
		if recOut.State != waitauthority.EffectSucceeded || recOut.Retries != 1 || sink.SendCount() != 2 || sink.AppliedCount() != 1 {
			t.Fatalf("unexpected retry outcome: out=%+v sends=%d applied=%d", recOut, sink.SendCount(), sink.AppliedCount())
		}
	})

	t.Run("unprovable, conflicting, delayed-not-excluded, changed-gate, or new-receipt stays 409 with 0 resends", func(t *testing.T) {
		cases := []struct {
			name  string
			setup func(f *consumerFixture, sink *InMemoryConditionalSink, req *RecoverRequest)
		}{
			{
				name: "delayed_sends_not_excluded",
				setup: func(_ *consumerFixture, sink *InMemoryConditionalSink, _ *RecoverRequest) {
					sink.DelayedSendsExcluded = false
				},
			},
			{
				name: "conflicting_ambiguous_probe",
				setup: func(_ *consumerFixture, sink *InMemoryConditionalSink, _ *RecoverRequest) {
					sink.ConflictingProbeState = true
				},
			},
			{
				name: "retention_expired",
				setup: func(_ *consumerFixture, sink *InMemoryConditionalSink, _ *RecoverRequest) {
					sink.RetentionExpired = true
				},
			},
			{
				name: "intervening_run_obligation",
				setup: func(f *consumerFixture, _ *InMemoryConditionalSink, _ *RecoverRequest) {
					_, _ = f.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
						FenceTerm:     1,
						Ingress:       f.ingress,
						ObligationID:  "obl-998877665544",
						BeadID:        "work-0142",
						Issuer:        "coordinator",
						TargetRef:     "work-0142",
						CommandDigest: ComputeFrozenArtifactDigest([]byte("gate-changed")),
					})
				},
			},
			{
				name: "new_receipt_forbidden_before_reconcile",
				setup: func(_ *consumerFixture, _ *InMemoryConditionalSink, req *RecoverRequest) {
					req.NewReceiptUsed = true
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newConsumerFixture(t, base)
				sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
				sink.LoseNextReply = true
				sink.LoseReplyApplied = false
				f.clock.Set(base.Add(5 * time.Minute))

				manifest := f.mergeManifest("child-hold-"+tc.name, "slot-1", "intent-hold-"+tc.name, 1)
				_, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
					Ingress:         f.ingress,
					Manifest:        manifest,
					ObservedHeadSHA: testHeadH,
				}, sink)
				if perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate {
					t.Fatalf("initial IN_DOUBT expected 409, got %v", perr)
				}

				recReq := RecoverRequest{
					Ingress:      f.ingress,
					Manifest:     manifest,
					ObservedHead: testHeadH,
					RetryAllowed: true,
					MaxRetries:   1,
				}
				tc.setup(f, sink, &recReq)

				_, recErr := f.consumer.RecoverInDoubt(ctx, recReq, sink)
				if recErr == nil || recErr.Code != waitauthority.CodeEffectIndeterminate {
					t.Fatalf("%s expected 409 effect_indeterminate, got %v", tc.name, recErr)
				}
				if sink.SendCount() != 1 {
					t.Fatalf("%s expected 0 resends (sendCount=1), got %d", tc.name, sink.SendCount())
				}
			})
		}
	})
}

// H3/S1 & H3/S2: Object-specific cancel S/T/D/X preserving R and RUN A/RUN B.
func TestWaitConsumer_H3_ObjectSpecificCancelAndRunSurvival(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	t.Run("H3/S1 cancel S before accept vs after accept + no cancel-answer verb + layer2 refusal", func(t *testing.T) {
		f := newConsumerFixture(t, base, func(snap *waitauthority.StateSnapshot) {
			snap.Submissions["sub-1"] = &waitauthority.SubmissionRecord{
				SubmissionID: "sub-1",
				BeadID:       "work-0142",
				DecisionID:   "dec-112233445566",
				DecisionRev:  1,
				PrincipalID:  "coordinator",
				State:        waitauthority.SubmissionPending,
				CreatedAt:    base,
				UpdatedAt:    base,
			}
			snap.Submissions["sub-2"] = &waitauthority.SubmissionRecord{
				SubmissionID: "sub-2",
				BeadID:       "work-0142",
				DecisionID:   "dec-112233445566",
				DecisionRev:  1,
				PrincipalID:  "coordinator",
				State:        waitauthority.SubmissionPending,
				CreatedAt:    base,
				UpdatedAt:    base,
			}
		})

		// Publish decision Q bound to work-0142 for S1/S2 race.
		ttl := int64(3600)
		dec, perr := f.engine.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm:     1,
			Ingress:       f.ingress,
			DecisionID:    "dec-112233445566",
			Rev:           1,
			BeadID:        "work-0142",
			TargetRef:     "work-0142",
			TargetAttempt: 1,
			UseTTLSeconds: &ttl,
			Class:         4,
			OwnerActor:    "coordinator",
			RecipientID:   "worker:work-0142",
		})
		if perr != nil {
			t.Fatalf("PublishDecision: %v", perr)
		}

		// Layer-2 default-operator refusal on cancel.
		if _, perr := f.consumer.CancelObject(ctx, CancelRequest{
			Ingress:                      f.ingress,
			TargetKind:                   waitauthority.ObjectSubmission,
			TargetID:                     "sub-1",
			BeadID:                       "work-0142",
			Reason:                       "layer2 spoof",
			IdempotencyKey:               "cnl-l2",
			Layer2DefaultOperatorRefused: true,
		}); perr == nil || perr.Code != waitauthority.CodeNotAuthorized {
			t.Fatalf("layer2 cancel expected 403, got %v", perr)
		}

		// No "cancel human answer" verb.
		if _, perr := f.consumer.CancelObject(ctx, CancelRequest{
			Ingress:        f.ingress,
			TargetKind:     waitauthority.ObjectKind("human_answer"),
			TargetID:       f.rcptID,
			BeadID:         "work-0142",
			Reason:         "cancel human answer",
			IdempotencyKey: "cnl-ans",
		}); perr == nil || perr.Code != waitauthority.CodeInvalidRequest {
			t.Fatalf("cancel human answer expected 400 invalid_request, got %v", perr)
		}

		// Cancel S1 before acceptance -> tombstoned, Q stays OPEN.
		cnl, perr := f.consumer.CancelSubmission(ctx, f.ingress, "work-0142", "sub-1", "withdrawn", "cnl-sub-1")
		if perr != nil || cnl.Disposition != "canceled" {
			t.Fatalf("CancelSubmission(sub-1) = %+v, %v", cnl, perr)
		}
		if _, perr := f.engine.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm:     1,
			Ingress:       f.ingress,
			AgentName:     "coordinator",
			DecisionID:    dec.DecisionID,
			Rev:           dec.Rev,
			OptionID:      "1",
			StatedClass:   4,
			AutonomyLevel: 5,
			SubmissionID:  "sub-1",
		}); perr == nil {
			t.Fatal("canceled submission sub-1 must not commit")
		}

		// S2 wins acceptance -> R immutable, subsequent cancel(S2) returns 409 too_late_decision_committed.
		rcpt2, perr := f.engine.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
			FenceTerm:     1,
			Ingress:       f.ingress,
			AgentName:     "coordinator",
			DecisionID:    dec.DecisionID,
			Rev:           dec.Rev,
			OptionID:      "1",
			StatedClass:   4,
			AutonomyLevel: 5,
			SubmissionID:  "sub-2",
		})
		if perr != nil || rcpt2 == nil {
			t.Fatalf("CommitAgentChoice(sub-2): %v", perr)
		}
		_, perr = f.consumer.CancelSubmission(ctx, f.ingress, "work-0142", "sub-2", "too late", "cnl-sub-2")
		if perr == nil || perr.Code != waitauthority.CodeInvalidTransition {
			t.Fatalf("cancel after commit expected 409 invalid_transition, got %v", perr)
		}
		if reason, _ := perr.Details["reason"].(string); reason != "too_late_decision_committed" {
			t.Fatalf("expected reason=too_late_decision_committed, got %+v", perr.Details)
		}
	})

	t.Run("H3/S2 cancel T/D/X preserves R and RUN A / RUN B", func(t *testing.T) {
		f := newConsumerFixture(t, base, func(snap *waitauthority.StateSnapshot) {
			snap.Deliveries["del-pending"] = &waitauthority.DeliveryRecord{
				DeliveryID: "del-pending", BeadID: "work-0142", ReceiptID: "rcpt-88aa77bb66cc", TargetID: "run-a-db0bcc462b37a6a927fb128447c5c8c2",
				RecipientID: "worker:work-0142", State: waitauthority.DeliveryPending,
			}
			snap.Deliveries["del-done"] = &waitauthority.DeliveryRecord{
				DeliveryID: "del-done", BeadID: "work-0142", ReceiptID: "rcpt-88aa77bb66cc", TargetID: "run-a-db0bcc462b37a6a927fb128447c5c8c2",
				RecipientID: "worker:work-0142", State: waitauthority.DeliveryDelivered,
			}
			snap.Deliveries["del-claimed"] = &waitauthority.DeliveryRecord{
				DeliveryID: "del-claimed", BeadID: "work-0142", ReceiptID: "rcpt-88aa77bb66cc", TargetID: "run-a-db0bcc462b37a6a927fb128447c5c8c2",
				RecipientID: "worker:work-0142", State: waitauthority.DeliveryClaimed,
			}
		})
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)

		// Admit slot-admitted BEFORE RUN A & cancel.
		f.clock.Set(base.Add(5 * time.Minute))
		if _, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f.ingress,
			Manifest:        f.mergeManifest("child-admit-1", "slot-1", "intent-admit-1", 1),
			ObservedHeadSHA: testHeadH,
		}, sink); perr != nil {
			t.Fatalf("AdmitAndExecute(slot-1): %v", perr)
		}

		// Register RUN A before cancel.
		if _, perr := f.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm:     1,
			Ingress:       f.ingress,
			ObligationID:  "obl-223344556677",
			BeadID:        "work-0142",
			Issuer:        "coordinator",
			TargetRef:     "work-0142",
			CommandDigest: ComputeFrozenArtifactDigest([]byte("run-a")),
		}); perr != nil {
			t.Fatalf("RegisterObligation(RUN A): %v", perr)
		}

		// Cancel already-admitted slot-1 -> 409 already_admitted with pending_obligations_unchanged (G3 Block 1).
		_, perr := f.consumer.CancelEffectSlot(ctx, f.ingress, "work-0142", f.targetID, "slot-1", "too late", "cnl-slot-1")
		if perr == nil || perr.Code != waitauthority.CodeAlreadyAdmitted {
			t.Fatalf("cancel admitted slot expected 409 already_admitted, got %v", perr)
		}

		if c, perr := f.consumer.CancelDelivery(ctx, f.ingress, "work-0142", "del-pending", "stop delivery", "cnl-d1"); perr != nil || c.Disposition != "delivery_suppressed" {
			t.Fatalf("cancel pending delivery = %+v, %v", c, perr)
		}
		if _, perr := f.consumer.CancelDelivery(ctx, f.ingress, "work-0142", "del-done", "stop delivered", "cnl-d2"); perr == nil || perr.Code != waitauthority.CodeInvalidTransition {
			t.Fatalf("cancel delivered expected 409 invalid_transition, got %v", perr)
		}
		if c, perr := f.consumer.CancelDelivery(ctx, f.ingress, "work-0142", "del-claimed", "stop in-flight", "cnl-d3"); perr != nil || c.Disposition != "delivery_unknown" {
			t.Fatalf("cancel claimed delivery = %+v, %v", c, perr)
		}

		// Mismatched expected stamp refuses cleanly before mutating target.
		if _, perr := f.consumer.CancelTarget(ctx, f.ingress, "work-0142", f.targetID, "cancel_gen:999", "stale stamp", "cnl-t-bad"); perr == nil || perr.Code != waitauthority.CodeInvalidTransition {
			t.Fatalf("CancelTarget with stale stamp expected 409, got %v", perr)
		}

		// Cancel target T AFTER slot-1 was admitted -> 409 already_admitted (G3 Block 1)!
		if _, perr := f.consumer.CancelTarget(ctx, f.ingress, "work-0142", f.targetID, "cancel_gen:1", "too late target cancel", "cnl-t-late"); perr == nil || perr.Code != waitauthority.CodeAlreadyAdmitted {
			t.Fatalf("CancelTarget after admission expected 409 already_admitted, got %v", perr)
		}

		// Separate target T2 where R is committed BEFORE X -> cancel(T2) succeeds, preserves R and RUN A / RUN B, and bars X!
		f2 := newConsumerFixture(t, base)
		sink2 := NewInMemoryConditionalSink(1, testHeadH, f2.clock)
		if _, perr := f2.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm:     1,
			Ingress:       f2.ingress,
			ObligationID:  "obl-223344556677",
			BeadID:        "work-0142",
			Issuer:        "coordinator",
			TargetRef:     "work-0142",
			CommandDigest: ComputeFrozenArtifactDigest([]byte("run-a")),
		}); perr != nil {
			t.Fatalf("RegisterObligation(RUN A on f2): %v", perr)
		}
		if c, perr := f2.consumer.CancelTarget(ctx, f2.ingress, "work-0142", f2.targetID, "cancel_gen:1", "operator stopped target before X", "cnl-t2"); perr != nil || c.Disposition != "target_canceled" {
			t.Fatalf("CancelTarget(f2 before X) = %+v, %v", c, perr)
		}
		// Register RUN B after cancel.
		if _, perr := f2.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm:     1,
			Ingress:       f2.ingress,
			ObligationID:  "obl-334455667788",
			BeadID:        "work-0142",
			Issuer:        "coordinator",
			TargetRef:     "work-0142",
			CommandDigest: ComputeFrozenArtifactDigest([]byte("run-b")),
		}); perr != nil {
			t.Fatalf("RegisterObligation(RUN B on f2): %v", perr)
		}
		// Future X on canceled T2 is barred with 0 sends.
		if _, perr := f2.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress:         f2.ingress,
			Manifest:        f2.mergeManifest("child-after-cancel", "slot-1", "intent-after-cancel", 1),
			ObservedHeadSHA: testHeadH,
		}, sink2); perr == nil || sink2.SendCount() != 0 {
			t.Fatalf("future X after cancel(T2) must fail with 0 sends, got err=%v sends=%d", perr, sink2.SendCount())
		}

		// Both RUN A and RUN B survive intact, and R remains immutable!
		gotObls := f2.consumer.PendingObligationsForBead("work-0142")
		wantObls := []string{"obl-223344556677", "obl-334455667788"}
		if !slices.Equal(gotObls, wantObls) {
			t.Fatalf("pending obligations = %v, want %v", gotObls, wantObls)
		}
		snap := f2.store.Snapshot()
		if _, ok := snap.Receipts[f2.rcptID]; !ok {
			t.Fatalf("committed receipt %s must remain intact after cancel", f2.rcptID)
		}
	})
}

// D1 Option 2: Delegated-CLOSE refusal + writer exclusions + typed helper cleanup.
func TestWaitConsumer_D1_DelegatedCloseAndWriterExclusions(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	f := newConsumerFixture(t, base, func(snap *waitauthority.StateSnapshot) {
		for _, st := range waitauthority.ActiveBeadStatuses {
			beadID := "work-" + string(st)
			snap.Beads[beadID] = &waitauthority.BeadRecord{
				BeadID:      beadID,
				Kind:        waitauthority.BeadKindTask,
				Incarnation: 1,
				Status:      st,
			}
		}
		snap.Beads["rev-helper-1"] = &waitauthority.BeadRecord{
			BeadID: "rev-helper-1", Kind: waitauthority.BeadKindInternalReviewHelper, Incarnation: 1, Status: waitauthority.BeadStatusInProgress,
		}
		snap.Beads["ccl-helper-1"] = &waitauthority.BeadRecord{
			BeadID: "ccl-helper-1", Kind: waitauthority.BeadKindInternalCouncilHelper, Incarnation: 1, Status: waitauthority.BeadStatusOpen,
		}
	})

	// 1. Delegated CLOSE on non-closed bead returns 503 unsupported_authority & effects_disposition=disabled.
	ev, perr := RefuseDelegatedClose(ctx, f.engine, 1, f.ingress, "work-0142", &LegacyCloseContext{
		RunID:                 "run-v-2baf65f1150fa4c1c8e05d9dd29438dcdfd1083d146fe509c9208eceaf1c37df",
		PriorAuthorityGrade:   "local_store",
		PriorState:            "parked",
		PriorAuthStatus:       "requested",
		PriorAuthMode:         "legacy_parked_answer",
		ExternalBeadTaskState: waitauthority.BeadStatusOpen,
	}, base)
	if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("RefuseDelegatedClose expected 503 unsupported_authority, got %v", perr)
	}
	if ev.EffectsDisposition != "disabled" || ev.CloseAdmissions != 0 || ev.ExemptAdmissions != 0 || ev.NewReceiptsMinted != 0 || ev.Evaluator != nil {
		t.Fatalf("unexpected refusal event: %+v", ev)
	}

	// 1b. Pre-existing legacy JobVerbClose targeting an externally closed bead returns
	// 409 invalid_transition (details.reason=already_closed_by_other_attempt, effects_disposition=disabled),
	// while new delegated CLOSE ingress (RunID == "") STILL returns 503 unsupported_authority.
	evExt, perrExt := RefuseDelegatedClose(ctx, f.engine, 1, f.ingress, "work-0142", &LegacyCloseContext{
		RunID:                 "run-v-2baf65f1150fa4c1c8e05d9dd29438dcdfd1083d146fe509c9208eceaf1c37df",
		PriorAuthorityGrade:   "local_store",
		PriorState:            "parked",
		ExternalBeadTaskState: waitauthority.BeadStatusClosed,
	}, base)
	if perrExt == nil || perrExt.Code != waitauthority.CodeInvalidTransition || perrExt.HTTPStatus() != http.StatusConflict {
		t.Fatalf("externally closed legacy JobVerbClose expected 409 invalid_transition, got %v", perrExt)
	}
	if perrExt.Details["reason"] != "already_closed_by_other_attempt" || perrExt.Details["effects_disposition"] != "disabled" ||
		evExt.RefusalCode != waitauthority.CodeInvalidTransition || evExt.Reason != "already_closed_by_other_attempt" || evExt.EffectsDisposition != "disabled" {
		t.Fatalf("unexpected externally-closed refusal details/event: err=%+v ev=%+v", perrExt.Details, evExt)
	}
	_, perrNewClosed := RefuseDelegatedClose(ctx, f.engine, 1, f.ingress, "work-0142", &LegacyCloseContext{
		ExternalBeadTaskState: waitauthority.BeadStatusClosed,
	}, base)
	if perrNewClosed == nil || perrNewClosed.Code != waitauthority.CodeUnsupportedAuthority || perrNewClosed.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("new delegated CLOSE submit against closed bead must still return 503 unsupported_authority, got %v", perrNewClosed)
	}

	// 2. Excluded writers refused across all 5 active statuses.
	for _, st := range waitauthority.ActiveBeadStatuses {
		beadID := "work-" + string(st)
		for _, writer := range []string{"raw_sql", "bd_close", "bd_proxy", "verify", "orphanfinish", "ticker"} {
			if werr := RefuseExcludedCloseWriter(ctx, f.engine, 1, f.ingress, writer, beadID, "stale"); werr == nil {
				t.Fatalf("writer %q closed %s (status=%s); want refusal", writer, beadID, st)
			}
		}
		if got := f.store.Snapshot().Beads[beadID].Status; got != st {
			t.Fatalf("bead %s status changed from %s to %s", beadID, st, got)
		}
	}

	// 3. Helper cleanup closes ONLY typed helper sub-beads, never kind == "task".
	artSHA := ComputeFrozenArtifactDigest([]byte("frozen-review-report"))
	if _, herr := CloseTypedHelper(ctx, f.engine, 1, f.ingress, "reviewloop", "work-0142", "review done", artSHA); herr == nil || herr.Code != waitauthority.CodeNotAuthorized {
		t.Fatalf("reviewloop closing kind=task expected 403, got %v", herr)
	}
	if _, herr := CloseTypedHelper(ctx, f.engine, 1, f.ingress, "council", "work-0142", "council done", artSHA); herr == nil || herr.Code != waitauthority.CodeNotAuthorized {
		t.Fatalf("council closing kind=task expected 403, got %v", herr)
	}

	if resp, herr := CloseTypedHelper(ctx, f.engine, 1, f.ingress, "reviewloop", "rev-helper-1", "review done", artSHA); herr != nil || resp == nil {
		t.Fatalf("reviewloop closing internal_review_helper failed: %v", herr)
	}
	if resp, herr := CloseTypedHelper(ctx, f.engine, 1, f.ingress, "council", "ccl-helper-1", "council done", artSHA); herr != nil || resp == nil {
		t.Fatalf("council closing internal_council_helper failed: %v", herr)
	}
	if f.store.Snapshot().Beads["rev-helper-1"].Status != waitauthority.BeadStatusClosed ||
		f.store.Snapshot().Beads["ccl-helper-1"].Status != waitauthority.BeadStatusClosed {
		t.Fatal("typed helper sub-beads should be closed via ApplyWait")
	}
}

func TestWaitConsumer_H1S3_MaxOneRetryStrictBindingAndNoPlannedStranding(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	// 1. Repeated RecoverInDoubt calls strictly enforce max-1 same-key retry
	// across calls (even when MaxRetries > 1), keep slot IN_DOUBT (never planned),
	// and STILL allow a later correlated probe proving applied to reconcile succeeded.
	t.Run("max 1 retry across repeated calls and no planned stranding", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = false
		sink.DelayedSendsExcluded = true

		f.clock.Set(base.Add(5 * time.Minute))
		manifest := f.mergeManifest("child-max1", "slot-1", "intent-max1", 1)
		if _, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHeadSHA: testHeadH,
		}, sink); perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("initial lost reply expected 409 effect_indeterminate, got %v", perr)
		}

		// Retry #1 ALSO loses reply -> total sends = 2 (initial + 1 retry), slot back in IN_DOUBT.
		sink.LoseNextReply = true
		sink.LoseReplyApplied = false
		if _, recErr := f.consumer.RecoverInDoubt(ctx, RecoverRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHead: testHeadH,
			RetryAllowed: true, MaxRetries: 1,
		}, sink); recErr == nil || recErr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("retry #1 lost reply expected 409 effect_indeterminate, got %v", recErr)
		}
		if sink.SendCount() != 2 {
			t.Fatalf("expected 2 sends after initial + max-1 retry, got %d", sink.SendCount())
		}

		// Second RecoverInDoubt call (even with MaxRetries: 5) MUST refuse 409
		// in_doubt_retry_budget_exhausted with 0 additional sends, keeping slot IN_DOUBT!
		_, recErr2 := f.consumer.RecoverInDoubt(ctx, RecoverRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHead: testHeadH,
			RetryAllowed: true, MaxRetries: 5,
		}, sink)
		if recErr2 == nil || recErr2.Code != waitauthority.CodeEffectIndeterminate || recErr2.Details["reason"] != "in_doubt_retry_budget_exhausted" {
			t.Fatalf("2nd retry must be refused with in_doubt_retry_budget_exhausted, got %v", recErr2)
		}
		if sink.SendCount() != 2 {
			t.Fatalf("2nd recovery must perform 0 resends (sendCount=2), got %d", sink.SendCount())
		}
		slotKey := waitauthority.EffectSlotKey(f.targetID, "slot-1")
		if st := f.store.Snapshot().EffectSlots[slotKey].State; st != waitauthority.EffectIndeterminate {
			t.Fatalf("slot must remain EffectIndeterminate (never EffectPlanned), got %s", st)
		}

		// Even after retry budget is exhausted, a correlated probe proving applied
		// reconciles cleanly to EffectSucceeded with 0 extra sends.
		sink.mu.Lock()
		sink.admittedByKey[manifest.IntentKey] = SinkRequest{
			IntentKey: manifest.IntentKey,
			Target:    manifest.Target,
			HeadSHA:   manifest.HeadSHA,
			ReceiptID: manifest.ReceiptID,
		}
		sink.mu.Unlock()
		recOut3, recErr3 := f.consumer.RecoverInDoubt(ctx, RecoverRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHead: testHeadH,
			RetryAllowed: false, MaxRetries: 0,
		}, sink)
		if recErr3 != nil || recOut3.State != waitauthority.EffectSucceeded || sink.SendCount() != 2 {
			t.Fatalf("probe-proved-applied reconciliation after retry cap failed: out=%+v err=%v sends=%d", recOut3, recErr3, sink.SendCount())
		}
	})

	// 2. Mismatched ReceiptID, IntentKey, Attempt, Target, Kind, or HeadSHA on
	// RecoverInDoubt refuses 409 effect_indeterminate with 0 probes and 0 resends.
	t.Run("mismatched receipt or changed manifest bytes refused without silent overwrite", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = false
		sink.DelayedSendsExcluded = true

		f.clock.Set(base.Add(5 * time.Minute))
		manifest := f.mergeManifest("child-mm", "slot-1", "intent-mm", 1)
		if _, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHeadSHA: testHeadH,
		}, sink); perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected initial IN_DOUBT, got %v", perr)
		}

		mutations := []struct {
			name   string
			mutate func(*EffectManifest)
		}{
			{"new_receipt", func(m *EffectManifest) { m.ReceiptID = "rcpt-different" }},
			{"new_intent_key", func(m *EffectManifest) { m.IntentKey = "intent-other" }},
			{"new_attempt", func(m *EffectManifest) { m.Attempt = 2 }},
			{"changed_target", func(m *EffectManifest) { m.Target = "https://github.com/example/other/pull/99" }},
			{"changed_kind", func(m *EffectManifest) { m.Kind = "worker.dispatch" }},
			{"changed_head", func(m *EffectManifest) { m.HeadSHA = testHeadH2 }},
		}
		for _, tc := range mutations {
			t.Run(tc.name, func(t *testing.T) {
				bad := manifest
				tc.mutate(&bad)
				_, recErr := f.consumer.RecoverInDoubt(ctx, RecoverRequest{
					Ingress: f.ingress, Manifest: bad, ObservedHead: testHeadH,
					RetryAllowed: true, MaxRetries: 1,
				}, sink)
				if recErr == nil || recErr.Code != waitauthority.CodeEffectIndeterminate {
					t.Fatalf("%s expected 409 effect_indeterminate, got %v", tc.name, recErr)
				}
				if sink.SendCount() != 1 || sink.ProbeCount() != 0 {
					t.Fatalf("%s must perform 0 probes and 0 resends, got sends=%d probes=%d", tc.name, sink.SendCount(), sink.ProbeCount())
				}
			})
		}
	})

	// 3. Consumer with Engine == nil or terminal target refuses retry WITHOUT
	// stranding an IN_DOUBT slot in EffectPlanned (so CancelEffectSlot cannot suppress it).
	t.Run("nil engine and terminal target never strand IN_DOUBT in planned", func(t *testing.T) {
		f := newConsumerFixture(t, base)
		sink := NewInMemoryConditionalSink(1, testHeadH, f.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = false
		sink.DelayedSendsExcluded = true

		f.clock.Set(base.Add(5 * time.Minute))
		manifest := f.mergeManifest("child-strand", "slot-1", "intent-strand", 1)
		if _, perr := f.consumer.AdmitAndExecute(ctx, ExecuteRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHeadSHA: testHeadH,
		}, sink); perr == nil || perr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected initial IN_DOUBT, got %v", perr)
		}

		// Bare consumer with Engine == nil refuses fail-closed before touching storage.
		bare := &Consumer{Authority: f.engine, Engine: nil, FenceTerm: 1, Clock: f.clock}
		if _, recErr := bare.RecoverInDoubt(ctx, RecoverRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHead: testHeadH,
			RetryAllowed: true, MaxRetries: 1,
		}, sink); recErr == nil || recErr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("Engine==nil recovery expected 409 effect_indeterminate, got %v", recErr)
		}
		slotKey := waitauthority.EffectSlotKey(f.targetID, "slot-1")
		if st := f.store.Snapshot().EffectSlots[slotKey].State; st != waitauthority.EffectIndeterminate {
			t.Fatalf("slot must remain EffectIndeterminate after Engine==nil refusal, got %s", st)
		}

		// Mark target terminal in a fresh witness-synced snapshot and verify retry refuses
		// BEFORE ReconcileEffectSlot(EffectPlanned), keeping slot IN_DOUBT (and uncancellable).
		snapTerm := f.store.Snapshot()
		snapTerm.Targets[f.targetID].Terminal = true
		storeT := waitauthority.NewMemoryStore(snapTerm)
		witnessT, err := waitauthority.NewInMemoryWitness(snapTerm)
		if err != nil {
			t.Fatalf("NewInMemoryWitness: %v", err)
		}
		engT, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, storeT, witnessT, f.clock)
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		consT := NewConsumer(engT, 1, f.clock)
		if _, recErr := consT.RecoverInDoubt(ctx, RecoverRequest{
			Ingress: f.ingress, Manifest: manifest, ObservedHead: testHeadH,
			RetryAllowed: true, MaxRetries: 1,
		}, sink); recErr == nil || recErr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("terminal target recovery expected 409 effect_indeterminate, got %v", recErr)
		}
		if st := storeT.Snapshot().EffectSlots[slotKey].State; st != waitauthority.EffectIndeterminate {
			t.Fatalf("terminal target must NOT strand slot in EffectPlanned, got %s", st)
		}
		// Confirm CancelEffectSlot cannot suppress the unreconciled IN_DOUBT slot.
		if _, cerr := consT.CancelEffectSlot(ctx, f.ingress, "work-0142", f.targetID, "slot-1", "try suppress", "cnl-indoubt-1"); cerr == nil || cerr.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("CancelEffectSlot on IN_DOUBT slot must fail 409 effect_indeterminate, got %v", cerr)
		}
	})
}
