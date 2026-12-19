package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/protocol"
	"golang.org/x/term"
)

// Decision locators let `quartermaster board --decision <dec-id>` open the
// Decision Queue on one exact pending needs_me question. The locator is the
// opaque legacy decision id GET /v1/decisions already reports
// (legacyDecisionID over the installation lineage, the task and the
// question's hash), so it names a question without carrying its text,
// options, class or any answer.
//
// It is navigation only. Holding a locator authorizes nothing: it moves the
// queue cursor and nothing else. No option is picked, no text is filled in,
// nothing is sent to a worker or written to the task, and no tap link is
// minted or spent. Answering still takes the board's own keys and confirm
// step, which answers the question as it reads then, exactly as without a
// locator. This adds no HTTP route and no way to answer: the board is a
// same-UID surface, and a located decision is no more verified than any
// other board answer.
//
// A locator that does not name exactly one live question refuses before the
// board opens, and never falls back to the task's current question: one that
// is unknown, answered, edited (its hash changed), waiting behind a RUN:
// command, or on a task whose worker is working again or also waits at an
// approval prompt. Approval prompts themselves are not located; their hash
// lives on the worker's screen.

// decisionPin is the question a locator named when the board opened: the
// task, and the hash its notes had then.
type decisionPin struct {
	locator string
	task    string
	hash    string
}

var errDecisionHeadless = errors.New("board --decision needs an interactive terminal; nothing opened")

// locatableQuestion is the needs_me question on r that a decision locator can
// name, with the reason it cannot when r has one that is not open to answer.
// ok is false and reason empty when r has no question at all.
func locatableQuestion(r boardRow) (q NeedsMeQuestion, reason string, ok bool) {
	if r.header != "" || r.task.Status != StatusNeedsMe {
		return NeedsMeQuestion{}, "", false
	}
	notes := r.task.Notes
	q, ok = parseTappableNeedsMeQuestion(boardQuestionNotes(notes))
	if !ok {
		return NeedsMeQuestion{}, "", false
	}
	switch {
	case r.agent != nil && r.agent.Status == "working":
		return q, "its worker is working again", false
	case r.agent != nil && r.agent.Status == "blocked":
		return q, "its worker also waits at an approval prompt", false
	case hasPendingRun(notes):
		return q, "a RUN: command is pending on it", false
	}
	return q, "", true
}

// resolveDecisionLocator finds the one live needs_me question among rows whose
// legacy decision id is locator. It never picks a replacement: no match, a
// match that is not open to answer, or more than one match is an error.
func resolveDecisionLocator(rows []boardRow, lineage, locator string) (decisionPin, error) {
	var hits []decisionPin
	for _, r := range rows {
		q, reason, ok := locatableQuestion(r)
		if !ok && reason == "" {
			continue
		}
		if legacyDecisionID(lineage, "question", r.task.ID, q.Hash) != locator {
			continue
		}
		if !ok {
			return decisionPin{}, fmt.Errorf("decision %s on %s: %s; nothing opened", locator, r.task.ID, reason)
		}
		hits = append(hits, decisionPin{locator: locator, task: r.task.ID, hash: q.Hash})
	}
	switch len(hits) {
	case 0:
		return decisionPin{}, fmt.Errorf("decision %s is not pending as linked: unknown, answered, edited or no longer waiting; nothing opened", locator)
	case 1:
		return hits[0], nil
	default:
		return decisionPin{}, fmt.Errorf("decision %s matches %d questions; nothing opened", locator, len(hits))
	}
}

// liveDecisionBoard is openDecisionBoard over the live board environment and
// this process's terminal, or nil when no locator was given.
func liveDecisionBoard(cfg Config, h Herdr, locator string) (*board, error) {
	if locator == "" {
		return nil, nil
	}
	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	return openDecisionBoard(cfg, liveBoardEnv(cfg, h), locator, interactive, func() (string, error) {
		return WorkInstallationLineage(stateDir())
	}, time.Now)
}

