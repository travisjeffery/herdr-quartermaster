package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// parsePlistDict structurally parses a flat or nested Apple XML plist <dict>
// into Go types (string, int, bool, []string, map[string]any) for test assertions.
func parsePlistDict(t *testing.T, data []byte) map[string]any {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("parse plist xml: %v\n%s", err, data)
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "dict" {
			return decodePlistDict(t, dec)
		}
	}
}

func decodePlistDict(t *testing.T, dec *xml.Decoder) map[string]any {
	t.Helper()
	out := map[string]any{}
	var pendingKey string
	for {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("unexpected token in plist dict: %v", err)
		}
		switch el := tok.(type) {
		case xml.EndElement:
			if el.Name.Local == "dict" {
				return out
			}
		case xml.StartElement:
			if el.Name.Local == "key" {
				var k string
				if err := dec.DecodeElement(&k, &el); err != nil {
					t.Fatalf("decode plist key: %v", err)
				}
				pendingKey = k
				continue
			}
			val := decodePlistValue(t, dec, el)
			if pendingKey == "" {
				t.Fatalf("plist value <%s> without preceding <key>", el.Name.Local)
			}
			out[pendingKey] = val
			pendingKey = ""
		}
	}
}

func decodePlistValue(t *testing.T, dec *xml.Decoder, start xml.StartElement) any {
	t.Helper()
	switch start.Name.Local {
	case "string":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			t.Fatalf("decode plist string: %v", err)
		}
		return s
	case "integer":
		var n int
		if err := dec.DecodeElement(&n, &start); err != nil {
			t.Fatalf("decode plist integer: %v", err)
		}
		return n
	case "true":
		if err := dec.Skip(); err != nil {
			t.Fatalf("skip <true/>: %v", err)
		}
		return true
	case "false":
		if err := dec.Skip(); err != nil {
			t.Fatalf("skip <false/>: %v", err)
		}
		return false
	case "dict":
		return decodePlistDict(t, dec)
	case "array":
		// ProgramArguments is strings; a schedule that wakes a command
		// several times a day is an array of dicts.
		var items []any
		for {
			tok, err := dec.Token()
			if err != nil {
				t.Fatalf("decode plist array: %v", err)
			}
			switch el := tok.(type) {
			case xml.EndElement:
				if el.Name.Local == "array" {
					words := make([]string, 0, len(items))
					for _, v := range items {
						s, ok := v.(string)
						if !ok {
							return items
						}
						words = append(words, s)
					}
					return words
				}
			case xml.StartElement:
				items = append(items, decodePlistValue(t, dec, el))
			}
		}
	default:
		t.Fatalf("unsupported plist element <%s>", start.Name.Local)
		return nil
	}
}

func fakeLookPath(bins map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if p, ok := bins[name]; ok {
			return p, nil
		}
		return "", errors.New("executable file not found in $PATH")
	}
}

func fakeEnv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func TestPlatformOpenURL(t *testing.T) {
	const url = "https://github.com/example/repo/pull/99"

	t.Run("darwin uses open", func(t *testing.T) {
		var gotName string
		var gotArgs []string
		p := platformEnv{
			goos:     "darwin",
			lookPath: fakeLookPath(map[string]string{"open": "/usr/bin/open"}),
			startCmd: func(name string, args ...string) error {
				gotName, gotArgs = name, args
				return nil
			},
		}
		if err := p.openURL(url); err != nil {
			t.Fatalf("darwin openURL: %v", err)
		}
		if gotName != "/usr/bin/open" || !slices.Equal(gotArgs, []string{url}) {
			t.Fatalf("got %q %v", gotName, gotArgs)
		}
	})

	t.Run("linux uses xdg-open", func(t *testing.T) {
		var gotName string
		var gotArgs []string
		p := platformEnv{
			goos:     "linux",
			lookPath: fakeLookPath(map[string]string{"xdg-open": "/usr/bin/xdg-open"}),
			startCmd: func(name string, args ...string) error {
				gotName, gotArgs = name, args
				return nil
			},
		}
		if err := p.openURL(url); err != nil {
			t.Fatalf("linux openURL: %v", err)
		}
		if gotName != "/usr/bin/xdg-open" || !slices.Equal(gotArgs, []string{url}) {
			t.Fatalf("got %q %v", gotName, gotArgs)
		}
	})

	t.Run("missing opener returns clear error", func(t *testing.T) {
		for _, tc := range []struct {
			goos string
			tool string
		}{
			{"darwin", "open"},
			{"linux", "xdg-open"},
		} {
			p := platformEnv{
				goos:     tc.goos,
				lookPath: fakeLookPath(nil),
			}
			err := p.openURL(url)
			if err == nil || !strings.Contains(err.Error(), tc.tool) || !strings.Contains(err.Error(), "not found") {
				t.Errorf("%s missing opener error = %v", tc.goos, err)
			}
		}
	})

	t.Run("unsupported OS returns clear error", func(t *testing.T) {
		p := platformEnv{goos: "plan9", lookPath: fakeLookPath(nil)}
		err := p.openURL(url)
		if err == nil || !strings.Contains(err.Error(), "unsupported OS") {
			t.Fatalf("unsupported OS error = %v", err)
		}
	})
}

