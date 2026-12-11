package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The crash tests' only effect is an inert counter: a JSON file of how many
// times each item was announced in full. No sink, endpoint, notification or
// message is involved.

func bumpOutboxCounter(path, item string) error {
	counts := map[string]int{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &counts); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	counts[item]++
	b, err := json.Marshal(counts)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func readOutboxCounter(t *testing.T, path string) map[string]int {
	t.Helper()
	counts := map[string]int{}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return counts
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &counts); err != nil {
		t.Fatal(err)
	}
	return counts
}

func outboxCrashCandidate(item string) OutboxCandidate {
	return OutboxCandidate{ItemID: item, Status: "needs_you", ContentHash: outboxContentHash(map[string]string{"item": item, "status": "needs_you"})}
}

// outboxCrashPass is one renderer pass over item on the desk surface: like
// the desk and digest renderers, it announces the item in full (bumping the
// inert counter) only when the ledger classifies it new or changed.
func outboxCrashPass(counter, item string, now time.Time, during func()) (string, error) {
	l, err := loadOutboxLedger()
	if err != nil {
		return "", err
	}
	cand := outboxCrashCandidate(item)
	ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, cand, now)
	_, err = outboxPass{
		Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{cand},
		Cursor: now.UTC().Format(outboxCursorTimeFormat), Now: now, Basis: &l,
	}.run(func() error {
		if !outboxAnnounces(ev.Delta) {
			return nil
		}
		if err := bumpOutboxCounter(counter, item); err != nil {
			return err
		}
		if during != nil {
			during()
		}
		return nil
	})
	return ev.Delta, err
}

// outboxCrashGate is a desk decision with a full question to announce.
func outboxCrashGate() DeskEventItem {
	class7, rec := 7, 1
	return DeskEventItem{
		DeskEvent: DeskEvent{
			Kind: DeskDecisionNeeded, Bead: "task-gate", Key: "needs_me|task-gate|h1",
			Reason: needsMeGateAboveLevel, Class: &class7,
			Question:       "QUESTION: Apply plan v1?\nOPTIONS:\n1. Apply\n2. Hold",
			Options:        []InboxQuestionOption{{N: 1, Label: "Apply"}, {N: 2, Label: "Hold"}},
			Recommendation: &rec, ExpectHash: "h1", At: t0,
		},
		File: "100-task-gate-decision_needed.json",
	}
}

const outboxCrashGateQuestion = "QUESTION: Apply plan v1?"

func outboxCrashDeskCfg() Config {
	return Config{CoordinatorName: "quartermaster", CoordinatorMode: coordinatorModeDelegated, Operator: "tj"}
}

// outboxCountingWriter is the desk view's reader: it counts each render that
// announces task-gate in full.
type outboxCountingWriter struct {
	counter string
	buf     bytes.Buffer
	during  func()
}

func (w *outboxCountingWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	if strings.Contains(string(p), outboxCrashGateQuestion) {
		if err := bumpOutboxCounter(w.counter, "task-gate"); err != nil {
			return 0, err
		}
		if w.during != nil {
			w.during()
		}
	}
	return len(p), nil
}

func outboxSelfKill() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	time.Sleep(time.Minute)
}

// TestOutboxCrashHelperProcess is the process the crash tests SIGKILL at one
// stage of a two-phase delivery. It runs only when they start it.
func TestOutboxCrashHelperProcess(t *testing.T) {
	if os.Getenv("QM_OUTBOX_CRASH_HELPER") != "1" {
		t.Skip("helper process for the outbox crash tests")
	}
	// TestMain clears these; the parent passes them under other names.
	os.Setenv("QUARTERMASTER_STATE_DIR", os.Getenv("QM_OUTBOX_CRASH_STATE"))
	if c := os.Getenv("QM_OUTBOX_CRASH_CONFIG"); c != "" {
		os.Setenv("QUARTERMASTER_CONFIG_DIR", c)
	}
	stage := os.Getenv("QM_OUTBOX_CRASH_STAGE")
	counter := os.Getenv("QM_OUTBOX_CRASH_COUNTER")
	nth, hits := 1, 0
	if n, err := strconv.Atoi(os.Getenv("QM_OUTBOX_CRASH_NTH")); err == nil && n > 0 {
		nth = n
	}
	outboxDeliveryFaultHook = func(s string) {
		if s == stage {
			if hits++; hits == nth {
				outboxSelfKill()
			}
		}
	}
	var during func()
	if stage == "during-deliver" {
		during = outboxSelfKill
	}
	var err error
	switch os.Getenv("QM_OUTBOX_CRASH_MODE") {
	case "digest":
		err = runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), outboxFileSinks(counter), "desktop,slack", false, false, t0, io.Discard)
	case "desk":
		w := &outboxCountingWriter{counter: counter, during: during}
		err = deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{outboxCrashGate()}, now: t0}, false, w)
	default:
		_, err = outboxCrashPass(counter, os.Getenv("QM_OUTBOX_CRASH_ITEM"), t0, during)
	}
	t.Fatalf("helper reached the end without crashing at %q (err=%v)", stage, err)
}

// runOutboxCrashHelper runs the helper process and requires that it died of
// SIGKILL at its stage.
func runOutboxCrashHelper(t *testing.T, env ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutboxCrashHelperProcess$", "-test.count=1")
	cmd.Env = append(append(os.Environ(), "QM_OUTBOX_CRASH_HELPER=1"), env...)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("helper did not crash: err=%v\n%s", err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("helper exited %v, want killed by SIGKILL\n%s", err, out)
	}
}

// outboxCrashStages are the fault points around the commit boundary: before
// delivery (intent recorded), during it, after it and before the receipt
// (the reported window), inside the receipt transaction, and after it.
var outboxCrashStages = []struct {
	stage          string
	wantDeliveries int
	wantHeld       bool
}{
	{"intent-committed", 0, true},
	{"during-deliver", 1, true},
	{"delivered", 1, true},
	{"commit-before-save", 1, true},
	{"commit-saved", 1, false},
}

// checkOutboxAfterCrash runs three more passes (restarts and retries) and
// checks exactly-once: the item is announced at most once in all, a delivery
// whose outcome is unknown is held (listed, never re-announced, never
// recorded as delivered), and the basis-less contract refuses it too.
func checkOutboxAfterCrash(t *testing.T, counter, item string, wantDeliveries int, wantHeld bool) {
	t.Helper()
	if got := readOutboxCounter(t, counter)[item]; got != wantDeliveries {
		t.Fatalf("deliveries after crash = %d, want %d", got, wantDeliveries)
	}
	wantDelta := OutboxDeltaRepeat
	if wantHeld {
		wantDelta = OutboxDeltaHeld
	}
	for i := 1; i <= 3; i++ {
		delta, err := outboxCrashPass(counter, item, t0.Add(time.Duration(i)*time.Minute), nil)
		if err != nil {
			t.Fatalf("pass %d after crash: %v", i, err)
		}
		if delta != wantDelta {
			t.Fatalf("pass %d after crash classified %q, want %q", i, delta, wantDelta)
		}
	}
	if got := readOutboxCounter(t, counter)[item]; got != wantDeliveries {
		t.Fatalf("deliveries after crash and three more passes = %d, want %d (exactly once)", got, wantDeliveries)
	}
	recs, err := listOutboxDeliveries(OutboxSurfaceDesk)
	if err != nil {
		t.Fatal(err)
	}
	cand := outboxCrashCandidate(item)
	effect := outboxEffectID(OutboxSurfaceDesk, item, cand.Status, cand.ContentHash, t0)
	var states []string
	for _, r := range recs {
		if r.ItemID == item {
			if r.EffectID != effect {
				t.Fatalf("record effect %s, want %s", r.EffectID, effect)
			}
			states = append(states, r.State)
		}
	}
	want := []string{OutboxDeliveryDelivered}
	if wantHeld {
		want = []string{OutboxDeliveryHeld} // pending/unknown is not delivered
	}
	if strings.Join(states, ",") != strings.Join(want, ",") {
		t.Fatalf("delivery records for %s = %v, want %v", item, states, want)
	}
	if !wantHeld {
		return
	}
	err = deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{cand}, "", false, t0.Add(time.Hour), func() error {
		return bumpOutboxCounter(counter, item)
	})
	if !errors.Is(err, errOutboxHeld) {
		t.Fatalf("basis-less delivery of a held item = %v, want errOutboxHeld", err)
	}
	if got := readOutboxCounter(t, counter)[item]; got != wantDeliveries {
		t.Fatalf("basis-less delivery of a held item delivered it: %d", got)
	}
}

func TestOutboxCrashAroundCommitDeliversExactlyOnce(t *testing.T) {
	for _, tc := range outboxCrashStages {
		t.Run(tc.stage, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			t.Setenv("QUARTERMASTER_STATE_DIR", state)
			counter := filepath.Join(t.TempDir(), "inert-counter.json")
			runOutboxCrashHelper(t, "QM_OUTBOX_CRASH_STATE="+state, "QM_OUTBOX_CRASH_STAGE="+tc.stage,
				"QM_OUTBOX_CRASH_COUNTER="+counter, "QM_OUTBOX_CRASH_ITEM=item-b2")
			checkOutboxAfterCrash(t, counter, "item-b2", tc.wantDeliveries, tc.wantHeld)
		})
	}
}

// After a crash the operator settles the held delivery: --redeliver when it
// never arrived announces it once more, --delivered records it.
func TestOutboxCrashThenReconcile(t *testing.T) {
	for _, tc := range []struct {
		stage, outcome string
		wantDeliveries int
	}{
		{"intent-committed", outboxReconcileRedeliver, 1},
		{"delivered", outboxReconcileDelivered, 1},
	} {
		t.Run(tc.stage+"/"+tc.outcome, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			t.Setenv("QUARTERMASTER_STATE_DIR", state)
			counter := filepath.Join(t.TempDir(), "inert-counter.json")
			runOutboxCrashHelper(t, "QM_OUTBOX_CRASH_STATE="+state, "QM_OUTBOX_CRASH_STAGE="+tc.stage,
				"QM_OUTBOX_CRASH_COUNTER="+counter, "QM_OUTBOX_CRASH_ITEM=item-b2")
			if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-b2", tc.outcome, "", t0.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			for i := 2; i <= 4; i++ {
				if _, err := outboxCrashPass(counter, "item-b2", t0.Add(time.Duration(i)*time.Minute), nil); err != nil {
					t.Fatal(err)
				}
			}
			if got := readOutboxCounter(t, counter)["item-b2"]; got != tc.wantDeliveries {
				t.Fatalf("deliveries = %d, want %d", got, tc.wantDeliveries)
			}
			if held, err := listOutboxHeld(""); err != nil || len(held) != 0 {
				t.Fatalf("held after reconcile = %+v, %v", held, err)
			}
		})
	}
}

// The desk view itself, killed after it wrote the output and before the
// receipt: the next renders list the decision held, never in full again.
func TestDeskContextCrashAfterWriteNeverAnnouncesTwice(t *testing.T) {
	for _, stage := range []string{"during-deliver", "delivered"} {
		t.Run(stage, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			t.Setenv("QUARTERMASTER_STATE_DIR", state)
			counter := filepath.Join(t.TempDir(), "inert-counter.json")
			runOutboxCrashHelper(t, "QM_OUTBOX_CRASH_STATE="+state, "QM_OUTBOX_CRASH_STAGE="+stage,
				"QM_OUTBOX_CRASH_COUNTER="+counter, "QM_OUTBOX_CRASH_MODE=desk")
			if got := readOutboxCounter(t, counter)["task-gate"]; got != 1 {
				t.Fatalf("announcements after crash = %d, want 1", got)
			}
			for i := 1; i <= 3; i++ {
				w := &outboxCountingWriter{counter: counter}
				in := deskContextInput{events: []DeskEventItem{outboxCrashGate()}, now: t0.Add(time.Duration(i) * time.Hour)}
				if err := deskContextCmdWith(outboxCrashDeskCfg(), in, false, w); err != nil {
					t.Fatalf("render %d: %v", i, err)
				}
				out := w.buf.String()
				if !strings.Contains(out, "task-gate") || !strings.Contains(out, "delivery unconfirmed (held") {
					t.Fatalf("render %d does not list the held decision:\n%s", i, out)
				}
			}
			if got := readOutboxCounter(t, counter)["task-gate"]; got != 1 {
				t.Fatalf("announcements after crash and three renders = %d, want 1", got)
			}
			if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "needs_me:task-gate", outboxReconcileDelivered, "", t0.Add(4*time.Hour)); err != nil {
				t.Fatal(err)
			}
			w := &outboxCountingWriter{counter: counter}
			in := deskContextInput{events: []DeskEventItem{outboxCrashGate()}, now: t0.Add(30 * time.Hour)}
			if err := deskContextCmdWith(outboxCrashDeskCfg(), in, false, w); err != nil {
				t.Fatal(err)
			}
			if out := w.buf.String(); !strings.Contains(out, "still waiting, day 2") || strings.Contains(out, outboxCrashGateQuestion) {
				t.Fatalf("render after reconcile --delivered:\n%s", out)
			}
		})
	}
}

