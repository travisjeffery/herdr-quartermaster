package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The coordination section of `quartermaster desk metrics`: whether
// sideways delivery (the sibling digest and the worker verb,
// siblingdigest.go) is being used, and the figures it would move if it
// helped. Everything comes from records Quartermaster already keeps —
// typed messages, tasks, review loops, and the worker session records the
// tokens section reads — so there is no second counter to drift from the
// thing it counts.
//
// What to compare, and against what, lives in docs/configuration.md. The
// one baseline worth remembering here: when the digest was built, four of
// 105 typed messages had ever come from a worker.

type coordinationRecords struct {
	Messages []messageRecord
	Tasks    []Task
	Reviews  []ReviewLoopState
	Err      error
}

func loadCoordinationRecords(since time.Time) *coordinationRecords {
	recs := &coordinationRecords{}
	fail := func(what string, err error) *coordinationRecords {
		recs.Err = fmt.Errorf("%s: %w", what, err)
		return recs
	}
	var err error
	if recs.Messages, err = listMessages(); err != nil {
		return fail("messages", err)
	}
	open, err := Tasks{readonly: true}.NonClosed()
	if err != nil {
		return fail("tasks", err)
	}
	// Closed a lookback early, so a session that started in the window on
	// a task since closed still finds its task.
	closed, err := Tasks{readonly: true}.list("--status", StatusClosed,
		"--closed-after", since.Add(-deskMetricsLookback).UTC().Format(time.RFC3339))
	if err != nil {
		return fail("closed tasks", err)
	}
	seen := map[string]bool{}
	for _, b := range append(open, closed...) {
		if !seen[b.ID] {
			seen[b.ID] = true
			recs.Tasks = append(recs.Tasks, b)
		}
	}
	if recs.Reviews, err = listReviewLoops(); err != nil {
		return fail("review loops", err)
	}
	return recs
}

