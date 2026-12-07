package waitauthority

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// CandidateVerdictInput is a standalone verifier report submitted to ApplyWait
// for Path 2 close evaluation (applies identically to all backends: agy, claude,
// pi, or custom — zero backend conditional).
type CandidateVerdictInput struct {
	VerdictID                     string
	Backend                       string
	Mode                          string // e.g., "live-readonly"
	Derived                       bool
	Verdict                       string // "pass" | "fail" | "policy_blocked" | "unavailable"
	EvaluatedCriteria             []EvaluatedCriterion
	EvaluatedDeliverableDigest    string
	EvaluatedEvidenceBundleDigest string
	VerifierContextDigest         string
	EvaluatedAt                   time.Time
	FreshnessUntil                time.Time
	RepairOfVerdictID             *string
}

// ValidateCandidatePassReport enforces all five universal candidate-PASS
// conditions across EVERY backend BEFORE storing or reusing any verifier_passed
// record:
//  1. Explicit requested criteria exist (N >= 1) and derived == false.
//  2. Exact 1:1 criterion-ID bijection (zero missing, zero extra, zero duplicates).
//  3. Exact criterion_text/criterion_digest match, pass == true, status == "pass", blocked_by == "".
//  4. Non-empty evidence/evidence_ref + valid sha256 evidence_digest bound to
//     current bead_incarnation, criteria_rev, criteria_digest,
//     verifier_context_digest, evaluated_evidence_bundle_digest, deliverable_digest.
//  5. Fail-closed rejection BEFORE store or reuse with 0 rounds spent and
//     close_proof.verifier == "not_run" (never "stale", never "fail").
func ValidateCandidatePassReport(bead *BeadRecord, in CandidateVerdictInput, checkedAt time.Time) *ProtocolError {
	if !ValidateVerdictID(in.VerdictID) {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "invalid_verdict_id", []string{"fresh_bound_verifier_pass"},
			fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: invalid verdict_id %q. Not stored as pass.", in.Backend, in.VerdictID),
			requestedIDs(bead.RequestedCriteria), evaluatedIDs(in.EvaluatedCriteria), nil)
	}
	if in.EvaluatedAt.IsZero() {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "missing_evaluated_at", []string{"fresh_bound_verifier_pass"},
			fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: missing evaluated_at timestamp. Not stored as pass.", in.Backend),
			requestedIDs(bead.RequestedCriteria), evaluatedIDs(in.EvaluatedCriteria), nil)
	}
	if len(bead.RequestedCriteria) == 0 {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "missing_explicit_acceptance_criteria", []string{"explicit_acceptance_criteria"},
			"Standalone verifier close refused: ordinary task bead lacks explicit acceptance criteria.", nil, nil, nil)
	}
	if in.Derived {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "incomplete_criterion_coverage", []string{"complete_criterion_coverage"},
			fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: derived criteria substitution is forbidden when explicit acceptance criteria exist. Not stored as pass.", in.Backend),
			requestedIDs(bead.RequestedCriteria), evaluatedIDs(in.EvaluatedCriteria), nil)
	}

	reqByID := make(map[string]CriterionSpec, len(bead.RequestedCriteria))
	reqIDs := make([]string, 0, len(bead.RequestedCriteria))
	for _, rc := range bead.RequestedCriteria {
		reqByID[rc.CriterionID] = rc
		reqIDs = append(reqIDs, rc.CriterionID)
	}

	seen := make(map[string]int, len(in.EvaluatedCriteria))
	evalIDs := make([]string, 0, len(in.EvaluatedCriteria))
	var duplicateIDs []string
	var extraIDs []string
	for _, ec := range in.EvaluatedCriteria {
		evalIDs = append(evalIDs, ec.CriterionID)
		seen[ec.CriterionID]++
		if seen[ec.CriterionID] == 2 {
			duplicateIDs = append(duplicateIDs, ec.CriterionID)
		}
		if _, ok := reqByID[ec.CriterionID]; !ok {
			extraIDs = append(extraIDs, ec.CriterionID)
		}
	}
	var missingIDs []string
	for _, id := range reqIDs {
		if seen[id] == 0 {
			missingIDs = append(missingIDs, id)
		}
	}

	if len(duplicateIDs) > 0 {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "duplicate_criterion_id", []string{"complete_criterion_coverage"},
			fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: duplicate criterion ID(s) %s. Not stored as pass.", in.Backend, strings.Join(duplicateIDs, ", ")),
			reqIDs, evalIDs, missingIDs, duplicateIDs...)
	}
	if len(missingIDs) > 0 || len(extraIDs) > 0 || len(in.EvaluatedCriteria) != len(bead.RequestedCriteria) {
		msg := fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: incomplete criterion coverage (evaluated %d of %d requested criteria; missing %s). Not stored as pass.",
			in.Backend, len(in.EvaluatedCriteria), len(bead.RequestedCriteria), strings.Join(missingIDs, ", "))
		if len(missingIDs) == 0 && len(extraIDs) > 0 {
			msg = fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: unrequested criterion ID(s) %s. Not stored as pass.",
				in.Backend, strings.Join(extraIDs, ", "))
		}
		return closeUnprovenCoverageErr(bead, in, checkedAt, "incomplete_criterion_coverage", []string{"complete_criterion_coverage"},
			msg, reqIDs, evalIDs, missingIDs)
	}

	// Check top-level bound digests against bead's current state.
	if in.EvaluatedDeliverableDigest == "" || (bead.DeliverableDigest != "" && in.EvaluatedDeliverableDigest != bead.DeliverableDigest) ||
		!ValidateSHA256Digest(in.EvaluatedDeliverableDigest) {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "mismatched_criterion_evidence", []string{"bound_criterion_evidence"},
			fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: deliverable digest mismatch. Not stored as pass.", in.Backend),
			reqIDs, evalIDs, missingIDs)
	}
	if in.EvaluatedEvidenceBundleDigest == "" || (bead.EvidenceBundleDigest != "" && in.EvaluatedEvidenceBundleDigest != bead.EvidenceBundleDigest) ||
		!ValidateSHA256Digest(in.EvaluatedEvidenceBundleDigest) {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "mismatched_criterion_evidence", []string{"bound_criterion_evidence"},
			fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: evidence bundle digest mismatch. Not stored as pass.", in.Backend),
			reqIDs, evalIDs, missingIDs)
	}
	if in.VerifierContextDigest == "" || (bead.VerifierContextHash != "" && in.VerifierContextDigest != bead.VerifierContextHash) ||
		!ValidateSHA256Digest(in.VerifierContextDigest) {
		return closeUnprovenCoverageErr(bead, in, checkedAt, "mismatched_criterion_evidence", []string{"bound_criterion_evidence"},
			fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: verifier context digest mismatch. Not stored as pass.", in.Backend),
			reqIDs, evalIDs, missingIDs)
	}

	// Verify per-criterion text/digest match, passing status, and bound evidence.
	for _, ec := range in.EvaluatedCriteria {
		rc := reqByID[ec.CriterionID]
		if ec.CriterionDigest != rc.CriterionDigest || (ec.CriterionText != "" && rc.CriterionText != "" && ec.CriterionText != rc.CriterionText) {
			return closeUnprovenCoverageErr(bead, in, checkedAt, "mismatched_criterion_evidence", []string{"bound_criterion_evidence"},
				fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: substituted criterion text/digest on %s. Not stored as pass.", in.Backend, ec.CriterionID),
				reqIDs, evalIDs, missingIDs)
		}
		if !ec.Pass || ec.Status != "pass" || ec.BlockedBy != "" {
			return closeUnprovenCoverageErr(bead, in, checkedAt, "mismatched_criterion_evidence", []string{"complete_criterion_coverage"},
				fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: non-passing criterion row %s inside candidate pass. Not stored as pass.", in.Backend, ec.CriterionID),
				reqIDs, evalIDs, missingIDs)
		}
		if (strings.TrimSpace(ec.Evidence) == "" && strings.TrimSpace(ec.EvidenceRef) == "") ||
			!ValidateSHA256Digest(ec.EvidenceDigest) ||
			ec.BoundCriteriaRev != bead.CriteriaRev ||
			ec.BoundEvidenceBundleDigest != in.EvaluatedEvidenceBundleDigest ||
			ec.BoundVerifierContextDigest != in.VerifierContextDigest {
			return closeUnprovenCoverageErr(bead, in, checkedAt, "mismatched_criterion_evidence", []string{"bound_criterion_evidence"},
				fmt.Sprintf("Standalone verifier report from backend %s rejected at verdict boundary before store/reuse: missing or mismatched bound evidence on %s. Not stored as pass.", in.Backend, ec.CriterionID),
				reqIDs, evalIDs, missingIDs)
		}
	}

	// Strict freshness check: evaluated report must have a finite freshness_until > checkedAt.
	if in.FreshnessUntil.IsZero() || !IsBeforeCutoff(checkedAt, in.FreshnessUntil) {
		return NewExpiredVerifierPassError(bead, in.VerdictID, in.FreshnessUntil, in.EvaluatedEvidenceBundleDigest, in.VerifierContextDigest, checkedAt)
	}

	return nil
}

