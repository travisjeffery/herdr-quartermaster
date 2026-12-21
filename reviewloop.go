package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Implementer <-> skeptical reviewer ping-pong loop.
//
// Each implementer task's review loop state persists atomically in
// <state>/review-loops/<task>.json (mode 0600 inside a 0700 directory) and is
// mirrored to structured task notes (REVIEW REQUEST / REVIEW VERDICT / REVIEW
// FEEDBACK / REVIEW ESCALATED) and journal.jsonl.
//
// Guarantees:
//   - Head-SHA deduplication: the same 40-char commit SHA is never reviewed
//     twice within an active cycle (whether pending, already passed, or
//     awaiting fixes after cannot_merge).
//   - Routine PR automated-gate awareness: automatic triggering for
//     review:required tasks avoids stacking a redundant intermediate reviewer
//     on routine non-security_paths open PRs already covered by an automated
//     PR review gate (check, bot review, or current-head approval), while
//     always escalating diffs matching [review] security_paths and always
//     honoring active changes_requested follow-ups and explicit requests.
//   - Optional round cap: uncapped by default (max_rounds = 0). When an
//     explicit positive cap is configured via [review] max_rounds or
//     --max-rounds N, reaching max_rounds on a cannot_merge verdict escalates
//     cleanly to needs_me with a structured QUESTION/OPTIONS note instead
//     of spinning forever. Automated callers cannot raise, uncap, or reset an
//     active positive cap.
//   - Worktree-free reviewer integration: a companion role:reviewer task runs
//     without creating a git worktree and routes structured blocking findings
//     back to the implementer via quartermaster tell.

const (
	reviewLoopSchemaVersion = 1
	defaultReviewMaxRounds  = 0

	reviewVerdictCanMerge    = "can_merge"
	reviewVerdictCannotMerge = "cannot_merge"

	reviewStatePending   = "pending"
	reviewStateApproved  = "can_merge"
	reviewStateChanges   = "changes_requested"
	reviewStateEscalated = "escalated"

	reviewHeaderPrefix = "[" + toolName + ": automated, not the user]"

	// inboxReviewOrphaned is the inbox condition of a review_needed item for
	// a pending round whose reviewer closed without a verdict; its key is
	// reviewOrphanKey(head, reviewer).
	inboxReviewOrphaned = "review_orphaned"
)

// reviewRoundCapReached reports whether an explicit positive round cap is in
// effect and has been reached. MaxRounds <= 0 means uncapped.
func reviewRoundCapReached(currentRound, maxRounds int) bool {
	return maxRounds > 0 && currentRound >= maxRounds
}

// formatReviewRound formats a review round as "round/max" when a positive cap
// is set, or "round" when uncapped (maxRounds <= 0).
func formatReviewRound(round, maxRounds int) string {
	if maxRounds > 0 {
		return fmt.Sprintf("%d/%d", round, maxRounds)
	}
	return strconv.Itoa(round)
}

var errReviewLoop = errors.New("review loop")

// ReviewFinding is one concrete blocking defect reported by a skeptical reviewer.
type ReviewFinding struct {
	File        string `json:"file,omitempty"`
	Line        int    `json:"line,omitempty"`
	Summary     string `json:"summary"`
	Consequence string `json:"consequence,omitempty"`
}

func (f ReviewFinding) String() string {
	loc := ""
	switch {
	case f.File != "" && f.Line > 0:
		loc = fmt.Sprintf("%s:%d: ", f.File, f.Line)
	case f.File != "":
		loc = f.File + ": "
	}
	s := loc + strings.TrimSpace(f.Summary)
	if c := strings.TrimSpace(f.Consequence); c != "" {
		s += " — " + c
	}
	return s
}

// ReviewRound records one bounded review pass against a single head commit SHA.
type ReviewRound struct {
	Round                int             `json:"round"`
	HeadSHA              string          `json:"head_sha"`
	PRURL                string          `json:"pr_url,omitempty"`
	Reviewer             string          `json:"reviewer_bead,omitempty"` // compat: phase B (#434)
	ReviewerRole         string          `json:"reviewer_role,omitempty"`
	MatchedSecurityPaths []string        `json:"matched_security_paths,omitempty"`
	RequestedAt          time.Time       `json:"requested_at"`
	RequestedBy          string          `json:"requested_by,omitempty"`
	Verdict              string          `json:"verdict,omitempty"`
	Summary              string          `json:"summary,omitempty"`
	Findings             []ReviewFinding `json:"findings,omitempty"`
	Later                []string        `json:"later,omitempty"`
	VerdictAt            time.Time       `json:"verdict_at,omitzero"`
	VerdictBy            string          `json:"verdict_by,omitempty"`
	RoutedAt             time.Time       `json:"routed_at,omitzero"`
	RouteResult          string          `json:"route_result,omitempty"`
}

// ReviewLoopState is the durable ping-pong state for one implementer task.
type ReviewLoopState struct {
	Version             int           `json:"version"`
	Task                string        `json:"bead"`                    // compat: phase B (#434)
	ReviewerTask        string        `json:"reviewer_bead,omitempty"` // compat: phase B (#434)
	ReviewerRole        string        `json:"reviewer_role,omitempty"`
	ReviewerSpawned     bool          `json:"reviewer_spawned,omitempty"`
	SpawnedReviewers    []string      `json:"spawned_reviewers,omitempty"`
	PendingResolveTasks []string      `json:"pending_resolve_beads,omitempty"` // compat: phase B (#434)
	MaxRounds           int           `json:"max_rounds"`
	State               string        `json:"state"`
	CurrentRound        int           `json:"current_round"`
	LastHeadSHA         string        `json:"last_head_sha,omitempty"`
	PassedHeadSHA       string        `json:"passed_head_sha,omitempty"`
	NotifiedHeadSHA     string        `json:"notified_head_sha,omitempty"`
	SkippedHeadSHA      string        `json:"skipped_head_sha,omitempty"`
	SkippedGate         string        `json:"skipped_gate,omitempty"`
	EscalatedAt         time.Time     `json:"escalated_at,omitzero"`
	EscalatedWhy        string        `json:"escalated_why,omitempty"`
	UpdatedAt           time.Time     `json:"updated_at"`
	Rounds              []ReviewRound `json:"rounds,omitempty"`
}

// activeCycleRounds returns the rounds belonging to the current (post-reset)
// review cycle. Rounds recorded before an operator --reset remain in st.Rounds
// for audit history without blocking a freshly reset cycle.
func activeCycleRounds(st ReviewLoopState) []ReviewRound {
	if st.CurrentRound <= 0 || len(st.Rounds) == 0 {
		return nil
	}
	if st.CurrentRound >= len(st.Rounds) {
		return st.Rounds
	}
	return st.Rounds[len(st.Rounds)-st.CurrentRound:]
}

// activeCycleVerdictForHead returns the latest round in the active cycle that
// recorded a verdict (can_merge or cannot_merge) for headSHA. Superseded
// verdict-less rounds (Verdict == "") are not treated as pending or reviewed.
func activeCycleVerdictForHead(st ReviewLoopState, headSHA string) (ReviewRound, bool) {
	rounds := activeCycleRounds(st)
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].Verdict != "" && strings.EqualFold(rounds[i].HeadSHA, headSHA) {
			return rounds[i], true
		}
	}
	return ReviewRound{}, false
}

// pendingReviewRound returns the round the loop is waiting on and the reviewer
// task it was handed to, when the loop is pending a verdict.
func pendingReviewRound(st ReviewLoopState) (ReviewRound, string, bool) {
	if st.State != reviewStatePending || len(st.Rounds) == 0 {
		return ReviewRound{}, "", false
	}
	r := st.Rounds[len(st.Rounds)-1]
	if r.Verdict != "" || r.HeadSHA != st.LastHeadSHA {
		return ReviewRound{}, "", false
	}
	rev := r.Reviewer
	if rev == "" {
		rev = st.ReviewerTask
	}
	return r, rev, true
}

// taskGone reports whether task id is closed or no longer exists. A failed
// lookup is not evidence either way.
func taskGone(show func(string) (Task, error), id string) (string, bool) {
	if id == "" || show == nil {
		return "", false
	}
	rb, err := show(id)
	switch {
	case err != nil && errors.Is(err, errTaskNotFound):
		return "no longer exists", true
	case err != nil:
		return "", false
	case rb.Status == StatusClosed:
		return "closed", true
	}
	return "", false
}

// reviewOrphanKey identifies one orphaned pending round: the head it reviews
// and the reviewer that will not deliver its verdict.
func reviewOrphanKey(headSHA, reviewer string) string {
	return headSHA + "/" + reviewer
}

// reviewWorkerRunning reports whether a worker phase or agent status means
// the worker is still in a turn (or waiting inside one), so a prompt queued
// to it may yet be delivered.
func reviewWorkerRunning(status string) bool {
	switch status {
	case "", "idle", "done", "stopping", "stopped", "failed", "not running":
		return false
	}
	return true
}

// pendingReviewerProblem explains why the pending round's reviewer cannot be
// expected to record its verdict, or "" when nothing is known to be wrong.
// orphaned is true when nobody will deliver the round without intervention.
func pendingReviewerProblem(env reviewLoopEnv, st ReviewLoopState) (problem string, orphaned bool) {
	r, rev, ok := pendingReviewRound(st)
	if !ok || rev == "" {
		return "", false
	}
	// A loop whose implementer closed is history, not a stuck merge: the
	// request path refuses a closed task, and the store keeps plenty of
	// these. Flagging them would bury the one round that is actually stuck.
	if _, gone := taskGone(env.show, st.Task); gone {
		return "", false
	}
	roundStr := formatReviewRound(r.Round, st.MaxRounds)
	var worker string
	if env.reviewerWorker != nil {
		worker = env.reviewerWorker(rev)
	}
	if why, gone := taskGone(env.show, rev); gone {
		if reviewWorkerRunning(worker) {
			return fmt.Sprintf("reviewer %s %s before recording round %s; its worker is still %s and may yet deliver it", rev, why, roundStr, worker), false
		}
		return fmt.Sprintf("reviewer %s %s without a verdict for round %s; run `%s review request %s --head %s --spawn` to hand it to a fresh reviewer",
			rev, why, roundStr, toolName, st.Task, r.HeadSHA), true
	}
	switch worker {
	case "stopped", "failed", "not running":
		return fmt.Sprintf("reviewer %s is open but its worker is %s, so round %s is not being reviewed; resume it and re-send the round, or close it and rerun `%s review request %s --head %s --spawn`",
			rev, worker, roundStr, toolName, st.Task, r.HeadSHA), true
	}
	return "", false
}

func reviewLoopHasActiveVerdict(st ReviewLoopState, headSHA string) bool {
	_, ok := activeCycleVerdictForHead(st, headSHA)
	return ok
}

// resolveOpenPRReviewHead returns the open PR head SHA eligible for automatic
// review-loop triggering. Draft PRs defer auto-review while their worker is
// still actively running so half-finished pushes do not spawn redundant passes.
func resolveOpenPRReviewHead(th Thread) (string, bool) {
	if th.PR == nil || th.PR.State != "OPEN" {
		return "", false
	}
	sha := strings.ToLower(strings.TrimSpace(th.PR.HeadSHA))
	if !fullSHA.MatchString(sha) {
		return "", false
	}
	if th.PR.IsDraft && th.Agent != nil && !agentReady(th.Agent) {
		return "", false
	}
	return sha, true
}

func tokenizeCheckText(s string) []string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return nil
	}
	return strings.FieldsFunc(s, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
}

var nonCodeReviewTokens = map[string]bool{
	"dependency": true, "dependencies": true, "dep": true, "deps": true,
	"license": true, "licenses": true, "licensing": true, "legal": true,
	"compliance": true, "sbom": true, "sca": true, "cve": true,
	"vulnerability": true, "vulnerabilities": true, "billing": true, "cost": true, "budget": true,
	"assign": true, "assigned": true, "assignment": true, "assigner": true,
	"requested": true, "requester": true,
	"require": true, "required": true, "requires": true, "requirement": true, "requirements": true,
	"enforce": true, "enforced": true, "enforcement": true, "policy": true,
	"approval": true, "approvals": true, "approve": true, "approved": true, "approver": true, "approvers": true,
	"codeowner": true, "codeowners": true, "owner": true, "owners": true, "maintainer": true, "maintainers": true,
	"human": true, "manual": true, "peer": true, "quorum": true,
	"needed": true, "missing": true, "await": true, "awaiting": true, "wait": true, "waiting": true,
	"remind": true, "reminder": true, "bump": true, "notify": true, "notifier": true, "notification": true,
	"ping": true, "label": true, "labels": true, "triage": true, "checklist": true,
	"app": true, "apps": true, "env": true, "environment": true, "environments": true,
	"deploy": true, "deployed": true, "deployment": true, "preview": true, "staging": true, "ephemeral": true, "sandbox": true,
	"doc": true, "docs": true, "documentation": true, "copy": true, "design": true, "rfc": true, "adr": true,
	"a11y": true, "accessibility": true, "ux": true, "ui": true, "product": true,
	"release": true, "changelog": true, "version": true, "ticket": true, "issue": true,
	"preflight": true, "precheck": true, "prepare": true, "prep": true, "setup": true, "init": true,
	"filter": true, "detect": true, "eligible": true, "eligibility": true, "should": true, "decide": true,
	"paths": true, "changed": true, "changes": true, "guard": true, "gatekeeper": true,
	"plan": true, "skip": true, "cleanup": true, "teardown": true, "summary": true, "publish": true,
	"post": true, "comment": true, "status": true, "sync": true, "fetch": true,
	"upload": true, "download": true, "artifact": true, "artifacts": true, "cache": true, "checkout": true, "matrix": true,
}

var codeReviewQualifiers = map[string]bool{
	"pr": true, "code": true, "diff": true, "patch": true,
	"automated": true, "auto": true, "bot": true,
	"static": true, "skeptical": true,
}

func tokensHaveNonCodeReviewDisqualifier(tokens []string) bool {
	for i, tok := range tokens {
		if tok == "request" {
			// "pull request review" is valid; "request-review" is a reviewer-request helper.
			if i == 0 || tokens[i-1] != "pull" {
				return true
			}
			continue
		}
		if nonCodeReviewTokens[tok] {
			return true
		}
	}
	return false
}

func tokensHaveCodeReviewSignal(tokens []string) (hasReview bool, hasQualifier bool, bareReviewOnly bool) {
	if len(tokens) == 0 {
		return false, false, false
	}
	nonReview := 0
	for i, tok := range tokens {
		if tok == "review" || tok == "reviewer" {
			hasReview = true
			if i+1 < len(tokens) && tokens[i+1] == "gate" {
				hasQualifier = true
			}
			continue
		}
		nonReview++
		if codeReviewQualifiers[tok] {
			hasQualifier = true
		}
		if tok == "request" && i > 0 && tokens[i-1] == "pull" {
			hasQualifier = true
		}
	}
	return hasReview, hasQualifier, hasReview && nonReview == 0
}

