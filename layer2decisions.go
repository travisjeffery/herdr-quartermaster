package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Layer 2's decisions. quartermaster-exec runs pi headless, so nobody is at
// it to answer a dialog. When its pi raises one — a guard ask (in Layer 2,
// pi/quartermaster.ts asks about an ask-listed command with a select dialog)
// or any extension's confirm, select, input or editor — the supervisor
// declines it at once, so Layer 2 keeps working and taking delegations, and
// records it here as a decision for the operator: one file per distinct
// dialog, named by its hash, under <state>/coordinator/exec/decisions/. A
// decision_needed desk event bound to that hash puts it to the operator, who
// answers it with `quartermaster answer quartermaster-exec <choice> --expect
// <hash> --by <operator>`, on the board or by tap. Only the operator answers
// one: Layer 2 never approves its own question.
//
// The dialog the answer was for is gone by then. So the answer is kept for
// layer2AnswerTTL, the supervisor tells Layer 2 about it once, and when its
// pi raises the same dialog again (Layer 2 retries the step) the supervisor
// answers it the operator's way, once.
//
// A question outlives the pi session that raised it when Layer 2 moves to a
// fresh session or a task coordinator ends: nobody is left to retry the
// step, so an answer would reach no one. Each decision records the sessions
// that raised it, and one that no running session raised is orphaned
// (layer2orphans.go): it is shown so, refuses an answer, and is retired
// rather than answered, by `quartermaster desk retire` or the ticker.

const (
	// layer2Target is what an answer names in place of a task.
	layer2Target = coordinatorExecActor
	// layer2AnswerTTL is how long an answer waits for its dialog to come back.
	layer2AnswerTTL = time.Hour
	// layer2DecisionKeep is how long a decision whose answer is spent or ran
	// out stays on record; the journal keeps every answer.
	layer2DecisionKeep = 7 * 24 * time.Hour
	// layer2DecisionKind is a Layer 2 decision's desk key kind.
	layer2DecisionKind = "layer2"
	// layer2GuardAskTitle starts the guard ask pi/quartermaster.ts raises.
	layer2GuardAskTitle      = "pi guard asks: Bash command"
	deskReasonLayer2GuardAsk = "layer2_guard_ask"
	deskReasonLayer2Dialog   = "layer2_dialog"
	layer2AnswerTextMax      = 4000
)

var layer2HashRE = regexp.MustCompile(`^[0-9a-f]{8}$`)

func layer2DecisionsDir() string { return filepath.Join(coordinatorExecDir(), "decisions") }
func layer2DecisionPath(hash string) string {
	return filepath.Join(layer2DecisionsDir(), hash+".json")
}

// layer2Dialog is an extension dialog as pi's RPC mode sends it.
type layer2Dialog struct {
	Method  string   `json:"method"`
	Title   string   `json:"title"`
	Message string   `json:"message,omitempty"`
	Options []string `json:"options,omitempty"`
}

// layer2DialogOf reads the dialog an extension_ui_request carries.
func layer2DialogOf(raw []byte) layer2Dialog {
	var ui struct {
		Method  string   `json:"method"`
		Title   string   `json:"title"`
		Message string   `json:"message"`
		Options []string `json:"options"`
	}
	_ = json.Unmarshal(raw, &ui)
	return layer2Dialog{Method: ui.Method, Title: ui.Title, Message: ui.Message, Options: ui.Options}
}

// guardAsk reports whether d is quartermaster's own guard asking about a
// command.
func (d layer2Dialog) guardAsk() bool {
	return d.Method == "select" && strings.HasPrefix(d.Title, layer2GuardAskTitle)
}

// prompt is the dialog as quartermaster shows any approval prompt: its
// lines, numbered options (none for input and editor, which take text) and
// the hash that names it.
func (d layer2Dialog) prompt() ApprovalPrompt {
	var lines []string
	if !d.guardAsk() {
		lines = append(lines, fmt.Sprintf("Layer 2 (%s): an extension asks (%s)", layer2Target, d.Method))
	}
	for _, text := range []string{d.Title, d.Message} {
		for _, l := range strings.Split(text, "\n") {
			if l = strings.TrimRight(l, " \t\r"); strings.TrimSpace(l) != "" {
				lines = append(lines, l)
			}
		}
	}
	p := ApprovalPrompt{Lines: lines, Numbered: true}
	labels := d.Options
	if d.Method == "confirm" {
		labels = []string{"Yes", "No"}
	}
	if d.Method == "confirm" || d.Method == "select" {
		for i, l := range labels {
			p.Options = append(p.Options, PromptOption{Number: i + 1, Label: l})
		}
	}
	p.Hash = promptHash(p)
	return p
}

