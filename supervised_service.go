package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Supervised user services for the two long-running processes that had none:
// the web server (`tap serve`, once [tap] standalone takes it out of the
// ticker) and the ticker itself. Both follow desk_daemon_service.go: a static
// unit plus a machine-specific drop-in on systemd, a rendered LaunchAgent on
// macOS, the same PATH and environment capture, and a service manager tests
// replace.

//go:embed systemd/quartermaster-tap.service systemd/quartermaster-ticker.service
var supervisedUnits embed.FS

// tapSupervisedEnv is set by the tap unit and LaunchAgent, so `tap serve`
// knows a non-zero exit will be restarted.
const tapSupervisedEnv = "QUARTERMASTER_TAP_SUPERVISED"

// tapServiceIdleReason is why a `tap serve` run by the tap service has
// nothing to serve under cfg, or "" when it should serve (and always "" for
// a `tap serve` run from a shell). [tap] off means no server at all, and
// without standalone the ticker serves it, so a service that kept trying
// would fight the ticker for the listener.
func tapServiceIdleReason(cfg Config, getenv func(string) string) string {
	switch {
	case getenv(tapSupervisedEnv) == "":
		return ""
	case !cfg.Tap.Enabled:
		return "[tap] enabled is false: nothing to serve"
	case !cfg.Tap.Standalone:
		return "[tap] standalone is false: the ticker serves the web server"
	}
	return ""
}

const (
	tapServiceUnit     = "quartermaster-tap.service"
	tickerServiceUnit  = "quartermaster-ticker.service"
	launchdTapLabel    = "com.travisjeffery.quartermaster.tap"
	launchdTickerLabel = "com.travisjeffery.quartermaster.ticker"
)

// supervisedService is one long-running quartermaster command kept up by the
// user service manager.
type supervisedService struct {
	cmd     string // `quartermaster <cmd> service` manages it
	unit    string // systemd user unit
	label   string // launchd label
	run     string // the arguments the service runs the installed binary with
	logName string // the LaunchAgent's log, under ~/Library/Logs
}

var (
	tapService    = supervisedService{cmd: "tap", unit: tapServiceUnit, label: launchdTapLabel, run: "tap serve", logName: "quartermaster-tap.log"}
	tickerService = supervisedService{cmd: "ticker", unit: tickerServiceUnit, label: launchdTickerLabel, run: "ticker run", logName: "quartermaster-ticker.log"}
)

// supervisedServiceTools are what the ticker and the web server run beyond
// the desk daemon's tools: the agent CLIs of the workers they start, and
// tailscale for the tap listener.
func supervisedServiceTools() []string {
	return append(slices.Clone(kinds), "tailscale")
}

// file is what the service is installed as in dir: its unit on Linux, its
// plist on macOS.
func (s supervisedService) file(p platformEnv, dir string) string {
	if p.withDefaults().goos == "darwin" {
		return filepath.Join(dir, s.label+".plist")
	}
	return filepath.Join(dir, s.unit)
}

// installedOn reports whether `quartermaster <cmd> service install` has put
// the service on this machine.
func (s supervisedService) installedOn(p platformEnv) bool {
	p = p.withDefaults()
	dir := p.userServiceDir()
	if dir == "" {
		return false
	}
	fi, err := os.Stat(s.file(p, dir))
	return err == nil && fi.Mode().IsRegular()
}

func (s supervisedService) manager(p platformEnv) serviceManager {
	p = p.withDefaults()
	return serviceManager{svc: s, p: p, ctl: p.serviceControl}
}

// serviceManager reaches one supervisedService through the user service
// manager: `systemctl --user` on Linux, `launchctl` on macOS.
type serviceManager struct {
	svc supervisedService
	p   platformEnv
	ctl func(args ...string) error
}

// name is what the service manager calls the service.
func (m serviceManager) name() string {
	if m.p.goos == "darwin" {
		return m.svc.label
	}
	return m.svc.unit
}

