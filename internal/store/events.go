package store

import (
	"bytes"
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
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Sequenced protocol event log and confidential AEAD cursor (cur1.*) constants.
const (
	ProtocolVersion            = 1
	EventLogVersion            = 1
	EventIDPrefix              = "evt"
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
	// Task events are appended by triggers on the task tables (the Postgres
	// store's migration 0012), never through EventStore.Append.
	EventKindTaskCreated       = "task.created"
	EventKindTaskStatusChanged = "task.status_changed"
	EventKindTaskUpdated       = "task.updated"
	EventKindTaskNoteAdded     = "task.note_added"
	EventKindTaskLabelAdded    = "task.label_added"
	EventKindTaskLabelRemoved  = "task.label_removed"
	EventKindTaskDepAdded      = "task.dep_added"
	EventKindTaskDepRemoved    = "task.dep_removed"
)

// EventAudienceOperator is the audience of events about the operator's own
// view of the work: task changes and decisions.
const EventAudienceOperator = "operator"

var (
	EventIDRE         = regexp.MustCompile(`^evt-[0-9a-f]{12}$`)
	EventKindRE       = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)
	EventKindFilterRE = regexp.MustCompile(`^[a-z][a-z0-9_]*\.(?:[a-z][a-z0-9_]*|\*)$`)
	EventAudienceRE   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	CursorTokenRE     = regexp.MustCompile(`^cur1\.[A-Za-z0-9_-]+$`)
)

// EventSubject identifies the entity references carried by a protocol event.
type EventSubject struct {
	Task     string `json:"bead,omitempty"` // compat: phase B (#434)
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
	Lineage     string
	Epoch       string
	FloorSeq    int64
	HighWater   int64
	NotifyCount uint64
}

// EventFilter narrows protocol event queries by kind, audience, and subject task.
type EventFilter struct {
	Kinds     []string
	Audiences []string
	Task      string
}

