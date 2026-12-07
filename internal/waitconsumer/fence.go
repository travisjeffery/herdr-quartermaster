package waitconsumer

import (
	"context"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Consumer enforces H1 last-consumer fencing, conditional sink admission,
// IN_DOUBT correlated read-only recovery, standalone independence checks, and
// H3 object-specific cancellation against an authoritative ApplyWait owner.
type Consumer struct {
	Authority waitauthority.ApplyWait
	Engine    *waitauthority.Engine // optional; enables ObserveTargetHead and snapshot checks
	FenceTerm uint64
	Clock     waitauthority.Clock
}

// NewConsumer constructs a Consumer bound to auth at fenceTerm. If auth is a
// *waitauthority.Engine, Engine is wired automatically.
func NewConsumer(auth waitauthority.ApplyWait, fenceTerm uint64, clock waitauthority.Clock) *Consumer {
	if clock == nil {
		clock = waitauthority.SystemClock{}
	}
	c := &Consumer{
		Authority: auth,
		FenceTerm: fenceTerm,
		Clock:     clock,
	}
	if eng, ok := auth.(*waitauthority.Engine); ok {
		c.Engine = eng
	}
	return c
}

// ExecuteRequest carries all lineage, live-observation, and policy inputs
// required to fence and admit one derived effect slot through its last consumer.
type ExecuteRequest struct {
	Ingress         waitauthority.IngressContext
	Manifest        EffectManifest
	ObservedHeadSHA string
	// PreSinkHook runs after ApplyWait admission check if needed by tests; for
	// pause-after-precheck-before-sink adversarial tests (H1/S2), callers can
	// supply BeforeAdmit on the sink or PreAdmitHook before final ApplyWait
	// admission.
	PreAdmitHook func()
	// Standalone claims an independent non-derived plan. Standalone is only
	// allowed when positively established and with zero overlap against pending,
	// invalidated, indeterminate, or canceled derived slots, open waits, or RUN:
	// obligations.
	Standalone      bool
	StandaloneProof string
}

// RecoverRequest governs correlated read-only recovery of an IN_DOUBT slot.
type RecoverRequest struct {
	Ingress        waitauthority.IngressContext
	Manifest       EffectManifest
	ObservedHead   string
	RetryAllowed   bool
	MaxRetries     int
	NewReceiptUsed bool // must stay false: IN_DOUBT cannot resend even under a new receipt until reconciled
}

// AdmitAndExecute fences a derived effect through ApplyWait and the conditional
// external sink. It enforces:
//   - Unconditional D1 Option 2 refusal of delegated CLOSE (503, 0 sends).
//   - Complete pre-bound effect manifest (no late-bound target/head/preview).
//   - Rejection of standalone spoofing / missing parent receipt lineage.
//   - Unfenceable or revocable-only sinks disabled (503, state="disabled", 0 sends).
//   - Permanent head-drift tainting (H -> H2 -> H never revives old approval).
//   - Strict now < use_until, fence term, absence of RUN:/holds/open Q/cancel,
//     and non-reusable child_instance_id uniqueness via ApplyWait.AdmitEffectSlot.
//   - Durable IN_DOUBT transition on lost sink reply (409 effect_indeterminate).
func (c *Consumer) AdmitAndExecute(ctx context.Context, req ExecuteRequest, sink ConditionalSink) (*ExecutionOutcome, *waitauthority.ProtocolError) {
	if c == nil || c.Authority == nil {
		return nil, waitauthority.NewError(waitauthority.CodeUnsupportedAuthority, map[string]any{
			"reason": "missing_apply_wait_authority",
		}, "Authoritative ApplyWait consumer is not configured.")
	}
	if !req.Ingress.Authenticated {
		return nil, waitauthority.GenericNotAuthorizedError("unauthenticated_consumer")
	}

	// 1. Validate manifest & unconditionally refuse delegated CLOSE before any side effect.
	if perr := req.Manifest.Validate(); perr != nil {
		return nil, perr
	}

	// 2. Standalone independence check (H1/S2: omitting parent cannot bypass
	// derived fencing or fulfill a pending/invalidated/canceled slot or RUN:).
	if req.Standalone || strings.TrimSpace(req.Manifest.ReceiptID) == "" {
		if perr := c.CheckStandaloneIndependence(req.Manifest.BeadID, req.Manifest.TargetID, req.Manifest.Target, req.Manifest.Kind, req.Standalone, req.StandaloneProof); perr != nil {
			return nil, perr
		}
		// Derived consumer path still requires authoritative receipt lineage.
		return nil, waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason": "missing_parent_receipt_lineage",
		}, "Derived effect admission requires an authoritative parent receipt_id.")
	}

	// 3. Optional pre-admission pause hook (supports deterministic H1/S2 interleaving tests).
	if req.PreAdmitHook != nil {
		req.PreAdmitHook()
	}

	// 4. Observe live head SHA before admission so H -> H2 -> H permanently taints the target.
	currentHead := req.ObservedHeadSHA
	if currentHead == "" {
		currentHead = req.Manifest.HeadSHA
	}
	if c.Engine != nil && req.Manifest.TargetID != "" && currentHead != "" {
		if _, perr := c.Engine.ObserveTargetHead(ctx, c.FenceTerm, req.Ingress, req.Manifest.TargetID, currentHead); perr != nil {
			return nil, perr
		}
	}

	// 5. Check conditional sink capability BEFORE any send. Unfenceable or
	// revocable-only sinks pass SinkFenceable=false so ApplyWait leaves the
	// slot disabled (503 unsupported_authority, effects[i].state="disabled", 0 sends).
	sinkFenceable := sink != nil && sink.Capabilities().QualifiedFenceable()

	admitReq := waitauthority.AdmitEffectSlotRequest{
		FenceTerm:       c.FenceTerm,
		Ingress:         req.Ingress,
		TargetID:        req.Manifest.TargetID,
		SlotID:          req.Manifest.SlotID,
		ChildInstanceID: req.Manifest.ChildInstanceID,
		ReceiptID:       req.Manifest.ReceiptID,
		Attempt:         req.Manifest.Attempt,
		Kind:            req.Manifest.Kind,
		Target:          req.Manifest.Target,
		CurrentHeadSHA:  currentHead,
		SinkFenceable:   sinkFenceable,
		IntentKey:       req.Manifest.IntentKey,
	}
	slot, perr := c.Authority.AdmitEffectSlot(ctx, admitReq)
	if perr != nil {
		return nil, perr
	}

	// 6. Execute through the last-consumer conditional sink interlock.
	now, bounded := c.Clock.Now()
	if !bounded {
		return nil, waitauthority.NewStoppedBarrierError()
	}
	sinkReq := c.buildSinkRequest(slot, req.Manifest, now.UTC())
	sinkRes, sinkErr := sink.Admit(ctx, sinkReq)

	// Lost reply or transport error -> transition durably to IN_DOUBT (409 effect_indeterminate).
	if sinkErr != nil || sinkRes.InDoubt {
		ev := "lost sink reply"
		if sinkErr != nil {
			ev = sinkErr.Error()
		} else if sinkRes.Reason != "" {
			ev = sinkRes.Reason
		}
		indSlot, recErr := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
			FenceTerm: c.FenceTerm,
			Ingress:   req.Ingress,
			TargetID:  slot.TargetID,
			SlotID:    slot.SlotID,
			Outcome:   waitauthority.EffectIndeterminate,
			Evidence:  &ev,
		})
		if recErr != nil {
			return &ExecutionOutcome{Slot: slot, State: waitauthority.EffectIndeterminate, Evidence: ev, Sent: true}, recErr
		}
		return &ExecutionOutcome{Slot: indSlot, State: waitauthority.EffectIndeterminate, Evidence: ev, Sent: true},
			waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
				"slot_id":    slot.SlotID,
				"target_id":  slot.TargetID,
				"receipt_id": slot.ReceiptID,
				"state":      string(waitauthority.EffectIndeterminate),
				"intent_key": slot.IntentKey,
				"reason":     ev,
			}, "Effect slot %s entered IN_DOUBT after lost/uncertain sink reply; correlated read-only probe required before any retry.", slot.SlotID)
	}

	// Sink rejected cleanly before irrevocable acceptance (hold/cancel/fence/head CAS mismatch).
	if sinkRes.Suppressed || !sinkRes.Accepted {
		reason := sinkRes.Reason
		if reason == "" {
			reason = "sink_rejected_admission"
		}
		failedSlot, recErr := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
			FenceTerm:            c.FenceTerm,
			Ingress:              req.Ingress,
			TargetID:             slot.TargetID,
			SlotID:               slot.SlotID,
			Outcome:              waitauthority.EffectFailed,
			ProbeProvedNotSent:   true,
			DelayedSendsExcluded: true,
			Evidence:             &reason,
		})
		if recErr != nil {
			return &ExecutionOutcome{Slot: slot, State: waitauthority.EffectFailed, Evidence: reason, Sent: true}, recErr
		}
		return &ExecutionOutcome{Slot: failedSlot, State: waitauthority.EffectFailed, Evidence: reason, Sent: true},
			waitauthority.NewError(waitauthority.CodeInvalidTransition, map[string]any{
				"slot_id":   slot.SlotID,
				"target_id": slot.TargetID,
				"state":     string(failedSlot.State),
				"reason":    reason,
			}, "Conditional sink rejected effect slot %s (%s).", slot.SlotID, reason)
	}

	// Sink irrevocably accepted -> record succeeded with sink evidence.
	ev := sinkRes.Evidence
	doneSlot, recErr := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
		FenceTerm:          c.FenceTerm,
		Ingress:            req.Ingress,
		TargetID:           slot.TargetID,
		SlotID:             slot.SlotID,
		Outcome:            waitauthority.EffectSucceeded,
		ProbeProvedApplied: true,
		Evidence:           &ev,
	})
	if recErr != nil {
		return &ExecutionOutcome{Slot: slot, State: waitauthority.EffectSucceeded, Evidence: ev, Sent: true}, recErr
	}
	return &ExecutionOutcome{
		Slot:     doneSlot,
		State:    waitauthority.EffectSucceeded,
		Evidence: ev,
		Sent:     true,
	}, nil
}

