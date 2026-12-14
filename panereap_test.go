package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func reapAgent(name, status string, focused bool) Agent {
	return Agent{Name: name, Status: status, PaneID: "w1:p-" + name, Focused: focused}
}

func TestPlanPaneReapsGraceFocusedAndWorking(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	old := now.Add(-paneReapGrace - time.Minute)
	marks := map[string]paneReapMark{
		"task-done":    {Since: old, Reason: "closed"},
		"task-grace":   {Since: now.Add(-time.Minute), Reason: "closed"},
		"task-focused": {Since: old, Reason: "merged"},
		"task-working": {Since: old, Reason: "role done"},
		"task-blocked": {Since: old, Reason: "closed"},
		"task-gone":    {Since: old, Reason: "closed"},
		"task-unseen":  {Since: now.Add(-time.Minute), Reason: "closed"},
		"task-rpc":     {Since: old, Reason: "closed"},
	}
	rpcAgent := reapAgent("task-rpc", "done", false)
	rpcAgent.Backend = rpcBackend
	agents := map[string]Agent{
		"task-done":    reapAgent("task-done", "done", false),
		"task-grace":   reapAgent("task-grace", "idle", false),
		"task-focused": reapAgent("task-focused", "done", true),
		"task-working": reapAgent("task-working", "working", false),
		"task-blocked": reapAgent("task-blocked", "blocked", false),
		"task-rpc":     rpcAgent,
		"coordinator":  reapAgent("coordinator", "done", false),
	}
	marks["coordinator-bead"] = paneReapMark{Since: old, Reason: "closed"}
	agents["coordinator-bead"] = reapAgent("coordinator-bead", "done", false)

	actions, keep := planPaneReaps(marks, agents, map[string]bool{"coordinator-bead": true}, true, now, paneReapGrace)

	if len(actions) != 1 || actions[0].Bead != "task-done" || actions[0].Pane != "w1:p-task-done" {
		t.Fatalf("actions = %+v, want only task-done after grace", actions)
	}
	for _, kept := range []string{"task-grace", "task-focused", "task-working", "task-blocked", "task-unseen"} {
		if _, ok := keep[kept]; !ok {
			t.Errorf("keep missing %s (grace, focused and busy panes must survive): %+v", kept, keep)
		}
	}
	for _, dropped := range []string{"task-done", "task-gone", "task-rpc", "coordinator-bead"} {
		if _, ok := keep[dropped]; ok {
			t.Errorf("keep still holds %s: %+v", dropped, keep)
		}
	}
}

func TestClosedReapMarkReasons(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	closedAt := now.Add(-time.Hour)

	rev := Bead{ID: "task-rev", Status: StatusClosed, ClosedAt: closedAt, Labels: []string{"role:reviewer"}}
	if mark, ok := closedReapMark(rev, Snapshot{}, now); !ok || mark.Reason != "role done" || !mark.Since.Equal(now) {
		t.Errorf("reviewer mark = %+v, %v; want role done with grace from first observation, not the old ClosedAt", mark, ok)
	}
	ver := Bead{ID: "task-ver", Status: StatusClosed, Labels: []string{"role:verifier"}}
	if mark, ok := closedReapMark(ver, Snapshot{}, now); !ok || mark.Reason != "role done" || !mark.Since.Equal(now) {
		t.Errorf("verifier mark = %+v, %v; want role done since now (no ClosedAt)", mark, ok)
	}
	impl := Bead{ID: "task-impl", Status: StatusClosed, ClosedAt: closedAt}
	if mark, ok := closedReapMark(impl, Snapshot{PRState: "MERGED"}, now); !ok || mark.Reason != "merged" {
		t.Errorf("merged mark = %+v, %v; want merged", mark, ok)
	}
	if _, ok := closedReapMark(Bead{ID: "task-open", Status: StatusInProgress}, Snapshot{}, now); ok {
		t.Error("open bead got a reap mark")
	}
}

func TestMergedReapMarkFromThread(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	mergedAt := now.Add(-2 * time.Hour)
	th := thread(bead(StatusInProgress), agent("done", 1), nil)
	th.Merged = []PR{{Number: 7, State: "MERGED", MergedAt: mergedAt}}
	if mark, ok := mergedReapMark(th, now); !ok || mark.Reason != "merged" || !mark.Since.Equal(now) {
		t.Errorf("merged mark = %+v, %v; want merged with grace from first observation, not the old MergedAt", mark, ok)
	}
	if _, ok := mergedReapMark(thread(bead(StatusInProgress), agent("working", 1), openPR()), now); ok {
		t.Error("open PR thread got a merged reap mark")
	}
	// An earlier PR merged behind a still-open picked PR: the worker is
	// mid-delivery and its pane must survive idle gaps between turns.
	behind := thread(bead(StatusInProgress), agent("idle", 1), openPR())
	behind.Merged = []PR{{Number: 3, State: "MERGED", MergedAt: mergedAt}}
	if _, ok := mergedReapMark(behind, now); ok {
		t.Error("merged-behind-open-PR thread got a reap mark; its live pane would close between turns")
	}
	// Open children still to deliver likewise keep the pane.
	parent := th
	parent.OpenChildren = 2
	parent.state = nil
	if _, ok := mergedReapMark(parent, now); ok {
		t.Error("thread with open children got a merged reap mark")
	}
	rolling := th
	rolling.Bead.Labels = []string{LabelRollingOut}
	rolling.state = nil // re-derive with the rolling-out facet
	if _, ok := mergedReapMark(rolling, now); ok {
		t.Error("rolling-out thread got a merged reap mark; its idle pane must survive between rollout steps")
	}
}

func observeAgents(agents map[string]Agent) func() ([]Agent, bool, error) {
	return func() ([]Agent, bool, error) {
		var out []Agent
		for _, a := range agents {
			out = append(out, a)
		}
		return out, true, nil
	}
}

func TestReapPanesClosesOnlyReleasedPane(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var closed []string
	agents := map[string]Agent{
		"task-done": reapAgent("task-done", "done", false),
		"task-live": reapAgent("task-live", "working", false),
	}
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: Config{CoordinatorName: "coordinator"},
		paneReapClose: func(host, pane string) error {
			closed = append(closed, pane)
			return nil
		},
		paneReapObserve: observeAgents(agents),
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{
		"task-done": {Since: now.Add(-time.Hour), Reason: "closed"},
		"task-live": {Since: now.Add(-time.Hour), Reason: "merged"},
	}}
	// task-live is back in the active threads with an open PR: its stale
	// merged mark must clear so its pane is never reaped.
	live := thread(Bead{ID: "task-live", Title: "Live", Status: StatusInProgress}, agent("working", 1), openPR())
	tk.reapPanes(st, []Thread{live}, agents, true, nil, now)

	if len(closed) != 1 || closed[0] != "w1:p-task-done" {
		t.Fatalf("closed = %v, want only the finished pane (closing touches no worktree or log files)", closed)
	}
	if len(st.PaneReaps) != 0 {
		t.Errorf("marks left = %+v, want reaped mark dropped and live mark cleared", st.PaneReaps)
	}
}

func TestReapPanesRetriesFailedClose(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{"task-done": reapAgent("task-done", "done", false)}
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: Config{CoordinatorName: "coordinator"},
		paneReapClose: func(host, pane string) error {
			return io.ErrClosedPipe
		},
		paneReapObserve: observeAgents(agents),
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{
		"task-done": {Since: now.Add(-time.Hour), Reason: "role done"},
	}}
	tk.reapPanes(st, nil, agents, true, nil, now)
	mark, ok := st.PaneReaps["task-done"]
	if !ok || mark.Reason != "role done" {
		t.Fatalf("failed close lost its mark: %+v", st.PaneReaps)
	}
}

func TestPlanPaneReapsUnknownStatusAndReplacement(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	old := now.Add(-paneReapGrace - time.Minute)
	replacement := reapAgent("task-replaced", "done", false)
	replacement.PaneID = "w2:p-new"
	marks := map[string]paneReapMark{
		"task-unknown":  {Since: old, Reason: "closed"},
		"task-empty":    {Since: old, Reason: "closed"},
		"task-waiting":  {Since: old, Reason: "merged"},
		"task-replaced": {Since: old, Reason: "closed", Pane: "w1:p-old", Host: ""},
		"task-unseen":   {Since: old, Reason: "closed"},
	}
	agents := map[string]Agent{
		"task-unknown":  reapAgent("task-unknown", "unknown", false),
		"task-empty":    reapAgent("task-empty", "", false),
		"task-waiting":  reapAgent("task-waiting", "waiting", false),
		"task-replaced": replacement,
	}

	actions, keep := planPaneReaps(marks, agents, nil, false, now, paneReapGrace)
	if len(actions) != 0 {
		t.Fatalf("actions = %+v, want none: unknown status is not finished and a replacement pane has not earned the grace", actions)
	}
	for _, id := range []string{"task-unknown", "task-empty", "task-waiting", "task-replaced", "task-unseen"} {
		if _, ok := keep[id]; !ok {
			t.Errorf("keep missing %s: %+v", id, keep)
		}
	}
	if m := keep["task-replaced"]; m.Pane != "w2:p-new" || !m.Since.Equal(now) {
		t.Errorf("replacement mark = %+v, want grace restarted now on the new pane", m)
	}
	// The same unseen pane on a complete listing past the grace is gone.
	if _, keep := planPaneReaps(marks, agents, nil, true, now, paneReapGrace); keep["task-unseen"].Since != (time.Time{}) {
		t.Errorf("complete listing past grace kept the unseen mark: %+v", keep["task-unseen"])
	}
}

func TestMergedReapMarkSkipsHumanWait(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	th := thread(bead(StatusNeedsMe), agent("idle", 1), nil)
	th.Merged = []PR{{Number: 7, State: "MERGED", MergedAt: now.Add(-time.Hour)}}
	if _, ok := mergedReapMark(th, now); ok {
		t.Error("needs_me thread with a merged PR got a reap mark; it is waiting on a human, not finished")
	}
}

func TestReapGuardUsesFreshState(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	snapshot := map[string]Agent{"task-done": reapAgent("task-done", "done", false)}
	cases := map[string]func() ([]Agent, bool, error){
		"focused since snapshot": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "done", true)}, true, nil
		},
		"working since snapshot": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "working", false)}, true, nil
		},
		"unknown since snapshot": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "unknown", false)}, true, nil
		},
		"different pane": func() ([]Agent, bool, error) {
			a := reapAgent("task-done", "done", false)
			a.PaneID = "w9:p-other"
			return []Agent{a}, true, nil
		},
		"incomplete listing": func() ([]Agent, bool, error) {
			return []Agent{reapAgent("task-done", "done", false)}, false, nil
		},
		"listing error": func() ([]Agent, bool, error) {
			return nil, false, io.ErrClosedPipe
		},
		"agent missing": func() ([]Agent, bool, error) { return nil, true, nil },
	}
	for name, observe := range cases {
		t.Run(name, func(t *testing.T) {
			var closed []string
			tk := Ticker{
				log:             log.New(io.Discard, "", 0),
				cfg:             Config{CoordinatorName: "coordinator"},
				paneReapClose:   func(host, pane string) error { closed = append(closed, pane); return nil },
				paneReapObserve: observe,
			}
			st := &TickerState{PaneReaps: map[string]paneReapMark{
				"task-done": {Since: now.Add(-time.Hour), Reason: "closed"},
			}}
			tk.reapPanes(st, nil, snapshot, true, nil, now)
			if len(closed) != 0 {
				t.Fatalf("closed = %v, want no close when fresh state does not prove the same pane finished", closed)
			}
			if _, ok := st.PaneReaps["task-done"]; !ok {
				t.Fatalf("mark dropped after a refused close: %+v", st.PaneReaps)
			}
		})
	}
}