func (m serviceManager) domain() string { return fmt.Sprintf("gui/%d", m.p.getuid()) }
func (m serviceManager) target() string { return m.domain() + "/" + m.svc.label }

// logHint is where the service's own output goes.
func (m serviceManager) logHint() string {
	if m.p.goos == "darwin" {
		return "~/Library/Logs/" + m.svc.logName
	}
	return "`journalctl --user -u " + m.svc.unit + "`"
}

// start starts the service. On macOS the job is loaded afresh, the way
// install starts it, which also starts one that stop booted out.
func (m serviceManager) start() error {
	switch m.p.goos {
	case "linux":
		// A unit that failed its way to the start limit refuses a start
		// until the limit's interval has passed or the count is cleared.
		_ = m.ctl("reset-failed", m.svc.unit)
		return m.ctl("start", m.svc.unit)
	case "darwin":
		_ = m.ctl("bootout", m.target())
		return m.ctl("bootstrap", m.domain(), m.svc.file(m.p, m.p.userServiceDir()))
	}
	return fmt.Errorf("%s service: unsupported OS %q (supported: linux, darwin)", m.svc.cmd, m.p.goos)
}

// restart stops and starts the service's process at once, onto whatever
// binary its unit or plist names now.
func (m serviceManager) restart() error {
	switch m.p.goos {
	case "linux":
		_ = m.ctl("reset-failed", m.svc.unit)
		return m.ctl("restart", m.svc.unit)
	case "darwin":
		return m.ctl("kickstart", "-k", m.target())
	}
	return fmt.Errorf("%s service: unsupported OS %q (supported: linux, darwin)", m.svc.cmd, m.p.goos)
}

// restartHint is the command that restarts the service, for an operator.
func (m serviceManager) restartHint() string {
	if m.p.goos == "darwin" {
		return "launchctl kickstart -k " + m.target()
	}
	return "systemctl --user restart " + m.svc.unit
}

// stop stops the service so that the service manager leaves it stopped: a
// stopped systemd unit is not restarted, and a job booted out of launchd is
// gone until it is loaded again.
func (m serviceManager) stop() error {
	switch m.p.goos {
	case "linux":
		return m.ctl("stop", m.svc.unit)
	case "darwin":
		err := m.ctl("bootout", m.target())
		if err != nil {
			// bootout fails for a job launchd has not loaded, which is
			// already stopped.
			if st := m.state(); st.Known && st.Active == "inactive" {
				return nil
			}
		}
		return err
	}
	return fmt.Errorf("%s service: unsupported OS %q (supported: linux, darwin)", m.svc.cmd, m.p.goos)
}

// serviceState is what the service manager says about a service.
type serviceState struct {
	Known  bool   // the service manager answered
	Active string // systemd's ActiveState or launchd's state; "inactive" when not loaded
	PID    int    // its main process, 0 when it has none
}

func (m serviceManager) state() serviceState {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch m.p.goos {
	case "linux":
		out, err := m.p.runCmd(ctx, "systemctl", "--user", "show", m.svc.unit, "--property=ActiveState,MainPID")
		if err != nil {
			return serviceState{}
		}
		st := serviceState{Known: true}
		for _, line := range strings.Split(string(out), "\n") {
			switch k, v, _ := strings.Cut(strings.TrimSpace(line), "="); k {
			case "ActiveState":
				st.Active = v
			case "MainPID":
				st.PID, _ = strconv.Atoi(v)
			}
		}
		return st
	case "darwin":
		// print fails for a job launchd has not loaded.
		out, err := m.p.runCmd(ctx, "launchctl", "print", m.target())
		if err != nil {
			return serviceState{Known: true, Active: "inactive"}
		}
		st := serviceState{Known: true}
		for _, line := range strings.Split(string(out), "\n") {
			switch k, v, _ := strings.Cut(strings.TrimSpace(line), " = "); k {
			case "state":
				st.Active = v
			case "pid":
				st.PID, _ = strconv.Atoi(v)
			}
		}
		return st
	}
	return serviceState{}
}

