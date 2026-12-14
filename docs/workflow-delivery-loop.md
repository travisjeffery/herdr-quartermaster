# End-to-end delivery loop: design → ping-pong review → merge → chained rollout

Quartermaster supports a streamlined, bounded autonomous delivery loop that
keeps routine diagnosis → fix work inside a single implementer worker, reserves
intermediate skeptical review loops for high-risk `security_paths` or explicit
opt-in passes, and preserves completion-time read-only verification and
post-merge rollout gating:

```text
design (bead description + ## Acceptance)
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
PR / CI / automated + required review / merge → implementer bead closes
  │  (rolling-out, Actions-run, and no-PR beads always pass completion-time read-only verifier)
  ▼  unblocked auto-dispatch (gated by [autonomy] target class)
chained rollout (role:rollout + rollout-target:<target>, worktree-free)
  │  watch build/deploy runs → gate plan → live verify → quartermaster close (read-only verifier)
  ▼
verified done
```

Every transition is durable, idempotent, deduplicated, and bounded by the
autonomy dial. Avoid splitting mandatory `investigator → implementer` handoffs
for routine bugs or features; reserve `role:investigator` for strict read-only
isolation boundaries (see [docs/roles.md](roles.md#choosing-when-to-split-roles-avoid-mandatory-handoffs)).

## Stage 1: Design and acceptance criteria

Start with an implementer bead whose description states the design, scope
boundaries (for parallel lanes), and 2–4 checkable bullets under
`## Acceptance`. For high-stakes or ambiguous designs, you can first run a
multi-model planning council (`quartermaster council start <bead> --panel <name>`)
to fan out independent read-only planning roles and synthesize a fact-checked
canonical plan + file-disjoint bead DAG; see [docs/council.md](council.md).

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
escalation), label the bead:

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
auto_trigger = true            # default true; set false to emit review_needed without auto-spawning
security_role = "security-review"  # default; falls back to "reviewer" if the role is not configured
security_paths = [
  "**/auth/**",
  "**/iam/**",
  "**/.github/workflows/**",
  "**/migrations/**",
]
```

How automatic triggering and routing work:

- **Automatic pre-PR & new-head trigger (without redundant routine-PR stacking)**:
  when an active `role:implementer` bead labelled `review:required` reaches a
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
    normally, invoking `quartermaster review request <bead> --head <sha> --spawn
    --by ticker` (gated by autonomy Class 3, rolling-hour budgets, and active-
    cycle head-SHA deduplication), or falling back to one deduplicated
    `review_needed` inbox event when auto-trigger is skipped, disabled, or fails.
- **Headless `inbox-runner` auto-trigger**: when a `review_needed` inbox item
  for an active `review:required` implementer bead is processed by
  `inbox-runner`, it invokes `quartermaster review request <bead> --head <sha>
  --spawn --by inbox-runner` deterministically (subject to Class 3 autonomy,
  budget, and head-SHA dedup) and acknowledges the inbox file without spending a
  headless LLM turn.
- **Path-based security-review selection**: `review request --spawn` inspects
  changed files with `git diff --name-only <base>...<head>`. If any changed path
  matches `[review] security_paths` (supporting `**` across directories and
  `path.Match` segment wildcards) and `security_role` exists in config,
  Quartermaster spawns and dispatches a `role:<security_role>` sibling bead;
  otherwise it falls back cleanly to `role:reviewer` while still highlighting
  the matched security paths in the review prompt, bead description, note, and
  `quartermaster review status`. If a later ping-pong round introduces changes
  matching `security_paths`, Quartermaster upgrades from a plain `role:reviewer`
  to `role:<security_role>`.

### Requesting a review round manually

```sh
# Resolve HEAD from the open PR or clean local worktree (or pass --head <40-sha>),
# spawn a worktree-free sibling role:reviewer bead, and start round 1 (uncapped by default):
quartermaster review request task-10 --spawn

# Reuse an existing reviewer bead or set an explicit positive round cap (0 = uncapped, default 0):
quartermaster review request task-10 --head <40-char-sha> --reviewer task-rev --max-rounds 3
```

What `review request` guarantees:

- **Durable per-bead state** in `<state>/review-loops/<bead>.json` (`0700` dir,
  `0600` atomic writes, exclusive per-bead `flock`), mirrored to `REVIEW REQUEST:`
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
  `quartermaster review request <bead>` always starts the requested review pass
  even if ticker auto-trigger previously skipped that head due to an automated
  PR review gate.
- **No parent-child deadlock**: spawned reviewer beads share the implementer's
  parent (if any) rather than parenting under the implementer bead, so they
  never hold the implementer out of `merged` state.

### Recording structured verdicts

The reviewer inspects the exact head commit SHA against the implementer bead's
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
  `CLASS: 3` note, and sets the implementer bead to `needs_me`. Automated
  callers cannot raise, uncap, or reset an active cap; only explicit operator
  action (`quartermaster review request <bead> --reset --by <operator>`) resets
  it.
- **Automatic sibling reviewer cleanup on `can_merge`**: when
  `quartermaster review verdict <bead> --verdict can_merge` records a passing
  verdict for a spawned sibling reviewer bead, Quartermaster automatically
  closes the sibling reviewer bead with the verdict summary (gated by autonomy
  Class 3) and resolves its role directory or worktree — never touching the
  implementer bead or manually supplied `--reviewer` beads. If the reviewer
  agent invoked `review verdict` mid-turn (still working), resolution is
  deferred and completed automatically on the next ticker pass once the agent
  goes idle.
- **New-head wakeups**: on each tick, if an implementer bead in
  `changes_requested` (or labelled `review:required`) advances to a new clean
  head SHA while uncapped (`max_rounds = 0`) or under a configured `max_rounds`
  cap, `review:required` beads automatically start the next review round
  (falling back to one deduplicated `review_needed` inbox event if
  gated/disabled), and non-`review:required` active loops emit one deduplicated
  `review_needed` inbox event for coordinator or `inbox-runner` handling without
  looping.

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

### Attaching a chained rollout bead

Attach a dependent worktree-free `role:rollout` bead either at dispatch time or
later via `quartermaster rollout chain`:

```sh
# Option 1: chain automatically when dispatching the implementer
quartermaster dispatch task-10 --rollout-target dev

# Option 2: attach (or idempotently reuse) a chained rollout bead anytime
quartermaster rollout chain task-10 --target latest
quartermaster rollout chain task-10 --target staging \
  --title "Roll out rate limiter to staging" \
  --acceptance "Staging deploy workflow completes green" \
  --acceptance "Gateway returns 429 with Retry-After on burst probe"

# Inspect chained rollout beads and whether the autonomy dial permits auto-dispatch
quartermaster rollout status
quartermaster rollout status task-10 --json
```

How the chain is structured:

- Labels: `role:rollout`, `rollout-target:<target>`, and the implementer's
  `repo:<name>` label (if present).
- Dependency: `blocked-by:<impl-bead>` (`blocks` edge).
- Parenting: shares the implementer bead's parent (sibling under the same epic
  or standalone) — **never** parented under the implementer bead itself, so the
  implementer bead has zero open children, moves cleanly to `merged` when its PR
  merges, and closes.
- Idempotent: calling `rollout chain` or `dispatch --rollout-target` again for
  the same `(impl-bead, target)` reuses the existing non-closed rollout bead.

### Autonomy dial gating by target class

Configure `[autonomy]` patterns in `~/.config/quartermaster/config.toml`:

```toml
[autonomy]
level = 5
max = 7
prod = ["*prod*", "*production*"]
dev = ["dev*", "latest"]
```

Dispatching a targeted `role:rollout` bead (via ticker auto-dispatch on unblock,
manual coordinator `quartermaster dispatch`, or headless `inbox-runner`) enforces
`max(3, targetClass(target))` plus `[autonomy.budget]`:

| Target example | `[autonomy]` match | Effective dispatch class | Auto-dispatches at L5? |
| --- | --- | --- | --- |
| `dev`, `dev-east`, `latest` | Matches `dev` (and not `prod`, with `prod` set) | **Class 5** | Yes (L5+) |
| `staging`, `qa` | Matches neither `prod` nor `dev` (with `prod` set) | **Class 6** | No — surfaces `unblocked` inbox item (auto-dispatches at L6+) |
| `prod`, `app/prod` | Matches `prod` (or `prod` is unset) | **Class 7** | No — surfaces `unblocked` inbox item (auto-dispatches at L7+ or `--by TJ`) |

### Unblocked auto-dispatch and `inbox-runner` coordination

When the implementer bead closes (or all remaining `blocks` dependencies and
referenced upstream PRs clear):

1. **Ticker auto-dispatch**: on the next tick, `blockerWakeupPass` verifies that
   the rollout bead is still `open` (live re-read), all blockers are cleared,
   agent discovery is complete, no live worker exists, and the bead is not held
   or headless-owned. If the target's autonomy class and hourly budget pass, the
   ticker notes the upstream cleared blocker / merged PR URL(s) on the rollout
   bead, dispatches the worktree-free `role:rollout` worker, records an
   `AUTO: [ticker L<n> C<c>]` note and journal entries, and marks the transition
   in `state.json` so ticker restarts never double-dispatch.
2. **Above-dial fallback**: if the target's class exceeds the bead's autonomy
   level (for example `staging` C6 or `prod` C7 at L5), the ticker does not
   dispatch; it emits an `unblocked` inbox event (`Clears.Kind =
   "unblocked_dispatch"`).
3. **Headless `inbox-runner` & idle coordinator coordination**:
   - `inbox-runner` preflight skips `unblocked_dispatch` items whose bead is
     already running (`already_dispatched`) or whose target class exceeds the
     bead's level (`rollout_above_level`), avoiding duplicate dispatches and
     wasted headless turns.
   - Once any actor dispatches or closes the rollout bead, `reconcileInbox`
     automatically archives stale `unblocked_dispatch` inbox items on the next
     tick.
   - `rolloutBrief` includes the explicit `rollout-target:<target>` and
     `quartermaster autonomy check <id> --action rollout --target <target>`
     instructions. The rollout worker labels the bead `rolling-out`, tracks
     post-merge Actions run URLs, validates IaC previews via `quartermaster gate
     plan --target <target>`, verifies live health against `## Acceptance`, and
     closes via `quartermaster close` (which runs the read-only verifier and
     removes `rolling-out` on pass).
