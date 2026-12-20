package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"
	"time"
)

//go:embed launchd/*.plist.tmpl
var launchdTemplates embed.FS

const (
	launchdExecutorLabel = "com.travisjeffery.quartermaster.executor"
	launchdDigestLabel   = "com.travisjeffery.quartermaster.digest"
	launchdExecutorTmpl  = launchdExecutorLabel + ".plist.tmpl"
	launchdDigestTmpl    = launchdDigestLabel + ".plist.tmpl"
)

// platformEnv holds injectable OS primitives so macOS and Linux paths are all
// unit-testable regardless of the host running go test.
type platformEnv struct {
	goos      string
	lookPath  func(string) (string, error)
	getenv    func(string) string
	homeDir   func() (string, error)
	getuid    func() int
	startCmd  func(name string, args ...string) error
	runCmd    func(ctx context.Context, name string, args ...string) ([]byte, error)
	runStdin  func(ctx context.Context, stdin, name string, args ...string) error
	runNotify func(ctx context.Context, name string, args ...string) desktopResult
}

var defaultPlatform = platformEnv{}

func (p platformEnv) withDefaults() platformEnv {
	if p.goos == "" {
		p.goos = runtime.GOOS
	}
	if p.lookPath == nil {
		p.lookPath = exec.LookPath
	}
	if p.getenv == nil {
		p.getenv = os.Getenv
	}
	if p.homeDir == nil {
		p.homeDir = os.UserHomeDir
	}
	if p.getuid == nil {
		p.getuid = os.Getuid
	}
	if p.startCmd == nil {
		p.startCmd = defaultStartCmd
	}
	if p.runCmd == nil {
		p.runCmd = defaultRunCmd
	}
	if p.runStdin == nil {
		p.runStdin = defaultRunStdin
	}
	if p.runNotify == nil {
		p.runNotify = defaultRunNotify
	}
	return p
}

func defaultStartCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func defaultRunCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func defaultRunStdin(ctx context.Context, stdin, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	// Leave Stdout and Stderr nil (/dev/null) so clipboard helpers like wl-copy
	// and xclip that fork a background selection owner do not hang waiting for
	// stdout/stderr pipes to close.
	return cmd.Run()
}

func defaultRunNotify(ctx context.Context, name string, args ...string) desktopResult {
	cmd := exec.CommandContext(ctx, name, args...)
	if err := cmd.Start(); err != nil {
		return desktopResult{"failed", "notifier-unavailable"}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return desktopResult{"unknown", "notifier-timeout"}
		}
		return desktopResult{"unknown", "notifier-nonzero-exit"}
	}
	return desktopResult{"submitted", "notifier-exited-zero"}
}

func (p platformEnv) isSSH() bool {
	p = p.withDefaults()
	return p.getenv("SSH_TTY") != "" || p.getenv("SSH_CONNECTION") != ""
}

// hasLocalGUI reports whether a local desktop GUI session is available. On
// macOS a non-SSH terminal always has WindowServer/LaunchServices; on Linux it
// requires DISPLAY or WAYLAND_DISPLAY.
func (p platformEnv) hasLocalGUI() bool {
	p = p.withDefaults()
	switch p.goos {
	case "darwin":
		return true
	case "linux":
		return p.getenv("DISPLAY") != "" || p.getenv("WAYLAND_DISPLAY") != ""
	default:
		return false
	}
}

func (p platformEnv) configBaseDir() string {
	p = p.withDefaults()
	if d := p.getenv("XDG_CONFIG_HOME"); filepath.IsAbs(d) {
		return d
	}
	home, _ := p.homeDir()
	return filepath.Join(home, ".config")
}

// openURLCommand returns the OS command and arguments to open u.
func (p platformEnv) openURLCommand(u string) (string, []string, error) {
	p = p.withDefaults()
	switch p.goos {
	case "darwin":
		return "open", []string{u}, nil
	case "linux":
		return "xdg-open", []string{u}, nil
	default:
		return "", nil, fmt.Errorf("open URL: unsupported OS %q", p.goos)
	}
}

