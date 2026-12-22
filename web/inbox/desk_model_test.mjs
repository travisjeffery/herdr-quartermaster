import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(here, 'desk_model.js'), 'utf8');

function load() {
  const window = {};
  vm.runInNewContext(source, { window });
  // Values built inside the vm realm fail strict deep-equality across
  // realms; compare their JSON shape instead.
  const plain = (v) => (v === undefined ? v : JSON.parse(JSON.stringify(v)));
  const raw = new Set(['actionID', 'fuzzyScore', 'ago', 'closable', 'groupKey', 'selectable', 'effectiveAt', 'moveSelection', 'moveSection', 'selectionAfter', 'describeVerb', 'subline', 'pollDue', 'changeTouches', 'reloadDelay', 'streamBackoff', 'streamSilent']);
  return Object.fromEntries(Object.entries(window.qmDeskModel).map(([k, fn]) => [k, typeof fn !== 'function' || raw.has(k) ? fn : (...args) => plain(fn(...args))]));
}

const decide = { task: 't-a', title: 'Merge the fix?', kind: 'decide', recommendation: 2, hash: 'h1', choices: [{ number: '1', label: 'Hold', path: '/tap/a1' }, { number: '2', label: 'Merge now', path: '/tap/a2', recommended: true }] };
const snap = {
  breakers: [{ task: 't-paused' }],
  catchup: {
    actions: [
      decide,
      { task: 't-b', kind: 'critical', stop: 'money', recommendation: 1, hash: 'h2', choices: [{ number: '1', label: 'Go', path: '/tap/b1', recommended: true }] },
      { task: 't-c', kind: 'merge', pr_number: 9 },
      { kind: 'decide' },
    ],
    running: [
      { task: 't-w', title: 'Working', state: 'working', next: 'worker' },
      { task: 't-r', title: 'In review', state: 'in review', next: 'reviewer' },
      { task: 't-k', title: 'Landed', state: 'merged', next: 'worker' },
      { task: 't-x', title: 'After other', state: 'blocked', next: 't-w' },
      { task: 't-e', title: 'Vendor', state: 'blocked', next: 'external' },
      { task: 't-n', title: 'Stalled', state: 'idle', next: 'worker' },
      { task: 't-c', title: 'Ready', state: 'ready to merge', next: 'you' },
    ],
    // The prose arrays stay in the snapshot for other readers; the page
    // reads only the structured ones.
    decided: ['t-a: AUTO: merged PR #7', 't-w: AUTO: pushed'],
    changes: ['needs you: t-w opened PR #3'],
    decided_items: [
      { task: 't-a', kind: 'auto', text: 'merged PR #7' },
      { task: 't-w', kind: 'auto', text: 'pushed' },
      { id: 'dec-0123456789ab', task: 't-q', kind: 'decide', answer: '2 Ship it', by: 'tj', via: 'tap phone', at: '2026-01-01T00:00:05Z', text: '2 Ship it' },
    ],
    changed_items: [{ task: 't-w', kind: 'needs_you', text: 't-w opened PR #3' }],
    parked_count: 2,
  },
  fleet: [{ bead: 't-w', pr_number: 3, agent_kind: 'claude', age: '2h', profile: 'own' }],
};

test('queue keeps server order, drops task-less items, moves skipped items last and hides answered ones', () => {
  const m = load();
  const ids = (q) => q.map((a) => a.task);
  assert.deepEqual(ids(m.buildQueue(snap)), ['t-a', 't-b', 't-c']);
  assert.deepEqual(ids(m.buildQueue(snap, new Set([m.actionID(decide)]))), ['t-b', 't-c', 't-a']);
  assert.deepEqual(ids(m.buildQueue(snap, new Set(), new Set([m.actionID(snap.catchup.actions[1])]))), ['t-a', 't-c']);
});

test('an item keeps its identity when its signed paths are reminted', () => {
  const m = load();
  const reminted = { ...decide, choices: decide.choices.map((c) => ({ ...c, path: `${c.path}-fresh` })) };
  assert.equal(m.actionID(decide), m.actionID(reminted));
});

