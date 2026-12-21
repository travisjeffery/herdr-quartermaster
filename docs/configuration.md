# Configuration

Quartermaster reads `~/.config/quartermaster/config.toml` (override with `QUARTERMASTER_CONFIG_DIR`). Only `repo` is required; `quartermaster configure` generates a working starting file automatically (see [docs/quickstart.md](quickstart.md)).

## Minimal config

Five lines are enough to start dispatching work (`operator` defaults to `"human"`, `branch_prefix` defaults to `<os-user>/` with `"qm/"` fallback):

```toml
repo = "~/src/myproject"
branch_prefix = "alice/"
worker_agent = "claude"
forge = "auto"      # "github" | "auto" | "none"
tracker = "none"    # "none" (default) | "linear"
```

## Full `config.toml` reference

```toml
repo = "~/src/myproject"
# tasks_dir = "~/src/myproject/.beads"  # legacy bd database directory; unset means repo/.beads, and Postgres doesn't use it
operator = "human"        # human operator name for audit notes and --by checks ("human"/"operator" always accepted)
branch_prefix = "alice/"  # worker branches are <prefix><task>-<slug>; defaults to <os-user>/ (fallback "qm/")
worker_agent = "claude"   # "codex", "muse", "pi", "agy", or "auto": Claude or Codex, whichever has more quota left
coordinator_agent = "claude"
coordinator_harness = "claude"  # delegated mode: Layer 2 is a Claude Code session in a herdr pane, whatever
                                # coordinator_agent is (docs/coordinator-claude.md); "pi" keeps coordinator_agent /
                                # exec_backend (the pi-rpc supervisor for pi). Unset: "claude" only when
                                # coordinator_agent is claude, else the old resolution
forge = "github"          # "github" (default), "auto" (GitHub per repo by origin URL), or "none" (non-GitHub/local)
tick_seconds = 15         # how often the ticker checks threads
gh_seconds = 60           # how often it checks PRs (0 disables periodic gh polling)
idle_seconds = 60         # it only types into an agent idle this long
prompt_debounce_seconds = 90  # a worker approval prompt must keep showing this long before it
                              # reaches the inbox; one that clears sooner never does. 0 = at once
review_bump_hours = 4         # emit at most one review_bump per head after this many hours green &
                              # REVIEW_REQUIRED without a new human review; 0 disables
nudge = true              # prompt the coordinator when there's news
repos = { infra = "~/src/infra", model = "~/src/model" }
# [repo_prefixes]         # optional short task ID prefixes per [repos] key (Postgres store; lowercase [a-z][a-z0-9-]*, max 24 chars)
# infra = "inf"
# model = "mdl"
tracker = "none"          # "none" (default, strictly opt-in) or "linear"
linear_prefixes = ["ENG"] # Linear team keys to recognise when tracker = "linear" (also enables Linear if tracker is unset)
linear_workspace = "acme" # linear.app/<this>/issue/KEY: where the board's `l` opens issues
herdr_socket = "~/.config/herdr/herdr.sock"  # the herdr server the coordinator runs on
verify_minutes = 60       # how often to re-check stale tasks; 0 turns it off
stale_days = 3            # a task untouched this long is checked
needs_me_parked_days = 7  # agentless non-critical needs_me tasks older than this move to Parked / Dormant; 0 disables
verify_max = 20           # GitHub calls a pass may make beyond its probes
gh_min_remaining = 1000   # skip a pass below this many GraphQL points left
coordinator_rules = ["Ask before touching the staging cluster."]  # extra bullets under the coordinator's Rules

[agents.muse]             # per-kind args for the agent's own CLI, on dispatch, resume and the coordinator
args = ["--disable-sandbox", "--permission-profile", ":auto-review"]

[agents.agy]              # Antigravity: Auto mode (the default) on a Gemini model (`agy models` lists names)
args = ["--mode", "auto", "--model", "gemini-4-neon-high"]

[agents.pi]               # pi's defaults: the virtual auto models (Antigravity first, Claude and OpenAI failover)
args = ["--approve", "--model", "quartermaster/worker-auto"]
coordinator_args = ["--approve", "--model", "quartermaster/coordinator-auto"]
# effort = "medium"       # optional default worker effort/thinking (alias: thinking; "inherit" leaves base args unchanged)
# coordinator_effort = "high"  # optional coordinator override (alias: coordinator_thinking; "inherit" clears worker effort)
router_threshold = 20     # percent provider headroom left: new turns switch to the next model at or below
router_recover = 30       # percent: switch back at or above (router_*_models accept optional :thinking suffixes;
                          # [agents.pi.router_providers.<provider>] overrides threshold/recover per provider)
# router_routine_models = ["antigravity/gemini-4-hydrogen:medium", "anthropic/claude-sonnet-5-5:medium"]
                          # cheaper seats for routine roles, then the worker chain (docs/pi.md, "Budget")
# router_pin = "anthropic/claude-opus-5-5"  # every role on this one model, over chains, seats and budget
# [agents.pi.router_budget]
# enabled = true          # false: every role routes through its worker or coordinator chain
# frontier_roles = ["coordinator", "desk", "reviewer", "investigator", "rollout"]  # every other role is routine
# reserve = 40            # percent of each provider routine work leaves for the frontier roles
ask = []                  # bash commands (JS regexps) a hook would ask about that wait for `quartermaster answer` instead of blocking
ask_timeout = "10m"       # how long such a command waits before it blocks anyway

[agents.claude]           # per-kind environment, exported in the agent's pane before it starts
env = ["CLAUDE_CODE_ENABLE_TELEMETRY=1", "OTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example.com"]
args = ["--model", "claude-opus-5-5[1m]"]                     # workers
coordinator_args = ["--model", "claude-fable-5-2[1m]"]        # the coordinator, in place of args

# [delegated]             # optional delegated-mode overrides (coordinator_mode = "delegated")
# desk_effort = "medium"  # optional desk-session effort override (alias: desk_thinking; "inherit" clears coordinator effort)
# compact_at_tokens = 0   # background coordinator: compact between turns past this many context tokens (0: 100000; negative: leave it to pi)
# queue_inbox = false     # true: hold inbox updates until the coordinator's turn ends instead of steering them into it
# task_coordinators = 0   # pi-rpc: run up to this many task coordinators at once, one per task (0: off; at most 100; docs/design/coordinator-per-task.md)
# disposable_main_sessions = false # true: fresh main coordinator session after each settled main turn; requires task_coordinators > 0 and disables supervisor compaction for main
# parked_on_main = false  # true: inbox items about a task with a parked delegation go to the main coordinator instead of resuming a task coordinator for it
# untasked_lanes = false  # true: a delegation with no task runs in a task coordinator of its own too, so the main coordinator only routes

# [desk]                  # optional supervised background desk daemon & attach client settings (docs/desk-daemon.md)
# daemon = false          # true: bare `quartermaster desk` attaches to the background desk daemon
# context_headroom_tokens = 0
# compact_at_tokens = 0   # compact between turns past this many context tokens (0: 100000; negative: leave it to pi); unused with disposable_sessions
# disposable_sessions = true # fresh model session after each settled turn, carrying the last 3 exchanges (false: one long session)
# rotate_idle_seconds = 0 # wait this long after a settled turn before a disposable rotation
# parallel_lanes = 15     # run up to this many "parallel" desk messages at once, each in its own short-lived session beside the main conversation; more wait in a parallel queue (0: off; at most 64; docs/desk-daemon.md)
# queue_input = false     # true: hold messages sent during a turn until it ends instead of steering them into it
# end_turn_at_handoff = true # with daemon: the desk ends its turn when it delegates and answers in a new turn once the delegation parks or finishes (false: it waits in `desk ask --wait`)
# route_inputs = true     # answer exact `status`, `ack`, `answer`, `close` commands without a model call (false: every message goes to the model)
# inbox_socket = false    # true: serve desk-inbox.sock when no in-process desk TUI owns it
# keybinds = "emacs"      # desk attach composer keybind mode: "emacs" (default), "vim", or "default"
# responses_only = true   # true (default): hide thinking & tool activity on startup; false: opt in to full activity (toggle with Ctrl-O / /activity / /responses)
# metrics_sessions = true # true (default): `desk metrics` reads the agents' session records for tokens by role and pre-event-log busy time; false: inputs and event log only

# [roles.reviewer]        # configurable worker roles (docs/roles.md); built-in presets: implementer, reviewer, investigator, rollout, autoresearch
# worktree = false        # default true for implementer/autoresearch/custom, false for built-in reviewer/investigator/rollout
# agent = "pi"            # optional agent kind override (claude|codex|muse|pi|agy|auto)
# model = "anthropic/claude-opus-5-5"
# effort = "high"         # alias for thinking; calibrated defaults: reviewer/autoresearch=high, investigator=medium, rollout=low, implementer=agent default; "inherit" clears
# exclude_tools = ["edit", "write"]  # pi only; merged into [agents.pi] --exclude-tools without duplicates
# brief = "reviewer"      # implementer | reviewer | investigator | rollout | autoresearch
# instructions = "Check edge cases and concurrency invariants."
# instructions_file = "~/prompts/review-checklist.md"

# [autoresearch]          # constraint-gated role:autoresearch campaigns (docs/roles.md)
# extension_path = "~/.local/share/pi-autoresearch/extensions/pi-autoresearch/index.ts"
# extension_sha256 = ""   # optional 64-char hex SHA-256 pin for extension_path (single file)
# extension_tree_sha256 = "" # optional 64-char hex SHA-256 tree digest over all .ts/.js/.mjs/.json modules under extension_path's dir (`quartermaster autoresearch hash`)
# default_max_iterations = 30
# max_iterations_cap = 100
# default_max_minutes = 0
# default_spend_usd = ""  # optional default USD spend bound when --spend is omitted
# require_bench_lock = true  # default true; enforces lock:bench-cpu serialization

# [review]                # pre-PR / new-head implementer <-> reviewer ping-pong (docs/workflow-delivery-loop.md)
# max_rounds = 0          # default 0 (uncapped); set a positive integer to cap review rounds and escalate to needs_me
# auto_trigger = true     # default true; auto-spawn reviewer when a review:required task hits a new clean head
# security_role = "security-review"  # default; falls back to "reviewer" if the role is not configured
# security_paths = ["**/auth/**", "**/iam/**", "**/.github/workflows/**", "**/migrations/**"]
# reviewer_mode = "persistent"  # persistent (default) | fresh | experiment; docs/reviewer-experiment.md
# fresh_reviewer_until = "2027-01-05"  # the experiment window ends on its own
# fresh_reviewer_max_per_loop = 6

# [merge]                 # merge readiness exceptions; omitted = an independent current-head approval is always required
# self_merge_repos = ["owner/name"]  # your own PRs here merge on green without an approval, only where GitHub
                          # requires no approving review on the base; threads, checks and ownership
                          # still gate (see "Merging without an approval" below)

[profiles]                # repository profiles: prose that rides in the brief (docs/design/task-authority.md)
# default = """           # what a repo nobody listed gets; unset means the built-in careful paragraph
# Be careful here. Do the work in your worktree, get it reviewed, open the pull
# request, and stop there. Do not merge, deploy, install, or post as me.
# """
# [profiles.own]          # one paragraph for a set of repos that share guidance
# repos = ["my-tool"]     # [repos] keys, or the default repo's directory name
# text = """
# Finish the job. Merge once the required review and checks pass, then deploy
# or install it and verify the result live.
# """

[targets]                 # what an infrastructure target is, for `gate plan` and plan checks
prod = []                 # globs naming production; no target or no prod patterns also means production
dev = []                  # optional globs naming dev targets; prod always beats dev
[tap]                     # answer approval prompts from a phone (docs/approval-taps.md); off unless enabled
enabled = false
devices = ["my-phone"]    # Tailscale node names allowed to tap; anything else is refused
# port = 8642             # bound to this machine's Tailscale address only
# standalone = false      # true: the ticker leaves the web server to its own service
                          # (`quartermaster tap service install`); read when the ticker starts
# passkey_per_decision = "critical"  # self-host passkey sessions: "critical" (default) lets the unlocked
                          # session answer routine decisions and asks a fresh passkey only for CRITICAL,
                          # stop lines, --require-passkey cards, merge and close; "all" asks one for every decision (the behaviour before
                          # this key existed). A deliberate loosening: set "all" to restore the old wall.
                          # "session" is the loosest: the passkey that unlocked the session is the only one
                          # asked for until it ends (self_host_webauthn_session_ttl, default 8h, or Lock);
                          # --require-passkey cards still ask. Set "critical" or "all" to go back.

[verifier]                # `quartermaster close`'s read-only check (docs/verifier.md)
max_rounds = 2            # fails in a row before the task goes to needs_me
minutes = 15              # one run's time limit
# backend = "claude"      # "claude" (default), "agy", or "pi" (filesystem-only)
# fallback = []           # ordered other backends tried, at their strict defaults, when a run is unverifiable or fails on infrastructure
# on_unverifiable = "operator"  # or "coordinator": the coordinator settles a close the verifier could not check, on its own evidence (docs/verifier.md#attested-close-on_unverifiable)
# [verifier.fallback_config.claude]  # optional per-fallback settings (mode, allowlists, model, env, minutes)
# [verifier.env]          # env for every attempt, over the closer's: e.g. AWS_PROFILE = "viewer", KUBECONFIG = "~/.kube/verifier.config"
# mode = "strict"         # "strict" (default) or opt-in "live-readonly" (claude/agy only)
# model = "provider/model" # pi or agy only; omit to use the backend's default
# allow_commands = []     # live-readonly only: validated read-only CLI prefixes/patterns
# allow_http = false      # live-readonly only: strictly GET/HEAD curl checks
# allow_domains = []      # live-readonly only: explicit hostnames (no wildcards)
# allow_mcp = []          # live-readonly only: explicit read-only "server/tool" entries
# deny_commands = []      # extra deny rules layered on immutable built-in denies
# deny_mcp = []           # extra MCP deny rules
# deny_paths = []         # extra credential/secret paths denied to file readers
# mcp_config = ""         # claude live-readonly only: MCP JSON file for --strict-mcp-config
# command = ["claude", "-p", ...]   # legacy override; cannot combine with pi/agy/live-readonly

[watches]                 # declarative per-task watches (docs/watches.md)
allow_cmd = false         # fail closed: cmd watches are refused unless explicitly enabled
# max_concurrent = 4      # max probes evaluated in parallel per ticker pass

[desktop]                 # event-driven desktop notifications (docs/desktop-alerts.md)
enabled = true            # most kinds default true; pr_green is the exception
pr_merged = true          # PR merged
pr_green = false          # optional card for green checks; feed, Desk and digest always carry it
pr_ready = true           # open PR ready to merge
needs_me = true           # task enters needs_me or worker hits an approval prompt
blocked = true            # task enters blocked status
quota = true              # a provider's quota is projected to run out before its window resets (once per window)
task_done = true          # followed work finishes without an announced merged PR
needs_me_summary = true   # 1-line sanitized question and stop line (never tap URLs or secrets); false is generic
# quiet_hours = "23:00-07:30" # optional local window; desktop/browser cards wait, then arrive as one
cooldown_seconds = 60     # minimum interval between desktop alerts; bursts coalesce (0 disables)

# [[notify.webhooks]]     # opt-in outbound webhook sinks (docs/notifications.md); works even with [desktop] enabled = false
# name = "ops-webhook"
# url_env = "QUARTERMASTER_NOTIFY_URL"          # or url = "https://..." (http/https only)
# header_envs = { Authorization = "QUARTERMASTER_NOTIFY_AUTH" }
# events = ["pr_merged", "pr_green", "pr_ready", "needs_me", "blocked", "worker_blocked"]
# format = "json"         # "json" (default) or "text"
# timeout_seconds = 5     # default 5, capped at 30
# cooldown_seconds = 30   # per-sink coalesce cooldown (default 30; 0 disables)
#
# [[notify.commands]]     # opt-in outbound command sinks (direct argv, JSON on stdin, Setpgid timeout)
# name = "bridge-cli"
# argv = ["/usr/local/bin/notify-bridge", "--stdin"]
# events = ["needs_me", "pr_merged"]
# timeout_seconds = 5
# cooldown_seconds = 30

[stall_retry]             # bounded ticker auto-retry when a pi worker stops on a transient ACP stall
max_retries = 2           # max auto-nudges per stall episode before escalating to inbox; 0 disables
backoff_seconds = 30      # base cooldown before retrying; doubles per attempt (30s, 60s, ...), capped at 10m

[quota_resume]            # automatic model fallback and quota-reset resume (docs/pi.md)
max_resumes = 8           # automatic nudges per episode with no healthy turn; 0 disables
max_per_tick = 3          # parked workers one ticker pass may resume, on top of jitter

[orphan_finish]           # bounded periodic sweep for agentless merged and completed rolling-out tasks
interval_seconds = 300    # how often the sweep runs; 0 disables
grace_seconds = 600       # untouched grace window after task update / merge / run start
max_per_pass = 5          # max orphan tasks acted on per sweep pass; 0 disables

[reaper]                  # automatic reaping of finished/idle Herdr worker panes and stale agy ACP sidecars
enabled = true            # set false to disable all automatic pane and sidecar reaping
finished_grace = "10m"    # grace before closing panes for closed/merged tasks or completed/superseded helpers ("0s" = immediate)
idle_ttl = "30m"          # idle time at rest before closing open needs_me/blocked/done panes ("0s" disables idle-TTL reaping)
reap_needs_me = true      # allow idle-TTL reaping of idle panes waiting at needs_me (transcripts/worktrees stay intact for resume)
reap_blocked = true       # allow idle-TTL reaping of idle panes on blocked tasks
reap_idle = true          # allow idle-TTL reaping of idle/done panes on open/in_progress tasks with no active delivery/prompt
reap_on_close = true      # immediately reap eligible unfocused idle/done panes on `quartermaster close` and `quartermaster resolve`
sidecar_ttl = "6h"        # idle age before SIGTERMing stale worker `agy acp --gemini-dir` sidecars and clearing stale keyring sentinels ("0s" disables)
sidecar_interval = "5m"   # periodic sweep interval for untracked closed panes and stale agy ACP sidecars ("0s" disables periodic sweeps)

[herdr]                   # headless Claude workers and on-demand panes (docs/workers.md)
workers = "headless"      # "pane" gives every worker an interactive pane, as before
max_panes = 6             # cap on open worker panes; the least recently used idle one closes first (0 = no cap)
workspace = "quartermaster workers"  # herdr workspace worker panes open in, one tab per worker
idle_close = "10m"        # close a worker pane this long after its session stopped with nothing pending ("0s" disables)

[workers]                 # worker context budget (docs/workers.md#fresh-context)
fresh_context = true      # compact a running Claude worker at the budget, and start a fresh session with a shift handoff in place of resuming a Claude or pi-rpc worker past it; false rolls back
context_budget_tokens = 0 # 0: 200000; otherwise 100000..16777216

[inbox_runner]            # retired with the headless inbox runner; its keys load and are ignored

[ci_rerun]                # bounded ticker auto-rerun for transient CI infrastructure flakes
enabled = true            # automatically run `gh run rerun <run_id> --failed` on pure infra flakes
max_reruns = 2            # max auto-reruns per (pr, head_sha) before surfacing checks_failing; 0 disables
# patterns = ["(?i)spot.*preempt", "(?i)exit code 137", "(?i)lost communication"]  # overrides built-in regexes

# [schedules.<name>]      # standing recurring missions (docs/schedules.md); validated on load
# enabled = true          # default true when table present; false pauses
# cron = "0 2 * * *"      # 5-field cron (min hour dom mon dow); mutually exclusive with every
# # every = "24h"         # positive Go duration >= 1m; mutually exclusive with cron
# timezone = "UTC"        # optional IANA timezone (defaults to local TZ)
# repo = "app"            # optional key from [repos] -> adds repo:<name> label
# title = "Nightly flaky-test sweep"
# description = "..."     # optional inline description
# description_file = "~/prompts/nightly-sweep.md"  # optional ~-expanded description file
# role = "investigator"   # optional built-in or [roles.<name>] role -> adds role:<name> label
# agent = "pi"            # optional worker agent override
# priority = 2            # 0-4 (default 2)
# labels = ["quality"]    # extra labels; Quartermaster always adds schedule:<name>
# lock = "flake-sweep"    # optional shared resource lock -> adds lock:<name> label
# auto_dispatch = false   # default false (creates open task + schedule_created); the schedule itself is the authorization

# [intake]                # the ticker starts eligible open backlog tasks by rule (docs/intake.md); validated on load
# enabled = false         # default false: no pass runs, no state is written; `quartermaster intake` still dry-runs
# max_active = 4          # start nothing while this many tasks have a working worker; idle, done, blocked, parked don't count (>= 1)
# max_open = 8            # optional, default no limit: start nothing while this many tasks intake started are open (>= 1)
# per_pass = 1            # tasks started per pass (>= 1)
# interval = "5m"         # how often the ticker runs a pass (>= 1m)
# [[intake.rules]]        # tried in order, first match; needs a name and one of labels, repos, types, max_priority
# name = "selected"
# labels = ["next"]       # all must be present; also repos, types, max_priority, min_age, exclude_labels
# role = "implementer"    # optional; default the task's role: label, else implementer; also agent, add_labels

# [backlog]               # untouched backlog tasks expire on their own, after notice (docs/backlog.md); validated on load
# expire = true           # default true; false turns expiry off; ages still show and `quartermaster backlog` still dry-runs
# expire_after = "60d"    # untouched this long, an open or needs_me task with nothing holding it expires (>= 7d)
# warn_before = "7d"      # on notice this long first (>= 1d, <= half of expire_after); the first pass only warns
# keep_labels = []        # labels that hold a task open besides hold

# [login]                 # a helper task completes a recognised login RUN: (docs/logins.md); validated on load
# enabled = false         # the one switch; off, nothing happens whatever else is set
# retry_hours = 6         # no new attempt sooner than this after a blocked helper
# hosts = []              # optional; when set, the helper also stops if the sign-in flow leaves them
# browser = ["omarchy", "agent", "browser"]  # optional argv prefix the helper drives the browser through
# passkey = "auto"        # password-manager mode: auto (default), passkey or never
# vault = "agents"        # optional vault the helper may take credentials from
# [[logins]]              # optional: custom login commands and overrides; wins over a built-in recogniser
# name = "portal"
# run = "portal-cli login --env dev"         # matched exactly after whitespace is collapsed
# verify = ["portal-cli", "whoami"]          # argv, no shell; exits 0 when signed in, prints no credential
# enabled = true          # false keeps this command with the operator; also hosts, retry_hours, passkey, vault, role

[distill]                 # retired: distill is a baked skill (docs/distill.md); its keys load and are ignored

[decisions]               # optional decision deadlines (docs/desk.md, "Decision deadlines"); PostgreSQL store only
deadline_hours = 0        # default 0 = off; 1..720 acts once on a needs_me question (not CRITICAL, not RUN:) open this long in the decision ledger
on_timeout = "park"       # "park" (default) snoozes the task for another deadline_hours; "recommend" takes the worker's
                          # recommendation through the needs_me gate (never CRITICAL, RUN:, passkey, a stop line by
                          # marker or screen, or a tripped breaker). "recommend" reverses "a wait is a state, not a timeout" for the questions it covers.
batch_at = []             # optional decision batches (docs/desk.md, "Decision batches"); any store. Local 24-hour "HH:MM" times,
                          # no duplicates, e.g. ["07:30", "16:00"]. Default empty = push each needs_me question as asked.
                          # Routine questions wait for the batch; CRITICAL, stop lines and RUN: push at once.
                          # Keep deadline_hours longer than the longest gap between batch times.

[store]                   # PostgreSQL persistence store (docs/design/postgres-store-rfc.md)
backend = "postgres"      # PostgreSQL is the sole persistence backend (retired legacy/dolt/mysql/tasks values fail closed)
# data_dir = "~/.local/share/quartermaster/pg"  # optional PG data root override
# pgdata = ""             # optional explicit PGDATA directory override
# config_dir = ""         # optional managed postgresql.conf/pg_hba.conf directory override
# backup_dir = ""         # optional pg_dump backup directory override
# socket_dir = ""         # optional Unix socket directory override (must satisfy sun_path length)
# database = "quartermaster"  # optional database name override
# port = 5432             # optional Unix-socket port number (1-65535)

[worktrees]               # local copy-on-write (CoW) worktrees via git-coworktree + safe ignored-path reflinks
cow = "auto"              # "auto" (default: use git-coworktree when on PATH, fall back to herdr), "always" (fail closed), or "off"
# directory = "/data/worktrees"  # optional override; defaults to Herdr's [worktrees] directory, else ~/.herdr/worktrees

# [worktrees.include]     # optional gitignored paths/globs to CoW-reflink from the base repo into new local worktrees
# "*" = [".env", ".env.local"]
# myproject = ["node_modules/", ".venv/", "packages/*/node_modules/"]
```

