package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Pure, lock-free, strict read-only unified run projector over the two durable
// stores (<state>/delegations/ and <state>/jobs/).
//
// Invariants enforced here:
//   - Zero filesystem writes, lock files, directory creation, or legacy dir
//     migration; never invokes probeJobEffect or mutating store readers.
//   - Deterministic URL-safe run_id bijection:
//       run-g-<12 lowercase hex> <-> dlg-<12 lowercase hex>  (delegations/)
//       run-v-<64 lowercase hex> <-> <64 lowercase hex>      (jobs/)
//       run-a-<32 lowercase hex>                             (reserved)
//   - Strict syntax validation before any storage access; short hex prefixes
//     are rejected with invalid_request (prefix_disallowed).
//   - Strict corrupt-record detection: malformed specs, version/id/digest
//     mismatches, missing/empty events.jsonl, torn JSONL lines, unknown states
//     or event kinds, illegal transitions, symlinks, non-regular entries, and
//     corrupt hold records fail closed with a typed corrupt_record error
//     (qmpUnavailable) rather than being skipped or coerced to queued.
//   - Orthogonal RunEnvelope axes: authority_grade is always "local_store",
//     as_of.authoritative is false, lineage is null, authorization splits
//     chooser/executor/evaluator (never conflating consent with evaluation),
//     wait kinds are never conflated or inferred from prose, and terminal run
//     state never overrides an indeterminate effect slot.

const (
	WorkEnvelopeKindRun       = "run"
	WorkEnvelopeKindRunList   = "run_list"
	WorkEnvelopeKindAdmission = "admission"

	WorkRunKindGoal = "goal"
	WorkRunKindVerb = "verb"

	WorkRunStoreDelegations   = "delegations"
	WorkRunStoreJobs          = "jobs"
	WorkRunStoreAuthoritative = "authoritative"
	WorkRunStoreMulti         = "multi"

	WorkAuthorityLocalStore = "local_store"
	WorkAuthorityV2         = "authoritative_v2"

	WorkSnapshotBestEffort = "local_best_effort"
	WorkQualityComplete    = "complete"
	WorkQualityUnproven    = "unproven"
	WorkQualityCorrupt     = "corrupt"
	WorkQualityQuarantined = "quarantined"

	WorkStateUnknown = "unknown"

	WorkUncertaintyHistoryUnproven = "history_unproven"
	WorkUncertaintyCorruptRecord   = "corrupt_record"
	WorkUncertaintyQuarantined     = "quarantined"

	// Wait kinds: strictly orthogonal and never conflated.
	WorkWaitInputRequired        = "input_required"
	WorkWaitApprovalRequired     = "approval_required"
	WorkWaitHumanCommandRequired = "human_command_required"
	WorkWaitHeld                 = "held"
	WorkWaitDependency           = "dependency_wait"
	WorkWaitUnknown              = "unknown"

	// Authorization status values.
	WorkAuthNotRequired    = "not_required"
	WorkAuthRequested      = "requested"
	WorkAuthGrantedAttempt = "granted_attempt"
	WorkAuthDenied         = "denied"
	WorkAuthExpired        = "expired"
	WorkAuthWithdrawn      = "withdrawn"
	WorkAuthUnknown        = "unknown"

	// Authorization mode values.
	WorkAuthModeNone             = "none"
	WorkAuthModeDialAuto         = "dial_auto"
	WorkAuthModeLocalClaimed     = "local_claimed"
	WorkAuthModeLegacyParked     = "legacy_parked_answer"
	WorkAuthModeHumanReceipt     = "human_receipt"
	WorkAuthModeOperatorAttested = "operator_attested"
	WorkAuthModeUnknown          = "unknown"

	// Evaluation states (distinct from chooser consent).
	WorkEvalNotApplicable  = "not_applicable"
	WorkEvalPending        = "pending"
	WorkEvalVerifierPassed = "verifier_passed"
	WorkEvalVerifierFailed = "verifier_failed"
	WorkEvalHumanEvaluated = "human_evaluated"
	WorkEvalExemptProven   = "exempt_proven"
	WorkEvalHeldUnproven   = "held_unproven"

	// Effect slot states.
	WorkEffectNotApplicable = "not_applicable"
	WorkEffectPlanned       = "planned"
	WorkEffectQueued        = "queued"
	WorkEffectAdmitted      = "admitted"
	WorkEffectSucceeded     = "succeeded"
	WorkEffectFailed        = "failed"
	WorkEffectSuppressed    = "suppressed"
	WorkEffectIndeterminate = "indeterminate"
	WorkEffectDisabled      = "disabled"
	WorkEffectUnknown       = "unknown"

	// Close-proof status tokens.
	WorkProofProven    = "proven"
	WorkProofUnproven  = "unproven"
	WorkProofUnknown   = "unknown"
	WorkProofNone      = "none"
	WorkProofPresent   = "present"
	WorkVerifierPass   = "pass"
	WorkVerifierFail   = "fail"
	WorkVerifierNotRun = "not_run"

	// Result provenance values.
	WorkProvenanceReplierAsserted = "replier_asserted"
	WorkProvenanceLegacyOwner     = "legacy_owner_state"
	WorkProvenanceVerifiedIndep   = "verified_independent"

	// Actor attestation levels and channels.
	WorkAttestUnknown            = "unknown"
	WorkAttestOperatorCapability = "operator_capability"
	WorkAttestLiveReadonly       = "live_readonly"
	WorkViaLocalStore            = "local_store"
	WorkViaApplyWait             = "apply_wait"
	WorkViaOperatorSigner        = "operator_signer"
	WorkViaOperatorSocket        = "operator_socket"

	workRunMaxSpecBytes      = 1 << 20  // 1 MiB cap for spec/hold JSON files
	workRunMaxEventsBytes    = 32 << 20 // 32 MiB cap for events.jsonl
	workRunMaxEventLineBytes = 1 << 20  // 1 MiB cap per JSONL line
)

// WorkProjectionMode selects caller-appropriate redaction without altering
// canonical identity or orthogonal state semantics.
type WorkProjectionMode string

const (
	WorkProjectionLocal   WorkProjectionMode = "local"
	WorkProjectionMinimal WorkProjectionMode = "minimal"
	WorkProjectionAgent   WorkProjectionMode = "agent"
)

var (
	workRunCanonicalIDRE    = regexp.MustCompile(`^run-(g-[0-9a-f]{12}|v-[0-9a-f]{64}|a-[0-9a-f]{32})$`)
	workShortBareHexRE      = regexp.MustCompile(`^[0-9a-f]{1,63}$`)
	workShortDelegationIDRE = regexp.MustCompile(`^dlg-[0-9a-f]{1,11}$`)
	workShortRunGoalIDRE    = regexp.MustCompile(`^run-g-[0-9a-f]{1,11}$`)
	workShortRunVerbIDRE    = regexp.MustCompile(`^run-v-[0-9a-f]{1,63}$`)
	workShortRunAuthIDRE    = regexp.MustCompile(`^run-a-[0-9a-f]{1,31}$`)
	workTapURLRE            = regexp.MustCompile(`(?i)https?://[^\s"'<>]*(?:/|%2f)(?:t|%74)(?:a|%61)(?:p|%70)(?:/|%2f)[^\s"'<>]*|(?:\A|[\s("'\[=:])(?i)/tap/[A-Za-z0-9._~%-]+`)
	workCredURLRE           = regexp.MustCompile(`(?i)https?://[^\s"'<>/?#@]+@[^\s"'<>]+`)
)

// WorkLegacyRef identifies the backing legacy store record for a run.
type WorkLegacyRef struct {
	Store     string `json:"store"`
	ID        string `json:"id"`
	AliasUsed bool   `json:"alias_used"`
}

// WorkRunRef is a syntactically parsed run identifier before storage lookup.
type WorkRunRef struct {
	CanonicalID string
	Kind        string
	Store       string
	NativeID    string
	LegacyRef   *WorkLegacyRef
}

// WorkRunLineage holds owner-assigned sub-run nesting linkage. On stores that
// do not persist parent linkage, reads always emit nil (JSON null).
type WorkRunLineage struct {
	ParentRunID       string `json:"parent_run_id"`
	RootRunID         string `json:"root_run_id"`
	Depth             int    `json:"depth"`
	Slot              string `json:"slot,omitempty"`
	TriggerDecisionID string `json:"trigger_decision_id,omitempty"`
	TriggerReceiptID  string `json:"trigger_receipt_id,omitempty"`
	TriggerSlotID     string `json:"trigger_slot_id,omitempty"`
}

// WorkWait describes why an active run is waiting, separating in-band
// clarification, out-of-band human approval, human commands, holds, and
// dependency waits.
type WorkWait struct {
	Kind         string     `json:"kind"`
	DecisionID   string     `json:"decision_id,omitempty"`
	ObligationID string     `json:"obligation_id,omitempty"`
	Rev          int        `json:"rev,omitempty"`
	Class        *int       `json:"class,omitempty"`
	Critical     *bool      `json:"critical,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	ReviewURL    string     `json:"review_url,omitempty"`
	Holder       string     `json:"holder,omitempty"`
	TargetHash   string     `json:"target_hash,omitempty"`
}

// WorkObligation is an independent human command obligation (e.g. RUN:).
type WorkObligation struct {
	ObligationID  string     `json:"obligation_id"`
	Kind          string     `json:"kind"`
	State         string     `json:"state"`
	CommandDigest string     `json:"command_digest,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	ResolvedAt    *time.Time `json:"resolved_at,omitempty"`
}

// WorkActorAttestView is the sanitized attestation summary carried on an actor.
type WorkActorAttestView struct {
	Level string `json:"level"`
	Via   string `json:"via,omitempty"`
}

// WorkActorSummary identifies an actor role (chooser, executor, or evaluator).
type WorkActorSummary struct {
	Kind        string              `json:"kind"`
	Name        string              `json:"name,omitempty"`
	Attestation WorkActorAttestView `json:"attestation"`
}

// WorkAuthorization separates consent to attempt (chooser), execution
// (executor), and acceptance evaluation (evaluator).
type WorkAuthorization struct {
	Status          string            `json:"status"`
	Mode            string            `json:"mode"`
	DecisionID      *string           `json:"decision_id"`
	ReceiptID       *string           `json:"receipt_id"`
	Chooser         *WorkActorSummary `json:"chooser"`
	Executor        *WorkActorSummary `json:"executor"`
	Evaluator       *WorkActorSummary `json:"evaluator"`
	EvaluationState string            `json:"evaluation_state"`
	UseUntil        *time.Time        `json:"use_until"`
	Holds           []string          `json:"holds"`
}

// WorkEffectEvidence holds structured non-prose target state recorded with a
// succeeded effect slot.
type WorkEffectEvidence struct {
	BeadStatus string `json:"bead_status,omitempty"`
	PRState    string `json:"pr_state,omitempty"`
	Checks     string `json:"checks,omitempty"`
	Head       string `json:"head,omitempty"`
}

// WorkEffectSlot tracks one external effect slot independently of run state.
type WorkEffectSlot struct {
	SlotID     string              `json:"slot_id"`
	Kind       string              `json:"kind"`
	Target     string              `json:"target,omitempty"`
	Head       string              `json:"head,omitempty"`
	Attempt    int                 `json:"attempt"`
	ReceiptID  *string             `json:"receipt_id"`
	UseUntil   *time.Time          `json:"use_until"`
	State      string              `json:"state"`
	Provenance string              `json:"provenance"`
	Evidence   *WorkEffectEvidence `json:"evidence"`
}

// WorkCloseVerifierDetail captures structured non-delegated verifier audit
// metadata while preserving the closed 3-value close_proof.verifier enum.
type WorkCloseVerifierDetail struct {
	VerdictID                     string                             `json:"verdict_id,omitempty"`
	Outcome                       string                             `json:"outcome,omitempty"`
	RequestedCriterionIDs         []string                           `json:"requested_criterion_ids,omitempty"`
	EvaluatedCriteria             []waitauthority.EvaluatedCriterion `json:"evaluated_criteria,omitempty"`
	UnusableReason                *string                            `json:"unusable_reason,omitempty"`
	PriorVerdictID                string                             `json:"prior_verdict_id,omitempty"`
	PriorVerdictOutcome           string                             `json:"prior_verdict_outcome,omitempty"`
	FreshnessUntil                *time.Time                         `json:"freshness_until,omitempty"`
	EvaluatedEvidenceBundleDigest string                             `json:"evaluated_evidence_bundle_digest,omitempty"`
	VerifierContextDigest         string                             `json:"verifier_context_digest,omitempty"`
}

// WorkCloseHumanEvaluation captures storage-verified Path 1 direct operator
// evaluation attestation fields on non-delegated local closes.
type WorkCloseHumanEvaluation struct {
	AttestationID                   string     `json:"attestation_id"`
	EvalChallengeID                 string     `json:"eval_challenge_id"`
	EvalIssuedAt                    time.Time  `json:"eval_issued_at"`
	EvalExpiresAt                   time.Time  `json:"eval_expires_at"`
	Channel                         string     `json:"channel"`
	CapabilityKind                  string     `json:"capability_kind"`
	KeyFingerprintSHA256            string     `json:"key_fingerprint_sha256,omitempty"`
	PeerUID                         *uint32    `json:"peer_uid,omitempty"`
	DeviceID                        string     `json:"device_id,omitempty"`
	SignedPayloadDigest             *string    `json:"signed_payload_digest"`
	PriorFailuresAcknowledged       []string   `json:"prior_failures_acknowledged"`
	PriorFailuresAcknowledgedDigest string     `json:"prior_failures_acknowledged_digest"`
	EvaluatedDeliverableDigest      string     `json:"evaluated_deliverable_digest"`
	EvaluatedEvidenceBundleDigest   string     `json:"evaluated_evidence_bundle_digest"`
	CheckedAt                       *time.Time `json:"checked_at,omitempty"`
}

// WorkCloseProof records positive-proof evidence for CLOSE runs and
// non-delegated close observations. Verifier is strictly closed over
// {"pass", "fail", "not_run"} and never emits "stale".
type WorkCloseProof struct {
	OwnCompletedPR           string                    `json:"own_completed_pr"`
	MergedAtBoundHead        string                    `json:"merged_at_bound_head"`
	RemainingWork            string                    `json:"remaining_work"`
	CleanHoldsAndObligations string                    `json:"clean_holds_and_obligations"`
	Verifier                 string                    `json:"verifier"`
	MissingProof             []string                  `json:"missing_proof"`
	BeadIncarnation          int                       `json:"bead_incarnation,omitempty"`
	CriteriaRev              int                       `json:"criteria_rev,omitempty"`
	CriteriaDigest           string                    `json:"criteria_digest,omitempty"`
	VerifierDetail           *WorkCloseVerifierDetail  `json:"verifier_detail,omitempty"`
	HumanEvaluation          *WorkCloseHumanEvaluation `json:"human_evaluation,omitempty"`
	CheckedAt                *time.Time                `json:"checked_at,omitempty"`
}

// WorkResultEnvelope is the terminal outcome payload carried by a finished run.
type WorkResultEnvelope struct {
	Outcome        string            `json:"outcome"`
	Provenance     string            `json:"provenance"`
	Revision       int               `json:"revision"`
	Summary        string            `json:"summary,omitempty"`
	Beads          []string          `json:"beads,omitempty"`
	Changes        []RunChange       `json:"changes,omitempty"`
	Artifacts      []RunArtifact     `json:"artifacts,omitempty"`
	OpenDecisions  []string          `json:"open_decisions,omitempty"`
	NothingChanged bool              `json:"nothing_changed,omitempty"`
	Next           []string          `json:"next,omitempty"`
	Error          string            `json:"error,omitempty"`
	Verified       []RunVerification `json:"verified,omitempty"`
}

// WorkUncertainty signals that history completeness or integrity is unproven.
type WorkUncertainty struct {
	Code                         string `json:"code"`
	AuthoritativeNegativeAllowed bool   `json:"authoritative_negative_allowed"`
	Reason                       string `json:"reason,omitempty"`
}

// WorkAsOf records the observation point and authority guarantees.
type WorkAsOf struct {
	Store         string           `json:"store"`
	Position      *string          `json:"position"`
	Quality       string           `json:"quality"`
	ObservedAt    time.Time        `json:"observed_at"`
	Authoritative bool             `json:"authoritative"`
	Uncertainty   *WorkUncertainty `json:"uncertainty"`
}

