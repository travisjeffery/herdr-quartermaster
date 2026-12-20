# Explicit offline native-worker maintenance

Maintenance is **off by default** and never run by the ticker, `resolve`,
`sweep`, startup or shutdown. It does not stop a worker or change a task's
state. Development/installation does not authorize live cleanup.

```sh
# Every form previews by default.
quartermaster rpc retain <task> --max-bytes 8388608
quartermaster rpc cleanup <task>
quartermaster rpc cleanup --all            # every retained native worktree
quartermaster rpc cleanup --all --json

# Only after reviewing the preview and obtaining lifecycle authorization:
quartermaster rpc retain <task> --max-bytes 8388608 --yes
quartermaster rpc cleanup <task> --yes
quartermaster rpc cleanup --all --yes
```

`--all` is the same guarded cleanup run once per retained worktree under
`rpc/*/worktree`, not a second set of checks. Active tasks are skipped by
status before any guard or git command runs in their checkout, and ordinary worktrees elsewhere
are never enumerated. The report gives every worktree either the proof that
made it eligible or the plain reason it stays, with the disk each side holds;
`--yes` rechecks each one as it goes, so a preview that has gone stale can't
authorize a removal.

The closed inbox notice and `resolve` point here rather than at each other.
Resolve still never runs maintenance, but for a native worker it now says
what is actually true: a reviewer with no worktree has nothing to remove, a
running worker needs `rpc stop` first, and a stopped or already-gone
supervisor gets the exact cleanup command. The guidance runs the command's
own identity proof before naming that command, so a checkout cleanup would
refuse -- an unprovable session, an ambiguous receipt, a missing or held
lease, a tripped breaker, a detached or locked checkout, a checkpoint the
checkout no longer matches -- gets the reason it stays instead of a command that only refuses it;
what stays conditional is the tree, clean and merged by exact head, and the
sentence says so. Every case also says the part "retained on purpose" used
to leave hanging: the rpc state has no automatic expiry and no command
deletes it -- `rpc retain` can at most bound an eligible worker's event log --
and cleanup only ever removes the worktree. `--force` doesn't
override any of it.

`--yes` applies the operation under the existing `resolve`
gate. It is not a force flag. `--by TJ` is only for a decision actually made by
the operator. There is no override for active tasks, live leases, ambiguous
owner/session evidence, dirty or unmerged work, or adopted/TUI paths.
A future exceptional transition needs a separately reviewed recovery policy.

Optionally configure a byte budget for explicit `rpc retain` calls:

```toml
[rpc_retention]
event_bytes = 8388608
```

Zero/omitted disables retention; a positive budget must be at least 1024 bytes.
`--max-bytes` overrides the configured budget for that invocation only. This
setting does **not** schedule work or cap a running worker's disk use.

## Preconditions and protected evidence

Both operations acquire the **existing** native session lease, nonblocking,
and hold it until the operation finishes. The lease inode is never replaced
or removed. A supervisor/resume cannot acquire it concurrently. A dry run also
checks the lease, but creates no files and does not claim/release the task.

Maintenance requires:

- A native-dispatch or completed-fork reservation with the exact private
  `rpc/<task>/worktree` path. Adopted, fresh-handoff, incomplete-fork, and
  worktree-free role reservations are deliberately excluded, even when a
  source pane is gone. No Herdr operation is invoked.
- Nobody left owning the worker. The free session lease is the load-bearing
  proof, because the supervisor and its pi child both inherit it; the saved
  status adds an empty `error`, no live recorded supervisor or pi process,
  and, bar the one proven exception below, an existing native v3 session whose header matches the saved session
  ID and worktree (and fork metadata when forked). A cleanly `stopped` worker
  qualifies, and so does one whose supervisor is simply gone, whose saved
  phase still says `idle`, `working`, `starting`, `blocked` or `parked` and
  whose socket no longer answers -- `rpc stop` can never reach that one, so
  requiring `stopped` left it with no cleanup path at all. `failed`,
  `stopping`, an unconfirmed graceful stop, and errored or missing/corrupt
  status still do not qualify.
