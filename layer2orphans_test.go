package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Fixed times and pi-style session files: the main pi's session began
// orphanCurBegan; a running lane began orphanLaneBegan.
var (
	orphanCurBegan  = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	orphanLaneBegan = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	orphanTickNow   = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
)

const (
	orphanOldSession  = "/state/coordinator/exec/sessions/2026-12-01T00-00-00-000Z_old.jsonl"
	orphanCurSession  = "/state/coordinator/exec/sessions/2026-12-10T00-00-00-000Z_cur.jsonl"
	orphanLaneSession = "/state/coordinator/exec/tasks/sessions/2026-12-12T00-00-00-000Z_lane.jsonl"
	orphanGoneLane    = "/state/coordinator/exec/tasks/sessions/2026-12-05T00-00-00-000Z_gone.jsonl"
)

func orphanDialog(title string) layer2Dialog {
	return layer2Dialog{Method: "select", Title: title, Options: []string{"Allow once", "Reject"}}
}

// setupLayer2Liveness writes exec.json naming the current session, a lease
// for a running lane (this process) and one for a lane whose pi is gone.
func setupLayer2Liveness(t *testing.T) {
	t.Helper()
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, SessionID: "cur", SessionFile: orphanCurSession, Phase: execPhaseIdle}); err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	for _, l := range []execTaskLease{
		{Task: "task-live", DelegationID: "dlg-live", PID: pid, PIDStart: processStartTime(pid), SessionFile: orphanLaneSession, StartedAt: orphanLaneBegan},
		{Task: "task-gone", DelegationID: "dlg-gone", SessionFile: orphanGoneLane, StartedAt: orphanLaneBegan.Add(-7 * 24 * time.Hour)},
	} {
		if err := saveTaskLease(l); err != nil {
			t.Fatal(err)
		}
	}
}

func mustTake(t *testing.T, dlg layer2Dialog, session string, at time.Time) layer2Decision {
	t.Helper()
	d, _, err := takeLayer2Dialog(dlg, session, at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raiseLayer2Decision(d, nil, at); err != nil {
		t.Fatal(err)
	}
	return d
}

func pendingHashes(t *testing.T) []string {
	t.Helper()
	pending, err := pendingLayer2Decisions()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range pending {
		out = append(out, d.Hash)
	}
	slices.Sort(out)
	return out
}

func deskLayer2Hashes(t *testing.T) []string {
	t.Helper()
	items, err := readDeskEvents()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		if it.Kind == DeskDecisionNeeded && it.Target == layer2Target {
			out = append(out, it.ExpectHash)
		}
	}
	slices.Sort(out)
	return out
}

func sortedHashes(ds ...layer2Decision) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Hash
	}
	slices.Sort(out)
	return out
}

// Liveness is told from exec.json and the lane leases, and not at all while
// it can't be: another backend, no session, a session switch under way.
func TestLayer2LivenessOf(t *testing.T) {
	base := coordinatorExecMeta{Backend: rpcBackend, SessionID: "cur", SessionFile: orphanCurSession}
	lane := execTaskLease{Task: "t", SessionFile: orphanLaneSession, StartedAt: orphanLaneBegan}
	l := layer2LivenessOf(base, []execTaskLease{lane})
	if !l.Known || !l.Live[orphanCurSession] || !l.Live[orphanLaneSession] || len(l.Live) != 2 || !l.Since.Equal(orphanCurBegan) {
		t.Fatalf("liveness = %+v", l)
	}
	// A lane that began first moves Since back; one whose start is unknown
	// leaves it unknown.
	early := lane
	early.StartedAt = orphanCurBegan.Add(-time.Hour)
	if l := layer2LivenessOf(base, []execTaskLease{early}); !l.Since.Equal(early.StartedAt) {
		t.Errorf("since with an earlier lane = %v", l.Since)
	}
	starting := execTaskLease{Task: "t2"}
	if l := layer2LivenessOf(base, []execTaskLease{starting}); !l.Known || !l.Since.IsZero() {
		t.Errorf("a lane of unknown start = %+v", l)
	}
	// A session file pi didn't name falls back to the fresh rotation that
	// made it.
	odd := base
	odd.SessionFile = "/s/odd.jsonl"
	odd.Rotation = &execRotation{NewID: "cur", Fresh: true, Result: "ready", At: orphanCurBegan}
	if l := layer2LivenessOf(odd, nil); !l.Since.Equal(orphanCurBegan) {
		t.Errorf("since from the rotation = %v", l.Since)
	}
	odd.Rotation = nil
	if l := layer2LivenessOf(odd, nil); !l.Known || !l.Since.IsZero() {
		t.Errorf("since with nothing to tell = %+v", l)
	}
	for name, m := range map[string]coordinatorExecMeta{
		"herdr backend":   {Backend: coordinatorExecBackendHerdr, SessionFile: orphanCurSession},
		"no session":      {Backend: rpcBackend},
		"rotation starts": {Backend: rpcBackend, SessionFile: orphanCurSession, Rotation: &execRotation{Result: "starting"}},
		"rotation queued": {Backend: rpcBackend, SessionFile: orphanCurSession, Rotation: &execRotation{Result: "pending"}},
	} {
		if l := layer2LivenessOf(m, nil); l.Known {
			t.Errorf("%s: liveness known: %+v", name, l)
		}
	}
}

