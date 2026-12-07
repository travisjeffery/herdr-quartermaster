package waitauthority

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync/atomic"
)

// PinnedOperatorKey describes one Mechanism A separate-custody operator public
// key pinned in storage-owner custody configuration for a specific scope.
type PinnedOperatorKey struct {
	OperatorChannelID    string
	Scope                CapabilityScope
	Algorithm            string // must be "ed25519"
	PublicKey            ed25519.PublicKey
	KeyFingerprintSHA256 string
	OperatorName         string
}

func (k PinnedOperatorKey) fingerprint() string {
	if k.KeyFingerprintSHA256 != "" {
		return k.KeyFingerprintSHA256
	}
	if len(k.PublicKey) > 0 {
		return SHA256Digest(k.PublicKey)
	}
	return ""
}

func (k PinnedOperatorKey) operatorName() string {
	if k.OperatorName != "" {
		return k.OperatorName
	}
	return "operator"
}

// B1SocketConfig configures one dedicated separate-UID SO_PEERCRED Unix socket
// endpoint for a single human-only operation scope.
type B1SocketConfig struct {
	Scope             CapabilityScope
	OperatorChannelID string
	SocketPath        string
	Mode              fs.FileMode // must be 0600
	OperatorName      string
}

func (s B1SocketConfig) operatorName() string {
	if s.OperatorName != "" {
		return s.OperatorName
	}
	return "operator"
}

// RemoteDeviceConfig configures one allowlisted remote Tailnet device.
// ExclusiveNonAgentEndpoint must be positively verified true for device-only
// human provenance; shared remote devices require Mechanism A cryptographic proof.
type RemoteDeviceConfig struct {
	DeviceID                  string
	OperatorName              string
	TailnetWhoisMatched       bool
	FC2SelfHostExcluded       bool
	ExclusiveNonAgentEndpoint bool
	AllowedScopes             []CapabilityScope
}

func (d RemoteDeviceConfig) operatorName() string {
	if d.OperatorName != "" {
		return d.OperatorName
	}
	return "operator"
}

func (d RemoteDeviceConfig) allowsScope(scope CapabilityScope) bool {
	if scope == ScopeHumanCommandReport {
		// Remote tap/device channels NEVER satisfy human_command_report (RAN:).
		return false
	}
	return slices.Contains(d.AllowedScopes, scope)
}

// CustodyConfig is the storage-owner separate-custody configuration for all
// three human-only operation scopes.
type CustodyConfig struct {
	MechanismAConfigured  bool
	MechanismAKeys        map[string]PinnedOperatorKey
	MechanismB1Configured bool
	ConfiguredOperatorUID uint32
	WorkerUIDs            []uint32
	B1Sockets             map[CapabilityScope]B1SocketConfig
	RemoteDevices         map[string]RemoteDeviceConfig
}

// Validate checks internal consistency of custody configuration:
//   - Disjoint Mechanism A and Mechanism B1 operator_channel_id values.
//   - Valid printable-ASCII operator_channel_id values.
//   - No remote device permitting human_command_report.
func (c CustodyConfig) Validate() error {
	mechAIDs := make(map[string]struct{}, len(c.MechanismAKeys))
	for chID, k := range c.MechanismAKeys {
		if chID == "" || chID != k.OperatorChannelID || !ValidateIdentifier(chID) {
			return fmt.Errorf("invalid Mechanism A operator_channel_id %q", chID)
		}
		if k.Algorithm != "" && k.Algorithm != "ed25519" {
			return fmt.Errorf("unsupported Mechanism A algorithm %q", k.Algorithm)
		}
		if len(k.PublicKey) != ed25519.PublicKeySize {
			return fmt.Errorf("Mechanism A key %q has invalid Ed25519 public key length %d", chID, len(k.PublicKey))
		}
		mechAIDs[chID] = struct{}{}
	}
	b1IDs := make(map[string]struct{}, len(c.B1Sockets))
	for scope, sock := range c.B1Sockets {
		if sock.Scope != scope {
			return fmt.Errorf("B1 socket map scope %q != config scope %q", scope, sock.Scope)
		}
		if !ValidateIdentifier(sock.OperatorChannelID) {
			return fmt.Errorf("invalid B1 operator_channel_id %q", sock.OperatorChannelID)
		}
		if _, dup := mechAIDs[sock.OperatorChannelID]; dup {
			return fmt.Errorf("Mechanism A and Mechanism B1 share operator_channel_id %q (must be disjoint)", sock.OperatorChannelID)
		}
		if _, dup := b1IDs[sock.OperatorChannelID]; dup {
			return fmt.Errorf("duplicate B1 operator_channel_id %q across scopes", sock.OperatorChannelID)
		}
		b1IDs[sock.OperatorChannelID] = struct{}{}
	}
	for devID, dev := range c.RemoteDevices {
		if devID == "" || devID != dev.DeviceID {
			return fmt.Errorf("remote device key %q mismatch", devID)
		}
		if slices.Contains(dev.AllowedScopes, ScopeHumanCommandReport) {
			return fmt.Errorf("remote device %q cannot enable human_command_report", devID)
		}
	}
	return nil
}

