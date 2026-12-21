# Verification carries the weight: observed evidence, weak criteria, second opinions

Status: **accepted** (2026-12-19). Slices 1 (observed evidence) and 2 (weak
criteria) are implemented; slices 3–4 are below, in the order to build them.
Builds on [task-authority.md](task-authority.md); the verifier itself is
described in [docs/verifier.md](../verifier.md).

## Why

With the autonomy dial gone, nothing checks a worker's steps against a
number. The task text is the authority, and what protects the operator is
whether the work did what the task said. That is the close verifier's job:
an independent, read-only agent in a fresh context, with the task's
`## Acceptance` criteria and none of the worker's notes, that has to pass
every criterion before a task closes. The verifier was built to be a gate
beside the dial. Now it does most of the protecting, so it needs to be good
enough for that.

The journal shows where it falls short. Over the 30 days to 2026-12-19 it
recorded 550 passes, 287 failed rounds, 9 unverifiable runs and 6
infrastructure failures. Most passes come from the primary backend, `pi`,
which can only read files. Three things go wrong:

1. **A pass on someone's account of the work.** A criterion about something
   running gets passed from a record of it rather than the thing itself. On
   2026-12-17 `t-sf1cw.2` passed "after restart the background coordinator
   reports the pi-rpc backend and is alive" by quoting `quartermaster
   coordinator status` and `herdr agent list` output, which a verifier with
   no shell can only have read from the worker's transcript. Reviewer tasks
   pass "verdict recorded" by citing lines in the reviewer's own
   `rpc/<task>/events.jsonl`. The prompt already leaves out the worker's
   notes, but the transcript is the same claim in a different file.
2. **Criteria that can't mean anything.** A pass is only as good as the
   criteria it checked. "Exact commit inspected against the description",
   which the review loop writes on every reviewer task, can only be proven
   from the reviewer's own account. Today the verifier has no way to say a
   criterion is the problem; all it can do is pass or fail it.
3. **One look at consequential work.** A single model's pass closes a
   production rollout the same way it closes a docs fix.

## What does not change

These work, and every slice keeps them:

- every close not made by the operator runs the verifier; the operator's
  own close skips it;
- a verdict on the evidence or an unverifiable close, and only a fail spends a
  round toward `max_rounds`, after which the task goes to the operator;
- a fresh context: the verifier sees the task, the criteria and evidence
  pointers (PR and Actions run URLs, `RAN:` results), never the worker's
  notes or close reason;
- the coverage rules: every supplied criterion reported once, in order,
  with its exact text, and a pass with anything else rejected at the
  boundary;
- the fallback chain, the read-only boundaries, `[verifier.env]`, and a pass
  reused within the hour only under the same chain context;
- attested close: an unverifiable run with `on_unverifiable = "coordinator"`
  goes to the coordinator, which checks the blocked criteria itself and
  closes with `--attest`.

## Slice 1: a pass needs observed evidence

### Two questions for every criterion

The verifier now reports two more fields for each criterion.

**What the criterion is about** (`kind`):

- `live`: the current state of something running, or of something another
  system holds. That covers a process or service, an installed binary, a
  deployment, a cloud or cluster resource, an endpoint, a pull request, CI
  run or issue on the forge, a task or review record in Quartermaster's
  store, and an issue in an external tracker.
- `file`: the contents of files the verifier can read, such as code, tests,
  docs, configuration, or a report at a named path.

**Where the evidence came from** (`source`):

- `observed`: the verifier saw the thing the criterion is about, in its
  system of record, during this run. It read the file at its real path
  (including `/proc/<pid>/…` and an installed binary), ran a read-only
  command against the system, or fetched the page. Reading code and
  reasoning about what it does counts as observing the code.
- `reported`: the verifier saw someone's account of it, such as a worker's
  transcript or events log, a capture or report of command output, a note, a
  PR or commit description, or a test log the worker produced. Detail
  doesn't change this; a perfect transcript is still a report.
- `inferred`: the verifier reasoned about running state from code or
  configuration without observing the running thing ("the code at HEAD does
  X, so the installed binary does X").

### The rule

A criterion passes only on observed evidence. A passing criterion whose
source is `reported` or `inferred` is counted as **policy-blocked**, with
`blocked_by` saying it was not observed. The verifier is told to report it
that way itself and to name the observation it would need. Quartermaster
enforces the rule anyway, so a verifier that passes a criterion and labels
its own evidence as a report doesn't get the pass.

Policy-blocked is the right outcome, not fail. The work may well be fine;
this verifier just couldn't see it. A fail would spend the worker's round on
something the worker can't fix. Policy-blocked feeds the path that already
exists for "couldn't check":

1. the next backend in the `[verifier] fallback` chain runs. In this
   installation that is `claude` in `live-readonly` mode, which can run
   `gh`, `kubectl`, `aws … describe-*`, `quartermaster task show` and the
   rest of its allowlist;
2. if no backend can observe it, the run is unverifiable, and with
   `on_unverifiable = "coordinator"` the coordinator checks the blocked
   criteria itself and closes on attestation (otherwise the operator does).

`file` criteria are unaffected in practice. Reading the file is observing
it, so filesystem-only verification stays right for work that is about
files. The rule only changes outcomes when a pass rested on a report or an
inference, and those are exactly the passes that shouldn't count.

### What counts as observed, by kind of task

| Kind of task | Observed (counts) | Reported or inferred (doesn't) |
|---|---|---|
| Code change | The commit on the default branch (`git log origin/<base>`), the PR's state on the forge (`gh pr view`), the CI run's conclusion (`gh run view`), and the file as it reads at the default branch | The work branch or worktree, the PR body, the worker's test output |
| Local install (an `own` repo) | The installed binary's embedded revision, the running process's `/proc/<pid>/exe` and `cmdline`, a unit or process started after the install, and a read-only command the verifier runs itself | "Installed" in a note, a build log, the worker's smoke-test output |
| Deploy to a cluster or cloud | `kubectl get`/`describe` (image, ready replicas), cloud `describe-*`, `deployer get`, an HTTP GET of the endpoint, a metrics or log query, the deploy run's conclusion | A merged PR on its own, a preview or plan, `kubectl` output pasted into a report |
| Configuration on this machine | The file at its real path; for "takes effect", the process started after the change, or a read-only command showing the new value | A backup diff or before/after capture the worker wrote |
| Records in other systems | The record read from its own system: `quartermaster task show <other>`, a `REVIEW VERDICT` note on the target, `gh issue view`, `linear issue view` | The worker's notes on the task being closed, transcript lines saying it was posted |
| Docs, designs, reports | The file at the default branch or at its named path | A summary of the file |
| Reviews | The verdict as Quartermaster recorded it on the target task, and the PR's review state | The reviewer's transcript |

A record the criterion is *about* is observed when read from its system: "a
`RESULT:` note gives the report path" is checked by reading that note in
the store. A record *describing* the thing the criterion is about is a
report.

Where each backend stands: `pi` observes files and `/proc`, but not the
forge, the store or a cluster. `claude` and `agy` in `live-readonly` mode
observe through their allowlists. A live criterion `pi` can't observe falls
to the next backend, as a policy block does today.

### What a person sees

Close output gives one line per criterion, tagged `[live]` or `[file]`, so
a person sees what was checked against running state and what came back:

```
backend-x: verifier passed (claude):
  ✓ [live] The ticker runs the installed build — /proc/91530/exe is …/bin/quartermaster, vcs.revision=7fe63e8
  ✓ [file] docs/design/verification.md names the slices — read at origin/main: "## Slice 1 …"
