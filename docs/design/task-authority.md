# The task is the authority: removing the autonomy dial

Status: **accepted** (2026-12-19), implemented in the same change. This
supersedes [autonomy-dial.md](autonomy-dial.md) and the permission parts of
[autonomous-mode.md](autonomous-mode.md); both stay as history. The
deterministic checks those designs built — review, verification, plan gates,
locks — are not part of the dial and do not change here.

## Why

The dial got in the way more than it helped. A 0–9 level, an impact class
for every step, leases, budgets, per-rule caps and a human-approval floor
were a permission system that mostly re-asked questions the task text had
already answered, and it did so in numbers nobody could hold in their head.
Current models read intent well. Telling an agent plainly what to do, and
where to stop, works better than asking it to classify each step first.

So the dial goes entirely. There is no level, no class check, no lease, no
budget, and no `quartermaster autonomy` command. What replaces it is three
things, in this order:

1. **The task text.** What the operator wrote in the task, and what they say
   to the worker, is the authority. Briefs tell workers to do the whole
   task, not to ask permission for steps the task implies, and to settle
   ambiguity themselves unless it is a question of taste or the evidence
   genuinely conflicts.
2. **A repository profile**, for work nobody authored by hand. Intake,
   schedules, children and discovered tasks still need standing guidance,
   and a paragraph of prose in the brief carries it better than a schema.
3. **Stop lines**, in plain words, that park work for the operator whatever
   the profile says.

An explicit instruction in a task beats the profile in either direction. "Open
the PR and stop" in a permissive repo means stop; "merge and deploy this" in a
careful one means merge and deploy. The stop lines are the one thing a task
cannot wave away by implication — they need the operator's explicit word on
that step, which is exactly what parking asks for.

## Repository profiles

`[profiles]` in `config.toml` holds prose, not switches:

```toml
[profiles]
default = """
Be careful here. Do the work in your worktree, get it reviewed, open the
pull request, and stop there. Do not merge, deploy, install, or post
messages as the operator.
"""

[profiles.own]
repos = ["my-tool", "my-service"]
text = """
Finish the job. Merge your pull request once the required review and
checks pass, then deploy or install it and verify the result live.
"""
```

The keys in `repos` are the `[repos]` keys a task selects with `repo:<key>`,
or the default repo's directory name for tasks with no label. A repo nobody
listed — including a `repo:` label that names nothing configured — gets
`default`, and the built-in default, when the config says nothing at all, is
the careful paragraph above. That direction matters: a new repo inherits
care without anyone remembering to add it, and permissiveness is always
something the operator wrote down.

Quartermaster never parses the prose. There is no machine check that a merge
matches the profile, because a check like that is the dial again in a
different coat. The paragraph rides in the worker's brief (every role), in
the coordinator's context, and `quartermaster profile` prints what a task or
repo resolves to, so the operator can see the guidance without dispatching
anything. `quartermaster brief` prints the whole brief it lands in, for a
task or a hypothetical one in a named repo and role, rendered by the same
function dispatch uses. Validation covers only the shape: known repo keys, one profile per
repo, non-empty text.

Grouping repos under one paragraph is deliberate. A set of repos that share
guidance is one block the operator can read, change, or delete in one move,
instead of the same sentences copied under a dozen keys where they would
drift.

## Stop lines

Every brief carries the same short list. A worker parks at `needs_me` before:

- a production delete, or a stateful replace anywhere;
- reading or writing a secret;
- spending money the task did not already authorize;
- a message to people outside the team;
- anything irreversible, or anything whose impact the worker cannot place.

A stop-line question is marked so the machinery can treat it as one: it
starts with `CRITICAL:` and carries a `STOP: <which line>` line beside its
recommendation. That marker is what the deterministic parts read. A question
with a stop line always pushes a notification at once, only the operator
answers it, and a decision deadline never takes its recommendation.

The marker is the worker's word, so the deadline does not rely on it alone.
Before a deadline auto-answers anything, the question also has to pass a
conservative text screen for the same lines — production deletes and
stateful replaces, secrets, money, outside messages, irreversible steps,
force-pushing a shared branch, classifier denials, loosening agent settings.
A screen hit does not block work; it only means the question waits for a
person and pushes instead of batching. Failing closed there costs a
notification. Failing open would cost the thing the stop lines exist for.

