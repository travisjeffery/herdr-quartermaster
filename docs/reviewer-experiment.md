# A fresh reviewer every round?

The reviewer task linked to a loop persists across rounds. That's efficient —
it already knows the diff — and it also means the reviewer is anchored on its
own earlier findings. Its independence is from the implementer, not from
itself, so a round-one misreading can survive every later round, and a finding
it talked itself out of rarely comes back.

Whether a fresh reviewer each round is worth what it costs isn't something to
settle by argument. This document is the experiment that settles it: the
setting, what gets recorded, the decision rule written before there's any
data, and the write-up that has to follow. **No data has been collected yet.**
The apparatus shipped first, deliberately, because a decision rule written
after seeing the numbers isn't a decision rule.

## Running it

```toml
[review]
reviewer_mode = "experiment"      # persistent (default) | fresh | experiment
fresh_reviewer_until = "2027-01-05"  # the window ends on its own
fresh_reviewer_max_per_loop = 6   # default 6
```

`persistent` is today's behaviour exactly, and it's the default, so upgrading
changes nothing. `fresh` spawns a new reviewer task for every round.
`experiment` assigns each task to one arm or the other by a hash of its id.

`experiment` is the one to use for a week of data. Running fresh for a week and
comparing it with the week before compares the modes and the work at the same
time, and a week of gnarly migrations will lose to a week of documentation
whatever the reviewer did. Hashing the id rather than drawing a random number
means the assignment survives restarts, round-counter resets and a second
machine, and nobody can nudge a task they care about into the arm they prefer
without renaming it.

A fresh reviewer also gets a different prompt. The persistent prompt lists the
prior round's blocking findings to re-verify; the fresh one doesn't, and it
says why and asks the reviewer not to go looking for them in the task's notes
before recording a verdict. Handing over the list would anchor the new
reviewer on exactly what the experiment is trying to remove, and it would
leave the two arms differing only in which session read the same prompt.

Everything else is shared. Verdicts stay pinned to exact heads under all three
modes, a reviewed head still isn't reviewed twice, a verdict for a superseded
head is still refused, and security-path routing still picks the role. A fresh
round ignores the linked reviewer rather than closing it: the loop still owns
it, the `can_merge` cleanup still reaches it, and stopping sessions
mid-experiment would be a second change hiding inside the first.

### What it costs, and the bounds

A fresh reviewer re-reads the diff from nothing, so the cost is a session a
round instead of a session a loop, plus the reviewer tasks sitting around
until the loop closes. Three bounds keep that honest:

- `fresh_reviewer_until` turns the setting back to persistent on its own, as a
  date (the end of that day, local) or an RFC 3339 time. An experiment nobody
  remembers to stop still stops.
- `fresh_reviewer_max_per_loop` caps the reviewers one loop can spawn. Rounds
  past the cap reuse the last reviewer, and the journal records the reason so
  the report leaves them out of both arms. Counting a capped round as
  persistent would hand the persistent arm the loops that ran longest, which
  are precisely the ones that spend the cap.
- Head-SHA deduplication means a reviewer is only ever bought for a commit
  nobody has reviewed yet. Pair the experiment with a positive `max_rounds`
  if you want a hard ceiling on rounds as well.

A caller who names a reviewer with `--reviewer` gets that reviewer, and a
round that doesn't spawn can't be fresh. Both are journaled with the reason.

## What gets recorded

Every round, in every mode, journals a structured request record and a
structured verdict record beside the human-readable ones that already existed.
Recording the default mode too is what keeps the persistent arm from being
empty on the day the experiment starts.

- The request carries the round, the full head, the configured setting, the
  assigned arm, the mode the round actually ran in and why it differed if it
  did, the reviewer and its role, whether it was spawned and how many the loop
  has spawned, the prompt size, how many prior findings the prompt carried,
  matched security paths, the round cap, and whether there's a PR.
- The verdict carries the round and head, the verdict, how many blocking
  findings and later items, which files the findings named, the reviewer, and
  the elapsed seconds from request to verdict. Findings are counted and
  located but not quoted; the loop state already holds their text.
