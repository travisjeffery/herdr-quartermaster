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
    this._scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
    this.lagScrollWrites = false;
    this.subpixelShortfall = 0;
    this.scrollToCalls = [];
    this.onScrollWrite = null;
  }
  get scrollTop() {
    return this._scrollTop;
  }
  set scrollTop(v) {
    const clamped = Math.max(0, Number(v) || 0);
    if (!this.lagScrollWrites) {
      this._scrollTop = clamped;
    }
    if (typeof this.onScrollWrite === 'function') {
      this.onScrollWrite(clamped, 'prop');
    }
  }
  scrollTo(opts) {
    this.scrollToCalls.push(opts);
    if (opts && typeof opts.top === 'number') {
      const target = Math.max(0, opts.top);
      if (!this.lagScrollWrites) {
        const maxScroll = Math.max(0, this.scrollHeight - this.clientHeight);
        if (target > maxScroll) {
          // Simulate browser clamping scrollTo(scrollHeight) to exact maxScroll.
          this._scrollTop = maxScroll;
        } else if (this.subpixelShortfall > 0 && target === maxScroll && maxScroll > 0) {
          this._scrollTop = Math.max(0, maxScroll - this.subpixelShortfall);
        } else {
          this._scrollTop = target;
        }
      }
      if (typeof this.onScrollWrite === 'function') {
        this.onScrollWrite(target, 'scrollTo');
      }
    }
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
    if (this.children.length === 0) {
      this._scrollTop = 0;
      if (typeof this.onScrollWrite === 'function') {
        this.onScrollWrite(0, 'clear');
      }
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
    (this.listeners[ev] ||= []).push(fn);
  }
  removeEventListener(ev, fn) {
    const list = this.listeners[ev];
    if (!list) return;
    const idx = list.indexOf(fn);
    if (idx >= 0) list.splice(idx, 1);
  }
  dispatch(ev, obj = {}) {
    let prevented = false;
    const eventObj = {
      preventDefault() {
        prevented = true;
      },
      ...obj,
    };
    for (const fn of [...(this.listeners[ev] || [])]) {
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

const makeFakeRaf = () => {
  let nextId = 1;
  const queue = new Map();
  return {
    requestAnimationFrame(fn) {
      const id = nextId++;
      queue.set(id, fn);
      return id;
    },
    cancelAnimationFrame(id) {
      queue.delete(id);
    },
    pendingCount() {
      return queue.size;
    },
    flushOne() {
      const entries = [...queue.entries()];
      queue.clear();
      for (const [, fn] of entries) fn();
    },
    flushAll(max = 8) {
      for (let i = 0; i < max && queue.size > 0; i += 1) {
        this.flushOne();
      }
    },
  };
};

const makeFakeTimers = () => {
  let nextId = 1;
  const tasks = new Map();
  return {
    setTimeout(fn, delay) {
      const id = nextId++;
      tasks.set(id, { fn, delay });
      return id;
    },
    clearTimeout(id) {
      tasks.delete(id);
    },
    flushAll() {
      const entries = [...tasks.entries()];
      tasks.clear();
      for (const [, t] of entries) t.fn();
    },
  };
};

const makeMockResizeObserverClass = () => {
  const instances = [];
  class MockResizeObserver {
    constructor(cb) {
      this.cb = cb;
      this.observed = new Set();
      this.disconnected = false;
      instances.push(this);
    }
    observe(target) {
      this.observed.add(target);
    }
    unobserve(target) {
      this.observed.delete(target);
    }
    disconnect() {
      this.observed.clear();
      this.disconnected = true;
    }
    trigger() {
      this.cb([...this.observed].map((target) => ({ target })));
    }
  }
  MockResizeObserver.instances = instances;
  MockResizeObserver.triggerAll = () => {
    for (const inst of instances) {
      if (inst.observed.size > 0) inst.trigger();
    }
  };
  return MockResizeObserver;
};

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
  shell.setAttribute('data-default-tab', opts.defaultTab || 'desk');
  const mobileDeskTab = mk('button', '', 'mobile-tab');
  mobileDeskTab.setAttribute('data-tab-target', 'desk');
  const mobileInboxTab = mk('button', '', 'mobile-tab');
  mobileInboxTab.setAttribute('data-tab-target', 'inbox');

  const layoutSplitBtn = mk('button', '', 'layout-btn');
  layoutSplitBtn.setAttribute('data-layout-mode', 'split');
  const layoutInboxBtn = mk('button', '', 'layout-btn');
  layoutInboxBtn.setAttribute('data-layout-mode', 'inbox');

  const panel = mk('div', 'desk-panel', 'desk-panel');
  const head = mk('div', '', 'desk-head');
  const headActions = mk('div', '', 'desk-head-actions');

  const formatSeg = mk('div', '', 'desk-seg');
  const formatMdBtn = mk('button', 'desk-format-md-btn', 'desk-seg-btn active');
  const formatRawBtn = mk('button', 'desk-format-raw-btn', 'desk-seg-btn');
  formatSeg.appendChild(formatMdBtn);
  formatSeg.appendChild(formatRawBtn);

  const activitySeg = mk('div', '', 'desk-seg');
  const activityResponsesBtn = mk('button', 'desk-activity-responses-btn', 'desk-seg-btn active');
  const activityAllBtn = mk('button', 'desk-activity-all-btn', 'desk-seg-btn');
  activitySeg.appendChild(activityResponsesBtn);
  activitySeg.appendChild(activityAllBtn);

  const followBtn = mk('button', 'desk-follow-btn', 'desk-toggle-btn active');
  followBtn.setAttribute('type', 'button');
  followBtn.setAttribute('data-desk-follow', 'on');
  followBtn.setAttribute('data-desk-follow-state', 'following');
  followBtn.setAttribute('aria-pressed', 'true');
  followBtn.textContent = 'Follow';

  const rotateBtn = mk('button', 'desk-rotate-btn', 'btn btn-sm');
  const reconnectBtn = mk('button', 'desk-reconnect-btn', 'btn btn-sm');
  headActions.appendChild(formatSeg);
  headActions.appendChild(activitySeg);
  headActions.appendChild(followBtn);
  headActions.appendChild(rotateBtn);
  headActions.appendChild(reconnectBtn);
  head.appendChild(headActions);
  panel.appendChild(head);

  mk('span', 'desk-status-tag');
  mk('span', 'desk-session-tag');
  const banners = mk('div', 'desk-banners');
  const handoffWrap = mk('div', 'desk-handoff-strip');
  const timeline = mk('div', 'desk-timeline', 'desk-timeline');
  if (typeof opts.initialScrollHeight === 'number') timeline.scrollHeight = opts.initialScrollHeight;
  if (typeof opts.initialClientHeight === 'number') timeline.clientHeight = opts.initialClientHeight;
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
  panel.appendChild(handoffWrap);
  panel.appendChild(timeline);
  panel.appendChild(jumpBtn);
  panel.appendChild(form);
  shell.appendChild(panel);

  const localStorage = opts.localStorage ?? new MockStorage();
  const sessionStorage = opts.sessionStorage ?? new MockStorage();
  const raf = makeFakeRaf();
  const MockRO = makeMockResizeObserverClass();
  let liveStream = makePushStream();
  const streams = [liveStream];
  const fetchCalls = [];
  let currentSnapshot = opts.snapshot ?? {
    stream_id: 'dstream-follow-1',
    base_seq: 0,
    last_seq: 2,
    cursor: 'dstream-follow-1:2',
    status: {
      alive: true,
      phase: 'idle',
      busy: false,
      stream_id: 'dstream-follow-1',
      session_id: 'ses-follow-1',
    },
    events: [
      {
        seq: 1,
        stream_id: 'dstream-follow-1',
        kind: 'input_admitted',
        input_id: 'inp-1',
        text: 'Check status',
        input_state: 'completed',
      },
      {
        seq: 2,
        stream_id: 'dstream-follow-1',
        kind: 'assistant_message',
        turn_id: 't-1',
        text: 'Everything is **healthy**.',
      },
    ],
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
    querySelectorAll: (sel) => {
      if (sel === '[data-tab-target]') return [mobileDeskTab, mobileInboxTab];
      if (sel === '[data-layout-mode]') return [layoutSplitBtn, layoutInboxBtn];
      return [];
    },
    createElement: (tag) => new MockEl(tag),
    createTextNode: (text) => new MockText(text),
    addEventListener: () => {},
  };

  const winListeners = Object.create(null);
  const win = {
    localStorage,
    sessionStorage,
    crypto: globalThis.crypto,
    location: { hash: '', reload() {} },
    ResizeObserver: MockRO,
    requestAnimationFrame: (fn) => raf.requestAnimationFrame(fn),
    cancelAnimationFrame: (id) => raf.cancelAnimationFrame(id),
    addEventListener(ev, fn) {
      (winListeners[ev] ||= []).push(fn);
    },
    removeEventListener(ev, fn) {
      const list = winListeners[ev];
      if (!list) return;
      const idx = list.indexOf(fn);
      if (idx >= 0) list.splice(idx, 1);
    },
    dispatch(ev, obj = {}) {
      for (const fn of [...(winListeners[ev] || [])]) fn(obj);
    },
  };

  const fetchImpl = async (url, init = {}) => {
    fetchCalls.push({ url, method: init.method || 'GET', body: init.body || null });
    if (String(url).startsWith('/desk/snapshot')) {
      return {
        status: 200,
        ok: true,
        async text() {
          return JSON.stringify({ ok: true, snapshot: currentSnapshot });
        },
      };
    }
    if (String(url).startsWith('/desk/events')) {
      const nextStream = makePushStream();
      liveStream = nextStream;
      streams.push(nextStream);
      return {
        status: 200,
        ok: true,
        body: nextStream.body,
      };
    }
    if (String(url) === '/desk/messages') {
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
    ResizeObserver: MockRO,
    requestAnimationFrame: (fn) => raf.requestAnimationFrame(fn),
    cancelAnimationFrame: (id) => raf.cancelAnimationFrame(id),
    setTimeout: globalThis.setTimeout,
    clearTimeout: globalThis.clearTimeout,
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
    followBtn,
    rotateBtn,
    reconnectBtn,
    mobileDeskTab,
    mobileInboxTab,
    layoutSplitBtn,
    layoutInboxBtn,
    timeline,
    jumpBtn,
    form,
    input,
    sendBtn,
    localStorage,
    raf,
    MockRO,
    win,
    doc,
    fetchCalls,
    get liveStream() {
      return liveStream;
    },
    setSnapshot(nextSnap) {
      currentSnapshot = nextSnap;
    },
    close() {
      win.dispatch('beforeunload');
      for (const s of streams) s.close();
    },
  };
};

test('scroll-follow helpers default to ON, normalize persisted values, and degrade safely when storage throws', async () => {
  const env = await bootDesk();
  try {
    const api = env.win.qmDeskScrollFollow;
    assert.ok(api, 'desk.js must export window.qmDeskScrollFollow');
    assert.equal(api.FOLLOW_SCROLL_KEY, 'qm_desk_follow_scroll_v1');

    assert.equal(api.normalizeFollowScroll(null), true);
    assert.equal(api.normalizeFollowScroll(undefined), true);
    assert.equal(api.normalizeFollowScroll(''), true);
    assert.equal(api.normalizeFollowScroll('on'), true);
    assert.equal(api.normalizeFollowScroll('true'), true);
    assert.equal(api.normalizeFollowScroll('1'), true);
    assert.equal(api.normalizeFollowScroll('corrupt-value'), true);
    assert.equal(api.normalizeFollowScroll('off'), false);
    assert.equal(api.normalizeFollowScroll(' OFF '), false);
    assert.equal(api.normalizeFollowScroll('false'), false);
    assert.equal(api.normalizeFollowScroll('0'), false);

    const throwingStore = {
      getItem() {
        throw new Error('storage blocked');
      },
      setItem() {
        throw new Error('storage blocked');
      },
    };
    assert.equal(api.loadFollowScrollPreference(throwingStore), true);
    assert.equal(api.loadFollowScrollPreference(new MockStorage({ qm_desk_follow_scroll_v1: 'off' })), false);
    assert.equal(api.loadFollowScrollPreference(new MockStorage({ qm_desk_follow_scroll_v1: 'on' })), true);
  } finally {
    env.close();
  }
});

test('controller handles async programmatic scroll events, smooth lag, subpixel rounding, and DOM growth without falsely unsticking', async () => {
  const env = await bootDesk();
  try {
    const { createScrollFollowController } = env.win.qmDeskScrollFollow;
    const timeline = new MockEl('div', 't-unit');
    timeline.scrollHeight = 1000;
    timeline.clientHeight = 300;
    const jumpBtn = new MockEl('button', 'j-unit', 'hidden');
    const followBtn = new MockEl('button', 'f-unit', 'desk-toggle-btn active');
    const store = new MockStorage();
    const raf = makeFakeRaf();
    const timers = makeFakeTimers();
    const MockRO = makeMockResizeObserverClass();
    let clock = 1000;

    const ctrl = createScrollFollowController({
      timeline,
      jumpBtn,
      followBtn,
      storage: store,
      now: () => clock,
      requestAnimationFrame: (fn) => raf.requestAnimationFrame(fn),
      cancelAnimationFrame: (id) => raf.cancelAnimationFrame(id),
      setTimeout: (fn, ms) => timers.setTimeout(fn, ms),
      clearTimeout: (id) => timers.clearTimeout(id),
      ResizeObserver: MockRO,
    });

    // 1. Initial programmatic pin + consecutive async scroll events + DOM growth before scroll settles.
    ctrl.pinToBottom();
    assert.equal(timeline.scrollTop, 700);
    assert.equal(ctrl.isPinned(), true);
    assert.equal(jumpBtn.classList.contains('hidden'), true);

    // Simulate async browser scroll event arriving AFTER scrollHeight grew from 1000 -> 1400
    // (as happens when images/markdown/code blocks reflow before the browser dispatches scroll).
    timeline.scrollHeight = 1400;
    clock += 10;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true, 'DOM growth before async scroll must NOT unstick');
    assert.equal(timeline.scrollTop, 1100, 'DOM growth during async scroll re-pins to new bottom');
    assert.equal(jumpBtn.classList.contains('hidden'), true);

    // 2. Post-layout RAF re-pin when layout grows after synchronous render.
    timeline.scrollHeight = 1600;
    raf.flushOne();
    assert.equal(ctrl.isPinned(), true);
    assert.equal(timeline.scrollTop, 1300, 'post-layout RAF re-pins after async layout expansion');
    raf.flushAll();

    // 3. Consecutive programmatic scrolls under smooth-scroll / deferred lag.
    timeline.lagScrollWrites = true;
    timeline._scrollTop = 0;
    timeline.scrollHeight = 2000; // maxScroll = 1700
    ctrl.pinToBottom();
    assert.equal(ctrl.isPinned(), true);
    // Intermediate scroll events advancing toward target must NOT unstick.
    timeline._scrollTop = 400;
    clock += 16;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true, 'intermediate downward scroll during programmatic pin must not unstick');
    timeline._scrollTop = 1200;
    clock += 16;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true);
    timeline.lagScrollWrites = false;
    raf.flushAll();
    assert.equal(timeline.scrollTop, 1700);
    assert.equal(ctrl.isPinned(), true);

    // 4. Chromium/WebKit subpixel DPI rounding shortfall (scrollTo(maxScroll) lands 1.5px short -> bumped to scrollHeight clamp).
    timeline.subpixelShortfall = 1.5;
    timeline.scrollHeight = 2200; // maxScroll = 1900
    ctrl.pinToBottom();
    assert.equal(timeline.scrollTop, 1900, 'subpixel shortfall falls back to scrollHeight clamp');
    timeline.subpixelShortfall = 0;
    // Fractional scrollTop 1898.67 (1.33px from 1900) + subsequent growth to 2500 stays pinned.
    timeline._scrollTop = 1898.67;
    timeline.scrollHeight = 2500; // maxScroll = 2200
    clock += 20;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true, 'subpixel fractional scrollTop + DOM growth stays pinned');
    assert.equal(timeline.scrollTop, 2200);
    raf.flushAll();

    // 5. Clicking inside timeline (pointerdown without upward scroll) + DOM growth does NOT unstick.
    timeline.dispatch('pointerdown');
    timeline.scrollHeight = 2700;
    clock += 20;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true, 'pointerdown without upward scroll must not falsely unstick');
    assert.equal(timeline.scrollTop, 2400);

    // 6. Horizontal wheel (e.g. code block sideways scroll) does NOT unstick.
    timeline.dispatch('wheel', { deltaX: -80, deltaY: 0 });
    assert.equal(ctrl.isPinned(), true, 'horizontal wheel must not pause auto-follow');

    // 7. ResizeObserver viewport shrink (e.g. mobile soft keyboard / banner) re-pins when pinned.
    timeline.clientHeight = 200; // maxScroll = 2500
    MockRO.triggerAll();
    assert.equal(ctrl.isPinned(), true);
    assert.equal(timeline.scrollTop, 2500, 'ResizeObserver re-pins on viewport shrink');

    // 8. Hidden container (display:none -> clientHeight 0, scrollHeight 0) preserves pinned state and re-pins on reveal.
    timeline.clientHeight = 0;
    timeline.scrollHeight = 0;
    timeline._scrollTop = 0;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true, 'collapsed container must not lose pinned state');
    timeline.clientHeight = 300;
    timeline.scrollHeight = 2800; // maxScroll = 2500
    ctrl.onLayoutChange();
    assert.equal(timeline.scrollTop, 2500, 'revealing hidden container immediately pins to latest');
    assert.equal(ctrl.isPinned(), true);

    ctrl.destroy();
  } finally {
    env.close();
  }
});

