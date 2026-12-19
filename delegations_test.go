package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func delegationStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	return dir
}

func mustCreateDelegation(t *testing.T, req DelegationRequest) Delegation {
	t.Helper()
	d, err := CreateDelegation(req, time.Time{})
	if err != nil {
		t.Fatalf("CreateDelegation(%+v): %v", req, err)
	}
	return d
}

func TestCreateDelegationPersistsSpecAndQueuedEvent(t *testing.T) {
	delegationStateDir(t)
	now := time.Date(2026, 12, 3, 15, 4, 5, 0, time.UTC)
	d, err := CreateDelegation(DelegationRequest{Goal: "  Land the release PRs  ", Task: "b-1", CreatedBy: "desk"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !delegationIDRE.MatchString(d.ID) || d.State != DelegationQueued || d.Terminal || d.Deduped {
		t.Fatalf("new delegation = %+v", d)
	}
	if d.Goal != "Land the release PRs" || d.Task != "b-1" || d.CreatedBy != "desk" || !d.CreatedAt.Equal(now) {
		t.Fatalf("spec fields not normalized: %+v", d)
	}
	for _, p := range []string{delegationSpecPath(d.ID), delegationEventsPath(d.ID)} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v, want 0600", filepath.Base(p), fi.Mode().Perm())
		}
	}
	if fi, err := os.Stat(delegationDir(d.ID)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("delegation dir mode = %v, %v; want 0700", fi.Mode().Perm(), err)
	}
	spec, err := readDelegationSpec(d.ID)
	if err != nil || spec.Goal != d.Goal || spec.Version != delegationSchemaVersion {
		t.Fatalf("spec.json = %+v, %v", spec, err)
	}
	events, err := readDelegationEvents(d.ID)
	if err != nil || len(events) != 1 || events[0].State != DelegationQueued || !events[0].At.Equal(now) {
		t.Fatalf("events.jsonl = %+v, %v", events, err)
	}
	got, err := GetDelegation(d.ID)
	if err != nil || got.ID != d.ID || got.State != DelegationQueued {
		t.Fatalf("GetDelegation = %+v, %v", got, err)
	}
	if mustCreateDelegation(t, DelegationRequest{Goal: "x"}).CreatedBy != "desk" {
		t.Error("created_by should default to desk")
	}
}

func TestCreateDelegationValidates(t *testing.T) {
	delegationStateDir(t)
	cases := map[string]DelegationRequest{
		"empty goal":   {Goal: "   "},
		"long goal":    {Goal: strings.Repeat("g", delegationMaxGoalRunes+1)},
		"bad task":     {Goal: "x", Task: "bad task"},
		"bad key":      {Goal: "x", Key: "../escape"},
		"dotdot key":   {Goal: "x", Key: "a..b"},
		"nul in goal":  {Goal: "a\x00b"},
		"long creator": {Goal: "x", CreatedBy: strings.Repeat("c", delegationMaxByRunes+1)},
	}
	for name, req := range cases {
		if _, err := CreateDelegation(req, time.Time{}); !errors.Is(err, errDelegation) {
			t.Errorf("%s: err = %v, want errDelegation", name, err)
		}
	}
	if _, err := os.Stat(delegationsDir()); err == nil {
		entries, _ := os.ReadDir(delegationsDir())
		for _, e := range entries {
			if delegationIDRE.MatchString(e.Name()) {
				t.Errorf("rejected request left %s behind", e.Name())
			}
		}
	}
	if _, err := GetDelegation("../../etc"); !errors.Is(err, errDelegation) {
		t.Errorf("GetDelegation(traversal) = %v, want errDelegation", err)
	}
	if _, err := GetDelegation("dlg-000000000000"); !errors.Is(err, errDelegationNotFound) {
		t.Errorf("GetDelegation(missing) = %v, want errDelegationNotFound", err)
	}
}

