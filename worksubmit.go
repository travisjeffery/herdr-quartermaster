package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/protocol"
	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

// Unified local CLI bounded write path (quartermaster work submit / cancel)
// backed by the existing delegation and job stores (delegations.go, job.go)
// with zero second execution authority.
//
// Invariants enforced here:
//   - Admits only bounded goal runs (delegations/) and single-target STATUS
//     verb runs (jobs/), plus pre-admission (queued-only) cancellation.
//   - Refuses HOLD/RESUME/STOP (held on dedicated existing commands) and
//     CLOSE/MERGE/DISPATCH with 503 / exit 15 unsupported_authority.
//   - Permanently refuses verb ANSWER (redirecting to decision.answer),
//     EXEC/argv/shell passthrough, caller-supplied privilege fields
//     (actor/by/as/on_behalf_of/scope/class_override/nonce/model/profile),
//     unknown fields, and duplicate JSON keys with 400 / exit 10.
//   - Scoped hashed idempotency keys keyed by sha256(lineage\0principal\0family\0key)
//     under <state>/keys/work/, returning immutable original AdmissionEnvelope
//     (accepted_at unchanged) on duplicate replay, rejecting conflicting
//     payloads with key_conflict (zero foreign ID leak), and re-checking live
//     caller authorization/revocation before returning any cached admission.
//   - Store records written to delegations/ and jobs/ preserve the exact prior
//     wire schema so previous binaries read them without error.

const (
	WorkOpRunSubmit = "run.submit"
	WorkOpRunCancel = "run.cancel"

	WorkFamilySubmitGoal = "submit.goal"
	WorkFamilySubmitVerb = "submit.verb"
	WorkFamilyRunCancel  = "run.cancel"

	WorkAdmissionStatusAccepted      = "accepted"
	WorkAdmissionStatusCanceled      = "canceled"
	WorkAdmissionStatusIndeterminate = "indeterminate"

	WorkCancelTargetRun                  = "run"
	WorkCancelTargetPendingSubmission    = "pending_submission"
	WorkCancelTargetDecisionPresentation = "decision_presentation"
	WorkCancelTargetEffectSlot           = "effect_slot"
	WorkCancelTargetMessageDelivery      = "message_delivery"

	workRequestMaxBytes = 64 * 1024
	workRequestMaxDepth = 16

	workKeyStatePending = "pending"
	workKeyStateDone    = "done"
)

// WorkCaller is the backend-derived identity for a unified work operation.
// Callers never declare actor/by in request payloads.
type WorkCaller struct {
	PrincipalID    string
	ActorKind      string
	ActorName      string
	TaskScope      string
	Role           string
	Revoked        bool
	GrantExpiresAt time.Time
}

// WorkSubmitRequest is the strict decoded logical request for run.submit.
type WorkSubmitRequest struct {
	V              int
	Op             string
	IdempotencyKey string
	CorrelationTag string
	Kind           string // "goal" or "verb"
	Goal           string
	Task           string
	Verb           string
	Target         string
	Why            string
}

// WorkCancelRequest is the strict decoded logical request for run.cancel.
type WorkCancelRequest struct {
	V              int
	Op             string
	IdempotencyKey string
	CorrelationTag string
	TargetKind     string
	TargetID       string
	Reason         string
}

// WorkAdmission is the immutable initial write disposition returned by
// run.submit and run.cancel. Exact-key replays preserve RunID and AcceptedAt
// verbatim with Deduped=true.
type WorkAdmission struct {
	Status         string         `json:"status"`
	RunID          string         `json:"run_id"`
	RunKind        string         `json:"run_kind"`
	Verb           string         `json:"verb,omitempty"`
	LegacyRef      *WorkLegacyRef `json:"legacy_ref,omitempty"`
	IdempotencyKey string         `json:"idempotency_key"`
	AcceptedAt     time.Time      `json:"accepted_at"`
	Deduped        bool           `json:"deduped"`
}

// WorkCancelDisposition records H3 object-specific cancellation metadata on an
// authoritative run.cancel admission envelope without erasing committed
// receipts R or pending RUN: obligations.
type WorkCancelDisposition struct {
	CancelID    string `json:"cancel_id"`
	TargetKind  string `json:"target_kind"`
	TargetID    string `json:"target_id"`
	SlotID      string `json:"slot_id,omitempty"`
	Disposition string `json:"disposition"`
}

// WorkAdmissionEnvelope is the qmp/1-extended wire envelope for write admissions.
type WorkAdmissionEnvelope struct {
	V                   int                    `json:"v"`
	Kind                string                 `json:"kind"`
	Op                  string                 `json:"op"`
	InstallationLineage string                 `json:"installation_lineage,omitempty"`
	AuthorityGrade      string                 `json:"authority_grade"`
	Admission           WorkAdmission          `json:"admission"`
	Cancel              *WorkCancelDisposition `json:"cancel,omitempty"`
}

func parseStrictJSONInt(raw any, field string) (int, error) {
	num, ok := raw.(json.Number)
	if !ok {
		return 0, qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%q must be an integer", field)
	}
	v, err := strconv.Atoi(num.String())
	if err != nil {
		return 0, qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%q must be an integer", field)
	}
	return v, nil
}

func decodeWorkCancelDisposition(raw any) (*WorkCancelDisposition, error) {
	if raw == nil {
		return nil, nil
	}
	cObj, ok := raw.(map[string]any)
	if !ok || cObj == nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "cancel"}, `"cancel" must be a JSON object`)
	}
	if err := checkAllowedObjectFields(cObj, "cancel", []string{"cancel_id", "target_kind", "target_id", "slot_id", "disposition"}); err != nil {
		return nil, err
	}
	cancelID, err := requireStringField(cObj, "cancel_id", "cancel")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cancelID) == "" || cancelID != strings.TrimSpace(cancelID) {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "cancel.cancel_id"}, "cancel.cancel_id must be a non-empty, unpadded string")
	}
	targetKind, err := requireStringField(cObj, "target_kind", "cancel")
	if err != nil {
		return nil, err
	}
	switch targetKind {
	case WorkCancelTargetRun, WorkCancelTargetEffectSlot, WorkCancelTargetPendingSubmission, WorkCancelTargetMessageDelivery:
	default:
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "cancel.target_kind"}, "unsupported cancel.target_kind %q", targetKind)
	}
	targetID, err := requireStringField(cObj, "target_id", "cancel")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(targetID) == "" || targetID != strings.TrimSpace(targetID) {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "cancel.target_id"}, "cancel.target_id must be a non-empty, unpadded string")
	}
	slotID, err := optionalStringField(cObj, "slot_id", "cancel")
	if err != nil {
		return nil, err
	}
	if _, hasSlot := cObj["slot_id"]; hasSlot && (strings.TrimSpace(slotID) == "" || slotID != strings.TrimSpace(slotID)) {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "cancel.slot_id"}, "cancel.slot_id must be non-empty and unpadded when present")
	}
	disposition, err := requireStringField(cObj, "disposition", "cancel")
	if err != nil {
		return nil, err
	}
	switch disposition {
	case "canceled", "target_canceled", "suppressed", "delivery_suppressed", "delivery_unknown":
	default:
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "cancel.disposition"}, "unsupported cancel.disposition %q", disposition)
	}
	return &WorkCancelDisposition{
		CancelID:    cancelID,
		TargetKind:  targetKind,
		TargetID:    targetID,
		SlotID:      slotID,
		Disposition: disposition,
	}, nil
}

