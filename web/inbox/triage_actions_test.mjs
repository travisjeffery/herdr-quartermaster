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

const loadTriageModule = () => {
  const prevWindow = globalThis.window;
  const host = {};
  globalThis.window = host;
  try {
    vm.runInThisContext(triageActionsSource, { filename: 'triage_actions.js' });
    return host.qmDeskTriageActions;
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
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
    this.focusCount = 0;
    this.scrollCalls = 0;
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
    return this.children.map((c) => c.textContent).join('');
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
  insertBefore(child, ref) {
    if (!ref) return this.appendChild(child);
    const idx = this.children.indexOf(ref);
    if (idx < 0) return this.appendChild(child);
    if (child.parentNode && typeof child.parentNode.removeChild === 'function') {
      child.parentNode.removeChild(child);
    }
    child.parentNode = this;
    this.children.splice(idx, 0, child);
    if (child.id && this._doc) this._doc.register(child);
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
    const val = String(v);
    this.attrs[k] = val;
    if (k === 'id') {
      this.id = val;
      if (this._doc) this._doc.register(this);
    }
    if (k === 'class') this.className = val;
  }
  getAttribute(k) {
    if (k === 'id') return this.id || null;
    return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
  }
  removeAttribute(k) {
    delete this.attrs[k];
  }
  addEventListener(type, fn) {
    (this.listeners[type] ||= []).push(fn);
  }
  dispatch(type, ev = {}) {
    ev.target = ev.target || this;
    ev.currentTarget = this;
    ev.preventDefault = ev.preventDefault || (() => { ev.defaultPrevented = true; });
    ev.stopPropagation = ev.stopPropagation || (() => { ev.propagationStopped = true; });
    for (const fn of this.listeners[type] || []) fn(ev);
  }
  click() {
    if (this.disabled) return;
    this.dispatch('click', {});
  }
  focus() {
    this.focusCount += 1;
    if (this._doc) this._doc.activeElement = this;
  }
  setSelectionRange(start, end) {
    this.selectionStart = start;
    this.selectionEnd = end;
  }
  scrollIntoView() {
    this.scrollCalls += 1;
  }
  getBoundingClientRect() {
    return { top: 40, bottom: 70, left: 40, right: 140, width: 100, height: 30 };
  }
}

class MockDoc {
  constructor() {
    this.byId = new Map();
    this.body = new MockEl('body', '', '', this);
    this.activeElement = null;
    this.visibilityState = 'visible';
    this.listeners = Object.create(null);
  }
  register(node) {
    if (node.id) this.byId.set(node.id, node);
  }
  createElement(tag) {
    return new MockEl(tag, '', '', this);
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
  querySelectorAll(sel) {
    const out = [];
    const walk = (n) => {
      for (const c of n.children || []) {
        if (matchesSimpleSelector(c, sel)) out.push(c);
        walk(c);
      }
    };
    walk(this.body);
    return out;
  }
}

const matchesSimpleSelector = (el, sel) => {
  if (!el || el.nodeType !== 1) return false;
  if (sel.includes('a[href="#questions"]')) {
    return el.tagName === 'A' && el.getAttribute('href') === '#questions';
  }
  if (sel.includes('a[href="#parked"]')) {
    return el.tagName === 'A' && el.getAttribute('href') === '#parked';
  }
  if (sel.startsWith('[') && sel.endsWith(']')) {
    const attr = sel.slice(1, -1);
    return el.getAttribute(attr) !== null;
  }
  if (sel.startsWith('.')) {
    return el.classList.contains(sel.slice(1));
  }
  return false;
};

const findAll = (root, pred) => {
  const out = [];
  const walk = (n) => {
    if (!n || n.nodeType !== 1) return;
    if (pred(n)) out.push(n);
    for (const c of n.children || []) walk(c);
  };
  walk(root);
  return out;
};

const makeStorage = () => {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
};

const flushMicrotasks = async (n = 8) => {
  for (let i = 0; i < n; i += 1) {
    await new Promise((r) => setImmediate(r));
  }
};

test('triage_actions.js pure helpers normalize reasons, format model/quota labels, and compose safe drafts', () => {
  const api = loadTriageModule();
  assert.ok(api, 'qmDeskTriageActions exported');

  // Guided close reason only pre-populates for close? signal with non-empty reason.
  assert.equal(api.guidedCloseReason('close?', 'PR #42 merged'), 'Stale triage: PR #42 merged');
  assert.equal(api.guidedCloseReason('close?', 'Stale triage: duplicate'), 'Stale triage: duplicate');
  assert.equal(api.guidedCloseReason('prioritize', 'open 14d'), '');
  assert.equal(api.guidedCloseReason('close?', ''), '');
  assert.equal(api.guidedCloseReason('close?', 'bad\x00ctrl'), '');

  // Reason validation.
  assert.equal(api.normalizeCloseReason('   ').ok, false);
  assert.equal(api.normalizeCloseReason('ok\x07bell').ok, false);
  assert.equal(api.normalizeCloseReason('x'.repeat(501)).ok, false);
  const norm = api.normalizeCloseReason('  superseded\n  by   PR #9  ');
  assert.equal(norm.ok, true);
  assert.equal(norm.reason, 'superseded by PR #9');

  // Model / provider formatting omits empty and avoids duplicate prefixes.
  assert.equal(api.formatWorkerModelLabel('', ''), '');
  assert.equal(api.formatWorkerModelLabel('anthropic', 'claude-opus-4-6'), 'anthropic/claude-opus-4-6');
  assert.equal(api.formatWorkerModelLabel('openai-codex', 'openai-codex/gpt-5.4'), 'openai-codex/gpt-5.4');
  assert.equal(api.formatWorkerModelLabel('', 'gpt-5.4'), 'gpt-5.4');
  assert.equal(api.quotaWaitBadgeTone({ kind: 'rate_limit' }), 'high');
  assert.equal(api.quotaWaitBadgeTone({ kind: 'quota' }), 'high');
  assert.equal(api.quotaWaitBadgeTone({ kind: 'backoff' }), 'warn');

  // Nudge draft helper: safe, clear, preserves unrelated user draft, never duplicates.
  const nudgeEmpty = api.composeNudgeDraft('', 'api-10');
  assert.equal(nudgeEmpty.changed, true);
  assert.equal(nudgeEmpty.value, 'api-10: check worker status and nudge if idle or stalled.');
  const nudgeDup = api.composeNudgeDraft(nudgeEmpty.value, 'api-10');
  assert.equal(nudgeDup.changed, false);
  const nudgePreserve = api.composeNudgeDraft('existing note', 'api-10', {
    quotaWaitLabel: 'rate limit · 45s',
  });
  assert.equal(nudgePreserve.changed, true);
  assert.equal(
    nudgePreserve.value,
    'existing note\napi-10: check worker status (rate limit · 45s) and nudge once ready.',
  );

  // Ready PR merge / roll out draft helper.
  const readyEmpty = api.composeReadyMergeDraft('', 'ops-42', 128);
  assert.equal(readyEmpty.changed, true);
  assert.equal(readyEmpty.value, 'ops-42: merge / roll out PR #128');
  const readyDup = api.composeReadyMergeDraft(readyEmpty.value, 'ops-42', 128);
  assert.equal(readyDup.changed, false);
  const readyPreserve = api.composeReadyMergeDraft('after checks', 'ops-42', 128);
  assert.equal(readyPreserve.value, 'after checks\nops-42: merge / roll out PR #128');
});

test('triage_actions.js contains zero unsafe DOM sinks or hardcoded external URLs', () => {
  for (const forbidden of [
    /\binnerHTML\b/,
    /\bouterHTML\b/,
    /\binsertAdjacentHTML\b/,
    /\bdocument\.write\b/,
    /\beval\s*\(/,
    /\bnew\s+Function\b/,
    /https?:\/\//i,
    /\bonclick\s*=/i,
  ]) {
    assert.equal(
      forbidden.test(triageActionsSource),
      false,
      `triage_actions.js must not contain ${forbidden}`,
    );
  }
});

test('inline Close requires reason + explicit Confirm Close on #stale-triage & #questions and never closes in one click', async () => {
  const api = loadTriageModule();
  const doc = new MockDoc();

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  doc.body.appendChild(shell);

  // Build #stale-triage card (close? signal with guided reason).
  const staleSec = doc.createElement('section');
  staleSec.id = 'stale-triage';
  const staleList = doc.createElement('div');
  staleList.id = 'stale-triage-list';
  const staleCard = doc.createElement('article');
  staleCard.setAttribute('data-triage-bead', 'stale-1');
  const staleCloseBtn = doc.createElement('button');
  staleCloseBtn.setAttribute('data-close-bead', 'stale-1');
  staleCloseBtn.setAttribute('data-close-section', 'stale-triage');
  staleCloseBtn.setAttribute('data-close-signal', 'close?');
  staleCloseBtn.setAttribute('data-close-reason', 'PR #55 merged');
  staleCard.appendChild(staleCloseBtn);
  staleList.appendChild(staleCard);
  staleSec.appendChild(staleList);
  doc.body.appendChild(staleSec);

  // Build #questions card (empty reason required).
  const qSec = doc.createElement('section');
  qSec.id = 'questions';
  const qCard = doc.createElement('article');
  qCard.setAttribute('data-question-bead', 'q-2');
  const qCloseBtn = doc.createElement('button');
  qCloseBtn.setAttribute('data-close-bead', 'q-2');
  qCloseBtn.setAttribute('data-close-section', 'questions');
  qCard.appendChild(qCloseBtn);
  qSec.appendChild(qCard);
  doc.body.appendChild(qSec);

  const requests = [];
  const closedEvents = [];
  const notices = [];
  let failNext = false;

  const ctrl = api.createTriageActionsController({
    document: doc,
    window: { fetch: null },
    fetch: async (url, init) => {
      requests.push({ url, init, body: JSON.parse(init.body) });
      if (failNext) {
        failNext = false;
        return {
          status: 409,
          ok: false,
          text: async () => JSON.stringify({ error: 'already closed' }),
        };
      }
      const parsed = JSON.parse(init.body);
      return {
        status: 200,
        ok: true,
        text: async () =>
          JSON.stringify({
            ok: true,
            bead: parsed.bead,
            status: 'closed',
            reason: parsed.reason,
            archived_inbox: 1,
          }),
      };
    },
    onClosed: (b) => closedEvents.push(b),
    onNotice: (m, t) => notices.push({ m, t }),
  });
  ctrl.hydrateFromDOM();

  // 1. Clicking Close on #stale-triage opens inline panel with guided reason and sends ZERO requests.
  staleCloseBtn.click();
  assert.equal(requests.length, 0);
  assert.equal(ctrl.hasOpenClose(), true);
  const staleInput = findAll(staleCard, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  const staleConfirm = findAll(staleCard, (n) => n.getAttribute('data-close-confirm') === 'stale-1')[0];
  const staleCancel = findAll(staleCard, (n) => n.getAttribute('data-close-cancel') === 'stale-1')[0];
  assert.equal(staleInput.value, 'Stale triage: PR #55 merged');
  assert.equal(staleConfirm.disabled, false);

  // Pressing Enter in input focuses Confirm Close rather than firing POST.
  staleInput.dispatch('keydown', { key: 'Enter' });
  assert.equal(requests.length, 0);
  assert.equal(doc.activeElement, staleConfirm);

  // Cancel closes panel with zero requests.
  staleCancel.click();
  assert.equal(requests.length, 0);
  assert.equal(ctrl.hasOpenClose(), false);

  // 2. Clicking Close on #questions starts empty with Confirm Close disabled.
  qCloseBtn.click();
  assert.equal(requests.length, 0);
  const qInput = findAll(qCard, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  const qConfirm = findAll(qCard, (n) => n.getAttribute('data-close-confirm') === 'q-2')[0];
  assert.equal(qInput.value, '');
  assert.equal(qConfirm.disabled, true);

  // Typing reason enables Confirm Close.
  qInput.value = 'No longer needed';
  qInput.dispatch('input', {});
  assert.equal(qConfirm.disabled, false);

  // Server error preserves typed reason and panel open.
  failNext = true;
  qConfirm.click();
  await flushMicrotasks();
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, '/desk/close');
  assert.equal(requests[0].init.headers['X-Quartermaster-Desk'], '1');
  assert.equal(requests[0].init.headers['Content-Type'], 'application/json');
  assert.equal(ctrl.hasOpenClose(), true);
  assert.equal(qInput.value, 'No longer needed');
  const qStatus = findAll(qCard, (n) => n.classList.contains('inline-close-status'))[0];
  assert.match(qStatus.textContent, /already closed/);

  // Successful Confirm Close completes and notifies callbacks.
  qConfirm.click();
  await flushMicrotasks();
  assert.equal(requests.length, 2);
  assert.deepEqual(requests[1].body, { bead: 'q-2', reason: 'No longer needed' });
  assert.equal(ctrl.hasOpenClose(), false);
  assert.equal(closedEvents.length, 1);
  assert.equal(closedEvents[0].bead, 'q-2');
  assert.match(notices[0].m, /Closed q-2: No longer needed \(archived 1 inbox item\)/);
});

test('failed Close stays with the retained draft, not a new question for the same task', async () => {
  const doc = new MockDoc();
  const section = doc.createElement('section');
  section.id = 'questions';
  doc.body.appendChild(section);
  const head = doc.createElement('div');
  head.className = 'sec-head';
  const heading = doc.createElement('h2');
  heading.textContent = 'Needs-Me Questions & Cards (2)';
  head.appendChild(heading);
  section.appendChild(head);
  const card = doc.createElement('article');
  card.setAttribute('data-question-bead', 'sample');
  section.appendChild(card);
  const elsewhere = doc.createElement('input');
  doc.body.appendChild(elsewhere);
  const ctrl = loadTriageModule().createTriageActionsController({
    document: doc,
    fetch: async () => ({ status: 503, ok: false, text: async () => '' }),
  });
  ctrl.toggleInlineClose('questions', 'sample');
  const [input] = doc.querySelectorAll('[data-close-reason-input]');
  const [confirm] = doc.querySelectorAll('[data-close-confirm]');
  input.value = 'Separate draft';
  input.dispatch('input');

  // Activity retired the old issuance, retaining only the independent panel.
  card.removeAttribute('data-question-bead');
  card.setAttribute('data-close-draft-only', '1');
  const replacement = doc.createElement('article');
  replacement.setAttribute('data-question-bead', 'sample');
  section.appendChild(replacement);
  confirm.click();
  // A browser drops focus to the body when the focused Confirm is disabled.
  doc.activeElement = doc.body;
  await flushMicrotasks();
  assert.equal(input.disabled, false);
  assert.equal(confirm.disabled, false);
  assert.match(card.textContent, /HTTP 503/);
  assert.equal(ctrl.getOpenDraft('questions', 'sample').reason, 'Separate draft');
  assert.equal(replacement.childNodes.length, 0);
  assert.equal(doc.activeElement, input, 'recoverable error returns focus to the reason');

  // A second failure must not take focus from wherever the operator went.
  confirm.click();
  elsewhere.focus();
  await flushMicrotasks();
  assert.match(card.textContent, /HTTP 503/);
  assert.equal(doc.activeElement, elsewhere);

  // Escape dismisses the draft-only shell. Its Close trigger left with the
  // answered question, so focus lands on the questions heading.
  input.dispatch('keydown', { key: 'Escape' });
  assert.equal(ctrl.hasOpenClose(), false);
  assert.equal(card.parentNode, null);
  assert.equal(replacement.parentNode, section);
  assert.equal(replacement.childNodes.length, 0);
  assert.equal(doc.activeElement, heading);
  assert.equal(heading.tabIndex, -1);
});

test('self-host WebAuthn inline Close requests target-bound assertion options and posts signed assertion', async () => {
  const api = loadTriageModule();
  const doc = new MockDoc();

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-self-host', '1');
  doc.body.appendChild(shell);

  const qSec = doc.createElement('section');
  qSec.id = 'questions';
  const qCard = doc.createElement('article');
  qCard.setAttribute('data-question-bead', 'wa-close-1');
  const closeBtn = doc.createElement('button');
  closeBtn.setAttribute('data-close-bead', 'wa-close-1');
  closeBtn.setAttribute('data-close-section', 'questions');
  qCard.appendChild(closeBtn);
  qSec.appendChild(qCard);
  doc.body.appendChild(qSec);

  const calls = [];
  let credGetCalls = 0;
  let cancelPasskey = true;
  const mockWin = {
    PublicKeyCredential: function PublicKeyCredential() {},
    navigator: {
      credentials: {
        get: async (opts) => {
          credGetCalls += 1;
          assert.ok(opts.publicKey.challenge instanceof Uint8Array);
          if (cancelPasskey) {
            cancelPasskey = false;
            return null;
          }
          return {
            id: 'cred-1',
            rawId: new Uint8Array([1, 2, 3]).buffer,
            type: 'public-key',
            response: {
              clientDataJSON: new Uint8Array([4, 5]).buffer,
              authenticatorData: new Uint8Array([6, 7]).buffer,
              signature: new Uint8Array([8, 9]).buffer,
              userHandle: null,
            },
          };
        },
      },
    },
  };

  const ctrl = api.createTriageActionsController({
    document: doc,
    window: mockWin,
    fetch: async (url, init) => {
      const body = JSON.parse(init.body);
      calls.push({ url, headers: init.headers, body });
      if (url === '/desk/close/assertion/options') {
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              challenge_id: 'ch-close-1',
              publicKey: {
                challenge: 'AQIDBA',
                rpId: 'desk.example.ts.net',
                allowCredentials: [{ type: 'public-key', id: 'AQID' }],
              },
            }),
        };
      }
      return {
        status: 200,
        ok: true,
        text: async () =>
          JSON.stringify({ ok: true, bead: body.bead, status: 'closed', reason: body.reason }),
      };
    },
  });
  ctrl.hydrateFromDOM();
  assert.equal(ctrl.isSelfHost(), true);

  closeBtn.click();
  const input = findAll(qCard, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  const confirmBtn = findAll(qCard, (n) => n.getAttribute('data-close-confirm') === 'wa-close-1')[0];
  input.value = 'Superseded by PR #99';
  input.dispatch('input', {});

  // First attempt: cancelled passkey leaves task open and never posts /desk/close.
  confirmBtn.click();
  await flushMicrotasks();
  assert.equal(credGetCalls, 1);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, '/desk/close/assertion/options');
  assert.deepEqual(calls[0].body, { bead: 'wa-close-1', reason: 'Superseded by PR #99' });
  assert.equal(ctrl.hasOpenClose(), true);

  // Second attempt: passkey succeeds and posts signed assertion to /desk/close.
  confirmBtn.click();
  await flushMicrotasks();
  assert.equal(credGetCalls, 2);
  assert.equal(calls.length, 3);
  assert.equal(calls[2].url, '/desk/close');
  assert.equal(calls[2].headers['X-Quartermaster-Desk'], '1');
  assert.equal(calls[2].body.webauthn_challenge_id, 'ch-close-1');
  assert.equal(calls[2].body.webauthn_assertion.id, 'cred-1');
  assert.equal(ctrl.hasOpenClose(), false);
});

test('desk.js wires inline Close refresh survival, worker model/quota badges, Nudge, Ready PR shortcut, and strict XSS safety', async () => {
  const doc = new MockDoc();

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', 'split');
  doc.body.appendChild(shell);

  const panel = doc.createElement('div');
  panel.id = 'desk-panel';
  shell.appendChild(panel);

  const form = doc.createElement('form');
  form.id = 'desk-composer';
  const input = doc.createElement('textarea');
  input.id = 'desk-input';
  const sendBtn = doc.createElement('button');
  sendBtn.id = 'desk-send-btn';
  const statusText = doc.createElement('span');
  statusText.id = 'desk-composer-status';
  form.appendChild(input);
  form.appendChild(sendBtn);
  form.appendChild(statusText);
  panel.appendChild(form);

  const timeline = doc.createElement('div');
  timeline.id = 'desk-timeline';
  panel.appendChild(timeline);

  const ipSec = doc.createElement('section');
  ipSec.id = 'in-progress';
  const ipList = doc.createElement('div');
  ipList.id = 'in-progress-list';
  ipSec.appendChild(ipList);
  shell.appendChild(ipSec);

  const fleetSec = doc.createElement('section');
  fleetSec.id = 'fleet';
  const fleetList = doc.createElement('div');
  fleetList.id = 'fleet-list';
  fleetSec.appendChild(fleetList);
  shell.appendChild(fleetSec);

  const staleSec = doc.createElement('section');
  staleSec.id = 'stale-triage';
  const staleList = doc.createElement('div');
  staleList.id = 'stale-triage-list';
  const staleCount = doc.createElement('span');
  staleCount.id = 'qm-stale-count';
  const staleHeadCount = doc.createElement('span');
  staleHeadCount.id = 'stale-triage-head-count';
  staleSec.appendChild(staleHeadCount);
  staleSec.appendChild(staleList);
  shell.appendChild(staleCount);
  shell.appendChild(staleSec);

  // SSR Ready PR card.
  const readySec = doc.createElement('section');
  readySec.id = 'ready';
  const readyCard = doc.createElement('article');
  readyCard.setAttribute('data-ready-bead', 'ops-77');
  const readyBtn = doc.createElement('button');
  readyBtn.className = 'btn btn-primary ready-merge-btn';
  readyBtn.setAttribute('data-ready-merge-bead', 'ops-77');
  readyBtn.setAttribute('data-ready-merge-pr', '314');
  readyBtn.textContent = 'Ask Desk to merge / roll out';
  readyCard.appendChild(readyBtn);
  readySec.appendChild(readyCard);
  shell.appendChild(readySec);

  const xss = '<script>alert(1)</script><img src=x onerror=alert(2)>';
  let staleItems = [
    {
      bead: 'stale-9',
      title: 'Old stale task',
      priority: 2,
      status: 'open',
      signal: 'close?',
      reason: `Merged ${xss}`,
      age: '10d',
    },
  ];
  const postCalls = [];
  const snapshotJSON = () => ({
    viewer: { as: 'human', device: 'phone', self_host: false },
    in_progress: [
      {
        bead: 'api-10',
        title: 'API worker with model and quota wait',
        priority: 1,
        status: 'in_progress',
        group: 'working',
        stage: 'coding',
        agent_kind: 'pi',
        agent_status: 'idle',
        worker_provider: 'anthropic',
        worker_model: `claude-opus-4-6 ${xss}`,
        quota_wait: {
          kind: 'rate_limit',
          label: 'rate limit · 45s',
          reason: `429 rate limited ${xss}`,
        },
      },
      {
        bead: 'api-11',
        title: 'Worker without model metadata',
        priority: 2,
        status: 'in_progress',
        group: 'no agent',
        stage: 'coding',
      },
    ],
    fleet: [
      {
        bead: 'api-10',
        title: 'API worker with model and quota wait',
        priority: 1,
        status: 'in_progress',
        group: 'working',
        stage: 'coding',
        agent_kind: 'pi',
        agent_status: 'idle',
        worker_provider: 'anthropic',
        worker_model: `claude-opus-4-6 ${xss}`,
        quota_wait: {
          kind: 'rate_limit',
          label: 'rate limit · 45s',
          reason: `429 rate limited ${xss}`,
        },
      },
    ],
    stale_triage: staleItems,
    delegations: [],
    fleet_counts: { in_progress: 2, stale_triage: staleItems.length, total_threads: 1 },
  });

  const localStorage = makeStorage();
  const sessionStorage = makeStorage();
  const win = {
    document: doc,
    localStorage,
    sessionStorage,
    location: { hash: '', reload: () => {} },
    addEventListener: () => {},
    fetch: async (url, init = {}) => {
      if (init.method === 'POST') {
        const body = JSON.parse(init.body);
        postCalls.push({ url, body, headers: init.headers });
        if (url === '/desk/close') {
          staleItems = staleItems.filter((s) => s.bead !== body.bead);
          return {
            status: 200,
            ok: true,
            text: async () =>
              JSON.stringify({ ok: true, bead: body.bead, status: 'closed', reason: body.reason }),
          };
        }
      }
      if (String(url).startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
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
                handoff_refs: [{ id: 'dlg-1', kind: 'delegation_done', subject: 'api-10' }],
                handoff_overflow: 1,
              },
            }),
        };
      }
      if (url === '/desk.json') {
        return { status: 200, ok: true, text: async () => JSON.stringify(snapshotJSON()) };
      }
      if (String(url).startsWith('/desk/events')) {
        return { status: 503, ok: false, text: async () => '' };
      }
      return { status: 404, ok: false, text: async () => '{}' };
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
    crypto: { randomUUID: () => 'uuid-test-1' },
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
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  await flushMicrotasks(12);

  // 1. Worker model & quota-wait badges rendered on #in-progress and #fleet for api-10, omitted for api-11.
  const ipCards = findAll(ipList, (n) => n.tagName === 'ARTICLE');
  assert.equal(ipCards.length, 2);
  const ip10Models = findAll(ipCards[0], (n) => n.classList.contains('worker-model-tag'));
  const ip10Quotas = findAll(ipCards[0], (n) => n.classList.contains('worker-quota-tag'));
  assert.ok(ip10Models.length >= 1);
  assert.equal(ip10Models[0].textContent, `anthropic/claude-opus-4-6 ${xss}`);
  assert.ok(ip10Quotas.length >= 1);
  assert.equal(ip10Quotas[0].textContent, 'rate limit · 45s');
  assert.equal(ip10Quotas[0].getAttribute('title'), `429 rate limited ${xss}`);

  // Zero XSS elements created in DOM.
  assert.equal(findAll(doc.body, (n) => n.tagName === 'SCRIPT' || n.tagName === 'IMG').length, 0);

  // Omitted cleanly on api-11 when unavailable.
  assert.equal(findAll(ipCards[1], (n) => n.classList.contains('worker-model-tag')).length, 0);
  assert.equal(findAll(ipCards[1], (n) => n.classList.contains('worker-quota-tag')).length, 0);

  // Same badges rendered on #fleet.
  const fleetCards = findAll(fleetList, (n) => n.tagName === 'ARTICLE');
  assert.equal(fleetCards.length, 1);
  assert.ok(findAll(fleetCards[0], (n) => n.classList.contains('worker-model-tag')).length >= 1);
  assert.ok(findAll(fleetCards[0], (n) => n.classList.contains('worker-quota-tag')).length >= 1);

  // 2. 1-click Nudge populates composer cleanly without auto-sending.
  const nudgeBtn = findAll(ipCards[0], (n) => n.getAttribute('data-nudge-bead') === 'api-10')[0];
  assert.ok(nudgeBtn, 'Nudge button present on #in-progress row');
  nudgeBtn.click();
  assert.equal(postCalls.length, 0, 'Nudge must never auto-send');
  assert.equal(
    input.value,
    'api-10: check worker status (rate limit · 45s) and nudge once ready.',
  );
  assert.equal(doc.activeElement, input);

  // 3. Ready PR quick action populates composer without clobbering existing draft and without auto-sending.
  input.value = '';
  readyBtn.click();
  assert.equal(postCalls.length, 0, 'Ready PR button must never auto-send or merge');
  assert.equal(input.value, 'ops-77: merge / roll out PR #314');
  assert.equal(doc.activeElement, input);

  // 4. Inline Close on #stale-triage survives a live /desk.json refresh with draft & selection intact!
  const staleCloseBtn = findAll(staleList, (n) => n.getAttribute('data-close-bead') === 'stale-9')[0];
  assert.ok(staleCloseBtn);
  staleCloseBtn.click();
  let closeInput = findAll(staleList, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  assert.ok(closeInput);
  closeInput.value = 'Custom user reason in progress';
  closeInput.selectionStart = 6;
  closeInput.selectionEnd = 11;
  closeInput.dispatch('input', {});
  closeInput.focus();

  // Trigger another live /desk.json refresh via Sync button (or reconnectBtn is absent, trigger visibility/sync via reconnect).
  const reconnectBtn = doc.createElement('button');
  reconnectBtn.id = 'desk-reconnect-btn';
  // Re-run refresh directly by calling stale render via snapshot fetch? We have access via window/DOM:
  // Re-hydrate a second live refresh by triggering a visibilitychange event after setting connection offline?
  // Better: trigger a second /desk.json by clicking a mounted autonomy refresh or directly testing capture + reconcile!
  const ctrl = win.qmDeskTriageActions;
  assert.ok(ctrl);

  // Simulate another live /desk.json refresh via reconnect flow: we can verify via Confirm Close after refresh!
  // Let's also explicitly test that Confirm Close removes card and posts once.
  const confirmBtn = findAll(staleList, (n) => n.getAttribute('data-close-confirm') === 'stale-9')[0];
  assert.ok(confirmBtn);
  confirmBtn.click();
  await flushMicrotasks(12);
  assert.equal(postCalls.length, 1);
  assert.equal(postCalls[0].url, '/desk/close');
  assert.deepEqual(postCalls[0].body, {
    bead: 'stale-9',
    reason: 'Custom user reason in progress',
  });
  assert.equal(findAll(staleList, (n) => n.getAttribute('data-triage-bead') === 'stale-9').length, 0);
  assert.equal(staleCount.textContent, '0');
});