```

A criterion that was passed on a report reads `✗ [policy-blocked: not
observed (reported evidence)] [live] …` wherever it appears. Passing
evidence is shortened in this view. `quartermaster close --json` prints
the whole verdict (each criterion's kind, source, status, evidence and
`blocked_by`, every backend attempted and why each was passed over, the
round), and the journal and `VERIFY:` note keep the full text as before.

### Measured, then tightened

The fields are optional in the verdict. A verifier that leaves `source`
out (a custom `command`, or a model that skips it) is judged as before.
That keeps every existing verdict valid and every existing test passing,
but it means the rule only holds as far as the built-in backends fill the
field in. The journal shows how far that is: a criterion line without a
`[live]` or `[file]` tag is one the verifier didn't classify. Slice 4 makes
a missing `source` count as not observed for built-in backends, once the
journal shows they reliably fill it in.

## Slice 2: weak criteria

### What weak looks like

Criteria are weak when passing all of them would not show that the task's
goal is met. The common shapes:

1. **Self-attesting.** Only the worker's own account could prove it:
   "verified manually", "worker confirmed", "evidence noted", "exact commit
   inspected".
2. **Vacuous.** It holds whether or not the work happened: "no
   regressions", "tests pass" without naming a test of the change, "code
   compiles" on a docs task.
3. **Unbounded.** There is no observable threshold: "works well", "is
   faster", "handles edge cases".
4. **Short of the outcome.** It names an intermediate step where the task
   asks for the result, like "PR opened" on a task that says ship it, or
   "plan reviewed" on one that says apply.
5. **Off-target.** Every criterion could pass while the goal in the
   description is unmet.

Hard to check is not weak: a criterion the verifier can't reach is
unverifiable, and the attested close handles it. Narrow is not weak either,
when the narrow thing is the goal.

The judgment is about the set. One weak criterion beside strong ones that
cover the goal is flagged in the output and does not block.

### What happens

- The verdict gains `"criteria_weak": {"why": "…", "suggest": ["…"]}` for
  the set, and `"weak": "<why>"` on each weak criterion.
- A fifth outcome, **weak**: no close, and no round spent, because the work
  isn't what's wrong. It is journaled as `verify_weak` and noted as
  `VERIFY: weak criteria [verifier]` with why and the suggested criteria.
- Precedence: an evidence fail beats weak (the round is spent and weakness
  is reported alongside); weak beats unverifiable and pass.
- The task goes back to whoever owns its text. A worker may **add**
  criteria under `## Acceptance`, because adding can only raise the bar and
  the verifier judges the new set again. A worker never removes or rewords
  a criterion the operator wrote. If the fix needs that, or the goal itself
  is unclear, the task goes to `needs_me` with the suggestions as tappable
  options.
