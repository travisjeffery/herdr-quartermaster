# Outbox delivery: intents, receipts and held deliveries

The desk view (`quartermaster context --view desk`), the desk delta read and
the digest (`quartermaster digest`) report each pending item against the
outbox ledger: an item is announced in full once (`new`, or `changed` when its
status or content changes) and after that collapses to "still waiting, day N"
(`repeat`). This page describes how a pass delivers so that a crash never
announces the same item twice, and what happens to a delivery whose outcome is
unknown.

## The problem

None of the sinks can deduplicate or confirm: the desk view is written to the
reader's stdout, the digest goes to a desktop notification and to a Slack
incoming webhook or `chat.postMessage`. A pass used to deliver first and
record the ledger after, so a process that died between the two announced the
same item again on the next pass. Recording before delivering instead would
silently drop an item whose delivery never happened. Neither order alone
gives exactly once.

## Delivery channels

Each place a delivery can land settles its own outcomes on its own ledger
channel, with its own intents and effect IDs:

| Channel | Destination |
| --- | --- |
| `desk` | the reader of the desk view or a desk delta |
| `digest/stdout` | `quartermaster digest --deliver stdout` text, or `--json` output |
| `digest/desktop` | the digest's desktop notification |
| `digest/slack` | the digest's Slack message |

The shared `digest` channel is what `digest.md` is rendered from. It is not a
delivery channel and has no receipts: it advances only when every requested
destination succeeded, and never records an item or change line that any
destination holds. The first time a digest destination is used, its channel
starts as a copy of `digest`, so a destination getting its own channel
(including on upgrade from a ledger without destination channels) does not
announce again what was already reported, and does announce anything whose
delivery elsewhere is unconfirmed. A digest that reaches desktop and fails on
Slack is receipted on desktop and retried, or held, on Slack only; desktop
does not get it again.

## Two-phase delivery

Every pass that makes an external delivery (`outboxPass` in
`outbox_intent.go`) runs in two phases on its channel:

1. **Intent.** Under the outbox ledger lock, the pass compares how its payload
   classified each item (against the ledger snapshot it was rendered from)
   with the ledger as it is now, and records a delivery intent for every item
   the payload announces in full. The intent is committed before delivery
   starts. If any item's receipted content or intent changed since the
   render (a concurrent pass got there first, or a held delivery was
   released), the pass records and delivers nothing and the caller
   re-renders, up to three times. If a genuinely newer pass has recorded other
   content for an item (before or after this pass read its basis), re-rendering
   from the same inputs would announce stale content, so the pass refuses
   outright (`errOutboxSuperseded`) and the caller reports an error; the next
   run reads fresh inputs. If another pass recorded a delivery intent for an
   item within 30 seconds (`outboxReceiptGrace`) and may still be delivering
   it, announcing different content for that item also refuses outright
   (`errOutboxBusy`, no immediate retry) so concurrent deliveries cannot
   reorder at the sink.
2. **Receipt.** When delivery returns nil, one atomic save advances the ledger
   entries and delivery cursor and removes the pass's intents. On Postgres
   this is one transaction; on the legacy backend it is one file rename.
   Only intents still the pass's own count: one a newer pass superseded
   meanwhile is that pass's to settle. A pass never overwrites, or prunes
   on a full render, an entry recorded by a genuinely newer pass; its own
   receipt records the pass's timestamp and never carries a skewed future
   timestamp forward.

| Delivery outcome | Intents | Next pass |
| --- | --- | --- |
| succeeded, receipt saved | removed with the ledger advance | `repeat` |
| failed definitely (nothing was sent) | removed (any other held delivery of the item stays) | announces again: a retry, not a duplicate |
| failed with an unknown outcome | kept | `held` |
| process died before the receipt saved | kept | `held` |
| process died after the receipt saved | removed | `repeat` |

The receipt save is atomic, so a crash inside it leaves the delivery either
receipted or held, never half-recorded.

