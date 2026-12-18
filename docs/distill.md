# Closed-loop post-mortem distillation

Closed-loop distillation (`quartermaster distill` + `[distill]` config + digest and Tailnet Web Inbox `/inbox` integration) turns recurring operational friction into approved, evidence-backed improvements — `quartermaster memory` entries, follow-up harness beads with `## Acceptance` criteria, and operator-approved `[verifier] allow_commands` additions — without requiring an LLM call.

## Quick start

```sh
# Scan durable artifacts over the default window ([distill] window_days = 7)
quartermaster distill scan
quartermaster distill scan --since 14d --json

# Inspect pending proposals
quartermaster distill list
quartermaster distill list --status all --json
quartermaster distill show dp-0123456789ab

# Approve a Class 3 memory or harness_bead proposal
quartermaster distill approve dp-0123456789ab

# Approve a Class 9 verifier_allow proposal (operator-only!)
quartermaster distill approve dp-abcdef012345 --by human                # prints [verifier] TOML snippet
quartermaster distill approve dp-abcdef012345 --by human --apply-config # round-trip validates and updates config.toml

# Permanently dismiss a proposal so future scans skip it
quartermaster distill dismiss dp-0123456789ab --reason "one-off environment issue"

# Report non-blocking harness or environment friction into <state dir>/friction.jsonl
quartermaster friction --category tooling --tool go --summary "go test cache permission error"
quartermaster friction list --since 7d
```

## How signals are extracted

`quartermaster distill scan` runs deterministically and offline (zero LLM calls) over durable Quartermaster artifacts inside the lookback window (`--since Nh|Nd|YYYY-MM-DD`, defaulting to `[distill] window_days = 7`):

| Source artifact | What is extracted | Proposal kind | Threshold |
|---|---|---|---|
| `<state dir>/review-loops/*.json` | `cannot_merge` rounds with recorded findings that later resolved (`can_merge` or closed bead); suggested keys use a single `review-<file>-...` prefix | `memory` (`quartermaster memory`) | `1` bead (deduplicated across loops) |
| Bead `VERIFY: fail` / `VERIFY: unverifiable` (`policy-blocked`) notes (and fallback `journal.jsonl` `verify` failures and `verify_unverifiable` records) | Repeated blocked read-only `command(...)` entries validated through Quartermaster's read-only allowlist parser | `verifier_allow` (`[verifier] allow_commands`) | `max(2, min_occurrences)` distinct beads (default `2`) |
| Bead `VERIFY: fail` / `VERIFY: unverifiable` notes | Repeated non-command policy barriers (e.g. `sandbox network`) or recurring evidence failure criteria | `harness_bead` (`quartermaster task create` with `## Acceptance`) | `max(2, min_occurrences)` distinct beads (default `2`) |
| `<state dir>/journal.jsonl` | Circuit-breaker trips (`breaker`) | `harness_bead` | `1` bead (already represents 3+ looped failures) |
| `<state dir>/journal.jsonl` | Repeated `checks_failing` / `ci_rerun` failure retries (excluding routine housekeeping notes like `Acknowledged checks_failing inbox item...`) | `harness_bead` | `max(2, min_occurrences)` distinct beads (default `2`) |
| `<state dir>/journal.jsonl` | Same-bead autonomy check refusal retry loops for the same `action+class` (normal cross-bead above-level dial refusals are ignored) | `harness_bead` | `max(3, min_occurrences)` refusals on the same bead |
| `<state dir>/journal.jsonl` | Repeated stall-retry, review-loop, or schedule escalations | `harness_bead` | `min_occurrences` (default `2`) |
| `<state dir>/friction.jsonl` | Non-blocking harness/environment friction reports (`quartermaster friction` CLI and `qm_report_friction` MCP tool), grouped deterministically by `category` + normalized summary | `harness_bead` (`quartermaster task create` with `## Acceptance`) | `min_occurrences` (default `2`) |
| Recently closed bead notes | Explicit `Remember:` / `LESSON:` notes (supports optional `[explicit-key]` prefix) | `memory` (`quartermaster memory`) | `1` bead (deduplicated across beads) |

### Signal-to-noise filters

