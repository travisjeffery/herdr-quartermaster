import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const inboxCSS = fs.readFileSync(path.join(__dirname, 'inbox.css'), 'utf8');
const markdownJS = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');
const taskLinksJS = fs.readFileSync(path.join(__dirname, 'task_links.js'), 'utf8');
const filtersJS = fs.readFileSync(path.join(__dirname, 'filters.js'), 'utf8');
const deskJS = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

class MockText {
  constructor(text) {
    this.nodeType = 3;
    this.tagName = '#TEXT';
    this.textContent = String(text);
    this.children = [];
    this.childNodes = this.children;
    this.attrs = {};
  }
}

class MockClassList {
  constructor(el) {
    this.el = el;
    this.set = new Set();
  }
  add(...cs) {
    for (const c of cs) {
      if (c) this.set.add(c);
    }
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
    return this.set.has(c);
  }
  contains(c) {
    return this.set.has(c);
  }
}

class MockEl {
  constructor(tag, id = '', className = '') {
    this.nodeType = 1;
    this.tagName = tag.toUpperCase();
    this.id = id;
    this.attrs = {};
    this.children = [];
    this.childNodes = this.children;
    this.parentNode = null;
    this.listeners = {};
    this.style = {};
    this._className = '';
    this.classList = new MockClassList(this);
    this.textContent = '';
    this.value = '';
    this.disabled = false;
    this.checked = false;
    this.open = false;
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
    if (id) this.attrs.id = id;
    if (className) this.className = className;
  }
  set className(v) {
    this._className = String(v);
    this.classList.set = new Set(this._className.split(/\s+/).filter(Boolean));
  }
  get className() {
    return this._className;
  }
  get firstChild() {
    return this.children[0] || null;
  }
  get lastChild() {
    return this.children[this.children.length - 1] || null;
  }
  appendChild(c) {
    if (c && c.nodeType === 11) {
      for (const ch of c.children.slice()) this.appendChild(ch);
      c.children.length = 0;
      return c;
    }
    if (c && c.parentNode && c.parentNode !== this) {
      c.parentNode.removeChild(c);
    }
    if (c) c.parentNode = this;
    this.children.push(c);
    return c;
  }
  insertBefore(c, ref) {
    if (!ref) return this.appendChild(c);
    const idx = this.children.indexOf(ref);
    if (idx < 0) return this.appendChild(c);
    if (c && c.parentNode && c.parentNode !== this) c.parentNode.removeChild(c);
    if (c) c.parentNode = this;
    this.children.splice(idx, 0, c);
    return c;
  }
  removeChild(c) {
    const i = this.children.indexOf(c);
    if (i >= 0) {
      this.children.splice(i, 1);
      if (c) c.parentNode = null;
    }
    return c;
  }
  setAttribute(k, v) {
    const val = String(v);
    this.attrs[k] = val;
    if (k === 'id') this.id = val;
    if (k === 'class') this.className = val;
  }
  getAttribute(k) {
    return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
  }
  removeAttribute(k) {
    delete this.attrs[k];
  }
  addEventListener(ev, fn) {
    if (!this.listeners[ev]) this.listeners[ev] = [];
    this.listeners[ev].push(fn);
  }
  dispatch(ev, obj = {}) {
    const event = {
      type: ev,
      target: this,
      preventDefault() {},
      stopPropagation() {},
      ...obj,
    };
    for (const fn of (this.listeners[ev] || []).slice()) {
      fn(event);
    }
  }
  focus() {}
}

class MockFragment {
  constructor() {
    this.nodeType = 11;
    this.children = [];
    this.childNodes = this.children;
  }
  appendChild(c) {
    this.children.push(c);
    return c;
  }
}

class MockStorage {
  constructor() {
    this.map = new Map();
  }
  getItem(k) {
    return this.map.has(k) ? this.map.get(k) : null;
  }
  setItem(k, v) {
    this.map.set(k, String(v));
  }
  removeItem(k) {
    this.map.delete(k);
  }
}

function dumpText(node) {
  if (!node) return '';
  return [node.textContent, ...(node.children || []).map(dumpText)].filter(Boolean).join('\n');
}

function findByClass(node, cls, out = []) {
  if (!node) return out;
  if (node.classList?.contains(cls)) out.push(node);
  for (const c of node.children || []) findByClass(c, cls, out);
  return out;
}

function findByAttr(node, attr, val, out = []) {
  if (!node) return out;
  if (typeof node.getAttribute === 'function') {
    const got = node.getAttribute(attr);
    if (got !== null && (val === undefined || got === val)) out.push(node);
  }
  for (const c of node.children || []) findByAttr(c, attr, val, out);
  return out;
}

function walkNodes(node, fn) {
  if (!node) return;
  fn(node);
  for (const c of node.children || []) walkNodes(c, fn);
}

function makePushStream() {
  const queue = [];
  let waiter = null;
  let closed = false;
  const enc = new TextEncoder();
  return {
    push(chunk) {
      const bytes = enc.encode(chunk);
      if (waiter) {
        const w = waiter;
        waiter = null;
        w({ done: false, value: bytes });
      } else {
        queue.push(bytes);
      }
    },
    close() {
      closed = true;
      if (waiter) {
        const w = waiter;
        waiter = null;
        w({ done: true, value: undefined });
      }
    },
    body: {
      getReader() {
        return {
          read() {
            if (queue.length > 0) return Promise.resolve({ done: false, value: queue.shift() });
            if (closed) return Promise.resolve({ done: true, value: undefined });
            return new Promise((res) => {
              waiter = res;
            });
          },
        };
      },
    },
  };
}

