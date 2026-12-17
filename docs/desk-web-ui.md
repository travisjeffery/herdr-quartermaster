# Tailnet Desk Web UI & PWA (`/desk`)

The Tailnet Desk Web UI (`/desk`) is a responsive desktop, laptop, and mobile
Web UI / PWA embedded directly inside the `quartermaster` binary with zero
external CDN, font, script, or stylesheet dependencies. It serves **Desk Chat** and **[Activity](goal-activity.md)** behind the existing Tailscale-bound tap server. `quartermaster tap url` prints its authenticated URL.

## Responsive layout & PWA support

Desktop has Split, Chat and Activity layouts and a collapsible navigation sidebar (docked at 1360px, a drawer below). On phones, the bottom navigation offers Desk, Activity and an Attention needed shortcut. Activity replaces the separate Fleet and Needs You views. Its filters preserve the existing decision cards, confirmation paths, delegation results and stale triage actions. Task titles open full detail. The [Activity guide](goal-activity.md) describes bookmark compatibility, event coverage and sorting, with synthetic desktop/mobile previews.

## Catch-up backlog

Activity's home is the Catch-up queue: one needs-you item at a time with its question, evidence, recommendation, class, and choices; **Later** moves it behind the rest of the queue for this browser session, **Previous** and the queue list jump within it. The goal list and each source panel (Prompts, Questions, Plans, Proposals, Ready to Merge, Delegations) live under their own Activity scopes and search instead of repeating queue items on the home view. Live Sessions render at the bottom of Activity.

Choosing an option — in the queue or on any signed decision link elsewhere on `/desk` — opens a side sheet inside `/desk` (a bottom sheet on narrow screens). The sheet first re-reads that exact signed decision link, plan, or proposal, then posts through the same target-bound passkey and one-time-token checks as the standalone confirmation page. A confirmed result removes the item and offers the next decision without leaving `/desk`; an unconfirmed outcome closes the form instead of retrying. Direct confirmation-page links remain the fallback for notifications and no-JavaScript use.

**Decided without you** and **Changes** use a web-only cursor in `catchup-web-state.json`. Viewing them does not advance the cursor; **Mark caught up** does. Running work is grouped by who owns the next step, with only the count and first examples on the home view.

The queue holds every call waiting on you: prompts, questions, run commands, plans, proposals, ready-to-merge PRs (**Ask Desk to merge / roll out**) and unacknowledged delegation results (**Ack result**). An item with no in-page control links to its task. Each card shows the title, the one-line question, an evidence line and the choices; the worker's full Details block stays behind a collapsed **Full context** toggle, and the recommendation appears once, on its choice.

**Attention needed** is the same queue plus **Also waiting**: blocked tasks the queue does not already ask about, and the collapsed Notices group (repeated safety alerts collapse to the latest per task with a count). It does not repeat the source panels; they remain under their own scopes.

## Desk Web UI, API, and backwards-compatible `/inbox` routes

The primary Web UI, PWA assets, confirmation pages, and streaming desk chat
endpoints are mounted under `/desk` on the existing Tailscale-bound tap server:

