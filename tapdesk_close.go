package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Human-gated task close endpoints for /desk:
//   - POST /desk/close
//   - POST /desk/close/assertion/options (self-host WebAuthn challenge mint)
//
// Security invariants:
//   - Tailnet peer auth + live policy/secret revocation + worker-host refusal
//     (requireDeskAuth + recheckLiveTapIdentity).
//   - Strict same-origin POST guard (requireSameOriginPost) AND custom CSRF
//     header (X-Quartermaster-Desk: 1) + application/json Content-Type checked
//     before reading any request body or mutating state.
//   - Authoritative V2 fail-closed gate: refuses legacy direct close under
//     authoritative_v2 unless an authoritative engine is wired.
//   - Hard wall on self-host WebAuthn: bare session cookie is always refused
//     with 403; every self-host close requires a fresh, single-use,
//     session-bound WebAuthn assertion cryptographically bound to the exact
//     (bead, normalized reason SHA-256) tuple.
//   - Human-only close path: closes via closeBead with the configured operator
//     identity (--by human equivalent audit note) plus explicit tap/passkey
//     provenance note, then archives obsolete stale-triage inbox entries for
//     that bead only.

const (
	tapKindClose            = "close"
	deskClosePostMaxBytes   = 32 * 1024
	deskCloseMaxReasonRunes = 500
)

// tapCloseEnv supplies the bead close and inbox/snooze cleanup hooks used by
// POST /desk/close. Production falls back to liveCloseEnv and live inbox/snooze
// stores; tests inject deterministic fakes.
type tapCloseEnv struct {
	env          closeEnv
	readInbox    func() ([]InboxItem, error)
	archiveInbox func(files []string) (int, error)
	clearSnooze  func(id string) error
}

type deskCloseAssertionOptionsRequest struct {
	Bead   string `json:"bead"`
	Reason string `json:"reason"`
}

type deskCloseRequest struct {
	Bead                string                    `json:"bead"`
	Reason              string                    `json:"reason"`
	WebAuthnChallengeID string                    `json:"webauthn_challenge_id,omitempty"`
	WebAuthnAssertion   *webAuthnAssertionPayload `json:"webauthn_assertion,omitempty"`
}

type deskCloseResponse struct {
	OK            bool   `json:"ok"`
	Bead          string `json:"bead"`
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	ArchivedInbox int    `json:"archived_inbox,omitempty"`
	Message       string `json:"message"`
	Warning       string `json:"warning,omitempty"`
}

type validatedDeskClose struct {
	Bead       string
	Reason     string
	ReasonHash string
	Target     webAuthnApprovalTarget
}

func normalizeDeskCloseReason(raw string) (string, int, string) {
	if !utf8.ValidString(raw) {
		return "", http.StatusBadRequest, "close reason must be valid UTF-8"
	}
	for _, r := range raw {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f {
			return "", http.StatusBadRequest, "close reason contains invalid control characters"
		}
	}
	normalized := strings.Join(strings.Fields(raw), " ")
	if normalized == "" {
		return "", http.StatusBadRequest, "close reason is required"
	}
	if utf8.RuneCountInString(normalized) > deskCloseMaxReasonRunes {
		return "", http.StatusBadRequest, fmt.Sprintf("close reason exceeds %d characters", deskCloseMaxReasonRunes)
	}
	return normalized, 0, ""
}

func validateDeskCloseParams(rawBead, rawReason string) (validatedDeskClose, int, string) {
	if rawBead == layer2Target {
		return validatedDeskClose{}, http.StatusForbidden, "Layer 2 coordinator target cannot be closed via /desk/close"
	}
	if !isValidDeskAutonomyBeadID(rawBead) {
		return validatedDeskClose{}, http.StatusBadRequest, "invalid task ID"
	}
	reason, status, errMsg := normalizeDeskCloseReason(rawReason)
	if errMsg != "" {
		return validatedDeskClose{}, status, errMsg
	}
	reasonHash := sha256HexString(reason)
	return validatedDeskClose{
		Bead:       rawBead,
		Reason:     reason,
		ReasonHash: reasonHash,
		Target: webAuthnApprovalTarget{
			Kind:     tapKindClose,
			Task:     rawBead,
			Action:   "close",
			Ref:      "close",
			TextHash: reasonHash,
		},
	}, 0, ""
}