// isAutomatedReviewCheck reports whether c's own check Name or Context denotes
// an automated PR/code review check (rather than a dependency/license/policy/
// reviewer-assignment check, preview environment, or workflow preflight job).
// WorkflowName is used only to disqualify non-code-review workflows (such as
// "Dependency Review") or to qualify an otherwise bare "review"/"reviewer" job
// name inside an explicit code/PR review workflow.
func isAutomatedReviewCheck(c Check) bool {
	wfTokens := tokenizeCheckText(c.WorkflowName)
	if tokensHaveNonCodeReviewDisqualifier(wfTokens) {
		return false
	}
	_, wfQualified, _ := tokensHaveCodeReviewSignal(wfTokens)

	checkLabel := func(raw string) bool {
		tokens := tokenizeCheckText(raw)
		if len(tokens) == 0 || tokensHaveNonCodeReviewDisqualifier(tokens) {
			return false
		}
		hasReview, hasQualifier, bare := tokensHaveCodeReviewSignal(tokens)
		if !hasReview {
			return false
		}
		return hasQualifier || (bare && wfQualified)
	}
	return checkLabel(c.Name) || checkLabel(c.Context)
}

func botReviewOnHead(reviews []Review, headSHA string) string {
	for _, r := range reviews {
		if !r.isBot() || !strings.EqualFold(strings.TrimSpace(r.Commit.OID), headSHA) {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(r.State)) {
		case "APPROVED", "COMMENTED", "CHANGES_REQUESTED":
			who := strings.TrimSpace(r.Author.Login)
			if who == "" {
				who = "bot"
			}
			return "automated PR review from " + who
		}
	}
	return ""
}

// automatedPRReviewGate reports whether th's open PR already has an automated
// PR review gate (or fresh independent current-head approval) covering headSHA.
// When conclusive is true, the gate already reviewed or completed on headSHA;
// when conclusive is false with a non-empty reason, an automated review check
// (or a sibling job in the same review workflow) is still pending on headSHA so
// auto-trigger defers rather than stacking a second reviewer. Multi-job review
// workflows are aggregated across all checks in the workflow so a passing
// preflight or partial job never masks a pending, skipped, or timed-out review
// job. Skipped/cancelled/timed-out/errored review checks do not count as
// coverage so internal review still runs if the gate failed to run.
func automatedPRReviewGate(cfg Config, th Thread, headSHA string) (reason string, conclusive bool) {
	pr := th.PR
	if pr == nil || pr.State != "OPEN" || !strings.EqualFold(strings.TrimSpace(pr.HeadSHA), headSHA) {
		return "", false
	}
	if pr.Gate != nil && strings.EqualFold(pr.Gate.Head, headSHA) &&
		!pr.Gate.MoreReviews && pr.Gate.ReviewProblem == "" &&
		freshApproval(pr.Gate.Reviews, pr.Gate) {
		return "current-head approval present", true
	}
	if why := botReviewOnHead(pr.Reviews, headSHA); why != "" {
		return why, true
	}
	if pr.Gate != nil && strings.EqualFold(pr.Gate.Head, headSHA) {
		if why := botReviewOnHead(pr.Gate.Reviews, headSHA); why != "" {
			return why, true
		}
	}

	workflowPending := map[string]string{}
	for _, c := range pr.Checks {
		if checkIgnored(c, cfg.IgnoreChecks) || !checkPending(c) {
			continue
		}
		if wf := strings.ToLower(strings.TrimSpace(c.WorkflowName)); wf != "" && workflowPending[wf] == "" {
			workflowPending[wf] = c.label()
		}
	}

	type reviewGroup struct {
		pendingLabel     string
		hasIncomplete    bool
		conclusiveLabel  string
		conclusiveResult string
	}
	var groupOrder []string
	groups := map[string]*reviewGroup{}
	for idx, c := range pr.Checks {
		if checkIgnored(c, cfg.IgnoreChecks) || !isAutomatedReviewCheck(c) {
			continue
		}
		wf := strings.ToLower(strings.TrimSpace(c.WorkflowName))
		key := "wf:" + wf
		if wf == "" {
			key = fmt.Sprintf("check:%d", idx)
		}
		g := groups[key]
		if g == nil {
			g = &reviewGroup{}
			groups[key] = g
			groupOrder = append(groupOrder, key)
		}
		if wf != "" {
			if sib := workflowPending[wf]; sib != "" && g.pendingLabel == "" {
				g.pendingLabel = sib
			}
		}
		if checkPending(c) {
			g.pendingLabel = c.label()
			continue
		}
		result := strings.ToUpper(strings.TrimSpace(c.Conclusion))
		if result == "" {
			result = strings.ToUpper(strings.TrimSpace(c.State))
		}
		switch result {
		case "SUCCESS", "FAILURE", "ACTION_REQUIRED":
			if g.conclusiveLabel == "" {
				g.conclusiveLabel = c.label()
				g.conclusiveResult = strings.ToLower(result)
			}
		default:
			g.hasIncomplete = true
		}
	}

	var firstPending string
	var firstConclusive string
	for _, key := range groupOrder {
		g := groups[key]
		if g.pendingLabel != "" {
			if firstPending == "" {
				firstPending = "automated PR review check " + g.pendingLabel + " (pending)"
			}
			continue
		}
		if !g.hasIncomplete && g.conclusiveLabel != "" && firstConclusive == "" {
			firstConclusive = "automated PR review check " + g.conclusiveLabel + " (" + g.conclusiveResult + ")"
		}
	}
	if firstPending != "" {
		return firstPending, false
	}
	if firstConclusive != "" {
		return firstConclusive, true
	}
	return "", false
}

// matchesSecurityPathsForTrigger reports whether headSHA touches any pattern in
// [review] security_paths. When security_paths are configured, any inability to
// inspect changed files fails closed (returns true) so automated PR review
// gates never suppress security_paths escalation.
func matchesSecurityPathsForTrigger(cfg Config, env reviewLoopTriggerEnv, th Thread, headSHA string) bool {
	if len(cfg.Review.SecurityPaths) == 0 {
		return false
	}
	if env.changedFiles == nil {
		return true
	}
	files, err := env.changedFiles(th, headSHA)
	if err != nil {
		return true
	}
	return len(matchedSecurityPaths(cfg.Review.SecurityPaths, files)) > 0
}

func reviewLoopsDir() string { return filepath.Join(stateDir(), "review-loops") }

func reviewLoopPath(id string) (string, error) {
	if !taskName.MatchString(id) {
		return "", fmt.Errorf("%w: invalid task id %q", errReviewLoop, id)
	}
	return filepath.Join(reviewLoopsDir(), id+".json"), nil
}

func lockReviewLoop(id string) (func(), error) {
	if !taskName.MatchString(id) {
		return nil, fmt.Errorf("%w: invalid task id %q", errReviewLoop, id)
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		return rt.acquireAdvisoryLock(context.Background(), "review:"+id, true, fmt.Sprintf("review loop for %s is already updating", id))
	}
	dir := filepath.Join(runDir(), "locks")
	if err := ensurePrivateDir(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "review-"+id+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: review loop for %s is already updating", errBusy, id)
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func loadReviewLoop(id string) (ReviewLoopState, bool, error) {
	if !taskName.MatchString(id) {
		return ReviewLoopState{}, false, fmt.Errorf("%w: invalid task id %q", errReviewLoop, id)
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return ReviewLoopState{}, false, err
	} else if ok {
		sst, found, gerr := rt.reviews.Get(context.Background(), id)
		if gerr != nil || !found {
			return ReviewLoopState{}, false, gerr
		}
		out, cerr := storeConvert[ReviewLoopState](sst)
		if cerr != nil {
			return ReviewLoopState{}, false, cerr
		}
		if out.Version == 0 {
			out.Version = reviewLoopSchemaVersion
		}
		if out.MaxRounds < 0 {
			out.MaxRounds = defaultReviewMaxRounds
		}
		return out, true, nil
	}
	p, err := reviewLoopPath(id)
	if err != nil {
		return ReviewLoopState{}, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return ReviewLoopState{}, false, nil
	}
	if err != nil {
		return ReviewLoopState{}, false, err
	}
	var st ReviewLoopState
	if err := json.Unmarshal(b, &st); err != nil {
		return ReviewLoopState{}, false, fmt.Errorf("%w: parse %s: %v", errReviewLoop, p, err)
	}
	if st.Version == 0 {
		st.Version = reviewLoopSchemaVersion
	}
	if st.MaxRounds < 0 {
		st.MaxRounds = defaultReviewMaxRounds
	}
	return st, true, nil
}

// pgReviewRoundsForSave returns the active-cycle rounds deduplicated by both
// round number and head SHA (keeping the latest entry) so qm_core.review_rounds
// UNIQUE (task_id, round) and UNIQUE (task_id, head_sha) constraints are always
// satisfied. Pre-reset cycle history is preserved in audit journal records and
// append-only task notes.
func pgReviewRoundsForSave(rounds []ReviewRound) []ReviewRound {
	if len(rounds) == 0 {
		return nil
	}
	start := 0
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].Round == 1 {
			start = i
			break
		}
	}
	active := rounds[start:]
	var rev []ReviewRound
	seenRound := map[int]bool{}
	seenHead := map[string]bool{}
	for i := len(active) - 1; i >= 0; i-- {
		r := active[i]
		head := strings.ToLower(strings.TrimSpace(r.HeadSHA))
		if r.Round < 1 || head == "" || seenRound[r.Round] || seenHead[head] {
			continue
		}
		seenRound[r.Round] = true
		seenHead[head] = true
		r.HeadSHA = head
		rev = append(rev, r)
	}
	slices.Reverse(rev)
	return rev
}

func saveReviewLoop(st ReviewLoopState) error {
	if !taskName.MatchString(st.Task) {
		return fmt.Errorf("%w: invalid task id %q", errReviewLoop, st.Task)
	}
	if st.Version == 0 {
		st.Version = reviewLoopSchemaVersion
	}
	if st.MaxRounds < 0 {
		st.MaxRounds = defaultReviewMaxRounds
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		pgState := st
		pgState.Rounds = pgReviewRoundsForSave(st.Rounds)
		sst, cerr := storeConvert[store.ReviewLoopState](pgState)
		if cerr != nil {
			return cerr
		}
		return rt.reviews.Save(context.Background(), sst)
	}
	p, err := reviewLoopPath(st.Task)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func listReviewLoops() ([]ReviewLoopState, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.reviews.List(context.Background())
		if lerr != nil {
			return nil, lerr
		}
		if len(list) == 0 {
			return nil, nil
		}
		return storeConvert[[]ReviewLoopState](list)
	}
	entries, err := os.ReadDir(reviewLoopsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ReviewLoopState
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		st, ok, err := loadReviewLoop(id)
		if err == nil && ok {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Task < out[j].Task })
	return out, nil
}

// reviewLoopContextLine returns a compact single-line summary for quartermaster
// context output, or "" when task id has no recorded review loop.
func reviewLoopContextLine(id string) string {
	st, ok, err := loadReviewLoop(id)
	if err != nil || !ok || st.State == "" {
		return ""
	}
	head := short(st.LastHeadSHA)
	if head == "" {
		head = short(st.PassedHeadSHA)
	}
	s := fmt.Sprintf("round %s %s", formatReviewRound(st.CurrentRound, st.MaxRounds), st.State)
	if head != "" {
		s += " @" + head
	}
	if st.ReviewerTask != "" {
		if st.ReviewerRole != "" && st.ReviewerRole != roleReviewer {
			s += " (reviewer " + st.ReviewerTask + ", role:" + st.ReviewerRole + ")"
		} else {
			s += " (reviewer " + st.ReviewerTask + ")"
		}
	}
	return s
}

func normalizeReviewVerdict(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.ReplaceAll(v, "-", "_")
	v = strings.Join(strings.Fields(v), "_")
	switch v {
	case reviewVerdictCanMerge, "pass", "passed", "ok":
		return reviewVerdictCanMerge, nil
	case reviewVerdictCannotMerge, "fail", "failed", "block", "blocked":
		return reviewVerdictCannotMerge, nil
	default:
		return "", fmt.Errorf("%w: unknown verdict %q (want can_merge or cannot_merge)", errReviewLoop, raw)
	}
}

func normalizeHeadSHA(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !fullSHA.MatchString(s) {
		return "", fmt.Errorf("%w: head commit must be a 40-character hex SHA, got %q", errReviewLoop, raw)
	}
	return s, nil
}

// parseFindingFlag parses "file:line: summary — consequence", "file: summary",
// or a plain defect summary into a structured ReviewFinding.
func parseFindingFlag(raw string) (ReviewFinding, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ReviewFinding{}, fmt.Errorf("%w: empty finding", errReviewLoop)
	}
	var f ReviewFinding
	body := s
	if idx := strings.Index(s, ": "); idx > 0 {
		prefix := strings.TrimSpace(s[:idx])
		rest := strings.TrimSpace(s[idx+2:])
		if !strings.ContainsAny(prefix, " \t") && rest != "" {
			if colon := strings.LastIndex(prefix, ":"); colon > 0 {
				if line, err := strconv.Atoi(prefix[colon+1:]); err == nil && line > 0 {
					f.File = prefix[:colon]
					f.Line = line
					body = rest
				}
			}
			if f.File == "" && (strings.Contains(prefix, "/") || strings.Contains(prefix, ".")) {
				f.File = prefix
				body = rest
			}
		}
	}
	if sum, cons, ok := strings.Cut(body, " — "); ok {
		f.Summary = strings.TrimSpace(sum)
		f.Consequence = strings.TrimSpace(cons)
	} else {
		f.Summary = strings.TrimSpace(body)
	}
	if f.Summary == "" {
		return ReviewFinding{}, fmt.Errorf("%w: finding missing summary: %q", errReviewLoop, raw)
	}
	return f, nil
}

// reviewHeadInfo holds resolved git/PR target metadata for a review pass.
type reviewHeadInfo struct {
	HeadSHA string
	PRURL   string
	Branch  string
	Workdir string
}

// reviewLoopEnv injects external dependencies so ping-pong review state,
// reviewer dispatch, implementer tell routing, and escalation are fully
// testable without live bd, herdr, or git subprocesses.
type reviewLoopEnv struct {
	cfg              Config
	show             func(id string) (Task, error)
	note             func(id, text string) error
	setStatus        func(id, status string) error
	createTask       func(opts TaskCreateOpts) (Task, error)
	closeTask        func(id, reason string) error
	resolveReviewer  func(id string) (string, error)
	resolveHead      func(b Task) (reviewHeadInfo, error)
	changedFiles     func(b Task, info reviewHeadInfo) ([]string, error)
	tell             func(id, text string) (string, error)
	dispatchReviewer func(id, role, agent, by string) (string, error)
	enforce          func(b Task, action, by string) (string, error)
	event            func(Event) error
	journal          func(journalRecord) error
	readJournal      func(time.Time) ([]journalRecord, error)
	tokenSessions    func(time.Time) tokenSessionRecords
	now              func() time.Time
	// reviewerWorker reports a reviewer task's native worker phase ("working",
	// "idle", "stopped", "not running", ...), or "" when it has none or it is
	// unknown. review status uses it to flag a pending round nobody reviews.
	reviewerWorker func(id string) string
	// questions is the reviewer-question flow (reviewquestion.go), nil in
	// tests that don't exercise it.
	questions *reviewQuestionEnv
}

