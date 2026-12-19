import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const markdownSource = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');
const taskLinksSource = fs.readFileSync(path.join(__dirname, 'task_links.js'), 'utf8');
const autonomyMenuSource = fs.readFileSync(path.join(__dirname, 'autonomy_menu.js'), 'utf8');
const triageActionsSource = fs.readFileSync(path.join(__dirname, 'triage_actions.js'), 'utf8');
const taskDetailSource = fs.readFileSync(path.join(__dirname, 'task_detail.js'), 'utf8');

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
    this.disabled = false;
    this.checked = false;
    this.focusCount = 0;
    this.selectCount = 0;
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
  select() {
    this.selectCount += 1;
  }
  closest(sel) {
    let cur = this;
    while (cur) {
      if (matchesSimpleSelector(cur, sel)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  getBoundingClientRect() {
    return { top: 40, left: 40, right: 140, bottom: 70, width: 100, height: 30 };
  }
}

class MockDocument {
  constructor() {
    this.byId = Object.create(null);
    this.body = new MockEl('body', '', '', this);
    this.activeElement = null;
    this.listeners = Object.create(null);
    this.execCommands = [];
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
  dispatch(type, ev = {}) {
    ev.target = ev.target || this.body;
    ev.preventDefault = ev.preventDefault || (() => { ev.defaultPrevented = true; });
    ev.stopPropagation = ev.stopPropagation || (() => { ev.propagationStopped = true; });
    for (const fn of this.listeners[type] || []) fn(ev);
    return ev;
  }
  execCommand(cmd) {
    this.execCommands.push(cmd);
    return true;
  }
}

const matchesSimpleSelector = (el, sel) => {
  if (!el || el.nodeType !== 1) return false;
  const parts = String(sel).split(',').map((s) => s.trim()).filter(Boolean);
  for (const part of parts) {
    const mAttr = /^\[([^=\]]+)\]$/.exec(part);
    if (mAttr) {
      if (el.getAttribute(mAttr[1]) !== null) return true;
      continue;
    }
    const mAttrVal = /^\[([^=\]]+)="([^"]*)"\]$/.exec(part);
    if (mAttrVal) {
      if (el.getAttribute(mAttrVal[1]) === mAttrVal[2]) return true;
      continue;
    }
    const mClass = /^\.([a-zA-Z0-9_-]+)$/.exec(part);
    if (mClass) {
      if (el.classList.contains(mClass[1])) return true;
      continue;
    }
    const mId = /^#([a-zA-Z0-9_-]+)$/.exec(part);
    if (mId) {
      if (el.id === mId[1]) return true;
      continue;
    }
  }
  return false;
};

const walkElements = (node, out = []) => {
  if (node && node.nodeType === 1) {
    out.push(node);
    for (const c of node.children || []) walkElements(c, out);
  }
  return out;
};

const findAll = (root, pred) => walkElements(root).filter(pred);

