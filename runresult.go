package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Typed delegation results: what a finished goal run reports, beside the
// prose summary every existing reader shows.
//
// A terminal reply may carry a RunResult (coordinator reply --result -). It
// is stored on the terminal DelegationEvent, and that event's summary, tasks
// and error are written from it, so the desk inbox, the desk view and older
// binaries see the same prose they always did. A reply in today's form
// (--summary) stores no result and writes the same events.jsonl line as
// before.
//
// The floors below are checked where an agent replies, by the coordinator
// reply command, and nowhere in the delegation store: the supervisor's own
// endings and the store's other callers record through ReplyDelegation
// unchecked. A reply that fails a floor is refused with invalid_result
// naming the floor, records nothing, and leaves the delegation open; the
// refusal is journaled.
//
// What passes the floors is a claim, not a fact: a replier's changes are
// "source": "asserted", and verified is written only by the ticker or the
// verifier, never by the replier.

const (
	runResultMinSummaryRunes = 20
	runResultMinSummaryWords = 3
	// runResultMaxItems caps each list in a result.
	runResultMaxItems = 100
	// runResultMaxBytes caps a normalized result's JSON, so an events.jsonl
	// line stays far below the reader's 1 MiB line limit.
	runResultMaxBytes = 64 << 10
	// runResultMaxInputBytes caps what --result reads.
	runResultMaxInputBytes = 256 << 10

	runResultSourceAsserted = "asserted"
)

// Floors a result must clear at the reply command. invalid_result names the
// first that failed as "floor" and all of them as "floors".
const (
	runFloorSummary         = "summary"
	runFloorDoneNamesWork   = "done_names_work"
	runFloorBlockedError    = "blocked_error"
	runFloorNeedsTJQuestion = "needs_tj_question"
	runFloorVerified        = "verified"
)

// runResultPlaceholders are summaries that say nothing, compared after
// trimming, case-insensitively.
var runResultPlaceholders = []string{"x", "ok", "done", "n/a", "tbd", "todo", "see task", "see notes", "-", "."}

var runResultSHA256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// RunResult is a finished delegation's typed result. English fields are
// stored verbatim and never matched by code.
type RunResult struct {
	// Outcome is the delegation's terminal state: done, blocked or needs_tj.
	Outcome string `json:"outcome"`
	// Summary is the prose every reader shows (en).
	Summary string `json:"summary"`
	// Tasks are the tasks the work touched.
	Tasks []string `json:"beads,omitempty"` // compat: phase B (#434)
	// Changes are what the work changed elsewhere (a pull request, a
	// deploy), as the replier asserts them.
	Changes []RunChange `json:"changes,omitempty"`
	// Artifacts are files the work produced.
	Artifacts []RunArtifact `json:"artifacts,omitempty"`
	// OpenDecisions name what waits on the operator: a decision id, or the
	// task whose question is open.
	OpenDecisions []string `json:"open_decisions,omitempty"`
	// NothingChanged says the work, by design, changed nothing.
	NothingChanged bool `json:"nothing_changed,omitempty"`
	// Next are the suggested next steps (en).
	Next []string `json:"next,omitempty"`
	// Error is what failed, for blocked (en).
	Error string `json:"error,omitempty"`
	// Verified records which fields a checker confirmed. Only the ticker or
	// the verifier writes it.
	Verified []RunVerification `json:"verified,omitempty"`
}

// RunChange is one change a run reports.
type RunChange struct {
	// Kind is what changed: pr, deploy, provision, task, ...
	Kind  string `json:"kind"`
	URL   string `json:"url,omitempty"`
	State string `json:"state,omitempty"`
	Head  string `json:"head,omitempty"`
	// Source is "asserted": the replier says so. A checker's confirmation
	// goes in the result's verified list instead.
	Source string `json:"source"`
}

// RunArtifact is one file a run produced.
type RunArtifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
}

// RunVerification is a checker's confirmation of one result field, named
// by its JSON path (changes[0].state).
type RunVerification struct {
	Field string    `json:"field"`
	By    string    `json:"by"`
	At    time.Time `json:"at"`
}

