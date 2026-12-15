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
const deskSource = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

const loadFiltersModule = () => {
  const prevWindow = globalThis.window;
  const host = {};
  globalThis.window = host;
  try {
    vm.runInThisContext(filtersSource, { filename: 'filters.js' });
    return host.qmDeskFilters;
  } finally {
    if (prevWindow === undefined) delete globalThis.window;
    else globalThis.window = prevWindow;
  }
};

class MockText {
  constructor(text) {
    this.nodeType = 3;
    this.tagName = '#TEXT';
    this.textContent = String(text);
    this.children = [];
    this.attrs = {};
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
    this.focusCount = 0;
    this.scrollIntoViewCount = 0;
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
    if (this.children.length === 0) return this._text;
    return this._text + this.children.map((c) => c.textContent).join('');
  }
  set textContent(val) {
    this.children = [];
    this._text = String(val ?? '');
  }
  get firstChild() {
    return this.children[0] || null;
  }
  get childNodes() {
    return this.children;
  }
  appendChild(c) {
    c.parentNode = this;
    this.children.push(c);
    return c;
  }
  insertBefore(c, ref) {
    c.parentNode = this;
    const idx = this.children.indexOf(ref);
    if (idx >= 0) this.children.splice(idx, 0, c);
    else this.children.push(c);
    return c;
  }
  removeChild(c) {
    const idx = this.children.indexOf(c);
    if (idx >= 0) {
      this.children.splice(idx, 1);
      c.parentNode = null;
    }
    return c;
  }
  setAttribute(k, v) {
    this.attrs[String(k)] = String(v);
  }
  getAttribute(k) {
    return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
  }
  setSelectionRange(start, end) {
    this.selectionStart = start;
    this.selectionEnd = end;
  }
  addEventListener(ev, fn) {
    if (!this.listeners[ev]) this.listeners[ev] = [];
    this.listeners[ev].push(fn);
  }
  dispatch(ev, obj = {}) {
    let prevented = false;
    const eventObj = {
      preventDefault() {
        prevented = true;
      },
      ...obj,
    };
    for (const fn of this.listeners[ev] || []) {
      fn(eventObj);
    }
    return { prevented };
  }
  focus() {
    this.focusCount += 1;
    if (this._doc) this._doc.activeElement = this;
  }
  scrollIntoView() {
    this.scrollIntoViewCount += 1;
  }
}

