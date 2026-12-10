package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Coordinator handoffs (`quartermaster coordinator --handoff`).
//
// `quartermaster shift` replaces a worker with a fresh-context session; this
// does the same for the coordinator, whose context otherwise lives only in its
// conversation. The binary cannot read that conversation, so a handoff has two
// parts: Part A, gathered from live state with no model involved, and Part B,
// free text the outgoing coordinator supplies (--notes-file, or - for stdin).
//
// Both land in one durable record, <state>/handoffs/coordinator.json (0600,
// atomic, versioned), and in one needs_me bead labelled coordinator-handoff.
// While that bead is open, a newly started coordinator's first prompt tells it
// to read the bead before answering anything (openCoordinator).
//
// The handoff only reads Herdr. It never stops, signals or types into the
// running coordinator: the operator exits it and starts the next one.

const (
	coordinatorHandoffSchemaVersion = 1
	labelCoordinatorHandoff         = "coordinator-handoff"
	coordinatorHandoffFile          = "coordinator.json"
	// handoffSectionLimit caps each Part A list in the bead description; the
	// record keeps every item.
	handoffSectionLimit = 40
	handoffLineLimit    = 160
	// handoffMaxNotes bounds Part B so the whole description (Part A is capped
	// too) stays well under the kernel's 128 KiB per-argument limit when it is
	// passed to bd.
	handoffMaxNotes   = 32 << 10
	handoffMaxHistory = 5
)

var errCoordinatorHandoff = errors.New("coordinator handoff")

// HandoffNeedsMe is a bead waiting on the operator and its current question.
type HandoffNeedsMe struct {
	Bead     string `json:"bead"`
	Title    string `json:"title"`
	Question string `json:"question"`
}

