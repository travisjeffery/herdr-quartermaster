package waitauthority

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// DecisionTermsV1 is the exact closed 23-member canonical manifest schema for
// decision presentations and supersede successor terms.
type DecisionTermsV1 struct {
	SchemaVersion        int64              `json:"schema_version"`
	ManifestKind         string             `json:"manifest_kind"`
	InstallationID       string             `json:"installation_id"`
	HistoryLineage       string             `json:"history_lineage"`
	BeadID               string             `json:"bead_id"`
	BeadIncarnation      int64              `json:"bead_incarnation"`
	SupersedesDecisionID string             `json:"supersedes_decision_id"`
	SupersedesRev        int64              `json:"supersedes_rev"`
	SuccessorDecisionID  string             `json:"successor_decision_id"`
	SuccessorRev         int64              `json:"successor_rev"`
	QuestionKind         string             `json:"question_kind"`
	Text                 string             `json:"text"`
	AllowedTextMode      string             `json:"allowed_text_mode"`
	OrderIsPriority      bool               `json:"order_is_priority"`
	Options              []DecisionOptionV1 `json:"options"`
	Recommendation       *RecommendationV1  `json:"recommendation"`
	Reasons              []string           `json:"reasons"`
	ActorBinding         ActorBindingV1     `json:"actor_binding"`
	TargetBinding        TargetBindingV1    `json:"target_binding"`
	ClassAndCounts       ClassAndCountsV1   `json:"class_and_counts"`
	Deadlines            DeadlinesV1        `json:"deadlines"`
	Policy               PolicyV1           `json:"policy"`
	ObligationBindings   []string           `json:"obligation_bindings"`
}

type DecisionOptionV1 struct {
	OptionID      string   `json:"option_id"`
	Ordinal       int64    `json:"ordinal"`
	Label         string   `json:"label"`
	Description   string   `json:"description"`
	ActionKind    string   `json:"action_kind"`
	ActionClass   int64    `json:"action_class"`
	EffectSlotIDs []string `json:"effect_slot_ids"`
}

type RecommendationV1 struct {
	OptionID  string `json:"option_id"`
	Rationale string `json:"rationale"`
}

type ActorBindingV1 struct {
	OwnerActor   string  `json:"owner_actor"`
	ChannelScope string  `json:"channel_scope"`
	RecipientID  *string `json:"recipient_id"`
}

type TargetBindingV1 struct {
	TargetKind           string  `json:"target_kind"`
	TargetRef            string  `json:"target_ref"`
	TargetAttempt        int64   `json:"target_attempt"`
	TargetHeadSHA        *string `json:"target_head_sha"`
	EffectManifestDigest *string `json:"effect_manifest_digest"`
	CheckedPreviewDigest *string `json:"checked_preview_digest"`
}

type ClassAndCountsV1 struct {
	StatedClass        int64 `json:"stated_class"`
	ComputedFloorClass int64 `json:"computed_floor_class"`
	OptionCount        int64 `json:"option_count"`
	EffectSlotCount    int64 `json:"effect_slot_count"`
}

type DeadlinesV1 struct {
	AnswerBy            *string `json:"answer_by"`
	UseTTLSeconds       *int64  `json:"use_ttl_seconds"`
	AbsoluteUseUntilCap *string `json:"absolute_use_until_cap"`
}

type PolicyV1 struct {
	PolicyDigest         string `json:"policy_digest"`
	AutonomyLevelCeiling int64  `json:"autonomy_level_ceiling"`
	HumanOnly            bool   `json:"human_only"`
	Critical             bool   `json:"critical"`
}

var decisionTermsV1RequiredKeys = []string{
	"schema_version",
	"manifest_kind",
	"installation_id",
	"history_lineage",
	"bead_id",
	"bead_incarnation",
	"supersedes_decision_id",
	"supersedes_rev",
	"successor_decision_id",
	"successor_rev",
	"question_kind",
	"text",
	"allowed_text_mode",
	"order_is_priority",
	"options",
	"recommendation",
	"reasons",
	"actor_binding",
	"target_binding",
	"class_and_counts",
	"deadlines",
	"policy",
	"obligation_bindings",
}