func (p platformEnv) openURL(u string) error {
	p = p.withDefaults()
	bin, args, err := p.openURLCommand(u)
	if err != nil {
		return err
	}
	path, err := p.lookPath(bin)
	if err != nil {
		return fmt.Errorf("%s: not found on PATH (%w)", bin, err)
	}
	if err := p.startCmd(path, args...); err != nil {
		return fmt.Errorf("%s: %w", bin, err)
	}
	return nil
}

type clipboardTool struct {
	bin  string
	args []string
}

func (p platformEnv) clipboardCandidates() ([]clipboardTool, error) {
	p = p.withDefaults()
	switch p.goos {
	case "darwin":
		return []clipboardTool{{bin: "pbcopy"}}, nil
	case "linux":
		wayland := clipboardTool{bin: "wl-copy"}
		xclip := clipboardTool{bin: "xclip", args: []string{"-selection", "clipboard"}}
		xsel := clipboardTool{bin: "xsel", args: []string{"--clipboard", "--input"}}
		// Prefer wl-copy on Wayland (or when DISPLAY is unset and wl-copy is on
		// PATH). On pure X11 (DISPLAY set, WAYLAND_DISPLAY unset), try X11
		// helpers first so an installed wl-copy does not fail needlessly.
		if p.getenv("WAYLAND_DISPLAY") != "" || p.getenv("DISPLAY") == "" {
			return []clipboardTool{wayland, xclip, xsel}, nil
		}
		return []clipboardTool{xclip, xsel, wayland}, nil
	default:
		return nil, fmt.Errorf("clipboard: unsupported OS %q", p.goos)
	}
}

// copyClipboard copies text to the local system clipboard.
func copyClipboard(text string) error {
	return defaultPlatform.copyClipboard(text)
}

func (p platformEnv) copyClipboard(text string) error {
	p = p.withDefaults()
	candidates, err := p.clipboardCandidates()
	if err != nil {
		return err
	}
	var tried []string
	var lastErr error
	foundAny := false
	for _, c := range candidates {
		tried = append(tried, c.bin)
		path, err := p.lookPath(c.bin)
		if err != nil {
			continue
		}
		foundAny = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = p.runStdin(ctx, text, path, c.args...)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("%s: %w", c.bin, err)
	}
	if !foundAny {
		return fmt.Errorf("clipboard: no clipboard tool found on PATH (tried %s)", strings.Join(tried, ", "))
	}
	return lastErr
}

// desktopNotification is one local notice, with how hard it may push.
// Urgency is the freedesktop word ("low", "normal", "critical"; empty is
// normal). Sticky asks the daemon to keep the card until the operator
// dismisses it, which is only for work that cannot move without them:
// a card that expires in seconds is no use to someone in another app.
// Open is a non-secret URL a click should open, when the shell supports
// click commands; other daemons ignore the hint and the card still shows.
type desktopNotification struct {
	Title   string
	Body    string
	Urgency string
	Sticky  bool
	Open    string
	Task    string // where a click should land, when one task is the point
}

func (n desktopNotification) urgency() string {
	switch n.Urgency {
	case "low", "critical":
		return n.Urgency
	default:
		return "normal"
	}
}

// desktopOpenURL accepts only a plain http(s) URL with no credentials, so a
// signed or secret link can never ride a notification click.
func desktopOpenURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.ContainsAny(raw, " \t\r\n") {
		return ""
	}
	return u.String()
}

// desktopNotificationCommand returns the OS command and argv to display a local
// desktop notification. On macOS, title and body are passed through osascript's
// `on run argv` handler after `--` so untrusted text is never interpolated into
// AppleScript source or a shell command; osascript offers no urgency, sticky
// card or click, so those fields don't apply there.
func (p platformEnv) desktopNotificationCommand(title, body string) (string, []string, error) {
	return p.desktopNotificationCommandFor(desktopNotification{Title: title, Body: body})
}

