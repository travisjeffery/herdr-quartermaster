import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(here, 'desk_chat_model.js'), 'utf8');

function load() {
  const window = {};
  vm.runInNewContext(source, { window });
  return window.qmDeskChatModel;
}
const plain = (v) => JSON.parse(JSON.stringify(v));

const ev = (seq, kind, extra = {}) => ({ seq, stream_id: 's1', at: '2026-01-01T00:00:00Z', kind, ...extra });

test('a turn streams, then its final message replaces the deltas', () => {
  const c = load();
  const m = c.createModel();
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', client_id: 'web-abc', text: 'status of t-a?' }));
  c.applyEvent(m, ev(2, 'turn_start', { turn_id: 'turn-1', input_id: 'web-1' }));
  c.applyEvent(m, ev(3, 'assistant_thinking_delta', { turn_id: 'turn-1' }));
  assert.equal(m.byKey.get('turn:turn-1').thinking, true);
  c.applyEvent(m, ev(4, 'tool_start', { turn_id: 'turn-1', tool_name: 'bash', tool_summary: 'quartermaster show t-a' }));
  assert.equal(m.byKey.get('turn:turn-1').tool, 'quartermaster show t-a');
  c.applyEvent(m, ev(5, 'tool_end', { turn_id: 'turn-1' }));
  c.applyEvent(m, ev(6, 'assistant_text_delta', { turn_id: 'turn-1', delta: 'It is ' }));
  c.applyEvent(m, ev(7, 'assistant_text_delta', { turn_id: 'turn-1', delta: 'working.' }));
  assert.equal(c.entryText(m.byKey.get('turn:turn-1')), 'It is working.');
  assert.equal(m.status.busy, true);
  c.applyEvent(m, ev(8, 'assistant_message', { turn_id: 'turn-1', text: '[tool call: bash]\nIt is working.', model: 'fable' }));
  c.applyEvent(m, ev(9, 'turn_end', { turn_id: 'turn-1' }));
  const turn = m.byKey.get('turn:turn-1');
  assert.deepEqual(plain(turn.parts), ['It is working.']);
  assert.equal(turn.streaming, false);
  assert.equal(turn.model, 'fable');
  assert.equal(m.status.busy, false);
  assert.deepEqual(plain(m.entries.map((e) => e.key)), ['in:web-1', 'turn:turn-1']);
});

test('events are applied once and a foreign stream asks for a reload', () => {
  const c = load();
  const m = c.createModel();
  assert.equal(c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', text: 'hi' })), true);
  assert.equal(c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', text: 'changed' })), true);
  assert.equal(m.byKey.get('in:web-1').text, 'hi');
  assert.equal(c.applyEvent(m, { ...ev(2, 'turn_start', { turn_id: 'turn-1' }), stream_id: 's2' }), false);
});

test('system inputs are told apart from the operator, and disposable rotations stay quiet', () => {
  const c = load();
  const m = c.createModel();
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'handoff-dlg-1-blocked', client_id: 'quartermaster-handoff', text: '[quartermaster.desk-handoff-result] …' }));
  c.applyEvent(m, ev(2, 'input_admitted', { input_id: 'web-2', client_id: 'web-abc', text: 'ok' }));
  c.applyEvent(m, ev(3, 'session_rotated', { reason: 'disposable' }));
  c.applyEvent(m, ev(4, 'session_rotated', { reason: 'web_ui' }));
  c.applyEvent(m, ev(5, 'daemon_notice', { notice: 'started' }));
  c.applyEvent(m, ev(6, 'daemon_notice', { notice: 'rotation failed', error: true }));
  assert.deepEqual(plain(m.entries.map((e) => [e.role, e.origin || e.text])), [['user', 'system'], ['user', 'you'], ['system', 'New context started.'], ['system', 'rotation failed']]);
});

