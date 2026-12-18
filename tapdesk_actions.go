package main

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// One action endpoint for the desk.
//
//	POST /desk/actions                     {verb, target, args, key}
//	POST /desk/actions/assertion/options   {verb, target, args, key}  (self-host passkey challenge)
//	GET  /desk/actions/<id>
//
// MERGE, DISPATCH, HOLD, RESUME, STOP and STATUS go through the job store
// (job.go, docs/jobs.md) with the operator as submitter: the action ID is
// the job ID, the ticker runs it (a new job wakes it), and its progress is
// on /desk/stream as run.* events and readable here by ID. CREATE_TASK,
// SET_LEVEL, AUTONOMY_OFF and AUTONOMY_ON take effect in the request; their
// outcome is in the response, is announced on the stream as a run.finished
// event, and is readable by ID for as long as this server runs. Their key
// is durable: it is bound to the request in the idempotency store
// (qm_core.idempotency_keys on Postgres, <state>/keys otherwise), so a retry
// after a restart returns the first outcome instead of acting again.
//
// The guards are the other operator mutations' (/desk/close): desk
// authentication, the same-origin POST guard, the desk mutation headers, a
// strict JSON body, the live identity recheck and, in a self-host passkey
// session, a fresh single-use assertion bound to the verb, the target and a
// digest of the arguments and key. Closing a task and answering a decision
// stay on their own routes. Nothing in the desk chat reaches this route: it
// is the operator's, from the page.

const (
	deskActionsMaxBytes      = 16 * 1024
	deskActionTitleMaxRunes  = 200
	deskActionDescMaxRunes   = 8000
	deskActionWhyMaxRunes    = 500
	deskActionsRemembered    = 256
	deskActionAssertionKind  = "desk_action"
	deskActionSyncIDPrefix   = "act-"
	deskActionVerbCreateTask = "CREATE_TASK"
	deskActionVerbSetLevel   = "SET_LEVEL"
	deskActionVerbAutoOff    = "AUTONOMY_OFF"
	deskActionVerbAutoOn     = "AUTONOMY_ON"
	// deskActionKeyFamily is the idempotency family immediate actions'
	// keys are bound in.
	deskActionKeyFamily = "desk.action"
)

// errDeskActionInterrupted is a key whose first request stopped between
// acting and recording the outcome: whether it took effect is unknown.
var errDeskActionInterrupted = errors.New("an earlier request with this key was interrupted before its outcome was recorded; check whether it took effect, then send a new key")

// errDeskActionKeyConflict is a key already bound to another action.
var errDeskActionKeyConflict = errors.New("key already used for another action")

// deskActionOnce runs do at most once per key, durably: the binding of key
// to digest survives a restart of this server. The same key and digest
// return the stored outcome (deduped); the same key with another digest is
// errDeskActionKeyConflict. The key is bound as pending before do runs, so
// a crash between do's effect and the stored outcome leaves it pending, and
// a retry is refused (errDeskActionInterrupted) rather than acting twice:
// CREATE_TASK is not idempotent. do reports a failure in the action's state,
// which is recorded like a success.
func deskActionOnce(key, digest, id string, now time.Time, do func() deskAction) (a deskAction, deduped bool, err error) {
	err = withQMPKeyLock(deskActionKeyFamily, key, func() error {
		rec, err := readQMPKey(deskActionKeyFamily, key)
		if err != nil {
			return err
		}
		if rec != nil {
			if rec.RequestDigest != digest || rec.ID != id {
				return errDeskActionKeyConflict
			}
			if rec.State != qmpKeyDone {
				return errDeskActionInterrupted
			}
			if err := json.Unmarshal(rec.Result, &a); err != nil {
				return fmt.Errorf("desk action record for key %q: %w", key, err)
			}
			deduped = true
			return nil
		}
		rec = &qmpKeyRecord{V: qmpVersion, Family: deskActionKeyFamily, Key: key, RequestDigest: digest, ID: id, State: qmpKeyPending, CreatedAt: now}
		if err := writeQMPKey(*rec); err != nil {
			return err
		}
		a = do()
		b, err := json.Marshal(a)
		if err != nil {
			return err
		}
		done := now
		rec.State, rec.Result, rec.DoneAt = qmpKeyDone, b, &done
		return writeQMPKey(*rec)
	})
	return a, deduped, err
}