| Method & Path | Behavior |
| --- | --- |
| `GET`/`HEAD /desk` | Responsive Desk Web UI & PWA HTML page with per-request nonce CSP. |
| `GET`/`HEAD /desk/hq` | [Desk HQ](desk-hq.md): one page to decide, track work and catch up. A nonce-CSP shell with no task data; it reads `/desk.json` and the task-updates feed and answers through the existing decision, autonomy, ack and message routes. |
| `GET`/`HEAD /desk.json` | Live JSON snapshot of prompts, questions, pending plans, distill proposals, ready PRs, delegations, fleet threads, desk daemon summary, bounded `task_index` (`known_ids` and active prefixes for live task-ID linkification), and the authoritative Levels 0–9 autonomy catalog plus per-task autonomy context. |
| `GET`/`HEAD /desk/tasks/<id>` | Full task detail and management HTML page (`quartermaster show` parity) with per-request nonce CSP, secret-redacted Markdown/Raw rendering, clickable dependency/parent/child links, live worker/PR/delegation/decision-card state, Autonomy Level Menu, inline Close, **Ask Desk** / **Nudge** composer deep links, and human-gated **Add Note**. Returns a clean nonce-CSP `404 Not Found` for unknown or invalid IDs (after authentication). |
| `GET`/`HEAD /desk/tasks/<id>.json` | Live secret-redacted JSON projection of the task detail page (`task`, `relations`, `worker`, `prs`, `delegations`, `plans`, `prompt`, `question`, `milestones`, `notes`, `autonomy`, `autonomy_catalog`, `task_index`). |
| `POST /desk/tasks/resolve` | Bounded live-store batch task-ID existence check (`{"ids": [...]}`; up to 64 canonical IDs per request) returning only existing tasks (`id`, `title`, `status`, `path`) so `/desk` chat and task pages link real historical or closed tasks without false positives. Requires same-origin POST checks, `X-Quartermaster-Desk: 1`, and `Content-Type: application/json`. |
| `POST /desk/tasks/<id>/note` | Human-gated operator note addition (`{"text": "..."}`; up to 2000 characters, collapsed to single-line `NOTE [<operator>] via <via>: <text>` audit provenance). Requires same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, and on self-host sessions a fresh target-bound WebAuthn assertion. |
| `POST /desk/tasks/<id>/note/assertion/options` | Mints a fresh, single-use, session-bound, target-bound WebAuthn approval challenge for a self-host `POST /desk/tasks/<id>/note` call (cryptographically bound to exact task `id` and normalized note text SHA-256). |
| `GET`/`HEAD /`, `/inbox`, `/inbox/`, `/desk/` | Authenticated `302 Found`: `/inbox` and `/inbox/` go to `/desk?scope=attention`; `/` and `/desk/` go to `/desk`. No fragment is supplied, preserving specific bookmarks (`Cache-Control: no-store`, framing denial, `nosniff`, `Referrer-Policy: same-origin`). Tailnet auth and worker-host checks run before any redirect; non-`GET`/`HEAD` methods return `405 Method Not Allowed`, and query/host headers are never reflected into `Location`. |
| `GET /desk/status` | Live desk daemon status (or read-only offline status when the daemon is not running). |
| `GET /desk/snapshot` | Point-in-time read-only projection (`stream_id`, `base_seq`, `last_seq`, `cursor`, `status`, recent `events`, `inputs`, `uncertain_inputs`, `handoff_refs`). Falls back read-only to disk when offline. |
| `GET /desk/events` | Strictly render-only Server-Sent Events (`text/event-stream`) supporting `Last-Event-ID` / `?cursor=<stream_id>:<seq>` resume. Stale or mismatched cursors return HTTP `410 Gone` (`reset_required`) or mid-stream `event: reset_required`, prompting the UI to reload `/desk/snapshot` automatically. |
| `GET /desk/inputs` | Read-only inspection of durable submitted inputs (optional `?input_id=` or `?uncertain=1`). |
| `POST /desk/messages` | Idempotent prompt admission carrying client-generated `input_id`, `client_id`, optional `text`, and optional `attachment_ids` (up to 4 validated uploaded image IDs; image-only prompts with empty `text` are allowed; `202 Accepted` on first admission, `200 OK` with `deduped: true` on equal-payload retry, `409 Conflict` on mismatched payload). |
| `POST /desk/attachments` | Authenticated same-origin image upload (`multipart/form-data` field `file` or raw image bytes with optional `X-Attachment-Name`). Bounded to 5 MiB per image, magic-byte and structurally validated strictly to `image/png`, `image/jpeg`, `image/webp` (still images only), and `image/gif` (rejecting SVG, HTML, JS, polyglots, corrupt files, and dimension bombs), persisted under `<state>/desk/daemon/attachments/` (`0700`/`0600`), and returns `201 Created` with opaque metadata (`id`, `mime_type`, `bytes`, `width`, `height`, `sha256`, `name`). |
| `GET`/`HEAD /desk/attachments/<id>` | Authenticated read-only image serving for opaque IDs (`^[a-zA-Z0-9_-]{16,64}$`) with strict headers (`Content-Type` from validated metadata, `X-Content-Type-Options: nosniff`, `Cache-Control: private, no-store`, `Content-Disposition: inline`, framing denial, and strict CSP). Works offline after daemon stop for historical timeline replay. |
| `POST /desk/rotate` | Settled between-turn model-session rotation (`{"fresh": true, "reason": "web_ui"}`). Replaces only the model session while preserving `stream_id`, monotonic `seq`, and the entire UI timeline; refuses with `409 Conflict` (`unsettled`) if a turn or input is active. |
| `POST /desk/ack` | Acknowledges unacknowledged delegation results (`{"ids": ["dlg-..."]}`) and emits a `desk_ack` timeline event. |
| `POST /desk/reconcile` | Explicitly reconciles an `uncertain` input (`{"input_id": "...", "decision": "acknowledged", "note": "..."}`) without ever auto-resending it to the model. |
| `POST /desk/autonomy` | Human-gated, task-scoped autonomy mutation (`action: "set"` or `"reset"`, `level: 0–9`, required allowlisted `lease_duration` `"1h"`/`"4h"`/`"8h"` for L8–L9, optional server-verified `resume_coordinator`). Requires same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, and on self-host sessions a fresh target-bound WebAuthn assertion. Never mutates global autonomy level or max. |
| `POST /desk/autonomy/assertion/options` | Mints a fresh, single-use, session-bound, target-bound WebAuthn approval challenge for a self-host `POST /desk/autonomy` call (bound to exact `bead`, `action`, `level`, `lease_duration`, and `resume_coordinator`). |
| `POST /desk/close` | Human-gated inline task close (`{"bead": "<id>", "reason": "<non-empty reason>"}`). Validates an existing non-closed task ID (refusing Layer 2 targets) and non-empty bounded reason (up to 500 characters), requires same-origin POST checks, `X-Quartermaster-Desk: 1`, `Content-Type: application/json`, and on self-host sessions a fresh target-bound WebAuthn assertion, closes via the human operator path with audit provenance notes, and archives obsolete stale-triage inbox entries for that task. |
| `POST /desk/close/assertion/options` | Mints a fresh, single-use, session-bound, target-bound WebAuthn approval challenge for a self-host `POST /desk/close` call (cryptographically bound to exact `bead` and normalized `reason` SHA-256). |
| `GET`/`POST /desk/plan/<digest>` | Read-only plan confirmation page and same-origin, nonce-protected approval POST. An in-page backlog panel can negotiate the same handler as JSON with `Accept: application/vnd.quartermaster.backlog-form+json` on GET and `application/vnd.quartermaster.backlog-result+json` on POST. |
| `GET`/`POST /desk/distill/<id>/<action>` | Read-only distill proposal review page and same-origin, nonce-protected approve/dismiss POST. The same backlog panel media types return the live form/result as JSON. |
| `POST /desk/catchup/clear` | Explicitly advances only the web Catch-up since-last-check cursor after rebuilding the current snapshot. It does not answer or change any task. |
| `GET`/`HEAD /desk/manifest.webmanifest` | Embedded PWA web app manifest (`start_url: "/desk"`, `scope: "/desk"`, `display: "standalone"`, icon `/desk/icon.svg`). |
| `GET`/`HEAD /desk/icon.svg` | Embedded vector app icon. |
| `POST /desk/auth/login/options`, `POST /desk/auth/login/verify` | Opt-in self-host HTTPS W3C WebAuthn unlock challenge and assertion verification; sets ephemeral in-memory `__Host-qm_desk_session` cookie. |
| `POST /desk/auth/logout` | Immediately invalidates the current self-host WebAuthn session and clears `__Host-qm_desk_session` (**Lock** button in `/desk`). |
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

