package main

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// A finished delegation's check is what `desk ask --wait` and `desk wait`
// print after the delegation itself: the live state of the tasks and pull
// requests it names, read as the wait ends, and the command that
// acknowledges its result. The desk session verifies a result before
// reporting it and acknowledges it after; each of those reads was a tool
// call and a model round trip of its own (desk metrics, 58 prompts: 312
// `task show` and 254 `gh` calls). The check is a read, as the wait is: it
// writes nothing, and what it can't read it reports, never hides.

const (
	// delegationCheckTasksMax and delegationCheckPRsMax bound how much one
	// check reads.
	delegationCheckTasksMax = 6
	delegationCheckPRsMax   = 4
	// delegationCheckPRBudget bounds the pull request reads together, run
	// side by side, so a slow GitHub can't hold the wait's answer.
	delegationCheckPRBudget = 15 * time.Second
	// delegationCheckAckGrace is how long the check looks for the result's
	// desk event, which the reply writes just after the delegation's
	// terminal state, before leaving the ack out.
	delegationCheckAckGrace = time.Second
)

// delegationCheck is a finished delegation's check, as `--json` prints it
// under "check".
type delegationCheck struct {
	At        time.Time             `json:"at"`
	Tasks     []delegationTaskCheck `json:"beads,omitempty"`      // compat: phase B (#434)
	TasksMore int                   `json:"beads_more,omitempty"` // compat: phase B (#434)
	PRs       []delegationPRCheck   `json:"prs,omitempty"`
	// Ack acknowledges the result once the operator has been told; empty
	// when no result waits in the desk inbox.
	Ack string `json:"ack,omitempty"`
}

type delegationTaskCheck struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"`
	Title  string `json:"title,omitempty"`
	Error  string `json:"error,omitempty"`
}

type delegationPRCheck struct {
	URL      string    `json:"url"`
	State    string    `json:"state,omitempty"`
	Draft    bool      `json:"draft,omitempty"`
	Head     string    `json:"head,omitempty"`
	MergedAt time.Time `json:"merged_at,omitzero"`
	Review   string    `json:"review,omitempty"`
	// Checks counts the PR's checks: passing, failing (named) and pending.
	Checks string `json:"checks,omitempty"`
	Error  string `json:"error,omitempty"`
}

// delegationCheckDeps are what a check reads; tests replace them.
type delegationCheckDeps struct {
	task func(id string) (Task, error)
	pr   func(url string) (PR, error)
	// resultWaiting reports whether d's result waits in the desk inbox.
	resultWaiting func(d Delegation) bool
	now           func() time.Time
}

// liveDelegationCheck checks against the configured task store, GitHub and
// the desk inbox.
func liveDelegationCheck(cfg Config) func(Delegation) *delegationCheck {
	deps := delegationCheckDeps{
		task:          cfg.readTasks().Show,
		pr:            func(u string) (PR, error) { return GH{repo: cfg.Repo}.View(u, true) },
		resultWaiting: func(d Delegation) bool { return deskResultPending(d, delegationCheckAckGrace) },
		now:           time.Now,
	}
	return func(d Delegation) *delegationCheck { return checkDelegation(d, deps) }
}