// HasDistinctOperatorUID reports whether B1 has a valid operator UID strictly
// disjoint from all worker UIDs.
func (c CustodyConfig) HasDistinctOperatorUID() bool {
	if !c.MechanismB1Configured {
		return false
	}
	return !slices.Contains(c.WorkerUIDs, c.ConfiguredOperatorUID)
}

// IsProvisionedForScope reports whether at least one valid separate-custody
// provenance mechanism is provisioned for scope.
func (c CustodyConfig) IsProvisionedForScope(scope CapabilityScope) bool {
	if c.MechanismAConfigured {
		for _, k := range c.MechanismAKeys {
			if k.Scope == scope && len(k.PublicKey) == ed25519.PublicKeySize {
				return true
			}
		}
	}
	if c.HasDistinctOperatorUID() {
		if sock, ok := c.B1Sockets[scope]; ok && sock.Mode == 0o600 && ValidateIdentifier(sock.OperatorChannelID) {
			return true
		}
	}
	if scope != ScopeHumanCommandReport {
		for _, dev := range c.RemoteDevices {
			if dev.TailnetWhoisMatched && dev.FC2SelfHostExcluded && dev.ExclusiveNonAgentEndpoint && dev.allowsScope(scope) {
				return true
			}
		}
	}
	return false
}

// IngressContext carries ONLY server-derived transport authentication and
// endpoint metadata. Caller-supplied actor/by/peer_uid fields are ignored.
type IngressContext struct {
	Authenticated              bool
	PrincipalID                string
	LookupEntitled             bool
	OperatorDiagnosticEntitled bool
	HasRichReadGrant           bool
	TransportRelayed           bool

	IngressMechanism  ChannelMechanism
	OperatorChannelID string

	// Direct Unix socket metadata populated from the accepted listener + kernel SO_PEERCRED.
	SocketScope       CapabilityScope
	SocketMode        fs.FileMode
	HasKernelPeerCred bool
	KernelPeerUID     uint32

	// LocalWorkerClaim marks a same-UID non-exec local worker or CLI claim.
	LocalWorkerClaim bool

	// Remote Tailnet device metadata populated from server whois + FC-2 check.
	RemoteDeviceID            string
	RemoteTailnetWhoisMatched bool
	RemoteFC2SelfHostExcluded bool

	// CallerAssertedPeerUID is ignored for authorization and tracked only to
	// confirm caller-forged claims never gain authority.
	CallerAssertedPeerUID *uint32
	CallerAssertedActor   string
}

// OperatorProof carries a Mechanism A Ed25519 proof submitted over an ingress.
type OperatorProof struct {
	OperatorChannelID string
	Algorithm         string
	Signature         []byte
	// ClaimedScope optionally identifies the key's scope if the caller submitted
	// a cross-scope key/proof (server always verifies against pinned key scope).
	ClaimedScope CapabilityScope
}

// ClassifyCallerTier enforces the strict three-tier caller separation model.
// Carrying an operator-signed proof NEVER promotes Tier (b) to Tier (c) and
// NEVER implies HasRichReadGrant.
func (in IngressContext) ClassifyCallerTier() CallerTier {
	if !in.Authenticated || !in.LookupEntitled || in.LocalWorkerClaim {
		return TierAUnentitled
	}
	if in.OperatorDiagnosticEntitled {
		return TierCEntitledOperator
	}
	return TierBSignedCarrier
}