- **Client-owned unsent drafts & image attachments (`web/inbox/desk_attachments.js`):** Unsent text in the composer is persisted in
  browser `localStorage` (`qm_desk_draft_v1`) across reloads, disconnects,
  snapshot resets, and model-context rotations. SSE replay never overwrites
  or clears the composer. Operators can attach up to 4 images (`PNG`, `JPEG`,
  still WebP, `GIF`; up to 5 MiB each) by pasting screenshots directly into the
  composer (`Cmd/Ctrl+V`), dragging and dropping onto `#desk-composer`, or
  clicking the attach button / file picker (including mobile camera/photo
  picker). Pending images render as removable thumbnail preview chips (backed
  by `URL.createObjectURL` and revoked on remove/clear/unload), support
  image-only sends with empty text, upload via `POST /desk/attachments` with
  cached attachment IDs across retries, and render as clickable inline
  thumbnails in user timeline bubbles served from `/desk/attachments/<id>`.
- **Idempotent retries:** Before sending, the UI generates a stable `input_id`
  and pairs it with the exact draft text and pending attachment signature. If a
  network drop interrupts submission, retrying reuses both `input_id` and
  already-uploaded attachment IDs so the daemon deduplicates without
  double-sending or re-uploading. Editing the text or adding/removing images
  allocates a fresh `input_id`.
