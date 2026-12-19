package main

import (
	"net/http"
	"strconv"
	"strings"
)

// When a self-host passkey session must sign a decision.
//
// A self-host desk session is unlocked with a passkey (the
// __Host-qm_desk_session cookie). With [tap] passkey_per_decision = "all",
// every decision, note and close from that session also
// needs a fresh WebAuthn assertion bound to exactly that request. With
// "critical", the default, the unlocked session is enough for routine
// calls, and these keep the fresh target-bound assertion:
//
//   - a decision that crosses a stop line: a CRITICAL or STOP: question
//     (by marker or by the conservative screen), a plan with a step that
//     stops, an approval prompt's standing or countdown grant or one
//     releasing a destructive command;
//   - a question card created with --require-passkey (never relaxed: it
//     needs the assertion from every device, as before);
//   - the /desk/actions verb MERGE;
//   - closing a task.
//
// With "session", the unlocked session is enough for everything above too:
// the passkey that unlocked it is the only one asked for, until the session
// expires ([tap] self_host_webauthn_session_ttl, default 8h) or is locked.
// A question card created with --require-passkey still needs its own
// assertion, and an assertion that is supplied is still verified.
//
// The server decides from the live decision, never from the request. Every
// other check is unchanged: tailnet and device authentication, the unlocked
// session, same-origin and CSRF headers, the one-time signed nonce and its
// TTL and target binding, and --expect hash checks.
// Remote allowlisted devices are unaffected (they never had per-request
// assertions, and a passkey card still demands one from them).

const (
	passkeyPerDecisionAll      = "all"
	passkeyPerDecisionCritical = "critical"
	passkeyPerDecisionSession  = "session"
)

// passkeyMode is the live [tap] passkey_per_decision. An unreadable config,
// or a value a live reload picked up without validating it, reads as "all".
func (s *tapServer) passkeyMode() string {
	cfg, err := s.currentTapConfig()
	if err != nil {
		return passkeyPerDecisionAll
	}
	switch cfg.PasskeyPerDecision {
	case "", passkeyPerDecisionCritical:
		return passkeyPerDecisionCritical
	case passkeyPerDecisionSession:
		return passkeyPerDecisionSession
	}
	return passkeyPerDecisionAll
}

// passkeyEveryDecision reports whether the live tap config asks for an
// assertion on every self-host decision.
func (s *tapServer) passkeyEveryDecision() bool {
	return s.passkeyMode() == passkeyPerDecisionAll
}

// selfHostNeedsAssertion reports whether a self-host session must sign this
// request: high says the request is one of the kinds that always need it
// unless the session alone is enough ("session"). It is false for anyone
// but a self-host session (whose other checks are their own). A
// --require-passkey card is checked by its callers, never here.
func (s *tapServer) selfHostNeedsAssertion(ident tapIdentity, high bool) bool {
	if !ident.SelfHost {
		return false
	}
	switch s.passkeyMode() {
	case passkeyPerDecisionSession:
		return false
	case passkeyPerDecisionAll:
		return true
	}
	return high
}

// selfHostMustVerify is selfHostNeedsAssertion for a request that may
// carry an assertion anyway: one that is supplied is always verified, so a
// bad, replayed or misbound assertion is refused whatever the policy.
// high is only evaluated for a self-host session, since reading the live
// decision costs a pane or store read.
func (s *tapServer) selfHostMustVerify(ident tapIdentity, high func() bool, supplied bool) bool {
	if !ident.SelfHost {
		return false
	}
	if supplied {
		return true
	}
	switch s.passkeyMode() {
	case passkeyPerDecisionSession:
		return false
	case passkeyPerDecisionAll:
		return true
	}
	return high()
}

// formAssertionSupplied reports whether a form post carries an assertion.
func formAssertionSupplied(r *http.Request) bool {
	return strings.TrimSpace(r.PostFormValue("webauthn_challenge_id")) != "" || strings.TrimSpace(r.PostFormValue("webauthn_assertion")) != ""
}

// questionIsHigh reports whether a needs_me question always needs an
// assertion: CRITICAL, or a stop line by its marker, the text screen, or
// its card. A routine question rides the unlocked session.
func questionIsHigh(b Task, q NeedsMeQuestion) bool {
	if q.isCritical() || extractNoteCritical(b.Notes) || q.stopReason() != "" {
		return true
	}
	if card, ok := loadQuestionCard(b.ID); ok && card.stopReason() != "" {
		return true
	}
	return false
}

// promptChoiceIsHigh reports whether answering prompt p with choice
// crosses a stop line: a standing approval ("don't ask again"), one under
// a countdown, or one releasing a destructive command.
func promptChoiceIsHigh(p ApprovalPrompt, choice string) bool {
	if p.Countdown != "" {
		return true
	}
	n, err := strconv.Atoi(choice)
	if err != nil {
		return true
	}
	for _, o := range p.Options {
		if o.Number == n {
			return promptStopReason(p, o) != ""
		}
	}
	return true
}

// tapDecisionIsHigh reads the live decision behind tap claims c and reports
// whether it always needs an assertion. Anything it cannot read is high.
func (s *tapServer) tapDecisionIsHigh(c tapClaims, choice string) bool {
	switch c.Kind {
	case tapKindQuestion:
		b, q, err := taskQuestion(s.env, c.Task)
		if err != nil || q.Hash != c.Hash {
			return true
		}
		return questionIsHigh(b, q)
	case tapKindPrompt:
		p, _, _, err := promptFor(s.env, c.Task, c.Hash)
		if err != nil || p.Hash != c.Hash {
			return true
		}
		return promptChoiceIsHigh(p, firstNonEmpty(choice, c.Choice))
	}
	return true
}

// planIsHigh reports whether approving plan p always needs an assertion.
func (s *tapServer) planIsHigh(p Plan) bool {
	show := s.env.show
	if show == nil {
		return true
	}
	if _, err := show(p.Task); err != nil {
		return true
	}
	return s.fullCfg.planStop(p) != ""
}

// deskActionIsHigh: the /desk/actions verbs that always need an assertion.
func deskActionIsHigh(verb string) bool {
	switch verb {
	case JobVerbMerge:
		return true
	}
	return false
}

// writeNoAssertionNeeded answers an assertion-options request for a call
// the unlocked session covers: no challenge, and the page posts without one.
func writeNoAssertionNeeded(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{"needs_passkey": false})
}
