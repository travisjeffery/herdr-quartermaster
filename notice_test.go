package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNoticeLevelsDecideHowHardACardPushes(t *testing.T) {
	needs, _ := formatNotice([]noticeItem{{Task: "t-a", Reason: "needs_me", Summary: "Delete it?", Stop: "production delete"}}, DesktopConfig{})
	if needs.Urgency != "critical" || !needs.Sticky || needs.Title != "Quartermaster needs you" || needs.Task != "t-a" {
		t.Fatalf("needs-you card = %+v", needs)
	}
	if needs.Body != "Needs you (production delete): Delete it?" {
		t.Fatalf("body = %q", needs.Body)
	}
	problem, _ := formatNotice([]noticeItem{{Task: "t-a", Reason: desktopReasonDelegationStalled, Summary: "Runbook — work stopped"}}, DesktopConfig{})
	if problem.Urgency != "normal" || problem.Sticky {
		t.Fatalf("problem card = %+v", problem)
	}
	done, _ := formatNotice([]noticeItem{{Task: "t-a", Reason: "pr_merged", PR: "acme/app#1", Summary: "t-a: acme/app#1 merged — Fix"}}, DesktopConfig{})
	if done.Urgency != "low" || done.Sticky || done.Body != "acme/app#1 merged — Fix" {
		t.Fatalf("done card = %+v", done)
	}
	ready, _ := formatNotice([]noticeItem{{Task: "t-a", Reason: "pr_ready", PR: "acme/app#1", Summary: "t-a: acme/app#1 ready to merge (approved)"}}, DesktopConfig{})
	if ready.Urgency != "normal" {
		t.Fatalf("a ready PR may be waiting on a person: %+v", ready)
	}
	// One question in a batch of finishes makes the whole card wait.
	mixed, _ := formatNotice([]noticeItem{
		{Task: "t-b", Reason: "pr_merged", PR: "acme/app#2", Summary: "t-b: acme/app#2 merged"},
		{Task: "t-a", Reason: "needs_me", Summary: "Ship it?"},
	}, DesktopConfig{})
	if !mixed.Sticky || mixed.Task != "t-a" || !strings.HasPrefix(mixed.Body, "Ship it?\n") {
		t.Fatalf("mixed card = %+v", mixed)
	}
	if _, ok := formatNotice(nil, DesktopConfig{}); ok {
		t.Fatal("an empty batch made a card")
	}
}

func TestNoticeCollapsesOnePRSeveralTasksPointAt(t *testing.T) {
	n, _ := formatNotice([]noticeItem{
		{Task: "t-a", Reason: "pr_green", PR: "acme/app#500", Summary: "t-a: acme/app#500 green, awaiting review"},
		{Task: "t-a", Reason: "pr_ready", PR: "acme/app#500", Summary: "t-a: acme/app#500 ready to merge"},
		{Task: "t-a", Reason: "pr_merged", PR: "acme/app#500", Summary: "t-a: acme/app#500 merged — Backups"},
		{Task: "t-b", Reason: "pr_merged", PR: "acme/app#500", Summary: "t-b: acme/app#500 merged — Backups"},
		{Task: "t-a", Reason: notifyReasonTaskDone, Summary: "Backups"},
	}, DesktopConfig{PRGreen: boolPtr(true)})
	if n.Title != "Quartermaster: PR merged" || n.Body != "acme/app#500 merged — Backups" {
		t.Fatalf("card = %+v", n)
	}
}

func TestNoticeKeepsBlockedWorkGeneric(t *testing.T) {
	n, _ := formatNotice([]noticeItem{
		{Task: "t-a", Reason: "worker_blocked", Summary: "rm -rf /important"},
		{Task: "t-b", Reason: "blocked", Summary: "vendor secret"},
	}, DesktopConfig{})
	if strings.Contains(n.Body, "rm -rf") || strings.Contains(n.Body, "vendor") {
		t.Fatalf("blocked detail reached the card: %q", n.Body)
	}
	private, _ := formatNotice([]noticeItem{{Task: "t-a", Reason: "needs_me", Summary: "Pay the invoice?", Stop: "money"}},
		DesktopConfig{NeedsMeSummary: boolPtr(false)})
	if private.Body != "A task is waiting on your decision" {
		t.Fatalf("needs_me_summary=false body = %q", private.Body)
	}
}