- `quartermaster review outcome <task> --round N --real 1,2 --partial 3
  --not-real 4` says which findings turned out real. The feedback prompt asks
  the implementer for this once it knows, in both arms, because nobody grading
  the findings leaves the experiment counting them without knowing what they
  were worth. Grading your own review is imperfect — an implementer has every
  reason to call a finding not real — so a later record for the same finding
  wins, and a coordinator who disagrees can correct it rather than argue with
  it. Outcomes are validated against the loop, so a mistyped round or finding
  number fails at the command instead of skewing the report.

Cost comes from the session records `desk metrics` already reads, attributed
to a round by the reviewer task and the window between its request and
verdict. The window is what separates a persistent reviewer's rounds from each
other, since its session carries all of them. `[desk] metrics_sessions = false`
turns that off, and harnesses the token reader doesn't read simply aren't
covered — which is why the report prints the coverage beside every total. A
token total without its coverage is a number about which harness ran.

## Reading it

```sh
quartermaster review experiment --since 7d
quartermaster review experiment --since 2026-12-29 --json
```

Round 2 and later come first, because that's where the modes differ. A first
round has no earlier findings to be anchored on, so both arms do the same
thing there, and pooling it in would dilute the only rounds that can answer
the question. Round 1 still appears, as a check that the arms got comparable
work: if one arm's first rounds are much uglier than the other's, the later
rounds aren't a fair comparison either and the week needs to run longer.

Rounds to `can_merge` covers loops that got there with every round in one arm,
and the loops that hadn't are counted beside it. A mean over the loops that
finished flatters whichever arm leaves more work open. Loops spanning both
arms — which happens when the setting changes mid-loop — contribute their
rounds and not their outcome, since no arm owns it.

## The decision rule, written first

The question isn't whether fresh reviewers find more. Finding more is easy and
often bad. The question is whether they find more *real* things in the rounds
where anchoring could bite, at a cost worth paying.

Decide after at least a week **and** at least 25 verdicted round-2-or-later
rounds in each arm, with at least two thirds of the blocking findings in those
rounds adjudicated. Below that, run it longer rather than reading tea leaves;
the unadjudicated count is in the report, and a real-finding rate over a third
of the findings moves if the rest aren't like them.

- **Keep fresh** if real findings a verdict in round 2 and later (partial
  counting as half) are at least 25% higher than persistent, rounds to
  `can_merge` aren't worse by more than a quarter of a round, and the token
  cost a round isn't more than double. A reviewer that catches materially more
  real defects for less than twice the tokens is worth it; review isn't where
  the budget usually goes.
- **Keep persistent** if real findings are within 25% either way. The
  persistent reviewer is cheaper, it re-verifies fixes by name, and a change
  that can't show a clear gain shouldn't displace it.
- **Look closer before deciding** if fresh finds more real defects but takes
  meaningfully more rounds, or finds more only because it re-raises things the
  implementer already addressed. That last one shows up as a high not-real
  rate beside a high finding count, and it's the failure mode the prompt is
  most likely to have. The fix there might be a third mode — fresh, but told
  which findings were already settled — and that's a new experiment rather
  than a conclusion from this one.

Two things this design can't see, and the write-up should say so rather than
imply otherwise. It can't see defects neither arm found, so it compares what
reviewers caught and not what shipped; a defect that reaches a human reviewer
or production is evidence the journal doesn't hold, and it's worth checking by
hand for the loops in the window. And it can't separate a fresh session from a
prompt without prior findings, because the arm changes both at once. That's
deliberate — the prompt is most of the anchoring — but it means a win for fresh
is a win for the combination.

## The write-up

When the window closes, replace this section with the comparison and the
decision, including cost, and keep the rule above as it was written. It needs:

- the window, the setting, and how many loops and rounds each arm got;
- round 1 for both arms, as the comparability check;
- round 2 and later: findings a verdict, real, partial, not real and
  unadjudicated, rounds to `can_merge` with the loops still open, and cost in
  spawns, prompt size, elapsed time and tokens with their coverage;
- anything that reached a human reviewer or production from either arm;
- which branch of the rule the numbers landed in, and the setting that follows
  from it.

Until then the honest state is this: the setting exists, the journal records
what the comparison needs, the report does the arithmetic, and nobody knows
yet which reviewer is better.
