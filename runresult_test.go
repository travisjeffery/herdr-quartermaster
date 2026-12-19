package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

// replyAt is the fixed clock of the reply tests.
var replyAt = time.Date(2027, 1, 5, 16, 18, 42, 0, time.UTC)

// resultFixture is a state directory holding one running delegation, and
// the CLI env to reply to it with.
type resultFixture struct {
	t   *testing.T
	cfg Config
	f   *fakeCoordinatorEnv
	d   Delegation
}

func newResultFixture(t *testing.T) *resultFixture {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	d, err := CreateDelegation(DelegationRequest{Goal: "Open a pull request that bumps the example chart.", Task: "task-12"}, replyAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if d, err = TransitionDelegation(d.ID, DelegationRunning, "", "coordinator", replyAt.Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	return &resultFixture{t: t, cfg: rpcDelegatedConfig(), f: &fakeCoordinatorEnv{}, d: d}
}

// run runs `coordinator <args>` (or `desk <args>` when args[0] is "desk")
// with stdin, returning stdout, the exit status main would end with, and
// the error.
func (x *resultFixture) run(stdin string, args ...string) (string, int, error) {
	x.t.Helper()
	env := x.f.cli()
	env.now = func() time.Time { return replyAt }
	env.stdin = strings.NewReader(stdin)
	var out bytes.Buffer
	var err error
	if args[0] == "desk" {
		err = deskSubCmd(x.cfg, env, args[1:], &out)
	} else {
		err = coordinatorSubCmd(x.cfg, env, args, &out)
	}
	return out.String(), exitStatus(err), err
}

// statusJSON is `desk status <id> --json`, decoded.
func (x *resultFixture) statusJSON(id string) (Delegation, string) {
	x.t.Helper()
	out, code, err := x.run("", "desk", "status", id, "--json")
	if err != nil || code != 0 {
		x.t.Fatalf("desk status %s --json: exit %d, %v", id, code, err)
	}
	var d Delegation
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		x.t.Fatalf("desk status %s --json = %q: %v", id, out, err)
	}
	return d, out
}

func (x *resultFixture) eventsFile(id string) string {
	x.t.Helper()
	b, err := os.ReadFile(delegationEventsPath(id))
	if err != nil {
		x.t.Fatal(err)
	}
	return string(b)
}

// exitStatus is the status main() exits with for err.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	return 1
}

// qmpEvents are the protocol events of kind in the journal.
func qmpEvents(t *testing.T, kind string) []qmpEvent {
	t.Helper()
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var out []qmpEvent
	for _, r := range recs {
		if r.Kind != journalQMP || r.Action != kind {
			continue
		}
		var e qmpEvent
		if err := json.Unmarshal([]byte(r.Text), &e); err != nil {
			t.Fatalf("journaled %s: %v", kind, err)
		}
		out = append(out, e)
	}
	return out
}

