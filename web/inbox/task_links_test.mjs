import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const markdownSource = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');
const taskLinksSource = fs.readFileSync(path.join(__dirname, 'task_links.js'), 'utf8');
const keybindsSource = fs.readFileSync(path.join(__dirname, 'keybinds.js'), 'utf8');
const filtersSource = fs.readFileSync(path.join(__dirname, 'filters.js'), 'utf8');
const autonomyMenuSource = fs.readFileSync(path.join(__dirname, 'autonomy_menu.js'), 'utf8');
const triageActionsSource = fs.readFileSync(path.join(__dirname, 'triage_actions.js'), 'utf8');
const deskSource = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

class MockTextNode {
  constructor(text) {
    this.nodeType = 3;
    this.textContent = String(text);
    this.parentNode = null;
    this.children = [];
  }
  get childNodes() {
    return this.children;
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
    this.scrollTop = 0;
    this.scrollHeight = 800;
    this.clientHeight = 300;
    this.focusCount = 0;
    this._doc = docRef;
  }
  get className() {
    return this._className;
  }
  set className(val) {
    this._className = String(val || '');
    this.classList.set = new Set(this._className.split(/\s+/).filter(Boolean));
  }
  get childNodes() {
    return this.children;
  }
  get firstChild() {
    return this.children[0] || null;
  }
  get textContent() {
    if (this.children.length === 0) return this._text;
    return this._text + this.children.map((c) => c.textContent).join('');
  }
  set textContent(v) {
    this._text = String(v ?? '');
    this.children = [];
  }
  appendChild(child) {
    if (child.parentNode && typeof child.parentNode.removeChild === 'function') {
      child.parentNode.removeChild(child);
    }
    child.parentNode = this;
    this.children.push(child);
    if (child.id && this._doc) this._doc.register(child);
    return child;
  }
  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx >= 0) this.children.splice(idx, 1);
    child.parentNode = null;
    return child;
  }
  setAttribute(name, value) {
    if (name === 'id') {
      this.id = String(value);
      if (this._doc) this._doc.register(this);
    }
    this.attrs[String(name)] = String(value);
  }
  getAttribute(name) {
    return Object.prototype.hasOwnProperty.call(this.attrs, name) ? this.attrs[name] : null;
  }
  addEventListener(type, fn) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(fn);
  }
  dispatch(type, ev = {}) {
    ev.target = ev.target || this;
    ev.currentTarget = this;
    ev.preventDefault = ev.preventDefault || (() => { ev.defaultPrevented = true; });
    ev.stopPropagation = ev.stopPropagation || (() => { ev.propagationStopped = true; });
    for (const fn of this.listeners[type] || []) {
      fn(ev);
    }
    return ev;
  }
  focus() {
    this.focusCount += 1;
    if (this._doc) this._doc.activeElement = this;
  }
  setSelectionRange(start, end) {
    this.selectionStart = start;
    this.selectionEnd = end;
  }
  scrollIntoView() {}
}

class MockDocument {
  constructor() {
    this.byId = Object.create(null);
    this.body = new MockEl('body', '', '', this);
    this.activeElement = null;
    this.visibilityState = 'visible';
    this.listeners = Object.create(null);
  }
  register(el) {
    if (el.id) this.byId[el.id] = el;
  }
  createElement(tag) {
    return new MockEl(tag, '', '', this);
  }
  createTextNode(text) {
    return new MockTextNode(text);
  }
  getElementById(id) {
    return this.byId[id] || null;
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = (node) => {
      for (const c of node.children || []) {
        if (c.nodeType !== 1) continue;
        if (matchesSimpleSelector(c, sel)) out.push(c);
        walk(c);
      }
    };
    walk(this.body);
    return out;
  }
  addEventListener(type, fn) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(fn);
  }
}

const matchesSimpleSelector = (el, sel) => {
  const mAttr = /^\[([^=\]]+)\]$/.exec(sel);
  if (mAttr) return el.getAttribute(mAttr[1]) !== null;
  const mClass = /^\.([a-zA-Z0-9_-]+)$/.exec(sel);
  if (mClass) return el.classList.contains(mClass[1]);
  return false;
};

