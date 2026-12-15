import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const markdownSource = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');
const keybindsSource = fs.readFileSync(path.join(__dirname, 'keybinds.js'), 'utf8');
const filtersSource = fs.readFileSync(path.join(__dirname, 'filters.js'), 'utf8');
const autonomyMenuSource = fs.readFileSync(path.join(__dirname, 'autonomy_menu.js'), 'utf8');
const triageActionsSource = fs.readFileSync(path.join(__dirname, 'triage_actions.js'), 'utf8');
const deskSource = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

class MockText {
  constructor(text) {
    this.nodeType = 3;
    this.tagName = '#TEXT';
    this.textContent = String(text);
    this.children = [];
    this.parentNode = null;
  }
}

class MockClassList {
  constructor(el) {
    this.el = el;
    this.set = new Set();
  }
  add(...cs) {
    for (const c of cs) this.set.add(c);
    this.el._className = [...this.set].join(' ');
  }
  remove(...cs) {
    for (const c of cs) this.set.delete(c);
    this.el._className = [...this.set].join(' ');
  }
  toggle(c, force) {
    if (force === undefined) {
      if (this.set.has(c)) this.set.delete(c);
      else this.set.add(c);
    } else if (force) {
      this.set.add(c);
    } else {
      this.set.delete(c);
    }
    this.el._className = [...this.set].join(' ');
  }
  contains(c) {
    return this.set.has(c);
  }
}

class MockFragment {
  constructor() {
    this.nodeType = 11;
    this.tagName = '#FRAGMENT';
    this.children = [];
  }
  appendChild(child) {
    if (!child) return child;
    if (child.nodeType === 11) {
      for (const c of [...child.children]) this.appendChild(c);
      child.children = [];
      return child;
    }
    if (child.parentNode && typeof child.parentNode.removeChild === 'function') {
      child.parentNode.removeChild(child);
    }
    this.children.push(child);
    return child;
  }
  get childNodes() {
    return this.children;
  }
}

class MockEl {
  constructor(tag, id = '', className = '', docRef = null) {
    this.nodeType = 1;
    this.tagName = String(tag).toUpperCase();
    this.id = id;
    this.attrs = Object.create(null);
    this.children = [];
    this.parentNode = null;
    this.listeners = Object.create(null);
    this.style = {};
    this._className = '';
    this.classList = new MockClassList(this);
    if (className) this.className = className;
    this._text = '';
    this.value = '';
    this.selectionStart = 0;
    this.selectionEnd = 0;
    this.disabled = false;
    this.checked = false;
    this.open = false;
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
    this._doc = docRef;
  }
  set className(v) {
    this._className = String(v || '');
    this.classList.set = new Set(this._className.split(/\s+/).filter(Boolean));
  }
  get className() {
    return this._className;
  }
  get textContent() {
    if (this.children.length > 0) return this.children.map((c) => c.textContent).join('');
    return this._text;
  }
  set textContent(v) {
    this.children = [];
    this._text = String(v ?? '');
  }
  get childNodes() {
    return this.children;
  }
  get firstChild() {
    return this.children[0] || null;
  }
  get lastChild() {
    return this.children[this.children.length - 1] || null;
  }
  appendChild(child) {
    if (!child) return child;
    if (child.nodeType === 11) {
      for (const c of [...child.children]) this.appendChild(c);
      child.children = [];
      return child;
    }
    if (child.parentNode && typeof child.parentNode.removeChild === 'function') {
      child.parentNode.removeChild(child);
    }
    child.parentNode = this;
    this.children.push(child);
    return child;
  }
  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx >= 0) {
      this.children.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  setAttribute(k, v) {
    const key = String(k);
    const val = String(v);
    this.attrs[key] = val;
    if (key === 'id') this.id = val;
    if (key === 'class') this.className = val;
  }
  getAttribute(k) {
    const key = String(k);
    if (key === 'id' && this.id) return this.id;
    if (key === 'class') return this.className || null;
    return Object.prototype.hasOwnProperty.call(this.attrs, key) ? this.attrs[key] : null;
  }
  removeAttribute(k) {
    delete this.attrs[String(k)];
  }
  addEventListener(type, fn) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(fn);
  }
  removeEventListener(type, fn) {
    if (!this.listeners[type]) return;
    this.listeners[type] = this.listeners[type].filter((f) => f !== fn);
  }
  dispatch(type, extra = {}) {
    const ev = {
      type,
      target: this,
      currentTarget: this,
      defaultPrevented: false,
      preventDefault() {
        this.defaultPrevented = true;
      },
      stopPropagation() {},
      ...extra,
    };
    for (const fn of [...(this.listeners[type] || [])]) {
      fn(ev);
    }
    return ev;
  }
  click() {
    this.dispatch('click');
  }
  focus() {
    if (this._doc) this._doc.activeElement = this;
  }
  setSelectionRange(start, end) {
    this.selectionStart = start;
    this.selectionEnd = end;
  }
  getBoundingClientRect() {
    return { top: 40, left: 40, right: 120, bottom: 70, width: 80, height: 30 };
  }
  contains(node) {
    let cur = node;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
}

