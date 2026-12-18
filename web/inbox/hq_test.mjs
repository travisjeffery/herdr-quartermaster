import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(here, 'hq.js'), 'utf8');

// Load only the pure projections: the page half bails out without body.hq.
function load(extra = {}) {
  const document = { body: { classList: { contains: () => false } } };
  const window = { document, ...extra };
  vm.runInNewContext(source, { window, document, URL });
  // Values built inside the vm realm fail strict deep-equality across
  // realms; compare their JSON shape instead.
  const plain = (v) => (v === undefined ? v : JSON.parse(JSON.stringify(v)));
  return Object.fromEntries(Object.entries(window.qmHQ).map(([k, fn]) => [k, k === 'actionID' ? fn : (...args) => plain(fn(...args))]));
}

const snap = {
  autonomy: { global_level: 5, config_max: 7 },
  catchup: {
    actions: [
      { task: 't-a', kind: 'decide', class: 4, recommendation: 1, hash: 'h1', choices: [{ number: '1', path: '/tap/a', recommended: true }] },
      { task: 't-b', kind: 'critical', class: 8, recommendation: 2, hash: 'h2' },
      { task: 't-c', kind: 'merge', class: 4, pr_number: 9 },
      { kind: 'decide' },
    ],
    running: [
      { task: 't-w', title: 'Working', state: 'working', next: 'worker' },
      { task: 't-r', title: 'In review', state: 'in review', next: 'reviewer' },
      { task: 't-k', title: 'Landed', state: 'merged', next: 'worker' },
      { task: 't-x', title: 'After other', state: 'blocked', next: 't-w' },
      { task: 't-e', title: 'Vendor', state: 'blocked', next: 'external' },
      { task: 't-n', title: 'Stalled', state: 'idle', next: 'worker' },
      { task: 't-y', title: 'Yours', state: 'ready to merge', next: 'you' },
    ],
    decided: ['t-a C4: AUTO: merged'],
    changes: ['t-w opened PR #3'],
  },
  questions: [{ bead: 't-a', autonomy: { effective_level: 3, blocked_reason: 'above_level', can_resume_wait: true, unblock_level: 4, resume_class: 4 } }],
  fleet: [{ bead: 't-w', pr_number: 3, agent_kind: 'claude', age: '2h' }],
};

test('queue keeps server order, drops task-less items, moves later items last and hides answered ones', () => {
  const hq = load();
  const ids = (q) => q.map((a) => a.task);
  assert.deepEqual(ids(hq.buildQueue(snap)), ['t-a', 't-b', 't-c']);
  const later = new Set([hq.actionID(snap.catchup.actions[0])]);
  assert.deepEqual(ids(hq.buildQueue(snap, later)), ['t-b', 't-c', 't-a']);
  const done = new Set([hq.actionID(snap.catchup.actions[1])]);
  assert.deepEqual(ids(hq.buildQueue(snap, new Set(), done)), ['t-a', 't-c']);
});

test('let it decide only offers a level that clears an above-level wait with a recommendation', () => {
  const hq = load();
  const ctx = hq.autonomyByTask(snap);
  assert.deepEqual(hq.letItDecide(snap.catchup.actions[0], ctx['t-a'], snap.autonomy), { level: 4, lease: '' });
  // Critical, merge and recommendation-less items stay with the human.
  assert.equal(hq.letItDecide(snap.catchup.actions[1], ctx['t-a'], snap.autonomy), null);
  assert.equal(hq.letItDecide(snap.catchup.actions[2], ctx['t-a'], snap.autonomy), null);
  assert.equal(hq.letItDecide({ ...snap.catchup.actions[0], recommendation: 0 }, ctx['t-a'], snap.autonomy), null);
  assert.equal(hq.letItDecide(snap.catchup.actions[0], { ...ctx['t-a'], can_resume_wait: false }, snap.autonomy), null);
  assert.equal(hq.letItDecide(snap.catchup.actions[0], { ...ctx['t-a'], blocked_reason: 'critical' }, snap.autonomy), null);
  // L8+ carries a lease.
  assert.deepEqual(hq.letItDecide(snap.catchup.actions[0], { ...ctx['t-a'], unblock_level: 8, resume_class: 8 }, snap.autonomy), { level: 8, lease: '4h' });
});

test('work groups tasks by whose move it is, including tasks waiting on another task', () => {
  const hq = load();
  const groups = Object.fromEntries(hq.workGroups(snap).map((g) => [g.key, g.rows.map((r) => r.id)]));
  assert.deepEqual(groups, { worker: ['t-w'], shipping: ['t-r', 't-k'], task: ['t-x'], external: ['t-e'], nobody: ['t-n'], you: ['t-y'] });
  const w = hq.workGroups(snap).find((g) => g.key === 'worker').rows[0];
  assert.equal(w.pr, 3);
  assert.equal(w.agent, 'claude');
  assert.deepEqual(hq.workGroups(snap, 'stall').flatMap((g) => g.rows.map((r) => r.id)), ['t-n']);
});

test('updates merge the task feed with what ran without you behind one unread count', () => {
  const hq = load();
  const updates = [
    { id: 'u1', task: 't-w', change: 'PR opened', at: '2026-12-17T10:00:00Z' },
    { id: 'u2', task: 't-r', change: 'Checks passed', urgent: true, at: '2026-12-17T12:00:00Z' },
    { id: 'u3', task: 't-r', change: '' },
  ];
  const f = hq.feed(snap, updates, Date.parse('2026-12-17T11:00:00Z'));
  assert.deepEqual(f.items.map((u) => [u.id, u.unread]), [['u2', true], ['u1', false]]);
  assert.deepEqual(f.decided, ['t-a C4: AUTO: merged']);
  assert.equal(f.unread, 1 + 1 + 1);
});

test('work sublines drop repeated facts', () => {
  const hq = load();
  assert.equal(hq.subline({ state: 'rolling out', detail: 'no agent · rolling out · o/r#5 merged', next: 'worker' }, 'shipping'), 'rolling out · no agent · o/r#5 merged');
  assert.equal(hq.subline({ state: 'blocked', detail: '', next: 't-w' }, 'task'), 'blocked · after t-w');
});

test('item identity ignores freshly signed paths so later/answered/current survive a refresh', () => {
  const hq = load();
  const a = { kind: 'decide', task: 't-a', hash: 'h1', path: '/tap/AAAA', free_text_path: '/tap/AAAA' };
  const b = { ...a, path: '/tap/BBBB', free_text_path: '/tap/BBBB' };
  assert.equal(hq.actionID(a), hq.actionID(b));
  assert.notEqual(hq.actionID(a), hq.actionID({ ...a, hash: 'h2' }));
  assert.notEqual(hq.actionID({ kind: 'merge', task: 't', pr_number: 1 }), hq.actionID({ kind: 'merge', task: 't', pr_number: 2 }));
});

test('close task is offered on decisions that close with their task', () => {
  const qmHQ = load();
  for (const kind of ['prompt', 'plan', 'critical', 'decide', 'run', 'question', 'merge']) assert.equal(qmHQ.closable({ kind, task: 't-a' }), true, kind);
  // A delegation result or proposal outlives its task: no close there.
  for (const kind of ['result', 'proposal']) assert.equal(qmHQ.closable({ kind, task: 't-a' }), false, kind);
  assert.equal(qmHQ.closable({ kind: 'question', task: '' }), false);
  assert.equal(qmHQ.closable(null), false);
});