// runResultFields are RunResult's JSON field names: what an amend may
// replace. TestRunResultFieldsMatchJSONTags keeps the list in step.
var runResultFields = []string{"outcome", "summary", tasksKey, "changes", "artifacts", "open_decisions", "nothing_changed", "next", "error", "verified"}

// runResultRequest is the --result input: a result with the protocol's
// version.
type runResultRequest struct {
	V int `json:"v"`
	RunResult
}

// UnmarshalJSON reads v as well as the result: RunResult's own unmarshaler,
// promoted, would skip v.
func (r *runResultRequest) UnmarshalJSON(data []byte) error {
	var v struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	r.V = v.V
	return json.Unmarshal(data, &r.RunResult)
}

func (r runResultRequest) MarshalJSON() ([]byte, error) {
	return compatjson.Merge(struct {
		V int `json:"v"`
	}{r.V}, r.RunResult)
}

func cloneRunResult(r *RunResult) *RunResult {
	if r == nil {
		return nil
	}
	c := *r
	c.Tasks = slices.Clone(r.Tasks)
	c.Changes = slices.Clone(r.Changes)
	c.Artifacts = slices.Clone(r.Artifacts)
	c.OpenDecisions = slices.Clone(r.OpenDecisions)
	c.Next = slices.Clone(r.Next)
	c.Verified = slices.Clone(r.Verified)
	return &c
}

// delegationResult is a finished delegation's result: the stored one, or,
// for a reply in today's prose form, the one its summary, tasks and error
// make.
func delegationResult(d Delegation) RunResult {
	if d.Result != nil {
		return *cloneRunResult(d.Result)
	}
	return RunResult{Outcome: d.State, Summary: d.Summary, Tasks: slices.Clone(d.Tasks), Error: d.Error}
}

// runQuote quotes a caller's value for an error message, cut to 64
// characters: refusals are journaled, and a value is never echoed whole.
func runQuote(s string) string {
	if r := []rune(s); len(r) > 64 {
		return strconv.Quote(string(r[:64])) + "..."
	}
	return strconv.Quote(s)
}

func runResultInvalid(field, format string, args ...any) error {
	return qmpErr(qmpInvalidRequest, map[string]any{"field": field}, format, args...)
}

// runResultLine checks one single-line field: trimmed, whitespace runs
// folded, at most maxRunes.
func runResultLine(field, s string, maxRunes int) (string, error) {
	if _, err := qmpText(field, s, 0); err != nil {
		return "", err
	}
	return qmpText(field, oneLine(s), maxRunes)
}

