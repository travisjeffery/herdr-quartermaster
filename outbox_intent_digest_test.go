package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const outboxDigestAskLine = "needs you: task-ask Pick rollout order"

func outboxDigestEnv() digestEnv {
	beads := []Bead{{ID: "task-ask", Title: "Pick rollout order", Status: StatusNeedsMe, Priority: 1,
		Notes: "QUESTION: ship region A first?", UpdatedAt: t0.Add(-time.Hour)}}
	return digestEnv{
		open:    func() ([]Bead, error) { return beads, nil },
		closed:  func(time.Time) ([]Bead, error) { return nil, nil },
		agents:  func() ([]Agent, error) { return nil, nil },
		ticker:  func() TickerState { return TickerState{} },
		snoozes: func() SnoozeState { return SnoozeState{} },
		lookup:  func([]string) (map[string]DigestPR, int, error) { return map[string]DigestPR{}, 0, nil },
	}
}

// digestAnnounces reports whether a notification announces id in full: its
// "needs you:" change line, or a line under "Needs you:" (not "Still
// waiting:").
func digestAnnounces(msg, id string) bool {
	if strings.Contains(msg, "needs you: "+id) {
		return true
	}
	_, rest, ok := strings.Cut(msg, "\nNeeds you:\n")
	if !ok {
		return false
	}
	section, _, _ := strings.Cut(rest, "\n\n")
	return strings.Contains(section, id+" ")
}

func countDigestAnnouncements(msgs []string, id string) int {
	n := 0
	for _, m := range msgs {
		if digestAnnounces(m, id) {
			n++
		}
	}
	return n
}

func seedDigestBaseline(t *testing.T) {
	t.Helper()
	if err := saveDigestState(digestState{At: t0.Add(-time.Hour), Beads: map[string]Section{}}); err != nil {
		t.Fatal(err)
	}
}

func TestDigestCrashAfterSlackNeverAnnouncesTwice(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	seedDigestBaseline(t)
	var msgs []string
	deliv := digestDelivery{slack: func(m string) error { msgs = append(msgs, m); return nil }}
	var buf bytes.Buffer

	outboxPanicCrash(t, "delivered", func() error {
		return runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf)
	})
	if len(msgs) != 1 || !digestAnnounces(msgs[0], "task-ask") || !strings.Contains(msgs[0], outboxDigestAskLine) {
		t.Fatalf("first digest did not announce task-ask:\n%v", msgs)
	}

	for i := 1; i <= 2; i++ {
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
			t.Fatalf("digest %d after crash: %v", i, err)
		}
		last := msgs[len(msgs)-1]
		if digestAnnounces(last, "task-ask") {
			t.Fatalf("digest %d after crash announced task-ask again:\n%s", i, last)
		}
		if !strings.Contains(last, "Still waiting:") || !strings.Contains(last, "delivery unconfirmed (held") ||
			!strings.Contains(last, "(1 change(s) from an interrupted delivery held unconfirmed") {
			t.Fatalf("digest %d after crash does not show the held delivery:\n%s", i, last)
		}
		md, _ := os.ReadFile(digestPath())
		if !strings.Contains(string(md), "## Delivery unconfirmed, held (1)") || !strings.Contains(string(md), "- "+outboxDigestAskLine) {
			t.Fatalf("digest.md %d after crash:\n%s", i, md)
		}
	}
	if n := countDigestAnnouncements(msgs, "task-ask"); n != 1 {
		t.Fatalf("task-ask announced %d times, want exactly once", n)
	}

	// The JSON output is its own destination. Slack's delivery of task-ask is
	// unconfirmed, so the digest's render channel never recorded it as
	// reported, and a destination first used now starts without it: the JSON
	// output announces it once, then reminds. It holds nothing of its own;
	// digest.md still lists Slack's held deliveries.
	jsonDelta := func(at time.Time) (string, []string) {
		t.Helper()
		buf.Reset()
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "none", false, true, at, &buf); err != nil {
			t.Fatal(err)
		}
		var doc digestJSON
		if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.NeedsYou) != 1 {
			t.Fatalf("digest JSON needs_you = %+v", doc.NeedsYou)
		}
		return doc.NeedsYou[0].OutboxDelta, doc.HeldChanges
	}
	if delta, held := jsonDelta(t0.Add(3 * time.Hour)); delta != OutboxDeltaNew || len(held) != 0 {
		t.Fatalf("first JSON digest: outbox_delta %q held_changes %v, want new and none", delta, held)
	}
	if delta, _ := jsonDelta(t0.Add(3*time.Hour + time.Minute)); delta != OutboxDeltaRepeat {
		t.Fatalf("second JSON digest: outbox_delta %q, want repeat", delta)
	}
	if recs, _ := listOutboxDeliveries(""); slices.ContainsFunc(recs, func(r OutboxDeliveryRecord) bool { return r.Surface == OutboxSurfaceDigest }) {
		t.Fatalf("the render channel is listed as a delivery: %+v", recs)
	}
	if md, _ := os.ReadFile(digestPath()); !strings.Contains(string(md), "delivery unconfirmed (held") || !strings.Contains(string(md), "- "+outboxDigestAskLine) {
		t.Fatalf("digest.md no longer lists Slack's held deliveries:\n%s", md)
	}

	// The operator settles both: the change line arrived, the item did not.
	held, _ := listOutboxHeld(OutboxSurfaceDigest)
	if len(held) != 2 {
		t.Fatalf("held = %+v, want the item and its change line", held)
	}
	for _, h := range held {
		if h.Surface != outboxDigestChannel(OutboxDestSlack) {
			t.Fatalf("held on %s, want digest/slack only", h.Surface)
		}
		outcome := outboxReconcileRedeliver
		if isOutboxEventID(h.ItemID) {
			outcome = outboxReconcileDelivered
		}
		if _, err := reconcileOutboxIntent(h.Surface, h.ItemID, outcome, "", t0.Add(4*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(5*time.Hour), &buf); err != nil {
		t.Fatal(err)
	}
	last := msgs[len(msgs)-1]
	if !digestAnnounces(last, "task-ask") || strings.Contains(last, "interrupted delivery") {
		t.Fatalf("digest after reconcile --redeliver:\n%s", last)
	}
	if n := countDigestAnnouncements(msgs, "task-ask"); n != 2 {
		t.Fatalf("task-ask announced %d times, want 2 (once, then once more on the operator's --redeliver)", n)
	}
}

// Killed after the outbox receipt but before the digest state: the next digest
// recomputes the same change line and must not send it again.
func TestDigestCrashAfterReceiptBeforeStateSkipsDeliveredChanges(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	seedDigestBaseline(t)
	var msgs []string
	deliv := digestDelivery{slack: func(m string) error { msgs = append(msgs, m); return nil }}
	var buf bytes.Buffer
	outboxPanicCrash(t, "commit-saved", func() error {
		return runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf)
	})
	if got := loadDigestState(); !got.At.Equal(t0.Add(-time.Hour)) {
		t.Fatalf("digest state advanced despite the crash: %v", got.At)
	}
	if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || countDigestAnnouncements(msgs, "task-ask") != 1 || strings.Contains(msgs[1], "interrupted delivery") {
		t.Fatalf("messages after a crash past the receipt:\n%v", msgs)
	}
	if held, _ := listOutboxHeld(""); len(held) != 0 {
		t.Fatalf("held = %+v, want none", held)
	}
}