type serviceInstallResult struct {
	Actions []string `json:"actions"`
	Notes   []string `json:"notes,omitempty"`
}

func (s supervisedService) installNotes(p platformEnv) []string {
	notes := []string{fmt.Sprintf("note: this service, and every worker started from it, runs with the PATH and directories recorded here and the service manager's environment, not your shell's; run `quartermaster %s service install` again to refresh them", s.cmd)}
	if p.goos == "linux" {
		notes = append(notes, `note: on Linux, run `+"`"+`loginctl enable-linger "$USER"`+"`"+` if you want the user service, and the workers started from it, to keep running across logouts and start at boot`)
	}
	return notes
}

// installOn writes s's user service into dir (a systemd unit and drop-in on
// Linux, a LaunchAgent plist on macOS) and, unless noStart, enables it and
// starts it afresh, so a second install applies a refreshed environment.
// beforeStart, if not nil, runs once the files are in place and before the
// service starts, for whatever has to stop first, and returns what it did,
// if anything, for the actions. A failed step puts back the files that were
// there.
func (s supervisedService) installOn(p platformEnv, cfg Config, dir string, lookPath func(string) (string, error), serviceCtl func(args ...string) error, noStart bool, beforeStart func() (string, error)) (serviceInstallResult, error) {
	p = p.withDefaults()
	if lookPath == nil {
		lookPath = p.lookPath
	}
	if serviceCtl == nil {
		serviceCtl = p.serviceControl
	}
	by := s.cmd + " service install"
	res := serviceInstallResult{Actions: []string{}}
	switch p.goos {
	case "linux", "darwin":
	default:
		return res, fmt.Errorf("%s: unsupported OS %q (supported: linux, darwin)", by, p.goos)
	}
	if strings.TrimSpace(dir) == "" {
		return res, fmt.Errorf("%s: user service directory is empty", by)
	}
	qmBin, err := installedBinaryOn(p)
	if err != nil {
		return res, err
	}
	searchPath := serviceSearchPathOn(p, qmBin, lookPath, miseShimsOn(p), supervisedServiceTools())

	if p.goos == "darwin" {
		home, err := p.homeDir()
		if err != nil || home == "" {
			return res, fmt.Errorf("resolve home directory: %v", err)
		}
		logPath := filepath.Join(home, "Library", "Logs", s.logName)
		plistBody, err := renderServiceLaunchAgentPlist(p, cfg, s.label+".plist.tmpl", s.label, qmBin, searchPath, logPath)
		if err != nil {
			return res, err
		}
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			return res, err
		}
		plistPath := s.file(p, dir)
		plistBackup, err := snapshotServiceFile(plistPath)
		if err != nil {
			return res, err
		}
		if err := writeAtomic(plistPath, plistBody); err != nil {
			return res, err
		}
		res.Actions = append(res.Actions, "wrote "+plistPath)
		if noStart {
			res.Notes = s.installNotes(p)
			return res, nil
		}
		if beforeStart != nil {
			did, err := beforeStart()
			if err != nil {
				plistBackup.restore()
				return res, err
			}
			if did != "" {
				res.Actions = append(res.Actions, did)
			}
		}
		m := serviceManager{svc: s, p: p, ctl: serviceCtl}
		bootedOut := false
		if err := serviceCtl("bootout", m.target()); err == nil {
			bootedOut = true
			res.Actions = append(res.Actions, "launchctl bootout "+m.target())
		}
		if err := serviceCtl("bootstrap", m.domain(), plistPath); err != nil {
			plistBackup.restore()
			if bootedOut && plistBackup.existed {
				_ = serviceCtl("bootstrap", m.domain(), plistPath)
			}
			return res, err
		}
		res.Actions = append(res.Actions, "launchctl bootstrap "+m.domain()+" "+plistPath)
		res.Notes = s.installNotes(p)
		return res, nil
	}

	unitBytes, err := supervisedUnits.ReadFile("systemd/" + s.unit)
	if err != nil {
		return res, err
	}
	dropInBody, err := serviceDropIn(p, cfg, by, qmBin, s.run, searchPath)
	if err != nil {
		return res, err
	}
	unitPath := s.file(p, dir)
	dropInDir := unitPath + ".d"
	dropInPath := filepath.Join(dropInDir, toolName+".conf")
	unitBackup, err := snapshotServiceFile(unitPath)
	if err != nil {
		return res, err
	}
	dropInBackup, err := snapshotServiceFile(dropInPath)
	if err != nil {
		return res, err
	}
	_, dirErr := os.Stat(dropInDir)
	dropInDirExisted := dirErr == nil
	reloaded, enabled := false, false
	rollback := func() {
		if enabled && !unitBackup.existed {
			_ = serviceCtl("disable", "--now", s.unit)
		}
		dropInBackup.restore()
		unitBackup.restore()
		if !dropInDirExisted {
			_ = os.Remove(dropInDir)
		}
		if reloaded {
			_ = serviceCtl("daemon-reload")
		}
	}

	if err := writeAtomic(unitPath, unitBytes); err != nil {
		return res, err
	}
	res.Actions = append(res.Actions, "wrote "+unitPath)
	if err := writeAtomic(dropInPath, []byte(dropInBody)); err != nil {
		rollback()
		return res, err
	}
	res.Actions = append(res.Actions, "wrote "+dropInPath)

	ctl := func(args ...string) error {
		if err := serviceCtl(args...); err != nil {
			return err
		}
		res.Actions = append(res.Actions, "systemctl --user "+strings.Join(args, " "))
		return nil
	}
	if err := ctl("daemon-reload"); err != nil {
		rollback()
		return res, err
	}
	reloaded = true
	if noStart {
		res.Notes = s.installNotes(p)
		return res, nil
	}
	enabled = true // a failed enable may still have left its link behind
	if err := ctl("enable", s.unit); err != nil {
		rollback()
		return res, err
	}
	if beforeStart != nil {
		did, err := beforeStart()
		if err != nil {
			rollback()
			return res, err
		}
		if did != "" {
			res.Actions = append(res.Actions, did)
		}
	}
	_ = serviceCtl("reset-failed", s.unit) // as serviceManager.start does
	if err := ctl("restart", s.unit); err != nil {
		rollback()
		return res, err
	}
	res.Notes = s.installNotes(p)
	return res, nil
}

