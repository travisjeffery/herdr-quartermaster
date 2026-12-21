import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(here, 'desk_app.js'), 'utf8');

// The desk app needs a real page to run, so this lifts its DOM insertion
// helpers out of the source and exercises them against an element that
// behaves the way a browser does: append and replaceChildren stringify a
// null child into a visible "null".
function helpers() {
  const start = source.indexOf('  function presentKids');
  const end = source.indexOf('\n', source.indexOf('const setKids', start));
  assert.ok(start >= 0 && end > start, 'desk_app.js should define presentKids/appendKids/setKids');
  const box = {};
  vm.runInNewContext(`${source.slice(start, end)}\nglobalThis.out = { presentKids, appendKids, setKids };`, box);
  return box.out;
}

const element = () => ({
  kids: [],
  append(...kids) { this.kids.push(...kids.map((k) => (k && typeof k === 'object' ? k : String(k)))); },
  replaceChildren(...kids) { this.kids = []; this.append(...kids); },
});

test('an absent conditional slot renders nothing, not "null"', () => {
  const { appendKids, setKids } = helpers();
  const bar = element();
  // The top bar with six paused tasks and no parked questions, and again
  // with neither: the absent slots are the nulls.
  setKids(bar, { n: 6, label: 'paused' }, { n: 0, label: 'need you' }, null);
  assert.deepEqual(bar.kids.map((k) => k.label), ['paused', 'need you']);
  setKids(bar, null, { n: 0, label: 'need you' }, null);
  assert.deepEqual(bar.kids.map((k) => k.label), ['need you']);

  const row = element();
  appendKids(row, { label: 'top' }, null); // an event row with no task
  appendKids(row, undefined, false, [{ label: 'sub' }, [null]]);
  assert.deepEqual(row.kids.map((k) => k.label), ['top', 'sub']);

  const strip = element();
  strip.kids = [{ label: 'old' }];
  setKids(strip);
  assert.deepEqual(strip.kids, []);
});

