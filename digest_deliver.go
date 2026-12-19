package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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
	desktop           func(title, body string) error
	slack             func(msg string) error
	slackEffects      func(msg string, effects []OutboxIntent) error
	slackReceipts     outboxReceiptSource
	slackPreSendFence bool
}

// runDigest builds the digest, writes it to digest.md, remembers this run
// and delivers it. The file is written every run; notifications only when
// something changed or something needs the user, unless always is set.
// When asJSON is true, the digest sections are written as JSON to stdout
// without changing digest.md or delivery behavior.
func runDigest(cfg Config, deliver string, always, asJSON bool, stdout io.Writer) error {
	return runDigestWith(cfg, liveDigestEnv(cfg), liveDigestDelivery(os.Getenv), deliver, always, asJSON, time.Now(), stdout)
}

func liveDigestDelivery(getenv func(string) string) digestDelivery {
	d := digestDelivery{desktop: notifyDesktop}
	if sc := newSlackOutboxClientFromEnv(getenv); sc != nil {
		d.slackEffects = sc.PostMessage
		d.slackReceipts = sc
		d.slackPreSendFence = true
		return d
	}
	d.slack = func(msg string) error { return sendSlack(msg, getenv, httpPost) }
	return d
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
	built, next := buildDigestFor(in, prev, cfg, now)
	built.Warnings = warnings
	applyDigestPreSurfaceRecheck(&built, prev, &next, in.branch, digestPreSurfaceChecker(env, in))
	run := &digestRun{cfg: cfg, built: built, delivery: delivery, targets: targets, always: always, asJSON: asJSON, now: now, stdout: stdout}
	err = run.deliver()
	if !errors.Is(err, errDigestNotDelivered) && !asJSON && !targets["stdout"] {
		fmt.Fprintf(stdout, "%s · %d changes · %d PRs in %d GraphQL queries · %s · wrote %s in %s\n",
			run.render.headline(), len(run.render.Changes), in.asked, in.queries, run.status(), digestPath(), time.Since(start).Round(10*time.Millisecond))
	}
	if err != nil {
		return err
	}
	// Advance the digest state cursor only after every destination's
	// deliveries and outbox receipts are recorded.
	return saveDigestState(next)
}

// errDigestNotDelivered marks a digest run that stopped before attempting
// any delivery.
var errDigestNotDelivered = errors.New("digest not delivered")

// digestRun delivers one digest. Each destination (stdout or JSON output,
// desktop, Slack) is its own two-phase outbox pass on its own delivery
// channel, "digest/<dest>" (outbox_intent.go), so it settles its own
// deliveries: an item reaching desktop and failing on Slack is receipted on
// desktop and retried (or held) on Slack only. Each destination's message is
// classified against its own channel, seeded the first time from the shared
// "digest" channel, which digest.md is rendered from and which advances once
// every destination succeeded.
type digestRun struct {
	cfg      Config
	built    Digest
	delivery digestDelivery
	targets  map[string]bool
	always   bool
	asJSON   bool
	now      time.Time
	stdout   io.Writer

	render     Digest // as digest.md shows it
	sent, errs []string
}

func (r *digestRun) cursor() string { return r.now.UTC().Format(outboxCursorTimeFormat) }

func (r *digestRun) abortUnreadableLedger(err error) error {
	r.render = cloneDigest(r.built)
	r.render.Warnings = append(r.render.Warnings, "outbox ledger: "+err.Error()+"; nothing was sent")
	if werr := writeAtomic(digestPath(), []byte(renderDigest(r.render))); werr != nil {
		return errors.Join(fmt.Errorf("%w: outbox ledger: %w", errDigestNotDelivered, err), werr)
	}
	return fmt.Errorf("%w: outbox ledger unreadable, so nothing was sent (see %s): %w", errDigestNotDelivered, digestPath(), err)
}

func (r *digestRun) reconcileSlackReceipts(ledger *OutboxLedger) (reconcileErr, reloadErr error) {
	if !r.targets["slack"] || r.delivery.slackReceipts == nil {
		return nil, nil
	}
	rec, rel, err := reconcileOutboxReceipts(outboxDigestChannel(OutboxDestSlack), r.delivery.slackReceipts, r.now)
	if err != nil {
		return err, nil
	}
	if rec+rel == 0 {
		return nil, nil
	}
	reloaded, err := loadOutboxLedger()
	if err != nil {
		return nil, err
	}
	*ledger = reloaded
	return nil, nil
}

