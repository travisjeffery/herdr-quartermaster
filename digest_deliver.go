package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"
)

// Slack delivery is off unless one of these is set, in the environment or in
// the digest's EnvironmentFile (~/.config/quartermaster/digest.env).
const (
	envDeliver      = "QUARTERMASTER_DIGEST_DELIVER"
	envSlackWebhook = "QUARTERMASTER_DIGEST_SLACK_WEBHOOK"
	envSlackToken   = "QUARTERMASTER_DIGEST_SLACK_TOKEN"
	envSlackChannel = "QUARTERMASTER_DIGEST_SLACK_CHANNEL"
)

var deliveryTargets = []string{"desktop", "slack", "stdout", "none"}

// parseDeliver reads --deliver: a comma-separated list of targets.
func parseDeliver(s string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, t := range strings.Split(s, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if !slices.Contains(deliveryTargets, t) {
			return nil, fmt.Errorf("--deliver %q: want any of %s", t, strings.Join(deliveryTargets, ","))
		}
		out[t] = true
	}
	return out, nil
}

// defaultDeliver is --deliver's default: QUARTERMASTER_DIGEST_DELIVER, else
// a desktop notification.
func defaultDeliver() string {
	if v := os.Getenv(envDeliver); v != "" {
		return v
	}
	return "desktop"
}

type digestDelivery struct {
	desktop func(title, body string) error
	slack   func(msg string) error
}

// runDigest builds the digest, writes it to digest.md, remembers this run
// and delivers it. The file is written every run; notifications only when
// something changed or something needs the user, unless always is set.
// When asJSON is true, the digest sections are written as JSON to stdout
// without changing digest.md or delivery behavior.
func runDigest(cfg Config, deliver string, always, asJSON bool, stdout io.Writer) error {
	return runDigestWith(cfg, liveDigestEnv(cfg), digestDelivery{
		desktop: notifyDesktop,
		slack:   func(msg string) error { return sendSlack(msg, os.Getenv, httpPost) },
	}, deliver, always, asJSON, time.Now(), stdout)
}

func runDigestWith(cfg Config, env digestEnv, delivery digestDelivery, deliver string, always, asJSON bool, now time.Time, stdout io.Writer) error {
	targets, err := parseDeliver(deliver)
	if err != nil {
		return err
	}
	start := time.Now()
	prev := loadDigestState()
	in, warnings, err := gatherDigest(env, prev)
	if err != nil {
		return err
	}
	d, next := buildDigestFor(in, prev, cfg, now)
	d.Warnings = warnings
	applyDigestPreSurfaceRecheck(&d, prev, &next, in.branch, digestPreSurfaceChecker(env, in))
	ledger, ledgerErr := loadOutboxLedger()
	if ledgerErr != nil {
		d.Warnings = append(d.Warnings, "outbox ledger: "+ledgerErr.Error())
	}
	candidates := applyDigestOutboxLedger(&d, ledger, now)
	text := renderDigest(d)
	if err := writeAtomic(digestPath(), []byte(text)); err != nil {
		return err
	}
	if asJSON {
		b, err := renderDigestJSON(d)
		if err != nil {
			return err
		}
		if _, err := stdout.Write(b); err != nil {
			return err
		}
	} else if targets["stdout"] {
		if _, err := io.WriteString(stdout, text); err != nil {
			return err
		}
	}
	// From 7 up the digest is all the operator hears, so it arrives even when empty:
	// quiet must look different from broken.
	notify := always || d.worthNotifying() || digestOnly(cfg)
	var sent []string
	var errs []string
	if notify && targets["desktop"] {
		title, body := d.summary(3)
		if err := delivery.desktop(title, body+"\n\nFull digest: "+digestPath()); err != nil {
			errs = append(errs, "desktop: "+err.Error())
		} else {
			sent = append(sent, "desktop")
		}
	}
	if notify && targets["slack"] {
		title, body := d.summary(10)
		msg := title + "\n" + body + "\n\nFull digest: " + digestPath()
		if err := delivery.slack(msg); err != nil {
			errs = append(errs, "slack: "+err.Error())
		} else {
			sent = append(sent, "slack")
		}
	}
	status := "not notified (nothing changed, nothing needs you)"
	if len(sent) > 0 {
		status = "notified " + strings.Join(sent, ", ")
	} else if notify {
		status = "no notification target"
	}
	if len(errs) > 0 {
		if !asJSON && !targets["stdout"] {
			fmt.Fprintf(stdout, "%s · %d changes · %d PRs in %d GraphQL queries · %s · wrote %s in %s\n",
				d.headline(), len(d.Changes), in.asked, in.queries, status, digestPath(), time.Since(start).Round(10*time.Millisecond))
		}
		return fmt.Errorf("delivery failed: %s", strings.Join(errs, "; "))
	}
	// Commit-after-delivery: advance the outbox ledger and digest state cursor
	// only after all requested deliveries have been confirmed.
	if err := commitDigestOutboxAndState(ledgerErr, candidates, next, now); err != nil {
		return err
	}
	if !asJSON && !targets["stdout"] {
		fmt.Fprintf(stdout, "%s · %d changes · %d PRs in %d GraphQL queries · %s · wrote %s in %s\n",
			d.headline(), len(d.Changes), in.asked, in.queries, status, digestPath(), time.Since(start).Round(10*time.Millisecond))
	}
	return nil
}

