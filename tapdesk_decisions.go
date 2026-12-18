package main

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Answer links minted on confirm.
//
// The desk page asks for its snapshot without signed answer links
// (/desk.json?links=0). Every rebuild minted a fresh link per option, with a
// fresh expiry, so a snapshot carrying them changed on every rebuild while
// any prompt or question was open, and so did its ETag. Instead, when the
// operator confirms an answer, the page asks for the one link it needs:
//
//	POST /desk/decisions/<id>/link  {"choice": "<number>" | "text"}
//
// The server re-reads the live decision behind <id> and mints the signed link
// for exactly that answer, which the page then reads and posts through the
// unchanged /tap/ route and passkey binding. Plans and proposals are answered
// on routes that are not signed (/desk/plan/<digest>, /desk/distill/<id>/...),
// and the snapshot keeps those paths.
//
// /inbox.json, /tap-links/<bead>, notifications and inbox event files keep
// their links as before.

// deskDecisionLinkMaxBytes bounds the link request body.
const deskDecisionLinkMaxBytes = 1 << 10

var deskDecisionIDPattern = regexp.MustCompile(`^dec-[0-9a-f]{12}$`)

type deskDecisionLinkRequest struct {
	Choice string `json:"choice"`
}

type deskDecisionLinkResponse struct {
	ID     string `json:"id"`
	Choice string `json:"choice"`
	Path   string `json:"path"`
}

// isSignedAnswerPath reports whether path is a signed one-time answer link.
func isSignedAnswerPath(path string) bool {
	return strings.HasPrefix(path, "/tap/")
}

// stripSignedAnswerLinks removes the signed answer links, and the expiries
// that come with them, from a viewer's copy of the snapshot. It never
// writes through to the shared base: every slice it changes is cloned.
// What it leaves says what can be answered: a choice that had a link is
// Linkable, an action that took free text has FreeText.
func stripSignedAnswerLinks(snap *inboxSnapshot) {
	if len(snap.Prompts) > 0 {
		prompts := slices.Clone(snap.Prompts)
		for i := range prompts {
			opts := slices.Clone(prompts[i].Options)
			for j := range opts {
				opts[j].Path, opts[j].URL = "", ""
			}
			prompts[i].Options = opts
			prompts[i].Expires = time.Time{}
		}
		snap.Prompts = prompts
	}
	snap.ParkedQuestions = stripQuestionLinks(snap.ParkedQuestions)
	snap.Questions = stripQuestionLinks(snap.Questions)
	if snap.Catchup != nil {
		c := *snap.Catchup
		c.Actions = slices.Clone(c.Actions)
		for i := range c.Actions {
			a := &c.Actions[i]
			if isSignedAnswerPath(a.Path) {
				a.Path = ""
			}
			if a.FreeTextPath != "" {
				a.FreeText = true
				a.FreeTextPath = ""
			}
			a.Expires = time.Time{}
			choices := slices.Clone(a.Choices)
			for j := range choices {
				if choices[j].Path != "" {
					choices[j].Linkable = true
				}
				if isSignedAnswerPath(choices[j].Path) {
					choices[j].Path = ""
				}
			}
			a.Choices = choices
		}
		snap.Catchup = &c
	}
}

