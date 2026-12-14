# CLI Commands, Board, and Setup Reference

Full CLI reference, interactive board controls, Herdr sidebar and keybindings, hourly digest setup, install-from-source instructions, and upgrading from legacy names.

For the overview, see [README.md](../README.md). For quick setup, see [docs/quickstart.md](quickstart.md). For `config.toml` and the autonomy dial, see [docs/configuration.md](configuration.md).

## CLI commands

| Command | What it does |
|---|---|
| `quartermaster coordinator [--agent K]` | Open (or focus) the coordinator agent. Also `prefix+shift+j`. When it starts a new coordinator while a `coordinator-handoff` bead is open, the first prompt tells it to read that bead before answering anything. |
| `quartermaster coordinator restart [--fresh]` | Delegated `pi-rpc` only. Resume the recorded session, or replace it with a fresh session and a bounded handoff. Reports old and ready session IDs. See [native coordinator session rotation](coordinator-rotation.md). |
| `quartermaster desk [--agent K] [--direct] [--no-start]` | Delegated mode: open or focus the in-process desk session (default when `[desk] daemon = false`). When opt-in `[desk] daemon = true`, attaches to the supervised background desk daemon (auto-starting it if stopped unless `--no-start`; pass `--direct` to open the in-process desk session instead). See [docs/desk-daemon.md](desk-daemon.md). |
| `quartermaster desk attach [--start] [--wait 30s] [--limit N] [--client ID] [--show-thinking]` | Thin terminal client for the supervised background desk daemon over `<state>/pi/control/desk-daemon.sock` (+ token). Works explicitly even when `[desk] daemon = false` (auto-starts with `--start` or shows offline guidance). Streams live turns with `(stream_id, after_seq)` cursor resume and automatic snapshot resync, preserves client-owned unsent drafts with stable per-draft `input_id` idempotent retry, supports `/new`, `/reconcile`, `/ack`, `/status`, `/thinking` (`Ctrl-T`), `/resync` (`Ctrl-R`), and clean `/detach` (`Ctrl-C`/`Esc` when idle) leaving the daemon running. Chat-only authority wall; refused under `QUARTERMASTER_LAYER=exec`. See [docs/desk-daemon.md](desk-daemon.md). |
| `quartermaster desk daemon start\|stop\|status\|rotate\|snapshot\|events\|submit\|wake\|ack\|inputs\|reconcile` | Opt-in supervised background desk `pi-rpc` daemon (separate from Layer 2 `quartermaster-exec`), append-only render-only UI event stream, idempotent `input_id` admission/reconciliation, model-free wakeups, and settled between-turn model rotation. Leaves the default in-process `quartermaster desk` TUI unchanged. See [docs/desk-daemon.md](desk-daemon.md). |
| `quartermaster coordinator --handoff [--notes-file <path>\|-] [--reason R] [--json]` | Hand the coordinator off to a fresh session. Gathers live state (`needs_me` beads with their question, unhandled inbox items, reviewed or ready PRs not yet merged, active workers and what they wait on, schedules skipped by an active bead, worktrees left by closed beads) plus the outgoing coordinator's notes from the file or stdin (`none supplied` when empty) into `<state>/handoffs/coordinator.json` and one `needs_me` bead labelled `coordinator-handoff` (updated, not duplicated, while one is open). Prints the bead and the next steps: exit the old coordinator, then `quartermaster coordinator`. It only reads Herdr and never stops or types into the running coordinator. `quartermaster coordinator --handoff-show [--json]` prints the latest record. |
| `quartermaster dispatch <bead> [--agent K] [--role R] [--rollout-target T] [--max-iterations N] [--spend USD] [--harness-dir DIR] [--freeze PATH] [--focus] [--host H] [--force]` | Claim a bead, create its worktree/branch (or isolated `<state>/roles/<bead>` dir when `worktree = false`), start a worker and brief it, on host `H` (default: the bead's `host:` label, else local). Persists `role:<name>` for non-default roles; `--rollout-target` attaches a chained `role:rollout` bead; `--max-iterations`, `--spend`, `--harness-dir`, and `--freeze` configure bounded `role:autoresearch` campaigns. |
| `quartermaster roles [--json]` | List all built-in (`implementer`, `reviewer`, `investigator`, `rollout`, `autoresearch`) and custom `[roles.<name>]` presets with their effective settings (see [docs/roles.md](roles.md)). |
| `quartermaster autoresearch prepare\|verify\|check-clean\|status\|hash ...` | Prepare or verify pinned SHA-256 autoresearch harness manifests (`<state>/autoresearch/<bead>/manifest.json`), compute multi-file extension tree digests (`hash`), and fail-closed check that a branch diff/tree has zero `.auto/` or `autoresearch.*` artifacts (see [docs/roles.md](roles.md)). |
| `quartermaster review request\|verdict\|status ...` | Drive implementer ↔ skeptical reviewer ping-pong passes against an exact head commit SHA (`--spawn`, `--head`, `--max-rounds N` where `0` is uncapped by default, `--verdict can_merge\|cannot_merge`, `--finding`, `--later`); see [docs/workflow-delivery-loop.md](workflow-delivery-loop.md). |
| `quartermaster council start\|submit\|status\|cancel ...` | Run multi-model planning councils: fan out independent read-only planning roles, anonymize and synthesize via a blind Chair role, and auto-clean helper beads; see [docs/council.md](council.md). |
| `quartermaster rollout chain\|status ...` | Attach and inspect dependent worktree-free `role:rollout` beads carrying `rollout-target:<target>` for auto-chained post-merge delivery; see [docs/workflow-delivery-loop.md](workflow-delivery-loop.md). |
| `quartermaster shift <bead> [--reason R] [--next S] [--agent K] [--force] [--json]` | Hand off an at-rest worker to a fresh-context session on the exact same worktree or role directory with a durable `<state>/handoffs/<bead>.json` artifact; `quartermaster shift show <bead>` inspects the latest handoff. See [docs/shift-handoff.md](shift-handoff.md). |
| `quartermaster host list` | The worker hosts: herdr machine, slots, labels, repos. |
| `quartermaster focus [<bead>] [--agent K]` | Focus the bead's worker, or dispatch one. With no bead, reads the id from the clipboard. |
| `quartermaster context [--compact] [--section S,...] [--json]` | The coordinator's digest: inbox, threads by state, Linear moves (when enabled), `next` and ready beads. `--compact` renders under 4 KB while keeping every `needs_me` bead; `--section` selects from `summary,autonomy,inbox,threads,linear,next,ready`; `--json` emits the same sections as JSON. |
| `quartermaster task list\|ready\|search\|show\|children\|blocked\|count\|create\|update\|claim\|unclaim\|status\|reopen\|note\|label\|dep\|prime ...` | Primary task CLI against the configured task store (`quartermaster task help` for flags, `--json` for machine output). `prime` renders the task workflow and stored memories; closing is refused here and stays on `quartermaster close`. |
| `quartermaster show <bead> [--json]` | Read-only task view pinned to the configured task store (works from any cwd or environment). `--json` emits the task's fields (`id`, `title`, `status`, `notes`, metadata) plus `notes_tail`. |
| `quartermaster memory get <key> \| set <key> <value> \| list \| delete <key> [--json]` | Read, write, list, and delete stored cross-thread memories in the configured task store. |
| `quartermaster bd-compat <bd args>` | Transition shim (`shims/bd`) exposing `bd`-compatible task and memory verbs against the PostgreSQL store (refusing `close`, raw SQL, Dolt, and admin commands). Prefer `quartermaster task` and `quartermaster memory` in new workflows. |
| `quartermaster inbox done [<bead>...]` | Mark inbox items handled (all of them if no bead is given). |
| `quartermaster inbox --questions [--json]` | List live worker approval prompts and active `needs_me` `OPTIONS:` questions (read-only; excludes `RUN:` beads, parked/snoozed beads, and already-answered questions, never mints tap links; `hash` carries the `--expect` hash for `prompt` and `null` for `needs_me`). |
| `quartermaster inbox-runner run [--dry-run]` | Run one single-flight headless coordinator turn for allowlisted non-human-gated inbox items while the interactive coordinator is idle or closed (`--dry-run` evaluates eligibility and prints what would run without executing or mutating state). See [docs/inbox-runner.md](inbox-runner.md). |
| `quartermaster inbox-runner status [--json]` | Inspect `[inbox_runner]` enabled state, lock state, interactive coordinator check, cooldown, inbox eligibility counts, last run status/diagnostics, and persisted per-file attempt counts. |
| `quartermaster notify status [--json]` | Inspect configured outbound `[notify]` webhook and command sinks (redacted targets/headers), subscribed events, cooldown, pending counts, and durable last delivery status/timestamp/error. See [docs/notifications.md](notifications.md). |
| `quartermaster notify test [--sink <name>]` | Send a synthetic `event: "test"` notification to all configured `[notify]` sinks (or one named sink), printing redacted per-sink results and exiting nonzero if no sinks are configured or any targeted sink fails. |
| `quartermaster notify events [--since <seq>] [--limit <N>] [--event <kinds>] [--json]` | Read-only local view of the bounded durable notification event feed (`<state>/notify/events.json`, also served over Tailscale at `GET /events` when `[tap]` is enabled). |
| `quartermaster snooze <bead> <duration> [--reason R]` | Temporarily park a `needs_me` bead out of the Active list (`30m`, `4h`, `3d`, `1w`) until expiry or fresh bead activity; `quartermaster snooze <bead> --clear` removes it, and bare `quartermaster snooze [--json]` lists active snoozes. |
| `quartermaster resume [<bead>...] [--agent K]` | Restart exited workers in their worktrees (or role directories), continuing their last conversation. |
| `quartermaster stale [--days N] [--release]` | List claims with no agent, worktree or PR untouched N days (7); `--release` reopens them. |
| `quartermaster verify [<bead>...] [--yes]` | Stale beads with evidence their work is done. Lists what a pass would do; `--yes` acts like the ticker (closes only at autonomy level 3+). |
| `quartermaster close <bead> --reason R [--by WHO]` | Close a bead. One labelled `rolling-out`, with Actions runs noted, or with no PR must first pass the read-only [verifier](how-it-works.md#acceptance-criteria-and-the-verifier) against its `## Acceptance` criteria; a fail leaves it open with the failing criteria, and `max_rounds` fails set it to `needs_me`. `--by <operator>` (e.g. `--by human`) skips the verifier. |
| `quartermaster resolve <bead> [--force]` | Remove a finished bead's worktree (or role dir), and its branch if the PR merged. |
| `quartermaster sweep [--yes]` | List finished worktrees across every repo; `--yes` removes only the safe ones. |
| `quartermaster report [--since 24h\|7d\|DATE]` | Markdown summary of what shipped, what's in flight and what needs you. |
| `quartermaster digest [--deliver T,...] [--always] [--json]` | Every open bead by state and what changed since the last run, written to `digest.md`; notifies when something changed or needs you. `--json` writes the digest sections as JSON to stdout without changing `digest.md` or delivery. See [Hourly digest](#hourly-digest). |
| `quartermaster digest show\|install\|uninstall` | Page the last digest (the plugin's `digest` action); install or remove the hourly scheduler (`systemd --user` on Linux, `launchd` on macOS). |
| `quartermaster board [--queue] [--decision <dec-id>]` | The board popup (`prefix+j`): every open bead by state, Decision Queue (`--queue`), acting on threads, and the tidy view. `--decision` opens the queue with the cursor on one exact pending question. It only moves the cursor: nothing is selected or sent. See [The board](#the-board) and [docs/board.md](board.md#opening-one-exact-question---decision). |
| `quartermaster ticker run\|start\|stop\|status`, `quartermaster tick` | The background loop, or one pass of it in the foreground. `status` shows the herdr socket it follows. |
| `quartermaster ticker notifications` | Read-only [worker desktop delivery receipts](desktop-alerts.md): detection, bounded safe retries, submitted/failed/unknown. Submission is not human readback or task completion. |
| `quartermaster router [status\|sync]` | Inspect the effective Pi virtual-model chains (including `:thinking` overrides), global and per-provider thresholds, whether `router.json` matches `config.toml`, and provider headroom/freshness from `quota.json`; `sync` validates `config.toml` and writes `router.json` immediately. |
| `quartermaster router set worker\|coordinator <model>...` | Validate and update `[agents.pi]` `router_worker_models` or `router_coordinator_models` in `config.toml` (preserving comments, formatting, permissions, and unrelated sections; clearing a conflicting legacy singular key if present) and sync `router.json` immediately. |
| `quartermaster watch add\|list\|remove\|check ...` | Manage declarative read-only per-bead watches (`gh-release`, `gh-pr`, `gh-run`, `http`, and config-gated `cmd`) evaluated on schedule by the ticker; see [docs/watches.md](watches.md). |
| `quartermaster schedule list\|check\|run ...` | Inspect, dry-run, evaluate, or force-run standing recurring scheduled missions configured under `[schedules.<name>]` (`list [--json]`, `check [--dry-run] [--json]`, `run <name> [--dry-run] [--force] [--by WHO]`); enforces active-bead deduplication (`schedule:<name>`) and Class 3 autonomy gating. See [docs/schedules.md](schedules.md). |
| `quartermaster distill scan\|list\|show\|approve\|dismiss ...` | Closed-loop post-mortem distillation over review loops, verifier failures/policy blocks, journal friction, `friction.jsonl` reports, and closed-bead `Remember:`/`LESSON:` notes (`scan [--since 7d] [--min-occurrences N] [--json]`, `list [--status ...] [--json]`, `show <id> [--json]`, `approve <id> [--by WHO] [--apply-config] [--json]`, `dismiss <id> [--reason R] [--by WHO] [--json]`). Enforces Class 3 on memories/harness beads and strict Class 9 operator-only on `[verifier] allow_commands` proposals. See [docs/distill.md](distill.md). |
| `quartermaster friction [--category C] [--summary TEXT \| TEXT...] [--detail TEXT] [--tool NAME] [--bead ID] [--role ROLE] [--json]` / `quartermaster friction list [...]` | Record or inspect non-blocking, secret-scrubbed harness, tooling, and environment friction entries appended (`0600` perms, bounded lengths) to `<state dir>/friction.jsonl`. Categories: `env`, `tooling`, `harness`, `docs`, `ci`, `other` (default `other`); defaults `--bead` and `--role` from launcher environment when unset. Recurring entries aggregate into deterministic `harness_bead` proposals during `quartermaster distill scan`. See [docs/distill.md](distill.md) and [docs/mcp.md](mcp.md). |
| `quartermaster configure [--repo PATH] [--forge M] [--tracker T] [--agent K] [--branch-prefix P] [--operator WHO]` | First-time setup: auto-detect repo, `branch_prefix`, installed agent CLI, `forge`, and `tracker = "none"`, write config if absent (never overwrites), link `~/.local/bin/quartermaster` (and `qm`), install the agent view, and print a summary. Safe to run again. |
| `quartermaster unconfigure` | Stop the ticker and remove the agent view and sidebar tokens. |
| `quartermaster autonomy level` | The dial: global level, max, leases, and each active bead's effective level. Advisory: workers hold their own credentials. |
| `quartermaster autonomy level N\|- [<bead>...] [--for D]` | Set the global level, or beads' own (label `autonomy:N`) and tell their workers; `-` goes back to the global level. 8 is a lease (`--for`, default 4h); 9 only on beads, with `--for`. The ticker puts an expired lease back. |
| `quartermaster autonomy check <bead> [--class N \| --action A [--target T] \| --action spend [--amount USD[/month]]]` | Exit 0 only if the bead may take a step of that class without you right now (or `--action A` is explicitly authorized on its matching `[schedules.<name>] allow_actions` in `config.toml`) and its `[autonomy.budget]` isn't spent; a worker runs it before each one. Three failed checks in a row, or the same `AUTO:` step three times running, trip the circuit breaker: the bead is capped at 2 (and schedule `allow_actions` suspended) with an inbox item until you set its level. Checks, `AUTO:` steps, prompt answers, level changes, lease expiries and breaker trips go to `journal.jsonl` in the state dir. |
| `quartermaster autonomy on\|off` | Off caps every bead at level 2 until on. |
| `quartermaster autonomy grant\|revoke <bead>` | Level 7 or 2 on a bead (the old `autonomous`/`supervised` labels, still read as those levels). |
| `quartermaster tell <bead> <text>` | Prompt the bead's worker. A local pi worker gets it over its control socket, queued behind a running turn; any other worker gets it typed into its pane, and only when it is at rest. |
| `quartermaster prompt <bead>` | The approval prompt the bead's worker is showing: its text, options, auto-deny countdown, and a hash that names it; for a pi worker, the ask-gate waiting on its control socket. Exits 1 when none is showing. `quartermaster prompt quartermaster-exec` lists the questions the delegated background coordinator's own pi raised (below). |
| `quartermaster answer <bead> <choice> --expect HASH [--by WHO]` | Answer that prompt with an option number or label, only if it is still the prompt with `HASH`. Waits for it to clear and notes the answer on the bead, crediting `WHO` (default `coordinator`). |
| `quartermaster answer quartermaster-exec <choice> --expect HASH --by <operator>` | Delegated mode: answer a question the background coordinator's own pi raised (a guard ask on an `[agents.pi] ask` command, or another extension's confirm, select, input or editor; `<choice>` is the text for input and editor). Its supervisor declined the dialog at once and put it on the desk as a `decision_needed` event bound to `HASH`; the board and a tap answer it too. Only the operator answers one. The answer is journaled, Layer 2 is told once (`[quartermaster.dialog-answer]`), and when its pi raises the same dialog again within an hour the supervisor answers it that way, once. |
| `quartermaster tap links <bead>` | One signed one-time link per option of the bead's current prompt — or of its `needs_me` `OPTIONS:` question when no prompt is showing — for answering it as the operator from an allowed phone. Needs `[tap]` enabled; the ticker serves the links and adds them to the prompt's or question's inbox item. `tap serve` runs the endpoint in the foreground. |
| `quartermaster tap url` | Print the bookmarkable Tailnet Web Inbox URL (`http://<magicdns-name>:<port>/inbox`, or `http://<tailscale-ip>:<port>/inbox` when MagicDNS is unavailable) when `[tap]` is enabled with allowed devices and Tailscale resolves; fails closed otherwise. |
| `quartermaster gate plan <file\|-> [--expect op=N,...] [--target T]` | Print the plan's impact class on target `T`: 5, 6 or 7 by the `[autonomy] prod` and `dev` patterns (no target or no `prod` patterns means production; `prod` always beats `dev`), 8 for a delete or replace in production or of a stateful resource anywhere, 9 past `widespread` deletes or for an unknown operation. Exit 0 only if a `pulumi preview --json` or `tofu show -json` plan creates, updates or reads, with no delete, replace or unknown operation, and with `--expect`, exactly those counts. A plan that doesn't parse, or differs from `--expect`, gets no class and fails. |
| `quartermaster plan check <file\|->` | Classify an execution plan ([design](design/execution-plan.md)): JSON naming a `bead` and `steps`, each an `op` (`github.pr.merge`, `github.pr.automerge`, `iac.apply`, or anything else, which is `opaque`), a canonical `target` (`github:owner/repo#N`, `pulumi:<stack>`, `tofu:<name>`), `args` and `pre` (`head_sha` for a merge; an apply's `args.preview` is gate-checked against `args.expect` and its digest bound in as `pre.plan_digest`; an apply without `args.expect` is one class up). A step's class is the highest of the op table's, `gate plan`'s and its own stated `class`; opaque is 9. Stores the plan under its SHA-256 digest and approves it by the dial for 1h if the bead's level and budgets reach its class; else exits nonzero naming the digest. Journaled as a check. Advisory until the executor holds the credentials. |
| `quartermaster plan approve <digest> --by <operator> [--for D]` | Operator approval of a checked plan, by digest or a unique prefix of 8+; lasts 1h unless `--for`. |
| `quartermaster plan status <digest>` | A checked plan's steps and classes, whether it is approved, expired or waiting for the operator, and how its run stands (running step N, done, failed, stopped for operator). |
| `quartermaster plan run <file\|->` | Send a plan to the executor on its bead's socket (`$QUARTERMASTER_EXEC_SOCKET`, which dispatch exports to local workers). The socket names the bead: a plan may leave `bead` out but can't name another. Checked as `plan check` unless it already has a live approval, then run step by step; exits 0 only when every step is done, and nonzero with the digest when it waits for the operator. |
| `quartermaster plan resume <digest>` | The executor continues a plan that stopped for the operator or expired, once approved again (`plan approve` says so). |
| `quartermaster card ask\|milestone\|show\|list` | Write and inspect structured `ask_user` question cards (`cards/<bead>/question.json`, mirroring hash-compatible `QUESTION:`/`OPTIONS:`/`CLASS:` notes and never lowering an attached IaC preview's class) and append-only milestones (`cards/<bead>/milestones.jsonl`). Also exposed as `ask_user` and `report_milestone` tools in Pi worker sessions. See [workflows and cards](workflows.md). |
| `quartermaster workflow list-templates\|start\|status\|advance\|resume\|approve\|cancel` | Run durable, fsynced code-defined rollout workflows (`workflows/<id>/spec.json` + `events.jsonl`) built on `plan.go`/`executor.go`: built-in `pr-merge-verify` and `iac-rollout` templates plus strictly validated JSON specs, with wait gates, digest-bound approvals emitting structured question cards, crash-safe resume, and bounded ticker advancement. See [workflows and cards](workflows.md). |
| `quartermaster job submit\|status\|result\|list\|cancel` | Durable true-async job queue in the state dir (`jobs/<id>/job.json` + fsynced `events.jsonl`) executed by the ticker with no extra daemon: supports all eight coordinator gate verbs (`MERGE`, `DISPATCH`, `CLOSE`, `HOLD`, `RESUME`, `STATUS`, `STOP`, `ANSWER`), idempotency keys (`--key`), at-most-once answer claims, non-expiring `parked` human-in-the-loop waits, crash-window probe recovery, and `qm-status` result retrieval after ticker/session restarts. See [docs/jobs.md](jobs.md). |
| `quartermaster executor run\|install\|uninstall\|status` | The executor: the daemon that runs approved plans. `install` writes and starts its service (`quartermaster-executor.service` on Linux `systemd --user` or a `launchd` LaunchAgent on macOS, with `PATH`); `run` serves in the foreground; `status` pings it. It listens on `run/executor.sock` in the state dir and on `run/beads/<bead>.sock` for each active bead (dispatch opens one, resolve removes it). Before each step it writes an intent to `plans/<digest>/events.jsonl` (fsynced, mirrored to `journal.jsonl` as `exec`) and after it an outcome; it rechecks the bead, the approval, the level and the budget before every step (an explicit operator approval stands above the level until it expires). On start it resumes plans a crash left mid-step: it probes whether the step happened, rechecks the preconditions, retries only a retry-safe op (up to 3 attempts), and otherwise sets the bead to `needs_me` with a `CLASS:` line. One plan per bead runs at a time. Merges have runners: before each attempt the executor reads the PR's head, review decision, merge state and checks from GitHub itself plus complete review/thread evidence and authenticated ownership. Both direct and auto requests require the shared task policy and a fresh independent approval of the exact head, even without branch protection. The executor revalidates before mutation and uses `--match-head-commit`; an auto request executes as a direct merge, never deferred native auto-merge (which is not head-bound). Only a merge at that head satisfies the probe; merely having auto-merge on does not. Required GitHub checks/reviews still apply; no admin bypass. The dial/digest approval is independently rechecked and cannot waive the review floor. An explicit live approval of the exact digest answers an older `needs_me` hold for that execution; a newer hold, blocked task or closed task still prevents it. A precondition not met yet, such as a pending check, fails the run cleanly, and submitting the same plan again starts a new run. An opaque step a shim lowered runs its argv exactly, only under an approval of its digest, never retried. Applies have runners too: the executor never plans from a worker's worktree. It clones the step's commit (`pre.rev`) into `iac/` in the state dir, previews there with the plan saved (`pulumi install`, then `pulumi preview --save-plan` with `PULUMI_EXPERIMENTAL`; `tofu init`, `tofu plan -out`, `tofu show -json`), classifies that preview as `gate plan` does and binds its digest and the saved plan's into the plan before the check, and then applies exactly the saved plan (`pulumi up --plan`, tagged `qm:<digest>:<step>`; `tofu apply <planfile>`). When a Pulumi preview can't save a plan it falls back to previewing again right before `up` and refuses counts that moved. The probe is a stack update with that tag (Pulumi) or a fresh plan with no changes (OpenTofu). A failed apply fails the plan; applying again previews again. The target must be the one the step applies (`pulumi:<args.stack>`; for OpenTofu the executor names it again from the repository, `args.dir` and `TF_WORKSPACE`), and a carried selector (`AWS_PROFILE`, `KUBECONFIG`, ...) matching an `[autonomy] prod` pattern makes the apply production. Only the preview and saved plan the executor wrote in its own work directory are applied. The re-preview fallback compares counts per operation, not which resources. The checkout goes once the plan is done or failed, and after 7 days otherwise; the preview and saved plan stay. Advisory (S1): it runs as your user, with its own environment plus the worker's `AWS_PROFILE`, `AWS_REGION`, `AWS_DEFAULT_REGION`, `KUBECONFIG`, `PULUMI_BACKEND_URL` and `TF_WORKSPACE`, never its credentials. |
| `quartermaster run -- gh\|pulumi\|tofu <args>` | What the `gh`, `pulumi` and `tofu` shims run. When an executor is running, dispatch and resume give a local worker its bead's socket and put the shim directory (`shims/` in the state dir) first on its `PATH`. The shim lowers the argv after the shell expanded it: `gh pr merge` (`--squash`/`--merge`/`--rebase`, `--auto`, `--match-head-commit`, `--delete-branch`, `--subject`, `--body`, `--body-file`, `--author-email`, `--repo`) becomes `github.pr.merge` or `github.pr.automerge` at the PR's head (the given one, else the current), and so does `gh api -X PUT repos/{o}/{r}/pulls/{n}/merge` with its `sha`, `merge_method`, `commit_title` and `commit_message` fields. `--admin` is refused, including in stored opaque merge steps. Unknown flags and GraphQL merge mutations become `opaque`, class 9, waiting for the operator. The plan goes to the executor, and the shim exits as it ended: 0 when done, nonzero naming the digest when it waits for the operator. Every other subcommand, and `--disable-auto`, runs the real `gh` unchanged. Recognized GitHub mutations fail closed without an executor socket or when no executor answers; they never fall back to raw `gh`. Other tools retain their advisory fallback (with a warning). Advisory (S1): the worker still holds `gh`'s token. `pulumi up` (or `update`) and `tofu apply` become `iac.apply` on the commit the worktree is at, from the project directory (`--cwd`/`-C`, `-chdir`): a Pulumi stack (`--stack`, else the selected one, fully qualified) or `tofu:<repo>/<dir>[/<workspace>]`, with `--refresh`, `--message`, `--parallel`, or `-var`, `-var-file` (inside the repository), `-lock`, `-lock-timeout`, `-parallelism`, `-refresh` carried over; display flags are dropped. The worktree must have no uncommitted tracked changes and no new files in the project, since the commit is what's applied. Set `QUARTERMASTER_EXPECT=create=N,update=N` to the counts you expect; an apply without them is one class up. `pulumi destroy`, `tofu destroy`, an apply of a planfile, and any other flag on them (`--target`, `--replace`, `-c`, `-target`, `-destroy`) become `opaque`. A waiting apply says to `plan resume` its digest once approved, since running it again previews again under a new digest. |
| `quartermaster bd-proxy --host NAME [--bd PATH]` | Transition forced-command SSH proxy for remote hosts configured with `store_access = "bd-proxy"`: runs allowlisted read/write commands against the task store (logged in `bd-proxy.log` in the state dir). Remote hosts using `store_access = "tailnet-mtls"` connect `quartermaster task` directly to PostgreSQL over Tailnet TLS 1.3. |
| `quartermaster store backup [options] [--tag NAME] [--user ROLE] [--no-health] [--json]` | Take a compressed custom-format `pg_dump` backup (`<archive>.dump`) alongside its SHA-256 file (`<archive>.dump.sha256`) and a `quartermaster-store-backup-parity/v1` row-parity manifest (`<archive>.dump.parity.json`) captured from the exact same `REPEATABLE READ READ ONLY` MVCC snapshot (`pg_export_snapshot()` + `pg_dump --snapshot=...`) across all `qm_core` and `qm_auth` tables, then prune expired backups and their companion manifests. |
| `quartermaster store restore-verify [options] [--file PATH] [--offline] [--no-health] [--json]` | Verify a backup archive in an isolated throwaway PostgreSQL cluster: SHA-256 integrity, companion `.parity.json` manifest validity, clean `pg_restore --exit-on-error --single-transaction`, `schema_migrations` head (unless `--offline`), FK/CHECK constraints, `qm_auth.commits` hash chain, `qm_views.*` read-only execution, and exact row-level parity (per-table row counts + canonical content digests) across all `qm_core` and `qm_auth` tables. Fails closed on any mismatch or missing manifest. |
| `quartermaster store restore [options] --file PATH [--into DIR] [--json]` | Stage and verify a live logical restore of an explicit `.dump` archive into a fresh, previously absent `PGDATA` directory (refusing existing destinations, live postmasters, cross-installation archives, or overlaps with outside-`PGDATA` keys/config/witness), verifying constraints, `qm_auth.commits`, `qm_views`, and full `qm_core`/`qm_auth` row-level parity before atomic publication. Does not start PostgreSQL or reopen writers; see [docs/store-live-restore.md](store-live-restore.md). |
| `quartermaster store witness init\|status\|verify\|release ...` | Manage the rollback-independent PostgreSQL authority witness outside `PGDATA` (see [docs/store-authority-witness.md](store-authority-witness.md)). `init`, `verify`, and `release` are operator-only and require explicit volume/custody or recovery confirmations; `status` and fenced `verify` inspect read-only over the maintenance connection without opening normal writers (`qm_app`/`qm_worker`). |
| `quartermaster version` | Print the version. |

`K` is `claude`, `codex`, `muse`, `pi`, `agy` or `auto`.

`qm` is a short alias for `quartermaster`: `qm context` is `quartermaster context`.

## The board

For the **Needs You Decision Queue** (`Q` / `--queue`), responsive mobile/desktop layouts (`L`), SGR 1006 mouse/touch support, and OSC 52 SSH clipboard details, see [docs/board.md](board.md).

![the board, driven by keys over made-up data: filter to a bead, open its detail with the question it waits on, answer the worker and confirm, then the tidy view with a stale claim marked](images/board.gif)

The board (`prefix+j`, or `quartermaster board`) is every bead that isn't closed, grouped by what it needs: needs you, merged, ready to merge, review, rolling out, checks failing, idle, working, blocked, no agent, then the beads labelled `next` and the backlog. Each row has the id, priority, the agent (`●` working, `○` idle, `!` at an approval prompt), how long since the bead last changed, its state with PR, checks and Linear key (if enabled), and the title; the line under the list is the selected bead's latest note. It fits 80 columns.

It opens instantly: the first paint is the beads the board last loaded (`board.json` in the state dir) with live agents, and the title says how old they are until the task store answers. The board refreshes the task list in the background every 30 seconds and after each action. Agents refresh every two seconds. Nothing waits on GitHub; PRs and checks are the ticker's last pass.

In delegated mode a **health strip** is pinned under the title in every view: Layer 2's state and configured model, how many of its delegations have stalled, the pi quota router's state, and the countdown on each active level-8/9 autonomy lease. A second line appears only when something needs attention: Layer 2's last error, each stalled delegation with its reason, or a router warning (a provider's reading stale, or every fresh reading on the coordinator chain at or under its routing threshold — *exhausted*). `H` inspects Layer 2 in full (state, backend, model, last error, and where `exec.json` and its transcript live), `R` there restarts quartermaster-exec after a confirmation, and `n` re-nudges the stalled delegations: one the ticker parked goes back to `running`, and Layer 2 is woken for it. The ticker parks a `running` delegation that shows no progress for five minutes, or whose delivery is erroring, with that reason as its summary — parked means waiting on you, never finished — and raises one desktop notification per delegation so parked. While Layer 2 is down, errored or stalled, or the router is exhausted or stale, the desk session's Herdr sidebar row carries a `⚠` badge naming it; the row is not published at all while things are healthy, so the badge lapses on its own once they recover.

Moving around: `j`/`k`, `^d`/`^u` a page, `g`/`G` top and bottom, `]`/`[` (or `tab`) the next or previous section, `:` jumps to a bead by id, `s` sorts sections by priority, most recent or oldest activity, and `/` filters as you type, matching id, title, status, agent, state, PR, Linear key and labels (every word, any case); `↵` keeps the filter and `esc` clears it. `?` lists every key.

**Native pi RPC workers:** `Enter` or `V` opens a **read-only conversation view in the existing board pane**, including parked/stopped workers with a saved reservation. It never starts, resumes or prompts them. `h` shows saved history, `e` the live tool/event log, `Enter` expands output, `g` replays, `n` reads the next page, `f` follows, and `q` returns. The native row/detail separates execution state, run elapsed time and last activity from task/PR state; the view reports recorded model/usage without model calls. For closed tasks use `quartermaster rpc view <bead>`. See [limits, privacy, state evidence and replay APIs](pi-rpc.md#read-only-conversations-in-the-board). The focus-or-start clipboard action is **not** a viewer.

Moving work forward, on the selected bead (or marked rows for bulk actions):

- `;` or `M` marks/unmarks a row on the main board; `*` toggles or clears all marks in the current section (`esc` clears kept filters, then marks, before quitting). Bulk `C` (close `--by <operator>` with one reason + confirm), `n` (toggle `next`), `R` (resume exited workers), `d` (resolve worktrees/role dirs, never `--force`), and `D`/`c`/`x`/`m`/`i`/`t` (dispatch) apply to all visible marked rows when marks are set, without changing `space`/`v` (detail pane) or `T` (tidy view).
- `a` adds a note; `n` toggles `next`; `S` sets the status, `P` the priority.
- `A` opens the answer view or replies to the worker:
  - On a worker blocked at an approval prompt (`!`), `A` loads the live prompt (command, options, and prompt hash) and lets you pick option `1`–`9` with confirmation, executing through the hash-verified `--expect <hash> --by <operator>` path (refusing if the prompt hash changed).
  - On a `needs_me` bead with a structured `QUESTION:`/`OPTIONS:` block (or an agentless free-text question), `A` renders the full question, class, recommendation, and numbered options; pressing `1`–`9` (or `t` for custom text) confirms, records `NEEDS_ME ANSWERED: ... by <operator> via board`, returns the bead to `in_progress`, and prompts the worker if at rest.
  - On an idle worker without a structured question, `A` prompts for a direct reply with confirmation, checking again that the agent is still idle before sending. Native RPC views remain read-only.
- `↵` views native RPC history; for other rows it focuses the bead's agent, or starts one (defaulting to any `role:<name>` label on the bead; press `r` on the confirmation line to switch roles). `c`/`x`/`m`/`i`/`t` start Claude, Codex, Muse, pi or agy; `D` opens the `[roles.<name>]` role picker directly (`implementer`, `reviewer`, `investigator`, `rollout`, or custom roles).
- `R` resumes exited worker(s) in their worktree or role directory; press `a` (or `c`/`x`/`m`/`i`/`t` directly on the confirmation line) to override the agent kind (for example resuming an exited session onto `pi`).
- `N` creates a new top-level bead (title, optional configured `repo:<name>` label, optional `[roles.<name>]` role, and create vs create+dispatch); `+` creates a child task under the selected bead.
- `@` opens the ask-coordinator input bar, forwarding a free-form prompt to the running idle coordinator without leaving the board.
- `E` toggles the live Events / Inbox view over unread `inbox/` entries, `<state>/notify/events.json`, and recent `AUTO:` journal steps; `↵` jumps to the event's bead on the main board and `i` acknowledges an unread inbox file.
- `C` closes the bead(s) via `quartermaster close --by <operator>` with a reason; `d` runs `quartermaster resolve` (never `--force`).
- `y` copies the id, `p` a pending `RUN:` command, `o` opens the PR, `l` the Linear issue (when `tracker = "linear"` and `linear_workspace` is set, unless the bead's notes link it), `b` pages the full task detail (`quartermaster show` in `$PAGER`).

Starting, resuming, answering, creating and closing ask `y/n` first. Writes show on the board at once and the reload after them confirms what the task store has.

`space` (or `v`) opens a detail pane under the list that follows `j`/`k`: status, priority, labels, parent, created and updated, the description; what a `needs_me` bead waits on (the question and its options or the `RUN:` command, in full) and whether `A` can answer it; the note history; every linked PR with its merge state, review decision and checks; workflow runs; the Linear key and where the issue should be (when enabled); the agent's last screen lines; and the bead's inbox items. `J`/`K` scroll it, `esc` closes it.

`T` opens the tidy view: what looks finished, each with its evidence. Stale claims (in progress, untouched a week, no agent, worktree or PR), beads the verify pass flagged as likely done or closed itself, and closed beads still holding a worktree or an agent, with the worktree's path, branch and anything that makes removing it unsafe (dirty, unpushed commits, an agent inside). `space` marks items and `*` marks all; `C` closes them with a reason, `u` releases stale claims back to open (with a note), `d` runs `quartermaster resolve` (never `--force`; a worktree that isn't safe to remove is refused), and `i` marks only the inbox items shown in those rows handled (not unseen items for the same bead). Obsolete condition-keyed notices are automatically archived in `inbox/done`, preserving coordinator acknowledgement evidence. `quartermaster context` shows each inbox filename; `quartermaster inbox done <file>` dismisses just that item, including global lease-expiry notices. Each action applies to the marked items it fits, or the selected one, and confirms first.

## Herdr keys and sidebar

Add the two-row agent card and keys to `~/.config/herdr/config.toml`
(quartermaster never edits that file itself; this snippet is yours to
install):

```toml
[ui.sidebar.agents]
rows = [["state_icon", { token = "$sh_title" }],
        [{ token = "$sh_state", rules = [{ starts_with = "needs you", fg = "#f38ba8", bold = true },
                                          { starts_with = "checks failing", fg = "#f38ba8" },
                                          { starts_with = "in review", fg = "#f9e2af" },
                                          { starts_with = "ready to merge", fg = "#f9e2af" },
                                          { starts_with = "rolling out", fg = "#f9e2af" },
                                          { starts_with = "merged", fg = "#a6e3a1" }] }]]

[[keys.command]]
key = "prefix+j"
type = "plugin_action"
command = "quartermaster.board"

[[keys.command]]
key = "prefix+shift+j"
type = "plugin_action"
command = "quartermaster.coordinator"
```

Row 1 (`$sh_title`) is a concise, human-readable title for the work plus
its PR and repo when known, such as `Fix login redirect · web#128`.
Row 2 (`$sh_state`) is the standing in plain words only — `needs you`,
`working`, `in review · approved`, `checks failing`, `merged` — never
raw policy reasons, merge-blocker lists or verifier output; the full
detail stays on the board. Cards are sorted needs-you-first by the
`sh_rank` token.

Finished panes leave the sidebar on their own: once a bead closes, its
PR merges, or a reviewer/verifier role completes, the ticker closes
that worker's pane after a 10-minute grace period. The pane you are
focused on, the coordinator and desk panes, and any agent still working
are never closed, and closing a pane keeps its worktree, branch and
session logs on disk.

`quartermaster.focus-clipboard` (Claude), `quartermaster.focus-clipboard-codex`, `quartermaster.focus-clipboard-muse`, `quartermaster.focus-clipboard-pi` and `quartermaster.focus-clipboard-agy` focus or start the bead whose id is on the clipboard, if you want keys for those too.

## Hourly digest

`quartermaster digest` is a snapshot for clearing through beads: every bead that isn't closed, grouped as

1. **Needs you**: `needs_me`, with the question (or `RUN:` command) from its latest note, and in-progress beads whose agent is stopped at a prompt;
2. **Waiting on review/merge**: in progress with an open PR, with its checks, review decision and conflicts;
3. **Blocked**: `blocked`, with its latest note, or blocked by a bead that isn't closed;
4. **In progress**, with its agent's state;
5. **Ready / next**: open with the `next` label;
6. **Backlog**: a count and the top five by priority.

Each line has the id, priority, title, assignee, when it was last updated and its Linear key (when enabled), and is marked **STALE** when a needs-you bead has waited over 4 hours, an in-progress one has had no update in 24 hours, or a blocked one in 7 days. A "changed since the last digest" section lists new needs-you and newly blocked beads, PRs whose checks went green, that were approved or that merged, and beads closed since.

It's built from live state with no LLM: task-store queries for the open beads and those closed since the last run, Herdr's agent list, and one GitHub GraphQL query per 20 PRs, run in parallel, for the PRs that active beads link. A PR that has merged or closed is remembered in `digest-state.json` in the state dir and not asked about again. A run takes a few seconds.

The full digest goes to `digest.md` in the state dir every run. Delivery is `--deliver`, a comma-separated list (default `desktop`, or `QUARTERMASTER_DIGEST_DELIVER`):

- `desktop`: desktop notification (`notify-send` on Linux, `osascript` on macOS) with the counts, the changes and the top of needs you;
- `slack`: the same summary, a little longer, to Slack (off unless configured, below);
- `stdout`: the full digest;
- `none`: only the file.

Nothing is sent when nothing changed and nothing needs you, unless `--always`. The `digest` plugin action (`Quartermaster: digest of every open bead`) opens the last digest in a popup; `quartermaster digest show` pages it in a terminal.

**Hourly scheduler.** `quartermaster digest install` installs the hourly job for your platform:

- **Linux:** writes `quartermaster-digest.service` and `quartermaster-digest.timer` (from [`systemd/`](../systemd/)) to `~/.config/systemd/user/`, plus a drop-in with `PATH` (finding `quartermaster`, `gh`, `herdr`, `notify-send`, `git`, and mise's shims if you use mise), then enables the timer (`OnCalendar=hourly`, `Persistent=true`). Check it with `systemctl --user list-timers quartermaster-digest.timer` and `journalctl --user -u quartermaster-digest`.
- **macOS:** writes and loads a `launchd` user agent (from [`launchd/`](../launchd/)) in `~/Library/LaunchAgents/`.

Run `quartermaster digest install` again after moving tools; `quartermaster digest uninstall` removes it all. It runs `~/.local/bin/quartermaster`, so `configure` comes first.

**Slack.** Put the settings in `~/.config/quartermaster/digest.env` (read by the service if present; `chmod 600` it), either an incoming webhook:

```sh
QUARTERMASTER_DIGEST_DELIVER=desktop,slack
QUARTERMASTER_DIGEST_SLACK_WEBHOOK=https://hooks.slack.com/services/...
```

or a bot token with `chat:write` and a channel, or your user id for a DM from the bot:

```sh
QUARTERMASTER_DIGEST_DELIVER=desktop,slack
QUARTERMASTER_DIGEST_SLACK_TOKEN=xoxb-...
QUARTERMASTER_DIGEST_SLACK_CHANNEL=U0123456789
```

## Install and build from source

Install the prebuilt Herdr plugin:

```sh
herdr plugin install travisjeffery/herdr-quartermaster --ref v0.8.0
```

Herdr downloads the prebuilt binary for your machine and checks it against the release's checksums. Then, from a workspace in the repository you want quartermaster to work in:

```sh
herdr plugin action invoke configure --plugin quartermaster
```

`configure` auto-detects your repository, `branch_prefix` (from your OS/git user), installed agent CLI (`claude`, `codex`, `pi`, `muse`, `agy`), `forge` (`"github"` when `origin` points to GitHub and `gh` is on `PATH`, else `"none"`), and defaults `tracker = "none"` (with a commented Linear example). You can override any detected value with `--repo`, `--forge`, `--tracker`, `--agent`, `--branch-prefix`, or `--operator`. It writes `~/.config/quartermaster/config.toml` if none exists, links `~/.local/bin/quartermaster` (and `~/.local/bin/qm`), sets up the sidebar sort, and prints a summary of active vs. off integrations. It's safe to run again and never overwrites an existing config.

To build from source instead: clone the repo, run `go build -o bin/quartermaster .`, then `herdr plugin link "$PWD"` and `bin/quartermaster configure --repo <path>`.

The name `quartermaster` is only this tool's binary and Herdr plugin id; it is not published to any package registry.

## Upgrading from flatcircle, kelpie or shepherd

quartermaster was called flatcircle, kelpie before that, and shepherd before that. The first quartermaster command moves `~/.config/flatcircle` to `~/.config/quartermaster` and `~/.local/state/flatcircle` to `~/.local/state/quartermaster` (or the `kelpie` or `shepherd` dirs, for an install that never took a later name), leaving a link at each old path, so the config, inbox, ticker log, worktree bookkeeping and coordinator folder carry over and an older running ticker or coordinator keeps working. Links left by earlier upgrades still resolve through the `flatcircle` one. If the new directory already exists it is used and the old one is left alone. `FLATCIRCLE_CONFIG_DIR`, `FLATCIRCLE_STATE_DIR` and their `KELPIE_` and `SHEPHERD_` forms are still read when the `QUARTERMASTER_` ones are unset.

`flatcircle`, `kelpie` and `shepherd` still work as deprecated aliases: their `bin/` links point at `bin/quartermaster`, `configure` repoints existing `~/.local/bin` links under those names, and running one prints a one-line notice. A coordinator agent still named by an old name is renamed `quartermaster` by the ticker, and its workspace, if still labelled with an old name, is relabelled `quartermaster`. An older ticker is restarted as quartermaster by `quartermaster ticker start`. The Herdr plugin id changed too, so unlink the old plugin, link or install this one, and rename `flatcircle.*` (or `kelpie.*`, `shepherd.*`) keys in `~/.config/herdr/config.toml` to `quartermaster.*`.
