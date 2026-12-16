package waitauthority

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Board command reports (profile board-report/1).
//
// A report records "this operator reported this outcome for this exact command
// occurrence". It is not evidence that the command ran or succeeded. It never
// answers the paired choice, changes the task status, executes anything, or
// enqueues a delivery: the only authority changes are the challenge spend, the
// obligation's terminal reported state, the Board wait revision, the report
// record and one audit entry.
//
// A wait is reportable only after the storage owner arms it: a sealed Board
// wait head records the exact command bytes, the selection tuple and a digest
// of every presentation input (title, notes, question card, choice terms and
// sibling membership). Each later read recomputes that digest from the actual
// rows under the installation lock and compares it with the head in the
// witness-sealed state, so a restored, edited or reverted presentation refuses
// instead of being re-baselined.
const (
	BoardReportProfile         = "board-report/1"
	BoardImportBindingProfile  = "board-import/1"
	boardImportBindingDomain   = "qm/v2/board_import_binding"
	boardPresentationTag       = "qm/board-wait-presentation/1"
	boardNativeOriginTag       = "qm/board-wait-origin/native/1"
	BoardReportMaxSummaryBytes = 512
	BoardReportChallengeTTL    = 5 * time.Minute

	OperationBoardWaitArm         = "board_wait.arm"
	OperationBoardWaitRetire      = "board_wait.retire"
	OperationBoardReportChallenge = "board_report.challenge"
	// OperationBoardReport is the same audit operation as every other command
	// report; Reason carries the profile. Readers distinguish it from an answer.
	OperationBoardReport = "obligation.report"

	BoardOriginNative = "native"
	BoardOriginImport = "import"

	BoardWaitActive   = "active"
	BoardWaitRetired  = "retired"
	BoardWaitReported = "reported"

	BoardOutcomeSuccess = "success"
	BoardOutcomeFailure = "failure"
)

// NoVerifiableOccurrenceMessage is shown for waits that carry only text (for
// example RUN: notes carried across an import) or lack a provable origin.
const NoVerifiableOccurrenceMessage = "This wait has no verifiable command occurrence; reporting is unavailable."

// BoardReportSelection is the storage-owned tuple an operator selects. Member
// names are part of the board-report/1 body and must not change.
type BoardReportSelection struct {
	InstallationID    string `json:"installation_id"`
	HistoryLineage    string `json:"history_lineage"`
	Epoch             uint64 `json:"epoch"`
	FenceTerm         uint64 `json:"fence_term"`
	TaskID            string `json:"task_id"`
	Incarnation       int    `json:"incarnation"`
	Status            string `json:"status"`
	WaitRev           uint64 `json:"wait_rev"`
	ObligationID      string `json:"obligation_id"`
	ObligationVersion int    `json:"obligation_version"`
	CreatedCommitPos  uint64 `json:"created_commit_pos"`
	TargetRef         string `json:"target_ref"`
	AttemptRef        string `json:"attempt_ref"`
	CommandDigest     string `json:"command_digest"`
	DecisionID        string `json:"decision_id"`
	DecisionRev       int    `json:"decision_rev"`
	Origin            string `json:"origin"`
	OriginAnchor      string `json:"origin_anchor"`
}

func (s BoardReportSelection) canonical() map[string]any {
	return map[string]any{
		"installation_id": s.InstallationID, "history_lineage": s.HistoryLineage,
		"epoch": s.Epoch, "fence_term": s.FenceTerm,
		"task_id": s.TaskID, "incarnation": s.Incarnation, "status": s.Status, "wait_rev": s.WaitRev,
		"obligation_id": s.ObligationID, "obligation_version": s.ObligationVersion,
		"created_commit_pos": s.CreatedCommitPos, "target_ref": s.TargetRef, "attempt_ref": s.AttemptRef,
		"command_digest": s.CommandDigest, "decision_id": s.DecisionID, "decision_rev": s.DecisionRev,
		"origin": s.Origin, "origin_anchor": s.OriginAnchor,
	}
}

// BoardReportBody is exactly what the operator confirms. Its digest is the
// reported_outcome_digest bound by the human_command_report signature.
type BoardReportBody struct {
	Selection              BoardReportSelection `json:"selection"`
	AttemptedCommandDigest string               `json:"attempted_command_digest"`
	PolicyGeneration       uint64               `json:"policy_generation"`
	Outcome                string               `json:"outcome"`
	Summary                string               `json:"summary"`
}

// CanonicalBytes returns CanonicalJSONUTF8 of the profile-tagged body.
func (b BoardReportBody) CanonicalBytes() ([]byte, error) {
	return CanonicalJSONUTF8(map[string]any{
		"profile":                  BoardReportProfile,
		"selection":                b.Selection.canonical(),
		"attempted_command_digest": b.AttemptedCommandDigest,
		"policy_generation":        b.PolicyGeneration,
		"outcome":                  b.Outcome,
		"summary":                  b.Summary,
	})
}

// Digest is SHA256Digest(CanonicalJSONUTF8(body)).
func (b BoardReportBody) Digest() (string, error) {
	raw, err := b.CanonicalBytes()
	if err != nil {
		return "", err
	}
	return SHA256Digest(raw), nil
}

// ValidateBoardReportSummary requires a nonblank single line of at most 512
// UTF-8 bytes with no control or format characters.
func ValidateBoardReportSummary(s string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("summary is required")
	}
	if len(s) > BoardReportMaxSummaryBytes {
		return fmt.Errorf("summary exceeds %d bytes", BoardReportMaxSummaryBytes)
	}
	return validateDisplayable(s)
}

// validateDisplayable accepts only text that displays losslessly: valid UTF-8
// scalars, no control characters (including newlines and tabs) and no format
// characters such as bidirectional overrides.
func validateDisplayable(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("text is not valid UTF-8")
	}
	if err := ValidateUTF8ScalarString(s); err != nil {
		return err
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fmt.Errorf("text contains control or format character %U", r)
		}
	}
	return nil
}

func validBoardOutcome(o string) bool { return o == BoardOutcomeSuccess || o == BoardOutcomeFailure }

// BoardWaitKey keys Board wait heads and reports by obligation version.
func BoardWaitKey(obligationID string, version int) string {
	return fmt.Sprintf("%s@%d", obligationID, version)
}

// BoardWaitRecord is the witnessed head of one armed Board wait.
type BoardWaitRecord struct {
	ObligationID       string               `json:"obligation_id"`
	ObligationVersion  int                  `json:"obligation_version"`
	TaskID             string               `json:"task_id"`
	Incarnation        int                  `json:"incarnation"`
	State              string               `json:"state"`
	WaitRev            uint64               `json:"wait_rev"`
	Selection          BoardReportSelection `json:"selection"`
	Command            string               `json:"command"`
	PresentationDigest string               `json:"presentation_digest"`
	ImportSourceKey    string               `json:"import_source_key,omitempty"`
	PolicyGeneration   uint64               `json:"policy_generation"`
	ArmedBy            string               `json:"armed_by"`
	ArmedCommitPos     uint64               `json:"armed_commit_pos"`
	UpdatedCommitPos   uint64               `json:"updated_commit_pos"`
}

