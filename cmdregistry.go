package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// The command registry lets a file add a command, `quartermaster <name>`, or
// a desk, coordinator, tap or ticker subcommand, `quartermaster desk <name>`,
// without a case in main.go, so features that add commands stay in their own
// files.
// main.go consults it after the Layer-2 operator fence (layer2fence.go), so
// a registered command is refused --by <operator> under the exec layer
// exactly as a built-in one is, and before its generic flag parsing, so a
// registered command parses its own flags. A registered name never shadows
// a built-in one: registering one panics at init.

// commandEnv is what a registered command runs with.
type commandEnv struct {
	Cfg    Config
	Herdr  Herdr
	Name   string // the command as typed: "decision", "desk events"
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string
}

// registeredCommand is one command added through the registry.
type registeredCommand struct {
	Name string
	// Usage is its one-line synopsis, for help text.
	Usage string
	// Operator marks a command that acts as the operator without a --by
	// (as focus and the board do): a Layer 2 caller is refused it.
	Operator bool
	// Run gets the arguments after the command's name.
	Run func(env commandEnv, args []string) error
	// LockTasks names the tasks the command changes, from its arguments.
	// Run in a desk lane (QM_DESK_LANE), it holds each one's lock for its
	// whole run (desk_task_lock.go); nil, or no tasks, locks nothing.
	// registerCommand fills it from deskLaneTaskLocks.
	LockTasks func(args []string) []string
	// documented marks a command main.go's usage text already lists: it is
	// not listed again under "More commands", and it runs as main.go's own
	// cases do, its error returned as is.
	documented bool
}

// Parents a subcommand may be registered under.
const (
	cmdParentDesk        = "desk"
	cmdParentCoordinator = "coordinator"
	cmdParentTap         = "tap"
	cmdParentTicker      = "ticker"
)

// builtinCommands are the top-level commands main.go's run handles itself.
// TestCmdRegistryBuiltinsMatchMain keeps this list equal to main.go's.
var builtinCommands = []string{
	"--help", "--version", "-V", "-h", "autoresearch", "bd-proxy", "configure", "coordinator",
	"desk", "gate", "help", "job", "roles", "run", "tap", "ticker", "version",
}

// commandNameRE is what a registered name may be: a lowercase word, with
// hyphens, that no flag parser takes for a flag.
var commandNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

var (
	cmdRegistryMu  sync.RWMutex
	cmdRegistry    = map[string]registeredCommand{}
	subcmdRegistry = map[string]map[string]registeredCommand{cmdParentDesk: {}, cmdParentCoordinator: {}, cmdParentTap: {}, cmdParentTicker: {}}
)

// staticSubcommands is the subcommand map main.go and dispatch.go already
// route for parent.
func staticSubcommands(parent string) map[string]bool {
	switch parent {
	case cmdParentDesk:
		return deskSubcommands
	case cmdParentCoordinator:
		return coordinatorSubcommands
	case cmdParentTap:
		return tapSubcommands
	case cmdParentTicker:
		return tickerSubcommands
	}
	return nil
}

func checkRegisteredCommand(c registeredCommand) {
	if !commandNameRE.MatchString(c.Name) {
		panic(fmt.Sprintf("cmdregistry: invalid command name %q", c.Name))
	}
	if c.Run == nil {
		panic(fmt.Sprintf("cmdregistry: command %q has no Run", c.Name))
	}
}

// registerCommand adds `quartermaster <c.Name>`. It panics on a bad or
// duplicate name or one main.go already handles; call it from init.
func registerCommand(c registeredCommand) {
	checkRegisteredCommand(c)
	cmdRegistryMu.Lock()
	defer cmdRegistryMu.Unlock()
	if slices.Contains(builtinCommands, c.Name) {
		panic(fmt.Sprintf("cmdregistry: %q is a built-in command", c.Name))
	}
	if _, dup := cmdRegistry[c.Name]; dup {
		panic(fmt.Sprintf("cmdregistry: %q is already registered", c.Name))
	}
	if c.LockTasks == nil {
		c.LockTasks = deskLaneTaskLocks[c.Name]
	}
	cmdRegistry[c.Name] = c
}

