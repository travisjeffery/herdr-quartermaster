package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Sequenced protocol event log and confidential AEAD cursor (cur1.*) constants.
const (
	ProtocolVersion            = 1
	EventLogVersion            = 1
	EventLogDefaultLimit       = 50
	EventLogMaxLimit           = 500
	EventLogScopedDefaultLimit = 50
	EventLogScopedMaxLimit     = 100
	EventLogDefaultWait        = 25 * time.Second
	EventLogMaxWait            = 10 * time.Minute

	CursorPrefix          = "cur1."
	CursorAAD             = "cur1"
	CursorKeyBytes        = 32
	CursorNonceBytes      = 12
	CursorMaxTTL          = 10 * time.Minute
	CursorDefaultTTL      = 10 * time.Minute
	CursorStreamEvents    = "events"
	CursorStreamRuns      = "runs"
	CursorStreamDecisions = "decisions"
)

// Canonical protocol event kinds emitted by domain nouns.
const (
	EventKindRunCreated         = "run.created"
	EventKindRunUpdated         = "run.updated"
	EventKindRunFinished        = "run.finished"
	EventKindRunAmended         = "run.amended"
	EventKindRunReplyRejected   = "run.reply_rejected"
	EventKindRunRefused         = "run.refused"
	EventKindDecisionOpened     = "decision.opened"
	EventKindDecisionRevised    = "decision.revised"
	EventKindDecisionAnswered   = "decision.answered"
	EventKindDecisionSuperseded = "decision.superseded"
	EventKindDecisionExpired    = "decision.expired"
	EventKindDecisionWithdrawn  = "decision.withdrawn"
	EventKindMessageHeld        = "message.held"
	EventKindMessageDelivered   = "message.delivered"
	EventKindMessageExpired     = "message.expired"
	EventKindMessageFailed      = "message.failed"
	EventKindSignalSet          = "signal.set"
	EventKindLeaseAcquired      = "lease.acquired"
	EventKindLeaseReleased      = "lease.released"
	EventKindLeaseExpired       = "lease.expired"
)

var (
	EventKindRE       = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)
	EventKindFilterRE = regexp.MustCompile(`^[a-z][a-z0-9_]*\.(?:[a-z][a-z0-9_]*|\*)$`)
	EventAudienceRE   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	CursorTokenRE     = regexp.MustCompile(`^cur1\.[A-Za-z0-9_-]+$`)
)

// EventSubject identifies the entity references carried by a protocol event.
type EventSubject struct {
	Bead     string `json:"bead,omitempty"`
	Run      string `json:"run,omitempty"`
	Decision string `json:"decision,omitempty"`
	Message  string `json:"message,omitempty"`
	Signal   string `json:"signal,omitempty"`
	Lease    string `json:"lease,omitempty"`
}