// ValidateSubstantiveFailReport checks whether a verdict == "fail" report is a
// genuine complete negative evaluation (valid 1:1 coverage with at least one
// substantive failing criterion row and not policy_blocked).
func ValidateSubstantiveFailReport(bead *BeadRecord, in CandidateVerdictInput) (failingIDs []string, ok bool) {
	if !ValidateVerdictID(in.VerdictID) || len(bead.RequestedCriteria) == 0 || in.Derived {
		return nil, false
	}
	if !ValidateSHA256Digest(in.EvaluatedDeliverableDigest) ||
		(bead.DeliverableDigest != "" && in.EvaluatedDeliverableDigest != bead.DeliverableDigest) {
		return nil, false
	}
	if !ValidateSHA256Digest(in.EvaluatedEvidenceBundleDigest) ||
		(bead.EvidenceBundleDigest != "" && in.EvaluatedEvidenceBundleDigest != bead.EvidenceBundleDigest) {
		return nil, false
	}
	if !ValidateSHA256Digest(in.VerifierContextDigest) ||
		(bead.VerifierContextHash != "" && in.VerifierContextDigest != bead.VerifierContextHash) {
		return nil, false
	}
	reqByID := make(map[string]CriterionSpec, len(bead.RequestedCriteria))
	for _, rc := range bead.RequestedCriteria {
		reqByID[rc.CriterionID] = rc
	}
	if len(in.EvaluatedCriteria) != len(bead.RequestedCriteria) {
		return nil, false
	}
	seen := make(map[string]struct{}, len(in.EvaluatedCriteria))
	for _, ec := range in.EvaluatedCriteria {
		rc, exists := reqByID[ec.CriterionID]
		if !exists {
			return nil, false
		}
		if _, dup := seen[ec.CriterionID]; dup {
			return nil, false
		}
		seen[ec.CriterionID] = struct{}{}
		if ec.CriterionDigest != rc.CriterionDigest || (ec.CriterionText != "" && rc.CriterionText != "" && ec.CriterionText != rc.CriterionText) {
			return nil, false
		}
		if ec.Status == "policy_blocked" || ec.BlockedBy != "" {
			return nil, false
		}
		if !ec.Pass || ec.Status == "fail" {
			failingIDs = append(failingIDs, ec.CriterionID)
		}
	}
	if len(failingIDs) == 0 {
		return nil, false
	}
	slices.Sort(failingIDs)
	return failingIDs, true
}

