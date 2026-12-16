import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(__dirname, 'activity_sessions.js'), 'utf8');
const html = fs.readFileSync(path.join(__dirname, 'goal_activity.html'), 'utf8');

// A minimal DOM: enough for createElement, textContent, dataset, append,
// replaceChildren and class-selector queries.
class El {
  constructor(tag, doc) {
    this.tagName = tag.toUpperCase();
    this.ownerDocument = doc;
    this.children = [];
    this.dataset = {};
    this.className = '';
    this.hidden = false;
    this._text = '';
  }
  get textContent() {
    return this._text + this.children.map(c => c.textContent).join('');
  }
  set textContent(v) {
    this._text = String(v);
    this.children = [];
  }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this._text = ''; this.children = [...nodes]; }
  querySelectorAll(sel) {
    const cls = sel.replace(/^\./, '');
    const out = [];
    const walk = n => {
      for (const c of n.children) {
        if (c.className.split(' ').includes(cls)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
}

const makeRoot = () => {
  const doc = { createElement: tag => new El(tag, doc) };
  const root = new El('section', doc);
  root.hidden = true;
  root.dataset.src = '/desk/activity/sessions';
  root.dataset.stream = '/desk/activity/sessions/stream';
  const head = new El('div', doc);
  const live = new El('span', doc);
  live.className = 'ga-sessions-live';
  head.append(live);
  const list = new El('ul', doc);
  list.className = 'ga-sessions-list';
  const empty = new El('p', doc);
  empty.className = 'empty';
  empty.textContent = 'No harness sessions reported in the last 24 hours.';
  root.append(head, list, empty);
  return { root, list, empty, live };
};

const load = () => {
  const host = {};
  const prevWindow = globalThis.window;
  const prevDocument = globalThis.document;
  globalThis.window = host;
  globalThis.document = { getElementById: () => null };
  try {
    vm.runInThisContext(source, { filename: 'activity_sessions.js' });
    return host.qmActivitySessions;
  } finally {
    if (prevWindow === undefined) delete globalThis.window; else globalThis.window = prevWindow;
    if (prevDocument === undefined) delete globalThis.document; else globalThis.document = prevDocument;
  }
};

const api = load();

const snapshot = {
  generated_at: '2026-12-16T12:00:00Z',
  live: true,
  sessions: [
    { session_id: 's-wait', harness: 'claude', task: 'task-1', pane: 'w1:p1', state: 'waiting_on_user', last_tool: 'Bash', summary: 'Claude needs your permission to use Bash', age_seconds: 75 },
    { session_id: 's-work', harness: 'codex', task: '', pane: '', state: 'working', tool: 'Edit', last_tool: 'Edit', summary: '<img src=x onerror=alert(1)>', age_seconds: 4 },
  ],
};

test('the Activity head template carries the read-only Sessions panel', () => {
  assert.match(html, /id="ga-sessions"/);
  assert.match(html, /data-src="\/desk\/activity\/sessions"/);
  assert.match(html, /data-stream="\/desk\/activity\/sessions\/stream"/);
  assert.doesNotMatch(html.match(/<section id="ga-sessions"[\s\S]*?<\/section>/)[0], /<form|<button/);
});

test('formatAge and ageOf', () => {
  assert.equal(api.formatAge(0), '0s');
  assert.equal(api.formatAge(59), '59s');
  assert.equal(api.formatAge(61), '1m');
  assert.equal(api.formatAge(7200), '2h');
  assert.equal(api.formatAge(3 * 86400), '3d');
  assert.equal(api.formatAge(-5), '0s');
  assert.equal(api.ageOf({ age_seconds: 10 }, 1000, 6000), 15);
});

test('render shows state, task, pane, tool and age as text', () => {
  const { root, list, empty } = makeRoot();
  const n = api.render(root, snapshot, 0, 0);
  assert.equal(n, 2);
  assert.equal(root.hidden, false);
  assert.equal(empty.hidden, true);
  const [wait, work] = list.children;
  assert.equal(wait.dataset.state, 'waiting_on_user');
  assert.match(wait.textContent, /Waiting on you/);
  assert.match(wait.textContent, /task-1/);
  assert.match(wait.textContent, /claude · w1:p1/);
  assert.match(wait.textContent, /Last Bash — Claude needs your permission/);
  assert.match(wait.textContent, /1m/);
  assert.match(work.textContent, /Working/);
  assert.match(work.textContent, /No task/);
  assert.match(work.textContent, /Running Edit/);
  // Untrusted text stays text: no element is ever built from it.
  const tags = [];
  const walk = n => { for (const c of n.children) { tags.push(c.tagName); walk(c); } };
  walk(work);
  assert.ok(!tags.includes('IMG'));
});

test('render shows the empty state and errors', () => {
  const { root, list, empty } = makeRoot();
  api.render(root, { sessions: [] });
  assert.equal(list.children.length, 0);
  assert.equal(empty.hidden, false);
  api.render(root, { sessions: [], error: 'activity feed unavailable' });
  assert.equal(empty.textContent, 'activity feed unavailable');
  api.render(root, { sessions: [] });
  assert.equal(empty.textContent, 'No harness sessions reported in the last 24 hours.');
});

test('updateAges only rewrites the age text', () => {
  const { root, list } = makeRoot();
  api.render(root, snapshot, 0, 0);
  const row = list.children[0];
  api.updateAges(root, snapshot, 0, 60_000);
  assert.equal(list.children[0], row);
  assert.equal(row.querySelector('.ga-session-age').textContent, '2m');
});

const fakeTimers = () => {
  const timers = [];
  return {
    timers,
    setInterval: (fn, ms) => { timers.push({ fn, ms }); return timers.length; },
    clearInterval: id => { timers[id - 1].cleared = true; },
  };
};

class FakeEventSource {
  static last = null;
  constructor(url, opts) {
    this.url = url;
    this.opts = opts;
    this.listeners = {};
    this.closed = false;
    FakeEventSource.last = this;
  }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  emit(type, data) { for (const fn of this.listeners[type] || []) fn({ data }); }
  close() { this.closed = true; }
}

test('start loads the snapshot, then follows the stream', async () => {
  const { root, list, live } = makeRoot();
  const calls = [];
  const fetch = async (url, opts) => {
    calls.push({ url, opts });
    return { ok: true, json: async () => snapshot };
  };
  const t = fakeTimers();
  const ctl = api.start(root, { fetch, EventSource: FakeEventSource, ...t, now: () => 0 });
  await ctl.ready;
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, '/desk/activity/sessions');
  assert.equal(calls[0].opts.credentials, 'same-origin');
  assert.equal(calls[0].opts.method, undefined); // read-only GET
  assert.equal(list.children.length, 2);
  const es = FakeEventSource.last;
  assert.equal(es.url, '/desk/activity/sessions/stream');
  es.emit('sessions', JSON.stringify({ sessions: [{ session_id: 's3', harness: 'claude', state: 'idle', age_seconds: 1 }] }));
  assert.equal(list.children.length, 1);
  assert.equal(list.children[0].dataset.state, 'idle');
  assert.equal(live.dataset.live, 'live');
  es.emit('sessions', '{torn');
  assert.equal(list.children.length, 1);
  ctl.stop();
  assert.equal(es.closed, true);
});

test('start falls back to polling when the stream keeps failing', async () => {
  const { root, live } = makeRoot();
  let fetches = 0;
  const fetch = async () => { fetches += 1; return { ok: true, json: async () => snapshot }; };
  const t = fakeTimers();
  const ctl = api.start(root, { fetch, EventSource: FakeEventSource, ...t, now: () => 0 });
  await ctl.ready;
  const es = FakeEventSource.last;
  for (let i = 0; i < 3; i++) es.emit('error');
  assert.equal(es.closed, true);
  assert.equal(live.dataset.live, 'polling');
  const poll = t.timers.find(x => x.ms === 15000);
  assert.ok(poll, 'a 15s poll is scheduled');
  await poll.fn();
  assert.equal(fetches, 2);
  ctl.stop();
});

test('start polls without EventSource and survives a failed fetch', async () => {
  const { root, list } = makeRoot();
  const fetch = async () => ({ ok: false, status: 503 });
  const t = fakeTimers();
  const ctl = api.start(root, { fetch, EventSource: null, ...t, now: () => 0 });
  await ctl.ready;
  assert.equal(list.children.length, 0);
  assert.equal(root.hidden, true);
  assert.ok(t.timers.some(x => x.ms === 15000));
  ctl.stop();
});

test('rows with a task get an Open button that posts to the open endpoint', async () => {
  const { root, list } = makeRoot();
  root.dataset.open = '/desk/activity/sessions/open';
  const calls = [];
  const fetch = async (url, opts) => {
    calls.push({ url, opts });
    if (opts?.method === 'POST') return { ok: true, status: 200, json: async () => ({ task: 'task-1', message: 'resumed task-1' }) };
    return { ok: true, json: async () => snapshot };
  };
  const t = fakeTimers();
  const ctl = api.start(root, { fetch, EventSource: null, ...t, now: () => 0 });
  await ctl.ready;
  const buttons = root.querySelectorAll('.ga-session-open');
  assert.equal(buttons.length, 1, 'only the row with a task gets a button');
  assert.equal(buttons[0].dataset.task, 'task-1');
  const result = await buttons[0].onclick();
  assert.deepEqual(result, { ok: true, message: 'resumed task-1' });
  const post = calls.find(c => c.opts?.method === 'POST');
  assert.equal(post.url, '/desk/activity/sessions/open');
  assert.equal(post.opts.headers['X-Quartermaster-Desk'], '1');
  assert.equal(post.opts.headers['Content-Type'], 'application/json');
  assert.deepEqual(JSON.parse(post.opts.body), { task: 'task-1' });
  assert.equal(buttons[0].dataset.result, 'ok');
  assert.equal(list.children.length, 2);
  ctl.stop();
});

test('openSession reports refusals and network failures', async () => {
  const refused = await api.openSession(async () => ({ ok: false, status: 409, json: async () => ({ error: 'task-9 has no session to open on this host' }) }), '/o', 'task-9');
  assert.deepEqual(refused, { ok: false, message: 'task-9 has no session to open on this host' });
  const down = await api.openSession(async () => { throw new Error('offline'); }, '/o', 'task-9');
  assert.deepEqual(down, { ok: false, message: 'Could not reach the desk' });
});

test('without data-open, rows have no buttons', () => {
  const { root } = makeRoot();
  api.render(root, snapshot, 0, 0);
  assert.equal(root.querySelectorAll('.ga-session-open').length, 0);
});
