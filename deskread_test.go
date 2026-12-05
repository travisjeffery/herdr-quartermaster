package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// deskReadRun runs `quartermaster desk events <args>` through run(), as the
// desk session does, and returns what it printed.
func deskReadRun(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() { err = run(append([]string{"desk", "events"}, args...)) })
	return out, err
}

func deskReadDecode(t *testing.T, out string) deskReadDoc {
	t.Helper()
	var doc deskReadDoc
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	return doc
}

func deskReadIDs(doc deskReadDoc) []string {
	ids := make([]string, len(doc.Events))
	for i, e := range doc.Events {
		ids[i] = e.ID
	}
	return ids
}

func deskReadStore(t *testing.T, e DeskEvent) (DeskEvent, string) {
	t.Helper()
	stored, name, err := storeDeskEvent(e)
	if err != nil {
		t.Fatal(err)
	}
	return stored, deskEventID(name)
}

// deskReadAppendLog appends one raw line to a delegation's event log, as a
// broken writer might.
func deskReadAppendLog(t *testing.T, id string, line map[string]any) {
	t.Helper()
	b, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(delegationEventsPath(id), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// deskReadFixture fills a desk inbox, in stamp order: a needs_me decision
// (the cursor), an alert, a delegation_done whose delegation carries a typed
// result, then an amend of it, then a stray line the fold never counts, a
// delegation_failed whose result
// recorded an older summary than its delegation now has, and a decision
// archived after the cursor, the newest stamp issued. It returns the cursor,
// the ids a read after it lists, in order, the archived decision's stamp,
// and the two delegations.
func deskReadFixture(t *testing.T) (cursor string, want []string, newest string, typed, plain Delegation) {
	t.Helper()
	class7, rec := 7, 1
	first, _ := deskReadStore(t, DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-one", Key: "needs_me|task-one|fp1",
		Reason: needsMeGateAboveLevel, Class: &class7, Question: "Apply the plan with its riders?",
		Options: []InboxQuestionOption{{N: 1, Label: "Apply"}, {N: 2, Label: "Hold"}}, Recommendation: &rec, ExpectHash: "aaaa1111", At: t0})
	cursor = deskStamp(first.At.UnixNano())

	_, alert := deskReadStore(t, DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-two", Key: "alert|task-two|111-task-two-breaker.json",
		Reason: string(EventBreaker), Question: "Breaker tripped on task-two",
		Source: &DeskEventSource{File: "111-task-two-breaker.json", Kind: EventBreaker, At: t0}, At: t0.Add(time.Second)})

	var err error
	typed, err = CreateDelegation(DelegationRequest{Goal: "Open a PR that moves the ingress controller to the next chart", Bead: "task-one"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	reply := RunResult{Outcome: DelegationDone, Summary: "The PR is open and green; nothing is merged or deployed.", Beads: []string{"task-one"}}
	if _, err := ReplyDelegation(typed.ID, DelegationReply{State: DelegationDone, By: "coordinator", Result: &reply}, t0.Add(2*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	// The amend as the reply command sends it, naming only the fields it
	// changes.
	if _, changed, err := AmendDelegation(typed.ID, DelegationAmend{By: "coordinator", Patch: map[string]json.RawMessage{
		"summary": json.RawMessage(`"The PR is open and green at its head; nothing is merged or deployed."`),
		"changes": json.RawMessage(`[{"kind": "pr", "url": "https://example.com/app/pull/41", "state": "open"}]`),
	}}, t0.Add(3*time.Minute)); err != nil || !slices.Equal(changed, []string{"summary", "changes"}) {
		t.Fatalf("amend: changed %q, %v", changed, err)
	}
	// The newest result in the log, but an amend naming another outcome:
	// the fold never counts it.
	deskReadAppendLog(t, typed.ID, map[string]any{"at": t0.Add(3*time.Minute + time.Second), "amended": true, "by": "coordinator",
		"result": map[string]any{"outcome": DelegationBlocked, "summary": "STRAY-RESULT that no reader may show.", "error": "stray"}})
	if typed, err = GetDelegation(typed.ID); err != nil || !typed.Terminal || typed.Result == nil || len(typed.Result.Changes) != 1 {
		t.Fatalf("typed delegation: %+v, %v", typed, err)
	}
	done, _, err := emitDeskDelegationEvent(typed, t0.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	plain, err = CreateDelegation(DelegationRequest{Goal: "Find out why the nightly job stalls"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err = ReplyDelegation(plain.ID, DelegationReply{State: DelegationBlocked, Summary: "The runner has no access to the cache bucket.", Error: "403 from storage"}, t0.Add(4*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	_, failed := deskReadStore(t, DeskEvent{Kind: DeskDelegationFailed, DelegationID: plain.ID, Question: plain.Goal, Reason: DelegationBlocked,
		Summary: "RECORDED-OLDER-SUMMARY", At: t0.Add(4 * time.Minute)})

	archived, archivedID := deskReadStore(t, DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-three", Key: "alert|task-three|222-task-three-breaker.json",
		Reason: string(EventBreaker), Question: "Breaker tripped on task-three",
		Source: &DeskEventSource{File: "222-task-three-breaker.json", Kind: EventBreaker, At: t0}, At: t0.Add(5 * time.Minute)})
	if _, err := deskEventsDoneFiles([]string{archivedID + deskEventFileSuffix}); err != nil {
		t.Fatal(err)
	}
	want = []string{alert, deskEventID(deskEventFileName(done)), failed}
	return cursor, want, deskStamp(archived.At.UnixNano()), typed, plain
}

// The cursor read lists exactly the pending events stamped after the
// cursor, oldest first, with next_since; each delegation result is joined
// to its delegation's current summary and its typed result; and reading
// after next_since, or page by page, picks up exactly where it left off.
func TestDeskEventsCursorRead(t *testing.T) {
	cmdRegistryConfig(t)
	cursor, want, newest, typed, plain := deskReadFixture(t)
	if len(cursor) != 19 {
		t.Fatalf("cursor %q is not a 19-digit stamp", cursor)
	}

	out, err := deskReadRun(t, "--since", cursor, "--json")
	if err != nil {
		t.Fatalf("desk events: %v\n%s", err, out)
	}
	if strings.Count(out, "\n") != 1 {
		t.Errorf("want one JSON line, got:\n%s", out)
	}
	doc := deskReadDecode(t, out)
	if got := deskReadIDs(doc); !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	if doc.V != 1 || doc.Since != cursor || doc.NextSince != newest || doc.HasMore || doc.PendingTotal != 4 {
		t.Fatalf("doc = v%d since %s next_since %s has_more %v pending %d; want v1 since %s next_since %s (the archived decision's stamp) false 4",
			doc.V, doc.Since, doc.NextSince, doc.HasMore, doc.PendingTotal, cursor, newest)
	}
	for i := 1; i < len(doc.Events); i++ {
		if doc.Events[i-1].Stamp >= doc.Events[i].Stamp {
			t.Errorf("events out of order: %s then %s", doc.Events[i-1].Stamp, doc.Events[i].Stamp)
		}
	}
	for _, e := range doc.Events {
		if len(e.Stamp) != 19 || !strings.HasPrefix(e.ID, strings.TrimLeft(e.Stamp, "0")) || e.Stamp <= cursor {
			t.Errorf("event %s stamp %s (cursor %s)", e.ID, e.Stamp, cursor)
		}
	}

	alert, done, failed := doc.Events[0], doc.Events[1], doc.Events[2]
	if alert.Kind != DeskDecisionNeeded || alert.Decision == nil || alert.Delegation != nil {
		t.Fatalf("alert = %+v", alert)
	}
	if d := alert.Decision; d.Bead != "task-two" || d.Kind != "alert" || d.Question != "Breaker tripped on task-two" ||
		d.ID != alert.ID || d.Ack != "quartermaster desk ack "+alert.ID {
		t.Errorf("alert decision = %+v", d)
	}

	if done.Kind != DeskDelegationDone || done.Delegation == nil || done.Decision != nil {
		t.Fatalf("delegation_done = %+v", done)
	}
	j := done.Delegation
	if j.ID != typed.ID || j.State != DelegationDone || j.Summary != typed.Summary || j.Bead != "task-one" ||
		!slices.Equal(j.Beads, []string{"task-one"}) || j.Ack != "quartermaster desk ack "+typed.ID || j.Unreadable {
		t.Errorf("joined delegation = %+v", j)
	}
	if r := j.Result; r == nil || r.Outcome != DelegationDone || r.Summary != typed.Summary || len(r.Changes) != 1 || r.Changes[0].Source != "asserted" {
		t.Errorf("typed result = %+v: want the reply's with the amend folded in", r)
	}
	if strings.Contains(out, "STRAY-RESULT") {
		t.Error("a log line the delegation's fold never counts was shown as its result")
	}

	if failed.Kind != DeskDelegationFailed || failed.Delegation == nil {
		t.Fatalf("delegation_failed = %+v", failed)
	}
	if j := failed.Delegation; j.Summary != plain.Summary || j.State != DelegationBlocked || j.Error != "403 from storage" || j.Result != nil {
		t.Errorf("failed delegation = %+v; want the current summary %q, no typed result", j, plain.Summary)
	}
	if strings.Contains(out, "RECORDED-OLDER-SUMMARY") {
		t.Error("the result's recorded summary was shown instead of the delegation's current one")
	}
	if strings.Contains(out, "task-three") {
		t.Error("an archived event was listed")
	}

	// Reading after next_since lists nothing new and keeps the cursor.
	out, err = deskReadRun(t, "--json", "--since", doc.NextSince)
	if err != nil {
		t.Fatal(err)
	}
	if again := deskReadDecode(t, out); len(again.Events) != 0 || again.NextSince != doc.NextSince || again.PendingTotal != 4 {
		t.Fatalf("read after next_since = %+v", again)
	}
	// The next event stored lands after next_since, and the next read lists
	// exactly it.
	_, later := deskReadStore(t, DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-four", Key: "alert|task-four|333-task-four-breaker.json",
		Reason: string(EventBreaker), Question: "Breaker tripped on task-four",
		Source: &DeskEventSource{File: "333-task-four-breaker.json", Kind: EventBreaker, At: t0}, At: t0})
	out, _ = deskReadRun(t, "--since", doc.NextSince, "--json")
	if got := deskReadIDs(deskReadDecode(t, out)); !slices.Equal(got, []string{later}) {
		t.Fatalf("read after the next event = %q, want [%s]", got, later)
	}

	// Page by page with --limit 1: each read lists the next event, and the
	// pages together are the whole read.
	var paged []string
	since := cursor
	for range 10 {
		out, err := deskReadRun(t, "--since", since, "--limit", "1", "--json")
		if err != nil {
			t.Fatal(err)
		}
		page := deskReadDecode(t, out)
		paged = append(paged, deskReadIDs(page)...)
		if len(page.Events) > 1 || (page.HasMore && page.NextSince != page.Events[0].Stamp) {
			t.Fatalf("page = %+v", page)
		}
		since = page.NextSince
		if !page.HasMore {
			break
		}
	}
	if wantAll := append(slices.Clone(want), later); !slices.Equal(paged, wantAll) {
		t.Fatalf("paged = %q, want %q", paged, wantAll)
	}

	// 0 reads everything pending, the bootstrap read.
	out, _ = deskReadRun(t, "--json")
	if all := deskReadDecode(t, out); len(all.Events) != 5 || all.Since != deskStamp(0) || all.Events[0].Decision == nil ||
		all.Events[0].Decision.Answer != "quartermaster answer task-one <choice> --question --expect aaaa1111 --by human" {
		t.Fatalf("bootstrap read = %s", out)
	}
}

// A delegation's typed result in the read is exactly what `desk status
// <id> --json` shows: the reply's with the amend folded in, not the newest
// result line in its log.
func TestDeskEventsResultMatchesDeskStatus(t *testing.T) {
	cmdRegistryConfig(t)
	cursor, _, _, typed, _ := deskReadFixture(t)
	out, err := deskReadRun(t, "--since", cursor, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Events []struct {
			Delegation *struct {
				ID     string          `json:"id"`
				Result json.RawMessage `json:"result"`
			} `json:"delegation"`
		} `json:"events"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	var events json.RawMessage
	for _, e := range doc.Events {
		if e.Delegation != nil && e.Delegation.ID == typed.ID {
			events = e.Delegation.Result
		}
	}

	status := captureStdout(t, func() { err = run([]string{"desk", "status", typed.ID, "--json"}) })
	if err != nil {
		t.Fatalf("desk status: %v\n%s", err, status)
	}
	var st struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(status), &st); err != nil {
		t.Fatal(err)
	}
	var got, want any
	if json.Unmarshal(events, &got) != nil || json.Unmarshal(st.Result, &want) != nil || want == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("desk events result = %s\ndesk status result = %s", events, st.Result)
	}
	if !bytes.Contains(events, []byte("pull/41")) || bytes.Contains(events, []byte("STRAY-RESULT")) {
		t.Errorf("result = %s: want the amended one", events)
	}
	log, err := os.ReadFile(delegationEventsPath(typed.ID))
	if err != nil || !bytes.Contains(log, []byte("STRAY-RESULT")) {
		t.Fatalf("the fixture's log lacks its stray line: %v", err)
	}
}

// --json reads as the flag package reads it: any true value prints JSON,
// the last one wins, and a flag-parse error prints the error envelope when
// the arguments ask for JSON, even past the bad flag.
func TestDeskEventsJSONFlag(t *testing.T) {
	cmdRegistryConfig(t)
	for _, tc := range []struct {
		args []string
		json bool
	}{
		{[]string{"--json"}, true}, {[]string{"-json"}, true}, {[]string{"--json=1"}, true}, {[]string{"--json=t"}, true},
		{[]string{"-json=T"}, true}, {[]string{"--json=TRUE"}, true}, {[]string{"--json=false", "--json=1"}, true},
		{[]string{}, false}, {[]string{"--json=0"}, false}, {[]string{"--json=f"}, false}, {[]string{"--json", "--json=false"}, false},
	} {
		out, err := deskReadRun(t, tc.args...)
		if err != nil {
			t.Fatalf("%q: %v", tc.args, err)
		}
		var doc deskReadDoc
		if isJSON := json.Unmarshal([]byte(out), &doc) == nil && doc.V == 1; isJSON != tc.json {
			t.Errorf("%q printed JSON %v, want %v:\n%s", tc.args, isJSON, tc.json, out)
		}
	}

	for _, tc := range []struct {
		args     []string
		envelope bool
	}{
		// Parse errors, the parse stopping before --json or at it.
		{[]string{"--made-up", "--json"}, true}, {[]string{"--made-up", "--json=1"}, true}, {[]string{"--made-up", "-json=t"}, true},
		{[]string{"--limit", "many", "--json=t"}, true}, {[]string{"--json", "--since"}, true},
		{[]string{"--made-up", "--json=0"}, false}, {[]string{"--made-up", "--json", "--json=f"}, false}, {[]string{"--json=maybe"}, false},
		{[]string{"--made-up", "--since", "--json"}, false}, // there --json is --since's value
		{[]string{"--", "--json", "--made-up"}, false},      // and here a positional argument
		// Errors after the parse, which read the parsed flag.
		{[]string{"--limit", "0", "--json=1"}, true}, {[]string{"--since", "abc", "--json=t"}, true}, {[]string{"extra", "--json=1"}, true},
		{[]string{"--limit", "0", "--json=0"}, false}, {[]string{"--since", "--json"}, false},
	} {
		out, err := deskReadRun(t, tc.args...)
		var ee *exitError
		if !errors.As(err, &ee) || ee.code != qmpExitInvalid {
			t.Errorf("%q: %v, want exit %d", tc.args, err, qmpExitInvalid)
		}
		var env qmpErrorEnvelope
		gotEnvelope := json.Unmarshal([]byte(out), &env) == nil && env.V == 1 && env.Error != nil && env.Error.Code == qmpInvalidRequest
		if gotEnvelope != tc.envelope || (!tc.envelope && out != "") {
			t.Errorf("%q printed %q, want the envelope %v", tc.args, out, tc.envelope)
		}
	}
}

// deskReadSameStamp stores a decision at exactly at, as the desk inbox
// stored events before stamps were monotonic, and returns its id.
func deskReadSameStamp(t *testing.T, bead string, at time.Time) string {
	t.Helper()
	e := DeskEvent{Kind: DeskDecisionNeeded, Bead: bead, Key: "alert|" + bead + "|444-" + bead + "-breaker.json", Reason: string(EventBreaker),
		Question: "Breaker tripped on " + bead, Source: &DeskEventSource{File: "444-" + bead + "-breaker.json", Kind: EventBreaker, At: t0}, At: at}
	if err := os.MkdirAll(deskEventsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	name := deskEventFileName(e)
	if err := rpcSave(filepath.Join(deskEventsDir(), name), e); err != nil {
		t.Fatal(err)
	}
	return deskEventID(name)
}

// A --limit page never ends between two pending events sharing a stamp:
// it ends before their stamp, or, when they alone fill it, lists them all;
// so paging at any limit lists every event exactly once.
func TestDeskEventsPageKeepsSameStampTogether(t *testing.T) {
	cmdRegistryConfig(t)
	s1, s2, s3, s4 := t0, t0.Add(time.Second), t0.Add(2*time.Second), t0.Add(3*time.Second)
	a := deskReadSameStamp(t, "task-a", s1)
	b, c := deskReadSameStamp(t, "task-b", s2), deskReadSameStamp(t, "task-c", s2)
	d := deskReadSameStamp(t, "task-d", s3)
	e, f := deskReadSameStamp(t, "task-e", s4), deskReadSameStamp(t, "task-f", s4)
	all := []string{a, b, c, d, e, f}

	read := func(since string, limit int) deskReadDoc {
		t.Helper()
		out, err := deskReadRun(t, "--since", since, "--limit", fmt.Sprint(limit), "--json")
		if err != nil {
			t.Fatalf("--since %s --limit %d: %v", since, limit, err)
		}
		return deskReadDecode(t, out)
	}
	for _, tc := range []struct {
		since   time.Time
		limit   int
		want    []string
		hasMore bool
		next    time.Time
	}{
		{time.Time{}, 2, []string{a}, true, s1}, // ends before the stamp it would split
		{s1, 2, []string{b, c}, true, s2},       // fits whole
		{s1, 1, []string{b, c}, true, s2},       // one stamp alone fills the page: all of it
		{s3, 1, []string{e, f}, false, s4},      // and that empties the inbox
		{time.Time{}, 5, []string{a, b, c, d}, true, s3},
	} {
		since := deskStamp(0)
		if !tc.since.IsZero() {
			since = deskStamp(tc.since.UnixNano())
		}
		page := read(since, tc.limit)
		if got := deskReadIDs(page); !slices.Equal(got, tc.want) || page.HasMore != tc.hasMore || page.NextSince != deskStamp(tc.next.UnixNano()) {
			t.Errorf("--since %s --limit %d = %q has_more %v next_since %s; want %q %v %s",
				since, tc.limit, got, page.HasMore, page.NextSince, tc.want, tc.hasMore, deskStamp(tc.next.UnixNano()))
		}
	}

	for limit := 1; limit <= len(all)+1; limit++ {
		var paged []string
		since := deskStamp(0)
		for range len(all) + 1 {
			page := read(since, limit)
			paged = append(paged, deskReadIDs(page)...)
			since = page.NextSince
			if !page.HasMore {
				break
			}
		}
		if !slices.Equal(paged, all) {
			t.Errorf("--limit %d paged %q, want %q", limit, paged, all)
		}
	}
}

// A delegation whose files can't be read keeps its result's own record,
// marked unreadable, as the desk view does.
func TestDeskEventsUnreadableDelegation(t *testing.T) {
	cmdRegistryConfig(t)
	_, id := deskReadStore(t, DeskEvent{Kind: DeskDelegationFailed, DelegationID: "dlg-0123456789ab", Bead: "task-one", Question: "Check the fleet",
		Reason: "canceled", Summary: "Canceled before it started.", Evidence: []string{"canceled by desk"}, At: t0})
	out, err := deskReadRun(t, "--json")
	if err != nil {
		t.Fatal(err)
	}
	doc := deskReadDecode(t, out)
	if len(doc.Events) != 1 || doc.Events[0].ID != id || doc.Events[0].Delegation == nil {
		t.Fatalf("read = %s", out)
	}
	j := doc.Events[0].Delegation
	if !j.Unreadable || j.State != "canceled" || j.Summary != "Canceled before it started." || j.Goal != "Check the fleet" || j.Error != "canceled by desk" {
		t.Fatalf("unreadable delegation = %+v", j)
	}
}

// deskReadTapLinks mints answer links for a decision the way the router
// does, so the fixture's decisions are the size of real ones.
func deskReadTapLinks(t *testing.T, bead, hash string, opts []InboxQuestionOption) []DeskTapLink {
	t.Helper()
	secret := bytes.Repeat([]byte{7}, 32)
	base := "https://desk-host.example-tailnet.ts.net:8765"
	var prompt []PromptOption
	for _, o := range opts {
		prompt = append(prompt, PromptOption{Number: o.N, Label: o.Label})
	}
	links, err := mintTapLinksFor(secret, base, tapKindQuestion, bead, hash, prompt, t0)
	if err != nil {
		t.Fatal(err)
	}
	ft, err := mintQuestionFreeTextTapLink(secret, base, bead, NeedsMeQuestion{Hash: hash, Options: prompt}, t0)
	if err != nil {
		t.Fatal(err)
	}
	var out []DeskTapLink
	for _, l := range append(links, ft) {
		out = append(out, DeskTapLink{Option: l.Option.Number, Label: l.Option.Label, URL: l.URL, Expires: l.Exp})
	}
	return out
}

// deskReadDecision is a needs_me decision the size of a real one: a
// structured question with details, three options, a recommendation and a
// class, and its tap links.
func deskReadDecision(t *testing.T, n int) DeskEvent {
	t.Helper()
	bead := fmt.Sprintf("task-%02d", n)
	sum := sha256.Sum256([]byte(bead))
	hash := hex.EncodeToString(sum[:4])
	class, rec := 7, 1
	opts := []InboxQuestionOption{
		{N: 1, Label: "Apply the reviewed plan now, with the riders noted in the plan digest"},
		{N: 2, Label: "Hold until the maintenance window and re-run the preview first"},
		{N: 3, Label: "Drop the change and close the bead as superseded"},
	}
	q := fmt.Sprintf("QUESTION: Apply the %s infrastructure plan to the staging stack? Recommendation: 1 — the preview matches the change noted beforehand, "+
		"three resources update in place and nothing is replaced or deleted.\n"+
		"The preview was taken at the PR head after the review loop recorded can_merge; the gate classified it class 7 because the stack is shared.\n"+
		"Rollback is the previous release tag, and the change is additive, so a revert is one deploy.\n"+
		"OPTIONS:\n1. %s\n2. %s\n3. %s\n"+
		"CLASS: 7 — an in-place update to a shared stack that passes the plan gate with its counts noted beforehand.", bead, opts[0].Label, opts[1].Label, opts[2].Label)
	return DeskEvent{Kind: DeskDecisionNeeded, Bead: bead, Key: "needs_me|" + bead + "|" + hash, Reason: needsMeGateAboveLevel,
		Class: &class, Question: q, Options: opts, Recommendation: &rec, ExpectHash: hash,
		TapLinks: deskReadTapLinks(t, bead, hash, opts), At: t0.Add(time.Duration(n) * time.Second)}
}

// With 40 decisions waiting and one new event, the cursor read stays within
// 4 KiB while the whole desk view of the same state is over 40 KB.
func TestDeskEventsSmallBesideTheDeskView(t *testing.T) {
	for _, newKind := range []DeskEventKind{DeskDecisionNeeded, DeskDelegationDone} {
		t.Run(string(newKind), func(t *testing.T) {
			tk, _, _ := inboxTickerFixture(t)
			cfg := tk.cfg
			cfg.CoordinatorMode = coordinatorModeDelegated
			var cursor string
			for n := 1; n <= 40; n++ {
				e, _ := deskReadStore(t, deskReadDecision(t, n))
				cursor = deskStamp(e.At.UnixNano())
			}
			if newKind == DeskDecisionNeeded {
				deskReadStore(t, deskReadDecision(t, 41))
			} else {
				d, err := CreateDelegation(DelegationRequest{Goal: "Open a PR that moves the ingress controller to the next chart and report the preview", Bead: "task-07"}, t0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Beads: []string{"task-07", "task-12"},
					Summary: "The PR is open and green at its head; the preview shows three in-place updates and nothing replaced. Nothing is merged or deployed."},
					t0.Add(time.Hour), func(d Delegation) error {
						_, _, err := emitDeskDelegationEvent(d, t0.Add(time.Hour))
						return err
					}); err != nil {
					t.Fatal(err)
				}
			}

			var view bytes.Buffer
			if err := deskContextCmd(cfg, false, &view); err != nil {
				t.Fatal(err)
			}
			c, ok := lookupSubcommand(cmdParentDesk, []string{"events"})
			if !ok {
				t.Fatal("desk events is not registered")
			}
			var delta bytes.Buffer
			env := commandEnv{Cfg: cfg, Name: "desk events", Stdin: strings.NewReader(""), Stdout: &delta, Stderr: io.Discard, Getenv: os.Getenv}
			if err := c.Run(env, []string{"--since", cursor, "--json"}); err != nil {
				t.Fatal(err)
			}
			doc := deskReadDecode(t, delta.String())
			if len(doc.Events) != 1 || doc.Events[0].Kind != newKind || doc.PendingTotal != 41 {
				t.Fatalf("read = %s", delta.String())
			}
			if newKind == DeskDecisionNeeded && len(doc.Events[0].Decision.TapLinks) != 4 {
				t.Fatalf("the new decision lost its tap links: %s", delta.String())
			}
			if delta.Len() > 4096 {
				t.Errorf("desk events read is %d bytes, want at most 4096:\n%s", delta.Len(), delta.String())
			}
			if view.Len() <= 40000 {
				t.Errorf("desk view is %d bytes, want the fixture over 40000", view.Len())
			}
			t.Logf("desk events %d bytes; context --view desk %d bytes", delta.Len(), view.Len())
		})
	}
}

// deskReadEntry is one path under the state directory as the byte-identity
// check compares it.
type deskReadEntry struct {
	Mode    fs.FileMode
	ModTime time.Time
	Data    string
}

func deskReadSnapshot(t *testing.T, root string) map[string]deskReadEntry {
	t.Helper()
	out := map[string]deskReadEntry{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		e := deskReadEntry{Mode: fi.Mode(), ModTime: fi.ModTime()}
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			e.Data = string(b)
		}
		out[filepath.ToSlash(rel)] = e
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

func deskReadSameState(t *testing.T, root string, before map[string]deskReadEntry, what string) {
	t.Helper()
	after := deskReadSnapshot(t, root)
	for p, b := range before {
		a, ok := after[p]
		switch {
		case !ok:
			t.Errorf("%s removed %s", what, p)
		case a != b:
			t.Errorf("%s changed %s: %+v -> %+v", what, p, b.Mode, a.Mode)
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			t.Errorf("%s created %s", what, p)
		}
	}
}

// The read changes nothing: every path under the state directory keeps its
// bytes, mode and modification time, whatever it is asked, and with no desk
// inbox it creates none.
func TestDeskEventsLeavesStateIdentical(t *testing.T) {
	cmdRegistryConfig(t)
	root := stateDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	before := deskReadSnapshot(t, root)
	if _, err := deskReadRun(t, "--json"); err != nil {
		t.Fatal(err)
	}
	if _, err := deskReadRun(t); err != nil {
		t.Fatal(err)
	}
	deskReadSameState(t, root, before, "a read with no desk inbox")

	cursor, _, _, _, _ := deskReadFixture(t)
	before = deskReadSnapshot(t, root)
	for _, args := range [][]string{
		{"--json"}, {"--since", cursor, "--json"}, {"--since", cursor, "--limit", "1", "--json"}, {"--since", cursor}, {"--since", "bogus", "--json"},
	} {
		if _, err := deskReadRun(t, args...); err != nil && args[1] != "bogus" {
			t.Fatalf("%q: %v", args, err)
		}
		deskReadSameState(t, root, before, fmt.Sprintf("desk events %q", args))
	}
}

// A bad cursor, limit or argument is invalid_request: exit 10, and with
// --json the error object on stdout.
func TestDeskEventsInvalidRequest(t *testing.T) {
	cmdRegistryConfig(t)
	for _, args := range [][]string{
		{"--since", "abc"}, {"--since", "-5"}, {"--since", "12345678901234567890"}, {"--since", "9999999999999999999"}, {"--since", ""},
		{"--limit", "0"}, {"--limit", "501"}, {"extra"}, {"--made-up"},
	} {
		var ee *exitError
		_, err := deskReadRun(t, args...)
		if !errors.As(err, &ee) || ee.code != qmpExitInvalid {
			t.Errorf("%q: %v, want exit %d", args, err, qmpExitInvalid)
		}
		out, err := deskReadRun(t, append(args, "--json")...)
		if !errors.As(err, &ee) || ee.code != qmpExitInvalid {
			t.Errorf("%q --json: %v, want exit %d", args, err, qmpExitInvalid)
		}
		var env qmpErrorEnvelope
		if json.Unmarshal([]byte(out), &env) != nil || env.V != 1 || env.Error == nil || env.Error.Code != qmpInvalidRequest {
			t.Errorf("%q --json printed %q", args, out)
		}
	}
	out, err := deskReadRun(t, "--help")
	if err != nil || !strings.Contains(out, deskReadUsage) {
		t.Errorf("--help: %v, %q", err, out)
	}
}

// Without --json the read renders each event as the desk view does, then
// the cursor for the next read.
func TestDeskEventsText(t *testing.T) {
	cmdRegistryConfig(t)
	cursor, _, newest, typed, _ := deskReadFixture(t)
	out, err := deskReadRun(t, "--since", cursor)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"- task-two · alert (breaker_tripped)", "Breaker tripped on task-two",
		"- " + typed.ID + " · done · bead task-one", "result waiting (delegation_done)", "ack: quartermaster desk ack " + typed.ID,
		"summary: The runner has no access to the cache bucket.",
		"4 pending in the desk inbox · next_since " + newest,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "more:") {
		t.Errorf("a complete read says there is more:\n%s", out)
	}
	out, _ = deskReadRun(t, "--since", cursor, "--limit", "1")
	if !strings.Contains(out, "more: quartermaster desk events --since ") {
		t.Errorf("a cut read does not say how to read on:\n%s", out)
	}
	out, _ = deskReadRun(t, "--since", newest)
	if !strings.HasPrefix(out, "Nothing new in the desk inbox since "+newest+".") {
		t.Errorf("empty read:\n%s", out)
	}
}
