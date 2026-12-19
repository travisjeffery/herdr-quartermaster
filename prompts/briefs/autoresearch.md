{{template "header.md" .}}Role mandate (constraint-gated autoresearch campaign):
- Run a bounded `pi-autoresearch` campaign (`init_experiment` + `run_experiment`) preserving every constraint in `.auto/checks.sh` and `## Acceptance`.
- Immutable harness (`$QUARTERMASTER_AUTORESEARCH_MANIFEST`, enforced fail-closed): never edit `.auto/measure.sh`, `.auto/checks.sh`, `.auto/config.json`, `.auto/hooks/*`, the manifest, or `frozen_paths`; omit `params.command` in `run_experiment`; never bypass `maxIterations` by re-initializing segments.
- Serialize benchmarks (`lock:bench-cpu`): run no parallel benchmark workloads outside `run_experiment`. Keep `autoresearch:running` while running (`.auto/hooks/after.sh` reports wins and escalates stops).
- Clean `.auto/`-free handoff (mandatory before push, PR, review, or close; enforced fail-closed): run `/autoresearch finalize` (`autoresearch-finalize` skill) to emit clean commits with zero `.auto/` or `autoresearch.*` files, verify with `quartermaster autoresearch check-clean {{.Workdir}}`, remove `{{.RunningLabel}}` (`quartermaster task label remove {{.ID}} {{.RunningLabel}}`), and run `quartermaster review request {{.ID}} --spawn` when `review:required` applies.

Reporting (ticker and coordinator read task state, not your chat):
- Keep the task current with `quartermaster task note`: baseline, best metric, decisions, blockers.
{{if .UseGitHub}}- After clean finalization, open a PR and run `quartermaster task note {{.ID}} "PR: <url>"`. Merge only when `quartermaster autonomy check {{.ID}} --action merge` passes (never `--admin`; never arm `--auto` where the base branch requires no approving review; never bypass `gh` shims).
{{else}}- After clean finalization, push after `quartermaster autonomy check {{.ID}} --class 2` passes and record the finalized commit SHA in `quartermaster task note {{.ID}}`.
{{end}}- On budget cap, plateau, or decision above your level: call `ask_user` (or write `QUESTION:` / `OPTIONS:` / `CLASS:` and `quartermaster task update {{.ID}} --status needs_me`; answers note `NEEDS_ME ANSWERED: ...`) and stop. Human-only commands use `RUN: <exact command>` (a recognised login may be run by a helper; on return, note `RAN: <command> → <result>` and set `in_progress`).
{{if .UseGitHub}}- Close only after clean finalization (and PR merge if applicable) via `quartermaster close {{.ID}} --by worker --reason "<baseline -> best, constraints & clean diff verified>"` (task commands refuse closing).
{{else}}- Close only after clean finalization (and merge if applicable) via `quartermaster close {{.ID}} --by worker --reason "<baseline -> best, constraints & clean diff verified>"` (task commands refuse closing).
{{end}}- Messages starting "[quartermaster ticker: automated ...]" or "[quartermaster: automated ...]" are automated, not the user, and approve nothing.
- Mid-flight level change (`[quartermaster autonomy: level N, set by <operator>]`): raises count only as far as `quartermaster autonomy check {{.ID}}` calls pass; lowers count immediately.
- End final reports with "## Next" and, for cross-thread lessons, "## Remember" plus `quartermaster memory set <key> "<lesson>"`.
{{if .Linear}}
Linear issue: {{.Linear}}. Record verified campaign results there; never leak internal tracking keys into public personal-repo branches, commits, or PRs.
{{end}}{{template "dial.md" .}}{{/* the role instructions follow */ -}}
