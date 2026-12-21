package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// Attested close (GitHub issue 424). When no verifier backend can verify a
// close — the ones that ran could not see the evidence, the rest could not
// run, or none ran at all — [verifier] on_unverifiable = "coordinator" hands the close
// to the coordinator instead of setting needs_me (a parked task returns
// to in_progress with the hand-off):
// the run is journaled as verify_unverifiable with the blocked criteria, and
// one verify_unverifiable inbox item asks the coordinator to check them. The
// coordinator then closes with
//
//	quartermaster close <task> --by coordinator --attest <file|->
//
// on per-criterion evidence it observed itself. The attestation answers
// exactly the run on record: anything that changes the verifier's question
// (criteria, evidence pointers, the chain, the fallbacks installed here) or a
// later verdict voids it. The default ("operator") changes nothing.

const (
	onUnverifiableOperator    = "operator"
	onUnverifiableCoordinator = "coordinator"

	// attestingActor is the only --by an attested close takes.
	attestingActor = "coordinator"

	// unverifiableHandoffAction is the Action of a verify_unverifiable record
	// whose close was handed to the coordinator. Only such a record, which
	// carries the blocked criteria, can be answered by an attestation.
	unverifiableHandoffAction = "handoff"

	// blockedCriteriaTag starts the last line of a hand-off record's Text:
	// the blocked criteria as JSON. The journal has no structured column for
	// them, and JSON escapes newlines, so the line the tag starts is always
	// the record's own.
	blockedCriteriaTag = "\nblocked_criteria: "

	// maxAttestationBytes bounds an attestation file; its evidence goes into
	// notes and the journal.
	maxAttestationBytes = 64 << 10

	// catchupKindAttestedClose is the catch-up event kind of a close made on
	// the coordinator's attestation.
	catchupKindAttestedClose = "attested_close"
)

// errAttestRefused is every refused attested close. Nothing changes on a
// refusal.
var errAttestRefused = errors.New("attested close refused")

func (v VerifierConfig) validateOnUnverifiable() error {
	switch v.OnUnverifiable {
	case "", onUnverifiableOperator, onUnverifiableCoordinator:
		return nil
	}
	return fmt.Errorf("[verifier] on_unverifiable %q: want %q (the default) or %q", v.OnUnverifiable, onUnverifiableOperator, onUnverifiableCoordinator)
}

// handsUnverifiableToCoordinator reports whether an unverifiable close goes
// to the coordinator instead of the operator.
func (v VerifierConfig) handsUnverifiableToCoordinator() bool {
	return v.OnUnverifiable == onUnverifiableCoordinator
}

// blockedCriterion is one criterion an unverifiable run could not check, and
// what blocked it.
type blockedCriterion struct {
	Criterion string `json:"criterion"`
	BlockedBy string `json:"blocked_by"`
}

// attestableBlocked is the policy-blocked criteria of res when res is a
// verdict the coordinator can answer in part: it covers the task's explicit
// criteria each exactly once, in order, with their exact text, or, on a task
// with none, the criteria it derived, and every one of them either passed or
// was policy-blocked. A verdict that left a criterion out, or whose only
// criterion is a blocked "the verifier returns a verdict", is not one of
// these: nothing it said can be credited, so uncheckedCriteria asks for the
// whole task instead.
func attestableBlocked(res verifierResult, criteria []string) ([]blockedCriterion, bool) {
	if len(res.Criteria) == 0 {
		return nil, false
	}
	if len(criteria) == 0 {
		if !res.Derived {
			return nil, false
		}
		seen := map[string]bool{}
		for _, c := range res.Criteria {
			if c.Criterion == "" || seen[c.Criterion] {
				return nil, false
			}
			seen[c.Criterion] = true
		}
	} else if res.Derived || len(res.Criteria) != len(criteria) {
		return nil, false
	}
	var out []blockedCriterion
	for i, c := range res.Criteria {
		if len(criteria) > 0 && c.Criterion != criteria[i] {
			return nil, false
		}
		if c.Pass {
			continue
		}
		status, by := c.effectiveStatus()
		if status != criterionStatusPolicyBlocked {
			return nil, false
		}
		by = oneLine(sanitizeVerifierDiagnostic(by))
		if by == "" {
			by = "verifier policy"
		}
		out = append(out, blockedCriterion{Criterion: c.Criterion, BlockedBy: by})
	}
	return out, len(out) > 0
}

