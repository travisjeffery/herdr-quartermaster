package main

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Run is a GitHub Actions run a bead's notes point at: the deploy, canary or
// provision that follows a merge.
type Run struct {
	ID         int64  `json:"databaseId"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Workflow   string `json:"workflowName"`
	URL        string `json:"url"`
	Title      string `json:"displayTitle"`
	Repo       string `json:"repo"`
	// CreatedAt orders a failed run against a later one of its workflow.
	CreatedAt time.Time `json:"createdAt"`
	// NextPollAt and PollCount back off repeated polling of failed or erroring
	// runs so dead runs do not burn API quota every tick while still detecting
	// reruns within runBackoffMax.
	NextPollAt time.Time `json:"next_poll_at,omitempty"`
	PollCount  int       `json:"poll_count,omitempty"`
}

// RunBackoff tracks exponential backoff for noted runs that returned a
// non-404 error before any Run snapshot was recorded.
type RunBackoff struct {
	NextPollAt time.Time `json:"next_poll_at"`
	PollCount  int       `json:"poll_count"`
}

const (
	runFields      = "databaseId,status,conclusion,workflowName,url,displayTitle,createdAt"
	followedRuns   = 3
	runBackoffBase = 2 * time.Minute
	runBackoffMax  = 15 * time.Minute
)

func runBackoffDelay(pollCount int) time.Duration {
	if pollCount <= 1 {
		return runBackoffBase
	}
	d := runBackoffBase
	for i := 1; i < pollCount && d < runBackoffMax; i++ {
		d *= 2
	}
	return min(d, runBackoffMax)
}

func runBackoffKey(repo, id string) string {
	return repo + "#" + id
}

func isRunGoneErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 404") || strings.Contains(msg, "HTTP 410")
}

var runURL = regexp.MustCompile(`https://github\.com/([\w.-]+/[\w.-]+)/actions/runs/(\d+)`)

// NotedRuns returns the Actions runs a bead's notes mention, without any
// /job or /attempts suffix, ordered by latest mention and capped to the ones
// the ticker follows.
func NotedRuns(notes string) []string {
	var out []string
	for _, m := range runURL.FindAllString(notes, -1) {
		out = slices.DeleteFunc(out, func(u string) bool { return u == m })
		out = append(out, m)
	}
	return out[max(0, len(out)-followedRuns):]
}

func (g GH) RunView(repo, id string) (Run, error) {
	if hc := g.httpClient(); hc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), ghHTTPTimeout)
		defer cancel()
		return hc.RunView(ctx, g.defaultHost(), repo, id)
	}
	out, err := g.run("run", "view", id, "-R", repo, "--json", runFields)
	if err != nil {
		return Run{}, err
	}
	r := Run{Repo: repo}
	return r, json.Unmarshal(out, &r)
}

func (t Ticker) refreshRuns(st *TickerState, active []Bead) {
	t.refreshRunsFor(st, active, active)
}

// refreshRunsFor updates Actions runs for active beads while preserving
// previously recorded run states (such as gone/completed runs from orphan
// finish checks) for other non-closed beads in all.
func (t Ticker) refreshRunsFor(st *TickerState, active, all []Bead) {
	runs, backoff := nextRunsAt(st.Runs, st.RunBackoff, active, t.clock(), t.gh.RunView, t.log.Printf)
	activeIDs := make(map[string]bool, len(active))
	activeRunKeys := map[string]bool{}
	for _, b := range active {
		activeIDs[b.ID] = true
		for _, u := range NotedRuns(b.Notes) {
			if m := runURL.FindStringSubmatch(u); m != nil {
				activeRunKeys[runBackoffKey(m[1], m[2])] = true
			}
		}
	}
	nonActiveRunKeys := map[string]bool{}
	for _, b := range all {
		if activeIDs[b.ID] {
			continue
		}
		for _, u := range NotedRuns(b.Notes) {
			if m := runURL.FindStringSubmatch(u); m != nil {
				nonActiveRunKeys[runBackoffKey(m[1], m[2])] = true
			}
		}
		if prev, ok := st.Runs[b.ID]; ok && len(prev) > 0 {
			runs[b.ID] = prev
		}
	}
	for k, bo := range st.RunBackoff {
		if _, set := backoff[k]; !set && nonActiveRunKeys[k] && !activeRunKeys[k] {
			if backoff == nil {
				backoff = map[string]RunBackoff{}
			}
			backoff[k] = bo
		}
	}
	st.Runs = runs
	if len(backoff) == 0 {
		st.RunBackoff = nil
	} else {
		st.RunBackoff = backoff
	}
}

// runGone is the conclusion recorded for a run GitHub no longer has: it is
// completed, so it is not followed again, and neither succeeded nor failed.
const runGone = "gone"

// nextRuns looks up each run the active beads' notes mention. A run already
// recorded as completed is kept without asking GitHub again, unless it failed,
// since a rerun reuses its id (polled with bounded exponential backoff); a run
// GitHub answers 404/410 for (deleted by retention) is recorded as gone.
func nextRuns(prev map[string][]Run, active []Bead, view func(repo, id string) (Run, error), logf func(string, ...any)) map[string][]Run {
	runs, _ := nextRunsAt(prev, nil, active, time.Now(), view, logf)
	return runs
}

