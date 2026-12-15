import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const sidebarSource = fs.readFileSync(path.join(__dirname, 'sidebar.js'), 'utf8');
const cssSource = fs.readFileSync(path.join(__dirname, 'inbox.css'), 'utf8');
const markdownSource = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');
const keybindsSource = fs.readFileSync(path.join(__dirname, 'keybinds.js'), 'utf8');
const filtersSource = fs.readFileSync(path.join(__dirname, 'filters.js'), 'utf8');
const autonomyMenuSource = fs.readFileSync(path.join(__dirname, 'autonomy_menu.js'), 'utf8');
const triageActionsSource = fs.readFileSync(path.join(__dirname, 'triage_actions.js'), 'utf8');
const deskSource = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

const loadSidebarModule = () => {
  const sandbox = { window: {}, globalThis: null, console };
  sandbox.globalThis = sandbox;
  vm.runInNewContext(sidebarSource, sandbox, { filename: 'sidebar.js' });
  assert.ok(sandbox.window.qmDeskSidebar, 'sidebar.js must export window.qmDeskSidebar');
  return sandbox.window.qmDeskSidebar;
};

class MockClassList {
  constructor(el) {
    this.el = el;
    this.set = new Set();
  }
  _sync() {
    this.el._className = [...this.set].join(' ');
  }
  setFromString(s) {
    this.set = new Set(String(s || '').split(/\s+/).filter(Boolean));
    this._sync();
  }
  add(...cs) {
    for (const c of cs) {
      if (c) this.set.add(c);
    }
    this._sync();
  }
  remove(...cs) {
    for (const c of cs) this.set.delete(c);
    this._sync();
  }
  contains(c) {
    return this.set.has(c);
  }
  toggle(c, force) {
    if (force === undefined) {
      if (this.set.has(c)) {
        this.set.delete(c);
        this._sync();
        return false;
      }
      this.set.add(c);
      this._sync();
      return true;
    }
    if (force) this.set.add(c);
    else this.set.delete(c);
    this._sync();
    return Boolean(force);
  }
}

