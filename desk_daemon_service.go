package main

import (
	"bytes"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
)

//go:embed systemd/quartermaster-desk-daemon.service
var deskDaemonUnits embed.FS

const (
	deskDaemonService        = "quartermaster-desk-daemon.service"
	launchdDeskDaemonLabel   = "com.travisjeffery.quartermaster.desk-daemon"
	launchdDeskDaemonTmpl    = launchdDeskDaemonLabel + ".plist.tmpl"
	deskDaemonLaunchdLogName = "quartermaster-desk-daemon.log"
)

type deskDaemonServiceResult struct {
	Actions []string `json:"actions"`
	Notes   []string `json:"notes,omitempty"`
}

type deskDaemonLaunchdPlistData struct {
	Label     string
	Binary    string
	TasksDir  string
	ConfigEnv string
	StateEnv  string
	StoreEnv  string
	Path      string
	LogPath   string
}

type serviceFileBackup struct {
	path    string
	data    []byte
	existed bool
}

func snapshotServiceFile(path string) (serviceFileBackup, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return serviceFileBackup{path: path}, nil
	}
	if err != nil {
		return serviceFileBackup{}, err
	}
	return serviceFileBackup{path: path, data: b, existed: true}, nil
}

func (b serviceFileBackup) restore() {
	if b.existed {
		_ = writeAtomic(b.path, b.data)
		return
	}
	_ = os.Remove(b.path)
}

func validateServiceLiteral(field, s string) error {
	if strings.ContainsAny(s, "\r\n\x00") {
		return fmt.Errorf("%s must not contain newlines or NUL bytes", field)
	}
	return nil
}

func systemdQuoteStrict(s string) string {
	if !strings.ContainsAny(s, " \t\"\\'") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// systemdEscapeEnvLiteral escapes a literal Environment= value for systemd so
// specifiers (%) and quoting/whitespace characters are preserved safely.
func systemdEscapeEnvLiteral(field, s string) (string, error) {
	if err := validateServiceLiteral(field, s); err != nil {
		return "", err
	}
	return systemdQuoteStrict(strings.ReplaceAll(s, "%", "%%")), nil
}

// systemdEscapeExecPath escapes the executable path of an ExecStart= line for
// systemd. systemd expands specifiers (%) on the executable path but does NOT
// perform environment-variable substitution or $$ unescaping on command->path;
// when the path contains '$', prefixing ':' disables env-var substitution on
// the command line so argv[0] stays literal too.
func systemdEscapeExecPath(field, s string) (string, error) {
	escaped, err := systemdEscapeEnvLiteral(field, s)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(s, '$') {
		return ":" + escaped, nil
	}
	return escaped, nil
}

// validateDeskDaemonInstallConfig checks the exact config preconditions that
// `serve-desk` enforces at startup, without creating or modifying desk files.
func validateDeskDaemonInstallConfig(cfg Config, getenv func(string) string) error {
	if _, err := cfg.resolvedStoreBackend(getenv); err != nil {
		return err
	}
	if !cfg.Delegated() {
		return fmt.Errorf("desk daemon requires coordinator_mode = %q (currently %q)", coordinatorModeDelegated, cfg.coordinatorMode())
	}
	if cfg.deskAgent() != "pi" {
		return fmt.Errorf("desk daemon runs pi only; [delegated] desk_agent is %q", cfg.deskAgent())
	}
	if key := deskDaemonConflictingArg(cfg.deskArgs("pi")); key != "" {
		return fmt.Errorf("desk daemon owns pi's mode, session and control sockets; remove %s from [agents.pi] coordinator_args", key)
	}
	return nil
}

func deskDaemonExcludedShimDirs(p platformEnv) []string {
	p = p.withDefaults()
	var dirs []string
	add := func(base string) {
		if base == "" {
			return
		}
		for _, sub := range []string{"shims", "bd-shims"} {
			d := filepath.Clean(filepath.Join(base, sub))
			dirs = append(dirs, d)
			if resolved, err := filepath.EvalSymlinks(d); err == nil {
				dirs = append(dirs, filepath.Clean(resolved))
			}
		}
	}
	var stateBase string
	for _, k := range envNames("STATE_DIR") {
		if v := strings.TrimSpace(p.getenv(k)); v != "" {
			stateBase = v
			break
		}
	}
	if stateBase != "" {
		add(stateBase)
	} else if home, err := p.homeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".local", "state", toolName))
	}
	return dedupe(dirs)
}

