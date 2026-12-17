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

type CatchupAction struct {
	Task                string    `json:"task"`
	Title               string    `json:"title"`
	Kind                string    `json:"kind"` // prompt, critical, decide, run, question
	Question            string    `json:"question,omitempty"`
	Options             []string  `json:"options,omitempty"`
	Recommendation      int       `json:"recommendation,omitempty"`
	RecommendationLabel string    `json:"recommendation_label,omitempty"`
	Class               int       `json:"class"` // -1 when the task carries no CLASS line
	Command             string    `json:"command,omitempty"`
	Hash                string    `json:"hash,omitempty"`
	Evidence            string    `json:"evidence,omitempty"`
	Answer              string    `json:"answer,omitempty"`
	UpdatedAt           time.Time `json:"updated_at,omitzero"`
}

type CatchupLine struct {
	Task   string `json:"task"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Next   string `json:"next"` // you, worker, reviewer, checks, external, nobody
	Detail string `json:"detail,omitempty"`
}

type Catchup struct {
	At          time.Time       `json:"at"`
	Since       time.Time       `json:"since,omitzero"`
	Headline    string          `json:"headline"`
	Actions     []CatchupAction `json:"actions"`
	Decided     []string        `json:"decided"`
	Changes     []string        `json:"changes"`
	Running     []CatchupLine   `json:"running"`
	ParkedCount int             `json:"parked_count"`
	Parked      []string        `json:"parked,omitempty"`
	Warnings    []string        `json:"warnings,omitempty"`
}

var catchupKindRank = map[string]int{"prompt": 0, "critical": 1, "decide": 2, "run": 3, "question": 4}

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
	slices.SortStableFunc(c.Actions, func(a, b CatchupAction) int {
		if r := catchupKindRank[a.Kind] - catchupKindRank[b.Kind]; r != 0 {
			return r
		}
		return strings.Compare(a.Task, b.Task)
	})
	if !since.IsZero() {
		c.Decided = catchupDecidedLines(d.Auto)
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
	c.Headline = catchupHeadline(c)
	return c
}

// catchupFromThreads adapts live threads (the web desk snapshot's input)
// into the same Digest shape buildCatchup consumes, so the web desk, the
// board, and the CLI project the one derived task state the same way. It
// has no since-last-check cursor, so Changes and Decided stay empty there.
func catchupFromThreads(cfg Config, threads []Thread, snoozes SnoozeState, now time.Time) Catchup {
	d := Digest{At: now, Sections: map[Section][]DigestItem{}, Total: len(threads)}
	for _, th := range threads {
		if th.Bead.Status == StatusClosed {
			continue
		}
		state := th.derived()
		sec := sectionFor(state)
		it := DigestItem{State: state, Bead: th.Bead, Section: sec, Blockers: th.Blockers, Agent: state.Agent, Stale: state.stale(now)}
		if th.PR != nil {
			pr := digestObservationWith(*th.PR, cfg.IgnoreChecks)
			it.PR = &pr
			if pr.State == "OPEN" {
				it.OpenPRs = 1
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
	return buildCatchup(d, time.Time{})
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

// catchupDecidedLines lists each AUTO step with its class, highest first.
// Unlike digest's autoLines it never folds low-class steps into a count, so
// the operator can course-correct a specific assumed call after the fact.
func catchupDecidedLines(steps []autoStep) []string {
	sorted := slices.Clone(steps)
	slices.SortStableFunc(sorted, func(a, b autoStep) int { return autoClass(b.Note) - autoClass(a.Note) })
	var out []string
	for _, s := range sorted {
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
