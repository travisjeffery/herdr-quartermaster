# Quartermaster Board TUI (Mobile & Desktop)

`quartermaster board` is a pure-Go terminal UI designed to work smoothly both
over SSH on mobile terminals (such as Moshi on narrow portrait/landscape
screens) and on wide desktop terminals (such as Ghostty or Rex inside Herdr).

The workflow is built so routine decisions never require typing into a
coordinator prompt: open the **Needs You Decision Queue** (`Q`, or launch
directly with `quartermaster board --queue`), triage approvals, recommendations,
`RUN:` commands, and snoozes straight in the TUI, and reserve `@` / the
coordinator prompt for genuinely new or ad-hoc requests.

## Launching

```sh
# Full board (all open beads grouped by state)
quartermaster board

# Decision Queue directly (only items waiting on your input)
quartermaster board --queue

# Decision Queue with the cursor on one exact pending question
quartermaster board --decision dec-0123456789ab
```

## Decision Queue (`Q` / `--queue`)

The Decision Queue filters to items waiting on human input and sorts them by
urgency:

1. Live worker approval prompts (`PROMPT`)
2. `CRITICAL:` `needs_me` questions (`CRITICAL`)
3. Structured `QUESTION:` / `OPTIONS:` decisions (`DECIDE`, showing `C<n>` and `★rec<N>`)
4. Manual `RUN:` commands (`RUN`)
5. Free-text `needs_me` questions (`QUESTION`)

Snoozed non-prompt, non-`CRITICAL:` items are hidden by default (`H` toggles
them back into view).

### Filtering the queue (`/`)

Press `/` in the Decision Queue to narrow it by bead ID or title. Every word
must appear, in any case, so `/beta flag` finds `Beta rename fixture flag`.
The queue keeps its usual urgency order, and snoozed or just-answered items
stay hidden.

- While you type, every key edits the query, including `1`–`9`, `f`, `t`,
  `z`, `y`, `c`, `space` and `q`. Nothing is picked, confirmed, copied or
  snoozed, and taps and scrolling are ignored. `⌫`, `^w` and `^u` edit.
- `↵` keeps the filter and goes back to moving through the queue. It never
  opens or answers anything. `esc` clears the query.
- A kept filter is shown under the title as `/query  (esc clears)`, and the
  title counts matches as `2 of 5 waiting`. Press `esc` once to clear it.
  The next `esc` leaves the queue.
- When nothing matches but items are still waiting, the queue says
  `no waiting item matches /query`. That is different from `all caught up`.
- Only matching items can be selected, opened, answered or tapped. `]`/`[`
  and auto-advance in the Answer view step through the matches only.
- The selection follows its bead across refreshes and reordering. If an edit
  to the query hides the selected item, the most urgent match is selected.
- The queue filter is separate from the main board's `/` filter. Neither
  narrows nor changes the other.

### Opening one exact question (`--decision`)

`quartermaster board --decision <dec-id>` opens the Decision Queue with the
cursor on one pending `needs_me` question, numbered or free-text. The id is
the opaque decision id `GET /v1/decisions` reports. It is derived from this
installation, the bead, and the question's hash. It carries no question text,
options, class, or answer.

The flag only moves the cursor:

- Nothing is selected, typed, sent, noted, or minted. To answer, use the
  board's usual keys and confirmation: `1`–`9` then `y`, or `t`, the text,
  then `y`. The answer applies to the question as it reads at that moment.
- The board refuses, and opens nothing, unless the id names exactly one live
  question. It never falls back to the bead's current question. It refuses
  when:
  - the id is malformed, unknown, or from another installation;
  - the question was edited, answered, or left `needs_me`;
  - the question is waiting behind a `RUN:` command;
  - the bead's worker is working again, or is also waiting at an approval
    prompt;
  - there is no interactive terminal.
- If that question changes while the board is open, the status line says the
  id no longer names it.
- Ids for approval prompts are refused, because a prompt's hash exists only
  on the worker's screen. Ids for decisions that exist only as a structured
  question card, with no `QUESTION:` note on the bead, are also refused.
- If the same question is asked again after an answer, it gets the same id.

A question you open this way is no more verified than any other board answer.
The board is a local surface that any process running as you can drive, so
`--decision` is not a check of who is answering. It adds no HTTP route, and the
tap server still refuses requests from this machine, including loopback.

### Zero-friction triage actions

- **Direct `1`–`9` option picking everywhere:** press `1`–`9` (or tap/click an
  option in the wide split preview or Answer view) directly from the Decision
  Queue, main board (on structured `needs_me` beads), or Answer view. The chosen
  option highlights inline (`❯`) with an inline confirmation banner — press `y`
  or `↵` to send, `e` to attach a note, another digit `1`–`9` to switch options,
  or `n`/`esc` to cancel. Press `t` to enter a custom free-text answer.
