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

func deskFiles(t *testing.T, dir string) []string {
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

func TestDeskEventStoreRoundTrip(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if items, err := readDeskEvents(); err != nil || items != nil {
		t.Fatalf("empty store = %+v, %v", items, err)
	}
	if _, err := os.Stat(deskStateDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading created %s: %v", deskStateDir(), err)
	}
	class, rec := 7, 1
	decision := DeskEvent{
		Kind: DeskDecisionNeeded, Bead: "task.one", Class: &class, Question: "Ship it?",
		Options:        []InboxQuestionOption{{N: 1, Label: "Yes"}, {N: 2, Label: "No"}},
		Recommendation: &rec, ExpectHash: "abc123", Reason: needsMeGateAboveLevel,
		TapLinks: []DeskTapLink{{Option: 1, Label: "Yes", URL: "http://100.64.0.1:7777/tap/x", Expires: t0.Add(time.Hour)}},
		Source:   &DeskEventSource{File: "1-task-one-needs_you.json", Kind: EventNeedsYou, At: t0.Add(-time.Minute)},
		At:       t0, Clears: &InboxCondition{Kind: "needs_me", Bead: "task.one", Key: "k1"},
	}
	done := DeskEvent{Kind: DeskDelegationDone, DelegationID: "d-42", Beads: []string{"task.one", "task.two"}, Summary: "shipped", Evidence: []string{"https://example.test/pr/1"}, At: t0}
	failed := DeskEvent{Kind: DeskDelegationFailed, DelegationID: "d-43", Summary: "could not reproduce", At: t0}
	var files []string
	for _, e := range []DeskEvent{decision, done, failed} {
		file, err := writeDeskEvent(e)
		if err != nil {
			t.Fatalf("write %s: %v", e.Kind, err)
		}
		files = append(files, file)
	}
	// One time given three times: each is stamped past the last.
	want := []string{
		fmt.Sprintf("%d-task-one-decision_needed.json", t0.UnixNano()),
		fmt.Sprintf("%d-d-42-delegation_done.json", t0.UnixNano()+1),
		fmt.Sprintf("%d-d-43-delegation_failed.json", t0.UnixNano()+2),
	}
	if !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	for _, dir := range []string{deskStateDir(), deskEventsDir()} {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s not private: %v %v", dir, fi.Mode(), err)
		}
	}
	if fi, err := os.Stat(filepath.Join(deskEventsDir(), files[0])); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("event not private: %v", err)
	}
	items, err := readDeskEvents()
	if err != nil || len(items) != 3 {
		t.Fatalf("read = %+v, %v", items, err)
	}
	byFile := map[string]DeskEventItem{}
	for _, it := range items {
		byFile[it.File] = it
	}
	got := byFile[files[0]]
	if got.Kind != DeskDecisionNeeded || *got.Class != 7 || *got.Recommendation != 1 || got.ExpectHash != "abc123" ||
		len(got.TapLinks) != 1 || got.Source.Kind != EventNeedsYou || got.Clears.Key != "k1" || !got.At.Equal(t0) {
		t.Fatalf("decision round trip = %+v", got)
	}
	if d := byFile[files[1]]; d.DelegationID != "d-42" || !slices.Equal(d.Beads, []string{"task.one", "task.two"}) || d.Clears == nil || d.Clears.Kind != "manual" {
		t.Fatalf("delegation round trip = %+v", d)
	}

	// A later write at an earlier time is stamped past the newest.
	again, err := writeDeskEvent(done)
	if err != nil || again != fmt.Sprintf("%d-d-42-delegation_done.json", t0.UnixNano()+3) {
		t.Fatalf("stale write = %q, %v", again, err)
	}

	cursor := fmt.Sprintf("%019d", t0.UnixNano())
	if !deskEventExists(cursor, t0) {
		t.Fatal("pending event not found by its watermark")
	}
	if deskEventExists(cursor, t0.Add(time.Second)) || deskEventExists(fmt.Sprintf("%019d", t0.UnixNano()+5), t0.Add(5)) {
		t.Fatal("a cursor without its exact event was accepted")
	}
	if n, err := deskEventsDoneFiles([]string{files[0], files[1], files[2]}); err != nil || n != 3 {
		t.Fatalf("archive = %d, %v", n, err)
	}
	if !deskEventExists(cursor, t0) {
		t.Fatal("archived event no longer certifies its watermark")
	}
	if items, _ := readDeskEvents(); len(items) != 1 || items[0].File != again {
		t.Fatalf("after archive = %+v", items)
	}
	for _, bad := range []string{"", ".", "../x.json", "sub/x.json", "x.txt"} {
		if _, err := deskEventsDoneFiles([]string{bad}); err == nil {
			t.Fatalf("archived invalid name %q", bad)
		}
	}
}