func (s *tapServer) verifySelfHostCloseAssertion(
	w http.ResponseWriter,
	r *http.Request,
	ident tapIdentity,
	bead string,
	target webAuthnApprovalTarget,
	challengeID string,
	assertion *webAuthnAssertionPayload,
) (tapPasskey, bool) {
	if !ident.SelfHost {
		return tapPasskey{}, true
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, bead, "self-host WebAuthn passkey mode is not active")
		return tapPasskey{}, false
	}
	challengeID = strings.TrimSpace(challengeID)
	if challengeID == "" || assertion == nil {
		s.refuseJSON(w, http.StatusForbidden, bead, "a fresh WebAuthn passkey assertion is required for self-host task close")
		return tapPasskey{}, false
	}
	now := s.now()
	ch, err := s.consumeWebAuthnChallenge(challengeID, webAuthnPurposeApproval, ident.SessionID, "", &target, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, bead, err.Error())
		return tapPasskey{}, false
	}
	origin, err := s.webAuthnOrigin()
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, bead, err.Error())
		return tapPasskey{}, false
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, bead, err.Error())
		return tapPasskey{}, false
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, bead, "no active operator passkeys enrolled")
		return tapPasskey{}, false
	}
	pk, err := verifyWebAuthnAssertion(*assertion, activePasskeys, ch.Challenge, rpID, origin, tapCfg.SelfHostWebAuthnRequireUV, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, bead, err.Error())
		return tapPasskey{}, false
	}
	return pk, true
}

func (s *tapServer) closeEnvForTap() (closeEnv, func() ([]InboxItem, error), func([]string) (int, error), func(string) error) {
	var env closeEnv
	readInboxFn := readInbox
	archiveInboxFn := inboxDoneFiles
	clearSnoozeFn := func(id string) error {
		st := loadSnoozeState()
		if _, ok := st.Beads[id]; !ok {
			return nil
		}
		return mutateSnoozeState(s.now(), func(cur *SnoozeState) error {
			delete(cur.Beads, id)
			return nil
		})
	}
	if s.deskClose != nil {
		env = s.deskClose.env
		if s.deskClose.readInbox != nil {
			readInboxFn = s.deskClose.readInbox
		}
		if s.deskClose.archiveInbox != nil {
			archiveInboxFn = s.deskClose.archiveInbox
		}
		if s.deskClose.clearSnooze != nil {
			clearSnoozeFn = s.deskClose.clearSnooze
		}
	} else {
		env = liveCloseEnv(s.fullCfg)
	}
	if env.now == nil {
		env.now = s.now
	}
	if env.enforce == nil {
		env.enforce = func(b Bead, by string) (string, error) { return s.fullCfg.enforce(b, "close", by) }
	}
	return env, readInboxFn, archiveInboxFn, clearSnoozeFn
}

func (s *tapServer) refuseIfCloseAuthoritativeV2(w http.ResponseWriter, ident tapIdentity, bead string) bool {
	if s.v1Authority == nil {
		return false
	}
	if s.deskClose != nil && s.deskClose.env.authority != nil {
		return false
	}
	tapCfg, cerr := s.currentTapConfig()
	if cerr != nil {
		s.refuseJSON(w, http.StatusServiceUnavailable, bead, "tap policy unavailable")
		return true
	}
	if !ident.SelfHost && !tapCfg.isExclusiveNonAgentDevice(ident.Device) {
		s.refuseJSON(w, http.StatusForbidden, bead, "shared remote device requires separate-custody operator proof via authoritative ingress")
		return true
	}
	s.refuseJSON(w, http.StatusServiceUnavailable, bead, "direct /desk/close is disabled under authoritative_v2; use single-authority ApplyWait ingress")
	return true
}

// handleInboxDeskCloseAssertionOptions mints a fresh single-use WebAuthn
// approval challenge bound to the exact requested (bead, reason) close tuple.
func (s *tapServer) handleInboxDeskCloseAssertionOptions(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "close assertion options requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	if !ident.SelfHost {
		s.refuseJSON(w, http.StatusForbidden, "", "per-action WebAuthn assertions are only used for self-host sessions")
		return
	}
	var req deskCloseAssertionOptionsRequest
	if err := decodeStrictJSONBody(w, r, deskClosePostMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid close assertion options payload")
		return
	}
	parsed, status, errMsg := validateDeskCloseParams(req.Bead, req.Reason)
	if errMsg != "" {
		safeBead := ""
		if isValidDeskAutonomyBeadID(req.Bead) {
			safeBead = req.Bead
		}
		s.refuseJSON(w, status, safeBead, errMsg)
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, parsed.Bead, reason)
		return
	}
	if s.refuseIfCloseAuthoritativeV2(w, ident, parsed.Bead) {
		return
	}
	if !s.selfHostNeedsAssertion(ident, true) {
		writeNoAssertionNeeded(w)
		return
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, parsed.Bead, "self-host WebAuthn mode is not active")
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, parsed.Bead, "no active operator passkeys are enrolled")
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, parsed.Bead, err.Error())
		return
	}
	ch, err := s.mintWebAuthnChallenge(webAuthnPurposeApproval, ident.SessionID, "", &parsed.Target, s.now())
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, parsed.Bead, "could not mint close approval challenge")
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

