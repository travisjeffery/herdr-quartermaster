# Phase 4: Dispatch into Herdr, Session Priming, and Focus

Phase 4 adds the v1-native session priming, Herdr pane dispatch, git worktree
management, and focus commands to `quartermaster-rs` (backed by `qm-herdr`,
`qm-store`, and `qm-core`). All commands are one-shot CLI acts: there is no
daemon, ticker, polling loop, quota router, or pi-rpc transport.

## Commands

### `quartermaster-rs prime [ID] [--notes-limit N] [--verify] [--skeleton] [--json]`

Read-only successor to `quartermaster task prime`.

- Resolves `ID` from the positional argument or `$QUARTERMASTER_TASK`. When
  neither is set (e.g. a Claude/Codex `SessionStart` hook outside a dispatched
  task), prints a concise v1 workflow primer and exits `0`.
- Renders one bounded snapshot for the task:
  - task metadata, description/goal, design, labels, hold state, claim state
    (holder, fencing token, TTL/expiry), parent/children, and dependencies
    ordered with unresolved `blocks` dependencies first;
  - acceptance criteria enumerated via the exact Phase 3 `enumerate_criteria`
    code path, alongside `criteria_digest`, current `evidence_pointers`
    (GitHub PR URLs, Actions run URLs, `RAN:` lines), and `context_digest`;
  - recent notes bounded by `--notes-limit` (default `20`), explicitly stating
    the bound and omitted count when truncated (while computing evidence
    pointers and `context_digest` across all notes so digests always match
    Phase 3 `close`);
  - close/verification expectations and the Phase 3 worker attestation fence
    (`QUARTERMASTER_TASK` set => worker session, cannot run `close --attest`;
    attestation is coordinator/operator-only).

### Verification hand-off (`prime --verify` -> `close --eval`)

No second evaluation store or verifier subprocess chain is introduced:

1. Generate the verification brief or skeleton:
   ```sh
   quartermaster-rs prime <id> --verify                  # human brief + skeleton
   quartermaster-rs prime <id> --verify --json           # structured criteria, pointers, digest + skeleton
   quartermaster-rs prime <id> --verify --skeleton > eval.json
   ```
   `evaluation_skeleton` maps 1:1 onto Phase 3's `EvaluationInput` JSON
   (`{"criteria":[{"criterion":"...","status":"","evidence":"","source":"","blocked_by":""}]}`),
   with every enumerated criterion present verbatim exactly once.
2. Fill each criterion's `status` (`"passed"`, `"failed"`, or `"blocked"`),
   plus non-empty `evidence` and `source` (for `passed`/`failed`) or
   `blocked_by` (for `blocked`), and optional `weak` metadata if explicit
   criteria are too weak.
3. Submit to the existing Phase 3 close path:
   ```sh
   quartermaster-rs close <id> --eval eval.json --actor verifier
   ```
   If any criterion is `blocked` (and none `failed`/`weak`), the store records
   `unverifiable` awaiting coordinator/operator attestation (`close --attest`,
   never permitted when `QUARTERMASTER_TASK` is set).

### `quartermaster-rs dispatch <ID> [--agent KIND] [--model MODEL] [--verify] [--focus] [--actor ACTOR] [--ttl DUR] [--notes-limit N] [--json]`

Hands one task to a Herdr pane worker:

1. Writes against the default live database `quartermaster` (the
   strangler-period `QM_ALLOW_LIVE_WRITES` guard was retired after cutover).
2. Refuses tasks that are `closed`, actively held, blocked on unfinished local
   `blocks` dependencies, or actively claimed by another actor.
3. Checks Herdr (`agent.list`) first so re-running `dispatch` for a task that
   is already running reports its live workspace/pane/worktree instead of
   spawning a second worker.
4. Atomically claims the task using Phase 2's fenced claim (`claim_fencing`),
   rolling back a newly acquired claim if launch fails.
5. Prepares or reuses a linked git worktree under
   `<worktree_root>/<repo>/<sanitized-branch>` (resolving `<worktree_root>`
   from `$QM_WORKTREES_DIR`, `[worktrees] directory` in Quartermaster or Herdr
   `config.toml`, `/data/worktrees`, or `~/.herdr/worktrees`).
6. Opens or reuses a Herdr workspace + pane directly over Herdr's Unix socket
   (`workspace.create` / `tab.create`) with `QUARTERMASTER_TASK=<id>` set in
   the pane environment (arming the Phase 3 worker fence), starts the requested
   agent (`agent.start`), and delivers the rendered prime brief (`agent.prompt`;
   uses `prime --verify` mode when `--verify` is passed).