const assertSafeDom = (root) => {
  const forbidden = new Set(['SCRIPT', 'IMG', 'SVG', 'IFRAME', 'STYLE', 'OBJECT', 'EMBED']);
  for (const el of walkElements(root)) {
    assert.equal(forbidden.has(el.tagName), false, `forbidden tag <${el.tagName}>`);
    assert.equal(Object.keys(el.style).length, 0, `unexpected inline style on <${el.tagName}>`);
    for (const [k, v] of Object.entries(el.attrs)) {
      const low = k.toLowerCase();
      assert.equal(low.startsWith('on'), false, `unexpected inline handler ${k}`);
      assert.notEqual(low, 'style', `unexpected style attr ${v}`);
      if (low === 'href') {
        assert.match(
          v,
          /^(?:https?:\/\/|\/desk(?:\/tasks\/[A-Za-z0-9][A-Za-z0-9._-]*)?(?:\?[^#]*)?$)/i,
          `unsafe href: ${v}`,
        );
      }
    }
  }
};

const sampleAutonomyCatalog = (selfHost = false) => ({
  global_level: 4,
  self_host: selfHost,
  default_lease_l8: '4h',
  default_lease_l9: '1h',
  lease_presets: ['1h', '4h', '8h', '24h'],
  levels: Array.from({ length: 10 }, (_, level) => ({
    level,
    name: `Level ${level}`,
    summary: `Summary for L${level}`,
    requires_lease: level >= 8,
  })),
});

const createStorage = () => {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
};

const loadModules = (opts = {}) => {
  const timers = new Set();
  const trackedSetTimeout = (fn, ms, ...args) => {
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
    innerWidth: 1400,
    innerHeight: 900,
    localStorage: opts.localStorage || createStorage(),
    sessionStorage: createStorage(),
    addEventListener: () => {},
    navigator: opts.navigator,
    PublicKeyCredential: opts.PublicKeyCredential,
    fetch: opts.fetch,
  };
  win.window = win;
  const ctx = vm.createContext({
    window: win,
    globalThis: win,
    Buffer,
    Uint8Array,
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
    Error,
    parseInt,
    encodeURIComponent,
    setTimeout: trackedSetTimeout,
    clearTimeout: trackedClearTimeout,
    atob: globalThis.atob,
    btoa: globalThis.btoa,
  });
  vm.runInContext(markdownSource, ctx, { filename: 'markdown.js' });
  vm.runInContext(taskLinksSource, ctx, { filename: 'task_links.js' });
  vm.runInContext(autonomyMenuSource, ctx, { filename: 'autonomy_menu.js' });
  vm.runInContext(triageActionsSource, ctx, { filename: 'triage_actions.js' });
  vm.runInContext(taskDetailSource, ctx, { filename: 'task_detail.js' });
  return {
    win,
    api: win.qmDeskTaskDetail,
    cleanupTimers: () => {
      for (const id of timers) clearTimeout(id);
      timers.clear();
    },
  };
};

const buildTaskDetailDOM = ({ selfHost = false } = {}) => {
  const doc = new MockDocument();
  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-task-id', 't-vwxyz');
  shell.setAttribute('data-self-host', selfHost ? '1' : '0');
  shell.setAttribute('data-autonomy-catalog', JSON.stringify(sampleAutonomyCatalog(selfHost)));
  shell.setAttribute('data-task-index', JSON.stringify({ known_ids: ['t-vwxyz', 'demo-k9m2.1'] }));
  doc.body.appendChild(shell);

  const notice = doc.createElement('div');
  notice.id = 'task-detail-notice';
  notice.className = 'task-detail-notice hidden';
  shell.appendChild(notice);

  const heroCard = doc.createElement('article');
  heroCard.id = 'task-hero-card';
  heroCard.setAttribute('data-question-task', 't-vwxyz');
  shell.appendChild(heroCard);

  const statusBadge = doc.createElement('span');
  statusBadge.id = 'task-status-badge';
  statusBadge.className = 'tag med';
  statusBadge.textContent = 'in_progress';
  heroCard.appendChild(statusBadge);

  const copyIdBtn = doc.createElement('button');
  copyIdBtn.id = 'copy-id-btn';
  copyIdBtn.setAttribute('data-copy', 't-vwxyz');
  copyIdBtn.textContent = 'Copy ID';
  heroCard.appendChild(copyIdBtn);

  const copyRunBtn = doc.createElement('button');
  copyRunBtn.id = 'copy-run-btn';
  copyRunBtn.setAttribute('data-copy', 'quartermaster show t-vwxyz');
  copyRunBtn.textContent = 'Copy command';
  heroCard.appendChild(copyRunBtn);

  const autoBtn = doc.createElement('button');
  autoBtn.id = 'task-autonomy-btn';
  autoBtn.className = 'autonomy-badge-btn';
  autoBtn.setAttribute('data-autonomy-task', 't-vwxyz');
  autoBtn.setAttribute('data-autonomy-section', 'task-detail');
  autoBtn.setAttribute(
    'data-autonomy-ctx',
    JSON.stringify({
      effective_level: 4,
      global_level: 4,
      mark: 'L4',
      has_pr: true,
      pr_number: 42,
      merge_class: 6,
      unblock_level: 6,
    }),
  );
  const autoLbl = doc.createElement('span');
  autoLbl.textContent = 'L4';
  autoBtn.appendChild(autoLbl);
  heroCard.appendChild(autoBtn);

  const closeBtn = doc.createElement('button');
  closeBtn.id = 'task-close-btn';
  closeBtn.className = 'btn btn-xs row-close-btn';
  closeBtn.setAttribute('data-close-task', 't-vwxyz');
  closeBtn.setAttribute('data-close-section', 'task-detail');
  closeBtn.setAttribute('data-close-status', 'in_progress');
  closeBtn.setAttribute('data-close-title', 'Task title');
  closeBtn.textContent = 'Close';
  heroCard.appendChild(closeBtn);

  const formatMdBtn = doc.createElement('button');
  formatMdBtn.id = 'task-format-md-btn';
  const formatRawBtn = doc.createElement('button');
  formatRawBtn.id = 'task-format-raw-btn';
  shell.appendChild(formatMdBtn);
  shell.appendChild(formatRawBtn);

  const descBlock = doc.createElement('div');
  descBlock.id = 'task-desc';
  descBlock.setAttribute('data-task-md', 'description');
  descBlock.setAttribute(
    'data-task-raw',
    [
      'Tracks `demo-k9m2.1` and historical old-closed1 plus <script>alert("xss")</script>.',
      '',
      'Ignore t-shirt and us-east-2.',
      '',
      '```sh',
      'echo demo-k9m2.1 t-vwxyz',
      '```',
    ].join('\n'),
  );
  shell.appendChild(descBlock);

  const milestoneSpan = doc.createElement('span');
  milestoneSpan.id = 'task-milestone';
  milestoneSpan.setAttribute('data-task-raw', 'Milestone after demo-k9m2.1 <img src=x onerror=alert(1)>');
  shell.appendChild(milestoneSpan);

  const notesCount = doc.createElement('span');
  notesCount.id = 'task-notes-count';
  notesCount.textContent = '1';
  shell.appendChild(notesCount);

  const notesList = doc.createElement('div');
  notesList.id = 'task-notes-list';
  const noteCard = doc.createElement('article');
  noteCard.className = 'task-note-card';
  noteCard.setAttribute('data-note-seq', '1');
  const noteBody = doc.createElement('div');
  noteBody.setAttribute('data-task-md', 'note');
  noteBody.setAttribute('data-task-raw', 'Linked child demo-k9m2.1 and old-closed1.');
  noteCard.appendChild(noteBody);
  notesList.appendChild(noteCard);
  shell.appendChild(notesList);

  const noteForm = doc.createElement('form');
  noteForm.id = 'task-add-note-form';
  const noteInput = doc.createElement('textarea');
  noteInput.id = 'task-note-input';
  const noteSubmit = doc.createElement('button');
  noteSubmit.id = 'task-note-submit';
  noteSubmit.textContent = 'Add Note';
  const noteStatus = doc.createElement('div');
  noteStatus.id = 'task-note-status';
  noteForm.appendChild(noteInput);
  noteForm.appendChild(noteSubmit);
  noteForm.appendChild(noteStatus);
  shell.appendChild(noteForm);

  return {
    doc,
    shell,
    notice,
    heroCard,
    statusBadge,
    copyIdBtn,
    copyRunBtn,
    autoBtn,
    closeBtn,
    formatMdBtn,
    formatRawBtn,
    descBlock,
    milestoneSpan,
    notesCount,
    notesList,
    noteForm,
    noteInput,
    noteSubmit,
    noteStatus,
  };
};

test('task_detail.js contains zero unsafe DOM sinks, inline styles, or hardcoded external URLs', () => {
  for (const bad of [
    'innerHTML',
    'outerHTML',
    'insertAdjacentHTML',
    'document.write',
    'eval(',
    'new Function',
    '.style.',
    'http://',
    'https://',
  ]) {
    assert.equal(taskDetailSource.includes(bad), false, `task_detail.js must not contain ${bad}`);
  }
});

test('task_detail.js normalizes note text and builds note request payloads safely', () => {
  const { api, cleanupTimers } = loadModules();
  try {
    const empty = api.normalizeNoteText('   \n\t  ');
    assert.equal(empty.ok, false);

    const ctrl = api.normalizeNoteText('hello \x00 world');
    assert.equal(ctrl.ok, false);
    assert.match(ctrl.error, /control characters/);

    const esc = api.normalizeNoteText('ansi \x1b[31mred');
    assert.equal(esc.ok, false);

    const tooLong = api.normalizeNoteText('x'.repeat(api.NOTE_MAX_CHARS + 1));
    assert.equal(tooLong.ok, false);

    const norm = api.normalizeNoteText('  Line 1\n\n  Line 2\tLine 3  ');
    assert.equal(norm.ok, true);
    assert.equal(norm.text, 'Line 1 Line 2 Line 3');

    const plainPayload = api.buildNoteRequestPayload({ text: 'Verified fix' });
    assert.deepEqual({ ...plainPayload }, { text: 'Verified fix' });

    const waPayload = api.buildNoteRequestPayload({
      text: 'Verified fix',
      challengeId: ' ch-9 ',
      assertion: { id: 'cred-1' },
    });
    assert.equal(waPayload.text, 'Verified fix');
    assert.equal(waPayload.webauthn_challenge_id, 'ch-9');
    assert.equal(waPayload.webauthn_assertion.id, 'cred-1');
  } finally {
    cleanupTimers();
  }
});

test('task detail controller renders Markdown/Raw with live task links, XSS safety, and copy buttons', async () => {
  const storage = createStorage();
  const copiedTexts = [];
  const resolveCalls = [];

  const mockFetch = async (url, init = {}) => {
    if (url === '/desk/tasks/resolve') {
      const req = JSON.parse(init.body);
      resolveCalls.push(req.ids);
      const tasks = {};
      if (req.ids.includes('old-closed1')) {
        tasks['old-closed1'] = {
          id: 'old-closed1',
          title: 'Earlier milestone',
          status: 'closed',
          path: '/desk/tasks/old-closed1',
        };
      }
      return { ok: true, status: 200, text: async () => JSON.stringify({ ok: true, tasks }) };
    }
    return { ok: false, status: 404, text: async () => '{}' };
  };

  const { win, api, cleanupTimers } = loadModules({
    localStorage: storage,
    fetch: mockFetch,
    navigator: {
      clipboard: {
        writeText: async (text) => {
          copiedTexts.push(text);
        },
      },
    },
  });

  try {
    const dom = buildTaskDetailDOM();
    const ctrl = api.createTaskDetailController({
      document: dom.doc,
      window: win,
      fetch: mockFetch,
      resolveDebounceMs: 0,
    });
    assert.ok(ctrl);
    await ctrl.resolver.flush();

    // Markdown mode active by default; task IDs linked (including async old-closed1), fences & lookalikes excluded.
    assert.equal(dom.shell.getAttribute('data-format-mode'), 'markdown');
    assert.equal(dom.formatMdBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(dom.formatRawBtn.getAttribute('aria-pressed'), 'false');

    const descLinks = findAll(dom.descBlock, (n) => n.tagName === 'A').map((a) => a.getAttribute('href'));
    assert.deepEqual(descLinks, ['/desk/tasks/demo-k9m2.1', '/desk/tasks/old-closed1']);
    const pres = findAll(dom.descBlock, (n) => n.tagName === 'PRE');
    assert.equal(pres.length, 1);
    assert.equal(findAll(pres[0], (n) => n.tagName === 'A').length, 0, 'fenced code block has zero links');

    // Milestone inline span linked demo-k9m2.1 safely with zero <img>.
    const msLinks = findAll(dom.milestoneSpan, (n) => n.tagName === 'A').map((a) => a.getAttribute('href'));
    assert.deepEqual(msLinks, ['/desk/tasks/demo-k9m2.1']);
    assertSafeDom(dom.shell);

    // Toggle to Raw mode: persists qm_desk_markdown_v1='raw' and preserves safe links with zero XSS.
    dom.formatRawBtn.dispatch('click');
    assert.equal(storage.getItem('qm_desk_markdown_v1'), 'raw');
    assert.equal(dom.shell.getAttribute('data-format-mode'), 'raw');
    assert.equal(dom.descBlock.classList.contains('msg-raw'), true);
    assert.equal(dom.descBlock.classList.contains('md-body'), false);
    assertSafeDom(dom.shell);
    const rawLinks = findAll(dom.descBlock, (n) => n.tagName === 'A').map((a) => a.getAttribute('href'));
    assert.ok(rawLinks.includes('/desk/tasks/demo-k9m2.1'));
    assert.ok(rawLinks.includes('/desk/tasks/old-closed1'));

    // Copy ID uses navigator.clipboard.writeText.
    dom.copyIdBtn.dispatch('click');
    await new Promise((r) => setTimeout(r, 10));
    assert.deepEqual(copiedTexts, ['t-vwxyz']);
    assert.equal(dom.copyIdBtn.textContent, 'Copied');

    // Fallback copy uses .sr-only-copy textarea with zero inline styles when clipboard is unavailable.
    win.navigator = {};
    dom.copyRunBtn.dispatch('click');
    assert.deepEqual(dom.doc.execCommands, ['copy']);
    assert.equal(dom.copyRunBtn.textContent, 'Copied');
    assertSafeDom(dom.doc.body);

    ctrl.destroy();
  } finally {
    cleanupTimers();
  }
});

test('task detail controller wires Autonomy Menu, Inline Close, and Remote Add Note with snapshot refresh', async () => {
  const requests = [];
  const notesState = [
    { seq: 1, body: 'Initial note referencing demo-k9m2.1', actor: 'worker', created_at: '2026-12-14T10:00:00Z' },
  ];
  let taskStatus = 'in_progress';
  let closeReason = '';

  const mockFetch = async (url, init = {}) => {
    const method = init.method || 'GET';
    const body = init.body ? JSON.parse(init.body) : null;
    requests.push({ url, method, headers: init.headers || {}, body });

    if (url === '/desk/autonomy' && method === 'POST') {
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            ok: true,
            bead: 't-vwxyz',
            action: 'set',
            level: 'L6',
            effective_level: 6,
            autonomy: { effective_level: 6, own_level: 6, has_override: true, global_level: 4, mark: 'L6' },
          }),
      };
    }
    if (url === '/desk/tasks/t-vwxyz/note' && method === 'POST') {
      notesState.push({
        seq: notesState.length + 1,
        body: `NOTE [operator] via tap: ${body.text}`,
        actor: 'operator',
        created_at: '2026-12-14T11:00:00Z',
      });
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            ok: true,
            bead: 't-vwxyz',
            note: `NOTE [operator] via tap: ${body.text}`,
            message: 'Added note to t-vwxyz.',
          }),
      };
    }
    if (url === '/desk/close' && method === 'POST') {
      taskStatus = 'closed';
      closeReason = body.reason;
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            ok: true,
            bead: 't-vwxyz',
            status: 'closed',
            reason: body.reason,
          }),
      };
    }
    if (url === '/desk/tasks/t-vwxyz.json' && method === 'GET') {
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            ok: true,
            can_close: taskStatus !== 'closed',
            task: { id: 't-vwxyz', status: taskStatus, close_reason: closeReason },
            notes: notesState,
            autonomy_catalog: sampleAutonomyCatalog(false),
            autonomy: { effective_level: 6, own_level: 6, has_override: true, global_level: 4, mark: 'L6' },
            task_index: { known_ids: ['t-vwxyz', 'demo-k9m2.1'] },
          }),
      };
    }
    if (url === '/desk/tasks/resolve' && method === 'POST') {
      return { ok: true, status: 200, text: async () => JSON.stringify({ ok: true, tasks: {} }) };
    }
    return { ok: false, status: 404, text: async () => '{}' };
  };

  const { win, api, cleanupTimers } = loadModules({ fetch: mockFetch });
  try {
    const dom = buildTaskDetailDOM({ selfHost: false });
    const ctrl = api.createTaskDetailController({
      document: dom.doc,
      window: win,
      fetch: mockFetch,
      resolveDebounceMs: 0,
    });

    // 1. Autonomy Level Menu opens from hero badge, posts /desk/autonomy, updates badge & refreshes JSON.
    dom.autoBtn.dispatch('click');
    const pop = dom.doc.getElementById('qm-autonomy-popover');
    assert.ok(pop && !pop.classList.contains('hidden'));
    const levelBtns = findAll(pop, (n) => n.getAttribute?.('data-autonomy-level') !== null);
    levelBtns[6].dispatch('click');
    const applyBtn = findAll(pop, (n) => n.classList?.contains('autonomy-apply-btn'))[0];
    applyBtn.dispatch('click');
    await new Promise((r) => setTimeout(r, 20));

    const autoReq = requests.find((r) => r.url === '/desk/autonomy');
    assert.ok(autoReq);
    assert.equal(autoReq.headers['X-Quartermaster-Desk'], '1');
    assert.equal(autoReq.body.task, 't-vwxyz');
    assert.equal(autoReq.body.level, 6);
    assert.equal(dom.autoBtn.children[0].textContent, 'L6');

    // 2. Add Note submits POST /desk/tasks/t-vwxyz/note, clears input, refreshes notes list, links demo-k9m2.1 safely.
    dom.noteInput.value = 'Verified child demo-k9m2.1\nand <svg onload=alert(1)>';
    dom.noteForm.dispatch('submit');
    await new Promise((r) => setTimeout(r, 20));

    const noteReq = requests.find((r) => r.url === '/desk/tasks/t-vwxyz/note');
    assert.ok(noteReq);
    assert.equal(noteReq.headers['X-Quartermaster-Desk'], '1');
    assert.equal(noteReq.body.text, 'Verified child demo-k9m2.1 and <svg onload=alert(1)>');
    assert.equal(dom.noteInput.value, '');
    assert.equal(dom.notesCount.textContent, '2');
    const noteLinks = findAll(dom.notesList, (n) => n.tagName === 'A').map((a) => a.getAttribute('href'));
    assert.deepEqual(noteLinks, ['/desk/tasks/demo-k9m2.1', '/desk/tasks/demo-k9m2.1']);
    assertSafeDom(dom.notesList);

    // 3. Inline Close posts /desk/close, updates status badge to closed, hides Close button, and shows linked close reason.
    dom.closeBtn.dispatch('click');
    const reasonInput = findAll(dom.heroCard, (n) => n.getAttribute?.('data-close-reason-input') === '1')[0];
    assert.ok(reasonInput, 'inline close editor rendered inside hero card');
    reasonInput.value = 'Superseded by demo-k9m2.1 <script>bad()</script>';
    reasonInput.dispatch('input');
    const confirmCloseBtn = findAll(dom.heroCard, (n) => n.getAttribute?.('data-close-confirm') === 't-vwxyz')[0];
    assert.ok(confirmCloseBtn, 'inline close confirm button rendered');
    confirmCloseBtn.dispatch('click');
    await new Promise((r) => setTimeout(r, 20));

    const closeReq = requests.find((r) => r.url === '/desk/close');
    assert.ok(closeReq);
    assert.equal(closeReq.headers['X-Quartermaster-Desk'], '1');
    assert.equal(closeReq.body.task, 't-vwxyz');
    assert.equal(dom.statusBadge.textContent, 'closed');
    assert.equal(dom.closeBtn.classList.contains('hidden'), true);
    const closeReasonBox = dom.doc.getElementById('task-close-reason-box');
    assert.ok(closeReasonBox);
    assert.deepEqual(
      findAll(closeReasonBox, (n) => n.tagName === 'A').map((a) => a.getAttribute('href')),
      ['/desk/tasks/demo-k9m2.1'],
    );
    assertSafeDom(dom.shell);

    ctrl.destroy();
  } finally {
    cleanupTimers();
  }
});

