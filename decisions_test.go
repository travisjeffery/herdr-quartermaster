package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// decisionFake is one bead and its worker behind a mutex: what asks,
// answers and the ticker did to them. Safe for concurrent use.
type decisionFake struct {
	mu      sync.Mutex
	bead    Bead
	agent   *Agent // nil: no worker running
	notes   []string
	told    []string
	noteErr error
	level   int
}

func newDecisionFake(id, status, notes string) *decisionFake {
	return &decisionFake{
		bead:  Bead{ID: id, Status: status, Notes: notes},
		agent: &Agent{Name: id, Status: "idle", PaneID: "w1:p1"},
		level: 5,
	}
}

func (f *decisionFake) show(id string) (Bead, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.bead.ID {
		return Bead{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
	}
	return f.bead, nil
}

func (f *decisionFake) note(id, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noteErr != nil {
		return f.noteErr
	}
	f.notes = append(f.notes, text)
	f.bead.Notes = strings.TrimPrefix(f.bead.Notes+"\n"+text, "\n")
	return nil
}

func (f *decisionFake) setStatus(id, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bead.Status = status
	return nil
}

// appendRaw is a note the worker writes itself (not through quartermaster).
func (f *decisionFake) appendRaw(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bead.Notes = strings.TrimPrefix(f.bead.Notes+"\n"+text, "\n")
}

func (f *decisionFake) set(fn func(f *decisionFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *decisionFake) snapshot() (Bead, []string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bead, slices.Clone(f.notes), slices.Clone(f.told)
}

func (f *decisionFake) promptEnv() promptEnv {
	return promptEnv{
		show: f.show,
		agent: func(string, string) (*Agent, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.agent == nil {
				return nil, nil
			}
			a := *f.agent
			return &a, nil
		},
		note:      f.note,
		setStatus: f.setStatus,
		tell: func(_ string, _ *Agent, text string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.told = append(f.told, text)
			return nil
		},
		sleep: func(time.Duration) {},
		level: func(string) (int, string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.level, ""
		},
	}
}

func (f *decisionFake) cardEnv(getenv func(string) string) cardEnv {
	return cardEnv{show: f.show, note: f.note, setStatus: f.setStatus, now: func() time.Time { return decisionNow() }, getenv: getenv}
}

func (f *decisionFake) beadEnv() decisionBeadEnv {
	return decisionBeadEnv{show: f.show, note: f.note, setStatus: f.setStatus}
}

// isolateDecisions gives a test its own state directory, an environment
// with no agent harness in it, and the real clock.
func isolateDecisions(t *testing.T) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	prevEnv, prevNow, prevRemote := decisionGetenv, decisionNow, decisionStoreRemote
	decisionGetenv = func(string) string { return "" }
	decisionStoreRemote = func() bool { return false }
	t.Cleanup(func() { decisionGetenv, decisionNow, decisionStoreRemote = prevEnv, prevNow, prevRemote })
}

// envOf is an environment holding exactly kv.
func envOf(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

func workerEnv(bead string) func(string) string { return envOf("QUARTERMASTER_BEAD", bead) }

func askCardJSON(t *testing.T, f *decisionFake, getenv func(string) string, input string, extra ...string) (cardAskOutput, string, error) {
	t.Helper()
	var out strings.Builder
	args := append([]string{"ask", f.bead.ID, "--file", "-", "--json"}, extra...)
	err := cardCmd(defaultConfig(), f.cardEnv(getenv), args, strings.NewReader(input), &out)
	var res cardAskOutput
	if err == nil {
		if jerr := json.Unmarshal([]byte(out.String()), &res); jerr != nil {
			t.Fatalf("card ask output is not JSON: %v\n%s", jerr, out.String())
		}
	}
	return res, out.String(), err
}

func askCard(t *testing.T, f *decisionFake, getenv func(string) string, input string) cardAskOutput {
	t.Helper()
	res, raw, err := askCardJSON(t, f, getenv, input)
	if err != nil {
		t.Fatalf("card ask: %v\n%s", err, raw)
	}
	return res
}

// wantQMP checks err carries the protocol error code and exits with exit.
func wantQMP(t *testing.T, err error, code qmpCode, exit int) *qmpError {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want %s", code)
	}
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != exit {
		t.Fatalf("err = %v, want exit %d", err, exit)
	}
	qe, ok := asQMPError(err)
	if !ok || qe.Code != code {
		t.Fatalf("err = %v, want code %s", err, code)
	}
	return qe
}

// wantEnvelope checks a --json refusal: exit status and the wire form.
func wantEnvelope(t *testing.T, err error, out string, code qmpCode, exit int) map[string]any {
	t.Helper()
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != exit {
		t.Fatalf("err = %v, want exit %d", err, exit)
	}
	var env struct {
		V     int `json:"v"`
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if jerr := json.Unmarshal([]byte(out), &env); jerr != nil || env.V != 1 || env.Error.Code != string(code) {
		t.Fatalf("envelope = %q (%v), want code %s", out, jerr, code)
	}
	return env.Error.Details
}

func beadDecisions(t *testing.T, bead string) []decisionRecord {
	t.Helper()
	recs, err := listDecisions(bead)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func onlyOpenDecision(t *testing.T, bead string) decisionRecord {
	t.Helper()
	var open []decisionRecord
	for _, r := range beadDecisions(t, bead) {
		if r.State == decisionStateOpen {
			open = append(open, r)
		}
	}
	if len(open) != 1 {
		t.Fatalf("%s has %d open decisions, want 1: %+v", bead, len(open), open)
	}
	return open[0]
}

func countPrefix(notes []string, prefix string) int {
	n := 0
	for _, note := range notes {
		for _, l := range strings.Split(note, "\n") {
			if strings.HasPrefix(l, prefix) {
				n++
			}
		}
	}
	return n
}

func answeredEvents(t *testing.T) []journalRecord {
	t.Helper()
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var out []journalRecord
	for _, r := range recs {
		if r.Kind == journalQMP && r.Action == qmpEventDecisionAnswered {
			out = append(out, r)
		}
	}
	return out
}

const stage2Card = `{
  "question": "The stage 2 plan has four in-place updates, not one. Apply it with the three riders, or hold?",
  "details": "The riders are the log pipeline values, the alert routes and the dashboard folder.",
  "class": 7,
  "class_reason": "in-place apply to a production stack",
  "recommendation": {"option": 1, "rationale": "the riders are merged and reviewed"},
  "options": [
    {"label": "Apply the plan with its riders"},
    {"label": "Hold until the riders land separately, then retry"},
    {"label": "Stop the rollout here"}
  ]
}`

// stage2Fixture splits the fixture into its question block
// (with what came before it) and the preview note the worker wrote after.
func stage2Fixture(t *testing.T) (notes, block, preview string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/decisions/stage2.notes")
	if err != nil {
		t.Fatal(err)
	}
	notes = strings.TrimRight(string(raw), "\n")
	i := strings.Index(notes, "\nSTAGE 2 PREVIEW:")
	if i < 0 {
		t.Fatal("the fixture has no preview note")
	}
	return notes, notes[:i], notes[i+1:]
}

// A question block followed by a preview note: the notes no
// longer parse as a structured question, and their free-text fallback
// hashes to something else, yet the record keeps the question live and
// both --expect forms answer it.
func TestDecisionSurvivesTrailingNote(t *testing.T) {
	notes, block, preview := stage2Fixture(t)
	if _, ok := parseNeedsMeQuestion(notes); ok {
		t.Fatal("parseNeedsMeQuestion parses the fixture: it no longer has a note after its question")
	}
	asked, ok := parseNeedsMeQuestion(block)
	if !ok {
		t.Fatal("the fixture's question block does not parse")
	}
	if ft, ok := parseTappableNeedsMeQuestion(notes); !ok || ft.Hash == asked.Hash {
		t.Fatalf("the free-text fallback should read the fixture as another question: %+v %v", ft, ok)
	}
	for _, tc := range []struct {
		name   string
		expect func(r decisionRecord) string
	}{
		{"dec id at rev", func(r decisionRecord) string { return r.ID + "@1" }},
		{"legacy hash", func(decisionRecord) string { return asked.Hash }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDecisions(t)
			f := newDecisionFake("task-14", StatusNeedsMe, block)
			// The question is seen, and adopted, before the preview lands.
			if _, q, err := beadQuestion(f.promptEnv(), "task-14"); err != nil || q.Hash != asked.Hash {
				t.Fatalf("beadQuestion = %+v, %v", q, err)
			}
			r := onlyOpenDecision(t, "task-14")
			if r.Source != decisionSourceNote || r.LegacyHash != asked.Hash || len(r.Options) != 3 || r.Options[0].ID != "o1" {
				t.Fatalf("adopted record = %+v", r)
			}
			f.appendRaw(preview)
			if b, _, _ := f.snapshot(); func() bool { _, ok := parseNeedsMeQuestion(b.Notes); return ok }() {
				t.Fatal("the trailing note did not break the note parse")
			}
			// The tap's view still shows the record's question and hash.
			if _, q, err := beadQuestion(f.promptEnv(), "task-14"); err != nil || q.Hash != asked.Hash || len(q.Options) != 3 {
				t.Fatalf("beadQuestion after the preview = %+v, %v", q, err)
			}
			msg, err := answerNeedsMeBy(f.promptEnv(), "task-14", "o1", "", tc.expect(r), "human", "cli", "", -1)
			if err != nil {
				t.Fatalf("answer: %v", err)
			}
			if !strings.Contains(msg, "answered task-14: 1 Apply the plan with its riders") || !strings.Contains(msg, "prompted") {
				t.Fatalf("msg = %q", msg)
			}
			b, gotNotes, told := f.snapshot()
			want := "NEEDS_ME ANSWERED: 1 Apply the plan with its riders to " + shortTitle(asked.Summary(), 80) + " [" + asked.Hash + "] by human via cli"
			if !slices.Equal(gotNotes, []string{want}) || b.Status != StatusInProgress || len(told) != 1 {
				t.Fatalf("notes %q, status %s, told %q", gotNotes, b.Status, told)
			}
			got, err := readDecision("task-14", r.ID)
			if err != nil || got.State != decisionStateAnswered || got.Answer == nil || got.Answer.Option != "o1" || !got.projected() {
				t.Fatalf("record after the answer = %+v, %v", got, err)
			}
			if c, err := readDecisionClaim("task-14", r.ID); err != nil || c.Answer.Option != "o1" || c.Answer.By.Kind != qmpKindOperator || c.Answer.By.Attestation.Level != qmpAttestClaimed {
				t.Fatalf("claim = %+v, %v", c, err)
			}
		})
	}
}

// The same through card ask: the worker asks, writes a preview note,
// and re-asks the same card. The re-ask dedupes (no second note) and the
// question stays answerable by its hash.
func TestDecisionSurvivesTrailingNoteCardReask(t *testing.T) {
	isolateDecisions(t)
	_, _, preview := stage2Fixture(t)
	f := newDecisionFake("task-15", StatusInProgress, "PR: https://github.com/example/infra/pull/1201")
	worker := workerEnv("task-15")
	first := askCard(t, f, worker, stage2Card)
	if first.Outcome != decisionOutcomeOpened || first.Rev != 1 || first.Raised != 1 {
		t.Fatalf("first ask = %+v", first)
	}
	f.appendRaw(preview)
	again := askCard(t, f, worker, stage2Card)
	if again.Outcome != decisionOutcomeDeduped || again.DecisionID != first.DecisionID || again.Rev != 1 || again.Raised != 2 || again.Hash != first.Hash {
		t.Fatalf("re-ask = %+v", again)
	}
	if _, notes, _ := f.snapshot(); len(notes) != 1 {
		t.Fatalf("the re-ask wrote a note: %q", notes)
	}
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-15", "2", "", first.Hash, "human", "cli", "", -1); err != nil {
		t.Fatalf("answer by hash after the preview: %v", err)
	}
}

// The ask table: whitespace dedupes, words revise, options supersede, and
// a different bead's worker is refused.
func TestDecisionReasks(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-20", StatusInProgress, "PR: https://github.com/example/app/pull/7")
	worker := workerEnv("task-20")
	first := askCard(t, f, worker, `{"question":"Ship to all regions or one first?","class":6,"class_reason":"staging rollout","options":[{"label":"All regions"},{"label":"One region first"}]}`)
	if first.Outcome != decisionOutcomeOpened || !qmpValidID(qmpIDDecision, first.DecisionID) || first.Rev != 1 || first.Raised != 1 || len(first.Hash) != 8 {
		t.Fatalf("first = %+v", first)
	}
	if b, _, _ := f.snapshot(); b.Status != StatusNeedsMe {
		t.Fatalf("status = %s", b.Status)
	}

	ws := askCard(t, f, worker, `{"question":"  Ship to all   regions or one first? ","class":6,"class_reason":"staging  rollout","options":[{"label":"All  regions"},{"label":" One region first"}]}`)
	if ws.Outcome != decisionOutcomeDeduped || ws.DecisionID != first.DecisionID || ws.Rev != 1 || ws.Raised != 2 {
		t.Fatalf("whitespace re-ask = %+v", ws)
	}
	if _, notes, _ := f.snapshot(); len(notes) != 1 {
		t.Fatalf("a deduped ask wrote a note: %q", notes)
	}

	rv := askCard(t, f, worker, `{"question":"Ship to every region at once, or one region first?","class":6,"class_reason":"staging rollout","options":[{"label":"All regions"},{"label":"One region first"}]}`)
	if rv.Outcome != decisionOutcomeRevised || rv.DecisionID != first.DecisionID || rv.Rev != 2 || rv.Warning == "" || rv.Hash == first.Hash {
		t.Fatalf("revised = %+v", rv)
	}
	if _, notes, _ := f.snapshot(); len(notes) != 2 || !strings.HasPrefix(notes[1], "QUESTION: Ship to every region at once") {
		t.Fatalf("the revision's note: %q", notes)
	}
	_, err := answerNeedsMeBy(f.promptEnv(), "task-20", "o1", "", first.DecisionID+"@1", "human", "cli", "", -1)
	qe := wantQMP(t, err, qmpDecisionRevised, 12)
	if qe.Details["current_rev"] != 2 || qe.Details["authorization_changed"] != false {
		t.Fatalf("details = %+v", qe.Details)
	}
	// A link minted for rev 1 (its hash) is refused the same way.
	_, err = answerNeedsMeBy(f.promptEnv(), "task-20", "1", "", first.Hash, "human", "cli", "", -1)
	if qe := wantQMP(t, err, qmpDecisionRevised, 12); !strings.Contains(qe.Message, "the question changed") {
		t.Fatalf("message = %q", qe.Message)
	}

	sp := askCard(t, f, worker, `{"question":"Ship to every region at once, or one region first?","class":6,"class_reason":"staging rollout","options":[{"label":"All regions"},{"label":"One region first"},{"label":"Hold the rollout"}]}`)
	if sp.Outcome != decisionOutcomeSuperseded || sp.DecisionID == first.DecisionID || sp.Rev != 1 || sp.Supersedes != first.DecisionID {
		t.Fatalf("superseded = %+v", sp)
	}
	_, err = answerNeedsMeBy(f.promptEnv(), "task-20", "o1", "", first.DecisionID+"@2", "human", "cli", "", -1)
	if qe := wantQMP(t, err, qmpDecisionNotOpen, 12); qe.Details["superseded_by"] != sp.DecisionID {
		t.Fatalf("details = %+v", qe.Details)
	}

	other := `{"question":"Can I take the deploy lock?","class":3,"options":[{"label":"Yes"},{"label":"No"}]}`
	_, raw, err := askCardJSON(t, f, workerEnv("task-99"), other)
	details := wantEnvelope(t, err, raw, qmpDecisionAlreadyOpen, 12)
	if details["decision"] != sp.DecisionID {
		t.Fatalf("details = %+v", details)
	}
	// Without --json it is the same exit status and code.
	err = cardCmd(defaultConfig(), f.cardEnv(workerEnv("task-99")), []string{"ask", "task-20", "--file", "-"}, strings.NewReader(other), &strings.Builder{})
	wantQMP(t, err, qmpDecisionAlreadyOpen, 12)
	if r := onlyOpenDecision(t, "task-20"); r.ID != sp.DecisionID {
		t.Fatalf("the refused ask changed the open decision: %+v", r)
	}
	// The coordinator (no worker bead in its environment) may replace it.
	co := askCard(t, f, envOf(), other)
	if co.Outcome != decisionOutcomeSuperseded || co.Supersedes != sp.DecisionID {
		t.Fatalf("coordinator ask = %+v", co)
	}
}

// card ask --json keeps hash beside the new decision fields, and option ids
// are the asker's or o1..on.
func TestDecisionCardAskJSON(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-21", StatusInProgress, "")
	_, raw, err := askCardJSON(t, f, envOf(), `{"question":"Merge now or wait for the canary?","class":4,"options":[{"id":"merge","label":"Merge now"},{"label":"Wait for the canary"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	hash, _ := m["hash"].(string)
	if !legacyHashRE.MatchString(hash) || !qmpValidID(qmpIDDecision, fmt.Sprint(m["decision_id"])) || m["rev"] != float64(1) || m["outcome"] != "opened" {
		t.Fatalf("output = %s", raw)
	}
	opts, _ := m["options"].([]any)
	if len(opts) != 2 || opts[0].(map[string]any)["id"] != "merge" || opts[1].(map[string]any)["id"] != "o2" {
		t.Fatalf("options = %v", opts)
	}
	// The question.json card names its decision.
	card, err := readQuestionCard("task-21")
	if err != nil || card.DecisionID != m["decision_id"] || card.Rev != 1 || card.Options[0].ID != "merge" {
		t.Fatalf("card = %+v, %v", card, err)
	}
	// An answer may name the asker's id.
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-21", "merge", "", card.DecisionID+"@1", "human", "cli", "", -1); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"question":"Q?","class":2,"options":[{"id":"Merge","label":"A"},{"label":"B"}]}`,
		`{"question":"Q?","class":2,"options":[{"id":"a","label":"A"},{"id":"a","label":"B"}]}`,
		`{"question":"Q?","class":2,"options":[{"id":"o2","label":"A"},{"label":"B"}]}`,
	} {
		g := newDecisionFake("task-22", StatusInProgress, "")
		if _, raw, err := askCardJSON(t, g, envOf(), bad); err == nil {
			t.Errorf("accepted %s: %s", bad, raw)
		}
	}
}

// An idempotency key: the same key and card returns the first result; the
// same key with another card is key_conflict.
func TestDecisionAskKey(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-23", StatusInProgress, "")
	card := `{"question":"Rotate the key now?","class":3,"options":[{"label":"Rotate"},{"label":"Wait"}],"key":"rotate-1"}`
	first := askCard(t, f, envOf(), card)
	again := askCard(t, f, envOf(), card)
	if !again.Deduped || again.DecisionID != first.DecisionID || again.Outcome != decisionOutcomeDeduped {
		t.Fatalf("keyed re-ask = %+v", again)
	}
	_, raw, err := askCardJSON(t, f, envOf(), `{"question":"Rotate both keys now?","class":3,"options":[{"label":"Rotate"},{"label":"Wait"}],"key":"rotate-1"}`)
	wantEnvelope(t, err, raw, qmpKeyConflict, 12)
}

// Two answers at once, one by tap and one by the CLI: exactly one claim,
// one NEEDS_ME ANSWERED note and one attested journal record, and the loser
// is told who won.
func TestDecisionConcurrentAnswers(t *testing.T) {
	for i := range 6 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			isolateDecisions(t)
			f := newDecisionFake("backend-ab12", StatusNeedsMe, questionNotes)
			s, err := newTapServer(TapConfig{Enabled: true, Devices: []string{"iphone181"}}, f.promptEnv())
			if err != nil {
				t.Fatal(err)
			}
			s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "iphone181", User: "u@"}, nil }
			if _, _, err := beadQuestion(f.promptEnv(), "backend-ab12"); err != nil {
				t.Fatal(err)
			}
			r := onlyOpenDecision(t, "backend-ab12")
			tok, _, err := mintTapTokenKind(s.secret, tapKindQuestion, "backend-ab12", r.LegacyHash, "2", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var (
				wg       sync.WaitGroup
				tapCode  int
				tapBody  string
				cliErr   error
				start    = make(chan struct{})
				cliFirst = i%2 == 0
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				if cliFirst {
					time.Sleep(time.Millisecond)
				}
				tapCode, tapBody = tapRequest(s, http.MethodPost, tok, tapPhoneAddr)
			}()
			go func() {
				defer wg.Done()
				<-start
				if !cliFirst {
					time.Sleep(time.Millisecond)
				}
				_, cliErr = answerNeedsMeBy(f.promptEnv(), "backend-ab12", "o1", "", r.ID+"@1", "human", "cli", "", -1)
			}()
			close(start)
			wg.Wait()

			tapWon, cliWon := tapCode == http.StatusOK, cliErr == nil
			if tapWon == cliWon {
				t.Fatalf("want exactly one winner: tap %d %q, cli %v", tapCode, tapBody, cliErr)
			}
			c, err := readDecisionClaim("backend-ab12", r.ID)
			if err != nil {
				t.Fatal(err)
			}
			matches, _ := filepath.Glob(filepath.Join(decisionsDir(), "backend-ab12", "*", "claim.json"))
			if len(matches) != 1 {
				t.Fatalf("claims = %v", matches)
			}
			_, notes, _ := f.snapshot()
			if n := countPrefix(notes, "NEEDS_ME ANSWERED:"); n != 1 {
				t.Fatalf("%d answer notes: %q", n, notes)
			}
			evs := answeredEvents(t)
			if len(evs) != 1 || !strings.Contains(evs[0].Text, `"attestation"`) {
				t.Fatalf("answered events = %+v", evs)
			}
			if tapWon {
				if c.Answer.Option != "o2" || c.Answer.By.Attestation.Level != qmpAttestDevice || c.Answer.By.Attestation.Device != "iphone181" || c.Answer.By.Attestation.ShownRev != 0 {
					t.Fatalf("tap claim = %+v", c.Answer)
				}
				qe := wantQMP(t, cliErr, qmpAlreadyAnswered, 12)
				if ans, _ := qe.Details["answer"].(map[string]any); ans["option"] != "o2" {
					t.Fatalf("loser details = %+v", qe.Details)
				}
				if !strings.Contains(evs[0].Text, `"level":"device"`) {
					t.Fatalf("event attestation = %s", evs[0].Text)
				}
			} else {
				if c.Answer.Option != "o1" || c.Answer.By.Attestation.Level != qmpAttestClaimed {
					t.Fatalf("cli claim = %+v", c.Answer)
				}
				if tapCode != http.StatusConflict || !strings.Contains(tapBody, "already_answered") || !strings.Contains(tapBody, "o1") {
					t.Fatalf("tap loser = %d %q", tapCode, tapBody)
				}
				if !strings.Contains(evs[0].Text, `"level":"claimed"`) {
					t.Fatalf("event attestation = %s", evs[0].Text)
				}
			}
		})
	}
}

