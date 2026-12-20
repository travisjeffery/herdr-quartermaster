package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// `quartermaster backlog`: the dry run, one pass now, and the last pass.

const backlogUsage = `Usage:
  quartermaster backlog [--json]          dry run: what the next pass would expire, what is on notice, and what is held open
  quartermaster backlog run [--json]      one pass now, through the same rules (needs [backlog] expire on)
  quartermaster backlog status [--json]   the last pass, and the tasks that expired in the last 30 days
`

// backlogRecent is how far back `backlog status` lists expired tasks.
const backlogRecent = 30 * 24 * time.Hour

func backlogCmd(cfg Config, env BacklogEnv, args []string, out io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			fmt.Fprint(out, backlogUsage)
			return nil
		case "run":
			return backlogRunCmd(cfg, env, args[1:], out)
		case "status":
			return backlogStatusCmd(cfg, env, args[1:], out)
		}
	}
	asJSON, err := backlogJSONFlag("backlog", args)
	if err != nil {
		return err
	}
	rep, err := backlogDryRun(cfg, env)
	if err != nil {
		return err
	}
	if asJSON {
		return writeIntakeJSON(out, rep)
	}
	writeBacklogReport(out, cfg, rep)
	return nil
}

func backlogJSONFlag(name string, args []string) (bool, error) {
	asJSON := false
	for _, a := range args {
		switch a {
		case "--json", "-json":
			asJSON = true
		default:
			return false, fmt.Errorf("%s: unexpected argument %q\n\n%s", name, a, strings.TrimSpace(backlogUsage))
		}
	}
	return asJSON, nil
}

func backlogRunCmd(cfg Config, env BacklogEnv, args []string, out io.Writer) error {
	asJSON, err := backlogJSONFlag("backlog run", args)
	if err != nil {
		return err
	}
	if !cfg.Backlog.enabled() {
		return errors.New("backlog expiry is off ([backlog] expire = false); `quartermaster backlog` shows what a pass would do")
	}
	if env.nonClosed == nil || env.agents == nil {
		return errors.New("task or worker reader unavailable")
	}
	tasks, err := env.nonClosed()
	if err != nil {
		return err
	}
	agents, complete, err := env.agents()
	if err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	rep, err := runBacklogPass(cfg, env, tasks, agents, complete, backlogOpts{})
	if err != nil {
		return err
	}
	if asJSON {
		return writeIntakeJSON(out, rep)
	}
	writeBacklogReport(out, cfg, rep)
	return nil
}

// writeBacklogReport is a dry run or a pass, for a person.
func writeBacklogReport(out io.Writer, cfg Config, rep BacklogReport) {
	head := "backlog pass"
	if rep.DryRun {
		head = "backlog dry run"
	}
	state := "expiry off"
	if rep.Enabled {
		state = "expiry on"
	}
	fmt.Fprintf(out, "%s (%s): a task untouched for %s expires, after %s on notice\n", head, state, rep.ExpireAfter, rep.WarnBefore)
	verb := "expired"
	if rep.DryRun {
		verb = "would expire"
	}
	fmt.Fprintf(out, "%d %s, %d on notice, %d held open past the window, %d touched recently\n", rep.Expired, verb, rep.OnNotice, rep.Kept, rep.Fresh)
	if rep.Skipped != "" {
		fmt.Fprintf(out, "expires nothing: %s\n", rep.Skipped)
	}
	if rep.Warning && rep.OnNotice > 0 {
		when := "this pass"
		if rep.DryRun {
			when = "the next pass"
		}
		fmt.Fprintf(out, "%s only warns: it is the first (or the first in more than %s), so tasks go on notice and nothing expires yet\n", when, rep.WarnBefore)
	}
	if !rep.Enabled {
		fmt.Fprintln(out, "nothing expires while [backlog] expire = false")
	}
	if len(rep.Tasks) == 0 {
		return
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "TASK\tP\tOUTCOME\tUNTOUCHED\tWHEN\tTITLE / WHY")
	for _, d := range rep.Tasks {
		when := "-"
		if d.ExpiresAt != nil {
			when = d.ExpiresAt.Local().Format("Jan 2")
		}
		what := shortTitle(d.Title, 70)
		if d.Reason != "" {
			what = d.Reason + " — " + shortTitle(d.Title, 50)
		}
		fmt.Fprintf(tw, "%s\tP%d\t%s\t%s\t%s\t%s\n", d.Task, d.Priority, strings.ReplaceAll(d.Outcome, "_", " "), d.Untouched, when, what)
	}
	_ = tw.Flush()
	if rep.OnNotice > 0 || rep.Expired > 0 {
		fmt.Fprintf(out, "\nA note on a task keeps it; so does a %q label, a snooze or a HOLD. `quartermaster task reopen <id>` brings an expired one back.\n", backlogHoldLabel)
	}
}

