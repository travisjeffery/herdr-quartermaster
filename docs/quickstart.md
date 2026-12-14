# Quartermaster Quickstart

Get Quartermaster running on **macOS** or **Linux** in under 5 minutes — with or
without GitHub, Linear, or Tailscale.

## 1. Dependencies

| Tier | Dependency | Role | Config / Notes |
|---|---|---|---|
| **Required** | `git` | Worktrees, branches, and merge checks | Works with any Git host or local-only repos |
| **Required** | [Herdr](https://herdr.dev) 0.9.1+ | Terminal workspaces, agent panes, sidebar | Runs on macOS and Linux (amd64/arm64) |
| **Required** | PostgreSQL (`initdb`, `pg_ctl`, `postgres`) | Dedicated Quartermaster task & state store | Run `quartermaster store init` + set `[store] backend = "postgres"` |
| **Required** | One agent CLI | Runs coordinator and worker sessions | Any of `claude`, `codex`, `pi`, `muse`, or `agy` |
| **Optional** | GitHub CLI (`gh`) | PR/CI status, review feedback, merge prompts | `forge = "github"` \| `"auto"` \| `"none"` (`gh_seconds = 0` disables polling) |
| **Optional** | Linear (`linear`) | Issue key tagging and status reminders | `tracker = "none"` (default) \| `"linear"` (strictly opt-in) |
| **Optional** | Tailscale | Remote/mobile approval links & Web Inbox | Required **only** if `[tap] enabled = true` (off by default) |

Go is only needed if building from source.

## 2. Platform Support (macOS & Linux)

Quartermaster uses native OS helpers on both platforms (no Linux-only tools required on macOS):

| Capability | macOS (`darwin`) | Linux (`linux`) |
|---|---|---|
| Open PR / issue URLs | `open` | `xdg-open` |
| Copy bead IDs / `RUN:` commands | `pbcopy` | `wl-copy` (Wayland), `xclip` or `xsel` (X11) |
| Desktop alerts | `osascript` | `notify-send` |
| `digest install` / `executor install` | `launchd` (`~/Library/LaunchAgents`) | `systemd --user` (`~/.config/systemd/user`) |

## 3. Install & Initialize the Task Store

Install the Herdr plugin (prebuilt release binary) or build from source:

```sh
# Option A: prebuilt Herdr plugin
herdr plugin install travisjeffery/herdr-quartermaster --ref v0.8.0

# Option B: build from source
git clone https://github.com/travisjeffery/herdr-quartermaster.git
cd herdr-quartermaster
go build -o bin/quartermaster .
herdr plugin link "$PWD"
```

Initialize Quartermaster's dedicated PostgreSQL task store (`quartermaster task`
and `quartermaster memory`; `quartermaster bd-compat` remains available as a
transition shim for legacy `bd` callers):

```sh
quartermaster store init
```

## 4. Run Guided Configure

From inside your repository (or a Herdr workspace in it):

```sh
quartermaster configure
# Built from source before linking? Run:
# bin/quartermaster configure --repo /path/to/your/repo
# Or via Herdr plugin action:
# herdr plugin action invoke configure --plugin quartermaster
```

`quartermaster configure` auto-detects your environment, writes `~/.config/quartermaster/config.toml` if one does not exist, symlinks `~/.local/bin/quartermaster` (and `qm`), sets Herdr's sidebar view, and prints a summary of what is on vs. off:

- **`repo`**: `--repo`, else Herdr workspace repo, else current directory's git root.
- **`branch_prefix`**: derived from your OS username (fallback: `git config user.name`, fallback: `qm/`).
- **`worker_agent` / `coordinator_agent`**: first installed CLI on `PATH` from `claude`, `codex`, `pi`, `muse`, `agy` (defaults to `claude` if none found).
- **`forge`**: `"github"` when `origin` points to GitHub and `gh` is on `PATH`; otherwise `"none"`.
- **`tracker`**: `"none"` by default, with a commented Linear block so non-Linear or Jira users never hit false-positive key matches.

Override any detected setting with explicit flags (re-running `configure` is safe and **never overwrites** an existing `config.toml`):

```sh
quartermaster configure \
  --repo ~/src/myproject \
  --forge auto \
  --tracker none \
  --agent claude \
  --branch-prefix alice/ \
  --operator alice
```

## 5. Minimal 5-Line Config

If you prefer writing `~/.config/quartermaster/config.toml` by hand, five lines are enough to start dispatching work:

```toml
repo = "~/src/myproject"
branch_prefix = "alice/"   # optional: defaults to <os-user>/ (fallback "qm/")
worker_agent = "claude"    # claude | codex | pi | muse | agy | auto
forge = "none"             # "github" | "auto" | "none" (add gh_seconds = 0 to stop polling)
tracker = "none"           # "none" (default) | "linear"
```

Key optional settings to know:

- **`operator`**: names the human operator in audit notes and `--by <operator>` authorization checks (defaults to `"human"`; `"human"` and `"operator"` are always accepted).
- **`branch_prefix`**: worker branches are created as `<branch_prefix><bead>-<slug>`.
- **`forge`**: `"github"` enables GitHub PR/CI tracking everywhere; `"auto"` enables GitHub only for repos whose `origin` points to GitHub; `"none"` runs cleanly on GitLab, Bitbucket, Gerrit, or local-only repos without `gh`.
- **`tracker`**: `"none"` disables Linear completely; `"linear"` opts in (pair with `linear_prefixes = ["ENG"]` and `linear_workspace = "your-workspace"`).
- **`[tap]`**: off by default; only requires Tailscale if you opt into mobile/remote approval links ([docs/approval-taps.md](approval-taps.md)).

## 6. Dispatch Your First Bead

Open the coordinator (`quartermaster coordinator`, or `prefix+shift+j` in Herdr) and ask it to plan a task — or create and dispatch a bead directly:

```sh
quartermaster task create "Add --json output to status command" -t task -p 2
quartermaster dispatch <bead-id>
quartermaster board        # interactive board (or prefix+j in Herdr)
```

When the worker finishes, close and clean up its worktree:

```sh
quartermaster close <bead-id> --reason "shipped and verified" --by human
quartermaster resolve <bead-id>
```

## Next

- Overview & documentation index: [README.md](../README.md)
- Architecture, features in detail, and working-day walkthrough: [docs/how-it-works.md](how-it-works.md)
- Full `config.toml` reference, autonomy dial, and worker hosts: [docs/configuration.md](configuration.md)
- CLI commands, Herdr sidebar/keybindings, and hourly digest: [docs/commands.md](commands.md)
- Per-agent setup (`claude`, `codex`, `pi`, `muse`, `agy`) and worker roles: [docs/agents.md](agents.md) and [docs/roles.md](roles.md)
- Interactive board Decision Queue and responsive layouts: [docs/board.md](board.md)
- Optional Tailscale mobile approvals & Web Inbox: [docs/approval-taps.md](approval-taps.md)
- Optional `pi` workers and virtual-model routing: [docs/pi.md](pi.md)