// handleDeskDecisionLink is POST /desk/decisions/<id>/link.
func (s *tapServer) handleDeskDecisionLink(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/desk/decisions/")
	id, tail, _ := strings.Cut(rest, "/")
	if tail == "deadline" && deskDecisionIDPattern.MatchString(id) {
		s.handleDeskDecisionDeadline(w, r, ident, id)
		return
	}
	if tail != "link" || !deskDecisionIDPattern.MatchString(id) {
		s.refuseJSON(w, http.StatusNotFound, "", "unknown desk decision route")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "a decision link requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	var req deskDecisionLinkRequest
	if err := decodeStrictJSONBody(w, r, deskDecisionLinkMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid decision link payload")
		return
	}
	choice := strings.TrimSpace(req.Choice)
	if choice == "" || len(choice) > 16 {
		s.refuseJSON(w, http.StatusBadRequest, "", "choice is required")
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, "", reason)
		return
	}
	path, status, err := s.mintDecisionLink(r, id, choice)
	if err != nil {
		s.refuseJSON(w, status, "", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeWebAuthnJSON(w, http.StatusOK, deskDecisionLinkResponse{ID: id, Choice: choice, Path: path})
}

// mintDecisionLink finds decision id among those the desk shows, re-reads it
// live, and returns the path that answers it with choice.
func (s *tapServer) mintDecisionLink(r *http.Request, id, choice string) (string, int, error) {
	now := s.now()
	base, err := s.getOrBuildInboxBase(r.Context(), now)
	if err != nil {
		return "", http.StatusServiceUnavailable, errors.New("could not read the open decisions")
	}
	var action CatchupAction
	found := false
	if base.snap.Catchup != nil {
		for _, a := range base.snap.Catchup.Actions {
			if a.ID == id {
				action, found = a, true
				break
			}
		}
	}
	if !found {
		return "", http.StatusNotFound, errors.New("this decision is not open: it was answered, withdrawn or changed")
	}
	// The live re-read below, not the ledger, says whether it is still
	// open: a question asked again in the same words has the same ID as the
	// answered one before it.
	lineage := decisionLineage()
	switch action.Kind {
	case decisionKindPrompt:
		n, err := strconv.Atoi(choice)
		if err != nil || n <= 0 {
			return "", http.StatusBadRequest, errors.New("an approval prompt takes one of its numbered options")
		}
		p, _, _, err := promptFor(s.env, action.Task, action.Hash)
		if err != nil || p.Hash == "" {
			return "", http.StatusConflict, errors.New("the prompt is no longer showing")
		}
		if decisionID(lineage, decisionKindPrompt, action.Task, p.Hash) != id {
			return "", http.StatusConflict, errors.New("the prompt changed since it was shown")
		}
		if !slices.ContainsFunc(p.Options, func(o PromptOption) bool { return o.Number == n }) {
			return "", http.StatusBadRequest, errors.New("that is not one of the prompt's options")
		}
		tok, _, err := mintTapTokenKind(s.secret, tapKindPrompt, action.Task, p.Hash, choice, now)
		if err != nil {
			return "", http.StatusServiceUnavailable, errors.New("answer links are not available")
		}
		return "/tap/" + tok, 0, nil

	case decisionKindDecide, decisionKindCritical, decisionKindQuestion:
		b, err := s.env.show(action.Task)
		if err != nil {
			return "", http.StatusConflict, errors.New("could not re-read the task")
		}
		if b.Status != StatusNeedsMe {
			return "", http.StatusConflict, errors.New("the question is gone: the task is " + b.Status)
		}
		q, hasOptions := parseNeedsMeQuestion(b.Notes)
		if !hasOptions {
			fq, ok := parseFreeTextNeedsMeQuestion(b.Notes)
			if !ok {
				return "", http.StatusConflict, errors.New("this question cannot be answered from the desk")
			}
			q = fq
		}
		if decisionID(lineage, action.Kind, action.Task, q.Hash) != id {
			return "", http.StatusConflict, errors.New("the question changed since it was shown")
		}
		if choice != tapChoiceFreeText {
			n, err := strconv.Atoi(choice)
			if err != nil || !hasOptions || !slices.ContainsFunc(q.Options, func(o PromptOption) bool { return o.Number == n }) {
				return "", http.StatusBadRequest, errors.New("that is not one of the question's options")
			}
		}
		tok, _, err := mintTapTokenKind(s.secret, tapKindQuestion, action.Task, q.Hash, choice, now)
		if err != nil {
			return "", http.StatusServiceUnavailable, errors.New("answer links are not available")
		}
		return "/tap/" + tok, 0, nil

	case decisionKindPlan:
		if choice != "approve" || action.Path == "" {
			return "", http.StatusBadRequest, errors.New("a plan takes approve")
		}
		return action.Path, 0, nil

	case decisionKindProposal:
		for _, c := range action.Choices {
			if c.Number == choice && c.Path != "" {
				return c.Path, 0, nil
			}
		}
		return "", http.StatusBadRequest, errors.New("a proposal takes approve or dismiss")
	}
	return "", http.StatusBadRequest, errors.New("this decision is not answered with a link")
}

// stripQuestionLinks is questions, cloned, without signed links or expiries.
func stripQuestionLinks(in []inboxQuestion) []inboxQuestion {
	if len(in) == 0 {
		return in
	}
	questions := slices.Clone(in)
	for i := range questions {
		q := &questions[i]
		opts := slices.Clone(q.Options)
		for j := range opts {
			opts[j].Path, opts[j].URL = "", ""
		}
		q.Options = opts
		if q.FreeText != nil {
			ft := *q.FreeText
			ft.Path, ft.URL = "", ""
			q.FreeText = &ft
		}
		q.Expires = nil
	}
	return questions
}

type deskDecisionDeadlineRequest struct {
	Action string `json:"action"`
}

// handleDeskDecisionDeadline is POST /desk/decisions/<id>/deadline
// {"action": "cancel"}: the operator cancels one decision's deadline, so it
// waits as it would with deadlines off. Canceling only ever makes a
// decision wait longer, so it needs no passkey assertion.
func (s *tapServer) handleDeskDecisionDeadline(w http.ResponseWriter, r *http.Request, ident tapIdentity, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "a deadline is canceled with POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") || !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	var req deskDecisionDeadlineRequest
	if err := decodeStrictJSONBody(w, r, deskDecisionLinkMaxBytes, &req); err != nil || req.Action != "cancel" {
		s.refuseJSON(w, http.StatusBadRequest, "", `the only deadline action is {"action":"cancel"}`)
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, "", reason)
		return
	}
	rt, ok, err := openRuntimePG(r.Context())
	if err != nil || !ok || rt.remote {
		s.refuseJSON(w, http.StatusServiceUnavailable, "", "decision deadlines need the PostgreSQL store")
		return
	}
	via := "desk " + formatTapVia(ident, nil)
	changed, err := cancelDecisionDeadline(r.Context(), rt, id, s.fullCfg.operatorName()+" via "+via, s.now())
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not cancel the deadline")
		return
	}
	if !changed {
		s.refuseJSON(w, http.StatusNotFound, "", "no open decision with a deadline to cancel")
		return
	}
	s.invalidateInboxCache()
	s.logf("tap: decision %s deadline canceled by %s via %s", id, s.fullCfg.operatorName(), via)
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "deadline": "canceled"})
}