// outboxPanicCrash runs fn and simulates a process crash at stage: the fault
// hook panics there, so nothing after it (the receipt) runs. Durable state is
// exactly what a SIGKILL would leave; each pass reloads it.
func outboxPanicCrash(t *testing.T, stage string, fn func() error) {
	t.Helper()
	type crash struct{}
	outboxDeliveryFaultHook = func(s string) {
		if s == stage {
			panic(crash{})
		}
	}
	defer func() {
		outboxDeliveryFaultHook = nil
		r := recover()
		if _, ok := r.(crash); !ok {
			if r != nil {
				panic(r)
			}
			t.Fatalf("no crash at %s", stage)
		}
	}()
	_ = fn()
}

func TestOutboxDefiniteFailureReleasesUnknownHolds(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	counter := filepath.Join(t.TempDir(), "inert-counter.json")
	cand := outboxCrashCandidate("item-f")
	pass := func(now time.Time, deliver func() error) error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		_, err = outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{cand}, Now: now, Basis: &l}.run(deliver)
		return err
	}

	// A definite failure delivered nothing: the intent is released and the
	// retry announces once.
	if err := pass(t0, func() error { return errors.New("connection refused") }); err == nil {
		t.Fatal("want delivery error")
	}
	if held, _ := listOutboxHeld(""); len(held) != 0 {
		t.Fatalf("definite failure left held: %+v", held)
	}
	if _, err := os.Stat(outboxLedgerPath()); !os.IsNotExist(err) {
		t.Fatalf("released intent left a ledger file: %v", err)
	}
	if err := pass(t0, func() error { return bumpOutboxCounter(counter, cand.ItemID) }); err != nil {
		t.Fatal(err)
	}

	// An unknown outcome (sent, then timed out) holds the next effect.
	changed := cand
	changed.ContentHash = outboxContentHash("v2")
	cand = changed
	err := pass(t0.Add(time.Hour), func() error {
		_ = bumpOutboxCounter(counter, cand.ItemID)
		return outboxDeliveryUnknown(errors.New("read: connection reset"))
	})
	if !errors.Is(err, errOutboxDeliveryUnknown) || err.Error() != "read: connection reset" {
		t.Fatalf("unknown outcome err = %v", err)
	}
	held, _ := listOutboxHeld(OutboxSurfaceDesk)
	if len(held) != 1 || held[0].ContentHash != changed.ContentHash {
		t.Fatalf("held = %+v, want the v2 effect", held)
	}
	l, _ := loadOutboxLedger()
	if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, changed, t0.Add(2*time.Hour)); ev.Delta != OutboxDeltaHeld {
		t.Fatalf("after unknown outcome classified %q, want held", ev.Delta)
	}
	if e := l.Channels[OutboxSurfaceDesk].Entries[cand.ItemID]; e.ContentHash == changed.ContentHash {
		t.Fatalf("unknown outcome recorded as delivered: %+v", e)
	}
	if got := readOutboxCounter(t, counter)[cand.ItemID]; got != 2 {
		t.Fatalf("deliveries = %d, want 2 (v1 once, v2 once)", got)
	}

	// A receipt that cannot be saved after a good delivery leaves it held.
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	outboxPanicCrash(t, "commit-before-save", func() error {
		return pass(t0, func() error { return nil })
	})
	if held, _ := listOutboxHeld(""); len(held) != 1 {
		t.Fatalf("crash inside the receipt left held = %+v, want 1", held)
	}
}

func TestOutboxHeldClearsOnContentChangeAndVanish(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	counter := filepath.Join(t.TempDir(), "inert-counter.json")
	outboxPanicCrash(t, "delivered", func() error {
		_, err := outboxCrashPass(counter, "item-c", t0, nil)
		return err
	})
	// The item's content changes: a new effect, announced once, superseding
	// the held one, and receipted.
	cand := outboxCrashCandidate("item-c")
	cand.Status = "needs_you:command"
	l, _ := loadOutboxLedger()
	if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, cand, t0.Add(time.Hour)); ev.Delta != OutboxDeltaNew {
		t.Fatalf("changed content while held classified %q, want new", ev.Delta)
	}
	if _, err := (outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{cand}, Now: t0.Add(time.Hour), Basis: &l}).run(func() error {
		return bumpOutboxCounter(counter, "item-c-v2")
	}); err != nil {
		t.Fatal(err)
	}
	if held, _ := listOutboxHeld(""); len(held) != 0 {
		t.Fatalf("superseded intent still held: %+v", held)
	}
	if c := readOutboxCounter(t, counter); c["item-c"] != 1 || c["item-c-v2"] != 1 {
		t.Fatalf("counter = %v", c)
	}

	// A held item that stops being pending is pruned on a full render once
	// past the grace a concurrent pass may need; a held event is kept.
	outboxPanicCrash(t, "delivered", func() error {
		_, err := outboxCrashPass(counter, "item-v", t0.Add(2*time.Hour), nil)
		return err
	})
	ev := digestChangeOutboxCandidate("merged: acme/app#42 (task-x)")
	l, _ = loadOutboxLedger()
	putOutboxIntent(&l, OutboxIntent{Surface: OutboxSurfaceDesk, ItemID: ev.ItemID, Status: ev.Status, ContentHash: ev.ContentHash, RecordedAt: t0}, t0)
	if err := withOutboxLedgerLock(func() error { return saveOutboxLedgerLocked(l) }); err != nil {
		t.Fatal(err)
	}
	other := outboxCrashCandidate("item-other")
	if _, err := commitOutboxSurface(OutboxSurfaceDesk, []OutboxCandidate{other}, "", true, t0.Add(2*time.Hour+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if held, _ := listOutboxHeld(""); len(held) != 2 {
		t.Fatalf("intent pruned inside the grace window: %+v", held)
	}
	if _, err := commitOutboxSurface(OutboxSurfaceDesk, []OutboxCandidate{other}, "", true, t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	held, _ := listOutboxHeld("")
	if len(held) != 1 || held[0].ItemID != ev.ItemID {
		t.Fatalf("held after a full render without item-v = %+v, want only the event", held)
	}
}

func TestOutboxStaleBasisRefusesWithoutDelivering(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cand := outboxCrashCandidate("item-s")
	basis, _ := loadOutboxLedger()
	// A concurrent pass announces and records item-s after our render.
	if err := deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{cand}, "", false, t0, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	called := false
	_, err := outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{cand}, Now: t0, Basis: &basis}.run(func() error {
		called = true
		return nil
	})
	if !errors.Is(err, errOutboxStale) || called {
		t.Fatalf("stale basis: err=%v delivered=%v, want errOutboxStale without delivering", err, called)
	}

	// Rendered as a repeat, but the ledger lost the entry since: announcing
	// it is needed, so the render is stale too.
	basis, _ = loadOutboxLedger()
	if _, err := commitOutboxSurface(OutboxSurfaceDesk, nil, "", true, t0); err != nil {
		t.Fatal(err)
	}
	_, err = outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{cand}, Now: t0, Basis: &basis}.run(func() error {
		called = true
		return nil
	})
	if !errors.Is(err, errOutboxStale) || called {
		t.Fatalf("repeat basis now new: err=%v delivered=%v", err, called)
	}

	// The desk view re-renders on a stale basis instead of failing.
	gate := outboxCrashGate()
	in := deskContextInput{events: []DeskEventItem{gate}, now: t0}
	var out bytes.Buffer
	if err := deskContextCmdWith(outboxCrashDeskCfg(), in, false, &out); err != nil {
		t.Fatal(err)
	}
}

func TestDeskDeltaHeldAfterCrash(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := outboxCrashDeskCfg()
	class7, rec := 7, 1
	deskReadStore(t, DeskEvent{
		Kind: DeskDecisionNeeded, Bead: "task-gate", Key: "needs_me|task-gate|h1",
		Reason: needsMeGateAboveLevel, Class: &class7,
		Question: "Apply staged update?", Options: []InboxQuestionOption{{N: 1, Label: "Yes"}, {N: 2, Label: "No"}},
		Recommendation: &rec, ExpectHash: "h1", At: t0,
	})
	full := 0
	deliver := func(doc deskReadDoc) error {
		for _, e := range doc.Events {
			if e.Decision != nil && !outboxDeltaCollapsed(e.Decision.OutboxDelta) {
				full++
			}
		}
		return nil
	}
	outboxPanicCrash(t, "delivered", func() error {
		_, err := deliverDeskDelta(cfg, 0, deskReadDefaultLimit, nil, t0, deliver)
		return err
	})
	for i := 1; i <= 3; i++ {
		doc, err := deliverDeskDelta(cfg, 0, deskReadDefaultLimit, nil, t0.Add(time.Duration(i)*time.Hour), deliver)
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Events) != 1 || doc.Events[0].Decision == nil || doc.Events[0].Decision.OutboxDelta != OutboxDeltaHeld {
			t.Fatalf("pass %d events = %+v, want the decision held", i, doc.Events)
		}
	}
	if full != 1 {
		t.Fatalf("full announcements = %d, want 1", full)
	}
	// The read-only read reports it held too.
	doc, err := readDeskDeltaWith(cfg, 0, deskReadDefaultLimit, nil, t0.Add(5*time.Hour))
	if err != nil || len(doc.Events) != 1 || doc.Events[0].Decision.OutboxDelta != OutboxDeltaHeld {
		t.Fatalf("readDeskDeltaWith = %+v, %v", doc.Events, err)
	}
}

func TestOutboxEffectIDAndRecords(t *testing.T) {
	id := outboxEffectID("desk", "item", "needs_you", "h", t0)
	if id != outboxEffectID("desk", "item", "needs_you", "h", t0.Add(400*time.Nanosecond)) || len(id) != 64 {
		t.Fatalf("effect id not stable (to the microsecond): %s", id)
	}
	for _, other := range []string{
		outboxEffectID("digest", "item", "needs_you", "h", t0),
		outboxEffectID("desk", "item2", "needs_you", "h", t0),
		outboxEffectID("desk", "item", "needs_you:x", "h", t0),
		outboxEffectID("desk", "item", "needs_you", "h2", t0),
		outboxEffectID("desk", "item\x00needs_you", "", "h", t0),
		outboxEffectID("desk", "item", "needs_you", "h", t0.Add(time.Microsecond)), // a later occurrence
	} {
		if other == id {
			t.Fatalf("effect ids collide: %s", id)
		}
	}

	l := newOutboxLedger()
	applyOutboxCommit(&l, OutboxSurfaceDesk, []OutboxCandidate{{ItemID: "a", Status: "s", ContentHash: "h"}}, func(string) bool { return true }, "", true, t0)
	slackCh := outboxDigestChannel(OutboxDestSlack)
	putOutboxIntent(&l, OutboxIntent{Surface: slackCh, ItemID: "b", Status: "s2", ContentHash: "h2", RecordedAt: t0.Add(time.Nanosecond * 1500)}, t0)
	recs := outboxDeliveryRecords(l, "")
	if len(recs) != 2 {
		t.Fatalf("records = %+v", recs)
	}
	if r := recs[0]; r.Surface != "desk" || r.ItemID != "a" || r.State != OutboxDeliveryDelivered || r.Evidence != OutboxEvidenceSenderLedger || r.EffectID != outboxEffectID("desk", "a", "s", "h", t0) {
		t.Fatalf("delivered record = %+v", r)
	}
	if r := recs[1]; r.Surface != slackCh || r.ItemID != "b" || r.State != OutboxDeliveryHeld || r.Evidence != "" || !r.At.Equal(t0.Add(time.Microsecond)) ||
		r.EffectID != outboxEffectID(slackCh, "b", "s2", "h2", t0.Add(time.Microsecond)) {
		t.Fatalf("held record = %+v (recorded time kept to the microsecond)", r)
	}
	if got := outboxDeliveryRecords(l, "desk"); len(got) != 1 || got[0].ItemID != "a" {
		t.Fatalf("desk records = %+v", got)
	}
	if got := outboxDeliveryRecords(l, "digest"); len(got) != 1 || got[0].Surface != slackCh {
		t.Fatalf("digest records (with destinations) = %+v", got)
	}
	// The same item announced on two destinations is two effects.
	if outboxEffectID(slackCh, "b", "s2", "h2", t0) == outboxEffectID(outboxDigestChannel(OutboxDestDesktop), "b", "s2", "h2", t0) {
		t.Fatal("per-destination effect ids collide")
	}
}

