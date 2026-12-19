package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"github.com/travisjeffery/herdr-quartermaster/internal/protocol"
	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// qmp/1 is the protocol core every noun shares:
// the version envelope, actors and their attestation, the error catalog with
// its HTTP statuses and CLI exit codes, typed id minting, key and request
// digest idempotency per verb family, and the event sink. It holds no noun
// and changes no behavior on its own: decisions, messages, signals, leases
// and run results build on it, so they agree on one shape for each of these.

// qmpVersion is the "v" every protocol object and request carries.
const qmpVersion = 1

// qmpSupportedVersions are the versions a reader accepts; any other "v" is
// refused with unsupported_version naming these.
var qmpSupportedVersions = []int{qmpVersion}

// ---------------------------------------------------------------------------
// Errors

// qmpCode is a protocol error code. Every binding returns the same object:
// the CLI exits with the code's exit status (and prints the object with
// --json), HTTP answers with its status, MCP sets isError.
type qmpCode string

const (
	qmpInvalidRequest       qmpCode = "invalid_request"
	qmpInvalidResult        qmpCode = "invalid_result"
	qmpInvalidOption        qmpCode = "invalid_option"
	qmpUnsupportedVersion   qmpCode = "unsupported_version"
	qmpNotFound             qmpCode = "not_found"
	qmpKeyConflict          qmpCode = "key_conflict"
	qmpInvalidTransition    qmpCode = "invalid_transition"
	qmpAlreadyAdmitted      qmpCode = "already_admitted"
	qmpEffectIndeterminate  qmpCode = "effect_indeterminate"
	qmpCloseUnproven        qmpCode = "close_unproven"
	qmpPendingObligation    qmpCode = "pending_obligation"
	qmpDecisionAlreadyOpen  qmpCode = "decision_already_open"
	qmpDecisionRevised      qmpCode = "decision_revised"
	qmpDecisionNotOpen      qmpCode = "decision_not_open"
	qmpAlreadyAnswered      qmpCode = "already_answered"
	qmpNonceSpent           qmpCode = "nonce_spent"
	qmpWorkerWorking        qmpCode = "worker_working"
	qmpLeaseHeld            qmpCode = "lease_held"
	qmpDecisionExpired      qmpCode = "decision_expired"
	qmpMessageExpired       qmpCode = "message_expired"
	qmpCursorInvalid        qmpCode = "cursor_invalid"
	qmpCursorExpired        qmpCode = "cursor_expired"
	qmpNonceExpired         qmpCode = "nonce_expired"
	qmpNotAuthorized        qmpCode = "not_authorized"
	qmpAboveLevel           qmpCode = "above_level"
	qmpUnavailable          qmpCode = "unavailable"
	qmpUnsupportedAuthority qmpCode = "unsupported_authority"
)

// CLI exit statuses of protocol errors. They start at 10 so that no
// existing script misreads one: 0-6 keep today's meanings (1 any error;
// with --wait 3 blocked, 4 needs the operator, 5 canceled, 6 timeout).
const (
	qmpExitInvalid      = 10 // the request is wrong: fix it and resubmit
	qmpExitNotFound     = 11 // no such object: re-list, never guess
	qmpExitConflict     = 12 // the state moved: re-read and follow it
	qmpExitGone         = 13 // the deadline passed: re-ask or drop
	qmpExitNotPermitted = 14 // not this caller's to do: escalate
	qmpExitUnavailable  = 15 // a dependency did not answer: retry with backoff
)

// qmpCodeSpec is how one code travels on each binding.
type qmpCodeSpec struct {
	HTTP      int
	Exit      int
	Retryable bool // the same request, unchanged, may succeed later
}