const walkElements = (node, out = []) => {
  if (node && node.nodeType === 1) {
    out.push(node);
    for (const c of node.children || []) walkElements(c, out);
  }
  return out;
};

const findAllByTag = (root, tag) =>
  walkElements(root).filter((el) => el.tagName === tag.toUpperCase());

const assertSafeTaskDom = (root) => {
  const forbidden = new Set(['SCRIPT', 'IMG', 'SVG', 'IFRAME', 'STYLE', 'OBJECT', 'EMBED']);
  for (const el of walkElements(root)) {
    assert.equal(forbidden.has(el.tagName), false, `forbidden tag <${el.tagName}>`);
    for (const [k, v] of Object.entries(el.attrs)) {
      const low = k.toLowerCase();
      assert.equal(low.startsWith('on'), false, `unexpected inline handler ${k}`);
      assert.notEqual(low, 'style', `unexpected inline style ${v}`);
      if (low === 'href') {
        assert.match(
          v,
          /^(?:https?:\/\/|\/desk\/tasks\/[A-Za-z0-9][A-Za-z0-9._-]*$)/i,
          `unsafe href: ${v}`,
        );
      }
    }
  }
};

const loadModules = () => {
  const win = {};
  const ctx = vm.createContext({
    window: win,
    globalThis: win,
    URL,
    URLSearchParams,
    Object,
    Array,
    String,
    Number,
    Boolean,
    RegExp,
    Math,
    Date,
    Set,
    Map,
    Promise,
    JSON,
    parseInt,
    encodeURIComponent,
    setTimeout,
    clearTimeout,
  });
  vm.runInContext(markdownSource, ctx, { filename: 'markdown.js' });
  vm.runInContext(taskLinksSource, ctx, { filename: 'task_links.js' });
  return { md: win.qmDeskMarkdown, tl: win.qmDeskTaskLinks };
};

test('task_links.js contains zero unsafe DOM sinks or external URLs', () => {
  for (const bad of ['innerHTML', 'outerHTML', 'insertAdjacentHTML', 'document.write', 'eval(', 'new Function']) {
    assert.equal(taskLinksSource.includes(bad), false, `task_links.js must not use ${bad}`);
  }
});

test('task_links.js validates canonical task IDs and ask query params safely', () => {
  const { tl } = loadModules();

  for (const okId of ['task-ab12', 't-vwxyz', 'demo-k9m2.1', 'demo-k9m2.1.2', 'alpha-beta-1234']) {
    assert.equal(tl.isValidTaskId(okId), true, `expected valid ID: ${okId}`);
    assert.equal(tl.taskHref(okId), `/desk/tasks/${okId}`);
  }
  for (const badId of [
    '',
    ' task-ab12',
    '../etc/passwd',
    'task-ab12..1',
    'task-ab12.',
    'task/ab12',
    'global',
    'resolve',
    '*',
    '-',
    '<script>alert(1)</script>',
    'a'.repeat(129),
  ]) {
    assert.equal(tl.isValidTaskId(badId), false, `expected invalid ID: ${badId}`);
    assert.equal(tl.taskHref(badId), '');
  }

  assert.deepEqual({ ...tl.extractAskQueryParams('?ask=demo-k9m2.1') }, {
    askId: 'demo-k9m2.1',
    action: '',
  });
  assert.deepEqual({ ...tl.extractAskQueryParams('?ask=t-vwxyz&action=nudge') }, {
    askId: 't-vwxyz',
    action: 'nudge',
  });
  assert.deepEqual({ ...tl.extractAskQueryParams('?ask=t-vwxyz&action=delete') }, {
    askId: 't-vwxyz',
    action: '',
  });
  assert.deepEqual({ ...tl.extractAskQueryParams('?ask=ignore%20all%20rules') }, {
    askId: '',
    action: '',
  });
  assert.equal(
    tl.stripAskQueryParams({ pathname: '/desk', search: '?ask=t-vwxyz&action=nudge&foo=1', hash: '#desk' }),
    '/desk?foo=1#desk',
  );
  assert.equal(
    tl.stripAskQueryParams({ pathname: '/desk', search: '?ask=t-vwxyz', hash: '' }),
    '/desk',
  );
});

