package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qmstore "github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func setupEventLogTestEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	return dir
}

func runEventsCLI(t *testing.T, getenv func(string) string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	env := eventsCmdEnv{
		Cfg:    defaultConfig(),
		Getenv: getenv,
		Stdout: &out,
		Now:    time.Now,
		Ctx:    context.Background(),
	}
	err := eventsCmd(env, args)
	return out.String(), err
}

func assertEventLogExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if want == 0 {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %#v, want exitError(%d)", err, want)
	}
	if ee.code != want {
		t.Fatalf("exit code = %d, want %d (err: %v)", ee.code, want, err)
	}
}

func decodeQMPErrorEnvelope(t *testing.T, raw string) qmpErrorEnvelope {
	t.Helper()
	var env qmpErrorEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &env); err != nil {
		t.Fatalf("decode qmp error envelope %q: %v", raw, err)
	}
	if env.V != qmpVersion || env.Error == nil {
		t.Fatalf("unexpected qmp error envelope: %+v", env)
	}
	return env
}

// TestEventLogAllActiveNounsOnMain verifies that every active protocol noun on
// main (delegations, jobs, messages, signals, leases, and device notifications)
// emits into <state>/events/log.jsonl through the qmp sink and appears in
// `events poll` with strictly increasing global seq, typed envelopes, and
// working kind/audience/bead filters.
func TestEventLogAllActiveNounsOnMain(t *testing.T) {
	setupEventLogTestEnv(t)
	now := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)

	// 1. Delegations: run.created, run.updated, run.finished, run.amended, run.reply_rejected.
	d1, err := CreateDelegation(DelegationRequest{
		Goal:      "Verify deployment health",
		Bead:      "task-del-1",
		Key:       "k-del-1",
		CreatedBy: "desk",
	}, now)
	if err != nil {
		t.Fatalf("CreateDelegation 1: %v", err)
	}
	if _, err := TransitionDelegation(d1.ID, DelegationRunning, "running checks", "coordinator", now.Add(time.Second)); err != nil {
		t.Fatalf("TransitionDelegation: %v", err)
	}
	if _, err := ReplyDelegation(d1.ID, DelegationReply{
		State:   DelegationDone,
		Summary: "All checks green",
		By:      "coordinator",
	}, now.Add(2*time.Second), nil); err != nil {
		t.Fatalf("ReplyDelegation: %v", err)
	}
	if err := emitRunEvent(qmpEventRunAmended, d1, map[string]any{"fields": []string{"summary"}, "by": "coordinator"}, "amended summary"); err != nil {
		t.Fatalf("emitRunEvent amended: %v", err)
	}
	if err := emitRunEvent(qmpEventRunReplyRejected, d1, map[string]any{"code": "invalid_result", "floor": "verified"}, "reply rejected"); err != nil {
		t.Fatalf("emitRunEvent rejected: %v", err)
	}
	d2, err := CreateDelegation(DelegationRequest{
		Goal:      "Canceled goal",
		Bead:      "task-del-2",
		Key:       "k-del-2",
		CreatedBy: "desk",
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("CreateDelegation 2: %v", err)
	}
	if _, err := CancelDelegation(d2.ID, "superseded", "desk", now.Add(4*time.Second)); err != nil {
		t.Fatalf("CancelDelegation: %v", err)
	}

	// 2. Jobs: run.created (queued), run.updated (claimed, parked), run.finished (done).
	jv, err := submitJob(JobRequest{
		Verb:   JobVerbStatus,
		Target: "task-job-1",
		By:     "coordinator",
	}, "k-job-1", now.Add(5*time.Second))
	if err != nil {
		t.Fatalf("submitJob: %v", err)
	}
	jspec, _, err := loadJob(jv.Job)
	if err != nil {
		t.Fatalf("loadJob: %v", err)
	}
	if err := appendJobEvent(jspec, jobEvent{At: now.Add(6 * time.Second), Kind: jobEventClaimed, Bead: "task-job-1"}); err != nil {
		t.Fatalf("appendJobEvent claimed: %v", err)
	}
	if err := appendJobEvent(jspec, jobEvent{At: now.Add(7 * time.Second), Kind: jobEventDone, Bead: "task-job-1", Summary: "status complete"}); err != nil {
		t.Fatalf("appendJobEvent done: %v", err)
	}

	// 3. Messages: message.held, message.delivered, message.expired, message.failed, message.canceled.
	msgEnv := messageEnv{cfg: defaultConfig()}
	notAfter := now.Add(time.Hour)
	mRec := messageRecord{
		V:        qmpVersion,
		ID:       "msg-0123456789ab",
		To:       messageTo{Bead: "task-msg-1"},
		From:     &qmpActor{Kind: qmpKindCoordinator},
		State:    messageQueued,
		NotAfter: &notAfter,
	}
	msgEnv.logEmit(qmpEventMessageHeld, mRec, now.Add(8*time.Second), "message held")
	mRec.State = messageDelivered
	msgEnv.logEmit(qmpEventMessageDelivered, mRec, now.Add(9*time.Second), "message delivered")
	mRec.State = messageExpired
	msgEnv.logEmit(qmpEventMessageExpired, mRec, now.Add(10*time.Second), "message expired")
	mRec.State = messageFailed
	msgEnv.logEmit(qmpEventMessageFailed, mRec, now.Add(11*time.Second), "message failed")
	mRec.State = messageCanceled
	msgEnv.logEmit("message.canceled", mRec, now.Add(12*time.Second), "message canceled")

	// 4. Signals: signal.set.
	if _, _, err := emitSignal(signalEmitRequest{
		Bead:   "task-sig-1",
		Name:   "deploy",
		Value:  "verified",
		Source: signalAsserted,
		Note:   "all pods healthy",
	}, &qmpActor{Kind: qmpKindWorker, Bead: "task-sig-1"}, now.Add(13*time.Second)); err != nil {
		t.Fatalf("emitSignal: %v", err)
	}

	// 5. Leases: lease.acquired, lease.released, lease.expired.
	l1, err := acquireLease(leaseAcquireRequest{
		Resource:   "iac:example-stack",
		Bead:       "task-lse-1",
		TTLSeconds: int64((30 * time.Minute).Seconds()),
		Purpose:    "apply stack",
	}, &qmpActor{Kind: qmpKindWorker, Bead: "task-lse-1"}, now.Add(14*time.Second))
	if err != nil {
		t.Fatalf("acquireLease 1: %v", err)
	}
	if _, err := releaseLease(l1.ID, "task-lse-1", &qmpActor{Kind: qmpKindWorker, Bead: "task-lse-1"}, now.Add(15*time.Second)); err != nil {
		t.Fatalf("releaseLease: %v", err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		Resource:   "iac:example-stack-2",
		Bead:       "task-lse-2",
		TTLSeconds: int64(time.Minute.Seconds()),
		Purpose:    "expiring stack",
	}, &qmpActor{Kind: qmpKindWorker, Bead: "task-lse-2"}, now.Add(16*time.Second)); err != nil {
		t.Fatalf("acquireLease 2: %v", err)
	}
	if _, err := reapLeases(tickPass{Now: now.Add(20 * time.Minute)}, nil); err != nil {
		t.Fatalf("reapLeases: %v", err)
	}

	// 6. Device notifications / existing thread kinds: notify.needs_me, notify.pr_merged.
	c7 := 7
	if err := appendNotifyFeedEvents([]NotifyEnvelope{
		{
			Version: 1,
			Event:   "needs_me",
			At:      now.Add(21 * time.Minute).Format(time.RFC3339),
			Title:   "Quartermaster: needs_me",
			Body:    "task-ntf-1: Approve rollout?",
			Items:   []NotifyItem{{Bead: "task-ntf-1", Reason: "needs_me", Summary: "Approve rollout?", Class: &c7}},
		},
		{
			Version: 1,
			Event:   "pr_merged",
			At:      now.Add(22 * time.Minute).Format(time.RFC3339),
			Title:   "Quartermaster: PR merged",
			Body:    "task-ntf-2: example/app#42 merged",
			Items:   []NotifyItem{{Bead: "task-ntf-2", Reason: "pr_merged", Summary: "merged", PR: "example/app#42"}},
		},
	}); err != nil {
		t.Fatalf("appendNotifyFeedEvents: %v", err)
	}

	// Poll all events through CLI `--json`.
	out, err := runEventsCLI(t, nil, "poll", "--since", "0", "--limit", "100", "--json")
	if err != nil {
		t.Fatalf("events poll: %v\n%s", err, out)
	}
	var resp EventPollResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("unmarshal EventPollResponse: %v\n%s", err, out)
	}
	if resp.V != qmpVersion || resp.HasMore || resp.Truncated || resp.LatestSeq != int64(len(resp.Events)) || resp.NextSince != resp.LatestSeq {
		t.Fatalf("unexpected poll envelope: v=%d latest=%d next=%d has_more=%v trunc=%v len=%d",
			resp.V, resp.LatestSeq, resp.NextSince, resp.HasMore, resp.Truncated, len(resp.Events))
	}

	seenKinds := map[string]int{}
	hasGoalRun := false
	hasVerbRun := false
	for i, ev := range resp.Events {
		wantSeq := int64(i + 1)
		if ev.Seq != wantSeq {
			t.Fatalf("event[%d].Seq = %d, want %d (kind=%s)", i, ev.Seq, wantSeq, ev.Kind)
		}
		if ev.V != qmpVersion || !qmpValidID(qmpIDEvent, ev.ID) || ev.At.IsZero() {
			t.Fatalf("malformed event[%d]: %+v", i, ev)
		}
		seenKinds[ev.Kind]++
		if ev.Kind == qmpEventRunCreated {
			var d map[string]any
			if json.Unmarshal(ev.Data, &d) == nil {
				if d["kind"] == "goal" {
					hasGoalRun = true
				}
				if d["kind"] == "verb" {
					hasVerbRun = true
				}
			}
		}
	}
	if !hasGoalRun || !hasVerbRun {
		t.Fatalf("expected both goal and verb run.created events (goal=%v verb=%v)", hasGoalRun, hasVerbRun)
	}

	wantKinds := []string{
		qmpEventRunCreated,
		qmpEventRunUpdated,
		qmpEventRunFinished,
		qmpEventRunAmended,
		qmpEventRunReplyRejected,
		qmpEventMessageHeld,
		qmpEventMessageDelivered,
		qmpEventMessageExpired,
		qmpEventMessageFailed,
		"message.canceled",
		qmpEventSignalSet,
		qmpEventLeaseAcquired,
		qmpEventLeaseReleased,
		qmpEventLeaseExpired,
		"notify.needs_me",
		"notify.pr_merged",
	}
	for _, k := range wantKinds {
		if seenKinds[k] == 0 {
			t.Errorf("missing active noun kind %q in events poll (seen: %v)", k, seenKinds)
		}
	}

	// Verify audience filter (`--audience device` returns only notify.* events).
	devOut, err := runEventsCLI(t, nil, "poll", "--since", "0", "--audience", "device", "--json")
	if err != nil {
		t.Fatalf("events poll --audience device: %v", err)
	}
	var devResp EventPollResponse
	if err := json.Unmarshal([]byte(devOut), &devResp); err != nil {
		t.Fatal(err)
	}
	if len(devResp.Events) != 2 || devResp.Events[0].Kind != "notify.needs_me" || devResp.Events[1].Kind != "notify.pr_merged" {
		t.Fatalf("device audience events = %+v", devResp.Events)
	}

	// Verify wildcard kind filter (`--kinds lease.*`).
	lseOut, err := runEventsCLI(t, nil, "poll", "--since", "0", "--kinds", "lease.*", "--json")
	if err != nil {
		t.Fatalf("events poll --kinds lease.*: %v", err)
	}
	var lseResp EventPollResponse
	if err := json.Unmarshal([]byte(lseOut), &lseResp); err != nil {
		t.Fatal(err)
	}
	if len(lseResp.Events) != 4 {
		t.Fatalf("lease.* count = %d, want 4 (%+v)", len(lseResp.Events), lseResp.Events)
	}
}