// BacklogStatus is `quartermaster backlog status`.
type BacklogStatus struct {
	Enabled     bool               `json:"enabled"`
	ExpireAfter string             `json:"expire_after"`
	WarnBefore  string             `json:"warn_before"`
	Checked     time.Time          `json:"checked,omitzero"`
	LastPass    *BacklogPassRecord `json:"last_pass,omitempty"`
	OnNotice    int                `json:"on_notice"`
	// Expired are the tasks that expired in the last 30 days and are
	// still closed, newest first.
	Expired []BacklogExpiry `json:"expired"`
	// Warnings are sources status could not read.
	Warnings []string `json:"warnings,omitempty"`
}

// BacklogExpiry is one expired task.
type BacklogExpiry struct {
	Task     string    `json:"task"`
	Title    string    `json:"title"`
	ClosedAt time.Time `json:"closed_at"`
	Reason   string    `json:"reason"`
}

func backlogExpiries(closed []Task) []BacklogExpiry {
	out := []BacklogExpiry{}
	for _, b := range closed {
		if !isExpiredClose(b) {
			continue
		}
		out = append(out, BacklogExpiry{Task: b.ID, Title: b.Title, ClosedAt: b.ClosedAt, Reason: strings.TrimSpace(b.CloseReason)})
	}
	slices.SortStableFunc(out, func(a, b BacklogExpiry) int {
		if c := b.ClosedAt.Compare(a.ClosedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Task, b.Task)
	})
	return out
}

func backlogStatusCmd(cfg Config, env BacklogEnv, args []string, out io.Writer) error {
	asJSON, err := backlogJSONFlag("backlog status", args)
	if err != nil {
		return err
	}
	st, err := loadBacklogState()
	if err != nil {
		return err
	}
	bc := cfg.Backlog
	status := BacklogStatus{Enabled: bc.enabled(), ExpireAfter: durationWords(bc.expireAfter()), WarnBefore: durationWords(bc.warnBefore()),
		Checked: st.Checked, LastPass: st.LastPass, OnNotice: len(st.Notices), Expired: []BacklogExpiry{}}
	if env.closed != nil {
		closed, cerr := env.closed(env.clock().Add(-backlogRecent))
		if cerr != nil {
			status.Warnings = append(status.Warnings, "closed tasks: "+cerr.Error())
		} else {
			status.Expired = backlogExpiries(closed)
		}
	}
	if asJSON {
		return writeIntakeJSON(out, status)
	}
	state := "off"
	if status.Enabled {
		state = "on"
	}
	fmt.Fprintf(out, "backlog expiry: %s; a task untouched for %s expires, after %s on notice\n", state, status.ExpireAfter, status.WarnBefore)
	if lp := status.LastPass; lp == nil {
		fmt.Fprintln(out, "last pass: none")
	} else {
		fmt.Fprintf(out, "last pass: %s", lp.At.Local().Format("Jan 2 15:04"))
		switch {
		case lp.Skipped != "":
			fmt.Fprintf(out, ", expired nothing: %s\n", lp.Skipped)
		case lp.Warning:
			fmt.Fprintf(out, ", a warning pass: %d went on notice, nothing expired\n", lp.Noticed)
		default:
			fmt.Fprintf(out, ", expired %d, %d went on notice\n", len(lp.Expired), lp.Noticed)
		}
		if len(lp.Failed) > 0 {
			fmt.Fprintf(out, "  could not expire: %s\n", strings.Join(lp.Failed, ", "))
		}
	}
	fmt.Fprintf(out, "on notice: %d (`quartermaster backlog` lists them)\n", status.OnNotice)
	for _, w := range status.Warnings {
		fmt.Fprintf(out, "warning: %s\n", w)
	}
	if len(status.Expired) == 0 {
		fmt.Fprintln(out, "expired in the last 30 days: none")
		return nil
	}
	fmt.Fprintf(out, "expired in the last 30 days (%d); `quartermaster task reopen <id>` brings one back:\n", len(status.Expired))
	for _, e := range status.Expired {
		fmt.Fprintf(out, "  %s  %s  %s\n", e.ClosedAt.Local().Format("Jan 2"), e.Task, shortTitle(e.Title, 80))
	}
	return nil
}

// `quartermaster backlog`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "backlog", documented: true, Run: func(env commandEnv, args []string) error {
		return backlogCmd(env.Cfg, liveBacklogEnv(env.Cfg, env.Herdr), args, env.Stdout)
	}})
}