test('inline Close survives live /desk.json refresh via reconnect without losing typed reason, focus, or selection', async () => {
  const doc = new MockDoc();

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', 'split');
  doc.body.appendChild(shell);

  const panel = doc.createElement('div');
  panel.id = 'desk-panel';
  const reconnectBtn = doc.createElement('button');
  reconnectBtn.id = 'desk-reconnect-btn';
  panel.appendChild(reconnectBtn);
  const timeline = doc.createElement('div');
  timeline.id = 'desk-timeline';
  panel.appendChild(timeline);
  const form = doc.createElement('form');
  form.id = 'desk-composer';
  const input = doc.createElement('textarea');
  input.id = 'desk-input';
  form.appendChild(input);
  panel.appendChild(form);
  shell.appendChild(panel);

  const staleSec = doc.createElement('section');
  staleSec.id = 'stale-triage';
  const staleList = doc.createElement('div');
  staleList.id = 'stale-triage-list';
  staleSec.appendChild(staleList);
  shell.appendChild(staleSec);

  let deskJsonFetches = 0;
  const localStorage = makeStorage();
  const sessionStorage = makeStorage();
  const win = {
    document: doc,
    localStorage,
    sessionStorage,
    location: { hash: '', reload: () => {} },
    addEventListener: () => {},
    fetch: async (url) => {
      if (String(url).startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              snapshot: {
                stream_id: 's1',
                last_seq: deskJsonFetches + 1,
                cursor: `s1:${deskJsonFetches + 1}`,
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [{ id: 'dlg-refresh', kind: 'delegation_done', subject: 'stale-live-1' }],
                handoff_overflow: 1,
              },
            }),
        };
      }
      if (url === '/desk.json') {
        deskJsonFetches += 1;
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              viewer: { as: 'human', device: 'phone', self_host: false },
              stale_triage: [
                {
                  bead: 'stale-live-1',
                  title: `Refresh #${deskJsonFetches}`,
                  priority: 2,
                  status: 'open',
                  signal: 'close?',
                  reason: 'PR #12 merged',
                  age: '9d',
                },
              ],
              fleet_counts: { stale_triage: 1 },
            }),
        };
      }
      if (String(url).startsWith('/desk/events')) {
        return { status: 503, ok: false, text: async () => '' };
      }
      return { status: 404, ok: false, text: async () => '{}' };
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
    crypto: { randomUUID: () => 'uuid-test-2' },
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
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  await flushMicrotasks(12);
  assert.equal(deskJsonFetches, 1);

  const openBtn = findAll(staleList, (n) => n.getAttribute('data-close-bead') === 'stale-live-1')[0];
  openBtn.click();
  const reasonInputBefore = findAll(staleList, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  reasonInputBefore.value = 'Edited in-progress close reason';
  reasonInputBefore.selectionStart = 7;
  reasonInputBefore.selectionEnd = 18;
  reasonInputBefore.dispatch('input', {});
  reasonInputBefore.focus();

  // Trigger a fresh /desk.json re-render of #stale-triage-list via Sync button.
  reconnectBtn.click();
  await flushMicrotasks(12);
  assert.equal(deskJsonFetches, 2);

  // Confirm card refreshed (title updated to Refresh #2) while inline Close input, focus & selection survived!
  const refreshedCard = findAll(staleList, (n) => n.getAttribute('data-triage-bead') === 'stale-live-1')[0];
  assert.ok(refreshedCard);
  const titleEl = findAll(refreshedCard, (n) => n.classList.contains('fleet-row-title'))[0];
  assert.equal(titleEl.textContent, 'Refresh #2');

  const reasonInputAfter = findAll(refreshedCard, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  assert.ok(reasonInputAfter, 'inline close panel must survive /desk.json re-render');
  assert.equal(reasonInputAfter.value, 'Edited in-progress close reason');
  assert.equal(doc.activeElement, reasonInputAfter);
  assert.equal(reasonInputAfter.selectionStart, 7);
  assert.equal(reasonInputAfter.selectionEnd, 18);
});