// A decision past its deadline refuses with exit 13, and the ticker
// expires it without choosing anything.
func TestDecisionExpiry(t *testing.T) {
	isolateDecisions(t)
	t0 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	clock := t0
	decisionNow = func() time.Time { return clock }
	f := newDecisionFake("task-30", StatusInProgress, "")
	out := askCard(t, f, envOf(), `{"question":"Approve the grant until noon?","class":5,"options":[{"label":"Approve"},{"label":"Deny"}],"expires_at":"2026-12-05T09:10:00Z"}`)
	if out.ExpiresAt == nil || !out.ExpiresAt.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("expires_at = %v", out.ExpiresAt)
	}
	// A deadline already past is refused at ask.
	g := newDecisionFake("task-31", StatusInProgress, "")
	if _, raw, err := askCardJSON(t, g, envOf(), `{"question":"Q?","class":2,"options":[{"label":"A"},{"label":"B"}],"expires_at":"2026-12-05T08:00:00Z"}`); err == nil {
		t.Fatalf("a past deadline was accepted: %s", raw)
	}

	clock = t0.Add(11 * time.Minute)
	_, err := answerNeedsMeBy(f.promptEnv(), "task-30", "o1", "", out.DecisionID+"@1", "human", "cli", "", -1)
	wantQMP(t, err, qmpDecisionExpired, 13)
	_, err = answerNeedsMeBy(f.promptEnv(), "task-30", "o1", "", out.Hash, "human", "cli", "", -1)
	wantQMP(t, err, qmpDecisionExpired, 13)

	b, _, _ := f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: clock, beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	r, err := readDecision("task-30", out.DecisionID)
	if err != nil || r.State != decisionStateExpired || r.Answer != nil || r.ClosedBy == nil || r.ClosedBy.Attestation.Rule != decisionRuleExpiresAt || !r.projected() {
		t.Fatalf("after the tick: %+v, %v", r, err)
	}
	if _, err := os.Stat(decisionFile("task-30", out.DecisionID, "claim.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the system claimed an answer: %v", err)
	}
	b, notes, _ := f.snapshot()
	if countPrefix(notes, "NEEDS_ME ANSWERED:") != 0 || !strings.HasPrefix(notes[len(notes)-1], "DECISION EXPIRED: ") || b.Status != StatusInProgress {
		t.Fatalf("notes %q, status %s", notes, b.Status)
	}
	// The expiry note is a boundary: the old block no longer reads as a
	// live question, structured or free text.
	if _, ok := parseTappableNeedsMeQuestion(b.Notes); ok {
		t.Fatal("the expired question still parses")
	}
	f.set(func(f *decisionFake) { f.bead.Status = StatusNeedsMe })
	_, err = answerNeedsMeBy(f.promptEnv(), "task-30", "o1", "", out.DecisionID+"@1", "human", "cli", "", -1)
	wantQMP(t, err, qmpDecisionExpired, 13)
	_, err = answerNeedsMeBy(f.promptEnv(), "task-30", "o1", "", out.Hash, "human", "cli", "", -1)
	wantQMP(t, err, qmpDecisionExpired, 13)
	if evs := answeredEvents(t); len(evs) != 0 {
		t.Fatalf("answered events: %+v", evs)
	}
}

