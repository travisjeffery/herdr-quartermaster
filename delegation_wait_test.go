package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// replyOnceWaiting finishes delegation id as Layer 2 would, but only once a
// wait on it is blocking (it publishes its deadline), and sends when.
func replyOnceWaiting(t *testing.T, id string, r DelegationReply) <-chan time.Time {
	t.Helper()
	at := make(chan time.Time, 1)
	go func() {
		for give := time.Now().Add(10 * time.Second); time.Now().Before(give); time.Sleep(5 * time.Millisecond) {
			if _, ok := readDelegationWait(id, time.Now()); ok {
				break
			}
		}
		if _, err := ReplyDelegation(id, r, time.Time{}, nil); err != nil {
			t.Errorf("reply %s: %v", id, err)
		}
		at <- time.Now()
	}()
	return at
}

func waitExitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, not an exit status", err)
	}
	return ee.code
}

// `desk ask --wait` is one call: it blocks while Layer 2 works and returns
// the reply, at the live poll cadence, within well under two seconds of it.
func TestDeskAskWaitReturnsOnReply(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	var replied <-chan time.Time
	f := &fakeCoordinatorEnv{execAlive: true}
	f.onEnqueue = func(d Delegation) {
		replied = replyOnceWaiting(t, d.ID, DelegationReply{State: DelegationDone, Summary: "shipped the thing", Tasks: []string{"b-1"}})
	}
	cli := f.cli()
	cli.poll = delegationDefaultPoll
	var out bytes.Buffer
	err := deskSubCmd(rpcDelegatedConfig(), cli, []string{"ask", "ship the thing", "--wait"}, &out)
	returned := time.Now()
	if err != nil {
		t.Fatalf("desk ask --wait: %v\n%s", err, out.String())
	}
	if lag := returned.Sub(<-replied); lag > 2*time.Second {
		t.Fatalf("returned %s after the reply; want under 2s", lag)
	}
	id := f.enqueued[0]
	for _, want := range []string{"delegated " + id, "waiting up to 1m40s", id + " done", "done: shipped the thing [tasks b-1]"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("out lacks %q:\n%s", want, out.String())
		}
	}
	if _, ok := readDelegationWait(id, time.Now()); ok {
		t.Error("the wait left its deadline published")
	}
}

// With no reply the wait ends at its timeout with exit 6 and the current
// state, and `desk wait` on the same delegation, by id or by key, waits
// again.
func TestDeskWaitResumesAfterTimeout(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{execAlive: true}
	var out bytes.Buffer
	err := deskSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "slow work", "--key", "slow-1", "--wait", "50ms"}, &out)
	if code := waitExitCode(t, err); code != delegationExitTimeout {
		t.Fatalf("exit %d (%v), want %d", code, err, delegationExitTimeout)
	}
	id := f.enqueued[0]
	if d, gerr := GetDelegation(id); gerr != nil || d.Goal != "slow work" {
		t.Fatalf("delegation %+v, %v: --wait 50ms belongs to the flag, not the goal", d, gerr)
	}
	if !strings.Contains(out.String(), id+" queued ") || !strings.Contains(err.Error(), "`quartermaster desk wait "+id+"` waits again") {
		t.Fatalf("timeout: out %q, err %v", out.String(), err)
	}

	// desk wait times out the same way.
	out.Reset()
	err = deskWaitCmd(f.cli(), []string{id, "--timeout", "30ms"}, &out)
	if code := waitExitCode(t, err); code != delegationExitTimeout || !strings.Contains(out.String(), id+" queued ") {
		t.Fatalf("desk wait: exit %d (%v), out %q", code, err, out.String())
	}

	// A reply while desk wait blocks ends it.
	replied := replyOnceWaiting(t, id, DelegationReply{State: DelegationBlocked, Summary: "no access to the bucket", Error: "403"})
	out.Reset()
	err = deskWaitCmd(f.cli(), []string{id, "--timeout", "30s"}, &out)
	<-replied
	if code := waitExitCode(t, err); code != delegationExitBlocked || !strings.Contains(out.String(), "blocked: no access to the bucket") {
		t.Fatalf("desk wait: exit %d (%v), out %q", code, err, out.String())
	}

	// By key, a finished delegation returns at once; --json is the record.
	out.Reset()
	err = deskWaitCmd(f.cli(), []string{"--key", "slow-1", "--json"}, &out)
	if code := waitExitCode(t, err); code != delegationExitBlocked {
		t.Fatalf("desk wait --key: exit %d (%v)", code, err)
	}
	var doc struct {
		Delegation Delegation `json:"delegation"`
		TimedOut   bool       `json:"timed_out"`
	}
	if jerr := json.Unmarshal(out.Bytes(), &doc); jerr != nil || doc.Delegation.ID != id || doc.Delegation.State != DelegationBlocked ||
		doc.Delegation.Error != "403" || doc.TimedOut || doc.Delegation.Events != nil {
		t.Fatalf("desk wait --json = %+v, %v\n%s", doc, jerr, out.String())
	}
}