class MockDocument {
  constructor() {
    this.body = new MockEl('body', '', '', this);
    this.activeElement = null;
    this.listeners = Object.create(null);
  }
  createElement(tag) {
    return new MockEl(tag, '', '', this);
  }
  createTextNode(text) {
    return new MockText(text);
  }
  createDocumentFragment() {
    return new MockFragment();
  }
  getElementById(id) {
    const stack = [this.body];
    while (stack.length > 0) {
      const node = stack.pop();
      if (node.id === id) return node;
      for (let i = node.children.length - 1; i >= 0; i -= 1) {
        if (node.children[i].nodeType === 1) stack.push(node.children[i]);
      }
    }
    return null;
  }
  querySelectorAll(selector) {
    const out = [];
    const attrMatch = /^\[([a-zA-Z0-9_-]+)\]$/.exec(selector.trim());
    const walk = (node) => {
      if (node.nodeType === 1) {
        if (attrMatch && node.getAttribute(attrMatch[1]) !== null) out.push(node);
      }
      for (const c of node.children || []) walk(c);
    };
    walk(this.body);
    return out;
  }
  addEventListener(type, fn) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(fn);
  }
  removeEventListener(type, fn) {
    if (!this.listeners[type]) return;
    this.listeners[type] = this.listeners[type].filter((f) => f !== fn);
  }
}

class MockStorage {
  constructor() {
    this.map = new Map();
  }
  getItem(k) {
    return this.map.has(String(k)) ? this.map.get(String(k)) : null;
  }
  setItem(k, v) {
    this.map.set(String(k), String(v));
  }
  removeItem(k) {
    this.map.delete(String(k));
  }
}

const findByAttr = (root, attr, expected) => {
  const out = [];
  const walk = (node) => {
    if (node.nodeType === 1) {
      const val = node.getAttribute(attr);
      if (val !== null && (expected === undefined || val === expected)) out.push(node);
    }
    for (const c of node.children || []) walk(c);
  };
  walk(root);
  return out;
};

const createWindowedDeskEnv = (fetchHandler, beforeBoot = null) => {
  const doc = new MockDocument();
  const mk = (tag, id = '', cls = '') => {
    const n = doc.createElement(tag);
    if (id) n.id = id;
    if (cls) n.className = cls;
    return n;
  };
  const header = mk('header', 'qm-header');
  const shell = mk('main', 'qm-shell');
  shell.setAttribute('data-default-tab', 'desk');
  shell.setAttribute('data-active-tab', 'desk');
  shell.setAttribute('data-layout', 'split');
  doc.body.appendChild(header);
  doc.body.appendChild(shell);

  const reconnectBtn = mk('button', 'desk-reconnect-btn');
  const panel = mk('div', 'desk-panel');
  panel.appendChild(reconnectBtn);
  panel.appendChild(mk('span', 'desk-status-tag'));
  panel.appendChild(mk('span', 'desk-session-tag'));
  panel.appendChild(mk('div', 'desk-banners'));
  panel.appendChild(mk('div', 'desk-timeline', 'desk-timeline'));
  panel.appendChild(mk('button', 'desk-jump-latest', 'btn btn-sm hidden'));
  const form = mk('form', 'desk-composer', 'desk-composer');
  form.appendChild(mk('textarea', 'desk-input', 'composer-input'));
  form.appendChild(mk('button', 'desk-send-btn', 'btn btn-primary composer-send'));
  form.appendChild(mk('span', 'desk-composer-status'));
  form.appendChild(mk('span', 'desk-draft-meta'));
  panel.appendChild(form);
  shell.appendChild(panel);

  for (const [pillId, cntId] of [
    ['qm-in-progress-pill', 'qm-in-progress-count'],
    ['qm-stale-pill', 'qm-stale-count'],
    ['qm-fleet-pill', 'qm-fleet-count'],
    ['qm-delegations-pill', 'qm-delegations-count'],
  ]) {
    const p = mk('a', pillId, 'pill');
    p.appendChild(mk('span', cntId, 'n'));
    header.appendChild(p);
  }
  header.appendChild(mk('span', 'qm-mobile-fleet-badge', 'tab-badge'));

  const addSection = (secId, listId, headCountId, filterId) => {
    const sec = mk('section', secId);
    if (headCountId) sec.appendChild(mk('span', headCountId));
    if (filterId) {
      const fh = mk('div', filterId, 'sec-filter-host');
      fh.setAttribute('data-filter-section', secId);
      sec.appendChild(fh);
    }
    sec.appendChild(mk('div', listId));
    shell.appendChild(sec);
    return sec;
  };
  addSection('questions', 'questions-list', '', 'questions-filter');
  const dlgSec = addSection('delegations', 'delegations-list', 'delegations-head-count', 'delegations-filter');
  const dlgPending = mk('div', 'delegations-pending', 'delegations-pending hidden');
  dlgSec.children.unshift(dlgPending);
  dlgPending.parentNode = dlgSec;
  addSection('in-progress', 'in-progress-list', 'in-progress-head-count', 'in-progress-filter');
  addSection('stale-triage', 'stale-triage-list', 'stale-triage-head-count', '');
  addSection('fleet', 'fleet-list', 'fleet-head-count', 'fleet-filter');
  shell.appendChild(mk('div', 'delegations-summary'));
  shell.appendChild(mk('div', 'fleet-summary'));

  const pendingTimers = new Map();
  let nextTimerId = 1;
  const win = {
    document: doc,
    localStorage: new MockStorage(),
    sessionStorage: new MockStorage(),
    location: { hash: '', search: '', reload: () => {} },
    addEventListener: () => {},
    removeEventListener: () => {},
    fetch: fetchHandler,
    setTimeout: (fn, delay = 0) => {
      const id = nextTimerId++;
      pendingTimers.set(id, { fn, delay: Number(delay) || 0 });
      return id;
    },
    clearTimeout: (id) => pendingTimers.delete(id),
    setInterval: () => 0,
    clearInterval: () => {},
    requestAnimationFrame: (cb) => {
      queueMicrotask(() => cb(Date.now()));
      return 1;
    },
    cancelAnimationFrame: () => {},
    AbortController,
    Headers,
    URL,
    TextEncoder,
    TextDecoder,
    console,
  };
  win.window = win;

  if (typeof beforeBoot === 'function') {
    beforeBoot({ doc, shell, header, mk });
  }

  const ctx = vm.createContext(win);
  vm.runInContext(markdownSource, ctx, { filename: 'markdown.js' });
  vm.runInContext(keybindsSource, ctx, { filename: 'keybinds.js' });
  vm.runInContext(filtersSource, ctx, { filename: 'filters.js' });
  vm.runInContext(autonomyMenuSource, ctx, { filename: 'autonomy_menu.js' });
  vm.runInContext(triageActionsSource, ctx, { filename: 'triage_actions.js' });
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  const drain = async () => {
    for (let round = 0; round < 6; round += 1) {
      await new Promise((r) => setImmediate(r));
      for (const [id, entry] of [...pendingTimers.entries()]) {
        if (entry.delay <= 500) {
          pendingTimers.delete(id);
          entry.fn();
        }
      }
      await new Promise((r) => setImmediate(r));
    }
  };

  return { doc, win, shell, reconnectBtn, drain };
};

