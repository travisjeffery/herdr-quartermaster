# Read-only acceptance verification with pi

The pi verifier is an **opt-in, filesystem-only** alternative to the default
Claude verifier. Worker/coordinator agent selection does not select it, and
installing this code does not change live configuration or close any task.
Checked against pi 1.5.2.

## Configuration

After separately authorizing installation and verifier selection, configure:

```toml
[verifier]
backend = "pi"
# model = "provider/model" # optional single model; otherwise pi's default
# model_families = ["neon", "astra", "fable", "muse-wonderful"] # optional chain, see below (not with model)
max_rounds = 2
minutes = 15
```

Use an already configured, authorized model. Providers implemented by extensions
are unavailable in this backend. Missing pi, missing credentials, unknown models
or unsupported CLI flags fail closed; there is no Claude fallback unless
`[verifier] fallback` names it (see
[Run outcomes](verifier.md#run-outcomes)). This adapter does not install pi,
sign in, change a provider, or change agent settings.

### Model families (`model_families`)

`model_families` is an optional ordered chain of model **families** — the whole
chain for the run, so it cannot be combined with the pinned single `model`.
Known family names are `neon`, `astra`, `fable`, and `muse-wonderful` (in that
operator order in the example above; any order or subset is accepted). Unknown
names, duplicates, an empty chain, combining it with `model`, and use on any
other backend fail config load, before any verifier runs. Whether a family is
available on a given machine is a runtime question and never fails load.
Virtual router models (for example `quartermaster/worker-auto`) play no part
here: this backend never loads the extension that registers them.

At the start of each run, the verifier queries pi's available models once
locally over RPC (`get_available_models`) under its exact offline/isolation
flags (`pi --mode rpc --no-session --offline --no-extensions --no-mcp --no-skills --no-prompt-templates --no-themes --no-context-files --no-approve --tools read,grep,find,ls`)
and resolves each family from that response. Querying under those exact flags
matters for two reasons: extension-registered providers are absent there (so
they never resolve to an attempt the real invocation could not run), and the
RPC response includes each model's `reasoning` flag and `thinkingLevelMap`
(whereas `--list-models` prints only a coarse boolean `thinking` column).
Resolution is deterministic:

- A listed chat model belongs to a family when its normalized id (lowercased,
  bracketed suffixes such as `[1m]` stripped for matching and version parsing)
  contains `neon`, `astra`, or `fable`, or `wonder-full` for Muse Wonderful
  (the distinct `muse-wonder` models do not satisfy it). Nested relay ids (a
  `/` inside the model id) never resolve. The **literal listed model id** is
  always preserved in `--model` and the audit trail, never rewritten into a
  non-exact id.
- When several providers offer a family, provider preference decides first,
  following the router's existing preference (its default chains try the
  Antigravity route, then Anthropic, then the OpenAI Codex route): `neon`
  prefers `antigravity`, then `google-ai-ultra`; `astra` prefers
  `openai-codex`, then `openai`; `fable` prefers `anthropic`;
  `muse-wonderful` prefers `meta`. Any other listed provider ranks after
  those, alphabetically.
- Inside the winning provider, the **latest version** wins: the numeric
  version tuple in the id (with any trailing `-YYYYMMDD` or `-YYYY-MM-DD` date
  stamp split out first) is compared element by element (so `…-5-2` beats
  `…-5-1`, `…-6.3-…` beats `…-6.2-…`, and a newer dated release such as
  `…-5-3-20261201` beats `…-5-2`). For the same version, an un-dated alias
  beats a dated snapshot (matching pi's alias preference), and a newer dated
  snapshot beats an older one. Further ties prefer the plain model over a
  same-version variant (fewest hyphen segments, then shorter raw id), then
  lexicographical id order. The resolved concrete `provider/model` is recorded
  in the audit trail (below), so "latest" is always attributable after the
  fact.
- Effort targets `xhigh` for every family, passed as pi's per-model suffix
  (`--model provider/model:xhigh`) when pi's model metadata reports `xhigh`
  support (`reasoning: true` with a non-null `thinkingLevelMap.xhigh`). When a
  model lacks `xhigh`, the verifier selects the model's highest supported
  thinking level above `off` (for example `high`, passed as
  `--model provider/model:high`) and audits that exact level honestly
  (`effort=high`), never claiming `xhigh`. When a model has no thinking level
  above `off`, the suffix is omitted and the audit records `effort=default`.

Only `--model` changes between attempts: same backend, tools, flags, prompt
and policy, within pi only, at most one attempt per family per run. An attempt
advances to the next family **only** on an infrastructure failure: quota or
rate-limit errors, the provider being unavailable, transport errors
(connection or DNS failures), timeouts, a broken or expired sign-in, and a
model that pi reports as not found at startup. Each family signs in somewhere
else, so a dead sign-in is that provider's problem rather than the work's. It
**never** advances on a verdict: pass, fail, and `policy_blocked` outcomes are
final for the run, and malformed or out-of-boundary output keeps its existing
failed-round behavior. A family
with no candidate in the verifier-flag listing is **skipped** (`skipped_missing`
in the audit), not an error; if no family resolves, the run fails closed with
an availability error and spends no round. Attempts wait with exponential
backoff between infrastructure failures (2s doubling, capped at 30s) and share
the run's existing `minutes` budget, listing and backoff included.
Infrastructure attempts spend no `max_rounds` round: a run whose later family
returns a fail verdict spends exactly one round, exactly like a single-model
run, and a run where every attempted family fails on infrastructure errors
spends none. That exhausted run carries the first infrastructure error
verbatim, so the original provider failure stays visible; it is one attempt
that could not run, so a configured `[verifier] fallback` backend runs next and
the close ends unverifiable if none can verify it
([Run outcomes](verifier.md#run-outcomes)). A `policy_blocked`-only verdict is
final for the family chain but **unverifiable** for the close, so it also moves
on to a configured `fallback` backend.

Every family is audited with its name, resolved provider/model, effort, error
class and duration. The audit lines prefix the returned verdict, and
`quartermaster close` carries them into the journal record and the `VERIFY:`
note as `[pi attempts: family=… model=… effort=… class=… duration=… result=…; …]`
(skips record `family=… result=skipped_missing`). The cached-pass context binds
the configured ordered families in the local journal (`verify`), so editing
or reordering
`model_families` or switching between single-model pi and `model_families`
never reuses a pass recorded for a different chain. With no `model_families`,
the backend behaves exactly as the single-model adapter above.

Availability and supported thinking levels of each family were checked in this
exact verifier shape (pi 1.10.0, fixed flags above, `--tools read,grep,find,ls`,
via `get_available_models` and `get_state`):

- `neon` (`google-ai-ultra/gemini-4-neon`), `astra`
  (`openai-codex/gpt-6.3-astra`), and `fable` (`anthropic/claude-fable-5-2`)
  all declare `xhigh` in `thinkingLevelMap`, execute at `thinkingLevel=xhigh`,
  and are invoked with `:xhigh` (`effort=xhigh`). In live trials `astra`
  completed a read check while `neon` and `fable` reached their providers and
  returned HTTP 429 quota errors (an infrastructure advance, as designed).
- `muse-wonderful` (`meta/muse-wonder-full-1.0`) reports `reasoning: true`
  with `thinkingLevelMap` unset, so pi's supported levels are
  `off/minimal/low/medium/high` (passing `:xhigh` silently clamps to `high`).
  The verifier therefore invokes it with `:high`, executes at
  `thinkingLevel=high`, and audits `effort=high` honestly (never claiming
  `xhigh`); in live trials it completed a read check cleanly.
- No family is impossible under these flags, but the `antigravity` **provider**
  is extension-registered and can never serve the verifier: it vanishes from
  the verifier-flag RPC listing, so `neon` resolves there through its next
  preferred provider (`google-ai-ultra`) instead of wasting an attempt on a
  startup "not found".

`command` is the legacy arbitrary-command override and cannot be combined with
`backend = "pi"`. Arbitrary worker/coordinator CLI arguments are never inherited.
An unknown backend or a model on the legacy backend is an error.

## Tool boundary

The fixed command is:

```text
pi --mode json --no-session --offline
   --no-extensions --no-mcp --no-skills --no-prompt-templates
   --no-themes --no-context-files --no-approve
   --tools read,grep,find,ls --system-prompt <verifier instructions>
```

An optional `--model` is a single argv value, not shell text. The acceptance
prompt goes to stdin. It contains criteria and evidence pointers, not the
worker's close reason or ordinary notes. No worker session is continued.

The boundary is the available tool implementations, **not a read-only prompt**:

- No shell, PowerShell, edit, write, subagent, tool search or generated-code tool.
- No discovered, configured or built-in extension, including the worker control
  extension. No MCP connection or hidden/deferred MCP tool. `--tools` alone
  would **not** remove MCP reachability in pi.
- Project trust is declined for this invocation; context files, skills, themes
  and prompt-template discovery are disabled. No persistent session is written.
- Inherited worker/session identity and ripgrep command configuration are
  removed. The verifier is attributed as `QUARTERMASTER_ACTOR=verifier`.
- Each run has the existing timeout and bounded stdout/stderr; cancellation
  terminates the pi process group, including search helpers. The adapter
  refuses an observed tool name outside its fixed read set.

This is **not an OS sandbox or a confidentiality boundary**. The pi executable,
its built-in tools, and operator-controlled model/auth configuration are trusted.
The model can read files the OS user can read, including outside the repository;
do not use this adapter for untrusted tasks with access to sensitive files.
Normal pi credential refresh/cache bookkeeping is not an agent write capability.
No tool is provided to execute a test, query GitHub, inspect a cluster, or fetch a
URL. If direct live files cannot establish a criterion, the verifier must fail
it as uncheckable. Worker-produced logs are claims, not proof of current state.
Future remote evidence adapters require their own narrowly reviewed boundary;
adding bash or an arbitrary MCP server is not a supported workaround.

## Verdicts and retries

Pi's JSON-mode exit code is not enough: provider failures can exit zero.
Quartermaster accepts a verdict only from the last completed assistant message
followed by `agent_settled` with `aborted: false`. Thinking, tool results, stream
deltas and earlier replies never become verdicts. The final text must end in a
`VERDICT` JSON line. A pass also requires a successful read-tool result.

The result uses the existing per-criterion pass/evidence representation. Every
supplied criterion must be present, in order, with the same text and nonempty
evidence. Without an Acceptance section, two to four derived criteria are
required. Missing, malformed, incomplete or out-of-boundary output cannot close
a task. Malformed output consumes a failed round, like the legacy parser;
launch, timeout and provider failures spend no round. Oversized evidence fails
instead of creating an unreadable journal entry. The default two failed
rounds still escalate to `needs_me`.

The ordinary journal is authoritative, not a worker's `VERIFY:` note or close
reason. A pi journal entry additionally binds its cached pass to the backend,
model and acceptance prompt. An old legacy pass or changed prompt cannot skip a
new pi verification. Same-scope passes retain the one-hour retry window; failed
rounds are not reset by changing backends.

## Tests and isolated trial

```sh
GOMAXPROCS=2 go test -p 2 -run 'Test(PiVerifier|ParsePi|ValidatePi|RunPiVerifier|VerifierOutput|ClassifyPi|ResolvePi|LoadConfigVerifier)' .
python3 scripts/pi-verifier-trial.py --model PROVIDER/MODEL
```

The trial builds a scratch binary and runs the real pi process using existing
authentication. All tasks, configuration, journal and close effects are fixtures
under a fresh private temporary directory. It checks a live-file pass, an unmet
criterion and two-round escalation, forbidden project resources, fixed launch
arguments and fresh process invocation. It retains evidence locally, never closes a live task,
and does not modify live verifier or model settings.

## Separately gated activation and rollback

1. Review and merge the adapter under the normal review/check policy.
2. Separately authorize installation and opt-in configuration. Record the
   previous binary revision and verifier configuration; install through the
   ordinary gated installation procedure.
3. Run the isolated trial, then inspect the selected real task's acceptance
   criteria and verify the closure gate. Only after explicit live-acceptance
   authorization, run `quartermaster close <task> --by worker --reason "..."`.
4. Read the genuine `verify` journal entry and task status. A failure stays open;
   fix the evidence or limitations, never supply a hand-written pass or use a
   manual close to claim the adapter worked.

To roll back, restore the previous verifier configuration/binary under the same
operational gate. If the task requires pi only, stop attempting closure instead
of letting the legacy default invoke Claude. Keep authentic journal records;
rollback is not permission to erase failures or manufacture passes.