var (
	deskActionSyncIDRE = regexp.MustCompile(`^act-[0-9a-f]{24}$`)
	// deskActionKeyRE leaves room for the "desk-" the job key gets.
	deskActionKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,58}$`)
)

// deskActionLeases are the lease lengths the page offers for level 8.
var deskActionLeases = map[string]time.Duration{"1h": time.Hour, "4h": 4 * time.Hour, "8h": 8 * time.Hour}

// deskActionArgs are the arguments each verb takes; anything else is refused.
var deskActionArgs = map[string][]string{
	JobVerbMerge:             {"why"},
	JobVerbDispatch:          {"why"},
	JobVerbHold:              {"why"},
	JobVerbResume:            {"why"},
	JobVerbStop:              {"why"},
	JobVerbStatus:            nil,
	deskActionVerbCreateTask: {"title", "description", "repo", "priority"},
	deskActionVerbSetLevel:   {"level", "lease"},
	deskActionVerbAutoOff:    nil,
	deskActionVerbAutoOn:     nil,
}

type deskActionRequest struct {
	Verb                string                    `json:"verb"`
	Target              string                    `json:"target,omitempty"`
	Args                map[string]string         `json:"args,omitempty"`
	Key                 string                    `json:"key"`
	WebAuthnChallengeID string                    `json:"webauthn_challenge_id,omitempty"`
	WebAuthnAssertion   *webAuthnAssertionPayload `json:"webauthn_assertion,omitempty"`
}

// deskAction is the state of one action, as the page reads it.
type deskAction struct {
	ID      string `json:"id"`
	Verb    string `json:"verb"`
	Target  string `json:"target,omitempty"`
	Key     string `json:"key"`
	State   string `json:"state"` // queued | running | parked | done | blocked | needs_tj
	Done    bool   `json:"terminal"`
	Why     string `json:"why,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Task is the task the action made (CREATE_TASK) or acted on.
	Task    string    `json:"task,omitempty"`
	Job     string    `json:"job,omitempty"`
	Deduped bool      `json:"deduped,omitempty"`
	At      time.Time `json:"at"`
}

// deskActionLog remembers the immediate actions' outcomes by ID and by key.
type deskActionLog struct {
	mu    sync.Mutex
	byID  map[string]deskAction
	byKey map[string]string
	order []string
}

func (l *deskActionLog) get(id string) (deskAction, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.byID[id]
	return a, ok
}

func (l *deskActionLog) forKey(key string) (deskAction, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id, ok := l.byKey[key]
	if !ok {
		return deskAction{}, false
	}
	return l.byID[id], true
}

func (l *deskActionLog) put(a deskAction) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byID == nil {
		l.byID, l.byKey = map[string]deskAction{}, map[string]string{}
	}
	if _, seen := l.byID[a.ID]; !seen {
		l.order = append(l.order, a.ID)
	}
	l.byID[a.ID] = a
	l.byKey[a.Key] = a.ID
	for len(l.order) > deskActionsRemembered {
		old := l.byID[l.order[0]]
		delete(l.byID, old.ID)
		if l.byKey[old.Key] == old.ID {
			delete(l.byKey, old.Key)
		}
		l.order = l.order[1:]
	}
}

// validatedDeskAction is a request the server will act on.
type validatedDeskAction struct {
	Verb   string
	Target string
	Args   map[string]string
	Key    string
	// Digest is what the passkey assertion is bound to besides the verb and
	// target: the canonical arguments and the key.
	Digest       string
	Level        int
	Lease        time.Duration
	Priority     int
	AssertTarget webAuthnApprovalTarget
}

func deskActionText(raw string, max int, what string) (string, string) {
	if !utf8.ValidString(raw) {
		return "", what + " must be valid UTF-8"
	}
	for _, r := range raw {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f {
			return "", what + " contains control characters"
		}
	}
	s := strings.TrimSpace(raw)
	if utf8.RuneCountInString(s) > max {
		return "", fmt.Sprintf("%s exceeds %d characters", what, max)
	}
	return s, ""
}

