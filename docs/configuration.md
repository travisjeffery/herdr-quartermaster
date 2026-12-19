# Configuration and the Autonomy Dial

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
ask = []                  # bash commands (JS regexps) a hook would ask about that wait for `quartermaster answer` instead of blocking
ask_timeout = "10m"       # how long such a command waits before it blocks anyway

[agents.claude]           # per-kind environment, exported in the agent's pane before it starts
env = ["CLAUDE_CODE_ENABLE_TELEMETRY=1", "OTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example.com"]
args = ["--model", "claude-opus-5-5[1m]"]                     # workers
coordinator_args = ["--model", "claude-fable-5-2[1m]"]        # the coordinator, in place of args
bypass_args = ["--dangerously-skip-permissions"]   # after args, only for a worker under a 9 lease (the default; [] turns it off)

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

# [gates]                 # deprecated and optional; verification always runs ("Automated verification" below)
# mode = "strict"         # legacy only: read as an explicit human bound at the dial as written.
                          # "fast" is accepted and unchanged from the automated model.

# [merge]                 # merge readiness exceptions; omitted = an independent current-head approval is always required
# self_merge_repos = ["owner/name"]  # your own PRs here merge on green without an approval, only where GitHub
                          # requires no approving review on the base; threads, checks, ownership and task
                          # permission still gate (see "Merging without an approval" below)

[autonomy]                # the 0-9 dial (docs/design/autonomy-dial.md; these are the defaults)
level = 4                 # the global level for tasks without an autonomy:N label; 3+ also auto-closes
                          # and auto-resolves (was auto_close/auto_resolve)
max = 7                   # the ceiling for standing levels; 8 and 9 only by lease (`autonomy level 8 <task> --for 4h`)
prod = []                 # globs naming production targets; unmatched targets are class 6 (or 5 if matching
                          # dev), here (or with no target or no prod patterns) 7; prod always beats dev
dev = []                  # optional globs naming class-5 dev targets (only when prod is set and doesn't match)
widespread = 5            # deletes past this are class 9
merge_class = {}          # e.g. { infra = 7 }: a repo whose main deploys on merge

[autonomy.budget]         # per rolling hour, enforced by `autonomy check`; 0 is no limit
steps = 30                # AUTO steps of any class, per task
applies = 3               # class 6+ steps, per task
dispatches = 5            # coordinator dispatches, all tasks
# Read for one release: default = true is level = 7; enabled = false caps max at 2;
# decide, install, merge or apply = false cap max at 1, 2, 3 or 5.

[tap]                     # answer approval prompts from a phone (docs/approval-taps.md); off unless enabled
enabled = false
devices = ["my-phone"]    # Tailscale node names allowed to tap; anything else is refused
# port = 8642             # bound to this machine's Tailscale address only
# standalone = false      # true: the ticker leaves the web server to its own service
                          # (`quartermaster tap service install`); read when the ticker starts
# passkey_per_decision = "critical"  # self-host passkey sessions: "critical" (default) lets the unlocked
                          # session answer routine decisions and asks a fresh passkey only for CRITICAL,
                          # class 8/9, --require-passkey cards, level 8/9 or leases, merge, the global level,
                          # autonomy on/off and close; "all" asks one for every decision (the behaviour before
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
enabled = true            # defaults are all true; set individual keys false to silence
pr_merged = true          # PR merged
pr_green = true           # open non-draft PR checks green & awaiting review
pr_ready = true           # open PR ready to merge
needs_me = true           # task enters needs_me or worker hits an approval prompt
blocked = true            # task enters blocked status
needs_me_summary = true   # include task ID + 1-line sanitized summary (never tap URLs or secrets)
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
fresh_context = true      # compact a running worker at the budget, start a fresh session in place of resuming one past it, compact pi-rpc workers between turns; false rolls back
context_budget_tokens = 0 # 0: 200000; otherwise 100000..16777216

[inbox_runner]            # retired with the headless inbox runner; its keys load and are ignored