func TestOutboxCmdHeldAndReconcile(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	counter := filepath.Join(t.TempDir(), "inert-counter.json")
	outboxPanicCrash(t, "delivered", func() error {
		_, err := outboxCrashPass(counter, "item-r", t0, nil)
		return err
	})
	ev := digestChangeOutboxCandidate("closed: task-z Ship it")
	l, _ := loadOutboxLedger()
	slackCh := outboxDigestChannel(OutboxDestSlack)
	putOutboxIntent(&l, OutboxIntent{Surface: slackCh, ItemID: ev.ItemID, Status: ev.Status, ContentHash: ev.ContentHash, RecordedAt: t0}, t0)
	if err := withOutboxLedgerLock(func() error { return saveOutboxLedgerLocked(l) }); err != nil {
		t.Fatal(err)
	}
	env := func(getenv map[string]string) (commandEnv, *bytes.Buffer) {
		var out bytes.Buffer
		return commandEnv{Cfg: Config{Operator: "tj"}, Stdout: &out, Stderr: &out, Getenv: func(k string) string { return getenv[k] }}, &out
	}

	e, out := env(nil)
	if err := outboxCmd(e, []string{"held"}); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "item-r") || !strings.Contains(s, "closed: task-z Ship it") {
		t.Fatalf("outbox held:\n%s", s)
	}
	e, out = env(nil)
	if err := outboxCmd(e, []string{"held", "--surface", "digest", "--json"}); err != nil {
		t.Fatal(err)
	}
	var recs []OutboxDeliveryRecord
	if err := json.Unmarshal(out.Bytes(), &recs); err != nil || len(recs) != 1 || recs[0].ItemID != ev.ItemID {
		t.Fatalf("outbox held --json = %s (%v)", out.String(), err)
	}

	// Layer 2 may not settle it; a change line cannot be resent; usage errors.
	e, _ = env(map[string]string{layerEnv: layerExec})
	if err := outboxCmd(e, []string{"reconcile", "desk", "item-r", "--delivered"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("layer 2 reconcile = %v", err)
	}
	e, _ = env(nil)
	if err := outboxCmd(e, []string{"reconcile", slackCh, ev.ItemID, "--redeliver"}); err == nil || !strings.Contains(err.Error(), "can't be sent again") {
		t.Fatalf("redeliver change line = %v", err)
	}
	for _, args := range [][]string{
		{"reconcile", "desk", "item-r"},
		{"reconcile", "desk", "item-r", "--delivered", "--redeliver"},
		{"reconcile", "desk"},
		{"bogus"},
		{},
	} {
		if err := outboxCmd(e, args); err == nil {
			t.Fatalf("outbox %v succeeded", args)
		}
	}
	for _, surface := range []string{"mail", "digest", "digest/fax", "intent:desk"} {
		if err := outboxCmd(e, []string{"reconcile", surface, "item-r", "--delivered"}); err == nil {
			t.Fatalf("reconcile on %q accepted", surface)
		}
	}
	if err := outboxCmd(e, []string{"reconcile", "desk", "nope", "--delivered"}); err == nil || !strings.Contains(err.Error(), "no held delivery") {
		t.Fatalf("reconcile of nothing = %v", err)
	}

	e, out = env(nil)
	if err := outboxCmd(e, []string{"reconcile", "--delivered", slackCh, ev.ItemID}); err != nil {
		t.Fatal(err)
	}
	e, out = env(nil)
	if err := outboxCmd(e, []string{"reconcile", "desk", "item-r", "--redeliver"}); err != nil || !strings.Contains(out.String(), "released") {
		t.Fatalf("reconcile --redeliver = %v %s", err, out.String())
	}
	if held, _ := listOutboxHeld(""); len(held) != 0 {
		t.Fatalf("held after reconcile = %+v", held)
	}
	recs2, _ := listOutboxDeliveries(OutboxSurfaceDigest)
	if len(recs2) != 1 || recs2[0].State != OutboxDeliveryDelivered || recs2[0].ItemID != ev.ItemID || recs2[0].Surface != slackCh {
		t.Fatalf("digest receipts after --delivered = %+v", recs2)
	}
	journal, _ := readJournal(time.Time{})
	n := 0
	for _, r := range journal {
		if r.Kind == journalOutbox {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("journal outbox records = %d, want 2", n)
	}
	if _, err := outboxCrashPass(counter, "item-r", t0.Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if got := readOutboxCounter(t, counter)["item-r"]; got != 2 {
		t.Fatalf("redeliver did not announce once more: %d", got)
	}
	if !strings.Contains(helpText(), "quartermaster outbox held") {
		t.Fatal("outbox missing from help")
	}
}

func TestSlackPostOutcome(t *testing.T) {
	post := "https://slack.com/api/chat.postMessage"
	for _, tc := range []struct {
		name    string
		err     error
		unknown bool
	}{
		{"nil", nil, false},
		{"http status", errors.New("HTTP 500: oops"), false},
		{"dns", &url.Error{Op: "Post", URL: post, Err: &net.DNSError{Err: "no such host", Name: "slack.com"}}, false},
		{"dial refused", &url.Error{Op: "Post", URL: post, Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}, false},
		{"read reset", &url.Error{Op: "Post", URL: post, Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}, true},
		{"timeout", &url.Error{Op: "Post", URL: post, Err: fmt.Errorf("context deadline exceeded")}, true},
		{"bare deadline", fmt.Errorf("post: %w", context.DeadlineExceeded), true},
		{"bare read reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"bare dial refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, false},
	} {
		got := slackPostOutcome(tc.err)
		if errors.Is(got, errOutboxDeliveryUnknown) != tc.unknown || !errors.Is(got, tc.err) {
			t.Errorf("%s: slackPostOutcome = %v, unknown=%v want %v", tc.name, got, errors.Is(got, errOutboxDeliveryUnknown), tc.unknown)
		}
	}
	bot := func(k string) string {
		return map[string]string{envSlackToken: "xoxb-test", envSlackChannel: "C1"}[k]
	}
	err := sendSlack("hi", bot, func(string, http.Header, []byte) ([]byte, error) { return []byte("<html>"), nil })
	if !errors.Is(err, errOutboxDeliveryUnknown) {
		t.Fatalf("unreadable 2xx = %v, want unknown outcome", err)
	}
}

// outboxFixtureReceiver is a qualified destination for the tests: it keeps
// the effect IDs it applied in a file (its durable receiver-side evidence),
// applies each effect at most once, and counts applications in the inert
// counter. vouch=false makes it unable to vouch for anything.
type outboxFixtureReceiver struct {
	dir   string
	vouch bool
	fail  error
	// during runs inside OutboxReceipts, to change the ledger meanwhile.
	during func()
}

func (r *outboxFixtureReceiver) seen() map[string]bool {
	seen := map[string]bool{}
	if b, err := os.ReadFile(filepath.Join(r.dir, "receiver-seen.json")); err == nil {
		_ = json.Unmarshal(b, &seen)
	}
	return seen
}

func (r *outboxFixtureReceiver) deliver(effects []OutboxIntent) error {
	seen := r.seen()
	for _, in := range effects {
		if seen[in.EffectID()] {
			continue
		}
		seen[in.EffectID()] = true
		if err := bumpOutboxCounter(filepath.Join(r.dir, "counter.json"), in.ItemID); err != nil {
			return err
		}
	}
	b, _ := json.Marshal(seen)
	return os.WriteFile(filepath.Join(r.dir, "receiver-seen.json"), b, 0o600)
}

func (r *outboxFixtureReceiver) OutboxReceipts(ids []string) (map[string]bool, error) {
	if r.during != nil {
		r.during()
	}
	if r.fail != nil {
		return nil, r.fail
	}
	out := map[string]bool{}
	if !r.vouch {
		return out, nil
	}
	seen := r.seen()
	for _, id := range ids {
		out[id] = seen[id]
	}
	return out, nil
}

func outboxReceiverPass(r *outboxFixtureReceiver, cand OutboxCandidate, now time.Time) error {
	if _, _, err := reconcileOutboxReceipts(OutboxSurfaceDesk, r, now); err != nil {
		return err
	}
	l, err := loadOutboxLedger()
	if err != nil {
		return err
	}
	_, err = outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{cand}, Now: now, Basis: &l}.runEffects(r.deliver)
	return err
}

// A qualified destination settles held deliveries from its own evidence: an
// effect it received is recorded as delivered, one it vouches it lacks (and
// would drop if the original arrived late) is sent once more, and anything it
// cannot vouch for stays held for the operator.
func TestOutboxReceiverEvidenceSettlesHeldDeliveries(t *testing.T) {
	cand := outboxCrashCandidate("item-q")
	for _, tc := range []struct {
		name, stage string
		vouch       bool
		fail        error
		wantCount   int
		wantHeld    bool
	}{
		{"received before the crash", "delivered", true, nil, 1, false},
		{"never sent", "intent-committed", true, nil, 1, false},
		{"receiver cannot vouch", "delivered", false, nil, 1, true},
		{"receiver unavailable", "delivered", true, errors.New("receiver unavailable"), 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			r := &outboxFixtureReceiver{dir: t.TempDir(), vouch: true}
			outboxPanicCrash(t, tc.stage, func() error { return outboxReceiverPass(r, cand, t0) })
			r.vouch, r.fail = tc.vouch, tc.fail
			for i := 1; i <= 3; i++ {
				err := outboxReceiverPass(r, cand, t0.Add(time.Duration(i)*time.Minute))
				if (err != nil) != (tc.fail != nil) {
					t.Fatalf("pass %d: %v", i, err)
				}
			}
			if got := readOutboxCounter(t, filepath.Join(r.dir, "counter.json"))["item-q"]; got != tc.wantCount {
				t.Fatalf("effect applied %d times, want %d", got, tc.wantCount)
			}
			held, _ := listOutboxHeld("")
			if (len(held) == 1) != tc.wantHeld {
				t.Fatalf("held = %+v, want held=%v", held, tc.wantHeld)
			}
			if !tc.wantHeld {
				l, _ := loadOutboxLedger()
				if e, ok := l.Channels[OutboxSurfaceDesk].Entries["item-q"]; !ok || e.ContentHash != cand.ContentHash {
					t.Fatalf("not recorded as delivered: %+v", l.Channels)
				}
			}
		})
	}

	t.Run("intent superseded while the receiver answers", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		r := &outboxFixtureReceiver{dir: t.TempDir(), vouch: true}
		outboxPanicCrash(t, "delivered", func() error { return outboxReceiverPass(r, cand, t0) })
		newer := OutboxIntent{Surface: OutboxSurfaceDesk, ItemID: "item-q", Status: "needs_you:v2", ContentHash: "h2", RecordedAt: t0.Add(time.Minute)}
		r.during = func() {
			_ = withOutboxLedgerLock(func() error {
				l, _ := loadOutboxLedger()
				putOutboxIntent(&l, newer, t0.Add(time.Minute))
				return saveOutboxLedgerLocked(l)
			})
		}
		// The receiver vouches for the first delivery only; a newer one
		// recorded meanwhile is a separate record and stays held.
		if got, rel, err := reconcileOutboxReceipts(OutboxSurfaceDesk, r, t0.Add(2*time.Minute)); err != nil || got != 1 || rel != 0 {
			t.Fatalf("reconcile: received=%d released=%d err=%v, want 1 received", got, rel, err)
		}
		held, _ := listOutboxHeld("")
		if len(held) != 1 || held[0].ContentHash != "h2" {
			t.Fatalf("held = %+v, want the newer intent untouched", held)
		}
	})
}

// outboxAtStage runs fn once when a pass reaches stage (outside any lock),
// as a concurrent pass would.
func outboxAtStage(t *testing.T, stage string, fn func()) {
	t.Helper()
	outboxDeliveryFaultHook = func(s string) {
		if s == stage {
			outboxDeliveryFaultHook = nil
			fn()
		}
	}
	t.Cleanup(func() { outboxDeliveryFaultHook = nil })
}