// Key returns BoardWaitKey for the record.
func (r *BoardWaitRecord) Key() string { return BoardWaitKey(r.ObligationID, r.ObligationVersion) }

// BoardReportChallenge freezes one report intent for one selection.
type BoardReportChallenge struct {
	ChallengeID       string          `json:"challenge_id"`
	Nonce             string          `json:"nonce"`
	WaitKey           string          `json:"wait_key"`
	OperatorChannelID string          `json:"operator_channel_id"`
	PolicyGeneration  uint64          `json:"policy_generation"`
	IssuedAt          time.Time       `json:"issued_at"`
	ExpiresAt         time.Time       `json:"expires_at"`
	HumanReportedAt   time.Time       `json:"human_reported_at"`
	Body              BoardReportBody `json:"body"`
	BodyDigest        string          `json:"body_digest"`
	Spent             bool            `json:"spent"`
	SpentAt           *time.Time      `json:"spent_at,omitempty"`
}

// SigningInput is the human_command_report preimage the operator's signer must
// reconstruct from the displayed body and sign.
func (c *BoardReportChallenge) SigningInput() HumanCommandReportSigningInput {
	s := c.Body.Selection
	return HumanCommandReportSigningInput{
		BeadID:                s.TaskID,
		BeadIncarnation:       int64(s.Incarnation),
		ChallengeID:           c.ChallengeID,
		CommandDigest:         s.CommandDigest,
		ConfirmNonce:          c.Nonce,
		Disposition:           "resolved",
		ExpiresAt:             c.ExpiresAt.UTC().Format(time.RFC3339),
		HistoryLineage:        s.HistoryLineage,
		HumanReportedAt:       c.HumanReportedAt.UTC().Format(time.RFC3339),
		InstallationID:        s.InstallationID,
		IssuedAt:              c.IssuedAt.UTC().Format(time.RFC3339),
		ObligationID:          s.ObligationID,
		ObligationVersion:     int64(s.ObligationVersion),
		OperatorChannelID:     c.OperatorChannelID,
		ReportedOutcomeDigest: c.BodyDigest,
	}
}

// BoardReportRecord is the immutable stored report. It is report metadata, not
// a decision receipt, and holds no command output.
type BoardReportRecord struct {
	WaitKey             string          `json:"wait_key"`
	ChallengeID         string          `json:"challenge_id"`
	Body                BoardReportBody `json:"body"`
	BodyDigest          string          `json:"body_digest"`
	OperatorChannelID   string          `json:"operator_channel_id"`
	OperatorPrincipal   string          `json:"operator_principal"`
	SignerFingerprint   string          `json:"signer_fingerprint"`
	PolicyGeneration    uint64          `json:"policy_generation"`
	SignedPayloadDigest string          `json:"signed_payload_digest"`
	HumanReportedAt     time.Time       `json:"human_reported_at"`
	CommittedAt         time.Time       `json:"committed_at"`
	CommitPos           uint64          `json:"commit_pos"`
	ExecutionVerified   bool            `json:"execution_verified"`
}

// BoardCoreView is the core (non-authority) projection of a task that the
// Board form presents.
type BoardCoreView struct {
	Status      string
	Incarnation int
	// CoreDigest commits to the title, ordered notes and question card.
	CoreDigest string
}

// BoardCommitEvidence is one row of the storage owner's sealed commit log.
type BoardCommitEvidence struct {
	Operation     string
	PrevStateRoot string
	NewStateRoot  string
}

// BoardPresentationReader reads core rows inside the authority transaction.
type BoardPresentationReader interface {
	// BoardCoreView locks the task row and digests its presentation inputs.
	BoardCoreView(ctx context.Context, taskID string) (BoardCoreView, bool, error)
	// BoardCommitAt returns the sealed commit at pos, if this store wrote one.
	BoardCommitAt(ctx context.Context, pos uint64) (BoardCommitEvidence, bool, error)
	// BoardCutoverAnchor returns the position and root this store's own commit
	// history starts from (the import cutover when the installation was seeded).
	BoardCutoverAnchor(ctx context.Context) (uint64, string, error)
}

// BoardPresentationBackend is implemented by storage that can read core rows
// in the same transaction as the authority state.
type BoardPresentationBackend interface {
	RunBoardTx(ctx context.Context, fn func(StoreTx, BoardPresentationReader) error) error
}

func (e *Engine) runBoardTx(ctx context.Context, fn func(StoreTx, BoardPresentationReader) error) error {
	b, ok := e.store.(BoardPresentationBackend)
	if !ok {
		return errBoardBackendUnsupported
	}
	return b.RunBoardTx(ctx, fn)
}

var errBoardBackendUnsupported = fmt.Errorf("storage cannot read Board presentation rows")

func boardDisabledError() *ProtocolError { return newUnprovisionedScopeError(ScopeHumanCommandReport) }

// boardPolicy loads and revalidates the current policy. Any failure disables.
func (e *Engine) boardPolicy(ctx context.Context) (*BoardReportPolicy, *ProtocolError) {
	if e.boardPolicySource == nil {
		return nil, boardDisabledError()
	}
	p, err := e.boardPolicySource.BoardReportPolicy(ctx)
	if err != nil || p == nil {
		return nil, boardDisabledError()
	}
	cp := *p
	cp.Channels = slices.Clone(p.Channels)
	cp.ImportCertifiers = slices.Clone(p.ImportCertifiers)
	if err := cp.validate(); err != nil {
		return nil, boardDisabledError()
	}
	return &cp, nil
}

// checkBoardPolicyTx binds the policy to this installation and refuses a
// policy older than any generation already recorded in sealed state.
func checkBoardPolicyTx(tx StoreTx, p *BoardReportPolicy) *ProtocolError {
	m := tx.Meta()
	if p.InstallationID != m.InstallationID || p.HistoryLineage != m.HistoryLineage {
		return boardDisabledError()
	}
	if p.Generation < boardPolicyFloor(tx) {
		perr := NewError(CodeUnavailable, map[string]any{
			"operation_scope": string(ScopeHumanCommandReport),
			"reason":          "policy_generation_rollback",
		}, "Board report policy generation %d is older than recorded history.", p.Generation)
		return perr
	}
	return nil
}

func boardPolicyFloor(tx StoreTx) uint64 {
	var floor uint64
	for _, w := range tx.ListBoardWaits() {
		floor = max(floor, w.PolicyGeneration)
	}
	for _, c := range tx.ListBoardChallenges() {
		floor = max(floor, c.PolicyGeneration)
	}
	for _, r := range tx.ListBoardReports() {
		floor = max(floor, r.PolicyGeneration)
	}
	return floor
}