// normalizeRunResult checks a result's schema and puts it in its stored
// form: text trimmed, tasks deduplicated, a change's source "asserted". It
// applies no floor. Its errors are invalid_request naming the field.
func normalizeRunResult(r RunResult) (RunResult, error) {
	out := RunResult{NothingChanged: r.NothingChanged}
	out.Outcome = strings.ToLower(strings.TrimSpace(r.Outcome))
	if !delegationTerminal(out.Outcome) {
		return RunResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "outcome", "allowed": []string{DelegationDone, DelegationBlocked, DelegationNeedsTJ}},
			"outcome %s is not done, blocked or needs_tj (parked and canceled carry no result)", runQuote(r.Outcome))
	}
	var err error
	if out.Summary, err = qmpText("summary", strings.TrimSpace(r.Summary), delegationMaxTextRunes); err != nil {
		return RunResult{}, err
	}
	if out.Error, err = qmpText("error", strings.TrimSpace(r.Error), delegationMaxTextRunes); err != nil {
		return RunResult{}, err
	}
	for _, list := range []struct {
		field string
		n     int
	}{{tasksKey, len(r.Tasks)}, {"changes", len(r.Changes)}, {"artifacts", len(r.Artifacts)}, {"open_decisions", len(r.OpenDecisions)}, {"next", len(r.Next)}, {"verified", len(r.Verified)}} {
		if list.n > runResultMaxItems {
			return RunResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": list.field, "max": runResultMaxItems},
				"%s lists %d items; the maximum is %d", list.field, list.n, runResultMaxItems)
		}
	}
	for _, b := range r.Tasks {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if !taskName.MatchString(b) {
			return RunResult{}, runResultInvalid(tasksKey, "invalid task id %s", runQuote(b))
		}
		if !slices.Contains(out.Tasks, b) {
			out.Tasks = append(out.Tasks, b)
		}
	}
	for i, c := range r.Changes {
		at := func(f string) string { return fmt.Sprintf("changes[%d].%s", i, f) }
		var n RunChange
		if n.Kind, err = runResultLine(at("kind"), c.Kind, 64); err != nil {
			return RunResult{}, err
		}
		if n.Kind == "" {
			return RunResult{}, runResultInvalid(at("kind"), "%s is required (pr, deploy, provision, ...)", at("kind"))
		}
		if n.URL, err = runResultLine(at("url"), c.URL, 2048); err != nil {
			return RunResult{}, err
		}
		if n.State, err = runResultLine(at("state"), c.State, 64); err != nil {
			return RunResult{}, err
		}
		if n.Head, err = runResultLine(at("head"), c.Head, 128); err != nil {
			return RunResult{}, err
		}
		switch src := strings.ToLower(strings.TrimSpace(c.Source)); src {
		case "", runResultSourceAsserted:
			n.Source = runResultSourceAsserted
		default:
			return RunResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": at("source"), "allowed": []string{runResultSourceAsserted}},
				`%s is %s: a replier only asserts ("source": "asserted"); what a checker confirms goes in verified, which only the ticker and the verifier write`, at("source"), runQuote(c.Source))
		}
		out.Changes = append(out.Changes, n)
	}
	for i, a := range r.Artifacts {
		at := func(f string) string { return fmt.Sprintf("artifacts[%d].%s", i, f) }
		var n RunArtifact
		if n.Path, err = runResultLine(at("path"), a.Path, 1024); err != nil {
			return RunResult{}, err
		}
		if n.Path == "" {
			return RunResult{}, runResultInvalid(at("path"), "%s is required", at("path"))
		}
		n.SHA256 = strings.ToLower(strings.TrimSpace(a.SHA256))
		if n.SHA256 != "" && !runResultSHA256RE.MatchString(n.SHA256) {
			return RunResult{}, runResultInvalid(at("sha256"), "%s is not 64 hex characters", at("sha256"))
		}
		out.Artifacts = append(out.Artifacts, n)
	}
	for i, s := range r.OpenDecisions {
		field := fmt.Sprintf("open_decisions[%d]", i)
		if s, err = runResultLine(field, s, 200); err != nil {
			return RunResult{}, err
		}
		if s != "" && !slices.Contains(out.OpenDecisions, s) {
			out.OpenDecisions = append(out.OpenDecisions, s)
		}
	}
	for i, s := range r.Next {
		if s, err = qmpText(fmt.Sprintf("next[%d]", i), strings.TrimSpace(s), 1000); err != nil {
			return RunResult{}, err
		}
		if s != "" {
			out.Next = append(out.Next, s)
		}
	}
	for i, v := range r.Verified {
		field := fmt.Sprintf("verified[%d]", i)
		var n RunVerification
		if n.Field, err = runResultLine(field+".field", v.Field, 200); err != nil {
			return RunResult{}, err
		}
		if n.By, err = runResultLine(field+".by", v.By, 64); err != nil {
			return RunResult{}, err
		}
		if n.Field == "" || n.By == "" || v.At.IsZero() {
			return RunResult{}, runResultInvalid(field, "%s needs field, by and at", field)
		}
		n.At = v.At.UTC()
		out.Verified = append(out.Verified, n)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return RunResult{}, err
	}
	if len(b) > runResultMaxBytes {
		return RunResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "result", "max_bytes": runResultMaxBytes},
			"the result is %d bytes of JSON; the maximum is %d", len(b), runResultMaxBytes)
	}
	return out, nil
}

// runFloorFailure is one floor a result failed.
type runFloorFailure struct {
	Floor   string
	Field   string
	Message string
}