// outboxBasisPass renders cands against the ledger as it is now and runs the
// pass; announced, when set, counts each effect the pass announces in full
// (not each sink call: a reminder pass calls the sink too).
func outboxBasisPass(t *testing.T, cands []OutboxCandidate, now time.Time, replace bool, announced map[string]int) error {
	t.Helper()
	l, err := loadOutboxLedger()
	if err != nil {
		t.Fatal(err)
	}
	_, err = outboxPass{Surface: OutboxSurfaceDesk, Candidates: cands, Now: now, Basis: &l, ReplaceActive: replace}.runEffects(func(effects []OutboxIntent) error {
		for _, in := range effects {
			if announced != nil {
				announced[in.ItemID+"@"+in.ContentHash]++
			}
		}
		return nil
	})
	return err
}

// Concurrent passes: the slower one never overwrites or prunes what a newer
// one recorded, and never announces stale content over a newer pass's.
func TestOutboxConcurrentPassesNeverRepeatAnnouncement(t *testing.T) {
	v1 := outboxCrashCandidate("item-x")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")
	b := outboxCrashCandidate("item-new")

	t.Run("receipt of a superseded intent does not overwrite the newer record", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		outboxAtStage(t, "delivered", func() {
			if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Minute), true, sent); err != nil {
				t.Fatalf("newer pass: %v", err)
			}
		})
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, sent); err != nil {
			t.Fatal(err)
		}
		l, _ := loadOutboxLedger()
		if e := l.Channels[OutboxSurfaceDesk].Entries["item-x"]; e.ContentHash != v2.ContentHash {
			t.Fatalf("stale pass overwrote the newer record: %+v", e)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if n := sent["item-x@"+v2.ContentHash]; n != 1 {
			t.Fatalf("v2 announced %d times, want 1 (%v)", n, sent)
		}
	})

	t.Run("a full render does not prune a newer pass's new item", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		outboxAtStage(t, "delivered", func() {
			if err := outboxBasisPass(t, []OutboxCandidate{v1, b}, t0.Add(time.Minute), true, sent); err != nil {
				t.Fatalf("newer pass: %v", err)
			}
		})
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, sent); err != nil {
			t.Fatal(err)
		}
		l, _ := loadOutboxLedger()
		if _, ok := l.Channels[OutboxSurfaceDesk].Entries["item-new"]; !ok {
			t.Fatalf("older full render pruned the newer pass's item: %+v", l.Channels)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v1, b}, t0.Add(time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if n := sent["item-new@"+b.ContentHash]; n != 1 {
			t.Fatalf("item-new announced %d times, want 1 (%v)", n, sent)
		}
	})

	t.Run("stale content is refused when a newer pass holds other content", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		basis, _ := loadOutboxLedger()
		outboxPanicCrash(t, "delivered", func() error {
			return outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Minute), true, nil)
		})
		called := false
		_, err := outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{v1}, Now: t0, Basis: &basis, ReplaceActive: true}.run(func() error {
			called = true
			return nil
		})
		if !errors.Is(err, errOutboxSuperseded) || errors.Is(err, errOutboxStale) || called {
			t.Fatalf("stale content over a newer hold: err=%v delivered=%v", err, called)
		}
		held, _ := listOutboxHeld("")
		if len(held) != 1 || held[0].ContentHash != v2.ContentHash {
			t.Fatalf("newer held intent was disturbed: %+v", held)
		}
	})

	t.Run("a release after the render is re-rendered, not skipped", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		outboxPanicCrash(t, "delivered", func() error {
			return outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, nil)
		})
		basis, _ := loadOutboxLedger() // renders item-x held
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-x", outboxReconcileRedeliver, "", t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		_, err := outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{v1}, Now: t0.Add(2 * time.Minute), Basis: &basis}.run(func() error { return nil })
		if !errors.Is(err, errOutboxStale) {
			t.Fatalf("held-then-released render: err=%v, want errOutboxStale", err)
		}
	})
}

// V1 receipted, V2's delivery unconfirmed, then back to V1: the sink may show
// V2 last, so V1 is announced again as a change, not a reminder.
func TestOutboxRevertPastHeldIsAChange(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	v1 := outboxCrashCandidate("item-r")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")
	if err := deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{v1}, "", false, t0, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	outboxPanicCrash(t, "delivered", func() error {
		return outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Hour), false, nil)
	})
	l, _ := loadOutboxLedger()
	if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v1, t0.Add(2*time.Hour)); ev.Delta != OutboxDeltaChanged {
		t.Fatalf("revert past a held delivery classified %q, want changed", ev.Delta)
	}
	if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(2*time.Hour), false, nil); err != nil {
		t.Fatal(err)
	}
	if held, _ := listOutboxHeld(""); len(held) != 0 {
		t.Fatalf("the revert's receipt left the superseded intent: %+v", held)
	}
	l, _ = loadOutboxLedger()
	if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v2, t0.Add(3*time.Hour)); ev.Delta != OutboxDeltaChanged {
		t.Fatalf("a later move to v2 classified %q, want changed (no zombie hold)", ev.Delta)
	}
}

// A pass that sends nothing records nothing as newly reported, so an item
// released for redelivery meanwhile is still announced later.
func TestOutboxNoSendCommitRecordsNothingNew(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cand := outboxCrashCandidate("item-n")
	ch := outboxDigestChannel(OutboxDestSlack)
	if err := commitOutboxChannel(ch, OutboxSurfaceDigest, []OutboxCandidate{cand}, "", t0); err != nil {
		t.Fatal(err)
	}
	l, _ := loadOutboxLedger()
	if _, ok := l.Channels[ch].Entries["item-n"]; ok {
		t.Fatalf("no-send commit recorded a new item as reported: %+v", l.Channels[ch])
	}
}

func TestReconcileOutboxReceiptsGraceAndClock(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	r := &outboxFixtureReceiver{dir: t.TempDir(), vouch: true}
	now := time.Now()
	outboxPanicCrash(t, "delivered", func() error { return outboxReceiverPass(r, outboxCrashCandidate("item-g"), now) })
	// Settling with a zero clock uses the wall clock, so the fresh intent is
	// inside the grace and stays held.
	if got, rel, err := reconcileOutboxReceipts(OutboxSurfaceDesk, r, time.Time{}); err != nil || got+rel != 0 {
		t.Fatalf("settled an intent inside the grace: received=%d released=%d err=%v", got, rel, err)
	}
	if got, _, err := reconcileOutboxReceipts(OutboxSurfaceDesk, r, now.Add(time.Minute)); err != nil || got != 1 {
		t.Fatalf("after the grace: received=%d err=%v", got, err)
	}
	l, _ := loadOutboxLedger()
	if e := l.Channels[OutboxSurfaceDesk].Entries["item-g"]; e.LastReportedAt.IsZero() || e.LastReportedAt.Nanosecond()%1000 != 0 {
		t.Fatalf("receipt time %v, want a microsecond-precision wall time", e.LastReportedAt)
	}
}

// A desk delta's cursor moves past a held decision (no pinned cursor, so
// paging always progresses); once it is released for redelivery, the full
// desk view announces it again.
func TestDeskDeltaHeldThenRedeliveredViaDeskView(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := outboxCrashDeskCfg()
	full := 0
	deliver := func(doc deskReadDoc) error {
		for _, e := range doc.Events {
			if e.Decision != nil && !outboxDeltaCollapsed(e.Decision.OutboxDelta) {
				full++
			}
		}
		return nil
	}
	gate := outboxCrashGate()
	deskReadStore(t, gate.DeskEvent)
	outboxPanicCrash(t, "delivered", func() error {
		_, err := deliverDeskDelta(cfg, 0, deskReadDefaultLimit, nil, t0, deliver)
		return err
	})
	doc, err := deliverDeskDelta(cfg, 0, deskReadDefaultLimit, nil, t0.Add(time.Hour), deliver)
	if err != nil || doc.HasMore || doc.NextSince == doc.Since {
		t.Fatalf("delta over a held decision: has_more=%v since=%s next=%s err=%v", doc.HasMore, doc.Since, doc.NextSince, err)
	}
	if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "needs_me:task-gate", outboxReconcileRedeliver, "", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	events, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	if err := deskContextCmdWith(cfg, deskContextInput{events: events, now: t0.Add(3 * time.Hour)}, false, &out); err != nil {
		t.Fatal(err)
	}
	if full != 1 || !strings.Contains(out.String(), outboxCrashGateQuestion) {
		t.Fatalf("delta announcements = %d; desk view after --redeliver:\n%s", full, out.String())
	}
}

func TestDeskEventsUnreadableLedgerWithholds(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	deskReadStore(t, DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-gate", Key: "needs_me|task-gate|h1", Question: "Apply?", At: t0})
	if err := os.WriteFile(outboxLedgerPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := readDeskDeltaWith(outboxCrashDeskCfg(), 0, deskReadDefaultLimit, nil, t0)
	if err != nil || len(doc.Events) != 1 || doc.Events[0].Decision == nil || doc.Events[0].Decision.OutboxDelta != OutboxDeltaWithheld {
		t.Fatalf("desk events with an unreadable ledger = %+v, %v", doc.Events, err)
	}
}

// digest.md lists an item held on any destination as held, for whichever
// content each destination holds.
func TestDigestRenderViewHoldsEveryDestination(t *testing.T) {
	l := newOutboxLedger()
	old := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "x", Status: "s", ContentHash: "v1", RecordedAt: t0.Add(time.Hour)}
	newer := OutboxIntent{Surface: outboxDigestChannel(OutboxDestDesktop), ItemID: "x", Status: "s", ContentHash: "v2", RecordedAt: t0.Add(2 * time.Hour)}
	putOutboxIntent(&l, newer, t0)
	putOutboxIntent(&l, old, t0)
	view := digestRenderView(l)
	for _, h := range []string{"v1", "v2"} {
		if ev := evaluateOutboxCandidate(view, OutboxSurfaceDigest, OutboxCandidate{ItemID: "x", Status: "s", ContentHash: h}, t0.Add(3*time.Hour)); ev.Delta != OutboxDeltaHeld {
			t.Fatalf("render view classifies %s as %q, want held", h, ev.Delta)
		}
	}
}

func TestDigestStatusLine(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	var buf bytes.Buffer
	if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), digestDelivery{}, "none", false, false, t0, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "no notification target") {
		t.Fatalf("status with something to say and no target:\n%s", buf.String())
	}
	buf.Reset()
	fail := digestDelivery{slack: func(string) error { return errors.New("HTTP 500: down") }}
	if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), fail, "slack", false, false, t0.Add(time.Hour), &buf); err == nil {
		t.Fatal("want delivery error")
	}
	if !strings.Contains(buf.String(), "notification failed") {
		t.Fatalf("status after a failed notification:\n%s", buf.String())
	}
}

func TestOutboxCmdFullTextAndDoubleDash(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	long := "closed: task-z " + strings.Repeat("a very long title ", 10)
	ev := digestChangeOutboxCandidate(long)
	weird := OutboxIntent{Surface: OutboxSurfaceDesk, ItemID: "-weird", Status: "s", ContentHash: "h", RecordedAt: t0}
	l := newOutboxLedger()
	putOutboxIntent(&l, OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: ev.ItemID, Status: ev.Status, ContentHash: ev.ContentHash, RecordedAt: t0}, t0)
	putOutboxIntent(&l, weird, t0)
	if err := withOutboxLedgerLock(func() error { return saveOutboxLedgerLocked(l) }); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e := commandEnv{Cfg: Config{Operator: "tj"}, Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
	if err := outboxCmd(e, []string{"held"}); err != nil || !strings.Contains(out.String(), strings.TrimSpace(long)) {
		t.Fatalf("held listing truncated the change line (%v):\n%s", err, out.String())
	}
	if err := outboxCmd(e, []string{"reconcile", "--delivered", "desk", "--", "-weird"}); err != nil {
		t.Fatalf("reconcile of an id starting with -: %v", err)
	}
	if held, _ := listOutboxHeld(OutboxSurfaceDesk); len(held) != 0 {
		t.Fatalf("desk held = %+v", held)
	}
}