test('a snapshot settles turns the desk is no longer running and marks uncertain inputs', () => {
  const c = load();
  const m = c.applySnapshot({
    stream_id: 's1', last_seq: 9, status: { alive: true, busy: false },
    events: [
      { seq: 1, kind: 'input_admitted', input_id: 'web-1', text: 'go' },
      { seq: 2, kind: 'turn_start', turn_id: 'turn-1', input_id: 'web-1' },
      { seq: 3, kind: 'assistant_text_delta', turn_id: 'turn-1', delta: 'partial' },
    ],
    uncertain_inputs: [{ input_id: 'web-1' }],
  });
  assert.equal(m.lastSeq, 9);
  const turn = m.byKey.get('turn:turn-1');
  assert.equal(turn.streaming, false);
  assert.deepEqual(plain(turn.parts), ['partial']);
  assert.equal(m.byKey.get('in:web-1').state, 'uncertain');
  // A later delta shows the snapshot settled it too early: it resumes.
  c.applyEvent(m, ev(10, 'assistant_text_delta', { turn_id: 'turn-1', delta: ' and more' }));
  assert.equal(c.entryText(turn), 'partial and more');
  assert.equal(turn.streaming, true);
  // The turn the desk is busy on stays live.
  const live = c.applySnapshot({ stream_id: 's1', status: { alive: true, busy: true, active_input: 'web-1' }, events: [{ seq: 1, kind: 'turn_start', turn_id: 'turn-1', input_id: 'web-1' }] });
  assert.equal(live.byKey.get('turn:turn-1').streaming, true);
  assert.equal(live.status.busy, true);
});

test('a reply is sent as a reference, and the text as typed', () => {
  const c = load();
  const m = c.createModel();
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', client_id: 'web-abc', text: 'what is left?' }));
  c.applyEvent(m, ev(2, 'assistant_message', { turn_id: 'turn-225fcd803b3a', text: 'Two things are left:\n\n1. rollout\n2. the verifier run' }));
  const target = c.replyTarget(m.byKey.get('turn:turn-225fcd803b3a'), { time: '14:32' });
  assert.deepEqual(plain(target), { ref: 'turn-225fcd803b3a', who: 'desk', time: '14:32', quote: 'Two things are left:\n\n1. rollout\n2. the verifier run', selected: '' });
  // A desk message is named by its turn; nothing of it goes into the text.
  assert.deepEqual(plain(c.composeMessage({ body: ' do the rollout first ', reply: target })), { text: 'do the rollout first', reply_to: { turn_id: 'turn-225fcd803b3a' } });
  // An input is named by its input id.
  const mine = c.replyTarget(m.byKey.get('in:web-1'));
  assert.deepEqual(plain(c.composeMessage({ body: 'and the rest', reply: mine })), { text: 'and the rest', reply_to: { input_id: 'web-1' } });
  // No target, or a target with nothing to name: just the text.
  assert.deepEqual(plain(c.composeMessage({ body: ' hi ' })), { text: 'hi' });
  assert.deepEqual(plain(c.composeMessage({ body: 'hi', reply: { ref: '', who: 'desk' } })), { text: 'hi' });
});

test('replying to part of a message sends that part for the desk to quote', () => {
  const c = load();
  const desk = { role: 'desk', turn: 'turn-1', parts: ['a long answer with many parts'] };
  const target = c.replyTarget(desk, { quote: ' many parts ' });
  assert.equal(target.quote, 'many parts');
  assert.deepEqual(plain(c.composeMessage({ body: 'which?', reply: target })), { text: 'which?', reply_to: { turn_id: 'turn-1', quote: 'many parts' } });
  // A long selection is shown as an excerpt and sent bounded.
  const long = c.replyTarget(desk, { quote: 'word '.repeat(2000) });
  assert.ok(long.quote.length <= 602 && long.quote.endsWith(' …'));
  assert.equal(long.selected.length, 4000);
  // A bad time is dropped rather than shown.
  assert.equal(c.replyTarget(desk, { time: 'yesterday' }).time, '');
  // Nothing to quote, nothing to reply to.
  assert.equal(c.replyTarget({ role: 'desk', turn: 'turn-2', parts: [] }), null);
  assert.equal(c.replyTarget({ role: 'system', text: 'New context started.' }), null);
});