func validateDeskAction(cfg Config, req deskActionRequest) (validatedDeskAction, int, string) {
	verb := strings.ToUpper(strings.TrimSpace(req.Verb))
	allowed, known := deskActionArgs[verb]
	if !known {
		return validatedDeskAction{}, http.StatusBadRequest, "unknown verb"
	}
	if !deskActionKeyRE.MatchString(req.Key) {
		return validatedDeskAction{}, http.StatusBadRequest, "key must be 1-59 characters of letters, digits, '.', '_' or '-'"
	}
	v := validatedDeskAction{Verb: verb, Target: strings.TrimSpace(req.Target), Key: req.Key, Args: map[string]string{}, Level: -1, Priority: 2}
	for k, val := range req.Args {
		if !slices.Contains(allowed, k) {
			return validatedDeskAction{}, http.StatusBadRequest, fmt.Sprintf("%s takes no argument %q", verb, k)
		}
		max := deskActionWhyMaxRunes
		switch k {
		case "title":
			max = deskActionTitleMaxRunes
		case "description":
			max = deskActionDescMaxRunes
		}
		s, bad := deskActionText(val, max, k)
		if bad != "" {
			return validatedDeskAction{}, http.StatusBadRequest, bad
		}
		if s != "" {
			v.Args[k] = s
		}
	}
	switch verb {
	case JobVerbMerge:
		if v.Target == "" || validateJobTarget(v.Target, true) != nil || strings.Contains(v.Target, "..") {
			return validatedDeskAction{}, http.StatusBadRequest, "MERGE takes a task ID or a GitHub pull request URL"
		}
	case JobVerbDispatch, JobVerbHold, JobVerbResume, JobVerbStop:
		if v.Target == layer2Target || !isValidDeskAutonomyBeadID(v.Target) {
			return validatedDeskAction{}, http.StatusBadRequest, verb + " takes a task ID"
		}
	case JobVerbStatus:
		if v.Target != "" && (validateJobTarget(v.Target, true) != nil || strings.Contains(v.Target, "..")) {
			return validatedDeskAction{}, http.StatusBadRequest, "STATUS takes a task ID, a pull request URL or nothing"
		}
	default:
		if v.Target != "" {
			return validatedDeskAction{}, http.StatusBadRequest, verb + " takes no target"
		}
	}
	switch verb {
	case deskActionVerbCreateTask:
		if v.Args["title"] == "" {
			return validatedDeskAction{}, http.StatusBadRequest, "a task needs a title"
		}
		if strings.ContainsAny(v.Args["title"], "\n\r") {
			return validatedDeskAction{}, http.StatusBadRequest, "a title is one line"
		}
		if repo := v.Args["repo"]; repo != "" {
			if _, ok := cfg.Repos[repo]; !ok {
				return validatedDeskAction{}, http.StatusBadRequest, fmt.Sprintf("repo %q is not a configured [repos] key", repo)
			}
		}
		if p := v.Args["priority"]; p != "" {
			n, err := parsePriority(p)
			if err != nil {
				return validatedDeskAction{}, http.StatusBadRequest, "priority is 0-4"
			}
			v.Priority = n
		}
	case deskActionVerbSetLevel:
		n, err := strconv.Atoi(v.Args["level"])
		if err != nil || n < 0 || n > 9 || v.Args["level"] != strconv.Itoa(n) {
			return validatedDeskAction{}, http.StatusBadRequest, "level is 0-8"
		}
		lease := v.Args["lease"]
		switch {
		case n == 9:
			return validatedDeskAction{}, http.StatusForbidden, "level 9 is set only on a task, with a lease, never globally"
		case n == 8:
			d, ok := deskActionLeases[lease]
			if !ok {
				return validatedDeskAction{}, http.StatusBadRequest, "level 8 is a lease: lease must be 1h, 4h or 8h"
			}
			v.Lease = d
		case lease != "":
			return validatedDeskAction{}, http.StatusBadRequest, "only level 8 takes a lease"
		case n > cfg.Autonomy.Max:
			return validatedDeskAction{}, http.StatusForbidden, fmt.Sprintf("level %d is above [autonomy] max %d; only level 8, as a lease, goes past it", n, cfg.Autonomy.Max)
		}
		v.Level = n
	}
	canon, err := json.Marshal(struct {
		Verb   string            `json:"verb"`
		Target string            `json:"target"`
		Args   map[string]string `json:"args"`
		Key    string            `json:"key"`
	}{v.Verb, v.Target, v.Args, v.Key})
	if err != nil {
		return validatedDeskAction{}, http.StatusBadRequest, "invalid action"
	}
	v.Digest = sha256HexString(string(canon))
	// A challenge needs a task; an action with no target is bound to "-".
	v.AssertTarget = webAuthnApprovalTarget{Kind: deskActionAssertionKind, Task: cmp.Or(v.Target, "-"), Action: v.Verb, Ref: v.Key, TextHash: v.Digest}
	return v, 0, ""
}