- **Input states & uncertain recovery:** Each submitted message surfaces its
  durable state (`admitted`, `running`, `done`, `failed`, `uncertain`,
  `reconciled`). Any `uncertain` inputs (for example after an unexpected crash
  mid-turn) appear in a dedicated recovery banner showing read-only
  `session_confirmed` evidence with explicit **Acknowledge & clear** and
  **Copy text to draft** controls — never automatic resend. Copying text leaves
  drafts with staged images untouched: send or remove those images first.
  Original images are not copied; reattach them if needed before sending.
- **Markdown / Raw toggle:** Assistant text replies render as safe,
  DOM-constructed Markdown by default (headings, emphasis, inline code, fenced
  code blocks including unclosed streaming fences, nested lists, blockquotes,
  horizontal rules, basic tables, and safe `http:`/`https:` links). The desk
  toolbar's **Markdown / Raw** toggle persists in browser `localStorage`
  (`qm_desk_markdown_v1`) and switches all assistant text bubbles immediately
  without losing unsent drafts, thinking-disclosure open state, scroll
  position, or live streaming deltas.
- **Responses / All activity toggle (`Responses` default; `All` opt-in):** Right
  alongside **Markdown / Raw** in the Desk Chat header, the **Responses / All**
  segmented toggle persists in browser `localStorage`
  (`qm_desk_activity_mode_v1`, safely falling back to **Responses** when unset,
  unrecognized, or when `localStorage` is unavailable).
  - **Responses (default):** Hides thinking blocks and tool-call rows
    (`codemode`, `bash`, `read`, and other tools) at render time while keeping
    every segment in memory (`turn.segments` is never dropped), so switching to
    **All** immediately restores all thinking blocks, disclosure open states,
    and tool rows without reconnecting. While an active assistant turn is
    streaming only thinking/tool activity before response text arrives, the
    bubble shows a subtle pulsing **Working…** status indicator that is
    replaced cleanly once assistant text streams in (respecting the active
    **Markdown / Raw** mode). Settled assistant turns containing only
    thinking/tool activity and zero response text are omitted instead of
    rendering blank bubbles, while remaining retained in memory for **All**.
  - **All (opt-in):** Renders thinking disclosures, tool-call activity chips,
    and assistant responses in full chronological order.
  - Switching modes preserves unsent drafts, retryable `input_id`s, active
    keybind modes, scroll-follow / jump-to-latest behavior, and per-request
    nonce CSP / XSS-safe DOM rendering.
