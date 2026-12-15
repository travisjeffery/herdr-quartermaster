import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const attachmentsSource = fs.readFileSync(path.join(__dirname, 'desk_attachments.js'), 'utf8');
const markdownSource = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');
const deskSource = fs.readFileSync(path.join(__dirname, 'desk.js'), 'utf8');

const loadAttachmentsModule = () => {
  const prevWindow = globalThis.window;
  const host = {};
  globalThis.window = host;
  try {
    vm.runInThisContext(attachmentsSource, { filename: 'desk_attachments.js' });
    return host.qmDeskAttachments;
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
    this.files = [];
    this.selectionStart = 0;
    this.selectionEnd = 0;
    this.disabled = false;
    this.checked = false;
    this.scrollTop = 0;
    this.scrollHeight = 1000;
    this.clientHeight = 300;
    this.clickCalls = 0;
  }
  get className() {
    return this._className;
  }
  set className(val) {
    this._className = String(val || '');
    this.classList.set = new Set(this._className.split(/\s+/).filter(Boolean));
  }
  get textContent() {
    if (this.children.length === 0) return this._text;
    return this.children.map((c) => c.textContent).join('');
  }
  set textContent(v) {
    this._text = String(v ?? '');
    this.children = [];
  }
  get childNodes() {
    return this.children;
  }
  get firstChild() {
    return this.children[0] || null;
  }
  appendChild(child) {
    if (child.parentNode && child.parentNode !== this) {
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
  insertBefore(child, ref) {
    const idx = this.children.indexOf(ref);
    child.parentNode = this;
    if (idx < 0) this.children.push(child);
    else this.children.splice(idx, 0, child);
    return child;
  }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k === 'id') this.id = String(v);
    if (k === 'class') this.className = String(v);
  }
  getAttribute(k) {
    return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
  }
  addEventListener(type, fn) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(fn);
  }
  dispatchEvent(ev) {
    ev.target = ev.target || this;
    for (const fn of this.listeners[ev.type] || []) {
      fn(ev);
    }
  }
  click() {
    this.clickCalls += 1;
    this.dispatchEvent({ type: 'click', preventDefault() {} });
  }
  focus() {}
  setSelectionRange(a, b) {
    this.selectionStart = a;
    this.selectionEnd = b;
  }
  querySelectorAll() {
    return [];
  }
}

class MockDocument {
  constructor() {
    this.byId = Object.create(null);
    this.listeners = Object.create(null);
    this.visibilityState = 'visible';
    this.activeElement = null;
    this.body = new MockEl('body');
  }
  register(el) {
    if (el.id) this.byId[el.id] = el;
    return el;
  }
  getElementById(id) {
    return this.byId[id] || null;
  }
  createElement(tag) {
    return new MockEl(tag);
  }
  createTextNode(text) {
    const n = { nodeType: 3, textContent: String(text ?? ''), parentNode: null };
    return n;
  }
  querySelectorAll() {
    return [];
  }
  addEventListener(type, fn) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(fn);
  }
}

const findAll = (root, pred, out = []) => {
  if (!root) return out;
  if (pred(root)) out.push(root);
  for (const ch of root.children || []) {
    findAll(ch, pred, out);
  }
  return out;
};

const makeMockFile = (name, type, size = 1024) => ({ name, type, size });

const makeMockURL = () => {
  let seq = 0;
  const live = new Set();
  const revoked = [];
  return {
    live,
    revoked,
    createObjectURL: () => {
      seq += 1;
      const u = `blob:https://desk.ts.net/mock-${seq}`;
      live.add(u);
      return u;
    },
    revokeObjectURL: (u) => {
      live.delete(u);
      revoked.push(u);
    },
  };
};

class MockFormData {
  constructor() {
    this.entries = [];
  }
  append(k, v, filename) {
    this.entries.push({ k, v, filename });
  }
}

const flushMicrotasks = async (n = 8) => {
  for (let i = 0; i < n; i += 1) {
    await new Promise((r) => setImmediate(r));
  }
};

test('desk_attachments.js contains zero unsafe DOM sinks or external URLs', () => {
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
    assert.equal(
      attachmentsSource.includes(banned),
      false,
      `desk_attachments.js must not contain ${banned}`,
    );
  }
});

