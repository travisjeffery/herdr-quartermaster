# Activity in Web Desk

Desk has two views: **Chat** and **Activity**. Activity opens on the Catch-up queue; use **All tasks** (`scope=goals`) to browse by goal or **Attention needed** to act. Live Sessions render at the bottom of Activity. Attention is reachable from the header, sidebar and phone navigation, including while a timeline is collapsed. Prompts, questions (including RUN commands), plans, proposals, ready PRs, pending delegation results and blocked tasks do not depend on a marker being expanded; Attention is the Catch-up queue plus blocked tasks the queue does not already ask about; in Attention, repeated safety alerts collapse to the latest per task under a collapsed Notices group. A plan or coordinator decision without a task stays standalone. A coordinator outage appears once per inbox source; when the Desk decision is available, it includes the recorded recovery instruction. Parked questions have their own filter.

| Previous entry | Activity destination |
| --- | --- |
| `#fleet`, `#in-progress` | Active tasks or in-progress tasks, with the same grouped trails as All tasks |
| `#inbox`, `#needs-you` | Attention needed |
| `#prompts`, `#questions`, `#parked`, `#plans`, `#proposals`, `#ready` | The corresponding decision filter; parked disclosures open |
| `#run-<task>` | Questions, retaining the exact RUN fragment |
| `#delegations`, `#delegations-pending`, `#stale-triage` | Delegations, pending results, or stale triage |
| `/desk/tasks/<id>`, `/desk?ask=<id>[&action=nudge]`, `#desk` | Full task detail, existing Chat draft shortcut, Desk Chat |

Filter URLs are bookmarkable GETs, e.g. `/desk?scope=attention#activity`. `/inbox` and `/inbox/` redirect to Attention needed after authentication, retaining more-specific legacy fragments; `/desk.json` and `/inbox.json` retain their existing contracts. Signed `/tap/<token>` options, `/desk/plan/<digest>`, and `/desk/distill/<id>/<action>` open the in-page decision sheet on `/desk`; their standalone confirmation pages remain the direct-link and no-JavaScript fallback. Opening a timeline marker only reveals context. A Decision marker opens the [decision review panel](activity-decision-panel.md); answering a matching marked issuance requires explicit confirmation and a fresh passkey. Opening alone never acknowledges, approves, sends a message or changes a task. Reload to re-read the timeline. If a navigation would unload staged Chat images, the browser asks whether to leave. Staying keeps the images in the current composer; they are never saved to draft storage.

## Find a task or decision

Use **Find a task or decision** at the top of Activity, or **Browse with filters**. The GET form searches all pages of the current authorized snapshot, not just the 32 visible rows. Enter a full ID, an ID suffix, the task title, a visible question or option label, or a local Desk task link. Task URLs must use the local listener's origin or the root-relative task path. They match one ID; the link is never fetched and its query and fragment aren't reused.

Exact IDs come first, then suffixes, titles and decision labels. All candidates stay available. Within each tier the selected Activity clock orders results, with missing dates last and stable ID ties. A task appears once even with multiple parents. Expand a matching card to use its existing confirmation links. Prompt matches use the task title and menu labels, not pane text or marker summaries that may include prior conversation or commands. Search omits the pane header from results; the original prompt remains in Attention. A plan marker label or displayed short digest finds every matching card, including shared prefixes. Each card keeps its own full-digest confirmation link. Search doesn't approve anything or look through worker notes, chat, evidence, plan steps or action URLs.

Filter by **Task state** (including closed), **Goal** (including ungrouped and standalone cards) and **Attention only**. The Attention and In progress shortcuts carry their filter into a search. Parked decisions do not count as active. A hidden match reports which filters excluded it; counts can overlap. **Clear filters** keeps the query and order. Page links and **Back to Activity** on a task restore the search. Missing references mean unavailable in this snapshot, not that the task does or doesn't exist elsewhere. Unroutable task IDs remain searchable as text. Search terms are part of the page URL; don't enter secrets.

## What is and is not mapped

