package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"
)

// `quartermaster timer`: CLI for durable one-shot agent follow-up timers,
// registered through cmdregistry.go with zero edits to main.go.

func init() {
	registerCommand(registeredCommand{
		Name:  "timer",
		Usage: "add|list|cancel ...   one-shot follow-up timers (quartermaster timer help)",
		Run:   func(env commandEnv, args []string) error { return timerCmd(liveTimerCmdEnv(env), args) },
	})
}

const timerUsage = `usage:
  quartermaster timer add --bead <id> (--in <duration> | --at <RFC3339>) --reason "<why>" [--json]
  quartermaster timer list [--all] [--bead <id>] [--json]
  quartermaster timer cancel <timer-id> [--json]

A timer is a durable one-shot follow-up reminder attached to a task. It is
strictly separate from recurring [schedules.*] and condition watch rules:
when due_at arrives on a ticker pass, quartermaster emits one idempotent
timer_due inbox event and marks the timer fired. It never auto-answers,
auto-approves, or changes task autonomy.

Deadlines must be in the future and at most 365 days ahead. --in accepts Go
durations and day prefixes (30s, 15m, 2h, 7d, 1d12h); --at accepts RFC 3339
timestamps (2026-12-06T18:00:00Z).

Both the coordinator (Layer 2) and workers can manage timers. Inside a worker
($QUARTERMASTER_BEAD), --bead defaults to the worker's own task, and workers
may only add or cancel timers for their own task.
`

type timerCmdEnv struct {
	Cfg    Config
	Getenv func(string) string
	Stdout io.Writer
	TTY    *bool
	Now    func() time.Time
}

func liveTimerCmdEnv(env commandEnv) timerCmdEnv {
	var tty *bool
	if f, ok := env.Stdin.(*os.File); ok {
		v := term.IsTerminal(int(f.Fd()))
		tty = &v
	}
	return timerCmdEnv{
		Cfg:    env.Cfg,
		Getenv: env.Getenv,
		Stdout: env.Stdout,
		TTY:    tty,
		Now:    time.Now,
	}
}

func (e timerCmdEnv) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e timerCmdEnv) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

func (e timerCmdEnv) actor(by string) qmpActor {
	return qmpLocalActor(e.Cfg, e.getenv, by, qmpViaCLI, e.TTY)
}

// timerWorkerOwnTask returns the caller's own task when running inside a
// worker process (including one that claims --by operator), or "" for non-worker
// callers (coordinator, desk, operator).
func timerWorkerOwnTask(a qmpActor, getenv func(string) string) string {
	switch {
	case a.Kind == qmpKindWorker:
		return strings.TrimSpace(a.Task)
	case a.Kind == qmpKindOperator && a.Attestation.Layer == "":
		return strings.TrimSpace(getenv(compatEnvTask))
	default:
		return ""
	}
}

func timerActorLabel(a qmpActor, getenv func(string) string) string {
	if own := timerWorkerOwnTask(a, getenv); own != "" {
		return "worker:" + own
	}
	switch {
	case a.Kind == qmpKindWorker && a.Task != "":
		return "worker:" + a.Task
	case a.Name != "":
		return a.Name
	case a.Kind != "":
		return a.Kind
	default:
		return qmpKindCoordinator
	}
}

func timerResolveTask(flagTask string, a qmpActor, getenv func(string) string) (string, error) {
	own := timerWorkerOwnTask(a, getenv)
	task := strings.TrimSpace(flagTask)
	if task == "" {
		task = own
	}
	if task == "" {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": compatTaskKey},
			"name the task with --bead <id> (a worker's own task is the default)")
	}
	if err := checkCoordTask(compatTaskKey, task); err != nil {
		return "", err
	}
	if own != "" && task != own {
		return "", qmpErr(qmpNotAuthorized, map[string]any{compatTaskKey: task, compatScopeOwnTask: own},
			"a worker may add a timer only for its own task (%s), not for %s", own, task)
	}
	return task, nil
}

func timerFail(e timerCmdEnv, args []string, asJSON *bool, parseFailed bool, err error) error {
	j := false
	if !parseFailed && asJSON != nil {
		j = *asJSON
	} else {
		j = slices.Contains(args, "--json") || slices.Contains(args, "--json=true")
	}
	return qmpExit(err, j, e.Stdout)
}

func timerCmd(e timerCmdEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, timerUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		return timerAddCmd(e, rest)
	case "list":
		return timerListCmd(e, rest)
	case "cancel":
		return timerCancelCmd(e, rest)
	}
	return timerFail(e, rest, nil, true, qmpErr(qmpInvalidRequest, map[string]any{"subcommand": sub},
		"unknown timer subcommand %q (add, list or cancel)", sub))
}

