package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Catch-up is the operator's re-entry view, shared by the CLI, the board
// opening strip, and the web desk JSON: every call waiting on the operator
// in a form decidable from the line alone, what was decided without them,
// what changed since their last check, and what is still running with the
// owner of its next step named. It is a projection over Digest, so its
// sections and change lines come from the one derived task state every
// other view uses.

type CatchupChoice struct {
	Number      string `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	Path        string `json:"path,omitempty"`
	// Linkable is set, in a snapshot without signed links, on a choice that
	// had one: the page mints it on confirm (POST /desk/decisions/<id>/link).
	Linkable bool `json:"linkable,omitempty"`
}

type CatchupAction struct {
	// ID is the decision's stable ID (decisions.go): the same wherever it
	// is computed, and the key of its row in the decision ledger. Empty in
	// the CLI catch-up, which has no installation lineage in hand.
	ID string `json:"id,omitempty"`
	// Task is the task the decision is about, or empty when it is about
	// none (a distill proposal). It is never anything but a task ID.
	Task  string `json:"task"`
	Title string `json:"title"`
	Kind  string `json:"kind"` // prompt, plan, critical, decide, proposal, run, question; web only: merge, result
	// Subject is what the decision is about beyond its task: the prompt or
	// question hash, the plan digest, the proposal ID, the delegation ID,
	// or the pull request URL and head.
	Subject             string          `json:"subject,omitempty"`
	Question            string          `json:"question,omitempty"`
	Options             []string        `json:"options,omitempty"`
	Choices             []CatchupChoice `json:"choices,omitempty"`
	Recommendation      int             `json:"recommendation,omitempty"`
	RecommendationLabel string          `json:"recommendation_label,omitempty"`
	Class               int             `json:"class"` // -1 when the task carries no CLASS line
	Command             string          `json:"command,omitempty"`
	// Hash is the prompt or question hash, and nothing else.
	Hash         string `json:"hash,omitempty"`
	Evidence     string `json:"evidence,omitempty"`
	Details      string `json:"details,omitempty"`
	Answer       string `json:"answer,omitempty"`
	Path         string `json:"path,omitempty"`
	FreeTextPath string `json:"free_text_path,omitempty"`
	FreeTextMax  int    `json:"free_text_max,omitempty"`
	// Deadline is the decision's pending deadline ([decisions]
	// deadline_hours), when it has one.
	Deadline *CatchupDeadline `json:"deadline,omitempty"`
	// HeldUntil is when a routine question held for a decision batch
	// ([decisions] batch_at) goes out in one (decision_batch.go).
	HeldUntil *time.Time `json:"held_until,omitempty"`
	// FreeText is set, in a snapshot without signed links, when the action
	// takes a written answer (it had a FreeTextPath).
	FreeText  bool      `json:"free_text,omitempty"`
	Expires   time.Time `json:"expires,omitzero"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	// Web desk only: a ready-to-merge PR (merge) or an unacknowledged
	// delegation result (result), so the queue is the one list of things
	// waiting on the operator.
	PRNumber int    `json:"pr_number,omitempty"`
	PRURL    string `json:"pr_url,omitempty"`
	ResultID string `json:"result_id,omitempty"`
}

// CatchupEvent is one thing that was decided or that changed, as data: what
// the Decided and Changes lines say in prose.
type CatchupEvent struct {
	// ID is the decision's ID when the event is a recorded answer.
	ID   string `json:"id,omitempty"`
	Task string `json:"task,omitempty"`
	// Kind is "auto" for a step taken without the operator ("attested_close"
	// for a close on the coordinator's attestation), a decision kind
	// for a recorded answer, or the change: needs_you, blocked, merged,
	// checks_green, approved, closed, steps.
	Kind string `json:"kind"`
	// Class is the autonomy class, -1 when the event carries none.
	Class  int       `json:"class"`
	Answer string    `json:"answer,omitempty"`
	By     string    `json:"by,omitempty"`
	Via    string    `json:"via,omitempty"`
	At     time.Time `json:"at,omitzero"`
	// Text is what to show: the step, the answer or the change, without
	// the task ID or class that lead the prose line.
	Text string `json:"text"`
}

