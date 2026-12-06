package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

// `quartermaster mcp serve --profile <role>`: stdio-only MCP 2026-07-28 server
// registered via cmdregistry.go with zero edits to main.go.

func init() {
	registerCommand(registeredCommand{
		Name:  "mcp",
		Usage: "serve --profile <role>   run the MCP 2026-07-28 stdio server (quartermaster mcp help)",
		Run:   func(env commandEnv, args []string) error { return mcpCmd(liveMCPCmdEnv(env), args) },
	})
}

const mcpUsage = `usage:
  quartermaster mcp serve --profile <role>

Run the stateless MCP 2026-07-28 stdio-only server for one functional role
profile, cross-checked against the launcher environment:

  Worker roles (QUARTERMASTER_BEAD + matching QUARTERMASTER_ROLE):
    investigator, reviewer, implementer, rollout, autoresearch, or configured [roles.<name>]
    Tools: qm_run_get, qm_run_list, qm_events_poll, qm_decision_get,
           qm_obligation_list, qm_signal_get, qm_signal_list, qm_lease_show,
           qm_ask, qm_milestone

  Coordinator (QUARTERMASTER_LAYER=exec):
    coordinator
    Tools: fleet-scoped read set + qm_ask

  Desk (QUARTERMASTER_LAYER=desk):
    desk
    Tools: fleet-scoped read set

Forbidden roles (fail startup closed): verifier, inbox-runner.
Permanently absent across all profiles: all operator verbs (decision.answer,
autonomy.*, close --by operator, plan.approve, obligation.report, tap.links)
and qm_run_wait. Stdio only; no network listener.
`

type mcpCmdEnv struct {
	Cfg      Config
	Ctx      context.Context
	StateDir string
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	Getenv   func(string) string
	Now      func() time.Time
	InboxURL func(Config) (string, error)
	CardEnv  *cardEnv
	BeadShow func(id string) (Bead, error)
	BeadList func() ([]Bead, error)
	Recheck  func(ctx context.Context, p mcpProfile) error
}

func liveMCPCmdEnv(env commandEnv) mcpCmdEnv {
	ce := liveCardEnv()
	return mcpCmdEnv{
		Cfg:      env.Cfg,
		Ctx:      context.Background(),
		Stdin:    env.Stdin,
		Stdout:   env.Stdout,
		Stderr:   env.Stderr,
		Getenv:   env.Getenv,
		Now:      time.Now,
		InboxURL: tapInboxURL,
		CardEnv:  &ce,
		BeadShow: Beads{readonly: true}.Show,
		BeadList: Beads{readonly: true}.Active,
	}
}

func mcpCmd(e mcpCmdEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		if e.Stdout == nil {
			return nil
		}
		_, err := fmt.Fprint(e.Stdout, mcpUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	if sub != "serve" {
		return qmpErr(qmpInvalidRequest, map[string]any{"subcommand": sub, "allowed": []string{"serve", "help"}},
			"unknown mcp subcommand %q (want serve or help)", sub)
	}
	return mcpServeCmd(e, rest)
}

func mcpServeCmd(e mcpCmdEnv, args []string) error {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		if e.Stdout == nil {
			return nil
		}
		_, err := fmt.Fprint(e.Stdout, mcpUsage)
		return err
	}

	// Refuse actor/network flags explicitly before flag parsing.
	for _, a := range args {
		if a == "--" {
			return qmpErr(qmpInvalidRequest, map[string]any{"reason": "arbitrary_argv_forbidden"},
				"mcp serve does not accept positional or passthrough arguments")
		}
		name, _, _ := strings.Cut(a, "=")
		switch name {
		case "--by", "-by", "--actor", "-actor":
			return qmpErr(qmpInvalidRequest, map[string]any{"field": strings.TrimLeft(name, "-"), "reason": "actor_is_channel_derived"},
				"%s is not accepted on mcp serve; identity is derived from launcher environment", name)
		case "--listen", "-listen", "--port", "-port", "--addr", "-addr", "--http", "-http":
			return qmpErr(qmpInvalidRequest, map[string]any{"field": strings.TrimLeft(name, "-"), "reason": "stdio_only"},
				"mcp serve is strictly stdio-only and does not accept network listener flags")
		}
	}

	fs := flag.NewFlagSet("mcp serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	profileFlag := fs.String("profile", "", "functional role profile (investigator, reviewer, implementer, rollout, autoresearch, coordinator, desk, or configured role)")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		if e.Stdout == nil {
			return nil
		}
		_, herr := fmt.Fprint(e.Stdout, mcpUsage)
		return herr
	}
	if err != nil {
		return qmpErr(qmpInvalidRequest, nil, "mcp serve: %v", err)
	}
	if len(pos) != 0 {
		return qmpErr(qmpInvalidRequest, nil, "mcp serve takes no positional arguments, got %q", pos)
	}

	profile, err := resolveMCPProfile(e.Cfg, *profileFlag, e.Getenv)
	if err != nil {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": "mcp_profile_rejected"}, "%s", err.Error())
	}

	var ce cardEnv
	if e.CardEnv != nil {
		ce = *e.CardEnv
	}
	srv, err := newMCPServer(mcpServerConfig{
		Cfg:      e.Cfg,
		Profile:  profile,
		StateDir: e.StateDir,
		Now:      e.Now,
		Getenv:   e.Getenv,
		InboxURL: e.InboxURL,
		CardEnv:  ce,
		BeadShow: e.BeadShow,
		BeadList: e.BeadList,
		Recheck:  e.Recheck,
	})
	if err != nil {
		return err
	}

	if e.Stdin == nil || e.Stdout == nil {
		return errors.New("mcp serve: stdin and stdout are required")
	}
	ctx := e.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return srv.Serve(ctx, e.Stdin, e.Stdout)
}