// TestEventLogConcurrentWriterHelper is invoked as a subprocess by
// TestEventLogTenConcurrentWriterProcesses and TestEventLogWaitTimeoutAndFastWake.
func TestEventLogConcurrentWriterHelper(t *testing.T) {
	if os.Getenv("QM_EVENTLOG_WRITER_HELPER") != "1" {
		return
	}
	if dir := os.Getenv("QM_EVENTLOG_STATE_DIR"); dir != "" {
		t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	}
	if raw := os.Getenv("QM_EVENTLOG_MAX_BYTES"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			eventLogMaxFileBytes = n
		}
	}
	if raw := os.Getenv("QM_EVENTLOG_MAX_ARCHIVES"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			eventLogMaxArchives = n
		}
	}
	if raw := os.Getenv("QM_EVENTLOG_DELAY_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}
	}
	writerID := os.Getenv("QM_EVENTLOG_WRITER_ID")
	count := 1
	if raw := os.Getenv("QM_EVENTLOG_COUNT"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			count = n
		}
	}
	for i := 0; i < count; i++ {
		data, _ := json.Marshal(map[string]any{"writer": writerID, "index": i})
		if _, err := qmpEmit(qmpEvent{
			Kind:     qmpEventSignalSet,
			At:       time.Now().UTC(),
			Audience: []string{qmpKindCoordinator},
			Subject:  qmpSubject{Bead: "task-w" + writerID},
			Data:     data,
			Text:     fmt.Sprintf("writer %s event %d", writerID, i),
		}); err != nil {
			t.Fatalf("writer %s event %d: %v", writerID, i, err)
		}
	}
	if stampPath := os.Getenv("QM_EVENTLOG_STAMP_FILE"); stampPath != "" {
		_ = os.WriteFile(stampPath, []byte(strconv.FormatInt(time.Now().UnixNano(), 10)), 0o600)
	}
}

// TestEventLogTenConcurrentWriterProcesses spawns 10 real OS processes writing
// concurrently with rotation enabled and verifies strictly increasing,
// gap-free seq across all 200 emitted events and private file permissions.
func TestEventLogTenConcurrentWriterProcesses(t *testing.T) {
	state := setupEventLogTestEnv(t)

	const (
		numProcs     = 10
		eventsPerRun = 20
		totalEvents  = numProcs * eventsPerRun
	)

	var (
		wg   sync.WaitGroup
		errs = make(chan error, numProcs)
	)
	for p := 0; p < numProcs; p++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestEventLogConcurrentWriterHelper$")
			cmd.Env = append(os.Environ(),
				"QM_EVENTLOG_STATE_DIR="+state,
				"QM_EVENTLOG_WRITER_HELPER=1",
				"QM_EVENTLOG_WRITER_ID="+strconv.Itoa(id),
				"QM_EVENTLOG_COUNT="+strconv.Itoa(eventsPerRun),
				"QM_EVENTLOG_MAX_BYTES=2048",
				"QM_EVENTLOG_MAX_ARCHIVES=40",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("proc %d: %v\n%s", id, err, out)
			}
		}(p)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	resp, err := pollEventLog(EventPollRequest{Since: 0, Limit: eventLogMaxLimit})
	if err != nil {
		t.Fatalf("pollEventLog: %v", err)
	}
	if resp.LatestSeq != totalEvents || len(resp.Events) != totalEvents || resp.HasMore || resp.Truncated {
		t.Fatalf("poll after 10 concurrent procs: latest=%d len=%d has_more=%v trunc=%v (want %d)",
			resp.LatestSeq, len(resp.Events), resp.HasMore, resp.Truncated, totalEvents)
	}

	perWriter := map[string]int{}
	for i, ev := range resp.Events {
		if ev.Seq != int64(i+1) {
			t.Fatalf("gap or non-monotonic seq at index %d: got %d, want %d", i, ev.Seq, i+1)
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("unmarshal data for seq %d: %v", ev.Seq, err)
		}
		w, _ := d["writer"].(string)
		perWriter[w]++
	}
	if len(perWriter) != numProcs {
		t.Fatalf("writers seen = %d, want %d (%v)", len(perWriter), numProcs, perWriter)
	}
	for id := 0; id < numProcs; id++ {
		if got := perWriter[strconv.Itoa(id)]; got != eventsPerRun {
			t.Errorf("writer %d count = %d, want %d", id, got, eventsPerRun)
		}
	}

	// Rotation must have occurred and preserved private permissions.
	segs, err := listEventLogSegments(eventsDir())
	if err != nil {
		t.Fatalf("listEventLogSegments: %v", err)
	}
	if len(segs) == 0 {
		t.Fatalf("expected rotated archive segments under %s, got none", eventsDir())
	}
	if fi, err := os.Stat(eventsDir()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("events dir mode = %v, err = %v (want 0700)", fi, err)
	}
	for _, p := range []string{eventLogPath(), eventLogMetaPath(), eventCursorKeyPath(), segs[0].Path} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v, err = %v (want 0600)", p, fi, err)
		}
	}
}

