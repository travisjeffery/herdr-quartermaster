# Tailnet Desk Web UI & PWA (`/desk`)

The Tailnet Desk Web UI (`/desk`) is a responsive desktop, laptop, and mobile
Web UI / PWA embedded directly inside the `quartermaster` binary with zero
external CDN, font, script, or stylesheet dependencies. `/desk` serves
**[the desk](desk.md)**: one keyboard-first page to clear what only you can
decide, track work by task, and talk to the desk agent, behind the existing
Tailscale-bound tap server. `quartermaster tap url` prints its authenticated
URL.

## Responsive layout & PWA support

The page has three zones: a navigator (decisions, then every open task by
whose move it is), a focus pane for the selected item, and the desk chat. The
top bar keeps the automation picture in view (global level, calls waiting on
you, tasks working, shipping, waiting and idle, steps that ran without you).
Under 1180px the focus pane and the chat share the right side; under 760px
the page shows one zone at a time, with **Queue**, **Detail** and **Desk**
tabs at the bottom. The page is installable as a PWA
(`/desk/manifest.webmanifest`). [The desk](desk.md) describes each zone, the
keyboard shortcuts and the chat.

Nothing navigates away. Picking an answer highlights it, and the bar under
the answers says what `Enter` (or **Confirm**) will do. Confirming first
re-reads that exact signed decision link, plan, or proposal, then posts
through the same target-bound passkey and one-time-token checks as the
standalone confirmation page; a passkey session signs the exact answer in a
strip at the bottom of the focus pane. Task detail, notes, closing a task
(`POST /desk/close`) and task autonomy open in the same pane. Direct
confirmation-page and task-page links remain the fallback for notifications
and no-JavaScript use.

## Desk Web UI, API, and backwards-compatible `/inbox` routes

The primary Web UI, PWA assets, confirmation pages, and streaming desk chat
endpoints are mounted under `/desk` on the existing Tailscale-bound tap server:

| Method & Path | Behavior |
| --- | --- |
| `GET`/`HEAD /desk` | [The desk](desk.md): a per-request nonce-CSP shell with no task data (gzip when accepted). It reads `/desk.json`, the task-updates feed, `/desk/activity/sessions/stream` and `/desk/tasks/<id>.json`, learns of changes from `/desk/stream`, streams the chat from `/desk/snapshot` and `/desk/events`, and answers through the existing decision, autonomy, close, note, ack and message routes. `?ask=<id>[&action=nudge]` opens that task and pins the chat to it. |
| `GET /desk/stream` | Server-Sent Events (`text/event-stream`) saying that something the desk shows changed. It tails the sequenced event log (`task.*`, `run.*`, `notify.*` and `decision.*` kinds) from its position when the stream opened and writes one `event: change` frame per burst: `{"seq": N, "kinds": [...], "tasks": [...]}`, with `"more": true` when the frame stands for more than it lists. Frames carry identifiers only (at most 16 kinds and 64 task IDs) and are hints to refetch, never data. There is no cursor: a page that reconnects refetches and tails from the new position. The snapshot cache is dropped when the stream opens and before each frame is written. A quiet stream sends `event: ping` every 25 seconds (an event, so the page can tell a quiet stream from a dead connection). Same authentication as the other `/desk` routes, checked again before every frame and ping; the stream ends itself after 10 minutes and sends `retry: 5000`. |
| `GET`/`HEAD /desk/hq` | Authenticated `302 Found` to `/desk` (an old address of the desk page). |
| `GET`/`HEAD /desk.json` | Live JSON snapshot of prompts, questions, pending plans, distill proposals, ready PRs, delegations, fleet threads, desk daemon summary, bounded `task_index` (`known_ids` and active prefixes for live task-ID linkification), and the authoritative Levels 0–9 autonomy catalog plus per-task autonomy context. With `?links=0` (what the desk page asks for) it carries no signed answer links and no link expiries: a choice that had one is marked `linkable`, an action that took a written answer `free_text`, and the page mints the link on confirm (`POST /desk/decisions/<id>/link`), so the snapshot and its `ETag` stay the same while nothing changes. `/inbox.json`, `/tap-links/<bead>`, notifications and inbox event files keep their links. Each `catchup.actions` item has an `id` (`dec-<12hex>`, the same ID `/v1/decisions` and `board --decision` use for a needs_me question), a `task` that is only ever a task ID or empty, a `hash` that is only a prompt or question hash, and a `subject` (the hash, plan digest, proposal ID, delegation ID, or pull request URL and head). `catchup.decided_items` and `catchup.changed_items` are the prose `decided` and `changes` lines as data (`id`, `task`, `kind`, `class`, `answer`, `by`, `via`, `at`, `text`); on the PostgreSQL store `decided_items` also lists the operator's recorded answers since the last check. |
| `GET`/`HEAD /desk/tasks/<id>` | Full task detail and management HTML page (`quartermaster show` parity) with per-request nonce CSP, secret-redacted Markdown/Raw rendering, clickable dependency/parent/child links, live worker/PR/delegation/decision-card state, Autonomy Level Menu, inline Close, **Ask Desk** / **Nudge** composer deep links, and human-gated **Add Note**. Returns a clean nonce-CSP `404 Not Found` for unknown or invalid IDs (after authentication). |
| `GET`/`HEAD /desk/tasks/<id>.json` | Live secret-redacted JSON projection of the task detail page (`task`, `relations`, `worker`, `prs`, `delegations`, `plans`, `prompt`, `question`, `milestones`, `notes`, `autonomy`, `autonomy_catalog`, `task_index`). |
| `POST /desk/tasks/resolve` | Bounded live-store batch task-ID existence check (`{"ids": [...]}`; up to 64 canonical IDs per request) returning only existing tasks (`id`, `title`, `status`, `path`) so the desk page, its chat and task pages link real historical or closed tasks without false positives. Requires same-origin POST checks, `X-Quartermaster-Desk: 1`, and `Content-Type: application/json`. |
| `POST /desk/tasks/<id>/note` | Human-gated operator note addition (`{"text": "..."}`; up to 2000 characters, collapsed to single-line `NOTE [<operator>] via <via>: <text>` audit provenance). Requires same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, and on self-host sessions a fresh target-bound WebAuthn assertion. |
| `POST /desk/tasks/<id>/note/assertion/options` | Mints a fresh, single-use, session-bound, target-bound WebAuthn approval challenge for a self-host `POST /desk/tasks/<id>/note` call (cryptographically bound to exact task `id` and normalized note text SHA-256). Under `[tap] passkey_per_decision = "critical"` (default) it answers `{"needs_passkey": false}` instead, and the note posts with the session alone. |
| `GET`/`HEAD /`, `/inbox`, `/inbox/`, `/desk/` | Authenticated `302 Found`: `/inbox` and `/inbox/` go to `/desk?scope=attention` (the page ignores the old `scope` parameter); `/` and `/desk/` go to `/desk`. No fragment is supplied (`Cache-Control: no-store`, framing denial, `nosniff`, `Referrer-Policy: same-origin`). Tailnet auth and worker-host checks run before any redirect; non-`GET`/`HEAD` methods return `405 Method Not Allowed`, and query/host headers are never reflected into `Location`. |
| `GET /desk/status` | Live desk daemon status (or read-only offline status when the daemon is not running). |
| `GET /desk/snapshot` | Point-in-time read-only projection (`stream_id`, `base_seq`, `last_seq`, `cursor`, `status`, recent `events`, `inputs`, `uncertain_inputs`, `handoff_refs`). Falls back read-only to disk when offline. |
| `GET /desk/events` | Strictly render-only Server-Sent Events (`text/event-stream`) supporting `Last-Event-ID` / `?cursor=<stream_id>:<seq>` resume. Stale or mismatched cursors return HTTP `410 Gone` (`reset_required`) or mid-stream `event: reset_required`, prompting the UI to reload `/desk/snapshot` automatically. |
| `GET /desk/inputs` | Read-only inspection of durable submitted inputs (optional `?input_id=` or `?uncertain=1`). |
| `POST /desk/messages` | Idempotent prompt admission carrying client-generated `input_id`, `client_id`, optional `text`, optional `attachment_ids` (up to 4 validated uploaded image IDs; image-only prompts with empty `text` are allowed), and optional `reply_to` naming the earlier message this one replies to: `{"turn_id": "<turn>"}` for a desk message or `{"input_id": "<input>"}` for an operator or automated input, plus an optional `quote` (up to 16 KiB) when only part of that message was selected, and optional `mode`: `"queue"` to wait for the running turn, `"parallel"` to run at once in a [parallel lane](desk-daemon.md#parallel-lanes) of its own (`400` when `[desk] parallel_lanes = 0`). `202 Accepted` on first admission, `200 OK` with `deduped: true` on equal-payload retry, `409 Conflict` on mismatched payload (a different `reply_to` included), `400 Bad Request` when `reply_to` names a message the desk timeline does not hold or one with no text to quote. See [replies](desk-daemon.md#replies-to-an-earlier-message). |
| `POST /desk/attachments` | Authenticated same-origin image upload (`multipart/form-data` field `file` or raw image bytes with optional `X-Attachment-Name`). Bounded to 5 MiB per image, magic-byte and structurally validated strictly to `image/png`, `image/jpeg`, `image/webp` (still images only), and `image/gif` (rejecting SVG, HTML, JS, polyglots, corrupt files, and dimension bombs), persisted under `<state>/desk/daemon/attachments/` (`0700`/`0600`), and returns `201 Created` with opaque metadata (`id`, `mime_type`, `bytes`, `width`, `height`, `sha256`, `name`). |
| `GET`/`HEAD /desk/attachments/<id>` | Authenticated read-only image serving for opaque IDs (`^[a-zA-Z0-9_-]{16,64}$`) with strict headers (`Content-Type` from validated metadata, `X-Content-Type-Options: nosniff`, `Cache-Control: private, no-store`, `Content-Disposition: inline`, framing denial, and strict CSP). Works offline after daemon stop for historical timeline replay. |
| `POST /desk/rotate` | Settled between-turn model-session rotation (`{"fresh": true, "reason": "web_ui"}`). Replaces only the model session while preserving `stream_id`, monotonic `seq`, and the entire UI timeline; refuses with `409 Conflict` (`unsettled`) if a turn or input is active. |
| `POST /desk/actions` | The operator's actions from the page: `{"verb", "target", "args", "key"}`. `MERGE` (task or PR URL), `DISPATCH`, `HOLD`, `RESUME`, `STOP` (task) and `STATUS` (task, PR or none) are submitted to the job store ([jobs](jobs.md)) with the operator as submitter and `desk-<key>` as the idempotency key; the response (`202`) is the action with `id` = the job ID and `state: "queued"`, and the ticker, woken by the insert, runs it. `CREATE_TASK` (`title`, optional `description`, `repo`, `priority`), `SET_LEVEL` (`level` 0 up to `[autonomy] max`, or `8` with `lease` `1h`/`4h`/`8h`; `9` is refused) and `AUTONOMY_OFF` / `AUTONOMY_ON` take effect in the request and answer `200` (`done`) or `409` (`blocked`, with `why`). Every action's progress is a `run.*` event on `/desk/stream`. The same key returns the same action (`deduped: true`), and another action of the same kind (job or immediate) under a used key is `409`. For the immediate verbs the key is bound durably (`qm_core.idempotency_keys` on the Postgres store, `<state>/keys/desk.action/` otherwise), so a retry after a web server restart returns the first outcome instead of, say, creating a second task; a key whose first request stopped between acting and recording its outcome is refused with `409` (check whether it took effect, then use a new key). Guards: desk authentication, same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, a strict body, and in a self-host session a fresh single-use passkey assertion bound to the verb, target and a digest of the arguments and key. Close and answering stay on their own routes; the desk chat cannot reach this one. |
| `POST /desk/actions/assertion/options` | Mints the passkey challenge for one exact `POST /desk/actions` request (self-host sessions only). Under `"critical"` it answers `{"needs_passkey": false}` for every verb but MERGE, SET_LEVEL, AUTONOMY_OFF and AUTONOMY_ON, and under `"session"` for every verb. |
| `GET /desk/actions/<id>` | The action's state: `id`, `verb`, `target`, `key`, `state` (`queued`, `running`, `parked`, `done`, `blocked`, `needs_tj`), `terminal`, `why`, `summary`, `task`, `job`. Job-backed actions are read from the job store; immediate ones are kept for the life of the web server. |
| `POST /desk/decisions/<id>/deadline` | `{"action": "cancel"}`: cancels one open decision's `[decisions]` deadline, so it waits as with deadlines off. Same guards as the other JSON desk mutations; no passkey assertion, since it only makes the decision wait longer. `404` when the decision is not open or has no deadline to cancel. |
| `POST /desk/decisions/<id>/link` | Mints the signed one-time answer link for exactly one answer to an open decision (`{"choice": "<option number>"}`, or `"text"` for a written answer; `approve`/`dismiss` for a proposal, `approve` for a plan, whose routes are not signed). It finds `<id>` among the decisions the desk shows, re-reads the live prompt or question, refuses a decision that is not open (`404`), one that was answered or changed since it was shown (`409`) and a choice it does not offer (`400`), and returns `{"id", "choice", "path"}`. The page then reads and posts that path through the unchanged `/tap/` route and passkey binding. Same guards as the other JSON desk mutations: same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, a strict body. |
| `POST /desk/ack` | Acknowledges unacknowledged delegation results (`{"ids": ["dlg-..."]}`) and emits a `desk_ack` timeline event. |
| `POST /desk/reconcile` | Explicitly reconciles an `uncertain` input (`{"input_id": "...", "decision": "acknowledged", "note": "..."}`) without ever auto-resending it to the model. |
| `POST /desk/autonomy` | Human-gated, task-scoped autonomy mutation (`action: "set"` or `"reset"`, `level: 0–9`, required allowlisted `lease_duration` `"1h"`/`"4h"`/`"8h"` for L8–L9, optional server-verified `resume_coordinator`). Requires same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, and on self-host sessions a fresh target-bound WebAuthn assertion. Never mutates global autonomy level or max. |
| `POST /desk/autonomy/assertion/options` | Mints a fresh, single-use, session-bound, target-bound WebAuthn approval challenge for a self-host `POST /desk/autonomy` call (bound to exact `bead`, `action`, `level`, `lease_duration`, and `resume_coordinator`). Under `"critical"` it answers `{"needs_passkey": false}` for a level below 8 with no lease, and under `"session"` for every change. |
| `POST /desk/close` | Human-gated inline task close (`{"bead": "<id>", "reason": "<non-empty reason>"}`). Validates an existing non-closed task ID (refusing Layer 2 targets) and non-empty bounded reason (up to 500 characters), requires same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, and on self-host sessions a fresh target-bound WebAuthn assertion (unless `passkey_per_decision = "session"`, where the options reply is `{"needs_passkey": false}`), closes via the human operator path with audit provenance notes, and archives obsolete stale-triage inbox entries for that task. |
| `POST /desk/close/assertion/options` | Mints a fresh, single-use, session-bound, target-bound WebAuthn approval challenge for a self-host `POST /desk/close` call (cryptographically bound to exact `bead` and normalized `reason` SHA-256). Under `"session"` it answers `{"needs_passkey": false}` instead. |
| `GET`/`POST /desk/plan/<digest>` | Read-only plan confirmation page and same-origin, nonce-protected approval POST. An in-page backlog panel can negotiate the same handler as JSON with `Accept: application/vnd.quartermaster.backlog-form+json` on GET and `application/vnd.quartermaster.backlog-result+json` on POST. |
| `GET`/`POST /desk/distill/<id>/<action>` | Read-only distill proposal review page and same-origin, nonce-protected approve/dismiss POST. The same backlog panel media types return the live form/result as JSON. |
| `POST /desk/catchup/clear` | Explicitly advances only the web Catch-up since-last-check cursor after rebuilding the current snapshot. It does not answer or change any task. |
| `GET`/`HEAD /desk/manifest.webmanifest` | Embedded PWA web app manifest (`start_url: "/desk"`, `scope: "/desk"`, `display: "standalone"`, icon `/desk/icon.svg`). |
| `GET`/`HEAD /desk/icon.svg` | Embedded vector app icon. |
| `POST /desk/auth/login/options`, `POST /desk/auth/login/verify` | Opt-in self-host HTTPS W3C WebAuthn unlock challenge and assertion verification; sets ephemeral in-memory `__Host-qm_desk_session` cookie. |
| `POST /desk/auth/logout` | Immediately invalidates the current self-host WebAuthn session and clears `__Host-qm_desk_session` (**Lock** button in the top bar). |
| `POST /desk/auth/assertion/options` | Mints a fresh, single-use, device/choice-bound challenge for an authorized phone answering a passkey-required card, or a session-bound, target-bound WebAuthn challenge for a self-host approval POST (`/tap/<token>`, `/desk/plan/<digest>`, `/desk/distill/<id>/<action>`). |
| `GET /desk/auth/enroll`, `POST /desk/auth/enroll/options`, `POST /desk/auth/enroll/verify` | One-time self-host HTTPS passkey enrollment ceremony initiated by interactive `quartermaster tap passkey enroll`. |

**Backwards-compatible `/inbox` aliases:** To avoid breaking existing scripts,
notifications, installed PWAs, or API clients, `/inbox.json`,
`/inbox/manifest.webmanifest`, `/inbox/icon.svg`, `/inbox/desk/*`,
`/inbox/plan/<digest>`, and `/inbox/distill/<id>/<action>` remain mounted on
the exact same authenticated handlers and security guards. Unknown subpaths
under `/inbox/*` (or dirty paths with `//` or dot-segments) fail closed with
Tailnet authentication first and return `404 Not Found` without redirecting.

## Client behavior & failure handling

- **Page modules:** `web/inbox/desk_model.js` and
  `web/inbox/desk_chat_model.js` are pure (the queue, the default action,
  the navigator rows; the chat reducer and what a reply sends and shows) and
  are tested in node. `web/inbox/desk_chat.js` and `web/inbox/desk_app.js` wire them to the
  DOM, the keyboard and the network.
- **Desk chat:** The chat loads the recent timeline from `/desk/snapshot`,
  then follows `/desk/events` from the snapshot's cursor, deduplicating
  events by `seq`. A cursor the daemon no longer holds (`410` or
  `event: reset_required`), or an event from a new `stream_id`, reloads the
  snapshot. A dropped stream reconnects with backoff (1.5s, doubling to 15s);
  while the daemon is offline the status reads **Offline** and the chat polls
  every 10 seconds. A finished turn makes the page re-read `/desk.json`.
- **Staying current:** The page opens one `EventSource` on `/desk/stream`.
  On a `change` frame it re-reads `/desk.json` (conditionally, so an
  unchanged snapshot costs a `304`) and the task-updates feed, and re-reads
  the detail of the task in view when the frame names it. Frames that arrive
  together are one refetch: 400ms after the first when the page is quiet,
  and at most every 4 seconds while changes keep coming. While the stream is
  connected the polls are a safety net (`/desk.json` every 120 seconds, the
  task-updates feed every 300); when it is not, they run at their usual 20
  and 60 seconds. A stream that drops is reopened by the browser, or, when
  the server refused it, by the page with a backoff (2 seconds, doubling to
  a minute). Every time the stream opens the page refetches everything,
  since whatever changed before that was never announced. A stream that has
  sent nothing for 70 seconds, not even a ping, is treated as a dead
  connection: the page goes back to its usual polls and reopens it. A hidden
  tab closes the stream and reopens it when shown. Task changes reach the stream only on the
  PostgreSQL store, where the task tables write their own events (`quartermaster
  store migrate` adds them, migration 12); on the file store the stream
  carries run and notification events and the polls cover the rest.
- **What it shows:** Your messages and the desk's answers. Thinking and tool
  calls collapse into one live **Working: <tool>** line on the turn in
  progress, and `[tool call: …]` lines are dropped from answers (outside code
  fences). Inputs the system admits itself (`client_id` starting
  `quartermaster-`) show as one collapsed **auto** line, and a disposable
  session rotation shows nothing. Answers render as safe DOM-constructed
  Markdown; task IDs in both sides open the task in the page.
- **Task context:** A chip above the composer names the task the next message
  is about, and sending prefixes the message with `<id>: ` (unless it already
  starts that way, or is one of the desk's direct commands: `status`, `ack`,
  `answer`, `close`). It follows the selection. A task page's **Ask Desk**
  link (`/desk?ask=<id>`) pins it until the message is sent or the chip's
  **×** is pressed. **Nudge / Resume** (`/desk?ask=<id>&action=nudge`) also
  drafts "check worker status and nudge if idle or stalled." into an empty
  composer. Nothing is sent without **Send** or `Enter`; the `ask`/`action`
  parameters are stripped from the URL with `history.replaceState`.
- **Replies:** Replying to a message sends the text as typed and a
  `reply_to` naming that message by the ID the timeline has for it (a desk
  message's `turn_id`, an input's `input_id`), with the selected text as
  `quote` when only part of it was selected. The desk daemon checks the
  reference against its timeline and writes what the model reads: the header
  `[replying to the desk's message from HH:MM (<turn or input id>)]`, a
  Markdown quote of the message (the selected part, or a bounded excerpt), a
  blank line, and the operator's text. The daemon quotes it because
  disposable desk sessions carry only the last few exchanges, so an ID alone
  would point at something the model cannot see. The admitted message comes
  back with the resolved `reply_to` (who, when, the quote), and the page
  draws it as a reference that jumps to the original. Messages sent before
  `reply_to` existed carry that header and quote in their text; the page
  still reads it there, so the history keeps its references. The desk's
  direct commands are sent exactly as typed, replying to nothing. A desk
  daemon from an older build refuses a reply (**Not sent**, with the
  reason) until it is restarted; a message without a reply still goes
  through.
- **Drafts & idempotent sends:** The unsent draft persists in `localStorage`
  (`qm_desk_draft_v1`). Each send carries a fresh `input_id` and a stable
  per-browser `client_id`; network failures retry the same `input_id`, so the
  daemon deduplicates them. A message that could not be sent stays in the box
  and shows **Not sent** with the reason until the next send. Text typed or
  images attached while a message is in flight are kept. While a turn is
  running, **Send (joins this turn)** admits the message into the same turn.
- **Images:** Paste, drop onto the chat, or use **Image** to attach up to 4
  PNG, JPEG, still WebP or GIF images (5 MiB each) per message, counting
  uploads in flight. Each uploads as `multipart/form-data` through
  `POST /desk/attachments` and is sent as `attachment_ids`; image-only
  messages are allowed. Sent images render from `/desk/attachments/<id>`.
- **Uncertain inputs:** A message the daemon cannot confirm it received (for
  example after a crash mid-turn) is outlined with **Edit and resend** and
  **Dismiss**. Both first reconcile the original input (`POST
  /desk/reconcile`) and do nothing more if that fails. **Edit and resend**
  then puts the timeline copy (which may be redacted or truncated) and its
  images back into an empty composer for review. Nothing is resent
  automatically.
- **New context:** Calls `POST /desk/rotate` between settled turns. The model
  session is replaced and a "New context started." line appears; the
  conversation stays. A running turn refuses with "Wait for the current turn
  to finish first."
- **Checking the page in a browser:** `DESK_PREVIEW_DIR=<dir> go test -run
  TestDeskServesNonceLockedShell .` writes the rendered shell to
  `<dir>/desk.html`, which can be served with synthetic JSON for a browser
  check; no desk or task store is involved.
- **Task detail & management pages (`/desk/tasks/<id>`):** Powered by the
  zero-dependency embedded module `web/inbox/task_detail.js`, every task in the
  live store (including active, waiting, blocked, and historical closed tasks)
  has a dedicated mobile- and desktop-friendly page with full `quartermaster
  show` parity:
  - *Complete live context:* Header with copyable task ID, status, priority,
    type, labels, assignee, repo, timestamps, close reason, clickable
    parent/child (with `ChildProgress`) and dependency (`blocked_by`, `blocks`,
    `related`) links, live worker/model/provider/quota-wait runtime status,
    linked PRs (safe `http`/`https` links, short SHA, CI checks, review state,
    auto-merge), delegations, pending checked plans, live approval prompts,
    active `Needs You` decision card (with `RUN:` copy, recommendation,
    options, free-text link, and evidence), full secret-redacted Markdown
    description/design/acceptance criteria, milestones, and full chronological
    notes.
  - *Direct management actions:* **Autonomy Level Menu** (`POST
    /desk/autonomy`), **Inline Close** (`POST /desk/close`), **Ask Desk about
    `<id>`** (`/desk?ask=<id>`) and **Nudge / Resume**
    (`/desk?ask=<id>&action=nudge` when a worker is attached) chat links, and
    a human-gated **Add Note** form (`POST /desk/tasks/<id>/note`).
- **Safe, live-store-backed task-ID linkification (`web/inbox/task_links.js`):**
  Task IDs on the desk page, in chat messages (user text and assistant Markdown,
  including inline code) and task detail descriptions/notes link to
  `/desk/tasks/<id>`:
  - *Zero false positives:* Only IDs confirmed against the live store — seeded
    from `/desk.json` `task_index` and resolved on demand in debounced, bounded
    (`<= 64`) `POST /desk/tasks/resolve` batches with negative caching — become
    links. Lookalikes (`t-shirt`, `us-east-2`, `pi-rpc`, `dry-run`, `utf-8`,
    UUIDs, dates), fenced code blocks, existing Markdown links, URLs, emails,
    hostnames/paths, CLI flags, and HTML attributes are never linkified.
- **In-process snapshot caching, compression & conditional refresh:**
  - *Short-TTL viewer-agnostic snapshot cache:* `serve-desk` caches the
    viewer-agnostic base snapshot behind `/desk.json` in process for a short
    bounded TTL (3s) with singleflight coalescing, local state-directory mtime
    checks, and immediate synchronous invalidation across every state-changing
    `/desk/*` and `/tap/*` POST handler. Authentication (`requireDeskAuth`)
    and the per-viewer identity overlay (`Viewer` and `Autonomy.SelfHost`)
    always run before any cache hit or conditional response.
  - *Gzip & conditional `ETag`/`304`:* Both `/desk` and `/desk.json` negotiate
    `Accept-Encoding: gzip` (`Vary: Accept-Encoding`). `/desk.json` emits a
    per-viewer `ETag` and honors `If-None-Match` (`304 Not Modified`). The
    `ETag` is a hash of the viewer's snapshot without its clock-derived
    presentation fields (`generated_at`, the catch-up's own timestamp, and
    the `age`, `open_age` and `age_days` of each item), so a rebuild or a
    cache invalidation that changed nothing answers `304`. It also changes
    once every 5 minutes, so the ages a viewer sees still move. The signed
    one-time answer links inside the snapshot are minted on every rebuild
    and are part of the hash, so while a prompt or question with answer
    links is open the `ETag` still changes on each rebuild. Every response
    keeps `Cache-Control: no-store` and its framing/CSP headers, and `/desk`
    mints a fresh CSP nonce per request.
- **Self-host passkey Unlock, Lock, and per-approval verification:** When
  `[tap] tls = true` and `[tap] self_host_webauthn = true` with at least one
  enrolled passkey (`quartermaster tap passkey enroll`), opening `/desk` from
  the host machine shows a passkey Unlock screen (`401`) until verified. Once
  unlocked, the header displays a **Lock** button (`#qm-lock-btn`) and the
  footer shows the active passkey label. If the session expires, is locked, or
  the passkey is revoked, API calls return `401` (`auth_required: true`), live
  SSE streams terminate immediately, and the UI prompts to re-unlock without
  losing unsent drafts. Submitting any approval confirmation page (`/tap/*`,
  `/desk/plan/*`, `/desk/distill/*`), task autonomy change
  (`POST /desk/autonomy`), inline task close (`POST /desk/close`), or task note
  (`POST /desk/tasks/<id>/note`) from the host machine transparently requests a
  fresh target-bound passkey assertion before posting. Remote allowlisted
  non-agent `[tap] devices` continue authenticating independently. On a question
  created with `card ask --require-passkey`, the phone confirm page requires
  a fresh verified passkey for the chosen option/text, not a Desk unlock.
  See [phone setup and acceptance](approval-taps.md#per-choice-passkeys-on-authorized-phones).

## Running `/desk` as its own service

`/desk` is served by the tap server, which by default lives inside the
ticker: restarting one restarts the other. Set `[tap] standalone = true` and
run `quartermaster tap service install` to run the web server as its own
supervised user service (`quartermaster-tap.service`), then restart the
ticker once so it lets go of the listener. Routes, authentication and
security headers are the same either way. See
[Running the web server as its own service](approval-taps.md#running-the-web-server-as-its-own-service)
for the switch in both directions, logs and the service's environment.

## Always-on desk daemon setup

To keep `/desk` desk chat available across crashes, logins, and reboots,
install the background desk daemon user service (see
[Supervised background desk daemon](desk-daemon.md#running-as-a-background-service)
for full details):

```sh
quartermaster desk daemon install
```

- **Optional `[desk]` config toggles:** In `config.toml`, set `[desk]`
  `daemon = true` so bare `quartermaster desk` attaches to the same daemon as
  `/desk`, and `inbox_socket = true` to let the daemon receive
  `desk-inbox.sock` wakeups when no in-process desk TUI owns that socket.
  (`serve-desk` still serves `/desk` and `quartermaster desk attach` even if
  both flags remain `false`.)
- **Stay online across logouts on Linux:** Run
  `loginctl enable-linger "$USER"` so `quartermaster-desk-daemon.service`
  starts at boot and stays up when no interactive session is logged in.
- **Rollback / uninstall:** Run `quartermaster desk daemon uninstall` to stop,
  disable, and remove the managed user service cleanly (without deleting
  `<state>/desk/daemon/` chat history).

## Security boundary

Every route added for the Desk Web UI obeys the exact same fail-closed
security model as existing tap routes. One deliberate loosening applies to
self-host passkey sessions: with `[tap] passkey_per_decision = "critical"`
(the default) the unlocked session alone answers routine decisions, notes,
low autonomy changes and the routine `/desk/actions` verbs, while CRITICAL
and class 8 or 9 decisions, `--require-passkey` cards, level 8 or 9 or any
lease, MERGE, the global level, autonomy on/off and closing a task keep the
fresh target-bound assertion ([approval taps](approval-taps.md)). Set
`passkey_per_decision = "all"` to require an assertion on every decision, as
before. `passkey_per_decision = "session"` is the loosest setting: the
passkey that unlocks the session is the only one asked for until the session
ends (`self_host_webauthn_session_ttl`, default 8h, or **Lock**), for every
kind above, except that a `--require-passkey` card still asks for its own.
Set `"critical"` or `"all"` to go back.

1. **Tailnet peer identity, opt-in self-host WebAuthn, & live revocation:**
   Every `/desk`, `/desk/*`, `/inbox`, `/inbox/*`, and PWA asset route enforces
   Tailnet source IP checks, live `[tap]` policy and `tap/secret` checks, and
   runtime refusal of configured worker host tailnet nodes
   (`[hosts.<name>] tailnet_node`) before redirecting or serving any data.
   Remote peers authenticate via `tailscale whois` + `[tap] devices`. Self-host
   requests fail closed (`403`) by default and are only admitted when `[tap]
   tls = true`, `[tap] self_host_webauthn = true`, TLS is active, at least one
   active passkey is enrolled, and the request carries a valid ephemeral
   in-memory `__Host-qm_desk_session` cookie (`Secure; HttpOnly;
   SameSite=Strict; Path=/`; never written to disk). Dirty paths (`//`,
   dot-segments) fail closed ahead of mux canonicalization so unauthenticated
   callers never receive redirects. Active SSE streams re-verify device
   authorization, live passkey status, and session validity on every frame and
   heartbeat, cutting off immediately with zero further bytes upon revocation
   or Lock.
2. **Framing denial & tight CSP:** Every `/desk/*` API (including
   `/desk/attachments*`, `/desk/tasks/<id>.json`, `POST /desk/tasks/resolve`, and
   `POST /desk/tasks/<id>/note*`), `/desk/auth/*` JSON, `/inbox/desk/*`, and
   PWA asset response sets `Content-Security-Policy` with `frame-ancestors
   'none'`, `default-src 'none'`, `script-src 'none'`, and `connect-src 'self'`,
   along with `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, and
   `Referrer-Policy: same-origin`. HTML pages (`/desk`, `/desk/tasks/<id>`,
   passkey Unlock and Enroll pages, and approval confirm pages) keep
   `Content-Security-Policy: frame-ancestors 'none'` and `X-Frame-Options: DENY`
   on the HTTP response and embed a per-request cryptographic nonce CSP
   (`script-src 'nonce-...'`, `style-src 'nonce-...'`, `img-src 'self' data: blob:`
   for local preview chips and same-origin authenticated thumbnails,
   `connect-src 'self'`, `default-src 'none'`, zero `unsafe-inline`) in `<head>`. `/desk/tasks/*`
   authenticates before validating IDs so unknown or malformed IDs never expose
   an unauthenticated redirect or existence oracle. Redirect responses (`/`,
   `/inbox`, `/inbox/`, `/desk/`) always target the fixed relative path `/desk`
   with `Cache-Control: no-store`, `X-Frame-Options: DENY`, and
   `frame-ancestors 'none'`, eliminating open-redirect and framing vectors.
3. **Same-origin POST & CSRF protection:** Every state-changing POST
   (`/desk/messages`, `/desk/attachments`, `/desk/rotate`, `/desk/ack`, `/desk/reconcile`,
   `/desk/autonomy`, `/desk/autonomy/assertion/options`, `/desk/close`,
   `/desk/close/assertion/options`, `/desk/tasks/resolve`,
   `/desk/tasks/<id>/note`, `/desk/tasks/<id>/note/assertion/options`,
   `/desk/auth/*`, and `/inbox/desk/*` aliases, plus `/tap/*`, `/desk/plan/*`,
   `/desk/distill/*`, `/inbox/plan/*`, `/inbox/distill/*`) calls
   `requireSameOriginPost` (Origin, `Sec-Fetch-Site`, `Sec-Fetch-Dest`,
   `Referer`) after authentication and before reading request bodies or mutating
   state. `POST /desk/autonomy`, `POST /desk/autonomy/assertion/options`,
   `POST /desk/close`, `POST /desk/close/assertion/options`,
   `POST /desk/tasks/resolve`, `POST /desk/tasks/<id>/note`, and
   `POST /desk/tasks/<id>/note/assertion/options` additionally enforce the
   custom header `X-Quartermaster-Desk: 1` and `Content-Type: application/json`
   before reading the body, decode strictly with unknown fields rejected, and
   mutating endpoints record human operator + tap/passkey provenance on the
   task audit note.
4. **Hard authority wall:** Desk chat submission only admits chat input to
   the desk daemon. It can never answer an approval prompt, answer a
   `needs_me` question, approve a checked execution plan, approve/dismiss a
   distill proposal, mint links, or spend tap nonces. Decision cards continue
   to require explicit per-card confirmation over signed one-time links — and
   on self-host WebAuthn sessions, every approval POST, task autonomy mutation
   (`POST /desk/autonomy`), inline task close (`POST /desk/close`), and
   operator task note (`POST /desk/tasks/<id>/note`) additionally requires a
   fresh, single-use, session-bound, target-bound WebAuthn passkey assertion
   verified before any tap nonce is spent or task state is mutated (a session
   cookie alone is always refused with `403`).
5. **XSS-safe rendering & secret redaction:** Server-rendered templates rely on
   Go `html/template` contextual escaping, safe `http`/`https` URL validation,
   and secret redaction across task detail fields, notes, and active decision
   cards. Client-side rendering (including assistant Markdown formatting, task
   detail bodies/notes, and task-ID linkification) constructs DOM nodes strictly
   with `document.createElement`, `document.createTextNode`, and `textContent`
   (never `innerHTML`, `outerHTML`, `insertAdjacentHTML`, or dynamic script
   evaluation), validates external links strictly as `http:`/`https:` with
   `target="_blank" rel="noopener noreferrer"`, and constrains internal task
   links strictly to canonical `/desk/tasks/<id>` paths.