Approval prompts get the same treatment where a command is visible. Anyone
other than the operator may answer a routine prompt, but a classifier denial
(a countdown), a standing-permission option ("don't ask again", a mode
switch), and a prompt releasing a destructive infrastructure command —
`kubectl delete`, a destroy, a cloud delete, and the like — stay with the
operator. Choosing the plain refusing option is always allowed; declining once is
not a grant, though a standing refusal still changes policy and stays with
the operator.

## What does not change

These checks were never about permission, so they stay exactly as they are:

- the `review:required` loop, its rounds and its head-SHA binding;
- the close verifier, including attested close when a criterion cannot be
  checked mechanically;
- `gate plan` before an infrastructure apply: any delete, replace, unknown
  operation, or plan that differs from `--expect` fails, whatever the
  profile says. The target patterns move from `[autonomy]` to `[targets]`
  (`prod`, `dev`) because they only ever named what a target is;
- resource locks, ownership, and worktree isolation;
- merge readiness: an independent current-head approval or the
  `self_merge_repos` conditions (the operator's own PR, no required review
  on the base, passing checks with none failing), resolved threads, no
  changes requested, required checks green, `--match-head-commit`;
- execution plans and the shims. A plan check approves a routine merge or an
  additive apply whose preview passes the gate; an opaque step, a missing
  or unparseable preview, or a preview with deletes stops for the operator,
  and the executor re-checks before every step;
- autoresearch spend bounds. A campaign still needs a stated bound, because
  money is a stop line and the bound is the task authorizing it;
- passkey policy for the desk, with stop-line and `CRITICAL:` decisions,
  merges, and closes as the high kinds;
- circuit breakers and failure backoff. A task that repeats the same step or
  keeps failing checks trips its breaker, and automated steps on it pause
  until the operator resets it with `quartermaster breaker reset <task>`.
  That is about loops, not permission, and it is the one automated refusal
  left in the step path. Intake backoff, CI rerun bounds, stall retry and
  schedule failure handling are untouched.

Intake rules and schedules are the operator's authorization by themselves.
Writing a rule that starts a class of tasks, or a schedule that runs a
mission, is the decision; dispatch no longer re-checks it against a number.
The guards that remain are the eligibility ones — acceptance criteria,
blockers, snoozes, locks, capacity, backoff — plus the breaker.

Decision batching keeps its shape with a simpler rule: `CRITICAL:`, stop-line
and `RUN:` items push at once, routine questions wait for the batch. There is
no class ceiling to configure. The 24-hour deadline takes a routine
question's recommendation only when the question is structured, recommends
an option, carries no stop line, passes the screen above, needs no passkey,
and its task's breaker has not tripped.

`AUTO:` notes stay for significant steps — a merge, an apply, a decision
taken on the operator's behalf, an attested close — because they are the
audit trail the digest and journal read. Nothing requires one before routine
work, and the note no longer carries a level and class: `AUTO: [worker]
merged … — <evidence>`. Old notes keep their old tags and still parse.

Workers no longer launch with permission-bypass arguments under any
condition; that was a level-9 lease feature. An operator who wants bypass
for an agent kind can say so in that agent's own args, where it is visible.
The ticker still relaunches a ready worker it finds running with bypass args,
which tidies up anyone started before this change.

## Who each surface is for

The dial leaked into every surface — `L4` on board rows, `C7` on questions,
lease countdowns in the health line, a ladder in the desk. Removing it is a
good moment to say plainly who reads what, because a lot of what
Quartermaster exposes should stay internal unless someone asks for it in a
machine format. A task list that limits noise is the model: state in plain
words, detail on request.

- **Human surfaces** — the board, the digest, notifications, the desk, and
  default CLI output — show what is happening, what needs the operator, and
  outcomes. No levels, no classes, no label soup, and no internal ids unless
  the operator needs one to act. A question that stops at a stop line says
  so in words ("needs you: production delete"), not as a number.
- **Agent surfaces** — briefs, the coordinator and desk guides, context —
  keep what an agent needs to work: the profile, the stop lines, hashes to
  answer against, commands to run. They are not written for people and do
  not need to be terse in the same way, but they also do not carry numbers
  that no longer mean anything.
