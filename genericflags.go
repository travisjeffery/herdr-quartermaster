package main

import (
	"flag"
	"time"
)

// genericFlags are the flags the built-in commands share. Every command that
// parses them accepts all of them, whatever it reads: one flag set, as
// main.go always had, so `quartermaster <cmd> -h` lists the same flags for
// each and a flag another command uses is accepted and ignored.
type genericFlags struct {
	kind              *string
	roleFlag          *string
	rolloutTargetFlag *string
	maxIterFlag       *int
	spendFlag         *string
	harnessDirFlag    *string
	freezeFlags       stringListFlag
	backend           *string
	focus             *bool
	repoFlag          *string
	forgeFlag         *string
	trackerFlag       *string
	branchPrefixFlag  *string
	operatorFlag      *string
	force             *bool
	hostFlag          *string
	sinceFlag         *string
	yes               *bool
	maxBytes          *int64
	days              *int
	release           *bool
	deliver           *string
	always            *bool
	peekFlag          *bool
	compactFlag       *bool
	sectionFlag       *sectionList
	actionFlag        *string
	classFlag         *int
	targetFlag        *string
	amountFlag        *string
	forFlag           *time.Duration
	expect            *string
	questionFlag      *bool
	probeFlag         *bool
	questionsFlag     *bool
	queueFlag         *bool
	decisionFlag      *string
	jsonFlag          *bool
	reasonFlag        *string
	attestFlag        *string
	handoffFlag       *bool
	handoffShowFlag   *bool
	notesFileFlag     *string
	directFlag        *bool
	noStartFlag       *bool
	execFlag          *bool
	viewFlag          *string
	by                *string
	notAfterFlag      *string
	factsFlag         *string
	urgencyFlag       *string
	keyFlag           *string
}

