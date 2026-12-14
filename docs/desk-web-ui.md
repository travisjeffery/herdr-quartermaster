# Tailnet Desk Web UI & PWA (`/inbox`)

The Tailnet Web Inbox (`/inbox`) is a responsive desktop, laptop, and mobile
Web UI / PWA embedded directly inside the `quartermaster` binary with zero
external CDN, font, script, or stylesheet dependencies. It unifies three live
operator surfaces behind Quartermaster's existing Tailscale-bound tap server:

1. **Streaming Desk Chat** backed by the opt-in supervised background desk
   daemon (`docs/desk-daemon.md`),
2. **Needs You decision cards** (live approval prompts, active and parked
   `needs_me` questions, pending checked execution plans, distill proposals,
   and ready-to-merge PRs),
3. **Delegations & Fleet visibility** (active, parked, and recent delegations
   plus live fleet thread status).

## Responsive layout & PWA support

- **Wide desktop (`>= 1360px`):** three-column split workspace showing
  Streaming Desk Chat on the left, Needs You decision cards in the center, and
  the Delegations & Fleet sidebar on the right, with a header layout switcher
  (`Split`, `Chat`, `Inbox`).
- **Laptop (`960px`–`1359px`):** two-column split workspace with a sticky
  Desk Chat pane alongside Needs You and Delegations & Fleet.
- **Phone / Mobile PWA (`< 960px`):** single-column touch-friendly layout with
  a sticky bottom tab bar (`Desk`, `Needs You`, `Fleet`), `viewport-fit=cover`
  safe-area padding (`env(safe-area-inset-*)`), light/dark `prefers-color-scheme`
  support, and Add-to-Home-Screen PWA metadata (`/inbox/manifest.webmanifest`
  and `/inbox/icon.svg`, both embedded in the binary and served behind the
  same Tailnet authentication).

## Streaming desk chat routes

All new routes are mounted on the existing Tailscale-bound tap server:

| Method & Path | Behavior |
| --- | --- |
| `GET /inbox/desk/status` | Live desk daemon status (or read-only offline status when the daemon is not running). |
| `GET /inbox/desk/snapshot` | Point-in-time read-only projection (`stream_id`, `base_seq`, `last_seq`, `cursor`, `status`, recent `events`, `inputs`, `uncertain_inputs`, `handoff_refs`). Falls back read-only to disk when offline. |
| `GET /inbox/desk/events` | Strictly render-only Server-Sent Events (`text/event-stream`) supporting `Last-Event-ID` / `?cursor=<stream_id>:<seq>` resume. Stale or mismatched cursors return HTTP `410 Gone` (`reset_required`) or mid-stream `event: reset_required`, prompting the UI to reload `/inbox/desk/snapshot` automatically. |
| `GET /inbox/desk/inputs` | Read-only inspection of durable submitted inputs (optional `?input_id=` or `?uncertain=1`). |
| `POST /inbox/desk/messages` | Idempotent prompt admission carrying client-generated `input_id`, `client_id`, and `text` (`202 Accepted` on first admission, `200 OK` with `deduped: true` on equal-payload retry, `409 Conflict` on mismatched payload). |
| `POST /inbox/desk/rotate` | Settled between-turn model-session rotation (`{"fresh": true, "reason": "web_ui"}`). Replaces only the model session while preserving `stream_id`, monotonic `seq`, and the entire UI timeline; refuses with `409 Conflict` (`unsettled`) if a turn or input is active. |
| `POST /inbox/desk/ack` | Acknowledges unacknowledged delegation results (`{"ids": ["dlg-..."]}`) and emits a `desk_ack` timeline event. |
| `POST /inbox/desk/reconcile` | Explicitly reconciles an `uncertain` input (`{"input_id": "...", "decision": "acknowledged", "note": "..."}`) without ever auto-resending it to the model. |
| `GET /inbox/manifest.webmanifest` | Embedded PWA web app manifest (`start_url: "/inbox"`, `display: "standalone"`). |
| `GET /inbox/icon.svg` | Embedded vector app icon. |

## Client behavior & failure handling

- **Client-owned unsent drafts:** Unsent text in the composer is persisted in
  browser `localStorage` (`qm_desk_draft_v1`) across reloads, disconnects,
  snapshot resets, and model-context rotations. SSE replay never overwrites
  or clears the composer.
- **Idempotent retries:** Before sending, the UI generates a stable `input_id`
  and pairs it with the exact draft text in `localStorage`. If a network drop
  interrupts submission, retrying sends the exact same `(input_id, text)` so
  the daemon deduplicates without double-sending. Editing the draft allocates
  a fresh `input_id`.
- **Input states & uncertain recovery:** Each submitted message surfaces its
  durable state (`admitted`, `running`, `done`, `failed`, `uncertain`,
  `reconciled`). Any `uncertain` inputs (for example after an unexpected crash
  mid-turn) appear in a dedicated recovery banner showing read-only
  `session_confirmed` evidence with explicit **Acknowledge & clear** and
  **Copy to draft** controls — never automatic resend.
