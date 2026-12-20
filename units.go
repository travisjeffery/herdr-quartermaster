package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// `quartermaster units`: the long-running quartermaster processes on this
// machine and the build each runs against the installed binary
// (unitbuild.go), and `units restart`, which an install runs to move them
// onto it.
//
// The units are the ticker, quartermaster-exec (the pi-rpc background
// coordinator), the web server when it runs as its own service, the desk
// daemon and the executor. `units restart` restarts the ones that are safe to
// restart at any moment and run an old build: quartermaster-exec in place,
// once pi finishes a running turn (coordinator_reexec.go), the ticker, whose
// workers outlive it, and the web server. The desk daemon (the operator's
// session, mid-turn or not) and the executor (mid-apply or not) are named
// with the command that restarts them, for the operator to run between turns
// or plans. Workers keep the build they started with until their task ends,
// and are no unit.

const unitsUsage = `usage:
  quartermaster units [--stale] [--json]
  quartermaster units restart [--wait 10m]

units lists the long-running quartermaster processes (the ticker,
quartermaster-exec, the web server service, the desk daemon and the
executor), and for each whether it runs the installed binary or an old
build an install has since replaced, with the command that restarts it.
--stale lists only those on an old build, and prints nothing when there are
none. --json adds each one's build detail: the binary it runs, its vcs
revision, commit time and dirty flag, against the installed binary's.

units restart restarts every unit on an old build that is safe to restart at
any moment: quartermaster-exec in place once pi finishes its running turn
(coordinator restart --supervisor), the ticker (its workers keep running) and
the web server. It names the rest, the desk daemon and the executor, with
the command to run between turns or plans, and exits nonzero while any unit
still runs an old build. Run it after every install.
`

// quartermasterUnit is one long-running quartermaster process.
type quartermasterUnit struct {
	Name string `json:"name"`
	// Service is the service manager's name for it, when it runs one.
	Service string    `json:"service,omitempty"`
	PID     int       `json:"pid"`
	Build   unitBuild `json:"build"`
	// Restart is the command that restarts it onto the installed binary.
	Restart string `json:"restart"`
	// Auto says `units restart` restarts it itself.
	Auto bool `json:"auto_restart"`

	recorded *binaryBuild                    // the build it recorded of itself
	restart  func(env unitRestartEnv) string // restarts it; returns what it did
}

// unitRestartEnv is what restarting a unit needs.
type unitRestartEnv struct {
	cfg  Config
	wait time.Duration
	say  func(string)
}

func (u quartermasterUnit) label() string { return u.Name }

// line is a unit that needs attention, in plain words with the command that
// fixes it. The build detail stays here because a stale unit is exactly
// when the operator wants to know what it's running instead; pids and
// service names are in --json.
func (u quartermasterUnit) line() string {
	switch u.Build.State {
	case unitBuildCurrent:
		return u.Name + ": runs the installed build"
	case unitBuildOld:
		return fmt.Sprintf("%s: runs an OLD BUILD: %s; restart it with `%s`", u.Name, u.Build.Detail, u.Restart)
	}
	return fmt.Sprintf("%s: can't tell which build it runs: %s", u.Name, u.Build.Detail)
}

