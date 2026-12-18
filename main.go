package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// version is set from the release tag at build time.
var version = "dev"

const usage = `quartermaster — one coordinator, a worktree and agent per bead, beads as the only record.
qm is a short alias: qm context is quartermaster context.

Usage:
  quartermaster coordinator [--agent K]                open (or focus) the coordinator itself; with coordinator_mode
                                                       = "delegated" that is Layer 2: start it if down, then focus
                                                       its herdr pane or show quartermaster-exec's status and
                                                       transcript tail; never the desk session (quartermaster desk)
  quartermaster coordinator --handoff [--json]         record a coordinator handoff (live state + the outgoing
                [--notes-file F|-] [--reason R]        coordinator's notes) in <state>/handoffs/coordinator.json
                                                       and a needs_me bead the next coordinator reads first
  quartermaster coordinator --handoff-show [--json]    print the latest coordinator handoff record
  quartermaster coordinator --direct|--exec            delegated mode: open the coordinator in its home directly,
                                                       or focus a running Layer 2 (quartermaster-exec: status +
                                                       transcript tail) without starting it
  quartermaster coordinator restart [--fresh]          restart a settled delegated pi-rpc session; --fresh hands off open work
  quartermaster coordinator metrics [--since 24h]      task coordinators' waits, turn times, model calls and tokens
                [--json]
  quartermaster coordinator status [--json]            both layers' liveness and directories, active delegations,
                                                       decisions waiting on the operator, the caller's layer
  quartermaster coordinator ask "<goal>" [--bead B]    delegated mode: hand Layer 2 a goal (starting it if down);
                [--key K] [--wait[=D]]                 --wait blocks until it parks or finishes (D: 100s): exit 0 done,
                                                       3 blocked, 4 needs_tj, 5 canceled, 6 timeout, 7 parked
  quartermaster coordinator reply <dlg-id> --status S  Layer 2's report: S is parked, done, blocked, needs_tj or
                --summary "..." [--beads B,...]        canceled; finishing one tells the desk session
  quartermaster desk [--agent K]                       delegated mode: check both layers, start the ticker and
                                                       Layer 2, then open (or focus) the desk session; refuses
                                                       in direct mode (coordinator_mode = "delegated" needed)
  quartermaster desk status [--json]                   the desk session's coordinator status: the same report
  quartermaster desk ask "<goal>" [--bead B]           the desk session's coordinator ask: hand Layer 2 a goal,
                [--key K] [--wait[=D]]                 with the same flags and exit codes; after a timeout,
                                                       quartermaster desk wait <dlg-id> waits again
  quartermaster desk action approve owner/repo#N SHA   delegate one exact review to live pi-rpc Layer 2; no wait,
                --key K [--supersedes <dlg-id>]        no authority from text; withdraw via work cancel <dlg-id> --key K
  quartermaster desk ack <id>... [--json]              the desk session acknowledges what it relayed: a delegation's
                                                       results (its dlg- id) or a desk item nothing else clears
                                                       (its event id); never reads or writes the inbox
  quartermaster dispatch <bead> [--agent K] [--role R] [--focus]  start a worker on a bead (worktree or role dir)
                [--host H] [--force] [--by WHO]        on host H (default: the bead's host: label, else
                                                       local); --force ignores needs: and held lock: labels;
                                                       --role selects a built-in or [roles.<name>] role
                [--rollout-target T]                   attach (or reuse) a dependent role:rollout bead for target T
                [--max-iterations N] [--spend USD]     role:autoresearch campaign bounds, pinned harness dir, and
                [--harness-dir DIR] [--freeze PATH]    frozen paths (repeatable)
                [--backend herdr|pi-rpc]               opt in to native pi RPC; no default or live sessions change
  quartermaster autoresearch prepare|verify|check-clean|status|hash ...
                                                       prepare/verify pinned SHA-256 harness manifests and clean diffs
  quartermaster shift <bead> [--reason R] [--next S]   clean-context shift handoff: record <state>/handoffs/<bead>.json
                [--agent K] [--force] [--focus]        and HANDOFF: note, stop at-rest worker pane (preserving git
                [--by WHO] [--json]                    state), and spawn a fresh-context worker on the same dir
  quartermaster shift show <bead> [--json]             inspect the latest handoff artifact recorded for a bead
  quartermaster roles [--json]                         list built-in and configured [roles.<name>] presets
  quartermaster council start|submit|status|cancel ... multi-model planning council (isolated fan-out, blind fact-checked chair synthesis)
  quartermaster review request|verdict|status ...      bounded implementer-reviewer ping-pong loop (head-SHA dedup, round cap)
  quartermaster rollout chain|status ...               attach or inspect dependent role:rollout beads for target environments
  quartermaster rpc status|output|events <bead>        inspect a native worker (no Herdr needed)
  quartermaster rpc tell <bead> <request-id> <text>     idempotent submission/reconciliation; never replays intent
  quartermaster rpc steer <bead> <request-id> <text>    explicit running-turn steering (class 3); never tell fallback
  quartermaster rpc fork <source> <dest> <entry-id>    prepare a parked independent checkpoint copy; source stopped
  quartermaster rpc fork-status <dest>                inspect durable fork intent/completion; never retry it
  quartermaster rpc receipt <bead> <request-id>        reconcile a possibly delivered message, even after exit
  quartermaster rpc cancel|stop|resume <bead>          abort queued work; stop (legacy may kill); restore session
  quartermaster rpc stop-graceful <bead>              guarded idle-only EOF shutdown; bounded wait, never kill
  quartermaster rpc retain <bead> [--max-bytes N] [--yes] preview/apply offline event-log retention
  quartermaster rpc cleanup <bead> [--yes]            preview/remove a closed, stopped, clean merged native worktree
  quartermaster rpc prepare <bead> <exact-pane>        reserve an idle local pi TUI worker for migration
  quartermaster rpc adopt <bead>                      verify old owner exited; start same session parked
  quartermaster rpc handoff-prepare <bead> <pane> <json> checkpoint non-pi worker and durable fresh-session context
  quartermaster rpc handoff <bead>                    verify source exit; start a fresh pi session parked
  quartermaster rpc activate <bead>                   explicitly unpark an adopted/forked, unblocked worker (no prompt)
  quartermaster host list                              the worker hosts: machine, slots, labels, repos
  quartermaster focus [<bead>] [--agent K]             focus the bead's worker, else dispatch it
                                                       (no bead: read it from the clipboard)
  quartermaster headless enroll|run|pause|takeover|resume|status|watch|reports|ack
                                                       opt-in fenced native coordinator (docs/pi-headless.md)
  quartermaster context [--compact] [--section S,...] [--json]  the coordinator's per-turn digest
                [--view desk|exec|auto]                (S: summary,autonomy,inbox,threads,linear,next,ready);
                                                       --view desk is the delegated desk session's three sections
  quartermaster show <bead> [--json]                   show one task from the store (read-only)
  quartermaster memory get <key> [--json]              read one stored memory by key (read-only)
  quartermaster memory set <key> <value>|list|delete <key> [--json]
                                                       write, list, or delete memories in the Postgres store
  quartermaster catchup [--peek] [--json]              what needs you (decidable in place), what was decided
                                                       without you, what changed since your last check, what runs
  quartermaster report [--since 24h|7d|YYYY-MM-DD]     Markdown of what shipped, merged, is in flight, needs you
  quartermaster digest [--deliver T,...] [--always] [--json]    every open bead by state, what changed since the last run;
                                                       writes digest.md, notifies when something changed or needs you
                                                       (T: desktop, slack, stdout, none; default desktop; --json writes JSON to stdout)
  quartermaster digest show|install|uninstall          page the last digest; set up or remove the hourly timer
  quartermaster inbox done [<bead>|<file>...]          mark inbox items handled (all if none given)
  quartermaster inbox --questions [--json]             list live approval prompts and needs_me OPTIONS questions
  quartermaster inbox-runner run [--dry-run]           run one headless coordinator turn for allowlisted inbox items
  quartermaster inbox-runner status [--json]           inspect headless inbox runner status, lock, cooldown, and attempts
  quartermaster notify status [--json]                 inspect configured outbound notification sinks (redacted) and delivery status
  quartermaster notify test [--sink <name>] [--json]   send a synthetic test notification to all configured sinks (or one named sink)
  quartermaster notify events [--since N] [--limit N] [--event K,...] [--json]
                                                       inspect the durable notification event feed (read-only)
  quartermaster snooze <bead> <duration> [--reason R]  park a needs_me bead until duration expires or fresh activity
  quartermaster snooze <bead> --clear                  clear an active snooze on a bead
  quartermaster snooze [--json]                        list active snoozed beads
  quartermaster resolve <bead> [--force]               remove a finished bead's worktree and merged branch;
                                                       --force also removes an open or dirty one
  quartermaster close <bead> --reason R [--by WHO]     close a bead; one with steps after its merge (rolling-out,
                                                       runs noted) or no PR must first pass a read-only verifier
                                                       against its ## Acceptance criteria; the operator's close skips it
  quartermaster sweep [--yes]                          list finished linked worktrees; --yes removes the safe ones
  quartermaster resume [<bead>...] [--agent K]         restart exited agents in their worktrees, continuing
                [--backend herdr|pi-rpc] [--by WHO]    their last conversation (all resumable if none given)
  quartermaster stale [--days N] [--release]           claims with no agent or worktree untouched N days
                [--by WHO]                             (default 7); --release reopens them
  quartermaster verify [<bead>...] [--yes]             stale beads with evidence they are already done; --yes
                                                       closes (at autonomy level 3+) or flags them like the ticker
  quartermaster board [--queue]                        every open bead by state (or --queue for the Needs You
                [--decision <dec-id>]                  decision queue): act on them, tidy up finished work;
                                                       --decision puts the queue cursor on one exact question
  quartermaster ticker run|start|stop|status|notifications  background loop and desktop delivery receipts
  quartermaster tick                                   one ticker pass in the foreground
  quartermaster router [status|sync]                   inspect Pi virtual-model router chains, thresholds, sync state
                                                       and provider headroom; sync router.json from config.toml
  quartermaster router set worker|coordinator M...     update ordered Pi router models in config.toml and sync router.json
  quartermaster watch add|list|remove|check ...        manage declarative read-only per-bead watches evaluated by the ticker
  quartermaster schedule list|check|run ...            manage standing recurring scheduled missions ([schedules.<name>])
  quartermaster distill scan|list|show|approve|dismiss ...
                                                       closed-loop post-mortem distillation and compounding harness proposals
  quartermaster configure [--repo PATH] [--forge M]    first-time setup: auto-detect config, ~/.local/bin link,
                [--tracker T] [--agent K]              agent view, and summary (M: github|auto|none; T: none|linear;
                [--branch-prefix P] [--operator WHO]   never overwrites an existing config.toml)
  quartermaster unconfigure                            stop the ticker, remove the view and sidebar tokens
  quartermaster autonomy level                         the dial: global level, max, leases, each active
                                                       bead's effective level (advisory)
  quartermaster autonomy level N|- [<bead>...]         set the global level, or beads' own and tell their
                [--for D]                              workers; - goes back to the global/config level;
                                                       8 needs --for (default 4h), 9 only on beads with --for
  quartermaster autonomy check <bead> [--class N]      exit 0 only if the bead may take a step of class N
                [--action A [--target T]] [--probe]    (or action A, on target T) without the operator right now;
                [--amount USD[/month]]                 --action spend is class 4 up to $500, one charge or
                                                       per month, else 7 (7 too with no --amount); --probe
                                                       is read-only (never journals or trips the breaker)
  quartermaster autonomy on|off                        off caps every bead at level 2 until on
  quartermaster autonomy grant|revoke <bead>           level 7 or 2 on a bead (the old autonomous/supervised)
  quartermaster tell <bead> <text>                     prompt the bead's worker: a pi worker over its control
                                                       socket, queued behind a running turn; others typed into
                                                       the pane, only when at rest
                [--not-after T] [--facts-valid-until T] any of these sends a message (msg- id, typed header):
                [--urgency next_turn|interrupt]        --not-after holds it until the worker is at rest and drops
                [--key K] [--json]                     it undelivered after T; interrupt steers a native-RPC
                                                       worker, or a pi worker whose control socket offers it, if
                                                       the steer check passes; message get|cancel <id>
  quartermaster prompt <bead>                          the approval prompt the bead's worker is showing, with
                                                       its options and a hash that names it; <bead> quartermaster-exec
                                                       lists the questions the delegated background coordinator's
                                                       own pi raised, which only the operator answers
  quartermaster answer <bead> <choice> --expect HASH   answer a live approval prompt (or a bead's structured
                [--question] [--by WHO] [--class N]    needs_me question with --question) only if it still
                [--reason R]                           has HASH; enforces the autonomy dial when --by is not the operator
  quartermaster tap links <bead>                       signed one-time links (options + free text) that answer
                                                       the bead's prompt or needs_me question as the operator when tapped
                                                       from an allowed phone (needs [tap] enabled; the ticker
                                                       serves them, and adds them to the prompt's or question's
                                                       inbox event)
  quartermaster tap url                                bookmarkable Tailnet Web Inbox URL (/inbox) when [tap]
                                                       is enabled and Tailscale resolves (fails closed otherwise)
  quartermaster tap serve                              run the tap endpoint in the foreground (the ticker
                                                       runs it too when [tap] is on, unless [tap] standalone
                                                       hands it to tap service)
  quartermaster tap passkey enroll|list|revoke         enroll (interactive TTY), list, or revoke W3C WebAuthn
                                                       passkeys for opt-in Tailscale HTTPS self-host /desk access
  quartermaster gate plan <file|-> [--expect op=N,...] print a pulumi preview --json or tofu show -json
                [--target T]                           plan's class on target T (5/6/7 by [autonomy] prod/dev, 8
                                                       delete/replace in prod or stateful, 9 widespread or
                                                       unknown op); exit 0 only for no delete, replace or
                                                       unknown op (and, with --expect, exactly those changes)
  quartermaster plan check <file|->                    classify an execution plan (JSON: bead, steps of op, target,
                                                       args, pre) by its highest step, store it under its SHA-256
                                                       digest and approve it for 1h if the bead's level reaches it;
                                                       else exit nonzero naming the digest for the operator
  quartermaster plan approve <digest> --by <op> [--for D]
                                                       operator's approval of a checked plan (default 1h)
  quartermaster plan status <digest>                   a checked plan, its classes, its approval and its run
  quartermaster plan run <file|->                      send a plan to the executor on its bead's socket
                                                       ($QUARTERMASTER_EXEC_SOCKET): checked unless approved, then
                                                       run step by step; exit 0 only when every step is done
  quartermaster plan resume <digest>                   the executor continues a stopped plan (after the operator approves it)
  quartermaster card ask <bead> (--file F | --question Q --option A --option B --class N [...])
                                                       write a structured question card, mirror QUESTION:/OPTIONS:/CLASS:, set needs_me
  quartermaster card milestone <bead> --phase P --summary S [--status info|ok|warn|blocked] [...]
                                                       append a structured milestone record and MILESTONE note
  quartermaster card show <bead> [--json]              inspect a bead's active/stale question card and milestones
  quartermaster card list [--json]                     list beads with structured question cards or milestones
  quartermaster workflow list-templates [--json]       list built-in durable rollout workflow templates
  quartermaster workflow start <bead> (--template NAME [--var k=v ...] | --file <spec.json|->)
                                                       start a durable rollout workflow (pr-merge-verify, iac-rollout, or custom spec)
  quartermaster workflow status [<id|bead>] [--json]   show workflow status and step history
  quartermaster workflow advance|resume <id> [--json]  idempotently advance or crash-resume a workflow
  quartermaster workflow approve <id> --step N --by <op> [--for 1h]
                                                       record a digest-bound operator approval for a waiting step and resume
  quartermaster workflow cancel <id> [--reason R]      cancel an active workflow
  quartermaster job submit [--key K] [--by WHO] [--why W] [--json] -- <VERB> [<target> ...]
                                                       durably enqueue an async coordinator request; returns job ID immediately
  quartermaster job status|result|cancel <id> [--json] inspect a job's state, fetch its qm-status result, or cancel before execution
  quartermaster job list [--bead B] [--state S] [--json]
                                                       list recent async jobs (newest first) with age; needs no daemon
  quartermaster executor run|install|uninstall|status  the daemon that runs approved plans, durably; install sets
                                                       up its systemd user unit; it resumes unfinished plans on start
  quartermaster run -- gh|pulumi|tofu <args>           what the shims on a worker's PATH run: gh pr merge, gh api
                                                       PUT .../pulls/N/merge, pulumi up and tofu apply go to the
                                                       executor as a plan (applies from a clean checkout of the
                                                       worktree's commit); other subcommands run the real tool
  quartermaster bd-proxy --host NAME [--bd PATH]       authorized_keys forced command: serve a worker host's
                                                       compat bd request (SSH_ORIGINAL_COMMAND) against the Postgres store
  quartermaster version

K is the agent kind: claude, codex, muse, pi or agy; dispatch and focus also take auto.
WHO is who decided: coordinator (the default), worker (close) or human (or configured operator). Without --by human, dispatch, resume,
stale --release and answer refuse a step above the bead's autonomy level and note
the ones they take ("AUTO: [coordinator L4 C3] ..."). The delegated background
coordinator (QUARTERMASTER_LAYER=exec) can never pass the operator as WHO, run
focus or board, or change the autonomy dial: every goal reaches it relayed.
`

