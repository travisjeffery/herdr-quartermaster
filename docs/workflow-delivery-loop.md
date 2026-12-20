# End-to-end delivery loop: design → ping-pong review → merge → chained rollout

Quartermaster supports a streamlined, bounded autonomous delivery loop that
keeps routine diagnosis → fix work inside a single implementer worker, reserves
intermediate skeptical review loops for high-risk `security_paths` or explicit
opt-in passes, and preserves completion-time read-only verification and
post-merge rollout gating:

```text
design (task description + ## Acceptance)
  │
  ▼
implement (role:implementer, git worktree — owns diagnosis → fix → tests)
  │  ▲
  │  │  high-risk security_paths, pre-PR pass, or explicit opt-in only
  │  │  (skipped on routine non-security_paths PRs with an automated PR review gate)
  ▼  │
skeptical reviewer (role:reviewer or security-review, worktree-free, head-SHA tracked)
  │  verdict: can_merge (or escalate to needs_me if positive max_rounds cap is reached)
  ▼
PR / CI / automated + required review / merge → implementer task closes
  │  (rolling-out, Actions-run, and no-PR tasks always pass completion-time read-only verifier)
  ▼  unblocked auto-dispatch
chained rollout (role:rollout + rollout-target:<target>, worktree-free)
  │  watch build/deploy runs → gate plan → live verify → quartermaster close (read-only verifier)
  ▼
verified done
```

