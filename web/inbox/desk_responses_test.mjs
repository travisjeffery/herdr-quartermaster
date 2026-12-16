import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const markdownSource = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');
const keybindsSource = fs.readFileSync(path.join(__dirname, 'keybinds.js'), 'utf8');
const deskSource = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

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
    cs.forEach((c) => this.set.add(c));
    this.el._className = [...this.set].join(' ');
  }
  remove(...cs) {
    cs.forEach((c) => this.set.delete(c));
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
  constructor(tag, id = '', className = '') {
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
    if (this.children.length === 0) this.scrollTop = 0;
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
    (this.listeners[ev] ||= []).push(fn);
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
  focus() {}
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

const flush = () => new Promise((r) => setTimeout(r, 15));

const walkElements = (node, out = []) => {
  if (node?.nodeType === 1) {
    out.push(node);
    for (const child of node.children || []) walkElements(child, out);
  }
  return out;
};

const findByTag = (root, tag) =>
  walkElements(root).filter((el) => el.tagName === String(tag).toUpperCase());

const findByClass = (root, cls) =>
  walkElements(root).filter((el) => el.classList?.contains(cls));

const findByAttr = (root, attr, value) =>
  walkElements(root).filter((el) => {
    const got = el.getAttribute(attr);
    return value === undefined ? got !== null : got === value;
  });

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

const bootDesk = async (opts = {}) => {
  const byId = new Map();
  const mk = (tag, id = '', cls = '') => {
    const e = new MockEl(tag, id, cls);
    if (id) byId.set(id, e);
    return e;
  };

  const shell = mk('main', 'qm-shell');
  const panel = mk('div', 'desk-panel', 'desk-panel');
  const head = mk('div', '', 'desk-head');
  const headActions = mk('div', '', 'desk-head-actions');

  const formatSeg = mk('div', '', 'desk-seg');
  const formatMdBtn = mk('button', 'desk-format-md-btn', 'desk-seg-btn active');
  const formatRawBtn = mk('button', 'desk-format-raw-btn', 'desk-seg-btn');
  formatSeg.appendChild(formatMdBtn);
  formatSeg.appendChild(formatRawBtn);

  const activitySeg = mk('div', '', 'desk-seg');
  activitySeg.setAttribute('role', 'group');
  activitySeg.setAttribute('aria-label', 'Assistant activity visibility');
  const activityResponsesBtn = mk('button', 'desk-activity-responses-btn', 'desk-seg-btn active');
  activityResponsesBtn.setAttribute('data-desk-activity', 'responses');
  activityResponsesBtn.setAttribute('aria-pressed', 'true');
  const activityAllBtn = mk('button', 'desk-activity-all-btn', 'desk-seg-btn');
  activityAllBtn.setAttribute('data-desk-activity', 'all');
  activityAllBtn.setAttribute('aria-pressed', 'false');
  activitySeg.appendChild(activityResponsesBtn);
  activitySeg.appendChild(activityAllBtn);

  const rotateBtn = mk('button', 'desk-rotate-btn', 'btn btn-sm');
  const reconnectBtn = mk('button', 'desk-reconnect-btn', 'btn btn-sm');
  headActions.appendChild(formatSeg);
  headActions.appendChild(activitySeg);
  headActions.appendChild(rotateBtn);
  headActions.appendChild(reconnectBtn);
  head.appendChild(headActions);
  panel.appendChild(head);

  const statusTag = mk('span', 'desk-status-tag');
  const sessionTag = mk('span', 'desk-session-tag');
  const banners = mk('div', 'desk-banners');
  const timeline = mk('div', 'desk-timeline', 'desk-timeline');
  const jumpBtn = mk('button', 'desk-jump-latest', 'btn btn-sm btn-primary jump-latest hidden');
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
  panel.appendChild(banners);
  panel.appendChild(timeline);
  panel.appendChild(jumpBtn);
  panel.appendChild(form);
  shell.appendChild(panel);

  const localStorage = opts.localStorage ?? new MockStorage();
  const sessionStorage = opts.sessionStorage ?? new MockStorage();
  const liveStream = makePushStream();
  const fetchCalls = [];

  const snapshot = opts.snapshot ?? {
    stream_id: 'dstream-resp-1',
    base_seq: 0,
    last_seq: 0,
    cursor: 'dstream-resp-1:0',
    status: {
      alive: true,
      phase: 'idle',
      busy: false,
      stream_id: 'dstream-resp-1',
      session_id: 'ses-resp-1',
    },
    events: [],
    inputs: [],
    uncertain_inputs: [],
    handoff_refs: [],
  };

  const doc = {
    visibilityState: 'visible',
    activeElement: input,
    body: new MockEl('body'),
    getElementById: (id) => {
      if (byId.has(id)) return byId.get(id);
      const found = walkElements(shell).find((node) => node.id === id);
      return found || null;
    },
    querySelectorAll: () => [],
    createElement: (tag) => new MockEl(tag),
    createTextNode: (text) => new MockText(text),
    addEventListener: () => {},
  };

  const win = {
    localStorage,
    sessionStorage,
    crypto: globalThis.crypto,
    location: { hash: '', reload() {} },
    addEventListener: () => {},
  };

  const fetchImpl = async (url, init = {}) => {
    fetchCalls.push({ url, method: init.method || 'GET', body: init.body || null });
    if (String(url).startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({ ok: true, snapshot });
        },
      };
    }
    if (String(url).startsWith('/desk/events')) {
      return {
        status: 200,
        ok: true,
        body: liveStream.body,
      };
    }
    if (String(url) === '/desk/messages') {
      if (opts.onPostMessage) return opts.onPostMessage(JSON.parse(init.body));
      const payload = JSON.parse(init.body);
      return {
        status: 202,
        ok: true,
        async text() {
          return JSON.stringify({
            ok: true,
            input: {
              input_id: payload.input_id,
              text: payload.text,
              state: 'admitted',
            },
          });
        },
      };
    }
    return { status: 404, ok: false, async text() { return '{}'; } };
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
    parseInt,
    encodeURIComponent,
  });

  vm.runInContext(markdownSource, ctx);
  vm.runInContext(keybindsSource, ctx);
  vm.runInContext(deskSource, ctx);
  await flush();

  return {
    shell,
    panel,
    headActions,
    formatMdBtn,
    formatRawBtn,
    activityAllBtn,
    activityResponsesBtn,
    rotateBtn,
    reconnectBtn,
    statusTag,
    sessionTag,
    timeline,
    jumpBtn,
    input,
    sendBtn,
    localStorage,
    liveStream,
    fetchCalls,
    doc,
    close() {
      liveStream.close();
    },
  };
};

