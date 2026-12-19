# Worker roles (`[roles.<name>]`)

Quartermaster supports configurable worker roles so the coordinator can
dispatch specialized workers — code reviewers, read-only investigators,
post-merge rollout operators, or custom roles — without creating throwaway git
worktrees or sending PR-authoring instructions to non-coding workers.

## Built-in presets

Five roles are always available with zero configuration and can be customized
under `[roles.<name>]` in `~/.config/quartermaster/config.toml`:

| Role | Default `worktree` | Default `brief` | Default `effort` | Purpose |
| --- | --- | --- | --- | --- |
| `implementer` | `true` | `implementer` | *(agent default)* | Default coding worker. Owns diagnosis, implementation, testing, PR authoring, and auto-merge end-to-end in one context without splitting a separate investigator handoff. |
| `reviewer` | `false` | `reviewer` | `high` | Skeptical, evidence-first PR or pre-PR reviewer reserved for high-risk `security_paths` diffs, pre-PR checks, or explicit opt-in reviews (avoiding redundant stacking on routine PRs already covered by an automated review gate). Inspects full diff, tests/CI checks, and all review threads against the target bead's description, design notes, and `## Acceptance` criteria; records structured `can_merge` / `cannot_merge` verdicts via `quartermaster review verdict` (routing findings back to the implementer via `quartermaster tell`, and escalating to `needs_me` if an optional positive `max_rounds` cap is configured and reached); omits PR-authoring/auto-merge boilerplate; approves at the exact verified head SHA only when explicitly authorized with zero blocking findings. Never includes internal tracking IDs or tooling mentions in public reviews. |
| `investigator` | `false` | `investigator` | `medium` | Strictly read-only triage and root-cause diagnosis reserved for tasks that genuinely require a read-only isolation boundary (live incident triage, audits, planning councils, or read-only research). Gathers live evidence with zero mutations to repos, PRs, or infrastructure; summarizes findings and self-contained follow-up beads with `## Acceptance` criteria so one implementer can own any fix end-to-end. |
| `rollout` | `false` | `rollout` | `low` | Post-merge rollout and live verification. Uses `rolling-out`, optional `rollout-target:<target>` target-class dial gating (Class 5 for configured `[autonomy] dev`, Class 6 for other non-prod, Class 7 for prod/unmatched), and Actions run URLs; validates IaC previews with `quartermaster gate plan`, respects autonomy dial and `needs_me` gates, verifies live acceptance criteria, and closes via `quartermaster close`. |
| `autoresearch` | `true` | `autoresearch` | `high` | Constraint-gated `pi-autoresearch` optimization worker (`agent = "pi"`). Requires a pinned `[autoresearch] extension_path`, explicit `maxIterations` and autonomy spend bounds, and `lock:bench-cpu` serialization; enforces immutable harness & `frozen_paths` SHA-256 verification via `pi/quartermaster.ts`, skips `quartermaster task prime` compaction bloat, suppresses `review:required` auto-trigger while `autoresearch:running` is set, bridges milestones/stops via `.auto/hooks/after.sh`, and enforces clean `.auto/`-free branch diffs before PR creation or `quartermaster close`. |

## Effort-first calibration

Control reasoning depth through explicit per-role and per-agent effort settings
instead of adding uncalibrated prose boosters (such as shouted `IMPORTANT:`,
`MUST`, `ONLY`, `ZERO`, or "be extra careful") to prompts. Generated briefs keep
concrete scope boundaries and machine-parsed protocol tokens (`CRITICAL:`,
`RUN:`, `RAN:`, `AUTO:`, `QUESTION:`, `OPTIONS:`, `CLASS:`, `VERIFY:`,
`NEEDS_ME ANSWERED:`, `[quartermaster.*]`, `## Acceptance`, `gate plan`) intact
without emphasis inflation.

When `[roles.<name>]` leaves both `effort` and `thinking` unset, Quartermaster
applies calibrated defaults that work across every supported agent CLI:

- **High (`high`):** `reviewer`, `autoresearch`, roles matching `[review] security_role` (default `security-review`), custom roles containing a `security` name token (for example `security-audit` or `security-cleanup`), and custom roles using `brief = "reviewer"` or `brief = "autoresearch"`.
- **Medium (`medium`):** `investigator` and custom roles using `brief = "investigator"`.
- **Low (`low`):** `rollout`, custom roles using `brief = "rollout"`, and custom roles containing `housekeeping`, `chore`, or `cleanup` name tokens (security tokens take precedence when combined).
- **Agent default (unset):** `implementer` and other custom roles inherit the base `[agents.<kind>]` effort or agent CLI default.

