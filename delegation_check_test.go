package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDelegationCheckDeps answers bead and PR reads from maps and records
// which PRs were read.
type fakeDelegationCheckDeps struct {
	mu    sync.Mutex
	beads map[string]Bead
	prs   map[string]PR
	read  []string
}

func (f *fakeDelegationCheckDeps) deps(waiting bool) delegationCheckDeps {
	return delegationCheckDeps{
		bead: func(id string) (Bead, error) {
			b, ok := f.beads[id]
			if !ok {
				return Bead{}, errors.New("no issues found matching " + id)
			}
			return b, nil
		},
		pr: func(u string) (PR, error) {
			f.mu.Lock()
			f.read = append(f.read, u)
			f.mu.Unlock()
			pr, ok := f.prs[u]
			if !ok {
				return PR{}, errors.New("gh pr view: not found")
			}
			return pr, nil
		},
		resultWaiting: func(Delegation) bool { return waiting },
		now:           func() time.Time { return t0 },
	}
}

// A check reads each named bead once, then the PRs the typed result, the
// summary and the beads' latest notes name, once each, and says how to
// acknowledge a waiting result; what it can't read it reports.
func TestCheckDelegationReadsBeadsPRsAndAck(t *testing.T) {
	const (
		typed  = "https://github.com/o/r/pull/1"
		linked = "https://github.com/o/r/pull/2"
		noted  = "https://github.com/o/r/pull/3"
		older  = "https://github.com/o/r/pull/9"
	)
	f := &fakeDelegationCheckDeps{
		beads: map[string]Bead{
			"b-1": {ID: "b-1", Title: "Ship the thing", Status: StatusClosed, Notes: "PR: " + older + "\nPR: " + noted},
			"b-2": {ID: "b-2", Title: "Follow up", Status: StatusInProgress, Notes: "PR: " + typed},
		},
		prs: map[string]PR{
			typed: {URL: typed, State: "MERGED", HeadSHA: "0123456789abcdef", MergedAt: t0.Add(-3 * time.Minute)},
			noted: {URL: noted, State: "OPEN", IsDraft: true, ReviewDecision: "REVIEW_REQUIRED", Checks: []Check{
				{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
				{Name: "lint", Status: "COMPLETED", Conclusion: "FAILURE"},
				{Name: "build", Status: "IN_PROGRESS"},
			}},
		},
	}
	d := Delegation{ID: "dlg-1", State: DelegationDone, Terminal: true, Bead: "b-1", Beads: []string{"b-1", "b-2", "b-gone"},
		Summary: "merged " + typed + " and opened " + linked + "/files",
		Result:  &RunResult{Changes: []RunChange{{Kind: "PR", URL: typed, Source: "asserted"}, {Kind: "deploy", URL: "https://deploy.example/1"}}},
	}
	c := checkDelegation(d, f.deps(true))
	if got := []string{c.Beads[0].ID, c.Beads[1].ID, c.Beads[2].ID}; len(c.Beads) != 3 || !slices.Equal(got, []string{"b-1", "b-2", "b-gone"}) {
		t.Fatalf("beads = %+v", c.Beads)
	}
	if c.Beads[0].Status != StatusClosed || c.Beads[0].Title != "Ship the thing" || !strings.Contains(c.Beads[2].Error, "no issues found") {
		t.Errorf("beads = %+v", c.Beads)
	}
	var urls []string
	for _, pc := range c.PRs {
		urls = append(urls, pc.URL)
	}
	if want := []string{typed, linked, noted}; !slices.Equal(urls, want) {
		t.Errorf("PRs %v, want %v (typed, then the summary's, then each bead's latest noted; the deploy and older notes skipped)", urls, want)
	}
	slices.Sort(f.read)
	if want := []string{typed, linked, noted}; !slices.Equal(f.read, want) {
		t.Errorf("read %v, want each PR once", f.read)
	}
	if c.PRs[0].State != "MERGED" || c.PRs[0].Head != "0123456789ab" || c.PRs[1].Error == "" ||
		c.PRs[2].Checks != "1 passing, 1 failing (lint), 1 pending" || !c.PRs[2].Draft || c.PRs[2].Review != "REVIEW_REQUIRED" {
		t.Errorf("PRs = %+v", c.PRs)
	}
	if c.Ack != "quartermaster desk ack dlg-1" {
		t.Errorf("ack = %q", c.Ack)
	}

	var out bytes.Buffer
	if err := writeDelegationCheck(&out, c, t0); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  check: bead b-1 closed · Ship the thing\n",
		"  check: bead b-gone unreadable: no issues found matching b-gone\n",
		"  check: pr " + typed + " merged 3m ago · head 0123456789ab\n",
		"  check: pr " + linked + " unreadable: gh pr view: not found\n",
		"  check: pr " + noted + " open draft · review review_required · checks 1 passing, 1 failing (lint), 1 pending\n",
		"  ack: quartermaster desk ack dlg-1 (once you have told the operator)\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("check text lacks %q:\n%s", want, out.String())
		}
	}

	// Nothing waiting: no ack. A delegation naming nothing reads nothing.
	if c := checkDelegation(Delegation{ID: "dlg-2", State: DelegationDone, Terminal: true, Summary: "answered the question"}, f.deps(false)); c.Ack != "" || len(c.Beads) != 0 || len(c.PRs) != 0 {
		t.Errorf("empty check = %+v", c)
	}
}