test('the default verb is the recommendation, and a stop line is never pre-armed', () => {
  const m = load();
  assert.deepEqual(m.defaultVerb(decide), { verb: 'choose', choice: '2' });
  assert.equal(m.defaultVerb({ ...decide, stop: 'secrets' }), null);
  assert.equal(m.defaultVerb(snap.catchup.actions[1]), null);
  assert.equal(m.defaultVerb({ task: 't-r', kind: 'run', command: 'gh auth login' }), null);
  assert.deepEqual(m.defaultVerb(snap.catchup.actions[2]), { verb: 'merge' });
  assert.deepEqual(m.defaultVerb({ task: 't-d', kind: 'result', result_id: 'dlg-1' }), { verb: 'ack' });
  assert.deepEqual(m.defaultVerb({ task: 't-p', kind: 'plan', path: '/desk/plan/abc' }), { verb: 'choose', choice: 'approve' });
  assert.equal(m.defaultVerb({ task: 't-p', kind: 'plan', stop: 'production delete or stateful replace', path: '/desk/plan/abc' }), null);
  assert.equal(m.defaultVerb({ task: 't-q', kind: 'question', free_text_path: '/tap/q' }), null);
});

test('choices map to digit keys by number, or by position when they have none', () => {
  const m = load();
  assert.deepEqual(m.choicesFor(decide).map((c) => [c.key, c.number, c.recommended]), [['1', '1', false], ['2', '2', true]]);
  const proposal = { task: 'p1', kind: 'proposal', choices: [{ number: 'approve', label: 'Approve', path: '/desk/distill/p1/approve' }, { number: 'dismiss', label: 'Dismiss', path: '/desk/distill/p1/dismiss' }] };
  assert.deepEqual(m.choicesFor(proposal).map((c) => [c.key, c.number]), [['1', 'approve'], ['2', 'dismiss']]);
  assert.deepEqual(m.choicesFor({ kind: 'plan', path: '/desk/plan/abc' }).map((c) => c.number), ['approve']);
  // A choice without a signed path cannot be answered here.
  assert.deepEqual(m.choicesFor({ kind: 'decide', choices: [{ number: '1', label: 'x' }] }), []);
  // The recommendation number marks its choice even without the flag.
  assert.equal(m.recommendedChoice({ kind: 'decide', recommendation: 1, choices: [{ number: '1', label: 'x', path: '/tap/x' }] }).number, '1');
});

test('each verb says exactly what confirming it does', () => {
  const m = load();
  assert.equal(m.describeVerb({ verb: 'choose', choice: '2' }, decide), 'Answer 2. Merge now');
  assert.equal(m.describeVerb({ verb: 'merge' }, snap.catchup.actions[2]), 'Ask the desk to merge PR #9 for t-c');
  assert.equal(m.describeVerb({ verb: 'ack' }, { task: 't-d', result_id: 'dlg-1' }), 'Acknowledge delegation result dlg-1');
});

test('work groups tasks by whose move it is and leaves queued tasks to the queue', () => {
  const m = load();
  const groups = Object.fromEntries(m.workGroups(snap, { queued: new Set(['t-c']) }).map((g) => [g.key, g.rows.map((r) => r.id)]));
  assert.deepEqual(groups, { working: ['t-w'], shipping: ['t-r', 't-k'], waiting: ['t-x', 't-e'], idle: ['t-n'] });
  const w = m.workGroups(snap).find((g) => g.key === 'working').rows[0];
  assert.equal(w.pr, 3);
  assert.equal(w.agent, 'claude');
  assert.equal(w.profile, 'own');
  assert.deepEqual(m.workGroups(snap, { filter: 'stall' }).flatMap((g) => g.rows.map((r) => r.id)), ['t-n']);
});

test('a live session shows what the agent is doing right now', () => {
  const m = load();
  const sessions = [
    { task: 't-w', state: 'working', tool: 'bash', summary: 'go test ./...', last_at: '2026-01-01T00:00:10Z' },
    { task: 't-w', state: 'idle', summary: 'older', last_at: '2026-01-01T00:00:00Z' },
    { task: 't-n', state: 'stale', last_at: '2026-01-01T00:00:00Z' },
  ];
  const rows = Object.fromEntries(m.workGroups(snap, { sessions }).flatMap((g) => g.rows).map((r) => [r.id, r]));
  assert.equal(rows['t-w'].live, 'go test ./...');
  assert.equal(rows['t-n'].live, '');
  assert.equal(rows['t-n'].liveState, 'stale');
});