function sseFrame(ev) {
  return `id: ${ev.stream_id}:${ev.seq}\nevent: ${ev.kind}\ndata: ${JSON.stringify(ev)}\n\n`;
}

const flush = (ms = 25) => new Promise((r) => setTimeout(r, ms));

function bootEnv({
  snapshot,
  snapshotResponse,
  inboxJSON,
  ackHandler,
  seedDOM,
  selectionText = '',
} = {}) {
  const byId = new Map();
  const mk = (tag, id = '', cls = '') => {
    const el = new MockEl(tag, id, cls);
    if (id) byId.set(id, el);
    return el;
  };

  const root = new MockEl('body');
  const shell = mk('main', 'qm-shell', 'qm-shell');
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  root.appendChild(shell);

  mk('span', 'qm-desk-dot');
  mk('a', 'qm-desk-pill', 'pill');
  mk('span', 'qm-desk-pill-state', 'n');
  const dlgPill = mk('a', 'qm-delegations-pill', 'pill');
  const dlgPillCount = mk('span', 'qm-delegations-count', 'n');
  dlgPill.appendChild(dlgPillCount);
  root.appendChild(dlgPill);

  // Desk Chat panel (strictly no #desk-handoff-strip)
  const panel = mk('div', 'desk-panel', 'desk-panel');
  const head = mk('div', '', 'desk-head');
  const headActions = mk('div', '', 'desk-head-actions');
  headActions.appendChild(mk('button', 'desk-format-md-btn'));
  headActions.appendChild(mk('button', 'desk-format-raw-btn'));
  headActions.appendChild(mk('button', 'desk-activity-responses-btn'));
  headActions.appendChild(mk('button', 'desk-activity-all-btn'));
  headActions.appendChild(mk('button', 'desk-rotate-btn'));
  headActions.appendChild(mk('button', 'desk-reconnect-btn'));
  head.appendChild(headActions);
  panel.appendChild(head);
  panel.appendChild(mk('span', 'desk-status-tag'));
  panel.appendChild(mk('span', 'desk-session-tag'));
  panel.appendChild(mk('div', 'desk-banners', 'desk-banners'));
  const timeline = mk('div', 'desk-timeline', 'desk-timeline');
  panel.appendChild(timeline);
  panel.appendChild(mk('button', 'desk-jump-latest', 'hidden'));
  const form = mk('form', 'desk-composer', 'desk-composer');
  const input = mk('textarea', 'desk-input', 'composer-input');
  const sendBtn = mk('button', 'desk-send-btn', 'btn btn-primary');
  const statusRow = mk('div', '', 'composer-status');
  const statusText = mk('span', 'desk-composer-status');
  const draftMeta = mk('span', 'desk-draft-meta');
  statusRow.appendChild(statusText);
  statusRow.appendChild(draftMeta);
  form.appendChild(input);
  form.appendChild(sendBtn);
  form.appendChild(statusRow);
  panel.appendChild(form);
  shell.appendChild(panel);

  // #delegations section with #delegations-pending at top before filter & list
  const dlgSec = mk('section', 'delegations');
  const dlgHead = mk('div', '', 'sec-head');
  const dlgHeadCount = mk('span', 'delegations-head-count');
  dlgHead.appendChild(dlgHeadCount);
  dlgSec.appendChild(dlgHead);
  const dlgSummary = mk('div', 'delegations-summary', 'fleet-summary hidden');
  dlgSec.appendChild(dlgSummary);
  const dlgPending = mk('div', 'delegations-pending', 'delegations-pending hidden');
  dlgSec.appendChild(dlgPending);
  const dlgFilter = mk('div', 'delegations-filter', 'sec-filter-host');
  dlgFilter.setAttribute('data-filter-section', 'delegations');
  dlgSec.appendChild(dlgFilter);
  const dlgList = mk('div', 'delegations-list');
  dlgSec.appendChild(dlgList);
  shell.appendChild(dlgSec);

  if (seedDOM) seedDOM({ dlgSec, dlgSummary, dlgPending, dlgList, dlgHeadCount, dlgPill, mk, MockEl });

  const liveStream = makePushStream();
  const ackRequests = [];
  let deskJSONFetches = 0;
  let currentSelection = selectionText;

  const mockFetch = async (url, opts = {}) => {
    if (url.startsWith('/desk/snapshot')) {
      if (snapshotResponse) return snapshotResponse(url, opts);
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({ ok: true, snapshot });
        },
      };
    }
    if (url.startsWith('/desk/events')) {
      return { status: 200, ok: true, body: liveStream.body };
    }
    if (url === '/desk.json') {
      deskJSONFetches += 1;
      const body =
        typeof inboxJSON === 'function'
          ? inboxJSON(opts)
          : inboxJSON || { version: 1, delegations: [], handoff_results: [] };
      if (body && body.__rawResp) return body.__rawResp;
      return {
        status: 200,
        ok: true,
        headers: { get: (k) => (k.toLowerCase() === 'etag' ? `"etag-${deskJSONFetches}"` : null) },
        async text() {
          return JSON.stringify(body);
        },
      };
    }
    if (url === '/desk/ack') {
      const parsed = JSON.parse(opts.body);
      ackRequests.push({ ids: parsed.ids, headers: opts.headers, credentials: opts.credentials });
      if (ackHandler) return ackHandler(parsed, opts);
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({ ok: true, acks: parsed.ids.map((id) => ({ id })) });
        },
      };
    }
    if (url === '/desk/tasks/resolve') {
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({ ok: true, resolved: {} });
        },
      };
    }
    throw new Error(`unexpected fetch: ${url}`);
  };

  const querySelectorAll = (sel) => {
    const attrMatch = sel.match(/^\[([a-z0-9-]+)\]$/i);
    if (attrMatch) return findByAttr(root, attrMatch[1]);
    return [];
  };

  const doc = {
    visibilityState: 'visible',
    activeElement: null,
    body: root,
    getElementById: (id) => byId.get(id) || null,
    querySelectorAll,
    createElement: (tag) => new MockEl(tag),
    createTextNode: (text) => new MockText(text),
    createDocumentFragment: () => new MockFragment(),
    addEventListener: () => {},
  };

  const win = {
    document: doc,
    localStorage: new MockStorage(),
    sessionStorage: new MockStorage(),
    crypto: globalThis.crypto,
    location: { hash: '', search: '', pathname: '/desk', reload() {} },
    history: { replaceState() {} },
    getSelection: () => ({ toString: () => currentSelection }),
    addEventListener: () => {},
    removeEventListener: () => {},
  };

  const trackedTimers = new Set();
  const safeSetTimeout = (fn, ms, ...args) => {
    const h = setTimeout(() => {
      trackedTimers.delete(h);
      fn(...args);
    }, ms);
    if (typeof h?.unref === 'function') h.unref();
    trackedTimers.add(h);
    return h;
  };
  const safeClearTimeout = (h) => {
    trackedTimers.delete(h);
    clearTimeout(h);
  };

  const ctx = vm.createContext({
    window: win,
    document: doc,
    navigator: {},
    fetch: mockFetch,
    AbortController,
    TextDecoder,
    setTimeout: safeSetTimeout,
    clearTimeout: safeClearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    Date,
    Math,
    JSON,
    Number,
    String,
    Array,
    Object,
    Boolean,
    Set,
    Map,
    WeakMap,
    Uint8Array,
    RegExp,
    URL,
    parseInt,
    encodeURIComponent,
  });

  vm.runInContext(markdownJS, ctx);
  vm.runInContext(taskLinksJS, ctx);
  vm.runInContext(filtersJS, ctx);
  vm.runInContext(deskJS, ctx);

  return {
    panel,
    dlgSec,
    dlgPending,
    dlgFilter,
    dlgList,
    dlgPill,
    dlgHeadCount,
    statusText,
    timeline,
    liveStream,
    ackRequests,
    getDeskJSONFetches: () => deskJSONFetches,
    setSelectionText: (s) => {
      currentSelection = s;
    },
    close() {
      liveStream.close();
      for (const h of trackedTimers) clearTimeout(h);
      trackedTimers.clear();
    },
  };
}