// runSummaryFloor reports why summary fails the summary floor, "" when it
// passes: at least 20 characters and 3 words after trimming, and not a
// placeholder.
func runSummaryFloor(summary string) string {
	s := strings.TrimSpace(summary)
	const want = "say what happened, in at least 20 characters and 3 words"
	if slices.Contains(runResultPlaceholders, strings.ToLower(s)) {
		return fmt.Sprintf("the summary %q is a placeholder: %s", s, want)
	}
	runes, words := utf8.RuneCountInString(s), len(strings.Fields(s))
	if runes < runResultMinSummaryRunes || words < runResultMinSummaryWords {
		return fmt.Sprintf("the summary is %d characters and %d words: %s", runes, words, want)
	}
	return ""
}

// runResultFloors lists the floors a normalized result fails, in order.
//
// needs_tj's floor (open_decisions, or the one question stated in the
// summary) is held by the summary floor when no decision is listed: English
// is never parsed, so code cannot tell a question from a statement, and a
// needs_tj summary such as "RUN: <command>" is the question.
func runResultFloors(r RunResult) []runFloorFailure {
	var out []runFloorFailure
	summary := runSummaryFloor(r.Summary)
	if summary != "" {
		out = append(out, runFloorFailure{runFloorSummary, "summary", summary})
	}
	switch r.Outcome {
	case DelegationDone:
		if len(r.Tasks) == 0 && len(r.Changes) == 0 && len(r.Artifacts) == 0 && !r.NothingChanged {
			out = append(out, runFloorFailure{runFloorDoneNamesWork, tasksKey,
				`a done result names what it touched: its tasks (--tasks, or "tasks"), "changes" or "artifacts", or says "nothing_changed": true`})
		}
	case DelegationBlocked:
		if strings.TrimSpace(r.Error) == "" {
			out = append(out, runFloorFailure{runFloorBlockedError, "error",
				`a blocked result says what failed: --error "...", or "error" in --result`})
		}
	case DelegationNeedsTJ:
		if len(r.OpenDecisions) == 0 && summary != "" {
			out = append(out, runFloorFailure{runFloorNeedsTJQuestion, "summary",
				`a needs_tj result lists its "open_decisions" or states the one question for the operator in its summary`})
		}
	}
	if len(r.Verified) > 0 {
		out = append(out, runFloorFailure{runFloorVerified, "verified",
			`verified is written only by the ticker and the verifier, never by the replier: leave it out`})
	}
	return out
}

// checkRunResultFloors is runResultFloors as an error: invalid_result
// naming the first floor failed (floor), every one (floors) and the field
// to fix, with a message that says how to fix each.
func checkRunResultFloors(r RunResult) error {
	fails := runResultFloors(r)
	if len(fails) == 0 {
		return nil
	}
	floors := make([]string, len(fails))
	msgs := make([]string, len(fails))
	for i, f := range fails {
		floors[i], msgs[i] = f.Floor, f.Message
	}
	return qmpErr(qmpInvalidResult, map[string]any{"floor": fails[0].Floor, "floors": floors, "field": fails[0].Field},
		"%s", strings.Join(msgs, "; "))
}

// parseRunResult decodes a --result body: a JSON object with "v" and the
// result's fields, unknown fields ignored. It neither normalizes nor
// applies floors.
func parseRunResult(raw []byte) (RunResult, error) {
	var req runResultRequest
	if err := qmpDecode(raw, &req); err != nil {
		return RunResult{}, err
	}
	return req.RunResult, nil
}

// parseRunResultPatch decodes an amend body: a JSON object with "v" whose
// other top-level fields replace the result's.
func parseRunResultPatch(raw []byte) (map[string]json.RawMessage, error) {
	var patch map[string]json.RawMessage
	if err := qmpDecode(raw, &patch); err != nil {
		return nil, err
	}
	delete(patch, "v")
	return patch, nil
}