// A definite failure of a pass that replaced a held intent puts the held one
// back: its outcome is still unknown, so the item must not be announced as
// though nothing had gone out.
func TestOutboxReleaseRestoresSupersededHeld(t *testing.T) {
	v1 := outboxCrashCandidate("item-f")
	v2, v3 := v1, v1
	v2.ContentHash, v3.ContentHash = outboxContentHash("v2"), outboxContentHash("v3")
	fail := func() error { return errors.New("connection refused") }

	t.Run("flap after an unconfirmed delivery is not announced twice", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{v2}, t0, true, sent) })
		l, _ := loadOutboxLedger()
		if _, err := (outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{v3}, Now: t0.Add(time.Hour), Basis: &l, ReplaceActive: true}).run(fail); err == nil {
			t.Fatal("want delivery error")
		}
		held, _ := listOutboxHeld("")
		if len(held) != 1 || held[0].ContentHash != v2.ContentHash {
			t.Fatalf("held after the failed v3 = %+v, want v2 restored", held)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(2*time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if n := sent["item-f@"+v2.ContentHash]; n != 1 {
			t.Fatalf("v2 announced %d times, want 1", n)
		}
	})

	t.Run("revert past held survives a failed attempt", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, sent); err != nil {
			t.Fatal(err)
		}
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Hour), true, sent) })
		l, _ := loadOutboxLedger()
		if _, err := (outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{v1}, Now: t0.Add(2 * time.Hour), Basis: &l, ReplaceActive: true}).run(fail); err == nil {
			t.Fatal("want delivery error")
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(3*time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if n := sent["item-f@"+v1.ContentHash]; n != 2 {
			t.Fatalf("v1 announced %d times, want 2 (first, then the revert past held v2)", n)
		}
	})

	t.Run("redeliver of a revert announces it again", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, sent); err != nil {
			t.Fatal(err)
		}
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Hour), true, sent) })
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(2*time.Hour), true, sent) })
		// Two held deliveries of item-f (v2, then the change back to v1): the
		// operator names the one to settle.
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-f", outboxReconcileRedeliver, "", t0.Add(3*time.Hour)); err == nil || !strings.Contains(err.Error(), "holds 2 deliveries") {
			t.Fatalf("ambiguous reconcile = %v", err)
		}
		v1Back := outboxEffectID(OutboxSurfaceDesk, "item-f", v1.Status, v1.ContentHash, t0.Add(2*time.Hour))
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-f", outboxReconcileRedeliver, v1Back[:12], t0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(4*time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if n := sent["item-f@"+v1.ContentHash]; n != 3 {
			t.Fatalf("v1 announced %d times, want 3 (first, the revert, the operator's redeliver)", n)
		}
	})
}

// Another content observed after this pass's inputs by a genuinely newer pass
// (when the wall clock is already at or past that observation) makes the pass
// refuse rather than risk announcing stale content: nothing is sent or
// recorded, and once a pass reads fresh inputs after that observation it
// announces the change once.
func TestOutboxLaterObservationRefusesUntilClockPasses(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	clock := t0.Add(3 * time.Hour)
	setOutboxWallClock(t, &clock)
	v1 := outboxCrashCandidate("item-c")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")
	sent := map[string]int{}
	if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, sent); err != nil {
		t.Fatal(err)
	}
	if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(2*time.Hour), true, sent); err != nil { // repeat, observed later
		t.Fatal(err)
	}
	if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Hour), true, sent); !errors.Is(err, errOutboxSuperseded) {
		t.Fatalf("pass behind a later observation: err=%v, want errOutboxSuperseded", err)
	}
	if held, _ := listOutboxHeld(""); len(held) != 0 || sent["item-c@"+v2.ContentHash] != 0 {
		t.Fatalf("refused pass left held=%+v sent=%v", held, sent)
	}
	for _, at := range []time.Duration{3 * time.Hour, 4 * time.Hour} {
		clock = t0.Add(at)
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(at), true, sent); err != nil {
			t.Fatal(err)
		}
	}
	if n := sent["item-c@"+v2.ContentHash]; n != 1 {
		t.Fatalf("v2 announced %d times, want 1", n)
	}
}

// A newer pass's record that landed before this pass even read its basis
// still refuses this pass's stale content.
func TestOutboxSupersededBeforeBasisRead(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	v1 := outboxCrashCandidate("item-s")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")
	if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Minute), true, nil); err != nil {
		t.Fatal(err)
	}
	called := false
	l, _ := loadOutboxLedger()
	_, err := outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{v1}, Now: t0, Basis: &l, ReplaceActive: true}.run(func() error {
		called = true
		return nil
	})
	if !errors.Is(err, errOutboxSuperseded) || called {
		t.Fatalf("stale inputs over a newer record: err=%v delivered=%v", err, called)
	}
}

func TestCommitDigestRenderSkipsShownCollapsedAndHeld(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	shown := outboxCrashCandidate("item-shown")
	collapsed := outboxCrashCandidate("item-collapsed")
	heldOnSlack := outboxCrashCandidate("item-held")
	heldOlder := outboxCrashCandidate("item-multi-held")
	heldNewer := heldOlder
	heldNewer.ContentHash = outboxContentHash("newer-held")
	l := newOutboxLedger()
	slackCh := outboxDigestChannel(OutboxDestSlack)
	putOutboxIntent(&l, OutboxIntent{Surface: slackCh, ItemID: heldOnSlack.ItemID, Status: heldOnSlack.Status, ContentHash: heldOnSlack.ContentHash, RecordedAt: t0}, t0)
	putOutboxIntent(&l, OutboxIntent{Surface: slackCh, ItemID: heldOlder.ItemID, Status: heldOlder.Status, ContentHash: heldOlder.ContentHash, RecordedAt: t0}, t0)
	putOutboxIntent(&l, OutboxIntent{Surface: slackCh, ItemID: heldNewer.ItemID, Status: heldNewer.Status, ContentHash: heldNewer.ContentHash, RecordedAt: t0.Add(time.Hour)}, t0.Add(time.Hour))
	if err := withOutboxLedgerLock(func() error { return saveOutboxLedgerLocked(l) }); err != nil {
		t.Fatal(err)
	}
	announced := map[string]bool{shown.ItemID: true, heldOnSlack.ItemID: true, heldOlder.ItemID: true}
	if err := commitDigestRender([]OutboxCandidate{shown, collapsed, heldOnSlack, heldOlder}, announced, "", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	l, _ = loadOutboxLedger()
	got := l.Channels[OutboxSurfaceDigest].Entries
	if _, ok := got[shown.ItemID]; !ok || len(got) != 1 {
		t.Fatalf("render channel entries = %+v, want only the item shown in full and held nowhere", got)
	}
}

func TestOutboxReconcileGraceAndEffectMatch(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cand := outboxCrashCandidate("item-e")
	outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{cand}, t0, true, nil) })
	effect := outboxEffectID(OutboxSurfaceDesk, cand.ItemID, cand.Status, cand.ContentHash, t0)
	if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-e", outboxReconcileDelivered, "", t0.Add(10*time.Second)); err == nil || !strings.Contains(err.Error(), "may still be delivering") {
		t.Fatalf("reconcile inside the grace = %v", err)
	}
	if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-e", outboxReconcileDelivered, "ffffffff", t0.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "list it again") {
		t.Fatalf("reconcile of a different effect = %v", err)
	}
	if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-e", outboxReconcileDelivered, effect[:12], t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e := commandEnv{Cfg: Config{Operator: "tj"}, Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
	if err := outboxCmd(e, []string{"reconcile", "desk", "item-e", "--effect", effect[:12], "--delivered"}); err == nil || !strings.Contains(err.Error(), "no held delivery") {
		t.Fatalf("CLI --effect parse/settled = %v", err)
	}
}

// Two unconfirmed deliveries of one item in a row: the first is never lost,
// so settling the second, or a concurrent pass, cannot announce the first's
// content twice or drop a change back to the receipted content.
func TestOutboxSeveralHeldDeliveriesPerItem(t *testing.T) {
	a := outboxCrashCandidate("item-m")
	b, c := a, a
	b.ContentHash, c.ContentHash = outboxContentHash("b"), outboxContentHash("c")
	effectAt := func(cand OutboxCandidate, at time.Time) string {
		return outboxEffectID(OutboxSurfaceDesk, cand.ItemID, cand.Status, cand.ContentHash, at)[:12]
	}

	t.Run("flap back after a second unconfirmed attempt is not announced again", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{a}, t0, true, sent) })
		outboxPanicCrash(t, "intent-committed", func() error { return outboxBasisPass(t, []OutboxCandidate{b}, t0.Add(time.Hour), true, sent) })
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-m", outboxReconcileRedeliver, effectAt(b, t0.Add(time.Hour)), t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{a}, t0.Add(3*time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if n := sent["item-m@"+a.ContentHash]; n != 1 {
			t.Fatalf("a announced %d times, want 1 (still held)", n)
		}
	})

	t.Run("change back after a second unconfirmed attempt is announced", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		if err := outboxBasisPass(t, []OutboxCandidate{a}, t0, true, sent); err != nil {
			t.Fatal(err)
		}
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{b}, t0.Add(time.Hour), true, sent) })
		outboxPanicCrash(t, "intent-committed", func() error { return outboxBasisPass(t, []OutboxCandidate{c}, t0.Add(2*time.Hour), true, sent) })
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-m", outboxReconcileRedeliver, effectAt(c, t0.Add(2*time.Hour)), t0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{a}, t0.Add(4*time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if n := sent["item-m@"+a.ContentHash]; n != 2 {
			t.Fatalf("a announced %d times, want 2 (first, then the change back past held b)", n)
		}
	})

	t.Run("a concurrent pass sees the earlier held delivery", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{a}, t0, true, sent) })
		outboxAtStage(t, "intent-committed", func() {
			if err := outboxBasisPass(t, []OutboxCandidate{a}, t0.Add(2*time.Hour), true, sent); err != nil {
				t.Fatalf("concurrent pass: %v", err)
			}
		})
		l, _ := loadOutboxLedger()
		_, err := outboxPass{Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{b}, Now: t0.Add(time.Hour), Basis: &l, ReplaceActive: true}.run(func() error {
			return errors.New("connection refused")
		})
		if err == nil {
			t.Fatal("want delivery error")
		}
		if n := sent["item-m@"+a.ContentHash]; n != 1 {
			t.Fatalf("a announced %d times, want 1", n)
		}
		if held, _ := listOutboxHeld(""); len(held) != 1 || held[0].ContentHash != a.ContentHash {
			t.Fatalf("held = %+v, want a only", held)
		}
	})

	t.Run("a confirmed later delivery clears the earlier unconfirmed ones", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{a}, t0, true, nil) })
		if err := outboxBasisPass(t, []OutboxCandidate{b}, t0.Add(time.Hour), true, nil); err != nil {
			t.Fatal(err)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("held after b was confirmed = %+v", held)
		}
	})
}