- **Machine surfaces** — `--json`, the journal, logs, the store — keep full
  fidelity. Nothing is lost by not showing it by default; this is where the
  detail belongs, and where anyone building on Quartermaster should read it.

Two surfaces genuinely serve both people and agents today, and this change
picks deliberately rather than splitting them. `quartermaster context` is
read by the coordinator every turn and occasionally by the operator; it
stays an agent surface, because trimming it for people would cost the
coordinator information it acts on. Task notes are written by agents for
agents, with the operator reading them when something needs attention; they
keep their structured markers (`QUESTION:`, `STOP:`, `AUTO:`), and the human
surfaces render plain words from those markers instead of showing them raw.

What this change implements, beyond deleting the dial's own displays: board
rows, the queue and question views, digest step lines, decision batch
notifications, intake and schedule output, plan and gate output, card
listings, and the desk all drop levels and classes and say the state in
words. The desk's autonomy menu and endpoint go entirely, as do the board's
level keys (digits still answer a visible question).

Left as follow-up, because they are a UI project of their own and not a
consequence of this removal:

- a general pass over the board and desk for label soup and internal ids
  that the dial never touched — role, host and intake labels on rows,
  hashes in default views;
- default CLI output that still prints journal-style detail (`job`, `rpc`,
  `store` status lines), where `--json` already carries the same facts;
- digest length. Step lines are plain now, but how much a digest should say
  about routine work is worth its own decision.

## Old configuration and old state

Real removal, not a shim, with clear errors where a silent ignore would
mislead:

- `[autonomy]` (including `[autonomy.budget]`), `[gates]`, schedule
  `autonomy` and `allow_actions`, intake rule `level`, `[decisions]
  batch_max_class`, `[ci_rerun] min_level`, login `class` all fail config load with a message
  naming the replacement. A config that still says `level = 4` on a rule is
  a config whose author thinks a cap exists, and loading it quietly would
  be the worst outcome.
- `autonomy:N`, `autonomous`, `supervised` and `gate:strict` labels on tasks
  are ignored deliberately. Closed history carries them, and a few open
  tasks may too; they mean nothing now, nothing writes them, and nothing
  displays them as state. Rewriting history to remove them would lose what
  actually happened.
- `CLASS:` lines in old questions and `AUTO: [worker L7 C4]` notes still
  parse for history and for questions already open at upgrade time. A legacy
  class of 8 or 9 reads as a stop line, so a question parked under the dial
  does not become routine because the dial left. New questions do not carry
  a class, and question cards take `stop` and `stop_reason` instead (an old
  card's class of 8 or 9 reads the same way).
- Machine records keep their fields. Journal, job, plan and decision records
  have a class (and sometimes a level) column; new records write `-1` there
  rather than migrating every store and reader for a field that is simply
  no longer produced. `--class` flags go away, since asking for one is the
  ritual this change removes.
- Circuit breakers stay in the store's autonomy record (Postgres, or
  `autonomy.json` in file mode), which now holds breakers alone, so a
  breaker tripped before the upgrade survives it. The table and file names
  are storage compatibility, not a surface anyone reads. Leases, the global
  level and the stop file are not carried over; there is nothing for them
  to mean.

There is no global off switch in the new model, and that is worth naming.
`autonomy off` capped every task at 2. The replacements are the ones that
match the actual intent: stop the ticker to stop automation, hold or snooze
a task to stop that task, and edit a profile to change standing guidance. If
a single "nothing runs without me" switch turns out to be wanted, it should
come back as that — one switch, plainly named — not as a level.

## What this trades away

The dial could express "this one task may merge but not deploy" as a number,
and it checked that mechanically for the commands Quartermaster owns. Now
that instruction lives in the task text, and the worker is trusted to read
it. For commands Quartermaster does not own the dial was always advisory —
workers hold their own credentials — so the real loss is narrower than it
looks: a mechanical refusal on dispatch, close, resolve, steer and similar
housekeeping, which the breaker and the eligibility guards still cover for
the failure cases.

What is gained is that guidance says what it means. A profile can say "post
the report, but don't message people directly" or "deploy to the preview
environment freely, production only when the task says so" — distinctions
the ladder flattened into the same class. The operator writes the sentence
they would have said out loud, and the agent reads it.