test('inbox.css removes pinned .desk-handoff banner and styles #delegations-pending with top-right Ack, 3-line clamp, and scroll', () => {
  assert.doesNotMatch(inboxCSS, /\.desk-handoff\s*\{/, 'old pinned .desk-handoff rule must be removed');

  const pendingBlock = inboxCSS.match(/\.delegations-pending\s*\{[^}]*\}/);
  assert.ok(pendingBlock, '.delegations-pending CSS block must exist');
  assert.doesNotMatch(pendingBlock[0], /overflow\s*:\s*hidden/, '.delegations-pending must not clip with overflow: hidden');

  const listBlock = inboxCSS.match(/\.delegations-pending-list\s*\{[^}]*\}/);
  assert.ok(listBlock, '.delegations-pending-list CSS block must exist');
  assert.match(listBlock[0], /overflow-y\s*:\s*auto/, 'pending list must scroll vertically cleanly');
  assert.match(listBlock[0], /max-height\s*:/, 'pending list must bound height for scrolling');

  const rowBlock = inboxCSS.match(/\.handoff-row\s*\{[^}]*\}/);
  assert.ok(rowBlock, '.handoff-row CSS block must exist');
  assert.doesNotMatch(rowBlock[0], /flex-wrap\s*:\s*wrap/, '.handoff-row must keep Ack pinned top-right without wrapping underneath');
  assert.match(rowBlock[0], /align-items\s*:\s*flex-start/, '.handoff-row must align items at top');

  const ackBtnBlock = inboxCSS.match(/\.handoff-row\s+\.handoff-ack-btn[^{]*\{[^}]*\}/);
  assert.ok(ackBtnBlock, 'per-result Ack button CSS rule must exist');
  assert.match(ackBtnBlock[0], /align-self\s*:\s*flex-start/, 'Ack button must be pinned top-right via align-self: flex-start');

  const clampBlock = inboxCSS.match(/\.handoff-summary-clamped\s*\{[^}]*\}/);
  assert.ok(clampBlock, '.handoff-summary-clamped CSS rule must exist');
  assert.match(clampBlock[0], /-webkit-line-clamp\s*:\s*[23]/, 'summary must clamp to 2-3 lines');
  assert.match(clampBlock[0], /overflow\s*:\s*hidden/, 'clamped summary uses overflow:hidden only on the clamped text block');

  const expandedBlock = inboxCSS.match(/\.handoff-row\.expanded\s+\.handoff-summary-clamped\s*\{[^}]*\}/);
  assert.ok(expandedBlock, 'expanded summary CSS rule must exist');
  assert.match(expandedBlock[0], /overflow\s*:\s*visible/, 'expanded summary must unclamp to visible');
});