## Held deliveries

An intent that no live pass owns is a delivery that may or may not have
reached its sink. Its item is classified `held`:

- it is listed collapsed on its destination, like a repeat, as "delivery
  unconfirmed (held, day N; see quartermaster outbox held)", with
  `outbox_delta: "held"` in JSON, and `digest.md` lists every digest
  destination's held deliveries;
- it is never announced in full again automatically;
- it is never recorded as delivered: pending or unknown is not delivered.

A held delivery stops being held when:

- a later delivery of the item is confirmed: the sink has that one, so
  earlier unconfirmed ones no longer matter. Until then a change to other
  content is announced once and recorded as a further intent beside the held
  one, never over it; an item can hold several unconfirmed deliveries, and
  content matching any of them stays held. A change back to the last
  receipted content counts as a change, since the sink may show a held
  content last;
- the item stops being pending on a full render (desk view, digest), at least
  15 minutes after the intent, so a concurrent pass still delivering is not
  disturbed;
- a qualified destination's own evidence settles it (below);
- the operator settles it.

```sh
quartermaster outbox held [--surface desk|digest|digest/<dest>] [--json]
quartermaster outbox reconcile <channel> <item-id> --delivered   # it arrived
quartermaster outbox reconcile <channel> <item-id> --redeliver   # it did not: announce it again
```

`<channel>` is `desk`, `digest/stdout`, `digest/desktop` or `digest/slack`;
`--redeliver` drops that held intent so the destination announces the item
again whenever needed: if the item still holds another unconfirmed delivery
and reverts to the receipted content, that change back still classifies as
`changed`; if all held deliveries of an item are released without reaching
the sink, the prior receipted entry stays intact so the sink's last confirmed
content is not duplicated (for `desk`, the next full desk view announces a
released item again, since a desk delta does not go back past its cursor).
`outbox held` lists each delivery's effect ID; `--effect <prefix>` settles
only that delivery, and is required when an item holds several. Confirming one
delivered also clears the item's earlier held ones. An intent recorded less
than 30 seconds ago is refused, since a live pass may still be delivering it.

