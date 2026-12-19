package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

// `quartermaster intake`: the dry run, one pass now, and the last pass.

const intakeUsage = `Usage:
  quartermaster intake [--json]           dry run: what the next pass would start, and why each other open task would not
  quartermaster intake run [--json]       one pass now, through the same gates (needs [intake] enabled = true)
  quartermaster intake status [--json]    the last pass, what it started, and tasks in failure backoff
`

func intakeCmd(cfg Config, env IntakeEnv, args []string, out io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			fmt.Fprint(out, intakeUsage)
			return nil
		case "run":
			return intakeRunCmd(cfg, env, args[1:], out)
		case "status":
			return intakeStatusCmd(cfg, env, args[1:], out)
		}
	}
	return intakeDryRunCmd(cfg, env, args, out)
}

func intakeJSONFlag(name string, args []string) (bool, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return false, fmt.Errorf("%v\n\n%s", err, strings.TrimSpace(intakeUsage))
	}
	if len(pos) != 0 {
		return false, fmt.Errorf("unexpected argument %q\n\n%s", pos[0], strings.TrimSpace(intakeUsage))
	}
	return *asJSON, nil
}

func writeIntakeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func intakeDryRunCmd(cfg Config, env IntakeEnv, args []string, out io.Writer) error {
	asJSON, err := intakeJSONFlag("intake", args)
	if err != nil {
		return err
	}
	rep, err := intakeDryRun(cfg, env)
	if err != nil {
		return err
	}
	if rep.Tasks == nil {
		rep.Tasks = []IntakeDecision{}
	}
	if asJSON {
		return writeIntakeJSON(out, rep)
	}
	writeIntakeReport(out, cfg, rep)
	return nil
}

func intakeRunCmd(cfg Config, env IntakeEnv, args []string, out io.Writer) error {
	asJSON, err := intakeJSONFlag("intake run", args)
	if err != nil {
		return err
	}
	if !cfg.Intake.Enabled {
		return errors.New("intake is off ([intake] enabled = false); `quartermaster intake` shows what a pass would start")
	}
	tasks, agents, complete, err := readIntakeInputs(env)
	if err != nil {
		return err
	}
	rep, err := runIntakePass(cfg, env, tasks, agents, complete, intakeOpts{})
	if err != nil {
		return err
	}
	if rep.Tasks == nil {
		rep.Tasks = []IntakeDecision{}
	}
	if asJSON {
		return writeIntakeJSON(out, rep)
	}
	writeIntakeReport(out, cfg, rep)
	return nil
}

func writeIntakeReport(out io.Writer, cfg Config, rep IntakeReport) {
	state := "off"
	if rep.Enabled {
		state = "on, every " + cfg.Intake.interval().String()
	}
	live := "unknown"
	if rep.LiveKnown {
		live = fmt.Sprint(rep.Live)
	}
	head := "intake pass"
	if rep.DryRun {
		head = "intake dry run"
	}
	fmt.Fprintf(out, "%s (%s): %s of max_active %d tasks have a working worker; %s; per_pass %d; %d %s\n",
		head, state, live, rep.MaxActive, intakeOpenText(rep.Open, rep.MaxOpen), rep.PerPass, len(cfg.Intake.Rules), plural(len(cfg.Intake.Rules), "rule"))
	if rep.Skipped != "" {
		fmt.Fprintf(out, "starts nothing: %s\n", rep.Skipped)
	}
	if !rep.DryRun {
		if len(rep.Started) == 0 {
			fmt.Fprintln(out, "started nothing")
		}
		for _, s := range rep.Started {
			fmt.Fprintf(out, "started %s by rule %s%s\n", s.Task, s.Rule, intakeStartProfile(s))
		}
	}
	if len(rep.Tasks) == 0 {
		if rep.DryRun || rep.Skipped == "" {
			fmt.Fprintln(out, "no open, unassigned tasks")
		}
		return
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "TASK\tP\tOUTCOME\tRULE\tPROFILE\tREASON")
	for _, d := range rep.Tasks {
		rule := d.Rule
		if rule == "" {
			rule = "-"
		}
		fmt.Fprintf(tw, "%s\tP%d\t%s\t%s\t%s\t%s\n", d.Task, d.Priority, d.Outcome, rule, intakeProfileText(d), shortTitle(d.Reason, 140))
	}
	_ = tw.Flush()
}

func intakeStatusCmd(cfg Config, env IntakeEnv, args []string, out io.Writer) error {
	asJSON, err := intakeJSONFlag("intake status", args)
	if err != nil {
		return err
	}
	st, err := intakeStatusOf(cfg, env.clock())
	if err != nil {
		return err
	}
	if asJSON {
		return writeIntakeJSON(out, st)
	}
	state := "off"
	if st.Enabled {
		state = "on, every " + st.Interval
	}
	fmt.Fprintf(out, "intake: %s\n", state)
	if st.LastPass == nil {
		fmt.Fprintln(out, "last pass: none")
	} else {
		lp := st.LastPass
		maxActive, maxOpen := lp.MaxActive, lp.MaxOpen
		if maxActive == 0 { // a record from before max_open
			maxActive, maxOpen = st.MaxActive, st.MaxOpen
		}
		fmt.Fprintf(out, "last pass: %s, %d of max_active %d tasks had a working worker; %s\n", lp.At.UTC().Format(time.RFC3339), lp.Live, maxActive, intakeOpenText(lp.Open, maxOpen))
		if lp.Skipped != "" {
			fmt.Fprintf(out, "  started nothing: %s\n", lp.Skipped)
		} else if len(lp.Started) == 0 {
			fmt.Fprintln(out, "  started nothing")
		}
		for _, s := range lp.Started {
			fmt.Fprintf(out, "  started %s by rule %s%s\n", s.Task, s.Rule, intakeStartProfile(s))
		}
	}
	if len(st.Backoff) == 0 {
		fmt.Fprintln(out, "failure backoff: none")
		return nil
	}
	fmt.Fprintln(out, "failure backoff:")
	for _, b := range st.Backoff {
		when := "retry after " + b.RetryAt.UTC().Format(time.RFC3339)
		if b.GivenUp {
			when = "labelled " + intakeFailedLabel
		}
		fmt.Fprintf(out, "  %s  %d %s, %s: %s\n", b.Task, b.Failures, plural(b.Failures, "failure"), when, shortTitle(b.LastError, 120))
	}
	return nil
}

// intakeOpenText is the open intake starts against max_open.
func intakeOpenText(open, maxOpen int) string {
	if maxOpen > 0 {
		return fmt.Sprintf("%d of max_open %d intake starts open", open, maxOpen)
	}
	return fmt.Sprintf("%d intake %s open (no max_open)", open, plural(open, "start"))
}

// `quartermaster intake`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "intake", documented: true, Run: func(env commandEnv, args []string) error {
		return intakeCmd(env.Cfg, liveIntakeEnv(env.Cfg, env.Herdr, Tasks{dir: env.Cfg.tasksDir()}), args, env.Stdout)
	}})
}

// intakeStartProfile names the profile a start's brief carried, when the
// record has one (dial-era records don't).
func intakeStartProfile(s IntakeStart) string {
	if s.Profile == "" {
		return ""
	}
	return " (profile " + s.Profile + ")"
}