// CanReceivePrivilegedProjection reports whether this caller may receive the
// full stored / privileged-operator success envelope instead of the closed
// minimal Tier (b) signed-only carrier acknowledgment.
func (in IngressContext) CanReceivePrivilegedProjection() bool {
	return canReceivePrivilegedProjection(in.ClassifyCallerTier(), in)
}

// canReceivePrivilegedProjection evaluates wire projection entitlement against
// the effective post-custody caller tier so shared remote devices downgraded to
// Tier (b) never inherit privileged Tier (c) wire projections.
func canReceivePrivilegedProjection(tier CallerTier, in IngressContext) bool {
	if tier == TierCEntitledOperator {
		return true
	}
	return tier == TierBSignedCarrier && in.HasRichReadGrant
}

// Canonical signing input types for all three human-only operation scopes.

// HumanChoiceSigningInput carries the exact 20 members bound by a human_choice
// Mechanism A signature.
type HumanChoiceSigningInput struct {
	AuthDigest           string
	BeadID               string
	BeadIncarnation      int64
	ChallengeID          string
	ChoiceTag            string // "option" | "option_with_comment" | "free_text" | "none"
	CommentDigest        *string
	CommentPresent       bool
	ConfirmNonce         string
	DecisionID           string
	Disposition          string // "answer" | "workflow_approve" | "supersede" | "withdraw"
	ExpiresAt            string
	HistoryLineage       string
	InstallationID       string
	IssuedAt             string
	OperatorChannelID    string
	OptionIDOrTextDigest *string
	ReasonDigest         *string
	Rev                  int64
	SuccessorTermsDigest *string
	TargetRef            string
}