func liveReviewLoopEnv(cfg Config, h Herdr) reviewLoopEnv {
	hh := h.on(cfg.coordSocket())
	bd := Tasks{}
	return reviewLoopEnv{
		cfg:        cfg,
		show:       bd.Show,
		note:       bd.Note,
		setStatus:  bd.SetStatus,
		createTask: bd.Create,
		closeTask:  bd.Close,
		resolveReviewer: func(id string) (string, error) {
			return resolve(cfg, hh, id, false)
		},
		resolveHead: func(b Task) (reviewHeadInfo, error) {
			return liveResolveReviewHead(cfg, hh, b)
		},
		changedFiles: func(b Task, info reviewHeadInfo) ([]string, error) {
			return liveChangedFiles(cfg, b, info)
		},
		tell: func(id, text string) (string, error) {
			return tellCmd(cfg, hh, bd.Show, id, text)
		},
		dispatchReviewer: func(id, role, agent, by string) (string, error) {
			if role == "" {
				role = roleReviewer
			}
			return dispatch(cfg, hh, id, DispatchOpts{Kind: agent, Role: role, By: by})
		},
		enforce: func(b Task, action, by string) (string, error) {
			if action == "dispatch" {
				return cfg.enforceWhat(b, action, "review dispatch", by)
			}
			return cfg.enforce(b, action, by)
		},
		event:       writeEvent,
		journal:     appendJournal,
		readJournal: readJournal,
		tokenSessions: func(from time.Time) tokenSessionRecords {
			if !cfg.Desk.metricsSessions() {
				return tokenSessionRecords{}
			}
			return readTokenSessions(cfg, from)
		},
		now:            time.Now,
		reviewerWorker: rpcWorkerPhase,
		questions:      &reviewQuestionEnv{menv: liveMessageEnv(cfg, hh)},
	}
}

// rpcWorkerPhase reports task id's native pi worker phase, "not running" when
// its supervisor no longer answers, or "" when the task never had one.
func rpcWorkerPhase(id string) string {
	if !rpcExists(id) {
		return ""
	}
	if r, err := rpcClient(id, rpcRequest{Op: "status"}); err == nil && r.Status != nil {
		return r.Status.Phase
	}
	return "not running"
}

func (e reviewLoopEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func liveResolveReviewHead(cfg Config, h Herdr, b Task) (reviewHeadInfo, error) {
	var info reviewHeadInfo
	st := loadState()
	if pr, ok := st.PRs[b.ID]; ok && (pr.State == "" || pr.State == "OPEN") {
		info.PRURL = pr.URL
		info.Branch = pr.Head
		if fullSHA.MatchString(strings.ToLower(pr.HeadSHA)) {
			info.HeadSHA = strings.ToLower(pr.HeadSHA)
		}
	}
	if wt, _, err := linkedWorktree(cfg, h, b); err == nil && wt != nil {
		info.Workdir = wt.Path
		if info.Branch == "" {
			info.Branch = wt.Branch
		}
		if info.HeadSHA == "" {
			if sha, err := gitHeadSHA(wt.Path); err == nil {
				info.HeadSHA = sha
			}
		}
	}
	if info.HeadSHA == "" {
		return info, fmt.Errorf("%w: could not resolve 40-char head SHA for %s (pass --head <sha>)", errReviewLoop, b.ID)
	}
	return info, nil
}

func gitHeadSHA(dir string) (string, error) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", err
	}
	return normalizeHeadSHA(string(out))
}

func gitWorktreeClean(dir string) bool {
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	return err == nil && len(bytes.TrimSpace(out)) == 0
}

func gitRefExists(dir, ref string) bool {
	return exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}").Run() == nil
}

// resolveGitBaseRef selects the best available base commit reference for dir,
// preferring local baseBranch when it is at or ahead of origin/<baseBranch>,
// otherwise origin/<baseBranch>, and falling back to origin/HEAD.
func resolveGitBaseRef(dir, baseBranch string) string {
	base := strings.TrimSpace(baseBranch)
	if base == "" {
		base = "main"
	}
	remoteRef := "origin/" + base
	hasRemote := gitRefExists(dir, remoteRef)
	hasLocal := gitRefExists(dir, base)
	switch {
	case hasRemote && hasLocal:
		if exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", remoteRef, base).Run() == nil {
			return base
		}
		return remoteRef
	case hasRemote:
		return remoteRef
	case hasLocal:
		return base
	case gitRefExists(dir, "origin/HEAD"):
		return "origin/HEAD"
	default:
		return ""
	}
}

// gitWorktreeHasCommitsAhead reports whether headSHA has at least one commit
// ahead of the repository's base branch, preventing pre-PR auto-review from
// firing on a freshly created worktree that has no commits yet.
func gitWorktreeHasCommitsAhead(dir, baseBranch, headSHA string) bool {
	baseRef := resolveGitBaseRef(dir, baseBranch)
	if baseRef == "" {
		return true
	}
	if out, err := exec.Command("git", "-C", dir, "rev-parse", baseRef+"^{commit}").Output(); err == nil {
		if strings.EqualFold(strings.TrimSpace(string(out)), strings.TrimSpace(headSHA)) {
			return false
		}
	}
	out, err := exec.Command("git", "-C", dir, "rev-list", "--count", baseRef+".."+headSHA).Output()
	if err != nil {
		return true
	}
	cnt, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return true
	}
	return cnt > 0
}

func parseGitNullPaths(out []byte) []string {
	if len(out) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var files []string
	for _, raw := range bytes.Split(out, []byte{0}) {
		p := filepath.ToSlash(strings.TrimSpace(string(raw)))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		files = append(files, p)
	}
	sort.Strings(files)
	return files
}

// gitChangedFiles returns the repository-relative paths changed between
// baseBranch and headSHA (`git diff --name-only <base>...<head>`), falling back
// to the commit's own changed files when no common base ref is present.
func gitChangedFiles(dir, baseBranch, headSHA string) ([]string, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("git directory is empty")
	}
	baseRef := resolveGitBaseRef(dir, baseBranch)
	if baseRef != "" {
		out, err := exec.Command("git", "-C", dir, "diff", "--no-renames", "--name-only", "-z", baseRef+"..."+headSHA).Output()
		if err == nil {
			return parseGitNullPaths(out), nil
		}
	}
	out, err := exec.Command("git", "-C", dir, "diff-tree", "--no-commit-id", "--name-only", "-r", "--root", "-z", headSHA).Output()
	if err != nil {
		return nil, err
	}
	return parseGitNullPaths(out), nil
}