type CatchupLine struct {
	Task   string `json:"task"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Next   string `json:"next"` // you, worker, reviewer, checks, external, nobody
	Detail string `json:"detail,omitempty"`
}

type CatchupRunningGroup struct {
	Next  string        `json:"next"`
	Count int           `json:"count"`
	Tasks []CatchupLine `json:"tasks"`
}

type Catchup struct {
	At       time.Time       `json:"at"`
	Since    time.Time       `json:"since,omitzero"`
	Headline string          `json:"headline"`
	Actions  []CatchupAction `json:"actions"`
	Decided  []string        `json:"decided"`
	Changes  []string        `json:"changes"`
	// DecidedItems and ChangedItems are Decided and Changes as data, for a
	// reader that would otherwise parse the prose. DecidedItems also carries
	// the answers the decision ledger recorded since the last check.
	DecidedItems  []CatchupEvent        `json:"decided_items"`
	ChangedItems  []CatchupEvent        `json:"changed_items"`
	Running       []CatchupLine         `json:"running"`
	RunningGroups []CatchupRunningGroup `json:"running_groups,omitempty"`
	ParkedCount   int                   `json:"parked_count"`
	Parked        []string              `json:"parked,omitempty"`
	ClearPath     string                `json:"clear_path,omitempty"`
	Warnings      []string              `json:"warnings,omitempty"`
}

var catchupKindRank = map[string]int{"prompt": 0, "plan": 1, "critical": 2, "decide": 3, "proposal": 4, "run": 5, "question": 6, "merge": 7, "result": 8}

func buildCatchup(d Digest, since time.Time) Catchup {
	c := Catchup{At: d.At, Since: since, Warnings: d.Warnings}
	for _, it := range d.Sections[SecNeedsYou] {
		if it.Parked {
			c.ParkedCount++
			c.Parked = append(c.Parked, it.Bead.ID)
			continue
		}
		c.Actions = append(c.Actions, catchupActionFor(it))
	}
	sortCatchupActions(c.Actions)
	if !since.IsZero() {
		c.Decided = catchupDecidedLines(d.Auto)
		c.DecidedItems = catchupDecidedItems(d.Auto)
		c.ChangedItems = catchupChangedItems(d.ChangeItems, d.Auto)
		// Digest folds the same steps into Changes as grouped autoLines; drop
		// those grouped lines here because Decided above lists each step itself.
		grouped := autoLines(d.Auto)
		decided := make(map[string]bool, len(grouped))
		for _, line := range grouped {
			decided[line] = true
		}
		for _, line := range d.Changes {
			if line != "" && !decided[line] {
				c.Changes = append(c.Changes, line)
			}
		}
	}
	// A zero since is a first run (or the web view, which has no cursor):
	// there is no last check to diff against, so Changes/Decided would be
	// the whole history. Establish the baseline instead of dumping it.
	for _, sec := range []Section{SecInProgress, SecWaiting, SecBlocked, SecRollingOut, SecMerged} {
		for _, it := range d.Sections[sec] {
			c.Running = append(c.Running, catchupLineFor(it))
		}
	}
	if c.Actions == nil {
		c.Actions = []CatchupAction{}
	}
	if c.Decided == nil {
		c.Decided = []string{}
	}
	if c.Changes == nil {
		c.Changes = []string{}
	}
	if c.Running == nil {
		c.Running = []CatchupLine{}
	}
	c.RunningGroups = catchupRunningGroups(c.Running)
	c.Headline = catchupHeadline(c)
	return c
}

func sortCatchupActions(actions []CatchupAction) {
	rank := func(kind string) int {
		if r, ok := catchupKindRank[kind]; ok {
			return r
		}
		return len(catchupKindRank)
	}
	slices.SortStableFunc(actions, func(a, b CatchupAction) int {
		if r := rank(a.Kind) - rank(b.Kind); r != 0 {
			return r
		}
		if a.Class != b.Class {
			return b.Class - a.Class
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			if a.UpdatedAt.Before(b.UpdatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Task, b.Task)
	})
}

func catchupRunningGroups(lines []CatchupLine) []CatchupRunningGroup {
	order := map[string]int{"you": 0, "checks": 1, "reviewer": 2, "worker": 3, "external": 4, "nobody": 5}
	byNext := map[string]*CatchupRunningGroup{}
	for _, line := range lines {
		next := line.Next
		if next == "" {
			next = "nobody"
		}
		g := byNext[next]
		if g == nil {
			g = &CatchupRunningGroup{Next: next}
			byNext[next] = g
		}
		g.Count++
		if len(g.Tasks) < 3 {
			g.Tasks = append(g.Tasks, line)
		}
	}
	out := make([]CatchupRunningGroup, 0, len(byNext))
	for _, g := range byNext {
		out = append(out, *g)
	}
	slices.SortStableFunc(out, func(a, b CatchupRunningGroup) int {
		ra, rb := order[a.Next], order[b.Next]
		if _, ok := order[a.Next]; !ok {
			ra = len(order)
		}
		if _, ok := order[b.Next]; !ok {
			rb = len(order)
		}
		if ra != rb {
			return ra - rb
		}
		return strings.Compare(a.Next, b.Next)
	})
	return out
}

// catchupFromThreads adapts live threads (the web desk snapshot's input)
// into the same Digest shape buildCatchup consumes, so the web desk, the
// board, and the CLI project the one derived task state the same way.
func catchupFromThreads(cfg Config, threads []Thread, snoozes SnoozeState, now time.Time) Catchup {
	c, _ := catchupFromThreadsAt(cfg, threads, nil, snoozes, digestState{}, now)
	return c
}

// catchupFromThreadsAt is catchupFromThreads against the web desk's own
// last-caught-up cursor. It returns the next cursor without saving it; only
// the explicit mark-caught-up endpoint persists that state.
func catchupFromThreadsAt(cfg Config, threads []Thread, closed []Bead, snoozes SnoozeState, prev digestState, now time.Time) (Catchup, digestState) {
	d := Digest{At: now, Sections: map[Section][]DigestItem{}, Total: len(threads)}
	next := digestState{At: now, Beads: map[string]Section{}, PRs: map[string]DigestPR{}, Auto: map[string]int{}}
	byID := map[string]Bead{}
	prOwner := map[string]string{}
	var open []Bead
	for _, th := range threads {
		byID[th.Bead.ID] = th.Bead
		if th.Bead.Status == StatusClosed {
			continue
		}
		open = append(open, th.Bead)
		state := th.derived()
		sec := sectionFor(state)
		next.Beads[th.Bead.ID] = sec
		if n := len(autoNotes(th.Bead.Notes)); n > 0 {
			next.Auto[th.Bead.ID] = n
		}
		it := DigestItem{State: state, Bead: th.Bead, Section: sec, Blockers: th.Blockers, Agent: state.Agent, Stale: state.stale(now)}
		if th.PR != nil {
			pr := digestObservationWith(*th.PR, cfg.IgnoreChecks)
			it.PR = &pr
			if pr.State == "OPEN" {
				it.OpenPRs = 1
			}
			if pr.URL != "" {
				next.PRs[pr.URL] = pr
				if _, taken := prOwner[pr.URL]; !taken {
					prOwner[pr.URL] = th.Bead.ID
				}
			}
		}
		if sec == SecNeedsYou {
			if parked, kind, until := classifyNeedsYou(cfg, th, snoozes, now); parked {
				it.Parked = true
				it.parkedKind = kind
				it.SnoozedUntil = until
			}
		}
		d.Sections[sec] = append(d.Sections[sec], it)
	}
	var closedSince []Bead
	for _, b := range closed {
		byID[b.ID] = b
		if !prev.At.IsZero() && !b.ClosedAt.Before(prev.At) {
			closedSince = append(closedSince, b)
			if n := len(autoNotes(b.Notes)); n > 0 {
				next.Auto[b.ID] = n
			}
		}
	}
	if !prev.At.IsZero() {
		d.ChangeItems = digestChangeItems(prev, next, byID, prOwner, slices.Clone(closedSince))
		d.Changes = digestChangeLines(d.ChangeItems)
		d.Auto = autoChanges(prev, append(slices.Clone(open), closedSince...))
		d.Changes = append(d.Changes, autoLines(d.Auto)...)
	}
	c := buildCatchup(d, prev.At)
	c.ClearPath = "/desk/catchup/clear"
	return c, next
}

func catchupWebStatePath() string { return filepath.Join(stateDir(), "catchup-web-state.json") }

func loadCatchupWebState() (digestState, error) {
	var s digestState
	b, err := os.ReadFile(catchupWebStatePath())
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return digestState{}, err
	}
	return s, nil
}

func saveCatchupWebState(s digestState) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(catchupWebStatePath(), b)
}

func catchupHeadline(c Catchup) string {
	var parts []string
	if len(c.Actions) > 0 {
		parts = append(parts, fmt.Sprintf("%d need you", len(c.Actions)))
	}
	if len(c.Changes) > 0 {
		parts = append(parts, fmt.Sprintf("%d changed", len(c.Changes)))
	}
	if len(c.Decided) > 0 {
		parts = append(parts, fmt.Sprintf("%d decided without you", len(c.Decided)))
	}
	if len(c.Running) > 0 {
		parts = append(parts, fmt.Sprintf("%d running", len(c.Running)))
	}
	if c.ParkedCount > 0 {
		parts = append(parts, fmt.Sprintf("%d parked", c.ParkedCount))
	}
	if len(parts) == 0 {
		return "Nothing needs you. Nothing is running."
	}
	return strings.Join(parts, " · ")
}

// catchupDecidedItems is catchupDecidedLines as data, in the same order.
func catchupDecidedItems(steps []autoStep) []CatchupEvent {
	sorted := slices.Clone(steps)
	slices.SortStableFunc(sorted, func(a, b autoStep) int { return autoClass(b.Note) - autoClass(a.Note) })
	out := make([]CatchupEvent, 0, len(sorted))
	for _, s := range sorted {
		kind := "auto"
		if isAttestedCloseNote(s.Note) {
			kind = catchupKindAttestedClose
		}
		out = append(out, CatchupEvent{
			Task: s.Bead, Kind: kind, Class: autoClass(s.Note), By: autoActor(s.Note),
			Text: oneLine(strings.TrimSpace(strings.TrimPrefix(autoTag.ReplaceAllString(s.Note, ""), "AUTO:"))),
		})
	}
	return out
}

// catchupChangedItems is the catch-up's Changes as data: the state changes
// since the last check. The automatic steps are in DecidedItems, one each,
// so the digest's grouped lines for them are left out here as they are from
// Changes.
func catchupChangedItems(changes []digestChange, _ []autoStep) []CatchupEvent {
	out := make([]CatchupEvent, 0, len(changes))
	for _, ch := range changes {
		out = append(out, CatchupEvent{Task: ch.Task, Kind: ch.Kind, Class: -1, Text: ch.Text})
	}
	return out
}

// catchupDecidedLines lists each AUTO step with its class, highest first.
// Unlike digest's autoLines it never folds low-class steps into a count, so
// the operator can course-correct a specific assumed call after the fact.
func catchupDecidedLines(steps []autoStep) []string {
	sorted := slices.Clone(steps)
	slices.SortStableFunc(sorted, func(a, b autoStep) int { return autoClass(b.Note) - autoClass(a.Note) })
	var out []string
	for _, s := range sorted {
		if line, ok := attestedCloseLine(s); ok {
			out = append(out, line)
			continue
		}
		label := "C?"
		if c := autoClass(s.Note); c >= 0 {
			label = fmt.Sprintf("C%d", c)
		}
		out = append(out, fmt.Sprintf("%s %s: %s", s.Bead, label, oneLine(autoTag.ReplaceAllString(s.Note, "AUTO: "))))
	}
	return out
}

func catchupActionFor(it DigestItem) CatchupAction {
	a := CatchupAction{Task: it.Bead.ID, Title: it.Bead.Title, Class: -1, UpdatedAt: it.Bead.UpdatedAt}
	if it.PR != nil {
		// The PR number and state are evidence enough; the raw URL is not
		// echoed into text or HTML surfaces.
		a.Evidence = prLine(it.PR, it.OpenPRs)
	}
	notes := it.Bead.Notes
	switch {
	case it.State.Waiting == WaitPrompt:
		a.Kind = "prompt"
		a.Question = "worker stopped at an approval prompt"
		a.Answer = "quartermaster prompt " + it.Bead.ID + ", then answer in the board queue (Q)"
		return a
	case it.State.Waiting == WaitCommand && it.State.Command != "":
		a.Kind = "run"
		a.Command = it.State.Command
		a.Answer = "run it, then the worker notes the result and resumes"
		if q, ok := parseNeedsMeQuestion(notes); ok {
			a.applyQuestion(q)
		}
		return a
	}
	if q, ok := parseNeedsMeQuestion(boardQuestionNotes(notes)); ok {
		a.Kind = "decide"
		if q.isCritical() {
			a.Kind = "critical"
		}
		a.applyQuestion(q)
		return a
	}
	if q, ok := parseFreeTextNeedsMeQuestion(notes); ok {
		a.Kind = "question"
		if q.isCritical() {
			a.Kind = "critical"
		}
		a.applyQuestion(q)
		return a
	}
	a.Kind = "question"
	a.Question = needsMeSummaryNote(notes, 240)
	if strings.TrimSpace(a.Question) == "" {
		// Plan and workflow approvals can park a task with no QUESTION
		// note; say so plainly instead of rendering a blank ask.
		if d := strings.TrimSpace(itemDetail(it)); d != "" {
			a.Question = d
		} else {
			a.Question = "waiting on your decision — open the task for its notes"
		}
	}
	a.Answer = "quartermaster board --queue"
	return a
}

func (a *CatchupAction) applyQuestion(q NeedsMeQuestion) {
	a.Question = q.Summary()
	a.Class, a.Hash = q.ClassN, q.Hash
	for _, o := range q.Options {
		a.Options = append(a.Options, o.Label)
	}
	if rec := q.recommendation(); rec != nil {
		a.Recommendation = *rec
		if *rec >= 1 && *rec <= len(q.Options) {
			a.RecommendationLabel = q.Options[*rec-1].Label
		}
	}
	if a.Answer == "" && len(q.Options) > 0 {
		if q.Hash != "" {
			a.Answer = fmt.Sprintf("quartermaster answer %s <n> --question --expect %s", a.Task, q.Hash)
		} else {
			a.Answer = fmt.Sprintf("quartermaster board --queue, choose an option for %s", a.Task)
		}
	}
}

func catchupLineFor(it DigestItem) CatchupLine {
	l := CatchupLine{Task: it.Bead.ID, Title: it.Bead.Title, Detail: itemDetail(it)}
	st := it.State
	switch {
	case st.Kind == ThreadWorking:
		l.State, l.Next = "working", "worker"
	case st.Kind == ThreadDelivering && st.Gate == GateFailing:
		l.State, l.Next = "checks failing", "worker"
	case st.Kind == ThreadDelivering && st.Gate == GateReady:
		l.State, l.Next = "ready to merge", "you"
	case st.Kind == ThreadDelivering:
		l.State, l.Next = "in review", "reviewer"
	case st.Kind == ThreadBlocked:
		l.State, l.Next = "blocked", "external"
		if len(it.Blockers) > 0 {
			l.Next = it.Blockers[0]
		}
	case st.Kind == ThreadMerged && st.RollingOut:
		l.State, l.Next = "rolling out", "worker"
	case st.Kind == ThreadMerged:
		l.State, l.Next = "merged", "worker"
	case st.Kind == ThreadIdle:
		l.State, l.Next = "idle", "worker"
	default:
		l.State, l.Next = "no agent", "nobody"
	}
	return l
}

func renderCatchup(c Catchup) string {
	var s strings.Builder
	fmt.Fprintf(&s, "# Catch-up\n\n%s\n", c.Headline)
	if len(c.Actions) == 0 {
		s.WriteString("\nNothing needs you right now.\n")
	} else {
		fmt.Fprintf(&s, "\n## Needs you (%d)\n\n", len(c.Actions))
		for _, a := range c.Actions {
			fmt.Fprintf(&s, "- **%s** %s\n", a.Task, shortTitle(a.Title, 90))
			if a.Question != "" {
				fmt.Fprintf(&s, "  ask: %s\n", a.Question)
			}
			if len(a.Options) > 0 {
				var opts []string
				for i, o := range a.Options {
					opts = append(opts, fmt.Sprintf("%d %s", i+1, o))
				}
				fmt.Fprintf(&s, "  options: %s\n", strings.Join(opts, " · "))
			}
			if a.Recommendation > 0 {
				fmt.Fprintf(&s, "  pick: %d — %s\n", a.Recommendation, a.RecommendationLabel)
			}
			if a.Command != "" {
				fmt.Fprintf(&s, "  run: %s\n", a.Command)
			}
			if a.Class >= 0 {
				fmt.Fprintf(&s, "  class: %d\n", a.Class)
			}
			if a.HeldUntil != nil {
				fmt.Fprintf(&s, "  %s (decision batch)\n", heldUntilLabel(*a.HeldUntil, c.At))
			}
			if a.Evidence != "" {
				fmt.Fprintf(&s, "  evidence: %s\n", a.Evidence)
			}
			if a.Answer != "" {
				fmt.Fprintf(&s, "  answer: %s\n", a.Answer)
			}
		}
	}
	if len(c.Decided) > 0 {
		fmt.Fprintf(&s, "\n## Decided without you (%d)\n\n", len(c.Decided))
		for _, line := range c.Decided {
			fmt.Fprintf(&s, "- %s\n", line)
		}
	}
	if len(c.Changes) > 0 {
		label := "last check"
		if !c.Since.IsZero() {
			label = c.Since.Format("2006-01-02 15:04")
		}
		fmt.Fprintf(&s, "\n## Changed since %s (%d)\n\n", label, len(c.Changes))
		for _, line := range c.Changes {
			fmt.Fprintf(&s, "- %s\n", line)
		}
	}
	if len(c.Running) > 0 {
		fmt.Fprintf(&s, "\n## Running (%d)\n\n", len(c.Running))
		for _, l := range c.Running {
			line := fmt.Sprintf("- **%s** %s · %s · next: %s", l.Task, shortTitle(l.Title, 70), l.State, l.Next)
			if l.Detail != "" {
				line += " · " + l.Detail
			}
			s.WriteString(line + "\n")
		}
	}
	if c.ParkedCount > 0 {
		fmt.Fprintf(&s, "\n%d parked need-you task(s) not shown: %s\n", c.ParkedCount, strings.Join(c.Parked, ", "))
	}
	for _, w := range c.Warnings {
		fmt.Fprintf(&s, "\nwarning: %s\n", w)
	}
	return s.String()
}

func catchupJSON(c Catchup) ([]byte, error) {
	return json.MarshalIndent(c, "", "  ")
}

// catchupBoardLine is the board opening strip: the count that needs the
// operator with the top call's pick attached, and the running work grouped
// by who owns its next step. It reads the same queue the board's Q view
// answers from, so the strip and the queue never disagree.
func catchupBoardLine(rows []boardRow, snoozes SnoozeState, now time.Time) string {
	items, hidden := buildQueueItems(rows, snoozes, now, false)
	next := map[string]int{}
	running := 0
	for _, r := range rows {
		if r.header != "" {
			continue
		}
		var owner string
		switch r.group {
		case GroupWorking, GroupFailing, GroupIdle, GroupMerged, GroupRollingOut:
			owner = "worker"
		case GroupReview:
			owner = "reviewer"
		case GroupReady:
			owner = "you"
		case GroupBlocked:
			owner = "external"
		default:
			continue
		}
		running++
		next[owner]++
	}
	if len(items) == 0 && running == 0 && hidden == 0 {
		return ""
	}
	var parts []string
	lead := fmt.Sprintf("%d need you", len(items))
	if len(items) > 0 {
		top := items[0]
		lead += " (top: " + top.row.bead.ID
		if top.rec != nil {
			lead += fmt.Sprintf(" · pick %d %s", *top.rec, top.recLabel)
		} else if top.runCmd != "" {
			lead += " · RUN: " + shortTitle(top.runCmd, 40)
		} else if top.summary != "" {
			lead += " · " + shortTitle(top.summary, 50)
		}
		lead += ")"
	}
	parts = append(parts, lead)
	if running > 0 {
		run := fmt.Sprintf("%d running", running)
		var owners []string
		for _, name := range []string{"you", "worker", "reviewer", "external"} {
			if next[name] > 0 {
				owners = append(owners, fmt.Sprintf("%d %s", next[name], name))
			}
		}
		if len(owners) > 0 {
			run += " · next: " + strings.Join(owners, " · ")
		}
		parts = append(parts, run)
	}
	if hidden > 0 {
		parts = append(parts, fmt.Sprintf("%d snoozed parked", hidden))
	}
	parts = append(parts, "Q decides · quartermaster catchup for the full view")
	return "catch-up: " + strings.Join(parts, " · ")
}

func catchupStatePath() string { return filepath.Join(stateDir(), "catchup-state.json") }

func loadCatchupState() digestState {
	var s digestState
	if b, err := os.ReadFile(catchupStatePath()); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func saveCatchupState(s digestState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeAtomic(catchupStatePath(), b)
}

// runCatchup gathers the same inputs as a digest pass, renders the catch-up
// view, and (unless peek) advances the catch-up cursor so the next run
// reports only what changed after this one. The digest cursor is untouched.
func runCatchup(cfg Config, asJSON, peek bool, w io.Writer) error {
	prev := loadCatchupState()
	env := liveDigestEnv(cfg)
	in, warnings, err := gatherDigest(env, prev)
	if err != nil {
		return err
	}
	now := time.Now()
	built, next := buildDigestFor(in, prev, cfg, now)
	built.Warnings = warnings
	c := buildCatchup(built, prev.At)
	attachDecisionBatchHoldsFromDigest(cfg, &c, in, now) // decision_batch.go
	if asJSON {
		raw, err := catchupJSON(c)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(raw))
	} else {
		fmt.Fprint(w, renderCatchup(c))
	}
	if peek {
		return nil
	}
	return saveCatchupState(next)
}

// `quartermaster catchup`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "catchup", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return fmt.Errorf("usage: quartermaster catchup [--peek] [--json]")
		}
		return runCatchup(cfg, *g.jsonFlag, *g.peekFlag, os.Stdout)
	}})
}
