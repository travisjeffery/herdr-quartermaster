package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// The delegated desk session's view of the world, `quartermaster context
// --view desk`, and its guide. The desk session talks with the operator; it
// reads only what waits on the operator (the desk inbox's decisions), how the work
// it delegated stands, and a snapshot of the fleet. It never reads the
// inbox, which is Layer 2's: nothing here renders an inbox item.

const (
	contextViewAuto = "auto"
	contextViewDesk = "desk"
	contextViewExec = "exec"
)

// deskQuestionMaxLines and deskQuestionLineMax bound how much of a
// question the desk view prints.
const (
	deskQuestionMaxLines = 12
	deskQuestionLineMax  = 240
	deskFleetTasksMax    = 6
)

// resolveContextView picks the context view: an explicit desk or exec, or
// for auto the desk view in delegated mode when the caller is the desk
// session (QUARTERMASTER_LAYER=desk, or no layer and a directory in the desk
// session's), else the exec view, the full context as it always was.
func resolveContextView(cfg Config, view string, getenv func(string) string, getwd func() (string, error)) (string, error) {
	switch view {
	case "", contextViewAuto:
	case contextViewDesk, contextViewExec:
		return view, nil
	default:
		return "", fmt.Errorf("--view %q: want desk, exec or auto", view)
	}
	if !cfg.Delegated() {
		return contextViewExec, nil
	}
	layer := getenv(layerEnv)
	if layer == "" {
		layer = getenv(layerEnvLegacy)
	}
	switch layer {
	case layerDesk:
		return contextViewDesk, nil
	case layerExec:
		return contextViewExec, nil
	}
	if wd, err := getwd(); err == nil && withinDir(wd, cfg.deskDir()) {
		return contextViewDesk, nil
	}
	return contextViewExec, nil
}

// deskGuide is the desk session's AGENTS.md and CLAUDE.md.
func deskGuide(cfg Config) string {
	delegate, result := deskGuideDelegation(cfg)
	return renderPrompt("desk-guide.md", deskGuideData{
		Layer2: layer2Name(cfg), Operator: cfg.operatorName(),
		InboxGlob: filepath.Join(inboxDir(), "*.json"), Layer2Target: layer2Target,
		Delegate: delegate, Result: result, Logins: loginsGuide(cfg),
	})
}

// deskGuideData is what prompts/desk-guide.md reads.
type deskGuideData struct {
	Layer2, Operator, InboxGlob, Layer2Target, Delegate, Result, Logins string
}

// The desk guide's delegate and result lines: blocking in `desk ask --wait`,
// or, with [desk] end_turn_at_handoff, ending the turn at the hand-off and
// answering from the result turn the daemon starts
// (desk_daemon_handoff.go).
const (
	deskGuideDelegateWait = "Delegate ordinary work via `quartermaster desk ask \"<goal>\" --wait [--task <id>] [--key <k>]`; on exit 6 run `quartermaster desk wait <id>`. No sleep or status loops. Never dispatch, message workers, or answer prompts directly."
	deskGuideResultWait   = "A finished wait"
	deskGuideDelegateEnd  = "Delegate ordinary work via `quartermaster desk ask \"<goal>\" [--task <id>] [--key <k>]`, tell the operator, and end your turn; never wait or poll. Never dispatch, message workers, or answer prompts directly."
	deskGuideResultEnd    = "Its result comes back as an automated `" + deskHandoffResultTag + "` turn with the request; answer that. It"
)

// deskGuideDelegation picks the delegate and result lines for cfg.
func deskGuideDelegation(cfg Config) (delegate, result string) {
	if cfg.Desk.endTurnAtHandoff() {
		return deskGuideDelegateEnd, deskGuideResultEnd
	}
	return deskGuideDelegateWait, deskGuideResultWait
}