// ValidateReusableVerifierPass validates whether bead.LatestVerifierPass may be
// reused at checkedAt without running a fresh verifier.
// Strict inequality applies: checkedAt < freshness_until (equality ALWAYS refuses
// with close_proof.verifier == "not_run" and unusable_reason == "verdict_expired").
func ValidateReusableVerifierPass(bead *BeadRecord, checkedAt time.Time) *ProtocolError {
	v := bead.LatestVerifierPass
	if v == nil || v.Outcome != VerifierPass {
		return NewError(CodeCloseUnproven, map[string]any{
			"task_state":        string(bead.Status),
			"exempt_admissions": 0,
			"close_admissions":  0,
			"missing_proof":     []string{"fresh_bound_verifier_pass"},
		}, "Standalone verifier close refused: no fresh bound verifier pass exists (verifier not run for this attempt).")
	}
	if !IsBeforeCutoff(checkedAt, v.FreshnessUntil) {
		return NewExpiredVerifierPassError(bead, v.VerdictID, v.FreshnessUntil, v.EvaluatedEvidenceBundleDigest, v.VerifierContextDigest, checkedAt)
	}
	for _, f := range bead.VerifierFailures {
		if f.EvaluatedAt.IsZero() || !f.EvaluatedAt.Before(v.EvaluatedAt) {
			return NewError(CodeCloseUnproven, map[string]any{
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
				"missing_proof":     []string{"fresh_bound_verifier_pass"},
				"close_proof": map[string]any{
					"verifier":        string(VerifierNotRun),
					"unusable_reason": "superseded_by_later_failure",
					"prior_fail_id":   f.VerdictID,
				},
			}, "Prior verifier PASS %s was superseded by later verifier failure %s.", v.VerdictID, f.VerdictID)
		}
	}
	if v.BeadIncarnation != bead.Incarnation ||
		v.CriteriaRev != bead.CriteriaRev ||
		v.CriteriaDigest != bead.CriteriaDigest ||
		v.EvaluatedDeliverableDigest != bead.DeliverableDigest ||
		v.EvaluatedEvidenceBundleDigest != bead.EvidenceBundleDigest ||
		v.VerifierContextDigest != bead.VerifierContextHash {
		return closeUnprovenMismatchReuseErr(bead, v, checkedAt)
	}
	in := CandidateVerdictInput{
		VerdictID:                     v.VerdictID,
		Backend:                       v.Backend,
		Mode:                          v.Mode,
		Derived:                       v.Derived,
		Verdict:                       "pass",
		EvaluatedCriteria:             v.EvaluatedCriteria,
		EvaluatedDeliverableDigest:    v.EvaluatedDeliverableDigest,
		EvaluatedEvidenceBundleDigest: v.EvaluatedEvidenceBundleDigest,
		VerifierContextDigest:         v.VerifierContextDigest,
		EvaluatedAt:                   v.EvaluatedAt,
		FreshnessUntil:                v.FreshnessUntil,
	}
	return ValidateCandidatePassReport(bead, in, checkedAt)
}

