package waitconsumer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// LegacyCloseContext captures read-only metadata from a pre-existing legacy
// local_store JobVerbClose history when emitting a separate witnessed
// authoritative_v2 refusal event without mutating legacy job.json/events.jsonl.
type LegacyCloseContext struct {
	RunID                 string
	PriorAuthorityGrade   string
	PriorState            string
	PriorAuthStatus       string
	PriorAuthMode         string
	PriorChooser          any
	PriorReceiptID        *string
	PriorResult           any
	ExternalBeadTaskState waitauthority.BeadStatus
}

// RefuseDelegatedClose enforces D1 Option 2 unconditionally across every
// delegated CLOSE ingress and pre-existing JobVerbClose history. It never
// mutates legacy job.json/events.jsonl, mints 0 receipts, admits 0 closes,
// creates 0 forged evaluators, and returns exact 503 unsupported_authority.
func RefuseDelegatedClose(
	ctx context.Context,
	auth waitauthority.ApplyWait,
	fenceTerm uint64,
	ingress waitauthority.IngressContext,
	beadID string,
	legacy *LegacyCloseContext,
	now time.Time,
) (*WitnessedRefusalEvent, *waitauthority.ProtocolError) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	taskState := waitauthority.BeadStatusOpen
	if legacy != nil && legacy.ExternalBeadTaskState != "" {
		taskState = legacy.ExternalBeadTaskState
	}

	var perr *waitauthority.ProtocolError
	if auth != nil {
		_, perr = auth.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm:  fenceTerm,
			Ingress:    ingress,
			Mode:       waitauthority.CloseModeDelegated,
			WriterKind: "job",
			BeadID:     beadID,
		})
	}
	// If ApplyWait observed the authoritative bead as closed, reflect that in taskState.
	if perr != nil && perr.Details != nil {
		if ts, ok := perr.Details["task_state"].(string); ok && ts == string(waitauthority.BeadStatusClosed) {
			taskState = waitauthority.BeadStatusClosed
		}
	}

	isPreExistingLegacy := legacy != nil && legacy.RunID != ""
	if isPreExistingLegacy && taskState == waitauthority.BeadStatusClosed && (perr == nil || perr.Code == waitauthority.CodeUnsupportedAuthority) {
		perr = waitauthority.NewError(waitauthority.CodeInvalidTransition, map[string]any{
			"reason":              "already_closed_by_other_attempt",
			"effects_disposition": "disabled",
			"task_state":          string(waitauthority.BeadStatusClosed),
			"exempt_admissions":   0,
			"close_admissions":    0,
		}, "Pre-existing delegated CLOSE %s targets bead %s which is already closed by another actor (no legacy mutation, no synthetic success).", legacy.RunID, beadID)
		ev := &WitnessedRefusalEvent{
			V:                              waitauthority.ProtocolVersion,
			Kind:                           "run.refused",
			AuthorityGrade:                 string(waitauthority.AuthorityGradeAuthoritativeV2),
			RecordedAt:                     now,
			Bead:                           beadID,
			LegacyHistoryImmutable:         true,
			RetroactivePromotionProhibited: true,
			RefusalCode:                    waitauthority.CodeInvalidTransition,
			Reason:                         "already_closed_by_other_attempt",
			RequiredGate:                   "D1",
			NewReceiptsMinted:              0,
			ExemptAdmissions:               0,
			CloseAdmissions:                0,
			Evaluator:                      nil,
			EffectsDisposition:             "disabled",
			TaskState:                      waitauthority.BeadStatusClosed,
			RunID:                          legacy.RunID,
			TargetPriorAuthorityGrade:      legacy.PriorAuthorityGrade,
			TargetPriorState:               legacy.PriorState,
			TargetPriorAuthorizationStatus: legacy.PriorAuthStatus,
			TargetPriorAuthorizationMode:   legacy.PriorAuthMode,
			TargetPriorChooser:             legacy.PriorChooser,
			TargetPriorReceiptID:           legacy.PriorReceiptID,
			TargetPriorResult:              legacy.PriorResult,
		}
		return ev, perr
	}

	if perr == nil {
		perr = waitauthority.NewDelegatedCloseDisabledError(taskState)
	}
	// Preserve task_state in details for callers inspecting external-close races.
	if perr.Code == waitauthority.CodeUnsupportedAuthority && taskState != "" {
		if perr.Details == nil {
			perr.Details = map[string]any{}
		}
		if _, ok := perr.Details["effects_disposition"]; !ok {
			perr.Details["effects_disposition"] = "disabled"
		}
	}

	ev := &WitnessedRefusalEvent{
		V:                              waitauthority.ProtocolVersion,
		Kind:                           "run.refused",
		AuthorityGrade:                 string(waitauthority.AuthorityGradeAuthoritativeV2),
		RecordedAt:                     now,
		Bead:                           beadID,
		LegacyHistoryImmutable:         true,
		RetroactivePromotionProhibited: true,
		RefusalCode:                    waitauthority.CodeUnsupportedAuthority,
		Reason:                         "delegated_close_disabled",
		RequiredGate:                   "D1",
		NewReceiptsMinted:              0,
		ExemptAdmissions:               0,
		CloseAdmissions:                0,
		Evaluator:                      nil,
		EffectsDisposition:             "disabled",
		TaskState:                      taskState,
	}
	if legacy != nil {
		ev.RunID = legacy.RunID
		ev.TargetPriorAuthorityGrade = legacy.PriorAuthorityGrade
		ev.TargetPriorState = legacy.PriorState
		ev.TargetPriorAuthorizationStatus = legacy.PriorAuthStatus
		ev.TargetPriorAuthorizationMode = legacy.PriorAuthMode
		ev.TargetPriorChooser = legacy.PriorChooser
		ev.TargetPriorReceiptID = legacy.PriorReceiptID
		ev.TargetPriorResult = legacy.PriorResult
	}
	return ev, perr
}