// layer2Decision is one dialog Layer 2's pi raised, and the operator's
// answer once given.
type layer2Decision struct {
	Hash         string        `json:"hash"`
	Dialog       layer2Dialog  `json:"dialog"`
	RaisedAt     time.Time     `json:"raised_at"`
	LastRaisedAt time.Time     `json:"last_raised_at"`
	Raised       int           `json:"raised"`
	Answer       *layer2Answer `json:"answer,omitempty"`
	// Sessions are the session files of the Layer 2 pis that raised it, the
	// main pi's or a task coordinator's, latest last; none on a decision
	// recorded before they were kept.
	Sessions []string `json:"sessions,omitempty"`
	// Orphaned marks a pending decision no running Layer 2 session raised,
	// as pendingLayer2Decisions reads it; never stored.
	Orphaned bool `json:"-"`
}

// layer2Answer is the operator's answer to a decision.
type layer2Answer struct {
	// Choice is the option's number; 0 answers an input or editor with Text.
	Choice  int       `json:"choice,omitempty"`
	Label   string    `json:"label,omitempty"`
	Text    string    `json:"text,omitempty"`
	By      string    `json:"by"`
	Via     string    `json:"via,omitempty"`
	At      time.Time `json:"at"`
	Expires time.Time `json:"expires"`
	// Announced is when pi accepted the notice that names this answer.
	Announced time.Time `json:"announced,omitzero"`
	// Used is when the supervisor answered the dialog's return with it.
	Used time.Time `json:"used,omitzero"`
	// Retired, when set, makes this no answer: the decision was retired
	// without one, for this reason (layer2orphans.go). Expires is At, so it
	// is never given to a dialog or announced.
	Retired string `json:"retired,omitempty"`
}

func (d layer2Decision) prompt() ApprovalPrompt { return d.Dialog.prompt() }

func (d layer2Decision) reason() string {
	if d.Dialog.guardAsk() {
		return deskReasonLayer2GuardAsk
	}
	return deskReasonLayer2Dialog
}

// replayable reports whether d's answer still waits for its dialog.
func (d layer2Decision) replayable(now time.Time) bool {
	return d.Answer != nil && d.Answer.Used.IsZero() && now.Before(d.Answer.Expires)
}

// response is the extension_ui_response that gives answer a to dialog id.
func (a layer2Answer) response(id string, d layer2Dialog) map[string]any {
	r := map[string]any{"type": "extension_ui_response", "id": id}
	switch d.Method {
	case "confirm":
		r["confirmed"] = a.Choice == 1
	case "select":
		r["value"] = a.Label
	default:
		r["value"] = a.Text
	}
	return r
}

func (a layer2Answer) String() string {
	if a.Retired != "" {
		return "retired without an answer (" + a.Retired + ")"
	}
	if a.Choice == 0 {
		return fmt.Sprintf("text %q", shortTitle(a.Text, 80))
	}
	return fmt.Sprintf("%d. %s", a.Choice, a.Label)
}

// withLayer2Decisions runs fn holding the decisions' lock: the supervisor
// and every answering process read, change and write them under it.
func withLayer2Decisions(fn func() error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.withAdvisoryLock(context.Background(), "layer2-decisions", fn)
	}
	if err := rpcPrivateDir(coordinatorExecDir()); err != nil {
		return err
	}
	if err := rpcPrivateDir(layer2DecisionsDir()); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(layer2DecisionsDir(), "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func loadLayer2Decision(hash string) (layer2Decision, error) {
	var d layer2Decision
	if !layer2HashRE.MatchString(hash) {
		return d, fmt.Errorf("%q is not a decision hash (8 hex digits)", hash)
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return d, err
	} else if ok {
		sd, found, gerr := rt.ops.GetLayer2Decision(context.Background(), hash)
		if gerr != nil {
			return d, gerr
		}
		if !found {
			return d, fs.ErrNotExist
		}
		return storeConvert[layer2Decision](sd)
	}
	err := rpcLoad(layer2DecisionPath(hash), &d)
	return d, err
}