// A qualified receiver tells a change back from the earlier delivery of the
// same content: each occurrence is its own effect, so an unsent change back
// is not mistaken for the first, already-received one.
func TestOutboxReceiverTellsOccurrencesApart(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	a := outboxCrashCandidate("item-o")
	b := a
	b.ContentHash = outboxContentHash("b")
	r := &outboxFixtureReceiver{dir: t.TempDir(), vouch: true}
	if err := outboxReceiverPass(r, a, t0); err != nil {
		t.Fatal(err)
	}
	outboxPanicCrash(t, "delivered", func() error { return outboxReceiverPass(r, b, t0.Add(time.Hour)) })
	outboxPanicCrash(t, "intent-committed", func() error { return outboxReceiverPass(r, a, t0.Add(2*time.Hour)) })
	for i := 3; i <= 5; i++ {
		if err := outboxReceiverPass(r, a, t0.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if got := readOutboxCounter(t, filepath.Join(r.dir, "counter.json"))["item-o"]; got != 3 {
		t.Fatalf("effects applied = %d, want 3 (a, b, then the change back to a once)", got)
	}
	if held, _ := listOutboxHeld(""); len(held) != 0 {
		t.Fatalf("held = %+v, want none", held)
	}
}

func setOutboxWallClock(t *testing.T, clock *time.Time) {
	t.Helper()
	prev := outboxWallNow
	outboxWallNow = func() time.Time { return *clock }
	t.Cleanup(func() { outboxWallNow = prev })
}

// A host clock that ran ahead and then stepped back (e.g. NTP correction)
// leaves records dated in the future relative to the current wall clock at
// classify/commit: those are clock skew, not newer passes, so desk and digest
// passes must not wedge and receipts must not carry a future LastReportedAt
// forward.
func TestOutboxBackwardClockStepDoesNotWedge(t *testing.T) {
	v1 := outboxCrashCandidate("item-a")
	v2, v3 := v1, v1
	v2.ContentHash = outboxContentHash("v2")
	v3.ContentHash = outboxContentHash("v3")
	unrelated := outboxCrashCandidate("item-b")

	t.Run("first reported or repeated under fast clock then stepped back", func(t *testing.T) {
		for _, mode := range []string{"first-reported", "repeat", "basis-less"} {
			for _, stepAt := range []time.Duration{5 * time.Minute, time.Hour, 119 * time.Minute} {
				t.Run(fmt.Sprintf("%s/%s", mode, stepAt), func(t *testing.T) {
					t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
					clock := t0.Add(-24 * time.Hour)
					setOutboxWallClock(t, &clock)
					sent := map[string]int{}
					if mode != "first-reported" {
						if err := outboxBasisPass(t, []OutboxCandidate{v1}, clock, true, sent); err != nil {
							t.Fatal(err)
						}
					}
					// Fast clock runs ahead to t0+2h and records v1 (first report or repeat).
					clock = t0.Add(2 * time.Hour)
					if err := outboxBasisPass(t, []OutboxCandidate{v1}, clock, true, sent); err != nil {
						t.Fatal(err)
					}
					// Clock steps back to t0+stepAt: changed v2 plus unrelated item-b must deliver.
					clock = t0.Add(stepAt)
					if mode == "basis-less" {
						delivered := 0
						if err := deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{v2, unrelated}, "", true, clock, func() error {
							delivered++
							return nil
						}); err != nil {
							t.Fatalf("basis-less pass after clock step-back: %v", err)
						}
						if delivered != 1 {
							t.Fatalf("delivered = %d, want 1", delivered)
						}
					} else {
						if err := outboxBasisPass(t, []OutboxCandidate{v2, unrelated}, clock, true, sent); err != nil {
							t.Fatalf("pass after clock step-back: %v", err)
						}
						if sent["item-a@"+v2.ContentHash] != 1 || sent["item-b@"+unrelated.ContentHash] != 1 {
							t.Fatalf("sent = %v, want v2 and item-b delivered once", sent)
						}
					}
					l, _ := loadOutboxLedger()
					e := l.Channels[OutboxSurfaceDesk].Entries["item-a"]
					if e.ContentHash != v2.ContentHash || !e.LastReportedAt.Equal(outboxIntentTime(clock)) {
						t.Fatalf("receipt after clock step-back = %+v, want v2 at %v", e, clock)
					}
				})
			}
		}
	})

	t.Run("own receipt does not carry future LastReportedAt forward", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock := t0
		setOutboxWallClock(t, &clock)
		sent := map[string]int{}
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, clock, true, sent); err != nil {
			t.Fatal(err)
		}
		clock = t0.Add(2 * time.Hour) // fast clock repeat
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, clock, true, sent); err != nil {
			t.Fatal(err)
		}
		clock = t0.Add(time.Hour) // stepped back: deliver v2
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, clock, true, sent); err != nil {
			t.Fatalf("v2 after clock step-back: %v", err)
		}
		l, _ := loadOutboxLedger()
		e := l.Channels[OutboxSurfaceDesk].Entries["item-a"]
		if !e.FirstReportedAt.Equal(t0.Add(time.Hour)) || !e.LastReportedAt.Equal(t0.Add(time.Hour)) {
			t.Fatalf("v2 receipt carried future time: first=%v last=%v, want %v", e.FirstReportedAt, e.LastReportedAt, t0.Add(time.Hour))
		}
		// Even after wall clock passes t0+2h, a pass with inputs at t0+90m
		// carrying v3 must succeed because v2 did not keep t0+2h.
		clock = t0.Add(3 * time.Hour)
		if err := outboxBasisPass(t, []OutboxCandidate{v3}, t0.Add(90*time.Minute), true, sent); err != nil {
			t.Fatalf("v3 at t0+90m after v2 receipt: %v", err)
		}
		if sent["item-a@"+v2.ContentHash] != 1 || sent["item-a@"+v3.ContentHash] != 1 {
			t.Fatalf("sent = %v", sent)
		}
	})

	t.Run("desk view and digest do not wedge after fast-clock repeat", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock := t0.Add(-24 * time.Hour)
		setOutboxWallClock(t, &clock)
		gateV1 := outboxCrashGate()
		var out bytes.Buffer
		if err := deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{gateV1}, now: clock}, false, &out); err != nil {
			t.Fatal(err)
		}
		clock = t0.Add(2 * time.Hour) // fast clock repeat
		out.Reset()
		if err := deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{gateV1}, now: clock}, false, &out); err != nil {
			t.Fatal(err)
		}
		clock = t0.Add(time.Hour) // stepped back, decision updated
		gateV2 := outboxCrashGate()
		gateV2.Question = "QUESTION: Apply plan v2?\nOPTIONS:\n1. Apply\n2. Hold"
		gateV2.ExpectHash = "h2"
		out.Reset()
		if err := deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{gateV2}, now: clock}, false, &out); err != nil {
			t.Fatalf("desk view wedged after clock step-back: %v", err)
		}
		if !strings.Contains(out.String(), "QUESTION: Apply plan v2?") {
			t.Fatalf("desk view missing updated decision:\n%s", out.String())
		}

		// Same on digest/slack.
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var msgs []string
		deliv := digestDelivery{slack: func(m string) error { msgs = append(msgs, m); return nil }}
		clock = t0.Add(-24 * time.Hour)
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, clock, &out); err != nil {
			t.Fatal(err)
		}
		clock = t0.Add(2 * time.Hour) // fast clock repeat
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, clock, &out); err != nil {
			t.Fatal(err)
		}
		clock = t0.Add(time.Hour) // stepped back, question changed
		changedEnv := outboxDigestEnv()
		changedEnv.open = func() ([]Bead, error) {
			return []Bead{{ID: "task-ask", Title: "Pick rollout order", Status: StatusNeedsMe, Priority: 1,
				Notes: "QUESTION: ship region B instead?", UpdatedAt: clock}}, nil
		}
		if err := runDigestWith(Config{Repo: "/r"}, changedEnv, deliv, "slack", false, false, clock, &out); err != nil {
			t.Fatalf("digest wedged after clock step-back: %v", err)
		}
		if len(msgs) != 3 || !digestAnnounces(msgs[2], "task-ask") {
			t.Fatalf("digest messages after step-back = %v", msgs)
		}
	})

	t.Run("real wall clock default treats future record as skew", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		base := time.Now().UTC().Truncate(time.Microsecond)
		sent := map[string]int{}
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, base.Add(2*time.Hour), true, sent); err != nil {
			t.Fatal(err)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v2, unrelated}, base, true, sent); err != nil {
			t.Fatalf("real-clock pass after future record: %v", err)
		}
		if sent["item-a@"+v2.ContentHash] != 1 || sent["item-b@"+unrelated.ContentHash] != 1 {
			t.Fatalf("sent = %v", sent)
		}
	})

	t.Run("small cross-host skew within grace still supersedes, beyond grace does not", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock := t0
		setOutboxWallClock(t, &clock)
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(15*time.Second), true, nil); err != nil {
			t.Fatal(err)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0, true, nil); !errors.Is(err, errOutboxSuperseded) {
			t.Fatalf("within 30s cross-host skew: err=%v, want errOutboxSuperseded", err)
		}

		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(31*time.Second), true, nil); err != nil {
			t.Fatal(err)
		}
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0, true, nil); err != nil {
			t.Fatalf("beyond 30s skew: err=%v, want nil", err)
		}
	})

	t.Run("fast-clock held intent stays held for same content, clears on change, and can be reconciled", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock := t0.Add(2 * time.Hour)
		setOutboxWallClock(t, &clock)
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{v1}, clock, true, nil) })
		clock = t0.Add(time.Hour)
		// Same content stays held (no duplicate).
		l, _ := loadOutboxLedger()
		if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v1, clock); ev.Delta != OutboxDeltaHeld {
			t.Fatalf("same content after step-back = %q, want held", ev.Delta)
		}
		// Changed content delivers and clears the skewed earlier held intent.
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, clock, true, nil); err != nil {
			t.Fatalf("change after fast-clock hold: %v", err)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("skewed held intent not cleared by confirmed change: %+v", held)
		}

		// Operator reconcile is not blocked by the 30s grace on a fast-clock intent.
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock = t0.Add(2 * time.Hour)
		outboxPanicCrash(t, "delivered", func() error { return outboxBasisPass(t, []OutboxCandidate{v1}, clock, true, nil) })
		clock = t0.Add(time.Hour)
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, "item-a", outboxReconcileDelivered, "", clock); err != nil {
			t.Fatalf("reconcile fast-clock intent: %v", err)
		}
	})
}

// A pass announcing different content for an item while another delivery for
// that item is still within outboxReceiptGrace refuses with errOutboxBusy (no
// retry, nothing delivered, in-flight intent intact) so concurrent deliveries
// cannot reorder at the sink.
func TestOutboxConcurrentDifferentContentRefusesBusy(t *testing.T) {
	v1 := outboxCrashCandidate("item-busy")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")
	other := outboxCrashCandidate("item-other")

	t.Run("in-flight delivery blocks concurrent different content within grace", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		sent := map[string]int{}
		basisBefore, _ := loadOutboxLedger()
		var busyBasisBefore, busyBasisAfter, busyBasisLess, otherErr error
		outboxAtStage(t, "intent-committed", func() {
			// Concurrent pass with basis loaded before I1.
			_, busyBasisBefore = (outboxPass{
				Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{v2},
				Now: t0.Add(5 * time.Second), Basis: &basisBefore, ReplaceActive: true,
			}).run(func() error { sent["bad-before"]++; return nil })
			// Concurrent pass with basis loaded after I1.
			busyBasisAfter = outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(5*time.Second), true, sent)
			// Basis-less concurrent pass.
			busyBasisLess = deliverAndCommitOutbox(OutboxSurfaceDesk, []OutboxCandidate{v2}, "", true, t0.Add(5*time.Second), func() error {
				sent["bad-basisless"]++
				return nil
			})
			// Unrelated item on the same channel is not blocked.
			otherErr = outboxBasisPass(t, []OutboxCandidate{other}, t0.Add(5*time.Second), false, sent)
		})
		if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, false, sent); err != nil {
			t.Fatalf("first pass: %v", err)
		}
		for name, err := range map[string]error{"before": busyBasisBefore, "after": busyBasisAfter, "basisless": busyBasisLess} {
			if !errors.Is(err, errOutboxBusy) || errors.Is(err, errOutboxStale) {
				t.Errorf("%s: err=%v, want errOutboxBusy (not errOutboxStale)", name, err)
			}
		}
		if otherErr != nil {
			t.Fatalf("unrelated item blocked by item-busy: %v", otherErr)
		}
		if sent["bad-before"] != 0 || sent["bad-basisless"] != 0 || sent["item-busy@"+v2.ContentHash] != 0 {
			t.Fatalf("blocked pass delivered anyway: %v", sent)
		}
		if sent["item-busy@"+v1.ContentHash] != 1 || sent["item-other@"+other.ContentHash] != 1 {
			t.Fatalf("sent = %v, want v1 and item-other once each", sent)
		}
	})

	t.Run("desk view does not retry errOutboxBusy and succeeds past grace", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		gateV1 := outboxCrashGate()
		outboxPanicCrash(t, "delivered", func() error {
			return deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{gateV1}, now: t0}, false, io.Discard)
		})
		gateV2 := outboxCrashGate()
		gateV2.Question = "QUESTION: Apply plan v2?\nOPTIONS:\n1. Apply\n2. Hold"
		gateV2.ExpectHash = "h2"
		var out bytes.Buffer
		err := deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{gateV2}, now: t0.Add(29 * time.Second)}, false, &out)
		if !errors.Is(err, errOutboxBusy) || out.Len() != 0 {
			t.Fatalf("inside 30s grace: err=%v out=%q, want errOutboxBusy with nothing written", err, out.String())
		}
		if err := deskContextCmdWith(outboxCrashDeskCfg(), deskContextInput{events: []DeskEventItem{gateV2}, now: t0.Add(outboxReceiptGrace)}, false, &out); err != nil {
			t.Fatalf("at 30s grace boundary: %v", err)
		}
		if !strings.Contains(out.String(), "QUESTION: Apply plan v2?") {
			t.Fatalf("desk view past grace:\n%s", out.String())
		}
	})
}