// RefuseExcludedCloseWriter routes direct-writer exclusions (verify,
// orphanfinish, ticker, bd_proxy, raw_sql, bd_close, stale_binary, maintenance)
// through ApplyWait when available, or returns a fail-closed 503/403
// ProtocolError directly when no authority is wired. It guarantees 0 close
// admissions across all active statuses.
func RefuseExcludedCloseWriter(
	ctx context.Context,
	auth waitauthority.ApplyWait,
	fenceTerm uint64,
	ingress waitauthority.IngressContext,
	writerKind string,
	beadID string,
	reason string,
) *waitauthority.ProtocolError {
	if auth != nil {
		_, perr := auth.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm:  fenceTerm,
			Ingress:    ingress,
			Mode:       waitauthority.CloseModeRawWriter,
			WriterKind: writerKind,
			BeadID:     beadID,
			Reason:     reason,
		})
		if perr != nil {
			return perr
		}
		return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason":            "excluded_close_writer",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Writer %q is excluded from closing beads.", writerKind)
	}

	switch writerKind {
	case "verify":
		return waitauthority.NewError(waitauthority.CodeUnsupportedAuthority, map[string]any{
			"reason":            "verify_close_excluded",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "verify is advisory flag-only and excluded from closing beads outside ApplyWait.")
	case "orphanfinish", "ticker":
		return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason":            "excluded_close_writer",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Writer %q has zero close authority; orphan-finish may only flag or escalate to needs_me.", writerKind)
	default:
		return waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason":            "direct_close_forbidden",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Direct close writer %q is excluded from closing beads outside ApplyWait.", writerKind)
	}
}

// CloseTypedHelper closes ONLY typed internal_review_helper (for reviewloop) or
// internal_council_helper (for council) sub-beads strictly through ApplyWait
// bound to a verified frozen artifact SHA-256 digest. Ordinary kind == "task"
// beads are structurally refused at storage.
func CloseTypedHelper(
	ctx context.Context,
	auth waitauthority.ApplyWait,
	fenceTerm uint64,
	ingress waitauthority.IngressContext,
	writerKind string,
	beadID string,
	reason string,
	artifactSHA256 string,
) (*waitauthority.CloseBeadResponse, *waitauthority.ProtocolError) {
	if writerKind != "reviewloop" && writerKind != "council" {
		return nil, waitauthority.NewError(waitauthority.CodeNotAuthorized, map[string]any{
			"reason":            "excluded_close_writer",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Helper cleanup accepts only reviewloop or council writers, got %q.", writerKind)
	}
	if auth == nil {
		return nil, waitauthority.NewError(waitauthority.CodeUnsupportedAuthority, map[string]any{
			"reason":            "helper_close_requires_apply_wait",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Helper sub-bead cleanup requires ApplyWait; raw bd close is forbidden.")
	}
	if !waitauthority.ValidateSHA256Digest(artifactSHA256) {
		return nil, waitauthority.NewError(waitauthority.CodeCloseUnproven, map[string]any{
			"reason":            "missing_frozen_helper_artifact_digest",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Helper cleanup for %s requires a valid frozen artifact sha256 digest.", beadID)
	}
	return auth.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm:            fenceTerm,
		Ingress:              ingress,
		Mode:                 waitauthority.CloseModeHelperCleanup,
		WriterKind:           writerKind,
		BeadID:               beadID,
		Reason:               reason,
		HelperArtifactSHA256: artifactSHA256,
	})
}

// ComputeFrozenArtifactDigest returns canonical "sha256:<64hex>" over data.
func ComputeFrozenArtifactDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// CanonicalCriterionSpecs derives deterministic canonical CriterionSpec entries
// (c1..cN with sha256 criterion_digest) and the aggregate criteria_digest from
// explicit acceptance criterion strings.
func CanonicalCriterionSpecs(criteria []string) (specs []waitauthority.CriterionSpec, criteriaDigest string) {
	if len(criteria) == 0 {
		return nil, ""
	}
	specs = make([]waitauthority.CriterionSpec, 0, len(criteria))
	var b strings.Builder
	for i, text := range criteria {
		id := fmt.Sprintf("c%d", i+1)
		d := ComputeFrozenArtifactDigest([]byte(text))
		specs = append(specs, waitauthority.CriterionSpec{
			CriterionID:     id,
			CriterionText:   text,
			CriterionDigest: d,
		})
		fmt.Fprintf(&b, "%s\x00%s\x00%s\n", id, d, text)
	}
	return specs, ComputeFrozenArtifactDigest([]byte(b.String()))
}