// uncheckedGoalCriterion is what the coordinator attests on a task with no
// acceptance criteria and no usable verdict. There is no list to answer, so
// the attestation names the goal itself and the evidence for it, rather than
// the close going to a person because a provider was out of quota.
const uncheckedGoalCriterion = "the task's goal, as its description states it, is met"

// uncheckedCriteria is what nobody verified on a close, and therefore what an
// attestation has to cover. The last verdict that cleanly covers the task
// wins, so criteria a verifier did pass stay passed and only the ones it
// could not check are asked for. With no such verdict — no verifier ran, or
// none produced one that covers the task — nothing is credited and every
// criterion is asked for.
func uncheckedCriteria(attempts []verifierAttempt, b Task) []blockedCriterion {
	criteria := acceptanceCriteria(b.Description)
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].outcome != verifierUnverifiable {
			continue
		}
		if blocked, ok := attestableBlocked(attempts[i].res, criteria); ok {
			return blocked
		}
	}
	by := "no verifier produced a verdict covering this criterion"
	if verdictAttempt(attempts) < 0 {
		by = "no verifier could run"
	}
	if len(criteria) == 0 {
		return []blockedCriterion{{Criterion: uncheckedGoalCriterion, BlockedBy: by}}
	}
	out := make([]blockedCriterion, 0, len(criteria))
	for _, c := range criteria {
		out = append(out, blockedCriterion{Criterion: c, BlockedBy: by})
	}
	return out
}

// withBlockedCriteria is a hand-off record's Text: the run's summary, then
// the blocked criteria on a line of their own.
func withBlockedCriteria(summary string, blocked []blockedCriterion) string {
	b, _ := json.Marshal(blocked)
	// The summary carries verifier-written evidence, which can quote a tag
	// of its own. Only the line written here may read back as the record's.
	summary = strings.ReplaceAll(summary, blockedCriteriaTag, "\nblocked_criteria (quoted in the verdict): ")
	return summary + blockedCriteriaTag + string(b)
}

// recordedBlockedCriteria reads back the blocked criteria withBlockedCriteria
// stored.
func recordedBlockedCriteria(text string) ([]blockedCriterion, bool) {
	i := strings.LastIndex(text, blockedCriteriaTag)
	if i < 0 {
		return nil, false
	}
	var out []blockedCriterion
	if err := json.Unmarshal([]byte(text[i+len(blockedCriteriaTag):]), &out); err != nil || len(out) == 0 {
		return nil, false
	}
	return out, true
}

// latestVerifierRecord is task id's latest verdict-bearing verifier record:
// a verify, a verify_unverifiable or a verify_attested. Infrastructure
// failures reach no verdict and are passed over.
func latestVerifierRecord(recs []journalRecord, id string) (journalRecord, bool) {
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if r.Task != id {
			continue
		}
		switch r.Kind {
		case journalVerify, journalVerifyUnverifiable, journalVerifyAttested, journalVerifyWeak:
			return r, true
		}
	}
	return journalRecord{}, false
}

// handoffPending reports whether task id's latest verdict is a hand-off to
// the coordinator under guard: the coordinator holds the close, and running
// the chain again could only end the same way. A hand-off in which a verifier
// could not run stops holding the chain after verifyInfraRetryAfter, so a
// close once the provider is back can get a real verdict instead of an
// attestation. The hand-off itself stays answerable either way.
func handoffPending(cfg Config, recs []journalRecord, id, guard string, now time.Time) bool {
	if !cfg.Verifier.handsUnverifiableToCoordinator() {
		return false
	}
	r, ok := latestVerifierRecord(recs, id)
	return ok && r.Kind == journalVerifyUnverifiable && r.Action == unverifiableHandoffAction && r.VerifierContext == guard && !infraGuardExpired(r, now)
}

// blockedLines is blocked one criterion per line, for notes and the inbox.
func blockedLines(blocked []blockedCriterion) string {
	lines := make([]string, 0, len(blocked))
	for _, c := range blocked {
		lines = append(lines, fmt.Sprintf("- %s [blocked by: %s]", c.Criterion, c.BlockedBy))
	}
	return strings.Join(lines, "\n")
}

// attestCommand is how the coordinator closes id on attestation.
func attestCommand(id string) string {
	return fmt.Sprintf("`quartermaster close %s --by %s --attest <file|->`", id, attestingActor)
}