test('defaults to Responses-only mode and persists opt-in All toggle with safe storage fallback', async () => {
  const env = await bootDesk();
  try {
    assert.equal(env.activityResponsesBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(env.activityResponsesBtn.classList.contains('active'), true);
    assert.equal(env.activityAllBtn.getAttribute('aria-pressed'), 'false');
    assert.equal(env.activityAllBtn.classList.contains('active'), false);
    assert.equal(env.timeline.getAttribute('data-activity-mode'), 'responses');

    const fetchesBeforeToggle = env.fetchCalls.length;
    env.activityAllBtn.dispatch('click');
    assert.equal(env.localStorage.getItem('qm_desk_activity_mode_v1'), 'all');
    assert.equal(env.activityAllBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(env.activityAllBtn.classList.contains('active'), true);
    assert.equal(env.activityResponsesBtn.getAttribute('aria-pressed'), 'false');
    assert.equal(env.activityResponsesBtn.classList.contains('active'), false);
    assert.equal(env.timeline.getAttribute('data-activity-mode'), 'all');
    assert.equal(env.fetchCalls.length, fetchesBeforeToggle, 'toggling must not trigger reconnect or fetch');

    env.activityResponsesBtn.dispatch('click');
    assert.equal(env.localStorage.getItem('qm_desk_activity_mode_v1'), 'responses');
    assert.equal(env.activityResponsesBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(env.activityAllBtn.getAttribute('aria-pressed'), 'false');
    assert.equal(env.timeline.getAttribute('data-activity-mode'), 'responses');
    assert.equal(env.fetchCalls.length, fetchesBeforeToggle);
  } finally {
    env.close();
  }

  // Persisted All preference boots directly into full activity mode.
  const persisted = await bootDesk({
    localStorage: new MockStorage({ qm_desk_activity_mode_v1: '  All ' }),
  });
  try {
    assert.equal(persisted.timeline.getAttribute('data-activity-mode'), 'all');
    assert.equal(persisted.activityAllBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(persisted.activityResponsesBtn.getAttribute('aria-pressed'), 'false');
  } finally {
    persisted.close();
  }

  // Corrupt localStorage value safely falls back to Responses-only default.
  const corrupt = await bootDesk({
    localStorage: new MockStorage({ qm_desk_activity_mode_v1: 'unexpected-value' }),
  });
  try {
    assert.equal(corrupt.timeline.getAttribute('data-activity-mode'), 'responses');
    assert.equal(corrupt.activityResponsesBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(corrupt.activityAllBtn.getAttribute('aria-pressed'), 'false');
  } finally {
    corrupt.close();
  }

  // Throwing localStorage falls back safely to Responses-only default and still toggles in-memory.
  const throwingStorage = {
    getItem() {
      throw new Error('storage blocked');
    },
    setItem() {
      throw new Error('quota exceeded');
    },
    removeItem() {
      throw new Error('storage blocked');
    },
  };
  const fallback = await bootDesk({ localStorage: throwingStorage });
  try {
    assert.equal(fallback.timeline.getAttribute('data-activity-mode'), 'responses');
    assert.equal(fallback.activityResponsesBtn.getAttribute('aria-pressed'), 'true');
    fallback.activityAllBtn.dispatch('click');
    assert.equal(fallback.timeline.getAttribute('data-activity-mode'), 'all');
    assert.equal(fallback.activityAllBtn.getAttribute('aria-pressed'), 'true');
    fallback.activityResponsesBtn.dispatch('click');
    assert.equal(fallback.timeline.getAttribute('data-activity-mode'), 'responses');
  } finally {
    fallback.close();
  }
});

test('non-destructive in-memory retention hides activity by default and restores thinking, tool rows, and disclosure state across toggles', async () => {
  const snapshot = {
    stream_id: 'dstream-resp-2',
    base_seq: 0,
    last_seq: 9,
    cursor: 'dstream-resp-2:9',
    status: {
      alive: true,
      phase: 'idle',
      busy: false,
      stream_id: 'dstream-resp-2',
      session_id: 'ses-resp-2',
    },
    events: [
      { seq: 1, stream_id: 'dstream-resp-2', kind: 'input_admitted', input_id: 'inp-1', text: 'Check repo status' },
      { seq: 2, stream_id: 'dstream-resp-2', kind: 'turn_start', turn_id: 't-1', input_id: 'inp-1' },
      { seq: 3, stream_id: 'dstream-resp-2', kind: 'assistant_thinking_delta', turn_id: 't-1', delta: 'Inspecting git state and tests.' },
      { seq: 4, stream_id: 'dstream-resp-2', kind: 'tool_start', turn_id: 't-1', tool_call_id: 'tc-1', tool_name: 'codemode', tool_summary: 'batch status check' },
      { seq: 5, stream_id: 'dstream-resp-2', kind: 'tool_end', turn_id: 't-1', tool_call_id: 'tc-1', tool_name: 'codemode', tool_summary: 'completed ok' },
      { seq: 6, stream_id: 'dstream-resp-2', kind: 'tool_start', turn_id: 't-1', tool_call_id: 'tc-2', tool_name: 'read', tool_summary: 'tapinbox.go' },
      { seq: 7, stream_id: 'dstream-resp-2', kind: 'tool_end', turn_id: 't-1', tool_call_id: 'tc-2', tool_name: 'read', tool_summary: 'read 42 lines' },
      { seq: 8, stream_id: 'dstream-resp-2', kind: 'assistant_message', turn_id: 't-1', text: 'Everything is **green**.', model: 'test-model' },
      { seq: 9, stream_id: 'dstream-resp-2', kind: 'turn_end', turn_id: 't-1', input_id: 'inp-1' },
    ],
    inputs: [],
    uncertain_inputs: [],
    handoff_refs: [],
  };

  const env = await bootDesk({ snapshot });
  try {
    // By default (Responses-only), thinking and tool chips are hidden while the Markdown response is visible.
    const fetchesBefore = env.fetchCalls.length;
    assert.equal(findByTag(env.timeline, 'details').length, 0, 'thinking must be hidden by default');
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 0, 'tools must be hidden by default');
    assert.equal(findByClass(env.timeline, 'msg-tools').length, 0);
    assert.equal(findByClass(env.timeline, 'md-body').length, 1, 'response bubble visible by default');
    assert.equal(findByTag(env.timeline, 'strong')[0].textContent, 'green');
    assert.equal(dumpText(env.timeline).includes('Inspecting git state'), false);
    assert.equal(dumpText(env.timeline).includes('codemode'), false);

    // Opt in to All: thinking disclosure and both tool chips immediately appear from memory without reconnect.
    env.activityAllBtn.dispatch('click');
    const initialThinking = findByTag(env.timeline, 'details');
    assert.equal(initialThinking.length, 1);
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 2);
    assert.ok(dumpText(env.timeline).includes('codemode'));
    assert.ok(dumpText(env.timeline).includes('read'));
    assert.equal(findByClass(env.timeline, 'md-body').length, 1);
    assert.equal(env.fetchCalls.length, fetchesBefore, 'zero network reconnects on toggle to All');

    // Open the thinking disclosure so we verify open state survives hiding and restoring.
    initialThinking[0].open = true;
    initialThinking[0].dispatch('toggle');

    // Toggle back to Responses-only and switch Markdown -> Raw.
    env.activityResponsesBtn.dispatch('click');
    assert.equal(findByTag(env.timeline, 'details').length, 0, 'thinking hidden again in Responses mode');
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 0, 'tools hidden again in Responses mode');
    env.formatRawBtn.dispatch('click');
    assert.equal(findByClass(env.timeline, 'md-body').length, 0);
    assert.equal(findByClass(env.timeline, 'msg-raw').length, 1);
    assert.ok(findByClass(env.timeline, 'msg-raw')[0].textContent.includes('**green**'));
    assert.equal(findByTag(env.timeline, 'details').length, 0);
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 0);

    // Toggle back to All: thinking (still open!), both tool chips, and Raw text bubble are all restored without reconnect.
    env.activityAllBtn.dispatch('click');
    const restoredThinking = findByTag(env.timeline, 'details');
    assert.equal(restoredThinking.length, 1, 'thinking block restored');
    assert.equal(restoredThinking[0].open, true, 'thinking disclosure open state preserved across toggle');
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 2, 'all tool chips restored');
    assert.ok(dumpText(env.timeline).includes('codemode (done)'));
    assert.ok(dumpText(env.timeline).includes('read (done)'));
    assert.equal(findByClass(env.timeline, 'msg-raw').length, 1, 'Raw format respected after restoring All');
    assert.equal(env.fetchCalls.length, fetchesBefore, 'zero network reconnects across toggles');
  } finally {
    env.close();
  }
});