// DecodeWorkAdmissionEnvelopeJSON strictly decodes a nested qmp/1 Admission
// envelope (G0a/G0b), rejecting flat envelopes, unknown fields, duplicate JSON
// keys, and non-canonical run IDs.
func DecodeWorkAdmissionEnvelopeJSON(raw []byte) (WorkAdmissionEnvelope, error) {
	obj, err := parseStrictWorkJSONObject(raw)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	// Explicitly reject flat admission envelopes carrying top-level admission fields.
	for _, flatKey := range []string{"status", "run_id", "run_kind", "idempotency_key", "accepted_at", "deduped"} {
		if _, hasFlat := obj[flatKey]; hasFlat {
			return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{
				"field":  flatKey,
				"reason": "flat_admission_envelope_rejected",
			}, "flat admission envelope rejected: %q must appear inside nested \"admission\" object", flatKey)
		}
	}
	if err := checkAllowedObjectFields(obj, "envelope", []string{"v", "kind", "op", "installation_lineage", "authority_grade", "admission", "cancel"}); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	vVal, ok := obj["v"]
	if !ok {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "v"}, `missing required "v"`)
	}
	vInt, err := parseStrictJSONInt(vVal, "v")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if err := qmpCheckVersion(vInt); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	kind, err := requireStringField(obj, "kind", "envelope")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if kind != WorkEnvelopeKindAdmission {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "kind"}, "expected kind=%q, got %q", WorkEnvelopeKindAdmission, kind)
	}
	op, err := requireStringField(obj, "op", "envelope")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if op != WorkOpRunSubmit && op != WorkOpRunCancel {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "op"}, "unsupported admission op %q", op)
	}
	var cancelDisp *WorkCancelDisposition
	if rawCancel, hasCancel := obj["cancel"]; hasCancel {
		if op != WorkOpRunCancel {
			return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "cancel", "reason": "unknown_field"}, `field "cancel" is only valid on op=%q`, WorkOpRunCancel)
		}
		cancelDisp, err = decodeWorkCancelDisposition(rawCancel)
		if err != nil {
			return WorkAdmissionEnvelope{}, err
		}
	}
	grade, err := requireStringField(obj, "authority_grade", "envelope")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if grade != WorkAuthorityLocalStore && grade != WorkAuthorityV2 {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "authority_grade"}, "unsupported authority_grade %q", grade)
	}
	lineage, err := optionalStringField(obj, "installation_lineage", "envelope")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	rawAdm, ok := obj["admission"]
	if !ok {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "admission",
			"reason": "flat_admission_envelope_rejected",
		}, `missing required nested "admission" object`)
	}
	admObj, ok := rawAdm.(map[string]any)
	if !ok || admObj == nil {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission"}, `"admission" must be a JSON object`)
	}
	if err := checkAllowedObjectFields(admObj, "admission", []string{"status", "run_id", "run_kind", "verb", "legacy_ref", "idempotency_key", "accepted_at", "deduped"}); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	status, err := requireStringField(admObj, "status", "admission")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	validStatus := status == WorkAdmissionStatusAccepted || status == WorkAdmissionStatusCanceled ||
		(status == WorkAdmissionStatusIndeterminate && op == WorkOpRunCancel && cancelDisp != nil && cancelDisp.Disposition == "delivery_unknown")
	if !validStatus {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.status"}, "unsupported admission.status %q", status)
	}
	runID, err := requireStringField(admObj, "run_id", "admission")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if !protocol.ValidateRunID(runID) {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.run_id"}, "invalid canonical run_id %q", runID)
	}
	runKind, err := requireStringField(admObj, "run_kind", "admission")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if runKind != WorkRunKindGoal && runKind != WorkRunKindVerb {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.run_kind"}, "invalid run_kind %q", runKind)
	}
	verb, err := optionalStringField(admObj, "verb", "admission")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	idemKey, err := requireStringField(admObj, "idempotency_key", "admission")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if _, err := validateWorkClientKey("admission.idempotency_key", idemKey, true); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	acceptedRaw, err := requireStringField(admObj, "accepted_at", "admission")
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	acceptedAt, err := protocol.ParseRFC3339UTC(acceptedRaw)
	if err != nil {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.accepted_at"}, "invalid accepted_at: %v", err)
	}
	dedupedRaw, ok := admObj["deduped"]
	if !ok {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.deduped"}, `missing required "admission.deduped"`)
	}
	deduped, ok := dedupedRaw.(bool)
	if !ok {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.deduped"}, `"admission.deduped" must be a boolean`)
	}
	var legacyRef *WorkLegacyRef
	if rawLeg, hasLeg := admObj["legacy_ref"]; hasLeg && rawLeg != nil {
		legObj, ok := rawLeg.(map[string]any)
		if !ok {
			return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.legacy_ref"}, `"admission.legacy_ref" must be an object`)
		}
		if err := checkAllowedObjectFields(legObj, "admission.legacy_ref", []string{"store", "id", "alias_used"}); err != nil {
			return WorkAdmissionEnvelope{}, err
		}
		st, err := requireStringField(legObj, "store", "admission.legacy_ref")
		if err != nil {
			return WorkAdmissionEnvelope{}, err
		}
		lid, err := requireStringField(legObj, "id", "admission.legacy_ref")
		if err != nil {
			return WorkAdmissionEnvelope{}, err
		}
		aliasUsed := false
		if rawAlias, hasAlias := legObj["alias_used"]; hasAlias {
			b, ok := rawAlias.(bool)
			if !ok {
				return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "admission.legacy_ref.alias_used"}, `"alias_used" must be boolean`)
			}
			aliasUsed = b
		}
		legacyRef = &WorkLegacyRef{Store: st, ID: lid, AliasUsed: aliasUsed}
	}
	return WorkAdmissionEnvelope{
		V:                   vInt,
		Kind:                kind,
		Op:                  op,
		InstallationLineage: lineage,
		AuthorityGrade:      grade,
		Admission: WorkAdmission{
			Status:         status,
			RunID:          runID,
			RunKind:        runKind,
			Verb:           verb,
			LegacyRef:      legacyRef,
			IdempotencyKey: idemKey,
			AcceptedAt:     acceptedAt,
			Deduped:        deduped,
		},
		Cancel: cancelDisp,
	}, nil
}

// WorkWriteOptions configures SubmitWorkRun and CancelWorkRun.
type WorkWriteOptions struct {
	StateDir            string
	Now                 func() time.Time
	InstallationLineage string
	Caller              WorkCaller
	// Authorize, when non-nil, is called on every submission, cancel, and
	// idempotent replay BEFORE reading or returning any cached admission or
	// touching backing stores.
	Authorize func(caller WorkCaller, op, family string) error

	// Crash-window test hooks (nil in production).
	OnAfterKeyPending   func() error
	OnAfterNativeEvents func() error
	OnAfterNativeWrite  func() error
}

// DeriveWorkCaller derives the launcher-trusted local caller identity strictly
// from environment variables (never from caller-supplied flags or payloads).
func DeriveWorkCaller(_ Config, getenv func(string) string) (WorkCaller, error) {
	get := func(k string) string {
		if getenv == nil {
			return ""
		}
		return strings.TrimSpace(getenv(k))
	}
	layer := get(layerEnv)
	if layer == "" {
		layer = get(layerEnvLegacy)
	}
	role := get("QUARTERMASTER_ROLE")

	switch {
	case layer2Caller(getenv):
		return WorkCaller{
			PrincipalID: "local:coordinator:exec",
			ActorKind:   qmpKindCoordinator,
			ActorName:   coordinatorExecActor,
			Role:        role,
		}, nil
	case layer == layerDesk:
		return WorkCaller{
			PrincipalID: "local:desk",
			ActorKind:   qmpKindDesk,
			ActorName:   qmpKindDesk,
			Role:        role,
		}, nil
	}
	if task := workerTaskEnv(get); task != "" {
		if !taskName.MatchString(task) {
			return WorkCaller{}, qmpErr(qmpNotAuthorized,
				map[string]any{"reason": compatInvalidWorkerTaskEnv},
				"invalid QUARTERMASTER_TASK in environment")
		}
		return WorkCaller{
			PrincipalID: "worker:" + task,
			ActorKind:   qmpKindWorker,
			ActorName:   qmpKindWorker,
			TaskScope:   task,
			Role:        role,
		}, nil
	}
	return WorkCaller{
		PrincipalID: "local:cli",
		ActorKind:   qmpKindCoordinator,
		ActorName:   qmpKindCoordinator,
		Role:        role,
	}, nil
}

func checkWorkCallerBaseAuth(c WorkCaller, op string, now time.Time) error {
	if strings.TrimSpace(c.PrincipalID) == "" {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": "missing_principal"}, "missing caller principal")
	}
	if c.Revoked {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": "caller_revoked"}, "caller credentials have been revoked")
	}
	if !c.GrantExpiresAt.IsZero() && !now.Before(c.GrantExpiresAt.UTC()) {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": "grant_expired"}, "caller grant has expired")
	}
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == qmpKindVerifier || role == qmpKindInboxRunner {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": "role_not_permitted"}, "caller role %q is not permitted to perform %s", c.Role, op)
	}
	if c.TaskScope != "" && !taskName.MatchString(c.TaskScope) {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": compatInvalidWorkerTaskEnv}, "invalid caller task scope")
	}
	return nil
}