func main() {
	// flatcircle, kelpie and shepherd are old names, kept as deprecated aliases
	// for the transition; qm is a short alias and says nothing.
	if msg := aliasNotice(os.Args[0]); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
	}
	if err := run(os.Args[1:]); err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			if ee.err != nil {
				fmt.Fprintln(os.Stderr, "quartermaster:", ee.err)
			}
			os.Exit(ee.code)
		}
		fmt.Fprintln(os.Stderr, "quartermaster:", err)
		os.Exit(1)
	}
}

// exitError ends the process with code instead of 1, printing err first
// when set: how a command whose exit status carries an outcome (coordinator
// ask --wait) reports it.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

func (e *exitError) Unwrap() error { return e.err }

// aliasNotice is the deprecation notice for a binary run under an old name,
// "" for quartermaster or qm.
func aliasNotice(argv0 string) string {
	name := filepath.Base(argv0)
	if !isLegacyName(name) {
		return ""
	}
	return fmt.Sprintf("%s is now %s; the %s name is deprecated and will be removed", name, toolName, name)
}

// interspersed lets flags follow positional arguments (dispatch <bead> --agent codex).
func interspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	return pos, nil
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Print(helpText()) // cmdregistry.go
		return nil
	}
	// version and help need no config, so they work right after install.
	switch args[0] {
	case "version", "--version", "-V":
		fmt.Println("quartermaster", version)
		return nil
	case "help", "--help", "-h":
		fmt.Print(helpText())
		return nil
	case "run":
		// What a shim runs; its argv is the tool's, so no flag parsing.
		return runCmd(args[1:], liveShimRun())
	}
	// gate works without a config: the default [autonomy] has no prod
	// patterns, so every target is production.
	if args[0] == "gate" {
		fs := flag.NewFlagSet("gate", flag.ContinueOnError)
		expect := fs.String("expect", "", "the expected changes, op=count pairs (create=2,update=1)")
		target := fs.String("target", "", "the stack, workspace or environment the plan applies to")
		pos, err := interspersed(fs, args[1:])
		if err != nil {
			return err
		}
		cfg, err := loadConfig()
		if err != nil && !errors.Is(err, errNoRepo) {
			cfg = defaultConfig()
		}
		return gateCmd(pos, *expect, *target, cfg.Autonomy, os.Stdin, os.Stdout)
	}
	// bd-proxy is sshd's forced command: no directory migration and nothing
	// but bd's own output on stdout.
	if args[0] == "bd-proxy" {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		return bdProxy(cfg, args[1:])
	}
	// Inert `quartermaster work` invocations (read-only get|list|wait|help and
	// refused/disabled subcommands) run before migrateDirs() so they never
	// rename/symlink legacy dirs and work without a configured repo, while still
	// enforcing layer2OperatorFence (work_cmd.go).
	if isReadOnlyWorkBypass(args) {
		return runReadOnlyWorkBypass(args)
	}
	// The activity feed needs no repo, config or directory migration, and
	// emit runs inside harness hooks: it always exits 0 within its timeout
	// and leaves its store handles to process exit (activity.go).
	if isActivityInvocation(args) {
		if len(args) > 1 && args[1] == "emit" {
			activityEmit(activityEmitEnv{Stdin: os.Stdin, Getenv: os.Getenv}, args[2:])
			return nil
		}
		defer closeRuntimeStores()
		return activityCmd(os.Stdin, os.Stdout, os.Getenv, args[1:])
	}
	defer closeRuntimeStores()
	for _, msg := range migrateDirs() {
		fmt.Fprintln(os.Stderr, "quartermaster:", msg)
	}
	cfg, err := loadConfig()
	// configure is how a first-time install gets its config; job reads and
	// submissions operate on stateDir() and can run without a configured repo.
	if err != nil {
		if errors.Is(err, errNoRepo) && len(args) > 0 && args[0] == "job" {
			cfg = defaultConfig()
		} else if errors.Is(err, errNoRepo) && len(args) > 0 && (args[0] == "roles" || args[0] == "autoresearch") {
			// keep cfg so configured [roles.<name>] and [autoresearch] entries still apply
		} else if errors.Is(err, errNoRepo) && (isWorkInvocation(args) || isFrictionInvocation(args) || isStoreInvocation(args) || isTaskStoreInvocation(cfg, args, os.Getenv) || isQueryInvocation(args)) {
			// keep cfg so configured operator name, [store], [repos], and [repo_prefixes] still apply
		} else if !(errors.Is(err, errNoRepo) && len(args) > 0 && args[0] == "configure") {
			return err
		}
	}
	// Layer 2 hears the operator only through the desk session: nothing it
	// runs may claim the operator's authority (layer2fence.go).
	if err := layer2OperatorFence(cfg, os.Getenv, args); err != nil {
		return err
	}
	h := newHerdr()
	if args[0] == "watch" {
		return watchCmd(cfg, liveWatchEnv(cfg, h.on(cfg.coordSocket())), args[1:], os.Stdout)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "card":
		return cardCmd(cfg, liveCardEnv(), rest, os.Stdin, os.Stdout)
	case "workflow":
		return workflowCmd(cfg, liveWorkflowEnv(cfg), rest, os.Stdin, os.Stdout)
	case "job":
		return jobCmd(cfg, liveJobEnv(cfg, h.on(cfg.coordSocket()), nil, nil, time.Time{}, nil), rest, os.Stdout)
	case "snooze":
		return snoozeCmd(cfg, liveSnoozeEnv(cfg), rest, os.Stdout)
	case "inbox-runner":
		return inboxRunnerCmd(cfg, liveInboxRunnerEnv(cfg, h.on(cfg.coordSocket()), nil), rest, os.Stdout)
	case "notify":
		return notifyCmd(cfg, liveNotifyEnv(cfg, nil), rest, os.Stdout)
	case "review":
		return reviewCmd(cfg, liveReviewLoopEnv(cfg, h), rest, os.Stdin, os.Stdout)
	case "council":
		return councilCmd(cfg, liveCouncilEnv(cfg, h, nil), rest, os.Stdin, os.Stdout)
	case "rollout":
		return rolloutCmd(cfg, liveRolloutChainEnv(cfg), rest, os.Stdout)
	case "shift":
		return shiftCmd(cfg, liveShiftEnv(cfg, h), rest, os.Stdout)
	case "autoresearch":
		return autoresearchCmd(cfg, rest, os.Stdout)
	case "schedule":
		return scheduleCmd(cfg, liveScheduleEnv(cfg, h.on(cfg.coordSocket())), rest, os.Stdout)
	case "distill":
		return distillCmd(cfg, liveDistillEnv(cfg), rest, os.Stdout)
	case "tap":
		if c, ok := lookupSubcommand(cmd, rest); ok { // cmdregistry.go
			return runRegisteredCommand(cfg, h, cmd+" "+rest[0], c, rest[1:])
		}
		return tapCmd(cfg, livePromptEnv(cfg, h.on(cfg.coordSocket())), rest)
	case "ticker":
		if c, ok := lookupSubcommand(cmd, rest); ok { // cmdregistry.go
			return runRegisteredCommand(cfg, h, cmd+" "+rest[0], c, rest[1:])
		}
	case "coordinator":
		if c, ok := lookupSubcommand(cmd, rest); ok { // cmdregistry.go
			return runRegisteredCommand(cfg, h, cmd+" "+rest[0], c, rest[1:])
		}
		if len(rest) > 0 && coordinatorSubcommands[rest[0]] {
			return coordinatorSubCmd(cfg, liveCoordinatorCLIEnv(cfg, h), rest, os.Stdout)
		}
	case "desk":
		if c, ok := lookupSubcommand(cmd, rest); ok { // cmdregistry.go
			return runRegisteredCommand(cfg, h, cmd+" "+rest[0], c, rest[1:])
		}
		if len(rest) > 0 && deskSubcommands[rest[0]] {
			return deskSubCmd(cfg, liveCoordinatorCLIEnv(cfg, h), rest, os.Stdout)
		}
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			return errUnknownDeskCommand(rest[0]) // before reply's flags fail to parse
		}
	default:
		// A registered command parses its own flags (cmdregistry.go); none
		// shares a name with a command below.
		if c, ok := lookupCommand(cmd); ok {
			return runRegisteredCommand(cfg, h, cmd, c, rest)
		}
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	kind := fs.String("agent", "", "agent kind: claude, codex, muse, pi, agy or auto; coordinator, desk: the kind it starts, if it starts one")
	roleFlag := fs.String("role", "", "dispatch, focus: worker role (implementer, reviewer, investigator, rollout, autoresearch, or configured [roles.<name>])")
	rolloutTargetFlag := fs.String("rollout-target", "", "dispatch: attach (or reuse) a dependent role:rollout bead targeting this environment or stack")
	maxIterFlag := fs.Int("max-iterations", 0, "dispatch (role:autoresearch): maximum experiment iterations (bounded by [autoresearch] max_iterations_cap)")
	spendFlag := fs.String("spend", "", "dispatch (role:autoresearch): estimated campaign spend in USD for autonomy spend-dial gating")
	harnessDirFlag := fs.String("harness-dir", "", "dispatch (role:autoresearch): source directory containing pinned .auto/ harness files")
	var freezeFlags stringListFlag
	fs.Var(&freezeFlags, "freeze", "dispatch (role:autoresearch): repo-relative file, dir, or glob frozen from edits (repeatable)")
	backend := fs.String("backend", "", "dispatch, resume: herdr (default) or pi-rpc (local, headless)")
	focus := fs.Bool("focus", false, "focus the new workspace")
	repoFlag := fs.String("repo", "", "configure: the repository quartermaster works in, written to config.toml if it has none")
	forgeFlag := fs.String("forge", "", "configure: git forge mode (github, auto, or none); auto-detected when omitted")
	trackerFlag := fs.String("tracker", "", "configure: external issue tracker (none or linear); defaults to none")
	branchPrefixFlag := fs.String("branch-prefix", "", "configure: worker branch prefix (e.g. alice/); auto-detected from OS/git user when omitted")
	operatorFlag := fs.String("operator", "", "configure: human operator name for audit notes and --by checks (defaults to human)")
	force := fs.Bool("force", false, "resolve even if the bead is open, its agent is working or its worktree is dirty; dispatch despite missing needs: or held lock: labels")
	hostFlag := fs.String("host", "", "dispatch: the worker host to run on")
	sinceFlag := fs.String("since", "24h", "report window: Nh, Nd or YYYY-MM-DD")
	yes := fs.Bool("yes", false, "sweep/rpc maintenance: apply safe cleanup; verify: act on the verdicts")
	maxBytes := fs.Int64("max-bytes", 0, "rpc retain: event log budget in bytes; 0 uses [rpc_retention] event_bytes")
	days := fs.Int("days", 7, "stale: untouched for at least this many days")
	release := fs.Bool("release", false, "stale: set each stale claim back to open")
	deliver := fs.String("deliver", defaultDeliver(), "digest: where to send it: desktop, slack, stdout, none (comma-separated)")
	always := fs.Bool("always", false, "digest: notify even when nothing changed and nothing needs you")
	peekFlag := fs.Bool("peek", false, "catchup: do not advance the since-last-check cursor")
	compactFlag := fs.Bool("compact", false, "context: compact output under 4KB")
	sectionFlag := &sectionList{}
	fs.Var(sectionFlag, "section", "context: sections to render: summary,autonomy,inbox,threads,linear,next,ready (comma-separated, repeatable)")
	actionFlag := fs.String("action", "", "autonomy check: the kind of step, from the action table (merge, apply, ...)")
	classFlag := fs.Int("class", -1, "autonomy check: the step's impact class, 0-9; answer: the class of the command the answer releases")
	targetFlag := fs.String("target", "", "autonomy check: the stack or environment an apply, deploy or rollout lands on")
	amountFlag := fs.String("amount", "", "autonomy check: a spend's estimated cost in US dollars, one charge (40) or per month (300/month)")
	forFlag := fs.Duration("for", 0, "autonomy level: how long a level 8 or 9 lease lasts (8 defaults to 4h); plan approve: how long the approval lasts (default 1h)")
	expect := fs.String("expect", "", "answer: the hash of the prompt or needs_me question being answered")
	questionFlag := fs.Bool("question", false, "answer: answer a bead's structured needs_me QUESTION/OPTIONS note instead of a live pane approval prompt")
	probeFlag := fs.Bool("probe", false, "autonomy check: read-only check that never journals or counts toward the circuit breaker")
	questionsFlag := fs.Bool("questions", false, "inbox: list live approval prompts and needs_me OPTIONS questions")
	queueFlag := fs.Bool("queue", false, "board: open directly in the Needs You Decision Queue")
	decisionFlag := fs.String("decision", "", "board: open the Decision Queue on one exact pending question by its opaque dec-<12 hex> id; navigation only, nothing is selected or sent")
	jsonFlag := fs.Bool("json", false, "context, digest, inbox, show, memory, roles: emit JSON output")
	reasonFlag := fs.String("reason", "", "close: what shipped and how it was verified")
	handoffFlag := fs.Bool("handoff", false, "coordinator: record a handoff for the next coordinator; never stops the running one")
	handoffShowFlag := fs.Bool("handoff-show", false, "coordinator: print the latest coordinator handoff record")
	notesFileFlag := fs.String("notes-file", "", "coordinator --handoff: the outgoing coordinator's notes (Part B), or - for stdin")
	directFlag := fs.Bool("direct", false, "coordinator: open or focus the coordinator in its home, whatever coordinator_mode says; desk ([desk] daemon = true): open the in-process desk session instead of attaching to the background daemon")
	noStartFlag := fs.Bool("no-start", false, "desk ([desk] daemon = true): attach to the background desk daemon without starting it if stopped")
	execFlag := fs.Bool("exec", false, "coordinator (delegated mode): focus a running Layer 2, or show quartermaster-exec's status and transcript tail, without starting it")
	viewFlag := fs.String("view", contextViewAuto, "context: desk, exec or auto (desk in delegated mode from the desk session, else exec)")
	by := fs.String("by", "coordinator", "dispatch, focus, resume, stale --release, answer, close: who decided; anyone other than the operator needs the bead's autonomy level to reach the step's class")
	notAfterFlag := fs.String("not-after", "", "tell: RFC 3339 time after which the message is dropped undelivered; it is held until the worker is at rest")
	factsFlag := fs.String("facts-valid-until", "", "tell: RFC 3339 time the message's facts hold until, shown in its header")
	urgencyFlag := fs.String("urgency", "", "tell: next_turn (the default) or interrupt (steer the running turn of a native-RPC worker, or of a pi worker whose control socket offers it, if the steer autonomy check passes)")
	keyFlag := fs.String("key", "", "tell: idempotency key; the same key and message is sent once")
	pos, err := interspersed(fs, rest)
	if err != nil {
		return err
	}
	switch cmd {
	case "coordinator":
		if *handoffFlag || *handoffShowFlag || *notesFileFlag != "" {
			o := coordinatorHandoffOpts{Handoff: *handoffFlag, Show: *handoffShowFlag, NotesFile: *notesFileFlag, Reason: *reasonFlag, JSON: *jsonFlag}
			return coordinatorHandoffCmd(cfg, liveCoordinatorHandoffEnv(cfg, h.on(cfg.coordSocket())), o, os.Stdin, os.Stdout)
		}
		if len(pos) > 0 && coordinatorSubcommands[pos[0]] {
			return fmt.Errorf("put flags after the subcommand: quartermaster coordinator %s [flags]", pos[0])
		}
		if len(pos) > 0 {
			return fmt.Errorf("unknown coordinator command %q (status, ask or reply; the desk session opens with `quartermaster desk`)", pos[0])
		}
		if *directFlag && *execFlag {
			return errors.New("coordinator: --direct and --exec are exclusive")
		}
		if *execFlag {
			return coordinatorExecCmd(cfg, liveCoordinatorCLIEnv(cfg, h), os.Stdout)
		}
		open := openCoordinator
		if *directFlag {
			open = func(cfg Config, h Herdr, kind string) (string, error) {
				return coordinatorDirectCmd(cfg, h, liveCoordinatorCLIEnv(cfg, h), kind)
			}
		}
		msg, err := open(cfg, h, *kind)
		if err != nil {
			h.Notify("quartermaster: coordinator failed", err.Error())
			return err
		}
		fmt.Println(msg)
	case "desk":
		return deskOpenCmd(cfg, h, *kind, *directFlag, *noStartFlag, pos, fs)
	case "dispatch":
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster dispatch <bead> [--agent claude|codex|muse|pi|agy] [--role R] [--rollout-target T] [--max-iterations N] [--spend USD] [--harness-dir DIR] [--freeze PATH] [--focus] [--host H] [--force]")
		}
		if err := taskOwnershipFence(os.Getenv, "dispatch", pos[0]); err != nil {
			return err
		}
		msg, err := dispatch(cfg, h, pos[0], DispatchOpts{
			Kind:          *kind,
			Role:          *roleFlag,
			RolloutTarget: *rolloutTargetFlag,
			Backend:       *backend,
			Focus:         *focus,
			Host:          *hostFlag,
			Force:         *force,
			By:            *by,
			MaxIterations: *maxIterFlag,
			SpendUSD:      *spendFlag,
			HarnessDir:    *harnessDirFlag,
			FrozenPaths:   freezeFlags,
		})
		if err != nil {
			return err
		}
		fmt.Println(msg)
	case "roles":
		return rolesCmd(cfg, pos, *jsonFlag, os.Stdout)
	case "headless":
		return headlessCmd(cfg, pos, *by, os.Stdout)
	case "rpc":
		if len(pos) > 0 && (pos[0] == "retain" || pos[0] == "cleanup") {
			if *force {
				return errors.New("RPC maintenance has no force override")
			}
			return rpcMaintenanceCmd(cfg, pos, *by, *yes, *maxBytes, os.Stdout)
		}
		return rpcCmd(cfg, pos, *by, os.Stdout)
	case "host":
		if len(pos) != 1 || pos[0] != "list" {
			return fmt.Errorf("usage: quartermaster host list")
		}
		fmt.Print(hostList(cfg))
	case "focus":
		id := ""
		if len(pos) > 0 {
			id = pos[0]
		} else if id, err = clipboardBead(); err != nil {
			h.Notify("quartermaster: no bead", err.Error())
			return err
		}
		msg, err := focusBead(cfg, h, id, *kind, *roleFlag) // focus is the operator's key, never the coordinator's
		if err != nil {
			h.Notify("quartermaster: "+id, err.Error())
			return err
		}
		h.Notify("quartermaster: "+id, msg)
		fmt.Println(msg)
	case "context":
		if len(pos) > 0 {
			return fmt.Errorf("usage: quartermaster context [--view desk|exec|auto] [--compact] [--section %s] [--json]", strings.Join(contextSectionNames, ","))
		}
		view, err := resolveContextView(cfg, *viewFlag, os.Getenv, os.Getwd)
		if err != nil {
			return err
		}
		if view == contextViewDesk {
			if sectionFlag.set {
				return errors.New("context --section picks sections of the exec view; the desk view always has its three (Needs Your Decision, Delegations, Fleet Snapshot)")
			}
			return deskContextCmd(cfg, *jsonFlag, os.Stdout)
		}
		sections, err := parseContextSections(sectionFlag.values, sectionFlag.set)
		if err != nil {
			return err
		}
		var (
			st           TickerState
			threads      []Thread
			allBeads     []Bead
			haveAllBeads bool
			next         []Bead
			ready        []Bead
			inbox        []InboxItem
			wt           map[string]bool
		)
		if sections.has(ctxSummary) || sections.has(ctxThreads) || sections.has(ctxLinear) {
			st = loadState()
			t := newTicker(cfg, log.New(os.Stderr, "", 0))
			now := time.Now()
			// The ticker refreshes PRs; context reads its last pass unless it is down.
			if runningPID() != 0 {
				st.LastGH = now
			}
			threads, allBeads, _, _, _, _, _, err = t.gatherAll(&st, now)
			if err != nil {
				return err
			}
			haveAllBeads = true
			if sections.has(ctxThreads) && !*compactFlag {
				wt = worktreed(cfg, h, threads, st.PRs)
			}
		}
		needNext := sections.has(ctxNext) || sections.has(ctxReady) || (sections.has(ctxSummary) && !*compactFlag)
		needReady := sections.has(ctxReady) || (sections.has(ctxSummary) && !*compactFlag)
		if needNext || needReady {
			if !haveAllBeads {
				if needReady {
					if all, nerr := (Beads{}).NonClosed(); nerr == nil {
						allBeads = all
						haveAllBeads = true
					}
				} else {
					next, _ = Beads{}.Next()
				}
			}
			if haveAllBeads {
				if needNext {
					next = deriveNextBeads(allBeads)
				}
				if needReady {
					ready = deriveReadyBeads(allBeads, 30)
				}
			}
		}
		if sections.has(ctxInbox) {
			inbox, _ = readInbox()
		}
		out, err := renderContextWith(cfg, threads, next, ready, inbox, st, wt, time.Now(), ContextOptions{
			Compact:  *compactFlag,
			Sections: sections,
			JSON:     *jsonFlag,
		})
		if err != nil {
			return err
		}
		fmt.Print(out)
	case "show":
		return showCmd(cfg.readBeads().Show, pos, *jsonFlag, os.Stdout)
	case "memory":
		return memoryCLI(cfg, liveTaskEnv(commandEnv{Cfg: cfg, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv}), pos, *jsonFlag) // task_cmd.go
	case "catchup":
		if len(pos) > 0 {
			return fmt.Errorf("usage: quartermaster catchup [--peek] [--json]")
		}
		return runCatchup(cfg, *jsonFlag, *peekFlag, os.Stdout)
	case "report":
		now := time.Now()
		since, err := parseSince(*sinceFlag, now)
		if err != nil {
			return err
		}
		r, err := gatherReport(cfg, since)
		if err != nil {
			return err
		}
		fmt.Print(renderReport(r, now))
	case "digest":
		sub := ""
		if len(pos) > 0 {
			sub = pos[0]
		}
		switch sub {
		case "":
			return runDigest(cfg, *deliver, *always, *jsonFlag, os.Stdout)
		case "show":
			return showDigest(cfg)
		case "install":
			lines, err := digestInstall(cfg, userUnitDir(), exec.LookPath, systemctlUser)
			fmt.Print(strings.Join(append(lines, ""), "\n"))
			return err
		case "uninstall":
			lines, err := digestUninstall(userUnitDir(), systemctlUser)
			fmt.Print(strings.Join(append(lines, ""), "\n"))
			return err
		default:
			return fmt.Errorf("usage: quartermaster digest [show|install|uninstall] [--deliver desktop,slack,stdout,none] [--always] [--json]")
		}
	case "inbox":
		return inboxCmd(cfg, h, pos, *questionsFlag, *jsonFlag, os.Stdout, os.Stderr)
	case "resolve":
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster resolve <bead> [--force]")
		}
		msg, err := resolve(cfg, h, pos[0], *force)
		if err != nil {
			return err
		}
		fmt.Println(msg)
		if cfg.Reaper.reapOnClose() {
			reapClosedBeadPanes(cfg, h.on(cfg.coordSocket()), pos[0], os.Stderr)
		}
	case "close":
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster close <bead> --reason \"...\" [--by worker|coordinator|%s]", cfg.operatorName())
		}
		if err := taskOwnershipFence(os.Getenv, "close", pos[0]); err != nil {
			return err
		}
		// Under authoritative_v2, only Path 1 human close (empty or operator --by)
		// fails closed here; Path 2 standalone local verifier close (--by worker|coordinator)
		// continues into closeBead.
		if cfg.isAuthoritativeV2() && (strings.TrimSpace(*by) == "" || cfg.isOperator(*by)) {
			return qmpExit(authorityUnprovisionedErr(waitauthority.ScopeHumanEval), *jsonFlag, os.Stdout)
		}
		if err := closeBead(cfg, liveCloseEnv(cfg), pos[0], *reasonFlag, *by, os.Stdout); err != nil {
			return err
		}
		if cfg.Reaper.reapOnClose() {
			reapClosedBeadPanes(cfg, h.on(cfg.coordSocket()), pos[0], os.Stderr)
		}
		return nil
	case "sweep":
		return sweep(cfg, liveSweepEnv(h), *yes, os.Stdout)
	case "resume":
		lines, err := resumeWithBackend(cfg, h, pos, *kind, *backend, *by)
		fmt.Print(strings.Join(append(lines, ""), "\n"))
		return err
	case "stale":
		lines, err := stale(cfg, h, *days, *release, *by)
		fmt.Print(strings.Join(append(lines, ""), "\n"))
		return err
	case "verify":
		st := loadState()
		loadVerifyStateInto(&st)
		// The ticker's server: a worker running elsewhere isn't seen otherwise,
		// and its bead would look unattended.
		lines, err := verifyPass(cfg, liveVerifyEnv(cfg, h.on(cfg.coordSocket())), &st, pos, *yes, time.Now())
		fmt.Print(strings.Join(append(lines, ""), "\n"))
		if *yes && !errors.Is(err, errBudget) {
			if serr := saveVerifyState(st); serr != nil {
				return serr
			}
			if serr := saveCoreState(st); serr != nil {
				return serr
			}
		}
		return err
	case "autonomy":
		o := autonomyOpts{Class: *classFlag, Action: *actionFlag, Target: *targetFlag, Amount: *amountFlag, For: *forFlag, Probe: *probeFlag}
		return autonomyCmd(cfg, liveAutonomyEnv(cfg, h.on(cfg.coordSocket())), pos, o, os.Stdout)
	case "plan":
		return planCmd(cfg, Beads{}.Show, pos, *by, *forFlag, os.Stdin, os.Stdout)
	case "executor":
		if len(pos) != 1 {
			return errors.New("usage: quartermaster executor run|install|uninstall|status")
		}
		return executorCmd(cfg, pos[0], os.Stdout)
	case "prompt":
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster prompt <bead>")
		}
		out, err := showPrompt(livePromptEnv(cfg, h.on(cfg.coordSocket())), pos[0])
		if err != nil {
			return err
		}
		fmt.Print(out)
	case "tell":
		if len(pos) != 2 {
			return fmt.Errorf("usage: quartermaster tell <bead> <text> [--not-after T] [--facts-valid-until T] [--urgency next_turn|interrupt] [--key K]")
		}
		if err := taskOwnershipFence(os.Getenv, "tell", pos[0]); err != nil {
			return err
		}
		if o := (messageSendOpts{Bead: pos[0], Text: pos[1], NotAfter: *notAfterFlag, FactsValidUntil: *factsFlag, Urgency: *urgencyFlag, Key: *keyFlag, By: *by}); tellMessageFlagged(o) {
			return tellMessageCmd(liveMessageEnv(cfg, h.on(cfg.coordSocket())), o, *jsonFlag, os.Stdout) // messages.go
		}
		msg, err := tellCmd(cfg, h.on(cfg.coordSocket()), Beads{}.Show, pos[0], pos[1])
		if err != nil {
			return err
		}
		fmt.Println(msg)
	case "answer":
		if len(pos) != 2 {
			return fmt.Errorf("usage: quartermaster answer <bead> <choice> --expect <hash> [--question] [--by coordinator|inbox-runner|%s] [--class N] [--reason R]", cfg.operatorName())
		}
		if cfg.isAuthoritativeV2() {
			return qmpExit(authorityUnprovisionedErr(waitauthority.ScopeHumanChoice), *jsonFlag, os.Stdout)
		}
		var (
			msg string
			err error
		)
		if *questionFlag && pos[0] != layer2Target {
			msg, err = answerNeedsMeBy(livePromptEnv(cfg, h.on(cfg.coordSocket())), pos[0], pos[1], "", *expect, *by, "cli", *reasonFlag, *classFlag)
		} else {
			msg, err = answerPrompt(livePromptEnv(cfg, h.on(cfg.coordSocket())), pos[0], pos[1], *expect, *by, *classFlag)
		}
		if msg != "" {
			fmt.Println(msg)
		}
		return err
	case "board":
		return runBoardWithOpts(cfg, boardRunOpts{Queue: *queueFlag, Decision: *decisionFlag})
	case "action":
		// Plugin actions: open one of this plugin's panes.
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster action board|digest")
		}
		return h.OpenPane(pos[0])
	case "ticker":
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster ticker run|start|stop|status|notifications|service")
		}
		switch pos[0] {
		case "run":
			return tickerRun(cfg)
		case "start":
			return tickerStart(cfg)
		case "stop":
			return tickerStop()
		case "status":
			tickerStatus(cfg)
		case "notifications":
			return desktopNotifications(os.Stdout)
		default:
			return fmt.Errorf("unknown ticker command %q", pos[0])
		}
	case "tick":
		var store tickerStateStore
		st := store.load()
		t := newTicker(cfg, log.New(os.Stderr, "", log.LstdFlags))
		if err := t.once(&st); err != nil {
			return err
		}
		_, err := store.save(st)
		return err
	case "router":
		return routerCmd(cfg, pos, os.Stdout)
	case "startup":
		// Herdr runs this when the plugin loads. Views don't survive a server
		// restart, so the view is set again here.
		if err := setView(socketRPC{herdrSocket()}); err != nil {
			fmt.Fprintln(os.Stderr, "quartermaster: agent view:", err)
		}
		return tickerStart(cfg)
	case "configure":
		opts := configureOpts{
			Repo:         *repoFlag,
			Forge:        *forgeFlag,
			Tracker:      *trackerFlag,
			Agent:        *kind,
			BranchPrefix: *branchPrefixFlag,
			Operator:     *operatorFlag,
		}
		lines, err := configure(cfg, opts)
		fmt.Print(strings.Join(append(lines, ""), "\n"))
		// Run as a plugin action, stdout only reaches herdr's plugin log.
		if os.Getenv("HERDR_PLUGIN_CONTEXT_JSON") != "" {
			if err != nil {
				h.Notify("quartermaster: setup failed", err.Error())
			} else {
				h.Notify("quartermaster: set up", strings.Join(lines, "\n"))
			}
		}
		return err
	case "unconfigure":
		if err := tickerStop(); err != nil {
			return err
		}
		if err := unconfigure(socketRPC{herdrSocket()}, h.Agents, h.ClearState); err != nil {
			return err
		}
		fmt.Println("agent view and sidebar tokens removed")
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, strings.TrimSpace(helpText()))
	}
	return nil
}