test('live streaming turn in default Responses-only shows Working indicator until response text arrives and retains hidden deltas', async () => {
  const env = await bootDesk();
  try {
    assert.equal(env.timeline.getAttribute('data-activity-mode'), 'responses');

    // Start streaming turn with only thinking and tool calls (no text yet).
    env.liveStream.push(
      sseFrame({ seq: 1, stream_id: 'dstream-resp-1', kind: 'input_admitted', input_id: 'inp-live', text: 'Run checks' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 2, stream_id: 'dstream-resp-1', kind: 'turn_start', turn_id: 't-live', input_id: 'inp-live' }),
    );
    await flush();

    // Even right after turn_start, Responses-only shows subtle Working indicator.
    let working = findByAttr(env.timeline, 'data-desk-working', 'true');
    assert.equal(working.length, 1, 'working indicator shown immediately on streaming turn');
    const initialWorkingNode = working[0];
    assert.equal(working[0].getAttribute('role'), 'status');
    assert.equal(working[0].getAttribute('aria-live'), 'polite');
    assert.equal(findByClass(working[0], 'working-dot').length, 1);
    assert.equal(findByClass(working[0], 'working-dot')[0].getAttribute('aria-hidden'), 'true');
    assert.ok(dumpText(working[0]).includes('Working'));

    // Thinking and multiple tool deltas arrive while still streaming.
    env.liveStream.push(
      sseFrame({ seq: 3, stream_id: 'dstream-resp-1', kind: 'assistant_thinking_delta', turn_id: 't-live', delta: 'Planning verification steps' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 4, stream_id: 'dstream-resp-1', kind: 'tool_start', turn_id: 't-live', tool_call_id: 'call-bash', tool_name: 'bash', tool_summary: 'go test ./...' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 5, stream_id: 'dstream-resp-1', kind: 'tool_update', turn_id: 't-live', tool_call_id: 'call-bash', tool_name: 'bash', tool_summary: 'ok .' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 6, stream_id: 'dstream-resp-1', kind: 'tool_end', turn_id: 't-live', tool_call_id: 'call-bash', tool_name: 'bash', tool_summary: 'passed' }),
    );
    await flush();
    const workingAfterHiddenDeltas = findByAttr(env.timeline, 'data-desk-working', 'true');
    assert.equal(workingAfterHiddenDeltas.length, 1);
    assert.equal(
      workingAfterHiddenDeltas[0],
      initialWorkingNode,
      'hidden thinking/tool deltas must not recreate the live Working indicator node',
    );
    // Whitespace-only text delta must NOT render a blank bubble or hide Working indicator.
    env.liveStream.push(
      sseFrame({ seq: 7, stream_id: 'dstream-resp-1', kind: 'assistant_text_delta', turn_id: 't-live', delta: '   \n' }),
    );
    await flush();

    working = findByAttr(env.timeline, 'data-desk-working', 'true');
    assert.equal(working.length, 1, 'working indicator remains while only thinking/tools/whitespace arrived');
    assert.equal(findByTag(env.timeline, 'details').length, 0, 'thinking hidden while streaming in Responses mode');
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 0, 'tools hidden while streaming in Responses mode');
    assert.equal(findByClass(env.timeline, 'md-body').length, 0, 'no empty markdown bubble before visible text');

    // Toggling Markdown/Raw while Working indicator is displayed keeps Working indicator intact.
    env.formatRawBtn.dispatch('click');
    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 1);
    env.formatMdBtn.dispatch('click');
    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 1);

    // Assistant response text arrives: Working placeholder disappears and response renders in Markdown.
    env.liveStream.push(
      sseFrame({ seq: 8, stream_id: 'dstream-resp-1', kind: 'assistant_text_delta', turn_id: 't-live', delta: '## Done\n\nAll **tests** pass.' }),
    );
    await flush();

    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 0, 'working indicator replaced once text arrives');
    assert.equal(findByClass(env.timeline, 'md-body').length, 1, 'response rendered as Markdown');
    assert.equal(findByTag(env.timeline, 'h2')[0].textContent, 'Done');
    assert.equal(findByTag(env.timeline, 'strong')[0].textContent, 'tests');
    assert.equal(findByTag(env.timeline, 'details').length, 0);
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 0);

    // Finalize turn.
    env.liveStream.push(
      sseFrame({ seq: 9, stream_id: 'dstream-resp-1', kind: 'assistant_message', turn_id: 't-live', text: '## Done\n\nAll **tests** pass.' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 10, stream_id: 'dstream-resp-1', kind: 'turn_end', turn_id: 't-live', input_id: 'inp-live' }),
    );
    await flush();

    // Toggling back to All immediately reveals the thinking & bash tool activity received while Responses-only was enabled!
    env.activityAllBtn.dispatch('click');
    assert.equal(findByTag(env.timeline, 'details').length, 1, 'thinking received during Responses mode retained in memory');
    assert.ok(dumpText(findByTag(env.timeline, 'details')[0]).includes('Planning verification steps'));
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 1, 'tool activity received during Responses mode retained in memory');
    assert.ok(dumpText(findByClass(env.timeline, 'tool-chip')[0]).includes('bash (done)'));
    assert.equal(findByClass(env.timeline, 'md-body').length, 1);
  } finally {
    env.close();
  }
});