// Validate normalizes and validates f, returning a deterministic copy or an
// invalid_request CodedError.
func (f EventFilter) Validate() (EventFilter, error) {
	var out EventFilter
	out.Task = strings.TrimSpace(f.Task)
	if out.Task != "" && !ValidTaskID(out.Task) {
		return EventFilter{}, NewCodedError("invalid_request", ErrInvalidInput, false,
			map[string]any{"field": taskKey}, "task %q is not a valid task id", out.Task)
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
		// The log holds kinds from both sides of the rename (issue 434,
		// B2), so a filter naming either spelling of a switched kind
		// matches both. Prefixes stay as written.
		for _, spelling := range kindSpellings(k) {
			if !slices.Contains(out.Kinds, spelling) {
				out.Kinds = append(out.Kinds, spelling)
			}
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

// kindSpellings is every spelling a filter for k must match. Only the
// dotted values B2 switched can appear in a kind filter at all.
func kindSpellings(k string) []string {
	for _, p := range [][2]string{{"bead.close", "task.close"}, {"bead.hold", "task.hold"}, {"bead.resume", "task.resume"}} {
		if k == p[0] || k == p[1] {
			return []string{p[0], p[1]}
		}
	}
	return []string{k}
}

// Matches reports whether e satisfies f.
func (f EventFilter) Matches(e ProtocolEvent) bool {
	if f.Task != "" && e.Subject.Task != f.Task {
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
		Task      string   `json:"bead"` // compat: phase B (#434)
		Kinds     []string `json:"kinds"`
	}{
		Audiences: f.Audiences,
		Task:      f.Task,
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
	Task          string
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
	_, _ = io.WriteString(h, s.Task)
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

// Known device notify event subtypes matching config.go:notifyKnownEvents.
var knownDeviceNotifyEvents = map[string]bool{
	"pr_merged":          true,
	"pr_green":           true,
	"pr_ready":           true,
	"needs_me":           true,
	"blocked":            true,
	"worker_blocked":     true,
	"task_done":          true,
	"delegation_stalled": true,
	"inbox_runner":       true,
}

// Feed-only device notify event subtypes matching config.go:notifyFeedOnlyEvents:
// recorded in the feed, not subscribable by a sink on their own.
var feedOnlyDeviceNotifyEvents = map[string]bool{
	"decision_batch": true,
}

// IsDeviceNotifyEvent reports whether e is a device-audience notification event
// counted in EventLogMeta.NotifyCount (matching eventlog.go:isDeviceNotifyEvent).
func IsDeviceNotifyEvent(e ProtocolEvent) bool {
	if !slices.Contains(e.Audience, "device") {
		return false
	}
	kind, ok := strings.CutPrefix(e.Kind, "notify.")
	return ok && (knownDeviceNotifyEvents[kind] || feedOnlyDeviceNotifyEvents[kind])
}

const (
	notifyEnvelopeVersion = 1
	notifyMaxTitleRunes   = 200
	notifyMaxBodyRunes    = 1000
	notifyMaxSummaryRunes = 240
)

var (
	eventANSIRe         = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)
	eventTapLabeledRe   = regexp.MustCompile(`(?i)\btap(?:\s+(?:link|links|url))?\s*[:=]\s*(?:(?:https?|wss?|ftp)://|/(?:tap|tap-links|inbox(?:/(?:plan|distill))?)/)[^\s<>"'\x60)\]]+`)
	eventTapURLRe       = regexp.MustCompile(`(?i)(?:https?|wss?|ftp)://[^\s<>"'\x60)\]]*/(?:tap|tap-links|inbox(?:/(?:plan|distill))?)(?:/[^\s<>"'\x60)\]]*)?`)
	eventTapPathRe      = regexp.MustCompile(`(?i)(?:^|\s)/(?:tap|tap-links|inbox/(?:plan|distill))/[^\s<>"'\x60)\]]+`)
	eventTailnetAddrRe  = regexp.MustCompile(`(?i)\b100\.\d{1,3}\.\d{1,3}\.\d{1,3}:\d+(?:/[^\s<>"'\x60)\]]*)?`)
	eventTailnetDNSRe   = regexp.MustCompile(`(?i)\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.ts\.net(?::\d+)?(?:/[^\s<>"'\x60)\]]*)?`)
	eventTailnetV6URLRe = regexp.MustCompile(`(?i)(?:https?|wss?)://\[fd7a:115c:a1e0:[^\]]*\][^\s<>"'\x60)\]]*`)
	eventConnStringRe   = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@[^\s<>"'\x60)\]]+`)
	eventGenericURLRe   = regexp.MustCompile(`(?i)\b(?:https?|wss?|ftp)://[^\s<>"'\x60)\]]+`)
	eventCredentialRes  = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:set-cookie|cookie)\s*:\s*[^\r\n]+`),
		regexp.MustCompile(`(?is)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`),
		regexp.MustCompile(`(?i)\b(?:Bearer|Basic)\s+[A-Za-z0-9+/_=.\-]+`),
		regexp.MustCompile(`(?i)(?:[a-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|authorization|cookie|credential|signature)[a-z0-9_.-]*)["']?\s*[:=]\s*(?:"[^"\n]*"|'[^'\n]*'|[^\s,;&]+)`),
		regexp.MustCompile(`(?i)https?://[^\s/@]+:[^\s/@]+@`),
		regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9_-]{12,}|gh[pousr]_[a-zA-Z0-9_]{12,}|github_pat_[a-zA-Z0-9_]+|xox[baprs]-[a-zA-Z0-9-]+|(?:AKIA|ASIA)[A-Z0-9]{16}|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)\b`),
	}
	eventExtraSecretRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)--(?:token|password|passwd|secret|api[-_]?key|apikey|auth|cookie|credential|private[-_]?key)(?:=|\s+)(?:"[^"\n]*"|'[^'\n]*'|[^\s,;&]+)`),
		regexp.MustCompile(`(?i)(?:[a-z0-9_.-]*(?:access[_-]?key|private[_-]?key|client[_-]?secret|session[_-]?id|webhook|dsn|auth[_-]?token|bearer)[a-z0-9_.-]*)["']?\s*[:=]\s*(?:"[^"\n]*"|'[^'\n]*'|[^\s,;&]+)`),
		regexp.MustCompile(`\b(?:sk_(?:live|test)_[A-Za-z0-9]{12,}|xapp-[A-Za-z0-9-]+|lin_api_[A-Za-z0-9_-]{12,}|AIza[0-9A-Za-z_-]{20,}|glpat-[A-Za-z0-9_-]{12,}|npm_[A-Za-z0-9]{12,}|pypi-[A-Za-z0-9_-]{12,}|hf_[A-Za-z0-9]{12,}|dop_v1_[A-Za-z0-9]{12,})\b`),
		regexp.MustCompile(`\b[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{32,}\b`),
	}
	eventDupRedactedRe = regexp.MustCompile(`(?:\[redacted\]\s*){2,}`)
)

// SanitizeDesktopText redacts secrets, tokens, URLs, tap links, ANSI escapes,
// and control/bidi characters BEFORE truncation, matching desktop.go:sanitizeDesktopText.
func SanitizeDesktopText(raw string) string {
	s := eventANSIRe.ReplaceAllString(raw, "")
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = eventTapLabeledRe.ReplaceAllString(s, " ")
	s = eventTapURLRe.ReplaceAllString(s, " ")
	s = eventTailnetV6URLRe.ReplaceAllString(s, " ")
	s = eventTapPathRe.ReplaceAllString(s, " ")
	s = eventTailnetAddrRe.ReplaceAllString(s, " ")
	s = eventTailnetDNSRe.ReplaceAllString(s, " ")
	s = eventConnStringRe.ReplaceAllString(s, "[redacted]")
	s = eventGenericURLRe.ReplaceAllString(s, "[redacted]")
	for _, re := range eventCredentialRes {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	for _, re := range eventExtraSecretRes {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	s = strings.Join(strings.Fields(s), " ")
	s = eventDupRedactedRe.ReplaceAllString(s, "[redacted] ")
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ":-—;")
	return strings.TrimSpace(s)
}

func truncateEventLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	cut := string(runes[:maxRunes])
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,:;-—") + "…"
}

// SanitizeDesktopLine sanitizes and truncates raw to at most maxRunes.
func SanitizeDesktopLine(raw string, maxRunes int) string {
	return truncateEventLine(SanitizeDesktopText(raw), maxRunes)
}

// ValidateSafeInboxURL accepts ONLY a non-secret bookmarkable /inbox URL
// (http:// or https://, host present, no userinfo, no query, no fragment,
// exact path "/inbox"), matching notify.go:validateSafeInboxURL.
func ValidateSafeInboxURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	if u.Path != "/inbox" {
		return ""
	}
	return u.String()
}