test('controller distinguishes intentional user scroll-up (wheel, touch, key, scrollbar, small overflow) and resumes cleanly', async () => {
  const env = await bootDesk();
  try {
    const { createScrollFollowController } = env.win.qmDeskScrollFollow;
    const timeline = new MockEl('div', 't-user');
    timeline.scrollHeight = 1000;
    timeline.clientHeight = 300;
    const jumpBtn = new MockEl('button', 'j-user', 'hidden');
    const followBtn = new MockEl('button', 'f-user', 'desk-toggle-btn active');
    const store = new MockStorage();
    let clock = 5000;

    const ctrl = createScrollFollowController({
      timeline,
      jumpBtn,
      followBtn,
      storage: store,
      now: () => clock,
      requestAnimationFrame: null,
      cancelAnimationFrame: null,
      setTimeout: null,
      clearTimeout: null,
      ResizeObserver: null,
    });
    ctrl.pinToBottom();
    assert.equal(timeline.scrollTop, 700);

    // 1. Wheel up immediately pauses pinning (before browser even moves scrollTop) so streaming delta cannot yank back.
    timeline.dispatch('wheel', { deltaY: -120, deltaX: 0 });
    assert.equal(ctrl.isPinned(), false, 'wheel up pauses live pinning immediately');
    assert.equal(ctrl.isFollowEnabled(), true, 'wheel up does not persist Follow OFF');
    assert.equal(store.getItem('qm_desk_follow_scroll_v1'), null);
    assert.equal(followBtn.getAttribute('data-desk-follow-state'), 'paused');

    // Browser applies wheel movement (700 -> 650, still < 60px away): must NOT falsely re-pin on upward movement!
    clock += 16;
    timeline._scrollTop = 650;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), false, 'first upward scroll frame inside 60px must stay paused');

    // Browser continues moving up (650 -> 450): Jump to latest appears.
    clock += 16;
    timeline._scrollTop = 450;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), false);
    assert.equal(jumpBtn.classList.contains('hidden'), false, 'Jump to latest shown when scrolled up');

    // Reversing direction immediately (dragging scrollbar back down to bottom within 350ms) resumes pinning.
    clock += 30;
    timeline._scrollTop = 700;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true, 'scrolling down to bottom resumes live pinning');
    assert.equal(jumpBtn.classList.contains('hidden'), true);
    assert.equal(followBtn.getAttribute('data-desk-follow-state'), 'following');

    // 2. Touch swipe down (scrolling timeline up) pauses pinning; swiping up back to bottom resumes.
    clock += 500;
    timeline.dispatch('touchstart', { touches: [{ clientY: 200 }] });
    timeline.dispatch('touchmove', { touches: [{ clientY: 260 }] });
    assert.equal(ctrl.isPinned(), false, 'touch swipe down pauses pinning');
    timeline._scrollTop = 500;
    timeline.dispatch('scroll');
    assert.equal(jumpBtn.classList.contains('hidden'), false);
    timeline.dispatch('touchmove', { touches: [{ clientY: 180 }] });
    timeline._scrollTop = 700;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), true, 'touch swipe up to bottom resumes pinning');
    timeline.dispatch('touchend');

    // 3. Timeline keyboard PageUp pauses pinning; clicking Follow while paused resumes and scrolls to bottom.
    clock += 500;
    timeline.dispatch('keydown', { key: 'PageUp' });
    assert.equal(ctrl.isPinned(), false, 'PageUp pauses pinning');
    timeline._scrollTop = 300;
    timeline.dispatch('scroll');
    assert.equal(jumpBtn.classList.contains('hidden'), false);
    followBtn.dispatch('click');
    assert.equal(ctrl.isFollowEnabled(), true, 'clicking Follow while paused keeps Follow ON');
    assert.equal(ctrl.isPinned(), true, 'clicking Follow while paused resumes live pinning');
    assert.equal(timeline.scrollTop, 700);
    assert.equal(jumpBtn.classList.contains('hidden'), true);

    // 4. Small overflow (maxScroll = 50 < 60): scrolling to top still unsticks and shows Jump to latest.
    clock += 500;
    timeline.scrollHeight = 350;
    timeline.clientHeight = 300; // maxScroll = 50
    ctrl.pinToBottom();
    assert.equal(timeline.scrollTop, 50);
    timeline._scrollTop = 0;
    timeline.dispatch('scroll');
    assert.equal(ctrl.isPinned(), false, 'scrolling to top of small overflow must unstick');
    assert.equal(jumpBtn.classList.contains('hidden'), false);

    // 5. Window resize growing taller so no overflow remains clears paused state cleanly.
    timeline.clientHeight = 400; // maxScroll = 0
    timeline._scrollTop = 0;
    ctrl.onContentResize();
    assert.equal(ctrl.isPinned(), true);
    assert.equal(jumpBtn.classList.contains('hidden'), true);

    ctrl.destroy();
  } finally {
    env.close();
  }
});