test('settled tool-only and thinking-only turns render no blank bubble in Responses-only and restore in All', async () => {
  const snapshot = {
    stream_id: 'dstream-resp-3',
    base_seq: 0,
    last_seq: 11,
    cursor: 'dstream-resp-3:11',
    status: {
      alive: true,
      phase: 'idle',
      busy: false,
      stream_id: 'dstream-resp-3',
      session_id: 'ses-resp-3',
    },
    events: [
      { seq: 1, stream_id: 'dstream-resp-3', kind: 'input_admitted', input_id: 'inp-a', text: 'Investigate latency' },
      // Intermediate settled turn with ONLY thinking + tool call (zero response text).
      { seq: 2, stream_id: 'dstream-resp-3', kind: 'turn_start', turn_id: 't-tool-only', input_id: 'inp-a' },
      { seq: 3, stream_id: 'dstream-resp-3', kind: 'assistant_thinking_delta', turn_id: 't-tool-only', delta: 'Running read tool first' },
      { seq: 4, stream_id: 'dstream-resp-3', kind: 'tool_start', turn_id: 't-tool-only', tool_call_id: 'tc-only', tool_name: 'read', tool_summary: 'metrics.log' },
      { seq: 5, stream_id: 'dstream-resp-3', kind: 'tool_end', turn_id: 't-tool-only', tool_call_id: 'tc-only', tool_name: 'read', tool_summary: 'done' },
      { seq: 6, stream_id: 'dstream-resp-3', kind: 'turn_end', turn_id: 't-tool-only', input_id: 'inp-a' },
      // Second settled turn with ONLY thinking (zero response text).
      { seq: 7, stream_id: 'dstream-resp-3', kind: 'turn_start', turn_id: 't-think-only', input_id: 'inp-a' },
      { seq: 8, stream_id: 'dstream-resp-3', kind: 'assistant_thinking_delta', turn_id: 't-think-only', delta: 'Double checking' },
      { seq: 9, stream_id: 'dstream-resp-3', kind: 'turn_end', turn_id: 't-think-only', input_id: 'inp-a' },
      // Final settled turn with actual response text.
      { seq: 10, stream_id: 'dstream-resp-3', kind: 'assistant_message', turn_id: 't-final', text: 'Latency is normal.', model: 'm-1' },
      { seq: 11, stream_id: 'dstream-resp-3', kind: 'turn_end', turn_id: 't-final', input_id: 'inp-a' },
    ],
    inputs: [],
    uncertain_inputs: [],
    handoff_refs: [],
  };

  const env = await bootDesk({ snapshot });
  try {
    assert.equal(env.timeline.getAttribute('data-activity-mode'), 'responses');
    // Only the final turn with response text should render; zero blank cards for t-tool-only or t-think-only.
    const assistantTurns = findByClass(env.timeline, 'msg-assistant');
    assert.equal(assistantTurns.length, 1, 'settled activity-only turns must not render empty cards');
    assert.equal(assistantTurns[0].getAttribute('data-turn-id'), 't-final');
    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 0);
    assert.ok(dumpText(assistantTurns[0]).includes('Latency is normal.'));

    // Also verify a live streaming tool-only turn that settles with zero text vanishes cleanly on turn_end.
    env.liveStream.push(
      sseFrame({ seq: 12, stream_id: 'dstream-resp-3', kind: 'turn_start', turn_id: 't-live-tool-only', input_id: 'inp-b' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 13, stream_id: 'dstream-resp-3', kind: 'tool_start', turn_id: 't-live-tool-only', tool_call_id: 'tc-live', tool_name: 'codemode', tool_summary: 'check' }),
    );
    await flush();
    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 1);

    env.liveStream.push(
      sseFrame({ seq: 14, stream_id: 'dstream-resp-3', kind: 'tool_end', turn_id: 't-live-tool-only', tool_call_id: 'tc-live', tool_name: 'codemode', tool_summary: 'done' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 15, stream_id: 'dstream-resp-3', kind: 'turn_end', turn_id: 't-live-tool-only', input_id: 'inp-b' }),
    );
    await flush();
    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 0, 'working indicator clears on turn_end');
    assert.equal(findByClass(env.timeline, 'msg-assistant').length, 1, 'settled live tool-only turn produces no blank bubble');

    // Toggling to All restores ALL four turns cleanly (including the three activity-only turns).
    env.activityAllBtn.dispatch('click');
    assert.equal(findByClass(env.timeline, 'msg-assistant').length, 4, 'all 4 assistant turns restored in All mode');
    assert.equal(findByTag(env.timeline, 'details').length, 2);
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 2);
  } finally {
    env.close();
  }

  // Timeline containing ONLY settled activity-only turns shows calm empty hint instead of blank cards.
  const onlyActivitySnap = {
    stream_id: 'dstream-resp-4',
    base_seq: 0,
    last_seq: 4,
    cursor: 'dstream-resp-4:4',
    status: { alive: true, phase: 'idle', busy: false, stream_id: 'dstream-resp-4' },
    events: [
      { seq: 1, stream_id: 'dstream-resp-4', kind: 'turn_start', turn_id: 't-only' },
      { seq: 2, stream_id: 'dstream-resp-4', kind: 'tool_start', turn_id: 't-only', tool_call_id: 'tc-1', tool_name: 'bash', tool_summary: 'ls' },
      { seq: 3, stream_id: 'dstream-resp-4', kind: 'tool_end', turn_id: 't-only', tool_call_id: 'tc-1', tool_name: 'bash', tool_summary: 'ok' },
      { seq: 4, stream_id: 'dstream-resp-4', kind: 'turn_end', turn_id: 't-only' },
    ],
    inputs: [],
    uncertain_inputs: [],
    handoff_refs: [],
  };
  const emptyResp = await bootDesk({ snapshot: onlyActivitySnap });
  try {
    assert.equal(emptyResp.timeline.getAttribute('data-activity-mode'), 'responses');
    assert.equal(findByClass(emptyResp.timeline, 'msg-assistant').length, 0);
    assert.equal(findByClass(emptyResp.timeline, 'msg-bubble').length, 0);
    assert.equal(findByClass(emptyResp.timeline, 'desk-empty').length, 1);
    emptyResp.activityAllBtn.dispatch('click');
    assert.equal(findByClass(emptyResp.timeline, 'msg-assistant').length, 1);
    assert.equal(findByClass(emptyResp.timeline, 'tool-chip').length, 1);
  } finally {
    emptyResp.close();
  }
});