- **Expected dial refusals vs. retry loops:** Routine above-level or budget autonomy refusals across different beads are the autonomy dial working as designed, not defects. A `refusal` proposal is emitted only when a single bead hits `>= max(3, min_occurrences)` refusals for the same `action+class` within the scan window, and unrelated bystander beads with one-off checks are excluded.
- **Cross-bead recurrence for verification and CI signals:** `verifier_fail`, `verifier_policy`, and `checks_failing` require recurrence across at least `max(2, min_occurrences)` distinct source beads (defaulting to `2` distinct beads even when `min_occurrences = 1`) so single-bead round 1/2 + round 2/2 retries on one-off acceptance bullets do not turn into spurious `harness_bead` proposals. Concrete resolved or tripped events (`breaker`, `review_loop`, and `lesson`) stay eligible at `1` bead.
- **Housekeeping note filtering:** Routine coordinator/inbox housekeeping notes (such as `Acknowledged checks_failing inbox item...`, `acknowledged ... inbox item`, or archived/dismissed/marked-done inbox acknowledgements) are skipped during `checks_failing` extraction so only genuine repeated failure triage or retry loops are captured.
- **Clean memory key prefixes:** Suggested `memory` keys deduplicate leading `review-` (and `lesson-`) prefixes cleanly (`review-<file>-...`, never `review-review-...`).

### Secret scrubbing & deterministic deduplication

- **Secret scrubbing before persistence:** Every extracted summary, evidence snippet, lesson value, dismiss reason, and `friction.jsonl` entry passes through Quartermaster's credential and token redactor (redacting Bearer/Basic/Token headers, API/PAT tokens, cloud access keys, PEM private keys, cookies, credential connection strings, URL userinfo/query strings, CLI credential flags, tap URLs, and tailnet addresses) **before** normalization, hashing, or truncation. Pure-secret entries are rejected on write and dropped on scan; malformed or oversized lines in `friction.jsonl` are skipped safely.
- **Deterministic IDs & zero-churn queue:** Proposals are persisted atomically (`0700`/`0600` temp+rename under `run/locks/distill.lock`) in `<state dir>/distill/proposals.json`. Each proposal gets a stable ID (`dp-<12-hex>`) derived from `kind + normalized_key` plus per-observation fingerprints:
  - Repeated scans over unchanged artifacts perform **zero disk writes** (zero churn).
  - New matching observations increment `occurrences`, update `last_seen`, and append newly observed source bead IDs.
  - `dismissed`, `applied`, and `approved` proposals are never re-surfaced by future scans.
  - Corrupt `proposals.json` files fail closed rather than silently resetting dismissed history.

## Safety boundaries

| Proposal kind | Impact class | Who may approve | What approval does |
|---|---|---|---|
| `memory` | **Class 3** | Operator (`--by <operator>`), or automated actor at standing global level `L3+` | Stores the memory in the task store (`quartermaster memory set <key> <value>`) and marks `applied`. |
| `harness_bead` | **Class 3** | Operator (`--by <operator>`), or automated actor at standing global level `L3+` | Creates a follow-up bead in the task store with source beads, sanitized evidence, and `## Acceptance` criteria, then marks `applied`. |
| `verifier_allow` | **Class 9 (operator-only)** | **Operator only (`--by <operator>`)** — workers, coordinators, and leases are always refused | Re-validates the command through Quartermaster's read-only parser. Without `--apply-config`, prints the `[verifier]` TOML snippet and marks `approved`. With `--apply-config`, verifies `[verifier] mode = "live-readonly"` (compatible backend), surgically updates `allow_commands` preserving comments and file permissions, round-trip parses and validates TOML before atomic rename, and marks `applied`. |

Additional `verifier_allow` safeguards:
- Commands that fail Quartermaster's read-only validator (shells, interpreters, mutating verbs, secret subcommands such as `secretsmanager` or `kubectl get secret`, forbidden flags such as `--show-secrets`, `gh api`, `curl`, or shell metacharacters) are **never** proposed as `verifier_allow`.
- `--apply-config` never silently changes `[verifier] mode` from `"strict"` to `"live-readonly"` — if `mode = "live-readonly"` is not already enabled, it fails closed without touching `config.toml`.
- Class 3 non-operator approvals evaluate against the **standing** global autonomy level (ignoring global `L8` leases and respecting `quartermaster autonomy off`).
- Every approval, apply, dismissal, and refusal is audited in `<state dir>/journal.jsonl` under kind `"distill"`.