// deskActionJob is the job view as the page reads an action.
func deskActionFromJob(v JobView) deskAction {
	return deskAction{
		ID: v.Job, Verb: v.Verb, Target: v.Target, Key: v.Key, State: v.State, Done: v.Terminal,
		Why: v.Why, Summary: v.Summary, Task: v.Bead, Job: v.Job, Deduped: v.Deduped, At: v.UpdatedAt,
	}
}

// handleDeskActions serves /desk/actions and its subpaths.
func (s *tapServer) handleDeskActions(w http.ResponseWriter, r *http.Request) {
	switch rest := strings.TrimPrefix(r.URL.Path, "/desk/actions"); {
	case rest == "":
		s.handleDeskActionPost(w, r)
	case rest == "/assertion/options":
		s.handleDeskActionAssertionOptions(w, r)
	case strings.HasPrefix(rest, "/") && !strings.Contains(rest[1:], "/"):
		s.handleDeskActionGet(w, r, rest[1:])
	default:
		if _, ok := s.requireDeskAuth(w, r, true); ok {
			s.refuseJSON(w, http.StatusNotFound, "", "unknown desk action route")
		}
	}
}

func (s *tapServer) handleDeskActionGet(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "an action is read with GET")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case deskActionSyncIDRE.MatchString(id):
		if a, ok := s.deskActions.get(id); ok {
			writeWebAuthnJSON(w, http.StatusOK, a)
			return
		}
	case jobIDRE.MatchString(id):
		spec, events, err := loadJob(id)
		if err == nil {
			writeWebAuthnJSON(w, http.StatusOK, deskActionFromJob(reconstructJob(spec, events, s.now())))
			return
		}
	}
	s.refuseJSON(w, http.StatusNotFound, "", "no such action")
}

// deskActionGuards are the checks every action POST passes before its body
// is read. It returns the identity on success.
func (s *tapServer) deskActionGuards(w http.ResponseWriter, r *http.Request, what string) (tapIdentity, bool) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return tapIdentity{}, false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", what+" requires POST")
		return tapIdentity{}, false
	}
	if !s.requireSameOriginPost(w, r, "") || !s.requireDeskMutationHeaders(w, r, "") {
		return tapIdentity{}, false
	}
	return ident, true
}

func (s *tapServer) readDeskAction(w http.ResponseWriter, r *http.Request, ident tapIdentity) (deskActionRequest, validatedDeskAction, bool) {
	var req deskActionRequest
	if err := decodeStrictJSONBody(w, r, deskActionsMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid action payload")
		return req, validatedDeskAction{}, false
	}
	parsed, status, errMsg := validateDeskAction(s.fullCfg, req)
	if errMsg != "" {
		s.refuseJSON(w, status, "", errMsg)
		return req, validatedDeskAction{}, false
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, "", reason)
		return req, validatedDeskAction{}, false
	}
	return req, parsed, true
}

