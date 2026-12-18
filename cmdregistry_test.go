package main

import (
	"errors"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// unregisterCommand and unregisterSubcommand undo a registration made in a
// test.
func unregisterCommand(name string) {
	cmdRegistryMu.Lock()
	defer cmdRegistryMu.Unlock()
	delete(cmdRegistry, name)
}

func unregisterSubcommand(parent, name string) {
	cmdRegistryMu.Lock()
	defer cmdRegistryMu.Unlock()
	delete(subcmdRegistry[parent], name)
}

// cmdRegistryConfig points run() at a configured repo and a fresh state
// directory, outside any coordinator layer.
func cmdRegistryConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	cfgDir, repo := filepath.Join(dir, "config"), filepath.Join(dir, "repo")
	for _, d := range []string{cfgDir, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = "+jsonString(repo)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv(layerEnv, "")
	t.Setenv(layerEnvLegacy, "")
}

// cmdCall records one run of a registered test command.
type cmdCall struct {
	name string
	args []string
}

func registerTestCommand(t *testing.T, parent string, c registeredCommand, calls *[]cmdCall) {
	t.Helper()
	run := c.Run
	c.Run = func(env commandEnv, args []string) error {
		*calls = append(*calls, cmdCall{env.Name, slices.Clone(args)})
		if run != nil {
			return run(env, args)
		}
		return nil
	}
	if parent == "" {
		registerCommand(c)
		t.Cleanup(func() { unregisterCommand(c.Name) })
		return
	}
	registerSubcommand(parent, c)
	t.Cleanup(func() { unregisterSubcommand(parent, c.Name) })
}

// mainCaseLiterals is every string a case clause in main.go's run compares
// args[0] or cmd against, and every args[0] == "<lit>" test: the top-level
// commands main.go handles itself.
func mainCaseLiterals(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var runFn *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "run" && fn.Recv == nil {
			runFn = fn
		}
	}
	if runFn == nil {
		t.Fatal("main.go has no func run")
	}
	isCmd := func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name == "cmd"
		case *ast.IndexExpr:
			id, ok := x.X.(*ast.Ident)
			lit, lok := x.Index.(*ast.BasicLit)
			return ok && lok && id.Name == "args" && lit.Value == "0"
		}
		return false
	}
	seen := map[string]bool{}
	addLit := func(e ast.Expr) {
		if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			seen[s] = true
		}
	}
	ast.Inspect(runFn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SwitchStmt:
			if x.Tag == nil || !isCmd(x.Tag) {
				return true
			}
			for _, s := range x.Body.List {
				for _, e := range s.(*ast.CaseClause).List {
					addLit(e)
				}
			}
		case *ast.BinaryExpr:
			if x.Op == token.EQL && isCmd(x.X) {
				addLit(x.Y)
			}
		}
		return true
	})
	return slices.Sorted(maps.Keys(seen))
}

// builtinCommands is exactly what main.go routes itself, so no registered
// command can shadow one.
func TestCmdRegistryBuiltinsMatchMain(t *testing.T) {
	got := slices.Sorted(slices.Values(builtinCommands))
	want := mainCaseLiterals(t)
	if !slices.Equal(got, want) {
		t.Fatalf("builtinCommands = %q\nmain.go routes %q", got, want)
	}
}