test('pure helpers validate MIME/size/type, reject SVG/HTML/JS, and guard attachment URLs', () => {
  const api = loadAttachmentsModule();
  assert.equal(api.MAX_IMAGES_PER_MESSAGE, 4);
  assert.equal(api.MAX_IMAGE_BYTES, 5 * 1024 * 1024);

  for (const okFile of [
    makeMockFile('a.png', 'image/png', 100),
    makeMockFile('b.jpg', 'image/jpeg', 200),
    makeMockFile('c.webp', 'image/webp', 300),
    makeMockFile('d.gif', 'image/gif', 400),
    makeMockFile('fallback.png', '', 500),
  ]) {
    const res = api.validateClientImageFile(okFile);
    assert.equal(res.ok, true, `expected valid for ${okFile.name}`);
  }

  for (const badFile of [
    makeMockFile('x.svg', 'image/svg+xml', 100),
    makeMockFile('spoof.svg', 'image/png', 100),
    makeMockFile('page.html', 'text/html', 100),
    makeMockFile('evil.js', 'application/javascript', 100),
    makeMockFile('doc.pdf', 'application/pdf', 100),
    makeMockFile('empty.png', 'image/png', 0),
    makeMockFile('huge.png', 'image/png', 5 * 1024 * 1024 + 1),
  ]) {
    const res = api.validateClientImageFile(badFile);
    assert.equal(res.ok, false, `expected reject for ${badFile.name}`);
  }

  assert.equal(api.attachmentURL('att_0123456789abcdef0123456789abcdef'), '/desk/attachments/att_0123456789abcdef0123456789abcdef');
  assert.equal(api.attachmentURL('../secret'), '');
  assert.equal(api.attachmentURL('short'), '');
  assert.equal(api.attachmentURL('att_0123456789abcdef.svg'), '');
});

test('controller handles paste, drag-drop, file picker, preview chips, revokeObjectURL, and 4-image cap', () => {
  const api = loadAttachmentsModule();
  const doc = new MockDocument();
  const formEl = doc.register(new MockEl('form', 'desk-composer', 'desk-composer'));
  const previewEl = doc.register(new MockEl('div', 'desk-attachments-preview', 'composer-attachments hidden'));
  const attachBtnEl = doc.register(new MockEl('button', 'desk-attach-btn'));
  const fileInputEl = doc.register(new MockEl('input', 'desk-attach-input'));
  const textInputEl = doc.register(new MockEl('textarea', 'desk-input'));
  const mockURL = makeMockURL();
  const notices = [];
  let changes = 0;

  const ctrl = api.createAttachmentsController({
    document: doc,
    URL: mockURL,
    FormData: MockFormData,
    previewEl,
    formEl,
    fileInputEl,
    attachBtnEl,
    textInputEl,
    onChange: () => {
      changes += 1;
    },
    onNotice: (msg, tone) => notices.push({ msg, tone }),
  });

  // 1. Clipboard paste with image in both items and files deduplicates to 1 attachment and prevents default.
  const png1 = makeMockFile('clip.png', 'image/png', 2048);
  let prevented = false;
  textInputEl.dispatchEvent({
    type: 'paste',
    preventDefault: () => {
      prevented = true;
    },
    clipboardData: {
      items: [{ kind: 'file', getAsFile: () => png1 }],
      files: [png1],
      getData: () => '',
    },
  });
  assert.equal(prevented, true);
  assert.equal(ctrl.count(), 1);
  assert.equal(previewEl.classList.contains('hidden'), false);
  assert.equal(mockURL.live.size, 1);

  // Normal plain-text paste is untouched (not prevented, does not add attachments).
  let textPrevented = false;
  textInputEl.dispatchEvent({
    type: 'paste',
    preventDefault: () => {
      textPrevented = true;
    },
    clipboardData: {
      items: [{ kind: 'string', getAsFile: () => null }],
      files: [],
      getData: () => 'hello world',
    },
  });
  assert.equal(textPrevented, false);
  assert.equal(ctrl.count(), 1);

  // 2. Drag-and-drop onto composer highlights drag-over and accepts valid image while rejecting SVG.
  formEl.dispatchEvent({ type: 'dragenter', dataTransfer: { types: ['Files'] }, preventDefault() {} });
  assert.equal(formEl.classList.contains('drag-over'), true);
  formEl.dispatchEvent({
    type: 'drop',
    preventDefault() {},
    dataTransfer: {
      files: [
        makeMockFile('drop.webp', 'image/webp', 4096),
        makeMockFile('bad.svg', 'image/svg+xml', 512),
      ],
    },
  });
  assert.equal(formEl.classList.contains('drag-over'), false);
  assert.equal(ctrl.count(), 2);
  assert.ok(notices.some((n) => n.tone === 'err' && n.msg.includes('SVG')));

  // 3. File picker button clicks hidden input, and file change adds remaining 2 up to cap of 4 (5th rejected).
  attachBtnEl.click();
  assert.equal(fileInputEl.clickCalls, 1);
  fileInputEl.files = [
    makeMockFile('three.jpg', 'image/jpeg', 1500),
    makeMockFile('four.gif', 'image/gif', 1500),
    makeMockFile('five.png', 'image/png', 1500),
  ];
  fileInputEl.dispatchEvent({ type: 'change' });
  assert.equal(ctrl.count(), 4);
  assert.equal(attachBtnEl.disabled, true);
  assert.ok(notices.some((n) => n.msg.includes('Maximum 4')));
  assert.equal(mockURL.live.size, 4);

  // 4. Clicking chip remove button removes item and revokes its object URL cleanly!
  const removeBtns = findAll(previewEl, (n) => n.tagName === 'BUTTON' && n.getAttribute('data-remove-attachment'));
  assert.equal(removeBtns.length, 4);
  removeBtns[1].click();
  assert.equal(ctrl.count(), 3);
  assert.equal(attachBtnEl.disabled, false);
  assert.equal(mockURL.live.size, 3);
  assert.equal(mockURL.revoked.length, 1);

  // 5. Clear revokes all remaining object URLs and hides preview strip.
  ctrl.clear();
  assert.equal(ctrl.count(), 0);
  assert.equal(mockURL.live.size, 0);
  assert.equal(mockURL.revoked.length, 4);
  assert.equal(previewEl.classList.contains('hidden'), true);
  assert.ok(changes >= 4);
});