func checkWorkCallerAuth(opts WorkWriteOptions, op, family string, now time.Time) error {
	if err := checkWorkCallerBaseAuth(opts.Caller, op, now); err != nil {
		return err
	}
	if opts.Authorize != nil {
		if err := opts.Authorize(opts.Caller, op, family); err != nil {
			if _, ok := asQMPError(err); ok {
				return err
			}
			return qmpErr(qmpNotAuthorized, map[string]any{"reason": "caller_not_authorized"}, "caller is not authorized for %s", op)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Strict closed JSON request decoder (rejects duplicate keys, extra fields,
// spoofed privilege fields, arbitrary argv/shell fields, oversized/deep inputs)

func classifyForbiddenRequestField(key string) (string, bool) {
	switch strings.ToLower(key) {
	case "actor", "by", "as", "on_behalf_of":
		return "actor_is_channel_derived", true
	case "scope", "class_override", "nonce", "model", "profile":
		return "forbidden_privilege_field", true
	case "argv", "args", "cmd", "command", "shell":
		return "arbitrary_argv_forbidden", true
	default:
		return "", false
	}
}

func parseStrictWorkJSONObject(raw []byte) (map[string]any, error) {
	if len(raw) > workRequestMaxBytes {
		return nil, qmpErr(qmpInvalidRequest,
			map[string]any{"reason": "payload_too_large", "max_bytes": workRequestMaxBytes},
			"request exceeds maximum size of %d bytes", workRequestMaxBytes)
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, qmpErr(qmpInvalidRequest,
			map[string]any{"reason": "invalid_utf8"},
			"request must be valid UTF-8 without NUL bytes")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "request is not valid JSON: %v", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "request must be a JSON object")
	}
	obj, err := parseStrictJSONObjectBody(dec, "", 1)
	if err != nil {
		return nil, err
	}
	if _, trailingErr := dec.Token(); !errors.Is(trailingErr, io.EOF) {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "trailing_tokens"}, "unexpected trailing JSON data after request object")
	}
	return obj, nil
}

func parseStrictJSONObjectBody(dec *json.Decoder, prefix string, depth int) (map[string]any, error) {
	if depth > workRequestMaxDepth {
		return nil, qmpErr(qmpInvalidRequest,
			map[string]any{"reason": "nesting_too_deep", "max_depth": workRequestMaxDepth},
			"request JSON nesting exceeds maximum depth of %d", workRequestMaxDepth)
	}
	out := make(map[string]any)
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "malformed JSON object key: %v", err)
		}
		key, ok := ktok.(string)
		if !ok {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "expected string key in JSON object")
		}
		if !utf8.ValidString(key) || strings.ContainsRune(key, 0) {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_utf8"}, "JSON key must be valid UTF-8 without NUL bytes")
		}
		fullKey := key
		if prefix != "" {
			fullKey = prefix + "." + key
		}
		if _, dup := out[key]; dup {
			return nil, qmpErr(qmpInvalidRequest,
				map[string]any{"field": fullKey, "reason": "duplicate_key"},
				"duplicate JSON key %q", fullKey)
		}
		if reason, forbidden := classifyForbiddenRequestField(key); forbidden {
			return nil, qmpErr(qmpInvalidRequest,
				map[string]any{"field": fullKey, "reason": reason},
				"field %q is not accepted on unified work requests", fullKey)
		}
		val, err := parseStrictJSONValue(dec, fullKey, depth)
		if err != nil {
			return nil, err
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "unterminated JSON object: %v", err)
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "expected closing brace in JSON object")
	}
	return out, nil
}

func parseStrictJSONValue(dec *json.Decoder, path string, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "malformed JSON value: %v", err)
	}
	d, isDelim := tok.(json.Delim)
	if !isDelim {
		if s, isStr := tok.(string); isStr {
			if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
				return nil, qmpErr(qmpInvalidRequest,
					map[string]any{"field": path, "reason": "invalid_utf8"},
					"%s must be valid UTF-8 without NUL bytes", path)
			}
		}
		return tok, nil
	}
	switch d {
	case '{':
		return parseStrictJSONObjectBody(dec, path, depth+1)
	case '[':
		if depth+1 > workRequestMaxDepth {
			return nil, qmpErr(qmpInvalidRequest,
				map[string]any{"reason": "nesting_too_deep", "max_depth": workRequestMaxDepth},
				"request JSON nesting exceeds maximum depth of %d", workRequestMaxDepth)
		}
		var arr []any
		for dec.More() {
			elem, err := parseStrictJSONValue(dec, path, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "unterminated JSON array: %v", err)
		}
		if ed, ok := endTok.(json.Delim); !ok || ed != ']' {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "expected closing bracket in JSON array")
		}
		return arr, nil
	default:
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "unexpected JSON delimiter %q", d)
	}
}

func decodeWorkEnvelopeHeader(obj map[string]any, wantOp string) (v int, idempotencyKey, correlationTag string, payload map[string]any, err error) {
	allowedTop := []string{"v", "op", "idempotency_key", "correlation_tag", "payload"}
	for k := range obj {
		if !slices.Contains(allowedTop, k) {
			return 0, "", "", nil, qmpErr(qmpInvalidRequest,
				map[string]any{"field": k, "reason": "unknown_field"},
				"unknown field %q in request envelope", k)
		}
	}

	rawV, hasV := obj["v"]
	if !hasV {
		return 0, "", "", nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "v", "supported": qmpSupportedVersions},
			`the request has no "v"; send "v": %d`, qmpVersion)
	}
	numV, ok := rawV.(json.Number)
	if !ok {
		return 0, "", "", nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "v", "supported": qmpSupportedVersions},
			`"v" must be an integer`)
	}
	parsedV, perr := strconv.Atoi(numV.String())
	if perr != nil {
		return 0, "", "", nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "v", "supported": qmpSupportedVersions},
			`"v" must be an integer`)
	}
	if err := qmpCheckVersion(parsedV); err != nil {
		return 0, "", "", nil, err
	}

	opVal, err := requireStringField(obj, "op", "")
	if err != nil {
		return 0, "", "", nil, err
	}
	if opVal != wantOp {
		return 0, "", "", nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "op", "expected": wantOp},
			`request op %q does not match expected operation %q`, opVal, wantOp)
	}

	if idempotencyKey, err = optionalStringField(obj, "idempotency_key", ""); err != nil {
		return 0, "", "", nil, err
	}
	if correlationTag, err = optionalStringField(obj, "correlation_tag", ""); err != nil {
		return 0, "", "", nil, err
	}

	rawPayload, hasPayload := obj["payload"]
	if !hasPayload {
		return 0, "", "", nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "payload"},
			`request requires a "payload" object`)
	}
	payload, ok = rawPayload.(map[string]any)
	if !ok || payload == nil {
		return 0, "", "", nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "payload"},
			`"payload" must be a JSON object`)
	}
	return parsedV, idempotencyKey, correlationTag, payload, nil
}

func requireStringField(obj map[string]any, key, prefix string) (string, error) {
	full := key
	if prefix != "" {
		full = prefix + "." + key
	}
	raw, exists := obj[key]
	if !exists {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": full}, "%s is required", full)
	}
	s, ok := raw.(string)
	if !ok {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": full}, "%s must be a string", full)
	}
	return s, nil
}

func optionalStringField(obj map[string]any, key, prefix string) (string, error) {
	full := key
	if prefix != "" {
		full = prefix + "." + key
	}
	raw, exists := obj[key]
	if !exists {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": full}, "%s must be a string", full)
	}
	return s, nil
}

func checkAllowedObjectFields(obj map[string]any, prefix string, allowed []string) error {
	for k := range obj {
		if !slices.Contains(allowed, k) {
			full := k
			if prefix != "" {
				full = prefix + "." + k
			}
			return qmpErr(qmpInvalidRequest,
				map[string]any{"field": full, "reason": "unknown_field"},
				"unknown field %q", full)
		}
	}
	return nil
}

// DecodeWorkSubmitRequestJSON strictly decodes a closed qmp/1 run.submit
// Request Envelope.
func DecodeWorkSubmitRequestJSON(raw []byte) (WorkSubmitRequest, error) {
	obj, err := parseStrictWorkJSONObject(raw)
	if err != nil {
		return WorkSubmitRequest{}, err
	}
	v, key, corr, payload, err := decodeWorkEnvelopeHeader(obj, WorkOpRunSubmit)
	if err != nil {
		return WorkSubmitRequest{}, err
	}
	kind, err := requireStringField(payload, "kind", "payload")
	if err != nil {
		return WorkSubmitRequest{}, err
	}
	req := WorkSubmitRequest{
		V:              v,
		Op:             WorkOpRunSubmit,
		IdempotencyKey: key,
		CorrelationTag: corr,
		Kind:           strings.TrimSpace(kind),
	}

	compatjson.PreferNewInMap(payload, compatjson.Pair{Old: compatTaskKey, New: taskKey})
	switch req.Kind {
	case WorkRunKindGoal:
		if err := checkAllowedObjectFields(payload, "payload", []string{"kind", "goal", compatTaskKey}); err != nil {
			return WorkSubmitRequest{}, err
		}
		if req.Goal, err = requireStringField(payload, "goal", "payload"); err != nil {
			return WorkSubmitRequest{}, err
		}
		if req.Task, err = optionalStringField(payload, compatTaskKey, "payload"); err != nil {
			return WorkSubmitRequest{}, err
		}
	case WorkRunKindVerb:
		verb, verr := requireStringField(payload, "verb", "payload")
		if verr != nil {
			return WorkSubmitRequest{}, verr
		}
		// Reject permanently forbidden verbs before closed-field checks so
		// payloads like {"verb":"ANSWER","choice":1} always surface the
		// canonical answer_forbidden / decision.answer redirect.
		if ferr := checkForbiddenVerbSyntax(verb); ferr != nil {
			return WorkSubmitRequest{}, ferr
		}
		if err := checkAllowedObjectFields(payload, "payload", []string{"kind", "verb", "target", "why"}); err != nil {
			return WorkSubmitRequest{}, err
		}
		req.Verb = strings.ToUpper(strings.TrimSpace(verb))
		if req.Target, err = optionalStringField(payload, "target", "payload"); err != nil {
			return WorkSubmitRequest{}, err
		}
		if req.Why, err = optionalStringField(payload, "why", "payload"); err != nil {
			return WorkSubmitRequest{}, err
		}
	default:
		return WorkSubmitRequest{}, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "payload.kind", "allowed": []string{WorkRunKindGoal, WorkRunKindVerb}},
			"unsupported run kind %q (want goal or verb)", req.Kind)
	}
	return req, nil
}