Every transition is durable, idempotent, deduplicated, and stopped only by the stop lines. Avoid splitting mandatory `investigator → implementer` handoffs
for routine bugs or features; reserve `role:investigator` for strict read-only
isolation boundaries (see [docs/roles.md](roles.md#choosing-when-to-split-roles-avoid-mandatory-handoffs)).

## Stage 1: Design and acceptance criteria

Start with an implementer task whose description states the design, scope
boundaries (for parallel lanes), and 2–4 checkable bullets under
`## Acceptance`. For high-stakes or ambiguous designs, you can first ask the
coordinator to council the question: independent read-only seats plan in
isolation and a blind chair synthesizes a fact-checked plan and a
file-disjoint task split; see [docs/agents.md](agents.md).

```sh
quartermaster task create "Add token-bucket rate limiter" -t task -p 2 -d "$(cat <<'EOF'
Design: enforce per-tenant token bucket in the API gateway middleware.

## Acceptance
- Exceeding burst limit returns HTTP 429 with a Retry-After header
- Concurrent requests pass `go test -race ./...`
- Deployed and verified healthy on `dev`
EOF
)"
```

For routine changes in repositories with an automated PR review gate, let the
implementer diagnose, fix, verify locally, and open the PR directly rather than
stacking an extra intermediate review loop. To opt in to pre-PR or high-risk
implementer ↔ reviewer ping-pong (with automatic `[review] security_paths`
escalation), label the task:

```sh
quartermaster task label add task-10 review:required
```

## Stage 2: Targeted implementer ↔ reviewer ping-pong (`quartermaster review`)

Use `quartermaster review` where an independent skeptical pass adds genuine
risk reduction—diffs matching `[review] security_paths`, pre-PR checks on
complex changes, or explicit opt-in reviews—rather than duplicating passing
automated PR review gates on routine PRs. Rounds are uncapped by default
(`max_rounds = 0`); set a positive `[review] max_rounds` or pass
`--max-rounds N` when you want a hard round cap.

### Automatic trigger and risk-path role routing (`[review]`)

Configure optional round caps and risk-path routing in
`~/.config/quartermaster/config.toml`:

```toml
[roles.security-review]
worktree = false
brief = "reviewer"
instructions = "Audit auth, IAM, workflow, and schema migration diffs for security and access-control regressions."

[review]
max_rounds = 0                 # default 0 (uncapped); set a positive integer to cap rounds before needs_me escalation
reviewer_mode = "persistent"   # persistent | fresh | experiment (docs/reviewer-experiment.md)
auto_trigger = true            # default true; set false to emit review_needed without auto-spawning
security_role = "security-review"  # default; falls back to "reviewer" if the role is not configured
security_paths = [
  "**/auth/**",
  "**/iam/**",
  "**/.github/workflows/**",
  "**/migrations/**",
]
```

Who reviews a round after the first is `[review] reviewer_mode`. The default
reuses the linked reviewer task and hands it the prior findings to re-verify;
`fresh` spawns a new reviewer a round with a prompt that doesn't carry them,
and `experiment` assigns each task to one arm or the other so both run against
the same week's work. Verdicts stay pinned to exact heads under all three, and
every round is journaled with enough to compare them, whether or not the
experiment is on. [The reviewer experiment](reviewer-experiment.md) has the
setting, the cost bounds, and the decision rule.

How automatic triggering and routing work:

- **Automatic pre-PR & new-head trigger (without redundant routine-PR stacking)**:
  when an active `role:implementer` task labelled `review:required` reaches a
  new clean head commit (either a non-draft open PR head, an at-rest draft PR
  head, or an at-rest clean pre-PR worktree with commits ahead of `base_branch`)
  while uncapped (`max_rounds = 0`) or under a configured cap
  (`current_round < max_rounds`), the ticker evaluates whether an internal
  review pass is needed:
  - **Routine non-`security_paths` PR with an automated review gate**: if the
    open PR is not in an active `changes_requested` follow-up cycle, does not
    match `[review] security_paths`, and already has an automated PR review gate
    covering that exact head SHA (a non-ignored automated code/PR review check
    — excluding dependency/license/policy/reviewer-assignment checks, preview
    environments, and workflow preflight jobs, and waiting for multi-job review
    workflows to settle cleanly — a submitted non-dismissed bot review on that
    head SHA, or a fresh independent current-head approval with complete review
    history), auto-trigger skips spawning a redundant intermediate reviewer and
    emits no `review_needed` event (recording the skip reason in
    `quartermaster review status`). If a pending automated review check (or a
    review job in a multi-job workflow) ends as `SKIPPED`, `CANCELLED`,
    `NEUTRAL`, `TIMED_OUT`, `STARTUP_FAILURE`, or `ERROR`, the next tick falls
    back to triggering internal review cleanly.
  - **Fail-closed `security_paths` enforcement**: when `[review] security_paths`
    is configured, any diff matching a security path—or any inability to inspect
    changed files—never skips, even if an automated PR review gate is present.
  - **Draft PRs while working**: draft PRs whose worker is still actively
    working defer auto-review until the worker is at rest or the PR is ready.
  - **Active `changes_requested` follow-ups & pre-PR worktrees**: always trigger
    normally, invoking `quartermaster review request <task> --head <sha> --spawn
    --by ticker` (with active-cycle head-SHA deduplication), or falling back to one deduplicated
    `review_needed` inbox event when auto-trigger is skipped, disabled, or fails.
- **Path-based security-review selection**: `review request --spawn` inspects
  changed files with `git diff --name-only <base>...<head>`. If any changed path
  matches `[review] security_paths` (supporting `**` across directories and
  `path.Match` segment wildcards) and `security_role` exists in config,
  Quartermaster spawns and dispatches a `role:<security_role>` sibling task;
  otherwise it falls back cleanly to `role:reviewer` while still highlighting
  the matched security paths in the review prompt, task description, note, and
  `quartermaster review status`. If a later ping-pong round introduces changes
  matching `security_paths`, Quartermaster upgrades from a plain `role:reviewer`
  to `role:<security_role>`.

### Requesting a review round manually

```sh
# Resolve HEAD from the open PR or clean local worktree (or pass --head <40-sha>),
# spawn a worktree-free sibling role:reviewer task, and start round 1 (uncapped by default):
quartermaster review request task-10 --spawn

# Reuse an existing reviewer task or set an explicit positive round cap (0 = uncapped, default 0):
quartermaster review request task-10 --head <40-char-sha> --reviewer task-rev --max-rounds 3
```

What `review request` guarantees:

- **Durable per-task state** in `<state>/review-loops/<task>.json` (`0700` dir,
  `0600` atomic writes, exclusive per-task `flock`), mirrored to `REVIEW REQUEST:`
  notes and `journal.jsonl`.
- **Active-cycle head-SHA deduplication**:
  - Requesting a head that is already `pending` or already passed (`can_merge`)
    in the active cycle is an idempotent no-op.
  - Requesting any unchanged or reverted head that previously received
    `cannot_merge` in the active cycle is refused until the implementer commits
    or pushes a new head SHA (or the operator runs `--reset --by <operator>`).
- **Safe retry bounds (`max_rounds`)**:
  - Rounds are uncapped by default (`max_rounds = 0`). When a positive cap is
    configured via `[review] max_rounds` or `--max-rounds N`, `review status`
    and review prompts display the active cap and remaining rounds explicitly.
  - Once a positive cap is active on a running loop, automated callers may
    tighten it but cannot raise, uncap, or reset it; only explicit operator
    action (`--by <operator>`, or `--reset --by <operator>` after escalation)
    can raise, uncap, or reset the cap.
- **Explicit opt-in overrides auto-skip**: manually running
  `quartermaster review request <task>` always starts the requested review pass
  even if ticker auto-trigger previously skipped that head due to an automated
  PR review gate.
- **No parent-child deadlock**: spawned reviewer tasks share the implementer's
  parent (if any) rather than parenting under the implementer task, so they
  never hold the implementer out of `merged` state.
- **A pending round keeps a live reviewer**: a round requested while its
  reviewer is closing the previous one can queue behind that close and go down
  with the worker, so the ticker reconciles pending rounds as well as starting
  new ones. When the reviewer task has closed (or vanished) without a verdict
  and its worker is no longer in a turn that might still deliver the queue, the
  ticker hands the same round — same number, same head, round cap untouched —
  to a fresh reviewer through the usual auto-trigger guards. It tries once a
  ticker process, since a request that fails after creating the reviewer task
  saves no loop state; after that, or when auto-trigger is off, one
  `review_needed` inbox item carries the manual command and clears once the
  round is handed over or decided. `review request --head <sha> --spawn` does
  the same hand-over by hand instead of deduplicating against a round nobody
  is reviewing, and `review status` (text and `--json`) flags a pending round
  whose reviewer is closed or whose worker is stopped. A pending round whose
  implementer has closed is history, so nothing flags or revives it.

### Recording structured verdicts

The reviewer inspects the exact head commit SHA against the implementer task's
description, design notes, and `## Acceptance` criteria, then records a
structured verdict:

```sh
# Blocking defect found (routes findings back to implementer via `quartermaster tell`):
quartermaster review verdict task-10 \
  --head <40-char-sha> \
  --verdict cannot_merge \
  --summary "Map race and missing Retry-After header" \
  --finding "middleware/limit.go:42: unsynchronized map write — panics under concurrent traffic" \
  --finding "middleware/limit.go:78: 429 omits Retry-After — violates acceptance criterion" \
  --later "extract helper constant for default window"

# Ready for PR / human review:
quartermaster review verdict task-10 \
  --head <40-char-sha> \
  --verdict can_merge \
  --summary "All blockers resolved; unit and race tests pass"

# Or submit structured JSON via --file <path|->:
quartermaster review verdict task-10 --file verdict.json --json
```

Verdict safety invariants:

- **Concrete blockers only**: `cannot_merge` requires at least one `--finding`;
  optional polish belongs under `--later`.
- **Stale-head protection**: a verdict must match the pending round's exact
  40-character head SHA.
- **Automatic implementer routing**: when `verdict == cannot_merge` and no
  positive `max_rounds` cap has been reached (`max_rounds == 0` or
  `current_round < max_rounds`), Quartermaster routes the numbered findings back
  to the implementer via `quartermaster tell` (or emits a `review_feedback`
  inbox event if the implementer worker is offline).
- **Optional round cap and `needs_me` escalation**: rounds are uncapped by
  default (`max_rounds = 0`). When a positive `max_rounds > 0` cap is configured
  (via `[review] max_rounds` or `--max-rounds N`), feedback prompts warn when
  entering the final round before escalation, and `verdict == cannot_merge` at
  `current_round >= max_rounds` stops routing back to the implementer, records
  `REVIEW ESCALATED:`, appends a structured `QUESTION:` / `OPTIONS:` /
  note, and sets the implementer task to `needs_me`. Automated
  callers cannot raise, uncap, or reset an active cap; only explicit operator
  action (`quartermaster review request <task> --reset --by <operator>`) resets
  it.
- **Automatic sibling reviewer cleanup on `can_merge`**: when
  `quartermaster review verdict <task> --verdict can_merge` records a passing
  verdict for a spawned sibling reviewer task, Quartermaster automatically
  closes the sibling reviewer task with the verdict summary and resolves its role directory or worktree — never touching the
  implementer task or manually supplied `--reviewer` tasks. If the reviewer
  agent invoked `review verdict` mid-turn (still working), resolution is
  deferred and completed automatically on the next ticker pass once the agent
  goes idle.
- **New-head wakeups**: on each tick, if an implementer task in
  `changes_requested` (or labelled `review:required`) advances to a new clean
  head SHA while uncapped (`max_rounds = 0`) or under a configured `max_rounds`
  cap, `review:required` tasks automatically start the next review round
  (falling back to one deduplicated `review_needed` inbox event if
  gated/disabled), and non-`review:required` active loops emit one deduplicated
  `review_needed` inbox event for the coordinator without looping.

Inspect review-loop state at any time:

```sh
quartermaster review status
quartermaster review status task-10 --json
```

Active review loops also appear on threads in `quartermaster context` (text and
`--json`).

## Stage 3: Auto-chained rollout-to-target (`quartermaster rollout`)

Most changes are not truly finished when a PR merges — they need to build,
deploy to a target environment (such as `dev`, `latest`, or `staging`), and pass
live verification. Quartermaster makes the two-stage `implement → rollout` chain
first-class.

### Attaching a chained rollout task

Attach a dependent worktree-free `role:rollout` task either at dispatch time or
later via `quartermaster rollout chain`:

```sh
# Option 1: chain automatically when dispatching the implementer
quartermaster dispatch task-10 --rollout-target dev

# Option 2: attach (or idempotently reuse) a chained rollout task anytime
quartermaster rollout chain task-10 --target latest
quartermaster rollout chain task-10 --target staging \
  --title "Roll out rate limiter to staging" \
  --acceptance "Staging deploy workflow completes green" \
  --acceptance "Gateway returns 429 with Retry-After on burst probe"

# Inspect chained rollout tasks
quartermaster rollout status
quartermaster rollout status task-10 --json
```

How the chain is structured:

- Labels: `role:rollout`, `rollout-target:<target>`, and the implementer's
  `repo:<name>` label (if present).
- Dependency: `blocked-by:<impl-task>` (`blocks` edge).
- Parenting: shares the implementer task's parent (sibling under the same epic
  or standalone) — **never** parented under the implementer task itself, so the
  implementer task has zero open children, moves cleanly to `merged` when its PR
  merges, and closes.
- Idempotent: calling `rollout chain` or `dispatch --rollout-target` again for
  the same `(impl-task, target)` reuses the existing non-closed rollout task.

### Targets

`[targets]` patterns say what a target is — production, dev, or not production —
and gate plan uses that wording. They grant nothing: the chain itself is the
authorization, whatever the target, and a destructive preview still stops.

```toml
[targets]
prod = ["*prod*", "*production*"]
dev = ["dev*", "latest"]
```

### Unblocked auto-dispatch

When the implementer task closes (or all remaining `blocks` dependencies and
referenced upstream PRs clear):

1. **Ticker auto-dispatch**: on the next tick, `blockerWakeupPass` verifies that
   the rollout task is still `open` (live re-read), all blockers are cleared,
   agent discovery is complete, no live worker exists, and the task is not held
   or headless-owned. The ticker notes the upstream cleared blocker / merged PR URL(s) on the rollout
   task, dispatches the worktree-free `role:rollout` worker, records an
   `AUTO: [ticker]` note and journal entries, and marks the transition
   in `state.json` so ticker restarts never double-dispatch.
2. **Held work**: incomplete discovery, a lock, or a tripped breaker still holds dispatch and surfaces an `unblocked` inbox item.
3. **Coordinator handling**:
   - Once any actor dispatches or closes the rollout task, `reconcileInbox`
     automatically archives stale `unblocked_dispatch` inbox items on the next
     tick.
   - `rolloutBrief` includes the explicit `rollout-target:<target>` and
     The rollout worker labels the task `rolling-out`, tracks
     post-merge Actions run URLs, validates IaC previews via `quartermaster gate
     plan --target <target>`, verifies live health against `## Acceptance`, and
     closes via `quartermaster close` (which runs the read-only verifier and
     removes `rolling-out` on pass).