const makeInProgressList = (count) => {
  const items = [];
  for (let i = 1; i <= count; i += 1) {
    const id = `work-${String(i).padStart(4, '0')}`;
    const repo = i % 2 === 0 ? 'api' : 'web';
    items.push({
      bead: id,
      title: `Task ${id} in ${repo}`,
      priority: (i % 3) + 1,
      status: 'in_progress',
      stage: i % 4 === 0 ? 'review' : 'coding',
      repo,
      agent_kind: 'pi',
      agent_status: 'working',
      worker_summary: `Running checks for ${id}`,
      recent_notes: [`Latest note for ${id}`],
      level: 'L4',
      autonomy: {
        effective_level: 4,
        global_level: 4,
        mark: 'L4',
        status: 'in_progress',
        repo,
      },
    });
  }
  return items;
};

const makeStaleList = (count) => {
  const items = [];
  for (let i = 1; i <= count; i += 1) {
    const id = `stale-${String(i).padStart(4, '0')}`;
    items.push({
      bead: id,
      title: `Stale item ${id}`,
      priority: 3,
      status: 'open',
      signal: i % 2 === 0 ? 'close?' : 'prioritize',
      reason: i % 2 === 0 ? 'PR merged' : 'No activity in 14d',
      age: '14d',
    });
  }
  return items;
};

test('bounded initial windowing renders 40 cards, preserves full counts, expands incrementally, and filters deep items', async () => {
  const ipItems = makeInProgressList(95);
  const staleItems = makeStaleList(95);
  const payload = JSON.stringify({
    version: 1,
    viewer: { as: 'operator', device: 'phone', self_host: false },
    in_progress: ipItems,
    stale_triage: staleItems,
    fleet: [],
    delegations: [],
    handoff_results: [],
    fleet_counts: { in_progress: 95, stale_triage: 95, total_threads: 0 },
  });

  const env = createWindowedDeskEnv(async (url) => {
    const u = String(url);
    if (u.startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json' }),
        text: async () =>
          JSON.stringify({
            snapshot: {
              stream_id: 's1',
              last_seq: 1,
              cursor: 's1:1',
              status: { alive: false, phase: 'none' },
              events: [],
              inputs: [],
              uncertain_inputs: [],
              handoff_refs: [],
              handoff_overflow: 1,
            },
          }),
      };
    }
    if (u === '/desk.json') {
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json', etag: '"v1"' }),
        text: async () => payload,
      };
    }
    return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
  });

  await env.drain();

  // Exact full counts preserved while initial DOM render is bounded to 40 cards.
  assert.equal(env.doc.getElementById('in-progress-head-count').textContent, '95');
  assert.equal(env.doc.getElementById('qm-in-progress-count').textContent, '95');
  assert.equal(env.doc.getElementById('stale-triage-head-count').textContent, '95');

  const ipList = env.doc.getElementById('in-progress-list');
  const staleList = env.doc.getElementById('stale-triage-list');
  assert.equal(findByAttr(ipList, 'data-vis-bead').length, 40);
  assert.equal(findByAttr(staleList, 'data-triage-bead').length, 40);

  // Deep item beyond initial 40 is instantly found via search against the full backing array.
  const searchInput = findByAttr(env.doc.getElementById('in-progress'), 'data-filter-search', 'in-progress')[0];
  searchInput.value = 'work-0092';
  searchInput.dispatch('input');
  await env.drain();
  const deepMatches = findByAttr(ipList, 'data-vis-bead', 'work-0092');
  assert.equal(deepMatches.length, 1);
  const filterCount = findByAttr(env.doc.getElementById('in-progress'), 'data-filter-count', 'in-progress')[0];
  assert.equal(filterCount.textContent, 'Showing 1 of 95');

  // Clearing filter restores the bounded 40-item window.
  const clearBtn = findByAttr(env.doc.getElementById('in-progress'), 'data-filter-clear', 'in-progress')[0];
  clearBtn.click();
  await env.drain();
  assert.equal(findByAttr(ipList, 'data-vis-bead').length, 40);

  // Clicking "Show more" expands incrementally: 40 -> 80 -> 95 (and removes footer once complete).
  let expandBtn = findByAttr(ipList, 'data-window-expand', 'in-progress')[0];
  assert.ok(expandBtn, 'expected Show more button on in-progress');
  expandBtn.click();
  assert.equal(findByAttr(ipList, 'data-vis-bead').length, 80);

  expandBtn = findByAttr(ipList, 'data-window-expand', 'in-progress')[0];
  assert.ok(expandBtn, 'expected Show more button after first expansion');
  expandBtn.click();
  assert.equal(findByAttr(ipList, 'data-vis-bead').length, 95);
  assert.equal(findByAttr(ipList, 'data-window-expand', 'in-progress').length, 0);
});