// HandoffInboxItem is an inbox event nobody has marked handled.
type HandoffInboxItem struct {
	Bead    string    `json:"bead"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
	File    string    `json:"file"`
}

// HandoffPR is an open PR that is reviewed or ready but not merged.
type HandoffPR struct {
	Bead   string `json:"bead"`
	Number int    `json:"number"`
	Title  string `json:"title,omitempty"`
	URL    string `json:"url"`
	Status string `json:"status"`
}

// HandoffWorker is a live worker and what it is waiting on.
type HandoffWorker struct {
	Bead      string `json:"bead"`
	Title     string `json:"title"`
	Agent     string `json:"agent"`
	Kind      string `json:"kind,omitempty"`
	Status    string `json:"status"`
	Host      string `json:"host,omitempty"`
	WaitingOn string `json:"waiting_on"`
	State     string `json:"state"`
}

// HandoffSchedule is a schedule whose next run is skipped because a bead it
// created is still active.
type HandoffSchedule struct {
	Name         string     `json:"name"`
	Cadence      string     `json:"cadence"`
	NextDueAt    *time.Time `json:"next_due_at,omitempty"`
	ActiveBead   string     `json:"active_bead"`
	ActiveStatus string     `json:"active_status"`
}

// HandoffWorktree is a local linked worktree whose bead is closed.
type HandoffWorktree struct {
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Bead   string `json:"bead"`
}

// CoordinatorHandoffState is Part A: what the binary gathered from live state.
type CoordinatorHandoffState struct {
	NeedsMe   []HandoffNeedsMe   `json:"needs_me"`
	Inbox     []HandoffInboxItem `json:"inbox"`
	PRs       []HandoffPR        `json:"prs"`
	Workers   []HandoffWorker    `json:"workers"`
	Schedules []HandoffSchedule  `json:"schedules"`
	Worktrees []HandoffWorktree  `json:"worktrees"`
}

// CoordinatorHandoffRevision is an earlier handoff recorded on the same bead.
type CoordinatorHandoffRevision struct {
	Revision int       `json:"revision"`
	At       time.Time `json:"at"`
	Reason   string    `json:"reason,omitempty"`
	Notes    string    `json:"notes,omitempty"`
}

// CoordinatorHandoff is the durable record at <state>/handoffs/coordinator.json.
type CoordinatorHandoff struct {
	Version      int                          `json:"version"`
	Bead         string                       `json:"bead"`
	Title        string                       `json:"title"`
	Revision     int                          `json:"revision"`
	CreatedAt    time.Time                    `json:"created_at"`
	UpdatedAt    time.Time                    `json:"updated_at"`
	Reason       string                       `json:"reason,omitempty"`
	Coordinator  string                       `json:"coordinator,omitempty"`
	Kind         string                       `json:"coordinator_kind,omitempty"`
	State        CoordinatorHandoffState      `json:"state"`
	Notes        string                       `json:"notes"`
	Warnings     []string                     `json:"warnings,omitempty"`
	NextCommands []string                     `json:"next_commands"`
	History      []CoordinatorHandoffRevision `json:"history,omitempty"`
}

// CoordinatorHandoffResult is what `coordinator --handoff --json` prints.
type CoordinatorHandoffResult struct {
	Bead         string             `json:"bead"`
	Created      bool               `json:"created"`
	Revision     int                `json:"revision"`
	RecordPath   string             `json:"record_path"`
	NextCommands []string           `json:"next_commands"`
	Warnings     []string           `json:"warnings,omitempty"`
	Handoff      CoordinatorHandoff `json:"handoff"`
}

// handoffObservation is the raw live state Part A is built from.
type handoffObservation struct {
	Threads   []Thread
	Agents    map[string]Agent
	Inbox     []InboxItem
	Schedules []ScheduleSummary
	Worktrees []HandoffWorktree
	Warnings  []string
}

// coordinatorHandoffEnv is everything a handoff reads or writes, so tests run
// without bd, gh or herdr.
type coordinatorHandoffEnv struct {
	observe   func(now time.Time) handoffObservation
	open      func() ([]Bead, error)
	create    func(BeadCreateOpts) (Bead, error)
	update    func(id, title, description string) error
	setStatus func(id, status string) error
	note      func(id, text string) error
	now       func() time.Time
}

func (e coordinatorHandoffEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

// liveCoordinatorHandoffEnv reads Herdr through h, which it only ever lists
// agents and worktrees on, and Beads through the configured database.
func liveCoordinatorHandoffEnv(cfg Config, h Herdr) coordinatorHandoffEnv {
	bd := Beads{dir: cfg.beadsDir()}
	return coordinatorHandoffEnv{
		observe:   func(now time.Time) handoffObservation { return observeForHandoff(cfg, h, bd, now) },
		open:      func() ([]Bead, error) { return openCoordinatorHandoffBeads(bd) },
		create:    bd.Create,
		update:    bd.setTitleAndDescription,
		setStatus: bd.SetStatus,
		note:      bd.Note,
		now:       time.Now,
	}
}

// setTitleAndDescription replaces a bead's title and description.
func (b Beads) setTitleAndDescription(id, title, description string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		_, terr := rt.tasks.Update(context.Background(), id, store.TaskUpdateInput{
			Title:       &title,
			Description: &description,
		})
		return terr
	}
	_, err := b.run("update", id, "--title", title, "--description="+description)
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

// openCoordinatorHandoffBeads is every non-closed coordinator-handoff bead,
// newest first.
func openCoordinatorHandoffBeads(bd Beads) ([]Bead, error) {
	beads, err := bd.list("--status", strings.Join(boardStatuses, ","), "--label", labelCoordinatorHandoff)
	if err != nil {
		return nil, err
	}
	return newestHandoffBeads(beads), nil
}

// newestHandoffBeads keeps open beads labelled coordinator-handoff, most
// recently updated first.
func newestHandoffBeads(beads []Bead) []Bead {
	var out []Bead
	for _, b := range beads {
		if b.Status != StatusClosed && b.HasLabel(labelCoordinatorHandoff) {
			out = append(out, b)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.ID < b.ID
	})
	return out
}

// coordinatorHandoffLookup finds the open handoff bead a newly started
// coordinator reads first. It is a variable so tests can replace it; any error
// counts as no handoff, which leaves the start exactly as it was.
var coordinatorHandoffLookup = func(cfg Config) (Bead, bool) {
	open, err := openCoordinatorHandoffBeads(cfg.readBeads())
	if err != nil || len(open) == 0 {
		return Bead{}, false
	}
	return open[0], true
}

// withCoordinatorHandoff is a new coordinator's first prompt: first unchanged,
// or, while a handoff bead is open, first behind an instruction to read it.
func withCoordinatorHandoff(cfg Config, first string) string {
	b, ok := coordinatorHandoffLookup(cfg)
	if !ok || b.ID == "" {
		return first
	}
	return coordinatorHandoffPrompt(b.ID, first)
}

func coordinatorHandoffPrompt(id, first string) string {
	return fmt.Sprintf("A coordinator handoff is open. Before answering anything, read bead %[1]s (`quartermaster show %[1]s`; the full record is `quartermaster coordinator --handoff-show`): it holds what the previous coordinator left open. Then: %[2]s Include the handoff items still open, and close %[1]s once each is answered, moved to its own bead, or dropped.", id, first)
}

func coordinatorHandoffPath() string { return filepath.Join(handoffsDir(), coordinatorHandoffFile) }

func lockCoordinatorHandoff() (func(), error) {
	dir := filepath.Join(runDir(), "locks")
	if err := ensurePrivateDir(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "coordinator-handoff.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: a coordinator handoff is already in progress", errBusy)
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func loadCoordinatorHandoff() (CoordinatorHandoff, bool, error) {
	p := coordinatorHandoffPath()
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return CoordinatorHandoff{}, false, nil
	}
	if err != nil {
		return CoordinatorHandoff{}, false, err
	}
	var rec CoordinatorHandoff
	if err := json.Unmarshal(data, &rec); err != nil {
		return CoordinatorHandoff{}, false, fmt.Errorf("%w: parse %s: %v", errCoordinatorHandoff, p, err)
	}
	if rec.Version > coordinatorHandoffSchemaVersion {
		return CoordinatorHandoff{}, false, fmt.Errorf("%w: %s is version %d; this quartermaster reads up to %d", errCoordinatorHandoff, p, rec.Version, coordinatorHandoffSchemaVersion)
	}
	return rec, true, nil
}

func saveCoordinatorHandoff(rec CoordinatorHandoff) (string, error) {
	p := coordinatorHandoffPath()
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(p)
	if err := ensurePrivateDir(dir); err != nil {
		return "", err
	}
	if err := writeAtomicMode(p, append(data, '\n'), 0o600); err != nil {
		return "", err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return p, nil
}

// observeForHandoff gathers Part A's raw state the way `quartermaster context`
// does. A source that fails becomes a warning in the handoff, never a failed
// handoff.
func observeForHandoff(cfg Config, h Herdr, bd Beads, now time.Time) handoffObservation {
	var obs handoffObservation
	warn := func(what string, err error) {
		obs.Warnings = append(obs.Warnings, what+": "+err.Error())
	}
	st := loadState()
	// The ticker refreshes PRs; read its last pass unless it is down.
	if runningPID() != 0 {
		st.LastGH = now
	}
	t := Ticker{cfg: cfg, herdr: h, beads: bd, gh: GH{repo: cfg.Repo}, log: log.New(io.Discard, "", 0)}
	threads, all, agents, _, _, _, _, err := t.gatherAll(&st, now)
	if err != nil {
		warn("threads", err)
	}
	obs.Threads, obs.Agents = threads, agents
	if items, err := readInbox(); err != nil {
		warn("inbox", err)
	} else {
		obs.Inbox = items
	}
	if len(cfg.Schedules) > 0 {
		senv := ScheduleEnv{
			nonClosed: func() ([]Bead, error) {
				if all == nil {
					return nil, errors.New("beads unavailable")
				}
				return all, nil
			},
			now: func() time.Time { return now },
		}
		if rows, err := buildScheduleSummaries(cfg, senv); err != nil {
			warn("schedules", err)
		} else {
			obs.Schedules = rows
		}
	}
	active := make([]Bead, 0, len(threads))
	for _, th := range threads {
		active = append(active, th.Bead)
	}
	heads := map[string]string{}
	for id, pr := range st.PRs {
		if pr.Head != "" {
			heads[pr.Head] = id
		}
	}
	wts, err := leftoverWorktrees(cfg, h, bd, active, heads)
	if err != nil {
		warn("worktrees", err)
	}
	obs.Worktrees = wts
	return obs
}

// leftoverWorktrees lists the local linked worktrees of closed beads across
// every configured repo. Closed beads are only read when a linked worktree
// could belong to one.
func leftoverWorktrees(cfg Config, h Herdr, bd Beads, active []Bead, heads map[string]string) ([]HandoffWorktree, error) {
	type repoTrees struct {
		repo string
		wts  []Worktree
	}
	var (
		found  []repoTrees
		errs   []error
		linked bool
	)
	for _, repo := range cfg.allRepos() {
		wts, err := h.Worktrees(repo)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", repo, err))
			continue
		}
		for _, w := range wts {
			if w.Linked && w.Branch != "" {
				linked = true
			}
		}
		found = append(found, repoTrees{repo, wts})
	}
	if !linked {
		return nil, errors.Join(errs...)
	}
	closed, err := bd.list("--status", StatusClosed)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	var out []HandoffWorktree
	for _, f := range found {
		out = append(out, closedBeadWorktrees(cfg.BranchPrefix, f.repo, f.wts, closed, active, heads)...)
	}
	return out, errors.Join(errs...)
}

// closedBeadWorktrees picks linked worktrees on a closed bead's branch that no
// active bead claims. The main checkout is never one.
func closedBeadWorktrees(prefix, repo string, wts []Worktree, closed, active []Bead, heads map[string]string) []HandoffWorktree {
	var out []HandoffWorktree
	for _, w := range wts {
		if !w.Linked || w.Branch == "" || filepath.Clean(w.Path) == filepath.Clean(repo) || rpcReservedPath(w.Path) {
			continue
		}
		b, ok := beadForBranch(prefix, w.Branch, closed)
		if !ok || activeBeadFor(prefix, w.Branch, active, heads) != "" {
			continue
		}
		out = append(out, HandoffWorktree{Repo: repo, Path: w.Path, Branch: w.Branch, Bead: b.ID})
	}
	return out
}

// buildCoordinatorHandoffState turns the observation into Part A. Handoff
// beads (those in skip, and any active one labelled coordinator-handoff) are
// left out, with their inbox items.
func buildCoordinatorHandoffState(obs handoffObservation, skip map[string]bool) CoordinatorHandoffState {
	skip = handoffBeadIDs(obs.Threads, skip)
	s := CoordinatorHandoffState{
		NeedsMe:   []HandoffNeedsMe{},
		Inbox:     []HandoffInboxItem{},
		PRs:       []HandoffPR{},
		Workers:   []HandoffWorker{},
		Schedules: []HandoffSchedule{},
		Worktrees: []HandoffWorktree{},
	}
	for _, t := range obs.Threads {
		b := t.Bead
		if skip[b.ID] {
			continue
		}
		if b.Status == StatusNeedsMe {
			s.NeedsMe = append(s.NeedsMe, HandoffNeedsMe{Bead: b.ID, Title: b.Title, Question: handoffQuestion(b.Notes)})
		}
		if pr, ok := handoffPR(t); ok {
			s.PRs = append(s.PRs, pr)
		}
		if t.Agent != nil {
			s.Workers = append(s.Workers, handoffWorker(t))
		}
	}
	for _, it := range obs.Inbox {
		if skip[it.Bead] {
			continue
		}
		s.Inbox = append(s.Inbox, HandoffInboxItem{Bead: it.Bead, Kind: string(it.Kind), Summary: it.Summary, At: it.At, File: it.File})
	}
	for _, r := range obs.Schedules {
		if !r.Enabled || r.ActiveBead == "" || skip[r.ActiveBead] {
			continue
		}
		s.Schedules = append(s.Schedules, HandoffSchedule{Name: r.Name, Cadence: r.Cadence, NextDueAt: r.NextDueAt, ActiveBead: r.ActiveBead, ActiveStatus: r.ActiveStatus})
	}
	for _, w := range obs.Worktrees {
		if !skip[w.Bead] {
			s.Worktrees = append(s.Worktrees, w)
		}
	}
	return s
}

// handoffBeadIDs is skip plus every thread labelled coordinator-handoff.
func handoffBeadIDs(threads []Thread, skip map[string]bool) map[string]bool {
	out := maps.Clone(skip)
	if out == nil {
		out = map[string]bool{}
	}
	for _, t := range threads {
		if t.Bead.HasLabel(labelCoordinatorHandoff) {
			out[t.Bead.ID] = true
		}
	}
	return out
}

// handoffQuestion is a needs_me bead's current question on one line: the
// QUESTION: line of a structured block, else its first line.
func handoffQuestion(notes string) string {
	q := activeQuestionText(notes)
	if q == "" {
		return "(no question noted)"
	}
	lines := strings.Split(q, "\n")
	line := lines[0]
	for _, l := range lines {
		if strings.HasPrefix(l, "QUESTION:") {
			line = l
			break
		}
	}
	if strings.HasPrefix(lines[0], "CRITICAL:") && line != lines[0] {
		line = "[critical] " + line
	}
	return shortTitle(line, handoffLineLimit)
}

// handoffPR reports a thread's open PR when it is reviewed or ready.
func handoffPR(t Thread) (HandoffPR, bool) {
	pr := t.PR
	if pr == nil || pr.State != "OPEN" || pr.IsDraft {
		return HandoffPR{}, false
	}
	var status string
	switch {
	case readyToMerge(pr, t.Checks):
		status = "ready to merge"
	case pr.ReviewDecision == "APPROVED":
		status = "approved"
	case pr.ReviewDecision == "CHANGES_REQUESTED":
		status = "changes requested"
	case readyForReview(pr, t.Checks):
		status = "ready for review"
	case t.Reviews > 0:
		status = "reviewed"
	default:
		return HandoffPR{}, false
	}
	return HandoffPR{Bead: t.Bead.ID, Number: pr.Number, Title: pr.Title, URL: pr.URL, Status: status}, true
}

func handoffWorker(t Thread) HandoffWorker {
	a := t.Agent
	return HandoffWorker{
		Bead:      t.Bead.ID,
		Title:     t.Bead.Title,
		Agent:     a.Name,
		Kind:      a.Kind,
		Status:    a.Status,
		Host:      a.Host,
		WaitingOn: handoffWaitingOn(t),
		State:     stateLine(t),
	}
}

// handoffWaitingOn says in words what a worker's thread is waiting on.
func handoffWaitingOn(t Thread) string {
	s := t.derived()
	pr := ""
	if t.PR != nil && t.PR.Number > 0 {
		pr = fmt.Sprintf(" on PR #%d", t.PR.Number)
	}
	switch {
	case s.Waiting == WaitPrompt:
		return "an approval prompt in its pane"
	case s.Waiting == WaitCommand:
		return "the operator to run: " + shortTitle(s.Command, 80)
	case s.Waiting == WaitUser:
		return "the operator's answer"
	case s.Kind == ThreadBlocked && len(s.Blockers) > 0:
		return "blockers: " + strings.Join(s.Blockers, ", ")
	case s.Kind == ThreadBlocked:
		return "an external blocker (see its notes)"
	case s.Kind == ThreadMerged && s.RollingOut:
		return "its rollout after the merge"
	case s.Kind == ThreadMerged:
		return "close-out after the merge"
	case s.Gate == GateReady:
		return "merge" + pr
	case s.Gate == GateFailing:
		return "a fix for failing checks" + pr
	case s.Gate == GateReview:
		return "review" + pr
	case s.Kind == ThreadWorking:
		return "nothing: it is working"
	case s.Kind == ThreadIdle:
		return "a prompt: it is idle"
	}
	return string(s.Kind)
}

func renderSection(s *strings.Builder, title string, lines []string, numbered bool) {
	fmt.Fprintf(s, "\n### %s\n\n", title)
	if len(lines) == 0 {
		s.WriteString("none\n")
		return
	}
	for i, l := range lines {
		if i == handoffSectionLimit {
			fmt.Fprintf(s, "- … and %d more in the record (`quartermaster coordinator --handoff-show --json`)\n", len(lines)-i)
			return
		}
		if numbered {
			fmt.Fprintf(s, "%d. %s\n", i+1, l)
		} else {
			fmt.Fprintf(s, "- %s\n", l)
		}
	}
}

// renderCoordinatorHandoff is the handoff bead's description: Part A, Part B
// verbatim, then the acceptance criteria.
func renderCoordinatorHandoff(rec CoordinatorHandoff, recordPath string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "Coordinator handoff revision %d, recorded %s", rec.Revision, rec.UpdatedAt.Format(time.RFC3339))
	if rec.Coordinator != "" {
		fmt.Fprintf(&s, " by the outgoing %s coordinator", rec.Coordinator)
		if rec.Kind != "" {
			fmt.Fprintf(&s, " (%s)", rec.Kind)
		}
	}
	s.WriteString(".\n")
	if rec.Reason != "" {
		fmt.Fprintf(&s, "Reason: %s\n", rec.Reason)
	}
	if recordPath != "" {
		fmt.Fprintf(&s, "Record: %s (`quartermaster coordinator --handoff-show`)\n", recordPath)
	}
	s.WriteString("\nThe next coordinator reads this bead before answering anything. Part A was gathered from live state when the handoff ran; recheck it with `quartermaster context`. Part B is what only the outgoing coordinator knew.\n")

	s.WriteString("\n## Part A: live state\n")
	st := rec.State
	var lines []string
	for _, n := range st.NeedsMe {
		lines = append(lines, fmt.Sprintf("%s %s: %s", n.Bead, shortTitle(n.Title, 60), n.Question))
	}
	renderSection(&s, "Waiting on the operator (needs_me)", lines, true)

	lines = nil
	for _, it := range st.Inbox {
		lines = append(lines, fmt.Sprintf("%s %s, %s: %s", it.Bead, it.Kind, ago(it.At, rec.UpdatedAt), shortTitle(it.Summary, handoffLineLimit)))
	}
	renderSection(&s, "Unhandled inbox items", lines, false)

	lines = nil
	for _, p := range st.PRs {
		lines = append(lines, fmt.Sprintf("%s PR #%d %s: %s %s", p.Bead, p.Number, p.Status, shortTitle(p.Title, 80), p.URL))
	}
	renderSection(&s, "Open PRs reviewed or ready, not merged", lines, false)

	lines = nil
	for _, w := range st.Workers {
		who := strings.TrimSpace(w.Kind + " " + w.Status)
		if w.Host != "" && w.Host != localHost {
			who += " on " + w.Host
		}
		lines = append(lines, fmt.Sprintf("%s (%s) %s: waiting on %s [%s]", w.Bead, who, shortTitle(w.Title, 60), w.WaitingOn, w.State))
	}
	renderSection(&s, "Active workers", lines, false)

	lines = nil
	for _, sc := range st.Schedules {
		next := "its next run"
		if sc.NextDueAt != nil {
			next = "its run due " + sc.NextDueAt.Format(time.RFC3339)
		}
		lines = append(lines, fmt.Sprintf("%s (%s): %s is skipped while %s is %s", sc.Name, sc.Cadence, next, sc.ActiveBead, sc.ActiveStatus))
	}
	renderSection(&s, "Schedules skipped by an active bead", lines, false)

	lines = nil
	for _, w := range st.Worktrees {
		lines = append(lines, fmt.Sprintf("%s (%s): %s is closed", w.Path, w.Branch, w.Bead))
	}
	renderSection(&s, "Worktrees left behind by closed beads", lines, false)
	if len(st.Worktrees) > 0 {
		s.WriteString("\nReview them with `quartermaster sweep`.\n")
	}

	if len(rec.Warnings) > 0 {
		lines = nil
		for _, w := range rec.Warnings {
			lines = append(lines, shortTitle(w, 2*handoffLineLimit))
		}
		renderSection(&s, "Gather warnings (Part A may be incomplete)", lines, false)
	}

	s.WriteString("\n## Part B: from the outgoing coordinator\n\n")
	if strings.TrimSpace(rec.Notes) == "" {
		s.WriteString("none supplied\n")
	} else {
		s.WriteString(rec.Notes)
		if !strings.HasSuffix(rec.Notes, "\n") {
			s.WriteString("\n")
		}
	}

	s.WriteString("\n## Acceptance\n\n")
	s.WriteString("- Each item under \"Waiting on the operator\" and in Part B is answered, moved to its own bead, or dropped, with a note on this bead saying which.\n")
	s.WriteString("- Each inbox item, PR and worker above is checked against `quartermaster context` and handled, still in flight, or moved to its own bead.\n")
	s.WriteString("- Each worktree left behind by a closed bead is swept with `quartermaster sweep` or kept with a note saying why.\n")
	return s.String()
}

// coordinatorHandoffNext is what the operator runs after a handoff: exit the
// old coordinator, then start the next one.
func coordinatorHandoffNext(kind string) []string {
	return []string{shiftExitCommand(kind), "quartermaster coordinator"}
}

// readHandoffNotes reads Part B from path, or stdin for "-". No path means no
// notes.
func readHandoffNotes(path string, stdin io.Reader) (string, error) {
	if path == "" {
		return "", nil
	}
	var r io.Reader = stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, handoffMaxNotes+1))
	if err != nil {
		return "", err
	}
	if len(data) > handoffMaxNotes {
		return "", fmt.Errorf("%w: notes are over %d KiB; move long items to their own beads", errCoordinatorHandoff, handoffMaxNotes>>10)
	}
	if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", fmt.Errorf("%w: notes must be UTF-8 text", errCoordinatorHandoff)
	}
	return string(data), nil
}

// recordCoordinatorHandoff writes the handoff bead and record. It creates the
// bead only when no coordinator-handoff bead is open; otherwise it updates the
// newest open one, so repeated handoffs never pile up beads.
func recordCoordinatorHandoff(cfg Config, env coordinatorHandoffEnv, notes, reason string) (CoordinatorHandoffResult, error) {
	unlock, err := lockCoordinatorHandoff()
	if err != nil {
		return CoordinatorHandoffResult{}, err
	}
	defer unlock()
	now := env.clock()
	open, err := env.open()
	if err != nil {
		return CoordinatorHandoffResult{}, fmt.Errorf("%w: look for an open handoff bead: %v", errCoordinatorHandoff, err)
	}
	skip := map[string]bool{}
	for _, b := range open {
		skip[b.ID] = true
	}
	obs := env.observe(now)
	kind := cfg.CoordinatorAgent
	if a, ok := obs.Agents[cfg.CoordinatorName]; ok && a.Kind != "" {
		kind = a.Kind
	}
	rec := CoordinatorHandoff{
		Version:      coordinatorHandoffSchemaVersion,
		Title:        "Coordinator handoff " + now.Format("2006-01-02"),
		Revision:     1,
		CreatedAt:    now,
		UpdatedAt:    now,
		Reason:       strings.TrimSpace(reason),
		Coordinator:  cfg.CoordinatorName,
		Kind:         kind,
		State:        buildCoordinatorHandoffState(obs, skip),
		Notes:        notes,
		Warnings:     append([]string(nil), obs.Warnings...),
		NextCommands: coordinatorHandoffNext(kind),
	}
	if len(open) > 1 {
		var others []string
		for _, b := range open[1:] {
			others = append(others, b.ID)
		}
		rec.Warnings = append(rec.Warnings, "more than one coordinator-handoff bead is open; updated "+open[0].ID+", also open: "+strings.Join(others, ", "))
	}
	prev, hasPrev, err := loadCoordinatorHandoff()
	if err != nil {
		rec.Warnings = append(rec.Warnings, "previous record unreadable, starting a new one: "+err.Error())
	}
	created := len(open) == 0
	if !created {
		rec.Bead = open[0].ID
		if hasPrev && prev.Bead == rec.Bead {
			rec.Revision = prev.Revision + 1
			rec.CreatedAt = prev.CreatedAt
			rec.History = append(append([]CoordinatorHandoffRevision(nil), prev.History...),
				CoordinatorHandoffRevision{Revision: prev.Revision, At: prev.UpdatedAt, Reason: prev.Reason, Notes: prev.Notes})
			if n := len(rec.History); n > handoffMaxHistory {
				rec.History = rec.History[n-handoffMaxHistory:]
			}
		}
	}
	path := coordinatorHandoffPath()
	desc := renderCoordinatorHandoff(rec, path)
	if created {
		b, err := env.create(BeadCreateOpts{
			Title:       rec.Title,
			Type:        "task",
			Priority:    1,
			Description: desc,
			Labels:      []string{labelCoordinatorHandoff},
		})
		if err != nil {
			return CoordinatorHandoffResult{}, fmt.Errorf("%w: create the handoff bead: %v", errCoordinatorHandoff, err)
		}
		rec.Bead = b.ID
	} else if err := env.update(rec.Bead, rec.Title, desc); err != nil {
		return CoordinatorHandoffResult{}, fmt.Errorf("%w: update %s: %v", errCoordinatorHandoff, rec.Bead, err)
	}
	if created || open[0].Status != StatusNeedsMe {
		if err := env.setStatus(rec.Bead, StatusNeedsMe); err != nil {
			return CoordinatorHandoffResult{}, fmt.Errorf("%w: set %s to needs_me: %v", errCoordinatorHandoff, rec.Bead, err)
		}
	}
	note := fmt.Sprintf("Coordinator handoff revision %d recorded: exit the old coordinator (%s in its pane), then run `quartermaster coordinator`; the new session reads this bead first. Record: %s",
		rec.Revision, rec.NextCommands[0], path)
	if err := env.note(rec.Bead, note); err != nil {
		rec.Warnings = append(rec.Warnings, "note on "+rec.Bead+" failed: "+err.Error())
	}
	if _, err := saveCoordinatorHandoff(rec); err != nil {
		return CoordinatorHandoffResult{}, fmt.Errorf("%w: write %s: %v", errCoordinatorHandoff, path, err)
	}
	return CoordinatorHandoffResult{
		Bead:         rec.Bead,
		Created:      created,
		Revision:     rec.Revision,
		RecordPath:   path,
		NextCommands: rec.NextCommands,
		Warnings:     rec.Warnings,
		Handoff:      rec,
	}, nil
}

type coordinatorHandoffOpts struct {
	Handoff   bool
	Show      bool
	NotesFile string
	Reason    string
	JSON      bool
}

const coordinatorHandoffUsage = `usage:
  quartermaster coordinator --handoff [--notes-file <path>|-] [--reason R] [--json]
  quartermaster coordinator --handoff-show [--json]`

// coordinatorHandoffCmd runs `coordinator --handoff` and `--handoff-show`.
func coordinatorHandoffCmd(cfg Config, env coordinatorHandoffEnv, o coordinatorHandoffOpts, stdin io.Reader, out io.Writer) error {
	switch {
	case o.Handoff && o.Show, o.Show && (o.NotesFile != "" || o.Reason != ""), !o.Handoff && !o.Show:
		return errors.New(coordinatorHandoffUsage)
	case o.Show:
		return showCoordinatorHandoff(o.JSON, out)
	}
	notes, err := readHandoffNotes(o.NotesFile, stdin)
	if err != nil {
		return err
	}
	res, err := recordCoordinatorHandoff(cfg, env, notes, o.Reason)
	if err != nil {
		return err
	}
	if o.JSON {
		return writePrettyJSON(out, res)
	}
	verb := "updated"
	if res.Created {
		verb = "created"
	}
	st := res.Handoff.State
	partB := "none supplied"
	if strings.TrimSpace(res.Handoff.Notes) != "" {
		partB = fmt.Sprintf("%d line(s) of notes", strings.Count(strings.TrimRight(res.Handoff.Notes, "\n"), "\n")+1)
	}
	fmt.Fprintf(out, "Coordinator handoff recorded in %s (%s, revision %d).\n", res.Bead, verb, res.Revision)
	fmt.Fprintf(out, "Record: %s\n", res.RecordPath)
	fmt.Fprintf(out, "Part A: %d waiting on the operator, %d inbox, %d PRs, %d workers, %d schedules skipped, %d leftover worktrees. Part B: %s.\n",
		len(st.NeedsMe), len(st.Inbox), len(st.PRs), len(st.Workers), len(st.Schedules), len(st.Worktrees), partB)
	for _, w := range res.Warnings {
		fmt.Fprintf(out, "warning: %s\n", w)
	}
	fmt.Fprintf(out, "\nNext, as the operator (quartermaster never stops or types into the running coordinator):\n")
	fmt.Fprintf(out, "  1. Exit the old coordinator: %s in its pane\n", res.NextCommands[0])
	fmt.Fprintf(out, "  2. Start the next one:       %s\n", res.NextCommands[1])
	fmt.Fprintf(out, "     Its first prompt tells it to read %s before answering anything.\n", res.Bead)
	return nil
}

// showCoordinatorHandoff prints the latest record, like `shift show`.
func showCoordinatorHandoff(asJSON bool, out io.Writer) error {
	rec, ok, err := loadCoordinatorHandoff()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: none recorded at %s", errCoordinatorHandoff, coordinatorHandoffPath())
	}
	if asJSON {
		return writePrettyJSON(out, rec)
	}
	fmt.Fprintf(out, "%s: %s\n\n", rec.Bead, rec.Title)
	fmt.Fprint(out, renderCoordinatorHandoff(rec, coordinatorHandoffPath()))
	if len(rec.History) > 0 {
		fmt.Fprintf(out, "\n%d earlier revision(s) in the record (--json).\n", len(rec.History))
	}
	if len(rec.NextCommands) == 2 {
		fmt.Fprintf(out, "\nNext: %s in the old coordinator's pane, then `%s`.\n", rec.NextCommands[0], rec.NextCommands[1])
	}
	return nil
}