// A check reads at most delegationCheckBeadsMax beads and
// delegationCheckPRsMax PRs, and says how many beads it left.
func TestCheckDelegationBounds(t *testing.T) {
	f := &fakeDelegationCheckDeps{beads: map[string]Bead{}, prs: map[string]PR{}}
	d := Delegation{ID: "dlg-3", State: DelegationDone, Terminal: true}
	for i := range delegationCheckBeadsMax + 2 {
		id := "b-" + string(rune('a'+i))
		d.Beads = append(d.Beads, id)
		f.beads[id] = Bead{ID: id, Status: StatusClosed}
	}
	for i := range delegationCheckPRsMax + 3 {
		d.Summary += " https://github.com/o/r/pull/" + string(rune('1'+i))
	}
	c := checkDelegation(d, f.deps(false))
	if len(c.Beads) != delegationCheckBeadsMax || c.BeadsMore != 2 || len(c.PRs) != delegationCheckPRsMax || len(f.read) != delegationCheckPRsMax {
		t.Fatalf("beads %d (+%d), prs %d, read %d", len(c.Beads), c.BeadsMore, len(c.PRs), len(f.read))
	}
	var out bytes.Buffer
	if err := writeDelegationCheck(&out, c, t0); err != nil || !strings.Contains(out.String(), "check: 2 more beads not read") {
		t.Errorf("%v:\n%s", err, out.String())
	}
}

// A PR read that outlasts the budget is reported, and the others still
// come back.
func TestReadDelegationCheckPRsBudget(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	read := func(u string) (PR, error) {
		if strings.HasSuffix(u, "/2") {
			<-release
		}
		return PR{URL: u, State: "OPEN"}, nil
	}
	start := time.Now()
	got := readDelegationCheckPRs([]string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}, read, 50*time.Millisecond)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s", took)
	}
	if len(got) != 2 || got[0].State != "OPEN" || got[0].Error != "" || !strings.Contains(got[1].Error, "no answer from GitHub within 50ms") {
		t.Fatalf("got %+v", got)
	}
}

// `desk wait` on a finished delegation prints its check, in text and under
// "check" in JSON, with the ack while its result waits in the desk inbox
// and without it once acknowledged; a timeout, a parked delegation and
// `coordinator ask --wait` print none.
func TestDeskWaitPrintsCheck(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := &fakeDelegationCheckDeps{beads: map[string]Bead{"b-1": {ID: "b-1", Title: "Ship it", Status: StatusClosed}}}
	deps := f.deps(false)
	deps.resultWaiting = func(d Delegation) bool { return deskResultPending(d, 0) }
	fc := &fakeCoordinatorEnv{execAlive: true}
	cli := fc.cli()
	checks := 0
	cli.check = func(d Delegation) *delegationCheck { checks++; return checkDelegation(d, deps) }

	open := mustCreateDelegation(t, DelegationRequest{Goal: "still going"})
	var out bytes.Buffer
	if err := deskWaitCmd(cli, []string{open.ID, "--timeout", "20ms"}, &out); waitExitCode(t, err) != delegationExitTimeout || strings.Contains(out.String(), "check:") || checks != 0 {
		t.Fatalf("timeout: %v, %d checks\n%s", err, checks, out.String())
	}

	d := mustCreateDelegation(t, DelegationRequest{Goal: "ship it", Bead: "b-1"})
	d, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "shipped the thing", Beads: []string{"b-1"}}, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := emitDeskDelegationEvent(d, time.Time{}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := deskWaitCmd(cli, []string{d.ID}, &out); err != nil {
		t.Fatalf("desk wait: %v\n%s", err, out.String())
	}
	for _, want := range []string{d.ID + " done", "  check: bead b-1 closed · Ship it\n", "  ack: quartermaster desk ack " + d.ID + " (once you have told the operator)\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("desk wait lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := deskWaitCmd(cli, []string{d.ID, "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Delegation Delegation      `json:"delegation"`
		Check      delegationCheck `json:"check"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Delegation.ID != d.ID || len(doc.Check.Beads) != 1 ||
		doc.Check.Beads[0].Status != StatusClosed || doc.Check.Ack != deskAckHint(d.ID) {
		t.Fatalf("desk wait --json = %+v, %v\n%s", doc, err, out.String())
	}

	if err := deskAckCmd(cli, []string{d.ID}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := deskWaitCmd(cli, []string{d.ID}, &out); err != nil || !strings.Contains(out.String(), "check: bead b-1") || strings.Contains(out.String(), "ack:") {
		t.Fatalf("after ack: %v\n%s", err, out.String())
	}

	// coordinator ask --wait is Layer 2's: no check.
	before := checks
	fc.onEnqueue = func(d Delegation) {
		if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "answered over there", Beads: []string{"b-1"}}, time.Time{}, nil); err != nil {
			t.Error(err)
		}
	}
	out.Reset()
	if err := coordinatorAskCmd(rpcDelegatedConfig(), cli, coordinatorCLI, []string{"answer it", "--wait"}, &out); err != nil || strings.Contains(out.String(), "check:") || checks != before {
		t.Fatalf("coordinator ask --wait: %v, %d checks\n%s", err, checks-before, out.String())
	}
}