func obsoleteInboxFilesForClosedBead(items []InboxItem, closedBead Bead) []string {
	if closedBead.ID == "" || len(items) == 0 {
		return nil
	}
	closedBead.Status = StatusClosed
	active := map[string]Thread{closedBead.ID: {Bead: closedBead}}
	var files []string
	for _, it := range items {
		if it.Bead != closedBead.ID || it.File == "" {
			continue
		}
		if it.Kind == EventLikelyStale || inboxObsolete(it, active) {
			files = append(files, it.File)
		}
	}
	return files
}

// handleInboxDeskClose handles human-gated task closes from the /desk Web UI
// (POST /desk/close).
func (s *tapServer) handleInboxDeskClose(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "task close requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	var req deskCloseRequest
	if err := decodeStrictJSONBody(w, r, deskClosePostMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid close payload: "+err.Error())
		return
	}
	parsed, status, errMsg := validateDeskCloseParams(req.Bead, req.Reason)
	if errMsg != "" {
		safeBead := ""
		if isValidDeskAutonomyBeadID(req.Bead) {
			safeBead = req.Bead
		}
		s.refuseJSON(w, status, safeBead, errMsg)
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, parsed.Bead, reason)
		return
	}
	if s.refuseIfCloseAuthoritativeV2(w, ident, parsed.Bead) {
		return
	}

	var approvedBy *tapPasskey
	supplied := req.WebAuthnChallengeID != "" || req.WebAuthnAssertion != nil
	if s.selfHostMustVerify(ident, func() bool { return true }, supplied) {
		pk, assertOK := s.verifySelfHostCloseAssertion(w, r, ident, parsed.Bead, parsed.Target, req.WebAuthnChallengeID, req.WebAuthnAssertion)
		if !assertOK {
			return
		}
		approvedBy = &pk
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cEnv, readInboxFn, archiveInboxFn, clearSnoozeFn := s.closeEnvForTap()
	b, err := cEnv.show(parsed.Bead)
	if err != nil {
		s.refuseJSON(w, http.StatusNotFound, parsed.Bead, "task not found: "+parsed.Bead)
		return
	}
	if b.Status == StatusClosed {
		s.refuseJSON(w, http.StatusConflict, parsed.Bead, parsed.Bead+" is already closed")
		return
	}

	operator := s.fullCfg.operatorName()
	via := formatTapVia(ident, approvedBy)
	var closeOut bytes.Buffer
	if err := closeBead(s.fullCfg, cEnv, parsed.Bead, parsed.Reason, operator, &closeOut); err != nil {
		lower := strings.ToLower(err.Error())
		httpCode := http.StatusInternalServerError
		switch {
		case strings.Contains(lower, "already closed"),
			strings.Contains(lower, "autoresearch"),
			strings.Contains(lower, "active"),
			strings.Contains(lower, "conflict"):
			httpCode = http.StatusConflict
		case strings.Contains(lower, "not found"):
			httpCode = http.StatusNotFound
		}
		s.refuseJSON(w, httpCode, parsed.Bead, "could not close task: "+err.Error())
		return
	}

	var warnings []string
	if cEnv.note != nil {
		auditNote := fmt.Sprintf("CLOSED [%s] via %s — %s", operator, via, parsed.Reason)
		if nerr := cEnv.note(parsed.Bead, auditNote); nerr != nil {
			warnings = append(warnings, "provenance audit note failed: "+nerr.Error())
		}
	}

	archived := 0
	if readInboxFn != nil && archiveInboxFn != nil {
		items, ierr := readInboxFn()
		if ierr != nil {
			warnings = append(warnings, "inbox cleanup read failed: "+ierr.Error())
		} else if files := obsoleteInboxFilesForClosedBead(items, b); len(files) > 0 {
			n, aerr := archiveInboxFn(files)
			archived = n
			if aerr != nil {
				warnings = append(warnings, "inbox cleanup failed: "+aerr.Error())
			}
		}
	}
	if clearSnoozeFn != nil {
		if serr := clearSnoozeFn(parsed.Bead); serr != nil {
			warnings = append(warnings, "snooze cleanup failed: "+serr.Error())
		}
	}

	s.invalidateInboxCache()
	msg := fmt.Sprintf("Closed %s as %s via %s.", parsed.Bead, operator, via)
	resp := deskCloseResponse{
		OK:            true,
		Bead:          parsed.Bead,
		Status:        StatusClosed,
		Reason:        parsed.Reason,
		ArchivedInbox: archived,
		Message:       msg,
		Warning:       strings.Join(warnings, "; "),
	}
	s.logf("tap: %s", msg)
	writeWebAuthnJSON(w, http.StatusOK, resp)
}