func commitDigestOutboxAndState(ledgerErr error, candidates []OutboxCandidate, next digestState, now time.Time) error {
	if ledgerErr == nil && (len(candidates) > 0 || outboxLedgerExists()) {
		if _, err := commitOutboxSurface(OutboxSurfaceDigest, candidates, now.UTC().Format(outboxCursorTimeFormat), true, now); err != nil {
			return err
		}
	}
	return saveDigestState(next)
}

// digestOnly says whether the global dial is in its digest-only reporting
// band (docs/design/autonomy-dial.md, "What TJ hears").
func digestOnly(cfg Config) bool {
	s, err := loadAutonomy()
	if err != nil {
		return true // can't tell: deliver rather than go quiet
	}
	g, _ := cfg.Autonomy.capped(s, "", cfg.Autonomy.global(s), autonomyStopped(), time.Now())
	return g >= digestOnlyLevel
}

const digestOnlyLevel = 7

func notifyDesktop(title, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return sendDesktopNotification(ctx, title, body)
}

// sendSlack posts msg through an incoming webhook, or as a bot to a channel
// or user id (a DM). Neither configured is an error: slack was asked for.
func sendSlack(msg string, getenv func(string) string, post func(url string, header http.Header, body []byte) ([]byte, error)) error {
	if hook := getenv(envSlackWebhook); hook != "" {
		body, _ := json.Marshal(map[string]string{"text": msg})
		_, err := post(hook, http.Header{"Content-Type": {"application/json"}}, body)
		return err
	}
	token, channel := getenv(envSlackToken), getenv(envSlackChannel)
	if token == "" || channel == "" {
		return fmt.Errorf("set %s, or %s and %s", envSlackWebhook, envSlackToken, envSlackChannel)
	}
	body, _ := json.Marshal(map[string]string{"channel": channel, "text": msg})
	out, err := post("https://slack.com/api/chat.postMessage", http.Header{
		"Content-Type":  {"application/json; charset=utf-8"},
		"Authorization": {"Bearer " + token},
	}, body)
	if err != nil {
		return err
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("chat.postMessage: %s", resp.Error)
	}
	return nil
}