// WorkRunEnvelope is the unified qmp/1-extended observation of a single run.
type WorkRunEnvelope struct {
	V                   int                 `json:"v"`
	Kind                string              `json:"kind"`
	RunID               string              `json:"run_id"`
	RunKind             string              `json:"run_kind"`
	Verb                string              `json:"verb,omitempty"`
	LegacyRef           *WorkLegacyRef      `json:"legacy_ref,omitempty"`
	InstallationLineage string              `json:"installation_lineage"`
	AuthorityGrade      string              `json:"authority_grade"`
	State               string              `json:"state"`
	Terminal            bool                `json:"terminal"`
	Canceled            bool                `json:"canceled"`
	Bead                string              `json:"bead,omitempty"`
	Wait                *WorkWait           `json:"wait"`
	Obligations         []WorkObligation    `json:"obligations"`
	Authorization       WorkAuthorization   `json:"authorization"`
	Effects             []WorkEffectSlot    `json:"effects"`
	CloseProof          *WorkCloseProof     `json:"close_proof"`
	Result              *WorkResultEnvelope `json:"result"`
	Lineage             *WorkRunLineage     `json:"lineage"`
	AsOf                WorkAsOf            `json:"as_of"`
	CreatedAt           *time.Time          `json:"created_at"`
	UpdatedAt           *time.Time          `json:"updated_at"`
	FinishedAt          *time.Time          `json:"finished_at"`
	Redactions          []string            `json:"redactions"`
}