// ParseAndValidateDecisionTermsV1 strictly parses raw JSON bytes into a closed
// 23-member DecisionTermsV1, validates ONLY purely request-only structural and
// schema invariants, and returns the parsed struct together with its exact
// canonical_json_utf8 encoding.
//
// IMPORTANT: This function intentionally NEVER checks absolute_use_until_cap
// against issued_at or current wall-clock time. That clock comparison is
// phase-specific (issuance clock at challenge issuance; stored challenge.issued_at
// strictly post-lookup and post-frozen-equality at commit).
func ParseAndValidateDecisionTermsV1(raw []byte) (*DecisionTermsV1, []byte, *ProtocolError) {
	parsed, err := StrictParseJSON(raw)
	if err != nil {
		return nil, nil, newRequestOnlyInvalidError("malformed_json", fmt.Sprintf("decision_terms_v1 parse failed: %v", err))
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "decision_terms_v1 root must be a JSON object")
	}
	if perr := requireExactKeys(obj, decisionTermsV1RequiredKeys, "decision_terms_v1"); perr != nil {
		return nil, nil, perr
	}

	m := &DecisionTermsV1{}

	var perr *ProtocolError
	if m.SchemaVersion, perr = reqInt(obj, "schema_version"); perr != nil {
		return nil, nil, perr
	}
	if m.SchemaVersion != 1 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "schema_version must be 1")
	}
	if m.ManifestKind, perr = reqString(obj, "manifest_kind"); perr != nil {
		return nil, nil, perr
	}
	if m.ManifestKind != "decision_terms_v1" {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "manifest_kind must be decision_terms_v1")
	}
	if m.InstallationID, perr = reqString(obj, "installation_id"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateIdentifier(m.InstallationID) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "installation_id violates printable-ASCII grammar")
	}
	if m.HistoryLineage, perr = reqString(obj, "history_lineage"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateIdentifier(m.HistoryLineage) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "history_lineage violates printable-ASCII grammar")
	}
	if m.BeadID, perr = reqString(obj, "bead_id"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateIdentifier(m.BeadID) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "bead_id violates printable-ASCII grammar")
	}
	if m.BeadIncarnation, perr = reqInt(obj, "bead_incarnation"); perr != nil {
		return nil, nil, perr
	}
	if m.BeadIncarnation < 1 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "bead_incarnation must be >= 1")
	}
	if m.SupersedesDecisionID, perr = reqString(obj, "supersedes_decision_id"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateDecisionID(m.SupersedesDecisionID) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "supersedes_decision_id must match ^dec-[0-9a-f]{12}$")
	}
	if m.SupersedesRev, perr = reqInt(obj, "supersedes_rev"); perr != nil {
		return nil, nil, perr
	}
	if m.SupersedesRev < 1 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "supersedes_rev must be >= 1")
	}
	if m.SuccessorDecisionID, perr = reqString(obj, "successor_decision_id"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateDecisionID(m.SuccessorDecisionID) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "successor_decision_id must match ^dec-[0-9a-f]{12}$")
	}
	if m.SuccessorRev, perr = reqInt(obj, "successor_rev"); perr != nil {
		return nil, nil, perr
	}
	if m.SuccessorRev < 1 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "successor_rev must be >= 1")
	}
	sameDecision := m.SuccessorDecisionID == m.SupersedesDecisionID
	if sameDecision && m.SuccessorRev != m.SupersedesRev+1 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "in-place supersede must advance successor_rev by 1")
	}
	if !sameDecision && m.SuccessorRev != 1 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "linked new successor decision must start at successor_rev 1")
	}

	if m.QuestionKind, perr = reqString(obj, "question_kind"); perr != nil {
		return nil, nil, perr
	}
	switch m.QuestionKind {
	case "decision", "execution_approval", "workflow_gate", "operator_override":
	default:
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("invalid question_kind %q", m.QuestionKind))
	}
	if m.Text, perr = reqString(obj, "text"); perr != nil {
		return nil, nil, perr
	}
	if m.AllowedTextMode, perr = reqString(obj, "allowed_text_mode"); perr != nil {
		return nil, nil, perr
	}
	switch m.AllowedTextMode {
	case "none", "comment_only", "free_text_only", "option_or_free_text":
	default:
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("invalid allowed_text_mode %q", m.AllowedTextMode))
	}
	if m.OrderIsPriority, perr = reqBool(obj, "order_is_priority"); perr != nil {
		return nil, nil, perr
	}

	// Parse options[] (closed 7-member objects).
	optsRaw, ok := obj["options"].([]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "options must be an array")
	}
	if len(optsRaw) == 0 && m.AllowedTextMode != "free_text_only" {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "options may be empty only when allowed_text_mode is free_text_only")
	}
	seenOptIDs := make(map[string]struct{}, len(optsRaw))
	var declaredEffectSlots int64
	m.Options = make([]DecisionOptionV1, 0, len(optsRaw))
	for idx, item := range optsRaw {
		oObj, ok := item.(map[string]any)
		if !ok {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "each option must be an object")
		}
		if perr := requireExactKeys(oObj, []string{
			"option_id", "ordinal", "label", "description", "action_kind", "action_class", "effect_slot_ids",
		}, "options[]"); perr != nil {
			return nil, nil, perr
		}
		var opt DecisionOptionV1
		if opt.OptionID, perr = reqString(oObj, "option_id"); perr != nil {
			return nil, nil, perr
		}
		if !ValidateOptionID(opt.OptionID) {
			return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "option_id violates printable-ASCII grammar")
		}
		if _, dup := seenOptIDs[opt.OptionID]; dup {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("duplicate option_id %q", opt.OptionID))
		}
		seenOptIDs[opt.OptionID] = struct{}{}
		if opt.Ordinal, perr = reqInt(oObj, "ordinal"); perr != nil {
			return nil, nil, perr
		}
		if opt.Ordinal != int64(idx+1) {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("option ordinal %d does not match position %d", opt.Ordinal, idx+1))
		}
		if opt.Label, perr = reqString(oObj, "label"); perr != nil {
			return nil, nil, perr
		}
		if opt.Label == "" {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "option label must be non-empty")
		}
		if opt.Description, perr = reqString(oObj, "description"); perr != nil {
			return nil, nil, perr
		}
		if opt.ActionKind, perr = reqString(oObj, "action_kind"); perr != nil {
			return nil, nil, perr
		}
		switch opt.ActionKind {
		case "proceed", "hold", "abort", "merge", "dispatch", "custom_inert":
		case "close":
			return nil, nil, newRequestOnlyInvalidError("delegated_close_option_forbidden", "delegated close options are forbidden in decision_terms_v1")
		default:
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("invalid option action_kind %q", opt.ActionKind))
		}
		if opt.ActionClass, perr = reqInt(oObj, "action_class"); perr != nil {
			return nil, nil, perr
		}
		if opt.ActionClass < 0 || opt.ActionClass > 9 {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "option action_class must be in 0..9")
		}
		slotsRaw, ok := oObj["effect_slot_ids"].([]any)
		if !ok {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "effect_slot_ids must be an array")
		}
		opt.EffectSlotIDs = make([]string, 0, len(slotsRaw))
		for _, sItem := range slotsRaw {
			sid, ok := sItem.(string)
			if !ok || !ValidateSlotID(sid) {
				return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "effect_slot_ids entry violates printable-ASCII grammar")
			}
			opt.EffectSlotIDs = append(opt.EffectSlotIDs, sid)
		}
		if !isSortedUnique(opt.EffectSlotIDs) {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "effect_slot_ids must be sorted ascending and unique")
		}
		declaredEffectSlots += int64(len(opt.EffectSlotIDs))
		m.Options = append(m.Options, opt)
	}

	// Parse recommendation (null or closed 2-member).
	if obj["recommendation"] != nil {
		recObj, ok := obj["recommendation"].(map[string]any)
		if !ok {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "recommendation must be null or object")
		}
		if perr := requireExactKeys(recObj, []string{"option_id", "rationale"}, "recommendation"); perr != nil {
			return nil, nil, perr
		}
		rec := &RecommendationV1{}
		if rec.OptionID, perr = reqString(recObj, "option_id"); perr != nil {
			return nil, nil, perr
		}
		if _, ok := seenOptIDs[rec.OptionID]; !ok {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("recommendation option_id %q does not match any option", rec.OptionID))
		}
		if rec.Rationale, perr = reqString(recObj, "rationale"); perr != nil {
			return nil, nil, perr
		}
		if rec.Rationale == "" {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "recommendation rationale must be non-empty")
		}
		m.Recommendation = rec
	}

	// Parse reasons.
	reasonsRaw, ok := obj["reasons"].([]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "reasons must be an array")
	}
	m.Reasons = make([]string, 0, len(reasonsRaw))
	for _, rItem := range reasonsRaw {
		rs, ok := rItem.(string)
		if !ok {
			return nil, nil, newRequestOnlyInvalidError("invalid_schema", "reasons entries must be strings")
		}
		m.Reasons = append(m.Reasons, rs)
	}

	// Parse actor_binding (closed 3-member).
	abObj, ok := obj["actor_binding"].(map[string]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "actor_binding must be an object")
	}
	if perr := requireExactKeys(abObj, []string{"owner_actor", "channel_scope", "recipient_id"}, "actor_binding"); perr != nil {
		return nil, nil, perr
	}
	if m.ActorBinding.OwnerActor, perr = reqString(abObj, "owner_actor"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateActorRef(m.ActorBinding.OwnerActor) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "actor_binding.owner_actor violates printable-ASCII grammar")
	}
	if m.ActorBinding.ChannelScope, perr = reqString(abObj, "channel_scope"); perr != nil {
		return nil, nil, perr
	}
	switch m.ActorBinding.ChannelScope {
	case "operator_only", "dial_or_operator":
	default:
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("invalid channel_scope %q", m.ActorBinding.ChannelScope))
	}
	if m.ActorBinding.RecipientID, perr = optString(abObj, "recipient_id"); perr != nil {
		return nil, nil, perr
	}
	if m.ActorBinding.RecipientID != nil && !ValidateActorRef(*m.ActorBinding.RecipientID) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "actor_binding.recipient_id violates printable-ASCII grammar")
	}

	// Parse target_binding (closed 6-member).
	tbObj, ok := obj["target_binding"].(map[string]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "target_binding must be an object")
	}
	if perr := requireExactKeys(tbObj, []string{
		"target_kind", "target_ref", "target_attempt", "target_head_sha", "effect_manifest_digest", "checked_preview_digest",
	}, "target_binding"); perr != nil {
		return nil, nil, perr
	}
	if m.TargetBinding.TargetKind, perr = reqString(tbObj, "target_kind"); perr != nil {
		return nil, nil, perr
	}
	switch m.TargetBinding.TargetKind {
	case "run", "job", "workflow_step", "plan", "bead":
	default:
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("invalid target_kind %q", m.TargetBinding.TargetKind))
	}
	if m.TargetBinding.TargetRef, perr = reqString(tbObj, "target_ref"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateTargetRef(m.TargetBinding.TargetRef) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "target_binding.target_ref violates printable-ASCII grammar")
	}
	if m.TargetBinding.TargetAttempt, perr = reqInt(tbObj, "target_attempt"); perr != nil {
		return nil, nil, perr
	}
	if m.TargetBinding.TargetAttempt < 1 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "target_attempt must be >= 1")
	}
	if m.TargetBinding.TargetHeadSHA, perr = optString(tbObj, "target_head_sha"); perr != nil {
		return nil, nil, perr
	}
	if m.TargetBinding.TargetHeadSHA != nil && !ValidateGitOID(*m.TargetBinding.TargetHeadSHA) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "target_head_sha must be 40-char lowercase hex")
	}
	if m.TargetBinding.EffectManifestDigest, perr = optString(tbObj, "effect_manifest_digest"); perr != nil {
		return nil, nil, perr
	}
	if m.TargetBinding.EffectManifestDigest != nil && !ValidateSHA256Digest(*m.TargetBinding.EffectManifestDigest) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "effect_manifest_digest must match ^sha256:[0-9a-f]{64}$")
	}
	if m.TargetBinding.CheckedPreviewDigest, perr = optString(tbObj, "checked_preview_digest"); perr != nil {
		return nil, nil, perr
	}
	if m.TargetBinding.CheckedPreviewDigest != nil && !ValidateSHA256Digest(*m.TargetBinding.CheckedPreviewDigest) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "checked_preview_digest must match ^sha256:[0-9a-f]{64}$")
	}

	// Parse class_and_counts (closed 4-member).
	ccObj, ok := obj["class_and_counts"].(map[string]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "class_and_counts must be an object")
	}
	if perr := requireExactKeys(ccObj, []string{
		"stated_class", "computed_floor_class", "option_count", "effect_slot_count",
	}, "class_and_counts"); perr != nil {
		return nil, nil, perr
	}
	if m.ClassAndCounts.StatedClass, perr = reqInt(ccObj, "stated_class"); perr != nil {
		return nil, nil, perr
	}
	if m.ClassAndCounts.ComputedFloorClass, perr = reqInt(ccObj, "computed_floor_class"); perr != nil {
		return nil, nil, perr
	}
	if m.ClassAndCounts.StatedClass < 0 || m.ClassAndCounts.StatedClass > 9 ||
		m.ClassAndCounts.ComputedFloorClass < 0 || m.ClassAndCounts.ComputedFloorClass > 9 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "class_and_counts classes must be in 0..9")
	}
	if m.ClassAndCounts.OptionCount, perr = reqInt(ccObj, "option_count"); perr != nil {
		return nil, nil, perr
	}
	if m.ClassAndCounts.OptionCount != int64(len(m.Options)) {
		return nil, nil, newRequestOnlyInvalidError("option_count_mismatch", "class_and_counts.option_count must equal len(options)")
	}
	if m.ClassAndCounts.EffectSlotCount, perr = reqInt(ccObj, "effect_slot_count"); perr != nil {
		return nil, nil, perr
	}
	if m.ClassAndCounts.EffectSlotCount < 0 || m.ClassAndCounts.EffectSlotCount != declaredEffectSlots {
		return nil, nil, newRequestOnlyInvalidError("effect_slot_count_mismatch", "class_and_counts.effect_slot_count must equal total declared effect slots")
	}

	// Parse deadlines (closed 3-member).
	dlObj, ok := obj["deadlines"].(map[string]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "deadlines must be an object")
	}
	if perr := requireExactKeys(dlObj, []string{"answer_by", "use_ttl_seconds", "absolute_use_until_cap"}, "deadlines"); perr != nil {
		return nil, nil, perr
	}
	if m.Deadlines.AnswerBy, perr = optString(dlObj, "answer_by"); perr != nil {
		return nil, nil, perr
	}
	if m.Deadlines.AnswerBy != nil {
		if _, err := ParseRFC3339UTC(*m.Deadlines.AnswerBy); err != nil {
			return nil, nil, newRequestOnlyInvalidError("invalid_timestamp", err.Error())
		}
	}
	if m.Deadlines.UseTTLSeconds, perr = optInt(dlObj, "use_ttl_seconds"); perr != nil {
		return nil, nil, perr
	}
	const maxUseTTLSeconds = math.MaxInt64 / int64(time.Second)
	if m.Deadlines.UseTTLSeconds != nil && (*m.Deadlines.UseTTLSeconds <= 0 || *m.Deadlines.UseTTLSeconds > maxUseTTLSeconds) {
		return nil, nil, newRequestOnlyInvalidError("invalid_use_ttl_seconds", "deadlines.use_ttl_seconds must be a positive integer within supported duration range")
	}
	if m.Deadlines.AbsoluteUseUntilCap, perr = optString(dlObj, "absolute_use_until_cap"); perr != nil {
		return nil, nil, perr
	}
	if m.Deadlines.AbsoluteUseUntilCap != nil {
		if _, err := ParseRFC3339UTC(*m.Deadlines.AbsoluteUseUntilCap); err != nil {
			return nil, nil, newRequestOnlyInvalidError("invalid_timestamp", err.Error())
		}
	}

	// Purely request-only H1 finite effect-use deadline invariant:
	// whenever any option authorizes effect slots (effect_slot_count >= 1),
	// at least one of use_ttl_seconds >= 1 or non-null absolute_use_until_cap
	// is mandatory. answer_by alone is NEVER an effect-use bound.
	if declaredEffectSlots >= 1 && m.Deadlines.UseTTLSeconds == nil && m.Deadlines.AbsoluteUseUntilCap == nil {
		var answerByVal any
		if m.Deadlines.AnswerBy != nil {
			answerByVal = *m.Deadlines.AnswerBy
		}
		return nil, nil, newOrderedError(
			CodeInvalidRequest,
			"Effectful decision_terms_v1 manifest rejected before protected lookup, challenge issuance, and commit: at least one finite effect-use bound (non-null absolute_use_until_cap > issued_at or positive integer use_ttl_seconds >= 1) is mandatory whenever any option authorizes effect slots (answer_by limits question receipt creation only and is never an effect-use bound).",
			detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
			detailField{Key: "reason", Val: "missing_effect_use_deadline"},
			detailField{Key: "effect_slot_count", Val: declaredEffectSlots},
			detailField{Key: "answer_by", Val: answerByVal},
			detailField{Key: "answer_by_is_effect_bound", Val: false},
			detailField{Key: "use_ttl_seconds", Val: nil},
			detailField{Key: "absolute_use_until_cap", Val: nil},
			detailField{Key: "challenge_minted", Val: false},
			detailField{Key: "successor_created", Val: false},
		)
	}

	// Parse policy (closed 4-member).
	polObj, ok := obj["policy"].(map[string]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "policy must be an object")
	}
	if perr := requireExactKeys(polObj, []string{
		"policy_digest", "autonomy_level_ceiling", "human_only", "critical",
	}, "policy"); perr != nil {
		return nil, nil, perr
	}
	if m.Policy.PolicyDigest, perr = reqString(polObj, "policy_digest"); perr != nil {
		return nil, nil, perr
	}
	if !ValidateSHA256Digest(m.Policy.PolicyDigest) {
		return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "policy.policy_digest must match ^sha256:[0-9a-f]{64}$")
	}
	if m.Policy.AutonomyLevelCeiling, perr = reqInt(polObj, "autonomy_level_ceiling"); perr != nil {
		return nil, nil, perr
	}
	if m.Policy.AutonomyLevelCeiling < 0 || m.Policy.AutonomyLevelCeiling > 9 {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "policy.autonomy_level_ceiling must be in 0..9")
	}
	if m.Policy.HumanOnly, perr = reqBool(polObj, "human_only"); perr != nil {
		return nil, nil, perr
	}
	if m.Policy.Critical, perr = reqBool(polObj, "critical"); perr != nil {
		return nil, nil, perr
	}

	// Parse obligation_bindings.
	obRaw, ok := obj["obligation_bindings"].([]any)
	if !ok {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "obligation_bindings must be an array")
	}
	m.ObligationBindings = make([]string, 0, len(obRaw))
	for _, item := range obRaw {
		oid, ok := item.(string)
		if !ok || !ValidateObligationID(oid) {
			return nil, nil, newRequestOnlyInvalidError("invalid_identifier_alphabet", "obligation_bindings entry must match ^obl-[0-9a-f]{12}$")
		}
		m.ObligationBindings = append(m.ObligationBindings, oid)
	}
	if !isSortedUnique(m.ObligationBindings) {
		return nil, nil, newRequestOnlyInvalidError("invalid_schema", "obligation_bindings must be sorted ascending and unique")
	}

	canonBytes, err := CanonicalJSONUTF8(obj)
	if err != nil {
		return nil, nil, newRequestOnlyInvalidError("canonicalization_failed", err.Error())
	}
	return m, canonBytes, nil
}