func httpPost(url string, header http.Header, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = header
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return out, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// showDigest pages the last digest, writing one first if there is none. It
// is the plugin's digest pane.
func showDigest(cfg Config) error {
	if _, err := os.Stat(digestPath()); err != nil {
		if err := runDigest(cfg, "none", false, false, io.Discard); err != nil {
			return err
		}
	}
	if !term.IsTerminal(int(os.Stdout.Fd())) {
		b, err := os.ReadFile(digestPath())
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(b)
		return err
	}
	pager := os.Getenv("PAGER")
	if pager == "" {
		pager = "less -R"
	}
	cmd := exec.Command("sh", "-c", pager+` "$1"`, "pager", digestPath())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

//go:embed systemd/quartermaster-digest.service systemd/quartermaster-digest.timer
var digestUnits embed.FS

const (
	digestService = "quartermaster-digest.service"
	digestTimer   = "quartermaster-digest.timer"
)

func userUnitDir() string { return defaultPlatform.userServiceDir() }

// unitDropIn is a user unit's machine-specific part, written by `quartermaster
// <by>`: where bd's database is and a PATH that finds bd, gh and notify-send,
// which a user service started before the desktop session imports its
// environment would not have.
func unitDropIn(by, beadsDir string, path []string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "# Written by `quartermaster %s`; run it again to refresh.\n[Service]\n", by)
	if beadsDir != "" {
		fmt.Fprintf(&s, "Environment=%s\n", systemdQuote("BEADS_DIR="+beadsDir))
	}
	fmt.Fprintf(&s, "Environment=%s\n", systemdQuote("PATH="+strings.Join(path, ":")))
	return s.String()
}

func systemdQuote(s string) string {
	if !strings.ContainsAny(s, " \t\"\\") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// digestSearchPath lists the directories of the tools the digest runs, then
// mise's shims, if there are any, then the system directories. A version
// manager's install directory goes away on upgrade; its shims stay.
func digestSearchPath(lookPath func(string) (string, error), shims string) []string {
	return digestSearchPathOn(defaultPlatform, lookPath, shims)
}

func digestSearchPathOn(p platformEnv, lookPath func(string) (string, error), shims string) []string {
	p = p.withDefaults()
	tools := []string{"bd", "gh", "herdr", "notify-send", "git"}
	defaults := []string{"/usr/local/bin", "/usr/bin", "/bin"}
	if p.goos == "darwin" {
		tools = []string{"bd", "gh", "herdr", "osascript", "git"}
		defaults = []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"}
	}
	var dirs []string
	for _, tool := range tools {
		if bin, err := lookPath(tool); err == nil {
			dirs = append(dirs, filepath.Dir(bin))
		}
	}
	if fi, err := os.Stat(shims); err == nil && fi.IsDir() {
		dirs = append(dirs, shims)
	}
	return dedupe(append(dirs, defaults...))
}

func miseShims() string {
	return miseShimsOn(defaultPlatform)
}

func miseShimsOn(p platformEnv) string {
	p = p.withDefaults()
	if d := p.getenv("MISE_DATA_DIR"); d != "" {
		return filepath.Join(d, "shims")
	}
	home, _ := p.homeDir()
	return filepath.Join(home, ".local", "share", "mise", "shims")
}

// digestInstall writes the digest's background service (systemd user units on
// Linux, LaunchAgent plist on macOS) into dir and activates it.
func digestInstall(cfg Config, dir string, lookPath func(string) (string, error), systemctl func(args ...string) error) ([]string, error) {
	return digestInstallOn(defaultPlatform, cfg, dir, lookPath, systemctl)
}

func digestInstallOn(p platformEnv, cfg Config, dir string, lookPath func(string) (string, error), serviceCtl func(args ...string) error) ([]string, error) {
	p = p.withDefaults()
	switch p.goos {
	case "linux":
		if _, err := installedBinaryOn(p); err != nil {
			return nil, err
		}
		var lines []string
		for _, name := range []string{digestService, digestTimer} {
			b, err := digestUnits.ReadFile("systemd/" + name)
			if err != nil {
				return lines, err
			}
			if err := writeAtomic(filepath.Join(dir, name), b); err != nil {
				return lines, err
			}
			lines = append(lines, "wrote "+filepath.Join(dir, name))
		}
		dropIn := filepath.Join(dir, digestService+".d", toolName+".conf")
		if err := writeAtomic(dropIn, []byte(unitDropIn("digest install", cfg.BeadsDir, digestSearchPathOn(p, lookPath, miseShimsOn(p))))); err != nil {
			return lines, err
		}
		lines = append(lines, "wrote "+dropIn)
		for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", digestTimer}} {
			if err := serviceCtl(args...); err != nil {
				return lines, err
			}
			lines = append(lines, "systemctl --user "+strings.Join(args, " "))
		}
		return lines, nil
	case "darwin":
		return p.installLaunchAgent(launchdDigestTmpl, launchdDigestLabel, cfg, dir, digestSearchPathOn(p, lookPath, miseShimsOn(p)), "quartermaster-digest.log", serviceCtl)
	default:
		return nil, fmt.Errorf("digest install: unsupported OS %q (supported: linux, darwin)", p.goos)
	}
}

// digestUninstall stops the scheduled digest and removes what digestInstall wrote.
func digestUninstall(dir string, systemctl func(args ...string) error) ([]string, error) {
	return digestUninstallOn(defaultPlatform, dir, systemctl)
}

func digestUninstallOn(p platformEnv, dir string, serviceCtl func(args ...string) error) ([]string, error) {
	p = p.withDefaults()
	switch p.goos {
	case "linux":
		var lines []string
		if err := serviceCtl("disable", "--now", digestTimer); err == nil {
			lines = append(lines, "systemctl --user disable --now "+digestTimer)
		}
		for _, path := range []string{
			filepath.Join(dir, digestService+".d", toolName+".conf"),
			filepath.Join(dir, digestService),
			filepath.Join(dir, digestTimer),
		} {
			if err := os.Remove(path); err == nil {
				lines = append(lines, "removed "+path)
			} else if !os.IsNotExist(err) {
				return lines, err
			}
		}
		_ = os.Remove(filepath.Join(dir, digestService+".d"))
		return lines, serviceCtl("daemon-reload")
	case "darwin":
		return p.uninstallLaunchAgent(launchdDigestLabel, dir, serviceCtl)
	default:
		return nil, fmt.Errorf("digest uninstall: unsupported OS %q (supported: linux, darwin)", p.goos)
	}
}

// installedBinary checks for the ~/.local/bin link the units run.
func installedBinary() error {
	_, err := installedBinaryOn(defaultPlatform)
	return err
}

// systemctlUser invokes the OS user service manager (`systemctl --user` on
// Linux, `launchctl` on macOS).
func systemctlUser(args ...string) error {
	return defaultPlatform.serviceControl(args...)
}
