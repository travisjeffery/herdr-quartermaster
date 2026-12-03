package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func delegatedConfig() Config {
	cfg := defaultConfig()
	cfg.CoordinatorMode = coordinatorModeDelegated
	return cfg
}

func structuredQuestion(class int, rec bool, critical bool) string {
	var b strings.Builder
	b.WriteString("worked on it\n")
	if critical {
		b.WriteString("CRITICAL: drops the table\n")
	}
	b.WriteString("QUESTION: Ship it?")
	if rec {
		b.WriteString(" Recommendation: 1 — tests are green")
	}
	b.WriteString("\nOPTIONS:\n1. Yes\n2. No\n")
	if class >= 0 {
		fmt.Fprintf(&b, "CLASS: %d — the merge\n", class)
	}
	return b.String()
}

func needsMeThread(id, notes string) Thread {
	return Thread{Bead: Bead{ID: id, Status: StatusNeedsMe, Notes: notes}}.derive()
}

func promptThread(id, hash, countdown string) Thread {
	p := &ApprovalPrompt{Lines: []string{"Bash command", "rm -rf build", "Do you want to proceed?"}, Options: []PromptOption{{Number: 1, Label: "Yes"}, {Number: 2, Label: "No"}}, Hash: hash, Countdown: countdown}
	return Thread{Bead: Bead{ID: id, Status: StatusInProgress}, Agent: &Agent{Name: agentName(id), Status: "blocked"}, Prompt: p}.derive()
}

func frontFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestFrontEventStoreRoundTrip(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if items, err := readFrontEvents(); err != nil || items != nil {
		t.Fatalf("empty store = %+v, %v", items, err)
	}
	if _, err := os.Stat(frontStateDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading created %s: %v", frontStateDir(), err)
	}
	class, rec := 7, 1
	decision := FrontEvent{
		Kind: FrontDecisionNeeded, Bead: "task.one", Class: &class, Question: "Ship it?",
		Options:        []InboxQuestionOption{{N: 1, Label: "Yes"}, {N: 2, Label: "No"}},
		Recommendation: &rec, ExpectHash: "abc123", Reason: frontReasonAboveDial,
		TapLinks: []FrontTapLink{{Option: 1, Label: "Yes", URL: "http://100.64.0.1:7777/tap/x", Expires: t0.Add(time.Hour)}},
		Source:   &FrontEventSource{File: "1-task-one-needs_you.json", Kind: EventNeedsYou, At: t0.Add(-time.Minute)},
		At:       t0, Clears: &InboxCondition{Kind: "needs_me", Bead: "task.one", Key: "k1"},
	}
	done := FrontEvent{Kind: FrontDelegationDone, DelegationID: "d-42", Beads: []string{"task.one", "task.two"}, Summary: "shipped", Evidence: []string{"https://example.test/pr/1"}, At: t0}
	failed := FrontEvent{Kind: FrontDelegationFailed, DelegationID: "d-43", Summary: "could not reproduce", At: t0}
	var files []string
	for _, e := range []FrontEvent{decision, done, failed} {
		file, err := writeFrontEvent(e)
		if err != nil {
			t.Fatalf("write %s: %v", e.Kind, err)
		}
		files = append(files, file)
	}
	want := []string{
		fmt.Sprintf("%d-task-one-decision_needed.json", t0.UnixNano()),
		fmt.Sprintf("%d-d-42-delegation_done.json", t0.UnixNano()),
		fmt.Sprintf("%d-d-43-delegation_failed.json", t0.UnixNano()),
	}
	if !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	for _, dir := range []string{frontStateDir(), frontEventsDir()} {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s not private: %v %v", dir, fi.Mode(), err)
		}
	}
	if fi, err := os.Stat(filepath.Join(frontEventsDir(), files[0])); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("event not private: %v", err)
	}
	items, err := readFrontEvents()
	if err != nil || len(items) != 3 {
		t.Fatalf("read = %+v, %v", items, err)
	}
	byFile := map[string]FrontEventItem{}
	for _, it := range items {
		byFile[it.File] = it
	}
	got := byFile[files[0]]
	if got.Kind != FrontDecisionNeeded || *got.Class != 7 || *got.Recommendation != 1 || got.ExpectHash != "abc123" ||
		len(got.TapLinks) != 1 || got.Source.Kind != EventNeedsYou || got.Clears.Key != "k1" || !got.At.Equal(t0) {
		t.Fatalf("decision round trip = %+v", got)
	}
	if d := byFile[files[1]]; d.DelegationID != "d-42" || !slices.Equal(d.Beads, []string{"task.one", "task.two"}) || d.Clears == nil || d.Clears.Kind != "manual" {
		t.Fatalf("delegation round trip = %+v", d)
	}

	// The same name never overwrites: the later event moves a nanosecond on.
	again, err := writeFrontEvent(done)
	if err != nil || again != fmt.Sprintf("%d-d-42-delegation_done.json", t0.UnixNano()+1) {
		t.Fatalf("collision = %q, %v", again, err)
	}

	cursor := fmt.Sprintf("%019d", t0.UnixNano())
	if !frontEventExists(cursor, t0) {
		t.Fatal("pending event not found by its watermark")
	}
	if frontEventExists(cursor, t0.Add(time.Second)) || frontEventExists(fmt.Sprintf("%019d", t0.UnixNano()+5), t0.Add(5)) {
		t.Fatal("a cursor without its exact event was accepted")
	}
	if n, err := frontEventsDoneFiles([]string{files[0], files[1], files[2]}); err != nil || n != 3 {
		t.Fatalf("archive = %d, %v", n, err)
	}
	if !frontEventExists(cursor, t0) {
		t.Fatal("archived event no longer certifies its watermark")
	}
	if items, _ := readFrontEvents(); len(items) != 1 || items[0].File != again {
		t.Fatalf("after archive = %+v", items)
	}
	for _, bad := range []string{"", ".", "../x.json", "sub/x.json", "x.txt"} {
		if _, err := frontEventsDoneFiles([]string{bad}); err == nil {
			t.Fatalf("archived invalid name %q", bad)
		}
	}
}

