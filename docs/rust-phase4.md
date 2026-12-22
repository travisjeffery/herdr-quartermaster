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

1. Enforces the strangler-period live-write guard (`QM_ALLOW_LIVE_WRITES=1`
   required to write against the default live database `quartermaster`).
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
```