func liveChangedFiles(cfg Config, b Task, info reviewHeadInfo) ([]string, error) {
	var dirs []string
	if d := strings.TrimSpace(info.Workdir); d != "" {
		dirs = append(dirs, d)
	}
	if repo := strings.TrimSpace(expandHome(cfg.repoFor(b))); repo != "" && !slices.Contains(dirs, repo) {
		dirs = append(dirs, repo)
	}
	var lastErr error
	for _, dir := range dirs {
		files, err := gitChangedFiles(dir, cfg.BaseBranch, info.HeadSHA)
		if err == nil {
			return files, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("no repository directory available to inspect changed files")
}

func matchedSecurityPaths(patterns, files []string) []string {
	if len(patterns) == 0 || len(files) == 0 {
		return nil
	}
	var matched []string
	for _, f := range files {
		for _, p := range patterns {
			if matchPathGlob(p, f) {
				matched = append(matched, f)
				break
			}
		}
	}
	sort.Strings(matched)
	return slices.Compact(matched)
}

// selectReviewRole inspects changed files against [review] security_paths and
// returns [review] security_role (default "security-review") when at least one
// file matches and that role exists in config; otherwise it falls back to
// "reviewer".
func selectReviewRole(cfg Config, env reviewLoopEnv, b Task, info reviewHeadInfo) (string, []string) {
	if len(cfg.Review.SecurityPaths) == 0 || env.changedFiles == nil {
		return roleReviewer, nil
	}
	files, err := env.changedFiles(b, info)
	if err != nil || len(files) == 0 {
		return roleReviewer, nil
	}
	matched := matchedSecurityPaths(cfg.Review.SecurityPaths, files)
	if len(matched) == 0 {
		return roleReviewer, nil
	}
	secRole := cfg.Review.effectiveSecurityRole()
	if _, err := cfg.resolveRole(secRole); err == nil {
		return secRole, matched
	}
	return roleReviewer, matched
}

// ReviewRequestOpts configures `quartermaster review request <task>`.
type ReviewRequestOpts struct {
	HeadSHA       string
	PRURL         string
	ReviewerTask  string
	SpawnReviewer bool
	Agent         string
	MaxRounds     int
	MaxRoundsSet  bool
	Reset         bool
	By            string
}

// ReviewRequestResult describes the outcome of requesting a bounded review round.
type ReviewRequestResult struct {
	State                ReviewLoopState `json:"state"`
	Deduplicated         bool            `json:"deduplicated,omitempty"`
	SpawnedTask          string          `json:"spawned_bead,omitempty"` // compat: phase B (#434)
	ReviewerRole         string          `json:"reviewer_role,omitempty"`
	MatchedSecurityPaths []string        `json:"matched_security_paths,omitempty"`
	ReviewerAction       string          `json:"reviewer_action,omitempty"`
	// ReviewerMode is the arm this round ran in, and ReviewerModeReason says
	// why it wasn't the assigned one when it wasn't.
	ReviewerMode       string `json:"reviewer_mode,omitempty"`
	ReviewerModeReason string `json:"reviewer_mode_reason,omitempty"`
	Prompt             string `json:"prompt,omitempty"`
	Message            string `json:"message"`
}

// requestReview starts (or idempotently deduplicates) one bounded skeptical
// review pass for implementer task id at head SHA.
func requestReview(cfg Config, env reviewLoopEnv, id string, opts ReviewRequestOpts) (ReviewRequestResult, error) {
	unlock, err := lockReviewLoop(id)
	if err != nil {
		return ReviewRequestResult{}, err
	}
	defer unlock()

	if env.show == nil {
		return ReviewRequestResult{}, fmt.Errorf("%w: task lookup unavailable", errReviewLoop)
	}
	b, err := env.show(id)
	if err != nil {
		return ReviewRequestResult{}, err
	}
	if b.Status == StatusClosed {
		return ReviewRequestResult{}, fmt.Errorf("%w: %s is closed", errReviewLoop, id)
	}
	if b.HasLabel(autoresearchRunningLabel) {
		return ReviewRequestResult{}, fmt.Errorf("%w: %s carries %s; finalize onto clean .auto/-free commits and remove %s before requesting review", errReviewLoop, id, autoresearchRunningLabel, autoresearchRunningLabel)
	}
	if opts.MaxRounds < 0 {
		return ReviewRequestResult{}, fmt.Errorf("%w: --max-rounds must be >= 0 (0 = uncapped)", errReviewLoop)
	}

	var info reviewHeadInfo
	if env.resolveHead != nil {
		if resolved, rerr := env.resolveHead(b); rerr == nil {
			info = resolved
		} else if opts.HeadSHA == "" {
			return ReviewRequestResult{}, rerr
		}
	}
	if opts.HeadSHA != "" {
		sha, err := normalizeHeadSHA(opts.HeadSHA)
		if err != nil {
			return ReviewRequestResult{}, err
		}
		info.HeadSHA = sha
	}
	if info.HeadSHA == "" {
		return ReviewRequestResult{}, fmt.Errorf("%w: head commit SHA is required (pass --head <40-char-sha>)", errReviewLoop)
	}
	if opts.PRURL != "" {
		info.PRURL = strings.TrimSpace(opts.PRURL)
	}
	if isAutoresearchTask(cfg, b) && env.changedFiles != nil {
		if files, ferr := env.changedFiles(b, info); ferr == nil {
			if leaks := findAutoresearchArtifacts(files); len(leaks) > 0 {
				return ReviewRequestResult{}, fmt.Errorf("%w: %s has unfinalized autoresearch artifacts in diff (%s); strip .auto/ and autoresearch.* before review", errReviewLoop, id, strings.Join(leaks, ", "))
			}
		}
	}

	now := env.clock()
	st, exists, err := loadReviewLoop(id)
	if err != nil {
		return ReviewRequestResult{}, err
	}
	hasExplicitMaxRounds := opts.MaxRoundsSet || opts.MaxRounds > 0
	if !exists {
		maxR := cfg.Review.effectiveMaxRounds()
		if hasExplicitMaxRounds {
			maxR = opts.MaxRounds
		}
		st = ReviewLoopState{
			Version:   reviewLoopSchemaVersion,
			Task:      id,
			MaxRounds: maxR,
		}
	}

	by := strings.TrimSpace(opts.By)
	if by == "" {
		by = "coordinator"
	}

	if env.cfg.Operator == "" && cfg.Operator != "" {
		env.cfg = cfg
	}
	op := cfg.operatorName()
	if opts.Reset {
		if !cfg.isOperator(by) {
			return ReviewRequestResult{}, fmt.Errorf("%w: --reset requires --by %s; automated callers cannot bypass the review round cap", errReviewLoop, op)
		}
		if pg, pgErr := runtimeStoreIsPostgres(); pgErr == nil && pg && len(st.Rounds) > 0 {
			parts := make([]string, 0, len(st.Rounds))
			for _, r := range st.Rounds {
				v := r.Verdict
				if v == "" {
					v = "pending"
				}
				parts = append(parts, fmt.Sprintf("r%d@%s=%s", r.Round, short(r.HeadSHA), v))
			}
			_ = appendJournal(journalRecord{
				At:     now,
				Kind:   journalReview,
				Task:   id,
				Class:  -1,
				Action: "reset",
				Pass:   true,
				Text:   fmt.Sprintf("review loop reset by %s; archived prior cycle (%s)", by, strings.Join(parts, ", ")),
			})
			st.Rounds = nil
		}
		st.State = ""
		st.CurrentRound = 0
		st.LastHeadSHA = ""
		st.PassedHeadSHA = ""
		st.NotifiedHeadSHA = ""
		st.SkippedHeadSHA = ""
		st.SkippedGate = ""
		st.EscalatedAt = time.Time{}
		st.EscalatedWhy = ""
	}

	if st.State == reviewStateEscalated {
		return ReviewRequestResult{}, fmt.Errorf("%w: %s escalated to needs_me after %s rounds; resolve needs_me or rerun with --reset --by %s",
			errReviewLoop, id, formatReviewRound(st.CurrentRound, st.MaxRounds), op)
	}
	// A pending round whose reviewer closed (or vanished) before recording a
	// verdict never gets one: a prompt queued to that reviewer went down with
	// its worker. --spawn hands the same round to a fresh reviewer instead of
	// deduplicating against it.
	var replaced, replacedWhy string
	if st.State == reviewStatePending && st.LastHeadSHA == info.HeadSHA {
		msg := fmt.Sprintf("review round %s already pending for %s at %s", formatReviewRound(st.CurrentRound, st.MaxRounds), id, short(info.HeadSHA))
		why, gone := "", false
		_, rev, ok := pendingReviewRound(st)
		if ok {
			why, gone = taskGone(env.show, rev)
		}
		if !gone {
			return ReviewRequestResult{State: st, Deduplicated: true, Message: msg}, nil
		}
		if !opts.SpawnReviewer {
			msg += fmt.Sprintf("; its reviewer %s %s without a verdict, so rerun with --spawn to hand the round to a fresh reviewer", rev, why)
			return ReviewRequestResult{State: st, Deduplicated: true, Message: msg}, nil
		}
		replaced, replacedWhy = rev, why
	}
	if st.State == reviewStateApproved && st.PassedHeadSHA == info.HeadSHA {
		msg := fmt.Sprintf("%s already passed skeptical review (can_merge) at %s in round %s", id, short(info.HeadSHA), formatReviewRound(st.CurrentRound, st.MaxRounds))
		return ReviewRequestResult{State: st, Deduplicated: true, Message: msg}, nil
	}
	if st.State == reviewStateChanges && st.LastHeadSHA == info.HeadSHA {
		return ReviewRequestResult{}, fmt.Errorf("%w: head %s already received cannot_merge in round %s; commit/push a new head SHA before starting round %s",
			errReviewLoop, short(info.HeadSHA), formatReviewRound(st.CurrentRound, st.MaxRounds), formatReviewRound(st.CurrentRound+1, st.MaxRounds))
	}
	if prev, found := activeCycleVerdictForHead(st, info.HeadSHA); found {
		switch prev.Verdict {
		case reviewVerdictCanMerge:
			if st.State != reviewStateApproved || st.LastHeadSHA != info.HeadSHA || st.PassedHeadSHA != info.HeadSHA {
				st.State = reviewStateApproved
				st.LastHeadSHA = info.HeadSHA
				st.PassedHeadSHA = info.HeadSHA
				st.NotifiedHeadSHA = info.HeadSHA
				st.SkippedHeadSHA = ""
				st.SkippedGate = ""
				st.UpdatedAt = now
				if err := saveReviewLoop(st); err != nil {
					return ReviewRequestResult{}, err
				}
			}
			msg := fmt.Sprintf("%s already passed skeptical review (can_merge) at %s in round %s", id, short(info.HeadSHA), formatReviewRound(prev.Round, st.MaxRounds))
			return ReviewRequestResult{State: st, Deduplicated: true, Message: msg}, nil
		case reviewVerdictCannotMerge:
			return ReviewRequestResult{}, fmt.Errorf("%w: head %s already received cannot_merge in round %s; commit/push a new head SHA before starting round %s",
				errReviewLoop, short(info.HeadSHA), formatReviewRound(prev.Round, st.MaxRounds), formatReviewRound(st.CurrentRound+1, st.MaxRounds))
		}
	}
	if exists && hasExplicitMaxRounds {
		if !opts.Reset && st.CurrentRound > 0 && st.MaxRounds > 0 && (opts.MaxRounds == 0 || opts.MaxRounds > st.MaxRounds) && !cfg.isOperator(by) {
			return ReviewRequestResult{}, fmt.Errorf("%w: cannot raise or remove active review round cap (%d) for %s without --by %s",
				errReviewLoop, st.MaxRounds, id, op)
		}
		st.MaxRounds = opts.MaxRounds
	}
	// Replacing the reviewer of the pending round adds no round, so the cap
	// that admitted it still holds.
	if replaced == "" && reviewRoundCapReached(st.CurrentRound, st.MaxRounds) {
		why := fmt.Sprintf("review round cap (%s) reached before reviewing %s", formatReviewRound(st.CurrentRound, st.MaxRounds), short(info.HeadSHA))
		if escErr := escalateReviewLoop(env, b, &st, info.HeadSHA, why, now); escErr != nil {
			return ReviewRequestResult{}, escErr
		}
		return ReviewRequestResult{}, fmt.Errorf("%w: %s; escalated %s to needs_me", errReviewLoop, why, id)
	}

	nextRound := st.CurrentRound + 1
	if replaced != "" {
		nextRound = st.CurrentRound
	}

	selectedRole := roleReviewer
	var matchedSec []string
	if opts.SpawnReviewer {
		selectedRole, matchedSec = selectReviewRole(cfg, env, b, info)
	} else if len(cfg.Review.SecurityPaths) > 0 && env.changedFiles != nil {
		if files, ferr := env.changedFiles(b, info); ferr == nil {
			matchedSec = matchedSecurityPaths(cfg.Review.SecurityPaths, files)
		}
	}

	explicitReviewer := strings.TrimSpace(opts.ReviewerTask)
	// The arm decides whether the linked reviewer is even a candidate. A
	// fresh round ignores it rather than closing it: the loop still owns it,
	// the can_merge cleanup still reaches it through SpawnedReviewers, and
	// stopping a session mid-experiment would be a second change hiding
	// inside the first.
	assignment := assignReviewer(cfg, id, now, len(st.SpawnedReviewers), opts.SpawnReviewer, explicitReviewer != "")
	if replaced != "" && assignment.Mode == reviewerModePersistent && assignment.Reason == "" {
		// The session didn't persist, whatever the arm wanted: a fresh
		// reviewer carrying the persistent prompt belongs to neither arm
		// of the experiment, so the journal says why and the report
		// leaves the round out. A fresh round stays fresh.
		assignment.Reason = "reviewer closed without a verdict; the round went to a fresh reviewer"
	}
	revTask := explicitReviewer
	if revTask == "" && replaced == "" && !assignment.fresh() {
		revTask = st.ReviewerTask
	}
	// If the previously linked reviewer task was closed, allow spawning a fresh one.
	// Also upgrade to a fresh security-role reviewer when risk-path matching
	// escalates past a plain reviewer task.
	if revTask != "" && env.show != nil {
		if rb, rerr := env.show(revTask); rerr == nil {
			switch {
			case opts.SpawnReviewer && rb.Status == StatusClosed:
				revTask = ""
			case opts.SpawnReviewer && explicitReviewer == "" && selectedRole != roleReviewer && !rb.HasLabel(roleLabel+selectedRole):
				revTask = ""
			default:
				if lr, lerr := taskRole(rb); lerr == nil && lr != "" {
					selectedRole = lr
				}
			}
		}
	}

	promptState := st
	if replaced != "" && len(st.Rounds) > 0 {
		// The round being handed over is the last one; prior findings are
		// the round before it.
		promptState.Rounds = st.Rounds[:len(st.Rounds)-1]
	}
	prompt, priorFindings := buildReviewPassPrompt(b, promptState, nextRound, info, selectedRole, matchedSec, assignment.fresh())

	var (
		spawnedTask      string
		reviewerAction   string
		autoPrefix       string
		dispatchEnforced bool
	)
	if revTask == "" && opts.SpawnReviewer {
		if env.createTask == nil {
			return ReviewRequestResult{}, fmt.Errorf("%w: cannot spawn reviewer task (task creation unavailable)", errReviewLoop)
		}
		if env.enforce != nil && !cfg.isOperator(by) {
			prefix, err := env.enforce(b, "dispatch", by)
			if err != nil {
				return ReviewRequestResult{}, err
			}
			autoPrefix = prefix
			dispatchEnforced = true
		}
		labels := []string{roleLabel + selectedRole}
		if repoName, ok := cfg.repoName(b); ok && repoName != "" {
			labels = append(labels, repoLabel+repoName)
		}
		title := fmt.Sprintf("Review %s (%s)", shortTitle(b.Title, 48), b.ID)
		if selectedRole != roleReviewer {
			title = fmt.Sprintf("Review (%s) %s (%s)", selectedRole, shortTitle(b.Title, 38), b.ID)
		}
		// Never parent the reviewer under the implementer task: open children
		// prevent the implementer from transitioning to merged on PR merge.
		created, err := env.createTask(TaskCreateOpts{
			Title:       title,
			Type:        "task",
			Priority:    b.Priority,
			Parent:      b.Parent,
			Labels:      labels,
			Description: buildReviewerTaskDescription(b, info, nextRound, st.MaxRounds, selectedRole, matchedSec),
		})
		if err != nil {
			return ReviewRequestResult{}, fmt.Errorf("create reviewer task for %s: %w", id, err)
		}
		revTask = created.ID
		spawnedTask = created.ID
	}

	if revTask != "" {
		if spawnedTask == "" && env.enforce != nil && !cfg.isOperator(by) {
			prefix, err := env.enforce(b, "wake", by)
			if err != nil {
				return ReviewRequestResult{}, err
			}
			autoPrefix = prefix
		}
		told := false
		if env.tell != nil {
			if msg, terr := env.tell(revTask, prompt); terr == nil {
				if env.note != nil {
					_ = env.note(revTask, prompt)
				}
				reviewerAction = "told reviewer " + revTask + ": " + msg
				told = true
			}
		}
		if !told && env.dispatchReviewer != nil {
			if !dispatchEnforced && env.enforce != nil && !cfg.isOperator(by) {
				prefix, err := env.enforce(b, "dispatch", by)
				if err != nil {
					return ReviewRequestResult{}, err
				}
				autoPrefix = prefix
				dispatchEnforced = true
			}
			if env.note != nil {
				_ = env.note(revTask, prompt)
			}
			dispatchBy := by
			if dispatchEnforced && !cfg.isOperator(by) {
				// Already enforced and journaled the dispatch check above.
				dispatchBy = cfg.operatorName()
			}
			msg, derr := env.dispatchReviewer(revTask, selectedRole, opts.Agent, dispatchBy)
			if derr != nil {
				return ReviewRequestResult{}, fmt.Errorf("dispatch reviewer %s: %w", revTask, derr)
			}
			reviewerAction = "dispatched reviewer " + revTask + ": " + msg
		} else if !told && env.note != nil {
			_ = env.note(revTask, prompt)
		}
		st.ReviewerTask = revTask
		st.ReviewerRole = selectedRole
		if spawnedTask != "" {
			st.ReviewerSpawned = true
			if !slices.Contains(st.SpawnedReviewers, spawnedTask) {
				st.SpawnedReviewers = append(st.SpawnedReviewers, spawnedTask)
			}
		} else if explicitReviewer != "" {
			st.ReviewerSpawned = slices.Contains(st.SpawnedReviewers, explicitReviewer)
		}
	}

	round := ReviewRound{
		Round:                nextRound,
		HeadSHA:              info.HeadSHA,
		PRURL:                info.PRURL,
		Reviewer:             revTask,
		ReviewerRole:         selectedRole,
		MatchedSecurityPaths: matchedSec,
		RequestedAt:          now,
		RequestedBy:          by,
	}
	st.CurrentRound = nextRound
	st.State = reviewStatePending
	st.LastHeadSHA = info.HeadSHA
	st.NotifiedHeadSHA = info.HeadSHA
	st.SkippedHeadSHA = ""
	st.SkippedGate = ""
	st.UpdatedAt = now
	if replaced != "" && len(st.Rounds) > 0 {
		if round.PRURL == "" {
			round.PRURL = st.Rounds[len(st.Rounds)-1].PRURL
		}
		st.Rounds[len(st.Rounds)-1] = round
	} else {
		st.Rounds = append(st.Rounds, round)
	}
	if err := saveReviewLoop(st); err != nil {
		return ReviewRequestResult{}, err
	}

	roundStr := formatReviewRound(nextRound, st.MaxRounds)
	noteText := fmt.Sprintf("REVIEW REQUEST: round %s head=%s", roundStr, short(info.HeadSHA))
	if revTask != "" {
		noteText += " reviewer=" + revTask
	}
	if replaced != "" {
		noteText += fmt.Sprintf(" replaces=%s (%s without a verdict)", replaced, replacedWhy)
	}
	if selectedRole != "" && selectedRole != roleReviewer {
		noteText += " role=" + selectedRole
	}
	if len(matchedSec) > 0 {
		noteText += " security_paths=" + strings.Join(matchedSec, ",")
	}
	if info.PRURL != "" {
		noteText += " pr=" + info.PRURL
	}
	verb := "requested"
	if replaced != "" {
		verb = "re-requested"
	}
	if env.note != nil {
		_ = env.note(id, noteText)
		if autoPrefix != "" && (by == "ticker" || by == "inbox-runner") {
			autoLine := fmt.Sprintf("%s %s skeptical review round %s at %s (role %s)", autoPrefix, verb, roundStr, short(info.HeadSHA), selectedRole)
			if revTask != "" {
				autoLine = fmt.Sprintf("%s %s skeptical review round %s at %s (role %s, reviewer %s)", autoPrefix, verb, roundStr, short(info.HeadSHA), selectedRole, revTask)
			}
			if replaced != "" {
				autoLine += fmt.Sprintf("; %s %s without a verdict", replaced, replacedWhy)
			}
			_ = env.note(id, autoLine)
		}
	}
	if env.journal != nil {
		_ = env.journal(journalRecord{
			At:     now,
			Kind:   journalReview,
			Task:   id,
			Class:  -1,
			Action: "request",
			Pass:   true,
			Text:   noteText,
		})
		if autoPrefix != "" {
			_ = env.journal(journalRecord{
				At:     now,
				Kind:   journalAuto,
				Task:   id,
				Class:  -1,
				Action: "review_request",
				Pass:   true,
				Text:   noteText,
			})
		}
		// The structured record the experiment report reads. It goes in for
		// every mode, including the default, so switching the experiment on
		// later doesn't leave the persistent arm with nothing to compare.
		_ = env.journal(reviewJournal(id, "round_request", reviewRoundRecord{
			Round:         nextRound,
			HeadSHA:       info.HeadSHA,
			Configured:    assignment.Configured,
			Assigned:      assignment.Assigned,
			Mode:          assignment.Mode,
			Reason:        assignment.Reason,
			Reviewer:      revTask,
			Role:          selectedRole,
			Spawned:       spawnedTask != "",
			SpawnedInLoop: len(st.SpawnedReviewers),
			PromptBytes:   len(prompt),
			PriorFindings: priorFindings,
			SecurityPaths: len(matchedSec),
			MaxRounds:     st.MaxRounds,
			PR:            info.PRURL != "",
			RequestedBy:   by,
		}, now, true))
	}

	msg := fmt.Sprintf("started review round %s for %s at %s", roundStr, id, short(info.HeadSHA))
	if replaced != "" {
		msg = fmt.Sprintf("re-requested review round %s for %s at %s: reviewer %s %s without a verdict", roundStr, id, short(info.HeadSHA), replaced, replacedWhy)
	}
	if selectedRole != "" && selectedRole != roleReviewer {
		msg += " (role " + selectedRole + ")"
	}
	if reviewerAction != "" {
		msg += " (" + reviewerAction + ")"
	}
	return ReviewRequestResult{
		State:                st,
		SpawnedTask:          spawnedTask,
		ReviewerRole:         selectedRole,
		MatchedSecurityPaths: matchedSec,
		ReviewerAction:       reviewerAction,
		ReviewerMode:         assignment.Mode,
		ReviewerModeReason:   assignment.Reason,
		Prompt:               prompt,
		Message:              msg,
	}, nil
}

// ReviewVerdictInput captures a structured skeptical reviewer verdict.
type ReviewVerdictInput struct {
	Verdict  string          `json:"verdict"`
	HeadSHA  string          `json:"head_sha"`
	Summary  string          `json:"summary"`
	Findings []ReviewFinding `json:"findings,omitempty"`
	Later    []string        `json:"later,omitempty"`
	By       string          `json:"by,omitempty"`
	NoRoute  bool            `json:"no_route,omitempty"`
}

// ReviewVerdictResult describes the persisted and routed outcome of a verdict.
type ReviewVerdictResult struct {
	State            ReviewLoopState `json:"state"`
	Verdict          string          `json:"verdict"`
	Routed           bool            `json:"routed,omitempty"`
	Escalated        bool            `json:"escalated,omitempty"`
	RouteResult      string          `json:"route_result,omitempty"`
	ReviewerClosed   []string        `json:"reviewer_closed,omitempty"`
	ReviewerResolved []string        `json:"reviewer_resolved,omitempty"`
	ReviewerCleanup  string          `json:"reviewer_cleanup,omitempty"`
	Message          string          `json:"message"`
}

// recordReviewVerdict validates and persists a skeptical review verdict, routes
// blocking findings back to the implementer via quartermaster tell when
// uncapped (max_rounds == 0) or under a configured max_rounds cap, or
// escalates cleanly to needs_me when a positive max_rounds cap is reached.
func recordReviewVerdict(env reviewLoopEnv, id string, in ReviewVerdictInput) (ReviewVerdictResult, error) {
	unlock, err := lockReviewLoop(id)
	if err != nil {
		return ReviewVerdictResult{}, err
	}
	defer unlock()

	verdict, err := normalizeReviewVerdict(in.Verdict)
	if err != nil {
		return ReviewVerdictResult{}, err
	}
	headSHA, err := normalizeHeadSHA(in.HeadSHA)
	if err != nil {
		return ReviewVerdictResult{}, err
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		return ReviewVerdictResult{}, fmt.Errorf("%w: --summary is required", errReviewLoop)
	}
	var findings []ReviewFinding
	for _, f := range in.Findings {
		if strings.TrimSpace(f.Summary) != "" {
			findings = append(findings, ReviewFinding{
				File:        strings.TrimSpace(f.File),
				Line:        f.Line,
				Summary:     strings.TrimSpace(f.Summary),
				Consequence: strings.TrimSpace(f.Consequence),
			})
		}
	}
	if verdict == reviewVerdictCannotMerge && len(findings) == 0 {
		return ReviewVerdictResult{}, fmt.Errorf("%w: cannot_merge verdict requires at least one concrete blocking --finding", errReviewLoop)
	}
	var later []string
	for _, l := range in.Later {
		if l = strings.TrimSpace(l); l != "" {
			later = append(later, l)
		}
	}

	if env.show == nil {
		return ReviewVerdictResult{}, fmt.Errorf("%w: task lookup unavailable", errReviewLoop)
	}
	b, err := env.show(id)
	if err != nil {
		return ReviewVerdictResult{}, err
	}
	if b.Status == StatusClosed {
		return ReviewVerdictResult{}, fmt.Errorf("%w: %s is closed", errReviewLoop, id)
	}

	now := env.clock()
	st, exists, err := loadReviewLoop(id)
	if err != nil {
		return ReviewVerdictResult{}, err
	}
	if !exists {
		st = ReviewLoopState{
			Version:   reviewLoopSchemaVersion,
			Task:      id,
			MaxRounds: env.cfg.Review.effectiveMaxRounds(),
		}
	}
	if st.State == reviewStateEscalated {
		return ReviewVerdictResult{}, fmt.Errorf("%w: %s is already escalated to needs_me after %s rounds", errReviewLoop, id, formatReviewRound(st.CurrentRound, st.MaxRounds))
	}

	by := strings.TrimSpace(in.By)
	if by == "" {
		by = roleReviewer
	}

	var roundIdx int
	if st.State == reviewStatePending && len(st.Rounds) > 0 {
		if st.LastHeadSHA != headSHA {
			return ReviewVerdictResult{}, fmt.Errorf("%w: stale verdict head %s; pending round %s is for %s",
				errReviewLoop, short(headSHA), formatReviewRound(st.CurrentRound, st.MaxRounds), short(st.LastHeadSHA))
		}
		roundIdx = len(st.Rounds) - 1
	} else {
		for _, prev := range activeCycleRounds(st) {
			if prev.HeadSHA == headSHA && prev.Verdict != "" {
				return ReviewVerdictResult{}, fmt.Errorf("%w: head %s already recorded verdict %s in round %s",
					errReviewLoop, short(headSHA), prev.Verdict, formatReviewRound(prev.Round, st.MaxRounds))
			}
		}
		if reviewRoundCapReached(st.CurrentRound, st.MaxRounds) {
			return ReviewVerdictResult{}, fmt.Errorf("%w: review round limit (%s) reached; cannot record additional round without --reset --by %s",
				errReviewLoop, formatReviewRound(st.CurrentRound, st.MaxRounds), env.cfg.operatorName())
		}
		st.CurrentRound++
		st.Rounds = append(st.Rounds, ReviewRound{
			Round:       st.CurrentRound,
			HeadSHA:     headSHA,
			Reviewer:    st.ReviewerTask,
			RequestedAt: now,
			RequestedBy: by,
		})
		roundIdx = len(st.Rounds) - 1
	}

	r := &st.Rounds[roundIdx]
	r.Verdict = verdict
	r.Summary = summary
	r.Findings = findings
	r.Later = later
	r.VerdictAt = now
	r.VerdictBy = by
	st.LastHeadSHA = headSHA
	st.NotifiedHeadSHA = headSHA
	st.SkippedHeadSHA = ""
	st.SkippedGate = ""
	st.UpdatedAt = now

	verdictLabel := "can merge"
	if verdict == reviewVerdictCannotMerge {
		verdictLabel = "cannot merge"
	}
	roundStr := formatReviewRound(r.Round, st.MaxRounds)
	var noteBuf strings.Builder
	fmt.Fprintf(&noteBuf, "REVIEW VERDICT: %s round=%s head=%s — %s", verdictLabel, roundStr, short(headSHA), summary)
	for i, f := range findings {
		fmt.Fprintf(&noteBuf, "\n  %d. %s", i+1, f.String())
	}
	if len(later) > 0 {
		fmt.Fprintf(&noteBuf, "\n  Later: %s", strings.Join(later, "; "))
	}
	// The exchange sits beside the verdict it may have shaped. A verdict
	// influenced by a conversation nobody can see isn't one anybody should
	// trust, so this isn't the reviewer's to leave out of its summary.
	if messages, merr := listMessages(); merr == nil {
		noteBuf.WriteString(reviewExchangeNote(messages, id, *r))
	}
	if env.note != nil {
		_ = env.note(id, noteBuf.String())
	}
	if env.journal != nil {
		_ = env.journal(journalRecord{
			At:     now,
			Kind:   journalReview,
			Task:   id,
			Class:  0,
			Action: "verdict:" + verdict,
			Pass:   verdict == reviewVerdictCanMerge,
			Text:   fmt.Sprintf("round %s head=%s: %s", roundStr, short(headSHA), shortTitle(summary, 140)),
		})
		var files []string
		for _, f := range findings {
			if f.File != "" && !slices.Contains(files, f.File) {
				files = append(files, f.File)
			}
		}
		seconds := int64(0)
		if !r.RequestedAt.IsZero() && now.After(r.RequestedAt) {
			seconds = int64(now.Sub(r.RequestedAt).Seconds())
		}
		_ = env.journal(reviewJournal(id, "round_verdict", reviewVerdictRecord{
			Round:    r.Round,
			HeadSHA:  headSHA,
			Verdict:  verdict,
			Findings: len(findings),
			Files:    files,
			Later:    len(later),
			Reviewer: r.Reviewer,
			Seconds:  seconds,
			By:       by,
		}, now, verdict == reviewVerdictCanMerge))
	}

	res := ReviewVerdictResult{Verdict: verdict}

	if verdict == reviewVerdictCanMerge {
		st.State = reviewStateApproved
		st.PassedHeadSHA = headSHA
		if !in.NoRoute && env.tell != nil {
			passedMsg := buildReviewPassedPrompt(b, *r, st.MaxRounds)
			if routeMsg, terr := env.tell(id, passedMsg); terr == nil {
				r.RoutedAt = now
				r.RouteResult = routeMsg
				res.Routed = true
				res.RouteResult = routeMsg
			} else {
				r.RouteResult = "tell skipped: " + terr.Error()
				res.RouteResult = r.RouteResult
			}
		}
		if err := saveReviewLoop(st); err != nil {
			return ReviewVerdictResult{}, err
		}
		if env.event != nil {
			_ = env.event(Event{
				Task:    id,
				Kind:    EventReviewPassed,
				Summary: fmt.Sprintf("%s passed skeptical review round %s at %s (can merge): %s", id, roundStr, short(headSHA), shortTitle(summary, 120)),
				At:      now,
				Clears:  &InboxCondition{Kind: eventTaskClosed, Task: id, Key: headSHA},
			})
		}
		cleanupSpawnedReviewers(env, b, &st, *r, by, now, &res)
		res.State = st
		res.Message = fmt.Sprintf("recorded can_merge for %s round %s at %s", id, roundStr, short(headSHA))
		if res.ReviewerCleanup != "" {
			res.Message += "; " + res.ReviewerCleanup
		}
		return res, nil
	}

	// cannot_merge: escalate once an explicit max_rounds cap is reached, else route findings back via tell.
	if reviewRoundCapReached(st.CurrentRound, st.MaxRounds) {
		why := fmt.Sprintf("reached max %s review rounds with verdict cannot merge at %s (%s)",
			formatReviewRound(st.CurrentRound, st.MaxRounds), short(headSHA), shortTitle(summary, 100))
		r.RouteResult = "escalated to needs_me (max rounds reached)"
		if err := escalateReviewLoop(env, b, &st, headSHA, why, now); err != nil {
			return ReviewVerdictResult{}, err
		}
		res.State = st
		res.Escalated = true
		res.RouteResult = r.RouteResult
		res.Message = fmt.Sprintf("recorded cannot_merge for %s round %s at %s; max rounds reached, escalated to needs_me",
			id, roundStr, short(headSHA))
		return res, nil
	}

	st.State = reviewStateChanges
	if !in.NoRoute {
		feedbackPrompt := buildReviewFeedbackPrompt(b, *r, st.MaxRounds)
		if env.tell != nil {
			routeMsg, terr := env.tell(id, feedbackPrompt)
			if terr == nil {
				r.RoutedAt = now
				r.RouteResult = routeMsg
				res.Routed = true
				res.RouteResult = routeMsg
				if env.note != nil {
					_ = env.note(id, fmt.Sprintf("REVIEW FEEDBACK: round %s head=%s routed to %s (%d blocking finding(s))",
						roundStr, short(headSHA), id, len(findings)))
				}
			} else {
				r.RouteResult = "tell failed: " + terr.Error()
				res.RouteResult = r.RouteResult
				if env.event != nil {
					_ = env.event(Event{
						Task:    id,
						Kind:    EventReviewFeedback,
						Summary: fmt.Sprintf("%s round %s cannot merge at %s (%d blocking finding(s)); could not tell implementer (%s)", id, roundStr, short(headSHA), len(findings), shortTitle(terr.Error(), 80)),
						At:      now,
						Clears:  &InboxCondition{Kind: "review_feedback", Task: id, Key: headSHA},
					})
				}
			}
		}
	}
	if err := saveReviewLoop(st); err != nil {
		return ReviewVerdictResult{}, err
	}
	res.State = st
	res.Message = fmt.Sprintf("recorded cannot_merge for %s round %s at %s (%d blocking finding(s))",
		id, roundStr, short(headSHA), len(findings))
	if res.Routed {
		res.Message += "; routed feedback to implementer"
	} else if res.RouteResult != "" {
		res.Message += "; " + res.RouteResult
	}
	return res, nil
}

func escalateReviewLoop(env reviewLoopEnv, b Task, st *ReviewLoopState, headSHA, why string, now time.Time) error {
	st.State = reviewStateEscalated
	st.EscalatedAt = now
	st.EscalatedWhy = why
	st.UpdatedAt = now
	if err := saveReviewLoop(*st); err != nil {
		return err
	}
	if env.note != nil {
		roundStr := formatReviewRound(st.CurrentRound, st.MaxRounds)
		_ = env.note(b.ID, fmt.Sprintf("REVIEW ESCALATED: round %s head=%s — %s", roundStr, short(headSHA), why))
		question := fmt.Sprintf(
			"QUESTION: Skeptical review loop for %s reached max rounds (%s) at %s (%s). How should we proceed? Recommendation: 1 — inspect the remaining blocking findings and either grant one more fix round or narrow scope.\nOPTIONS:\n1. Reset review cap (`quartermaster review request %s --reset --by %s`) and have implementer address remaining findings\n2. Accept current head %s and proceed to human PR review\n3. Pause implementer and take over manually",
			b.ID, roundStr, short(headSHA), shortTitle(why, 120), b.ID, env.cfg.operatorName(), short(headSHA))
		if err := env.note(b.ID, question); err != nil {
			return err
		}
	}
	if env.setStatus != nil {
		if err := env.setStatus(b.ID, StatusNeedsMe); err != nil {
			return err
		}
	}
	if env.journal != nil {
		_ = env.journal(journalRecord{
			At:     now,
			Kind:   journalReview,
			Task:   b.ID,
			Class:  -1,
			Action: "escalated",
			Pass:   false,
			Text:   why,
		})
	}
	return nil
}

// cleanupSpawnedReviewers automatically closes spawned sibling reviewer tasks
// with the passing verdict summary and resolves their role directories or
// worktrees. It strictly guards against ever closing or resolving the
// implementer task (or any non-reviewer implementer task), and never fails the
// already-recorded verdict if cleanup is skipped, deferred, or errors.
func cleanupSpawnedReviewers(env reviewLoopEnv, impl Task, st *ReviewLoopState, r ReviewRound, by string, now time.Time, res *ReviewVerdictResult) {
	var targets []string
	for _, rid := range st.SpawnedReviewers {
		if rid != "" && rid != impl.ID && !slices.Contains(targets, rid) {
			targets = append(targets, rid)
		}
	}
	if st.ReviewerSpawned && st.ReviewerTask != "" && st.ReviewerTask != impl.ID && !slices.Contains(targets, st.ReviewerTask) {
		targets = append(targets, st.ReviewerTask)
	}
	if len(targets) == 0 {
		return
	}

	closeReason := fmt.Sprintf("Review passed (can_merge) for %s round %s at %s: %s",
		impl.ID, formatReviewRound(r.Round, st.MaxRounds), short(r.HeadSHA), r.Summary)

	var msgs []string
	pendingChanged := false
	for _, revID := range targets {
		if revID == "" || revID == impl.ID {
			continue
		}
		if env.show == nil {
			continue
		}
		revTask, err := env.show(revID)
		if err != nil {
			msgs = append(msgs, fmt.Sprintf("cleanup lookup %s failed: %v", revID, err))
			continue
		}
		if revTask.ID != revID || revTask.ID == impl.ID {
			continue
		}
		roleName, rerr := taskRole(revTask)
		if rerr != nil || roleName == "" || roleName == roleImplementer {
			msgs = append(msgs, fmt.Sprintf("cleanup refused for %s (not a reviewer role)", revID))
			continue
		}

		closed := revTask.Status == StatusClosed
		cleanupEnforced := false
		if !closed {
			if env.closeTask == nil {
				continue
			}
			var prefix string
			if env.enforce != nil && !env.cfg.isOperator(by) {
				p, eerr := env.enforce(revTask, "close", by)
				if eerr != nil {
					msgs = append(msgs, fmt.Sprintf("cleanup skipped for %s: %v", revID, eerr))
					continue
				}
				prefix = p
				cleanupEnforced = true
			}
			closeErr := env.closeTask(revID, closeReason)
			if closeErr != nil {
				msgs = append(msgs, fmt.Sprintf("close reviewer %s failed: %v", revID, closeErr))
				continue
			}
			closed = true
			res.ReviewerClosed = append(res.ReviewerClosed, revID)
			msgs = append(msgs, "closed reviewer "+revID)
			if prefix != "" && env.note != nil {
				_ = env.note(revID, prefix+" close — "+closeReason)
			}
			if env.journal != nil {
				_ = env.journal(journalRecord{
					At:     now,
					Kind:   journalReview,
					Task:   revID,
					Class:  -1,
					Action: "cleanup_close",
					Pass:   true,
					Text:   closeReason,
				})
				if prefix != "" {
					_ = env.journal(journalRecord{
						At:     now,
						Kind:   journalAuto,
						Task:   revID,
						Class:  -1,
						Action: "close",
						Pass:   true,
						Text:   closeReason,
					})
				}
			}
		}

		if closed && env.resolveReviewer != nil {
			if !cleanupEnforced && env.enforce != nil && !env.cfg.isOperator(by) {
				if _, eerr := env.enforce(revTask, "resolve", by); eerr != nil {
					msgs = append(msgs, fmt.Sprintf("resolve skipped for %s: %v", revID, eerr))
					continue
				}
			}
			rmsg, rerr := env.resolveReviewer(revID)
			if rerr == nil {
				res.ReviewerResolved = append(res.ReviewerResolved, revID)
				if rmsg != "" {
					msgs = append(msgs, fmt.Sprintf("resolved %s (%s)", revID, rmsg))
				} else {
					msgs = append(msgs, "resolved "+revID)
				}
				if idx := slices.Index(st.PendingResolveTasks, revID); idx >= 0 {
					st.PendingResolveTasks = slices.Delete(st.PendingResolveTasks, idx, idx+1)
					pendingChanged = true
				}
			} else if strings.Contains(rerr.Error(), "still working") {
				if !slices.Contains(st.PendingResolveTasks, revID) {
					st.PendingResolveTasks = append(st.PendingResolveTasks, revID)
					pendingChanged = true
				}
				msgs = append(msgs, fmt.Sprintf("resolve deferred for %s (%v)", revID, rerr))
			} else {
				msgs = append(msgs, fmt.Sprintf("resolve %s failed: %v", revID, rerr))
			}
		}
	}

	if pendingChanged {
		st.UpdatedAt = now
		_ = saveReviewLoop(*st)
	}
	res.ReviewerCleanup = strings.Join(msgs, "; ")
}

func buildReviewerTaskDescription(impl Task, info reviewHeadInfo, round, maxRounds int, selectedRole string, matchedSec []string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "Skeptical review pass (round %s) for implementer task %s: %s\n\n", formatReviewRound(round, maxRounds), impl.ID, impl.Title)
	fmt.Fprintf(&s, "- Target task: `%s`\n", impl.ID)
	fmt.Fprintf(&s, "- Target head SHA: `%s`\n", info.HeadSHA)
	if selectedRole != "" && selectedRole != roleReviewer {
		fmt.Fprintf(&s, "- Review role: `%s`\n", selectedRole)
	}
	if len(matchedSec) > 0 {
		fmt.Fprintf(&s, "- Security-sensitive paths matched: %s\n", strings.Join(matchedSec, ", "))
	}
	if maxRounds > 0 {
		fmt.Fprintf(&s, "- Retry bound: round %d of %d (escalates to needs_me if cannot_merge at cap)\n", round, maxRounds)
	}
	if info.Branch != "" {
		fmt.Fprintf(&s, "- Branch: `%s`\n", info.Branch)
	}
	if info.Workdir != "" {
		fmt.Fprintf(&s, "- Implementer worktree (read-only reference): `%s`\n", info.Workdir)
	}
	if info.PRURL != "" {
		fmt.Fprintf(&s, "- Pull request: %s\n", info.PRURL)
	}
	s.WriteString("\nReview the diff at the exact head commit against the target task's description, design notes, and `## Acceptance` criteria.\n")
	fmt.Fprintf(&s, "Record the structured verdict with:\n`quartermaster review verdict %s --head %s --verdict can_merge|cannot_merge --summary \"...\" [--finding \"file:line: defect — consequence\"] [--later \"...\"]`\n\n", impl.ID, info.HeadSHA)
	s.WriteString("## Acceptance\n\n")
	fmt.Fprintf(&s, "- `quartermaster task show %s` has a `REVIEW VERDICT:` note for head `%s` (`can merge` or `cannot merge`) whose summary addresses `%s`'s description, design notes, and acceptance criteria\n", impl.ID, short(info.HeadSHA), impl.ID)
	fmt.Fprintf(&s, "- Any blocking findings in that `REVIEW VERDICT:` note on `%s` cite exact `file:line` and consequence; optional polish is separated under `Later:`\n", impl.ID)
	return s.String()
}

// buildReviewPassPrompt is the reviewer's brief for one round, with how many
// prior findings it carried. A fresh reviewer carries none of them and is
// told why: re-verifying someone else's list is a different job from
// reviewing the diff, and the experiment is about the second one.
func buildReviewPassPrompt(impl Task, st ReviewLoopState, round int, info reviewHeadInfo, selectedRole string, matchedSec []string, fresh bool) (string, int) {
	var s strings.Builder
	fmt.Fprintf(&s, "%s Skeptical review round %s for implementer task %s: %s\n\n", reviewHeaderPrefix, formatReviewRound(round, st.MaxRounds), impl.ID, impl.Title)
	fmt.Fprintf(&s, "- Head SHA: `%s`\n", info.HeadSHA)
	if selectedRole != "" && selectedRole != roleReviewer {
		fmt.Fprintf(&s, "- Review role: `%s`\n", selectedRole)
	}
	if len(matchedSec) > 0 {
		fmt.Fprintf(&s, "- Security-sensitive paths matched: %s\n", strings.Join(matchedSec, ", "))
	}
	if st.MaxRounds > 0 {
		fmt.Fprintf(&s, "- Retry bound: round %d of %d (escalates to needs_me if cannot_merge at cap)\n", round, st.MaxRounds)
	}
	if info.Branch != "" {
		fmt.Fprintf(&s, "- Branch: `%s`\n", info.Branch)
	}
	if info.Workdir != "" {
		fmt.Fprintf(&s, "- Worktree (read-only inspection only): `%s`\n", info.Workdir)
	}
	if info.PRURL != "" {
		fmt.Fprintf(&s, "- PR: %s\n", info.PRURL)
	}
	if desc := strings.TrimSpace(impl.Description); desc != "" {
		fmt.Fprintf(&s, "\nTarget task description & acceptance criteria:\n%s\n", desc)
	}
	prior := 0
	if fresh && round > 1 {
		s.WriteString("\nYou haven't seen this diff before, and that's deliberate: an earlier round reviewed an earlier head, and this round wants your own reading rather than a check of theirs. Don't go looking for the prior round's findings in the task's notes or the review status before you record your verdict. If a defect is still there, finding it yourself is the point; if the earlier reviewer misread something, not inheriting the misreading is the point too.\n")
	} else if len(st.Rounds) > 0 {
		prev := st.Rounds[len(st.Rounds)-1]
		if len(prev.Findings) > 0 {
			prior = len(prev.Findings)
			fmt.Fprintf(&s, "\nPrior round %s (%s) blocking findings to re-verify:\n", formatReviewRound(prev.Round, st.MaxRounds), short(prev.HeadSHA))
			for i, f := range prev.Findings {
				fmt.Fprintf(&s, "%d. %s\n", i+1, f.String())
			}
		}
	}
	s.WriteString(reviewAskPrompt(impl))
	fmt.Fprintf(&s, "\nInspect the exact commit `%s` (full diff, tests/checks, and acceptance criteria) and record your structured verdict:\n", info.HeadSHA)
	fmt.Fprintf(&s, "  quartermaster review verdict %s --head %s --verdict can_merge|cannot_merge --summary \"<concise verdict>\" [--finding \"file:line: concrete defect — consequence\"] [--later \"<non-blocking item>\"]\n", impl.ID, info.HeadSHA)
	return s.String(), prior
}

func buildReviewFeedbackPrompt(impl Task, r ReviewRound, maxRounds int) string {
	var s strings.Builder
	fmt.Fprintf(&s, "%s Skeptical review round %s for %s returned verdict: cannot merge at head %s.\n", reviewHeaderPrefix, formatReviewRound(r.Round, maxRounds), impl.ID, short(r.HeadSHA))
	fmt.Fprintf(&s, "Summary: %s\n", r.Summary)
	s.WriteString("Blocking findings:\n")
	for i, f := range r.Findings {
		fmt.Fprintf(&s, "%d. %s\n", i+1, f.String())
	}
	if len(r.Later) > 0 {
		s.WriteString("Non-blocking (Later):\n")
		for _, l := range r.Later {
			fmt.Fprintf(&s, "- %s\n", l)
		}
	}
	fmt.Fprintf(&s, "\nAddress every valid blocking finding (or reply with concrete evidence if invalid), verify tests, commit/push a new head SHA, and note the updated head for round %s", formatReviewRound(r.Round+1, maxRounds))
	if maxRounds > 0 && r.Round+1 == maxRounds {
		s.WriteString(" (final round before needs_me escalation)")
	}
	s.WriteString(".")
	fmt.Fprintf(&s, "\n\nOnce you know, say which findings were real: `quartermaster review outcome %s --round %d --real 1,2 --partial 3 --not-real 4` (numbers as listed above, any subset). A finding you fixed is real, one that pointed at the right place for the wrong reason is partial, and one the code already handled is not real. Grading your own review is imperfect and a coordinator can correct it, but nobody grading it leaves the reviewer experiment counting findings without knowing what they were worth.", impl.ID, r.Round)
	return s.String()
}

func buildReviewPassedPrompt(impl Task, r ReviewRound, maxRounds int) string {
	var s strings.Builder
	fmt.Fprintf(&s, "%s Skeptical review round %s for %s passed (can merge) at head %s: %s.", reviewHeaderPrefix, formatReviewRound(r.Round, maxRounds), impl.ID, short(r.HeadSHA), r.Summary)
	if len(r.Later) > 0 {
		fmt.Fprintf(&s, " Non-blocking Later items: %s.", strings.Join(r.Later, "; "))
	}
	s.WriteString(" Proceed to open or update the PR and follow normal CI, review, and merge policy (this internal review grants no GitHub PR approval).")
	return s.String()
}

// reviewLoopTriggerEnv injects git/event/request lookup for deterministic ticker tests.
type reviewLoopTriggerEnv struct {
	resolveHead     func(th Thread) (string, bool) // headSHA, readyForReview
	changedFiles    func(th Thread, headSHA string) ([]string, error)
	autoRequest     func(b Task, headSHA, prURL string) (ReviewRequestResult, error)
	resolveReviewer func(id string) (string, error)
	show            func(id string) (Task, error)
	held            func(id string) bool
	headless        func(id string) bool
	event           func(Event) error
	logf            func(format string, args ...any)
	// reviewerBusy reports whether a reviewer task's worker is still in a
	// turn, and whether that is known at all this pass.
	reviewerBusy func(id string) (busy, known bool)
	// orphanNoticed reports whether an orphaned round (task, key) was already
	// raised; markOrphanNoticed records that it was.
	orphanNoticed     func(task, key string) bool
	markOrphanNoticed func(task, key string)
	// orphanAttempted reports whether this ticker already tried (and
	// failed) to hand an orphaned round over itself.
	orphanAttempted     func(task, key string) bool
	markOrphanAttempted func(task, key string)
}

// drainPendingReviewerResolves completes deferred role-dir / worktree cleanup
// for closed sibling reviewer tasks whose agent was still finishing its turn
// when `can_merge` was recorded.
func drainPendingReviewerResolves(env reviewLoopTriggerEnv, now time.Time) []string {
	if env.resolveReviewer == nil {
		return nil
	}
	loops, err := listReviewLoops()
	if err != nil {
		return nil
	}
	var lines []string
	for _, item := range loops {
		if len(item.PendingResolveTasks) == 0 {
			continue
		}
		unlock, err := lockReviewLoop(item.Task)
		if err != nil {
			continue
		}
		st, ok, lerr := loadReviewLoop(item.Task)
		if lerr != nil || !ok || len(st.PendingResolveTasks) == 0 {
			unlock()
			continue
		}
		var remaining []string
		changed := false
		for _, revID := range st.PendingResolveTasks {
			if revID == "" || revID == st.Task {
				changed = true
				continue
			}
			if env.show != nil {
				rb, serr := env.show(revID)
				if serr != nil {
					if errors.Is(serr, errTaskNotFound) {
						changed = true
						continue
					}
					remaining = append(remaining, revID)
					continue
				}
				if rb.Status != StatusClosed {
					remaining = append(remaining, revID)
					continue
				}
				if roleName, rerr := taskRole(rb); rerr != nil || roleName == "" || roleName == roleImplementer {
					changed = true
					continue
				}
			}
			rmsg, rerr := env.resolveReviewer(revID)
			if rerr == nil {
				changed = true
				lines = append(lines, fmt.Sprintf("resolved finished reviewer %s for %s: %s", revID, st.Task, rmsg))
				continue
			}
			if strings.Contains(rerr.Error(), "still working") {
				remaining = append(remaining, revID)
				continue
			}
			// Do not loop forever on permanent resolve errors; log and clear.
			changed = true
			if env.logf != nil {
				env.logf("review loop %s deferred resolve %s: %v", st.Task, revID, rerr)
			}
		}
		if changed {
			st.PendingResolveTasks = remaining
			st.UpdatedAt = now
			if serr := saveReviewLoop(st); serr != nil && env.logf != nil {
				env.logf("review loop %s save pending resolves: %v", st.Task, serr)
			}
		}
		unlock()
	}
	return lines
}

// reviewRequiredGated reports whether b's review:required label holds it for
// an independent review. The review is automated, so the label always holds.
func reviewRequiredGated(cfg Config, b Task) bool {
	return b.HasLabel(reviewRequiredLabel)
}

func reviewLoopEligibleRole(name string) bool {
	return name == roleImplementer || name == roleAutoresearch
}

// checkReviewLoopsPass inspects active implementer/autoresearch threads with
// either an existing changes_requested review loop or the opt-in review:required
// label. Tasks labelled autoresearch:running are skipped so intermediate .auto/
// commits never spam review rounds. For routine non-security_paths open PRs
// that are not in an active changes_requested cycle, auto-trigger skips
// stacking a redundant intermediate reviewer when an automated PR review gate
// (or fresh current-head approval) already covers the head SHA; diffs matching
// [review] security_paths always escalate fail-closed. Whenever a new clean
// head SHA needs review (and no positive max_rounds cap has been reached), it
// automatically triggers `review request --spawn` for review:required tasks
// (head-SHA deduped, and paused while the breaker is tripped), falling back to one
// deduplicated review_needed inbox event when auto-trigger is skipped, disabled,
// or fails.
func checkReviewLoopsPass(cfg Config, env reviewLoopTriggerEnv, threads []Thread, now time.Time) []string {
	lines := drainPendingReviewerResolves(env, now)
	for _, th := range threads {
		b := th.Task
		if b.Status == StatusClosed {
			continue
		}
		if b.HasLabel(autoresearchRunningLabel) {
			continue
		}
		if role, err := cfg.resolveRoleForTask(b, ""); err != nil || !reviewLoopEligibleRole(role.Name) {
			continue
		}
		st, exists, err := loadReviewLoop(b.ID)
		if err != nil {
			if env.logf != nil {
				env.logf("review loop %s: %v", b.ID, err)
			}
			continue
		}
		if exists && st.State == reviewStatePending {
			// A pending round asks for nothing new; only check that someone
			// is still going to deliver it.
			if line := reconcileOrphanedReviewRound(cfg, env, th, st, now); line != "" {
				lines = append(lines, line)
			}
			continue
		}
		if b.Status == StatusNeedsMe {
			// An already-requested round gets its reviewer back above, but
			// a task waiting on a person doesn't start new rounds.
			continue
		}
		inChangesRequested := false
		needsCheck := false
		switch {
		case exists && st.State == reviewStateChanges && !reviewRoundCapReached(st.CurrentRound, st.MaxRounds):
			inChangesRequested = true
			needsCheck = true
		case reviewRequiredGated(cfg, b):
			if !exists || (st.State != reviewStatePending && st.State != reviewStateEscalated && !reviewRoundCapReached(st.CurrentRound, st.MaxRounds)) {
				needsCheck = true
			}
		}
		if !needsCheck {
			continue
		}

		var headSHA string
		if env.resolveHead != nil {
			var ok bool
			headSHA, ok = env.resolveHead(th)
			if !ok {
				continue
			}
		}
		headSHA = strings.ToLower(strings.TrimSpace(headSHA))
		if !fullSHA.MatchString(headSHA) {
			continue
		}
		if exists {
			if headSHA == st.LastHeadSHA || headSHA == st.PassedHeadSHA || headSHA == st.NotifiedHeadSHA || reviewLoopHasActiveVerdict(st, headSHA) {
				continue
			}
		}

		var gateReason string
		var gateConclusive bool
		if !inChangesRequested {
			gateReason, gateConclusive = automatedPRReviewGate(cfg, th, headSHA)
			if gateReason != "" {
				// While the exact same pending automated review gate is still
				// running for headSHA, skip repeating git diff every tick until
				// the check transitions to conclusive or disappears.
				if exists && !gateConclusive && st.SkippedHeadSHA == headSHA && st.SkippedGate == gateReason {
					continue
				}
				if matchesSecurityPathsForTrigger(cfg, env, th, headSHA) {
					gateReason = ""
					gateConclusive = false
				}
			}
		}

		unlock, err := lockReviewLoop(b.ID)
		if err != nil {
			continue
		}
		// Re-read under lock so concurrent review requests never race.
		cur, curExists, lerr := loadReviewLoop(b.ID)
		if lerr != nil {
			unlock()
			continue
		}
		if !curExists {
			cur = ReviewLoopState{
				Version:   reviewLoopSchemaVersion,
				Task:      b.ID,
				MaxRounds: cfg.Review.effectiveMaxRounds(),
			}
		}
		if cur.State == reviewStatePending || cur.State == reviewStateEscalated || reviewRoundCapReached(cur.CurrentRound, cur.MaxRounds) ||
			headSHA == cur.LastHeadSHA || headSHA == cur.PassedHeadSHA || headSHA == cur.NotifiedHeadSHA || reviewLoopHasActiveVerdict(cur, headSHA) {
			unlock()
			continue
		}
		if gateReason != "" && cur.State != reviewStateChanges {
			if cur.SkippedHeadSHA == headSHA && cur.SkippedGate == gateReason {
				unlock()
				continue
			}
			cur.SkippedHeadSHA = headSHA
			cur.SkippedGate = gateReason
			if gateConclusive {
				cur.NotifiedHeadSHA = headSHA
			}
			cur.UpdatedAt = now
			if err := saveReviewLoop(cur); err != nil {
				unlock()
				if env.logf != nil {
					env.logf("review loop %s save: %v", b.ID, err)
				}
				continue
			}
			unlock()
			lines = append(lines, fmt.Sprintf("skipped redundant review for %s at %s (%s)", b.ID, short(headSHA), gateReason))
			continue
		}
		cur.NotifiedHeadSHA = headSHA
		cur.SkippedHeadSHA = ""
		cur.SkippedGate = ""
		cur.UpdatedAt = now
		if err := saveReviewLoop(cur); err != nil {
			unlock()
			if env.logf != nil {
				env.logf("review loop %s save: %v", b.ID, err)
			}
			continue
		}
		unlock()

		var autoSkip string
		if cfg.Review.autoTriggerEnabled() && reviewRequiredGated(cfg, b) && env.autoRequest != nil {
			switch {
			case env.held != nil && env.held(b.ID):
				autoSkip = "task is on hold"
			case env.headless != nil && env.headless(b.ID):
				autoSkip = "headless-owned task"
			default:
				prURL := ""
				if th.PR != nil && th.PR.State == "OPEN" {
					prURL = th.PR.URL
				}
				reqRes, reqErr := env.autoRequest(b, headSHA, prURL)
				if reqErr == nil {
					lines = append(lines, "auto-triggered: "+reqRes.Message)
					continue
				}
				autoSkip = reqErr.Error()
				if env.logf != nil {
					env.logf("review loop %s auto-trigger skipped: %v", b.ID, reqErr)
				}
			}
		}

		nextRound := cur.CurrentRound + 1
		roundStr := formatReviewRound(nextRound, cur.MaxRounds)
		summary := fmt.Sprintf("%s has new head %s ready for skeptical review round %s; run `quartermaster review request %s --head %s --spawn`",
			b.ID, short(headSHA), roundStr, b.ID, headSHA)
		if cur.ReviewerTask != "" {
			summary = fmt.Sprintf("%s has new head %s ready for skeptical review round %s (reviewer %s); run `quartermaster review request %s --head %s`",
				b.ID, short(headSHA), roundStr, cur.ReviewerTask, b.ID, headSHA)
		}
		if autoSkip != "" {
			summary += fmt.Sprintf(" (auto-trigger skipped: %s)", shortTitle(autoSkip, 120))
		}
		if env.event != nil {
			if err := env.event(Event{
				Task:    b.ID,
				Kind:    EventReviewNeeded,
				Summary: summary,
				At:      now,
				Clears:  &InboxCondition{Kind: "review_needed", Task: b.ID, Key: headSHA},
			}); err != nil {
				if env.logf != nil {
					env.logf("review loop %s event: %v", b.ID, err)
				}
				continue
			}
		}
		lines = append(lines, summary)
	}
	return lines
}

// reconcileOrphanedReviewRound hands a pending round whose reviewer closed or
// vanished without a verdict to a fresh reviewer, through the same auto-trigger
// path and guards as a new head. When it may not do that on its own, it raises
// one review_needed inbox item naming the orphaned round, which clears once
// the round is handed over or decided. A closed reviewer whose worker is still
// in a turn is left alone: pi delivers a queued prompt before it settles, so
// that worker may yet record the verdict.
func reconcileOrphanedReviewRound(cfg Config, env reviewLoopTriggerEnv, th Thread, st ReviewLoopState, now time.Time) string {
	b := th.Task
	r, rev, ok := pendingReviewRound(st)
	if !ok || rev == "" || env.reviewerBusy == nil {
		return ""
	}
	why, gone := taskGone(env.show, rev)
	if !gone {
		return ""
	}
	if busy, known := env.reviewerBusy(rev); busy || !known {
		return ""
	}
	if r.RequestedAt.After(now) {
		// The round landed after this pass observed the workers, so that
		// observation says nothing about its reviewer. The next pass sees both.
		return ""
	}
	key := reviewOrphanKey(r.HeadSHA, rev)

	var autoSkip string
	if cfg.Review.autoTriggerEnabled() && env.autoRequest != nil && (reviewRequiredGated(cfg, b) || slices.Contains(st.SpawnedReviewers, rev)) {
		switch {
		case env.held != nil && env.held(b.ID):
			autoSkip = "task is on hold"
		case env.headless != nil && env.headless(b.ID):
			autoSkip = "headless-owned task"
		case env.orphanAttempted != nil && env.orphanAttempted(b.ID, key):
			// One try a ticker process. A request that fails after creating
			// the reviewer task (dispatch refusing, say) saves no loop
			// state, so retrying every tick would mint a reviewer task
			// every tick. The inbox item below carries the manual command,
			// and a restarted ticker tries once more.
			autoSkip = "an earlier hand-over attempt failed"
		default:
			prURL := r.PRURL
			if th.PR != nil && th.PR.State == "OPEN" {
				prURL = th.PR.URL
			}
			res, err := env.autoRequest(b, r.HeadSHA, prURL)
			if err == nil && !res.Deduplicated {
				return "auto-triggered: " + res.Message
			}
			if env.markOrphanAttempted != nil {
				env.markOrphanAttempted(b.ID, key)
			}
			if err != nil {
				autoSkip = err.Error()
			} else {
				autoSkip = res.Message
			}
			if env.logf != nil {
				env.logf("review loop %s orphaned round auto-trigger skipped: %s", b.ID, autoSkip)
			}
		}
	}

	if env.orphanNoticed != nil && env.orphanNoticed(b.ID, key) {
		return ""
	}
	summary := fmt.Sprintf("%s review round %s at %s is pending, but reviewer %s %s without a verdict; run `%s review request %s --head %s --spawn` to hand it to a fresh reviewer",
		b.ID, formatReviewRound(r.Round, st.MaxRounds), short(r.HeadSHA), rev, why, toolName, b.ID, r.HeadSHA)
	if autoSkip != "" {
		summary += fmt.Sprintf(" (auto-trigger skipped: %s)", shortTitle(autoSkip, 120))
	}
	if env.event != nil {
		if err := env.event(Event{
			Task:    b.ID,
			Kind:    EventReviewNeeded,
			Summary: summary,
			At:      now,
			Clears:  &InboxCondition{Kind: inboxReviewOrphaned, Task: b.ID, Key: key},
		}); err != nil {
			if env.logf != nil {
				env.logf("review loop %s event: %v", b.ID, err)
			}
			return ""
		}
	}
	if env.markOrphanNoticed != nil {
		env.markOrphanNoticed(b.ID, key)
	}
	return summary
}

// reviewOrphansNoticed remembers, for this ticker process, the orphaned rounds
// it already raised, so dismissing the inbox item does not re-raise it every
// tick. The pending inbox item covers a restart.
var reviewOrphansNoticed, reviewOrphansAttempted sync.Map

func liveReviewOrphanNoticed(task, key string) bool {
	if _, ok := reviewOrphansNoticed.Load(task + "\x00" + key); ok {
		return true
	}
	items, err := readInbox()
	if err != nil {
		return false
	}
	for _, it := range items {
		if it.Task == task && it.Clears != nil && it.Clears.Kind == inboxReviewOrphaned && it.Clears.Key == key {
			reviewOrphansNoticed.Store(task+"\x00"+key, struct{}{})
			return true
		}
	}
	return false
}

// reviewerAgentBusy answers reviewLoopTriggerEnv.reviewerBusy from one tick's
// agent observation. A native pi worker absent from it is known to be gone
// even when Herdr's list was incomplete.
func reviewerAgentBusy(agents map[string]Agent, agentsComplete bool, exists func(string) bool) func(id string) (bool, bool) {
	return func(id string) (bool, bool) {
		if a, ok := agents[agentName(id)]; ok {
			return reviewWorkerRunning(a.Status), true
		}
		return false, agentsComplete || (agents != nil && exists != nil && exists(id))
	}
}

func (t Ticker) checkReviewLoops(threads []Thread, agents map[string]Agent, agentsComplete bool, now time.Time) {
	env := reviewLoopTriggerEnv{
		resolveHead: func(th Thread) (string, bool) {
			if sha, ok := resolveOpenPRReviewHead(th); ok {
				return sha, true
			}
			if th.PR != nil && th.PR.State == "OPEN" {
				return "", false
			}
			// Pre-PR worktree head triggers only when the worker is at rest
			// with a clean working tree and at least one commit ahead of base
			// so we never review half-edited files or freshly cut empty branches.
			if th.Agent == nil || !agentReady(th.Agent) {
				return "", false
			}
			wt, _, err := linkedWorktree(t.cfg, t.herdr, th.Task)
			if err != nil || wt == nil || !gitWorktreeClean(wt.Path) {
				return "", false
			}
			sha, err := gitHeadSHA(wt.Path)
			if err != nil {
				return "", false
			}
			if !gitWorktreeHasCommitsAhead(wt.Path, t.cfg.BaseBranch, sha) {
				return "", false
			}
			return sha, true
		},
		changedFiles: func(th Thread, headSHA string) ([]string, error) {
			info := reviewHeadInfo{HeadSHA: headSHA}
			if wt, _, err := linkedWorktree(t.cfg, t.herdr, th.Task); err == nil && wt != nil {
				info.Workdir = wt.Path
			}
			return liveChangedFiles(t.cfg, th.Task, info)
		},
		autoRequest: func(b Task, headSHA, prURL string) (ReviewRequestResult, error) {
			return requestReview(t.cfg, liveReviewLoopEnv(t.cfg, t.herdr), b.ID, ReviewRequestOpts{
				HeadSHA:       headSHA,
				PRURL:         prURL,
				SpawnReviewer: true,
				By:            "ticker",
			})
		},
		resolveReviewer: func(id string) (string, error) {
			return resolve(t.cfg, t.herdr, id, false)
		},
		show: t.tasks.Show,
		held: func(id string) bool {
			_, ok := isJobHeld(id)
			return ok
		},
		headless:      headlessOwned,
		event:         writeEvent,
		logf:          t.log.Printf,
		reviewerBusy:  reviewerAgentBusy(agents, agentsComplete, rpcExists),
		orphanNoticed: liveReviewOrphanNoticed,
		markOrphanNoticed: func(task, key string) {
			reviewOrphansNoticed.Store(task+"\x00"+key, struct{}{})
		},
		orphanAttempted: func(task, key string) bool {
			_, ok := reviewOrphansAttempted.Load(task + "\x00" + key)
			return ok
		},
		markOrphanAttempted: func(task, key string) {
			reviewOrphansAttempted.Store(task+"\x00"+key, struct{}{})
		},
	}
	for _, line := range checkReviewLoopsPass(t.cfg, env, threads, now) {
		t.log.Printf("review loop: %s", line)
	}
}

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, "; ") }
func (s *stringListFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

const reviewUsage = `usage:
  quartermaster review request <task> [--head <40-sha>] [--pr <url>] [--reviewer <rev-task>] [--spawn] [--agent K] [--max-rounds N] [--reset] [--by WHO] [--json]
  quartermaster review verdict <task> (--file <json|-> | --verdict can_merge|cannot_merge --head <40-sha> --summary "..." [--finding "file:line: defect — consequence"]... [--later "..."]...) [--by WHO] [--no-route] [--json]
  quartermaster review status [<task>] [--json]
  quartermaster review ask <task> "<question>" --flagging "<the finding as you'd write it>" [--default "..."] [--within 30m] [--key K] [--json]
  quartermaster review answer <msg-id> "<the constraint, or a concession>" [--key K] [--json]
  quartermaster review outcome <task> --round N [--real 1,2] [--partial 3] [--not-real 4] [--by WHO] [--note "..."]
  quartermaster review experiment [--since 7d] [--json]`

func reviewCmd(cfg Config, env reviewLoopEnv, args []string, stdin io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(reviewUsage)
	}
	sub, rest := args[0], args[1:]
	if sub == "ask" || sub == "answer" {
		if env.questions == nil {
			return fmt.Errorf("%w: reviewer questions aren't available in this environment", errReviewLoop)
		}
		return reviewQuestionCmd(*env.questions, args, out)
	}
	switch sub {
	case "request", "start":
		fs := flag.NewFlagSet("review request", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		head := fs.String("head", "", "40-character head commit SHA to review")
		prU := fs.String("pr", "", "pull request URL (optional)")
		reviewer := fs.String("reviewer", "", "existing role:reviewer task ID")
		spawn := fs.Bool("spawn", false, "create and dispatch a worktree-free role:reviewer task if none is linked")
		agent := fs.String("agent", "", "agent kind override for spawned reviewer")
		maxRounds := fs.Int("max-rounds", 0, "max ping-pong rounds before escalating to needs_me (0 = uncapped, default 0)")
		reset := fs.Bool("reset", false, "reset round counter and escalation state (requires --by human/<operator>)")
		by := fs.String("by", "coordinator", "actor requesting review (coordinator, inbox-runner, human)")
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, reviewUsage)
		}
		if len(pos) != 1 {
			return errors.New(reviewUsage)
		}
		maxRoundsSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "max-rounds" {
				maxRoundsSet = true
			}
		})
		res, err := requestReview(cfg, env, pos[0], ReviewRequestOpts{
			HeadSHA:       *head,
			PRURL:         *prU,
			ReviewerTask:  *reviewer,
			SpawnReviewer: *spawn,
			Agent:         *agent,
			MaxRounds:     *maxRounds,
			MaxRoundsSet:  maxRoundsSet,
			Reset:         *reset,
			By:            *by,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return writePrettyJSON(out, res)
		}
		fmt.Fprintln(out, res.Message)
		return nil

	case "verdict":
		fs := flag.NewFlagSet("review verdict", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		filePath := fs.String("file", "", "JSON verdict payload file or - for stdin")
		verdict := fs.String("verdict", "", "can_merge or cannot_merge")
		head := fs.String("head", "", "40-character reviewed head commit SHA")
		summary := fs.String("summary", "", "concise verdict summary")
		var findingsFlag stringListFlag
		fs.Var(&findingsFlag, "finding", "blocking finding (repeatable): 'file:line: defect — consequence'")
		var laterFlag stringListFlag
		fs.Var(&laterFlag, "later", "non-blocking polish item (repeatable)")
		by := fs.String("by", roleReviewer, "actor recording verdict (reviewer, coordinator, human)")
		noRoute := fs.Bool("no-route", false, "record verdict without calling tell on the implementer")
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, reviewUsage)
		}
		if len(pos) != 1 {
			return errors.New(reviewUsage)
		}
		var in ReviewVerdictInput
		if *filePath != "" {
			var raw []byte
			if *filePath == "-" {
				raw, err = io.ReadAll(stdin)
			} else {
				raw, err = os.ReadFile(*filePath)
			}
			if err != nil {
				return err
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				return fmt.Errorf("%w: invalid verdict JSON: %v", errReviewLoop, err)
			}
		}
		if *verdict != "" {
			in.Verdict = *verdict
		}
		if *head != "" {
			in.HeadSHA = *head
		}
		if *summary != "" {
			in.Summary = *summary
		}
		for _, raw := range findingsFlag {
			f, err := parseFindingFlag(raw)
			if err != nil {
				return err
			}
			in.Findings = append(in.Findings, f)
		}
		in.Later = append(in.Later, laterFlag...)
		if in.By == "" || *by != roleReviewer {
			in.By = *by
		}
		if *noRoute {
			in.NoRoute = true
		}
		if env.cfg.Operator == "" && cfg.Operator != "" {
			env.cfg.Operator = cfg.Operator
		}
		if env.cfg.Review.MaxRounds == 0 && cfg.Review.MaxRounds > 0 {
			env.cfg.Review.MaxRounds = cfg.Review.MaxRounds
		}
		res, err := recordReviewVerdict(env, pos[0], in)
		if err != nil {
			return err
		}
		if *asJSON {
			return writePrettyJSON(out, res)
		}
		fmt.Fprintln(out, res.Message)
		return nil

	case "status":
		fs := flag.NewFlagSet("review status", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, reviewUsage)
		}
		if len(pos) > 1 {
			return errors.New(reviewUsage)
		}
		if len(pos) == 1 {
			st, ok, err := loadReviewLoop(pos[0])
			if err != nil {
				return err
			}
			if !ok {
				if *asJSON {
					return writePrettyJSON(out, ReviewLoopState{Version: reviewLoopSchemaVersion, Task: pos[0], MaxRounds: cfg.Review.effectiveMaxRounds()})
				}
				fmt.Fprintf(out, "%s: no review loop recorded\n", pos[0])
				return nil
			}
			problem, _ := pendingReviewerProblem(env, st)
			if *asJSON {
				return writePrettyJSON(out, reviewLoopStatus{st, problem})
			}
			writeReviewLoopStatusText(out, st)
			if problem != "" {
				fmt.Fprintf(out, "orphaned: %s\n", problem)
			}
			return nil
		}
		loops, err := listReviewLoops()
		if err != nil {
			return err
		}
		problems := make([]string, len(loops))
		for i, st := range loops {
			problems[i], _ = pendingReviewerProblem(env, st)
		}
		if *asJSON {
			list := make([]reviewLoopStatus, 0, len(loops))
			for i, st := range loops {
				list = append(list, reviewLoopStatus{st, problems[i]})
			}
			return writePrettyJSON(out, list)
		}
		if len(loops) == 0 {
			fmt.Fprintln(out, "(no active review loops)")
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TASK\tSTATE\tROUND\tHEAD\tREVIEWER")
		var orphaned []string
		for i, st := range loops {
			state := st.State
			head := short(st.LastHeadSHA)
			if state == "" && st.SkippedHeadSHA != "" {
				state = "skipped_gate"
				head = short(st.SkippedHeadSHA)
			}
			if problems[i] != "" {
				state += "!"
				orphaned = append(orphaned, st.Task+": "+problems[i])
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				st.Task, orDash(state), formatReviewRound(st.CurrentRound, st.MaxRounds), orDash(head), orDash(st.ReviewerTask))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		for _, line := range orphaned {
			fmt.Fprintf(out, "! %s\n", line)
		}
		return nil

	case "outcome":
		fs := flag.NewFlagSet("review outcome", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		round := fs.Int("round", 0, "round whose findings these are")
		real := fs.String("real", "", "finding numbers that turned out real, comma-separated")
		partial := fs.String("partial", "", "finding numbers that pointed at the right place for the wrong reason")
		notReal := fs.String("not-real", "", "finding numbers the code already handled")
		by := fs.String("by", "implementer", "who graded them")
		note := fs.String("note", "", "why, in a line")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, reviewUsage)
		}
		if len(pos) != 1 || *round < 1 {
			return errors.New(reviewUsage)
		}
		msg, err := recordFindingOutcomes(env, pos[0], *round, map[string]string{
			findingReal: *real, findingPartial: *partial, findingNotReal: *notReal,
		}, *by, *note)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, msg)
		return nil

	case "experiment":
		fs := flag.NewFlagSet("review experiment", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		sinceArg := fs.String("since", "7d", "window: Nh, Nd or YYYY-MM-DD")
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil || len(pos) != 0 {
			return errors.New(reviewUsage)
		}
		if env.readJournal == nil {
			return errors.New("review experiment: no journal is wired in this environment")
		}
		now := env.clock()
		since, err := parseSince(*sinceArg, now)
		if err != nil {
			return err
		}
		recs, err := env.readJournal(since)
		if err != nil {
			return err
		}
		var sessions tokenSessionRecords
		if env.tokenSessions != nil && slices.ContainsFunc(recs, func(r journalRecord) bool {
			return r.Kind == journalReview && r.Action == "round_request"
		}) {
			sessions = env.tokenSessions(since)
		}
		rep := summarizeReviewExperiment(recs, since, sessions)
		if *asJSON {
			return writePrettyJSON(out, rep)
		}
		var b strings.Builder
		renderReviewExperiment(&b, rep)
		_, err = io.WriteString(out, b.String())
		return err

	default:
		return fmt.Errorf("unknown review command %q\n%s", sub, reviewUsage)
	}
}