test('an admitted reply is drawn from the reference the desk resolved', () => {
  const c = load();
  const m = c.createModel();
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-2', text: 'do the rollout first', reply_to: { turn_id: 'turn-1', who: 'desk', at: '2026-01-01T14:32:00Z', quote: 'Two things are left:' } }));
  const sent = m.byKey.get('in:web-2');
  assert.deepEqual(plain(c.replyOf(sent)), { key: 'turn:turn-1', ref: 'turn-1', who: 'desk', at: '2026-01-01T14:32:00Z', time: '', quote: 'Two things are left:' });
  assert.equal(c.entryText(sent), 'do the rollout first');
  c.applyEvent(m, ev(2, 'input_admitted', { input_id: 'web-3', text: 'to add', reply_to: { input_id: 'web-2', who: 'you', quote: 'do the rollout first' } }));
  assert.deepEqual(plain(c.replyOf(m.byKey.get('in:web-3'))), { key: 'in:web-2', ref: 'web-2', who: 'you', at: '', time: '', quote: 'do the rollout first' });
  // With a reference, the text is never read for a header.
  const typed = "[replying to the desk's message (turn-9)]\n> pasted\n\nsee above";
  c.applyEvent(m, ev(3, 'input_admitted', { input_id: 'web-4', text: typed, reply_to: { turn_id: 'turn-1', who: 'desk', quote: 'Two things are left:' } }));
  assert.equal(c.replyOf(m.byKey.get('in:web-4')).ref, 'turn-1');
  assert.equal(c.entryText(m.byKey.get('in:web-4')), typed);
  // No reference, no header: not a reply. A desk message never is one.
  c.applyEvent(m, ev(4, 'input_admitted', { input_id: 'web-5', text: 'plain', reply_to: {} }));
  assert.equal(c.replyOf(m.byKey.get('in:web-5')), null);
  assert.equal(c.replyOf({ role: 'desk', turn: 'turn-1', parts: ['x'] }), null);
});

// Before replies had a field, the page wrote a header and a quote into the
// text. Those messages are still in the timeline.
const OLD_REPLY = "[replying to the desk's message from 14:32 (turn-225fcd803b3a)]\n> Two things are left:\n>\n> 1. rollout\n> 2. the verifier run\n\ndo the rollout first";

test('a reply sent with its quote in the text still reads back', () => {
  const c = load();
  assert.deepEqual(plain(c.decodeReply(OLD_REPLY)), { who: 'desk', time: '14:32', ref: 'turn-225fcd803b3a', quote: 'Two things are left:\n\n1. rollout\n2. the verifier run', body: 'do the rollout first' });
  const m = c.createModel();
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', client_id: 'web-abc', text: OLD_REPLY }));
  const old = m.byKey.get('in:web-1');
  assert.deepEqual(plain(c.replyOf(old)), { key: 'turn:turn-225fcd803b3a', ref: 'turn-225fcd803b3a', who: 'desk', at: '', time: '14:32', quote: 'Two things are left:\n\n1. rollout\n2. the verifier run' });
  assert.equal(c.entryText(old), 'do the rollout first');
  assert.equal(c.keyOfRef('turn-225fcd803b3a'), 'turn:turn-225fcd803b3a');
  assert.equal(c.keyOfRef('code-1'), 'turn:code-1');
  assert.equal(c.keyOfRef('web-1'), 'in:web-1');
  assert.equal(c.decodeReply('[replying to my message (web-2)]\n> my point\n\nto add').who, 'you');
  assert.equal(c.decodeReply('[replying to an automated update (handoff-dlg-1)]\n> Delegation finished.\n\nthanks').who, 'system');
});

test('replying to your own reply quotes what you wrote, not its header', () => {
  const c = load();
  const mine = { role: 'user', origin: 'you', inputID: 'web-2', text: "[replying to the desk's message (turn-1)]\n> old\n\nmy point" };
  const target = c.replyTarget(mine);
  assert.deepEqual(plain(target), { ref: 'web-2', who: 'you', time: '', quote: 'my point', selected: '' });
  assert.deepEqual(plain(c.composeMessage({ body: 'to add', reply: target })), { text: 'to add', reply_to: { input_id: 'web-2' } });
  const auto = c.replyTarget({ role: 'user', origin: 'system', inputID: 'handoff-dlg-1', text: 'Delegation finished.' });
  assert.equal(auto.who, 'system');
  assert.deepEqual(plain(c.composeMessage({ body: 'thanks', reply: auto })), { text: 'thanks', reply_to: { input_id: 'handoff-dlg-1' } });
});

test('a long message is quoted as a bounded excerpt', () => {
  const c = load();
  const long = Array.from({ length: 30 }, (_, i) => `line ${i}`).join('\n');
  const cut = c.excerpt(long);
  assert.equal(cut.split('\n').length, 8);
  assert.ok(cut.endsWith(' …'));
  assert.ok(c.excerpt('word '.repeat(400)).length <= 602);
  assert.equal(c.excerpt('short'), 'short');
  assert.equal(c.excerpt('a\n\n\n\nb'), 'a\n\nb');
});