// RecoverInDoubt resolves an IN_DOUBT effect slot using ONLY an entitled
// read-only correlated probe first (H1/S3):
//   - Proved applied -> record succeeded, 0 resends.
//   - Proved not accepted + delayed prior sends excluded + retry-safe +
//     RetryAllowed + all original gates and strict now < use_until still live ->
//     at most 1 same-key retry.
//   - Unknown, conflicting ("already merged/closed"), expired retention,
//     unexcluded delayed sends, changed gate, or no probe -> keep visible hold
//     409 effect_indeterminate (state="indeterminate"), 0 resends (even under a
//     new receipt).
func (c *Consumer) RecoverInDoubt(ctx context.Context, req RecoverRequest, sink ConditionalSink) (*ExecutionOutcome, *waitauthority.ProtocolError) {
	if c == nil || c.Authority == nil {
		return nil, waitauthority.NewError(waitauthority.CodeUnsupportedAuthority, map[string]any{
			"reason": "missing_apply_wait_authority",
		}, "Authoritative ApplyWait consumer is not configured.")
	}
	if !req.Ingress.Authenticated {
		return nil, waitauthority.GenericNotAuthorizedError("unauthenticated_recovery")
	}
	if req.NewReceiptUsed {
		return nil, waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
			"slot_id":   req.Manifest.SlotID,
			"target_id": req.Manifest.TargetID,
			"state":     string(waitauthority.EffectIndeterminate),
			"reason":    "in_doubt_cannot_resend_under_new_receipt",
		}, "Effect slot %s is IN_DOUBT; resending under a new receipt is forbidden until correlated reconciliation completes.", req.Manifest.SlotID)
	}
	if sink == nil || !sink.Capabilities().ProbeCapable {
		return nil, waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
			"slot_id":   req.Manifest.SlotID,
			"target_id": req.Manifest.TargetID,
			"state":     string(waitauthority.EffectIndeterminate),
			"reason":    "no_trusted_correlated_probe",
		}, "Effect slot %s remains IN_DOUBT: no trusted correlated read-only probe is available.", req.Manifest.SlotID)
	}

	now, bounded := c.Clock.Now()
	if !bounded {
		return nil, waitauthority.NewStoppedBarrierError()
	}
	now = now.UTC()

	// Observe any head drift before probing/retrying.
	currentHead := req.ObservedHead
	if currentHead == "" {
		currentHead = req.Manifest.HeadSHA
	}
	if c.Engine != nil && req.Manifest.TargetID != "" && currentHead != "" {
		if _, perr := c.Engine.ObserveTargetHead(ctx, c.FenceTerm, req.Ingress, req.Manifest.TargetID, currentHead); perr != nil {
			return nil, perr
		}
	}

	// Load existing slot from snapshot if available to bind original intent key & receipt.
	intentKey := req.Manifest.IntentKey
	useUntil := req.Manifest.UseUntil
	receiptID := req.Manifest.ReceiptID
	attempt := req.Manifest.Attempt
	if c.Engine != nil {
		snap := c.Engine.Store().Snapshot()
		if existing, ok := snap.EffectSlots[waitauthority.EffectSlotKey(req.Manifest.TargetID, req.Manifest.SlotID)]; ok {
			if existing.State != waitauthority.EffectIndeterminate {
				return &ExecutionOutcome{Slot: existing, State: existing.State}, nil
			}
			if existing.IntentKey != "" {
				intentKey = existing.IntentKey
			}
			if !existing.UseUntil.IsZero() {
				useUntil = existing.UseUntil
			}
			if existing.ReceiptID != "" {
				receiptID = existing.ReceiptID
			}
			if existing.Attempt > 0 {
				attempt = existing.Attempt
			}
		}
	}

	probeReq := SinkRequest{
		FenceTerm:       c.FenceTerm,
		BeadID:          req.Manifest.BeadID,
		BeadIncarnation: req.Manifest.BeadIncarnation,
		TargetID:        req.Manifest.TargetID,
		SlotID:          req.Manifest.SlotID,
		ChildInstanceID: req.Manifest.ChildInstanceID,
		DecisionID:      req.Manifest.DecisionID,
		DecisionRev:     req.Manifest.DecisionRev,
		ReceiptID:       receiptID,
		Attempt:         attempt,
		Kind:            req.Manifest.Kind,
		Target:          req.Manifest.Target,
		HeadSHA:         req.Manifest.HeadSHA,
		PreviewDigest:   req.Manifest.PreviewDigest,
		IntentKey:       intentKey,
		UseUntil:        useUntil,
		CheckedAt:       now,
		Params:          req.Manifest.Params,
	}

	probeRes, err := sink.Probe(ctx, probeReq)
	if err != nil || !probeRes.Known || probeRes.Conflicting || probeRes.RetentionExpired {
		reason := probeRes.Reason
		if err != nil {
			reason = err.Error()
		} else if probeRes.RetentionExpired {
			reason = "probe_retention_expired"
		} else if probeRes.Conflicting {
			if reason == "" {
				reason = "conflicting_or_ambiguous_probe"
			}
		} else if reason == "" {
			reason = "probe_indeterminate"
		}
		return nil, waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
			"slot_id":   req.Manifest.SlotID,
			"target_id": req.Manifest.TargetID,
			"state":     string(waitauthority.EffectIndeterminate),
			"reason":    reason,
		}, "Effect slot %s remains IN_DOUBT (%s); visible hold maintained with zero resends.", req.Manifest.SlotID, reason)
	}

	// Case 1: Proven applied -> record original succeeded outcome, 0 resends!
	if probeRes.Applied {
		ev := probeRes.Evidence
		doneSlot, recErr := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
			FenceTerm:          c.FenceTerm,
			Ingress:            req.Ingress,
			TargetID:           req.Manifest.TargetID,
			SlotID:             req.Manifest.SlotID,
			Outcome:            waitauthority.EffectSucceeded,
			ProbeProvedApplied: true,
			Evidence:           &ev,
		})
		if recErr != nil {
			return nil, recErr
		}
		return &ExecutionOutcome{
			Slot:     doneSlot,
			State:    waitauthority.EffectSucceeded,
			Evidence: ev,
			Sent:     false,
			Retries:  0,
		}, nil
	}

	// Case 2: Proven NOT accepted. Retry ONLY if delayed prior sends are excluded,
	// sink is retry-safe & fenceable, caller permits retry (<= 1), and ALL original
	// gates + strict now < use_until still hold at final admission!
	if !probeRes.NotAccepted || !probeRes.DelayedSendsExcluded || !sink.Capabilities().RetrySafe || !sink.Capabilities().QualifiedFenceable() || !req.RetryAllowed || req.MaxRetries <= 0 {
		reason := "retry_not_permitted_for_in_doubt_slot"
		if !probeRes.DelayedSendsExcluded {
			reason = "delayed_prior_sends_not_excluded"
		} else if !sink.Capabilities().RetrySafe {
			reason = "sink_not_retry_safe"
		}
		return nil, waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
			"slot_id":   req.Manifest.SlotID,
			"target_id": req.Manifest.TargetID,
			"state":     string(waitauthority.EffectIndeterminate),
			"reason":    reason,
		}, "Effect slot %s remains IN_DOUBT (%s); zero resends performed.", req.Manifest.SlotID, reason)
	}

	// Re-check live gates BEFORE resetting slot to planned so changed gates
	// (RUN:, hold, cancel, head drift, expired use_until) leave the slot
	// indeterminate with 0 resends.
	if perr := c.verifyOriginalGatesForRetry(req.Manifest.TargetID, req.Manifest.SlotID, currentHead, now); perr != nil {
		return nil, waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
			"slot_id":     req.Manifest.SlotID,
			"target_id":   req.Manifest.TargetID,
			"state":       string(waitauthority.EffectIndeterminate),
			"reason":      "original_gate_changed_before_retry",
			"gate_code":   string(perr.Code),
			"gate_reason": perr.Message,
		}, "Effect slot %s remains IN_DOUBT: original gate no longer holds (%s); zero resends performed.", req.Manifest.SlotID, perr.Message)
	}

	// Reset slot from indeterminate -> planned strictly under ApplyWait proof.
	evReset := "probe confirmed not accepted and delayed sends excluded; preparing single same-key retry"
	if _, perr := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
		FenceTerm:            c.FenceTerm,
		Ingress:              req.Ingress,
		TargetID:             req.Manifest.TargetID,
		SlotID:               req.Manifest.SlotID,
		Outcome:              waitauthority.EffectPlanned,
		ProbeProvedNotSent:   true,
		DelayedSendsExcluded: true,
		Evidence:             &evReset,
	}); perr != nil {
		return nil, waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
			"slot_id":   req.Manifest.SlotID,
			"target_id": req.Manifest.TargetID,
			"state":     string(waitauthority.EffectIndeterminate),
			"reason":    perr.Message,
		}, "Effect slot %s could not reset for retry: %s", req.Manifest.SlotID, perr.Message)
	}

	// Re-admit the exact same slot with the exact same intent key (do NOT claim a
	// fresh child_instance_id; same logical slot, max 1 same-key retry).
	slot, perr := c.Authority.AdmitEffectSlot(ctx, waitauthority.AdmitEffectSlotRequest{
		FenceTerm:       c.FenceTerm,
		Ingress:         req.Ingress,
		TargetID:        req.Manifest.TargetID,
		SlotID:          req.Manifest.SlotID,
		ChildInstanceID: "", // same logical slot already claimed its child_instance_id on initial admission
		ReceiptID:       receiptID,
		Attempt:         attempt,
		Kind:            req.Manifest.Kind,
		Target:          req.Manifest.Target,
		CurrentHeadSHA:  currentHead,
		SinkFenceable:   true,
		IntentKey:       intentKey,
	})
	if perr != nil {
		return nil, waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
			"slot_id":     req.Manifest.SlotID,
			"target_id":   req.Manifest.TargetID,
			"state":       string(waitauthority.EffectIndeterminate),
			"reason":      "final_admission_gate_failed_on_retry",
			"gate_reason": perr.Message,
		}, "Effect slot %s retry refused at final admission (%s); zero resends performed.", req.Manifest.SlotID, perr.Message)
	}

	sinkReq := c.buildSinkRequest(slot, req.Manifest, now)
	sinkRes, sinkErr := sink.Admit(ctx, sinkReq)
	if sinkErr != nil || sinkRes.InDoubt {
		ev := "lost sink reply on retry"
		if sinkErr != nil {
			ev = sinkErr.Error()
		}
		indSlot, _ := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
			FenceTerm: c.FenceTerm,
			Ingress:   req.Ingress,
			TargetID:  slot.TargetID,
			SlotID:    slot.SlotID,
			Outcome:   waitauthority.EffectIndeterminate,
			Evidence:  &ev,
		})
		return &ExecutionOutcome{Slot: indSlot, State: waitauthority.EffectIndeterminate, Evidence: ev, Sent: true, Retries: 1},
			waitauthority.NewError(waitauthority.CodeEffectIndeterminate, map[string]any{
				"slot_id":   slot.SlotID,
				"target_id": slot.TargetID,
				"state":     string(waitauthority.EffectIndeterminate),
				"reason":    ev,
			}, "Effect slot %s re-entered IN_DOUBT on retry.", slot.SlotID)
	}
	if sinkRes.Suppressed || !sinkRes.Accepted {
		reason := sinkRes.Reason
		if reason == "" {
			reason = "sink_rejected_retry"
		}
		failedSlot, _ := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
			FenceTerm:            c.FenceTerm,
			Ingress:              req.Ingress,
			TargetID:             slot.TargetID,
			SlotID:               slot.SlotID,
			Outcome:              waitauthority.EffectFailed,
			ProbeProvedNotSent:   true,
			DelayedSendsExcluded: true,
			Evidence:             &reason,
		})
		return &ExecutionOutcome{Slot: failedSlot, State: waitauthority.EffectFailed, Evidence: reason, Sent: true, Retries: 1},
			waitauthority.NewError(waitauthority.CodeInvalidTransition, map[string]any{
				"slot_id":   slot.SlotID,
				"target_id": slot.TargetID,
				"state":     string(waitauthority.EffectFailed),
				"reason":    reason,
			}, "Conditional sink rejected retry for slot %s (%s).", slot.SlotID, reason)
	}

	ev := sinkRes.Evidence
	doneSlot, recErr := c.Authority.ReconcileEffectSlot(ctx, waitauthority.ReconcileEffectSlotRequest{
		FenceTerm:          c.FenceTerm,
		Ingress:            req.Ingress,
		TargetID:           slot.TargetID,
		SlotID:             slot.SlotID,
		Outcome:            waitauthority.EffectSucceeded,
		ProbeProvedApplied: true,
		Evidence:           &ev,
	})
	if recErr != nil {
		return nil, recErr
	}
	return &ExecutionOutcome{
		Slot:     doneSlot,
		State:    waitauthority.EffectSucceeded,
		Evidence: ev,
		Sent:     true,
		Retries:  1,
	}, nil
}