// NewExpiredVerifierPassError constructs the exact G5(a) wire error when a
// prior bound verifier PASS has reached or passed freshness_until.
// Note: close_proof.verifier is strictly "not_run" (NEVER "stale").
func NewExpiredVerifierPassError(bead *BeadRecord, priorVerdictID string, freshnessUntil time.Time, bundleDigest, ctxDigest string, checkedAt time.Time) *ProtocolError {
	freshStr := freshnessUntil.UTC().Format(time.RFC3339)
	checkedStr := checkedAt.UTC().Format(time.RFC3339)
	type expiredDetail struct {
		UnusableReason                string `json:"unusable_reason"`
		PriorVerdictID                string `json:"prior_verdict_id"`
		PriorVerdictOutcome           string `json:"prior_verdict_outcome"`
		FreshnessUntil                string `json:"freshness_until"`
		EvaluatedEvidenceBundleDigest string `json:"evaluated_evidence_bundle_digest"`
		VerifierContextDigest         string `json:"verifier_context_digest"`
		CheckedAt                     string `json:"checked_at"`
	}
	type expiredCloseProof struct {
		OwnCompletedPR           ProofStatus    `json:"own_completed_pr"`
		MergedAtBoundHead        ProofStatus    `json:"merged_at_bound_head"`
		RemainingWork            RemainingWork  `json:"remaining_work"`
		CleanHoldsAndObligations ProofStatus    `json:"clean_holds_and_obligations"`
		Verifier                 VerifierStatus `json:"verifier"`
		MissingProof             []string       `json:"missing_proof"`
		BeadIncarnation          int            `json:"bead_incarnation"`
		CriteriaRev              int            `json:"criteria_rev"`
		CriteriaDigest           string         `json:"criteria_digest"`
		VerifierDetail           expiredDetail  `json:"verifier_detail"`
	}
	return newOrderedError(
		CodeCloseUnproven,
		fmt.Sprintf("Standalone verifier close refused: prior bound verifier pass %s reached freshness cutoff %s (re-verification required; verifier not run for this attempt).", priorVerdictID, freshStr),
		detailField{Key: "task_state", Val: string(bead.Status)},
		detailField{Key: "exempt_admissions", Val: 0},
		detailField{Key: "close_admissions", Val: 0},
		detailField{Key: "missing_proof", Val: []string{"fresh_bound_verifier_pass"}},
		detailField{Key: "close_proof", Val: expiredCloseProof{
			OwnCompletedPR:           ProofUnproven,
			MergedAtBoundHead:        ProofUnproven,
			RemainingWork:            RemainingUnknown,
			CleanHoldsAndObligations: ProofProven,
			Verifier:                 VerifierNotRun,
			MissingProof:             []string{"fresh_bound_verifier_pass"},
			BeadIncarnation:          bead.Incarnation,
			CriteriaRev:              bead.CriteriaRev,
			CriteriaDigest:           bead.CriteriaDigest,
			VerifierDetail: expiredDetail{
				UnusableReason:                "verdict_expired",
				PriorVerdictID:                priorVerdictID,
				PriorVerdictOutcome:           "pass",
				FreshnessUntil:                freshStr,
				EvaluatedEvidenceBundleDigest: bundleDigest,
				VerifierContextDigest:         ctxDigest,
				CheckedAt:                     checkedStr,
			},
		}},
	)
}