// registerSubcommand adds `quartermaster <parent> <c.Name>` for parent desk,
// coordinator, tap or ticker. It panics on a bad parent, a bad or duplicate
// name, or a name the parent already routes; call it from init.
func registerSubcommand(parent string, c registeredCommand) {
	checkRegisteredCommand(c)
	static := staticSubcommands(parent)
	if static == nil {
		panic(fmt.Sprintf("cmdregistry: %q takes no registered subcommands (desk, coordinator, tap or ticker)", parent))
	}
	cmdRegistryMu.Lock()
	defer cmdRegistryMu.Unlock()
	if static[c.Name] {
		panic(fmt.Sprintf("cmdregistry: %q is a built-in %s subcommand", c.Name, parent))
	}
	if _, dup := subcmdRegistry[parent][c.Name]; dup {
		panic(fmt.Sprintf("cmdregistry: %s %q is already registered", parent, c.Name))
	}
	subcmdRegistry[parent][c.Name] = c
}

// lookupCommand finds a registered top-level command.
func lookupCommand(name string) (registeredCommand, bool) {
	cmdRegistryMu.RLock()
	defer cmdRegistryMu.RUnlock()
	c, ok := cmdRegistry[name]
	return c, ok
}

// lookupSubcommand finds a registered subcommand of parent named by rest's
// first argument.
func lookupSubcommand(parent string, rest []string) (registeredCommand, bool) {
	if len(rest) == 0 {
		return registeredCommand{}, false
	}
	cmdRegistryMu.RLock()
	defer cmdRegistryMu.RUnlock()
	c, ok := subcmdRegistry[parent][rest[0]]
	return c, ok
}

// registeredCommands is every registered command's synopsis, sorted, for
// help text.
func registeredCommands() []string {
	cmdRegistryMu.RLock()
	defer cmdRegistryMu.RUnlock()
	var out []string
	for _, c := range cmdRegistry {
		if c.documented {
			continue
		}
		out = append(out, strings.TrimSpace("quartermaster "+c.Name+" "+c.Usage))
	}
	for parent, m := range subcmdRegistry {
		for _, c := range m {
			out = append(out, strings.TrimSpace("quartermaster "+parent+" "+c.Name+" "+c.Usage))
		}
	}
	slices.Sort(out)
	return out
}

// helpText is what quartermaster help, quartermaster with no arguments and
// an unknown command print: the static usage, then each registered
// command's synopsis. With nothing registered it is exactly usage.
func helpText() string {
	cmds := registeredCommands()
	if len(cmds) == 0 {
		return usage
	}
	var b strings.Builder
	b.WriteString(usage)
	b.WriteString("\nMore commands:\n")
	for _, c := range cmds {
		b.WriteString("  " + c + "\n")
	}
	return b.String()
}

// runRegisteredCommand runs c as name with args. A Layer 2 caller is
// refused an Operator command, and a protocol error ends the process with
// its catalog exit status.
func runRegisteredCommand(cfg Config, h Herdr, name string, c registeredCommand, args []string) error {
	if c.Operator && layer2Caller(os.Getenv) {
		op := cfg.operatorName()
		return fmt.Errorf("%w: `quartermaster %s` acts as %s (%s=%s); run each step as yourself (--by coordinator, the default) so the bead's autonomy level decides, and leave a step above it on its bead as needs_me for %s", errLayer2Operator, name, op, layerEnv, layerExec, op)
	}
	release, err := lockDeskLaneTasks(c, args, os.Getenv)
	if err != nil {
		return err
	}
	defer release()
	env := commandEnv{Cfg: cfg, Herdr: h, Name: name, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv}
	if c.documented {
		return c.Run(env, args)
	}
	err = c.Run(env, args)
	var ee *exitError
	if errors.As(err, &ee) {
		return err // the command chose its exit status (qmpExit)
	}
	if qe, ok := asQMPError(err); ok {
		return &exitError{code: qe.ExitCode(), err: err}
	}
	return err
}