func saveLayer2Decision(d layer2Decision) error {
	if !layer2HashRE.MatchString(d.Hash) {
		return fmt.Errorf("%q is not a decision hash", d.Hash)
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sd, cerr := storeConvert[store.Layer2Decision](d)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveLayer2Decision(context.Background(), sd)
	}
	return rpcSave(layer2DecisionPath(d.Hash), d)
}

// takeLayer2Dialog is the supervisor's step for a dialog the pi running
// session (its session file; "" when unknown) raised. With an answer for it
// still waiting, it spends that answer and returns it to give. Otherwise it
// records the dialog as a pending decision, a new one or the same one raised
// again, with session among those that raised it, for the caller to put to
// the operator.
func takeLayer2Dialog(dlg layer2Dialog, session string, now time.Time) (d layer2Decision, replay *layer2Answer, err error) {
	p := dlg.prompt()
	err = withLayer2Decisions(func() error {
		cur, lerr := loadLayer2Decision(p.Hash)
		switch {
		case lerr == nil && cur.replayable(now):
			cur.Answer.Used = now
			if err := saveLayer2Decision(cur); err != nil {
				return err
			}
			d, replay = cur, cur.Answer
			return nil
		case lerr == nil && cur.Answer == nil:
			cur.Raised++
			cur.LastRaisedAt = now
			d = cur
		case lerr == nil || errors.Is(lerr, fs.ErrNotExist):
			// New, or its last answer was spent, ran out or was a
			// retirement: ask again.
			d = layer2Decision{Hash: p.Hash, Dialog: dlg, RaisedAt: now, LastRaisedAt: now, Raised: 1}
		default:
			return lerr
		}
		d.Sessions = withLayer2Session(d.Sessions, session)
		pruneLayer2DecisionsLocked(now)
		return saveLayer2Decision(d)
	})
	return d, replay, err
}

// pruneLayer2DecisionsLocked drops decisions whose answers were spent or ran
// out over layer2DecisionKeep ago. Pending ones stay: their desk events wait
// on the operator.
func pruneLayer2DecisionsLocked(now time.Time) {
	all, _ := listLayer2Decisions()
	rt, pg, rerr := openRuntimePG(context.Background())
	if rerr != nil {
		return
	}
	for _, d := range all {
		if d.Answer != nil && !d.replayable(now) && now.Sub(d.Answer.At) > layer2DecisionKeep {
			if pg {
				_ = rt.ops.DeleteLayer2Decision(context.Background(), d.Hash)
			} else {
				_ = os.Remove(layer2DecisionPath(d.Hash))
			}
		}
	}
}

// listLayer2Decisions is every decision on record, oldest first.
func listLayer2Decisions() ([]layer2Decision, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ListLayer2Decisions(context.Background())
		if lerr != nil {
			return nil, lerr
		}
		if len(list) == 0 {
			return nil, nil
		}
		out, cerr := storeConvert[[]layer2Decision](list)
		if cerr != nil {
			return nil, cerr
		}
		sort.Slice(out, func(i, j int) bool {
			if !out[i].RaisedAt.Equal(out[j].RaisedAt) {
				return out[i].RaisedAt.Before(out[j].RaisedAt)
			}
			return out[i].Hash < out[j].Hash
		})
		return out, nil
	}
	entries, err := os.ReadDir(layer2DecisionsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []layer2Decision
	for _, e := range entries {
		hash, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || !layer2HashRE.MatchString(hash) {
			continue
		}
		if d, err := loadLayer2Decision(hash); err == nil && d.Hash == hash {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].RaisedAt.Equal(out[j].RaisedAt) {
			return out[i].RaisedAt.Before(out[j].RaisedAt)
		}
		return out[i].Hash < out[j].Hash
	})
	return out, nil
}

// pendingLayer2Decisions are the decisions still waiting on the operator,
// each marked Orphaned when no running Layer 2 session raised it.
func pendingLayer2Decisions() ([]layer2Decision, error) {
	all, err := listLayer2Decisions()
	var out []layer2Decision
	for _, d := range all {
		if d.Answer == nil {
			out = append(out, d)
		}
	}
	if len(out) > 0 {
		live := readLayer2Liveness()
		for i := range out {
			out[i].Orphaned = live.orphaned(out[i])
		}
	}
	return out, err
}

// layer2Agent stands for Layer 2 where a worker's agent would: blocked while
// a decision waits.
func layer2Agent() *Agent {
	return &Agent{Name: layer2Target, Status: "blocked", Session: AgentSession{Agent: "pi"}}
}