// deliver writes digest.md and delivers to every requested destination. With
// an unreadable outbox ledger it sends nothing: no intent could be recorded,
// so a send might repeat an earlier one.
func (r *digestRun) deliver() error {
	ledger, err := loadOutboxLedger()
	if err != nil {
		return r.abortUnreadableLedger(err)
	}
	slackReconcileErr, reloadErr := r.reconcileSlackReceipts(&ledger)
	if reloadErr != nil {
		return r.abortUnreadableLedger(reloadErr)
	}
	r.render = cloneDigest(r.built)
	view := digestRenderView(ledger)
	renderCands := applyDigestOutboxLedgerOn(&r.render, view, OutboxSurfaceDigest, r.now)
	renderCands = append(renderCands, applyDigestChangeOutboxOn(&r.render, view, OutboxSurfaceDigest, r.now)...)
	if err := writeAtomic(digestPath(), []byte(renderDigest(r.render))); err != nil {
		return fmt.Errorf("%w: %w", errDigestNotDelivered, err)
	}
	if r.asJSON || r.targets["stdout"] {
		r.deliverTo(OutboxDestStdout)
	}
	if r.targets["desktop"] {
		r.deliverTo(OutboxDestDesktop)
	}
	if r.targets["slack"] {
		if slackReconcileErr != nil {
			r.errs = append(r.errs, OutboxDestSlack+": reconcile receipts: "+slackReconcileErr.Error())
		} else {
			r.deliverTo(OutboxDestSlack)
		}
	}
	if len(r.errs) > 0 {
		return fmt.Errorf("delivery failed: %s", strings.Join(r.errs, "; "))
	}
	if len(renderCands) > 0 || outboxLedgerExists() {
		return commitDigestRender(renderCands, digestRenderAnnounced(r.render), r.cursor(), r.now)
	}
	return nil
}

// deliverTo runs dest's outbox pass, re-rendering its message when a
// concurrent pass changed its channel first.
func (r *digestRun) deliverTo(dest string) {
	for attempt := 1; ; attempt++ {
		err := r.deliverOnce(dest)
		if errors.Is(err, errOutboxStale) && attempt < outboxRenderAttempts {
			continue
		}
		if err != nil {
			r.errs = append(r.errs, dest+": "+err.Error())
		}
		return
	}
}

func (r *digestRun) deliverOnce(dest string) error {
	ch := outboxDigestChannel(dest)
	l, err := loadOutboxLedger()
	if err != nil {
		return err
	}
	view := seededOutboxView(l, ch, OutboxSurfaceDigest, r.now)
	d := cloneDigest(r.built)
	cands := applyDigestOutboxLedgerOn(&d, view, ch, r.now)
	cands = append(cands, applyDigestChangeOutboxOn(&d, view, ch, r.now)...)
	// From 7 up the digest is all the operator hears, so it arrives even when
	// empty: quiet must look different from broken. Output asked for on stdout
	// is always written.
	if dest != OutboxDestStdout && !r.always && !d.worthNotifying() && !digestOnly(r.cfg) {
		// Nothing to announce here: prune what stopped pending, as a full
		// render does, without sending.
		return commitOutboxChannel(ch, OutboxSurfaceDigest, cands, r.cursor(), r.now)
	}
	_, err = outboxPass{
		Surface: ch, Candidates: cands, Cursor: r.cursor(), ReplaceActive: true, Now: r.now,
		Basis: &view, SeedFrom: OutboxSurfaceDigest,
		PreSendFence: dest == OutboxDestSlack && r.delivery.slackPreSendFence,
	}.runEffects(func(effects []OutboxIntent) error { return r.send(dest, d, effects) })
	if err == nil {
		r.sent = append(r.sent, dest)
	}
	return err
}

func (r *digestRun) send(dest string, d Digest, effects []OutboxIntent) error {
	switch dest {
	case OutboxDestStdout:
		out := []byte(renderDigest(d))
		if r.asJSON {
			b, err := renderDigestJSON(d)
			if err != nil {
				return err
			}
			out = b
		}
		_, err := r.stdout.Write(out)
		return err
	case OutboxDestDesktop:
		title, body := d.summary(3)
		return r.delivery.desktop(title, body+"\n\nFull digest: "+digestPath())
	case OutboxDestSlack:
		title, body := d.summary(10)
		msg := title + "\n" + body + "\n\nFull digest: " + digestPath()
		if r.delivery.slackEffects != nil {
			return r.delivery.slackEffects(msg, effects)
		}
		return r.delivery.slack(msg)
	}
	return fmt.Errorf("unknown digest destination %q", dest)
}

