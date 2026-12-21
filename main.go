package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// version is set from the release tag at build time.
var version = "dev"

const usage = `quartermaster — one coordinator, a worktree and agent per task, tasks as the only record.
qm is a short alias: qm context is quartermaster context.

Usage:
  quartermaster coordinator [--agent K]                open (or focus) the coordinator itself; with coordinator_mode
                                                       = "delegated" that is Layer 2: start it if down, then focus
                                                       its herdr pane or show quartermaster-exec's status and
                                                       transcript tail; never the desk session (quartermaster desk)
  quartermaster coordinator --handoff [--json]         record a coordinator handoff (live state + the outgoing
                [--notes-file F|-] [--reason R]        coordinator's notes) in <state>/handoffs/coordinator.json
                                                       and a needs_me task the next coordinator reads first
  quartermaster coordinator --handoff-show [--json]    print the latest coordinator handoff record
  quartermaster coordinator --direct|--exec            delegated mode: open the coordinator in its home directly,
                                                       or focus a running Layer 2 (quartermaster-exec: status +
                                                       transcript tail) without starting it
  quartermaster coordinator restart [--fresh]          restart a settled delegated pi-rpc session; --fresh hands off open work
  quartermaster coordinator metrics [--since 24h]      task coordinators' waits, turn times, model calls and tokens
                [--json]
  quartermaster coordinator status [--json]            both layers' liveness and directories, active delegations,
                                                       decisions waiting on the operator, the caller's layer
  quartermaster coordinator ask "<goal>" [--task B]    delegated mode: hand Layer 2 a goal (starting it if down);
                [--key K] [--wait[=D]]                 --wait blocks until it parks or finishes (D: 100s): exit 0 done,
                                                       3 blocked, 4 needs_tj, 5 canceled, 6 timeout, 7 parked
  quartermaster coordinator reply <dlg-id> --status S  Layer 2's report: S is parked, done, blocked, needs_tj or
                --summary "..." [--tasks B,...]        canceled; finishing one tells the desk session
  quartermaster desk [--agent K]                       delegated mode: check both layers, start the ticker and
                                                       Layer 2, then open (or focus) the desk session; refuses
                                                       in direct mode (coordinator_mode = "delegated" needed)
  quartermaster desk status [--json]                   the desk session's coordinator status: the same report
  quartermaster desk ask "<goal>" [--task B]           the desk session's coordinator ask: hand Layer 2 a goal,
                [--key K] [--wait[=D]]                 with the same flags and exit codes; after a timeout,
                                                       quartermaster desk wait <dlg-id> waits again
  quartermaster desk action approve owner/repo#N SHA   delegate one exact review to live pi-rpc Layer 2; no wait,
                --key K [--supersedes <dlg-id>]        no authority from text; withdraw via work cancel <dlg-id> --key K
  quartermaster desk ack <id>... [--json]              the desk session acknowledges what it relayed: a delegation's
                                                       results (its dlg- id) or a desk item nothing else clears
                                                       (its event id); never reads or writes the inbox
  quartermaster dispatch <task> [--agent K] [--role R] [--focus]  start a worker on a task (worktree or role dir)
                [--host H] [--force] [--by WHO]        on host H (default: the task's host: label, else
                                                       local); --force ignores needs: and held lock: labels;
                                                       --role selects a built-in or [roles.<name>] role
                [--rollout-target T]                   attach (or reuse) a dependent role:rollout task for target T
                [--max-iterations N] [--spend USD]     role:autoresearch campaign bounds, pinned harness dir, and
                [--harness-dir DIR] [--freeze PATH]    frozen paths (repeatable)
                [--backend herdr|pi-rpc]               opt in to native pi RPC; no default or live sessions change
  quartermaster autoresearch prepare|verify|check-clean|status|hash ...
                                                       prepare/verify pinned SHA-256 harness manifests and clean diffs
  quartermaster shift <task> [--reason R] [--next S]   clean-context shift handoff: record <state>/handoffs/<task>.json
                [--agent K] [--force] [--focus]        and HANDOFF: note, stop at-rest worker pane (preserving git
                [--by WHO] [--json]                    state), and spawn a fresh-context worker on the same dir
  quartermaster shift show <task> [--json]             inspect the latest handoff artifact recorded for a task
  quartermaster roles [--json]                         list built-in and configured [roles.<name>] presets
  quartermaster review request|verdict|status ...      bounded implementer-reviewer ping-pong loop (head-SHA dedup, round cap)
  quartermaster review outcome|experiment ...          grade a round's findings; compare persistent and fresh reviewers
  quartermaster rollout chain|status ...               attach or inspect dependent role:rollout tasks for target environments
  quartermaster rpc status|output|events <task>        inspect a native worker (no Herdr needed); status is plain
                                                       words, --json has the supervisor record
  quartermaster rpc tell <task> <request-id> <text>     idempotent submission/reconciliation; never replays intent
  quartermaster rpc steer <task> <request-id> <text>    explicit running-turn steering; never tell fallback
  quartermaster rpc fork <source> <dest> <entry-id>    prepare a parked independent checkpoint copy; source stopped
  quartermaster rpc fork-status <dest>                inspect durable fork intent/completion; never retry it
  quartermaster rpc receipt <task> <request-id>        reconcile a possibly delivered message, even after exit
  quartermaster rpc cancel|stop|resume <task>          abort queued work; stop (legacy may kill); restore session
  quartermaster rpc stop-graceful <task>              guarded idle-only EOF shutdown; bounded wait, never kill
  quartermaster rpc retain <task> [--max-bytes N] [--yes] preview/apply offline event-log retention
  quartermaster rpc cleanup <task>|--all [--yes]      preview/remove closed, clean, merged native worktrees
                                                       (--json for --all; every one gets its proof or its reason)
  quartermaster rpc prepare <task> <exact-pane>        reserve an idle local pi TUI worker for migration
  quartermaster rpc adopt <task>                      verify old owner exited; start same session parked
  quartermaster rpc handoff-prepare <task> <pane> <json> checkpoint non-pi worker and durable fresh-session context
  quartermaster rpc handoff <task>                    verify source exit; start a fresh pi session parked
  quartermaster rpc activate <task>                   explicitly unpark an adopted/forked, unblocked worker (no prompt)
  quartermaster host list [--json]                     the worker hosts: slots, what each offers, its repos
  quartermaster focus [<task>] [--agent K]             focus the task's worker, else dispatch it
                                                       (no task: read it from the clipboard)
  quartermaster headless enroll|run|pause|takeover|resume|status|watch|reports|ack
                                                       opt-in fenced native coordinator (docs/pi-headless.md)
  quartermaster context [--compact] [--section S,...] [--json]  the coordinator's per-turn digest
                [--view desk|exec|auto]                (S: summary,profiles,inbox,threads,linear,next,ready);
                                                       --view desk is the delegated desk session's three sections
  quartermaster show <task> [--json]                   show one task from the store (read-only)
  quartermaster memory get <key> [--json]              read one stored memory by key (read-only)
  quartermaster memory set <key> <value>|list|delete <key> [--json]
  quartermaster memory report [--since 7d] | replay   what prime offered workers and what they fetched; replay both retrieval rules over the store
                                                       write, list, or delete memories in the Postgres store
  quartermaster memory propose <key> <lesson> [--reason R] [--force]
                                                       propose a lesson the operator has to approve; it
                                                       deduplicates against memories and earlier proposals,
                                                       and nothing is stored as a memory yet
  quartermaster memory proposals|accept <id>|drop <id> --by WHO [--json]
                                                       the proposals waiting, and the operator's one-step
                                                       call on one of them
  quartermaster catchup [--peek] [--json]              what needs you (decidable in place), what was decided
                                                       without you, what changed since your last check, what runs
  quartermaster report [--since 24h|7d|YYYY-MM-DD]     Markdown of what shipped, merged, is in flight, needs you
  quartermaster digest [--deliver T,...] [--always] [--json]    what needs you, what changed since the last run, and the state worth reading;
                                                       writes digest.md, notifies on outcomes, quiet on bookkeeping
                                                       (T: desktop, slack, stdout, none; default desktop; --json writes JSON to stdout)
  quartermaster digest show|install|uninstall          page the last digest; set up or remove the hourly timer
  quartermaster inbox done [<task>|<file>...]          mark inbox items handled (all if none given)
  quartermaster inbox --questions [--json]             list live approval prompts and needs_me OPTIONS questions
  quartermaster notify status [--json]                 inspect configured outbound notification sinks (redacted) and delivery status
  quartermaster notify test [--sink <name>] [--json]   send a synthetic test notification to all configured sinks (or one named sink);
                                                       --desktop [--kind needs-you|problem|done] sends one real card to this machine
  quartermaster notify events [--since N] [--limit N] [--event K,...] [--json]
                                                       inspect the durable notification event feed (read-only)
  quartermaster snooze <task> <duration> [--reason R]  park a needs_me task until duration expires or fresh activity
  quartermaster snooze <task> --clear                  clear an active snooze on a task
  quartermaster snooze [--json]                        list active snoozed tasks
  quartermaster resolve <task> [--force]               remove a finished task's worktree and merged branch;
                                                       --force also removes an open or dirty one
  quartermaster close <task> --reason R [--by WHO]     close a task; one with steps after its merge (rolling-out,
                                                       runs noted) or no PR must first pass a read-only verifier
                                                       against its ## Acceptance criteria; the operator's close skips it
  quartermaster sweep [--yes]                          list finished linked worktrees; --yes removes the safe ones
  quartermaster resume [<task>...] [--agent K]         restart exited agents in their worktrees, continuing
                [--backend herdr|pi-rpc] [--by WHO]    their last conversation (all resumable if none given)
  quartermaster stale [--days N] [--release]           claims with no agent or worktree untouched N days
                [--by WHO]                             (default 7); --release reopens them
  quartermaster verify [<task>...] [--yes]             stale tasks with evidence they are already done; --yes
                                                       closes or flags them like the ticker
  quartermaster board [--queue]                        every open task by state (or --queue for the Needs You
                [--decision <dec-id>]                  decision queue): act on them, tidy up finished work;
                                                       --decision puts the queue cursor on one exact question
  quartermaster ticker run|start|stop|status|notifications  background loop and desktop delivery receipts;
                                                       status --json adds the pid, socket, log and pass stamps
  quartermaster tick                                   one ticker pass in the foreground
  quartermaster router [status|sync]                   inspect Pi virtual-model router chains, seats, thresholds, sync state
                                                       and each provider's budget; sync router.json from config.toml
  quartermaster router set worker|coordinator|routine M...  update ordered Pi router models in config.toml and sync router.json
  quartermaster router pin M|unpin                     route every role to one model, over chains, seats and budget
  quartermaster watch add|list|remove|check ...        manage declarative read-only per-task watches evaluated by the ticker
  quartermaster schedule list|check|run ...            manage standing recurring scheduled missions ([schedules.<name>])
  quartermaster intake [run|status] [--json]           preview, run or inspect the ticker's backlog intake ([intake])
  quartermaster backlog [run|status] [--json]          what expires, what is on notice and what is held open ([backlog])
  quartermaster login [list|check <cmd|name>] [--json] show which RUN: logins a helper completes ([login])
  quartermaster configure [--repo PATH] [--forge M]    first-time setup: auto-detect config, ~/.local/bin link,
                [--tracker T] [--agent K]              agent view, and summary (M: github|auto|none; T: none|linear;
                [--branch-prefix P] [--operator WHO]   never overwrites an existing config.toml)
  quartermaster unconfigure                            stop the ticker, remove the view and sidebar tokens
  quartermaster profile [<task>] [--repo KEY] [--json]  the standing guidance a task or repo gets, and the stop
                                                       lines (no argument: every configured repo). A task's text
                                                       authorizes its work; [profiles] in config says how far
                                                       work in a repo goes when the task doesn't say
  quartermaster profile retire <name> [--apply]        drop a profile and what hangs off it: its repos, their
                [--default-repo KEY] [--diff]          schedules and intake rules, the default repo's successor;
                [--tasks leave|hold|close] [--json]    dry run unless --apply (backs config.toml up first); open
                                                       tasks there are listed, and left alone unless you say
  quartermaster brief <task> | --repo KEY [--role R]   the exact brief a worker dispatched on it would read,
                [--title T] [--label L] [--agent K]    or on a hypothetical task in repo KEY; same code as
                [--backend B] [--host H] [--json]      dispatch, and it writes and starts nothing
  quartermaster breaker [reset <task>...] [--json]   tasks whose automated steps are paused after repeated
                                                       failures; only the operator resets one
  quartermaster tell <task> <text>                     prompt the task's worker: a pi worker over its control
                                                       socket, queued behind a running turn; others typed into
                                                       the pane, only when at rest
                [--for 4h | --not-after T]             any of these sends a message (msg- id, typed header):
                [--facts-valid-until T]                the deadline holds it until the worker is at rest and drops
                [--urgency next_turn|interrupt]        it undelivered after then; --for says how long it stays true
                [--key K] [--json]                     and --not-after the moment it stops; interrupt steers a native-RPC
                                                       worker, or a pi worker whose control socket offers it, if
                                                       the steer check passes; message get|cancel <id>
  quartermaster prompt <task>                          the approval prompt the task's worker is showing, with
                                                       its options and a hash that names it; <task> quartermaster-exec
                                                       lists the questions the delegated background coordinator's
                                                       own pi raised, which only the operator answers
  quartermaster answer <task> <choice> --expect HASH   answer a live approval prompt (or a task's structured
                [--question] [--by WHO]    needs_me question with --question) only if it still
                [--reason R]                           has HASH; a stop line, CRITICAL: or RUN: stays with the operator
  quartermaster tap links <task>                       signed one-time links (options + free text) that answer
                                                       the task's prompt or needs_me question as the operator when tapped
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
  quartermaster gate plan <file|-> [--expect op=N,...] check a pulumi preview --json or tofu show -json plan
                [--target T]                           against [targets] prod/dev; exit 0 only for no delete,
                                                       replace or unknown op (and, with --expect, exactly those
                                                       changes). Anything else is a stop line for the operator
  quartermaster plan check <file|->                    check an execution plan (JSON: task, steps of op, target,
                                                       args, pre), store it under its SHA-256 digest and approve
                                                       it for 1h when every step is routine; a step that crosses
                                                       a stop line exits nonzero naming the digest
  quartermaster plan approve <digest> --by <op> [--for D]
                                                       operator's approval of a checked plan (default 1h)
  quartermaster plan status <digest>                   a checked plan, what stops for you, its approval and its run
  quartermaster plan run <file|->                      send a plan to the executor on its task's socket
                                                       ($QUARTERMASTER_EXEC_SOCKET): checked unless approved, then
                                                       run step by step; exit 0 only when every step is done
  quartermaster plan resume <digest>                   the executor continues a stopped plan (after the operator approves it)
  quartermaster card ask <task> (--file F | --question Q --option A --option B [--stop LINE] [...])
                                                       write a structured question card, mirror QUESTION:/OPTIONS:/STOP:, set needs_me
  quartermaster card milestone <task> --phase P --summary S [--status info|ok|warn|blocked] [...]
                                                       append a structured milestone record and MILESTONE note
  quartermaster card show <task> [--json]              inspect a task's active/stale question card and milestones
  quartermaster card list [--json]                     list tasks with structured question cards or milestones
  quartermaster job submit [--key K] [--by WHO] [--why W] [--json] -- <VERB> [<target> ...]
                                                       durably enqueue an async coordinator request; returns job ID immediately
  quartermaster job status|result|cancel <id> [--json] inspect a job's state, fetch its qm-status result, or cancel before execution
  quartermaster job list [--task B] [--state S] [--json]
                                                       list recent async jobs (newest first) with age; needs no daemon
  quartermaster executor run|install|uninstall|status  the daemon that runs approved plans, durably; install sets
                                                       up its systemd user unit; it resumes unfinished plans on start
  quartermaster run -- gh|pulumi|tofu <args>           what the shims on a worker's PATH run: gh pr merge, gh api
                                                       PUT .../pulls/N/merge, pulumi up and tofu apply go to the
                                                       executor as a plan (applies from a clean checkout of the
                                                       worktree's commit); other subcommands run the real tool
  quartermaster version

K is the agent kind: claude, codex, muse, pi or agy; dispatch and focus also take auto.
WHO is who decided: coordinator (the default), worker (close) or human (or configured operator). A task's text
authorizes its work and its repository profile says how far work there goes; dispatch, resume, stale --release
and answer note the significant steps they take ("AUTO: [coordinator] ...") and refuse only a stop line or a
tripped circuit breaker. The delegated background coordinator (QUARTERMASTER_LAYER=exec) can never pass the
operator as WHO, run focus or board, or reset a breaker: every goal reaches it relayed.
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

// interspersed lets flags follow positional arguments (dispatch <task> --agent codex).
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
	// gate works without a config: the default [targets] has no prod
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
		return gateCmd(pos, *expect, *target, cfg.Targets, os.Stdin, os.Stdout)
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
	// brief promises to write nothing (brief.go), so it reads the dirs as they
	// stand and leaves a legacy one for the next command to move.
	if args[0] != "brief" {
		for _, msg := range migrateDirs() {
			fmt.Fprintln(os.Stderr, "quartermaster:", msg)
		}
	}
	if isDaemonStart(args) {
		// A bd shim an earlier build wrote would run a command this build
		// doesn't have, and a pane started before the install still has its
		// directory first on PATH.
		_ = removeBDShims()
		for _, msg := range rewriteTaskNamesOnce() {
			fmt.Fprintln(os.Stderr, "quartermaster:", msg)
		}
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
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "job":
		return jobCmd(cfg, liveJobEnv(cfg, h.on(cfg.coordSocket()), nil, nil, time.Time{}, nil), rest, os.Stdout)
	case "autoresearch":
		return autoresearchCmd(cfg, rest, os.Stdout)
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
	g, fs, pos, err := parseGenericFlags(cmd, rest) // genericflags.go
	if err != nil {
		return err
	}
	switch cmd {
	case "coordinator":
		if *g.handoffFlag || *g.handoffShowFlag || *g.notesFileFlag != "" {
			o := coordinatorHandoffOpts{Handoff: *g.handoffFlag, Show: *g.handoffShowFlag, NotesFile: *g.notesFileFlag, Reason: *g.reasonFlag, JSON: *g.jsonFlag}
			return coordinatorHandoffCmd(cfg, liveCoordinatorHandoffEnv(cfg, h.on(cfg.coordSocket())), o, os.Stdin, os.Stdout)
		}
		if len(pos) > 0 && coordinatorSubcommands[pos[0]] {
			return fmt.Errorf("put flags after the subcommand: quartermaster coordinator %s [flags]", pos[0])
		}
		if len(pos) > 0 {
			return fmt.Errorf("unknown coordinator command %q (status, ask or reply; the desk session opens with `quartermaster desk`)", pos[0])
		}
		if *g.directFlag && *g.execFlag {
			return errors.New("coordinator: --direct and --exec are exclusive")
		}
		if *g.execFlag {
			return coordinatorExecCmd(cfg, liveCoordinatorCLIEnv(cfg, h), os.Stdout)
		}
		open := openCoordinator
		if *g.directFlag {
			open = func(cfg Config, h Herdr, kind string) (string, error) {
				return coordinatorDirectCmd(cfg, h, liveCoordinatorCLIEnv(cfg, h), kind)
			}
		}
		msg, err := open(cfg, h, *g.kind)
		if err != nil {
			h.Notify("quartermaster: coordinator failed", err.Error())
			return err
		}
		fmt.Println(msg)
	case "desk":
		return deskOpenCmd(cfg, h, *g.kind, *g.directFlag, *g.noStartFlag, pos, fs)
	case "roles":
		return rolesCmd(cfg, pos, *g.jsonFlag, os.Stdout)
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
			return tickerStatusCmd(cfg, *g.jsonFlag, os.Stdout)
		case "notifications":
			return desktopNotifications(os.Stdout)
		default:
			return fmt.Errorf("unknown ticker command %q", pos[0])
		}
	case "configure":
		opts := configureOpts{
			Repo:         *g.repoFlag,
			Forge:        *g.forgeFlag,
			Tracker:      *g.trackerFlag,
			Agent:        *g.kind,
			BranchPrefix: *g.branchPrefixFlag,
			Operator:     *g.operatorFlag,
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
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, strings.TrimSpace(helpText()))
	}
	return nil
}