// Batch receiver release of multiple held intents for one item must not depend
// on release order: a matching receipted entry is dropped only if the item
// still holds another unconfirmed delivery after all settlements in the batch.
func TestOutboxBatchReceiverReleaseOrderIndependent(t *testing.T) {
	v1 := outboxCrashCandidate("item-batch")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")

	seed := func(t *testing.T) (OutboxLedger, OutboxIntent, OutboxIntent) {
		t.Helper()
		l := newOutboxLedger()
		applyOutboxCommit(&l, OutboxSurfaceDesk, []OutboxCandidate{v1}, func(string) bool { return true }, "", true, t0)
		inV2 := OutboxIntent{Surface: OutboxSurfaceDesk, ItemID: v1.ItemID, Status: v2.Status, ContentHash: v2.ContentHash, RecordedAt: t0.Add(time.Hour)}
		inV1Back := OutboxIntent{Surface: OutboxSurfaceDesk, ItemID: v1.ItemID, Status: v1.Status, ContentHash: v1.ContentHash, RecordedAt: t0.Add(2 * time.Hour)}
		putOutboxIntent(&l, inV2, t0.Add(time.Hour))
		putOutboxIntent(&l, inV1Back, t0.Add(2*time.Hour))
		return l, inV2, inV1Back
	}

	t.Run("all released false keeps prior receipted entry regardless of order", func(t *testing.T) {
		for _, reversed := range []bool{false, true} {
			l, inV2, inV1Back := seed(t)
			held := []OutboxIntent{inV2, inV1Back}
			if reversed {
				held = []OutboxIntent{inV1Back, inV2}
			}
			got := map[string]bool{inV2.EffectID(): false, inV1Back.EffectID(): false}
			rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, held, got, t0.Add(3*time.Hour))
			if rec != 0 || rel != 2 {
				t.Fatalf("reversed=%v: received=%d released=%d, want 0, 2", reversed, rec, rel)
			}
			if e, ok := l.Channels[OutboxSurfaceDesk].Entries[v1.ItemID]; !ok || e.ContentHash != v1.ContentHash {
				t.Fatalf("reversed=%v: prior receipted v1 entry lost: %+v", reversed, l.Channels[OutboxSurfaceDesk].Entries)
			}
			if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v1, t0.Add(4*time.Hour)); ev.Delta != OutboxDeltaRepeat {
				t.Fatalf("reversed=%v: next pass delta = %q, want repeat (no duplicate)", reversed, ev.Delta)
			}
		}
	})

	t.Run("end-to-end receiver pass does not duplicate v1 when neither v2 nor revert arrived", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		r := &outboxFixtureReceiver{dir: t.TempDir(), vouch: true}
		if err := outboxReceiverPass(r, v1, t0); err != nil {
			t.Fatal(err)
		}
		outboxPanicCrash(t, "intent-committed", func() error { return outboxReceiverPass(r, v2, t0.Add(time.Hour)) })
		outboxPanicCrash(t, "intent-committed", func() error { return outboxReceiverPass(r, v1, t0.Add(2*time.Hour)) })
		if err := outboxReceiverPass(r, v1, t0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got := readOutboxCounter(t, filepath.Join(r.dir, "counter.json"))[v1.ItemID]; got != 1 {
			t.Fatalf("effects applied = %d, want 1 (sink still had original v1)", got)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("held = %+v, want none", held)
		}
	})

	t.Run("releasing revert while earlier intent remains held keeps prior entry and still announces revert", func(t *testing.T) {
		l, _, inV1Back := seed(t)
		got := map[string]bool{inV1Back.EffectID(): false} // inV2 unvouched -> stays held
		rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, []OutboxIntent{inV1Back}, got, t0.Add(3*time.Hour))
		if rec != 0 || rel != 1 {
			t.Fatalf("received=%d released=%d, want 0, 1", rec, rel)
		}
		if e, ok := l.Channels[OutboxSurfaceDesk].Entries[v1.ItemID]; !ok || e.ContentHash != v1.ContentHash {
			t.Fatalf("prior receipted v1 entry lost while v2 still held: %+v", l.Channels[OutboxSurfaceDesk].Entries)
		}
		if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v1, t0.Add(4*time.Hour)); ev.Delta != OutboxDeltaChanged {
			t.Fatalf("next pass delta = %q, want changed (reverted past held v2)", ev.Delta)
		}
	})

	t.Run("sequential operator --redeliver or receiver passes never duplicate v1 in either order", func(t *testing.T) {
		for _, revertFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("operator/revertFirst=%v", revertFirst), func(t *testing.T) {
				t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
				sent := map[string]int{}
				if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, sent); err != nil {
					t.Fatal(err)
				}
				outboxPanicCrash(t, "intent-committed", func() error { return outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Hour), true, sent) })
				outboxPanicCrash(t, "intent-committed", func() error { return outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(2*time.Hour), true, sent) })
				eV2 := outboxEffectID(OutboxSurfaceDesk, v1.ItemID, v2.Status, v2.ContentHash, t0.Add(time.Hour))[:12]
				eV1 := outboxEffectID(OutboxSurfaceDesk, v1.ItemID, v1.Status, v1.ContentHash, t0.Add(2*time.Hour))[:12]
				order := []string{eV2, eV1}
				if revertFirst {
					order = []string{eV1, eV2}
				}
				for i, eff := range order {
					if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, v1.ItemID, outboxReconcileRedeliver, eff, t0.Add(time.Duration(3+i)*time.Hour)); err != nil {
						t.Fatalf("reconcile %d (%s): %v", i, eff, err)
					}
				}
				if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0.Add(5*time.Hour), true, sent); err != nil {
					t.Fatal(err)
				}
				if n := sent[v1.ItemID+"@"+v1.ContentHash]; n != 1 {
					t.Fatalf("revertFirst=%v: v1 announced %d times, want 1 (sink still has original v1)", revertFirst, n)
				}
			})
		}

		// Two separate receiver passes vouching revert=false first, then v2=false.
		t.Run("sequential-receiver-passes", func(t *testing.T) {
			l, inV2, inV1Back := seed(t)
			if rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, []OutboxIntent{inV1Back}, map[string]bool{inV1Back.EffectID(): false}, t0.Add(3*time.Hour)); rec != 0 || rel != 1 {
				t.Fatalf("pass 1: rec=%d rel=%d", rec, rel)
			}
			if rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, []OutboxIntent{inV2}, map[string]bool{inV2.EffectID(): false}, t0.Add(4*time.Hour)); rec != 0 || rel != 1 {
				t.Fatalf("pass 2: rec=%d rel=%d", rec, rel)
			}
			if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v1, t0.Add(5*time.Hour)); ev.Delta != OutboxDeltaRepeat {
				t.Fatalf("after both false releases: delta=%q, want repeat", ev.Delta)
			}
		})
	})

	t.Run("confirming v2 and releasing revert keeps v2 entry regardless of order", func(t *testing.T) {
		for _, reversed := range []bool{false, true} {
			l, inV2, inV1Back := seed(t)
			held := []OutboxIntent{inV2, inV1Back}
			if reversed {
				held = []OutboxIntent{inV1Back, inV2}
			}
			got := map[string]bool{inV2.EffectID(): true, inV1Back.EffectID(): false}
			rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, held, got, t0.Add(3*time.Hour))
			if rec != 1 || rel != 1 {
				t.Fatalf("reversed=%v: received=%d released=%d, want 1, 1", reversed, rec, rel)
			}
			if e, ok := l.Channels[OutboxSurfaceDesk].Entries[v1.ItemID]; !ok || e.ContentHash != v2.ContentHash {
				t.Fatalf("reversed=%v: entry = %+v, want v2", reversed, l.Channels[OutboxSurfaceDesk].Entries)
			}
		}
	})
}

// Legacy bare intent keys (without the #effect suffix) carry their stored key
// so reconcile, receiver settlement, clearOlder, pruning, and digestRenderView
// all address and clean them up cleanly.
func TestOutboxLegacyBareIntentKeySettled(t *testing.T) {
	v1 := outboxCrashCandidate("item-legacy")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")
	writeLegacy := func(t *testing.T, surface string, cand OutboxCandidate, at time.Time) OutboxIntent {
		t.Helper()
		in := OutboxIntent{Surface: surface, ItemID: cand.ItemID, Status: cand.Status, ContentHash: cand.ContentHash, RecordedAt: at, storedKey: cand.ItemID}
		if err := withOutboxLedgerLock(func() error {
			l, err := loadOutboxLedger()
			if err != nil {
				return err
			}
			l.normalize()
			chKey := outboxIntentChannel(surface)
			ch := l.Channels[chKey]
			if ch.Entries == nil {
				ch.Entries = map[string]OutboxEntry{}
			}
			ch.Entries[cand.ItemID] = in.entry() // bare legacy key
			l.Channels[chKey] = ch
			return saveOutboxLedgerLocked(l)
		}); err != nil {
			t.Fatal(err)
		}
		return in
	}

	for _, outcome := range []string{outboxReconcileDelivered, outboxReconcileRedeliver} {
		t.Run("reconcile/"+outcome, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			writeLegacy(t, OutboxSurfaceDesk, v1, t0)
			if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, v1.ItemID, outcome, "", t0.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if held, _ := listOutboxHeld(""); len(held) != 0 {
				t.Fatalf("legacy key left behind after %s: %+v", outcome, held)
			}
		})
	}

	t.Run("cleared by confirmed change and vanished prune", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		writeLegacy(t, OutboxSurfaceDesk, v1, t0)
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(time.Hour), true, nil); err != nil {
			t.Fatal(err)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("legacy key not cleared by confirmed change: %+v", held)
		}

		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		writeLegacy(t, OutboxSurfaceDesk, v1, t0)
		if _, err := commitOutboxSurface(OutboxSurfaceDesk, nil, "", true, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("legacy key not pruned when vanished: %+v", held)
		}
	})

	t.Run("settled by receiver evidence and unioned in digestRenderView", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		in := writeLegacy(t, OutboxSurfaceDesk, v1, t0)
		l, _ := loadOutboxLedger()
		rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, outboxIntents(l, OutboxSurfaceDesk), map[string]bool{in.EffectID(): true}, t0.Add(time.Hour))
		if rec != 1 || rel != 0 || len(outboxIntents(l, OutboxSurfaceDesk)) != 0 {
			t.Fatalf("receiver settle legacy key: rec=%d rel=%d rem=%+v", rec, rel, outboxIntents(l, OutboxSurfaceDesk))
		}

		// Two destinations holding legacy bare keys for the same item with
		// different content do not collide in digestRenderView.
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		writeLegacy(t, outboxDigestChannel(OutboxDestSlack), v1, t0)
		writeLegacy(t, outboxDigestChannel(OutboxDestDesktop), v2, t0)
		l, _ = loadOutboxLedger()
		view := digestRenderView(l)
		for _, c := range []OutboxCandidate{v1, v2} {
			if ev := evaluateOutboxCandidate(view, OutboxSurfaceDigest, c, t0.Add(time.Hour)); ev.Delta != OutboxDeltaHeld {
				t.Fatalf("digestRenderView legacy collision for %s: delta=%q", c.ContentHash, ev.Delta)
			}
		}
	})
}

// Intents and delivery records with identical timestamps and item IDs always
// sort deterministically, so sameAs never reports a spurious stale basis and
// outbox held output does not reorder across runs.
func TestOutboxStableOrderingTieBreakers(t *testing.T) {
	l := newOutboxLedger()
	for i := 0; i < 6; i++ {
		h := outboxContentHash(fmt.Sprintf("tie-%d", i))
		putOutboxIntent(&l, OutboxIntent{
			Surface: OutboxSurfaceDesk, ItemID: "item-tie", Status: "needs_you",
			ContentHash: h, RecordedAt: t0,
		}, t0)
	}
	wantIntents := outboxIntents(l, OutboxSurfaceDesk)
	wantRecs := outboxDeliveryRecords(l, OutboxSurfaceDesk)
	if len(wantIntents) != 6 || len(wantRecs) != 6 {
		t.Fatalf("intents=%d recs=%d, want 6", len(wantIntents), len(wantRecs))
	}
	for i := 1; i < len(wantIntents); i++ {
		if wantIntents[i-1].key() >= wantIntents[i].key() {
			t.Fatalf("intents not strictly sorted by key: %s >= %s", wantIntents[i-1].key(), wantIntents[i].key())
		}
		if wantRecs[i-1].EffectID >= wantRecs[i].EffectID {
			t.Fatalf("records not strictly sorted by effect_id: %s >= %s", wantRecs[i-1].EffectID, wantRecs[i].EffectID)
		}
	}
	for iter := 0; iter < 50; iter++ {
		gotIntents := outboxIntents(l, OutboxSurfaceDesk)
		gotFor := outboxIntentsFor(l, OutboxSurfaceDesk, "item-tie")
		gotIdx := outboxIntentIndex(l, OutboxSurfaceDesk)["item-tie"]
		gotRecs := outboxDeliveryRecords(l, OutboxSurfaceDesk)
		for i := range wantIntents {
			if !gotIntents[i].sameRecord(wantIntents[i]) || !gotFor[i].sameRecord(wantIntents[i]) || !gotIdx[i].sameRecord(wantIntents[i]) {
				t.Fatalf("iter %d: nondeterministic intent order", iter)
			}
			if gotRecs[i].EffectID != wantRecs[i].EffectID {
				t.Fatalf("iter %d: nondeterministic delivery record order", iter)
			}
		}
		a := outboxItemStateFrom(l.Channels[OutboxSurfaceDesk], gotFor, "item-tie")
		b := outboxItemStateFrom(l.Channels[OutboxSurfaceDesk], wantIntents, "item-tie")
		if !a.sameAs(b) {
			t.Fatalf("iter %d: sameAs reported false for identical tied intents", iter)
		}
	}
}