// ValidateAndBuildPreimage validates every printable-ASCII identifier grammar
// and field invariant BEFORE producing canonical_signing_bytes("human_choice", obj).
func (in HumanChoiceSigningInput) ValidateAndBuildPreimage() ([]byte, *ProtocolError) {
	if !ValidateSHA256Digest(in.AuthDigest) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "auth_digest must match ^sha256:[0-9a-f]{64}$")
	}
	if !ValidateIdentifier(in.BeadID) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "bead_id violates printable-ASCII grammar")
	}
	if in.BeadIncarnation < 1 {
		return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "bead_incarnation must be >= 1")
	}
	if !ValidateChallengeID(in.ChallengeID) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "challenge_id must match ^chg-[0-9a-f]{12}$")
	}
	if !ValidateNonce(in.ConfirmNonce) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "confirm_nonce violates printable-ASCII grammar")
	}
	if !ValidateDecisionID(in.DecisionID) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "decision_id must match ^dec-[0-9a-f]{12}$")
	}
	if !ValidateIdentifier(in.HistoryLineage) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "history_lineage violates printable-ASCII grammar")
	}
	if !ValidateIdentifier(in.InstallationID) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "installation_id violates printable-ASCII grammar")
	}
	if !ValidateIdentifier(in.OperatorChannelID) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "operator_channel_id violates printable-ASCII grammar")
	}
	if in.Rev < 1 {
		return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "rev must be >= 1")
	}
	if !ValidateTargetRef(in.TargetRef) {
		return nil, invalidIdentifierErr(ScopeHumanChoice, "target_ref violates printable-ASCII grammar")
	}
	if _, err := ParseRFC3339UTC(in.IssuedAt); err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_timestamp", err.Error())
	}
	if _, err := ParseRFC3339UTC(in.ExpiresAt); err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_timestamp", err.Error())
	}

	switch in.Disposition {
	case "answer", "workflow_approve":
		if in.SuccessorTermsDigest != nil || in.ReasonDigest != nil {
			return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "answer/workflow_approve must have null successor_terms_digest and reason_digest")
		}
		switch in.ChoiceTag {
		case "option":
			if in.OptionIDOrTextDigest == nil || !ValidateOptionID(*in.OptionIDOrTextDigest) {
				return nil, invalidIdentifierErr(ScopeHumanChoice, "option choice requires valid option_id")
			}
			if in.CommentPresent || in.CommentDigest != nil {
				return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "option choice requires comment_present=false and comment_digest=null")
			}
		case "option_with_comment":
			if in.OptionIDOrTextDigest == nil || !ValidateOptionID(*in.OptionIDOrTextDigest) {
				return nil, invalidIdentifierErr(ScopeHumanChoice, "option_with_comment requires valid option_id")
			}
			if !in.CommentPresent || in.CommentDigest == nil || !ValidateSHA256Digest(*in.CommentDigest) {
				return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "option_with_comment requires comment_present=true and valid comment_digest")
			}
		case "free_text":
			if in.OptionIDOrTextDigest == nil || !ValidateSHA256Digest(*in.OptionIDOrTextDigest) {
				return nil, invalidIdentifierErr(ScopeHumanChoice, "free_text requires sha256 option_id_or_text_digest")
			}
			if in.CommentPresent || in.CommentDigest != nil {
				return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "free_text requires comment_present=false and comment_digest=null")
			}
		default:
			return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", fmt.Sprintf("invalid choice_tag %q for %s", in.ChoiceTag, in.Disposition))
		}
	case "supersede":
		if in.ChoiceTag != "none" || in.OptionIDOrTextDigest != nil || in.CommentPresent || in.CommentDigest != nil {
			return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "supersede requires choice_tag=none and null option/comment fields")
		}
		if in.SuccessorTermsDigest == nil || !ValidateSHA256Digest(*in.SuccessorTermsDigest) {
			return nil, invalidIdentifierErr(ScopeHumanChoice, "supersede requires valid successor_terms_digest")
		}
		if in.ReasonDigest == nil || !ValidateSHA256Digest(*in.ReasonDigest) {
			return nil, invalidIdentifierErr(ScopeHumanChoice, "supersede requires valid reason_digest")
		}
	case "withdraw":
		if in.ChoiceTag != "none" || in.OptionIDOrTextDigest != nil || in.CommentPresent || in.CommentDigest != nil || in.SuccessorTermsDigest != nil {
			return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", "withdraw requires choice_tag=none and null option/comment/successor_terms fields")
		}
		if in.ReasonDigest == nil || !ValidateSHA256Digest(*in.ReasonDigest) {
			return nil, invalidIdentifierErr(ScopeHumanChoice, "withdraw requires valid reason_digest")
		}
	default:
		return nil, invalidRequestScopeErr(ScopeHumanChoice, "invalid_schema", fmt.Sprintf("invalid disposition %q", in.Disposition))
	}

	obj := map[string]any{
		"auth_digest":              in.AuthDigest,
		"bead_id":                  in.BeadID,
		"bead_incarnation":         in.BeadIncarnation,
		"challenge_id":             in.ChallengeID,
		"choice_tag":               in.ChoiceTag,
		"comment_digest":           nullableString(in.CommentDigest),
		"comment_present":          in.CommentPresent,
		"confirm_nonce":            in.ConfirmNonce,
		"decision_id":              in.DecisionID,
		"disposition":              in.Disposition,
		"expires_at":               in.ExpiresAt,
		"history_lineage":          in.HistoryLineage,
		"installation_id":          in.InstallationID,
		"issued_at":                in.IssuedAt,
		"operator_channel_id":      in.OperatorChannelID,
		"option_id_or_text_digest": nullableString(in.OptionIDOrTextDigest),
		"reason_digest":            nullableString(in.ReasonDigest),
		"rev":                      in.Rev,
		"successor_terms_digest":   nullableString(in.SuccessorTermsDigest),
		"target_ref":               in.TargetRef,
	}
	preimage, err := CanonicalSigningBytes(ScopeHumanChoice, obj)
	if err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanChoice, "canonicalization_failed", err.Error())
	}
	return preimage, nil
}