Under sustained unknown outcomes (repeated crashes before receipts or repeated
Slack transport timeouts while an item's content keeps changing), intents
accumulate one row per unconfirmed attempt because each may have reached the
sink and needs settling; they are not silently capped or evicted. They clear
together as soon as any later delivery of the item succeeds, when the item
stops being pending (after 15 minutes on a full render), via qualified receiver
evidence, or via `quartermaster outbox reconcile`.

Each reconciliation is journaled. Whether a notification reached the operator
is the operator's call, so Layer 2 (the exec coordinator) is refused
`outbox reconcile`.

### What counts as an unknown outcome

- A crash at any point after the intent is committed and before the receipt
  is saved.
- A Slack transport error after a connection was made (a timeout, a reset):
  Slack may already have posted it. An HTTP error status, a DNS failure, a
  refused connection or an explicit `ok: false` rejection (other than
  `fatal_error` or an empty error code, which Slack notes may happen after
  processing) means it was not posted.
- A `2xx` from `chat.postMessage` whose body cannot be read, or `ok: false`
  with `error: "fatal_error"` or an empty error code.
A desktop notification error, a failed write to stdout and the Slack errors
above that mean "not posted" are definite failures: that destination retries
on its next pass.

### Qualified destinations

A sender can only know that its delivery call returned. A destination is
*qualified* when it keeps durable receiver-side evidence of the effect IDs it
received and exposes it (`outboxReceiptSource`): for each effect ID it can
vouch for, `true` when it has received it, and `false` only when it has not
and would drop a late arrival of the original send (it deduplicates by effect
ID, or has fenced the ID). Before rendering, `reconcileOutboxReceipts` asks a
qualified destination about its held deliveries, outside the ledger lock:
received effects are recorded as delivered, effects it vouches it lacks (or
staged pre-send intents fenced under the ledger lock, below) are released and
sent once more, and anything it cannot vouch for, or any error, leaves them
held. Intents younger than 30 seconds are left alone, since a live pass may
still be delivering them. The pass hands each delivery the effects (and effect
IDs) it announces, so a qualified destination can record or deduplicate them.

The desk view's reader, desktop notifications, `digest/stdout` and Slack
incoming webhooks (`QUARTERMASTER_DIGEST_SLACK_WEBHOOK`) remain unqualified:
none keeps a queryable record by effect ID, so their held deliveries wait for
the operator.

#### Slack `chat.postMessage` (bot token)

Bot-token Slack digest delivery (`QUARTERMASTER_DIGEST_SLACK_TOKEN` +
`QUARTERMASTER_DIGEST_SLACK_CHANNEL`, with `QUARTERMASTER_DIGEST_SLACK_WEBHOOK`
unset) is qualified (`outbox_slack_receipts.go`):

- **Delivery metadata:** `chat.postMessage` attaches the pass's announced
  effect IDs in Slack message `metadata`:
  `{"event_type":"quartermaster_outbox_delivery","event_payload":{"surface":"digest/slack","effect_ids":[...]}}`.
  Slack enforces a 4,000-byte limit on the serialized `metadata` object (around
  58 full 64-hex effect IDs) and silently drops oversized metadata with a
  warning. When an oversized batch exceeds 4,000 bytes, `metadata` is omitted
  cleanly; if the process crashes before the receipt, those dispatched intents
  fail closed and stay held for the operator.
- **Receiver read-back:** Before rendering a Slack digest pass,
  `reconcileOutboxReceipts` runs only when `intent:digest/slack` holds intents
  older than `outboxReceiptGrace` (30 seconds) — zero extra API calls on the
  crash-free path. `slackOutboxClient.OutboxReceipts` queries
  `conversations.history` with `include_all_metadata=true` (paginating up to
  10 pages of 200 messages, stopping early once every requested ID is found,
  and resolving `U...`/`W...` user IDs to their `D...` DM conversation ID via
  `conversations.open`).
- **Truthful receipt answers:** `OutboxReceipts` returns `true` **only** for
  requested effect IDs present in matching `quartermaster_outbox_delivery`
  metadata for `digest/slack`. Because Slack `chat.postMessage` does not
  deduplicate or fence late-arriving HTTP requests on the server, absent IDs
  are **omitted** rather than answered `false`. When a channel has more than
  2,000 messages and the bounded 10-page scan completes with valid cursors,
  `OutboxReceipts` returns the confirmed `true` receipts found so far and
  omits anything older or unseen—so page-1 confirmed receipts settle
  immediately, unseen dispatched intents stay held without wedging future
  Slack digests, and unseen never-dispatched staged intents can fence and
  release. Any HTTP error, transport failure, Slack `ok: false` error (such
  as `missing_scope` or `channel_not_found`), or malformed pagination
  (`has_more` with an empty or repeated cursor) fails closed: Slack's held
  intents stay held without disrupting `digest.md`, `stdout`, or `desktop`.
- **Pre-send dispatch fence:** Bot-token Slack passes run with
  `PreSendFence: true`, committing intents in *staged* state (`day_count = 2`)
  and atomically flipping them to *dispatched* (`day_count = 1`) under the
  outbox ledger lock immediately before calling `chat.postMessage`:
  - A crash **before** the dispatch gate (`intent-committed`) leaves staged
    intents (`day_count = 2`). Once `conversations.history` succeeds and
    confirms the effect is absent, `applyOutboxReceipts` deletes the staged
    intent under the ledger lock, atomically fencing any paused original
    sender (`errOutboxIntentFenced`), and the next pass announces it once.
  - A crash **after** the dispatch gate and before Slack accepted (or an
    ambiguous transport error before Slack accepted) leaves a dispatched intent
    (`day_count = 1`) absent from `conversations.history`; it stays **held**
    for the operator so a late HTTP arrival can never duplicate the message.
  - A crash **after** Slack accepted (or an ambiguous transport error / garbled
    2xx after Slack accepted) settles automatically to `delivered` from
    `conversations.history` metadata with no operator step and one effect.

#### Owner decisions required before live Slack use

No real Slack messages are sent without explicit owner authorization. Before
enabling qualified bot-token receipts on a live workspace, the owner must
decide and configure:

1. **Bot token and target ID (no incoming webhook):** Store a bot token
   (`xoxb-...`) in `QUARTERMASTER_DIGEST_SLACK_TOKEN` and an encoded target ID
   in `QUARTERMASTER_DIGEST_SLACK_CHANNEL` inside
   `~/.config/quartermaster/digest.env` (`chmod 600`), and leave
   `QUARTERMASTER_DIGEST_SLACK_WEBHOOK` unset (webhooks take precedence and
   stay unqualified). Use an encoded channel or user ID (`C...`, `G...`,
   `D...`, or `U...`/`W...`), not a `#channel-name`.
2. **Slack app OAuth bot scopes (grant and reinstall the app):**
   - `chat:write` — post digest messages with message metadata via
     `chat.postMessage`.
   - One conversation history scope matching the target (the bot must be a
     member of the channel):
     - `channels:history` for a public channel (`C...`),
     - `groups:history` for a private channel (`C...` for modern private
       channels, or `G...` for legacy private channels),
     - `mpim:history` for a multi-party direct message (`G...` or `C...`), or
     - `im:history` for a 1:1 direct message (`D...`, `U...`, or `W...`).
   - `im:write` — required only when `QUARTERMASTER_DIGEST_SLACK_CHANNEL` is a
     user ID (`U...`/`W...`) so `conversations.open` can resolve the `D...` DM
     conversation ID (not needed when configuring the `D...` channel ID
     directly).
3. **Retention policy vs. recovery window:** Confirm the workspace's message
   retention window exceeds the longest expected downtime before recovery. A
   deleted or expired Slack message is absent from `conversations.history` and
   fails closed as held.
4. **Live verification plan (owner-authorized dedicated test channel/DM only):**
   - Authorize a dedicated test channel or DM and verify one digest delivery
     with `--deliver slack`.
   - Confirm via `conversations.history` (`include_all_metadata=true`) that the
     message carries `metadata.event_type == "quartermaster_outbox_delivery"`
     and `metadata.event_payload.effect_ids` with no `response_metadata.warnings`.
   - Optionally rehearse one controlled recovery in that test channel (never a
     shared team channel) and confirm `quartermaster outbox held --surface
     digest/slack` clears automatically past the 30-second grace window without
     duplicating the announcement.

## Digest change lines

The digest's "Changed since the last digest" lines come from its own state
(`digest-state.json`, or the digest state table on Postgres), saved after the
outbox receipt. Each line is also an outbox candidate, an *event* with the
item ID `event:` plus the first 24 hex digits of the SHA-256 of the line and
the line itself as its status. So:

- a crash before the receipt holds the line: it is not sent again and is
  listed under "Delivery unconfirmed, held" in `digest.md`, with a one-line
  count in the notification, until reconciled;
- a crash after the receipt but before the digest state is saved: the next
  digest recomputes the line, finds it receipted and does not send it again.

A held change line can only be confirmed (`--delivered`). It cannot be
redelivered, since the digest stops recomputing it once its baseline moves;
its text stays in `quartermaster outbox held`. Held change lines are never
pruned by a full render.

## Storage encoding

Intents live in the outbox ledger itself, so no schema or store interface
changes and the receipt is atomic with the ledger advance. For each delivery
channel `C` (`desk`, `digest/stdout`, `digest/desktop`, `digest/slack`) the
ledger has a reserved companion channel `intent:C`; no channel name may start
with `intent:`. Destination channels are ordinary ledger channels. An intent
is an ordinary ledger entry in its intent channel:

| Ledger field (`qm_core.outbox_ledger_entries` column) | Intent meaning |
| --- | --- |
| `channel` | `intent:` + delivery channel |
| `item_id` | the item (or `event:<hash>` for a change line), `#`, and the first 16 hex digits of the effect ID, so an item can hold several |
| `last_reported_status` | the status being announced (the line, for an event) |
| `content_hash` | the content hash being announced |
| `first_reported_at`, `last_reported_at` | when the intent was recorded, to the microsecond |
| `day_count` | `1` for dispatched, legacy, or unqualified intents; `2` for staged `PreSendFence` intents before the pre-send dispatch gate (satisfies `CHECK (day_count >= 1)` with no schema change) |

Each unconfirmed delivery of an item is its own row. The intent channel is removed
(including its `qm_core.outbox_channel_cursors` row) when its last intent is,
so a ledger with no intents is identical to one that never had any.

## Read-only receipt interface

`outbox_intent.go` exposes, for restore and recovery checks:

- `outboxEffectID(channel, itemID, status, contentHash, occurred)`: the
  stable identity of one logical delivery to one destination, a SHA-256 over
  a versioned, NUL-separated tuple ending in the time the delivery was first
  intended (to the microsecond; the receipted entry's first-reported time).
  Resending the same intent keeps the same ID; the same item on two
  destinations is two effects, and a change back to content announced
  before is a new effect, so a receiver can tell it from the first.
- `outboxDeliveryRecords(ledger, filter)` and `listOutboxDeliveries(filter)`:
  every effect on a channel (`digest` also matches its destinations) with its
  effect ID and state: `delivered` (a receipted ledger entry, the item's last
  report on that destination) or `held` (an intent without a receipt).
  `listOutboxHeld(filter)` is only the held ones.

A `delivered` record carries `evidence: "sender_ledger"`: the sender's own
ledger says its delivery call returned nil (or a receiver or the operator
later settled it, which the journal records). It is kept in the same database
as everything else, so it is not independent proof of what reached a sink,
and a restore to a point before a receipt loses the receipt and the intent
alike. Detecting such deliveries needs receiver-side evidence or a record
outside the restored database; it is not part of this model.

## Guarantees and limits

- **No duplicate effect.** After any crash, restart or retry, an item's
  announcement of one (status, content) reaches each destination at most once
  automatically, and a delivery that may not have happened is held and
  listed, never dropped silently and never counted as delivered. Settling a
  held delivery on an unqualified destination is the operator's decision;
  `--redeliver` may knowingly send it a second time.
- **Reminders are not duplicates.** The digest notifies on every pass while
  anything needs the operator, and the desk view renders on every read; a
  "still waiting" or "delivery unconfirmed" line is that reminder, which a
  crash-free run sends too. The tests compare a crashed schedule's sink calls
  with a crash-free run's.
- **Fail closed without a ledger.** If the outbox ledger cannot be read, the
  digest writes `digest.md` with the reason, sends nothing and exits with an
  error (its state does not advance, so nothing is lost); the desk view lists
  every decision collapsed as "withheld" and records nothing. If an intent
  cannot be recorded, nothing is delivered.
- **The digest file is not an external delivery.** `digest.md`, and a digest
  run with no notification or output target, records items as reported
  without an intent, as before.
- **Desk delta cursor.** A desk delta's cursor moves past a held decision,
  so paging always progresses; a decision released for redelivery behind it
  is announced again by the full desk view, not by a later delta.
  Non-decision events (delegation results) are not ledger items; a reader
  resumes them from its own cursor. `quartermaster desk events`, a read-only
  view, lists decisions withheld when the ledger cannot be read.
- **Clock steps and skew.** Recency between passes is judged by wall clock,
  with a 30-second tolerance (`outboxReceiptGrace`) for small cross-host skew.
  A record dated further ahead of the current wall clock at classify or commit
  is treated as clock skew from a fast clock that stepped back, not as a newer
  pass, so a backward clock step does not wedge desk or digest passes and
  receipts never carry a future `LastReportedAt` forward.
- **JSON carries the marker, not a redaction.** Desk and digest JSON keep a
  decision's full fields for `repeat`, `held` and `withheld` items, as they
  always did for repeats; `outbox_delta` says whether it is an announcement.
  A JSON consumer must not treat a non-`new`, non-`changed` item as new.
- **Held change lines alone do not notify.** They may already have been
  delivered; they are listed in `digest.md` and counted in the next
  notification sent for another reason.
- **Concurrent passes.** A pass rendered from a ledger snapshot that has
  changed refuses before delivering and re-renders, up to three attempts;
  one whose inputs are older than a genuinely newer pass's record of other
  content refuses outright (`errOutboxSuperseded`), and one that would announce
  different content for an item while another delivery of that item is still
  within the 30-second grace refuses outright (`errOutboxBusy`) so concurrent
  deliveries cannot reorder at the sink.

## Tests

`outbox_intent_test.go`, `outbox_intent_digest_test.go` and
`outbox_intent_pg_test.go` use inert counter files and append-only sink logs
as their only effects (no sink, endpoint or message). A helper process is
killed with SIGKILL at each stage: after the intent is committed, during
delivery, after delivery and before the receipt, inside the receipt
transaction, and after it. For the digest it is killed in its desktop pass or
its Slack pass. Then more passes run, and the tests check, per destination,
that the item was announced at most once (exactly once where nothing is
held), that only the destination killed mid-delivery holds anything, that
the crashed schedule made no more sink calls than a crash-free one, and that
the basis-less `deliverAndCommitOutbox` refuses a held item. Both matrices run
on the legacy file backend and on a private ephemeral Postgres cluster. The
desk view, desk delta, digest (change lines, per-destination partial,
unknown and definite failures, upgrade seeding, unreadable ledger), operator
reconciliation, a qualified fixture destination's evidence (including
order-independent batch releases), legacy bare intent keys, stable tie-breaker
ordering, and concurrent passes (superseded receipts, a slower full render,
stale content over a newer hold or record, busy refusal on concurrent in-flight
different content, a release after the render, a revert past a held delivery,
several unconfirmed deliveries of one item, a failed attempt over a held
delivery, a later observation, and backward clock steps) and a qualified receiver
telling occurrences of the same content apart are covered end to end.

`outbox_slack_receipts_test.go` stands up an inert local `httptest.NewServer`
implementing Slack `chat.postMessage`, `conversations.open`, and
`conversations.history` (with no real Slack calls, tokens, or channels). Under
`-race`, on both the legacy file backend and a private ephemeral Postgres
cluster, it proves: SIGKILL after send and before receipt (`delivered` and
`commit-before-save`) settles automatically from `conversations.history`
metadata with no operator step and exactly one announcement; pre-send SIGKILL
(`intent-committed`) fences and releases staged intents and sends once (while a
paused sender resuming later is blocked by `errOutboxIntentFenced`); post-dispatch pre-send SIGKILL (`send-dispatched`) and pre-accept dropped
connections stay held because Slack does not deduplicate late arrivals;
accepted-then-dropped connections, garbled 2xx responses, and `fatal_error`
settle automatically on the next pass; deep-history channels exceeding
`maxPages` still release pre-send crashes, preserve page-1 confirmed receipts
in mixed batches, and keep unseen dispatched intents held without wedging
subsequent Slack digests; unavailable receivers (HTTP 503, `missing_scope`,
bad cursors) fail closed and keep intents held without disrupting desktop
delivery; DM user IDs (`U...`/`W...`) resolve via `conversations.open`;
incoming webhooks remain unqualified; and metadata respects Slack's
4,000-byte budget.