- One exception to the saved session, and it isn't a weakening: a worker
  whose first start died before any prompt has no session because no
  conversation ever existed. Cleanup accepts exactly the proof resume
  already trusts for that -- empty receipts, an absent or empty session
  file with nothing unaccounted beside it, and a complete event log with no
  turn in it -- in a stricter form, because this one authorizes a deletion:
  the evidence has to be the worker's own canonical, regular files (a
  symlinked log pointing at `/dev/null` proves "no turn" perfectly), and the
  log has to hold startup records and nothing else, since a damaged log can
  carry the end of a message whose start records are gone. Unknown record
  types refuse too -- because requiring a session file there stranded a clean,
  merged checkout forever in defence of a conversation there was nothing to
  resume. Anything short of that proof still refuses: a receipt, a turn, a
  fork, a rotation, a mismatched header or a pruned log means a conversation
  may exist, and its absence is itself the thing to inspect. The identity
  proof buys nothing else; the tree still has to be clean and its head still
  has to have landed. Retention refuses this worker outright, since pruning
  its log would leave the gap that destroys the proof, and a startup-only
  log has nothing worth reclaiming anyway. Previews name the case, in the
  single-task report (`no_session`) and in `--all`.
- A closed task and complete accepted/rejected request receipts. Ambiguous
  intents, malformed/missing receipt storage and unknown artifacts refuse
  maintenance; reconciliation is never replaced with replay.
- Canonical, regular private artifacts, not symlinks or hard links. The
  configured repository path is the exception: it's the operator's own path
  and may be a symlink to another disk, so cleanup resolves it. The worktree
  removal will act on stays strictly canonical.

Never deleted or rewritten: `worker.json`, `status.json`, `lease`, `parked`,
`requests/`, `sessions/`, external/TUI sessions, inbox archives, or coordinator
acknowledgment evidence. Diagnostics (`stderr.log`, `supervisor.log`) also stay.
The native reservation continues to prevent implicit TUI redispatch.
These are managed-worker safeguards, not a sandbox against arbitrary same-user
processes writing files or manually opening sessions concurrently. Before apply,
stop any independent editor/build/descendant process using this checkout. A
saved supervisor PID reused by another process also conservatively refuses
maintenance; investigate rather than overriding the lease/status checks.

## Event retention and replay gaps

Retention applies only to `events.jsonl`. It keeps **every response, extension
dialog and extension error**, including response types unknown to this version.
Within the remaining budget it keeps the newest whole other records. If the
protected records plus the gap checkpoint cannot fit, the command refuses
without changing anything; increase the budget rather than discard evidence.

The replacement starts with a `quartermaster_retention_gap` JSON record with
cumulative removed-record/byte counts. Retained protected records can precede
the recent tail: a gap does not imply that every old record was removed.
Incomplete/malformed/oversized logs refuse retention for investigation.

The normalized viewer/feed renders a gap even for a first-time reader. Existing
cursors detect the new file identity and explicitly reset replay. Raw `events`
includes the checkpoint, and `output` prints a GAP notice. Saved `history` and
usage remain unchanged. Retention is not pi context compaction and cannot
summarize or erase a saved conversation.

The implementation scans in bounded memory (one protocol record), writes a
private replacement in the same directory, fsyncs it with its gap checkpoint,
renames it atomically, then fsyncs the directory. A crash before rename leaves
the old log and possibly an unused `.retention-*` stage; after rename the new
log contains its own checkpoint. Re-running computes from the current log and
never interprets abandoned stages as authoritative. Stages are preserved for
inspection, not automatically swept. Temporary free space for the replacement
is required. Repeat retention on a log already within budget is a no-op.

This is a bound on the **successfully retained event file**, not a bound on
total worker storage. Sessions, receipts, diagnostics and protected evidence
are intentionally not subject to automatic expiry.

## Worktree removal and interrupted cleanup

Cleanup additionally checks the configured repository, linked-checkout
registration, unlocked state, and clean status including **ignored and
untracked files** and submodules.