// deskDecisionView is one Needs Your Decision item. It carries no inbox
// file: an alert's source stays Layer 2's.
type deskDecisionView struct {
	Task           string                `json:"bead,omitempty"` // compat: phase B (#434)
	Target         string                `json:"target,omitempty"`
	Kind           string                `json:"kind"`
	Reason         string                `json:"reason,omitempty"`
	Stop           string                `json:"stop,omitempty"`
	Question       string                `json:"question,omitempty"`
	Options        []InboxQuestionOption `json:"options,omitempty"`
	Recommendation *int                  `json:"recommendation,omitempty"`
	ExpectHash     string                `json:"expect_hash,omitempty"`
	// Orphaned, for a Layer 2 question whose session has ended, says so in
	// plain words; Answer is then the command that retires it.
	Orphaned string `json:"orphaned,omitempty"`
	// Answer is what to run once the operator decides.
	Answer   string        `json:"answer,omitempty"`
	TapLinks []DeskTapLink `json:"tap_links,omitempty"`
	Summary  string        `json:"summary,omitempty"`
	At       time.Time     `json:"at"`
	// ID is the desk event's id (deskEventID), and Ack, for a decision
	// nothing else clears, how the desk session acknowledges it once the
	// operator has seen it.
	ID  string `json:"id"`
	Ack string `json:"ack,omitempty"`
	// OutboxDelta, DayCount, and StillWaiting record how this decision relates
	// to the durable outbox ledger for the desk surface.
	OutboxDelta  string `json:"outbox_delta,omitempty"`
	DayCount     int    `json:"day_count,omitempty"`
	StillWaiting string `json:"still_waiting,omitempty"`
}

// deskDelegationView is one delegation as the desk session sees it.
type deskDelegationView struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Task      string    `json:"bead,omitempty"` // compat: phase B (#434)
	Goal      string    `json:"goal,omitempty"`
	Summary   string    `json:"summary,omitempty"`
	Tasks     []string  `json:"beads,omitempty"` // compat: phase B (#434)
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	// Result is the desk event (delegation_done or delegation_failed) still
	// waiting for the desk session, when there is one, and Ack how the desk
	// session acknowledges it once it has told the operator.
	Result string `json:"result,omitempty"`
	Ack    string `json:"ack,omitempty"`
}

// deskFleetGroup is one thread group in the fleet snapshot.
type deskFleetGroup struct {
	Group string   `json:"group"`
	Count int      `json:"count"`
	Tasks []string `json:"beads,omitempty"` // compat: phase B (#434)
}

// deskFleetView is the Fleet Snapshot.
type deskFleetView struct {
	Threads        []deskFleetGroup        `json:"threads"`
	NeedsYouParked int                     `json:"needs_you_parked,omitempty"`
	Layer2         *coordinatorLayerStatus `json:"layer2,omitempty"`
	Ticker         string                  `json:"ticker"`
	Profiles       []contextProfile        `json:"profiles,omitempty"`
	Breakers       []string                `json:"breakers,omitempty"`
	Warnings       []string                `json:"warnings,omitempty"`
	// Restart says what is down in delegated mode (Layer 2, the ticker)
	// and the desk command that starts it again.
	Restart string `json:"restart,omitempty"`
}

// deskContextDoc is `quartermaster context --view desk`: exactly three
// sections, in text and JSON alike.
type deskContextDoc struct {
	View               string               `json:"view"`
	NeedsYourDecision  []deskDecisionView   `json:"needs_your_decision"`
	PreSurfaceResolved []PreSurfaceNote     `json:"presurface_resolved,omitempty"`
	Delegations        []deskDelegationView `json:"delegations"`
	Fleet              deskFleetView        `json:"fleet"`
}

// deskContextInput is what one desk view reads.
type deskContextInput struct {
	events        []DeskEventItem
	delegations   []Delegation
	threads       []Thread
	snoozes       SnoozeState
	layer2        *coordinatorLayerStatus
	tickerRunning bool
	profiles      contextProfiles
	warnings      []string
	ledger        *OutboxLedger
	preSurface    *PreSurfaceChecker
	// layer2Orphans are the hashes of Layer 2's orphaned questions
	// (layer2OrphanedHashes); nil marks none.
	layer2Orphans map[string]bool
	now           time.Time
}

// deskDecisionKind is what a decision_needed is about, from its key
// (deskDecisionKey: kind|task|key): prompt, agent_blocked, needs_me or alert.
func deskDecisionKind(e DeskEvent) string {
	if kind, _, ok := strings.Cut(e.Key, "|"); ok && kind != "" {
		return kind
	}
	if e.Source != nil {
		return "alert"
	}
	return "decision"
}

