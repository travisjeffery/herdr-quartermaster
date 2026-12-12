// The delegated desk session's wakeup channel is the coordinator inbox
// transport with its own message type, notice and status label. These
// fixtures exercise that channel through the same production policy.
import { describe, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync, readFileSync, existsSync, appendFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import net from "node:net";
import {
  coordinatorInbox,
  coordinatorChannel,
  deskChannel,
  installCoordinatorInbox,
  installDeskInbox,
} from "../pi/coordinator.ts";

const pause = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, tries = 500) { for (let i = 0; i < tries; i++) { if (fn()) return; await pause(10); } assert.fail("condition timed out"); }
const fastOpts = { quietWindowMs: 60, pollMs: 15, preflightTimeoutMs: 1000, flightGraceMs: 120 };
const cursor = (n) => String(1700000000000000000n + BigInt(n));

function fixture({ channel = deskChannel, root = mkdtempSync(path.join(tmpdir(), "qm-desk-")), seed = [], refs = () => 'delegation_done "dlg-fixture"' } = {}) {
  const sock = path.join(root, "desk-inbox.sock"), session = path.join(root, "session");
  writeFileSync(session, seed.map((e) => `${JSON.stringify(e)}\n`).join(""), { mode: 0o600 });
  const entries = [...seed];
  const handlers = new Map(), messages = [], statuses = new Map(), reads = [];
  let terminal;
  const model = { text: "", idle: true, pending: false, overlay: false, hold: false };
  const editor = { getText: () => model.text };
  const ctx = {
    mode: "tui",
    model: { provider: "fixture", id: "fixture" },
    isIdle: () => model.idle,
    hasPendingMessages: () => model.pending,
    sessionManager: { getSessionFile: () => session, getEntries: () => entries },
    ui: {
      getEditorText: () => model.text,
      setStatus: (key, value) => { statuses.set(key, value); },
      setWidget: (_, factory) => factory?.({ getFocusedComponent: () => editor, hasOverlay: () => model.overlay }),
      onTerminalInput: (fn) => { terminal = fn; return () => { terminal = undefined; }; },
      notify: () => {},
      setEditorText: () => assert.fail("editor write"),
      pasteToEditor: () => assert.fail("paste"),
    },
  };
  const pi = {
    on: (name, fn) => { const list = handlers.get(name) || []; list.push(fn); handlers.set(name, list); return () => list.splice(list.indexOf(fn), 1); },
    getCommands: () => [],
    exec: async (_, args) => {
      assert.deepEqual(args.slice(0, 2), ["desk", "handoff"], "only the read-only projection");
      reads.push(args);
      return { code: 0, stdout: await refs(args) };
    },
    sendUserMessage: () => assert.fail("human message"),
    sendMessage: (m, opts) => {
      messages.push({ m, opts });
      if (!model.hold) persist(m);
    },
  };
  function persist(m) { const entry = { type: "custom_message", ...m }; entries.push(entry); appendFileSync(session, `${JSON.stringify(entry)}\n`); }
  const inbox = coordinatorInbox(pi, ctx, sock, (e) => e === editor, { ...fastOpts, channel });
  const emit = (event, payload = {}) => [...(handlers.get(event) || [])].map((h) => h(payload, ctx));
  return {
    sock, session, entries, messages, model, statuses, reads, emit,
    close: inbox.close,
    type: (text) => { terminal?.(text); model.text = text; },
    submit: (text) => { terminal?.(text); model.text = text; terminal?.("\r"); model.text = ""; },
  };
}

async function call(f, req) {
  const tokenFile = `${f.sock}.token`;
  await until(() => existsSync(tokenFile));
  const token = readFileSync(tokenFile, "utf8");
  return new Promise((resolve, reject) => {
    const conn = net.createConnection(f.sock); let data = "";
    conn.on("error", reject);
    conn.on("connect", () => conn.write(`${JSON.stringify({ token, session: f.session, ...req })}\n`));
    conn.on("data", (chunk) => { data += chunk; });
    conn.on("end", () => resolve(JSON.parse(data)));
  });
}

