package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

// desk handoff is a projection, not a delivery. In particular, reading it
// cannot advance the desk outbox or turn a rendered result into a human ack.
const deskHandoffUsage = "[--since <stamp> --through <stamp>]"

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{Name: "handoff", Usage: deskHandoffUsage, Run: deskHandoffCmd})
}

func deskHandoffCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk handoff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	since, through := fs.String("since", "", "exclusive lower watermark"), fs.String("through", "", "inclusive wake watermark")
	pos, err := interspersed(fs, args)
	if err == flag.ErrHelp {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk handoff", deskHandoffUsage)
		return err
	}
	if err != nil || len(pos) != 0 || (fs.NFlag() != 0 && (*since == "" || *through == "")) {
		return fmt.Errorf("usage: quartermaster desk handoff %s", deskHandoffUsage)
	}
	var events []DeskEventItem
	var delegations []Delegation
	if *through != "" {
		// A wake may have waited behind a draft or a running turn. Recheck
		// just its interval, not all outstanding work and not newer events.
		lo, err := parseDeskStamp(*since)
		if err != nil {
			return err
		}
		hi, err := parseDeskStamp(*through)
		if err != nil || hi < lo {
			return fmt.Errorf("invalid desk handoff upper watermark %q", *through)
		}
		events, err = pendingDeskWake(time.Unix(0, lo), time.Unix(0, hi))
		if err != nil {
			return err
		}
	} else {
		delegations, err = ListDelegations()
		if err != nil {
			return err
		}
		events, err = readDeskEvents()
		if err != nil {
			return err
		}
	}
	_, err = io.WriteString(env.Stdout, renderDeskHandoff(events, delegations))
	return err
}

// Only reference pending decisions (with their original instance hash),
// unacknowledged results, and nonterminal goals. No prompt bodies, answer
// commands, tap links, conversation text, or cached authorization cross over.
func renderDeskHandoff(events []DeskEventItem, delegations []Delegation) string {
	const limit = 16
	var b strings.Builder
	n := 0
	add := func(kind, id, subject, expect string) {
		n++
		if n > limit {
			return
		}
		fmt.Fprintf(&b, "%s %q", kind, id)
		if subject != "" && len(subject) <= 128 {
			fmt.Fprintf(&b, " subject=%q", subject)
		}
		// Omit an oversized optional identifier rather than present a
		// shortened value as the identity of a prompt or subject.
		if expect != "" && len(expect) <= 128 {
			fmt.Fprintf(&b, " expect=%q", expect)
		}
		b.WriteByte('\n')
	}
	results := make(map[string]bool)
	for _, e := range events {
		if deskDelegationResult(e.Kind) {
			results[e.DelegationID] = true
			add(string(e.Kind), e.DelegationID, e.Bead, "")
		} else if e.Kind == DeskDecisionNeeded {
			subject := e.Bead
			if subject == "" {
				subject = e.Target
			}
			add(string(e.Kind), deskEventID(e.File), subject, e.ExpectHash)
		}
	}
	for _, d := range delegations {
		if !d.Terminal {
			add(d.State, d.ID, d.Bead, "")
		} else if !d.Notified && !results[d.ID] {
			// The terminal append can precede its notification hook. Don't
			// lose that result, or resurrect one acked before the hook's
			// completion marker was written. The ticker owns hook repair.
			if _, emitted := findDeskDelegationEvent(d.ID, deskDelegationKind(d)); !emitted {
				add("result_awaiting_notification", d.ID, d.Bead, "")
			}
		}
	}
	if n > limit {
		fmt.Fprintf(&b, "and %d more; inspect the current desk view\n", n-limit)
	}
	return b.String() // deliberately zero bytes on an empty delta
}