// listQuartermasterUnits finds the running units, without their builds.
// Tests replace it.
var listQuartermasterUnits = func(cfg Config) []quartermasterUnit {
	var units []quartermasterUnit
	p := defaultPlatform.withDefaults()
	if pid := runningPID(); pid != 0 {
		u := quartermasterUnit{Name: "ticker", PID: pid, Auto: true, Restart: "quartermaster ticker stop && quartermaster ticker start", restart: restartTickerUnit}
		if unit := tickerUnit(); unit != nil && unit.state().PID == pid {
			u.Service = unit.name()
		}
		units = append(units, u)
	}
	if m, err := loadCoordinatorExecMeta(); err == nil && m.Backend == rpcBackend && m.PID > 0 && sameProcess(m.PID, m.PIDStart) {
		units = append(units, quartermasterUnit{Name: coordinatorExecActor, PID: m.PID, recorded: m.Build, Auto: true, Restart: "quartermaster coordinator restart --supervisor", restart: restartExecUnit})
	}
	if tapService.installedOn(p) {
		m := tapService.manager(p)
		if st := m.state(); st.PID > 0 {
			units = append(units, quartermasterUnit{Name: "web server", Service: m.name(), PID: st.PID, Auto: true, Restart: m.restartHint(), restart: func(unitRestartEnv) string {
				if err := m.restart(); err != nil {
					return "could not restart it: " + err.Error()
				}
				return "restarted by " + m.name()
			}})
		}
	}
	desk := supervisedService{cmd: "desk daemon", unit: deskDaemonService, label: launchdDeskDaemonLabel}
	if desk.installedOn(p) {
		m := desk.manager(p)
		if st := m.state(); st.PID > 0 {
			units = append(units, quartermasterUnit{Name: "desk daemon", Service: m.name(), PID: st.PID, Restart: m.restartHint() + " (between turns)"})
		}
	} else if st, err := DeskDaemonStatusNow(); err == nil && st.Alive && st.PID > 0 {
		units = append(units, quartermasterUnit{Name: "desk daemon", PID: st.PID, Restart: "quartermaster desk daemon stop && quartermaster desk daemon start (between turns)"})
	}
	executor := supervisedService{cmd: "executor", unit: executorService, label: launchdExecutorLabel}
	if executor.installedOn(p) {
		m := executor.manager(p)
		if st := m.state(); st.PID > 0 {
			units = append(units, quartermasterUnit{Name: "executor", Service: m.name(), PID: st.PID, Restart: m.restartHint() + " (when no plan is applying)"})
		}
	}
	return units
}

// checkQuartermasterUnits is the running units, each with its build against
// the installed binary.
func checkQuartermasterUnits(cfg Config) (installedBuild, []quartermasterUnit) {
	in := loadInstalledBinary()
	units := listQuartermasterUnits(cfg)
	for i := range units {
		units[i].Build = checkProcessBuild(units[i].PID, in, units[i].recorded)
	}
	return in, units
}

// staleUnitWarnings are the units on an old build, one plain line each, for
// a status command.
func staleUnitWarnings(cfg Config) []string {
	_, units := checkQuartermasterUnits(cfg)
	var out []string
	for _, u := range units {
		if u.Build.stale() {
			out = append(out, u.line())
		}
	}
	return out
}

// unitsDoc is `quartermaster units --json`.
type unitsDoc struct {
	Installed installedBuild      `json:"installed"`
	Units     []quartermasterUnit `json:"units"`
	Stale     []string            `json:"stale"`
}

func unitsCmd(env commandEnv, args []string) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, err := io.WriteString(env.Stdout, unitsUsage)
		return err
	}
	if len(args) > 0 && args[0] == "restart" {
		return unitsRestartCmd(env, args[1:])
	}
	fs := flag.NewFlagSet("units", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	staleOnly := fs.Bool("stale", false, "list only units on an old build")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster units [--stale] [--json] | units restart [--wait 10m]")
	}
	in, units := checkQuartermasterUnits(env.Cfg)
	doc := unitsDoc{Installed: in, Units: []quartermasterUnit{}, Stale: []string{}}
	for _, u := range units {
		if u.Build.stale() {
			doc.Stale = append(doc.Stale, u.Name)
		}
		if !*staleOnly || u.Build.stale() {
			doc.Units = append(doc.Units, u)
		}
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, doc)
	}
	var b strings.Builder
	if *staleOnly {
		// The build script echoes this under its own heading, and prints
		// nothing when it's empty: stale units only, one line each.
		for _, u := range doc.Units {
			fmt.Fprintln(&b, u.line())
		}
		_, err = io.WriteString(env.Stdout, b.String())
		return err
	}
	if in.err != nil {
		fmt.Fprintf(&b, "warning: the installed binary (%s) can't be read: %v\n", in.Path, in.err)
	}
	// Healthy units collapse into the summary; only the ones that need the
	// operator get a line of their own.
	var current []string
	for _, u := range units {
		if u.Build.State == unitBuildCurrent {
			current = append(current, u.Name)
		}
	}
	switch {
	case len(units) == 0:
		fmt.Fprintln(&b, "no quartermaster unit is running")
	case len(current) == len(units):
		fmt.Fprintf(&b, "%d %s running, all on the installed build: %s\n", len(units), plural(len(units), "unit"), strings.Join(current, ", "))
	default:
		if len(doc.Stale) > 0 {
			fmt.Fprintf(&b, "%d of %d running units run an old build: %s; `quartermaster units restart` restarts the ones it safely can\n", len(doc.Stale), len(units), strings.Join(doc.Stale, ", "))
		} else {
			fmt.Fprintln(&b, "no running unit runs a known old build, but the build of some can't be told")
		}
		for _, u := range units {
			if u.Build.State != unitBuildCurrent {
				fmt.Fprintln(&b, "  "+u.line())
			}
		}
		if len(current) > 0 {
			fmt.Fprintf(&b, "on the installed build: %s\n", strings.Join(current, ", "))
		}
	}
	_, err = io.WriteString(env.Stdout, b.String())
	return err
}