test('lazy row details populate on first expand and survive live refresh', async () => {
  let version = 1;
  const makeBody = () =>
    JSON.stringify({
      version: 1,
      viewer: { as: 'operator', device: 'phone', self_host: false },
      in_progress: [
        {
          bead: 'work-0001',
          title: `Task refresh #${version}`,
          priority: 1,
          status: 'in_progress',
          stage: 'coding',
          worker_summary: `Active summary #${version}`,
          recent_notes: [`Note rev ${version}`],
        },
      ],
      stale_triage: [],
      fleet: [],
      delegations: [],
      handoff_results: [],
      fleet_counts: { in_progress: 1 },
    });

  const env = createWindowedDeskEnv(async (url) => {
    const u = String(url);
    if (u.startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json' }),
        text: async () =>
          JSON.stringify({
            snapshot: {
              stream_id: 's1',
              last_seq: version,
              cursor: `s1:${version}`,
              status: { alive: false, phase: 'none' },
              events: [],
              inputs: [],
              uncertain_inputs: [],
              handoff_refs: [],
              handoff_overflow: 1,
            },
          }),
      };
    }
    if (u === '/desk.json') {
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json', etag: `"v${version}"` }),
        text: async () => makeBody(),
      };
    }
    return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
  });

  await env.drain();
  const ipList = env.doc.getElementById('in-progress-list');
  const detailsBefore = findByAttr(ipList, 'data-row-details', '1')[0];
  assert.ok(detailsBefore, 'row-details shell missing');
  assert.equal(detailsBefore.classList.contains('hidden'), true);
  assert.equal(detailsBefore.children.length, 0, 'collapsed row details should stay empty until first expand');

  // Expand row -> details populated lazily.
  const expandBtn = findByAttr(ipList, 'data-expand-bead', 'work-0001').find((n) => n.tagName === 'BUTTON');
  assert.ok(expandBtn);
  expandBtn.click();
  assert.equal(detailsBefore.classList.contains('hidden'), false);
  assert.ok(detailsBefore.textContent.includes('Active summary #1'));
  assert.ok(detailsBefore.textContent.includes('Note rev 1'));

  // Live refresh with updated payload preserves expanded state and populates updated details immediately.
  version = 2;
  env.reconnectBtn.click();
  await env.drain();
  const detailsAfter = findByAttr(ipList, 'data-row-details', '1')[0];
  assert.equal(detailsAfter.classList.contains('hidden'), false);
  assert.ok(detailsAfter.textContent.includes('Active summary #2'));
  assert.ok(detailsAfter.textContent.includes('Note rev 2'));
});

test('ETag 304 skips DOM rebuilds on reconnect and inline Close updates windowed stale counts cleanly', async () => {
  let staleItems = makeStaleList(60);
  let etag = '"stale-v1"';
  const deskRequests = [];
  let closedPosted = false;

  const env = createWindowedDeskEnv(async (url, init = {}) => {
    const u = String(url);
    if (u.startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json' }),
        text: async () =>
          JSON.stringify({
            snapshot: {
              stream_id: 's1',
              last_seq: 1,
              cursor: 's1:1',
              status: { alive: false, phase: 'none' },
              events: [],
              inputs: [],
              uncertain_inputs: [],
              handoff_refs: [],
              handoff_overflow: 1,
            },
          }),
      };
    }
    if (u === '/desk/close') {
      closedPosted = true;
      staleItems = staleItems.filter((it) => it.bead !== 'stale-0001');
      etag = '"stale-v2"';
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json' }),
        text: async () => JSON.stringify({ ok: true, bead: 'stale-0001', status: 'closed', message: 'Closed stale-0001' }),
      };
    }
    if (u === '/desk.json') {
      const hdrs = init?.headers || {};
      const inm = hdrs['If-None-Match'] || hdrs['if-none-match'] || '';
      deskRequests.push({ inm });
      if (inm && inm === etag) {
        return {
          status: 304,
          ok: false,
          headers: new Headers({ etag }),
          text: async () => '',
        };
      }
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json', etag }),
        text: async () =>
          JSON.stringify({
            version: 1,
            viewer: { as: 'operator', device: 'phone', self_host: false },
            in_progress: [],
            stale_triage: staleItems,
            fleet: [],
            delegations: [],
            handoff_results: [],
            fleet_counts: { stale_triage: staleItems.length },
          }),
      };
    }
    return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
  });

  await env.drain();
  const staleList = env.doc.getElementById('stale-triage-list');
  const firstCardBefore = findByAttr(staleList, 'data-triage-bead', 'stale-0001')[0];
  assert.ok(firstCardBefore);

  // Reconnect sends If-None-Match, receives 304, and preserves exact existing DOM node without rebuild.
  env.reconnectBtn.click();
  await env.drain();
  assert.equal(deskRequests.length, 2);
  assert.equal(deskRequests[1].inm, '"stale-v1"');
  const firstCardAfter304 = findByAttr(staleList, 'data-triage-bead', 'stale-0001')[0];
  assert.strictEqual(firstCardAfter304, firstCardBefore, '304 refresh must skip DOM rebuild');

  // Open inline Close on stale-0001 and confirm close: full windowed count drops 60 -> 59
  // and post-close refresh clears client ETag cache (no stale If-None-Match sent).
  const closeBtn = findByAttr(firstCardAfter304, 'data-close-bead', 'stale-0001')[0];
  assert.ok(closeBtn);
  closeBtn.click();
  const reasonInput = findByAttr(staleList, 'data-close-reason-input', '1')[0];
  assert.ok(reasonInput);
  reasonInput.value = 'Done in prior PR';
  reasonInput.dispatch('input');
  const confirmBtn = findByAttr(staleList, 'data-close-confirm', 'stale-0001')[0];
  assert.ok(confirmBtn);
  confirmBtn.click();
  await env.drain();

  assert.equal(closedPosted, true);
  assert.equal(env.doc.getElementById('stale-triage-head-count').textContent, '59');
  assert.equal(env.doc.getElementById('qm-stale-count').textContent, '59');
  assert.equal(findByAttr(staleList, 'data-triage-bead', 'stale-0001').length, 0);
  // Post-close /desk.json refresh must have bypassed old ETag.
  const lastReq = deskRequests[deskRequests.length - 1];
  assert.equal(lastReq.inm, '');
});