- **Markdown / Raw toggle:** Assistant text replies render as safe,
  DOM-constructed Markdown by default (headings, emphasis, inline code, fenced
  code blocks including unclosed streaming fences, nested lists, blockquotes,
  horizontal rules, basic tables, and safe `http:`/`https:` links). The desk
  toolbar's **Markdown / Raw** toggle persists in browser `localStorage`
  (`qm_desk_markdown_v1`) and switches all assistant text bubbles immediately
  without losing unsent drafts, thinking-disclosure open state, scroll
  position, or live streaming deltas.
- **Pending delegation results strip (`#desk-handoff-strip`):** Displays only
  actionable unacknowledged delegation results (`delegation_done` /
  `delegation_failed`) with human-readable titles/summaries, status and bead
  badges, and working **Ack** buttons (both on initial server render and across
  live snapshot/SSE updates). Raw `decision_needed` handoff references are
  excluded from the strip because Needs You decision cards already present them
  with full questions, recommendations, and signed one-time tap links; daemon
  prompt attachment on `desk-daemon.sock` remains unchanged. The strip stays
  hidden whenever zero actionable unacknowledged delegation results remain,
  including immediately after acknowledging the last one.
- **Explicit context rotation:** Clicking **New context** calls
  `POST /inbox/desk/rotate` between settled turns, appending a visual
  `Model context rotated` divider while keeping all earlier chat messages
  visible in the timeline.
- **Graceful opt-in degraded mode:** When the supervised background desk
  daemon is not running, the chat pane displays a calm offline/opt-in banner
  (`quartermaster desk daemon start`), preserves any local draft, and renders
  any historical timeline read-only while Needs You decision cards and
  Delegations & Fleet continue operating normally.

## Always-on desk daemon setup

To keep `/inbox` desk chat available across crashes, logins, and reboots,
install the background desk daemon user service (see
[Supervised background desk daemon](desk-daemon.md#running-as-a-background-service)
for full details):

```sh
quartermaster desk daemon install
```

- **Optional `[desk]` config toggles:** In `config.toml`, set `[desk]`
  `daemon = true` so bare `quartermaster desk` attaches to the same daemon as
  `/inbox`, and `inbox_socket = true` to let the daemon receive
  `desk-inbox.sock` wakeups when no in-process desk TUI owns that socket.
  (`serve-desk` still serves `/inbox` and `quartermaster desk attach` even if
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

1. **Tailnet peer identity & revocation:** Every `/inbox/desk/*` and PWA asset
   route enforces `s.authenticate(r)` (Tailnet source IP, FC-2 self-host
   exclusion, `tailscale whois`, `[tap] devices` allowlist), live `[tap]`
   policy and `tap/secret` checks, and runtime refusal of configured worker
   host tailnet nodes (`[hosts.<name>] tailnet_node`). Active SSE streams
   re-verify device authorization and device stability on every frame and
   heartbeat, cutting off immediately with zero further bytes upon revocation.
2. **Framing denial & tight CSP:** Every `/inbox/desk/*` and PWA asset
   response sets `Content-Security-Policy` with `frame-ancestors 'none'`,
   `default-src 'none'`, `script-src 'none'`, and `connect-src 'self'`, along
   with `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, and
   `Referrer-Policy: same-origin`. `/inbox` keeps `Content-Security-Policy:
   frame-ancestors 'none'` and `X-Frame-Options: DENY` on the HTTP response
   and embeds a per-request cryptographic nonce CSP (`script-src 'nonce-...'`,
   `style-src 'nonce-...'`, `connect-src 'self'`, `default-src 'none'`) in
   `<head>`.
3. **Same-origin POST protection:** Every state-changing POST
   (`/inbox/desk/messages`, `/inbox/desk/rotate`, `/inbox/desk/ack`,
   `/inbox/desk/reconcile`) calls `requireSameOriginPost` (Origin,
   `Sec-Fetch-Site`, `Sec-Fetch-Dest`, `Referer`) after authentication and
   before reading request bodies or contacting the desk daemon.
4. **Hard authority wall:** Desk chat submission only admits chat input to
   the desk daemon. It can never answer an approval prompt, answer a
   `needs_me` question, approve a checked execution plan, approve/dismiss a
   distill proposal, mint links, or spend tap nonces. Decision cards continue
   to require explicit per-card confirmation over signed one-time links.
5. **XSS-safe rendering:** Server-rendered templates rely on Go `html/template`
   contextual escaping and safe `http`/`https` URL validation. Client-side
   rendering (including assistant Markdown formatting) constructs DOM nodes
   strictly with `document.createElement`, `document.createTextNode`, and
   `textContent` (never `innerHTML`, `outerHTML`, `insertAdjacentHTML`, or
   dynamic script evaluation), and validates rendered links strictly as
   `http:`/`https:` with `target="_blank" rel="noopener noreferrer"`.