// newGenericFlags is the shared flag set, named cmd for its usage text.
func newGenericFlags(cmd string) (*genericFlags, *flag.FlagSet) {
	g := &genericFlags{}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	g.kind = fs.String("agent", "", "agent kind: claude, codex, muse, pi, agy or auto; coordinator, desk: the kind it starts, if it starts one")
	g.roleFlag = fs.String("role", "", "dispatch, focus: worker role (implementer, reviewer, investigator, rollout, autoresearch, or configured [roles.<name>])")
	g.rolloutTargetFlag = fs.String("rollout-target", "", "dispatch: attach (or reuse) a dependent role:rollout task targeting this environment or stack")
	g.maxIterFlag = fs.Int("max-iterations", 0, "dispatch (role:autoresearch): maximum experiment iterations (bounded by [autoresearch] max_iterations_cap)")
	g.spendFlag = fs.String("spend", "", "dispatch (role:autoresearch): estimated campaign spend in USD for autonomy spend-dial gating")
	g.harnessDirFlag = fs.String("harness-dir", "", "dispatch (role:autoresearch): source directory containing pinned .auto/ harness files")
	fs.Var(&g.freezeFlags, "freeze", "dispatch (role:autoresearch): repo-relative file, dir, or glob frozen from edits (repeatable)")
	g.backend = fs.String("backend", "", "dispatch, resume: herdr (default) or pi-rpc (local, headless)")
	g.focus = fs.Bool("focus", false, "focus the new workspace")
	g.repoFlag = fs.String("repo", "", "configure: the repository quartermaster works in, written to config.toml if it has none")
	g.forgeFlag = fs.String("forge", "", "configure: git forge mode (github, auto, or none); auto-detected when omitted")
	g.trackerFlag = fs.String("tracker", "", "configure: external issue tracker (none or linear); defaults to none")
	g.branchPrefixFlag = fs.String("branch-prefix", "", "configure: worker branch prefix (e.g. alice/); auto-detected from OS/git user when omitted")
	g.operatorFlag = fs.String("operator", "", "configure: human operator name for audit notes and --by checks (defaults to human)")
	g.force = fs.Bool("force", false, "resolve even if the task is open, its agent is working or its worktree is dirty; dispatch despite missing needs: or held lock: labels")
	g.hostFlag = fs.String("host", "", "dispatch: the worker host to run on")
	g.sinceFlag = fs.String("since", "24h", "report window: Nh, Nd or YYYY-MM-DD")
	g.yes = fs.Bool("yes", false, "sweep/rpc maintenance: apply safe cleanup; verify: act on the verdicts")
	g.maxBytes = fs.Int64("max-bytes", 0, "rpc retain: event log budget in bytes; 0 uses [rpc_retention] event_bytes")
	g.days = fs.Int("days", 7, "stale: untouched for at least this many days")
	g.release = fs.Bool("release", false, "stale: set each stale claim back to open")
	g.deliver = fs.String("deliver", defaultDeliver(), "digest: where to send it: desktop, slack, stdout, none (comma-separated)")
	g.always = fs.Bool("always", false, "digest: notify even when nothing changed and nothing needs you")
	g.peekFlag = fs.Bool("peek", false, "catchup: do not advance the since-last-check cursor")
	g.compactFlag = fs.Bool("compact", false, "context: compact output under 4KB")
	g.sectionFlag = &sectionList{}
	fs.Var(g.sectionFlag, "section", "context: sections to render: summary,autonomy,inbox,threads,linear,next,ready (comma-separated, repeatable)")
	g.actionFlag = fs.String("action", "", "autonomy check: the kind of step, from the action table (merge, apply, ...)")
	g.classFlag = fs.Int("class", -1, "autonomy check: the step's impact class, 0-9; answer: the class of the command the answer releases")
	g.targetFlag = fs.String("target", "", "autonomy check: the stack or environment an apply, deploy or rollout lands on")
	g.amountFlag = fs.String("amount", "", "autonomy check: a spend's estimated cost in US dollars, one charge (40) or per month (300/month)")
	g.forFlag = fs.Duration("for", 0, "autonomy level: how long a level 8 or 9 lease lasts (8 defaults to 4h); plan approve: how long the approval lasts (default 1h)")
	g.expect = fs.String("expect", "", "answer: the hash of the prompt or needs_me question being answered")
	g.questionFlag = fs.Bool("question", false, "answer: answer a task's structured needs_me QUESTION/OPTIONS note instead of a live pane approval prompt")
	g.probeFlag = fs.Bool("probe", false, "autonomy check: read-only check that never journals or counts toward the circuit breaker")
	g.questionsFlag = fs.Bool("questions", false, "inbox: list live approval prompts and needs_me OPTIONS questions")
	g.queueFlag = fs.Bool("queue", false, "board: open directly in the Needs You Decision Queue")
	g.decisionFlag = fs.String("decision", "", "board: open the Decision Queue on one exact pending question by its opaque dec-<12 hex> id; navigation only, nothing is selected or sent")
	g.jsonFlag = fs.Bool("json", false, "context, digest, inbox, show, memory, roles: emit JSON output")
	g.reasonFlag = fs.String("reason", "", "close: what shipped and how it was verified")
	g.attestFlag = fs.String("attest", "", "close --by coordinator: per-criterion evidence (JSON file, or - for stdin) for the criteria the verifier could not check ([verifier] on_unverifiable = \"coordinator\")")
	g.handoffFlag = fs.Bool("handoff", false, "coordinator: record a handoff for the next coordinator; never stops the running one")
	g.handoffShowFlag = fs.Bool("handoff-show", false, "coordinator: print the latest coordinator handoff record")
	g.notesFileFlag = fs.String("notes-file", "", "coordinator --handoff: the outgoing coordinator's notes (Part B), or - for stdin")
	g.directFlag = fs.Bool("direct", false, "coordinator: open or focus the coordinator in its home, whatever coordinator_mode says; desk ([desk] daemon = true): open the in-process desk session instead of attaching to the background daemon")
	g.noStartFlag = fs.Bool("no-start", false, "desk ([desk] daemon = true): attach to the background desk daemon without starting it if stopped")
	g.execFlag = fs.Bool("exec", false, "coordinator (delegated mode): focus a running Layer 2, or show quartermaster-exec's status and transcript tail, without starting it")
	g.viewFlag = fs.String("view", contextViewAuto, "context: desk, exec or auto (desk in delegated mode from the desk session, else exec)")
	g.by = fs.String("by", "coordinator", "dispatch, focus, resume, stale --release, answer, close: who decided; anyone other than the operator needs the task's autonomy level to reach the step's class")
	g.notAfterFlag = fs.String("not-after", "", "tell: RFC 3339 time after which the message is dropped undelivered; it is held until the worker is at rest")
	g.factsFlag = fs.String("facts-valid-until", "", "tell: RFC 3339 time the message's facts hold until, shown in its header")
	g.urgencyFlag = fs.String("urgency", "", "tell: next_turn (the default) or interrupt (steer the running turn of a native-RPC worker, or of a pi worker whose control socket offers it, if the steer autonomy check passes)")
	g.keyFlag = fs.String("key", "", "tell: idempotency key; the same key and message is sent once")
	return g, fs
}

// parseGenericFlags parses args with the shared flag set, flags anywhere
// among the positional arguments (interspersed), and returns the flags, the
// set and the positional arguments.
func parseGenericFlags(cmd string, args []string) (*genericFlags, *flag.FlagSet, []string, error) {
	g, fs := newGenericFlags(cmd)
	pos, err := interspersed(fs, args)
	if err != nil {
		return nil, nil, nil, err
	}
	return g, fs, pos, nil
}