func boardNotAuthorizedIngress(in IngressContext) bool {
	return !in.Authenticated || in.LocalWorkerClaim || in.IngressMechanism == MechTap ||
		in.IngressMechanism == MechOperatorDevice || in.RemoteDeviceID != ""
}

// boardMaintenanceIngress admits only an authenticated, entitled, unrelayed
// operator session (the storage owner's maintenance path).
func boardMaintenanceIngress(in IngressContext) bool {
	return !boardNotAuthorizedIngress(in) && !in.TransportRelayed && in.ClassifyCallerTier() == TierCEntitledOperator
}

func noVerifiableOccurrence(reason string) *ProtocolError {
	return NewError(CodeInvalidTransition, map[string]any{
		"operation_scope": string(ScopeHumanCommandReport),
		"reason":          "no_verifiable_occurrence",
		"detail":          reason,
	}, "%s", NoVerifiableOccurrenceMessage)
}

func boardStale(reason string) *ProtocolError {
	return NewError(CodeInvalidTransition, map[string]any{
		"operation_scope": string(ScopeHumanCommandReport),
		"reason":          "stale_selection",
		"detail":          reason,
	}, "The Board selection is no longer current (%s); reopen the wait and confirm again.", reason)
}

func boardAmbiguous(reason string) *ProtocolError {
	return NewError(CodeInvalidTransition, map[string]any{
		"operation_scope": string(ScopeHumanCommandReport),
		"reason":          "ambiguous_pairing",
		"detail":          reason,
	}, "The wait does not identify exactly one command and one open choice (%s); reporting is unavailable.", reason)
}

func boardInvalid(reason, msg string) *ProtocolError {
	return invalidRequestScopeErr(ScopeHumanCommandReport, reason, msg)
}

// boardOccurrence is the live state an armed head must still match.
type boardOccurrence struct {
	bead *BeadRecord
	obl  *ObligationRecord
	dec  *DecisionRecord
	core BoardCoreView
}

// loadBoardOccurrence requires exactly one pending human_command obligation
// and exactly one open, unanswered, active decision on the task's current
// incarnation, sharing the obligation's target.
func loadBoardOccurrence(ctx context.Context, tx StoreTx, r BoardPresentationReader, taskID string) (*boardOccurrence, *ProtocolError) {
	bead, ok := tx.GetBead(taskID)
	if !ok {
		return nil, noVerifiableOccurrence("task_not_governed")
	}
	var pending []*ObligationRecord
	for _, o := range tx.ListObligationsForBead(taskID) {
		if o.State == ObligationPending {
			pending = append(pending, o)
		}
	}
	if len(pending) == 0 {
		return nil, noVerifiableOccurrence("no_structured_obligation")
	}
	if len(pending) > 1 {
		return nil, boardAmbiguous("multiple_pending_commands")
	}
	obl := pending[0]
	if obl.Kind != "human_command" || obl.BeadIncarnation != bead.Incarnation {
		return nil, noVerifiableOccurrence("obligation_not_current_human_command")
	}
	var open []*DecisionRecord
	for _, d := range tx.ListDecisionsForBead(taskID) {
		if d.State == DecisionOpen {
			open = append(open, d)
		}
	}
	if len(open) != 1 {
		return nil, boardAmbiguous("open_choice_count_" + strconv.Itoa(len(open)))
	}
	dec := open[0]
	if dec.BeadIncarnation != bead.Incarnation || dec.ReceiptID != "" || dec.DecisionID != bead.ActiveDecisionID || dec.TargetRef != obl.TargetRef {
		return nil, boardAmbiguous("choice_not_paired_with_command")
	}
	core, ok, err := r.BoardCoreView(ctx, taskID)
	if err != nil {
		return nil, NewError(CodeUnavailable, map[string]any{"reason": "storage_unavailable"}, "Board presentation unavailable: %v", err)
	}
	if !ok {
		return nil, noVerifiableOccurrence("core_task_missing")
	}
	return &boardOccurrence{bead: bead, obl: obl, dec: dec, core: core}, nil
}

// presentationDigest commits to the selection, command, core projection,
// choice terms and sibling membership. Siblings are recorded by identity even
// when they are not pending/open, so a new sibling changes the digest.
func boardPresentationDigest(tx StoreTx, sel BoardReportSelection, command string, occ *boardOccurrence) (string, error) {
	var obls, decs []string
	for _, o := range tx.ListObligationsForBead(sel.TaskID) {
		obls = append(obls, fmt.Sprintf("%s@%d:%s", o.ObligationID, o.Version, o.State))
	}
	for _, d := range tx.ListDecisionsForBead(sel.TaskID) {
		decs = append(decs, fmt.Sprintf("%s@%d:%s", d.DecisionID, d.Rev, d.State))
	}
	slices.Sort(obls)
	slices.Sort(decs)
	raw, err := CanonicalJSONUTF8(map[string]any{
		"v":                    boardPresentationTag,
		"selection":            sel.canonical(),
		"command_digest":       SHA256Digest([]byte(command)),
		"core_digest":          occ.core.CoreDigest,
		"core_status":          occ.core.Status,
		"core_incarnation":     occ.core.Incarnation,
		"bead_status":          string(occ.bead.Status),
		"decision_auth_digest": occ.dec.AuthDigest,
		"decision_target":      fmt.Sprintf("%s#%d", occ.dec.TargetRef, occ.dec.TargetAttempt),
		"obligations":          obls,
		"decisions":            decs,
	})
	if err != nil {
		return "", err
	}
	return SHA256Digest(raw), nil
}

// verifyBoardWaitLive recomputes the head from the actual rows and requires
// the sealed head to match. Any difference refuses; nothing is re-baselined.
func verifyBoardWaitLive(ctx context.Context, tx StoreTx, r BoardPresentationReader, w *BoardWaitRecord) (*boardOccurrence, *ProtocolError) {
	if w.State != BoardWaitActive {
		if w.State == BoardWaitReported {
			return nil, NewError(CodeInvalidTransition, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"reason":          "already_reported",
				"obligation_id":   w.ObligationID,
			}, "Obligation %s@%d already has a recorded report.", w.ObligationID, w.ObligationVersion)
		}
		return nil, boardStale("wait_" + w.State)
	}
	m := tx.Meta()
	s := w.Selection
	if s.InstallationID != m.InstallationID || s.HistoryLineage != m.HistoryLineage || s.Epoch != m.Epoch || s.FenceTerm != m.FenceTerm {
		return nil, boardStale("installation_fence_changed")
	}
	occ, perr := loadBoardOccurrence(ctx, tx, r, w.TaskID)
	if perr != nil {
		return nil, perr
	}
	switch {
	case occ.bead.Incarnation != w.Incarnation || occ.core.Incarnation != w.Incarnation:
		return nil, boardStale("incarnation_changed")
	case occ.bead.Status != BeadStatusNeedsMe || occ.core.Status != string(BeadStatusNeedsMe):
		return nil, boardStale("status_changed")
	case occ.obl.ObligationID != w.ObligationID || occ.obl.Version != w.ObligationVersion || occ.obl.CommandDigest != s.CommandDigest:
		return nil, boardStale("command_changed")
	case SHA256Digest([]byte(w.Command)) != s.CommandDigest:
		return nil, boardStale("command_bytes_changed")
	case occ.dec.DecisionID != s.DecisionID || occ.dec.Rev != s.DecisionRev:
		return nil, boardStale("choice_changed")
	}
	got, err := boardPresentationDigest(tx, s, w.Command, occ)
	if err != nil || got != w.PresentationDigest {
		return nil, boardStale("presentation_changed")
	}
	return occ, nil
}