// handleDeskActionAssertionOptions mints the passkey challenge for one exact
// action, as /desk/close/assertion/options does for a close.
func (s *tapServer) handleDeskActionAssertionOptions(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.deskActionGuards(w, r, "action assertion options")
	if !ok {
		return
	}
	if !ident.SelfHost {
		s.refuseJSON(w, http.StatusForbidden, "", "per-action WebAuthn assertions are only used for self-host sessions")
		return
	}
	req, parsed, ok := s.readDeskAction(w, r, ident)
	if !ok {
		return
	}
	if req.WebAuthnChallengeID != "" || req.WebAuthnAssertion != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "assertion options take the action only")
		return
	}
	if !s.selfHostNeedsAssertion(ident, deskActionIsHigh(parsed.Verb)) {
		writeNoAssertionNeeded(w)
		return
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, "", "self-host WebAuthn mode is not active")
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, "", "no active operator passkeys are enrolled")
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	ch, err := s.mintWebAuthnChallenge(webAuthnPurposeApproval, ident.SessionID, "", &parsed.AssertTarget, s.now())
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not mint action approval challenge")
		return
	}
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"challenge_id": ch.ID,
		"publicKey": map[string]any{
			"challenge":        base64.RawURLEncoding.EncodeToString(ch.Challenge),
			"rpId":             rpID,
			"timeout":          int(tapWebAuthnChallengeTTL.Milliseconds()),
			"userVerification": webAuthnUserVerification(tapCfg.SelfHostWebAuthnRequireUV),
			"allowCredentials": webAuthnAllowCredentials(activePasskeys),
		},
	})
}

func (s *tapServer) handleDeskActionPost(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.deskActionGuards(w, r, "a desk action")
	if !ok {
		return
	}
	req, parsed, ok := s.readDeskAction(w, r, ident)
	if !ok {
		return
	}
	var approvedBy *tapPasskey
	if s.selfHostMustVerify(ident, func() bool { return deskActionIsHigh(parsed.Verb) }, req.WebAuthnChallengeID != "" || req.WebAuthnAssertion != nil) {
		pk, assertOK := s.verifySelfHostCloseAssertion(w, r, ident, "", parsed.AssertTarget, req.WebAuthnChallengeID, req.WebAuthnAssertion)
		if !assertOK {
			return
		}
		approvedBy = &pk
	}
	operator := s.fullCfg.operatorName()
	via := "desk " + formatTapVia(ident, approvedBy)
	now := s.now().UTC()

	if _, isJob := map[string]bool{JobVerbMerge: true, JobVerbDispatch: true, JobVerbHold: true, JobVerbResume: true, JobVerbStop: true, JobVerbStatus: true}[parsed.Verb]; isJob {
		// The request names the desk, not the device or passkey: the same
		// action and key retried from another device is the same job. The
		// device is in the log line and the journal.
		why := "via desk"
		if extra := parsed.Args["why"]; extra != "" {
			why = extra + " (via desk)"
		}
		v, err := submitJob(JobRequest{Verb: parsed.Verb, Target: parsed.Target, Why: why, By: operator, Class: -1}, "desk-"+parsed.Key, now)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errJobKeyConflict) {
				status = http.StatusConflict
			} else if errors.Is(err, errJob) {
				status = http.StatusBadRequest
			}
			s.refuseJSON(w, status, "", "action not queued: "+err.Error())
			return
		}
		s.logf("tap: desk action %s %s queued as job %s by %s via %s", parsed.Verb, orDash(parsed.Target), short(v.Job), operator, via)
		if !v.Deduped {
			_ = appendJournal(journalRecord{At: now, Kind: journalJob, Bead: v.Bead, Class: -1, Action: strings.ToLower(parsed.Verb), Pass: true, Text: fmt.Sprintf("job %s submitted by %s via %s", short(v.Job), operator, via)})
		}
		writeWebAuthnJSON(w, http.StatusAccepted, deskActionFromJob(v))
		return
	}

	// An immediate action: the same key is the same action, durably. The
	// digest covers the verb, the arguments and the key: anything else
	// under this key is a different action.
	s.deskActionMu.Lock()
	defer s.deskActionMu.Unlock()
	id := deskActionSyncIDPrefix + sha256HexString(parsed.Key + "\x00" + parsed.Digest)[:24]
	var runErr error
	a, deduped, err := deskActionOnce(parsed.Key, parsed.Digest, id, now, func() deskAction {
		a := deskAction{ID: id, Verb: parsed.Verb, Key: parsed.Key, At: now, Done: true}
		summary, task, err := s.runImmediateDeskAction(parsed, operator, via, now)
		a.Task = task
		if err != nil {
			runErr = err
			a.State, a.Why = JobStateBlocked, err.Error()
		} else {
			a.State, a.Summary = JobStateDone, summary
		}
		return a
	})
	switch {
	case errors.Is(err, errDeskActionKeyConflict), errors.Is(err, errDeskActionInterrupted):
		s.refuseJSON(w, http.StatusConflict, "", err.Error())
		return
	case err != nil && a.ID == "":
		s.refuseJSON(w, http.StatusInternalServerError, "", "action not run: "+err.Error())
		return
	case err != nil:
		// It ran, but its outcome was not recorded: a retry with this key
		// is refused as interrupted rather than acting again.
		s.logf("tap: desk action %s ran but its key %q was not recorded: %v", a.Verb, parsed.Key, err)
	}
	if deduped {
		s.deskActions.put(a)
		a.Deduped = true
		writeWebAuthnJSON(w, http.StatusOK, a)
		return
	}
	err = runErr
	s.deskActions.put(a)
	s.invalidateInboxCache()
	s.announceDeskAction(a)
	s.logf("tap: desk action %s %s by %s via %s: %s", a.Verb, a.State, operator, via, firstNonEmpty(a.Summary, a.Why))
	status := http.StatusOK
	if err != nil {
		status = http.StatusConflict
	}
	writeWebAuthnJSON(w, status, a)
}

