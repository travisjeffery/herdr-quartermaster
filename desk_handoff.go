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
	refs := renderDeskHandoff(events, delegations)
	if *through == "" {
		// The whole handoff, which the in-process desk reads at the start of
		// a turn, also says what was settled recently and which corrections
		// are waiting. A wake interval stays references only: it is redrawn
		// as a receipt, and yesterday's calls are not part of that delta.
		if settled := deskSettledBlock(time.Now()); settled != "" {
			if refs != "" {
				refs += "\n"
			}
			refs += settled
		}
	}
	_, err = io.WriteString(env.Stdout, refs)
	return err
}

// DeskHandoffRef is one bounded, data-only reference projected from pending
// desk state. No command bodies, options, tap links, choices, conversation
// text, or cached approvals are ever included.
type DeskHandoffRef struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Subject    string `json:"subject,omitempty"`
	ExpectHash string `json:"expect_hash,omitempty"`
}

// projectDeskHandoff projects pending decisions (with their original instance
// hash), unacknowledged results, and nonterminal goals into at most 16
// data-only references plus an overflow count. Read-only.
func projectDeskHandoff(events []DeskEventItem, delegations []Delegation) ([]DeskHandoffRef, int) {
	const limit = 16
	var refs []DeskHandoffRef
	n := 0
	add := func(kind, id, subject, expect string) {
		n++
		if n > limit {
			return
		}
		ref := DeskHandoffRef{Kind: kind, ID: id}
		if subject != "" && len(subject) <= 128 {
			ref.Subject = subject
		}
		// Omit an oversized optional identifier rather than present a
		// shortened value as the identity of a prompt or subject.
		if expect != "" && len(expect) <= 128 {
			ref.ExpectHash = expect
		}
		refs = append(refs, ref)
	}
	results := make(map[string]bool)
	for _, e := range events {
		if deskDelegationResult(e.Kind) {
			results[e.DelegationID] = true
			add(string(e.Kind), e.DelegationID, e.Task, "")
		} else if e.Kind == DeskDecisionNeeded {
			subject := e.Task
			if subject == "" {
				subject = e.Target
			}
			add(string(e.Kind), deskEventID(e.File), subject, e.ExpectHash)
		}
	}
	for _, d := range delegations {
		if !d.Terminal {
			add(d.State, d.ID, d.Task, "")
		} else if !d.Notified && !results[d.ID] {
			// The terminal append can precede its notification hook. Don't
			// lose that result, or resurrect one acked before the hook's
			// completion marker was written. The ticker owns hook repair.
			if _, emitted := findDeskDelegationEvent(d.ID, deskDelegationKind(d)); !emitted {
				add("result_awaiting_notification", d.ID, d.Task, "")
			}
		}
	}
	overflow := 0
	if n > limit {
		overflow = n - limit
	}
	return refs, overflow
}

// Only reference pending decisions (with their original instance hash),
// unacknowledged results, and nonterminal goals. No prompt bodies, answer
// commands, tap links, conversation text, or cached authorization cross over.
func renderDeskHandoff(events []DeskEventItem, delegations []Delegation) string {
	refs, overflow := projectDeskHandoff(events, delegations)
	return formatDeskHandoffRefs(refs, overflow)
}

func formatDeskHandoffRefs(refs []DeskHandoffRef, overflow int) string {
	var b strings.Builder
	for _, r := range refs {
		fmt.Fprintf(&b, "%s %q", r.Kind, r.ID)
		if r.Subject != "" {
			fmt.Fprintf(&b, " subject=%q", r.Subject)
		}
		if r.ExpectHash != "" {
			fmt.Fprintf(&b, " expect=%q", r.ExpectHash)
		}
		b.WriteByte('\n')
	}
	if overflow > 0 {
		fmt.Fprintf(&b, "and %d more; inspect the current desk view\n", overflow)
	}
	return b.String() // deliberately zero bytes on an empty delta
}