// EffectUseDeadlineMode returns "both_min", "absolute_only", "ttl_only", or "none".
func (d DeadlinesV1) EffectUseDeadlineMode() string {
	switch {
	case d.UseTTLSeconds != nil && d.AbsoluteUseUntilCap != nil:
		return "both_min"
	case d.AbsoluteUseUntilCap != nil:
		return "absolute_only"
	case d.UseTTLSeconds != nil:
		return "ttl_only"
	default:
		return "none"
	}
}

// IsBeforeCutoff enforces strict deadline inequality: now < cutoff.
// Exact equality (now == cutoff) ALWAYS returns false (refuses fail-closed).
func IsBeforeCutoff(now, cutoff time.Time) bool {
	return now.Before(cutoff)
}

// DeriveEffectUseUntil computes the immutable effective use_until cutoff at
// receipt acceptance time acceptedAt, clamping across use_ttl_seconds,
// absolute_use_until_cap, and any additional ceilings (target_binding_validity,
// actor_grant_step_child_limits, parent.use_until).
//
// Strict inequality applies to answer_by (acceptedAt < answer_by) and
// absolute_use_until_cap (acceptedAt < cap). Exact equality refuses with
// 410 decision_expired.
func DeriveEffectUseUntil(acceptedAt time.Time, dl DeadlinesV1, ceilings ...time.Time) (time.Time, *ProtocolError) {
	acceptedAt = normalizeStoredTime(acceptedAt)
	if dl.AnswerBy != nil {
		answerBy, err := ParseRFC3339UTC(*dl.AnswerBy)
		if err != nil {
			return time.Time{}, NewError(CodeInvalidRequest, nil, "invalid answer_by: %v", err)
		}
		answerBy = normalizeStoredTime(answerBy)
		if !IsBeforeCutoff(acceptedAt, answerBy) {
			return time.Time{}, NewError(CodeDecisionExpired, map[string]any{
				"reason":        "decision_answer_by_reached",
				"answer_by":     *dl.AnswerBy,
				"checked_at":    acceptedAt.Format(time.RFC3339),
				"receipt_count": 0,
			}, "Decision reached answer_by cutoff %s (strict < inequality refuses equality).", *dl.AnswerBy)
		}
	}

	var (
		hasBound bool
		useUntil time.Time
	)
	clamp := func(t time.Time) {
		t = normalizeStoredTime(t)
		if !hasBound || t.Before(useUntil) {
			useUntil = t
			hasBound = true
		}
	}

	if dl.AbsoluteUseUntilCap != nil {
		capTime, err := ParseRFC3339UTC(*dl.AbsoluteUseUntilCap)
		if err != nil {
			return time.Time{}, NewError(CodeInvalidRequest, nil, "invalid absolute_use_until_cap: %v", err)
		}
		capTime = normalizeStoredTime(capTime)
		if !IsBeforeCutoff(acceptedAt, capTime) {
			return time.Time{}, NewError(CodeDecisionExpired, map[string]any{
				"reason":                 "absolute_use_until_cap_reached",
				"absolute_use_until_cap": *dl.AbsoluteUseUntilCap,
				"checked_at":             acceptedAt.Format(time.RFC3339),
				"receipt_count":          0,
			}, "Decision reached absolute_use_until_cap %s (strict < inequality refuses equality).", *dl.AbsoluteUseUntilCap)
		}
		clamp(capTime)
	}
	if dl.UseTTLSeconds != nil {
		const maxUseTTLSeconds = math.MaxInt64 / int64(time.Second)
		if *dl.UseTTLSeconds <= 0 || *dl.UseTTLSeconds > maxUseTTLSeconds {
			return time.Time{}, NewError(CodeInvalidRequest, map[string]any{
				"reason":          "invalid_use_ttl_seconds",
				"use_ttl_seconds": *dl.UseTTLSeconds,
			}, "use_ttl_seconds %d must be positive and within supported duration range", *dl.UseTTLSeconds)
		}
		clamp(acceptedAt.Add(time.Duration(*dl.UseTTLSeconds) * time.Second))
	}
	if !hasBound {
		return time.Time{}, NewError(CodeInvalidRequest, map[string]any{
			"reason": "missing_effect_use_deadline",
		}, "effectful decision requires a finite use_until bound")
	}
	for _, c := range ceilings {
		if !c.IsZero() {
			clamp(c)
		}
	}
	if !IsBeforeCutoff(acceptedAt, useUntil) {
		return time.Time{}, NewError(CodeDecisionExpired, map[string]any{
			"reason":        "effective_use_until_not_after_accepted_at",
			"use_until":     useUntil.Format(time.RFC3339),
			"checked_at":    acceptedAt.Format(time.RFC3339),
			"receipt_count": 0,
		}, "Derived use_until %s is not strictly after accepted_at %s.", useUntil.Format(time.RFC3339), acceptedAt.Format(time.RFC3339))
	}
	return useUntil, nil
}