* **Groups** are explicit task parent fields and `parent-child` edges. A parent with no parent of its own appears with its children. A task with multiple recorded parents appears in each applicable group. A stored task ID without a detail route is shown as text and still participates in grouping and history. Ungrouped means no recorded parent; no title, dotted ID, chat mention or result text is parsed for relationships.
* **Dependency blockers** use the same `blocks` edges as the board. An open task waiting on a visible, non-closed prerequisite appears in Attention without changing the task's recorded status or last activity time. Closed prerequisites and non-blocking relations do not create waits. When there is no decision or dependency reason, the row shows the observed worker wait (including quota cooldown) before falling back to an unknown blocker.
* **Created / Closed** use the task record's `created_at` / `closed_at`. A missing creation date produces no creation marker. Ordering uses the latest *dated marker*, or the creation date for the Created sort. Groups use their earliest member creation and latest member activity, filtered before sorting. Missing dates sort last in both directions, then stable IDs break ties. Worker presence, housekeeping, `updated_at`, checks polling and SSE ticks never advance these clocks.
* **Prompt deliveries** join `message.delivered.subject.bead` and `subject.message`, or the durable delivered message's `to.bead` and ID. `messages.go` puts the **sender's kind** in the protocol event audience; only operator-originated deliveries qualify. A delivery marks transport acceptance, not an assistant reply. Context exposes the message reference, not the body. PostgreSQL selects only matching headers, IDs and clocks; the legacy adapter reads retained protocol segments and decodes typed message headers. All retained mapped IDs participate in ordering. Two different IDs are distinct even when their text is identical. Redelivery of one ID is not a new turn.
* **Delegations** use the immutable request's `bead`, ID and `created_at`; a terminal response uses the same delegation ID and `finished_at` with a distinct marker kind. Result bead references are not recipients. Notifications aren't replies, cancellation isn't a reply, and later amended text is not backdated. Older records outside the current Desk delegation list have metadata-only context.
* **Milestones** come from task-addressed milestone rows (PostgreSQL primary key) or append-ordered legacy cards (record position). Their own `at` supplies the clock. Separate records are not merged by text. Evidence blobs and capability URLs are not copied into a marker.
* **Decisions** use active Web Desk questions/prompts, or a persisted unreadable-prompt notice when its worker is still blocked without a readable prompt. Parked and already-answered questions are not current waits. Recorded notices supply their own clock, with a matching structured card timestamp when available. Note-only questions have no invented time. Pending checked plans join only by explicit task ID; each full digest contributes one decision marker dated by its latest recorded plan event. Standalone plans stay on their own cards. Action credentials are never embedded in the trail. The decision panel can resolve an issuance-bound marked question to its existing confirmation flow; ordinary questions remain read-only from markers.
* Global Desk inputs and assistant chat turns do **not** persist a task foreign key. Unflagged worker tells need not create a typed message. No transcript is opened, and no missing chat turn is synthesized. Trimmed, unavailable or incomplete history may leave a partial timeline, not a conclusion about progress.

Rows are paged after sorting. Within a displayed row, **+N** opens every omitted marker, in order. Tab to a marker and use Enter or Space for its timestamp and context; use the task title for full detail.

## Closing a task

Use **Close** beside an eligible task’s status in Activity, in Activity search results, or in the task detail action bar. No question or worker is required. Enter a reason, then use **Confirm Close**. Enter in the reason field only moves focus to confirmation. **Cancel** or Escape in the field discards the draft without a write. The existing server checks and any required passkey verification still apply.

While editing on task detail, **Refresh** checks status and notes in place. Drafts stay in memory, not across a browser reload. A rejected close leaves the reason editable. A successful close retires matching actions on the page, including a search hit’s decision cards, without navigating away; reload for the latest timeline and ordering.

To test Close against intercepted synthetic requests, run `GOAL_CLOSE_BROWSER=1 go test -count=1 -run '^TestGoalCloseCards$' .` with the browser tools below.

## Synthetic evidence

[Search desktop](images/goal-activity/search-desktop.png) · [Search mobile](images/goal-activity/search-mobile.png) · [Desktop](images/goal-activity/desktop.png) · [Mobile](images/goal-activity/mobile.png) · [Desktop attention](images/goal-activity/desktop-attention.png) · [Mobile attention](images/goal-activity/mobile-attention.png). These are fictional fixtures rendered by the same templates as Desk, not a live session or a Muse screenshot.

To reproduce with Go, Node, Playwright and Chromium already available:

```sh
out=$(mktemp -d)
GOAL_PREVIEW_DIR="$out" go test -count=1 -run '^TestGoalActivity|^TestGoalSearch' .
node web/inbox/goal_activity_preview.cjs "$out"
node web/inbox/goal_search_preview.cjs "$out"
```

`NODE_PATH` may point at an existing Playwright installation; `CHROMIUM` may point at the installed browser. The harness intercepts requests inside an isolated browser and serves only synthetic pages. It never connects to a running Desk.
