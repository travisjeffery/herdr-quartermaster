---
name: council
description: Run a planning council on a task. Use when the operator asks to "council" a question, design, or plan - two or three read-only seats on different models answer the same question in isolation, then a blind chair fact-checks and merges their plans into one decision and a file-disjoint task split.
---

# Council

A council gets independent plans from 2-3 read-only seats, then a chair that
sees them only as Plan A/B/C. You (the coordinator) run it with ordinary task
and dispatch commands; nothing in quartermaster tracks council state.

The desk never dispatches. From the desk, hand the whole council to the
coordinator: `quartermaster desk ask "council: <question>" [--task <target>]`.

## 1. Frame

- Target task: the task the question belongs to (`quartermaster task show <target>`).
  Create one first if there is none.
- Question: one self-contained brief - goal, constraints, repo(s), what a
  good answer contains. Every seat gets this exact text.
- Seats: the roles the operator named for this council; otherwise follow any
  council seat preference in the operator's coordinator rules (your guide's
  Rules list and the operator preferences block): its order, how many seats,
  and which seat chairs; otherwise the `council-*` roles in
  `quartermaster roles --json`; otherwise 2-3 read-only roles
  (`worktree: false` and `edit,write` in `exclude_tools`). Prefer different
  `model` values.
- Chair: the operator's choice, else what the seat preference says (often
  the next available seat), else a read-only role that is not a seat
  (`investigator`).
- Quota: before dispatching, run `quartermaster router status --json` and map
  each candidate role's `model` (`quartermaster roles --json`) to a quota
  provider name: the mapping the rule gives, else the router's own -
  `antigravity/...` to `antigravity`, `anthropic/...` to `claude`,
  `openai/...` and `openai-*/...` to `openai`, anything else to the part
  before the first `/`. Skip a role whose provider has
  `"available": false` (a fresh reading at or below its switch threshold) and
  take the next one in order. A provider with no reading counts as
  available.

## 2. Fan out (no cross-talk)

For each seat role (seat and chair tasks are not children of the target, so
they never hold its merge or close; `quartermaster task search "Council seat (<target>)"`
finds them):

```
quartermaster task create "Council seat (<target>): <short question>" \
  -d "<question>

Answer alone: do not read sibling tasks or other seats' notes. Read the live
repo and cite paths. Finish with one note: PLAN: approach, steps, files
touched, risks, open questions.

## Acceptance
- A PLAN: note answers the question with file citations"
quartermaster dispatch <seat-task> --role <seat-role>
```

Each dispatch follows the dial: run
`quartermaster autonomy check <seat-task> --action dispatch` first and, if it
fails, ask the operator as for any dispatch. Never tell one seat about
another.

## 3. Collect

Wait for each seat's finished/idle inbox item, then read its `PLAN:` note
with `quartermaster task show <seat-task>`. A seat that fails or stalls: close
it, note it on the target, and go on with at least two plans. A seat whose
dispatch or first turn fails on quota or rate limits: close it
(`quartermaster close <seat-task> --reason "quota: <provider>"`), dispatch
the same question to the next seat in the preference order, and note the
swap on the target.

## 4. Chair (blind)

Strip model, role, and seat names from each plan, shuffle them, and label
them Plan A, Plan B, Plan C. Keep the label-to-seat map to yourself.

```
quartermaster task create "Council chair (<target>): <short question>" \
  -d "<question>

Plan A:
<plan>

Plan B:
<plan>

Fact-check every claim in each plan against the live repo before weighing it.
Finish with one note in exactly this format:
CHAIR:
### Comparison   - where the plans agree, differ, and which claims were wrong
### Decision     - the chosen approach and why
### Attribution  - table: element | Plan A/B/C | verified (yes/no)
### Split        - child tasks, each: title, files it may edit (no file in
                   two tasks), 2-4 checkable acceptance bullets, dependencies

## Acceptance
- A CHAIR: note has Comparison, Decision, Attribution and Split"
quartermaster dispatch <chair-task> --role <chair-role>
```

## 5. Record

- Note the synthesis on the target, naming which models sat and any seat
  skipped or swapped for quota:
  `quartermaster task note <target> "COUNCIL: <decision>; seats <role/model per Plan label>; chair <chair-task>"`
  followed by the chair's Comparison, Decision, Attribution (with the labels
  mapped back to seats), and Split.
- Create the Split's child tasks (`quartermaster task create ... --parent <target>`
  with `## Boundaries` and `## Acceptance`, `quartermaster task dep add` for
  ordering) only when `quartermaster autonomy check <target> --class 3` passes.
  Otherwise put the split in the note and ask the operator.
- Close the seat and chair tasks:
  `quartermaster close <task> --reason "council plan recorded on <target>"`.
- Do not dispatch the child tasks as part of the council; they follow the
  normal dial.