func newRequestOnlyInvalidError(reason, msg string) *ProtocolError {
	return newOrderedError(
		CodeInvalidRequest,
		msg,
		detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
		detailField{Key: "reason", Val: reason},
		detailField{Key: "challenge_minted", Val: false},
		detailField{Key: "successor_created", Val: false},
	)
}

func requireExactKeys(obj map[string]any, required []string, where string) *ProtocolError {
	if len(obj) != len(required) {
		return newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("%s must have exactly %d members, got %d", where, len(required), len(obj)))
	}
	for _, k := range required {
		if _, ok := obj[k]; !ok {
			return newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("%s missing required member %q", where, k))
		}
	}
	return nil
}

func reqString(obj map[string]any, k string) (string, *ProtocolError) {
	v, ok := obj[k].(string)
	if !ok {
		return "", newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("member %q must be a string", k))
	}
	return v, nil
}

func optString(obj map[string]any, k string) (*string, *ProtocolError) {
	raw := obj[k]
	if raw == nil {
		return nil, nil
	}
	v, ok := raw.(string)
	if !ok {
		return nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("member %q must be string or null", k))
	}
	return &v, nil
}

func reqInt(obj map[string]any, k string) (int64, *ProtocolError) {
	v, ok := obj[k].(int64)
	if !ok {
		return 0, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("member %q must be an exact integer", k))
	}
	return v, nil
}

func optInt(obj map[string]any, k string) (*int64, *ProtocolError) {
	raw := obj[k]
	if raw == nil {
		return nil, nil
	}
	v, ok := raw.(int64)
	if !ok {
		return nil, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("member %q must be integer or null", k))
	}
	return &v, nil
}

func reqBool(obj map[string]any, k string) (bool, *ProtocolError) {
	v, ok := obj[k].(bool)
	if !ok {
		return false, newRequestOnlyInvalidError("invalid_schema", fmt.Sprintf("member %q must be a boolean", k))
	}
	return v, nil
}

func isSortedUnique(ss []string) bool {
	for i := 1; i < len(ss); i++ {
		if ss[i] <= ss[i-1] {
			return false
		}
	}
	return slices.IsSorted(ss)
}
