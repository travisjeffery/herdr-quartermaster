package waitconsumer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// CancelRequest describes an H3 object-specific cancellation request naming
// exact object kind (S/Q/T/D/X), object ID, expected stamp, authenticated
// caller/role, reason, and scoped idempotency key.
type CancelRequest struct {
	Ingress          waitauthority.IngressContext
	PrincipalRevoked bool
	TargetKind       waitauthority.ObjectKind
	TargetID         string
	SlotID           string // required when TargetKind == ObjectEffectSlot
	BeadID           string
	ExpectedStamp    string // optional expected target/cancel_gen stamp verified against snapshot before commit
	Reason           string
	IdempotencyKey   string
	// Layer2DefaultOperatorRefused marks a request arriving from a Layer-2 exec
	// worker claiming default-operator rights without explicit separate authority.
	Layer2DefaultOperatorRefused bool
}

// CancelObject routes object-specific cancellation strictly through ApplyWait.
// Local queue/workflow files may only project this result and never decide it.
// There is no "cancel the human answer" verb; committed receipts R and RUN:
// obligations (arriving before or after cancel) survive intact.
func (c *Consumer) CancelObject(ctx context.Context, req CancelRequest) (*waitauthority.CancellationRecord, *waitauthority.ProtocolError) {
	if c == nil || c.Authority == nil {
		return nil, waitauthority.NewError(waitauthority.CodeUnsupportedAuthority, map[string]any{
			"reason": "missing_apply_wait_authority",
		}, "Authoritative ApplyWait consumer is not configured.")
	}
	if !req.Ingress.Authenticated {
		return nil, waitauthority.GenericNotAuthorizedError("unauthenticated_cancel")
	}
	if req.Layer2DefaultOperatorRefused {
		return nil, waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason": "layer2_default_operator_refused",
		}, "Layer-2 exec worker cannot claim default-operator rights to cancel %s %q.", req.TargetKind, req.TargetID)
	}
	if req.Ingress.IngressMechanism == waitauthority.MechTap {
		return nil, waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason": "tap_has_no_general_cancel_verb",
		}, "Tap channel has no general cancel/delivery/effect verb.")
	}
	if strings.EqualFold(string(req.TargetKind), "answer") || strings.EqualFold(string(req.TargetKind), "receipt") || strings.EqualFold(string(req.TargetKind), "human_answer") {
		return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "no_cancel_human_answer_verb",
		}, "There is no verb to cancel a committed human answer or receipt.")
	}
	if strings.TrimSpace(req.TargetID) == "" || strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "missing_cancel_coordinates",
		}, "Object cancellation requires explicit target_id and idempotency_key.")
	}
	if req.TargetKind == waitauthority.ObjectEffectSlot && strings.TrimSpace(req.SlotID) == "" {
		return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "missing_effect_slot_id",
		}, "Effect slot cancellation requires explicit slot_id.")
	}

	c.opMu.Lock()
	defer c.opMu.Unlock()

	if req.ExpectedStamp != "" && c.Engine != nil && req.TargetKind == waitauthority.ObjectRun {
		snap := c.Engine.Store().Snapshot()
		if tgt, ok := snap.Targets[req.TargetID]; ok {
			gotStamp := fmt.Sprintf("cancel_gen:%d", tgt.CancelGen)
			if req.ExpectedStamp != gotStamp && req.ExpectedStamp != tgt.RunID {
				return nil, waitauthority.NewError(waitauthority.CodeInvalidTransition, map[string]any{
					"reason":         "expected_stamp_mismatch",
					"expected_stamp": req.ExpectedStamp,
					"actual_stamp":   gotStamp,
				}, "Cancel target %q refused: expected stamp %q does not match %q.", req.TargetID, req.ExpectedStamp, gotStamp)
			}
		}
	}

	return c.Authority.CancelObject(ctx, waitauthority.CancelObjectRequest{
		FenceTerm:        c.FenceTerm,
		Ingress:          req.Ingress,
		PrincipalRevoked: req.PrincipalRevoked,
		TargetKind:       req.TargetKind,
		TargetID:         req.TargetID,
		SlotID:           req.SlotID,
		BeadID:           req.BeadID,
		IdempotencyKey:   req.IdempotencyKey,
		Reason:           req.Reason,
	})
}

// CancelSubmission cancels a pending submission S before deferred agent acceptance.
func (c *Consumer) CancelSubmission(ctx context.Context, ingress waitauthority.IngressContext, beadID, submissionID, reason, idempotencyKey string) (*waitauthority.CancellationRecord, *waitauthority.ProtocolError) {
	return c.CancelObject(ctx, CancelRequest{
		Ingress:        ingress,
		TargetKind:     waitauthority.ObjectSubmission,
		TargetID:       submissionID,
		BeadID:         beadID,
		Reason:         reason,
		IdempotencyKey: idempotencyKey,
	})
}

// CancelTarget cancels a work target occurrence T (job or workflow run),
// advancing cancel_gen so old S/X permanently lose while R and RUN: survive.
func (c *Consumer) CancelTarget(ctx context.Context, ingress waitauthority.IngressContext, beadID, targetID, expectedStamp, reason, idempotencyKey string) (*waitauthority.CancellationRecord, *waitauthority.ProtocolError) {
	return c.CancelObject(ctx, CancelRequest{
		Ingress:        ingress,
		TargetKind:     waitauthority.ObjectRun,
		TargetID:       targetID,
		BeadID:         beadID,
		ExpectedStamp:  expectedStamp,
		Reason:         reason,
		IdempotencyKey: idempotencyKey,
	})
}

// CancelDelivery suppresses an unclaimed message delivery D while leaving R
// and T unchanged, or reports too_late / delivery_unknown after handoff.
func (c *Consumer) CancelDelivery(ctx context.Context, ingress waitauthority.IngressContext, beadID, deliveryID, reason, idempotencyKey string) (*waitauthority.CancellationRecord, *waitauthority.ProtocolError) {
	return c.CancelObject(ctx, CancelRequest{
		Ingress:        ingress,
		TargetKind:     waitauthority.ObjectMessageDelivery,
		TargetID:       deliveryID,
		BeadID:         beadID,
		Reason:         reason,
		IdempotencyKey: idempotencyKey,
	})
}

// CancelEffectSlot suppresses a preventable planned/queued effect slot X, or
// refuses 409 already_admitted / 409 effect_indeterminate once admitted or in doubt.
func (c *Consumer) CancelEffectSlot(ctx context.Context, ingress waitauthority.IngressContext, beadID, targetID, slotID, reason, idempotencyKey string) (*waitauthority.CancellationRecord, *waitauthority.ProtocolError) {
	return c.CancelObject(ctx, CancelRequest{
		Ingress:        ingress,
		TargetKind:     waitauthority.ObjectEffectSlot,
		TargetID:       targetID,
		SlotID:         slotID,
		BeadID:         beadID,
		Reason:         reason,
		IdempotencyKey: idempotencyKey,
	})
}

// PendingObligationsForBead inspects the current authoritative snapshot for all
// pending RUN: obligations on beadID (sorted ascending). Useful for verifying
// that RUN: obligations arriving before or after cancel survive intact.
func (c *Consumer) PendingObligationsForBead(beadID string) []string {
	if c == nil || c.Engine == nil {
		return nil
	}
	snap := c.Engine.Store().Snapshot()
	var out []string
	for _, obl := range snap.Obligations {
		if obl.BeadID == beadID && obl.State == waitauthority.ObligationPending {
			out = append(out, obl.ObligationID)
		}
	}
	slices.Sort(out)
	return out
}
