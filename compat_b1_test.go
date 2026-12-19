package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

// compatOldEqual reports whether got matches want, a fixture an older build
// wrote: equal bytes, or equal JSON once both sides carry the names step B2
// of GitHub issue 434 writes. The fixtures stay in the old spelling on
// purpose, because they are also the evidence that an old file still loads.
func compatOldEqual(got, want []byte) bool {
	if bytes.Equal(got, want) {
		return true
	}
	g, gok := rewriteTaskNamesJSON(got)
	w, wok := rewriteTaskNamesJSON(want)
	return gok && wok && bytes.Equal(g, w)
}

// Steps B1 and B2 of GitHub issue 434. B1 wrote both names everywhere a name
// is stored or crosses a process; B2 drops the old name from every writer
// while readers go on accepting it, switches the values that could not be
// doubled, and rewrites the state files once. These tests pin the old
// fixtures still loading, the writers carrying only the new name, and the
// digests not moving in either step.

func TestB2OldFixtureLoadsAndNewWriteCarriesOnlyTheNewName(t *testing.T) {
	// As a build from before B1 wrote it: old keys only, nested too.
	old := []byte(`{"id":"dlg-1","goal":"g","bead":"t-1","created_by":"desk","created_at":"2026-12-19T00:00:00Z","state":"done","terminal":true,"beads":["t-1","t-2"],"result":{"outcome":"done","summary":"s","beads":["t-1"]},"updated_at":"2026-12-19T01:00:00Z"}`)
	var d Delegation
	if err := json.Unmarshal(old, &d); err != nil {
		t.Fatal(err)
	}
	if d.Task != "t-1" || len(d.Tasks) != 2 || d.Result == nil || len(d.Result.Tasks) != 1 {
		t.Fatalf("old fixture: %+v", d)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"task":"t-1"`, `"tasks":["t-1","t-2"]`, `"tasks":["t-1"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("new write has no %s: %s", want, b)
		}
	}
	if strings.Contains(string(b), "bead") {
		t.Errorf("new write still carries an old key: %s", b)
	}
	// The B1 form, both names at once, loads too: state written between the
	// two steps is the common case at install time.
	var both Delegation
	if err := json.Unmarshal([]byte(`{"task":"t-1","bead":"t-1","tasks":["t-1"],"beads":["t-1"]}`), &both); err != nil || both.Task != "t-1" || len(both.Tasks) != 1 {
		t.Fatalf("both-names fixture: %+v %v", both, err)
	}
	if !compatOldEqual(b, old) {
		t.Errorf("new write is not the old fixture under the new names:\n%s\n%s", b, old)
	}
	// The new name alone reads, and it wins when the two disagree.
	var d2 Delegation
	if err := json.Unmarshal([]byte(`{"task":"t-new","bead":"t-old","tasks":["t-9"]}`), &d2); err != nil {
		t.Fatal(err)
	}
	if d2.Task != "t-new" || len(d2.Tasks) != 1 || d2.Tasks[0] != "t-9" {
		t.Fatalf("new name should win: %+v", d2)
	}
}

func TestB1EmbeddedFieldsSurvive(t *testing.T) {
	// A promoted MarshalJSON would hide the outer fields of these.
	b, _ := json.Marshal(WorkRunWaitEnvelope{TimedOut: true})
	if !strings.Contains(string(b), `"timed_out":true`) {
		t.Errorf("wait envelope lost timed_out: %s", b)
	}
	b, _ = json.Marshal(signalOut{Deduped: true})
	if !strings.Contains(string(b), `"deduped":true`) {
		t.Errorf("signal output lost deduped: %s", b)
	}
	b, _ = json.Marshal(runResultRequest{V: 1, RunResult: RunResult{Outcome: "done", Summary: "s", Tasks: []string{"t-1"}}})
	if !strings.Contains(string(b), `"v":1`) || !strings.Contains(string(b), `"tasks":["t-1"]`) || strings.Contains(string(b), "bead") {
		t.Errorf("result request: %s", b)
	}
	var req runResultRequest
	if err := json.Unmarshal([]byte(`{"v":1,"outcome":"done","summary":"s","tasks":["t-2"]}`), &req); err != nil || req.V != 1 || len(req.Tasks) != 1 {
		t.Errorf("result request read: %+v %v", req, err)
	}
}