Override any preset by setting `effort` (or its alias `thinking` — set at most
one per role) under `[roles.<name>]`. Set `effort = "inherit"` (or
`thinking = "inherit"`) to opt out of a calibrated default and inherit the base
agent args instead. Quartermaster maps the resolved level to each agent CLI:
`--thinking` (`pi`), `--effort` (`claude`, `agy`), `--reasoning-effort`
(`muse`), and `--config model_reasoning_effort=<val>` (`codex`), replacing any base
effort flag from `[agents.<kind>]`.

For `pi` virtual auto models (`quartermaster/worker-auto` and
`quartermaster/coordinator-auto`), a router chain entry with an explicit
`:thinking` suffix overrides the launch `--thinking` flag for that model; entries
without a suffix use the launch `--thinking` level.

## Choosing when to split roles (avoid mandatory handoffs)

Keep work in one worker unless a role boundary provides real isolation or risk control:

- **Diagnosis → fix stays in one `implementer` worker by default:** when a bug or feature requires inspecting code/logs and then shipping a fix, dispatch a single `implementer` worker. Avoid splitting an `investigator` bead just to diagnose before creating an `implementer` bead to fix it—the handoff duplicates context without adding safety.
- **Reserve `investigator` for strict read-only isolation:** use `--role investigator` when mutations must be prevented by construction—live production incident triage, security/architecture audits, multi-model planning councils, or read-only research where no code edit is planned. When an investigation does uncover a concrete fix, capture crisp facts once so a single `implementer` can ship it end-to-end.
- **Reserve `reviewer` / `review:required` for high-risk or opt-in passes:** avoid stacking intermediate review loops on routine PRs when CI or an automated PR review gate already covers the commit. Use `review:required` and `[review] security_paths` for sensitive paths (auth, IAM, workflows, migrations), pre-PR validation of complex changes, or explicit opt-in reviews via `quartermaster review request`. Completion-time acceptance verification for `rolling-out`, Actions-run, and no-PR beads remains enforced independently by the read-only verifier on `quartermaster close`.
- **Use `rollout` for distinct post-merge target stages:** attach `role:rollout` + `rollout-target:<target>` when post-merge deployment, provisioning, or live environment verification needs target-class autonomy gating (`dev` Class 5, other non-prod Class 6, `prod` Class 7).

## Selecting and persisting a role

Pass `--role <name>` to `quartermaster dispatch` (or `quartermaster focus`), or
label the bead with `role:<name>`:

```sh
quartermaster dispatch task-42 --role reviewer
quartermaster dispatch task-43 --role investigator
quartermaster dispatch task-44 --role rollout
```

Resolution precedence:

1. `--role <name>` CLI flag
2. `role:<name>` label on the bead
3. `implementer` (default)

When a non-default role is selected via `--role`, `dispatch` persists
`role:<name>` on the bead (and replaces any prior `role:*` label) so
`quartermaster resume`, `quartermaster resolve`, and `quartermaster context`
stay consistent automatically. Default `implementer` dispatches add no label.

Validation fails closed:

- Multiple distinct `role:*` labels on one bead are rejected (even when
  `--role` is supplied).
- An empty `role:` label or an unknown role name is rejected before any
  worktree, role directory, or bead claim is created.

## Configuration (`[roles.<name>]`)

Override built-in presets or add custom roles in
`~/.config/quartermaster/config.toml`:

```toml
[roles.reviewer]
agent = "pi"
model = "anthropic/claude-opus-5-5"
effort = "high"                  # calibrated default for reviewer; alias for thinking
exclude_tools = ["edit", "write"]
instructions = "Verify every edge case and concurrency invariant."
instructions_file = "~/prompts/review-checklist.md"

[roles.investigator]
agent = "pi"
effort = "xhigh"                 # overrides calibrated default (medium)
exclude_tools = ["edit", "write"]

[roles.rollout]
effort = "inherit"               # opts out of calibrated default (low) and inherits [agents.<kind>]

[roles.security-audit]
worktree = false
agent = "claude"
model = "claude-opus-5-5"
effort = "max"                   # overrides calibrated security default (high)
brief = "investigator"
args = ["--verbose"]
instructions = "Cite exact file paths and reproduction steps."
```

### Fields