// Questions written as notes are adopted: structured ones with o1..on,
// free-text ones without options. Later notes leave the record; a later
// block revises (same options) or supersedes (new options) it.
func TestDecisionLegacyAdoption(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-40", StatusNeedsMe, questionNotes)
	parsed, _ := parseNeedsMeQuestion(questionNotes)
	adopt := func(f *decisionFake) *decisionRecord {
		t.Helper()
		_, r, err := liveQuestionRecord(f.show, f.bead.ID)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := adopt(f)
	if r == nil || r.Source != decisionSourceNote || r.LegacyHash != parsed.Hash || r.Rev != 1 || len(r.Options) != 2 ||
		r.Options[1] != (decisionOption{ID: "o2", N: 2, Label: "One region first, then the rest"}) ||
		r.Recommendation == nil || r.Recommendation.Option != "o2" || r.Class == nil || *r.Class != 7 || r.ClassReason != "production rollout" ||
		r.AskedBy == nil || r.AskedBy.Kind != qmpKindWorker || r.AskedBy.Bead != "task-40" || r.AskedBy.Attestation.Rule != decisionRuleAdoption {
		t.Fatalf("adopted = %+v", r)
	}
	if again := adopt(f); again.ID != r.ID || again.Rev != 1 {
		t.Fatalf("a second read adopted again: %+v", again)
	}
	f.appendRaw("looking at the canary metrics meanwhile")
	if same := adopt(f); same == nil || same.ID != r.ID || same.Rev != 1 {
		t.Fatalf("a trailing note changed the record: %+v", same)
	}
	f.appendRaw("QUESTION: Ship everywhere now, or one region first?\nOPTIONS:\n1. All regions at once\n2. One region first, then the rest\nCLASS: 7 — production rollout")
	rv := adopt(f)
	if rv.ID != r.ID || rv.Rev != 2 || rv.LegacyHash == parsed.Hash || rv.legacyRev(parsed.Hash) != 1 {
		t.Fatalf("a reworded block = %+v", rv)
	}
	f.appendRaw("QUESTION: Ship everywhere now, or one region first?\nOPTIONS:\n1. All regions at once\n2. One region first\n3. Hold\nCLASS: 7 — production rollout")
	sp := adopt(f)
	old, _ := readDecision("task-40", r.ID)
	if sp.ID == r.ID || sp.Supersedes != r.ID || old.State != decisionStateSuperseded || old.SupersededBy != sp.ID {
		t.Fatalf("new options: new %+v, old %+v", sp, old)
	}

	g := newDecisionFake("task-41", StatusNeedsMe, "Should we rename the CLI before tagging v1.2?\nCLASS: 2 — cli naming")
	fr := adopt(g)
	if fr == nil || fr.Source != decisionSourceFreeText || len(fr.Options) != 0 || fr.FreeText != decisionFreeTextOnly || fr.Class == nil || *fr.Class != 2 {
		t.Fatalf("free-text adoption = %+v", fr)
	}
	_, err := answerNeedsMeTextVia(g.promptEnv(), "task-41", "1", "", fr.LegacyHash, "board")
	wantQMP(t, err, qmpInvalidOption, 10)
	if _, err := answerNeedsMeTextVia(g.promptEnv(), "task-41", tapChoiceFreeText, "keep the name", fr.LegacyHash, "board"); err != nil {
		t.Fatal(err)
	}
	if got, _ := readDecision("task-41", fr.ID); got.State != decisionStateAnswered || got.Answer.Text != "keep the name" || got.Answer.By.Attestation.Via != qmpViaBoard {
		t.Fatalf("free-text answer = %+v", got)
	}

	for name, h := range map[string]*decisionFake{
		"run command": newDecisionFake("task-42", StatusNeedsMe, "RUN: aws sso login\nwhy: expired"),
		"in progress": newDecisionFake("task-43", StatusInProgress, questionNotes),
	} {
		if r := adopt(h); r != nil || len(beadDecisions(t, h.bead.ID)) != 0 {
			t.Errorf("%s adopted %+v", name, r)
		}
	}
}

// Of the notes written after an open record, an answer written by a path
// that bypassed it (the ANSWER job, an AUTO answer, the resume note)
// withdraws it, and a QUESTION: line in words is a new ask. A plain note
// does neither.
func TestDecisionTailRules(t *testing.T) {
	isolateDecisions(t)
	adopt := func(f *decisionFake) *decisionRecord {
		t.Helper()
		_, r, err := liveQuestionRecord(f.show, f.bead.ID)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	parsed, _ := parseNeedsMeQuestion(questionNotes)

	f := newDecisionFake("task-45", StatusNeedsMe, questionNotes)
	r1 := adopt(f)
	f.appendRaw("NEEDS_ME ANSWERED: 1 All regions at once to Ship… [" + parsed.Hash + "] by coordinator via job")
	if r := adopt(f); r != nil {
		t.Fatalf("an answer in the notes left a live question: %+v", r)
	}
	if got, _ := readDecision("task-45", r1.ID); got.State != decisionStateWithdrawn || got.ClosedBy.Attestation.Rule != decisionRuleClosedNotes {
		t.Fatalf("record = %+v", got)
	}
	// What the bead asks after that answer is adopted fresh.
	f.appendRaw("Should the canary run another hour first?")
	if r := adopt(f); r == nil || r.ID == r1.ID || r.Source != decisionSourceFreeText || r.Question != "Should the canary run another hour first?" {
		t.Fatalf("after the answer: %+v", r)
	}

	g := newDecisionFake("task-46", StatusNeedsMe, questionNotes)
	r2 := adopt(g)
	g.appendRaw("the canary is green so far")
	if r := adopt(g); r.ID != r2.ID || r.Rev != 1 {
		t.Fatalf("a plain note moved the record: %+v", r)
	}
	g.appendRaw("QUESTION: Can I skip the second region and finish tomorrow?")
	r := adopt(g)
	old, _ := readDecision("task-46", r2.ID)
	if r.ID == r2.ID || r.Source != decisionSourceFreeText || old.State != decisionStateSuperseded || old.SupersededBy != r.ID {
		t.Fatalf("a QUESTION: line in words: new %+v, old %+v", r, old)
	}
}

// Notes rewritten under an open record (not appended to) leave it
// describing nothing: what they ask now supersedes it.
func TestDecisionAnchorRewrittenNotes(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-44", StatusNeedsMe, questionNotes)
	_, r1, err := liveQuestionRecord(f.show, "task-44")
	if err != nil {
		t.Fatal(err)
	}
	f.set(func(f *decisionFake) { f.bead.Notes = "Should the cache be flushed first?" })
	_, r2, err := liveQuestionRecord(f.show, "task-44")
	if err != nil || r2 == nil || r2.ID == r1.ID || r2.Source != decisionSourceFreeText {
		t.Fatalf("after the rewrite: %+v, %v", r2, err)
	}
	old, _ := readDecision("task-44", r1.ID)
	if old.State != decisionStateSuperseded || old.Reason != decisionRuleNotesMoved {
		t.Fatalf("old = %+v", old)
	}
}

// A projection a failure interrupted is finished by the ticker: the open
// note of a card ask, and the answer note of a claimed answer.
func TestDecisionTickReprojects(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-50", StatusInProgress, "")
	f.set(func(f *decisionFake) { f.noteErr = errors.New("bd is down") })
	card := `{"question":"Deploy the hotfix?","class":4,"options":[{"label":"Deploy"},{"label":"Wait"}]}`
	_, raw, err := askCardJSON(t, f, envOf(), card)
	if err == nil || !strings.Contains(raw+err.Error(), "noting task-50 failed") {
		t.Fatalf("ask with bd down = %v %s", err, raw)
	}
	r := onlyOpenDecision(t, "task-50")
	if r.ProjectedRev != 0 || r.Note == "" {
		t.Fatalf("unprojected record = %+v", r)
	}
	f.set(func(f *decisionFake) { f.noteErr = nil })
	b, _, _ := f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: time.Now(), beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	b, notes, _ := f.snapshot()
	if len(notes) != 1 || notes[0] != r.Note || b.Status != StatusNeedsMe {
		t.Fatalf("re-projected notes %q, status %s", notes, b.Status)
	}
	if got, _ := readDecision("task-50", r.ID); !got.projected() || got.Anchor.Lines == 0 {
		t.Fatalf("record = %+v", got)
	}

	// An answer whose note fails still stands: a second answer is refused,
	// and the ticker writes the note.
	f.set(func(f *decisionFake) { f.noteErr = errors.New("bd is down") })
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-50", "o1", "", r.ID+"@1", "human", "cli", "", -1); err == nil || !strings.Contains(err.Error(), "the answer is claimed") {
		t.Fatalf("answer with bd down = %v", err)
	}
	_, err = answerNeedsMeBy(f.promptEnv(), "task-50", "o2", "", r.ID+"@1", "human", "cli", "", -1)
	wantQMP(t, err, qmpAlreadyAnswered, 12)
	_, err = answerNeedsMeBy(f.promptEnv(), "task-50", "o2", "", r.LegacyHash, "human", "cli", "", -1)
	wantQMP(t, err, qmpAlreadyAnswered, 12)
	if _, _, err := beadQuestion(f.promptEnv(), "task-50"); err == nil {
		t.Fatal("a claimed question still reads as live")
	}
	f.set(func(f *decisionFake) { f.noteErr = nil })
	b, _, _ = f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: time.Now(), beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	b, notes, _ = f.snapshot()
	if countPrefix(notes, "NEEDS_ME ANSWERED: 1 Deploy") != 1 || b.Status != StatusInProgress {
		t.Fatalf("notes %q, status %s", notes, b.Status)
	}
	if got, _ := readDecision("task-50", r.ID); got.State != decisionStateAnswered || !got.projected() {
		t.Fatalf("record = %+v", got)
	}
	if _, err := os.Stat(decisionMarkerPath("task-50")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the marker outlived the work: %v", err)
	}
}

// A bead that went back to work (answered in its pane) or closed has its
// open record withdrawn, after the grace and a fresh read.
func TestDecisionTickWithdraws(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-60", StatusNeedsMe, questionNotes)
	t0 := time.Now()
	b, _, _ := f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: t0, beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	r := onlyOpenDecision(t, "task-60") // adopted by the pass
	f.set(func(f *decisionFake) { f.bead.Status = StatusInProgress; f.bead.Notes += "\n" + resumeNote })
	b, _, _ = f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: t0.Add(time.Second), beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := readDecision("task-60", r.ID); got.State != decisionStateOpen {
		t.Fatalf("withdrawn inside the grace: %+v", got)
	}
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: t0.Add(time.Minute), beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	got, _ := readDecision("task-60", r.ID)
	if got.State != decisionStateWithdrawn || got.ClosedBy == nil || got.ClosedBy.Attestation.Rule != decisionRuleResumed || got.Answer != nil {
		t.Fatalf("after the grace: %+v", got)
	}
	if _, notes, _ := f.snapshot(); len(notes) != 0 {
		t.Fatalf("a withdrawal by the ticker wrote notes: %q", notes)
	}

	g := newDecisionFake("task-61", StatusNeedsMe, questionNotes)
	_, r2, _ := liveQuestionRecord(g.show, "task-61")
	g.set(func(g *decisionFake) { g.bead.Status = StatusClosed })
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: g.beadEnv(), now: t0.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got, _ := readDecision("task-61", r2.ID); got.State != decisionStateWithdrawn || got.ClosedBy.Attestation.Rule != decisionRuleBeadClosed {
		t.Fatalf("closed bead: %+v", got)
	}
}

// The coordinator answers through today's gate, on the record: while the
// notes still end in the question's block it claims within the dial, with
// an agent attestation. A note after the block, or a CRITICAL: escalation,
// hides the question from agents as it always has; the operator still
// answers it.
func TestDecisionAgentAnswer(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-70", StatusInProgress, "")
	card := `{"question":"Close the superseded PR?","class":3,"class_reason":"close a superseded PR","options":[{"label":"Close it"},{"label":"Keep it"}]}`
	out := askCard(t, f, workerEnv("task-70"), card)
	msg, err := answerNeedsMeBy(f.promptEnv(), "task-70", "o1", "", out.DecisionID+"@1", "coordinator", "cli", "0-diff against main", 3)
	if err != nil || !strings.Contains(msg, "autonomously (coordinator L5 C3)") {
		t.Fatalf("agent answer = %q, %v", msg, err)
	}
	r, _ := readDecision("task-70", out.DecisionID)
	att := r.Answer.By.Attestation
	if r.Answer.By.Kind != qmpKindCoordinator || att.Level != qmpAttestAgent || att.LevelChecked == nil || *att.LevelChecked != 5 ||
		att.ClassChecked == nil || *att.ClassChecked != 3 || !strings.HasPrefix(att.AutoNote, "AUTO: [coordinator L5 C3]") {
		t.Fatalf("agent attestation = %+v", r.Answer.By)
	}
	if _, notes, _ := f.snapshot(); !strings.Contains(notes[len(notes)-1], "AUTO: [coordinator L5 C3] answered") {
		t.Fatalf("notes = %q", notes)
	}

	// A note after the block: the record keeps the question for the
	// operator, but agents are refused, by id and by hash.
	h := newDecisionFake("task-72", StatusInProgress, "")
	hc := askCard(t, h, workerEnv("task-72"), card)
	h.appendRaw("checked: 0 unique commits against main")
	for _, expect := range []string{hc.DecisionID + "@1", hc.Hash} {
		if _, err := answerNeedsMeBy(h.promptEnv(), "task-72", "o1", "", expect, "coordinator", "cli", "r", 3); err == nil || !strings.Contains(err.Error(), "no structured QUESTION/OPTIONS block") {
			t.Fatalf("agent after a trailing note (%s) = %v", expect, err)
		}
	}
	if r := onlyOpenDecision(t, "task-72"); r.ID != hc.DecisionID {
		t.Fatalf("a refused agent answer changed the decision: %+v", r)
	}
	if _, err := answerNeedsMeBy(h.promptEnv(), "task-72", "o2", "", hc.DecisionID+"@1", "human", "cli", "", -1); err != nil {
		t.Fatalf("the operator's answer after a trailing note: %v", err)
	}

	// A CRITICAL: escalation after the block: agents are refused, and the
	// question the operator now sees is the critical one.
	e := newDecisionFake("task-73", StatusInProgress, "")
	ec := askCard(t, e, workerEnv("task-73"), card)
	e.appendRaw("CRITICAL: the PR carries an unreleased migration; only the operator decides")
	if _, err := answerNeedsMeBy(e.promptEnv(), "task-73", "o1", "", ec.DecisionID+"@1", "coordinator", "cli", "r", 3); err == nil {
		t.Fatal("an agent answered a question escalated to CRITICAL")
	}
	_, q, err := beadQuestion(e.promptEnv(), "task-73")
	if err != nil || !q.isCritical() {
		t.Fatalf("the operator's view after the escalation = %+v, %v", q, err)
	}
	if old, _ := readDecision("task-73", ec.DecisionID); old.State != decisionStateSuperseded {
		t.Fatalf("the pre-escalation record = %+v", old)
	}
	if r := onlyOpenDecision(t, "task-73"); !r.Critical || len(r.Options) != 0 {
		t.Fatalf("the escalated record = %+v", r)
	}

	g := newDecisionFake("task-71", StatusInProgress, "")
	crit := askCard(t, g, workerEnv("task-71"), `{"question":"Delete the old bucket?","class":8,"options":[{"label":"Delete"},{"label":"Keep"}]}`)
	g.set(func(g *decisionFake) { g.level = 9 })
	if _, err := answerNeedsMeBy(g.promptEnv(), "task-71", "o2", "", crit.DecisionID+"@1", "coordinator", "cli", "r", 3); err == nil || !strings.Contains(err.Error(), "CRITICAL") {
		t.Fatalf("critical = %v", err)
	}
	if r := onlyOpenDecision(t, "task-71"); r.ID != crit.DecisionID {
		t.Fatalf("the refused agent answer changed the decision: %+v", r)
	}
}

// A claim is the answer even when the folded record never caught up.
func TestDecisionClaimFoldsIn(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-80", StatusNeedsMe, questionNotes)
	_, r, err := liveQuestionRecord(f.show, "task-80")
	if err != nil {
		t.Fatal(err)
	}
	open := *r
	err = withDecisionLock("task-80", func() error {
		_, _, err := claimDecisionLocked(r, decisionAnswer{Rev: 1, Option: "o1", N: 1, Label: "All regions at once", Via: "cli", At: time.Now().UTC(), LegacyHash: r.LegacyHash})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveDecision(&open); err != nil { // a crash before the folded write
		t.Fatal(err)
	}
	got, err := readDecision("task-80", r.ID)
	if err != nil || got.State != decisionStateAnswered || got.Answer.Option != "o1" {
		t.Fatalf("read = %+v, %v", got, err)
	}
	_, err = answerNeedsMeBy(f.promptEnv(), "task-80", "o2", "", r.ID+"@1", "human", "cli", "", -1)
	wantQMP(t, err, qmpAlreadyAnswered, 12)
}

// The record-first read view writes nothing and falls back to the notes.
func TestDecisionQuestionView(t *testing.T) {
	isolateDecisions(t)
	_, block, preview := stage2Fixture(t)
	b := Bead{ID: "task-90", Status: StatusNeedsMe, Notes: block}
	q, rec, ok := questionDecisionView(b)
	if !ok || rec != nil || len(beadDecisions(t, "task-90")) != 0 {
		t.Fatalf("view before adoption = %+v %+v %v", q, rec, ok)
	}
	if _, _, err := liveQuestionRecord(func(string) (Bead, error) { return b, nil }, "task-90"); err != nil {
		t.Fatal(err)
	}
	b.Notes += "\n" + preview
	q2, rec2, ok := questionDecisionView(b)
	if !ok || rec2 == nil || q2.Hash != q.Hash || len(q2.Options) != 3 {
		t.Fatalf("view after the preview = %+v %+v %v", q2, rec2, ok)
	}
	th := thread(b, agent("idle", 1), nil)
	if q3, _, ok := liveDecisionQuestion(th); !ok || q3.Hash != q.Hash {
		t.Fatalf("thread view = %+v %v", q3, ok)
	}
}

// A projection that fails after its note landed resumes at the next step:
// the retry never writes a second question or answer note.
func TestDecisionProjectionResumesAtFailedStep(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-55", StatusInProgress, "")
	statusFails := 1
	env := f.cardEnv(envOf())
	env.setStatus = func(id, status string) error {
		if statusFails > 0 {
			statusFails--
			return errors.New("bd update timed out")
		}
		return f.setStatus(id, status)
	}
	card := `{"question":"Deploy the hotfix now?","class":4,"options":[{"label":"Deploy"},{"label":"Wait"}]}`
	var out strings.Builder
	err := cardCmd(defaultConfig(), env, []string{"ask", "task-55", "--file", "-"}, strings.NewReader(card), &out)
	if err == nil || !strings.Contains(err.Error(), "setting task-55 to needs_me failed") {
		t.Fatalf("ask with a failing status = %v", err)
	}
	r := onlyOpenDecision(t, "task-55")
	if r.projected() || !r.stepDone(decisionStepNote) || r.stepDone(decisionStepStatus) {
		t.Fatalf("after the failure: projected %v, steps %+v", r.projected(), r.Projection)
	}
	// The re-ask dedupes and finishes the projection without a second note.
	again, raw, err := askCardJSON(t, f, envOf(), card)
	if err != nil || again.Outcome != decisionOutcomeDeduped {
		t.Fatalf("re-ask = %+v %s %v", again, raw, err)
	}
	b, notes, _ := f.snapshot()
	if countPrefix(notes, "QUESTION: Deploy the hotfix now?") != 1 || b.Status != StatusNeedsMe {
		t.Fatalf("notes %q, status %s", notes, b.Status)
	}
	if got, _ := readDecision("task-55", r.ID); !got.projected() {
		t.Fatalf("record = %+v", got)
	}

	// The same for an answer: its note lands, setting the status fails,
	// and the ticker finishes without a second NEEDS_ME ANSWERED.
	pEnv := f.promptEnv()
	statusFails = 1
	pEnv.setStatus = env.setStatus
	if _, err := answerNeedsMeBy(pEnv, "task-55", "o1", "", r.ID+"@1", "human", "cli", "", -1); err == nil || !strings.Contains(err.Error(), "returning it to in_progress failed") {
		t.Fatalf("answer with a failing status = %v", err)
	}
	b, _, _ = f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: time.Now(), beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	b, notes, _ = f.snapshot()
	if n := countPrefix(notes, "NEEDS_ME ANSWERED:"); n != 1 || b.Status != StatusInProgress {
		t.Fatalf("%d answer notes %q, status %s", n, notes, b.Status)
	}
	if evs := answeredEvents(t); len(evs) != 1 {
		t.Fatalf("answered events = %d", len(evs))
	}
	if got, _ := readDecision("task-55", r.ID); got.State != decisionStateAnswered || !got.projected() {
		t.Fatalf("record = %+v", got)
	}
}

// A re-ask meets what the notes say past the open record: answered in the
// pane (a resume note) means the identical card opens afresh with its note,
// not a silent dedupe; a newer block written by hand is replaced by it.
func TestDecisionReaskAfterNotesMovedOn(t *testing.T) {
	isolateDecisions(t)
	card := `{"question":"Ship to all regions or one first?","class":6,"options":[{"label":"All regions"},{"label":"One region first"}]}`
	f := newDecisionFake("task-56", StatusInProgress, "")
	worker := workerEnv("task-56")
	first := askCard(t, f, worker, card)
	f.set(func(f *decisionFake) { f.bead.Status = StatusInProgress; f.bead.Notes += "\n" + resumeNote })
	again := askCard(t, f, worker, card)
	if again.Outcome != decisionOutcomeOpened || again.DecisionID == first.DecisionID {
		t.Fatalf("re-ask after a resume note = %+v", again)
	}
	b, notes, _ := f.snapshot()
	if countPrefix(notes, "QUESTION: Ship to all regions or one first?") != 2 || b.Status != StatusNeedsMe {
		t.Fatalf("notes %q, status %s", notes, b.Status)
	}
	if old, _ := readDecision("task-56", first.DecisionID); old.State != decisionStateWithdrawn || old.ClosedBy.Attestation.Rule != decisionRuleClosedNotes {
		t.Fatalf("old = %+v", old)
	}
	// The re-ask renders exactly like the withdrawn one, so its hash
	// cannot say which was read: it is refused, and the id answers it.
	_, _, err := beadQuestion(f.promptEnv(), "task-56")
	wantQMP(t, err, qmpDecisionRevised, 12)
	_, err = answerNeedsMeBy(f.promptEnv(), "task-56", "o1", "", again.Hash, "human", "cli", "", -1)
	if qe := wantQMP(t, err, qmpDecisionRevised, 12); qe.Details["ambiguous"] != true {
		t.Fatalf("details = %+v", qe.Details)
	}
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-56", "o1", "", again.DecisionID+"@1", "human", "cli", "", -1); err != nil {
		t.Fatalf("answer by id: %v", err)
	}

	g := newDecisionFake("task-57", StatusInProgress, "")
	gw := workerEnv("task-57")
	g1 := askCard(t, g, gw, card)
	g.appendRaw("QUESTION: Ship today or tomorrow?\nOPTIONS:\n1. Today\n2. Tomorrow\nCLASS: 6 — staging rollout")
	g2 := askCard(t, g, gw, card)
	if g2.Outcome != decisionOutcomeSuperseded || g2.DecisionID == g1.DecisionID {
		t.Fatalf("re-ask after a hand-written block = %+v", g2)
	}
	if r := onlyOpenDecision(t, "task-57"); r.ID != g2.DecisionID || r.Source != decisionSourceCard {
		t.Fatalf("open = %+v", r)
	}
	if _, notes, _ := g.snapshot(); countPrefix(notes, "QUESTION: Ship to all regions or one first?") != 2 {
		t.Fatalf("notes %q", notes)
	}
}

// A decision past its deadline is not offered before the ticker expires
// it: no confirm page, no links, no live card, no live view.
func TestDecisionExpiredNotOffered(t *testing.T) {
	isolateDecisions(t)
	t0 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	clock := t0
	decisionNow = func() time.Time { return clock }
	f := newDecisionFake("backend-ab12", StatusInProgress, "")
	out := askCard(t, f, envOf(), `{"question":"Approve the grant?","class":5,"options":[{"label":"Approve"},{"label":"Deny"}],"expires_at":"2026-12-05T09:10:00Z"}`)
	s, err := newTapServer(TapConfig{Enabled: true, Devices: []string{"iphone181"}}, f.promptEnv())
	if err != nil {
		t.Fatal(err)
	}
	s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "iphone181", User: "u@"}, nil }
	tok, _, err := mintTapTokenKind(s.secret, tapKindQuestion, "backend-ab12", out.Hash, "1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, body := tapRequest(s, http.MethodGet, tok, tapPhoneAddr); code != http.StatusOK {
		t.Fatalf("confirm before the deadline = %d %q", code, body)
	}
	clock = t0.Add(11 * time.Minute)
	if code, body := tapRequest(s, http.MethodGet, tok, tapPhoneAddr); code != http.StatusConflict || !strings.Contains(body, "decision_expired") {
		t.Fatalf("confirm past the deadline = %d %q", code, body)
	}
	_, _, err = beadQuestion(f.promptEnv(), "backend-ab12")
	wantQMP(t, err, qmpDecisionExpired, 13)
	b, _, _ := f.snapshot()
	if _, rec, ok := questionDecisionView(b); ok || rec == nil {
		t.Fatalf("view past the deadline: ok %v rec %v", ok, rec)
	}
	card, _ := readQuestionCard("backend-ab12")
	if live, why := questionCardLive(card, b); live || !strings.Contains(why, "expired") {
		t.Fatalf("card live %v (%s)", live, why)
	}
	if got, _ := readDecision("backend-ab12", out.DecisionID); got.State != decisionStateOpen {
		t.Fatalf("a read expired it: %+v", got) // only the ticker transitions it
	}
}