// runImmediateDeskAction carries out an action that is not a job.
func (s *tapServer) runImmediateDeskAction(v validatedDeskAction, operator, via string, now time.Time) (summary, task string, err error) {
	switch v.Verb {
	case deskActionVerbCreateTask:
		var labels []string
		if repo := v.Args["repo"]; repo != "" {
			labels = append(labels, repoLabel+repo)
		}
		create := s.deskCreateTask
		if create == nil {
			create = Beads{}.Create
		}
		b, err := create(BeadCreateOpts{Title: v.Args["title"], Type: "task", Priority: v.Priority, Description: v.Args["description"], Labels: labels})
		if err != nil {
			return "", "", err
		}
		note := fmt.Sprintf("CREATED [%s] via %s", operator, via)
		if nerr := (Beads{}).Note(b.ID, note); nerr != nil {
			return "created " + b.ID + " (its provenance note failed: " + nerr.Error() + ")", b.ID, nil
		}
		return "created " + b.ID + ": " + b.Title, b.ID, nil
	case deskActionVerbSetLevel:
		msg, err := setGlobalLevel(s.fullCfg, v.Level, v.Lease, now)
		if err != nil {
			return "", "", err
		}
		_ = appendJournal(journalRecord{At: now, Kind: journalLevel, Class: -1, Text: fmt.Sprintf("global level set by %s via %s", operator, via)})
		return msg, "", nil
	case deskActionVerbAutoOff, deskActionVerbAutoOn:
		off := v.Verb == deskActionVerbAutoOff
		if err := setAutonomyStopped(off, now); err != nil {
			return "", "", err
		}
		word := "on"
		if off {
			word = "off"
		}
		_ = appendJournal(journalRecord{At: now, Kind: journalLevel, Class: -1, Text: fmt.Sprintf("autonomy %s by %s via %s", word, operator, via)})
		if off {
			return fmt.Sprintf("autonomy off: every task is capped at level %d", stopCap), "", nil
		}
		return "autonomy on: tasks go ahead up to their level", "", nil
	}
	return "", "", errors.New("unknown action")
}

// announceDeskAction puts an immediate action's outcome on the event log,
// where /desk/stream sees it.
func (s *tapServer) announceDeskAction(a deskAction) {
	data, _ := json.Marshal(map[string]any{"kind": "desk_action", "run_id": a.ID, "verb": a.Verb, "event": a.State})
	_, _ = qmpEmit(qmpEvent{
		Kind:     qmpEventRunFinished,
		At:       a.At,
		Audience: []string{qmpKindDesk},
		Subject:  qmpSubject{Bead: a.Task, Run: a.ID},
		Data:     data,
		Text:     shortTitle(fmt.Sprintf("desk %s %s", strings.ToLower(a.Verb), a.State), 140),
	})
}

// deskActionVerbs lists the verbs, for the docs and tests.
func deskActionVerbs() []string { return slices.Sorted(maps.Keys(deskActionArgs)) }