func TestQuietHoursHoldTheCardNotTheRecord(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := DesktopConfig{QuietHours: "23:00-07:30", CooldownSeconds: intPtr(0)}
	loc := time.FixedZone("test", -5*3600)
	night := time.Date(2026, 12, 20, 2, 0, 0, 0, loc)
	if !cfg.quietAt(night) || cfg.quietAt(time.Date(2026, 12, 20, 12, 0, 0, 0, loc)) {
		t.Fatal("a window across midnight didn't read as one")
	}
	var sent []desktopNotification
	submit := func(n desktopNotification) desktopResult {
		sent = append(sent, n)
		return desktopResult{"submitted", "notifier-exited-zero"}
	}
	th := Thread{Task: Task{ID: "t-night", Status: StatusNeedsMe, Notes: "QUESTION: Ship it?"}}
	done := desktopMilestone{Key: "milestone:task_done:t-done:1", Task: "t-done", Reason: notifyReasonTaskDone, Summary: "Runbook"}
	if err := reconcileDesktopWith([]Thread{th}, []desktopMilestone{done}, cfg, night, submit); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 0 {
		t.Fatalf("a card went out at 2am: %+v", sent)
	}
	morning := time.Date(2026, 12, 20, 7, 31, 0, 0, loc)
	if err := reconcileDesktopWith([]Thread{th}, nil, cfg, morning, submit); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || !sent[0].Sticky || !strings.Contains(sent[0].Body, "Ship it?") || !strings.Contains(sent[0].Body, "Done: Runbook") {
		t.Fatalf("the morning card = %+v", sent)
	}
	// Work resolved during the window never arrives at all.
	other := Thread{Task: Task{ID: "t-other", Status: StatusNeedsMe, Notes: "QUESTION: Later?"}}
	if err := reconcileDesktopWith([]Thread{other}, nil, cfg, night.Add(24*time.Hour), submit); err != nil {
		t.Fatal(err)
	}
	if err := reconcileDesktopWith(nil, nil, cfg, morning.Add(24*time.Hour), submit); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatalf("a resolved overnight question still pinged: %+v", sent)
	}
	for _, bad := range []string{"11pm-7am", "23:00", "07:30-07:30", "25:00-07:30"} {
		if _, _, err := parseQuietHours(bad); err == nil {
			t.Errorf("quiet_hours %q loaded", bad)
		}
	}
}

func TestDesktopCommandCarriesUrgencyStickyAndClick(t *testing.T) {
	p := platformEnv{goos: "linux"}
	_, args, err := p.desktopNotificationCommandFor(desktopNotification{
		Title: "Quartermaster needs you", Body: "--hint=string:omarchy-exec-argv:evil",
		Urgency: "critical", Sticky: true, Open: "https://host.example:8642/desk/tasks/t-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--urgency critical", "--expire-time 0", "boolean:omarchy-sticky:true",
		`string:omarchy-exec-argv:["xdg-open","https://host.example:8642/desk/tasks/t-a"]`} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q: %q", want, joined)
		}
	}
	// The body stays behind --, so its own hint spelling is only text.
	if args[len(args)-3] != "--" {
		t.Fatalf("title and body aren't positional: %q", args)
	}
	_, args, _ = p.desktopNotificationCommandFor(desktopNotification{Title: "t", Body: "b", Open: "https://user:pass@host.example/desk"})
	if strings.Contains(strings.Join(args, " "), "omarchy-exec") {
		t.Fatalf("a credentialled URL rode the click: %q", args)
	}
	_, args, _ = p.desktopNotificationCommandFor(desktopNotification{Title: "t", Body: "b", Open: "javascript:alert(1)"})
	if strings.Contains(strings.Join(args, " "), "omarchy-exec") {
		t.Fatalf("a non-http URL rode the click: %q", args)
	}
}