// CheckStandaloneIndependence enforces the §4 rule: "Standalone means
// independently established, not unlabelled." Any overlap with a pending,
// invalidated, indeterminate, or canceled derived slot, unresolved wait, or
// pending RUN: obligation on the bead/target denies BOTH ambiguous routes.
func (c *Consumer) CheckStandaloneIndependence(beadID, targetID, target, kind string, standalone bool, standaloneProof string) *waitauthority.ProtocolError {
	if c == nil || c.Engine == nil {
		if !standalone || strings.TrimSpace(standaloneProof) == "" {
			return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
				"reason": "standalone_provenance_unestablished",
			}, "Standalone execution requires positively established non-derived provenance.")
		}
		return nil
	}
	snap := c.Engine.Store().Snapshot()
	if snap.Meta.Barrier != waitauthority.BarrierActive {
		return waitauthority.NewStoppedBarrierError()
	}

	// Any active/pending RUN: obligation on the bead blocks standalone overlap.
	for _, obl := range snap.Obligations {
		if obl.BeadID == beadID && obl.State == waitauthority.ObligationPending {
			return waitauthority.NewError(waitauthority.CodePendingObligation, map[string]any{
				"reason":        "standalone_overlap_pending_obligation",
				"obligation_id": obl.ObligationID,
			}, "Cannot run as standalone while pending RUN: obligation %s exists on bead %s.", obl.ObligationID, beadID)
		}
	}
	// Any open decision on the bead blocks standalone overlap.
	for _, dec := range snap.Decisions {
		if dec.BeadID == beadID && dec.State == waitauthority.DecisionOpen {
			return waitauthority.NewError(waitauthority.CodeInvalidTransition, map[string]any{
				"reason":      "standalone_overlap_open_decision",
				"decision_id": dec.DecisionID,
			}, "Cannot run as standalone while OPEN decision %s exists on bead %s.", dec.DecisionID, beadID)
		}
	}
	// Any overlapping derived target (canceled, head-drifted, or active) or
	// derived effect slot (pending, invalidated, indeterminate, suppressed, or
	// admitted) denies BOTH routes.
	for _, tgt := range snap.Targets {
		if tgt.BeadID != beadID {
			continue
		}
		if tgt.TargetID == targetID || tgt.Canceled || tgt.HeadDrifted || !tgt.Terminal {
			return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
				"reason":    "standalone_spoof_overlaps_derived_target",
				"target_id": tgt.TargetID,
			}, "Standalone submission refused: overlaps authoritative target %s on bead %s (both ambiguous routes denied).", tgt.TargetID, beadID)
		}
	}
	for _, slot := range snap.EffectSlots {
		if slot.BeadID != beadID {
			continue
		}
		if slot.TargetID == targetID || (target != "" && slot.Target == target) || (kind != "" && slot.Kind == kind) {
			return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
				"reason":    "standalone_spoof_overlaps_effect_slot",
				"slot_id":   slot.SlotID,
				"target_id": slot.TargetID,
			}, "Standalone submission refused: overlaps derived effect slot %s on target %s (both ambiguous routes denied).", slot.SlotID, slot.TargetID)
		}
	}
	if !standalone || strings.TrimSpace(standaloneProof) == "" {
		return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason": "standalone_provenance_unestablished",
		}, "Standalone execution requires positively established non-derived provenance.")
	}
	return nil
}