test('ordinary text is never mistaken for a reply', () => {
  const c = load();
  assert.equal(c.decodeReply('> quoted\n\nplain'), null);
  assert.equal(c.decodeReply('[replying to the desk] hello'), null);
  assert.equal(c.decodeReply("[replying to the desk's message (turn-1)]\nno quote"), null);
  assert.equal(c.bodyOf('plain'), 'plain');
  assert.equal(c.replyOf({ role: 'user', inputID: 'web-1', text: '> quoted\n\nplain' }), null);
});

test('a message is composed from its body, task context and reply target', () => {
  const c = load();
  const reply = { ref: 'turn-1', who: 'desk', time: '', quote: 'which one?', selected: '' };
  assert.deepEqual(plain(c.composeMessage({ body: 'the second', context: 't-a', reply })), { text: 't-a: the second', reply_to: { turn_id: 'turn-1' } });
  assert.deepEqual(plain(c.composeMessage({ body: 'nudge it', context: 't-a' })), { text: 't-a: nudge it' });
  assert.deepEqual(plain(c.composeMessage({ body: 't-a: already', context: 't-a' })), { text: 't-a: already' });
  // The desk's direct commands go out exactly as typed, replying to nothing.
  for (const cmd of ['status', 'status?', 'ack dlg-1', 'answer t-a 2', 'close t-a --reason done']) {
    assert.deepEqual(plain(c.composeMessage({ body: cmd, context: 't-a', reply })), { text: cmd });
  }
  assert.deepEqual(plain(c.composeMessage({ body: 'statuses are odd', context: 't-a' })), { text: 't-a: statuses are odd' });
});

test('the message cursor moves over what the log shows', () => {
  const c = load();
  const m = c.createModel();
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', text: 'hi' }));
  c.applyEvent(m, ev(2, 'turn_start', { turn_id: 'turn-1', input_id: 'web-1' }));
  c.applyEvent(m, ev(3, 'turn_end', { turn_id: 'turn-1' }));
  c.applyEvent(m, ev(4, 'assistant_message', { turn_id: 'turn-2', text: 'answer' }));
  c.applyEvent(m, ev(5, 'turn_start', { turn_id: 'turn-3', input_id: 'web-9' }));
  // turn-1 ended with nothing to show; turn-3 is still running.
  assert.deepEqual(plain(c.visibleEntries(m).map((e) => e.key)), ['in:web-1', 'turn:turn-2', 'turn:turn-3']);
  assert.equal(c.lastDeskEntry(m).key, 'turn:turn-2');
  assert.equal(c.lastDeskEntry(c.createModel()), null);
});

test('tool lines are stripped outside code fences only', () => {
  const c = load();
  assert.equal(c.stripToolLines('[tool call: bash]\nDone.\n```\n[tool call: kept]\n```'), 'Done.\n```\n[tool call: kept]\n```');
});

test('a parallel lane turn streams beside the main turn without making the desk busy', () => {
  const c = load();
  const m = c.createModel();
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', text: 't-a: deploy it' }));
  c.applyEvent(m, ev(2, 'turn_start', { turn_id: 'turn-main', input_id: 'web-1' }));
  c.applyEvent(m, ev(3, 'input_admitted', { input_id: 'web-2', lane: 'lane-abcd1234', text: 't-b: check it' }));
  c.applyEvent(m, ev(4, 'turn_start', { turn_id: 'turn-lane', input_id: 'web-2', lane: 'lane-abcd1234' }));
  c.applyEvent(m, ev(5, 'tool_start', { turn_id: 'turn-lane', lane: 'lane-abcd1234', tool_summary: 'quartermaster show t-b' }));
  c.applyEvent(m, ev(6, 'tool_start', { turn_id: 'turn-main', tool_summary: 'quartermaster dispatch t-a' }));
  // Each turn keeps its own working line.
  assert.equal(m.byKey.get('turn:turn-lane').tool, 'quartermaster show t-b');
  assert.equal(m.byKey.get('turn:turn-main').tool, 'quartermaster dispatch t-a');
  assert.equal(m.byKey.get('turn:turn-lane').lane, 'lane-abcd1234');
  assert.equal(m.byKey.get('in:web-2').lane, 'lane-abcd1234');
  assert.equal(c.lanesRunning(m), 1);
  c.applyEvent(m, ev(7, 'turn_end', { turn_id: 'turn-main' }));
  assert.equal(m.status.busy, false, 'a running lane does not keep the main lane busy');
  assert.equal(m.byKey.get('turn:turn-lane').streaming, true);
  c.applyEvent(m, ev(8, 'turn_start', { turn_id: 'turn-lane2', input_id: 'web-3', lane: 'lane-ffff0000' }));
  assert.equal(m.status.busy, false);
  assert.equal(c.lanesRunning(m), 2);
});