- A repeated close with unchanged title, description, and criteria is refused
  without running, bound to the task's title and description.
- Quartermaster's own criteria have to clear the same bar. The review
  loop's "exact commit inspected" becomes a check that `quartermaster task
  show <target>` has a `REVIEW VERDICT:` note for head `<sha>` (`can merge`
  or `cannot merge`) addressing its description, design notes, and acceptance
  criteria, with blocking findings citing `file:line` and consequence and
  optional polish under `Later:`, which can be checked from the store.

## Slice 3: a second opinion on consequential passes

Doubling every close isn't worth the tokens, so a second verifier runs only
after a **pass**, and only when the pass is consequential:

1. a passed `live` criterion, or its evidence, names a production target
   (`[targets] prod`);
2. the task has post-merge rollout steps: it is labelled `rolling-out` or
   has Actions runs noted;
3. the task answered a stop-line question (`CRITICAL:` / `STOP:`), so the
   operator authorized something irreversible and the close says it
   happened.

Priority, size and repository don't trigger it. Over the 14 days to
2026-12-19, 406 tasks passed. Of those, 76 had Actions runs noted and 19
had a stop-line question, so the second opinion would run on roughly a
fifth of passes, not all of them.

The second opinion comes from a different model family than the one that
passed: the next installed backend in the chain, or the next `pi` family.
It gets the same prompt in a fresh context and never sees the first
verdict. If it agrees, the task closes and both verdicts are recorded
(`verify`, action `second_opinion`). If they disagree:

- the second's fail is a failed round, with both verdicts in the note;
- if the second is unverifiable, its blocked criteria go to attested close
  or the operator, as today;
- if the second cannot run at all, the close is unverifiable like any other
  close nobody could verify, and goes to the coordinator or the operator with
  the first pass recorded beside it. A provider being out of quota must not
  park the task, and a close an hour later tries the chain again.

It ships as `[verifier] second_opinion = "consequential"`, off by default
until a week of journal data shows its cost and how often it disagrees.

## Slice 4: tighten and trim

- **Require the classification.** Once the journal shows built-in backends
  fill in `source` on nearly every criterion, a passing criterion without
  it counts as not observed for those backends.
- **Route by kind.** If slice 1 makes the filesystem-only primary hand
  most live tasks to the fallback, start such closes on the first backend
  that can observe live state, and skip a run that can only end blocked.
  This is a cost change only: correctness comes from the slice 1 rule,
  whichever backend runs first.
- **A lint at creation.** Warn, never block, on `task create` when the
  criteria match the obvious weak shapes, so they get fixed before any work
  is done.

## Order

Observed evidence comes first. It fixes the false passes the journal shows
today, it adds no new outcome, and it gives the next two slices what they
need: weak-criteria judgments and second-opinion triggers both read a
criterion's kind, and the journal now records it. Weak criteria come
second, because they change what workers are asked to do and include
rewriting Quartermaster's own reviewer criteria. The second opinion comes
third, because it costs tokens on every consequential close and is worth
sizing against slice 1's data.
