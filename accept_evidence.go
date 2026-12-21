package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// A pass needs observed evidence (docs/design/verification.md, slice 1).
//
// The verifier reports, for each criterion, what it is about (kind) and where
// its evidence came from (source). A criterion passes only on evidence the
// verifier observed itself: a passing criterion whose source is reported or
// inferred is counted as policy-blocked, so the existing fallback chain and
// attested close take it, rather than a worker's transcript or a capture
// standing in for the thing itself. A verdict without a source (a custom
// command, or a model that left it out) is judged as before.

const (
	// criterionKindLive is a criterion about the current state of something
	// running or held by another system.
	criterionKindLive = "live"
	// criterionKindFile is a criterion about the contents of readable files.
	criterionKindFile = "file"

	// evidenceObserved is the verifier seeing the thing itself, in its system
	// of record, during this run.
	evidenceObserved = "observed"
	// evidenceReported is someone's account of it: a transcript, capture,
	// report, note or description.
	evidenceReported = "reported"
	// evidenceInferred is running state reasoned from code or configuration
	// without observing the running thing.
	evidenceInferred = "inferred"
)

// verifierEvidenceRules is the part of the prompt that defines kind and
// source and states the rule. It is the same for every backend: what each
// backend can observe is described in its own tool section.
const verifierEvidenceRules = `Evidence. For every criterion, report two things:
- "kind": "live" when the criterion is about the current state of something running or held by another system: a process or service, an installed binary, a deployment, a cloud or cluster resource, an endpoint, a pull request, CI run or issue on the forge, a task or review record in quartermaster's store, an external tracker. "file" when it is about the contents of files you can read: code, tests, docs, configuration, a report at a named path.
- "source": "observed" when you saw the thing the criterion is about yourself, in its system of record, during this run: you read the file at its real path (including /proc/<pid>/... and an installed binary), ran a read-only command against the system, or fetched it. Reading code and reasoning about what it does is observing the code, and reading a record a criterion is about (a note, a comment, a verdict) in its own system is observing it. "reported" when what you saw is someone's account of it: a worker's transcript or events log (for example rpc/<task>/events.jsonl), a capture or report of command output, a note describing it, a pull request or commit description, a test log the worker produced. However detailed, a report is still a report. "inferred" when you reasoned about running state from code or configuration without observing the running thing.
A criterion passes only on observed evidence. If all you have for a criterion is reported or inferred, do not pass it: set "pass":false, "status":"policy_blocked" and "blocked_by" to the observation you would need (for example "kubectl get deploy api", "gh pr view 12", "/proc/<pid>/exe of the running ticker"). Quartermaster enforces this: a passing criterion whose source is not "observed" is counted as policy-blocked.

`

// notObservedBlock is the blocked_by of a passing criterion whose evidence
// was not observed.
func notObservedBlock(source string) string {
	switch source {
	case evidenceReported:
		return "not observed (reported evidence)"
	case evidenceInferred:
		return "not observed (inferred evidence)"
	}
	return fmt.Sprintf("not observed (source %q)", verifierHeadExcerpt(source, 32))
}

