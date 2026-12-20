package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// A fresh reviewer for every round, as an experiment rather than a switch.
//
// The linked reviewer task persists across rounds, which is efficient and
// also means the reviewer is anchored on its own earlier findings. Its
// independence is from the implementer, not from itself, so a round-one
// misreading can survive every later round. Whether a fresh reviewer each
// round is worth what it costs is an empirical question, and this file is
// the apparatus for answering it: a setting that selects the mode, a journal
// record for every round that carries enough to compare the modes, a way to
// say afterwards which findings turned out real, and a report that does the
// comparison without anyone reconstructing it by hand. The decision itself
// belongs in docs/reviewer-experiment.md once there's a week of data, and
// nothing here pretends to have reached it.
//
// Three settings, because "run fresh for a week and compare with before"
// compares against different work in a different week:
//
//   - persistent, the default, is today's behaviour exactly;
//   - fresh spawns a new reviewer task for every round;
//   - experiment assigns each task to one arm or the other by a hash of its
//     id, so the assignment is stable across rounds, restarts and machines,
//     and both arms run against the same week's work.
//
// The cost is bounded three ways. An optional end date turns the setting back
// to persistent on its own, so an experiment nobody remembers to stop still
// stops. A per-loop cap limits how many reviewers one loop can spawn before
// it reuses the last one. And the existing head-SHA deduplication means a
// round, and so a reviewer, is only ever bought for a commit nobody has
// reviewed yet.
//
// A fresh reviewer gets a prompt without the prior round's findings. Handing
// it the list to re-verify would anchor it on exactly what the experiment is
// trying to remove, and it would leave the two arms differing only in which
// session read the same prompt.

const (
	reviewerModePersistent = "persistent"
	reviewerModeFresh      = "fresh"
	reviewerModeExperiment = "experiment"

	// defaultFreshReviewerMaxPerLoop caps the reviewers one loop can spawn.
	// Rounds past the cap reuse the last reviewer and the journal says so, so
	// the report can keep them out of the comparison instead of quietly
	// counting a persistent round as a fresh one.
	defaultFreshReviewerMaxPerLoop = 6
)

// reviewerAssignment is what a round was told to do and why.
type reviewerAssignment struct {
	// Configured is the setting as written, Assigned the arm this task
	// belongs to, and Mode what the round actually does. They differ when
	// the window has ended, the per-loop cap is spent, or the caller named a
	// reviewer itself.
	Configured string
	Assigned   string
	Mode       string
	// Reason says why Mode isn't Assigned, when it isn't.
	Reason string
}

func (a reviewerAssignment) fresh() bool { return a.Mode == reviewerModeFresh }

// reviewerMode is [review] reviewer_mode, defaulting to today's behaviour.
func (c ReviewConfig) reviewerMode() string {
	switch strings.ToLower(strings.TrimSpace(c.ReviewerMode)) {
	case reviewerModeFresh, reviewerModeExperiment:
		return strings.ToLower(strings.TrimSpace(c.ReviewerMode))
	}
	return reviewerModePersistent
}

func (c ReviewConfig) freshReviewerMaxPerLoop() int {
	if c.FreshReviewerMaxPerLoop > 0 {
		return c.FreshReviewerMaxPerLoop
	}
	return defaultFreshReviewerMaxPerLoop
}

// parseFreshReviewerUntil reads the experiment's end: a date, which means
// the end of that day in local time, or an RFC 3339 instant.
func parseFreshReviewerUntil(raw string, loc *time.Location) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if loc == nil {
		loc = time.Local
	}
	if t, err := time.ParseInLocation("2006-01-02", raw, loc); err == nil {
		return t.AddDate(0, 0, 1), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("[review] fresh_reviewer_until %q: want YYYY-MM-DD or an RFC 3339 time", raw)
}