func TestReapPanesPromptedThreadKeepsPane(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{"task-done": reapAgent("task-done", "done", false)}
	var closed []string
	tk := Ticker{
		log:             log.New(io.Discard, "", 0),
		cfg:             Config{CoordinatorName: "coordinator"},
		paneReapClose:   func(host, pane string) error { closed = append(closed, pane); return nil },
		paneReapObserve: observeAgents(agents),
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{}}
	th := thread(Bead{ID: "task-done", Title: "Done", Status: StatusInProgress}, agent("done", 1), nil)
	th.Merged = []PR{{Number: 7, State: "MERGED", MergedAt: now.Add(-2 * time.Hour)}}
	// The ticker prompted this thread earlier in the same pass: a new
	// turn is starting in its pane, so no mark may form at all.
	tk.reapPanes(st, []Thread{th}, agents, true, map[string]bool{"task-done": true}, now)
	if len(closed) != 0 || len(st.PaneReaps) != 0 {
		t.Fatalf("closed = %v marks = %+v, want a prompted thread left fully alone", closed, st.PaneReaps)
	}
}

func TestMergedReapMarkSkipsClosedUnmergedPickedPR(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	th := thread(bead(StatusInProgress), agent("idle", 1), &PR{Number: 9, State: "CLOSED"})
	th.Merged = []PR{{Number: 3, State: "MERGED", MergedAt: now.Add(-2 * time.Hour)}}
	if _, ok := mergedReapMark(th, now); ok {
		t.Fatal("thread with a CLOSED unmerged picked PR behind an earlier merged PR must not get a merged reap mark")
	}
}

func TestLeftActiveDoesNotAutoResolveDuringReapGrace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		focused bool
	}{
		{"idle pane waits out reap grace", false},
		{"focused pane never resolves out from under operator", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fakeTools(t)
			t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Do it","status":"closed"}]`)
			t.Setenv("FAKE_WORKTREES", `[{"branch":"tj/b-1-do-it","path":"/wt/b-1","is_linked_worktree":true,"open_workspace_id":"w7"}]`)
			tk := Ticker{cfg: hostsConfig(), herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
			st := TickerState{Threads: map[string]Snapshot{"b-1": {PRNumber: 7, PRState: "MERGED"}}}
			agents := map[string]Agent{"b-1": reapAgent("b-1", "idle", tc.focused)}

			tk.leftActive(&st, "b-1", st.Threads["b-1"], agents, t0)

			lines := logLines(t, dir, "herdr")
			for _, l := range lines {
				if strings.HasPrefix(l, "worktree remove") {
					t.Fatalf("leftActive unexpectedly removed worktree during reap grace: %v", lines)
				}
			}
			items, err := readInbox()
			if err != nil || len(items) != 1 || items[0].Kind != "closed" {
				t.Fatalf("inbox = %+v, %v", items, err)
			}
			if !strings.Contains(items[0].Summary, "its pane closes after the reap grace") {
				t.Fatalf("summary = %q, want reap-grace notice", items[0].Summary)
			}
			if _, ok := st.PaneReaps["b-1"]; !ok {
				t.Fatalf("expected closed reap mark for b-1, got %+v", st.PaneReaps)
			}
		})
	}
}

func TestIdleTTLReapingAndProtections(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// Create on-disk session transcripts (Pi, Claude, Codex, Muse) to verify
	// pane reaping NEVER deletes or modifies transcripts on disk.
	sessionRoot := t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", sessionRoot)
	transcripts := map[string]string{
		filepath.Join(sessionRoot, "slug", "2026-12-11T10-00-00-000Z_task-needs.jsonl"): `{"type":"message","id":"m1","message":{"role":"assistant","stopReason":"stop"}}` + "\n",
		filepath.Join(sessionRoot, "claude", "task-blocked.jsonl"):                      `{"session":"claude-blocked"}` + "\n",
		filepath.Join(sessionRoot, "codex", "task-done.jsonl"):                          `{"session":"codex-done"}` + "\n",
	}
	for p, body := range transcripts {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	makeAgent := func(name, status string, seq int64, focused bool) Agent {
		a := reapAgent(name, status, focused)
		a.Seq = seq
		return a
	}

	rpcA := makeAgent("task-rpc", "idle", 1, false)
	rpcA.Backend = rpcBackend

	agents := map[string]Agent{
		"task-needs":         makeAgent("task-needs", "idle", 10, false),
		"task-blocked":       makeAgent("task-blocked", "idle", 11, false),
		"task-done":          makeAgent("task-done", "done", 12, false),
		"task-open":          makeAgent("task-open", "idle", 13, false),
		"task-working":       makeAgent("task-working", "working", 14, false),
		"task-prompt":        makeAgent("task-prompt", "blocked", 15, false),
		"task-liveask":       makeAgent("task-liveask", "idle", 16, false),
		"task-focused":       makeAgent("task-focused", "idle", 17, false),
		"task-pending":       makeAgent("task-pending", "idle", 18, false),
		"task-rollout":       makeAgent("task-rollout", "idle", 19, false),
		"task-rpc":           rpcA,
		"quartermaster":      makeAgent("quartermaster", "idle", 1, false),
		"quartermaster-desk": makeAgent("quartermaster-desk", "idle", 1, false),
		"quartermaster-exec": makeAgent("quartermaster-exec", "idle", 1, false),
	}
	aFocused := agents["task-focused"]
	aFocused.Focused = true
	agents["task-focused"] = aFocused

	mkThread := func(id, status string, labels []string, runs []Run) Thread {
		a := agents[id]
		return Thread{
			Bead:  Bead{ID: id, Title: id, Status: status, Labels: labels},
			Agent: &a,
			Runs:  runs,
		}.derive()
	}

	threads := []Thread{
		mkThread("task-needs", StatusNeedsMe, nil, nil),
		mkThread("task-blocked", StatusBlocked, nil, nil),
		mkThread("task-done", StatusInProgress, nil, nil),
		mkThread("task-working", StatusInProgress, nil, nil),
		mkThread("task-prompt", StatusNeedsMe, nil, nil),
		mkThread("task-liveask", StatusNeedsMe, nil, nil),
		mkThread("task-focused", StatusNeedsMe, nil, nil),
		mkThread("task-pending", StatusInProgress, nil, nil),
		mkThread("task-rollout", StatusInProgress, []string{LabelRollingOut}, []Run{{Workflow: "deploy", Status: "in_progress"}}),
		mkThread("task-rpc", StatusNeedsMe, nil, nil),
	}
	allBeads := make([]Bead, 0, len(threads)+1)
	for _, th := range threads {
		allBeads = append(allBeads, th.Bead)
	}
	allBeads = append(allBeads, Bead{ID: "task-open", Title: "Open idle", Status: StatusOpen})

	var closed []string
	cfg := defaultConfig()
	cfg.Reaper.IdleTTL = "30m"
	cfg.Reaper.FinishedGrace = "10m"
	cfg.CoordinatorName = "quartermaster"

	liveAskMap := map[string]bool{"task-liveask": true}
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: cfg,
		paneReapEnv: &paneReapEnv{
			observe: observeAgents(agents),
			closePane: func(host, pane string) error {
				closed = append(closed, pane)
				return nil
			},
			hasLiveAsk: func(a *Agent) bool { return a != nil && liveAskMap[a.Name] },
			selfPaneID: func() string { return "" },
		},
	}

	st := &TickerState{
		Threads: map[string]Snapshot{
			"task-pending": {Pending: []string{"CI checks failed"}},
		},
		// Even if protected panes were forcibly injected into PaneReaps with old timestamps, they must NEVER close.
		PaneReaps: map[string]paneReapMark{
			"quartermaster":      {Since: now.Add(-2 * time.Hour), Reason: "idle", Class: paneReapClassIdle},
			"quartermaster-desk": {Since: now.Add(-2 * time.Hour), Reason: "idle", Class: paneReapClassIdle},
			"quartermaster-exec": {Since: now.Add(-2 * time.Hour), Reason: "closed", Class: paneReapClassFinished},
		},
	}

	// Pass 1 at t0: marks idle-eligible panes, closes nothing yet.
	tk.reapPanesWithAll(st, threads, allBeads, true, agents, true, nil, now)
	if len(closed) != 0 {
		t.Fatalf("pass 1 closed panes before idle_ttl elapsed: %v", closed)
	}
	for _, wantMarked := range []string{"task-needs", "task-blocked", "task-done", "task-open"} {
		m, ok := st.PaneReaps[wantMarked]
		if !ok || !m.isIdle() {
			t.Errorf("pass 1 missing idle mark for %s: %+v", wantMarked, st.PaneReaps)
		}
	}
	for _, forbidden := range []string{"task-working", "task-prompt", "task-liveask", "task-focused", "task-pending", "task-rollout", "task-rpc", "quartermaster", "quartermaster-desk", "quartermaster-exec"} {
		if _, ok := st.PaneReaps[forbidden]; ok {
			t.Errorf("pass 1 unexpectedly kept/marked %s: %+v", forbidden, st.PaneReaps[forbidden])
		}
	}

	// Pass 2 at t0+20m: still within 30m idle_ttl; bump task-open Seq to prove activity resets its clock.
	t2 := now.Add(20 * time.Minute)
	openA := agents["task-open"]
	openA.Seq = 99
	agents["task-open"] = openA
	tk.reapPanesWithAll(st, threads, allBeads, true, agents, true, nil, t2)
	if len(closed) != 0 {
		t.Fatalf("pass 2 (20m < 30m) closed panes early: %v", closed)
	}
	if !st.PaneReaps["task-open"].Since.Equal(t2) {
		t.Fatalf("task-open Seq bump did not reset idle window: got %+v, want Since=%v", st.PaneReaps["task-open"], t2)
	}
	if !st.PaneReaps["task-needs"].Since.Equal(now) {
		t.Fatalf("steady-state pass 2 mutated task-needs Since: got %v, want %v", st.PaneReaps["task-needs"].Since, now)
	}

	// Pass 3 at t0+31m: task-needs, task-blocked, task-done cross 30m idle_ttl and close;
	// task-open (reset at t0+20m) is only 11m idle and must survive; all protected/working/ask panes survive.
	t3 := now.Add(31 * time.Minute)
	tk.reapPanesWithAll(st, threads, allBeads, true, agents, true, nil, t3)
	wantClosed := []string{"w1:p-task-blocked", "w1:p-task-done", "w1:p-task-needs"}
	slices.Sort(closed)
	if !slices.Equal(closed, wantClosed) {
		t.Fatalf("pass 3 closed = %v, want %v", closed, wantClosed)
	}
	if _, ok := st.PaneReaps["task-open"]; !ok {
		t.Fatalf("task-open should remain marked (only 11m since Seq reset): %+v", st.PaneReaps)
	}

	// Verify EVERY on-disk session transcript is 100% preserved byte-for-byte.
	for p, wantBody := range transcripts {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("session transcript %s was lost: %v", p, err)
		}
		if string(got) != wantBody {
			t.Fatalf("session transcript %s content mutated: got %q, want %q", p, string(got), wantBody)
		}
	}
}

func TestIdleTTLGuardsAgainstMidTickSeqChangeAndLiveAsk(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	snapAgent := reapAgent("task-idle", "idle", false)
	snapAgent.Seq = 5
	snapshot := map[string]Agent{"task-idle": snapAgent}

	t.Run("seq advances between snapshot and close", func(t *testing.T) {
		fresh := snapAgent
		fresh.Seq = 6
		var closed []string
		tk := Ticker{
			log: log.New(io.Discard, "", 0),
			cfg: defaultConfig(),
			paneReapEnv: &paneReapEnv{
				observe:    func() ([]Agent, bool, error) { return []Agent{fresh}, true, nil },
				closePane:  func(host, pane string) error { closed = append(closed, pane); return nil },
				selfPaneID: func() string { return "" },
			},
		}
		st := &TickerState{PaneReaps: map[string]paneReapMark{
			"task-idle": {Since: now.Add(-time.Hour), Reason: "idle needs_me", Class: paneReapClassIdle, Pane: snapAgent.PaneID, Seq: 5},
		}}
		tk.reapPanes(st, nil, snapshot, true, nil, now)
		if len(closed) != 0 {
			t.Fatalf("closed = %v, want no close when Seq advanced mid-tick", closed)
		}
	})

	t.Run("live pi ask appears between snapshot and close", func(t *testing.T) {
		var closed []string
		tk := Ticker{
			log: log.New(io.Discard, "", 0),
			cfg: defaultConfig(),
			paneReapEnv: &paneReapEnv{
				observe:    observeAgents(snapshot),
				closePane:  func(host, pane string) error { closed = append(closed, pane); return nil },
				hasLiveAsk: func(a *Agent) bool { return true },
				selfPaneID: func() string { return "" },
			},
		}
		st := &TickerState{PaneReaps: map[string]paneReapMark{
			"task-idle": {Since: now.Add(-time.Hour), Reason: "idle needs_me", Class: paneReapClassIdle, Pane: snapAgent.PaneID, Seq: 5},
		}}
		tk.reapPanes(st, nil, snapshot, true, nil, now)
		if len(closed) != 0 {
			t.Fatalf("closed = %v, want no close when live pi ask is active", closed)
		}
	})
}