// cliCloseAuthoritative wires CLI close through ApplyWait with trusted
// environment-derived ingress context. A non-exec local worker claiming
// --by human without separate-custody operator capability fails closed (503/403).
func cliCloseAuthoritative(
	ctx context.Context,
	cfg Config,
	auth *AuthoritativeIngress,
	getenv func(string) string,
	by string,
	req AuthoritativeCloseRequest,
) (*waitauthority.CloseBeadResponse, error) {
	if req.Mode == "" {
		if by == "" || cfg.isOperator(by) {
			req.Mode = waitauthority.CloseModeDirectHumanEval
		} else {
			req.Mode = waitauthority.CloseModeStandaloneVerifier
		}
	}
	if req.WriterKind == "" {
		if by == "" || cfg.isOperator(by) {
			req.WriterKind = "operator"
		} else {
			req.WriterKind = strings.TrimSpace(by)
		}
	}
	if !req.Ingress.Authenticated {
		req.Ingress = LocalIngressContextFromEnv(cfg, getenv, by, "", "", false, nil)
	}
	return closeBeadViaAuthority(ctx, auth, req)
}

// cliAnswerAuthoritative wires CLI human_choice answers through ApplyWait
// binding disposition, choice_tag, option_id_or_text_digest, comment_present,
// and comment_digest verbatim.
func cliAnswerAuthoritative(
	ctx context.Context,
	cfg Config,
	auth *AuthoritativeIngress,
	getenv func(string) string,
	by string,
	mirrorEnv *promptEnv,
	req AuthoritativeChoiceRequest,
) (*waitauthority.CommitHumanChoiceResponse, error) {
	if !req.Ingress.Authenticated {
		req.Ingress = LocalIngressContextFromEnv(cfg, getenv, by, "", "", false, nil)
	}
	return answerNeedsMeAuthoritative(ctx, auth, mirrorEnv, req)
}