func closeUnprovenCoverageErr(
	bead *BeadRecord,
	in CandidateVerdictInput,
	checkedAt time.Time,
	unusableReason string,
	missingProof []string,
	message string,
	reqIDs, evalIDs, missingIDs []string,
	duplicateIDs ...string,
) *ProtocolError {
	if reqIDs == nil {
		reqIDs = []string{}
	}
	if evalIDs == nil {
		evalIDs = []string{}
	}
	if missingIDs == nil {
		missingIDs = []string{}
	}
	if duplicateIDs == nil {
		duplicateIDs = []string{}
	}
	mode := in.Mode
	if mode == "" {
		mode = "live-readonly"
	}
	type coverageDetail struct {
		Backend                       string   `json:"backend"`
		Mode                          string   `json:"mode"`
		UnusableReason                string   `json:"unusable_reason"`
		RequestedCriterionIDs         []string `json:"requested_criterion_ids"`
		EvaluatedCriterionIDs         []string `json:"evaluated_criterion_ids"`
		MissingCriterionIDs           []string `json:"missing_criterion_ids"`
		DuplicateCriterionIDs         []string `json:"duplicate_criterion_ids"`
		EvaluatedEvidenceBundleDigest string   `json:"evaluated_evidence_bundle_digest"`
		VerifierContextDigest         string   `json:"verifier_context_digest"`
		CheckedAt                     string   `json:"checked_at"`
	}
	type coverageCloseProof struct {
		OwnCompletedPR           ProofStatus    `json:"own_completed_pr"`
		MergedAtBoundHead        ProofStatus    `json:"merged_at_bound_head"`
		RemainingWork            RemainingWork  `json:"remaining_work"`
		CleanHoldsAndObligations ProofStatus    `json:"clean_holds_and_obligations"`
		Verifier                 VerifierStatus `json:"verifier"`
		MissingProof             []string       `json:"missing_proof"`
		BeadIncarnation          int            `json:"bead_incarnation"`
		CriteriaRev              int            `json:"criteria_rev"`
		CriteriaDigest           string         `json:"criteria_digest"`
		VerifierDetail           coverageDetail `json:"verifier_detail"`
	}
	return newOrderedError(
		CodeCloseUnproven,
		message,
		detailField{Key: "task_state", Val: string(bead.Status)},
		detailField{Key: "exempt_admissions", Val: 0},
		detailField{Key: "close_admissions", Val: 0},
		detailField{Key: "verdict_stored_as_pass", Val: false},
		detailField{Key: "missing_proof", Val: missingProof},
		detailField{Key: "close_proof", Val: coverageCloseProof{
			OwnCompletedPR:           ProofUnproven,
			MergedAtBoundHead:        ProofUnproven,
			RemainingWork:            RemainingUnknown,
			CleanHoldsAndObligations: ProofProven,
			Verifier:                 VerifierNotRun,
			MissingProof:             missingProof,
			BeadIncarnation:          bead.Incarnation,
			CriteriaRev:              bead.CriteriaRev,
			CriteriaDigest:           bead.CriteriaDigest,
			VerifierDetail: coverageDetail{
				Backend:                       in.Backend,
				Mode:                          mode,
				UnusableReason:                unusableReason,
				RequestedCriterionIDs:         reqIDs,
				EvaluatedCriterionIDs:         evalIDs,
				MissingCriterionIDs:           missingIDs,
				DuplicateCriterionIDs:         duplicateIDs,
				EvaluatedEvidenceBundleDigest: in.EvaluatedEvidenceBundleDigest,
				VerifierContextDigest:         in.VerifierContextDigest,
				CheckedAt:                     checkedAt.UTC().Format(time.RFC3339),
			},
		}},
	)
}