func (p platformEnv) desktopNotificationCommandFor(n desktopNotification) (string, []string, error) {
	p = p.withDefaults()
	switch p.goos {
	case "darwin":
		return "osascript", []string{
			"-e", "on run argv",
			"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
			"-e", "end run",
			"--",
			n.Title,
			n.Body,
		}, nil
	case "linux":
		// The app name stays "quartermaster" even for critical cards. Some
		// shells let a bare notify-send critical alert through Do Not
		// Disturb; a named app doesn't get that pass, and the operator's
		// quiet setting should win over ours.
		args := []string{"--app-name", toolName, "--urgency", n.urgency()}
		if n.Sticky {
			// Expire 0 is the freedesktop "never expires". The sticky hint
			// says the same thing to shells that clamp a requested timeout
			// to their own maximum; daemons that don't know it ignore it.
			args = append(args, "--expire-time", "0", "--hint", "boolean:omarchy-sticky:true")
		}
		if open := desktopOpenURL(n.Open); open != "" {
			// A standard action needs notify-send to stay alive waiting for
			// the click, which a ticker shouldn't do. Shells that accept a
			// click command as a hint open the desk; the rest ignore it.
			argv, _ := json.Marshal([]string{"xdg-open", open})
			args = append(args, "--hint", "string:omarchy-exec-argv:"+string(argv))
		}
		return "notify-send", append(args, "--", n.Title, n.Body), nil
	default:
		return "", nil, fmt.Errorf("desktop notification: unsupported OS %q", p.goos)
	}
}

// sendDesktopNotification delivers a local desktop notification using the
// current OS's notification helper.
func sendDesktopNotification(ctx context.Context, title, body string) error {
	return defaultPlatform.sendDesktopNotification(ctx, title, body)
}

func (p platformEnv) sendDesktopNotification(ctx context.Context, title, body string) error {
	p = p.withDefaults()
	bin, args, err := p.desktopNotificationCommand(title, body)
	if err != nil {
		return err
	}
	path, err := p.lookPath(bin)
	if err != nil {
		return fmt.Errorf("%s: %w", bin, err)
	}
	out, err := p.runCmd(ctx, path, args...)
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%s: %v: %s", bin, err, msg)
		}
		return fmt.Errorf("%s: %w", bin, err)
	}
	return nil
}

// sendDesktopNotificationResult delivers a local desktop notification and
// preserves the start-vs-wait classification needed by desktop reconciliation:
// failure to start is retry-safe ("failed"), while timeout or non-zero exit
// after starting is ambiguous ("unknown").
func (p platformEnv) sendDesktopNotificationResult(ctx context.Context, title, body string) desktopResult {
	return p.sendDesktopNoticeResult(ctx, desktopNotification{Title: title, Body: body})
}

func (p platformEnv) sendDesktopNoticeResult(ctx context.Context, n desktopNotification) desktopResult {
	p = p.withDefaults()
	bin, args, err := p.desktopNotificationCommandFor(n)
	if err != nil {
		return desktopResult{"failed", "notifier-unavailable"}
	}
	path, err := p.lookPath(bin)
	if err != nil {
		return desktopResult{"failed", "notifier-unavailable"}
	}
	return p.runNotify(ctx, path, args...)
}

// userServiceDir returns the user background-service directory:
// ~/.config/systemd/user on Linux, ~/Library/LaunchAgents on macOS.
func (p platformEnv) userServiceDir() string {
	p = p.withDefaults()
	switch p.goos {
	case "linux":
		return filepath.Join(p.configBaseDir(), "systemd", "user")
	case "darwin":
		home, _ := p.homeDir()
		return filepath.Join(home, "Library", "LaunchAgents")
	default:
		return ""
	}
}