test('renderTimelineAttachments creates safe clickable thumbnails and skips unsafe IDs', () => {
  const api = loadAttachmentsModule();
  const doc = new MockDocument();
  const node = api.renderTimelineAttachments(doc, [
    {
      id: 'att_0123456789abcdef0123456789abcdef',
      mime_type: 'image/png',
      bytes: 2048,
      width: 640,
      height: 480,
      name: '<img src=x onerror=alert(1)>.png',
    },
    {
      id: '../../etc/passwd',
      mime_type: 'image/png',
      bytes: 100,
      name: 'traversal.png',
    },
    {
      id: 'att_abcdef0123456789abcdef0123456789',
      mime_type: 'image/svg+xml',
      bytes: 100,
      name: 'evil.svg',
    },
  ]);
  assert.ok(node);
  const links = findAll(node, (n) => n.tagName === 'A');
  assert.equal(links.length, 1);
  assert.equal(links[0].getAttribute('href'), '/desk/attachments/att_0123456789abcdef0123456789abcdef');
  assert.equal(links[0].getAttribute('target'), '_blank');
  assert.equal(links[0].getAttribute('rel'), 'noopener noreferrer');
  const imgs = findAll(links[0], (n) => n.tagName === 'IMG');
  assert.equal(imgs.length, 1);
  assert.equal(imgs[0].getAttribute('src'), '/desk/attachments/att_0123456789abcdef0123456789abcdef');
  assert.equal(imgs[0].getAttribute('alt').includes('<'), false);
});

