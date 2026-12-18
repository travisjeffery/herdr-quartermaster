package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	backlogFormMedia   = "application/vnd.quartermaster.backlog-form+json"
	backlogResultMedia = "application/vnd.quartermaster.backlog-result+json"
)

type backlogDecisionOption struct {
	Number      string `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// backlogDecisionForm is the live, re-read decision shown by the in-page
// /desk side panel. It deliberately carries no model-written HTML: the
// client mounts every field as text and posts back to the same signed or
// token-bearing path that the standalone confirmation page would use.
type backlogDecisionForm struct {
	Kind         string                  `json:"kind"`
	Task         string                  `json:"task"`
	Target       string                  `json:"target,omitempty"`
	Revision     string                  `json:"revision"`
	Action       string                  `json:"action,omitempty"`
	Title        string                  `json:"title"`
	Text         string                  `json:"text"`
	Summary      string                  `json:"summary,omitempty"`
	Choice       string                  `json:"choice"`
	ChoiceLocked bool                    `json:"choice_locked"`
	Options      []backlogDecisionOption `json:"options"`
	MaxChars     int                     `json:"max_chars"`
	FreeText     bool                    `json:"free_text"`
	Reason       bool                    `json:"reason"`
	Token        string                  `json:"token,omitempty"`
	Passkey      bool                    `json:"passkey"`
	PasskeyCard  bool                    `json:"passkey_card"`
	Expires      *time.Time              `json:"expires,omitempty"`
}

func writeBacklogResult(w http.ResponseWriter, outcome, message string) {
	w.Header().Set("X-Quartermaster-Tap-Outcome", outcome)
	writeGoalJSON(w, backlogResultMedia, map[string]string{"outcome": outcome, "message": message})
}

func (s *tapServer) backlogLegacyDisabled(kind string, ident tapIdentity) (int, string, bool) {
	if !s.fullCfg.isAuthoritativeV2() && !s.env.cfg.isAuthoritativeV2() && s.v1Authority == nil {
		return 0, "", false
	}
	tapCfg, _, _ := s.liveTapGate()
	if !tapCfg.isExclusiveNonAgentDevice(ident.Device) {
		return http.StatusForbidden, "This decision is read-only in the panel because its answer must go through the separate approval ingress.", true
	}
	if kind == "proposal" {
		return 0, "", false
	}
	return http.StatusServiceUnavailable, "This decision is read-only in the panel because its answer must go through the separate approval ingress.", true
}

func (s *tapServer) refuseBacklogLegacy(w http.ResponseWriter, kind string, ident tapIdentity) bool {
	status, msg, disabled := s.backlogLegacyDisabled(kind, ident)
	if !disabled {
		return false
	}
	s.refuseJSON(w, status, "", msg)
	return true
}

func backlogPromptForm(c tapClaims, p ApprovalPrompt, ident tapIdentity) backlogDecisionForm {
	form := backlogDecisionForm{
		Kind: tapKindPrompt, Task: c.Bead, Revision: c.Hash, Title: "Approval prompt", Text: p.String(),
		Choice: c.Choice, ChoiceLocked: true, Passkey: ident.SelfHost,
	}
	for _, o := range p.Options {
		form.Options = append(form.Options, backlogDecisionOption{Number: strconv.Itoa(o.Number), Label: o.Label})
	}
	return form
}

func backlogQuestionForm(c tapClaims, q NeedsMeQuestion, ident tapIdentity) backlogDecisionForm {
	card := q.requiresPasskey()
	text := q.String()
	if card {
		text = goalMarkedQuestionText(q)
	}
	form := backlogDecisionForm{
		Kind: tapKindQuestion, Task: c.Bead, Revision: c.Hash, Title: "Needs-you question", Text: text,
		Summary: q.Summary(), Choice: c.Choice, ChoiceLocked: c.Choice != tapChoiceFreeText,
		MaxChars: tapMaxFreeTextRunes, FreeText: true, Passkey: ident.SelfHost || card, PasskeyCard: card,
	}
	for _, o := range q.Options {
		form.Options = append(form.Options, backlogDecisionOption{Number: strconv.Itoa(o.Number), Label: o.Label})
	}
	return form
}

func backlogPlanForm(item inboxPlan, token string, ident tapIdentity) backlogDecisionForm {
	var text strings.Builder
	fmt.Fprintf(&text, "Plan %s for %s\nClass %d — level %s\nWhy: %s\n", item.Digest, item.Bead, item.Class, item.Level, item.Why)
	for i, step := range item.Steps {
		fmt.Fprintf(&text, "\n%d. %s", i+1, step.Op)
		if step.Target != "" {
			fmt.Fprintf(&text, " %s", step.Target)
		}
		if step.Text != "" {
			fmt.Fprintf(&text, ": %s", step.Text)
		}
		if step.IaC != nil && step.IaC.Summary != "" {
			fmt.Fprintf(&text, " (%s)", step.IaC.Summary)
		}
		if step.Why != "" {
			fmt.Fprintf(&text, " — %s", step.Why)
		}
	}
	return backlogDecisionForm{
		Kind: "plan", Task: item.Bead, Target: item.Digest, Revision: item.Digest,
		Title: firstNonEmpty(item.Title, "Approve plan "+item.ShortDigest), Text: text.String(),
		Summary: item.Why, Choice: "approve", ChoiceLocked: true,
		Options: []backlogDecisionOption{{Number: "approve", Label: "Approve plan " + item.ShortDigest + " as human"}},
		Token:   token, Passkey: ident.SelfHost,
	}
}

func backlogDistillForm(item inboxDistillProposal, bindingHash, action, token string, ident tapIdentity) backlogDecisionForm {
	var text strings.Builder
	fmt.Fprintf(&text, "%s\nSignal: %s\nOccurrences: %d", item.Summary, item.Signal, item.Occurrences)
	for _, evidence := range item.Evidence {
		fmt.Fprintf(&text, "\n- %s", evidence)
	}
	if item.ActionPreview != "" {
		fmt.Fprintf(&text, "\n\nWould apply: %s", item.ActionPreview)
	}
	if item.AllowCommand != "" {
		fmt.Fprintf(&text, "\nAllow command: %s", item.AllowCommand)
	}
	label := "Approve proposal"
	if action == "dismiss" {
		label = "Dismiss proposal"
	}
	return backlogDecisionForm{
		Kind: "proposal", Task: firstString(item.SourceBeads), Target: item.ID, Revision: bindingHash, Action: action,
		Title: "Distillation proposal", Text: text.String(), Summary: item.Summary,
		Choice: action, ChoiceLocked: true, MaxChars: distillMaxReasonRunes, Reason: action == "dismiss",
		Options: []backlogDecisionOption{{Number: action, Label: label}}, Token: token, Passkey: ident.SelfHost,
	}
}

// handleInboxCatchupClear persists the current web catch-up cursor. It
// changes presentation state only: needs-you items remain until answered.
func (s *tapServer) handleInboxCatchupClear(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "marking caught up is POST only")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	s.invalidateInboxCache()
	base, err := s.getOrBuildInboxBase(r.Context(), s.now())
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		s.refuseJSON(w, status, "", "could not build the current catch-up view")
		return
	}
	if base == nil || base.catchupNext.At.IsZero() {
		s.refuseJSON(w, http.StatusInternalServerError, "", "catch-up cursor is unavailable")
		return
	}
	if err := saveCatchupWebState(base.catchupNext); err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not save the catch-up cursor: "+err.Error())
		return
	}
	s.invalidateInboxCache()
	writeBacklogResult(w, "caught_up", "Changes and decided-without-you are caught up.")
}

func firstString(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// enrichCatchupBacklog turns the read-only catch-up actions into the web
// desk's actionable queue, and gives each one its identity as a decision. It
// copies only the signed paths already present in this authenticated
// snapshot; opening one still re-reads live state. Distill proposals join
// the queue only with proposalsAreDecisions ([distill] decisions): by
// default nothing waits on one, so it is not a call the operator has to
// make.
//
// It is the one producer of the set of open decisions: the page reads the
// actions it leaves, and the ticker reconciles the decision ledger from the
// same list (decisions.go). lineage is the installation lineage the IDs are
// derived from; with none, actions carry no ID.
//
// A task holds one prompt or question at a time, so those merge with the
// catch-up's own action for the task. A plan, a proposal and a delegation
// result are each their own item, whatever else the task has.
func enrichCatchupBacklog(snap *inboxSnapshot, lineage string, proposalsAreDecisions bool) {
	if snap == nil || snap.Catchup == nil {
		return
	}
	c := snap.Catchup
	byTask := make(map[string]int, len(c.Actions))
	for i := range c.Actions {
		if _, seen := byTask[c.Actions[i].Task]; !seen {
			byTask[c.Actions[i].Task] = i
		}
	}
	hasAction := func(task string) bool {
		return task != "" && slices.ContainsFunc(c.Actions, func(a CatchupAction) bool { return a.Task == task })
	}
	upsert := func(a CatchupAction) {
		if i, seen := byTask[a.Task]; seen {
			old := c.Actions[i]
			if a.Title == "" {
				a.Title = old.Title
			}
			if a.Question == "" {
				a.Question = old.Question
			}
			if a.Evidence == "" {
				a.Evidence = old.Evidence
			}
			if a.Answer == "" {
				a.Answer = old.Answer
			}
			if a.Hash == "" {
				a.Hash = old.Hash
			}
			c.Actions[i] = a
			return
		}
		byTask[a.Task] = len(c.Actions)
		c.Actions = append(c.Actions, a)
	}

	for _, p := range snap.Prompts {
		a := CatchupAction{Task: p.Bead, Title: p.Title, Kind: "prompt", Question: strings.Join(p.Lines, "\n"), Class: -1, Hash: p.Hash, Expires: p.Expires, UpdatedAt: p.UpdatedAt}
		if a.Question == "" {
			a.Question = p.Summary
		}
		for _, o := range p.Options {
			a.Options = append(a.Options, o.Label)
			a.Choices = append(a.Choices, CatchupChoice{Number: strconv.Itoa(o.Number), Label: o.Label, Path: o.Path})
		}
		upsert(a)
	}
	for _, q := range snap.Questions {
		if q.Parked {
			continue
		}
		kind := "decide"
		switch {
		case q.Critical:
			kind = "critical"
		case q.Kind == "run":
			kind = "run"
		case q.Kind == "free_text":
			kind = "question"
		}
		a := CatchupAction{Task: q.Bead, Title: q.Title, Kind: kind, Question: q.Question, Details: q.Details, Command: q.RunCommand, Class: -1, Hash: q.decisionHash, UpdatedAt: q.UpdatedAt}
		if q.Class != nil {
			a.Class = *q.Class
		}
		if q.Expires != nil {
			a.Expires = *q.Expires
		}
		if q.Recommendation != nil {
			a.Recommendation = q.Recommendation.Option
		}
		for _, o := range q.Options {
			a.Options = append(a.Options, o.Label)
			a.Choices = append(a.Choices, CatchupChoice{Number: strconv.Itoa(o.Number), Label: o.Label, Description: o.Description, Recommended: o.Recommended, Path: o.Path})
			if o.Recommended {
				a.Recommendation, a.RecommendationLabel = o.Number, o.Label
			}
		}
		if q.FreeText != nil {
			a.Path, a.FreeTextPath, a.FreeTextMax = q.FreeText.Path, q.FreeText.Path, q.FreeText.MaxChars
		}
		if q.Evidence != nil && q.Evidence.PlanDigest != "" {
			a.Evidence = "plan " + short(q.Evidence.PlanDigest)
			if q.Evidence.CostEstimate != "" {
				a.Evidence += " · " + q.Evidence.CostEstimate
			}
		}
		upsert(a)
	}
	for _, p := range snap.Plans {
		a := CatchupAction{
			Task: p.Bead, Title: firstNonEmpty(p.Title, "Approve plan "+p.ShortDigest), Kind: "plan",
			Question: "Approve checked plan " + p.ShortDigest + "?", Details: p.Why, Class: p.Class,
			Subject: p.Digest, Path: p.ApprovePath, UpdatedAt: p.UpdatedAt,
		}
		for _, step := range p.Steps {
			label := step.Op
			if step.Target != "" {
				label += " " + step.Target
			}
			a.Options = append(a.Options, label)
		}
		// A task can carry both a question and a plan, or two plans. Each
		// plan is its own queue item, named by its digest; the task is still
		// the task.
		if hasAction(a.Task) {
			a.Title = firstNonEmpty(p.Title, a.Title)
			a.Evidence = "task " + p.Bead
		}
		c.Actions = append(c.Actions, a)
	}
	for _, p := range snap.Proposals {
		if !proposalsAreDecisions {
			break
		}
		a := CatchupAction{
			Title: "Distillation proposal", Kind: "proposal", Question: p.Summary,
			Details: p.Signal, Class: p.Class, Subject: p.ID,
			Choices: []CatchupChoice{
				{Number: "approve", Label: "Approve", Path: p.ApprovePath},
				{Number: "dismiss", Label: "Dismiss", Path: p.DismissPath},
			},
		}
		if src := firstString(p.SourceBeads); src != "" {
			a.Evidence = "from " + src
		}
		c.Actions = append(c.Actions, a)
	}
	// Ready PRs and delegation results are calls the operator makes too.
	// They join the queue without displacing a task's decision: a task that
	// already has one keeps it, and the PR stays under its own scope.
	for _, r := range snap.ReadyToMerge {
		if hasAction(r.Bead) {
			continue
		}
		a := CatchupAction{
			Task: r.Bead, Title: firstNonEmpty(r.PRTitle, r.Title), Kind: "merge", Class: r.MergeClass,
			Question: fmt.Sprintf("PR #%d is ready to merge.", r.PRNumber), PRNumber: r.PRNumber, PRURL: r.PRURL,
			Subject: mergeDecisionSubject(r.PRURL, r.HeadSHA),
		}
		head := ""
		if r.ShortSHA != "" {
			head = "head " + r.ShortSHA
		}
		a.Evidence = strings.Join(nonEmpty(head, r.ChecksSummary, r.ReviewState), " · ")
		c.Actions = append(c.Actions, a)
	}
	for _, r := range snap.HandoffResults {
		c.Actions = append(c.Actions, CatchupAction{
			Task: r.Bead, Title: firstNonEmpty(r.Title, "Delegation "+r.ID), Kind: "result", Class: -1,
			Question: "Delegation " + r.State + ".", Details: strings.TrimSpace(strings.Join(nonEmpty(r.Summary, r.Error), "\n\n")), ResultID: r.ID,
			Subject: r.ID,
		})
	}
	for i := range c.Actions {
		a := &c.Actions[i]
		switch a.Kind {
		case decisionKindPrompt, decisionKindDecide, decisionKindCritical, decisionKindQuestion, decisionKindRun:
			// A prompt or question is the task's and its own hash. A wait
			// with neither (a RUN: command on its own, a note with no
			// question block) is identified by what it asks.
			a.Subject = a.Hash
			if a.Subject == "" && a.Kind == decisionKindPrompt {
				// A prompt whose screen could not be read has no hash: it
				// gets no ID rather than one that is not the prompt's.
				break
			}
			if a.Subject == "" {
				a.Subject = sha256Hex([]byte(a.Task + "\x00" + a.Kind + "\x00" + a.Command + "\x00" + a.Question))[:8]
			}
		}
		a.ID = decisionID(lineage, a.Kind, a.Task, a.Subject)
	}
	sortCatchupActions(c.Actions)
	c.Headline = catchupHeadline(*c)
}

func nonEmpty(values ...string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