// DecodeWorkCancelRequestJSON strictly decodes a closed qmp/1 run.cancel
// Request Envelope.
func DecodeWorkCancelRequestJSON(raw []byte) (WorkCancelRequest, error) {
	obj, err := parseStrictWorkJSONObject(raw)
	if err != nil {
		return WorkCancelRequest{}, err
	}
	v, key, corr, payload, err := decodeWorkEnvelopeHeader(obj, WorkOpRunCancel)
	if err != nil {
		return WorkCancelRequest{}, err
	}
	if err := checkAllowedObjectFields(payload, "payload", []string{"target_kind", "target_id", "reason"}); err != nil {
		return WorkCancelRequest{}, err
	}
	targetKind, err := requireStringField(payload, "target_kind", "payload")
	if err != nil {
		return WorkCancelRequest{}, err
	}
	targetID, err := requireStringField(payload, "target_id", "payload")
	if err != nil {
		return WorkCancelRequest{}, err
	}
	reason, err := optionalStringField(payload, "reason", "payload")
	if err != nil {
		return WorkCancelRequest{}, err
	}
	return WorkCancelRequest{
		V:              v,
		Op:             WorkOpRunCancel,
		IdempotencyKey: key,
		CorrelationTag: corr,
		TargetKind:     strings.TrimSpace(targetKind),
		TargetID:       strings.TrimSpace(targetID),
		Reason:         reason,
	}, nil
}

func checkForbiddenVerbSyntax(verb string) error {
	upper := strings.ToUpper(strings.TrimSpace(verb))
	switch upper {
	case JobVerbAnswer:
		return qmpErr(qmpInvalidRequest,
			map[string]any{"field": "verb", "verb": JobVerbAnswer, "reason": "answer_forbidden", "redirect_operation": "decision.answer"},
			"verb ANSWER is forbidden on `quartermaster work`; use decision.answer (`quartermaster answer`)")
	case "EXEC", "RUN", "SH", "BASH":
		return qmpErr(qmpInvalidRequest,
			map[string]any{"field": "verb", "verb": upper, "reason": "arbitrary_argv_forbidden"},
			"verb %s is forbidden on `quartermaster work`; tool shims remain on `quartermaster run -- <tool>`", upper)
	default:
		return nil
	}
}

func validateWorkClientKey(field, key string, required bool) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		if required {
			return "", qmpErr(qmpInvalidRequest,
				map[string]any{"field": field, "pattern": qmpKeyRE.String()},
				"%s is required on unified write requests", field)
		}
		return "", nil
	}
	if !qmpKeyRE.MatchString(key) || strings.Contains(key, "..") {
		return "", qmpErr(qmpInvalidRequest,
			map[string]any{"field": field, "pattern": qmpKeyRE.String()},
			"%s %q is not valid (want %s without '..')", field, key, qmpKeyRE.String())
	}
	return key, nil
}

// ---------------------------------------------------------------------------
// Scoped hashed idempotency store: <state>/keys/work/<sha256(tuple)>.json

// WorkScopedKeyHash computes the on-disk filename hash for the scoped
// idempotency tuple (installation_lineage, principal_id, family, key).
func WorkScopedKeyHash(lineage, principalID, family, key string) string {
	return sha256Hex([]byte(lineage + "\x00" + principalID + "\x00" + family + "\x00" + key))
}

type workKeyRecord struct {
	V              int            `json:"v"`
	Lineage        string         `json:"lineage"`
	PrincipalID    string         `json:"principal_id"`
	Family         string         `json:"family"`
	Op             string         `json:"op"`
	Key            string         `json:"key"`
	CorrelationTag string         `json:"correlation_tag,omitempty"`
	RequestDigest  string         `json:"request_digest"`
	State          string         `json:"state"`
	RunID          string         `json:"run_id"`
	RunKind        string         `json:"run_kind"`
	Verb           string         `json:"verb,omitempty"`
	NativeID       string         `json:"native_id"`
	TargetTask     string         `json:"target_bead,omitempty"` // compat: phase B (#434)
	ActorBy        string         `json:"actor_by,omitempty"`
	Reason         string         `json:"reason,omitempty"`
	LegacyRef      WorkLegacyRef  `json:"legacy_ref"`
	AcceptedAt     time.Time      `json:"accepted_at"`
	Admission      *WorkAdmission `json:"admission,omitempty"`
	ErrorCode      qmpCode        `json:"error_code,omitempty"`
	ErrorMessage   string         `json:"error_message,omitempty"`
	ErrorDetails   map[string]any `json:"error_details,omitempty"`
	DoneAt         *time.Time     `json:"done_at,omitempty"`
}

func workKeysDir(stateRoot string) string {
	return filepath.Join(stateRoot, "keys", "work")
}

func workKeyPath(stateRoot, tupleHash string) string {
	return filepath.Join(workKeysDir(stateRoot), tupleHash+".json")
}

var workKeyLocks sync.Map // lock path -> *sync.Mutex

func withWorkKeyLock(stateRoot, tupleHash string, fn func() error) error {
	if filepath.Clean(stateRoot) == filepath.Clean(stateDir()) {
		if rt, ok, err := openRuntimePG(context.Background()); err != nil {
			return err
		} else if ok {
			return rt.withAdvisoryLock(context.Background(), "work-key:"+tupleHash, fn)
		}
	}
	dir := workKeysDir(stateRoot)
	lockPath := filepath.Join(dir, tupleHash+".lock")
	m, _ := workKeyLocks.LoadOrStore(lockPath, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return withFlock(dir, lockPath, fn)
}

func readWorkKeyRecord(stateRoot, tupleHash, lineage, principalID, family, key string) (*workKeyRecord, error) {
	if filepath.Clean(stateRoot) == filepath.Clean(stateDir()) {
		if rt, ok, err := openRuntimePG(context.Background()); err != nil {
			return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unreadable"}, "idempotency record could not be read")
		} else if ok {
			srec, gerr := rt.runs.GetIdempotencyKey(context.Background(), "work", tupleHash)
			if gerr != nil {
				return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unreadable"}, "idempotency record could not be read")
			}
			if srec == nil {
				return nil, nil
			}
			var rec workKeyRecord
			if json.Unmarshal(srec.Result, &rec) != nil ||
				rec.V != qmpVersion ||
				rec.Lineage != lineage ||
				rec.PrincipalID != principalID ||
				rec.Family != family ||
				rec.Key != key ||
				rec.RequestDigest == "" ||
				(rec.State != workKeyStatePending && rec.State != workKeyStateDone) {
				return nil, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord},
					"idempotency record for key %q is corrupt", key)
			}
			if rec.ErrorCode != "" {
				if _, ok := qmpCatalog[rec.ErrorCode]; !ok {
					return nil, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord},
						"idempotency record for key %q has unknown error code", key)
				}
			}
			return &rec, nil
		}
	}
	path := workKeyPath(stateRoot, tupleHash)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unreadable"}, "idempotency record could not be read")
	}
	var rec workKeyRecord
	if json.Unmarshal(b, &rec) != nil ||
		rec.V != qmpVersion ||
		rec.Lineage != lineage ||
		rec.PrincipalID != principalID ||
		rec.Family != family ||
		rec.Key != key ||
		rec.RequestDigest == "" ||
		(rec.State != workKeyStatePending && rec.State != workKeyStateDone) {
		return nil, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord},
			"idempotency record for key %q is corrupt", key)
	}
	if rec.ErrorCode != "" {
		if _, ok := qmpCatalog[rec.ErrorCode]; !ok {
			return nil, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord},
				"idempotency record for key %q has unknown error code", key)
		}
	}
	return &rec, nil
}

func writeWorkKeyRecord(stateRoot, tupleHash string, rec workKeyRecord) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if filepath.Clean(stateRoot) == filepath.Clean(stateDir()) {
		if rt, ok, rerr := openRuntimePG(context.Background()); rerr != nil {
			return rerr
		} else if ok {
			state := store.IdempotencyKeyPending
			if rec.State == workKeyStateDone {
				state = store.IdempotencyKeyDone
			}
			return rt.runs.PutIdempotencyKey(context.Background(), store.IdempotencyKeyRecord{
				V:             rec.V,
				Family:        "work",
				Key:           tupleHash,
				RequestDigest: rec.RequestDigest,
				ID:            rec.RunID,
				State:         state,
				Result:        json.RawMessage(b),
				CreatedAt:     rec.AcceptedAt,
				DoneAt:        rec.DoneAt,
			})
		}
	}
	return writeAtomicPrivate(workKeyPath(stateRoot, tupleHash), append(b, '\n'))
}

