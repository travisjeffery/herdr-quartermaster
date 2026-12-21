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

// The message verbs: tell with a message's flags sends one (main.go's tell
// case calls tellMessageCmd), and `quartermaster message get|cancel <id>`
// reads or withdraws one (registered here, cmdregistry.go).

func init() {
	registerCommand(registeredCommand{
		Name:  "message",
		Usage: "get|cancel <msg-id> [--json] [--by WHO]",
		Run: func(env commandEnv, args []string) error {
			return messageCmd(liveMessageEnv(env.Cfg, env.Herdr), args, env.Stdout)
		},
	})
}

// tellMessageFlagged reports whether a tell carries any message flag, which
// makes it a message; without one tell is exactly the tell it was.
func tellMessageFlagged(o messageSendOpts) bool {
	return o.NotAfter != "" || o.For != 0 || o.FactsValidUntil != "" || o.Urgency != "" || o.Key != ""
}

// tellMessageCmd is tell with a message's flags: one status line (held,
// delivered, steered...), or the result as JSON. A protocol error exits
// with its catalog status.
func tellMessageCmd(env messageEnv, o messageSendOpts, asJSON bool, w io.Writer) error {
	res, err := sendMessage(env, o)
	if err != nil && res.ID == "" {
		return qmpExit(err, asJSON, w)
	}
	if asJSON {
		if werr := writeMessageJSON(w, res); werr != nil {
			return werr
		}
	} else if res.Line != "" {
		fmt.Fprintln(w, res.Line)
	}
	if err != nil {
		return qmpExit(err, false, nil)
	}
	switch res.Message.State {
	case messageFailed, messageDeliveryUnknown, messageExpired:
		return &exitError{code: 1}
	}
	return nil
}

func writeMessageJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// messageCmd is `quartermaster message get|cancel <msg-id>`.
func messageCmd(env messageEnv, args []string, w io.Writer) error {
	const usage = "usage: quartermaster message get <msg-id> [--json] | quartermaster message cancel <msg-id> [--by WHO] [--json]"
	fs := flag.NewFlagSet("message", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "print the message as JSON")
	by := fs.String("by", "coordinator", "cancel: who withdraws it; its sender or the operator")
	pos, err := interspersed(fs, args)
	if err != nil {
		return fmt.Errorf("%w; %s", err, usage)
	}
	if len(pos) != 2 || (pos[0] != "get" && pos[0] != "cancel") {
		return errors.New(usage)
	}
	id := strings.TrimSpace(pos[1])
	switch pos[0] {
	case "get":
		m, err := getMessage(id)
		if err != nil {
			return qmpExit(err, *asJSON, w)
		}
		if *asJSON {
			return writeMessageJSON(w, m)
		}
		_, err = io.WriteString(w, formatMessage(m))
		return err
	default:
		m, already, err := cancelMessage(env, id, *by)
		if err != nil {
			return qmpExit(err, *asJSON, w)
		}
		if *asJSON {
			return writeMessageJSON(w, m)
		}
		if already {
			fmt.Fprintf(w, "%s was already canceled\n", id)
			return nil
		}
		fmt.Fprintf(w, "canceled %s to %s; it was never delivered\n", id, m.To.Task)
		return nil
	}
}

// formatMessage is message get's text form.
func formatMessage(m messageRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s to %s from %s: %s\n", m.ID, m.To.Task, messageFrom(m.From), m.State)
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	fmt.Fprintf(&b, "  urgency %s", m.Urgency)
	if !m.CreatedAt.IsZero() {
		fmt.Fprintf(&b, "; sent %s", stamp(m.CreatedAt))
	}
	if m.NotAfter != nil {
		fmt.Fprintf(&b, "; not after %s", stamp(*m.NotAfter))
	}
	if m.FactsValidUntil != nil {
		fmt.Fprintf(&b, "; facts valid until %s", stamp(*m.FactsValidUntil))
	}
	b.WriteString("\n")
	if m.DeliveredAt != nil {
		fmt.Fprintf(&b, "  delivered %s over %s", stamp(*m.DeliveredAt), m.Transport)
		if m.Receipt != "" {
			fmt.Fprintf(&b, ", request %s", m.Receipt)
		}
		if m.QueuedInAgent {
			b.WriteString(", queued behind a running turn")
		}
		b.WriteString("\n")
	}
	if m.Degraded != "" {
		fmt.Fprintf(&b, "  not interrupted: %s\n", m.Degraded)
	}
	if m.Reason != "" {
		fmt.Fprintf(&b, "  %s\n", m.Reason)
	}
	if m.Kind != "" {
		fmt.Fprintf(&b, "  kind %s\n", m.Kind)
	}
	if len(m.Broadcasts) > 0 {
		fmt.Fprintf(&b, "  broadcasts %s\n", strings.Join(m.Broadcasts, ", "))
	}
	if len(m.Supersedes) > 0 {
		fmt.Fprintf(&b, "  supersedes %s\n", strings.Join(m.Supersedes, ", "))
	}
	if m.SupersededBy != "" {
		fmt.Fprintf(&b, "  superseded by %s\n", m.SupersededBy)
	}
	if m.Key != "" {
		fmt.Fprintf(&b, "  key %s\n", m.Key)
	}
	return b.String()
}
