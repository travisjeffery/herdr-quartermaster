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
# model = "provider/model" # optional; otherwise pi's configured default
# fallback_models = ["provider/backup", "other/model:high"] # optional, see below
max_rounds = 2
minutes = 15
```

Use an already configured, authorized model. Providers implemented by extensions
are unavailable in this backend. Missing pi, missing credentials, unknown models
or unsupported CLI flags fail closed; there is no Claude fallback. This adapter
does not install pi, sign in, change a provider, or change agent settings.

### Model fallback (`fallback_models`)

`fallback_models` is an optional ordered chain of pi models tried after `model`
(or after pi's default when `model` is unset). Only `--model` changes between
attempts: same backend, tools, flags, prompt and policy, model-to-model within
pi only. Every entry must be a physical `provider/model` or
`provider/model:thinking`; virtual router models (for example
`quartermaster/worker-auto`) are rejected because this backend never loads the
extension that registers them. Duplicates (including the primary model), bad
syntax, use on any other backend, and more than four fallbacks fail config load,
before any verifier runs.

An attempt advances to the next model **only** on an infrastructure failure:
quota or rate-limit errors, the provider being unavailable, transport errors
(connection or DNS failures), timeouts, and a model that pi reports as not
found at startup. It **never** advances on a verdict: pass, fail, and
`policy_blocked` outcomes are final for the run, and malformed or
out-of-boundary output keeps its existing failed-round behavior. Authentication
failures also do not fall back; fix the sign-in and retry the close. Attempts
are bounded by the chain length, wait with exponential backoff (2s doubling,
capped at 30s), and share the run's existing `minutes` budget, backoff
included. Infrastructure attempts spend no `max_rounds` round: a run whose
fallback model returns a fail verdict spends exactly one round, exactly like a
single-model run, and a run where every model fails on infrastructure errors
spends none. That exhausted run fails the close with the first infrastructure
error verbatim, so the original provider failure stays visible.

Every attempt is audited with its model, error class and duration. The audit
lines prefix the returned verdict, and `quartermaster close` carries them into
the journal record and the `VERIFY:` note as
`[pi attempts: model=… class=… duration=… result=…; …]`. The cached-pass
context binds the whole ordered chain, so editing `fallback_models` never
reuses a pass recorded for a different chain. With no `fallback_models`, the
backend behaves exactly as the single-model adapter above.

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
  removed. The verifier is attributed as `BEADS_ACTOR=verifier`.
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
GOMAXPROCS=2 go test -p 2 -run 'Test(PiVerifier|ParsePi|ValidatePi|RunPiVerifier|VerifierOutput|ClassifyPi|LoadConfigVerifier)' .
python3 scripts/pi-verifier-trial.py --model PROVIDER/MODEL
```

The trial builds a scratch binary and runs the real pi process using existing
authentication. All beads, configuration, journal and close effects are fixtures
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