func TestFrontEventValidation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cases := map[string]FrontEvent{
		"unknown kind":           {Kind: "merged", Bead: "b-1", At: t0},
		"no time":                {Kind: FrontDecisionNeeded, Bead: "b-1"},
		"decision with no cause": {Kind: FrontDecisionNeeded, At: t0},
		"delegation without id":  {Kind: FrontDelegationDone, At: t0},
		"delegation id path":     {Kind: FrontDelegationFailed, DelegationID: "../../x", At: t0},
		"mismatched clears":      {Kind: FrontDecisionNeeded, Bead: "b-1", At: t0, Clears: &InboxCondition{Kind: "needs_me", Bead: "b-2"}},
	}
	for name, e := range cases {
		if _, err := writeFrontEvent(e); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if files := frontFiles(t, frontEventsDir()); len(files) != 0 {
		t.Fatalf("invalid events written: %v", files)
	}
}

func TestFrontNeedsMeHumanGated(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig() // standing level 4
	cases := []struct {
		name   string
		notes  string
		reason string
	}{
		{"within the dial", structuredQuestion(2, true, false), ""},
		{"at the dial", structuredQuestion(4, true, false), ""},
		{"run command", "RUN: aws sso login", frontReasonRunCommand},
		{"run beside a question", structuredQuestion(2, true, false) + "RUN: make deploy\n", frontReasonRunCommand},
		{"free text", "QUESTION: what should the banner say?", frontReasonUnstructured},
		{"critical", structuredQuestion(2, true, true), frontReasonCritical},
		{"no class", structuredQuestion(-1, true, false), frontReasonNoClass},
		{"no recommendation", structuredQuestion(2, false, false), frontReasonNoRecommendation},
		{"above the dial", structuredQuestion(6, true, false), frontReasonAboveDial},
		{"above standing", structuredQuestion(8, true, false), frontReasonAboveStanding},
	}
	for _, tc := range cases {
		reason, gated := needsMeHumanGated(cfg, Bead{ID: "b-1", Status: StatusNeedsMe, Notes: tc.notes})
		if reason != tc.reason || gated != (tc.reason != "") {
			t.Errorf("%s: needsMeHumanGated = %q, %v; want %q", tc.name, reason, gated, tc.reason)
		}
	}
}