test('subline states each fact once', () => {
  const m = load();
  assert.equal(m.subline({ state: 'rolling out', detail: 'no agent · rolling out', agent: '', age: '2d' }), 'rolling out · nobody on it');
  // The age has its own column, the agent kind isn't state, and a pull
  // request the detail already names doesn't get named twice.
  assert.equal(m.subline({ state: 'checks failing', detail: 'agent pi · PR #483 checks failing', pr: 483, agent: 'pi', age: '2h' }), 'checks failing · PR #483 checks failing');
  assert.equal(m.kindWords('prompt'), 'approval');
  assert.equal(m.statusWords('needs_me'), 'needs you');
  assert.equal(m.subline({ state: 'blocked', next: 't-w', detail: '' }), 'blocked · after t-w');
  assert.equal(m.subline({ state: 'blocked', next: 'external', detail: '' }), 'blocked · outside');
});

test('decided and changed items are read as data, never parsed from prose', () => {
  const m = load();
  assert.deepEqual(m.catchupEvent({ task: 'app-x1y2.17', kind: 'auto', text: 'merged PR #7' }), { id: '', task: 'app-x1y2.17', kind: 'auto', stop: '', text: 'merged PR #7', answer: '', by: '', via: '', at: 0 });
  assert.equal(m.catchupEvent({ kind: 'auto', text: 'pushed' }).stop, '');
  // A prose line is not an item: nothing in it becomes a task.
  const f = m.feed({ catchup: { decided: ['t-a: AUTO: merged'], changes: ['t-w opened PR #3'] } }, []);
  assert.deepEqual([f.decided, f.changes], [[], []]);
  assert.equal(typeof m.parseEventLine, 'undefined');
});

test('the navigator is one list: decisions first, then work by group', () => {
  const m = load();
  const rows = m.navRows({ snap });
  assert.deepEqual(rows.map((r) => `${r.type}:${r.type === 'header' ? r.group : r.task}`), [
    'header:you', 'decision:t-a', 'decision:t-b', 'decision:t-c',
    'header:working', 'task:t-w', 'header:shipping', 'task:t-r', 'task:t-k',
    'header:waiting', 'task:t-x', 'task:t-e', 'header:idle', 'task:t-n',
  ]);
  // t-c is ready to merge: it is in the queue, so Work does not repeat it.
  assert.equal(rows.filter((r) => r.task === 't-c').length, 1);
  assert.equal(rows[0].count, 3);
  // A collapsed section keeps its header and count and hides its rows.
  const folded = m.navRows({ snap, collapsed: new Set(['shipping']) });
  assert.equal(folded.find((r) => r.group === 'shipping' && r.type === 'header').count, 2);
  assert.equal(folded.some((r) => r.task === 't-r'), false);
  // An empty queue still shows its header, so "nothing needs you" is visible.
  assert.deepEqual(m.navRows({ snap: { catchup: { actions: [], running: [] } } }).map((r) => r.key), ['h:you']);
  // The filter narrows both decisions and tasks.
  assert.deepEqual(m.navRows({ snap, filter: 'vendor' }).filter((r) => r.type !== 'header').map((r) => r.task), ['t-e']);
});

test('the updates lens lists what ran without you, what changed and the last day', () => {
  const m = load();
  const updates = [
    { id: 'u1', task: 't-w', change: 'PR green', at: '2026-01-01T00:00:10Z' },
    { id: 'u2', task: 't-r', change: 'blocked', urgent: true, at: '2026-01-01T00:00:20Z' },
  ];
  const rows = m.navRows({ snap, updates, lens: 'updates', readAt: Date.parse('2026-01-01T00:00:15Z') });
  assert.deepEqual(rows.filter((r) => r.type === 'header').map((r) => [r.group, r.count]), [['auto', 3], ['change', 1], ['update', 2]]);
  const auto = rows.find((r) => r.kind === 'auto');
  assert.deepEqual([auto.task, auto.stop, auto.text], ['t-a', '', 'merged PR #7']);
  const answered = rows.find((r) => r.kind === 'answered');
  assert.deepEqual([answered.task, answered.stop, answered.text], ['t-q', '', '2 Ship it · by tj · via tap phone']);
  const changed = rows.find((r) => r.kind === 'change');
  assert.deepEqual([changed.task, changed.text], ['t-w', 't-w opened PR #3']);
  const recent = rows.filter((r) => r.kind === 'update');
  assert.deepEqual(recent.map((r) => [r.task, r.unread, !!r.urgent]), [['t-r', true, true], ['t-w', false, false]]);
  assert.equal(m.feed(snap, updates, Date.parse('2026-01-01T00:00:15Z')).unread, 5);
});

