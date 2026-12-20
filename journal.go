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

// The journal is the audit trail: task notes can be edited by the agents
// being audited and carry no time, so every AUTO: step the ticker sees,
// every prompt answer, breaker trip and automated step is appended to
// journal.jsonl in the state dir with its own timestamp. An agent on this
// machine can still rewrite it; shipping it off the machine is out of scope.
// It is a machine surface and keeps full fidelity; the digest reads plain
// words out of it rather than showing it.
const (
	journalAuto   = "auto"
	journalPrompt = "prompt"
	// journalLevel and journalLease are dial-era kinds; nothing records new
	// ones, and old records still read.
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
	// journalVerifyWeak is a close sent back because the supplied acceptance
	// criteria were too weak to show the task's goal is met (accept_weak.go).
	// It spends no round and closes nothing.
	journalVerifyWeak = "verify_weak"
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
	// journalMemory is a prime's memory offer or a `memory get` fetch
	// (memory_retrieval.go). The text is JSON with keys and counts, never a
	// body, and `memory report` reads the rates back out of it.
	journalMemory = "memory"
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

// autoTag is the head of an AUTO: note: "AUTO: [<actor>] ", or the dial
// era's "AUTO: [<actor> L<n> C<c>] ". Actor names may include hyphens.
var autoTag = regexp.MustCompile(`^AUTO:\s*\[([A-Za-z0-9_-]+)(?:\s+L(\d)\s+C(\d))?\]\s*`)

// autoActor is the actor named in an AUTO: note's tag ("worker", "coordinator",
// "inbox-runner"), or "" when the note carries no tag.
func autoActor(note string) string {
	m := autoTag.FindStringSubmatch(note)
	if m == nil {
		return ""
	}
	return m[1]
}

// autoClass is a dial-era AUTO: note's class, -1 for every new note. The
// journal keeps it where history has it; no surface shows it.
func autoClass(note string) int {
	m := autoTag.FindStringSubmatch(note)
	if m == nil || m[3] == "" {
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

// autoLines is the significant steps agents took, one plain line each with
// its evidence. AUTO: notes are written for steps worth auditing, so there
// is nothing to fold into a count and no number to show beside them.
func autoLines(steps []autoStep) []string {
	var out, tasks []string
	routine := map[string]int{}
	for _, s := range steps {
		if line, ok := attestedCloseLine(s); ok {
			out = append(out, line)
			continue
		}
		// The dial made agents note routine steps too; its low classes fold
		// into a count so old notes don't flood a human surface.
		if c := autoClass(s.Note); c >= 0 && c <= 3 {
			if routine[s.Task] == 0 {
				tasks = append(tasks, s.Task)
			}
			routine[s.Task]++
			continue
		}
		out = append(out, fmt.Sprintf("%s: %s", s.Task, oneLine(strings.TrimPrefix(autoTag.ReplaceAllString(s.Note, ""), "AUTO:"))))
	}
	for _, b := range tasks {
		out = append(out, fmt.Sprintf("%s: %d routine step(s) noted under the old dial", b, routine[b]))
	}
	return out
}

const journalWindow = time.Hour

// The circuit breaker pauses automated steps on a task that loops:
// breakerRun consecutive failed checks of the same step (or breakerTotalRun
// across any actions) within journalWindow, or the same AUTO: step
// breakerRun times running. It's about failure, not permission, and only
// the operator resets it (`quartermaster breaker reset`).
const (
	breakerRun      = 3
	breakerTotalRun = 6
)

type autonomyBreaker struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// failedRun says whether task id's recent failed checks look like a loop:
// breakerRun (3) consecutive failures of the same action, or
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

// tripBreaker pauses automated steps on task id, journals it and raises an
// inbox item. A task already tripped stays as it was.
func tripBreaker(id, reason string, now time.Time) error {
	breakers, err := loadBreakers()
	if err != nil {
		return err
	}
	if _, ok := breakers[id]; ok {
		return nil
	}
	if breakers == nil {
		breakers = map[string]autonomyBreaker{}
	}
	breakers[id] = autonomyBreaker{At: now, Reason: reason}
	if err := saveBreakers(breakers); err != nil {
		return err
	}
	summary := fmt.Sprintf("circuit breaker: automated steps on %s are paused (%s); `quartermaster breaker reset %s` resumes them", id, reason, id)
	return errors.Join(
		appendJournal(journalRecord{At: now, Kind: journalBreaker, Task: id, Class: -1, Text: reason}),
		writeEvent(Event{Task: id, Kind: EventBreaker, Summary: summary, At: now}),
	)
}

// journalAuto journals the AUTO: notes th's task gained since prev and trips
// the breaker on a repeated step. The steps themselves reach the operator
// in the digest, in plain words; nothing here pushes. A task seen for the
// first time only sets the count, so a restart or a long-running task
// doesn't land its old notes in the last hour.
func (t Ticker) journalAuto(th Thread, prev Snapshot, seen bool, snap *Snapshot, now time.Time) {
	notes := autoNotes(th.Task.Notes)
	snap.Auto = len(notes)
	if !seen || prev.Auto >= len(notes) {
		return
	}
	id := th.Task.ID
	for _, n := range notes[prev.Auto:] {
		if err := appendJournal(journalRecord{At: now, Kind: journalAuto, Task: id, Class: autoClass(n), Text: n}); err != nil {
			t.log.Printf("journal: %v", err)
		}
	}
	if !repeatedRun(notes) {
		return
	}
	if err := tripBreaker(id, fmt.Sprintf("the same step %d times running: %s", breakerRun, shortTitle(autoWhat(notes[len(notes)-1]), 60)), now); err != nil {
		t.log.Printf("breaker %s: %v", id, err)
	}
}