// qmpCatalog is the error catalog. A new code goes here with an exit status
// from 10 up; TestQMPErrorCatalog fails on one in 0-6.
var qmpCatalog = map[qmpCode]qmpCodeSpec{
	qmpInvalidRequest:       {http.StatusBadRequest, qmpExitInvalid, false},
	qmpInvalidResult:        {http.StatusBadRequest, qmpExitInvalid, false},
	qmpInvalidOption:        {http.StatusBadRequest, qmpExitInvalid, false},
	qmpUnsupportedVersion:   {http.StatusBadRequest, qmpExitInvalid, false},
	qmpNotFound:             {http.StatusNotFound, qmpExitNotFound, false},
	qmpKeyConflict:          {http.StatusConflict, qmpExitConflict, false},
	qmpInvalidTransition:    {http.StatusConflict, qmpExitConflict, false},
	qmpAlreadyAdmitted:      {http.StatusConflict, qmpExitConflict, false},
	qmpEffectIndeterminate:  {http.StatusConflict, qmpExitConflict, false},
	qmpCloseUnproven:        {http.StatusConflict, qmpExitConflict, false},
	qmpPendingObligation:    {http.StatusConflict, qmpExitConflict, false},
	qmpDecisionAlreadyOpen:  {http.StatusConflict, qmpExitConflict, false},
	qmpDecisionRevised:      {http.StatusConflict, qmpExitConflict, false},
	qmpDecisionNotOpen:      {http.StatusConflict, qmpExitConflict, false},
	qmpAlreadyAnswered:      {http.StatusConflict, qmpExitConflict, false},
	qmpNonceSpent:           {http.StatusConflict, qmpExitConflict, false},
	qmpWorkerWorking:        {http.StatusConflict, qmpExitConflict, false},
	qmpLeaseHeld:            {http.StatusConflict, qmpExitConflict, true},
	qmpDecisionExpired:      {http.StatusGone, qmpExitGone, false},
	qmpMessageExpired:       {http.StatusGone, qmpExitGone, false},
	qmpCursorInvalid:        {http.StatusBadRequest, qmpExitInvalid, false},
	qmpCursorExpired:        {http.StatusGone, qmpExitGone, false},
	qmpNonceExpired:         {http.StatusGone, qmpExitGone, false},
	qmpNotAuthorized:        {http.StatusForbidden, qmpExitNotPermitted, false},
	qmpAboveLevel:           {http.StatusForbidden, qmpExitNotPermitted, false},
	qmpUnavailable:          {http.StatusServiceUnavailable, qmpExitUnavailable, true},
	qmpUnsupportedAuthority: {http.StatusServiceUnavailable, qmpExitUnavailable, false},
}