func TestDeskEventValidation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cases := map[string]DeskEvent{
		"unknown kind":           {Kind: "merged", Bead: "b-1", At: t0},
		"no time":                {Kind: DeskDecisionNeeded, Bead: "b-1"},
		"decision with no cause": {Kind: DeskDecisionNeeded, At: t0},
		"delegation without id":  {Kind: DeskDelegationDone, At: t0},
		"delegation id path":     {Kind: DeskDelegationFailed, DelegationID: "../../x", At: t0},
		"mismatched clears":      {Kind: DeskDecisionNeeded, Bead: "b-1", At: t0, Clears: &InboxCondition{Kind: "needs_me", Bead: "b-2"}},
	}
	for name, e := range cases {
		if _, err := writeDeskEvent(e); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if files := deskFiles(t, deskEventsDir()); len(files) != 0 {
		t.Fatalf("invalid events written: %v", files)
	}
}

func liveInput(threads ...Thread) deskRouteInput {
	return deskRouteInput{threads: threads}
}

func deskByKey(t *testing.T) map[string]DeskEventItem {
	t.Helper()
	items, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]DeskEventItem{}
	for _, it := range items {
		if it.Kind != DeskDecisionNeeded {
			continue
		}
		if _, dup := out[it.Key]; dup {
			t.Fatalf("decision %s escalated twice", it.Key)
		}
		out[it.Key] = it
	}
	return out
}

