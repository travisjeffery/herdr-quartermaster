package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// deskMetricsSecret stands in for the operator's words: it is in every
// prompt, message, tool call and goal of the fixtures, and must never reach
// the report.
const deskMetricsSecret = "SECRET-PROMPT-TEXT-7f3a"

// deskMetricsNone marks a time a fixture input does not have.
const deskMetricsNone = math.MinInt32

func deskMetricsLine(at time.Time, typ, extra string) string {
	return `{"_quartermaster":{"at":"` + at.UTC().Format(time.RFC3339Nano) + `"},"type":"` + typ + `"` + extra + "}\n"
}

// deskMetricsFixture is a desk daemon's records around t0, times in
// milliseconds after it:
//
//   - A (web) runs 0.05s-100s: a model call, a codemode call holding a
//     Layer 2 ask, a model call, a plain tool call, a 20s compaction and a
//     model call, then 5s with nothing recorded.
//   - B (tty) comes in at 30s, mid-turn, and is steered in at 41s; it
//     completes with A's turn at 100s.
//   - C (web, queue mode) comes in at 90s and runs 100.05s-130s once A's
//     turn settles: a model call, a Layer 2 status check, a model call.
//   - D (web) comes in idle at 200s and runs 200.07s-210s: one model call.
//   - E (web) is uncertain, and one prompt predates the window.
//   - At 300s a turn no prompt started runs 40.5s, 40s of it a manual
//     compaction.
type deskMetricsFixture struct {
	t0               time.Time
	inputs           []DeskInputRecord
	rotated, current string
}

func newDeskMetricsFixture(t0 time.Time) deskMetricsFixture {
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	in := func(id, client string, admitted, sent, accepted, completed int, state string) DeskInputRecord {
		r := DeskInputRecord{InputID: id, ClientID: client, Text: deskMetricsSecret, PayloadSHA256: deskInputPayloadHash(deskMetricsSecret),
			State: state, AdmittedAt: at(admitted), UpdatedAt: at(admitted)}
		if sent != deskMetricsNone {
			r.SentAt = at(sent)
		}
		if accepted != deskMetricsNone {
			r.AcceptedAt = at(accepted)
		}
		if completed != deskMetricsNone {
			r.CompletedAt = at(completed)
		}
		return r
	}
	c := in("web-c-1", "web-c1", 90000, 100020, 100050, 130000, DeskInputCompleted)
	c.Mode = deskInputModeQueue
	e := in("web-e-1", "web-c1", 250000, 250010, deskMetricsNone, deskMetricsNone, DeskInputUncertain)
	e.UncertainAt = at(260000)
	f := deskMetricsFixture{t0: t0, inputs: []DeskInputRecord{
		in("web-old-1", "web-c1", -30*3600*1000, -30*3600*1000+10, -30*3600*1000+50, -30*3600*1000+10000, DeskInputCompleted),
		in("web-a-1", "web-c1", 0, 10, 50, 100000, DeskInputCompleted),
		in("tty-b-1", "tty-c2", 30000, 30010, 41000, 100000, DeskInputCompleted),
		c,
		in("web-d-1", "web-c1", 200000, 200010, 200070, 210000, DeskInputCompleted),
		e,
	}}

	var b strings.Builder
	line := func(ms int, typ, extra string) { b.WriteString(deskMetricsLine(at(ms), typ, extra)) }
	asst := `,"message":{"role":"assistant","content":[]}`
	asstEnd := fmt.Sprintf(`,"message":{"role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input":1000,"output":10}}`, deskMetricsSecret)
	toolResult := fmt.Sprintf(`,"message":{"role":"toolResult","toolCallId":"c1","content":[{"type":"text","text":%q}]}`, deskMetricsSecret)
	toolEnd := func(id string) string {
		return fmt.Sprintf(`,"toolCallId":%q,"toolName":"bash","result":{"content":[{"type":"text","text":%q}]},"isError":false`, id, deskMetricsSecret)
	}
	bash := func(id, cmd string) string {
		return fmt.Sprintf(`,"toolCallId":%q,"toolName":"bash","args":{"command":%q}`, id, cmd)
	}

	line(60, "agent_start", "")
	line(70, "turn_start", "")
	line(1000, "message_start", asst)
	line(10000, "message_end", asstEnd)
	line(10000, "tool_execution_start", fmt.Sprintf(`,"toolCallId":"c1","toolName":"codemode","args":{"code":%q}`, deskMetricsSecret))
	line(10100, "tool_execution_start", bash("b1", `quartermaster desk ask "`+deskMetricsSecret+`" --json`)+`,"parentToolCallId":"c1"`)
	line(40000, "tool_execution_end", toolEnd("b1")+`,"parentToolCallId":"c1"`)
	line(41000, "tool_execution_end", toolEnd("c1"))
	line(41000, "message_start", toolResult)
	line(41000, "message_end", toolResult)
	line(41000, "turn_start", "")
	line(41500, "message_start", asst)
	line(50000, "message_end", asstEnd)
	line(50000, "tool_execution_start", bash("b2", "ls -la "+deskMetricsSecret))
	line(60000, "tool_execution_end", toolEnd("b2"))
	line(60000, "turn_start", "")
	line(60000, "compaction_start", `,"reason":"threshold"`)
	line(80000, "compaction_end", `,"reason":"threshold","aborted":false,"willRetry":false`)
	line(80000, "turn_start", "")
	line(81000, "message_start", asst)
	line(95000, "message_end", asstEnd)
	line(100000, "agent_end", `,"willRetry":false`)
	// A record whose type is not its first key takes the decoding path.
	b.WriteString(`{"_quartermaster":{"at":"` + at(100000).UTC().Format(time.RFC3339Nano) + `"},"aborted":false,"type":"agent_settled"}` + "\n")
	f.rotated = b.String()

	b.Reset()
	line(100060, "agent_start", "")
	line(100070, "turn_start", "")
	// This request went out 30ms into the turn; its first event came 0.4s
	// later.
	line(100500, "message_start", fmt.Sprintf(`,"message":{"role":"assistant","content":[],"timestamp":%d}`, at(100100).UnixMilli()))
	line(110000, "message_end", asstEnd)
	line(110000, "tool_execution_start", bash("b3", "d=$(quartermaster desk status dlg-000000000001 --json); echo "+deskMetricsSecret))
	line(125000, "tool_execution_end", toolEnd("b3"))
	line(125000, "turn_start", "")
	line(125200, "message_start", asst)
	line(129000, "message_end", asstEnd)
	line(129500, "agent_end", "")
	line(130000, "agent_settled", "")
	line(200080, "agent_start", "")
	line(200090, "turn_start", "")
	line(200500, "message_start", asst)
	line(209000, "message_end", asstEnd)
	line(209500, "agent_end", "")
	line(210000, "agent_settled", "")
	line(300000, "agent_start", "")
	line(300000, "compaction_start", `,"reason":"manual"`)
	line(340000, "compaction_end", `,"reason":"manual"`)
	line(340500, "agent_end", "")
	f.current = b.String()
	return f
}

