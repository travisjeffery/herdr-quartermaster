package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"
)

// A delegation wait is one blocking call where the desk session used to
// poll `desk status` by hand, a model round trip per check: `desk ask
// --wait` and `desk wait` return as soon as the delegation no longer needs
// only Layer 2, that is once it is parked on the operator or finished, and
// otherwise at a bounded timeout, after which the caller waits again. The
// wait reads the delegation record in this process every
// delegationDefaultPoll, so it returns within about half a second of Layer
// 2's reply.

// delegationWaitDefault is how long a wait lasts when given no duration.
// It stays under the two minutes a Claude Code Bash call gets by default,
// with room to start Layer 2 first, so the caller sees the wait's own
// timeout (exit 6) rather than its harness killing the command.
const delegationWaitDefault = 100 * time.Second

const deskWaitUsage = "usage: quartermaster desk wait <delegation-id> | --key <k> [--timeout D] [--json]"

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{
		Name:  "wait",
		Usage: "<delegation-id> | --key <k> [--timeout D] [--json]",
		Run: func(env commandEnv, args []string) error {
			return deskWaitCmd(liveCoordinatorCLIEnv(env.Cfg, env.Herdr), args, env.Stdout)
		},
	})
}

// delegationSettled reports whether a wait on d is over: d is finished, or
// parked, waiting on the operator, which Layer 2 can't move past alone.
func delegationSettled(d Delegation) bool {
	return d.Terminal || d.State == DelegationParked
}

// awaitDelegation reads delegation id every poll until it settles or ctx
// ends, and returns the last state read, with ctx's error when ctx ended
// first. It reads once more as ctx ends, so a reply that lands in the last
// poll interval is not reported as a timeout. While it waits it publishes
// ctx's deadline (registerDelegationWait), so context and wakeup headers
// show the countdown.
func awaitDelegation(ctx context.Context, id string, poll time.Duration) (Delegation, error) {
	if poll <= 0 {
		poll = delegationDefaultPoll
	}
	d, err := GetDelegation(id)
	if err != nil || delegationSettled(d) {
		return d, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		defer registerDelegationWait(id, deadline)()
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		done := false
		select {
		case <-ctx.Done():
			done = true
		case <-t.C:
		}
		next, err := GetDelegation(id)
		if err != nil {
			return d, err
		}
		d = next
		if delegationSettled(d) {
			return d, nil
		}
		if done {
			return d, ctx.Err()
		}
	}
}

// waitFlag is ask's --wait[=D]: bare, it waits delegationWaitDefault; with
// a duration, that long. The flag package takes it for a bool flag, so
// "--wait 90s" would leave 90s in the goal: joinWaitDuration rejoins the
// two before parsing.
type waitFlag struct {
	set bool
	d   time.Duration // zero: the default
}

func (w *waitFlag) IsBoolFlag() bool { return true }

func (w *waitFlag) String() string {
	switch {
	case w == nil || !w.set:
		return "false"
	case w.d == 0:
		return "true"
	}
	return w.d.String()
}

func (w *waitFlag) Set(s string) error {
	switch s {
	case "true":
		w.set, w.d = true, 0
		return nil
	case "false":
		w.set, w.d = false, 0
		return nil
	}
	// The flag package reports a refusal as an invalid boolean value.
	d, err := time.ParseDuration(s)
	if err != nil {
		return errors.New("--wait takes true, false or a duration such as 90s")
	}
	if d <= 0 {
		return errors.New("--wait's duration must be positive")
	}
	w.set, w.d = true, d
	return nil
}

// joinWaitDuration rewrites "--wait <duration>" as "--wait=<duration>",
// up to a "--" that ends the flags.
func joinWaitDuration(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		if (a == "--wait" || a == "-wait") && i+1 < len(args) {
			if _, err := time.ParseDuration(args[i+1]); err == nil {
				out = append(out, a+"="+args[i+1])
				i++
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

// delegationIDForKey finds the delegation asked with idempotency key key,
// newest first.
func delegationIDForKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	all, err := ListDelegations()
	if err != nil {
		return "", err
	}
	for _, d := range all {
		if d.Key == key {
			return d.ID, nil
		}
	}
	return "", fmt.Errorf("%w: none was asked with --key %s", errDelegationNotFound, key)
}

// finishDelegationWait prints how a wait ended and returns its exit status:
// the delegation as `status <id>` shows it, or with --json the whole record
// (and extra's fields) with timed_out, and for the desk session a finished
// delegation's check; then delegationExitCode's status, or
// delegationExitTimeout with how to wait again when waitErr is ctx's.
func finishDelegationWait(out io.Writer, cli string, d Delegation, waitErr error, waited time.Duration, jsonOut bool, extra map[string]any, check func(Delegation) *delegationCheck, now time.Time) error {
	timedOut := errors.Is(waitErr, context.DeadlineExceeded)
	if waitErr != nil && !timedOut {
		return waitErr
	}
	// The desk session's wait on a finished delegation also checks it
	// (delegation_check.go).
	var c *delegationCheck
	if !timedOut && cli == deskCLI && check != nil && d.Terminal {
		c = check(d)
	}
	if jsonOut {
		doc := map[string]any{"delegation": delegationView(d), "timed_out": timedOut}
		maps.Copy(doc, extra)
		if c != nil {
			doc["check"] = c
		}
		if err := writeJSONLine(out, doc); err != nil {
			return err
		}
	} else {
		if _, err := io.WriteString(out, renderDelegationStatus(delegationView(d), now)); err != nil {
			return err
		}
		if c != nil {
			if err := writeDelegationCheck(out, c, now); err != nil {
				return err
			}
		}
	}
	if timedOut {
		again := fmt.Sprintf("`quartermaster desk wait %s` waits again", d.ID)
		if cli != deskCLI {
			again = fmt.Sprintf("`quartermaster %s status %s` follows it", cli, d.ID)
		}
		return &exitError{code: delegationExitTimeout, err: fmt.Errorf("%s is still %s after %s; it goes on, and %s", d.ID, d.State, waited, again)}
	}
	if code := delegationExitCode(d); code != 0 {
		return &exitError{code: code}
	}
	return nil
}

// deskWaitCmd is `quartermaster desk wait`: wait again on a delegation
// asked earlier, by its id or its --key, until it parks or finishes, with
// `desk ask --wait`'s output and exit statuses. It only reads.
func deskWaitCmd(env coordinatorCLIEnv, args []string, out io.Writer) error {
	start := time.Now()
	fs := flag.NewFlagSet("desk wait", flag.ContinueOnError)
	key := fs.String("key", "", "the --key the delegation was asked with")
	timeout := fs.Duration("timeout", delegationWaitDefault, "how long to wait; exit 6 when it runs out")
	jsonOut := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	byKey := strings.TrimSpace(*key) != ""
	if len(pos) > 1 || (len(pos) == 1) == byKey {
		return errors.New(deskWaitUsage)
	}
	if *timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	id := ""
	if byKey {
		if id, err = delegationIDForKey(*key); err != nil {
			return err
		}
	} else {
		id = strings.TrimSpace(pos[0])
	}
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(*timeout))
	defer cancel()
	d, err := awaitDelegation(ctx, id, env.poll)
	return finishDelegationWait(out, deskCLI, d, err, *timeout, *jsonOut, nil, env.check, env.now())
}
