# Approval taps: answering a worker's prompt from your phone

A worker stopped at an approval prompt used to mean typing an answer into the
coordinator session ("bead: 1"), which meant being at a keyboard with that
session open. Approval taps make the same decision one tap per option on a
phone, with the guards of `quartermaster answer` unchanged. The same links
also answer a worker's `needs_me` question when it is written with
enumerated options (see "needs_me questions" below).

## How it works

```toml
[tap]
enabled = true
devices = ["iphone181"]   # Tailscale node names allowed to tap (`tailscale status`); human-only devices
# port = 8642             # on this machine's Tailscale address only
# tls = true              # opt-in Tailscale HTTPS cert loading & background renewal
# self_host_webauthn = true  # opt-in W3C WebAuthn passkey gate for local /desk access (requires tls = true)
```

Every device listed must be one a human operates and that runs no agents;
see "Devices must be human-only" below.

With `[tap]` on, the ticker also serves a small HTTP endpoint bound to this
machine's Tailscale IPv4 address (never `0.0.0.0`; no tailnet, no listener).
With `standalone = true` the same server runs as its own supervised service
instead; see "Running the web server as its own service" below.

The links it hands out name this machine by its Tailscale MagicDNS name —
`Self.DNSName` from `tailscale status`, trailing dot trimmed, for example
`http://host.example-tailnet.ts.net:8642/tap/<token>` — and fall back to the
Tailscale IPv4 address (`http://100.64.1.2:8642/tap/<token>`) when MagicDNS
is off for the tailnet or the name is empty or unavailable. The same holds for
the Web Inbox URL, the links on inbox pages, and the links carried in events.
The name changes only the host the URLs show: the listener still binds the
IPv4 address alone, and who may connect is decided by the guards in "What
makes a tap TJ's" below, never by the `Host` header (the endpoint has no
`Host` check; a request on the name and one on the address are treated
alike). The host is not part of a link's signature, so a link minted on the
address before links named the MagicDNS host, or one opened with the host
swapped, verifies the same.
When a worker's parsed approval prompt reaches the inbox — after
`prompt_debounce_seconds` (default 90) of it continuously showing, unless
that knob is 0 — the event carries
the prompt's own lines — the actual command, not only the agent's description
of it — and one signed link per option. `quartermaster tap links <bead>`
mints the same links at any time. The coordinator relays the event as it
already relays prompts, so the links reach the phone through the chat app
already in use; nothing new pushes.

Following a link shows a confirm page with the prompt **re-read live from the
worker** and one large button for the linked option. Pressing it answers
through the same code as `quartermaster answer <bead> <choice> --expect
<hash> --by TJ`: the prompt is read again, a changed prompt is refused, the
keys are sent, the wait-for-clear runs, and the bead gets the usual audit
note, extended with the transport and its identity evidence:

```
PROMPT ANSWERED: 1 Yes to Bash command: … [bff9292a] by TJ via tap (device iphone181)
```

The confirm step is deliberate. A bare GET that answered would let a chat
client's link unfurl or prefetch approve a command nobody read, and a
fat-fingered notification tap is one extra press away from releasing
anything. The link is still one tap target per option; the page it opens is
the review, and its button is the answer.

## Tailnet Web Inbox (`/inbox`)

The same Tailscale-bound tap server also hosts a persistent, responsive
**Tailnet Web Inbox & Desk UI / PWA** with zero external dependencies (all
HTML, CSS, JS, PWA manifest, and icon assets are embedded in the binary; see
[docs/desk-web-ui.md](desk-web-ui.md)):

- **`GET /`** redirects to `/inbox` after authentication.
- **`GET /inbox`** renders a responsive desktop, laptop, and mobile PWA
  workspace uniting streaming desk chat (backed by the opt-in background desk
  daemon, degrading cleanly when offline), Needs You decision cards, and
  delegation/fleet visibility, with a manual Refresh button, an opt-in 30s
  auto-refresh toggle, summary counts, and a `Viewing as <operator> from
  <device>` identity footer.
- **`GET /inbox.json`** returns the same live queues, delegations, fleet
  threads, and desk daemon status summary as JSON (keeping tool prompt hashes
  separate from `needs_me` question hashes, and never exposing `tap/secret` or
  desk daemon socket tokens).
- **`/inbox/desk/*`, `/inbox/manifest.webmanifest`, `/inbox/icon.svg`** serve
  the streaming desk chat projection (`/inbox/desk/snapshot`, SSE
  `/inbox/desk/events` with `Last-Event-ID` cursor resume, `POST
  /inbox/desk/messages`, `POST /inbox/desk/rotate`, `POST /inbox/desk/ack`,
  `POST /inbox/desk/reconcile`) and embedded PWA assets. Desk chat strictly
  admits operator messages to the desk daemon and can never approve or answer
  decision cards.
- **`quartermaster tap url`** prints `http://<magicdns-name>:<port>/inbox`
  (for example `http://host.example-tailnet.ts.net:8642/inbox`), or
  `http://<tailscale-ip>:<port>/inbox` when MagicDNS is unavailable, when
  `[tap]` is enabled with a valid `devices` allowlist and Tailscale resolves;
  it fails closed otherwise.

Every route (`/`, `/inbox`, `/inbox.json`, `/inbox/desk/*`,
`/inbox/manifest.webmanifest`, `/inbox/icon.svg`, `/inbox/plan/<digest>`,
`/inbox/distill/<id>/<action>`, `/tap-links/<bead>`, `/events`, and
`/tap/<token>`) enforces the exact same fail-closed auth guard: tailnet source
IP, non-self-host exclusion, `tailscale whois` lookup, explicit membership in
`[tap] devices`, and worker-host exclusion. Any non-tailnet source, failed
`whois`, or disallowed device — including the host machine itself — receives
`403` and is journalled as `TAP REFUSED: …` before any state is read or
touched. Every state-changing browser `POST` (including `/inbox/desk/messages`,
`/inbox/desk/rotate`, `/inbox/desk/ack`, and `/inbox/desk/reconcile`) enforces
same-origin checks (`tapbrowserguard.go`) after authentication and before
reading request bodies or mutating state. `GET` requests never mutate state,
spend nonces, answer prompts, or approve plans.

### On-demand tap links (`GET /tap-links/<bead>`)

Clients on an allowed tailnet device can mint fresh, 15-minute one-time
`/tap/<token>` links on demand for one bead at a live approval prompt or live
`needs_me` question (with or without an `OPTIONS:` block):

