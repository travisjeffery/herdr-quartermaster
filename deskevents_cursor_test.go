package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The desk cursor: every stored desk event is stamped later than every one
// stored before it, whatever time its writer read, and the ticker takes its
// wakeup watermark under the same lock.

func deskCursorOf(at time.Time) string { return fmt.Sprintf("%019d", at.UnixNano()) }

func TestDeskEventStampsAreMonotonic(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	var prev time.Time
	for i, at := range []time.Time{t0, t0.Add(-time.Hour), t0.Add(time.Minute), t0.Add(time.Minute), t0} {
		e, file, err := storeDeskEvent(DeskEvent{Kind: DeskDelegationDone, DelegationID: fmt.Sprintf("d-%d", i), At: at})
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case !e.At.After(prev):
			t.Fatalf("event %d stamped %v, not after %v", i, e.At, prev)
		case at.After(prev) && !e.At.Equal(at):
			t.Fatalf("event %d stamped %v; a time later than every stamp is kept (%v)", i, e.At, at)
		case !strings.HasPrefix(file, strconv.FormatInt(e.At.UnixNano(), 10)+"-"):
			t.Fatalf("event %d named %s, not for its stamp %d", i, file, e.At.UnixNano())
		}
		prev = e.At
	}
	// The cursor survives a restart. Without its file (lost, or written by
	// an older version that kept none) the newest event's name stands in,
	// archived ones included; a corrupt one is no cursor.
	items, _ := readDeskEvents()
	newest := items[len(items)-1].File
	if _, err := deskEventsDoneFiles([]string{newest}); err != nil {
		t.Fatal(err)
	}
	for _, damage := range []func() error{
		func() error { return os.Remove(deskCursorPath()) },
		func() error { return os.WriteFile(deskCursorPath(), []byte("{not json"), 0o600) },
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		e, _, err := storeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: "b-1", At: t0.Add(-time.Hour)})
		if err != nil || !e.At.Equal(prev.Add(time.Nanosecond)) {
			t.Fatalf("after losing the cursor: stamped %v, %v; want %v", e.At, err, prev.Add(time.Nanosecond))
		}
		prev = e.At
	}
	if fi, err := os.Stat(deskCursorPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cursor file not private: %v", err)
	}
}

