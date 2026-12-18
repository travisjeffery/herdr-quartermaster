package protocol

// BeadStatus is a task status as the close refusals report it.
type BeadStatus string

const (
	BeadStatusOpen       BeadStatus = "open"
	BeadStatusInProgress BeadStatus = "in_progress"
	BeadStatusBlocked    BeadStatus = "blocked"
	BeadStatusNeedsMe    BeadStatus = "needs_me"
	BeadStatusPaused     BeadStatus = "paused"
	BeadStatusClosed     BeadStatus = "closed"
)

// Close-proof values reported in close_unproven details.
const (
	ProofProven      = "proven"
	ProofUnproven    = "unproven"
	RemainingUnknown = "unknown"
	VerifierNotRun   = "not_run"
)

// NewDelegatedCloseDisabledError is the 503 every delegated CLOSE gets.
func NewDelegatedCloseDisabledError(taskState BeadStatus) *ProtocolError {
	if taskState == "" {
		taskState = BeadStatusOpen
	}
	return newOrderedError(
		CodeUnsupportedAuthority,
		"Delegated CLOSE is unconditionally disabled under V2-Auth (D1 Option 2). Close via standalone verifier close (`quartermaster close --by worker|coordinator`) or, where separate-custody operator capability is provisioned, direct Path 1 operator evaluation.",
		detailField{Key: "verb", Val: "CLOSE"},
		detailField{Key: "reason", Val: "delegated_close_disabled"},
		detailField{Key: "required_stage", Val: "V2-Auth"},
		detailField{Key: "required_gate", Val: "D1"},
		detailField{Key: "exempt_admissions", Val: 0},
		detailField{Key: "close_admissions", Val: 0},
		detailField{Key: "task_state", Val: string(taskState)},
	)
}

// RefuseDelegatedClose refuses a delegated CLOSE of beadID. runID names a
// pre-existing delegated close job ("" for a new request) and taskState is
// the task's current status. A pre-existing job whose task is already closed
// gets 409 already_closed_by_other_attempt; everything else gets the 503 of
// NewDelegatedCloseDisabledError, with effects_disposition "disabled" in its
// details.
func RefuseDelegatedClose(beadID, runID string, taskState BeadStatus) *ProtocolError {
	if taskState == "" {
		taskState = BeadStatusOpen
	}
	if runID != "" && taskState == BeadStatusClosed {
		return NewError(CodeInvalidTransition, map[string]any{
			"reason":              "already_closed_by_other_attempt",
			"effects_disposition": "disabled",
			"task_state":          string(BeadStatusClosed),
			"exempt_admissions":   0,
			"close_admissions":    0,
		}, "Pre-existing delegated CLOSE %s targets bead %s which is already closed by another actor (no legacy mutation, no synthetic success).", runID, beadID)
	}
	perr := NewDelegatedCloseDisabledError(taskState)
	if perr.Details == nil {
		perr.Details = map[string]any{}
	}
	if _, ok := perr.Details["effects_disposition"]; !ok {
		perr.Details["effects_disposition"] = "disabled"
	}
	return perr
}

// RefuseExcludedCloseWriter is the refusal a writer excluded from closing
// tasks gets: verify is advisory (503), orphan-finish and the ticker have no
// close authority (403), and any other direct writer is forbidden (403).
func RefuseExcludedCloseWriter(writerKind string) *ProtocolError {
	switch writerKind {
	case "verify":
		return NewError(CodeUnsupportedAuthority, map[string]any{
			"reason":            "verify_close_excluded",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "verify is advisory flag-only and excluded from closing beads outside ApplyWait.")
	case "orphanfinish", "ticker":
		return NewError(CodeNotAuthorized, map[string]any{
			"reason":            "excluded_close_writer",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Writer %q has zero close authority; orphan-finish may only flag or escalate to needs_me.", writerKind)
	default:
		return NewError(CodeNotAuthorized, map[string]any{
			"reason":            "direct_close_forbidden",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Direct close writer %q is excluded from closing beads outside ApplyWait.", writerKind)
	}
}

// RefuseHelperClose is the refusal a review-loop or council helper close
// gets: helper sub-tasks are never closed by a raw close.
func RefuseHelperClose(writerKind string) *ProtocolError {
	if writerKind != "reviewloop" && writerKind != "council" {
		return NewError(CodeNotAuthorized, map[string]any{
			"reason":            "excluded_close_writer",
			"writer":            writerKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Helper cleanup accepts only reviewloop or council writers, got %q.", writerKind)
	}
	return NewError(CodeUnsupportedAuthority, map[string]any{
		"reason":            "helper_close_requires_apply_wait",
		"writer":            writerKind,
		"exempt_admissions": 0,
		"close_admissions":  0,
	}, "Helper sub-bead cleanup requires ApplyWait; raw bd close is forbidden.")
}
