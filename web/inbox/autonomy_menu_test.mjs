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
const deskSource = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

const sampleCatalog = (overrides = {}) => ({
  global_level: 4,
  global_raw_level: 4,
  max_standing: 7,
  config_max: 7,
  stopped: false,
  self_host: false,
  lease_options: ['1h', '4h', '8h'],
  default_leases: { '8': '4h', '9': '1h' },
  levels: [
    { level: 0, impact_class: 'C0', title: 'Read-only', summary: 'Inspect without edits.' },
    { level: 1, impact_class: 'C1', title: 'Worktree & scratch', summary: 'Edit and test locally.' },
    { level: 2, impact_class: 'C2', title: 'Branch & PR', summary: 'Push branch and update PR.' },
    { level: 3, impact_class: 'C3', title: 'Machine & task state', summary: 'Dispatch, close, and self-install.' },
    { level: 4, impact_class: 'C4', title: 'Main & spend <= $500', summary: 'Merge approved green PRs and spend <= $500.' },
    { level: 5, impact_class: 'C5', title: 'Internal & dev targets', summary: 'Internal posts and dev applies.' },
    { level: 6, impact_class: 'C6', title: 'Non-prod infrastructure', summary: 'Apply to non-prod stacks.' },
    { level: 7, impact_class: 'C7', title: 'Production (additive)', summary: 'Additive prod applies passing gate plan.' },
    {
      level: 8,
      impact_class: 'C8',
      title: 'Scoped delete & external',
      summary: 'Time-boxed lease for scoped delete/secrets.',
      lease_required: true,
      default_lease: '4h',
    },
    {
      level: 9,
      impact_class: 'C9',
      title: 'Allow-all (time-boxed)',
      summary: 'Time-boxed lease for allow-all.',
      lease_required: true,
      default_lease: '1h',
    },
  ],
  ...overrides,
});

const loadAutonomyModule = () => {
  const prevWindow = globalThis.window;
  const host = {};
  globalThis.window = host;
  try {
    vm.runInThisContext(autonomyMenuSource, { filename: 'autonomy_menu.js' });
    return host.qmDeskAutonomyMenu;
  } finally {
    if (prevWindow === undefined) delete globalThis.window;
    else globalThis.window = prevWindow;
  }
};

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
  getBoundingClientRect() {
    return { top: 120, bottom: 146, left: 200, right: 260, width: 60, height: 26 };
  }
  focus() {
    this.focusCount += 1;
    if (this._doc) this._doc.activeElement = this;
  }
  scrollIntoView() {}
  setSelectionRange(s, e) {
    this.selectionStart = s;
    this.selectionEnd = e;
  }
  addEventListener(ev, fn) {
    if (!this.listeners[ev]) this.listeners[ev] = [];
    this.listeners[ev].push(fn);
  }
  dispatch(ev, obj = {}) {
    let prevented = false;
    let stopped = false;
    const eventObj = {
      target: this,
      preventDefault() {
        prevented = true;
      },
      stopPropagation() {
        stopped = true;
      },
      ...obj,
    };
    for (const fn of this.listeners[ev] || []) {
      fn(eventObj);
    }
    if (!stopped && this._doc && (ev === 'click' || ev === 'keydown')) {
      this._doc.dispatch(ev, eventObj);
    }
    return { prevented, stopped };
  }
}

const walk = (root, fn) => {
  if (!root) return;
  fn(root);
  for (const c of root.children || []) {
    walk(c, fn);
  }
};

const findAll = (root, pred) => {
  const out = [];
  walk(root, (n) => {
    if (pred(n)) out.push(n);
  });
  return out;
};

const createStorage = () => {
  const data = Object.create(null);
  return {
    getItem: (k) => (Object.prototype.hasOwnProperty.call(data, k) ? data[k] : null),
    setItem: (k, v) => {
      data[k] = String(v);
    },
    removeItem: (k) => {
      delete data[k];
    },
  };
};