test('a snapshot keeps running lane turns streaming and settles stale ones', () => {
  const c = load();
  const m = c.applySnapshot({
    stream_id: 's1',
    last_seq: 4,
    status: { alive: true, busy: false, phase: 'idle', parallel_cap: 15, parallel_inputs: ['web-2'] },
    events: [
      ev(1, 'turn_start', { turn_id: 'turn-a', input_id: 'web-2', lane: 'lane-1' }),
      ev(2, 'assistant_text_delta', { turn_id: 'turn-a', input_id: 'web-2', lane: 'lane-1', delta: 'looking' }),
      ev(3, 'turn_start', { turn_id: 'turn-b', input_id: 'web-3', lane: 'lane-2' }),
      ev(4, 'assistant_text_delta', { turn_id: 'turn-b', input_id: 'web-3', lane: 'lane-2', delta: 'done' }),
    ],
  });
  assert.equal(m.byKey.get('turn:turn-a').streaming, true);
  assert.equal(m.byKey.get('turn:turn-b').streaming, false);
  assert.equal(m.status.busy, false);
  assert.equal(m.status.parallelCap, 15);
});

test('/parallel and mode parallel compose a lane message', () => {
  const c = load();
  assert.deepEqual(plain(c.parseParallel('/parallel  check t-b')), { body: 'check t-b', parallel: true });
  assert.deepEqual(plain(c.parseParallel('/PARALLEL')), { body: '', parallel: true });
  assert.deepEqual(plain(c.parseParallel('/parallels are fun')), { body: '/parallels are fun', parallel: false });
  assert.deepEqual(plain(c.composeMessage({ body: 'check it', context: 't-b', parallel: true })), { text: 't-b: check it', mode: 'parallel' });
  assert.deepEqual(plain(c.composeMessage({ body: 'check it', context: 't-b' })), { text: 't-b: check it' });
  assert.deepEqual(plain(c.composeMessage({ body: 'status', parallel: true })), { text: 'status', mode: 'parallel' });
});

test('run alongside is offered only while busy on another task', () => {
  const c = load();
  const m = c.createModel();
  m.status.parallelCap = 15;
  assert.equal(c.offerAlongside(m, 't-b'), false, 'idle');
  c.applyEvent(m, ev(1, 'input_admitted', { input_id: 'web-1', text: 't-a: deploy it' }));
  c.applyEvent(m, ev(2, 'turn_start', { turn_id: 'turn-main', input_id: 'web-1' }));
  assert.equal(c.runningTask(m), 't-a');
  assert.equal(c.offerAlongside(m, 't-b'), true);
  assert.equal(c.offerAlongside(m, 't-a'), false, 'same task joins the turn');
  assert.equal(c.offerAlongside(m, ''), false, 'no task');
  m.status.parallelCap = 0;
  assert.equal(c.offerAlongside(m, 't-b'), false, 'lanes off');
  m.status.parallelCap = 15;
  c.applyEvent(m, ev(3, 'turn_end', { turn_id: 'turn-main' }));
  assert.equal(c.offerAlongside(m, 't-b'), false, 'idle again');
});