func TestRouteDeskEventsFromLiveState(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	cfg.Gates.Mode = gateModeStrict
	start := t0
	promptAfter := cfg.promptDebounce() + cfg.escalatePromptAfter()
	working := needsMeThread("working-1", "RUN: make deploy")
	working.Agent = &Agent{Status: "working"} // still in the turn that asked
	unknown := promptThread("unknown-1", "h-unknown", "")
	unknown.AgentUnknown = true
	threads := []Thread{
		needsMeThread("run-1", "RUN: aws sso login --profile admin"),
		needsMeThread("dial-1", structuredQuestion(6, true, false)),
		needsMeThread("crit-1", structuredQuestion(2, true, true)),
		needsMeThread("ok-1", structuredQuestion(2, true, false)),
		promptThread("prompt-1", "h-1", ""),
		promptThread("deny-1", "h-deny", "29 seconds"),
		{Bead: Bead{ID: "blocked-1", Status: StatusInProgress}, Agent: &Agent{Status: "blocked"}},
		{Bead: Bead{ID: "busy-1", Status: StatusInProgress}, Agent: &Agent{Status: "working"}},
		working,
		unknown,
	}
	var tapped []string
	in := liveInput(threads...)
	in.tap = func(th Thread, e DeskEvent) []DeskTapLink {
		tapped = append(tapped, th.Bead.ID)
		return []DeskTapLink{{Option: 1, Label: "Yes", URL: "http://tap/" + th.Bead.ID}}
	}
	// No inbox item exists for any of these: decisions come from live state.
	if _, err := routeDeskEvents(cfg, in, start); err != nil {
		t.Fatal(err)
	}
	got := deskByKey(t)
	want := map[string]string{
		"needs_me|run-1|" + asked(threads[0].Bead):  needsMeGateRunCommand,
		"needs_me|dial-1|" + asked(threads[1].Bead): needsMeGateAboveLevel,
		"needs_me|crit-1|" + asked(threads[2].Bead): needsMeGateCritical,
		"prompt|deny-1|h-deny":                      deskReasonClassifierDenial,
	}
	if !slices.Equal(keysOf(got), keysOf(want)) {
		t.Fatalf("escalated at once %v, want %v", keysOf(got), keysOf(want))
	}
	for key, reason := range want {
		// Stamped now, each a nanosecond past the one before it.
		if it := got[key]; it.Reason != reason || it.At.Before(start) || it.At.Sub(start) >= time.Microsecond || it.Clears == nil || it.Clears.Bead != it.Bead || it.Source != nil {
			t.Errorf("%s = %+v, want reason %q stamped %v", key, it, reason, start)
		}
	}
	if q := got["needs_me|run-1|"+asked(threads[0].Bead)]; q.Question != "RUN: aws sso login --profile admin" || q.Class != nil {
		t.Errorf("RUN decision = %+v", q)
	}
	dial := got["needs_me|dial-1|"+asked(threads[1].Bead)]
	q, _ := parseNeedsMeQuestion(threads[1].Bead.Notes)
	if dial.Class == nil || *dial.Class != 6 || dial.Recommendation == nil || *dial.Recommendation != 1 || len(dial.Options) != 2 ||
		dial.ExpectHash != q.Hash || dial.Clears.Kind != "needs_me" || dial.Clears.Key != asked(threads[1].Bead) || len(dial.TapLinks) != 1 {
		t.Errorf("above-dial decision = %+v", dial)
	}
	if d := got["prompt|deny-1|h-deny"]; d.Class == nil || *d.Class != deskClassifierDenialClass || d.ExpectHash != "h-deny" || d.Clears.Kind != "prompt" || d.Clears.Key != "h-deny" {
		t.Errorf("classifier denial = %+v", d)
	}

	// The prompt and the unreadable block wait out the debounce and grace.
	if wrote, err := routeDeskEvents(cfg, in, start.Add(promptAfter-time.Second)); err != nil || len(wrote) != 0 {
		t.Fatalf("before the grace wrote %v, %v", wrote, err)
	}
	wrote, err := routeDeskEvents(cfg, in, start.Add(promptAfter))
	if err != nil || len(wrote) != 2 {
		t.Fatalf("after the grace wrote %v, %v", wrote, err)
	}
	got = deskByKey(t)
	if p := got["prompt|prompt-1|h-1"]; p.Reason != deskReasonPrompt || p.ExpectHash != "h-1" || !strings.Contains(p.Question, "rm -rf build") || len(p.Options) != 2 {
		t.Errorf("prompt decision = %+v", p)
	}
	if b := got["agent_blocked|blocked-1|"]; b.Reason != deskReasonAgentBlocked || b.Clears.Kind != "agent_blocked" {
		t.Errorf("blocked decision = %+v", b)
	}
	// The question the background coordinator may answer reaches the desk
	// only once its deadline passes unanswered.
	if wrote, err := routeDeskEvents(cfg, in, start.Add(cfg.escalateNeedsMeAfter()-time.Second)); err != nil || len(wrote) != 0 {
		t.Fatalf("before the deadline wrote %v, %v", wrote, err)
	}
	wrote, err = routeDeskEvents(cfg, in, start.Add(cfg.escalateNeedsMeAfter()))
	if err != nil || len(wrote) != 1 || !strings.Contains(wrote[0], "ok-1") {
		t.Fatalf("after the deadline wrote %v, %v", wrote, err)
	}
	if ok := deskByKey(t)["needs_me|ok-1|"+asked(threads[3].Bead)]; ok.Reason != deskReasonDeadline || ok.Class == nil || *ok.Class != 2 {
		t.Errorf("deadline decision = %+v", ok)
	}
	// Never: a working agent, a busy worker, an unobserved one, and taps
	// for decisions with nothing to answer.
	for _, key := range keysOf(deskByKey(t)) {
		for _, never := range []string{"busy-1", "working-1", "unknown-1"} {
			if strings.Contains(key, "|"+never+"|") {
				t.Errorf("escalated %s", key)
			}
		}
	}
	if slices.Contains(tapped, "run-1") || slices.Contains(tapped, "blocked-1") || !slices.Contains(tapped, "dial-1") {
		t.Errorf("tap minted for %v", tapped)
	}
	// Each decision escalates once, however long it stays live.
	if wrote, err := routeDeskEvents(cfg, in, start.Add(24*time.Hour)); err != nil || len(wrote) != 0 {
		t.Fatalf("re-escalated %v, %v", wrote, err)
	}
}