- **`GET /tap-links/<bead>`** returns JSON (`bead`, `kind`, `question`,
  `expires`, `links`, plus `free_text: {url, max_chars}` for `needs_me`
  questions) with `Cache-Control: no-store`.
- Every call mints fresh nonces without invalidating earlier sets; the one-use
  nonce spend and live re-read keep answering at-most-once.
- Non-live targets (missing or closed bead, `RUN:` bead, worker already working
  again, answered question, or no parseable prompt/question) return `404` JSON
  `{"error": …}` and mint nothing. There is no listing route.
- Minted URLs are bearer credentials returned only in the HTTP response — never
  written to the inbox, logs, bead notes, or `journal.jsonl` (the journal
  records `TAP MINTED:` with bead, device, and link count only, and refusals as
  `TAP REFUSED:`).

### Cursor-based notification feed (`GET /events`)

Allowed tailnet clients can poll a durable, bounded notification event feed
(`<state>/notify/events.json`, retaining the most recent 500 events) over the
same Tailscale-bound tap server without running a client webhook listener or
managing shared bearer tokens:

- **Auth & method:** Enforces the exact same fail-closed tailnet IP +
  `tailscale whois` + `[tap] devices` guard before reading any state (returning
  `403` JSON `{"error": …}` and journalling `TAP REFUSED:` on refusal, including
  requests from the host machine itself). `GET` only (`405` on other methods);
  strictly read-only (never creates or mutates files). Responses always carry
  `Content-Type: application/json; charset=utf-8` and `Cache-Control: no-store`.
- **Query parameters** (malformed values return `400` JSON `{"error": …}`):
  - `since` (optional non-negative integer, default `0`): return events with
    `seq > since` in ascending `seq` order.
  - `limit` (optional positive integer, default `100`, capped at `500`; values
    `<= 0` or non-integer are rejected with `400`).
  - `event` (optional comma-separated list of known event kinds: `pr_merged`,
    `pr_green`, `pr_ready`, `needs_me`, `blocked`, `worker_blocked`,
    `inbox_runner`; unknown kinds — including synthetic `test` — are rejected
    with `400`).
- **Response schema:**

```json
{
  "version": 1,
  "latest_seq": 42,
  "next_since": 42,
  "has_more": false,
  "truncated": false,
  "events": [
    {
      "seq": 42,
      "version": 1,
      "event": "needs_me",
      "at": "2026-11-25T08:00:00Z",
      "title": "Quartermaster: needs_me",
      "body": "task-12: Approve staging rollout?",
      "inbox_url": "http://host.example-tailnet.ts.net:8642/inbox",
      "items": [
        {
          "bead": "task-12",
          "reason": "needs_me",
          "summary": "Approve staging rollout?",
          "class": 6
        }
      ]
    }
  ]
}
```

- **Cursor & truncation semantics:**
  - `next_since` is the last returned event's `seq` when `events` is non-empty,
    and `latest_seq` otherwise (so a fresh client starting at `?since=0` or a
    client whose cursor fell ahead of a reset state directory syncs cleanly).
  - `has_more` is `true` when additional matching events exist beyond `limit`.
  - `truncated` is `true` when `since > 0` and either `since` predates the
    oldest retained event (`oldest_seq > 1 && since < oldest_seq - 1`) or
    `since > latest_seq`, signaling the client should perform a snapshot sync
    (such as `quartermaster context --compact` or `quartermaster inbox --questions`).
- **Privacy guarantees:** Events inherit the shared `notify.go`/`desktop.go`
  sanitization — secrets, tokens, generic URLs, and signed `/tap/<token>` bearer
  links are never stored or returned. Only the validated non-secret `inbox_url`
  (`/inbox`) is included when `[tap]` is enabled. `items[].class` (`0`–`9`,
  omitted when unset) is extracted for `needs_me` items from live `CLASS:` notes
  or structured question cards so consumers can separate urgent (`class >= 7`)
  from batched notifications without an extra round trip.
- **Local CLI inspection:** `quartermaster notify events [--since <seq>] [--limit <N>] [--event <kinds>] [--json]`
  reads the same local feed file strictly read-only. See
  [docs/notifications.md](notifications.md).

The inbox shows four live queues:

1. **Approval prompts:** blocked workers with a parsed prompt (or pi control
   ask), displaying bead id/title, autonomy level, prompt hash, the **actual
   command/prompt lines**, and fresh server-minted one-time `/tap/<token>`
   links per option (opening the standard confirm+POST page).
2. **`needs_me` questions and structured cards:** split into **Active** (shown
   first: live unparked agent, recent activity within `needs_me_parked_days`
   default 7d, or unsnoozed `CRITICAL:`) vs **Parked / Dormant** (collapsed
   disclosure section with summary count for agentless threads past the
   threshold or explicitly snoozed via `quartermaster snooze <bead> <duration>`;
   emitted under `parked_questions` in `/inbox.json`). Trailing housekeeping
   notes (`AUTO:` handoffs, `likely_stale rejected`, etc.) never hide the real
   question or command:
   - **Structured cards** from `<state dir>/cards/<bead>/question.json` (plus
     optional recent timeline from `<state dir>/cards/<bead>/milestones.jsonl`),
     rendering class badges (`C0`–`C9`, highlighting `C7`–`C9` and `CRITICAL`),
     recommendation callouts, option descriptions, and review cards (IaC
     create/update/replace/delete counts and preview excerpt, PR link, cost
     estimate, plan digest, and workflow run links). Missing, malformed, or
     stale card files fall back cleanly to bead notes.
   - **`QUESTION:` / `OPTIONS:` / `CLASS:` / `CRITICAL:` notes**, minting
     fresh `/tap/<token>` confirm links per option plus a free-text reply link,
     and highlighting detected plan digests or gate plan counts.
   - **Free-text `needs_me` notes** (without an `OPTIONS:` block), minting a
     fresh `/tap/<token>` free-text confirm link (up to 2,000 characters,
     recorded verbatim), and **read-only `RUN:` commands** (with a copyable
     command block, never tappable).
3. **Pending checked execution plans (`plans/<digest>/`):** checked plans
   waiting for TJ approval (`needs_me`, `expired`, or `checked` with
   `pass == false`, excluding `done`/`failed` runs and closed beads), showing
   steps, classes, and IaC preview counts when readable. Clicking **Review &
   Approve Plan** opens `GET /inbox/plan/<digest>` (a read-only review page
   carrying a freshly minted, HMAC-signed, one-time token bound to the exact
   digest, bead, and `tailscale whois` device); submitting `POST
   /inbox/plan/<digest>` verifies signature, expiry, digest, device, and
   atomic one-time nonce consumption before approving the plan via the same
   `--by TJ` path and journalling the approval with device identity.