func isExcludedShimPath(bin string, excludedDirs []string) bool {
	if isShim(bin) {
		return true
	}
	dir := filepath.Clean(filepath.Dir(bin))
	if slices.Contains(excludedDirs, dir) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && slices.Contains(excludedDirs, filepath.Clean(resolved)) {
		return true
	}
	return false
}

// deskDaemonSearchPathOn builds the service PATH so serve-desk and its Pi
// child can locate quartermaster, pi, node, mise shims, and core CLI tools
// without baking quartermaster's own worker shim directories into PATH.
func deskDaemonSearchPathOn(p platformEnv, qmBin string, lookPath func(string) (string, error), shims string) []string {
	return serviceSearchPathOn(p, qmBin, lookPath, shims, nil)
}

// serviceSearchPathOn is deskDaemonSearchPathOn for a service that also runs
// the extra tools: their directories join the PATH the same way.
func serviceSearchPathOn(p platformEnv, qmBin string, lookPath func(string) (string, error), shims string, extra []string) []string {
	p = p.withDefaults()
	if lookPath == nil {
		lookPath = p.lookPath
	}
	tools := []string{"pi", "node", "bd", "gh", "herdr", "notify-send", "git"}
	defaults := []string{"/usr/local/bin", "/usr/bin", "/bin"}
	if p.goos == "darwin" {
		tools = []string{"pi", "node", "bd", "gh", "herdr", "osascript", "git"}
		defaults = []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"}
	}
	tools = append(tools, extra...)
	excluded := deskDaemonExcludedShimDirs(p)

	var dirs []string
	if qmBin != "" {
		dirs = append(dirs, filepath.Dir(qmBin))
	}
	if shims != "" {
		if fi, err := os.Stat(shims); err == nil && fi.IsDir() {
			dirs = append(dirs, shims)
		}
	}
	for _, tool := range tools {
		bin, err := lookPath(tool)
		if err != nil || bin == "" || isExcludedShimPath(bin, excluded) {
			continue
		}
		d := filepath.Clean(filepath.Dir(bin))
		if slices.Contains(defaults, d) {
			continue
		}
		dirs = append(dirs, d)
	}
	return dedupe(append(dirs, defaults...))
}

func deskDaemonHasPi(lookPath func(string) (string, error), shims string) bool {
	if lookPath != nil {
		if bin, err := lookPath("pi"); err == nil && strings.TrimSpace(bin) != "" {
			return true
		}
	}
	if shims != "" {
		if fi, err := os.Stat(filepath.Join(shims, "pi")); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

func deskDaemonDropIn(p platformEnv, cfg Config, qmBin string, searchPath []string) (string, error) {
	return serviceDropIn(p, cfg, "desk daemon install", qmBin, "desk daemon serve-desk", searchPath)
}

// serviceDropIn is a supervised unit's machine-specific part, written by
// `quartermaster <by>`: the store and directory environment the installing
// shell resolved, a PATH, and an ExecStart running the installed binary with
// args.
func serviceDropIn(p platformEnv, cfg Config, by, qmBin, args string, searchPath []string) (string, error) {
	p = p.withDefaults()
	backend, err := cfg.resolvedStoreBackend(p.getenv)
	if err != nil {
		return "", err
	}
	var s strings.Builder
	fmt.Fprintf(&s, "# Written by `quartermaster %s`; run it again to refresh.\n", by)
	s.WriteString("[Service]\n")

	if backend != storeBackendPG {
		// Both spellings, because a unit outlives the build that wrote it and
		// bd reads only the old one (compat_config.go).
		if tasksDir := strings.TrimSpace(cfg.TasksDir); tasksDir != "" {
			for _, name := range []string{envTasksDir, compatEnvTasksDir} {
				v, err := systemdEscapeEnvLiteral(name, name+"="+tasksDir)
				if err != nil {
					return "", err
				}
				fmt.Fprintf(&s, "Environment=%s\n", v)
			}
		}
	}
	if cfgEnv := strings.TrimSpace(p.getenv("QUARTERMASTER_CONFIG_DIR")); cfgEnv != "" {
		v, err := systemdEscapeEnvLiteral("QUARTERMASTER_CONFIG_DIR", "QUARTERMASTER_CONFIG_DIR="+cfgEnv)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&s, "Environment=%s\n", v)
	}
	if stateEnv := strings.TrimSpace(p.getenv("QUARTERMASTER_STATE_DIR")); stateEnv != "" {
		v, err := systemdEscapeEnvLiteral("QUARTERMASTER_STATE_DIR", "QUARTERMASTER_STATE_DIR="+stateEnv)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&s, "Environment=%s\n", v)
	}
	if storeEnv := strings.TrimSpace(p.getenv(storeBackendEnv)); storeEnv != "" {
		v, err := systemdEscapeEnvLiteral(storeBackendEnv, storeBackendEnv+"="+storeEnv)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&s, "Environment=%s\n", v)
	}
	pathVal, err := systemdEscapeEnvLiteral("PATH", "PATH="+strings.Join(searchPath, ":"))
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&s, "Environment=%s\n", pathVal)

	execBin, err := systemdEscapeExecPath("quartermaster binary", qmBin)
	if err != nil {
		return "", err
	}
	s.WriteString("ExecStart=\n")
	fmt.Fprintf(&s, "ExecStart=%s %s\n", execBin, args)
	return s.String(), nil
}

