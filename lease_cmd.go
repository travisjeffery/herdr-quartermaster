package main

import (
	"fmt"
	"strings"
	"time"
)

func init() {
	registerCommand(registeredCommand{
		Name:  "lease",
		Usage: "acquire|renew|release|show ...   step-scoped holds on shared resources (quartermaster lease help)",
		Run:   func(env commandEnv, args []string) error { return leaseCmd(liveCoordCmdEnv(env), args) },
	})
}

const leaseUsage = `usage:
  quartermaster lease acquire <resource> [--bead B] [--ttl 30m] [--purpose TEXT] [--wait] [--key K] [--json]
  quartermaster lease renew <lse-id> [--bead B] [--ttl D] [--json]
  quartermaster lease release <lse-id> [--bead B] [--json]
  quartermaster lease show [<resource>] [--json]

A lease holds a shared resource (iac:<stack>, deploy:<service>,
ci:<workflow>) for one step of a task's work: take it before the step, give
it back after. --bead defaults to $QUARTERMASTER_BEAD; a worker holds,
renews and releases only for its own task. While another task holds the
resource, acquire exits 12 (lease_held) naming the holder and its expiry;
with --wait it also registers a watch that wakes B's worker once, at rest,
when the resource is free, to acquire it again.

Every lease carries a fencing token that only rises, across release, expiry
and re-acquire: record the token a step acted under. The ticker expires a
lease at its TTL (1m to 24h), and releases it early when its holder's task
closes, or when its worker, once seen, has been gone 15 minutes.

Leases are advisory: nothing refuses a step for want of one, and the
task-lifetime lock:<name> label that dispatch checks is unchanged.
`

func leaseCmd(e coordCmdEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, leaseUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "acquire":
		return leaseAcquireCmd(e, rest)
	case "renew":
		return leaseRenewCmd(e, rest)
	case "release":
		return leaseReleaseCmd(e, rest)
	case "show":
		return leaseShowCmd(e, rest)
	}
	return coordFail(e, rest, nil, qmpErr(qmpInvalidRequest, map[string]any{"subcommand": sub},
		"unknown lease subcommand %q (acquire, renew, release or show)", sub))
}

// leaseTTLFlag reads --ttl; 0 when unset.
func leaseTTLFlag(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	d, err := parseWatchDuration(raw)
	if err != nil {
		return 0, qmpErr(qmpInvalidRequest, map[string]any{"field": "ttl"}, "--ttl: %v", err)
	}
	if err := checkLeaseTTL(d); err != nil {
		return 0, err
	}
	return d, nil
}

func leaseAcquireCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("lease acquire")
	task := f.String(compatTaskKey, "", "the task that holds it (default $QUARTERMASTER_BEAD)")
	ttlRaw := f.String("ttl", leaseTTLDefault.String(), "how long it holds before it expires (1m to 24h)")
	purpose := f.String("purpose", "", "one line of English: the step it is held for")
	wait := f.Bool("wait", false, "while it is held, also wake this task's worker once when it is free")
	key := f.String("key", "", "idempotency key")
	pos, err := f.parse(args)
	if err == nil && len(pos) != 1 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster lease acquire <resource> [--bead B] [--ttl 30m] [--purpose P] [--wait] [--key K]")
	}
	var ttl time.Duration
	if err == nil {
		ttl, err = leaseTTLFlag(*ttlRaw)
	}
	actor := e.actor(*f.by)
	var holder string
	if err == nil {
		holder, err = e.coordTask(*task, actor, "hold a lease")
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if ttl == 0 {
		ttl = leaseTTLDefault
	}
	resource := strings.TrimSpace(pos[0])
	req := leaseAcquireRequest{V: qmpVersion, Resource: resource, Task: holder, TTLSeconds: int64(ttl / time.Second), Purpose: *purpose, Key: *key}
	res, err := acquireLease(req, &actor, e.now())
	if qe, ok := asQMPError(err); ok && qe.Code == qmpLeaseHeld && *wait {
		w, existing, werr := addLocalWatch(e.Cfg, e.Watch, Watch{Task: holder, Kind: WatchKindLease, Params: WatchParams{Lease: &LeaseWatchParams{Resource: resource}}},
			func(x Watch) bool { return x.Params.Lease != nil && x.Params.Lease.Resource == resource }, nil)
		if werr != nil {
			return coordFail(e, args, f.json, coordWatchErr(holder, werr))
		}
		qe.Details["watch"] = w.ID
		verb := "is woken"
		if existing {
			verb = "was already waiting and is woken"
		}
		qe.Message += fmt.Sprintf("; %s's worker %s once, at rest, when it is free (watch %s)", holder, verb, w.ID)
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	// Holding it, the task no longer waits for it. A keyed repeat of an
	// acquire whose lease has since ended holds nothing, and settles nothing.
	if res.heldAt(e.now()) && res.Holder.Task == holder {
		settled := func(x Watch) bool { return x.Params.Lease != nil && x.Params.Lease.Resource == resource }
		if _, werr := settleLocalWatches(holder, WatchKindLease, settled, "settled: acquired "+res.ID); werr != nil {
			e.Watch.logf("lease watches %s: %v", holder, werr)
		}
	}
	if *f.json {
		return printJSON(e.Stdout, res)
	}
	var line string
	switch res.Outcome {
	case "already_held":
		line = fmt.Sprintf("%s already holds %s: %s, fencing %d, until %s; extend it with `quartermaster lease renew %s --bead %s`",
			res.Holder.Task, res.Resource, res.ID, res.Fencing, res.ExpiresAt.UTC().Format(time.RFC3339), res.ID, res.Holder.Task)
	default:
		line = fmt.Sprintf("acquired %s for %s: %s, fencing %d, until %s; give it back with `quartermaster lease release %s --bead %s`",
			res.Resource, res.Holder.Task, res.ID, res.Fencing, res.ExpiresAt.UTC().Format(time.RFC3339), res.ID, res.Holder.Task)
	}
	if res.Deduped {
		line += fmt.Sprintf(" (key %s already took it; nothing changed)", *key)
		if res.State != leaseHeld {
			line = fmt.Sprintf("key %s already took %s as %s (fencing %d); it has since %s (%s): acquire it again with a new key",
				*key, res.Resource, res.ID, res.Fencing, res.State, res.EndReason)
		}
	}
	_, err = fmt.Fprintln(e.Stdout, line)
	return err
}

func leaseRenewCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("lease renew")
	task := f.String(compatTaskKey, "", "the task that holds it (default $QUARTERMASTER_BEAD)")
	ttlRaw := f.String("ttl", "", "hold it this long from now (default: its own TTL)")
	pos, err := f.parse(args)
	if err == nil && len(pos) != 1 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster lease renew <lse-id> [--bead B] [--ttl D]")
	}
	var ttl time.Duration
	if err == nil {
		ttl, err = leaseTTLFlag(*ttlRaw)
	}
	actor := e.actor(*f.by)
	var holder string
	if err == nil {
		holder, err = e.coordTask(*task, actor, "renew a lease")
	}
	var res leaseResult
	if err == nil {
		res, err = renewLease(strings.TrimSpace(pos[0]), holder, ttl, &actor, e.now())
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if *f.json {
		return printJSON(e.Stdout, res)
	}
	_, err = fmt.Fprintf(e.Stdout, "renewed %s on %s for %s: fencing %d, until %s\n",
		res.ID, res.Resource, res.Holder.Task, res.Fencing, res.ExpiresAt.UTC().Format(time.RFC3339))
	return err
}

func leaseReleaseCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("lease release")
	task := f.String(compatTaskKey, "", "the task that holds it (default $QUARTERMASTER_BEAD)")
	pos, err := f.parse(args)
	if err == nil && len(pos) != 1 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster lease release <lse-id> [--bead B]")
	}
	actor := e.actor(*f.by)
	var holder string
	if err == nil {
		holder, err = e.coordTask(*task, actor, "release a lease")
	}
	var res leaseResult
	if err == nil {
		res, err = releaseLease(strings.TrimSpace(pos[0]), holder, &actor, e.now())
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if *f.json {
		return printJSON(e.Stdout, res)
	}
	var line string
	if res.Outcome == "already_ended" {
		line = fmt.Sprintf("%s on %s had already ended; nothing changed", res.ID, orDash(res.Resource))
	} else {
		line = fmt.Sprintf("released %s on %s (fencing %d)", res.ID, res.Resource, res.Fencing)
	}
	_, err = fmt.Fprintln(e.Stdout, line)
	return err
}

// leaseLine is one lease for a terminal.
func leaseLine(l leaseRecord, now time.Time) string {
	var state string
	switch {
	case l.heldAt(now):
		state = fmt.Sprintf("held by %s until %s", l.Holder.Task, l.ExpiresAt.UTC().Format(time.RFC3339))
	case l.State == leaseHeld:
		state = fmt.Sprintf("free: held by %s, expired %s", l.Holder.Task, l.ExpiresAt.UTC().Format(time.RFC3339))
	default:
		at := ""
		if l.EndedAt != nil {
			at = " " + l.EndedAt.UTC().Format(time.RFC3339)
		}
		state = fmt.Sprintf("free: %s by %s%s (%s)", l.State, l.Holder.Task, at, l.EndReason)
	}
	line := fmt.Sprintf("%s  %s  %s  fencing %d", l.Resource, state, l.ID, l.Fencing)
	if l.Purpose != "" {
		line += "  " + plainText(l.Purpose, 80)
	}
	return line
}

func leaseShowCmd(e coordCmdEnv, args []string) error {
	f := newCoordFlags("lease show")
	pos, err := f.parse(args)
	if err == nil && len(pos) > 1 {
		err = qmpErr(qmpInvalidRequest, nil, "usage: quartermaster lease show [<resource>] [--json]")
	}
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if len(pos) == 1 {
		l, err := showLease(strings.TrimSpace(pos[0]))
		if err != nil {
			return coordFail(e, args, f.json, err)
		}
		if *f.json {
			return printJSON(e.Stdout, l)
		}
		_, err = fmt.Fprintln(e.Stdout, leaseLine(l, e.now()))
		return err
	}
	ls, err := listLeases()
	if err != nil {
		return coordFail(e, args, f.json, err)
	}
	if *f.json {
		if ls == nil {
			ls = []leaseRecord{}
		}
		return printJSON(e.Stdout, map[string]any{"v": qmpVersion, "leases": ls})
	}
	if len(ls) == 0 {
		_, err := fmt.Fprintln(e.Stdout, "no leases")
		return err
	}
	for _, l := range ls {
		if _, err := fmt.Fprintln(e.Stdout, leaseLine(l, e.now())); err != nil {
			return err
		}
	}
	return nil
}
