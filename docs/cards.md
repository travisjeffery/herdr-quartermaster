# Structured cards (`quartermaster card`)

Structured `ask_user` and `report_milestone` cards (`cards.go`, `quartermaster card`,
and the `ask_user` / `report_milestone` Pi extension tools) give workers a typed way
to ask the operator a question and to report milestones.

## Storage and versioned JSON schema

Each task's cards live in a private directory (`0700` dir, `0600` files) under the state directory:

- `<state dir>/cards/<task>/question.json` — atomically written active question card (schema `version: 1`)
- `<state dir>/cards/<task>/milestones.jsonl` — append-only, fsynced milestone records (schema `version: 1`)

### `QuestionCard` (`question.json`)

```json
{
  "version": 1,
  "task": "task-1",
  "created_at": "2026-11-24T00:00:00Z",
  "hash": "a1b2c3d4",
  "question": "Roll out to one region first or all regions?",
  "details": "Canary metrics are still warming up in region A.",
  "critical": false,
  "stop": "",
  "recommendation": { "option": 2, "rationale": "limit blast radius" },
  "options": [
    { "number": 1, "label": "All regions at once", "description": "Faster rollout" },
    { "number": 2, "label": "One region first", "description": "Canary first" }
  ],
  "evidence": {
    "pr_url": "https://github.com/acme/app/pull/42",
    "plan_digest": "0123456789abcdef...",
    "run_urls": ["https://github.com/acme/app/actions/runs/999"],
    "cost_estimate": "$120/month",
    "iac": {
      "tool": "pulumi",
      "target": "org/app/prod",
      "create": 1,
      "update": 0,
      "replace": 0,
      "delete": 0,
      "summary": "1 create, 0 update, 0 replace, 0 destroy",
      "excerpt": "plan: pulumi, 1 create\norg/app/prod: production, routine\n..."
    },
    "links": [{ "label": "PR", "url": "https://github.com/acme/app/pull/42" }]
  }
}
```

### `MilestoneRecord` (`milestones.jsonl`)

```json
{
  "version": 1,
  "at": "2026-11-24T00:00:00Z",
  "task": "task-1",
  "phase": "pr_opened",
  "status": "ok",
  "summary": "Opened PR #42",
  "evidence": {
    "pr_url": "https://github.com/acme/app/pull/42",
    "run_url": "https://github.com/acme/app/actions/runs/999",
    "sha": "0123456789abcdef0123456789abcdef01234567",
    "plan_digest": "abcdef...",
    "links": []
  }
}
```

## Compatibility and safety guarantees

- **Hash parity with approval taps (`tapquestion.go`).** When `card ask` records a question,
  it formats the matching `QUESTION:` / `OPTIONS:` (plus `CRITICAL:` and `STOP:` at a stop line) task
  note, computes `QuestionCard.Hash` through `parseNeedsMeQuestion`, sets task status to
  `needs_me`, and appends a journal record. Signed `/tap/<token>` links and web inbox actions
  target that exact hash.
- **A stopping preview makes a stopping card.** Options must be 2–9 items.
  When `--iac-preview <file>` is supplied, quartermaster checks the preview via `gate.go`,
  and a preview with deletes, replaces, an unknown operation, or counts that do not match
  `--iac-expect` marks the card with that stop line whatever the worker wrote. Raw JSON
  `evidence.iac` counts do the same. A card with a stop line is automatically `critical: true`,
  and a dial-era `class` of 8 or 9 from an old brief still reads as one.
- **Stale detection.** Readers verify `question.json` against the live task: if the task leaves
  `needs_me`, waits on a `RUN:` command, or its notes no longer end in an `OPTIONS:` question
  hashing to `QuestionCard.Hash`, the card is treated as stale/superseded.

## Card CLI commands

```sh
# Ask via JSON on stdin or file
quartermaster card ask <task> --file <json|-> [--iac-preview preview.json --iac-target org/app/prod] [--json]

# Ask via flags
quartermaster card ask <task> \
  --question "Apply stack change?" \
  --option "Approve apply" --option "Abort" \
  --recommend 1 --rationale "preview matches expected changes" \
  --iac-preview preview.json --iac-target org/app/prod --iac-expect create=1,update=1

# Append a structured milestone
quartermaster card milestone <task> --phase merged --status ok --summary "Merged PR #42" \
  --pr-url https://github.com/acme/app/pull/42 --sha <40-char-sha>

# Inspect or list cards
quartermaster card show <task> [--json]
quartermaster card list [--json]
```