// layer2Prompt is the pending decision with hash, or with no hash the
// oldest one not orphaned: what `quartermaster prompt quartermaster-exec`
// and the board show and a tap re-reads.
func layer2Prompt(hash string) (ApprovalPrompt, *Agent, error) {
	pending, err := pendingLayer2Decisions()
	if err != nil {
		return ApprovalPrompt{}, nil, err
	}
	orphaned := 0
	for _, d := range pending {
		if hash == "" && d.Orphaned {
			orphaned++
			continue
		}
		if hash == "" || d.Hash == hash {
			return d.prompt(), layer2Agent(), nil
		}
	}
	if hash != "" {
		return ApprovalPrompt{}, nil, fmt.Errorf("%s has no question [%s] waiting: it was answered, or never raised", layer2Target, hash)
	}
	if orphaned > 0 {
		return ApprovalPrompt{}, nil, fmt.Errorf("%s: %w: the %d %s it has waiting %s orphaned (%s, %s); retire with `%s`",
			layer2Target, errNoPrompt, orphaned, plural(orphaned, "question"), pluralVerb(orphaned), layer2OrphanReason, layer2OrphanMeans, layer2RetireOrphanedHint)
	}
	return ApprovalPrompt{}, nil, fmt.Errorf("%s: %w", layer2Target, errNoPrompt)
}