func nextRunsAt(prev map[string][]Run, prevBackoff map[string]RunBackoff, active []Bead, now time.Time, view func(repo, id string) (Run, error), logf func(string, ...any)) (map[string][]Run, map[string]RunBackoff) {
	type ref struct {
		bead string
		url  string
		repo string
		id   string
		key  string
		old  *Run
		poll bool
	}
	var refs []ref
	for _, b := range active {
		for _, u := range NotedRuns(b.Notes) {
			m := runURL.FindStringSubmatch(u)
			if m == nil {
				continue
			}
			var old *Run
			if j := slices.IndexFunc(prev[b.ID], func(r Run) bool { return runKey(r) == m[2] }); j >= 0 {
				cp := prev[b.ID][j]
				old = &cp
			}
			refs = append(refs, ref{
				bead: b.ID,
				url:  u,
				repo: m[1],
				id:   m[2],
				key:  runBackoffKey(m[1], m[2]),
				old:  old,
			})
		}
	}

	type pollTarget struct {
		key  string
		repo string
		id   string
		url  string
	}
	found := make([]*Run, len(refs))
	backoff := map[string]RunBackoff{}
	pollIdx := map[string]int{}
	var targets []pollTarget

	for i := range refs {
		rf := &refs[i]
		if rf.old != nil {
			if rf.old.Status == "completed" && !runFailed(*rf.old) {
				found[i] = rf.old
				continue
			}
			if !rf.old.NextPollAt.IsZero() && now.Before(rf.old.NextPollAt) {
				found[i] = rf.old
				continue
			}
		} else if bo, ok := prevBackoff[rf.key]; ok && !bo.NextPollAt.IsZero() && now.Before(bo.NextPollAt) {
			backoff[rf.key] = bo
			continue
		}
		rf.poll = true
		if _, seen := pollIdx[rf.key]; !seen {
			pollIdx[rf.key] = len(targets)
			targets = append(targets, pollTarget{key: rf.key, repo: rf.repo, id: rf.id, url: rf.url})
		}
	}

	type pollResult struct {
		run Run
		err error
	}
	results := make([]pollResult, len(targets))
	eachLimit(len(targets), ghParallel, func(i int) {
		t := targets[i]
		r, err := view(t.repo, t.id)
		results[i] = pollResult{run: r, err: err}
	})

	logged := map[string]bool{}
	for i, rf := range refs {
		if !rf.poll {
			continue
		}
		res := results[pollIdx[rf.key]]
		switch {
		case isRunGoneErr(res.err):
			if !logged[rf.key] {
				logged[rf.key] = true
				logf("gh run view %s: gone, no longer following it", rf.url)
			}
			r := Run{Repo: rf.repo, URL: rf.url}
			if rf.old != nil {
				r = *rf.old
			}
			r.ID, _ = strconv.ParseInt(rf.id, 10, 64)
			r.Status, r.Conclusion = "completed", runGone
			r.NextPollAt = time.Time{}
			r.PollCount = 0
			delete(backoff, rf.key)
			found[i] = &r
		case res.err != nil:
			if !logged[rf.key] {
				logged[rf.key] = true
				logf("gh run view %s: %v", rf.url, res.err)
			}
			if rf.old == nil {
				count := prevBackoff[rf.key].PollCount + 1
				backoff[rf.key] = RunBackoff{
					PollCount:  count,
					NextPollAt: now.Add(runBackoffDelay(count)),
				}
				continue
			}
			r := *rf.old
			r.PollCount++
			r.NextPollAt = now.Add(runBackoffDelay(r.PollCount))
			found[i] = &r
		default:
			r := res.run
			delete(backoff, rf.key)
			if r.Status == "completed" && runFailed(r) {
				if rf.old != nil && rf.old.Status == "completed" && runFailed(*rf.old) {
					r.PollCount = rf.old.PollCount + 1
				} else {
					r.PollCount = 1
				}
				r.NextPollAt = now.Add(runBackoffDelay(r.PollCount))
			} else {
				r.PollCount = 0
				r.NextPollAt = time.Time{}
			}
			found[i] = &r
		}
	}

	runs := map[string][]Run{}
	for i, r := range found {
		if r != nil {
			runs[refs[i].bead] = append(runs[refs[i].bead], *r)
		}
	}
	return runs, backoff
}

func runKey(r Run) string   { return strconv.FormatInt(r.ID, 10) }
func runState(r Run) string { return r.Status + "/" + r.Conclusion }

func runStates(runs []Run) map[string]string {
	if len(runs) == 0 {
		return nil
	}
	m := map[string]string{}
	for _, r := range runs {
		m[runKey(r)] = runState(r)
	}
	return m
}

// finishedRuns are the runs that completed since the last look. A run seen for
// the first time is not a change, like a newly found PR.
func finishedRuns(runs []Run, prev map[string]string) []Run {
	var out []Run
	for _, r := range runs {
		was, seen := prev[runKey(r)]
		if seen && r.Status == "completed" && was != runState(r) {
			out = append(out, r)
		}
	}
	return out
}

func runFailed(r Run) bool {
	return r.Conclusion == "failure" || r.Conclusion == "cancelled" || r.Conclusion == "timed_out"
}