func deskMetricsNear(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func TestDeskMetricsSplitsPromptTimeOverOverlappingPrompts(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	f := newDeskMetricsFixture(t0)
	dir := t.TempDir()
	rotated, current := filepath.Join(dir, "events.jsonl.1"), filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(rotated, []byte(f.rotated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, []byte(f.current), 0o600); err != nil {
		t.Fatal(err)
	}
	since, now := t0.Add(-time.Hour), at(400000)
	events, err := readDeskTranscript([]string{rotated, current, filepath.Join(dir, "missing")}, since.Add(-deskMetricsLookback))
	if err != nil {
		t.Fatal(err)
	}

	ev := func(ms int, state, by string) DelegationEvent {
		return DelegationEvent{At: at(ms), State: state, By: by}
	}
	dels := []Delegation{
		// Delivered by the ticker's stamp, parked, done, acked.
		{ID: "dlg-000000000001", CreatedBy: "desk", CreatedAt: at(5000), State: DelegationDone, Terminal: true,
			Events: []DelegationEvent{ev(5000, DelegationQueued, "desk"), ev(20000, DelegationParked, "coordinator"), ev(60000, DelegationDone, "coordinator")}},
		// Delivered by a pi-rpc Layer 2; the ticker's stall park is not a reply.
		{ID: "dlg-000000000002", CreatedBy: "desk", CreatedAt: at(10000), State: DelegationDone, Terminal: true,
			Events: []DelegationEvent{ev(10000, DelegationQueued, "desk"), ev(12000, DelegationRunning, coordinatorExecActor),
				ev(30000, DelegationParked, stallFlipBy), ev(40000, DelegationDone, "coordinator")}},
		{ID: "dlg-000000000003", CreatedBy: actionCreator, CreatedAt: at(15000), State: DelegationDone, Terminal: true},
		{ID: "dlg-000000000004", CreatedBy: "desk", CreatedAt: at(-2 * 3600 * 1000), State: DelegationDone, Terminal: true},
		{ID: "dlg-000000000005", CreatedBy: "desk", CreatedAt: at(100000), State: DelegationQueued,
			Events: []DelegationEvent{ev(100000, DelegationQueued, "desk")}},
		// A cancel is not Layer 2's reply.
		{ID: "dlg-000000000006", CreatedBy: "desk", CreatedAt: at(150000), State: DelegationBlocked, Terminal: true, Canceled: true,
			Events: []DelegationEvent{ev(150000, DelegationQueued, "desk"), {At: at(160000), State: DelegationBlocked, Canceled: true, By: "desk"}}},
	}
	stamps := map[string]delegationStamps{"dlg-000000000001": {Delivered: at(7000), Acked: at(70000)}}

	doc := computeDeskMetrics(deskMetricsRecords{Inputs: f.inputs, Events: events, Delegations: dels, Stamps: stamps}, since, now)

	p := doc.Prompts
	if p.Total != 5 || p.BySource["web"] != 4 || p.BySource["tty"] != 1 || p.ByState[DeskInputCompleted] != 4 || p.ByState[DeskInputUncertain] != 1 {
		t.Errorf("prompts = total %d, sources %v, states %v", p.Total, p.BySource, p.ByState)
	}
	// A and D came in idle; B came in mid-turn and C behind A's turn.
	if p.SubmitToAcceptedIdle.N != 2 || p.SubmitToAcceptedQueued.N != 2 {
		t.Errorf("idle %d, queued %d; want 2 and 2", p.SubmitToAcceptedIdle.N, p.SubmitToAcceptedQueued.N)
	}
	deskMetricsNear(t, "idle max", p.SubmitToAcceptedIdle.Max, 0.07)
	deskMetricsNear(t, "idle total", p.SubmitToAcceptedIdle.Total, 0.12)
	deskMetricsNear(t, "queued max", p.SubmitToAcceptedQueued.Max, 11)
	deskMetricsNear(t, "queued total", p.SubmitToAcceptedQueued.Total, 21.05)
	if p.AcceptedToCompleted.N != 4 {
		t.Errorf("completed = %d, want 4", p.AcceptedToCompleted.N)
	}
	deskMetricsNear(t, "accepted to completed max", p.AcceptedToCompleted.Max, 99.95)
	deskMetricsNear(t, "accepted to completed total", p.AcceptedToCompleted.Total, 99.95+59+29.95+9.93)
	// A: 1 model call, 2 tool calls; B (steered in): 2 and 1; C: 2 and 1;
	// D: 1 and 0.
	deskMetricsNear(t, "model calls", p.ModelCalls.Total, 6)
	deskMetricsNear(t, "model calls max", p.ModelCalls.Max, 2)
	deskMetricsNear(t, "tool calls", p.ToolCalls.Total, 4)
	deskMetricsNear(t, "tool calls max", p.ToolCalls.Max, 2)
	if p.Delegated.Prompts != 1 || p.StatusOnly.Prompts != 1 || p.DeskAlone.Prompts != 2 {
		t.Errorf("delegated %d, status only %d, alone %d; want 1, 1, 2", p.Delegated.Prompts, p.StatusOnly.Prompts, p.DeskAlone.Prompts)
	}
	deskMetricsNear(t, "delegated max", p.Delegated.AcceptedToCompleted.Max, 99.95)
	deskMetricsNear(t, "status only max", p.StatusOnly.AcceptedToCompleted.Max, 29.95)
	deskMetricsNear(t, "alone total", p.DeskAlone.AcceptedToCompleted.Total, 59+9.93)

	// Busy time is the union of the windows: A's (holding B's), C's and
	// D's, 99.95 + 29.95 + 9.93 seconds.
	deskMetricsNear(t, "busy", doc.Busy.Seconds, 139.83)
	want := map[string]float64{"compaction": 20, "layer2_tools": 44.9, "other_tools": 11.1, "model_calls": 56.77, "other": 7.06}
	var sum, shares float64
	for _, part := range doc.Busy.Parts {
		deskMetricsNear(t, part.Name, part.Seconds, want[part.Name])
		sum += part.Seconds
		shares += part.Share
	}
	if len(doc.Busy.Parts) != len(want) {
		t.Errorf("parts = %+v", doc.Busy.Parts)
	}
	deskMetricsNear(t, "parts' sum", sum, doc.Busy.Seconds)
	deskMetricsNear(t, "shares' sum", shares, 1)
	deskMetricsNear(t, "outside prompts", doc.Busy.OutsidePromptsSeconds, 40.5)

	// The categories split the same busy time finer. The codemode call
	// keeps only its time outside the Layer 2 ask it holds. Each model
	// call splits at message_start; C's first also at its request, 30ms
	// into the turn. What is left: 10ms before each prompt's turn started,
	// 0.5s after C's and D's turns ended, and the stretches inside a turn
	// with no step recorded (A's last 5s, 0.5s at the end of C's and D's
	// turns, 10ms at the start of each).
	wantCats := map[string]float64{
		"compaction": 20, "layer2_ask": 29.9, "layer2_status": 15, "tool_codemode": 1.1, "tool_bash": 10,
		"model_first_event": 0.93 + 0.5 + 1 + 0.4 + 0.2 + 0.41, "model_streaming": 9 + 8.5 + 14 + 9.5 + 3.8 + 8.5,
		"turn_setup": 0.03, "before_turn": 0.03, "after_turn": 1, "in_turn_unrecorded": 6.03,
	}
	sum, shares = 0, 0
	for _, c := range doc.Busy.Categories {
		w, ok := wantCats[c.Name]
		if !ok {
			t.Errorf("unexpected category %+v", c)
		}
		deskMetricsNear(t, c.Name, c.Seconds, w)
		sum += c.Seconds
		shares += c.Share
	}
	if len(doc.Busy.Categories) != len(wantCats) {
		t.Errorf("categories = %+v", doc.Busy.Categories)
	}
	deskMetricsNear(t, "categories' sum", sum, doc.Busy.Seconds)
	deskMetricsNear(t, "categories' shares", shares, 1)
	deskMetricsNear(t, "unattributed", doc.Busy.UnattributedSeconds, 6.03)
	if doc.Busy.UnattributedShare >= 0.10 {
		t.Errorf("unattributed share = %.3f, want under 10%%", doc.Busy.UnattributedShare)
	}
	// The log starts 60ms in, 10ms after A was accepted.
	if !doc.Busy.EventsFrom.Equal(at(60)) {
		t.Errorf("events from = %v, want %v", doc.Busy.EventsFrom, at(60))
	}
	deskMetricsNear(t, "before events", doc.Busy.BeforeEventsSeconds, 0.01)
	if doc.Tokens != nil {
		t.Errorf("tokens without session records = %+v", doc.Tokens)
	}

	c := doc.Compactions
	if c.Count != 2 || c.ByReason["threshold"] != 1 || c.ByReason["manual"] != 1 || c.DuringPrompts != 1 {
		t.Errorf("compactions = %+v", c)
	}
	deskMetricsNear(t, "compaction max", c.Duration.Max, 40)
	deskMetricsNear(t, "compaction total", c.Duration.Total, 60)

	d := doc.Delegations
	if d.Unavailable || d.Total != 4 || d.Actions != 1 || d.Open != 1 {
		t.Errorf("delegations = %+v", d)
	}
	if d.Stamped["delivered"] != 2 || d.Stamped["replied"] != 2 || d.Stamped["acked"] != 1 {
		t.Errorf("stamped = %v", d.Stamped)
	}
	gaps := map[string]deskDist{}
	for _, g := range d.Gaps {
		gaps[g.From+">"+g.To] = g.Seconds
	}
	for hop, w := range map[string]struct {
		n          int
		max, total float64
	}{
		"created>delivered": {2, 2, 4},
		"delivered>replied": {2, 28, 41},
		"replied>acked":     {1, 50, 50},
		"created>acked":     {1, 65, 65},
	} {
		g := gaps[hop]
		if g.N != w.n {
			t.Errorf("%s: n = %d, want %d", hop, g.N, w.n)
		}
		deskMetricsNear(t, hop+" max", g.Max, w.max)
		deskMetricsNear(t, hop+" total", g.Total, w.total)
	}

	out := renderDeskMetrics(doc, 0)
	for _, wantLine := range []string{"Desk prompts since", "queued behind a running turn 2", "1 delegated (a Layer 2 ask)",
		"Layer 2 ask/status/wait 32.1%", "By category: model streaming 53.3s (38.1%), Layer 2 ask 29.9s (21.4%)",
		"model request to first event 3.4s", "Unattributed: 4.3% (in a turn, no step recorded 6s (4.3%))",
		"10ms of it predates the event log", "Compactions: 2", "created -> delivered"} {
		if !strings.Contains(out, wantLine) {
			t.Errorf("report lacks %q:\n%s", wantLine, out)
		}
	}
	if strings.Contains(out, deskMetricsSecret) {
		t.Errorf("report copies text:\n%s", out)
	}
}

func TestDeskMetricsWithoutRecords(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	doc := computeDeskMetrics(deskMetricsRecords{DelegationsErr: errors.New("store down")}, now.Add(-24*time.Hour), now)
	if doc.Prompts.Total != 0 || doc.Busy.Seconds != 0 || doc.Compactions.Count != 0 || !doc.Delegations.Unavailable {
		t.Fatalf("empty doc = %+v", doc)
	}
	out := renderDeskMetrics(doc, 0)
	for _, want := range []string{"No desk prompts since", "Compactions: none.", "Delegations: unavailable (store down)."} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

func TestDeskLayer2Call(t *testing.T) {
	for cmd, want := range map[string]string{
		`quartermaster desk ask "look into it" --json`:                       "ask",
		`d=$(quartermaster desk status dlg-000000000001 --json)`:             "status",
		`timeout 15 quartermaster coordinator wait dlg-000000000001`:         "wait",
		`quartermaster desk status; sleep 5; quartermaster desk ask "again"`: "ask",
		`/home/u/bin/quartermaster desk status`:                              "status",
		`quartermaster desk ack dlg-000000000001`:                            "",
		`quartermaster task show t-1`:                                        "",
		`echo deskquartermaster desk status`:                                 "",
	} {
		if got := deskLayer2Call(cmd); got != want {
			t.Errorf("deskLayer2Call(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestStampDelegationsDeliveredStampsQueuedOnce(t *testing.T) {
	delegationStateDir(t)
	queued := mustCreateDelegation(t, DelegationRequest{Goal: "queued goal"})
	parked := mustCreateDelegation(t, DelegationRequest{Goal: "parked goal"})
	t1 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if _, err := TransitionDelegation(parked.ID, DelegationParked, "waiting on the operator", "coordinator", t1); err != nil {
		t.Fatal(err)
	}
	// A torn line a crashed writer left: the next stamp starts afresh.
	if err := ensurePrivateDir(deskStateDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(delegationStampsPath(), []byte(`{"id":"dlg-`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stampDelegationsDelivered(t1); err != nil {
		t.Fatal(err)
	}
	if err := stampDelegationsDelivered(t1.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	stamps, err := readDelegationStamps()
	if err != nil {
		t.Fatal(err)
	}
	if got := stamps[queued.ID].Delivered; !got.Equal(t1) {
		t.Errorf("queued delivered = %v, want %v", got, t1)
	}
	if got := stamps[parked.ID]; !got.Delivered.IsZero() || !got.Acked.IsZero() {
		t.Errorf("parked stamps = %+v, want none", got)
	}
	b, err := os.ReadFile(delegationStampsPath())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), `"mark":"delivered"`); n != 1 {
		t.Errorf("%d delivered stamps written, want 1:\n%s", n, b)
	}
	if info, err := os.Stat(delegationStampsPath()); err != nil {
		t.Error(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf("stamps file mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestStampDeskAcksStampsArchivedResultsOnly(t *testing.T) {
	delegationStateDir(t)
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	items := []DeskEventItem{
		{DeskEvent: DeskEvent{Kind: DeskDelegationDone, DelegationID: "dlg-0000000000a1"}, File: "1-a.json"},
		{DeskEvent: DeskEvent{Kind: DeskDelegationFailed, DelegationID: "dlg-0000000000a2"}, File: "2-b.json"},
		{DeskEvent: DeskEvent{Kind: DeskDecisionNeeded, DelegationID: "dlg-0000000000a3"}, File: "3-c.json"},
		{DeskEvent: DeskEvent{Kind: DeskDelegationDone, DelegationID: "dlg-0000000000a1"}, File: "4-d.json"},
	}
	if err := stampDeskAcks(items, []string{"1-a.json", "3-c.json", "4-d.json"}, now); err != nil {
		t.Fatal(err)
	}
	stamps, err := readDelegationStamps()
	if err != nil {
		t.Fatal(err)
	}
	if len(stamps) != 1 || !stamps["dlg-0000000000a1"].Acked.Equal(now) {
		t.Fatalf("stamps = %+v, want only dlg-0000000000a1 acked", stamps)
	}
}

func TestAckDeskEventsStampsTheDelegation(t *testing.T) {
	cmdRegistryConfig(t)
	d, err := CreateDelegation(DelegationRequest{Goal: deskMetricsSecret}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if d, err = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, By: "coordinator", Summary: "finished"}, t0.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := emitDeskDelegationEvent(d, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if _, err := ackDeskEvents([]string{d.ID}); err != nil {
		t.Fatal(err)
	}
	stamps, err := readDelegationStamps()
	if err != nil {
		t.Fatal(err)
	}
	if got := stamps[d.ID].Acked; got.Before(before.Add(-time.Second)) {
		t.Fatalf("acked = %v, want about %v", got, before)
	}
}

func TestDeskMetricsCmdPrintsAggregatesOnly(t *testing.T) {
	cmdRegistryConfig(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_CONFIG_PATH", filepath.Join(t.TempDir(), "none.toml"))
	t0 := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	f := newDeskMetricsFixture(t0)
	for _, rec := range f.inputs {
		if err := saveDeskInput(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(deskDaemonTranscriptPath()+".1", []byte(f.rotated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deskDaemonTranscriptPath(), []byte(f.current), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := CreateDelegation(DelegationRequest{Goal: deskMetricsSecret}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := stampDelegations([]string{d.ID}, delegationStampDelivered, t0.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	c, ok := lookupSubcommand(cmdParentDesk, []string{"metrics"})
	if !ok {
		t.Fatal("desk metrics is not registered")
	}
	runWith := func(cfg Config, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := c.Run(commandEnv{Cfg: cfg, Stdout: &out}, args); err != nil {
			t.Fatalf("desk metrics %q: %v", args, err)
		}
		if strings.Contains(out.String(), deskMetricsSecret) {
			t.Fatalf("desk metrics %q copied text:\n%s", args, out.String())
		}
		return out.String()
	}
	run := func(args ...string) string { t.Helper(); return runWith(Config{}, args...) }
	var doc deskMetricsDoc
	if err := json.Unmarshal([]byte(run("--json")), &doc); err != nil {
		t.Fatal(err)
	}
	// The default window is the last 24 hours: the prompt from 30 hours
	// before t0 is out of it.
	if doc.V != deskMetricsVersion || doc.Prompts.Total != 5 || doc.Delegations.Total != 1 || doc.Delegations.Stamped["delivered"] != 1 {
		t.Fatalf("doc = %+v", doc)
	}
	deskMetricsNear(t, "busy", doc.Busy.Seconds, 139.83)
	if !doc.Busy.EventsFrom.Equal(t0.Add(60 * time.Millisecond)) {
		t.Errorf("events from = %v, want 60ms after %v", doc.Busy.EventsFrom, t0)
	}
	// Session records are read by default; there are none here.
	if doc.Tokens == nil || len(doc.Tokens.Roles) != 3 {
		t.Fatalf("tokens = %+v", doc.Tokens)
	}
	for _, r := range doc.Tokens.Roles {
		if len(r.Sessions) != 0 || r.Totals.Calls != 0 {
			t.Errorf("role %s = %+v, want none", r.Role, r)
		}
	}
	text := run("--since", "2d")
	for _, want := range []string{"Desk prompts since", "Delegations created since", "By category:", "Tokens since", "  worker: none."} {
		if !strings.Contains(text, want) {
			t.Fatalf("text report lacks %q:\n%s", want, text)
		}
	}
	// [desk] metrics_sessions = false reports as before: no tokens.
	off := Config{}
	off.Desk.MetricsSessions = boolPtr(false)
	doc = deskMetricsDoc{}
	if err := json.Unmarshal([]byte(runWith(off, "--json")), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Tokens != nil {
		t.Errorf("tokens with metrics_sessions off = %+v", doc.Tokens)
	}
	deskMetricsNear(t, "busy with sessions off", doc.Busy.Seconds, 139.83)
	if text := runWith(off, "--since", "2d"); strings.Contains(text, "Tokens since") {
		t.Errorf("text report with metrics_sessions off lists tokens:\n%s", text)
	}
	for _, bad := range [][]string{{"--since", "soon"}, {"extra"}, {"--sessions", "-1"}} {
		if err := c.Run(commandEnv{Stdout: &bytes.Buffer{}}, bad); err == nil {
			t.Fatalf("desk metrics %q passed", bad)
		}
	}
}