// A pending decision is orphaned when no session that raised it may still
// run, or, recorded without its sessions, when it was last raised before
// every running session began; never when liveness is unknown.
func TestLayer2Orphaned(t *testing.T) {
	l := layer2LivenessOf(coordinatorExecMeta{Backend: rpcBackend, SessionFile: orphanCurSession},
		[]execTaskLease{{Task: "t", SessionFile: orphanLaneSession, StartedAt: orphanLaneBegan}})
	l.Now = orphanTickNow
	at := orphanCurBegan.Add(-time.Hour)
	for _, c := range []struct {
		name string
		d    layer2Decision
		want bool
	}{
		{"the main pi's", layer2Decision{Sessions: []string{orphanCurSession}, LastRaisedAt: at}, false},
		{"a running lane's", layer2Decision{Sessions: []string{orphanLaneSession}, LastRaisedAt: at}, false},
		{"an ended session's", layer2Decision{Sessions: []string{orphanOldSession}, LastRaisedAt: at}, true},
		// An answer reaches the pi running now, so a question raised
		// recently stays answerable even though its session has ended:
		// a disposable main session ends at the end of its turn.
		{"an ended session's, just raised", layer2Decision{Sessions: []string{orphanOldSession}, LastRaisedAt: orphanTickNow.Add(-time.Hour)}, false},
		{"an ended session's, past the grace", layer2Decision{Sessions: []string{orphanOldSession}, LastRaisedAt: orphanTickNow.Add(-layer2OrphanGrace)}, true},
		{"asked again by a running one", layer2Decision{Sessions: []string{orphanOldSession, orphanCurSession}}, false},
		{"legacy, before every session", layer2Decision{LastRaisedAt: at}, true},
		{"legacy, since", layer2Decision{LastRaisedAt: orphanCurBegan.Add(time.Hour)}, false},
		{"legacy, no time", layer2Decision{}, false},
		{"answered", layer2Decision{Sessions: []string{orphanOldSession}, Answer: &layer2Answer{Choice: 1}}, false},
	} {
		if got := l.orphaned(c.d); got != c.want {
			t.Errorf("%s: orphaned = %v, want %v", c.name, got, c.want)
		}
	}
	if (layer2Liveness{}).orphaned(layer2Decision{Sessions: []string{orphanOldSession}}) {
		t.Error("orphaned with liveness unknown")
	}
}