func renderDeskDaemonLaunchAgentPlist(p platformEnv, cfg Config, qmBin string, searchPath []string, logPath string) ([]byte, error) {
	return renderServiceLaunchAgentPlist(p, cfg, launchdDeskDaemonTmpl, launchdDeskDaemonLabel, qmBin, searchPath, logPath)
}

// renderServiceLaunchAgentPlist renders the LaunchAgent template tmplName for
// label with the environment serviceDropIn gives a systemd unit.
func renderServiceLaunchAgentPlist(p platformEnv, cfg Config, tmplName, label, qmBin string, searchPath []string, logPath string) ([]byte, error) {
	p = p.withDefaults()
	backend, err := cfg.resolvedStoreBackend(p.getenv)
	if err != nil {
		return nil, err
	}
	tasksDir := ""
	if backend != storeBackendPG {
		tasksDir = strings.TrimSpace(cfg.TasksDir)
	}
	data := deskDaemonLaunchdPlistData{
		Label:     label,
		Binary:    qmBin,
		TasksDir:  tasksDir,
		ConfigEnv: strings.TrimSpace(p.getenv("QUARTERMASTER_CONFIG_DIR")),
		StateEnv:  strings.TrimSpace(p.getenv("QUARTERMASTER_STATE_DIR")),
		StoreEnv:  strings.TrimSpace(p.getenv(storeBackendEnv)),
		Path:      strings.Join(searchPath, ":"),
		LogPath:   logPath,
	}
	for _, check := range []struct{ field, val string }{
		{"quartermaster binary", data.Binary},
		{envTasksDir, data.TasksDir},
		{"QUARTERMASTER_CONFIG_DIR", data.ConfigEnv},
		{"QUARTERMASTER_STATE_DIR", data.StateEnv},
		{storeBackendEnv, data.StoreEnv},
		{"PATH", data.Path},
		{"log path", data.LogPath},
	} {
		if err := validateServiceLiteral(check.field, check.val); err != nil {
			return nil, err
		}
	}
	raw, err := launchdTemplates.ReadFile("launchd/" + tmplName)
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New(tmplName).Funcs(template.FuncMap{"xml": xmlEscape}).Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func deskDaemonInstallNotes(p platformEnv, cfg Config, lookPath func(string) (string, error), shims string) []string {
	var notes []string
	switch {
	case !cfg.Desk.Daemon && !cfg.Desk.InboxSocket:
		notes = append(notes, "note: [desk] daemon and inbox_socket are false; serve-desk still runs for `quartermaster desk attach` and /inbox — set `daemon = true` (for bare `quartermaster desk`) and `inbox_socket = true` (for desk-inbox.sock wakeups) under [desk] in config.toml if desired")
	case !cfg.Desk.Daemon:
		notes = append(notes, "note: [desk] daemon is false; serve-desk still runs for `quartermaster desk attach` and /inbox — set `daemon = true` under [desk] in config.toml so bare `quartermaster desk` attaches to it")
	case !cfg.Desk.InboxSocket:
		notes = append(notes, "note: [desk] inbox_socket is false; set `inbox_socket = true` under [desk] in config.toml to let the daemon receive desk-inbox.sock wakeups when no in-process desk TUI is running")
	}
	if !deskDaemonHasPi(lookPath, shims) {
		notes = append(notes, "note: `pi` was not found on PATH or in mise shims; ensure `pi` is available on the unit PATH before starting the service")
	}
	if p.goos == "linux" {
		notes = append(notes, `note: on Linux, run `+"`"+`loginctl enable-linger "$USER"`+"`"+` if you want the user service to keep running across logouts and start at boot`)
	}
	return notes
}

// deskDaemonInstall writes and activates the supervised desk daemon background
// service (systemd user unit on Linux, LaunchAgent plist on macOS).
func deskDaemonInstall(cfg Config, dir string, lookPath func(string) (string, error), serviceCtl func(args ...string) error, noStart bool) (deskDaemonServiceResult, error) {
	return deskDaemonInstallOn(defaultPlatform, cfg, dir, lookPath, serviceCtl, noStart)
}

func deskDaemonInstallOn(p platformEnv, cfg Config, dir string, lookPath func(string) (string, error), serviceCtl func(args ...string) error, noStart bool) (deskDaemonServiceResult, error) {
	p = p.withDefaults()
	if lookPath == nil {
		lookPath = p.lookPath
	}
	if serviceCtl == nil {
		serviceCtl = p.serviceControl
	}
	switch p.goos {
	case "linux", "darwin":
	default:
		return deskDaemonServiceResult{}, fmt.Errorf("desk daemon install: unsupported OS %q (supported: linux, darwin)", p.goos)
	}
	if strings.TrimSpace(dir) == "" {
		return deskDaemonServiceResult{}, errors.New("desk daemon install: user service directory is empty")
	}
	if err := validateDeskDaemonInstallConfig(cfg, p.getenv); err != nil {
		return deskDaemonServiceResult{}, err
	}
	qmBin, err := installedBinaryOn(p)
	if err != nil {
		return deskDaemonServiceResult{}, err
	}
	shims := miseShimsOn(p)
	searchPath := deskDaemonSearchPathOn(p, qmBin, lookPath, shims)

	res := deskDaemonServiceResult{Actions: []string{}}
	switch p.goos {
	case "linux":
		unitBytes, err := deskDaemonUnits.ReadFile("systemd/" + deskDaemonService)
		if err != nil {
			return res, err
		}
		dropInBody, err := deskDaemonDropIn(p, cfg, qmBin, searchPath)
		if err != nil {
			return res, err
		}
		unitPath := filepath.Join(dir, deskDaemonService)
		dropInDir := filepath.Join(dir, deskDaemonService+".d")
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

		rollbackFiles := func() {
			dropInBackup.restore()
			unitBackup.restore()
			if !dropInDirExisted {
				_ = os.Remove(dropInDir)
			}
		}

		if err := writeAtomic(unitPath, unitBytes); err != nil {
			return res, err
		}
		res.Actions = append(res.Actions, "wrote "+unitPath)

		if err := writeAtomic(dropInPath, []byte(dropInBody)); err != nil {
			rollbackFiles()
			return res, err
		}
		res.Actions = append(res.Actions, "wrote "+dropInPath)

		ctlArgs := [][]string{{"daemon-reload"}}
		if !noStart {
			ctlArgs = append(ctlArgs, []string{"enable", "--now", deskDaemonService})
		}
		reloaded := false
		for _, a := range ctlArgs {
			if err := serviceCtl(a...); err != nil {
				if len(a) > 0 && a[0] == "enable" && !unitBackup.existed {
					_ = serviceCtl("disable", deskDaemonService)
				}
				rollbackFiles()
				if reloaded {
					_ = serviceCtl("daemon-reload")
				}
				return res, err
			}
			res.Actions = append(res.Actions, "systemctl --user "+strings.Join(a, " "))
			if len(a) > 0 && a[0] == "daemon-reload" {
				reloaded = true
			}
		}
		res.Notes = deskDaemonInstallNotes(p, cfg, lookPath, shims)
		return res, nil

	case "darwin":
		home, err := p.homeDir()
		if err != nil || home == "" {
			return res, fmt.Errorf("resolve home directory: %v", err)
		}
		logPath := filepath.Join(home, "Library", "Logs", deskDaemonLaunchdLogName)
		plistBody, err := renderDeskDaemonLaunchAgentPlist(p, cfg, qmBin, searchPath, logPath)
		if err != nil {
			return res, err
		}
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			return res, err
		}
		plistPath := filepath.Join(dir, launchdDeskDaemonLabel+".plist")
		plistBackup, err := snapshotServiceFile(plistPath)
		if err != nil {
			return res, err
		}
		if err := writeAtomic(plistPath, plistBody); err != nil {
			return res, err
		}
		res.Actions = append(res.Actions, "wrote "+plistPath)

		if !noStart {
			uid := p.getuid()
			domain := fmt.Sprintf("gui/%d", uid)
			target := fmt.Sprintf("gui/%d/%s", uid, launchdDeskDaemonLabel)
			bootedOut := false
			if err := serviceCtl("bootout", target); err == nil {
				bootedOut = true
				res.Actions = append(res.Actions, "launchctl bootout "+target)
			}
			if err := serviceCtl("bootstrap", domain, plistPath); err != nil {
				plistBackup.restore()
				if bootedOut && plistBackup.existed {
					_ = serviceCtl("bootstrap", domain, plistPath)
				}
				return res, err
			}
			res.Actions = append(res.Actions, "launchctl bootstrap "+domain+" "+plistPath)
		}
		res.Notes = deskDaemonInstallNotes(p, cfg, lookPath, shims)
		return res, nil
	}
	return res, nil
}

