package waitauthority

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
)

// ProtocolVersion is the wire envelope version ("v").
const ProtocolVersion = 1

// Code is a unified protocol error code matching the 27-code error catalog.
type Code string

const (
	CodeInvalidRequest       Code = "invalid_request"
	CodeInvalidResult        Code = "invalid_result"
	CodeInvalidOption        Code = "invalid_option"
	CodeUnsupportedVersion   Code = "unsupported_version"
	CodeCursorInvalid        Code = "cursor_invalid"
	CodeNotAuthorized        Code = "not_authorized"
	CodeAboveLevel           Code = "above_level"
	CodeNotFound             Code = "not_found"
	CodeKeyConflict          Code = "key_conflict"
	CodeInvalidTransition    Code = "invalid_transition"
	CodeAlreadyAdmitted      Code = "already_admitted"
	CodeEffectIndeterminate  Code = "effect_indeterminate"
	CodeCloseUnproven        Code = "close_unproven"
	CodePendingObligation    Code = "pending_obligation"
	CodeDecisionAlreadyOpen  Code = "decision_already_open"
	CodeDecisionRevised      Code = "decision_revised"
	CodeDecisionNotOpen      Code = "decision_not_open"
	CodeAlreadyAnswered      Code = "already_answered"
	CodeNonceSpent           Code = "nonce_spent"
	CodeWorkerWorking        Code = "worker_working"
	CodeLeaseHeld            Code = "lease_held"
	CodeDecisionExpired      Code = "decision_expired"
	CodeMessageExpired       Code = "message_expired"
	CodeCursorExpired        Code = "cursor_expired"
	CodeNonceExpired         Code = "nonce_expired"
	CodeUnavailable          Code = "unavailable"
	CodeUnsupportedAuthority Code = "unsupported_authority"
)

// CLI exit status groups for protocol errors.
const (
	ExitInvalid      = 10
	ExitNotFound     = 11
	ExitConflict     = 12
	ExitGone         = 13
	ExitNotPermitted = 14
	ExitUnavailable  = 15
)

// CodeSpec binds each protocol error code to its HTTP status, CLI exit code,
// and retryability flag.
type CodeSpec struct {
	HTTP      int
	Exit      int
	Retryable bool
}