func TestRouteFrontEventsOnlyHumanGated(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	now := t0.Add(10 * time.Minute)
	threads := []Thread{
		needsMeThread("run-1", "RUN: aws sso login --profile admin"),
		needsMeThread("dial-1", structuredQuestion(6, true, false)),
		needsMeThread("ok-1", structuredQuestion(2, true, false)),
		promptThread("prompt-old", "h-old", ""),
		promptThread("prompt-new", "h-new", ""),
		promptThread("deny-1", "h-deny", "29 seconds"),
		{Bead: Bead{ID: "pr-1", Status: StatusInProgress}},
	}
	var items []InboxItem
	add := func(th Thread, kind EventKind, at time.Time) {
		it := inboxFixture(t, Event{Bead: th.Bead.ID, Kind: kind, Summary: string(kind) + " " + th.Bead.ID, At: at, Clears: eventCondition(th, kind)})
		items = append(items, it)
	}
	for _, th := range threads[:3] {
		add(th, EventNeedsYou, t0)
	}
	add(threads[3], EventNeedsYou, now.Add(-2*time.Minute))
	add(threads[4], EventNeedsYou, now.Add(-10*time.Second))
	add(threads[5], EventNeedsYou, now.Add(-time.Second))
	add(threads[6], EventBreaker, t0.Add(time.Second))
	add(threads[6], EventUnsafeAutoMerge, t0.Add(2*time.Second))
	add(Thread{}, EventLeaseExpired, t0.Add(3*time.Second))
	// Routine churn never reaches the front session.
	for i, kind := range []EventKind{EventMerged, "closed", EventReadyForReview, EventReviewBump, EventOrphanFinish, EventReviewPassed, EventUnblocked, EventFailing, EventReady, EventFinished, EventAgentGone, EventReviewNeeded, EventReviewFeedback, EventCouncilDone, EventLikelyStale, EventAutoClosed, EventScheduleDue} {
		add(threads[6], kind, t0.Add(time.Duration(10+i)*time.Second))
	}
	all, err := readInbox()
	if err != nil {
		t.Fatal(err)
	}
	var tapped []string
	tap := func(th Thread, e FrontEvent) []FrontTapLink {
		tapped = append(tapped, th.Bead.ID)
		return []FrontTapLink{{Option: 1, Label: "Yes", URL: "http://tap/" + th.Bead.ID}}
	}
	wrote, err := routeFrontEvents(cfg, threads, all, now, tap)
	if err != nil {
		t.Fatal(err)
	}
	front, err := readFrontEvents()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]FrontEventItem{}
	for _, it := range front {
		if it.Kind != FrontDecisionNeeded || it.Source == nil {
			t.Fatalf("unexpected front event %+v", it)
		}
		got[it.Bead+"/"+string(it.Source.Kind)] = it
	}
	want := map[string]string{
		"run-1/needs_you":        frontReasonRunCommand,
		"dial-1/needs_you":       frontReasonAboveDial,
		"prompt-old/needs_you":   frontReasonPrompt,
		"deny-1/needs_you":       frontReasonClassifierDenial,
		"pr-1/breaker_tripped":   frontReasonBreakerTripped,
		"pr-1/unsafe_auto_merge": frontReasonUnsafeAutoMerge,
		"/lease_expired":         frontReasonLeaseExpired,
	}
	if len(got) != len(want) || len(wrote) != len(want) {
		t.Fatalf("routed %d (%v), want %d: %v", len(got), wrote, len(want), keysOf(got))
	}
	for key, reason := range want {
		it, ok := got[key]
		if !ok || it.Reason != reason {
			t.Errorf("%s: routed %v with reason %q, want %q", key, ok, it.Reason, reason)
			continue
		}
		if d := it.At.Sub(now); d < 0 || d >= time.Microsecond {
			t.Errorf("%s: At = %v, want the routing time %v", key, it.At, now)
		}
		if it.Clears == nil || it.Clears.Bead != it.Bead {
			t.Errorf("%s: clears = %+v", key, it.Clears)
		}
	}
	if q := got["run-1/needs_you"]; q.Question != "RUN: aws sso login --profile admin" || q.Class != nil {
		t.Errorf("RUN decision = %+v", q)
	}
	dial := got["dial-1/needs_you"]
	wantHash, _ := parseNeedsMeQuestion(threads[1].Bead.Notes)
	if dial.Class == nil || *dial.Class != 6 || dial.Recommendation == nil || *dial.Recommendation != 1 ||
		len(dial.Options) != 2 || dial.ExpectHash != wantHash.Hash || !strings.Contains(dial.Question, "Ship it?") || len(dial.TapLinks) != 1 {
		t.Errorf("above-dial decision = %+v", dial)
	}
	if p := got["prompt-old/needs_you"]; p.ExpectHash != "h-old" || p.Class != nil || !strings.Contains(p.Question, "rm -rf build") || len(p.Options) != 2 {
		t.Errorf("prompt decision = %+v", p)
	}
	if d := got["deny-1/needs_you"]; d.Class == nil || *d.Class != frontClassifierDenialClass || d.ExpectHash != "h-deny" {
		t.Errorf("classifier denial = %+v", d)
	}
	if lease := got["/lease_expired"]; lease.Clears.Kind != "manual" {
		t.Errorf("global lease clears = %+v", lease.Clears)
	}
	if slices.Contains(tapped, "pr-1") || !slices.Contains(tapped, "dial-1") {
		t.Errorf("tap minted for %v", tapped)
	}

	// Each item escalates once, however many ticks it stays in the inbox.
	if again, err := routeFrontEvents(cfg, threads, all, now.Add(time.Second), tap); err != nil || len(again) != 0 {
		t.Fatalf("second pass wrote %v, %v", again, err)
	}
	// Once its grace ends, the younger prompt escalates too.
	later := now.Add(cfg.escalatePromptAfter())
	again, err := routeFrontEvents(cfg, threads, all, later, tap)
	if err != nil || len(again) != 1 || !strings.Contains(again[0], "prompt-new") {
		t.Fatalf("after grace wrote %v, %v", again, err)
	}
	// The routed index forgets items that left the inbox.
	var keep []InboxItem
	for _, it := range all {
		if it.Bead == "run-1" {
			keep = append(keep, it)
		}
	}
	if _, err := routeFrontEvents(cfg, threads, keep, later, tap); err != nil {
		t.Fatal(err)
	}
	r, err := loadFrontRouted()
	if err != nil || len(r.Routed) != 1 {
		t.Fatalf("routed index = %+v, %v", r, err)
	}
}