test('desk.js defaults Follow ON, stays pinned across load/deltas/toggles/resizes/sends, and pauses cleanly on user scroll-up', async () => {
  const env = await bootDesk({
    initialScrollHeight: 1000,
    initialClientHeight: 300,
  });
  try {
    // Default boot: Follow ON, pinned to bottom (700), Jump to latest hidden.
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(env.followBtn.getAttribute('data-desk-follow'), 'on');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'following');
    assert.equal(env.followBtn.classList.contains('active'), true);
    assert.equal(env.timeline.getAttribute('data-follow-scroll'), 'on');
    assert.equal(env.timeline.scrollTop, 700, 'initial snapshot hydration pins timeline to bottom');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);

    // Streaming deltas grow scrollHeight + fire async browser scroll events -> stays pinned!
    env.timeline.scrollHeight = 1300;
    env.liveStream.push(
      sseFrame({ seq: 3, stream_id: 'dstream-follow-1', kind: 'turn_start', turn_id: 't-live', input_id: 'inp-2' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 4, stream_id: 'dstream-follow-1', kind: 'assistant_text_delta', turn_id: 't-live', delta: 'Streaming **line 1**\n' }),
    );
    await flush();
    assert.equal(env.timeline.scrollTop, 1000, 'streaming delta auto-scrolls to new bottom');
    // Simulate async browser scroll arriving after further markdown/code layout growth (1300 -> 1450).
    env.timeline.scrollHeight = 1450;
    env.timeline.dispatch('scroll');
    assert.equal(env.timeline.scrollTop, 1150, 'async scroll after DOM growth stays pinned');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'following');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);

    // Format (Raw/Markdown) and Activity (All/Responses) toggles keep bottom pinned while following.
    env.timeline.scrollHeight = 1600;
    env.formatRawBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 1300, 'Raw toggle keeps pinned to bottom');
    env.timeline.scrollHeight = 1800;
    env.activityAllBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 1500, 'All activity toggle keeps pinned to bottom');
    env.timeline.scrollHeight = 1650;
    env.formatMdBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 1350, 'Markdown toggle keeps pinned to bottom');

    // ResizeObserver viewport resize & mobile tab reveal keep bottom pinned while following.
    env.timeline.scrollHeight = 1900;
    env.MockRO.triggerAll();
    assert.equal(env.timeline.scrollTop, 1600, 'ResizeObserver re-pins to bottom');
    env.mobileInboxTab.dispatch('click');
    env.timeline.clientHeight = 0;
    env.timeline.scrollHeight = 0;
    env.timeline.dispatch('scroll');
    env.timeline.clientHeight = 300;
    env.timeline.scrollHeight = 2000;
    env.mobileDeskTab.dispatch('click');
    assert.equal(env.timeline.scrollTop, 1700, 'switching back to Desk tab re-pins to bottom');

    // Intentional user scroll-up pauses live-pinning cleanly and shows Jump to latest.
    env.timeline.scrollTop = 240;
    env.timeline.dispatch('scroll');
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'true', 'Follow preference stays ON while paused');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'paused');
    assert.equal(env.followBtn.classList.contains('paused'), true);
    assert.equal(env.jumpBtn.classList.contains('hidden'), false, 'Jump to latest visible when scrolled up');
    assert.equal(env.localStorage.getItem('qm_desk_follow_scroll_v1'), null, 'scrolling up does not persist Follow OFF');

    // Incoming streaming deltas & new messages preserve paused scroll position.
    env.timeline.scrollHeight = 2300;
    env.liveStream.push(
      sseFrame({ seq: 5, stream_id: 'dstream-follow-1', kind: 'assistant_text_delta', turn_id: 't-live', delta: 'Streaming line 2\n' }),
    );
    await flush();
    assert.equal(env.timeline.scrollTop, 240, 'paused scroll position preserved during streaming delta');
    assert.equal(env.jumpBtn.classList.contains('hidden'), false);

    // Resume path 1: clicking Jump to latest jumps to bottom and resumes live following.
    env.jumpBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 2000, 'Jump to latest scrolls to current bottom');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'following');
    env.timeline.scrollHeight = 2450;
    env.liveStream.push(
      sseFrame({ seq: 6, stream_id: 'dstream-follow-1', kind: 'assistant_text_delta', turn_id: 't-live', delta: 'Streaming line 3\n' }),
    );
    await flush();
    assert.equal(env.timeline.scrollTop, 2150, 'auto-follow resumed after Jump to latest');

    // Resume path 2: scroll up again, then click Follow while paused -> jumps & resumes.
    env.timeline.scrollTop = 300;
    env.timeline.dispatch('scroll');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'paused');
    env.followBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 2150, 'clicking Follow while paused jumps to latest');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'following');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);

    // Resume path 3: scroll up again, then send a new message -> jumps & resumes following.
    env.timeline.scrollTop = 320;
    env.timeline.dispatch('scroll');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'paused');
    env.timeline.scrollHeight = 2600;
    env.input.value = 'Follow-up question';
    env.input.dispatch('input');
    env.form.dispatch('submit');
    await flush();
    assert.equal(env.timeline.scrollTop, 2300, 'sending a message resumes following and scrolls to latest');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'following');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);

    assertZeroUnsafeDom(env.panel);
  } finally {
    env.close();
  }
});

