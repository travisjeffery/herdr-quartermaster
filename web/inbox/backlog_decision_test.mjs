import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(here, 'backlog_decision.js'), 'utf8');

class El {
  constructor(tag) {
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this.dataset = {};
    this.attrs = {};
    this.listeners = {};
    this._text = '';
    this.className = '';
    this.hidden = false;
    this.disabled = false;
  }
  get childNodes() { return this.children; }
  get textContent() { return this._text + this.children.map((c) => c.textContent).join(''); }
  set textContent(v) { this.children = []; this._text = String(v ?? ''); }
  append(...nodes) { nodes.forEach((n) => this.appendChild(n)); }
  appendChild(node) { node.parentNode = this; this.children.push(node); return node; }
  replaceChildren(...nodes) { this.children = []; this._text = ''; this.append(...nodes); }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  click() { (this.listeners.click || []).forEach((fn) => fn({ preventDefault() {}, target: this })); }
  focus() { this.focused = true; }
  querySelectorAll() { return []; }
  querySelector() { return null; }
}

const findAll = (root, pred, out = []) => {
  if (!root || typeof root !== 'object') return out;
  if (pred(root)) out.push(root);
  for (const child of root.children || []) findAll(child, pred, out);
  return out;
};

function load() {
  const document = {
    body: new El('body'),
    activeElement: null,
    createElement: (tag) => new El(tag),
    addEventListener() {},
    querySelectorAll: () => [],
  };
  const window = { document, location: new URL('https://desk.example/desk#activity'), fetch: async () => { throw new Error('unused'); } };
  document.defaultView = window;
  vm.runInNewContext(source, { window, document, URL, AbortController, CSS: { escape: (v) => v } });
  return window;
}

test('backlog queue shows one decision, choices, progress, and later navigation', () => {
  const window = load();
  const root = new El('div');
  const catchup = {
    actions: [
      {
        task: 't-first', title: 'First decision', kind: 'decide', class: 8,
        question: 'Ship it?', evidence: 'checks green', free_text_path: '/tap/free',
        choices: [
          { number: '1', label: 'Wait', path: '/tap/one' },
          { number: '2', label: 'Ship', path: '/tap/two', recommended: true },
        ],
      },
      {
        task: 't-second', title: 'Second decision', kind: 'plan', class: 7,
        question: 'Approve checked plan abc?', path: '/desk/plan/abc',
      },
    ],
  };
  window.qmBacklogDecision.renderQueue(root, catchup);
  assert.match(root.textContent, /1 of 2 in queue/);
  assert.match(root.textContent, /First decision/);
  assert.doesNotMatch(root.textContent, /Approve checked plan abc\?/);
  const links = findAll(root, (el) => el.tagName === 'A');
  assert.deepEqual(links.map((a) => a.href), ['/tap/one', '/tap/two', '/tap/free']);

  const later = findAll(root, (el) => el.tagName === 'BUTTON' && el.textContent === 'Later')[0];
  assert.ok(later);
  later.click();
  assert.match(root.textContent, /1 of 2 in queue/);
  assert.match(root.textContent, /Second decision/);
  assert.match(root.textContent, /Approve checked plan abc\?/);

  const firstInQueue = findAll(root, (el) => el.tagName === 'BUTTON' && el.dataset.catchupTask === 't-first')[0];
  assert.ok(firstInQueue);
  firstInQueue.click();
  assert.match(root.textContent, /2 of 2 in queue/);
  assert.match(root.textContent, /First decision/);
  assert.doesNotMatch(root.textContent, /Approve checked plan abc\?/);

  const previous = findAll(root, (el) => el.tagName === 'BUTTON' && el.textContent === 'Previous')[0];
  assert.ok(previous);
  previous.click();
  assert.match(root.textContent, /1 of 2 in queue/);
  assert.match(root.textContent, /Second decision/);
});