| Field | Type | Description |
| --- | --- | --- |
| `worktree` | `bool` | Overrides whether dispatch creates a git worktree and branch. Unset defaults to `true` for `implementer` and custom roles, and `false` for built-in `reviewer`, `investigator`, and `rollout`. |
| `agent` | `string` | Optional agent kind override: `claude`, `codex`, `muse`, `pi`, `agy`, or `auto`. Overridden by an explicit `--agent` CLI flag. |
| `model` | `string` | Optional model override. Replaces any existing `--model` (or `-m` for `codex`) flag in `[agents.<kind>] args`, or appends `--model <val>`. |
| `effort` / `thinking` | `string` | Optional reasoning effort/thinking override (aliases; set at most one): `--thinking` for `pi`, `--effort` for `claude` and `agy`, `--reasoning-effort` for `muse`, `--config model_reasoning_effort=<val>` for `codex`. Replaces any existing equivalent flag before resume subcommands. Set `"inherit"` to clear a calibrated role default and inherit `[agents.<kind>]` or the agent's own default. |
| `args` | `[]string` | Optional extra CLI arguments appended to the worker launch args (before resume subcommands). |
| `exclude_tools` | `[]string` | `pi`-only list of tool names or patterns (for example `edit`, `write`, `mcp__server__*`) merged into `--exclude-tools` without dropping base `[agents.pi]` exclusions and without duplicates. |
| `brief` | `string` | Brief template: `"implementer"`, `"reviewer"`, `"investigator"`, `"rollout"`, or `"autoresearch"`. Defaults to the role name for built-in presets, else `"implementer"`. |
| `instructions` | `string` | Optional inline text appended under `Role instructions (<name>):` after global `instructions.md`. |
| `instructions_file` | `string` | Optional path (`~`-expanded) appended under `Role instructions (<name>):`. Missing or unreadable files fail dispatch closed. |

Role names must match `^[a-z0-9][a-z0-9_-]*$`. Invalid names, unknown `agent`
or `brief` values, whitespace in `model`, setting both `thinking` and `effort`,
invalid `effort`/`thinking` levels (including non-`pi` levels on `agent = "pi"`
or `autoresearch`), or comma/whitespace-containing `exclude_tools` entries fail
config loading closed.

## `worktree = false` directory lifecycle

When a role's effective `worktree` is `false`:

- **Dispatch**: skips git fetch, branch creation, and git worktree creation
  entirely. Works even when reviewing or investigating a repository that is not
  cloned locally. Quartermaster creates an isolated private working directory
  at `<state>/roles/<bead>` (mode `0700`), opens a Herdr workspace there, and
  mentions the bead's configured repository path (if any) in the brief strictly
  for read-only reference so the worker never dirties the main checkout.
- **Resume**: `quartermaster resume` (and `quartermaster context`'s resumable
  detection) discovers exited `worktree = false` workers via
  `<state>/roles/<bead>` without requiring git worktree listing, reuses an open
  free pane in that workspace (or opens a workspace at `<state>/roles/<bead>`),
  and restarts the worker with its role's `agent`, `model`, `thinking`, `args`,
  and `exclude_tools`.
- **Resolve**: `quartermaster resolve <bead>` closes any idle non-worktree
  Herdr workspace for the bead and removes `<state>/roles/<bead>` cleanly
  without touching git worktrees or branches. Calling `resolve` again is
  idempotent. Open beads or working agents still require `--force`.

## Inspecting configured roles

Run `quartermaster roles` (read-only) to list all built-in presets and custom
configured roles with their effective settings:

```sh
quartermaster roles
quartermaster roles --json
```

`quartermaster roles --json` outputs a JSON array of effective role objects
containing `name`, `worktree`, `agent`, `model`, `thinking`, `args`, `brief`,
`exclude_tools`, `instructions`, `instructions_file`, `custom`, and
`configured`.

## Ping-pong reviews and chained rollouts

Two built-in workflow helpers build directly on `reviewer` and `rollout` roles:

- **Implementer ↔ reviewer ping-pong (`quartermaster review`)**: runs a
  worktree-free `role:reviewer` (or path-escalated `security-review`) pass
  against an implementer bead's exact head commit SHA, tracks rounds and
  active-cycle head-SHA dedup in `<state>/review-loops/<bead>.json`, routes
  blocking `cannot_merge` findings back to the implementer via
  `quartermaster tell`, and avoids stacking redundant auto-triggered reviewers
  on routine non-`security_paths` PRs already covered by an automated PR review
  gate while always escalating `[review] security_paths` diffs. Rounds are
  uncapped by default (`max_rounds = 0`), escalating to `needs_me` when an
  explicit positive `max_rounds` cap (`[review] max_rounds` or
  `--max-rounds N`) is reached; automated callers cannot raise, uncap, or reset
  an active positive cap.