// The background coordinator archiving a live prompt's inbox item during the
// grace (an early or bare `quartermaster inbox done`) must not lose it.
func TestRouteDeskEventsPromptSurvivesArchivedInboxItem(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	th := promptThread("p-1", "h-1", "")
	inboxFixture(t, Event{Bead: "p-1", Kind: EventNeedsYou, At: t0, Clears: eventCondition(th, EventNeedsYou)})
	if wrote, err := routeDeskEvents(cfg, liveInput(th), t0); err != nil || len(wrote) != 0 {
		t.Fatalf("inside the grace wrote %v, %v", wrote, err)
	}
	if n, err := inboxDone(nil); err != nil || n != 1 {
		t.Fatalf("archive = %d, %v", n, err)
	}
	after := cfg.promptDebounce() + cfg.escalatePromptAfter()
	wrote, err := routeDeskEvents(cfg, liveInput(th), t0.Add(after))
	if err != nil || len(wrote) != 1 {
		t.Fatalf("archived prompt not escalated: %v, %v", wrote, err)
	}
	if got := deskByKey(t)["prompt|p-1|h-1"]; got.ExpectHash != "h-1" {
		t.Fatalf("escalated %+v", got)
	}
	// A replaced prompt is a new decision with a fresh clock.
	next := promptThread("p-1", "h-2", "")
	if wrote, err := routeDeskEvents(cfg, liveInput(next), t0.Add(after+time.Second)); err != nil || len(wrote) != 0 {
		t.Fatalf("replacement escalated early: %v, %v", wrote, err)
	}
	if wrote, err := routeDeskEvents(cfg, liveInput(next), t0.Add(2*after+time.Second)); err != nil || len(wrote) != 1 {
		t.Fatalf("replacement not escalated: %v, %v", wrote, err)
	}
}