// normalizeEvidenceField is a kind or source as the verifier wrote it,
// trimmed and lower-cased so "Observed" and " live " read as meant.
func normalizeEvidenceField(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// requireObserved holds a verdict to the evidence rule: every passing
// criterion that names a source other than observed becomes policy-blocked,
// and a pass with one becomes a fail, so the run reads as unverifiable when
// nothing else failed. A criterion without a source is left as it was. It
// reports how many criteria it changed.
func requireObserved(r verifierResult) (verifierResult, int) {
	n := 0
	crit := make([]criterionResult, len(r.Criteria))
	for i, c := range r.Criteria {
		c.Kind = normalizeEvidenceField(c.Kind)
		c.Source = normalizeEvidenceField(c.Source)
		if c.Pass && c.Source != "" && c.Source != evidenceObserved {
			c.Pass = false
			c.Status = criterionStatusPolicyBlocked
			c.BlockedBy = notObservedBlock(c.Source)
			n++
		}
		crit[i] = c
	}
	r.Criteria = crit
	if n > 0 && r.Verdict == verifierPass {
		r.Verdict = verifierFail
	}
	return r, n
}

// kindTag is how a criterion line says what was checked: "[live] " for
// running state, "[file] " for file contents. A criterion the verifier did
// not classify has no tag, which is also how the journal shows how often
// the built-in backends fill the fields in (slice 4 of the design).
func (c criterionResult) kindTag() string {
	switch normalizeEvidenceField(c.Kind) {
	case criterionKindLive:
		return "[live] "
	case criterionKindFile:
		return "[file] "
	}
	return ""
}

// passEvidenceLimit bounds a passing criterion's evidence in close's human
// output. Failing evidence is printed whole: the worker needs it to fix the
// work. The journal, the VERIFY: note and --json keep every word.
const passEvidenceLimit = 240

// displayLines is a verdict for a person, one line per criterion, passing
// evidence shortened.
func (r verifierResult) displayLines() []string {
	var out []string
	if r.Derived {
		out = append(out, "(no "+acceptHeading+" section; criteria derived from the description)")
	}
	for _, c := range r.Criteria {
		if c.Pass {
			c.Evidence = verifierHeadExcerpt(c.Evidence, passEvidenceLimit)
		}
		out = append(out, c.formatLine())
	}
	return out
}

// writePassed is a pass for a person: the backend whose verdict counted, one
// line per criterion, and how the chain got there when a fallback answered.
func writePassed(w io.Writer, id, backend string, res verifierResult, audit string) {
	fmt.Fprintf(w, "%s: verifier passed (%s):\n", id, backend)
	for _, l := range res.displayLines() {
		fmt.Fprintf(w, "  %s\n", l)
	}
	if audit = strings.TrimSpace(audit); audit != "" {
		fmt.Fprintf(w, "  %s\n", audit)
	}
}

// writeNotObserved says, when there were any, how many passing criteria
// requireObserved counted as policy-blocked, so a person reading the lines
// below knows why a criterion with evidence did not pass.
func writeNotObserved(w io.Writer, id string, n int) {
	switch {
	case n == 1:
		fmt.Fprintf(w, "%s: 1 passing criterion rested on evidence the verifier did not observe itself (a report, capture or inference), so it counts as policy-blocked.\n", id)
	case n > 1:
		fmt.Fprintf(w, "%s: %d passing criteria rested on evidence the verifier did not observe itself (a report, capture or inference), so they count as policy-blocked.\n", id, n)
	}
}

// closeAttempt is one backend's run in a close's --json report.
type closeAttempt struct {
	Backend string `json:"backend"`
	Outcome string `json:"outcome"`
	// Reason is why the chain moved on from this backend; empty for the one
	// whose verdict was recorded.
	Reason string `json:"reason,omitempty"`
}

// closeVerification is what the verifier did on a close, for --json: the
// outcome, the verdict it rests on, and every backend tried.
type closeVerification struct {
	// Outcome is pass, fail, weak or unverifiable for a run — a verifier
	// that could not run is an attempt's outcome, never the chain's, and
	// attempts says which ones; reused
	// for a pass recorded within the hour; refused when an earlier
	// unverifiable or weak run still holds the task; rejected when a
	// candidate pass failed the coverage boundary; skipped when the operator
	// closed it.
	Outcome string `json:"outcome"`
	// Backend is the backend whose verdict was recorded.
	Backend string `json:"backend,omitempty"`
	Derived bool   `json:"derived,omitempty"`
	// Round and MaxRounds count failed rounds; set on a fail.
	Round     int `json:"round,omitempty"`
	MaxRounds int `json:"max_rounds,omitempty"`
	// EscalatedTo is who the task went to: the operator's name, or
	// "coordinator" for an attested-close hand-off.
	EscalatedTo string `json:"escalated_to,omitempty"`
	// NotObserved counts the passing criteria counted as policy-blocked
	// because their evidence was not observed.
	NotObserved  int               `json:"not_observed,omitempty"`
	Criteria     []criterionResult `json:"criteria,omitempty"`
	CriteriaWeak *criteriaWeakness `json:"criteria_weak,omitempty"`
	Attempts     []closeAttempt    `json:"attempts,omitempty"`
	Detail       string            `json:"detail,omitempty"`
}

// closeResult is `quartermaster close --json`.
type closeResult struct {
	Task     string             `json:"task"`
	By       string             `json:"by"`
	Closed   bool               `json:"closed"`
	Verifier *closeVerification `json:"verifier,omitempty"`
	Error    string             `json:"error,omitempty"`
}

// verificationReport is a chain run as close --json reports it. A rejected
// run's attempts are the backends passed over before the one whose candidate
// pass was rejected: none of them holds the verdict.
func verificationReport(outcome string, attempts []verifierAttempt) *closeVerification {
	v := &closeVerification{Outcome: outcome}
	if len(attempts) == 0 {
		return v
	}
	n := verdictAttempt(attempts)
	if outcome == "rejected" {
		n = -1
	}
	for i, a := range attempts {
		ca := closeAttempt{Backend: a.backend, Outcome: a.outcome}
		if i != n || a.outcome == verifierInfra {
			ca.Reason = a.reason()
		}
		v.Attempts = append(v.Attempts, ca)
	}
	if n < 0 {
		return v
	}
	last := attempts[n]
	v.Backend = last.backend
	v.Derived = last.res.Derived
	v.Criteria = last.res.Criteria
	v.CriteriaWeak = last.res.CriteriaWeak
	v.NotObserved = last.notObserved
	return v
}

// reportVerification hands v to env's reporter, if any.
func (env closeEnv) reportVerification(v *closeVerification) {
	if env.report != nil && v != nil {
		env.report(v)
	}
}

// closeCommand is `quartermaster close <task> --reason R [--by WHO] [--json]`.
// With --json the progress a person would read goes to stderr and stdout
// gets one JSON document, whether or not the close went through; the error,
// if any, is still returned so the exit status says so.
func closeCommand(cfg Config, env closeEnv, id, reason, by string, asJSON bool, stdout, stderr io.Writer) error {
	if !asJSON {
		return closeTask(cfg, env, id, reason, by, stdout)
	}
	res := closeResult{Task: id, By: by}
	env.report = func(v *closeVerification) { res.Verifier = v }
	err := closeTask(cfg, env, id, reason, by, stderr)
	res.Closed = err == nil
	if err != nil {
		res.Error = err.Error()
	}
	if werr := writeCloseJSON(stdout, res); werr != nil && err == nil {
		return werr
	}
	return err
}

// writeCloseJSON prints r as one indented JSON document.
func writeCloseJSON(w io.Writer, r closeResult) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}