test('windowed stale-triage refresh preserves open inline Close popover, reason draft, focus, and selection', async () => {
  let rev = 1;
  const makeStale = () => {
    const list = makeStaleList(60);
    list[0].title = `Stale rev #${rev}`;
    return list;
  };
  const env = createWindowedDeskEnv(async (url) => {
    const u = String(url);
    if (u.startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json' }),
        text: async () =>
          JSON.stringify({
            snapshot: {
              stream_id: 's1',
              last_seq: rev,
              cursor: `s1:${rev}`,
              status: { alive: false, phase: 'none' },
              events: [],
              inputs: [],
              uncertain_inputs: [],
              handoff_refs: [],
              handoff_overflow: 1,
            },
          }),
      };
    }
    if (u === '/desk.json') {
      return {
        status: 200,
        ok: true,
        headers: new Headers({ 'content-type': 'application/json', etag: `"rev-${rev}"` }),
        text: async () =>
          JSON.stringify({
            version: 1,
            viewer: { as: 'operator', device: 'phone', self_host: false },
            in_progress: [],
            stale_triage: makeStale(),
            fleet: [],
            delegations: [],
            handoff_results: [],
            fleet_counts: { stale_triage: 60 },
          }),
      };
    }
    return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
  });

  await env.drain();
  const staleList = env.doc.getElementById('stale-triage-list');
  const closeBtn = findByAttr(staleList, 'data-close-bead', 'stale-0001')[0];
  assert.ok(closeBtn);
  closeBtn.click();

  const reasonBefore = findByAttr(staleList, 'data-close-reason-input', '1')[0];
  assert.ok(reasonBefore);
  reasonBefore.focus();
  reasonBefore.value = 'Superseded by follow-up PR';
  reasonBefore.setSelectionRange(5, 12);

  // Trigger a live refresh with an updated payload while inline Close is open and focused.
  rev = 2;
  env.reconnectBtn.click();
  await env.drain();

  const reasonAfter = findByAttr(staleList, 'data-close-reason-input', '1')[0];
  assert.ok(reasonAfter, 'inline Close input must remain open after windowed refresh');
  assert.equal(reasonAfter.value, 'Superseded by follow-up PR');
  assert.strictEqual(env.doc.activeElement, reasonAfter, 'inline Close input must keep focus');
  assert.equal(reasonAfter.selectionStart, 5);
  assert.equal(reasonAfter.selectionEnd, 12);
});

const seedSSRInProgressWindow = ({ doc, mk }, renderedItems, totalCount) => {
  const list = doc.getElementById('in-progress-list');
  list.setAttribute('data-total-count', String(totalCount));
  doc.getElementById('in-progress-head-count').textContent = String(totalCount);
  doc.getElementById('qm-in-progress-count').textContent = String(totalCount);
  for (const item of renderedItems) {
    const card = mk('article', '', 'fleet-row vis-card');
    card.setAttribute('data-vis-bead', item.bead);
    card.setAttribute('data-expand-section', 'in-progress');
    card.setAttribute('data-expand-bead', item.bead);
    card.setAttribute('data-filter-item', '1');
    card.setAttribute('data-filter-id', item.bead);
    card.setAttribute('data-filter-bead', item.bead);
    card.setAttribute('data-filter-title', item.title);
    if (item.repo) card.setAttribute('data-filter-repo', item.repo);
    if (item.stage) card.setAttribute('data-filter-stage', item.stage);
    card.setAttribute('data-filter-status', item.status || 'in_progress');
    if (item.agent_kind) card.setAttribute('data-filter-agent-kind', item.agent_kind);
    if (item.agent_status) card.setAttribute('data-filter-agent-status', item.agent_status);
    card.appendChild(mk('div', '', 'fleet-row-title'));
    card.lastChild.textContent = item.title;
    list.appendChild(card);
  }
  const rem = totalCount - renderedItems.length;
  if (rem > 0) {
    const more = mk('div', '', 'list-window-more');
    more.setAttribute('data-window-more', 'in-progress');
    more.setAttribute('data-window-shown', String(renderedItems.length));
    more.setAttribute('data-window-total', String(totalCount));
    const status = mk('span', '', 'list-window-status');
    status.textContent = `Showing ${renderedItems.length} of ${totalCount}`;
    const btn = mk('button', '', 'btn btn-sm list-window-btn');
    btn.setAttribute('data-window-expand', 'in-progress');
    btn.textContent = `Show more (${rem} remaining)`;
    more.appendChild(status);
    more.appendChild(btn);
    list.appendChild(more);
  }
};