// Each raise records the session that raised it, latest last, bounded; an
// unknown session adds nothing. A retired question raised again asks afresh.
func TestTakeLayer2DialogRecordsSessions(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Now().UTC()
	dlg := orphanDialog("record me")
	for _, s := range []string{"a", "b", "", "a"} {
		if _, _, err := takeLayer2Dialog(dlg, s, now); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := loadLayer2Decision(dlg.prompt().Hash)
	if !slices.Equal(d.Sessions, []string{"b", "a"}) || d.Raised != 4 {
		t.Fatalf("sessions = %q, raised %d", d.Sessions, d.Raised)
	}
	var many []string
	for i := range layer2SessionsKept + 3 {
		many = withLayer2Session(many, string(rune('a'+i)))
	}
	if len(many) != layer2SessionsKept || many[len(many)-1] != string(rune('a'+layer2SessionsKept+2)) {
		t.Fatalf("bounded sessions = %q", many)
	}

	d.Answer = &layer2Answer{By: "ticker", At: now, Expires: now, Retired: layer2OrphanReason}
	if err := withLayer2Decisions(func() error { return saveLayer2Decision(d) }); err != nil {
		t.Fatal(err)
	}
	again, replay, err := takeLayer2Dialog(dlg, "c", now.Add(time.Minute))
	if err != nil || replay != nil || again.Answer != nil || again.Raised != 1 || !slices.Equal(again.Sessions, []string{"c"}) {
		t.Fatalf("raised after retirement = %+v %+v %v", again, replay, err)
	}
}

// The ticker's automatic path retires only orphaned questions: one raised
// by the main pi's session, by a running lane, raised again by a running
// session, or recorded without sessions since a running one began, stays
// waiting. Each retirement archives its desk event and is journaled, and
// nothing at all is retired while Layer 2's liveness can't be told.
func TestLayer2OrphanTickHookNeverRetiresLive(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	setupLayer2Liveness(t)
	tk := Ticker{log: log.New(io.Discard, "", 0)}
	sweep := func() {
		t.Helper()
		layer2LastOrphanSweep.Store(0)
		if err := layer2OrphanTickHook(tk, tickPass{Now: orphanTickNow}); err != nil {
			t.Fatal(err)
		}
	}

	liveMain := mustTake(t, orphanDialog("main"), orphanCurSession, orphanCurBegan.Add(time.Hour))
	liveLane := mustTake(t, orphanDialog("lane"), orphanLaneSession, orphanLaneBegan.Add(time.Hour))
	liveLegacy := mustTake(t, orphanDialog("legacy, since"), "", orphanLaneBegan.Add(time.Hour))
	reraised := mustTake(t, orphanDialog("asked again"), orphanOldSession, orphanCurBegan.Add(-48*time.Hour))
	reraised = mustTake(t, orphanDialog("asked again"), orphanCurSession, orphanCurBegan.Add(time.Hour))
	ended := mustTake(t, orphanDialog("ended"), orphanOldSession, orphanCurBegan.Add(-48*time.Hour))
	goneLane := mustTake(t, orphanDialog("gone lane"), orphanGoneLane, orphanCurBegan.Add(time.Hour))
	legacy := mustTake(t, orphanDialog("legacy, before"), "", orphanCurBegan.Add(-time.Hour))
	// A disposable main session ends with its turn, so a question it just
	// raised is still the operator's to answer: the answer is announced to
	// the successor, which can retry the step.
	recent := mustTake(t, orphanDialog("just raised, session ended"), orphanOldSession, orphanTickNow.Add(-time.Hour))
	live := sortedHashes(liveMain, liveLane, liveLegacy, reraised, recent)
	orphans := sortedHashes(ended, goneLane, legacy)

	// Unknown liveness retires nothing, orphan-looking or not.
	if err := saveCoordinatorExecMeta(coordinatorExecMeta{Backend: rpcBackend, SessionFile: orphanCurSession, Rotation: &execRotation{Result: "starting"}}); err != nil {
		t.Fatal(err)
	}
	sweep()
	if got := pendingHashes(t); len(got) != 8 {
		t.Fatalf("retired while liveness was unknown: pending %q", got)
	}
	setupLayer2Liveness(t)

	sweep()
	if got := pendingHashes(t); !slices.Equal(got, live) {
		t.Fatalf("pending after the sweep = %q, want the live %q", got, live)
	}
	if got := deskLayer2Hashes(t); !slices.Equal(got, live) {
		t.Fatalf("desk after the sweep = %q, want the live %q", got, live)
	}
	for _, h := range orphans {
		d, err := loadLayer2Decision(h)
		if err != nil || d.Answer == nil || d.Answer.Retired != layer2OrphanReason || d.Answer.By != layer2RetiredByTicker || d.replayable(orphanTickNow) {
			t.Errorf("[%s] retirement = %+v %v", h, d.Answer, err)
		}
	}
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var journaled []string
	for _, r := range recs {
		if r.Kind == journalLayer2Retired {
			if !strings.HasPrefix(r.Text, layer2RetiredPrefix) || !strings.Contains(r.Text, "by ticker: "+layer2OrphanReason) {
				t.Errorf("journal text = %q", r.Text)
			}
			for _, h := range orphans {
				if strings.Contains(r.Text, "["+h+"]") {
					journaled = append(journaled, h)
				}
			}
		}
	}
	slices.Sort(journaled)
	if !slices.Equal(journaled, orphans) {
		t.Fatalf("journaled %q, want %q", journaled, orphans)
	}
	if !strings.Contains(recs[len(recs)-1].Text, "by session ") && !strings.Contains(recs[0].Text, "by session ") {
		t.Errorf("no journal record names the session that asked: %+v", recs)
	}

	// A second sweep finds nothing more.
	sweep()
	if got := pendingHashes(t); !slices.Equal(got, live) {
		t.Fatalf("pending after a second sweep = %q", got)
	}
	if recs2, _ := readJournal(time.Time{}); len(recs2) != len(recs) {
		t.Fatalf("a second sweep journaled again: %d records, was %d", len(recs2), len(recs))
	}
}

// `quartermaster desk retire` retires orphaned questions by hash or all at
// once, journaled; refuses a live one, an unknown one, a bad call and Layer
// 2 itself, retiring nothing then; and reports one already settled.
func TestDeskRetireCmd(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	setupLayer2Liveness(t)
	live := mustTake(t, orphanDialog("live"), orphanCurSession, orphanCurBegan.Add(time.Hour))
	first := mustTake(t, orphanDialog("first orphan"), orphanOldSession, orphanCurBegan.Add(-time.Hour))
	second := mustTake(t, orphanDialog("second orphan"), "", orphanCurBegan.Add(-time.Hour))
	c, ok := lookupSubcommand(cmdParentDesk, []string{"retire"})
	if !ok {
		t.Fatal("desk retire is not registered")
	}
	run := func(getenv func(string) string, args ...string) (string, error) {
		var out bytes.Buffer
		if getenv == nil {
			getenv = func(string) string { return "" }
		}
		err := c.Run(commandEnv{Cfg: Config{Operator: "human"}, Stdout: &out, Stderr: io.Discard, Getenv: getenv}, args)
		return out.String(), err
	}

	// An answer to an orphan is refused, pointing at retirement.
	env := promptEnv{cfg: Config{Operator: "human"}}
	if _, err := answerLayer2(env, "1", first.Hash, "human", ""); err == nil || !strings.Contains(err.Error(), "orphaned: "+layer2OrphanReason) ||
		!strings.Contains(err.Error(), layer2RetireHint(first.Hash)) {
		t.Fatalf("answer to an orphan: err = %v", err)
	}

	for _, bad := range []struct {
		args []string
		want string
	}{
		{nil, "usage"},
		{[]string{first.Hash, "--orphaned"}, "usage"},
		{[]string{"nothex"}, "not a decision hash"},
		{[]string{"0badc0de"}, "no question [0badc0de]"},
		{[]string{live.Hash}, "is not orphaned"},
		{[]string{first.Hash, live.Hash}, "is not orphaned"},
		{[]string{first.Hash, "--by", " "}, "--by is empty"},
	} {
		if _, err := run(nil, bad.args...); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("desk retire %q: err = %v, want %q", bad.args, err, bad.want)
		}
	}
	layer2 := func(k string) string {
		if k == layerEnv {
			return layerExec
		}
		return ""
	}
	if _, err := run(layer2, first.Hash); err == nil || !strings.Contains(err.Error(), "background coordinator") {
		t.Errorf("Layer 2 retired: err = %v", err)
	}
	if got := pendingHashes(t); len(got) != 3 {
		t.Fatalf("a refused call retired something: pending %q", got)
	}

	out, err := run(nil, first.Hash, "--by", "human", "--reason", "cleaning up")
	if err != nil || !strings.Contains(out, "retired quartermaster-exec's question ["+first.Hash+"]") {
		t.Fatalf("retire one: %q %v", out, err)
	}
	if got := deskLayer2Hashes(t); slices.Contains(got, first.Hash) || len(got) != 2 {
		t.Fatalf("desk after retiring one = %q", got)
	}
	recs, _ := readJournal(time.Time{})
	if len(recs) != 1 || recs[0].Kind != journalLayer2Retired || !strings.Contains(recs[0].Text, "by human via desk retire: "+layer2OrphanReason+"; cleaning up") ||
		!strings.Contains(recs[0].Text, "2026-12-01T00-00-00-000Z_old.jsonl") {
		t.Fatalf("journal = %+v", recs)
	}
	if out, err := run(nil, first.Hash); err != nil || !strings.Contains(out, "already retired") {
		t.Errorf("retire it again: %q %v", out, err)
	}
	if _, err := answerLayer2(env, "1", first.Hash, "human", ""); err == nil || !strings.Contains(err.Error(), "retired without an answer by human") {
		t.Errorf("answer to a retired question: err = %v", err)
	}

	out, err = run(nil, "--orphaned", "--json")
	var doc struct {
		Retired []layer2Retired `json:"retired"`
	}
	if err != nil || json.Unmarshal([]byte(out), &doc) != nil || len(doc.Retired) != 1 || doc.Retired[0].Hash != second.Hash || doc.Retired[0].By != "coordinator" {
		t.Fatalf("retire --orphaned: %q %v", out, err)
	}
	if out, err := run(nil, "--orphaned"); err != nil || !strings.Contains(out, "nothing to retire") {
		t.Errorf("nothing left: %q %v", out, err)
	}
	if got := pendingHashes(t); !slices.Equal(got, []string{live.Hash}) {
		t.Fatalf("pending = %q, want only the live question", got)
	}
}