// handUnverifiableToCoordinator is verify's unverifiable outcome in
// coordinator mode: a note, one inbox item and one journal record; the
// task a previous close parked comes back to in_progress.
func handUnverifiableToCoordinator(cfg Config, env closeEnv, b Task, attempts []verifierAttempt, summary, reason string, blocked []blockedCriterion, note func(string), now time.Time, w io.Writer) error {
	// The reason is the worker's text; on one line it cannot start a line of
	// its own in the note.
	reason = strings.Join(strings.Fields(reason), " ")
	whyNot := couldNotCheck(attempts)
	note(fmt.Sprintf("VERIFY: unverifiable [verifier], handed to the coordinator. %s\nUnchecked criteria:\n%s\nWorker's close reason: %s\nVerifier: %s\nThe coordinator checks each unchecked criterion from live evidence and closes with %s, or sets needs_me with a question.",
		whyNot, blockedLines(blocked), reason, summary, attestCommand(b.ID)))
	// As in the operator path: the note can add pointers to the prompt, so
	// the guard is taken from the task as it now reads. But the description
	// is the one the verifier checked: an attestation answers the blocked
	// criteria of that run, so a criterion edited in during the run must
	// make the guard differ, refusing the attestation and running the chain
	// again on the next close.
	chainContext := chainVerifierContext(verifierChain(cfg, env, b))
	if noted, err := env.show(b.ID); err == nil {
		noted.Description = b.Description
		chainContext = chainVerifierContext(verifierChain(cfg, env, noted))
	}
	guard := verifierGuardContext(chainContext, absentAttempts(attempts))
	// The item is written before the record: a failed write leaves no record,
	// so the next close runs the chain again and retries it, instead of being
	// refused by a hand-off nobody heard about.
	if env.event != nil {
		ev := Event{Task: b.ID, Kind: EventVerifyUnverifiable, At: now, Summary: fmt.Sprintf(
			"%s: %s The close is yours: %d criteria are unchecked. Check each from live evidence, never from the worker's summary, and close with %s, or set needs_me with a question:\n%s",
			b.ID, whyNot, len(blocked), attestCommand(b.ID), blockedLines(blocked))}
		if err := env.event(ev); err != nil {
			return fmt.Errorf("%w: handing the close to the coordinator: %w", errVerifyUnverifiable, err)
		}
	}
	// A task parked at needs_me by an earlier close that nobody could verify
	// comes back to the coordinator with this hand-off. Leaving it there would
	// refuse the attestation the hand-off just asked for, which is how a
	// backlog of these stays wedged. A verified pass would have closed it from
	// needs_me anyway, so this is not a new way around the operator. It moves
	// before the record is written, for the same reason the inbox item does:
	// a record whose status change failed would hold the chain on every later
	// close while refusing the attestation it asks for.
	if b.Status == StatusNeedsMe || b.Status == StatusBlocked {
		if err := env.setStatus(b.ID, StatusInProgress); err != nil {
			return err
		}
	}
	if err := env.record(journalRecord{At: now, Kind: journalVerifyUnverifiable, Task: b.ID, Class: -1, Action: unverifiableHandoffAction, Text: withBlockedCriteria(withUnavailableVerifiers(summary, unavailableVerifiers(attempts)), blocked), VerifierContext: guard}); err != nil {
		return err
	}
	fmt.Fprintf(w, "%s: %s No round was spent and fixing the work will not change this, so do not retry. The close is handed to the coordinator, which checks the unchecked criteria itself and closes the task:\n%s\n", b.ID, whyNot, blockedLines(blocked))
	if verdictAttempt(attempts) >= 0 {
		fmt.Fprintf(w, "Verifier: %s\n", summary)
	}
	return errVerifyUnverifiable
}

// attestation is the JSON --attest reads.
type attestation struct {
	Criteria []attestedCriterion `json:"criteria"`
}

type attestedCriterion struct {
	Criterion string `json:"criterion"`
	Evidence  string `json:"evidence"`
	Source    string `json:"source"`
}

// parseAttestation decodes data strictly: one object, known fields only.
func parseAttestation(data []byte) (attestation, error) {
	var a attestation
	if len(data) > maxAttestationBytes {
		return a, fmt.Errorf("the attestation is %d bytes, over the %d-byte limit", len(data), maxAttestationBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, fmt.Errorf(`the attestation is not {"criteria":[{"criterion","evidence","source"}]}: %w`, err)
	}
	if dec.More() {
		return a, errors.New("the attestation has more than one JSON value")
	}
	if len(a.Criteria) == 0 {
		return a, errors.New("the attestation names no criteria")
	}
	return a, nil
}

// readAttestation reads --attest: a file, or stdin for "-".
func readAttestation(path string, stdin io.Reader, readFile func(string) ([]byte, error)) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(io.LimitReader(stdin, maxAttestationBytes+1))
	}
	return readFile(path)
}