test('preserves draft, retryable input_id, keybind mode, scroll position, jump-to-latest, and strict XSS safety', async () => {
  const xssThinking = '<script>alert("think")</script><img src=x onerror=alert(1)>';
  const xssTool = '<svg onload=alert("tool")>';
  const xssReply = 'Safe reply <script>alert("reply")</script> [bad](javascript:alert(1)) [ok](https://example.com)';

  const snapshot = {
    stream_id: 'dstream-resp-5',
    base_seq: 0,
    last_seq: 6,
    cursor: 'dstream-resp-5:6',
    status: { alive: true, phase: 'idle', busy: false, stream_id: 'dstream-resp-5' },
    events: [
      { seq: 1, stream_id: 'dstream-resp-5', kind: 'turn_start', turn_id: 't-xss' },
      { seq: 2, stream_id: 'dstream-resp-5', kind: 'assistant_thinking_delta', turn_id: 't-xss', delta: xssThinking },
      { seq: 3, stream_id: 'dstream-resp-5', kind: 'tool_start', turn_id: 't-xss', tool_call_id: 'tc-xss', tool_name: xssTool, tool_summary: xssThinking },
      { seq: 4, stream_id: 'dstream-resp-5', kind: 'tool_end', turn_id: 't-xss', tool_call_id: 'tc-xss', tool_name: xssTool, tool_summary: xssThinking },
      { seq: 5, stream_id: 'dstream-resp-5', kind: 'assistant_message', turn_id: 't-xss', text: xssReply },
      { seq: 6, stream_id: 'dstream-resp-5', kind: 'turn_end', turn_id: 't-xss' },
    ],
    inputs: [],
    uncertain_inputs: [],
    handoff_refs: [],
  };

  let failFirstSend = true;
  const env = await bootDesk({
    snapshot,
    localStorage: new MockStorage({ qm_desk_keybind_mode_v1: 'vim' }),
    onPostMessage() {
      if (failFirstSend) {
        failFirstSend = false;
        return { status: 500, ok: false, async text() { return JSON.stringify({ error: 'temp failure' }); } };
      }
      return { status: 202, ok: true, async text() { return JSON.stringify({ ok: true }); } };
    },
  });

  try {
    // Type a draft, fail once so pendingInputId is saved, and switch Vim to NORMAL mode.
    env.input.value = 'retryable draft text';
    env.input.setSelectionRange(20, 20);
    env.input.dispatch('input');
    env.input.dispatch('keydown', { key: 'Enter', metaKey: true });
    await flush();

    const savedBefore = JSON.parse(env.localStorage.getItem('qm_desk_draft_v1'));
    assert.ok(savedBefore.pendingInputId, 'pendingInputId saved after failed submit');

    env.input.dispatch('keydown', { key: 'Escape' });
    const vimBadge = env.doc.getElementById('desk-vim-badge');
    assert.equal(vimBadge.textContent, 'NORMAL');

    // Scroll up with overflow -> jumpBtn visible (starting in All mode so switching to Responses tests shrink).
    env.activityAllBtn.dispatch('click');
    env.timeline.scrollHeight = 1000;
    env.timeline.clientHeight = 300;
    env.timeline.scrollTop = 180;
    env.timeline.dispatch('scroll');

    // Toggle to Responses-only while still overflowing: scrollTop stays at 180, jumpBtn visible, draft/input_id/Vim NORMAL intact.
    env.activityResponsesBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 180, 'scrollTop preserved when timeline still overflows');
    assert.equal(env.jumpBtn.classList.contains('hidden'), false, 'jumpBtn stays visible while scrolled up with overflow');
    assert.equal(env.input.value, 'retryable draft text');
    assert.equal(JSON.parse(env.localStorage.getItem('qm_desk_draft_v1')).pendingInputId, savedBefore.pendingInputId);
    assert.equal(vimBadge.textContent, 'NORMAL');
    assertZeroUnsafeDom(env.timeline);

    // If toggling to Responses-only shrinks the timeline during re-render so no overflow remains,
    // scrollTop clamps to 0 and jumpBtn hides.
    env.activityAllBtn.dispatch('click');
    env.timeline.scrollTop = 180;
    env.timeline.dispatch('scroll');
    assert.equal(env.jumpBtn.classList.contains('hidden'), false, 'jumpBtn visible before shrink');
    const origRemoveChild = env.timeline.removeChild.bind(env.timeline);
    env.timeline.removeChild = (child) => {
      env.timeline.scrollHeight = 240;
      return origRemoveChild(child);
    };
    env.activityResponsesBtn.dispatch('click');
    env.timeline.removeChild = origRemoveChild;
    assert.equal(env.timeline.scrollTop, 0, 'scrollTop clamps to 0 when no overflow remains');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true, 'jumpBtn hides when timeline fits without overflow');

    // Error assistant responses remain visible in Responses-only mode.
    env.liveStream.push(
      sseFrame({ seq: 7, stream_id: 'dstream-resp-5', kind: 'assistant_message', turn_id: 't-err', text: 'Upstream timeout', error: true }),
    );
    env.liveStream.push(
      sseFrame({ seq: 8, stream_id: 'dstream-resp-5', kind: 'turn_end', turn_id: 't-err' }),
    );
    await flush();
    const errBubbles = findByClass(env.timeline, 'err');
    assert.equal(errBubbles.length, 1, 'error response remains visible in Responses-only mode');
    assert.ok(dumpText(errBubbles[0]).includes('Upstream timeout'));

    // Toggle back to All and verify zero unsafe DOM elements or inline attributes anywhere.
    env.timeline.scrollHeight = 1000;
    env.activityAllBtn.dispatch('click');
    assertZeroUnsafeDom(env.timeline);
    assertZeroUnsafeDom(env.headActions);
  } finally {
    env.close();
  }
});

const atMinute = (minute) => `2030-01-01T12:${minute}:00Z`;
const promptTimes = ['10', '12', '14'].map(atMinute);
const shortTime = (at) => new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });

const checkTranscript = (env, bubbles, status, mode) => {
  assert.equal(env.timeline.getAttribute('data-activity-mode'), mode);
  const prompts = findByClass(env.timeline, 'msg-user');
  assert.deepEqual(prompts.map((row) => {
    const meta = findByClass(row, 'msg-meta')[0];
    return [meta.firstChild.textContent, meta.children.at(-1).textContent];
  }), promptTimes.map((at) => [status, shortTime(at)]));
  assert.deepEqual(findByClass(env.timeline, 'msg-bubble').map((node) => node.textContent), bubbles);
};