func boardTxError(outErr *ProtocolError, err error) *ProtocolError {
	if outErr != nil {
		return outErr
	}
	if err == errBoardBackendUnsupported {
		return boardDisabledError()
	}
	return nil
}

// ---------------------------------------------------------------------------
// Arming

// BoardImportCertificate binds exactly one source occurrence to one target
// occurrence across a structured import. The storage owner signs it with a
// certifier key named in the policy; reporting never synthesizes one.
type BoardImportCertificate struct {
	Profile       string            `json:"profile"`
	CertifierID   string            `json:"certifier_id"`
	Source        BoardImportSource `json:"source"`
	Target        BoardImportTarget `json:"target"`
	Normalization string            `json:"normalization"`
	Signature     []byte            `json:"signature"`
}

// BoardImportSource identifies the occurrence in the source installation.
type BoardImportSource struct {
	InstallationID    string `json:"installation_id"`
	HistoryLineage    string `json:"history_lineage"`
	StateRoot         string `json:"state_root"`
	CommitPos         uint64 `json:"commit_pos"`
	TaskID            string `json:"task_id"`
	Incarnation       int    `json:"incarnation"`
	ObligationID      string `json:"obligation_id"`
	ObligationVersion int    `json:"obligation_version"`
	CreatedCommitPos  uint64 `json:"created_commit_pos"`
	CommandDigest     string `json:"command_digest"`
	DecisionID        string `json:"decision_id"`
	DecisionRev       int    `json:"decision_rev"`
}

// BoardImportTarget identifies the same occurrence after cutover.
type BoardImportTarget struct {
	InstallationID    string `json:"installation_id"`
	HistoryLineage    string `json:"history_lineage"`
	CutoverCommitPos  uint64 `json:"cutover_commit_pos"`
	CutoverStateRoot  string `json:"cutover_state_root"`
	TaskID            string `json:"task_id"`
	Incarnation       int    `json:"incarnation"`
	ObligationID      string `json:"obligation_id"`
	ObligationVersion int    `json:"obligation_version"`
	CreatedCommitPos  uint64 `json:"created_commit_pos"`
	DecisionID        string `json:"decision_id"`
	DecisionRev       int    `json:"decision_rev"`
}

// SigningBytes is "qm/v2/board_import_binding" || NUL || canonical body.
func (c *BoardImportCertificate) SigningBytes() ([]byte, error) {
	s, t := c.Source, c.Target
	body, err := CanonicalJSONUTF8(map[string]any{
		"profile":       c.Profile,
		"certifier_id":  c.CertifierID,
		"normalization": c.Normalization,
		"source": map[string]any{
			"installation_id": s.InstallationID, "history_lineage": s.HistoryLineage,
			"state_root": s.StateRoot, "commit_pos": s.CommitPos, "task_id": s.TaskID,
			"incarnation": s.Incarnation, "obligation_id": s.ObligationID,
			"obligation_version": s.ObligationVersion, "created_commit_pos": s.CreatedCommitPos,
			"command_digest": s.CommandDigest, "decision_id": s.DecisionID, "decision_rev": s.DecisionRev,
		},
		"target": map[string]any{
			"installation_id": t.InstallationID, "history_lineage": t.HistoryLineage,
			"cutover_commit_pos": t.CutoverCommitPos, "cutover_state_root": t.CutoverStateRoot,
			"task_id": t.TaskID, "incarnation": t.Incarnation, "obligation_id": t.ObligationID,
			"obligation_version": t.ObligationVersion, "created_commit_pos": t.CreatedCommitPos,
			"decision_id": t.DecisionID, "decision_rev": t.DecisionRev,
		},
	})
	if err != nil {
		return nil, err
	}
	return append([]byte(boardImportBindingDomain+"\x00"), body...), nil
}

// SourceKey identifies the source occurrence for one-to-one enforcement.
func (c *BoardImportCertificate) SourceKey() string {
	s := c.Source
	return fmt.Sprintf("%s/%s/%s#%d/%s@%d", s.InstallationID, s.HistoryLineage, s.TaskID, s.Incarnation, s.ObligationID, s.ObligationVersion)
}

// ArmBoardWaitRequest asks the storage owner to seal a Board wait head for an
// already registered occurrence. Command must be the exact registered bytes.
type ArmBoardWaitRequest struct {
	FenceTerm         uint64
	Ingress           IngressContext
	TaskID            string
	ObligationID      string
	ObligationVersion int
	DecisionID        string
	DecisionRev       int
	Command           []byte
	// ImportCertificate selects the import origin; nil requires native evidence.
	ImportCertificate *BoardImportCertificate
	Actor             string
}

