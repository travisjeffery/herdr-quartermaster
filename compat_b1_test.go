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
// wrote, as that build reads it: equal bytes, or equal JSON once the new
// names step B1 of GitHub issue 434 writes beside the old ones are left out.
func compatOldEqual(got, want []byte) bool {
	return bytes.Equal(got, want) || bytes.Equal(compatjson.OldView(got), compatjson.OldView(want))
}

// Step B1 of GitHub issue 434: a task has both names everywhere a name is
// stored or crosses a process, so a build from before B1 and this one can
// share state. These tests pin the two directions and the surfaces that
// cannot simply double a key.

func TestB1OldFixtureLoadsAndNewWriteSatisfiesOldReader(t *testing.T) {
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
	for _, want := range []string{`"task":"t-1"`, `"bead":"t-1"`, `"tasks":["t-1","t-2"]`, `"beads":["t-1","t-2"]`, `"tasks":["t-1"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("new write has no %s: %s", want, b)
		}
	}
	// A reader that knows only the old names, written out here so it cannot
	// drift with the production type.
	var oldReader struct {
		Task   string   `json:"bead"`
		Tasks  []string `json:"beads"`
		Result struct {
			Tasks []string `json:"beads"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b, &oldReader); err != nil {
		t.Fatal(err)
	}
	if oldReader.Task != "t-1" || len(oldReader.Tasks) != 2 || len(oldReader.Result.Tasks) != 1 {
		t.Fatalf("old-only reader: %+v", oldReader)
	}
	if !compatOldEqual(b, old) {
		t.Errorf("new write is not the old fixture plus new names:\n%s\n%s", b, old)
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
	if !strings.Contains(string(b), `"v":1`) || !strings.Contains(string(b), `"tasks":["t-1"]`) || !strings.Contains(string(b), `"beads":["t-1"]`) {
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
	if len(changed) != 1 || changed[0] != compatTasksKey {
		t.Errorf("changed fields = %v, want the old name once", changed)
	}
}

func TestB1FlagsAndEnvironment(t *testing.T) {
	for _, args := range [][]string{{"--task", "t-1"}, {"--bead", "t-1"}, {"--task", "t-1", "--bead", "t-1"}} {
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
	if err := fs.Parse([]string{"--task", "t-1", "--bead", "t-2"}); err == nil {
		t.Error("disagreeing --task and --bead were accepted")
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
	if got := taskEnvAssigns("t-1"); !reflect.DeepEqual(got, []string{"QUARTERMASTER_TASK=t-1", "QUARTERMASTER_BEAD=t-1"}) {
		t.Errorf("worker environment: %v", got)
	}
}

func TestB1ValuesAndKeyValue(t *testing.T) {
	// Writers keep the old spelling; readers and filters take either.
	if !isTaskClosedKind("task_closed") || !isTaskClosedKind(compatEventTaskClosed) {
		t.Error("task-closed kind")
	}
	f, err := validateEventFilter(EventFilter{Kinds: []string{"task.close"}})
	if err != nil || len(f.Kinds) != 1 || f.Kinds[0] != compatOpTaskClose {
		t.Errorf("kind filter: %+v %v", f, err)
	}
	if _, err := parsePlan([]byte(`{"task":"t-1","steps":[{"op":"task.close"}]}`)); err == nil {
		t.Error("task.close was not refused the way the old spelling is")
	}
	p, err := parsePlan([]byte(`{"task":"t-1","steps":[{"op":"task.hold","text":"x"}]}`))
	if err != nil || p.Steps[0].Op != compatOpTaskHold {
		t.Errorf("plan op should be stored in the old spelling: %+v %v", p, err)
	}
	if got := canonicalWireValue("outside_task_scope"); got != compatOutsideTaskScope {
		t.Errorf("error code: %q", got)
	}
	out := formatQMStatus(QMStatus{Req: "r", State: "done", Task: "t-1", TaskStatus: "closed", Job: "j"})
	for _, want := range []string{"task=t-1\n", "bead=t-1\n", "task_status=closed\n", "bead_status=closed\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("qm-status has no %q:\n%s", want, out)
		}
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
		if props[taskKey] == nil || props[compatTaskKey] == nil {
			t.Errorf("%s schema should carry both names: %v", d.Name, props)
		}
		if req, _ := d.InputSchema["required"].([]string); strings.Contains(strings.Join(req, ","), compatTaskKey) {
			t.Errorf("%s still requires the old name: %v", d.Name, req)
		}
	}
}

// Every named struct with a renamed JSON key writes both names. The list in
// compat_json.go is long and hand-kept, so this scan is what stops a new type
// from quietly shipping the old key alone.
func TestB1EveryRenamedJSONTypeWritesBothNames(t *testing.T) {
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
