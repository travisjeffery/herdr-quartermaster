package main

import (
	"encoding/json"
	"fmt"
	"time"
)

// A long-lived pi session (the background coordinator, the desk daemon)
// otherwise compacts only near the routed model's window, minus pi's
// reserveTokens: hundreds of thousands of tokens on a large-window model.
// Every turn re-reads the whole context, so the average turn costs about half
// that threshold. The supervisors ask pi to compact, between turns, once the
// context passes a smaller budget instead. Everything a coordinator needs
// later is durable outside the conversation (tasks, notes, memories), so a
// summary loses little.

// defaultPiCompactAtTokens is the budget when the config leaves it at 0.
const defaultPiCompactAtTokens = 100_000

// minPiCompactAtTokens keeps a budget above what a fresh compaction leaves
// (system prompt, tools, skills, summary and pi's kept recent turns).
const minPiCompactAtTokens = 40_000

// piCompactCooldown spaces requested compactions so a failure or a floor
// above the budget cannot make every turn a compaction.
const piCompactCooldown = 10 * time.Minute

// piCompactTimeout bounds one requested compaction, which summarizes the
// whole context with the routed model.
const piCompactTimeout = 10 * time.Minute

// piCompactBudget resolves a configured compact_at_tokens: 0 is the default
// and a negative value turns supervisor compaction off.
func piCompactBudget(configured int) int {
	switch {
	case configured < 0:
		return 0
	case configured == 0:
		return defaultPiCompactAtTokens
	default:
		return configured
	}
}

// piCompactor decides when a supervisor asks pi to compact.
type piCompactor struct {
	budget    int       // tokens; 0 disables
	lastAt    time.Time // when the last requested compaction started
	lastAfter int       // pi's estimate of the context it left
}

// due reports whether a settled session holding tokens should compact now.
// When a compaction leaves more than half the budget (a large system prompt
// or recent turns), the threshold rises to twice that floor so compactions
// stay worth their cost.
func (c *piCompactor) due(tokens int, now time.Time) bool {
	if c == nil || c.budget <= 0 || tokens <= 0 {
		return false
	}
	if !c.lastAt.IsZero() && now.Sub(c.lastAt) < piCompactCooldown {
		return false
	}
	return tokens >= max(c.budget, 2*c.lastAfter)
}

// The summary is re-read on every later turn, so the supervisors ask for a
// short one that points at durable records rather than restating them.
const (
	coordinatorCompactInstructions = "Keep the summary short (under 800 words). Quartermaster's stores hold the durable state: tasks and their notes, delegations, memories, the inbox. Do not restate what they hold; point to it by id (task ids, delegation ids, PR numbers). Keep only what exists nowhere else: open delegations and where each stands, decisions made and why, commitments in flight, and anything you were about to do next."
	deskCompactInstructions        = "Keep the summary short (under 800 words). Quartermaster's stores hold the durable state: tasks and their notes, delegations, memories, the inbox. Do not restate what they hold; point to it by id (task ids, delegation ids, PR numbers). Keep what the operator asked for and still expects, their stated preferences and decisions, what was delegated and to which delegation, and anything promised but not yet done."
	// The worker's summary is its progress note: the task, its notes, the
	// worktree and the branch hold the rest.
	workerCompactInstructions = "Write a short progress note (under 800 words) for continuing this task in the same worktree and branch. The task and its notes, the git history and the working tree are durable; point to them (task id, branch, commit, PR number, file paths) instead of restating them. Keep: what is done and how it was verified, what is in progress and the exact next step, decisions made and why, commands or checks still to run, open questions and who they wait on, and anything you were told not to do."
)