// unitsRestartCmd is `quartermaster units restart`.
func unitsRestartCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("units restart", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	wait := fs.Duration("wait", coordinatorSupervisorRestartWait, "how long to wait for quartermaster-exec to come back")
	pos, err := interspersed(fs, args)
	if err != nil || len(pos) > 0 || *wait <= 0 {
		return errors.New("usage: quartermaster units restart [--wait 10m]")
	}
	getenv := env.Getenv
	if getenv(layerEnv) == layerExec || getenv(layerEnvLegacy) == layerExec {
		return errors.New("units restart is an operator control, not a Layer 2 command: it restarts quartermaster-exec, which runs this session")
	}
	say := func(line string) { fmt.Fprintln(env.Stdout, line) }
	_, units := checkQuartermasterUnits(env.Cfg)
	renv := unitRestartEnv{cfg: env.Cfg, wait: *wait, say: say}
	restarted := map[string]string{}
	for _, u := range units {
		if !u.Build.stale() || !u.Auto || u.restart == nil {
			continue
		}
		say(fmt.Sprintf("%s: restarting onto the installed build", u.label()))
		restarted[u.Name] = u.restart(renv)
		say(fmt.Sprintf("%s: %s", u.Name, restarted[u.Name]))
	}
	_, after := checkQuartermasterUnits(env.Cfg)
	var still []string
	for _, u := range after {
		if !u.Build.stale() {
			continue
		}
		still = append(still, u.Name)
		say(u.line())
	}
	// A unit this command restarted that no longer shows up did not come
	// back (the ticker stopped but would not start, say). It is not running
	// an old build, but the install is not done either, so it must not read
	// as success.
	var gone []string
	for name := range restarted {
		if !slices.ContainsFunc(after, func(u quartermasterUnit) bool { return u.Name == name }) {
			gone = append(gone, name)
			say(fmt.Sprintf("%s: did not come back after its restart; start it again (see above)", name))
		}
	}
	slices.Sort(still)
	slices.Sort(gone)
	switch {
	case len(still) == 0 && len(gone) == 0:
		if slices.ContainsFunc(after, func(u quartermasterUnit) bool { return u.Build.State == unitBuildUnknown }) {
			say("no running unit runs a known old build; the build of some can't be told (`quartermaster units` says which)")
		} else {
			say("every running unit runs the installed build")
		}
		return nil
	case len(gone) == 0:
		return fmt.Errorf("%d unit(s) still run an old build: %s", len(still), strings.Join(still, ", "))
	case len(still) == 0:
		return fmt.Errorf("%d unit(s) did not come back after their restart: %s", len(gone), strings.Join(gone, ", "))
	}
	return fmt.Errorf("%d unit(s) still run an old build (%s); %d did not come back after their restart (%s)", len(still), strings.Join(still, ", "), len(gone), strings.Join(gone, ", "))
}

// restartTickerUnit restarts the ticker, under its service when it has one.
// Its workers keep running.
func restartTickerUnit(env unitRestartEnv) string {
	if err := tickerStop(); err != nil {
		return "could not stop it: " + err.Error()
	}
	if err := tickerStart(env.cfg); err != nil {
		return "stopped, but could not start it again: " + err.Error() + "; run `quartermaster ticker start`"
	}
	return "restarted"
}

// restartExecUnit restarts quartermaster-exec onto the installed build.
func restartExecUnit(env unitRestartEnv) string {
	res, err := restartCoordinatorSupervisor(env.wait, env.say)
	switch {
	case res.Pending:
		return res.String()
	case err != nil:
		return "could not restart it: " + err.Error()
	}
	return res.String()
}

func init() {
	registerCommand(registeredCommand{
		Name:  "units",
		Usage: "quartermaster units [--stale] [--json] | units restart   the long-running processes and whether each runs the installed build; restart moves them onto it",
		Run:   unitsCmd,
	})
}