test('backlog card keeps worker details behind Full context and shows the recommendation once', () => {
  const window = load();
  const root = new El('div');
  window.qmBacklogDecision.renderQueue(root, {
    actions: [{
      task: 't-long', title: 'Cutover', kind: 'critical', class: 8,
      question: 'Delegate Step C?', details: 'Before ANY protected write: long worker gates…', evidence: 'infra#500 · approved',
      recommendation: 1, recommendation_label: 'Authorize',
      choices: [{ number: '1', label: 'Authorize', path: '/tap/a', recommended: true }, { number: '2', label: 'Hold', path: '/tap/b' }],
    }],
  });
  const card = findAll(root, (el) => el.className.includes('catchup-current'))[0];
  const visible = card.children.filter((el) => el.tagName !== 'DETAILS').map((el) => el.textContent).join('\n');
  assert.match(visible, /Delegate Step C\?/);
  assert.match(visible, /infra#500 · approved/);
  assert.doesNotMatch(visible, /long worker gates/);
  assert.doesNotMatch(visible, /Recommendation:/);
  const more = findAll(card, (el) => el.tagName === 'DETAILS' && el.className === 'catchup-more')[0];
  assert.ok(more, 'details are reachable on demand');
  assert.equal(more.attrs.open, undefined);
  assert.match(more.textContent, /Full context.*long worker gates/s);
});

test('backlog card keeps the recommendation line when no choice button carries it', () => {
  const window = load();
  const root = new El('div');
  window.qmBacklogDecision.renderQueue(root, {
    actions: [{ task: 't-cmd', title: 'Run it', kind: 'run', class: -1, question: 'Run the check?', command: 'make check', recommendation: 1, recommendation_label: 'Run' }],
  });
  assert.match(root.textContent, /Recommendation: 1 — Run/);
});

test('backlog queue carries ready PRs, delegation results and link-only items', async () => {
  const window = load();
  const calls = [];
  const acked = new Set();
  window.qmDeskTaskLinks = { taskHref: (id) => `/desk/tasks/${id}` };
  window.qmDeskQueueHooks = {
    merge: (bead, pr) => calls.push(['merge', bead, pr]),
    ack: async (id) => { calls.push(['ack', id]); acked.add(id); },
    acked: (id) => acked.has(id),
  };
  const root = new El('div');
  window.qmBacklogDecision.renderQueue(root, {
    actions: [
      { task: 't-ready', title: 'Add inbox', kind: 'merge', class: 4, question: 'PR #42 is ready to merge.', pr_number: 42, pr_url: 'https://github.com/o/r/pull/42' },
      { task: 't-dlg', title: 'Port tests', kind: 'result', class: -1, question: 'Delegation completed.', result_id: 'dlg-1' },
      { task: 't-legacy', title: 'Legacy ask', kind: 'question', class: -1, question: 'Which one?', answer: 'quartermaster board --queue' },
    ],
  });
  assert.match(root.textContent, /1 of 3 in queue/);
  const button = (label) => findAll(root, (el) => el.tagName === 'BUTTON' && el.textContent === label)[0];
  button('Ask Desk to merge / roll out').click();
  assert.deepEqual(calls, [['merge', 't-ready', 42]]);
  assert.ok(findAll(root, (el) => el.tagName === 'A' && el.href === 'https://github.com/o/r/pull/42').length);

  findAll(root, (el) => el.dataset.catchupTask === 't-dlg' && el.tagName === 'BUTTON')[0].click();
  const ack = button('Ack result');
  for (const fn of ack.listeners.click) await fn({});
  assert.deepEqual(calls.at(-1), ['ack', 'dlg-1']);
  assert.match(root.textContent, /of 2 in queue · 1 cleared this session/);

  findAll(root, (el) => el.dataset.catchupTask === 't-legacy' && el.tagName === 'BUTTON')[0].click();
  const open = findAll(root, (el) => el.tagName === 'A' && el.textContent === 'Open task')[0];
  assert.equal(open?.href, '/desk/tasks/t-legacy');
  assert.doesNotMatch(root.textContent, /quartermaster board --queue/);
});

test('backlog queue has an explicit caught-up state', () => {
  const window = load();
  const root = new El('div');
  window.qmBacklogDecision.renderQueue(root, { actions: [] });
  assert.match(root.textContent, /Backlog clear — nothing needs you/);
});

test('a picked answer confirms with one line of what it does, not the whole decision again', () => {
  const { qmBacklogDecision: b } = load();
  const question = {
    kind: 'question', task: 't-a', summary: 'Roll out the production index now?',
    text: 'QUESTION: Roll out the production index now?\nOPTIONS:\n1. Roll out now\n2. Wait for the soak',
    choice: 'text', choice_locked: false, free_text: true,
    options: [{ number: '1', label: 'Roll out now' }, { number: '2', label: 'Wait for the soak' }],
  };
  const c = b.confirmSummary(question, '2');
  assert.equal(c.title, 'Answer t-a?');
  assert.equal(c.effect, '2. Wait for the soak');
  assert.equal(c.context, 'Roll out the production index now?');
  assert.equal(c.button, 'Yes, answer 2');
  assert.equal(c.choice, '2');
  // No picked answer (or free text): the full chooser.
  assert.equal(b.confirmSummary(question, ''), null);
  assert.equal(b.confirmSummary(question, 'text'), null);
  assert.equal(b.confirmSummary(question, '9'), null);

  const locked = { ...question, choice: '1', choice_locked: true, summary: '' };
  assert.equal(b.confirmSummary(locked).effect, '1. Roll out now');
  assert.equal(b.confirmSummary(locked).context, 'QUESTION: Roll out the production index now?');

  const plan = { kind: 'plan', task: 't-b', target: '1fbe6b331209824457402f5d', summary: 'C8: deletes the old index', choice: 'approve', choice_locked: true, options: [{ number: 'approve', label: 'Approve plan 1fbe6b33 as human' }], text: 'Plan …\n1. pulumi up' };
  assert.deepEqual({ ...b.confirmSummary(plan) }, { choice: 'approve', title: 'Approve this plan?', effect: 'Runs plan 1fbe6b331209 for t-b.', context: 'C8: deletes the old index', button: 'Approve' });

  const dismiss = { kind: 'proposal', action: 'dismiss', choice: 'dismiss', choice_locked: true, summary: 'Allow cf zones get', options: [{ number: 'dismiss', label: 'Dismiss proposal' }] };
  assert.equal(b.confirmSummary(dismiss).title, 'Dismiss this proposal?');
  assert.equal(b.confirmSummary(dismiss).button, 'Dismiss');

  const prompt = { kind: 'prompt', task: 't-c', choice: '1', choice_locked: true, text: 'Allow bash: rm build/\n1. Yes\n2. No', options: [{ number: '1', label: 'Yes' }, { number: '2', label: 'No' }] };
  assert.equal(b.confirmSummary(prompt).effect, '1. Yes');
  assert.equal(b.confirmSummary(prompt).button, 'Yes, reply 1');
  assert.equal(b.confirmSummary(prompt).context, 'Allow bash: rm build/');
});