for (const mode of ['responses', 'all']) {
  test(`busy turn keeps prompt times and interleaved bubbles across settlement and reconnect (${mode})`, async () => {
    const snapshot = { stream_id: 'sample', last_seq: 0, status: { alive: true }, events: [], inputs: [] };
    const env = await bootDesk({
      snapshot,
      localStorage: new MockStorage({ qm_desk_activity_mode_v1: mode }),
      onPostMessage({ input_id, text }) {
        const input = { input_id, text, state: 'admitted', admitted_at: promptTimes[snapshot.inputs.length] };
        snapshot.inputs.push(input);
        return { status: 202, ok: true, async text() { return JSON.stringify({ ok: true, input }); } };
      },
    });
    const emit = (kind, at, fields = {}) => {
      const event = { kind, at, stream_id: 'sample', seq: ++snapshot.last_seq, ...fields };
      snapshot.events.push(event);
      env.liveStream.push(sseFrame(event));
    };
    const turn = { turn_id: 'busy' };
    try {
      emit('turn_start', atMinute('08'), turn);
      emit('assistant_thinking_delta', atMinute('09'), { ...turn, delta: 'Planning' });
      await flush();
      for (const text of ['First', 'Second', 'Third']) {
        env.input.value = text;
        env.doc.getElementById('desk-composer').dispatch('submit');
        await flush();
        const { input_id, admitted_at } = snapshot.inputs.at(-1);
        assert.equal(findByClass(env.timeline, 'msg-user').length, snapshot.inputs.length);
        // The POST echo can beat earlier SSE frames. Sequence, not role, breaks ties.
        if (text === 'Second') emit('assistant_message', admitted_at, { ...turn, text: 'Progress' });
        // The stream append can also be later than the durable admission.
        const at = text === 'First' ? atMinute('11') : admitted_at;
        emit('input_admitted', at, { input_id, text });
        emit('input_state', at, { input_id, input_state: 'accepted' });
        await flush();
      }
      emit('assistant_text_delta', promptTimes[2], { ...turn, delta: 'An' });
      emit('assistant_message', atMinute('16'), { ...turn, text: 'Answer' });
      await flush();
      const expected = ['First', 'Progress', 'Second', 'Third', 'Answer'];
      checkTranscript(env, expected, 'running', mode);
      for (const input of snapshot.inputs) {
        input.state = 'completed';
        emit('input_state', atMinute('16'), { ...turn, input_id: input.input_id, input_state: 'completed' });
      }
      emit('turn_end', atMinute('16'), turn);
      await flush();
      checkTranscript(env, expected, 'done', mode);
      env.reconnectBtn.dispatch('click');
      await flush();
      assert.equal(env.fetchCalls.filter(({ url }) => url.startsWith('/desk/snapshot')).length, 2);
      assert.equal(env.fetchCalls.filter(({ url }) => url === '/desk/messages').length, 3);
      checkTranscript(env, expected, 'done', mode);
      assert.equal(findByTag(env.timeline, 'details').length, mode === 'all' ? 1 : 0);
    } finally {
      env.close();
    }
  });

  test(`reload recovers clipped admissions, not the common completion time (${mode})`, async () => {
    const inputs = promptTimes.map((admitted_at, i) => ({
      input_id: `sample-${i}`, text: `Prompt ${i}`, admitted_at, state: 'completed',
    }));
    const at = atMinute('16');
    const events = [
      { kind: 'assistant_message', text: 'Answer' },
      ...inputs.map(({ input_id }) => ({ kind: 'input_state', input_id, input_state: 'completed' })),
      { kind: 'turn_end' },
    ].map((event, i) => ({ ...event, stream_id: 'sample', seq: 20 + i, turn_id: 'busy', at }));
    const env = await bootDesk({
      localStorage: new MockStorage({ qm_desk_activity_mode_v1: mode }),
      snapshot: {
        stream_id: 'sample', last_seq: 24, status: { alive: true }, has_more_before: true, events,
        inputs: [{ input_id: 'older', state: 'completed', text: 'Outside window' }, ...inputs],
      },
    });
    try {
      checkTranscript(env, ['Prompt 0', 'Prompt 1', 'Prompt 2', 'Answer'], 'done', mode);
    } finally {
      env.close();
    }
  });

  test(`mid-turn reload keeps interleaving and tied timestamps in stream order (${mode})`, async () => {
    const inputs = promptTimes.map((admitted_at, i) => ({
      input_id: `sample-${i}`, text: ['First', 'Second', 'Third'][i], admitted_at, state: 'accepted',
    }));
    const turn = { stream_id: 'sample', turn_id: 'busy' };
    const events = [
      { kind: 'turn_start', at: atMinute('08'), input_id: 'sample-0' },
      { kind: 'assistant_thinking_delta', at: atMinute('09'), delta: 'Planning' },
      ...inputs.flatMap(({ input_id, text, admitted_at: at }, i) => [
        // Each reply shares its timestamp with the next admission.
        ...(i === 1 ? [{ kind: 'assistant_message', at, text: 'Progress' }] : []),
        { kind: 'input_admitted', at, input_id, text, turn_id: undefined },
        { kind: 'input_state', at, input_id, input_state: 'accepted' },
      ]),
      { kind: 'assistant_text_delta', at: promptTimes[2], delta: 'An' },
    ].map((event, i) => ({ ...turn, seq: i + 1, ...event }));
    const env = await bootDesk({
      localStorage: new MockStorage({ qm_desk_activity_mode_v1: mode }),
      snapshot: {
        stream_id: 'sample', last_seq: events.length, events, inputs,
        // The daemon reports the last prompt accepted into the turn as active.
        status: { alive: true, busy: true, phase: 'busy', active_input: 'sample-2' },
      },
    });
    try {
      checkTranscript(env, ['First', 'Progress', 'Second', 'Third', 'An'], 'running', mode);
      // Only the block after the last prompt is still live.
      const streaming = findByClass(env.timeline, 'msg-assistant').filter((n) => dumpText(n).includes('streaming'));
      assert.equal(streaming.length, 1);
      assert.equal(streaming[0], env.timeline.children.at(-1));
      assert.equal(findByTag(env.timeline, 'details').length, mode === 'all' ? 1 : 0);
      env.liveStream.push(sseFrame({ ...turn, seq: events.length + 1, kind: 'assistant_message', at: atMinute('16'), text: 'Answer' }));
      await flush();
      checkTranscript(env, ['First', 'Progress', 'Second', 'Third', 'Answer'], 'running', mode);
    } finally {
      env.close();
    }
  });

  test(`hidden activity after a queued prompt moves the live block below it (${mode})`, async () => {
    const env = await bootDesk({
      localStorage: new MockStorage({ qm_desk_activity_mode_v1: mode }),
      snapshot: { stream_id: 'sample', last_seq: 0, status: { alive: true }, events: [], inputs: [] },
    });
    let seq = 0;
    const emit = (kind, fields = {}) =>
      env.liveStream.push(sseFrame({ kind, at: promptTimes[0], stream_id: 'sample', seq: ++seq, turn_id: 'busy', ...fields }));
    const rows = () => env.timeline.children.map((node) =>
      node.classList.contains('msg-user') ? `user:${findByClass(node, 'msg-bubble')[0].textContent}` : node.className);
    try {
      emit('turn_start');
      emit('assistant_text_delta', { delta: 'Working' });
      emit('input_admitted', { turn_id: undefined, input_id: 'sample-next', text: 'Next' });
      await flush();
      // Thinking and tool events are hidden in Responses. They still start
      // the turn's next block, so the earlier block must stop streaming.
      emit('assistant_thinking_delta', { delta: 'Planning' });
      emit('tool_start', { tool_call_id: 'call-1', tool_name: 'Read' });
      await flush();
      assert.deepEqual(rows(), ['msg msg-assistant', 'user:Next', 'msg msg-assistant']);
      const [earlier, , live] = env.timeline.children;
      assert.equal(findByClass(earlier, 'msg-bubble')[0].textContent, 'Working');
      assert.equal(dumpText(earlier).includes('streaming'), false);
      assert.equal(dumpText(live).includes('streaming'), true);
      if (mode === 'responses') {
        assert.equal(findByAttr(live, 'data-desk-working', 'true').length, 1);
      } else {
        assert.equal(findByTag(live, 'details').length, 1);
        assert.equal(findByClass(live, 'tool-chip').length, 1);
      }
    } finally {
      env.close();
    }
  });
}