## Configuration (`[distill]`)

```toml
[distill]
enabled = true          # default true; set false to disable scan, digest surfacing, and /inbox proposals
window_days = 7         # default lookback window in days when --since is omitted (1..365)
min_occurrences = 2     # minimum repeated occurrences for pattern-grouped friction signals (>= 1)
decisions = false       # default false; true lists pending proposals in the desk's decision queue
```

### Proposals and the decision queue

A proposal is a suggestion: no worker is waiting on it and nothing is blocked
until you answer. By default (`decisions = false`) pending proposals are
therefore **not** in the desk's **Needs you** list or its count, which holds
the calls that work is waiting on. They are still in the hourly digest,
`quartermaster distill list` and `quartermaster distill show`, in the
`proposals` array of `/desk.json` and `/inbox.json`, and on their own review
pages (`/desk/distill/<id>/approve` and `/desk/distill/<id>/dismiss`), with
the same approval checks. The desk page has no list of them in this mode. Act
on one with `quartermaster distill approve <id>` or `dismiss <id>`, by opening
its review URL, or by asking the desk; when proposals are pending, the command
palette (`Ctrl K`) offers **Review distillation proposals**, which drafts that
request.

`[distill]` is read when the web server starts, so restart it (the ticker,
unless `[tap] standalone` is set) after changing this key.

Set `decisions = true` to list them in the queue beside the other decisions,
each with **Approve** and **Dismiss**. That was the behaviour before this key
existed; the default changed because nearly every proposal raised that way
was dismissed, and each one competed for attention with a call that did block
work.

## Digest & Tailnet Web Inbox (`/inbox`) review

- **Hourly digest (`quartermaster digest`):** When `[distill]` is enabled and pending proposals exist, `digest.md`, `digest --json`, and notification summaries include the pending count and top items (up to 5 in Markdown, with overflow count). When no pending proposals exist (or `[distill] enabled = false`), digest output is unchanged.
- **Review pages (`/desk/distill/<id>/approve` and `/desk/distill/<id>/dismiss`; `/inbox/distill/...` are aliases):** Every pending proposal is in the `proposals` array of `/desk.json` and `/inbox.json` with its `approve_path` and `dismiss_path`. With `[distill] decisions = true` the desk's queue lists each one with **Approve** and **Dismiss**. By default nothing on the desk page links to them: open the review URL with an ID from `quartermaster distill list`, use the CLI, or ask the desk (the command palette's **Review distillation proposals** drafts the request). The review pages work the same either way:
  - Enforces the exact same fail-closed Tailnet boundary as `/inbox/plan/<digest>`: Tailnet source IP, `tailscale whois`, and explicit `[tap] devices` membership.
  - `GET` renders a read-only confirmation page (never mutates state or spends nonces) carrying an HMAC-SHA256 signed one-time token bound to the proposal ID, action, action payload hash (plus verifier config eligibility to prevent TOCTOU), authenticated device, expiry, and single-use nonce.
  - `POST` validates the token and device, atomically consumes the nonce, re-verifies proposal state, and executes with explicit operator identity (`--by <operator>`).
  - Tapping Approve on a Class 9 `verifier_allow` proposal carries explicit operator identity and journals the authenticated Tailscale device and the exact command added.

## Pairing with standing schedules (`[schedules.weekly-distill]`)

Combine closed-loop distillation with [standing scheduled missions](schedules.md) to run a weekly post-mortem scan automatically:

```toml
[schedules.weekly-distill]
cron = "0 9 * * MON"
timezone = "UTC"
title = "Weekly post-mortem distillation review"
description = """
Run `quartermaster distill scan --since 7d` to refresh pending compounding proposals from the past week, summarize newly surfaced items in bead notes, and flag any Class 9 verifier_allow proposals for operator review in /inbox.

## Acceptance
- `quartermaster distill scan --since 7d` ran and its summary is recorded in bead notes.
- Pending proposals are listed with recommendations; no Class 9 verifier_allow change was applied without operator approval.
"""
role = "investigator"
priority = 3
labels = ["maintenance", "distill"]
autonomy = 3
auto_dispatch = false
```