const createMockDOM = (catalogObj) => {
  const docListeners = Object.create(null);
  const byId = Object.create(null);

  const doc = {
    visibilityState: 'visible',
    activeElement: null,
    body: null,
    createElement(tag) {
      return new MockEl(tag, '', '', doc);
    },
    createTextNode(t) {
      return { nodeType: 3, tagName: '#TEXT', textContent: String(t), children: [], attrs: {} };
    },
    getElementById(id) {
      if (byId[id]) return byId[id];
      const matches = findAll(doc.body, (n) => n.id === id);
      return matches[0] || null;
    },
    querySelectorAll(sel) {
      if (sel === '[data-autonomy-bead]') {
        return findAll(doc.body, (n) => n.getAttribute && n.getAttribute('data-autonomy-bead') !== null);
      }
      if (sel === '[data-ask-bead]') {
        return findAll(doc.body, (n) => n.getAttribute && n.getAttribute('data-ask-bead') !== null);
      }
      if (sel === '[data-desk-ack]') {
        return findAll(doc.body, (n) => n.getAttribute && n.getAttribute('data-desk-ack') !== null);
      }
      return [];
    },
    addEventListener(ev, fn) {
      if (!docListeners[ev]) docListeners[ev] = [];
      docListeners[ev].push(fn);
    },
    dispatch(ev, eventObj = {}) {
      for (const fn of docListeners[ev] || []) {
        fn(eventObj);
      }
    },
  };

  doc.body = new MockEl('body', '', '', doc);
  const reg = (tag, id, cls = '') => {
    const node = new MockEl(tag, id, cls, doc);
    if (id) byId[id] = node;
    return node;
  };

  const shell = reg('main', 'qm-shell', 'qm-shell');
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', 'split');
  shell.setAttribute('data-autonomy-catalog', JSON.stringify(catalogObj));
  doc.body.appendChild(shell);

  const deskPanel = reg('div', 'desk-panel', 'desk-panel');
  const deskHeadActions = reg('div', '', 'desk-head-actions');
  deskPanel.appendChild(deskHeadActions);
  deskPanel.appendChild(reg('div', 'desk-banners', 'desk-banners'));
  deskPanel.appendChild(reg('div', 'desk-timeline', 'desk-timeline'));
  const form = reg('form', 'desk-composer', 'desk-composer');
  form.appendChild(reg('textarea', 'desk-input', 'composer-input'));
  form.appendChild(reg('button', 'desk-send-btn', 'btn btn-primary'));
  const statusRow = reg('div', '', 'composer-status');
  statusRow.appendChild(reg('span', 'desk-composer-status', ''));
  statusRow.appendChild(reg('span', 'desk-draft-meta', ''));
  form.appendChild(statusRow);
  deskPanel.appendChild(form);
  shell.appendChild(deskPanel);

  const qSec = reg('section', 'questions');
  qSec.appendChild(reg('div', 'questions-filter'));
  qSec.appendChild(reg('div', 'questions-list'));
  shell.appendChild(qSec);

  const readySec = reg('section', 'ready');
  shell.appendChild(readySec);

  const ipSec = reg('section', 'in-progress');
  ipSec.appendChild(reg('div', 'in-progress-filter'));
  ipSec.appendChild(reg('div', 'in-progress-list'));
  shell.appendChild(ipSec);

  const fleetSec = reg('section', 'fleet');
  fleetSec.appendChild(reg('div', 'fleet-summary', 'fleet-summary'));
  fleetSec.appendChild(reg('div', 'fleet-filter'));
  fleetSec.appendChild(reg('div', 'fleet-list'));
  shell.appendChild(fleetSec);

  const dlgSec = reg('section', 'delegations');
  dlgSec.appendChild(reg('div', 'delegations-summary', 'fleet-summary'));
  dlgSec.appendChild(reg('div', 'delegations-pending', 'delegations-pending hidden'));
  dlgSec.appendChild(reg('div', 'delegations-filter'));
  dlgSec.appendChild(reg('div', 'delegations-list'));
  shell.appendChild(dlgSec);

  const makeSSRBadge = (section, bead, ctx) => {
    const btn = new MockEl('button', '', 'tag autonomy-badge-btn', doc);
    btn.setAttribute('data-autonomy-bead', bead);
    btn.setAttribute('data-autonomy-section', section);
    btn.setAttribute('data-autonomy-ctx', JSON.stringify(ctx));
    btn.setAttribute('aria-haspopup', 'dialog');
    btn.setAttribute('aria-expanded', 'false');
    const txt = new MockEl('span', '', 'autonomy-badge-text', doc);
    txt.textContent = ctx.mark || `L${ctx.effective_level}`;
    btn.appendChild(txt);
    const caret = new MockEl('span', '', 'autonomy-caret', doc);
    caret.setAttribute('aria-hidden', 'true');
    caret.textContent = '▾';
    btn.appendChild(caret);
    return btn;
  };

  return { doc, shell, qSec, readySec, ipSec, fleetSec, makeSSRBadge };
};