func TestPlatformCopyClipboard(t *testing.T) {
	type invocation struct {
		name  string
		args  []string
		stdin string
	}

	t.Run("darwin uses pbcopy", func(t *testing.T) {
		var calls []invocation
		p := platformEnv{
			goos:     "darwin",
			lookPath: fakeLookPath(map[string]string{"pbcopy": "/usr/bin/pbcopy"}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				calls = append(calls, invocation{name, args, stdin})
				return nil
			},
		}
		if err := p.copyClipboard("--flag-like text\nline 2"); err != nil {
			t.Fatalf("darwin copyClipboard: %v", err)
		}
		if len(calls) != 1 || calls[0].name != "/usr/bin/pbcopy" || len(calls[0].args) != 0 || calls[0].stdin != "--flag-like text\nline 2" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("linux wayland prefers wl-copy", func(t *testing.T) {
		var calls []invocation
		p := platformEnv{
			goos:   "linux",
			getenv: fakeEnv(map[string]string{"WAYLAND_DISPLAY": "wayland-1", "DISPLAY": ":0"}),
			lookPath: fakeLookPath(map[string]string{
				"wl-copy": "/usr/bin/wl-copy",
				"xclip":   "/usr/bin/xclip",
				"xsel":    "/usr/bin/xsel",
			}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				calls = append(calls, invocation{name, args, stdin})
				return nil
			},
		}
		if err := p.copyClipboard("hello"); err != nil {
			t.Fatalf("wayland copyClipboard: %v", err)
		}
		if len(calls) != 1 || calls[0].name != "/usr/bin/wl-copy" || len(calls[0].args) != 0 || calls[0].stdin != "hello" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("linux wayland falls back to xclip when wl-copy missing", func(t *testing.T) {
		var calls []invocation
		p := platformEnv{
			goos:   "linux",
			getenv: fakeEnv(map[string]string{"WAYLAND_DISPLAY": "wayland-1"}),
			lookPath: fakeLookPath(map[string]string{
				"xclip": "/usr/bin/xclip",
				"xsel":  "/usr/bin/xsel",
			}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				calls = append(calls, invocation{name, args, stdin})
				return nil
			},
		}
		if err := p.copyClipboard("hello"); err != nil {
			t.Fatalf("xclip fallback: %v", err)
		}
		if len(calls) != 1 || calls[0].name != "/usr/bin/xclip" || !slices.Equal(calls[0].args, []string{"-selection", "clipboard"}) || calls[0].stdin != "hello" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("linux wayland falls back to xclip when wl-copy fails", func(t *testing.T) {
		var calls []invocation
		p := platformEnv{
			goos:   "linux",
			getenv: fakeEnv(map[string]string{"WAYLAND_DISPLAY": "wayland-1"}),
			lookPath: fakeLookPath(map[string]string{
				"wl-copy": "/usr/bin/wl-copy",
				"xclip":   "/usr/bin/xclip",
			}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				calls = append(calls, invocation{name, args, stdin})
				if name == "/usr/bin/wl-copy" {
					return errors.New("compositor unavailable")
				}
				return nil
			},
		}
		if err := p.copyClipboard("hello"); err != nil {
			t.Fatalf("fallback on wl-copy failure: %v", err)
		}
		if len(calls) != 2 || calls[0].name != "/usr/bin/wl-copy" || calls[1].name != "/usr/bin/xclip" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("linux falls back to xsel when wl-copy and xclip missing", func(t *testing.T) {
		var calls []invocation
		p := platformEnv{
			goos:     "linux",
			getenv:   fakeEnv(map[string]string{"DISPLAY": ":0"}),
			lookPath: fakeLookPath(map[string]string{"xsel": "/usr/bin/xsel"}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				calls = append(calls, invocation{name, args, stdin})
				return nil
			},
		}
		if err := p.copyClipboard("hello"); err != nil {
			t.Fatalf("xsel fallback: %v", err)
		}
		if len(calls) != 1 || calls[0].name != "/usr/bin/xsel" || !slices.Equal(calls[0].args, []string{"--clipboard", "--input"}) || calls[0].stdin != "hello" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("linux X11 prefers xclip over wl-copy when WAYLAND_DISPLAY unset", func(t *testing.T) {
		var calls []invocation
		p := platformEnv{
			goos:   "linux",
			getenv: fakeEnv(map[string]string{"DISPLAY": ":0"}),
			lookPath: fakeLookPath(map[string]string{
				"wl-copy": "/usr/bin/wl-copy",
				"xclip":   "/usr/bin/xclip",
			}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				calls = append(calls, invocation{name, args, stdin})
				return nil
			},
		}
		if err := p.copyClipboard("hello"); err != nil {
			t.Fatalf("x11 copyClipboard: %v", err)
		}
		if len(calls) != 1 || calls[0].name != "/usr/bin/xclip" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("linux uses wl-copy on PATH when neither display env is set", func(t *testing.T) {
		var calls []invocation
		p := platformEnv{
			goos:     "linux",
			getenv:   fakeEnv(nil),
			lookPath: fakeLookPath(map[string]string{"wl-copy": "/usr/bin/wl-copy"}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				calls = append(calls, invocation{name, args, stdin})
				return nil
			},
		}
		if err := p.copyClipboard("hello"); err != nil {
			t.Fatalf("wl-copy on PATH: %v", err)
		}
		if len(calls) != 1 || calls[0].name != "/usr/bin/wl-copy" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("missing tools return clear error", func(t *testing.T) {
		for _, tc := range []struct {
			goos string
			want string
		}{
			{"darwin", "pbcopy"},
			{"linux", "wl-copy"},
		} {
			p := platformEnv{
				goos:     tc.goos,
				getenv:   fakeEnv(nil),
				lookPath: fakeLookPath(nil),
			}
			err := p.copyClipboard("hello")
			if err == nil || !strings.Contains(err.Error(), "no clipboard tool found") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s missing clipboard error = %v", tc.goos, err)
			}
		}
	})

	t.Run("unsupported OS returns clear error", func(t *testing.T) {
		p := platformEnv{goos: "windows"}
		err := p.copyClipboard("hello")
		if err == nil || !strings.Contains(err.Error(), "unsupported OS") {
			t.Fatalf("unsupported OS error = %v", err)
		}
	})
}

func TestPlatformDesktopNotification(t *testing.T) {
	title := `Quartermaster: "quoted" & $(whoami)`
	body := "--urgency=critical `id` 'line1'\nline2 \\ tail"

	t.Run("darwin uses osascript with safe argv", func(t *testing.T) {
		var gotName string
		var gotArgs []string
		p := platformEnv{
			goos:     "darwin",
			lookPath: fakeLookPath(map[string]string{"osascript": "/usr/bin/osascript"}),
			runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
				gotName, gotArgs = name, args
				return nil, nil
			},
		}
		if err := p.sendDesktopNotification(context.Background(), title, body); err != nil {
			t.Fatalf("darwin sendDesktopNotification: %v", err)
		}
		wantArgs := []string{
			"-e", "on run argv",
			"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
			"-e", "end run",
			"--",
			title,
			body,
		}
		if gotName != "/usr/bin/osascript" || !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("got %q %q, want %q %q", gotName, gotArgs, "/usr/bin/osascript", wantArgs)
		}
		// Ensure untrusted payload never appears inside any -e script argument.
		for i := 0; i < len(gotArgs)-1; i++ {
			if gotArgs[i] == "-e" && (strings.Contains(gotArgs[i+1], "whoami") || strings.Contains(gotArgs[i+1], "urgency")) {
				t.Fatalf("untrusted text interpolated into AppleScript -e arg: %q", gotArgs[i+1])
			}
		}
	})

	t.Run("linux uses notify-send with -- separator", func(t *testing.T) {
		var gotName string
		var gotArgs []string
		p := platformEnv{
			goos:     "linux",
			lookPath: fakeLookPath(map[string]string{"notify-send": "/usr/bin/notify-send"}),
			runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
				gotName, gotArgs = name, args
				return nil, nil
			},
		}
		if err := p.sendDesktopNotification(context.Background(), title, body); err != nil {
			t.Fatalf("linux sendDesktopNotification: %v", err)
		}
		wantArgs := []string{"--app-name", toolName, "--urgency", "normal", "--", title, body}
		if gotName != "/usr/bin/notify-send" || !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("got %q %q, want %q %q", gotName, gotArgs, "/usr/bin/notify-send", wantArgs)
		}
	})

	t.Run("desktop reconciliation result preserves start vs wait classification", func(t *testing.T) {
		missing := platformEnv{goos: "darwin", lookPath: fakeLookPath(nil)}
		if got := missing.sendDesktopNotificationResult(context.Background(), title, body); got != (desktopResult{"failed", "notifier-unavailable"}) {
			t.Fatalf("missing darwin notifier = %+v", got)
		}
		unsupported := platformEnv{goos: "windows", lookPath: fakeLookPath(nil)}
		if got := unsupported.sendDesktopNotificationResult(context.Background(), title, body); got != (desktopResult{"failed", "notifier-unavailable"}) {
			t.Fatalf("unsupported notifier = %+v", got)
		}
		var capturedName string
		var capturedArgs []string
		okEnv := platformEnv{
			goos:     "darwin",
			lookPath: fakeLookPath(map[string]string{"osascript": "/usr/bin/osascript"}),
			runNotify: func(_ context.Context, name string, args ...string) desktopResult {
				capturedName, capturedArgs = name, args
				return desktopResult{"submitted", "notifier-exited-zero"}
			},
		}
		if got := okEnv.sendDesktopNotificationResult(context.Background(), title, body); got != (desktopResult{"submitted", "notifier-exited-zero"}) {
			t.Fatalf("darwin notify result = %+v", got)
		}
		if capturedName != "/usr/bin/osascript" || capturedArgs[len(capturedArgs)-2] != title || capturedArgs[len(capturedArgs)-1] != body {
			t.Fatalf("captured = %q %q", capturedName, capturedArgs)
		}
	})

	t.Run("missing tool and unsupported OS return errors", func(t *testing.T) {
		if err := (platformEnv{goos: "darwin", lookPath: fakeLookPath(nil)}).sendDesktopNotification(context.Background(), "t", "b"); err == nil || !strings.Contains(err.Error(), "osascript") {
			t.Errorf("missing osascript err = %v", err)
		}
		if err := (platformEnv{goos: "linux", lookPath: fakeLookPath(nil)}).sendDesktopNotification(context.Background(), "t", "b"); err == nil || !strings.Contains(err.Error(), "notify-send") {
			t.Errorf("missing notify-send err = %v", err)
		}
		if err := (platformEnv{goos: "freebsd"}).sendDesktopNotification(context.Background(), "t", "b"); err == nil || !strings.Contains(err.Error(), "unsupported OS") {
			t.Errorf("unsupported OS err = %v", err)
		}
	})
}

func TestPlatformBoardClipboardAndOpenURL(t *testing.T) {
	const u = "https://github.com/example/repo/pull/7"

	t.Run("darwin local GUI opens URL without DISPLAY or WAYLAND_DISPLAY", func(t *testing.T) {
		var opened string
		p := platformEnv{
			goos:     "darwin",
			getenv:   fakeEnv(nil),
			lookPath: fakeLookPath(map[string]string{"open": "/usr/bin/open"}),
			startCmd: func(name string, args ...string) error {
				opened = name + " " + strings.Join(args, " ")
				return nil
			},
		}
		var buf bytes.Buffer
		msg := openBoardURLOn(p, &buf, u)
		if msg != "opened "+u {
			t.Fatalf("msg = %q", msg)
		}
		if opened != "/usr/bin/open "+u {
			t.Fatalf("opened = %q", opened)
		}
		if buf.Len() != 0 {
			t.Fatalf("unexpected OSC 52 output when local open succeeded: %q", buf.String())
		}
	})

	t.Run("darwin local open failure falls back to OSC 52 and pbcopy", func(t *testing.T) {
		var copied string
		p := platformEnv{
			goos:     "darwin",
			getenv:   fakeEnv(nil),
			lookPath: fakeLookPath(map[string]string{"pbcopy": "/usr/bin/pbcopy"}),
			runStdin: func(_ context.Context, stdin, name string, _ ...string) error {
				copied = name + ":" + stdin
				return nil
			},
		}
		var buf bytes.Buffer
		msg := openBoardURLOn(p, &buf, u)
		if msg != "copied URL: "+u {
			t.Fatalf("msg = %q", msg)
		}
		if buf.String() != osc52Sequence(u) {
			t.Fatalf("OSC 52 = %q", buf.String())
		}
		if copied != "/usr/bin/pbcopy:"+u {
			t.Fatalf("pbcopy = %q", copied)
		}
	})

	t.Run("darwin over SSH emits OSC 52 without calling open or pbcopy", func(t *testing.T) {
		called := false
		p := platformEnv{
			goos:     "darwin",
			getenv:   fakeEnv(map[string]string{"SSH_TTY": "/dev/ttys001"}),
			lookPath: fakeLookPath(map[string]string{"open": "/usr/bin/open", "pbcopy": "/usr/bin/pbcopy"}),
			startCmd: func(string, ...string) error { called = true; return nil },
			runStdin: func(context.Context, string, string, ...string) error { called = true; return nil },
		}
		var buf bytes.Buffer
		msg := openBoardURLOn(p, &buf, u)
		if msg != "copied URL: "+u || buf.String() != osc52Sequence(u) || called {
			t.Fatalf("msg=%q osc52=%q called=%v", msg, buf.String(), called)
		}
	})

	t.Run("linux X11 local copy emits OSC 52 and invokes xclip", func(t *testing.T) {
		var copied string
		p := platformEnv{
			goos:     "linux",
			getenv:   fakeEnv(map[string]string{"DISPLAY": ":0"}),
			lookPath: fakeLookPath(map[string]string{"xclip": "/usr/bin/xclip"}),
			runStdin: func(_ context.Context, stdin, name string, args ...string) error {
				copied = name + " " + strings.Join(args, " ") + ":" + stdin
				return nil
			},
		}
		var buf bytes.Buffer
		if err := copyViaTerminalOn(p, &buf, "task-123"); err != nil {
			t.Fatalf("copyViaTerminalOn: %v", err)
		}
		if buf.String() != osc52Sequence("task-123") {
			t.Fatalf("OSC 52 = %q", buf.String())
		}
		if copied != "/usr/bin/xclip -selection clipboard:task-123" {
			t.Fatalf("copied = %q", copied)
		}
	})

	t.Run("board copied status uses platform-neutral clipboard prefix", func(t *testing.T) {
		m := &board{env: boardEnv{copy: func(string) error { return errors.New("pbcopy: failed") }}}
		if got := m.copied("abc", "copied abc"); got != "clipboard: pbcopy: failed" {
			t.Fatalf("copied status = %q", got)
		}
		m.env.copy = func(string) error { return errors.New("clipboard: no clipboard tool found on PATH") }
		if got := m.copied("abc", "copied abc"); got != "clipboard: no clipboard tool found on PATH" {
			t.Fatalf("copied status double-prefixed = %q", got)
		}
	})
}

func TestPlatformServiceDirAndControl(t *testing.T) {
	linux := platformEnv{
		goos:    "linux",
		getenv:  fakeEnv(map[string]string{"XDG_CONFIG_HOME": "/tmp/xdg"}),
		homeDir: func() (string, error) { return "/home/me", nil },
	}
	if got := linux.userServiceDir(); got != "/tmp/xdg/systemd/user" {
		t.Errorf("linux userServiceDir = %q", got)
	}

	darwin := platformEnv{
		goos:    "darwin",
		getenv:  fakeEnv(nil),
		homeDir: func() (string, error) { return "/Users/me", nil },
	}
	if got := darwin.userServiceDir(); got != "/Users/me/Library/LaunchAgents" {
		t.Errorf("darwin userServiceDir = %q", got)
	}

	var gotName string
	var gotArgs []string
	linux.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return nil, nil
	}
	if err := linux.serviceControl("daemon-reload"); err != nil {
		t.Fatal(err)
	}
	if gotName != "systemctl" || !slices.Equal(gotArgs, []string{"--user", "daemon-reload"}) {
		t.Errorf("linux serviceControl = %q %v", gotName, gotArgs)
	}

	darwin.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		return nil, nil
	}
	if err := darwin.serviceControl("bootstrap", "gui/501", "/tmp/a.plist"); err != nil {
		t.Fatal(err)
	}
	if gotName != "launchctl" || !slices.Equal(gotArgs, []string{"bootstrap", "gui/501", "/tmp/a.plist"}) {
		t.Errorf("darwin serviceControl = %q %v", gotName, gotArgs)
	}

	if err := (platformEnv{goos: "windows"}).serviceControl("status"); err == nil || !strings.Contains(err.Error(), "unsupported OS") {
		t.Errorf("unsupported serviceControl err = %v", err)
	}
}

func TestLaunchdServiceInstallUninstall(t *testing.T) {
	home := filepath.Join(t.TempDir(), "Users & Co")
	bin := filepath.Join(home, ".local", "bin", toolName)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "Library", "LaunchAgents")
	darwin := platformEnv{
		goos:    "darwin",
		getenv:  fakeEnv(map[string]string{"MISE_DATA_DIR": filepath.Join(home, "no-mise")}),
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
	}
	lookPath := fakeLookPath(map[string]string{
		"quartermaster": "/opt/homebrew/bin/quartermaster",
		"pulumi":        "/opt/homebrew/bin/pulumi",
		"osascript":     "/usr/bin/osascript",
	})
	cfg := Config{TasksDir: filepath.Join(home, "repo <1>", ".beads")}

	t.Run("executor launchd install and uninstall", func(t *testing.T) {
		var calls [][]string
		ctl := func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			if len(args) > 0 && args[0] == "bootout" && len(calls) == 1 {
				return errors.New("not loaded yet")
			}
			return nil
		}
		lines, err := executorInstallOn(darwin, cfg, dir, lookPath, ctl)
		if err != nil {
			t.Fatalf("executorInstallOn darwin: %v", err)
		}
		plistPath := filepath.Join(dir, launchdExecutorLabel+".plist")
		raw, err := os.ReadFile(plistPath)
		if err != nil {
			t.Fatalf("read plist: %v", err)
		}
		// Ensure strict XML validity by walking all tokens to EOF.
		dec := xml.NewDecoder(bytes.NewReader(raw))
		for {
			if _, err := dec.Token(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("invalid XML in executor plist: %v\n%s", err, raw)
			}
		}
		dict := parsePlistDict(t, raw)
		if dict["Label"] != launchdExecutorLabel {
			t.Errorf("Label = %v", dict["Label"])
		}
		if prog, _ := dict["ProgramArguments"].([]string); !slices.Equal(prog, []string{bin, "executor", "run"}) {
			t.Errorf("ProgramArguments = %v", dict["ProgramArguments"])
		}
		if dict["RunAtLoad"] != true {
			t.Errorf("RunAtLoad = %v", dict["RunAtLoad"])
		}
		keepAlive, _ := dict["KeepAlive"].(map[string]any)
		if keepAlive["SuccessfulExit"] != false {
			t.Errorf("KeepAlive = %v", dict["KeepAlive"])
		}
		if dict["ThrottleInterval"] != 2 || dict["ExitTimeOut"] != 30 {
			t.Errorf("ThrottleInterval=%v ExitTimeOut=%v", dict["ThrottleInterval"], dict["ExitTimeOut"])
		}
		envVars, _ := dict["EnvironmentVariables"].(map[string]any)
		if envVars["QUARTERMASTER_TASKS_DIR"] != cfg.TasksDir {
			t.Errorf("QUARTERMASTER_TASKS_DIR = %q, want %q", envVars["QUARTERMASTER_TASKS_DIR"], cfg.TasksDir)
		}
		if pathVal, _ := envVars["PATH"].(string); !strings.Contains(pathVal, "/opt/homebrew/bin") || !strings.Contains(pathVal, "/usr/bin") {
			t.Errorf("PATH = %q", pathVal)
		}
		wantLog := filepath.Join(home, "Library", "Logs", "quartermaster-executor.log")
		if dict["StandardOutPath"] != wantLog || dict["StandardErrorPath"] != wantLog {
			t.Errorf("logs = %v / %v, want %q", dict["StandardOutPath"], dict["StandardErrorPath"], wantLog)
		}
		wantCalls := [][]string{
			{"bootout", "gui/501/" + launchdExecutorLabel},
			{"bootstrap", "gui/501", plistPath},
		}
		if !slices.EqualFunc(calls, wantCalls, slices.Equal) {
			t.Errorf("launchctl calls = %v, want %v", calls, wantCalls)
		}
		if !slices.Contains(lines, "launchctl bootstrap gui/501 "+plistPath) {
			t.Errorf("lines = %v", lines)
		}

		// Uninstall unloads and removes the plist cleanly.
		calls = nil
		lines, err = executorUninstallOn(darwin, dir, func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			return nil
		})
		if err != nil {
			t.Fatalf("executorUninstallOn darwin: %v", err)
		}
		if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
			t.Errorf("plist still exists after uninstall: %v", err)
		}
		if !slices.EqualFunc(calls, [][]string{{"bootout", "gui/501/" + launchdExecutorLabel}}, slices.Equal) {
			t.Errorf("uninstall calls = %v", calls)
		}
		if !slices.Contains(lines, "removed "+plistPath) {
			t.Errorf("uninstall lines = %v", lines)
		}
	})

	t.Run("digest launchd install and uninstall", func(t *testing.T) {
		var calls [][]string
		ctl := func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			return nil
		}
		lines, err := digestInstallOn(darwin, cfg, dir, lookPath, ctl)
		if err != nil {
			t.Fatalf("digestInstallOn darwin: %v", err)
		}
		plistPath := filepath.Join(dir, launchdDigestLabel+".plist")
		raw, err := os.ReadFile(plistPath)
		if err != nil {
			t.Fatalf("read digest plist: %v", err)
		}
		dict := parsePlistDict(t, raw)
		if dict["Label"] != launchdDigestLabel {
			t.Errorf("Label = %v", dict["Label"])
		}
		if prog, _ := dict["ProgramArguments"].([]string); !slices.Equal(prog, []string{bin, "digest"}) {
			t.Errorf("ProgramArguments = %v", dict["ProgramArguments"])
		}
		cal, _ := dict["StartCalendarInterval"].(map[string]any)
		if cal["Minute"] != 0 {
			t.Errorf("StartCalendarInterval = %v", dict["StartCalendarInterval"])
		}
		if dict["Nice"] != 10 {
			t.Errorf("Nice = %v", dict["Nice"])
		}
		envVars, _ := dict["EnvironmentVariables"].(map[string]any)
		if envVars["QUARTERMASTER_TASKS_DIR"] != cfg.TasksDir {
			t.Errorf("QUARTERMASTER_TASKS_DIR = %q, want %q", envVars["QUARTERMASTER_TASKS_DIR"], cfg.TasksDir)
		}
		if _, hasRunAtLoad := dict["RunAtLoad"]; hasRunAtLoad {
			t.Errorf("digest plist should not set RunAtLoad")
		}
		wantCalls := [][]string{
			{"bootout", "gui/501/" + launchdDigestLabel},
			{"bootstrap", "gui/501", plistPath},
		}
		if !slices.EqualFunc(calls, wantCalls, slices.Equal) {
			t.Errorf("digest launchctl calls = %v, want %v", calls, wantCalls)
		}
		if !slices.Contains(lines, "launchctl bootout gui/501/"+launchdDigestLabel) {
			t.Errorf("expected bootout line when already loaded, got %v", lines)
		}

		// Uninstall is idempotent even when bootout reports not loaded.
		calls = nil
		if _, err := digestUninstallOn(darwin, dir, func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			return errors.New("not loaded")
		}); err != nil {
			t.Fatalf("digestUninstallOn darwin: %v", err)
		}
		if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
			t.Errorf("digest plist left behind: %v", err)
		}
	})

	t.Run("darwin missing binary fails before writing plist", func(t *testing.T) {
		emptyHome := t.TempDir()
		p := platformEnv{
			goos:    "darwin",
			homeDir: func() (string, error) { return emptyHome, nil },
			getuid:  func() int { return 501 },
		}
		ctl := func(...string) error { t.Fatal("serviceCtl should not be called"); return nil }
		if _, err := executorInstallOn(p, cfg, dir, lookPath, ctl); err == nil {
			t.Error("expected missing binary error for executor")
		}
		if _, err := digestInstallOn(p, cfg, dir, lookPath, ctl); err == nil {
			t.Error("expected missing binary error for digest")
		}
	})

	t.Run("unsupported OS returns clear error for install and uninstall", func(t *testing.T) {
		win := platformEnv{goos: "windows"}
		ctl := func(...string) error { t.Fatal("serviceCtl should not be called"); return nil }
		for name, fn := range map[string]func() error{
			"executor install":   func() error { _, err := executorInstallOn(win, cfg, dir, lookPath, ctl); return err },
			"executor uninstall": func() error { _, err := executorUninstallOn(win, dir, ctl); return err },
			"digest install":     func() error { _, err := digestInstallOn(win, cfg, dir, lookPath, ctl); return err },
			"digest uninstall":   func() error { _, err := digestUninstallOn(win, dir, ctl); return err },
		} {
			err := fn()
			if err == nil || !strings.Contains(err.Error(), "unsupported OS") {
				t.Errorf("%s err = %v", name, err)
			}
		}
	})

	t.Run("darwin plist omits BEADS_DIR when empty and propagates bootstrap error", func(t *testing.T) {
		noTasks := Config{}
		errBoom := errors.New("bootstrap failed")
		_, err := digestInstallOn(darwin, noTasks, dir, lookPath, func(args ...string) error {
			if len(args) > 0 && args[0] == "bootstrap" {
				return errBoom
			}
			return nil
		})
		if !errors.Is(err, errBoom) {
			t.Fatalf("expected bootstrap error, got %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, launchdDigestLabel+".plist"))
		if err != nil {
			t.Fatalf("read plist: %v", err)
		}
		dict := parsePlistDict(t, raw)
		envVars, _ := dict["EnvironmentVariables"].(map[string]any)
		if _, ok := envVars["BEADS_DIR"]; ok {
			t.Errorf("unexpected BEADS_DIR in env: %v", envVars)
		}
		if _, ok := envVars["PATH"]; !ok {
			t.Errorf("missing PATH in env: %v", envVars)
		}
	})

	t.Run("darwin plist omits BEADS_DIR under postgres store even when TasksDir is set", func(t *testing.T) {
		pgCfg := cfg
		pgCfg.Store.Backend = storeBackendPG
		if _, err := digestInstallOn(darwin, pgCfg, dir, lookPath, func(...string) error { return nil }); err != nil {
			t.Fatalf("digestInstallOn(postgres): %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, launchdDigestLabel+".plist"))
		if err != nil {
			t.Fatalf("read plist: %v", err)
		}
		dict := parsePlistDict(t, raw)
		envVars, _ := dict["EnvironmentVariables"].(map[string]any)
		if _, ok := envVars["BEADS_DIR"]; ok {
			t.Errorf("postgres darwin plist must omit BEADS_DIR: %v", envVars)
		}
	})

	t.Run("darwin launchd install fails closed on retired QUARTERMASTER_STORE without writing plist", func(t *testing.T) {
		pgCfg := cfg
		pgCfg.Store.Backend = storeBackendPG
		for _, retired := range []string{storeBackendLegacy, "dolt", "mysql", "beads"} {
			retiredDir := filepath.Join(home, "retired-launchd-"+retired)
			retiredDarwin := darwin
			retiredDarwin.getenv = fakeEnv(map[string]string{
				"MISE_DATA_DIR": filepath.Join(home, "no-mise"),
				storeBackendEnv: retired,
			})
			ctl := func(...string) error { t.Fatalf("launchctl must not run for retired backend %q", retired); return nil }
			if _, err := digestInstallOn(retiredDarwin, pgCfg, retiredDir, lookPath, ctl); err == nil || !strings.Contains(err.Error(), "retired") {
				t.Errorf("digestInstallOn(darwin, %q) err = %v, want retired error", retired, err)
			}
			if _, err := executorInstallOn(retiredDarwin, pgCfg, retiredDir, lookPath, ctl); err == nil || !strings.Contains(err.Error(), "retired") {
				t.Errorf("executorInstallOn(darwin, %q) err = %v, want retired error", retired, err)
			}
			if _, err := os.Stat(retiredDir); !os.IsNotExist(err) {
				t.Errorf("darwin install(%q) created files under %s", retired, retiredDir)
			}
		}
	})
}

func TestPlatformRealExecClipboardStdinAndOpenURL(t *testing.T) {
	binDir := t.TempDir()
	outFile := filepath.Join(binDir, "captured")
	t.Setenv("CAPTURED_FILE", outFile)

	// Fake xclip script verifies args and reads stdin verbatim.
	xclip := filepath.Join(binDir, "xclip")
	script := "#!/bin/sh\nprintf '%s\\n---\\n' \"$*\" > \"$CAPTURED_FILE\"\ncat >> \"$CAPTURED_FILE\"\n"
	if err := os.WriteFile(xclip, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := platformEnv{
		goos:     "linux",
		getenv:   fakeEnv(map[string]string{"DISPLAY": ":0"}),
		lookPath: fakeLookPath(map[string]string{"xclip": xclip}),
	}
	payload := "--leading-dash\nsecond line"
	if err := p.copyClipboard(payload); err != nil {
		t.Fatalf("real exec copyClipboard: %v", err)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "-selection clipboard\n---\n" + payload
	if string(got) != want {
		t.Fatalf("captured = %q, want %q", got, want)
	}
}