// ProtocolEvent is one sequenced protocol event (qmp/1 wire form).
type ProtocolEvent struct {
	V        int             `json:"v"`
	Seq      int64           `json:"seq,omitempty"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	At       time.Time       `json:"at"`
	Audience []string        `json:"audience,omitempty"`
	Subject  EventSubject    `json:"subject"`
	Data     json.RawMessage `json:"data,omitempty"`
	Text     string          `json:"text,omitempty"`
}

// EventLogMeta persists global sequence bounds and rotation metadata for the
// legacy file-backed event log.
type EventLogMeta struct {
	V               int    `json:"v"`
	Lineage         string `json:"lineage"`
	Epoch           string `json:"epoch"`
	LatestSeq       int64  `json:"latest_seq"`
	FloorSeq        int64  `json:"floor_seq"`
	ActiveFirstSeq  int64  `json:"active_first_seq,omitempty"`
	ActiveSize      int64  `json:"active_size,omitempty"`
	NotifyCount     uint64 `json:"notify_count,omitempty"`
	NotifySyncedSeq int64  `json:"notify_synced_seq,omitempty"`
}

// EventBounds describes the current live sequence bounds of the event log.
type EventBounds struct {
	Lineage   string
	Epoch     string
	FloorSeq  int64
	HighWater int64
}

// EventFilter narrows protocol event queries by kind, audience, and subject task.
type EventFilter struct {
	Kinds     []string
	Audiences []string
	Bead      string
}

// Validate normalizes and validates f, returning a deterministic copy or an
// invalid_request CodedError.
func (f EventFilter) Validate() (EventFilter, error) {
	var out EventFilter
	out.Bead = strings.TrimSpace(f.Bead)
	if out.Bead != "" && !ValidTaskID(out.Bead) {
		return EventFilter{}, NewCodedError("invalid_request", ErrInvalidInput, false,
			map[string]any{"field": "bead"}, "bead %q is not a valid task id", out.Bead)
	}
	for _, k := range f.Kinds {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if !EventKindFilterRE.MatchString(k) {
			return EventFilter{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": "kinds"}, "kind %q is not a valid event kind (noun.action or noun.*)", k)
		}
		if !slices.Contains(out.Kinds, k) {
			out.Kinds = append(out.Kinds, k)
		}
	}
	slices.Sort(out.Kinds)
	for _, a := range f.Audiences {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !EventAudienceRE.MatchString(a) {
			return EventFilter{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": "audience"}, "audience %q is not a valid audience name", a)
		}
		if !slices.Contains(out.Audiences, a) {
			out.Audiences = append(out.Audiences, a)
		}
	}
	slices.Sort(out.Audiences)
	return out, nil
}

// Matches reports whether e satisfies f.
func (f EventFilter) Matches(e ProtocolEvent) bool {
	if f.Bead != "" && e.Subject.Bead != f.Bead {
		return false
	}
	if len(f.Kinds) > 0 {
		matched := false
		for _, k := range f.Kinds {
			if prefix, ok := strings.CutSuffix(k, ".*"); ok {
				if strings.HasPrefix(e.Kind, prefix+".") {
					matched = true
					break
				}
			} else if e.Kind == k {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.Audiences) > 0 {
		matched := false
		for _, want := range f.Audiences {
			if slices.Contains(e.Audience, want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// FilterHash produces a stable SHA-256 hex digest of normalized f for binding
// into confidential cur1.* cursors.
func (f EventFilter) FilterHash() string {
	norm := struct {
		Audiences []string `json:"audiences"`
		Bead      string   `json:"bead"`
		Kinds     []string `json:"kinds"`
	}{
		Audiences: f.Audiences,
		Bead:      f.Bead,
		Kinds:     f.Kinds,
	}
	if norm.Audiences == nil {
		norm.Audiences = []string{}
	}
	if norm.Kinds == nil {
		norm.Kinds = []string{}
	}
	b, _ := json.Marshal(norm)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// EventPollRequest configures an unscoped poll from a sequence watermark.
type EventPollRequest struct {
	Since  int64
	Limit  int
	Filter EventFilter
}

// EventPollResponse is the qmp/1 wire payload of an unscoped event poll.
type EventPollResponse struct {
	V         int             `json:"v"`
	Events    []ProtocolEvent `json:"events"`
	NextSince int64           `json:"next_since"`
	LatestSeq int64           `json:"latest_seq"`
	HasMore   bool            `json:"has_more"`
	Truncated bool            `json:"truncated"`
	TimedOut  bool            `json:"timed_out,omitempty"`
}

// CursorScope identifies the caller principal, authorization scope, and query
// binding sealed inside a cur1.* token.
type CursorScope struct {
	PrincipalID   string
	RevocationGen string
	Audience      string
	Bead          string
	Projection    string
	StreamKind    string
	Sort          string
	FilterHash    string
}

// PrincipalScopeHash hashes the caller principal, audience, and task scope.
func (s CursorScope) PrincipalScopeHash() string {
	h := sha256.New()
	_, _ = io.WriteString(h, s.PrincipalID)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, s.Audience)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, s.Bead)
	return hex.EncodeToString(h.Sum(nil))
}

// CursorPayload is the confidential AEAD-encrypted body of a cur1.* token.
type CursorPayload struct {
	V                  int       `json:"v"`
	Lineage            string    `json:"lineage"`
	Epoch              string    `json:"epoch"`
	PrincipalScopeHash string    `json:"psh"`
	RevocationGen      string    `json:"rgen"`
	Projection         string    `json:"proj"`
	FilterHash         string    `json:"fh"`
	Sort               string    `json:"sort"`
	StreamKind         string    `json:"sk"`
	SnapshotHighWater  int64     `json:"hw"`
	LastPos            int64     `json:"pos"`
	LastKey            string    `json:"key,omitempty"`
	ExpiresAt          time.Time `json:"exp"`
}

// ScopedEvent is one protocol event projected for a scoped caller. It omits
// the global sequence number from JSON so foreign-scope activity produces zero
// sequence-gap leakage.
type ScopedEvent struct {
	V        int             `json:"v"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	At       time.Time       `json:"at"`
	Audience []string        `json:"audience,omitempty"`
	Subject  EventSubject    `json:"subject"`
	Data     json.RawMessage `json:"data,omitempty"`
	Text     string          `json:"text,omitempty"`
	seq      int64           `json:"-"`
}