// matchAttestation checks a against the run's blocked criteria: every one
// named exactly once by its exact text, with evidence and a source, and
// nothing else. It returns the criteria in the run's order, each on one line.
func matchAttestation(a attestation, blocked []blockedCriterion) ([]attestedCriterion, error) {
	given := map[string]attestedCriterion{}
	want := map[string]bool{}
	for _, c := range blocked {
		want[c.Criterion] = true
	}
	for _, c := range a.Criteria {
		if !want[c.Criterion] {
			return nil, fmt.Errorf("it names %q, which the run did not leave unchecked; attest exactly the unchecked criteria, by their exact text", c.Criterion)
		}
		if _, dup := given[c.Criterion]; dup {
			return nil, fmt.Errorf("it names %q more than once", c.Criterion)
		}
		c.Evidence = strings.Join(strings.Fields(c.Evidence), " ")
		c.Source = strings.Join(strings.Fields(c.Source), " ")
		if c.Evidence == "" || c.Source == "" {
			return nil, fmt.Errorf("%q needs both evidence (what you observed) and a source (the command, URL or tool that produced it)", c.Criterion)
		}
		given[c.Criterion] = c
	}
	var missing []string
	out := make([]attestedCriterion, 0, len(blocked))
	for _, c := range blocked {
		g, ok := given[c.Criterion]
		if !ok {
			missing = append(missing, fmt.Sprintf("%q", c.Criterion))
			continue
		}
		out = append(out, g)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("it leaves out %s, which the run left unchecked", strings.Join(missing, ", "))
	}
	return out, nil
}