- **Default auto-follow scroll & `Follow` toggle (`ON` default):** Alongside
  **Markdown / Raw** and **Responses / All** in the Desk Chat header, an
  accessible **Follow** toggle button (`#desk-follow-btn`) controls automatic
  bottom-pinning and persists in browser `localStorage`
  (`qm_desk_follow_scroll_v1`, defaulting to **ON** when unset, unrecognized,
  or when `localStorage` is unavailable).
  - **Follow ON (default):** Automatically keeps the most recent message in
    view on initial load, snapshot hydration/sync, streaming deltas, new
    messages, **Markdown / Raw** and **Responses / All** toggles, viewport or
    content resizes (via `ResizeObserver`, layout/tab switches, and thinking
    disclosure toggles), and message sends. Programmatic scroll updates and
    asynchronous DOM growth (`scrollHeight` expansion / subpixel rounding) do
    not falsely unstick bottom-pinning. If you intentionally scroll up away
    from the bottom (mouse wheel, touch swipe, scrollbar drag, timeline scroll
    keys, or Vim `NORMAL` `Ctrl-U`/`K`), live-pinning pauses cleanly (without
    changing the saved **Follow** preference) and shows **Jump to latest**
    until you scroll back to the bottom, click **Jump to latest**, click
    **Follow**, or send a new message.
  - **Follow OFF (disabled):** Never auto-scrolls the timeline on incoming
    deltas, new messages, snapshot refreshes, format/activity toggles, sends,
    or resizes — even when already at or near the bottom. Clicking **Jump to
    latest** jumps once on demand without re-enabling **Follow**. Toggling
    **Follow** back ON immediately scrolls to the latest message and resumes
    live following.
- **Editor keybind modes (`Emacs` default; `Vim` / `Standard` opt-in):** The
  desk toolbar provides a compact mode selector (`Emacs`, `Vim`, `Standard`)
  persisted in browser `localStorage` (`qm_desk_keybind_mode_v1`). **Emacs** is
  enabled by default when no preference is saved (or when `localStorage` is
  unavailable), while **Vim** and **Standard** are explicitly opt-in via the
  toolbar selector. All keybind handling runs in a zero-dependency module
  (`web/inbox/keybinds.js`) embedded inside the page's per-request nonce CSP
  script bundle without inline handlers or external assets. Switching modes,
  cursor-only navigation, and timeline scrolling preserve unsent drafts and
  retryable `input_id`s; only actual text mutations update the saved draft and
  allocate a fresh `input_id`. IME composition (`isComposing` /
  `compositionstart`/`compositionend`) and native paste (`Cmd/Ctrl+V`) are
  never hijacked.
  - **Emacs (default):** Composer bindings for `Ctrl-A`/`Ctrl-E` (line
    start/end), `Ctrl-B`/`Ctrl-F` (char left/right), `Ctrl-P`/`Ctrl-N`
    (prev/next line with preferred column), `Alt-B`/`Alt-F` (word
    back/forward), `Ctrl-D` (delete forward), `Ctrl-H` (backspace), `Ctrl-K`
    (kill to end of line), `Ctrl-U` (kill to start of line), `Ctrl-W` /
    `Alt-Backspace` (kill previous word), `Alt-D` (kill next word), `Ctrl-Y`
    (yank kill buffer), and `Ctrl-T` (transpose characters). `Cmd/Ctrl+Enter`
    sends and `Enter` inserts a newline.
  - **Vim (opt-in):** Modal composer editing with a live `INSERT` / `NORMAL`
    status badge (including pending counts/operators such as `NORMAL · 2d`)
    beside the composer status line. Starts in `INSERT` mode (and returns to
    `INSERT` after a message sends and clears the composer); `Esc` or `Ctrl-[`
    switches `INSERT` → `NORMAL` (or cancels pending operators/counts in
    `NORMAL`) without blurring the textarea.
    - *Send & `Enter` behavior:* `Cmd/Ctrl+Enter` always sends in both
      `INSERT` and `NORMAL` modes. Plain `Enter` inserts a newline in `INSERT`
      mode, and in `NORMAL` mode moves to the first non-blank character of the
      next line without inserting text or accidentally sending.
    - *`NORMAL` motions & counts:* `h`/`j`/`k`/`l`, `w`/`b`/`e`, `0`/`^`/`$`,
      `gg`/`G` across multiline drafts, with numeric count prefixes (for
      example `3w`, `2dd`, `2G`, `d2w`).
    - *Insert entry:* `i`, `a`, `I`, `A`, `o`, `O`.
    - *Operators & edits:* `x`/`X`, `dd`/`dw`/`d$`/`D`, `cc`/`cw`/`c$`/`C`,
      `yy`/`p`/`P` (linewise and characterwise register), `r<c>`, and `u`
      undo (including atomic undo of insert sessions and pastes).
    - *Timeline scrolling in `NORMAL` mode:* `Ctrl-U` / `Ctrl-D` scroll the
      chat timeline up/down by half a page, and `K` / `J` scroll up/down by
      line steps (all count-aware), keeping `j`/`k` strictly for multiline
      composer navigation without editing conflicts.
  - **Standard (opt-in):** Native browser textarea editing; `Enter` inserts a
    newline and `Cmd/Ctrl+Enter` sends.