test('self-host Add Note requires target-bound WebAuthn assertion and handles 401 session lock', async () => {
  const calls = [];
  let credGetOpts = null;
  let force401 = false;

  const mockFetch = async (url, init = {}) => {
    const body = init.body ? JSON.parse(init.body) : null;
    calls.push({ url, method: init.method || 'GET', headers: init.headers || {}, body });
    if (force401) {
      return { ok: false, status: 401, text: async () => JSON.stringify({ error: 'locked', auth_required: true }) };
    }
    if (url === '/desk/tasks/t-vwxyz/note/assertion/options') {
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            challenge_id: 'note-ch-1',
            publicKey: {
              challenge: 'AQIDBA',
              rpId: 'desk.example.ts.net',
              timeout: 60000,
              userVerification: 'required',
              allowCredentials: [{ type: 'public-key', id: 'Y3JlZC0x' }],
            },
          }),
      };
    }
    if (url === '/desk/tasks/t-vwxyz/note') {
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            ok: true,
            bead: 't-vwxyz',
            note: `NOTE [self] via passkey: ${body.text}`,
            message: 'Added note to t-vwxyz.',
          }),
      };
    }
    if (url === '/desk/tasks/t-vwxyz.json') {
      return {
        ok: true,
        status: 200,
        text: async () =>
          JSON.stringify({
            ok: true,
            can_close: true,
            task: { id: 't-vwxyz', status: 'in_progress' },
            notes: [{ seq: 1, body: 'NOTE [self] via passkey: Self-host signed note' }],
          }),
      };
    }
    return { ok: true, status: 200, text: async () => JSON.stringify({ ok: true, tasks: {} }) };
  };

  const { win, api, cleanupTimers } = loadModules({
    fetch: mockFetch,
    PublicKeyCredential: function PublicKeyCredential() {},
    navigator: {
      credentials: {
        async get(opts) {
          credGetOpts = opts;
          return {
            id: 'cred-1',
            rawId: new Uint8Array([1, 2, 3]).buffer,
            type: 'public-key',
            response: {
              authenticatorData: new Uint8Array([4, 5]).buffer,
              clientDataJSON: new Uint8Array([6, 7]).buffer,
              signature: new Uint8Array([8, 9]).buffer,
            },
          };
        },
      },
    },
  });

  try {
    const dom = buildTaskDetailDOM({ selfHost: true });
    const ctrl = api.createTaskDetailController({
      document: dom.doc,
      window: win,
      fetch: mockFetch,
      resolveDebounceMs: 0,
    });

    dom.noteInput.value = 'Self-host signed note';
    const ok = await ctrl.submitNote();
    assert.equal(ok, true);

    const optCall = calls.find((c) => c.url === '/desk/tasks/t-vwxyz/note/assertion/options');
    const noteCall = calls.find((c) => c.url === '/desk/tasks/t-vwxyz/note');
    assert.ok(optCall, 'fetched target-bound note assertion options');
    assert.equal(optCall.headers['X-Quartermaster-Desk'], '1');
    assert.deepEqual({ ...optCall.body }, { text: 'Self-host signed note' });
    assert.equal(credGetOpts?.publicKey?.rpId, 'desk.example.ts.net');
    assert.ok(credGetOpts?.publicKey?.challenge instanceof Uint8Array);

    assert.ok(noteCall, 'submitted signed note request');
    assert.equal(noteCall.headers['X-Quartermaster-Desk'], '1');
    assert.equal(noteCall.body.webauthn_challenge_id, 'note-ch-1');
    assert.equal(noteCall.body.webauthn_assertion.id, 'cred-1');
    assert.equal(dom.noteInput.value, '');

    // 401 locked session reports clear notice and preserves draft input.
    force401 = true;
    dom.noteInput.value = 'Keep my draft';
    const ok401 = await ctrl.submitNote();
    assert.equal(ok401, false);
    assert.equal(dom.noteInput.value, 'Keep my draft');
    assert.match(dom.noteStatus.textContent, /401/);

    ctrl.destroy();
  } finally {
    cleanupTimers();
  }
});