// PrepareAndSignSupersede implements the Mechanism A operator signer side for
// supersede: preserves received_manifest_bytes, strictly parses and validates
// decision_terms_v1, asserts exact raw-byte equality against canonical_json_utf8,
// checks cap > challenge.issued_at before signing, validates all human_choice
// ASCII identifiers (rejecting U+2028/U+2029 in operator_channel_id before signing),
// and signs the exact canonical_signing_bytes with Ed25519.
func PrepareAndSignSupersede(
	priv ed25519.PrivateKey,
	receivedManifestBytes []byte,
	reasonText string,
	in HumanChoiceSigningInput,
) (preimage []byte, sig []byte, manifestDigest string, perr *ProtocolError) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, nil, "", invalidRequestScopeErr(ScopeHumanChoice, "invalid_signing_key", "invalid Ed25519 private key length")
	}
	manifest, canonBytes, perr := ParseAndValidateDecisionTermsV1(receivedManifestBytes)
	if perr != nil {
		return nil, nil, "", perr
	}
	if !bytes.Equal(receivedManifestBytes, canonBytes) {
		return nil, nil, "", invalidRequestScopeErr(ScopeHumanChoice, "non_canonical_manifest_bytes", "operator signer refuses non-canonical successor_terms_manifest octets before signing")
	}
	issuedAt, err := ParseRFC3339UTC(in.IssuedAt)
	if err != nil {
		return nil, nil, "", invalidRequestScopeErr(ScopeHumanChoice, "invalid_timestamp", err.Error())
	}
	if manifest.Deadlines.AbsoluteUseUntilCap != nil {
		capTime, err := ParseRFC3339UTC(*manifest.Deadlines.AbsoluteUseUntilCap)
		if err != nil {
			return nil, nil, "", invalidRequestScopeErr(ScopeHumanChoice, "invalid_timestamp", err.Error())
		}
		if !capTime.After(issuedAt) {
			return nil, nil, "", invalidRequestScopeErr(ScopeHumanChoice, "absolute_use_until_cap_not_after_issued_at", "operator signer refuses absolute_use_until_cap <= challenge.issued_at before signing")
		}
	}
	if err := ValidateUTF8ScalarString(reasonText); err != nil {
		return nil, nil, "", invalidRequestScopeErr(ScopeHumanChoice, "invalid_utf8", err.Error())
	}
	manifestDigest = SHA256Digest(receivedManifestBytes)
	reasonDigest := SHA256Digest([]byte(reasonText))
	in.Disposition = "supersede"
	in.ChoiceTag = "none"
	in.OptionIDOrTextDigest = nil
	in.CommentPresent = false
	in.CommentDigest = nil
	in.SuccessorTermsDigest = &manifestDigest
	in.ReasonDigest = &reasonDigest

	preimage, perr = in.ValidateAndBuildPreimage()
	if perr != nil {
		return nil, nil, "", perr
	}
	sig = ed25519.Sign(priv, preimage)
	return preimage, sig, manifestDigest, nil
}

// HumanCommandReportSigningInput carries the exact 15 members bound by a
// human_command_report Mechanism A signature.
type HumanCommandReportSigningInput struct {
	BeadID                string
	BeadIncarnation       int64
	ChallengeID           string
	CommandDigest         string
	ConfirmNonce          string
	Disposition           string // "resolved" | "abandoned"
	ExpiresAt             string
	HistoryLineage        string
	HumanReportedAt       string
	InstallationID        string
	IssuedAt              string
	ObligationID          string
	ObligationVersion     int64
	OperatorChannelID     string
	ReportedOutcomeDigest string
}