## Configuration notes

- **`operator` and `branch_prefix`:** `operator` sets the human operator identity used in audit notes and `--by <operator>` checks (defaults to `"human"`; `"human"` and `"operator"` are always accepted). `branch_prefix` sets worker branch names to `<branch_prefix><task>-<slug>` and defaults to your OS username (falling back to `"qm/"`).
- **`forge`, `gh_seconds`, and `tracker`:** Set `forge = "none"` (or `forge = "auto"` for mixed repos) to run cleanly on GitLab, Bitbucket, Gerrit, or local-only repos without `gh`; `gh_seconds = 0` disables periodic GitHub polling. `tracker` defaults to `"none"`; set `tracker = "linear"` with `linear_prefixes` and `linear_workspace` to opt into Linear issue tagging and reminders.
- **`[agents.<kind>] args`:** Passed to that agent's CLI every time quartermaster starts it, ahead of any resume subcommand (`muse --disable-sandbox ... resume --last`), and replace that kind's defaults when `args` is set (omitting `args` while configuring `effort`, `thinking`, or `env` keeps that kind's built-in defaults; `args = []` clears them). Muse defaults to the args above: `--disable-sandbox` because its sandbox scrubs the environment and blocks `gh`'s credentials, so a sandboxed worker can't reach the task store or open a PR; and the `:auto-review` permission profile, which keeps Muse's approval judge but lets it decide instead of waiting on a human nobody is watching. Set `args = []` for Muse's own defaults. pi defaults to its virtual auto models above. agy defaults to `--mode auto`, its review-judge mode, pinned so a mode saved in agy's `/config` doesn't silently apply to workers. Other kinds start with no extra args.
- **`[agents.<kind>] coordinator_args`:** Replace `args` when that kind runs the coordinator, and only then: to run the coordinator on a different model from the workers, say. Unset, the coordinator starts with `args` like a worker (pi without `args` or `coordinator_args` uses its default coordinator model); `coordinator_args = []` starts it with none. The kind's `env` still applies.
- **Effort-first calibration (`effort`, `coordinator_effort`, `desk_effort`, `[roles.<name>]`):** Tune reasoning depth through effort presets rather than adding prose emphasis boosters to prompts (see [docs/roles.md](roles.md#effort-first-calibration)). `[agents.<kind>]` accepts optional `effort` (alias `thinking`) for workers and `coordinator_effort` (alias `coordinator_thinking`) for the coordinator; `[delegated]` accepts `desk_effort` (alias `desk_thinking`) for the desk session. Setting `"inherit"` on `[agents.<kind>] effort` is a no-op on base `args` (it does not strip an explicit flag placed in `args`), while `coordinator_effort = "inherit"` clears an inherited worker `effort` and `desk_effort = "inherit"` clears an inherited coordinator effort without changing other args. Each role in `[roles.<name>]` overrides the base agent effort with its calibrated default (`reviewer`/`autoresearch` = `high`, `investigator` = `medium`, `rollout` = `low`, `implementer` = agent default) or its configured `effort`/`thinking` (`"inherit"` keeps the base agent args). Setting both `effort` and `thinking` (or an invalid `pi` level) fails config loading closed.
- **Permission bypass:** workers never launch with permission-bypass arguments. If you want bypass for an agent kind, put its switch in that kind's own `args`, where it stays visible; the ticker relaunches a ready worker it finds running with known bypass args that its configured args do not explain.
- **Old config keys still work:** `tasks_dir` was `beads_dir` and `allowed_tasks` was `allowed_beads`. A config file is stored, so quartermaster reads either key and prefers the current one; setting both to different values is an error rather than a coin toss, and setting both to the same value is fine. The environment ended differently. `BEADS_DIR` and `BEADS_ACTOR` were the legacy tool's own variables, never quartermaster spellings, and an environment isn't a file on disk, so nothing reads or writes them now: `QUARTERMASTER_TASKS_DIR` and `QUARTERMASTER_ACTOR` are the only names, and a stale legacy pair in a shell profile or an agent's settings is ignored. Scrubbers still take the old names out of a child's environment, because a stale `BEADS_ACTOR=worker` in a verifier would be a lie about who that process is.
- **Pane environment (`QUARTERMASTER_ACTOR` and `env`):** Before starting any agent, quartermaster exports `QUARTERMASTER_ACTOR` (the kind) in its pane. Under `[store] backend = "postgres"` it unsets the tasks directory under both spellings, since `quartermaster task` talks to the store directly wherever the pane is; a remote host gets its store bundle instead. The executor's shims (`gh`, `pulumi`, `tofu`) go first on `PATH` when an executor is running, and writing them also removes the `bd` shim an earlier build left behind. Then quartermaster exports that kind's `[agents.<kind>] env`, each entry `NAME=value` with the value shell-quoted, on local and remote hosts alike: telemetry settings, say, that every worker of a kind should start with. The actor and the tasks directory can't be set there, under either spelling.
- **`coordinator_rules`:** Appended, one bullet each, to the Rules section of the guide the coordinator starts with: standing instructions of your own that the built-in rules don't cover.
- **`herdr_socket` and ticker health:** The ticker always follows `herdr_socket` (herdr's default server unless set), not the server that happened to start it: every herdr server that loads the plugin runs its startup, and a ticker on a server without the coordinator sees no agents. If the coordinator runs in a named session, set it to that session's socket (`~/.config/herdr/sessions/<name>/herdr.sock`). Local Herdr read and sidebar/notification RPCs talk directly to the Unix socket over JSON-RPC with no subprocess spawn, automatically falling back to the `herdr` CLI for `--machine` remote hosts, custom `HERDR_BIN_PATH` overrides, absent sockets, or CLI-only subcommands. `quartermaster ticker status` prints the socket the ticker follows, `quartermaster context` warns when it isn't the coordinator's, and `quartermaster ticker start` moves a ticker that is on the wrong one. `quartermaster ticker status` also shows how long ago each pass last ran (`tick 4s ago · gh 41s ago · nudge 10m ago · verify 21m ago`) and warns when a pass is more than three intervals late, when gh is failing, or when verify is paused below `gh_min_remaining`. The log records only actions, so a quiet `ticker.log` doesn't mean a stopped ticker; check `ticker status`.
- **Multiple repositories (`repo` and `repos`):** `repo` is the default repository. A task whose work is in another one carries the label `repo:<name>` for a name in `repos` (`quartermaster task label add <task> repo:infra`); its worktree, branch and PRs then live in that repository, and `quartermaster context` tags its thread `[infra]`. A `repo:` label naming no configured repository falls back to `repo` and shows as a warning in `quartermaster context`.
- **Copy-on-write local worktrees (`[worktrees]`):** On the local host, `cow = "auto"` (the default) creates new worker worktrees with `git coworktree add` when `git-coworktree` is installed on `PATH`, then attaches Herdr to the exact checkout directory via `herdr worktree open --path`. If `git-coworktree` is missing or fails, `"auto"` logs a diagnostic warning and falls back cleanly to `herdr worktree create`; set `cow = "always"` to fail closed instead, or `cow = "off"` to skip `git-coworktree`. Target paths follow Herdr's `<worktree_root>/<repo_name>/<sanitized_branch>` layout using `[worktrees] directory`, then Herdr's `[worktrees] directory` (`$HERDR_CONFIG_PATH` or `~/.config/herdr/config.toml`), else `~/.herdr/worktrees`. Remote worker hosts always keep using `herdr worktree create` unchanged.
  - **Timeouts and failed adds:** `git coworktree add` gets 120 seconds. When they run out, Quartermaster sends `SIGTERM` to its whole process group (git, `git-coworktree` and their children), which lets `git-coworktree` remove the worktree it was building, then `SIGKILL` 10 seconds later. After any failed add, it removes the worktree that add registered at the target path, including one left locked as `initializing`, and deletes the branch the add created with `-b` while that branch still points at its start commit and nothing has it checked out. Only then does `"auto"` fall back. If a worktree for the branch is still registered, it fails instead, so `herdr worktree open` never attaches to a partial checkout. `"always"` cleans up the same way before failing. If the repository's worktrees can't be listed beforehand, `"auto"` falls back without running `git-coworktree`.
  - **Same-filesystem requirement:** Instant block-sharing CoW clones require the base repository and the worktree root directory to live on the **same** reflink-capable filesystem — **btrfs** or **XFS** (`reflink=1`) on Linux, or **APFS** on macOS. If the base repo and worktree root are on different filesystems or mounts (for example `/home` and `/data` on separate devices), `git-coworktree` and `cp` fall back safely to standard copies rather than sharing extents.
  - **`[worktrees.include]`:** Maps `"*"` or a repository directory basename (or `[repos]` key) to repository-relative gitignored paths or globs (e.g., `node_modules/`, `.venv/`, `packages/*/node_modules/`, `.env`). After creating a local worktree (via either `git-coworktree` or `herdr worktree create`), Quartermaster clones matching entries with OS-native reflinks (`cp --reflink=auto -a` on Linux, which falls back to a regular copy by itself; `cp -c -a` with `cp -a` fallback on macOS) without adding untracked `.worktreeinclude` files to the repository. Entries are cloned only if they exist in the base repo, are gitignored (`git check-ignore`), contain zero tracked files in either repo or worktree, stay strictly within repository/worktree boundaries (no `..`, `.git`, symlink escapes, or nested worktrees), and do not already exist in the new worktree.
- **Global worker instructions:** `~/.config/quartermaster/instructions.md` is added to every worker's brief.
- **`[authority] mode` (retired):** `mode = "authoritative_v2"` is retired and fails config loading. It never had a provisioned authority behind it: with it set, answers, operator closes and other operator writes only failed as unprovisioned. Leave `mode` unset (or `"local_store"`, the same thing). The mode's custody keys (`installation_id`, `history_lineage`, `epoch`, `configured_operator_uid`, `worker_uids`, `operator_keys`, `operator_sockets`) are accepted and ignored so older configs still load.

## Storage backend (`[store]`) and task ID prefixes (`[repo_prefixes]`)

Quartermaster persists all task, operational, and governance state in a local managed PostgreSQL cluster configured with `[store] backend = "postgres"` (the sole supported backend; `quartermaster configure` writes it by default):

- **`"postgres"`:** Routes task CRUD, memory, event log (`LISTEN/NOTIFY`), ticker state, inbox/desk/outbox, circuit breakers, journal, review loops, delegations, jobs, plans, workflows, councils, cards/milestones, messages, signals, leases, watches, timers, schedules, snoozes, source health, friction, and tap replay nonces through the local managed PostgreSQL cluster. Failures (missing cluster, durability mismatch, or unreachable socket) fail closed.
- **Retired legacy Dolt/MySQL backends:** Setting `[store] backend` or `QUARTERMASTER_STORE` to `"legacy"`, `"dolt"`, `"mysql"`, or `"beads"` fails closed with an explicit retirement error. `quartermaster task` and `quartermaster memory` always operate against PostgreSQL, and a config without `[store]` fails with a clear error rather than forking whatever legacy tool happens to be on `PATH`.

Optional `[store]` overrides (`data_dir`, `pgdata`, `config_dir`, `backup_dir`, `socket_dir`, `database`, `port`) let non-default or test clusters live outside the standard XDG paths (`~/.local/share/quartermaster/pg` by default). `authority_witness_dir` is deprecated and ignored; it is still accepted so older configs load. Daemon, CLI, and `quartermaster query` commands inherit these `[store]` overrides from `config.toml`, and so do the lifecycle subcommands (`store init|doctor|backup|basebackup|recover|restore|restore-verify|wal|migrate|install|tls`): each `[store]` key is the default of its flag (`--data-dir`, `--pgdata`, `--config-dir`, `--backup-dir`, `--socket-dir`, `--database`, `--port`), and a flag passed explicitly still wins. Retired `store import`, `store export-legacy` and `store rollback-check` subcommands fail closed. Cryptographic signing and cursor keys (`<state>/tap/secret` and `<state>/events/cursor.key`) always remain local `0600` files strictly outside `PGDATA` so `pg_dump` backups never carry key material.

The store is plain tables: the operational roles (`qm_app` locally, `qm_worker` for remote hosts) read and write `qm_core`, and there is no row-level security or close guard. Migration 11 deliberately widens `qm_worker` to table-wide `INSERT`/`UPDATE` on `qm_core.tasks`, so a remote host with a store bundle can close and reopen tasks like a local one; a remote host is trusted with the store once it has a client certificate. Folding the roles into one is a planned follow-up. Checks live in Quartermaster itself: `gate plan`, `answer --expect`, `CRITICAL:`/`STOP:`/`RUN:`/`AUTO:` markers, circuit breakers, the completion-time verifier (strict gate mode) and autoresearch SHA-256 manifests. `quartermaster close` runs them and closes the task; `quartermaster task close`, `task status <id> closed`, `task update --status closed` run the same checks with `--actor` as the closer.

### Short task ID prefixes (`[repo_prefixes]`)

When creating new tasks, Quartermaster assigns immutable short task IDs of the form `<prefix>-<short>` (for top-level and cross-repo child tasks) or `<parent>.<N>` (for same-repo child tasks):

```toml
[repos]
app = "~/src/app"
infra = "~/src/infra"

[repo_prefixes]
app = "app"
infra = "inf"
```

- Every key in `[repo_prefixes]` must name a configured `[repos]` key.
- Prefix values are normalized to lowercase `[a-z0-9-]` starting with `[a-z]` (max 24 bytes, matching Herdr agent naming rules); invalid values fail config loading closed.
- Prefix precedence on `quartermaster task create` and internal task creation: explicit `--prefix` → `[repo_prefixes][<repo>]` → `[repos]` key (normalized) → primary repo key → `"t"`.
- **Routing invariance:** Repository routing always uses the explicit `repo:<key>` label, never by parsing the task ID prefix back into a repo key.
- **No aliases or renames:** Imported legacy task IDs remain verbatim and unchanged forever; there is no separate display key, alias table, or task ID rename operation.

### Initializing, migrating, and recovering the PostgreSQL store

1. **Initialize and verify the managed Postgres cluster:**
   ```bash
   quartermaster store init
   quartermaster store doctor
   ```
2. **Apply migrations from a newer build** (take a tagged backup first):
   ```bash
   quartermaster store backup --tag pre-migrate
   quartermaster store migrate
   ```
   Migrations 11 and 15 need that backup: `store migrate` refuses them unless the backup directory holds a complete backup from the last day, or you pass `--i-have-a-backup`. Migration 15 renames the task columns, so it can't run beside an older build. Stop the units, the coordinator and any desk client, install the new binary, migrate, then start everything again. Rolling back means restoring the backup and the older binary together.
3. **Take and verify a backup restore point:**
   ```bash
   quartermaster store backup --tag baseline
   quartermaster store restore-verify --file <archive-path-from-backup>
   ```
   `store backup` writes `<archive>.dump`, `<archive>.dump.sha256`, and a backup-time row-parity manifest (`<archive>.dump.parity.json`) from the exact same `REPEATABLE READ READ ONLY` MVCC snapshot (`pg_export_snapshot()` + `pg_dump --snapshot=...`). `store restore-verify` restores that archive into an isolated throwaway cluster and proves SHA-256 integrity, schema head, FK/CHECK constraints, `qm_views.*` read-only execution, and exact per-table row counts and canonical content digests across all `qm_core` tables.
4. **Ensure `[store] backend = "postgres"` is set in `~/.config/quartermaster/config.toml` and smoke-check:**
   ```bash
   quartermaster ticker start
   quartermaster store doctor
   quartermaster task list
   quartermaster query "SELECT status, count(*) FROM qm_views.tasks_v GROUP BY status"
   ```
   Worker, coordinator, and desk environments omit the tasks directory while `[store] backend = "postgres"` is active, because `quartermaster task` reaches the store directly.
5. **Recovery:** Rollback to the retired Dolt/MySQL backend is no longer supported. Fix forward on PostgreSQL or restore from a verified PostgreSQL backup or WAL archive following [docs/store-live-restore.md](store-live-restore.md).

### Remote worker hosts over Tailnet TLS 1.3 (`store tls`)

Off by default: the store listens on its Unix socket only. A remote worker host (see [Worker hosts](#worker-hosts)) can be given direct access to the store as the least-privileged `qm_worker` role, which can create and update open tasks, notes, labels, dependencies and memories but can never close a task, write `qm_auth` or take another role ([docs/design/worker-hosts.md §5.1](design/worker-hosts.md#51-the-postgres-store-direct-tailnet-mtls-with-the-proxy-as-fallback), RFC §2.4):

```bash
quartermaster store tls enable                    # Tailnet addresses from `tailscale ip`, or --listen 100.x.y.z; --server-name <magicdns-name>
systemctl --user restart quartermaster-postgres.service   # once, to bind the Tailnet addresses
quartermaster store tls issue --host server --out ~/server-store-bundle   # or --csr server.csr
quartermaster store tls check                     # on the host, with the bundle at /run/qm-secrets/pg
quartermaster store tls status
quartermaster store tls revoke --host server      # CRL + pg_ident.conf + live sessions, other hosts untouched
quartermaster store tls refresh-crl               # the CRL is valid for a year; doctor warns 30 days out
quartermaster store tls disable                   # back to local-only (keeps the CA and certificate records)
```

- The store listens only on Tailnet addresses (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`; never a wildcard), with `ssl = on` and `ssl_min_protocol_version = 'TLSv1.3'`.
- `pg_hba.conf` gains exactly `hostssl <db> qm_worker <tailnet-range> cert clientcert=verify-full map=qm_hosts` ahead of the existing reject rules; every other TCP connection (other roles, other sources, plaintext, passwords) is rejected.
- Each host's certificate has CN `qm-host-<name>`, which `pg_ident.conf`'s `qm_hosts` map turns into `qm_worker`. `issue` requires an enabled `[hosts.<name>]` with `store_access = "tailnet-mtls"`, and `status` warns if a disabled or non-`tailnet-mtls` host still holds an unrevoked certificate.
- The CA, server certificate, CRL and `tls.json` (the record of every issued certificate) live in `<config_dir>/pg/certs/` (0700, files 0600). `store init --force-config` holds `certs/tls.lock` and keeps the remote sections; `store doctor` checks the certificates, the CRL and that the live server listens only where `store tls` put it.
- `enable`, `issue`, `revoke`, `refresh-crl` and `disable` rewrite the managed `postgresql.conf`, `pg_hba.conf` and `pg_ident.conf` (as `store init --force-config` does) and reload the running store unless `--no-reload`.
- **Tailnet at boot:** With remote hosts enabled, PostgreSQL binds the recorded Tailnet addresses directly and exits at startup if `tailscaled` is not up yet (systemd retries for about 15 s). Start `tailscaled` before the user session, or on Linux allow non-local binds with `net.ipv4.ip_nonlocal_bind=1` (and `net.ipv6.ip_nonlocal_bind=1` for IPv6 Tailnet addresses). `quartermaster store tls disable` returns the store to local-only.

## The task, the profile, and the stop lines

There is no autonomy dial. What authorizes work is the task you wrote, then a repository profile for work nobody authored by hand, then stop lines that always park for you. The design, including why the dial left and how old config and state are treated, is [docs/design/task-authority.md](design/task-authority.md).

**Advisory, in the same way the dial was.** Workers hold their own credentials (`gh`, cloud roles), so Quartermaster enforces only the commands it owns. The profile and stop lines ride in every brief as words an agent reads; nothing parses the profile prose or checks a step against it, because that check would be the dial again.

- **The task text wins.** Briefs tell workers to do the whole task, not to ask permission for steps it implies, and to settle ambiguity themselves unless it is taste or genuinely conflicting evidence. An explicit instruction in a task beats the profile in either direction.
- **`[profiles]`** holds a `default` paragraph plus named groups (`[profiles.own]` with `repos` and `text`). Keys are `[repos]` keys, or the default repo's directory name for unlabeled tasks. A repo nobody listed — including a `repo:` label naming nothing configured — gets the default, and the built-in default is careful: open the pull request and stop. `quartermaster profile [<task>] [--repo KEY] [--json]` shows what resolves, without dispatching anything, and `quartermaster brief <task>` (or `--repo KEY [--role R]` for a task that doesn't exist yet) prints the whole brief a worker would read, rendered by the same code dispatch sends it with.
- **Retiring a profile.** When a set of repos leaves (a job ends, a client goes), `quartermaster profile retire <name>` takes the profile and everything that exists only for it out in one move. Without `--apply` it is a dry run: it lists the `[profiles.<name>]` block, its `[repos]` entries and every other key naming them (`[repo_prefixes]`, `[repo_needs]`, `[hosts.*.repos]`), the schedules that run in those repos (one that names no `repo` runs in the default repo), intake rules that select only those repos (removed, since dropping just their `repos` would widen them to everything) or share a repo with another profile (trimmed), and the open tasks there; `--diff` prints the exact lines of `config.toml` it would remove or rewrite. When the default repo is one of them, `--default-repo KEY` names the `[repos]` key that takes its place, and tasks with no `repo:` label belong to that repo afterwards. `--apply` checks the edit before writing it — the edited file must decode to the current one less exactly the planned keys, and must load — then backs `config.toml` up beside it (`config.toml.bak-<time>-retire-<name>`) and writes it in place, keeping your comments and order; comments directly above a removed table go with it. Tasks are never deleted: open ones are left as they are unless you say otherwise, either at the prompt `--apply` shows at a terminal or with `--tasks hold` (status `blocked`, label `hold`, and a `BLOCKED:` note) or `--tasks close` (closed by you as not done). Restart the ticker afterwards, since it reads repos, schedules and intake when it starts. Without the Postgres store, the tasks live under the default repo unless `tasks_dir` says where, so retiring the default repo is refused until `tasks_dir` is set.
- **Stop lines** are the same in every brief: a production delete or stateful replace, a secret, money the task did not authorize, a message to people outside the team, anything irreversible. A worker parks with a `CRITICAL:` question carrying a `STOP:` line. Only you answer it, it pushes at once instead of batching, and a decision deadline never takes its recommendation — the deadline also screens the question text, so a missing marker does not make a stop routine.
- **Circuit breakers** are the one automated refusal left. A task that repeats a step or keeps failing checks pauses automated steps until you run `quartermaster breaker reset <task>`. There is no global off switch; stop the ticker, hold a task, or edit a profile.

`AUTO:` notes stay for significant steps — a merge, an apply, a decision taken for you — and reach you in the digest. Nothing requires one before routine work. Old `[autonomy]`, `[gates]`, schedule `autonomy`/`allow_actions`, intake `level`, `[decisions] batch_max_class`, `[ci_rerun] min_level` and login `class` fail config load with the replacement named, while dial-era labels and notes on tasks are ignored so history stays readable.

### Editing a task or profile under a running worker

Task text and profiles are read at dispatch, so the ticker tells a running worker when either changes under it. For each task with a live worker it keeps fingerprints — hashes, not copies — of the title, the description outside its acceptance section, the acceptance criteria, and the profile the task resolves to, in `<state>/invalidation.json`. It reads `config.toml` fresh on every pass, because the ticker otherwise hot-reloads only its worker backend and would never see a profile edit; a config that doesn't parse skips the pass and keeps the fingerprints.

When something moves, the worker gets a short notice through the ordinary message queue, with interrupt urgency:

- A running pi turn, native RPC or a local pi worker with a control socket, is steered at its next tool-call boundary. The steer takes the circuit-breaker check and leaves its note, as any steer does.
- Anything that can't be steered — a pane worker mid-turn, a tripped breaker, an older extension — is held outside the agent and delivered at its next rest. A worker already at rest takes the notice as its next turn.

The notice names what changed in plain words ("its acceptance criteria", "the repository profile it resolves to") and points at `quartermaster show <task>` and, for a profile change, `quartermaster profile <task>`. It deliberately doesn't copy the new text. A copy in a message would go stale the moment the task changed again, so the worker re-reads the task itself, the way it did at dispatch, and checks work it has already pushed against what the task says now.

Repeated edits coalesce. A change has to sit still for 45 seconds before anything is sent, so saving a description in pieces produces one notice, not five; edits that never stop still produce one after five minutes, because a worker building to old criteria is the thing this exists to prevent. The notice compares what the worker last heard about with what is true now, however many edits happened in between, and an edit back to the original text sends nothing.

A task with no live worker gets no notice, since its next worker reads the current text at dispatch, and a replacement session — a shift, a context rotation, a fresh dispatch — re-baselines its fingerprints for the same reason. Its record stays while the task does, though, because the sideways half of the pass (below) has a cursor a replacement worker still needs. A `needs_me` worker is waiting on an answer, so its notice waits too and goes out once the task is working again, rather than starting the turn the answer is supposed to start. Notes aren't fingerprinted: workers write those constantly, and a notice per note would train everyone to ignore them.

### When a related task moves

The same pass watches each tracked task's parent, siblings, and dependencies in both directions (`blocks` and `related` edges; `discovered-from` is provenance, and children aren't included, since a parent's worker isn't the plan's integrator by default). Only three things clear the bar: a related task closed, one of its pull requests merged, or a note line its author marked `FINDING:` (a finding that invalidates a sibling's premise) or `INTERFACE:` (a shared file or interface is about to move). The marker is exact uppercase at the start of a line, like `RUN:` and `QUESTION:`, so authors can predict what broadcasts; routine notes, status moves, new PRs and review rounds say nothing here. The worker brief names those two moments and gives workers a typed `tell` for the case where waiting for a digest would waste a sibling's work, and `qm_tell` over MCP is scoped to the same relations.

A digest says plainly that it's information from other workers, not a change to the task: task text stays the authority, and a sibling isn't someone you appointed. Each line names the task, the relation and what happened, with a bounded excerpt (320 runes of the marked line, close reason or PR title) and a pointer at the task. The excerpt is the deliberate exception to the own-task notice's rule about copying nothing — without the author's headline, the worker would re-read the whole sibling task just to learn whether the finding touches it, which is the quota this exists to save, and an append-only note line or a terminal closure is about the least stale-prone text there is.

The bounds are what keep it from becoming a stream. Events coalesce behind the same 45-second debounce and five-minute cap as an own-task change, a digest carries at most eight events with the rest staying pending rather than being truncated away, only one digest is outstanding at a time, and two digests to one worker are at least ten minutes apart. The cursor is durable and content-derived — a close stamp, a PR URL, a note line's hash — so first sight is always a silent baseline (an edge added late, or the upgrade itself, doesn't deliver the plan's history) and a task that sits parked for a week catches up exactly once.

Delivery waits rather than dropping. Nothing is queued while a task is paused, blocked, deferred, held, `needs_me`, waiting on an approval prompt or breaker-tripped, or while it has no worker at all, and a digest queued while the task was working is held by the delivery pass too if the task parks before it lands. The cursor settles only when the message queue reports the digest delivered, so an expiry puts the events back to pending with a fresh deadline. That's also the recovery story: Quartermaster has several recovery briefs and no single one to wire a digest into, so the durable queue plus this cursor covers them all, and a replacement worker gets its pending digest with interrupt urgency on the first pass that sees it working, which steers its recovery turn where the transport can steer. A paused task isn't a thread at all, so its events are noticed on the pass where it returns and wait out the usual debounce.

`quartermaster desk metrics --since 14d` (add `--json` for the numbers as fields, under `coordination`) is how you tell whether any of it helped. The coordination section reads records that already exist: digests delivered and queued, worker-sent messages against a baseline of four ever, plan broadcasts sent and delivered with late joiners counted as their own figure, worker questions asked and where they stand (answered, defaulted, late, still open, and time to answer), interface negotiations proposed and where they stand (agreed, defaulted, escalated, still open, and rounds used), file claims made and where they stand (granted unowned, released, kept, expired, still open, and time to answer), partial-work handoffs made and where they stand (left on a plan, picked up, reached the coordinator unclaimed, still open, and time to pickup), reviewer questions asked and where they stand (answered, defaulted, answered late, still open, and time to answer) with rounds a task split by whether a reviewer asked, tokens and tool calls to the first edit on parallel tasks, review rounds, and closures whose reason said plainly the work duplicated or was superseded. Two of those figures need reading honestly. First edit covers fresh pi and Claude Code worker sessions on tasks with a parent or a dependency edge, and an edit is an edit/write tool call, so shell-mediated edits and Codex sessions aren't in it; sessions that started and never edited are counted beside it. Nothing records a closure kind, so the duplicate figure is derived from the close reason's words and only catches closures that said so. Compare a fortnight either side of the change on similar work, and be suspicious of any one number on its own: digests delivered going up only proves the ticker is talking. Questions read the same way: a default isn't a failure by itself, since it's the outcome the asker chose, but a high share of them says recipients can't be reached inside the deadline, and questions asked at all is the number that says whether workers know the verb exists.

### Correcting a whole plan

A digest carries news between workers and a tell corrects one worker. Neither fits the moment the coordinator learns the plan's shared premise was wrong, because telling each running worker by hand reaches exactly the workers who happen to be running. The worker dispatched tomorrow is the one most likely to build against the old premise, since its task was written before the correction, and it's the one nobody told.

`quartermaster broadcast <plan-task> "<the correction, and what it invalidates>" --key <plan>-<short-name>` records the correction against the plan instead. A plan is the task and its descendants, however deep, and the ticker resolves who's on it on every pass. Running workers get one copy with interrupt urgency, so a pi turn is steered at its next tool-call boundary and a pane worker takes it at its next rest. A worker dispatched later finds the current broadcasts in its brief, in a section `quartermaster brief` previews exactly, and a task added to the plan while it's already running picks them up on the next pass. A task that depends on the plan without being on it doesn't get one; the digest already tells a dependent when its dependency moves.

How long a broadcast stays current is the sender's call, bounded: a week by default, thirty days at most with `--not-after`, because a correction that has to hold longer than that is a change to the plan and belongs in the task text. `--supersedes <msg-id>` replaces an earlier broadcast to the same plan and `quartermaster broadcast withdraw <msg-id>` takes one back. Either way a copy still waiting in the queue is canceled rather than delivered, and the next pass re-queues whatever remains current, so nobody reads a correction nobody stands behind. A copy's own deadline is the earliest of the broadcasts it carries, which means an expiry while it waits doesn't take the rest down with it.

The labelling runs the other way from a digest, on purpose. Only the coordinator, the desk or the operator may broadcast — a worker's verbs stay the typed tell and the marked note line — so the header and the text call it a correction to act on rather than a sibling's say-so. Task text is still the authority, and both say the task wins a conflict and the worker should say so plainly instead of quietly picking one. The broadcast is also written onto the plan task as a `BROADCAST` note, with its withdrawal beside it later. That note is the copy a reviewer reads, and it's where a worker goes for the older broadcasts its brief counted rather than printed.

Nothing waits for an acknowledgement and nothing blocks on a recipient. Nothing is queued while a task is paused, blocked, deferred, held, `needs_me`, waiting on an approval, breaker-tripped, parked or workerless, since the record is durable and queueing early would only throw away the interrupt. A task picks the correction up when it returns to work, if it's still current then, and everything it missed arrives as one message: at most eight broadcasts printed in full, the newest ones, with the older remainder as a count and a pointer at the plan's notes. A plan where nobody ever returns is a complete outcome. The broadcast expires, `broadcast list` says so, and nothing is left waiting.

### A question that always ends

Sometimes a digest isn't enough, because only one worker knows the thing and nobody has written it down. `quartermaster question ask <related-id> "<the question>" --default "I'll assume <X>, because <why>" --key <task>-<short-name>` asks it, and the default is the whole design rather than a nicety on top of it. The verb refuses a question without one. A question with no default is a worker blocked on another worker, and that worker may be dead, paused, never dispatched, or simply deep in a turn that doesn't end. Quartermaster can't make them cooperative, so it makes the asker state the assumption it would build on anyway.

The asker keeps working on something else meanwhile. The brief says so and so does the verb's own line, because idling is the failure this flow exists to prevent, and `needs_me` isn't the answer either — a person isn't the one who knows. The ticker interrupts the recipient on its next pass, with the default it's racing and the exact answer command, and the question interrupts because somebody is waiting on it. Thirty minutes is the default wait (`--within 2h` for more, a day at most), since a turn's p90 is twenty-one minutes and a question that can wait longer than a day belongs in the task, where a person can see it.

Every question ends, and it ends on time. Settlement doesn't look at the recipient's worker at all, so dead, paused, blocked, deferred, held, `needs_me`, approval-waiting, breaker-tripped, parked and never dispatched all default at the same moment, and the harness interrupts the asker telling it to take its own default. A recipient who closes before answering defaults the question at once instead of making anyone wait out the deadline, and asking a task that's already closed is refused with the default in the message. A recipient who comes back before the deadline gets interrupted then, because the copy waits for a live worker the way a broadcast's does.

An answer that arrives after the deadline is delivered, labelled late, with the default beside it. Dropping it would be tidier and worse: the asker has already built something on its default, and the useful thing is for it to check that work. One late answer is the bound, a second answer of any kind is refused, and an answer that beats the ticker to an expired deadline still counts as late, because the asker was promised an outcome at the deadline. Only the recipient's worker may answer, plus the coordinator or the operator stepping in for a worker who isn't there. "I don't know yet" is a real answer and the copy says so, since it tells the asker its default is the right thing to build on.

Scope is the tell scope — parent, sibling, or a task it depends on or that depends on it, derived from the two tasks alone — and both verbs are in MCP as well as the CLI (`qm_question_ask`, `qm_question_answer`), because that's where workers work. The coordinator gets answering alone, since an answer goes to a task's worker and the coordinator has no task. An answer is the other worker's information about its own work, not an instruction, and the header says so whatever the text claims.

If the asker dies while its question is out, the answer or the default waits outside the agent for a week and lands in the replacement worker's recovery, and a parked asker isn't woken by it. The question, the default and the outcome are also noted on the asker's task, which is what a replacement reads first and what a reviewer needs to see which assumption the work rests on. `quartermaster question list <task>` shows where each one stands.

### A shared interface, in at most two rounds

Two workers about to build on the same signature shouldn't each guess, and they also shouldn't refine it until the quota is gone. `quartermaster interface propose <related-id> "<the signature>" --at "<where it lives>" --default "I'll ship this as proposed" --key <task>-<short-name>` opens the negotiation, and all three parts are required: the interface itself, where it lives, and what the proposer builds unanswered. The harness counts the rounds the way a review loop counts its own. A round is one position put to the other side, so the proposal is round one and the recipient's counter — stated in full, with `--reason` saying what the proposal breaks — is round two. There is no round three to send.

The proposer can accept the counter, or counter back. Countering back doesn't reach the recipient as another round; quartermaster records it as the proposer's final position and escalates. That's the cap doing its job rather than failing, because another exchange between the same two workers is the thing that already didn't work. Escalation is one item in the coordinator's inbox carrying both positions, both reasons and where the interface lives. Neither task goes `needs_me` and nobody idles: both workers are told to build on the stated default, keeping the interface in one place, until the coordinator decides with a tell to both or a plan broadcast.

Silence ends it too, and which round it's in decides how. Nobody moving in round one puts the stated default in force, because nobody took a position against it. Nobody moving in round two escalates instead, since a counter on the table isn't consent to the default and rewarding a proposer for ignoring one would teach exactly that. A task closing mid-negotiation follows the same rule at once rather than at the deadline. The deadline belongs to the round — thirty minutes by default, a day at most — and a counter restarts the wait the proposal asked for. Settlement looks at neither worker, so dead, parked, paused, blocked, held and never dispatched all settle at the same moment, and a copy only ever interrupts a live, working recipient.

An agreement lands on both tasks as `INTERFACE-AGREED`, with the settled shape and where it lives, so it survives restarts and a reviewer can see what the work rests on. The marker deliberately isn't `INTERFACE:`: the digest would pick that up from both tasks and deliver the same agreement twice to every sibling. The two parties get the outcome directly, and a plan-wide correction stays the coordinator's broadcast to make. Task text still outranks an agreement — if the settled interface conflicts with what a task says, the task wins and the worker is told to say so plainly. `quartermaster interface list <task>` shows where each one stands, and the coordination metrics count them as a cohort: proposed, agreed, defaulted, escalated, still open, and rounds used.

### Claiming a file a sibling owns

A worker sometimes needs a file the plan gave somebody else, and editing it anyway is how two branches meet at merge time. `quartermaster claim internal/store/ops.go --why "the client needs a GetMessage the store doesn't expose"` asks properly. Leases already existed for this, with fencing tokens and MCP tools, and almost nothing used them, because claiming was never in a brief and nothing noticed a claim to tell the other side. A granted claim is still an ordinary lease, so expiry, fencing and the ticker's lease reaping keep working unchanged.

Ownership is the hard part, since the common case has no lease at all: boundaries were set in task text, so a claim is usually against a sibling who never took a lock. The ticker resolves the owner itself and records the evidence. A live lease wins first, including over the claimant's own `--owner` guess. Then a related task whose running worktree has actually touched the file, then the owner the claimant named, then the one related task whose text names the path when exactly one does. If nobody owns it, the claimant gets the lease at once rather than burning a deadline asking a worker who doesn't exist.

"Actually touched" has an honest source and real limits. For each related task with a live agent, the ticker reads that agent's working directory: `git status --porcelain` for the file, then commits since the merge-base with `origin/HEAD` when there is one. It sees dirty work and work committed on the branch, in local worktrees whose worker is running now. It can't see a workerless task's worktree, a remote host's checkout, a file touched and then reverted, or edits made before the merge-base. That's why the evidence decides who gets asked rather than settling anything, and the copy says what was seen. A pass with a partial agent list resolves nothing, because it would call a busy file unowned.

The owner gets one move: release it, and the claimant holds the lease at once with the fencing token rising, or keep it with `--reason` saying what's still in flight and when they'll be out. Nobody gets woken to be asked — paused, blocked, deferred, held, `needs_me`, approval-waiting, breaker-tripped, parked and workerless owners are never interrupted — and an unanswered claim expires at its deadline (thirty minutes by default) whatever the owner was doing. Expiry never steals the lease. It puts one item in the coordinator's inbox instead, because the claimant is still short a file and only the coordinator can reassign one, which it can do by answering the claim itself. An owner who closes grants the claim at once. One claim a file stays open at a time; a second claimant is refused with the first claim's id rather than queued, since a queue of workers waiting on one file is a plan problem.

Task text stays the authority throughout. When the owner's task names the file, the copy says the plan assigned it there, and a release against that boundary raises a coordinator item. Two workers agreeing between themselves doesn't quietly rewrite a plan. A claim also never widens the claimant's task, and the outcome says so, along with the warning that uncommitted work in the other worktree isn't in yours. `quartermaster claim list <task>` shows where each one stands, and the coordination metrics count claims made, granted unowned, released (with releases against task text as their own figure), kept, expired, still open, and time to answer for the owners who answered.

### Handing partial work to a sibling

A worker sometimes has to put work down half-done, because it turned out to be somebody else's, because its task ended, or because it died. `quartermaster handoff <related-task> "the retry client, half wired" --proven "go test ./client/ passes" --unproven "nothing has talked to a real server" --stopped "mid-refactor of Client.Do"` hands that work over properly. This is checkpoint recovery pointed sideways: recovery already knows the shape that works, which is saying where the run stopped, saying what was verified and what wasn't, showing the worktree as it actually stands, and telling whoever picks it up to verify rather than trust.

The sender states what's proven, what isn't and where it stopped, and the verb refuses the handoff without any of the three. A handoff without its caveats is a trap, since the recipient builds on work it can't weigh. "Nothing is proven" is a real answer and a useful one; leaving the field out isn't. Quartermaster then adds what it can check itself and labels the two halves plainly: the branch, its HEAD, the worktree, the uncommitted paths and the commits since the merge-base with `origin/HEAD`. The copy says outright that "proven" is the sender's claim rather than an observation, because there's no durable test or checkpoint record to attach. Verified checkpoints exist only inside a pi session scan at recovery time, and implying the harness watched the tests pass would be worse than saying it didn't.

The worktree is found by branch, not through a live agent. Handoffs often follow a worker dying, so the evidence read that works for file claims is exactly the one that can't see this case. The limits stay honest in the copy itself: a branch with no worktree gives a HEAD and its commits, and the evidence says quartermaster can't tell you whether uncommitted work was lost with a worktree rather than calling the tree clean. A remote host's checkout still isn't visible, and work quartermaster can't find at all is reported as work it couldn't find.

A handoff goes to a named related task — parent, sibling, dependency or dependent — or onto the sender's plan with `--plan`, naming its parent. The plan form exists because the receiving task often doesn't exist yet, and requiring one would refuse the case the flow is for. The two forms reach people differently on purpose. A named recipient whose worker is live and working gets one interrupt, so paused, blocked, deferred, held, `needs_me`, approval-waiting, breaker-tripped, parked and workerless work is never woken. Current handoffs also print in the dispatch, shift and recovery brief, which is what reaches a recipient who's dead, parked or not yet dispatched. A plan handoff rides the brief of every task dispatched under that plan and interrupts nobody, since offering work to a whole running plan is spam.

Pickup is explicit (`quartermaster handoff pickup <msg-id>`) and it's a claim of ownership rather than a receipt, so two workers can't rewrite the same branch. Nothing waits on it. The sender is free the moment the handoff is recorded, and if nobody has claimed it within a day the ticker raises one manual-clearing item in the coordinator's inbox — not `needs_me`, because nobody is blocked and what's wanted is a decision about who owns some work. The handoff stays pickup-able afterwards, with the expiry on the record, and it keeps printing in briefs. Expiring it into nothing would lose the pointer to the work at exactly the moment somebody finally needs it, and an unclaimed handoff is the one most likely to be redone from scratch. A named recipient who closes surfaces the handoff at once, on the same terms.

The branch isn't frozen and no patch is taken. A frozen patch goes stale the moment anyone touches the tree, and it quietly becomes a second copy of the work to reconcile. Instead the anchor records the HEAD and the dirty files at handoff time, and every later reading — the copy, the brief section, the pickup itself — re-reads the worktree's HEAD and says plainly when it has moved. A sender who keeps committing isn't blocked; the divergence is visible to whoever inherits it, with the caveats labelled as describing the older commit. That's the honest version of the guarantee, and the receiving wording matches it: verify what you inherited, re-run the verification the "proven" line claims, read the diff, don't repeat an outward action whose outcome you haven't confirmed, and say so plainly if the work is in worse shape than the caveats said.

`quartermaster handoff list <task>` shows where each one stands, both verbs are in MCP (`qm_handoff`, `qm_handoff_pickup`, with pickup available to the coordinator so it can place unclaimed work), and the coordination metrics count handoffs made, the share left on a plan, picked up, reached the coordinator unclaimed — including any taken afterwards, so the figure doesn't shrink when somebody finally does the right thing — still open, and time to pickup.

### A reviewer asking before it flags

Review loops run about two rounds a task, and some of that second round is a reviewer flagging a constraint it couldn't see: the odd retry bound is what the upstream rate limit allows, the duplicated check is there because the caller doesn't always run the first one. `quartermaster review ask <task> "was the three-attempt bound deliberate?" --flagging "client.go:88: retries stop at three, so a slow upstream loses the request"` is that minute instead of that round. It's also the one sibling-messaging flow that can do real damage, because a reviewer that negotiates too much stops being independent, so the harness enforces the bounds rather than asking a brief to.

One question a round, counted under the review loop's own lock, whatever became of the first one. A second ask is refused with the first one's id, and a second answer is refused too. One is the cap because the useful case is a single thing that looks deliberate; a reviewer with four questions hasn't finished reading the diff, and a conversation would let the implementer talk it out of findings one at a time. There's no setting for it, either, since a round that could be given five questions would be a negotiation and the point is that it isn't one.

The loop record decides who may ask, not the task relations the other flows use. A spawned reviewer takes the implementer's parent, so the pair are siblings when there's a parent and complete strangers when there isn't, and widening the relation to cover it would let any task talk to anything that once reviewed it. The loop knows exactly who holds the round, and the verb only exists while a verdict is pending. Only the implementer may answer. The coordinator can't answer on its behalf here, unlike a worker question, because the record sits beside the verdict as the implementer's own account of its code and it has to be that or nothing.

`--flagging` is required, because "was this deliberate?" can't be answered without knowing what's about to be flagged, and the finding is what makes the exchange readable afterwards. Silence means the reviewer flags it as written, unless it stated another `--default`. That default isn't the reviewer's to forget: an unanswered question that quietly dropped a finding would be the implementer winning by not replying. The deadline is half an hour, two hours at most, and a closed implementer or a verdict recorded while the question was open settles it at once. Paused, blocked, deferred, held, `needs_me`, approval-waiting, breaker-tripped and parked work isn't interrupted to try, so a dead implementer can't stall the round. A late answer is delivered labelled late, once, and it doesn't reopen a recorded verdict.

What the harness can't enforce, the wording carries. The implementer's copy says explain the constraint or concede the point, don't argue the verdict, and don't widen the round. The copy back says the answer is information and not a verdict, tells the reviewer to verify the constraint in the code — read the caller it names, check the limit it cites, run the test it points at — and to flag the finding anyway when the explanation doesn't hold up, because an implementer explaining its own code is the most interested witness available. It also asks the reviewer to say in its summary what the answer changed, including when it changed nothing.

The exchange sits beside the verdict whether the summary mentions it or not. `review verdict` writes it into the `REVIEW VERDICT:` note, `review status` prints it under its round, and both tasks carry it from the moment it's asked. A verdict shaped by a conversation nobody can see isn't one anybody should trust.

The reviewer brief names the moment in one line, and the round prompt carries the exact command with the task filled in, which is where the reviewer is actually holding a diff. The implementer's brief doesn't mention the verb: the message labels itself and explains what an answer is. There's no MCP tool, since the verdict itself is CLI-only and a question that lives beside it shouldn't be reachable from somewhere the verdict isn't.

The coordination metrics count reviewer questions asked, answered, defaulted, answered late and still open, time to answer, and rounds a task split by whether a reviewer asked. That split is descriptive and the rendered line says so. A reviewer asks when something looks deliberate, which already means the diff was harder to read, so the two groups weren't the same work to begin with, and reading the difference as the flow working or failing is the easiest mistake available. The honest comparison is rounds a task overall — 1.89 in the baseline, 2.0 across 151 tasks on the live readout — for a fortnight either side, on similar work.

### Automated verification and human approvals

Machine verification always runs, and your approval is a separate line:

- **The close verifier always runs.** `quartermaster close` by a worker or the coordinator runs `[verifier]` against the task's acceptance criteria, including attested close when a criterion cannot be checked mechanically. A failed verdict keeps the task open; a run that could not check never closes it and spends no round. You closing a task as the evaluator is the one skip, noted as such.
- **`review:required` always holds for automated review**, with rounds bound to the head SHA. Findings go back to the worker; you are reached when rounds are exhausted or the evidence cannot settle the call.
- **`gate plan`, merge readiness, locks and passkeys do not care what a profile says.** A preview with deletes fails, a merge re-reads approval, threads, ownership and checks from GitHub, and stop-line desk decisions still ask for a fresh assertion.

What reaches you: stop lines, human-only input, product or preference calls no run can settle, genuine dead ends, exhausted verification, and a tripped breaker. Intake rules and schedules are your authorization by themselves; their eligibility guards, capacity and backoff remain, but dispatch does not re-check your rule against a number.

### Merging without an approval (`[merge] self_merge_repos`)

By default a direct merge (and the ticker's `ready to merge`) needs an independent, write-capable reviewer's approval of the exact head, even where GitHub requires no review. In a personal repository nobody else approves, so that floor blocks every merge. `[merge] self_merge_repos = ["owner/name", ...]` (matched case-insensitively against the PR's canonical URL; entries must be `owner/name`) waives only that approval, and only when all of these hold: the repository is listed, GitHub requires no approving review on the base branch (an empty review decision), and the PR's author is the authenticated user. Everything else still blocks: fresh current-head evidence, open or unpaged threads, incomplete review history, any change request, and GitHub mergeability (merge state `CLEAN`, `UNSTABLE` or `HAS_HOOKS`). On top of that the waiver needs at least one passing check and none failing or pending, counting advisory `ignore_checks` failures, so a red or check-less head is never merged unreviewed. Native `--auto` stays refused on such bases. The board and notifications show `approval not required (self_merge_repos)` where an approval would otherwise be named. Leave it empty (the default) to keep the floor everywhere.

### Live time and resource clocks

Quartermaster surfaces real operational clocks directly from the configured limits and live state — without adding synthetic token caps or changing enforcement behavior:

- **Verifier time limit (`[verifier] minutes`):** surfaced directly from the configured per-run timeout (default `15m`) and `max_rounds` (default `2`).
- **Active delegation waits/deadlines:** open delegations with a persisted deadline or an active, unexpired `--wait` caller surface their live countdown in `quartermaster context` and wakeup clock headers (expired wait sidecars from crashed callers are ignored).

Live coordinator wakeup messages (pi-rpc inbox, delegation, recovery, and dialog-answer prompts in `coordinator_exec.go`, plus non-pi ticker inbox nudges in `ticker.go`) attach these clocks on a single `[quartermaster.clocks]` metadata line after line 1 so every existing line-1 machine-parsed prefix stays unchanged. See [docs/thread-state.md](thread-state.md#real-time-and-resource-clocks) for full text, compact, and JSON layout details.

## Worker hosts

Workers can run on other machines, each running a headless herdr server that the desktop's herdr reaches as a saved machine (`herdr machine add --label server server.local`); see [docs/design/worker-hosts.md](design/worker-hosts.md). Only dispatch and queued briefs know about hosts so far; the ticker, resume, resolve and sweep still act on `local`.

```toml
schedule = "manual"       # local unless --host or a host: label; "auto" is not built yet

[hosts.local]             # optional: local is implicit and carries every label
slots = 5

[hosts.server]
machine = "server"        # the herdr machine label
ssh = "server.local"      # for git and probes, through the host's worker container
cores = 24
ram_gib = 15              # slots = 0 derives min(cores/4, (ram_gib-3)/4) = 3
labels = ["go-heavy"]
repos = { herdr-quartermaster = "~/src/herdr-quartermaster" }  # name -> path on the host
runtime = "podman"        # podman (default) or docker; container = "qm-worker"
# store_access = "tailnet-mtls"  # the one way in, and what unset means (quartermaster store tls)

[repo_needs]              # host labels every task in a repo needs
infra = ["aws"]
```

`quartermaster dispatch <task> --host server` fetches the base branch in the host's clone (`ssh server.local podman exec -i qm-worker git -C ... fetch`), creates the worktree and starts the worker through `herdr --machine server`, and labels the task `host:server`. Later dispatches and `focus` go to the host the label names; `--host` moves it. A host must be enabled, list the task's repo (the default repo by its directory name) and carry every label the task needs (`needs:<label>` labels and `repo_needs`); `--force` skips the label check. On a remote host the pane gets the actor and its store bundle, so `quartermaster task` there reaches the desktop's store directly. Briefs for a remote agent that is not ready queue in `outbox/<host>/<agent>.md`. `quartermaster host list` prints the registry with each host's slots and how it reaches the store (`store=socket` on local, `store=tailnet-mtls` on remote hosts).

`store_access` says how a remote host's workers reach tasks in the PostgreSQL store, and there's one way now: `"tailnet-mtls"`, which is also what an unset value means. `quartermaster store tls issue` gives the host a client certificate for direct Tailnet TLS 1.3 access as `qm_worker` (see [Remote worker hosts over Tailnet TLS 1.3](#remote-worker-hosts-over-tailnet-tls-13-store-tls)). The forced-command SSH proxy went with the `bd` shim, so a config still naming `"bd-proxy"` is refused with a message saying what to do instead, rather than being quietly reinterpreted. `local` takes no `store_access`; it always uses the Unix socket.

## Feature-specific configuration guides

- Worker roles (`[roles.<name>]`): [docs/roles.md](roles.md)
- Pre-PR review loop (`[review]`) & chained rollouts: [docs/workflow-delivery-loop.md](workflow-delivery-loop.md)
- Read-only verifier (`[verifier]`): [docs/verifier.md](verifier.md) and [docs/pi-verifier.md](pi-verifier.md)
- Approval taps & Tailnet Web Inbox (`[tap]`): [docs/approval-taps.md](approval-taps.md)
- Desktop alerts (`[desktop]`): [docs/desktop-alerts.md](desktop-alerts.md)
- Outbound notifications & event feed (`[notify]`): [docs/notifications.md](notifications.md)
- Declarative watches (`[watches]`): [docs/watches.md](watches.md)
- Standing scheduled missions (`[schedules.<name>]`): [docs/schedules.md](schedules.md)
- Backlog intake (`[intake]`): [docs/intake.md](intake.md)
- Backlog expiry (`[backlog]`): [docs/backlog.md](backlog.md)
- Login helper (`[login]`, `[[logins]]`): [docs/logins.md](logins.md)
- Distill skill (post-mortems; `[distill]` is retired): [docs/distill.md](distill.md)
- PostgreSQL live restore & backup row-parity verification (`[store]`): [docs/store-live-restore.md](store-live-restore.md)
- Agent backends: [docs/agents.md](agents.md), [docs/pi.md](pi.md), [docs/agy.md](agy.md)