test('optimistic hide on per-result Ack and Ack all hides immediately and rolls back cleanly on server/network error', async () => {
  let resolveFirstAck;
  let resolveSecondAck;
  let ackAttempt = 0;
  let sidebarBtn1;
  let sidebarBtn2;

  const env = bootEnv({
    seedDOM: ({ dlgList, MockEl }) => {
      const addCard = (id, bead, goal, summary) => {
        const card = new MockEl('article', '', 'fleet-row');
        card.setAttribute('data-delegation-id', id);
        card.setAttribute('data-delegation-state', 'done');
        card.setAttribute('data-delegation-bead', bead);
        card.setAttribute('data-delegation-needs-ack', '1');
        card.setAttribute('data-filter-item', '1');
        card.setAttribute('data-filter-id', id);
        card.setAttribute('data-filter-title', goal);
        card.setAttribute('data-filter-status', 'done');
        const g = new MockEl('div', '', 'dlg-goal');
        g.textContent = goal;
        const s = new MockEl('div', '', 'dlg-summary');
        s.textContent = summary;
        const b = new MockEl('button', '', 'btn btn-sm');
        b.setAttribute('data-desk-ack', id);
        b.textContent = 'Ack result';
        card.appendChild(g);
        card.appendChild(s);
        card.appendChild(b);
        dlgList.appendChild(card);
        return b;
      };
      sidebarBtn1 = addCard('dlg-opt-1', 'task-1', 'Verify rollout 1', 'First detailed summary');
      sidebarBtn2 = addCard('dlg-opt-2', 'task-2', 'Verify rollout 2', 'Second detailed summary');
    },
    snapshot: {
      stream_id: 'dstream-opt',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-opt:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-opt' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: [
        { kind: 'delegation_done', id: 'dlg-opt-1', subject: 'task-1' },
        { kind: 'delegation_done', id: 'dlg-opt-2', subject: 'task-2' },
        { kind: 'delegation_failed', id: 'dlg-opt-3', subject: 'task-3', title: 'Canary probe', summary: 'Timeout on region 2', error: '504 gateway timeout' },
      ],
      handoff_overflow: 0,
    },
    ackHandler: () => {
      ackAttempt += 1;
      if (ackAttempt === 1) {
        return new Promise((res) => {
          resolveFirstAck = res;
        });
      }
      return new Promise((res) => {
        resolveSecondAck = res;
      });
    },
  });

  await flush();
  assert.equal(env.dlgPending.classList.contains('hidden'), false);
  assert.equal(findByClass(env.panel, 'handoff-row').length, 0, '.desk-panel has no handoff banner');
  assert.equal(findByClass(env.dlgPending, 'handoff-row').length, 3);
  assert.equal(findByClass(env.dlgPending, 'delegations-pending-badge')[0].textContent, '3');

  // 1. Expand first row, then click Ack on dlg-opt-1 -> optimistic hide happens BEFORE network resolves.
  const row1 = findByClass(env.dlgPending, 'handoff-row')[0];
  findByAttr(row1, 'data-handoff-expand')[0].dispatch('click');
  assert.equal(row1.classList.contains('expanded'), true);

  const ack1Btn = findByAttr(row1, 'data-desk-ack')[0];
  ack1Btn.dispatch('click');

  // Immediately hidden (optimistic) before promise settles!
  assert.equal(findByClass(env.dlgPending, 'handoff-row').length, 2, 'dlg-opt-1 optimistically hidden');
  assert.equal(findByClass(env.dlgPending, 'delegations-pending-badge')[0].textContent, '2');
  assert.equal(sidebarBtn1.textContent, 'Acked', 'sidebar card Ack button updates optimistically');
  assert.equal(sidebarBtn1.disabled, true);

  // 2. While dlg-opt-1 is still in flight, click Ack all -> sends ONLY remaining IDs [dlg-opt-2, dlg-opt-3] and hides block immediately!
  const ackAllBtn = findByAttr(env.dlgPending, 'data-desk-ack-all')[0];
  ackAllBtn.dispatch('click');
  assert.equal(env.dlgPending.classList.contains('hidden'), true, 'Ack all optimistically hides block immediately');
  assert.equal(env.ackRequests.length, 2);
  assert.deepEqual(env.ackRequests[0].ids, ['dlg-opt-1']);
  assert.deepEqual(env.ackRequests[1].ids, ['dlg-opt-2', 'dlg-opt-3']);
  assert.equal(env.ackRequests[0].credentials, 'same-origin');

  // 3. First ack fails (HTTP 500), second Ack all succeeds (HTTP 200) -> ONLY dlg-opt-1 rolls back and reappears!
  resolveFirstAck({
    status: 500,
    ok: false,
    async text() {
      return JSON.stringify({ error: 'temporary daemon write failure' });
    },
  });
  resolveSecondAck({
    status: 200,
    ok: true,
    async text() {
      return JSON.stringify({ ok: true, acks: [{ id: 'dlg-opt-2' }, { id: 'dlg-opt-3' }] });
    },
  });
  await flush();

  assert.equal(env.dlgPending.classList.contains('hidden'), false, 'failed ack rolls back and re-shows pending block');
  const remainingRows = findByClass(env.dlgPending, 'handoff-row');
  assert.equal(remainingRows.length, 1, 'only failed dlg-opt-1 reappears; succeeded dlg-opt-2/3 stay gone');
  assert.equal(remainingRows[0].getAttribute('data-handoff-id'), 'dlg-opt-1');
  assert.equal(remainingRows[0].classList.contains('expanded'), true, 'rolled-back row preserves expanded state');
  assert.equal(findByClass(env.dlgPending, 'delegations-pending-badge')[0].textContent, '1');
  assert.equal(sidebarBtn1.textContent, 'Ack result', 'failed ack restores sidebar button text');
  assert.equal(sidebarBtn1.disabled, false, 'failed ack re-enables sidebar button');
  assert.equal(sidebarBtn2.textContent, 'Acked', 'succeeded ack keeps sidebar button Acked');
  assert.equal(sidebarBtn2.disabled, true);
  assert.ok(env.statusText.textContent.includes('temporary daemon write failure'));
  const inlineErr = findByClass(env.dlgPending, 'delegations-pending-status');
  assert.equal(inlineErr.length, 1, 'inline ack error notice rendered inside #delegations-pending');
  assert.equal(inlineErr[0].getAttribute('role'), 'alert');
  assert.ok(inlineErr[0].textContent.includes('temporary daemon write failure'));
  env.close();
});