// A slower full render committing >30s after it started must not prune a
// genuinely newer pass's in-flight or held intent for an item not in the
// slower pass's active set (zero clock skew).
func TestOutboxSlowFullRenderDoesNotPruneNewerIntent(t *testing.T) {
	itemA := outboxCrashCandidate("item-a")
	itemNew := outboxCrashCandidate("item-new")

	t.Run("newer pass in flight when slower full render commits", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock := t0
		setOutboxWallClock(t, &clock)
		sent := map[string]int{}
		bDone := make(chan error, 1)
		bIntentCommitted := make(chan struct{})
		releaseB := make(chan struct{})

		outboxAtStage(t, "delivered", func() {
			clock = t0.Add(35 * time.Second)
			lB, err := loadOutboxLedger()
			if err != nil {
				bDone <- err
				return
			}
			go func() {
				_, err := (outboxPass{
					Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{itemA, itemNew},
					Now: t0.Add(35 * time.Second), Basis: &lB, ReplaceActive: true,
				}).runEffects(func(effects []OutboxIntent) error {
					for _, in := range effects {
						sent[in.ItemID]++
					}
					close(bIntentCommitted)
					<-releaseB
					return nil
				})
				bDone <- err
			}()
			<-bIntentCommitted
			clock = t0.Add(36 * time.Second)
		})

		if err := outboxBasisPass(t, []OutboxCandidate{itemA}, t0, true, nil); err != nil {
			t.Fatalf("slow Pass A: %v", err)
		}
		// Pass B's in-flight intent must still be present when Pass A finishes.
		held, err := listOutboxHeld(OutboxSurfaceDesk)
		if err != nil || len(held) != 1 || held[0].ItemID != itemNew.ItemID {
			t.Fatalf("slow Pass A pruned Pass B's in-flight intent: held=%+v err=%v", held, err)
		}
		close(releaseB)
		if err := <-bDone; err != nil {
			t.Fatalf("Pass B: %v", err)
		}
		clock = t0.Add(40 * time.Second)
		if err := outboxBasisPass(t, []OutboxCandidate{itemA, itemNew}, clock, true, sent); err != nil {
			t.Fatalf("Pass C: %v", err)
		}
		if sent[itemNew.ItemID] != 1 || sent[itemNew.ItemID+"@"+itemNew.ContentHash] != 0 {
			t.Fatalf("item-new deliveries = %v, want exactly 1", sent)
		}
	})

	t.Run("newer pass crashed holding intent when slower full render commits", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock := t0
		setOutboxWallClock(t, &clock)
		sent := map[string]int{}
		outboxAtStage(t, "delivered", func() {
			clock = t0.Add(35 * time.Second)
			outboxPanicCrash(t, "delivered", func() error {
				return outboxBasisPass(t, []OutboxCandidate{itemA, itemNew}, clock, true, sent)
			})
			clock = t0.Add(36 * time.Second)
		})
		if err := outboxBasisPass(t, []OutboxCandidate{itemA}, t0, true, nil); err != nil {
			t.Fatalf("slow Pass A: %v", err)
		}
		held, _ := listOutboxHeld(OutboxSurfaceDesk)
		if len(held) != 1 || held[0].ItemID != itemNew.ItemID {
			t.Fatalf("slow Pass A pruned Pass B's held intent: held=%+v", held)
		}
		clock = t0.Add(2 * time.Minute)
		if err := outboxBasisPass(t, []OutboxCandidate{itemA, itemNew}, clock, true, sent); err != nil {
			t.Fatalf("Pass C: %v", err)
		}
		if n := sent[itemNew.ItemID+"@"+itemNew.ContentHash]; n != 1 {
			t.Fatalf("item-new announced %d times, want 1 (still held)", n)
		}
	})

	t.Run("skewed fast-clock vanished intent is still pruned after step-back", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		clock := t0.Add(2 * time.Hour)
		setOutboxWallClock(t, &clock)
		outboxPanicCrash(t, "delivered", func() error {
			return outboxBasisPass(t, []OutboxCandidate{itemNew}, clock, true, nil)
		})
		clock = t0.Add(time.Hour)
		if err := outboxBasisPass(t, []OutboxCandidate{itemA}, clock, true, nil); err != nil {
			t.Fatal(err)
		}
		if held, _ := listOutboxHeld(OutboxSurfaceDesk); len(held) != 0 {
			t.Fatalf("skewed vanished intent not pruned: %+v", held)
		}
	})
}

// A confirmed change back to previously receipted content past a held delivery
// must record the new occurrence's EffectID (FirstReportedAt=now) and
// DayCount=1, not carry over the old FirstReportedAt/DayCount as a repeat.
func TestOutboxRevertPastHeldRecordsFreshEffectAndDayCount(t *testing.T) {
	v1 := outboxCrashCandidate("item-rev")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")

	for _, clearBeforeCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("clearBeforeCommit=%v", clearBeforeCommit), func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			if err := outboxBasisPass(t, []OutboxCandidate{v1}, t0, true, nil); err != nil {
				t.Fatal(err)
			}
			outboxPanicCrash(t, "delivered", func() error {
				return outboxBasisPass(t, []OutboxCandidate{v2}, t0.Add(24*time.Hour), true, nil)
			})
			revertAt := t0.Add(96 * time.Hour)
			l, err := loadOutboxLedger()
			if err != nil {
				t.Fatal(err)
			}
			var deliveredEffect string
			_, err = (outboxPass{
				Surface: OutboxSurfaceDesk, Candidates: []OutboxCandidate{v1},
				Now: revertAt, Basis: &l, ReplaceActive: true,
			}).runEffects(func(effects []OutboxIntent) error {
				if len(effects) != 1 {
					t.Fatalf("revert effects = %+v, want 1", effects)
				}
				deliveredEffect = effects[0].EffectID()
				if clearBeforeCommit {
					v2Eff := outboxEffectID(OutboxSurfaceDesk, v2.ItemID, v2.Status, v2.ContentHash, t0.Add(24*time.Hour))[:12]
					if _, rerr := reconcileOutboxIntent(OutboxSurfaceDesk, v2.ItemID, outboxReconcileRedeliver, v2Eff, revertAt); rerr != nil {
						return rerr
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("revert pass: %v", err)
			}
			wantEffect := outboxEffectID(OutboxSurfaceDesk, v1.ItemID, v1.Status, v1.ContentHash, revertAt)
			if deliveredEffect != wantEffect {
				t.Fatalf("delivered effect = %s, want %s", deliveredEffect, wantEffect)
			}
			if held, _ := listOutboxHeld(OutboxSurfaceDesk); len(held) != 0 {
				t.Fatalf("held after revert commit = %+v", held)
			}
			l, _ = loadOutboxLedger()
			e := l.Channels[OutboxSurfaceDesk].Entries[v1.ItemID]
			if !e.FirstReportedAt.Equal(revertAt) || !e.LastReportedAt.Equal(revertAt) || e.DayCount != 1 {
				t.Fatalf("ledger entry after revert = %+v, want FirstReportedAt=%v LastReportedAt=%v DayCount=1", e, revertAt, revertAt)
			}
			recs, err := listOutboxDeliveries(OutboxSurfaceDesk)
			if err != nil || len(recs) != 1 || recs[0].EffectID != deliveredEffect || !recs[0].At.Equal(revertAt) {
				t.Fatalf("delivery records = %+v (%v), want EffectID=%s At=%v", recs, err, deliveredEffect, revertAt)
			}
			if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v1, revertAt.Add(time.Hour)); ev.Delta != OutboxDeltaRepeat || ev.DayCount != 1 {
				t.Fatalf("next pass eval = %+v, want repeat day 1", ev)
			}
		})
	}
}

// Confirming a post-step-back held delivery via operator reconcile or receiver
// evidence must clear an earlier fast-clock skewed held intent (preventing a
// spurious revertedPastHeld re-announcement), while confirming the older skewed
// intent must not clear a genuinely newer non-skewed intent.
func TestOutboxConfirmClearsSkewedOlderIntentAndKeepsNewer(t *testing.T) {
	v1 := outboxCrashCandidate("item-skew")
	v2 := v1
	v2.ContentHash = outboxContentHash("v2")

	seedBoth := func(t *testing.T, clock *time.Time) (string, string) {
		t.Helper()
		*clock = t0.Add(2 * time.Hour) // fast clock crashes after delivering v1
		outboxPanicCrash(t, "delivered", func() error {
			return outboxBasisPass(t, []OutboxCandidate{v1}, *clock, true, nil)
		})
		*clock = t0.Add(time.Hour) // stepped back, crashes after delivering v2
		outboxPanicCrash(t, "delivered", func() error {
			return outboxBasisPass(t, []OutboxCandidate{v2}, *clock, true, nil)
		})
		return outboxEffectID(OutboxSurfaceDesk, v1.ItemID, v1.Status, v1.ContentHash, t0.Add(2*time.Hour)),
			outboxEffectID(OutboxSurfaceDesk, v2.ItemID, v2.Status, v2.ContentHash, t0.Add(time.Hour))
	}

	t.Run("operator --delivered on v2 clears earlier skewed v1", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var clock time.Time
		setOutboxWallClock(t, &clock)
		_, eV2 := seedBoth(t, &clock)
		clock = t0.Add(time.Hour + 5*time.Minute)
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, v2.ItemID, outboxReconcileDelivered, eV2[:12], clock); err != nil {
			t.Fatal(err)
		}
		if held, _ := listOutboxHeld(OutboxSurfaceDesk); len(held) != 0 {
			t.Fatalf("skewed v1 intent left held after confirming v2: %+v", held)
		}
		clock = t0.Add(time.Hour + 10*time.Minute)
		sent := map[string]int{}
		if err := outboxBasisPass(t, []OutboxCandidate{v2}, clock, true, sent); err != nil {
			t.Fatal(err)
		}
		if sent[v2.ItemID+"@"+v2.ContentHash] != 0 {
			t.Fatalf("v2 re-announced after confirmation: %v", sent)
		}
	})

	t.Run("receiver confirmation of v2 clears earlier skewed v1", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var clock time.Time
		setOutboxWallClock(t, &clock)
		_, eV2 := seedBoth(t, &clock)
		clock = t0.Add(time.Hour + 5*time.Minute)
		l, _ := loadOutboxLedger()
		rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, outboxIntents(l, OutboxSurfaceDesk), map[string]bool{eV2: true}, clock)
		if rec != 1 || rel != 0 || len(outboxIntents(l, OutboxSurfaceDesk)) != 0 {
			t.Fatalf("applyOutboxReceipts: rec=%d rel=%d rem=%+v", rec, rel, outboxIntents(l, OutboxSurfaceDesk))
		}
		if ev := evaluateOutboxCandidate(l, OutboxSurfaceDesk, v2, clock.Add(5*time.Minute)); ev.Delta != OutboxDeltaRepeat {
			t.Fatalf("after receiver confirm of v2: delta=%q, want repeat", ev.Delta)
		}
	})

	t.Run("confirming older skewed v1 keeps genuinely newer post-step-back v2", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var clock time.Time
		setOutboxWallClock(t, &clock)
		eV1, _ := seedBoth(t, &clock)
		clock = t0.Add(time.Hour + 5*time.Minute)
		if _, err := reconcileOutboxIntent(OutboxSurfaceDesk, v1.ItemID, outboxReconcileDelivered, eV1[:12], clock); err != nil {
			t.Fatal(err)
		}
		held, _ := listOutboxHeld(OutboxSurfaceDesk)
		if len(held) != 1 || held[0].ContentHash != v2.ContentHash {
			t.Fatalf("held after confirming older skewed v1 = %+v, want v2 kept", held)
		}

		// Same via applyOutboxReceipts.
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		eV1, _ = seedBoth(t, &clock)
		clock = t0.Add(time.Hour + 5*time.Minute)
		l, _ := loadOutboxLedger()
		rec, rel := applyOutboxReceipts(&l, OutboxSurfaceDesk, outboxIntents(l, OutboxSurfaceDesk), map[string]bool{eV1: true}, clock)
		rem := outboxIntents(l, OutboxSurfaceDesk)
		if rec != 1 || rel != 0 || len(rem) != 1 || rem[0].ContentHash != v2.ContentHash {
			t.Fatalf("receiver confirm skewed v1: rec=%d rel=%d rem=%+v, want v2 kept", rec, rel, rem)
		}
	})
}