test('desk.js end-to-end integration: image-only send, retry dedupe, and SSE/snapshot thumbnail replay', async () => {
  const doc = new MockDocument();
  const panel = doc.register(new MockEl('div', 'desk-panel'));
  const timeline = doc.register(new MockEl('div', 'desk-timeline'));
  const form = doc.register(new MockEl('form', 'desk-composer'));
  const attachPreview = doc.register(new MockEl('div', 'desk-attachments-preview', 'composer-attachments hidden'));
  const attachInput = doc.register(new MockEl('input', 'desk-attach-input'));
  const attachBtn = doc.register(new MockEl('button', 'desk-attach-btn'));
  const input = doc.register(new MockEl('textarea', 'desk-input'));
  const sendBtn = doc.register(new MockEl('button', 'desk-send-btn'));
  const statusText = doc.register(new MockEl('span', 'desk-composer-status'));
  const draftMeta = doc.register(new MockEl('span', 'desk-draft-meta'));
  doc.register(new MockEl('div', 'desk-banners'));
  doc.register(new MockEl('div', 'desk-handoff-strip'));
  doc.register(new MockEl('span', 'desk-status-tag'));
  doc.register(new MockEl('span', 'desk-session-tag'));
  doc.register(new MockEl('button', 'desk-jump-latest'));
  panel.appendChild(timeline);
  panel.appendChild(form);
  form.appendChild(attachPreview);
  form.appendChild(attachInput);
  form.appendChild(attachBtn);
  form.appendChild(input);
  form.appendChild(sendBtn);
  form.appendChild(statusText);
  form.appendChild(draftMeta);

  const mockURL = makeMockURL();
  const uploadCalls = [];
  const messageCalls = [];
  let failNextMessage = true;

  const snapshotAtt = {
    id: 'att_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
    mime_type: 'image/png',
    bytes: 4096,
    width: 320,
    height: 240,
    name: 'replayed.png',
  };
  const uploadedAtt = {
    id: 'att_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
    mime_type: 'image/png',
    bytes: 2048,
    width: 120,
    height: 90,
    name: 'pasted.png',
  };

  const mockFetch = async (url, init = {}) => {
    if (String(url).startsWith('/desk/snapshot')) {
      return {
        ok: true,
        status: 200,
        headers: { get: () => null },
        text: async () =>
          JSON.stringify({
            ok: true,
            snapshot: {
              v: 1,
              stream_id: 's1',
              base_seq: 1,
              last_seq: 1,
              cursor: 's1:1',
              status: { alive: true, phase: 'idle', busy: false, session_id: 'sess-1' },
              events: [
                {
                  seq: 1,
                  stream_id: 's1',
                  at: '2026-12-15T16:00:00Z',
                  kind: 'input_admitted',
                  input_id: 'in-replay-1',
                  input_state: 'completed',
                  role: 'user',
                  text: 'from snapshot',
                  attachments: [snapshotAtt],
                },
              ],
              inputs: [],
              uncertain_inputs: [{ input_id: 'uncertain-1', text: 'original caption', attachments: [snapshotAtt] }],
            },
          }),
      };
    }
    if (String(url).startsWith('/desk/events')) {
      return {
        ok: true,
        status: 200,
        body: {
          getReader: () => ({
            read: () => new Promise(() => {}),
          }),
        },
      };
    }
    if (url === '/desk/attachments' && init.method === 'POST') {
      uploadCalls.push(init);
      return {
        ok: true,
        status: 201,
        text: async () => JSON.stringify({ ok: true, attachment: uploadedAtt }),
      };
    }
    if (url === '/desk/messages' && init.method === 'POST') {
      const body = JSON.parse(init.body);
      messageCalls.push(body);
      if (failNextMessage) {
        failNextMessage = false;
        throw new Error('transient network drop');
      }
      return {
        ok: true,
        status: 202,
        text: async () =>
          JSON.stringify({
            ok: true,
            input: {
              input_id: body.input_id,
              text: body.text,
              attachments: body.attachment_ids ? [uploadedAtt] : [],
              state: 'admitted',
              admitted_at: '2026-12-15T16:01:00Z',
            },
          }),
      };
    }
    return { ok: true, status: 200, text: async () => '{}' };
  };

  const sandbox = {
    console,
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
    AbortController,
    TextDecoder,
    FormData: MockFormData,
    URL: mockURL,
    fetch: mockFetch,
    document: doc,
    localStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    sessionStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    navigator: {},
    location: { search: '', pathname: '/desk', hash: '' },
    history: { replaceState() {} },
    addEventListener() {},
    matchMedia: () => ({ matches: false, addEventListener() {} }),
  };
  sandbox.window = sandbox;
  sandbox.globalThis = sandbox;

  vm.runInNewContext(markdownSource, sandbox, { filename: 'markdown.js' });
  vm.runInNewContext(attachmentsSource, sandbox, { filename: 'desk_attachments.js' });
  vm.runInNewContext(deskSource, sandbox, { filename: 'desk.js' });
  await flushMicrotasks();

  // 1. Snapshot replay rendered inline thumbnail for replayed attachment!
  const initialLinks = findAll(timeline, (n) => n.tagName === 'A' && n.getAttribute('data-attachment-id') === snapshotAtt.id);
  assert.equal(initialLinks.length, 1);
  assert.equal(initialLinks[0].getAttribute('href'), `/desk/attachments/${snapshotAtt.id}`);

  // 2. Send button starts disabled when composer is empty; pasting an image enables image-only Send!
  assert.equal(sendBtn.disabled, true);
  input.dispatchEvent({
    type: 'paste',
    preventDefault() {},
    clipboardData: {
      items: [{ kind: 'file', getAsFile: () => makeMockFile('pasted.png', 'image/png', 2048) }],
      getData: () => '',
    },
  });
  assert.equal(sendBtn.disabled, false);
  assert.equal(mockURL.live.size, 1);

  // 3. First submit uploads once, fails on /desk/messages network error -> preserves input_id & uploaded attachment!
  form.dispatchEvent({ type: 'submit', preventDefault() {} });
  await flushMicrotasks();
  assert.equal(uploadCalls.length, 1);
  assert.equal(messageCalls.length, 1);
  assert.equal(messageCalls[0].text, '');
  assert.deepEqual(messageCalls[0].attachment_ids, [uploadedAtt.id]);
  assert.equal(mockURL.live.size, 1, 'object URL preserved while retry pending');

  // Recovery of image A must not replace this draft's text or retry ID while B is staged.
  const copyButton = () => findAll(doc.getElementById('desk-banners'),
    (n) => n.tagName === 'BUTTON' && /^Copy .*draft$/.test(n.textContent))[0];
  copyButton().click();
  assert.equal(input.value, '');
  assert.match(statusText.textContent, /remove.*staged images/i);
  assert.equal(sendBtn.textContent, 'Retry send');
  assert.equal(mockURL.live.size, 1);

  // 4. Retry submit does NOT re-upload the image and reuses the EXACT same input_id!
  form.dispatchEvent({ type: 'submit', preventDefault() {} });
  await flushMicrotasks();
  assert.equal(uploadCalls.length, 1, 'retry must reuse cached uploaded attachment id');
  assert.equal(messageCalls.length, 2);
  assert.equal(messageCalls[1].input_id, messageCalls[0].input_id);
  assert.equal(messageCalls[1].text, '');
  assert.deepEqual(messageCalls[1].attachment_ids, [uploadedAtt.id]);
  assert.equal(mockURL.live.size, 0, 'object URL revoked cleanly after send');
  assert.equal(sendBtn.disabled, true);

  // 5. Submitted image-only message renders thumbnail in timeline!
  const sentLinks = findAll(timeline, (n) => n.tagName === 'A' && n.getAttribute('data-attachment-id') === uploadedAtt.id);
  assert.equal(sentLinks.length, 1);
  assert.equal(sentLinks[0].getAttribute('target'), '_blank');
  assert.equal(sentLinks[0].getAttribute('rel'), 'noopener noreferrer');

  // Once B is gone, only the clearly labeled text is copied; nothing is auto-sent.
  assert.equal(copyButton().textContent, 'Copy text to draft');
  copyButton().click();
  assert.equal(input.value, 'original caption');
  assert.match(statusText.textContent, /reattach/i);
  assert.equal(messageCalls.length, 2);
  form.dispatchEvent({ type: 'submit', preventDefault() {} });
  await flushMicrotasks();
  assert.equal(messageCalls.length, 3);
  assert.equal(messageCalls[2].text, 'original caption');
  assert.equal(messageCalls[2].attachment_ids, undefined);
  assert.notEqual(messageCalls[2].input_id, 'uncertain-1');
  assert.notEqual(messageCalls[2].input_id, messageCalls[1].input_id);
});