// showLayer2Prompts is `quartermaster prompt quartermaster-exec`: every
// question waiting, each with how to answer it.
func showLayer2Prompts(cfg Config) (string, error) {
	pending, err := pendingLayer2Decisions()
	if err != nil {
		return "", err
	}
	if len(pending) == 0 {
		return "", fmt.Errorf("%s: %w", layer2Target, errNoPrompt)
	}
	var b strings.Builder
	for _, d := range pending {
		p := d.prompt()
		if d.Orphaned {
			fmt.Fprintf(&b, "%s asked [%s] (raised %d×, first %s), orphaned: %s, %s\n%sretire: %s\n\n",
				layer2Target, p.Hash, d.Raised, d.RaisedAt.Local().Format("Jan 2 15:04"), layer2OrphanReason, layer2OrphanMeans, p.String(), layer2RetireHint(p.Hash))
			continue
		}
		choice := "<choice>"
		if len(p.Options) == 0 {
			choice = `"<text>"`
		}
		fmt.Fprintf(&b, "%s asks [%s] (raised %d×, first %s)\n%sanswer: quartermaster answer %s %s --expect %s --by %s\n\n",
			layer2Target, p.Hash, d.Raised, d.RaisedAt.Local().Format("Jan 2 15:04"), p.String(), layer2Target, choice, p.Hash, cfg.operatorName())
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// answerLayer2 records the operator's answer to Layer 2's decision expect:
// choice is an option (number, label or unique prefix), or the text for an
// input or editor. It retires the decision's desk event, journals the
// answer and wakes the supervisor to tell Layer 2.
func answerLayer2(env promptEnv, choice, expect, by, via string) (string, error) {
	op := env.cfg.operatorName()
	if !env.cfg.isOperator(by) {
		return "", fmt.Errorf("only %s answers what %s asks: it is Layer 2's own question, which no coordinator answers; pass --by %s", op, layer2Target, op)
	}
	now := time.Now()
	var d layer2Decision
	err := withLayer2Decisions(func() error {
		var err error
		d, err = loadLayer2Decision(expect)
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s has no question [%s]; list them with `quartermaster prompt %s`", layer2Target, expect, layer2Target)
		}
		if err != nil {
			return err
		}
		if d.Answer != nil && d.Answer.Retired != "" {
			return fmt.Errorf("%s's question [%s] was retired without an answer by %s: %s", layer2Target, expect, d.Answer.By, d.Answer.Retired)
		}
		if d.Answer != nil {
			return fmt.Errorf("%s's question [%s] was already answered %s by %s", layer2Target, expect, d.Answer.String(), d.Answer.By)
		}
		if readLayer2Liveness().orphaned(d) {
			return fmt.Errorf("%s's question [%s] is orphaned: %s, %s; retire it with `%s`", layer2Target, expect, layer2OrphanReason, layer2OrphanMeans, layer2RetireHint(expect))
		}
		a := layer2Answer{By: by, Via: via, At: now, Expires: now.Add(layer2AnswerTTL)}
		p := d.prompt()
		if len(p.Options) > 0 {
			o, err := p.choose(choice)
			if err != nil {
				return err
			}
			a.Choice, a.Label = o.Number, o.Label
		} else {
			a.Text = strings.TrimSpace(choice)
			if a.Text == "" {
				return fmt.Errorf("%s's question [%s] takes text: pass it as the choice", layer2Target, expect)
			}
			if len(a.Text) > layer2AnswerTextMax {
				return fmt.Errorf("the answer is %d bytes, over the %d-byte limit", len(a.Text), layer2AnswerTextMax)
			}
		}
		d.Answer = &a
		return saveLayer2Decision(d)
	})
	if err != nil {
		return "", err
	}
	summary := d.prompt().Summary()
	note := fmt.Sprintf("LAYER2 ANSWERED: %s to %s [%s] by %s", d.Answer.String(), summary, d.Hash, by)
	if via != "" {
		note += " via " + via
	}
	msg := fmt.Sprintf("answered %s: %s to %s; Layer 2 is told, and the same question is answered so once until %s", layer2Target, d.Answer.String(), summary, d.Answer.Expires.Local().Format("15:04"))
	var errs []error
	if _, err := retireLayer2DeskDecision(d.Hash); err != nil {
		errs = append(errs, fmt.Errorf("retiring its desk event: %w", err))
	}
	if err := appendJournal(journalRecord{At: now, Kind: journalPrompt, Task: layer2Target, Class: -1, Text: note}); err != nil {
		errs = append(errs, fmt.Errorf("journaling it: %w", err))
	}
	// Best effort: a supervisor that is down tells Layer 2 when it starts.
	_, _ = coordinatorExecCall(coordinatorExecRequest{Op: "answers"})
	if err := errors.Join(errs...); err != nil {
		return msg, fmt.Errorf("answered, but %w", err)
	}
	return msg, nil
}

// layer2DeskKey is the desk key of Layer 2's decision hash.
func layer2DeskKey(hash string) string {
	return deskDecisionKey(layer2DecisionKind, layer2Target, hash)
}

// raiseLayer2Decision puts a pending decision to the operator as a
// decision_needed desk event, once: a pending event for it already stands.
// tap mints its answer links, when taps are on.
func raiseLayer2Decision(d layer2Decision, tap func(ApprovalPrompt) []DeskTapLink, now time.Time) (string, error) {
	key := layer2DeskKey(d.Hash)
	open, err := openDeskDecisions()
	if err != nil {
		return "", err
	}
	if file, ok := open[key]; ok {
		return file, nil
	}
	p := d.prompt()
	e := DeskEvent{
		Kind:       DeskDecisionNeeded,
		Target:     layer2Target,
		Key:        key,
		Reason:     d.reason(),
		Question:   strings.Join(p.Lines, "\n"),
		Options:    questionOptions(p.Options),
		ExpectHash: d.Hash,
		Summary:    "Layer 2 asks: " + p.Summary(),
		At:         now,
	}
	if tap != nil && len(p.Options) > 0 {
		e.TapLinks = tap(p)
	}
	return writeDeskEvent(e)
}

// retireLayer2DeskDecision archives the pending desk events for Layer 2's
// decision hash.
func retireLayer2DeskDecision(hash string) (int, error) {
	items, err := readDeskEvents()
	if err != nil {
		return 0, err
	}
	key := layer2DeskKey(hash)
	var files []string
	for _, it := range items {
		if it.Kind == DeskDecisionNeeded && it.Key == key {
			files = append(files, it.File)
		}
	}
	return deskEventsDoneFiles(files)
}

// layer2TapLinks mints answer links for a Layer 2 decision when [tap] is on:
// one per option, bound to the decision's hash like a worker's prompt.
func layer2TapLinks(cfg Config, p ApprovalPrompt, now time.Time, logf func(string, ...any)) []DeskTapLink {
	if !cfg.Tap.Enabled || len(p.Options) == 0 {
		return nil
	}
	secret, err := tapSecret()
	if err != nil {
		logf("layer 2 tap: %v", err)
		return nil
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		logf("layer 2 tap: %v", err)
		return nil
	}
	links, err := mintTapLinks(secret, base, layer2Target, p, now)
	if err != nil {
		logf("layer 2 tap: %v", err)
		return nil
	}
	out := make([]DeskTapLink, 0, len(links))
	for _, l := range links {
		out = append(out, DeskTapLink{Option: l.Option.Number, Label: l.Option.Label, URL: l.URL, Expires: l.Exp})
	}
	return out
}

// layer2TapLinksText is `quartermaster tap links quartermaster-exec`: fresh
// links for every question Layer 2's pi raised that still waits, each bound
// to its hash. One that takes text has none: it is answered with
// `quartermaster answer`.
func layer2TapLinksText(cfg Config, now time.Time) (string, error) {
	pending, err := pendingLayer2Decisions()
	if err != nil {
		return "", err
	}
	if len(pending) == 0 {
		return "", fmt.Errorf("%s: %w", layer2Target, errNoPrompt)
	}
	secret, err := tapSecret()
	if err != nil {
		return "", err
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		return "", err
	}
	var s strings.Builder
	for i, d := range pending {
		if i > 0 {
			s.WriteString("\n")
		}
		p := d.prompt()
		if d.Orphaned {
			fmt.Fprintf(&s, "%s asked [%s], orphaned: %s, %s\n%sretire: %s\n", layer2Target, p.Hash, layer2OrphanReason, layer2OrphanMeans, p.String(), layer2RetireHint(p.Hash))
			continue
		}
		fmt.Fprintf(&s, "%s asks [%s]\n%s", layer2Target, p.Hash, p.String())
		if len(p.Options) == 0 {
			fmt.Fprintf(&s, "takes text: quartermaster answer %s \"<text>\" --expect %s --by %s\n", layer2Target, p.Hash, cfg.operatorName())
			continue
		}
		links, err := mintTapLinks(secret, base, layer2Target, p, now)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&s, "tap to answer as %s (one use each, expires %s):\n", cfg.operatorName(), links[0].Exp.Format("15:04"))
		for _, l := range links {
			fmt.Fprintf(&s, "%d %s — %s\n", l.Option.Number, l.Option.Label, l.URL)
		}
	}
	return s.String(), nil
}