func eventData(t *testing.T, e qmpEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const validResult = `{
  "v": 1,
  "outcome": "done",
  "summary": "The PR is open and green; nothing is merged or deployed.",
  "beads": ["task-12"],
  "changes": [{"kind": "pr", "url": "https://github.com/example/app/pull/41", "state": "open", "head": "abc1234", "source": "asserted"}],
  "artifacts": [{"path": "reports/ingress/plan.md"}],
  "next": ["Review and merge when ready."]
}`

func mustParseResult(t *testing.T, raw string) RunResult {
	t.Helper()
	r, err := parseRunResult([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if r, err = normalizeRunResult(r); err != nil {
		t.Fatal(err)
	}
	return r
}

// The "x" reply: a placeholder summary is refused at the reply command with
// invalid_result naming the summary floor; nothing is recorded, the
// delegation stays running, and the refusal is journaled.
func TestCoordinatorReplyRefusesPlaceholderSummary(t *testing.T) {
	x := newResultFixture(t)
	before := x.eventsFile(x.d.ID)
	out, code, err := x.run("", "reply", x.d.ID, "--status", "done", "--summary", "x")
	qe, ok := asQMPError(err)
	if code != qmpExitInvalid || !ok || qe.Code != qmpInvalidResult || qe.Details["floor"] != runFloorSummary {
		t.Fatalf("reply --summary x: exit %d, %v (%+v)", code, err, qe)
	}
	if !slices.Equal(qe.Details["floors"].([]string), []string{runFloorSummary, runFloorDoneNamesWork}) || qe.Details["run"] != x.d.ID || qe.Details["state"] != DelegationRunning {
		t.Fatalf("details = %+v", qe.Details)
	}
	for _, want := range []string{"the reply was not recorded and " + x.d.ID + " stays running", `the summary "x" is a placeholder`, "a done result names what it touched"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	if out != "" {
		t.Fatalf("a refused reply printed %q", out)
	}
	if after := x.eventsFile(x.d.ID); after != before {
		t.Fatalf("a refused reply changed events.jsonl:\n%s", after)
	}
	if items, _ := readDeskEvents(); len(items) != 0 || len(x.f.woke) != 0 {
		t.Fatalf("a refused reply reached the desk: %+v, woke %v", items, x.f.woke)
	}
	got, raw := x.statusJSON(x.d.ID)
	if got.State != DelegationRunning || got.Terminal || got.Result != nil || !strings.Contains(raw, `"state":"running"`) {
		t.Fatalf("desk status after the refusal = %s", raw)
	}
	rej := qmpEvents(t, qmpEventRunReplyRejected)
	if len(rej) != 1 || rej[0].Subject.Run != x.d.ID || rej[0].Subject.Task != "task-12" || !slices.Equal(rej[0].Audience, []string{qmpKindDesk}) {
		t.Fatalf("journaled refusals = %+v", rej)
	}
	if data := eventData(t, rej[0]); data["floor"] != runFloorSummary || data["code"] != string(qmpInvalidResult) || data["status"] != DelegationDone || data["amend"] != false {
		t.Fatalf("refusal data = %+v", data)
	}
	if strings.Contains(rej[0].Text, "\"x\"") == false {
		t.Fatalf("refusal text = %q", rej[0].Text)
	}

	// With --json the error object is printed on stdout, and main prints
	// nothing more.
	out, code, err = x.run("", "reply", x.d.ID, "--status", "done", "--summary", "x", "--json")
	var ee *exitError
	if code != qmpExitInvalid || !errors.As(err, &ee) || ee.err != nil {
		t.Fatalf("--json refusal: exit %d, %v", code, err)
	}
	var env qmpErrorEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.V != 1 || env.Error.Code != qmpInvalidResult || env.Error.Details["floor"] != runFloorSummary {
		t.Fatalf("--json refusal printed %q (%v)", out, err)
	}
}

// End to end through run(), as `quartermaster coordinator reply` runs: the
// refusal exits 10 and `desk status <id> --json` still says running.
func TestRunCoordinatorReplyFloorExitStatus(t *testing.T) {
	dir := t.TempDir()
	cfgDir, repo := filepath.Join(dir, "config"), filepath.Join(dir, "repo")
	for _, d := range []string{cfgDir, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = "+jsonString(repo)+"\ncoordinator_mode = \"delegated\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv(layerEnv, "")
	t.Setenv(layerEnvLegacy, "")
	bin, _ := fakeHerdrBin(t, dir, `[]`, "quartermaster")
	t.Setenv("HERDR_BIN_PATH", bin)
	d, err := CreateDelegation(DelegationRequest{Goal: "bump the chart"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(d.ID, DelegationRunning, "", "coordinator", time.Time{}); err != nil {
		t.Fatal(err)
	}
	err = run([]string{"coordinator", "reply", d.ID, "--status", "done", "--summary", "x"})
	if qe, ok := asQMPError(err); exitStatus(err) != 10 || !ok || qe.Code != qmpInvalidResult || qe.Details["floor"] != runFloorSummary {
		t.Fatalf("run(coordinator reply --summary x) = exit %d, %v", exitStatus(err), err)
	}
	if got, _ := GetDelegation(d.ID); got.State != DelegationRunning {
		t.Fatalf("state after the refusal = %s", got.State)
	}
}

// A typed result is recorded on the terminal event and returned by desk
// status, with the summary readers see written from it; the desk hears it
// as it hears any reply.
func TestCoordinatorReplyRecordsResult(t *testing.T) {
	x := newResultFixture(t)
	want := mustParseResult(t, validResult)
	out, code, err := x.run(validResult, "reply", x.d.ID, "--result", "-")
	if err != nil || code != 0 {
		t.Fatalf("reply --result -: exit %d, %v", code, err)
	}
	if !strings.Contains(out, x.d.ID+" done: "+want.Summary) || !strings.Contains(out, "delegation_done") {
		t.Fatalf("out = %q", out)
	}
	got, raw := x.statusJSON(x.d.ID)
	if got.Result == nil || !reflect.DeepEqual(*got.Result, want) {
		t.Fatalf("desk status result = %s\nwant %+v", raw, want)
	}
	if got.Summary != got.Result.Summary || got.State != DelegationDone || !slices.Equal(got.Tasks, want.Tasks) || !got.Notified {
		t.Fatalf("desk status = %s", raw)
	}
	// The result is what was sent, field for field (less "v", plus the
	// task list under its new name).
	var sent, back map[string]any
	_ = json.Unmarshal([]byte(validResult), &sent)
	delete(sent, "v")
	sent["tasks"] = sent["beads"] // the input still names them the old way
	delete(sent, "beads")
	b, _ := json.Marshal(got.Result)
	_ = json.Unmarshal(b, &back)
	if !reflect.DeepEqual(sent, back) {
		t.Fatalf("stored result %s differs from the one sent", b)
	}
	e, ok := findDeskDelegationEvent(x.d.ID, DeskDelegationDone)
	if !ok || e.Summary != want.Summary || !slices.Equal(e.Tasks, want.Tasks) || len(x.f.woke) != 1 {
		t.Fatalf("desk event %+v (%v), woke %v", e, ok, x.f.woke)
	}
	events, _ := readDelegationEvents(x.d.ID)
	var terminal *DelegationEvent
	for i := range events {
		if events[i].State == DelegationDone {
			terminal = &events[i]
		}
	}
	if terminal == nil || terminal.Result == nil || terminal.Summary != want.Summary || terminal.By != "coordinator" {
		t.Fatalf("terminal event = %+v", terminal)
	}
	// --json carries the result in the delegation.
	x2 := newResultFixture(t)
	path := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(path, []byte(strings.Replace(validResult, `"outcome": "done"`, `"outcome": "DONE"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err = x2.run("", "reply", x2.d.ID, "--result", path, "--status", "done", "--json")
	var doc struct {
		Delegation Delegation `json:"delegation"`
	}
	if err != nil || json.Unmarshal([]byte(out), &doc) != nil || doc.Delegation.Result == nil || doc.Delegation.Result.Outcome != DelegationDone || doc.Delegation.Events != nil {
		t.Fatalf("reply --result <file> --json = %s, %v", out, err)
	}
}

// What --result refuses: each is a protocol error, records nothing, and
// leaves the delegation running.
func TestCoordinatorReplyResultRefusals(t *testing.T) {
	x := newResultFixture(t)
	path := filepath.Join(t.TempDir(), "missing.json")
	cases := map[string]struct {
		stdin string
		args  []string
		code  qmpCode
		want  string
	}{
		"no v":             {`{"outcome":"done","summary":"Opened the pull request; checks are green.","beads":["b-1"]}`, nil, qmpInvalidRequest, `send "v": 1`},
		"v 2":              {`{"v":2,"outcome":"done"}`, nil, qmpUnsupportedVersion, "version 2 is not supported"},
		"not json":         {`summary: shipped`, nil, qmpInvalidRequest, "not a JSON object"},
		"empty":            {"  \n", nil, qmpInvalidRequest, "the result is empty"},
		"wrong type":       {`{"v":1,"outcome":"done","beads":"b-1"}`, nil, qmpInvalidRequest, "does not match its schema"},
		"parked outcome":   {`{"v":1,"outcome":"parked","summary":"Waiting on the operator to choose."}`, nil, qmpInvalidRequest, `outcome "parked" is not done, blocked or needs_tj`},
		"status mismatch":  {validResult, []string{"--status", "blocked"}, qmpInvalidRequest, `--status blocked differs from the result's outcome "done"`},
		"status parked":    {validResult, []string{"--status", "parked"}, qmpInvalidRequest, "--result is for done, blocked or needs_tj"},
		"status canceled":  {validResult, []string{"--status", "canceled"}, qmpInvalidRequest, "--result is for done, blocked or needs_tj"},
		"summary beside":   {validResult, []string{"--summary", "Shipped it, more or less, today."}, qmpInvalidRequest, "--summary goes inside --result"},
		"tasks beside":     {validResult, []string{"--tasks", "b-1"}, qmpInvalidRequest, "--tasks goes inside --result"},
		"bad task":         {`{"v":1,"outcome":"done","summary":"Opened the pull request; checks are green.","beads":["bad task"]}`, nil, qmpInvalidRequest, `invalid task id "bad task"`},
		"verified":         {`{"v":1,"outcome":"done","summary":"Opened the pull request; checks are green.","beads":["b-1"],"verified":[{"field":"beads","by":"ticker","at":"2027-01-05T00:00:00Z"}]}`, nil, qmpInvalidResult, "verified is written only by the ticker and the verifier"},
		"asserted only":    {`{"v":1,"outcome":"done","summary":"Opened the pull request; checks are green.","changes":[{"kind":"pr","source":"verified"}]}`, nil, qmpInvalidRequest, `a replier only asserts`},
		"blocked no error": {`{"v":1,"outcome":"blocked","summary":"The remote refused the push twice."}`, nil, qmpInvalidResult, "a blocked result says what failed"},
		"done names none":  {`{"v":1,"outcome":"done","summary":"Opened the pull request; checks are green."}`, nil, qmpInvalidResult, "a done result names what it touched"},
		"inline json":      {"", []string{"--result", `{"v":1}`}, qmpInvalidRequest, "not inline JSON"},
		"missing file":     {"", []string{"--result", path}, qmpInvalidRequest, "can't read the result file"},
		"oversize":         {`{"v":1,"pad":"` + strings.Repeat("a", runResultMaxInputBytes) + `"}`, nil, qmpInvalidRequest, "over 262144 bytes"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			before := x.eventsFile(x.d.ID)
			args := []string{"reply", x.d.ID}
			if !slices.Contains(tc.args, "--result") {
				args = append(args, "--result", "-")
			}
			out, code, err := x.run(tc.stdin, append(args, tc.args...)...)
			qe, ok := asQMPError(err)
			if !ok || qe.Code != tc.code || code != qe.ExitCode() || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("exit %d, %v; want %s containing %q", code, err, tc.code, tc.want)
			}
			if out != "" || x.eventsFile(x.d.ID) != before {
				t.Fatalf("a refusal printed %q or changed events.jsonl", out)
			}
		})
	}
	if got, _ := GetDelegation(x.d.ID); got.State != DelegationRunning {
		t.Fatalf("state after the refusals = %s", got.State)
	}
	if n := len(qmpEvents(t, qmpEventRunReplyRejected)); n != len(cases) {
		t.Fatalf("%d refusals journaled, want %d", n, len(cases))
	}
	// An unknown delegation is not found before anything else is checked,
	// as today.
	if _, code, err := x.run(validResult, "reply", "dlg-ffffffffffff", "--result", "-"); code != 1 || !errors.Is(err, errDelegationNotFound) {
		t.Fatalf("unknown delegation: exit %d, %v", code, err)
	}
	if _, code, err := x.run("", "reply", "dlg-ffffffffffff", "--status", "done", "--summary", "x"); code != 1 || !errors.Is(err, errDelegationNotFound) {
		t.Fatalf("unknown delegation, prose: exit %d, %v", code, err)
	}
}

// A reply in today's prose form that clears the floors writes exactly the
// events.jsonl line it always did.
func TestCoordinatorReplyProseLineGolden(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		golden string
	}{
		{[]string{"--status", "done", "--summary", "Opened the pull request; checks are green.", "--tasks", "task-12, b-2,task-12"},
			`{"at":"2027-01-05T16:18:42Z","state":"done","summary":"Opened the pull request; checks are green.","tasks":["task-12","b-2"],"by":"coordinator"}`},
		{[]string{"--status", "blocked", "--summary", "The remote refused the push twice.", "--error", "push rejected: protected branch", "--by", "quartermaster-exec"},
			`{"at":"2027-01-05T16:18:42Z","state":"blocked","summary":"The remote refused the push twice.","error":"push rejected: protected branch","by":"quartermaster-exec"}`},
		{[]string{"--status", "needs_tj", "--summary", "RUN: gh auth login --hostname github.com"},
			`{"at":"2027-01-05T16:18:42Z","state":"needs_tj","summary":"RUN: gh auth login --hostname github.com","by":"coordinator"}`},
	} {
		x := newResultFixture(t)
		if _, code, err := x.run("", append([]string{"reply", x.d.ID}, tc.args...)...); err != nil || code != 0 {
			t.Fatalf("%q: exit %d, %v", tc.args, code, err)
		}
		lines := strings.Split(strings.TrimSpace(x.eventsFile(x.d.ID)), "\n")
		if len(lines) != 4 || lines[2] != tc.golden || !strings.Contains(lines[3], `"notified":true`) {
			t.Fatalf("events.jsonl:\n%s\nwant line 3:\n%s", strings.Join(lines, "\n"), tc.golden)
		}
		// The same bytes the record had before results existed.
		var ev DelegationEvent
		if err := json.Unmarshal([]byte(tc.golden), &ev); err != nil {
			t.Fatal(err)
		}
		legacy, _ := json.Marshal(struct {
			At       time.Time `json:"at"`
			State    string    `json:"state,omitempty"`
			Canceled bool      `json:"canceled,omitempty"`
			Notified bool      `json:"notified,omitempty"`
			Summary  string    `json:"summary,omitempty"`
			Tasks    []string  `json:"tasks,omitempty"` // compat: phase B (#434)
			Error    string    `json:"error,omitempty"`
			By       string    `json:"by,omitempty"`
		}{ev.At, ev.State, ev.Canceled, ev.Notified, ev.Summary, ev.Tasks, ev.Error, ev.By})
		if string(legacy) != tc.golden {
			t.Fatalf("legacy encoding %s differs from the golden", legacy)
		}
		if got, _ := GetDelegation(x.d.ID); got.Result != nil {
			t.Fatalf("a prose reply stored a result: %+v", got.Result)
		}
	}
}

// --amend replaces result fields on a finished delegation with one amended
// record: the state and finish time stay, the earlier result stays in the
// log, and an identical amend appends nothing.
func TestCoordinatorReplyAmend(t *testing.T) {
	x := newResultFixture(t)
	if _, code, err := x.run(validResult, "reply", x.d.ID, "--result", "-"); err != nil || code != 0 {
		t.Fatalf("reply: exit %d, %v", code, err)
	}
	done, _ := x.statusJSON(x.d.ID)
	before := x.eventsFile(x.d.ID)
	patch := `{"v": 1, "summary": "The PR is open, green and approved; nothing is merged.", "next": null, "changes": [{"kind": "pr", "url": "https://github.com/example/app/pull/41", "state": "approved", "head": "def5678"}]}`
	x.f.woke = nil
	out, code, err := x.run(patch, "reply", x.d.ID, "--amend", "--result", "-")
	if err != nil || code != 0 {
		t.Fatalf("amend: exit %d, %v", code, err)
	}
	if !strings.Contains(out, x.d.ID+" amended (summary, changes, next); still done, finished 2027-01-05T16:18:42Z") || !strings.Contains(out, "desk status "+x.d.ID) {
		t.Fatalf("amend out = %q", out)
	}
	after := x.eventsFile(x.d.ID)
	if !strings.HasPrefix(after, before) {
		t.Fatal("the amend rewrote earlier records")
	}
	added := strings.Split(strings.TrimSpace(strings.TrimPrefix(after, before)), "\n")
	var rec DelegationEvent
	if len(added) != 1 || json.Unmarshal([]byte(added[0]), &rec) != nil || !rec.Amended || rec.State != "" || rec.Notified || rec.Result == nil || rec.By != "coordinator" {
		t.Fatalf("the amend appended %q", added)
	}
	got, raw := x.statusJSON(x.d.ID)
	if got.State != DelegationDone || !got.FinishedAt.Equal(*done.FinishedAt) || !got.Terminal || !got.Notified {
		t.Fatalf("after the amend = %s", raw)
	}
	if got.Result == nil || got.Summary != got.Result.Summary || got.Result.Summary != "The PR is open, green and approved; nothing is merged." ||
		got.Result.Next != nil || got.Result.Changes[0].State != "approved" || got.Result.Changes[0].Source != runResultSourceAsserted ||
		!slices.Equal(got.Result.Tasks, []string{"task-12"}) || len(got.Result.Artifacts) != 1 {
		t.Fatalf("amended result = %s", raw)
	}
	if len(x.f.woke) != 0 {
		t.Fatal("an amend woke the desk as a new result")
	}
	if am := qmpEvents(t, qmpEventRunAmended); len(am) != 1 || am[0].Subject.Run != x.d.ID || !reflect.DeepEqual(eventData(t, am[0])["fields"], []any{"summary", "changes", "next"}) {
		t.Fatalf("journaled amends = %+v", am)
	}
	// The same amend again appends nothing.
	out, code, err = x.run(patch, "reply", x.d.ID, "--amend", "--result", "-", "--json")
	var doc struct {
		Amended bool     `json:"amended"`
		Fields  []string `json:"fields"`
	}
	if err != nil || code != 0 || json.Unmarshal([]byte(out), &doc) != nil || doc.Amended || doc.Fields == nil || len(doc.Fields) != 0 {
		t.Fatalf("repeat amend: %s, exit %d, %v", out, code, err)
	}
	if x.eventsFile(x.d.ID) != after || len(qmpEvents(t, qmpEventRunAmended)) != 1 {
		t.Fatal("an identical amend appended a record")
	}
	// --status naming the outcome is accepted; any other is refused.
	if _, code, err := x.run(patch, "reply", x.d.ID, "--amend", "--status", "done", "--result", "-"); err != nil || code != 0 {
		t.Fatalf("amend --status done: exit %d, %v", code, err)
	}

	for name, tc := range map[string]struct {
		patch string
		args  []string
		code  qmpCode
		want  string
	}{
		"floor":          {`{"v":1,"summary":"x"}`, nil, qmpInvalidResult, `nothing was amended and ` + x.d.ID + ` stays done: the summary "x" is a placeholder`},
		"outcome":        {`{"v":1,"outcome":"blocked","error":"late"}`, nil, qmpInvalidRequest, "an amend never changes the outcome"},
		"status differs": {patch, []string{"--status", "blocked"}, qmpInvalidRequest, "an amend never changes the outcome"},
		"verified":       {`{"v":1,"verified":[]}`, nil, qmpInvalidResult, "verified is written only by the ticker"},
		"names nothing":  {`{"v":1,"beads":null,"changes":null,"artifacts":null}`, nil, qmpInvalidResult, "a done result names what it touched"},
		"no result":      {"", []string{"--amend"}, qmpInvalidRequest, "--amend needs --result"},
		"summary flag":   {patch, []string{"--summary", "A summary given as a flag here."}, qmpInvalidRequest, "--summary goes inside --result"},
		"no v":           {`{"summary":"The PR is open, green and approved."}`, nil, qmpInvalidRequest, `send "v": 1`},
		"bad type":       {`{"v":1,"next":"one step"}`, nil, qmpInvalidRequest, "does not match the result's schema"},
	} {
		t.Run(name, func(t *testing.T) {
			now := x.eventsFile(x.d.ID)
			args := []string{"reply", x.d.ID, "--amend"}
			if !slices.Contains(tc.args, "--amend") {
				args = append(args, "--result", "-")
			}
			_, code, err := x.run(tc.patch, append(args, tc.args...)...)
			qe, ok := asQMPError(err)
			if !ok || qe.Code != tc.code || code != qmpExitInvalid || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("exit %d, %v; want %s containing %q", code, err, tc.code, tc.want)
			}
			if x.eventsFile(x.d.ID) != now {
				t.Fatal("a refused amend changed events.jsonl")
			}
		})
	}
	if rej := qmpEvents(t, qmpEventRunReplyRejected); len(rej) == 0 || eventData(t, rej[0])["amend"] != true {
		t.Fatalf("refused amends journaled as %+v", rej)
	}
}

// The incident's correction path: a delegation finished by a prose reply
// (here recorded straight through the store, as an old binary did) is
// amended from the result its summary and tasks make.
func TestCoordinatorReplyAmendsProseResult(t *testing.T) {
	x := newResultFixture(t)
	if _, err := ReplyDelegation(x.d.ID, DelegationReply{State: DelegationDone, Summary: "x", Tasks: []string{"task-12"}, By: "coordinator"}, replyAt, nil); err != nil {
		t.Fatal(err)
	}
	if _, code, err := x.run(`{"v":1,"summary":"x"}`, "reply", x.d.ID, "--amend", "--result", "-"); code != qmpExitInvalid {
		t.Fatalf("amend keeping the placeholder: exit %d, %v", code, err)
	}
	fix := `{"v":1,"summary":"Merged the chart bump; the deploy is the next step.","next":["Deploy it."]}`
	if _, code, err := x.run(fix, "reply", x.d.ID, "--amend", "--result", "-"); err != nil || code != 0 {
		t.Fatalf("amend: exit %d, %v", code, err)
	}
	got, raw := x.statusJSON(x.d.ID)
	if got.Summary != "Merged the chart bump; the deploy is the next step." || got.Result == nil || got.Result.Outcome != DelegationDone ||
		!slices.Equal(got.Result.Tasks, []string{"task-12"}) || !slices.Equal(got.Tasks, []string{"task-12"}) || !slices.Equal(got.Result.Next, []string{"Deploy it."}) {
		t.Fatalf("after amending a prose result = %s", raw)
	}
	events, _ := readDelegationEvents(x.d.ID)
	if events[2].Summary != "x" || events[2].Result != nil {
		t.Fatalf("the prose reply's record changed: %+v", events[2])
	}
	// A repeated prose reply on a finished delegation says how to correct it.
	out, code, err := x.run("", "reply", x.d.ID, "--status", "done", "--summary", "Merged the chart bump and closed the task.", "--tasks", "task-12")
	if err != nil || code != 0 || !strings.Contains(out, "already done: this reply recorded nothing new") || !strings.Contains(out, "--amend --result -") {
		t.Fatalf("repeat reply: %q, %v", out, err)
	}
}

// An amend needs a finished, uncanceled delegation.
func TestCoordinatorReplyAmendNeedsAFinishedDelegation(t *testing.T) {
	x := newResultFixture(t)
	patch := `{"v":1,"summary":"The PR is open, green and approved; nothing merged."}`
	_, code, err := x.run(patch, "reply", x.d.ID, "--amend", "--result", "-")
	if qe, ok := asQMPError(err); code != qmpExitInvalid || !ok || qe.Details["state"] != DelegationRunning || !strings.Contains(err.Error(), "finish it with a reply first") {
		t.Fatalf("amend of a running delegation: exit %d, %v", code, err)
	}
	if _, code, err := x.run("", "reply", x.d.ID, "--status", "canceled", "--summary", "never mind"); err != nil || code != 0 {
		t.Fatal(err)
	}
	_, code, err = x.run(patch, "reply", x.d.ID, "--amend", "--result", "-")
	if code != qmpExitInvalid || !strings.Contains(err.Error(), "a canceled delegation has no result to amend") {
		t.Fatalf("amend of a canceled delegation: exit %d, %v", code, err)
	}
	if got, _ := GetDelegation(x.d.ID); got.Result != nil || !got.Canceled {
		t.Fatalf("canceled = %+v", got)
	}
}

// Concurrent identical amends record one.
func TestAmendDelegationConcurrentOnce(t *testing.T) {
	x := newResultFixture(t)
	res := mustParseResult(t, validResult)
	if _, err := ReplyDelegation(x.d.ID, DelegationReply{Result: &res}, replyAt, nil); err != nil {
		t.Fatal(err)
	}
	patch := map[string]json.RawMessage{"summary": json.RawMessage(`"The PR is open, green and approved; nothing merged."`)}
	errs := make(chan error, 12)
	changed := make(chan int, 12)
	for range 12 {
		go func() {
			_, c, err := AmendDelegation(x.d.ID, DelegationAmend{Patch: patch, By: "coordinator", Validate: checkRunResultFloors}, time.Time{})
			errs <- err
			changed <- len(c)
		}()
	}
	n := 0
	for range 12 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if <-changed > 0 {
			n++
		}
	}
	events, _ := readDelegationEvents(x.d.ID)
	amends := 0
	for _, e := range events {
		if e.Amended {
			amends++
		}
	}
	if n != 1 || amends != 1 {
		t.Fatalf("%d amends reported a change, %d recorded; want 1", n, amends)
	}
}

// `status <id>` reports one delegation, open or finished; anything that is
// not a delegation id keeps today's usage error.
func TestDelegationStatusOne(t *testing.T) {
	x := newResultFixture(t)
	out, _, err := x.run("", "desk", "status", x.d.ID)
	if err != nil || !strings.Contains(out, x.d.ID+" running") || !strings.Contains(out, "task task-12") {
		t.Fatalf("open status = %q, %v", out, err)
	}
	if _, code, err := x.run(validResult, "reply", x.d.ID, "--result", "-"); err != nil || code != 0 {
		t.Fatal(err)
	}
	for _, cli := range []string{"desk", "coordinator"} {
		args := []string{"status", x.d.ID}
		if cli == "desk" {
			args = append([]string{"desk"}, args...)
		}
		out, _, err = x.run("", args...)
		for _, want := range []string{x.d.ID + " done ", "\n  done: The PR is open and green", "change: pr https://github.com/example/app/pull/41 open abc1234 (asserted)", "artifact: reports/ingress/plan.md", "next: Review and merge when ready."} {
			if err != nil || !strings.Contains(out, want) {
				t.Errorf("%s status lacks %q: %q, %v", cli, want, out, err)
			}
		}
	}
	if _, raw := x.statusJSON(x.d.ID); strings.Count(raw, "\n") != 1 || strings.Contains(raw, `"events"`) {
		t.Fatalf("status --json = %q; want one line without the event log", raw)
	}
	if _, _, err := x.run("", "desk", "status", "dlg-ffffffffffff"); !errors.Is(err, errDelegationNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	if _, _, err := x.run("", "desk", "status", "dlg-nope"); err == nil || !strings.Contains(err.Error(), "want dlg-<12 hex>") {
		t.Fatalf("malformed id: %v", err)
	}
	for _, args := range [][]string{{"desk", "status", "extra"}, {"desk", "status", x.d.ID, "extra"}} {
		if _, _, err := x.run("", args...); err == nil || err.Error() != "usage: quartermaster desk status [--json]" {
			t.Fatalf("%q: %v", args, err)
		}
	}
}

func TestRunResultFloors(t *testing.T) {
	long := "Opened the pull request; checks are green."
	for name, tc := range map[string]struct {
		r      RunResult
		floors []string
	}{
		"x":                     {RunResult{Outcome: "done", Summary: "x"}, []string{runFloorSummary, runFloorDoneNamesWork}},
		"done with tasks":       {RunResult{Outcome: "done", Summary: long, Tasks: []string{"b-1"}}, nil},
		"done with changes":     {RunResult{Outcome: "done", Summary: long, Changes: []RunChange{{Kind: "pr"}}}, nil},
		"done with artifacts":   {RunResult{Outcome: "done", Summary: long, Artifacts: []RunArtifact{{Path: "a.md"}}}, nil},
		"done nothing changed":  {RunResult{Outcome: "done", Summary: long, NothingChanged: true}, nil},
		"done names nothing":    {RunResult{Outcome: "done", Summary: long}, []string{runFloorDoneNamesWork}},
		"blocked no error":      {RunResult{Outcome: "blocked", Summary: long}, []string{runFloorBlockedError}},
		"blocked blank error":   {RunResult{Outcome: "blocked", Summary: long, Error: "  "}, []string{runFloorBlockedError}},
		"blocked with error":    {RunResult{Outcome: "blocked", Summary: long, Error: "exit 1"}, nil},
		"needs_tj question":     {RunResult{Outcome: "needs_tj", Summary: "Which region should the cluster move to?"}, nil},
		"needs_tj run command":  {RunResult{Outcome: "needs_tj", Summary: "RUN: gh auth login --hostname github.com"}, nil},
		"needs_tj short":        {RunResult{Outcome: "needs_tj", Summary: "region?"}, []string{runFloorSummary, runFloorNeedsTJQuestion}},
		"needs_tj short listed": {RunResult{Outcome: "needs_tj", Summary: "region?", OpenDecisions: []string{"dec-7f3a9c0b1d2e"}}, []string{runFloorSummary}},
		"two long words":        {RunResult{Outcome: "done", Summary: "Supercalifragilistic expialidocious", NothingChanged: true}, []string{runFloorSummary}},
		"short three words":     {RunResult{Outcome: "done", Summary: "it is done", NothingChanged: true}, []string{runFloorSummary}},
		"verified by replier":   {RunResult{Outcome: "done", Summary: long, NothingChanged: true, Verified: []RunVerification{{Field: "x", By: "ticker", At: t0}}}, []string{runFloorVerified}},
		// The supervisor's own ending records through the store unchecked,
		// but would clear the summary floor anyway.
		"supervisor ending": {RunResult{Outcome: "blocked", Summary: "pi refused the delegation 5 times", Error: "refused"}, nil},
	} {
		var got []string
		for _, f := range runResultFloors(tc.r) {
			got = append(got, f.Floor)
		}
		if !slices.Equal(got, tc.floors) {
			t.Errorf("%s: floors %v, want %v", name, got, tc.floors)
		}
		err := checkRunResultFloors(tc.r)
		if qe, ok := asQMPError(err); (tc.floors == nil) != (err == nil) || (err != nil && (!ok || qe.Code != qmpInvalidResult || qe.ExitCode() != 10 || qe.Details["floor"] != tc.floors[0])) {
			t.Errorf("%s: check = %v", name, err)
		}
	}
	for _, p := range runResultPlaceholders {
		for _, s := range []string{p, strings.ToUpper(p), "  " + p + "  "} {
			if msg := runSummaryFloor(s); !strings.Contains(msg, "is a placeholder") {
				t.Errorf("summary %q: %q", s, msg)
			}
		}
	}
}

func TestNormalizeRunResult(t *testing.T) {
	r, err := normalizeRunResult(RunResult{
		Outcome: " Done ", Summary: "  Opened it.  ", Tasks: []string{" b-1", "", "b-1", "b-2"},
		Changes:       []RunChange{{Kind: " pr ", URL: " https://example.com/pull/1 ", State: "open"}},
		Artifacts:     []RunArtifact{{Path: "a.md", SHA256: strings.Repeat("AB", 32)}},
		OpenDecisions: []string{" dec-7f3a9c0b1d2e ", "", "dec-7f3a9c0b1d2e"},
		Next:          []string{"  step one  ", " "},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := RunResult{
		Outcome: "done", Summary: "Opened it.", Tasks: []string{"b-1", "b-2"},
		Changes:       []RunChange{{Kind: "pr", URL: "https://example.com/pull/1", State: "open", Source: runResultSourceAsserted}},
		Artifacts:     []RunArtifact{{Path: "a.md", SHA256: strings.Repeat("ab", 32)}},
		OpenDecisions: []string{"dec-7f3a9c0b1d2e"},
		Next:          []string{"step one"},
	}
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("normalized = %+v\nwant %+v", r, want)
	}
	again, err := normalizeRunResult(r)
	if err != nil || !reflect.DeepEqual(again, r) {
		t.Fatalf("normalizing twice changed it: %+v, %v", again, err)
	}
	many := make([]string, runResultMaxItems+1)
	for i := range many {
		many[i] = "b-1"
	}
	for name, tc := range map[string]struct {
		r     RunResult
		field string
	}{
		"outcome":     {RunResult{Outcome: "running", Summary: "s"}, "outcome"},
		"bead":        {RunResult{Outcome: "done", Tasks: []string{"no spaces"}}, "tasks"},
		"kind":        {RunResult{Outcome: "done", Changes: []RunChange{{URL: "u"}}}, "changes[0].kind"},
		"source":      {RunResult{Outcome: "done", Changes: []RunChange{{Kind: "pr", Source: "checked"}}}, "changes[0].source"},
		"path":        {RunResult{Outcome: "done", Artifacts: []RunArtifact{{SHA256: "x"}}}, "artifacts[0].path"},
		"sha256":      {RunResult{Outcome: "done", Artifacts: []RunArtifact{{Path: "a", SHA256: "abc"}}}, "artifacts[0].sha256"},
		"nul":         {RunResult{Outcome: "done", Summary: "a\x00b"}, "summary"},
		"long":        {RunResult{Outcome: "done", Summary: strings.Repeat("s", delegationMaxTextRunes+1)}, "summary"},
		"too many":    {RunResult{Outcome: "done", Tasks: many}, "tasks"},
		"oversize":    {RunResult{Outcome: "done", Next: slices.Repeat([]string{strings.Repeat("n", 1000)}, 70)}, "result"},
		"verify none": {RunResult{Outcome: "done", Verified: []RunVerification{{Field: "beads"}}}, "verified[0]"},
	} {
		_, err := normalizeRunResult(tc.r)
		if qe, ok := asQMPError(err); !ok || qe.Code != qmpInvalidRequest || qe.Details["field"] != tc.field {
			t.Errorf("%s: %v, want invalid_request on %s", name, err, tc.field)
		}
	}
}

// An amend's patch: fields replace, null clears, unknown fields are
// ignored, and a checker's confirmation of a changed field is dropped.
func TestAmendRunResult(t *testing.T) {
	base := RunResult{Outcome: "done", Summary: "Opened the pull request; checks are green.", Tasks: []string{"b-1"},
		Changes: []RunChange{{Kind: "pr", State: "open", Source: runResultSourceAsserted}}, Next: []string{"merge"},
		Verified: []RunVerification{{Field: "changes[0].state", By: "ticker", At: t0}, {Field: "beads", By: "verifier", At: t0}}}
	got, changed, err := amendRunResult(base, map[string]json.RawMessage{
		"changes": json.RawMessage(`[{"kind":"pr","state":"merged"}]`), "next": json.RawMessage(`null`), "unknown": json.RawMessage(`1`), "beads": json.RawMessage(`[" b-1 "]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(changed, []string{"changes", "next", "verified"}) || got.Next != nil || got.Changes[0].State != "merged" ||
		len(got.Verified) != 1 || got.Verified[0].Field != "beads" || got.Summary != base.Summary {
		t.Fatalf("amended = %+v, changed %v", got, changed)
	}
	same, changed, err := amendRunResult(base, map[string]json.RawMessage{"summary": json.RawMessage(`"  Opened the pull request; checks are green.  "`)})
	if err != nil || len(changed) != 0 || !runResultEqual(same, base) {
		t.Fatalf("an identical patch = %+v, changed %v, %v", same, changed, err)
	}
}

// A store reply with a result takes its prose from the result, and only
// a terminal record or an amend after one carries it into the fold.
func TestReplyDelegationWithResult(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "bump the chart"})
	res := RunResult{Outcome: "blocked", Summary: " The remote refused the push. ", Error: "protected", Tasks: []string{"b-1", "b-1"}}
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Result: &res}, time.Time{}, nil); !errors.Is(err, errDelegation) {
		t.Fatalf("state differing from the outcome: %v", err)
	}
	got, err := ReplyDelegation(d.ID, DelegationReply{Summary: "ignored", Result: &res}, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != DelegationBlocked || got.Summary != "The remote refused the push." || got.Error != "protected" || !slices.Equal(got.Tasks, []string{"b-1"}) ||
		got.Result == nil || got.Result.Summary != got.Summary {
		t.Fatalf("reply = %+v", got)
	}
	other := RunResult{Outcome: "blocked", Summary: "A different retelling of the push failure.", Error: "x"}
	again, err := ReplyDelegation(d.ID, DelegationReply{Result: &other}, time.Time{}, nil)
	if err != nil || !again.Deduped || again.Result.Summary != "The remote refused the push." {
		t.Fatalf("repeat = %+v, %v; want the first result kept", again, err)
	}

	spec := DelegationSpec{ID: "dlg-aaaaaaaaaaaa", Goal: "g", CreatedAt: time.Unix(0, 0).UTC()}
	at := time.Unix(100, 0).UTC()
	r := &RunResult{Outcome: "done", Summary: "first result, long enough", Tasks: []string{"b-1"}}
	amended := &RunResult{Outcome: "done", Summary: "amended result, long enough", NothingChanged: true}
	fold := foldDelegation(spec, []DelegationEvent{
		{At: at, State: DelegationQueued},
		{At: at.Add(time.Second), Amended: true, Summary: "too early", Result: amended},
		{At: at.Add(2 * time.Second), State: DelegationDone, Summary: r.Summary, Tasks: r.Tasks, Result: r},
		{At: at.Add(3 * time.Second), Amended: true, Summary: "wrong outcome", Result: &RunResult{Outcome: "blocked", Summary: "wrong outcome"}},
		{At: at.Add(4 * time.Second), Amended: true, Summary: amended.Summary, Result: amended},
		{At: at.Add(5 * time.Second), Notified: true},
	})
	if fold.Summary != amended.Summary || fold.Tasks != nil || !fold.Result.NothingChanged || !fold.FinishedAt.Equal(at.Add(2*time.Second)) ||
		!fold.UpdatedAt.Equal(at.Add(4*time.Second)) || fold.State != DelegationDone || !fold.Notified {
		t.Fatalf("fold = %+v", fold)
	}
	canceled := foldDelegation(spec, []DelegationEvent{
		{At: at, State: DelegationBlocked, Canceled: true, Summary: "never mind"},
		{At: at.Add(time.Second), Amended: true, Summary: "s", Result: &RunResult{Outcome: "blocked", Summary: "s"}},
	})
	if canceled.Result != nil || canceled.Summary != "never mind" {
		t.Fatalf("an amend counted on a canceled delegation: %+v", canceled)
	}
}

// An amended record is skipped by a reader that knows nothing of results
// (an older binary, rolled back to), and one without its result is
// skipped by this one.
func TestAmendedRecordsReadCompatibly(t *testing.T) {
	delegationStateDir(t)
	d := mustCreateDelegation(t, DelegationRequest{Goal: "g"})
	if _, err := ReplyDelegation(d.ID, DelegationReply{State: DelegationDone, Summary: "first", Tasks: []string{"b-1"}}, time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(delegationEventsPath(d.ID), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"at":"2027-01-05T00:00:00Z","amended":true,"summary":"no result"}` + "\n")
	f.Close()
	if got, _ := GetDelegation(d.ID); got.Summary != "first" || len(got.Events) != 2 {
		t.Fatalf("an amended record without a result counted: %+v", got)
	}
	// What the reader before results kept: a state, or a notified marker.
	type legacyEvent struct {
		State    string `json:"state,omitempty"`
		Notified bool   `json:"notified,omitempty"`
	}
	line, _ := json.Marshal(DelegationEvent{At: t0, Amended: true, Summary: "s", Result: &RunResult{Outcome: "done", Summary: "s"}})
	var old legacyEvent
	if err := json.Unmarshal(line, &old); err != nil || old.State != "" || old.Notified {
		t.Fatalf("an older reader would keep %s", line)
	}
}

func TestRunResultFieldsMatchJSONTags(t *testing.T) {
	typ := reflect.TypeFor[RunResult]()
	var tags []string
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if n := compatjson.NewKey(name); n != "" {
			name = n // the tag is the reader's; the writer names it anew
		}
		tags = append(tags, name)
	}
	if !slices.Equal(tags, runResultFields) {
		t.Fatalf("RunResult JSON fields %v, runResultFields %v", tags, runResultFields)
	}
}