// uninstallOn stops the service and removes what installOn wrote, leaving
// drop-ins it did not write. It is idempotent when already uninstalled.
func (s supervisedService) uninstallOn(p platformEnv, dir string, serviceCtl func(args ...string) error) ([]string, error) {
	p = p.withDefaults()
	if serviceCtl == nil {
		serviceCtl = p.serviceControl
	}
	by := s.cmd + " service uninstall"
	switch p.goos {
	case "linux", "darwin":
	default:
		return nil, fmt.Errorf("%s: unsupported OS %q (supported: linux, darwin)", by, p.goos)
	}
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%s: user service directory is empty", by)
	}
	if p.goos == "darwin" {
		lines, err := p.uninstallLaunchAgent(s.label, dir, serviceCtl)
		if lines == nil {
			lines = []string{}
		}
		return lines, err
	}
	lines := []string{}
	if err := serviceCtl("disable", "--now", s.unit); err == nil {
		lines = append(lines, "systemctl --user disable --now "+s.unit)
	}
	unitPath := s.file(p, dir)
	for _, path := range []string{filepath.Join(unitPath+".d", toolName+".conf"), unitPath} {
		if err := os.Remove(path); err == nil {
			lines = append(lines, "removed "+path)
		} else if !os.IsNotExist(err) {
			return lines, err
		}
	}
	_ = os.Remove(unitPath + ".d")
	if err := serviceCtl("daemon-reload"); err != nil {
		return lines, err
	}
	return append(lines, "systemctl --user daemon-reload"), nil
}