func TestCreateDelegationIdempotencyKey(t *testing.T) {
	delegationStateDir(t)
	first := mustCreateDelegation(t, DelegationRequest{Key: "req-1", Goal: "ship it", Task: "b-1"})
	again := mustCreateDelegation(t, DelegationRequest{Key: "req-1", Goal: "ship it", Task: "b-1"})
	if again.ID != first.ID || !again.Deduped || first.Deduped {
		t.Fatalf("repeat = %+v, first = %+v; want the same delegation, deduped", again, first)
	}
	if _, err := CreateDelegation(DelegationRequest{Key: "req-1", Goal: "something else", Task: "b-1"}, time.Time{}); !errors.Is(err, errDelegationKeyConflict) {
		t.Fatalf("same key, different goal: err = %v, want errDelegationKeyConflict", err)
	}
	if _, err := CreateDelegation(DelegationRequest{Key: "req-1", Goal: "ship it", Task: "b-2"}, time.Time{}); !errors.Is(err, errDelegationKeyConflict) {
		t.Fatalf("same key, different task: err = %v, want errDelegationKeyConflict", err)
	}
	other := mustCreateDelegation(t, DelegationRequest{Goal: "ship it", Task: "b-1"})
	if other.ID == first.ID {
		t.Fatal("a keyless request must create a new delegation")
	}
	// A finished delegation still dedupes its key, reporting how it ended.
	if _, err := ReplyDelegation(first.ID, DelegationReply{State: DelegationDone, Summary: "shipped"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	done := mustCreateDelegation(t, DelegationRequest{Key: "req-1", Goal: "ship it", Task: "b-1"})
	if done.ID != first.ID || done.State != DelegationDone || !done.Deduped {
		t.Fatalf("after reply = %+v", done)
	}
	all, err := ListDelegations()
	if err != nil || len(all) != 2 {
		t.Fatalf("ListDelegations = %d, %v; want 2", len(all), err)
	}
}

func TestCreateDelegationConcurrentKeyCreatesOne(t *testing.T) {
	delegationStateDir(t)
	const n = 24
	type result struct {
		d   Delegation
		err error
	}
	results := make(chan result, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			d, err := CreateDelegation(DelegationRequest{Key: "race", Goal: "one goal"}, time.Time{})
			results <- result{d, err}
		}()
	}
	close(start)
	fresh := 0
	var id string
	for range n {
		r := <-results
		if r.err != nil {
			t.Fatalf("caller: %v", r.err)
		}
		if id == "" {
			id = r.d.ID
		}
		if r.d.ID != id {
			t.Fatalf("callers got %s and %s", r.d.ID, id)
		}
		if !r.d.Deduped {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatalf("%d callers created the delegation, want exactly 1", fresh)
	}
	all, _ := ListDelegations()
	if len(all) != 1 {
		t.Fatalf("store holds %d delegations, want 1", len(all))
	}
}

func TestCreateDelegationCompletesCrashedKeyBinding(t *testing.T) {
	delegationStateDir(t)
	digest, err := delegationRequestDigest("recover me", "")
	if err != nil {
		t.Fatal(err)
	}
	// A crash after the key record but before spec.json.
	if err := bindDelegationKey("crashy", "dlg-abcdefabcdef", digest, time.Now()); err != nil {
		t.Fatal(err)
	}
	d := mustCreateDelegation(t, DelegationRequest{Key: "crashy", Goal: "recover me"})
	if d.ID != "dlg-abcdefabcdef" || d.Deduped || d.State != DelegationQueued {
		t.Fatalf("recovered = %+v; want the bound id, freshly queued", d)
	}
	again := mustCreateDelegation(t, DelegationRequest{Key: "crashy", Goal: "recover me"})
	if again.ID != d.ID || !again.Deduped {
		t.Fatalf("repeat after recovery = %+v", again)
	}
	// A crash after spec.json but before the queued event still reads queued.
	spec := DelegationSpec{Version: delegationSchemaVersion, ID: "dlg-111111111111", Goal: "half written", CreatedBy: "desk", CreatedAt: time.Now().UTC()}
	if err := ensurePrivateDir(delegationDir(spec.ID)); err != nil {
		t.Fatal(err)
	}
	b, _ := canonicalJSON(spec)
	if err := writeAtomicPrivate(delegationSpecPath(spec.ID), b); err != nil {
		t.Fatal(err)
	}
	half, err := GetDelegation(spec.ID)
	if err != nil || half.State != DelegationQueued || half.Terminal {
		t.Fatalf("half-written delegation = %+v, %v", half, err)
	}
}

func TestTransitionDelegation(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "triage the review queue"})
	steps := []struct{ state, summary string }{
		{DelegationRunning, "picked up"},
		{DelegationParked, "needs a merge decision on b-9"},
		{DelegationRunning, "answered; continuing"},
	}
	for _, s := range steps {
		got, err := TransitionDelegation(d.ID, s.state, s.summary, "coordinator", time.Time{})
		if err != nil {
			t.Fatalf("-> %s: %v", s.state, err)
		}
		if got.State != s.state || got.Summary != s.summary || got.Terminal {
			t.Fatalf("-> %s = %+v", s.state, got)
		}
	}
	before, _ := readDelegationEvents(d.ID)
	if _, err := TransitionDelegation(d.ID, DelegationRunning, "", "coordinator", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(d.ID, DelegationRunning, "answered; continuing", "coordinator", time.Time{}); err != nil {
		t.Fatal(err)
	}
	after, _ := readDelegationEvents(d.ID)
	if len(after) != len(before) {
		t.Fatalf("a repeated transition appended %d events", len(after)-len(before))
	}
	progress, err := TransitionDelegation(d.ID, DelegationRunning, "half the PRs merged", "coordinator", time.Time{})
	if err != nil || progress.Summary != "half the PRs merged" {
		t.Fatalf("progress summary = %+v, %v", progress, err)
	}
	for _, bad := range []string{DelegationQueued, DelegationDone, DelegationBlocked, DelegationNeedsTJ, "canceled", "waiting_human", "bogus"} {
		if _, err := TransitionDelegation(d.ID, bad, "", "x", time.Time{}); !errors.Is(err, errDelegation) {
			t.Errorf("-> %s: err = %v, want errDelegation", bad, err)
		}
	}
	canceled, err := CancelDelegation(d.ID, "desk changed its mind", "desk", time.Time{})
	if err != nil || canceled.State != DelegationBlocked || !canceled.Canceled || !canceled.Terminal || canceled.FinishedAt == nil || canceled.Summary != "desk changed its mind" {
		t.Fatalf("cancel = %+v, %v", canceled, err)
	}
	if again, err := CancelDelegation(d.ID, "", "desk", time.Time{}); err != nil || !again.Canceled {
		t.Fatalf("cancel again = %+v, %v; want a no-op", again, err)
	}
	if _, err := TransitionDelegation(d.ID, DelegationRunning, "", "coordinator", time.Time{}); !errors.Is(err, errDelegationTerminal) {
		t.Fatalf("running after cancel: err = %v, want errDelegationTerminal", err)
	}
	for _, st := range []string{DelegationDone, DelegationBlocked} {
		if _, err := ReplyDelegation(d.ID, DelegationReply{State: st, Summary: "x"}, time.Time{}, nil); !errors.Is(err, errDelegationTerminal) {
			t.Fatalf("reply %s after cancel: err = %v, want errDelegationTerminal", st, err)
		}
	}
	done := mustCreateDelegation(t, DelegationRequest{Goal: "already finished"})
	if _, err := ReplyDelegation(done.ID, DelegationReply{State: DelegationDone, Summary: "ok"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := CancelDelegation(done.ID, "", "desk", time.Time{}); !errors.Is(err, errDelegationTerminal) {
		t.Fatalf("cancel after done: err = %v, want errDelegationTerminal", err)
	}
	if _, err := TransitionDelegation("dlg-999999999999", DelegationRunning, "", "x", time.Time{}); !errors.Is(err, errDelegationNotFound) {
		t.Fatalf("missing delegation: err = %v", err)
	}
}

func TestTransitionDelegationIf(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "claim me once"})
	got, changed, err := TransitionDelegationIf(d.ID, DelegationQueued, DelegationRunning, "claimed", "exec", time.Time{})
	if err != nil || !changed || got.State != DelegationRunning {
		t.Fatalf("claim from queued = %+v, %v, %v", got, changed, err)
	}
	if _, err := TransitionDelegation(d.ID, DelegationParked, "asked on the task", "pi", time.Time{}); err != nil {
		t.Fatal(err)
	}
	// A late claim finds it parked and leaves it there.
	got, changed, err = TransitionDelegationIf(d.ID, DelegationQueued, DelegationRunning, "late claim", "exec", time.Time{})
	if err != nil || changed || got.State != DelegationParked {
		t.Fatalf("late claim = %+v, %v, %v; want parked untouched", got, changed, err)
	}
	if _, err := CancelDelegation(d.ID, "", "desk", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := TransitionDelegationIf(d.ID, DelegationQueued, DelegationRunning, "", "exec", time.Time{}); err != nil || changed {
		t.Fatalf("claim of a canceled delegation: %v, %v; want a quiet no-op", changed, err)
	}
	if _, _, err := TransitionDelegationIf(d.ID, "waiting_human", DelegationRunning, "", "exec", time.Time{}); !errors.Is(err, errDelegation) {
		t.Fatalf("unknown from state: %v", err)
	}
}

func TestDelegationStatesUseTheJobVocabulary(t *testing.T) {
	for _, st := range []string{DelegationQueued, DelegationRunning, DelegationParked, DelegationDone, DelegationBlocked, DelegationNeedsTJ} {
		if !validDelegationState(st) {
			t.Errorf("%s is not a delegation state", st)
		}
	}
	want := []string{JobStateQueued, JobStateRunning, JobStateParked, JobStateDone, JobStateBlocked, JobStateNeedsTJ}
	got := []string{DelegationQueued, DelegationRunning, DelegationParked, DelegationDone, DelegationBlocked, DelegationNeedsTJ}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("delegation states %v, job states %v", got, want)
	}
	for _, st := range []string{"waiting_human", "failed", "canceled"} {
		if validDelegationState(st) {
			t.Errorf("%s is outside the shared vocabulary", st)
		}
	}
	if !delegationTerminal(DelegationNeedsTJ) || delegationTerminal(DelegationParked) {
		t.Fatal("needs_tj ends a delegation; parked doesn't")
	}
}

func TestReplyDelegationRunsTerminalHookOnce(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "merge the green PRs", Task: "b-1"})
	var calls []Delegation
	hook := func(got Delegation) error {
		calls = append(calls, got)
		return nil
	}
	reply := DelegationReply{State: DelegationDone, Summary: "merged two PRs", Tasks: []string{"b-1", " b-2 ", "b-1", ""}, By: "coordinator"}
	got, err := ReplyDelegation(d.ID, reply, time.Time{}, hook)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != DelegationDone || !got.Terminal || !got.Notified || got.Deduped || strings.Join(got.Tasks, ",") != "b-1,b-2" {
		t.Fatalf("reply = %+v", got)
	}
	if len(calls) != 1 || calls[0].State != DelegationDone || calls[0].Summary != "merged two PRs" || calls[0].Notified {
		t.Fatalf("hook calls = %+v; want one with the finished delegation", calls)
	}
	again, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "a different retelling"}, time.Time{}, hook)
	if err != nil || !again.Deduped || again.Summary != "merged two PRs" || len(calls) != 1 {
		t.Fatalf("repeat reply = %+v, %v, hook calls %d; want deduped, first outcome kept, no second hook", again, err, len(calls))
	}
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationBlocked, Summary: "x"}, time.Time{}, hook); !errors.Is(err, errDelegationTerminal) {
		t.Fatalf("contradicting reply: err = %v, want errDelegationTerminal", err)
	}
	for _, bad := range []DelegationReply{
		{State: DelegationRunning, Summary: "x"},
		{State: DelegationDone},
		{State: DelegationDone, Summary: "x", Tasks: []string{"no spaces allowed"}},
		{State: DelegationDone, Summary: strings.Repeat("s", delegationMaxTextRunes+1)},
	} {
		if _, err := ReplyDelegation(d.ID, bad, time.Time{}, hook); !errors.Is(err, errDelegation) {
			t.Errorf("reply %+v: err = %v, want errDelegation", bad, err)
		}
	}
}