// qmpError is a protocol error. Message is English written for the caller to
// act on; Details carries the current truth (the current rev, the holder,
// the supported versions) so a program can correct itself in one step.
type qmpError struct {
	Code      qmpCode        `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

// qmpErr builds a catalog error. details may be nil. A code missing from
// the catalog is a programming error and panics, so it cannot ship.
func qmpErr(code qmpCode, details map[string]any, format string, args ...any) *qmpError {
	spec, ok := qmpCatalog[code]
	if !ok {
		panic(fmt.Sprintf("qmp: error code %q is not in the catalog", code))
	}
	return &qmpError{Code: code, Message: fmt.Sprintf(format, args...), Retryable: spec.Retryable, Details: details}
}

func (e *qmpError) Error() string { return string(e.Code) + ": " + e.Message }

// MarshalJSON writes details with each renamed key under both names, so an
// older reader and a new one see the same truth.
func (e qmpError) MarshalJSON() ([]byte, error) {
	type plain qmpError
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

// HTTPStatus is the status the HTTP binding answers with.
func (e *qmpError) HTTPStatus() int { return qmpCatalog[e.Code].HTTP }

// ExitCode is the status the CLI exits with.
func (e *qmpError) ExitCode() int { return qmpCatalog[e.Code].Exit }

// qmpErrorEnvelope is the wire form of an error: {"v":1,"error":{...}}.
type qmpErrorEnvelope struct {
	V     int       `json:"v"`
	Error *qmpError `json:"error"`
}

// MarshalEnvelope is e in its wire form.
func (e *qmpError) MarshalEnvelope() ([]byte, error) {
	return json.Marshal(qmpErrorEnvelope{V: qmpVersion, Error: e})
}

// asQMPError finds a protocol error in err's chain.
func asQMPError(err error) (*qmpError, bool) {
	var qe *qmpError
	if errors.As(err, &qe) && qe != nil {
		return qe, true
	}
	var pe *protocol.ProtocolError
	if errors.As(err, &pe) && pe != nil {
		return qmpErrFromAuthority(pe), true
	}
	return nil, false
}

// qmpErrFromAuthority translates an internal protocol.ProtocolError into
// the matching unified qmpError without losing code, retryability, or details.
func qmpErrFromAuthority(perr *protocol.ProtocolError) *qmpError {
	if perr == nil {
		return nil
	}
	code := qmpCode(perr.Code)
	spec, ok := qmpCatalog[code]
	if !ok {
		return qmpErr(qmpUnavailable, nil, "%s", perr.Message)
	}
	var details map[string]any
	if len(perr.Details) > 0 {
		details = make(map[string]any, len(perr.Details))
		for k, v := range perr.Details {
			details[k] = v
		}
	}
	return &qmpError{
		Code:      code,
		Message:   perr.Message,
		Retryable: spec.Retryable,
		Details:   details,
	}
}

// qmpExit turns a protocol error into the exit status main() ends with,
// printing its wire form to w first when asJSON is set (then nothing more
// is printed to stderr). Any other error passes through unchanged and exits
// 1, as today.
func qmpExit(err error, asJSON bool, w io.Writer) error {
	qe, ok := asQMPError(err)
	if !ok {
		return err
	}
	if asJSON && w != nil {
		b, merr := qe.MarshalEnvelope()
		if merr != nil {
			return errors.Join(err, merr)
		}
		if _, werr := w.Write(append(b, '\n')); werr != nil {
			return errors.Join(err, werr)
		}
		return &exitError{code: qe.ExitCode()}
	}
	return &exitError{code: qe.ExitCode(), err: qe}
}

// ---------------------------------------------------------------------------
// Envelope

// qmpEnvelope is the head every protocol object and request carries.
type qmpEnvelope struct {
	V int `json:"v"`
}

// qmpCheckVersion refuses a missing or unsupported "v".
func qmpCheckVersion(v int) error {
	if v == 0 {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "v", "supported": qmpSupportedVersions},
			`the request has no "v"; send "v": %d`, qmpVersion)
	}
	if !slices.Contains(qmpSupportedVersions, v) {
		return qmpErr(qmpUnsupportedVersion, map[string]any{"supported": qmpSupportedVersions},
			"version %d is not supported; resend with one of %v", v, qmpSupportedVersions)
	}
	return nil
}

// qmpDecode checks raw's version and decodes it into v. Unknown fields are
// ignored, so adding a field never needs a version bump; malformed JSON is
// invalid_request.
func qmpDecode(raw []byte, v any) error {
	var env qmpEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return qmpErr(qmpInvalidRequest, nil, "the request is not a JSON object: %v", err)
	}
	if err := qmpCheckVersion(env.V); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return qmpErr(qmpInvalidRequest, nil, "the request does not match its schema: %v", err)
	}
	return nil
}

// qmpText checks one English field: valid UTF-8, no NUL, at most maxRunes
// runes (0 for no cap). It is stored verbatim, escaped on render and never
// matched by code; the check only refuses what cannot be stored safely.
func qmpText(field, s string, maxRunes int) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%s must be valid UTF-8 text without NUL", field)
	}
	if n := utf8.RuneCountInString(s); maxRunes > 0 && n > maxRunes {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": field, "max": maxRunes},
			"%s is %d characters; the maximum is %d", field, n, maxRunes)
	}
	return s, nil
}

// qmpParseTime reads an RFC 3339 time from a request as UTC. The control
// host's clock decides every deadline; this only reads the instant.
func qmpParseTime(field, s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, qmpErr(qmpInvalidRequest, map[string]any{"field": field},
			"%s %q is not an RFC 3339 time (2027-01-05T18:20:00Z)", field, s)
	}
	return t.UTC(), nil
}

// ---------------------------------------------------------------------------
// Actors

// Actor kinds: who a protocol step is attributed to.
const (
	qmpKindOperator    = "operator"
	qmpKindDesk        = "desk"
	qmpKindCoordinator = "coordinator"
	qmpKindWorker      = "worker"
	qmpKindTicker      = "ticker"
	qmpKindVerifier    = "verifier"
	qmpKindInboxRunner = "inbox-runner"
)

var qmpActorKinds = []string{qmpKindOperator, qmpKindDesk, qmpKindCoordinator, qmpKindWorker, qmpKindTicker, qmpKindVerifier, qmpKindInboxRunner}

// Attestation levels: what evidence stands behind an actor.
const (
	// qmpAttestDevice: a person on an allowed device confirmed it.
	qmpAttestDevice = "device"
	// qmpAttestClaimed: a local process said it acts for the operator.
	qmpAttestClaimed = "claimed"
	// qmpAttestAgent: an agent acted within the dial.
	qmpAttestAgent = "agent"
	// qmpAttestSystem: the ticker did it by rule.
	qmpAttestSystem = "system"
	// qmpAttestOperatorCapability: storage-verified separate-custody operator proof.
	qmpAttestOperatorCapability = "operator_capability"
	// qmpAttestLiveReadonly: live independent read-only verifier evaluation.
	qmpAttestLiveReadonly = "live_readonly"
)

// Channels an actor arrived by.
const (
	qmpViaTap            = "tap"
	qmpViaBoard          = "board"
	qmpViaCLI            = "cli"
	qmpViaMCP            = "mcp"
	qmpViaSocket         = "socket"
	qmpViaPane           = "pane"
	qmpViaApplyWait      = "apply_wait"
	qmpViaOperatorSigner = "operator_signer"
	qmpViaOperatorSocket = "operator_socket"
)

// qmpActor is who did a step, stamped from the channel it arrived by. A
// request body naming its own actor is ignored; the CLI's --by is kept as
// Claim beside the stamped actor.
type qmpActor struct {
	Kind        string         `json:"kind"`
	Name        string         `json:"name,omitempty"`
	Task        string         `json:"bead,omitempty"` // compat: phase B (#434)
	Claim       string         `json:"claim,omitempty"`
	Attestation qmpAttestation `json:"attestation"`
}

// qmpAttestation is the evidence behind an actor. It is recorded, and
// enforces nothing: who may do what is decided where it always was.
type qmpAttestation struct {
	Level string `json:"level"`
	Via   string `json:"via,omitempty"`
	// device: the allowed device's node name, the one-time nonce's id, and
	// the rev the confirm page showed.
	Device   string `json:"device,omitempty"`
	Nonce    string `json:"nonce,omitempty"`
	ShownRev int    `json:"shown_rev,omitempty"`
	// claimed and agent: the layer the launcher set, whether stdin was a
	// terminal, which agent-harness variables were present (names only,
	// never values), the pane, and whether the desk relays the operator.
	Layer   string   `json:"layer,omitempty"`
	TTY     *bool    `json:"tty,omitempty"`
	Harness []string `json:"harness,omitempty"`
	Pane    string   `json:"pane,omitempty"`
	Relayed bool     `json:"relayed"`
	// agent: the role, and what the autonomy check saw.
	Role         string `json:"role,omitempty"`
	LevelChecked *int   `json:"level_checked,omitempty"`
	ClassChecked *int   `json:"class_checked,omitempty"`
	AutoNote     string `json:"auto_note,omitempty"`
	// system: the rule that fired.
	Rule string `json:"rule,omitempty"`
}

// qmpHarnessEnv are the variables an agent harness or launcher sets. Their
// presence is recorded on a claimed actor, so an agent that says it acts
// for the operator is visible as one.
var qmpHarnessEnv = []string{
	envTask, compatEnvTask, "QUARTERMASTER_ROLE", layerEnv, layerEnvLegacy,
	"PI_CODING_AGENT", "CLAUDECODE", "HERDR_ENV", "HERDR_PANE_ID",
}

// qmpHarnessVars is the harness variables set in this environment, by name.
func qmpHarnessVars(getenv func(string) string) []string {
	var out []string
	for _, k := range qmpHarnessEnv {
		if strings.TrimSpace(getenv(k)) != "" {
			out = append(out, k)
		}
	}
	return out
}

// qmpLocalActor stamps a local caller (the CLI or the board) from its
// environment and its --by claim. Anyone naming the operator is recorded as
// the operator at level claimed, with the context that shows what made the
// claim; anyone else is an agent: the background coordinator by its layer,
// the desk by its layer, a worker by its task. Without those, only the
// claims a local agent makes today (worker, inbox-runner) name the kind;
// any other claim, ticker, verifier or desk included, is the coordinator,
// since the system actors never arrive by the CLI and the desk is known by
// its layer. The claim is kept verbatim either way. It decides nothing:
// authorization is unchanged and still made by the caller.
func qmpLocalActor(cfg Config, getenv func(string) string, by, via string, tty *bool) qmpActor {
	by = strings.TrimSpace(by)
	layer := strings.TrimSpace(getenv(layerEnv))
	if layer == "" {
		layer = strings.TrimSpace(getenv(layerEnvLegacy))
	}
	task := workerTaskEnv(getenv)
	att := qmpAttestation{
		Via:     via,
		Layer:   layer,
		TTY:     tty,
		Harness: qmpHarnessVars(getenv),
		Pane:    strings.TrimSpace(getenv("HERDR_PANE_ID")),
	}
	if cfg.isOperator(by) {
		att.Level = qmpAttestClaimed
		att.Relayed = layer == layerDesk
		return qmpActor{Kind: qmpKindOperator, Name: cfg.operatorName(), Claim: by, Attestation: att}
	}
	att.Level = qmpAttestAgent
	att.Role = strings.TrimSpace(getenv("QUARTERMASTER_ROLE"))
	a := qmpActor{Claim: by, Attestation: att}
	switch {
	case layer2Caller(getenv):
		a.Kind, a.Name = qmpKindCoordinator, coordinatorExecActor
	case layer == layerDesk:
		a.Kind, a.Name = qmpKindDesk, qmpKindDesk
	case task != "":
		a.Kind, a.Task = qmpKindWorker, task
	case by == qmpKindWorker || by == qmpKindInboxRunner:
		a.Kind = by
	default:
		// The CLI's --by defaults to coordinator, and every caller that is
		// not the operator is held to the dial as the coordinator is.
		a.Kind = qmpKindCoordinator
	}
	if a.Kind == qmpKindCoordinator && a.Name == "" && cfg.CoordinatorName != "" {
		a.Name = cfg.CoordinatorName
	}
	return a
}

// qmpSystemActor is the ticker acting by rule.
func qmpSystemActor(rule string) qmpActor {
	return qmpActor{Kind: qmpKindTicker, Name: qmpKindTicker, Attestation: qmpAttestation{Level: qmpAttestSystem, Rule: rule}}
}

// ---------------------------------------------------------------------------
// Ids

// Typed id prefixes. A protocol id is server-minted and opaque: its prefix
// and 12 hex of randomness. Clients never construct or parse one. Goal runs
// keep dlg- ids and verb runs keep 64-hex job ids, minted by their stores.
const (
	qmpIDDecision = "dec"
	qmpIDMessage  = "msg"
	qmpIDSignal   = "sig"
	qmpIDLease    = "lse"
	qmpIDEvent    = "evt"
)

var (
	qmpIDKinds = []string{qmpIDDecision, qmpIDMessage, qmpIDSignal, qmpIDLease, qmpIDEvent}
	qmpIDRE    = regexp.MustCompile(`^(dec|msg|sig|lse|evt)-[0-9a-f]{12}$`)
)

// qmpRandRead is the id randomness; tests replace it.
var qmpRandRead = rand.Read

// qmpNewID mints an id of kind (qmpIDDecision ...). Stores reserve it
// atomically (Mkdir, O_EXCL) and draw again on the rare collision.
func qmpNewID(kind string) (string, error) {
	if !slices.Contains(qmpIDKinds, kind) {
		return "", fmt.Errorf("qmp: unknown id kind %q", kind)
	}
	var b [6]byte
	if _, err := qmpRandRead(b[:]); err != nil {
		return "", err
	}
	return kind + "-" + hex.EncodeToString(b[:]), nil
}

// qmpValidID reports whether id is a protocol id of kind ("" for any kind).
func qmpValidID(kind, id string) bool {
	return qmpIDRE.MatchString(id) && (kind == "" || strings.HasPrefix(id, kind+"-"))
}

// ---------------------------------------------------------------------------
// Idempotency

// Verb families: a key is scoped to one, so the same key may name an answer
// and a message without colliding. Run keys stay in the delegation and job
// stores, which already bind them.
const (
	qmpFamilyRun            = "run"
	qmpFamilyDecisionAsk    = "decision.ask"
	qmpFamilyDecisionAnswer = "decision.answer"
	qmpFamilyMessage        = "message"
	qmpFamilySignal         = "signal"
	qmpFamilyLease          = "lease"
)

// qmpKeyFamilies are the families whose keys this index holds.
var qmpKeyFamilies = []string{qmpFamilyDecisionAsk, qmpFamilyDecisionAnswer, qmpFamilyMessage, qmpFamilySignal, qmpFamilyLease}

// qmpKeyRE is the client idempotency key rule, the one jobs and delegations
// already use.
var qmpKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// qmpCheckKey refuses a key that breaks the rule. "" (no key: a person at
// the CLI, no dedupe) passes.
func qmpCheckKey(key string) error {
	if key == "" || qmpKeyRE.MatchString(key) {
		return nil
	}
	return qmpErr(qmpInvalidRequest, map[string]any{"field": "key", "pattern": qmpKeyRE.String()},
		"key %q is not a valid idempotency key (want %s)", key, qmpKeyRE.String())
}

// qmpRequestDigest is sha256(canonical JSON of req without its top-level
// key, by and at): what a key is bound to. Who sent it and when do not make
// a request different; anything else does.
func qmpRequestDigest(req any) (string, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	b = compatjson.OldViewOf(b, req) // a digest must not move when keys are renamed (issue 434, B1/B2)
	// Numbers stay their literal text (UseNumber): through float64, two
	// integers above 2^53 could digest the same.
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return "", fmt.Errorf("qmp: a request must be a JSON object: %v", err)
	}
	delete(m, "key")
	delete(m, "by")
	delete(m, "at")
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil { // map keys sort, so this is canonical
		return "", err
	}
	return sha256Hex(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// Key record states.
const (
	qmpKeyPending = "pending" // the id is reserved; the first request may not have finished
	qmpKeyDone    = "done"    // Result is what the first request returned
)

// qmpKeyRecord binds one key in one family to the request it first came
// with, stored at keys/<family>/<sha256(key)>.json (by hash, so keys that
// differ only in case stay distinct on a case-insensitive filesystem).
type qmpKeyRecord struct {
	V             int             `json:"v"`
	Family        string          `json:"family"`
	Key           string          `json:"key"`
	RequestDigest string          `json:"request_digest"`
	ID            string          `json:"id,omitempty"`
	State         string          `json:"state"`
	Result        json.RawMessage `json:"result,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	DoneAt        *time.Time      `json:"done_at,omitempty"`
}

