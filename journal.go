package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// The journal is the dial's audit trail (docs/design/autonomy-dial.md,
// "Auditing"): task notes can be edited by the agents being audited and carry
// no time, so every AUTO: step the ticker sees, every prompt answer, level
// change, lease expiry, breaker trip and check is appended to journal.jsonl in
// the state dir with its own timestamp. An agent on this machine can still
// rewrite it; shipping it off the machine is out of scope.
const (
	journalAuto    = "auto"
	journalPrompt  = "prompt"
	journalLevel   = "level"
	journalLease   = "lease"
	journalBreaker = "breaker"
	journalCheck   = "check"
	// journalVerify is a verifier verdict on closing a task (accept.go).
	journalVerify = "verify"
	// journalVerifyUnverifiable and journalVerifyInfra are verifier runs that
	// reached no verdict on the evidence: every non-passing criterion was
	// policy-blocked, or the verifier could not run. They are their own kinds
	// so nothing that counts journalVerify records takes one for a failed
	// round.
	journalVerifyUnverifiable = "verify_unverifiable"
	journalVerifyInfra        = "verify_infra"
	// journalVerifyAttested is a close the coordinator made on its own
	// evidence for the criteria an unverifiable run could not check
	// (accept_attest.go). It is never a verifier pass.
	journalVerifyAttested = "verify_attested"
	// journalTap is a refused approval tap or a tap-links mint event (tap.go,
	// taplinks.go): answered prompt taps are journalPrompt, like every prompt answer.
	journalTap = "tap"
	// journalNeedsMe is an answered needs_me question tap (tapquestion.go).
	journalNeedsMe = "needs_me"
	// journalWatch is a declarative watch lifecycle event (watch.go).
	journalWatch = "watch"
	// journalCard is a structured question card or milestone (cards.go).
	journalCard = "card"
	// journalJob is a durable async coordinator job event (job.go).
	journalJob = "job"
	// journalStallRetry is a bounded ticker auto-retry or escalation after a
	// transient ACP stall (stallretry.go).
	journalStallRetry = "stall_retry"
	// journalOrphanFinish is an orphan finisher sweep outcome (orphanfinish.go).
	journalOrphanFinish = "orphan_finish"
	// journalUnblocked is a blocker-cleared wakeup or inbox notice (unblocked.go).
	journalUnblocked = "unblocked"
	// journalCIRerun is a bounded ticker CI flake auto-rerun or escalation (cirerun.go).
	journalCIRerun = "ci_rerun"
	// journalReview is an implementer-reviewer ping-pong request, verdict, or escalation (reviewloop.go).
	journalReview = "review"
	// journalSchedule is a standing scheduled mission evaluation event (schedule.go).
	journalSchedule = "schedule"
	// journalDistill is an approval, apply, or dismissal by the retired distill
	// command; nothing records new ones, and old records still read.
	journalDistill = "distill"
)

type journalRecord struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"`
	Task string    `json:"bead,omitempty"` // compat: phase B (#434)
	// Class is an AUTO step's or a check's class, -1 when its note has none.
	Class  int    `json:"class"`
	Action string `json:"action,omitempty"`
	// Amount is a spend check's --amount, as given.
	Amount string `json:"amount,omitempty"`
	Pass   bool   `json:"pass,omitempty"`
	Text   string `json:"text,omitempty"`
	// VerifierContext binds a pi pass to its backend, model and acceptance
	// prompt. Empty on legacy records and all non-verifier actions.
	VerifierContext string `json:"verifier_context,omitempty"`
}

func journalPath() string { return filepath.Join(stateDir(), "journal.jsonl") }

// appendJournal adds r as one line. O_APPEND keeps concurrent writers (the
// ticker and workers' checks) from overwriting each other's lines.
func appendJournal(r journalRecord) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sr, cerr := storeConvert[store.JournalRecord](r)
		if cerr != nil {
			return cerr
		}
		return rt.ops.AppendJournal(context.Background(), sr)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(journalPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}

// readJournal is the records at or after since, oldest first. A line that
// doesn't parse is skipped rather than failing every check. shortcut: it reads
// the whole file; rotate it if checks get slow.
func readJournal(since time.Time) ([]journalRecord, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ReadJournal(context.Background(), since)
		if lerr != nil {
			return nil, lerr
		}
		if len(list) == 0 {
			return nil, nil
		}
		return storeConvert[[]journalRecord](list)
	}
	f, err := os.Open(journalPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []journalRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r journalRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil && !r.At.Before(since) {
			out = append(out, r)
		}
	}
	return out, sc.Err()
}