4. **Ready-to-merge PRs:** read-only list of active threads currently in
   `ready to merge` state with PR link, short head SHA, checks summary,
   review state, autonomy level, and merge class (no unconfirmed merge
   buttons).

All existing `/tap/<token>` links and `quartermaster tap links <bead>`
behavior stay unchanged.

### Read-only unified JSON API (`/v1/*`) and SSE wakeup hints

The same Tailscale-IPv4 tap listener also serves a strictly read-only,
inert `qmp/1` JSON API under `/v1/*` with zero state writes, zero lock
creation, and zero confirmation nonce minting. Every response carries
`Cache-Control: no-store` and `X-Content-Type-Options: nosniff`.

- **Fail-closed auth & explicit self-host exclusion:** Every `/v1/*` request
  authenticates BEFORE route lookup, syntax validation, or storage reads:
  1. Source IP from `RemoteAddr` must be a Tailscale address (forwarded proxy
     headers such as `X-Forwarded-For`, `Forwarded`, and `X-Real-IP` are
     ignored).
  2. `[tap] enabled` must be true, `[tap] devices` non-empty, and
     `<state>/tap/secret` intact on disk.
  3. **Code-level self-host exclusion:** the server resolves its own Tailscale
     IPs and node identity (`tailscale status --json --peers=false` / LocalAPI)
     and refuses any peer matching this host's IP or Tailscale node identity —
     even if the host name appears in `[tap] devices` — failing closed if own
     identity cannot be determined.
  4. `tailscale whois` must resolve an allowlisted device in `[tap] devices`.
  Any failure returns `403` `not_authorized` (`qmp/1` error envelope) and
  journals `TAP REFUSED:` before any storage read.
- **Request ordering:** Auth (`403`) -> Route/Method (`404`/`405`) -> Syntax
  (`400`) -> Lookup (`404`/`503`). Unknown or duplicate query parameters
  (including `actor`, `by`, `since`, `projection`, `diagnostic`) fail with
  `400 invalid_request`.
- **Available read-only routes (`GET` only; `405` with `Allow: GET` on other methods):**
  - `GET /v1/runs` (`?bead=&state=&kind=&active=&limit=&cursor=`): keyset-paginated
    (`limit <= 100`) minimal projection over `<state>/delegations/` and
    `<state>/jobs/` with `authority_grade: "local_store"` and confidential
    `cur1.*` pagination cursors.
  - `GET /v1/runs/{run_id}` (optional `?wait=<=25s`): requires a canonical
    `run_id` ONLY (`run-g-<12hex>`, `run-v-<64hex>`, or reserved `run-a-<32hex>`);
    bare legacy IDs and short hex prefixes fail with `400 invalid_request`
    before any storage read. Corrupt store records fail closed with `503
    unavailable` (`code: "corrupt_record"`, never coercing state or exposing
    counts/paths).
  - `GET /v1/events` (`?cursor=&kinds=&audience=&bead=&limit=&wait=<=25s`):
    confidential `cur1.*` polling and bounded long-poll over the sequenced event
    log, plus `Accept: text/event-stream` (`Last-Event-ID: cur1.*`) SSE wakeup
    hints. SSE is a non-durable wakeup hint only; clients resume from their last
    processed cursor on disconnect. On the PostgreSQL store the log also
    carries `task.*` events for the `operator` audience, written by the task
    tables in the transaction that makes the change: `task.created`
    (`status`, `parent`), `task.status_changed` (`from`, `to`, `fields`),
    `task.updated` (`fields`, the names of the columns that changed),
    `task.note_added` (`seq`, `actor`), `task.label_added` /
    `task.label_removed` (`label`) and `task.dep_added` / `task.dep_removed`
    (`depends_on`, or `external: true`, and `type`). They carry identifiers
    and field names only, never a title, a description or a note body. They
    are a 30-day window, pruned hourly by the ticker; the task tables remain
    the record. Narrow a poll with `kinds=` or `audience=` to leave them out.
    Worker event streams (`qm_events_poll` under a worker profile) never
    carry them. The decision ledger (`qm_core.decisions`, migration 13)
    writes `decision.opened`, `decision.answered` and `decision.withdrawn`
    the same way, in the transaction that changes the row, with the
    decision's ID, kind, class, state and who answered: never the question
    or the answer text. They carry no answer receipt, so a suspended worker
    never resumes on one.
  - `GET /v1/decisions` (`?bead=&state=&limit=&cursor=`) and
    `GET /v1/decisions/{id}` (`dec-<12hex>` only): strictly read-only
    `legacy_note_unverified` projection with `answerable_via_v1: false` and
    **zero confirmation nonce minting**.
  - `GET /v1/signals`, `GET /v1/leases`, `GET /v1/obligations`: read-only
    minimal projections with `cur1.*` pagination (`RUN:` obligations expose only
    `command_digest`, never executable command text).
- **No write routes:** `/v1` is read-only. `POST /v1/runs` returns `405`,
  and `POST /v1/runs/{run_id}/cancel`, `POST /v1/decisions/{id}/confirm` and
  `POST /v1/decisions/{id}/answer` are not registered (`404` after auth). The
  held write routes needed the retired `authoritative_v2` authority and are
  gone; `[tap] v1_decision_answer_enabled`, `v1_remote_runs_enabled`,
  `v1_remote_run_allowed_verbs` and `v1_remote_run_policies` are retired and
  fail config loading if set.
- **Minimal default projection & confidential cursors:** `/v1/*` responses never
  emit `/tap/<token>` URLs, credential URLs, raw host filesystem paths,
  operator free text, or foreign/global sequence counts (non-secret `/inbox`
  `review_url` only). Cursors (`cur1.*`) are AEAD-encrypted with a dedicated
  cursor key separate from `tap/secret`, capped at `<= 10m` TTL, and bound to
  the caller device, revocation generation, stream, projection, filter, lineage,
  and epoch (`400 cursor_invalid`, `403 not_authorized` on cross-device/revoked
  cursors, `410 cursor_expired` with `resnapshot_required: true` on expiry,
  eviction, or epoch change).
- **Mid-wait & mid-SSE revocation:** Long-polls (`?wait=`) and SSE streams
  re-check live `[tap]` policy, `tap/secret`, self-host exclusion, `whois`
  identity stability, and revocation generation on every wake and tick
  (`<= 5s`). Revoked waits return `403` and revoked SSE streams emit zero
  further bytes, journal `TAP REFUSED:`, and close immediately.