func TestB1DigestsDoNotMove(t *testing.T) {
	oldPlan := []byte(`{"bead":"t-1","steps":[{"op":"opaque","text":"true","class":9}]}`)
	p, err := parsePlan(oldPlan)
	if err != nil {
		t.Fatal(err)
	}
	want, err := p.digest()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `"task":"t-1"`) {
		t.Fatalf("stored plan has no new key: %s", b)
	}
	for _, in := range [][]byte{b, []byte(`{"task":"t-1","steps":[{"op":"opaque","text":"true","class":9}]}`)} {
		q, err := parsePlan(in)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := q.digest(); got != want {
			t.Errorf("plan digest moved: %s, want %s (%s)", got, want, in)
		}
	}
	// An idempotency digest is the old view's hash, so a key bound by an
	// older build still matches the same request from this one.
	req := leaseAcquireRequest{V: 1, Resource: "deploy:x", Task: "t-1", TTLSeconds: 60}
	got, err := qmpRequestDigest(req)
	if err != nil {
		t.Fatal(err)
	}
	if want := sha256Hex([]byte(`{"bead":"t-1","resource":"deploy:x","ttl_seconds":60,"v":1}`)); got != want {
		t.Errorf("request digest = %s, want the pre-B1 digest %s", got, want)
	}
}

func TestB2PlanDigestSurvivesTheOpSwitch(t *testing.T) {
	// The sharp edge of B2: the op is a value inside the digested plan, so
	// switching the writer to task.hold would orphan every approval bound to
	// a plan digested under the old op unless the digest view mapped it back.
	// All three stored forms of one plan must keep one digest.
	var want string
	for _, in := range [][]byte{
		[]byte(`{"bead":"t-1","steps":[{"op":"bead.hold","text":"x","class":3}]}`),              // before B1
		[]byte(`{"task":"t-1","bead":"t-1","steps":[{"op":"bead.hold","text":"x","class":3}]}`), // B1
		[]byte(`{"task":"t-1","steps":[{"op":"task.hold","text":"x","class":3}]}`),              // B2
	} {
		p, err := parsePlan(in)
		if err != nil {
			t.Fatal(err)
		}
		if p.Steps[0].Op != opTaskHold {
			t.Fatalf("stored op = %q, want the new spelling", p.Steps[0].Op)
		}
		got, err := p.digest()
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			want = got
			// And it is the pre-B1 digest itself, not merely a stable one.
			if pre := sha256Hex([]byte(`{"bead":"t-1","steps":[{"class":3,"op":"bead.hold","text":"x"}]}`)); got != pre {
				t.Errorf("plan digest = %s, want the pre-B1 digest %s", got, pre)
			}
		} else if got != want {
			t.Errorf("plan digest moved across spellings: %s, want %s (%s)", got, want, in)
		}
	}
	// A key that always said task must not be mapped back just because
	// another type's old key became it, which is why the digest view is
	// type-aware rather than a text substitution.
	type native struct {
		TaskID string `json:"task_id"`
		Task   string `json:"bead,omitempty"`
	}
	b := []byte(`{"task_id":"a","task":"b"}`) // as a B2 writer names them
	if got := string(compatjson.OldViewOf(b, native{})); !strings.Contains(got, `"task_id":"a"`) || !strings.Contains(got, `"bead":"b"`) {
		t.Errorf("digest view rewrote a native task_id: %s", got)
	}
}

func TestB1StrictReadersTakeNewNameAndStayStrict(t *testing.T) {
	if _, err := parsePlan([]byte(`{"task":"t-1","steps":[{"op":"opaque","text":"true"}],"nope":1}`)); err == nil {
		t.Error("plan: an unknown field was accepted")
	}
	in, err := parseQuestionCardInput([]byte(`{"task":"t-1","question":"q?","options":[{"number":1,"label":"a"},{"number":2,"label":"b"}]}`))
	if err != nil || in.Task != "t-1" {
		t.Fatalf("card: %+v %v", in, err)
	}
	if _, err := parseQuestionCardInput([]byte(`{"task":"t-1","question":"q?","options":[],"nope":1}`)); err == nil {
		t.Error("card: an unknown field was accepted")
	}
	if _, err := parseQuestionCardInput([]byte(`{"bead":"t-1","question":"q?","options":[]} {}`)); err == nil {
		t.Error("card: trailing data was accepted")
	}
	req, err := DecodeWorkSubmitRequestJSON([]byte(`{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","task":"t-1","goal":"g"}}`))
	if err != nil || req.Task != "t-1" {
		t.Fatalf("work submit: %+v %v", req, err)
	}
	if _, err := DecodeWorkSubmitRequestJSON([]byte(`{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","task":"t-1","goal":"g","nope":1}}`)); err == nil {
		t.Error("work submit: an unknown field was accepted")
	}
}