- **Chained implement → rollout (`quartermaster rollout chain`,
  `quartermaster dispatch --rollout-target <target>`)**: attaches a dependent
  worktree-free `role:rollout` bead with `rollout-target:<target>` and a
  `blocks` dependency on the implementer bead. Once the implementer bead closes,
  the ticker auto-dispatches the rollout bead when its autonomy level reaches
  the target's class (Class 5 for configured `[autonomy] dev`, Class 6 for other
  non-prod, Class 7 for prod or unmatched targets).

## Constraint-gated autoresearch (`role:autoresearch`)

`role:autoresearch` hosts bounded `pi-autoresearch` campaigns inside an isolated
worktree under strict anti-Goodhart and autonomy controls:

```toml
[autoresearch]
extension_path = "~/.local/share/pi-autoresearch/extensions/pi-autoresearch/index.ts"
# extension_sha256 = "<64-char hex digest>"       # optional single-file pin for index.ts
# extension_tree_sha256 = "<64-char hex digest>"  # optional multi-file tree pin (`quartermaster autoresearch hash`)
default_max_iterations = 30
max_iterations_cap = 100
# default_spend_usd = "20"                        # optional default spend bound
# require_bench_lock = true                       # default true (enforces lock:bench-cpu)
```

Dispatch with explicit bounds and pinned harness inputs:

```sh
quartermaster dispatch task-50 --role autoresearch \
  --max-iterations 30 --spend 20 \
  --harness-dir ./campaign-harness \
  --freeze merge_policy_test.go
```

Guardrails enforced fail-closed:

- **Pinned extension, tree integrity & bundled skills**: floating extension specs
  (`npm:`, `git:`, URLs) are rejected at config load. Dispatch fails closed
  unless `extension_path` is configured (matching `extension_sha256` and/or
  multi-file `extension_tree_sha256` when set; compute with
  `quartermaster autoresearch hash`), `maxIterations` is within
  `1..max_iterations_cap`, a spend bound (`--spend`, `default_spend_usd`, or a
  passing `quartermaster autonomy check <bead> --action spend --amount <USD>`)
  passes the bead's autonomy level, and `lock:bench-cpu` has no active conflict.
  When `extension_path` sits inside a `pi-autoresearch` checkout with a sibling
  `skills/` directory (`autoresearch-create`, `autoresearch-finalize`,
  `autoresearch-hooks`), worker launches also pass `--skill <skills-dir>` to Pi.
- **Immutable harness manifest (`<state>/autoresearch/<bead>/manifest.json`, `0600`)**:
  records SHA-256 digests of `.auto/measure.sh`, `.auto/checks.sh`,
  `.auto/config.json`, `.auto/hooks/*`, concrete `frozen_paths`, and the full
  extension module map (`extension_files` + `extension_tree_sha256`), passed via
  `QUARTERMASTER_AUTORESEARCH_MANIFEST`. `pi/quartermaster.ts` blocks
  `edit`/`write` to harness, manifest, extension modules, and frozen paths,
  rejects explicit `run_experiment` `command` overrides, verifies every SHA-256
  before every `run_experiment` call, enforces cumulative iteration limits
  across segments, and skips `quartermaster task prime` re-injection on `session_compact`.
- **Observability & review-loop safety**: installs reusable `.auto/hooks/after.sh`
  (bridging baseline/significant keep wins to `quartermaster card milestone` with
  v2.0.0 `TIMING` span summaries when present, and budget/plateau stops to
  `quartermaster card ask` / `ask_user`), and suppresses `review:required`
  auto-trigger while the `autoresearch:running` label is set.
- **Clean `.auto/`-free handoff**: `pi/quartermaster.ts` (`gh pr create` /
  `git push`), the `gh` shim (`gh pr create`), `quartermaster review request`,
  `quartermaster autoresearch check-clean`, and `quartermaster close` all fail
  closed if any `.auto/` or campaign file (`autoresearch.md`, `.jsonl`, `.sh`,
  `.checks.sh`, `.ideas.md`, ...) was added or changed relative to the base
  branch. Files the repository already tracks on the base, like its own
  `autoresearch.go`, are not flagged. Once the branch is merged and gone,
  `quartermaster close` checks what the base branch gained since the campaign
  started (its manifest's creation, else the bead's).

See [docs/workflow-delivery-loop.md](workflow-delivery-loop.md) for the full
end-to-end guide, [docs/agents.md](agents.md) for prompt-run planning
councils (seat roles such as `council-*`), and
[docs/shift-handoff.md](shift-handoff.md) for clean-context shift handoffs
(`quartermaster shift`, preserving both git worktrees and `worktree = false`
role directories) and shared-resource mutex labels (`lock:<name>`).