test('Follow OFF suppresses auto-scroll even at bottom, Jump to latest jumps once on demand, and re-enabling Follow scrolls & resumes', async () => {
  const env = await bootDesk({
    initialScrollHeight: 1000,
    initialClientHeight: 300,
  });
  try {
    // Start pinned at the exact bottom (700) with unsent draft preserved.
    assert.equal(env.timeline.scrollTop, 700);
    env.input.value = 'draft stays untouched';
    env.input.dispatch('input');

    // Click Follow to disable auto-follow.
    env.followBtn.dispatch('click');
    assert.equal(env.localStorage.getItem('qm_desk_follow_scroll_v1'), 'off');
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'false');
    assert.equal(env.followBtn.getAttribute('data-desk-follow'), 'off');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'off');
    assert.equal(env.followBtn.classList.contains('active'), false);
    assert.equal(env.followBtn.classList.contains('paused'), false);
    assert.equal(env.timeline.getAttribute('data-follow-scroll'), 'off');
    assert.equal(env.timeline.scrollTop, 700);
    assert.equal(env.jumpBtn.classList.contains('hidden'), true, 'already at bottom when Follow toggled OFF');

    // Streaming delta grows scrollHeight while we were AT the bottom -> MUST NOT auto-scroll!
    env.timeline.scrollHeight = 1350; // maxScroll = 1050
    env.liveStream.push(
      sseFrame({ seq: 3, stream_id: 'dstream-follow-1', kind: 'turn_start', turn_id: 't-off', input_id: 'inp-off' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 4, stream_id: 'dstream-follow-1', kind: 'assistant_text_delta', turn_id: 't-off', delta: 'Delta while Follow OFF' }),
    );
    await flush();
    assert.equal(env.timeline.scrollTop, 700, 'Follow OFF must NOT auto-scroll on streaming delta even from bottom');
    assert.equal(env.jumpBtn.classList.contains('hidden'), false, 'Jump to latest appears when new content arrives below in Follow OFF');

    // New user + assistant message -> still MUST NOT auto-scroll.
    env.timeline.scrollHeight = 1500;
    env.liveStream.push(
      sseFrame({ seq: 5, stream_id: 'dstream-follow-1', kind: 'input_admitted', input_id: 'inp-new', text: 'Another message', input_state: 'completed' }),
    );
    await flush();
    assert.equal(env.timeline.scrollTop, 700, 'Follow OFF must NOT auto-scroll on new messages');

    // Snapshot refresh (Sync) -> still MUST NOT auto-scroll.
    env.setSnapshot({
      stream_id: 'dstream-follow-1',
      base_seq: 0,
      last_seq: 5,
      cursor: 'dstream-follow-1:5',
      status: {
        alive: true,
        phase: 'idle',
        busy: false,
        stream_id: 'dstream-follow-1',
        session_id: 'ses-follow-1',
      },
      events: [
        { seq: 1, stream_id: 'dstream-follow-1', kind: 'input_admitted', input_id: 'inp-1', text: 'Check status', input_state: 'completed' },
        { seq: 2, stream_id: 'dstream-follow-1', kind: 'assistant_message', turn_id: 't-1', text: 'Everything is **healthy**.' },
        { seq: 4, stream_id: 'dstream-follow-1', kind: 'assistant_message', turn_id: 't-off', text: 'Delta while Follow OFF' },
        { seq: 5, stream_id: 'dstream-follow-1', kind: 'input_admitted', input_id: 'inp-new', text: 'Another message', input_state: 'completed' },
      ],
      inputs: [],
      uncertain_inputs: [],
      handoff_refs: [],
    });
    env.timeline.scrollHeight = 1600;
    env.reconnectBtn.dispatch('click');
    await flush();
    assert.equal(env.timeline.scrollTop, 700, 'Follow OFF must NOT auto-scroll on snapshot refresh');

    // Format (Raw/Markdown) and Activity (All/Responses) toggles even when AT bottom MUST NOT auto-scroll!
    // First click Jump to latest once on demand: lands at bottom (1300) without re-enabling Follow!
    env.jumpBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 1300, 'Jump to latest jumps once on demand when Follow is OFF');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'false', 'Jump to latest must NOT re-enable Follow');
    assert.equal(env.followBtn.getAttribute('data-desk-follow'), 'off');
    assert.equal(env.localStorage.getItem('qm_desk_follow_scroll_v1'), 'off');

    // Now we are AT the exact bottom (1300) with Follow OFF:
    // Toggling Markdown -> Raw or Responses -> All when content grows MUST NOT auto-scroll!
    env.timeline.scrollHeight = 1800; // maxScroll = 1500
    env.formatRawBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 1300, 'Follow OFF must NOT auto-scroll on format toggle even when at bottom');
    assert.equal(env.jumpBtn.classList.contains('hidden'), false);

    env.timeline.scrollHeight = 2000; // maxScroll = 1700
    env.activityAllBtn.dispatch('click');
    assert.equal(env.timeline.scrollTop, 1300, 'Follow OFF must NOT auto-scroll on activity toggle');

    // ResizeObserver & window resize MUST NOT auto-scroll when Follow OFF.
    env.timeline.scrollHeight = 2150;
    env.MockRO.triggerAll();
    env.win.dispatch('resize');
    assert.equal(env.timeline.scrollTop, 1300, 'Follow OFF must NOT auto-scroll on resize');

    // Sending a message while Follow OFF must NOT re-enable Follow or auto-scroll.
    env.timeline.scrollHeight = 2300; // maxScroll = 2000
    env.form.dispatch('submit');
    await flush();
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'false', 'sending while Follow OFF must not re-enable Follow');
    assert.equal(env.timeline.scrollTop, 1300, 'sending while Follow OFF must not auto-scroll');
    assert.equal(env.jumpBtn.classList.contains('hidden'), false);

    // Toggling Follow back ON immediately scrolls to bottom, persists 'on', and resumes live following!
    env.followBtn.dispatch('click');
    assert.equal(env.localStorage.getItem('qm_desk_follow_scroll_v1'), 'on');
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'true');
    assert.equal(env.followBtn.getAttribute('data-desk-follow'), 'on');
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'following');
    assert.equal(env.followBtn.classList.contains('active'), true);
    assert.equal(env.timeline.scrollTop, 2000, 'toggling Follow back ON immediately jumps to bottom');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);

    // Subsequent streaming delta now auto-follows again!
    env.timeline.scrollHeight = 2500; // maxScroll = 2200
    env.liveStream.push(
      sseFrame({ seq: 6, stream_id: 'dstream-follow-1', kind: 'turn_start', turn_id: 't-resumed', input_id: 'inp-res' }),
    );
    env.liveStream.push(
      sseFrame({ seq: 7, stream_id: 'dstream-follow-1', kind: 'assistant_text_delta', turn_id: 't-resumed', delta: 'Following again!' }),
    );
    await flush();
    assert.equal(env.timeline.scrollTop, 2200, 'live following resumed after toggling Follow back ON');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);

    // Expanding a thinking <details> block while Follow ON keeps bottom pinned; while Follow OFF does not scroll.
    env.liveStream.push(
      sseFrame({ seq: 8, stream_id: 'dstream-follow-1', kind: 'assistant_thinking_delta', turn_id: 't-resumed', delta: 'checking details' }),
    );
    await flush();
    const thinkingEls = findByTag(env.timeline, 'details');
    assert.equal(thinkingEls.length, 1);
    env.timeline.scrollHeight = 2650; // maxScroll = 2350
    thinkingEls[0].open = true;
    thinkingEls[0].dispatch('toggle');
    assert.equal(env.timeline.scrollTop, 2350, 'expanding thinking block while Follow ON keeps bottom in view');

    // Vim NORMAL mode Ctrl-U pauses Follow ON; Ctrl-D back to bottom resumes Follow ON.
    const vimBtn = env.doc.getElementById('desk-keybind-vim-btn');
    vimBtn.dispatch('click');
    env.input.dispatch('keydown', { key: 'Escape' });
    env.input.dispatch('keydown', { key: 'u', ctrlKey: true });
    assert.equal(env.timeline.scrollTop, 2200);
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'paused');
    assert.equal(env.jumpBtn.classList.contains('hidden'), false);
    env.input.dispatch('keydown', { key: 'd', ctrlKey: true });
    assert.equal(env.timeline.scrollTop, 2350);
    assert.equal(env.followBtn.getAttribute('data-desk-follow-state'), 'following');
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);

    // Vim NORMAL mode Ctrl-D to bottom while Follow OFF hides Jump to latest without re-enabling Follow.
    env.followBtn.dispatch('click');
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'false');
    env.input.dispatch('keydown', { key: 'u', ctrlKey: true });
    assert.equal(env.jumpBtn.classList.contains('hidden'), false);
    env.input.dispatch('keydown', { key: 'd', ctrlKey: true });
    assert.equal(env.timeline.scrollTop, 2350);
    assert.equal(env.jumpBtn.classList.contains('hidden'), true);
    assert.equal(env.followBtn.getAttribute('aria-pressed'), 'false', 'Vim Ctrl-D to bottom while Follow OFF must not re-enable Follow');
  } finally {
    env.close();
  }
});