// attestedClose is `quartermaster close <task> --by coordinator --attest
// <file|->`. Each guard below refuses with its reason and changes nothing;
// the breaker is checked last, since a passing check is journaled.
func attestedClose(cfg Config, env closeEnv, getenv func(string) string, id, reason, by string, data []byte, w io.Writer) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", errAttestRefused, fmt.Sprintf(format, args...))
	}
	op := cfg.operatorName()
	// 1. Opt-in.
	if !cfg.Verifier.handsUnverifiableToCoordinator() {
		mode := cfg.Verifier.OnUnverifiable
		if mode == "" {
			mode = onUnverifiableOperator
		}
		return refuse("[verifier] on_unverifiable is %q, so a close the verifier could not check is %s's (`quartermaster close %s --by %s --reason \"...\"`)", mode, op, id, op)
	}
	// 2. The coordinator, and only the coordinator, attests.
	switch {
	case cfg.isOperator(by):
		return refuse("%s closes without --attest: `quartermaster close %s --by %s --reason \"...\"`", op, id, op)
	case strings.TrimSpace(by) != attestingActor:
		return refuse("--by %s: only the coordinator attests a close; a worker's close runs the verifier", by)
	}
	if worker := workerTaskEnv(getenv); worker != "" {
		return refuse("this is worker %s's environment (QUARTERMASTER_TASK); a worker cannot attest a close", worker)
	}
	a, err := parseAttestation(data)
	if err != nil {
		return refuse("%v", err)
	}
	b, err := env.show(id)
	if err != nil {
		return err
	}
	// 6. A task the operator holds, or a closed one, is not the coordinator's.
	switch b.Status {
	case StatusOpen, StatusInProgress:
	case StatusClosed:
		return fmt.Errorf("%s is already closed", id)
	default:
		return refuse("%s is %s; the coordinator attests only an open or in_progress task", id, b.Status)
	}
	if env.checkAutoresearchClean != nil {
		if err := env.checkAutoresearchClean(b); err != nil {
			return err
		}
	}
	// 3. The latest verdict is a hand-off of this same question.
	recs, err := env.journal(time.Time{})
	if err != nil {
		return err
	}
	rec, ok := latestVerifierRecord(recs, id)
	switch {
	case !ok:
		return refuse("%s has no verifier run on record; run `quartermaster close %s` first", id, id)
	case rec.Kind == journalVerify && rec.Pass:
		return refuse("%s's latest verifier record is a pass, not an unverifiable run; close it without --attest", id)
	case rec.Kind == journalVerify:
		return refuse("%s's latest verifier record is a fail on live evidence, which voids any attestation; the work goes back to its worker", id)
	case rec.Kind == journalVerifyAttested:
		return refuse("%s's latest verifier record is an attestation already; run `quartermaster close %s` so the verifier checks it again", id, id)
	case rec.Kind == journalVerifyWeak:
		return refuse("%s's latest verifier record found the acceptance criteria too weak; strengthen the criteria and run `quartermaster close %s` instead", id, id)
	case rec.Action != unverifiableHandoffAction:
		return refuse("%s's unverifiable run was escalated to %s, not handed to the coordinator", id, op)
	}
	blocked, ok := recordedBlockedCriteria(rec.Text)
	if !ok {
		return refuse("%s's unverifiable run on record lists no blocked criteria", id)
	}
	if _, err := cfg.Verifier.command(); err != nil {
		return err
	}
	chain := verifierChain(cfg, env, b)
	if verifierGuardContext(chainVerifierContext(chain), absentFallbacks(env, chain)) != rec.VerifierContext {
		return refuse("%s changed since the verifier's run (its criteria, evidence pointers such as a PR, Actions run or RAN: note, the verifier chain, or the fallbacks installed here); run `quartermaster close %s` so the verifier checks it as it is now", id, id)
	}
	// 4. Exactly the blocked criteria, each with evidence and a source.
	attested, err := matchAttestation(a, blocked)
	if err != nil {
		return refuse("%v", err)
	}
	if env.preflightClose != nil {
		if err := env.preflightClose(b, by); err != nil {
			return err
		}
	}
	// 5. The breaker, as for every other automated step.
	prefix, err := env.enforce(b, by)
	if err != nil {
		return fmt.Errorf("%w: %w", errAttestRefused, err)
	}

	if strings.TrimSpace(reason) == "" {
		reason = fmt.Sprintf("closed on the coordinator's attestation of %d criteria the verifier could not check", len(attested))
	}
	lines := make([]string, 0, len(attested))
	for _, c := range attested {
		lines = append(lines, fmt.Sprintf("✓ (attested) %s — %s [%s]", c.Criterion, c.Evidence, c.Source))
	}
	could := make([]string, 0, len(blocked))
	for _, c := range blocked {
		could = append(could, fmt.Sprintf("%s [blocked by: %s]", c.Criterion, c.BlockedBy))
	}
	body := strings.Join(lines, "\n") + "\nThe verifier could not check: " + strings.Join(could, "; ")
	if unavailable := recordedUnavailableVerifiers(rec.Text); len(unavailable) > 0 {
		body += "\nVerifiers that could not run on that close: " + unavailableSentence(unavailable)
	}
	if err := env.note(id, "VERIFY: attested [coordinator]\n"+body); err != nil {
		fmt.Fprintf(w, "note %s: %v\n", id, err)
	}
	if err := finishClose(env, b, reason, by, false); err != nil {
		return err
	}
	// Recorded once the task is closed, so a close that failed can be
	// attested again; the notes carry it either way.
	recErr := env.record(journalRecord{At: env.now(), Kind: journalVerifyAttested, Task: id, Class: 3, Action: "close", Pass: true, Text: body, VerifierContext: rec.VerifierContext})
	if prefix != "" {
		if err := env.note(id, fmt.Sprintf("%s closed %s on attestation — %d criteria the verifier could not check", prefix, id, len(attested))); err != nil {
			fmt.Fprintf(w, "note %s: %v\n", id, err)
		}
	}
	if recErr != nil {
		return fmt.Errorf("%s closed on attestation, but its %s journal record failed: %w", id, journalVerifyAttested, recErr)
	}
	fmt.Fprintf(w, "closed %s on attestation (%d criteria the verifier could not check)\n", id, len(attested))
	return nil
}

// attestedCloseWhat is what an attested close's AUTO: note did, as autoWhat
// reads it.
var attestedCloseWhat = regexp.MustCompile(`^closed \S+ on attestation$`)

// isAttestedCloseNote reports whether note is an attested close's AUTO: note.
func isAttestedCloseNote(note string) bool {
	return autoTag.MatchString(note) && attestedCloseWhat.MatchString(autoWhat(note))
}

// attestedCloseLine is an attested close as its own kind in the digest,
// report and catch-up: "<task> closed on attestation by <actor>: <what>".
func attestedCloseLine(s autoStep) (string, bool) {
	if !isAttestedCloseNote(s.Note) {
		return "", false
	}
	_, detail, _ := strings.Cut(s.Note, " — ")
	return fmt.Sprintf("%s closed on attestation by %s: %s", s.Task, autoActor(s.Note), oneLine(detail)), true
}