// recordFindingOutcomes journals which of a round's findings turned out real.
// It validates against the loop's own state, so a mistyped round or finding
// number fails here instead of quietly skewing the experiment, and a later
// record for the same finding wins in the report.
func recordFindingOutcomes(env reviewLoopEnv, id string, round int, graded map[string]string, by, note string) (string, error) {
	if env.journal == nil {
		return "", fmt.Errorf("%w: no journal is wired in this environment", errReviewLoop)
	}
	st, ok, err := loadReviewLoop(id)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: %s has no review loop recorded", errReviewLoop, id)
	}
	var target *ReviewRound
	for i := range st.Rounds {
		if st.Rounds[i].Round == round {
			target = &st.Rounds[i]
		}
	}
	if target == nil {
		return "", fmt.Errorf("%w: %s has no round %d", errReviewLoop, id, round)
	}
	if len(target.Findings) == 0 {
		return "", fmt.Errorf("%w: %s round %d recorded no blocking findings to grade", errReviewLoop, id, round)
	}
	seen := map[int]string{}
	var records []reviewOutcomeRecord
	for _, outcome := range []string{findingReal, findingPartial, findingNotReal} {
		for _, raw := range strings.Split(graded[outcome], ",") {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > len(target.Findings) {
				return "", fmt.Errorf("%w: finding %q isn't one of round %d's %d findings", errReviewLoop, raw, round, len(target.Findings))
			}
			if prev, dup := seen[n]; dup {
				return "", fmt.Errorf("%w: finding %d is graded both %s and %s", errReviewLoop, n, prev, outcome)
			}
			seen[n] = outcome
			records = append(records, reviewOutcomeRecord{
				Round: round, HeadSHA: target.HeadSHA, Finding: n, Outcome: outcome,
				By: strings.TrimSpace(by), Note: strings.TrimSpace(note),
			})
		}
	}
	if len(records) == 0 {
		return "", fmt.Errorf("%w: grade at least one finding with --real, --partial or --not-real", errReviewLoop)
	}
	now := env.clock()
	for _, rec := range records {
		if err := env.journal(reviewJournal(id, "finding_outcome", rec, now, true)); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("recorded %d finding outcome(s) for %s round %d at %s", len(records), id, round, short(target.HeadSHA)), nil
}