func parseTimerDeadlineFlags(setFlags map[string]bool, inRaw, atRaw string, now time.Time) (time.Time, error) {
	if setFlags["in"] && setFlags["at"] {
		return time.Time{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "in"},
			"give either --in or --at, not both")
	}
	if !setFlags["in"] && !setFlags["at"] {
		return time.Time{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "in"},
			"a deadline is required: pass --in <duration> or --at <RFC3339>")
	}
	if setFlags["in"] {
		d, err := parseWatchDuration(inRaw)
		if err != nil {
			return time.Time{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "in"}, "--in: %v", err)
		}
		if d <= 0 || d > timerMaxHorizon {
			return time.Time{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "in", "max": "365d"},
				"--in %s must be positive and at most 365d", inRaw)
		}
		return now.Add(d).UTC(), nil
	}
	t, err := qmpParseTime("at", atRaw)
	if err != nil {
		return time.Time{}, err
	}
	if err := validateTimerDeadline(t, now); err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func timerAddCmd(e timerCmdEnv, args []string) error {
	fs := flag.NewFlagSet("timer add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	taskFlag := fs.String(compatTaskKey, "", "task id (defaults to $QUARTERMASTER_BEAD for workers)")
	inRaw := fs.String("in", "", "relative duration until due (e.g. 15m, 2h, 7d)")
	atRaw := fs.String("at", "", "absolute RFC 3339 timestamp until due (e.g. 2026-12-06T18:00:00Z)")
	reasonRaw := fs.String("reason", "", "non-empty reason for the follow-up timer")
	by := fs.String("by", "", "who is adding the timer (defaults from the environment)")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if err != nil {
		return timerFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "timer add: %v", err))
	}
	if len(pos) != 0 {
		return timerFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
			"usage: quartermaster timer add --bead <id> (--in <duration> | --at <RFC3339>) --reason \"<why>\" [--json]"))
	}

	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	actor := e.actor(*by)
	task, err := timerResolveTask(*taskFlag, actor, e.getenv)
	if err != nil {
		return timerFail(e, args, asJSON, false, err)
	}
	reason, err := validateTimerReason(*reasonRaw)
	if err != nil {
		return timerFail(e, args, asJSON, false, err)
	}

	now := e.now()
	dueAt, err := parseTimerDeadlineFlags(setFlags, *inRaw, *atRaw, now)
	if err != nil {
		return timerFail(e, args, asJSON, false, err)
	}

	rec, err := addTimer(timerAddRequest{
		Task:      task,
		DueAt:     dueAt,
		Reason:    reason,
		CreatedBy: timerActorLabel(actor, e.getenv),
		Now:       now,
	})
	if err != nil {
		return timerFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		return printJSON(e.Stdout, rec)
	}
	_, err = fmt.Fprintf(e.Stdout, "scheduled timer %s for %s due %s: %s\n",
		rec.ID, rec.Task, rec.DueAt.UTC().Format(time.RFC3339), plainText(rec.Reason, 120))
	return err
}

func timerLine(t Timer) string {
	line := fmt.Sprintf("%s  %s  %s  due %s  by %s  %s",
		t.ID, t.Status, t.Task, t.DueAt.UTC().Format(time.RFC3339),
		plainText(t.CreatedBy, 40), plainText(t.Reason, 120))
	if t.FiredAt != nil {
		line += "  fired " + t.FiredAt.UTC().Format(time.RFC3339)
	}
	if t.CanceledAt != nil {
		line += "  canceled " + t.CanceledAt.UTC().Format(time.RFC3339)
	}
	return line
}

func timerListCmd(e timerCmdEnv, args []string) error {
	fs := flag.NewFlagSet("timer list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	all := fs.Bool("all", false, "include fired and canceled timers")
	taskFlag := fs.String(compatTaskKey, "", "filter to timers on this task")
	_ = fs.String("by", "", "who is listing timers")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if err != nil {
		return timerFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "timer list: %v", err))
	}
	if len(pos) != 0 {
		return timerFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
			"usage: quartermaster timer list [--all] [--bead <id>] [--json]"))
	}

	ts, err := listTimers(timerListFilter{All: *all, Task: strings.TrimSpace(*taskFlag)})
	if err != nil {
		return timerFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		if ts == nil {
			ts = []Timer{}
		}
		return printJSON(e.Stdout, map[string]any{"v": qmpVersion, "timers": ts})
	}
	if len(ts) == 0 {
		if *all {
			_, err = fmt.Fprintln(e.Stdout, "no timers")
			return err
		}
		_, err = fmt.Fprintln(e.Stdout, "no pending timers")
		return err
	}
	for _, t := range ts {
		if _, err := fmt.Fprintln(e.Stdout, timerLine(t)); err != nil {
			return err
		}
	}
	return nil
}

func timerCancelCmd(e timerCmdEnv, args []string) error {
	fs := flag.NewFlagSet("timer cancel", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	by := fs.String("by", "", "who is canceling the timer")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if err != nil {
		return timerFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "timer cancel: %v", err))
	}
	if len(pos) != 1 {
		return timerFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
			"usage: quartermaster timer cancel <timer-id> [--json]"))
	}

	id := strings.TrimSpace(pos[0])
	actor := e.actor(*by)
	ownTask := timerWorkerOwnTask(actor, e.getenv)
	rec, already, err := cancelTimer(id, ownTask, e.now())
	if err != nil {
		return timerFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		return printJSON(e.Stdout, rec)
	}
	if already {
		_, err = fmt.Fprintf(e.Stdout, "timer %s was already canceled\n", rec.ID)
		return err
	}
	_, err = fmt.Fprintf(e.Stdout, "canceled timer %s for %s\n", rec.ID, rec.Task)
	return err
}
