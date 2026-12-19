# Distill

Distillation looks at what quartermaster recorded over a window, finds what
keeps going wrong, and proposes fixes. It is a baked skill,
[`skills/distill/SKILL.md`](../skills/distill/SKILL.md), not code: an agent
reads the evidence itself and judges it. The skill ships in the binary and is
written to `<state>/skills/distill/SKILL.md` wherever the coordinator or a
worker starts, beside the council skill.

## Running it

- **On a schedule:** point a `[schedules.<name>]` description at the skill
  (see the example in [schedules.md](schedules.md)) and dispatch it to a
  read-only role such as `investigator`.
- **On request:** ask the coordinator (from the desk, through
  `quartermaster desk ask`) to "distill" or run a post-mortem. The coordinator
  guide sends it to an `investigator` task that follows the skill.

## What the agent reads

Everything goes through existing read-only commands:

| Evidence | Read with |
|---|---|
| Journal: breaker trips, check refusals, stall retries, review escalations, schedule errors, verifier infrastructure failures | `quartermaster query` on `qm_views.journal_v` |
| Review loops: `cannot_merge` rounds, escalated or capped loops | `quartermaster query` on `qm_views.review_rounds_v` and `qm_views.review_loops_v`; `quartermaster review status <task> --json` |
| Verifier results: `VERIFY: fail` / `VERIFY: unverifiable` notes and the commands policy blocked | `quartermaster query` on `qm_views.task_notes_v` |
| Friction workers reported | `quartermaster friction list --since 7d --limit 0 --json` |
| `Remember:` / `LESSON:` notes on recently closed tasks | `quartermaster query` joining `qm_views.task_notes_v` and `qm_views.tasks_v` |

`quartermaster query --views` lists every view and its columns.

## What it keeps

The skill keeps a pattern only when it recurs across distinct tasks or is
one event that already stands for a loop (a breaker trip, an escalated review
loop, a stated lesson), and drops what is already known. Three rules keep the
common noise out:

- **Refusals** are a loop only when one task is refused for the same action
  and class three times within 15 minutes. The same refusal once per wake,
  hours apart, is the autonomy dial stopping as designed.
- **Verifier failures** are windowed by when the `VERIFY:` note was written,
  not by when the task closed, so an old failure on a task closed today
  stays out of a 7-day run.
- **Review findings** fixed in a later round are not lessons. A lesson is
  proposed once, whole, under a key no stored memory or other proposal
  uses, after `quartermaster memory search` finds nothing that already says
  it. Text redaction removed (`[redacted]`) is never copied into a proposal.

`internal/store/postgres/distill_skill_test.go` runs every query in the
skill against the read-only views and checks both windows.

## What it may do

The run never applies anything:

- **Harness or process fixes** become ordinary follow-up tasks with
  `## Acceptance`, created only when `quartermaster autonomy check <task>
  --class 3` passes (otherwise they are listed in the note). It does not
  dispatch them.
- **Lessons** are proposed as an exact `quartermaster memory set` command in
  the note.
- **Config changes** (a read-only command for `[verifier] allow_commands`, a
  coordinator rule, operator instructions) are never made by the agent. The
  note gives the exact file, table, key and line to change, with the
  evidence, and the operator makes the edit.

Each run ends with one `DISTILL:` note on its task listing what it created,
what it proposes to the operator, and what it dropped and why. When it
proposes anything for the operator, the task stops at `needs_me` with a
question pointing at the note, so the proposal reaches the desk instead of
sitting on a closed task.

The reads use `quartermaster query`, so they need the PostgreSQL store.

## Upgrading from `quartermaster distill`

The `quartermaster distill` command, its regex signal extractors, the
proposal queue, the digest section and the `/desk/distill` review pages are
gone.

- `[distill]` in `config.toml` still loads. Its keys (`enabled`,
  `window_days`, `min_occurrences`, `decisions`) are ignored.
- Old proposals stay in the store, untouched, and are still readable through
  `quartermaster query` on `qm_views.distill_proposals_v`. Old `distill`
  journal records still read.
- Coordinator rules and operator instructions are no longer edited through a
  proposal: agents propose the exact edit and the operator makes it.