**The branch name proves nothing, in either direction.** Workers rename the
local branch to the neutral name they push more often than not, so the
checked-out branch needn't be the one dispatch created, and the merged pull
request is found by the exact head commit
(`repos/{owner}/{repo}/commits/<sha>/pulls`) rather than by any branch name.
A detached head still stays, because then the worktree's own reflog may be the
only place some commit is named. What counts as landed:

- the head itself is in the repository's base or in origin's copy of it. The
  base is resolved per repository the way dispatch resolves it, following
  `origin/HEAD`, because some repositories call it `master`; and a fetch
  moves only origin's copy, so checking the local branch alone made "fetch and
  retry" advice that could not work; or
- a merged pull request has this exact commit as its head, and its merge
  commit is in one of those two refs. A pull request that merely contains the
  commit, or merged at a different head, proves nothing about the commits
  after it, which is what keeps post-merge work.

Cleanup does not fetch or mutate base refs: a merge commit that hasn't arrived
yet is reported as exactly that, with the fetch left to the operator. GitHub
not knowing the commit at all means the head was never pushed there, and the
report says so; other lookup errors fail closed.

Uncommitted tracked changes and untracked files always keep a checkout, and
the refusal names them. Ignored files keep it too, unless every one sits under
known build output -- `node_modules/`, `target/`, `dist/`, `build/`,
`generated-src/`, the usual tool caches, `.terraform/providers/` and
`.wrangler/tmp/`, a deliberately short list. Local state under `.wrangler/` or
`.terraform/` doesn't qualify, and neither do browser snapshots, notes or an
`.env`. The preview names every build-output directory removal will take, and
the recheck before removal compares the ignored count as well as the
directories, so a tree something is still writing to stays.

After verification it durably writes `cleanup.json` with the selected head,
branch, repository and path, rechecks the closed task, worktree status
(including ignored files), head and branch, then calls Git's non-force
`worktree remove`
on that one path and saves completion. Git status uses `--no-optional-locks`
so previews do not refresh the index. **The branch is never deleted.** Sessions
and receipts remain viewable after removal. Git's per-worktree administration,
including its HEAD reflog and worktree-local refs, is removed by Git; this is
not a full archive of detached experiments. Preserve those separately first.

The final status recheck catches files created during a slow merge lookup, but
cannot lock out an unrelated same-user writer during Git removal. In
particular Git itself does not protect ignored files. Do not apply while an
independent writer is using the checkout.

An intent or completed cleanup checkpoint fences `rpc resume`, direct
supervisor startup, and new `rpc fork` preparation from that worker, including
when the checkout is later recreated. No empty session or replacement checkout
is started automatically.

After an interruption, inspect the checkpoint and Git registration first.
Re-running the same cleanup revalidates a still-present checkout; new dirty
files or a changed head refuse removal. If the checkout and its registration
are both gone, the retry records completion without another deletion. If only
the directory is gone but its registration remains, it refuses: it never runs
repository-wide `worktree prune` or guesses away inconsistent metadata.

For a separately authorized rollback, retain the checkpoint as evidence,
restore the recorded branch at the exact recorded path with normal `git
worktree add <recorded-path> <recorded-branch>`, verify `git -C <recorded-path>
rev-parse HEAD` equals the checkpoint's `head`, and verify the unchanged saved
session -- or, for a worker that never had one, that the receipts and event
log still show no conversation -- before explicitly archiving the checkpoint outside the active
`cleanup.json` name (for example `cleanup.restored.json`). Reopen the
task separately if appropriate, then authorize `rpc resume`. Do not remove the
lease or reservation. There is deliberately no force-restore or automatic
resume path.

## Isolated tests

```sh
GOMAXPROCS=2 go test -p 2 . -run 'TestRPCRetention|TestRPCMaintenance|TestRPCCleanup'
GOMAXPROCS=2 go test -race -p 2 . -run 'TestRPC|TestPi'
```

Fixtures use scratch HOME/XDG/state/config/Tasks/session paths, private Git
repositories and stub GitHub/Tasks/Herdr executables. No live worker, real task,
model, credentials, installation, service restart or cleanup is used.
