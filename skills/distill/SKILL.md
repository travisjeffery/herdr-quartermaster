---
name: distill
description: Distill recurring friction from quartermaster's own records into proposed improvements. Use for a scheduled distill run, or when the operator asks to "distill", run a post-mortem, or look for what keeps going wrong - read the journal, review loops, verifier results, friction reports and closed-task lessons yourself, then propose follow-up tasks or a note. Never applies anything.
---

# Distill

A distill run reads what quartermaster recorded over a window (default the
last 7 days), finds what keeps going wrong, and proposes fixes. You judge the
evidence; nothing in quartermaster scores it for you. The run is read-only
except for the tasks and notes it proposes, and it never changes the
operator's config, rules or memories itself.

`<task>` below is the task you are running under (a scheduled distill task,
or the one the operator named). The reads below need the PostgreSQL store
(`quartermaster query`); if it is unavailable, say so in the note and work
from `quartermaster friction list`, `quartermaster report` and
`quartermaster show`.

## 1. Read the evidence

All reads are read-only. `quartermaster query` runs one bounded SQL query
against the secret-safe `qm_views.*` views (`quartermaster query --views`
lists them and their columns; `--json` for machine output, `--limit` up to
1000). Narrow every query to the window.

- Journal - circuit-breaker trips, repeated check refusals, stall retries,
  review escalations, schedule errors, verifier infrastructure failures:
  ```
  quartermaster query "select kind, count(*) from qm_views.journal_v where at > now() - interval '7 days' group by 1 order by 2 desc"
  quartermaster query "select at, task_id, kind, action, class, text_redacted from qm_views.journal_v where at > now() - interval '7 days' and kind in ('breaker','stall_retry','verify_infra','verify_unverifiable','schedule','review') order by at desc" --limit 500
  ```
- Refusal bursts - a refused check is a `check` record with `pass` false.
  This lists each task refused for the same action three times within
  15 minutes (it also groups by the legacy `class` column, so refusals
  recorded before the dial left do not merge unlike steps; new records
  all write -1) (`bursts` counts such runs of three, `tightest` is the
  shortest time three took):
  ```
  quartermaster query "select task_id, action, class, count(*) as bursts, min(span) as tightest from (select task_id, action, class, at - lag(at, 2) over (partition by task_id, action, class order by at) as span from qm_views.journal_v where at > now() - interval '7 days' and kind = 'check' and not pass) r where span <= interval '15 minutes' group by 1, 2, 3 order by 4 desc"
  ```
- Review loops - rounds that came back `cannot_merge`, loops that hit their
  round cap or escalated:
  ```
  quartermaster query "select task_id, round, verdict, finding_count, reviewer_role from qm_views.review_rounds_v where requested_at > now() - interval '7 days' and verdict = 'cannot_merge'"
  quartermaster query "select task_id, state, current_round, max_rounds, escalated_at from qm_views.review_loops_v where updated_at > now() - interval '7 days' and escalated_at is not null"
  quartermaster review status <task> --json    # the findings of one loop
  ```
- Verifier results - `VERIFY: fail` and `VERIFY: unverifiable` notes, with
  the criteria and any `policy-blocked` command they name. Window these by
  when the note was written (`created_at`), never by when the task closed:
  a failure from weeks ago on a task closed today is not this window's
  evidence, and a bulk administrative close makes that mistake easy.
  ```
  quartermaster query "select task_id, created_at, body_redacted from qm_views.task_notes_v where created_at > now() - interval '7 days' and (body_redacted like 'VERIFY: fail%' or body_redacted like 'VERIFY: unverifiable%')" --limit 500
  ```
- Friction reports workers filed (`quartermaster friction`):
  `quartermaster friction list --since 7d --limit 0 --json`