// reviewerArm assigns a task to an arm. Hashing the id rather than drawing a
// random number is what makes the assignment survive a restart, a reset of
// the round counter, and a second machine asking the same question, and it
// means nobody can nudge a task they care about into the arm they prefer
// without renaming it.
func reviewerArm(task string) string {
	sum := sha256.Sum256([]byte("reviewer-experiment\x00" + task))
	if binary.BigEndian.Uint64(sum[:8])%2 == 0 {
		return reviewerModeFresh
	}
	return reviewerModePersistent
}

// assignReviewer decides one round's mode. spawned is how many reviewers the
// loop has already spawned, which is what the cap counts.
func assignReviewer(cfg Config, task string, now time.Time, spawned int, spawn, explicit bool) reviewerAssignment {
	a := reviewerAssignment{Configured: cfg.Review.reviewerMode()}
	switch a.Configured {
	case reviewerModeFresh:
		a.Assigned = reviewerModeFresh
	case reviewerModeExperiment:
		a.Assigned = reviewerArm(task)
	default:
		a.Assigned = reviewerModePersistent
	}
	a.Mode = a.Assigned
	if a.Assigned != reviewerModeFresh {
		return a
	}
	switch {
	case explicit:
		a.Mode, a.Reason = reviewerModePersistent, "caller named the reviewer"
	case !spawn:
		a.Mode, a.Reason = reviewerModePersistent, "round doesn't spawn a reviewer"
	default:
		if until, err := parseFreshReviewerUntil(cfg.Review.FreshReviewerUntil, now.Location()); err == nil && !until.IsZero() && !now.Before(until) {
			a.Mode, a.Reason = reviewerModePersistent, "fresh_reviewer_until has passed"
		} else if spawned >= cfg.Review.freshReviewerMaxPerLoop() {
			a.Mode, a.Reason = reviewerModePersistent, "fresh reviewer cap for this loop is spent"
		}
	}
	return a
}

// ---------------------------------------------------------------------------
// The journal records
// ---------------------------------------------------------------------------

// reviewRoundRecord is one round's request, journaled as JSON beside the
// human-readable REVIEW REQUEST record that already existed. It carries the
// mode and the cost inputs, because the loop's own state doesn't: a verdict
// handler that had to work out which arm a pending round belonged to would
// guess wrong whenever the setting changed mid-loop.
type reviewRoundRecord struct {
	Round      int    `json:"round"`
	HeadSHA    string `json:"head_sha"`
	Configured string `json:"configured"`
	Assigned   string `json:"assigned"`
	Mode       string `json:"mode"`
	Reason     string `json:"reason,omitempty"`
	Reviewer   string `json:"reviewer,omitempty"`
	Role       string `json:"role,omitempty"`
	Spawned    bool   `json:"spawned,omitempty"`
	// SpawnedInLoop counts the reviewers this loop has spawned including
	// this one, which is the cost the cap bounds.
	SpawnedInLoop int `json:"spawned_in_loop"`
	// PromptBytes and PriorFindings say what the reviewer was handed. A
	// fresh reviewer re-reads the diff from nothing, so its prompt is
	// shorter and its session is longer, and the report needs both halves.
	PromptBytes   int    `json:"prompt_bytes"`
	PriorFindings int    `json:"prior_findings"`
	SecurityPaths int    `json:"security_paths,omitempty"`
	MaxRounds     int    `json:"max_rounds"`
	PR            bool   `json:"pr,omitempty"`
	RequestedBy   string `json:"requested_by,omitempty"`
}

// reviewVerdictRecord is a round's verdict. Findings are counted and located
// but not quoted: the loop state already holds their text, and the journal
// shouldn't become a second copy of every review.
type reviewVerdictRecord struct {
	Round    int      `json:"round"`
	HeadSHA  string   `json:"head_sha"`
	Verdict  string   `json:"verdict"`
	Findings int      `json:"findings"`
	Files    []string `json:"files,omitempty"`
	Later    int      `json:"later,omitempty"`
	Reviewer string   `json:"reviewer,omitempty"`
	// Seconds is request to verdict, which includes however long the
	// reviewer waited for a slot. It's elapsed cost, not model time, and the
	// report says so.
	Seconds int64  `json:"seconds"`
	By      string `json:"by,omitempty"`
}