func TestReplyDelegationRetriesFailedHook(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "close the stale tasks"})
	fail := true
	calls := 0
	hook := func(Delegation) error {
		calls++
		if fail {
			return errors.New("desk events unavailable")
		}
		return nil
	}
	reply := DelegationReply{State: DelegationBlocked, Summary: "bd was down", Error: "exit 1"}
	got, err := ReplyDelegation(d.ID, reply, time.Time{}, hook)
	if err == nil || !strings.Contains(err.Error(), "desk events unavailable") {
		t.Fatalf("err = %v, want the hook's error", err)
	}
	if got.State != DelegationBlocked || !got.Terminal || got.Notified || got.Error != "exit 1" {
		t.Fatalf("after failed hook = %+v; want failed, terminal, not notified", got)
	}
	if read, _ := GetDelegation(d.ID); read.State != DelegationBlocked || read.Notified {
		t.Fatalf("stored = %+v", read)
	}
	// Without a hook a retry records nothing new and leaves it unnotified.
	if again, err := ReplyDelegation(d.ID, reply, time.Time{}, nil); err != nil || again.Notified || !again.Deduped {
		t.Fatalf("hookless retry = %+v, %v", again, err)
	}
	fail = false
	got, err = ReplyDelegation(d.ID, reply, time.Time{}, hook)
	if err != nil || !got.Notified || !got.Deduped || calls != 2 {
		t.Fatalf("retry = %+v, %v, calls %d; want notified on the second hook call", got, err, calls)
	}
	if _, err := ReplyDelegation(d.ID, reply, time.Time{}, hook); err != nil || calls != 2 {
		t.Fatalf("after notified: err %v, calls %d; want no further hook call", err, calls)
	}
}