type coordinationMetrics struct {
	Unavailable bool   `json:"unavailable,omitempty"`
	Error       string `json:"error,omitempty"`
	// Messages created in the window, and digests delivered in it (a
	// digest delivered now may have been queued before the window, so
	// the two are counted on their own stamps).
	WorkerMessages          int            `json:"worker_messages"`
	WorkerMessagesDelivered int            `json:"worker_messages_delivered"`
	DigestsQueued           int            `json:"digests_queued"`
	DigestsDelivered        int            `json:"digests_delivered"`
	DigestStates            map[string]int `json:"digest_states,omitempty"`
	// Plan broadcasts (broadcast.go): corrections sent in the window,
	// the broadcast-and-worker pairs delivered in it, and how many of
	// those reached a worker who wasn't on the plan when the correction
	// was sent. The last figure is the one the flow exists for, so it
	// isn't folded into the second. BroadcastsCurrent is what's still
	// current at the end of the window, whatever its age.
	BroadcastsSent                int `json:"broadcasts_sent"`
	BroadcastDeliveries           int `json:"broadcast_deliveries"`
	BroadcastLateJoinerDeliveries int `json:"broadcast_late_joiner_deliveries"`
	BroadcastsWaiting             int `json:"broadcast_copies_waiting"`
	BroadcastsCurrent             int `json:"broadcasts_current"`
	// Worker questions (question.go), as a cohort: the questions asked
	// in the window, and where those questions stand now. Counting
	// outcomes on their own stamps would put a question asked before the
	// window in the numerator and out of the denominator, and the figure
	// worth reading is what share of questions get an answer at all.
	// TimeToAnswerMinutes covers the answers that arrived in time.
	QuestionsAsked      int      `json:"questions_asked"`
	QuestionsAnswered   int      `json:"questions_answered"`
	QuestionsDefaulted  int      `json:"questions_defaulted"`
	QuestionsLate       int      `json:"questions_answered_late"`
	QuestionsOpen       int      `json:"questions_still_open"`
	TimeToAnswerMinutes deskDist `json:"time_to_answer_minutes"`
	// Interface negotiations (negotiation.go), as a cohort like questions:
	// proposed in the window, and where those stand now. NegotiationRounds
	// is rounds used by the ones that ended, so a flow that always needs
	// both rounds reads differently from one that mostly agrees at once.
	NegotiationsProposed  int      `json:"negotiations_proposed"`
	NegotiationsAgreed    int      `json:"negotiations_agreed"`
	NegotiationsDefaulted int      `json:"negotiations_defaulted"`
	NegotiationsEscalated int      `json:"negotiations_escalated"`
	NegotiationsOpen      int      `json:"negotiations_still_open"`
	NegotiationRounds     deskDist `json:"negotiation_rounds_used"`
	// File claims (claim.go), as a cohort. ClaimsGranted is the share
	// nobody had to be asked about, which is the figure that says whether
	// checking leases and worktrees first is worth it; ClaimsBoundaries
	// counts releases against a file the owner's task text named.
	ClaimsMade         int      `json:"claims_made"`
	ClaimsGranted      int      `json:"claims_granted_unowned"`
	ClaimsReleased     int      `json:"claims_released"`
	ClaimsKept         int      `json:"claims_kept"`
	ClaimsExpired      int      `json:"claims_expired"`
	ClaimsOpen         int      `json:"claims_still_open"`
	ClaimsBoundaries   int      `json:"claims_released_against_task_text"`
	ClaimAnswerMinutes deskDist `json:"claim_time_to_answer_minutes"`
	// Partial-work handoffs (workhandoff.go), as a cohort. Expired counts
	// the ones that reached the coordinator unclaimed, including any that
	// were picked up afterwards, so it doesn't shrink when somebody
	// finally takes the work. Plan handoffs are their own figure because
	// they're the case where the receiving task didn't exist yet.
	HandoffsMade       int      `json:"handoffs_made"`
	HandoffsPlan       int      `json:"handoffs_left_on_a_plan"`
	HandoffsPickedUp   int      `json:"handoffs_picked_up"`
	HandoffsExpired    int      `json:"handoffs_expired_to_coordinator"`
	HandoffsOpen       int      `json:"handoffs_still_open"`
	HandoffPickupHours deskDist `json:"handoff_time_to_pickup_hours"`
	// FirstEdit covers fresh worker sessions on parallel tasks that
	// started in the window; see firstEditMetrics.
	FirstEdit *firstEditMetrics `json:"first_edit,omitempty"`
	// Review rounds requested in the window, and rounds per task for the
	// tasks that had one.
	ReviewRounds       int      `json:"review_rounds"`
	ReviewRoundsByTask deskDist `json:"review_rounds_by_task"`
	// Reviewer questions (reviewquestion.go), as a cohort, and the same
	// rounds-a-task figure split by whether a reviewer asked in the window.
	// The split is descriptive and nothing more: a reviewer asks when
	// something looks deliberate, which already says the diff was harder to
	// read, so the two groups weren't the same work to begin with. Reading
	// the difference as the flow's effect would be the easiest mistake
	// available here, and the rendered line says so.
	ReviewQuestionsAsked     int      `json:"review_questions_asked"`
	ReviewQuestionsAnswered  int      `json:"review_questions_answered"`
	ReviewQuestionsDefaulted int      `json:"review_questions_defaulted"`
	ReviewQuestionsLate      int      `json:"review_questions_answered_late"`
	ReviewQuestionsOpen      int      `json:"review_questions_still_open"`
	ReviewAnswerMinutes      deskDist `json:"review_question_time_to_answer_minutes"`
	ReviewRoundsAsked        deskDist `json:"review_rounds_by_task_reviewer_asked"`
	ReviewRoundsNotAsked     deskDist `json:"review_rounds_by_task_reviewer_did_not_ask"`
	// Closures in the window, and the ones whose reason says the work
	// duplicated or was superseded by another task. Nothing records a
	// closure kind, so the second figure is derived from the reason's
	// words and only catches the closures that said so plainly.
	Closures            int `json:"closures"`
	DuplicateSuperseded int `json:"duplicate_or_superseded_closures_derived"`
}

// firstEditMetrics is how much a fresh worker session on a parallel task
// spent before it changed anything. Parallel means the task has a parent,
// a blocks/related edge, or a task depending on it — the tasks a digest
// can reach. Sessions with calls before the read window are left out, as
// are Codex sessions (the tokens section doesn't read them) and sessions
// whose task can't be named. An edit is an edit/write tool call, so work
// done through a shell command doesn't count as one.
type firstEditMetrics struct {
	Sessions    int      `json:"sessions"`
	WithoutEdit int      `json:"sessions_without_edit"`
	Tokens      deskDist `json:"tokens_to_first_edit"`
	ToolCalls   deskDist `json:"tool_calls_to_first_edit"`
	ModelCalls  deskDist `json:"model_calls_to_first_edit"`
}