- Lessons - `Remember:` and `LESSON:` notes on tasks closed in the window.
  This is the one read windowed by close time, since a lesson is ripe when
  its task finishes, so check `created_at` before keeping one: when many
  tasks closed at once for housekeeping rather than because they finished,
  their old lessons are not new either, and only notes from the window
  count.
  ```
  quartermaster query "select n.task_id, n.created_at, t.closed_at, n.body_redacted from qm_views.task_notes_v n join qm_views.tasks_v t on t.id = n.task_id where t.closed_at > now() - interval '7 days' and (n.body_redacted ilike 'remember:%' or n.body_redacted ilike 'lesson:%')"
  ```
- Context as needed: `quartermaster show <task>`, `quartermaster report --since 7d`.

## 2. Judge

Keep a pattern only when it is worth someone's time:

- It recurs across at least two distinct tasks, or it is one concrete event
  that already stands for a loop (a breaker trip, an escalated review loop, a
  stated lesson).
- It is not a stop line or a circuit breaker working as designed:
  refusals spread across tasks are expected, not defects. A single task
  refused for the same action three or more times within about 15 minutes
  is a loop. The same refusal repeated over hours, once per wake (a new PR
  head, an operator answer, another actor), is the breaker pausing work as
  designed; read the task's notes before calling it a loop.
- It is not the review loop working as designed: a `cannot_merge` finding
  that a later round fixed is not a lesson. Keep a review pattern only when
  the same kind of defect recurs across distinct tasks, or a loop escalated
  or hit its round cap.
- It is not damaged evidence: `[redacted]` in a record is text redaction
  removed, not content. Read the source (`quartermaster review status
  <task> --json`, the merged code) or drop it; never copy it into a
  proposal.
- It is not housekeeping (acknowledged or archived inbox items) or a one-off
  environment blip that has not come back.
- It is not already known: check open tasks
  (`quartermaster task search "<keywords>"`), stored memories
  (`quartermaster memory list --json`), and the previous distill run's note
  (`quartermaster task search "distill" --all`).

Read the underlying records before you trust a count; cite task IDs and
times for every pattern you keep.

## 3. Propose (never apply)

- A harness, tooling or process fix: one follow-up task per pattern:
  ```
  quartermaster task create "<imperative title>" -t task -p 3 -d "<what recurs, evidence: task IDs and times>

  ## Acceptance
  - <checkable outcome>
  - <checkable outcome>"
  ```
  Do not dispatch it; it waits to be selected.
- A lesson worth keeping: propose the exact
  `quartermaster memory set <key> "<value>"` in the note. Do not run it.
  Propose one memory per lesson, not one per finding, and keep it whole:
  no truncated text, file line numbers or one-PR details. Run
  `quartermaster memory search <words>` first; when a stored memory already
  says it, drop the proposal, or propose an update to that memory's key if
  its text is wrong or incomplete. A new key must be unused
  (`quartermaster memory get <key>` finds nothing) and distinct from every
  other key in the note, since `memory set` overwrites.
- A config change - a read-only command the verifier keeps blocking
  (`[verifier] allow_commands`), a coordinator rule, operator instructions:
  never edit the operator's config, rules or instruction files. Write the
  exact edit in the note: the file (`~/.config/quartermaster/config.toml` or
  the instructions file), the table and key, and the line to add or remove,
  with the evidence. Propose a verifier command only when it is plainly
  read-only (no shell, interpreter, mutating verb, secret read or network
  call).

## 4. Record

Leave one note on `<task>`:

```
quartermaster task note <task> "DISTILL: <window>; <n> patterns kept, <m> dropped
- Tasks created: <id> <title> (evidence)
- Proposed for the operator: <memory set / config edit, verbatim, with evidence>
- Dropped: <pattern> - <why>"
```

If the note proposes anything for the operator (a memory, a config, rule or
instruction edit), do not close `<task>`: ask with a structured question so
it reaches the desk, then stop:

```
quartermaster task note <task> "QUESTION: Apply the distill proposals in the DISTILL: note? Recommendation: <n> - <why>
OPTIONS:
1. I will make the edits as written
2. Drop them
CRITICAL: these edits are the operator's to make
STOP: editing the operator's config, rules or instructions"
quartermaster task update <task> --status needs_me
```

Otherwise finish the task as its own brief says.