7. Records a `task.dispatched` event in `qm.events` and a `DISPATCH:` note in
   `qm.task_notes` (surfaced by `task <id>`, `catchup`, and `focus <id>`).

### `quartermaster-rs focus <ID> [--json]`

Read-only lookup of a task's latest `task.dispatched` record.

- Without `--json`: focuses the recorded Herdr target (`agent.focus` ->
  `pane.focus` -> `workspace.focus`), or prints a plain message and exits
  non-zero when no dispatch is recorded.
- With `--json`: reports the recorded workspace/pane/worktree without calling
  Herdr.

### Post-close cleanup and `quartermaster-rs cleanup`

Cleanup tears down the live machinery recorded by `dispatch` (and `dispatch
--attach`) strictly in the CLI layer — `qm-store` close transactions
(`evaluate_close`, `attest_close`, `close_by_operator`) are unchanged and
`qm-store` has no Herdr dependency.

#### Trigger surfaces

1. **Automatic post-close hook (default ON):** after any close commits
   (`close --eval` verified, `close --attest` attested, `close --by-operator`
   operator, or `review verdict` closing verified), `qm-cli` invokes
   best-effort cleanup for the task's recorded dispatch(es). Cleanup runs
   immediately once no live worker is attached and never blocks, fails, or
   reopens the close.
2. **Standalone single-task verb:**
   ```sh
   quartermaster-rs cleanup <ID> [--dry-run] [--actor ACTOR] [--json]
   ```
   Runs the same routine for one already-closed task so skipped or failed
   items are retryable (refuses non-closed tasks). `--dry-run` is strictly
   read-only and reports what would happen without mutating Herdr, git, or the
   store.
3. **Sweep mode and hourly systemd timer:**
   ```sh
   quartermaster-rs cleanup --sweep [--dry-run] [--repo KEY] [--limit N] [--actor ACTOR] [--json]
   ```
   Finds closed tasks whose recorded dispatches still have live Herdr or git
   machinery. `--dry-run` previews candidates without changing anything;
   without `--dry-run`, applies the same rails to each candidate. Deferred
   cleanups (such as `skipped_live_worker`, which is the normal case when an
   interactive harness session stays sitting at its prompt after finishing)
   are retried automatically by the oneshot systemd user timer/service pair
   `systemd/quartermaster-cleanup-sweep.{timer,service}` (`OnCalendar=hourly`,
   `Persistent=true`, invoking `%h/.local/bin/quartermaster cleanup --sweep`),
   with no daemon or polling loop. `quartermaster catchup` surfaces closed
   tasks whose latest cleanup outcome is still pending retry
   (`skipped_live_worker`, `partial`, or `failed`) in a dedicated
   `Pending cleanups` section (`pending_cleanups` / `pending_cleanups_count`
   in `--json`).

#### Safety rails and recording

- **Live-worker rail:** inspects Herdr (`agent.list` / `agent.get`) using the
  same `is_live_worker_status` predicate as `review.rs`. If a recorded agent
  is live, pane/workspace teardown is skipped and worktree/branch evaluation
  is deferred until no live agent is attached; the skip and reason are
  recorded on the task. If Herdr cannot be reached to verify liveness,
  teardown fails safely without removing the worktree.
- **Shared-workspace rail:** closes the whole workspace (`workspace.close`)
  only when the workspace is exclusive to the closed task. If the workspace
  hosts other panes, other live agents, another active task's dispatch, or a
  non-linked main repository checkout, cleanup closes only the task's own
  pane (`pane.close`) and leaves the workspace open.
- **Dirty/unmerged worktree and branch rail:** a linked worktree with staged,
  unstaged, or untracked files, an in-progress git operation, or commits on
  its checked-out `HEAD` not merged into the repo's main branch
  (`refs/heads/<base>` or `refs/remotes/origin/<base>`) is never
  force-deleted. It is preserved in place and recorded on the task with its
  path and reason (`dirty`, `unmerged`, or `dirty+unmerged`). Clean, fully
  merged linked worktrees are removed with `git worktree remove` (never
  `--force`), and local task branches are deleted only when strictly merged
  and after their worktree is removed (never protected branches or branches
  checked out elsewhere).