test('selection moves over rows, skips headers and clamps at the ends', () => {
  const m = load();
  const rows = m.navRows({ snap });
  const first = rows[1].key;
  assert.equal(m.moveSelection(rows, '', 1), first);
  assert.equal(m.moveSelection(rows, first, -1), first);
  assert.equal(m.moveSelection(rows, rows[3].key, 1), 't:t-w', 'steps over the Working header');
  assert.equal(m.moveSelection(rows, 't:t-n', 1), 't:t-n');
  assert.equal(m.moveSelection([], 'x', 1), '');
  assert.equal(m.moveSection(rows, first, 1), 't:t-w');
  assert.equal(m.moveSection(rows, 't:t-k', 1), 't:t-x');
  assert.equal(m.moveSection(rows, 't:t-k', -1), 't:t-w');
  assert.equal(m.moveSection(rows, 't:t-n', 1), 't:t-n');
});

test('when an item leaves the list the selection lands on what followed it', () => {
  const m = load();
  const before = m.navRows({ snap });
  const answered = new Set([m.actionID(decide)]);
  const after = m.navRows({ snap, done: answered });
  assert.equal(m.selectionAfter(before, after, before[1].key), before[2].key, 'the next decision');
  assert.equal(m.selectionAfter(before, after, 't:t-w'), 't:t-w', 'an unaffected selection stays');
  const last = m.navRows({ snap: { ...snap, catchup: { ...snap.catchup, running: snap.catchup.running.slice(0, -2) } } });
  assert.equal(m.selectionAfter(before, last, 't:t-n'), 't:t-e', 'falls back to the row before it');
  assert.equal(m.selectionAfter(before, [], 't:t-n'), '');
});

test('the summary counts each task once', () => {
  const m = load();
  const s = m.summarize(snap);
  assert.deepEqual([s.needYou, s.working, s.shipping, s.waiting, s.idle], [3, 1, 2, 2, 1]);
  assert.deepEqual([s.ranWithoutYou, s.parked, s.breakers], [2, 2, 1]);
  assert.equal(m.summarize(null).breakers, 0);
});

test('closing a task is offered only for decisions that live on it', () => {
  const m = load();
  for (const kind of ['prompt', 'plan', 'critical', 'decide', 'run', 'question', 'merge']) assert.equal(m.closable({ kind, task: 't-a' }), true, kind);
  for (const kind of ['result', 'proposal']) assert.equal(m.closable({ kind, task: 't-a' }), false, kind);
  assert.equal(m.closable({ kind: 'question', task: '' }), false);
  assert.equal(m.closable(null), false);
});

test('palette ranking prefers word starts and keeps ties in listed order', () => {
  const m = load();
  const commands = [{ title: 'Close task' }, { title: 'Add note' }, { title: 'Show profiles', keywords: 'profile' }, { title: 'Collapse section' }];
  assert.deepEqual(m.rankCommands(commands, 'cl').map((c) => c.title).slice(0, 2), ['Close task', 'Collapse section']);
  assert.deepEqual(m.rankCommands(commands, 'profile').map((c) => c.title), ['Show profiles']);
  // Keywords help a command be found but never outrank or dilute a title.
  const lenses = [{ title: 'Mark updates as read', keywords: 'caught up clear' }, { title: 'Show updates', keywords: 'ran without you changes feed' }];
  assert.equal(m.rankCommands(lenses, 'updates')[0].title, 'Show updates');
  assert.equal(m.rankCommands(lenses, 'feed')[0].title, 'Show updates');
  assert.deepEqual(m.rankCommands(commands, 'zzz'), []);
  assert.equal(m.rankCommands(commands, '').length, 4);
  assert.ok(m.fuzzyScore('an', 'Add note') > m.fuzzyScore('an', 'Show profiles'));
});