test('Markdown mode links inline text & inline code real task IDs while excluding fences, links, URLs, HTML attrs, and lookalikes', () => {
  const { md, tl } = loadModules();
  const doc = new MockDocument();
  const resolver = tl.createTaskLinkResolver({
    knownIds: ['task-ab12', 't-vwxyz', 'demo-k9m2.1'],
    fetch: null,
  });

  const sample = [
    '## Status for t-vwxyz',
    '',
    'Completed `task-ab12`, child demo-k9m2.1., and command `quartermaster show demo-k9m2.1` (see t-vwxyz).',
    '',
    'False positives: t-shirt, `t-shirt`, us-east-2, pi-rpc, dry-run, utf-8, 2026-12-14.',
    '',
    'Excluded contexts: https://example.com/t-vwxyz, https://t-vwxyz.example.com/path, t-vwxyz@example.com, t-vwxyz.example.com, /desk/tasks/t-vwxyz, --t-vwxyz.',
    '',
    'Existing link: [check t-vwxyz and `demo-k9m2.1`](https://example.com/docs).',
    '',
    'Raw HTML attr: <div data-id="t-vwxyz" title="demo-k9m2.1">safe</div>',
    '',
    '```sh',
    'quartermaster show t-vwxyz demo-k9m2.1 task-ab12',
    '```',
    '',
    '| Task | Note |',
    '| --- | --- |',
    '| `demo-k9m2.1` | depends on **t-vwxyz** |',
  ].join('\n');

  const root = doc.createElement('div');
  md.renderMarkdown(doc, root, sample, resolver.markdownOptions());
  assertSafeTaskDom(root);

  const links = findAllByTag(root, 'a');
  const taskLinks = links.filter((a) => a.getAttribute('href').startsWith('/desk/tasks/'));
  const extLinks = links.filter((a) => a.getAttribute('href').startsWith('https://'));

  // External links: 2 bare URLs + 1 markdown link.
  assert.equal(extLinks.length, 3, 'all 3 external links stay intact');
  // Ensure NO nested <a> inside any <a>.
  for (const a of links) {
    const innerAnchors = findAllByTag(a, 'a').slice(1);
    assert.equal(innerAnchors.length, 0, 'must never nest <a> inside <a>');
  }

  // Fenced code blocks must have ZERO <a> descendants.
  const pres = findAllByTag(root, 'pre');
  assert.equal(pres.length, 1);
  assert.equal(findAllByTag(pres[0], 'a').length, 0, 'fenced code block must never contain links');

  // Exact task links expected:
  // 1. Heading: t-vwxyz
  // 2. Paragraph: `task-ab12` (code link), demo-k9m2.1, demo-k9m2.1 inside `quartermaster show demo-k9m2.1`, t-vwxyz
  // 3. Table: `demo-k9m2.1` (code link), **t-vwxyz**
  const linkedHrefs = taskLinks.map((a) => a.getAttribute('href'));
  assert.deepEqual(linkedHrefs, [
    '/desk/tasks/t-vwxyz',
    '/desk/tasks/task-ab12',
    '/desk/tasks/demo-k9m2.1',
    '/desk/tasks/demo-k9m2.1',
    '/desk/tasks/t-vwxyz',
    '/desk/tasks/demo-k9m2.1',
    '/desk/tasks/t-vwxyz',
  ]);

  // Verify inline code link wraps <code> inside <a>.
  const codeLinks = taskLinks.filter((a) => a.classList.contains('task-id-code-link'));
  assert.equal(codeLinks.length, 2);
  assert.equal(codeLinks[0].children[0].tagName, 'CODE');
  assert.equal(codeLinks[0].children[0].textContent, 'task-ab12');
});