func workKeyExists(stateRoot, tupleHash string) (bool, error) {
	if filepath.Clean(stateRoot) == filepath.Clean(stateDir()) {
		if rt, ok, err := openRuntimePG(context.Background()); err != nil {
			return false, err
		} else if ok {
			srec, gerr := rt.runs.GetIdempotencyKey(context.Background(), "work", tupleHash)
			if gerr != nil {
				return false, gerr
			}
			return srec != nil, nil
		}
	}
	_, err := os.Stat(workKeyPath(stateRoot, tupleHash))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func deleteWorkKeyRecord(stateRoot, tupleHash string) {
	if filepath.Clean(stateRoot) == filepath.Clean(stateDir()) {
		if rt, ok, err := openRuntimePG(context.Background()); err != nil {
			return
		} else if ok {
			_ = rt.runs.DeleteIdempotencyKey(context.Background(), "work", tupleHash)
			return
		}
	}
	_ = os.Remove(workKeyPath(stateRoot, tupleHash))
}

func workCanonicalPayloadDigest(payload any) (string, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	b = compatjson.OldView(b) // a digest must not move when keys gain a second name (issue 434, B1)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return sha256Hex(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

func resolveWorkWriteStateDir(opts WorkWriteOptions) (string, error) {
	live := filepath.Clean(stateDir())
	if opts.StateDir == "" {
		return live, nil
	}
	want := filepath.Clean(opts.StateDir)
	if want != live {
		return "", qmpErr(qmpUnavailable, map[string]any{"reason": "state_dir_mismatch"},
			"write state directory must match active QUARTERMASTER_STATE_DIR")
	}
	return live, nil
}

func resolveWorkWriteLineage(stateRoot string, opts WorkWriteOptions, rt *pgRuntime) (string, error) {
	if opts.InstallationLineage != "" {
		return opts.InstallationLineage, nil
	}
	if rt != nil {
		return pgWorkInstallationLineage(rt)
	}
	return WorkInstallationLineage(stateRoot)
}

func workWriteNow(opts WorkWriteOptions) time.Time {
	if opts.Now != nil {
		return opts.Now().UTC()
	}
	return time.Now().UTC()
}

func keyConflictErr(op, key string) *qmpError {
	return qmpErr(qmpKeyConflict,
		map[string]any{"op": op, "key": key},
		"idempotency key %q is already bound to a different %s payload; mint a new key", key, op)
}

func replayDoneRecord(rec *workKeyRecord, lineage string) (WorkAdmissionEnvelope, error) {
	if rec.ErrorCode != "" {
		details := make(map[string]any, len(rec.ErrorDetails))
		for k, v := range rec.ErrorDetails {
			details[k] = v
		}
		return WorkAdmissionEnvelope{}, qmpErr(rec.ErrorCode, details, "%s", rec.ErrorMessage)
	}
	if rec.Admission == nil {
		return WorkAdmissionEnvelope{}, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord},
			"idempotency record for key %q is missing its admission payload", rec.Key)
	}
	adm := *rec.Admission
	adm.Deduped = true
	return WorkAdmissionEnvelope{
		V:                   qmpVersion,
		Kind:                WorkEnvelopeKindAdmission,
		Op:                  rec.Op,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		Admission:           adm,
	}, nil
}

// ---------------------------------------------------------------------------
// SubmitWorkRun: bounded goal + single-target STATUS submission

func validateSubmitVerbPolicy(verb string) (string, error) {
	if err := checkForbiddenVerbSyntax(verb); err != nil {
		return "", err
	}
	upper := strings.ToUpper(strings.TrimSpace(verb))
	switch upper {
	case JobVerbStatus:
		return JobVerbStatus, nil
	case JobVerbClose:
		return "", qmpErr(qmpUnsupportedAuthority,
			map[string]any{
				"verb":               JobVerbClose,
				"reason":             "delegated_close_disabled",
				"required_authority": WorkAuthorityV2,
				"required_stage":     "V2-Auth",
				"required_gate":      "D1",
				"exempt_admissions":  0,
				"close_admissions":   0,
			},
			"Delegated CLOSE is unconditionally disabled under V2-Auth (D1 Option 2); close via standalone verifier close or provisioned direct operator evaluation")
	case JobVerbMerge, JobVerbDispatch:
		return "", qmpErr(qmpUnsupportedAuthority,
			map[string]any{"verb": upper, "required_authority": "authoritative_v2", "required_gate": "conditional_sink_admission"},
			"verb %s is refused on unified work submit until authoritative transition gates are enabled", upper)
	case JobVerbHold, JobVerbResume, JobVerbStop:
		return "", qmpErr(qmpUnsupportedAuthority,
			map[string]any{"verb": upper, "reason": "verb_held_on_existing_command", "required_gate": "management_verb_policy"},
			"verb %s is not admitted on unified work submit; use the dedicated existing command", upper)
	default:
		return "", qmpErr(qmpInvalidRequest,
			map[string]any{"field": "verb", "reason": "unknown_verb"},
			"unsupported verb %q on unified work submit (admitted: STATUS)", upper)
	}
}

// SubmitWorkRun validates caller authorization, closed request semantics, and
// admission policy, then durably admits a bounded goal or single-target STATUS
// run under a scoped hashed idempotency key.
func SubmitWorkRun(req WorkSubmitRequest, opts WorkWriteOptions) (WorkAdmissionEnvelope, error) {
	now := workWriteNow(opts)
	family := WorkFamilySubmitGoal
	if strings.TrimSpace(req.Kind) == WorkRunKindVerb {
		family = WorkFamilySubmitVerb
	}

	// 1. Live caller authorization & revocation check BEFORE touching any key or store.
	if err := checkWorkCallerAuth(opts, WorkOpRunSubmit, family, now); err != nil {
		return WorkAdmissionEnvelope{}, err
	}

	// 2. Envelope header validation.
	if err := qmpCheckVersion(req.V); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if req.Op != "" && req.Op != WorkOpRunSubmit {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "op", "expected": WorkOpRunSubmit},
			"unexpected op %q (want %s)", req.Op, WorkOpRunSubmit)
	}
	corr, err := validateWorkClientKey("correlation_tag", req.CorrelationTag, false)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	// If an idempotency key was supplied, reject malformed syntax up front even
	// on refused verbs; require non-empty key once the operation is admitted.
	if strings.TrimSpace(req.IdempotencyKey) != "" {
		if _, err := validateWorkClientKey("idempotency_key", req.IdempotencyKey, true); err != nil {
			return WorkAdmissionEnvelope{}, err
		}
	}

	kind := strings.TrimSpace(req.Kind)
	switch kind {
	case WorkRunKindGoal:
		return submitWorkGoal(req, corr, opts, now)
	case WorkRunKindVerb:
		return submitWorkVerb(req, corr, opts, now)
	default:
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "kind", "allowed": []string{WorkRunKindGoal, WorkRunKindVerb}},
			"invalid run kind %q (want goal or verb)", kind)
	}
}