// reviewOutcomeRecord says which findings turned out real. It's recorded
// after the fact by whoever addressed them, and a later record for the same
// finding wins, so a coordinator who disagrees with the implementer's own
// grading can correct it rather than argue with it.
type reviewOutcomeRecord struct {
	Round   int    `json:"round"`
	HeadSHA string `json:"head_sha,omitempty"`
	Finding int    `json:"finding"`
	Outcome string `json:"outcome"`
	By      string `json:"by,omitempty"`
	Note    string `json:"note,omitempty"`
}

const (
	findingReal    = "real"
	findingPartial = "partial"
	findingNotReal = "not_real"
)

func reviewJournal(task, action string, v any, now time.Time, pass bool) journalRecord {
	text, _ := json.Marshal(v)
	return journalRecord{At: now, Kind: journalReview, Task: task, Class: -1, Action: action, Pass: pass, Text: string(text)}
}

// ---------------------------------------------------------------------------
// The comparison
// ---------------------------------------------------------------------------

// reviewArm is one mode measured over a window. Round one is reported beside
// the rest rather than inside it, because a first round has no earlier
// findings to be anchored on: both arms do the same thing there, and pooling
// them would dilute the only rounds where the modes differ.
type reviewArm struct {
	Mode  string        `json:"mode"`
	Loops int           `json:"loops"`
	First reviewArmSide `json:"round_1"`
	Later reviewArmSide `json:"round_2_plus"`
	// RoundsToApproval covers loops that reached can_merge with every round
	// in this arm. Censored counts the loops that hadn't, since a mean over
	// the loops that finished flatters whichever arm leaves more work open.
	RoundsToApproval []int `json:"rounds_to_approval,omitempty"`
	Censored         int   `json:"censored_loops"`
	Escalated        int   `json:"escalated_loops,omitempty"`
}

type reviewArmSide struct {
	Rounds        int     `json:"rounds"`
	Verdicts      int     `json:"verdicts"`
	CannotMerge   int     `json:"cannot_merge"`
	Findings      int     `json:"findings"`
	LaterItems    int     `json:"later_items"`
	Real          int     `json:"real"`
	Partial       int     `json:"partial"`
	NotReal       int     `json:"not_real"`
	Unadjudicated int     `json:"unadjudicated"`
	Spawned       int     `json:"reviewers_spawned"`
	PromptBytes   int     `json:"prompt_bytes"`
	Seconds       []int64 `json:"-"`
	// Tokens are the reviewer sessions' usage where the session records
	// cover them, with the coverage beside the total. A token total without
	// its coverage is a number about which harness ran.
	Tokens      tokenTotals `json:"tokens"`
	TokenRounds int         `json:"token_rounds"`
}

type reviewExperimentReport struct {
	Since time.Time   `json:"since"`
	Arms  []reviewArm `json:"arms"`
	// Excluded counts rounds the comparison left out and why: a cap, an
	// ended window, or a caller who named the reviewer. Mixed loops are the
	// ones whose rounds span both arms, which happens when the setting
	// changes mid-loop.
	Excluded map[string]int `json:"excluded,omitempty"`
	Mixed    int            `json:"mixed_loops"`
	Rounds   int            `json:"rounds"`
	// Configured says which settings produced the rounds in the window, so a
	// report over a week that ran two different experiments says so.
	Configured map[string]int `json:"configured,omitempty"`
}

// roundKey joins a request to its verdict. The head is part of it because a
// reset cycle reuses round numbers, and a verdict for a different commit
// isn't this round's verdict however the numbering lines up.
type roundKey struct {
	task  string
	round int
	head  string
}