// WorkCorruptDiagnostic describes one corrupt or unreadable store record.
type WorkCorruptDiagnostic struct {
	Code     string `json:"code"`
	Store    string `json:"store"`
	RunID    string `json:"run_id,omitempty"`
	NativeID string `json:"native_id,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

// WorkRunListEnvelope is the unified qmp/1-extended list snapshot over both stores.
type WorkRunListEnvelope struct {
	V                   int                     `json:"v"`
	Kind                string                  `json:"kind"`
	InstallationLineage string                  `json:"installation_lineage"`
	AuthorityGrade      string                  `json:"authority_grade"`
	SnapshotQuality     string                  `json:"snapshot_quality"`
	Runs                []WorkRunEnvelope       `json:"runs"`
	Diagnostics         []WorkCorruptDiagnostic `json:"diagnostics,omitempty"`
	AsOf                WorkAsOf                `json:"as_of"`
	Redactions          []string                `json:"redactions"`
}

// WorkRunOptions configures pure read-only projection.
type WorkRunOptions struct {
	StateDir            string
	Now                 time.Time
	InstallationLineage string
	Projection          WorkProjectionMode
	BeadScope           string
	InboxURL            string
	Diagnostic          bool
}

// WorkRunListFilter narrows a ListRuns projection.
type WorkRunListFilter struct {
	Kind       string
	State      string
	ActiveOnly bool
	Bead       string
	Limit      int
}

// WorkCorruptRecordError is a typed error surfaced whenever a backing store
// spec, event log, hold file, or directory entry fails strict validation. It
// unwraps to a qmpUnavailable (*qmpError) so CLI, HTTP, and MCP adapters map
// it uniformly to 503 / exit 15 without leaking host filesystem paths.
type WorkCorruptRecordError struct {
	Code        string
	Store       string
	RunID       string
	NativeID    string
	File        string
	Line        int
	Reason      string
	Detail      string
	Diagnostics []WorkCorruptDiagnostic
	qmp         *qmpError
}

func (e *WorkCorruptRecordError) Error() string {
	if e.qmp != nil {
		return e.qmp.Error()
	}
	return fmt.Sprintf("%s (%s): %s", e.Code, e.Reason, e.Detail)
}

func (e *WorkCorruptRecordError) Unwrap() error {
	return e.qmp
}

// IsWorkCorruptRecord extracts a typed corrupt-record error from err.
func IsWorkCorruptRecord(err error) (*WorkCorruptRecordError, bool) {
	var ce *WorkCorruptRecordError
	if errors.As(err, &ce) && ce != nil {
		return ce, true
	}
	return nil, false
}

func newWorkCorruptError(store, runID, nativeID, file string, line int, reason, detail string) *WorkCorruptRecordError {
	details := map[string]any{
		"code":   WorkUncertaintyCorruptRecord,
		"reason": reason,
	}
	if store != "" {
		details["store"] = store
	}
	if file != "" {
		details["file"] = file
	}
	if line > 0 {
		details["line"] = line
	}
	msg := fmt.Sprintf("corrupt %s store record (%s)", store, reason)
	if store == "" {
		msg = fmt.Sprintf("corrupt store record (%s)", reason)
	}
	if detail != "" {
		msg += ": " + detail
	}
	return &WorkCorruptRecordError{
		Code:     WorkUncertaintyCorruptRecord,
		Store:    store,
		RunID:    runID,
		NativeID: nativeID,
		File:     file,
		Line:     line,
		Reason:   reason,
		Detail:   detail,
		Diagnostics: []WorkCorruptDiagnostic{{
			Code:     WorkUncertaintyCorruptRecord,
			Store:    store,
			RunID:    runID,
			NativeID: nativeID,
			File:     file,
			Line:     line,
			Reason:   reason,
			Detail:   detail,
		}},
		qmp: qmpErr(qmpUnavailable, details, "%s", msg),
	}
}

func newWorkCorruptListError(store string, diags []WorkCorruptDiagnostic, scoped bool) *WorkCorruptRecordError {
	if scoped {
		collapsed := collapseScopedDiagnostics(store)
		details := map[string]any{
			"code":  WorkUncertaintyCorruptRecord,
			"store": store,
		}
		return &WorkCorruptRecordError{
			Code:        WorkUncertaintyCorruptRecord,
			Store:       store,
			Reason:      "corrupt_records_detected",
			Detail:      "corrupt store records detected",
			Diagnostics: collapsed,
			qmp:         qmpErr(qmpUnavailable, details, "corrupt store records detected; refusing partial list"),
		}
	}
	first := diags[0]
	details := map[string]any{
		"code":          WorkUncertaintyCorruptRecord,
		"store":         store,
		"corrupt_count": len(diags),
		"reason":        first.Reason,
	}
	if first.File != "" {
		details["file"] = first.File
	}
	if first.Line > 0 {
		details["line"] = first.Line
	}
	return &WorkCorruptRecordError{
		Code:        WorkUncertaintyCorruptRecord,
		Store:       store,
		RunID:       first.RunID,
		NativeID:    first.NativeID,
		File:        first.File,
		Line:        first.Line,
		Reason:      first.Reason,
		Detail:      fmt.Sprintf("%d corrupt record(s) detected", len(diags)),
		Diagnostics: diags,
		qmp:         qmpErr(qmpUnavailable, details, "corrupt store records detected (%d); refusing partial list", len(diags)),
	}
}

// ValidWorkWaitKind reports whether kind is one of the orthogonal wait kinds.
func ValidWorkWaitKind(kind string) bool {
	switch kind {
	case WorkWaitInputRequired,
		WorkWaitApprovalRequired,
		WorkWaitHumanCommandRequired,
		WorkWaitHeld,
		WorkWaitDependency,
		WorkWaitUnknown:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Canonical run_id bijection & parsing

// CanonicalDelegationRunID maps an exact legacy delegation id (dlg-<12hex>)
// to its canonical run_id (run-g-<12hex>).
func CanonicalDelegationRunID(delegationID string) (string, error) {
	if !delegationIDRE.MatchString(delegationID) {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id", "reason": "invalid_delegation_id"},
			"invalid delegation id %q (want dlg-<12 lowercase hex>)", delegationID)
	}
	return "run-g-" + strings.TrimPrefix(delegationID, "dlg-"), nil
}

// CanonicalJobRunID maps an exact legacy 64-hex job id to its canonical run_id
// (run-v-<64hex>).
func CanonicalJobRunID(jobID string) (string, error) {
	if !jobIDRE.MatchString(jobID) {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id", "reason": "invalid_job_id"},
			"invalid job id %q (want 64 lowercase hex characters)", jobID)
	}
	return "run-v-" + jobID, nil
}

func isShortWorkPrefix(raw string) bool {
	return workShortBareHexRE.MatchString(raw) ||
		workShortDelegationIDRE.MatchString(raw) ||
		workShortRunGoalIDRE.MatchString(raw) ||
		workShortRunVerbIDRE.MatchString(raw) ||
		workShortRunAuthIDRE.MatchString(raw)
}

func parseCanonicalRef(raw string) (WorkRunRef, bool) {
	if !workRunCanonicalIDRE.MatchString(raw) {
		return WorkRunRef{}, false
	}
	switch {
	case strings.HasPrefix(raw, "run-g-"):
		native := "dlg-" + strings.TrimPrefix(raw, "run-g-")
		return WorkRunRef{
			CanonicalID: raw,
			Kind:        WorkRunKindGoal,
			Store:       WorkRunStoreDelegations,
			NativeID:    native,
			LegacyRef: &WorkLegacyRef{
				Store:     WorkRunStoreDelegations,
				ID:        native,
				AliasUsed: false,
			},
		}, true
	case strings.HasPrefix(raw, "run-v-"):
		native := strings.TrimPrefix(raw, "run-v-")
		return WorkRunRef{
			CanonicalID: raw,
			Kind:        WorkRunKindVerb,
			Store:       WorkRunStoreJobs,
			NativeID:    native,
			LegacyRef: &WorkLegacyRef{
				Store:     WorkRunStoreJobs,
				ID:        native,
				AliasUsed: false,
			},
		}, true
	case strings.HasPrefix(raw, "run-a-"):
		return WorkRunRef{
			CanonicalID: raw,
			Store:       WorkRunStoreAuthoritative,
			NativeID:    raw,
		}, true
	default:
		return WorkRunRef{}, false
	}
}

// ParseCanonicalRunID validates a canonical run_id ONLY (HTTP /v1 and MCP
// ingress). Bare legacy ids and short hex prefixes are rejected with
// invalid_request before any storage lookup.
func ParseCanonicalRunID(raw string) (WorkRunRef, error) {
	if ref, ok := parseCanonicalRef(raw); ok {
		return ref, nil
	}
	if delegationIDRE.MatchString(raw) || jobIDRE.MatchString(raw) {
		return WorkRunRef{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id", "reason": "canonical_run_id_required"},
			"canonical run_id required (run-g-<12hex>, run-v-<64hex>, or run-a-<32hex>); bare legacy ids are not accepted on this interface")
	}
	if isShortWorkPrefix(raw) {
		return WorkRunRef{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id", "reason": "prefix_disallowed"},
			"short hex prefixes are not accepted for run_id; pass the full canonical run_id")
	}
	return WorkRunRef{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id", "reason": "invalid_format"},
		"invalid run_id syntax (want run-g-<12hex>, run-v-<64hex>, or run-a-<32hex>)")
}

// ParseLocalRunID validates either a canonical run_id or an exact bare legacy
// id (dlg-<12hex> or <64hex>) for local CLI lookup. Short hex prefixes are
// strictly rejected with invalid_request (prefix_disallowed) before storage I/O.
func ParseLocalRunID(raw string) (WorkRunRef, error) {
	if ref, ok := parseCanonicalRef(raw); ok {
		return ref, nil
	}
	if delegationIDRE.MatchString(raw) {
		canon := "run-g-" + strings.TrimPrefix(raw, "dlg-")
		return WorkRunRef{
			CanonicalID: canon,
			Kind:        WorkRunKindGoal,
			Store:       WorkRunStoreDelegations,
			NativeID:    raw,
			LegacyRef: &WorkLegacyRef{
				Store:     WorkRunStoreDelegations,
				ID:        raw,
				AliasUsed: true,
			},
		}, nil
	}
	if jobIDRE.MatchString(raw) {
		canon := "run-v-" + raw
		return WorkRunRef{
			CanonicalID: canon,
			Kind:        WorkRunKindVerb,
			Store:       WorkRunStoreJobs,
			NativeID:    raw,
			LegacyRef: &WorkLegacyRef{
				Store:     WorkRunStoreJobs,
				ID:        raw,
				AliasUsed: true,
			},
		}, nil
	}
	if isShortWorkPrefix(raw) {
		return WorkRunRef{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id", "reason": "prefix_disallowed"},
			"short hex prefixes are not accepted; pass a canonical run_id or full exact legacy id")
	}
	return WorkRunRef{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id", "reason": "invalid_format"},
		"invalid run id syntax (want canonical run_id, exact dlg-<12hex>, or exact 64-hex job id)")
}

// ---------------------------------------------------------------------------
// Installation-local lineage (purely read-only, zero file writes)

// WorkInstallationLineage derives an opaque installation-local lineage token
// for dir (or stateDir() when empty) without creating or modifying any file
// and without exposing host paths. Under the Postgres backend for the active
// state directory, the token is derived from the verified Postgres store
// installation identity so it remains stable before and after stateDir is
// materialized on disk.
func WorkInstallationLineage(dir string) (string, error) {
	if dir == "" {
		dir = stateDir()
	}
	if rt, pg, err := openWorkRuntimePG(dir); err != nil {
		return "", qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres run store unavailable")
	} else if pg {
		return pgWorkInstallationLineage(rt)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", newWorkCorruptError("", "", "", "", 0, "invalid_state_dir", "could not resolve state directory")
	}
	absDir = filepath.Clean(absDir)

	fi, err := os.Stat(absDir)
	if errors.Is(err, fs.ErrNotExist) {
		sum := sha256Hex([]byte("qm-installation-lineage-v1\x00missing\x00" + absDir))
		return "inst-local-" + sum[:16], nil
	}
	if err != nil {
		return "", newWorkCorruptError("", "", "", "", 0, "unreadable_state_dir", "state directory could not be inspected")
	}
	if !fi.IsDir() {
		return "", newWorkCorruptError("", "", "", "", 0, "state_dir_not_directory", "state path is not a directory")
	}
	resolved := absDir
	if r, rerr := filepath.EvalSymlinks(absDir); rerr == nil {
		resolved = filepath.Clean(r)
	}
	var devIno string
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		devIno = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	sum := sha256Hex([]byte("qm-installation-lineage-v1\x00dir\x00" + resolved + "\x00" + devIno))
	return "inst-local-" + sum[:16], nil
}

// ---------------------------------------------------------------------------
// Primary read-only lookup & list entrypoints

// GetRunCanonical looks up a single run strictly by canonical run_id.
func GetRunCanonical(runID string, opts WorkRunOptions) (WorkRunEnvelope, error) {
	if err := validateWorkRunOptions(&opts); err != nil {
		return WorkRunEnvelope{}, err
	}
	ref, err := ParseCanonicalRunID(runID)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	return getRunByRef(ref, opts)
}

// GetRunLocal looks up a single run by canonical run_id or exact bare legacy id
// (dlg-<12hex> or <64hex>), rejecting short hex prefixes with invalid_request.
func GetRunLocal(ref string, opts WorkRunOptions) (WorkRunEnvelope, error) {
	if err := validateWorkRunOptions(&opts); err != nil {
		return WorkRunEnvelope{}, err
	}
	parsed, err := ParseLocalRunID(ref)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	return getRunByRef(parsed, opts)
}

// WorkRunWaitEnvelope is the observation returned by `quartermaster work wait --json`.
// It embeds WorkRunEnvelope so top-level observation fields stay identical to
// `work get`, adding only timed_out.
type WorkRunWaitEnvelope struct {
	WorkRunEnvelope
	TimedOut bool `json:"timed_out"`
}

// WorkRunWaitExitCode maps a terminal WorkRunEnvelope to its CLI wait exit
// status, preserving 0 (done), 3 (blocked), 4 (needs_tj), and 5 (canceled).
func WorkRunWaitExitCode(env WorkRunEnvelope) int {
	switch {
	case env.Canceled:
		return delegationExitCanceled
	case env.State == DelegationDone:
		return 0
	case env.State == DelegationNeedsTJ:
		return delegationExitNeedsTJ
	default:
		return delegationExitBlocked
	}
}

// WaitRunLocal polls a single run read-only by canonical run_id or exact bare
// legacy id until it reaches a terminal state, ctx ends, or an error or
// corrupt record surfaces. On context.DeadlineExceeded it performs one final
// read and returns (latest, true, nil) if still non-terminal; it never mutates
// or cancels the run.
func WaitRunLocal(ctx context.Context, ref string, opts WorkRunOptions, pollInterval time.Duration) (WorkRunEnvelope, bool, error) {
	checkOpts := opts
	if err := validateWorkRunOptions(&checkOpts); err != nil {
		return WorkRunEnvelope{}, false, err
	}
	parsed, err := ParseLocalRunID(ref)
	if err != nil {
		return WorkRunEnvelope{}, false, err
	}
	return waitRunByRef(ctx, parsed, opts, pollInterval, nil)
}

func readWorkRunOnce(ref WorkRunRef, opts WorkRunOptions, recheck func() error) (WorkRunEnvelope, error) {
	if recheck != nil {
		if err := recheck(); err != nil {
			return WorkRunEnvelope{}, err
		}
	}
	iterOpts := opts
	if err := validateWorkRunOptions(&iterOpts); err != nil {
		return WorkRunEnvelope{}, err
	}
	env, err := getRunByRef(ref, iterOpts)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if recheck != nil {
		if err := recheck(); err != nil {
			return WorkRunEnvelope{}, err
		}
	}
	return env, nil
}

func waitRunByRef(ctx context.Context, ref WorkRunRef, opts WorkRunOptions, pollInterval time.Duration, recheck func() error) (WorkRunEnvelope, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	checkOpts := opts
	if err := validateWorkRunOptions(&checkOpts); err != nil {
		return WorkRunEnvelope{}, false, err
	}
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		if recheck != nil {
			if rerr := recheck(); rerr != nil {
				return WorkRunEnvelope{}, false, rerr
			}
		}
		return WorkRunEnvelope{}, false, err
	}

	env, err := readWorkRunOnce(ref, opts, recheck)
	if err != nil {
		return WorkRunEnvelope{}, false, err
	}
	if env.Terminal {
		return env, false, nil
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return env, true, nil
		}
		return WorkRunEnvelope{}, false, err
	}

	if pollInterval <= 0 {
		pollInterval = delegationDefaultPoll
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				latest, lerr := readWorkRunOnce(ref, opts, recheck)
				if lerr != nil {
					return WorkRunEnvelope{}, false, lerr
				}
				return latest, !latest.Terminal, nil
			}
			return WorkRunEnvelope{}, false, ctx.Err()
		case <-ticker.C:
			latest, lerr := readWorkRunOnce(ref, opts, recheck)
			if lerr != nil {
				return WorkRunEnvelope{}, false, lerr
			}
			env = latest
			if env.Terminal {
				return env, false, nil
			}
		}
	}
}

// ListRuns projects runs across both durable stores (or one store when filtered
// by kind) without taking locks or writing any files. It always sets
// snapshot_quality to "local_best_effort" and surfaces corrupt records strictly
// (failing closed by default, or returning flagged diagnostics when
// opts.Diagnostic is set).
func ListRuns(filter WorkRunListFilter, opts WorkRunOptions) (WorkRunListEnvelope, error) {
	if err := validateWorkRunOptions(&opts); err != nil {
		return WorkRunListEnvelope{}, err
	}
	if err := validateWorkRunListFilter(filter); err != nil {
		return WorkRunListEnvelope{}, err
	}

	dir, lineage, err := resolveWorkState(opts)
	if err != nil {
		return WorkRunListEnvelope{}, err
	}
	now := opts.Now.UTC()

	storeName := WorkRunStoreMulti
	scanDelegations := true
	scanJobs := true
	switch filter.Kind {
	case WorkRunKindGoal:
		storeName = WorkRunStoreDelegations
		scanJobs = false
	case WorkRunKindVerb:
		storeName = WorkRunStoreJobs
		scanDelegations = false
	}

	runs := []WorkRunEnvelope{}
	var diags []WorkCorruptDiagnostic

	if scanDelegations {
		dRuns, dDiags := listDelegationRunsStrict(dir, lineage, opts, now)
		runs = append(runs, dRuns...)
		diags = append(diags, dDiags...)
	}
	if scanJobs {
		jRuns, jDiags := listJobRunsStrict(dir, lineage, opts, now)
		runs = append(runs, jRuns...)
		diags = append(diags, jDiags...)
	}

	if len(diags) > 0 {
		sortWorkDiagnostics(diags)
		if !opts.Diagnostic {
			return WorkRunListEnvelope{}, newWorkCorruptListError(storeName, diags, opts.BeadScope != "")
		}
		if opts.BeadScope != "" {
			diags = collapseScopedDiagnostics(storeName)
		}
	}

	// Filter before sorting and limiting so out-of-scope or non-matching entries
	// never affect counts or ordering.
	filtered := runs[:0]
	for _, r := range runs {
		if opts.BeadScope != "" && r.Bead != opts.BeadScope {
			continue
		}
		if filter.Bead != "" && r.Bead != filter.Bead {
			continue
		}
		if filter.State != "" && r.State != filter.State {
			continue
		}
		if filter.ActiveOnly && r.Terminal {
			continue
		}
		filtered = append(filtered, r)
	}
	runs = filtered

	sort.Slice(runs, func(i, j int) bool {
		ci := timeValue(runs[i].CreatedAt)
		cj := timeValue(runs[j].CreatedAt)
		if !ci.Equal(cj) {
			return ci.After(cj)
		}
		return runs[i].RunID > runs[j].RunID
	})
	if filter.Limit > 0 && len(runs) > filter.Limit {
		runs = runs[:filter.Limit]
	}

	redactions := collectListRedactions(runs, opts.Projection)
	asOf := WorkAsOf{
		Store:         storeName,
		Position:      nil,
		Quality:       WorkSnapshotBestEffort,
		ObservedAt:    now,
		Authoritative: false,
		Uncertainty:   nil,
	}
	if len(diags) > 0 {
		asOf.Quality = WorkQualityCorrupt
		asOf.Uncertainty = &WorkUncertainty{
			Code:                         WorkUncertaintyCorruptRecord,
			AuthoritativeNegativeAllowed: false,
			Reason:                       "corrupt_records_detected",
		}
	}

	return WorkRunListEnvelope{
		V:                   qmpVersion,
		Kind:                WorkEnvelopeKindRunList,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		SnapshotQuality:     WorkSnapshotBestEffort,
		Runs:                runs,
		Diagnostics:         diags,
		AsOf:                asOf,
		Redactions:          redactions,
	}, nil
}

func getRunByRef(ref WorkRunRef, opts WorkRunOptions) (WorkRunEnvelope, error) {
	if ref.Store == WorkRunStoreAuthoritative {
		// Reserved run-a-* namespace is syntactically valid; no v2 store exists
		// on local_store baseline, so return uniform not_found with zero I/O.
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	dir, lineage, err := resolveWorkState(opts)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	now := opts.Now.UTC()

	var env WorkRunEnvelope
	switch ref.Store {
	case WorkRunStoreDelegations:
		env, err = readDelegationRunStrict(dir, ref, lineage, opts, now)
	case WorkRunStoreJobs:
		env, err = readJobRunStrict(dir, ref, lineage, opts, now)
	default:
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}
	if err != nil {
		if ce, ok := IsWorkCorruptRecord(err); ok && opts.Diagnostic {
			return diagnosticCorruptEnvelope(ref, lineage, opts, now, ce), nil
		}
		return WorkRunEnvelope{}, err
	}
	if opts.BeadScope != "" && env.Bead != opts.BeadScope {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}
	return env, nil
}

func validateWorkRunOptions(opts *WorkRunOptions) error {
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	} else {
		opts.Now = opts.Now.UTC()
	}
	if opts.Projection == "" {
		opts.Projection = WorkProjectionLocal
	}
	switch opts.Projection {
	case WorkProjectionLocal, WorkProjectionMinimal, WorkProjectionAgent:
	default:
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "projection"},
			"unknown projection mode %q (want local, minimal, or agent)", opts.Projection)
	}
	if opts.BeadScope != "" && !beadName.MatchString(opts.BeadScope) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "bead_scope"},
			"invalid bead scope %q", opts.BeadScope)
	}
	if opts.InboxURL != "" {
		if err := validateWorkInboxURL(opts.InboxURL); err != nil {
			return err
		}
	}
	return nil
}

func validateWorkRunListFilter(f WorkRunListFilter) error {
	if f.Kind != "" && f.Kind != WorkRunKindGoal && f.Kind != WorkRunKindVerb {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "kind", "allowed": []string{WorkRunKindGoal, WorkRunKindVerb}},
			"invalid run kind filter %q (want goal or verb)", f.Kind)
	}
	if f.State != "" && !validDelegationState(f.State) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "state"},
			"invalid run state filter %q", f.State)
	}
	if f.Bead != "" && !beadName.MatchString(f.Bead) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"},
			"invalid bead filter %q", f.Bead)
	}
	if f.Limit < 0 {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "limit"},
			"limit must be non-negative")
	}
	return nil
}

func validateWorkInboxURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "inbox_url"},
			"inbox_url must be a non-secret http or https URL without credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "inbox_url"},
			"inbox_url must not carry query or fragment parameters")
	}
	if urlHasTapToken(raw, u) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "inbox_url"},
			"inbox_url must never be a /tap/ bearer link")
	}
	return nil
}

func resolveWorkState(opts WorkRunOptions) (dir, lineage string, err error) {
	dir = opts.StateDir
	if dir == "" {
		dir = stateDir()
	}
	derived, err := WorkInstallationLineage(dir)
	if err != nil {
		return "", "", err
	}
	if opts.InstallationLineage != "" {
		lineage = opts.InstallationLineage
	} else {
		lineage = derived
	}
	return dir, lineage, nil
}

// ---------------------------------------------------------------------------
// Strict read-only filesystem primitives (zero writes, zero symlink follow,
// zero FIFO blocking)

func checkStrictStoreDir(path, store string) (exists bool, err error) {
	fi, lerr := os.Lstat(path)
	if errors.Is(lerr, fs.ErrNotExist) {
		return false, nil
	}
	if lerr != nil {
		return false, newWorkCorruptError(store, "", "", store, 0, "unreadable_store_dir", "store directory could not be inspected")
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false, newWorkCorruptError(store, "", "", store, 0, "store_not_directory", "store path is not a regular directory")
	}
	return true, nil
}

func checkStrictRunDir(path, store, runID, nativeID string) (exists bool, err error) {
	fi, lerr := os.Lstat(path)
	if errors.Is(lerr, fs.ErrNotExist) {
		return false, nil
	}
	if lerr != nil {
		return false, newWorkCorruptError(store, runID, nativeID, nativeID, 0, "unreadable_dir", "run directory could not be inspected")
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false, newWorkCorruptError(store, runID, nativeID, nativeID, 0, "non_directory_entry", "run entry is a symlink or non-directory")
	}
	return true, nil
}

func readRegularFileStrict(path string, maxBytes int64, store, runID, nativeID, relFile string) (data []byte, exists bool, err error) {
	fi, lerr := os.Lstat(path)
	if errors.Is(lerr, fs.ErrNotExist) {
		return nil, false, nil
	}
	if lerr != nil {
		return nil, false, newWorkCorruptError(store, runID, nativeID, relFile, 0, "unreadable_file", "file could not be inspected")
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, true, newWorkCorruptError(store, runID, nativeID, relFile, 0, "non_regular_file", "expected regular file, found symlink or special file")
	}
	f, oerr := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if oerr != nil {
		if errors.Is(oerr, fs.ErrNotExist) {
			return nil, false, nil
		}
		if errors.Is(oerr, syscall.ELOOP) {
			return nil, true, newWorkCorruptError(store, runID, nativeID, relFile, 0, "non_regular_file", "symlink refused")
		}
		return nil, true, newWorkCorruptError(store, runID, nativeID, relFile, 0, "unreadable_file", "file could not be opened read-only")
	}
	defer f.Close()

	sfi, serr := f.Stat()
	if serr != nil {
		return nil, true, newWorkCorruptError(store, runID, nativeID, relFile, 0, "unreadable_file", "opened file stat failed")
	}
	if !sfi.Mode().IsRegular() {
		return nil, true, newWorkCorruptError(store, runID, nativeID, relFile, 0, "non_regular_file", "opened entry is not a regular file")
	}

	b, rerr := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if rerr != nil {
		return nil, true, newWorkCorruptError(store, runID, nativeID, relFile, 0, "unreadable_file", "file read failed")
	}
	if int64(len(b)) > maxBytes {
		return nil, true, newWorkCorruptError(store, runID, nativeID, relFile, 0, "file_too_large", "file exceeds maximum allowed size")
	}
	return b, true, nil
}

func validateStrictJSONObjectBytes(raw []byte, store, runID, nativeID, relFile string, line int, syntaxReason string) ([]byte, error) {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, newWorkCorruptError(store, runID, nativeID, relFile, line, "invalid_utf8", "record contains invalid UTF-8 or NUL bytes")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, newWorkCorruptError(store, runID, nativeID, relFile, line, syntaxReason, "record is not a valid JSON object")
	}
	return trimmed, nil
}

func openWorkRuntimePG(stateRoot string) (*pgRuntime, bool, error) {
	if !sameWorkStateDir(stateRoot, stateDir()) {
		return nil, false, nil
	}
	return openRuntimePG(context.Background())
}

func sameWorkStateDir(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	absA, errA := filepath.Abs(ca)
	absB, errB := filepath.Abs(cb)
	return errA == nil && errB == nil && filepath.Clean(absA) == filepath.Clean(absB)
}

func pgWorkInstallationLineage(rt *pgRuntime) (string, error) {
	if rt == nil {
		return "", qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres installation identity unavailable")
	}
	installID := strings.TrimSpace(rt.meta.InstallationID)
	if installID == "" && rt.appDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		id, err := rt.appDB.Identity(ctx)
		if err != nil {
			return "", qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres installation identity unavailable")
		}
		installID = strings.TrimSpace(id.InstallationID)
	}
	if installID == "" {
		return "", qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres installation identity unavailable")
	}
	sum := sha256Hex([]byte("qm-installation-lineage-v1\x00pg\x00" + installID))
	return "inst-local-" + sum[:16], nil
}

func marshalJSONLines[T any](items []T) ([]byte, error) {
	var buf bytes.Buffer
	for _, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			return nil, err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// ---------------------------------------------------------------------------
// Strict delegation store projection (run-g-*)

func listDelegationRunsStrict(stateRoot, lineage string, opts WorkRunOptions, now time.Time) ([]WorkRunEnvelope, []WorkCorruptDiagnostic) {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		ce := newWorkCorruptError(WorkRunStoreDelegations, "", "", "delegations", 0, "unreadable_store_dir", "could not open postgres delegations store")
		return nil, ce.Diagnostics
	} else if pg {
		ids, lerr := rt.listDelegationIDs(context.Background())
		if lerr != nil {
			ce := newWorkCorruptError(WorkRunStoreDelegations, "", "", "delegations", 0, "unreadable_store_dir", "could not list delegations from postgres")
			return nil, ce.Diagnostics
		}
		var runs []WorkRunEnvelope
		var diags []WorkCorruptDiagnostic
		for _, name := range ids {
			if !delegationIDRE.MatchString(name) {
				continue
			}
			canon := "run-g-" + strings.TrimPrefix(name, "dlg-")
			ref := WorkRunRef{
				CanonicalID: canon,
				Kind:        WorkRunKindGoal,
				Store:       WorkRunStoreDelegations,
				NativeID:    name,
				LegacyRef: &WorkLegacyRef{
					Store:     WorkRunStoreDelegations,
					ID:        name,
					AliasUsed: false,
				},
			}
			env, rerr := readDelegationRunStrict(stateRoot, ref, lineage, opts, now)
			if rerr != nil {
				if ce, ok := IsWorkCorruptRecord(rerr); ok {
					diags = append(diags, ce.Diagnostics...)
					continue
				}
				if qe, ok := asQMPError(rerr); ok && qe.Code == qmpNotFound {
					continue
				}
				ce := newWorkCorruptError(WorkRunStoreDelegations, canon, name, name, 0, "unreadable_record", "delegation could not be read")
				diags = append(diags, ce.Diagnostics...)
				continue
			}
			runs = append(runs, env)
		}
		return runs, diags
	}
	dRoot := filepath.Join(stateRoot, "delegations")
	exists, err := checkStrictStoreDir(dRoot, WorkRunStoreDelegations)
	if err != nil {
		if ce, ok := IsWorkCorruptRecord(err); ok {
			return nil, ce.Diagnostics
		}
		return nil, nil
	}
	if !exists {
		return nil, nil
	}
	entries, err := os.ReadDir(dRoot)
	if err != nil {
		ce := newWorkCorruptError(WorkRunStoreDelegations, "", "", "delegations", 0, "unreadable_store_dir", "could not list delegations directory")
		return nil, ce.Diagnostics
	}

	var runs []WorkRunEnvelope
	var diags []WorkCorruptDiagnostic
	for _, entry := range entries {
		name := entry.Name()
		if !delegationIDRE.MatchString(name) {
			continue
		}
		canon := "run-g-" + strings.TrimPrefix(name, "dlg-")
		ref := WorkRunRef{
			CanonicalID: canon,
			Kind:        WorkRunKindGoal,
			Store:       WorkRunStoreDelegations,
			NativeID:    name,
			LegacyRef: &WorkLegacyRef{
				Store:     WorkRunStoreDelegations,
				ID:        name,
				AliasUsed: false,
			},
		}
		env, rerr := readDelegationRunStrict(stateRoot, ref, lineage, opts, now)
		if rerr != nil {
			if ce, ok := IsWorkCorruptRecord(rerr); ok {
				diags = append(diags, ce.Diagnostics...)
				continue
			}
			// A valid spec whose bead lies outside BeadScope is filtered before
			// reading events (readDelegationRunStrict returns qmpNotFound).
			if qe, ok := asQMPError(rerr); ok && qe.Code == qmpNotFound {
				continue
			}
			ce := newWorkCorruptError(WorkRunStoreDelegations, canon, name, name, 0, "unreadable_record", "delegation could not be read")
			diags = append(diags, ce.Diagnostics...)
			continue
		}
		runs = append(runs, env)
	}
	return runs, diags
}

func readDelegationRunStrict(stateRoot string, ref WorkRunRef, lineage string, opts WorkRunOptions, now time.Time) (WorkRunEnvelope, error) {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return WorkRunEnvelope{}, qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres delegations store unavailable")
	} else if pg {
		spec, events, found, gerr := rt.readDelegationSpecAndEvents(context.Background(), ref.NativeID)
		if gerr != nil {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, ref.NativeID, 0, "unreadable_record", "delegation could not be read from postgres")
		}
		if !found {
			return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
		}
		if spec.Version != delegationSchemaVersion {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "unsupported_spec_version", fmt.Sprintf("unsupported spec version %d", spec.Version))
		}
		if spec.ID != ref.NativeID {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "spec_id_mismatch", "spec.json id does not match directory")
		}
		if strings.TrimSpace(spec.Goal) == "" {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_goal", "spec.json goal is empty")
		}
		if spec.Bead != "" && !beadName.MatchString(spec.Bead) {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_bead", "spec.json bead id is invalid")
		}
		if spec.Key != "" && (!delegationKeyRE.MatchString(spec.Key) || strings.Contains(spec.Key, "..")) {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_key", "spec.json idempotency key is invalid")
		}
		if spec.CreatedAt.IsZero() {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "missing_created_at", "spec.json created_at is zero")
		}
		if opts.BeadScope != "" && spec.Bead != opts.BeadScope {
			return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
		}
		if len(events) == 0 {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "events.jsonl", 0, "missing_events", "events.jsonl is missing; refusing queued fallback")
		}
		eventsBytes, merr := marshalJSONLines(events)
		if merr != nil {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "events.jsonl", 0, "corrupt_event_line", "malformed delegation event JSON")
		}
		folded, ferr := foldDelegationEventsStrict(spec, eventsBytes, ref.CanonicalID)
		if ferr != nil {
			return WorkRunEnvelope{}, ferr
		}
		var holds []string
		if spec.Bead != "" {
			hold, hasHold, herr := readHoldStrict(stateRoot, spec.Bead, ref.CanonicalID, ref.NativeID)
			if herr != nil {
				return WorkRunEnvelope{}, herr
			}
			if hasHold && hold.Bead == spec.Bead {
				holds = []string{"hold:" + spec.Bead}
			}
		}
		if holds == nil {
			holds = []string{}
		}
		return projectDelegationEnvelope(spec, folded, ref, lineage, holds, opts, now), nil
	}
	dRoot := filepath.Join(stateRoot, "delegations")
	storeExists, err := checkStrictStoreDir(dRoot, WorkRunStoreDelegations)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !storeExists {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	runDir := filepath.Join(dRoot, ref.NativeID)
	dirExists, err := checkStrictRunDir(runDir, WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !dirExists {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	specBytes, specExists, err := readRegularFileStrict(
		filepath.Join(runDir, "spec.json"),
		workRunMaxSpecBytes,
		WorkRunStoreDelegations,
		ref.CanonicalID,
		ref.NativeID,
		"spec.json",
	)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !specExists {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "missing_spec", "delegation directory has no spec.json")
	}

	trimmedSpec, err := validateStrictJSONObjectBytes(specBytes, WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_json")
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	var spec DelegationSpec
	if err := json.Unmarshal(trimmedSpec, &spec); err != nil {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_json", "spec.json failed JSON decode")
	}
	if spec.Version != delegationSchemaVersion {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "unsupported_spec_version", fmt.Sprintf("unsupported spec version %d", spec.Version))
	}
	if spec.ID != ref.NativeID {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "spec_id_mismatch", "spec.json id does not match directory")
	}
	if strings.TrimSpace(spec.Goal) == "" {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_goal", "spec.json goal is empty")
	}
	if spec.Bead != "" && !beadName.MatchString(spec.Bead) {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_bead", "spec.json bead id is invalid")
	}
	if spec.Key != "" && (!delegationKeyRE.MatchString(spec.Key) || strings.Contains(spec.Key, "..")) {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "invalid_spec_key", "spec.json idempotency key is invalid")
	}
	if spec.CreatedAt.IsZero() {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json", 0, "missing_created_at", "spec.json created_at is zero")
	}

	// Enforce BeadScope before reading foreign events/holds so out-of-scope runs
	// never leak corruption or existence.
	if opts.BeadScope != "" && spec.Bead != opts.BeadScope {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	eventsBytes, eventsExists, err := readRegularFileStrict(
		filepath.Join(runDir, "events.jsonl"),
		workRunMaxEventsBytes,
		WorkRunStoreDelegations,
		ref.CanonicalID,
		ref.NativeID,
		"events.jsonl",
	)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !eventsExists {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "events.jsonl", 0, "missing_events", "events.jsonl is missing; refusing queued fallback")
	}

	folded, err := foldDelegationEventsStrict(spec, eventsBytes, ref.CanonicalID)
	if err != nil {
		return WorkRunEnvelope{}, err
	}

	var holds []string
	if spec.Bead != "" {
		hold, hasHold, herr := readHoldStrict(stateRoot, spec.Bead, ref.CanonicalID, ref.NativeID)
		if herr != nil {
			return WorkRunEnvelope{}, herr
		}
		if hasHold && hold.Bead == spec.Bead {
			holds = []string{"hold:" + spec.Bead}
		}
	}
	if holds == nil {
		holds = []string{}
	}

	return projectDelegationEnvelope(spec, folded, ref, lineage, holds, opts, now), nil
}

type foldedDelegationStrict struct {
	state      string
	terminal   bool
	canceled   bool
	summary    string
	beads      []string
	errText    string
	result     *RunResult
	revision   int
	updatedAt  time.Time
	finishedAt *time.Time
}

func foldDelegationEventsStrict(spec DelegationSpec, raw []byte, runID string) (foldedDelegationStrict, error) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), workRunMaxEventLineBytes)

	var out foldedDelegationStrict
	out.updatedAt = spec.CreatedAt.UTC()
	seenState := false
	lineNo := 0

	for sc.Scan() {
		lineNo++
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		trimmed, err := validateStrictJSONObjectBytes(line, WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "corrupt_event_line")
		if err != nil {
			return foldedDelegationStrict{}, err
		}
		var e DelegationEvent
		if err := json.Unmarshal(trimmed, &e); err != nil {
			return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "corrupt_event_line", "malformed delegation event JSON")
		}
		if e.At.IsZero() {
			return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "missing_event_timestamp", "event timestamp is missing")
		}

		if e.State != "" {
			if !validDelegationState(e.State) {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "unknown_event_state", fmt.Sprintf("unrecognized delegation state %q", e.State))
			}
			if e.Notified || e.Amended {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "ambiguous_event_record", "state event also sets notified or amended marker")
			}
			if out.terminal {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition_after_terminal", "state transition recorded after terminal state")
			}
			if !seenState && e.State != DelegationQueued {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", fmt.Sprintf("first delegation event must be queued, got %q", e.State))
			}
			if seenState && e.State == DelegationQueued {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", "duplicate queued transition")
			}
			if e.Canceled && e.State != DelegationBlocked {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "invalid_cancel_state", "canceled flag requires blocked state")
			}
			if e.Result != nil && (!delegationTerminal(e.State) || e.Canceled || e.Result.Outcome != e.State) {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "invalid_event_result", "result payload inconsistent with delegation state")
			}

			seenState = true
			out.state = e.State
			out.updatedAt = e.At.UTC()
			if e.Summary != "" {
				out.summary = e.Summary
			}
			if len(e.Beads) > 0 {
				out.beads = slices.Clone(e.Beads)
			}
			out.errText = e.Error
			if delegationTerminal(e.State) {
				out.terminal = true
				out.canceled = e.Canceled && e.State == DelegationBlocked
				at := e.At.UTC()
				out.finishedAt = &at
				out.revision = 1
				if e.Result != nil {
					out.result = cloneRunResult(e.Result)
				}
			}
			continue
		}

		// Marker record (no state): must be exclusively notified or amended.
		if e.Canceled || (e.Notified == e.Amended) {
			return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "invalid_event_marker", "event has neither valid state nor exclusive marker")
		}
		if e.Notified {
			if !out.terminal {
				return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "notified_before_terminal", "notified marker recorded before terminal state")
			}
			continue
		}
		// Amended marker.
		if !out.terminal || out.canceled || e.Result == nil || e.Result.Outcome != out.state {
			return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo, "invalid_amend_event", "amend event invalid for current delegation state")
		}
		r := cloneRunResult(e.Result)
		out.result = r
		out.summary = r.Summary
		out.beads = slices.Clone(r.Beads)
		out.errText = r.Error
		out.revision++
		out.updatedAt = e.At.UTC()
	}

	if err := sc.Err(); err != nil {
		reason := "corrupt_event_line"
		if errors.Is(err, bufio.ErrTooLong) {
			reason = "event_line_too_long"
		}
		return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", lineNo+1, reason, "events.jsonl scan failed")
	}
	if !seenState {
		return foldedDelegationStrict{}, newWorkCorruptError(WorkRunStoreDelegations, runID, spec.ID, "events.jsonl", 0, "missing_events", "events.jsonl contains no valid state events; refusing queued fallback")
	}
	return out, nil
}

func projectDelegationEnvelope(
	spec DelegationSpec,
	f foldedDelegationStrict,
	ref WorkRunRef,
	lineage string,
	holds []string,
	opts WorkRunOptions,
	now time.Time,
) WorkRunEnvelope {
	redactions := newRedactionTracker(opts.Projection)

	var wait *WorkWait
	authStatus := WorkAuthNotRequired
	authMode := WorkAuthModeNone
	if f.state == DelegationParked {
		// Delegation events store only untrusted prose summaries, never a typed
		// wait kind or obligation. Never scrape prose to infer wait kind.
		wait = &WorkWait{Kind: WorkWaitUnknown}
		authStatus = WorkAuthUnknown
		authMode = WorkAuthModeUnknown
	} else if f.canceled {
		authStatus = WorkAuthWithdrawn
	}

	var result *WorkResultEnvelope
	if f.terminal {
		prov := WorkProvenanceReplierAsserted
		if f.canceled {
			prov = WorkProvenanceLegacyOwner
		}
		res := &WorkResultEnvelope{
			Outcome:    f.state,
			Provenance: prov,
			Revision:   f.revision,
		}
		if f.result != nil {
			res.Beads = slices.Clone(f.result.Beads)
			res.OpenDecisions = redactions.scrubTextSlice(f.result.OpenDecisions)
			res.NothingChanged = f.result.NothingChanged
			res.Verified = redactions.scrubVerified(f.result.Verified)
			res.Summary = redactions.scrubText(f.result.Summary)
			res.Error = redactions.scrubText(f.result.Error)
			res.Next = redactions.scrubTextSlice(f.result.Next)
			res.Changes = redactions.scrubChanges(f.result.Changes)
			res.Artifacts = redactions.scrubArtifacts(f.result.Artifacts)
		} else {
			res.Beads = slices.Clone(f.beads)
			res.Summary = redactions.scrubText(f.summary)
			res.Error = redactions.scrubText(f.errText)
		}
		applyResultProjection(res, opts.Projection, redactions)
		result = res
	}

	createdAt := spec.CreatedAt.UTC()
	updatedAt := f.updatedAt.UTC()

	var legacyCopy *WorkLegacyRef
	if ref.LegacyRef != nil {
		c := *ref.LegacyRef
		legacyCopy = &c
	}

	return WorkRunEnvelope{
		V:                   qmpVersion,
		Kind:                WorkEnvelopeKindRun,
		RunID:               ref.CanonicalID,
		RunKind:             WorkRunKindGoal,
		LegacyRef:           legacyCopy,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		State:               f.state,
		Terminal:            f.terminal,
		Canceled:            f.canceled,
		Bead:                spec.Bead,
		Wait:                wait,
		Obligations:         []WorkObligation{},
		Authorization: WorkAuthorization{
			Status:     authStatus,
			Mode:       authMode,
			DecisionID: nil,
			ReceiptID:  nil,
			Chooser:    nil,
			Executor: &WorkActorSummary{
				Kind: qmpKindCoordinator,
				Attestation: WorkActorAttestView{
					Level: qmpAttestAgent,
					Via:   WorkViaLocalStore,
				},
			},
			Evaluator:       nil,
			EvaluationState: WorkEvalNotApplicable,
			UseUntil:        nil,
			Holds:           holds,
		},
		Effects:    []WorkEffectSlot{},
		CloseProof: nil,
		Result:     result,
		Lineage:    nil,
		AsOf: WorkAsOf{
			Store:         WorkRunStoreDelegations,
			Position:      nil,
			Quality:       WorkQualityComplete,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty:   nil,
		},
		CreatedAt:  &createdAt,
		UpdatedAt:  &updatedAt,
		FinishedAt: f.finishedAt,
		Redactions: redactions.list(),
	}
}

// ---------------------------------------------------------------------------
// Strict job store projection (run-v-*)

func listJobRunsStrict(stateRoot, lineage string, opts WorkRunOptions, now time.Time) ([]WorkRunEnvelope, []WorkCorruptDiagnostic) {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		ce := newWorkCorruptError(WorkRunStoreJobs, "", "", "jobs", 0, "unreadable_store_dir", "could not open postgres jobs store")
		return nil, ce.Diagnostics
	} else if pg {
		ids, lerr := rt.listJobIDs(context.Background())
		if lerr != nil {
			ce := newWorkCorruptError(WorkRunStoreJobs, "", "", "jobs", 0, "unreadable_store_dir", "could not list jobs from postgres")
			return nil, ce.Diagnostics
		}
		var runs []WorkRunEnvelope
		var diags []WorkCorruptDiagnostic
		for _, name := range ids {
			if !jobIDRE.MatchString(name) {
				continue
			}
			canon := "run-v-" + name
			ref := WorkRunRef{
				CanonicalID: canon,
				Kind:        WorkRunKindVerb,
				Store:       WorkRunStoreJobs,
				NativeID:    name,
				LegacyRef: &WorkLegacyRef{
					Store:     WorkRunStoreJobs,
					ID:        name,
					AliasUsed: false,
				},
			}
			env, rerr := readJobRunStrict(stateRoot, ref, lineage, opts, now)
			if rerr != nil {
				if ce, ok := IsWorkCorruptRecord(rerr); ok {
					diags = append(diags, ce.Diagnostics...)
					continue
				}
				if qe, ok := asQMPError(rerr); ok && qe.Code == qmpNotFound {
					continue
				}
				ce := newWorkCorruptError(WorkRunStoreJobs, canon, name, name, 0, "unreadable_record", "job could not be read")
				diags = append(diags, ce.Diagnostics...)
				continue
			}
			runs = append(runs, env)
		}
		return runs, diags
	}
	jRoot := filepath.Join(stateRoot, "jobs")
	exists, err := checkStrictStoreDir(jRoot, WorkRunStoreJobs)
	if err != nil {
		if ce, ok := IsWorkCorruptRecord(err); ok {
			return nil, ce.Diagnostics
		}
		return nil, nil
	}
	if !exists {
		return nil, nil
	}
	entries, err := os.ReadDir(jRoot)
	if err != nil {
		ce := newWorkCorruptError(WorkRunStoreJobs, "", "", "jobs", 0, "unreadable_store_dir", "could not list jobs directory")
		return nil, ce.Diagnostics
	}

	var runs []WorkRunEnvelope
	var diags []WorkCorruptDiagnostic
	for _, entry := range entries {
		name := entry.Name()
		if !jobIDRE.MatchString(name) {
			continue
		}
		canon := "run-v-" + name
		ref := WorkRunRef{
			CanonicalID: canon,
			Kind:        WorkRunKindVerb,
			Store:       WorkRunStoreJobs,
			NativeID:    name,
			LegacyRef: &WorkLegacyRef{
				Store:     WorkRunStoreJobs,
				ID:        name,
				AliasUsed: false,
			},
		}
		env, rerr := readJobRunStrict(stateRoot, ref, lineage, opts, now)
		if rerr != nil {
			if ce, ok := IsWorkCorruptRecord(rerr); ok {
				diags = append(diags, ce.Diagnostics...)
				continue
			}
			if qe, ok := asQMPError(rerr); ok && qe.Code == qmpNotFound {
				continue
			}
			ce := newWorkCorruptError(WorkRunStoreJobs, canon, name, name, 0, "unreadable_record", "job could not be read")
			diags = append(diags, ce.Diagnostics...)
			continue
		}
		runs = append(runs, env)
	}
	return runs, diags
}

func readJobRunStrict(stateRoot string, ref WorkRunRef, lineage string, opts WorkRunOptions, now time.Time) (WorkRunEnvelope, error) {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return WorkRunEnvelope{}, qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres jobs store unavailable")
	} else if pg {
		sSpec, sEvs, _, gerr := rt.runs.GetJob(context.Background(), ref.NativeID)
		if gerr != nil {
			if errors.Is(gerr, store.ErrJobNotFound) || errors.Is(gerr, store.ErrNotFound) {
				return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
			}
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, ref.NativeID, 0, "unreadable_record", "job could not be read from postgres")
		}
		spec, cerr := storeConvert[JobSpec](sSpec)
		if cerr != nil {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "invalid_spec_json", "job spec failed decode")
		}
		if spec.Version == 0 {
			spec.Version = jobSchemaVersion
		}
		if spec.Version != jobSchemaVersion {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "unsupported_spec_version", fmt.Sprintf("unsupported job spec version %d", spec.Version))
		}
		if spec.ID != ref.NativeID {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "spec_id_mismatch", "job.json id does not match directory")
		}
		if !slices.Contains(validJobVerbs, spec.Request.Verb) {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "unknown_verb", fmt.Sprintf("unrecognized job verb %q", spec.Request.Verb))
		}
		if spec.Request.Class < -1 || spec.Request.Class > 9 {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "invalid_spec_class", "job class out of range")
		}
		if strings.TrimSpace(spec.Key) == "" {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "invalid_spec_key", "job key is empty")
		}
		if spec.CreatedAt.IsZero() {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "missing_created_at", "job.json created_at is zero")
		}
		wantDigest, derr := spec.digest()
		if derr != nil || wantDigest != ref.NativeID {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "spec_digest_mismatch", "job.json canonical digest does not match id")
		}
		if opts.BeadScope != "" && beadName.MatchString(spec.Request.Target) && spec.Request.Target != opts.BeadScope {
			return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
		}
		evs, cerr := storeConvert[[]jobEvent](sEvs)
		if cerr != nil || len(evs) == 0 {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "events.jsonl", 0, "missing_events", "events.jsonl is missing; refusing queued fallback")
		}
		eventsBytes, merr := marshalJSONLines(evs)
		if merr != nil {
			return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "events.jsonl", 0, "corrupt_event_line", "malformed job event JSON")
		}
		folded, ferr := foldJobEventsStrict(spec, eventsBytes, ref.CanonicalID)
		if ferr != nil {
			return WorkRunEnvelope{}, ferr
		}
		if opts.BeadScope != "" && folded.bead != opts.BeadScope {
			return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
		}
		var holdRec jobHoldRecord
		hasHold := false
		if folded.bead != "" && folded.bead != "-" && beadName.MatchString(folded.bead) {
			var herr error
			holdRec, hasHold, herr = readHoldStrict(stateRoot, folded.bead, ref.CanonicalID, ref.NativeID)
			if herr != nil {
				return WorkRunEnvelope{}, herr
			}
		}
		return projectJobEnvelope(spec, folded, ref, lineage, holdRec, hasHold, opts, now), nil
	}
	jRoot := filepath.Join(stateRoot, "jobs")
	storeExists, err := checkStrictStoreDir(jRoot, WorkRunStoreJobs)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !storeExists {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	runDir := filepath.Join(jRoot, ref.NativeID)
	dirExists, err := checkStrictRunDir(runDir, WorkRunStoreJobs, ref.CanonicalID, ref.NativeID)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !dirExists {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	specBytes, specExists, err := readRegularFileStrict(
		filepath.Join(runDir, "job.json"),
		workRunMaxSpecBytes,
		WorkRunStoreJobs,
		ref.CanonicalID,
		ref.NativeID,
		"job.json",
	)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !specExists {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "missing_spec", "job directory has no job.json")
	}

	trimmedSpec, err := validateStrictJSONObjectBytes(specBytes, WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "invalid_spec_json")
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	var spec JobSpec
	if err := json.Unmarshal(trimmedSpec, &spec); err != nil {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "invalid_spec_json", "job.json failed JSON decode")
	}
	if spec.Version != jobSchemaVersion {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "unsupported_spec_version", fmt.Sprintf("unsupported job spec version %d", spec.Version))
	}
	if spec.ID != ref.NativeID {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "spec_id_mismatch", "job.json id does not match directory")
	}
	if !slices.Contains(validJobVerbs, spec.Request.Verb) {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "unknown_verb", fmt.Sprintf("unrecognized job verb %q", spec.Request.Verb))
	}
	if spec.Request.Class < -1 || spec.Request.Class > 9 {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "invalid_spec_class", "job class out of range")
	}
	if strings.TrimSpace(spec.Key) == "" {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "invalid_spec_key", "job key is empty")
	}
	if spec.CreatedAt.IsZero() {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "missing_created_at", "job.json created_at is zero")
	}
	wantDigest, derr := spec.digest()
	if derr != nil || wantDigest != ref.NativeID {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json", 0, "spec_digest_mismatch", "job.json canonical digest does not match id")
	}

	// If target is an explicit bead outside BeadScope, fail uniform not_found
	// before reading foreign events/holds.
	if opts.BeadScope != "" && beadName.MatchString(spec.Request.Target) && spec.Request.Target != opts.BeadScope {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	eventsBytes, eventsExists, err := readRegularFileStrict(
		filepath.Join(runDir, "events.jsonl"),
		workRunMaxEventsBytes,
		WorkRunStoreJobs,
		ref.CanonicalID,
		ref.NativeID,
		"events.jsonl",
	)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if !eventsExists {
		return WorkRunEnvelope{}, newWorkCorruptError(WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "events.jsonl", 0, "missing_events", "events.jsonl is missing; refusing queued fallback")
	}

	folded, err := foldJobEventsStrict(spec, eventsBytes, ref.CanonicalID)
	if err != nil {
		return WorkRunEnvelope{}, err
	}
	if opts.BeadScope != "" && folded.bead != opts.BeadScope {
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}

	var holdRec jobHoldRecord
	hasHold := false
	if folded.bead != "" && folded.bead != "-" && beadName.MatchString(folded.bead) {
		var herr error
		holdRec, hasHold, herr = readHoldStrict(stateRoot, folded.bead, ref.CanonicalID, ref.NativeID)
		if herr != nil {
			return WorkRunEnvelope{}, herr
		}
	}

	return projectJobEnvelope(spec, folded, ref, lineage, holdRec, hasHold, opts, now), nil
}

type foldedJobStrict struct {
	state          string
	terminal       bool
	canceled       bool
	bead           string
	beadStatus     string
	pr             string
	prState        string
	checks         string
	head           string
	class          int
	level          int
	attempts       int
	effectiveBy    string
	everParked     bool
	parkHash       string
	parkedAnswered bool
	answerChoice   int
	answerBy       string
	intentPending  bool
	everIntent     bool
	lastOutcome    string
	summary        string
	why            string
	updatedAt      time.Time
	finishedAt     *time.Time
}

func validJobEventKind(kind string) bool {
	switch kind {
	case jobEventQueued,
		jobEventClaimed,
		jobEventIntent,
		jobEventOutcome,
		jobEventParked,
		jobEventAnswerApplied,
		jobEventDone,
		jobEventBlocked,
		jobEventNeedsTJ,
		jobEventCanceled:
		return true
	}
	return false
}

func foldJobEventsStrict(spec JobSpec, raw []byte, runID string) (foldedJobStrict, error) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), workRunMaxEventLineBytes)

	out := foldedJobStrict{
		class:       -1,
		level:       -1,
		effectiveBy: spec.Request.By,
		updatedAt:   spec.CreatedAt.UTC(),
	}
	if beadName.MatchString(spec.Request.Target) {
		out.bead = spec.Request.Target
	}

	seenQueued := false
	lineNo := 0

	for sc.Scan() {
		lineNo++
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		trimmed, err := validateStrictJSONObjectBytes(line, WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "corrupt_event_line")
		if err != nil {
			return foldedJobStrict{}, err
		}
		e := jobEvent{Class: -1, Level: -1}
		if err := json.Unmarshal(trimmed, &e); err != nil {
			return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "corrupt_event_line", "malformed job event JSON")
		}
		if e.At.IsZero() {
			return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "missing_event_timestamp", "job event timestamp is missing")
		}
		if !validJobEventKind(e.Kind) {
			return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "unknown_event_kind", fmt.Sprintf("unrecognized job event kind %q", e.Kind))
		}
		if out.terminal {
			return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition_after_terminal", "job event recorded after terminal state")
		}
		if !seenQueued {
			if e.Kind != jobEventQueued {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", fmt.Sprintf("first job event must be queued, got %q", e.Kind))
			}
			seenQueued = true
		} else if e.Kind == jobEventQueued {
			return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", "duplicate queued event")
		}

		// Validate legal state transitions matching job.go writers.
		switch e.Kind {
		case jobEventQueued:
			out.state = JobStateQueued
		case jobEventClaimed:
			if out.state != JobStateQueued {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", fmt.Sprintf("claimed not valid from %q", out.state))
			}
			out.state = JobStateRunning
		case jobEventIntent:
			if out.state != JobStateRunning || e.Attempt < 1 || e.Attempt < out.attempts {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", "intent requires running state and monotonic attempt >= 1")
			}
			out.everIntent = true
			out.intentPending = true
			out.attempts = e.Attempt
			out.lastOutcome = ""
		case jobEventOutcome:
			if out.state != JobStateRunning || !out.intentPending {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", "outcome recorded without pending intent")
			}
			switch e.Result {
			case resultOK, resultFailed, resultUnknown:
			default:
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_outcome_result", fmt.Sprintf("unrecognized outcome result %q", e.Result))
			}
			out.lastOutcome = e.Result
			out.intentPending = e.Result == resultUnknown
			if e.Why != "" {
				out.why = e.Why
			}
		case jobEventParked:
			if out.state != JobStateRunning {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", "parked requires running state")
			}
			out.state = JobStateParked
			out.intentPending = false
			out.everParked = true
			out.parkHash = e.TargetHash
			out.why = e.Why
		case jobEventAnswerApplied:
			if out.state != JobStateParked {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", "answer_applied requires parked state")
			}
			out.state = JobStateRunning
			out.parkedAnswered = true
			out.answerChoice = e.AnswerChoice
			if e.By != "" {
				out.answerBy = e.By
			} else if e.EffectiveBy != "" {
				out.answerBy = e.EffectiveBy
			}
			out.why = ""
		case jobEventDone:
			if out.state != JobStateRunning {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", fmt.Sprintf("done not valid from %q", out.state))
			}
			out.state = JobStateDone
			out.terminal = true
			at := e.At.UTC()
			out.finishedAt = &at
			out.why = ""
		case jobEventBlocked:
			if out.state != JobStateRunning && out.state != JobStateParked {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", fmt.Sprintf("blocked not valid from %q", out.state))
			}
			out.state = JobStateBlocked
			out.terminal = true
			at := e.At.UTC()
			out.finishedAt = &at
			out.why = e.Why
		case jobEventNeedsTJ:
			if out.state != JobStateRunning {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", fmt.Sprintf("needs_tj not valid from %q", out.state))
			}
			out.state = JobStateNeedsTJ
			out.terminal = true
			at := e.At.UTC()
			out.finishedAt = &at
			out.why = e.Why
		case jobEventCanceled:
			if out.state != JobStateQueued && out.state != JobStateParked {
				return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo, "invalid_transition", fmt.Sprintf("canceled not valid from %q", out.state))
			}
			out.state = JobStateBlocked
			out.terminal = true
			out.canceled = true
			at := e.At.UTC()
			out.finishedAt = &at
			out.why = e.Why
		}

		out.updatedAt = e.At.UTC()
		if e.Bead != "" {
			out.bead = e.Bead
		}
		if e.BeadStatus != "" {
			out.beadStatus = e.BeadStatus
		}
		if e.PR != "" {
			out.pr = e.PR
		}
		if e.PRState != "" {
			out.prState = e.PRState
		}
		if e.Checks != "" {
			out.checks = e.Checks
		}
		if e.Head != "" {
			out.head = e.Head
		}
		if e.Class >= 0 {
			out.class = e.Class
		}
		if e.Level >= 0 {
			out.level = e.Level
		}
		if e.EffectiveBy != "" {
			out.effectiveBy = e.EffectiveBy
		}
		if e.Summary != "" {
			out.summary = e.Summary
		}
	}

	if err := sc.Err(); err != nil {
		reason := "corrupt_event_line"
		if errors.Is(err, bufio.ErrTooLong) {
			reason = "event_line_too_long"
		}
		return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", lineNo+1, reason, "events.jsonl scan failed")
	}
	if !seenQueued {
		return foldedJobStrict{}, newWorkCorruptError(WorkRunStoreJobs, runID, spec.ID, "events.jsonl", 0, "missing_events", "events.jsonl contains no valid events; refusing queued fallback")
	}
	return out, nil
}

func readHoldStrict(stateRoot, bead, runID, nativeID string) (jobHoldRecord, bool, error) {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, "holds/"+bead+".json", 0, "corrupt_hold_record", "postgres hold store unavailable")
	} else if pg {
		sh, found, herr := rt.runs.GetTaskHold(context.Background(), bead)
		if herr != nil {
			return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, "holds/"+bead+".json", 0, "corrupt_hold_record", "hold record could not be read safely")
		}
		if !found {
			return jobHoldRecord{}, false, nil
		}
		rec, cerr := storeConvert[jobHoldRecord](sh)
		if cerr != nil || rec.Bead != bead {
			return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, "holds/"+bead+".json", 0, "corrupt_hold_record", "hold record failed validation")
		}
		return rec, true, nil
	}
	jobsRoot := filepath.Join(stateRoot, "jobs")
	jobsExists, err := checkStrictStoreDir(jobsRoot, WorkRunStoreJobs)
	if err != nil {
		if ce, ok := IsWorkCorruptRecord(err); ok {
			return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, "jobs", 0, ce.Reason, ce.Detail)
		}
		return jobHoldRecord{}, false, err
	}
	if !jobsExists {
		return jobHoldRecord{}, false, nil
	}
	holdsDir := filepath.Join(jobsRoot, "holds")
	fi, lerr := os.Lstat(holdsDir)
	if errors.Is(lerr, fs.ErrNotExist) {
		return jobHoldRecord{}, false, nil
	}
	if lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, "holds", 0, "corrupt_hold_record", "jobs/holds is unreadable or not a directory")
	}
	relFile := "holds/" + bead + ".json"
	b, exists, err := readRegularFileStrict(filepath.Join(holdsDir, bead+".json"), workRunMaxSpecBytes, WorkRunStoreJobs, runID, nativeID, relFile)
	if err != nil {
		return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, relFile, 0, "corrupt_hold_record", "hold record could not be read safely")
	}
	if !exists {
		return jobHoldRecord{}, false, nil
	}
	trimmed, err := validateStrictJSONObjectBytes(b, WorkRunStoreJobs, runID, nativeID, relFile, 0, "corrupt_hold_record")
	if err != nil {
		return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, relFile, 0, "corrupt_hold_record", "hold record is not valid UTF-8 JSON")
	}
	var rec jobHoldRecord
	if err := json.Unmarshal(trimmed, &rec); err != nil || rec.Bead != bead {
		return jobHoldRecord{}, false, newWorkCorruptError(WorkRunStoreJobs, runID, nativeID, relFile, 0, "corrupt_hold_record", "hold record failed validation")
	}
	return rec, true, nil
}

func jobEffectKind(verb string) string {
	switch verb {
	case JobVerbMerge:
		return "github.pr.merge"
	case JobVerbDispatch:
		return "worker.dispatch"
	case JobVerbClose:
		return "bead.close"
	case JobVerbHold:
		return "bead.hold"
	case JobVerbResume:
		return "bead.resume"
	case JobVerbStop:
		return "worker.stop"
	case JobVerbAnswer:
		return "decision.answer"
	case JobVerbStatus:
		return "fleet.status"
	default:
		return "unknown"
	}
}

func projectJobEffectSlot(spec JobSpec, f foldedJobStrict, redactions *redactionTracker) WorkEffectSlot {
	target := f.pr
	if target == "" {
		target = f.bead
	}
	if target == "" {
		target = spec.Request.Target
	}
	target = redactions.scrubText(target)
	slot := WorkEffectSlot{
		SlotID:     "slot-1",
		Kind:       jobEffectKind(spec.Request.Verb),
		Target:     target,
		Head:       f.head,
		Attempt:    f.attempts,
		ReceiptID:  nil,
		UseUntil:   nil,
		Provenance: WorkAuthorityLocalStore,
		Evidence:   nil,
	}

	if spec.Request.Verb == JobVerbStatus {
		slot.State = WorkEffectNotApplicable
		return slot
	}

	if !f.everIntent {
		switch {
		case f.canceled:
			slot.State = WorkEffectSuppressed
		case f.state == JobStateBlocked || f.state == JobStateNeedsTJ:
			slot.State = WorkEffectSuppressed
		case f.state == JobStateParked:
			slot.State = WorkEffectPlanned
		case f.state == JobStateDone:
			// Completed without admitting an external effect (e.g. already closed/unheld).
			slot.State = WorkEffectNotApplicable
		default:
			slot.State = WorkEffectQueued
		}
		return slot
	}

	// Once an intent was admitted, the slot NEVER becomes suppressed.
	// A terminal run with unknown or missing outcome stays indeterminate.
	switch f.lastOutcome {
	case resultOK:
		slot.State = WorkEffectSucceeded
		if f.beadStatus != "" || f.prState != "" || f.checks != "" || f.head != "" {
			slot.Evidence = &WorkEffectEvidence{
				BeadStatus: f.beadStatus,
				PRState:    f.prState,
				Checks:     f.checks,
				Head:       f.head,
			}
		}
	case resultFailed:
		slot.State = WorkEffectFailed
	case resultUnknown:
		slot.State = WorkEffectIndeterminate
	default:
		if f.terminal {
			slot.State = WorkEffectIndeterminate
		} else {
			slot.State = WorkEffectAdmitted
		}
	}
	return slot
}

func projectJobChooser(actor string, proj WorkProjectionMode) *WorkActorSummary {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return &WorkActorSummary{
			Kind:        WorkStateUnknown,
			Attestation: WorkActorAttestView{Level: WorkAttestUnknown, Via: WorkViaLocalStore},
		}
	}
	kind := qmpKindOperator
	level := qmpAttestClaimed
	switch actor {
	case qmpKindCoordinator, qmpKindDesk, qmpKindWorker, qmpKindVerifier, qmpKindInboxRunner:
		kind = actor
		level = qmpAttestAgent
	case qmpKindTicker:
		kind = qmpKindTicker
		level = qmpAttestSystem
	}
	name := actor
	if proj != WorkProjectionLocal && kind == qmpKindOperator {
		name = ""
	}
	return &WorkActorSummary{
		Kind:        kind,
		Name:        name,
		Attestation: WorkActorAttestView{Level: level, Via: WorkViaLocalStore},
	}
}

func projectJobAuthorization(spec JobSpec, f foldedJobStrict, holds []string, proj WorkProjectionMode) WorkAuthorization {
	auth := WorkAuthorization{
		Status:     WorkAuthUnknown,
		Mode:       WorkAuthModeUnknown,
		DecisionID: nil,
		ReceiptID:  nil,
		Chooser:    nil,
		Executor: &WorkActorSummary{
			Kind: qmpKindTicker,
			Name: qmpKindTicker,
			Attestation: WorkActorAttestView{
				Level: qmpAttestSystem,
				Via:   WorkViaLocalStore,
			},
		},
		Evaluator:       nil,
		EvaluationState: WorkEvalNotApplicable,
		UseUntil:        nil,
		Holds:           holds,
	}

	if spec.Request.Verb == JobVerbClose {
		if f.terminal {
			// Local jobs/ store carries no P1-P4 positive proof or bound verifier PASS.
			// Consent to attempt CLOSE is never an acceptance evaluation.
			auth.EvaluationState = WorkEvalHeldUnproven
		} else {
			auth.EvaluationState = WorkEvalPending
		}
	}

	if spec.Request.Verb == JobVerbStatus {
		auth.Status = WorkAuthNotRequired
		auth.Mode = WorkAuthModeNone
		return auth
	}

	switch {
	case f.parkedAnswered:
		auth.Mode = WorkAuthModeLegacyParked
		auth.Chooser = projectJobChooser(f.answerBy, proj)
		switch f.answerChoice {
		case 1:
			auth.Status = WorkAuthGrantedAttempt
		case 2:
			auth.Status = WorkAuthDenied
		default:
			auth.Status = WorkAuthUnknown
		}
	case f.everParked:
		auth.Mode = WorkAuthModeLegacyParked
		if f.canceled {
			auth.Status = WorkAuthWithdrawn
		} else if f.state == JobStateParked {
			auth.Status = WorkAuthRequested
		} else {
			auth.Status = WorkAuthDenied
		}
	case f.canceled:
		auth.Status = WorkAuthWithdrawn
		auth.Mode = WorkAuthModeNone
	case f.everIntent && f.class >= 0 && f.level >= 0 && f.class <= f.level:
		auth.Status = WorkAuthGrantedAttempt
		auth.Mode = WorkAuthModeDialAuto
		auth.Chooser = &WorkActorSummary{
			Kind: qmpKindTicker,
			Name: qmpKindTicker,
			Attestation: WorkActorAttestView{
				Level: qmpAttestSystem,
				Via:   WorkViaLocalStore,
			},
		}
	case f.everIntent && f.level < 0 && f.effectiveBy != "":
		auth.Status = WorkAuthGrantedAttempt
		auth.Mode = WorkAuthModeLocalClaimed
		auth.Chooser = projectJobChooser(f.effectiveBy, proj)
	case f.state == JobStateDone && !f.everIntent:
		auth.Status = WorkAuthNotRequired
		auth.Mode = WorkAuthModeNone
	case f.state == JobStateNeedsTJ:
		auth.Status = WorkAuthDenied
		auth.Mode = WorkAuthModeUnknown
	}
	return auth
}

func projectCloseProof(hasHold bool, bead string) *WorkCloseProof {
	cleanHolds := WorkProofUnknown
	missing := []string{
		"own_completed_pr",
		"merged_at_bound_head",
		"remaining_work",
		"clean_holds_and_obligations",
	}
	if hasHold {
		cleanHolds = WorkProofUnproven
		missing = append(missing, "pending_hold:"+bead)
	}
	return &WorkCloseProof{
		OwnCompletedPR:           WorkProofUnknown,
		MergedAtBoundHead:        WorkProofUnknown,
		RemainingWork:            WorkProofUnknown,
		CleanHoldsAndObligations: cleanHolds,
		Verifier:                 WorkVerifierNotRun,
		MissingProof:             missing,
	}
}

func projectJobEnvelope(
	spec JobSpec,
	f foldedJobStrict,
	ref WorkRunRef,
	lineage string,
	holdRec jobHoldRecord,
	hasHold bool,
	opts WorkRunOptions,
	now time.Time,
) WorkRunEnvelope {
	redactions := newRedactionTracker(opts.Projection)

	holds := []string{}
	if hasHold {
		holds = []string{"hold:" + holdRec.Bead}
	}

	var wait *WorkWait
	if !f.terminal {
		switch {
		case f.state == JobStateParked:
			w := &WorkWait{
				Kind:       WorkWaitApprovalRequired,
				ReviewURL:  opts.InboxURL,
				TargetHash: f.parkHash,
			}
			if f.class >= 0 {
				c := f.class
				crit := f.class >= 8
				w.Class = &c
				w.Critical = &crit
			}
			wait = w
		case f.state == JobStateQueued && hasHold && spec.Request.Verb == JobVerbDispatch:
			holder := redactions.scrubText(holdRec.By)
			if opts.Projection != WorkProjectionLocal {
				holder = ""
			}
			wait = &WorkWait{
				Kind:   WorkWaitHeld,
				Holder: holder,
			}
		}
	}

	var closeProof *WorkCloseProof
	if spec.Request.Verb == JobVerbClose {
		closeProof = projectCloseProof(hasHold, f.bead)
	}

	var result *WorkResultEnvelope
	if f.terminal {
		res := &WorkResultEnvelope{
			Outcome:    f.state,
			Provenance: WorkProvenanceLegacyOwner,
			Revision:   1,
			Summary:    redactions.scrubText(f.summary),
		}
		if f.bead != "" && f.bead != "-" {
			res.Beads = []string{f.bead}
		}
		if f.state != JobStateDone {
			res.Error = redactions.scrubText(f.why)
		}
		applyResultProjection(res, opts.Projection, redactions)
		result = res
	}

	bead := f.bead
	if bead == "-" {
		bead = ""
	}
	createdAt := spec.CreatedAt.UTC()
	updatedAt := f.updatedAt.UTC()

	var legacyCopy *WorkLegacyRef
	if ref.LegacyRef != nil {
		c := *ref.LegacyRef
		legacyCopy = &c
	}

	return WorkRunEnvelope{
		V:                   qmpVersion,
		Kind:                WorkEnvelopeKindRun,
		RunID:               ref.CanonicalID,
		RunKind:             WorkRunKindVerb,
		Verb:                spec.Request.Verb,
		LegacyRef:           legacyCopy,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		State:               f.state,
		Terminal:            f.terminal,
		Canceled:            f.canceled,
		Bead:                bead,
		Wait:                wait,
		Obligations:         []WorkObligation{},
		Authorization:       projectJobAuthorization(spec, f, holds, opts.Projection),
		Effects:             []WorkEffectSlot{projectJobEffectSlot(spec, f, redactions)},
		CloseProof:          closeProof,
		Result:              result,
		Lineage:             nil,
		AsOf: WorkAsOf{
			Store:         WorkRunStoreJobs,
			Position:      nil,
			Quality:       WorkQualityComplete,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty:   nil,
		},
		CreatedAt:  &createdAt,
		UpdatedAt:  &updatedAt,
		FinishedAt: f.finishedAt,
		Redactions: redactions.list(),
	}
}

func diagnosticCorruptEnvelope(ref WorkRunRef, lineage string, opts WorkRunOptions, now time.Time, ce *WorkCorruptRecordError) WorkRunEnvelope {
	redactions := newRedactionTracker(opts.Projection)
	legacyRef := WorkLegacyRef{Store: ref.Store, ID: ref.NativeID}
	if ref.LegacyRef != nil {
		legacyRef = *ref.LegacyRef
	}
	legacyCopy := legacyRef
	return WorkRunEnvelope{
		V:                   qmpVersion,
		Kind:                WorkEnvelopeKindRun,
		RunID:               ref.CanonicalID,
		RunKind:             ref.Kind,
		LegacyRef:           &legacyCopy,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		State:               WorkStateUnknown,
		Terminal:            false,
		Canceled:            false,
		Wait:                nil,
		Obligations:         []WorkObligation{},
		Authorization: WorkAuthorization{
			Status:          WorkAuthUnknown,
			Mode:            WorkAuthModeUnknown,
			DecisionID:      nil,
			ReceiptID:       nil,
			Chooser:         nil,
			Executor:        nil,
			Evaluator:       nil,
			EvaluationState: WorkEvalNotApplicable,
			UseUntil:        nil,
			Holds:           []string{},
		},
		Effects:    []WorkEffectSlot{},
		CloseProof: nil,
		Result:     nil,
		Lineage:    nil,
		AsOf: WorkAsOf{
			Store:         ref.Store,
			Position:      nil,
			Quality:       WorkQualityCorrupt,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty: &WorkUncertainty{
				Code:                         WorkUncertaintyCorruptRecord,
				AuthoritativeNegativeAllowed: false,
				Reason:                       ce.Reason,
			},
		},
		CreatedAt:  nil,
		UpdatedAt:  nil,
		FinishedAt: nil,
		Redactions: redactions.list(),
	}
}

// ---------------------------------------------------------------------------
// Redaction & helpers

type redactionTracker struct {
	proj WorkProjectionMode
	set  map[string]bool
}

func newRedactionTracker(proj WorkProjectionMode) *redactionTracker {
	t := &redactionTracker{proj: proj, set: map[string]bool{}}
	if proj == WorkProjectionMinimal || proj == WorkProjectionAgent {
		t.set["tap_tokens"] = true
		t.set["host_paths"] = true
		t.set["operator_free_text"] = true
	}
	return t
}

func (t *redactionTracker) add(tag string) {
	t.set[tag] = true
}

func (t *redactionTracker) scrubText(s string) string {
	if s == "" {
		return ""
	}
	out := workTapURLRE.ReplaceAllStringFunc(s, func(match string) string {
		t.add("tap_tokens")
		lower := strings.ToLower(match)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "/tap/") {
			return "[redacted-tap-url]"
		}
		// Preserve single leading delimiter character before /tap/.
		return match[:1] + "[redacted-tap-url]"
	})
	out = workCredURLRE.ReplaceAllStringFunc(out, func(string) string {
		t.add("unsafe_urls")
		return "[redacted-url]"
	})
	return out
}

func (t *redactionTracker) scrubTextSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = t.scrubText(s)
	}
	return out
}

func urlHasTapToken(raw string, u *url.URL) bool {
	check := func(s string) bool {
		l := strings.ToLower(s)
		return strings.Contains(l, "/tap/") || strings.HasSuffix(l, "/tap")
	}
	if check(raw) || check(u.Path) || check(u.EscapedPath()) || check(u.RawQuery) || check(u.Fragment) || check(u.EscapedFragment()) {
		return true
	}
	if unescaped, err := url.QueryUnescape(u.RawQuery); err == nil && check(unescaped) {
		return true
	}
	if unescaped, err := url.PathUnescape(u.Fragment); err == nil && check(unescaped) {
		return true
	}
	return false
}

func (t *redactionTracker) scrubChanges(in []RunChange) []RunChange {
	if len(in) == 0 {
		return nil
	}
	out := make([]RunChange, len(in))
	for i, c := range in {
		c.Kind = t.scrubText(c.Kind)
		c.State = t.scrubText(c.State)
		c.Head = t.scrubText(c.Head)
		if c.URL != "" {
			u, err := url.Parse(c.URL)
			switch {
			case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
				if strings.Contains(strings.ToLower(c.URL), "/tap/") {
					t.add("tap_tokens")
				}
				c.URL = ""
				t.add("unsafe_urls")
			case urlHasTapToken(c.URL, u):
				if u.User != nil {
					t.add("unsafe_urls")
				}
				c.URL = ""
				t.add("tap_tokens")
			case u.User != nil || workCredURLRE.MatchString(c.URL):
				c.URL = ""
				t.add("unsafe_urls")
			}
		}
		out[i] = c
	}
	return out
}

func (t *redactionTracker) scrubVerified(in []RunVerification) []RunVerification {
	if len(in) == 0 {
		return nil
	}
	out := make([]RunVerification, len(in))
	for i, v := range in {
		v.Field = t.scrubText(v.Field)
		v.By = t.scrubText(v.By)
		out[i] = v
	}
	return out
}

func (t *redactionTracker) scrubArtifacts(in []RunArtifact) []RunArtifact {
	if len(in) == 0 {
		return nil
	}
	out := make([]RunArtifact, len(in))
	for i, a := range in {
		if t.proj == WorkProjectionAgent {
			a.Path = "[redacted-path]"
			t.add("host_paths")
		} else {
			a.Path = t.scrubText(a.Path)
		}
		out[i] = a
	}
	return out
}

func (t *redactionTracker) list() []string {
	if len(t.set) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(t.set))
	for k := range t.set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func applyResultProjection(res *WorkResultEnvelope, proj WorkProjectionMode, redactions *redactionTracker) {
	switch proj {
	case WorkProjectionMinimal:
		res.Summary = ""
		res.Error = ""
		res.Next = nil
		res.Changes = nil
		res.Artifacts = nil
		res.OpenDecisions = nil
		redactions.add("operator_free_text")
		redactions.add("host_paths")
	case WorkProjectionAgent:
		res.Summary = ""
		res.Error = ""
		res.Next = nil
		redactions.add("operator_free_text")
	}
}

func collectListRedactions(runs []WorkRunEnvelope, proj WorkProjectionMode) []string {
	t := newRedactionTracker(proj)
	for _, r := range runs {
		for _, tag := range r.Redactions {
			t.add(tag)
		}
	}
	return t.list()
}

func collapseScopedDiagnostics(store string) []WorkCorruptDiagnostic {
	return []WorkCorruptDiagnostic{{
		Code:   WorkUncertaintyCorruptRecord,
		Store:  store,
		Reason: "corrupt_records_detected",
	}}
}

func sortWorkDiagnostics(diags []WorkCorruptDiagnostic) {
	sort.Slice(diags, func(i, j int) bool {
		if diags[i].Store != diags[j].Store {
			return diags[i].Store < diags[j].Store
		}
		if diags[i].RunID != diags[j].RunID {
			return diags[i].RunID < diags[j].RunID
		}
		if diags[i].File != diags[j].File {
			return diags[i].File < diags[j].File
		}
		if diags[i].Line != diags[j].Line {
			return diags[i].Line < diags[j].Line
		}
		return diags[i].Reason < diags[j].Reason
	})
}

func timeValue(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// ---------------------------------------------------------------------------
// Authoritative qmp/1 wire validation & projection (V2-Auth)

// ValidateWorkCloseProofVerifier enforces the closed 3-value verifier enum
// ("pass" | "fail" | "not_run"), explicitly rejecting "stale" or any 4th token.
func ValidateWorkCloseProofVerifier(v string) error {
	switch v {
	case WorkVerifierPass, WorkVerifierFail, WorkVerifierNotRun:
		return nil
	default:
		return qmpErr(qmpInvalidRequest, map[string]any{
			"field":   "close_proof.verifier",
			"value":   v,
			"allowed": []string{WorkVerifierPass, WorkVerifierFail, WorkVerifierNotRun},
		}, "close_proof.verifier %q is outside closed enum (pass|fail|not_run)", v)
	}
}

// ValidateWorkAsOf enforces the dual-scope as_of.quality and monotonic
// authority_grade/as_of.authoritative invariants:
//   - "local_best_effort" is valid ONLY on legacy/multi-store observations
//     (authority_grade == "local_store", as_of.authoritative == false, and
//     as_of.store != "authoritative").
//   - Single-run authoritative observations (as_of.store == "authoritative")
//     MUST use "complete" (authoritative=true, uncertainty=nil) or
//     "unproven" | "corrupt" | "quarantined" (authoritative=false, uncertainty!=nil)
//     and NEVER "local_best_effort".
func ValidateWorkAsOf(asOf WorkAsOf, authorityGrade string, isList bool) error {
	if asOf.Position != nil && *asOf.Position != "" {
		if !stageECursorRE.MatchString(*asOf.Position) {
			return qmpErr(qmpCursorInvalid, map[string]any{
				"field": "as_of.position",
			}, "as_of.position must match single-period cur1.<base64url>")
		}
	}
	switch asOf.Store {
	case WorkRunStoreDelegations, WorkRunStoreJobs, WorkRunStoreAuthoritative, WorkRunStoreMulti:
	default:
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "as_of.store"}, "invalid as_of.store %q", asOf.Store)
	}
	if asOf.Authoritative {
		if authorityGrade != WorkAuthorityV2 || asOf.Store != WorkRunStoreAuthoritative || asOf.Quality != WorkQualityComplete || asOf.Uncertainty != nil {
			return qmpErr(qmpInvalidRequest, map[string]any{
				"field": "as_of",
			}, "as_of.authoritative=true requires authority_grade=authoritative_v2, store=authoritative, quality=complete, and uncertainty=null")
		}
		return nil
	}
	if asOf.Store == WorkRunStoreAuthoritative {
		switch asOf.Quality {
		case WorkQualityUnproven, WorkQualityCorrupt, WorkQualityQuarantined:
			if asOf.Uncertainty == nil {
				return qmpErr(qmpInvalidRequest, map[string]any{
					"field": "as_of.uncertainty",
				}, "non-authoritative store=authoritative observation requires uncertainty object")
			}
			switch asOf.Uncertainty.Code {
			case WorkUncertaintyHistoryUnproven, WorkUncertaintyCorruptRecord, WorkUncertaintyQuarantined:
				return nil
			default:
				return qmpErr(qmpInvalidRequest, map[string]any{
					"field": "as_of.uncertainty.code",
				}, "invalid as_of.uncertainty.code %q", asOf.Uncertainty.Code)
			}
		default:
			return qmpErr(qmpInvalidRequest, map[string]any{
				"field":   "as_of.quality",
				"store":   asOf.Store,
				"quality": asOf.Quality,
			}, "as_of.quality %q is forbidden on store=authoritative", asOf.Quality)
		}
	}
	switch asOf.Quality {
	case WorkQualityComplete, WorkQualityUnproven, WorkQualityCorrupt, WorkQualityQuarantined:
		return nil
	case WorkSnapshotBestEffort:
		if authorityGrade != WorkAuthorityLocalStore || (!isList && asOf.Store != WorkRunStoreMulti) {
			return qmpErr(qmpInvalidRequest, map[string]any{
				"field":   "as_of.quality",
				"quality": asOf.Quality,
			}, "as_of.quality local_best_effort is only permitted on legacy multi-store list observations")
		}
		return nil
	default:
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "as_of.quality"}, "invalid as_of.quality %q", asOf.Quality)
	}
}

// ValidateWorkRunLineage enforces canonical run_id formats, acyclic depth bounds
// (1..4), and depth-1 parent_run_id == root_run_id consistency.
func ValidateWorkRunLineage(runID string, lin *WorkRunLineage) error {
	if lin == nil {
		return nil
	}
	if lin.Depth < 1 || lin.Depth > 4 {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lineage.depth"}, "lineage.depth %d out of range 1..4", lin.Depth)
	}
	if !waitauthority.ValidateRunID(lin.ParentRunID) || !waitauthority.ValidateRunID(lin.RootRunID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lineage"}, "lineage parent_run_id and root_run_id must be canonical run-* IDs")
	}
	if lin.ParentRunID == runID || lin.RootRunID == runID {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lineage"}, "lineage cannot reference its own run_id %q", runID)
	}
	if lin.Depth == 1 && lin.ParentRunID != lin.RootRunID {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lineage"}, "depth-1 lineage requires parent_run_id == root_run_id")
	}
	if lin.Depth >= 2 && lin.ParentRunID == lin.RootRunID {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lineage"}, "depth %d lineage requires parent_run_id != root_run_id", lin.Depth)
	}
	if lin.TriggerDecisionID != "" && !waitauthority.ValidateDecisionID(lin.TriggerDecisionID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lineage.trigger_decision_id"}, "invalid trigger_decision_id %q", lin.TriggerDecisionID)
	}
	if lin.TriggerReceiptID != "" && !waitauthority.ValidateReceiptID(lin.TriggerReceiptID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lineage.trigger_receipt_id"}, "invalid trigger_receipt_id %q", lin.TriggerReceiptID)
	}
	return nil
}

// ValidateWorkRunEnvelope validates a projected RunEnvelope against closed
// qmp/1 wire invariants.
func ValidateWorkRunEnvelope(env WorkRunEnvelope) error {
	if err := qmpCheckVersion(env.V); err != nil {
		return err
	}
	if env.Kind != WorkEnvelopeKindRun {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "kind"}, "expected kind=run, got %q", env.Kind)
	}
	if !waitauthority.ValidateRunID(env.RunID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id"}, "invalid canonical run_id %q", env.RunID)
	}
	if env.Wait != nil && env.Wait.DecisionID != "" && !waitauthority.ValidateDecisionID(env.Wait.DecisionID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "wait.decision_id"}, "invalid decision_id %q", env.Wait.DecisionID)
	}
	if env.Wait != nil && env.Wait.ObligationID != "" && !waitauthority.ValidateObligationID(env.Wait.ObligationID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "wait.obligation_id"}, "invalid obligation_id %q", env.Wait.ObligationID)
	}
	for _, ob := range env.Obligations {
		if !waitauthority.ValidateObligationID(ob.ObligationID) {
			return qmpErr(qmpInvalidRequest, map[string]any{"field": "obligations[].obligation_id"}, "invalid obligation_id %q", ob.ObligationID)
		}
	}
	if env.Authorization.DecisionID != nil && *env.Authorization.DecisionID != "" && !waitauthority.ValidateDecisionID(*env.Authorization.DecisionID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "authorization.decision_id"}, "invalid decision_id %q", *env.Authorization.DecisionID)
	}
	if env.Authorization.ReceiptID != nil && *env.Authorization.ReceiptID != "" && !waitauthority.ValidateReceiptID(*env.Authorization.ReceiptID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "authorization.receipt_id"}, "invalid receipt_id %q", *env.Authorization.ReceiptID)
	}
	if env.AuthorityGrade == WorkAuthorityV2 {
		if env.Authorization.EvaluationState == WorkEvalExemptProven {
			return qmpErr(qmpInvalidRequest, map[string]any{"field": "authorization.evaluation_state"}, "exempt_proven is unreachable under authoritative_v2")
		}
		if env.Authorization.Mode == WorkAuthModeLocalClaimed {
			return qmpErr(qmpInvalidRequest, map[string]any{"field": "authorization.mode"}, "local_claimed cannot authorize under authoritative_v2")
		}
		if env.Authorization.Chooser != nil && env.Authorization.Chooser.Attestation.Level == qmpAttestClaimed {
			return qmpErr(qmpInvalidRequest, map[string]any{"field": "authorization.chooser.attestation.level"}, "claimed attestation cannot authorize chooser under authoritative_v2")
		}
	}
	if env.CloseProof != nil {
		if err := ValidateWorkCloseProofVerifier(env.CloseProof.Verifier); err != nil {
			return err
		}
	}
	if err := ValidateWorkRunLineage(env.RunID, env.Lineage); err != nil {
		return err
	}
	return ValidateWorkAsOf(env.AsOf, env.AuthorityGrade, false)
}

// AuthoritativeObserverContext describes the authenticated caller ceiling for
// read-only authoritative projections.
type AuthoritativeObserverContext struct {
	Authenticated  bool
	PrincipalID    string
	IsOperator     bool
	PermittedBeads []string // empty with IsOperator=false => unentitled unless AllowedRunIDs matches
	AllowedRunIDs  []string
	// UniformNotFound masks out-of-scope observations as 404 not_found rather
	// than 403 not_authorized (zero cross-scope disclosure).
	UniformNotFound bool
	Projection      WorkProjectionMode
}

func (c AuthoritativeObserverContext) canObserve(beadID, runID string) (bool, *qmpError) {
	if !c.Authenticated || strings.TrimSpace(c.PrincipalID) == "" {
		return false, qmpErr(qmpNotAuthorized, nil, "caller is not authorized")
	}
	if c.IsOperator {
		return true, nil
	}
	if len(c.AllowedRunIDs) > 0 && slices.Contains(c.AllowedRunIDs, runID) {
		return true, nil
	}
	if beadID != "" && len(c.PermittedBeads) > 0 && slices.Contains(c.PermittedBeads, beadID) {
		return true, nil
	}
	if c.UniformNotFound {
		return false, qmpErr(qmpNotFound, nil, "run %s not found", runID)
	}
	return false, qmpErr(qmpNotAuthorized, nil, "caller is not authorized")
}

// AuthoritativeProjectOptions configures pure read-only authoritative run
// projection from a committed waitauthority.StateSnapshot.
type AuthoritativeProjectOptions struct {
	Now           time.Time
	Observer      AuthoritativeObserverContext
	CursorKey     []byte
	CursorScope   *CursorScope
	PositionToken string // optional pre-sealed cur1.<base64url> position
}

func authorityActorToSummary(a *waitauthority.Actor) *WorkActorSummary {
	if a == nil {
		return nil
	}
	return &WorkActorSummary{
		Kind: a.Kind,
		Name: a.Name,
		Attestation: WorkActorAttestView{
			Level: string(a.Attestation.Level),
			Via:   string(a.Attestation.Via),
		},
	}
}

// ProjectAuthoritativeCloseProof projects a bead's non-delegated close proof
// (local Path 1 human_evaluated or Path 2 standalone verifier) using the closed
// 3-value verifier enum (never emitting "stale").
func ProjectAuthoritativeCloseProof(bead *waitauthority.BeadRecord, now time.Time) *WorkCloseProof {
	return projectAuthoritativeCloseProof(bead, now)
}

func projectAuthoritativeCloseProof(bead *waitauthority.BeadRecord, now time.Time) *WorkCloseProof {
	if bead == nil {
		return nil
	}
	if bead.CloseProof != nil {
		cp := bead.CloseProof
		verifierToken := string(cp.Verifier)
		if verifierToken == "" {
			verifierToken = WorkVerifierNotRun
		}
		// Never emit "stale"; normalize defensively to closed 3-value enum.
		if ValidateWorkCloseProofVerifier(verifierToken) != nil {
			verifierToken = WorkVerifierNotRun
		}
		out := &WorkCloseProof{
			OwnCompletedPR:           string(cp.OwnCompletedPR),
			MergedAtBoundHead:        string(cp.MergedAtBoundHead),
			RemainingWork:            string(cp.RemainingWork),
			CleanHoldsAndObligations: string(cp.CleanHoldsAndObligations),
			Verifier:                 verifierToken,
			MissingProof:             slices.Clone(cp.MissingProof),
			BeadIncarnation:          cp.BeadIncarnation,
			CriteriaRev:              cp.CriteriaRev,
			CriteriaDigest:           cp.CriteriaDigest,
		}
		if out.MissingProof == nil {
			out.MissingProof = []string{}
		}
		if cp.CheckedAt != "" {
			if t, err := waitauthority.ParseRFC3339UTC(cp.CheckedAt); err == nil {
				out.CheckedAt = &t
			}
		}
		if cp.VerifierDetail != nil {
			if raw, err := json.Marshal(cp.VerifierDetail); err == nil {
				var vd WorkCloseVerifierDetail
				if json.Unmarshal(raw, &vd) == nil {
					out.VerifierDetail = &vd
				}
			}
		}
		if cp.HumanEvaluation != nil {
			he := cp.HumanEvaluation
			issuedAt, _ := waitauthority.ParseRFC3339UTC(he.EvalIssuedAt)
			expiresAt, _ := waitauthority.ParseRFC3339UTC(he.EvalExpiresAt)
			var keyFP, devID string
			if he.KeyFingerprintSHA256 != nil {
				keyFP = *he.KeyFingerprintSHA256
			}
			if he.DeviceID != nil {
				devID = *he.DeviceID
			}
			out.HumanEvaluation = &WorkCloseHumanEvaluation{
				AttestationID:                   he.AttestationID,
				EvalChallengeID:                 he.EvalChallengeID,
				EvalIssuedAt:                    issuedAt,
				EvalExpiresAt:                   expiresAt,
				Channel:                         he.Channel,
				CapabilityKind:                  he.CapabilityKind,
				KeyFingerprintSHA256:            keyFP,
				PeerUID:                         he.PeerUID,
				DeviceID:                        devID,
				SignedPayloadDigest:             he.SignedPayloadDigest,
				PriorFailuresAcknowledged:       slices.Clone(he.PriorFailuresAcknowledged),
				PriorFailuresAcknowledgedDigest: he.PriorFailuresAcknowledgedDigest,
				EvaluatedDeliverableDigest:      he.EvaluatedDeliverableDigest,
				EvaluatedEvidenceBundleDigest:   he.EvaluatedEvidenceBundleDigest,
			}
		}
		return out
	}
	if bead.LatestVerifierPass != nil {
		v := bead.LatestVerifierPass
		expired := !waitauthority.IsBeforeCutoff(now, v.FreshnessUntil)
		verifierToken := WorkVerifierNotRun
		var missing []string
		var unusable *string
		if v.Outcome == waitauthority.VerifierPass && !expired {
			verifierToken = WorkVerifierPass
			missing = []string{}
		} else if v.Outcome == waitauthority.VerifierPass && expired {
			reason := "verdict_expired"
			unusable = &reason
			verifierToken = WorkVerifierNotRun
			missing = []string{"fresh_bound_verifier_pass"}
		} else if v.Outcome == waitauthority.VerifierFail {
			verifierToken = WorkVerifierFail
			missing = []string{"passing_bound_verifier_verdict"}
		} else {
			missing = []string{"fresh_bound_verifier_pass"}
		}
		ft := v.FreshnessUntil.UTC()
		checked := now.UTC()
		return &WorkCloseProof{
			OwnCompletedPR:           WorkProofUnknown,
			MergedAtBoundHead:        WorkProofUnknown,
			RemainingWork:            WorkProofUnknown,
			CleanHoldsAndObligations: WorkProofUnknown,
			Verifier:                 verifierToken,
			MissingProof:             missing,
			BeadIncarnation:          bead.Incarnation,
			CriteriaRev:              bead.CriteriaRev,
			CriteriaDigest:           bead.CriteriaDigest,
			VerifierDetail: &WorkCloseVerifierDetail{
				VerdictID:                     v.VerdictID,
				Outcome:                       string(v.Outcome),
				RequestedCriterionIDs:         slices.Clone(v.RequestedCriterionIDs),
				EvaluatedCriteria:             slices.Clone(v.EvaluatedCriteria),
				UnusableReason:                unusable,
				PriorVerdictID:                v.VerdictID,
				PriorVerdictOutcome:           string(v.Outcome),
				FreshnessUntil:                &ft,
				EvaluatedEvidenceBundleDigest: v.EvaluatedEvidenceBundleDigest,
				VerifierContextDigest:         v.VerifierContextDigest,
			},
			CheckedAt: &checked,
		}
	}
	return nil
}

// ProjectAuthoritativeRun projects a single run-a-* target from a committed
// waitauthority.StateSnapshot strictly read-only with caller-ceiling and
// non-disclosure enforcement.
func ProjectAuthoritativeRun(snap *waitauthority.StateSnapshot, runID string, opts AuthoritativeProjectOptions) (WorkRunEnvelope, error) {
	if !opts.Observer.Authenticated || strings.TrimSpace(opts.Observer.PrincipalID) == "" {
		return WorkRunEnvelope{}, qmpErr(qmpNotAuthorized, nil, "caller is not authorized")
	}
	if !waitauthority.ValidateRunID(runID) {
		return WorkRunEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id"}, "invalid canonical run_id %q", runID)
	}
	if snap == nil {
		return WorkRunEnvelope{}, qmpErr(qmpUnavailable, nil, "authoritative state snapshot unavailable")
	}
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	target, ok := snap.Targets[runID]
	if !ok || target == nil {
		if !opts.Observer.IsOperator && !opts.Observer.UniformNotFound {
			return WorkRunEnvelope{}, qmpErr(qmpNotAuthorized, nil, "caller is not authorized")
		}
		return WorkRunEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", runID)
	}
	if allowed, perr := opts.Observer.canObserve(target.BeadID, target.TargetID); !allowed {
		return WorkRunEnvelope{}, perr
	}

	if snap.Meta.Barrier != waitauthority.BarrierActive || !snap.Meta.ContinuityProved {
		uncCode := snap.Meta.UncertaintyCode
		if uncCode == "" {
			uncCode = waitauthority.UncertaintyHistoryUnproven
		}
		quality := waitauthority.QualityUnproven
		if snap.Meta.Barrier == waitauthority.BarrierQuarantined || uncCode == waitauthority.UncertaintyQuarantined {
			uncCode = waitauthority.UncertaintyQuarantined
			quality = waitauthority.QualityQuarantined
		}
		obs := &waitauthority.StoppedObservation{
			V:                   waitauthority.ProtocolVersion,
			Kind:                WorkEnvelopeKindRun,
			RunID:               target.TargetID,
			RunKind:             target.RunKind,
			Verb:                target.Verb,
			InstallationLineage: snap.Meta.HistoryLineage,
			AuthorityGrade:      waitauthority.AuthorityGrade(WorkAuthorityV2),
			State:               waitauthority.RunStateUnknown,
			Bead:                target.BeadID,
			AsOf: waitauthority.AsOf{
				Store:         waitauthority.AsOfAuthoritative,
				Quality:       quality,
				ObservedAt:    now.Format(time.RFC3339),
				Authoritative: false,
				Uncertainty: &waitauthority.Uncertainty{
					Code:                         uncCode,
					AuthoritativeNegativeAllowed: false,
					Reason:                       snap.Meta.UncertaintyReason,
				},
			},
			CreatedAt: target.CreatedAt.UTC().Format(time.RFC3339),
			UpdatedAt: target.UpdatedAt.UTC().Format(time.RFC3339),
		}
		for _, slot := range snap.EffectSlots {
			if slot != nil && slot.TargetID == target.TargetID {
				obs.Effects = append(obs.Effects, waitauthority.StoppedEffectRef{
					SlotID:     slot.SlotID,
					Kind:       slot.Kind,
					Target:     slot.Target,
					Head:       slot.HeadSHA,
					Attempt:    slot.Attempt,
					State:      waitauthority.EffectUnknown,
					Provenance: waitauthority.EffectProvenance(WorkAuthorityV2),
				})
			}
		}
		sort.Slice(obs.Effects, func(i, j int) bool { return obs.Effects[i].SlotID < obs.Effects[j].SlotID })
		return ProjectStoppedRunObservation(obs, opts)
	}

	proj := opts.Observer.Projection
	if proj == "" {
		if opts.Observer.IsOperator {
			proj = WorkProjectionLocal
		} else {
			proj = WorkProjectionMinimal
		}
	}
	redactions := newRedactionTracker(proj)

	// Obligations for this bead (command payloads redacted on non-operator views).
	obligations := []WorkObligation{}
	for _, ob := range snap.Obligations {
		if ob == nil || ob.BeadID != target.BeadID {
			continue
		}
		var resolvedAt *time.Time
		if ob.ResolvedAt != nil {
			rt := ob.ResolvedAt.UTC()
			resolvedAt = &rt
		}
		obligations = append(obligations, WorkObligation{
			ObligationID:  ob.ObligationID,
			Kind:          "human_command",
			State:         string(ob.State),
			CommandDigest: ob.CommandDigest,
			CreatedAt:     ob.CreatedAt.UTC(),
			ResolvedAt:    resolvedAt,
		})
		if !opts.Observer.IsOperator {
			redactions.add("command_payloads")
		}
	}
	sort.Slice(obligations, func(i, j int) bool { return obligations[i].ObligationID < obligations[j].ObligationID })

	// Active holds on this bead.
	holds := []string{}
	if bead := snap.Beads[target.BeadID]; bead != nil {
		for _, h := range bead.Holds {
			if h.Kind != "" {
				holds = append(holds, h.Kind)
			}
		}
	}
	sort.Strings(holds)
	holds = slices.Compact(holds)

	// Open decision wait for this target (deterministic order across map entries).
	var openDecs []*waitauthority.DecisionRecord
	for _, dec := range snap.Decisions {
		if dec == nil || dec.State != waitauthority.DecisionOpen {
			continue
		}
		if dec.TargetRef == target.TargetID || dec.OwnedByTargetID == target.TargetID || (dec.BeadID == target.BeadID && target.State == waitauthority.RunStateParked) {
			openDecs = append(openDecs, dec)
		}
	}
	sort.Slice(openDecs, func(i, j int) bool {
		a, b := openDecs[i], openDecs[j]
		aExact := a.TargetRef == target.TargetID || a.OwnedByTargetID == target.TargetID
		bExact := b.TargetRef == target.TargetID || b.OwnedByTargetID == target.TargetID
		if aExact != bExact {
			return aExact
		}
		if a.Rev != b.Rev {
			return a.Rev > b.Rev
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.DecisionID < b.DecisionID
	})
	var wait *WorkWait
	if len(openDecs) > 0 {
		dec := openDecs[0]
		c := dec.Class
		crit := dec.Critical
		var exp *time.Time
		if dec.ExpiresAt != nil {
			et := dec.ExpiresAt.UTC()
			exp = &et
		}
		wait = &WorkWait{
			Kind:       WorkWaitApprovalRequired,
			DecisionID: dec.DecisionID,
			Rev:        dec.Rev,
			Class:      &c,
			Critical:   &crit,
			ExpiresAt:  exp,
		}
	}

	// Effect slots for this target.
	effects := []WorkEffectSlot{}
	for _, sl := range snap.EffectSlots {
		if sl == nil || sl.TargetID != target.TargetID {
			continue
		}
		var rid *string
		if sl.ReceiptID != "" {
			r := sl.ReceiptID
			rid = &r
		}
		var uu *time.Time
		if !sl.UseUntil.IsZero() {
			u := sl.UseUntil.UTC()
			uu = &u
		}
		effects = append(effects, WorkEffectSlot{
			SlotID:     sl.SlotID,
			Kind:       sl.Kind,
			Target:     redactions.scrubText(sl.Target),
			Head:       sl.HeadSHA,
			Attempt:    sl.Attempt,
			ReceiptID:  rid,
			UseUntil:   uu,
			State:      string(sl.State),
			Provenance: string(sl.Provenance),
			Evidence:   nil,
		})
	}
	sort.Slice(effects, func(i, j int) bool { return effects[i].SlotID < effects[j].SlotID })

	// Authorization summary from latest matching receipt (deterministic order,
	// disposition-aware so withdraw/supersede never project as granted_attempt).
	auth := WorkAuthorization{
		Status:          WorkAuthNotRequired,
		Mode:            WorkAuthModeNone,
		EvaluationState: WorkEvalNotApplicable,
		Holds:           holds,
	}
	if len(holds) > 0 {
		auth.EvaluationState = WorkEvalHeldUnproven
	}
	var matchedReceipt *waitauthority.ReceiptRecord
	if target.TriggerReceiptID != "" {
		if r := snap.Receipts[target.TriggerReceiptID]; r != nil {
			matchedReceipt = r
		}
	}
	if matchedReceipt == nil {
		var targetReceipts []*waitauthority.ReceiptRecord
		for _, r := range snap.Receipts {
			if r != nil && r.TargetRef == target.TargetID {
				targetReceipts = append(targetReceipts, r)
			}
		}
		sort.Slice(targetReceipts, func(i, j int) bool {
			if !targetReceipts[i].AcceptedAt.Equal(targetReceipts[j].AcceptedAt) {
				return targetReceipts[i].AcceptedAt.After(targetReceipts[j].AcceptedAt)
			}
			return targetReceipts[i].ReceiptID < targetReceipts[j].ReceiptID
		})
		if len(targetReceipts) > 0 {
			matchedReceipt = targetReceipts[0]
		}
	}
	if matchedReceipt != nil {
		did := matchedReceipt.DecisionID
		rid := matchedReceipt.ReceiptID
		switch matchedReceipt.Disposition {
		case "answer", "workflow_approve":
			auth.Status = WorkAuthGrantedAttempt
			auth.Mode = WorkAuthModeHumanReceipt
			auth.DecisionID = &did
			auth.ReceiptID = &rid
			auth.Chooser = authorityActorToSummary(&matchedReceipt.Chooser)
			auth.Executor = &WorkActorSummary{
				Kind: qmpKindCoordinator,
				Name: qmpKindCoordinator,
				Attestation: WorkActorAttestView{
					Level: qmpAttestAgent,
					Via:   WorkViaApplyWait,
				},
			}
			if matchedReceipt.UseUntil != nil {
				uu := matchedReceipt.UseUntil.UTC()
				auth.UseUntil = &uu
			}
		case "withdraw":
			auth.Status = WorkAuthWithdrawn
			auth.Mode = WorkAuthModeHumanReceipt
			auth.DecisionID = &did
			auth.ReceiptID = &rid
			auth.Chooser = authorityActorToSummary(&matchedReceipt.Chooser)
		case "supersede":
			if wait != nil {
				wdid := wait.DecisionID
				auth.Status = WorkAuthRequested
				auth.DecisionID = &wdid
			} else {
				auth.Status = WorkAuthWithdrawn
				auth.DecisionID = &did
				auth.ReceiptID = &rid
				auth.Chooser = authorityActorToSummary(&matchedReceipt.Chooser)
			}
		default:
			auth.Status = WorkAuthUnknown
			auth.Mode = WorkAuthModeUnknown
		}
	} else if wait != nil {
		did := wait.DecisionID
		auth.Status = WorkAuthRequested
		auth.DecisionID = &did
	}

	// Non-CLOSE delegated runs (e.g. MERGE / G1) MUST NOT inherit bead-level
	// CloseProof, operator_attested, granted_attempt, or Evaluator from a local
	// Path 1/Path 2 bead close. Under D1 Option 2, delegated CLOSE runs are
	// unconditionally disabled and local Path 1 human_evaluated closes are
	// strictly non-transferable onto delegated CLOSE runs.
	var closeProof *WorkCloseProof
	if target.Verb == JobVerbClose {
		auth.Evaluator = nil
		auth.EvaluationState = WorkEvalHeldUnproven
		if auth.Status == WorkAuthGrantedAttempt {
			auth.Status = WorkAuthDenied
		}
		if !slices.Contains(auth.Holds, "delegated_close_disabled") {
			auth.Holds = append(auth.Holds, "delegated_close_disabled")
			sort.Strings(auth.Holds)
		}
		if bead := snap.Beads[target.BeadID]; bead != nil && bead.LatestVerifierPass != nil {
			// Project only read-only verifier freshness without transferring local Path 1 human_evaluated proof.
			verifierOnly := &waitauthority.BeadRecord{
				BeadID:             bead.BeadID,
				Incarnation:        bead.Incarnation,
				CriteriaRev:        bead.CriteriaRev,
				CriteriaDigest:     bead.CriteriaDigest,
				LatestVerifierPass: bead.LatestVerifierPass,
			}
			closeProof = projectAuthoritativeCloseProof(verifierOnly, now)
		}
	}

	var lineage *WorkRunLineage
	if target.Depth > 0 {
		lineage = &WorkRunLineage{
			ParentRunID:       target.ParentRunID,
			RootRunID:         target.RootRunID,
			Depth:             target.Depth,
			Slot:              target.Slot,
			TriggerDecisionID: target.TriggerDecisionID,
			TriggerReceiptID:  target.TriggerReceiptID,
			TriggerSlotID:     target.TriggerSlotID,
		}
	}

	var pos *string
	if opts.PositionToken != "" {
		p := opts.PositionToken
		pos = &p
	} else if len(opts.CursorKey) == cursorKeyBytes {
		scope := CursorScope{
			PrincipalID:   opts.Observer.PrincipalID,
			RevocationGen: "rgen-1",
			Projection:    string(proj),
			StreamKind:    cursorStreamRuns,
			Sort:          "created_at_asc",
		}
		if opts.CursorScope != nil {
			scope = *opts.CursorScope
		}
		bounds := EventCursorBounds{
			Lineage:   snap.Meta.HistoryLineage,
			Epoch:     fmt.Sprintf("ep-v2-%d", snap.Meta.Epoch),
			FloorSeq:  1,
			HighWater: int64(snap.Meta.CommitPos),
		}
		tok, _, err := sealEventCursor(opts.CursorKey, scope, bounds, int64(snap.Meta.CommitPos), target.TargetID, now, cursorDefaultTTL, time.Time{})
		if err != nil {
			return WorkRunEnvelope{}, err
		}
		pos = &tok
	}

	created := target.CreatedAt.UTC()
	updated := target.UpdatedAt.UTC()
	env := WorkRunEnvelope{
		V:                   qmpVersion,
		Kind:                WorkEnvelopeKindRun,
		RunID:               target.TargetID,
		RunKind:             target.RunKind,
		Verb:                target.Verb,
		LegacyRef:           nil, // run-a-* omits legacy_ref
		InstallationLineage: snap.Meta.HistoryLineage,
		AuthorityGrade:      WorkAuthorityV2,
		State:               string(target.State),
		Terminal:            target.Terminal,
		Canceled:            target.Canceled,
		Bead:                target.BeadID,
		Wait:                wait,
		Obligations:         obligations,
		Authorization:       auth,
		Effects:             effects,
		CloseProof:          closeProof,
		Result:              nil,
		Lineage:             lineage,
		AsOf: WorkAsOf{
			Store:         WorkRunStoreAuthoritative,
			Position:      pos,
			Quality:       WorkQualityComplete,
			ObservedAt:    now,
			Authoritative: true,
			Uncertainty:   nil,
		},
		CreatedAt:  &created,
		UpdatedAt:  &updated,
		FinishedAt: nil,
		Redactions: redactions.list(),
	}
	if err := ValidateWorkRunEnvelope(env); err != nil {
		return WorkRunEnvelope{}, err
	}
	return env, nil
}

// ProjectStoppedRunObservation projects a waitauthority.StoppedObservation
// into a non-authoritative qmp/1 RunEnvelope (Golden G2-H2-STOPPED).
func ProjectStoppedRunObservation(obs *waitauthority.StoppedObservation, opts AuthoritativeProjectOptions) (WorkRunEnvelope, error) {
	if !opts.Observer.Authenticated || strings.TrimSpace(opts.Observer.PrincipalID) == "" {
		return WorkRunEnvelope{}, qmpErr(qmpNotAuthorized, nil, "caller is not authorized")
	}
	if obs == nil {
		return WorkRunEnvelope{}, qmpErr(qmpUnavailable, nil, "stopped observation unavailable")
	}
	if allowed, perr := opts.Observer.canObserve(obs.Bead, obs.RunID); !allowed {
		return WorkRunEnvelope{}, perr
	}
	now := opts.Now.UTC()
	if obs.AsOf.ObservedAt != "" {
		if parsed, err := waitauthority.ParseRFC3339UTC(obs.AsOf.ObservedAt); err == nil {
			now = parsed
		}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	quality := WorkQualityUnproven
	uncCode := WorkUncertaintyHistoryUnproven
	uncReason := ""
	if obs.AsOf.Uncertainty != nil {
		uncReason = obs.AsOf.Uncertainty.Reason
		switch obs.AsOf.Uncertainty.Code {
		case waitauthority.UncertaintyQuarantined:
			quality = WorkQualityQuarantined
			uncCode = WorkUncertaintyQuarantined
		case waitauthority.UncertaintyCorruptRecord:
			quality = WorkQualityCorrupt
			uncCode = WorkUncertaintyCorruptRecord
		default:
			quality = WorkQualityUnproven
			uncCode = WorkUncertaintyHistoryUnproven
		}
	}

	effects := make([]WorkEffectSlot, 0, len(obs.Effects))
	for _, ef := range obs.Effects {
		effects = append(effects, WorkEffectSlot{
			SlotID:     ef.SlotID,
			Kind:       ef.Kind,
			Target:     ef.Target,
			Head:       ef.Head,
			Attempt:    ef.Attempt,
			ReceiptID:  nil,
			UseUntil:   nil,
			State:      WorkEffectUnknown,
			Provenance: WorkAuthorityV2,
			Evidence:   nil,
		})
	}

	var pos *string
	if opts.PositionToken != "" {
		p := opts.PositionToken
		pos = &p
	} else if obs.AsOf.Position != "" {
		p := obs.AsOf.Position
		pos = &p
	}

	var createdPtr, updatedPtr *time.Time
	if obs.CreatedAt != "" {
		if t, err := waitauthority.ParseRFC3339UTC(obs.CreatedAt); err == nil {
			createdPtr = &t
		}
	}
	if obs.UpdatedAt != "" {
		if t, err := waitauthority.ParseRFC3339UTC(obs.UpdatedAt); err == nil {
			updatedPtr = &t
		}
	}
	env := WorkRunEnvelope{
		V:                   qmpVersion,
		Kind:                WorkEnvelopeKindRun,
		RunID:               obs.RunID,
		RunKind:             obs.RunKind,
		Verb:                obs.Verb,
		LegacyRef:           nil,
		InstallationLineage: obs.InstallationLineage,
		AuthorityGrade:      WorkAuthorityV2,
		State:               WorkStateUnknown,
		Terminal:            false,
		Canceled:            false,
		Bead:                obs.Bead,
		Wait:                &WorkWait{Kind: WorkWaitUnknown},
		Obligations:         []WorkObligation{},
		Authorization: WorkAuthorization{
			Status:          WorkAuthUnknown,
			Mode:            WorkAuthModeUnknown,
			DecisionID:      nil,
			ReceiptID:       nil,
			Chooser:         nil,
			Executor:        nil,
			Evaluator:       nil,
			EvaluationState: WorkEvalNotApplicable,
			UseUntil:        nil,
			Holds:           []string{uncCode},
		},
		Effects:    effects,
		CloseProof: nil,
		Result:     nil,
		Lineage:    nil,
		AsOf: WorkAsOf{
			Store:         WorkRunStoreAuthoritative,
			Position:      pos,
			Quality:       quality,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty: &WorkUncertainty{
				Code:                         uncCode,
				AuthoritativeNegativeAllowed: false,
				Reason:                       uncReason,
			},
		},
		CreatedAt:  createdPtr,
		UpdatedAt:  updatedPtr,
		FinishedAt: nil,
		Redactions: []string{"tap_tokens", "host_paths"},
	}
	if err := ValidateWorkRunEnvelope(env); err != nil {
		return WorkRunEnvelope{}, err
	}
	return env, nil
}