## What makes a tap TJ's

A tap changes something only when all of these hold, checked in this order —
a failure at any step spends nothing and is journalled (`TAP REFUSED: …` in
`journal.jsonl`):

1. **Signature.** The link is `kind | bead | prompt-or-question hash |
   option | expiry | nonce`, HMAC-signed with a key quartermaster generated
   into the state dir (`tap/secret`, mode 0600). Deleting that file revokes
   every link. Links live 15 minutes.
2. **Tailnet source.** The request arrived from a Tailscale address
   (100.64.0.0/10 or the tailnet IPv6 range). The listener binds the tailnet
   address, so LAN requests cannot even connect; this check also keeps a
   future non-tailnet bind from accepting them.
3. **Allowed device.** `tailscale whois` names the source node, and it must
   be in `[tap] devices`, a list of human-only devices (next section). This
   is the identity proof, and it is what a leaked link does not survive:
   links sit in the inbox event on this machine, where
   a worker could in principle read one — but a tap from this machine is the
   wrong device and is refused before anything is spent.
4. **One use.** The nonce is spent atomically before the answer is attempted;
   a replay is refused. Refusals in steps 1–3 happen before the nonce is
   spent, so a refused attempt by anyone else does not burn TJ's link.
5. **Same prompt.** The answer path re-reads the worker's screen and refuses
   when the prompt's hash differs from the link's, exactly as `--expect`
   does. A tap for a prompt that changed, cleared, or was answered another
   way changes nothing. A question tap re-reads the bead instead: it must
   still be `needs_me`, still end in the same question hash, and its worker
   must not already be working again.

A tap answers as TJ (`--by TJ` semantics): it is not gated by the bead's
autonomy level or the class of the command it releases, because it *is* TJ
deciding, with the command in front of him. Coordinator answers keep their
class gate; nothing about `quartermaster answer` changes.

## Devices must be human-only

Step 3 is a precondition on the config, not something the request can
prove: a request from a listed device is taken as TJ. So every entry in
`[tap] devices`, and in `exclusive_non_agent_devices` (the subset attested to
be in TJ's exclusive, non-agent custody), must be a device a human operates
and that runs no agents. Any node that runs agents can send a request from
its own tailnet address, and listing it lets those agents tap as TJ.

Two kinds of agent node are refused by quartermaster itself:

- **This machine** is refused at request time by the tap's self-host
  exclusion (its own tailnet addresses and node identity), on every route,
  even if its name is listed.
- **Remote worker hosts** (`[hosts.<name>]`) are refused by config
  validation when the host names its tailnet node:

  ```toml
  [hosts.server]
  machine = "server"
  ssh = "server.local"
  tailnet_node = "build-box"   # its Tailscale node name or MagicDNS name
  ```

  A `[tap] devices` or `exclusive_non_agent_devices` entry naming that node
  fails validation, whether the host is enabled or not (disabling a host
  stops dispatch, not what its node runs) and whether `[tap]` is on or not.
  The check runs when the config loads, and again before the tap listener
  starts, before `quartermaster tap links` mints and before `quartermaster
  tap url` prints, so a refused list never goes live. Nodes compare by short
  name with the same case folding the tap uses to match a `tailscale whois`
  node against `[tap] devices`, so any entry the tap would accept for the
  host's node is refused: with `tailnet_node = "build-box"`, the entries
  `build-box`, `Build-Box`, `build-box.example-tailnet.ts.net` and
  `build-box.other-tailnet.ts.net.` are all refused, and `build-box-2` is
  not. `tailnet_node` takes an ASCII node name only: an address (or an
  address-like name whose last label is all digits), `user@`, a port or a
  scheme is a config error, and `local` takes none.

What static config cannot establish:

- **A host's node, unless `tailnet_node` says it.** `ssh` targets
  (`user@address`, `.local` names, IPs, `ssh_config` aliases, even a
  MagicDNS name), the herdr `machine` label and the `[hosts.<name>]` key are
  connection details and display labels, not node identities, and
  validation never infers a node from them. A host without `tailnet_node`
  is not checked; set it on every worker host that is on the tailnet.
- **Whether a name is true.** Validation does no network lookup (no
  `tailscale status` or `whois` at load), so it cannot tell whether
  `tailnet_node` is the node the host really is, or follow a rename.
- **Whether any other device runs agents.** A laptop running an agent, or a
  tablet someone else uses, passes validation. Passing proves only that no
  listed device is a configured worker host's node; keeping the lists
  human-only remains TJ's attestation, as `exclusive_non_agent_devices`
  already is.
- **Edits picked up live.** The running tap server re-reads `[tap]` on
  every `/v1/*` request so that a removed device or `enabled = false` takes
  effect at once. That re-read covers `[tap]` alone and does not repeat this
  check, so a device added while the ticker runs is live on `/v1/*` before
  any load has checked it. Add devices with the ticker stopped
  (`quartermaster ticker stop`, edit, `quartermaster ticker start`): every
  config load, the ticker's included, refuses a list that names a worker
  host's node, so the tap never starts with it. With `standalone = true` the
  server is its own process, so stop that one instead (`systemctl --user stop
  quartermaster-tap.service`, edit, `systemctl --user start
  quartermaster-tap.service`).

## Transport decision

Three ways to put the option buttons on a phone were compared against what
this machine already runs (observed 2026-11-22: Tailscale up, an iPhone on
the tailnet, no `ntfy`, no Slack digest configuration):

| | Phone experience | Identity proof | Public listener | New always-online pieces |
|---|---|---|---|---|
| **Signed one-time links on a tailnet endpoint (chosen)** | Any browser; links ride the chat already used | HMAC link + `tailscale whois` device | No: tailnet address only | None: the ticker hosts it |
| Slack interactive components | Native buttons in Slack | Slack user id + request signing | Slack must reach the handler: a public request URL, or a Socket Mode websocket held open | A Slack app with interactivity, tokens, and that socket or a tunnel; Slack is not configured here at all today |
| ntfy action buttons | Native buttons in the ntfy app | Whatever the action URL itself proves — still this design's token | No, if the action URL is the tailnet endpoint | An ntfy server (or ntfy.sh) and a new phone app; it is a carriage for these same links, not an alternative to them |

Slack interactive loses on reachability: its button presses are webhooks from
Slack's cloud, so something public (or a new outbound socket daemon with app
tokens) must exist to receive them, for a chat this setup does not currently
use. ntfy loses as a *starting point* rather than as an idea: its action
buttons would still call an endpoint that has to authenticate the tap, so
the endpoint and token are needed either way — ntfy becomes a possible
future carriage for the same links, alongside the coordinator relay, without
changing anything here.