func qmpKeysDir() string { return filepath.Join(stateDir(), "keys") }

func qmpKeyPath(family, key string) string {
	return filepath.Join(qmpKeysDir(), family, sha256Hex([]byte(key))+".json")
}

// qmpKeyLocks queues this process's goroutines on one key before they take
// its flock, as the delegation store does.
var qmpKeyLocks sync.Map

func withQMPKeyLock(family, key string, fn func() error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.withAdvisoryLock(context.Background(), "qmp-key:"+family+":"+key, fn)
	}
	path := qmpKeyPath(family, key)
	m, _ := qmpKeyLocks.LoadOrStore(path, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return withFlock(filepath.Dir(path), strings.TrimSuffix(path, ".json")+".lock", fn)
}

func readQMPKey(family, key string) (*qmpKeyRecord, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		rec, gerr := rt.runs.GetIdempotencyKey(context.Background(), family, key)
		if gerr != nil {
			return nil, gerr
		}
		if rec == nil {
			return nil, nil
		}
		out, cerr := storeConvert[qmpKeyRecord](rec)
		if cerr != nil {
			return nil, cerr
		}
		return &out, nil
	}
	b, err := os.ReadFile(qmpKeyPath(family, key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec qmpKeyRecord
	if json.Unmarshal(b, &rec) != nil || rec.Key != key || rec.Family != family ||
		(rec.State != qmpKeyPending && rec.State != qmpKeyDone) {
		// Not a protocol error: retrying cannot fix it, and neither can the
		// caller. It exits 1 and waits for someone to look at the file.
		return nil, fmt.Errorf("qmp: the idempotency record for key %q in %s is corrupt: %s", key, family, qmpKeyPath(family, key))
	}
	return &rec, nil
}

func writeQMPKey(rec qmpKeyRecord) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		srec, cerr := storeConvert[store.IdempotencyKeyRecord](rec)
		if cerr != nil {
			return cerr
		}
		return rt.runs.PutIdempotencyKey(context.Background(), srec)
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(qmpKeyPath(rec.Family, rec.Key), append(b, '\n'))
}