// ErrorCatalog is the complete 27-code protocol error catalog.
var ErrorCatalog = map[Code]CodeSpec{
	CodeInvalidRequest:       {HTTP: http.StatusBadRequest, Exit: ExitInvalid, Retryable: false},
	CodeInvalidResult:        {HTTP: http.StatusBadRequest, Exit: ExitInvalid, Retryable: false},
	CodeInvalidOption:        {HTTP: http.StatusBadRequest, Exit: ExitInvalid, Retryable: false},
	CodeUnsupportedVersion:   {HTTP: http.StatusBadRequest, Exit: ExitInvalid, Retryable: false},
	CodeCursorInvalid:        {HTTP: http.StatusBadRequest, Exit: ExitInvalid, Retryable: false},
	CodeNotAuthorized:        {HTTP: http.StatusForbidden, Exit: ExitNotPermitted, Retryable: false},
	CodeAboveLevel:           {HTTP: http.StatusForbidden, Exit: ExitNotPermitted, Retryable: false},
	CodeNotFound:             {HTTP: http.StatusNotFound, Exit: ExitNotFound, Retryable: false},
	CodeKeyConflict:          {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeInvalidTransition:    {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeAlreadyAdmitted:      {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeEffectIndeterminate:  {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeCloseUnproven:        {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodePendingObligation:    {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeDecisionAlreadyOpen:  {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeDecisionRevised:      {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeDecisionNotOpen:      {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeAlreadyAnswered:      {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeNonceSpent:           {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeWorkerWorking:        {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: false},
	CodeLeaseHeld:            {HTTP: http.StatusConflict, Exit: ExitConflict, Retryable: true},
	CodeDecisionExpired:      {HTTP: http.StatusGone, Exit: ExitGone, Retryable: false},
	CodeMessageExpired:       {HTTP: http.StatusGone, Exit: ExitGone, Retryable: false},
	CodeCursorExpired:        {HTTP: http.StatusGone, Exit: ExitGone, Retryable: false},
	CodeNonceExpired:         {HTTP: http.StatusGone, Exit: ExitGone, Retryable: false},
	CodeUnavailable:          {HTTP: http.StatusServiceUnavailable, Exit: ExitUnavailable, Retryable: true},
	CodeUnsupportedAuthority: {HTTP: http.StatusServiceUnavailable, Exit: ExitUnavailable, Retryable: false},
}

// ProtocolError is a structured protocol error returned by ApplyWait.
type ProtocolError struct {
	Code      Code           `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`

	// InternalReason records private diagnostic context (e.g. "nonce_spent" when
	// wire output is redacted to generic 403 not_authorized for a Tier (b) carrier).
	// Never serialized to wire JSON.
	InternalReason string `json:"-"`

	// orderedDetails preserves deterministic key ordering when wire goldens
	// specify a concrete field order for details.
	orderedDetails []detailField
}

type detailField struct {
	Key string
	Val any
}

// NewError builds a catalog error. Unknown codes panic so uncataloged errors
// cannot be emitted.
func NewError(code Code, details map[string]any, format string, args ...any) *ProtocolError {
	spec, ok := ErrorCatalog[code]
	if !ok {
		panic(fmt.Sprintf("waitauthority: unknown error code %q", code))
	}
	return &ProtocolError{
		Code:      code,
		Message:   fmt.Sprintf(format, args...),
		Retryable: spec.Retryable,
		Details:   details,
	}
}

func newOrderedError(code Code, msg string, fields ...detailField) *ProtocolError {
	spec, ok := ErrorCatalog[code]
	if !ok {
		panic(fmt.Sprintf("waitauthority: unknown error code %q", code))
	}
	var m map[string]any
	if len(fields) > 0 {
		m = make(map[string]any, len(fields))
		for _, f := range fields {
			m[f.Key] = f.Val
		}
	}
	return &ProtocolError{
		Code:           code,
		Message:        msg,
		Retryable:      spec.Retryable,
		Details:        m,
		orderedDetails: fields,
	}
}

// GenericNotAuthorizedError returns the exact sanitized zero-disclosure public
// 403 not_authorized error (no details, no protected state disclosure).
func GenericNotAuthorizedError(internalReason string) *ProtocolError {
	return &ProtocolError{
		Code:           CodeNotAuthorized,
		Message:        "Not authorized.",
		Retryable:      false,
		InternalReason: internalReason,
	}
}

func (e *ProtocolError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return string(e.Code) + ": " + e.Message
}

// HTTPStatus returns the HTTP status code mapped in ErrorCatalog.
func (e *ProtocolError) HTTPStatus() int {
	spec, ok := ErrorCatalog[e.Code]
	if !ok {
		return http.StatusInternalServerError
	}
	return spec.HTTP
}

// ExitCode returns the CLI exit status mapped in ErrorCatalog.
func (e *ProtocolError) ExitCode() int {
	spec, ok := ErrorCatalog[e.Code]
	if !ok {
		return 1
	}
	return spec.Exit
}

// MarshalJSON preserves ordered details when present while omitting empty details.
func (e ProtocolError) MarshalJSON() ([]byte, error) {
	if len(e.orderedDetails) == 0 {
		type alias struct {
			Code      Code           `json:"code"`
			Message   string         `json:"message"`
			Retryable bool           `json:"retryable"`
			Details   map[string]any `json:"details,omitempty"`
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(alias{
			Code:      e.Code,
			Message:   e.Message,
			Retryable: e.Retryable,
			Details:   e.Details,
		}); err != nil {
			return nil, err
		}
		return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
	}
	var dbuf bytes.Buffer
	dbuf.WriteByte('{')
	for i, f := range e.orderedDetails {
		if i > 0 {
			dbuf.WriteByte(',')
		}
		kb, err := marshalNoEscape(f.Key)
		if err != nil {
			return nil, err
		}
		vb, err := marshalNoEscape(f.Val)
		if err != nil {
			return nil, err
		}
		dbuf.Write(kb)
		dbuf.WriteByte(':')
		dbuf.Write(vb)
	}
	dbuf.WriteByte('}')

	type orderedAlias struct {
		Code      Code            `json:"code"`
		Message   string          `json:"message"`
		Retryable bool            `json:"retryable"`
		Details   json.RawMessage `json:"details"`
	}
	return marshalNoEscape(orderedAlias{
		Code:      e.Code,
		Message:   e.Message,
		Retryable: e.Retryable,
		Details:   json.RawMessage(dbuf.Bytes()),
	})
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// ErrorEnvelope is the top-level wire error envelope {"v": 1, "error": {...}}.
type ErrorEnvelope struct {
	V     int            `json:"v"`
	Error *ProtocolError `json:"error"`
}

// Envelope wraps e in its protocol wire envelope.
func (e *ProtocolError) Envelope() ErrorEnvelope {
	return ErrorEnvelope{V: ProtocolVersion, Error: e}
}

// MarshalWirePretty renders any wire object as 2-space-indented JSON with a
// trailing newline and without HTML escaping.
func MarshalWirePretty(v any) ([]byte, error) {
	raw, err := marshalNoEscape(v)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}