- **Reusable section filter bars (`#questions` and `#delegations`):** Each section renders a compact filter bar powered by the
  zero-dependency embedded module `web/inbox/filters.js`:
  - *Live search:* Filters cards and rows in real time by task/delegation ID,
    title/goal, PR number (`#123` or `123`), repo/ID prefix, stage, and status
    (multi-token `AND` matching; `Escape` clears a non-empty search box).
  - *Quick filter chips:* Stage chips (**Working**, **Review**, **Blocked**,
    **Needs You**, **Has PR**) combine with auto-derived repo/project chips
    computed from each section's items (repo chips appear only when items span
    multiple repos or a subset of items carry a repo, or when a persisted repo
    chip is active).
  - *Status & persistence:* When any filter is active, the bar displays
    `Showing X of Y` alongside a **Clear** button. Filter state persists per
    section in browser `localStorage` (`qm_desk_filter_v1_<section>`) with
    graceful in-memory fallback when storage is unavailable, and live SSE /
    `/desk.json` refreshes re-apply active filters without replacing or
    clobbering an active search input's focus or cursor selection.
- **Worker details:** In the Activity task trail, a native disclosure shows available worker status, model, recent notes, PR and child progress. The task link opens full detail. `#in-progress` and `#fleet` now select subsets of this same list.
- **1-click `Ask` shortcut:** Every card/row in `#in-progress`, `#fleet`,
  `#questions`, `#delegations` (when a task ID is present), and `#ready`
  includes a compact **Ask** button. Clicking **Ask** reveals Desk Chat if
  hidden (mobile tab or desktop `Inbox` layout), inserts `<id>: ` into the
  composer without losing an existing user draft or duplicating an existing
  `<id>: ` prefix, focuses the composer with the cursor at the end, scrolls it
  into view, switches Vim mode to `INSERT` when active, and never auto-sends.
- **Task-aware Autonomy Level Menu:** Every task card/row in `#questions`,
  `#in-progress`, `#ready`, and `#fleet` renders its autonomy badge (`L4`,
  `L8 · 3h left`, etc.) as an accessible clickable button powered by the
  zero-dependency embedded module `web/inbox/autonomy_menu.js`. Clicking the
  badge opens a persistent popover (or mobile bottom sheet on `< 960px`) built
  from the single authoritative Levels 0–9 ladder in `autonomy.go`:
  - *Task-aware context:* Displays current effective level, active lease
    expiry/remaining time, inherited global level, and any active block or
    elevated merge/rollout class (highlighting the minimum level that unblocks
    a waiting `C7`/`C8` gate or repo `merge_class`, with per-task explanations
    for each level).
  - *Time-boxed L8/L9 leases:* Selecting **L8** or **L9** reveals an explicit
    duration selector (`1h`, `4h`, `8h`; defaulting to `4h` for L8 and `1h`
    for L9) with a clear notice that the elevation expires automatically back
    to the prior level.
  - *Reset to default:* Tasks with an explicit override or active task lease
    offer **Reset to default** (`action: "reset"`), removing the task override
    and lease so the task inherits the global level again without ever
    touching global autonomy settings.
  - *Safe opt-in coordinator resume:* An unchecked-by-default **Resume /
    notify coordinator** checkbox appears **only** when the task is waiting on
    an eligible structured, non-critical `above_level` gate and the chosen
    level covers the blocked class. Both UI and server strictly refuse
    coordinator resume for `RUN:` commands, `CRITICAL` cards, Layer 2 dialogs,
    unstructured `needs_me` questions, waits exceeding standing max, or active
    live approval prompts, and autonomy updates never directly prompt a
    waiting `needs_me` worker.
  - *Refresh survival:* Mounted once on `document.body`, the popover stays
    open across SSE / `/desk.json` updates without losing the user's draft
    selection, lease choice, resume toggle, or keyboard focus, and pauses the
    optional 30s full-page reload while open.