// compactWorkerIfDue runs after a pi-rpc worker's turn settles (epoch is its
// Seq then). Once the session's context passes the [workers] budget it asks
// pi to compact, steered to keep a progress note, but only at a safe point:
// pi is settled (no tool call can be running), nothing is admitted or queued,
// no question or dialog is open (phase idle, task not needs_me), and the
// worker is not parked or stopping. pi's compact aborts a running turn, so
// none of that may change before it is asked. While it compacts the worker
// reads as working and refuses prompts before any receipt (pi would reject
// them), so a sender sees "not sent" and tries again.
func (s *rpcSupervisor) compactWorkerIfDue(epoch int64) {
	s.promptMu.Lock() // nothing is admitted while this decides
	admitting := true
	release := func() {
		if admitting {
			s.promptMu.Unlock()
			admitting = false
		}
	}
	defer release()
	s.mu.Lock()
	ready := s.compactReadyLocked(epoch)
	p, id, file := s.proc, s.status.SessionID, s.status.SessionFile
	s.mu.Unlock()
	if !ready || p == nil || rpcParked(s.worker.Task) {
		return
	}
	u, ok := piContextTokens(p, id, file)
	if !ok || u.Tokens == nil {
		return
	}
	tokens, now := *u.Tokens, time.Now()
	s.mu.Lock()
	due := s.compactor.due(tokens, now)
	s.mu.Unlock()
	if !due {
		return
	}
	if status, err := s.workerTaskStatus(); err != nil || status == StatusNeedsMe || status == StatusClosed {
		return // a question waits on an answer, or the task is unreadable
	}
	s.mu.Lock()
	if !s.compactReadyLocked(epoch) || s.proc != p {
		s.mu.Unlock()
		return
	}
	s.compacting, s.status.Compacting = true, true
	s.compactor.lastAt = now
	s.phaseLocked("working")
	_ = s.saveLocked()
	s.mu.Unlock()
	release()

	after, err := requestPiCompact(p, piCompactTimeout, workerCompactInstructions)

	s.mu.Lock()
	s.compacting, s.status.Compacting = false, false
	if err == nil {
		s.compactor.lastAfter = after
	}
	if s.status.Phase == "working" && s.status.Seq == epoch && s.status.Error == "" {
		s.phaseLocked("idle")
	}
	_ = s.saveLocked()
	budget := s.compactor.budget
	s.mu.Unlock()
	note := fmt.Sprintf("CONTEXT: compacted the pi-rpc worker session at %d tokens (budget %d) to about %d, keeping a progress note; same session, worktree and branch ([workers] fresh_context).", tokens, budget, after)
	if err != nil {
		note = fmt.Sprintf("CONTEXT: compacting the pi-rpc worker session at %d tokens (budget %d) failed: %v. It continues uncompacted and is tried again after %s.", tokens, budget, err, piCompactCooldown)
	}
	_ = s.noteWorkerTask(note)
}

// compactReadyLocked reports whether the worker is still settled at epoch
// with nothing admitted, queued or waiting. The caller holds s.mu.
func (s *rpcSupervisor) compactReadyLocked(epoch int64) bool {
	return s.compactor.budget > 0 && !s.stopping && !s.compacting && s.status.Error == "" &&
		s.status.Phase == "idle" && s.status.Seq == epoch && !s.steeringQueued && !s.steeringInFlight
}

func (s *rpcSupervisor) workerTaskStatus() (string, error) {
	if s.taskStatus != nil {
		return s.taskStatus(s.worker.Task)
	}
	b, err := (Tasks{}).Show(s.worker.Task)
	return b.Status, err
}

func (s *rpcSupervisor) noteWorkerTask(text string) error {
	if s.noteTask != nil {
		return s.noteTask(s.worker.Task, text)
	}
	return (Tasks{actor: "quartermaster"}).Note(s.worker.Task, text)
}

// requestPiCompact asks pi to compact its session, steering the summary with
// instructions, and waits for the result. It returns pi's estimate of the
// tokens left after compacting.
func requestPiCompact(p *rpcProcess, timeout time.Duration, instructions string) (int, error) {
	var fields map[string]any
	if instructions != "" {
		fields = map[string]any{"customInstructions": instructions}
	}
	rec, err := p.call("compact-"+rpcID(), "compact", fields, timeout)
	if err != nil {
		return 0, err
	}
	var res struct {
		After int `json:"estimatedTokensAfter"`
	}
	_ = json.Unmarshal(rec.Data, &res)
	return res.After, nil
}

// piContextTokens reads the session's current context size from pi, or
// returns false when pi does not report it for the expected session.
func piContextTokens(p *rpcProcess, id, file string) (execUsage, bool) {
	rec, err := p.call("context-"+rpcID(), "get_session_stats", nil, time.Second)
	var st struct {
		SessionID   string    `json:"sessionId"`
		SessionFile string    `json:"sessionFile"`
		Usage       execUsage `json:"contextUsage"`
	}
	if err != nil || json.Unmarshal(rec.Data, &st) != nil || st.SessionID != id || st.SessionFile != file {
		return execUsage{}, false
	}
	return st.Usage, st.Usage.Tokens != nil
}