// deskDaemonUninstall stops and removes the supervised desk daemon background
// service. It is idempotent when already uninstalled.
func deskDaemonUninstall(dir string, serviceCtl func(args ...string) error) ([]string, error) {
	return deskDaemonUninstallOn(defaultPlatform, dir, serviceCtl)
}

func deskDaemonUninstallOn(p platformEnv, dir string, serviceCtl func(args ...string) error) ([]string, error) {
	p = p.withDefaults()
	if serviceCtl == nil {
		serviceCtl = p.serviceControl
	}
	switch p.goos {
	case "linux":
		if strings.TrimSpace(dir) == "" {
			return nil, errors.New("desk daemon uninstall: user service directory is empty")
		}
		lines := []string{}
		if err := serviceCtl("disable", "--now", deskDaemonService); err == nil {
			lines = append(lines, "systemctl --user disable --now "+deskDaemonService)
		}
		for _, path := range []string{
			filepath.Join(dir, deskDaemonService+".d", toolName+".conf"),
			filepath.Join(dir, deskDaemonService),
		} {
			if err := os.Remove(path); err == nil {
				lines = append(lines, "removed "+path)
			} else if !os.IsNotExist(err) {
				return lines, err
			}
		}
		_ = os.Remove(filepath.Join(dir, deskDaemonService+".d"))
		if err := serviceCtl("daemon-reload"); err != nil {
			return lines, err
		}
		lines = append(lines, "systemctl --user daemon-reload")
		return lines, nil

	case "darwin":
		if strings.TrimSpace(dir) == "" {
			return nil, errors.New("desk daemon uninstall: user service directory is empty")
		}
		lines, err := p.uninstallLaunchAgent(launchdDeskDaemonLabel, dir, serviceCtl)
		if lines == nil {
			lines = []string{}
		}
		return lines, err

	default:
		return nil, fmt.Errorf("desk daemon uninstall: unsupported OS %q (supported: linux, darwin)", p.goos)
	}
}