// autoTag is the head of an AUTO: note: "AUTO: [<actor> L<n> C<c>] ".
// Actor names may include hyphens (e.g. "inbox-runner").
var autoTag = regexp.MustCompile(`^AUTO:\s*\[([A-Za-z0-9_-]+)\s+L(\d)\s+C(\d)\]\s*`)

// autoActor is the actor named in an AUTO: note's tag ("worker", "coordinator",
// "inbox-runner"), or "" when the note carries no tag.
func autoActor(note string) string {
	m := autoTag.FindStringSubmatch(note)
	if m == nil {
		return ""
	}
	return m[1]
}

// autoClass is an AUTO: note's class, -1 when it carries no tag (notes from
// before the dial).
func autoClass(note string) int {
	m := autoTag.FindStringSubmatch(note)
	if m == nil {
		return -1
	}
	c, _ := strconv.Atoi(m[3])
	return c
}

// autoWhat is what an AUTO: note did, without its tag or its evidence.
func autoWhat(note string) string {
	s := strings.TrimPrefix(autoTag.ReplaceAllString(note, ""), "AUTO:")
	s, _, _ = strings.Cut(s, " — ")
	return strings.TrimSpace(s)
}

// autoStep is one AUTO: note and its task.
type autoStep struct {
	Task, Note string
}

// autoLines groups steps by class, highest first: 7 and up (and notes with no
// class, whose impact is unknown) each with its evidence, 4–6 one line each
// without it, 3 and below as a count per task.
func autoLines(steps []autoStep) []string {
	byClass := func(s autoStep) int {
		if c := autoClass(s.Note); c >= 0 {
			return c
		}
		return 10 // unknown sorts above 9
	}
	sorted := slices.Clone(steps)
	slices.SortStableFunc(sorted, func(a, b autoStep) int { return byClass(b) - byClass(a) })
	var out, tasks []string
	low := map[string]int{}
	for _, s := range sorted {
		// An attested close is its own kind at any class, so the operator can
		// audit every one.
		if line, ok := attestedCloseLine(s); ok {
			out = append(out, line)
			continue
		}
		switch c := byClass(s); {
		case c >= 7:
			label := "C?"
			if c <= 9 {
				label = "C" + strconv.Itoa(c)
			}
			out = append(out, fmt.Sprintf("%s %s: %s", s.Task, label, oneLine(autoTag.ReplaceAllString(s.Note, "AUTO: "))))
		case c >= 4:
			out = append(out, fmt.Sprintf("%s C%d: %s", s.Task, c, autoWhat(s.Note)))
		default:
			if low[s.Task] == 0 {
				tasks = append(tasks, s.Task)
			}
			low[s.Task]++
		}
	}
	for _, b := range tasks {
		out = append(out, fmt.Sprintf("%s: %d step(s) at class 3 or below", b, low[b]))
	}
	return out
}

// topClass is the highest class among steps, -1 when none has one.
func topClass(steps []autoStep) int {
	top := -1
	for _, s := range steps {
		top = max(top, autoClass(s.Note))
	}
	return top
}

// BudgetConfig is [autonomy.budget]: how many steps a task may take without the operator
// per rolling hour. 0 is no limit.
type BudgetConfig struct {
	Steps      int `toml:"steps"`      // AUTO steps of any class, per task
	Applies    int `toml:"applies"`    // class 6 and up, per task
	Dispatches int `toml:"dispatches"` // coordinator dispatches, global
}

const budgetWindow = time.Hour

// budgetSpent is why a class step on task id (action, if any) would go over
// budget, "" if it wouldn't. recs is the journal over the last budgetWindow.
// Dispatches are counted by their passed checks, since the coordinator checks
// before every dispatch it makes without the operator.
func budgetSpent(b BudgetConfig, recs []journalRecord, id string, class int, action string) string {
	var steps, applies, dispatches int
	for _, r := range recs {
		switch {
		case r.Kind == journalAuto && r.Task == id:
			steps++
			if r.Class >= 6 {
				applies++
			}
		case r.Kind == journalCheck && r.Pass && r.Action == "dispatch":
			dispatches++
		}
	}
	switch {
	case b.Steps > 0 && steps >= b.Steps:
		return fmt.Sprintf("budget: %s took %d steps in the last hour ([autonomy.budget] steps = %d)", id, steps, b.Steps)
	case class >= 6 && b.Applies > 0 && applies >= b.Applies:
		return fmt.Sprintf("budget: %s took %d class 6+ steps in the last hour ([autonomy.budget] applies = %d)", id, applies, b.Applies)
	case action == "dispatch" && b.Dispatches > 0 && dispatches >= b.Dispatches:
		return fmt.Sprintf("budget: %d dispatches in the last hour ([autonomy.budget] dispatches = %d)", dispatches, b.Dispatches)
	}
	return ""
}