// 2026-12-20: pi retried a spend limit three times and the desk showed a red
// card per attempt, the failed ones still "Working…", under a Working header.
test('a retried limit is one turn, retrying between attempts and failed at the end', () => {
  const c = load();
  const m = c.createModel();
  const limit = "You've hit your individual spend limit";
  let seq = 0;
  const apply = (kind, extra = {}) => c.applyEvent(m, ev(++seq, kind, { turn_id: 'turn-1', input_id: 'web-1', ...extra }));
  c.applyEvent(m, ev(++seq, 'input_admitted', { input_id: 'web-1', text: 'clean up the docs' }));
  apply('turn_start');
  for (let attempt = 1; attempt <= 3; attempt++) {
    apply('assistant_text_delta', { delta: limit });
    apply('assistant_message', { text: limit, error: true });
    apply('turn_retry', { attempt, max_attempts: 3, notice: `Internal error: ${limit}` });
    const turn = m.byKey.get('turn:turn-1');
    assert.deepEqual(plain(turn.retry), { attempt, max: 3 });
    assert.equal(c.entryText(turn), limit, 'the limit once, however many attempts');
    assert.equal(turn.streaming, true);
    assert.equal(m.status.busy, true);
    assert.equal(c.mainRetrying(m), true);
  }
  // The last attempt runs, so the turn is working again rather than retrying.
  apply('assistant_text_delta', { delta: limit });
  assert.equal(c.mainRetrying(m), false);
  assert.equal(c.entryText(m.byKey.get('turn:turn-1')), limit);
  apply('assistant_message', { text: limit, error: true });
  apply('turn_end');
  const turn = m.byKey.get('turn:turn-1');
  assert.equal(turn.streaming, false, 'no Working… on a failed turn');
  assert.equal(turn.retry, null);
  assert.equal(turn.error, true);
  assert.equal(c.entryText(turn), limit);
  assert.equal(m.status.busy, false, 'the header stops claiming work');
  assert.deepEqual(plain(c.visibleEntries(m).map((e) => e.key)), ['in:web-1', 'turn:turn-1']);
});

test('a retry that succeeds leaves the answer, not the error', () => {
  const c = load();
  const m = c.createModel();
  let seq = 0;
  const apply = (kind, extra = {}) => c.applyEvent(m, ev(++seq, kind, { turn_id: 'turn-1', input_id: 'web-1', ...extra }));
  apply('turn_start');
  apply('assistant_message', { text: '529 overloaded', error: true });
  apply('turn_retry', { attempt: 1, max_attempts: 3, notice: '529 overloaded' });
  apply('tool_start', { tool_name: 'bash', tool_summary: 'quartermaster show t-a' });
  assert.equal(c.entryText(m.byKey.get('turn:turn-1')), '', 'tool work clears the failed attempt');
  apply('tool_end');
  apply('assistant_message', { text: 'It is working.' });
  apply('turn_end');
  const turn = m.byKey.get('turn:turn-1');
  assert.equal(turn.error, false);
  assert.equal(c.entryText(turn), 'It is working.');
  assert.equal(m.status.busy, false);
});

test('a new turn for the same input settles an attempt an old daemon left streaming', () => {
  const c = load();
  const m = c.createModel();
  // The stored 2026-12-20 shape: a turn per attempt, turn_end only for the last.
  let seq = 0;
  for (const turn of ['turn-a', 'turn-b', 'turn-c', 'turn-d']) {
    c.applyEvent(m, ev(++seq, 'turn_start', { turn_id: turn, input_id: 'web-1' }));
    if (turn === 'turn-a') c.applyEvent(m, ev(++seq, 'assistant_message', { turn_id: turn, input_id: 'web-1', text: 'Checking the docs.' }));
    c.applyEvent(m, ev(++seq, 'assistant_message', { turn_id: turn, input_id: 'web-1', text: 'spend limit\nInternal error: spend limit', error: true }));
  }
  c.applyEvent(m, ev(++seq, 'turn_end', { turn_id: 'turn-d', input_id: 'web-1' }));
  assert.deepEqual(plain(m.entries.map((e) => e.key)), ['turn:turn-d'], 'one card for the whole turn');
  assert.equal(c.entryText(m.entries[0]), 'Checking the docs.\n\nspend limit');
  assert.equal(m.entries.some((e) => e.streaming), false);
  assert.equal(m.status.busy, false);
  // A lane beside the main turn has its own input, so nothing settles it early.
  c.applyEvent(m, ev(++seq, 'turn_start', { turn_id: 'turn-lane', input_id: 'web-2', lane: 'lane-1' }));
  c.applyEvent(m, ev(++seq, 'turn_start', { turn_id: 'turn-main', input_id: 'web-3' }));
  assert.equal(m.byKey.get('turn:turn-lane').streaming, true);
});