func TestDigestPartialAndDefiniteFailures(t *testing.T) {
	t.Run("desktop delivered, slack failed definitively: each destination announced once", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		seedDigestBaseline(t)
		var desk, slack []string
		slackDown := true
		deliv := digestDelivery{
			desktop: func(title, body string) error { desk = append(desk, title+"\n"+body); return nil },
			slack: func(m string) error {
				if slackDown {
					return errors.New("chat.postMessage: channel_not_found")
				}
				slack = append(slack, m)
				return nil
			},
		}
		var buf bytes.Buffer
		err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "desktop,slack", false, false, t0, &buf)
		if err == nil || !strings.Contains(err.Error(), "delivery failed: slack: chat.postMessage: channel_not_found") {
			t.Fatalf("partial delivery err = %v", err)
		}
		slackDown = false
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "desktop,slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatal(err)
		}
		if countDigestAnnouncements(desk, "task-ask") != 1 || countDigestAnnouncements(slack, "task-ask") != 1 {
			t.Fatalf("announcements desktop=%d slack=%d, want 1 and 1", countDigestAnnouncements(desk, "task-ask"), countDigestAnnouncements(slack, "task-ask"))
		}
		if len(desk) != 2 || strings.Contains(desk[1], outboxDigestAskLine) {
			t.Fatalf("desktop got the change line again:\n%v", desk)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("held = %+v, want none", held)
		}
	})
	t.Run("desktop delivered, slack outcome unknown: held on slack only", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		seedDigestBaseline(t)
		var desk, slack []string
		timeout := true
		deliv := digestDelivery{
			desktop: func(title, body string) error { desk = append(desk, title+"\n"+body); return nil },
			slack: func(m string) error {
				slack = append(slack, m)
				if timeout {
					return outboxDeliveryUnknown(errors.New("read: connection reset"))
				}
				return nil
			},
		}
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "desktop,slack", false, false, t0, &buf); err == nil {
			t.Fatal("want delivery error")
		}
		timeout = false
		for i := 1; i <= 2; i++ {
			if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "desktop,slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
				t.Fatal(err)
			}
		}
		if countDigestAnnouncements(desk, "task-ask") != 1 || countDigestAnnouncements(slack, "task-ask") != 1 {
			t.Fatalf("announcements desktop=%d slack=%d, want 1 and 1 (the uncertain one, never resent)", countDigestAnnouncements(desk, "task-ask"), countDigestAnnouncements(slack, "task-ask"))
		}
		if !strings.Contains(slack[1], "delivery unconfirmed (held") || strings.Contains(desk[1], "delivery unconfirmed") {
			t.Fatalf("held marker on the wrong destination:\ndesktop: %s\nslack: %s", desk[1], slack[1])
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestDesktop)); len(held) != 0 {
			t.Fatalf("desktop held = %+v", held)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("slack held = %+v, want the item and its change line", held)
		}
	})
	t.Run("only target failed definitively: released, retried once", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		seedDigestBaseline(t)
		var slack []string
		down := true
		deliv := digestDelivery{slack: func(m string) error {
			if down {
				return errors.New("HTTP 500: unavailable")
			}
			slack = append(slack, m)
			return nil
		}}
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf); err == nil {
			t.Fatal("want delivery error")
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("definite failure left held: %+v", held)
		}
		down = false
		for i := 1; i <= 2; i++ {
			if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
				t.Fatal(err)
			}
		}
		if n := countDigestAnnouncements(slack, "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
	})
}