// cliSupersedeAuthoritative wires CLI operator supersede through ApplyWait.
func cliSupersedeAuthoritative(
	ctx context.Context,
	cfg Config,
	auth *AuthoritativeIngress,
	getenv func(string) string,
	by string,
	req AuthoritativeSupersedeRequest,
) (*waitauthority.CommitHumanChoiceResponse, error) {
	if !req.Ingress.Authenticated {
		req.Ingress = LocalIngressContextFromEnv(cfg, getenv, by, "", "", false, nil)
	}
	return supersedeDecisionAuthoritative(ctx, auth, req)
}

// cliWithdrawAuthoritative wires CLI operator withdraw through ApplyWait.
func cliWithdrawAuthoritative(
	ctx context.Context,
	cfg Config,
	auth *AuthoritativeIngress,
	getenv func(string) string,
	by string,
	req AuthoritativeWithdrawRequest,
) (*waitauthority.CommitHumanChoiceResponse, error) {
	if !req.Ingress.Authenticated {
		req.Ingress = LocalIngressContextFromEnv(cfg, getenv, by, "", "", false, nil)
	}
	return withdrawDecisionAuthoritative(ctx, auth, req)
}

// cliRanAuthoritative wires CLI RAN: human_command_report through ApplyWait.
func cliRanAuthoritative(
	ctx context.Context,
	cfg Config,
	auth *AuthoritativeIngress,
	getenv func(string) string,
	by string,
	mirrorEnv *promptEnv,
	req AuthoritativeCommandReportRequest,
) (*waitauthority.CommitCommandReportResponse, error) {
	if !req.Ingress.Authenticated {
		req.Ingress = LocalIngressContextFromEnv(cfg, getenv, by, "", "", false, nil)
	}
	return reportCommandAuthoritative(ctx, auth, mirrorEnv, req)
}