## Coverage, said plainly

Taps exist only for prompts quartermaster can parse: Claude Code and Codex
approval menus (and folder-trust), and a pi worker's ask over its control
socket. **Muse workers are not covered yet**: the parser does not recognize
Muse TUI approval prompts (it reports "no prompt showing"), so a blocked muse
worker produces the same generic "waiting at an approval or question prompt"
inbox item as before, with no links. Covering muse needs a captured muse
prompt screen as a parser fixture; once `parsePrompt` returns the prompt,
taps cover it for free, since they key off the parsed prompt and its hash.

`needs_me` questions are covered both with and without an `OPTIONS:` block
(see below); `RUN:` command beads stay read-only and never get taps. Tool
approval prompts keep enumerated answers only.

Prompts on remote worker hosts work the same as local ones: the answer path
reads and keys the worker wherever it runs, and only the endpoint's machine
needs the tailnet address.

## needs_me questions

A worker that needs a decision with enumerable options writes its question
as one note (workers are briefed on this form):

```
QUESTION: Ship to all regions or one first? Recommendation: 2 — one region
first, because the new alerts are unproven.
OPTIONS:
1. All regions at once
2. One region first, then the rest
CLASS: 7 — production rollout
```

The `CLASS:` line is the one a `needs_me` question already carries, and may
sit among the question lines instead of after the options; a `CRITICAL:`
line immediately before `QUESTION:` stays part of the question. The ticker
parses only the **last** such block, and only while nothing but an optional
`CLASS:` line follows it — any later note is the thread moving on, and the
block is history. `RUN:` beads never get question taps. When the block is
live, the bead's needs-you inbox item carries the question and one signed
link per option, like a prompt's; `quartermaster tap links <bead>` mints
the same links when no approval prompt is showing. The coordinator's
context shows the question and its options.

A question tap goes through the same endpoint and the same five checks; the
link's hash is taken over the question's lines, its options (empty when there
is no `OPTIONS:` block) and its class, and binds it to that question instance.
The confirm page shows the question re-read from the bead alongside a free-text
field (up to 2,000 characters, counted in runes). Three submissions are valid
for a question with options — an option alone, free text alone, or an option
with free text — and free-text-only questions show a single text area and
submit button. Over-limit or empty free-text submissions are refused before the
nonce is spent so the user can edit and resubmit on the same link. Free text is
recorded verbatim (stripping at most a single trailing newline added by form
submission). Pressing the button does what the coordinator does when TJ answers
in the coordinator session, in this order:

1. Notes the answer on the bead —
   `NEEDS_ME ANSWERED: 2 One region first… to Ship to all regions… [hash] by TJ via tap (device iphone181)`
   (or with `: <text>` appended for option+text, or `NEEDS_ME ANSWERED: free text to … [hash] by TJ via tap (device iphone181): <text>` for free text alone) —
   and journals it.
2. Returns the bead to `in_progress`.
3. Prompts the worker with the answer — option and verbatim text together —
   (over its control socket when it has one), so the tap, not a later
   coordinator message, unblocks it.

The stale guards are the needs_me analogues of a changed prompt: the tap is
refused when the bead has left `needs_me`, when the question's hash has
changed (the worker edited or re-asked it), or when the worker is already
working again — it may have its answer another way, and that is the state
in which the ticker resumes it on its own. A worker at rest is prompted; a
worker blocked at an approval prompt, or one that is no longer running, is
never typed into — the answer stands on the bead, a follow-up note says it
was not prompted, and the result page says so too.

As with prompts, a tap is TJ deciding, so it is not gated by the bead's
autonomy class; the `CLASS:` line is shown on the confirm page (as part of
the question) so the decision is made with the class of what each option
authorizes in view. That includes `CRITICAL:` questions: they are reserved
for TJ, and a tap *is* TJ. The coordinator's own rules for answering
`needs_me` questions are unchanged.

## Opt-in Tailscale HTTPS (`tls = true`)

By default, `[tap]` serves plain HTTP on this machine's Tailscale IPv4 address
(unchanged). Setting `tls = true` under `[tap]` enables opt-in HTTPS on the
same Tailscale-bound listener (never `0.0.0.0`, minimum TLS 1.2):

```toml
[tap]
enabled = true
devices = ["iphone181"]
tls = true
# tls_domain = "host.example-tailnet.ts.net"  # optional; defaults to Tailscale CertDomains[0]
# tls_cert_file = "/path/to/fullchain.pem"    # optional explicit PEM pair (skips Tailscale cert fetch)
# tls_key_file = "/path/to/privkey.pem"
```

- **Automatic Tailscale cert loading & renewal:** When `tls_cert_file` and
  `tls_key_file` are unset, Quartermaster discovers the host's Tailscale
  certificate domain from `CertDomains` in Tailscale LocalAPI
  (`/localapi/v0/status?peers=false`, falling back to `tailscale status --json`),
  fetches the certificate and private key via LocalAPI
  (`/localapi/v0/cert/<domain>?type=pair`, falling back to `tailscale cert`),
  caches them atomically with mode `0600` under `<state>/tap/tls/`, validates
  the keypair, hostname, and expiry, and renews/hot-swaps the certificate in
  memory automatically before expiration (within 14 days of expiry) without
  restarting the listener.
- **Linux non-root `tailscaled` permission:** On Linux, `tailscaled` only
  serves `/localapi/v0/cert/...` to non-root callers when `TS_PERMIT_CERT_UID`
  is set in `/etc/default/tailscaled` (for example `TS_PERMIT_CERT_UID=<user>`,
  followed by restarting `tailscaled`). Alternatively, provision files with
  `sudo tailscale cert` and point `tls_cert_file` and `tls_key_file` at them;
  Quartermaster hot-reloads those files periodically when updated on disk.
- **Fail-closed startup:** When `tls = true` and a valid certificate cannot be
  fetched, loaded, or matched to `tls_domain`, the tap server refuses to start
  and never falls back to plaintext HTTP.
- **Consistent `https://` URLs:** With `tls = true`, `quartermaster tap url`,
  `quartermaster tap links`, `/tap-links/<bead>`, `/desk`, and `/events`
  (`inbox_url`) all emit `https://<tls_domain>:<port>/...`.
