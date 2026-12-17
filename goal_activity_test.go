package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The preview and browser checks exercise the production projection and page,
// but never start Desk or read any task, prompt, or session from the machine.
func goalFixture() ([]Bead, map[string][]goalMark) {
	t0 := time.Date(2026, 4, 7, 9, 0, 0, 0, time.UTC)
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }
	beads := []Bead{{ID: "demo", Title: "Prepare the demo", Status: StatusOpen, CreatedAt: at(0)}, {ID: "demo-examples", Parent: "demo", Title: "Verify the examples", Status: StatusNeedsMe, CreatedAt: at(4)}, {ID: "demo-fixture", Parent: "demo", Title: "Build the sample dataset", Status: StatusClosed, CreatedAt: at(1), ClosedAt: at(22)}, {ID: "follow-up", Title: "Collect accessibility notes", Status: StatusOpen}}
	h := map[string][]goalMark{"demo-examples": {goalMilestone("demo-examples", "1", "fixture", "Preview fixture ready", at(40)), {"decision", "q1", "Decision", "Choose the example to feature.", at(54), nil}}, "demo-fixture": {goalMilestone("demo-fixture", "2", "verified", "Sample rows validated", at(20))}}
	var prompts []qmpEvent
	for i, id := range []string{"msg-000000000001", "msg-000000000002", "msg-000000000003", "msg-000000000004"} {
		prompts = append(prompts, qmpEvent{Kind: qmpEventMessageDelivered, At: at(6 + i*6), Subject: qmpSubject{Bead: "demo-examples", Message: id}, Audience: []string{qmpKindOperator}})
	}
	goalPromptMarks(prompts, map[string]bool{"demo-examples": true}, h)
	end := at(18)
	goalDelegationMarks(map[string]bool{"demo-fixture": true}, []inboxDelegation{{ID: "dlg-000000000005", Bead: "demo-fixture", Goal: "Prepare a small fixture for the examples", CreatedAt: at(2), State: DelegationDone, Terminal: true, FinishedAt: &end, UpdatedAt: end, Summary: "Fixture ready for validation"}}, h)
	return beads, h
}