// ArmBoardWait seals the head of a Board wait. It refuses text-only waits,
// ambiguous pairings, command bytes that do not match the registered digest,
// an occurrence without native creation evidence or a valid import
// certificate, and any second arming of the same obligation version.
func (e *Engine) ArmBoardWait(ctx context.Context, req ArmBoardWaitRequest) (*BoardWaitRecord, *ProtocolError) {
	if boardNotAuthorizedIngress(req.Ingress) {
		return nil, GenericNotAuthorizedError("board_arm_unauthenticated")
	}
	policy, perr := e.boardPolicy(ctx)
	if perr != nil {
		return nil, perr
	}
	if !boardMaintenanceIngress(req.Ingress) {
		return nil, GenericNotAuthorizedError("board_arm_not_maintenance")
	}
	if !ValidateIdentifier(req.TaskID) || !ValidateObligationID(req.ObligationID) || req.ObligationVersion < 1 ||
		!ValidateDecisionID(req.DecisionID) || req.DecisionRev < 1 {
		return nil, boardInvalid("invalid_identifier", "task, obligation and decision identifiers are required")
	}
	command := string(req.Command)
	if len(req.Command) == 0 || validateDisplayable(command) != nil {
		return nil, boardInvalid("command_not_displayable", "command bytes must be nonempty, displayable UTF-8")
	}
	var (
		out           *BoardWaitRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	err := e.runBoardTx(ctx, func(tx StoreTx, r BoardPresentationReader) error {
		now, perr := e.lockedNow()
		if perr != nil {
			outErr = perr
			return perr
		}
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		if perr := checkBoardPolicyTx(tx, policy); perr != nil {
			outErr = perr
			return perr
		}
		occ, perr := loadBoardOccurrence(ctx, tx, r, req.TaskID)
		if perr != nil {
			outErr = perr
			return perr
		}
		switch {
		case occ.obl.ObligationID != req.ObligationID || occ.obl.Version != req.ObligationVersion:
			outErr = boardAmbiguous("requested_command_is_not_the_pending_one")
		case occ.dec.DecisionID != req.DecisionID || occ.dec.Rev != req.DecisionRev:
			outErr = boardAmbiguous("requested_choice_is_not_the_open_one")
		case occ.bead.Status != BeadStatusNeedsMe || occ.core.Status != string(BeadStatusNeedsMe) || occ.core.Incarnation != occ.bead.Incarnation:
			outErr = boardStale("task_not_waiting")
		case SHA256Digest(req.Command) != occ.obl.CommandDigest:
			outErr = boardInvalid("command_bytes_mismatch", "command bytes do not match the registered command digest")
		}
		if outErr != nil {
			return outErr
		}
		key := BoardWaitKey(occ.obl.ObligationID, occ.obl.Version)
		if _, exists := tx.GetBoardWait(key); exists {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"reason":          "already_armed",
			}, "Obligation %s already has a Board wait head; it is never re-armed.", key)
			return outErr
		}
		m := tx.Meta()
		sel := BoardReportSelection{
			InstallationID: m.InstallationID, HistoryLineage: m.HistoryLineage, Epoch: m.Epoch, FenceTerm: m.FenceTerm,
			TaskID: occ.bead.BeadID, Incarnation: occ.bead.Incarnation, Status: string(BeadStatusNeedsMe),
			ObligationID: occ.obl.ObligationID, ObligationVersion: occ.obl.Version, CreatedCommitPos: occ.obl.CreatedCommitPos,
			TargetRef: occ.obl.TargetRef, AttemptRef: strconv.Itoa(occ.dec.TargetAttempt),
			CommandDigest: occ.obl.CommandDigest, DecisionID: occ.dec.DecisionID, DecisionRev: occ.dec.Rev,
		}
		var sourceKey string
		if req.ImportCertificate == nil {
			anchor, perr := nativeBoardAnchor(ctx, tx, r, occ.obl)
			if perr != nil {
				outErr = perr
				return perr
			}
			sel.Origin, sel.OriginAnchor = BoardOriginNative, anchor
		} else {
			anchor, perr := verifyBoardImport(ctx, tx, r, policy, req.ImportCertificate, occ)
			if perr != nil {
				outErr = perr
				return perr
			}
			sel.Origin, sel.OriginAnchor, sourceKey = BoardOriginImport, anchor, req.ImportCertificate.SourceKey()
		}
		var rev uint64
		for _, w := range tx.ListBoardWaits() {
			if w.TaskID == sel.TaskID && w.Incarnation == sel.Incarnation {
				rev = max(rev, w.WaitRev)
			}
		}
		sel.WaitRev = rev + 1
		digest, err := boardPresentationDigest(tx, sel, command, occ)
		if err != nil {
			outErr = boardInvalid("canonicalization_failed", err.Error())
			return outErr
		}
		rec := &BoardWaitRecord{
			ObligationID: sel.ObligationID, ObligationVersion: sel.ObligationVersion,
			TaskID: sel.TaskID, Incarnation: sel.Incarnation, State: BoardWaitActive, WaitRev: sel.WaitRev,
			Selection: sel, Command: command, PresentationDigest: digest, ImportSourceKey: sourceKey,
			PolicyGeneration: policy.Generation, ArmedBy: strings.TrimSpace(req.Actor),
			ArmedCommitPos: m.CommitPos + 1, UpdatedCommitPos: m.CommitPos + 1,
		}
		tx.PutBoardWait(rec)
		tx.AppendAudit(AuditEntry{
			CommitPos: m.CommitPos + 1, Operation: OperationBoardWaitArm, Actor: rec.ArmedBy,
			ObjectID: key, Outcome: BoardWaitActive, Reason: sel.Origin, RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, OperationBoardWaitArm, &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *rec
		out = &cp
		return nil
	})
	if perr := boardTxError(outErr, err); perr != nil && outErr == nil {
		return nil, perr
	}
	if perr := e.finalizeTxErr(ctx, outErr, err, witnessSealed); perr != nil {
		return nil, perr
	}
	return out, nil
}

// nativeBoardAnchor requires the obligation's own registration commit in this
// store's sealed commit log and in the sealed audit, and hashes that record.
func nativeBoardAnchor(ctx context.Context, tx StoreTx, r BoardPresentationReader, obl *ObligationRecord) (string, *ProtocolError) {
	if obl.CreatedCommitPos == 0 {
		return "", noVerifiableOccurrence("missing_creation_position")
	}
	ev, ok, err := r.BoardCommitAt(ctx, obl.CreatedCommitPos)
	if err != nil {
		return "", NewError(CodeUnavailable, map[string]any{"reason": "storage_unavailable"}, "Commit log unavailable: %v", err)
	}
	if !ok || ev.Operation != "obligation.register" {
		return "", noVerifiableOccurrence("no_native_registration_commit")
	}
	var audited *AuditEntry
	for _, a := range tx.Snapshot().Audit {
		if a.Operation == "obligation.register" && a.ObjectID == obl.ObligationID && a.CommitPos == obl.CreatedCommitPos {
			a := a
			audited = &a
		}
	}
	if audited == nil {
		return "", noVerifiableOccurrence("no_native_registration_audit")
	}
	m := tx.Meta()
	raw, err := CanonicalJSONUTF8(map[string]any{
		"v": boardNativeOriginTag, "installation_id": m.InstallationID, "history_lineage": m.HistoryLineage,
		"obligation_id": obl.ObligationID, "obligation_version": obl.Version, "created_commit_pos": obl.CreatedCommitPos,
		"prev_state_root": ev.PrevStateRoot, "new_state_root": ev.NewStateRoot, "command_digest": obl.CommandDigest,
		"target_ref": obl.TargetRef, "issuer": obl.Issuer, "recorded_at": audited.RecordedAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return "", boardInvalid("canonicalization_failed", err.Error())
	}
	return SHA256Digest(raw), nil
}

func verifyBoardImport(ctx context.Context, tx StoreTx, r BoardPresentationReader, p *BoardReportPolicy, c *BoardImportCertificate, occ *boardOccurrence) (string, *ProtocolError) {
	refuse := func(reason string) (string, *ProtocolError) { return "", noVerifiableOccurrence(reason) }
	if c.Profile != BoardImportBindingProfile || c.Normalization != "none" {
		return refuse("import_certificate_profile")
	}
	cert, ok := p.certifier(c.CertifierID)
	if !ok {
		return refuse("import_certifier_unknown")
	}
	msg, err := c.SigningBytes()
	if err != nil || len(c.Signature) != ed25519.SignatureSize || !ed25519.Verify(cert.key, msg, c.Signature) {
		return refuse("import_certificate_signature")
	}
	m := tx.Meta()
	s, t := c.Source, c.Target
	if !ValidateIdentifier(s.InstallationID) || !ValidateIdentifier(s.HistoryLineage) || !ValidateSHA256Digest(s.StateRoot) ||
		s.CreatedCommitPos == 0 || s.CreatedCommitPos > s.CommitPos {
		return refuse("import_source_incomplete")
	}
	if s.InstallationID == m.InstallationID && s.HistoryLineage == m.HistoryLineage {
		return refuse("import_source_is_target")
	}
	if t.InstallationID != m.InstallationID || t.HistoryLineage != m.HistoryLineage ||
		t.TaskID != occ.bead.BeadID || t.Incarnation != occ.bead.Incarnation ||
		t.ObligationID != occ.obl.ObligationID || t.ObligationVersion != occ.obl.Version ||
		t.CreatedCommitPos != occ.obl.CreatedCommitPos || t.DecisionID != occ.dec.DecisionID || t.DecisionRev != occ.dec.Rev {
		return refuse("import_target_mismatch")
	}
	if s.CommandDigest != occ.obl.CommandDigest || s.TaskID != t.TaskID || s.ObligationID != t.ObligationID ||
		s.ObligationVersion != t.ObligationVersion || s.DecisionID != t.DecisionID || s.DecisionRev != t.DecisionRev {
		// Only identity-preserving one-to-one imports are certified today.
		return refuse("import_identity_not_preserved")
	}
	pos, root, err := r.BoardCutoverAnchor(ctx)
	if err != nil {
		return "", NewError(CodeUnavailable, map[string]any{"reason": "storage_unavailable"}, "Cutover anchor unavailable: %v", err)
	}
	if pos != t.CutoverCommitPos || root != t.CutoverStateRoot || occ.obl.CreatedCommitPos > pos {
		return refuse("import_cutover_mismatch")
	}
	if ev, ok, err := r.BoardCommitAt(ctx, occ.obl.CreatedCommitPos); err != nil || (ok && ev.Operation == "obligation.register") {
		return refuse("import_occurrence_is_native")
	}
	key := c.SourceKey()
	for _, w := range tx.ListBoardWaits() {
		if w.ImportSourceKey == key {
			return refuse("import_source_already_mapped")
		}
	}
	return SHA256Digest(msg), nil
}

// RetireBoardWait ends an armed head (for example before an operator edits the
// wait's notes). The obligation version can then no longer be reported via the
// Board; a new occurrence needs its own registration and arming.
func (e *Engine) RetireBoardWait(ctx context.Context, fenceTerm uint64, ingress IngressContext, obligationID string, version int, actor string) (*BoardWaitRecord, *ProtocolError) {
	if !boardMaintenanceIngress(ingress) {
		return nil, GenericNotAuthorizedError("board_retire_not_maintenance")
	}
	var (
		out           *BoardWaitRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	err := e.store.RunTx(ctx, func(tx StoreTx) error {
		now, perr := e.lockedNow()
		if perr != nil {
			outErr = perr
			return perr
		}
		if perr := e.checkTxBarrierAndFence(ctx, tx, fenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		key := BoardWaitKey(obligationID, version)
		w, ok := tx.GetBoardWait(key)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "Board wait %s not found", key)
			return outErr
		}
		if w.State != BoardWaitActive {
			outErr = boardStale("wait_" + w.State)
			return outErr
		}
		m := tx.Meta()
		w.State = BoardWaitRetired
		w.WaitRev++
		w.Selection.WaitRev = w.WaitRev
		w.UpdatedCommitPos = m.CommitPos + 1
		tx.PutBoardWait(w)
		tx.AppendAudit(AuditEntry{
			CommitPos: m.CommitPos + 1, Operation: OperationBoardWaitRetire, Actor: strings.TrimSpace(actor),
			ObjectID: key, Outcome: BoardWaitRetired, RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, OperationBoardWaitRetire, &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *w
		out = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, err, witnessSealed); perr != nil {
		return nil, perr
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Presentation

// BoardWaitPresentation is what the Board shows for an armed wait. The choice
// is shown read-only; the report action never answers it.
type BoardWaitPresentation struct {
	Selection          BoardReportSelection `json:"selection"`
	Command            string               `json:"command"`
	PresentationDigest string               `json:"presentation_digest"`
	PolicyGeneration   uint64               `json:"policy_generation"`
}

// PresentBoardWait verifies the armed head against the actual rows and the
// confirmed witness frontier, without writing anything.
func (e *Engine) PresentBoardWait(ctx context.Context, fenceTerm uint64, ingress IngressContext, obligationID string, version int) (*BoardWaitPresentation, *ProtocolError) {
	if boardNotAuthorizedIngress(ingress) {
		return nil, GenericNotAuthorizedError("board_present_unauthenticated")
	}
	policy, perr := e.boardPolicy(ctx)
	if perr != nil {
		return nil, perr
	}
	tier := ingress.ClassifyCallerTier()
	if !canReceivePrivilegedProjection(tier, ingress) {
		return nil, GenericNotAuthorizedError("board_present_not_entitled")
	}
	var (
		out    *BoardWaitPresentation
		outErr *ProtocolError
	)
	err := e.runBoardTx(ctx, func(tx StoreTx, r BoardPresentationReader) error {
		now, perr := e.lockedNow()
		if perr != nil {
			outErr = perr
			return perr
		}
		if perr := e.checkTxBarrierAndFence(ctx, tx, fenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		if perr := checkBoardPolicyTx(tx, policy); perr != nil {
			outErr = perr
			return perr
		}
		w, ok := tx.GetBoardWait(BoardWaitKey(obligationID, version))
		if !ok {
			outErr = noVerifiableOccurrence("not_armed")
			return outErr
		}
		if _, perr := verifyBoardWaitLive(ctx, tx, r, w); perr != nil {
			outErr = perr
			return perr
		}
		out = &BoardWaitPresentation{Selection: w.Selection, Command: w.Command, PresentationDigest: w.PresentationDigest, PolicyGeneration: policy.Generation}
		return nil
	})
	if perr := boardTxError(outErr, err); perr != nil {
		return nil, perr
	}
	if err != nil {
		return nil, NewError(CodeUnavailable, map[string]any{"reason": "storage_unavailable"}, "Storage unavailable: %v", err)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Challenge

// IssueBoardReportChallengeRequest carries the operator's displayed selection
// and report intent. AttemptedCommand is the exact bytes the operator says
// were attempted; they must equal the displayed command.
type IssueBoardReportChallengeRequest struct {
	FenceTerm         uint64
	Ingress           IngressContext
	OperatorChannelID string
	Selection         BoardReportSelection
	AttemptedCommand  []byte
	Outcome           string
	Summary           string
	HumanReportedAt   time.Time
}

// IssueBoardReportChallenge freezes the selection, policy generation and
// report body into a server-generated, single-use, five-minute challenge.
func (e *Engine) IssueBoardReportChallenge(ctx context.Context, req IssueBoardReportChallengeRequest) (*BoardReportChallenge, *ProtocolError) {
	if boardNotAuthorizedIngress(req.Ingress) {
		return nil, GenericNotAuthorizedError("board_challenge_unauthenticated")
	}
	policy, perr := e.boardPolicy(ctx)
	if perr != nil {
		return nil, perr
	}
	now0, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	if _, ok := policy.channel(req.OperatorChannelID, normalizeStoredTime(now0)); !ok {
		return nil, GenericNotAuthorizedError("board_channel_not_enrolled")
	}
	tier := req.Ingress.ClassifyCallerTier()
	if tier == TierAUnentitled {
		return nil, GenericNotAuthorizedError("board_challenge_tier_a")
	}
	if !validBoardOutcome(req.Outcome) {
		return nil, boardInvalid("invalid_outcome", "outcome must be success or failure (no default)")
	}
	if err := ValidateBoardReportSummary(req.Summary); err != nil {
		return nil, boardInvalid("invalid_summary", err.Error())
	}
	if req.HumanReportedAt.IsZero() {
		return nil, boardInvalid("missing_human_reported_at", "human_reported_at is required")
	}
	if len(req.AttemptedCommand) == 0 || SHA256Digest(req.AttemptedCommand) != req.Selection.CommandDigest {
		return nil, boardInvalid("attempted_command_mismatch", "the attempted bytes differ from the displayed command; report the attempted occurrence instead")
	}
	reportedAt := req.HumanReportedAt.UTC().Truncate(time.Second)
	key := BoardWaitKey(req.Selection.ObligationID, req.Selection.ObligationVersion)
	var (
		out           *BoardReportChallenge
		outErr        *ProtocolError
		witnessSealed bool
	)
	err := e.runBoardTx(ctx, func(tx StoreTx, r BoardPresentationReader) error {
		now, perr := e.lockedNow()
		if perr != nil {
			outErr = perr
			return perr
		}
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		if perr := checkBoardPolicyTx(tx, policy); perr != nil {
			outErr = perr
			return perr
		}
		w, ok := tx.GetBoardWait(key)
		if !ok {
			outErr = redactForTier(tier, noVerifiableOccurrence("not_armed"), "not_armed")
			return outErr
		}
		if _, perr := verifyBoardWaitLive(ctx, tx, r, w); perr != nil {
			outErr = redactForTier(tier, perr, "stale")
			return outErr
		}
		if req.Selection != w.Selection {
			outErr = redactForTier(tier, boardStale("selection_differs"), "stale")
			return outErr
		}
		if reportedAt.After(now) {
			outErr = redactForTier(tier, boardInvalid("future_human_reported_at", "human_reported_at is in the future"), "invalid")
			return outErr
		}
		body := BoardReportBody{
			Selection: w.Selection, AttemptedCommandDigest: SHA256Digest(req.AttemptedCommand),
			PolicyGeneration: policy.Generation, Outcome: req.Outcome, Summary: req.Summary,
		}
		digest, err := body.Digest()
		if err != nil {
			outErr = boardInvalid("canonicalization_failed", err.Error())
			return outErr
		}
		id := e.nextID("chg")
		for i := 0; ; i++ {
			_, a := tx.GetBoardChallenge(id)
			_, b := tx.GetChallenge(id)
			if !a && !b && ValidateChallengeID(id) {
				break
			}
			if i > 8 {
				outErr = NewError(CodeUnavailable, map[string]any{"reason": "id_exhausted"}, "could not mint a challenge id")
				return outErr
			}
			id = e.nextID("chg")
		}
		var nb [24]byte
		if _, err := rand.Read(nb[:]); err != nil {
			outErr = NewError(CodeUnavailable, map[string]any{"reason": "entropy_unavailable"}, "no entropy for nonce")
			return outErr
		}
		issued := now.Truncate(time.Second)
		chg := &BoardReportChallenge{
			ChallengeID: id, Nonce: "brn-" + hex.EncodeToString(nb[:]), WaitKey: key,
			OperatorChannelID: req.OperatorChannelID, PolicyGeneration: policy.Generation,
			IssuedAt: issued, ExpiresAt: issued.Add(BoardReportChallengeTTL), HumanReportedAt: reportedAt,
			Body: body, BodyDigest: digest,
		}
		if _, perr := chg.SigningInput().ValidateAndBuildPreimage(); perr != nil {
			outErr = perr
			return perr
		}
		m := tx.Meta()
		tx.PutBoardChallenge(chg)
		tx.AppendAudit(AuditEntry{
			CommitPos: m.CommitPos + 1, Operation: OperationBoardReportChallenge, Actor: req.OperatorChannelID,
			ObjectID: id, Outcome: "issued", Reason: key, RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, OperationBoardReportChallenge, &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *chg
		out = &cp
		return nil
	})
	if perr := boardTxError(outErr, err); perr != nil && outErr == nil {
		return nil, perr
	}
	if perr := e.finalizeTxErr(ctx, outErr, err, witnessSealed); perr != nil {
		return nil, perr
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Commit

// CommitBoardReportRequest redeems a challenge with the operator's signature
// over the human_command_report preimage of the exact confirmed body.
type CommitBoardReportRequest struct {
	FenceTerm       uint64
	Ingress         IngressContext
	ChallengeID     string
	Body            BoardReportBody
	HumanReportedAt time.Time
	Signature       []byte
}

// CommitBoardReportResponse holds the stored record and the caller-entitled
// wire projection.
type CommitBoardReportResponse struct {
	Stored *BoardReportRecord
	Wire   any
}

// CommitBoardReport records the reported outcome of exactly one obligation
// version. It spends the nonce, resolves that obligation version as reported,
// advances the wait revision and appends one audit entry. The paired choice,
// the task status, deliveries and effect slots are untouched.
func (e *Engine) CommitBoardReport(ctx context.Context, req CommitBoardReportRequest) (*CommitBoardReportResponse, *ProtocolError) {
	if boardNotAuthorizedIngress(req.Ingress) {
		return nil, GenericNotAuthorizedError("board_report_unauthenticated")
	}
	policy, perr := e.boardPolicy(ctx)
	if perr != nil {
		return nil, perr
	}
	tier := req.Ingress.ClassifyCallerTier()
	if tier == TierAUnentitled {
		return nil, GenericNotAuthorizedError("board_report_tier_a")
	}
	if len(req.Signature) != ed25519.SignatureSize {
		return nil, GenericNotAuthorizedError("board_report_unsigned")
	}
	if !ValidateChallengeID(req.ChallengeID) || !validBoardOutcome(req.Body.Outcome) || ValidateBoardReportSummary(req.Body.Summary) != nil || req.HumanReportedAt.IsZero() {
		return nil, redactForTier(tier, boardInvalid("invalid_report", "challenge id, explicit outcome, summary and reported time are required"), "invalid_report")
	}
	var (
		resp          *CommitBoardReportResponse
		outErr        *ProtocolError
		witnessSealed bool
	)
	err := e.runBoardTx(ctx, func(tx StoreTx, r BoardPresentationReader) error {
		now, perr := e.lockedNow()
		if perr != nil {
			outErr = perr
			return perr
		}
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		if perr := checkBoardPolicyTx(tx, policy); perr != nil {
			outErr = perr
			return perr
		}
		fail := func(p *ProtocolError, reason string) error {
			outErr = redactForTier(tier, p, reason)
			return outErr
		}
		chg, ok := tx.GetBoardChallenge(req.ChallengeID)
		if !ok {
			return fail(NewError(CodeNotFound, nil, "challenge %s not found", req.ChallengeID), "not_found")
		}
		if chg.Spent {
			return fail(NewError(CodeNonceSpent, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"challenge_id":    chg.ChallengeID,
			}, "Command report challenge %s was already spent.", chg.ChallengeID), "nonce_spent")
		}
		if !IsBeforeCutoff(now, chg.ExpiresAt) {
			return fail(NewError(CodeNonceExpired, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"challenge_id":    chg.ChallengeID,
			}, "Command report challenge %s expired.", chg.ChallengeID), "nonce_expired")
		}
		if policy.Generation != chg.PolicyGeneration {
			return fail(boardStale("policy_generation_changed"), "policy_generation_changed")
		}
		channel, ok := policy.channel(chg.OperatorChannelID, now)
		if !ok {
			return fail(boardStale("channel_revoked"), "channel_revoked")
		}
		w, ok := tx.GetBoardWait(chg.WaitKey)
		if !ok {
			return fail(noVerifiableOccurrence("not_armed"), "not_armed")
		}
		occ, perr := verifyBoardWaitLive(ctx, tx, r, w)
		if perr != nil {
			return fail(perr, "stale")
		}
		if w.Selection != chg.Body.Selection {
			return fail(boardStale("selection_changed_since_challenge"), "stale")
		}
		gotDigest, err := req.Body.Digest()
		if err != nil || req.Body != chg.Body || gotDigest != chg.BodyDigest ||
			!req.HumanReportedAt.UTC().Truncate(time.Second).Equal(chg.HumanReportedAt) {
			return fail(NewError(CodeNotAuthorized, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"reason":          "operator_proof_payload_mismatch",
			}, "Report body does not match the challenge."), "operator_proof_payload_mismatch")
		}
		if chg.Body.AttemptedCommandDigest != occ.obl.CommandDigest || chg.Body.Selection.CommandDigest != occ.obl.CommandDigest {
			return fail(boardStale("command_digest_mismatch"), "stale")
		}
		preimage, perr := chg.SigningInput().ValidateAndBuildPreimage()
		if perr != nil {
			return fail(perr, "invalid_signing_preimage")
		}
		if e.verifyCalls != nil {
			e.verifyCalls.Add(1)
		}
		if !ed25519.Verify(channel.key, preimage, req.Signature) {
			return fail(newOrderedError(CodeNotAuthorized,
				"Board command report signature failed verification against the single expected signing payload.",
				detailField{Key: "operation_scope", Val: string(ScopeHumanCommandReport)},
				detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
				detailField{Key: "signature_verified", Val: false},
			), "operator_signature_verification_failed")
		}
		m := tx.Meta()
		pos := m.CommitPos + 1
		spentAt := now
		chg.Spent, chg.SpentAt = true, &spentAt
		tx.PutBoardChallenge(chg)

		obl := *occ.obl
		resolvedAt, reportedAt := now, chg.HumanReportedAt
		obl.State = ObligationResolved
		obl.ResolvedAt = &resolvedAt
		obl.HumanReportedAt = &reportedAt
		obl.ReportedOutcomeDigest = chg.BodyDigest
		obl.Reporter = &Actor{Kind: "operator", Name: channel.Principal, Attestation: Attestation{Level: AttestOperatorCapability, Via: ViaOperatorSigner}}
		tx.PutObligation(&obl)

		w.State = BoardWaitReported
		w.WaitRev++
		w.Selection.WaitRev = w.WaitRev
		w.UpdatedCommitPos = pos
		tx.PutBoardWait(w)

		rec := &BoardReportRecord{
			WaitKey: chg.WaitKey, ChallengeID: chg.ChallengeID, Body: chg.Body, BodyDigest: chg.BodyDigest,
			OperatorChannelID: channel.ChannelID, OperatorPrincipal: channel.Principal, SignerFingerprint: channel.Fingerprint,
			PolicyGeneration: chg.PolicyGeneration, SignedPayloadDigest: SHA256Digest(preimage),
			HumanReportedAt: chg.HumanReportedAt, CommittedAt: now, CommitPos: pos,
		}
		if _, dup := tx.GetBoardReport(chg.WaitKey); dup {
			return fail(NewError(CodeInvalidTransition, map[string]any{"reason": "already_reported"}, "already reported"), "already_reported")
		}
		tx.PutBoardReport(rec)
		tx.AppendAudit(AuditEntry{
			CommitPos: pos, Operation: OperationBoardReport, Actor: channel.Principal,
			ObjectID: obl.ObligationID, Outcome: string(ObligationResolved), Reason: BoardReportProfile, RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, OperationBoardReport, &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *rec
		var wire any = &cp
		if !canReceivePrivilegedProjection(tier, req.Ingress) {
			wire = MinimalCarrierAckCommandReport{
				V: ProtocolVersion, AuthorityGrade: AuthorityGradeAuthoritativeV2, OperationScope: ScopeHumanCommandReport,
				Status: "accepted", ObligationID: obl.ObligationID, ObligationVersion: obl.Version,
				ChallengeID: chg.ChallengeID, SignedPayloadDigest: rec.SignedPayloadDigest,
			}
		}
		resp = &CommitBoardReportResponse{Stored: &cp, Wire: wire}
		return nil
	})
	if perr := boardTxError(outErr, err); perr != nil && outErr == nil {
		return nil, perr
	}
	if perr := e.finalizeTxErr(ctx, outErr, err, witnessSealed); perr != nil {
		return nil, perr
	}
	return resp, nil
}

// boardArmedObligation reports whether a Board head exists for the obligation
// version. Generic command-report routes refuse such obligations.
func boardArmedObligation(tx StoreTx, obligationID string, version int) bool {
	_, ok := tx.GetBoardWait(BoardWaitKey(obligationID, version))
	return ok
}

func boardProfileRequiredError() *ProtocolError {
	return NewError(CodeNotAuthorized, map[string]any{
		"operation_scope": string(ScopeHumanCommandReport),
		"reason":          "board_report_profile_required",
	}, "This obligation is reportable only through the board-report/1 profile.")
}