func TestDeskNotificationsBaselineCoalesceAndQuiet(t *testing.T) {
	feed := notifyFeedFile{LatestSeq: 4, Events: []NotifyFeedEvent{
		{Seq: 1, NotifyEnvelope: NotifyEnvelope{Event: "pr_merged", Items: []NotifyItem{{Task: "t-old", Reason: "pr_merged", PR: "acme/app#1", Summary: "t-old: acme/app#1 merged"}}}},
		{Seq: 2, NotifyEnvelope: NotifyEnvelope{Event: "pr_green", Items: []NotifyItem{{Task: "t-a", Reason: "pr_green", PR: "acme/app#2", Summary: "t-a: acme/app#2 green"}}}},
		{Seq: 3, NotifyEnvelope: NotifyEnvelope{Event: "needs_me", Items: []NotifyItem{{Task: "t-a", Reason: "needs_me", Summary: "Ship it?", Stop: "money"}}}},
		{Seq: 4, NotifyEnvelope: NotifyEnvelope{Event: notifyReasonTaskDone, Items: []NotifyItem{{Task: "t-b", Reason: notifyReasonTaskDone, Summary: "Runbook"}}}},
	}}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	base := deskNotificationsSince(feed, 0, true, DesktopConfig{}, false, now)
	if base.Notification != nil || base.LatestSeq != 4 {
		t.Fatalf("turning notifications on replayed the feed: %+v", base)
	}
	v := deskNotificationsSince(feed, 1, false, DesktopConfig{}, false, now)
	if v.Notification == nil || !v.Notification.Urgent || v.Notification.Task != "t-a" {
		t.Fatalf("card = %+v", v.Notification)
	}
	if strings.Contains(v.Notification.Body, "green") {
		t.Fatalf("checks going green interrupted the browser: %q", v.Notification.Body)
	}
	if !strings.Contains(v.Notification.Body, "Needs you (money): Ship it?") || !strings.Contains(v.Notification.Body, "Done: Runbook") {
		t.Fatalf("body = %q", v.Notification.Body)
	}
	quiet := deskNotificationsSince(feed, 1, false, DesktopConfig{QuietHours: "23:00-07:30"}, false, time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC))
	if !quiet.Quiet {
		t.Fatal("the page wasn't told it's quiet, so it would advance its cursor")
	}
	if v := deskNotificationsSince(feed, 3, false, DesktopConfig{TaskDone: boolPtr(false)}, false, now); v.Notification != nil {
		t.Fatalf("task_done=false still pinged the browser: %+v", v.Notification)
	}
	if v := deskNotificationsSince(feed, 3, false, DesktopConfig{Enabled: boolPtr(false)}, false, now); v.Notification == nil {
		t.Fatal("the desktop master switch silenced an opted-in browser tab")
	}
	private := deskNotificationsSince(feed, 1, false, DesktopConfig{}, true, now)
	if private.Notification == nil || private.Notification.Title != "Quartermaster Desk" || private.Notification.Task != "" || strings.Contains(private.Notification.Body, "Ship") {
		t.Fatalf("private mode leaked through the browser: %+v", private.Notification)
	}
	empty := notifyFeedFile{LatestSeq: 2, Events: []NotifyFeedEvent{
		{Seq: 2, NotifyEnvelope: NotifyEnvelope{Event: decisionBatchEvent, Body: "Nothing is waiting on you; 3 steps decided without you since the last batch."}},
	}}
	if v := deskNotificationsSince(empty, 1, false, DesktopConfig{}, false, now); v.Notification != nil {
		t.Fatalf("an empty decision batch pinged the browser: %+v", v.Notification)
	}
}

func TestNotifyDesktopTestRecordsNothing(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	var got desktopNotification
	var out bytes.Buffer
	err := runNotifyDesktopTest(Config{}, "needs-you", &out, func(n desktopNotification) desktopResult {
		got = n
		return desktopResult{"submitted", "notifier-exited-zero"}
	})
	if err != nil || !got.Sticky || got.Urgency != "critical" {
		t.Fatalf("test card = %+v, %v", got, err)
	}
	if err := runNotifyDesktopTest(Config{}, "loud", &out, nil); err == nil {
		t.Fatal("an unknown kind sent a card")
	}
	if feed, _, _ := loadNotifyFeedFile(); len(feed.Events) != 0 {
		t.Fatalf("a test reached the feed: %+v", feed.Events)
	}
}