// deskAnswerHint is the command, or the step, that settles a decision once
// the operator has decided.
func deskAnswerHint(cfg Config, kind string, e DeskEvent) string {
	op := cfg.operatorName()
	switch {
	case kind == layer2DecisionKind && e.ExpectHash != "":
		choice := "<choice>"
		if len(e.Options) == 0 {
			choice = `"<text>"`
		}
		return fmt.Sprintf("quartermaster answer %s %s --expect %s --by %s", e.Target, choice, e.ExpectHash, op)
	case kind == "prompt" && e.ExpectHash != "":
		return fmt.Sprintf("quartermaster answer %s <choice> --expect %s --by %s", e.Task, e.ExpectHash, op)
	case kind == "needs_me" && strings.HasPrefix(e.Question, "RUN: "):
		return fmt.Sprintf("the operator runs it; report the result with `quartermaster tell %s \"<result>\"`", e.Task)
	case kind == "needs_me" && e.ExpectHash != "":
		return fmt.Sprintf("quartermaster answer %s <choice> --question --expect %s --by %s", e.Task, e.ExpectHash, op)
	case kind == "needs_me":
		return fmt.Sprintf("the operator answers; pass it on with `quartermaster tell %s \"<answer>\"`", e.Task)
	case kind == "agent_blocked":
		return fmt.Sprintf("herdr agent read %s --source recent-unwrapped --lines 120", agentName(e.Task))
	case e.Task != "":
		return fmt.Sprintf("quartermaster show %s", e.Task)
	}
	return ""
}