// summarizeReviewExperiment builds the comparison from journal records and,
// where they're available, the reviewer sessions' token usage.
func summarizeReviewExperiment(recs []journalRecord, since time.Time, sessions tokenSessionRecords) reviewExperimentReport {
	rep := reviewExperimentReport{Since: since, Excluded: map[string]int{}, Configured: map[string]int{}}
	requests := map[roundKey]reviewRoundRecord{}
	requestedAt := map[roundKey]time.Time{}
	var order []roundKey
	verdicts := map[roundKey]reviewVerdictRecord{}
	verdictAt := map[roundKey]time.Time{}
	outcomes := map[roundKey]map[int]string{}
	escalated := map[string]bool{}

	for _, r := range recs {
		if r.Kind != journalReview {
			continue
		}
		switch r.Action {
		case "round_request":
			var rec reviewRoundRecord
			if json.Unmarshal([]byte(r.Text), &rec) != nil || rec.Round == 0 {
				continue
			}
			k := roundKey{r.Task, rec.Round, rec.HeadSHA}
			if _, seen := requests[k]; !seen {
				order = append(order, k)
			}
			requests[k], requestedAt[k] = rec, r.At
		case "round_verdict":
			var rec reviewVerdictRecord
			if json.Unmarshal([]byte(r.Text), &rec) != nil || rec.Round == 0 {
				continue
			}
			k := roundKey{r.Task, rec.Round, rec.HeadSHA}
			verdicts[k], verdictAt[k] = rec, r.At
		case "finding_outcome":
			var rec reviewOutcomeRecord
			if json.Unmarshal([]byte(r.Text), &rec) != nil || rec.Round == 0 {
				continue
			}
			// Outcomes name a round, and the head when the caller knew it.
			// Resolving a headless one against the requests happens below,
			// once they're all read.
			k := roundKey{r.Task, rec.Round, rec.HeadSHA}
			if outcomes[k] == nil {
				outcomes[k] = map[int]string{}
			}
			outcomes[k][rec.Finding] = rec.Outcome
		case "escalated":
			escalated[r.Task] = true
		}
	}
	for k, byFinding := range outcomes {
		if k.head != "" {
			continue
		}
		for _, req := range order {
			if req.task == k.task && req.round == k.round {
				if outcomes[req] == nil {
					outcomes[req] = map[int]string{}
				}
				for f, o := range byFinding {
					outcomes[req][f] = o
				}
			}
		}
		delete(outcomes, k)
	}

	arms := map[string]*reviewArm{
		reviewerModePersistent: {Mode: reviewerModePersistent},
		reviewerModeFresh:      {Mode: reviewerModeFresh},
	}
	loopModes := map[string]map[string]bool{}
	loopRounds := map[string][]roundKey{}
	// unowned loops had a round the comparison left out. Their kept rounds
	// still count, but no arm owns the loop's outcome: a capped loop
	// reaching can_merge on the capped round would otherwise read as a
	// fresh loop that never finished, or one that finished earlier than
	// it did.
	unowned := map[string]bool{}
	for _, k := range order {
		rec := requests[k]
		rep.Rounds++
		rep.Configured[rec.Configured]++
		if rec.Reason != "" {
			// A round that wanted to be fresh and wasn't belongs to neither
			// arm. Counting it as persistent would put the loops that ran
			// longest, which are the ones that spend the cap, in the arm
			// that didn't have to carry them.
			rep.Excluded[rec.Reason]++
			unowned[k.task] = true
			continue
		}
		arm := arms[rec.Mode]
		if arm == nil {
			rep.Excluded["unknown mode "+rec.Mode]++
			unowned[k.task] = true
			continue
		}
		if loopModes[k.task] == nil {
			loopModes[k.task] = map[string]bool{}
		}
		loopModes[k.task][rec.Mode] = true
		loopRounds[k.task] = append(loopRounds[k.task], k)

		side := &arm.Later
		if rec.Round == 1 {
			side = &arm.First
		}
		side.Rounds++
		side.PromptBytes += rec.PromptBytes
		if rec.Spawned {
			side.Spawned++
		}
		v, ok := verdicts[k]
		if !ok {
			continue
		}
		side.Verdicts++
		side.Findings += v.Findings
		side.LaterItems += v.Later
		if v.Verdict == reviewVerdictCannotMerge {
			side.CannotMerge++
		}
		if v.Seconds > 0 {
			side.Seconds = append(side.Seconds, v.Seconds)
		}
		for f := 1; f <= v.Findings; f++ {
			switch outcomes[k][f] {
			case findingReal:
				side.Real++
			case findingPartial:
				side.Partial++
			case findingNotReal:
				side.NotReal++
			default:
				side.Unadjudicated++
			}
		}
		if rec.Reviewer != "" {
			if totals, covered := reviewerTokens(sessions, rec.Reviewer, requestedAt[k], verdictAt[k]); covered {
				side.Tokens.merge(totals)
				side.TokenRounds++
			}
		}
	}

	for task, modes := range loopModes {
		if len(modes) > 1 || unowned[task] {
			rep.Mixed++
			continue
		}
		var mode string
		for m := range modes {
			mode = m
		}
		arm := arms[mode]
		arm.Loops++
		approved := 0
		for _, k := range loopRounds[task] {
			if v, ok := verdicts[k]; ok && v.Verdict == reviewVerdictCanMerge && (approved == 0 || k.round < approved) {
				approved = k.round
			}
		}
		if approved > 0 {
			arm.RoundsToApproval = append(arm.RoundsToApproval, approved)
		} else {
			arm.Censored++
		}
		if escalated[task] {
			arm.Escalated++
		}
	}
	for _, mode := range []string{reviewerModePersistent, reviewerModeFresh} {
		sort.Ints(arms[mode].RoundsToApproval)
		rep.Arms = append(rep.Arms, *arms[mode])
	}
	if len(rep.Excluded) == 0 {
		rep.Excluded = nil
	}
	return rep
}

