package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The board shows every task that isn't closed. Threads (in_progress,
// needs_me, blocked) sit in their Group; open tasks follow, those labelled
// next first, then the backlog.
const (
	sectionNext    = GroupNoAgent + 1
	sectionBacklog = GroupNoAgent + 2
)

func sectionName(g Group) string {
	switch g {
	case sectionNext:
		return "next"
	case sectionBacklog:
		return "backlog"
	}
	return g.String()
}

// boardStatuses are what one task list asks for: every status the board shows.
// bd costs a second or more per call whatever it returns, and calls queue on
// its lock behind every worker's, so the board makes one.
var boardStatuses = []string{StatusOpen, StatusInProgress, StatusNeedsMe, StatusBlocked}

// boardData is what the rows are built from. Tasks come from bd, slowly and
// rarely; agents, ticker state and inbox from herdr and local files, cheaply
// and often.
type boardData struct {
	Tasks   []Task    `json:"beads"`    // compat: phase B (#434)
	TasksAt time.Time `json:"beads_at"` // compat: phase B (#434)
	Agents  []Agent   `json:"-"`
	State   TickerState
	Inbox   []InboxItem
	Snooze  SnoozeState `json:"-"`
	// Backlog are the tasks on notice to expire (backlog.go).
	Backlog map[string]BacklogNotice `json:"-"`
	Native  map[string]rpcVisibility `json:"-"`
	// Layer2 are the questions the delegated background coordinator's own
	// pi raised that wait on the operator (layer2decisions.go).
	Layer2 []layer2Decision `json:"-"`
	// Health is the pinned health strip's verdict (boardhealth.go);
	// Applicable only in delegated mode.
	Health boardHealth `json:"-"`
}

func boardCachePath() string { return filepath.Join(stateDir(), "board.json") }

// loadBoardCache is the tasks the last board saw, for a first paint that
// doesn't wait on bd. A missing or unreadable cache is an empty board.
func loadBoardCache(path string) ([]Task, time.Time) {
	var c boardData
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &c) != nil {
		return nil, time.Time{}
	}
	return c.Tasks, c.TasksAt
}

func saveBoardCache(path string, tasks []Task, at time.Time) error {
	b, err := json.Marshal(boardData{Tasks: tasks, TasksAt: at})
	if err != nil {
		return err
	}
	return writeAtomic(path, b)
}

// sortMode orders rows within a section.
type sortMode int

const (
	sortPriority sortMode = iota // P0 first, then most recently active
	sortRecent                   // most recently active first
	sortOldest                   // least recently active first: what's stuck
)

func (s sortMode) String() string {
	return [...]string{"priority", "recent", "oldest"}[s]
}

// buildRows lays out every task in data as sections of rows, in Group order
// and then next and backlog, each sorted by mode. Empty sections are left out.
func buildRows(cfg Config, data boardData, mode sortMode) []boardRow {
	byName := map[string]Agent{}
	for _, a := range data.Agents {
		if a.Name != "" {
			byName[a.Name] = a
		}
	}
	live := map[string]bool{}
	for _, b := range data.Tasks {
		live[b.ID] = true
	}
	now := time.Now()
	children := openChildCounts(data.Tasks)
	sections := map[Group][]boardRow{}
	for _, b := range data.Tasks {
		if b.Status != StatusOpen && b.Status != StatusInProgress && b.Status != StatusNeedsMe && b.Status != StatusBlocked {
			continue
		}
		th := threadForAtRaw(cfg, data.State, b, byName, now)
		th.Blockers = waitsOn(b, live)
		th.OpenChildren = children[b.ID]
		th = th.derive()
		var r boardRow
		if th.derived().Kind == ThreadQueued || b.Status == StatusOpen && th.derived().Kind == ThreadBlocked {
			r = queuedRow(data.State, th)
		} else {
			r = threadRow(data.State, th)
		}
		if v, ok := data.Native[b.ID]; ok {
			r.native = &v
			r.search += " " + searchText(v.State, v.Activity, v.Current)
		}
		r.aging = taskAging(b, data.Backlog, now)
		if n, ok := backlogExpiringNotice(b, data.Backlog); ok && r.native == nil {
			// On notice: the row says so in words, where the eye already is.
			words := expiryWords(n.ExpiresAt, now)
			if r.line == "" {
				r.line = words
			} else {
				r.line += " · " + words
			}
			r.search += " " + searchText("expiring", words)
		}
		sections[r.group] = append(sections[r.group], r)
	}
	if len(data.Layer2) > 0 {
		sections[GroupNeedsYou] = append(sections[GroupNeedsYou], layer2Row(data.Layer2))
	}
	rows := make([]boardRow, 0, len(data.Tasks)+len(sections))
	for g := GroupNeedsYou; g <= sectionBacklog; g++ {
		list := sections[g]
		if len(list) == 0 {
			continue
		}
		sortRows(list, mode)
		rows = append(rows, boardRow{header: sectionName(g), group: g, count: len(list)})
		rows = append(rows, list...)
	}
	return rows
}