func TestB1AmendPatchNewName(t *testing.T) {
	base := RunResult{Outcome: "done", Summary: "did the thing properly", Tasks: []string{"t-1"}}
	merged, changed, err := amendRunResult(base, map[string]json.RawMessage{"tasks": json.RawMessage(`["t-2"]`)})
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Tasks) != 1 || merged.Tasks[0] != "t-2" {
		t.Fatalf("amended tasks: %+v", merged)
	}
	if len(changed) != 1 || changed[0] != tasksKey {
		t.Errorf("changed fields = %v, want the new name once", changed)
	}
}

func TestB1FlagsAndEnvironment(t *testing.T) {
	for _, args := range [][]string{{"--task", "t-1"}, {"-task=t-1"}} {
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		v := taskFlag(fs, "the task")
		if err := fs.Parse(args); err != nil || *v != "t-1" {
			t.Errorf("%v: %q %v", args, *v, err)
		}
	}
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	taskFlag(fs, "the task")
	// The old flag is gone, not an alias: nothing stored names a flag, and
	// the live callers were checked before B2 dropped it.
	if err := fs.Parse([]string{"--bead", "t-1"}); err == nil {
		t.Error("--bead was accepted")
	}
	fs2 := flag.NewFlagSet("x", flag.ContinueOnError)
	fs2.SetOutput(io.Discard)
	tasksFlag(fs2, "the tasks")
	if err := fs2.Parse([]string{"--beads", "t-1"}); err == nil {
		t.Error("--beads was accepted")
	}
	var buf bytes.Buffer
	fs.SetOutput(&buf)
	fs.Usage()
	if strings.Contains(buf.String(), "-bead") || !strings.Contains(buf.String(), "-task") {
		t.Errorf("usage should show only the new flag:\n%s", buf.String())
	}
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := workerTaskEnv(get(map[string]string{compatEnvTask: "t-old"})); got != "t-old" {
		t.Errorf("old variable: %q", got)
	}
	if got := workerTaskEnv(get(map[string]string{envTask: "t-new", compatEnvTask: "t-old"})); got != "t-new" {
		t.Errorf("new variable should win: %q", got)
	}
	if got := taskEnvAssigns("t-1"); !reflect.DeepEqual(got, []string{"QUARTERMASTER_TASK=t-1"}) {
		t.Errorf("worker environment: %v", got)
	}
}

func TestB1ValuesAndKeyValue(t *testing.T) {
	// Writers switched; readers and filters take either, because the log
	// and the inbox hold values from both sides of the step.
	if !isTaskClosedKind("task_closed") || !isTaskClosedKind(compatEventTaskClosed) {
		t.Error("task-closed kind")
	}
	for _, spelling := range []string{"task.close", compatOpTaskClose} {
		f, err := validateEventFilter(EventFilter{Kinds: []string{spelling}})
		if err != nil || len(f.Kinds) != 2 || !f.matches(qmpEvent{Kind: "task.close"}) || !f.matches(qmpEvent{Kind: compatOpTaskClose}) {
			t.Errorf("kind filter for %s should match both spellings: %+v %v", spelling, f, err)
		}
	}
	// A prefix stays as written: task.* is a family of its own.
	if f, err := validateEventFilter(EventFilter{Kinds: []string{"task.*"}}); err != nil || len(f.Kinds) != 1 {
		t.Errorf("prefix filter: %+v %v", f, err)
	}
	if _, err := parsePlan([]byte(`{"task":"t-1","steps":[{"op":"task.close"}]}`)); err == nil {
		t.Error("task.close was not refused the way the old spelling is")
	}
	for _, in := range []string{`{"task":"t-1","steps":[{"op":"task.hold","text":"x"}]}`, `{"bead":"t-1","steps":[{"op":"bead.hold","text":"x"}]}`} {
		p, err := parsePlan([]byte(in))
		if err != nil || p.Steps[0].Op != opTaskHold {
			t.Errorf("plan op should be stored in the new spelling: %+v %v", p, err)
		}
	}
	if got := newWireValue(compatOutsideTaskScope); got != outsideTaskScope {
		t.Errorf("error code: %q", got)
	}
	if c := defaultInboxCondition(Event{Kind: EventUnblocked, Task: "t-1"}); c.Kind != eventTaskClosed {
		t.Errorf("clear condition should be written in the new spelling: %+v", c)
	}
	out := formatQMStatus(QMStatus{Req: "r", State: "done", Task: "t-1", TaskStatus: "closed", Job: "j"})
	for _, want := range []string{"task=t-1\n", "task_status=closed\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("qm-status has no %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "bead") {
		t.Errorf("qm-status still prints an old key:\n%s", out)
	}
}