var editToolNames = map[string]bool{
	"edit": true, "write": true,
	"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true,
}

// duplicateClosureRE catches a close reason that says plainly the work
// was duplicated or superseded. It stays narrow on purpose: a reason
// that merely mentions another task isn't evidence.
var duplicateClosureRE = regexp.MustCompile(`(?i)\b(duplicate of|duplicated by|superseded by|superseded:|already (done|landed|merged|implemented|fixed) (by|in|on)|same (work|change) as|no longer needed because)\b`)

func computeCoordinationMetrics(r coordinationRecords, sessions *tokenSessionRecords, since, now time.Time) *coordinationMetrics {
	out := &coordinationMetrics{}
	if r.Err != nil {
		out.Unavailable, out.Error = true, r.Err.Error()
		return out
	}
	in := func(t time.Time) bool { return !t.IsZero() && !t.Before(since) && !t.After(now) }
	states := map[string]int{}
	var answerMinutes, negotiationRounds, claimMinutes, pickupHours, reviewAnswerMinutes []float64
	askedLoops := map[string]bool{}
	for _, m := range r.Messages {
		worker := m.Kind == messageKindWorkerTell || (m.From != nil && m.From.Kind == qmpKindWorker)
		switch {
		case m.Kind == messageKindSiblingDigest:
			if in(m.CreatedAt) {
				out.DigestsQueued++
				states[m.State]++
			}
			if m.DeliveredAt != nil && in(*m.DeliveredAt) {
				out.DigestsDelivered++
			}
		case m.Kind == messageKindPlanBroadcast:
			if in(m.CreatedAt) {
				out.BroadcastsSent++
			}
			if broadcastCurrent(m, now) {
				out.BroadcastsCurrent++
			}
		case m.Kind == messageKindBroadcastDelivery:
			// Pairs, not copies: one copy coalesces every correction a
			// worker hadn't seen, and counting copies would make the
			// coalescing look like the broadcasts went unread.
			if m.DeliveredAt != nil && in(*m.DeliveredAt) {
				out.BroadcastDeliveries += len(m.Broadcasts)
				out.BroadcastLateJoinerDeliveries += len(m.LateBroadcasts)
			}
			if m.State == messageQueued {
				out.BroadcastsWaiting++
			}
		case m.Kind == messageKindWorkerQuestion:
			if in(m.CreatedAt) {
				out.QuestionsAsked++
				switch m.State {
				case messageAnswered:
					out.QuestionsAnswered++
					if m.AnsweredAt != nil {
						answerMinutes = append(answerMinutes, m.AnsweredAt.Sub(m.CreatedAt).Minutes())
					}
				case messageDefaulted:
					out.QuestionsDefaulted++
					if m.LateAnswerID != "" {
						out.QuestionsLate++
					}
				default:
					out.QuestionsOpen++
				}
			}
		case m.Kind == messageKindInterfaceNegotiation:
			if in(m.CreatedAt) {
				out.NegotiationsProposed++
				switch m.State {
				case messageAgreed:
					out.NegotiationsAgreed++
				case messageDefaulted:
					out.NegotiationsDefaulted++
				case messageEscalated:
					out.NegotiationsEscalated++
				default:
					out.NegotiationsOpen++
				}
				if m.State != messageOpen {
					negotiationRounds = append(negotiationRounds, float64(m.Rounds))
				}
			}
		case m.Kind == messageKindFileClaim:
			if in(m.CreatedAt) {
				out.ClaimsMade++
				switch m.State {
				case messageGranted:
					out.ClaimsGranted++
				case messageReleased:
					out.ClaimsReleased++
					if m.Boundary {
						out.ClaimsBoundaries++
					}
				case messageKept:
					out.ClaimsKept++
				case messageExpired:
					out.ClaimsExpired++
				default:
					out.ClaimsOpen++
				}
				// Time to answer covers the owners who answered, not the
				// ticker granting an unowned file in one pass.
				if (m.State == messageReleased || m.State == messageKept) && m.SettledAt != nil {
					claimMinutes = append(claimMinutes, m.SettledAt.Sub(m.CreatedAt).Minutes())
				}
			}
		case m.Kind == messageKindPartialHandoff:
			if in(m.CreatedAt) {
				out.HandoffsMade++
				if m.Plan {
					out.HandoffsPlan++
				}
				if m.ExpiredAt != nil {
					out.HandoffsExpired++
				}
				switch m.State {
				case messagePickedUp:
					out.HandoffsPickedUp++
					if m.SettledAt != nil {
						pickupHours = append(pickupHours, m.SettledAt.Sub(m.CreatedAt).Hours())
					}
				case messageOpen:
					out.HandoffsOpen++
				}
			}
		case m.Kind == messageKindReviewerQuestion:
			if in(m.CreatedAt) {
				out.ReviewQuestionsAsked++
				askedLoops[m.To.Task] = true
				switch m.State {
				case messageAnswered:
					out.ReviewQuestionsAnswered++
					if m.AnsweredAt != nil {
						reviewAnswerMinutes = append(reviewAnswerMinutes, m.AnsweredAt.Sub(m.CreatedAt).Minutes())
					}
				case messageDefaulted:
					out.ReviewQuestionsDefaulted++
					if m.LateAnswerID != "" {
						out.ReviewQuestionsLate++
					}
				default:
					out.ReviewQuestionsOpen++
				}
			}
		case m.Kind == messageKindReviewerDelivery || m.Kind == messageKindReviewerAnswer || m.Kind == messageKindReviewerDefault:
		case m.Kind == messageKindWorkHandoffDelivery || m.Kind == messageKindWorkHandoffOutcome:
		case m.Kind == messageKindClaimDelivery || m.Kind == messageKindClaimOutcome:
		case m.Kind == messageKindNegotiationDelivery || m.Kind == messageKindNegotiationOutcome:
			// Counted through their negotiation, like a question's copies.
		case m.Kind == messageKindQuestionDelivery || m.Kind == messageKindQuestionAnswer || m.Kind == messageKindQuestionDefault:
			// The copies and outcomes are counted through their question,
			// and an answer from a worker mustn't inflate the worker-sent
			// figure the tell verb is judged by.
		case worker:
			if in(m.CreatedAt) {
				out.WorkerMessages++
			}
			if m.DeliveredAt != nil && in(*m.DeliveredAt) {
				out.WorkerMessagesDelivered++
			}
		}
	}
	if len(states) > 0 {
		out.DigestStates = states
	}
	out.TimeToAnswerMinutes = deskDistOf(answerMinutes)
	out.NegotiationRounds = deskDistOf(negotiationRounds)
	out.ClaimAnswerMinutes = deskDistOf(claimMinutes)
	out.HandoffPickupHours = deskDistOf(pickupHours)
	out.ReviewAnswerMinutes = deskDistOf(reviewAnswerMinutes)

	parallel := parallelTasks(r.Tasks)
	for _, b := range r.Tasks {
		if b.Status == StatusClosed && in(b.ClosedAt) {
			out.Closures++
			if duplicateClosureRE.MatchString(b.CloseReason) {
				out.DuplicateSuperseded++
			}
		}
	}
	var byTask, asked, notAsked []float64
	for _, loop := range r.Reviews {
		n := 0
		for _, round := range loop.Rounds {
			if in(round.RequestedAt) {
				n++
			}
		}
		if n > 0 {
			out.ReviewRounds += n
			byTask = append(byTask, float64(n))
			if askedLoops[loop.Task] {
				asked = append(asked, float64(n))
			} else {
				notAsked = append(notAsked, float64(n))
			}
		}
	}
	out.ReviewRoundsByTask = deskDistOf(byTask)
	out.ReviewRoundsAsked = deskDistOf(asked)
	out.ReviewRoundsNotAsked = deskDistOf(notAsked)

	if sessions != nil {
		fe := &firstEditMetrics{}
		var tokens, tools, models []float64
		for _, s := range sessions.Sessions {
			if s.Role != tokenRoleWorker || s.Truncated || !parallel[s.Label] {
				continue
			}
			calls := slices.Clone(s.Calls)
			slices.SortStableFunc(calls, func(a, b tokenCall) int { return a.At.Compare(b.At) })
			var main []tokenCall
			for _, c := range calls {
				if !c.Side {
					main = append(main, c)
				}
			}
			if len(main) == 0 || !in(main[0].At) {
				continue
			}
			var spent int64
			toolN, edited := 0, false
			for i, c := range main {
				if c.At.After(now) {
					break
				}
				spent += c.Usage.Input + c.Usage.CacheRead + c.Usage.CacheWrite + c.Usage.Output
				for _, tool := range c.Tools {
					toolN++
					if editToolNames[tool] {
						edited = true
						break
					}
				}
				if edited {
					tokens = append(tokens, float64(spent))
					tools = append(tools, float64(toolN))
					models = append(models, float64(i+1))
					break
				}
			}
			if !edited {
				fe.WithoutEdit++
			}
		}
		fe.Sessions = len(tokens)
		fe.Tokens, fe.ToolCalls, fe.ModelCalls = deskDistOf(tokens), deskDistOf(tools), deskDistOf(models)
		out.FirstEdit = fe
	}
	return out
}