// serviceControl invokes the user service manager: `systemctl --user` on Linux
// and `launchctl` on macOS.
func (p platformEnv) serviceControl(args ...string) error {
	p = p.withDefaults()
	switch p.goos {
	case "linux":
		fullArgs := append([]string{"--user"}, args...)
		out, err := p.runCmd(context.Background(), "systemctl", fullArgs...)
		if err != nil {
			return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	case "darwin":
		out, err := p.runCmd(context.Background(), "launchctl", args...)
		if err != nil {
			return fmt.Errorf("launchctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		return fmt.Errorf("service control: unsupported OS %q (supported: linux, darwin)", p.goos)
	}
}

type launchdPlistData struct {
	Label    string
	Binary   string
	TasksDir string
	Path     string
	LogPath  string
}

func xmlEscape(s string) (string, error) {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func renderLaunchAgentPlist(name string, data launchdPlistData) ([]byte, error) {
	raw, err := launchdTemplates.ReadFile("launchd/" + name)
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New(name).Funcs(template.FuncMap{"xml": xmlEscape}).Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func installedBinaryOn(p platformEnv) (string, error) {
	p = p.withDefaults()
	home, err := p.homeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("resolve home directory: %v", err)
	}
	bin := filepath.Join(home, ".local", "bin", toolName)
	if _, err := os.Stat(bin); err != nil {
		return "", fmt.Errorf("%s is missing; run `quartermaster configure` first", bin)
	}
	return bin, nil
}

func (p platformEnv) installLaunchAgent(tmplName, label string, cfg Config, dir string, searchPath []string, logName string, serviceCtl func(args ...string) error) ([]string, error) {
	p = p.withDefaults()
	backend, err := cfg.resolvedStoreBackend(p.getenv)
	if err != nil {
		return nil, err
	}
	bin, err := installedBinaryOn(p)
	if err != nil {
		return nil, err
	}
	home, err := p.homeDir()
	if err != nil || home == "" {
		return nil, fmt.Errorf("resolve home directory: %v", err)
	}
	logPath := filepath.Join(home, "Library", "Logs", logName)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, err
	}
	tasksDir := ""
	if backend != storeBackendPG {
		tasksDir = cfg.TasksDir
	}
	content, err := renderLaunchAgentPlist(tmplName, launchdPlistData{
		Label:    label,
		Binary:   bin,
		TasksDir: tasksDir,
		Path:     strings.Join(searchPath, ":"),
		LogPath:  logPath,
	})
	if err != nil {
		return nil, err
	}
	plistPath := filepath.Join(dir, label+".plist")
	if err := writeAtomic(plistPath, content); err != nil {
		return nil, err
	}
	lines := []string{"wrote " + plistPath}

	uid := p.getuid()
	domain := fmt.Sprintf("gui/%d", uid)
	target := fmt.Sprintf("gui/%d/%s", uid, label)
	if err := serviceCtl("bootout", target); err == nil {
		lines = append(lines, "launchctl bootout "+target)
	}
	if err := serviceCtl("bootstrap", domain, plistPath); err != nil {
		return lines, err
	}
	lines = append(lines, "launchctl bootstrap "+domain+" "+plistPath)
	return lines, nil
}

func (p platformEnv) uninstallLaunchAgent(label, dir string, serviceCtl func(args ...string) error) ([]string, error) {
	p = p.withDefaults()
	var lines []string
	target := fmt.Sprintf("gui/%d/%s", p.getuid(), label)
	if err := serviceCtl("bootout", target); err == nil {
		lines = append(lines, "launchctl bootout "+target)
	}
	plistPath := filepath.Join(dir, label+".plist")
	if err := os.Remove(plistPath); err == nil {
		lines = append(lines, "removed "+plistPath)
	} else if !os.IsNotExist(err) {
		return lines, err
	}
	return lines, nil
}