test('boot respects persisted Follow OFF and handles unavailable storage gracefully', async () => {
  const persistedOff = await bootDesk({
    localStorage: new MockStorage({ qm_desk_follow_scroll_v1: 'off' }),
    initialScrollHeight: 1200,
    initialClientHeight: 300,
  });
  try {
    assert.equal(persistedOff.followBtn.getAttribute('aria-pressed'), 'false');
    assert.equal(persistedOff.followBtn.getAttribute('data-desk-follow'), 'off');
    assert.equal(persistedOff.followBtn.getAttribute('data-desk-follow-state'), 'off');
    assert.equal(persistedOff.timeline.getAttribute('data-follow-scroll'), 'off');
    assert.equal(persistedOff.timeline.scrollTop, 0, 'persisted Follow OFF must NOT auto-scroll on initial snapshot load');
    assert.equal(persistedOff.jumpBtn.classList.contains('hidden'), false, 'Jump to latest shown when loaded at top with overflow');
  } finally {
    persistedOff.close();
  }

  const throwingStorage = {
    getItem() {
      throw new Error('blocked');
    },
    setItem() {
      throw new Error('blocked');
    },
    removeItem() {
      throw new Error('blocked');
    },
  };
  const fallback = await bootDesk({
    localStorage: throwingStorage,
    initialScrollHeight: 1000,
    initialClientHeight: 300,
  });
  try {
    assert.equal(fallback.followBtn.getAttribute('aria-pressed'), 'true', 'unavailable storage defaults to Follow ON');
    assert.equal(fallback.timeline.scrollTop, 700);
    fallback.followBtn.dispatch('click');
    assert.equal(fallback.followBtn.getAttribute('aria-pressed'), 'false', 'in-memory toggle works when storage throws');
    fallback.followBtn.dispatch('click');
    assert.equal(fallback.followBtn.getAttribute('aria-pressed'), 'true');
  } finally {
    fallback.close();
  }
});

test('desk.js contains zero unsafe DOM sinks or external URLs', () => {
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
    assert.equal(deskSource.includes(banned), false, `desk.js must not contain ${banned}`);
  }
});
