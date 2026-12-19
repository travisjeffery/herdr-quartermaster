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
// which skips the autonomy dial. Its launchers start it with
// QUARTERMASTER_LAYER=exec (quartermaster-exec's environment also carries the
// legacy QUARTERMASTER_COORDINATOR_LAYER=exec); with either set, the CLI
// refuses --by <operator> on every command, and the commands that act as the
// operator without a --by (focus, the board, job cancel's default, changing
// the autonomy dial). Like the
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

// layer2AutonomyChange reports whether args (after "autonomy") change the
// dial, which the CLI does as the operator: setting a level (`level N|-
// ...`), turning autonomy back on, or granting or revoking (which also lifts
// a breaker). Reading it, checking a step and `autonomy off` are not.
//
// It reads args with the flag set `quartermaster autonomy` parses them with
// (genericflags.go), flags anywhere, so the two agree on what is a
// positional argument: a value flag's value (`level --by coordinator`) is
// not a level to set, and a flag ahead of the subcommand (`--probe level 5
// b-1`) does not hide it. A command line that flag set refuses fails closed
// here, except a request for help.
func layer2AutonomyChange(args []string) bool {
	_, fs := newGenericFlags("autonomy")
	fs.SetOutput(io.Discard)
	pos, err := interspersed(fs, args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return false
	case err != nil:
		return true
	case len(pos) == 0:
		return false
	}
	switch pos[0] {
	case "on", "grant", "revoke":
		return true
	case "level", "status":
		return len(pos) > 1 // a level (or -) to set
	}
	return false
}

// layer2OperatorFence refuses, for a Layer 2 caller, a command line that
// would act with the operator's authority. args are the command and its
// arguments as quartermaster got them.
func layer2OperatorFence(cfg Config, getenv func(string) string, args []string) error {
	if len(args) == 0 || !layer2Caller(getenv) {
		return nil
	}
	op := cfg.operatorName()
	how := fmt.Sprintf("run it as yourself (--by coordinator, the default) so the task's autonomy level decides; a step above the level waits on %s: leave it on its task as needs_me, or reply to the delegation with --status needs_tj", op)
	if slices.Contains(layer2OperatorCommands, args[0]) {
		return fmt.Errorf("%w: `quartermaster %s` acts as %s (%s=%s); %s", errLayer2Operator, args[0], op, layerEnv, layerExec, how)
	}
	if args[0] == "autonomy" && layer2AutonomyChange(args[1:]) {
		return fmt.Errorf("%w: `quartermaster %s` changes the dial as %s (%s=%s); only %s changes a level, from the desk session; run each step as yourself (--by coordinator, the default) within the level it has", errLayer2Operator, strings.Join(args, " "), op, layerEnv, layerExec, op)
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