func (c *Consumer) verifyOriginalGatesForRetry(targetID, slotID, currentHead string, now time.Time) *waitauthority.ProtocolError {
	if c.Engine == nil {
		return nil
	}
	snap := c.Engine.Store().Snapshot()
	if snap.Meta.Barrier != waitauthority.BarrierActive {
		return waitauthority.NewStoppedBarrierError()
	}
	if c.FenceTerm != snap.Meta.FenceTerm {
		return waitauthority.NewError(waitauthority.CodeUnavailable, map[string]any{
			"reason":              "stale_fence_term",
			"expected_fence_term": snap.Meta.FenceTerm,
			"got_fence_term":      c.FenceTerm,
		}, "fence term mismatch on retry")
	}
	slot, ok := snap.EffectSlots[waitauthority.EffectSlotKey(targetID, slotID)]
	if !ok {
		return waitauthority.NewError(waitauthority.CodeNotFound, nil, "effect slot not found")
	}
	if slot.Invalidated {
		return waitauthority.NewError(waitauthority.CodeInvalidTransition, nil, "effect slot invalidated: %s", slot.InvalidReason)
	}
	if !waitauthority.IsBeforeCutoff(now, slot.UseUntil) {
		return waitauthority.NewError(waitauthority.CodeDecisionExpired, nil, "use_until cutoff reached")
	}
	rcpt, ok := snap.Receipts[slot.ReceiptID]
	if !ok {
		return waitauthority.NewError(waitauthority.CodeNotFound, nil, "receipt not found")
	}
	bead, ok := snap.Beads[slot.BeadID]
	if !ok || !waitauthority.IsActiveStatus(bead.Status) || bead.Incarnation != slot.BeadIncarnation {
		return waitauthority.NewError(waitauthority.CodeInvalidTransition, nil, "bead no longer active or incarnation drifted")
	}
	if len(bead.Holds) > 0 {
		return waitauthority.NewError(waitauthority.CodeInvalidTransition, nil, "active hold present on bead")
	}
	for _, obl := range snap.Obligations {
		if obl.BeadID != bead.BeadID {
			continue
		}
		if obl.State == waitauthority.ObligationPending {
			return waitauthority.NewError(waitauthority.CodePendingObligation, nil, "pending RUN: obligation %s present", obl.ObligationID)
		}
		if (obl.CreatedCommitPos > 0 && rcpt.CommitPos > 0 && obl.CreatedCommitPos > rcpt.CommitPos) ||
			obl.CreatedAt.After(rcpt.AcceptedAt) {
			return waitauthority.NewError(waitauthority.CodeInvalidTransition, nil, "intervening RUN: obligation %s invalidated receipt", obl.ObligationID)
		}
	}
	for _, dec := range snap.Decisions {
		if dec.BeadID == bead.BeadID && dec.State == waitauthority.DecisionOpen {
			return waitauthority.NewError(waitauthority.CodeInvalidTransition, nil, "open decision %s present on bead", dec.DecisionID)
		}
	}
	tgt, ok := snap.Targets[targetID]
	if !ok || tgt.Canceled || tgt.HeadDrifted {
		return waitauthority.NewError(waitauthority.CodeInvalidTransition, nil, "target canceled or head drifted")
	}
	if tgt.HeadSHA != "" && currentHead != "" && tgt.HeadSHA != currentHead {
		return waitauthority.NewError(waitauthority.CodeInvalidTransition, nil, "target head SHA changed")
	}
	return nil
}

func (c *Consumer) buildSinkRequest(slot *waitauthority.EffectSlotRecord, m EffectManifest, now time.Time) SinkRequest {
	instID := ""
	if c.Engine != nil {
		instID = c.Engine.Store().Snapshot().Meta.InstallationID
	}
	return SinkRequest{
		InstallationID:  instID,
		FenceTerm:       slot.FenceTerm,
		BeadID:          slot.BeadID,
		BeadIncarnation: slot.BeadIncarnation,
		TargetID:        slot.TargetID,
		SlotID:          slot.SlotID,
		ChildInstanceID: slot.ChildInstanceID,
		DecisionID:      slot.DecisionID,
		DecisionRev:     slot.DecisionRev,
		ReceiptID:       slot.ReceiptID,
		Attempt:         slot.Attempt,
		Kind:            slot.Kind,
		Target:          slot.Target,
		HeadSHA:         slot.HeadSHA,
		PreviewDigest:   m.PreviewDigest,
		IntentKey:       slot.IntentKey,
		UseUntil:        slot.UseUntil,
		CheckedAt:       now,
		Params:          m.Params,
	}
}
