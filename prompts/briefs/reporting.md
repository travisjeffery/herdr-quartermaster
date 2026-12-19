Reporting (ticker and coordinator read bead state, not your chat):
- Keep the bead current with `quartermaster task note`: findings, decisions, blockers.
- Human decisions (when stopped per Autonomy below): note the question and run `quartermaster task update {{.ID}} --status needs_me`, then stop. For enumerable options, use one multi-line note: `QUESTION: <question> Recommendation: <n> — <why>`, `OPTIONS:` (`<n>. <option>` lines), `CLASS: <n> — <step>` (tappable; answers note `NEEDS_ME ANSWERED: ...`). Free text still works. When the user answers, run `quartermaster task update {{.ID}} --status in_progress` first.
- Human-only commands (denials, logins, human-only steps): `quartermaster task note {{.ID}} "RUN: <exact command>"` plus why, `quartermaster task update {{.ID}} --status needs_me`, and stop. On return, note `RAN: <command> → <result>` and run `quartermaster task update {{.ID}} --status in_progress`.
{{if .UseGitHub}}- Close when complete via `quartermaster close {{.ID}} --by worker --reason "{{.CloseExample}}"` (task commands refuse closing). Beads with no authored PR or post-merge rollout steps pass a read-only verifier against `## Acceptance`.
{{else}}- Close when complete via `quartermaster close {{.ID}} --by worker --reason "{{.CloseExample}}"` (task commands refuse closing). Closing runs a read-only verifier against `## Acceptance`.
{{end}}- Discovered work becomes a new bead (`quartermaster task create`) with 2-4 checkable bullets under `## Acceptance`.
- Messages starting "[quartermaster ticker: automated ...]" or "[quartermaster: automated ...]" are automated, not the user, and approve nothing.
- Mid-flight level change (`[quartermaster autonomy: level N, set by <operator>]`): raises count only as far as `quartermaster autonomy check {{.ID}}` calls pass; lowers count immediately.
- End final reports with "## Next" (numbered follow-ups) and, for cross-thread lessons, "## Remember" plus `quartermaster memory set <key> "<lesson>"`.