class MockStorage {
  constructor(initial = {}) {
    this.map = new Map(Object.entries(initial));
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

const makePushStream = () => {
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
};

const sseFrame = (ev) =>
  `id: ${ev.stream_id}:${ev.seq}\nevent: ${ev.kind}\ndata: ${JSON.stringify(ev)}\n\n`;

const flush = () => new Promise((r) => setTimeout(r, 20));

const walkElements = (node, out = []) => {
  if (node?.nodeType === 1) {
    out.push(node);
    for (const child of node.children || []) walkElements(child, out);
  }
  return out;
};

const findByAttr = (root, attr, value) =>
  walkElements(root).filter((el) => {
    const got = el.getAttribute(attr);
    return value === undefined ? got !== null : got === value;
  });

const findByClass = (root, cls) =>
  walkElements(root).filter((el) => el.classList?.contains(cls));

const dumpText = (node) => {
  if (!node) return '';
  if (node.nodeType === 3) return node.textContent;
  return [node._text, ...(node.children || []).map(dumpText)].filter(Boolean).join('\n');
};

const assertZeroUnsafeDom = (root) => {
  const forbiddenTags = new Set([
    'SCRIPT',
    'IMG',
    'SVG',
    'IFRAME',
    'STYLE',
    'OBJECT',
    'EMBED',
    'LINK',
    'META',
  ]);
  for (const el of walkElements(root)) {
    assert.equal(forbiddenTags.has(el.tagName), false, `forbidden element <${el.tagName}>`);
    for (const [k, v] of Object.entries(el.attrs)) {
      const low = k.toLowerCase();
      assert.equal(low.startsWith('on'), false, `forbidden inline handler attr ${k}`);
      assert.notEqual(low, 'style', `forbidden inline style attr: ${v}`);
      if (low === 'href') {
        assert.match(v, /^https?:\/\//i, `unsafe href: ${v}`);
      }
    }
  }
};

// --- Unit tests for web/inbox/filters.js ---

test('filters.js search matches ID, title, PR #, repo/prefix, stage, and status', () => {
  const f = loadFiltersModule();
  const items = [
    {
      bead: 'api-101',
      title: 'Add rate limiter',
      repo: 'gateway',
      stage: 'review',
      status: 'in_progress',
      group: 'review',
      pr_number: 123,
      pr_url: 'https://github.com/example/gateway/pull/123',
      agent_kind: 'pi',
      agent_status: 'idle',
    },
    {
      bead: 'infra-202',
      title: 'Rotate TLS certificates',
      stage: 'coding',
      status: 'in_progress',
      group: 'working',
      agent_kind: 'pi',
      agent_status: 'working',
    },
    {
      bead: 'web-303.1',
      title: 'Fix table alignment',
      status: 'blocked',
      group: 'blocked',
      pr_number: 456,
      pr_url: 'https://github.com/example/frontend/pull/456',
    },
  ];

  assert.equal(f.filterItems(items, { query: 'api-101' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'rate limiter' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: '#123' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: '123' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'PR #456' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'gateway' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'infra' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'frontend' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'web' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'review' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'blocked' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'gateway #123 review' }, 'in-progress').shown, 1);
  assert.equal(f.filterItems(items, { query: 'gateway #456' }, 'in-progress').shown, 0);
});

test('filters.js stage chips and Has PR compose accurately across all four sections', () => {
  const f = loadFiltersModule();

  const fleet = [
    { bead: 'a-1', group: 'working', stage: 'coding', status: 'in_progress', agent_status: 'working', pr_number: 11 },
    { bead: 'a-2', group: 'review', stage: 'review', status: 'in_progress', pr_number: 12 },
    { bead: 'a-3', group: 'blocked', status: 'blocked' },
    { bead: 'a-4', group: 'needs you', status: 'needs_me', waiting: 'user', pr_number: 14 },
    { bead: 'a-5', group: 'checks failing', stage: 'failing', status: 'in_progress', pr_number: 15 },
  ];
  assert.deepEqual(
    f.filterItems(fleet, { stages: ['working'] }, 'fleet').matched.map((x) => x.bead),
    ['a-1'],
  );
  assert.deepEqual(
    f.filterItems(fleet, { stages: ['review'] }, 'fleet').matched.map((x) => x.bead),
    ['a-2'],
  );
  assert.deepEqual(
    f.filterItems(fleet, { stages: ['blocked'] }, 'fleet').matched.map((x) => x.bead),
    ['a-3', 'a-5'],
  );
  assert.deepEqual(
    f.filterItems(fleet, { stages: ['needs_you'] }, 'fleet').matched.map((x) => x.bead),
    ['a-4'],
  );
  assert.deepEqual(
    f.filterItems(fleet, { stages: ['has_pr'] }, 'fleet').matched.map((x) => x.bead),
    ['a-1', 'a-2', 'a-4', 'a-5'],
  );
  // Multi-stage OR + Has PR AND: (Blocked OR Needs You) AND Has PR -> a-4, a-5.
  assert.deepEqual(
    f.filterItems(fleet, { stages: ['blocked', 'needs_you', 'has_pr'] }, 'fleet').matched.map((x) => x.bead),
    ['a-4', 'a-5'],
  );

  // Delegations stage chip semantics.
  const dlgs = [
    { id: 'dlg-1', state: 'running', bead: 'app-1', pr_number: 9 },
    { id: 'dlg-2', state: 'blocked', bead: 'app-2' },
    { id: 'dlg-3', state: 'needs_tj', bead: 'app-3' },
    { id: 'dlg-4', state: 'done', needs_ack: true, bead: 'app-4' },
    { id: 'dlg-5', state: 'done', canceled: true, bead: 'app-5' },
  ];
  assert.deepEqual(
    f.filterItems(dlgs, { stages: ['working'] }, 'delegations').matched.map((x) => x.id),
    ['dlg-1'],
  );
  assert.deepEqual(
    f.filterItems(dlgs, { stages: ['blocked'] }, 'delegations').matched.map((x) => x.id),
    ['dlg-2', 'dlg-5'],
  );
  assert.deepEqual(
    f.filterItems(dlgs, { stages: ['needs_you'] }, 'delegations').matched.map((x) => x.id),
    ['dlg-3', 'dlg-4'],
  );
  assert.deepEqual(
    f.filterItems(dlgs, { stages: ['has_pr'] }, 'delegations').matched.map((x) => x.id),
    ['dlg-1'],
  );

  // Questions stage chip semantics.
  const qs = [
    { bead: 'app-1', status: 'needs_me', pr_url: 'https://github.com/example/app/pull/55' },
    { bead: 'app-2', status: 'needs_me' },
  ];
  assert.equal(f.filterItems(qs, { stages: ['needs_you'] }, 'questions').shown, 2);
  assert.deepEqual(
    f.filterItems(qs, { stages: ['has_pr'] }, 'questions').matched.map((x) => x.bead),
    ['app-1'],
  );
  assert.equal(f.filterItems(qs, { query: '#55' }, 'questions').shown, 1);
});

test('filters.js derives repo chips only when meaningful and stays consistent with repo filtering', () => {
  const f = loadFiltersModule();

  // Single repo covering 100% of items -> not meaningful, no repo chips.
  const uniform = [
    { bead: 'svc-1', repo: 'svc' },
    { bead: 'svc-2', repo: 'svc' },
  ];
  assert.deepEqual(f.deriveRepoChips(uniform, 'in-progress', []), []);

  // Persisted active repo chip is preserved even when current items are uniform so operator can clear it.
  const preserved = f.deriveRepoChips(uniform, 'in-progress', ['docs']);
  assert.deepEqual(
    preserved.map((c) => c.id),
    ['svc', 'docs'],
  );

  // Multiple repos derived from explicit repo, PR URL, and bead prefix (ignoring dlg- prefix).
  const mixed = [
    { bead: 'task-1', repo: 'alpha' },
    { bead: 'task-2', pr_url: 'https://github.com/example/beta/pull/7' },
    { bead: 'gamma-sub-9.2' },
    { id: 'dlg-9999', state: 'running' },
  ];
  const chips = f.deriveRepoChips(mixed, 'delegations', []);
  assert.deepEqual(
    chips.map((c) => c.id),
    ['alpha', 'beta', 'gamma-sub'],
  );

  // Strict repo chip matching matches derived repo (not conflicting bead prefix).
  const overridden = [
    { bead: 'api-1', repo: 'api' },
    { bead: 'api-2', repo: 'web' },
  ];
  assert.deepEqual(
    f.filterItems(overridden, { repos: ['api'] }, 'in-progress').matched.map((x) => x.bead),
    ['api-1'],
  );
  assert.deepEqual(
    f.filterItems(overridden, { repos: ['web'] }, 'in-progress').matched.map((x) => x.bead),
    ['api-2'],
  );
});

test('filters.js localStorage persistence gracefully handles corrupt and unavailable storage', () => {
  const f = loadFiltersModule();
  const store = new MockStorage();

  const saved = f.saveSectionFilter(store, 'in-progress', {
    query: 'ci',
    stages: ['review', 'bogus', 'working'],
    repos: ['API', 'api'],
  });
  assert.deepEqual(saved, { query: 'ci', stages: ['working', 'review'], repos: ['api'] });
  assert.deepEqual(f.loadSectionFilter(store, 'in-progress'), saved);

  // Clearing removes key cleanly.
  f.saveSectionFilter(store, 'in-progress', f.emptyFilterState());
  assert.equal(store.getItem('qm_desk_filter_v1_in-progress'), null);

  // Corrupt JSON falls back cleanly.
  store.setItem('qm_desk_filter_v1_fleet', '{bad-json');
  assert.deepEqual(f.loadSectionFilter(store, 'fleet'), f.emptyFilterState());

  // Throwing/private storage never throws.
  const broken = {
    getItem() {
      throw new Error('denied');
    },
    setItem() {
      throw new Error('quota');
    },
    removeItem() {
      throw new Error('denied');
    },
  };
  assert.deepEqual(f.loadSectionFilter(broken, 'fleet'), f.emptyFilterState());
  assert.deepEqual(
    f.saveSectionFilter(broken, 'fleet', { query: 'abc', stages: ['has_pr'], repos: [] }),
    { query: 'abc', stages: ['has_pr'], repos: [] },
  );
});

test('filters.js composeAskDraft inserts <id>: cleanly without clobbering or duplicating drafts', () => {
  const f = loadFiltersModule();

  assert.deepEqual(f.composeAskDraft('', 'task-42'), {
    value: 'task-42: ',
    cursor: 9,
    changed: true,
  });
  assert.deepEqual(f.composeAskDraft('   ', 'task-42'), {
    value: 'task-42: ',
    cursor: 9,
    changed: true,
  });
  // Existing user draft preserved by prepending <id>: cleanly.
  assert.deepEqual(f.composeAskDraft('why is CI failing?', 'task-42'), {
    value: 'task-42: why is CI failing?',
    cursor: 27,
    changed: true,
  });
  // Already starting with <id>: -> no duplication.
  assert.deepEqual(f.composeAskDraft('task-42: why is CI failing?', 'task-42'), {
    value: 'task-42: why is CI failing?',
    cursor: 27,
    changed: false,
  });
  // Bare <id>: -> ensures trailing space.
  assert.deepEqual(f.composeAskDraft('task-42:', 'task-42'), {
    value: 'task-42: ',
    cursor: 9,
    changed: true,
  });
  // Different task ID -> preserves existing draft text without losing it.
  assert.deepEqual(f.composeAskDraft('other-1: check status', 'task-42'), {
    value: 'task-42: other-1: check status',
    cursor: 30,
    changed: true,
  });
});

test('filters.js contains zero unsafe DOM sinks or external URL references', () => {
  for (const banned of [
    'innerHTML',
    'outerHTML',
    'insertAdjacentHTML',
    'document.write',
    'eval(',
    'new Function',
    'DOMParser',
    'createContextualFragment',
    'srcdoc',
    '</script',
    'http://',
    'https://',
  ]) {
    assert.equal(filtersSource.includes(banned), false, `filters.js contains banned pattern ${banned}`);
  }
});

// --- Integrated runtime DOM tests with desk.js + filters.js + keybinds.js ---

const bootFullDesk = async (opts = {}) => {
  const byId = new Map();
  const doc = {
    visibilityState: 'visible',
    activeElement: null,
    body: null,
    getElementById(id) {
      if (byId.has(id)) return byId.get(id);
      return walkElements(shell).find((n) => n.id === id) || null;
    },
    querySelectorAll(sel) {
      if (sel === '[data-ask-bead]') return findByAttr(shell, 'data-ask-bead');
      if (sel === '[data-desk-ack]') return findByAttr(shell, 'data-desk-ack');
      if (sel === '[data-layout-mode]') return findByAttr(header, 'data-layout-mode');
      if (sel === '[data-tab-target]') return findByAttr(mobileTabs, 'data-tab-target');
      return [];
    },
    createElement(tag) {
      return new MockEl(tag, '', '', doc);
    },
    createTextNode(text) {
      return new MockText(text);
    },
    addEventListener() {},
  };

  const mk = (tag, id = '', cls = '') => {
    const e = new MockEl(tag, id, cls, doc);
    if (id) byId.set(id, e);
    return e;
  };

  doc.body = mk('body');
  const header = mk('header', '', 'app-header');
  for (const mode of ['split', 'chat', 'inbox']) {
    const b = mk('button', '', mode === 'split' ? 'layout-btn active' : 'layout-btn');
    b.setAttribute('data-layout-mode', mode);
    header.appendChild(b);
  }
  const mobileTabs = mk('nav', '', 'mobile-tabs');
  for (const tab of ['desk', 'inbox', 'fleet']) {
    const b = mk('button', '', tab === 'inbox' ? 'mobile-tab active' : 'mobile-tab');
    b.setAttribute('data-tab-target', tab);
    mobileTabs.appendChild(b);
  }

  const shell = mk('main', 'qm-shell', 'qm-shell');
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', opts.initialLayout || 'split');

  // Desk Chat pane
  const panel = mk('div', 'desk-panel', 'desk-panel');
  const head = mk('div', '', 'desk-head');
  const headActions = mk('div', '', 'desk-head-actions');
  const rotateBtn = mk('button', 'desk-rotate-btn', 'btn btn-sm');
  const reconnectBtn = mk('button', 'desk-reconnect-btn', 'btn btn-sm');
  headActions.appendChild(rotateBtn);
  headActions.appendChild(reconnectBtn);
  head.appendChild(headActions);
  panel.appendChild(head);
  panel.appendChild(mk('span', 'desk-status-tag'));
  panel.appendChild(mk('span', 'desk-session-tag'));
  panel.appendChild(mk('div', 'desk-banners'));
  panel.appendChild(mk('div', 'desk-timeline', 'desk-timeline'));
  panel.appendChild(mk('button', 'desk-jump-latest', 'btn btn-sm hidden'));
  const form = mk('form', 'desk-composer', 'desk-composer');
  const input = mk('textarea', 'desk-input', 'composer-input');
  const sendBtn = mk('button', 'desk-send-btn', 'btn btn-primary composer-send');
  const composerStatus = mk('div', '', 'composer-status');
  const statusText = mk('span', 'desk-composer-status');
  const draftMeta = mk('span', 'desk-draft-meta');
  composerStatus.appendChild(statusText);
  composerStatus.appendChild(draftMeta);
  form.appendChild(input);
  form.appendChild(sendBtn);
  form.appendChild(composerStatus);
  panel.appendChild(form);
  shell.appendChild(panel);

  // Header counter pills
  mk('a', 'qm-in-progress-pill', 'pill');
  mk('span', 'qm-in-progress-count', 'n');
  mk('span', 'in-progress-head-count');
  mk('a', 'qm-fleet-pill', 'pill');
  mk('span', 'qm-fleet-count', 'n');
  mk('span', 'fleet-head-count');
  mk('span', 'qm-mobile-fleet-badge', 'tab-badge');
  mk('a', 'qm-delegations-pill', 'pill');
  mk('span', 'qm-delegations-count', 'n');
  mk('span', 'delegations-head-count');

  // #questions section with active + parked SSR cards
  const qSec = mk('section', 'questions');
  const qFilter = mk('div', 'questions-filter', 'sec-filter-host');
  qFilter.setAttribute('data-filter-section', 'questions');
  const qList = mk('div', 'questions-list');
  const addQCard = (container, q) => {
    const card = mk('article', '', q.parked ? 'card parked' : 'card');
    card.setAttribute('data-question-bead', q.bead);
    card.setAttribute('data-filter-item', '1');
    card.setAttribute('data-filter-id', q.bead);
    card.setAttribute('data-filter-bead', q.bead);
    card.setAttribute('data-filter-title', q.title);
    card.setAttribute('data-filter-subtitle', q.question || '');
    if (q.repo) card.setAttribute('data-filter-repo', q.repo);
    card.setAttribute('data-filter-status', 'needs_me');
    card.setAttribute('data-filter-group', 'needs you');
    if (q.prNumber) card.setAttribute('data-filter-pr-number', String(q.prNumber));
    if (q.prUrl) card.setAttribute('data-filter-pr-url', q.prUrl);
    if (q.parked) card.setAttribute('data-filter-parked', '1');
    const ask = mk('button', '', 'btn btn-xs row-ask-btn');
    ask.textContent = 'Ask';
    ask.setAttribute('data-ask-bead', q.bead);
    card.appendChild(ask);
    container.appendChild(card);
    return card;
  };
  addQCard(qList, {
    bead: 'api-q1',
    title: 'Approve cache rollout',
    repo: 'api',
    prNumber: 301,
    prUrl: 'https://github.com/example/api/pull/301',
  });
  addQCard(qList, {
    bead: 'web-q2',
    title: 'Confirm font scale',
    repo: 'web',
  });
  const parkedDetails = mk('details', 'parked', 'parked-box');
  addQCard(parkedDetails, {
    bead: 'infra-q3',
    title: 'Dormant DNS cutover',
    repo: 'infra',
    parked: true,
  });
  qSec.appendChild(qFilter);
  qSec.appendChild(qList);
  qSec.appendChild(parkedDetails);
  shell.appendChild(qSec);

  // #ready section
  const readySec = mk('section', 'ready');
  const readyCard = mk('article', '', 'card');
  readyCard.setAttribute('data-ready-bead', 'api-ready-1');
  const readyAsk = mk('button', '', 'btn btn-xs row-ask-btn');
  readyAsk.textContent = 'Ask';
  readyAsk.setAttribute('data-ask-bead', 'api-ready-1');
  readyCard.appendChild(readyAsk);
  readySec.appendChild(readyCard);
  shell.appendChild(readySec);

  // #delegations section
  const dlgSec = mk('section', 'delegations');
  const dlgSummary = mk('div', 'delegations-summary', 'fleet-summary');
  const dlgPending = mk('div', 'delegations-pending', 'delegations-pending hidden');
  const dlgFilter = mk('div', 'delegations-filter', 'sec-filter-host');
  dlgFilter.setAttribute('data-filter-section', 'delegations');
  const dlgList = mk('div', 'delegations-list');
  const addDlgRow = (d) => {
    const card = mk('article', '', 'fleet-row');
    card.setAttribute('data-delegation-id', d.id);
    card.setAttribute('data-delegation-state', d.state);
    if (d.bead) card.setAttribute('data-delegation-bead', d.bead);
    card.setAttribute('data-filter-item', '1');
    card.setAttribute('data-filter-id', d.id);
    if (d.bead) card.setAttribute('data-filter-bead', d.bead);
    card.setAttribute('data-filter-title', d.goal);
    if (d.repo) card.setAttribute('data-filter-repo', d.repo);
    card.setAttribute('data-filter-status', d.state);
    if (d.bead) {
      const ask = mk('button', '', 'btn btn-xs row-ask-btn');
      ask.textContent = 'Ask';
      ask.setAttribute('data-ask-bead', d.bead);
      card.appendChild(ask);
    }
    dlgList.appendChild(card);
  };
  addDlgRow({ id: 'dlg-a1', state: 'running', bead: 'api-10', repo: 'api', goal: 'Ship API cache' });
  addDlgRow({ id: 'dlg-a2', state: 'blocked', bead: '', repo: '', goal: 'General triage without bead' });
  dlgSec.appendChild(dlgSummary);
  dlgSec.appendChild(dlgPending);
  dlgSec.appendChild(dlgFilter);
  dlgSec.appendChild(dlgList);
  shell.appendChild(dlgSec);

  // #in-progress section (seeded SSR expandable rows)
  const ipSec = mk('section', 'in-progress');
  const ipFilter = mk('div', 'in-progress-filter', 'sec-filter-host');
  ipFilter.setAttribute('data-filter-section', 'in-progress');
  const ipList = mk('div', 'in-progress-list');
  const addSSRRow = (list, section, idx, it) => {
    const card = mk('article', '', 'fleet-row');
    card.setAttribute('data-expand-section', section);
    card.setAttribute('data-expand-bead', it.bead);
    card.setAttribute('data-filter-item', '1');
    card.setAttribute('data-filter-id', it.bead);
    card.setAttribute('data-filter-bead', it.bead);
    card.setAttribute('data-filter-title', it.title);
    if (it.repo) card.setAttribute('data-filter-repo', it.repo);
    if (it.stage) card.setAttribute('data-filter-stage', it.stage);
    if (it.status) card.setAttribute('data-filter-status', it.status);
    if (it.group) card.setAttribute('data-filter-group', it.group);
    if (it.prNumber) card.setAttribute('data-filter-pr-number', String(it.prNumber));
    const ask = mk('button', '', 'btn btn-xs row-ask-btn');
    ask.textContent = 'Ask';
    ask.setAttribute('data-ask-bead', it.bead);
    const expBtn = mk('button', '', 'btn btn-xs row-expand-btn');
    expBtn.textContent = 'Details ▾';
    expBtn.setAttribute('data-expand-section', section);
    expBtn.setAttribute('data-expand-bead', it.bead);
    expBtn.setAttribute('aria-expanded', 'false');
    expBtn.setAttribute('aria-controls', `row-details-${section}-${idx}`);
    const det = mk('div', `row-details-${section}-${idx}`, 'row-details hidden');
    det.setAttribute('data-row-details', '1');
    det.textContent = it.detailsText || 'SSR details';
    card.appendChild(ask);
    card.appendChild(expBtn);
    card.appendChild(det);
    list.appendChild(card);
    return { card, ask, expBtn, det };
  };
  addSSRRow(ipList, 'in-progress', 0, {
    bead: 'api-10',
    title: 'Implement cache layer',
    repo: 'api',
    stage: 'coding',
    status: 'in_progress',
    group: 'working',
    prNumber: 77,
    detailsText: 'Worker: pi working',
  });
  addSSRRow(ipList, 'in-progress', 1, {
    bead: 'web-20',
    title: 'Polish nav bar',
    repo: 'web',
    stage: 'review',
    status: 'in_progress',
    group: 'review',
    prNumber: 88,
    detailsText: 'Worker: pi idle',
  });
  ipSec.appendChild(ipFilter);
  ipSec.appendChild(ipList);
  shell.appendChild(ipSec);

  // #fleet section (seeded SSR expandable rows)
  const fleetSec = mk('section', 'fleet');
  const fleetSummary = mk('div', 'fleet-summary', 'fleet-summary');
  const fleetFilter = mk('div', 'fleet-filter', 'sec-filter-host');
  fleetFilter.setAttribute('data-filter-section', 'fleet');
  const fleetList = mk('div', 'fleet-list');
  addSSRRow(fleetList, 'fleet', 0, {
    bead: 'api-10',
    title: 'Implement cache layer',
    repo: 'api',
    stage: 'coding',
    status: 'in_progress',
    group: 'working',
    prNumber: 77,
  });
  addSSRRow(fleetList, 'fleet', 1, {
    bead: 'infra-30',
    title: 'Wait on firewall rule',
    repo: 'infra',
    status: 'blocked',
    group: 'blocked',
  });
  fleetSec.appendChild(fleetSummary);
  fleetSec.appendChild(fleetFilter);
  fleetSec.appendChild(fleetList);
  shell.appendChild(fleetSec);

  const localStorage = opts.localStorage ?? new MockStorage();
  const sessionStorage = opts.sessionStorage ?? new MockStorage();
  const liveStream = makePushStream();
  const postedMessages = [];
  let deskJSONPayload = opts.deskJSON ?? null;

  const fetchImpl = async (url, init = {}) => {
    if (String(url).startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({
            ok: true,
            snapshot: {
              stream_id: 'dstream-filt',
              base_seq: 0,
              last_seq: 0,
              cursor: 'dstream-filt:0',
              status: { alive: true, phase: 'idle', busy: false, session_id: 'ses-filt' },
              events: [],
              inputs: [],
              uncertain_inputs: [],
              handoff_refs: [],
            },
          });
        },
      };
    }
    if (String(url).startsWith('/desk/events')) {
      return { status: 200, ok: true, body: liveStream.body };
    }
    if (String(url) === '/desk.json') {
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify(deskJSONPayload || { version: 1, fleet_counts: {} });
        },
      };
    }
    if (String(url) === '/desk/messages') {
      postedMessages.push(JSON.parse(init.body));
      return { status: 202, ok: true, async text() { return '{}'; } };
    }
    return { status: 404, ok: false, async text() { return '{}'; } };
  };

  const win = {
    localStorage,
    sessionStorage,
    crypto: globalThis.crypto,
    location: { hash: '', reload() {} },
    addEventListener() {},
  };

  const ctx = vm.createContext({
    window: win,
    document: doc,
    navigator: {},
    fetch: fetchImpl,
    AbortController,
    TextDecoder,
    setTimeout: () => 1,
    clearTimeout: () => {},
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
    Uint8Array,
    RegExp,
    URL,
    Set,
    Map,
    parseInt,
    encodeURIComponent,
  });

  vm.runInContext(markdownSource, ctx);
  vm.runInContext(keybindsSource, ctx);
  vm.runInContext(filtersSource, ctx);
  vm.runInContext(deskSource, ctx);
  await flush();

  return {
    shell,
    doc,
    input,
    sendBtn,
    qSec,
    qList,
    parkedDetails,
    readySec,
    dlgSec,
    dlgList,
    ipSec,
    ipList,
    fleetSec,
    fleetList,
    localStorage,
    sessionStorage,
    liveStream,
    postedMessages,
    setDeskJSON(payload) {
      deskJSONPayload = payload;
    },
    triggerDeskRefresh(seq = 1) {
      liveStream.push(
        sseFrame({
          seq,
          stream_id: 'dstream-filt',
          kind: 'handoff_refs',
          refs: [{ kind: 'delegation_done', id: `dlg-trig-${seq}` }],
          refs_overflow: 1,
        }),
      );
    },
    close() {
      liveStream.close();
    },
  };
};