func TestRouteDeskEventsClocksSurviveRestartAndReset(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	five := 300
	cfg.DelegatedConfig.EscalateNeedsMeSeconds = &five
	th := needsMeThread("ok-1", structuredQuestion(2, true, false))
	if _, err := routeDeskEvents(cfg, liveInput(th), t0); err != nil {
		t.Fatal(err)
	}
	// The first-seen time is durable: a restarted ticker keeps the clock.
	mem, err := loadDeskEscalations()
	if err != nil || len(mem.Seen) != 1 {
		t.Fatalf("escalations = %+v, %v", mem, err)
	}
	if wrote, _ := routeDeskEvents(cfg, liveInput(th), t0.Add(4*time.Minute)); len(wrote) != 0 {
		t.Fatalf("escalated before the configured deadline: %v", wrote)
	}
	// Answered in time: the clock is forgotten, and a new question starts
	// its own.
	answered := th
	answered.Bead.Status = StatusInProgress
	if _, err := routeDeskEvents(cfg, liveInput(answered), t0.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if mem, _ := loadDeskEscalations(); len(mem.Seen) != 0 || len(mem.Routed) != 0 {
		t.Fatalf("resolved decision kept: %+v", mem)
	}
	again := needsMeThread("ok-1", structuredQuestion(2, true, false)+"\nQUESTION: And the docs? Recommendation: 2\nOPTIONS:\n1. Now\n2. Later\nCLASS: 1\n")
	if wrote, _ := routeDeskEvents(cfg, liveInput(again), t0.Add(6*time.Minute)); len(wrote) != 0 {
		t.Fatalf("new question inherited the old clock: %v", wrote)
	}
	if wrote, _ := routeDeskEvents(cfg, liveInput(again), t0.Add(11*time.Minute)); len(wrote) != 1 {
		t.Fatalf("new question missed its deadline: %v", wrote)
	}
	// 0 escalates every question at once.
	zero := 0
	cfg.DelegatedConfig.EscalateNeedsMeSeconds = &zero
	other := needsMeThread("ok-2", structuredQuestion(1, true, false))
	if wrote, _ := routeDeskEvents(cfg, liveInput(other), t0.Add(time.Hour)); len(wrote) != 1 {
		t.Fatalf("escalate_needs_me_seconds = 0 waited: %v", wrote)
	}
}

func TestRouteDeskEventsSkipsSnoozedAndUnobserved(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	snoozed := needsMeThread("s-1", "RUN: make deploy")
	in := liveInput(snoozed)
	in.snoozes = SnoozeState{Version: 1, Beads: map[string]SnoozeEntry{"s-1": {Until: t0.Add(time.Hour), CreatedAt: t0}}}
	if wrote, err := routeDeskEvents(cfg, in, t0); err != nil || len(wrote) != 0 {
		t.Fatalf("snoozed question escalated: %v, %v", wrote, err)
	}
	if wrote, _ := routeDeskEvents(cfg, in, t0.Add(2*time.Hour)); len(wrote) != 1 {
		t.Fatalf("question not escalated once the snooze ended: %v", wrote)
	}
	// A prompt whose worker partial discovery missed keeps its clock.
	p := promptThread("p-1", "h-1", "")
	if _, err := routeDeskEvents(cfg, liveInput(p), t0); err != nil {
		t.Fatal(err)
	}
	missed := p
	missed.AgentUnknown = true
	if _, err := routeDeskEvents(cfg, liveInput(missed), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if mem, _ := loadDeskEscalations(); mem.Seen["prompt|p-1|h-1"] != t0 {
		t.Fatalf("unobserved worker lost its clock: %+v", mem.Seen)
	}
	if wrote, _ := routeDeskEvents(cfg, liveInput(p), t0.Add(cfg.promptDebounce()+cfg.escalatePromptAfter())); len(wrote) != 1 {
		t.Fatalf("prompt not escalated on its original clock: %v", wrote)
	}
}

// A lost save of the router's memory must not escalate a decision twice:
// the pending desk event's key deduplicates it, unkeyed blocks included.
func TestRouteDeskEventsDeduplicatesAcrossLostMemory(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	blocked := Thread{Bead: Bead{ID: "b-1", Status: StatusInProgress}, Agent: &Agent{Status: "blocked"}}
	run := needsMeThread("r-1", "RUN: make deploy")
	in := liveInput(blocked, run)
	if _, err := routeDeskEvents(cfg, in, t0); err != nil {
		t.Fatal(err)
	}
	late := t0.Add(cfg.promptDebounce() + cfg.escalatePromptAfter())
	if wrote, err := routeDeskEvents(cfg, in, late); err != nil || len(wrote) != 1 {
		t.Fatalf("blocked worker not escalated: %v, %v", wrote, err)
	}
	if err := os.Remove(deskEscalationsPath()); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if wrote, err := routeDeskEvents(cfg, in, late.Add(time.Duration(i+1)*time.Hour)); err != nil || len(wrote) != 0 {
			t.Fatalf("re-escalated after losing memory: %v, %v", wrote, err)
		}
	}
	if got := deskByKey(t); len(got) != 2 {
		t.Fatalf("desk = %v", keysOf(got))
	}
}

func TestRouteDeskEventsAlertsIncludingArchived(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	now := t0.Add(time.Hour)
	open := Thread{Bead: Bead{ID: "pr-1", Status: StatusInProgress}}
	inboxFixture(t, Event{Bead: "pr-1", Kind: EventBreaker, Summary: "breaker tripped", At: now.Add(-time.Minute)})
	inboxFixture(t, Event{Bead: "", Kind: EventLeaseExpired, Summary: "lease expired", At: now.Add(-2 * time.Minute)})
	unsafe := inboxFixture(t, Event{Bead: "pr-1", Kind: EventUnsafeAutoMerge, Summary: "unsafe auto-merge", At: now.Add(-3 * time.Minute)})
	inboxFixture(t, Event{Bead: "pr-1", Kind: EventBreaker, Summary: "old breaker", At: now.Add(-48 * time.Hour)})
	inboxFixture(t, Event{Bead: "gone-1", Kind: EventBreaker, Summary: "closed bead", At: now.Add(-time.Minute)})
	// Routine churn never reaches the desk, archived or not.
	for i, kind := range []EventKind{EventMerged, "closed", EventReadyForReview, EventReviewBump, EventOrphanFinish, EventReviewPassed, EventUnblocked, EventFailing, EventReady, EventFinished, EventAgentGone, EventReviewNeeded, EventReviewFeedback, EventCouncilDone, EventLikelyStale, EventAutoClosed, EventScheduleDue, EventNeedsYou} {
		inboxFixture(t, Event{Bead: "pr-1", Kind: kind, At: now.Add(-time.Duration(10+i) * time.Second)})
	}
	pending, _ := readInbox()
	// The background coordinator archives everything before the desk looks.
	if _, err := inboxDone(nil); err != nil {
		t.Fatal(err)
	}
	if items, _ := readInbox(); len(items) != 0 {
		t.Fatalf("inbox not archived: %v", items)
	}
	alerts := deskAlertItems(nil, now)
	if len(alerts) != 4 {
		t.Fatalf("archived alerts in the window = %+v", alerts)
	}
	// A pending alert counts whatever its age; one file is never counted
	// twice when it is listed as pending and found archived.
	if got := deskAlertItems(pending, now); len(got) != 5 {
		t.Fatalf("pending plus archived alerts counted %d, want 5", len(got))
	}
	show := func(id string) (Bead, error) {
		if id == "gone-1" {
			return Bead{ID: id, Status: StatusClosed}, nil
		}
		return Bead{}, errors.New("unexpected show " + id)
	}
	in := deskRouteInput{threads: []Thread{open}, alerts: alerts, show: show}
	wrote, err := routeDeskEvents(cfg, in, now)
	if err != nil || len(wrote) != 3 {
		t.Fatalf("alerts escalated %v, %v", wrote, err)
	}
	reasons := map[string]bool{}
	for _, it := range deskByKey(t) {
		reasons[it.Reason] = true
		if it.Source == nil || it.Question == "" || !strings.HasPrefix(it.Key, "alert|") {
			t.Errorf("alert decision = %+v", it)
		}
		if it.Source.File == unsafe.File && (it.Clears.Kind != "unsafe_auto_merge" || it.Clears.Bead != "pr-1") {
			t.Errorf("unsafe auto-merge clears = %+v", it.Clears)
		}
	}
	for _, k := range deskAlertKinds {
		if !reasons[string(k)] {
			t.Errorf("no %s escalated: %v", k, reasons)
		}
	}
	if again, err := routeDeskEvents(cfg, in, now.Add(time.Minute)); err != nil || len(again) != 0 {
		t.Fatalf("alerts re-escalated %v, %v", again, err)
	}
}

func TestDeskAlertFileName(t *testing.T) {
	since := t0.UnixNano()
	cases := map[string]bool{
		fmt.Sprintf("%d-b-1-breaker_tripped.json", since):     true,
		fmt.Sprintf("%d-b-1-unsafe_auto_merge.json", since+1): true,
		fmt.Sprintf("%d--lease_expired.json", since+2):        true,
		fmt.Sprintf("%d-b-1-breaker_tripped.json", since-1):   false,
		fmt.Sprintf("%d-b-1-needs_you.json", since):           false,
		fmt.Sprintf("%d-b-1-breaker_tripped.json.tmp", since): false,
		"x-b-1-breaker_tripped.json":                          false,
		fmt.Sprintf("%d-lease_expired-merged.json", since):    false,
	}
	for name, want := range cases {
		if got := deskAlertFileName(name, since); got != want {
			t.Errorf("deskAlertFileName(%q) = %v, want %v", name, got, want)
		}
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

func TestReconcileDeskEventsClearsResolvedDecisions(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig()
	cfg.Gates.Mode = gateModeStrict
	question := needsMeThread("q-1", structuredQuestion(6, true, false))
	prompt := promptThread("p-1", "h-1", "")
	run := needsMeThread("r-1", "RUN: make deploy")
	threads := []Thread{question, prompt, run}
	if _, err := routeDeskEvents(cfg, liveInput(threads...), t0); err != nil {
		t.Fatal(err)
	}
	if wrote, err := routeDeskEvents(cfg, liveInput(threads...), t0.Add(time.Hour)); err != nil || len(wrote) != 1 {
		t.Fatalf("wrote %v, %v", wrote, err)
	}
	if got := deskByKey(t); len(got) != 3 {
		t.Fatalf("desk = %v", keysOf(got))
	}
	if _, err := writeDeskEvent(DeskEvent{Kind: DeskDelegationDone, DelegationID: "d-1", Summary: "done", At: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Still live: nothing clears.
	if n, err := reconcileDeskEvents(threads, nil); err != nil || n != 0 {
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
	n, err := reconcileDeskEvents([]Thread{answered.derive(), resumed.derive()}, show)
	if err != nil || n != 3 {
		t.Fatalf("resolved decisions archived %d, %v; want 3", n, err)
	}
	left, _ := readDeskEvents()
	if len(left) != 1 || left[0].Kind != DeskDelegationDone {
		t.Fatalf("left = %+v; delegation results wait to be acknowledged", left)
	}
	if done := deskFiles(t, deskEventsDoneDir()); len(done) != 3 {
		t.Fatalf("archive = %v", done)
	}
}

func TestDeskEventsDirectModeHasNoSideEffects(t *testing.T) {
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
	if _, err := os.Stat(deskStateDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("direct mode created %s: %v", deskStateDir(), err)
	}
	if st.Desk != nil {
		t.Fatalf("direct mode recorded desk wake state %+v", st.Desk)
	}
	b, err := json.Marshal(*st)
	if err != nil || strings.Contains(string(b), `"desk"`) {
		t.Fatalf("direct-mode state carries a desk key: %s", b)
	}
	if items, _ := readInbox(); len(items) != 2 {
		t.Fatalf("inbox = %+v; direct mode keeps every item for the coordinator", items)
	}
	if lines := logLines(t, dir, "herdr"); slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, deskNotice) }) {
		t.Fatalf("direct mode woke a desk session: %v", lines)
	}
}

func TestDeskEventsDelegatedTickerLifecycle(t *testing.T) {
	tk, st, _ := inboxTickerFixture(t)
	tk.cfg.CoordinatorMode = coordinatorModeDelegated
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"needs_me","notes":"RUN: make deploy"},{"id":"task-two","status":"in_progress"}]`)
	th := needsMeThread("task-one", "RUN: make deploy")
	asked := inboxFixture(t, Event{Bead: "task-one", Kind: EventNeedsYou, At: t0, Clears: eventCondition(th, EventNeedsYou)})
	inboxFixture(t, Event{Bead: "task-two", Kind: EventMerged, At: t0.Add(time.Second)})
	inboxFixture(t, Event{Bead: "task-two", Kind: EventReadyForReview, At: t0.Add(2 * time.Second)})
	// The background coordinator archived the question's inbox item before
	// the desk router ran: the live needs_me bead still reaches the desk.
	if n, err := inboxDone([]string{asked.File}); err != nil || n != 1 {
		t.Fatalf("archive = %d, %v", n, err)
	}
	st.Threads["task-one"] = Snapshot{NeedsMe: true, Group: GroupNeedsYou}
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	desk, err := readDeskEvents()
	if err != nil || len(desk) != 1 || desk[0].Bead != "task-one" || desk[0].Reason != needsMeGateRunCommand || desk[0].Question != "RUN: make deploy" {
		t.Fatalf("desk inbox = %+v, %v", desk, err)
	}
	// The inbox itself is untouched: the background coordinator still sees
	// every item, routine ones included.
	if items, _ := readInbox(); !slices.ContainsFunc(items, func(it InboxItem) bool { return it.Kind == EventMerged }) {
		t.Fatalf("inbox lost routine items: %+v", items)
	}
	if st.Desk == nil {
		t.Fatal("delegated mode recorded no desk wake state")
	}
	// The operator ran it and answered: the bead is back in progress, and
	// the next tick clears the decision from the desk inbox.
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"in_progress","notes":"RUN: make deploy\nRAN: make deploy -> ok"},{"id":"task-two","status":"in_progress"}]`)
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	if desk, _ := readDeskEvents(); len(desk) != 0 {
		t.Fatalf("resolved decision still pending: %+v", desk)
	}
	if done := deskFiles(t, deskEventsDoneDir()); len(done) != 1 {
		t.Fatalf("archive = %v", done)
	}
}