// ---------------------------------------------------------------------------
// quartermaster tap service, quartermaster ticker service

const tapServiceUsage = `usage:
  quartermaster tap service install [--no-start] [--json]
  quartermaster tap service uninstall [--json]
  quartermaster tap service status [--json]

Run the web server (approval taps, /desk) as its own supervised user service,
quartermaster-tap.service on systemd or a LaunchAgent on macOS, running
` + "`quartermaster tap serve`" + ` and restarted when it fails. Restarting it then no
longer restarts the ticker, nor the ticker it.

install refuses unless [tap] has both enabled = true and standalone = true:
standalone is what makes the ticker leave the listener alone, so there are
never two servers on it. A ticker already running read the old value, so
restart it once after the switch (quartermaster ticker stop, then start); the
service retries every 5s until the listener is free. To go back, uninstall,
set standalone = false and restart the ticker. status says whether the
service and the config agree.

Environment: the server, and a worker it resumes when you answer it from
/desk, runs with the service's environment, not your shell's. install
records a PATH that finds quartermaster, the agent CLIs, bd, gh, herdr, git,
tailscale and mise shims as they resolve now, plus the tasks directory
(QUARTERMASTER_TASKS_DIR), QUARTERMASTER_CONFIG_DIR,
QUARTERMASTER_STATE_DIR and QUARTERMASTER_STORE when set. Run install again
to refresh it; put anything else the service
needs in a drop-in beside quartermaster.conf.
`

const tickerServiceUsage = `usage:
  quartermaster ticker service install [--no-start] [--json]
  quartermaster ticker service uninstall [--json]
  quartermaster ticker service status [--json]

Run the ticker as a supervised user service, quartermaster-ticker.service on
systemd or a LaunchAgent on macOS, running ` + "`quartermaster ticker run`" + ` and
restarted when it fails. Opt-in: without it, ` + "`quartermaster ticker start`" + `
keeps starting a detached ticker. With it, ticker start, ticker stop and the
plugin's startup go through the service manager, install moves a ticker that
is running detached under the service, and a stopped ticker stays stopped.
uninstall stops the ticker; ` + "`quartermaster ticker start`" + ` then starts it
detached again.

Workers outlive a ticker restart: the service signals only the ticker itself
(KillMode=process), never the pi-rpc, coordinator and headless sessions it
started.

Environment: the ticker, and every worker it starts, runs with the service's
environment, not that of the shell or herdr server that used to start it.
install records a PATH that finds quartermaster, the agent CLIs, bd, gh,
herdr, git, tailscale and mise shims as they resolve now, plus the tasks
directory (QUARTERMASTER_TASKS_DIR),
QUARTERMASTER_CONFIG_DIR, QUARTERMASTER_STATE_DIR and QUARTERMASTER_STORE
when set. Nothing else your shell exports is carried over. Run install
again to refresh it, which restarts the ticker; put anything else workers
need in a drop-in beside quartermaster.conf.
`

func init() {
	registerSubcommand(cmdParentTap, registeredCommand{
		Name:  "service",
		Usage: "install|uninstall|status    run the web server as its own supervised service ([tap] standalone)",
		Run:   tapServiceCmd,
	})
	registerSubcommand(cmdParentTicker, registeredCommand{
		Name:  "service",
		Usage: "install|uninstall|status    run the ticker as a supervised service that restarts on failure",
		Run:   tickerServiceCmd,
	})
}

func commandPlatform(env commandEnv) platformEnv {
	p := defaultPlatform
	if env.Getenv != nil {
		p.getenv = env.Getenv
	}
	return p
}