func (r *digestRun) status() string {
	var sent []string
	for _, s := range r.sent {
		if s != OutboxDestStdout {
			sent = append(sent, s)
		}
	}
	wantNotify := r.always || r.render.worthNotifying() || digestOnly(r.cfg)
	switch {
	case len(sent) > 0:
		return "notified " + strings.Join(sent, ", ")
	case len(r.errs) > 0:
		return "notification failed"
	case wantNotify && !r.targets["desktop"] && !r.targets["slack"]:
		return "no notification target"
	case wantNotify:
		return "not notified (nothing new for its targets)"
	}
	return "not notified (nothing changed, nothing needs you)"
}

// cloneDigest copies d so annotating the copy for one channel leaves d and
// other copies alone.
func cloneDigest(d Digest) Digest {
	d.Warnings = slices.Clone(d.Warnings)
	d.Changes = slices.Clone(d.Changes)
	d.HeldChanges = nil
	return d
}

// commitOutboxChannel records a pass over channel (seeded from seedFrom the
// first time) that sent nothing: repeats advance and what stopped pending is
// pruned, but nothing is recorded as newly reported, so an item released for
// redelivery meanwhile is still announced by the next pass that sends.
func commitOutboxChannel(channel, seedFrom string, candidates []OutboxCandidate, cursor string, now time.Time) error {
	now = outboxIntentTime(now)
	return withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		seedOutboxChannel(&l, channel, seedFrom, now)
		applyOutboxCommit(&l, channel, candidates, func(string) bool { return false }, cursor, true, now)
		return saveOutboxLedgerLocked(l)
	})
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
		return slackPostOutcome(err)
	}
	token, channel := getenv(envSlackToken), getenv(envSlackChannel)
	if token == "" || channel == "" {
		return fmt.Errorf("set %s, or %s and %s", envSlackWebhook, envSlackToken, envSlackChannel)
	}
	return slackPostMessage(slackAPIBaseURL, token, channel, msg, nil, post)
}

// slackPostOutcome marks a Slack POST error whose outcome is unknown: a
// transport error after the connection was made (a timeout or reset while
// Slack may already have the message). An HTTP error status, a DNS failure or
// a refused connection means it was not posted.
func slackPostOutcome(err error) error {
	if err == nil {
		return nil
	}
	var dns *net.DNSError
	var op *net.OpError
	if errors.As(err, &dns) || (errors.As(err, &op) && op.Op == "dial") {
		return err
	}
	var ue *url.Error
	var ne net.Error
	if errors.As(err, &ue) || errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) {
		return outboxDeliveryUnknown(err)
	}
	return err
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
// <by>`: a PATH that finds quartermaster, gh, herdr, git and notify-send,
// which a user service started before the desktop session imports its
// environment would not have (and the tasks directory, only when non-empty).
// The unit names it in quartermaster's spelling alone since B2: loadConfig
// puts the directory in the process environment under bd's name too, so a bd
// this process spawns still finds it until step C removes bd.
func unitDropIn(by, tasksDir string, path []string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "# Written by `quartermaster %s`; run it again to refresh.\n[Service]\n", by)
	if tasksDir != "" {
		fmt.Fprintf(&s, "Environment=%s\n", systemdQuote(envTasksDirAssign+tasksDir))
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
	tools := []string{"quartermaster", "gh", "herdr", "notify-send", "git"}
	defaults := []string{"/usr/local/bin", "/usr/bin", "/bin"}
	if p.goos == "darwin" {
		tools = []string{"quartermaster", "gh", "herdr", "osascript", "git"}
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
	backend, err := cfg.resolvedStoreBackend(p.getenv)
	if err != nil {
		return nil, err
	}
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
		tasksDir := ""
		if backend != storeBackendPG {
			tasksDir = cfg.TasksDir
		}
		if err := writeAtomic(dropIn, []byte(unitDropIn("digest install", tasksDir, digestSearchPathOn(p, lookPath, miseShimsOn(p))))); err != nil {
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

// `quartermaster digest`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "digest", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		sub := ""
		if len(pos) > 0 {
			sub = pos[0]
		}
		switch sub {
		case "":
			return runDigest(cfg, *g.deliver, *g.always, *g.jsonFlag, os.Stdout)
		case "show":
			return showDigest(cfg)
		case "install":
			lines, err := digestInstall(cfg, userUnitDir(), exec.LookPath, systemctlUser)
			fmt.Print(strings.Join(append(lines, ""), "\n"))
			return err
		case "uninstall":
			lines, err := digestUninstall(userUnitDir(), systemctlUser)
			fmt.Print(strings.Join(append(lines, ""), "\n"))
			return err
		default:
			return fmt.Errorf("usage: quartermaster digest [show|install|uninstall] [--deliver desktop,slack,stdout,none] [--always] [--json]")
		}
	}})
}