// ValidateAndBuildPreimage validates all ASCII identifier grammars and builds
// canonical_signing_bytes("human_command_report", obj).
func (in HumanCommandReportSigningInput) ValidateAndBuildPreimage() ([]byte, *ProtocolError) {
	if !ValidateIdentifier(in.BeadID) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "bead_id violates printable-ASCII grammar")
	}
	if in.BeadIncarnation < 1 {
		return nil, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_schema", "bead_incarnation must be >= 1")
	}
	if !ValidateChallengeID(in.ChallengeID) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "challenge_id must match ^chg-[0-9a-f]{12}$")
	}
	if !ValidateSHA256Digest(in.CommandDigest) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "command_digest must match ^sha256:[0-9a-f]{64}$")
	}
	if !ValidateNonce(in.ConfirmNonce) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "confirm_nonce violates printable-ASCII grammar")
	}
	switch in.Disposition {
	case "resolved", "abandoned":
	default:
		return nil, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_schema", fmt.Sprintf("invalid disposition %q", in.Disposition))
	}
	if _, err := ParseRFC3339UTC(in.ExpiresAt); err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_timestamp", err.Error())
	}
	if !ValidateIdentifier(in.HistoryLineage) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "history_lineage violates printable-ASCII grammar")
	}
	if _, err := ParseRFC3339UTC(in.HumanReportedAt); err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_timestamp", err.Error())
	}
	if !ValidateIdentifier(in.InstallationID) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "installation_id violates printable-ASCII grammar")
	}
	if _, err := ParseRFC3339UTC(in.IssuedAt); err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_timestamp", err.Error())
	}
	if !ValidateObligationID(in.ObligationID) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "obligation_id must match ^obl-[0-9a-f]{12}$")
	}
	if in.ObligationVersion < 1 {
		return nil, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_schema", "obligation_version must be >= 1")
	}
	if !ValidateIdentifier(in.OperatorChannelID) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "operator_channel_id violates printable-ASCII grammar")
	}
	if !ValidateSHA256Digest(in.ReportedOutcomeDigest) {
		return nil, invalidIdentifierErr(ScopeHumanCommandReport, "reported_outcome_digest must match ^sha256:[0-9a-f]{64}$")
	}

	obj := map[string]any{
		"bead_id":                 in.BeadID,
		"bead_incarnation":        in.BeadIncarnation,
		"challenge_id":            in.ChallengeID,
		"command_digest":          in.CommandDigest,
		"confirm_nonce":           in.ConfirmNonce,
		"disposition":             in.Disposition,
		"expires_at":              in.ExpiresAt,
		"history_lineage":         in.HistoryLineage,
		"human_reported_at":       in.HumanReportedAt,
		"installation_id":         in.InstallationID,
		"issued_at":               in.IssuedAt,
		"obligation_id":           in.ObligationID,
		"obligation_version":      in.ObligationVersion,
		"operator_channel_id":     in.OperatorChannelID,
		"reported_outcome_digest": in.ReportedOutcomeDigest,
	}
	preimage, err := CanonicalSigningBytes(ScopeHumanCommandReport, obj)
	if err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanCommandReport, "canonicalization_failed", err.Error())
	}
	return preimage, nil
}

// HumanEvalSigningInput carries the exact 14 members bound by a human_eval
// Mechanism A signature.
type HumanEvalSigningInput struct {
	BeadID                          string
	BeadIncarnation                 int64
	CriteriaDigest                  string
	CriteriaRev                     int64
	EvalChallengeID                 string
	EvalNonce                       string
	EvaluatedDeliverableDigest      string
	EvaluatedEvidenceBundleDigest   string
	ExpiresAt                       string
	HistoryLineage                  string
	InstallationID                  string
	IssuedAt                        string
	OperatorChannelID               string
	PriorFailuresAcknowledgedDigest string
}

// ComputePriorFailuresAcknowledgedDigest validates each verdict_id against the
// ASCII grammar, sorts ascending and deduplicates, encodes via canonical_json_utf8,
// and returns "sha256:<64hex>".
func ComputePriorFailuresAcknowledgedDigest(verdictIDs []string) (string, []string, *ProtocolError) {
	norm := make([]string, 0, len(verdictIDs))
	for _, vid := range verdictIDs {
		if !ValidateVerdictID(vid) {
			return "", nil, invalidIdentifierErr(ScopeHumanEval, fmt.Sprintf("verdict_id %q violates printable-ASCII grammar", vid))
		}
		norm = append(norm, vid)
	}
	slices.Sort(norm)
	norm = slices.Compact(norm)
	canon, err := CanonicalJSONUTF8(norm)
	if err != nil {
		return "", nil, invalidRequestScopeErr(ScopeHumanEval, "canonicalization_failed", err.Error())
	}
	return SHA256Digest(canon), norm, nil
}