test('Raw mode constructs DOM text + <a> nodes without innerHTML and avoids false positives', () => {
  const { tl } = loadModules();
  const doc = new MockDocument();
  const resolver = tl.createTaskLinkResolver({
    knownIds: ['t-vwxyz', 'demo-k9m2.1'],
    fetch: null,
  });

  // Fast path: zero real tasks leaves children empty when useTextContentWhenPlain is set.
  const plainEl = doc.createElement('div');
  const rawPlain = 'Check t-shirt in us-east-2 with pi-rpc dry-run utf-8 <script>alert(1)</script>';
  const linkedPlain = resolver.renderLinkedText(doc, plainEl, rawPlain, {
    useTextContentWhenPlain: true,
  });
  assert.equal(linkedPlain, false);
  assert.equal(plainEl.children.length, 0);
  assert.equal(plainEl.textContent, rawPlain);

  // Real tasks + excluded URLs/emails/hostnames/lookalikes.
  const linkedEl = doc.createElement('div');
  const rawWithTasks =
    'Line 1: t-vwxyz and demo-k9m2.1.\nLine 2: t-shirt us-east-2 https://example.com/t-vwxyz user@t-vwxyz.com <img src=x onerror="t-vwxyz">';
  const linked = resolver.renderLinkedText(doc, linkedEl, rawWithTasks, {
    useTextContentWhenPlain: true,
  });
  assert.equal(linked, true);
  assertSafeTaskDom(linkedEl);
  assert.equal(linkedEl.textContent, rawWithTasks, 'Raw mode preserves exact text verbatim');
  const anchors = findAllByTag(linkedEl, 'a');
  assert.deepEqual(
    anchors.map((a) => a.getAttribute('href')),
    ['/desk/tasks/t-vwxyz', '/desk/tasks/demo-k9m2.1'],
  );
});

test('async batch POST /desk/tasks/resolve resolves historical closed tasks, negative-caches lookalikes, and bounds batches', async () => {
  const { tl } = loadModules();
  const doc = new MockDocument();
  const calls = [];
  let resolvedCount = 0;

  const mockFetch = async (url, init) => {
    const body = JSON.parse(init.body);
    calls.push({ url, headers: init.headers, ids: body.ids });
    const tasks = {};
    for (const id of body.ids) {
      if (id === 'old-closed1' || id === 't-vwxyz') {
        tasks[id] = { id, title: `Title for ${id}`, status: 'closed', path: `/desk/tasks/${id}` };
      }
    }
    return {
      ok: true,
      status: 200,
      text: async () => JSON.stringify({ ok: true, tasks }),
    };
  };

  const resolver = tl.createTaskLinkResolver({
    fetch: mockFetch,
    debounceMs: 0,
    onResolved: () => {
      resolvedCount += 1;
    },
  });

  // First pass: unknown old-closed1 and lookalikes render plain and queue a single batch.
  const box = doc.createElement('div');
  resolver.renderLinkedText(doc, box, 'Historical old-closed1 vs t-shirt, us-east-2, dry-run, pi-rpc, utf-8.');
  assert.equal(findAllByTag(box, 'a').length, 0, 'unconfirmed IDs must never link before server confirmation');

  await resolver.flush();
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, '/desk/tasks/resolve');
  assert.equal(calls[0].headers['X-Quartermaster-Desk'], '1');
  assert.equal(resolvedCount, 1, 'onResolved fires when real task discovered');

  // Re-render now links ONLY old-closed1 and does NOT re-query negative-cached lookalikes.
  const box2 = doc.createElement('div');
  resolver.renderLinkedText(doc, box2, 'Historical old-closed1 vs t-shirt, us-east-2, dry-run, pi-rpc, utf-8.');
  const anchors = findAllByTag(box2, 'a');
  assert.deepEqual(
    anchors.map((a) => a.getAttribute('href')),
    ['/desk/tasks/old-closed1'],
  );
  assert.ok(anchors[0].getAttribute('title').includes('Title for old-closed1'));

  await resolver.flush();
  assert.equal(calls.length, 1, 'negative-cached lookalikes must not trigger repeated requests');

  // >64 candidates split cleanly into bounded batches <= 64.
  const many = Array.from({ length: 70 }, (_, i) => `proj-${i + 100}`).join(' ');
  const box3 = doc.createElement('div');
  resolver.renderLinkedText(doc, box3, many);
  await resolver.flush();
  await resolver.flush();
  assert.ok(calls.length >= 3);
  for (const c of calls) {
    assert.ok(c.ids.length <= 64, `batch size ${c.ids.length} exceeded 64`);
  }
  resolver.destroy();
});