const seedSSRStaleWindow = ({ doc, mk }, renderedItems, totalCount) => {
  const list = doc.getElementById('stale-triage-list');
  list.setAttribute('data-total-count', String(totalCount));
  doc.getElementById('stale-triage-head-count').textContent = String(totalCount);
  doc.getElementById('qm-stale-count').textContent = String(totalCount);
  for (const item of renderedItems) {
    const card = mk('article', '', 'fleet-row vis-card triage-card');
    card.setAttribute('data-triage-bead', item.bead);
    card.setAttribute('data-triage-signal', item.signal || 'prioritize');
    if (item.reason) card.setAttribute('data-triage-reason', item.reason);
    const head = mk('div', '', 'fleet-row-head');
    const actions = mk('span', '', 'row-head-actions');
    const closeBtn = mk('button', '', 'btn btn-xs row-close-btn');
    closeBtn.setAttribute('data-close-bead', item.bead);
    closeBtn.setAttribute('data-close-section', 'stale-triage');
    closeBtn.setAttribute('data-close-signal', item.signal || 'prioritize');
    if (item.reason) closeBtn.setAttribute('data-close-reason', item.reason);
    closeBtn.setAttribute('aria-expanded', 'false');
    closeBtn.textContent = 'Close';
    actions.appendChild(closeBtn);
    head.appendChild(actions);
    card.appendChild(head);
    const title = mk('div', '', 'fleet-row-title');
    title.textContent = item.title;
    card.appendChild(title);
    list.appendChild(card);
  }
  const rem = totalCount - renderedItems.length;
  if (rem > 0) {
    const more = mk('div', '', 'list-window-more');
    more.setAttribute('data-window-more', 'stale-triage');
    more.setAttribute('data-window-shown', String(renderedItems.length));
    more.setAttribute('data-window-total', String(totalCount));
    const status = mk('span', '', 'list-window-status');
    status.textContent = `Showing ${renderedItems.length} of ${totalCount}`;
    const btn = mk('button', '', 'btn btn-sm list-window-btn');
    btn.setAttribute('data-window-expand', 'stale-triage');
    btn.textContent = `Show more (${rem} remaining)`;
    more.appendChild(status);
    more.appendChild(btn);
    list.appendChild(more);
  }
};

test('normal handoff_overflow=0 SSR load binds SSR Show more and expands beyond 40 (including when daemon is offline)', async () => {
  const ipItems = makeInProgressList(95);
  const staleItems = makeStaleList(95);
  const payload = JSON.stringify({
    version: 1,
    viewer: { as: 'operator', device: 'phone', self_host: false },
    in_progress: ipItems,
    stale_triage: staleItems,
    fleet: [],
    delegations: [],
    handoff_results: [],
    fleet_counts: { in_progress: 95, stale_triage: 95, total_threads: 0 },
  });

  // Case A: desk daemon offline (503) + SSR Show more clicked BEFORE /desk.json resolves.
  let releaseDeskJSON;
  const deskJSONGate = new Promise((resolve) => {
    releaseDeskJSON = resolve;
  });
  let deskJSONCalls = 0;

  const offlineEnv = createWindowedDeskEnv(
    async (url) => {
      const u = String(url);
      if (u.startsWith('/desk/snapshot')) {
        return {
          status: 503,
          ok: false,
          headers: new Headers({ 'content-type': 'application/json' }),
          text: async () => JSON.stringify({ error: 'desk daemon offline' }),
        };
      }
      if (u === '/desk.json') {
        deskJSONCalls += 1;
        await deskJSONGate;
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json', etag: '"ssr-offline-v1"' }),
          text: async () => payload,
        };
      }
      return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
    },
    (domCtx) => {
      seedSSRInProgressWindow(domCtx, ipItems.slice(0, 40), ipItems.length);
      seedSSRStaleWindow(domCtx, staleItems.slice(0, 40), staleItems.length);
    },
  );

  const ipListOffline = offlineEnv.doc.getElementById('in-progress-list');
  const ssrExpandBtn = findByAttr(ipListOffline, 'data-window-expand', 'in-progress')[0];
  assert.ok(ssrExpandBtn, 'expected SSR Show more button');
  assert.equal(findByAttr(ipListOffline, 'data-vis-bead').length, 40);

  // Click the original SSR button before /desk.json has resolved.
  ssrExpandBtn.click();
  assert.equal(ssrExpandBtn.disabled, true);

  releaseDeskJSON();
  await offlineEnv.drain();

  assert.equal(deskJSONCalls, 1, 'concurrent hydration and SSR Show more should share one /desk.json request');
  assert.equal(findByAttr(ipListOffline, 'data-vis-bead').length, 80);

  const nextExpandBtn = findByAttr(ipListOffline, 'data-window-expand', 'in-progress')[0];
  assert.ok(nextExpandBtn, 'expected Show more button for remaining 15 items');
  nextExpandBtn.click();
  assert.equal(findByAttr(ipListOffline, 'data-vis-bead').length, 95);
  assert.equal(findByAttr(ipListOffline, 'data-window-expand', 'in-progress').length, 0);

  // Case B: normal live SSR boot with handoff_overflow: 0.
  const liveEnv = createWindowedDeskEnv(
    async (url) => {
      const u = String(url);
      if (u.startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json' }),
          text: async () =>
            JSON.stringify({
              snapshot: {
                stream_id: 's1',
                last_seq: 1,
                cursor: 's1:1',
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [],
                handoff_overflow: 0,
              },
            }),
        };
      }
      if (u === '/desk.json') {
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json', etag: '"ssr-live-v1"' }),
          text: async () => payload,
        };
      }
      return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
    },
    (domCtx) => {
      seedSSRInProgressWindow(domCtx, ipItems.slice(0, 40), ipItems.length);
      seedSSRStaleWindow(domCtx, staleItems.slice(0, 40), staleItems.length);
    },
  );

  await liveEnv.drain();
  const ipListLive = liveEnv.doc.getElementById('in-progress-list');
  const staleListLive = liveEnv.doc.getElementById('stale-triage-list');
  assert.equal(findByAttr(ipListLive, 'data-vis-bead').length, 40);
  findByAttr(ipListLive, 'data-window-expand', 'in-progress')[0].click();
  assert.equal(findByAttr(ipListLive, 'data-vis-bead').length, 80);
  findByAttr(staleListLive, 'data-window-expand', 'stale-triage')[0].click();
  assert.equal(findByAttr(staleListLive, 'data-triage-bead').length, 80);
});