func tapServiceCmd(env commandEnv, args []string) error {
	p := commandPlatform(env)
	return tapServiceCmdOn(p, env, args, exec.LookPath, p.serviceControl)
}

func tickerServiceCmd(env commandEnv, args []string) error {
	p := commandPlatform(env)
	return tickerServiceCmdOn(p, env, args, exec.LookPath, p.serviceControl)
}

// serviceArgs parses `<install|uninstall|status> [--no-start] [--json]`.
// help is set for no subcommand or a request for the usage.
func serviceArgs(s supervisedService, args []string) (sub string, noStart, asJSON, help bool, err error) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		return "", false, false, true, nil
	}
	sub = args[0]
	fs := flag.NewFlagSet(s.cmd+" service "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	skipStart := new(bool)
	if sub == "install" {
		skipStart = fs.Bool("no-start", false, "write the service files without enabling or starting the service")
	}
	js := fs.Bool("json", false, "emit JSON")
	pos, perr := interspersed(fs, args[1:])
	if errors.Is(perr, flag.ErrHelp) {
		return sub, false, false, true, nil
	}
	if perr != nil || len(pos) > 0 || (sub != "install" && sub != "uninstall" && sub != "status") {
		return sub, false, false, false, fmt.Errorf("usage: quartermaster %s service install [--no-start] [--json] | uninstall [--json] | status [--json]", s.cmd)
	}
	return sub, *skipStart, *js, false, nil
}

