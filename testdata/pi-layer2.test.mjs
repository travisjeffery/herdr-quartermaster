// The guard of quartermaster's pi extension in the delegated background
// coordinator (QUARTERMASTER_LAYER=exec): run by layer2decisions_test.go
// with node --test. An ask-listed command becomes a select dialog for its
// supervisor; everything else blocks with Layer 2's hand-off, never a
// worker's "RUN: note on your task".
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, mkdirSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";

const dir = mkdtempSync(path.join(os.tmpdir(), "qm-layer2-"));
const hook = path.join(dir, "hook.sh");
writeFileSync(
  hook,
  `input=$(cat)
case "$input" in
  *deny-me*) echo "denied by policy" >&2; exit 2 ;;
  *ask-me*|*kubectl*) printf '{"hookSpecificOutput":{"permissionDecision":"ask","permissionDecisionReason":"this needs a human"}}' ;;
esac
`,
);
mkdirSync(path.join(dir, "pi", "control"), { recursive: true });
writeFileSync(path.join(dir, "pi", "control", "config.json"), JSON.stringify({ ask: ["^kubectl delete "] }));
process.env.QUARTERMASTER_PI_BASH_HOOKS = hook;
process.env.QUARTERMASTER_STATE_DIR = dir;

const { default: factory } = await import("../pi/quartermaster.ts");

function load(layer) {
  delete process.env.QUARTERMASTER_LAYER;
  delete process.env.QUARTERMASTER_COORDINATOR_LAYER;
  if (layer) process.env[layer] = "exec";
  const handlers = {};
  const entries = [];
  const pi = {
    registerFlag() {},
    registerCommand() {},
    getCommands: () => [],
    getFlag: () => undefined,
    on: (name, fn) => ((handlers[name] ||= []).push(fn)),
    appendEntry: (customType, data) => entries.push({ customType, data }),
    sendMessage() {},
    sendUserMessage() {},
    events: { emit() {} },
  };
  factory(pi);
  const selects = [];
  const run = async (command, { mode = "rpc", answer } = {}) => {
    const ctx = {
      mode,
      cwd: dir,
      isIdle: () => true,
      sessionManager: { getBranch: () => [] },
      ui: {
        setStatus() {},
        select: async (title, options) => {
          selects.push({ title, options });
          return answer;
        },
      },
    };
    const rs = await Promise.all((handlers.tool_call || []).map((h) => h({ toolName: "bash", input: { command } }, ctx)));
    return rs.find((r) => r) || {};
  };
  return { run, selects, entries };
}

for (const layer of ["QUARTERMASTER_LAYER", "QUARTERMASTER_COORDINATOR_LAYER"]) {
  test(`${layer}=exec asks about an ask-listed command as a dialog and follows its answer`, async () => {
    const l2 = load(layer);
    const cmd = "kubectl delete ns scratch";

    const declined = await l2.run(cmd); // the supervisor declines an unanswered one
    assert.equal(declined.block, true);
    assert.match(declined.reason, /this needs a human/);
    assert.match(declined.reason, /put the command to the operator as a desk decision/);
    assert.match(declined.reason, /\[quartermaster\.dialog-answer\]/);
    assert.doesNotMatch(declined.reason, /your task/);
    assert.equal(l2.selects.length, 1);
    assert.equal(l2.selects[0].title, `pi guard asks: Bash command\n${cmd}\nthis needs a human`);
    assert.deepEqual(l2.selects[0].options, ["Yes, run it", "No, block it"]);

    const approved = await l2.run(cmd, { answer: "Yes, run it" });
    assert.equal(approved.block, undefined);

    const refused = await l2.run(cmd, { answer: "No, block it" });
    assert.equal(refused.block, true);
    assert.match(refused.reason, /^Declined by the operator through quartermaster/);
    assert.ok(l2.entries.some((e) => e.customType === "quartermaster.ask" && e.data.layer === "exec"));
  });
}

test("Layer 2 blocks what it may not ask about with its own hand-off, never a task's", async () => {
  const l2 = load("QUARTERMASTER_LAYER");
  for (const [cmd, opts] of [
    ["rm -rf ask-me", {}], // a hook asks, but the ask list doesn't name it
    ["kubectl delete ns scratch", { mode: "tui" }], // a Layer 2 in a pane has no supervisor to ask
    ["echo deny-me", {}], // a hook blocks
  ]) {
    const r = await l2.run(cmd, opts);
    assert.equal(r.block, true, cmd);
    assert.match(r.reason, /you are the background coordinator/, cmd);
    assert.match(r.reason, /quartermaster task note/, cmd);
    assert.doesNotMatch(r.reason, /\bbd note\b/, cmd);
    assert.match(r.reason, /--status needs_tj/, cmd);
    assert.doesNotMatch(r.reason, /RUN: note on your task/, cmd);
  }
  assert.equal(l2.selects.length, 0);
  assert.equal((await l2.run("echo fine")).block, undefined);
});

test("Layer 2 never touches its layer, which the --by fence reads", async () => {
  const l2 = load("QUARTERMASTER_LAYER");
  for (const cmd of [
    "env -u QUARTERMASTER_LAYER quartermaster dispatch b-1 --by human",
    "QUARTERMASTER_COORDINATOR_LAYER= QUARTERMASTER_LAYER=desk quartermaster close b-1 --by human",
    "unset QUARTERMASTER_LAYER; quartermaster answer b-1 1 --expect x --by human",
  ]) {
    const r = await l2.run(cmd);
    assert.equal(r.block, true, cmd);
    assert.match(r.reason, /never changes or unsets its layer/, cmd);
  }
  const w = load("");
  assert.equal((await w.run("echo $QUARTERMASTER_LAYER")).block, undefined);
});

test("a worker is unchanged: no dialog, the task hand-off", async () => {
  const w = load("");
  const r = await w.run("kubectl delete ns scratch");
  assert.equal(r.block, true);
  assert.match(r.reason, /RUN: note on your task/);
  assert.match(r.reason, /quartermaster task note/);
  assert.match(r.reason, /quartermaster task update/);
  assert.doesNotMatch(r.reason, /\bbd (note|update)\b/);
  assert.equal(w.selects.length, 0);
});