- **Same-port HTTP-to-HTTPS redirect:** When `tls = true`, the listener peeks
  the first byte of each accepted TCP connection off the accept loop with
  bounded concurrency and short deadlines so slow or stalled clients cannot
  block `Accept()` or leak goroutines. TLS ClientHello connections (`0x16`)
  proceed unchanged into the TLS `http.Server` (`TLS >= 1.2`). Plaintext HTTP
  traffic on the same port is handled by a dedicated minimal redirect server
  (`Connection: close`, keep-alives disabled, never entering the main HTTPS
  mux):
  - Enforces the exact live Tailnet peer allowlist (`[tap] devices`,
    worker-host exclusion, `tap/secret` check) and self-host WebAuthn passkey
    gate (`self_host_webauthn = true` with at least one active enrolled
    passkey) **before** any redirect; unauthorized, non-tailnet, revoked, or
    ineligible self-host peers receive `403 Forbidden` with no `Location`
    header.
  - Redirects only browser `GET` and `HEAD` requests using `307 Temporary
    Redirect` (non-permanent, so toggling `tls = false` later does not poison
    browsers with permanent redirects) to the server's own canonical
    `https://<tls_domain>:<port>` base, ignoring `Host`, `X-Forwarded-*`, and
    `Forwarded` headers and rejecting protocol-relative (`//`), backslash
    (`/\`), dirty-segment, and control-character paths with `400 Bad Request`
    and no `Location` header.
  - Refuses non-`GET`/`HEAD` methods (`POST`, `PUT`, `PATCH`, `DELETE`, etc.)
    and `/v1/*` API paths with `426 Upgrade Required` and no `Location` header,
    without reading request bodies, reading or setting cookies, or dialing the
    desk daemon.
- **HSTS on HTTPS responses:** While `tls = true`, HTTPS responses include
  `Strict-Transport-Security: max-age=31536000` (without `includeSubDomains` or
  `preload`) so browsers automatically upgrade subsequent `http://` visits on
  the same host and port. Plaintext HTTP responses and `tls = false` never emit
  HSTS.

## Per-choice passkeys on authorized phones

In local-store mode, create a structured question with `card ask --require-passkey`
(or `"require_passkey": true` in its input JSON) to require a fresh passkey for
**every supported answer to that revision**, including text-only replies. The
CLI, Board, automated responders and queued answer jobs cannot supply that
proof; they leave the marked question unanswered. Ordinary questions retain
their existing answer paths and show **Device-only confirmation** on an allowed
phone. This does not add a login, remote enrollment or chat permission.

**Prerequisites:** Use the reviewed version for both card creation and the
serving ticker, HTTPS on the configured tap hostname, an already authorized
human-only device, and an active operator credential for that RP available to
Safari (for example an operator-enrolled synced passkey). Enrollment remains
the interactive self-host ceremony [below](#enrolling-listing-and-revoking-passkeys);
there is no enrollment or unlock step on the phone. An unlock cookie is not
proof for a choice. If verification is unavailable, do not switch to HTTP or
reissue the decision without the requirement.

**Real-device acceptance, after a separately reviewed install:** Use a new,
harmless test task, not an outstanding operator request:

```sh
quartermaster card ask <new-test-task> --require-passkey --class 0 \
  --question 'Which sample color?' --option Red --option Blue
```

1. In iPhone Safari, open Desk over HTTPS and open that question. Check the
   live wording and **Per-choice passkey** notice. Choose Blue and optionally
   add a test note. Preparing the choice does not answer it.
2. Tap **Verify with passkey: Answer 2. Blue** and complete user verification.
   **Change answer** or canceling the passkey sheet does not submit.
3. Confirm the test task has exactly one answer for option 2, with the expected
   text, revision, phone name, and verified credential fingerprint. Do not
   export the note, link, or credential data. The repository tests exercise
   the browser flow and a virtual authenticator offline, not physical Safari.

The required revision is part of the signed question hash, including a new
issuance ID even on identical wording. The one-use challenge binds the link,
revision, actual choice, normalized text and authenticated device; verification
checks the exact HTTPS origin, RP, UP and UV before spending the link. The
final submit rereads the live question. Losing a cached structured card or
omitting a form field cannot turn a required question into a device-only one.
Answers commit against the stored `needs_me` revision. PostgreSQL appends the
answer and changes status in one transaction; legacy bd requires revision-guarded
updates. If its guarded append succeeds but the subsequent guarded status change
conflicts, the saved note stays on its original revision and no worker is prompted.
A store that cannot confirm the revision must not report a successful answer.
This is an answer policy, not an OS or database privilege boundary. It cannot
attest arbitrary edits or status changes by a principal who can
administer the task store, or authorize separate prompts, plans or workflows
on the same task. Keep existing administrative controls; do not serve
outstanding required cards with an older binary that predates the policy.

## Opt-in self-host W3C WebAuthn passkey gate (`self_host_webauthn = true`)

By default, requests originating from the host machine itself are strictly
refused on every route because local agents share the host's tailnet IP.
Opt-in W3C WebAuthn passkey mode allows the operator to open `/desk` from a
browser or desktop web app on the same host by proving human presence with an
enrolled passkey (such as a Bitwarden passkey, YubiKey, or platform
authenticator):

```toml
[tap]
enabled = true
devices = ["iphone181"]            # optional when self_host_webauthn = true; remote devices keep working over HTTPS
tls = true
self_host_webauthn = true
# self_host_webauthn_rp_id = ""    # optional; defaults to the TLS hostname
# self_host_webauthn_session_ttl = "8h"   # bounded between 1m and 24h
# self_host_webauthn_require_uv = false   # set true to require PIN/biometric User Verification (UV)
```

### Fail-closed boundaries

- **HTTPS required:** `self_host_webauthn = true` requires `enabled = true` and
  `tls = true`. Self-host requests fail closed (`403`) whenever
  `self_host_webauthn` is false, `tls` is off, the request did not arrive over
  TLS, or zero active passkeys are enrolled.
- **Remote device authentication:** Listed remote human-only `[tap] devices`
  continue authenticating over HTTPS via `tailscale whois` without needing a
  passkey for viewing; passkey-required question cards add verification when answering. When `self_host_webauthn = true`, `devices` may also be left empty
  if only local passkey access is desired.
- **Headless routes stay non-self-host:** `/v1/*`, `/tap-links/*`, and
  `/events` never accept self-host requests, even when `self_host_webauthn` is
  enabled.

### Enrolling, listing, and revoking passkeys

Passkey enrollment and revocation require an interactive operator terminal
(TTY) and are refused under `QUARTERMASTER_LAYER=exec` (Layer 2):

```sh
quartermaster tap passkey enroll --label "Bitwarden" [--ttl 5m]
quartermaster tap passkey list [--all] [--json]
quartermaster tap passkey revoke <credential-id-or-prefix>
```

1. `quartermaster tap passkey enroll` asks for interactive confirmation, writes
   an enrollment ceremony record to `<state>/tap/enroll_ceremony.json` (mode
   `0600`) containing only `SHA-256(code)` (never the raw one-time code, capped
   at 5 failed attempts), and prints a short-lived HTTPS URL
   (`https://<tls_domain>:<port>/desk/auth/enroll#code=...`) for the browser
   (the page scrubs `#code=` from browser history immediately).
2. Completing the browser passkey prompt verifies the W3C WebAuthn attestation
   object (`ES256`/P-256, `EdDSA`/Ed25519, or `RS256` >= 2048-bit) and stores
   only the **public key and metadata** in `<state>/tap/passkeys.json` (mode
   `0600`). Private keys never leave the authenticator.
3. `quartermaster tap passkey revoke <id-or-prefix>` marks the credential
   revoked in `passkeys.json` and immediately invalidates any active in-memory
   sessions and live `/desk/events` SSE streams bound to that passkey.

### Ephemeral session vs. fresh per-approval hard wall

- **Unlock session (read + Desk Chat only):** Unlocking `/desk` with a passkey
  sets an ephemeral, in-memory-only cookie `__Host-qm_desk_session`
  (`Secure; HttpOnly; SameSite=Strict; Path=/`). Session tokens are never
  written to disk and vanish on server restart, clicking **Lock** (`POST
  /desk/auth/logout`), TTL expiry, or passkey revocation.
- **Fresh per-decision assertions (`[tap] passkey_per_decision`):** This is
  a deliberate loosening of the old hard wall, made at the operator's
  request. With `"critical"` (the default) the unlocked session alone
  answers routine decisions from this machine: an ordinary prompt answer or
  needs_me answer, a plan or distill proposal below class 8, an
  acknowledgement, a note, an autonomy change below level 8 without a lease,
  and the `/desk/actions` verbs DISPATCH, HOLD, RESUME, STOP, STATUS and
  CREATE_TASK. These still need a fresh assertion: a CRITICAL question, a question with no class (unknown impact counts as
  class 9), or any class 8 or 9 decision (a question's CLASS, a plan's or proposal's class, a
  standing or countdown prompt grant), a card created with
  `--require-passkey` (from every device, never relaxed), an autonomy change
  to level 8 or 9 or any lease, the `/desk/actions` verbs MERGE, SET_LEVEL,
  AUTONOMY_OFF and AUTONOMY_ON, and closing a task. The server decides from
  the live decision, never from the request, and the confirmation form or the
  assertion-options reply (`{"needs_passkey": false}`) tells the page when no
  ceremony is needed. An assertion that is sent anyway is always verified,
  and a `passkey_per_decision` value other than `critical` or `session` (for example a
  typo picked up by a live config reload) reads as `all`.
  Nothing else changes: tailnet and device authentication, the unlocked
  session (a locked or expired one is refused), same-origin and CSRF headers,
  the one-time signed nonce with its TTL and target binding, `--expect` hash
  checks and the autonomy dial. Remote allowlisted devices are unchanged.
  **To restore the previous behaviour, set `passkey_per_decision = "all"`
  under `[tap]`**, which brings back the wall described next.
- **One passkey per session (`"session"`):** The loosest setting, chosen
  explicitly by the operator. The passkey that unlocks the session is the
  only one asked for until the session ends: its TTL expires
  (`[tap] self_host_webauthn_session_ttl`, default 8h) or you click
  **Lock**. Every kind `"critical"` keeps behind a fresh assertion (CRITICAL
  and class 8 or 9 decisions, standing or countdown prompt grants, level 8
  or 9 and leases, MERGE, SET_LEVEL, AUTONOMY_OFF, AUTONOMY_ON and close)
  goes through on the unlocked session alone. Two things do not change: a
  card created with `--require-passkey` still needs its own assertion, and
  an assertion that is sent anyway is still verified. A locked or expired
  session is refused, and remote allowlisted devices are unchanged. To go
  back, set `passkey_per_decision = "critical"` (or remove the key) or
  `"all"`; the server reads `[tap]` on every request, so the change applies
  without a restart.
- **Fresh per-approval hard wall (`"all"`):** A session cookie **never**
  authorizes an approval on its own. Every self-host approval POST
  (`/tap/<token>`, `/desk/plan/<digest>`, `/desk/distill/<id>/<action>`, and
  `/inbox/*` aliases) requires a fresh, single-use, session-bound,
  target-bound WebAuthn assertion minted via `POST
  /desk/auth/assertion/options`. The signed
  challenge binds the exact target (bead, prompt/question hash, selected option,
  normalized free-text SHA-256, plan digest, or distill proposal ID/action/reason
  hash), and the server verifies RP ID, exact `https://` origin,
  `clientDataJSON.type == "webauthn.get"`, `crossOrigin == false`, `UP` (and
  `UV` when `self_host_webauthn_require_uv = true`), cryptographic signature,
  and monotonic `signCount` for hardware/counter authenticators before spending
  any tap nonce.
- **Audit notes:** Self-host approvals include both device and passkey identity
  in bead notes and `journal.jsonl`, for example:
  `PROMPT ANSWERED: 1 Yes ... by TJ via tap (device workstation, passkey Bitwarden [a1b2c3d4e5])`.

## Running the web server as its own service

By default the tap server lives inside the ticker, so restarting the web UI
restarts the automation loop, and the reverse. `standalone = true` separates
them: the ticker leaves the listener alone, and a supervised user service
runs `quartermaster tap serve`.

```toml
[tap]
enabled = true
standalone = true
```

To switch a running machine over:

```sh
# 1. set `standalone = true` under [tap] in config.toml
quartermaster tap service install    # refuses unless enabled and standalone are both true
quartermaster ticker stop            # the running ticker read the old value and still holds the listener
quartermaster ticker start
quartermaster tap service status
```

The service retries every 5 seconds until the listener is free, so the order
of the install and the ticker restart does not matter. From then on, restart
the web server alone with `systemctl --user restart quartermaster-tap.service`
(or by running `quartermaster tap service install` again, on either
platform), for instance after installing a new build; the ticker and its
workers are not touched. To switch back:

```sh
quartermaster tap service uninstall
# set `standalone = false` (or delete the line), then
quartermaster ticker stop
quartermaster ticker start
```

`install` refuses unless `[tap]` has both `enabled = true` and
`standalone = true`, so there are never two servers fighting for the
listener. `status` reports whether the service is installed and active and
whether the config agrees with it, and warns when it does not: the service
installed with `standalone = false` (the ticker would start a second server),
or `standalone = true` with no service (nothing serves `/desk`).

- **Linux (`systemd --user`):** writes
  `~/.config/systemd/user/quartermaster-tap.service` and a
  `quartermaster-tap.service.d/quartermaster.conf` drop-in, then enables and
  restarts the unit (`--no-start` only writes the files). The unit has
  `Restart=on-failure` with `RestartSec=5s` and no start limit, so a tailnet
  that comes up late, or a port still held, is retried until it works rather
  than logged once and given up on. `tap serve` exits 0 on `SIGTERM`, so a
  stop stays stopped. With `[tap] enabled = false` or `standalone = false`
  the service's `tap serve` logs that it has nothing to serve and exits 0 as
  well, so the unit stops instead of failing every 5 seconds or fighting the
  ticker for the listener; after fixing `[tap]`, start it again with
  `quartermaster tap service install`. Logs go to the journal
  (`journalctl --user -u quartermaster-tap -f`), no longer to `ticker.log`.
  Run `loginctl enable-linger "$USER"` to keep it up across logouts.
- **macOS (`launchd`):** writes and loads
  `~/Library/LaunchAgents/com.travisjeffery.quartermaster.tap.plist`
  (`KeepAlive.SuccessfulExit = false`, `ThrottleInterval = 5`), logging to
  `~/Library/Logs/quartermaster-tap.log`.
- **Workers it resumes outlive it.** An answer given on `/desk` to a stopped
  headless worker resumes that worker as a detached child of the server. The
  unit therefore sets `KillMode=process` (the LaunchAgent,
  `AbandonProcessGroup`), so restarting the web server never kills a worker.
- **Environment.** The server, and a worker it resumes, runs with the
  service's environment, not your shell's: the `PATH` and the `BEADS_DIR`,
  `QUARTERMASTER_CONFIG_DIR`, `QUARTERMASTER_STATE_DIR` and
  `QUARTERMASTER_STORE` values that `install` recorded, exactly as described
  for the [ticker service](commands.md#running-the-ticker-as-a-service). Run
  `quartermaster tap service install` again to refresh them.

What does not change: it is the same server, with the same routes,
authentication and headers. It still re-reads `[tap]` from `config.toml` each
time it authenticates a request (a removed device or `enabled = false` takes
effect at once, with no restart of anything), still checks the signing secret
on disk every time, and the ticker still mints the links it puts in inbox
events from that same secret. The two processes share nothing in memory: everything `/desk`
shows comes from the task store and the state directory, at most as stale as
its 3-second snapshot cache, as it already was. On the file store a `/v1`
long-poll or event stream notices an event the ticker wrote on its next poll
(15 ms, or the 2-second stream tick) instead of being woken in-process; on
PostgreSQL both are woken by `LISTEN` as before. Settings outside the live
`[tap]` policy (`port`, `tls`, and the rest of `config.toml`) are read when
the server starts, as they were when the ticker started: restart
`quartermaster-tap.service` after changing them, and after deleting the
signing secret, wherever this page says to restart the ticker for the
server's sake.

## Rollback and failure modes

- **Off switch:** set `[tap] enabled = false` (or delete the section) and
  restart the ticker (with `standalone = true`, run `quartermaster tap service
  uninstall` instead). No listener, no `/inbox` or `/desk`, no links minted, and
  `quartermaster tap links` / `quartermaster tap url` refuse. Outstanding
  links die with the listener.
- **Disable self-host WebAuthn or TLS independently:** set
  `self_host_webauthn = false` to restore strict self-host refusal immediately
  (checked live on every request), or revoke individual credentials with
  `quartermaster tap passkey revoke <id>`. Set `tls = false` and restart the
  ticker to return to plaintext tailnet HTTP (if `self_host_webauthn` is also
  disabled); same-port HTTP redirects use temporary `307` status codes, though
  browsers that previously visited over HTTPS may remember the host's HSTS
  policy (`max-age=31536000`, host-only without `includeSubDomains`/`preload`)
  until cleared.
- **Revoke everything now:** delete `~/.local/state/quartermaster/tap/secret`;
  every outstanding link's signature stops verifying. A new key is made on
  next use.
- **Ticker keeps ticking:** a tap bind failure (Tailscale down, port taken)
  is logged once at ticker start and the ticker runs without taps. With
  `standalone = true` the service retries every 5 seconds instead.
- **Phone off the tailnet** (VPN off, another tailnet): links simply do not
  connect. Nothing falls back to a public address.
- **Phone not using Tailscale DNS:** the MagicDNS name does not resolve on
  a device whose Tailscale client has "Use Tailscale DNS" turned off. Turn
  it on, or open the same path on the IPv4 address
  (`http://<tailscale-ip>:<port>/…`): the host is not signed, so the link
  still verifies there.
- **Audit:** answered taps are journalled like every prompt answer; refused
  taps are journalled as `TAP REFUSED` with the bead (when the signature
  verified) and the reason. `tap/used.json` holds spent nonces until their
  links would have expired.

## Threat model, in one paragraph

The endpoint is reachable only from devices on TJ's tailnet. Another tailnet
device holding a link (say a laptop) is refused by the device allowlist. A
worker on this machine is refused the same way, which is the case that
matters, since workers can read the inbox. A worker on a remote worker host
is refused only while its node stays out of `[tap] devices`, which is why
the list must stay human-only (validation refuses a host's configured
`tailnet_node`). What this does not defend against is the standing
advisory limit: an agent running as the same OS user on this machine can
read `tap/secret`, modify local files such as `config.toml` or
`<state>/tap/passkeys.json`, or invoke local CLI commands outside Layer 2 —
until Quartermaster runs under a separate OS privilege boundary. With
`self_host_webauthn = true`, no session tokens, raw enrollment codes, or
private passkey material are ever written to disk (sessions live strictly in
process memory, `enroll_ceremony.json` stores only a SHA-256 hash, and
`passkeys.json` stores only public keys), so a read-only local process cannot
unlock `/desk` or forge a per-approval assertion; removing the same-OS-user
write surface remains a separate OS-isolation boundary. The prompt text a tap
page renders is screen text the agent controls; it is HTML-escaped, and the
page takes no action without a press (and, on self-host, a fresh WebAuthn
passkey assertion).