- **Immediate optimistic answer feedback:** submitting an option (`1`–`9`),
  custom free-text answer (`t`), approval prompt choice, `RUN:` completion, or
  direct worker reply immediately marks the row, detail/preview pane, and Answer
  view as in-flight (`✓ sending:` / `✓ Submitting:`), blocks accidental
  duplicate submissions while the write and reload are pending, transitions to
  `✓ answered:` once recorded, and rolls back cleanly with an error status if
  the write fails.
- **Section-stable cursor and scroll position:** when answering, snoozing,
  closing, or changing status moves the selected item out of its section or
  filtered view, the cursor stays at your place in that section (next row,
  previous row if last, or nearest selectable row if the section emptied) and
  preserves the list scroll offset instead of following the moved item to the
  bottom or jumping back to index 0. Moving to another row while a previous
  answer is still in flight keeps focus on your new row when the async reload
  completes.
- **Accept recommendation in one confirm (`f` in queue/list, or `f` / `↵` inside Answer view):**
  confirms the worker's stated `★` recommendation (`y/n · ↵ send · e +note`).
- **Scannable Open Question, Done, and History panes:** wide split and detail
  views separate the crisp Question, highlighted `★ Recommendation`, and
  numbered Options above longer `Details`/`Evidence` prose, surface completed
  milestones under `Done` (`✓`), and cap verbose `History` notes with hanging
  indents so progress is scannable at a glance (`b` pages the full task detail).
- **Auto-advance through the queue:** opening any item from the Decision Queue
  (`↵` / `A`) displays its queue position (`[1/N]`), lets you step with `]`/`[`,
  and automatically advances to the next waiting item after you answer, complete
  a standalone `RUN:`, or snooze.
- **Native `RUN:` cards (`A` or `↵` on a `RUN:` item):** displays the exact
  command and reason. In the terminal Board (including over SSH on a phone),
  press `c` to copy, or, **after an actual attempt**, press `d` / `↵` or tap
  **Report outcome**, enter the actual single-line result (failure is valid),
  and confirm. This does not execute or withdraw a command. The legacy Web
  Inbox and signed question/approval links are not command-result forms.

  Recording `RAN:` requires the exact `needs_me` revision the Board checked.
  If another writer reports the command first, or the backend cannot guard
  the append, the Board writes nothing. A standalone report then returns the
  task to `in_progress` with a second revision-guarded update and prompts an
  idle worker. If that update loses a race, the saved report stays recorded;
  the Board does not retry the write or prompt the worker.

  With a subsequent unanswered question, the Board shows the command first
  and keeps the question visible but unselected.
  Reporting just that command leaves the task in `needs_me` without prompting
  the worker. Reopen the question separately. The form is tied to the notes
  shown; changed notes, multiple or repeated commands in the current wait,
  and unclear sibling waits are not safe to report. No default result or
  automatic retry is supplied. On the PostgreSQL store the Board offers no
  report action; the disabled-by-default authority path for structured waits
  is described in [Board command reports](board-command-reports.md).
- **Snooze (`z`):** available from the main board, Decision Queue, and Answer
  view (`1 2h · 2 4h · 3 1d · 4 3d · 5 1w · 0 clear · t custom`).

## Responsive Layouts (`L`)

`quartermaster board` automatically adapts on startup and instantaneously on
terminal resize (`SIGWINCH`):

| Terminal width | Auto layout | Behavior |
|---|---|---|
| `< 80` cols (mobile / Moshi) | `compact` | 2-line touch-friendly cards keeping bead ID, priority, badges (`★rec`, `C<n>`, `PROMPT`, `RUN`), and title readable down to ~40 cols, with concise mobile hints. |
| `80–129` cols | `standard` | Classic single-line table with optional stacked detail pane (`space`/`v`). |
| `>= 130` cols (desktop / Ghostty / Rex) | `wide` | Live side-by-side split pane: list or Decision Queue on the left, live decision preview + detail pane on the right (`J`/`K` scrolls right pane). |

Press `L` at any time to cycle `auto → compact → standard → wide`.

## Mouse, Touch, Clipboard, and SSH

- **SGR 1006 mouse & touch:** tap/click rows to select, tap a selected row to
  act/open Answer or Detail, tap numbered options directly inside Answer view,
  tap `y` / `n` / `e` on confirmation bars, tap row 0 to toggle the Decision
  Queue, and use scroll wheel / two-finger scroll. Mouse tracking is cleanly
  restored on exit and during pager handoff (`b` / `V`).
- **Instant redraws:** both `SIGWINCH` resizes and background data/action
  completions wake the event loop immediately over an internal self-pipe.
- **OSC 52 clipboard & SSH links:** `y` (copy bead ID), `p`/`c` (copy `RUN:`
  command), and `o`/`l` (open PR/Linear over SSH or headless sessions) emit
  OSC 52 clipboard sequences so copies land directly on your phone or laptop
  clipboard over SSH.