- **Inline Triage / Close on `#stale-triage` & `#questions` (`POST /desk/close`):**
  Powered by the zero-dependency embedded module `web/inbox/triage_actions.js`,
  every closable card in `#stale-triage` and `#questions` (including parked
  questions) exposes a **Close** button with a mandatory two-step confirmation
  flow:
  - *Guided reason & explicit confirmation:* Clicking **Close** never closes on
    the first click; it reveals an inline panel with a required reason input
    (pre-populated with a guided suggestion such as `Stale triage: <reason>`
    for `close?` triage cards, and blank on `prioritize` or `#questions` cards)
    plus explicit **Confirm Close** and **Cancel** buttons. Pressing `Enter` in
    the reason field moves focus to **Confirm Close** without auto-submitting;
    `Escape` or **Cancel** dismisses the panel cleanly.
  - *Refresh survival:* In-progress close drafts, focus, and cursor selection
    survive live SSE / `/desk.json` refreshes and pause the optional 30s
    full-page reload while open.
  - *Human-gated close & cleanup:* Confirming posts to `POST /desk/close`
    (preceded by a fresh target-bound WebAuthn passkey assertion via
    `POST /desk/close/assertion/options` on self-host sessions), closes the
    task via the human operator path with evaluator and device/passkey audit
    notes, clears any active snooze on the task, and archives related obsolete
    stale-triage inbox entries for that task only.
- **Worker Model / Provider & Quota-Wait badges + 1-click `Nudge` (`#in-progress` & `#fleet`):**
  - *Read-only runtime metadata:* Rows in `#in-progress` and `#fleet` (and
    their expanded **Details** panels) display the active worker's model /
    provider (`worker_provider`, `worker_model`) and any active quota, rate-limit,
    cooldown, or retry-backoff wait indicator (`quota_wait`) sourced strictly
    from live RPC status, Pi session metadata, and ticker backoff state —
    omitted cleanly whenever unavailable and never fabricated.
  - *1-click `Nudge` shortcut:* Every `#in-progress` and `#fleet` row includes
    a compact **Nudge** button alongside **Ask** that drops a clear, safe nudge
    prompt referencing the task ID (and any active quota/cooldown wait) into
    the Desk Chat composer, reveals and focuses the composer (switching Vim
    mode to `INSERT` when active), preserves any unrelated existing draft, and
    never auto-sends or bypasses safety gates.
- **Ready-to-Merge PR quick action (`#ready`):** Every `#ready` PR card
  includes an **Ask Desk to merge / roll out** button alongside **Open on
  GitHub ↗**. Clicking it reveals Desk Chat if hidden, pre-fills the composer
  with `<id>: merge / roll out PR #<num>` (preserving any unrelated existing
  draft), focuses the composer, and never auto-sends or silently merges on
  click.
- **Pending delegation results (`#delegations-pending` at the top of `#delegations`):**
  Unacknowledged actionable delegation results (`delegation_done` /
  `delegation_failed`) render in a dedicated block at the top of `#delegations`
  (outside the Desk Chat panel so chat timeline height is never clipped or
  squeezed), complete with a live count badge, an **Ack all** button, per-result
  **Ack** buttons pinned top-right, compact 3-line clamped summaries with an
  accessible **Show more / Show less** expand/collapse toggle, and clean
  vertical scrolling when many results are pending. Live snapshot/SSE updates,
  overflow recovery (when more than 16 `decision_needed` references exist),
  optimistic hide with error rollback on **Ack** / **Ack all**, and `#delegations`
  search/filter bars and bounded windowing all work together cleanly. Raw
  `decision_needed` handoff references remain excluded from this block because
  Needs You decision cards already present them with full questions,
  recommendations, and signed one-time tap links; daemon prompt attachment on
  `desk-daemon.sock` remains unchanged. The block stays hidden whenever zero
  actionable unacknowledged delegation results remain, including immediately
  after acknowledging the last one.