test('ages read at a glance', () => {
  const m = load();
  const now = 1_000_000_000;
  assert.equal(m.ago(now - 10_000, now), 'now');
  assert.equal(m.ago(now - 5 * 60_000, now), '5m');
  assert.equal(m.ago(now - 3 * 3_600_000, now), '3h');
  assert.equal(m.ago(now - 2 * 86_400_000, now), '2d');
  assert.equal(m.ago(0, now), '');
});

test('the page polls at its usual rate without the stream and slowly with it', () => {
  const M = load();
  assert.deepEqual(M.pollEvery(false), { snapshot: 20000, updates: 60000 });
  assert.deepEqual(M.pollEvery(true), { snapshot: 120000, updates: 300000 });
  // A 5s timer polls on the tick that makes the last fetch old enough.
  const every = M.pollEvery(false).snapshot;
  assert.equal(M.pollDue({ now: 15000, lastAt: 0, every }), false);
  assert.equal(M.pollDue({ now: 20000, lastAt: 0, every }), true);
  assert.equal(M.pollDue({ now: 19500, lastAt: 0, every }), true, 'a tick that fires a little early still polls');
  // A fetch made for any other reason pushes the next poll out.
  assert.equal(M.pollDue({ now: 20000, lastAt: 12000, every }), false);
  assert.equal(M.pollDue({ now: 100000, lastAt: 0, every: M.pollEvery(true).snapshot }), false);
  assert.equal(M.pollDue({ now: 120000, lastAt: 0, every: M.pollEvery(true).snapshot }), true);
});

test('a change frame is a bounded list of identifiers, and anything else means everything', () => {
  const M = load();
  assert.deepEqual(M.parseChange('{"seq":42,"kinds":["task.note_added","run.updated"],"tasks":["t-a","t-b"]}'), { seq: 42, kinds: ['task.note_added', 'run.updated'], tasks: ['t-a', 't-b'], more: false });
  assert.deepEqual(M.parseChange({ seq: 7, kinds: [], tasks: ['t-a'], more: true }), { seq: 7, kinds: [], tasks: ['t-a'], more: true });
  const everything = { seq: 0, kinds: [], tasks: [], more: true };
  for (const bad of ['', 'not json', '[1,2]', 'null', '"text"', undefined, null, 12]) assert.deepEqual(M.parseChange(bad), everything, `parseChange(${JSON.stringify(bad)})`);
  // Fields of the wrong shape are dropped, not trusted.
  assert.deepEqual(M.parseChange({ seq: 'x', kinds: 'task.created', tasks: [1, '', 't-a', null, { id: 't-b' }] }), { seq: 0, kinds: [], tasks: ['t-a'], more: false });
  assert.deepEqual(M.parseChange({ seq: -3, tasks: 'abc' }), { seq: 0, kinds: [], tasks: [], more: false });
  const many = M.parseChange({ seq: 1, tasks: Array.from({ length: 500 }, (_, i) => `t-${i}`), kinds: Array.from({ length: 90 }, (_, i) => `k.${i}`) });
  assert.equal(many.tasks.length, 128);
  assert.equal(many.kinds.length, 32);
});

test('changes that pile up before a refetch are one change', () => {
  const M = load();
  const a = { seq: 3, kinds: ['task.note_added'], tasks: ['t-a'], more: false };
  const b = { seq: 9, kinds: ['task.note_added', 'run.updated'], tasks: ['t-b', 't-a'], more: false };
  assert.deepEqual(M.mergeChanges(a, b), { seq: 9, kinds: ['task.note_added', 'run.updated'], tasks: ['t-a', 't-b'], more: false });
  assert.deepEqual(M.mergeChanges(null, a), a);
  assert.deepEqual(M.mergeChanges(a, null), a);
  assert.equal(M.mergeChanges(a, { seq: 0, kinds: [], tasks: [], more: true }).more, true);
});

test('only a change about the task in view refreshes its detail', () => {
  const M = load();
  const change = { seq: 3, kinds: ['task.note_added'], tasks: ['t-a', 't-b'], more: false };
  assert.equal(M.changeTouches(change, 't-a'), true);
  assert.equal(M.changeTouches(change, 't-z'), false);
  assert.equal(M.changeTouches(change, ''), false);
  assert.equal(M.changeTouches(null, 't-a'), false);
  // A frame that stands for more than it lists touches whatever is in view.
  assert.equal(M.changeTouches({ seq: 0, kinds: [], tasks: [], more: true }, 't-z'), true);
  assert.equal(M.changeTouches({ seq: 0, kinds: [], tasks: [], more: true }, ''), false);
});