func closeUnprovenMismatchReuseErr(bead *BeadRecord, v *VerifierVerdict, checkedAt time.Time) *ProtocolError {
	return newOrderedError(
		CodeCloseUnproven,
		fmt.Sprintf("Standalone verifier close refused: prior verifier pass %s is no longer bound to current bead incarnation/criteria/deliverable/evidence (verifier not run for this attempt).", v.VerdictID),
		detailField{Key: "task_state", Val: string(bead.Status)},
		detailField{Key: "exempt_admissions", Val: 0},
		detailField{Key: "close_admissions", Val: 0},
		detailField{Key: "verdict_stored_as_pass", Val: false},
		detailField{Key: "missing_proof", Val: []string{"bound_criterion_evidence"}},
		detailField{Key: "close_proof", Val: map[string]any{
			"own_completed_pr":            ProofUnproven,
			"merged_at_bound_head":        ProofUnproven,
			"remaining_work":              RemainingUnknown,
			"clean_holds_and_obligations": ProofProven,
			"verifier":                    VerifierNotRun,
			"missing_proof":               []string{"bound_criterion_evidence"},
			"bead_incarnation":            bead.Incarnation,
			"criteria_rev":                bead.CriteriaRev,
			"criteria_digest":             bead.CriteriaDigest,
			"verifier_detail": map[string]any{
				"unusable_reason":                  "mismatched_criterion_evidence",
				"prior_verdict_id":                 v.VerdictID,
				"prior_verdict_outcome":            "pass",
				"evaluated_evidence_bundle_digest": v.EvaluatedEvidenceBundleDigest,
				"verifier_context_digest":          v.VerifierContextDigest,
				"checked_at":                       checkedAt.UTC().Format(time.RFC3339),
			},
		}},
	)
}

func requestedIDs(specs []CriterionSpec) []string {
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		out = append(out, s.CriterionID)
	}
	return out
}

func evaluatedIDs(evals []EvaluatedCriterion) []string {
	out := make([]string, 0, len(evals))
	for _, e := range evals {
		out = append(out, e.CriterionID)
	}
	return out
}