// A ledger from before destinations had their own channels: each destination
// starts from the shared channel, so nothing already reported is announced
// again after the upgrade.
func TestDigestDestinationChannelsSeedFromSharedChannel(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	var slack []string
	deliv := digestDelivery{slack: func(m string) error { slack = append(slack, m); return nil }}
	var buf bytes.Buffer
	// The previous release delivered and recorded task-ask on "digest".
	if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), digestDelivery{}, "none", false, false, t0, &buf); err != nil {
		t.Fatal(err)
	}
	l, _ := loadOutboxLedger()
	if _, ok := l.Channels[OutboxSurfaceDigest].Entries["task-ask"]; !ok || len(l.Channels) != 1 {
		t.Fatalf("shared channel not recorded alone: %+v", l.Channels)
	}
	if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
		t.Fatal(err)
	}
	if len(slack) != 1 || digestAnnounces(slack[0], "task-ask") || !strings.Contains(slack[0], "still waiting, day 1") {
		t.Fatalf("slack after upgrade:\n%v", slack)
	}
	l, _ = loadOutboxLedger()
	if _, ok := l.Channels[outboxDigestChannel(OutboxDestSlack)].Entries["task-ask"]; !ok {
		t.Fatalf("slack channel not seeded: %+v", l.Channels)
	}
}

// With an unreadable ledger no intent can be recorded, so nothing is sent:
// digest.md says why, the digest state does not advance, and once the ledger
// reads again the items are announced once.
func TestDigestUnreadableLedgerSendsNothing(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	seedDigestBaseline(t)
	if err := os.WriteFile(outboxLedgerPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var slack []string
	deliv := digestDelivery{slack: func(m string) error { slack = append(slack, m); return nil }}
	var buf bytes.Buffer
	err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, true, t0, &buf)
	if err == nil || !strings.Contains(err.Error(), "nothing was sent") || len(slack) != 0 || buf.Len() != 0 {
		t.Fatalf("unreadable ledger: err=%v slack=%v stdout=%q", err, slack, buf.String())
	}
	if md, _ := os.ReadFile(digestPath()); !strings.Contains(string(md), "nothing was sent") {
		t.Fatalf("digest.md does not explain:\n%s", md)
	}
	if got := loadDigestState(); !got.At.Equal(t0.Add(-time.Hour)) {
		t.Fatalf("digest state advanced: %v", got.At)
	}
	if err := os.Remove(outboxLedgerPath()); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
			t.Fatal(err)
		}
	}
	if n := countDigestAnnouncements(slack, "task-ask"); n != 1 {
		t.Fatalf("announcements after the ledger recovered = %d, want 1", n)
	}
}