// A command registered from a test file runs as `quartermaster <name>` with
// no case in main.go, parses its own flags, and is refused --by <operator>
// under the exec layer by the Layer-2 fence before it runs.
func TestCmdRegistryTopLevel(t *testing.T) {
	cmdRegistryConfig(t)
	const name = "qmp-test-echo"
	if slices.Contains(mainCaseLiterals(t), name) {
		t.Fatalf("main.go has a case for %q", name)
	}
	var calls []cmdCall
	registerTestCommand(t, "", registeredCommand{Name: name, Usage: "<x> [--since S]"}, &calls)

	if err := run([]string{name, "one", "--since", "2", "--made-up-flag"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(calls) != 1 || calls[0].name != name || !slices.Equal(calls[0].args, []string{"one", "--since", "2", "--made-up-flag"}) {
		t.Fatalf("calls = %+v", calls)
	}
	if !slices.Contains(registeredCommands(), "quartermaster "+name+" <x> [--since S]") {
		t.Fatalf("registeredCommands = %q", registeredCommands())
	}

	// --by <operator> is still fine outside Layer 2.
	if err := run([]string{name, "--by", "operator"}); err != nil || len(calls) != 2 {
		t.Fatalf("operator outside Layer 2: %v, %d calls", err, len(calls))
	}

	t.Setenv(layerEnv, layerExec)
	for _, args := range [][]string{
		{name, "--by", "operator"},
		{name, "--by=human"},
		{name, "x", "-by", "operator"},
	} {
		err := run(args)
		if !errors.Is(err, errLayer2Operator) {
			t.Errorf("run(%q) under exec = %v, want the operator fence", args, err)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("a fenced command ran: %+v", calls)
	}
	// As itself, Layer 2 runs it.
	if err := run([]string{name, "--by", "coordinator"}); err != nil || len(calls) != 3 {
		t.Fatalf("Layer 2 as itself: %v, %d calls", err, len(calls))
	}
}

var updateHelp = flag.Bool("update-help", false, "rewrite testdata/help/usage.golden from the current usage")

// helpOutputs is what quartermaster help (and --help, -h) and quartermaster
// with no arguments print.
func helpOutputs(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, args := range [][]string{nil, {"help"}, {"--help"}, {"-h"}} {
		out[strings.Join(args, " ")] = captureStdout(t, func() {
			if err := run(args); err != nil {
				t.Fatalf("run(%q): %v", args, err)
			}
		})
	}
	return out
}

// emptyCmdRegistry clears every registration for the test, as if no file
// registered a command, and puts them back after it.
func emptyCmdRegistry(t *testing.T) {
	t.Helper()
	cmdRegistryMu.Lock()
	savedCmds, savedSubs := cmdRegistry, subcmdRegistry
	cmdRegistry = map[string]registeredCommand{}
	subcmdRegistry = map[string]map[string]registeredCommand{cmdParentDesk: {}, cmdParentCoordinator: {}, cmdParentTap: {}, cmdParentTicker: {}}
	cmdRegistryMu.Unlock()
	t.Cleanup(func() {
		cmdRegistryMu.Lock()
		cmdRegistry, subcmdRegistry = savedCmds, savedSubs
		cmdRegistryMu.Unlock()
	})
}

// checkHelpAfterUsage checks that out is the whole static usage, then a
// More commands section with each of lines.
func checkHelpAfterUsage(t *testing.T, args, out string, lines []string) {
	t.Helper()
	after, ok := strings.CutPrefix(out, usage)
	if !ok {
		t.Fatalf("%q does not start with the static usage:\n%s", args, out)
	}
	if !strings.HasPrefix(after, "\nMore commands:\n") || !strings.HasSuffix(after, "\n") || strings.HasSuffix(after, "\n\n") {
		t.Errorf("%q: after the usage:\n%s", args, after)
	}
	for _, line := range lines {
		if !strings.Contains(after, line) {
			t.Errorf("%q lists no %q after the usage:\n%s", args, line, after)
		}
	}
}

// A command and a desk subcommand registered from a test file appear in
// help and the no-argument usage, after the static usage, which is printed
// whole first.
func TestCmdRegistryHelp(t *testing.T) {
	cmdRegistryConfig(t)
	var calls []cmdCall
	registerTestCommand(t, "", registeredCommand{Name: "qmp-test-help", Usage: "<x> [--json]"}, &calls)
	registerTestCommand(t, cmdParentDesk, registeredCommand{Name: "qmp-test-desk-help", Usage: "[--since S]"}, &calls)
	want := []string{
		"  quartermaster desk qmp-test-desk-help [--since S]\n",
		"  quartermaster qmp-test-help <x> [--json]\n",
	}
	for args, out := range helpOutputs(t) {
		checkHelpAfterUsage(t, args, out, want)
	}
	// Every registered command is listed, each once, in order.
	listed := strings.SplitAfter(strings.TrimPrefix(helpText(), usage+"\nMore commands:\n"), "\n")
	listed = listed[:len(listed)-1]
	var wantAll []string
	for _, c := range registeredCommands() {
		wantAll = append(wantAll, "  "+c+"\n")
	}
	if !slices.Equal(listed, wantAll) {
		t.Errorf("help lists %q\nwant %q", listed, wantAll)
	}
	// An unknown command shows the same help.
	err := run([]string{"qmp-test-not-registered"})
	if err == nil || !strings.HasPrefix(err.Error(), `unknown command "qmp-test-not-registered"`) ||
		!strings.Contains(err.Error(), strings.TrimSpace(want[0])) || !strings.Contains(err.Error(), strings.TrimSpace(want[1])) {
		t.Errorf("unknown command: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("help ran a registered command: %+v", calls)
	}
}

// With nothing registered, help and the no-argument usage are byte for
// byte what they were before registered commands were listed: the static
// usage alone. The golden was printed by the binary as it stood then.
func TestCmdRegistryHelpGolden(t *testing.T) {
	cmdRegistryConfig(t)
	emptyCmdRegistry(t)
	path := filepath.Join("testdata", "help", "usage.golden")
	if *updateHelp {
		if err := os.WriteFile(path, []byte(helpText()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	golden, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if helpText() != usage {
		t.Errorf("with nothing registered, helpText() is not the static usage")
	}
	for args, out := range helpOutputs(t) {
		if out != string(golden) {
			t.Errorf("%q differs from %s; review the change, then rerun with -update-help", args, path)
		}
	}
	err = run([]string{"qmp-test-not-registered"})
	if want := "unknown command \"qmp-test-not-registered\"\n\n" + strings.TrimSpace(string(golden)); err == nil || err.Error() != want {
		t.Errorf("unknown command: %v", err)
	}
}

func TestCmdRegistryUnknownCommandUnchanged(t *testing.T) {
	cmdRegistryConfig(t)
	err := run([]string{"qmp-test-not-registered"})
	if err == nil || !strings.HasPrefix(err.Error(), `unknown command "qmp-test-not-registered"`) {
		t.Fatalf("unknown command: %v", err)
	}
}

func TestCmdRegistrySubcommands(t *testing.T) {
	cmdRegistryConfig(t)
	var calls []cmdCall
	registerTestCommand(t, cmdParentDesk, registeredCommand{Name: "qmp-test-events"}, &calls)
	registerTestCommand(t, cmdParentCoordinator, registeredCommand{Name: "qmp-test-reply"}, &calls)

	if err := run([]string{"desk", "qmp-test-events", "--since", "0001", "--json"}); err != nil {
		t.Fatalf("desk: %v", err)
	}
	if err := run([]string{"coordinator", "qmp-test-reply", "dlg-0123456789ab", "--result", "-"}); err != nil {
		t.Fatalf("coordinator: %v", err)
	}
	want := []cmdCall{
		{"desk qmp-test-events", []string{"--since", "0001", "--json"}},
		{"coordinator qmp-test-reply", []string{"dlg-0123456789ab", "--result", "-"}},
	}
	if len(calls) != 2 || calls[0].name != want[0].name || !slices.Equal(calls[0].args, want[0].args) ||
		calls[1].name != want[1].name || !slices.Equal(calls[1].args, want[1].args) {
		t.Fatalf("calls = %+v", calls)
	}
	// A desk subcommand nobody registered is still refused as before.
	if err := run([]string{"desk", "qmp-test-missing"}); err == nil || !strings.Contains(err.Error(), "qmp-test-missing") {
		t.Fatalf("unregistered desk subcommand: %v", err)
	}
	// Registered subcommands sit behind the fence too.
	t.Setenv(layerEnv, layerExec)
	if err := run([]string{"desk", "qmp-test-events", "--by", "operator"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("desk subcommand under exec: %v", err)
	}
	if err := run([]string{"coordinator", "qmp-test-reply", "--by=operator"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("coordinator subcommand under exec: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("a fenced subcommand ran: %+v", calls)
	}
}

// A command that acts as the operator without a --by is refused to Layer 2,
// as focus and the board are.
func TestCmdRegistryOperatorCommand(t *testing.T) {
	cmdRegistryConfig(t)
	var calls []cmdCall
	registerTestCommand(t, "", registeredCommand{Name: "qmp-test-operator", Operator: true}, &calls)
	if err := run([]string{"qmp-test-operator"}); err != nil || len(calls) != 1 {
		t.Fatalf("operator outside Layer 2: %v, %d", err, len(calls))
	}
	t.Setenv(layerEnv, layerExec)
	if err := run([]string{"qmp-test-operator"}); !errors.Is(err, errLayer2Operator) || len(calls) != 1 {
		t.Fatalf("operator command under exec: %v, %d", err, len(calls))
	}
	t.Setenv(layerEnv, "")
	t.Setenv(layerEnvLegacy, layerExec)
	if err := run([]string{"qmp-test-operator"}); !errors.Is(err, errLayer2Operator) || len(calls) != 1 {
		t.Fatalf("operator command under the legacy exec variable: %v, %d", err, len(calls))
	}
}

// A protocol error from a registered command ends the process with its
// catalog exit status.
func TestCmdRegistryExitCodes(t *testing.T) {
	cmdRegistryConfig(t)
	var calls []cmdCall
	registerTestCommand(t, "", registeredCommand{Name: "qmp-test-fail", Run: func(env commandEnv, args []string) error {
		if len(args) > 0 && args[0] == "--json" {
			return qmpExit(qmpErr(qmpKeyConflict, nil, "reused"), true, env.Stdout)
		}
		if len(args) > 0 && args[0] == "plain" {
			return errors.New("plain failure")
		}
		return qmpErr(qmpDecisionExpired, nil, "past expires_at")
	}}, &calls)
	var ee *exitError
	err := run([]string{"qmp-test-fail"})
	if !errors.As(err, &ee) || ee.code != 13 || !strings.Contains(err.Error(), "past expires_at") {
		t.Fatalf("protocol error: %#v", err)
	}
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w
	err = run([]string{"qmp-test-fail", "--json"})
	os.Stdout = stdout
	_ = w.Close()
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	if !errors.As(err, &ee) || ee.code != 12 || ee.err != nil {
		t.Fatalf("--json protocol error: %#v", err)
	}
	if got := strings.TrimSpace(string(buf[:n])); got != `{"v":1,"error":{"code":"key_conflict","message":"reused","retryable":false}}` {
		t.Fatalf("--json printed %q", got)
	}
	err = run([]string{"qmp-test-fail", "plain"})
	if errors.As(err, &ee) || err == nil || err.Error() != "plain failure" {
		t.Fatalf("plain error: %#v", err)
	}
}

func TestCmdRegistryRefusesBadRegistrations(t *testing.T) {
	noop := func(commandEnv, []string) error { return nil }
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: registered", name)
			}
		}()
		fn()
	}
	for _, b := range builtinCommands {
		if commandNameRE.MatchString(b) {
			mustPanic("built-in "+b, func() { registerCommand(registeredCommand{Name: b, Run: noop}) })
		}
	}
	for _, bad := range []string{"", "-x", "Upper", "has space", "under_score", strings.Repeat("a", 33)} {
		mustPanic("name "+bad, func() { registerCommand(registeredCommand{Name: bad, Run: noop}) })
	}
	mustPanic("nil Run", func() { registerCommand(registeredCommand{Name: "qmp-test-nil"}) })
	registerCommand(registeredCommand{Name: "qmp-test-dup", Run: noop})
	t.Cleanup(func() { unregisterCommand("qmp-test-dup") })
	mustPanic("duplicate", func() { registerCommand(registeredCommand{Name: "qmp-test-dup", Run: noop}) })

	for sub := range deskSubcommands {
		mustPanic("desk "+sub, func() { registerSubcommand(cmdParentDesk, registeredCommand{Name: sub, Run: noop}) })
	}
	for sub := range coordinatorSubcommands {
		mustPanic("coordinator "+sub, func() { registerSubcommand(cmdParentCoordinator, registeredCommand{Name: sub, Run: noop}) })
	}
	for sub := range tapSubcommands {
		mustPanic("tap "+sub, func() { registerSubcommand(cmdParentTap, registeredCommand{Name: sub, Run: noop}) })
	}
	for sub := range tickerSubcommands {
		mustPanic("ticker "+sub, func() { registerSubcommand(cmdParentTicker, registeredCommand{Name: sub, Run: noop}) })
	}
	mustPanic("parent card", func() { registerSubcommand("card", registeredCommand{Name: "x", Run: noop}) })
	registerSubcommand(cmdParentDesk, registeredCommand{Name: "qmp-test-dup", Run: noop})
	t.Cleanup(func() { unregisterSubcommand(cmdParentDesk, "qmp-test-dup") })
	mustPanic("duplicate subcommand", func() {
		registerSubcommand(cmdParentDesk, registeredCommand{Name: "qmp-test-dup", Run: noop})
	})
	// The same name may be a desk subcommand and a coordinator one.
	registerSubcommand(cmdParentCoordinator, registeredCommand{Name: "qmp-test-dup", Run: noop})
	unregisterSubcommand(cmdParentCoordinator, "qmp-test-dup")
	if _, ok := lookupSubcommand(cmdParentDesk, nil); ok {
		t.Fatal("found a subcommand with no arguments")
	}
}

// movedBuiltinCommands are the built-in commands registered from the files
// that implement them instead of routed by main.go.
var movedBuiltinCommands = []string{
	"card", "council", "distill", "inbox-runner", "notify", "review", "rollout", "schedule", "shift", "snooze", "watch", "workflow",
	"action", "autonomy", "board", "catchup", "context", "digest", "executor", "host", "inbox", "memory", "plan", "prompt", "report", "router", "show",
	"answer", "close", "dispatch", "focus", "headless", "resolve", "resume", "rpc", "stale", "startup", "sweep", "tell", "tick", "unconfigure", "verify",
}

// unlistedBuiltinCommands are moved commands the usage text has never
// listed: herdr's plugin hooks.
var unlistedBuiltinCommands = []string{"action", "startup"}

// The built-in commands that moved out of main.go are registered from the
// files that implement them, stay out of the "More commands" list (main.go's
// usage text documents them) and run as main.go ran them.
func TestCmdRegistryMovedBuiltins(t *testing.T) {
	for _, name := range movedBuiltinCommands {
		c, ok := lookupCommand(name)
		if !ok || !c.documented || c.Operator {
			t.Errorf("%s: registered=%v %+v", name, ok, c)
		}
		if slices.Contains(builtinCommands, name) || slices.Contains(mainCaseLiterals(t), name) {
			t.Errorf("%s is still routed by main.go", name)
		}
		if !strings.Contains(usage, "quartermaster "+name) && !slices.Contains(unlistedBuiltinCommands, name) {
			t.Errorf("%s is not in the usage text", name)
		}
		for _, line := range registeredCommands() {
			if strings.HasPrefix(line, "quartermaster "+name+" ") || line == "quartermaster "+name {
				t.Errorf("%s is listed again under More commands: %q", name, line)
			}
		}
	}
}
