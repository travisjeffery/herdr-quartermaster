# Agents, Requirements, and Worker Roles

Requirements, platform support, per-agent setup notes (`claude`, `codex`, `pi`, `muse`, `agy`, and `pi-rpc`), and configurable worker roles.

For quick setup, see [docs/quickstart.md](quickstart.md). For full `[agents.<kind>]` and `[roles.<name>]` config options, see [docs/configuration.md](configuration.md).

## Requirements and platform support

See [docs/quickstart.md](quickstart.md) for the full 1-page setup guide.

- **Required:** `git`, [Herdr](https://herdr.dev) 0.9.1+, PostgreSQL (for `quartermaster store init`), and at least one of Claude Code (`claude`), Codex (`codex`), pi (`pi`), Muse Code (`muse`), or the Antigravity CLI (`agy`).
- **Optional:** `gh` logged in (for GitHub PR/CI tracking when `forge = "github"` or `"auto"`; omit or set `forge = "none"` for GitLab, Bitbucket, Gerrit, or local-only repos), Linear (`tracker = "linear"`, off by default), and Tailscale (only needed when `[tap]` remote/mobile approvals are enabled).
- **Platforms:** Linux (Wayland/X11, `systemd --user`) and macOS (`open`, `pbcopy`, `osascript`, `launchd`), on amd64 or arm64. Go is only needed to build from source.

## Choosing an agent

Set `worker_agent` and `coordinator_agent` in `~/.config/quartermaster/config.toml`, or pass `--agent <kind>` to `quartermaster dispatch`, `quartermaster focus`, `quartermaster resume`, `quartermaster shift`, or `quartermaster coordinator`:

- `worker_agent = "auto"` picks Codex only when both Claude and Codex usage readings are under 6 hours old and Codex has more quota left; otherwise Claude. It never picks Muse, pi, or agy, which record no usage reading to compare; ask for them with `--agent muse|pi|agy` or set `worker_agent = "muse"`, `"pi"`, or `"agy"`.
- Per-kind CLI flags (`args`, `coordinator_args`, `bypass_args`) and environment variables (`env`) live under `[agents.<kind>]` in [docs/configuration.md](configuration.md).

## Claude Code (`claude`) and Codex (`codex`)

Herdr tracks Claude Code (`--kind claude`) and Codex (`--kind codex`) natively with no extra agent extension required:

- **Resume:** `quartermaster resume` continues the last conversation in the bead's worktree or role directory (`claude --continue` or `codex resume --last`). `quartermaster shift` launches a fresh-context session without `--continue` / `resume --last` (see [docs/shift-handoff.md](shift-handoff.md)).
- **Level-9 leases:** Under a time-boxed autonomy level-9 lease on a local worker, `bypass_args` default to `--dangerously-skip-permissions` for Claude and `--dangerously-bypass-approvals-and-sandbox` for Codex (set `bypass_args = []` under `[agents.<kind>]` to disable). The coordinator never receives `bypass_args`.
- **Board shortcuts:** Press `c` to dispatch Claude or `x` to dispatch Codex on the selected bead (or use `quartermaster.focus-clipboard` / `quartermaster.focus-clipboard-codex`).

## Muse Code workers (`muse`)

Herdr 0.9.1 starts and tracks Muse itself (`--kind muse`), and Muse reports its own working, idle and blocked states to Herdr, so nothing extra is installed for it. Two things differ from Claude and Codex:

- **Its sandbox hides what a worker needs.** Muse's default shell sandbox runs commands without your environment or host sockets, so `quartermaster task` can't reach the task store and `gh` comes back unauthenticated, so a sandboxed Muse worker can't keep its bead current or open a PR. quartermaster therefore starts Muse with `--disable-sandbox` and the `:auto-review` permission profile unless `[agents.muse] args` says otherwise (see [docs/configuration.md](configuration.md)).
- **It reads `AGENTS.md`, not `CLAUDE.md` or Claude's hooks.** It falls back to `CLAUDE.md` only when a project has no `AGENTS.md`, and it has hooks of its own, so a `quartermaster task prime` SessionStart hook set up for Claude Code doesn't run in it. The brief tells every worker to run `quartermaster task prime` first unless a session hook already loaded it, then names the bead and how to report; put anything else a worker must know in `AGENTS.md`. The coordinator's folder gets both files.

## pi workers and coordinator (`pi` and `pi-rpc`)

Native headless pi workers are also opt-in: `dispatch <bead> --backend pi-rpc --agent pi`. A persistent local supervisor owns RPC, with no Herdr pane or PTY. See [the isolated trial, controls and rollback](pi-rpc.md), [explicit steering and offline session forks](pi-rpc-operations.md), and [explicit offline retention/cleanup](pi-rpc-maintenance.md) (disabled by default; saved sessions and receipts are preserved). Existing TUI workers and defaults are unchanged.

[pi](https://github.com/earendil-works/pi) is opt-in (details, guards and setup in [docs/pi.md](pi.md)): `--agent pi`, `worker_agent = "pi"` or `coordinator_agent = "pi"`. Herdr starts it (`--kind pi`) and its pi extension reports working, idle and blocked. Without an `[agents.pi]` table, workers run `pi --approve --model quartermaster/worker-auto` and the coordinator `pi --approve --model quartermaster/coordinator-auto`: quartermaster's pi virtual models (needs pi 1.6), which prefer `antigravity/gemini-4-neon-xhigh` first and fail over through Anthropic (`claude-opus-5-5` workers, `claude-fable-5-2` coordinator) and `openai-codex/gpt-6.2-astra` when a provider's quota headroom drops at or below 20% (recovering at 30%) or hits rate-limit/auth failover errors — see [quota routing](pi.md#quota-routing-the-auto-models). Set `args` and `coordinator_args` to change either; a physical `--model` opts out of routing. A worker runs in the pi session named for its bead (`--session-id <bead>`), so dispatch and resume reopen that conversation by id.

A local pi worker also listens on a control socket for quartermaster (`--quartermaster-control`): prompts after the brief go there and queue behind a running turn instead of being typed into the pane, and a guarded command listed in `[agents.pi] ask` waits for `quartermaster answer` instead of blocking. The list starts empty. Without the socket, everything goes through the pane as before.

Before it starts pi, quartermaster checks the model is one pi can run (`pi --list-models` with quartermaster's extension loaded, so the virtual models list, then `pi auth check --provider`; neither prints a credential) and refuses with what to do: sign in with `pi auth login anthropic`, or add a model pi's catalog lacks. An auto model needs at least one physical model in its chain usable. Older catalogs have `claude-opus-5-5` but not `claude-fable-5-2`; add that to `~/.pi/agent/models.json`:

```json
{ "providers": { "anthropic": { "models": [
  { "id": "claude-fable-5-2", "name": "Claude Fable 5.2", "reasoning": true,
    "input": ["text", "image"], "contextWindow": 1000000, "maxTokens": 128000 }
] } } }
```

Additional pi guides:

- [Draft-safe pi coordinator inbox](pi-coordinator-inbox.md)
- [Headless native pi coordinator](pi-headless.md)
- [Filesystem-only pi verifier](pi-verifier.md)

## Antigravity workers (`agy`)

Google's [Antigravity](https://antigravity.google/) CLI is opt-in (details, sign-in and caveats in [docs/agy.md](agy.md)): `--agent agy`, `worker_agent = "agy"` or `coordinator_agent = "agy"`. Herdr starts and tracks it itself (`--kind agy`); the brief is prompted into its interactive pane session, never its stdin print mode, which waits on a prompt nobody types. Sign in first (`agy`, then `agy models` should list models): quartermaster never touches Antigravity's own auth state. Without an `[agents.agy]` table, agy runs `--mode auto` (its review-judge mode, pinned so a saved `/config` mode doesn't turn workers into planners); pick a Gemini model with `--model` in `[agents.agy] args`, using a name `agy models` lists. Resume continues the worktree's last conversation (`agy --continue`), and `t` in the board starts agy.

## Worker roles

Workers default to the `implementer` role (git worktree, branch, PR-authoring and auto-merge workflow). Built-in non-coding presets — `reviewer`, `investigator`, and `rollout` — run with `worktree = false` in an isolated `<state>/roles/<bead>` directory (mode `0700`) with role-specific briefs and no throwaway branches, and can be customized or extended under `[roles.<name>]` with per-role `agent`, `model`, `thinking`, `args`, `exclude_tools` (merged cleanly into `pi`'s `--exclude-tools`), `brief`, and `instructions` / `instructions_file`. Select a role with `quartermaster dispatch <bead> --role <name>` or a `role:<name>` bead label (persisted for `resume`, `resolve`, and `context`), and inspect effective roles with `quartermaster roles [--json]`. See [docs/roles.md](roles.md).

Built on these roles, Quartermaster also supports:

- **Design → implement ↔ skeptical reviewer ping-pong → PR/merge → auto-chained rollout:** `quartermaster review request|verdict|status` tracks reviewed head SHAs and rounds (uncapped by default, `max_rounds = 0`; optional positive `[review] max_rounds` or `--max-rounds N` cap) across worktree-free `role:reviewer` (or risk-path `security-review`) passes, routes concrete blocking findings back via `quartermaster tell`, and escalates to `needs_me` if a configured cap is reached; `quartermaster dispatch <bead> --rollout-target <target>` and `quartermaster rollout chain|status` attach a dependent `role:rollout` bead carrying `rollout-target:<target>` that auto-dispatches once the PR bead closes when within the autonomy dial (Class 5 for configured `[autonomy] dev` targets, Class 6 for other non-prod, Class 7 for prod or unmatched targets). See [docs/workflow-delivery-loop.md](workflow-delivery-loop.md).
- **Planning councils:** ask the coordinator (or the desk, which delegates it) to council a question. The coordinator follows the baked `council` skill (`skills/council/SKILL.md`, written to `<state>/skills/council/SKILL.md` and referenced from its guide): it dispatches 2–3 read-only seat roles (by default the `council-*` roles) on the same question with no cross-talk, gives their plans anonymised and shuffled as Plan A/B/C to a read-only chair that fact-checks them against the live repo and writes a comparison, decision, attribution table, and file-disjoint task split, then notes the synthesis on the target task and creates child tasks only within the autonomy dial. Nothing in code tracks council state.
- **Clean-context shift handoffs & resource locks:** `quartermaster shift` rotates an at-rest worker onto a fresh context without touching its worktree or role directory, and `lock:<name>` labels serialize concurrent work on shared live resources. See [docs/shift-handoff.md](shift-handoff.md).