// A confirmation is pinned to what the operator read. Two questions that
// render alike (here: the same words, a different option class) share a
// hash, so a hash no longer says which was read: it is refused and only
// dec-<id>@<rev> answers. An explicit binding is rendered, so a
// binding-only change is a different question with a different hash.
func TestDecisionLegacyHashPinned(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-81", StatusInProgress, "")
	a := askCard(t, f, envOf(), `{"question":"Apply the stack?","class":7,"options":[{"label":"Apply","class":5},{"label":"Hold"}]}`)
	b := askCard(t, f, envOf(), `{"question":"Apply the stack?","class":7,"options":[{"label":"Apply","class":6},{"label":"Hold"}]}`)
	if b.Outcome != decisionOutcomeSuperseded || b.Hash != a.Hash {
		t.Fatalf("same words, new option class: %+v (hash %s vs %s)", b, b.Hash, a.Hash)
	}
	// A confirmation opened for A must not land on B.
	_, err := answerNeedsMeBy(f.promptEnv(), "task-81", "o1", "", a.Hash, "human", "cli", "", -1)
	if qe := wantQMP(t, err, qmpDecisionRevised, 12); qe.Details["ambiguous"] != true || qe.Details["decision"] != b.DecisionID {
		t.Fatalf("details = %+v", qe.Details)
	}
	_, _, err = beadQuestion(f.promptEnv(), "task-81")
	wantQMP(t, err, qmpDecisionRevised, 12)
	_, err = answerNeedsMeBy(f.promptEnv(), "task-81", "o1", "", a.DecisionID+"@1", "human", "cli", "", -1)
	wantQMP(t, err, qmpDecisionNotOpen, 12)
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-81", "o1", "", b.DecisionID+"@1", "human", "cli", "", -1); err != nil {
		t.Fatalf("answer by id: %v", err)
	}

	g := newDecisionFake("task-82", StatusInProgress, "")
	planA := askCard(t, g, envOf(), `{"question":"Apply the plan?","class":6,"options":[{"label":"Apply"},{"label":"Hold"}],"binding":{"kind":"plan","digest":"sha256:aaaa","target":"example/dev"}}`)
	planB := askCard(t, g, envOf(), `{"question":"Apply the plan?","class":6,"options":[{"label":"Apply"},{"label":"Hold"}],"binding":{"kind":"plan","digest":"sha256:bbbb","target":"example/dev"}}`)
	if planB.Outcome != decisionOutcomeSuperseded || planB.Hash == planA.Hash {
		t.Fatalf("binding-only change: %+v (hash %s vs %s)", planB, planB.Hash, planA.Hash)
	}
	if _, notes, _ := g.snapshot(); !strings.Contains(notes[len(notes)-1], "Binding: plan sha256:bbbb on example/dev") {
		t.Fatalf("the binding is not rendered: %q", notes)
	}
	// An old page for plan A is refused; what is asked now is plan B.
	_, err = answerNeedsMeBy(g.promptEnv(), "task-82", "o1", "", planA.Hash, "human", "cli", "", -1)
	if qe := wantQMP(t, err, qmpDecisionNotOpen, 12); qe.Details["superseded_by"] != planB.DecisionID || !strings.Contains(qe.Message, "the question changed") {
		t.Fatalf("old plan page = %+v", qe)
	}
	if r := onlyOpenDecision(t, "task-82"); r.Binding == nil || r.Binding.Digest != "sha256:bbbb" {
		t.Fatalf("open = %+v", r.Binding)
	}
}

