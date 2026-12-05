package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

// quartermaster decision show|list|withdraw: read a bead's needs_me
// questions as records, and let their asker take one back. Answering stays
// `quartermaster answer <bead> <option> --question --expect dec-<id>@<rev>`
// (and the board and taps), with its checks unchanged.

const decisionUsage = "usage: quartermaster decision show <dec-id|bead> [--json] | list [--bead B] [--all] [--json] | withdraw <dec-id> --reason R [--by WHO] [--json]"

func init() {
	registerCommand(registeredCommand{
		Name:  "decision",
		Usage: "show <dec-id|bead> [--json] | list [--bead B] [--all] [--json] | withdraw <dec-id> --reason R [--by WHO] [--json]",
		Run:   decisionCmd,
	})
}

// decisionCmdBeads is how decision withdraw reaches beads; tests replace it.
var decisionCmdBeads = func() decisionBeadEnv { return liveCardEnv().beadEnv() }

func decisionCmd(env commandEnv, args []string) error {
	if len(args) == 0 {
		return errors.New(decisionUsage)
	}
	switch args[0] {
	case "show":
		return decisionShowCmd(env, args[1:])
	case "list":
		return decisionListCmd(env, args[1:])
	case "withdraw":
		return decisionWithdrawCmd(env, args[1:])
	}
	return errors.New(decisionUsage)
}

func writeDecisionJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// decisionShowCmd shows one record: by id, or a bead's open question (its
// latest record when none is open).
func decisionShowCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("decision show", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "print the record as JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: quartermaster decision show <dec-id|bead> [--json]")
	}
	r, err := lookupDecisionArg(pos[0])
	if err != nil {
		return qmpExit(err, *jsonOut, env.Stdout)
	}
	if *jsonOut {
		return writeDecisionJSON(env.Stdout, r)
	}
	_, err = io.WriteString(env.Stdout, renderDecision(*r))
	return err
}

// lookupDecisionArg reads a dec- id, or a bead's open (else latest) record.
func lookupDecisionArg(arg string) (*decisionRecord, error) {
	if qmpValidID(qmpIDDecision, arg) {
		return findDecision(arg)
	}
	if !beadName.MatchString(arg) {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "id"}, "%q is neither a decision id nor a bead id", arg)
	}
	recs, err := listDecisions(arg)
	if err != nil {
		return nil, err
	}
	if open := openDecision(recs); open != nil {
		return open, nil
	}
	if len(recs) == 0 {
		return nil, qmpErr(qmpNotFound, map[string]any{"bead": arg}, "%s has no decisions recorded", arg)
	}
	last := recs[len(recs)-1]
	return &last, nil
}

func decisionListCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("decision list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bead := fs.String("bead", "", "only this bead's decisions")
	all := fs.Bool("all", false, "include answered, superseded, expired and withdrawn decisions")
	jsonOut := fs.Bool("json", false, "print the records as JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("usage: quartermaster decision list [--bead B] [--all] [--json]")
	}
	beads := []string{*bead}
	if *bead == "" {
		if beads, err = decisionBeads(); err != nil {
			return err
		}
	} else if !beadName.MatchString(*bead) {
		return qmpExit(qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "invalid bead id %q", *bead), *jsonOut, env.Stdout)
	}
	out := []decisionRecord{}
	for _, b := range beads {
		recs, err := listDecisions(b)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if *all || r.State == decisionStateOpen {
				out = append(out, r)
			}
		}
	}
	if *jsonOut {
		return writeDecisionJSON(env.Stdout, out)
	}
	if len(out) == 0 {
		_, err := fmt.Fprintln(env.Stdout, "(no decisions)")
		return err
	}
	for _, r := range out {
		class := "-"
		if r.Class != nil {
			class = fmt.Sprint(*r.Class)
		}
		fmt.Fprintf(env.Stdout, "%s %s %s C%s [%s]: %s\n", r.ref(), r.State, r.Bead, class, r.LegacyHash, shortTitle(r.question().Summary(), 80))
	}
	return nil
}

func decisionWithdrawCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("decision withdraw", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	reason := fs.String("reason", "", "why the question is withdrawn (required)")
	by := fs.String("by", "", "who withdraws it, when not the asker's own environment (the operator's name for the operator)")
	jsonOut := fs.Bool("json", false, "print the record as JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: quartermaster decision withdraw <dec-id> --reason R [--by WHO] [--json]")
	}
	getenv := env.Getenv
	if getenv == nil {
		getenv = decisionGetenv
	}
	actor := qmpLocalActor(env.Cfg, getenv, *by, qmpViaCLI, stdinTerminal())
	ctxBead := strings.TrimSpace(getenv("QUARTERMASTER_BEAD"))
	r, err := withdrawDecision(decisionCmdBeads(), pos[0], actor, ctxBead, *reason, decisionNow().UTC())
	if err != nil {
		return qmpExit(err, *jsonOut, env.Stdout)
	}
	if *jsonOut {
		return writeDecisionJSON(env.Stdout, r)
	}
	_, err = fmt.Fprintf(env.Stdout, "withdrew %s on %s: %s\n", r.ref(), r.Bead, shortTitle(r.question().Summary(), 80))
	return err
}

// renderDecision is a record for a person: its state, the question, its
// options by ordinal and id, and how to answer it.
func renderDecision(r decisionRecord) string {
	var s strings.Builder
	head := []string{r.State, "bead " + r.Bead}
	if r.Class != nil {
		head = append(head, fmt.Sprintf("class %d", *r.Class))
	}
	if r.Critical {
		head = append(head, "CRITICAL")
	}
	if r.ExpiresAt != nil {
		head = append(head, "expires "+r.ExpiresAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&s, "decision %s · %s\n", r.ref(), strings.Join(head, " · "))
	fmt.Fprintf(&s, "question: %s\n", oneLine(r.Question))
	if d := strings.TrimSpace(r.Details); d != "" {
		for _, l := range strings.Split(d, "\n") {
			fmt.Fprintf(&s, "  %s\n", l)
		}
	}
	if len(r.Options) > 0 {
		s.WriteString("options:\n")
		for _, o := range r.Options {
			line := fmt.Sprintf("  (%d) %s — %s", o.N, o.ID, oneLine(o.Label))
			if o.Class != nil {
				line += fmt.Sprintf(" [C%d]", *o.Class)
			}
			s.WriteString(line + "\n")
		}
	} else {
		s.WriteString("options: none (answer in words)\n")
	}
	if rec := r.Recommendation; rec != nil {
		line := "recommendation: " + rec.Option
		if rec.Rationale != "" {
			line += " — " + oneLine(rec.Rationale)
		}
		s.WriteString(line + "\n")
	}
	if r.ClassReason != "" {
		fmt.Fprintf(&s, "class reason: %s\n", oneLine(r.ClassReason))
	}
	if bd := r.Binding; bd != nil {
		line := "binding: " + oneLine(bd.Kind)
		if bd.Digest != "" {
			line += " " + oneLine(bd.Digest)
		}
		if bd.Target != "" {
			line += " on " + oneLine(bd.Target)
		}
		if bd.ValidUntil != nil {
			line += " until " + bd.ValidUntil.UTC().Format(time.RFC3339)
		}
		s.WriteString(line + "\n")
	}
	fmt.Fprintf(&s, "asked by %s at %s (%s, raised %d); hash [%s]\n", actorLabel(r.AskedBy), r.CreatedAt.UTC().Format(time.RFC3339), r.Source, r.Raised, r.LegacyHash)
	if r.Supersedes != "" {
		fmt.Fprintf(&s, "supersedes %s\n", r.Supersedes)
	}
	switch r.State {
	case decisionStateOpen:
		choice := "<option>"
		if len(r.Options) > 0 {
			choice = r.Options[0].ID
			if r.Recommendation != nil {
				choice = r.Recommendation.Option
			}
		}
		fmt.Fprintf(&s, "answer: quartermaster answer %s %s --question --expect %s\n", r.Bead, choice, r.ref())
	case decisionStateAnswered:
		if a := r.Answer; a != nil {
			what := "free text"
			if a.Option != "" {
				what = fmt.Sprintf("%s (%d %s)", a.Option, a.N, oneLine(a.Label))
			}
			fmt.Fprintf(&s, "answered: %s by %s via %s at %s (%s)\n", what, actorLabel(&a.By), a.Via, a.At.UTC().Format(time.RFC3339), a.By.Attestation.Level)
		}
	case decisionStateSuperseded:
		fmt.Fprintf(&s, "superseded by %s\n", r.SupersededBy)
	default:
		at := ""
		if r.ClosedAt != nil {
			at = " at " + r.ClosedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&s, "%s by %s%s: %s\n", r.State, actorLabel(r.ClosedBy), at, cmpOr(strings.TrimSpace(r.Reason), "-"))
	}
	return s.String()
}