func deleteQMPKey(family, key string) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.runs.DeleteIdempotencyKey(context.Background(), family, key)
	}
	return os.Remove(qmpKeyPath(family, key))
}

// qmpIdempotent runs do at most once per key in family and returns its
// result, with deduped set when an earlier request with the same key and
// the same request digest already ran. The same key with a different
// request returns key_conflict and changes nothing. With key "" do simply
// runs: no key, no dedupe.
//
// idKind, when set, reserves an id of that kind before do runs and passes
// it to do: the binding goes down first, so a crash between do's side
// effect and the stored result leaves a pending record, and the next
// request with that key calls do again with the same id. do must therefore
// be idempotent per id (create under that id with O_EXCL, or find it done).
//
// do returns an error only when it changed nothing; the key then stays
// unbound (a corrected request may reuse it), unless an earlier interrupted
// attempt left it pending. Requests with the same key wait for each other;
// different keys never do.
func qmpIdempotent[T any](family, key string, req any, idKind string, now time.Time, do func(id string) (T, error)) (result T, deduped bool, err error) {
	if !slices.Contains(qmpKeyFamilies, family) {
		return result, false, fmt.Errorf("qmp: %q is not an idempotency family", family)
	}
	if err := qmpCheckKey(key); err != nil {
		return result, false, err
	}
	mint := func() (string, error) {
		if idKind == "" {
			return "", nil
		}
		return qmpNewID(idKind)
	}
	if key == "" {
		id, err := mint()
		if err != nil {
			return result, false, err
		}
		result, err = do(id)
		return result, false, err
	}
	digest, err := qmpRequestDigest(req)
	if err != nil {
		return result, false, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	err = withQMPKeyLock(family, key, func() error {
		rec, err := readQMPKey(family, key)
		if err != nil {
			return err
		}
		if rec != nil && rec.RequestDigest != digest {
			details := map[string]any{"family": family, "key": key}
			if rec.ID != "" {
				details["id"] = rec.ID
			}
			return qmpErr(qmpKeyConflict, details,
				"key %q was already used in %s for a different request; send a new key", key, family)
		}
		if rec != nil && rec.State == qmpKeyDone {
			deduped = true
			if len(rec.Result) == 0 {
				return nil
			}
			return json.Unmarshal(rec.Result, &result)
		}
		fresh := rec == nil
		if fresh {
			id, err := mint()
			if err != nil {
				return err
			}
			rec = &qmpKeyRecord{V: qmpVersion, Family: family, Key: key, RequestDigest: digest, ID: id, State: qmpKeyPending, CreatedAt: now}
			if err := writeQMPKey(*rec); err != nil {
				return err
			}
		}
		res, derr := do(rec.ID)
		if derr != nil {
			if fresh {
				_ = deleteQMPKey(family, key)
			}
			return derr
		}
		b, err := json.Marshal(res)
		if err != nil {
			return err
		}
		done := now
		rec.State, rec.Result, rec.DoneAt = qmpKeyDone, b, &done
		result = res
		// do's side effect has happened: a failure to record it leaves the
		// record pending, and the next request completes under the same id.
		return writeQMPKey(*rec)
	})
	return result, deduped, err
}

// ---------------------------------------------------------------------------
// Events

// Event kinds the nouns emit. A noun may emit a kind not listed here; it
// must match qmpEventKindRE.
const (
	qmpEventRunCreated         = "run.created"
	qmpEventRunUpdated         = "run.updated"
	qmpEventRunFinished        = "run.finished"
	qmpEventRunAmended         = "run.amended"
	qmpEventRunReplyRejected   = "run.reply_rejected"
	qmpEventRunRefused         = "run.refused"
	qmpEventDecisionOpened     = "decision.opened"
	qmpEventDecisionRevised    = "decision.revised"
	qmpEventDecisionAnswered   = "decision.answered"
	qmpEventDecisionSuperseded = "decision.superseded"
	qmpEventDecisionExpired    = "decision.expired"
	qmpEventDecisionWithdrawn  = "decision.withdrawn"
	qmpEventMessageHeld        = "message.held"
	qmpEventMessageDelivered   = "message.delivered"
	qmpEventMessageExpired     = "message.expired"
	qmpEventMessageFailed      = "message.failed"
	qmpEventSignalSet          = "signal.set"
	qmpEventLeaseAcquired      = "lease.acquired"
	qmpEventLeaseReleased      = "lease.released"
	qmpEventLeaseExpired       = "lease.expired"
	// task.* events are written by the task tables' own triggers on the
	// Postgres store (migration 0012), in the transaction that makes the
	// change, for the operator audience. They carry identifiers and field
	// names only, and are a 30-day window: the task tables are the record.
	qmpEventTaskCreated       = "task.created"
	qmpEventTaskStatusChanged = "task.status_changed"
	qmpEventTaskUpdated       = "task.updated"
	qmpEventTaskNoteAdded     = "task.note_added"
	qmpEventTaskLabelAdded    = "task.label_added"
	qmpEventTaskLabelRemoved  = "task.label_removed"
	qmpEventTaskDepAdded      = "task.dep_added"
	qmpEventTaskDepRemoved    = "task.dep_removed"
)

// qmpTaskEventPrefix is the kind prefix of every task.* event.
const qmpTaskEventPrefix = "task."

var qmpEventKindRE = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)