describe("desk inbox channel", { concurrency: true }, () => {
  test("renders a nonempty delta once with a durable receipt and no model turn", async () => {
    const f = fixture();
    try {
      assert.equal((await call(f, { op: "inbox", through: cursor(1) })).ok, true);
      await until(() => f.messages.length === 1);
      const { m, opts } = f.messages[0];
      assert.equal(m.customType, "quartermaster.desk");
      assert.match(m.content, /approves nothing.*\n.*dlg-fixture/);
      assert.deepEqual(f.reads, [["desk", "handoff", "--since", "0", "--through", cursor(1)]]);
      assert.deepEqual(m.details, { session: f.session, through: cursor(1) });
      assert.equal(opts.triggerTurn, false);
      assert.equal(opts.deliverAs, "followUp");
      const receipts = readFileSync(f.session, "utf8").split("\n").filter(Boolean).map(JSON.parse)
        .filter((e) => e.type === "custom_message" && e.customType === "quartermaster.desk");
      assert.equal(receipts.length, 1);
      await until(() => f.statuses.get("quartermaster.desk") === undefined);
      const status = await call(f, { op: "inbox_status" });
      assert.equal(status.ack, cursor(1));
      assert.equal(status.wake_state, "idle");
      // A repeated watermark never wakes a second turn.
      await call(f, { op: "inbox", through: cursor(1) });
      await pause(140);
      assert.equal(f.messages.length, 1);
      // Only the desk channel's status key is ever touched.
      assert.ok(!f.statuses.has("quartermaster.inbox"));
    } finally { f.close(); }
  });

  test("a draft, a paste and typing hold the wakeup, with a desk status label", async () => {
    const f = fixture();
    try {
      f.type("half a thought");
      await call(f, { op: "inbox", through: cursor(2) });
      await pause(140);
      assert.equal(f.messages.length, 0);
      assert.equal(f.statuses.get("quartermaster.desk"), "desk: pending");
      assert.equal((await call(f, { op: "inbox_status" })).wake_state, "draft");
      assert.equal(f.model.text, "half a thought");

      f.type("\x1b[200~"); f.model.text = "";
      await pause(140);
      assert.equal(f.messages.length, 0);
      assert.equal((await call(f, { op: "inbox_status" })).wake_state, "draft");

      f.type("\x1b[201~"); f.model.text = "";
      await until(() => f.messages.length === 1);
      assert.equal(f.messages[0].m.customType, "quartermaster.desk");
    } finally { f.close(); }
  });

  test("a submitted prompt's preflight holds the wakeup until the run settles", async () => {
    const f = fixture();
    try {
      f.submit("what needs me?");
      await pause(0);
      await call(f, { op: "inbox", through: cursor(3) });
      assert.equal((await call(f, { op: "inbox_status" })).wake_state, "preflight");
      await pause(140);
      assert.equal(f.messages.length, 0);
      f.model.idle = false;
      f.emit("before_agent_start");
      f.emit("agent_start");
      await pause(60);
      assert.equal(f.messages.length, 0);
      assert.equal((await call(f, { op: "inbox_status" })).wake_state, "busy");
      f.model.idle = true;
      f.emit("agent_settled");
      await until(() => f.messages.length === 1);
      assert.equal(f.messages[0].m.customType, "quartermaster.desk");
    } finally { f.close(); }
  });

  test("an archived delta behind a draft is silent; the next user turn reconciles from live state", async () => {
    let live = 'delegation_done "dlg-fixture"';
    const f = fixture({ refs: () => live });
    try {
      f.type("my draft");
      await call(f, { op: "inbox", through: cursor(4) });
      assert.deepEqual(f.emit("session_before_switch", { reason: "new" }), [{ cancel: true }]);
      assert.equal(f.model.text, "my draft");
      live = ""; // operator acked on another surface before the queued wake rendered
      f.type("");
      await until(() => f.reads.length > 0);
      assert.equal((await call(f, { op: "inbox_status" })).queued, false);
      assert.equal(f.messages.length, 0);
      assert.equal((await call(f, { op: "inbox_status" })).ack, "");
      live = 'decision_needed "new-instance"';
      await Promise.all(f.emit("before_agent_start", { messageType: "user" }));
      const operator = { role: "user", content: "What is waiting?" };
      const receipt = { role: "custom", customType: "quartermaster.desk", content: "stale-instance" };
      const [{ messages }] = f.emit("context", { messages: [receipt, operator] });
      assert.deepEqual(messages.at(-1), operator);
      assert.match(messages[0].content, /new-instance/);
      assert.doesNotMatch(JSON.stringify(messages), /stale-instance/);
    } finally { f.close(); }
  });

  test("fresh rotation refuses committed input, streaming and an open prompt, not a settled editor", async () => {
    const f = fixture();
    const rotate = () => f.emit("session_before_switch", { reason: "new" })[0];
    try {
      f.submit("in preflight");
      await pause(0);
      assert.deepEqual(rotate(), { cancel: true });
      f.model.idle = false;
      f.emit("agent_start");
      assert.deepEqual(rotate(), { cancel: true });
      assert.deepEqual(f.emit("agent_before_settle", { entries: [] }), [undefined]);
      f.model.idle = true; f.emit("agent_settled");
      f.model.pending = true;
      assert.deepEqual(rotate(), { cancel: true });
      f.model.pending = false;
      f.emit("ui_prompt_start");
      assert.deepEqual(rotate(), { cancel: true });
      f.emit("ui_prompt_end");
      assert.equal(rotate(), undefined);
      assert.deepEqual(f.reads, []);
      assert.deepEqual(f.messages, []);
    } finally { f.close(); }
  });

  test("a coordinator-channel receipt never certifies a desk delivery", async () => {
    const root = mkdtempSync(path.join(tmpdir(), "qm-desk-"));
    const session = path.join(root, "session");
    const f = fixture({ root, seed: [{ type: "custom_message", customType: "quartermaster.inbox", details: { session, through: cursor(4) } }] });
    try {
      // The wakeup is accepted but never persisted: only the seeded
      // coordinator receipt names this watermark, and it must not count.
      f.model.hold = true;
      await call(f, { op: "inbox", through: cursor(4) });
      await until(() => f.messages.length === 1);
      assert.equal(f.messages[0].m.customType, "quartermaster.desk");
      await until(() => f.statuses.get("quartermaster.desk") === "desk: delivery error (retained)");
      const held = await call(f, { op: "inbox_status" });
      assert.equal(held.ack, "");
      assert.equal(held.queued, true);
      await pause(140);
      assert.equal(f.messages.length, 1, "a failed watermark never loops model turns");
    } finally { f.close(); }
  });

  test("the coordinator channel keeps its message type, notice and label", async () => {
    const f = fixture({ channel: coordinatorChannel });
    try {
      f.type("draft");
      await call(f, { op: "inbox", through: cursor(5) });
      await pause(100);
      assert.equal(f.statuses.get("quartermaster.inbox"), "inbox: pending");
      f.type(""); f.model.text = "";
      await until(() => f.messages.length === 1);
      assert.equal(f.messages[0].m.customType, "quartermaster.inbox");
      assert.match(f.messages[0].m.content, /^\[quartermaster ticker: automated, not the user, approves nothing\]/);
    } finally { f.close(); }
  });

  test("only notifications: no text op, and a malformed channel is refused", async () => {
    const f = fixture();
    try {
      const res = await call(f, { op: "prompt", text: "rm -rf /" });
      assert.equal(res.ok, false);
      assert.equal(f.messages.length, 0);
    } finally { f.close(); }
    const root = mkdtempSync(path.join(tmpdir(), "qm-desk-"));
    assert.throws(() => fixture({ root, channel: { messageType: "quartermaster.desk", notice: "", label: "desk" } }), /channel/);
  });

  test("installers register both launch flags and connect commands", () => {
    const flags = [], commands = [], events = [];
    const pi = {
      registerFlag: (name, def) => flags.push([name, def.type, def.default]),
      registerCommand: (name) => commands.push(name),
      on: (name) => events.push(name),
    };
    installCoordinatorInbox(pi);
    installDeskInbox(pi);
    assert.deepEqual(flags, [["quartermaster-coordinator", "string", ""], ["quartermaster-desk", "string", ""]]);
    assert.deepEqual(commands, ["quartermaster-inbox-connect", "quartermaster-desk-connect"]);
    assert.deepEqual(events, ["session_start", "session_start"]);
  });
});