func TestB1HTTPQueryAndMCP(t *testing.T) {
	q, err := parseTapV1Query("task=t-new&bead=t-old&limit=5", compatTaskKey, "limit")
	if err != nil || q[compatTaskKey] != "t-new" {
		t.Fatalf("query: %v %v", q, err)
	}
	if _, err := parseTapV1Query("task=t-1", "limit"); err == nil {
		t.Error("a task filter was accepted where the endpoint has none")
	}
	_, raw, keys, rpcErr := parseMCPToolCallParams(map[string]json.RawMessage{
		"name":      json.RawMessage(`"qm_run_reply"`),
		"arguments": json.RawMessage(`{"run_id":"r","tasks":["t-1"],"result":{"outcome":"done","summary":"s","tasks":["t-2"]}}`),
	})
	if rpcErr != nil {
		t.Fatal(rpcErr.Message)
	}
	if _, ok := keys[compatTasksKey]; !ok || strings.Contains(string(raw), `"tasks"`) {
		t.Errorf("MCP arguments were not read under the old keys: %s", raw)
	}
	defs := buildMCPToolDefs(mcpProfile{AllowedTools: []string{"qm_lease_acquire", "qm_query"}})
	for _, d := range defs {
		props, _ := d.InputSchema["properties"].(map[string]any)
		if props[taskKey] == nil || props[compatTaskKey] != nil {
			t.Errorf("%s schema should teach only the new name: %v", d.Name, props)
		}
		if req, _ := d.InputSchema["required"].([]string); strings.Contains(strings.Join(req, ","), compatTaskKey) {
			t.Errorf("%s still requires the old name: %v", d.Name, req)
		}
	}
}

// Every named struct with a renamed JSON key writes the new name and reads either. The list in
// compat_json.go is long and hand-kept, so this scan is what stops a new type
// from quietly shipping the old key.
func TestB2EveryRenamedJSONTypeHasAMarshaler(t *testing.T) {
	for _, dir := range []string{".", "internal/store", "tools/deeprel-target"} {
		renamed, marshalers := map[string]string{}, map[string]bool{}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok {
							continue
						}
						st, ok := ts.Type.(*ast.StructType)
						if !ok {
							continue
						}
						for _, field := range st.Fields.List {
							if field.Tag == nil {
								continue
							}
							tag, _ := strconv.Unquote(field.Tag.Value)
							if key, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ","); compatjson.NewKey(key) != "" {
								renamed[ts.Name.Name] = name
							}
						}
					}
				case *ast.FuncDecl:
					if d.Recv != nil && d.Name.Name == "MarshalJSON" && len(d.Recv.List) == 1 {
						recv := d.Recv.List[0].Type
						if star, ok := recv.(*ast.StarExpr); ok {
							recv = star.X
						}
						if id, ok := recv.(*ast.Ident); ok {
							marshalers[id.Name] = true
						}
					}
				}
			}
		}
		for name, file := range renamed {
			if !marshalers[name] {
				t.Errorf("%s: %s (%s) has a renamed JSON key and no MarshalJSON; add it to compat_json.go, or say in that file why it writes one name", dir, name, file)
			}
		}
	}
}