// openDecisionBoard builds the board for `board --decision`. It checks the
// locator and the terminal before reading anything, loads tasks, agents and
// local state fresh (never the board cache), and returns the board on its
// Decision Queue with the cursor on the located question, or an error and no
// board.
func openDecisionBoard(cfg Config, env boardEnv, locator string, interactive bool, lineage func() (string, error), now func() time.Time) (*board, error) {
	if !protocol.ValidateDecisionID(locator) {
		return nil, fmt.Errorf("board --decision wants an opaque dec-<12 hex> id, not %q; nothing opened", locator)
	}
	if !interactive {
		return nil, errDecisionHeadless
	}
	lin, err := lineage()
	if err != nil {
		return nil, fmt.Errorf("board --decision: installation lineage unavailable: %w; nothing opened", err)
	}
	tasks, err := env.tasks()
	if err != nil {
		return nil, fmt.Errorf("board --decision: tasks unavailable: %w; nothing opened", err)
	}
	// Without agents a worker already working again would look idle.
	agents, err := env.agents()
	if err != nil {
		return nil, fmt.Errorf("board --decision: agents unavailable: %w; nothing opened", err)
	}
	st, inbox := env.local()
	var sn SnoozeState
	if env.snoozes != nil {
		sn = env.snoozes()
	}
	var notices map[string]BacklogNotice
	if env.backlogNotices != nil {
		notices = env.backlogNotices()
	}
	at := now()
	m := newBoard(cfg, env, boardData{Tasks: tasks, TasksAt: at, Agents: agents, State: st, Inbox: inbox, Snooze: sn, Backlog: notices}, now)
	m.agentsAt, m.localAt, m.tasksTried = at, at, at
	pin, err := resolveDecisionLocator(m.all, lin, locator)
	if err != nil {
		return nil, err
	}
	if err := m.focusDecision(pin); err != nil {
		return nil, err
	}
	return m, nil
}

// focusDecision puts the Decision Queue cursor on pin's question and keeps
// the pin, so a later change to that question is reported. It selects no
// option and opens no answer view.
func (m *board) focusDecision(pin decisionPin) error {
	m.queueHome = true
	m.view = viewQueue
	m.queueFilter = boardFilter{}
	m.rebuildQueue()
	idx := m.queueIndex(pin.task)
	if idx < 0 && !m.queueShowSnoozed {
		// A snoozed question is still the one the locator names.
		m.queueShowSnoozed = true
		m.rebuildQueue()
		idx = m.queueIndex(pin.task)
	}
	if idx < 0 {
		return fmt.Errorf("decision %s on %s is not in the Decision Queue; nothing opened", pin.locator, pin.task)
	}
	m.queueCur = idx
	m.queueScroll = min(m.queueScroll, idx)
	p := pin
	m.located = &p
	m.status = fmt.Sprintf("%s → %s: located for review only; nothing is selected or sent", pin.locator, pin.task)
	return nil
}

func (m *board) queueIndex(id string) int {
	for i, it := range m.queue {
		if it.row.task.ID == id {
			return i
		}
	}
	return -1
}

// checkLocated drops the located pin once its question is no longer the one
// the locator named, and says so. An answer started from this board drops it
// quietly: the answer's own status says what happened.
func (m *board) checkLocated() {
	p := m.located
	if p == nil {
		return
	}
	if m.pendingAnswerFor(p.task) != nil {
		m.located = nil
		return
	}
	for _, r := range m.all {
		if r.header != "" || r.task.ID != p.task {
			continue
		}
		if q, _, ok := locatableQuestion(r); ok && q.Hash == p.hash {
			return
		}
		break
	}
	m.located = nil
	m.status = fmt.Sprintf("%s changed or is no longer pending on %s; it is no longer located (nothing was selected or sent)", p.locator, p.task)
}