[ci_rerun]                # bounded ticker auto-rerun for transient CI infrastructure flakes
enabled = true            # automatically run `gh run rerun <run_id> --failed` on pure infra flakes
max_reruns = 2            # max auto-reruns per (pr, head_sha) before surfacing checks_failing; 0 disables
min_level = 3             # minimum task autonomy level required to auto-rerun failed CI jobs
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
# autonomy = 3            # optional per-task autonomy:N cap (0..[autonomy] max, never 8/9)
# allow_actions = []      # optional explicit action-table names (no class-9 settings actions)
# lock = "flake-sweep"    # optional shared resource lock -> adds lock:<name> label
# auto_dispatch = false   # default false (creates open task + schedule_created); true gates Class 3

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
# level = 4               # optional, 0-7: after dispatch the task gets autonomy:<lower of this and its dial level>; never raises

# [login]                 # a helper task completes a recognised login RUN: (docs/logins.md); validated on load
# enabled = false         # the one switch; off, nothing happens whatever else is set
# class = 5               # impact class, checked against each waiting task's level
# retry_hours = 6         # no new attempt sooner than this after a blocked helper
# hosts = []              # optional; when set, the helper also stops if the sign-in flow leaves them
# browser = ["omarchy", "agent", "browser"]  # optional argv prefix the helper drives the browser through
# passkey = "auto"        # password-manager mode: auto (default), passkey or never
# vault = "agents"        # optional vault the helper may take credentials from
# [[logins]]              # optional: custom login commands and overrides; wins over a built-in recogniser
# name = "portal"
# run = "portal-cli login --env dev"         # matched exactly after whitespace is collapsed
# verify = ["portal-cli", "whoami"]          # argv, no shell; exits 0 when signed in, prints no credential
# enabled = true          # false keeps this command with the operator; also hosts, class, retry_hours, passkey, vault, role

[distill]                 # retired: distill is a baked skill (docs/distill.md); its keys load and are ignored

[decisions]               # optional decision deadlines (docs/desk.md, "Decision deadlines"); PostgreSQL store only
deadline_hours = 0        # default 0 = off; 1..720 acts once on a needs_me question (not CRITICAL, not RUN:) open this long in the decision ledger
on_timeout = "park"       # "park" (default) snoozes the task for another deadline_hours; "recommend" takes the worker's
                          # recommendation through the needs_me gate (never CRITICAL, RUN:, passkey, class 8/9, or above the
                          # task's level). "recommend" reverses "a wait is a state, not a timeout" for the questions it covers.
batch_at = []             # optional decision batches (docs/desk.md, "Decision batches"); any store. Local 24-hour "HH:MM" times,
                          # no duplicates, e.g. ["07:30", "16:00"]. Default empty = push each needs_me question as asked.