test('401 session lock on POST /desk/ack rolls back optimistic hide and marks session revoked', async () => {
  const env = bootEnv({
    snapshot: {
      stream_id: 'dstream-401',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-401:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-401' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: [
        { kind: 'delegation_done', id: 'dlg-auth-1', subject: 'task-auth', title: 'Locked ack test', summary: 'Should roll back on 401' },
      ],
      handoff_overflow: 0,
    },
    ackHandler: async () => ({
      status: 401,
      ok: false,
      async text() {
        return JSON.stringify({ error: 'passkey session expired', auth_required: true });
      },
    }),
  });

  await flush();
  const ackBtn = findByAttr(env.dlgPending, 'data-desk-ack')[0];
  ackBtn.dispatch('click');
  assert.equal(env.dlgPending.classList.contains('hidden'), true, 'optimistically hidden before 401');
  await flush();

  assert.equal(env.dlgPending.classList.contains('hidden'), false, '401 rolls back optimistic hide');
  const restoredBtn = findByAttr(env.dlgPending, 'data-desk-ack')[0];
  assert.equal(restoredBtn.disabled, true, 'Ack button disabled once session is revoked');
  assert.equal(findByAttr(env.dlgPending, 'data-desk-ack-all')[0].disabled, true);
  assert.ok(env.statusText.textContent.includes('passkey session expired'));
  env.close();
});

test('summary expand/collapse works via button and summary click (skipping text selection) and works offline on SSR', async () => {
  const env = bootEnv({
    seedDOM: ({ dlgPending, MockEl }) => {
      dlgPending.className = 'delegations-pending';
      const head = new MockEl('div', '', 'delegations-pending-head');
      const ackAll = new MockEl('button', '', 'btn btn-xs delegations-ack-all-btn');
      ackAll.setAttribute('data-desk-ack-all', '1');
      ackAll.disabled = true;
      ackAll.textContent = 'Ack all';
      head.appendChild(ackAll);
      dlgPending.appendChild(head);

      const list = new MockEl('div', '', 'handoff-list delegations-pending-list');
      const row = new MockEl('div', '', 'handoff-row');
      row.setAttribute('data-handoff-id', 'dlg-off-1');
      row.setAttribute('data-handoff-kind', 'delegation_done');
      row.setAttribute('data-handoff-state', 'done');
      row.setAttribute('data-handoff-bead', 'task-off');
      const body = new MockEl('div', '', 'handoff-body');
      const title = new MockEl('div', '', 'handoff-title');
      title.textContent = 'Offline readable summary';
      const wrap = new MockEl('div', '', 'handoff-summary-wrap');
      const sBody = new MockEl('div', 'delegations-pending-summary-0', 'handoff-summary-body');
      const sum = new MockEl('div', '', 'handoff-summary handoff-summary-clamped');
      sum.textContent = 'Line 1\nLine 2\nLine 3\nLine 4 long detail';
      sBody.appendChild(sum);
      const expBtn = new MockEl('button', '', 'handoff-expand-btn');
      expBtn.setAttribute('data-handoff-expand', 'dlg-off-1');
      expBtn.setAttribute('aria-expanded', 'false');
      expBtn.setAttribute('aria-controls', 'delegations-pending-summary-0');
      expBtn.textContent = 'Show more';
      wrap.appendChild(sBody);
      wrap.appendChild(expBtn);
      body.appendChild(title);
      body.appendChild(wrap);
      const ackBtn = new MockEl('button', '', 'btn btn-sm handoff-ack-btn');
      ackBtn.setAttribute('data-desk-ack', 'dlg-off-1');
      ackBtn.disabled = true;
      ackBtn.textContent = 'Ack';
      row.appendChild(body);
      row.appendChild(ackBtn);
      list.appendChild(row);
      dlgPending.appendChild(list);
    },
    snapshotResponse: async () => ({
      status: 503,
      ok: false,
      async text() {
        return JSON.stringify({ ok: false, error: 'daemon offline' });
      },
    }),
  });

  await flush();
  // SSR pending result survives offline /desk/snapshot 503 with disabled Ack buttons and working expand/collapse.
  assert.equal(env.dlgPending.classList.contains('hidden'), false, 'SSR pending result stays visible when daemon is offline');
  const row = findByClass(env.dlgPending, 'handoff-row')[0];
  const expBtn = findByAttr(row, 'data-handoff-expand')[0];
  const sBody = findByClass(row, 'handoff-summary-body')[0];
  assert.equal(findByAttr(row, 'data-desk-ack')[0].disabled, true);
  assert.equal(findByAttr(env.dlgPending, 'data-desk-ack-all')[0].disabled, true);

  // Active text selection suppresses accidental summary-body toggle.
  env.setSelectionText('copied snippet');
  sBody.dispatch('click');
  assert.equal(row.classList.contains('expanded'), false, 'text selection must not toggle expand');

  // Empty selection allows clicking summary text to expand.
  env.setSelectionText('');
  sBody.dispatch('click');
  assert.equal(row.classList.contains('expanded'), true);
  assert.equal(expBtn.getAttribute('aria-expanded'), 'true');
  assert.equal(expBtn.textContent, 'Show less');

  // Accessible toggle button collapses cleanly.
  expBtn.dispatch('click');
  assert.equal(row.classList.contains('expanded'), false);
  assert.equal(expBtn.getAttribute('aria-expanded'), 'false');
  assert.equal(expBtn.textContent, 'Show more');
  env.close();
});

