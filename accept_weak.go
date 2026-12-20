package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Weak criteria (docs/design/verification.md, slice 2).
//
// A pass is only as good as the criteria it checked. Besides checking each
// criterion, the verifier judges the supplied set: would passing all of them
// show the task's goal is met? When it would not, the verdict carries
// criteria_weak, and the run ends weak: nothing closes and no round is spent,
// because the work isn't what's wrong. The task goes back to whoever owns its
// text. Its worker may add criteria; it never removes or rewords one (see
// acceptanceEditAllowed). A repeated close with the title, description and
// criteria unchanged is refused without running.

// errVerifyWeak is a close the verifier sent back because the acceptance
// criteria were too weak to show the task's goal is met.
var errVerifyWeak = errors.New("verifier found the acceptance criteria too weak")

// criteriaWeakness is the verdict's "criteria_weak": why the supplied set
// could all pass without the task's goal being met, and criteria that would
// show it.
type criteriaWeakness struct {
	Why     string   `json:"why"`
	Suggest []string `json:"suggest,omitempty"`
}

const (
	// weakWhyLimit bounds a why, the set's or a criterion's.
	weakWhyLimit = 600
	// weakSuggestionLimit bounds one suggested criterion.
	weakSuggestionLimit = 400
	// weakSuggestMax is how many suggested criteria are kept.
	weakSuggestMax = 8
)

// verifierWeakRules is the part of the prompt that asks the verifier to judge
// the supplied criteria as a set. It goes in only when criteria are supplied:
// derived criteria are the verifier's own.
const verifierWeakRules = `Weak criteria. Also judge the supplied criteria as a set: would passing every one of them show that the task's goal, as the description states it, is met? They are weak when they would not. The common shapes:
- self-attesting: only the worker's own account could prove it ("verified manually", "worker confirmed", "evidence noted", "exact commit inspected");
- vacuous: it holds whether or not the work happened ("no regressions", "tests pass" without naming a test of the change, "code compiles" on a docs task);
- unbounded: there is no observable threshold ("works well", "is faster", "handles edge cases");
- short of the outcome: it names an intermediate step where the task asks for the result ("PR opened" when the task says ship it, "plan reviewed" when it says apply);
- off-target: every criterion could pass while the goal in the description is unmet.
Hard to check is not weak (report that as policy_blocked), and narrow is not weak when the narrow thing is the goal. Set "weak" on a criterion to say why that criterion is weak. Only when the set is weak, add "criteria_weak":{"why":"...","suggest":["...","..."]} to the verdict: why passing them all would not show the goal is met, and criteria that would, each one a verifier could check from observed evidence. One weak criterion beside others that cover the goal does not make the set weak: mark the criterion and leave criteria_weak out. Either way, still check and report every criterion as written; "verdict" is about the criteria as checked, and criteria_weak is separate.

`

// normalizeWeakness tidies what the verifier said about weak criteria: whys
// and suggestions on one sanitized, bounded line each, empty and repeated
// suggestions dropped, and no set-level weakness without a why or on derived
// criteria (they are the verifier's own, so it derives better ones instead).
func (r verifierResult) normalizeWeakness() verifierResult {
	for i := range r.Criteria {
		r.Criteria[i].Weak = verifierHeadExcerpt(r.Criteria[i].Weak, weakWhyLimit)
	}
	if r.CriteriaWeak == nil {
		return r
	}
	why := verifierHeadExcerpt(r.CriteriaWeak.Why, weakWhyLimit)
	if why == "" || r.Derived {
		r.CriteriaWeak = nil
		return r
	}
	var suggest []string
	for _, s := range r.CriteriaWeak.Suggest {
		s = strings.TrimSpace(strings.TrimLeft(verifierHeadExcerpt(s, weakSuggestionLimit), "-*•"))
		if s == "" || slices.Contains(suggest, s) {
			continue
		}
		suggest = append(suggest, s)
		if len(suggest) == weakSuggestMax {
			break
		}
	}
	r.CriteriaWeak = &criteriaWeakness{Why: why, Suggest: suggest}
	return r
}

// weakSet reports whether the verifier found the supplied criteria, as a set,
// too weak to show the task's goal is met.
func (r verifierResult) weakSet() bool {
	return !r.Derived && r.CriteriaWeak != nil && r.CriteriaWeak.Why != ""
}

// weakTag is how a criterion line says the verifier found it weak.
func (c criterionResult) weakTag() string {
	if w := strings.TrimSpace(c.Weak); w != "" {
		return " [weak: " + w + "]"
	}
	return ""
}

// weaknessSummary is the set's weakness on one line, for the journal and
// VERIFY: notes; "" when the set is not weak.
func (r verifierResult) weaknessSummary() string {
	if !r.weakSet() {
		return ""
	}
	s := "criteria weak: " + r.CriteriaWeak.Why
	if len(r.CriteriaWeak.Suggest) > 0 {
		parts := make([]string, len(r.CriteriaWeak.Suggest))
		for i, x := range r.CriteriaWeak.Suggest {
			parts[i] = fmt.Sprintf("(%d) %s", i+1, x)
		}
		s += " (suggested: " + strings.Join(parts, " ") + ")"
	}
	return s
}