// workSinglePRURLRE strictly anchors a single GitHub PR URL with no trailing
// path, query, fragment, whitespace, or control characters.
var workSinglePRURLRE = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+)/pull/([1-9][0-9]*)$`)

func validateWorkTaskID(field, raw string) (string, error) {
	if _, err := qmpText(field, raw, 128); err != nil {
		return "", err
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%s must not contain control characters", field)
	}
	task := strings.TrimSpace(raw)
	if task == "" {
		return "", nil
	}
	if !taskName.MatchString(task) || strings.Contains(task, "..") {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "invalid task id %q", task)
	}
	return task, nil
}

func validateWorkStatusTarget(raw string) (string, error) {
	if _, err := qmpText("target", raw, 256); err != nil {
		return "", err
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", qmpErr(qmpInvalidRequest,
			map[string]any{"field": "target", "reason": "invalid_target"},
			"target must not contain control characters")
	}
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", qmpErr(qmpInvalidRequest,
			map[string]any{"field": "target", "reason": "single_target_required"},
			"STATUS requires a single explicit target (<task> or GitHub PR URL); fleet STATUS is not admitted")
	}
	if strings.IndexFunc(target, func(r rune) bool { return r <= 0x20 || r == 0x7f }) >= 0 {
		return "", qmpErr(qmpInvalidRequest,
			map[string]any{"field": "target", "reason": "invalid_target"},
			"STATUS target must be a single task id or GitHub PR URL without whitespace")
	}
	if taskName.MatchString(target) && !strings.Contains(target, "..") {
		return target, nil
	}
	if m := workSinglePRURLRE.FindStringSubmatch(target); m != nil {
		owner, repo := m[1], m[2]
		if owner != "." && repo != "." && !strings.Contains(owner, "..") && !strings.Contains(repo, "..") {
			return target, nil
		}
	}
	return "", qmpErr(qmpInvalidRequest,
		map[string]any{"field": "target", "reason": "invalid_target"},
		"invalid target %q (want single task id or anchored GitHub PR URL)", target)
}

func submitWorkGoal(req WorkSubmitRequest, corr string, opts WorkWriteOptions, now time.Time) (WorkAdmissionEnvelope, error) {
	key, err := validateWorkClientKey("idempotency_key", req.IdempotencyKey, true)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	goal, err := qmpText("goal", strings.TrimSpace(req.Goal), delegationMaxGoalRunes)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if goal == "" {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "goal"}, "goal is required")
	}
	task, err := validateWorkTaskID(compatTaskKey, req.Task)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if opts.Caller.TaskScope != "" && task != opts.Caller.TaskScope {
		return WorkAdmissionEnvelope{}, qmpErr(qmpNotAuthorized,
			map[string]any{"reason": compatOutsideTaskScope},
			"worker caller may only submit goals for its own task %s", opts.Caller.TaskScope)
	}

	digest, err := workCanonicalPayloadDigest(struct {
		Kind string `json:"kind"`
		Goal string `json:"goal"`
		Task string `json:"bead"` // compat: phase B (#434)
	}{Kind: WorkRunKindGoal, Goal: goal, Task: task})
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}

	stateRoot, err := resolveWorkWriteStateDir(opts)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	rt, pg, perr := openWorkRuntimePG(stateRoot)
	if perr != nil {
		return WorkAdmissionEnvelope{}, qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres run store unavailable")
	}
	if !pg {
		if err := ensurePrivateDir(stateRoot); err != nil {
			return WorkAdmissionEnvelope{}, err
		}
	}
	lineage, err := resolveWorkWriteLineage(stateRoot, opts, rt)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	tupleHash := WorkScopedKeyHash(lineage, opts.Caller.PrincipalID, WorkFamilySubmitGoal, key)

	createdBy := oneLine(opts.Caller.ActorName)
	if createdBy == "" {
		createdBy = qmpKindCoordinator
	}

	var out WorkAdmissionEnvelope
	err = withWorkKeyLock(stateRoot, tupleHash, func() error {
		rec, rerr := readWorkKeyRecord(stateRoot, tupleHash, lineage, opts.Caller.PrincipalID, WorkFamilySubmitGoal, key)
		if rerr != nil {
			return rerr
		}
		if rec != nil {
			if opts.Caller.TaskScope != "" && rec.TargetTask != opts.Caller.TaskScope {
				return qmpErr(qmpNotAuthorized,
					map[string]any{"reason": compatOutsideTaskScope},
					"caller is not authorized to replay submission outside its task scope")
			}
			if rec.RequestDigest != digest {
				return keyConflictErr(WorkOpRunSubmit, key)
			}
			if rec.State == workKeyStateDone {
				out, rerr = replayDoneRecord(rec, lineage)
				return rerr
			}
		}

		fresh := rec == nil
		if fresh {
			nativeID, aerr := mintUnusedDelegationID()
			if aerr != nil {
				return aerr
			}
			runID, cerr := CanonicalDelegationRunID(nativeID)
			if cerr != nil {
				return cerr
			}
			rec = &workKeyRecord{
				V:              qmpVersion,
				Lineage:        lineage,
				PrincipalID:    opts.Caller.PrincipalID,
				Family:         WorkFamilySubmitGoal,
				Op:             WorkOpRunSubmit,
				Key:            key,
				CorrelationTag: corr,
				RequestDigest:  digest,
				State:          workKeyStatePending,
				RunID:          runID,
				RunKind:        WorkRunKindGoal,
				NativeID:       nativeID,
				TargetTask:     task,
				LegacyRef: WorkLegacyRef{
					Store:     WorkRunStoreDelegations,
					ID:        nativeID,
					AliasUsed: false,
				},
				AcceptedAt: now,
			}
			if werr := writeWorkKeyRecord(stateRoot, tupleHash, *rec); werr != nil {
				return werr
			}
			if opts.OnAfterKeyPending != nil {
				if herr := opts.OnAfterKeyPending(); herr != nil {
					return herr
				}
			}
		}

		spec := DelegationSpec{
			Version:   delegationSchemaVersion,
			ID:        rec.NativeID,
			Goal:      goal,
			Task:      task,
			CreatedBy: createdBy,
			CreatedAt: rec.AcceptedAt.UTC(),
		}
		d, existed, werr := writeDelegationAtReservedID(spec, opts.OnAfterNativeEvents)
		if werr != nil {
			return werr
		}
		if opts.OnAfterNativeWrite != nil {
			if herr := opts.OnAfterNativeWrite(); herr != nil {
				return herr
			}
		}

		acceptedAt := rec.AcceptedAt.UTC()
		if !d.CreatedAt.IsZero() {
			acceptedAt = d.CreatedAt.UTC()
		}
		legCopy := rec.LegacyRef
		adm := WorkAdmission{
			Status:         WorkAdmissionStatusAccepted,
			RunID:          rec.RunID,
			RunKind:        WorkRunKindGoal,
			LegacyRef:      &legCopy,
			IdempotencyKey: key,
			AcceptedAt:     acceptedAt,
			Deduped:        false,
		}
		doneAt := now
		rec.State = workKeyStateDone
		rec.AcceptedAt = acceptedAt
		rec.Admission = &adm
		rec.DoneAt = &doneAt
		if cerr := writeWorkKeyRecord(stateRoot, tupleHash, *rec); cerr != nil {
			return cerr
		}

		respAdm := adm
		respAdm.Deduped = existed
		out = WorkAdmissionEnvelope{
			V:                   qmpVersion,
			Kind:                WorkEnvelopeKindAdmission,
			Op:                  WorkOpRunSubmit,
			InstallationLineage: lineage,
			AuthorityGrade:      WorkAuthorityLocalStore,
			Admission:           respAdm,
		}
		return nil
	})
	return out, err
}

func submitWorkVerb(req WorkSubmitRequest, corr string, opts WorkWriteOptions, now time.Time) (WorkAdmissionEnvelope, error) {
	verb, err := validateSubmitVerbPolicy(req.Verb)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	key, err := validateWorkClientKey("idempotency_key", req.IdempotencyKey, true)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	target, err := validateWorkStatusTarget(req.Target)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	why, err := qmpText("why", strings.TrimSpace(req.Why), delegationMaxTextRunes)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if opts.Caller.TaskScope != "" && target != opts.Caller.TaskScope {
		return WorkAdmissionEnvelope{}, qmpErr(qmpNotAuthorized,
			map[string]any{"reason": compatOutsideTaskScope},
			"worker caller may only submit STATUS for its own task %s", opts.Caller.TaskScope)
	}

	targetTask := ""
	if taskName.MatchString(target) {
		targetTask = target
	}

	digest, err := workCanonicalPayloadDigest(struct {
		Kind   string `json:"kind"`
		Verb   string `json:"verb"`
		Target string `json:"target"`
		Why    string `json:"why"`
	}{Kind: WorkRunKindVerb, Verb: verb, Target: target, Why: why})
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}

	stateRoot, err := resolveWorkWriteStateDir(opts)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	rt, pg, perr := openWorkRuntimePG(stateRoot)
	if perr != nil {
		return WorkAdmissionEnvelope{}, qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres run store unavailable")
	}
	if !pg {
		if err := ensurePrivateDir(stateRoot); err != nil {
			return WorkAdmissionEnvelope{}, err
		}
	}
	lineage, err := resolveWorkWriteLineage(stateRoot, opts, rt)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	tupleHash := WorkScopedKeyHash(lineage, opts.Caller.PrincipalID, WorkFamilySubmitVerb, key)

	by := oneLine(opts.Caller.ActorName)
	if by == "" {
		by = qmpKindCoordinator
	}
	// Derive a principal+lineage+case-scoped 64-char internal job key matching
	// jobKeyRE so distinct principals or case-variant keys never collide on
	// JobSpec.digest() while remaining 100% readable by prior binaries.
	internalKey := "wk-" + tupleHash[:61]
	jobReq := JobRequest{
		Verb:   verb,
		Target: target,
		Why:    why,
		Class:  -1,
		By:     by,
	}
	spec := JobSpec{
		Version:   jobSchemaVersion,
		Key:       internalKey,
		Request:   jobReq,
		CreatedAt: now,
	}
	nativeID, err := spec.digest()
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	spec.ID = nativeID
	runID, err := CanonicalJobRunID(nativeID)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}

	var out WorkAdmissionEnvelope
	err = withWorkKeyLock(stateRoot, tupleHash, func() error {
		rec, rerr := readWorkKeyRecord(stateRoot, tupleHash, lineage, opts.Caller.PrincipalID, WorkFamilySubmitVerb, key)
		if rerr != nil {
			return rerr
		}
		if rec != nil {
			if opts.Caller.TaskScope != "" && rec.TargetTask != opts.Caller.TaskScope {
				return qmpErr(qmpNotAuthorized,
					map[string]any{"reason": compatOutsideTaskScope},
					"caller is not authorized to replay submission outside its task scope")
			}
			if rec.RequestDigest != digest {
				return keyConflictErr(WorkOpRunSubmit, key)
			}
			if rec.State == workKeyStateDone {
				out, rerr = replayDoneRecord(rec, lineage)
				return rerr
			}
		}

		fresh := rec == nil
		if fresh {
			rec = &workKeyRecord{
				V:              qmpVersion,
				Lineage:        lineage,
				PrincipalID:    opts.Caller.PrincipalID,
				Family:         WorkFamilySubmitVerb,
				Op:             WorkOpRunSubmit,
				Key:            key,
				CorrelationTag: corr,
				RequestDigest:  digest,
				State:          workKeyStatePending,
				RunID:          runID,
				RunKind:        WorkRunKindVerb,
				Verb:           verb,
				NativeID:       nativeID,
				TargetTask:     targetTask,
				LegacyRef: WorkLegacyRef{
					Store:     WorkRunStoreJobs,
					ID:        nativeID,
					AliasUsed: false,
				},
				AcceptedAt: now,
			}
			// Key-before-spec ordering: persist pending record BEFORE job.json/events.jsonl.
			if werr := writeWorkKeyRecord(stateRoot, tupleHash, *rec); werr != nil {
				return werr
			}
			if opts.OnAfterKeyPending != nil {
				if herr := opts.OnAfterKeyPending(); herr != nil {
					return herr
				}
			}
		}

		spec.CreatedAt = rec.AcceptedAt.UTC()
		jv, existed, werr := writeQueuedJobWithSpec(spec, opts.OnAfterNativeEvents)
		if werr != nil {
			return werr
		}
		if opts.OnAfterNativeWrite != nil {
			if herr := opts.OnAfterNativeWrite(); herr != nil {
				return herr
			}
		}

		acceptedAt := rec.AcceptedAt.UTC()
		if !jv.CreatedAt.IsZero() {
			acceptedAt = jv.CreatedAt.UTC()
		}
		legCopy := rec.LegacyRef
		adm := WorkAdmission{
			Status:         WorkAdmissionStatusAccepted,
			RunID:          rec.RunID,
			RunKind:        WorkRunKindVerb,
			Verb:           verb,
			LegacyRef:      &legCopy,
			IdempotencyKey: key,
			AcceptedAt:     acceptedAt,
			Deduped:        false,
		}
		doneAt := now
		rec.State = workKeyStateDone
		rec.AcceptedAt = acceptedAt
		rec.Admission = &adm
		rec.DoneAt = &doneAt
		if cerr := writeWorkKeyRecord(stateRoot, tupleHash, *rec); cerr != nil {
			return cerr
		}

		respAdm := adm
		respAdm.Deduped = existed
		out = WorkAdmissionEnvelope{
			V:                   qmpVersion,
			Kind:                WorkEnvelopeKindAdmission,
			Op:                  WorkOpRunSubmit,
			InstallationLineage: lineage,
			AuthorityGrade:      WorkAuthorityLocalStore,
			Admission:           respAdm,
		}
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------------------
// CancelWorkRun: pre-admission queued-only cancel with scoped idempotency

func validateCancelTargetKind(kind string) error {
	switch strings.TrimSpace(kind) {
	case WorkCancelTargetRun:
		return nil
	case WorkCancelTargetPendingSubmission,
		WorkCancelTargetDecisionPresentation,
		WorkCancelTargetEffectSlot,
		WorkCancelTargetMessageDelivery:
		return qmpErr(qmpUnsupportedAuthority,
			map[string]any{"target_kind": strings.TrimSpace(kind), "required_authority": "authoritative_v2", "required_gate": "object_scoped_cancel"},
			"canceling %s requires authoritative cancellation support; local pre-admission cancel supports target_kind=run only", strings.TrimSpace(kind))
	default:
		return qmpErr(qmpInvalidRequest,
			map[string]any{
				"field":   "target_kind",
				"allowed": []string{WorkCancelTargetRun, WorkCancelTargetPendingSubmission, WorkCancelTargetDecisionPresentation, WorkCancelTargetEffectSlot, WorkCancelTargetMessageDelivery},
			},
			"invalid cancel target_kind %q", kind)
	}
}

// CancelWorkRun cancels a strictly queued (pre-admission) goal or verb run
// under a scoped hashed idempotency key. Running/admitted runs fail with
// 409 already_admitted; parked runs fail with 503 unsupported_authority;
// terminal runs fail with 409 invalid_transition; unseen or out-of-scope runs
// fail with uniform 404 not_found without creating any state files.
func CancelWorkRun(req WorkCancelRequest, opts WorkWriteOptions) (WorkAdmissionEnvelope, error) {
	env, err := cancelWorkRun(req, opts)
	if err == nil {
		// A queued delegation leaves Layer 2's queue now, even while its turn
		// or task coordinators are busy.
		if ref, perr := ParseLocalRunID(strings.TrimSpace(req.TargetID)); perr == nil && ref.Store == WorkRunStoreDelegations {
			notifyCoordinatorWithdrawn(ref.NativeID)
		}
	}
	return env, err
}

func cancelWorkRun(req WorkCancelRequest, opts WorkWriteOptions) (WorkAdmissionEnvelope, error) {
	now := workWriteNow(opts)

	// 1. Live caller authorization & revocation check BEFORE touching any key or store.
	if err := checkWorkCallerAuth(opts, WorkOpRunCancel, WorkFamilyRunCancel, now); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if err := qmpCheckVersion(req.V); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if req.Op != "" && req.Op != WorkOpRunCancel {
		return WorkAdmissionEnvelope{}, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "op", "expected": WorkOpRunCancel},
			"unexpected op %q (want %s)", req.Op, WorkOpRunCancel)
	}
	corr, err := validateWorkClientKey("correlation_tag", req.CorrelationTag, false)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if strings.TrimSpace(req.IdempotencyKey) != "" {
		if _, err := validateWorkClientKey("idempotency_key", req.IdempotencyKey, true); err != nil {
			return WorkAdmissionEnvelope{}, err
		}
	}
	if err := validateCancelTargetKind(req.TargetKind); err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	ref, err := ParseLocalRunID(strings.TrimSpace(req.TargetID))
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if ref.Store == WorkRunStoreAuthoritative {
		return WorkAdmissionEnvelope{}, qmpErr(qmpUnsupportedAuthority,
			map[string]any{"run_id": ref.CanonicalID, "required_authority": "authoritative_v2"},
			"authoritative run store is not enabled on this build")
	}
	key, err := validateWorkClientKey("idempotency_key", req.IdempotencyKey, true)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	reason, err := qmpText("reason", strings.TrimSpace(req.Reason), delegationMaxTextRunes)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	if reason == "" {
		reason = "canceled"
	}

	digest, err := workCanonicalPayloadDigest(struct {
		TargetKind string `json:"target_kind"`
		TargetID   string `json:"target_id"`
		Reason     string `json:"reason"`
	}{TargetKind: WorkCancelTargetRun, TargetID: ref.CanonicalID, Reason: reason})
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}

	stateRoot, err := resolveWorkWriteStateDir(opts)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	// Under legacy mode, if state dir does not exist on disk no run or prior
	// cancel key can exist: return 404 not_found without creating any directory
	// or lock file. Under Postgres, runs and keys live in the database even when
	// stateRoot has never been materialized on disk.
	rt, pg, perr := openWorkRuntimePG(stateRoot)
	if perr != nil {
		return WorkAdmissionEnvelope{}, qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres run store unavailable")
	}
	if !pg {
		if _, serr := os.Stat(stateRoot); errors.Is(serr, fs.ErrNotExist) {
			return WorkAdmissionEnvelope{}, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
		} else if serr != nil {
			return WorkAdmissionEnvelope{}, qmpErr(qmpUnavailable, map[string]any{"reason": "unreadable_state_dir"}, "state directory could not be inspected")
		}
	}

	lineage, err := resolveWorkWriteLineage(stateRoot, opts, rt)
	if err != nil {
		return WorkAdmissionEnvelope{}, err
	}
	tupleHash := WorkScopedKeyHash(lineage, opts.Caller.PrincipalID, WorkFamilyRunCancel, key)

	// Fast inert check: if no key record exists yet AND target is absent or
	// corrupt, fail closed before creating <state>/keys/work/.
	if exists, kerr := workKeyExists(stateRoot, tupleHash); kerr == nil && !exists {
		if _, gerr := GetRunLocal(req.TargetID, WorkRunOptions{
			StateDir:            stateRoot,
			Now:                 now,
			InstallationLineage: lineage,
			TaskScope:           opts.Caller.TaskScope,
		}); gerr != nil {
			return WorkAdmissionEnvelope{}, gerr
		}
	}

	actorBy := oneLine(opts.Caller.ActorName)
	if actorBy == "" {
		actorBy = qmpKindCoordinator
	}

	var out WorkAdmissionEnvelope
	err = withWorkKeyLock(stateRoot, tupleHash, func() error {
		rec, rerr := readWorkKeyRecord(stateRoot, tupleHash, lineage, opts.Caller.PrincipalID, WorkFamilyRunCancel, key)
		if rerr != nil {
			return rerr
		}
		if rec != nil {
			if opts.Caller.TaskScope != "" && rec.TargetTask != opts.Caller.TaskScope {
				return qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
			}
			if rec.RequestDigest != digest {
				return keyConflictErr(WorkOpRunCancel, key)
			}
			if rec.State == workKeyStateDone {
				out, rerr = replayDoneRecord(rec, lineage)
				return rerr
			}
		}

		// Strictly validate target existence, scope, and record integrity.
		obs, gerr := GetRunLocal(req.TargetID, WorkRunOptions{
			StateDir:            stateRoot,
			Now:                 now,
			InstallationLineage: lineage,
			TaskScope:           opts.Caller.TaskScope,
		})
		if gerr != nil {
			return gerr
		}

		fresh := rec == nil
		if fresh {
			if obs.Terminal {
				return qmpErr(qmpInvalidTransition,
					map[string]any{"run_id": ref.CanonicalID, "current_state": obs.State, "canceled": obs.Canceled, "allowed": []string{DelegationQueued}},
					"run %s is already %s and cannot be canceled", ref.CanonicalID, obs.State)
			}
			if obs.State == DelegationRunning || (ref.Store == WorkRunStoreJobs && obs.State == JobStateParked && obs.Authorization.Status != WorkAuthRequested && obs.Authorization.Status != WorkAuthNotRequired) {
				return recordCancelAlreadyAdmitted(stateRoot, tupleHash, lineage, opts.Caller.PrincipalID, key, corr, digest, ref, obs, actorBy, reason, now)
			}
			if obs.State == DelegationParked {
				return qmpErr(qmpUnsupportedAuthority,
					map[string]any{"run_id": ref.CanonicalID, "state": obs.State, "required_authority": "authoritative_v2", "required_gate": "object_scoped_cancel"},
					"canceling a parked run requires authoritative cancellation support; pre-admission cancel applies to queued runs only")
			}

			rec = &workKeyRecord{
				V:              qmpVersion,
				Lineage:        lineage,
				PrincipalID:    opts.Caller.PrincipalID,
				Family:         WorkFamilyRunCancel,
				Op:             WorkOpRunCancel,
				Key:            key,
				CorrelationTag: corr,
				RequestDigest:  digest,
				State:          workKeyStatePending,
				RunID:          ref.CanonicalID,
				RunKind:        ref.Kind,
				Verb:           obs.Verb,
				NativeID:       ref.NativeID,
				TargetTask:     obs.Task,
				ActorBy:        actorBy,
				Reason:         reason,
				LegacyRef:      *ref.LegacyRef,
				AcceptedAt:     now,
			}
			if werr := writeWorkKeyRecord(stateRoot, tupleHash, *rec); werr != nil {
				return werr
			}
			if opts.OnAfterKeyPending != nil {
				if herr := opts.OnAfterKeyPending(); herr != nil {
					return herr
				}
			}
		}

		acceptedAt := rec.AcceptedAt.UTC()
		matchActor := rec.ActorBy
		if matchActor == "" {
			matchActor = actorBy
		}
		matchReason := rec.Reason
		if matchReason == "" {
			matchReason = reason
		}
		existed, cerr := executePreAdmissionCancel(ref, matchReason, matchActor, acceptedAt, fresh)
		if cerr != nil {
			if qe, ok := asQMPError(cerr); ok {
				if qe.Code == qmpAlreadyAdmitted {
					return persistCancelErrorWinner(stateRoot, tupleHash, rec, qe, now)
				}
				if qe.Code == qmpInvalidTransition || qe.Code == qmpUnsupportedAuthority || qe.Code == qmpNotFound {
					deleteWorkKeyRecord(stateRoot, tupleHash)
					return cerr
				}
			}
			if fresh {
				deleteWorkKeyRecord(stateRoot, tupleHash)
			}
			return cerr
		}
		if !existed && opts.OnAfterNativeWrite != nil {
			if herr := opts.OnAfterNativeWrite(); herr != nil {
				return herr
			}
		}

		legCopy := rec.LegacyRef
		adm := WorkAdmission{
			Status:         WorkAdmissionStatusCanceled,
			RunID:          rec.RunID,
			RunKind:        rec.RunKind,
			Verb:           rec.Verb,
			LegacyRef:      &legCopy,
			IdempotencyKey: key,
			AcceptedAt:     acceptedAt,
			Deduped:        false,
		}
		doneAt := now
		rec.State = workKeyStateDone
		rec.Admission = &adm
		rec.DoneAt = &doneAt
		if werr := writeWorkKeyRecord(stateRoot, tupleHash, *rec); werr != nil {
			return werr
		}

		respAdm := adm
		respAdm.Deduped = existed
		out = WorkAdmissionEnvelope{
			V:                   qmpVersion,
			Kind:                WorkEnvelopeKindAdmission,
			Op:                  WorkOpRunCancel,
			InstallationLineage: lineage,
			AuthorityGrade:      WorkAuthorityLocalStore,
			Admission:           respAdm,
		}
		return nil
	})
	return out, err
}

func delegationCanceledBySelf(d Delegation, reason, actorBy string, acceptedAt time.Time) bool {
	if !d.Canceled || d.FinishedAt == nil || !d.FinishedAt.UTC().Equal(acceptedAt) {
		return false
	}
	wantBy := oneLine(actorBy)
	for i := len(d.Events) - 1; i >= 0; i-- {
		ev := d.Events[i]
		if ev.Canceled && ev.At.UTC().Equal(acceptedAt) {
			return ev.By == wantBy && ev.Summary == reason
		}
	}
	return false
}

func jobCanceledBySelf(jv JobView, reason, actorBy string, acceptedAt time.Time) bool {
	if !jv.Canceled || jv.FinishedAt == nil || !jv.FinishedAt.UTC().Equal(acceptedAt) {
		return false
	}
	wantBy := oneLine(actorBy)
	wantWhy := "canceled by " + wantBy + ": " + oneLine(reason)
	return jv.By == wantBy && jv.Why == wantWhy
}

func executePreAdmissionCancel(ref WorkRunRef, reason, actorBy string, acceptedAt time.Time, fresh bool) (alreadyAppliedBySelf bool, err error) {
	if ref.Store == WorkRunStoreDelegations {
		d, prevState, cerr := cancelDelegationIfQueued(ref.NativeID, reason, actorBy, acceptedAt)
		if cerr == nil {
			return false, nil
		}
		if errors.Is(cerr, errDelegationNotFound) {
			return false, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
		}
		if errors.Is(cerr, errDelegationTerminal) {
			if !fresh && delegationCanceledBySelf(d, reason, actorBy, acceptedAt) {
				return true, nil
			}
			return false, qmpErr(qmpInvalidTransition,
				map[string]any{"run_id": ref.CanonicalID, "current_state": d.State, "canceled": d.Canceled, "allowed": []string{DelegationQueued}},
				"run %s is already %s and cannot be canceled", ref.CanonicalID, d.State)
		}
		if errors.Is(cerr, errDelegationNotQueued) {
			if prevState == DelegationParked {
				return false, qmpErr(qmpUnsupportedAuthority,
					map[string]any{"run_id": ref.CanonicalID, "state": prevState, "required_authority": "authoritative_v2", "required_gate": "object_scoped_cancel"},
					"canceling a parked run requires authoritative cancellation support; pre-admission cancel applies to queued runs only")
			}
			return false, qmpErr(qmpAlreadyAdmitted,
				map[string]any{"run_id": ref.CanonicalID, "state": prevState},
				"run %s is already %s and cannot be canceled pre-admission", ref.CanonicalID, prevState)
		}
		return false, cerr
	}

	jv, prevState, _, cerr := cancelQueuedJob(ref.NativeID, reason, actorBy, acceptedAt)
	if cerr == nil {
		return false, nil
	}
	if errors.Is(cerr, errJobNotFound) {
		return false, qmpErr(qmpNotFound, nil, "run %s not found", ref.CanonicalID)
	}
	if errors.Is(cerr, errJobTerminal) {
		if !fresh && jobCanceledBySelf(jv, reason, actorBy, acceptedAt) {
			return true, nil
		}
		return false, qmpErr(qmpInvalidTransition,
			map[string]any{"run_id": ref.CanonicalID, "current_state": jv.State, "canceled": jv.Canceled, "allowed": []string{JobStateQueued}},
			"run %s is already %s and cannot be canceled", ref.CanonicalID, jv.State)
	}
	if errors.Is(cerr, errJobParked) {
		return false, qmpErr(qmpUnsupportedAuthority,
			map[string]any{"run_id": ref.CanonicalID, "state": prevState, "required_authority": "authoritative_v2", "required_gate": "object_scoped_cancel"},
			"canceling a parked run requires authoritative cancellation support; pre-admission cancel applies to queued runs only")
	}
	if errors.Is(cerr, errJobAlreadyAdmitted) {
		return false, qmpErr(qmpAlreadyAdmitted,
			map[string]any{"run_id": ref.CanonicalID, "slot_id": "slot-1", "state": prevState},
			"run %s is already admitted (%s) and cannot be canceled pre-admission", ref.CanonicalID, prevState)
	}
	return false, cerr
}

func recordCancelAlreadyAdmitted(
	stateRoot, tupleHash, lineage, principalID, key, corr, digest string,
	ref WorkRunRef,
	obs WorkRunEnvelope,
	actorBy, reason string,
	now time.Time,
) error {
	details := map[string]any{"run_id": ref.CanonicalID, "state": obs.State}
	if ref.Store == WorkRunStoreJobs {
		details["slot_id"] = "slot-1"
	}
	qe := qmpErr(qmpAlreadyAdmitted, details,
		"run %s is already admitted (%s) and cannot be canceled pre-admission", ref.CanonicalID, obs.State)
	rec := &workKeyRecord{
		V:              qmpVersion,
		Lineage:        lineage,
		PrincipalID:    principalID,
		Family:         WorkFamilyRunCancel,
		Op:             WorkOpRunCancel,
		Key:            key,
		CorrelationTag: corr,
		RequestDigest:  digest,
		State:          workKeyStatePending,
		RunID:          ref.CanonicalID,
		RunKind:        ref.Kind,
		Verb:           obs.Verb,
		NativeID:       ref.NativeID,
		TargetTask:     obs.Task,
		ActorBy:        actorBy,
		Reason:         reason,
		LegacyRef:      *ref.LegacyRef,
		AcceptedAt:     now,
	}
	return persistCancelErrorWinner(stateRoot, tupleHash, rec, qe, now)
}

func persistCancelErrorWinner(stateRoot, tupleHash string, rec *workKeyRecord, qe *qmpError, now time.Time) error {
	doneAt := now
	rec.State = workKeyStateDone
	rec.ErrorCode = qe.Code
	rec.ErrorMessage = qe.Message
	rec.ErrorDetails = qe.Details
	rec.DoneAt = &doneAt
	if werr := writeWorkKeyRecord(stateRoot, tupleHash, *rec); werr != nil {
		return werr
	}
	return qe
}