test('normal handoff_overflow=0 SSR load searches and filters deep items (>= 40) with exact totals and accurate .list-window-more', async () => {
  const ipItems = makeInProgressList(95);
  // Make item 92 (index 91, >= 40) use a unique repo only present beyond the initial 40 SSR slice.
  ipItems[91].repo = 'deep-ops';
  ipItems[91].title = 'Deep backlog rollout target';
  ipItems[91].stage = 'review';
  const payload = JSON.stringify({
    version: 1,
    viewer: { as: 'operator', device: 'phone', self_host: false },
    in_progress: ipItems,
    stale_triage: [],
    fleet: [],
    delegations: [],
    handoff_results: [],
    fleet_counts: { in_progress: 95, stale_triage: 0, total_threads: 0 },
  });

  let releaseDeskJSON;
  const deskJSONGate = new Promise((resolve) => {
    releaseDeskJSON = resolve;
  });

  const env = createWindowedDeskEnv(
    async (url) => {
      const u = String(url);
      if (u.startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json' }),
          text: async () =>
            JSON.stringify({
              snapshot: {
                stream_id: 's1',
                last_seq: 1,
                cursor: 's1:1',
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [],
                handoff_overflow: 0,
              },
            }),
        };
      }
      if (u === '/desk.json') {
        await deskJSONGate;
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json', etag: '"deep-v1"' }),
          text: async () => payload,
        };
      }
      return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
    },
    (domCtx) => {
      seedSSRInProgressWindow(domCtx, ipItems.slice(0, 40), ipItems.length);
    },
  );

  const ipSec = env.doc.getElementById('in-progress');
  const ipList = env.doc.getElementById('in-progress-list');
  const searchInput = findByAttr(ipSec, 'data-filter-search', 'in-progress')[0];
  const filterCount = findByAttr(ipSec, 'data-filter-count', 'in-progress')[0];
  assert.ok(searchInput && filterCount);

  // Search for an item at index >= 40 BEFORE /desk.json resolves:
  // must use the true full total (95, never 40) and hide the SSR .list-window-more footer.
  searchInput.value = 'work-0092';
  searchInput.dispatch('input');
  assert.equal(filterCount.textContent, 'Showing 0 of 95');
  const ssrMoreDuringFilter = findByAttr(ipList, 'data-window-more', 'in-progress')[0];
  assert.ok(ssrMoreDuringFilter && ssrMoreDuringFilter.classList.contains('hidden'));

  // Once /desk.json resolves, the full backing list hydrates and displays work-0092 with exact count.
  releaseDeskJSON();
  await env.drain();
  const deepMatches = findByAttr(ipList, 'data-vis-bead', 'work-0092');
  assert.equal(deepMatches.length, 1);
  assert.equal(filterCount.textContent, 'Showing 1 of 95');
  assert.equal(findByAttr(ipList, 'data-window-more', 'in-progress').length, 0);

  // Clear filter -> restores 40-card window with accurate footer.
  const clearBtn = findByAttr(ipSec, 'data-filter-clear', 'in-progress')[0];
  clearBtn.click();
  await env.drain();
  assert.equal(findByAttr(ipList, 'data-vis-bead').length, 40);
  const restoredMore = findByAttr(ipList, 'data-window-more', 'in-progress')[0];
  assert.ok(restoredMore && !restoredMore.classList.contains('hidden'));
  assert.equal(restoredMore.getAttribute('data-window-total'), '95');

  // Repo chip derived from index >= 40 ('deep-ops') is present and filters accurately.
  const deepRepoChip = findByAttr(ipSec, 'data-filter-repo-chip', 'deep-ops')[0];
  assert.ok(deepRepoChip, 'repo chip from deep item (>= 40) must appear after hydration');
  deepRepoChip.click();
  assert.equal(findByAttr(ipList, 'data-vis-bead', 'work-0092').length, 1);
  assert.equal(filterCount.textContent, 'Showing 1 of 95');
  assert.equal(findByAttr(ipList, 'data-window-more', 'in-progress').length, 0);

  // Broad stage chip matching > 40 items updates .list-window-more to match filtered total, not 95.
  clearBtn.click();
  const workingChip = findByAttr(ipSec, 'data-filter-stage-chip', 'working')[0];
  assert.ok(workingChip);
  workingChip.click();
  assert.equal(filterCount.textContent, 'Showing 95 of 95');
  const filteredMore = findByAttr(ipList, 'data-window-more', 'in-progress')[0];
  assert.ok(filteredMore);
  assert.equal(filteredMore.getAttribute('data-window-shown'), '40');
  assert.equal(filteredMore.getAttribute('data-window-total'), '95');
});

