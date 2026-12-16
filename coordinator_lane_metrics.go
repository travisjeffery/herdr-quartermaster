package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Task coordinator metrics: each lane that closes appends one record to
// <exec>/tasks/runs.jsonl, and `quartermaster coordinator metrics`
// summarizes them, to tune [delegated] task_coordinators.

// taskCoordinatorRunsMax is the size past which runs.jsonl moves to
// runs.jsonl.1, replacing the older one.
const taskCoordinatorRunsMax = 8 << 20

func coordinatorExecTaskRunsPath() string {
	return filepath.Join(coordinatorExecTasksDir(), "runs.jsonl")
}

// taskCoordinatorRun is one task coordinator, from the time its work was
// waiting to when it closed.
type taskCoordinatorRun struct {
	Task         string `json:"task"`
	DelegationID string `json:"delegation_id"`
	// Resumed is a lane that picked up a parked delegation for new inbox
	// items, rather than delivering a queued one.
	Resumed bool `json:"resumed,omitempty"`
	// WaitingSince is when its work was ready: the delegation was queued,
	// or the first inbox item that resumed it happened.
	WaitingSince time.Time `json:"waiting_since,omitzero"`
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at"`
	WaitMS       int64     `json:"wait_ms"`
	TurnMS       int64     `json:"turn_ms"`
	// Calls are the model calls in its session; ContextTokens the tokens
	// they read (input and cache), OutputTokens those they wrote.
	Calls         int     `json:"calls"`
	ContextTokens int64   `json:"context_tokens"`
	OutputTokens  int64   `json:"output_tokens"`
	CostUSD       float64 `json:"cost_usd,omitempty"`
	// Outcome is the delegation's state when the lane closed; HandedBack
	// that it was still open and went to the main session.
	Outcome    string `json:"outcome,omitempty"`
	HandedBack bool   `json:"handed_back,omitempty"`
}

func newTaskCoordinatorRun(l *execLane, ended time.Time) taskCoordinatorRun {
	r := taskCoordinatorRun{Task: l.task, DelegationID: l.delegation, Resumed: l.resume != nil, WaitingSince: l.waitingSince, StartedAt: l.started, EndedAt: ended}
	if !l.started.IsZero() {
		r.TurnMS = ended.Sub(l.started).Milliseconds()
		if !l.waitingSince.IsZero() && l.started.After(l.waitingSince) {
			r.WaitMS = l.started.Sub(l.waitingSince).Milliseconds()
		}
	}
	r.Calls, r.ContextTokens, r.OutputTokens, r.CostUSD = sessionUsage(l.sessionFile)
	return r
}