// layer2Row is the one row standing for the questions Layer 2's own pi
// raised: its target in place of a task, blocked at the oldest one not
// orphaned, which A answers like a worker's prompt (workerPrompt,
// answerPromptVia). Orphaned ones are counted, in plain words, with how to
// retire them; a row of nothing but orphans says only that.
func layer2Row(ds []layer2Decision) boardRow {
	var live, orphaned []layer2Decision
	for _, d := range ds {
		if d.Orphaned {
			orphaned = append(orphaned, d)
		} else {
			live = append(live, d)
		}
	}
	var line string
	b := Task{ID: layer2Target, Title: "the background coordinator (Layer 2) asks the operator", Status: StatusNeedsMe, UpdatedAt: ds[0].RaisedAt}
	if len(live) > 0 {
		line = "Layer 2 asks: " + live[0].prompt().Summary()
		if len(live) > 1 {
			line += fmt.Sprintf(" (+%d more)", len(live)-1)
		}
		if len(orphaned) > 0 {
			line += fmt.Sprintf(" · %d orphaned, %s (%s)", len(orphaned), layer2OrphanReason, layer2RetireOrphanedHint)
		}
		b.UpdatedAt = live[0].RaisedAt
	} else {
		b.Title = "the background coordinator (Layer 2) asked, but the session that asked has ended"
		line = fmt.Sprintf("orphaned: %s, %s · %d %s · retire: %s",
			layer2OrphanReason, layer2OrphanMeans, len(orphaned), plural(len(orphaned), "question"), layer2RetireOrphanedHint)
	}
	r := boardRow{task: b, agent: layer2Agent(), group: GroupNeedsYou, line: line, color: groupColor(GroupNeedsYou)}
	r.search = searchText(sectionName(GroupNeedsYou), layer2Target, b.Title, line)
	return r
}

func threadRow(st TickerState, th Thread) boardRow {
	state := th.derived()
	g := state.group()
	line := stateLine(th)
	if snap, ok := st.Threads[th.Task.ID]; ok && (th.Agent == nil || th.Agent.Status != "working") {
		if ql := quotaWaitLine(snap.QuotaResume, time.Now()); ql != "" {
			line = ql
			if th.PR != nil {
				line += fmt.Sprintf(" · PR #%d", th.PR.Number)
			}
		}
	}
	if words := rowLabelWords(th.Task.Labels); len(words) > 0 {
		line += " · " + strings.Join(words, " · ")
	}
	r := boardRow{state: &state, task: th.Task, agent: th.Agent, group: g, line: line, color: groupColor(g), run: runCommand(th),
		prs: linkedPRs(st, th.Task), linear: th.Linear, moves: linearMoves([]Thread{th}), runs: th.Runs}
	if th.Task.Status == StatusNeedsMe && state.Kind == ThreadWaiting && state.Waiting != WaitPrompt {
		run := pendingBoardRun(th.Task.Notes)
		r.run = run.command
		if run.problem != "" {
			r.line = run.problem
		} else if run.question != nil {
			r.line = "needs you · run command · question pending"
		}
	}
	agent, pr := "", ""
	if th.Agent != nil {
		agent = th.Agent.Name + " " + th.Agent.Status
	}
	if th.PR != nil {
		pr = fmt.Sprintf("#%d %s", th.PR.Number, th.PR.URL)
	}
	// The filter still matches every label and the profile, even though the
	// row only says the ones that stand out.
	r.search = searchText(sectionName(g), th.Task.ID, th.Task.Title, th.Task.Status, agent, r.line, pr, th.Linear, labelText(th.Task), th.Profile)
	return r
}