test('closing an SSR stale card before sectionStore loads decrements the true total count instead of rendered slice length', async () => {
  const totalInitial = 681;
  let staleItems = makeStaleList(totalInitial);
  let releaseDeskJSON;
  const deskJSONGate = new Promise((resolve) => {
    releaseDeskJSON = resolve;
  });
  const closedBeads = [];

  const env = createWindowedDeskEnv(
    async (url, init = {}) => {
      const u = String(url);
      if (u.startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json' }),
          text: async () =>
            JSON.stringify({
              snapshot: {
                stream_id: 's1',
                last_seq: 1,
                cursor: 's1:1',
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [],
                handoff_overflow: 0,
              },
            }),
        };
      }
      if (u === '/desk/close') {
        const req = JSON.parse(init?.body || '{}');
        closedBeads.push(req.bead);
        staleItems = staleItems.filter((it) => it.bead !== req.bead);
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json' }),
          text: async () =>
            JSON.stringify({ ok: true, bead: req.bead, status: 'closed', message: `Closed ${req.bead}` }),
        };
      }
      if (u === '/desk.json') {
        await deskJSONGate;
        return {
          status: 200,
          ok: true,
          headers: new Headers({ 'content-type': 'application/json', etag: `"stale-${staleItems.length}"` }),
          text: async () =>
            JSON.stringify({
              version: 1,
              viewer: { as: 'operator', device: 'phone', self_host: false },
              in_progress: [],
              stale_triage: staleItems,
              fleet: [],
              delegations: [],
              handoff_results: [],
              fleet_counts: { stale_triage: staleItems.length },
            }),
        };
      }
      return { status: 404, ok: false, headers: new Headers(), text: async () => '{}' };
    },
    (domCtx) => {
      seedSSRStaleWindow(domCtx, staleItems.slice(0, 40), totalInitial);
    },
  );

  const staleList = env.doc.getElementById('stale-triage-list');
  assert.equal(env.doc.getElementById('stale-triage-head-count').textContent, '681');
  assert.equal(env.doc.getElementById('qm-stale-count').textContent, '681');
  assert.equal(findByAttr(staleList, 'data-triage-bead').length, 40);

  // Close stale-0001 while /desk.json is STILL gated (sectionStore not yet hydrated).
  const closeOne = async (beadId) => {
    const closeBtn = findByAttr(staleList, 'data-close-bead', beadId)[0];
    assert.ok(closeBtn, `missing close button for ${beadId}`);
    closeBtn.click();
    const reasonInput = findByAttr(staleList, 'data-close-reason-input', '1')[0];
    assert.ok(reasonInput);
    reasonInput.value = 'Superseded';
    reasonInput.dispatch('input');
    const confirmBtn = findByAttr(staleList, 'data-close-confirm', beadId)[0];
    assert.ok(confirmBtn);
    confirmBtn.click();
    await env.drain();
  };

  await closeOne('stale-0001');
  assert.deepEqual(closedBeads, ['stale-0001']);
  assert.equal(findByAttr(staleList, 'data-triage-bead').length, 39);
  assert.equal(env.doc.getElementById('stale-triage-head-count').textContent, '680');
  assert.equal(env.doc.getElementById('qm-stale-count').textContent, '680');
  assert.equal(staleList.getAttribute('data-total-count'), '680');
  const moreAfter1 = findByAttr(staleList, 'data-window-more', 'stale-triage')[0];
  assert.ok(moreAfter1);
  assert.equal(moreAfter1.getAttribute('data-window-shown'), '39');
  assert.equal(moreAfter1.getAttribute('data-window-total'), '680');
  assert.ok(moreAfter1.textContent.includes('Showing 39 of 680'));
  assert.ok(moreAfter1.textContent.includes('Show more (641 remaining)'));

  // Closing a second SSR card before sectionStore loads decrements 680 -> 679 (never 38).
  await closeOne('stale-0002');
  assert.equal(findByAttr(staleList, 'data-triage-bead').length, 38);
  assert.equal(env.doc.getElementById('stale-triage-head-count').textContent, '679');
  assert.equal(env.doc.getElementById('qm-stale-count').textContent, '679');
  const moreAfter2 = findByAttr(staleList, 'data-window-more', 'stale-triage')[0];
  assert.equal(moreAfter2.getAttribute('data-window-shown'), '38');
  assert.equal(moreAfter2.getAttribute('data-window-total'), '679');

  // Releasing /desk.json hydrates sectionStore cleanly with 679 items and working Show more.
  releaseDeskJSON();
  await env.drain();
  assert.equal(env.doc.getElementById('stale-triage-head-count').textContent, '679');
  assert.equal(env.doc.getElementById('qm-stale-count').textContent, '679');
  assert.equal(findByAttr(staleList, 'data-triage-bead').length, 40);
  findByAttr(staleList, 'data-window-expand', 'stale-triage')[0].click();
  assert.equal(findByAttr(staleList, 'data-triage-bead').length, 80);
});