test('in-flight upload locks chip remove/add/paste/drop, snapshots batch without skipping, and clearSubmitted clears only submitted batch', async () => {
  const api = loadAttachmentsModule();
  const doc = new MockDocument();
  const formEl = doc.register(new MockEl('form', 'desk-composer', 'desk-composer'));
  const previewEl = doc.register(new MockEl('div', 'desk-attachments-preview', 'composer-attachments hidden'));
  const attachBtnEl = doc.register(new MockEl('button', 'desk-attach-btn'));
  const fileInputEl = doc.register(new MockEl('input', 'desk-attach-input'));
  const textInputEl = doc.register(new MockEl('textarea', 'desk-input'));
  const mockURL = makeMockURL();
  const notices = [];
  const deferred = [];
  const uploadedNames = [];

  const ctrl = api.createAttachmentsController({
    document: doc,
    URL: mockURL,
    FormData: MockFormData,
    previewEl,
    formEl,
    fileInputEl,
    attachBtnEl,
    textInputEl,
    fetch: (_url, init) => {
      const fname = init.body?.entries?.[0]?.filename || 'img.png';
      uploadedNames.push(fname);
      return new Promise((resolve) => {
        deferred.push({ resolve, fname });
      });
    },
    onNotice: (msg, tone) => notices.push({ msg, tone }),
  });

  ctrl.addFiles([
    makeMockFile('first.png', 'image/png', 1000),
    makeMockFile('second.png', 'image/png', 2000),
  ]);
  assert.equal(ctrl.count(), 2);
  const [firstItem, secondItem] = ctrl.getPending();

  // Start uploadPending() and pause on first image upload.
  const uploadPromise = ctrl.uploadPending();
  await flushMicrotasks(2);
  assert.equal(deferred.length, 1);
  assert.equal(ctrl.isLocked(), true);
  assert.equal(attachBtnEl.disabled, true);
  assert.equal(fileInputEl.disabled, true);

  // Every rendered chip remove button MUST be disabled while uploading.
  const removeBtns = findAll(previewEl, (n) => n.tagName === 'BUTTON' && n.getAttribute('data-remove-attachment'));
  assert.equal(removeBtns.length, 2);
  assert.equal(removeBtns[0].disabled, true);
  assert.equal(removeBtns[1].disabled, true);

  // Attempting to remove chip #1, addFiles, paste, or drop while uploading must be refused without mutating pending.
  removeBtns[0].click();
  assert.equal(ctrl.remove(firstItem.localId), false);
  assert.deepEqual(ctrl.addFiles([makeMockFile('third.png', 'image/png', 1500)]), { added: 0, rejected: [] });
  let pastePrevented = false;
  textInputEl.dispatchEvent({
    type: 'paste',
    preventDefault: () => {
      pastePrevented = true;
    },
    clipboardData: {
      items: [{ kind: 'file', getAsFile: () => makeMockFile('pasted3.png', 'image/png', 1200) }],
      getData: () => '',
    },
  });
  assert.equal(pastePrevented, true);
  let dropPrevented = false;
  formEl.dispatchEvent({
    type: 'drop',
    preventDefault: () => {
      dropPrevented = true;
    },
    dataTransfer: {
      files: [makeMockFile('dropped3.png', 'image/png', 1200)],
    },
  });
  assert.equal(dropPrevented, true);
  assert.equal(ctrl.count(), 2, 'pending batch must remain unchanged while upload is in flight');
  assert.ok(notices.some((n) => n.tone === 'warn' && n.msg.includes('Wait for the current send')));

  // Re-entrant uploadPending while already uploading is rejected.
  const reentrant = await ctrl.uploadPending();
  assert.equal(reentrant.ok, false);

  // Complete first upload, verify second upload proceeds (never skipped!), then complete second upload.
  deferred[0].resolve({
    ok: true,
    status: 201,
    text: async () =>
      JSON.stringify({
        ok: true,
        attachment: { id: 'att_11111111111111111111111111111111', mime_type: 'image/png', bytes: 1000, name: 'first.png' },
      }),
  });
  await flushMicrotasks(2);
  assert.equal(deferred.length, 2);
  deferred[1].resolve({
    ok: true,
    status: 201,
    text: async () =>
      JSON.stringify({
        ok: true,
        attachment: { id: 'att_22222222222222222222222222222222', mime_type: 'image/png', bytes: 2000, name: 'second.png' },
      }),
  });

  const upRes = await uploadPromise;
  assert.equal(upRes.ok, true);
  assert.deepEqual(uploadedNames, ['first.png', 'second.png']);
  assert.deepEqual(upRes.ids, [
    'att_11111111111111111111111111111111',
    'att_22222222222222222222222222222222',
  ]);
  assert.deepEqual(upRes.localIds, [firstItem.localId, secondItem.localId]);
  assert.equal(ctrl.isLocked(), false);
  assert.equal(removeBtns[0].disabled, false);
  assert.equal(removeBtns[1].disabled, false);

  // clearSubmitted removes only the named localIds and revokes only their object URLs.
  const dropped = ctrl.clearSubmitted([firstItem.localId]);
  assert.equal(dropped, 1);
  assert.equal(ctrl.count(), 1);
  assert.equal(ctrl.getPending()[0].localId, secondItem.localId);
  assert.equal(mockURL.live.size, 1);
  assert.equal(mockURL.revoked.length, 1);
});