// openRow is an open task: what kind it is, what it waits on, and what PR or
// Linear issue its notes already link.
func openRow(cfg Config, st TickerState, b Task, live map[string]bool) boardRow {
	th := threadFor(cfg, st, b, nil)
	th.Blockers = waitsOn(b, live)
	return queuedRow(st, th.derive())
}

func queuedRow(st TickerState, th Thread) boardRow {
	b, state := th.Task, th.derived()
	g, color := state.group(), ansiDim
	if g == sectionNext {
		color = ansiCyan
	} else if g == GroupBlocked {
		color = groupColor(g)
	}
	var parts []string
	if b.Type != "" && b.Type != "task" {
		parts = append(parts, b.Type)
	}
	if len(state.Blockers) > 0 {
		parts = append(parts, "waits on "+strings.Join(state.Blockers, ", "))
	}
	var prs []PR
	if _, hasPR := st.PRs[b.ID]; hasPR || len(st.MergedPRs[b.ID]) > 0 || b.Notes != "" {
		prs = linkedPRs(st, b)
	}
	if state.PR != nil {
		parts = append(parts, fmt.Sprintf("PR #%d", state.PR.Number))
	}
	key := th.Linear
	if key != "" {
		parts = append(parts, key)
	}
	parts = append(parts, rowLabelWords(b.Labels)...)
	if len(parts) == 0 {
		parts = append(parts, "not started")
	}
	line := strings.Join(parts, " · ")
	var urls []string
	for _, pr := range prs {
		urls = append(urls, pr.URL)
	}
	return boardRow{state: &state, task: b, agent: th.Agent, group: g, line: line, color: color, prs: prs, linear: key,
		search: searchText(sectionName(g), b.ID, b.Title, b.Status, line, strings.Join(urls, " "), labelText(b), th.Profile, b.Type)}
}

// waitsOn is the tasks b's "blocks" dependencies name that aren't closed yet:
// what keeps it out of bd ready. A dependency outside live is closed.
func waitsOn(b Task, live map[string]bool) []string {
	var out []string
	for _, d := range b.Dependencies {
		if d.Type == "blocks" && live[d.DependsOn] {
			out = append(out, d.DependsOn)
		}
	}
	return out
}

func labelText(b Task) string { return strings.Join(b.Labels, " ") }

func sortRows(rows []boardRow, mode sortMode) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].task, rows[j].task
		switch mode {
		case sortPriority:
			if a.Priority != b.Priority {
				return a.Priority < b.Priority
			}
			if !a.UpdatedAt.Equal(b.UpdatedAt) {
				return a.UpdatedAt.After(b.UpdatedAt)
			}
		case sortRecent:
			if !a.UpdatedAt.Equal(b.UpdatedAt) {
				return a.UpdatedAt.After(b.UpdatedAt)
			}
		case sortOldest:
			if !a.UpdatedAt.Equal(b.UpdatedAt) {
				return a.UpdatedAt.Before(b.UpdatedAt)
			}
		}
		return a.ID < b.ID
	})
}

// age is a column-width age: 45s, 12m, 5h, 3d, 6w; "" for a zero time.
func age(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dw", int(d.Hours()/24/7))
	}
}

// boardCounts is the title bar's tally: open tasks and how many need the user.
func boardCounts(rows []boardRow) (total, needsYou int) {
	for _, r := range rows {
		if r.header != "" {
			continue
		}
		total++
		if r.group == GroupNeedsYou {
			needsYou++
		}
	}
	return total, needsYou
}
