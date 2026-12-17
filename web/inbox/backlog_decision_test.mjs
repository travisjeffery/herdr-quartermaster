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

test('backlog queue has an explicit caught-up state', () => {
  const window = load();
  const root = new El('div');
  window.qmBacklogDecision.renderQueue(root, { actions: [] });
  assert.match(root.textContent, /Backlog clear — nothing needs you/);
});