// suggestionLines is the suggested criteria one bullet per line, indented by
// indent; a line of its own says when there are none.
func (w *criteriaWeakness) suggestionLines(indent string) string {
	if w == nil || len(w.Suggest) == 0 {
		return indent + "(the verifier suggested none)"
	}
	lines := make([]string, len(w.Suggest))
	for i, s := range w.Suggest {
		lines[i] = indent + "- " + s
	}
	return strings.Join(lines, "\n")
}

// weakGuardContext binds a weak verdict to the text it judged: the title and
// the description, which holds the goal and the criteria. A close of the same
// text is refused without running; any edit, such as a worker adding a
// criterion or the operator clarifying the goal, runs the verifier again.
func weakGuardContext(b Task) string {
	h := sha256.New()
	_, _ = h.Write([]byte("verifier-weak-v1\x00" + strings.TrimSpace(b.Title) + "\x00" + strings.TrimSpace(b.Description)))
	return hex.EncodeToString(h.Sum(nil))
}

// weakRefused reports whether task b's latest verdict found its criteria weak
// and its text has not changed since.
func weakRefused(recs []journalRecord, b Task) bool {
	r, ok := latestVerifierRecord(recs, b.ID)
	return ok && r.Kind == journalVerifyWeak && r.VerifierContext == weakGuardContext(b)
}

// weakNextSteps is what whoever closes a task does after a weak verdict.
func weakNextSteps(id, op string) string {
	return fmt.Sprintf("Add criteria under %s that close the gap, keeping every criterion already there word for word (`quartermaster task update %s --description ...`), then close again; adding can only raise the bar, and the verifier judges the new set. Never remove or reword a criterion already there: if the fix needs that, or the goal itself is unclear, set %s to needs_me with the suggested criteria as options for %s. A close with the title, description and criteria unchanged is refused without running; %s can still close it with `quartermaster close %s --by %s --reason \"...\"`.",
		acceptHeading, id, id, op, op, id, op)
}

// recordWeak is verify's weak outcome: a note, then a journal record bound to
// the text that was judged. It spends no round, closes nothing and leaves the
// task's status as it is. The record is written after the note, so a close is
// never refused as a repeat of a weak verdict nobody was told about.
func recordWeak(cfg Config, env closeEnv, b Task, res verifierResult, summary string, note func(string), now time.Time, w io.Writer) error {
	op := cfg.operatorName()
	note(weakNote(b.ID, op, res.CriteriaWeak, summary))
	if err := env.record(journalRecord{At: now, Kind: journalVerifyWeak, Task: b.ID, Class: -1, Action: "close", Text: summary, VerifierContext: weakGuardContext(b)}); err != nil {
		return err
	}
	writeWeakness(w, b.ID, res.CriteriaWeak)
	for _, l := range res.displayLines() {
		fmt.Fprintf(w, "  %s\n", l)
	}
	fmt.Fprintf(w, "%s: nothing was closed and no round was spent; the work is not what failed. %s\n", b.ID, weakNextSteps(b.ID, op))
	return errVerifyWeak
}

// writeWeakness prints the set's weakness for a person: why, then the
// suggested criteria.
func writeWeakness(w io.Writer, id string, cw *criteriaWeakness) {
	if cw == nil {
		return
	}
	fmt.Fprintf(w, "%s: the verifier found the acceptance criteria too weak to show the task's goal is met: %s\nSuggested criteria:\n%s\n", id, cw.Why, cw.suggestionLines("  "))
}

// weakNote is the VERIFY: note a weak verdict leaves. Every line the verifier
// wrote is collapsed onto one line and starts with "- " or a label, so none
// of it can start a note line of its own (a RAN: result, a marker).
func weakNote(id, op string, cw *criteriaWeakness, summary string) string {
	return fmt.Sprintf("VERIFY: weak criteria [verifier] %s\nSuggested criteria:\n%s\nVerifier: %s\nNothing was closed and no round was spent: the work is not what failed. %s",
		cw.Why, cw.suggestionLines(""), summary, weakNextSteps(id, op))
}

// acceptanceEditAllowed holds a worker's edit of its own task's description
// to the rule that it may add acceptance criteria but never remove or reword
// one: every criterion of before must still be in after, word for word, as
// often as it was. Order and anything outside the criteria may change.
func acceptanceEditAllowed(before, after string) error {
	left := acceptanceCriteria(after)
	var missing []string
	for _, c := range acceptanceCriteria(before) {
		if i := slices.Index(left, c); i >= 0 {
			left = slices.Delete(left, i, i+1)
			continue
		}
		missing = append(missing, c)
	}
	if len(missing) == 0 {
		return nil
	}
	lines := make([]string, len(missing))
	for i, c := range missing {
		lines[i] = "  - " + c
	}
	return fmt.Errorf("%w: a worker may add criteria under %s of its own task but never remove or reword one, and this edit drops or rewords:\n%s\nKeep each word for word and add yours beside them. If the task needs one changed or removed, set it to needs_me with the proposed criteria as options",
		errAcceptanceEdit, acceptHeading, strings.Join(lines, "\n"))
}

// errAcceptanceEdit is a worker's description edit that removes or rewords
// one of its own task's acceptance criteria.
var errAcceptanceEdit = errors.New("acceptance criteria edit refused")