func TestDeskContextUnreadableLedgerWithholdsAnnouncements(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outboxLedgerPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(outboxLedgerPath())
	var out bytes.Buffer
	if err := deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{outboxCrashGate()}, now: t0}, false, &out); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.Contains(s, outboxCrashGateQuestion) || !strings.Contains(s, "task-gate") || !strings.Contains(s, "full text withheld") {
		t.Fatalf("desk view with an unreadable ledger:\n%s", s)
	}
	if after, _ := os.ReadFile(outboxLedgerPath()); !bytes.Equal(before, after) {
		t.Fatal("desk view wrote over an unreadable ledger")
	}
	out.Reset()
	if err := deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{outboxCrashGate()}, now: t0}, true, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"outbox_delta": "withheld"`) {
		t.Fatalf("desk JSON does not mark the decision withheld:\n%s", out.String())
	}
}

// outboxFileSinks are inert digest destinations that append each message, as
// one JSON string per line, to dir/<dest>.jsonl: a durable record of every
// sink call that survives a SIGKILL. Nothing is sent anywhere.
func outboxFileSinks(dir string) digestDelivery {
	appendMsg := func(dest, msg string) error {
		f, err := os.OpenFile(filepath.Join(dir, dest+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		b, _ := json.Marshal(msg)
		_, err = f.Write(append(b, '\n'))
		return errors.Join(err, f.Close())
	}
	return digestDelivery{
		desktop: func(title, body string) error { return appendMsg(OutboxDestDesktop, title+"\n"+body) },
		slack:   func(msg string) error { return appendMsg(OutboxDestSlack, msg) },
	}
}

func readOutboxSinkCalls(t *testing.T, dir, dest string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, dest+".jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var m string
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// outboxDigestCrashStages kill a desktop+slack digest at a stage of the
// desktop pass (nth 1) or the slack pass (nth 2).
var outboxDigestCrashStages = []struct {
	name, stage string
	nth         int
	// heldOn is the destination left with an unconfirmed delivery.
	heldOn string
}{
	{"desktop/intent-committed", "intent-committed", 1, OutboxDestDesktop},
	{"desktop/delivered", "delivered", 1, OutboxDestDesktop},
	{"slack/intent-committed", "intent-committed", 2, OutboxDestSlack},
	{"slack/delivered", "delivered", 2, OutboxDestSlack},
	{"slack/commit-before-save", "commit-before-save", 2, OutboxDestSlack},
	{"slack/commit-saved", "commit-saved", 2, ""},
}

// checkDigestAfterCrash runs two more digests and checks, per destination,
// that task-ask was announced at most once (exactly once where nothing is
// held), that only the destination killed mid-delivery holds anything, and
// that the crash made no more sink calls than a crash-free run of the same
// schedule would.
func checkDigestAfterCrash(t *testing.T, sinks string, heldOn string, crashFreeCalls map[string]int) {
	t.Helper()
	var buf bytes.Buffer
	for i := 1; i <= 2; i++ {
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), outboxFileSinks(sinks), "desktop,slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
			t.Fatalf("digest %d after crash: %v", i, err)
		}
	}
	for _, dest := range []string{OutboxDestDesktop, OutboxDestSlack} {
		calls := readOutboxSinkCalls(t, sinks, dest)
		n := countDigestAnnouncements(calls, "task-ask")
		held, err := listOutboxHeld(outboxDigestChannel(dest))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case dest == heldOn && len(held) != 2:
			t.Errorf("%s: held = %+v, want the item and its change line", dest, held)
		case dest != heldOn && len(held) != 0:
			t.Errorf("%s: held = %+v, want none", dest, held)
		case dest != heldOn && n != 1:
			t.Errorf("%s: task-ask announced %d times, want exactly 1", dest, n)
		case n > 1:
			t.Errorf("%s: task-ask announced %d times, want at most 1", dest, n)
		}
		if len(calls) > crashFreeCalls[dest] {
			t.Errorf("%s: %d sink calls, more than the %d of a crash-free run", dest, len(calls), crashFreeCalls[dest])
		}
	}
}

// digestCrashFreeCalls is the sink calls per destination of three digests
// with no crash: the baseline a crashed schedule may not exceed.
func digestCrashFreeCalls(t *testing.T) map[string]int {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	seedDigestBaseline(t)
	sinks := t.TempDir()
	var buf bytes.Buffer
	for i := 0; i <= 2; i++ {
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), outboxFileSinks(sinks), "desktop,slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
			t.Fatal(err)
		}
	}
	out := map[string]int{}
	for _, dest := range []string{OutboxDestDesktop, OutboxDestSlack} {
		calls := readOutboxSinkCalls(t, sinks, dest)
		if n := countDigestAnnouncements(calls, "task-ask"); n != 1 {
			t.Fatalf("crash-free %s announced task-ask %d times", dest, n)
		}
		out[dest] = len(calls)
	}
	return out
}

func TestDigestCrashMatrixPerDestination(t *testing.T) {
	baseline := digestCrashFreeCalls(t)
	for _, tc := range outboxDigestCrashStages {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			t.Setenv("QUARTERMASTER_STATE_DIR", state)
			seedDigestBaseline(t)
			sinks := t.TempDir()
			runOutboxCrashHelper(t, "QM_OUTBOX_CRASH_STATE="+state, "QM_OUTBOX_CRASH_STAGE="+tc.stage,
				fmt.Sprintf("QM_OUTBOX_CRASH_NTH=%d", tc.nth), "QM_OUTBOX_CRASH_COUNTER="+sinks, "QM_OUTBOX_CRASH_MODE=digest")
			checkDigestAfterCrash(t, sinks, tc.heldOn, baseline)
		})
	}
}