func keysOf[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestRouteFrontEventsDeduplicatesOneQuestion(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	th := needsMeThread("b-1", "RUN: make deploy")
	c := eventCondition(th, EventNeedsYou)
	inboxFixture(t, Event{Bead: "b-1", Kind: EventNeedsYou, At: t0, Clears: c})
	inboxFixture(t, Event{Bead: "b-1", Kind: EventNeedsYou, At: t0.Add(time.Second), Clears: c})
	items, _ := readInbox()
	wrote, err := routeFrontEvents(cfg, []Thread{th}, items, t0.Add(time.Minute), nil)
	if err != nil || len(wrote) != 1 {
		t.Fatalf("wrote %v, %v; want one event for one question", wrote, err)
	}
	r, _ := loadFrontRouted()
	if len(r.Routed) != 2 || r.Routed[items[0].File] != wrote[0] || r.Routed[items[1].File] != wrote[0] {
		t.Fatalf("routed index = %+v", r.Routed)
	}
}

func TestRouteFrontEventsSkipsUnobservedAndStale(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	gated := needsMeThread("b-1", "RUN: make deploy")
	c := eventCondition(gated, EventNeedsYou)
	inboxFixture(t, Event{Bead: "b-1", Kind: EventNeedsYou, At: t0, Clears: c})
	prompt := promptThread("b-2", "h-1", "")
	inboxFixture(t, Event{Bead: "b-2", Kind: EventNeedsYou, At: t0, Clears: eventCondition(prompt, EventNeedsYou)})
	items, _ := readInbox()
	now := t0.Add(time.Hour)
	// Not observed this tick: nothing to show yet.
	if wrote, err := routeFrontEvents(cfg, nil, items, now, nil); err != nil || len(wrote) != 0 {
		t.Fatalf("unobserved threads routed %v, %v", wrote, err)
	}
	// The question was answered and the prompt replaced: neither escalates.
	answered := needsMeThread("b-1", "RUN: make deploy\nRAN: make deploy -> ok")
	answered.Bead.Status = StatusInProgress
	replaced := promptThread("b-2", "h-2", "")
	if wrote, err := routeFrontEvents(cfg, []Thread{answered, replaced}, items, now, nil); err != nil || len(wrote) != 0 {
		t.Fatalf("resolved items routed %v, %v", wrote, err)
	}
	// A worker working again after asking has not reached the operator yet.
	working := gated
	working.Agent = &Agent{Status: "working"}
	if wrote, err := routeFrontEvents(cfg, []Thread{working}, items, now, nil); err != nil || len(wrote) != 0 {
		t.Fatalf("answered-in-pane question routed %v, %v", wrote, err)
	}
	if _, err := os.Stat(frontEventsDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no escalation, yet %s exists: %v", frontEventsDir(), err)
	}
}

func TestReconcileFrontEventsClearsResolvedDecisions(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	question := needsMeThread("q-1", structuredQuestion(6, true, false))
	prompt := promptThread("p-1", "h-1", "")
	run := needsMeThread("r-1", "RUN: make deploy")
	for _, th := range []Thread{question, prompt, run} {
		inboxFixture(t, Event{Bead: th.Bead.ID, Kind: EventNeedsYou, At: t0, Clears: eventCondition(th, EventNeedsYou)})
	}
	items, _ := readInbox()
	threads := []Thread{question, prompt, run}
	if wrote, err := routeFrontEvents(cfg, threads, items, t0.Add(time.Hour), nil); err != nil || len(wrote) != 3 {
		t.Fatalf("wrote %v, %v", wrote, err)
	}
	if _, err := writeFrontEvent(FrontEvent{Kind: FrontDelegationDone, DelegationID: "d-1", Summary: "done", At: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Still live: nothing clears.
	if n, err := reconcileFrontEvents(threads, nil); err != nil || n != 0 {
		t.Fatalf("live decisions archived: %d, %v", n, err)
	}
	// A tap / board / quartermaster answer resolves the question (the bead
	// returns to in_progress), the coordinator or operator answers the
	// prompt (the worker runs again), and a job closes the RUN bead.
	answered := question
	answered.Bead.Status = StatusInProgress
	resumed := prompt
	resumed.Agent = &Agent{Name: prompt.Agent.Name, Status: "working"}
	resumed.Prompt = nil
	show := func(id string) (Bead, error) {
		if id == "r-1" {
			return Bead{ID: "r-1", Status: StatusClosed}, nil
		}
		return Bead{}, errors.New("unexpected show " + id)
	}
	n, err := reconcileFrontEvents([]Thread{answered.derive(), resumed.derive()}, show)
	if err != nil || n != 3 {
		t.Fatalf("resolved decisions archived %d, %v; want 3", n, err)
	}
	left, _ := readFrontEvents()
	if len(left) != 1 || left[0].Kind != FrontDelegationDone {
		t.Fatalf("left = %+v; delegation results wait to be acknowledged", left)
	}
	if done := frontFiles(t, frontEventsDoneDir()); len(done) != 3 {
		t.Fatalf("archive = %v", done)
	}
}

func TestFrontEventsDirectModeHasNoSideEffects(t *testing.T) {
	tk, st, dir := inboxTickerFixture(t)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"needs_me","notes":"RUN: make deploy"}]`)
	th := needsMeThread("task-one", "RUN: make deploy")
	inboxFixture(t, Event{Bead: "task-one", Kind: EventNeedsYou, At: t0, Clears: eventCondition(th, EventNeedsYou)})
	inboxFixture(t, Event{Bead: "task-one", Kind: EventBreaker, At: t0.Add(time.Second)})
	st.Threads["task-one"] = Snapshot{NeedsMe: true, Group: GroupNeedsYou}
	for range 2 {
		if err := tk.once(st); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(frontStateDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("direct mode created %s: %v", frontStateDir(), err)
	}
	if st.Front != nil {
		t.Fatalf("direct mode recorded front wake state %+v", st.Front)
	}
	b, err := json.Marshal(*st)
	if err != nil || strings.Contains(string(b), `"front"`) {
		t.Fatalf("direct-mode state carries a front key: %s", b)
	}
	if items, _ := readInbox(); len(items) != 2 {
		t.Fatalf("inbox = %+v; direct mode keeps every item for the coordinator", items)
	}
	if lines := logLines(t, dir, "herdr"); slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, frontNotice) }) {
		t.Fatalf("direct mode woke a front session: %v", lines)
	}
}

func TestFrontEventsDelegatedTickerLifecycle(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	tk.cfg.CoordinatorMode = coordinatorModeDelegated
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"needs_me","notes":"RUN: make deploy"},{"id":"task-two","status":"in_progress"}]`)
	th := needsMeThread("task-one", "RUN: make deploy")
	inboxFixture(t, Event{Bead: "task-one", Kind: EventNeedsYou, At: t0, Clears: eventCondition(th, EventNeedsYou)})
	inboxFixture(t, Event{Bead: "task-two", Kind: EventMerged, At: t0.Add(time.Second)})
	inboxFixture(t, Event{Bead: "task-two", Kind: EventReadyForReview, At: t0.Add(2 * time.Second)})
	st.Threads["task-one"] = Snapshot{NeedsMe: true, Group: GroupNeedsYou}
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	front, err := readFrontEvents()
	if err != nil || len(front) != 1 || front[0].Bead != "task-one" || front[0].Reason != frontReasonRunCommand || front[0].Question != "RUN: make deploy" {
		t.Fatalf("front inbox = %+v, %v", front, err)
	}
	// The inbox itself is untouched: the background coordinator still sees
	// every item, routine ones included.
	if items, _ := readInbox(); !slices.ContainsFunc(items, func(it InboxItem) bool { return it.Kind == EventMerged }) {
		t.Fatalf("inbox lost routine items: %+v", items)
	}
	if st.Front == nil {
		t.Fatal("delegated mode recorded no front wake state")
	}
	// The operator ran it and answered: the bead is back in progress, and
	// the next tick clears the decision from the front inbox.
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"in_progress","notes":"RUN: make deploy\nRAN: make deploy -> ok"},{"id":"task-two","status":"in_progress"}]`)
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	if front, _ := readFrontEvents(); len(front) != 0 {
		t.Fatalf("resolved decision still pending: %+v", front)
	}
	if done := frontFiles(t, frontEventsDoneDir()); len(done) != 1 {
		t.Fatalf("archive = %v", done)
	}
}