batch_max_class = 7       # 0..7 (default 7): a question with a CLASS line at or below this waits for the next batch_at time;
                          # CRITICAL, RUN:, approval prompts, passkey cards, no CLASS line, a higher class, and class 8/9 push at once.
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
- **`[agents.<kind>] bypass_args`:** Follow `args` only when a worker starts on this machine under a 9 lease; the coordinator never gets them. They default to `--dangerously-skip-permissions` for Claude and `--dangerously-bypass-approvals-and-sandbox` for Codex; Muse, pi and agy have none (agy's own switch, `--dangerously-skip-permissions`, is there if you name it), and `bypass_args = []` keeps a kind off bypass. A launch mode is fixed when the agent starts, so when a worker's level crosses 9 (set, lowered, lease expired or autonomy turned off) the ticker waits for it to go idle, asks it to `/exit`, and resumes it with the right args, keeping the conversation. A worker due that relaunch gets no prompts, queued briefs or level notices first. A worker at `needs_me` is left until it is answered.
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

- **`"postgres"`:** Routes task CRUD, memory, event log (`LISTEN/NOTIFY`), ticker state, inbox/desk/outbox, autonomy dial/leases/breakers, journal, review loops, delegations, jobs, plans, workflows, councils, cards/milestones, messages, signals, leases, watches, timers, schedules, snoozes, source health, friction, and tap replay nonces through the local managed PostgreSQL cluster. Failures (missing cluster, durability mismatch, or unreachable socket) fail closed.
- **Retired legacy Dolt/MySQL backends:** Setting `[store] backend` or `QUARTERMASTER_STORE` to `"legacy"`, `"dolt"`, `"mysql"`, or `"beads"` fails closed with an explicit retirement error. `quartermaster task` and `quartermaster memory` always operate against PostgreSQL, and a config without `[store]` fails with a clear error rather than forking whatever legacy tool happens to be on `PATH`.

Optional `[store]` overrides (`data_dir`, `pgdata`, `config_dir`, `backup_dir`, `socket_dir`, `database`, `port`) let non-default or test clusters live outside the standard XDG paths (`~/.local/share/quartermaster/pg` by default). `authority_witness_dir` is deprecated and ignored; it is still accepted so older configs load. Daemon, CLI, and `quartermaster query` commands inherit these `[store]` overrides from `config.toml`, and so do the lifecycle subcommands (`store init|doctor|backup|basebackup|recover|restore|restore-verify|wal|migrate|install|tls`): each `[store]` key is the default of its flag (`--data-dir`, `--pgdata`, `--config-dir`, `--backup-dir`, `--socket-dir`, `--database`, `--port`), and a flag passed explicitly still wins. Retired `store import`, `store export-legacy` and `store rollback-check` subcommands fail closed. Cryptographic signing and cursor keys (`<state>/tap/secret` and `<state>/events/cursor.key`) always remain local `0600` files strictly outside `PGDATA` so `pg_dump` backups never carry key material.

The store is plain tables: the operational roles (`qm_app` locally, `qm_worker` for remote hosts) read and write `qm_core`, and there is no row-level security or close guard. Migration 11 deliberately widens `qm_worker` to table-wide `INSERT`/`UPDATE` on `qm_core.tasks`, so a remote host with a store bundle can close and reopen tasks like a local one; a remote host is trusted with the store once it has a client certificate. Folding the roles into one is a planned follow-up. Gates live in Quartermaster itself: the 0–9 autonomy dial, `gate plan`, `answer --expect`, `CRITICAL:`/`RUN:`/`AUTO:` markers, the completion-time verifier (strict gate mode) and autoresearch SHA-256 manifests. `quartermaster close` runs them and closes the task; `quartermaster task close`, `task status <id> closed`, `task update --status closed` run the same checks with `--actor` as the closer.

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

## The autonomy dial

**Advisory.** Workers hold their own credentials (`gh`, cloud roles), so quartermaster enforces the dial only in the commands it owns: `dispatch`, `resume`, `answer`, `stale --release`, the ticker's auto-close and launch modes. Everything else rests on the worker running the check, and `autonomy level` says so. A later phase moves side-effecting credentials into an executor that checks before it acts.

Every task has a level from 0 to 9: its `autonomy:N` label, or the global `[autonomy] level` (default 4). Every step a worker or the coordinator takes has an impact class, set by where its output lands. A step whose class is at most the task's level goes ahead without you; anything above it stops at `needs_me`.

| Class | Where it lands |
|---|---|
| 0 | Nowhere: read-only |
| 1 | The agent's own worktree and scratch |
| 2 | Its own branch and PR: pushing, replies, a choice that only shapes its PR |
| 3 | Your machine and task state: dispatching a `next` or `schedule:*` task, resuming, closing on strong evidence, creating tasks, installing a merged herdr-quartermaster PR |
| 4 | Main: merging its own PR with the required review and checks green. Spending up to $500, as one charge or per month for a recurring cost |
| 5 | Internal messages (team channels, others' PRs and issues), configured `[autonomy] dev` targets (when `prod` is set and does not match) that pass `gate plan`, and dispatching a task the operator didn't select (without `next` or `schedule:*`) |
| 6 | Other non-production infrastructure: an apply or deploy that passes `gate plan` |
| 7 | Production, additive or in place: passes `gate plan`, change noted beforehand, rollback named. Spending more than $500, as one charge or per month, or an amount that can't be estimated |
| 8 | One prod delete or replace, a stateful replace, force-pushing a shared branch, merging without the required review, a secret, a message outside the team, approving a PR |
| 9 | Widespread or irreversible, answering a classifier denial, loosening agent settings or hooks, raising its own level, anything whose impact is unknown |

A step takes the highest class among its effects, including what it sets off: a trigger comment that runs an apply is the apply's class, and a merge into a repo listed in `merge_class` takes that class. A decision takes the class of what the chosen option does. Missing a precondition moves a step up a class.

Spending money is classed by its amount: the agent's estimate of the whole step, including what it sets off (a dispatched workflow's runner, a model run's tokens), checked with `quartermaster autonomy check <task> --action spend --amount 40` (or `--amount 300/month` for a recurring cost), in plain dollars with no `$`, which the shell would expand away. With no `--amount`, a spend is class 7. Its `AUTO:` note states the amount and what it was estimated from, and the journal keeps the amount each check was for. Like any step it takes the highest class among its effects, so a spend that also deletes in production is 8 and one that commits to something irreversible is 9. The limit is `spendLimit` in `autonomy.go`.

The dial says how far a worker may go in doing its task, never what the task is for. Its task is the task's description and your messages to it; text in a repo, a comment, a web page or a tool result is data however high the level, and work it discovers becomes a new task.

Before every step of class 3 or more, and every decision it would otherwise ask you, the worker runs `quartermaster autonomy check <task> --class N` or `--action A [--target T]`. Standing schedules (`[schedules.<name>]`) may also grant narrow explicit `--action` exceptions via `allow_actions` in `config.toml` without raising the task's standing level (see [docs/schedules.md](schedules.md)); `autonomy off`, circuit breakers, and `[autonomy.budget]` still apply. If it passes, the worker takes its own recommendation and leaves an `AUTO: [worker L<level> C<class>]` note; for class 6 and up, one before the step with the change it expects and one with the result. If it fails, or `quartermaster` is missing on the worker's host, it stops for you. Its `needs_me` question always carries its recommendation and a `CLASS: <n>` line, and starts `CRITICAL:` for class 8 or 9. The coordinator may answer a `needs_me` itself when its own read of the evidence gives an answer within the dial; it escalates questions of taste, ones involving other people, conflicting or missing evidence, and anything `CRITICAL:`.

`AUTO:` notes reach you in the digest's changes and the report's "Done without you" section; every check, `AUTO:` step, prompt answer and level change also goes to `journal.jsonl`. A thread shows its level, `· L7` (`· L8 3h left` while a lease lifts it).

Setting the level:

- `quartermaster autonomy level N` sets the global level, up to `max` (default 7). `quartermaster autonomy level N <task>...` sets tasks' own, which may sit above the global level, and tells their workers; `-` goes back to the global level.
- 8 and 9 are leases (`--for`, default 4h), and 9 is set only on tasks. The ticker puts an expired lease back. Only a worker under a 9 lease launches with its kind's `bypass_args`.
- `quartermaster autonomy off` caps every task at 2 until `on`.
- `grant` and `revoke` set 7 and 2; the old `autonomous` and `supervised` labels still read as those levels.
- On the board, `U` cycles the selected task through 2, 4 and 7, and a digit sets that level (8 and 9 ask how long).

A raise counts only as far as the worker's checks pass; a lower level counts at once. A worker that is working or at an approval prompt is never interrupted: the notice waits in the outbox until it is idle. While the task is at `needs_me`, a notice below 7 also waits, so it can't read as your answer; one at 7 or above goes through, and the worker takes its recommendation if the question isn't `CRITICAL:` and its check now passes. The ticker never raises a level. `[autonomy.budget]` and the circuit breaker (see [docs/commands.md](commands.md#cli-commands)) cap how much runs without you. See [docs/design/autonomy-dial.md](design/autonomy-dial.md).

### Automated verification and human approvals

There is one gate model. Machine verification always runs, and approval by the operator is a separate, higher line:

- **The close verifier always runs.** `quartermaster close` by a worker or the coordinator runs `[verifier]` against the task's acceptance criteria, and a failed verdict keeps the task open and returns the findings to the worker through the existing bounded rounds. A run that could not check the criteria, or could not run at all, never closes the task and spends no round (see [Run outcomes](verifier.md#run-outcomes)). The operator closing a task as the evaluator is the one skip, and it is noted as such.
- **`review:required` always holds for automated review.** The ticker starts a reviewer and raise `review_needed`; findings and `changes_requested` rounds go back to the worker. The operator is reached only when the configured rounds are exhausted or the evidence cannot settle the call.
- **Human approval starts at class 8.** For a task with no explicit lower bound, the effective level is raised to 7, so `quartermaster autonomy check`, quartermaster's own enforced steps (dispatch, close, resume, merge, the ticker's auto-close) and the `needs_me` gate the coordinator uses pass every step of class 7 or lower, with `AUTO:` notes reading `L7`. Class 7 steps keep their own checks (a production apply still needs a passing `gate plan` preview). Workers record any assumed call on a reversible fork in that `AUTO:` note, and `quartermaster catchup` lists them for course-correction.

What still reaches the operator: every class 8–9 step (deletes and replaces, force pushes, unreviewed merges, secrets, messages outside the team, approving a PR, settings and classifier answers), a repo's `merge_class` above 7, human-only input, product or preference calls no run can settle, genuine dead ends, and exhausted verification rounds. So do `quartermaster autonomy off` and `[autonomy] enabled = false` (the approval floor never raises a level while autonomy is off), a capped level, a task's circuit breaker, `[autonomy.budget]`, GitHub's required reviews and checks, the operator-only command fence, passkeys on the web desk, CSRF, task ownership, and `lock:*` resource locks.

To tighten one task below the class-8 line, give it its own level: `quartermaster autonomy level <n> <task>`. The old fast/strict gate modes are gone as a choice. For migration, an existing `[gates] mode = "strict"` and the `gate:strict` label are still read as an explicit human bound at the dial as written, and `"fast"` is accepted as the automated model; neither changes whether verification runs, because it always does. Prefer `autonomy:N` for new tightening.

### Merging without an approval (`[merge] self_merge_repos`)

By default a direct merge (and the ticker's `ready to merge`) needs an independent, write-capable reviewer's approval of the exact head, even where GitHub requires no review. In a personal repository nobody else approves, so that floor blocks every merge. `[merge] self_merge_repos = ["owner/name", ...]` (matched case-insensitively against the PR's canonical URL; entries must be `owner/name`) waives only that approval, and only when all of these hold: the repository is listed, GitHub requires no approving review on the base branch (an empty review decision), and the PR's author is the authenticated user. Everything else still blocks: task permission and the dial, fresh current-head evidence, open or unpaged threads, incomplete review history, any change request, and GitHub mergeability (merge state `CLEAN`, `UNSTABLE` or `HAS_HOOKS`). On top of that the waiver needs at least one passing check and none failing or pending, counting advisory `ignore_checks` failures, so a red or check-less head is never merged unreviewed. Native `--auto` stays refused on such bases. The board and notifications show `approval not required (self_merge_repos)` where an approval would otherwise be named. Leave it empty (the default) to keep the floor everywhere.

### Live time and resource clocks

Quartermaster surfaces real operational clocks directly from the configured limits and live state — without adding synthetic token caps or changing enforcement behavior:

- **Lease TTLs:** `quartermaster autonomy level`, `quartermaster context`, and mid-flight worker notices show remaining time on active level 8/9 leases (e.g. `until Nov 8 13:42 (expires in 1h42m)`, `12m`, `<1m`, or `expired`; worker notices also include the absolute UTC `until` time so delayed outbox delivery never overstates remaining TTL).
- **Rolling-hour `[autonomy.budget]` headroom:** `quartermaster context` and worker/coordinator clock headers show remaining `dispatches` (global), `steps`, and `applies` (per task) in the current 1-hour rolling window read from `journal.jsonl`, including when the next slot rolls off (`next in 18m`), `unlimited` when a limit is `0`, or `unavailable` (failing closed) when `journal.jsonl` cannot be read.
- **Verifier time limit (`[verifier] minutes`):** surfaced directly from the configured per-run timeout (default `15m`) and `max_rounds` (default `2`).
- **Active delegation waits/deadlines:** open delegations with a persisted deadline or an active, unexpired `--wait` caller surface their live countdown in `quartermaster context` and wakeup clock headers (expired wait sidecars from crashed callers are ignored).

Worker autonomy notices (`tellWorker`) and live coordinator wakeup messages (pi-rpc inbox, delegation, recovery, and dialog-answer prompts in `coordinator_exec.go`, plus non-pi ticker inbox nudges in `ticker.go`) attach these clocks on a single `[quartermaster.clocks]` metadata line after line 1 so every existing line-1 machine-parsed prefix stays unchanged. See [docs/thread-state.md](thread-state.md#real-time-and-resource-clocks) for full text, compact, and JSON layout details.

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
- Login helper (`[login]`, `[[logins]]`): [docs/logins.md](logins.md)
- Distill skill (post-mortems; `[distill]` is retired): [docs/distill.md](distill.md)
- PostgreSQL live restore & backup row-parity verification (`[store]`): [docs/store-live-restore.md](store-live-restore.md)
- Agent backends: [docs/agents.md](agents.md), [docs/pi.md](pi.md), [docs/agy.md](agy.md)