// sessionUsage totals the usage of the assistant messages in a pi session
// file.
func sessionUsage(file string) (calls int, context, output int64, cost float64) {
	if file == "" {
		return
	}
	f, err := os.Open(file)
	if err != nil {
		return
	}
	defer f.Close()
	forEachLine(f, rpcMaxRecord, func(line []byte) bool {
		if !bytes.Contains(line, []byte(`"usage"`)) {
			return true
		}
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Role  string `json:"role"`
				Usage struct {
					Input      int64 `json:"input"`
					Output     int64 `json:"output"`
					CacheRead  int64 `json:"cacheRead"`
					CacheWrite int64 `json:"cacheWrite"`
					Cost       struct {
						Total float64 `json:"total"`
					} `json:"cost"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "message" || e.Message.Role != "assistant" {
			return true
		}
		u := e.Message.Usage
		calls++
		context += u.Input + u.CacheRead + u.CacheWrite
		output += u.Output
		cost += u.Cost.Total
		return true
	})
	return
}

// appendTaskCoordinatorRun appends r to runs.jsonl, first moving a full one
// aside.
func appendTaskCoordinatorRun(r taskCoordinatorRun) error {
	path := coordinatorExecTaskRunsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if st, err := os.Stat(path); err == nil && st.Size() > taskCoordinatorRunsMax {
		if err := os.Rename(path, path+".1"); err != nil {
			return err
		}
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// readTaskCoordinatorRuns reads the runs that ended at or after since,
// oldest first, skipping lines it can't parse.
func readTaskCoordinatorRuns(since time.Time) ([]taskCoordinatorRun, error) {
	var out []taskCoordinatorRun
	path := coordinatorExecTaskRunsPath()
	for _, p := range []string{path + ".1", path} {
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		forEachLine(f, 1<<20, func(line []byte) bool {
			var r taskCoordinatorRun
			if json.Unmarshal(line, &r) == nil && !r.EndedAt.Before(since) {
				out = append(out, r)
			}
			return true
		})
		f.Close()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].EndedAt.Before(out[j].EndedAt) })
	return out, nil
}

// taskCoordinatorSummary is `coordinator metrics`' report on a set of runs.
type taskCoordinatorSummary struct {
	Since     time.Time      `json:"since"`
	Runs      int            `json:"runs"`
	Delivered int            `json:"delivered"`
	Resumed   int            `json:"resumed"`
	Tasks     int            `json:"tasks"`
	Outcomes  map[string]int `json:"outcomes,omitempty"`
	// HandedBack are runs that left their delegation open, for the main
	// session to follow.
	HandedBack int `json:"handed_back"`
	// Wait and Turn are percentiles in seconds; Peak the most lanes that
	// overlapped.
	Wait               pctls   `json:"wait_seconds"`
	Turn               pctls   `json:"turn_seconds"`
	Calls              pctls   `json:"calls"`
	ContextTokens      pctls   `json:"context_tokens"`
	TotalCalls         int     `json:"total_calls"`
	TotalContextTokens int64   `json:"total_context_tokens"`
	TotalOutputTokens  int64   `json:"total_output_tokens"`
	TotalCostUSD       float64 `json:"total_cost_usd"`
	Peak               int     `json:"peak_concurrent"`
}

type pctls struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	Max float64 `json:"max"`
}

func percentiles(xs []float64) pctls {
	if len(xs) == 0 {
		return pctls{}
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	at := func(q float64) float64 { return s[int(q*float64(len(s)-1)+0.5)] }
	return pctls{P50: at(0.5), P90: at(0.9), Max: s[len(s)-1]}
}

func summarizeTaskCoordinatorRuns(runs []taskCoordinatorRun, since time.Time) taskCoordinatorSummary {
	sum := taskCoordinatorSummary{Since: since, Runs: len(runs), Outcomes: map[string]int{}}
	tasks := map[string]bool{}
	var wait, turn, calls, ctx []float64
	type edge struct {
		at    time.Time
		delta int
	}
	var edges []edge
	for _, r := range runs {
		if r.Resumed {
			sum.Resumed++
		} else {
			sum.Delivered++
		}
		tasks[r.Task] = true
		if r.Outcome != "" {
			sum.Outcomes[r.Outcome]++
		}
		if r.HandedBack {
			sum.HandedBack++
		}
		wait = append(wait, float64(r.WaitMS)/1000)
		turn = append(turn, float64(r.TurnMS)/1000)
		calls = append(calls, float64(r.Calls))
		ctx = append(ctx, float64(r.ContextTokens))
		sum.TotalCalls += r.Calls
		sum.TotalContextTokens += r.ContextTokens
		sum.TotalOutputTokens += r.OutputTokens
		sum.TotalCostUSD += r.CostUSD
		if !r.StartedAt.IsZero() {
			edges = append(edges, edge{r.StartedAt, 1}, edge{r.EndedAt, -1})
		}
	}
	sum.Tasks = len(tasks)
	sum.Wait, sum.Turn, sum.Calls, sum.ContextTokens = percentiles(wait), percentiles(turn), percentiles(calls), percentiles(ctx)
	// Ends sort before starts at the same instant: a lane that closes as
	// another starts never overlapped it.
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].at.Equal(edges[j].at) {
			return edges[i].delta < edges[j].delta
		}
		return edges[i].at.Before(edges[j].at)
	})
	n := 0
	for _, e := range edges {
		n += e.delta
		sum.Peak = max(sum.Peak, n)
	}
	return sum
}

func renderTaskCoordinatorSummary(s taskCoordinatorSummary, w io.Writer) {
	if s.Runs == 0 {
		fmt.Fprintf(w, "No task coordinator closed since %s.\n", s.Since.Local().Format("2006-01-02 15:04"))
		return
	}
	fmt.Fprintf(w, "Task coordinators since %s: %d runs (%d delivered, %d resumed) on %d tasks, at most %d at once.\n",
		s.Since.Local().Format("2006-01-02 15:04"), s.Runs, s.Delivered, s.Resumed, s.Tasks, s.Peak)
	var outs []string
	for k, v := range s.Outcomes {
		outs = append(outs, fmt.Sprintf("%s %d", k, v))
	}
	sort.Strings(outs)
	if len(outs) > 0 {
		fmt.Fprintf(w, "Delegation at close: %s; handed back to the main session: %d.\n", strings.Join(outs, ", "), s.HandedBack)
	}
	secs := func(p pctls) string {
		return fmt.Sprintf("p50 %s, p90 %s, max %s", fmtSecs(p.P50), fmtSecs(p.P90), fmtSecs(p.Max))
	}
	fmt.Fprintf(w, "Wait before start: %s.\n", secs(s.Wait))
	fmt.Fprintf(w, "Turn: %s.\n", secs(s.Turn))
	fmt.Fprintf(w, "Model calls per run: p50 %.0f, p90 %.0f, max %.0f (%d in all).\n", s.Calls.P50, s.Calls.P90, s.Calls.Max, s.TotalCalls)
	fmt.Fprintf(w, "Context tokens per run: p50 %s, p90 %s, max %s (%s in all, %s output, $%.2f).\n",
		fmtTokens(s.ContextTokens.P50), fmtTokens(s.ContextTokens.P90), fmtTokens(s.ContextTokens.Max),
		fmtTokens(float64(s.TotalContextTokens)), fmtTokens(float64(s.TotalOutputTokens)), s.TotalCostUSD)
}

func fmtSecs(s float64) string {
	return (time.Duration(s*float64(time.Second)) / time.Second * time.Second).String()
}

func fmtTokens(n float64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.2fM", n/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.0fk", n/1e3)
	}
	return fmt.Sprintf("%.0f", n)
}

const coordinatorMetricsUsage = "usage: quartermaster coordinator metrics [--since 24h|Nd|YYYY-MM-DD] [--json]"

// coordinatorMetricsCmd is `quartermaster coordinator metrics`.
func coordinatorMetricsCmd(args []string, now time.Time, out io.Writer) error {
	fs := flag.NewFlagSet("coordinator metrics", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sinceArg := fs.String("since", "24h", "")
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return errors.New(coordinatorMetricsUsage)
	}
	since, err := parseSince(*sinceArg, now)
	if err != nil {
		return err
	}
	runs, err := readTaskCoordinatorRuns(since)
	if err != nil {
		return err
	}
	sum := summarizeTaskCoordinatorRuns(runs, since)
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(sum)
	}
	renderTaskCoordinatorSummary(sum, out)
	return nil
}