- **Failure policy, preservation, and idempotency:** every changed attempt
  appends a `task.cleanup` event (referencing the recorded `dispatch_event_id`)
  and a single-line `CLEANUP:` note (introducing zero `PR:`/`RUN:`/`RAN:`
  evidence pointers) without modifying or deleting the task row, close
  verdict, prior notes, prior events, or `task.dispatched` record.
  Repeated runs whose per-dispatch outcome fingerprint is unchanged (for
  example, consecutive hourly sweeps observing the same `skipped_live_worker`,
  `preserved`, or unchanged `failed` state with no mutations) suppress
  duplicate recording and append zero new events or notes; a changed outcome
  (such as `skipped_live_worker` -> `cleaned`, `preserved`, or `failed` with
  a new reason) is recorded exactly once. Already-gone workspaces, panes,
  worktrees, and branches count as success, and a second cleanup run on an
  already-clean task is a clean no-op.

## Session hook shapes (cutover reference)

In-repo hook call sites (`pi/quartermaster.ts`, `prompts/briefs/`, docs) now
invoke `quartermaster prime`. Live harness configs outside this repository are
swapped at Phase 6 cutover (when `quartermaster` points at the Rust binary):

Claude Code (`~/.claude/settings.json` — `SessionStart` and `PreCompact`):

```json
{
  "matcher": "",
  "hooks": [
    {
      "type": "command",
      "command": "quartermaster prime 2>/dev/null || true"
    }
  ]
}
```

Codex (`~/.codex/hooks.json` — `SessionStart` and `PostCompact`):

```json
{
  "matcher": "startup|resume|clear",
  "hooks": [
    {
      "type": "command",
      "command": "quartermaster prime 2>/dev/null || true",
      "statusMessage": "Loading task context"
    }
  ]
}

Antigravity (`agy`) (`~/.gemini/config/hooks.json` — `SessionStart`):

agy has lifecycle hooks comparable to Claude Code's and Codex's,
configured as named groups in `~/.gemini/config/hooks.json` (the same file
that already carries the `herdr`, `moshi-hook`, and `run-command-guard`
groups; no Quartermaster hook is configured there today — the Go era never
wired agy, and `docs/agy.md`'s statement that agy has no `SessionStart`
hook was true against agy 1.5.15 and is stale for the installed 1.6.1).
Events: `SessionStart`, `PreInvocation`, `PreToolUse`, `PostToolUse`,
`PostInvocation`, `Stop`. Two contract differences from Claude/Codex drive
the shape below:

- A hook command's stdout is parsed as strict protojson, not injected
  verbatim — plain `quartermaster prime` output would fail to parse, fail
  open, and inject nothing. A wrapper script runs prime and wraps its
  output in an `injectSteps` system message.
- The hook payload (`conversationId`, `workspacePaths`, `cwd`,
  `transcriptPath`, `modelName`, `hookEventName`) carries no task id; the
  wrapper relies on `QUARTERMASTER_TASK` inherited from the pane
  environment, which dispatch already sets before starting agy — the same
  resolution prime uses under Claude/Codex.

Add a named group to `~/.gemini/config/hooks.json`:

```json
{
  "quartermaster-prime": {
    "SessionStart": [
      {
        "type": "command",
        "command": "bash '/home/tj/.gemini/config/hooks/qm-prime.sh'",
        "timeout": 30
      }
    ]
  }
}
```

And install the wrapper beside the existing hook scripts in
`~/.gemini/config/hooks/`:

```sh
#!/bin/sh
# Quartermaster prime injector for Antigravity SessionStart hooks.
# agy parses hook stdout as strict JSON: plain prime output would fail
# to parse and inject nothing, so wrap it in an injectSteps system
# message. Any failure emits {} (fail open, nothing injected).
set -u
cat >/dev/null
out=$(quartermaster prime 2>/dev/null) || out=""
if [ -z "$out" ]; then
  printf '{}\n'
  exit 0
fi
QM_PRIME_OUT="$out" python3 -c '
import json, os
print(json.dumps({"injectSteps": [{"systemMessage": {"systemMessage": os.environ["QM_PRIME_OUT"]}}]}))
'
```

Verified empirically on agy 1.6.1 (2026-12-22): a `SessionStart` hook's
`injectSteps` system message reaches the model. Shortfalls versus
Claude/Codex: agy has no compact event, so there is no post-compaction
re-prime (the substitute, `PreInvocation` gated on `invocationNum == 0`,
would inject a persistent system message every turn and is not part of
this catalogue); and dispatch still delivers prime via `herdr agent
prompt` at pane creation, so the hook is the per-session refresh, not the
only delivery path.