func deskDaemonInstallCmd(env commandEnv, args []string) error {
	p := defaultPlatform
	if env.Getenv != nil {
		p.getenv = env.Getenv
	}
	return deskDaemonInstallCmdOn(p, env, args, exec.LookPath, p.serviceControl)
}

func deskDaemonInstallCmdOn(p platformEnv, env commandEnv, args []string, lookPath func(string) (string, error), serviceCtl func(args ...string) error) error {
	fs := flag.NewFlagSet("desk daemon install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	noStart := fs.Bool("no-start", false, "write unit/plist files without enabling or starting the service")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon install [--no-start] [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon install [--no-start] [--json]")
	}
	res, err := deskDaemonInstallOn(p, env.Cfg, p.userServiceDir(), lookPath, serviceCtl, *noStart)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, struct {
			OK      bool     `json:"ok"`
			Actions []string `json:"actions"`
			Notes   []string `json:"notes,omitempty"`
		}{
			OK:      true,
			Actions: res.Actions,
			Notes:   res.Notes,
		})
	}
	for _, line := range res.Actions {
		if _, err := fmt.Fprintln(env.Stdout, line); err != nil {
			return err
		}
	}
	for _, note := range res.Notes {
		if _, err := fmt.Fprintln(env.Stdout, note); err != nil {
			return err
		}
	}
	return nil
}

func deskDaemonUninstallCmd(env commandEnv, args []string) error {
	p := defaultPlatform
	if env.Getenv != nil {
		p.getenv = env.Getenv
	}
	return deskDaemonUninstallCmdOn(p, env, args, p.serviceControl)
}

func deskDaemonUninstallCmdOn(p platformEnv, env commandEnv, args []string, serviceCtl func(args ...string) error) error {
	fs := flag.NewFlagSet("desk daemon uninstall", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon uninstall [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon uninstall [--json]")
	}
	lines, err := deskDaemonUninstallOn(p, p.userServiceDir(), serviceCtl)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, struct {
			OK      bool     `json:"ok"`
			Actions []string `json:"actions"`
		}{
			OK:      true,
			Actions: lines,
		})
	}
	if len(lines) == 0 {
		_, err = fmt.Fprintln(env.Stdout, "desk daemon service not installed")
		return err
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(env.Stdout, line); err != nil {
			return err
		}
	}
	return nil
}