func TestReplyDelegationHookSeesConcurrentRepliesOnce(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "race the replies"})
	var mu sync.Mutex
	calls := 0
	hook := func(Delegation) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "done"}, time.Time{}, hook)
		}()
	}
	wg.Wait()
	if calls != 1 {
		t.Fatalf("terminal hook ran %d times, want 1", calls)
	}
	events, _ := readDelegationEvents(d.ID)
	terminal := 0
	for _, e := range events {
		if delegationTerminal(e.State) {
			terminal++
		}
	}
	if terminal != 1 {
		t.Fatalf("%d terminal events recorded, want 1", terminal)
	}
}

func TestDelegationEventsSurviveATornLine(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "survive a crash mid-append"})
	// A crash or full disk left half a record with no newline.
	f, err := os.OpenFile(delegationEventsPath(d.ID), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"at":"2026-12-03T00:00:00Z","state":"runn`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	calls := 0
	hook := func(got Delegation) error {
		calls++
		if !got.Terminal {
			t.Errorf("hook saw a non-terminal delegation: %+v", got)
		}
		return nil
	}
	got, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "done anyway"}, time.Time{}, hook)
	if err != nil || got.State != DelegationDone || !got.Notified || calls != 1 {
		t.Fatalf("reply after a torn line = %+v, %v, hook calls %d", got, err, calls)
	}
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "again"}, time.Time{}, hook); err != nil || calls != 1 {
		t.Fatalf("repeat reply: %v, hook calls %d; want no second call", err, calls)
	}
}

func TestDelegationKeysDifferingInCaseStayDistinct(t *testing.T) {
	delegationStateDir(t)
	upper := mustCreateDelegation(t, DelegationRequest{Key: "Deploy-1", Goal: "same goal"})
	lower := mustCreateDelegation(t, DelegationRequest{Key: "deploy-1", Goal: "same goal"})
	if upper.ID == lower.ID || lower.Deduped {
		t.Fatalf("keys differing in case shared %s", upper.ID)
	}
	other := mustCreateDelegation(t, DelegationRequest{Key: "DEPLOY-1", Goal: "another goal"})
	if other.ID == upper.ID || other.ID == lower.ID {
		t.Fatal("a third case variant collided")
	}
}

func TestWaitDelegation(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "wait for me"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	got, err := WaitDelegation(ctx, d.ID, 5*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || got.State != DelegationQueued {
		t.Fatalf("wait on an open delegation = %+v, %v; want the queued state and the deadline", got, err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = TransitionDelegation(d.ID, DelegationRunning, "", "coordinator", time.Time{})
		time.Sleep(20 * time.Millisecond)
		_, _ = ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "finished"}, time.Time{}, nil)
	}()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	got, err = WaitDelegation(ctx2, d.ID, 5*time.Millisecond)
	if err != nil || got.State != DelegationDone || got.Summary != "finished" {
		t.Fatalf("wait = %+v, %v", got, err)
	}
	if _, err := WaitDelegation(context.Background(), "dlg-000000000000", 0); !errors.Is(err, errDelegationNotFound) {
		t.Fatalf("wait on a missing delegation = %v", err)
	}
}