test('every DOM insertion in the desk app goes through the helpers', () => {
  const offenders = source.split('\n')
    .map((line, i) => [i + 1, line])
    .filter(([, line]) => /\.(append|replaceChildren|prepend)\(/.test(line) && !line.includes('presentKids'));
  assert.deepEqual(offenders, [], 'direct append/replaceChildren stringifies a null child; use appendKids/setKids');
});

// ---- toasts ----
//
// The toast manager lifted whole out of the source, with the real h() and
// insertion helpers, against a small fake DOM and a clock the test drives.
// What matters here is behaviour over time -- what replaces what, what an
// error holds back, when a box is allowed to leave -- and none of that is
// visible in the source text.
function toastDesk({ left = 0 } = {}) {
  const slice = (from, to) => {
    const start = source.indexOf(from);
    const end = to ? source.indexOf(to, start) : source.indexOf('\n', start);
    assert.ok(start >= 0 && end > start, `desk_app.js should contain ${from}`);
    return source.slice(start, end);
  };

  let now = 0;
  let seq = 0;
  const timers = new Map();
  const document = { activeElement: null };
  const make = (tag) => ({
    tag, nodeType: 1, id: '', className: '', textContent: '', kids: [], attrs: {}, listeners: {},
    append(...kids) { this.kids.push(...kids); },
    replaceChildren(...kids) { this.kids = [...kids]; },
    setAttribute(k, v) { this.attrs[k] = v; if (k === 'id') this.id = v; },
    addEventListener(type, fn) { this.listeners[type] = fn; },
    contains(other) { return !!other && (other === this || this.kids.some((k) => k.contains?.(other))); },
    focus() { document.activeElement = this; },
    matches: () => true,
    fire(type) { this.listeners[type]?.({ stopPropagation() {} }); },
  });
  document.createElement = make;
  document.createTextNode = (textContent) => ({ nodeType: 3, textContent });

  const regions = {};
  for (const id of ['toasts', 'desk-announce', 'desk-alert']) { regions[id] = make('div'); regions[id].id = id; }
  const navList = make('div');
  navList.id = 'nav-list';
  navList.getClientRects = () => [{}];
  const focusEl = make('div');
  focusEl.id = 'focus';
  document.activeElement = navList;
  const state = { snap: null, later: new Set(), done: new Set(), left };
  const box = {
    document, navList, focusEl, state,
    $: (id) => regions[id] || null,
    M: { buildQueue: () => Array.from({ length: state.left }) },
    window: {
      setTimeout(fn, ms) { const id = ++seq; timers.set(id, { at: now + ms, fn }); return id; },
      clearTimeout(id) { timers.delete(id); },
      getSelection: () => box.selection || '',
    },
    selection: '',
  };
  vm.runInNewContext([
    slice('  const text ='),
    slice('  const h =', '  const kbd ='),
    slice('  // ---- toasts ----', '  // ---- network ----'),
    'globalThis.out = { toast, announce, announceQueue };',
  ].join('\n'), box);

  const advance = (ms) => {
    const until = now + ms;
    for (;;) {
      const due = [...timers.entries()].filter(([, t]) => t.at <= until).sort((a, b) => a[1].at - b[1].at)[0];
      if (!due) break;
      timers.delete(due[0]);
      now = due[1].at;
      due[1].fn();
    }
    now = until;
  };
  return {
    ...box.out, advance, document, navList, focusEl, state, box,
    shown: () => regions.toasts.kids.map((el) => ({ cls: el.className, text: el.kids[0].textContent, el, x: el.kids[1] })),
    said: () => regions['desk-announce'].textContent,
    alerted: () => regions['desk-alert'].textContent,
  };
}

test('a burst of routine toasts is one box, the newest, never a stack', () => {
  const d = toastDesk();
  // One action followed to its outcome, with other news landing between.
  d.toast('Merge PR #509 for t-dz7j4: queued.');
  d.toast('A new decision needs you.', 'warn');
  d.toast('Merge PR #509 for t-dz7j4: running…');
  d.toast('Task ID copied.');
  d.toast('Merge PR #509 for t-dz7j4: done — merged at 0554eed.', 'ok');
  assert.deepEqual(d.shown().map((t) => [t.cls, t.text]), [['toast ok', 'Merge PR #509 for t-dz7j4: done — merged at 0554eed.']]);
  d.advance(40);
  assert.equal(d.said(), 'Merge PR #509 for t-dz7j4: done — merged at 0554eed.');
  // The replaced toasts' timers went with them: this one leaves on its own
  // schedule, not on the first one's.
  d.advance(3000);
  assert.equal(d.shown().length, 1);
  d.advance(200);
  assert.deepEqual(d.shown(), []);

  d.toast('A new decision needs you.', 'warn');
  d.advance(3200);
  assert.equal(d.shown().length, 1, 'a warning outlasts a routine toast');
  d.advance(2800);
  assert.deepEqual(d.shown(), [], 'but it still times out');
  d.toast('');
  assert.deepEqual(d.shown(), []);
});

test('an error stays until it is dismissed, and nothing replaces it meanwhile', () => {
  const d = toastDesk();
  d.toast('Not acknowledged: the store refused the write after three retries.', 'err');
  d.advance(10 * 60 * 1000);
  assert.deepEqual(d.shown().map((t) => t.text), ['Not acknowledged: the store refused the write after three retries.']);
  assert.equal(d.alerted(), 'Not acknowledged: the store refused the write after three retries.', 'an error is announced assertively, not politely');

  // Routine news, a second error, and repeats of both, all while it is up.
  d.toast('Note added to t-dz7j4.', 'ok');
  d.toast('Merge: blocked — the pull request is closed.', 'err');
  d.toast('Merge: blocked — the pull request is closed.', 'err');
  d.toast('Not acknowledged: the store refused the write after three retries.', 'err');
  d.toast('2 new decisions need you.', 'warn');
  assert.deepEqual(d.shown().map((t) => t.text), ['Not acknowledged: the store refused the write after three retries.'],
    'a later success must not silently replace an undismissed error');

  d.shown()[0].x.fire('click');
  assert.deepEqual(d.shown().map((t) => t.text), ['Merge: blocked — the pull request is closed.'], 'the queued error is next, once');
  d.advance(10 * 60 * 1000);
  assert.equal(d.shown().length, 1);

  d.shown()[0].el.fire('click'); // a tap anywhere on it, not only the button
  assert.deepEqual(d.shown().map((t) => [t.cls, t.text]), [['toast warn', '2 new decisions need you.']],
    'then the newest of what the errors held back, and only the newest');
  d.advance(6000);
  assert.deepEqual(d.shown(), []);
});

test('an error takes the place of a routine toast without resurrecting it', () => {
  const d = toastDesk();
  d.toast('Verify with your passkey to merge…');
  d.toast('Merge refused: passkey cancelled; nothing changed', 'err');
  assert.deepEqual(d.shown().map((t) => t.cls), ['toast err']);
  d.shown()[0].x.fire('click');
  assert.deepEqual(d.shown(), [], 'the passkey prompt it interrupted is not still true');
});

test('toasts are dismissible, and they never take or strand the keyboard', () => {
  const d = toastDesk();
  d.toast('No pull request is linked to this task.', 'warn');
  assert.equal(d.document.activeElement, d.navList, 'appearing does not steal focus');
  assert.equal(d.shown()[0].x.attrs['aria-label'], 'Dismiss');
  assert.equal(d.shown()[0].x.tag, 'button', 'the way out is a real button, so the keyboard can reach it');

  // Selecting the text to copy it is not a dismissal; the button still is.
  d.box.selection = 'No pull request';
  d.shown()[0].el.fire('click');
  assert.equal(d.shown().length, 1);
  d.box.selection = '';

  // One the keyboard has reached does not time out from under it.
  d.shown()[0].x.focus();
  d.advance(60 * 1000);
  assert.equal(d.shown().length, 1);
  // Nor does a replacement strand focus on a box that is no longer there.
  d.toast('Task ID copied.');
  assert.equal(d.document.activeElement, d.shown()[0].x);
  d.shown()[0].x.fire('click');
  assert.deepEqual(d.shown(), []);
  assert.equal(d.document.activeElement, d.navList, 'dismissing from the keyboard lands back on the list');

  // A tap on the dismiss button focuses it in some browsers. That focus is
  // not the keyboard's, so what an error was holding back must not inherit
  // it and stay on screen for good.
  d.toast('Merge: blocked — the pull request is closed.', 'err');
  d.toast('A new decision needs you.', 'warn');
  const tapped = d.shown()[0].x;
  tapped.matches = () => false; // focused by a tap, so not :focus-visible
  tapped.focus();
  tapped.fire('click');
  assert.deepEqual(d.shown().map((t) => t.cls), ['toast warn']);
  assert.notEqual(d.document.activeElement, d.shown()[0].x);
  d.advance(6000);
  assert.deepEqual(d.shown(), [], 'the held warning still times out');

  // On a phone the list is behind another tab, so the pane being read
  // takes the keyboard back instead.
  d.navList.getClientRects = () => [];
  d.toast('Task ID copied.');
  d.shown()[0].x.focus();
  d.shown()[0].x.fire('click');
  assert.equal(d.document.activeElement, d.focusEl);
  d.navList.getClientRects = () => [{}];

  // The same courtesy for a pointer resting on one to read it.
  d.toast('This browser blocked notifications for the desk.', 'warn');
  d.shown()[0].el.fire('mouseenter');
  d.advance(60 * 1000);
  assert.equal(d.shown().length, 1);
  d.shown()[0].el.fire('mouseleave');
  d.advance(1000);
  assert.deepEqual(d.shown(), []);
});

test('clearing a decision announces what is left and shows nothing', () => {
  const d = toastDesk({ left: 21 });
  d.announceQueue('Recorded');
  d.advance(40);
  assert.equal(d.said(), 'Recorded. 21 decisions left.');
  assert.deepEqual(d.shown(), []);
  d.state.left = 1;
  d.announceQueue('Result acknowledged');
  d.advance(40);
  assert.equal(d.said(), 'Result acknowledged. 1 decision left.');
  d.state.left = 0;
  d.announceQueue('Recorded');
  d.advance(40);
  assert.equal(d.said(), 'Recorded. Nothing needs you.');
  assert.deepEqual(d.shown(), []);
});

test('the answer and acknowledge paths toast no success over the next card', () => {
  const between = (from, to) => {
    const start = source.indexOf(from);
    const end = source.indexOf(to, start);
    assert.ok(start >= 0 && end > start, `desk_app.js should contain ${from} … ${to}`);
    return source.slice(start, end);
  };
  // Acknowledging: the whole path, since busyWhile owns its failure.
  const ack = between('  const runAck =', '  // Only the signed decision routes');
  assert.ok(!ack.includes('toast('), 'acknowledging must not toast over the next decision');
  assert.ok(ack.includes("announceQueue('Result acknowledged')"));
  // Answering: from the confirmed outcome to the refresh. The server's
  // message is not even kept, because it is the task's record, not a toast.
  const answered = between('          await postDecision(form, submitter);', '        } catch (err) {');
  assert.ok(!answered.includes('toast('), 'answering must not toast over the next decision');
  assert.ok(answered.indexOf('markDone(action)') < answered.indexOf("announceQueue('Recorded')"),
    'the queue advances before anything says so');
  // A decision that failed is a different thing entirely: it stays in the
  // confirmation strip, with its reason and a Close button.
  const fail = between('    const fail = (message) => {', '    try {');
  assert.ok(fail.includes("status.className = 'strip-status err'") && fail.includes("'Close '"));
  assert.ok(!fail.includes('toast('));
});