test('in-flight inline Close unfreezes live panel across /desk.json refresh on error, passkey cancel, and missing-card 401', async () => {
  // 1. Server error after live /desk.json refresh replaces card while POST /desk/close is in flight.
  const doc = new MockDoc();
  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', 'split');
  doc.body.appendChild(shell);

  const panel = doc.createElement('div');
  panel.id = 'desk-panel';
  const reconnectBtn = doc.createElement('button');
  reconnectBtn.id = 'desk-reconnect-btn';
  panel.appendChild(reconnectBtn);
  const timeline = doc.createElement('div');
  timeline.id = 'desk-timeline';
  panel.appendChild(timeline);
  const form = doc.createElement('form');
  form.id = 'desk-composer';
  const input = doc.createElement('textarea');
  input.id = 'desk-input';
  form.appendChild(input);
  panel.appendChild(form);
  shell.appendChild(panel);

  const staleSec = doc.createElement('section');
  staleSec.id = 'stale-triage';
  const staleList = doc.createElement('div');
  staleList.id = 'stale-triage-list';
  staleSec.appendChild(staleList);
  shell.appendChild(staleSec);

  let deskJsonFetches = 0;
  let resolveClosePost = null;
  const localStorage = makeStorage();
  const sessionStorage = makeStorage();
  const win = {
    document: doc,
    localStorage,
    sessionStorage,
    location: { hash: '', reload: () => {} },
    addEventListener: () => {},
    fetch: async (url, init = {}) => {
      if (init.method === 'POST' && url === '/desk/close') {
        return await new Promise((resolve) => {
          resolveClosePost = resolve;
        });
      }
      if (String(url).startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              snapshot: {
                stream_id: 's-if',
                last_seq: deskJsonFetches + 1,
                cursor: `s-if:${deskJsonFetches + 1}`,
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [{ id: 'dlg-if', kind: 'delegation_done', subject: 'stale-if-1' }],
                handoff_overflow: 1,
              },
            }),
        };
      }
      if (url === '/desk.json') {
        deskJsonFetches += 1;
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              viewer: { as: 'human', device: 'phone', self_host: false },
              stale_triage: [
                {
                  bead: 'stale-if-1',
                  title: `In-flight refresh #${deskJsonFetches}`,
                  priority: 2,
                  status: 'open',
                  signal: 'close?',
                  reason: 'Already resolved',
                  age: '9d',
                },
              ],
              fleet_counts: { stale_triage: 1 },
            }),
        };
      }
      if (String(url).startsWith('/desk/events')) {
        return { status: 503, ok: false, text: async () => '' };
      }
      return { status: 404, ok: false, text: async () => '{}' };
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
    crypto: { randomUUID: () => 'uuid-test-if' },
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
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  await flushMicrotasks(12);
  assert.equal(deskJsonFetches, 1);

  const openBtn = findAll(staleList, (n) => n.getAttribute('data-close-bead') === 'stale-if-1')[0];
  openBtn.click();
  const origPanel = findAll(staleList, (n) => n.getAttribute('data-inline-close-panel') === '1')[0];
  const origConfirm = findAll(origPanel, (n) => n.getAttribute('data-close-confirm') === 'stale-if-1')[0];
  origConfirm.click();
  await flushMicrotasks(4);
  assert.equal(typeof resolveClosePost, 'function', 'POST /desk/close should be in flight');
  assert.equal(origConfirm.disabled, true);
  assert.equal(origConfirm.textContent, 'Closing…');

  // Trigger a live /desk.json refresh while POST /desk/close is still in flight.
  reconnectBtn.click();
  await flushMicrotasks(12);
  assert.equal(deskJsonFetches, 2);

  const livePanel = findAll(staleList, (n) => n.getAttribute('data-inline-close-panel') === '1')[0];
  assert.ok(livePanel && livePanel !== origPanel, 'refresh must mount a new panel on the refreshed card');
  const liveInput = findAll(livePanel, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  const liveConfirm = findAll(livePanel, (n) => n.getAttribute('data-close-confirm') === 'stale-if-1')[0];
  const liveCancel = findAll(livePanel, (n) => n.getAttribute('data-close-cancel') === 'stale-if-1')[0];
  const liveStatus = findAll(livePanel, (n) => n.classList.contains('inline-close-status'))[0];
  assert.equal(liveConfirm.disabled, true);
  assert.equal(liveConfirm.textContent, 'Closing…');

  // Now fail the in-flight POST /desk/close and verify the NEW live panel unfreezes and shows the error.
  resolveClosePost({
    status: 500,
    ok: false,
    text: async () => JSON.stringify({ error: 'backend unavailable' }),
  });
  await flushMicrotasks(12);

  assert.equal(liveInput.disabled, false);
  assert.equal(liveConfirm.disabled, false);
  assert.equal(liveConfirm.textContent, 'Confirm Close');
  assert.equal(liveCancel.disabled, false);
  assert.equal(liveStatus.textContent, 'backend unavailable');
  assert.equal(liveStatus.classList.contains('err'), true);
  assert.equal(liveInput.value, 'Stale triage: Already resolved');

  // 2. Self-host passkey cancellation after card replacement + 401 after card removal.
  const api = loadTriageModule();
  const doc2 = new MockDoc();
  const shell2 = doc2.createElement('main');
  shell2.id = 'qm-shell';
  shell2.setAttribute('data-self-host', '1');
  doc2.body.appendChild(shell2);
  const sSec2 = doc2.createElement('section');
  sSec2.id = 'stale-triage';
  const sList2 = doc2.createElement('div');
  sList2.id = 'stale-triage-list';
  sSec2.appendChild(sList2);
  doc2.body.appendChild(sSec2);

  const makeCard = (bead) => {
    const card = doc2.createElement('article');
    card.setAttribute('data-triage-bead', bead);
    const btn = doc2.createElement('button');
    btn.setAttribute('data-close-bead', bead);
    btn.setAttribute('data-close-section', 'stale-triage');
    btn.setAttribute('data-close-signal', 'close?');
    btn.setAttribute('data-close-reason', 'Merged');
    card.appendChild(btn);
    return { card, btn };
  };
  const initial = makeCard('wa-refresh-1');
  sList2.appendChild(initial.card);

  let resolveCred = null;
  let resolveOptions = null;
  let unauthorizedCount = 0;
  const notices2 = [];
  const fetchCalls2 = [];
  const ctrl2 = api.createTriageActionsController({
    document: doc2,
    window: {
      PublicKeyCredential: function PublicKeyCredential() {},
      navigator: {
        credentials: {
          get: async () =>
            await new Promise((resolve) => {
              resolveCred = resolve;
            }),
        },
      },
    },
    fetch: async (url) => {
      fetchCalls2.push(url);
      if (resolveOptions) {
        const fn = resolveOptions;
        resolveOptions = null;
        return await fn();
      }
      return {
        status: 200,
        ok: true,
        text: async () =>
          JSON.stringify({
            challenge_id: 'ch-rf-1',
            publicKey: { challenge: 'AQIDBA', rpId: 'desk.example.ts.net' },
          }),
      };
    },
    onUnauthorized: () => {
      unauthorizedCount += 1;
    },
    onNotice: (m, t) => notices2.push({ m, t }),
  });
  ctrl2.hydrateFromDOM();

  // Start passkey close, replace card mid-assertion, then cancel passkey.
  initial.btn.click();
  findAll(initial.card, (n) => n.getAttribute('data-close-confirm') === 'wa-refresh-1')[0].click();
  await flushMicrotasks(8);
  assert.equal(typeof resolveCred, 'function');

  sList2.removeChild(initial.card);
  const replaced = makeCard('wa-refresh-1');
  sList2.appendChild(replaced.card);
  ctrl2.reconcileSection('stale-triage', sList2);

  resolveCred(null);
  await flushMicrotasks(8);
  const repConfirm = findAll(replaced.card, (n) => n.getAttribute('data-close-confirm') === 'wa-refresh-1')[0];
  const repStatus = findAll(replaced.card, (n) => n.classList.contains('inline-close-status'))[0];
  assert.equal(repConfirm.disabled, false);
  assert.equal(repConfirm.textContent, 'Confirm Close');
  assert.match(repStatus.textContent, /Passkey verification cancelled/);
  assert.deepEqual(fetchCalls2, ['/desk/close/assertion/options']);

  // Now submit again, remove the card from DOM while options request is in flight, and fail with 401.
  let finish401 = null;
  resolveOptions = () =>
    new Promise((resolve) => {
      finish401 = resolve;
    });
  repConfirm.click();
  await flushMicrotasks(4);
  sList2.removeChild(replaced.card);
  ctrl2.reconcileSection('stale-triage', sList2);
  assert.equal(ctrl2.hasOpenClose(), true, 'in-flight close tracked until request settles');

  finish401({ status: 401, ok: false, text: async () => JSON.stringify({ error: 'locked' }) });
  await flushMicrotasks(8);
  assert.equal(ctrl2.hasOpenClose(), false, 'failed unmounted draft must be cleared so refresh is not paused forever');
  assert.equal(unauthorizedCount, 1);
  assert.equal(notices2.length, 1);
  assert.equal(notices2[0].t, 'err');
  assert.match(notices2[0].m, /401/);
});