// parallelTasks names the tasks a digest can reach: a parent, or a
// blocks/related edge either way. Children alone don't make a task
// parallel, matching what the digest itself relates.
func parallelTasks(tasks []Task) map[string]bool {
	out := map[string]bool{}
	for _, b := range tasks {
		if len(b.parentIDs()) > 0 {
			out[b.ID] = true
		}
		for _, d := range b.Dependencies {
			if d.Type == "blocks" || d.Type == "related" {
				out[b.ID], out[d.DependsOn] = true, true
			}
		}
	}
	return out
}

func renderCoordinationMetrics(b *strings.Builder, c coordinationMetrics, since string) {
	if c.Unavailable {
		fmt.Fprintf(b, "Coordination: unavailable (%s).\n", c.Error)
		return
	}
	fmt.Fprintf(b, "Coordination since %s: %d sibling %s delivered (%d queued", since,
		c.DigestsDelivered, plural(c.DigestsDelivered, "digest"), c.DigestsQueued)
	if len(c.DigestStates) > 0 {
		fmt.Fprintf(b, ": %s", fmtDeskCounts(c.DigestStates))
	}
	fmt.Fprintf(b, "); %d worker-sent %s (%d delivered; the baseline before the verb was four, ever).\n",
		c.WorkerMessages, plural(c.WorkerMessages, "message"), c.WorkerMessagesDelivered)
	if c.BroadcastsSent > 0 || c.BroadcastDeliveries > 0 || c.BroadcastsCurrent > 0 {
		fmt.Fprintf(b, "  Plan broadcasts: %d sent, delivered to workers %d %s, of which %d reached a late joiner in its brief or after its task joined the plan (%d still current, %d %s waiting for a worker to come to rest).\n",
			c.BroadcastsSent, c.BroadcastDeliveries, plural(c.BroadcastDeliveries, "time"),
			c.BroadcastLateJoinerDeliveries, c.BroadcastsCurrent, c.BroadcastsWaiting, plural(c.BroadcastsWaiting, "copy"))
	}
	if c.QuestionsAsked > 0 {
		fmt.Fprintf(b, "  Worker questions: %d asked, %d answered, %d took the asker's stated default (%d of those had a late answer delivered afterwards), %d still open",
			c.QuestionsAsked, c.QuestionsAnswered, c.QuestionsDefaulted, c.QuestionsLate, c.QuestionsOpen)
		if c.TimeToAnswerMinutes.N > 0 {
			fmt.Fprintf(b, "; time to answer p50 %.0fm, p90 %.0fm, max %.0fm",
				c.TimeToAnswerMinutes.P50, c.TimeToAnswerMinutes.P90, c.TimeToAnswerMinutes.Max)
		}
		b.WriteString(". A default isn't a failure by itself — it's the outcome the asker chose — but a high share of them says recipients can't be reached inside the deadline.\n")
	}
	if c.NegotiationsProposed > 0 {
		fmt.Fprintf(b, "  Interface negotiations: %d proposed, %d agreed, %d took the stated default unanswered, %d escalated to the coordinator, %d still open",
			c.NegotiationsProposed, c.NegotiationsAgreed, c.NegotiationsDefaulted, c.NegotiationsEscalated, c.NegotiationsOpen)
		if c.NegotiationRounds.N > 0 {
			fmt.Fprintf(b, "; rounds used p50 %.0f, max %.0f of 2", c.NegotiationRounds.P50, c.NegotiationRounds.Max)
		}
		b.WriteString(". Escalations aren't the cap failing — they're the cap working — but a high share of them says the plan split an interface nobody should have had to negotiate.\n")
	}
	if c.ClaimsMade > 0 {
		fmt.Fprintf(b, "  File claims: %d made, %d granted because nobody owned the file, %d released by the owner (%d of those against a file its task text named), %d kept with a reason, %d expired unanswered, %d still open",
			c.ClaimsMade, c.ClaimsGranted, c.ClaimsReleased, c.ClaimsBoundaries, c.ClaimsKept, c.ClaimsExpired, c.ClaimsOpen)
		if c.ClaimAnswerMinutes.N > 0 {
			fmt.Fprintf(b, "; time to answer p50 %.0fm, p90 %.0fm, max %.0fm", c.ClaimAnswerMinutes.P50, c.ClaimAnswerMinutes.P90, c.ClaimAnswerMinutes.Max)
		}
		b.WriteString(". Expired claims are the ones that cost: the claimant still doesn't have the file and the coordinator has to reassign it.\n")
	}
	if c.HandoffsMade > 0 {
		fmt.Fprintf(b, "  Partial-work handoffs: %d made (%d left on a plan for whoever picked them up), %d picked up, %d reached the coordinator unclaimed, %d still open",
			c.HandoffsMade, c.HandoffsPlan, c.HandoffsPickedUp, c.HandoffsExpired, c.HandoffsOpen)
		if c.HandoffPickupHours.N > 0 {
			fmt.Fprintf(b, "; time to pickup p50 %.1fh, p90 %.1fh, max %.1fh", c.HandoffPickupHours.P50, c.HandoffPickupHours.P90, c.HandoffPickupHours.Max)
		}
		b.WriteString(". Unclaimed handoffs are the ones that cost: the work has no owner, and the risk isn't delay, it's somebody doing it again from scratch.\n")
	}
	if fe := c.FirstEdit; fe != nil {
		if fe.Sessions == 0 {
			fmt.Fprintf(b, "  First edit on parallel tasks: no fresh worker session edited (%d started and didn't).\n", fe.WithoutEdit)
		} else {
			fmt.Fprintf(b, "  First edit on parallel tasks: %d fresh %s, tokens p50 %s, p90 %s; tool calls p50 %.0f, p90 %.0f; model calls p50 %.0f (%d started and didn't edit; shell edits don't count).\n",
				fe.Sessions, plural(fe.Sessions, "session"), fmtTokenCount(fe.Tokens.P50), fmtTokenCount(fe.Tokens.P90),
				fe.ToolCalls.P50, fe.ToolCalls.P90, fe.ModelCalls.P50, fe.WithoutEdit)
		}
	}
	if c.ReviewRoundsByTask.N > 0 {
		fmt.Fprintf(b, "  Review rounds: %d across %d %s, p50 %.0f a task, p90 %.0f, max %.0f.\n",
			c.ReviewRounds, c.ReviewRoundsByTask.N, plural(c.ReviewRoundsByTask.N, "task"),
			c.ReviewRoundsByTask.P50, c.ReviewRoundsByTask.P90, c.ReviewRoundsByTask.Max)
	} else {
		b.WriteString("  Review rounds: none requested.\n")
	}
	if c.ReviewQuestionsAsked > 0 {
		fmt.Fprintf(b, "  Reviewer questions: %d asked, %d answered, %d took the reviewer's default (%d of those had a late answer afterwards), %d still open",
			c.ReviewQuestionsAsked, c.ReviewQuestionsAnswered, c.ReviewQuestionsDefaulted, c.ReviewQuestionsLate, c.ReviewQuestionsOpen)
		if c.ReviewAnswerMinutes.N > 0 {
			fmt.Fprintf(b, "; time to answer p50 %.0fm, p90 %.0fm, max %.0fm", c.ReviewAnswerMinutes.P50, c.ReviewAnswerMinutes.P90, c.ReviewAnswerMinutes.Max)
		}
		b.WriteString(".\n")
		if c.ReviewRoundsAsked.N > 0 {
			fmt.Fprintf(b, "  Rounds a task where a reviewer asked: p50 %.1f, max %.0f across %d %s; where nobody asked: p50 %.1f, max %.0f across %d. Don't read that difference as the flow working or failing — a reviewer asks when something looks deliberate, which already means the diff was harder to read, so these weren't the same work to begin with. The honest comparison is rounds a task overall, fortnight either side, on similar work.\n",
				c.ReviewRoundsAsked.P50, c.ReviewRoundsAsked.Max, c.ReviewRoundsAsked.N, plural(c.ReviewRoundsAsked.N, "task"),
				c.ReviewRoundsNotAsked.P50, c.ReviewRoundsNotAsked.Max, c.ReviewRoundsNotAsked.N)
		}
	}
	fmt.Fprintf(b, "  Closures: %d, of which %d said plainly the work duplicated or was superseded (derived from the close reason; nothing records a closure kind).\n",
		c.Closures, c.DuplicateSuperseded)
}