// reviewLoopStatus is one loop as `review status --json` prints it: the saved
// state plus, for a pending round nobody is reviewing, why.
type reviewLoopStatus struct {
	ReviewLoopState
	PendingReviewerProblem string `json:"pending_reviewer_problem,omitempty"`
}

// MarshalJSON keeps the state's compat encoding (the embedded MarshalJSON
// would otherwise stand in for the whole value) and appends the problem.
func (s reviewLoopStatus) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(s.ReviewLoopState)
	if err != nil || s.PendingReviewerProblem == "" {
		return b, err
	}
	problem, err := json.Marshal(s.PendingReviewerProblem)
	if err != nil {
		return nil, err
	}
	b = bytes.TrimRight(b, " \n")
	if len(b) < 2 || b[len(b)-1] != '}' {
		return nil, fmt.Errorf("review loop status: unexpected state encoding")
	}
	out := append([]byte{}, b[:len(b)-1]...)
	if len(b) > 2 {
		out = append(out, ',')
	}
	out = append(out, `"pending_reviewer_problem":`...)
	out = append(out, problem...)
	return append(out, '}'), nil
}

func writeReviewLoopStatusText(w io.Writer, st ReviewLoopState) {
	statusMessages, _ := listMessages()
	fmt.Fprintf(w, "task:     %s\n", st.Task)
	fmt.Fprintf(w, "state:    %s\n", orDash(st.State))
	fmt.Fprintf(w, "rounds:   %s\n", formatReviewRound(st.CurrentRound, st.MaxRounds))
	if st.MaxRounds > 0 {
		rem := st.MaxRounds - st.CurrentRound
		if rem < 0 {
			rem = 0
		}
		fmt.Fprintf(w, "cap:      %d rounds (remaining: %d; escalates to needs_me at cap)\n", st.MaxRounds, rem)
	} else {
		fmt.Fprintln(w, "cap:      uncapped (set [review] max_rounds or --max-rounds N to cap)")
	}
	if st.LastHeadSHA != "" {
		fmt.Fprintf(w, "head:     %s\n", st.LastHeadSHA)
	}
	if st.PassedHeadSHA != "" {
		fmt.Fprintf(w, "passed:   %s\n", st.PassedHeadSHA)
	}
	if st.SkippedHeadSHA != "" {
		fmt.Fprintf(w, "skipped:  @%s (%s)\n", short(st.SkippedHeadSHA), orDash(st.SkippedGate))
	}
	if st.ReviewerTask != "" {
		if st.ReviewerRole != "" && st.ReviewerRole != roleReviewer {
			fmt.Fprintf(w, "reviewer: %s (role:%s)\n", st.ReviewerTask, st.ReviewerRole)
		} else {
			fmt.Fprintf(w, "reviewer: %s\n", st.ReviewerTask)
		}
	}
	if len(st.PendingResolveTasks) > 0 {
		fmt.Fprintf(w, "cleanup:  pending resolve (%s)\n", strings.Join(st.PendingResolveTasks, ", "))
	}
	if st.EscalatedWhy != "" {
		fmt.Fprintf(w, "escalated: %s\n", st.EscalatedWhy)
	}
	for _, r := range st.Rounds {
		v := r.Verdict
		if v == "" {
			v = "pending"
		}
		fmt.Fprintf(w, "  round %s @%s [%s]", formatReviewRound(r.Round, st.MaxRounds), short(r.HeadSHA), v)
		if r.ReviewerRole != "" && r.ReviewerRole != roleReviewer {
			fmt.Fprintf(w, " [role:%s]", r.ReviewerRole)
		}
		if r.Summary != "" {
			fmt.Fprintf(w, " — %s", r.Summary)
		}
		fmt.Fprintln(w)
		if len(r.MatchedSecurityPaths) > 0 {
			fmt.Fprintf(w, "    security paths: %s\n", strings.Join(r.MatchedSecurityPaths, ", "))
		}
		for i, f := range r.Findings {
			fmt.Fprintf(w, "    %d. %s\n", i+1, f.String())
		}
		if note := reviewExchangeNote(statusMessages, st.Task, r); note != "" {
			fmt.Fprintln(w, "  "+strings.TrimSpace(note))
		}
	}
}

func writePrettyJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// `quartermaster review`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "review", documented: true, Run: func(env commandEnv, args []string) error {
		return reviewCmd(env.Cfg, liveReviewLoopEnv(env.Cfg, env.Herdr), args, env.Stdin, env.Stdout)
	}})
}