// SanitizeNotifyEnvelope enforces privacy sanitization across every text field
// of a NotifyEnvelope, matching notify.go:sanitizeNotifyEnvelope.
func SanitizeNotifyEnvelope(ev NotifyEnvelope) NotifyEnvelope {
	ev.Version = notifyEnvelopeVersion
	ev.Event = SanitizeDesktopLine(ev.Event, 64)
	ev.Title = SanitizeDesktopLine(ev.Title, notifyMaxTitleRunes)
	ev.Body = SanitizeDesktopLine(ev.Body, notifyMaxBodyRunes)
	ev.InboxURL = ValidateSafeInboxURL(ev.InboxURL)
	if len(ev.Items) > 0 {
		clean := make([]NotifyItem, 0, len(ev.Items))
		for _, it := range ev.Items {
			var classPtr *int
			if it.Class != nil && *it.Class >= 0 && *it.Class <= 9 {
				v := *it.Class
				classPtr = &v
			}
			clean = append(clean, NotifyItem{
				Task:    SanitizeDesktopLine(it.Task, 120),
				Reason:  SanitizeDesktopLine(it.Reason, 64),
				Summary: SanitizeDesktopLine(it.Summary, notifyMaxSummaryRunes),
				PR:      SanitizeDesktopLine(it.PR, 120),
				Class:   classPtr,
			})
		}
		ev.Items = clean
	}
	if ev.Runner != nil {
		r := *ev.Runner
		r.ExitStatus = SanitizeDesktopLine(r.ExitStatus, 32)
		if len(r.Kinds) > 0 {
			kinds := make([]string, 0, len(r.Kinds))
			for _, k := range r.Kinds {
				if sk := SanitizeDesktopLine(k, 64); sk != "" {
					kinds = append(kinds, sk)
				}
			}
			r.Kinds = kinds
		}
		ev.Runner = &r
	}
	return ev
}

func sanitizeNotifyAt(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return s
	}
	return SanitizeDesktopLine(s, 64)
}

func sanitizeEventData(kind string, raw json.RawMessage) json.RawMessage {
	if strings.HasPrefix(kind, "notify.") {
		var env NotifyEnvelope
		if err := json.Unmarshal(raw, &env); err == nil && strings.TrimSpace(env.Event) != "" {
			clean := SanitizeNotifyEnvelope(env)
			clean.At = sanitizeNotifyAt(clean.At)
			if b, merr := MarshalNoEscape(clean); merr == nil {
				return b
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	sanitized := sanitizeEventJSONValue("", v)
	b, err := MarshalNoEscape(sanitized)
	if err != nil {
		return nil
	}
	return b
}

func sanitizeEventJSONValue(key string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			ck := SanitizeDesktopText(k)
			if ck == "" {
				continue
			}
			out[ck] = sanitizeEventJSONValue(ck, val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = sanitizeEventJSONValue(key, val)
		}
		return out
	case string:
		if key == "inbox_url" || key == "review_url" {
			return ValidateSafeInboxURL(x)
		}
		if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return x
		}
		return SanitizeDesktopText(x)
	default:
		return v
	}
}

// SanitizeProtocolEvent sanitizes e's text, subject fields, audience list, and
// JSON data payload before persistence, matching eventlog.go:sanitizeEventLogEvent.
func SanitizeProtocolEvent(e ProtocolEvent) ProtocolEvent {
	e.Text = SanitizeDesktopText(e.Text)
	e.Subject = EventSubject{
		Task:     SanitizeDesktopText(e.Subject.Task),
		Run:      SanitizeDesktopText(e.Subject.Run),
		Decision: SanitizeDesktopText(e.Subject.Decision),
		Message:  SanitizeDesktopText(e.Subject.Message),
		Signal:   SanitizeDesktopText(e.Subject.Signal),
		Lease:    SanitizeDesktopText(e.Subject.Lease),
	}
	if len(e.Audience) > 0 {
		cleanAud := make([]string, 0, len(e.Audience))
		for _, a := range e.Audience {
			a = strings.TrimSpace(a)
			if a != "" && EventAudienceRE.MatchString(a) && !slices.Contains(cleanAud, a) {
				cleanAud = append(cleanAud, a)
			}
		}
		e.Audience = cleanAud
	}
	if len(e.Data) > 0 {
		e.Data = sanitizeEventData(e.Kind, e.Data)
	}
	return e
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