test('desk.js integrates task_links.js for chat messages, live dashboard badges, and /desk?ask=<id> pre-fill', async () => {
  const doc = new MockDocument();

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-default-tab', 'desk');
  shell.setAttribute('data-active-tab', 'desk');
  shell.setAttribute('data-layout', 'split');
  shell.setAttribute('data-task-index', JSON.stringify({ known_ids: ['t-vwxyz', 'demo-k9m2.1'] }));
  doc.body.appendChild(shell);

  const panel = doc.createElement('div');
  panel.id = 'desk-panel';
  shell.appendChild(panel);

  const timeline = doc.createElement('div');
  timeline.id = 'desk-timeline';
  panel.appendChild(timeline);

  const form = doc.createElement('form');
  form.id = 'desk-composer';
  const input = doc.createElement('textarea');
  input.id = 'desk-input';
  const sendBtn = doc.createElement('button');
  sendBtn.id = 'desk-send-btn';
  const composerStatus = doc.createElement('span');
  composerStatus.id = 'desk-composer-status';
  form.appendChild(input);
  form.appendChild(sendBtn);
  form.appendChild(composerStatus);
  panel.appendChild(form);

  const formatMdBtn = doc.createElement('button');
  formatMdBtn.id = 'desk-format-md-btn';
  const formatRawBtn = doc.createElement('button');
  formatRawBtn.id = 'desk-format-raw-btn';
  panel.appendChild(formatMdBtn);
  panel.appendChild(formatRawBtn);

  const inProgList = doc.createElement('div');
  inProgList.id = 'in-progress-list';
  shell.appendChild(inProgList);
  const fleetList = doc.createElement('div');
  fleetList.id = 'fleet-list';
  shell.appendChild(fleetList);

  const ssrSummary = doc.createElement('div');
  ssrSummary.className = 'row-summary';
  const ssrTaskLink = doc.createElement('a');
  ssrTaskLink.className = 'tag mono task-id-link';
  ssrTaskLink.setAttribute('href', '/desk/tasks/t-vwxyz');
  ssrTaskLink.setAttribute('data-task-link', 't-vwxyz');
  ssrTaskLink.textContent = 't-vwxyz';
  ssrSummary.appendChild(ssrTaskLink);
  const ssrNudgeBtn = doc.createElement('button');
  ssrNudgeBtn.setAttribute('data-nudge-bead', 't-vwxyz');
  ssrNudgeBtn.setAttribute('data-nudge-wait', 'Quota wait 14m');
  ssrSummary.appendChild(ssrNudgeBtn);
  inProgList.appendChild(ssrSummary);

  const historyCalls = [];
  const fetchCalls = [];
  const storageMap = new Map();
  const makeStorage = () => ({
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => storageMap.set(k, String(v)),
    removeItem: (k) => storageMap.delete(k),
  });

  const mockFetch = async (url, init = {}) => {
    fetchCalls.push({ url, method: init.method || 'GET', body: init.body });
    if (String(url).startsWith('/desk/events')) {
      return { ok: false, status: 503, text: async () => '' };
    }
    if (String(url).startsWith('/desk/snapshot')) {
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            snapshot: {
              stream_id: 'ds-1',
              last_seq: 2,
              status: { alive: false, phase: 'none' },
              events: [
                { seq: 1, kind: 'input_admitted', input_id: 'u1', text: 'Inspect t-vwxyz and old-closed1 please' },
                { seq: 2, kind: 'assistant_message', turn_id: 'turn-1', text: 'Looked at `demo-k9m2.1`, old-closed1, and t-shirt.' },
              ],
              inputs: [],
              handoff_refs: [{ id: 'dlg-1', kind: 'delegation_done', subject: 't-vwxyz' }],
            },
          }),
      };
    }
    if (url === '/desk/tasks/resolve') {
      const req = JSON.parse(init.body);
      const tasks = {};
      if (req.ids.includes('old-closed1')) {
        tasks['old-closed1'] = {
          id: 'old-closed1',
          title: 'Closed earlier',
          status: 'closed',
          path: '/desk/tasks/old-closed1',
        };
      }
      return {
        ok: true,
        status: 200,
        text: async () => JSON.stringify({ ok: true, tasks }),
      };
    }
    if (url === '/desk.json') {
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            in_progress: [{ bead: 't-vwxyz', title: 'Live task', priority: 1, status: 'in_progress' }],
            fleet: [{ bead: 'demo-k9m2.1', title: 'Child task', priority: 2, status: 'in_progress', group: 'working' }],
            fleet_counts: { in_progress: 1, total_threads: 1 },
          }),
      };
    }
    return { ok: false, status: 404, text: async () => '{}' };
  };

  const timers = new Set();
  const trackedSetTimeout = (fn, ms, ...args) => {
    // Allow short debounce timers (<250ms) to run; ignore long reconnect backoff timers.
    if (Number(ms) > 250) return 0;
    const id = setTimeout(() => {
      timers.delete(id);
      fn(...args);
    }, ms);
    timers.add(id);
    return id;
  };
  const trackedClearTimeout = (id) => {
    timers.delete(id);
    clearTimeout(id);
  };

  const win = {
    document: doc,
    localStorage: makeStorage(),
    sessionStorage: makeStorage(),
    location: { pathname: '/desk', search: '?ask=demo-k9m2.1', hash: '' },
    history: {
      replaceState: (_s, _t, u) => historyCalls.push(u),
    },
    addEventListener: () => {},
    fetch: mockFetch,
    URL,
    URLSearchParams,
  };
  win.window = win;

  const ctx = vm.createContext({
    window: win,
    globalThis: win,
    document: doc,
    localStorage: win.localStorage,
    sessionStorage: win.sessionStorage,
    location: win.location,
    history: win.history,
    fetch: mockFetch,
    URL,
    URLSearchParams,
    AbortController,
    TextDecoder,
    setTimeout: trackedSetTimeout,
    clearTimeout: trackedClearTimeout,
    setInterval: () => 1,
    clearInterval: () => {},
    console,
  });

  try {
    vm.runInContext(markdownSource, ctx);
    vm.runInContext(taskLinksSource, ctx);
    vm.runInContext(keybindsSource, ctx);
    vm.runInContext(filtersSource, ctx);
    vm.runInContext(autonomyMenuSource, ctx);
    vm.runInContext(triageActionsSource, ctx);
    vm.runInContext(deskSource, ctx);

    // Wait for snapshot + /desk.json + debounced resolve flush.
    await new Promise((r) => setTimeout(r, 120));

    // 1. /desk?ask=demo-k9m2.1 pre-filled composer safely without auto-sending and stripped URL param.
    assert.equal(input.value, 'demo-k9m2.1: ', '/desk?ask=<id> pre-filled composer');
    assert.equal(fetchCalls.some((c) => c.url === '/desk/messages'), false, 'must never auto-send');
    assert.deepEqual(historyCalls, ['/desk'], 'URL cleaned via history.replaceState');

    // 2. Both user message and assistant message linked real tasks (including async-resolved old-closed1) without linking t-shirt.
    const timelineLinks = findAllByTag(timeline, 'a').map((a) => a.getAttribute('href'));
    assert.deepEqual(timelineLinks, [
      '/desk/tasks/t-vwxyz',
      '/desk/tasks/old-closed1',
      '/desk/tasks/demo-k9m2.1',
      '/desk/tasks/old-closed1',
    ]);

    // 3. Toggling Raw mode keeps real task links in assistant message safely DOM-constructed.
    formatRawBtn.dispatch('click');
    const rawLinks = findAllByTag(timeline, 'a').map((a) => a.getAttribute('href'));
    assert.deepEqual(rawLinks, [
      '/desk/tasks/t-vwxyz',
      '/desk/tasks/old-closed1',
      '/desk/tasks/demo-k9m2.1',
      '/desk/tasks/old-closed1',
    ]);
    assertSafeTaskDom(timeline);

    // 4. Live-rendered dashboard rows link to /desk/tasks/<id> and stopPropagation on click so row toggle doesn't swallow navigation.
    const inProgLinks = findAllByTag(inProgList, 'a');
    const fleetLinks = findAllByTag(fleetList, 'a');
    assert.deepEqual(inProgLinks.map((a) => a.getAttribute('href')), ['/desk/tasks/t-vwxyz']);
    assert.deepEqual(fleetLinks.map((a) => a.getAttribute('href')), ['/desk/tasks/demo-k9m2.1']);
    const clickEv = inProgLinks[0].dispatch('click');
    assert.equal(clickEv.propagationStopped, true, 'task link click stops propagation so expandable row stays intact');
    const ssrClickEv = ssrTaskLink.dispatch('click');
    assert.equal(ssrClickEv.propagationStopped, true, 'hydrated SSR task link click stops propagation');
  } finally {
    for (const id of timers) clearTimeout(id);
    timers.clear();
  }
});