// The circuit breaker caps a task at breakerCap when it loops: breakerRun
// consecutive failed checks of the same (action, class) step (or
// breakerTotalRun consecutive failed checks across any actions) within
// budgetWindow, or the same non-inbox-runner AUTO: step breakerRun times
// running. It only lowers; `autonomy level` by the operator lifts it.
const (
	breakerCap      = 2
	breakerRun      = 3
	breakerTotalRun = 6
)

type autonomyBreaker struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// failedRun says whether task id's recent failed checks look like a loop:
// breakerRun (3) consecutive failures of the same (action, class) step, or
// breakerTotalRun (6) consecutive failed checks overall regardless of action.
// Checking 2-3 distinct candidate actions while classifying a step does not
// false-trip the breaker.
func failedRun(recs []journalRecord, id string) bool {
	total := 0
	same := 0
	var lastAction string
	lastClass := -1
	sameBroken := false
	for _, r := range slices.Backward(recs) {
		if r.Kind != journalCheck || r.Task != id {
			continue
		}
		if r.Pass {
			return false
		}
		total++
		if total == 1 {
			lastAction, lastClass = r.Action, r.Class
			same = 1
		} else if !sameBroken && r.Action == lastAction && r.Class == lastClass {
			same++
		} else {
			sameBroken = true
		}
		if same >= breakerRun || total >= breakerTotalRun {
			return true
		}
	}
	return false
}

// repeatedRun says whether the last breakerRun non-inbox-runner AUTO: notes
// did the same thing. Notes left by the retired headless inbox runner were
// routine triage of distinct CI failures and must not trip a worker's circuit
// breaker.
func repeatedRun(notes []string) bool {
	var filtered []string
	for _, n := range notes {
		if autoActor(n) == "inbox-runner" {
			continue
		}
		filtered = append(filtered, n)
	}
	if len(filtered) < breakerRun {
		return false
	}
	last := filtered[len(filtered)-breakerRun:]
	for _, n := range last[1:] {
		if autoWhat(n) != autoWhat(last[0]) {
			return false
		}
	}
	return true
}

// tripBreaker caps task id at breakerCap, journals it and raises an inbox
// item. A task already tripped stays as it was.
func tripBreaker(id, reason string, now time.Time) error {
	s, err := loadAutonomy()
	if err != nil {
		return err
	}
	if _, ok := s.Breakers[id]; ok {
		return nil
	}
	if s.Breakers == nil {
		s.Breakers = map[string]autonomyBreaker{}
	}
	s.Breakers[id] = autonomyBreaker{At: now, Reason: reason}
	if err := saveAutonomy(s); err != nil {
		return err
	}
	summary := fmt.Sprintf("circuit breaker: %s capped at level %d (%s); `quartermaster autonomy level N %s` restores it", id, breakerCap, reason, id)
	return errors.Join(
		appendJournal(journalRecord{At: now, Kind: journalBreaker, Task: id, Class: -1, Text: reason}),
		writeEvent(Event{Task: id, Kind: EventBreaker, Summary: summary, At: now}),
	)
}

// journalAuto journals the AUTO: notes th's task gained since prev, notifies
// the operator of class 7 and up without blocking, and trips the breaker on a repeated
// step. A task seen for the first time only sets the count, so a restart or
// a long-running task doesn't land its old notes in the last hour.
func (t Ticker) journalAuto(th Thread, prev Snapshot, seen bool, snap *Snapshot, now time.Time) {
	notes := autoNotes(th.Task.Notes)
	snap.Auto = len(notes)
	if !seen || prev.Auto >= len(notes) {
		return
	}
	id := th.Task.ID
	for _, n := range notes[prev.Auto:] {
		c := autoClass(n)
		if err := appendJournal(journalRecord{At: now, Kind: journalAuto, Task: id, Class: c, Text: n}); err != nil {
			t.log.Printf("journal: %v", err)
		}
		if c >= 7 {
			t.herdr.Notify(fmt.Sprintf("%s: class %d step", id, c), shortTitle(autoWhat(n), 80))
		}
	}
	if !repeatedRun(notes) {
		return
	}
	stopped := autonomyStopped()
	if lvl, _ := t.cfg.taskLevel(th.Task, stopped); lvl > breakerCap || (!t.cfg.autonomyDisabled(stopped) && t.cfg.hasScheduleAllowActions(th.Task)) {
		if err := tripBreaker(id, fmt.Sprintf("the same step %d times running: %s", breakerRun, shortTitle(autoWhat(notes[len(notes)-1]), 60)), now); err != nil {
			t.log.Printf("breaker %s: %v", id, err)
		}
	}
}