test('filter bars work across #in-progress, #fleet, #questions, #delegations and persist per section', async () => {
  const localStorage = new MockStorage();
  const env = await bootFullDesk({ localStorage });
  try {
    // 1. #in-progress live search + Showing X of Y + Clear + auto-derived repo chips (api, web).
    const ipSearch = findByAttr(env.ipSec, 'data-filter-search', 'in-progress')[0];
    const ipCount = findByAttr(env.ipSec, 'data-filter-count', 'in-progress')[0];
    const ipClear = findByAttr(env.ipSec, 'data-filter-clear', 'in-progress')[0];
    const ipRepoChips = findByAttr(env.ipSec, 'data-filter-repo-chip');
    assert.deepEqual(
      ipRepoChips.map((b) => b.getAttribute('data-filter-repo-chip')),
      ['api', 'web'],
    );

    ipSearch.value = '#88';
    ipSearch.dispatch('input');
    assert.equal(ipCount.textContent, 'Showing 1 of 2');
    assert.equal(env.ipList.children[0].classList.contains('hidden'), true);
    assert.equal(env.ipList.children[1].classList.contains('hidden'), false);
    assert.ok(localStorage.getItem('qm_desk_filter_v1_in-progress').includes('#88'));

    ipClear.dispatch('click');
    assert.equal(ipSearch.value, '');
    assert.equal(env.ipList.children[0].classList.contains('hidden'), false);
    assert.equal(env.ipList.children[1].classList.contains('hidden'), false);
    assert.equal(localStorage.getItem('qm_desk_filter_v1_in-progress'), null);

    // 2. #questions filters active and parked cards together; hides #parked when 0 parked match.
    const qHasPR = findByAttr(env.qSec, 'data-filter-stage-chip', 'has_pr')[0];
    const qCount = findByAttr(env.qSec, 'data-filter-count', 'questions')[0];
    qHasPR.dispatch('click');
    assert.equal(qCount.textContent, 'Showing 1 of 3');
    assert.equal(env.qList.children[0].classList.contains('hidden'), false);
    assert.equal(env.qList.children[1].classList.contains('hidden'), true);
    assert.equal(env.parkedDetails.classList.contains('hidden'), true);

    // 3. #delegations filters by Blocked stage chip + Ask omitted on bead-less delegation.
    const dlgBlocked = findByAttr(env.dlgSec, 'data-filter-stage-chip', 'blocked')[0];
    dlgBlocked.dispatch('click');
    assert.equal(findByAttr(env.dlgSec, 'data-filter-count', 'delegations')[0].textContent, 'Showing 1 of 2');
    assert.equal(env.dlgList.children[0].classList.contains('hidden'), true);
    assert.equal(env.dlgList.children[1].classList.contains('hidden'), false);
    assert.equal(findByAttr(env.dlgList.children[0], 'data-ask-bead').length, 1);
    assert.equal(findByAttr(env.dlgList.children[1], 'data-ask-bead').length, 0);

    // 4. #fleet persists repo chip across reload.
    const fleetInfraChip = findByAttr(env.fleetSec, 'data-filter-repo-chip', 'infra')[0];
    fleetInfraChip.dispatch('click');
    assert.equal(findByAttr(env.fleetSec, 'data-filter-count', 'fleet')[0].textContent, 'Showing 1 of 2');
  } finally {
    env.close();
  }

  // Reboot with same localStorage -> persisted filters restore immediately on #questions, #delegations, #fleet.
  const rebooted = await bootFullDesk({ localStorage });
  try {
    assert.equal(findByAttr(rebooted.qSec, 'data-filter-count', 'questions')[0].textContent, 'Showing 1 of 3');
    assert.equal(findByAttr(rebooted.dlgSec, 'data-filter-count', 'delegations')[0].textContent, 'Showing 1 of 2');
    assert.equal(findByAttr(rebooted.fleetSec, 'data-filter-count', 'fleet')[0].textContent, 'Showing 1 of 2');
  } finally {
    rebooted.close();
  }
});