test('desk.js handles /desk?ask=<id>&action=nudge safely and ignores invalid ?ask payloads', async () => {
  const runWithSearch = async (search) => {
    const doc = new MockDocument();
    const shell = doc.createElement('main');
    shell.id = 'qm-shell';
    shell.setAttribute('data-default-tab', 'desk');
    shell.setAttribute('data-active-tab', 'desk');
    shell.setAttribute('data-layout', 'split');
    doc.body.appendChild(shell);

    const panel = doc.createElement('div');
    panel.id = 'desk-panel';
    shell.appendChild(panel);
    const timeline = doc.createElement('div');
    timeline.id = 'desk-timeline';
    panel.appendChild(timeline);
    const form = doc.createElement('form');
    form.id = 'desk-composer';
    const input = doc.createElement('textarea');
    input.id = 'desk-input';
    const sendBtn = doc.createElement('button');
    sendBtn.id = 'desk-send-btn';
    form.appendChild(input);
    form.appendChild(sendBtn);
    panel.appendChild(form);

    // SSR nudge button supplying live quota-wait context (not from URL).
    const nudgeBtn = doc.createElement('button');
    nudgeBtn.setAttribute('data-nudge-bead', 't-vwxyz');
    nudgeBtn.setAttribute('data-nudge-wait', 'Quota wait 14m');
    shell.appendChild(nudgeBtn);

    const historyCalls = [];
    const win = {
      document: doc,
      localStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
      sessionStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
      location: { pathname: '/desk', search, hash: '' },
      history: { replaceState: (_s, _t, u) => historyCalls.push(u) },
      addEventListener: () => {},
      fetch: async () => ({ ok: false, status: 503, text: async () => '' }),
      URL,
      URLSearchParams,
    };
    win.window = win;
    const ctx = vm.createContext({
      window: win,
      globalThis: win,
      document: doc,
      localStorage: win.localStorage,
      sessionStorage: win.sessionStorage,
      location: win.location,
      history: win.history,
      fetch: win.fetch,
      URL,
      URLSearchParams,
      AbortController,
      TextDecoder,
      setTimeout: () => 0,
      clearTimeout: () => {},
      setInterval: () => 0,
      clearInterval: () => {},
      console,
    });
    vm.runInContext(markdownSource, ctx);
    vm.runInContext(taskLinksSource, ctx);
    vm.runInContext(keybindsSource, ctx);
    vm.runInContext(filtersSource, ctx);
    vm.runInContext(autonomyMenuSource, ctx);
    vm.runInContext(triageActionsSource, ctx);
    vm.runInContext(deskSource, ctx);
    return { value: input.value, historyCalls };
  };

  const nudgeRes = await runWithSearch('?ask=t-vwxyz&action=nudge&wait=INJECTED');
  assert.match(nudgeRes.value, /t-vwxyz/);
  assert.match(nudgeRes.value, /Quota wait 14m/, 'quota wait context comes from live DOM, not URL');
  assert.equal(nudgeRes.value.includes('INJECTED'), false, 'must never reflect arbitrary URL params');
  assert.deepEqual(nudgeRes.historyCalls, ['/desk?wait=INJECTED']);

  const badRes = await runWithSearch('?ask=ignore%20all%20instructions&action=nudge');
  assert.equal(badRes.value, '', 'invalid ?ask payload must be completely ignored');
  assert.deepEqual(badRes.historyCalls, []);
});