test('desk.js reload after failed text+image send does not enter false Retry ready or reuse attachment input_id, while text-only retry persists', async () => {
  const storageMap = new Map();
  const sharedLocalStorage = {
    getItem: (k) => (storageMap.has(k) ? storageMap.get(k) : null),
    setItem: (k, v) => storageMap.set(k, String(v)),
    removeItem: (k) => storageMap.delete(k),
  };

  const bootDeskInstance = async ({ failMessage = false, pauseMessage = false } = {}) => {
    const doc = new MockDocument();
    const panel = doc.register(new MockEl('div', 'desk-panel'));
    const timeline = doc.register(new MockEl('div', 'desk-timeline'));
    const form = doc.register(new MockEl('form', 'desk-composer', 'desk-composer'));
    const preview = doc.register(new MockEl('div', 'desk-attachments-preview', 'composer-attachments hidden'));
    const attachInput = doc.register(new MockEl('input', 'desk-attach-input'));
    const attachBtn = doc.register(new MockEl('button', 'desk-attach-btn'));
    const input = doc.register(new MockEl('textarea', 'desk-input'));
    const sendBtn = doc.register(new MockEl('button', 'desk-send-btn'));
    const statusText = doc.register(new MockEl('span', 'desk-composer-status'));
    const draftMeta = doc.register(new MockEl('span', 'desk-draft-meta'));
    const statusTag = doc.register(new MockEl('span', 'desk-status-tag'));
    doc.register(new MockEl('div', 'desk-banners'));
    doc.register(new MockEl('button', 'desk-jump-latest'));
    panel.appendChild(timeline);
    panel.appendChild(form);
    form.appendChild(preview);
    form.appendChild(attachInput);
    form.appendChild(attachBtn);
    form.appendChild(input);
    form.appendChild(sendBtn);
    form.appendChild(statusText);
    form.appendChild(draftMeta);
    const mockURL = makeMockURL();

    const messageCalls = [];
    let pendingMsgResolve = null;
    const uploadedAtt = {
      id: 'att_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
      mime_type: 'image/png',
      bytes: 1024,
      width: 32,
      height: 32,
      name: 'bug.png',
    };

    const mockFetch = async (url, init = {}) => {
      if (String(url).startsWith('/desk/snapshot')) {
        return {
          ok: true,
          status: 200,
          headers: { get: () => null },
          text: async () =>
            JSON.stringify({
              ok: true,
              snapshot: {
                v: 1,
                stream_id: 'dstream-reload',
                base_seq: 1,
                last_seq: 0,
                cursor: 'dstream-reload:0',
                status: { alive: true, phase: 'idle', busy: false, session_id: 'sess-reload' },
                events: [],
                inputs: [],
              },
            }),
        };
      }
      if (String(url).startsWith('/desk/events')) {
        return {
          ok: true,
          status: 200,
          body: { getReader: () => ({ read: () => new Promise(() => {}) }) },
        };
      }
      if (url === '/desk/attachments' && init.method === 'POST') {
        return {
          ok: true,
          status: 201,
          text: async () => JSON.stringify({ ok: true, attachment: uploadedAtt }),
        };
      }
      if (url === '/desk/messages' && init.method === 'POST') {
        const body = JSON.parse(init.body);
        messageCalls.push(body);
        if (pauseMessage) {
          return new Promise((resolve) => {
            pendingMsgResolve = () =>
              resolve({
                ok: true,
                status: 202,
                text: async () =>
                  JSON.stringify({
                    ok: true,
                    input: { input_id: body.input_id, text: body.text, attachments: body.attachment_ids ? [uploadedAtt] : [], state: 'admitted' },
                  }),
              });
          });
        }
        if (failMessage) {
          return {
            ok: false,
            status: 503,
            text: async () => JSON.stringify({ ok: false, error: 'offline' }),
          };
        }
        return {
          ok: true,
          status: 202,
          text: async () =>
            JSON.stringify({
              ok: true,
              input: {
                input_id: body.input_id,
                text: body.text,
                attachments: body.attachment_ids ? [uploadedAtt] : [],
                state: 'admitted',
              },
            }),
        };
      }
      return { ok: true, status: 200, text: async () => '{}' };
    };

    const sandbox = {
      console,
      setTimeout,
      clearTimeout,
      setInterval,
      clearInterval,
      AbortController,
      TextDecoder,
      FormData: MockFormData,
      URL: mockURL,
      fetch: mockFetch,
      document: doc,
      localStorage: sharedLocalStorage,
      sessionStorage: { getItem: () => null, setItem() {}, removeItem() {} },
      navigator: {},
      location: { search: '', pathname: '/desk', hash: '' },
      history: { replaceState() {} },
      addEventListener() {},
      matchMedia: () => ({ matches: false, addEventListener() {} }),
    };
    sandbox.window = sandbox;
    sandbox.globalThis = sandbox;

    vm.runInNewContext(markdownSource, sandbox, { filename: 'markdown.js' });
    vm.runInNewContext(attachmentsSource, sandbox, { filename: 'desk_attachments.js' });
    vm.runInNewContext(deskSource, sandbox, { filename: 'desk.js' });
    await flushMicrotasks();

    return {
      form,
      preview,
      attachBtn,
      input,
      sendBtn,
      statusText,
      draftMeta,
      statusTag,
      messageCalls,
      resolvePausedMsg: () => pendingMsgResolve?.(),
    };
  };

  // 1. Failed text+image send persists pendingSig (with attachment signature) in localStorage.
  const first = await bootDeskInstance({ failMessage: true });
  first.input.value = 'check this screenshot';
  first.input.dispatchEvent({ type: 'input' });
  first.input.dispatchEvent({
    type: 'paste',
    preventDefault() {},
    clipboardData: {
      items: [{ kind: 'file', getAsFile: () => makeMockFile('bug.png', 'image/png', 1024) }],
      getData: () => '',
    },
  });
  first.form.dispatchEvent({ type: 'submit', preventDefault() {} });
  await flushMicrotasks();

  assert.equal(first.messageCalls.length, 1);
  const failedAttInputId = first.messageCalls[0].input_id;
  assert.deepEqual(first.messageCalls[0].attachment_ids, ['att_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa']);
  const savedAfterFail = JSON.parse(sharedLocalStorage.getItem('qm_desk_draft_v1'));
  assert.equal(savedAfterFail.pendingInputId, failedAttInputId);
  assert.ok(savedAfterFail.pendingSig.includes('\u0000'), 'pendingSig must persist attachment signature in localStorage');

  // 2. Reloading /desk loses in-memory images; UI must NOT enter Retry ready or reuse failedAttInputId!
  const reloaded = await bootDeskInstance({ failMessage: false });
  assert.equal(reloaded.input.value, 'check this screenshot');
  assert.equal(reloaded.draftMeta.textContent, 'Draft saved locally');
  assert.equal(reloaded.sendBtn.textContent, 'Send');

  // Sending restored text-only draft allocates a brand-new input_id (no 409 conflict / no silent attachment drop under old ID).
  reloaded.form.dispatchEvent({ type: 'submit', preventDefault() {} });
  await flushMicrotasks();
  assert.equal(reloaded.messageCalls.length, 1);
  assert.notEqual(reloaded.messageCalls[0].input_id, failedAttInputId);
  assert.equal(reloaded.messageCalls[0].attachment_ids, undefined);

  // 3. Reloading after a failed TEXT-ONLY send STILL restores Retry ready & reuses input_id, and editing clears pendingSig.
  const textFail = await bootDeskInstance({ failMessage: true });
  textFail.input.value = 'plain text prompt';
  textFail.input.dispatchEvent({ type: 'input' });
  textFail.form.dispatchEvent({ type: 'submit', preventDefault() {} });
  await flushMicrotasks();
  const failedTextId = textFail.messageCalls[0].input_id;

  const textReloaded = await bootDeskInstance({ failMessage: false });
  assert.ok(textReloaded.draftMeta.textContent.startsWith('Retry ready'));
  assert.equal(textReloaded.sendBtn.textContent, 'Retry send');

  // Editing the text clears pendingInputId, pendingText, AND pendingSig in localStorage.
  textReloaded.input.value = 'plain text prompt edited';
  textReloaded.input.dispatchEvent({ type: 'input' });
  const savedAfterEdit = JSON.parse(sharedLocalStorage.getItem('qm_desk_draft_v1'));
  assert.equal(savedAfterEdit.pendingInputId, '');
  assert.equal(savedAfterEdit.pendingText, '');
  assert.equal(savedAfterEdit.pendingSig, '');
  assert.equal(textReloaded.sendBtn.textContent, 'Send');

  // 4. While /desk/messages POST is in flight, chip remove buttons stay disabled & paste is refused until response settles.
  const inflight = await bootDeskInstance({ pauseMessage: true });
  inflight.input.value = '';
  inflight.input.dispatchEvent({ type: 'input' });
  inflight.input.dispatchEvent({
    type: 'paste',
    preventDefault() {},
    clipboardData: {
      items: [{ kind: 'file', getAsFile: () => makeMockFile('bug.png', 'image/png', 1024) }],
      getData: () => '',
    },
  });
  inflight.form.dispatchEvent({ type: 'submit', preventDefault() {} });
  await flushMicrotasks();

  const inflightRemoveBtns = findAll(inflight.preview, (n) => n.tagName === 'BUTTON' && n.getAttribute('data-remove-attachment'));
  assert.equal(inflightRemoveBtns.length, 1);
  assert.equal(inflightRemoveBtns[0].disabled, true);
  assert.equal(inflight.attachBtn.disabled, true);
  inflight.input.dispatchEvent({
    type: 'paste',
    preventDefault() {},
    clipboardData: {
      items: [{ kind: 'file', getAsFile: () => makeMockFile('extra.png', 'image/png', 512) }],
      getData: () => '',
    },
  });
  assert.equal(findAll(inflight.preview, (n) => n.tagName === 'BUTTON' && n.getAttribute('data-remove-attachment')).length, 1);

  inflight.resolvePausedMsg();
  await flushMicrotasks();
  assert.equal(inflight.preview.classList.contains('hidden'), true);
  assert.equal(inflight.attachBtn.disabled, false);
});