// buildDeskContext folds what the desk view reads into its three sections.
func buildDeskContext(cfg Config, in deskContextInput) deskContextDoc {
	doc := deskContextDoc{View: contextViewDesk, NeedsYourDecision: []deskDecisionView{}, Delegations: []deskDelegationView{}}
	results := map[string]DeskEventItem{}
	var decisionEvents []DeskEventItem
	for _, e := range in.events {
		switch e.Kind {
		case DeskDecisionNeeded:
			kind := deskDecisionKind(e.DeskEvent)
			v := deskDecisionView{
				Task: e.Task, Target: e.Target, Kind: kind, Reason: e.Reason, Stop: e.stopReason(), Question: e.Question,
				Options: e.Options, Recommendation: e.Recommendation, ExpectHash: e.ExpectHash,
				Answer: deskAnswerHint(cfg, kind, e.DeskEvent), TapLinks: e.TapLinks, Summary: e.Summary, At: e.At,
				ID: deskEventID(e.File),
			}
			if kind == layer2DecisionKind && e.ExpectHash != "" && in.layer2Orphans[e.ExpectHash] {
				// Nobody is left to receive an answer: offer retirement.
				v.Orphaned = layer2OrphanReason + ", " + layer2OrphanMeans
				v.Answer, v.TapLinks = layer2RetireHint(e.ExpectHash), nil
			}
			if deskAckRefusal(e.DeskEvent) == "" {
				v.Ack = deskAckHint(v.ID)
			}
			decisionEvents = append(decisionEvents, e)
			doc.NeedsYourDecision = append(doc.NeedsYourDecision, v)
		case DeskDelegationDone, DeskDelegationFailed:
			results[e.DelegationID] = e // events are oldest first: keep the newest
		}
	}
	if in.preSurface != nil {
		doc.NeedsYourDecision, doc.PreSurfaceResolved = applyDeskPreSurfaceRecheck(decisionEvents, doc.NeedsYourDecision, in.preSurface)
	}
	if in.ledger != nil {
		doc.NeedsYourDecision, _ = applyDeskOutboxLedger(doc.NeedsYourDecision, *in.ledger, in.now)
	}
	seen := map[string]bool{}
	for _, d := range in.delegations {
		r, hasResult := results[d.ID]
		if d.Terminal && !hasResult {
			continue
		}
		v := deskDelegationView{ID: d.ID, State: deskDelegationOutcome(d), Task: d.Task, Goal: d.Goal, Summary: d.Summary,
			Tasks: d.Tasks, Error: d.Error, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
		if hasResult {
			v.Result, v.Ack = string(r.Kind), deskAckHint(d.ID)
		}
		doc.Delegations = append(doc.Delegations, v)
		seen[d.ID] = true
	}
	for id, r := range results {
		if seen[id] {
			continue
		}
		// The delegation itself is unreadable; its result still counts.
		doc.Delegations = append(doc.Delegations, deskDelegationView{ID: id, State: r.Reason, Task: r.Task, Goal: r.Question,
			Summary: r.Summary, Tasks: r.Tasks, UpdatedAt: r.At, Result: string(r.Kind), Ack: deskAckHint(id)})
	}
	sort.SliceStable(doc.Delegations, func(i, j int) bool {
		a, b := doc.Delegations[i], doc.Delegations[j]
		if (a.Result != "") != (b.Result != "") {
			return a.Result != ""
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return a.ID < b.ID
	})
	doc.Fleet = buildDeskFleet(cfg, in)
	return doc
}

// deskAckHint is how the desk session acknowledges a desk event or a
// delegation's results.
func deskAckHint(id string) string { return "quartermaster desk ack " + id }

// deskRestartHint names what is down behind the desk session in delegated
// mode, Layer 2 or the ticker, and `quartermaster desk`, which starts both
// again (and focuses the desk session, which is where it is read); "" when
// both run, or outside delegated mode, where there is no desk.
func deskRestartHint(cfg Config, in deskContextInput) string {
	if !cfg.Delegated() {
		return ""
	}
	var down []string
	if in.layer2 != nil && !in.layer2.Alive {
		down = append(down, "Layer 2")
	}
	if !in.tickerRunning {
		down = append(down, "the ticker")
	}
	is, them := "is", "it"
	switch len(down) {
	case 0:
		return ""
	case 2:
		is, them = "are", "both"
	}
	return strings.Join(down, " and ") + " " + is + " down: `quartermaster desk` starts " + them + " again and focuses the desk session; `quartermaster desk status` shows both layers"
}

func buildDeskFleet(cfg Config, in deskContextInput) deskFleetView {
	f := deskFleetView{Threads: []deskFleetGroup{}, Layer2: in.layer2, Ticker: "stopped",
		Profiles: in.profiles.Profiles, Breakers: in.profiles.Breakers, Warnings: in.warnings}
	if in.tickerRunning {
		f.Ticker = "running"
	}
	f.Restart = deskRestartHint(cfg, in)
	byGroup := map[Group][]string{}
	for _, t := range in.threads {
		g := classify(t)
		byGroup[g] = append(byGroup[g], t.Task.ID)
		if g == GroupNeedsYou {
			if parked, _, _ := classifyNeedsYou(cfg, t, in.snoozes, in.now); parked {
				f.NeedsYouParked++
			}
		}
	}
	for g := GroupNeedsYou; g <= GroupNoAgent; g++ {
		ids := byGroup[g]
		if len(ids) == 0 {
			continue
		}
		sort.Strings(ids)
		shown := ids
		if len(shown) > deskFleetTasksMax {
			shown = shown[:deskFleetTasksMax]
		}
		f.Threads = append(f.Threads, deskFleetGroup{Group: groupKey(g), Count: len(ids), Tasks: shown})
	}
	return f
}

// renderDeskContext renders the desk view: its three sections and nothing
// else.
func renderDeskContext(doc deskContextDoc, now time.Time, asJSON bool) (string, error) {
	if asJSON {
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return "", err
		}
		return string(b) + "\n", nil
	}
	var b strings.Builder
	b.WriteString("## Needs Your Decision\n\n")
	if len(doc.NeedsYourDecision) == 0 {
		b.WriteString("Nothing waits on the operator.\n")
	}
	var repeats []deskDecisionView
	for _, d := range doc.NeedsYourDecision {
		if outboxDeltaCollapsed(d.OutboxDelta) {
			repeats = append(repeats, d)
			continue
		}
		writeDeskDecision(&b, d, now)
	}
	for _, d := range repeats {
		writeDeskDecisionRepeat(&b, d)
	}
	for _, n := range doc.PreSurfaceResolved {
		writePreSurfaceNote(&b, n)
	}
	b.WriteString("\n## Delegations\n\n")
	if len(doc.Delegations) == 0 {
		b.WriteString("None open, and no results waiting. Hand Layer 2 work with `quartermaster desk ask \"<goal>\"`.\n")
	}
	for _, d := range doc.Delegations {
		writeDeskDelegation(&b, d, now)
	}
	b.WriteString("\n## Fleet Snapshot\n\n")
	writeDeskFleet(&b, doc.Fleet)
	return b.String(), nil
}

func writeDeskDecision(b *strings.Builder, d deskDecisionView, now time.Time) {
	head := []string{}
	more := "quartermaster show " + d.Task
	switch {
	case d.Task != "":
		head = append(head, d.Task)
	case d.Target != "":
		head = append(head, d.Target)
		more = "quartermaster prompt " + d.Target
	}
	what := d.Kind
	if d.Reason != "" && d.Reason != d.Kind {
		what += " (" + d.Reason + ")"
	}
	head = append(head, what)
	if d.Stop != "" {
		head = append(head, "stop line: "+d.Stop)
	}
	if d.Orphaned != "" {
		head = append(head, "orphaned: "+d.Orphaned)
	}
	head = append(head, ago(d.At, now))
	fmt.Fprintf(b, "- %s\n", strings.Join(head, " · "))
	q := d.Question
	if q == "" {
		q = d.Summary
	}
	lines := strings.Split(strings.TrimSpace(q), "\n")
	for i, l := range lines {
		if i == deskQuestionMaxLines {
			fmt.Fprintf(b, "  … %d more lines (`%s`)\n", len(lines)-i, more)
			break
		}
		if l = strings.TrimRight(l, " \t\r"); l != "" {
			fmt.Fprintf(b, "  %s\n", shortTitle(l, deskQuestionLineMax))
		}
	}
	if len(d.Options) > 0 {
		opts := make([]string, len(d.Options))
		for i, o := range d.Options {
			opts[i] = fmt.Sprintf("%d. %s", o.N, o.Label)
		}
		line := "  options: " + strings.Join(opts, " · ")
		if d.Recommendation != nil {
			line += fmt.Sprintf(" (recommended: %d)", *d.Recommendation)
		}
		b.WriteString(line + "\n")
	}
	for _, l := range d.TapLinks {
		label := l.Label
		if l.Option > 0 {
			label = fmt.Sprintf("%d %s", l.Option, l.Label)
		}
		fmt.Fprintf(b, "  tap %s: %s\n", label, l.URL)
	}
	switch {
	case d.Orphaned != "" && d.Answer != "":
		fmt.Fprintf(b, "  retire it instead: %s\n", d.Answer)
	case d.Answer != "":
		fmt.Fprintf(b, "  then: %s\n", d.Answer)
	}
	if d.Ack != "" {
		fmt.Fprintf(b, "  ack: %s (once the operator has seen it)\n", d.Ack)
	}
}

func writeDeskDecisionOrRepeat(b *strings.Builder, d deskDecisionView, now time.Time) {
	if outboxDeltaCollapsed(d.OutboxDelta) {
		writeDeskDecisionRepeat(b, d)
		return
	}
	writeDeskDecision(b, d, now)
}

func writeDeskDecisionRepeat(b *strings.Builder, d deskDecisionView) {
	head := []string{}
	more := ""
	switch {
	case d.Task != "":
		head = append(head, d.Task)
		more = "quartermaster show " + d.Task
	case d.Target != "":
		head = append(head, d.Target)
		more = "quartermaster prompt " + d.Target
	default:
		head = append(head, d.ID)
	}
	if d.Ack != "" {
		more = d.Ack
	}
	if d.Orphaned != "" && d.Answer != "" {
		more = d.Answer
	}
	what := d.Kind
	if d.Reason != "" && d.Reason != d.Kind {
		what += " (" + d.Reason + ")"
	}
	head = append(head, what)
	if d.Stop != "" {
		head = append(head, "stop line: "+d.Stop)
	}
	if d.Orphaned != "" {
		head = append(head, "orphaned: "+d.Orphaned)
	}
	wait := d.StillWaiting
	if wait == "" {
		wait = fmt.Sprintf("still waiting, day %d", max(1, d.DayCount))
	}
	head = append(head, wait)
	if more != "" {
		fmt.Fprintf(b, "- %s (`%s`)\n", strings.Join(head, " · "), more)
	} else {
		fmt.Fprintf(b, "- %s\n", strings.Join(head, " · "))
	}
}

func writePreSurfaceNote(b *strings.Builder, n PreSurfaceNote) {
	label := n.Task
	if label == "" {
		label = n.ItemID
	}
	fmt.Fprintf(b, "- %s: cleared before surfacing — %s\n", label, n.Evidence)
}

func writeDeskDelegation(b *strings.Builder, d deskDelegationView, now time.Time) {
	head := []string{d.ID, d.State}
	if d.Task != "" {
		head = append(head, "task "+d.Task)
	}
	if !d.UpdatedAt.IsZero() {
		head = append(head, ago(d.UpdatedAt, now))
	}
	if d.Result != "" {
		head = append(head, "result waiting ("+d.Result+")")
	}
	fmt.Fprintf(b, "- %s\n", strings.Join(head, " · "))
	if d.Goal != "" {
		fmt.Fprintf(b, "  goal: %s\n", shortTitle(d.Goal, 200))
	}
	if d.Summary != "" {
		fmt.Fprintf(b, "  summary: %s\n", shortTitle(d.Summary, 400))
	}
	if len(d.Tasks) > 0 {
		fmt.Fprintf(b, "  tasks: %s\n", strings.Join(d.Tasks, ", "))
	}
	if d.Error != "" {
		fmt.Fprintf(b, "  error: %s\n", shortTitle(d.Error, 200))
	}
	if d.Ack != "" {
		fmt.Fprintf(b, "  ack: %s (once you have told the operator)\n", d.Ack)
	}
}

func writeDeskFleet(b *strings.Builder, f deskFleetView) {
	if len(f.Threads) == 0 {
		b.WriteString("- threads: none active\n")
	} else {
		counts := make([]string, 0, len(f.Threads))
		ids := make([]string, 0, len(f.Threads))
		for _, g := range f.Threads {
			name := strings.ReplaceAll(g.Group, "_", " ")
			c := fmt.Sprintf("%d %s", g.Count, name)
			if g.Group == groupKey(GroupNeedsYou) && f.NeedsYouParked > 0 {
				c += fmt.Sprintf(" (%d parked)", f.NeedsYouParked)
			}
			counts = append(counts, c)
			more := ""
			if g.Count > len(g.Tasks) {
				more = fmt.Sprintf(" +%d", g.Count-len(g.Tasks))
			}
			ids = append(ids, name+": "+strings.Join(g.Tasks, ", ")+more)
		}
		fmt.Fprintf(b, "- threads: %s\n", strings.Join(counts, ", "))
		fmt.Fprintf(b, "  %s\n", strings.Join(ids, " · "))
	}
	if f.Layer2 != nil {
		fmt.Fprintf(b, "- Layer 2: %s\n", f.Layer2.line())
	}
	fmt.Fprintf(b, "- ticker: %s\n", f.Ticker)
	if len(f.Profiles) > 0 {
		parts := make([]string, 0, len(f.Profiles))
		for _, cp := range f.Profiles {
			if len(cp.Repos) == 0 {
				parts = append(parts, cp.Name+" (anything else)")
			} else {
				parts = append(parts, cp.Name+": "+strings.Join(cp.Repos, ", "))
			}
		}
		fmt.Fprintf(b, "- profiles: %s\n", strings.Join(parts, " · "))
	}
	if len(f.Breakers) > 0 {
		fmt.Fprintf(b, "- paused by a circuit breaker: %s\n", strings.Join(f.Breakers, "; "))
	}
	if f.Restart != "" {
		fmt.Fprintf(b, "- %s\n", f.Restart)
	}
	for _, w := range f.Warnings {
		fmt.Fprintf(b, "- warning: %s\n", w)
	}
}

// layer2LayerStatus is Layer 2 as `coordinator status` and the desk view
// show it: quartermaster-exec's supervisor status, or the herdr agent.
func layer2LayerStatus(cfg Config, byName map[string]Agent, execStatus func() (coordinatorExecStatus, error)) *coordinatorLayerStatus {
	if cfg.execBackend() != rpcBackend {
		s := herdrLayerStatus(layerExec, cfg.CoordinatorName, cfg.layer2Kind(), coordinatorHome(), byName)
		if cfg.claudeLayer2() {
			s.Harness, s.SessionID = coordinatorHarnessClaude, loadLayer2Session().SessionID
		}
		return s
	}
	x := &coordinatorLayerStatus{Layer: layerExec, Name: coordinatorExecActor, Kind: "pi", Backend: rpcBackend, Dir: coordinatorHome()}
	st, err := execStatus()
	if err != nil {
		x.Error = err.Error()
		return x
	}
	x.Rotation, x.SessionID, x.RotationHold = st.Rotation, st.SessionID, st.RotationHold
	x.Alive, x.Status, x.PID, x.Pending, x.Stale, x.Error = st.Alive, st.Phase, st.PID, st.Pending, st.Stale, st.Error
	x.TaskCoordinators = st.TaskCoordinators
	x.ReexecError = st.ReexecError
	if x.Alive {
		ok := true // the supervisor always starts pi in the coordinator home
		x.Cwd, x.CwdOK = coordinatorHome(), &ok
		if x.PID > 0 {
			u := checkProcessBuild(x.PID, loadInstalledBinary(), st.Build)
			x.Build = &u
		}
	}
	return x
}

// deskContextCmd is `quartermaster context --view desk`: the threads as the
// exec view gathers them (the ticker's last PR pass while it runs), the desk
// inbox, the delegations and Layer 2; never the inbox.
func deskContextCmd(cfg Config, asJSON bool, out io.Writer) error {
	st := loadState()
	t := newTicker(cfg, log.New(os.Stderr, "", 0))
	now := time.Now()
	running := runningPID() != 0
	if running {
		st.LastGH = now
	}
	threads, _, agents, _, _, _, _, err := t.gatherAll(&st, now)
	if err != nil {
		return err
	}
	events, err := readDeskEvents()
	if err != nil {
		return fmt.Errorf("desk inbox: %w", err)
	}
	delegations, err := ListDelegations()
	if err != nil {
		return fmt.Errorf("delegations: %w", err)
	}
	auto, _ := buildContextProfiles(cfg, nil, true)
	in := deskContextInput{
		events:        events,
		delegations:   delegations,
		threads:       threads,
		snoozes:       loadSnoozeState(),
		tickerRunning: running,
		profiles:      auto,
		warnings:      contextWarnings(cfg, threads, nil, nil, st),
		preSurface:    livePreSurfaceChecker(cfg, st, threads),
		layer2Orphans: layer2OrphanedHashes(events),
		now:           now,
	}
	if cfg.Delegated() {
		in.layer2 = layer2LayerStatus(cfg, agents, coordinatorExecStatusNow)
	}
	return deskContextCmdWith(cfg, in, asJSON, out)
}

// withholdDeskAnnouncements lists every decision collapsed when the outbox
// ledger cannot be read: whether one was already announced is unknown, so
// announcing it in full could repeat it. Each stays listed, never dropped.
func withholdDeskAnnouncements(decisions []deskDecisionView) {
	for i := range decisions {
		decisions[i].OutboxDelta = OutboxDeltaWithheld
		decisions[i].StillWaiting = "outbox ledger unreadable, full text withheld"
	}
}

// outboxRenderAttempts bounds re-rendering a desk or digest payload when a
// concurrent pass changes the outbox ledger between render and delivery.
const outboxRenderAttempts = 3

// deskContextCmdWith renders the desk view against the outbox ledger and
// delivers it as a two-phase outbox pass (outbox_intent.go): delivery
// intents for the decisions it announces in full are recorded before the
// output is written, and the desk ledger entries and delivery cursor only
// after it is written without error.
func deskContextCmdWith(cfg Config, in deskContextInput, asJSON bool, out io.Writer) error {
	now := in.now
	if now.IsZero() {
		now = outboxWallNow()
		in.now = now
	}
	base := in
	for attempt := 1; ; attempt++ {
		in := base
		in.warnings = slices.Clone(base.warnings)
		ledger, ledgerErr := loadOutboxLedger()
		if ledgerErr != nil {
			in.warnings = append(in.warnings, "outbox ledger: "+ledgerErr.Error()+"; decisions are marked withheld and not announced as new (quartermaster show <task>)")
		} else {
			in.ledger = &ledger
		}
		doc := buildDeskContext(cfg, in)
		if ledgerErr != nil {
			withholdDeskAnnouncements(doc.NeedsYourDecision)
		}
		s, err := renderDeskContext(doc, now, asJSON)
		if err != nil {
			return err
		}
		cands := deskDecisionOutboxCandidates(doc.NeedsYourDecision)
		cursor := ""
		if wm := deskWatermark(time.Time{}, in.events); !wm.IsZero() {
			cursor = deskStamp(wm.UnixNano())
		}
		if ledgerErr != nil || (len(cands) == 0 && cursor == "" && !outboxLedgerExists()) {
			_, err = io.WriteString(out, s)
			return err
		}
		_, err = outboxPass{
			Surface: OutboxSurfaceDesk, Candidates: cands, Cursor: cursor, ReplaceActive: true, Now: now, Basis: &ledger,
		}.run(func() error {
			_, err := io.WriteString(out, s)
			return err
		})
		if errors.Is(err, errOutboxStale) && attempt < outboxRenderAttempts {
			continue
		}
		return err
	}
}