test('live /desk.json refresh preserves filter state, active search focus/selection, and expanded rows with XSS safety', async () => {
  const env = await bootFullDesk();
  try {
    // Expand row api-10 in #in-progress (and NOT in #fleet) and infra-30 in #fleet.
    const ipExpand0 = findByAttr(env.ipList, 'data-expand-bead', 'api-10').find((n) => n.tagName === 'BUTTON');
    const fleetExpand1 = findByAttr(env.fleetList, 'data-expand-bead', 'infra-30').find((n) => n.tagName === 'BUTTON');
    ipExpand0.dispatch('click');
    fleetExpand1.dispatch('click');
    assert.equal(ipExpand0.getAttribute('aria-expanded'), 'true');
    assert.equal(fleetExpand1.getAttribute('aria-expanded'), 'true');
    // Section scoping: #fleet api-10 stays collapsed while #in-progress api-10 is expanded.
    const fleetExpand0 = findByAttr(env.fleetList, 'data-expand-bead', 'api-10').find((n) => n.tagName === 'BUTTON');
    assert.equal(fleetExpand0.getAttribute('aria-expanded'), 'false');

    // Focus #in-progress filter input, type query, place selection cursor in the middle.
    const ipSearch = findByAttr(env.ipSec, 'data-filter-search', 'in-progress')[0];
    ipSearch.focus();
    ipSearch.value = 'cache';
    ipSearch.setSelectionRange(2, 4);
    ipSearch.dispatch('input');
    assert.equal(env.doc.activeElement, ipSearch);

    // Push live /desk.json refresh with enriched milestones, notes, worker summary, PR checks, and XSS payloads.
    const xssPayload = '<img src=x onerror=alert(1)><script>alert(2)</script>';
    env.setDeskJSON({
      version: 1,
      fleet_counts: { in_progress: 2, total_threads: 2, working: 1, blocked: 1, active_delegations: 1 },
      in_progress: [
        {
          bead: 'api-10',
          title: `Implement cache layer ${xssPayload}`,
          priority: 1,
          status: 'in_progress',
          group: 'working',
          stage: 'ci',
          repo: 'api',
          agent_kind: 'pi',
          agent_status: 'working',
          worker_summary: `pi working (rpc) · ${xssPayload}`,
          pr_number: 77,
          pr_url: 'javascript:alert(9)',
          checks: 'checks 1 running, 3 passed',
          pr_checks: { state: 'open', summary: 'checks 1 running, 3 passed', review_state: 'review required' },
          milestones: [{ phase: 'tests', status: 'ok', summary: `Unit suite green ${xssPayload}` }],
          recent_notes: [`Refreshed note ${xssPayload}`],
        },
        {
          bead: 'web-20',
          title: 'Polish nav bar',
          priority: 2,
          status: 'in_progress',
          group: 'review',
          stage: 'review',
          repo: 'web',
        },
      ],
      fleet: [
        {
          bead: 'api-10',
          title: 'Implement cache layer',
          status: 'in_progress',
          group: 'working',
          stage: 'ci',
          repo: 'api',
          worker_summary: 'pi working (rpc)',
        },
        {
          bead: 'infra-30',
          title: 'Wait on firewall rule',
          status: 'blocked',
          group: 'blocked',
          repo: 'infra',
          worker_summary: 'no active worker · blocked by sec-1',
          recent_notes: ['Waiting for security sign-off'],
        },
      ],
      delegations: [
        { id: 'dlg-a1', state: 'running', bead: 'api-10', repo: 'api', goal: 'Ship API cache' },
      ],
    });
    env.triggerDeskRefresh(1);
    await flush();

    // Filter search input kept exact DOM identity, value, activeElement focus, and selection range!
    const ipSearchAfter = findByAttr(env.ipSec, 'data-filter-search', 'in-progress')[0];
    assert.equal(ipSearchAfter, ipSearch, 'filter input node must not be replaced on refresh');
    assert.equal(env.doc.activeElement, ipSearch, 'filter input must keep focus across refresh');
    assert.equal(ipSearch.value, 'cache');
    assert.equal(ipSearch.selectionStart, 2);
    assert.equal(ipSearch.selectionEnd, 4);

    // Filter re-applied to newly refreshed rows: only api-10 matches "cache".
    assert.equal(findByAttr(env.ipSec, 'data-filter-count', 'in-progress')[0].textContent, 'Showing 1 of 2');
    assert.equal(env.ipList.children[0].classList.contains('hidden'), false);
    assert.equal(env.ipList.children[1].classList.contains('hidden'), true);

    // Expanded state preserved across live refresh on both #in-progress and #fleet!
    const ipExpandAfter = findByAttr(env.ipList.children[0], 'data-expand-bead', 'api-10').find((n) => n.tagName === 'BUTTON');
    const ipDetailsAfter = findByClass(env.ipList.children[0], 'row-details')[0];
    assert.equal(ipExpandAfter.getAttribute('aria-expanded'), 'true');
    assert.equal(ipDetailsAfter.classList.contains('hidden'), false);
    const detText = dumpText(ipDetailsAfter);
    assert.ok(detText.includes('pi working (rpc)'));
    assert.ok(detText.includes('checks 1 running, 3 passed'));
    assert.ok(detText.includes('Unit suite green'));
    assert.ok(detText.includes('Refreshed note'));

    const fleetExpand0After = findByAttr(env.fleetList.children[0], 'data-expand-bead', 'api-10').find((n) => n.tagName === 'BUTTON');
    const fleetExpand1After = findByAttr(env.fleetList.children[1], 'data-expand-bead', 'infra-30').find((n) => n.tagName === 'BUTTON');
    const fleetDetails1After = findByClass(env.fleetList.children[1], 'row-details')[0];
    assert.equal(fleetExpand0After.getAttribute('aria-expanded'), 'false');
    assert.equal(fleetExpand1After.getAttribute('aria-expanded'), 'true');
    assert.equal(fleetDetails1After.classList.contains('hidden'), false);
    assert.ok(dumpText(fleetDetails1After).includes('Waiting for security sign-off'));

    // Zero unsafe DOM tags, inline handlers, inline styles, or javascript: hrefs.
    assertZeroUnsafeDom(env.ipSec);
    assertZeroUnsafeDom(env.fleetSec);
    assertZeroUnsafeDom(env.dlgSec);
  } finally {
    env.close();
  }
});

