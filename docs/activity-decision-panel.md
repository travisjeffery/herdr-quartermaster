# Reviewing a decision from Activity

Click a gold Decision marker, tap or hold it, or focus it and press Enter or Space. Desktop browsers with CSS anchor positioning show a popover beside the marker; a narrow screen shows a bottom sheet. Both are native modal dialogs. Opening, holding and releasing only open the review. Escape, Close and the backdrop dismiss it and restore focus. Scrolling, dragging or canceling a pending hold does not activate the marker.

**Only an explicitly passkey-marked question with a matching issuance can be answered here.** The panel shows the full live question and context, recommendation when present, options and free-text field. No answer is preselected. Choose an answer, press Confirm, then explicitly verify the choice with a fresh passkey. A canceled verification submits nothing. After the canonical tap handler confirms the answer, the panel shows its result and refreshes the affected task summaries in place; the filter, page and scroll position stay put. If a marker disappeared, focus returns to the updated row or Activity. In Attention, only the active question card with that task and issuance is retired; the active and navigation counts reconcile with the fresh snapshot. Unrelated cards and drafts aren't replaced.

A **Close** draft on the answered card is separate from the answer. Its reason stays editable without bringing back the question or its answer links. If Close fails, edit the reason and explicitly confirm again, or cancel. Enter in the reason field only focuses Confirm Close. Escape in the field or Cancel dismisses the draft and returns focus to the questions heading.

| Marker | Behavior |
| --- | --- |
| Active marked question | Recheck the exact task and `pk1-` revision against the current authenticated Desk snapshot. Fetch the original free-text confirmation link, which must still reread that same marked issuance. Only that form can start the existing target-bound WebAuthn flow. |
| Ordinary question or approval prompt | Read-only recorded context. The legacy content hash alone doesn't distinguish identical reissuances. **Ordinary inline confirmation is not implemented.** It needs a first-class issuance identity enforced by the existing writer at commit, not another UI check. |
| Pending checked plan | Only an exact task/full-digest match may link to the existing plan confirmation. The panel never approves or runs a plan. |
| RUN instruction, unreadable or historical notice | Read only. No command execution, generic answer, or lookup of a substitute decision. |
| Stale, answered, denied, unavailable or unsupported | No confirmation control. Never redirect to the newest question on a task. Browsers without native dialog support retain the read-only timeline disclosure. |

There is no new approval endpoint or credential persistence. History carries only display context and, where supported, non-secret review kind/revision. Action material is retrieved on opening and stays in the transient confirmation flow. The marked form, outcome and refreshed row are typed, non-cacheable presentation variants of existing authenticated routes; no remote HTML is parsed or inserted. The canonical `POST /tap/<token>` continues to enforce its current identity, origin, live revision, nonce, assertion, exact choice/text, commit and audit rules. Selecting or dismissing a marker is not approval.

A confirmed write is not downgraded by a failed optional refresh. If no authoritative success arrives, the UI says the outcome is **unconfirmed**, disables further submission in that panel, and does not retry. With the separate committed-answer reporting correction (#296), a confirmed save followed by a failed notification or reread can surface as recorded with its canonical warning.

## Synthetic evidence

[Desktop popover](images/goal-activity/decision-desktop.png) · [Mobile sheet](images/goal-activity/decision-mobile.png). Both use a fictional question and a disposable Chromium authenticator. No live decisions, credentials or sessions were used.

With Go, Playwright and Chromium available, run:

```sh
out=$(mktemp -d)
GOAL_DECISION_BROWSER=1 GOAL_DECISION_ARTIFACT_DIR="$out" go test -count=1 -run '^TestGoalDecisionBrowser$' .
go test -race -count=1 -run '^TestGoalDecision|^TestGoalActivity|^TestRemotePasskeyCard' .
```

`CHROMIUM` can point to an installed browser and `NODE_PATH` to its existing Playwright package. The opt-in browser test uses real DOM interaction and a virtual user-verifying authenticator. Intercepted requests are passed over an anonymous pipe to Go's isolated `httptest` handler; no listener is opened. Synthetic issuance material stays in memory. The harness checks refusal of ordinary, stale and denied cases, simultaneous plan/question markers, keyboard, tap and long-press cancellation, one confirmed marked answer, and row/focus/scroll retention. The backlog variants also make the Catch-up queue interactive, use **Later** and the queue jump, cancel a passkey confirmation with no spend, submit the verified decision in the sheet, and check **Mark caught up** on desktop and mobile.

Both Attention layouts open two Close drafts before answering. The test intercepts the answered card's Close requests with synthetic 503 responses. It checks editing, explicit retry and cancellation by keyboard and touch, including counts, retired links, and the untouched second draft. The optional artifact directory receives cropped `close-recovery-desktop.png` and `close-recovery-mobile.png` panels. Set `GOAL_DECISION_POSTCOMMIT_TEST=warning` to repeat with a confirmed answer and failed follow-up reread.