// Orphaned questions say so in plain words wherever they wait: the desk
// view offers retirement in place of an answer and drops their answer
// links, and the board's row, its decision queue card, the prompt command
// and tap links all name them orphaned and how to retire them.
func TestLayer2OrphansShownInPlainWords(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	setupLayer2Liveness(t)
	now := time.Now().UTC()
	orphan := mustTake(t, orphanDialog("an orphan"), orphanOldSession, orphanCurBegan.Add(-time.Hour))
	events, err := readDeskEvents()
	if err != nil || len(events) != 1 {
		t.Fatalf("desk events = %+v %v", events, err)
	}
	events[0].TapLinks = []DeskTapLink{{Option: 1, Label: "Allow once", URL: "http://tap/1"}}
	orphans := layer2OrphanedHashes(events)
	if !orphans[orphan.Hash] {
		t.Fatalf("orphaned hashes = %v", orphans)
	}
	if layer2OrphanedHashes(nil) != nil {
		t.Error("orphans looked up with no Layer 2 question on the desk")
	}
	doc := buildDeskContext(Config{Operator: "human"}, deskContextInput{events: events, layer2Orphans: orphans, now: now})
	v := doc.NeedsYourDecision[0]
	if v.Orphaned != layer2OrphanReason+", "+layer2OrphanMeans || v.Answer != layer2RetireHint(orphan.Hash) || len(v.TapLinks) != 0 {
		t.Fatalf("desk decision = %+v", v)
	}
	text, _ := renderDeskContext(doc, now, false)
	for _, want := range []string{
		"orphaned: the Layer 2 session that asked has ended, so an answer would reach no one",
		"  retire it instead: quartermaster desk retire " + orphan.Hash,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("desk view lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "quartermaster answer") || strings.Contains(text, "http://tap/1") {
		t.Errorf("desk view offers an answer to an orphan:\n%s", text)
	}
	var b strings.Builder
	writeDeskDecisionRepeat(&b, deskDecisionView{Target: layer2Target, Kind: layer2DecisionKind, Orphaned: v.Orphaned, Answer: v.Answer, DayCount: 9})
	if got := b.String(); !strings.Contains(got, "orphaned: the Layer 2 session that asked has ended") || !strings.Contains(got, "(`quartermaster desk retire "+orphan.Hash+"`)") {
		t.Errorf("repeat line = %q", got)
	}
	// A live question keeps its answer.
	live := buildDeskContext(Config{Operator: "human"}, deskContextInput{events: events, now: now}).NeedsYourDecision[0]
	if live.Orphaned != "" || !strings.HasPrefix(live.Answer, "quartermaster answer quartermaster-exec") {
		t.Errorf("live desk decision = %+v", live)
	}

	// The board and its queue.
	pending, _ := pendingLayer2Decisions()
	rows := buildRows(Config{}, boardData{Layer2: pending}, sortPriority)
	var row *boardRow
	for i := range rows {
		if rows[i].header == "" && rows[i].task.ID == layer2Target {
			row = &rows[i]
		}
	}
	if row == nil || !strings.HasPrefix(row.line, "orphaned: "+layer2OrphanReason+", "+layer2OrphanMeans) || !strings.Contains(row.line, "retire: "+layer2RetireOrphanedHint) {
		t.Fatalf("board row = %+v", row)
	}
	items, _ := buildQueueItems(rows, SnoozeState{}, now, false)
	if len(items) != 1 || items[0].summary != row.line {
		t.Fatalf("queue = %+v", items)
	}
	liveQ := mustTake(t, orphanDialog("a live one"), orphanCurSession, now)
	pending, _ = pendingLayer2Decisions()
	if line := layer2Row(pending).line; !strings.HasPrefix(line, "Layer 2 asks: ") || !strings.Contains(line, "1 orphaned, "+layer2OrphanReason) {
		t.Errorf("mixed row line = %q", line)
	}

	// The prompt command, and the board's A, which reads the oldest live one.
	if p, _, err := layer2Prompt(""); err != nil || p.Hash != liveQ.Hash {
		t.Errorf("oldest live prompt = %+v %v", p, err)
	}
	shown, err := showLayer2Prompts(Config{Operator: "human"})
	if err != nil || !strings.Contains(shown, "asked ["+orphan.Hash+"]") || !strings.Contains(shown, "orphaned: "+layer2OrphanReason) ||
		!strings.Contains(shown, "retire: quartermaster desk retire "+orphan.Hash) || !strings.Contains(shown, "--expect "+liveQ.Hash) || strings.Contains(shown, "--expect "+orphan.Hash) {
		t.Errorf("prompt command:\n%s", shown)
	}
	if _, err := retireLayer2Decisions([]string{liveQ.Hash}, "human", "", "", now); err == nil {
		t.Fatal("a live question was retired")
	}
	if err := withLayer2Decisions(func() error {
		d, _ := loadLayer2Decision(liveQ.Hash)
		d.Answer = &layer2Answer{Choice: 2, Label: "Reject", By: "human", At: now, Expires: now}
		return saveLayer2Decision(d)
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := layer2Prompt(""); !errors.Is(err, errNoPrompt) || !strings.Contains(err.Error(), "the 1 question it has waiting is orphaned") ||
		!strings.Contains(err.Error(), layer2RetireOrphanedHint) {
		t.Errorf("only orphans left: err = %v", err)
	}
}

// The digest mentions each retirement once: the one journaled since the
// last digest, not one before it.
func TestDigestMentionsLayer2RetirementsOnce(t *testing.T) {
	prev := digestState{At: t0.Add(-time.Hour)}
	in := digestInputs{journal: []journalRecord{
		{At: t0.Add(-2 * time.Hour), Kind: journalLayer2Retired, Text: layer2RetiredPrefix + "quartermaster-exec's question [aaaaaaaa] \"old\", without an answer, by ticker: " + layer2OrphanReason},
		{At: t0.Add(-time.Minute), Kind: journalLayer2Retired, Text: layer2RetiredPrefix + "quartermaster-exec's question [bbbbbbbb] \"new\", without an answer, by ticker: " + layer2OrphanReason},
		{At: t0.Add(-time.Minute), Kind: journalPrompt, Text: "LAYER2 ANSWERED: something"},
	}}
	d, _ := buildDigestFor(in, prev, Config{}, t0)
	var lines []string
	for _, c := range d.Changes() {
		if strings.HasPrefix(c, "retired: ") {
			lines = append(lines, c)
		}
	}
	if len(lines) != 1 || lines[0] != "retired: quartermaster-exec's question [bbbbbbbb] \"new\", without an answer, by ticker: "+layer2OrphanReason {
		t.Fatalf("retired lines = %q in %q", lines, d.Changes())
	}
	if d, _ := buildDigestFor(in, digestState{}, Config{}, t0); len(d.Changes()) != 0 {
		t.Errorf("a first digest reported changes: %q", d.Changes())
	}

	var since time.Time
	env := digestEnv{
		open:    func() ([]Task, error) { return nil, nil },
		closed:  func(time.Time) ([]Task, error) { return nil, nil },
		agents:  func() ([]Agent, error) { return nil, nil },
		ticker:  func() TickerState { return TickerState{} },
		journal: func(s time.Time) ([]journalRecord, error) { since = s; return in.journal, nil },
	}
	got, _, err := gatherDigest(env, prev)
	if err != nil || len(got.journal) != 3 || !since.Equal(prev.At) {
		t.Fatalf("gathered journal %d since %v: %v", len(got.journal), since, err)
	}
}