test('1-click Ask inserts <id>: across all sections without auto-sending or losing drafts, compatible with Emacs/Vim/Standard', async () => {
  // Boot in Vim mode and desktop inbox layout to verify Vim NORMAL -> INSERT and layout/tab visibility.
  const localStorage = new MockStorage({ qm_desk_keybind_mode_v1: 'vim' });
  const env = await bootFullDesk({ localStorage, initialLayout: 'inbox' });
  try {
    // Enter Vim NORMAL mode first.
    env.input.dispatch('keydown', { key: 'Escape' });
    const vimBadge = env.doc.getElementById('desk-vim-badge');
    assert.equal(vimBadge.getAttribute('data-vim-mode'), 'normal');

    // Click Ask on #in-progress card api-10 when composer is empty.
    const ipAsk = findByAttr(env.ipList, 'data-ask-bead', 'api-10')[0];
    ipAsk.dispatch('click');

    assert.equal(env.input.value, 'api-10: ');
    assert.equal(env.input.selectionStart, 8);
    assert.equal(env.input.selectionEnd, 8);
    assert.equal(env.doc.activeElement, env.input);
    assert.ok(env.input.focusCount >= 1);
    assert.ok(env.input.scrollIntoViewCount >= 1);
    assert.equal(env.shell.getAttribute('data-active-tab'), 'desk');
    assert.equal(env.shell.getAttribute('data-layout'), 'split');
    assert.equal(vimBadge.getAttribute('data-vim-mode'), 'insert', 'Vim mode must switch to INSERT on Ask');
    assert.equal(env.postedMessages.length, 0, 'Ask must never auto-send');

    // Clicking Ask again for the same task does NOT duplicate the prefix.
    ipAsk.dispatch('click');
    assert.equal(env.input.value, 'api-10: ');
    assert.equal(env.postedMessages.length, 0);

    // Existing user draft is preserved without clobbering when clicking Ask from #ready.
    env.input.value = 'please summarize blockers';
    env.input.setSelectionRange(5, 5);
    env.input.dispatch('input');
    const readyAsk = findByAttr(env.readySec, 'data-ask-bead', 'api-ready-1')[0];
    readyAsk.dispatch('click');
    assert.equal(env.input.value, 'api-ready-1: please summarize blockers');
    assert.equal(env.input.selectionStart, env.input.value.length);
    assert.equal(env.input.selectionEnd, env.input.value.length);
    assert.equal(env.postedMessages.length, 0);

    // Switch to Emacs and click Ask from #questions.
    env.doc.getElementById('desk-keybind-emacs-btn').dispatch('click');
    env.input.value = '';
    env.input.dispatch('input');
    const qAsk = findByAttr(env.qSec, 'data-ask-bead', 'api-q1')[0];
    qAsk.dispatch('click');
    assert.equal(env.input.value, 'api-q1: ');
    assert.equal(env.postedMessages.length, 0);

    // Switch to Standard and click Ask from #delegations and #fleet.
    env.doc.getElementById('desk-keybind-standard-btn').dispatch('click');
    env.input.value = '';
    env.input.dispatch('input');
    const dlgAsk = findByAttr(env.dlgSec, 'data-ask-bead', 'api-10')[0];
    dlgAsk.dispatch('click');
    assert.equal(env.input.value, 'api-10: ');

    env.input.value = '';
    env.input.dispatch('input');
    const fleetAsk = findByAttr(env.fleetSec, 'data-ask-bead', 'infra-30')[0];
    fleetAsk.dispatch('click');
    assert.equal(env.input.value, 'infra-30: ');
    assert.equal(env.postedMessages.length, 0, 'zero messages ever auto-sent across all Ask shortcuts');
  } finally {
    env.close();
  }
});

