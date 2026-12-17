import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(here, 'hq_chat.js'), 'utf8');

function load() {
  // No #hq-chat element: only the pure model is exported.
  const document = { getElementById: () => null };
  const window = { document };
  vm.runInNewContext(source, { window, document });
  return window.qmHQChatModel;
}
const plain = (v) => JSON.parse(JSON.stringify(v));

test('a turn streams deltas, then the final message replaces them; tool lines are stripped', () => {
  const c = load();
  const m = c.createModel();
  const evs = [
    { seq: 1, stream_id: 's', kind: 'input_admitted', input_id: 'web-1', text: 'status of t-a?' },
    { seq: 2, stream_id: 's', kind: 'turn_start', turn_id: 'T1', input_id: 'web-1' },
    { seq: 3, stream_id: 's', kind: 'assistant_text_delta', turn_id: 'T1', delta: 'Partial' },
    { seq: 4, stream_id: 's', kind: 'tool_start', turn_id: 'T1', tool_name: 'bash', tool_summary: 'bd show t-a' },
  ];
  for (const ev of evs) assert.equal(c.applyEvent(m, ev), true);
  const turn = m.entries[1];
  assert.equal(turn.live, 'Partial');
  assert.equal(turn.tool, 'bd show t-a');
  assert.equal(m.status.busy, true);
  c.applyEvent(m, { seq: 5, stream_id: 's', kind: 'assistant_message', turn_id: 'T1', text: '[tool call: bash]\nt-a is in review.' });
  c.applyEvent(m, { seq: 6, stream_id: 's', kind: 'turn_end', turn_id: 'T1' });
  assert.deepEqual(plain(turn.parts), ['t-a is in review.']);
  assert.equal(turn.live, '');
  assert.equal(turn.streaming, false);
  assert.equal(m.status.busy, false);
  // Replays and older events are ignored; another stream asks for a reload.
  assert.equal(c.applyEvent(m, { seq: 3, stream_id: 's', kind: 'assistant_text_delta', turn_id: 'T1', delta: 'dup' }), true);
  assert.equal(turn.live, '');
  assert.equal(c.applyEvent(m, { seq: 7, stream_id: 'other', kind: 'turn_start', turn_id: 'T2' }), false);
});

test('snapshot settles replayed turns unless the desk is busy on that input, and marks uncertain inputs', () => {
  const c = load();
  const snap = {
    stream_id: 's', last_seq: 9,
    status: { alive: true, busy: false, phase: 'idle' },
    events: [
      { seq: 1, kind: 'input_admitted', input_id: 'web-1', text: 'go' },
      { seq: 2, kind: 'turn_start', turn_id: 'T1', input_id: 'web-1' },
      { seq: 3, kind: 'assistant_text_delta', turn_id: 'T1', delta: 'half an answer' },
    ],
    uncertain_inputs: [{ input_id: 'web-1' }],
  };
  const m = c.applySnapshot(snap);
  assert.equal(m.lastSeq, 9);
  assert.equal(m.entries[1].streaming, false);
  assert.deepEqual(plain(m.entries[1].parts), ['half an answer']);
  assert.equal(m.entries[0].state, 'uncertain');
  const busy = c.applySnapshot({ ...snap, status: { alive: true, busy: true, active_input: 'web-1' }, uncertain_inputs: [] });
  assert.equal(busy.entries[1].streaming, true);
  assert.equal(busy.status.busy, true);
});

test('tool-call lines inside code fences are kept', () => {
  const c = load();
  assert.equal(c.stripToolLines('a\n```\n[tool call: x]\n```\n[tool call: y]\nb'), 'a\n```\n[tool call: x]\n```\nb');
});

test('a snapshot that starts mid-turn does not duplicate the reply or drop the busy state', () => {
  const c = load();
  // The 200-event tail begins after turn_start: only deltas of T9 remain.
  const m = c.applySnapshot({
    stream_id: 's',
    last_seq: 41,
    status: { alive: true, busy: true, active_input: 'web-9' },
    events: [
      { seq: 40, kind: 'assistant_text_delta', turn_id: 'T9', input_id: 'web-9', delta: 'Checking ' },
      { seq: 41, kind: 'assistant_text_delta', turn_id: 'T9', input_id: 'web-9', delta: 'the tests' },
    ],
  });
  assert.equal(m.status.busy, true);
  assert.equal(m.entries[0].streaming, true);
  // Same story when the desk's active input is unknown: the turn settles,
  // then resumes on the next delta and the final message replaces it.
  const m2 = c.applySnapshot({ stream_id: 's', last_seq: 40, status: { alive: true }, events: [
    { seq: 40, kind: 'assistant_text_delta', turn_id: 'T9', input_id: 'web-9', delta: 'Checking ' },
  ] });
  assert.equal(m2.entries[0].streaming, false);
  c.applyEvent(m2, { seq: 41, stream_id: 's', kind: 'assistant_text_delta', turn_id: 'T9', delta: 'the tests' });
  assert.equal(m2.entries[0].streaming, true);
  assert.equal(m2.entries[0].live, 'Checking the tests');
  c.applyEvent(m2, { seq: 42, stream_id: 's', kind: 'assistant_message', turn_id: 'T9', text: 'Checking the tests: all pass.' });
  c.applyEvent(m2, { seq: 43, stream_id: 's', kind: 'turn_end', turn_id: 'T9' });
  assert.deepEqual(plain(m2.entries[0].parts), ['Checking the tests: all pass.']);
});

test('the task context prefixes questions but never the desk direct commands', () => {
  const c = load();
  assert.equal(c.withContext('is it done?', 't-a'), 't-a: is it done?');
  assert.equal(c.withContext('t-a: is it done?', 't-a'), 't-a: is it done?');
  assert.equal(c.withContext('is it done?', ''), 'is it done?');
  for (const cmd of ['status', 'status?', 'ack dlg-1', 'answer t-b 2', 'close t-b --reason dup', 'Status']) {
    assert.equal(c.withContext(cmd, 't-a'), cmd);
  }
});