// The race the cursor closes: a writer reads its time (coordinator reply's
// now, in another process), the ticker meanwhile wakes the desk session for
// a newer event and acknowledges it, then the writer stores its event. The
// event must land above the acknowledged watermark, so it wakes the desk
// session: its pi extension ignores a wakeup at or below what it delivered.
func TestDeskEventStoredLateStillWakesDesk(t *testing.T) {
	ticker, desk, calls := deskFixture(t, func(req piRequest) piResponse {
		return piResponse{OK: true, Session: req.Session, Ack: req.Through, WakeState: "ready"}
	})
	now := time.Now()
	read := now.Add(-2 * time.Minute) // what the late writer read
	first, _, err := storeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: "b-1", At: now.Add(-time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	writeReceipt(t, desk.Session.Value, deskMessageType, deskCursorOf(first.At))
	agents := map[string]Agent{desk.Name: desk}
	st := &TickerState{}
	ticker.nudgeDesk(st, agents, now)
	if st.Desk == nil || !st.Desk.LastNudge.Equal(first.At) {
		t.Fatalf("first wakeup not acknowledged: %+v", st.Desk)
	}
	late, _, err := storeDeskEvent(DeskEvent{Kind: DeskDelegationFailed, DelegationID: "dlg-0123456789ab", At: read})
	if err != nil {
		t.Fatal(err)
	}
	if !late.At.After(st.Desk.LastNudge) {
		t.Fatalf("late event stamped %v, at or below the acknowledged watermark %v", late.At, st.Desk.LastNudge)
	}
	writeReceipt(t, desk.Session.Value, deskMessageType, deskCursorOf(late.At))
	ticker.nudgeDesk(st, agents, now)
	reqs := calls()
	if last := reqs[len(reqs)-1]; last.Op != "inbox" || last.Through != deskCursorOf(late.At) {
		t.Fatalf("late event did not wake the desk session: %+v", reqs)
	}
	if !st.Desk.LastNudge.Equal(late.At) {
		t.Fatalf("late event not acknowledged: %+v", st.Desk)
	}
}

// A non-pi desk session's watermark is the newest event it was told of,
// never the clock: an event a writer stores after the notice, with an older
// time it read, still gets its own notice.
func TestNudgeDeskNonPiWatermarkIsAStamp(t *testing.T) {
	dir := fakeTools(t)
	cfg := delegatedConfig()
	cfg.Nudge = true
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	now := time.Now()
	a := Agent{Name: cfg.deskName(), PaneID: "desk:p1", Status: "idle", Seq: 1}
	agents := map[string]Agent{a.Name: a}
	first, _, err := storeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: "b-1", At: now.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	st := &TickerState{}
	ticker.nudgeDesk(st, agents, now)
	ticker.nudgeDesk(st, agents, now.Add(cfg.idle()))
	if st.Desk == nil || !st.Desk.LastNudge.Equal(first.At) {
		t.Fatalf("watermark = %+v, want the event's stamp %v", st.Desk, first.At)
	}
	if _, _, err := storeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: "b-2", At: now.Add(-2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	a.Seq = 2
	agents[a.Name] = a
	ticker.nudgeDesk(st, agents, now.Add(2*cfg.idle()))
	ticker.nudgeDesk(st, agents, now.Add(3*cfg.idle()))
	n := 0
	for _, l := range logLines(t, dir, "herdr") {
		if strings.HasPrefix(l, "agent prompt desk:p1 "+deskNotice) {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("typed %d notices, want one per event", n)
	}
}

// Writers in this process and another store desk events with a stale time
// while the ticker takes watermarks, as nudgeDesk does. No event may land at
// or below a watermark already taken: every one is listed by some pass.
func TestDeskCursorConcurrentWritersNeverLandBelowWatermark(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	const writers, each, external = 4, 40, 60
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := range each {
				if _, _, err := storeDeskEvent(DeskEvent{Kind: DeskDelegationDone, DelegationID: fmt.Sprintf("w%d-%d", w, i), At: t0}); err != nil {
					errs <- err
				}
			}
		}()
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDeskEventWriterHelper$")
	cmd.Env = append(os.Environ(), "QM_DESK_WRITER=1", "QM_DESK_WRITER_STATE="+dir, fmt.Sprintf("QM_DESK_WRITER_N=%d", external))
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	close(start)
	finished := make(chan error, 1)
	go func() {
		wg.Wait()
		finished <- cmd.Wait()
	}()
	seen := map[string]bool{}
	var mark time.Time
	far := t0.Add(time.Hour)
	pass := func() {
		t.Helper()
		items, err := pendingDeskWake(mark, far)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			seen[it.File] = true
		}
		mark = deskWatermark(mark, items)
	}
	for running := true; running; {
		select {
		case err := <-finished:
			if err != nil {
				t.Fatalf("writer process: %v\n%s", err, out.String())
			}
			running = false
		default:
			pass()
		}
	}
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	pass()
	all, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != writers*each+external {
		t.Fatalf("%d events stored, want %d", len(all), writers*each+external)
	}
	stamps := map[int64]bool{}
	for _, it := range all {
		if !seen[it.File] {
			t.Errorf("%s (stamped %v) landed at or below a watermark already taken (%v): it never wakes the desk session", it.File, it.At, mark)
		}
		if stamps[it.At.UnixNano()] {
			t.Errorf("stamp %d issued twice", it.At.UnixNano())
		}
		stamps[it.At.UnixNano()] = true
	}
}

// TestDeskEventWriterHelper is the other process of
// TestDeskCursorConcurrentWritersNeverLandBelowWatermark.
func TestDeskEventWriterHelper(t *testing.T) {
	if os.Getenv("QM_DESK_WRITER") == "" {
		t.Skip("run by TestDeskCursorConcurrentWritersNeverLandBelowWatermark")
	}
	// TestMain clears the state dir variables; the parent's comes separately.
	t.Setenv("QUARTERMASTER_STATE_DIR", os.Getenv("QM_DESK_WRITER_STATE"))
	n, err := strconv.Atoi(os.Getenv("QM_DESK_WRITER_N"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if _, _, err := storeDeskEvent(DeskEvent{Kind: DeskDelegationFailed, DelegationID: fmt.Sprintf("p-%d", i), At: t0}); err != nil {
			t.Fatal(err)
		}
	}
}

// Taking a watermark with no desk inbox creates nothing, and takes none.
func TestPendingDeskWakeWithoutDeskState(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	items, err := pendingDeskWake(time.Time{}, t0)
	if err != nil || items != nil {
		t.Fatalf("pending = %+v, %v", items, err)
	}
	if _, err := os.Stat(deskStateDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created %s: %v", deskStateDir(), err)
	}
	if got := deskWatermark(t0, nil); !got.Equal(t0) {
		t.Fatalf("watermark of nothing = %v", got)
	}
	if _, err := os.Stat(filepath.Join(deskStateDir(), deskCursorLockFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file created: %v", err)
	}
}

// A result stored before results were named for their delegation (named for
// its bead) still certifies its watermark, is still found, and is never
// written a second time.
func TestDeskLegacyResultNames(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	d, err := CreateDelegation(DelegationRequest{Goal: "old work", Bead: "task.one"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if d, err = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "shipped"}, t0, nil); err != nil {
		t.Fatal(err)
	}
	legacy := DeskEvent{Kind: DeskDelegationDone, Bead: "task.one", DelegationID: d.ID, Summary: "shipped", At: t0, Clears: &InboxCondition{Kind: "manual", Bead: "task.one"}}
	name := fmt.Sprintf("%d-task-one-delegation_done.json", t0.UnixNano())
	if err := os.MkdirAll(deskEventsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rpcSave(filepath.Join(deskEventsDir(), name), legacy); err != nil {
		t.Fatal(err)
	}
	if name == deskEventFileName(legacy) || !deskEventNamed(name, legacy) {
		t.Fatalf("legacy name %s: current %s", name, deskEventFileName(legacy))
	}
	if !deskEventExists(deskCursorOf(t0), t0) {
		t.Fatal("a legacy result no longer certifies its watermark")
	}
	if _, ok := findDeskDelegationEvent(d.ID, DeskDelegationDone); !ok {
		t.Fatal("legacy result not found")
	}
	if _, wrote, err := emitDeskDelegationEvent(d, t0.Add(time.Minute)); err != nil || wrote {
		t.Fatalf("legacy result written again: %v, %v", wrote, err)
	}
	if n := len(pendingResults(t, d.ID)); n != 1 {
		t.Fatalf("%d results", n)
	}
	// Another bead's name never stands in for it.
	if deskEventNamed(fmt.Sprintf("%d-task-two-delegation_done.json", t0.UnixNano()), legacy) {
		t.Fatal("a different bead's name matched")
	}
}