// Seq returns the internal global sequence number for server-side cursor sealing.
func (e ScopedEvent) Seq() int64 { return e.seq }

// ToScopedEvent projects a ProtocolEvent into a confidential ScopedEvent.
func ToScopedEvent(e ProtocolEvent) ScopedEvent {
	return ScopedEvent{
		V:        e.V,
		ID:       e.ID,
		Kind:     e.Kind,
		At:       e.At,
		Audience: slices.Clone(e.Audience),
		Subject:  e.Subject,
		Data:     slices.Clone(e.Data),
		Text:     e.Text,
		seq:      e.Seq,
	}
}

// ScopedEventPage is the confidential scoped response shared across CLI,
// HTTP /v1/events, and MCP polling surfaces.
type ScopedEventPage struct {
	V          int           `json:"v"`
	Events     []ScopedEvent `json:"events"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
	TimedOut   bool          `json:"timed_out,omitempty"`
	AsOf       time.Time     `json:"as_of"`
}

// ScopedEventPollRequest configures a confidential scoped event poll or wait.
type ScopedEventPollRequest struct {
	Scope          CursorScope
	Filter         EventFilter
	Cursor         string
	Limit          int
	FromLatest     bool
	TTL            time.Duration
	GrantExpiresAt time.Time
	Now            time.Time
	NowFn          func() time.Time
	Key            []byte
	ReadOnly       bool
}

// SealEventCursor encrypts and authenticates a scoped cursor into cur1.<b64url>
// with AES-256-GCM. TTL is clamped to <= CursorMaxTTL and <= grantExpiresAt.
func SealEventCursor(key []byte, scope CursorScope, bounds EventBounds, lastPos int64, lastKey string, now time.Time, ttl time.Duration, grantExpiresAt time.Time) (string, time.Time, error) {
	if len(key) != CursorKeyBytes {
		return "", time.Time{}, NewCodedError("unavailable", ErrUnavailable, true, nil, "cursor encryption key unavailable")
	}
	if scope.PrincipalID == "" || scope.StreamKind == "" {
		return "", time.Time{}, NewCodedError("invalid_request", ErrInvalidInput, false,
			map[string]any{"field": "cursor"}, "cursor scope requires principal and stream kind")
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if ttl <= 0 || ttl > CursorMaxTTL {
		ttl = CursorMaxTTL
	}
	exp := now.Add(ttl)
	if !grantExpiresAt.IsZero() {
		g := grantExpiresAt.UTC()
		if !now.Before(g) {
			return "", time.Time{}, NewCodedError("not_authorized", ErrUnauthorized, false, nil, "caller grant has expired")
		}
		if g.Before(exp) {
			exp = g
		}
	}
	payload := CursorPayload{
		V:                  ProtocolVersion,
		Lineage:            bounds.Lineage,
		Epoch:              bounds.Epoch,
		PrincipalScopeHash: scope.PrincipalScopeHash(),
		RevocationGen:      scope.RevocationGen,
		Projection:         scope.Projection,
		FilterHash:         scope.FilterHash,
		Sort:               scope.Sort,
		StreamKind:         scope.StreamKind,
		SnapshotHighWater:  bounds.HighWater,
		LastPos:            lastPos,
		LastKey:            lastKey,
		ExpiresAt:          exp,
	}
	plain, err := MarshalNoEscape(payload)
	if err != nil {
		return "", time.Time{}, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", time.Time{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", time.Time{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	sealed := gcm.Seal(nonce, nonce, plain, []byte(CursorAAD))
	return CursorPrefix + base64.RawURLEncoding.EncodeToString(sealed), exp, nil
}

// OpenEventCursor decrypts and validates a cur1.* token in strict security order:
//  1. Prefix / base64 / AEAD integrity / schema -> ErrCursorInvalid (cursor_invalid)
//  2. Principal scope hash & revocation gen -> ErrUnauthorized (not_authorized),
//     checked BEFORE filter, epoch, TTL, or retention floor to prevent cross-scope oracles
//  3. Stream kind / projection / filter hash / sort -> ErrCursorInvalid (cursor_invalid)
//  4. Lineage / epoch / TTL / floor / high-water -> ErrCursorExpired (cursor_expired)
func OpenEventCursor(key []byte, token string, scope CursorScope, bounds EventBounds, now time.Time) (CursorPayload, error) {
	invalid := func() error {
		return NewCodedError("cursor_invalid", ErrCursorInvalid, false,
			map[string]any{"field": "cursor"},
			"cursor is malformed, tampered, or does not match this query")
	}
	expired := func() error {
		return NewCodedError("cursor_expired", ErrCursorExpired, false,
			map[string]any{"resnapshot_required": true},
			"cursor is expired or older than retained history; fetch a fresh scoped snapshot and resume after that cut")
	}

	trimmed := strings.TrimSpace(token)
	if !CursorTokenRE.MatchString(trimmed) {
		return CursorPayload{}, invalid()
	}
	raw, ok := strings.CutPrefix(trimmed, CursorPrefix)
	if !ok || raw == "" || len(key) != CursorKeyBytes {
		return CursorPayload{}, invalid()
	}
	sealed, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return CursorPayload{}, invalid()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return CursorPayload{}, NewCodedError("unavailable", ErrUnavailable, true, nil, "cursor decryption unavailable")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return CursorPayload{}, NewCodedError("unavailable", ErrUnavailable, true, nil, "cursor decryption unavailable")
	}
	if len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return CursorPayload{}, invalid()
	}
	nonce, ct := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, []byte(CursorAAD))
	if err != nil {
		return CursorPayload{}, invalid()
	}
	var p CursorPayload
	if err := json.Unmarshal(plain, &p); err != nil || p.V != ProtocolVersion || p.ExpiresAt.IsZero() || p.LastPos < 0 || p.SnapshotHighWater < 0 {
		return CursorPayload{}, invalid()
	}

	// Step 2: principal/scope and revocation check before any query/expiry check.
	wantPSH := scope.PrincipalScopeHash()
	pshMatch := len(p.PrincipalScopeHash) == len(wantPSH) &&
		subtle.ConstantTimeCompare([]byte(p.PrincipalScopeHash), []byte(wantPSH)) == 1
	rgenMatch := len(p.RevocationGen) == len(scope.RevocationGen) &&
		subtle.ConstantTimeCompare([]byte(p.RevocationGen), []byte(scope.RevocationGen)) == 1
	if !pshMatch || !rgenMatch {
		return CursorPayload{}, NewCodedError("not_authorized", ErrUnauthorized, false, nil,
			"cursor is not authorized for this caller or scope")
	}

	// Step 3: query binding.
	if p.StreamKind != scope.StreamKind || p.Projection != scope.Projection ||
		p.FilterHash != scope.FilterHash || p.Sort != scope.Sort {
		return CursorPayload{}, invalid()
	}

	// Step 4: lineage, epoch, TTL (equality expires), retention floor, high-water.
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if p.Lineage != bounds.Lineage || p.Epoch != bounds.Epoch {
		return CursorPayload{}, expired()
	}
	if !now.Before(p.ExpiresAt) {
		return CursorPayload{}, expired()
	}
	if p.LastPos > bounds.HighWater {
		return CursorPayload{}, expired()
	}
	if bounds.FloorSeq > 1 && p.LastPos < bounds.FloorSeq-1 {
		return CursorPayload{}, expired()
	}
	return p, nil
}

// EventStore persists sequenced protocol events and serves both unscoped and
// confidential cur1.* scoped poll/wait queries.
type EventStore interface {
	Append(ctx context.Context, ev ProtocolEvent) (ProtocolEvent, error)
	Bounds(ctx context.Context) (EventBounds, error)
	Poll(ctx context.Context, req EventPollRequest) (EventPollResponse, error)
	Wait(ctx context.Context, req EventPollRequest, timeout time.Duration, recheck func() error) (EventPollResponse, bool, error)
	PollScoped(ctx context.Context, req ScopedEventPollRequest) (ScopedEventPage, EventBounds, error)
	WaitScoped(ctx context.Context, req ScopedEventPollRequest, timeout time.Duration, recheck func() error) (ScopedEventPage, bool, error)
}