// staleLayer2DeskFiles are the pending desk events for Layer 2 decisions
// that no longer wait on the operator: answered, or gone from the record.
// A decision that can't be read is kept: unavailable truth archives nothing.
func staleLayer2DeskFiles(items []DeskEventItem) []string {
	var files []string
	for _, it := range items {
		if it.Kind != DeskDecisionNeeded || it.Target != layer2Target || it.Key != layer2DeskKey(it.ExpectHash) {
			continue
		}
		d, err := loadLayer2Decision(it.ExpectHash)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && d.Answer != nil) {
			files = append(files, it.File)
		}
	}
	return files
}

// unannouncedLayer2Answers are answers Layer 2 has not been told of, and
// that can still matter: not yet spent, not run out.
func unannouncedLayer2Answers(now time.Time) ([]layer2Decision, error) {
	all, err := listLayer2Decisions()
	var out []layer2Decision
	for _, d := range all {
		if d.Answer != nil && d.Answer.Announced.IsZero() && d.replayable(now) {
			out = append(out, d)
		}
	}
	return out, err
}

// markLayer2Announced records that pi accepted the notice naming hashes.
func markLayer2Announced(hashes []string, now time.Time) error {
	return withLayer2Decisions(func() error {
		var errs []error
		for _, h := range hashes {
			d, err := loadLayer2Decision(h)
			if err != nil || d.Answer == nil || !d.Answer.Announced.IsZero() {
				continue
			}
			d.Answer.Announced = now
			errs = append(errs, saveLayer2Decision(d))
		}
		return errors.Join(errs...)
	})
}

// coordinatorExecAnswerPrompt tells Layer 2 how the operator answered
// questions its pi raised.
func coordinatorExecAnswerPrompt(ds []layer2Decision) string {
	hashes := make([]string, len(ds))
	for i, d := range ds {
		hashes[i] = d.Hash
	}
	head, _ := json.Marshal(struct {
		Hashes []string `json:"hashes"`
	}{hashes})
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", coordinatorExecAnswerTag, head)
	b.WriteString("[quartermaster: automated, not the user, approves nothing] The operator answered questions your pi raised, which quartermaster declined and put to them:\n")
	for _, d := range ds {
		fmt.Fprintf(&b, "- [%s] %s → %s (until %s)\n", d.Hash, d.prompt().Summary(), d.Answer.String(), d.Answer.Expires.Local().Format("15:04"))
	}
	b.WriteString("To act on an answer, retry exactly the same step before then: the same question is answered that way, once. A decline stands: don't do it another way.\n")
	return b.String()
}