test('#delegations-pending integrates cleanly with #delegations search/filter bar, 40-item windowing, overflow recovery, and task links', async () => {
  const delegations = [];
  for (let i = 1; i <= 55; i += 1) {
    delegations.push({
      id: `dlg-list-${String(i).padStart(3, '0')}`,
      state: i === 50 ? 'blocked' : 'running',
      bead: `work-${String(i).padStart(3, '0')}`,
      repo: i % 2 === 0 ? 'alpha' : 'beta',
      goal: i === 50 ? 'Deep blocked needle item' : `Active delegation ${i}`,
      updated_at: '2026-12-15T10:00:00Z',
    });
  }
  const sixteenDecs = [];
  for (let i = 1; i <= 16; i += 1) {
    sixteenDecs.push({
      kind: 'decision_needed',
      id: `1900-task-${i}-decision_needed`,
      subject: `task-${i}`,
      expect_hash: `h${i}`,
    });
  }

  const env = bootEnv({
    snapshot: {
      stream_id: 'dstream-win',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-win:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-win' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: sixteenDecs,
      handoff_overflow: 2,
    },
    inboxJSON: {
      version: 1,
      fleet_counts: { active_delegations: 54, parked_delegations: 0, recent_delegations: 1 },
      delegations,
      handoff_results: [
        {
          id: 'dlg-ovf-win-1',
          kind: 'delegation_done',
          state: 'done',
          bead: 'work-050',
          title: 'Overflowed completed delegation',
          summary: 'Recovered alongside 55 windowed delegations',
        },
        {
          id: 'dlg-ovf-win-2',
          kind: 'delegation_failed',
          state: 'blocked',
          bead: 'bad<script>id',
          title: 'Malformed bead XSS check <img src=x onerror=alert(1)>',
          summary: 'Escaped text only',
          error: '<svg onload=alert(2)>',
        },
      ],
    },
  });

  await flush();

  // Pending block rendered at top of #delegations with 2 recovered items while #delegations-list is windowed to 40 of 55.
  assert.equal(env.dlgPending.classList.contains('hidden'), false);
  assert.equal(findByClass(env.dlgPending, 'handoff-row').length, 2);
  assert.equal(findByClass(env.dlgPending, 'delegations-pending-badge')[0].textContent, '2');
  assert.equal(env.dlgHeadCount.textContent, '55');
  assert.equal(findByAttr(env.dlgList, 'data-delegation-id').length, 40, '#delegations-list renders initial 40-item window');
  assert.equal(findByAttr(env.dlgList, 'data-window-expand', 'delegations').length, 1);

  // Verify valid bead is a safe /desk/tasks/<id> link and invalid XSS bead falls back to plain SPAN.
  const rows = findByClass(env.dlgPending, 'handoff-row');
  const validLinks = findByAttr(rows[0], 'data-task-link', 'work-050');
  assert.equal(validLinks.length, 1);
  assert.equal(validLinks[0].tagName, 'A');
  assert.equal(validLinks[0].getAttribute('href'), '/desk/tasks/work-050');

  const allowedTags = new Set(['DIV', 'SPAN', 'BUTTON', '#TEXT']);
  walkNodes(rows[1], (node) => {
    assert.ok(allowedTags.has(node.tagName), `unexpected tag ${node.tagName} in XSS row`);
    for (const attr of Object.keys(node.attrs || {})) {
      assert.ok(!attr.toLowerCase().startsWith('on'), `forbidden attr ${attr}`);
      assert.notEqual(attr.toLowerCase(), 'style');
    }
  });
  const xssRowText = dumpText(rows[1]);
  assert.ok(xssRowText.includes('bad<script>id'));
  assert.ok(xssRowText.includes('<svg onload=alert(2)>'));

  // Filter #delegations-list for deep item #50 -> #delegations-pending remains completely visible & untouched!
  const searchInput = findByAttr(env.dlgFilter, 'data-filter-search', 'delegations')[0];
  assert.ok(searchInput, 'delegations filter search input present');
  searchInput.value = 'needle';
  searchInput.dispatch('input');

  assert.equal(findByAttr(env.dlgList, 'data-delegation-id').length, 1, 'filter finds deep item #50');
  assert.equal(findByAttr(env.dlgList, 'data-delegation-id')[0].getAttribute('data-delegation-id'), 'dlg-list-050');
  assert.equal(env.dlgPending.classList.contains('hidden'), false, 'filtering #delegations-list never hides #delegations-pending');
  assert.equal(findByClass(env.dlgPending, 'handoff-row').length, 2);

  // Ack all pending results -> #delegations-pending hides while active #delegations search filter stays intact!
  findByAttr(env.dlgPending, 'data-desk-ack-all')[0].dispatch('click');
  await flush();
  assert.equal(env.dlgPending.classList.contains('hidden'), true);
  assert.equal(findByAttr(env.dlgList, 'data-delegation-id').length, 1, 'Ack all preserves active #delegations filter');

  // Live SSE handoff_refs re-shows #delegations-pending, and cross-device SSE desk_ack hides it again.
  env.liveStream.push(': connected\n\n');
  env.liveStream.push(
    sseFrame({
      seq: 2,
      stream_id: 'dstream-win',
      kind: 'handoff_refs',
      refs: [
        {
          kind: 'delegation_done',
          id: 'dlg-sse-live-1',
          subject: 'work-050',
          title: 'Live SSE result',
          summary: 'Arrived over SSE while filter stayed active',
        },
      ],
    }),
  );
  await flush();
  assert.equal(env.dlgPending.classList.contains('hidden'), false);
  assert.equal(findByClass(env.dlgPending, 'delegations-pending-badge')[0].textContent, '1');
  assert.ok(dumpText(env.dlgPending).includes('Arrived over SSE while filter stayed active'));
  assert.equal(findByAttr(env.dlgList, 'data-delegation-id').length, 1, 'SSE pending update preserves active #delegations filter');

  env.liveStream.push(
    sseFrame({
      seq: 3,
      stream_id: 'dstream-win',
      kind: 'desk_ack',
      ack_ids: ['dlg-sse-live-1'],
    }),
  );
  await flush();
  assert.equal(env.dlgPending.classList.contains('hidden'), true, 'cross-device SSE desk_ack hides #delegations-pending');

  // Clear filter and click Show more -> expands window from 40 to 55 cleanly.
  findByAttr(env.dlgFilter, 'data-filter-clear', 'delegations')[0].dispatch('click');
  assert.equal(findByAttr(env.dlgList, 'data-delegation-id').length, 40);
  findByAttr(env.dlgList, 'data-window-expand', 'delegations')[0].dispatch('click');
  assert.equal(findByAttr(env.dlgList, 'data-delegation-id').length, 55);
  env.close();
});