test('a change refetches soon when the page is quiet and no more than every few seconds when it is not', () => {
  const M = load();
  // Nothing fetched lately: just the debounce.
  assert.equal(M.reloadDelay({ now: 100000, lastLoadAt: 0 }), 400);
  assert.equal(M.reloadDelay({ now: 100000, lastLoadAt: 90000 }), 400);
  // Fetched a second ago: wait out the rest of the gap.
  assert.equal(M.reloadDelay({ now: 100000, lastLoadAt: 99000 }), 3000);
  assert.equal(M.reloadDelay({ now: 100000, lastLoadAt: 100000 }), 4000);
  assert.equal(M.reloadDelay({ now: 100000, lastLoadAt: 99000, debounce: 100, gap: 1500 }), 500);
});

test('a stream that closed for good is reopened with a backoff', () => {
  const M = load();
  assert.deepEqual([0, 1, 2, 3, 4, 5, 6, 50].map((n) => M.streamBackoff(n)), [2000, 4000, 8000, 16000, 32000, 60000, 60000, 60000]);
  assert.equal(M.streamBackoff(-2), 2000);
  assert.equal(M.streamBackoff(undefined), 2000);
});

test('a stream that has said nothing for over a minute is treated as down', () => {
  const M = load();
  // The server pings every 25 seconds, so two missed pings is not yet silence.
  assert.equal(M.streamSilent({ now: 100000, lastAt: 100000 - 26000 }), false);
  assert.equal(M.streamSilent({ now: 100000, lastAt: 100000 - 55000 }), false);
  assert.equal(M.streamSilent({ now: 100000, lastAt: 100000 - 70000 }), false);
  assert.equal(M.streamSilent({ now: 100000, lastAt: 100000 - 70001 }), true);
  assert.equal(M.streamSilent({ now: 100000 }), true);
});

test('a decision is known by its ID and answered without links in the snapshot', () => {
  const m = load();
  const proposal = { id: 'dec-aaaaaaaaaaaa', kind: 'proposal', subject: 'dp-1', choices: [{ number: 'approve', label: 'Approve', path: '/desk/distill/dp-1/approve' }] };
  const question = { id: 'dec-bbbbbbbbbbbb', task: 't-q', kind: 'decide', hash: 'abcd1234', free_text: true, choices: [{ number: '1', label: 'Yes', linkable: true }, { number: '2', label: 'No' }] };
  assert.equal(m.actionID(question), 'dec-bbbbbbbbbbbb');
  // A proposal is about no task, and still in the queue.
  assert.deepEqual(m.buildQueue({ catchup: { actions: [proposal, question] } }).map((a) => a.id), ['dec-aaaaaaaaaaaa', 'dec-bbbbbbbbbbbb']);
  // Only a choice the server can mint a link for is offered.
  assert.deepEqual(m.choicesFor(question).map((c) => [c.number, c.path]), [['1', '']]);
  assert.equal(m.takesText(question), true);
  assert.equal(m.takesText({ ...question, free_text: false }), false);
  // A reminted snapshot does not change the item's identity.
  assert.equal(m.actionID({ ...question, choices: [] }), m.actionID(question));
});

test('an action reports its state, and a passkey refusal falls back to a draft', () => {
  const m = load();
  assert.deepEqual(m.describeAction({ state: 'queued' }, 'Merge PR #3'), { text: 'Merge PR #3: queued.', tone: '' });
  assert.deepEqual(m.describeAction({ state: 'blocked', why: 'PR is closed' }, 'Merge'), { text: 'Merge: blocked — PR is closed.', tone: 'err' });
  assert.deepEqual(m.describeAction({ state: 'done', summary: 'merged' }, 'Merge'), { text: 'Merge: done — merged.', tone: 'ok' });
  assert.equal(m.describeAction({ state: 'needs_tj', why: 'checks red' }, 'Merge').tone, 'warn');
  assert.equal(m.needsPasskeyFallback(403, 'self-host WebAuthn mode is not active'), true);
  assert.equal(m.needsPasskeyFallback(403, 'per-action WebAuthn assertions are only used for self-host sessions'), true);
  assert.equal(m.needsPasskeyFallback(undefined, 'passkey cancelled; nothing changed'), false);
  assert.equal(m.needsPasskeyFallback(403, 'WebAuthn challenge is unknown, expired, or already used'), false);
  assert.equal(m.needsPasskeyFallback(undefined, 'this browser cannot complete the passkey check'), true);
  assert.equal(m.needsPasskeyFallback(403, 'that task is closed'), false);
  assert.equal(m.needsPasskeyFallback(409, 'passkey'), false);
});