// What the ticker adopts is read under the bead's lock: a pass whose bead
// read predates a re-ask neither supersedes the new card nor recreates it
// without its binding and deadline.
func TestDecisionStaleReadDoesNotSupersede(t *testing.T) {
	isolateDecisions(t)
	t0 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	decisionNow = func() time.Time { return t0 }
	f := newDecisionFake("task-83", StatusInProgress, "")
	askCard(t, f, envOf(), `{"question":"Apply plan A?","class":6,"options":[{"label":"Apply"},{"label":"Hold"}]}`)
	stale, _, _ := f.snapshot() // a pass reads the bead here
	b := askCard(t, f, envOf(), `{"question":"Apply plan B?","class":6,"options":[{"label":"Apply"},{"label":"Hold"},{"label":"Stop"}],"binding":{"kind":"plan","digest":"sha256:bbbb"},"expires_at":"2026-12-05T10:00:00Z"}`)
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: t0, beads: []Bead{stale}}); err != nil {
		t.Fatal(err)
	}
	// A read-only view over the stale snapshot concludes nothing either.
	if _, rec, _ := questionDecisionView(Bead{ID: "task-83", Status: StatusNeedsMe, Notes: stale.Notes}); rec == nil || rec.ID != b.DecisionID {
		t.Fatalf("the read-only view over a stale snapshot = %+v", rec)
	}
	r := onlyOpenDecision(t, "task-83")
	if r.ID != b.DecisionID || r.Source != decisionSourceCard || r.Binding == nil || r.ExpiresAt == nil {
		t.Fatalf("the card after a stale pass = %+v", r)
	}
}