test('handles mid-turn snapshot reload and interleaved text -> tool -> text streaming in Responses-only', async () => {
  const midTurnSnapshot = {
    stream_id: 'dstream-resp-6',
    base_seq: 0,
    last_seq: 4,
    cursor: 'dstream-resp-6:4',
    status: {
      alive: true,
      phase: 'busy',
      busy: true,
      active_input: 'inp-mid',
      stream_id: 'dstream-resp-6',
      session_id: 'ses-mid',
    },
    events: [
      { seq: 1, stream_id: 'dstream-resp-6', kind: 'input_admitted', input_id: 'inp-mid', text: 'Check logs' },
      { seq: 2, stream_id: 'dstream-resp-6', kind: 'turn_start', turn_id: 't-mid', input_id: 'inp-mid' },
      { seq: 3, stream_id: 'dstream-resp-6', kind: 'assistant_thinking_delta', turn_id: 't-mid', delta: 'Reading recent logs' },
      { seq: 4, stream_id: 'dstream-resp-6', kind: 'tool_start', turn_id: 't-mid', tool_call_id: 'tc-mid', tool_name: 'read', tool_summary: 'daemon.log' },
    ],
    inputs: [{ input_id: 'inp-mid', text: 'Check logs', state: 'inflight' }],
    uncertain_inputs: [],
    handoff_refs: [],
  };

  const env = await bootDesk({ snapshot: midTurnSnapshot });
  try {
    assert.equal(env.timeline.getAttribute('data-activity-mode'), 'responses');
    // Reloading mid-turn with only thinking/tool activity in default Responses-only shows Working indicator.
    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 1);
    assert.equal(findByTag(env.timeline, 'details').length, 0);
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 0);

    // Pre-tool text arrives -> Working indicator disappears.
    env.liveStream.push(
      sseFrame({ seq: 5, stream_id: 'dstream-resp-6', kind: 'tool_end', turn_id: 't-mid', tool_call_id: 'tc-mid', tool_name: 'read', tool_summary: 'ok' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 6, stream_id: 'dstream-resp-6', kind: 'assistant_text_delta', turn_id: 't-mid', delta: 'Checking second log…' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 7, stream_id: 'dstream-resp-6', kind: 'assistant_message', turn_id: 't-mid', text: 'Checking second log…' }),
    );
    // Second tool call runs mid-turn after pre-tool text.
    env.liveStream.push(
      sseFrame({ seq: 8, stream_id: 'dstream-resp-6', kind: 'tool_start', turn_id: 't-mid', tool_call_id: 'tc-mid-2', tool_name: 'bash', tool_summary: 'tail -n 20 app.log' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 9, stream_id: 'dstream-resp-6', kind: 'tool_end', turn_id: 't-mid', tool_call_id: 'tc-mid-2', tool_name: 'bash', tool_summary: 'done' }),
    );
    // Post-tool text arrives and turn ends.
    env.liveStream.push(
      sseFrame({ seq: 10, stream_id: 'dstream-resp-6', kind: 'assistant_text_delta', turn_id: 't-mid', delta: 'No errors found.' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 11, stream_id: 'dstream-resp-6', kind: 'assistant_message', turn_id: 't-mid', text: 'No errors found.' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 12, stream_id: 'dstream-resp-6', kind: 'turn_end', turn_id: 't-mid', input_id: 'inp-mid' }),
    );
    await flush();

    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 0);
    assert.equal(findByTag(env.timeline, 'details').length, 0);
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 0);
    const mdBubbles = findByClass(env.timeline, 'md-body');
    assert.equal(mdBubbles.length, 2, 'both pre-tool and post-tool response bubbles visible');
    assert.ok(dumpText(mdBubbles[0]).includes('Checking second log'));
    assert.ok(dumpText(mdBubbles[1]).includes('No errors found.'));

    // Switching back to All restores thinking + both tool chips in exact chronological segment order.
    env.activityAllBtn.dispatch('click');
    const turnNode = findByClass(env.timeline, 'msg-assistant')[0];
    const segmentClasses = turnNode.children.map((c) => c.className);
    assert.equal(segmentClasses[0], 'msg-thinking');
    assert.equal(segmentClasses[1], 'msg-tools');
    assert.equal(segmentClasses[2], 'msg-bubble md-body');
    assert.equal(segmentClasses[3], 'msg-tools');
    assert.equal(segmentClasses[4], 'msg-bubble md-body');
    assert.equal(findByClass(env.timeline, 'tool-chip').length, 2);
  } finally {
    env.close();
  }
});

