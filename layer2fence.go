package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
)

// The operator-authority fence. In delegated mode the background coordinator
// (Layer 2) never hears the operator: every goal it works reaches it relayed
// by the desk session, and a delegation's created_by is only what the desk
// session said. So nothing Layer 2 runs may claim the operator's authority,
// which is what a stop line waits for. Its launchers start it with
// QUARTERMASTER_LAYER=exec (quartermaster-exec's environment also carries the
// legacy QUARTERMASTER_COORDINATOR_LAYER=exec); with either set, the CLI
// refuses --by <operator> on every command, and the commands that act as the
// operator without a --by (focus, the board, job cancel's default, resetting
// a circuit breaker). Like the
// control sockets, it is not a boundary against the same user: it keeps
// Layer 2's own tool calls honest, and the guide tells it why.

var errLayer2Operator = errors.New("the background coordinator (Layer 2) cannot act as the operator")

// layer2Caller reports whether this process serves Layer 2 in delegated
// mode: its environment names the exec layer.
func layer2Caller(getenv func(string) string) bool {
	return strings.TrimSpace(getenv(layerEnv)) == layerExec || strings.TrimSpace(getenv(layerEnvLegacy)) == layerExec
}

// layer2OperatorCommands act as the operator with no --by to refuse: the
// operator's focus key and their board, where every action is theirs.
var layer2OperatorCommands = []string{"focus", "board"}

// layer2BreakerReset reports whether args (after "breaker") reset a
// breaker, which the CLI does as the operator. Listing breakers is not.
//
// It reads args with the flag set `quartermaster breaker` parses them with,
// so the two agree on what is a positional argument: a flag ahead of the
// subcommand (`--json reset b-1`) does not hide it. A command line that
// flag set refuses fails closed here, except a request for help.
func layer2BreakerReset(args []string) bool {
	fs := flag.NewFlagSet("breaker", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Bool("json", false, "")
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return false
	case err != nil:
		return true
	}
	return fs.NArg() > 0 && fs.Arg(0) == "reset"
}

// layer2OperatorFence refuses, for a Layer 2 caller, a command line that
// would act with the operator's authority. args are the command and its
// arguments as quartermaster got them.
func layer2OperatorFence(cfg Config, getenv func(string) string, args []string) error {
	if len(args) == 0 || !layer2Caller(getenv) {
		return nil
	}
	op := cfg.operatorName()
	how := fmt.Sprintf("run it as yourself (--by coordinator, the default); a stop line waits on %s: leave it on its task as needs_me, or reply to the delegation with --status needs_tj", op)
	if slices.Contains(layer2OperatorCommands, args[0]) {
		return fmt.Errorf("%w: `quartermaster %s` acts as %s (%s=%s); %s", errLayer2Operator, args[0], op, layerEnv, layerExec, how)
	}
	if args[0] == "breaker" && layer2BreakerReset(args[1:]) {
		return fmt.Errorf("%w: `quartermaster breaker reset` resumes paused work as %s (%s=%s); only %s resets a circuit breaker, from the desk session; %s", errLayer2Operator, op, layerEnv, layerExec, op, how)
	}
	if len(args) >= 3 && args[0] == "tap" && args[1] == "passkey" && (args[2] == "enroll" || args[2] == "revoke") {
		return fmt.Errorf("%w: `quartermaster tap passkey %s` is operator-only (%s=%s)", errLayer2Operator, args[2], layerEnv, layerExec)
	}
	by, given := byFlagValue(args[1:])
	if !given && len(args) > 1 && args[0] == "job" && args[1] == "cancel" {
		// job cancel defaults to the operator.
		return fmt.Errorf("%w: `quartermaster job cancel` without --by acts as %s; %s", errLayer2Operator, op, how)
	}
	if given && cfg.isOperator(by) {
		return fmt.Errorf("%w: --by %s is refused under %s=%s, since every goal reaches Layer 2 relayed, never from %s; %s", errLayer2Operator, by, layerEnv, layerExec, op, how)
	}
	return nil
}

// byFlagValue finds a --by (or -by) flag in args, in any of the forms Go's
// flag package takes, and returns its last value: the one that wins. It
// reads past a "--", where a subcommand's own arguments start, so that
// nothing that could reach a --by is skipped.
func byFlagValue(args []string) (string, bool) {
	by, given := "", false
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasVal := strings.Cut(a, "=")
		if name != "--by" && name != "-by" {
			continue
		}
		if !hasVal {
			if i+1 >= len(args) {
				return "", true // a dangling --by: flag parsing refuses it
			}
			i++
			val = args[i]
		}
		by, given = val, true
	}
	return by, given
}

// withoutLayerEnv is env less the coordinator layer variables, for a process
// a layer starts that serves no layer itself (the ticker).
func withoutLayerEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return k == layerEnv || k == layerEnvLegacy
	})
}