func TestClosedMilestonesAnnounceWorkWithNoPR(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 35, 0, 0, time.UTC)
	tasks := map[string]Task{
		"t-report":  {ID: "t-report", Title: "Runbooks index and missing runbooks", Status: StatusClosed, ClosedAt: now},
		"t-merged":  {ID: "t-merged", Title: "Shipped", Status: StatusClosed, ClosedAt: now},
		"t-expired": {ID: "t-expired", Title: "Old idea", Status: StatusClosed, ClosedAt: now, CloseReason: backlogExpiredPrefix + "untouched"},
		"t-open":    {ID: "t-open", Title: "Still going", Status: StatusInProgress},
	}
	st := &TickerState{Threads: map[string]Snapshot{
		"t-report": {}, "t-merged": {PRState: "MERGED", PRNumber: 9}, "t-expired": {}, "t-open": {}, "t-live": {},
	}}
	show := func(id string) (Task, error) { return tasks[id], nil }
	got := closedMilestonesWith(st, map[string]bool{"t-live": true}, show, func(string, ...any) {})
	if len(got) != 1 || got[0].Task != "t-report" || got[0].Summary != "Runbooks index and missing runbooks" {
		t.Fatalf("milestones = %+v", got)
	}
	// A clean slate closes hundreds at once. That isn't hundreds of
	// finishes, and it mustn't evict the event feed either.
	bulk := &TickerState{Threads: map[string]Snapshot{}}
	for i := range 40 {
		id := string(rune('a'+i%26)) + string(rune('0'+i/26))
		bulk.Threads["t-"+id] = Snapshot{}
		tasks["t-"+id] = Task{ID: "t-" + id, Title: "Bulk", Status: StatusClosed, ClosedAt: now}
	}
	if got := closedMilestonesWith(bulk, nil, show, func(string, ...any) {}); got != nil {
		t.Fatalf("a bulk close announced %d tasks", len(got))
	}
}

// The browser route uses the desk's own session, not the tailnet device
// guard that refuses the host machine a desktop browser sits on.
func TestDeskNotificationsEndpoint(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newDeskStreamServer(t)
	if err := appendNotifyFeedEvents([]NotifyEnvelope{
		{Version: 1, Event: "needs_me", At: "2026-12-20T12:00:00Z", Title: "Quartermaster: needs_me", Body: "Ship it?",
			Items: []NotifyItem{{Task: "t-a", Reason: "needs_me", Summary: "Ship it?", Stop: "money"}}},
		{Version: 1, Event: notifyReasonTaskDone, At: "2026-12-20T12:01:00Z", Title: "Quartermaster: done", Body: "Runbook",
			Items: []NotifyItem{{Task: "t-b", Reason: notifyReasonTaskDone, Summary: "Runbook"}}},
	}); err != nil {
		t.Fatal(err)
	}
	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/notifications.json", nil, nil, tapPhoneAddr)
	var base deskNotificationsView
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &base) != nil || base.Notification != nil || base.LatestSeq == 0 {
		t.Fatalf("baseline = %d %s", rec.Code, rec.Body.String())
	}
	// The feed's sequence is the log's, so ask from just before the first
	// event rather than assuming where it landed.
	since := base.LatestSeq - 2
	rec = doDeskReq(s, http.MethodGet, tapGuardName+"/desk/notifications.json?since="+strconv.FormatUint(since, 10), nil, nil, tapPhoneAddr)
	var v deskNotificationsView
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	if v.Notification == nil || !v.Notification.Urgent || !strings.Contains(v.Notification.Body, "Ship it?") {
		t.Fatalf("card = %+v (%s)", v.Notification, rec.Body.String())
	}
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/notifications.json?since=nope", nil, nil, tapPhoneAddr); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad cursor = %d", rec.Code)
	}
	if rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/notifications.json", nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", rec.Code)
	}
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/notifications.json", nil, nil, "127.0.0.1:4000"); rec.Code != http.StatusForbidden {
		t.Fatalf("non-tailnet = %d %s", rec.Code, rec.Body.String())
	}
}
