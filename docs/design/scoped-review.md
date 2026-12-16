# Scoped review admission

`quartermaster desk action approve owner/repo#N FULL_HEAD --key K` requests **one review**, not a merge or deployment. Use a lowercase repository and full 40-character lowercase head SHA. The key identifies the request, not the permission. Reusing it returns status; changing the request under that key fails. There is no `--wait` or free-form goal.

**This build cannot approve a review.** The Layer 2 supervisor reports a blocker immediately: it has no authenticated operator grant verifier for this operation and no runner that conditionally posts the exact review. Existing plan, dialog and command approvals cover different operations. Neither Desk text, a goal, a handoff, a caller name nor possession of the local RPC token fills the gap. Do not retry via ordinary delegation. Only offline tests supply the adapter.

## Delivery and withdrawal

- Use a running delegated pi-rpc supervisor and the same local state directory. Desk records the request and contacts Layer 2 directly. It never executes, spawns a worker, or sends the request through the model queue. The `desk-action` creator label prevents model delivery and generic replies; it confers no privilege.
- On withdrawal, run `quartermaster work cancel ID --key CANCEL_KEY` immediately, not another `desk ask`. This uses the existing caller-scoped queued-only cancellation path. For an ordinary RPC delegation, publishing delivery intent under the same lock ends this window, even before the model acknowledges. This holds for the main session and for a task coordinator lane, including one already starting for it: the lane stands down without prompting. A successful cancellation also tells a running supervisor, which drops the entry from its queue (main or waiting for a lane) at once rather than when it comes up. This does not recall a running prompt.
- `--supersedes ID` withdraws that queued request before submitting its replacement. Only one replacement can win. Withdrawal stands even if the new request is blocked. Check both IDs with `quartermaster desk status ID` after any interruption; never assume success from a submission receipt.
- The verifier must independently authenticate an expiring grant bound to the unique delegation ID, exact operation, target, revision, acting identity and policy. Preflight must re-resolve those values, check applicable review, skill, autonomy, human and credential gates, and never consult or initiate release steps. The durable queued-to-running transition consumes that one grant and excludes cancellation. A runner must enforce the same conditions at the write itself; a read followed by an unconditional write is insufficient.
- A missing or mismatched acknowledgement leaves the outcome unknown. Inspect the actual review; never replay. Restart blocks unfinished scoped records rather than reconstructing authority from the log.

## Offline measurement

Run `GOPROXY=off GOTOOLCHAIN=local go test . -run '^TestDelegationAction' -count=1 -v`. The latency test holds a fake model turn behind a file barrier for at least 150 ms. It measures ordinary prompt delivery versus entry into independent preflight, and a durable withdrawal while both the turn and preflight are still held. Ordering, not a machine-specific timing threshold, is the regression check. No external service is contacted.