// ValidateAndBuildPreimage validates all ASCII identifier grammars and builds
// canonical_signing_bytes("human_eval", obj).
func (in HumanEvalSigningInput) ValidateAndBuildPreimage() ([]byte, *ProtocolError) {
	if !ValidateIdentifier(in.BeadID) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "bead_id violates printable-ASCII grammar")
	}
	if in.BeadIncarnation < 1 {
		return nil, invalidRequestScopeErr(ScopeHumanEval, "invalid_schema", "bead_incarnation must be >= 1")
	}
	if !ValidateSHA256Digest(in.CriteriaDigest) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "criteria_digest must match ^sha256:[0-9a-f]{64}$")
	}
	if in.CriteriaRev < 1 {
		return nil, invalidRequestScopeErr(ScopeHumanEval, "invalid_schema", "criteria_rev must be >= 1")
	}
	if !ValidateChallengeID(in.EvalChallengeID) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "eval_challenge_id must match ^chg-[0-9a-f]{12}$")
	}
	if !ValidateNonce(in.EvalNonce) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "eval_nonce violates printable-ASCII grammar")
	}
	if !ValidateSHA256Digest(in.EvaluatedDeliverableDigest) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "evaluated_deliverable_digest must match ^sha256:[0-9a-f]{64}$")
	}
	if !ValidateSHA256Digest(in.EvaluatedEvidenceBundleDigest) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "evaluated_evidence_bundle_digest must match ^sha256:[0-9a-f]{64}$")
	}
	if _, err := ParseRFC3339UTC(in.ExpiresAt); err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanEval, "invalid_timestamp", err.Error())
	}
	if !ValidateIdentifier(in.HistoryLineage) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "history_lineage violates printable-ASCII grammar")
	}
	if !ValidateIdentifier(in.InstallationID) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "installation_id violates printable-ASCII grammar")
	}
	if _, err := ParseRFC3339UTC(in.IssuedAt); err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanEval, "invalid_timestamp", err.Error())
	}
	if !ValidateIdentifier(in.OperatorChannelID) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "operator_channel_id violates printable-ASCII grammar")
	}
	if !ValidateSHA256Digest(in.PriorFailuresAcknowledgedDigest) {
		return nil, invalidIdentifierErr(ScopeHumanEval, "prior_failures_acknowledged_digest must match ^sha256:[0-9a-f]{64}$")
	}

	obj := map[string]any{
		"bead_id":                            in.BeadID,
		"bead_incarnation":                   in.BeadIncarnation,
		"criteria_digest":                    in.CriteriaDigest,
		"criteria_rev":                       in.CriteriaRev,
		"eval_challenge_id":                  in.EvalChallengeID,
		"eval_nonce":                         in.EvalNonce,
		"evaluated_deliverable_digest":       in.EvaluatedDeliverableDigest,
		"evaluated_evidence_bundle_digest":   in.EvaluatedEvidenceBundleDigest,
		"expires_at":                         in.ExpiresAt,
		"history_lineage":                    in.HistoryLineage,
		"installation_id":                    in.InstallationID,
		"issued_at":                          in.IssuedAt,
		"operator_channel_id":                in.OperatorChannelID,
		"prior_failures_acknowledged_digest": in.PriorFailuresAcknowledgedDigest,
	}
	preimage, err := CanonicalSigningBytes(ScopeHumanEval, obj)
	if err != nil {
		return nil, invalidRequestScopeErr(ScopeHumanEval, "canonicalization_failed", err.Error())
	}
	return preimage, nil
}

// VerifyEd25519 verifies a raw 64-byte Ed25519 signature directly over raw
// canonical_signing_bytes (never pre-hashed) and increments counter if non-nil.
func VerifyEd25519(pub ed25519.PublicKey, canonicalPreimage, sig []byte, counter *atomic.Int64) bool {
	if counter != nil {
		counter.Add(1)
	}
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, canonicalPreimage, sig)
}

func nullableString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func invalidIdentifierErr(scope CapabilityScope, msg string) *ProtocolError {
	return invalidRequestScopeErr(scope, "invalid_identifier_alphabet", msg)
}

func invalidRequestScopeErr(scope CapabilityScope, reason, msg string) *ProtocolError {
	return newOrderedError(
		CodeInvalidRequest,
		msg,
		detailField{Key: "operation_scope", Val: string(scope)},
		detailField{Key: "reason", Val: reason},
		detailField{Key: "challenge_minted", Val: false},
		detailField{Key: "successor_created", Val: false},
	)
}

// ErrUnprovisionedCustody is a helper sentinel for custody config errors.
var ErrUnprovisionedCustody = errors.New("separate-custody operator capability not provisioned")