test('a deadline says what it will do and when', () => {
  const m = load();
  const clock = () => '15:00';
  assert.equal(m.describeDeadline({ at: '2026-01-01T15:00:00Z', on_timeout: 'park' }, clock), 'parks at 15:00');
  assert.equal(m.describeDeadline({ at: '2026-01-01T15:00:00Z', on_timeout: 'recommend', default: 2, default_label: 'Ship it' }, clock), 'takes 2 (Ship it) at 15:00');
  assert.equal(m.describeDeadline({}, clock), '');
});

test('a held question says when its batch goes', () => {
  const m = load();
  const clock = () => '07:30';
  assert.equal(m.describeHeld('2026-01-02T07:30:00Z', clock), 'held until 07:30');
  assert.equal(m.describeHeld(undefined, clock), '');
  assert.equal(m.describeHeld('not a time', clock), '');
});

test('a snapshot naming tasks only under the new key reads the same', () => {
  const m = load();
  const renamed = JSON.parse(JSON.stringify(snap).replaceAll('"bead":', '"task":'));
  assert.deepEqual(m.workGroups(renamed), m.workGroups(snap));
});

test('a browser card only interrupts someone who is elsewhere', () => {
  const m = load();
  const view = { latest_seq: 9, notification: { title: 'Quartermaster needs you', body: 'Ship it?', urgent: true, task: 't-a' } };
  // Elsewhere: show it, and the cursor moves so it never repeats.
  assert.deepEqual(m.notificationPlan({ view, focused: false, cursor: 4 }),
    { show: { title: 'Quartermaster needs you', body: 'Ship it?', urgent: true, task: 't-a', tag: 'quartermaster-needs-you' }, cursor: 9 });
  // Looking at the desk: no card, and no replay when they look away.
  assert.deepEqual(m.notificationPlan({ view, focused: true, cursor: 4 }), { show: null, cursor: 9 });
  // Quiet hours hold the cursor too, so the work comes back as one card.
  assert.deepEqual(m.notificationPlan({ view: { ...view, quiet: true }, focused: false, cursor: 4 }), { show: null, cursor: 4 });
  assert.deepEqual(m.notificationPlan({ view: { ...view, quiet: true }, focused: true, cursor: 4 }), { show: null, cursor: 9 });
  // A quiet card can't replace a question that's still waiting.
  assert.equal(m.notificationPlan({ view: { latest_seq: 10, notification: { title: 'Quartermaster: done', body: 'Runbook' } }, cursor: 9 }).show.tag, 'quartermaster');
  assert.deepEqual(m.notificationPlan({ view: { latest_seq: 9 }, cursor: 4 }), { show: null, cursor: 9 });
  assert.deepEqual(m.notificationPlan({ view: null, cursor: 4 }), { show: null, cursor: 4 });
});

test('prolonged quota staleness surfaces as its own visible item in the desk navigator', () => {
  const m = load();
  const snap = {
    degraded_sources: [
      {
        source: 'quota',
        state: 'stale',
        last_ok_at: '2026-12-20T04:32:28Z',
        last_error: 'quota readings stale (antigravity, claude, openai; older than 6h0m0s)',
        bookmark_frozen: true,
      },
    ],
    fleet: [{ task: 't-work', title: 'Working task', state: 'working' }],
    catchup: { actions: [] },
  };
  assert.equal(m.summarize(snap).alerts, 1);
  const rows = m.navRows({ snap });
  const alertHeader = rows.find((r) => r.type === 'header' && r.group === 'alerts');
  const alertRow = rows.find((r) => r.type === 'health' && r.source === 'quota');
  assert.ok(alertHeader && alertHeader.count === 1);
  assert.ok(alertRow);
  assert.equal(alertRow.group, 'alerts');
  assert.equal(alertRow.degraded.bookmark_frozen, true);
});