// readRunResultInput reads --result's argument: "-" for stdin, else a
// file. Inline JSON is refused: a result is never assembled from shell
// arguments.
func readRunResultInput(arg string, stdin io.Reader) ([]byte, error) {
	arg = strings.TrimSpace(arg)
	var r io.Reader
	switch {
	case arg == "":
		return nil, runResultInvalid("result", "--result needs - (stdin) or a file")
	case strings.HasPrefix(arg, "{"):
		return nil, runResultInvalid("result", "--result takes - (the JSON on stdin) or a file holding it, not inline JSON: a result is never assembled from shell arguments")
	case arg == "-":
		if stdin == nil {
			stdin = os.Stdin
		}
		r = stdin
	default:
		f, err := os.Open(arg)
		if err != nil {
			return nil, runResultInvalid("result", "can't read the result file: %v", err)
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, runResultMaxInputBytes+1))
	if err != nil {
		return nil, runResultInvalid("result", "can't read the result: %v", err)
	}
	if len(b) > runResultMaxInputBytes {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "result", "max_bytes": runResultMaxInputBytes},
			"the result is over %d bytes", runResultMaxInputBytes)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, runResultInvalid("result", "the result is empty: send a JSON object with \"v\": %d, \"outcome\" and \"summary\"", qmpVersion)
	}
	return b, nil
}

// amendRunResult applies patch to base: each top-level field it names
// replaces base's, null clears one, and fields a result does not have are
// ignored. It returns the normalized result and the fields whose value
// changed. A checker's confirmation of a changed field no longer holds, so
// it is dropped from verified; a patch naming verified is refused, since
// only checkers write it.
func amendRunResult(base RunResult, patch map[string]json.RawMessage) (RunResult, []string, error) {
	compatjson.ToNewInMap(patch, compatjson.PairsOf[RunResult]()...) // a patch may name either; the changed list names the new field
	if _, ok := patch["verified"]; ok {
		return RunResult{}, nil, qmpErr(qmpInvalidResult, map[string]any{"floor": runFloorVerified, "floors": []string{runFloorVerified}, "field": "verified"},
			"verified is written only by the ticker and the verifier, never by the replier: leave it out")
	}
	if nb, err := normalizeRunResult(base); err == nil {
		base = nb
	}
	before, err := runResultFieldMap(base)
	if err != nil {
		return RunResult{}, nil, err
	}
	m := map[string]json.RawMessage{}
	for k, v := range before {
		m[k] = v
	}
	for k, v := range patch {
		if !slices.Contains(runResultFields, k) {
			continue
		}
		if string(bytes.TrimSpace(v)) == "null" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	mb, err := json.Marshal(m)
	if err != nil {
		return RunResult{}, nil, err
	}
	var merged RunResult
	if err := json.Unmarshal(mb, &merged); err != nil {
		return RunResult{}, nil, qmpErr(qmpInvalidRequest, nil, "the amend does not match the result's schema: %v", err)
	}
	if merged, err = normalizeRunResult(merged); err != nil {
		return RunResult{}, nil, err
	}
	after, err := runResultFieldMap(merged)
	if err != nil {
		return RunResult{}, nil, err
	}
	var changed []string
	for _, f := range runResultFields {
		if !bytes.Equal(before[f], after[f]) {
			changed = append(changed, f)
		}
	}
	if n := len(merged.Verified); n > 0 && len(changed) > 0 {
		merged.Verified = slices.DeleteFunc(merged.Verified, func(v RunVerification) bool {
			top, _, _ := strings.Cut(v.Field, ".")
			top, _, _ = strings.Cut(top, "[")
			if n := compatjson.NewKey(top); n != "" {
				top = n // a confirmation stored before B2 names the old field
			}
			return slices.Contains(changed, top)
		})
		if len(merged.Verified) == 0 {
			merged.Verified = nil
		}
		if len(merged.Verified) != n {
			changed = append(changed, "verified")
		}
	}
	return merged, changed, nil
}

// runResultFieldMap is r's JSON by top-level field, each value canonical.
func runResultFieldMap(r RunResult) (map[string]json.RawMessage, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		var x any
		if err := json.Unmarshal(v, &x); err != nil {
			return nil, err
		}
		c, err := canonicalJSON(x)
		if err != nil {
			return nil, err
		}
		out[k] = c
	}
	return out, nil
}

// runResultEqual reports whether two results are the same, field by field.
func runResultEqual(a, b RunResult) bool {
	ma, err1 := runResultFieldMap(a)
	mb, err2 := runResultFieldMap(b)
	if err1 != nil || err2 != nil || len(ma) != len(mb) {
		return false
	}
	for k, v := range ma {
		if !bytes.Equal(v, mb[k]) {
			return false
		}
	}
	return true
}