func TestListDelegationsNewestFirstAndActive(t *testing.T) {
	delegationStateDir(t)
	base := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	var ids []string
	for i := range 3 {
		d, err := CreateDelegation(DelegationRequest{Goal: "goal " + string(rune('a'+i))}, base.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	if _, err := ReplyDelegation(ids[1], DelegationReply{State: DelegationNeedsTJ, Summary: "which release?"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	// Junk in the store is skipped, never fatal.
	if err := os.MkdirAll(filepath.Join(delegationsDir(), "dlg-ffffffffffff"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(delegationsDir(), "dlg-ffffffffffff", "spec.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	all, err := ListDelegations()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].ID != ids[2] || all[1].ID != ids[1] || all[2].ID != ids[0] {
		t.Fatalf("ListDelegations order = %v; want newest first %v", delegationIDs(all), []string{ids[2], ids[1], ids[0]})
	}
	active, err := ActiveDelegations()
	if err != nil || len(active) != 2 || active[0].ID != ids[2] || active[1].ID != ids[0] {
		t.Fatalf("ActiveDelegations = %v, %v", delegationIDs(active), err)
	}
}

func TestFoldDelegationIgnoresTransitionsAfterTerminal(t *testing.T) {
	spec := DelegationSpec{ID: "dlg-aaaaaaaaaaaa", Goal: "g", CreatedAt: time.Unix(0, 0).UTC()}
	t0 := time.Unix(100, 0).UTC()
	d := foldDelegation(spec, []DelegationEvent{
		{At: t0, State: DelegationQueued},
		{At: t0.Add(time.Second), State: DelegationRunning, Summary: "go"},
		{At: t0.Add(2 * time.Second), State: DelegationDone, Summary: "done", Tasks: []string{"b-1"}},
		{At: t0.Add(3 * time.Second), Notified: true},
		{At: t0.Add(4 * time.Second), State: DelegationRunning, Summary: "reopened?"},
	})
	if d.State != DelegationDone || !d.Terminal || !d.Notified || d.Summary != "done" || !d.UpdatedAt.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("fold = %+v", d)
	}
	early := foldDelegation(spec, []DelegationEvent{{At: t0, Notified: true}, {At: t0, State: DelegationRunning}})
	if early.Notified {
		t.Fatal("a notified marker before any terminal state must not count")
	}
}

func delegationIDs(ds []Delegation) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.ID
	}
	return out
}

func TestDelegationDeadlinePersistenceAndWaitSidecar(t *testing.T) {
	delegationStateDir(t)
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)

	// Without Deadline, spec.json omits the field completely for prior-binary compatibility.
	plain, err := CreateDelegation(DelegationRequest{Goal: "plain delegation", Task: "task-1"}, now)
	if err != nil {
		t.Fatal(err)
	}
	specBytes, err := os.ReadFile(delegationSpecPath(plain.ID))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(specBytes), `"deadline"`) {
		t.Fatalf("nil deadline should be omitted from spec.json: %s", string(specBytes))
	}

	// With Deadline, spec.json stores it in UTC and GetDelegation folds it back.
	dl := now.Add(35 * time.Minute).In(time.FixedZone("EST", -5*3600))
	withDL, err := CreateDelegation(DelegationRequest{Goal: "deadlined delegation", Task: "task-2", Deadline: &dl}, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := GetDelegation(withDL.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Deadline == nil || !got.Deadline.Equal(dl.UTC()) || got.Deadline.Location() != time.UTC {
		t.Fatalf("got.Deadline = %v, want %v UTC", got.Deadline, dl.UTC())
	}

	// Live WaitDelegation publishes a temporary wait sidecar while waiting and cleans it up on return.
	ctxLong, cancelLong := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelLong()
	ctxShort, cancelShort := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShort()

	doneLong := make(chan error, 1)
	go func() {
		_, err := WaitDelegation(ctxLong, plain.ID, 5*time.Millisecond)
		doneLong <- err
	}()
	doneShort := make(chan error, 1)
	go func() {
		_, err := WaitDelegation(ctxShort, plain.ID, 5*time.Millisecond)
		doneShort <- err
	}()

	shortDeadline, _ := ctxShort.Deadline()
	longDeadline, _ := ctxLong.Deadline()

	// Wait until both concurrent waiters are registered and verify the earliest deadline wins.
	var seenShort bool
	for range 200 {
		if entries, err := os.ReadDir(delegationWaitsDir(plain.ID)); err == nil && len(entries) == 2 {
			st, ok := readDelegationWait(plain.ID, time.Now())
			if ok && st.Deadline.Equal(shortDeadline.UTC()) {
				seenShort = true
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !seenShort {
		t.Fatalf("expected concurrent waiters to surface earliest wait deadline %v", shortDeadline)
	}

	// Canceling the shorter waiter leaves the longer waiter's deadline intact.
	cancelShort()
	if err := <-doneShort; !errors.Is(err, context.Canceled) {
		t.Fatalf("short waiter err = %v, want context.Canceled", err)
	}
	stAfterShort, ok := readDelegationWait(plain.ID, time.Now())
	if !ok || !stAfterShort.Deadline.Equal(longDeadline.UTC()) {
		t.Fatalf("after short waiter exited: readDelegationWait = (%+v, %v), want %v", stAfterShort, ok, longDeadline.UTC())
	}

	// Finishing the delegation exits the remaining waiter and removes its wait sidecar.
	if _, err := ReplyDelegation(plain.ID, DelegationReply{State: DelegationDone, Summary: "completed"}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-doneLong; err != nil {
		t.Fatalf("long waiter err = %v, want nil", err)
	}
	if _, ok := readDelegationWait(plain.ID, time.Now()); ok {
		t.Fatalf("wait sidecar remained after all waiters exited")
	}
	if entries, err := os.ReadDir(delegationWaitsDir(plain.ID)); err != nil || len(entries) != 0 {
		t.Fatalf("waits dir entries after all waiters exited = %v, err = %v; want empty", entries, err)
	}
}

func TestDelegationWaitExpiredSidecarIgnoredAndConcurrentCleanupsSafe(t *testing.T) {
	delegationStateDir(t)
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)

	plain, err := CreateDelegation(DelegationRequest{Goal: "plain", Task: "task-1"}, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	futureDL := now.Add(30 * time.Minute)
	withFutureDL, err := CreateDelegation(DelegationRequest{Goal: "future deadline", Task: "task-2", Deadline: &futureDL}, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pastDL := now.Add(-5 * time.Minute)
	withPastDL, err := CreateDelegation(DelegationRequest{Goal: "past deadline", Task: "task-3", Deadline: &pastDL}, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an orphaned sidecar left behind by a SIGKILL'd --wait process.
	expiredAt := now.Add(-10 * time.Minute)
	orphanJSON := `{"deadline":"` + expiredAt.Format(time.RFC3339Nano) + `","nonce":"deadbeef01"}` + "\n"
	for _, id := range []string{plain.ID, withFutureDL.ID} {
		path := filepath.Join(delegationWaitsDir(id), "deadbeef01.json")
		if err := writeAtomicPrivate(path, []byte(orphanJSON)); err != nil {
			t.Fatal(err)
		}
	}

	// Expired wait sidecars are ignored by readDelegationWait and never shadow live waiters or persisted deadlines.
	if st, ok := readDelegationWait(plain.ID, now); ok {
		t.Fatalf("readDelegationWait returned expired sidecar: %+v", st)
	}
	if dl, src, ok := delegationEffectiveDeadline(plain, &delegationWaitState{Deadline: expiredAt}, now); ok {
		t.Fatalf("expired wait sidecar produced deadline (%v, %s) without persisted deadline", dl, src)
	}
	if dl, src, ok := delegationEffectiveDeadline(withFutureDL, &delegationWaitState{Deadline: expiredAt}, now); !ok || src != "deadline" || !dl.Equal(futureDL) {
		t.Fatalf("expired wait sidecar shadowed persisted deadline: got (%v, %s, %v), want (%v, deadline, true)", dl, src, ok, futureDL)
	}
	// Persisted spec deadlines in the past continue reporting expired.
	if dl, src, ok := delegationEffectiveDeadline(withPastDL, nil, now); !ok || src != "deadline" || !dl.Equal(pastDL) {
		t.Fatalf("past persisted deadline = (%v, %s, %v), want (%v, deadline, true)", dl, src, ok, pastDL)
	}

	// Registering a subsequent live waiter succeeds and is returned despite the orphaned sidecar.
	liveDeadline := now.Add(8 * time.Minute)
	cleanupLive := registerDelegationWait(plain.ID, liveDeadline)
	defer cleanupLive()
	st, ok := readDelegationWait(plain.ID, now)
	if !ok || !st.Deadline.Equal(liveDeadline) {
		t.Fatalf("live waiter shadowed by orphan: got (%+v, %v), want %v", st, ok, liveDeadline)
	}

	// Concurrent register/unregister churn must never remove the waits/ directory under an active waiter.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 25 {
				c := registerDelegationWait(plain.ID, now.Add(time.Duration(20+i+j)*time.Minute))
				c()
			}
		}(i)
	}
	wg.Wait()
	stAfter, ok := readDelegationWait(plain.ID, now)
	if !ok || !stAfter.Deadline.Equal(liveDeadline) {
		t.Fatalf("concurrent churn dropped live waiter: got (%+v, %v), want %v", stAfter, ok, liveDeadline)
	}
}

func TestDelegationWaitTTLSweepLegacy(t *testing.T) {
	delegationStateDir(t)
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	ttl := 15 * time.Minute
	cutoff := now.Add(-ttl)

	// Input validation parity.
	if _, err := sweepStaleDelegationWaits(now, -time.Second, 10); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("negative ttl = %v, want ErrInvalidInput", err)
	}
	if _, err := sweepStaleDelegationWaits(now, ttl, -1); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("negative limit = %v, want ErrInvalidInput", err)
	}
	if _, err := sweepStaleDelegationWaits(now, ttl, postgres.MaxDelegationWaitSweepLimit+1); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("oversized limit = %v, want ErrInvalidInput", err)
	}

	// Empty state dir succeeds without creating delegations/.
	if n, err := sweepStaleDelegationWaits(now, ttl, 10); err != nil || n != 0 {
		t.Fatalf("empty legacy sweep = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := os.Stat(delegationsDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("empty legacy sweep created delegations dir: err=%v", err)
	}

	openDlg, err := CreateDelegation(DelegationRequest{Goal: "open legacy", Task: "task-1"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	termOld, err := CreateDelegation(DelegationRequest{Goal: "done long ago", Task: "task-2"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(termOld.ID, DelegationReply{State: DelegationDone, Summary: "done"}, cutoff.Add(-time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	termNew, err := CreateDelegation(DelegationRequest{Goal: "done just now", Task: "task-3"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(termNew.ID, DelegationReply{State: DelegationDone, Summary: "done"}, now.Add(-time.Minute), nil); err != nil {
		t.Fatal(err)
	}

	writeWait := func(id, name, body string, mtime time.Time) string {
		t.Helper()
		p := filepath.Join(delegationWaitsDir(id), name)
		if err := writeAtomicPrivate(p, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if !mtime.IsZero() {
			if err := os.Chtimes(p, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	waitJSON := func(dl time.Time, nonce string) string {
		return fmt.Sprintf(`{"deadline":%q,"nonce":%q}`+"\n", dl.UTC().Format(time.RFC3339Nano), nonce)
	}

	staleFiles := []string{
		writeWait(openDlg.ID, "a001.json", waitJSON(cutoff.Add(-time.Minute), "a001"), now.Add(-2*time.Hour)),
		writeWait(openDlg.ID, "a002.json", waitJSON(cutoff, "a002"), now.Add(-90*time.Minute)),
		writeWait(openDlg.ID, "a003.json", "{corrupt", cutoff.Add(-time.Minute)),
		writeWait(termOld.ID, "a004.json", waitJSON(now.Add(24*time.Hour), "a004"), now.Add(-2*time.Hour)),
	}
	keepFiles := []string{
		writeWait(openDlg.ID, "k001.json", waitJSON(now.Add(10*time.Minute), "k001"), now.Add(-2*time.Hour)),
		writeWait(openDlg.ID, "k002.json", waitJSON(cutoff.Add(time.Second), "k002"), now.Add(-time.Hour)),
		writeWait(openDlg.ID, "k003.json", "{fresh-corrupt", now.Add(-time.Minute)),
		writeWait(termNew.ID, "k004.json", waitJSON(now.Add(24*time.Hour), "k004"), now.Add(-time.Hour)),
	}

	// Bounded batch sweep (limit 2 -> 2, 2, then 0 idempotent).
	if n, err := sweepStaleDelegationWaits(now, ttl, 2); err != nil || n != 2 {
		t.Fatalf("legacy sweep pass 1 = (%d, %v), want (2, nil)", n, err)
	}
	if n, err := sweepStaleDelegationWaits(now, ttl, 2); err != nil || n != 2 {
		t.Fatalf("legacy sweep pass 2 = (%d, %v), want (2, nil)", n, err)
	}
	if n, err := sweepStaleDelegationWaits(now, ttl, 2); err != nil || n != 0 {
		t.Fatalf("legacy sweep rerun = (%d, %v), want (0, nil)", n, err)
	}

	for _, p := range staleFiles {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stale legacy wait file %s survived sweep: err=%v", p, err)
		}
	}
	for _, p := range keepFiles {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("live/in-grace legacy wait file %s wrongly swept: %v", p, err)
		}
	}
	// waits/ directories remain in place even when emptied.
	if fi, err := os.Stat(delegationWaitsDir(termOld.ID)); err != nil || !fi.IsDir() {
		t.Fatalf("waits dir removed by sweep: fi=%v err=%v", fi, err)
	}

	// Opportunistic sweep via loadDelegationWaits cleans a newly stale sidecar while preserving live waits.
	oppTime := now.Add(5 * time.Minute)
	oppStale := writeWait(openDlg.ID, "opp01.json", waitJSON(oppTime.Add(-delegationWaitSweepTTL-time.Minute), "opp01"), oppTime.Add(-time.Hour))
	waits := loadDelegationWaits([]Delegation{openDlg}, oppTime)
	if st, ok := waits[openDlg.ID]; !ok || !st.Deadline.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("loadDelegationWaits = %+v, want live wait %v", waits, now.Add(10*time.Minute))
	}
	if _, err := os.Stat(oppStale); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("opportunistic loadDelegationWaits did not sweep %s: err=%v", oppStale, err)
	}

	// Concurrent legacy sweep + registerDelegationWait churn under -race preserves live waits.
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 10 {
				c := registerDelegationWait(openDlg.ID, now.Add(time.Duration(20+i+j)*time.Minute))
				_, _ = sweepStaleDelegationWaits(now, ttl, 4)
				c()
			}
		}(i)
	}
	wg.Wait()
	if st, ok := readDelegationWait(openDlg.ID, now); !ok || !st.Deadline.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("live wait lost during concurrent legacy sweep: got (%+v, %v)", st, ok)
	}
}

func TestDelegationWaitTTLSweepPostgres(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-dlg-wait-ttl"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	t.Cleanup(adminDB.Close)

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	tasksDir := filepath.Join(fx.root, "legacy-beads")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")

	cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q
operator = "alice"

[store]
backend = "postgres"
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, fx.root, tasksDir, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	ttl := postgres.DefaultDelegationWaitSweepTTL
	cutoff := now.Add(-ttl)

	openDlg, err := CreateDelegation(DelegationRequest{Goal: "postgres open wait", CreatedBy: "desk"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("CreateDelegation(open): %v", err)
	}
	termOld, err := CreateDelegation(DelegationRequest{Goal: "postgres finished old", CreatedBy: "desk"}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("CreateDelegation(termOld): %v", err)
	}
	if _, err := ReplyDelegation(termOld.ID, DelegationReply{State: DelegationDone, Summary: "finished"}, cutoff.Add(-2*time.Minute), nil); err != nil {
		t.Fatalf("ReplyDelegation(termOld): %v", err)
	}

	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = (%v, %v, %v)", rt, ok, err)
	}

	putRaw := func(family, key, objID, state string, payload []byte, createdAt time.Time) {
		t.Helper()
		if err := rt.runs.PutIdempotencyKey(ctx, store.IdempotencyKeyRecord{
			V:             store.ProtocolVersion,
			Family:        family,
			Key:           key,
			RequestDigest: sha256Hex(payload),
			ID:            objID,
			State:         state,
			Result:        json.RawMessage(payload),
			CreatedAt:     createdAt,
		}); err != nil {
			t.Fatalf("PutIdempotencyKey(%s/%s): %v", family, key, err)
		}
	}
	waitBytes := func(dl time.Time, nonce string) []byte {
		b, _ := json.Marshal(delegationWaitState{Deadline: dl.UTC(), Nonce: nonce})
		return b
	}

	// Seed a stale crashed-waiter row BEFORE registerDelegationWait so we also
	// prove registerDelegationWait triggers an opportunistic sweep on live deadlines.
	putRaw(postgres.DelegationWaitIdempotencyFamily, openDlg.ID+":crash-reg", openDlg.ID, store.IdempotencyKeyPending, waitBytes(cutoff.Add(-10*time.Minute), "crash-reg"), now.Add(-2*time.Hour))

	// Register a live waiter through registerDelegationWait; its opportunistic
	// sweep clears crash-reg while preserving the newly registered live wait.
	liveDeadline := now.Add(10 * time.Minute)
	cleanupLive := registerDelegationWait(openDlg.ID, liveDeadline)
	defer cleanupLive()
	if rec, err := rt.runs.GetIdempotencyKey(ctx, postgres.DelegationWaitIdempotencyFamily, openDlg.ID+":crash-reg"); err != nil || rec != nil {
		t.Fatalf("registerDelegationWait opportunistic sweep left stale row behind: rec=%+v err=%v", rec, err)
	}

	// Seed additional crashed-waiter stale pending rows + a non-wait lease row
	// directly in qm_core.idempotency_keys to exercise bounded batch sweeps.
	putRaw(postgres.DelegationWaitIdempotencyFamily, openDlg.ID+":crash1", openDlg.ID, store.IdempotencyKeyPending, waitBytes(cutoff.Add(-5*time.Minute), "crash1"), now.Add(-2*time.Hour))
	putRaw(postgres.DelegationWaitIdempotencyFamily, openDlg.ID+":crash2", openDlg.ID, store.IdempotencyKeyPending, waitBytes(cutoff.Add(-time.Minute), "crash2"), now.Add(-90*time.Minute))
	putRaw(postgres.DelegationWaitIdempotencyFamily, termOld.ID+":crash3", termOld.ID, store.IdempotencyKeyPending, waitBytes(now.Add(12*time.Hour), "crash3"), now.Add(-2*time.Hour))
	putRaw("lease", "keep-lease-1", "ls-1", store.IdempotencyKeyPending, []byte(`{"ok":true}`), now.Add(-24*time.Hour))

	// Zero legacy delegation files touched under Postgres.
	if _, err := os.Stat(filepath.Join(fx.stateDir, "delegations")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Postgres wait registration touched local delegations dir: err=%v", err)
	}

	// Bounded sweep via delegations.go drains 3 stale rows in batches of 2 -> 2, 1, 0.
	if n, err := sweepStaleDelegationWaits(now, ttl, 2); err != nil || n != 2 {
		t.Fatalf("pg sweep pass 1 = (%d, %v), want (2, nil)", n, err)
	}
	if n, err := sweepStaleDelegationWaits(now, ttl, 2); err != nil || n != 1 {
		t.Fatalf("pg sweep pass 2 = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := sweepStaleDelegationWaits(now, ttl, 2); err != nil || n != 0 {
		t.Fatalf("pg sweep rerun = (%d, %v), want (0, nil)", n, err)
	}

	// Live wait and non-wait lease row remain intact.
	st, active := readDelegationWait(openDlg.ID, now)
	if !active || !st.Deadline.Equal(liveDeadline) {
		t.Fatalf("live wait after sweep = (%+v, %v), want %v", st, active, liveDeadline)
	}
	if rec, err := rt.runs.GetIdempotencyKey(ctx, "lease", "keep-lease-1"); err != nil || rec == nil {
		t.Fatalf("lease idempotency key missing after sweep: rec=%+v err=%v", rec, err)
	}

	// Opportunistic sweep via readDelegationWait cleans a newly stale crashed waiter
	// once the clock advances past the throttle interval while preserving live waits.
	oppNow := now.Add(3 * time.Minute)
	putRaw(postgres.DelegationWaitIdempotencyFamily, openDlg.ID+":crash-opp", openDlg.ID, store.IdempotencyKeyPending, waitBytes(oppNow.Add(-ttl-time.Minute), "crash-opp"), oppNow.Add(-time.Hour))
	st, active = readDelegationWait(openDlg.ID, oppNow)
	if !active || !st.Deadline.Equal(liveDeadline) {
		t.Fatalf("readDelegationWait with opportunistic sweep = (%+v, %v), want %v", st, active, liveDeadline)
	}
	if rec, err := rt.runs.GetIdempotencyKey(ctx, postgres.DelegationWaitIdempotencyFamily, openDlg.ID+":crash-opp"); err != nil || rec != nil {
		t.Fatalf("opportunistic sweep left stale row behind: rec=%+v err=%v", rec, err)
	}

	// Opportunistic sweep via loadDelegationWaits cleans a stale row on a terminal
	// delegation even though ds only includes open delegations.
	loadNow := oppNow.Add(3 * time.Minute)
	putRaw(postgres.DelegationWaitIdempotencyFamily, termOld.ID+":crash-load", termOld.ID, store.IdempotencyKeyPending, waitBytes(loadNow.Add(12*time.Hour), "crash-load"), loadNow.Add(-time.Hour))
	loaded := loadDelegationWaits([]Delegation{openDlg}, loadNow)
	if st, ok := loaded[openDlg.ID]; !ok || !st.Deadline.Equal(liveDeadline) {
		t.Fatalf("loadDelegationWaits = %+v, want live wait %v", loaded, liveDeadline)
	}
	if rec, err := rt.runs.GetIdempotencyKey(ctx, postgres.DelegationWaitIdempotencyFamily, termOld.ID+":crash-load"); err != nil || rec != nil {
		t.Fatalf("loadDelegationWaits opportunistic sweep left terminal stale row: rec=%+v err=%v", rec, err)
	}

	// Clean up live waiter and verify zero pending delegation-wait rows remain.
	cleanupLive()
	var pendingCount int
	if err := adminDB.Pool().QueryRow(ctx, `
		SELECT count(*) FROM qm_core.idempotency_keys
		WHERE family = $1 AND state = 'pending'
	`, postgres.DelegationWaitIdempotencyFamily).Scan(&pendingCount); err != nil {
		t.Fatalf("count pending delegation waits: %v", err)
	}
	if pendingCount != 0 {
		t.Fatalf("pending delegation-wait rows remaining = %d, want 0", pendingCount)
	}

	// Fail closed when Postgres stops: never fall back to local files.
	closeRuntimeStores()
	fx.stopPG()
	if _, err := sweepStaleDelegationWaits(now, ttl, 10); err == nil {
		t.Fatalf("expected fail-closed error sweeping waits while Postgres is stopped")
	}
}