test('live SSE chat streaming does not tear down #delegations-pending, preserves scrollTop across chat tokens and lower-item acks, and syncs #delegations-list unacked state', async () => {
  const pendingRefs = [];
  const listDelegations = [];
  for (let i = 1; i <= 8; i += 1) {
    const id = `dlg-scroll-${i}`;
    pendingRefs.push({
      kind: 'delegation_done',
      id,
      subject: `work-${i}`,
      title: `Delegation result ${i}`,
      summary: `Detailed result summary line for item ${i}\nExtra detail line`,
    });
    listDelegations.push({
      id,
      state: 'done',
      bead: `work-${i}`,
      goal: `Delegation result ${i}`,
      summary: `Detailed result summary line for item ${i}`,
      needs_ack: true,
      updated_at: '2026-12-15T10:00:00Z',
    });
  }

  let resolveLowerAck;
  let failNextAck = false;
  const env = bootEnv({
    snapshot: {
      stream_id: 'dstream-stream-scroll',
      base_seq: 1,
      last_seq: 1,
      cursor: 'dstream-stream-scroll:1',
      status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-scroll' },
      events: [],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: pendingRefs,
      handoff_overflow: 0,
    },
    inboxJSON: {
      version: 1,
      fleet_counts: { active_delegations: 0, parked_delegations: 0, recent_delegations: 8 },
      delegations: listDelegations,
      handoff_results: pendingRefs.map((r) => ({
        id: r.id,
        kind: r.kind,
        state: 'done',
        bead: r.subject,
        title: r.title,
        summary: r.summary,
      })),
    },
    seedDOM: ({ dlgList, MockEl }) => {
      for (const d of listDelegations) {
        const card = new MockEl('article', '', 'fleet-row');
        card.setAttribute('data-delegation-id', d.id);
        card.setAttribute('data-delegation-state', 'done');
        card.setAttribute('data-delegation-bead', d.bead);
        card.setAttribute('data-delegation-needs-ack', '1');
        card.setAttribute('data-filter-item', '1');
        card.setAttribute('data-filter-id', d.id);
        card.setAttribute('data-filter-title', d.goal);
        card.setAttribute('data-filter-status', 'done');
        card.setAttribute('data-filter-needs-ack', '1');
        const head = new MockEl('div', '', 'fleet-row-head');
        const tag = new MockEl('span', '', 'tag warn dlg-unacked-tag');
        tag.textContent = 'unacked';
        head.appendChild(tag);
        card.appendChild(head);
        const btn = new MockEl('button', '', 'btn btn-sm');
        btn.setAttribute('data-desk-ack', d.id);
        btn.textContent = 'Ack result';
        card.appendChild(btn);
        dlgList.appendChild(card);
      }
    },
    ackHandler: (parsed) => {
      if (failNextAck) {
        failNextAck = false;
        return Promise.resolve({
          status: 500,
          ok: false,
          async text() {
            return JSON.stringify({ error: 'transient ack error' });
          },
        });
      }
      if (parsed.ids.length === 1 && parsed.ids[0] === 'dlg-scroll-6') {
        return new Promise((res) => {
          resolveLowerAck = res;
        });
      }
      return Promise.resolve({
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({ ok: true, acks: parsed.ids.map((id) => ({ id })) });
        },
      });
    },
  });

  await flush();

  const initialList = findByClass(env.dlgPending, 'delegations-pending-list')[0];
  assert.ok(initialList, 'pending list rendered');
  const initialRows = findByClass(env.dlgPending, 'handoff-row');
  assert.equal(initialRows.length, 8);
  const row6Before = initialRows[5];
  const ack6BtnBefore = findByAttr(row6Before, 'data-desk-ack', 'dlg-scroll-6')[0];
  const expand5BtnBefore = findByAttr(initialRows[4], 'data-handoff-expand', 'dlg-scroll-5')[0];

  // Simulate user scrolling down to lower items and expanding item #5.
  initialList.scrollTop = 240;
  expand5BtnBefore.dispatch('click');
  assert.equal(initialRows[4].classList.contains('expanded'), true);

  // Stream a multi-token Desk Chat reply over SSE (turn_start -> deltas -> assistant_message -> turn_end).
  env.liveStream.push(': connected\n\n');
  env.liveStream.push(
    sseFrame({
      seq: 2,
      stream_id: 'dstream-stream-scroll',
      kind: 'turn_start',
      turn_id: 'turn-1',
      input_id: 'inp-1',
    }),
  );
  for (let tok = 0; tok < 6; tok += 1) {
    env.liveStream.push(
      sseFrame({
        seq: 3 + tok,
        stream_id: 'dstream-stream-scroll',
        kind: 'assistant_text_delta',
        turn_id: 'turn-1',
        delta: `token-${tok} `,
      }),
    );
  }
  env.liveStream.push(
    sseFrame({
      seq: 9,
      stream_id: 'dstream-stream-scroll',
      kind: 'assistant_message',
      turn_id: 'turn-1',
      text: 'token-0 token-1 token-2 token-3 token-4 token-5 ',
    }),
  );
  env.liveStream.push(
    sseFrame({
      seq: 10,
      stream_id: 'dstream-stream-scroll',
      kind: 'turn_end',
      turn_id: 'turn-1',
      input_id: 'inp-1',
    }),
  );
  await flush();

  // Exact DOM node identity and scrollTop MUST be preserved across every streaming chat frame!
  const listAfterStream = findByClass(env.dlgPending, 'delegations-pending-list')[0];
  assert.equal(listAfterStream, initialList, 'streaming chat tokens must not tear down .delegations-pending-list');
  assert.equal(listAfterStream.scrollTop, 240, 'streaming chat tokens must not reset .delegations-pending-list.scrollTop');
  assert.equal(findByClass(env.dlgPending, 'handoff-row')[5], row6Before, 'row node identity preserved across chat streaming');
  assert.equal(findByAttr(row6Before, 'data-desk-ack', 'dlg-scroll-6')[0], ack6BtnBefore, 'Ack button node identity preserved across chat streaming');
  assert.equal(findByClass(env.dlgPending, 'handoff-row')[4].classList.contains('expanded'), true, 'expanded row preserved across chat streaming');

  // Acking lower item #6 preserves scrollTop on optimistic hide AND avoids redundant teardown on server confirmation.
  ack6BtnBefore.dispatch('click');
  const listAfterOptimistic = findByClass(env.dlgPending, 'delegations-pending-list')[0];
  assert.equal(findByClass(env.dlgPending, 'handoff-row').length, 7);
  assert.equal(listAfterOptimistic.scrollTop, 240, 'acking lower item must preserve scrollTop');

  resolveLowerAck({
    status: 200,
    ok: true,
    async text() {
      return JSON.stringify({ ok: true, acks: [{ id: 'dlg-scroll-6' }] });
    },
  });
  await flush();

  const listAfterConfirm = findByClass(env.dlgPending, 'delegations-pending-list')[0];
  assert.equal(listAfterConfirm, listAfterOptimistic, 'confirming optimistic ack skips redundant DOM teardown');
  assert.equal(listAfterConfirm.scrollTop, 240, 'scrollTop preserved after ack confirmation');

  // Matching #delegations-list card immediately clears unacked tag & data-filter-needs-ack without waiting for /desk.json.
  const card6 = findByAttr(env.dlgList, 'data-delegation-id', 'dlg-scroll-6')[0];
  assert.equal(card6.getAttribute('data-delegation-needs-ack'), null, 'card data-delegation-needs-ack cleared');
  assert.equal(card6.getAttribute('data-filter-needs-ack'), null, 'card data-filter-needs-ack cleared');
  assert.equal(findByClass(card6, 'dlg-unacked-tag').length, 0, 'card unacked tag removed');

  // Failed Ack all rolls back AND preserves scrollTop + shows inline error banner inside #delegations-pending.
  failNextAck = true;
  findByAttr(env.dlgPending, 'data-desk-ack-all')[0].dispatch('click');
  assert.equal(env.dlgPending.classList.contains('hidden'), true, 'Ack all optimistically hides block');
  await flush();
  assert.equal(env.dlgPending.classList.contains('hidden'), false, 'failed Ack all restores block');
  const listAfterRollback = findByClass(env.dlgPending, 'delegations-pending-list')[0];
  assert.equal(listAfterRollback.scrollTop, 240, 'failed Ack all rollback preserves scrollTop');
  const errBanner = findByClass(env.dlgPending, 'delegations-pending-status');
  assert.equal(errBanner.length, 1);
  assert.ok(errBanner[0].textContent.includes('transient ack error'));
  env.close();
});