func TestIdleTTLCategoryTogglesAndDisabledReaper(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	off := false
	a := reapAgent("task-1", "idle", false)

	cfg := defaultConfig()
	cfg.Reaper.ReapNeedsMe = &off
	if _, ok := idleReapMark(cfg.Reaper, Thread{Bead: Bead{ID: "task-1", Status: StatusNeedsMe}, Agent: &a}.derive(), Snapshot{}, false, now); ok {
		t.Fatal("reap_needs_me=false must suppress idle mark for needs_me")
	}
	cfg = defaultConfig()
	cfg.Reaper.ReapBlocked = &off
	if _, ok := idleReapMark(cfg.Reaper, Thread{Bead: Bead{ID: "task-1", Status: StatusBlocked}, Agent: &a}.derive(), Snapshot{}, false, now); ok {
		t.Fatal("reap_blocked=false must suppress idle mark for blocked")
	}
	cfg = defaultConfig()
	cfg.Reaper.ReapIdle = &off
	if _, ok := idleReapMark(cfg.Reaper, Thread{Bead: Bead{ID: "task-1", Status: StatusInProgress}, Agent: &a}.derive(), Snapshot{}, false, now); ok {
		t.Fatal("reap_idle=false must suppress idle mark for in_progress")
	}
	cfg = defaultConfig()
	cfg.Reaper.IdleTTL = "0s"
	if _, ok := idleReapMark(cfg.Reaper, Thread{Bead: Bead{ID: "task-1", Status: StatusNeedsMe}, Agent: &a}.derive(), Snapshot{}, false, now); ok {
		t.Fatal("idle_ttl=0s must disable idle reaping")
	}

	// enabled=false stops reapPanes completely even for old finished marks.
	cfg = defaultConfig()
	cfg.Reaper.Enabled = &off
	var closed []string
	agents := map[string]Agent{"task-1": a}
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: cfg,
		paneReapEnv: &paneReapEnv{
			observe:   observeAgents(agents),
			closePane: func(host, pane string) error { closed = append(closed, pane); return nil },
		},
	}
	st := &TickerState{PaneReaps: map[string]paneReapMark{
		"task-1": {Since: now.Add(-2 * time.Hour), Reason: "closed", Class: paneReapClassFinished},
	}}
	tk.reapPanes(st, nil, agents, true, nil, now)
	if len(closed) != 0 {
		t.Fatalf("enabled=false closed panes: %v", closed)
	}
}

func TestReapPanesSweepsUntrackedClosedBeadsAndIgnoresManualPanes(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{
		"task-sub-1": reapAgent("task-sub-1", "done", false),
		"notes":      reapAgent("notes", "idle", false), // unrelated manual pane
	}
	listClosedCalls := 0
	var closed []string
	cfg := defaultConfig()
	cfg.Reaper.FinishedGrace = "10m"
	cfg.Reaper.SidecarInterval = "5m"

	tk := Ticker{
		log:      log.New(io.Discard, "", 0),
		cfg:      cfg,
		reapGate: &paneReapGate{},
		paneReapEnv: &paneReapEnv{
			observe: observeAgents(agents),
			closePane: func(host, pane string) error {
				closed = append(closed, pane)
				return nil
			},
			listClosed: func() ([]Bead, error) {
				listClosedCalls++
				return []Bead{
					{ID: "task-sub.1", Title: "Dotted sub-bead", Status: StatusClosed, ClosedAt: now.Add(-time.Hour)},
				}, nil
			},
			selfPaneID: func() string { return "" },
		},
	}
	st := &TickerState{}

	// Pass 1: discovers dotted closed bead task-sub.1 -> agent task-sub-1, caches non-bead "notes".
	tk.reapPanesWithAll(st, nil, []Bead{}, true, agents, true, nil, now)
	if listClosedCalls != 1 {
		t.Fatalf("pass 1 listClosedCalls = %d, want 1", listClosedCalls)
	}
	if _, ok := st.PaneReaps["task-sub.1"]; !ok {
		t.Fatalf("expected closed mark for task-sub.1, got %+v", st.PaneReaps)
	}
	if _, ok := st.PaneReaps["notes"]; ok {
		t.Fatalf("unrelated manual pane 'notes' must never be marked: %+v", st.PaneReaps)
	}

	// Pass 2 (1m later): "notes" is cached as non-bead and task-sub.1 is already marked -> 0 listClosed calls!
	tk.reapPanesWithAll(st, nil, []Bead{}, true, agents, true, nil, now.Add(time.Minute))
	if listClosedCalls != 1 {
		t.Fatalf("pass 2 listClosedCalls = %d, want 1 (throttled for cached manual pane)", listClosedCalls)
	}

	// Pass 3 (11m later): task-sub.1 crosses finished_grace and closes; "notes" survives untouched.
	tk.reapPanesWithAll(st, nil, []Bead{}, true, agents, true, nil, now.Add(11*time.Minute))
	if !slices.Equal(closed, []string{"w1:p-task-sub-1"}) {
		t.Fatalf("closed = %v, want [w1:p-task-sub-1]", closed)
	}
}

func TestReapPanesSupersededReviewAndCouncilHelpers(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{
		"impl-1":  reapAgent("impl-1", "working", false),
		"rev-1":   reapAgent("rev-1", "idle", false),   // superseded round-1 reviewer, still open in threads
		"rev-2":   reapAgent("rev-2", "idle", false),   // active pending round-2 reviewer -> must stay
		"rev-ext": reapAgent("rev-ext", "idle", false), // externally attached non-spawned reviewer -> must stay
		"mem-1":   reapAgent("mem-1", "done", false),   // submitted council member -> superseded
		"mem-2":   reapAgent("mem-2", "idle", false),   // running council member -> must stay
		"chair-1": reapAgent("chair-1", "idle", false), // active council chair -> must stay
	}
	mkTh := func(id string) Thread {
		a := agents[id]
		return Thread{Bead: Bead{ID: id, Status: StatusInProgress}, Agent: &a}.derive()
	}
	threads := []Thread{
		mkTh("impl-1"),
		mkTh("rev-1"), // explicitly present in active threads to prove zero idle/finished oscillation
		mkTh("rev-2"),
		mkTh("rev-ext"),
		mkTh("mem-1"),
		mkTh("mem-2"),
		mkTh("chair-1"),
	}

	var closed []string
	cfg := defaultConfig()
	cfg.Reaper.FinishedGrace = "10m"
	cfg.Reaper.IdleTTL = "2h" // much longer than finished_grace

	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: cfg,
		paneReapEnv: &paneReapEnv{
			observe:   observeAgents(agents),
			closePane: func(host, pane string) error { closed = append(closed, pane); return nil },
			loadReviewLoop: func(id string) (ReviewLoopState, bool, error) {
				if id == "impl-1" {
					return ReviewLoopState{
						Bead:             "impl-1",
						State:            reviewStatePending,
						ReviewerBead:     "rev-2",
						ReviewerSpawned:  true,
						SpawnedReviewers: []string{"rev-1", "rev-2"},
					}, true, nil
				}
				if id == "rev-ext" {
					return ReviewLoopState{
						Bead:            "rev-ext",
						State:           reviewStateApproved,
						ReviewerBead:    "rev-ext",
						ReviewerSpawned: false,
					}, true, nil
				}
				return ReviewLoopState{}, false, nil
			},
			loadCouncil: func(id string) (CouncilState, bool, error) {
				if id == "impl-1" {
					return CouncilState{
						Bead:  "impl-1",
						Phase: councilPhaseFanout,
						Members: []CouncilMemberRun{
							{Role: "a", HelperBead: "mem-1", Status: councilRunSubmitted},
							{Role: "b", HelperBead: "mem-2", Status: councilRunRunning},
						},
						Chair: CouncilChairRun{Role: "chair", HelperBead: "chair-1", Status: councilRunPending},
					}, true, nil
				}
				return CouncilState{}, false, nil
			},
			selfPaneID: func() string { return "" },
		},
	}
	st := &TickerState{}

	// Tick 1 at t0: marks rev-1 and mem-1 as finished superseded helpers.
	tk.reapPanes(st, threads, agents, true, nil, now)
	if len(closed) != 0 {
		t.Fatalf("tick 1 closed early: %v", closed)
	}
	if m := st.PaneReaps["rev-1"]; m.isIdle() || m.Reason != "superseded review" || !m.Since.Equal(now) {
		t.Fatalf("rev-1 mark = %+v, want finished superseded review since %v", m, now)
	}
	if m := st.PaneReaps["mem-1"]; m.isIdle() || m.Reason != "superseded helper" || !m.Since.Equal(now) {
		t.Fatalf("mem-1 mark = %+v, want finished superseded helper since %v", m, now)
	}

	// Tick 2 at t0+5m: rev-1's Since must NOT oscillate/reset!
	tk.reapPanes(st, threads, agents, true, nil, now.Add(5*time.Minute))
	if !st.PaneReaps["rev-1"].Since.Equal(now) {
		t.Fatalf("rev-1 mark oscillated on tick 2: Since=%v, want %v", st.PaneReaps["rev-1"].Since, now)
	}

	// Tick 3 at t0+11m: rev-1 and mem-1 cross finished_grace (10m) and close;
	// active rev-2, external rev-ext, active mem-2, chair-1, and working impl-1 all survive.
	tk.reapPanes(st, threads, agents, true, nil, now.Add(11*time.Minute))
	slices.Sort(closed)
	want := []string{"w1:p-mem-1", "w1:p-rev-1"}
	if !slices.Equal(closed, want) {
		t.Fatalf("closed = %v, want %v", closed, want)
	}
}