// TestEventLogRotationAndSimulatedTickerRestart verifies size rotation
// preserves seq continuity, polling resumes across a simulated ticker restart
// with zero gaps, retention eviction triggers truncation at exact boundaries,
// and crash recovery handles a stale meta.json + torn trailing line cleanly.
func TestEventLogRotationAndSimulatedTickerRestart(t *testing.T) {
	setupEventLogTestEnv(t)
	origMaxBytes, origMaxArch := eventLogMaxFileBytes, eventLogMaxArchives
	eventLogMaxFileBytes = 512
	eventLogMaxArchives = 12
	t.Cleanup(func() {
		eventLogMaxFileBytes = origMaxBytes
		eventLogMaxArchives = origMaxArch
	})

	emitN := func(start, n int) {
		t.Helper()
		for i := start; i < start+n; i++ {
			if _, err := qmpEmit(qmpEvent{
				Kind:     qmpEventSignalSet,
				At:       time.Date(2027, 2, 1, 12, 0, i, 0, time.UTC),
				Audience: []string{qmpKindCoordinator},
				Subject:  qmpSubject{Bead: "task-rot"},
				Data:     json.RawMessage(fmt.Sprintf(`{"n":%d,"pad":"%s"}`, i, strings.Repeat("x", 80))),
				Text:     fmt.Sprintf("rot event %d", i),
			}); err != nil {
				t.Fatalf("emit %d: %v", i, err)
			}
		}
	}

	// Emit batch 1 (triggers at least 1 rotation) and poll incrementally.
	emitN(1, 10)
	var collected []int64
	var cursor int64
	for {
		p, err := pollEventLog(EventPollRequest{Since: cursor, Limit: 3})
		if err != nil {
			t.Fatalf("poll batch 1: %v", err)
		}
		if p.Truncated {
			t.Fatalf("unexpected truncation during batch 1 at cursor=%d: %+v", cursor, p)
		}
		for _, ev := range p.Events {
			collected = append(collected, ev.Seq)
		}
		cursor = p.NextSince
		if !p.HasMore {
			break
		}
	}
	if len(collected) != 10 || cursor != 10 {
		t.Fatalf("batch 1 collected=%v cursor=%d, want 1..10", collected, cursor)
	}

	// Simulate a full ticker restart by wiping in-process locks and wake channels.
	eventLogLocks.Delete(eventsDir())
	eventLogWakeMu.Lock()
	delete(eventLogWakeChans, eventsDir())
	eventLogWakeMu.Unlock()

	// Emit batch 2 across additional rotations and resume from saved cursor.
	emitN(11, 10)
	for {
		p, err := pollEventLog(EventPollRequest{Since: cursor, Limit: 4})
		if err != nil {
			t.Fatalf("poll batch 2 after restart: %v", err)
		}
		if p.Truncated {
			t.Fatalf("unexpected truncation across restart at cursor=%d: %+v", cursor, p)
		}
		for _, ev := range p.Events {
			collected = append(collected, ev.Seq)
		}
		cursor = p.NextSince
		if !p.HasMore {
			break
		}
	}
	if len(collected) != 20 || cursor != 20 {
		t.Fatalf("post-restart collected=%v cursor=%d, want 1..20", collected, cursor)
	}
	for i, s := range collected {
		if s != int64(i+1) {
			t.Fatalf("seq gap across restart: collected[%d]=%d, want %d", i, s, i+1)
		}
	}

	// Emit batch 3 with tighter archive cap so older archive segments are pruned (floor_seq > 1).
	eventLogMaxArchives = 2
	emitN(21, 30)
	snap, err := readEventLogBounds()
	if err != nil {
		t.Fatalf("readEventLogBounds: %v", err)
	}
	if snap.LatestSeq != 50 || snap.FloorSeq <= 1 {
		t.Fatalf("expected pruning with floor_seq > 1 and latest_seq=50, got floor=%d latest=%d", snap.FloorSeq, snap.LatestSeq)
	}

	// Exact retention boundary (floor - 1): zero events missed -> truncated=false.
	atBoundary, err := pollEventLog(EventPollRequest{Since: snap.FloorSeq - 1, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if atBoundary.Truncated || len(atBoundary.Events) == 0 || atBoundary.Events[0].Seq != snap.FloorSeq {
		t.Fatalf("at exact floor boundary (%d): trunc=%v first=%v", snap.FloorSeq-1, atBoundary.Truncated, atBoundary.Events)
	}

	// Below retention floor (floor - 2): missed at least 1 event -> truncated=true.
	if snap.FloorSeq >= 3 {
		below, err := pollEventLog(EventPollRequest{Since: snap.FloorSeq - 2, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if !below.Truncated || len(below.Events) == 0 || below.Events[0].Seq != snap.FloorSeq {
			t.Fatalf("below floor (%d): trunc=%v len=%d", snap.FloorSeq-2, below.Truncated, len(below.Events))
		}
	}

	// Ahead of latest_seq -> truncated=true, next_since=latest_seq.
	ahead, err := pollEventLog(EventPollRequest{Since: 999, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !ahead.Truncated || ahead.NextSince != 50 || ahead.LatestSeq != 50 || len(ahead.Events) != 0 {
		t.Fatalf("ahead poll = %+v", ahead)
	}

	// Crash recovery: simulate stale meta.json + torn trailing line in log.jsonl.
	f, err := os.OpenFile(eventLogPath(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"seq":51,"id":"evt-0123456789ab","kind":"signal.set"`); err != nil { // torn: no newline
		t.Fatal(err)
	}
	_ = f.Close()
	// Rewind meta.json LatestSeq to 45 to simulate crash before meta update.
	meta, _, err := readEventLogMeta()
	if err != nil {
		t.Fatal(err)
	}
	meta.LatestSeq = 45
	if err := writeEventLogMeta(meta); err != nil {
		t.Fatal(err)
	}
	// Next write must recover seq 50 from log.jsonl, assign seq 51, and not fuse with torn line.
	ev51, err := eventLogAppend(qmpEvent{
		Kind:     qmpEventSignalSet,
		At:       time.Date(2027, 2, 1, 13, 0, 0, 0, time.UTC),
		Audience: []string{qmpKindCoordinator},
		Subject:  qmpSubject{Bead: "task-recover"},
		Text:     "recovered after crash",
	})
	if err != nil {
		t.Fatalf("eventLogAppend after simulated crash: %v", err)
	}
	if ev51.Seq != 51 {
		t.Fatalf("recovered seq = %d, want 51", ev51.Seq)
	}
	afterCrash, err := pollEventLog(EventPollRequest{Since: 50, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterCrash.Events) != 1 || afterCrash.Events[0].Seq != 51 || afterCrash.Events[0].Subject.Bead != "task-recover" {
		t.Fatalf("afterCrash poll = %+v", afterCrash)
	}
}

// TestEventLogConfidentialCursors verifies every security invariant of cur1.*:
//   - dedicated cursor.key separate from tap/secret (tap rotation preserves cursors)
//   - confidentiality (encrypted payload + randomized nonces)
//   - TTL hard-capped at <= 10m and grant-bounded, with equality expiring
//   - cross-scope & revoked callers get 403 not_authorized BEFORE expiry/floor checks
//   - tampered/malformed/mismatched-query cursors get 400 cursor_invalid
//   - expired / evicted / wrong-epoch / ahead-of-high-water cursors get 410 cursor_expired
//   - zero foreign event counts or sequence-gap disclosure
func TestEventLogConfidentialCursors(t *testing.T) {
	setupEventLogTestEnv(t)
	origMaxBytes, origMaxArch := eventLogMaxFileBytes, eventLogMaxArchives
	eventLogMaxFileBytes = 512
	eventLogMaxArchives = 2
	t.Cleanup(func() {
		eventLogMaxFileBytes = origMaxBytes
		eventLogMaxArchives = origMaxArch
	})

	baseNow := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)

	// Seed an independent tap/secret first.
	if _, err := tapSecret(); err != nil {
		t.Fatalf("tapSecret: %v", err)
	}
	// Seed events for bead task-a and foreign bead task-b.
	if _, err := eventLogAppend(qmpEvent{
		Kind: qmpEventSignalSet, At: baseNow, Audience: []string{"worker"},
		Subject: qmpSubject{Bead: "task-a"}, Text: "alpha-1",
	}); err != nil {
		t.Fatal(err)
	}

	scopeA := CursorScope{
		PrincipalID:   "worker:task-a",
		RevocationGen: "gen-1",
		Bead:          "task-a",
		Projection:    "worker",
		StreamKind:    cursorStreamEvents,
		Sort:          "seq_asc",
	}
	scopeB := CursorScope{
		PrincipalID:   "worker:task-b",
		RevocationGen: "gen-1",
		Bead:          "task-b",
		Projection:    "worker",
		StreamKind:    cursorStreamEvents,
		Sort:          "seq_asc",
	}

	// 1. Initial scoped poll for task-a requesting TTL=1h (must be clamped <= 10m).
	page1, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope: scopeA,
		Limit: 10,
		TTL:   time.Hour,
		Now:   baseNow,
	})
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if !strings.HasPrefix(page1.NextCursor, cursorPrefix) || len(page1.Events) != 1 || page1.Events[0].Text != "alpha-1" {
		t.Fatalf("unexpected page1: %+v", page1)
	}

	// 2. Confidentiality: ciphertext hides principal, bead, seq, and uses unique nonces.
	page1Again, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope: scopeA,
		Limit: 10,
		Now:   baseNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page1Again.NextCursor == page1.NextCursor {
		t.Fatal("two sealed cursors for identical state reused the same nonce/ciphertext")
	}
	rawBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(page1.NextCursor, cursorPrefix))
	if err != nil {
		t.Fatalf("decode cur1 token: %v", err)
	}
	for _, secret := range []string{"task-a", "worker:task-a", "gen-1", "seq_asc", "alpha-1"} {
		if bytes.Contains(rawBytes, []byte(secret)) || strings.Contains(page1.NextCursor, secret) {
			t.Fatalf("cursor token leaked plaintext %q", secret)
		}
	}

	// 3. Separate key from tap/secret: rotating tap/secret does NOT invalidate cur1.*.
	newTapKey := make([]byte, 32)
	if _, err := rand.Read(newTapKey); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tapSecretPath(), newTapKey, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(time.Minute),
	}); err != nil {
		t.Fatalf("rotating tap/secret broke cur1.* cursor: %v", err)
	}

	// 4. Hard TTL <= 10m and equality expires (`now == expires_at` -> 410 cursor_expired).
	if _, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(10*time.Minute - time.Nanosecond),
	}); err != nil {
		t.Fatalf("cursor before 10m TTL failed: %v", err)
	}
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(10 * time.Minute),
	})
	qe, ok := asQMPError(err)
	if !ok || qe.Code != qmpCursorExpired || qe.HTTPStatus() != http.StatusGone || qe.ExitCode() != qmpExitGone || qe.Details["resnapshot_required"] != true {
		t.Fatalf("at exact 10m TTL got %v (qe=%+v), want 410/13 cursor_expired resnapshot_required=true", err, qe)
	}

	// Grant-bounded TTL: grant expires in 2m -> cursor expires at +2m, not +10m.
	grantPage, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope:          scopeA,
		GrantExpiresAt: baseNow.Add(2 * time.Minute),
		Now:            baseNow,
	})
	if err != nil {
		t.Fatalf("grantPage: %v", err)
	}
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: grantPage.NextCursor,
		Now:    baseNow.Add(2 * time.Minute),
	})
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpCursorExpired {
		t.Fatalf("at grant expiry got %v, want cursor_expired", err)
	}

	// 5. Tampered / malformed / query-mismatch -> 400 / exit 10 cursor_invalid.
	tamperedBytes := slices.Clone(rawBytes)
	tamperedBytes[len(tamperedBytes)-1] ^= 0x01
	tamperedCursor := cursorPrefix + base64.RawURLEncoding.EncodeToString(tamperedBytes)
	for _, bad := range []string{
		"not-a-cursor",
		"cur1.",
		"cur2." + strings.TrimPrefix(page1.NextCursor, cursorPrefix),
		"cur1.!!!invalid-base64!!!",
		"cur1." + base64.RawURLEncoding.EncodeToString([]byte("short")),
		tamperedCursor,
	} {
		_, err := pollEventLogScoped(ScopedEventPollRequest{
			Scope:  scopeA,
			Cursor: bad,
			Now:    baseNow.Add(time.Minute),
		})
		if qe, ok := asQMPError(err); !ok || qe.Code != qmpCursorInvalid || qe.HTTPStatus() != http.StatusBadRequest || qe.ExitCode() != qmpExitInvalid {
			t.Errorf("bad cursor %q -> %v, want 400/10 cursor_invalid", bad, err)
		}
	}
	// Filter mismatch on valid in-scope cursor -> 400 cursor_invalid.
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Filter: EventFilter{Kinds: []string{qmpEventLeaseAcquired}},
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(time.Minute),
	})
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpCursorInvalid {
		t.Fatalf("filter mismatch got %v, want cursor_invalid", err)
	}
	// Sort / projection mismatch -> 400 cursor_invalid.
	diffProj := scopeA
	diffProj.Projection = "full"
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  diffProj,
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(time.Minute),
	})
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpCursorInvalid {
		t.Fatalf("projection mismatch got %v, want cursor_invalid", err)
	}

	// 6. Cross-scope & revoked caller -> 403 / exit 14 not_authorized (ZERO expiry oracle!).
	for _, tc := range []struct {
		name  string
		scope CursorScope
		at    time.Time
	}{
		{"wrong principal live cursor", scopeB, baseNow.Add(time.Minute)},
		{"wrong principal EXPIRED cursor (no expiry oracle)", scopeB, baseNow.Add(time.Hour)},
		{"revoked generation live cursor", CursorScope{
			PrincipalID: scopeA.PrincipalID, RevocationGen: "gen-2", Bead: scopeA.Bead,
			Projection: scopeA.Projection, StreamKind: scopeA.StreamKind, Sort: scopeA.Sort,
		}, baseNow.Add(time.Minute)},
	} {
		_, err := pollEventLogScoped(ScopedEventPollRequest{
			Scope:  tc.scope,
			Cursor: page1.NextCursor,
			Now:    tc.at,
		})
		if qe, ok := asQMPError(err); !ok || qe.Code != qmpNotAuthorized || qe.HTTPStatus() != http.StatusForbidden || qe.ExitCode() != qmpExitNotPermitted || len(qe.Details) != 0 {
			t.Errorf("%s: got %v (qe=%+v), want 403/14 not_authorized with empty details", tc.name, err, qe)
		}
	}

	// 7. Zero foreign event counts / sequence-gap disclosure:
	// Interleave 8 foreign task-b events (not enough to evict page1 yet), then 1 task-a event.
	eventLogMaxFileBytes = 1 << 20
	for i := 0; i < 8; i++ {
		if _, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: baseNow.Add(time.Duration(i+1) * time.Second),
			Audience: []string{"worker"}, Subject: qmpSubject{Bead: "task-b"}, Text: fmt.Sprintf("foreign-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := eventLogAppend(qmpEvent{
		Kind: qmpEventSignalSet, At: baseNow.Add(20 * time.Second),
		Audience: []string{"worker"}, Subject: qmpSubject{Bead: "task-a"}, Text: "alpha-2",
	}); err != nil {
		t.Fatal(err)
	}
	page2, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(30 * time.Second),
	})
	if err != nil {
		t.Fatalf("page2 after foreign events: %v", err)
	}
	if len(page2.Events) != 1 || page2.Events[0].Text != "alpha-2" || page2.Events[0].Subject.Bead != "task-a" {
		t.Fatalf("page2 events = %+v, want single alpha-2 for task-a", page2.Events)
	}
	rawPage2, err := json.Marshal(page2)
	if err != nil {
		t.Fatal(err)
	}
	// Verify zero sequence-gap or foreign-count fields appear in the JSON wire form.
	var pageMap map[string]any
	if err := json.Unmarshal(rawPage2, &pageMap); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"seq", "latest_seq", "next_since", "total", "skipped", "dropped", "floor_seq"} {
		if _, exists := pageMap[forbidden]; exists {
			t.Fatalf("scoped page leaked forbidden field %q: %s", forbidden, rawPage2)
		}
	}
	evList := pageMap["events"].([]any)
	evObj := evList[0].(map[string]any)
	if _, exists := evObj["seq"]; exists {
		t.Fatalf("scoped event leaked raw global seq: %s", rawPage2)
	}
	if strings.Contains(string(rawPage2), "task-b") || strings.Contains(string(rawPage2), "foreign-") {
		t.Fatalf("scoped page leaked foreign bead content: %s", rawPage2)
	}

	// 8. Retention floor eviction & epoch mismatch -> 410 cursor_expired.
	eventLogMaxFileBytes = 512
	eventLogMaxArchives = 1
	for i := 0; i < 30; i++ {
		if _, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: baseNow.Add(time.Duration(30+i) * time.Second),
			Audience: []string{"worker"}, Subject: qmpSubject{Bead: "task-b"},
			Data: json.RawMessage(fmt.Sprintf(`{"pad":"%s"}`, strings.Repeat("z", 100))),
			Text: fmt.Sprintf("evictor-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// page1.NextCursor (at pos=1) is now below retention floor -> 410 cursor_expired (and zero floor numbers leaked!).
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(2 * time.Minute),
	})
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpCursorExpired || qe.Details["resnapshot_required"] != true || len(qe.Details) != 1 {
		t.Fatalf("evicted cursor got %v (qe=%+v), want 410 cursor_expired with ONLY resnapshot_required:true", err, qe)
	}
	// Foreign caller presenting that SAME evicted cursor STILL gets 403 not_authorized (zero retention-floor oracle!).
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeB,
		Cursor: page1.NextCursor,
		Now:    baseNow.Add(2 * time.Minute),
	})
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpNotAuthorized {
		t.Fatalf("foreign caller on evicted cursor got %v, want 403 not_authorized", err)
	}

	// Epoch rotation invalidates previously valid cursor with 410 cursor_expired.
	freshPage, err := pollEventLogScoped(ScopedEventPollRequest{Scope: scopeA, Now: baseNow.Add(2 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := readEventLogMeta()
	if err != nil {
		t.Fatal(err)
	}
	meta.Epoch = "ep-newepoch00000000"
	if err := writeEventLogMeta(meta); err != nil {
		t.Fatal(err)
	}
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: freshPage.NextCursor,
		Now:    baseNow.Add(3 * time.Minute),
	})
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpCursorExpired {
		t.Fatalf("wrong epoch got %v, want 410 cursor_expired", err)
	}

	// Ahead of high-water invalidates cursor with 410 cursor_expired.
	key, err := loadEventCursorKey()
	if err != nil {
		t.Fatal(err)
	}
	scopeHashScope := scopeA
	scopeHashScope.FilterHash = (EventFilter{Bead: "task-a"}).filterHash()
	aheadTok, _, err := sealEventCursor(key, scopeHashScope, EventCursorBounds{
		Lineage: meta.Lineage, Epoch: meta.Epoch, FloorSeq: meta.FloorSeq, HighWater: meta.LatestSeq + 50,
	}, meta.LatestSeq+50, "", baseNow.Add(3*time.Minute), cursorDefaultTTL, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = pollEventLogScoped(ScopedEventPollRequest{
		Scope:  scopeA,
		Cursor: aheadTok,
		Now:    baseNow.Add(4 * time.Minute),
	})
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpCursorExpired {
		t.Fatalf("ahead-of-high-water cursor got %v, want 410 cursor_expired", err)
	}
}

// TestEventLogWaitTimeoutAndFastWake verifies:
//   - `events wait --since <latest> --timeout 2s` exits 6 with no events
//   - an in-process write wakes `events wait` well within 100ms
//   - a separate OS process write wakes `events wait` within 100ms
//   - mid-wait auth revocation and cursor expiry fail closed immediately
func TestEventLogWaitTimeoutAndFastWake(t *testing.T) {
	state := setupEventLogTestEnv(t)

	ev1, err := eventLogAppend(qmpEvent{
		Kind: qmpEventSignalSet, At: time.Now().UTC(),
		Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-wait"}, Text: "seed",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Exact acceptance check: `events wait --since <latest> --timeout 2s` exits 6 with no events.
	startTimeout := time.Now()
	out, err := runEventsCLI(t, nil, "wait", "--since", strconv.FormatInt(ev1.Seq, 10), "--timeout", "2s", "--json")
	elapsedTimeout := time.Since(startTimeout)
	assertEventLogExitCode(t, err, delegationExitTimeout)
	var timeoutResp EventPollResponse
	if err := json.Unmarshal([]byte(out), &timeoutResp); err != nil {
		t.Fatalf("unmarshal timeout response: %v\n%s", err, out)
	}
	if !timeoutResp.TimedOut || len(timeoutResp.Events) != 0 || timeoutResp.NextSince != ev1.Seq || timeoutResp.LatestSeq != ev1.Seq {
		t.Fatalf("timeout response = %+v", timeoutResp)
	}
	if elapsedTimeout < 1900*time.Millisecond {
		t.Fatalf("wait returned too early (%v) for --timeout 2s", elapsedTimeout)
	}

	// 2. In-process write wakes `events wait` within 100ms.
	var writeDone atomic.Int64
	doneCh := make(chan struct {
		out string
		err error
		at  time.Time
	}, 1)
	go func() {
		o, e := runEventsCLI(t, nil, "wait", "--since", strconv.FormatInt(ev1.Seq, 10), "--timeout", "2s", "--json")
		doneCh <- struct {
			out string
			err error
			at  time.Time
		}{o, e, time.Now()}
	}()
	time.Sleep(40 * time.Millisecond)
	writeAt := time.Now()
	if _, err := qmpEmit(qmpEvent{
		Kind: qmpEventSignalSet, At: time.Now().UTC(),
		Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-wait"}, Text: "in-proc wake",
	}); err != nil {
		t.Fatal(err)
	}
	writeDone.Store(writeAt.UnixNano())
	res := <-doneCh
	if res.err != nil {
		t.Fatalf("in-proc wait failed: %v\n%s", res.err, res.out)
	}
	wakeLatency := res.at.Sub(writeAt)
	if wakeLatency > 100*time.Millisecond {
		t.Fatalf("in-proc wake latency = %v, want <= 100ms", wakeLatency)
	}
	var wakeResp EventPollResponse
	if err := json.Unmarshal([]byte(res.out), &wakeResp); err != nil {
		t.Fatal(err)
	}
	if len(wakeResp.Events) != 1 || wakeResp.Events[0].Text != "in-proc wake" || wakeResp.TimedOut {
		t.Fatalf("in-proc wake response = %+v", wakeResp)
	}

	// 3. Cross-process write wakes `events wait` within 100ms of write completion.
	stampFile := filepath.Join(t.TempDir(), "write.ns")
	procDone := make(chan struct {
		out string
		err error
		at  time.Time
	}, 1)
	go func() {
		o, e := runEventsCLI(t, nil, "wait", "--since", strconv.FormatInt(wakeResp.NextSince, 10), "--timeout", "3s", "--json")
		procDone <- struct {
			out string
			err error
			at  time.Time
		}{o, e, time.Now()}
	}()
	cmd := exec.Command(os.Args[0], "-test.run=^TestEventLogConcurrentWriterHelper$")
	cmd.Env = append(os.Environ(),
		"QM_EVENTLOG_STATE_DIR="+state,
		"QM_EVENTLOG_WRITER_HELPER=1",
		"QM_EVENTLOG_WRITER_ID=xproc",
		"QM_EVENTLOG_COUNT=1",
		"QM_EVENTLOG_DELAY_MS=50",
		"QM_EVENTLOG_STAMP_FILE="+stampFile,
	)
	if cout, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("cross-proc writer failed: %v\n%s", cerr, cout)
	}
	pRes := <-procDone
	if pRes.err != nil {
		t.Fatalf("cross-proc wait failed: %v\n%s", pRes.err, pRes.out)
	}
	stampRaw, err := os.ReadFile(stampFile)
	if err != nil {
		t.Fatalf("read stampFile: %v", err)
	}
	ns, err := strconv.ParseInt(strings.TrimSpace(string(stampRaw)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	xprocLatency := pRes.at.Sub(time.Unix(0, ns))
	if xprocLatency > 100*time.Millisecond {
		t.Fatalf("cross-proc wake latency = %v, want <= 100ms", xprocLatency)
	}

	// 4. Mid-wait revocation via recheck fails closed immediately with 403 not_authorized.
	var revoked atomic.Bool
	go func() {
		time.Sleep(35 * time.Millisecond)
		revoked.Store(true)
	}()
	scope := CursorScope{PrincipalID: "device:handheld-1", RevocationGen: "g1", Projection: "device", StreamKind: cursorStreamEvents, Sort: "seq_asc"}
	_, _, rerr := waitEventLogScoped(context.Background(), ScopedEventPollRequest{
		Scope:      scope,
		FromLatest: true,
	}, 2*time.Second, func() error {
		if revoked.Load() {
			return qmpErr(qmpNotAuthorized, nil, "device revoked")
		}
		return nil
	})
	if qe, ok := asQMPError(rerr); !ok || qe.Code != qmpNotAuthorized || qe.HTTPStatus() != http.StatusForbidden {
		t.Fatalf("mid-wait revocation got %v, want 403 not_authorized", rerr)
	}

	// 5. Mid-wait cursor expiry returns 410 cursor_expired.
	t0 := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	initPage, err := pollEventLogScoped(ScopedEventPollRequest{Scope: scope, FromLatest: true, TTL: time.Minute, Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	var clockOffset atomic.Int64
	go func() {
		time.Sleep(35 * time.Millisecond)
		clockOffset.Store(int64(2 * time.Minute))
	}()
	_, _, eerr := waitEventLogScoped(context.Background(), ScopedEventPollRequest{
		Scope:  scope,
		Cursor: initPage.NextCursor,
		NowFn:  func() time.Time { return t0.Add(time.Duration(clockOffset.Load())) },
	}, 2*time.Second, nil)
	if qe, ok := asQMPError(eerr); !ok || qe.Code != qmpCursorExpired {
		t.Fatalf("mid-wait cursor expiry got %v, want 410 cursor_expired", eerr)
	}

	// 6. Scoped CLI `events wait --scoped --timeout 2s --json` wakes within 100ms
	// and omits raw global seq while returning a fresh cur1.* next_cursor.
	scopedDone := make(chan struct {
		out string
		err error
		at  time.Time
	}, 1)
	go func() {
		o, e := runEventsCLI(t, nil, "wait", "--scoped", "--kinds", qmpEventSignalSet, "--timeout", "2s", "--json")
		scopedDone <- struct {
			out string
			err error
			at  time.Time
		}{o, e, time.Now()}
	}()
	time.Sleep(40 * time.Millisecond)
	scopedWriteAt := time.Now()
	if _, err := qmpEmit(qmpEvent{
		Kind: qmpEventSignalSet, At: time.Now().UTC(),
		Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-wait-scoped"}, Text: "scoped wake",
	}); err != nil {
		t.Fatal(err)
	}
	sRes := <-scopedDone
	if sRes.err != nil {
		t.Fatalf("scoped wait failed: %v\n%s", sRes.err, sRes.out)
	}
	if lat := sRes.at.Sub(scopedWriteAt); lat > 100*time.Millisecond {
		t.Fatalf("scoped wait latency = %v, want <= 100ms", lat)
	}
	var sPage ScopedEventPage
	if err := json.Unmarshal([]byte(sRes.out), &sPage); err != nil {
		t.Fatalf("unmarshal scoped wait response: %v\n%s", err, sRes.out)
	}
	if len(sPage.Events) != 1 || sPage.Events[0].Text != "scoped wake" || !strings.HasPrefix(sPage.NextCursor, cursorPrefix) || sPage.TimedOut {
		t.Fatalf("scoped wait page = %+v", sPage)
	}
	if strings.Contains(sRes.out, `"seq"`) || strings.Contains(sRes.out, `"latest_seq"`) {
		t.Fatalf("scoped wait leaked global seq: %s", sRes.out)
	}
}

// TestEventLogSanitizationNoTapURLOrSecrets proves that no /tap/ URL or
// sanitizer-removed secret/string ever lands in <state>/events/log.jsonl or
// `events poll` output.
func TestEventLogSanitizationNoTapURLOrSecrets(t *testing.T) {
	setupEventLogTestEnv(t)
	now := time.Date(2027, 3, 2, 9, 0, 0, 0, time.UTC)

	secrets := []string{
		"http://100.64.2.9:8642/tap/YWJjZGVmZ2hpamtsbW5vcA.0123456789abcdef0123456789abcdef0123456789ab",
		"/tap/",
		"YWJjZGVmZ2hpamtsbW5vcA",
		"secret_token_abc999",
		"sk_live_1234567890abcdef",
		"ghp_1234567890abcdef1234",
		"BEGIN RSA PRIVATE KEY",
		"super_secret_flag_val",
	}

	dirtyData, _ := json.Marshal(map[string]any{
		"summary": "Click http://100.64.2.9:8642/tap/YWJjZGVmZ2hpamtsbW5vcA.0123456789abcdef0123456789abcdef0123456789ab with Authorization: Bearer secret_token_abc999",
		"nested": map[string]any{
			"token":     "sk_live_1234567890abcdef",
			"gh":        "ghp_1234567890abcdef1234",
			"pem":       "-----BEGIN RSA PRIVATE KEY-----\nMIIE...\n-----END RSA PRIVATE KEY-----",
			"cli":       "--api-key=super_secret_flag_val",
			"inbox_url": "http://100.64.2.9:8642/tap/bad-inbox-url",
		},
		"at": now.Format(time.RFC3339),
	})
	if _, err := qmpEmit(qmpEvent{
		Kind:     qmpEventSignalSet,
		At:       now,
		Audience: []string{qmpKindCoordinator},
		Subject:  qmpSubject{Bead: "task-sec"},
		Data:     dirtyData,
		Text:     "Approve http://100.64.2.9:8642/tap/YWJjZGVmZ2hpamtsbW5vcA.0123456789abcdef0123456789abcdef0123456789ab Bearer secret_token_abc999 sk_live_1234567890abcdef",
	}); err != nil {
		t.Fatal(err)
	}

	// Also emit a notify event with a valid non-secret /inbox URL and dirty body.
	if err := appendNotifyFeedEvents([]NotifyEnvelope{{
		Version:  1,
		Event:    "needs_me",
		At:       now.Add(time.Second).Format(time.RFC3339),
		Title:    "Quartermaster: needs_me",
		Body:     "task-sec: http://100.64.2.9:8642/tap/YWJjZGVmZ2hpamtsbW5vcA.0123456789abcdef0123456789abcdef0123456789ab sk_live_1234567890abcdef",
		InboxURL: "http://100.64.2.9:8642/inbox",
		Items:    []NotifyItem{{Bead: "task-sec", Reason: "needs_me", Summary: "Bearer secret_token_abc999"}},
	}}); err != nil {
		t.Fatal(err)
	}

	rawLog, err := os.ReadFile(eventLogPath())
	if err != nil {
		t.Fatalf("read log.jsonl: %v", err)
	}
	pollOut, err := runEventsCLI(t, nil, "poll", "--since", "0", "--json")
	if err != nil {
		t.Fatalf("events poll: %v", err)
	}
	for _, haystack := range []struct {
		name string
		text string
	}{
		{"events/log.jsonl", string(rawLog)},
		{"events poll --json", pollOut},
	} {
		for _, sec := range secrets {
			if strings.Contains(haystack.text, sec) {
				t.Errorf("%s leaked %q:\n%s", haystack.name, sec, haystack.text)
			}
		}
	}
	// Non-secret /inbox URL on notify event must still be preserved; bogus /tap/ inbox_url stripped.
	if !strings.Contains(pollOut, `"inbox_url":"http://100.64.2.9:8642/inbox"`) {
		t.Fatalf("valid /inbox URL was unexpectedly stripped:\n%s", pollOut)
	}
}

// TestEventLogCLIErrorsAudiencesAndReadOnlyInert tests command registration,
// strictly read-only empty-dir polling, worker own-bead scope enforcement,
// and qmp/1 typed error envelopes with exit codes 10-15.
func TestEventLogCLIErrorsAudiencesAndReadOnlyInert(t *testing.T) {
	setupEventLogTestEnv(t)

	// Registered via cmdregistry.go without touching main.go.
	if _, ok := lookupCommand("events"); !ok {
		t.Fatal("events command not registered in cmdregistry")
	}
	if helpOut, err := runEventsCLI(t, nil, "--help"); err != nil || !strings.Contains(helpOut, "events poll") || !strings.Contains(helpOut, "events wait") {
		t.Fatalf("events --help = %q, err = %v", helpOut, err)
	}

	// Strictly read-only on empty state dir: zero files or dirs created.
	emptyOut, err := runEventsCLI(t, nil, "poll", "--since", "0", "--json")
	if err != nil {
		t.Fatalf("empty poll: %v", err)
	}
	if !strings.Contains(emptyOut, `"events":[]`) {
		t.Fatalf("expected non-null empty events array, got: %s", emptyOut)
	}
	if _, statErr := os.Stat(eventsDir()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("empty events poll created %s (stat err = %v)", eventsDir(), statErr)
	}

	// Seed two beads.
	_, _ = eventLogAppend(qmpEvent{Kind: qmpEventSignalSet, At: time.Now().UTC(), Audience: []string{"worker"}, Subject: qmpSubject{Bead: "task-a"}, Text: "a-only"})
	_, _ = eventLogAppend(qmpEvent{Kind: qmpEventSignalSet, At: time.Now().UTC(), Audience: []string{"worker"}, Subject: qmpSubject{Bead: "task-b"}, Text: "b-only"})

	// Worker caller defaults to scoped cur1.* view restricted to its own bead.
	workerA := func(k string) string {
		if k == "QUARTERMASTER_BEAD" {
			return "task-a"
		}
		return ""
	}
	workerB := func(k string) string {
		if k == "QUARTERMASTER_BEAD" {
			return "task-b"
		}
		return ""
	}
	wOut, err := runEventsCLI(t, workerA, "poll", "--json")
	if err != nil {
		t.Fatalf("workerA poll: %v\n%s", err, wOut)
	}
	var wPage ScopedEventPage
	if err := json.Unmarshal([]byte(wOut), &wPage); err != nil {
		t.Fatalf("unmarshal worker page: %v\n%s", err, wOut)
	}
	if len(wPage.Events) != 1 || wPage.Events[0].Subject.Bead != "task-a" || !strings.HasPrefix(wPage.NextCursor, cursorPrefix) {
		t.Fatalf("workerA page = %+v", wPage)
	}
	// Worker cannot read another bead or use global --since or steal another worker's cursor.
	for _, tc := range []struct {
		name   string
		getenv func(string) string
		args   []string
		code   qmpCode
		exit   int
	}{
		{"worker foreign bead", workerA, []string{"poll", "--bead", "task-b", "--json"}, qmpNotAuthorized, qmpExitNotPermitted},
		{"worker spoofed --by operator foreign bead", workerA, []string{"poll", "--by", "human", "--bead", "task-b", "--json"}, qmpNotAuthorized, qmpExitNotPermitted},
		{"worker raw --since", workerA, []string{"poll", "--since", "0", "--json"}, qmpNotAuthorized, qmpExitNotPermitted},
		{"worker stolen cursor", workerB, []string{"poll", "--cursor", wPage.NextCursor, "--json"}, qmpNotAuthorized, qmpExitNotPermitted},
		{"tampered cursor", nil, []string{"poll", "--cursor", "cur1.tampered", "--json"}, qmpCursorInvalid, qmpExitInvalid},
		{"negative since", nil, []string{"poll", "--since", "-1", "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"non-int since", nil, []string{"poll", "--since", "abc", "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"since + cursor", nil, []string{"poll", "--since", "0", "--cursor", wPage.NextCursor, "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"bad kind filter", nil, []string{"poll", "--kinds", "BAD!", "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"limit over max", nil, []string{"poll", "--limit", "9999", "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"scoped limit over 100", nil, []string{"poll", "--scoped", "--limit", "101", "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"bad timeout", nil, []string{"wait", "--timeout", "0s", "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"unknown subcommand", nil, []string{"bogus", "--json"}, qmpInvalidRequest, qmpExitInvalid},
		{"extra positional arg", nil, []string{"poll", "extra", "--json"}, qmpInvalidRequest, qmpExitInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runEventsCLI(t, tc.getenv, tc.args...)
			assertEventLogExitCode(t, err, tc.exit)
			env := decodeQMPErrorEnvelope(t, out)
			if env.Error.Code != tc.code {
				t.Fatalf("error code = %q, want %q (out=%s)", env.Error.Code, tc.code, out)
			}
		})
	}
}

// TestEventLogNoticesNameCursorRead verifies both desk and coordinator notices
// name the sequenced `quartermaster events poll` cursor read.
func TestEventLogNoticesNameCursorRead(t *testing.T) {
	if !strings.Contains(deskNotice, "`quartermaster events poll --audience desk --since ") {
		t.Fatalf("deskNotice does not name events poll cursor read: %q", deskNotice)
	}
	src, err := os.ReadFile("pi/coordinator.ts")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if !strings.Contains(text, "`quartermaster events poll --audience coordinator --since ") {
		t.Fatalf("pi/coordinator.ts coordinatorChannel.notice does not name events poll cursor read")
	}
	if !strings.Contains(text, "`quartermaster events poll --audience desk --since ") {
		t.Fatalf("pi/coordinator.ts deskChannel.notice does not name events poll cursor read")
	}
}

// TestEventLogReviewRegressions covers concrete regressions from skeptical review:
//   - CLI `events wait --cursor` advances NowFn across wakeups and rejects mid-wait TTL expiry with 410/13
//   - CLI `callerScope` derives PrincipalID strictly from launcher env (ignoring --by override)
//   - `sanitizeEventData` scrubs secrets/tap URLs in NotifyEnvelope.At, preserves non-NotifyEnvelope notify.* payloads, and allowlists review_url
//   - `waitEventLogScoped` with ReadOnly+FromLatest captures initial high-water without a second bounds read
//   - Filtered polls with !hasMore advance next_since / next_cursor to LatestSeq
//   - Deadline exit path runs recheck immediately after poll when events arrive at the boundary
func TestEventLogReviewRegressions(t *testing.T) {
	t.Run("CLI events wait advances clock and rejects mid-wait expired cursor", func(t *testing.T) {
		setupEventLogTestEnv(t)
		t0 := time.Date(2027, 4, 1, 10, 0, 0, 0, time.UTC)
		_, _ = eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: t0, Audience: []string{qmpKindCoordinator},
			Subject: qmpSubject{Bead: "task-clk"}, Text: "seed",
		})
		var clockOffset atomic.Int64
		env := eventsCmdEnv{
			Cfg: defaultConfig(),
			Now: func() time.Time { return t0.Add(time.Duration(clockOffset.Load())) },
			Ctx: context.Background(),
		}

		// Obtain a cursor at t0 (expires at t0 + 10m).
		var pollBuf bytes.Buffer
		env.Stdout = &pollBuf
		if err := eventsCmd(env, []string{"poll", "--scoped", "--json"}); err != nil {
			t.Fatalf("initial scoped poll: %v\n%s", err, pollBuf.String())
		}
		var initPage ScopedEventPage
		if err := json.Unmarshal(pollBuf.Bytes(), &initPage); err != nil {
			t.Fatal(err)
		}

		// Advance clock past TTL mid-wait: CLI wait MUST reject with exit 13 cursor_expired.
		go func() {
			time.Sleep(35 * time.Millisecond)
			clockOffset.Store(int64(11 * time.Minute))
		}()
		var waitBuf bytes.Buffer
		env.Stdout = &waitBuf
		err := eventsCmd(env, []string{"wait", "--cursor", initPage.NextCursor, "--timeout", "2s", "--json"})
		assertEventLogExitCode(t, err, qmpExitGone)
		qenv := decodeQMPErrorEnvelope(t, waitBuf.String())
		if qenv.Error.Code != qmpCursorExpired || qenv.Error.Details["resnapshot_required"] != true {
			t.Fatalf("mid-wait CLI cursor expiry = %+v", qenv.Error)
		}

		// Also verify as_of / next_cursor use the wakeup clock, not wait start.
		clockOffset.Store(0)
		var pollBuf2 bytes.Buffer
		env.Stdout = &pollBuf2
		if err := eventsCmd(env, []string{"poll", "--scoped", "--json"}); err != nil {
			t.Fatal(err)
		}
		var page2 ScopedEventPage
		if err := json.Unmarshal(pollBuf2.Bytes(), &page2); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(35 * time.Millisecond)
			clockOffset.Store(int64(5 * time.Minute))
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: t0.Add(5 * time.Minute),
				Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-clk"}, Text: "after 5m",
			})
		}()
		var wakeBuf bytes.Buffer
		env.Stdout = &wakeBuf
		if err := eventsCmd(env, []string{"wait", "--cursor", page2.NextCursor, "--timeout", "2s", "--json"}); err != nil {
			t.Fatalf("wait after 5m: %v\n%s", err, wakeBuf.String())
		}
		var wakePage ScopedEventPage
		if err := json.Unmarshal(wakeBuf.Bytes(), &wakePage); err != nil {
			t.Fatal(err)
		}
		if !wakePage.AsOf.Equal(t0.Add(5 * time.Minute)) {
			t.Fatalf("wakePage.AsOf = %v, want %v (frozen clock regression)", wakePage.AsOf, t0.Add(5*time.Minute))
		}
	})

	t.Run("callerScope ignores --by so desk/coordinator/worker cannot spoof operator principal", func(t *testing.T) {
		setupEventLogTestEnv(t)
		_, _ = eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: time.Now().UTC(),
			Audience: []string{qmpKindDesk, qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-iso"}, Text: "iso",
		})
		opEnv := func(string) string { return "" }
		deskEnv := func(k string) string {
			if k == layerEnv {
				return layerDesk
			}
			return ""
		}
		execEnv := func(k string) string {
			if k == layerEnv {
				return layerExec
			}
			return ""
		}
		// Mint a cursor as plain CLI operator.
		opOut, err := runEventsCLI(t, opEnv, "poll", "--scoped", "--json")
		if err != nil {
			t.Fatalf("op poll: %v", err)
		}
		var opPage ScopedEventPage
		if err := json.Unmarshal([]byte(opOut), &opPage); err != nil {
			t.Fatal(err)
		}
		// Desk passing --by human MUST still derive local:desk and be refused operator's cursor with 403/14.
		deskOut, err := runEventsCLI(t, deskEnv, "poll", "--by", "human", "--cursor", opPage.NextCursor, "--json")
		assertEventLogExitCode(t, err, qmpExitNotPermitted)
		if qenv := decodeQMPErrorEnvelope(t, deskOut); qenv.Error.Code != qmpNotAuthorized {
			t.Fatalf("desk --by human with op cursor: %+v", qenv.Error)
		}
		// Coordinator (exec) passing --by human MUST still derive local:coordinator:exec and be refused.
		execOut, err := runEventsCLI(t, execEnv, "poll", "--by", "human", "--cursor", opPage.NextCursor, "--json")
		assertEventLogExitCode(t, err, qmpExitNotPermitted)
		if qenv := decodeQMPErrorEnvelope(t, execOut); qenv.Error.Code != qmpNotAuthorized {
			t.Fatalf("exec --by human with op cursor: %+v", qenv.Error)
		}
		// Desk cursor works for desk whether or not --by is passed.
		deskMintOut, err := runEventsCLI(t, deskEnv, "poll", "--scoped", "--json")
		if err != nil {
			t.Fatalf("desk mint: %v", err)
		}
		var deskPage ScopedEventPage
		if err := json.Unmarshal([]byte(deskMintOut), &deskPage); err != nil {
			t.Fatal(err)
		}
		if _, err := runEventsCLI(t, deskEnv, "poll", "--by", "human", "--cursor", deskPage.NextCursor, "--json"); err != nil {
			t.Fatalf("desk resuming own cursor with --by human failed: %v", err)
		}
	})

	t.Run("sanitizeEventData scrubs NotifyEnvelope.At, preserves non-NotifyEnvelope notify.*, allowlists review_url", func(t *testing.T) {
		setupEventLogTestEnv(t)
		now := time.Date(2027, 4, 2, 12, 0, 0, 0, time.UTC)

		// Dirty NotifyEnvelope.At containing tap URL and secret.
		if err := appendNotifyFeedEvents([]NotifyEnvelope{{
			Version: 1,
			Event:   "needs_me",
			At:      "http://100.64.2.9:8642/tap/YWJjZGVmZ2hpamtsbW5vcA.0123456789abcdef0123456789abcdef0123456789ab sk_live_1234567890abcdef",
			Title:   "Quartermaster: needs_me",
			Body:    "task-at: clean body",
			Items:   []NotifyItem{{Bead: "task-at", Reason: "needs_me", Summary: "clean"}},
		}}); err != nil {
			t.Fatalf("appendNotifyFeedEvents dirty At: %v", err)
		}

		// Non-NotifyEnvelope payload under notify.* (no "event" field) must NOT be wiped.
		customData, _ := json.Marshal(map[string]any{
			"note":       "custom notify detail",
			"review_url": "http://100.64.2.9:8642/inbox",
			"bad_review": "http://100.64.2.9:8642/tap/YWJjZGVmZ2hpamtsbW5vcA.0123456789abcdef0123456789abcdef0123456789ab",
		})
		if _, err := eventLogAppend(qmpEvent{
			Kind:     "notify.custom",
			At:       now,
			Audience: []string{qmpKindCoordinator},
			Subject:  qmpSubject{Bead: "task-custom"},
			Data:     customData,
			Text:     "custom notify",
		}); err != nil {
			t.Fatalf("eventLogAppend notify.custom: %v", err)
		}

		// decision.opened review_url allowlist vs bad tap review_url.
		decData, _ := json.Marshal(map[string]any{
			"review_url": "http://100.64.2.9:8642/inbox",
			"rev":        1,
		})
		if _, err := eventLogAppend(qmpEvent{
			Kind:     qmpEventDecisionOpened,
			At:       now.Add(time.Second),
			Audience: []string{qmpKindDesk},
			Subject:  qmpSubject{Bead: "task-dec", Decision: "dec-0123456789ab"},
			Data:     decData,
			Text:     "decision opened",
		}); err != nil {
			t.Fatalf("eventLogAppend decision.opened: %v", err)
		}

		rawLog, err := os.ReadFile(eventLogPath())
		if err != nil {
			t.Fatal(err)
		}
		feed, err := loadNotifyFeed()
		if err != nil {
			t.Fatal(err)
		}
		feedBytes, _ := json.Marshal(feed)
		for _, forbidden := range []string{"/tap/", "YWJjZGVmZ2hpamtsbW5vcA", "sk_live_1234567890abcdef"} {
			if strings.Contains(string(rawLog), forbidden) {
				t.Errorf("events/log.jsonl leaked %q:\n%s", forbidden, rawLog)
			}
			if strings.Contains(string(feedBytes), forbidden) {
				t.Errorf("loadNotifyFeed leaked %q:\n%s", forbidden, feedBytes)
			}
		}
		if !strings.Contains(string(rawLog), `"note":"custom notify detail"`) {
			t.Fatalf("notify.custom payload was unexpectedly wiped:\n%s", rawLog)
		}
		if !strings.Contains(string(rawLog), `"review_url":"http://100.64.2.9:8642/inbox"`) {
			t.Fatalf("valid /inbox review_url was unexpectedly stripped:\n%s", rawLog)
		}
	})

	t.Run("ReadOnly FromLatest wait freezes exact observed high-water and wakes on next event", func(t *testing.T) {
		setupEventLogTestEnv(t)
		scope := CursorScope{
			PrincipalID: "device:handheld-1",
			Projection:  "device",
			StreamKind:  cursorStreamEvents,
			Sort:        "seq_asc",
		}
		doneCh := make(chan struct {
			page ScopedEventPage
			to   bool
			err  error
		}, 1)
		go func() {
			p, to, err := waitEventLogScoped(context.Background(), ScopedEventPollRequest{
				Scope:      scope,
				FromLatest: true,
				ReadOnly:   true,
			}, 2*time.Second, nil)
			doneCh <- struct {
				page ScopedEventPage
				to   bool
				err  error
			}{p, to, err}
		}()
		time.Sleep(35 * time.Millisecond)
		if _, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: time.Now().UTC(),
			Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-ro"}, Text: "ro-wake",
		}); err != nil {
			t.Fatal(err)
		}
		res := <-doneCh
		if res.err != nil || res.to || len(res.page.Events) != 1 || res.page.Events[0].Text != "ro-wake" {
			t.Fatalf("ReadOnly FromLatest wait = %+v (to=%v err=%v)", res.page, res.to, res.err)
		}
	})

	t.Run("filtered poll advances next_since and next_cursor to LatestSeq when has_more is false", func(t *testing.T) {
		setupEventLogTestEnv(t)
		now := time.Date(2027, 4, 3, 8, 0, 0, 0, time.UTC)
		// Event 1 matches; events 2..5 do not match.
		_, _ = eventLogAppend(qmpEvent{Kind: qmpEventLeaseAcquired, At: now, Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-f"}, Text: "match-1"})
		for i := 0; i < 4; i++ {
			_, _ = eventLogAppend(qmpEvent{Kind: qmpEventSignalSet, At: now.Add(time.Duration(i+1) * time.Second), Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-f"}, Text: "other"})
		}
		resp, err := pollEventLog(EventPollRequest{Since: 0, Limit: 10, Filter: EventFilter{Kinds: []string{qmpEventLeaseAcquired}}})
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Events) != 1 || resp.HasMore || resp.LatestSeq != 5 || resp.NextSince != 5 {
			t.Fatalf("filtered !hasMore poll = %+v, want next_since=5 latest_seq=5", resp)
		}
		// With limit=1 and a second match at seq 6, has_more is true and next_since stays at 1.
		_, _ = eventLogAppend(qmpEvent{Kind: qmpEventLeaseAcquired, At: now.Add(10 * time.Second), Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-f"}, Text: "match-2"})
		respMore, err := pollEventLog(EventPollRequest{Since: 0, Limit: 1, Filter: EventFilter{Kinds: []string{qmpEventLeaseAcquired}}})
		if err != nil {
			t.Fatal(err)
		}
		if len(respMore.Events) != 1 || !respMore.HasMore || respMore.NextSince != 1 {
			t.Fatalf("filtered hasMore poll = %+v, want next_since=1 has_more=true", respMore)
		}
		// Scoped filtered poll advances encrypted cursor pos to 6 when !hasMore.
		scope := CursorScope{PrincipalID: "local:cli", Projection: "full", StreamKind: cursorStreamEvents, Sort: "seq_asc"}
		sp, err := pollEventLogScoped(ScopedEventPollRequest{
			Scope:  scope,
			Filter: EventFilter{Kinds: []string{qmpEventLeaseAcquired}},
			Limit:  10,
			Now:    now.Add(20 * time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		key, err := loadEventCursorKey()
		if err != nil {
			t.Fatal(err)
		}
		boundsSnap, err := readEventLogBounds()
		if err != nil {
			t.Fatal(err)
		}
		scopeCheck := scope
		scopeCheck.FilterHash = (EventFilter{Kinds: []string{qmpEventLeaseAcquired}}).filterHash()
		payload, err := openEventCursor(key, sp.NextCursor, scopeCheck, EventCursorBounds{
			Lineage: boundsSnap.Meta.Lineage, Epoch: boundsSnap.Meta.Epoch, FloorSeq: boundsSnap.FloorSeq, HighWater: boundsSnap.LatestSeq,
		}, now.Add(21*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if payload.LastPos != 6 {
			t.Fatalf("scoped filtered !hasMore cursor LastPos = %d, want 6", payload.LastPos)
		}
	})

	t.Run("crash recovery restores Meta.NotifyCount in readEventLogSnapshot", func(t *testing.T) {
		setupEventLogTestEnv(t)
		now := time.Date(2027, 4, 4, 8, 0, 0, 0, time.UTC)
		for i := 0; i < 3; i++ {
			env := sanitizeNotifyEnvelopeForFeed(NotifyEnvelope{
				Version: 1, Event: "pr_merged", At: now.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
				Title: "Merged", Body: fmt.Sprintf("task-%d merged", i),
			})
			if _, err := eventLogAppend(notifyEnvelopeToQMPEvent(env)); err != nil {
				t.Fatal(err)
			}
		}
		// Rewind meta.json to simulate crash after seq 1 before meta persisted seq 2..3.
		meta, _, err := readEventLogMeta()
		if err != nil {
			t.Fatal(err)
		}
		meta.LatestSeq = 1
		meta.NotifyCount = 1
		if err := writeEventLogMeta(meta); err != nil {
			t.Fatal(err)
		}
		snap, err := readEventLogSnapshot(0)
		if err != nil {
			t.Fatal(err)
		}
		if snap.LatestSeq != 3 || snap.Meta.NotifyCount != 3 {
			t.Fatalf("recovered snapshot latest=%d notify_count=%d, want 3/3", snap.LatestSeq, snap.Meta.NotifyCount)
		}
	})

	t.Run("cursor-less scoped wait survives 10m/short-TTL clock advance, returns 403 on grant expiry, and still catches floor eviction", func(t *testing.T) {
		setupEventLogTestEnv(t)
		origMaxBytes, origMaxArch := eventLogMaxFileBytes, eventLogMaxArchives
		t.Cleanup(func() {
			eventLogMaxFileBytes = origMaxBytes
			eventLogMaxArchives = origMaxArch
		})

		t0 := time.Date(2027, 4, 5, 9, 0, 0, 0, time.UTC)
		if _, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: t0,
			Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-cl"}, Text: "seed",
		}); err != nil {
			t.Fatal(err)
		}
		scope := CursorScope{PrincipalID: "local:cli", Projection: "full", StreamKind: cursorStreamEvents, Sort: "seq_asc"}

		// 1. Cursor-less wait where NowFn jumps +10m (past TTL=5s and cursorMaxTTL=10m)
		// MUST time out cleanly (timedOut=true, nil error) and mint a fresh NextCursor at t0+10m.
		var offset atomic.Int64
		go func() {
			time.Sleep(25 * time.Millisecond)
			offset.Store(int64(10 * time.Minute))
		}()
		page, timedOut, err := waitEventLogScoped(context.Background(), ScopedEventPollRequest{
			Scope:      scope,
			FromLatest: true,
			TTL:        5 * time.Second,
			NowFn:      func() time.Time { return t0.Add(time.Duration(offset.Load())) },
		}, 120*time.Millisecond, nil)
		if err != nil || !timedOut || !page.TimedOut || !strings.HasPrefix(page.NextCursor, cursorPrefix) {
			t.Fatalf("cursor-less 10m/short-TTL wait = %+v (timedOut=%v err=%v), want clean timeout with fresh NextCursor", page, timedOut, err)
		}
		if !page.AsOf.Equal(t0.Add(10 * time.Minute)) {
			t.Fatalf("timeout page.AsOf = %v, want %v", page.AsOf, t0.Add(10*time.Minute))
		}
		// Freshly minted NextCursor at t0+10m must be valid at t0+10m+1s.
		if _, err := pollEventLogScoped(ScopedEventPollRequest{
			Scope:  scope,
			Cursor: page.NextCursor,
			Now:    t0.Add(10*time.Minute + time.Second),
		}); err != nil {
			t.Fatalf("fresh NextCursor from timed-out cursor-less wait failed: %v", err)
		}

		// 2. Cursor-less CLI `events wait --scoped --timeout 10m` (simulated via advancing Now) exits 6, NOT 13.
		var cliOffset atomic.Int64
		cliEnv := eventsCmdEnv{
			Cfg: defaultConfig(),
			Now: func() time.Time { return t0.Add(time.Duration(cliOffset.Load())) },
			Ctx: context.Background(),
		}
		go func() {
			time.Sleep(25 * time.Millisecond)
			cliOffset.Store(int64(10 * time.Minute))
		}()
		var cliOut bytes.Buffer
		cliEnv.Stdout = &cliOut
		cliErr := eventsCmd(cliEnv, []string{"wait", "--scoped", "--timeout", "120ms", "--json"})
		assertEventLogExitCode(t, cliErr, delegationExitTimeout)

		// 3. Cursor-less wait whose GrantExpiresAt elapses mid-wait returns 403/14 not_authorized (NOT 410 cursor_expired).
		var grantOffset atomic.Int64
		go func() {
			time.Sleep(25 * time.Millisecond)
			grantOffset.Store(int64(3 * time.Minute))
		}()
		_, _, gerr := waitEventLogScoped(context.Background(), ScopedEventPollRequest{
			Scope:          scope,
			FromLatest:     true,
			GrantExpiresAt: t0.Add(2 * time.Minute),
			NowFn:          func() time.Time { return t0.Add(time.Duration(grantOffset.Load())) },
		}, 2*time.Second, nil)
		if qe, ok := asQMPError(gerr); !ok || qe.Code != qmpNotAuthorized || qe.HTTPStatus() != http.StatusForbidden {
			t.Fatalf("mid-wait grant expiry got %v, want 403 not_authorized", gerr)
		}

		// 4. Cursor-less wait still detects mid-wait retention-floor eviction -> 410 cursor_expired.
		eventLogMaxFileBytes = 512
		eventLogMaxArchives = 1
		evictScope := CursorScope{PrincipalID: "worker:task-cl", Bead: "task-cl", Projection: "worker", StreamKind: cursorStreamEvents, Sort: "seq_asc"}
		evictDone := make(chan struct{})
		evictStop := make(chan struct{})
		go func() {
			defer close(evictDone)
			time.Sleep(25 * time.Millisecond)
			for i := 0; i < 30; i++ {
				select {
				case <-evictStop:
					return
				default:
				}
				_, _ = eventLogAppend(qmpEvent{
					Kind: qmpEventSignalSet, At: t0.Add(time.Duration(i+1) * time.Second),
					Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-other"},
					Data: json.RawMessage(fmt.Sprintf(`{"pad":"%s"}`, strings.Repeat("p", 120))),
					Text: fmt.Sprintf("evict-%d", i),
				})
			}
		}()
		_, _, ferr := waitEventLogScoped(context.Background(), ScopedEventPollRequest{
			Scope:      evictScope,
			FromLatest: true,
			Now:        t0,
		}, 2*time.Second, nil)
		close(evictStop)
		<-evictDone
		if qe, ok := asQMPError(ferr); !ok || qe.Code != qmpCursorExpired || qe.Details["resnapshot_required"] != true {
			t.Fatalf("mid-wait retention floor eviction got %v, want 410 cursor_expired", ferr)
		}
	})

	t.Run("missing cursor.key heals on non-ReadOnly poll, ScopedEvent exposes internal eventSeq only, and meta tracks ActiveSize", func(t *testing.T) {
		setupEventLogTestEnv(t)
		now := time.Date(2027, 4, 6, 8, 0, 0, 0, time.UTC)
		ev, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: now,
			Audience: []string{qmpKindCoordinator}, Subject: qmpSubject{Bead: "task-heal"}, Text: "hello",
		})
		if err != nil {
			t.Fatal(err)
		}
		meta, hasMeta, err := readEventLogMeta()
		if err != nil || !hasMeta || meta.ActiveFirstSeq != 1 || meta.ActiveSize <= 0 {
			t.Fatalf("meta after append = %+v (has=%v err=%v), want ActiveFirstSeq=1 ActiveSize>0", meta, hasMeta, err)
		}
		// Remove cursor.key while meta.json remains present.
		if err := os.Remove(eventCursorKeyPath()); err != nil {
			t.Fatal(err)
		}
		scope := CursorScope{PrincipalID: "local:cli", Projection: "full", StreamKind: cursorStreamEvents, Sort: "seq_asc"}
		page, err := pollEventLogScoped(ScopedEventPollRequest{Scope: scope, Now: now})
		if err != nil {
			t.Fatalf("pollEventLogScoped healing cursor.key: %v", err)
		}
		if !strings.HasPrefix(page.NextCursor, cursorPrefix) || len(page.Events) != 1 || page.Events[0].eventSeq() != ev.Seq {
			t.Fatalf("healed page = %+v, want cur1.* and internal eventSeq=%d", page, ev.Seq)
		}
		raw, err := json.Marshal(page.Events[0])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"seq"`) {
			t.Fatalf("ScopedEvent JSON leaked unexported seq: %s", raw)
		}
	})
}

func TestV2AuthB_StageEG4cCursorContinuation42To43AndNegatives(t *testing.T) {
	setupEventLogTestEnv(t)

	// Offline synthetic test-vector key (never used in production).
	keyArr := sha256.Sum256([]byte("qm-v8-offline-synthetic-cursor-test-key-not-live"))
	key := keyArr[:]
	if gotHex := hex.EncodeToString(key); gotHex != "9ac57ecae86c8806528c228bd517876743584ebb8a179ea69e25cbc83fbcb012" {
		t.Fatalf("synthetic key hex = %s", gotHex)
	}

	const (
		g4cSinceCursor = "cur1.l9JytyD2yb6uWs4xKO9aV1eg9bKzAphJG_jC4VHnWvHDI4wxv2b23uX_ajgCnFUw8N0KxEl71qZO5qmFKnDDySMFXz5Duj5_cve9h7kEQAoMGBmXTPG9yafJX9TlJAcEnlMHz5r37Qscvl5Vvdo5iGb-ej9WlvWFoKP8aPsZZr8okL6de-Oty0lShmUaaZ_QsZ_k71RZ844rU5x8fFKwMP9LUc1L3nsrzl1gJ0wVhZpXLNIiFaZRmlbRzhrFISpphof2m_GTyxsG4f8CHVr66X9eymCDt-PPxjjbNnxs6_pvyyxgPFBzn0lnUqbzna14ZGZDH_-bZnyOxBY2C14cYMjZ0EAIybgIDBjkK_SrM9bl1fsMqTtp2eXM1pzrtLqgFPQE0MuWuNTtYHmH5FTdhm-dVMPc30KPWM-rvYztuZaBVNbbWipjor8elq0etK4-Zr21wZcHLp6_aJqaxRPfsUCtxhKIIQHn58u9MD2cUe-bG0kd"
		g4cNextCursor  = "cur1.Z4Dc4FjAMs1GXULolbKyEIjwgJ1thabziRSvN_pdKqp-Z9yORRzPYu-LSNcHClbCctbaGCEyEzjxf_dgD7vQT552J7e6emJSSha-8cYLR_hK_GTwWuvw30aTSE6bcaXclqA7-IoC538KzGhh0uwF1PH-r41Q1FG8amSWK2HnHR6HnRxZnHbBjQE2Py5vobhehd8-DmYVzroIVu7q_eD3y1zxTx6YdfX_eWBFc5W4HNdnSpu811al5-GvCbDH2ytW2oVRQzB0T7fuRJPwWsMgDsXCggkGhn2Rn35G95KNf-obgQP3xyYfqgpAtMrDy_8kT5kYpuAAd4mlOYpLcL7MDzAibWlTtT_8eyMkS7ArhMxXVnKLkOaDWwefNnk9p3Nc-aZ4pMUHY6ERKL4H-cz846-oYd61gCjyiIiuTg_xwHQ16yMLoj6etw3BHEmIoMGuGhQXfc5FzrgrwfN9wnSYA33LAeCGtqkfhrnyg-z2KDZJgcMG"
		g4cEvtPos      = "cur1.wZY6hIrtThl7YDKCTxbLs7JLTv_cX9-KUy8kKiFLpMdtU9UB71huNa81PIV91Q_QusiYkmtA_TCb3E2mr77yhtqpYSGHszXL1CCoxL5t8CDvYqtG5MCCvfMekTz16CrhifnfMXt1Krh8_ohO1FYC_lq4lyM42yO_GZpLYI_HhrDkcyWDSG7aqCEkWHYVipH3J-1FbhW4X-dZ9A70sF9YuJf4-u0utyfxSTjVsPRiS2A4liBFaUpmCO-0-nhdxYIxphfsIJsyWLFfgEYe3pafD83B5gxBTDq7DXOv0g1kvUu_ifAZwB55PVNbpIUHM6TJZ1PZp2kc_WgNzokazHaH3ykeucHBkNuWpTUCvMtQwqBaBiXw9JNwqzmiPm7s3F_RsJ3C_ObwUlPju2NXQl-mZVuoBBJMIaO25yeuOgfoEqzRv4uzP8CtU89deoG7-9FTr5GZYhK-8YwJw9IJMPSkMl6LXxlzruw8TrI_miEKjHiiKl-U"
		g1AsOfPos      = "cur1.us7bl8Yl0TNG-w_4wQRZ5J_JIgOFhGBgR2BI5Tboqgl7b5SPjB3MosTSGvjaCRg_vkCEJAXPSETaaoVSHJPOXlTOfqyLwSSRPTIGw_I8EMt8oKyfJRwioxDdFezaOTa0aq84uQQo_kBtMQdymPK0NghBUqpW_nvWvBrI88SK9Mcdru2PQze_0vfmwMN2DinK1h22HgfYQRGHJ5c9E7t3A7CJ_rb_oHBGgPR1UiFeMBfwr_CagNiNsV0EfmCoT4x0vpXqqr7pskM9SoCRNRT9xW3E2vCmWTCqbhlZDhT9sP3sS9IeLluTzDebgQUKPEaQw8qtQaDAtONnBy-RT50PxSWAdvHkaclvUD25Q4MMoK4L7Cw_vpFnluj6OEm15MHWbDQJiDRQDGG5bRBmKVmA2Ecm17mWChAtuDAQGS11EQR8UI3h_8zDg5-58JM-ac-R59aDatcU6IvUGaCdpn6NzCCpi3Aa3JJvBAL4jQT1NVKorcni2ZZQBhmWrnIlCKu0pURF3kfUfVJUnh9I"
		g2AsOfPos      = "cur1.lwbGhebRdv7YjXTH_FkoiG52sdbDa0li3x5cNvqQ6GPsmDVx53PSTVHKSKMzmV8dSUTlbk2m_MvNrWSRUQD6PtAaMpI_xVi2cUtbO3aFEMH_GXoV7iDomXRF1C9cD4bcQzXCepgVUV9wYONW_KSHfmS-EEMKMDAzyguFnB8BmfChFCOjmrW1wCX0L-C-qAQ9FwkLRbfJTp5ygW0h_ysmv2NYa0PKL4jqbhCcq8SRnqty72ZD199aZ-8yqYJerG2FoJquLsh1-EiU4F0pxHrcG6IgvAuzjohd179JKhazAfj3-ty7OU4ANuQhjmmPVCCkr7fnB3tNGHuOEWZplmXMVOpV-gbTqsUt-5wqCxH2gnLUU1qaOGoQtbCI7ysAfbYxGmpcYI855TP8xILE3E3cxIA-2y6xcJ7KgW8sX0tuTxA3dKEq6XNtqICYLSWGGJn_KLdJzzoIi32feS2yj4GqbiP2-MN1qNoM-sWfVWkukSMAB2aoMTZBzMeOKuu6adHt6bd7-BncfNjAfGhm"
	)

	// 1. All 5 frozen tokens satisfy single-period Stage E cur1.<base64url> syntax.
	for name, tok := range map[string]string{
		"G4c.since_cursor":       g4cSinceCursor,
		"G4c.next_cursor":        g4cNextCursor,
		"G4c.events[0].position": g4cEvtPos,
		"G1.as_of.position":      g1AsOfPos,
		"G2.as_of.position":      g2AsOfPos,
	} {
		if !stageECursorRE.MatchString(tok) || strings.Count(tok, ".") != 1 {
			t.Fatalf("frozen token %s failed single-period cur1.<base64url> check", name)
		}
	}

	g4cScope := CursorScope{
		PrincipalID:   "local:operator",
		RevocationGen: "rgen-1",
		Audience:      "",
		Bead:          "work-0142",
		Projection:    "minimal",
		StreamKind:    cursorStreamEvents,
		Sort:          "seq_asc",
		FilterHash:    EventFilter{Bead: "work-0142"}.filterHash(),
	}
	if g4cScope.FilterHash != "f86332a141feb147d4cce8dce4320079944367c86fb55c55070d4dff7a0f5a3d" {
		t.Fatalf("G4c FilterHash = %s", g4cScope.FilterHash)
	}
	if g4cScope.principalScopeHash() != "691e234963f4d2d6c5e5d35c50c0fd367648be08524e6ee1ef0b16cbda57e636" {
		t.Fatalf("G4c PSH = %s", g4cScope.principalScopeHash())
	}
	g4cBounds := EventCursorBounds{
		Lineage:   "inst-auth-0000000000000001",
		Epoch:     "ep-v2-1",
		FloorSeq:  1,
		HighWater: 42,
	}
	now42 := time.Date(2026, 12, 6, 2, 22, 0, 0, time.UTC)

	// Unmodified openEventCursor accepts G4c since/next/event tokens.
	pSince, err := openEventCursor(key, g4cSinceCursor, g4cScope, g4cBounds, now42)
	if err != nil || pSince.LastPos != 41 {
		t.Fatalf("openEventCursor(G4c.since_cursor) = (%+v, %v), want LastPos=41", pSince, err)
	}
	pNext, err := openEventCursor(key, g4cNextCursor, g4cScope, g4cBounds, now42)
	if err != nil || pNext.LastPos != 42 || pNext.LastKey != "evt-9f2a4c6e8b0d" {
		t.Fatalf("openEventCursor(G4c.next_cursor) = (%+v, %v), want LastPos=42 key=evt-9f2a4c6e8b0d", pNext, err)
	}
	pEvt, err := openEventCursor(key, g4cEvtPos, g4cScope, g4cBounds, now42)
	if err != nil || pEvt.LastPos != 42 || pEvt.LastKey != "evt-9f2a4c6e8b0d" {
		t.Fatalf("openEventCursor(G4c.events[0].position) = (%+v, %v), want LastPos=42", pEvt, err)
	}

	// Unmodified openEventCursor accepts G1 and G2 as_of.position tokens.
	runsScope := CursorScope{
		PrincipalID:   "local:operator",
		RevocationGen: "rgen-1",
		Bead:          "work-0142",
		Projection:    "full",
		StreamKind:    cursorStreamRuns,
		Sort:          "created_at_asc",
		FilterHash:    EventFilter{Bead: "work-0142"}.filterHash(),
	}
	runsBounds := EventCursorBounds{
		Lineage:   "inst-auth-0000000000000001",
		Epoch:     "ep-v2-1",
		FloorSeq:  1,
		HighWater: 100,
	}
	if _, err := openEventCursor(key, g1AsOfPos, runsScope, runsBounds, time.Date(2026, 12, 6, 10, 56, 0, 0, time.UTC)); err != nil {
		t.Fatalf("openEventCursor(G1.as_of.position): %v", err)
	}
	if _, err := openEventCursor(key, g2AsOfPos, runsScope, runsBounds, time.Date(2026, 12, 6, 10, 57, 0, 0, time.UTC)); err != nil {
		t.Fatalf("openEventCursor(G2.as_of.position): %v", err)
	}

	// 2. End-to-end pollEventLogScoped 42 -> 43 continuation with zero omissions and zero duplicates.
	if err := os.MkdirAll(eventsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(eventCursorKeyPath(), key, 0o600); err != nil {
		t.Fatal(err)
	}
	metaBytes, _ := json.Marshal(eventLogMeta{
		V:              qmpVersion,
		Lineage:        "inst-auth-0000000000000001",
		Epoch:          "ep-v2-1",
		ActiveFirstSeq: 1,
		FloorSeq:       1,
		LatestSeq:      42,
	})
	if err := os.WriteFile(eventLogMetaPath(), append(metaBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	for seq := int64(1); seq <= 41; seq++ {
		ev := qmpEvent{
			V:       qmpVersion,
			Seq:     seq,
			ID:      fmt.Sprintf("evt-%012x", seq),
			Kind:    qmpEventSignalSet,
			At:      now42.Add(-time.Duration(42-seq) * time.Second),
			Subject: qmpSubject{Bead: "work-0142"},
			Text:    fmt.Sprintf("prior-%d", seq),
		}
		line, _ := json.Marshal(ev)
		logBuf.Write(line)
		logBuf.WriteByte('\n')
	}
	ev42 := qmpEvent{
		V:    qmpVersion,
		Seq:  42,
		ID:   "evt-9f2a4c6e8b0d",
		Kind: qmpEventRunRefused,
		At:   now42,
		Subject: qmpSubject{
			Bead: "work-0142",
			Run:  "run-v-2baf65f1150fa4c1c8e05d9dd29438dcdfd1083d146fe509c9208eceaf1c37df",
		},
		Data: json.RawMessage(`{"refusal_code":"unsupported_authority","reason":"delegated_close_disabled","required_gate":"D1"}`),
	}
	line42, _ := json.Marshal(ev42)
	logBuf.Write(line42)
	logBuf.WriteByte('\n')
	if err := os.WriteFile(eventLogPath(), logBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	page42, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope:  g4cScope,
		Cursor: g4cSinceCursor,
		Key:    key,
		Now:    now42,
	})
	if err != nil {
		t.Fatalf("pollEventLogScoped(G4c.since_cursor): %v", err)
	}
	if len(page42.Events) != 1 || page42.Events[0].ID != "evt-9f2a4c6e8b0d" || page42.Events[0].Kind != qmpEventRunRefused || page42.Events[0].eventSeq() != 42 {
		t.Fatalf("page42 = %+v, want ONLY seq 42 evt-9f2a4c6e8b0d", page42)
	}

	// Append seq 43 and resume from frozen G4c.next_cursor -> ONLY seq 43 returned.
	ev43, err := eventLogAppend(qmpEvent{
		Kind:    qmpEventSignalSet,
		At:      now42.Add(time.Second),
		Subject: qmpSubject{Bead: "work-0142"},
		Text:    "post-42-continuation",
	})
	if err != nil {
		t.Fatalf("append seq 43: %v", err)
	}
	if ev43.Seq != 43 {
		t.Fatalf("appended seq = %d, want 43", ev43.Seq)
	}
	page43, err := pollEventLogScoped(ScopedEventPollRequest{
		Scope:  g4cScope,
		Cursor: g4cNextCursor,
		Key:    key,
		Now:    now42.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("pollEventLogScoped(G4c.next_cursor): %v", err)
	}
	if len(page43.Events) != 1 || page43.Events[0].eventSeq() != 43 || page43.Events[0].Text != "post-42-continuation" {
		t.Fatalf("page43 = %+v, want ONLY seq 43", page43)
	}

	// 3. Exhaustive negative cases in exact Stage E security order.
	assertErr := func(name string, err error, wantCode qmpCode, wantStatus int, wantResnapshot bool) {
		t.Helper()
		qe, ok := asQMPError(err)
		if !ok || qe.Code != wantCode || qe.HTTPStatus() != wantStatus {
			t.Fatalf("%s: got %v, want %d %s", name, err, wantStatus, wantCode)
		}
		if wantResnapshot && qe.Details["resnapshot_required"] != true {
			t.Fatalf("%s: missing resnapshot_required=true in %+v", name, qe.Details)
		}
	}

	// Two-period cursor rejected with 400 cursor_invalid.
	_, err = openEventCursor(key, "cur1.authv2.abc", g4cScope, g4cBounds, now42)
	assertErr("two-period cursor", err, qmpCursorInvalid, http.StatusBadRequest, false)

	// 1-bit tamper rejected with 400 cursor_invalid.
	tampered := []byte(g4cSinceCursor)
	if tampered[len(tampered)-1] == 'A' {
		tampered[len(tampered)-1] = 'B'
	} else {
		tampered[len(tampered)-1] = 'A'
	}
	_, err = openEventCursor(key, string(tampered), g4cScope, g4cBounds, now42)
	assertErr("1-bit tampered cursor", err, qmpCursorInvalid, http.StatusBadRequest, false)

	// Foreign principal EVEN WHEN EXPIRED -> 403 not_authorized (zero cross-scope expiry oracle).
	foreignScope := g4cScope
	foreignScope.PrincipalID = "device:other-phone"
	_, err = openEventCursor(key, g4cSinceCursor, foreignScope, g4cBounds, pSince.ExpiresAt.Add(time.Hour))
	assertErr("foreign principal even when expired", err, qmpNotAuthorized, http.StatusForbidden, false)

	// Bumped revocation generation EVEN WHEN EXPIRED -> 403 not_authorized.
	revokedScope := g4cScope
	revokedScope.RevocationGen = "rgen-2"
	_, err = openEventCursor(key, g4cSinceCursor, revokedScope, g4cBounds, pSince.ExpiresAt.Add(time.Hour))
	assertErr("bumped revocation gen even when expired", err, qmpNotAuthorized, http.StatusForbidden, false)

	// Mismatched filter/sort/projection/stream -> 400 cursor_invalid.
	for name, mutate := range map[string]func(*CursorScope){
		"filter mismatch": func(s *CursorScope) {
			s.FilterHash = "0000000000000000000000000000000000000000000000000000000000000000"
		},
		"sort mismatch":       func(s *CursorScope) { s.Sort = "seq_desc" },
		"projection mismatch": func(s *CursorScope) { s.Projection = "full" },
		"stream mismatch":     func(s *CursorScope) { s.StreamKind = cursorStreamRuns },
	} {
		s := g4cScope
		mutate(&s)
		_, err = openEventCursor(key, g4cSinceCursor, s, g4cBounds, now42)
		assertErr(name, err, qmpCursorInvalid, http.StatusBadRequest, false)
	}

	// Exact equality now == exp -> 410 cursor_expired + resnapshot_required.
	_, err = openEventCursor(key, g4cSinceCursor, g4cScope, g4cBounds, pSince.ExpiresAt)
	assertErr("exact equality now == exp", err, qmpCursorExpired, http.StatusGone, true)

	// Retention floor eviction -> 410 cursor_expired + resnapshot_required.
	evictedBounds := g4cBounds
	evictedBounds.FloorSeq = 43
	evictedBounds.HighWater = 43
	_, err = openEventCursor(key, g4cSinceCursor, g4cScope, evictedBounds, now42)
	assertErr("retention floor eviction", err, qmpCursorExpired, http.StatusGone, true)

	// Wrong epoch / lineage -> 410 cursor_expired + resnapshot_required.
	badEpoch := g4cBounds
	badEpoch.Epoch = "ep-v2-2"
	_, err = openEventCursor(key, g4cSinceCursor, g4cScope, badEpoch, now42)
	assertErr("wrong epoch", err, qmpCursorExpired, http.StatusGone, true)

	badLineage := g4cBounds
	badLineage.Lineage = "inst-auth-9999999999999999"
	_, err = openEventCursor(key, g4cSinceCursor, g4cScope, badLineage, now42)
	assertErr("wrong lineage", err, qmpCursorExpired, http.StatusGone, true)
}

// TestEventLogCursorCodecMatchesStoreCodec proves cur1.* continuity across
// event store backends: a cursor sealed by this file's codec opens with the
// shared store codec (used by the Postgres backend) and vice versa, given the
// same events/cursor.key and lineage/epoch.
func TestEventLogCursorCodecMatchesStoreCodec(t *testing.T) {
	key := make([]byte, qmstore.CursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	scope := CursorScope{
		PrincipalID: "worker:task-7", RevocationGen: "g3", Audience: "worker", Bead: "task-7",
		Projection: "minimal", StreamKind: "events", Sort: "seq_asc", FilterHash: strings.Repeat("ab", 32),
	}
	sscope := qmstore.CursorScope{
		PrincipalID: scope.PrincipalID, RevocationGen: scope.RevocationGen, Audience: scope.Audience, Bead: scope.Bead,
		Projection: scope.Projection, StreamKind: scope.StreamKind, Sort: scope.Sort, FilterHash: scope.FilterHash,
	}
	bounds := EventCursorBounds{Lineage: "lin-0011223344556677", Epoch: "ep-8899aabbccddeeff", FloorSeq: 3, HighWater: 42}
	sbounds := qmstore.EventBounds{Lineage: bounds.Lineage, Epoch: bounds.Epoch, FloorSeq: bounds.FloorSeq, HighWater: bounds.HighWater}

	tok, _, err := sealEventCursor(key, scope, bounds, 17, "evt-000000000017", now, 0, time.Time{})
	if err != nil {
		t.Fatalf("sealEventCursor: %v", err)
	}
	p, err := qmstore.OpenEventCursor(key, tok, sscope, sbounds, now)
	if err != nil || p.LastPos != 17 || p.LastKey != "evt-000000000017" || p.SnapshotHighWater != 42 {
		t.Fatalf("store codec open of legacy token = %+v, %v", p, err)
	}

	stok, _, err := qmstore.SealEventCursor(key, sscope, sbounds, 23, "evt-000000000023", now, 0, time.Time{})
	if err != nil {
		t.Fatalf("store SealEventCursor: %v", err)
	}
	lp, err := openEventCursor(key, stok, scope, bounds, now)
	if err != nil || lp.LastPos != 23 || lp.LastKey != "evt-000000000023" {
		t.Fatalf("legacy codec open of store token = %+v, %v", lp, err)
	}

	// Scope binding survives the crossing: another principal is refused.
	other := sscope
	other.PrincipalID = "worker:task-8"
	if _, err := qmstore.OpenEventCursor(key, tok, other, sbounds, now); !errors.Is(err, qmstore.ErrUnauthorized) {
		t.Fatalf("foreign principal err = %v", err)
	}
	// An epoch bump (verified import) expires pre-cutover cursors cleanly.
	bumped := sbounds
	bumped.Epoch = "ep-0000000000000001"
	if _, err := qmstore.OpenEventCursor(key, tok, sscope, bumped, now); !errors.Is(err, qmstore.ErrCursorExpired) {
		t.Fatalf("epoch-bumped err = %v", err)
	}
}