- **Explicit context rotation:** Clicking **New context** calls
  `POST /desk/rotate` between settled turns, appending a visual
  `Model context rotated` divider while keeping all earlier chat messages
  visible in the timeline.
- **Graceful opt-in degraded mode:** When the supervised background desk
  daemon is not running, the chat pane displays a calm offline/opt-in banner
  (`quartermaster desk daemon start`), preserves any local draft, and renders
  any historical timeline read-only while Needs You decision cards and
  Delegations & Fleet continue operating normally.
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
    description/design/acceptance criteria (sharing the `qm_desk_markdown_v1`
    **Markdown / Raw** preference with `/desk`), milestones, and full
    chronological notes.
  - *Direct management actions:* Reuses the exact **Autonomy Level Menu**
    (`POST /desk/autonomy`) and **Inline Close** (`POST /desk/close`) flows,
    provides **Ask Desk about `<id>`** (`/desk?ask=<id>`) and **Nudge / Resume**
    (`/desk?ask=<id>&action=nudge` when a worker is attached) composer deep
    links, and includes a human-gated **Add Note** form
    (`POST /desk/tasks/<id>/note`).
- **Safe, live-store-backed task-ID linkification (`web/inbox/task_links.js`):**
  Every task ID rendered across dashboard sections (`#prompts`, `#questions`,
  `#plans`, `#proposals`, `#ready`, `#delegations`, `#in-progress`,
  `#stale-triage`, and `#fleet`) and mentioned in Desk Chat messages (user
  bubbles, assistant Markdown inline text and inline code, and assistant Raw
  mode) or task detail descriptions/notes links cleanly to `/desk/tasks/<id>`:
  - *Zero false positives:* Only IDs confirmed against the live store — seeded
    from `/desk.json` `task_index` and resolved on demand in debounced, bounded
    (`<= 64`) `POST /desk/tasks/resolve` batches with negative caching — become
    links. Lookalikes (`t-shirt`, `us-east-2`, `pi-rpc`, `dry-run`, `utf-8`,
    UUIDs, dates), fenced code blocks, existing Markdown links, URLs, emails,
    hostnames/paths, CLI flags, and HTML attributes are never linkified.
  - *Clean navigation & composer deep links:* Clicking a task-ID link inside an
    expandable dashboard row stops event propagation so row expand/collapse
    controls never swallow navigation. Navigating to `/desk?ask=<id>` (or
    `/desk?ask=<id>&action=nudge`) validates `<id>` strictly as a canonical
    task ID, pre-fills the composer safely without ever auto-sending or
    reflecting untrusted URL text, and strips `ask`/`action` from the URL via
    `history.replaceState`.
- **In-process snapshot caching, compression, conditional refresh, & bounded list
  windowing:**
  - *Short-TTL viewer-agnostic snapshot cache:* `serve-desk` caches the
    viewer-agnostic dashboard base snapshot in process for a short bounded TTL
    (3s) with singleflight coalescing, local state-directory mtime checks, and
    immediate synchronous invalidation across every state-changing `/desk/*` and
    `/tap/*` POST handler. Authentication (`requireDeskAuth`), per-viewer
    identity overlay (`Viewer` and `Autonomy.SelfHost`), and brand-new
    per-request CSP nonces always execute before any cache hit or conditional
    response.
  - *Gzip & conditional `ETag`/`304`:* Both `/desk` and `/desk.json` negotiate
    `Accept-Encoding: gzip` (`Vary: Accept-Encoding`), and `/desk.json` emits a
    per-viewer `ETag` and honors `If-None-Match` (`304 Not Modified`) while
    keeping `Cache-Control: no-store` and framing/CSP headers intact.
  - *Bounded initial list rendering with full-list filtering:* Large lists
    (`#delegations` and `#stale-triage`) render an
    initial 40-item window with incremental **Show more** controls while keeping
    exact full counts in header pills/headings, complete canonical arrays in
    `/desk.json`, lazy row-detail rendering on expand, and instant client search
    and chip filtering across the full backing list.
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
security model as existing tap routes — with zero weakening:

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