// reviewerTokens is a reviewer task's model usage between its round's request
// and verdict. The window is what separates rounds of a persistent reviewer,
// whose session carries all of them, from each other. It reports false when
// no session record covers the reviewer, which is the case for harnesses the
// token reader doesn't read.
func reviewerTokens(sessions tokenSessionRecords, reviewer string, from, to time.Time) (tokenTotals, bool) {
	var out tokenTotals
	covered := false
	for _, s := range sessions.Sessions {
		if s.Label != reviewer {
			continue
		}
		for _, c := range s.Calls {
			if c.At.Before(from) || (!to.IsZero() && c.At.After(to)) {
				continue
			}
			covered = true
			out.Input += c.Usage.Input
			out.CacheRead += c.Usage.CacheRead
			out.CacheWrite += c.Usage.CacheWrite
			out.Output += c.Usage.Output
			if c.Side {
				out.SideCalls++
			} else {
				out.Calls++
			}
		}
	}
	return out, covered
}

func meanInts(xs []int) float64 {
	if len(xs) == 0 {
		return 0
	}
	total := 0
	for _, x := range xs {
		total += x
	}
	return float64(total) / float64(len(xs))
}

func medianInt64s(xs []int64) int64 {
	if len(xs) == 0 {
		return 0
	}
	sorted := slices.Clone(xs)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}

func sharePct(n, d int) string {
	if d == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(d))
}

func ratio(n, d int) string {
	if d == 0 {
		return "—"
	}
	return fmt.Sprintf("%.2f", float64(n)/float64(d))
}