test('autonomy_menu.js pure helpers enforce authoritative ladder, lease defaults, and strict resume_coordinator gating', () => {
  const api = loadAutonomyModule();
  assert.ok(api, 'qmDeskAutonomyMenu exported');
  assert.equal(api.CSRF_HEADER, 'X-Quartermaster-Desk');
  assert.equal(api.CSRF_VALUE, '1');

  const cat = api.parseAutonomyCatalog(sampleCatalog());
  assert.equal(cat.levels.length, 10);
  assert.equal(api.defaultLeaseForLevel(8, cat), '4h');
  assert.equal(api.defaultLeaseForLevel(9, cat), '1h');
  assert.equal(api.defaultLeaseForLevel(7, cat), '');

  const aboveLevelTask = api.parseTaskAutonomy({
    effective_level: 5,
    global_level: 4,
    has_override: true,
    own_level: 5,
    blocked_class: 7,
    blocked_reason: 'above_level',
    unblock_level: 7,
    can_resume_wait: true,
    resume_class: 7,
  });

  // Shown ONLY when raising covers resume_class on an above_level wait.
  assert.equal(api.canShowResumeCheckbox(aboveLevelTask, 6, false, cat), false);
  assert.equal(api.canShowResumeCheckbox(aboveLevelTask, 7, false, cat), true);
  assert.equal(api.canShowResumeCheckbox(aboveLevelTask, 8, false, cat), true);
  assert.equal(api.canShowResumeCheckbox(aboveLevelTask, 7, true, cat), false);

  // When autonomy is globally stopped, even L8 stays capped at L2 so resume cannot show.
  const stoppedCat = api.parseAutonomyCatalog(sampleCatalog({ stopped: true }));
  assert.equal(api.simulateEffectiveLevel(8, stoppedCat), 2);
  assert.equal(api.canShowResumeCheckbox(aboveLevelTask, 8, false, stoppedCat), false);

  // Never shown for RUN:, CRITICAL, layer2_dialog, unstructured, or above_max_class (even if can_resume_wait were tampered).
  for (const reason of ['run_command', 'critical', 'layer2_dialog', 'not_structured', 'above_max_class', 'plan_above_level']) {
    const blocked = api.parseTaskAutonomy({
      effective_level: 4,
      global_level: 4,
      blocked_class: 7,
      blocked_reason: reason,
      can_resume_wait: true,
      resume_class: 7,
    });
    assert.equal(api.canShowResumeCheckbox(blocked, 8, false, cat), false, `must never show resume for ${reason}`);
    const note = api.explainLevelForTask(cat.levels[7], blocked, cat);
    if (reason !== 'above_max_class' && reason !== 'plan_above_level') {
      assert.match(note, /does NOT bypass/i, `explanation for ${reason} should warn non-bypass`);
    }
  }

  // PR merge_class explanation distinguishes below vs at vs above merge class.
  const prTask = api.parseTaskAutonomy({
    effective_level: 4,
    global_level: 4,
    has_pr: true,
    pr_number: 42,
    merge_class: 6,
    unblock_level: 6,
  });
  assert.match(api.explainLevelForTask(cat.levels[1], prTask, cat), /Gates pushes.*PR #42/);
  assert.match(api.explainLevelForTask(cat.levels[4], prTask, cat), /gates merge \(C6\)/);
  assert.match(api.explainLevelForTask(cat.levels[6], prTask, cat), /Minimum level to merge PR #42 \(C6\)/);

  // Request payload omits lease for <8 and omits level/lease for reset.
  assert.deepEqual(
    api.buildAutonomyRequestPayload({ bead: 't-1', action: 'set', level: 6, leaseDuration: '4h', resumeCoordinator: false }),
    { bead: 't-1', action: 'set', level: 6 },
  );
  assert.deepEqual(
    api.buildAutonomyRequestPayload({ bead: 't-1', action: 'set', level: 8, leaseDuration: '4h', resumeCoordinator: true }),
    { bead: 't-1', action: 'set', level: 8, lease_duration: '4h', resume_coordinator: true },
  );
  assert.deepEqual(
    api.buildAutonomyRequestPayload({ bead: 't-1', action: 'reset', level: 5, leaseDuration: '4h', resumeCoordinator: true }),
    { bead: 't-1', action: 'reset' },
  );
});

test('autonomy_menu.js contains zero unsafe DOM sinks or hardcoded external URLs', () => {
  for (const forbidden of [
    'innerHTML',
    'outerHTML',
    'insertAdjacentHTML',
    'document.write',
    'eval(',
    'new Function',
    'http://',
    'https://',
  ]) {
    assert.equal(autonomyMenuSource.includes(forbidden), false, `forbidden pattern found: ${forbidden}`);
  }
});

test('autonomy popover renders authoritative 0-9 ladder, task-aware context, lease defaults, unchecked resume toggle, and survives /desk.json refresh without losing selection or focus', async () => {
  const api = loadAutonomyModule();
  const cat = sampleCatalog();
  const { doc, readySec, makeSSRBadge } = createMockDOM(cat);

  const aboveCtx = {
    effective_level: 5,
    own_level: 5,
    has_override: true,
    global_level: 4,
    mark: 'L5',
    blocked_class: 7,
    blocked_reason: 'above_level',
    unblock_level: 7,
    can_resume_wait: true,
    resume_class: 7,
  };
  const runCtx = {
    effective_level: 4,
    global_level: 4,
    mark: 'L4',
    blocked_reason: 'run_command',
    can_resume_wait: false,
  };
  const readyCtx = {
    effective_level: 4,
    global_level: 4,
    mark: 'L4',
    has_pr: true,
    pr_number: 88,
    merge_class: 6,
    ready_to_merge: true,
    unblock_level: 6,
  };
  const leasedCtx = {
    effective_level: 8,
    own_level: 8,
    has_override: true,
    global_level: 4,
    mark: 'L8 · 3h left',
    lease_active: true,
    lease_level: 8,
    lease_remaining: '3h left',
    lease_until: '2026-06-15T15:00:00Z',
    lease_scope: 'task',
    status: 'in_progress',
  };

  const qCard = doc.createElement('article');
  qCard.setAttribute('data-filter-item', '1');
  const qBadge = makeSSRBadge('questions', 'task-above', aboveCtx);
  qCard.appendChild(qBadge);
  doc.getElementById('questions-list').appendChild(qCard);

  const runCard = doc.createElement('article');
  const runBadge = makeSSRBadge('questions', 'task-run', runCtx);
  runCard.appendChild(runBadge);
  doc.getElementById('questions-list').appendChild(runCard);

  const readyCard = doc.createElement('article');
  const readyBadge = makeSSRBadge('ready', 'task-ready', readyCtx);
  readyCard.appendChild(readyBadge);
  readySec.appendChild(readyCard);

  const ipCard = doc.createElement('article');
  ipCard.setAttribute('data-filter-item', '1');
  const ipBadge = makeSSRBadge('in-progress', 'task-lease', leasedCtx);
  ipCard.appendChild(ipBadge);
  doc.getElementById('in-progress-list').appendChild(ipCard);

  const fleetCard = doc.createElement('article');
  const fleetBadge = makeSSRBadge('fleet', 'task-above', aboveCtx);
  fleetCard.appendChild(fleetBadge);
  doc.getElementById('fleet-list').appendChild(fleetCard);

  const requests = [];
  const fetchMock = async (url, init) => {
    requests.push({ url, init, body: JSON.parse(init.body) });
    return {
      ok: true,
      status: 200,
      async text() {
        return JSON.stringify({
          ok: true,
          bead: 'task-above',
          action: 'set',
          level: 'L8 · 8h left',
          effective_level: 8,
          coordinator_notified: true,
          coordinator_note: 'notified coordinator',
          autonomy: {
            effective_level: 8,
            own_level: 8,
            has_override: true,
            global_level: 4,
            mark: 'L8 · 8h left',
            lease_active: true,
            lease_level: 8,
            lease_remaining: '8h left',
            lease_scope: 'task',
          },
        });
      },
    };
  };

  const appliedCalls = [];
  const notices = [];
  const ctrl = api.createAutonomyMenuController({
    document: doc,
    window: { innerWidth: 1400, innerHeight: 900 },
    fetch: fetchMock,
    onApplied: (b) => appliedCalls.push(b),
    onNotice: (m, t) => notices.push({ m, t }),
  });
  ctrl.hydrateFromDOM();

  // 1. Click badge on #questions above_level card.
  qBadge.dispatch('click');
  assert.equal(ctrl.isOpen(), true);
  assert.equal(qBadge.getAttribute('aria-expanded'), 'true');
  assert.equal(ctrl.popover.classList.contains('hidden'), false);

  const levelBtns = findAll(ctrl.popover, (n) => n.getAttribute && n.getAttribute('data-autonomy-level') !== null);
  assert.equal(levelBtns.length, 10, 'renders all 10 levels 0-9');
  // Initial selection jumps to unblock_level (L7) when blocked above current level.
  assert.equal(ctrl.getOpenState().selectedLevel, 7);
  assert.ok(levelBtns[7].classList.contains('unblock'), 'L7 highlighted as unblock level');
  assert.ok(levelBtns[7].textContent.includes('Unblocks C7'));

  // Resume checkbox is visible for L7 on above_level wait AND UNCHECKED by default.
  const resumeWrap = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-resume-row'))[0];
  const resumeCb = doc.getElementById('qm-autonomy-resume-cb');
  assert.equal(resumeWrap.classList.contains('hidden'), false);
  assert.equal(resumeCb.checked, false, 'resume checkbox MUST be unchecked by default');

  // Lowering selection to L6 hides resume checkbox.
  levelBtns[6].dispatch('click');
  assert.equal(resumeWrap.classList.contains('hidden'), true);
  assert.equal(resumeCb.checked, false);

  // Selecting L8 opens lease box with default 4h; switching to L9 defaults to 1h; back to L8 defaults to 4h; picking 8h sticks.
  levelBtns[8].dispatch('click');
  const leaseBox = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-lease-box'))[0];
  assert.equal(leaseBox.classList.contains('hidden'), false);
  assert.equal(ctrl.getOpenState().selectedLease, '4h');
  levelBtns[9].dispatch('click');
  assert.equal(ctrl.getOpenState().selectedLease, '1h');
  levelBtns[8].dispatch('click');
  assert.equal(ctrl.getOpenState().selectedLease, '4h');

  const lease8hBtn = findAll(ctrl.popover, (n) => n.getAttribute && n.getAttribute('data-autonomy-lease') === '8h')[0];
  lease8hBtn.dispatch('click');
  assert.equal(ctrl.getOpenState().selectedLease, '8h');
  // Switching L8 (8h) -> L9 (1h) -> L8 preserves L8's edited 8h (never stuck on 1h).
  levelBtns[9].dispatch('click');
  assert.equal(ctrl.getOpenState().selectedLease, '1h');
  levelBtns[8].dispatch('click');
  assert.equal(ctrl.getOpenState().selectedLease, '8h');
  lease8hBtn.focus();
  assert.equal(doc.activeElement, lease8hBtn);

  // User explicitly opts in to resume checkbox.
  resumeCb.checked = true;
  resumeCb.dispatch('change');
  assert.equal(ctrl.getOpenState().resumeChecked, true);

  // 2. Simulate live /desk.json refresh rebuilding #fleet card list while popover is open!
  doc.getElementById('fleet-list').children = [];
  const rebuiltFleetCard = doc.createElement('article');
  const rebuiltFleetBadge = ctrl.buildBadgeButton('fleet', 'task-above', 'L5', aboveCtx);
  rebuiltFleetCard.appendChild(rebuiltFleetBadge);
  doc.getElementById('fleet-list').appendChild(rebuiltFleetCard);

  ctrl.updateFromSnapshot({
    autonomy: cat,
    questions: [{ bead: 'task-above', autonomy: aboveCtx }],
    fleet: [{ bead: 'task-above', autonomy: aboveCtx }],
  });
  assert.equal(ctrl.isOpen(), true, 'popover must stay open across refresh');
  assert.equal(ctrl.getOpenState().selectedLevel, 8, 'selected level preserved across refresh');
  assert.equal(ctrl.getOpenState().selectedLease, '8h', 'selected lease preserved across refresh');
  assert.equal(ctrl.getOpenState().resumeChecked, true, 'resume opt-in preserved across refresh');
  assert.equal(doc.activeElement, lease8hBtn, 'active focus preserved across refresh');

  // 3. Submit Apply -> sends CSRF header + exact JSON body + updates ALL badges for task-above!
  const applyBtn = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-apply-btn'))[0];
  applyBtn.dispatch('click');
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, '/desk/autonomy');
  assert.equal(requests[0].init.headers['X-Quartermaster-Desk'], '1');
  assert.equal(requests[0].init.headers['Content-Type'], 'application/json');
  assert.deepEqual(requests[0].body, {
    bead: 'task-above',
    action: 'set',
    level: 8,
    lease_duration: '8h',
    resume_coordinator: true,
  });
  assert.equal(ctrl.isOpen(), false, 'popover closes after successful apply');
  assert.equal(qBadge.children[0].textContent, 'L8 · 8h left', 'questions badge updated in place');
  assert.equal(rebuiltFleetBadge.children[0].textContent, 'L8 · 8h left', 'fleet badge updated in place');
  assert.equal(qCard.getAttribute('data-filter-level'), 'L8 · 8h left');
  assert.equal(appliedCalls.length, 1);
  assert.match(notices[0].m, /notified coordinator/);

  // 4. Open on RUN: card -> resume checkbox NEVER shown even at L9, and non-bypass banner shown.
  runBadge.dispatch('click');
  assert.equal(ctrl.isOpen(), true);
  const banner = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-pop-banner'))[0];
  assert.match(banner.textContent, /RUN: command/);
  levelBtns[9].dispatch('click');
  assert.equal(resumeWrap.classList.contains('hidden'), true);
  assert.equal(resumeCb.checked, false);

  // Reset button is hidden when task has no override, visible on leased/overridden task.
  const resetBtn = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-reset-btn'))[0];
  assert.equal(resetBtn.classList.contains('hidden'), true);
  ipBadge.dispatch('click');
  assert.equal(resetBtn.classList.contains('hidden'), false);
  assert.match(resetBtn.textContent, /Reset to default \(L4\)/);

  // Ready PR card highlights Merge C6.
  readyBadge.dispatch('click');
  assert.equal(ctrl.getOpenState().selectedLevel, 6);
  assert.ok(levelBtns[6].textContent.includes('Unblocks C6'));

  // Escape closes and restores focus to anchor badge.
  doc.dispatch('keydown', { key: 'Escape' });
  assert.equal(ctrl.isOpen(), false);
  assert.equal(doc.activeElement, readyBadge);
});

test('self-host WebAuthn autonomy flow fetches target-bound assertion options and posts signed assertion', async () => {
  const api = loadAutonomyModule();
  const cat = sampleCatalog({ self_host: true });
  const { doc, makeSSRBadge } = createMockDOM(cat);

  const badge = makeSSRBadge('in-progress', 'task-sec', {
    effective_level: 4,
    global_level: 4,
    mark: 'L4',
  });
  doc.getElementById('in-progress-list').appendChild(badge);

  const calls = [];
  const fetchMock = async (url, init) => {
    calls.push({ url, headers: init.headers, body: JSON.parse(init.body) });
    if (url === '/desk/autonomy/assertion/options') {
      return {
        ok: true,
        status: 200,
        async text() {
          return JSON.stringify({
            challenge_id: 'ch-123',
            publicKey: {
              challenge: 'AQIDBA',
              rpId: 'desk.example.ts.net',
              timeout: 60000,
              userVerification: 'required',
              allowCredentials: [{ type: 'public-key', id: 'Y3JlZC0x' }],
            },
          });
        },
      };
    }
    return {
      ok: true,
      status: 200,
      async text() {
        return JSON.stringify({
          ok: true,
          bead: 'task-sec',
          action: 'set',
          level: 'L6',
          effective_level: 6,
          autonomy: { effective_level: 6, own_level: 6, has_override: true, global_level: 4, mark: 'L6' },
        });
      },
    };
  };

  const prevNav = globalThis.navigator;
  let credGetOpts = null;
  Object.defineProperty(globalThis, 'navigator', {
    configurable: true,
    value: {
      credentials: {
        async get(o) {
          credGetOpts = o;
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
    const ctrl = api.createAutonomyMenuController({
      document: doc,
      window: { innerWidth: 1400, innerHeight: 900, PublicKeyCredential: function PublicKeyCredential() {} },
      fetch: fetchMock,
    });
    ctrl.hydrateFromDOM();
    badge.dispatch('click');
    const levelBtns = findAll(ctrl.popover, (n) => n.getAttribute && n.getAttribute('data-autonomy-level') !== null);
    levelBtns[6].dispatch('click');
    const applyBtn = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-apply-btn'))[0];
    applyBtn.dispatch('click');
    await new Promise((r) => setTimeout(r, 15));

    assert.equal(calls.length, 2);
    assert.equal(calls[0].url, '/desk/autonomy/assertion/options');
    assert.equal(calls[0].headers['X-Quartermaster-Desk'], '1');
    assert.deepEqual(calls[0].body, { bead: 'task-sec', action: 'set', level: 6 });
    assert.ok(credGetOpts?.publicKey?.rpId === 'desk.example.ts.net');
    assert.equal(calls[1].url, '/desk/autonomy');
    assert.equal(calls[1].headers['X-Quartermaster-Desk'], '1');
    assert.equal(calls[1].body.webauthn_challenge_id, 'ch-123');
    assert.equal(calls[1].body.webauthn_assertion.id, 'cred-1');
    assert.equal(badge.children[0].textContent, 'L6');
  } finally {
    if (prevNav === undefined) delete globalThis.navigator;
    else Object.defineProperty(globalThis, 'navigator', { configurable: true, value: prevNav });
  }
});

test('autonomy popover renders untrusted task context strictly as text with zero XSS nodes', () => {
  const api = loadAutonomyModule();
  const xss = '<script>alert("xss")</script><img src=x onerror=alert(1)>';
  const cat = sampleCatalog();
  const { doc, makeSSRBadge } = createMockDOM(cat);
  const badge = makeSSRBadge('in-progress', 'task-xss', {
    effective_level: 2,
    global_level: 4,
    mark: 'L2',
    breaker_reason: xss,
    repo: xss,
    rollout_target: xss,
    rollout_class: 7,
  });
  doc.getElementById('in-progress-list').appendChild(badge);

  const ctrl = api.createAutonomyMenuController({
    document: doc,
    window: { innerWidth: 1400, innerHeight: 900 },
  });
  ctrl.hydrateFromDOM();
  badge.dispatch('click');

  assert.equal(findAll(ctrl.popover, (n) => n.tagName === 'SCRIPT' || n.tagName === 'IMG').length, 0);
  assert.ok(ctrl.popover.textContent.includes(xss), 'payload preserved safely as escaped text');
});

test('desk.js wires autonomy_menu.js into live /desk.json refreshes for #in-progress and #fleet', async () => {
  const cat = sampleCatalog();
  const { doc } = createMockDOM(cat);
  const storage = createStorage();
  const sessStorage = createStorage();
  const win = {
    document: doc,
    localStorage: storage,
    sessionStorage: sessStorage,
    location: { hash: '', reload() {} },
    innerWidth: 1400,
    innerHeight: 900,
    addEventListener() {},
  };

  const snapPayload = {
    version: 1,
    autonomy: cat,
    in_progress: [
      {
        bead: 'api-10',
        title: 'API work',
        priority: 1,
        status: 'in_progress',
        level: 'L4',
        autonomy: {
          effective_level: 4,
          global_level: 4,
          mark: 'L4',
          has_pr: true,
          pr_number: 101,
          merge_class: 6,
          unblock_level: 6,
        },
      },
    ],
    fleet: [
      {
        bead: 'api-10',
        title: 'API work',
        priority: 1,
        status: 'in_progress',
        group: 'Working',
        level: 'L4',
        autonomy: {
          effective_level: 4,
          global_level: 4,
          mark: 'L4',
          has_pr: true,
          pr_number: 101,
          merge_class: 6,
          unblock_level: 6,
        },
      },
    ],
    fleet_counts: { in_progress: 1, total_threads: 1, working: 1 },
    handoff_results: [{ id: 'dlg-1', kind: 'delegation_done', state: 'done', bead: 'api-10', title: 'Done' }],
  };

  const sandbox = {
    window: win,
    document: doc,
    URL,
    console,
    setTimeout: () => 1,
    clearTimeout: () => {},
    setInterval: () => 1,
    clearInterval: () => {},
    AbortController,
    TextDecoder,
    fetch: async (url) => {
      if (String(url).startsWith('/desk/events')) {
        return { ok: false, status: 503, async text() { return ''; } };
      }
      if (String(url).startsWith('/desk/snapshot')) {
        return {
          ok: true,
          status: 200,
          async text() {
            return JSON.stringify({
              snapshot: {
                stream_id: 's-1',
                last_seq: 1,
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                handoff_refs: [{ id: 'dlg-1', kind: 'delegation_done', subject: 'api-10' }],
              },
            });
          },
        };
      }
      if (String(url) === '/desk.json') {
        return {
          ok: true,
          status: 200,
          async text() {
            return JSON.stringify(snapPayload);
          },
        };
      }
      return { ok: true, status: 200, async text() { return '{}'; } };
    },
  };
  win.window = win;
  const ctx = vm.createContext(sandbox);
  vm.runInContext(markdownSource, ctx, { filename: 'markdown.js' });
  vm.runInContext(keybindsSource, ctx, { filename: 'keybinds.js' });
  vm.runInContext(filtersSource, ctx, { filename: 'filters.js' });
  vm.runInContext(autonomyMenuSource, ctx, { filename: 'autonomy_menu.js' });
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  await new Promise((r) => setTimeout(r, 40));

  const ipBtns = findAll(doc.getElementById('in-progress-list'), (n) => n.getAttribute?.('data-autonomy-bead') === 'api-10');
  const flBtns = findAll(doc.getElementById('fleet-list'), (n) => n.getAttribute?.('data-autonomy-bead') === 'api-10');
  assert.equal(ipBtns.length, 1, 'live-rendered #in-progress row has clickable autonomy badge');
  assert.equal(flBtns.length, 1, 'live-rendered #fleet row has clickable autonomy badge');
  assert.equal(ipBtns[0].textContent, 'L4▾');

  ipBtns[0].dispatch('click');
  const pop = doc.getElementById('qm-autonomy-popover');
  assert.ok(pop && !pop.classList.contains('hidden'), 'clicking live-rendered #in-progress badge opens popover');
  assert.ok(pop.textContent.includes('PR #101'));
  assert.ok(pop.textContent.includes('Unblocks C6'));
});

test('autonomy popover locks close controls while submitting and still triggers onUnauthorized on 401', async () => {
  const api = loadAutonomyModule();
  const cat = sampleCatalog();
  const { doc, makeSSRBadge } = createMockDOM(cat);
  const badge1 = makeSSRBadge('in-progress', 'task-1', { effective_level: 4, global_level: 4, mark: 'L4' });
  const badge2 = makeSSRBadge('in-progress', 'task-2', { effective_level: 4, global_level: 4, mark: 'L4' });
  doc.getElementById('in-progress-list').appendChild(badge1);
  doc.getElementById('in-progress-list').appendChild(badge2);

  let resolveFetch = null;
  let unauthorizedCount = 0;
  const ctrl = api.createAutonomyMenuController({
    document: doc,
    window: { innerWidth: 1400, innerHeight: 900 },
    fetch: () =>
      new Promise((resolve) => {
        resolveFetch = resolve;
      }),
    onUnauthorized: () => {
      unauthorizedCount += 1;
    },
  });
  ctrl.hydrateFromDOM();

  badge1.dispatch('click');
  const levelBtns = findAll(ctrl.popover, (n) => n.getAttribute?.('data-autonomy-level') !== null);
  levelBtns[6].dispatch('click');
  const applyBtn = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-apply-btn'))[0];
  const closeBtn = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-pop-close'))[0];
  const cancelBtn = findAll(ctrl.popover, (n) => n.classList?.contains('autonomy-cancel-btn'))[0];

  applyBtn.dispatch('click');
  assert.equal(ctrl.getOpenState().submitting, true);
  assert.equal(closeBtn.disabled, true, 'closeBtn must be disabled while submitting');
  assert.equal(cancelBtn.disabled, true, 'cancelBtn must be disabled while submitting');

  // Mid-flight closeBtn, cancelBtn, Escape, and clicking another badge must NOT close/null openState.
  closeBtn.dispatch('click');
  cancelBtn.dispatch('click');
  doc.dispatch('keydown', { key: 'Escape' });
  badge2.dispatch('click');
  assert.equal(ctrl.isOpen(), true);
  assert.equal(ctrl.getOpenState().bead, 'task-1');

  // Resolve in-flight POST with 401 -> onUnauthorized fires and submitting clears cleanly.
  resolveFetch({
    ok: false,
    status: 401,
    async text() {
      return JSON.stringify({ error: 'locked', auth_required: true });
    },
  });
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(unauthorizedCount, 1, 'onUnauthorized must fire on 401');
  assert.equal(ctrl.getOpenState().submitting, false);
  assert.equal(closeBtn.disabled, false);
});
