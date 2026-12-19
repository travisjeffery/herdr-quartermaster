package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

// Shared sentinel errors across store backends so callers can branch using
// errors.Is without coupling to a specific storage engine.
var (
	ErrNotFound               = errors.New("not found")
	ErrTaskNotFound           = fmt.Errorf("task %w", ErrNotFound)
	ErrMemoryNotFound         = fmt.Errorf("memory %w", ErrNotFound)
	ErrDelegationNotFound     = fmt.Errorf("delegation %w", ErrNotFound)
	ErrJobNotFound            = fmt.Errorf("job %w", ErrNotFound)
	ErrReviewLoopNotFound     = fmt.Errorf("review loop %w", ErrNotFound)
	ErrProposalNotFound       = fmt.Errorf("proposal %w", ErrNotFound)
	ErrInvalidInput           = errors.New("invalid input")
	ErrConflict               = errors.New("conflict")
	ErrKeyConflict            = fmt.Errorf("idempotency key %w", ErrConflict)
	ErrAlreadyExists          = fmt.Errorf("already exists: %w", ErrConflict)
	ErrInvalidTransition      = errors.New("invalid state transition")
	ErrTerminal               = errors.New("already in terminal state")
	ErrAlreadyAdmitted        = errors.New("already admitted")
	ErrBusy                   = errors.New("resource busy")
	ErrCloseRequiresAuthority = errors.New("a task closes through close (quartermaster close), not a status update")
	ErrUnsupportedAuthority   = errors.New("unsupported authority backend")
	ErrUnauthorized           = errors.New("not authorized")
	ErrCursorInvalid          = errors.New("cursor invalid")
	ErrCursorExpired          = errors.New("cursor expired")
	ErrReadOnly               = errors.New("store is read-only")
	ErrUnavailable            = errors.New("store unavailable")
	ErrCorrupt                = errors.New("corrupt store record")
)

// CodedError attaches a stable protocol error code, retryability flag, and
// structured details to a sentinel store error.
type CodedError struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
	Err       error          `json:"-"`
}

// MarshalJSON writes details with each renamed key under both names.
func (e CodedError) MarshalJSON() ([]byte, error) {
	type plain CodedError
	p := plain(e)
	if p.Details != nil {
		d := make(map[string]any, len(p.Details)+2)
		for k, v := range p.Details {
			d[k] = v
		}
		p.Details = compatjson.RenameMapNew(d)
	}
	return json.Marshal(p)
}

func (e *CodedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}

func (e *CodedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewCodedError builds a CodedError wrapping sentinel err.
func NewCodedError(code string, err error, retryable bool, details map[string]any, format string, args ...any) *CodedError {
	return &CodedError{
		Code:      code,
		Message:   fmt.Sprintf(format, args...),
		Retryable: retryable,
		Details:   details,
		Err:       err,
	}
}