// An answer claimed while its note failed is never replayed into a newer
// question's wait: a card asked meanwhile lands the old answer's note
// first, and nothing later sets the bead in_progress or prompts the worker
// with the old answer.
func TestDecisionSuccessorFencesUnfinishedAnswer(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-84", StatusInProgress, "")
	a := askCard(t, f, workerEnv("task-84"), `{"question":"Deploy the hotfix?","class":4,"options":[{"label":"Deploy"},{"label":"Wait"}]}`)
	f.set(func(f *decisionFake) { f.noteErr = errors.New("bd is down") })
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-84", "o1", "", a.DecisionID+"@1", "human", "cli", "", -1); err == nil {
		t.Fatal("the answer's note did not fail")
	}
	f.set(func(f *decisionFake) { f.noteErr = nil })
	b := askCard(t, f, workerEnv("task-84"), `{"question":"Roll back the canary?","class":4,"options":[{"label":"Roll back"},{"label":"Keep"}]}`)
	if b.Outcome != decisionOutcomeOpened {
		t.Fatalf("the successor = %+v", b)
	}
	bead, _, _ := f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: time.Now(), beads: []Bead{bead}}); err != nil {
		t.Fatal(err)
	}
	bead, notes, told := f.snapshot()
	iAns, iB := -1, -1
	for i, n := range notes {
		if strings.HasPrefix(n, "NEEDS_ME ANSWERED: 1 Deploy") {
			iAns = i
		}
		if strings.HasPrefix(n, "QUESTION: Roll back the canary?") {
			iB = i
		}
	}
	if countPrefix(notes, "NEEDS_ME ANSWERED:") != 1 || iAns < 0 || iB < iAns || bead.Status != StatusNeedsMe || len(told) != 0 {
		t.Fatalf("notes %q, status %s, told %q", notes, bead.Status, told)
	}
	got, _ := readDecision("task-84", a.DecisionID)
	if got.State != decisionStateAnswered || got.FencedBy != b.DecisionID || !got.projected() {
		t.Fatalf("the earlier answer = %+v", got)
	}
	if _, q, err := beadQuestion(f.promptEnv(), "task-84"); err != nil || q.Summary() != "Roll back the canary?" {
		t.Fatalf("the successor is not live: %+v, %v", q, err)
	}
	if evs := answeredEvents(t); len(evs) != 1 {
		t.Fatalf("answered events = %d", len(evs))
	}

	// A successor written by hand (adopted) fences without writing the old
	// note after it.
	g := newDecisionFake("task-85", StatusInProgress, "")
	ga := askCard(t, g, workerEnv("task-85"), `{"question":"Deploy the hotfix?","class":4,"options":[{"label":"Deploy"},{"label":"Wait"}]}`)
	g.set(func(g *decisionFake) { g.noteErr = errors.New("bd is down") })
	_, _ = answerNeedsMeBy(g.promptEnv(), "task-85", "o1", "", ga.DecisionID+"@1", "human", "cli", "", -1)
	g.set(func(g *decisionFake) { g.noteErr = nil; g.bead.Status = StatusNeedsMe })
	g.appendRaw("QUESTION: Roll back the canary?\nOPTIONS:\n1. Roll back\n2. Keep\nCLASS: 4 — canary")
	gb, _, _ := g.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: g.beadEnv(), now: time.Now(), beads: []Bead{gb}}); err != nil {
		t.Fatal(err)
	}
	gb, gnotes, gtold := g.snapshot()
	if countPrefix(gnotes, "NEEDS_ME ANSWERED:") != 0 || gb.Status != StatusNeedsMe || len(gtold) != 0 {
		t.Fatalf("notes %q, status %s, told %q", gnotes, gb.Status, gtold)
	}
	if got, _ := readDecision("task-85", ga.DecisionID); got.FencedBy == "" || !got.projected() {
		t.Fatalf("the earlier answer = %+v", got)
	}
	if r := onlyOpenDecision(t, "task-85"); r.Question != "Roll back the canary?" {
		t.Fatalf("open = %+v", r)
	}
}

// On a worker host (Beads through the desktop's proxy) nothing is recorded
// or claimed locally, and only the bead's own worker may ask, while the bead
// waits on nothing: checked before anything is written. What it writes, the
// desktop adopts from the shared note as that worker's question.
func TestDecisionWorkerHostOwnership(t *testing.T) {
	isolateDecisions(t)
	decisionStoreRemote = func() bool { return true }
	shipCard := `{"question":"Ship it?","class":3,"options":[{"label":"Ship"},{"label":"Wait"}]}`
	untouched := func(f *decisionFake, notes string, status string) {
		t.Helper()
		b, written, _ := f.snapshot()
		if len(written) != 0 || b.Notes != notes || b.Status != status {
			t.Fatalf("a refused ask wrote: notes %q (%q), status %s", written, b.Notes, b.Status)
		}
		if _, err := readQuestionCard(f.bead.ID); err == nil {
			t.Fatal("a refused ask wrote question.json")
		}
	}

	foreign := newDecisionFake("task-87", StatusInProgress, "")
	_, raw, err := askCardJSON(t, foreign, workerEnv("task-99"), shipCard)
	if d := wantEnvelope(t, err, raw, qmpNotAuthorized, 14); d["caller_bead"] != "task-99" {
		t.Fatalf("details = %+v", d)
	}
	_, raw, err = askCardJSON(t, foreign, envOf(), shipCard)
	wantEnvelope(t, err, raw, qmpNotAuthorized, 14)
	untouched(foreign, "", StatusInProgress)

	waiting := newDecisionFake("task-88", StatusNeedsMe, questionNotes)
	_, raw, err = askCardJSON(t, waiting, workerEnv("task-88"), shipCard)
	wantEnvelope(t, err, raw, qmpDecisionAlreadyOpen, 12)
	untouched(waiting, questionNotes, StatusNeedsMe)

	f := newDecisionFake("task-86", StatusInProgress, "PR: https://github.com/example/app/pull/3")
	out := askCard(t, f, workerEnv("task-86"), shipCard)
	if out.Outcome != "noted" || out.DecisionID != "" || len(out.Hash) != 8 || out.Warning == "" {
		t.Fatalf("worker-host ask = %+v", out)
	}
	if b, notes, _ := f.snapshot(); len(notes) != 1 || b.Status != StatusNeedsMe {
		t.Fatalf("notes %q, status %s", notes, b.Status)
	}
	if recs := beadDecisions(t, "task-86"); len(recs) != 0 {
		t.Fatalf("a worker host recorded decisions: %+v", recs)
	}
	for _, by := range []string{"human", "coordinator"} {
		_, err = answerNeedsMeBy(f.promptEnv(), "task-86", "1", "", out.Hash, by, "cli", "r", 3)
		wantQMP(t, err, qmpNotAuthorized, 14)
	}
	_, _, err = beadQuestion(f.promptEnv(), "task-86")
	wantQMP(t, err, qmpNotAuthorized, 14)

	// The desktop reads the same shared bead and adopts the question as
	// the bead's worker's, by the hash the worker was given.
	decisionStoreRemote = func() bool { return false }
	_, r, err := liveQuestionRecord(f.show, "task-86")
	if err != nil || r == nil || r.LegacyHash != out.Hash || r.Source != decisionSourceNote || r.AskedBy == nil || r.AskedBy.Bead != "task-86" {
		t.Fatalf("desktop adoption = %+v, %v", r, err)
	}
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-86", "o1", "", out.Hash, "human", "cli", "", -1); err != nil {
		t.Fatalf("the desktop's answer: %v", err)
	}
}