func writeServiceActions(w io.Writer, asJSON bool, actions, notes []string, none string) error {
	if asJSON {
		return writeJSONLine(w, struct {
			OK      bool     `json:"ok"`
			Actions []string `json:"actions"`
			Notes   []string `json:"notes,omitempty"`
		}{OK: true, Actions: actions, Notes: notes})
	}
	if len(actions) == 0 && none != "" {
		actions = []string{none}
	}
	for _, line := range append(slices.Clone(actions), notes...) {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

// tapServiceInstallCheck refuses an install the config does not ask for:
// with [tap] off `tap serve` exits at once, and without standalone the ticker
// starts a server of its own on the same listener.
func tapServiceInstallCheck(cfg Config) error {
	switch {
	case !cfg.Tap.Enabled && !cfg.Tap.Standalone:
		return errors.New("tap service install: [tap] is off; set `enabled = true` (with devices) and `standalone = true` under [tap] in config.toml first")
	case !cfg.Tap.Enabled:
		return errors.New("tap service install: [tap] enabled is false, so `tap serve` would exit at once; set `enabled = true` (with devices) under [tap] in config.toml first")
	case !cfg.Tap.Standalone:
		return errors.New("tap service install: [tap] standalone is false, so the ticker serves the web server itself and the two would fight for the listener; set `standalone = true` under [tap] in config.toml first")
	}
	return nil
}

type tapServiceStatus struct {
	Service    string   `json:"service"`
	Installed  bool     `json:"installed"`
	Active     string   `json:"active"`
	PID        int      `json:"pid,omitempty"`
	Enabled    bool     `json:"tap_enabled"`
	Standalone bool     `json:"tap_standalone"`
	Agrees     bool     `json:"config_agrees"`
	Warnings   []string `json:"warnings,omitempty"`
}

// serviceActive is the service manager's word on m for a status line.
func serviceActive(m serviceManager, installed bool) (string, int) {
	if !installed {
		return "inactive", 0
	}
	st := m.state()
	switch {
	case !st.Known:
		return "unknown", 0
	case st.Active == "":
		return "inactive", st.PID
	}
	return st.Active, st.PID
}

func tapServiceStatusOn(p platformEnv, cfg Config) tapServiceStatus {
	m := tapService.manager(p)
	st := tapServiceStatus{Service: m.name(), Installed: tapService.installedOn(p), Enabled: cfg.Tap.Enabled, Standalone: cfg.Tap.Standalone}
	st.Active, st.PID = serviceActive(m, st.Installed)
	st.Agrees = st.Installed == (st.Enabled && st.Standalone)
	switch {
	case st.Installed && !st.Enabled:
		st.Warnings = append(st.Warnings, "[tap] enabled is false: `tap serve` has nothing to serve and the service stops itself; set enabled = true and run `quartermaster tap service install` again, or run `quartermaster tap service uninstall`")
	case st.Installed && !st.Standalone:
		st.Warnings = append(st.Warnings, "[tap] standalone is false: a ticker started with this config serves the web server too, and the two fight for the listener until the service next restarts and stops itself; set standalone = true and restart the ticker, or run `quartermaster tap service uninstall`")
	case !st.Installed && st.Enabled && st.Standalone:
		st.Warnings = append(st.Warnings, "[tap] standalone is true but the service is not installed: the ticker leaves the listener alone and nothing serves the web server; run `quartermaster tap service install`")
	}
	return st
}

func serviceStatusLine(name string, installed bool, active string, pid int) string {
	if !installed {
		return name + ": not installed"
	}
	line := name + ": installed, " + active
	if pid != 0 {
		line += fmt.Sprintf(" (pid %d)", pid)
	}
	return line
}

func (st tapServiceStatus) lines() []string {
	lines := []string{serviceStatusLine(st.Service, st.Installed, st.Active, st.PID)}
	cfg := fmt.Sprintf("[tap] enabled = %t, standalone = %t: ", st.Enabled, st.Standalone)
	switch {
	case !st.Enabled:
		cfg += "the web server is off"
	case st.Standalone:
		cfg += "the web server runs as its own service"
	default:
		cfg += "the ticker serves the web server"
	}
	lines = append(lines, cfg)
	for _, w := range st.Warnings {
		lines = append(lines, "warning: "+w)
	}
	return lines
}

func tapServiceCmdOn(p platformEnv, env commandEnv, args []string, lookPath func(string) (string, error), serviceCtl func(args ...string) error) error {
	p = p.withDefaults()
	sub, noStart, asJSON, help, err := serviceArgs(tapService, args)
	if help {
		_, err = fmt.Fprint(env.Stdout, tapServiceUsage)
		return err
	}
	if err != nil {
		return err
	}
	switch sub {
	case "install":
		if err := tapServiceInstallCheck(env.Cfg); err != nil {
			return err
		}
		res, err := tapService.installOn(p, env.Cfg, p.userServiceDir(), lookPath, serviceCtl, noStart, nil)
		if err != nil {
			return err
		}
		if pid := runningPID(); pid != 0 && !noStart {
			res.Notes = append(res.Notes, fmt.Sprintf("note: the ticker (pid %d) holds the listener if it started before [tap] standalone was set; restart it (`quartermaster ticker stop`, then `quartermaster ticker start`) and the service binds within 5s", pid))
		}
		return writeServiceActions(env.Stdout, asJSON, res.Actions, res.Notes, "")
	case "uninstall":
		lines, err := tapService.uninstallOn(p, p.userServiceDir(), serviceCtl)
		if err != nil {
			return err
		}
		var notes []string
		if env.Cfg.Tap.Enabled && env.Cfg.Tap.Standalone {
			notes = append(notes, "note: [tap] standalone is still true, so nothing serves the web server now; set `standalone = false` under [tap] in config.toml and restart the ticker to serve it from there again")
		}
		return writeServiceActions(env.Stdout, asJSON, lines, notes, "tap service not installed")
	default:
		st := tapServiceStatusOn(p, env.Cfg)
		if asJSON {
			return writeJSONLine(env.Stdout, st)
		}
		_, err := fmt.Fprintln(env.Stdout, strings.Join(st.lines(), "\n"))
		return err
	}
}

type tickerServiceStatus struct {
	Service    string   `json:"service"`
	Installed  bool     `json:"installed"`
	Active     string   `json:"active"`
	PID        int      `json:"pid,omitempty"`
	TickerPID  int      `json:"ticker_pid,omitempty"`
	Supervised bool     `json:"supervised"`
	Warnings   []string `json:"warnings,omitempty"`
}

func tickerServiceStatusOn(p platformEnv) tickerServiceStatus {
	m := tickerService.manager(p)
	st := tickerServiceStatus{Service: m.name(), Installed: tickerService.installedOn(p), TickerPID: runningPID()}
	st.Active, st.PID = serviceActive(m, st.Installed)
	st.Supervised = st.Installed && st.TickerPID != 0 && st.TickerPID == st.PID
	if st.Installed && st.TickerPID != 0 && st.Active != "unknown" && !st.Supervised {
		st.Warnings = append(st.Warnings, fmt.Sprintf("the ticker (pid %d) runs outside the service; run `quartermaster ticker start` to move it under the service", st.TickerPID))
	}
	return st
}

func (st tickerServiceStatus) lines() []string {
	lines := []string{serviceStatusLine(st.Service, st.Installed, st.Active, st.PID)}
	switch {
	case st.TickerPID == 0:
		lines = append(lines, "ticker not running")
	case st.Supervised:
		lines = append(lines, fmt.Sprintf("ticker running (pid %d), supervised by the service", st.TickerPID))
	default:
		lines = append(lines, fmt.Sprintf("ticker running (pid %d), detached", st.TickerPID))
	}
	for _, w := range st.Warnings {
		lines = append(lines, "warning: "+w)
	}
	return lines
}

func tickerServiceCmdOn(p platformEnv, env commandEnv, args []string, lookPath func(string) (string, error), serviceCtl func(args ...string) error) error {
	p = p.withDefaults()
	sub, noStart, asJSON, help, err := serviceArgs(tickerService, args)
	if help {
		_, err = fmt.Fprint(env.Stdout, tickerServiceUsage)
		return err
	}
	if err != nil {
		return err
	}
	switch sub {
	case "install":
		m := serviceManager{svc: tickerService, p: p, ctl: serviceCtl}
		stopped := 0
		res, err := tickerService.installOn(p, env.Cfg, p.userServiceDir(), lookPath, serviceCtl, noStart, func() (string, error) {
			// The service's ticker refuses to start beside one already
			// running; its own is replaced by the restart that follows.
			pid := runningPID()
			if pid == 0 || m.state().PID == pid {
				return "", nil
			}
			if err := tickerSignalStop(pid); err != nil {
				return "", err
			}
			stopped = pid
			return fmt.Sprintf("stopped the detached ticker (pid %d)", pid), nil
		})
		if err != nil {
			if stopped != 0 && runningPID() == 0 {
				return fmt.Errorf("%w; the detached ticker (pid %d) was stopped for the handover, so run `quartermaster ticker start` to start it again", err, stopped)
			}
			return err
		}
		if pid := runningPID(); pid != 0 && noStart {
			res.Notes = append(res.Notes, fmt.Sprintf("note: the ticker (pid %d) still runs detached; `quartermaster ticker start` moves it under the service", pid))
		}
		return writeServiceActions(env.Stdout, asJSON, res.Actions, res.Notes, "")
	case "uninstall":
		lines, err := tickerService.uninstallOn(p, p.userServiceDir(), serviceCtl)
		if err != nil {
			return err
		}
		var notes []string
		if len(lines) > 0 && runningPID() == 0 {
			notes = append(notes, "note: the ticker is stopped; `quartermaster ticker start` starts it detached, as before the service")
		}
		return writeServiceActions(env.Stdout, asJSON, lines, notes, "ticker service not installed")
	default:
		st := tickerServiceStatusOn(p)
		if asJSON {
			return writeJSONLine(env.Stdout, st)
		}
		_, err := fmt.Fprintln(env.Stdout, strings.Join(st.lines(), "\n"))
		return err
	}
}