// Parked waits on the operator, so a wait ends there (exit 7) with what it
// waits on; a canceled delegation exits 5.
func TestDeskWaitParkedAndCanceled(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{}
	parked := mustCreateDelegation(t, DelegationRequest{Goal: "pick a region"})
	if _, err := TransitionDelegation(parked.ID, DelegationParked, "which region, us-east-1 or eu-west-1?", "coordinator", time.Time{}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := deskWaitCmd(f.cli(), []string{parked.ID}, &out)
	if code := waitExitCode(t, err); code != delegationExitParked || !strings.Contains(out.String(), parked.ID+" parked ") ||
		!strings.Contains(out.String(), "which region, us-east-1 or eu-west-1?") {
		t.Fatalf("parked: exit %d (%v), out %q", code, err, out.String())
	}

	canceled := mustCreateDelegation(t, DelegationRequest{Goal: "never mind"})
	if _, err := CancelDelegation(canceled.ID, "dropped", "desk", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if code := waitExitCode(t, deskWaitCmd(f.cli(), []string{canceled.ID}, io.Discard)); code != delegationExitCanceled {
		t.Fatalf("canceled: exit %d", code)
	}
}

func TestDeskWaitRefusals(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{}
	d := mustCreateDelegation(t, DelegationRequest{Goal: "x", Key: "k-1"})
	for _, args := range [][]string{{}, {d.ID, "--key", "k-1"}, {d.ID, d.ID}} {
		if err := deskWaitCmd(f.cli(), args, io.Discard); err == nil || err.Error() != deskWaitUsage {
			t.Errorf("desk wait %q: %v, want usage", args, err)
		}
	}
	if err := deskWaitCmd(f.cli(), []string{d.ID, "--timeout", "0s"}, io.Discard); err == nil || !strings.Contains(err.Error(), "positive") {
		t.Errorf("--timeout 0s: %v", err)
	}
	for _, args := range [][]string{{"dlg-000000000000"}, {"--key", "no-such-key"}} {
		if err := deskWaitCmd(f.cli(), args, io.Discard); !errors.Is(err, errDelegationNotFound) {
			t.Errorf("desk wait %q: %v, want not found", args, err)
		}
	}
	if _, ok := lookupSubcommand(cmdParentDesk, []string{"wait"}); !ok {
		t.Error("desk wait is not registered")
	}
}

// --wait takes an optional duration, as --wait=D or --wait D; with --timeout
// too it is refused rather than one silently winning.
func TestAskWaitFlagForms(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{[]string{"goal", "--wait", "90s", "--key", "k"}, []string{"goal", "--wait=90s", "--key", "k"}},
		{[]string{"goal", "-wait", "2m"}, []string{"goal", "-wait=2m"}},
		{[]string{"--wait", "now", "please"}, []string{"--wait", "now", "please"}},
		{[]string{"goal", "--wait"}, []string{"goal", "--wait"}},
		{[]string{"--", "--wait", "5s"}, []string{"--", "--wait", "5s"}},
	} {
		if got := joinWaitDuration(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("joinWaitDuration(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeCoordinatorEnv{execAlive: true}
	err := deskSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "x", "--wait=1s", "--timeout", "2s"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--wait=D or --wait --timeout D") || len(f.enqueued) != 0 {
		t.Fatalf("--wait=1s --timeout 2s: %v, enqueued %v", err, f.enqueued)
	}
	if err := deskSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "x", "--wait=soon"}, io.Discard); err == nil || !strings.Contains(err.Error(), "a duration such as 90s") {
		t.Fatalf("--wait=soon: %v", err)
	}
	// --json carries Layer 2 and timed_out.
	var out bytes.Buffer
	err = deskSubCmd(rpcDelegatedConfig(), f.cli(), []string{"ask", "x", "--wait=20ms", "--json"}, &out)
	var doc map[string]json.RawMessage
	if code := waitExitCode(t, err); code != delegationExitTimeout || json.Unmarshal(out.Bytes(), &doc) != nil ||
		string(doc["timed_out"]) != "true" || doc["layer2"] == nil || doc["delegation"] == nil {
		t.Fatalf("ask --wait=20ms --json: exit %d (%v)\n%s", code, err, out.String())
	}
}