class MockEl {
  constructor(tag, doc) {
    this.tagName = String(tag).toUpperCase();
    this.nodeType = 1;
    this.ownerDocument = doc;
    this.children = [];
    this.childNodes = this.children;
    this.parentNode = null;
    this.attrs = new Map();
    this.listeners = Object.create(null);
    this.classList = new MockClassList(this);
    this._className = '';
    this._id = '';
    this._text = '';
    this.value = '';
    this.disabled = false;
    this.hidden = false;
    this.checked = false;
    this.open = false;
    this.inert = false;
    this.selectionStart = 0;
    this.selectionEnd = 0;
    this.scrollTop = 0;
    this.scrollHeight = 400;
    this.clientHeight = 400;
    this.scrollCalls = [];
    this.focusCount = 0;
  }
  get id() {
    return this._id;
  }
  set id(v) {
    if (this._id && this.ownerDocument?.byId.get(this._id) === this) {
      this.ownerDocument.byId.delete(this._id);
    }
    this._id = String(v || '');
    if (this._id && this.ownerDocument) this.ownerDocument.byId.set(this._id, this);
  }
  get className() {
    return this._className;
  }
  set className(v) {
    this.classList.setFromString(v);
  }
  get textContent() {
    if (this.children.length === 0) return this._text;
    return this.children.map((c) => c.textContent).join('');
  }
  set textContent(v) {
    this.children.length = 0;
    this._text = String(v ?? '');
  }
  get firstChild() {
    return this.children[0] || null;
  }
  setAttribute(k, v) {
    const val = String(v);
    if (k === 'id') this.id = val;
    else if (k === 'class') this.className = val;
    else if (k === 'hidden') this.hidden = true;
    else this.attrs.set(k, val);
  }
  getAttribute(k) {
    if (k === 'id') return this._id || null;
    if (k === 'class') return this._className || null;
    if (k === 'hidden') return this.hidden ? '' : null;
    return this.attrs.has(k) ? this.attrs.get(k) : null;
  }
  removeAttribute(k) {
    if (k === 'hidden') this.hidden = false;
    else this.attrs.delete(k);
  }
  appendChild(c) {
    if (c && c.parentNode && c.parentNode !== this) {
      c.parentNode.removeChild(c);
    }
    if (c && c.nodeType === 1) c.parentNode = this;
    this.children.push(c);
    return c;
  }
  removeChild(c) {
    const idx = this.children.indexOf(c);
    if (idx >= 0) {
      this.children.splice(idx, 1);
      if (c && c.nodeType === 1) c.parentNode = null;
    }
    return c;
  }
  insertBefore(node, ref) {
    const idx = this.children.indexOf(ref);
    if (idx < 0) return this.appendChild(node);
    if (node && node.nodeType === 1) node.parentNode = this;
    this.children.splice(idx, 0, node);
    return node;
  }
  addEventListener(type, fn) {
    (this.listeners[type] ||= []).push(fn);
  }
  removeEventListener(type, fn) {
    const list = this.listeners[type];
    if (!list) return;
    const idx = list.indexOf(fn);
    if (idx >= 0) list.splice(idx, 1);
  }
  dispatch(type, ev = {}) {
    ev.target ??= this;
    ev.currentTarget = this;
    ev.preventDefault ??= () => {
      ev.defaultPrevented = true;
    };
    for (const fn of [...(this.listeners[type] || [])]) fn(ev);
    return ev;
  }
  click(extra = {}) {
    return this.dispatch('click', { button: 0, ...extra });
  }
  focus() {
    this.focusCount += 1;
    if (this.ownerDocument) this.ownerDocument.activeElement = this;
  }
  scrollIntoView(opts) {
    this.scrollCalls.push(opts || {});
  }
  querySelectorAll(sel) {
    return queryInTree(this, sel);
  }
  closest(sel) {
    let cur = this;
    while (cur) {
      if (matchesSelector(cur, sel)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
}

const matchesSingleSelector = (el, sel) => {
  if (!el || el.nodeType !== 1) return false;
  const s = sel.trim();
  if (!s) return false;
  if (s.includes(' ')) {
    const parts = s.split(/\s+/);
    const leaf = parts[parts.length - 1];
    if (!matchesSingleSelector(el, leaf)) return false;
    let anc = el.parentNode;
    for (let i = parts.length - 2; i >= 0; i -= 1) {
      let found = false;
      while (anc) {
        if (matchesSingleSelector(anc, parts[i])) {
          found = true;
          anc = anc.parentNode;
          break;
        }
        anc = anc.parentNode;
      }
      if (!found) return false;
    }
    return true;
  }
  if (s === 'a[href^="#"]') {
    return el.tagName === 'A' && String(el.getAttribute('href') || '').startsWith('#');
  }
  const hrefMatch = s.match(/^a\[href="([^"]+)"\]$/);
  if (hrefMatch) {
    return el.tagName === 'A' && el.getAttribute('href') === hrefMatch[1];
  }
  const attrEq = s.match(/^\[([a-z0-9_-]+)="([^"]+)"\]$/i);
  if (attrEq) {
    return el.getAttribute(attrEq[1]) === attrEq[2];
  }
  if (s.startsWith('[') && s.endsWith(']')) {
    return el.getAttribute(s.slice(1, -1)) !== null;
  }
  if (s.startsWith('.')) {
    return el.classList.contains(s.slice(1));
  }
  if (s.startsWith('#')) {
    return el.id === s.slice(1);
  }
  return el.tagName === s.toUpperCase();
};

const matchesSelector = (el, sel) =>
  String(sel || '')
    .split(',')
    .some((part) => matchesSingleSelector(el, part));

const queryInTree = (root, sel) => {
  const out = [];
  const walk = (node) => {
    for (const c of node.children || []) {
      if (c.nodeType === 1) {
        if (matchesSelector(c, sel)) out.push(c);
        walk(c);
      }
    }
  };
  walk(root);
  return out;
};

class MockDoc {
  constructor() {
    this.byId = new Map();
    this.listeners = Object.create(null);
    this.activeElement = null;
    this.visibilityState = 'visible';
    this.body = new MockEl('body', this);
  }
  createElement(tag) {
    return new MockEl(tag, this);
  }
  createTextNode(text) {
    return { nodeType: 3, textContent: String(text ?? '') };
  }
  getElementById(id) {
    return this.byId.get(id) || null;
  }
  addEventListener(type, fn) {
    (this.listeners[type] ||= []).push(fn);
  }
  removeEventListener(type, fn) {
    const list = this.listeners[type];
    if (!list) return;
    const idx = list.indexOf(fn);
    if (idx >= 0) list.splice(idx, 1);
  }
  dispatch(type, ev = {}) {
    ev.target ??= this.activeElement || this.body;
    ev.preventDefault ??= () => {
      ev.defaultPrevented = true;
    };
    for (const fn of [...(this.listeners[type] || [])]) fn(ev);
    return ev;
  }
  querySelectorAll(sel) {
    return queryInTree(this.body, sel);
  }
}

const makeStorage = (initial = {}) => {
  const map = new Map(Object.entries(initial));
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
    dump: () => Object.fromEntries(map.entries()),
  };
};

const makeThrowingStorage = () => ({
  getItem() {
    throw new Error('storage disabled');
  },
  setItem() {
    throw new Error('storage disabled');
  },
  removeItem() {
    throw new Error('storage disabled');
  },
});

const buildSidebarHarness = ({
  width = 1440,
  reducedMotion = false,
  initialHash = '',
  initialLayout = 'split',
  initialTab = 'inbox',
  storage = makeStorage(),
  counts = {
    prompts: 1,
    questions: 2,
    parked: 0,
    plans: 1,
    proposals: 0,
    ready: 1,
    inProgress: 3,
    stale: 1,
    delegations: 2,
    fleet: 4,
  },
} = {}) => {
  const doc = new MockDoc();
  let curWidth = width;
  let curReducedMotion = reducedMotion;
  const mqlListeners = new Set();
  const winListeners = Object.create(null);
  const historyCalls = [];

  const win = {
    innerWidth: curWidth,
    location: { pathname: '/desk', search: '', hash: initialHash },
    localStorage: storage,
    sessionStorage: makeStorage(),
    history: {
      replaceState(_st, _title, nextUrl) {
        historyCalls.push(String(nextUrl));
        const hashIdx = String(nextUrl).indexOf('#');
        win.location.hash = hashIdx >= 0 ? String(nextUrl).slice(hashIdx) : '';
      },
    },
    matchMedia(query) {
      if (String(query).includes('prefers-reduced-motion')) {
        return {
          get matches() {
            return curReducedMotion;
          },
          addEventListener() {},
          removeEventListener() {},
        };
      }
      return {
        get matches() {
          return curWidth >= 1360;
        },
        addEventListener(type, fn) {
          if (type === 'change') mqlListeners.add(fn);
        },
        removeEventListener(type, fn) {
          if (type === 'change') mqlListeners.delete(fn);
        },
      };
    },
    addEventListener(type, fn) {
      (winListeners[type] ||= []).push(fn);
    },
    removeEventListener(type, fn) {
      const list = winListeners[type];
      if (!list) return;
      const idx = list.indexOf(fn);
      if (idx >= 0) list.splice(idx, 1);
    },
    setWidth(nextWidth) {
      curWidth = nextWidth;
      win.innerWidth = nextWidth;
      for (const fn of [...mqlListeners]) fn({ matches: curWidth >= 1360 });
      for (const fn of [...(winListeners.resize || [])]) fn({});
    },
    setReducedMotion(val) {
      curReducedMotion = Boolean(val);
    },
    triggerHashChange(nextHash) {
      win.location.hash = nextHash;
      for (const fn of [...(winListeners.hashchange || [])]) fn({});
    },
  };

  const header = doc.createElement('header');
  header.className = 'app-header';
  const toggleBtn = doc.createElement('button');
  toggleBtn.id = 'qm-sidebar-toggle';
  toggleBtn.className = 'btn btn-sm sidebar-toggle';
  toggleBtn.setAttribute('aria-expanded', 'false');
  toggleBtn.setAttribute('aria-controls', 'qm-sidebar');
  const toggleBadge = doc.createElement('span');
  toggleBadge.id = 'qm-sidebar-toggle-badge';
  toggleBadge.className = 'sidebar-toggle-badge';
  const initNeedsYou = counts.prompts + counts.questions + counts.plans + counts.proposals + counts.ready;
  toggleBadge.textContent = String(initNeedsYou);
  if (initNeedsYou === 0) toggleBadge.classList.add('hidden');
  toggleBtn.appendChild(toggleBadge);
  header.appendChild(toggleBtn);
  doc.body.appendChild(header);

  const workspace = doc.createElement('div');
  workspace.id = 'qm-workspace';
  workspace.className = 'qm-workspace';
  const backdrop = doc.createElement('div');
  backdrop.id = 'qm-sidebar-backdrop';
  backdrop.className = 'qm-sidebar-backdrop';
  backdrop.hidden = true;
  workspace.appendChild(backdrop);

  const sidebar = doc.createElement('aside');
  sidebar.id = 'qm-sidebar';
  sidebar.className = 'qm-sidebar';
  const closeBtn = doc.createElement('button');
  closeBtn.id = 'qm-sidebar-close';
  closeBtn.className = 'btn btn-xs qm-sidebar-close';
  sidebar.appendChild(closeBtn);

  const nav = doc.createElement('nav');
  nav.id = 'qm-sidebar-nav';
  nav.className = 'qm-sidebar-nav';
  const linkSpecs = [
    ['qm-desk-pill', 'qm-desk-pill-state', '#desk', 'Desk', 'Live', 'pill desk-pill qm-nav-item live'],
    ['qm-prompts-pill', 'qm-prompts-count', '#prompts', 'Prompts', String(counts.prompts), counts.prompts > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
    ['qm-questions-pill', 'qm-questions-count', '#questions', 'Questions', String(counts.questions), counts.questions > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
    ['qm-parked-pill', 'qm-parked-count', '#parked', 'Parked', String(counts.parked), counts.parked === 0 ? 'pill qm-nav-item hidden' : 'pill qm-nav-item'],
    ['qm-plans-pill', 'qm-plans-count', '#plans', 'Plans', String(counts.plans), counts.plans > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
    ['qm-proposals-pill', 'qm-proposals-count', '#proposals', 'Proposals', String(counts.proposals), counts.proposals > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
    ['qm-ready-pill', 'qm-ready-count', '#ready', 'Ready to Merge', String(counts.ready), counts.ready > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
    ['qm-in-progress-pill', 'qm-in-progress-count', '#in-progress', 'In Progress', String(counts.inProgress), counts.inProgress > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
    ['qm-stale-pill', 'qm-stale-count', '#stale-triage', 'Stale / Triage', String(counts.stale), counts.stale > 0 ? 'pill qm-nav-item has-warn' : 'pill qm-nav-item'],
    ['qm-delegations-pill', 'qm-delegations-count', '#delegations', 'Delegations', String(counts.delegations), counts.delegations > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
    ['qm-fleet-pill', 'qm-fleet-count', '#fleet', 'Fleet', String(counts.fleet), counts.fleet > 0 ? 'pill qm-nav-item has' : 'pill qm-nav-item'],
  ];
  const links = Object.create(null);
  for (const [pillId, countId, href, label, countText, cls] of linkSpecs) {
    const a = doc.createElement('a');
    a.id = pillId;
    a.className = cls;
    a.setAttribute('href', href);
    const lbl = doc.createElement('span');
    lbl.className = 'qm-nav-label';
    lbl.textContent = label;
    const n = doc.createElement('span');
    n.id = countId;
    n.className = 'n';
    n.textContent = countText;
    a.appendChild(lbl);
    a.appendChild(n);
    nav.appendChild(a);
    links[href] = a;
  }
  sidebar.appendChild(nav);
  workspace.appendChild(sidebar);

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.className = 'qm-shell';
  shell.setAttribute('data-layout', initialLayout);
  shell.setAttribute('data-active-tab', initialTab);
  const sections = Object.create(null);
  for (const id of [
    'desk',
    'prompts',
    'questions',
    'plans',
    'proposals',
    'ready',
    'delegations',
    'in-progress',
    'stale-triage',
    'fleet',
  ]) {
    const sec = doc.createElement('section');
    sec.id = id;
    shell.appendChild(sec);
    sections[`#${id}`] = sec;
  }
  const parkedDetails = doc.createElement('details');
  parkedDetails.id = 'parked';
  parkedDetails.open = false;
  sections['#questions'].appendChild(parkedDetails);
  sections['#parked'] = parkedDetails;

  workspace.appendChild(shell);
  doc.body.appendChild(workspace);

  let currentTab = initialTab;
  let currentLayout = initialLayout;
  let layoutChangeCount = 0;
  const tabHistory = [];
  const layoutHistory = [];

  const setTab = (tab) => {
    currentTab = tab;
    tabHistory.push(tab);
    shell.setAttribute('data-active-tab', tab);
  };
  const setLayout = (mode) => {
    currentLayout = mode;
    layoutHistory.push(mode);
    shell.setAttribute('data-layout', mode);
  };
  const getLayout = () => currentLayout;
  const onLayoutChange = () => {
    layoutChangeCount += 1;
  };

  const api = loadSidebarModule();
  const controller = api.createSidebarController({
    window: win,
    document: doc,
    storage,
    setTab,
    setLayout,
    getLayout,
    onLayoutChange,
  });

  return {
    api,
    controller,
    win,
    doc,
    workspace,
    sidebar,
    nav,
    toggleBtn,
    toggleBadge,
    closeBtn,
    backdrop,
    shell,
    links,
    sections,
    parkedDetails,
    historyCalls,
    tabHistory,
    layoutHistory,
    setTab,
    setLayout,
    getCurrentTab: () => currentTab,
    getCurrentLayout: () => currentLayout,
    getLayoutChangeCount: () => layoutChangeCount,
  };
};

const flushMicrotasks = async (n = 10) => {
  for (let i = 0; i < n; i += 1) await Promise.resolve();
};

// --- Pure Helper Tests ---

test('sidebar.js exports all 11 workspace sections with exact live IDs and pure helpers', () => {
  const api = loadSidebarModule();
  assert.equal(api.DESKTOP_BREAKPOINT, 1360);
  assert.equal(api.SIDEBAR_STORAGE_KEY, 'qm_desk_sidebar_v1');
  assert.equal(api.SECTIONS.length, 11);

  const ids = Array.from(api.SECTIONS, (s) => s.id);
  assert.deepEqual(ids, [
    'desk',
    'prompts',
    'questions',
    'parked',
    'plans',
    'proposals',
    'ready',
    'in-progress',
    'stale-triage',
    'delegations',
    'fleet',
  ]);
  assert.equal(api.SECTIONS[0].pillId, 'qm-desk-pill');
  assert.equal(api.SECTIONS[0].countId, 'qm-desk-pill-state');
  assert.equal(api.SECTIONS[7].pillId, 'qm-in-progress-pill');
  assert.equal(api.SECTIONS[7].countId, 'qm-in-progress-count');
  assert.equal(api.SECTIONS[8].pillId, 'qm-stale-pill');
  assert.equal(api.SECTIONS[8].countId, 'qm-stale-count');
  assert.equal(api.SECTIONS[9].pillId, 'qm-delegations-pill');
  assert.equal(api.SECTIONS[9].countId, 'qm-delegations-count');
  assert.equal(api.SECTIONS[10].pillId, 'qm-fleet-pill');
  assert.equal(api.SECTIONS[10].countId, 'qm-fleet-count');

  // Preference normalization and storage fallback.
  assert.equal(api.normalizeSidebarPref(null), 'open');
  assert.equal(api.normalizeSidebarPref('garbage'), 'open');
  assert.equal(api.normalizeSidebarPref('collapsed'), 'collapsed');
  assert.equal(api.normalizeSidebarPref('false'), 'collapsed');
  assert.equal(api.normalizeSidebarPref('open'), 'open');

  const st = makeStorage();
  assert.equal(api.loadSidebarPref(st), 'open');
  api.saveSidebarPref(st, 'collapsed');
  assert.equal(api.loadSidebarPref(st), 'collapsed');
  assert.equal(api.loadSidebarPref(makeThrowingStorage()), 'open');
  assert.equal(api.saveSidebarPref(makeThrowingStorage(), 'collapsed'), 'collapsed');

  // Section-to-tab & hidden-pane layout mapping.
  assert.equal(api.sectionTabForHref('#desk'), 'desk');
  assert.equal(api.sectionTabForHref('#questions'), 'inbox');
  assert.equal(api.sectionTabForHref('#parked'), 'inbox');
  assert.equal(api.sectionTabForHref('#ready'), 'inbox');
  assert.equal(api.sectionTabForHref('#delegations'), 'fleet');
  assert.equal(api.sectionTabForHref('#stale-triage'), 'fleet');
  assert.equal(api.sectionTabForHref('#unknown'), '');
  assert.equal(api.sectionTabForHref('javascript:alert(1)'), '');

  assert.equal(api.requiredLayoutForSection('#desk', 'inbox'), 'split');
  assert.equal(api.requiredLayoutForSection('#desk', 'chat'), null);
  assert.equal(api.requiredLayoutForSection('#desk', 'split'), null);
  assert.equal(api.requiredLayoutForSection('#questions', 'chat'), 'split');
  assert.equal(api.requiredLayoutForSection('#fleet', 'chat'), 'split');
  assert.equal(api.requiredLayoutForSection('#fleet', 'inbox'), null);
  assert.equal(api.requiredLayoutForSection('#prompts', 'inbox'), null);

  // Needs-you total excludes parked_questions and clamps bad numbers.
  assert.equal(
    api.computeNeedsYouCount({
      prompts: 1,
      questions: 2,
      parked_questions: 9,
      plans: 3,
      proposals: 1,
      ready_to_merge: 2,
    }),
    9,
  );
  assert.equal(api.computeNeedsYouCount({ prompts: -5, questions: NaN, plans: 2.9 }), 2);
  assert.equal(api.computeNeedsYouCount(null), 0);

  // Editable target detection.
  assert.equal(api.isEditableTarget({ tagName: 'TEXTAREA' }), true);
  assert.equal(api.isEditableTarget({ tagName: 'INPUT' }), true);
  assert.equal(api.isEditableTarget({ tagName: 'SELECT' }), true);
  assert.equal(api.isEditableTarget({ tagName: 'DIV', isContentEditable: true }), true);
  assert.equal(
    api.isEditableTarget({ tagName: 'DIV', getAttribute: (k) => (k === 'contenteditable' ? 'true' : null) }),
    true,
  );
  assert.equal(api.isEditableTarget({ tagName: 'BUTTON' }), false);
  assert.equal(api.isEditableTarget({ tagName: 'A' }), false);
});

test('sidebar.js and inbox.css contain zero unsafe DOM sinks, inline styles, or external URLs', () => {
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
    '.style.',
    "setAttribute('style'",
    'setAttribute("style"',
  ]) {
    assert.equal(
      sidebarSource.includes(banned),
      false,
      `sidebar.js must not contain ${banned}`,
    );
  }
  for (const bannedCSS of ['http://', 'https://', '@import']) {
    assert.equal(cssSource.includes(bannedCSS), false, `inbox.css must not contain ${bannedCSS}`);
  }
  // Verify reclaimed header height, immediate open visibility transition, and sidebar responsive rules exist in CSS.
  assert.ok(cssSource.includes('--sidebar-w:212px'));
  assert.ok(cssSource.includes('--header-h:56px'));
  assert.ok(cssSource.includes('top:calc(var(--header-h) + 12px)'));
  assert.ok(cssSource.includes('transition:transform .2s ease,visibility 0s linear .2s;'));
  assert.ok(cssSource.includes('transition:transform .2s ease,visibility 0s linear 0s;'));
  assert.ok(cssSource.includes('.pane-fleet section[id]{scroll-margin-top:8px}'));
  assert.equal(cssSource.includes('.badges{'), false, 'old .badges header pill row CSS must be removed');
});

// --- Wide Desktop (>= 1360px) Docked Behavior ---

test('wide desktop (>= 1360px): docked expanded by default, toggles, persists to localStorage, and survives throwing storage', () => {
  const storage = makeStorage();
  const h = buildSidebarHarness({ width: 1440, storage });

  assert.equal(h.controller.isDocked(), true);
  assert.equal(h.controller.isOpen(), true);
  assert.equal(h.workspace.getAttribute('data-sidebar-mode'), 'docked');
  assert.equal(h.workspace.getAttribute('data-sidebar-open'), 'true');
  assert.equal(h.toggleBtn.getAttribute('aria-expanded'), 'true');
  assert.equal(h.sidebar.getAttribute('aria-hidden'), 'false');
  assert.equal(h.sidebar.getAttribute('role'), null);
  assert.equal(h.sidebar.getAttribute('aria-modal'), null);
  assert.equal(h.backdrop.hidden, true);
  assert.equal(h.links['#desk'].getAttribute('tabindex'), null);

  // Toggle collapse persists to localStorage and sets tabindex=-1 on collapsed links.
  const beforeLayoutCalls = h.getLayoutChangeCount();
  h.toggleBtn.click();
  assert.equal(h.controller.isOpen(), false);
  assert.equal(h.workspace.getAttribute('data-sidebar-open'), 'false');
  assert.equal(h.toggleBtn.getAttribute('aria-expanded'), 'false');
  assert.equal(h.sidebar.getAttribute('aria-hidden'), 'true');
  assert.equal(h.links['#desk'].getAttribute('tabindex'), '-1');
  assert.equal(storage.getItem('qm_desk_sidebar_v1'), 'collapsed');
  assert.ok(h.getLayoutChangeCount() > beforeLayoutCalls);

  // Reloading restores collapsed state on wide desktop.
  h.controller.destroy();
  const h2 = buildSidebarHarness({ width: 1600, storage });
  assert.equal(h2.controller.isDocked(), true);
  assert.equal(h2.controller.isOpen(), false);
  assert.equal(h2.workspace.getAttribute('data-sidebar-open'), 'false');
  assert.equal(h2.toggleBtn.getAttribute('aria-expanded'), 'false');

  // Re-opening persists 'open'.
  h2.toggleBtn.click();
  assert.equal(h2.controller.isOpen(), true);
  assert.equal(storage.getItem('qm_desk_sidebar_v1'), 'open');

  // Escape in docked mode does NOT collapse the docked rail.
  h2.doc.dispatch('keydown', { key: 'Escape' });
  assert.equal(h2.controller.isOpen(), true);

  // Close button in docked mode collapses and restores focus to toggle.
  h2.closeBtn.click();
  assert.equal(h2.controller.isOpen(), false);
  assert.equal(h2.doc.activeElement, h2.toggleBtn);
  h2.controller.destroy();

  // Safe fallback when localStorage throws.
  const hThrow = buildSidebarHarness({ width: 1440, storage: makeThrowingStorage() });
  assert.equal(hThrow.controller.isOpen(), true);
  hThrow.toggleBtn.click();
  assert.equal(hThrow.controller.isOpen(), false);
  hThrow.controller.destroy();
});

test('keyboard shortcut [ toggles sidebar safely without colliding with editable fields, Vim Ctrl-[, or autonomy popover', () => {
  const h = buildSidebarHarness({ width: 1440 });
  assert.equal(h.controller.isOpen(), true);

  // Plain [ on non-editable target toggles collapsed -> open.
  const ev1 = h.doc.dispatch('keydown', { key: '[', target: h.doc.body });
  assert.equal(ev1.defaultPrevented, true);
  assert.equal(h.controller.isOpen(), false);

  const ev2 = h.doc.dispatch('keydown', { key: '[', target: h.doc.body });
  assert.equal(ev2.defaultPrevented, true);
  assert.equal(h.controller.isOpen(), true);

  // Ctrl-[ (Vim Escape!) must NEVER trigger sidebar toggle.
  const vimEsc = h.doc.dispatch('keydown', { key: '[', ctrlKey: true, target: h.doc.body });
  assert.equal(Boolean(vimEsc.defaultPrevented), false);
  assert.equal(h.controller.isOpen(), true);

  // Typing [ inside textarea / input / contenteditable must NEVER trigger sidebar toggle.
  const ta = h.doc.createElement('textarea');
  const inTa = h.doc.dispatch('keydown', { key: '[', target: ta });
  assert.equal(Boolean(inTa.defaultPrevented), false);
  assert.equal(h.controller.isOpen(), true);

  const inp = h.doc.createElement('input');
  const inInp = h.doc.dispatch('keydown', { key: '[', target: inp });
  assert.equal(Boolean(inInp.defaultPrevented), false);
  assert.equal(h.controller.isOpen(), true);

  // IME composition must not trigger.
  const ime = h.doc.dispatch('keydown', { key: '[', isComposing: true, target: h.doc.body });
  assert.equal(Boolean(ime.defaultPrevented), false);
  assert.equal(h.controller.isOpen(), true);

  // Open autonomy popover blocks [ toggle.
  const pop = h.doc.createElement('div');
  pop.id = 'qm-autonomy-popover';
  h.doc.body.appendChild(pop);
  const withPop = h.doc.dispatch('keydown', { key: '[', target: h.doc.body });
  assert.equal(Boolean(withPop.defaultPrevented), false);
  assert.equal(h.controller.isOpen(), true);

  h.controller.destroy();
});

// --- Laptop / Tablet / Mobile (< 1360px) Overlay Drawer Behavior ---

test('narrow viewports (< 1360px): collapsed by default, overlay drawer + backdrop, Escape/backdrop/item-click close, focus trap, and breakpoint resize', () => {
  const storage = makeStorage({ qm_desk_sidebar_v1: 'open' });
  const h = buildSidebarHarness({ width: 1200, storage, initialLayout: 'chat', initialTab: 'desk' });

  // Starts collapsed on < 1360px even when desktop pref is 'open'.
  assert.equal(h.controller.isDocked(), false);
  assert.equal(h.controller.isOpen(), false);
  assert.equal(h.workspace.getAttribute('data-sidebar-mode'), 'overlay');
  assert.equal(h.workspace.getAttribute('data-sidebar-open'), 'false');
  assert.equal(h.toggleBtn.getAttribute('aria-expanded'), 'false');
  assert.equal(h.backdrop.hidden, true);
  assert.equal(h.doc.body.classList.contains('qm-sidebar-overlay-open'), false);

  // Open overlay drawer -> backdrop visible, role=dialog + aria-modal=true, focus lands inside sidebar, desktop pref untouched.
  h.toggleBtn.click();
  assert.equal(h.controller.isOpen(), true);
  assert.equal(h.workspace.getAttribute('data-sidebar-open'), 'true');
  assert.equal(h.toggleBtn.getAttribute('aria-expanded'), 'true');
  assert.equal(h.sidebar.getAttribute('role'), 'dialog');
  assert.equal(h.sidebar.getAttribute('aria-modal'), 'true');
  assert.equal(h.backdrop.hidden, false);
  assert.equal(h.backdrop.classList.contains('open'), true);
  assert.equal(h.doc.body.classList.contains('qm-sidebar-overlay-open'), true);
  assert.equal(h.doc.activeElement, h.links['#desk']);

  // Tab focus trap wraps cleanly from last visible nav item back to closeBtn and Shift+Tab reverse.
  h.links['#fleet'].focus();
  const tabFwd = h.doc.dispatch('keydown', { key: 'Tab', shiftKey: false });
  assert.equal(tabFwd.defaultPrevented, true);
  assert.equal(h.doc.activeElement, h.closeBtn);

  const tabBack = h.doc.dispatch('keydown', { key: 'Tab', shiftKey: true });
  assert.equal(tabBack.defaultPrevented, true);
  assert.equal(h.doc.activeElement, h.links['#fleet']);

  // Escape closes overlay and restores focus to toggle button.
  const esc = h.doc.dispatch('keydown', { key: 'Escape' });
  assert.equal(esc.defaultPrevented, true);
  assert.equal(h.controller.isOpen(), false);
  assert.equal(h.backdrop.hidden, true);
  assert.equal(h.sidebar.getAttribute('role'), null);
  assert.equal(h.sidebar.getAttribute('aria-modal'), null);
  assert.equal(h.doc.activeElement, h.toggleBtn);

  // Backdrop click closes overlay and restores focus to toggle button.
  h.toggleBtn.click();
  assert.equal(h.controller.isOpen(), true);
  h.backdrop.click();
  assert.equal(h.controller.isOpen(), false);
  assert.equal(h.doc.activeElement, h.toggleBtn);

  // Clicking a section item closes overlay WITHOUT stealing focus back to toggle, switches hidden layout + tab, and scrolls.
  h.toggleBtn.click();
  assert.equal(h.controller.isOpen(), true);
  const toggleFocusBefore = h.toggleBtn.focusCount;
  h.links['#questions'].click();
  assert.equal(h.controller.isOpen(), false);
  assert.equal(h.backdrop.hidden, true);
  assert.equal(h.toggleBtn.focusCount, toggleFocusBefore, 'item click must not steal focus back to header toggle');
  assert.equal(h.getCurrentTab(), 'inbox');
  assert.equal(h.getCurrentLayout(), 'split', 'chat layout hid #questions, so layout switches to split');
  assert.equal(h.links['#questions'].classList.contains('active'), true);
  assert.equal(h.links['#questions'].getAttribute('aria-current'), 'location');
  assert.equal(h.sections['#questions'].scrollCalls.length, 1);
  assert.equal(h.sections['#questions'].scrollCalls[0].behavior, 'smooth');
  assert.equal(h.win.location.hash, '#questions');

  // Desktop preference in localStorage stayed 'open' throughout overlay toggles!
  assert.equal(storage.getItem('qm_desk_sidebar_v1'), 'open');

  // Resizing up to >= 1360px switches to docked mode using persisted desktop pref.
  h.toggleBtn.click(); // open overlay while narrow
  assert.equal(h.controller.isOpen(), true);
  h.win.setWidth(1440);
  assert.equal(h.controller.isDocked(), true);
  assert.equal(h.controller.isOpen(), true);
  assert.equal(h.backdrop.hidden, true);
  assert.equal(h.sidebar.getAttribute('role'), null);
  assert.equal(h.sidebar.getAttribute('aria-modal'), null);

  // Collapsing on desktop persists 'collapsed'; resizing down -> back up respects 'collapsed'.
  h.toggleBtn.click();
  assert.equal(storage.getItem('qm_desk_sidebar_v1'), 'collapsed');
  h.win.setWidth(1024);
  assert.equal(h.controller.isDocked(), false);
  assert.equal(h.controller.isOpen(), false);
  h.win.setWidth(1500);
  assert.equal(h.controller.isDocked(), true);
  assert.equal(h.controller.isOpen(), false);

  h.controller.destroy();
});

// --- Section Jump, Hidden-Pane Switching, Parked Details, Reduced Motion, and Hash Navigation ---

test('section jumps switch hidden panes, preserve visible layouts, open #parked details, and respect prefers-reduced-motion', () => {
  const h = buildSidebarHarness({
    width: 1440,
    reducedMotion: true,
    initialLayout: 'inbox',
    initialTab: 'inbox',
    counts: {
      prompts: 0,
      questions: 1,
      parked: 2,
      plans: 0,
      proposals: 0,
      ready: 0,
      inProgress: 2,
      stale: 1,
      delegations: 1,
      fleet: 3,
    },
  });

  // In 'inbox' layout, .pane-fleet is visible -> clicking #in-progress keeps layout 'inbox' while switching mobile tab to 'fleet'.
  h.links['#in-progress'].click();
  assert.equal(h.getCurrentLayout(), 'inbox');
  assert.equal(h.getCurrentTab(), 'fleet');
  assert.equal(h.sections['#in-progress'].scrollCalls.length, 1);
  assert.equal(h.sections['#in-progress'].scrollCalls[0].behavior, 'auto');

  // Clicking #desk while in 'inbox' layout switches to 'split' (revealing hidden .pane-desk) and tab 'desk'.
  h.links['#desk'].click();
  assert.equal(h.getCurrentLayout(), 'split');
  assert.equal(h.getCurrentTab(), 'desk');
  assert.equal(h.sections['#desk'].scrollCalls.length, 1);

  // Clicking #parked opens <details id="parked"> and switches tab to 'inbox'.
  assert.equal(h.parkedDetails.open, false);
  h.links['#parked'].click();
  assert.equal(h.parkedDetails.open, true);
  assert.equal(h.getCurrentTab(), 'inbox');
  assert.equal(h.sections['#parked'].scrollCalls.length, 1);

  // hashchange reveals hidden pane via setLayout/getLayout and updates active nav link.
  h.setLayout('chat');
  assert.equal(h.getCurrentLayout(), 'chat');
  h.layoutHistory.length = 0;
  h.win.triggerHashChange('#ready');
  assert.equal(h.getCurrentLayout(), 'split', 'hashchange to #ready must reveal hidden inbox pane from chat layout');
  assert.deepEqual(h.layoutHistory, ['split']);
  assert.equal(h.links['#ready'].classList.contains('active'), true);
  assert.equal(h.links['#parked'].classList.contains('active'), false);
  assert.equal(h.getCurrentTab(), 'inbox');

  h.controller.destroy();

  // Booting with initial URL hash #delegations while layout is 'chat' reveals pane immediately.
  const hBoot = buildSidebarHarness({
    width: 1440,
    initialLayout: 'chat',
    initialTab: 'desk',
    initialHash: '#delegations',
  });
  assert.equal(hBoot.getCurrentLayout(), 'split');
  assert.equal(hBoot.links['#delegations'].classList.contains('active'), true);
  assert.equal(hBoot.links['#delegations'].getAttribute('aria-current'), 'location');
  hBoot.controller.destroy();

  // Booting with initial URL hash #parked reveals hidden pane and opens <details id="parked">.
  const hParkedBoot = buildSidebarHarness({
    width: 1440,
    initialLayout: 'chat',
    initialTab: 'desk',
    initialHash: '#parked',
    counts: {
      prompts: 0,
      questions: 0,
      parked: 1,
      plans: 0,
      proposals: 0,
      ready: 0,
      inProgress: 0,
      stale: 0,
      delegations: 0,
      fleet: 0,
    },
  });
  assert.equal(hParkedBoot.getCurrentLayout(), 'split');
  assert.equal(hParkedBoot.parkedDetails.open, true);
  assert.equal(hParkedBoot.links['#parked'].classList.contains('active'), true);
  assert.equal(hParkedBoot.links['#parked'].getAttribute('aria-current'), 'location');
  hParkedBoot.controller.destroy();
});

// --- Integrated desk.js + sidebar.js Live Updates & Collapsed Badge Sync ---

test('desk.js + sidebar.js preserve all 11 live element IDs, status tones, and collapsed needs-you badge across SSE, /desk.json, and inline Close', async () => {
  const doc = new MockDoc();
  const localStorage = makeStorage();
  const sessionStorage = makeStorage();
  let curWidth = 1200; // Start narrow so sidebar is collapsed & badge indicator is active.

  const header = doc.createElement('header');
  header.className = 'app-header';
  const toggleBtn = doc.createElement('button');
  toggleBtn.id = 'qm-sidebar-toggle';
  toggleBtn.className = 'btn btn-sm sidebar-toggle';
  toggleBtn.setAttribute('aria-expanded', 'false');
  toggleBtn.setAttribute('aria-controls', 'qm-sidebar');
  const toggleBadge = doc.createElement('span');
  toggleBadge.id = 'qm-sidebar-toggle-badge';
  toggleBadge.className = 'sidebar-toggle-badge';
  toggleBadge.textContent = '2';
  toggleBtn.appendChild(toggleBadge);
  header.appendChild(toggleBtn);
  const dot = doc.createElement('span');
  dot.id = 'qm-desk-dot';
  header.appendChild(dot);
  doc.body.appendChild(header);

  const workspace = doc.createElement('div');
  workspace.id = 'qm-workspace';
  workspace.className = 'qm-workspace';
  const backdrop = doc.createElement('div');
  backdrop.id = 'qm-sidebar-backdrop';
  backdrop.className = 'qm-sidebar-backdrop';
  backdrop.hidden = true;
  workspace.appendChild(backdrop);

  const sidebar = doc.createElement('aside');
  sidebar.id = 'qm-sidebar';
  sidebar.className = 'qm-sidebar';
  const closeBtn = doc.createElement('button');
  closeBtn.id = 'qm-sidebar-close';
  sidebar.appendChild(closeBtn);
  const nav = doc.createElement('nav');
  nav.id = 'qm-sidebar-nav';
  nav.className = 'qm-sidebar-nav';

  const addNavItem = (pillId, countId, href, initCount, initCls = 'pill qm-nav-item') => {
    const a = doc.createElement('a');
    a.id = pillId;
    a.className = initCls;
    a.setAttribute('href', href);
    const n = doc.createElement('span');
    n.id = countId;
    n.className = 'n';
    n.textContent = String(initCount);
    a.appendChild(n);
    nav.appendChild(a);
    return { a, n };
  };

  const deskNav = addNavItem('qm-desk-pill', 'qm-desk-pill-state', '#desk', 'Offline', 'pill desk-pill qm-nav-item');
  const promptsNav = addNavItem('qm-prompts-pill', 'qm-prompts-count', '#prompts', 0);
  const questionsNav = addNavItem('qm-questions-pill', 'qm-questions-count', '#questions', 1, 'pill qm-nav-item has');
  const parkedNav = addNavItem('qm-parked-pill', 'qm-parked-count', '#parked', 1);
  const plansNav = addNavItem('qm-plans-pill', 'qm-plans-count', '#plans', 1, 'pill qm-nav-item has');
  const proposalsNav = addNavItem('qm-proposals-pill', 'qm-proposals-count', '#proposals', 0);
  const readyNav = addNavItem('qm-ready-pill', 'qm-ready-count', '#ready', 0);
  const inProgNav = addNavItem('qm-in-progress-pill', 'qm-in-progress-count', '#in-progress', 0);
  const staleNav = addNavItem('qm-stale-pill', 'qm-stale-count', '#stale-triage', 0);
  const dlgNav = addNavItem('qm-delegations-pill', 'qm-delegations-count', '#delegations', 0);
  const fleetNav = addNavItem('qm-fleet-pill', 'qm-fleet-count', '#fleet', 0);

  sidebar.appendChild(nav);
  workspace.appendChild(sidebar);

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.className = 'qm-shell';
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', 'split');

  const panel = doc.createElement('div');
  panel.id = 'desk-panel';
  const timeline = doc.createElement('div');
  timeline.id = 'desk-timeline';
  panel.appendChild(timeline);
  const form = doc.createElement('form');
  form.id = 'desk-composer';
  const input = doc.createElement('textarea');
  input.id = 'desk-input';
  form.appendChild(input);
  panel.appendChild(form);
  const reconnectBtn = doc.createElement('button');
  reconnectBtn.id = 'desk-reconnect-btn';
  panel.appendChild(reconnectBtn);
  shell.appendChild(panel);

  const qSec = doc.createElement('section');
  qSec.id = 'questions';
  const qHead = doc.createElement('div');
  qHead.className = 'sec-head';
  const qH2 = doc.createElement('h2');
  qH2.textContent = 'Needs-Me Questions & Cards — Active (1)';
  qHead.appendChild(qH2);
  qSec.appendChild(qHead);
  const qList = doc.createElement('div');
  qList.id = 'questions-list';
  const qCard = doc.createElement('article');
  qCard.setAttribute('data-question-bead', 'q-live-1');
  const qMeta = doc.createElement('div');
  qMeta.className = 'card-meta';
  const qCloseBtn = doc.createElement('button');
  qCloseBtn.className = 'btn btn-xs row-close-btn';
  qCloseBtn.setAttribute('data-close-bead', 'q-live-1');
  qCloseBtn.setAttribute('data-close-section', 'questions');
  qMeta.appendChild(qCloseBtn);
  qCard.appendChild(qMeta);
  qList.appendChild(qCard);
  qSec.appendChild(qList);
  shell.appendChild(qSec);

  for (const [secId, listId] of [
    ['in-progress', 'in-progress-list'],
    ['stale-triage', 'stale-triage-list'],
    ['delegations', 'delegations-list'],
    ['fleet', 'fleet-list'],
  ]) {
    const sec = doc.createElement('section');
    sec.id = secId;
    const list = doc.createElement('div');
    list.id = listId;
    sec.appendChild(list);
    shell.appendChild(sec);
  }

  workspace.appendChild(shell);
  doc.body.appendChild(workspace);

  let deskJsonPayload = {
    viewer: { as: 'human', device: 'laptop', self_host: false },
    counts: {
      prompts: 2,
      questions: 1,
      parked_questions: 0,
      plans: 1,
      proposals: 1,
      ready_to_merge: 2,
    },
    in_progress: [{ bead: 't-1', title: 'Working task', priority: 2, status: 'in_progress' }],
    stale_triage: [{ bead: 't-stale', title: 'Old task', priority: 3, signal: 'close?' }],
    delegations: [{ id: 'dlg-1', goal: 'Ship feature', state: 'running' }],
    fleet: [{ bead: 't-1', title: 'Working task', group: 'working', status: 'in_progress' }],
    fleet_counts: {
      in_progress: 1,
      stale_triage: 1,
      active_delegations: 1,
      parked_delegations: 0,
      recent_delegations: 0,
      total_threads: 1,
      working: 1,
    },
  };

  const win = {
    innerWidth: curWidth,
    location: { pathname: '/desk', search: '', hash: '' },
    localStorage,
    sessionStorage,
    history: { replaceState() {} },
    matchMedia: () => ({
      get matches() {
        return curWidth >= 1360;
      },
      addEventListener() {},
      removeEventListener() {},
    }),
    addEventListener() {},
    removeEventListener() {},
    fetch: async (url, init = {}) => {
      if (init.method === 'POST' && url === '/desk/close') {
        const body = JSON.parse(init.body);
        if (body.bead === 'q-live-1') {
          deskJsonPayload = {
            ...deskJsonPayload,
            counts: { ...deskJsonPayload.counts, questions: 0 },
          };
        }
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({ ok: true, bead: body.bead, status: 'closed', reason: body.reason }),
        };
      }
      if (String(url).startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              snapshot: {
                stream_id: 's-live',
                last_seq: 1,
                cursor: 's-live:1',
                status: { alive: true, phase: 'idle', busy: false },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [],
                handoff_overflow: 1,
              },
            }),
        };
      }
      if (String(url).startsWith('/desk/events')) {
        return {
          status: 200,
          ok: true,
          body: {
            getReader: () => ({
              read: () => new Promise(() => {}),
            }),
          },
        };
      }
      if (url === '/desk.json') {
        return {
          status: 200,
          ok: true,
          text: async () => JSON.stringify(deskJsonPayload),
        };
      }
      return { status: 404, ok: false, text: async () => '' };
    },
  };

  const sandbox = {
    window: win,
    document: doc,
    localStorage,
    sessionStorage,
    fetch: win.fetch,
    URL,
    console,
    setTimeout: () => 1,
    clearTimeout: () => {},
    setInterval: () => 1,
    clearInterval: () => {},
    AbortController,
    TextDecoder,
    Uint8Array,
    crypto: { randomUUID: () => 'uuid-sidebar-test' },
  };
  sandbox.globalThis = sandbox;
  sandbox.self = sandbox;
  win.window = win;
  win.URL = URL;

  const ctx = vm.createContext(sandbox);
  vm.runInContext(markdownSource, ctx, { filename: 'markdown.js' });
  vm.runInContext(keybindsSource, ctx, { filename: 'keybinds.js' });
  vm.runInContext(filtersSource, ctx, { filename: 'filters.js' });
  vm.runInContext(autonomyMenuSource, ctx, { filename: 'autonomy_menu.js' });
  vm.runInContext(triageActionsSource, ctx, { filename: 'triage_actions.js' });
  vm.runInContext(sidebarSource, ctx, { filename: 'sidebar.js' });
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  await flushMicrotasks(16);

  // Desk status pill updated live AND kept its qm-nav-item class!
  assert.equal(deskNav.n.textContent, 'Live');
  assert.equal(deskNav.a.classList.contains('live'), true);
  assert.equal(deskNav.a.classList.contains('qm-nav-item'), true);

  // Trigger a /desk.json refresh (via reconnect) and confirm all 11 live sidebar counts + tones update!
  reconnectBtn.click();
  await flushMicrotasks(16);

  assert.equal(promptsNav.n.textContent, '2');
  assert.equal(promptsNav.a.classList.contains('has'), true);
  assert.equal(questionsNav.n.textContent, '1');
  assert.equal(questionsNav.a.classList.contains('has'), true);
  assert.equal(parkedNav.n.textContent, '0');
  assert.equal(parkedNav.a.classList.contains('hidden'), true);
  assert.equal(plansNav.n.textContent, '1');
  assert.equal(proposalsNav.n.textContent, '1');
  assert.equal(readyNav.n.textContent, '2');
  assert.equal(inProgNav.n.textContent, '1');
  assert.equal(inProgNav.a.classList.contains('has'), true);
  assert.equal(staleNav.n.textContent, '1');
  assert.equal(staleNav.a.classList.contains('has-warn'), true);
  assert.equal(dlgNav.n.textContent, '1');
  assert.equal(dlgNav.a.classList.contains('has'), true);
  assert.equal(fleetNav.n.textContent, '1');
  assert.equal(fleetNav.a.classList.contains('has'), true);

  // Collapsed header toggle badge reflects live Needs-You total (2+1+1+1+2 = 7).
  assert.equal(toggleBadge.textContent, '7');
  assert.equal(toggleBadge.classList.contains('hidden'), false);

  // Inline closing the active question card decrements #qm-questions-count (1 -> 0) AND #qm-sidebar-toggle-badge (7 -> 6)!
  qCloseBtn.click();
  const reasonInp = queryInTree(qCard, '[data-close-reason-input="1"]')[0];
  reasonInp.value = 'Resolved in review';
  reasonInp.dispatch('input', {});
  queryInTree(qCard, '[data-close-confirm="q-live-1"]')[0].click();
  await flushMicrotasks(14);

  assert.equal(questionsNav.n.textContent, '0');
  assert.equal(questionsNav.a.classList.contains('has'), false);
  assert.equal(toggleBadge.textContent, '6');
  assert.equal(toggleBadge.classList.contains('hidden'), false);

  // Refresh dropping all active Needs-You counts to 0 hides the collapsed toggle badge.
  deskJsonPayload = {
    ...deskJsonPayload,
    counts: {
      prompts: 0,
      questions: 0,
      parked_questions: 2,
      plans: 0,
      proposals: 0,
      ready_to_merge: 0,
    },
  };
  reconnectBtn.click();
  await flushMicrotasks(16);

  assert.equal(toggleBadge.textContent, '0');
  assert.equal(toggleBadge.classList.contains('hidden'), true);
  assert.equal(parkedNav.n.textContent, '2');
  assert.equal(parkedNav.a.classList.contains('hidden'), false);

  // Real Go /desk.json omits parked_questions via json:",omitempty" when ParkedQuestions == 0:
  // #qm-parked-pill must reset to 0 and hide instead of staying stuck visible with stale count 2.
  deskJsonPayload = {
    ...deskJsonPayload,
    counts: {
      prompts: 0,
      questions: 1,
      plans: 0,
      proposals: 0,
      ready_to_merge: 0,
    },
  };
  reconnectBtn.click();
  await flushMicrotasks(16);

  assert.equal(parkedNav.n.textContent, '0');
  assert.equal(parkedNav.a.classList.contains('hidden'), true);
  assert.equal(questionsNav.n.textContent, '1');
  assert.equal(toggleBadge.textContent, '1');
  assert.equal(toggleBadge.classList.contains('hidden'), false);
});