func TestGoalActivityPreview(t *testing.T) {
	beads, h := goalFixture()
	t0 := beads[0].CreatedAt
	base := &cachedInboxBase{snap: inboxSnapshot{DefaultTab: "inbox", Viewer: inboxViewer{As: "Operator"}, Counts: inboxCounts{Plans: 1, Questions: 1}, Plans: []inboxPlan{{Digest: "synthetic-plan", ShortDigest: "fixture", Title: "Review sample plan", ApprovePath: "/desk/plan/synthetic-plan", Why: "Standalone review, not assigned to a task"}}, Questions: []inboxQuestion{{Bead: "demo-examples", Kind: "run", Title: "Verify the examples", Question: "Run the fixture check", RunCommand: "check-fixture --sample"}}, Catchup: &Catchup{Headline: "2 need you", Actions: []CatchupAction{{Task: "demo-examples", Title: "Verify the examples", Kind: "run", Class: -1, Command: "check-fixture --sample"}, {Task: "demo-examples", Title: "Review sample plan", Kind: "plan", Class: -1, Path: "/desk/plan/synthetic-plan"}}}, Desk: &inboxDeskSummary{}}, activity: goalSources{beads: beads, operator: goalOperatorNotices(nil, []InboxItem{{File: "synthetic-alert", Event: Event{Kind: EventBreaker, Summary: "Sample safety stop", At: t0}}}, nil, t0)}}
	base.snap.Fleet = []inboxFleetThread{{Bead: "demo-examples", Status: StatusNeedsMe, WorkerSummary: "Reviewing the synthetic examples"}}
	base.snap.FleetCounts.TotalThreads = 1
	base.snap.Prompts = []inboxPrompt{{Bead: "demo-examples", Title: "Review example selection", Lines: []string{"Choose the demo sample."}, Options: []inboxPromptOption{{Number: 1, Label: "Use the first sample", Path: "/tap/fixture-choice"}}}}
	base.snap.Counts.Prompts = 1
	base.snap.ParkedQuestions = []inboxQuestion{{Bead: "follow-up", Question: "Collect another example?", Parked: true}}
	base.snap.Counts.ParkedQuestions = 1
	base.activity.once.Do(func() { base.activity.history = h })
	ensureTapStaticAssets()
	nonce := "synthetic-fixture"
	for _, scope := range []string{"all", "goals", "attention", "fleet", "prompts", "questions", "plans", "parked", "delegations", "in-progress", "stale-triage"} {
		r := goalRequestFrom(nil)
		r.Scope = scope
		body, err := base.renderActivity(r)
		if err != nil {
			t.Fatal(err)
		}
		header, err := base.getOrBuildHTMLHeader(false)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		for _, part := range [][]byte{buildDeskHeadPrefix(base, nonce, tapInboxMetaCSP(nonce)), tapInboxCSSRaw, header, body, buildDeskFooterAndScriptOpen(base, tapIdentity{}, nonce), tapInboxJSTailRaw} {
			buf.Write(part)
		}
		if scope == "all" {
			// Home is the Catch-up queue; Sessions renders after it and the
			// goal list no longer repeats queue items below.
			ci, si := bytes.Index(body, []byte(`id="catchup-actions"`)), bytes.Index(body, []byte(`id="ga-sessions"`))
			if ci < 0 || si < ci {
				t.Errorf("home missing catch-up before sessions (catchup %d, sessions %d)", ci, si)
			}
			if bytes.Contains(body, []byte("Prepare the demo")) {
				t.Error("home repeats the goal list")
			}
		}
		if scope == "goals" {
			for _, want := range []string{"Prepare the demo", "Prompt 4", "Preview fixture ready", "Ungrouped", "No dated activity", "Attention needed"} {
				if !bytes.Contains(body, []byte(want)) {
					t.Errorf("missing %q", want)
				}
			}
		}
		if scope == "attention" {
			for _, want := range []string{"Sample safety stop", "Standalone operator item", "check-fixture --sample", "/desk/plan/synthetic-plan", `<details class="ga-notices">`, "Notices (1)"} {
				if !bytes.Contains(body, []byte(want)) {
					t.Errorf("missing attention %q", want)
				}
			}
		}
		for _, bad := range []string{`class="pane pane-fleet"`, `id="fleet-list"`, `id="in-progress-list"`} {
			if bytes.Contains(body, []byte(bad)) {
				t.Errorf("parallel panel %s", bad)
			}
		}
		if dir := os.Getenv("GOAL_PREVIEW_DIR"); dir != "" {
			if err := os.WriteFile(filepath.Join(dir, scope+".html"), buf.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestGoalActivityOrder(t *testing.T) {
	at := func(n int64) time.Time { return time.Unix(n, 0) }
	b := []Bead{{ID: "a", Parent: "g", CreatedAt: at(1), UpdatedAt: at(999)}, {ID: "b", Parent: "g", CreatedAt: at(2)}, {ID: "c", Parent: "g", CreatedAt: at(2)}, {ID: "missing", Parent: "g", UpdatedAt: at(1000)}}
	h := map[string][]goalMark{"c": {goalMilestone("c", "x", "tested", "Examples pass", at(3))}}
	for order, want := range map[string]string{"": "c b a missing", "updated-desc": "c b a missing", "updated-asc": "a b c missing", "created-desc": "b c a missing", "created-asc": "a b c missing"} {
		groups := goalGroupTasks(b, h, order)
		var ids []string
		for _, r := range groups[0].Tasks {
			ids = append(ids, r.ID)
		}
		if got := strings.Join(ids, " "); got != want {
			t.Errorf("%s tasks %q, want %q", order, got, want)
		}
		separate := slices.Clone(b)
		for i := range separate {
			separate[i].Parent = "g-" + separate[i].ID
		}
		groups = goalGroupTasks(separate, h, order)
		ids = nil
		for _, g := range groups {
			ids = append(ids, g.Tasks[0].ID)
		}
		if got := strings.Join(ids, " "); got != want {
			t.Errorf("%s groups %q, want %q", order, got, want)
		}
	}
}

func TestGoalActivityMapping(t *testing.T) {
	visible := map[string]bool{"task": true}
	h := map[string][]goalMark{}
	at := time.Unix(100, 0)
	a := qmpEvent{Kind: qmpEventMessageDelivered, Subject: qmpSubject{Bead: "task", Message: "msg-000000000001"}, At: at, Audience: []string{qmpKindOperator}, Text: "identical private text"}
	b := a
	b.Subject.Message = "msg-000000000002"
	again := a
	again.ID = "redelivery"
	again.At = at.Add(time.Hour)
	noise := a
	noise.Kind = "tool.end"
	hidden := a
	hidden.Subject.Bead = "other"
	denied := a
	denied.Audience = []string{qmpKindWorker}
	denied.Subject.Message = "msg-000000000003"
	unbound := a
	unbound.Subject.Bead = ""
	unbound.Text = "mentions task"
	goalPromptMarks([]qmpEvent{again, a, b, hidden, noise, denied, unbound}, visible, h)
	if len(h) != 1 || len(h["task"]) != 2 || !h["task"][0].At.Equal(at) || strings.Contains(fmt.Sprint(h), "private text") {
		t.Fatalf("deliveries: %+v", h)
	}
	d := inboxDelegation{ID: "dlg-000000000001", Bead: "task", Goal: "Same goal", CreatedAt: at, Terminal: true, State: DelegationDone, FinishedAt: &at, UpdatedAt: at.Add(time.Hour), Summary: "later amendment"}
	other := d
	other.ID = "dlg-000000000002"
	noTask := d
	noTask.ID = "dlg-000000000003"
	noTask.Bead = ""
	noTask.Beads = []string{"task"}
	goalDelegationMarks(visible, []inboxDelegation{d, d, other, noTask}, h)
	marks := h["task"]
	if len(marks) != 6 || marks[2].Context != marks[4].Context || marks[3].Kind != "reply" || strings.Contains(fmt.Sprint(marks), "later amendment") {
		t.Fatalf("delegation mapping: %+v", marks)
	}
}

func TestGoalActivityRelationsAndGaps(t *testing.T) {
	b, h := goalFixture()
	b = append(b, Bead{ID: "demo.not-a-child", Title: "Mentions demo", Status: StatusBlocked, Dependencies: []Dependency{{Type: "blocks", DependsOn: "demo-examples"}}}, Bead{ID: "edge", Dependencies: []Dependency{{Type: "parent-child", DependsOn: "demo"}}})
	groups := goalGroupTasks(b, h, "")
	if len(groups) != 2 {
		t.Fatalf("groups %+v", groups)
	}
	for _, g := range groups {
		for _, task := range g.Tasks {
			switch task.ID {
			case "demo.not-a-child":
				if g.ID != "" || task.Blocker != "Blocked by demo-examples" || len(task.Marks) != 0 {
					t.Errorf("inferred relation/activity: %+v", task)
				}
			case "edge":
				if g.ID != "demo" {
					t.Error("lost explicit edge")
				}
			case "demo-fixture":
				if task.Marks[len(task.Marks)-1].Kind != "closed" {
					t.Error("missing closure")
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := goalTemplate.ExecuteTemplate(&buf, "tasks", makeGoalPage(goalRequestFrom(nil), nil)); err != nil || !strings.Contains(buf.String(), "No tasks available") {
		t.Fatal("empty view", err)
	}
}

func TestGoalActivityLegacyMilestonesAndPending(t *testing.T) {
	root := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", root)
	id := "demo-task"
	dir := filepath.Join(root, "cards", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	line := `{"bead":"demo-task","phase":"built","summary":"Fixture ready","at":"2026-04-07T09:40:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "milestones.jsonl"), []byte(line+"\n"+line+"\n"+`{"bead":"other","summary":"hidden"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cards := newInboxCardReader(context.Background())
	h := map[string][]goalMark{}
	if err := readGoalMilestones(context.Background(), cards, []string{id}, h); err != nil {
		t.Fatal(err)
	}
	marks := h[id]
	if len(marks) != 2 || marks[0].ID == marks[1].ID || marks[0].Context != "Fixture ready" {
		t.Fatalf("milestones %+v", marks)
	}
	b := Bead{ID: id, Status: StatusNeedsMe, Notes: "QUESTION: Select an example?\nOPTIONS:\n1. One\n2. Two\nCLASS: 1"}
	tasks := map[string]Bead{id: b}
	snap := inboxSnapshot{Questions: []inboxQuestion{{Bead: id}}}
	decision := DeskEventItem{File: "notice-id", DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Bead: id, Question: "Select an example?", At: time.Unix(321, 0), Clears: &InboxCondition{Kind: "needs_me", Bead: id, Key: asked(b)}}}
	goalDecisionMarks(tasks, snap, []DeskEventItem{decision, decision}, cards, h)
	if len(h[id]) != 3 || h[id][2].Kind != "decision" || !h[id][2].At.Equal(decision.At) {
		t.Fatalf("pending notice/card duplicated or misdated: %+v", h[id])
	}
	h = map[string][]goalMark{}
	goalDecisionMarks(tasks, snap, nil, cards, h)
	if len(h[id]) != 1 || !h[id][0].At.IsZero() {
		t.Fatalf("invented note timestamp: %+v", h[id])
	}
	b.Status = StatusClosed
	tasks[id] = b
	h = map[string][]goalMark{}
	goalDecisionMarks(tasks, snap, []DeskEventItem{decision}, cards, h)
	if len(h) != 0 {
		t.Fatal("closed task retained decision")
	}
}

func TestGoalActivityAttentionUsesCurrentWaits(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	at := time.Unix(321, 0)
	src := goalSources{cards: &inboxCardReader{}}
	for _, id := range []string{"snoozed", "answered", "active", "unreadable", "resolved", "readable", "quota", "external"} {
		status := StatusNeedsMe
		if id == "unreadable" || id == "resolved" || id == "readable" {
			status = StatusInProgress
		}
		if id == "external" {
			status = StatusBlocked
		}
		src.beads = append(src.beads, Bead{ID: id, Status: status, Notes: "QUESTION: Which sample?"})
	}
	for _, id := range []string{"unreadable", "resolved", "readable"} {
		src.notices = append(src.notices, DeskEventItem{File: "notice-" + id, DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Bead: id, Question: "Inspect the worker pane", At: at, Clears: &InboxCondition{Kind: "agent_blocked", Bead: id}}})
	}
	snap := inboxSnapshot{Questions: []inboxQuestion{{Bead: "active", Question: "Which sample?"}}, ParkedQuestions: []inboxQuestion{{Bead: "snoozed"}, {Bead: "quota"}}, Prompts: []inboxPrompt{{Bead: "readable", Hash: "current", Summary: "Current approval"}}, Fleet: []inboxFleetThread{{Bead: "answered", AgentStatus: "working"}, {Bead: "unreadable", AgentStatus: "blocked"}, {Bead: "resolved", AgentStatus: "working"}, {Bead: "readable", AgentStatus: "blocked"}, {Bead: "quota", QuotaWait: &inboxWorkerQuotaWait{Label: "Waiting on quota"}}}}
	rows := map[string]*goalTask{}
	for _, g := range src.groupsFor(snap, goalRequest{Scope: "attention"}) {
		for _, row := range g.Tasks {
			rows[row.ID] = row
		}
	}
	for _, id := range []string{"snoozed", "answered", "resolved"} {
		if rows[id] != nil || len(src.history[id]) != 0 {
			t.Errorf("%s has a stale wait: row=%v history=%v", id, rows[id], src.history[id])
		}
	}
	for _, id := range []string{"active", "unreadable", "readable", "quota", "external"} {
		if rows[id] == nil {
			t.Fatalf("missing current blocker %s", id)
		}
	}
	unreadable := rows["unreadable"]
	if len(unreadable.Marks) != 1 || unreadable.Marks[0].Kind != "decision" || unreadable.Blocker != "Inspect the worker pane" || !unreadable.Updated.Equal(at) {
		t.Errorf("unreadable prompt lost notice: %+v", unreadable)
	}
	if p := rows["readable"]; len(p.Marks) != 1 || p.Blocker != "Current approval" || !p.Updated.IsZero() {
		t.Errorf("stale notice superseded readable approval: %+v", p)
	}
}

// Exercise the scoped page where a former dashboard section now lives. Tests
// inspect HTTP output, never a bypass or a separately assembled card.
func activityTestHTML(t *testing.T, s *tapServer, scope string) string {
	t.Helper()
	r := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope="+scope, nil, nil, tapPhoneAddr)
	if r.Code != http.StatusOK {
		t.Fatalf("Activity %s: HTTP %d", scope, r.Code)
	}
	return r.Body.String()
}
func activityTestSection(t *testing.T, s *tapServer, scope string) *parsedHTMLNode {
	t.Helper()
	return parseHTMLSectionByMarker(t, activityTestHTML(t, s, scope), `<div id="activity"`)
}

func TestGoalActivityStandaloneExactConfirmation(t *testing.T) {
	now := time.Unix(1000, 0)
	key := []byte("synthetic-test-signing-key")
	hash := "12345678"
	tok, _, err := mintTapToken(key, layer2Target, hash, "2", now)
	if err != nil {
		t.Fatal(err)
	}
	path := "/tap/" + tok
	n := DeskEventItem{DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, Target: layer2Target, ExpectHash: hash, Question: "Choose the sample", TapLinks: []DeskTapLink{{Option: 1, URL: path}, {Option: 2, URL: "https://example.invalid" + path, Label: "Second"}, {Option: 2, URL: "/other"}}}}
	notes := goalOperatorNotices([]DeskEventItem{n}, nil, key, now)
	if len(notes) != 1 || notes[0].Task != "" || len(notes[0].Links) != 1 || notes[0].Links[0].Path != path {
		t.Fatal("did not preserve only the exact original target")
	}
	if links := goalConfirmLinks(n, key, now.Add(24*time.Hour)); len(links) != 0 {
		t.Fatal("refreshed expired option")
	}
}

func TestGoalActivityBusyUnrelatedTaskDoesNotDropPrompts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", root)
	if err := os.MkdirAll(eventsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	enc := json.NewEncoder(&log)
	at := time.Unix(456, 0)
	for i := 0; i < 605; i++ {
		task := "other"
		if i == 0 || i == 1 {
			task = "keep"
		}
		e := qmpEvent{V: 1, Seq: int64(i + 1), Kind: qmpEventMessageDelivered, Subject: qmpSubject{Bead: task, Message: fmt.Sprintf("msg-%012x", i+1)}, At: at, Audience: []string{qmpKindOperator}, Text: "same text"}
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(eventLogPath(), log.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	src := goalSources{beads: []Bead{{ID: "keep", CreatedAt: at.Add(-time.Hour)}}}
	src.prepare(inboxSnapshot{})
	row := goalGroupTasks(src.beads, src.history, "")[0].Tasks[0]
	if len(row.Marks) != 3 || !row.Updated.Equal(at) || row.Marks[1].ID == row.Marks[2].ID {
		t.Fatalf("lost retained events: %+v", row)
	}
}

func TestGoalActivityAuthenticatedReadOnlyPage(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", nil)
	reads := 0
	s.inbox.nonClosed = func() ([]Bead, error) {
		reads++
		return []Bead{{ID: "task-demo", Title: "<script>doNotExecute()</script>", Status: StatusOpen}}, nil
	}
	url := tapGuardName + "/desk?scope=goals"
	if rec := doDeskReq(s, "GET", url, nil, nil, "127.0.0.1:1234"); rec.Code != http.StatusForbidden || reads != 0 {
		t.Fatal("read before authentication", rec.Code)
	}
	if rec := doDeskReq(s, "POST", url, nil, nil, tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed || reads != 0 {
		t.Fatal("accepted write", rec.Code)
	}
	rec := doDeskReq(s, "GET", url, nil, nil, tapPhoneAddr)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "WORKSPACE / TRACKING") || !strings.Contains(body, "&lt;script&gt;") || strings.Contains(body, "<script>doNotExecute") || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(body, "nonce=\"") {
		t.Fatal("unsafe or missing page", rec.Code)
	}
	tapGuardDeniesFraming(t, "goal activity", rec)
	if rec := doDeskReq(s, "HEAD", url, nil, nil, tapPhoneAddr); rec.Code != 200 || rec.Body.Len() != 0 {
		t.Fatal("HEAD response", rec.Code)
	}
}