func TestB2StateRewriteRunsOnceAndLeavesArchivesAlone(t *testing.T) {
	root := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", root)
	write := func(rel, body string) string {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
		return path
	}
	plan := write("plans/abc.json", `{"bead":"t-1","steps":[{"op":"bead.hold","text":"bead_closed","class":3}]}`+"\n")
	both := write("state.json", `{"task":"t-new","bead":"t-old","bead_status":"open","clears":{"kind":"bead_closed","bead":"t-1"},"n":9007199254740993}`)
	log := write("events/log.jsonl", "{\"bead\":\"t-1\"}\nnot json\n\n{\"kind\":\"bead_note\",\"field\":\"beads\"}\n")
	archive := write("inbox/archive.json", `{"bead":"t-1"}`)
	transcript := write("rpc/t-1/session.json", `{"bead":"t-1"}`)
	broken := write("cards/broken.json", `{"bead":`)
	if msgs := rewriteTaskNamesOnce(); len(msgs) != 1 {
		t.Fatalf("rewrite messages: %v", msgs)
	}
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read(plan); !strings.Contains(got, `"task":"t-1"`) || !strings.Contains(got, `"op":"task.hold"`) || !strings.Contains(got, `"text":"bead_closed"`) {
		t.Errorf("plan should carry new keys and ops but keep prose: %s", got)
	}
	// The rewritten plan keeps the digest it had under the old names.
	p, err := parsePlan([]byte(read(plan)))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := p.digest(); got != sha256Hex([]byte(`{"bead":"t-1","steps":[{"class":3,"op":"bead.hold","text":"bead_closed"}]}`)) {
		t.Errorf("rewritten plan digest moved: %s", got)
	}
	if got := read(both); strings.Contains(got, "bead") || !strings.Contains(got, `"task":"t-new"`) || !strings.Contains(got, "9007199254740993") || !strings.Contains(got, `"kind":"task_closed"`) {
		t.Errorf("both-names state: %s", got)
	}
	if got := read(log); !strings.Contains(got, "not json") || !strings.Contains(got, `"task":"t-1"`) || !strings.Contains(got, `"kind":"task_note"`) || !strings.Contains(got, `"field":"tasks"`) {
		t.Errorf("jsonl should rewrite lines it can and keep the rest: %s", got)
	}
	for _, path := range []string{archive, transcript, broken} {
		if got := read(path); !strings.Contains(got, "bead") {
			t.Errorf("%s should keep its original bytes: %s", path, got)
		}
	}
	if fi, _ := os.Stat(plan); fi.Mode().Perm() != 0o640 {
		t.Errorf("rewrite changed the mode: %v", fi.Mode())
	}
	// Once: the marker stops a second pass, even over a file that appears later.
	late := write("cards/late.json", `{"bead":"t-2"}`)
	if msgs := rewriteTaskNamesOnce(); len(msgs) != 0 || !strings.Contains(read(late), "bead") {
		t.Errorf("second run should do nothing: %v %s", msgs, read(late))
	}
	// And without the marker the work is idempotent, which is what makes an
	// interrupted first run safe to repeat.
	if err := os.Remove(filepath.Join(root, taskNamesMarker)); err != nil {
		t.Fatal(err)
	}
	before := read(plan)
	rewriteTaskNamesOnce()
	if read(plan) != before || strings.Contains(read(late), "bead") {
		t.Errorf("repeat should be a no-op for done files and finish the rest")
	}
}

func TestB2RewriteWaitsForADaemonStart(t *testing.T) {
	// An install restarts the daemons; a read or a refused submission
	// promises to leave the state directory as it found it.
	for _, args := range [][]string{{"ticker", "run"}, {"executor", "run"}, {"tap", "serve"}, {"headless", "watch"}, {"headless", "run"}, {"desk", "daemon", "serve-desk"}} {
		if !isDaemonStart(args) {
			t.Errorf("%v should run the rewrite", args)
		}
	}
	for _, args := range [][]string{{"work", "submit"}, {"task", "list"}, {"ticker", "status"}, {"desk"}, nil} {
		if isDaemonStart(args) {
			t.Errorf("%v must not rewrite state", args)
		}
	}
}

func TestB2TaskSocketFallsBackToTheOldDirectory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", root)
	if got := taskSocket("t-1"); !strings.Contains(got, filepath.Join("run", "tasks")) {
		t.Fatalf("new sockets belong under run/tasks: %s", got)
	}
	if got := taskSocketToDial("t-1"); got != taskSocket("t-1") {
		t.Errorf("with no socket anywhere, dial the new path: %s", got)
	}
	old := filepath.Join(runDir(), compatTasksKey, "t-1.sock")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := taskSocketToDial("t-1"); got != old {
		t.Errorf("an executor from before B2 should still be reachable: %s", got)
	}
	if err := os.MkdirAll(filepath.Dir(taskSocket("t-1")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskSocket("t-1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := taskSocketToDial("t-1"); got != taskSocket("t-1") {
		t.Errorf("the new socket should win: %s", got)
	}
}
