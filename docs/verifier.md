# Read-only live verification (`[verifier]`)

`quartermaster close` runs an independent read-only verifier before every
close that the operator does not make themselves. The verifier works in a
fresh context: it gets the task, its `## Acceptance` criteria and pointers to
evidence (PR and Actions run URLs, `RAN:` results), never the worker's notes
or close reason. A criterion passes only on evidence the verifier observed
itself ([Observed evidence](#observed-evidence)); the design is in
[docs/design/verification.md](design/verification.md).

By default, the verifier runs in **strict** mode (`mode = "strict"`): it checks
local repository files, `git`, `gh`, read-only `quartermaster task`
(`show`/`list`/`search`), and `kubectl
get`/`describe`, while blocking cloud CLIs, HTTP requests, and MCP tools. That
default never weakens automatically.

When tasks verify live infrastructure, deployments, HTTP endpoints, or
observability metrics/logs, you can explicitly opt into **`mode =
"live-readonly"`**. This enables narrowly allowlisted read-only live inspection
while **failing closed** on all file writes, mutating CLI subcommands,
non-`GET`/`HEAD` HTTP methods, and credential/secret reads.

---

## Supported backends

| Backend | Strict mode (default) | `mode = "live-readonly"` | Notes |
|---|---|---|---|
| `claude` (default) | Local files, `git`, `gh`, `quartermaster task`, `kubectl get/describe`, `--permission-mode dontAsk`, `--strict-mcp-config` | Adds validated `--allowedTools`, `--disallowedTools` (writes, secrets, mutations), optional `--mcp-config` | Uses Claude Code tool allow/deny rules |
| `agy` | Headless `agy --sandbox` with read-only OS namespace sandbox, `write_file(*)` / `mcp(*)` / `read_url(*)` / live CLIs denied | Same read-only OS sandbox plus word-by-word RE2 `command(regex:...)` rules, read-only `curl` GET/HEAD, explicit `read_url` domains, and explicit read-only `mcp(server/tool)` allowlist | Enforces `Deny > Ask > Allow` on top of Linux/macOS OS sandbox |
| `pi` | Filesystem-only (`read`, `grep`, `find`, `ls`); no shell, network, or MCP; optional ordered `model_families` chain resolved per invocation, infrastructure failures only | **Rejected** at config load time | See [docs/pi-verifier.md](pi-verifier.md#model-families-model_families) |
| Custom `command = [...]` | Runs arbitrary verifier command | **Rejected** when combined with `live-readonly`, policy fields, or `fallback` | Use `backend = "claude"` or `backend = "agy"` so Quartermaster enforces the read-only boundary |

---

## Run outcomes

A verifier chain ends in one of four ways: a verdict on the evidence, or
nobody could verify the close. Only a pass closes a task, and only a fail
spends a round toward `max_rounds`.

| Outcome | Meaning | What `quartermaster close` does |
|---|---|---|
| **pass** | Every criterion was confirmed from evidence the verifier observed itself. | Records the pass and closes. A pass in the last hour is reused by a retried close. |
| **fail** | At least one criterion failed on live evidence (or the output was malformed). A fail that also has policy-blocked or weak criteria is still a fail. | Records a failed round and returns the findings to the worker; `max_rounds` fails in a row set `needs_me`. |
| **weak** | The supplied criteria, as a set, could all pass without the task's goal being met (`criteria_weak`), and nothing failed on live evidence. | Spends no round, ends the chain, journals `verify_weak`, notes `VERIFY: weak criteria [verifier]` with suggested criteria, and leaves the task open. A repeated close with unchanged title and description is refused without running. |
| **unverifiable** | Nobody verified the close, for whatever mix of reasons: the verifiers that ran could not check the criteria (every non-passing one is `policy_blocked`, or passed only on a report or an inference — [Observed evidence](#observed-evidence)), the rest could not run at all, or no verifier ran. Nothing failed. | Spends no round. Escalates to the operator at once, or with `on_unverifiable = "coordinator"` hands the close to the coordinator (below). |

A backend that **could not run** — quota, a spend limit, a broken sign-in, a
missing program, a timeout, an outage — is one attempt's outcome (`infra`, or
`absent` for a program that is not installed here), never the chain's. It
checked nothing, exactly as a backend whose policy blocked every check
checked nothing, so it does not outrank a verdict another backend did produce
and it never parks the task. Close tries the next `fallback` backend, and with
none left the close is unverifiable and goes where `on_unverifiable` sends it.
Treating it as an outcome of its own made that route unreachable whenever a
provider was out of quota: the filesystem-only primary could not see the live
evidence, the live fallback hit a spend limit, and a task whose criteria had
all been checked by hand sat waiting for a person who had no decision to
make.

### Fallback chain (`fallback`)

```toml
[verifier]
backend = "pi"
fallback = ["claude"]     # ordered; tried only after an infra or unverifiable run
```

`fallback` is an ordered list of other built-in backends (`claude`, `agy`,
`pi`). When a run ends **infra** or **unverifiable**, the next backend in the
chain runs; a **pass**, **fail**, or **weak** verdict from any backend ends
the chain, and that verdict is the one recorded. For `backend = "pi"` with `model_families`, pi's own model
chain is exhausted first and counts as one run.

Each fallback runs as that backend's **strict default** with its own prompt:
none of the primary's `mode`, `model`, `model_families` or `allow_*` /
`deny_*` settings carries over, so a fallback never widens any backend's tool
boundary. Only `minutes` and `env` are shared; `minutes` bounds each backend's
run separately, so a close can take up to `minutes` times the length of the
chain.

To give a fallback settings of its own, add a
`[verifier.fallback_config.<backend>]` table for a backend named in
`fallback`:

```toml
[verifier]
backend = "pi"
model_families = ["astra", "fable"]
fallback = ["claude"]

[verifier.fallback_config.claude]
mode = "live-readonly"
minutes = 20                        # optional; defaults to [verifier] minutes
allow_commands = [
  "kubectl config get-contexts",
  "kubectl --context arn:aws:eks:us-east-2:111122223333:cluster/example get",
  "kubectl --context arn:aws:eks:us-east-2:111122223333:cluster/example describe",
  "kubectl --context arn:aws:eks:us-east-2:111122223333:cluster/example logs",
  "aws --profile viewer * describe-*",
  "linear issue view",
]
deny_paths = ["~/.kube/verifier.config"]

[verifier.fallback_config.claude.env]  # optional; laid over [verifier.env]
```

A table takes `model`, `model_families`, `mode`, `minutes`, `env`, the
`allow_*` / `deny_*` settings and `mcp_config`; the backend is the table's
name. It has no `command`, `fallback` or `max_rounds`, and config load rejects
any key it does not take, a table for a backend not in `fallback`, and
everything a primary of that backend would be refused (a live-readonly `pi`,
a mutating allow entry, `allow_mcp` on `claude` without `mcp_config`). The
built-in denies below apply to every fallback as they do to a primary.

A fallback whose program is not installed where the close runs is passed
over, and the record says so (`[fallback not run: claude not installed where
this close ran (...)]`). Closes run inside worker and coordinator processes,
whose `PATH` can differ from your shell's, so check the backend resolves
there. The run then ends as it would without that fallback: it is never
counted as an infrastructure failure on its own. A fallback that starts and
then fails (provider quota, a timeout) is an infrastructure failure as usual.

The recorded verdict names the backend that produced it and why each earlier
backend was passed over, in both the journal record and the `VERIFY:` note:

```
VERIFY: pass [verifier] ✓ run green — run 123 succeeded [verifier backend claude after fallback: pi could not check the evidence (command(curl))]
```

A pass recorded with a chain configured is bound to the whole chain, so adding,
removing or reordering `fallback` never reuses a pass from the earlier chain.

Config load rejects an unknown backend name, a duplicate, the primary backend
itself, and `fallback` combined with the legacy custom `command`. Unset or
empty means no fallback.

### Environment (`env`)

```toml
[verifier.env]
AWS_PROFILE = "viewer"
KUBECONFIG = "~/.kube/verifier.config"
```

A verifier inherits the environment of whoever runs `quartermaster close`,
minus agent and session variables, so by default it reads with the closer's
cloud profile and kubeconfig. `[verifier.env]` is laid over that after the
scrubbing, for every attempt, fallbacks included, so it wins over whatever
the closer exported. Use it to pin the verifier to read-only credentials.
Config load rejects keys the verifier reserves for its own identity and
isolation (the actor under either spelling, the legacy tool's `BD_READONLY`, and the scrubbed agent and session
variables such as `PI_SESSION_ID`, `CLAUDE_CODE_*`, `HERDR_*`,
`QUARTERMASTER_TASK` and the coordinator layer, `QUARTERMASTER_LAYER` and
`QUARTERMASTER_COORDINATOR_LAYER`, since a verifier serves no layer) and
dynamic-loader keys (`LD_*`, `DYLD_*`). A value
starting with `~/` expands to the home directory; any other value is used as
written, so give other paths absolute. The environment is part of what a
pass binds to, so changing it re-runs the chain.

#### A viewer-only kubeconfig

A kubeconfig whose EKS users each pin a profile in their exec `env`
overrides `AWS_PROFILE` from the environment, so pointing `KUBECONFIG` at your
usual file may still read as an administrator. Generate a separate file for
the verifier instead, with every EKS user pinned to the viewer profile,
anything that is not an `aws eks get-token` user (client certificates, static
tokens) dropped, and no current context, so the verifier has to name one:

```jq
# verifier-kubeconfig.jq: keep EKS exec users, pin their profile, drop the rest.
def is_eks: (.user.exec.command? // "") as $c
  | ($c == "aws" or ($c | endswith("/aws")))
  and (((.user.exec.args // []) | index("eks")) != null)
  and (((.user.exec.args // []) | index("get-token")) != null);
def drop_profile_args: . as $a
  | [range(0; length) as $i
     | select(($a[$i] == "--profile") or ($i > 0 and $a[$i-1] == "--profile") or ($a[$i] | startswith("--profile=")) | not)
     | $a[$i]];
.users |= (map(select(is_eks))
  | map(.user.exec.env = (((.user.exec.env // []) | map(select(.name != "AWS_PROFILE"))) + [{"name": "AWS_PROFILE", "value": $profile}])
        | .user.exec.args = ((.user.exec.args // []) | drop_profile_args)))
| (.users | map(.name)) as $users
| .contexts |= map(select(.context.user as $u | $users | index($u) != null))
| (.contexts | map(.context.cluster)) as $clusters
| .clusters |= map(select(.name as $n | $clusters | index($n) != null))
| .["current-context"] = ""
```

```sh
(umask 077; KUBECONFIG=$HOME/.kube/config kubectl config view --raw -o json \
  | jq --arg profile viewer -f verifier-kubeconfig.jq > ~/.kube/verifier.config)
KUBECONFIG=~/.kube/verifier.config kubectl --context <context> auth can-i create pods   # expect "no"
```

It only reads your kubeconfig. Run it again whenever you add a cluster to
your kubeconfig. Keep the file in `deny_paths`.

### Dry run

`quartermaster verifier dry-run <task>` runs the chain on a task exactly as
`quartermaster close` would (the same prompts, backends, fallbacks, boundaries
and `env`) and prints each backend in the chain (with the names of the `env`
keys, never their values), how each attempt ended with its per-criterion
verdicts, and the outcome a close would have recorded. It records nothing:
no journal record (so no round spent, and no pass a later close could reuse),
no note, status, label or inbox item, and no close. It exits non-zero unless
the outcome is a pass. Use it to try a `[verifier]` change against a real
task.

### When the chain is exhausted

Nobody verified the close. The note leads with one plain sentence saying why —
who could not see the evidence, who could not run at all and what their
provider said, and that nothing failed — so whoever reads it on a phone knows
what unblocks the task without reading a verdict dump.

By default the task goes to the operator at once, the same way an exhausted
`max_rounds` does, as a `VERIFY: unverifiable [verifier], escalated to
<operator>` note with that sentence, the criteria nobody checked, the
verifier's verdict where there is one, the worker's close reason and a
recommendation naming `quartermaster close <task> --by <operator> --reason
"..."`, and the task is set to `needs_me`. It is recorded in the journal as
`verify_unverifiable`, never as a failed round, and the worker is told the work
did not fail. With `on_unverifiable = "coordinator"` the close goes to the
coordinator instead ([Attested close](#attested-close-on_unverifiable)).

A repeated close does not run the chain again while the chain, the criteria,
the evidence pointers (PR, Actions run and `RAN:` notes) and the set of
fallbacks installed where the close runs are unchanged — with one exception. A
run in which a verifier **could not run** stops holding the task after an hour,
because quota and outages come back and a real verdict beats an attestation.
A run in which every installed verifier answered keeps its guard: there is
nothing an hour could change. Handing the task back (or reopening it after a
close) also runs the chain again, so a task is never refused by an escalation
nobody is holding, and a recorded pass is not reused after a later run could
not check the task.

A backend that could not run still gets journaled, as `verify_infra` beside the
unverifiable record, so its health stays visible and countable. The third such
close in a row for one task, with no clean run between them, writes one
`verify_unavailable` inbox item for the coordinator and a `verify_infra`
record with the action `alerted`. That item says the backend needs fixing and
that the task itself is not stuck, because it isn't: every one of those closes
already went to the coordinator or the operator. Later failures in the same
run write none, a clean run starts a new one, and a failed inbox write is
tried again by the next failure.

Both kinds are separate from `verify` in the journal, so they can be counted
without ever being read as a failed round.

### Attested close (`on_unverifiable`)

An unverifiable close escalates to the operator by default
(`on_unverifiable = "operator"`), so a routine close the verifier
cannot reach waits for them. With

```toml
[verifier]
on_unverifiable = "coordinator"
```

it goes to the coordinator instead, which checks the unchecked criteria itself
and closes on what it observed. Config load rejects any other value. Every
unverified close goes this way in this mode, including one where no verifier
ran at all.

When the chain ends unverifiable in this mode:

- The task's status is left as it was; it does not go to `needs_me`. A task an
  earlier unverified close had already parked at `needs_me` (or `blocked`)
  comes back to `in_progress` with the hand-off, so the attestation the
  hand-off asks for isn't refused by the status it was left in.
- The note is `VERIFY: unverifiable [verifier], handed to the coordinator`,
  with why nobody verified it, each unchecked criterion and what blocked it,
  the worker's close reason, the verifier's verdict where there is one, and
  the command below.
- The run is journaled as `verify_unverifiable` with the action `handoff`.
  Its text carries a `verifiers_unavailable:` line naming each verifier that
  could not run and why, then ends with a `blocked_criteria:` line holding the
  unchecked criteria as JSON (exact criterion text and `blocked_by`), so an
  attestation can be checked against the run. The journal schema is unchanged.
- One `verify_unverifiable` inbox item asks the coordinator to check them. It
  clears when the task closes.
- The worker is told what it is told today: the work did not fail, do not
  retry.
- A repeated close is refused without running the chain, whatever the task's
  status, while the latest verifier record is that hand-off under the same
  guard context (chain, criteria, evidence pointers, installed fallbacks). It
  writes no second note, record or inbox item. Any change to those runs the
  chain again, and so does an hour passing when a verifier could not run. The
  hand-off stays answerable either way: an attestation is never bound by that
  hour.

What the coordinator has to cover depends on what the run actually established.
The last verdict that cleanly covers the task wins — explicit criteria each
reported exactly once in order, or the criteria a verifier derived on a task
with none, and each either passed or policy-blocked — so criteria a verifier
did pass stay passed and only the ones it could not check are asked for. With
no such verdict nothing is credited and every criterion is asked for: a
verdict that left a criterion out, one whose only criterion is a policy-denied
run, and a close where no verifier ran at all all read the same way, with
`blocked_by` saying which. A task with no criteria and no verdict asks for the
goal itself, `the task's goal, as its description states it, is met`, with the
evidence for it.

The coordinator then closes with

```sh
quartermaster close <task> --by coordinator --attest <file|->
```

where the file (or stdin for `-`) is

```json
{"criteria": [{"criterion": "<exact criterion text>", "evidence": "<what was observed>", "source": "<command, URL or tool that produced it>"}]}
```

It is accepted only when all of these hold; otherwise it is refused with the
reason and nothing changes:

1. `on_unverifiable = "coordinator"`.
2. `--by coordinator`. `--by worker` is refused, so is a caller whose
   environment is a worker's (`QUARTERMASTER_TASK` set), and the task
   ownership fence still applies. The operator closes without `--attest`,
   as before.
3. The task's latest verifier record is that hand-off, and its guard context
   equals the current one. A later `verify` record, or any change to the
   criteria, evidence pointers (a PR, Actions run or `RAN:` note), chain or
   installed fallbacks, voids it.
4. The attestation names every criterion the run left unchecked, by exact
   text, once, each with non-empty `evidence` and `source`, and nothing else.
   Where no verifier ran, that is every criterion: there is no pass to lean
   on, so a partial attestation is refused.
5. The task's circuit breaker hasn't tripped, the same check as every
   coordinator close. It is checked last.
6. The task is `open` or `in_progress`.

On accept it notes `VERIFY: attested [coordinator]`, one line per criterion
(`✓ (attested) <criterion> — <evidence> [<source>]`, whitespace collapsed to
one line), what the verifier could not check, and which verifiers could not
run on that close and why; closes the task exactly as a
verified close does (labels, `rolling-out` cleared); journals `verify_attested`
(action `close`, pass true); and notes `AUTO: [coordinator]
closed <task> on attestation — <k> criteria the verifier could not check`. A
`verify_attested` record is never reused as a verifier pass, and after one a
reopened task's next close runs the verifier again.

When the coordinator cannot confirm a criterion (checking it crosses a stop line,
or the evidence contradicts it), it does not attest:
it sets `needs_me` with a question. Attested closes are listed as their own
kind ("closed on attestation") in catch-up's "decided without you" and in the
digest and report; `quartermaster query` shows `verify_attested` in the
journal view.

---

## Opt-in configuration (`config.toml`)

All `[verifier]` settings are validated when `quartermaster` loads
`config.toml`. Setting any broadening field (`allow_commands`, `allow_http`,
`allow_domains`, `allow_mcp`, `mcp_config`) without `mode = "live-readonly"`
fails config validation immediately.

### Example: `agy` backend with read-only live checks

```toml
[verifier]
backend = "agy"
mode = "live-readonly"
model = "gemini-4-neon-xhigh"   # optional; omit for agy's default model
max_rounds = 2
minutes = 15

# Validated read-only CLI prefixes or constrained read-only verb wildcards.
allow_commands = [
  "aws --profile viewer * describe-*",
  "aws --profile viewer * list-*",
  "aws --profile viewer * get-*",
  "aws --profile viewer s3 ls",
  "cf --profile personal * get",
  "cf --profile personal * list",
  "deployer get environments",
  "deployer get service-deployments",
  "deployer get cloud-deployments",
  "kubectl logs",
  "kubectl top",
  "pulumi stack ls",
  "pulumi stack history",
  "openssl s_client",
  "dig",
]

# Strictly read-only HTTP GET/HEAD checks via curl.
allow_http = true

# Optional: pin read_url, sandbox outbound access, and curl targets to explicit domains.
# Wildcards such as "*" or "*.example.com" are rejected.
allow_domains = [
  "example.com",
  "status.example.org",
]

# Explicit read-only MCP tools ("server/tool" only; wildcards are rejected).
allow_mcp = [
  "grafana/query_prometheus",
  "grafana/query_loki_logs",
  "victorialogs/query",
  "victoriametrics/query",
  "victoriametrics/alerts",
  "victoriatraces/traces",
  "kubernetes/pods_list",
  "kubernetes/pods_log",
  "kubernetes/events_list",
]

# Optional extra explicit denies layered on top of immutable built-in denies.
deny_commands = []
deny_mcp = [
  "slack/*",
]
deny_paths = [
  "~/.config/example-tokens",
]
```

### Example: `claude` backend with read-only live checks

When using `allow_mcp` with `backend = "claude"`, provide `mcp_config` because
Quartermaster always passes `--strict-mcp-config`.

```toml
[verifier]
backend = "claude"
mode = "live-readonly"
max_rounds = 2
minutes = 15

allow_commands = [
  "aws --profile viewer * describe-*",
  "aws --profile viewer * list-*",
  "kubectl logs",
  "kubectl config get-contexts",          # claude only; also "kubectl config current-context"
  "kubectl --context staging get",         # a context name may be a cloud resource name (arn:...:cluster/x)
  "dig",
]
allow_http = true
allow_domains = ["example.com"]
allow_mcp = ["victorialogs/query", "victoriametrics/query"]
mcp_config = "~/.config/quartermaster/verifier-mcp.json"
```

---

## Fail-closed security boundary

Quartermaster enforces read-only boundaries at **both** config-load validation
and verifier invocation time:

1. **No silent weakening of defaults.** Omitting `mode` (or setting
   `mode = "strict"`) keeps the strict boundary unchanged.
2. **File writes are always denied.**
   - `agy`: `write_file(*)`, `execute_url(*)`, `agentMode = ""`,
     `toolPermission = "proceed-in-sandbox"`, and `--sandbox`
     (`enableTerminalSandbox = true`), mounting the sandbox filesystem
     read-only.
   - `claude`: `--tools` excludes `Edit`/`Write`/`NotebookEdit` and
     `--disallowedTools` denies them explicitly alongside
     `--permission-mode dontAsk`.
3. **Credential and secret reads are always denied.**
   - Built-in sensitive paths under `$HOME` (`~/.ssh`, `~/.aws`,
     `~/.config/gh`, `~/.netrc`, `~/.git-credentials`, `~/.kube/config`,
     `~/.docker/config.json`, `~/.npmrc`, `~/.pypirc`,
     `~/.pulumi/credentials.json`, `~/.config/gcloud`, `~/.azure`,
     `~/.config/cloudflare`, `~/.cloudflare`, agent OAuth/credential files,
     and `~/.local/state/quartermaster/tap/secret`) plus any `deny_paths` are
     denied to file-reading tools and matched by a shell-argument path deny
     rule.
   - Secret-exposing CLI operations and flags are rejected in `allow_commands`
     and explicitly denied at runtime (`kubectl` Secrets, `aws secretsmanager`,
     `aws ssm`, `aws kms`, `aws sts`, `aws ecr get-login-password`,
     `aws s3api get-object`, `deployer get deployment-secrets`,
     `deployer get otel-headers`, `pulumi stack export`, `--show-secrets`,
     `--with-decryption`, `--cli-input-json`, `file://`).
   - Every verifier subprocess runs with `QUARTERMASTER_ACTOR=verifier`,
     with the legacy tool's names and worker/nested-agent session and
     coordinator layer environment variables scrubbed; `[verifier.env]`
     cannot set any of them. Mutating `bd` subcommands stay denied, since
     the legacy tool may still be installed and a deny costs nothing.
   - `kubectl` stays on the kubeconfig and credentials the verifier's
     environment selects, on every backend and in strict mode too:
     `--kubeconfig`, `--user`, `--token`, `--as*`, `--password`,
     `--client-key` and `--client-certificate` are denied anywhere in a
     `kubectl` command, as are `kubectl config view` (it prints credentials)
     and the `kubectl config` writes. `allow_commands` may name exactly
     `kubectl config get-contexts` or `kubectl config current-context`, on
     `claude` only (`agy` keeps denying every `kubectl config` subcommand).
4. **`allow_commands` validation is fail-closed.**
   - Rejects shells and interpreters (`sh`, `bash`, `python3`, `node`, `sudo`,
     `env`, `xargs`, `find`, etc.), IaC/container mutators (`terraform`,
     `tofu`, `docker`, `podman`), file mutators (`rm`, `mv`, `cp`, `tee`,
     etc.), `gh api`, and direct HTTP clients (`curl`/`wget`, which must go
     through `allow_http = true`).
   - Rejects shell metacharacters (`;`, `|`, `&`, `>`, `<`, `` ` ``, `$`,
     newlines) and raw `regex:` strings.
   - Requires an explicit read-only verb (or constrained `describe-*`,
     `list-*`, `get-*`, `head-*` verb wildcard). Bare CLIs and trailing `*`
     (such as `aws --profile viewer *`) are rejected.
   - On `agy`, each rule compiles to word-by-word `command(...)` /
     `command(regex:...)` rules paired with positional surgical per-CLI
     mutation/secret deny rules, duplicate-`--profile` override protection,
     and explicit unpinned/wrong-profile denies whenever all rules for a CLI
     pin a leading `--profile`. Core `kubectl get`/`describe` and opt-in
     `kubectl` read-only verbs (such as `kubectl logs` and `kubectl top`)
     permit 0–2 leading scope flags (`--context`, `-n`/`--namespace`,
     `-A`/`--all-namespaces`) while keeping Secrets (including
     `--raw /api/.../secrets`) and mutating verbs after leading flags
     explicitly denied. Profile-pinned `aws --profile <p>` rules without an
     explicit `--region` pin also permit optional `--region <r>` immediately
     after `--profile <p>`, and core `git` read-only subcommands allow
     optional `git --no-pager` while explicitly denying `git -c`, `git -C`,
     and `git ... --output`. Any unconfigured live CLI receives a coarse
     `command(<cli>)` deny rule so accidental attempts return a clean
     recoverable tool error instead of terminating headless execution.
5. **`allow_http` is strictly `GET`/`HEAD` only.**
   - Allows only `http://` and `https://` `curl` `GET`/`HEAD` checks (scoped
     to `allow_domains` when set).
   - Denies non-`GET`/`HEAD` methods (`-X POST/PUT/PATCH/DELETE`), request
     bodies/uploads (`-d`, `--data*`, `--json`, `-F`, `-T`), local file output
     (`-o`, `-O`, `-D`, `-c`, including bundled short flags like `-sSo`),
     credential/config/`@file` flags (`-K`, `-b`, `--netrc`, `-E`, `--key`,
     `-u`, `-H @file`), non-HTTP schemes (`file://`, `ftp://`, `gopher://`),
     and cloud instance metadata endpoints (`169.254.169.254`,
     `169.254.170.2`, `metadata.google.internal`).
6. **`allow_mcp` requires explicit read-only `server/tool` names.**
   - Wildcards (`*`, `server/*`) and mutating or secret-access tool names are
     rejected at config load time.
   - When `allow_mcp` is empty, `agy` denies `mcp(*)` outright. When
     `allow_mcp` is set, only those exact tools are allowlisted and unlisted
     MCP tools remain denied in headless mode.
7. **Journal pass caching is bound to policy.**
   - Cached passes for `backend = "agy"` or `mode = "live-readonly"` include a
     `verifier_context` digest covering backend, mode, model, compiled policy,
     and prompt, so changing verifier policy or switching modes never reuses a
     pass from an older boundary.
   - For `backend = "pi"` with `model_families`, the local journal context
     covers the configured ordered families, so editing or reordering the chain (or switching between
     single-model pi and `model_families`) never reuses an older pass.
   - With `fallback` set, the local journal context covers every backend in
     the chain and its prompt, so a pass from any of them is reused only by
     the same chain.

---

## Pi model families (`model_families`, `backend = "pi"` only)

With `backend = "pi"`, `[verifier] model_families` names the whole ordered
chain of model families for a run, such as
`["neon", "astra", "fable", "muse-wonderful"]`. It cannot be combined with the
pinned single `model`. Config load rejects unknown family names, duplicates,
an empty chain, and use on any other backend; runtime availability never fails
load. Each run queries pi's available models and thinking capabilities once
locally over RPC (`get_available_models`) under the verifier's own offline
`--no-extensions` flags and resolves each family deterministically —
router-ordered provider preference first, then the latest listed version
(preferring un-dated aliases over dated snapshots of the same version) — to a
concrete literal `provider/model` targeting `xhigh` (`provider/model:xhigh`)
when pi reports `xhigh` support, falling back to the model's highest supported
thinking level (for example `provider/model:high` audited as `effort=high`)
when it lacks `xhigh`, or `effort=default` when no thinking level above `off`
is supported. Extension-registered providers are absent from that listing, so
they never resolve.

At most one attempt per family runs, each the same filesystem-only pi
invocation with only `--model` changed. The chain advances only on a
classified **infrastructure** failure: quota/rate-limit, provider
unavailable, transport, timeout, a broken or expired sign-in, or pi reporting
the model as not found at startup. Each family signs in somewhere else, so one
provider's dead sign-in is no reason to stop the chain. A `pass`, `fail`, or
`policy_blocked` verdict **never** falls back, and neither does malformed
output. A family missing
from the listing is skipped and audited (`skipped_missing`), not an error,
unless no family resolves at all. All attempts share the run's `minutes`
budget (listing and backoff included) and together spend at most one
`max_rounds` round; infrastructure exhaustion spends none, and pi's attempt
ends as one that could not run, so the next `[verifier] fallback` backend runs
or the close ends unverifiable (see [Run outcomes](#run-outcomes)). Each family's name, resolved model,
effort, error class, and duration are recorded in the verdict, the journal,
and the `VERIFY:` note. Full resolution rules and the per-family availability
check under the exact verifier flags are in
[docs/pi-verifier.md](pi-verifier.md#model-families-model_families).

---

## Headless `agy` command rules and pitfalls

When running `backend = "agy"` in headless `--sandbox` mode (especially with
`mode = "live-readonly"`), keep these runtime behaviors in mind:

- **Use built-in file tools instead of shell utilities.** Headless `agy`
  intentionally does **not** allow shell `cat`, `head`, `tail`, `grep`, `rg`,
  `ls`, `find`, `jq`, or `git -C`. Built-in file tools (`read_file`,
  `grep_search`, `find_by_name`, `list_dir`) cover repository inspection under
  the sensitive-path `read_file(...)` deny rules. The verifier already runs in
  the repository working directory, so do not use `cd`, `git -C`, or leading
  environment variable prefixes (`VAR=val cmd`).
- **Avoid shell metacharacters and the JMESPath `|` pitfall.** Headless `agy`
  splits commands on shell operators (`|`, `&`, `;`, `>`, `<`, `$()`), even
  when `|` appears inside a quoted CLI argument. In particular, JMESPath pipe
  expressions such as `|[0]` inside `aws --query` split on `|` into an
  unallowlisted command fragment and abort execution immediately. Omit complex
  `--query` filters (never use `|` in `--query`) and read the raw CLI output
  instead.
- **Unlisted commands and pipes abort headless `agy` immediately.** A command
  matching an explicit deny rule returns a recoverable tool error, whereas an
  unlisted command, pipe, or split fragment triggers a headless permission
  auto-deny and terminates the verifier with empty stdout.
- **Core read-only CLI coverage.** Core `agy` (and aligned `claude`) rules
  include `gh pr`/`run`/`issue`/`release`/`workflow` read-only subcommands,
  read-only `git` subcommands (with optional `git --no-pager`),
  `quartermaster task show`/`list`/`search`, `quartermaster show`,
  `quartermaster memory get`, and `kubectl get`/`describe` with optional leading `--context`,
  `-n`/`--namespace`, or `-A`/`--all-namespaces` flags.

---

## Observed evidence

For every criterion the verifier reports what it is about and where its
evidence came from:

- `"kind"`: `"live"` for the current state of something running or held by
  another system (a process, an installed binary, a deployment, a cloud or
  cluster resource, an endpoint, a PR, CI run or issue on the forge, a
  record in the task store, an external tracker); `"file"` for the contents
  of files it can read.
- `"source"`: `"observed"` when it saw the thing itself, in its system of
  record, during this run (read the file at its real path, including
  `/proc` and an installed binary, ran a read-only command, fetched the
  page); `"reported"` when it saw someone's account of it (a worker's
  transcript or `rpc/<task>/events.jsonl`, a capture or report of command
  output, a note, a PR description, a test log the worker produced);
  `"inferred"` when it reasoned about running state from code or
  configuration.

A criterion passes only on observed evidence. Quartermaster enforces it
after the coverage checks: a passing criterion whose `source` is
`reported` or `inferred` (or anything other than `observed`) counts as
`policy_blocked`, with `blocked_by` set to `not observed (reported
evidence)` or `not observed (inferred evidence)`, and a pass with one
becomes a fail. Policy-blocked rather than failed, because the work may be
fine and the worker can't fix what the verifier couldn't see: the run is
unverifiable when nothing else failed, so the next `fallback` backend runs,
and if none can observe it the coordinator (with `on_unverifiable =
"coordinator"`) or the operator checks it. No round is spent.

A criterion without a `source` (a custom `command`, or a model that left it
out) is judged as before. What counts as observed for each kind of task is
in [docs/design/verification.md](design/verification.md#what-counts-as-observed-by-kind-of-task).

### What close prints

`quartermaster close` prints one line per criterion, tagged `[live]` or
`[file]` by what it was about, so a person sees what was checked and what
came back:

```
backend-ab12: verifier passed (claude):
  ✓ [live] run green — gh run view 123: conclusion success
  [verifier backend claude after fallback: pi could not check the evidence (not observed (reported evidence))]
```

Passing evidence is shortened there; failing evidence is printed whole. The
`VERIFY:` note and the journal record keep the full verdict.
`quartermaster close <task> --reason "..." --json` prints the progress lines
on stderr and one JSON document on stdout, whether or not the close went
through (the exit status still says which):

```json
{
  "task": "backend-ab12",
  "by": "worker",
  "closed": true,
  "verifier": {
    "outcome": "pass",
    "backend": "claude",
    "criteria": [{"criterion": "run green", "kind": "live", "source": "observed", "pass": true, "evidence": "gh run view 123: conclusion success"}],
    "attempts": [
      {"backend": "pi", "outcome": "unverifiable", "reason": "pi could not check the evidence (not observed (reported evidence))"},
      {"backend": "claude", "outcome": "pass"}
    ]
  }
}
```

`verifier.outcome` is `pass`, `fail`, `weak` or `unverifiable` for a run — a
verifier that could not run appears in `attempts` with the outcome `infra` and
its reason, and `detail` says in a sentence why nobody verified the close — `reused` for a pass recorded within the hour, `refused` when an earlier
unverifiable or weak run still holds the task, `rejected` when a candidate
pass failed the coverage checks, and `skipped` when the operator closed it. A
fail carries `round` and `max_rounds`; a weak verdict (or a fail that also
found the criteria weak) carries `criteria_weak` (`why`, `suggest`); an
escalation carries `escalated_to` (the operator, or `coordinator` for an
attested-close hand-off); `not_observed` counts the passing criteria counted as
policy-blocked under the rule above. `quartermaster verifier dry-run` prints
the same per-criterion lines and any `criteria_weak` suggestions.

---

## Weak criteria

A pass is only as good as the criteria it checked. When criteria are supplied
under `## Acceptance`, the verifier also judges the set as a whole: would
passing every criterion show that the task's goal, as the description states
it, is met? Common weak shapes are **self-attesting** ("verified manually",
"worker confirmed", "exact commit inspected"), **vacuous** ("no regressions",
"tests pass" without naming a test of the change), **unbounded** ("works
well", "is faster"), **short of the outcome** ("PR opened" when the task says
ship it), and **off-target**. Hard to check is `policy_blocked`
(**unverifiable**), not weak, and narrow is not weak when the narrow thing is
the goal.

- **Verdict fields.** Each weak criterion can carry `"weak": "<why>"` (shown
  as `[weak: ...]` on its line). When the set as a whole is weak, the verdict
  carries `"criteria_weak": {"why": "...", "suggest": ["..."]}`. Derived
  criteria (`derived: true`) never carry `criteria_weak`.
- **Precedence.** An evidence **fail** beats **weak**: the round is spent and
  the weakness is reported alongside in the output and `VERIFY: fail` note.
  **Weak** beats **unverifiable** and **pass**: checking weak criteria harder
  cannot make them mean more.
- **What `weak` does.** It closes nothing, spends no round, leaves the task's
  status as it is, notes `VERIFY: weak criteria [verifier]` with the suggested
  criteria, and journals `verify_weak` bound to the task's title and
  description.
- **Worker edits and repeat guard.** A task's own worker (`QUARTERMASTER_TASK`
  matching the task ID) may add `## Acceptance` criteria via
  `quartermaster task update` — adding can only raise the bar — and is
  refused if it removes or rewords any existing criterion (even with `--actor`). If fixing the
  criteria requires removing or rewording one, or the goal itself is unclear,
  the worker sets the task to `needs_me` with the suggested criteria as
  options. A repeated close with the title and description unchanged since
  `verify_weak` is refused without running the verifier.

---

## Policy-blocked vs evidence-failure diagnostics

Verifiers report structured per-criterion status in the terminal `VERDICT` JSON:

```json
VERDICT {"verdict":"fail","derived":false,"criteria":[{"criterion":"Live endpoint returns 200","kind":"live","source":"observed","pass":false,"status":"policy_blocked","blocked_by":"command(curl)","evidence":"blocked by verifier policy"}]}
```

- `"status": "pass"` (`"pass": true`): confirmed from live evidence.
- `"status": "fail"` (`"pass": false`): live evidence shows the criterion is
  not satisfied (for example, an unhealthy pod, HTTP 503, or target-system IAM
  403).
- `"status": "policy_blocked"` (`"pass": false`, optional `"blocked_by"`): the
  verifier could not inspect live state because verifier policy or sandbox
  rules blocked a command, MCP tool, or network call.

`policy_blocked` **always fails closed** (a task never closes on a policy
block), and contradictory verdicts (`pass: true` with `status: "policy_blocked"`
or non-empty `blocked_by`) are rejected.

Quartermaster surfaces the distinction clearly in stdout, `VERIFY:` task
notes, and `needs_me` escalations:

- **Pure policy block:** the run is **unverifiable**, not a fail (see
  [Run outcomes](#run-outcomes)): `[policy-blocked: <target>]` on each affected
  criterion, a `VERIFY: unverifiable` note confirming none failed on live
  evidence, no round spent.
- **Mixed failure:** a fail, tagged `(evidence+policy-blocked)` so workers fix
  real evidence failures while operators see which checks were policy-blocked.
- **Process-level headless permission auto-deny:** stderr permission denials
  from headless verifiers (for example, `tool required "command" permission`)
  are automatically classified as `[policy-blocked: ...]` instead of appearing
  as an opaque malformed-output bug, so such a run is unverifiable too.
- **Genuine evidence failure:** unchanged `✗ <criterion> — <evidence>` output;
  target-system errors such as an application HTTP 403 or IAM `AccessDenied`
  are never misclassified as verifier policy blocks.

---

## Rollback

To return to strict mode at any time, set `mode = "strict"` (or remove
`mode` and the `allow_*` keys from `[verifier]` in
`~/.config/quartermaster/config.toml`). No ticker restart is required for
`quartermaster close` to pick up the updated config.