func renderReviewArmSide(b *strings.Builder, name string, s reviewArmSide) {
	fmt.Fprintf(b, "  %s: %d round(s), %d verdict(s), %d cannot_merge (%s of verdicts).\n",
		name, s.Rounds, s.Verdicts, s.CannotMerge, sharePct(s.CannotMerge, s.Verdicts))
	if s.Verdicts == 0 {
		return
	}
	fmt.Fprintf(b, "    Findings %s a verdict (%d in all, %d later item(s)). Adjudicated %d: %d real, %d partial, %d not real; %d still unadjudicated.\n",
		ratio(s.Findings, s.Verdicts), s.Findings, s.LaterItems,
		s.Real+s.Partial+s.NotReal, s.Real, s.Partial, s.NotReal, s.Unadjudicated)
	if adjudicated := s.Real + s.Partial + s.NotReal; adjudicated > 0 {
		fmt.Fprintf(b, "    Real findings a verdict %s over the adjudicated ones, counting a partial as half. That rate moves if the unadjudicated findings aren't like the rest.\n",
			fmt.Sprintf("%.2f", (float64(s.Real)+0.5*float64(s.Partial))/float64(s.Verdicts)))
	}
	fmt.Fprintf(b, "    Cost: %d reviewer(s) spawned, %s prompt bytes a round, median %s from request to verdict (elapsed, so it includes waiting for a slot).\n",
		s.Spawned, ratio(s.PromptBytes, max(1, s.Rounds)), (time.Duration(medianInt64s(s.Seconds)) * time.Second).Round(time.Minute))
	if s.TokenRounds > 0 {
		fmt.Fprintf(b, "    Tokens over %d/%d verdicted round(s) the session records cover: %s a round (%s fresh input, %s cache read, %s output, %s model calls).\n",
			s.TokenRounds, s.Verdicts,
			fmtTokens(float64(s.Tokens.all())/float64(s.TokenRounds)),
			fmtTokens(float64(s.Tokens.Input)/float64(s.TokenRounds)),
			fmtTokens(float64(s.Tokens.CacheRead)/float64(s.TokenRounds)),
			fmtTokens(float64(s.Tokens.Output)/float64(s.TokenRounds)),
			ratio(s.Tokens.Calls+s.Tokens.SideCalls, s.TokenRounds))
	} else {
		b.WriteString("    Tokens: no session record covers these reviewers, so cost here is spawns, prompt size and elapsed time only.\n")
	}
}

func renderReviewExperiment(b *strings.Builder, rep reviewExperimentReport) {
	fmt.Fprintf(b, "Reviewer experiment since %s: %d round(s) journaled", rep.Since.Format("2006-01-02 15:04"), rep.Rounds)
	if len(rep.Configured) > 0 {
		var parts []string
		for _, k := range slices.Sorted(func(yield func(string) bool) {
			for k := range rep.Configured {
				if !yield(k) {
					return
				}
			}
		}) {
			parts = append(parts, fmt.Sprintf("%s %d", k, rep.Configured[k]))
		}
		fmt.Fprintf(b, " under reviewer_mode %s", strings.Join(parts, ", "))
	}
	b.WriteString(".\n")
	if rep.Rounds == 0 {
		b.WriteString("Nothing journaled yet. Rounds are recorded from the first review request after this shipped, in every mode, so the persistent arm fills in whether or not the experiment is switched on.\n")
		return
	}
	for _, arm := range rep.Arms {
		fmt.Fprintf(b, "\n%s: %d loop(s)", arm.Mode, arm.Loops)
		if len(arm.RoundsToApproval) > 0 {
			fmt.Fprintf(b, ", %.2f rounds to can_merge over the %d that got there, %d still open or escalated",
				math.Round(meanInts(arm.RoundsToApproval)*100)/100, len(arm.RoundsToApproval), arm.Censored)
		} else {
			fmt.Fprintf(b, ", none at can_merge yet, %d open or escalated", arm.Censored)
		}
		if arm.Escalated > 0 {
			fmt.Fprintf(b, " (%d escalated)", arm.Escalated)
		}
		b.WriteString(".\n")
		renderReviewArmSide(b, "Round 2 and later, where the modes differ", arm.Later)
		renderReviewArmSide(b, "Round 1, where they don't", arm.First)
	}
	if rep.Mixed > 0 {
		fmt.Fprintf(b, "\n%d loop(s) no arm owns: they span both arms, which happens when the setting changes mid-loop, or a round was left out below. Their kept rounds count above and their rounds-to-approval doesn't.\n", rep.Mixed)
	}
	for _, reason := range slices.Sorted(func(yield func(string) bool) {
		for k := range rep.Excluded {
			if !yield(k) {
				return
			}
		}
	}) {
		fmt.Fprintf(b, "%d round(s) left out: %s.\n", rep.Excluded[reason], reason)
	}
	b.WriteString("\nRead this as a comparison of the work each arm happened to get, not as a verdict on its own. docs/reviewer-experiment.md has the decision rule that was written before the data, and the write-up it asks for.\n")
}