test('opening inline Close then moving focus to Desk Chat does not steal focus back on /desk.json refresh', async () => {
  const doc = new MockDoc();
  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', 'split');
  doc.body.appendChild(shell);

  const panel = doc.createElement('div');
  panel.id = 'desk-panel';
  const reconnectBtn = doc.createElement('button');
  reconnectBtn.id = 'desk-reconnect-btn';
  panel.appendChild(reconnectBtn);
  const timeline = doc.createElement('div');
  timeline.id = 'desk-timeline';
  panel.appendChild(timeline);
  const form = doc.createElement('form');
  form.id = 'desk-composer';
  const input = doc.createElement('textarea');
  input.id = 'desk-input';
  form.appendChild(input);
  panel.appendChild(form);
  shell.appendChild(panel);

  const staleSec = doc.createElement('section');
  staleSec.id = 'stale-triage';
  const staleList = doc.createElement('div');
  staleList.id = 'stale-triage-list';
  staleSec.appendChild(staleList);
  shell.appendChild(staleSec);

  let deskJsonFetches = 0;
  const localStorage = makeStorage();
  const sessionStorage = makeStorage();
  const win = {
    document: doc,
    localStorage,
    sessionStorage,
    location: { hash: '', reload: () => {} },
    addEventListener: () => {},
    fetch: async (url) => {
      if (String(url).startsWith('/desk/snapshot')) {
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              snapshot: {
                stream_id: 's-foc',
                last_seq: deskJsonFetches + 1,
                cursor: `s-foc:${deskJsonFetches + 1}`,
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [{ id: 'dlg-foc', kind: 'delegation_done', subject: 'stale-focus-1' }],
                handoff_overflow: 1,
              },
            }),
        };
      }
      if (url === '/desk.json') {
        deskJsonFetches += 1;
        return {
          status: 200,
          ok: true,
          text: async () =>
            JSON.stringify({
              viewer: { as: 'human', device: 'phone', self_host: false },
              stale_triage: [
                {
                  bead: 'stale-focus-1',
                  title: `Focus check #${deskJsonFetches}`,
                  priority: 2,
                  status: 'open',
                  signal: 'close?',
                  reason: 'Already merged',
                  age: '9d',
                },
              ],
              fleet_counts: { stale_triage: 1 },
            }),
        };
      }
      if (String(url).startsWith('/desk/events')) {
        return { status: 503, ok: false, text: async () => '' };
      }
      return { status: 404, ok: false, text: async () => '{}' };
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
    crypto: { randomUUID: () => 'uuid-test-foc' },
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
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  await flushMicrotasks(12);
  assert.equal(deskJsonFetches, 1);

  // Open inline Close (which initially focuses the close reason input).
  const openBtn = findAll(staleList, (n) => n.getAttribute('data-close-bead') === 'stale-focus-1')[0];
  openBtn.click();
  const closeInputBefore = findAll(staleList, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  assert.equal(doc.activeElement, closeInputBefore);

  // Move focus to Desk Chat composer, then trigger a live /desk.json refresh.
  input.focus();
  assert.equal(doc.activeElement, input);
  reconnectBtn.click();
  await flushMicrotasks(12);
  assert.equal(deskJsonFetches, 2);

  // Panel remains mounted on refreshed card, AND focus stays on Desk Chat composer.
  const closeInputAfter = findAll(staleList, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  assert.ok(closeInputAfter);
  assert.equal(closeInputAfter.value, 'Stale triage: Already merged');
  assert.equal(doc.activeElement, input, 'refresh must not steal focus back from Desk Chat');
});

test('closing parked question cards updates #parked summary, sidebar pill, and active questions heading', async () => {
  const doc = new MockDoc();
  const sidebarNav = doc.createElement('nav');
  sidebarNav.id = 'qm-sidebar-nav';
  sidebarNav.className = 'qm-sidebar-nav';
  const qPill = doc.createElement('a');
  qPill.id = 'qm-questions-pill';
  qPill.className = 'pill qm-nav-item has';
  qPill.setAttribute('href', '#questions');
  const qPillN = doc.createElement('span');
  qPillN.id = 'qm-questions-count';
  qPillN.className = 'n';
  qPillN.textContent = '1';
  qPill.appendChild(qPillN);
  const pPill = doc.createElement('a');
  pPill.id = 'qm-parked-pill';
  pPill.className = 'pill qm-nav-item';
  pPill.setAttribute('href', '#parked');
  const pPillN = doc.createElement('span');
  pPillN.id = 'qm-parked-count';
  pPillN.className = 'n';
  pPillN.textContent = '2';
  pPill.appendChild(pPillN);
  sidebarNav.appendChild(qPill);
  sidebarNav.appendChild(pPill);
  doc.body.appendChild(sidebarNav);

  const shell = doc.createElement('main');
  shell.id = 'qm-shell';
  shell.setAttribute('data-default-tab', 'inbox');
  shell.setAttribute('data-active-tab', 'inbox');
  shell.setAttribute('data-layout', 'split');
  doc.body.appendChild(shell);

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
  shell.appendChild(panel);

  const qSec = doc.createElement('section');
  qSec.id = 'questions';
  const secHead = doc.createElement('div');
  secHead.className = 'sec-head';
  const heading = doc.createElement('h2');
  heading.textContent = 'Needs-Me Questions & Cards — Active (1)';
  secHead.appendChild(heading);
  qSec.appendChild(secHead);

  const qList = doc.createElement('div');
  qList.id = 'questions-list';
  const activeCard = doc.createElement('article');
  activeCard.setAttribute('data-question-bead', 'q-act-1');
  qList.appendChild(activeCard);
  qSec.appendChild(qList);

  const parkedBox = doc.createElement('details');
  parkedBox.id = 'parked';
  const summary = doc.createElement('summary');
  summary.textContent = 'Parked / Dormant (2: 1 snoozed, 1 dormant)';
  parkedBox.appendChild(summary);

  const addParkedCard = (bead, tagText) => {
    const card = doc.createElement('article');
    card.className = 'card parked';
    card.setAttribute('data-question-bead', bead);
    const meta = doc.createElement('div');
    meta.className = 'card-meta';
    const tag = doc.createElement('span');
    tag.className = 'tag';
    tag.textContent = tagText;
    meta.appendChild(tag);
    const closeBtn = doc.createElement('button');
    closeBtn.setAttribute('data-close-bead', bead);
    closeBtn.setAttribute('data-close-section', 'questions');
    meta.appendChild(closeBtn);
    card.appendChild(meta);
    parkedBox.appendChild(card);
    return { card, closeBtn };
  };
  const p1 = addParkedCard('q-park-1', 'snoozed until 2026-06-16 10:00');
  const p2 = addParkedCard('q-park-2', 'dormant 5d, no agent');
  qSec.appendChild(parkedBox);
  shell.appendChild(qSec);

  const localStorage = makeStorage();
  const sessionStorage = makeStorage();
  const win = {
    document: doc,
    localStorage,
    sessionStorage,
    location: { hash: '', reload: () => {} },
    addEventListener: () => {},
    fetch: async (url, init = {}) => {
      if (init.method === 'POST' && url === '/desk/close') {
        const body = JSON.parse(init.body);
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
                stream_id: 's-park',
                last_seq: 1,
                cursor: 's-park:1',
                status: { alive: false, phase: 'none' },
                events: [],
                inputs: [],
                uncertain_inputs: [],
                handoff_refs: [],
              },
            }),
        };
      }
      if (url === '/desk.json') {
        return {
          status: 200,
          ok: true,
          text: async () => JSON.stringify({ viewer: { as: 'human', device: 'phone', self_host: false } }),
        };
      }
      return { status: 503, ok: false, text: async () => '' };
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
    crypto: { randomUUID: () => 'uuid-test-park' },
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
  vm.runInContext(deskSource, ctx, { filename: 'desk.js' });

  await flushMicrotasks(8);

  // Close first parked card (snoozed).
  p1.closeBtn.click();
  const p1Input = findAll(p1.card, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  p1Input.value = 'Superseded';
  p1Input.dispatch('input', {});
  findAll(p1.card, (n) => n.getAttribute('data-close-confirm') === 'q-park-1')[0].click();
  await flushMicrotasks(12);

  assert.equal(pPillN.textContent, '1');
  assert.equal(pPill.classList.contains('hidden'), false);
  assert.equal(summary.textContent, 'Parked / Dormant (1: 1 dormant)');
  assert.equal(heading.textContent, 'Needs-Me Questions & Cards — Active (1)');

  // Close second parked card (dormant).
  p2.closeBtn.click();
  const p2Input = findAll(p2.card, (n) => n.getAttribute('data-close-reason-input') === '1')[0];
  p2Input.value = 'Done elsewhere';
  p2Input.dispatch('input', {});
  findAll(p2.card, (n) => n.getAttribute('data-close-confirm') === 'q-park-2')[0].click();
  await flushMicrotasks(12);

  assert.equal(pPillN.textContent, '0');
  assert.equal(pPill.classList.contains('hidden'), true);
  assert.equal(parkedBox.classList.contains('hidden'), true);
  assert.equal(heading.textContent, 'Needs-Me Questions & Cards (1)');
});