// qmpSubject is what an event is about.
type qmpSubject struct {
	Task     string `json:"bead,omitempty"` // compat: phase B (#434)
	Run      string `json:"run,omitempty"`
	Decision string `json:"decision,omitempty"`
	Message  string `json:"message,omitempty"`
	Signal   string `json:"signal,omitempty"`
	Lease    string `json:"lease,omitempty"`
}

// qmpEvent is one protocol event. Seq is assigned by the sequenced log of
// a later phase and is 0 until then. Events carry no bearer links and no
// secrets.
type qmpEvent struct {
	V        int             `json:"v"`
	Seq      int64           `json:"seq,omitempty"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	At       time.Time       `json:"at"`
	Audience []string        `json:"audience,omitempty"`
	Subject  qmpSubject      `json:"subject"`
	Data     json.RawMessage `json:"data,omitempty"`
	Text     string          `json:"text,omitempty"`
}

// qmpEventSink is where emitted events go. Until the sequenced event log
// exists it is the journal.
type qmpEventSink interface {
	Emit(e qmpEvent) error
}

// journalQMP is the journal kind of a protocol event.
const journalQMP = "qmp"

// qmpJournalSink appends each event to the journal: kind "qmp", the event
// kind as the action, the event's JSON as the text.
type qmpJournalSink struct{}

func (qmpJournalSink) Emit(e qmpEvent) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return appendJournal(journalRecord{At: e.At, Kind: journalQMP, Task: e.Subject.Task, Class: -1, Action: e.Kind, Text: string(b)})
}

var (
	qmpSinkMu sync.RWMutex
	qmpSink   qmpEventSink = eventLogSink{journal: qmpJournalSink{}}
)

// qmpSetSink replaces the event sink and returns a function restoring the
// previous one.
func qmpSetSink(s qmpEventSink) (restore func()) {
	qmpSinkMu.Lock()
	prev := qmpSink
	qmpSink = s
	qmpSinkMu.Unlock()
	return func() {
		qmpSinkMu.Lock()
		qmpSink = prev
		qmpSinkMu.Unlock()
	}
}

// qmpEmit stamps e (v, a fresh evt- id, at when unset, in UTC) and hands it
// to the sink, returning the event as emitted.
func qmpEmit(e qmpEvent) (qmpEvent, error) {
	if !qmpEventKindRE.MatchString(e.Kind) {
		return e, fmt.Errorf("qmp: invalid event kind %q", e.Kind)
	}
	e.V = qmpVersion
	if e.ID == "" {
		id, err := qmpNewID(qmpIDEvent)
		if err != nil {
			return e, err
		}
		e.ID = id
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.At = e.At.UTC()
	qmpSinkMu.RLock()
	s := qmpSink
	qmpSinkMu.RUnlock()
	return e, s.Emit(e)
}