func TestReapClosedBeadPanesOnCloseAndResolve(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	t.Run("closes target and spawned helpers while skipping self, working, focused, live-ask, protected, and external reviewer", func(t *testing.T) {
		agents := map[string]Agent{
			"task-close":         reapAgent("task-close", "done", false),
			"task-rev":           reapAgent("task-rev", "idle", false),
			"task-rev-working":   reapAgent("task-rev-working", "working", false),
			"task-rev-focused":   reapAgent("task-rev-focused", "idle", true),
			"task-rev-liveask":   reapAgent("task-rev-liveask", "idle", false),
			"task-rev-self":      reapAgent("task-rev-self", "idle", false),
			"task-council":       reapAgent("task-council", "done", false),
			"task-ext-rev":       reapAgent("task-ext-rev", "idle", false),
			"task-other":         reapAgent("task-other", "idle", false),
			"quartermaster-desk": reapAgent("quartermaster-desk", "idle", false),
			"quartermaster-exec": reapAgent("quartermaster-exec", "idle", false),
		}
		sentinel := filepath.Join(t.TempDir(), antigravityKeyringSentinelName)
		if err := os.WriteFile(sentinel, []byte("timeout"), 0o600); err != nil {
			t.Fatal(err)
		}

		var closed []string
		var killed []int
		env := &paneReapEnv{
			observe:   observeAgents(agents),
			closePane: func(host, pane string) error { closed = append(closed, pane); return nil },
			hasLiveAsk: func(a *Agent) bool {
				return a != nil && a.Name == "task-rev-liveask"
			},
			selfPaneID: func() string { return "w1:p-task-rev-self" },
			loadReviewLoop: func(id string) (ReviewLoopState, bool, error) {
				if id != "task-close" {
					return ReviewLoopState{}, false, nil
				}
				return ReviewLoopState{
					Bead:             "task-close",
					ReviewerBead:     "task-ext-rev",
					ReviewerSpawned:  false, // external: must NOT be closed
					SpawnedReviewers: []string{"task-rev", "task-rev-working", "task-rev-focused", "task-rev-liveask", "task-rev-self"},
				}, true, nil
			},
			loadCouncil: func(id string) (CouncilState, bool, error) {
				if id != "task-close" {
					return CouncilState{}, false, nil
				}
				return CouncilState{
					Bead:    "task-close",
					Phase:   councilPhaseDone,
					Members: []CouncilMemberRun{{Role: "a", HelperBead: "task-council", Status: councilRunSubmitted}},
				}, true, nil
			},
			sidecar: &sidecarReapEnv{
				listSidecars: func(time.Time) ([]agySidecarProc, error) {
					return []agySidecarProc{
						{PID: 5001, PPID: 4001, GeminiDir: "/tmp/acp-home-4001-a", Bead: "task-close", PaneID: "w1:p-task-close", Age: time.Minute},
						{PID: 5002, PPID: 4002, GeminiDir: "/tmp/acp-home-4002-b", Bead: "task-other", PaneID: "w1:p-task-other", Age: 10 * time.Hour},
					}, nil
				},
				verifySidecar: func(act sidecarReapAction) bool { return true },
				terminate:     func(pid int) error { killed = append(killed, pid); return nil },
				pidAlive:      func(pid int) bool { return true },
				sentinelPath:  sentinel,
				selfPID:       9999,
				selfPaneID:    "w1:p-task-rev-self",
			},
		}

		var out bytes.Buffer
		n := reapClosedBeadPanesWithEnv(defaultConfig(), Herdr{}, env, "task-close", now, &out)
		if n != 3 {
			t.Fatalf("reaped count = %d, want 3 (closed=%v, out=%s)", n, closed, out.String())
		}
		slices.Sort(closed)
		wantClosed := []string{"w1:p-task-close", "w1:p-task-council", "w1:p-task-rev"}
		if !slices.Equal(closed, wantClosed) {
			t.Fatalf("closed = %v, want %v", closed, wantClosed)
		}
		if !slices.Equal(killed, []int{5001}) {
			t.Fatalf("killed sidecars = %v, want only scoped [5001] (never unrelated task-other)", killed)
		}
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
			t.Fatalf("expected stale keyring sentinel removed after reaping, err=%v", err)
		}
	})

	t.Run("honors reap_on_close=false", func(t *testing.T) {
		off := false
		cfg := defaultConfig()
		cfg.Reaper.ReapOnClose = &off
		agents := map[string]Agent{"task-close": reapAgent("task-close", "done", false)}
		var closed []string
		env := &paneReapEnv{
			observe:   observeAgents(agents),
			closePane: func(host, pane string) error { closed = append(closed, pane); return nil },
		}
		if n := reapClosedBeadPanesWithEnv(cfg, Herdr{}, env, "task-close", now, nil); n != 0 || len(closed) != 0 {
			t.Fatalf("reap_on_close=false closed %v (%d)", closed, n)
		}
	})
}