// A worker-host note cannot carry a checked plan's full digest, explicit
// option ids, a binding or a deadline: such an ask is refused before any
// write, never deferred with its terms dropped.
func TestDecisionWorkerHostRefusesTermsTheNoteCannotCarry(t *testing.T) {
	isolateDecisions(t)
	decisionStoreRemote = func() bool { return true }
	for name, tc := range map[string]struct {
		input string
		extra []string
	}{
		"plan digest": {input: `{"question":"Apply?","class":6,"options":[{"label":"Apply"},{"label":"Hold"}],"evidence":{"plan_digest":"9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b"}}`},
		"checked preview": {input: `{"question":"Apply?","class":6,"options":[{"label":"Apply"},{"label":"Hold"}]}`,
			extra: []string{"--iac-preview", "testdata/plans/tofu-update.json", "--iac-target", "org/app/staging", "--iac-expect", "create=1,update=1"}},
		"option ids":       {input: `{"question":"Apply?","class":3,"options":[{"id":"apply","label":"Apply"},{"label":"Hold"}]}`},
		"explicit binding": {input: `{"question":"Apply?","class":3,"options":[{"label":"Apply"},{"label":"Hold"}],"binding":{"kind":"plan","digest":"sha256:aaaa"}}`},
		"deadline":         {input: `{"question":"Apply?","class":3,"options":[{"label":"Apply"},{"label":"Hold"}],"expires_at":"2099-01-01T00:00:00Z"}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDecisionFake("task-89", StatusInProgress, "")
			_, raw, err := askCardJSON(t, f, workerEnv("task-89"), tc.input, tc.extra...)
			wantEnvelope(t, err, raw, qmpInvalidRequest, 10)
			if b, notes, _ := f.snapshot(); len(notes) != 0 || b.Status != StatusInProgress {
				t.Fatalf("a refused ask wrote: notes %q, status %s", notes, b.Status)
			}
		})
	}
}

// The dial-gated answer keeps main's eligibility exactly: an agent may
// answer only while the live notes still parse as the question's structured
// block (main's parseNeedsMeQuestion, same hash, not CRITICAL, a CLASS),
// whatever the record says. Housekeeping after the block keeps it eligible,
// as on main; a substantive note, an escalation or a new QUESTION: line
// leaves it to the operator, as on main. Widening this is a separate
// decision.
func TestDecisionAgentGatePinsMain(t *testing.T) {
	isolateDecisions(t)
	card := `{"question":"Close the superseded PR?","class":3,"class_reason":"close a superseded PR","options":[{"label":"Close it"},{"label":"Keep it"}]}`
	cases := []struct {
		name   string
		prefix string // a note before the question, "" for none
		tail   string // a note after it, "" for none
		want   bool   // main's answer: may an agent answer?
	}{
		{name: "no note after the block", want: true},
		{name: "a housekeeping AUTO note", tail: "AUTO: [coordinator L5 C2] handoff to a fresh worker", want: true},
		{name: "a PR note", tail: "PR: https://github.com/example/app/pull/9", want: true},
		{name: "a preview note", tail: "STAGE 2 PREVIEW: plan shows 4 in-place updates", want: false},
		{name: "a plain sentence", tail: "looked at the canary metrics meanwhile", want: false},
		{name: "a CRITICAL escalation", tail: "CRITICAL: the PR carries an unreleased migration", want: false},
		{name: "a QUESTION line in words", tail: "QUESTION: Or close it tomorrow?", want: false},
		{name: "a second CLASS line", tail: "CLASS: 5 — merging a migration", want: false},
		{name: "a RUN: command after the block", tail: "RUN: aws sso login", want: false},
		{name: "a RUN: command still pending before the block", prefix: "RUN: aws sso login", want: false},
		{name: "a RUN: command done (RAN:) before the block", prefix: "RUN: aws sso login\nRAN: aws sso login → ok", want: true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bead := fmt.Sprintf("task-9%d", i)
			for _, form := range []string{"id", "hash"} {
				f := newDecisionFake(bead+form, StatusInProgress, tc.prefix)
				out := askCard(t, f, workerEnv(bead+form), card)
				if tc.tail != "" {
					f.appendRaw(tc.tail)
				}
				b, _, _ := f.snapshot()
				q, ok := parseNeedsMeQuestion(b.Notes)
				// main's gate, as main's answerNeedsMeBy and needsMeGate read it.
				mainOK := !hasPendingRun(b.Notes) && ok && q.Hash == out.Hash && !q.isCritical() && q.ClassN >= 0
				if mainOK != tc.want {
					t.Fatalf("main's gate on %q = %v, the table says %v", tc.tail, mainOK, tc.want)
				}
				expect := out.DecisionID + "@1"
				if form == "hash" {
					expect = out.Hash
				}
				_, err := answerNeedsMeBy(f.promptEnv(), b.ID, "o1", "", expect, "coordinator", "cli", "0-diff", 3)
				if (err == nil) != mainOK {
					t.Fatalf("agent answer by %s after %q: err %v, main's gate says eligible=%v", form, tc.tail, err, mainOK)
				}
				if !mainOK {
					if got, _ := readDecisionClaim(b.ID, out.DecisionID); got != nil {
						t.Fatalf("a refused agent answer claimed the decision: %+v", got)
					}
				}
			}
		})
	}
}

// main's human-command gate is untouched by decision markers: a RUN:
// command still pending when another question expired or was withdrawn
// keeps every later structured question from agents, in the answer path
// and in the shared needs_me gate, exactly as main reads the notes.
func TestDecisionRunGatePinsMain(t *testing.T) {
	isolateDecisions(t)
	for _, l := range []string{"DECISION EXPIRED: Ship it? [1234abcd] (dec-0123456789ab@1) expired at 2026-12-05T09:10:00Z with no answer; nothing was chosen. Ask again if it is still wanted.",
		"DECISION WITHDRAWN: Ship it? [1234abcd] (dec-0123456789ab@1) by task-1's worker: decided to hold"} {
		if isAnswerBoundaryLine(l) {
			t.Fatalf("a decision marker became an answer boundary: %q", l)
		}
		for i, marker := range []string{l} {
			notes := "RUN: aws sso login\nwhy: the credentials expired\n" + marker + "\n" +
				"QUESTION: Close the superseded PR? Recommendation: 1 — 0-diff.\nOPTIONS:\n1. Close it\n2. Keep it\nCLASS: 3 — close a superseded PR"
			if !hasPendingRun(notes) {
				t.Fatalf("the RUN: command stopped counting after %q", marker)
			}
			b := Bead{ID: fmt.Sprintf("task-6%d", i), Status: StatusNeedsMe, Notes: notes}
			if g, reason, _ := evaluateNeedsMeGate(defaultConfig(), b, 7); g != nil || reason != needsMeGateRunCommand {
				t.Fatalf("needs_me gate = %+v %q", g, reason)
			}
			f := newDecisionFake(b.ID, StatusNeedsMe, notes)
			_, r, err := liveQuestionRecord(f.show, b.ID)
			if err != nil || r == nil {
				t.Fatalf("the operator's question = %+v, %v", r, err)
			}
			if _, err := answerNeedsMeBy(f.promptEnv(), b.ID, "o1", "", r.ID+"@1", "coordinator", "cli", "r", 3); err == nil || !strings.Contains(err.Error(), "pending RUN: command") {
				t.Fatalf("agent answer with a pending RUN: = %v", err)
			}
		}
	}
	// The real sequence: a RUN: is written past an open question with a
	// deadline, and the deadline passes. The question expires, but no
	// note lands and the bead keeps waiting on the command.
	t0 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	clock := t0
	decisionNow = func() time.Time { return clock }
	f := newDecisionFake("task-63", StatusInProgress, "")
	out := askCard(t, f, workerEnv("task-63"), `{"question":"Ship it?","class":3,"options":[{"label":"Ship"},{"label":"Wait"}],"expires_at":"2026-12-05T09:10:00Z"}`)
	f.appendRaw("RUN: aws sso login\nwhy: the credentials expired")
	clock = t0.Add(time.Hour)
	b, notesBefore, _ := f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: clock, beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	b, notes, told := f.snapshot()
	if len(notes) != len(notesBefore) || b.Status != StatusNeedsMe || len(told) != 0 || !hasPendingRun(b.Notes) {
		t.Fatalf("an expiry touched a bead waiting on a RUN:: notes %q, status %s, told %q", notes, b.Status, told)
	}
	if got, _ := readDecision("task-63", out.DecisionID); got.State != decisionStateExpired && got.State != decisionStateWithdrawn {
		t.Fatalf("record = %+v", got)
	}
}

// A decision's terminal effects (its note, the status, a prompt) only reach
// a bead still waiting on it, checked against the bead read now: a question
// written straight to the notes and not yet adopted, a RUN: command, or a
// delivery diagnostic about an earlier answer never lose their wait to it.
func TestDecisionTerminalEffectsScopedToLiveWait(t *testing.T) {
	isolateDecisions(t)
	card := `{"question":"Deploy the hotfix?","class":4,"options":[{"label":"Deploy"},{"label":"Wait"}]}`

	// An answer whose note failed, and a note-only successor the pass's
	// snapshot does not show.
	f := newDecisionFake("task-64", StatusInProgress, "")
	a := askCard(t, f, workerEnv("task-64"), card)
	f.set(func(f *decisionFake) { f.noteErr = errors.New("bd is down") })
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-64", "o1", "", a.DecisionID+"@1", "human", "cli", "", -1); err == nil {
		t.Fatal("the answer's note did not fail")
	}
	stale, _, _ := f.snapshot()
	f.set(func(f *decisionFake) { f.noteErr = nil })
	f.appendRaw("QUESTION: Roll back the canary?\nOPTIONS:\n1. Roll back\n2. Keep\nCLASS: 4 — canary")
	env := f.beadEnv()
	env.tell = func(string, string) error { t.Error("a fenced answer prompted the worker"); return nil }
	stale.Status = StatusInProgress // the pass read the bead mid-change
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: env, now: time.Now(), beads: []Bead{stale}}); err != nil {
		t.Fatal(err)
	}
	b, notes, _ := f.snapshot()
	if countPrefix(notes, "NEEDS_ME ANSWERED:") != 0 || b.Status != StatusNeedsMe || !strings.HasSuffix(b.Notes, "CLASS: 4 — canary") {
		t.Fatalf("the old answer reached the new wait: notes %q, status %s", notes, b.Status)
	}
	got, _ := readDecision("task-64", a.DecisionID)
	if got.State != decisionStateAnswered || got.FencedBy == "" || got.auditPending() {
		t.Fatalf("the fenced answer = %+v (audit pending %v)", got, got.auditPending())
	}
	if evs := answeredEvents(t); len(evs) != 1 {
		t.Fatalf("answered events = %d", len(evs))
	}

	// A card asked over the same moved-on bead fences the old answer
	// without writing its note after the newer question.
	m := newDecisionFake("task-64m", StatusInProgress, "")
	ma := askCard(t, m, workerEnv("task-64m"), card)
	m.set(func(m *decisionFake) { m.noteErr = errors.New("bd is down") })
	_, _ = answerNeedsMeBy(m.promptEnv(), "task-64m", "o1", "", ma.DecisionID+"@1", "human", "cli", "", -1)
	m.set(func(m *decisionFake) { m.noteErr = nil })
	m.appendRaw("RUN: aws sso login")
	m.set(func(m *decisionFake) { m.bead.Status = StatusInProgress })
	askCard(t, m, workerEnv("task-64m"), `{"question":"Roll back the canary?","class":4,"options":[{"label":"Roll back"},{"label":"Keep"}]}`)
	if _, mnotes, _ := m.snapshot(); countPrefix(mnotes, "NEEDS_ME ANSWERED:") != 0 {
		t.Fatalf("the fence wrote the old answer over a newer wait: %q", mnotes)
	}
	if got, _ := readDecision("task-64m", ma.DecisionID); got.FencedBy == "" || got.auditPending() {
		t.Fatalf("the fenced answer = %+v", got)
	}

	// decision withdraw over a bead that moved on: recorded, no marker.
	g := newDecisionFake("task-65", StatusInProgress, "")
	prev := decisionCmdBeads
	decisionCmdBeads = g.beadEnv
	t.Cleanup(func() { decisionCmdBeads = prev })
	ga := askCard(t, g, workerEnv("task-65"), card)
	g.appendRaw("QUESTION: Roll back the canary?\nOPTIONS:\n1. Roll back\n2. Keep\nCLASS: 4 — canary")
	var out strings.Builder
	if err := decisionCmd(decisionCmdEnv(&out, workerEnv("task-65")), []string{"withdraw", ga.DecisionID, "--reason", "superseded by hand"}); err != nil {
		t.Fatal(err)
	}
	gb, gnotes, _ := g.snapshot()
	if countPrefix(gnotes, "DECISION WITHDRAWN:") != 0 || gb.Status != StatusNeedsMe {
		t.Fatalf("a withdrawal marker over the newer wait: notes %q, status %s", gnotes, gb.Status)
	}
	if got, _ := readDecision("task-65", ga.DecisionID); got.State != decisionStateWithdrawn || got.FencedBy == "" {
		t.Fatalf("withdrawn = %+v", got)
	}

	// The note that an earlier answer's worker was not prompted is not a
	// close of the question asked after it.
	h := newDecisionFake("task-66", StatusNeedsMe, questionNotes)
	_, hr, _ := liveQuestionRecord(h.show, "task-66")
	h.appendRaw("the tap answer above was recorded but the worker was not prompted (no worker is running); prompt it with the answer")
	if _, r, err := liveQuestionRecord(h.show, "task-66"); err != nil || r == nil || r.ID != hr.ID || r.State != decisionStateOpen {
		t.Fatalf("after a delivery diagnostic = %+v, %v", r, err)
	}

	// A card whose note never landed is withdrawn, not raised, once the
	// bead has moved on (here: a RUN: command).
	k := newDecisionFake("task-67", StatusInProgress, "")
	k.set(func(k *decisionFake) { k.noteErr = errors.New("bd is down") })
	if _, _, err := askCardJSON(t, k, workerEnv("task-67"), card); err == nil {
		t.Fatal("the card's note did not fail")
	}
	r := onlyOpenDecision(t, "task-67")
	k.set(func(k *decisionFake) { k.noteErr = nil })
	k.appendRaw("RUN: aws sso login")
	kb, _, _ := k.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: k.beadEnv(), now: time.Now(), beads: []Bead{kb}}); err != nil {
		t.Fatal(err)
	}
	kb, knotes, _ := k.snapshot()
	if len(knotes) != 0 || kb.Status != StatusInProgress {
		t.Fatalf("an abandoned card was raised: notes %q, status %s", knotes, kb.Status)
	}
	if got, _ := readDecision("task-67", r.ID); got.State != decisionStateWithdrawn {
		t.Fatalf("record = %+v", got)
	}
}

// A keyed ask is keyed on what it would authorize: a preview regenerated at
// the same path (same counts, new content) conflicts, never returning the
// old decision; the same preview again dedupes.
func TestDecisionAskKeyPreviewContent(t *testing.T) {
	isolateDecisions(t)
	raw, err := os.ReadFile("testdata/plans/tofu-update.json")
	if err != nil {
		t.Fatal(err)
	}
	preview := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(preview, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f := newDecisionFake("task-68", StatusInProgress, "")
	card := `{"question":"Apply the staging plan?","class":6,"options":[{"label":"Apply"},{"label":"Hold"}],"key":"apply-staging"}`
	args := []string{"--iac-preview", preview, "--iac-target", "org/app/staging", "--iac-expect", "create=1,update=1"}
	first, out, err := askCardJSON(t, f, envOf(), card, args...)
	if err != nil {
		t.Fatalf("first ask: %v %s", err, out)
	}
	again, out, err := askCardJSON(t, f, envOf(), card, args...)
	if err != nil || !again.Deduped || again.DecisionID != first.DecisionID {
		t.Fatalf("same plan, same key = %+v %s %v", again, out, err)
	}
	if err := os.WriteFile(preview, append(raw, '\n', ' '), 0o600); err != nil { // regenerated: same counts, new bytes
		t.Fatal(err)
	}
	_, out, err = askCardJSON(t, f, envOf(), card, args...)
	wantEnvelope(t, err, out, qmpKeyConflict, 12)
	if r := onlyOpenDecision(t, "task-68"); r.ID != first.DecisionID || r.Binding == nil || r.Binding.Digest != sha256Hex(raw) {
		t.Fatalf("open = %+v", r)
	}
}

// failingAnswerSink refuses decision.answered events and passes the rest.
type failingAnswerSink struct{ next qmpEventSink }

func (s failingAnswerSink) Emit(e qmpEvent) error {
	if e.Kind == qmpEventDecisionAnswered {
		return errors.New("event sink unavailable")
	}
	return s.next.Emit(e)
}

// Fencing an earlier answer drops its bead effects, never its audit: an
// attested event that could not be written is retried until it lands.
func TestDecisionFencedAuditRetried(t *testing.T) {
	isolateDecisions(t)
	f := newDecisionFake("task-69", StatusInProgress, "")
	card := `{"question":"Deploy the hotfix?","class":4,"options":[{"label":"Deploy"},{"label":"Wait"}]}`
	a := askCard(t, f, workerEnv("task-69"), card)
	f.set(func(f *decisionFake) { f.noteErr = errors.New("bd is down") })
	if _, err := answerNeedsMeBy(f.promptEnv(), "task-69", "o1", "", a.DecisionID+"@1", "human", "cli", "", -1); err == nil {
		t.Fatal("the answer's note did not fail")
	}
	f.set(func(f *decisionFake) { f.noteErr = nil; f.bead.Status = StatusInProgress })
	restore := qmpSetSink(failingAnswerSink{next: qmpJournalSink{}})
	askCard(t, f, workerEnv("task-69"), `{"question":"Roll back the canary?","class":4,"options":[{"label":"Roll back"},{"label":"Keep"}]}`)
	got, _ := readDecision("task-69", a.DecisionID)
	if got.FencedBy == "" || !got.projected() || !got.auditPending() || !got.stepDone(decisionStepJournal) || got.stepDone(decisionStepEvent) {
		t.Fatalf("after the fence with the sink down: %+v", got.Projection)
	}
	if _, err := os.Stat(decisionMarkerPath("task-69")); err != nil {
		t.Fatalf("the pending audit left no work for the ticker: %v", err)
	}
	b, _, _ := f.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: time.Now(), beads: []Bead{b}}); err == nil {
		t.Fatal("the tick hid the audit failure")
	}
	restore()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: f.beadEnv(), now: time.Now(), beads: []Bead{b}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := readDecision("task-69", a.DecisionID); got.auditPending() {
		t.Fatalf("still pending: %+v", got.Projection)
	}
	if evs := answeredEvents(t); len(evs) != 1 {
		t.Fatalf("answered events = %d", len(evs))
	}

	// A withdrawal's event is retried the same way.
	g := newDecisionFake("task-70b", StatusNeedsMe, questionNotes)
	_, gr, _ := liveQuestionRecord(g.show, "task-70b")
	restore = qmpSetSink(failingKindSink{kind: qmpEventDecisionWithdrawn, next: qmpJournalSink{}})
	if _, err := withdrawDecision(g.beadEnv(), gr.ID, qmpActor{Kind: qmpKindOperator}, "", "asked in error", time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ := readDecision("task-70b", gr.ID); got.State != decisionStateWithdrawn || !got.auditPending() {
		t.Fatalf("withdrawn with the sink down = %+v", got.Projection)
	}
	restore()
	gb, _, _ := g.snapshot()
	if err := decisionTick(decisionTickEnv{decisionBeadEnv: g.beadEnv(), now: time.Now(), beads: []Bead{gb}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := readDecision("task-70b", gr.ID); got.auditPending() {
		t.Fatalf("still pending: %+v", got.Projection)
	}
}

// failingKindSink refuses one event kind and passes the rest.
type failingKindSink struct {
	kind string
	next qmpEventSink
}

func (s failingKindSink) Emit(e qmpEvent) error {
	if e.Kind == s.kind {
		return errors.New("event sink unavailable")
	}
	return s.next.Emit(e)
}