// deskResultPending reports whether d's result waits in the desk inbox,
// looking again for up to grace while the reply that finished d may still
// be writing it (it isn't Notified yet).
func deskResultPending(d Delegation, grace time.Duration) bool {
	deadline := time.Now().Add(grace)
	for {
		if events, err := readDeskEvents(); err == nil {
			for _, e := range events {
				if deskDelegationResult(e.Kind) && e.DelegationID == d.ID {
					return true
				}
			}
		}
		if d.Notified || !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// delegationCheckPRs are the pull requests a check reads, in order: those
// the typed result reports, those the summary links, then each named
// task's latest noted one.
func delegationCheckPRs(d Delegation, taskPRs []string) []string {
	var urls []string
	if d.Result != nil {
		for _, c := range d.Result.Changes {
			if strings.EqualFold(c.Kind, "pr") && prURL.MatchString(c.URL) {
				urls = append(urls, prURL.FindString(c.URL))
			}
		}
	}
	urls = append(urls, NotedPRs(d.Summary)...)
	return dedupe(append(urls, taskPRs...))
}

// checkDelegation reads d's tasks, then its pull requests side by side,
// then whether its result waits to be acknowledged.
func checkDelegation(d Delegation, deps delegationCheckDeps) *delegationCheck {
	c := &delegationCheck{At: deps.now().UTC()}
	var ids []string
	for _, id := range append([]string{d.Task}, d.Tasks...) {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	ids = dedupe(ids)
	if len(ids) > delegationCheckTasksMax {
		c.TasksMore = len(ids) - delegationCheckTasksMax
		ids = ids[:delegationCheckTasksMax]
	}
	var taskPRs []string
	for _, id := range ids {
		bc := delegationTaskCheck{ID: id}
		if b, err := deps.task(id); err != nil {
			bc.Error = oneLine(err.Error())
		} else {
			bc.Status, bc.Title = b.Status, b.Title
			if noted := NotedPRs(b.Notes); len(noted) > 0 {
				taskPRs = append(taskPRs, noted[len(noted)-1])
			}
		}
		c.Tasks = append(c.Tasks, bc)
	}
	urls := delegationCheckPRs(d, taskPRs)
	if len(urls) > delegationCheckPRsMax {
		urls = urls[:delegationCheckPRsMax]
	}
	c.PRs = readDelegationCheckPRs(urls, deps.pr, delegationCheckPRBudget)
	if d.Terminal && deps.resultWaiting != nil && deps.resultWaiting(d) {
		c.Ack = deskAckHint(d.ID)
	}
	return c
}

// readDelegationCheckPRs reads urls side by side, giving up on those not
// back within budget.
func readDelegationCheckPRs(urls []string, read func(string) (PR, error), budget time.Duration) []delegationPRCheck {
	if len(urls) == 0 {
		return nil
	}
	type answer struct {
		i  int
		pc delegationPRCheck
	}
	ch := make(chan answer, len(urls))
	for i, u := range urls {
		go func() {
			pr, err := read(u)
			ch <- answer{i, delegationPRCheckOf(u, pr, err)}
		}()
	}
	out := make([]delegationPRCheck, len(urls))
	for i, u := range urls {
		out[i] = delegationPRCheck{URL: u, Error: fmt.Sprintf("no answer from GitHub within %s", budget)}
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	for range urls {
		select {
		case a := <-ch:
			out[a.i] = a.pc
		case <-timer.C:
			return out
		}
	}
	return out
}

func delegationPRCheckOf(url string, pr PR, err error) delegationPRCheck {
	pc := delegationPRCheck{URL: url}
	if err != nil {
		pc.Error = oneLine(err.Error())
		return pc
	}
	pc.State, pc.Draft, pc.Head, pc.MergedAt, pc.Review = pr.State, pr.IsDraft, shortSHA(pr.HeadSHA), pr.MergedAt, pr.ReviewDecision
	if s := summarizeChecks(pr.Checks); s.hasAny() {
		parts := []string{fmt.Sprintf("%d passing", s.Passing)}
		if len(s.Failing) > 0 {
			parts = append(parts, fmt.Sprintf("%d failing (%s)", len(s.Failing), strings.Join(s.Failing, ", ")))
		}
		if s.Pending > 0 {
			parts = append(parts, fmt.Sprintf("%d pending", s.Pending))
		}
		pc.Checks = strings.Join(parts, ", ")
	}
	return pc
}

// writeDelegationCheck prints c as `check:` lines and an `ack:` line under
// the delegation's status.
func writeDelegationCheck(out io.Writer, c *delegationCheck, now time.Time) error {
	var b strings.Builder
	for _, bc := range c.Tasks {
		if bc.Error != "" {
			fmt.Fprintf(&b, "  check: task %s unreadable: %s\n", bc.ID, shortTitle(bc.Error, 200))
			continue
		}
		fmt.Fprintf(&b, "  check: task %s %s · %s\n", bc.ID, bc.Status, shortTitle(bc.Title, 100))
	}
	if c.TasksMore > 0 {
		fmt.Fprintf(&b, "  check: %d more tasks not read\n", c.TasksMore)
	}
	for _, pc := range c.PRs {
		if pc.Error != "" {
			fmt.Fprintf(&b, "  check: pr %s unreadable: %s\n", pc.URL, shortTitle(pc.Error, 200))
			continue
		}
		state := strings.ToLower(pc.State)
		if pc.Draft {
			state += " draft"
		}
		parts := []string{"check: pr " + pc.URL + " " + state}
		if !pc.MergedAt.IsZero() {
			parts[0] += " " + ago(pc.MergedAt, now)
		}
		if pc.Head != "" {
			parts = append(parts, "head "+pc.Head)
		}
		if pc.Review != "" {
			parts = append(parts, "review "+strings.ToLower(pc.Review))
		}
		if pc.Checks != "" {
			parts = append(parts, "checks "+pc.Checks)
		}
		fmt.Fprintf(&b, "  %s\n", strings.Join(parts, " · "))
	}
	if c.Ack != "" {
		fmt.Fprintf(&b, "  ack: %s (once you have told the operator)\n", c.Ack)
	}
	_, err := io.WriteString(out, b.String())
	return err
}