func TestReapedPaneResumesWithPreservedSession(t *testing.T) {
	dir := fakeTools(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// Fake pi binary supporting --list-models so piLaunch succeeds offline.
	piBin := filepath.Join(dir, "pi")
	piScript := "#!/bin/sh\nprintf 'provider       model             context  max-out  thinking  images\\nquartermaster  worker-auto       272K     65.5K    yes       yes\\nantigravity    gemini-4-neon     1M       65.5K    yes       yes\\n'\n"
	if err := os.WriteFile(piBin, []byte(piScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Preserve a real Pi session transcript on disk for task-idle.
	sessDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", sessDir)
	sessFile := filepath.Join(sessDir, "--wt-task-idle--", "2026-12-11T10-00-00-000Z_task-idle.jsonl")
	sessBody := `{"type":"session","id":"task-idle","cwd":"/wt/task-idle"}` + "\n" +
		`{"type":"message","id":"m1","message":{"role":"assistant","stopReason":"stop"}}` + "\n"
	if err := os.MkdirAll(filepath.Dir(sessFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessFile, []byte(sessBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Extend fake bd to answer `bd list` with active needs_me bead task-idle,
	// and fake herdr to handle `worktree open` and `pane close`.
	beadJSON := `[{"id":"task-idle","title":"Wait for decision","status":"needs_me","assignee":"pi"}]`
	if err := os.WriteFile(filepath.Join(dir, "bd"), []byte("#!/bin/sh\necho \"$*\" >> \"$LOG/bd.log\"\ncase \"$1\" in list) echo '"+beadJSON+"' ;; show) echo '"+beadJSON+"' ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	herdrScript := `#!/bin/sh
echo "$*" >> "$LOG/herdr.log"
case "$1 $2" in
"agent list") echo "{\"result\":{\"agents\":${FAKE_LOCAL_AGENTS:-[]}}}" ;;
"worktree list") echo "{\"result\":{\"worktrees\":${FAKE_WORKTREES:-[]}}}" ;;
"worktree open") echo '{"result":{"workspace":{"workspace_id":"w8"},"worktree":{"path":"/wt/task-idle"},"root_pane":{"pane_id":"w8:p1"}}}' ;;
*) echo '{"result":{}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(herdrScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := hostsConfig()
	cfg.Reaper.IdleTTL = "30m"
	cfg.Agents = map[string]AgentConfig{"pi": {Args: []string{"--approve", "--model", "antigravity/gemini-4-neon"}}}

	// 1. Worker pane is listed and idle at needs_me.
	t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"task-idle","agent":"pi","agent_status":"idle","pane_id":"w1:p-task-idle","state_change_seq":3,"focused":false,"agent_session":{"agent":"pi","kind":"path","value":"`+sessFile+`"}}]`)
	t.Setenv("FAKE_WORKTREES", `[{"branch":"tj/task-idle-wait-for-decision","path":"/wt/task-idle","is_linked_worktree":true,"open_workspace_id":""}]`)

	h := newHerdr()
	tk := Ticker{
		cfg:   cfg,
		herdr: h,
		log:   log.New(io.Discard, "", 0),
		paneReapEnv: &paneReapEnv{
			selfPaneID: func() string { return "" },
		},
	}
	agentsList, complete, err := h.observedAgents()
	if err != nil || !complete || len(agentsList) != 1 {
		t.Fatalf("observedAgents = %+v, complete=%v, err=%v", agentsList, complete, err)
	}
	agents := map[string]Agent{agentsList[0].Name: agentsList[0]}
	a := agentsList[0]
	th := Thread{Bead: Bead{ID: "task-idle", Title: "Wait for decision", Status: StatusNeedsMe, Assignee: "pi"}, Agent: &a}.derive()
	st := &TickerState{}

	// Mark at t0, reap at t0+31m via real Herdr.PaneClose (fake herdr script).
	tk.reapPanes(st, []Thread{th}, agents, true, nil, now)
	tk.reapPanes(st, []Thread{th}, agents, true, nil, now.Add(31*time.Minute))

	if !hasLine(logLines(t, dir, "herdr"), "pane close w1:p-task-idle") {
		t.Fatalf("expected herdr pane close w1:p-task-idle, got: %v", logLines(t, dir, "herdr"))
	}
	// Session transcript file MUST survive pane reaping untouched.
	gotSess, err := os.ReadFile(sessFile)
	if err != nil || string(gotSess) != sessBody {
		t.Fatalf("session file lost or modified after reap: err=%v body=%q", err, string(gotSess))
	}

	// 2. Pane is now gone; on-demand `quartermaster resume task-idle` reopens the worktree
	//    and resumes pi with `--session-id task-idle` against the preserved session file.
	t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
	lines, err := resume(cfg, h, []string{"task-idle"}, "pi", cfg.operatorName())
	if err != nil {
		t.Fatalf("resume after reap failed: %v (lines=%v)", err, lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "resumed pi on task-idle (w8:p1)") {
		t.Fatalf("resume output = %v, want resumed pi on task-idle (w8:p1)", lines)
	}
	hLines := logLines(t, dir, "herdr")
	if !slices.ContainsFunc(hLines, func(l string) bool {
		return strings.HasPrefix(l, "worktree open ") && strings.Contains(l, "--branch tj/task-idle-wait-for-decision")
	}) {
		t.Fatalf("resume did not reopen preserved worktree: %v", hLines)
	}
	if !slices.ContainsFunc(hLines, func(l string) bool {
		return strings.HasPrefix(l, "agent start task-idle --kind pi --pane w8:p1 ") && strings.Contains(l, "--session-id task-idle")
	}) {
		t.Fatalf("resume did not restart pi with preserved --session-id task-idle: %v", hLines)
	}
	if gotSess2, err := os.ReadFile(sessFile); err != nil || string(gotSess2) != sessBody {
		t.Fatalf("session file missing after resume: err=%v", err)
	}
}

func TestProcAgySidecarParserAndVerify(t *testing.T) {
	procRoot := t.TempDir()
	// Uptime = 40000.00s -> startTicks 1000000 (10000s) => age 30000s (~8h20m).
	if err := os.WriteFile(filepath.Join(procRoot, "uptime"), []byte("40000.00 80000.00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProc := func(pid int, comm string, ppid int, startTicks uint64, cmdline []string, env []string, cwd string) {
		t.Helper()
		pdir := filepath.Join(procRoot, fmt.Sprintf("%d", pid))
		if err := os.MkdirAll(pdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(strings.Join(cmdline, "\x00")+"\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 20 space-separated fields after ") ": state(0) ppid(1) ... starttime(19)
		fields := make([]string, 20)
		for i := range fields {
			fields[i] = "0"
		}
		fields[0] = "S"
		fields[1] = fmt.Sprintf("%d", ppid)
		fields[19] = fmt.Sprintf("%d", startTicks)
		statLine := fmt.Sprintf("%d (%s) %s\n", pid, comm, strings.Join(fields, " "))
		if err := os.WriteFile(filepath.Join(pdir, "stat"), []byte(statLine), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "environ"), []byte(strings.Join(env, "\x00")+"\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		if cwd != "" {
			if err := os.Symlink(cwd, filepath.Join(pdir, "cwd")); err != nil {
				t.Fatal(err)
			}
		}
	}

	wtDir := t.TempDir()
	writeProc(2001, "agy", 1900, 1000000,
		[]string{"/usr/bin/agy", "acp", "--gemini-dir", "/home/u/.pi/agent/antigravity-bridge/acp-homes/acp-home-1900-abc"},
		[]string{"QUARTERMASTER_BEAD=task-1", "QUARTERMASTER_ROLE=implementer", "HERDR_PANE_ID=w1:p1"},
		wtDir,
	)
	writeProc(2002, "agy (v2)", 1, 2000000,
		[]string{"agy", "acp", "--gemini-dir=/home/u/.pi/agent/antigravity-bridge/acp-homes/agy-home-1901-def"},
		[]string{"QUARTERMASTER_BEAD=task-2", "QUARTERMASTER_COORDINATOR_LAYER=exec"},
		wtDir,
	)
	// Non-matching processes: interactive agy, headless verifier, muse acp.
	writeProc(2003, "agy", 1902, 1000000, []string{"agy", "--mode", "auto"}, []string{"QUARTERMASTER_BEAD=task-3"}, wtDir)
	writeProc(2004, "agy", 1903, 1000000, []string{"agy", "-p", "verify"}, []string{"QUARTERMASTER_BEAD=task-4"}, wtDir)
	writeProc(2005, "muse", 1904, 1000000, []string{"muse", "acp", "--gemini-dir", "/tmp/x"}, []string{"QUARTERMASTER_BEAD=task-5"}, wtDir)

	procs, err := readProcAgySidecars(procRoot, os.Getuid())
	if err != nil {
		t.Fatalf("readProcAgySidecars: %v", err)
	}
	if len(procs) != 2 || procs[0].PID != 2001 || procs[1].PID != 2002 {
		t.Fatalf("procs = %+v, want only PIDs 2001 and 2002", procs)
	}
	if procs[0].OwnerPID != 1900 || procs[0].Bead != "task-1" || procs[0].PaneID != "w1:p1" || procs[0].Age != 30000*time.Second || procs[0].Cwd != wtDir {
		t.Fatalf("proc[0] = %+v", procs[0])
	}
	if procs[1].OwnerPID != 1901 || procs[1].PPID != 1 || procs[1].CoordinatorLayer != "exec" {
		t.Fatalf("proc[1] = %+v", procs[1])
	}

	// Verify TOCTOU identity check catches PID reuse / changed StartTicks / changed cmdline.
	act := sidecarReapAction{PID: 2001, Bead: "task-1", GeminiDir: procs[0].GeminiDir, StartTicks: 1000000}
	if !verifyProcAgySidecar(procRoot, os.Getuid(), act) {
		t.Fatal("verifyProcAgySidecar should pass for exact matching process")
	}
	badTicks := act
	badTicks.StartTicks = 999999
	if verifyProcAgySidecar(procRoot, os.Getuid(), badTicks) {
		t.Fatal("verifyProcAgySidecar must reject mismatched StartTicks (PID reuse)")
	}
	badBead := act
	badBead.Bead = "task-other"
	if verifyProcAgySidecar(procRoot, os.Getuid(), badBead) {
		t.Fatal("verifyProcAgySidecar must reject mismatched QUARTERMASTER_BEAD")
	}
}

func TestPlanAndSweepAgySidecarsAndKeyringSentinel(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	coordDir := filepath.Join(t.TempDir(), "coordinator")
	deskDir := filepath.Join(t.TempDir(), "desk")
	wtDir := filepath.Join(t.TempDir(), "wt")

	rpcA := reapAgent("task-rpc", "idle", false)
	rpcA.Backend = rpcBackend
	agents := map[string]Agent{
		"quartermaster":      reapAgent("quartermaster", "idle", false),
		"quartermaster-desk": reapAgent("quartermaster-desk", "idle", false),
		"quartermaster-exec": reapAgent("quartermaster-exec", "idle", false),
		"task-closed":        reapAgent("task-closed", "done", false),
		"task-idle-old":      reapAgent("task-idle-old", "done", false),
		"task-idle-fresh":    reapAgent("task-idle-fresh", "done", false),
		"task-working":       reapAgent("task-working", "working", false),
		"task-focused":       reapAgent("task-focused", "done", true),
		"task-review":        reapAgent("task-review", "idle", false),
		"task-failing":       reapAgent("task-failing", "idle", false),
		"task-rollout":       reapAgent("task-rollout", "idle", false),
		"task-liveask":       reapAgent("task-liveask", "idle", false),
		"task-rpc":           rpcA,
	}

	failPR := openPR()
	failPR.Checks = []Check{{Name: "test", Status: "COMPLETED", Conclusion: "FAILURE"}}
	threads := []Thread{
		thread(Bead{ID: "task-idle-old", Status: StatusNeedsMe}, agent("done", 1), nil),
		thread(Bead{ID: "task-idle-fresh", Status: StatusNeedsMe}, agent("done", 1), nil),
		thread(Bead{ID: "task-working", Status: StatusInProgress}, agent("working", 1), nil),
		thread(Bead{ID: "task-focused", Status: StatusNeedsMe}, agent("done", 1), nil),
		thread(Bead{ID: "task-review", Status: StatusInProgress}, agent("idle", 1), openPR()),
		thread(Bead{ID: "task-failing", Status: StatusInProgress}, agent("idle", 1), failPR),
		thread(Bead{ID: "task-rollout", Status: StatusInProgress, Labels: []string{LabelRollingOut}}, agent("idle", 1), nil),
		thread(Bead{ID: "task-liveask", Status: StatusNeedsMe}, agent("idle", 1), nil),
	}

	procs := []agySidecarProc{
		// Eligible: orphaned (dead owner PID), closed bead, just-reaped pane, detached past grace, long-idle >6h.
		{PID: 101, PPID: 9001, OwnerPID: 9001, GeminiDir: "/h/acp-home-9001-a", Bead: "task-orphan", Age: 2 * time.Minute, Cwd: wtDir},
		{PID: 102, PPID: 9002, OwnerPID: 9002, GeminiDir: "/h/acp-home-9002-b", Bead: "task-closed", PaneID: "w1:p-task-closed", Age: 20 * time.Minute, Cwd: wtDir},
		{PID: 103, PPID: 9003, OwnerPID: 9003, GeminiDir: "/h/acp-home-9003-c", Bead: "task-just-reaped", Age: time.Minute, Cwd: wtDir},
		{PID: 104, PPID: 9004, OwnerPID: 9004, GeminiDir: "/h/acp-home-9004-d", Bead: "task-detached", Age: 15 * time.Minute, Cwd: wtDir},
		{PID: 105, PPID: 9005, OwnerPID: 9005, GeminiDir: "/h/acp-home-9005-e", Bead: "task-idle-old", PaneID: "w1:p-task-idle-old", Age: 7 * time.Hour, Cwd: wtDir},
		// Strictly protected: coordinator, desk, exec, interactive/non-QM, self PID/pane, active workers.
		{PID: 201, PPID: 8001, OwnerPID: 8001, GeminiDir: "/h/acp-home-8001-a", Bead: "", Age: 10 * time.Hour, Cwd: coordDir},
		{PID: 202, PPID: 8002, OwnerPID: 8002, GeminiDir: "/h/acp-home-8002-b", Bead: "", PaneID: "w1:p-quartermaster-desk", Age: 10 * time.Hour, Cwd: deskDir},
		{PID: 203, PPID: 8003, OwnerPID: 8003, GeminiDir: "/h/acp-home-8003-c", Bead: "task-exec", CoordinatorLayer: "exec", Age: 10 * time.Hour, Cwd: coordDir},
		{PID: 204, PPID: 8004, OwnerPID: 8004, GeminiDir: "/h/acp-home-8004-d", Bead: "task-self-cwd", Age: 10 * time.Hour, Cwd: deskDir},
		{PID: 205, PPID: 8005, OwnerPID: 8005, GeminiDir: "/h/acp-home-8005-e", Bead: "task-idle-fresh", PaneID: "w1:p-task-idle-fresh", Age: 2 * time.Hour, Cwd: wtDir},
		{PID: 206, PPID: 8006, OwnerPID: 8006, GeminiDir: "/h/acp-home-8006-f", Bead: "task-working", PaneID: "w1:p-task-working", Age: 10 * time.Hour, Cwd: wtDir},
		{PID: 207, PPID: 8007, OwnerPID: 8007, GeminiDir: "/h/acp-home-8007-g", Bead: "task-focused", PaneID: "w1:p-task-focused", Age: 10 * time.Hour, Cwd: wtDir},
		{PID: 208, PPID: 8008, OwnerPID: 8008, GeminiDir: "/h/acp-home-8008-h", Bead: "task-review", PaneID: "w1:p-task-review", Age: 10 * time.Hour, Cwd: wtDir},
		{PID: 209, PPID: 8009, OwnerPID: 8009, GeminiDir: "/h/acp-home-8009-i", Bead: "task-failing", PaneID: "w1:p-task-failing", Age: 10 * time.Hour, Cwd: wtDir},
		{PID: 210, PPID: 8010, OwnerPID: 8010, GeminiDir: "/h/acp-home-8010-j", Bead: "task-rollout", PaneID: "w1:p-task-rollout", Age: 10 * time.Hour, Cwd: wtDir},
		{PID: 211, PPID: 8011, OwnerPID: 8011, GeminiDir: "/h/acp-home-8011-k", Bead: "task-liveask", PaneID: "w1:p-task-liveask", Age: 10 * time.Hour, Cwd: wtDir},
		{PID: 212, PPID: 8012, OwnerPID: 8012, GeminiDir: "/h/acp-home-8012-l", Bead: "task-rpc", PaneID: "w1:p-task-rpc", Age: 10 * time.Hour, Cwd: wtDir},
		{PID: 213, PPID: 8013, OwnerPID: 8013, GeminiDir: "/h/acp-home-8013-m", Bead: "task-self-pane", PaneID: "w1:p-self", Age: 10 * time.Hour, Cwd: wtDir},
	}

	acts := planSidecarReaps(sidecarPlanInput{
		Procs:   procs,
		Threads: threads,
		Snapshots: map[string]Snapshot{
			"task-idle-old":   {AgentStatus: "done", ReadySince: now.Add(-7 * time.Hour)},
			"task-idle-fresh": {AgentStatus: "done", ReadySince: now.Add(-2 * time.Hour)},
			"task-review":     {AgentStatus: "idle", ReadySince: now.Add(-10 * time.Hour)},
			"task-failing":    {AgentStatus: "idle", ReadySince: now.Add(-10 * time.Hour)},
			"task-rollout":    {AgentStatus: "idle", ReadySince: now.Add(-10 * time.Hour)},
			"task-liveask":    {AgentStatus: "idle", ReadySince: now.Add(-10 * time.Hour)},
		},
		Agents:         agents,
		AgentsComplete: true,
		Protected:      reaperProtectedAgents(defaultConfig()),
		ClosedBeads:    map[string]bool{"task-closed": true},
		JustReaped:     map[string]bool{"task-just-reaped": true},
		HasLiveAsk:     func(a *Agent) bool { return a != nil && a.Name == "task-liveask" },
		PIDAlive:       func(pid int) bool { return pid != 9001 },
		SelfPID:        9999,
		SelfPaneID:     "w1:p-self",
		ProtectedDirs:  []string{coordDir, deskDir},
		FinishedGrace:  10 * time.Minute,
		SidecarTTL:     6 * time.Hour,
		Now:            now,
	})
	var gotPIDs []int
	for _, a := range acts {
		gotPIDs = append(gotPIDs, a.PID)
	}
	wantPIDs := []int{101, 102, 103, 104, 105}
	if !slices.Equal(gotPIDs, wantPIDs) {
		t.Fatalf("planned sidecar PIDs = %v, want %v (actions=%+v)", gotPIDs, wantPIDs, acts)
	}

	// Incomplete listing fails closed for closed-bead (non-justReaped) sidecars.
	incompleteActs := planSidecarReaps(sidecarPlanInput{
		Procs:          []agySidecarProc{{PID: 102, PPID: 9002, OwnerPID: 9002, GeminiDir: "/h/acp-home-9002-b", Bead: "task-closed", Age: 20 * time.Minute}},
		Agents:         map[string]Agent{},
		AgentsComplete: false,
		Protected:      reaperProtectedAgents(defaultConfig()),
		ClosedBeads:    map[string]bool{"task-closed": true},
		PIDAlive:       func(int) bool { return true },
		FinishedGrace:  10 * time.Minute,
		SidecarTTL:     6 * time.Hour,
		Now:            now,
	})
	if len(incompleteActs) != 0 {
		t.Fatalf("incomplete listing must fail closed for closed-bead sidecars: %+v", incompleteActs)
	}

	// Keyring sentinel cleanup: fresh kept when force=false, stale removed, symlink refused fail-closed.
	cacheDir := t.TempDir()
	sentinel := filepath.Join(cacheDir, antigravityKeyringSentinelName)
	if err := os.WriteFile(sentinel, []byte("keyring timeout"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sentinel, now.Add(-2*time.Minute), now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if cleared, err := cleanStaleKeyringSentinel(sentinel, false, 10*time.Minute, now); err != nil || cleared {
		t.Fatalf("fresh sentinel should survive without force: cleared=%v err=%v", cleared, err)
	}
	if err := os.Chtimes(sentinel, now.Add(-15*time.Minute), now.Add(-15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if cleared, err := cleanStaleKeyringSentinel(sentinel, false, 10*time.Minute, now); err != nil || !cleared {
		t.Fatalf("stale sentinel should be removed: cleared=%v err=%v", cleared, err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("stale sentinel still exists after cleanup: %v", err)
	}

	// Symlink sentinel must be refused fail-closed and its target untouched.
	target := filepath.Join(cacheDir, "real-file")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, sentinel); err != nil {
		t.Fatal(err)
	}
	if cleared, err := cleanStaleKeyringSentinel(sentinel, true, 0, now); err == nil || cleared {
		t.Fatalf("symlink sentinel must fail closed: cleared=%v err=%v", cleared, err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink target was touched: %v", err)
	}
}

func TestSweepAgySidecarsIntegrationAndTOCTOU(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	sentinel := filepath.Join(t.TempDir(), antigravityKeyringSentinelName)
	if err := os.WriteFile(sentinel, []byte("keyring timeout"), 0o600); err != nil {
		t.Fatal(err)
	}

	agents := map[string]Agent{
		"task-grace":  reapAgent("task-grace", "done", false),
		"task-reaped": reapAgent("task-reaped", "done", false),
	}
	var closedPanes []string
	var terminated []int
	listCalls := 0
	verifyOK := map[int]bool{
		7001: true,  // task-reaped sidecar passes TOCTOU check
		7002: false, // orphaned sidecar fails TOCTOU check (PID reused) -> must NOT be killed
	}

	cfg := defaultConfig()
	cfg.Reaper.FinishedGrace = "10m"
	cfg.Reaper.SidecarTTL = "6h"
	cfg.Reaper.SidecarInterval = "5m"

	tk := Ticker{
		log:      log.New(io.Discard, "", 0),
		cfg:      cfg,
		reapGate: &paneReapGate{},
		paneReapEnv: &paneReapEnv{
			observe:    observeAgents(agents),
			closePane:  func(host, pane string) error { closedPanes = append(closedPanes, pane); return nil },
			selfPaneID: func() string { return "" },
			sidecar: &sidecarReapEnv{
				listSidecars: func(time.Time) ([]agySidecarProc, error) {
					listCalls++
					return []agySidecarProc{
						{PID: 7000, PPID: 6000, OwnerPID: 6000, GeminiDir: "/h/acp-home-6000-g", Bead: "task-grace", PaneID: "w1:p-task-grace", Age: 2 * time.Minute},
						{PID: 7001, PPID: 6001, OwnerPID: 6001, GeminiDir: "/h/acp-home-6001-r", Bead: "task-reaped", PaneID: "w1:p-task-reaped", Age: 20 * time.Minute},
						{PID: 7002, PPID: 1, OwnerPID: 6002, GeminiDir: "/h/acp-home-6002-o", Bead: "task-orphan", Age: 30 * time.Minute},
					}, nil
				},
				verifySidecar: func(act sidecarReapAction) bool { return verifyOK[act.PID] },
				terminate:     func(pid int) error { terminated = append(terminated, pid); return nil },
				pidAlive:      func(pid int) bool { return pid != 6002 },
				sentinelPath:  sentinel,
				selfPID:       9999,
			},
		},
	}

	st := &TickerState{
		PaneReaps: map[string]paneReapMark{
			"task-grace":  {Since: now.Add(-2 * time.Minute), Reason: "closed", Class: paneReapClassFinished, Pane: "w1:p-task-grace"},
			"task-reaped": {Since: now.Add(-15 * time.Minute), Reason: "closed", Class: paneReapClassFinished, Pane: "w1:p-task-reaped"},
		},
	}

	// Pass 1: task-reaped pane closes, its sidecar 7001 is terminated, 7002 is skipped by TOCTOU,
	// task-grace (still inside 10m grace) keeps BOTH its pane and sidecar 7000, and sentinel is cleared.
	tk.reapPanes(st, nil, agents, true, nil, now)
	if !slices.Equal(closedPanes, []string{"w1:p-task-reaped"}) {
		t.Fatalf("closedPanes = %v, want [w1:p-task-reaped]", closedPanes)
	}
	if !slices.Equal(terminated, []int{7001}) {
		t.Fatalf("terminated = %v, want [7001] (7000 inside grace, 7002 failed TOCTOU)", terminated)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("sentinel should be removed after reaping sidecar/pane: %v", err)
	}
	if listCalls != 1 {
		t.Fatalf("listCalls = %d, want 1", listCalls)
	}

	// Pass 2 (1m later, nothing reaped): sidecar sweep throttled by sidecar_interval (5m).
	tk.reapPanes(st, nil, agents, true, nil, now.Add(time.Minute))
	if listCalls != 1 {
		t.Fatalf("pass 2 listCalls = %d, want 1 (throttled within 5m sidecar_interval)", listCalls)
	}

	// Pass 3 (6m later): sidecar_interval elapsed, sweep runs again.
	tk.reapPanes(st, nil, agents, true, nil, now.Add(6*time.Minute))
	if listCalls != 2 {
		t.Fatalf("pass 3 listCalls = %d, want 2 (after 5m sidecar_interval)", listCalls)
	}
}

func TestEffectiveSidecarEnvAcceptsRealHerdrBinPath(t *testing.T) {
	tmp := t.TempDir()
	tempDirs := sidecarTempDirs()
	liveState := "/nonexistent-live-home/.local/state/quartermaster"
	lookSystem := func(name string) (string, error) {
		if name == "herdr" {
			return "/usr/bin/herdr", nil
		}
		return "", fmt.Errorf("not found: %s", name)
	}
	lookTemp := func(name string) (string, error) {
		return filepath.Join(tmp, name), nil
	}

	cases := []struct {
		name      string
		h         Herdr
		statePath string
		beadsDir  string
		look      func(string) (string, error)
		want      bool
	}{
		{"real HERDR_BIN_PATH /usr/bin/herdr", Herdr{bin: "/usr/bin/herdr"}, liveState, "", lookSystem, true},
		{"bare herdr on system PATH", Herdr{bin: "herdr"}, liveState, "", lookSystem, true},
		{"bare herdr resolving into temp dir", Herdr{bin: "herdr"}, liveState, "", lookTemp, false},
		{"temp HERDR_BIN_PATH stub", Herdr{bin: filepath.Join(tmp, "herdr")}, liveState, "", lookSystem, false},
		{"temp state dir rejects live bin", Herdr{bin: "/usr/bin/herdr"}, tmp, "", lookSystem, false},
		{"temp beads dir rejects live bin", Herdr{bin: "/usr/bin/herdr"}, liveState, tmp, lookSystem, false},
		{"temp socket rejects live bin", Herdr{bin: "/usr/bin/herdr", socket: filepath.Join(tmp, "herdr.sock")}, liveState, "", lookSystem, false},
		{"remote machine rejected", Herdr{bin: "/usr/bin/herdr", machine: "remote-box"}, liveState, "", lookSystem, false},
		{"remote host rejected", Herdr{bin: "/usr/bin/herdr", host: "remote-box"}, liveState, "", lookSystem, false},
		{"zero-value Herdr rejected", Herdr{}, liveState, "", lookSystem, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveSidecarAllowedWith(tc.h, tc.statePath, tc.beadsDir, tempDirs, tc.look); got != tc.want {
				t.Fatalf("liveSidecarAllowedWith(%+v, %q, %q) = %v, want %v", tc.h, tc.statePath, tc.beadsDir, got, tc.want)
			}
		})
	}

	// End-to-end effectiveSidecarEnv with live HERDR_BIN_PATH=/usr/bin/herdr.
	t.Setenv("HERDR_BIN_PATH", "/usr/bin/herdr")
	t.Setenv("QUARTERMASTER_STATE_DIR", liveState)
	tk := Ticker{cfg: defaultConfig(), herdr: newHerdr()}
	senv, ok := tk.effectiveSidecarEnv()
	if !ok {
		t.Fatal("effectiveSidecarEnv must allow real HERDR_BIN_PATH=/usr/bin/herdr with non-temp stateDir")
	}
	if senv.listSidecars == nil || senv.verifySidecar == nil || senv.terminate == nil || senv.isRPCBead == nil {
		t.Fatalf("effectiveSidecarEnv returned incomplete callbacks: %+v", senv)
	}

	// Temp-dir HERDR_BIN_PATH stub must disable live /proc scanning.
	t.Setenv("HERDR_BIN_PATH", filepath.Join(tmp, "herdr"))
	tkStub := Ticker{cfg: defaultConfig(), herdr: newHerdr()}
	if _, ok := tkStub.effectiveSidecarEnv(); ok {
		t.Fatal("effectiveSidecarEnv must reject temp-dir HERDR_BIN_PATH stub")
	}

	// Temp-dir QUARTERMASTER_STATE_DIR must disable live /proc scanning even with /usr/bin/herdr.
	t.Setenv("HERDR_BIN_PATH", "/usr/bin/herdr")
	t.Setenv("QUARTERMASTER_STATE_DIR", tmp)
	tkTempState := Ticker{cfg: defaultConfig(), herdr: newHerdr()}
	if _, ok := tkTempState.effectiveSidecarEnv(); ok {
		t.Fatal("effectiveSidecarEnv must reject temp-dir QUARTERMASTER_STATE_DIR")
	}
}

func TestSidecarReapRefusesAfterGuardRefusalAndReobservesFreshHerdr(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	t.Run("reapPanesWithAll skips sidecar kill after reapGuard refusal or close error", func(t *testing.T) {
		staleAgents := map[string]Agent{
			"task-wake":      reapAgent("task-wake", "done", false),
			"task-focus":     reapAgent("task-focus", "done", false),
			"task-ask":       reapAgent("task-ask", "done", false),
			"task-failclose": reapAgent("task-failclose", "done", false),
		}
		freshAgents := map[string]Agent{
			"task-wake":      reapAgent("task-wake", "working", false),
			"task-focus":     reapAgent("task-focus", "done", true),
			"task-ask":       reapAgent("task-ask", "done", false),
			"task-failclose": reapAgent("task-failclose", "done", false),
		}
		sentinel := filepath.Join(t.TempDir(), antigravityKeyringSentinelName)
		if err := os.WriteFile(sentinel, []byte("timeout"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(sentinel, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}

		var closedPanes []string
		var terminated []int
		cfg := defaultConfig()
		cfg.Reaper.FinishedGrace = "10m"
		cfg.Reaper.SidecarTTL = "6h"

		tk := Ticker{
			log:      log.New(io.Discard, "", 0),
			cfg:      cfg,
			reapGate: &paneReapGate{},
			paneReapEnv: &paneReapEnv{
				observe: observeAgents(freshAgents),
				closePane: func(host, pane string) error {
					if pane == "w1:p-task-failclose" {
						return fmt.Errorf("herdr close failed")
					}
					closedPanes = append(closedPanes, pane)
					return nil
				},
				hasLiveAsk: func(a *Agent) bool { return a != nil && a.Name == "task-ask" },
				selfPaneID: func() string { return "" },
				sidecar: &sidecarReapEnv{
					listSidecars: func(time.Time) ([]agySidecarProc, error) {
						return []agySidecarProc{
							{PID: 8101, PPID: 7101, OwnerPID: 7101, GeminiDir: "/h/acp-home-7101-a", Bead: "task-wake", PaneID: "w1:p-task-wake", Age: 20 * time.Minute},
							{PID: 8102, PPID: 7102, OwnerPID: 7102, GeminiDir: "/h/acp-home-7102-b", Bead: "task-focus", PaneID: "w1:p-task-focus", Age: 20 * time.Minute},
							{PID: 8103, PPID: 7103, OwnerPID: 7103, GeminiDir: "/h/acp-home-7103-c", Bead: "task-ask", PaneID: "w1:p-task-ask", Age: 20 * time.Minute},
							{PID: 8104, PPID: 7104, OwnerPID: 7104, GeminiDir: "/h/acp-home-7104-d", Bead: "task-failclose", PaneID: "w1:p-task-failclose", Age: 20 * time.Minute},
						}, nil
					},
					verifySidecar: func(sidecarReapAction) bool { return true },
					terminate:     func(pid int) error { terminated = append(terminated, pid); return nil },
					pidAlive:      func(int) bool { return true },
					sentinelPath:  sentinel,
					selfPID:       9999,
				},
			},
		}

		old := now.Add(-15 * time.Minute)
		st := &TickerState{
			PaneReaps: map[string]paneReapMark{
				"task-wake":      {Since: old, Reason: "closed", Class: paneReapClassFinished, Pane: "w1:p-task-wake"},
				"task-focus":     {Since: old, Reason: "closed", Class: paneReapClassFinished, Pane: "w1:p-task-focus"},
				"task-ask":       {Since: old, Reason: "closed", Class: paneReapClassFinished, Pane: "w1:p-task-ask"},
				"task-failclose": {Since: old, Reason: "closed", Class: paneReapClassFinished, Pane: "w1:p-task-failclose"},
			},
		}

		tk.reapPanes(st, nil, staleAgents, true, nil, now)
		if len(closedPanes) != 0 {
			t.Fatalf("closedPanes = %v, want none", closedPanes)
		}
		if len(terminated) != 0 {
			t.Fatalf("terminated = %v, want none when panes were refused or failed close", terminated)
		}
		for _, id := range []string{"task-wake", "task-focus", "task-ask", "task-failclose"} {
			if _, kept := st.PaneReaps[id]; !kept {
				t.Fatalf("mark for %s should remain after refusal/error", id)
			}
		}
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("fresh sentinel should survive when nothing was reaped: %v", err)
		}
	})

	t.Run("sweepAgySidecars re-observes fresh Herdr for idle sidecars that woke mid-tick", func(t *testing.T) {
		staleAgents := map[string]Agent{
			"task-midtick-wake":  {Name: "task-midtick-wake", Status: "done", PaneID: "w1:p-wake", Seq: 5},
			"task-midtick-focus": {Name: "task-midtick-focus", Status: "done", PaneID: "w1:p-focus", Seq: 5},
			"task-midtick-seq":   {Name: "task-midtick-seq", Status: "done", PaneID: "w1:p-seq", Seq: 5},
		}
		freshAgents := map[string]Agent{
			"task-midtick-wake":  {Name: "task-midtick-wake", Status: "working", PaneID: "w1:p-wake", Seq: 6},
			"task-midtick-focus": {Name: "task-midtick-focus", Status: "done", PaneID: "w1:p-focus", Focused: true, Seq: 5},
			"task-midtick-seq":   {Name: "task-midtick-seq", Status: "done", PaneID: "w1:p-seq", Seq: 6},
		}
		var terminated []int
		cfg := defaultConfig()
		cfg.Reaper.IdleTTL = "24h"
		cfg.Reaper.SidecarTTL = "6h"

		tk := Ticker{
			log:      log.New(io.Discard, "", 0),
			cfg:      cfg,
			reapGate: &paneReapGate{},
			paneReapEnv: &paneReapEnv{
				observe:    observeAgents(freshAgents),
				closePane:  func(string, string) error { return nil },
				selfPaneID: func() string { return "" },
				sidecar: &sidecarReapEnv{
					listSidecars: func(time.Time) ([]agySidecarProc, error) {
						return []agySidecarProc{
							{PID: 8201, PPID: 7201, OwnerPID: 7201, GeminiDir: "/h/acp-home-7201-a", Bead: "task-midtick-wake", PaneID: "w1:p-wake", Age: 8 * time.Hour},
							{PID: 8202, PPID: 7202, OwnerPID: 7202, GeminiDir: "/h/acp-home-7202-b", Bead: "task-midtick-focus", PaneID: "w1:p-focus", Age: 8 * time.Hour},
							{PID: 8203, PPID: 7203, OwnerPID: 7203, GeminiDir: "/h/acp-home-7203-c", Bead: "task-midtick-seq", PaneID: "w1:p-seq", Age: 8 * time.Hour},
						}, nil
					},
					verifySidecar: func(sidecarReapAction) bool { return true },
					terminate:     func(pid int) error { terminated = append(terminated, pid); return nil },
					pidAlive:      func(int) bool { return true },
					selfPID:       9999,
				},
			},
		}
		idleOld := now.Add(-7 * time.Hour)
		st := &TickerState{
			PaneReaps: map[string]paneReapMark{
				"task-midtick-wake":  {Since: idleOld, Reason: "idle needs_me", Class: paneReapClassIdle, Pane: "w1:p-wake", Seq: 5},
				"task-midtick-focus": {Since: idleOld, Reason: "idle needs_me", Class: paneReapClassIdle, Pane: "w1:p-focus", Seq: 5},
				"task-midtick-seq":   {Since: idleOld, Reason: "idle needs_me", Class: paneReapClassIdle, Pane: "w1:p-seq", Seq: 5},
			},
		}
		tk.reapPanes(st, nil, staleAgents, true, nil, now)
		if len(terminated) != 0 {
			t.Fatalf("terminated = %v, want none after fresh Herdr observation showed wakeup/focus/seq change", terminated)
		}
	})

	t.Run("reapClosedBeadPanesWithEnv skips sidecar kill after guard refusal or mid-run pane start", func(t *testing.T) {
		// Case 1: initial observe sees done unfocused pane, guard observe sees working -> neither pane nor sidecar reaped.
		obsCall := 0
		var terminated []int
		env := &paneReapEnv{
			observe: func() ([]Agent, bool, error) {
				obsCall++
				if obsCall == 1 {
					return []Agent{reapAgent("task-close", "done", false)}, true, nil
				}
				return []Agent{reapAgent("task-close", "working", false)}, true, nil
			},
			closePane:  func(string, string) error { t.Fatal("closePane must not run after guard refusal"); return nil },
			selfPaneID: func() string { return "" },
			sidecar: &sidecarReapEnv{
				listSidecars: func(time.Time) ([]agySidecarProc, error) {
					return []agySidecarProc{
						{PID: 8301, PPID: 7301, OwnerPID: 7301, GeminiDir: "/h/acp-home-7301-a", Bead: "task-close", PaneID: "w1:p-task-close", Age: 20 * time.Minute},
					}, nil
				},
				verifySidecar: func(sidecarReapAction) bool { return true },
				terminate:     func(pid int) error { terminated = append(terminated, pid); return nil },
				pidAlive:      func(int) bool { return true },
				selfPID:       9999,
			},
		}
		if n := reapClosedBeadPanesWithEnv(defaultConfig(), Herdr{}, env, "task-close", now, nil); n != 0 || len(terminated) != 0 {
			t.Fatalf("guard refusal: reaped=%d terminated=%v, want 0/none", n, terminated)
		}

		// Case 2: initial observe has no pane for task-close, fresh observe before sidecar kill sees live working pane.
		obsCall2 := 0
		var terminated2 []int
		env2 := &paneReapEnv{
			observe: func() ([]Agent, bool, error) {
				obsCall2++
				if obsCall2 == 1 {
					return nil, true, nil
				}
				return []Agent{reapAgent("task-close", "working", false)}, true, nil
			},
			closePane:  func(string, string) error { return nil },
			selfPaneID: func() string { return "" },
			sidecar: &sidecarReapEnv{
				listSidecars: func(time.Time) ([]agySidecarProc, error) {
					return []agySidecarProc{
						{PID: 8302, PPID: 7302, OwnerPID: 7302, GeminiDir: "/h/acp-home-7302-b", Bead: "task-close", PaneID: "w1:p-task-close", Age: 20 * time.Minute},
					}, nil
				},
				verifySidecar: func(sidecarReapAction) bool { return true },
				terminate:     func(pid int) error { terminated2 = append(terminated2, pid); return nil },
				pidAlive:      func(int) bool { return true },
				selfPID:       9999,
			},
		}
		if n := reapClosedBeadPanesWithEnv(defaultConfig(), Herdr{}, env2, "task-close", now, nil); n != 0 || len(terminated2) != 0 {
			t.Fatalf("mid-run wakeup: reaped=%d terminated=%v, want 0/none", n, terminated2)
		}
	})
}

func TestSidecarProtectsPrimaryLayerRPCRunnerVerifierAndZombies(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	procRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(procRoot, "uptime"), []byte("40000.00 80000.00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProc := func(pid int, state string, ppid int, startTicks uint64, env []string) {
		t.Helper()
		pdir := filepath.Join(procRoot, fmt.Sprintf("%d", pid))
		if err := os.MkdirAll(pdir, 0o700); err != nil {
			t.Fatal(err)
		}
		cmdline := []string{"/usr/bin/agy", "acp", "--gemini-dir", fmt.Sprintf("/h/acp-home-%d-x", ppid)}
		if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(strings.Join(cmdline, "\x00")+"\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		fields := make([]string, 20)
		for i := range fields {
			fields[i] = "0"
		}
		fields[0] = state
		fields[1] = fmt.Sprintf("%d", ppid)
		fields[19] = fmt.Sprintf("%d", startTicks)
		if err := os.WriteFile(filepath.Join(pdir, "stat"), []byte(fmt.Sprintf("%d (agy) %s\n", pid, strings.Join(fields, " "))), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "environ"), []byte(strings.Join(env, "\x00")+"\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Protected primary QUARTERMASTER_LAYER, pi-rpc, inbox-runner, verifier, and zombie processes.
	writeProc(3001, "S", 2901, 1000000, []string{"QUARTERMASTER_BEAD=task-layer-desk", layerEnv + "=" + layerDesk})
	writeProc(3002, "S", 2902, 1000000, []string{"QUARTERMASTER_BEAD=task-layer-exec", layerEnv + "=" + layerExec})
	writeProc(3003, "S", 2903, 1000000, []string{"QUARTERMASTER_BEAD=task-rpc-env", "QUARTERMASTER_RPC=1"})
	writeProc(3004, "S", 2904, 1000000, []string{"QUARTERMASTER_BEAD=task-rpc-park", "QUARTERMASTER_RPC_PARK_FILE=/tmp/park"})
	writeProc(3005, "S", 2905, 1000000, []string{"QUARTERMASTER_BEAD=task-inbox", mcpEnvInboxRunner + "=1"})
	writeProc(3006, "S", 2906, 1000000, []string{"QUARTERMASTER_BEAD=task-verifier", mcpEnvVerifier + "=1"})
	writeProc(3007, "Z", 2907, 1000000, []string{"QUARTERMASTER_BEAD=task-zombie"})
	writeProc(3008, "S", 2908, 1000000, []string{"QUARTERMASTER_BEAD=task-rpc-disk"})
	writeProc(3009, "S", 2909, 1000000, []string{"QUARTERMASTER_BEAD=task-detached-ok"})

	procs, err := readProcAgySidecars(procRoot, os.Getuid())
	if err != nil {
		t.Fatalf("readProcAgySidecars: %v", err)
	}
	byPID := map[int]agySidecarProc{}
	for _, p := range procs {
		byPID[p.PID] = p
	}
	if _, hasZombie := byPID[3007]; hasZombie {
		t.Fatal("zombie (state Z) process must be ignored by readProcAgySidecars")
	}
	if byPID[3001].CoordinatorLayer != layerDesk || byPID[3002].CoordinatorLayer != layerExec {
		t.Fatalf("primary QUARTERMASTER_LAYER not parsed: 3001=%+v 3002=%+v", byPID[3001], byPID[3002])
	}
	if !byPID[3003].RPCWorker || !byPID[3004].RPCWorker || !byPID[3005].InboxRunner || !byPID[3006].Verifier {
		t.Fatalf("protected worker flags not parsed: 3003=%+v 3004=%+v 3005=%+v 3006=%+v", byPID[3003], byPID[3004], byPID[3005], byPID[3006])
	}
	// verifyProcAgySidecar also rejects protected env and zombie processes fail-closed.
	for _, pid := range []int{3001, 3002, 3003, 3004, 3005, 3006, 3007} {
		p := byPID[pid]
		act := sidecarReapAction{PID: pid, Bead: p.Bead, GeminiDir: p.GeminiDir, StartTicks: 1000000}
		if pid == 3007 {
			act = sidecarReapAction{PID: 3007, Bead: "task-zombie", GeminiDir: "/h/acp-home-2907-x", StartTicks: 1000000}
		}
		if verifyProcAgySidecar(procRoot, os.Getuid(), act) {
			t.Fatalf("verifyProcAgySidecar must reject protected/zombie pid %d", pid)
		}
	}

	// Simulate transient rpcClient(status) timeout: AgentsComplete=true with empty Agents map,
	// Age >> finishedGrace (10m). Only genuinely detached non-RPC worker 3009 may be planned.
	acts := planSidecarReaps(sidecarPlanInput{
		Procs:          procs,
		Agents:         map[string]Agent{},
		AgentsComplete: true,
		Protected:      reaperProtectedAgents(defaultConfig()),
		ClosedBeads:    map[string]bool{"task-rpc-env": true, "task-rpc-disk": true, "task-layer-exec": true},
		IsRPCBead:      func(id string) bool { return id == "task-rpc-disk" },
		PIDAlive:       func(int) bool { return true },
		FinishedGrace:  10 * time.Minute,
		SidecarTTL:     6 * time.Hour,
		Now:            now,
	})
	var gotPIDs []int
	for _, a := range acts {
		gotPIDs = append(gotPIDs, a.PID)
	}
	if !slices.Equal(gotPIDs, []int{3009}) {
		t.Fatalf("planned sidecar PIDs = %v, want only [3009] (all layer/rpc/inbox/verifier/isRPCBead protected)", gotPIDs)
	}

	// Fail-closed when verifySidecar == nil in both sweepAgySidecars and reapClosedBeadPanesWithEnv.
	sentinel := filepath.Join(t.TempDir(), antigravityKeyringSentinelName)
	if err := os.WriteFile(sentinel, []byte("timeout"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sentinel, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	var killed []int
	nilVerifySidecar := &sidecarReapEnv{
		listSidecars: func(time.Time) ([]agySidecarProc, error) {
			return []agySidecarProc{{PID: 3009, PPID: 1, OwnerPID: 2909, GeminiDir: "/h/acp-home-2909-x", Bead: "task-close", Age: time.Hour}}, nil
		},
		verifySidecar: nil,
		terminate:     func(pid int) error { killed = append(killed, pid); return nil },
		pidAlive:      func(int) bool { return false },
		sentinelPath:  sentinel,
		selfPID:       9999,
	}
	tk := Ticker{
		log:      log.New(io.Discard, "", 0),
		cfg:      defaultConfig(),
		reapGate: &paneReapGate{},
		paneReapEnv: &paneReapEnv{
			observe:    observeAgents(nil),
			closePane:  func(string, string) error { return nil },
			selfPaneID: func() string { return "" },
			sidecar:    nilVerifySidecar,
		},
	}
	tk.reapPanes(&TickerState{}, nil, nil, true, nil, now)
	if len(killed) != 0 {
		t.Fatalf("sweepAgySidecars with verifySidecar==nil killed %v, want none", killed)
	}
	reapClosedBeadPanesWithEnv(defaultConfig(), Herdr{}, &paneReapEnv{
		observe:    observeAgents(nil),
		closePane:  func(string, string) error { return nil },
		selfPaneID: func() string { return "" },
		sidecar:    nilVerifySidecar,
	}, "task-close", now, nil)
	if len(killed) != 0 {
		t.Fatalf("reapClosedBeadPanesWithEnv with verifySidecar==nil killed %v, want none", killed)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("fresh sentinel should survive when verifySidecar==nil failed closed: %v", err)
	}
}

func TestSupersededReviewKeepsActiveReviewerDuringChangesRequested(t *testing.T) {
	// Uncapped changes_requested (MaxRounds=0): active round-1/2 ReviewerBead stays alive for next round; prior rev-1 is superseded.
	rlUncapped := ReviewLoopState{
		Bead:             "impl-1",
		State:            reviewStateChanges,
		CurrentRound:     1,
		MaxRounds:        0,
		ReviewerBead:     "rev-2",
		ReviewerSpawned:  true,
		SpawnedReviewers: []string{"rev-1", "rev-2"},
	}
	if got := supersededReviewBeads(rlUncapped); !slices.Equal(got, []string{"rev-1"}) {
		t.Fatalf("uncapped changes_requested superseded = %v, want [rev-1] (rev-2 must stay alive)", got)
	}

	// Below explicit round cap (round 1 of 3): active ReviewerBead stays alive.
	rlBelowCap := rlUncapped
	rlBelowCap.MaxRounds = 3
	if got := supersededReviewBeads(rlBelowCap); !slices.Equal(got, []string{"rev-1"}) {
		t.Fatalf("below-cap changes_requested superseded = %v, want [rev-1]", got)
	}

	// At explicit round cap (round 2 of 2): active ReviewerBead becomes superseded.
	rlAtCap := rlUncapped
	rlAtCap.CurrentRound = 2
	rlAtCap.MaxRounds = 2
	if got := supersededReviewBeads(rlAtCap); !slices.Equal(got, []string{"rev-1", "rev-2"}) {
		t.Fatalf("at-cap changes_requested superseded = %v, want [rev-1 rev-2]", got)
	}

	// Approved and escalated mark spawned ReviewerBead superseded, but never an externally attached reviewer.
	rlApproved := rlUncapped
	rlApproved.State = reviewStateApproved
	if got := supersededReviewBeads(rlApproved); !slices.Equal(got, []string{"rev-1", "rev-2"}) {
		t.Fatalf("approved superseded = %v, want [rev-1 rev-2]", got)
	}
	rlExternal := ReviewLoopState{
		Bead:            "impl-1",
		State:           reviewStateApproved,
		ReviewerBead:    "rev-ext",
		ReviewerSpawned: false,
	}
	if got := supersededReviewBeads(rlExternal); len(got) != 0 {
		t.Fatalf("externally attached reviewer should not be superseded: %v", got)
	}

	// End-to-end reapPanes over >finished_grace during changes_requested keeps active rev-2 pane & sidecar alive.
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{
		"impl-1": reapAgent("impl-1", "working", false),
		"rev-1":  reapAgent("rev-1", "done", false),
		"rev-2":  reapAgent("rev-2", "done", false),
	}
	var closedPanes []string
	var killedSidecars []int
	cfg := defaultConfig()
	cfg.Reaper.FinishedGrace = "10m"
	cfg.Reaper.IdleTTL = "2h"
	tk := Ticker{
		log:      log.New(io.Discard, "", 0),
		cfg:      cfg,
		reapGate: &paneReapGate{},
		paneReapEnv: &paneReapEnv{
			observe:   observeAgents(agents),
			closePane: func(host, pane string) error { closedPanes = append(closedPanes, pane); return nil },
			listReviewLoops: func() ([]ReviewLoopState, error) {
				return []ReviewLoopState{rlUncapped}, nil
			},
			listCouncils: func() ([]CouncilState, error) { return nil, nil },
			selfPaneID:   func() string { return "" },
			sidecar: &sidecarReapEnv{
				listSidecars: func(time.Time) ([]agySidecarProc, error) {
					return []agySidecarProc{
						{PID: 8401, PPID: 7401, OwnerPID: 7401, GeminiDir: "/h/acp-home-7401-a", Bead: "rev-1", PaneID: "w1:p-rev-1", Age: 20 * time.Minute},
						{PID: 8402, PPID: 7402, OwnerPID: 7402, GeminiDir: "/h/acp-home-7402-b", Bead: "rev-2", PaneID: "w1:p-rev-2", Age: 20 * time.Minute},
					}, nil
				},
				verifySidecar: func(sidecarReapAction) bool { return true },
				terminate:     func(pid int) error { killedSidecars = append(killedSidecars, pid); return nil },
				pidAlive:      func(int) bool { return true },
				selfPID:       9999,
			},
		},
	}
	st := &TickerState{}
	tk.reapPanes(st, nil, agents, true, nil, now)
	tk.reapPanes(st, nil, agents, true, nil, now.Add(15*time.Minute))
	if !slices.Equal(closedPanes, []string{"w1:p-rev-1"}) {
		t.Fatalf("closedPanes = %v, want only [w1:p-rev-1] (active rev-2 must survive changes_requested)", closedPanes)
	}
	if !slices.Equal(killedSidecars, []int{8401}) {
		t.Fatalf("killedSidecars = %v, want only [8401] (rev-2 sidecar 8402 must survive)", killedSidecars)
	}

	// CouncilState.PendingResolveBeads are included in both supersededCouncilBeads and allCouncilHelperBeads,
	// while still protecting active members/chair and target bead.
	cs := CouncilState{
		Bead:  "impl-1",
		Phase: councilPhaseFanout,
		Members: []CouncilMemberRun{
			{Role: "a", HelperBead: "mem-active", Status: councilRunRunning},
			{Role: "b", HelperBead: "mem-done", Status: councilRunSubmitted},
		},
		Chair:               CouncilChairRun{Role: "chair", HelperBead: "chair-active", Status: councilRunPending},
		PendingResolveBeads: []string{"old-helper", "mem-active", "impl-1"},
	}
	if got := supersededCouncilBeads(cs); !slices.Equal(got, []string{"mem-done", "old-helper"}) {
		t.Fatalf("supersededCouncilBeads = %v, want [mem-done old-helper]", got)
	}
	if got := allCouncilHelperBeads(cs); !slices.Equal(got, []string{"chair-active", "mem-active", "mem-done", "old-helper"}) {
		t.Fatalf("allCouncilHelperBeads = %v, want [chair-active mem-active mem-done old-helper]", got)
	}
}

func TestCollectSupersededHelpersUsesBatchListers(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	agents := map[string]Agent{
		"t1":    reapAgent("t1", "working", false),
		"t2":    reapAgent("t2", "working", false),
		"t3":    reapAgent("t3", "working", false),
		"t4":    reapAgent("t4", "working", false),
		"t5":    reapAgent("t5", "working", false),
		"rev-o": reapAgent("rev-o", "done", false),
		"mem-o": reapAgent("mem-o", "done", false),
	}
	var threads []Thread
	for _, id := range []string{"t1", "t2", "t3", "t4", "t5"} {
		a := agents[id]
		threads = append(threads, Thread{Bead: Bead{ID: id, Status: StatusInProgress}, Agent: &a}.derive())
	}
	reviewCalls := 0
	councilCalls := 0
	tk := Ticker{
		log: log.New(io.Discard, "", 0),
		cfg: defaultConfig(),
		paneReapEnv: &paneReapEnv{
			observe:   observeAgents(agents),
			closePane: func(string, string) error { return nil },
			listReviewLoops: func() ([]ReviewLoopState, error) {
				reviewCalls++
				return []ReviewLoopState{{
					Bead:             "t1",
					State:            reviewStateApproved,
					ReviewerBead:     "rev-o",
					ReviewerSpawned:  true,
					SpawnedReviewers: []string{"rev-o"},
				}}, nil
			},
			listCouncils: func() ([]CouncilState, error) {
				councilCalls++
				return []CouncilState{{
					Bead:                "t2",
					Phase:               councilPhaseDone,
					PendingResolveBeads: []string{"mem-o"},
				}}, nil
			},
			selfPaneID: func() string { return "" },
		},
	}
	st := &TickerState{}
	tk.reapPanes(st, threads, agents, true, nil, now)
	if reviewCalls != 1 || councilCalls != 1 {
		t.Fatalf("batch lister calls = (reviews:%d, councils:%d), want (1, 1) across 5 threads", reviewCalls, councilCalls)
	}
	if st.PaneReaps["rev-o"].Reason != "superseded review" || st.PaneReaps["mem-o"].Reason != "superseded helper" {
		t.Fatalf("unexpected marks: rev-o=%+v mem-o=%+v", st.PaneReaps["rev-o"], st.PaneReaps["mem-o"])
	}
}

func TestCleanStaleKeyringSentinelFloorsZeroFinishedGrace(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	sentinel := filepath.Join(t.TempDir(), antigravityKeyringSentinelName)
	if err := os.WriteFile(sentinel, []byte("keyring timeout"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 1m-old sentinel must NOT be deleted when force=false and finished_grace=0s (floored at 5m).
	if err := os.Chtimes(sentinel, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if cleared, err := cleanStaleKeyringSentinel(sentinel, false, 0, now); err != nil || cleared {
		t.Fatalf("1m-old sentinel must survive with staleAfter=0 (floored): cleared=%v err=%v", cleared, err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("1m-old sentinel disappeared: %v", err)
	}
	// 6m-old sentinel (> 5m floor) is removed when force=false and staleAfter=0.
	if err := os.Chtimes(sentinel, now.Add(-6*time.Minute), now.Add(-6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if cleared, err := cleanStaleKeyringSentinel(sentinel, false, 0, now); err != nil || !cleared {
		t.Fatalf("6m-old sentinel should be cleared past floor: cleared=%v err=%v", cleared, err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("6m-old sentinel still exists: %v", err)
	}
}