test('filter bars, expandable rows, Escape clear, and Ask degrade gracefully when storage throws', async () => {
  const brokenStorage = {
    getItem() {
      throw new Error('private browsing');
    },
    setItem() {
      throw new Error('quota exceeded');
    },
    removeItem() {
      throw new Error('private browsing');
    },
  };
  const env = await bootFullDesk({ localStorage: brokenStorage, sessionStorage: brokenStorage });
  try {
    const ipSearch = findByAttr(env.ipSec, 'data-filter-search', 'in-progress')[0];
    const ipEmpty = findByAttr(env.ipSec, 'data-filter-empty', 'in-progress')[0];
    const ipCount = findByAttr(env.ipSec, 'data-filter-count', 'in-progress')[0];

    ipSearch.value = 'no-such-task-xyz';
    ipSearch.dispatch('input');
    assert.equal(ipCount.textContent, 'Showing 0 of 2');
    assert.equal(ipEmpty.classList.contains('hidden'), false);
    assert.equal(ipEmpty.textContent, 'No matching items (0 of 2).');

    // Escape clears active search input cleanly.
    ipSearch.dispatch('keydown', { key: 'Escape' });
    assert.equal(ipSearch.value, '');
    assert.equal(ipEmpty.classList.contains('hidden'), true);
    assert.equal(env.ipList.children[0].classList.contains('hidden'), false);
    assert.equal(env.ipList.children[1].classList.contains('hidden'), false);

    // Expanding a row and clicking Ask still work when storage throws.
    const expBtn = findByAttr(env.ipList, 'data-expand-bead', 'api-10').find((n) => n.tagName === 'BUTTON');
    expBtn.dispatch('click');
    assert.equal(expBtn.getAttribute('aria-expanded'), 'true');
    const askBtn = findByAttr(env.ipList, 'data-ask-bead', 'api-10')[0];
    askBtn.dispatch('click');
    assert.equal(env.input.value, 'api-10: ');
    assert.equal(env.postedMessages.length, 0);
  } finally {
    env.close();
  }
});