test('filters daemon-synthesized [tool call: ...] assistant_message lines in Responses-only while preserving memory and fenced code', async () => {
  const snapshot = {
    stream_id: 'dstream-resp-7',
    base_seq: 0,
    last_seq: 11,
    cursor: 'dstream-resp-7:11',
    status: {
      alive: true,
      phase: 'idle',
      busy: false,
      stream_id: 'dstream-resp-7',
      session_id: 'ses-resp-7',
    },
    events: [
      { seq: 1, stream_id: 'dstream-resp-7', kind: 'input_admitted', input_id: 'inp-1', text: 'Inspect files' },
      // Settled tool-only turn whose assistant_message carries daemon-synthesized [tool call: ...] lines.
      { seq: 2, stream_id: 'dstream-resp-7', kind: 'turn_start', turn_id: 't-settled-tc', input_id: 'inp-1' },
      { seq: 3, stream_id: 'dstream-resp-7', kind: 'assistant_thinking_delta', turn_id: 't-settled-tc', delta: 'Listing directory' },
      { seq: 4, stream_id: 'dstream-resp-7', kind: 'assistant_message', turn_id: 't-settled-tc', text: '[tool call: read]\n[tool call: bash]' },
      { seq: 5, stream_id: 'dstream-resp-7', kind: 'tool_start', turn_id: 't-settled-tc', tool_call_id: 'tc-r', tool_name: 'read', tool_summary: 'a.go' },
      { seq: 6, stream_id: 'dstream-resp-7', kind: 'tool_end', turn_id: 't-settled-tc', tool_call_id: 'tc-r', tool_name: 'read', tool_summary: 'ok' },
      { seq: 7, stream_id: 'dstream-resp-7', kind: 'turn_end', turn_id: 't-settled-tc', input_id: 'inp-1' },
      // Settled mixed preamble + [tool call: ...] turn.
      { seq: 8, stream_id: 'dstream-resp-7', kind: 'turn_start', turn_id: 't-mixed-tc', input_id: 'inp-1' },
      { seq: 9, stream_id: 'dstream-resp-7', kind: 'assistant_message', turn_id: 't-mixed-tc', text: 'Checking **logs**...\n\n[tool call: codemode]\n[tool call: bash]' },
      { seq: 10, stream_id: 'dstream-resp-7', kind: 'turn_end', turn_id: 't-mixed-tc', input_id: 'inp-1' },
      // Turn documenting [tool call: ...] inside fenced code blocks and inline prose (must NOT be stripped).
      {
        seq: 11,
        stream_id: 'dstream-resp-7',
        kind: 'assistant_message',
        turn_id: 't-fenced',
        text: 'Marker format uses `[tool call: codemode]` inline.\n\n```text\n[tool call: codemode]\n```\n\n~~~txt\n[tool call: bash]\n~~~',
      },
    ],
    inputs: [],
    uncertain_inputs: [],
    handoff_refs: [],
  };

  const env = await bootDesk({ snapshot });
  try {
    // 1. Settled tool-only turn with [tool call: ...] text is omitted cleanly in default Responses-only mode.
    const assistantTurns = findByClass(env.timeline, 'msg-assistant');
    assert.equal(assistantTurns.length, 2, 'settled [tool call: ...]-only turn must be omitted');
    assert.equal(assistantTurns[0].getAttribute('data-turn-id'), 't-mixed-tc');
    assert.equal(assistantTurns[1].getAttribute('data-turn-id'), 't-fenced');

    // 2. Mixed preamble + [tool call: ...] strips tool-call markers in both Markdown and Raw modes.
    const mixedBubbleMd = findByClass(assistantTurns[0], 'md-body')[0];
    assert.ok(mixedBubbleMd);
    assert.equal(mixedBubbleMd.textContent, 'Checking logs...');
    assert.equal(findByTag(mixedBubbleMd, 'strong')[0].textContent, 'logs');
    assert.equal(mixedBubbleMd.textContent.includes('[tool call:'), false, 'mixed Markdown bubble must not leak [tool call: ...]');

    // 3. Fenced code blocks and inline prose keep literal [tool call: ...] markers intact.
    const fencedBubbleMd = findByClass(assistantTurns[1], 'md-body')[0];
    assert.ok(fencedBubbleMd);
    assert.ok(fencedBubbleMd.textContent.includes('Marker format uses [tool call: codemode] inline.'));
    const preBlocks = findByTag(fencedBubbleMd, 'pre');
    assert.equal(preBlocks.length, 2, 'both fenced code blocks rendered');
    assert.ok(preBlocks[0].textContent.includes('[tool call: codemode]'));
    assert.ok(preBlocks[1].textContent.includes('[tool call: bash]'));

    // Toggle Markdown -> Raw while in Responses-only: mixed bubble still strips [tool call: ...], fenced keeps literal text.
    env.formatRawBtn.dispatch('click');
    const mixedRaw = findByClass(findByClass(env.timeline, 'msg-assistant')[0], 'msg-raw')[0];
    assert.equal(mixedRaw.textContent, 'Checking **logs**...');
    assert.equal(mixedRaw.textContent.includes('[tool call:'), false, 'mixed Raw bubble must not leak [tool call: ...]');
    const fencedRaw = findByClass(findByClass(env.timeline, 'msg-assistant')[1], 'msg-raw')[0];
    assert.ok(fencedRaw.textContent.includes('```text\n[tool call: codemode]\n```'));
    env.formatMdBtn.dispatch('click');

    // 4. Streaming real-daemon sequence: turn_start -> thinking -> assistant_message('[tool call: codemode]') -> tool_start/end -> text.
    env.liveStream.push(
      sseFrame({ seq: 12, stream_id: 'dstream-resp-7', kind: 'turn_start', turn_id: 't-stream-tc', input_id: 'inp-2' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 13, stream_id: 'dstream-resp-7', kind: 'assistant_thinking_delta', turn_id: 't-stream-tc', delta: 'Running codemode' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 14, stream_id: 'dstream-resp-7', kind: 'assistant_message', turn_id: 't-stream-tc', text: '[tool call: codemode]' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 15, stream_id: 'dstream-resp-7', kind: 'tool_start', turn_id: 't-stream-tc', tool_call_id: 'tc-cm', tool_name: 'codemode', tool_summary: 'query' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 16, stream_id: 'dstream-resp-7', kind: 'tool_end', turn_id: 't-stream-tc', tool_call_id: 'tc-cm', tool_name: 'codemode', tool_summary: 'done' }),
    );
    await flush();

    // Working... MUST stay shown and [tool call: codemode] must NOT render as a response bubble!
    const working = findByAttr(env.timeline, 'data-desk-working', 'true');
    assert.equal(working.length, 1, 'Working indicator must stay active after [tool call: ...] assistant_message');
    const liveTurnNode = findByAttr(env.timeline, 'data-turn-id', 't-stream-tc')[0];
    assert.equal(dumpText(liveTurnNode).includes('[tool call:'), false, 'streaming turn must not leak [tool call: ...]');

    // Real assistant response text arrives -> Working... is replaced cleanly.
    env.liveStream.push(
      sseFrame({ seq: 17, stream_id: 'dstream-resp-7', kind: 'assistant_text_delta', turn_id: 't-stream-tc', delta: 'All checks passed.' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 18, stream_id: 'dstream-resp-7', kind: 'assistant_message', turn_id: 't-stream-tc', text: 'All checks passed.' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 19, stream_id: 'dstream-resp-7', kind: 'turn_end', turn_id: 't-stream-tc', input_id: 'inp-2' }),
    );
    await flush();
    assert.equal(findByAttr(env.timeline, 'data-desk-working', 'true').length, 0);
    const settledLiveTurn = findByAttr(env.timeline, 'data-turn-id', 't-stream-tc')[0];
    assert.ok(dumpText(settledLiveTurn).includes('All checks passed.'));
    assert.equal(dumpText(settledLiveTurn).includes('[tool call:'), false);

    // 5. Switching to All restores full unmutated seg.text (including [tool call: ...]) and all settled turns!
    env.activityAllBtn.dispatch('click');
    assert.equal(findByClass(env.timeline, 'msg-assistant').length, 4, 'all 4 turns restored in All mode');
    const restoredSettled = findByAttr(env.timeline, 'data-turn-id', 't-settled-tc')[0];
    assert.ok(dumpText(restoredSettled).includes('[tool call: read]'));
    assert.ok(dumpText(restoredSettled).includes('[tool call: bash]'));
    const restoredMixed = findByAttr(env.timeline, 'data-turn-id', 't-mixed-tc')[0];
    assert.ok(dumpText(restoredMixed).includes('[tool call: codemode]'));
    const restoredStream = findByAttr(env.timeline, 'data-turn-id', 't-stream-tc')[0];
    assert.ok(dumpText(restoredStream).includes('[tool call: codemode]'));
    assert.ok(dumpText(restoredStream).includes('codemode (done)'));
    assertZeroUnsafeDom(env.timeline);
  } finally {
    env.close();
  }
});
