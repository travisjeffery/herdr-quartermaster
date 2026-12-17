(() => {
  if (typeof window === 'undefined' || typeof document === 'undefined') return;

  // Desk chat inside HQ. The desk agent is the operator's delegate, so the
  // conversation shows what was asked and what it answered; tool calls and
  // thinking collapse into one live "working" line. Task IDs link to tasks.
  // Protocol: /desk/snapshot for the tail, then SSE /desk/events from its
  // cursor; events are deduplicated by seq, and assistant_message text
  // replaces the streamed deltas of the same turn.

  const DRAFT_KEY = 'qm_hq_chat_draft_v1';
  const NUDGE_DRAFT = 'check worker status and nudge if idle or stalled.';
  const CLIENT_KEY = 'qm_hq_client_v1';
  const text = (v) => (typeof v === 'string' ? v : v == null ? '' : String(v));
  const storage = {
    get(k) { try { return window.localStorage?.getItem(k) ?? null; } catch { return null; } },
    set(k, v) { try { if (v) window.localStorage?.setItem(k, v); else window.localStorage?.removeItem(k); } catch { /* convenience only */ } },
  };
  const randomHex = (n) => {
    const a = new Uint8Array(n);
    try { window.crypto.getRandomValues(a); } catch { for (let i = 0; i < n; i++) a[i] = Math.floor(Math.random() * 256); }
    return Array.from(a, (b) => b.toString(16).padStart(2, '0')).join('');
  };
  const newInputID = () => `web-${Date.now().toString(36)}-${randomHex(6)}`;
  const TOOL_LINE = /^\s*\[tool call: [^\]]*\]\s*$/;
  // Drop the daemon's "[tool call: …]" lines outside code fences.
  const stripToolLines = (s) => {
    let fence = false;
    return text(s).split('\n').filter((line) => {
      if (/^\s*(```|~~~)/.test(line)) fence = !fence;
      return fence || !TOOL_LINE.test(line);
    }).join('\n').replace(/\n{3,}/g, '\n\n').trim();
  };

  // ---- pure event model (exported for tests) ----

  const createModel = () => ({ streamID: '', lastSeq: 0, entries: [], byKey: new Map(), status: { alive: false, busy: false, phase: '' } });

  const entryFor = (m, key, make) => {
    let e = m.byKey.get(key);
    if (!e) { e = make(); m.byKey.set(key, e); m.entries.push(e); }
    return e;
  };

  // Returns false when the event belongs to another stream (reload needed).
  const applyEvent = (m, ev) => {
    if (!ev || typeof ev !== 'object') return true;
    const seq = Number(ev.seq) || 0;
    if (m.streamID && ev.stream_id && ev.stream_id !== m.streamID) return false;
    if (seq && seq <= m.lastSeq) return true;
    if (ev.stream_id) m.streamID = ev.stream_id;
    if (seq) m.lastSeq = seq;
    const kind = text(ev.kind);
    if (kind === 'input_admitted') {
      const e = entryFor(m, `in:${ev.input_id}`, () => ({ role: 'user', inputID: text(ev.input_id), seq, at: ev.at }));
      e.text = text(ev.text);
      e.attachments = Array.isArray(ev.attachments) ? ev.attachments.map((a) => text(a?.id ?? a)).filter(Boolean) : [];
      e.state = 'admitted';
      e.pending = false;
    } else if (kind === 'input_state') {
      const e = m.byKey.get(`in:${ev.input_id}`);
      if (e) { e.state = text(ev.input_state); e.notice = text(ev.notice || ev.reason); }
      if (ev.input_state === 'uncertain' || ev.input_state === 'rejected') {
        for (const t of m.entries) if (t.role === 'desk' && t.inputID === ev.input_id) { t.streaming = false; t.tool = ''; }
      }
    } else if (kind === 'turn_start') {
      const e = entryFor(m, `turn:${ev.turn_id}`, () => ({ role: 'desk', turn: text(ev.turn_id), inputID: text(ev.input_id), seq, at: ev.at, parts: [], live: '' }));
      e.streaming = true;
      m.status.busy = true;
    } else if (kind === 'assistant_text_delta') {
      const e = entryFor(m, `turn:${ev.turn_id}`, () => ({ role: 'desk', turn: text(ev.turn_id), inputID: text(ev.input_id), seq, at: ev.at, parts: [], live: '', streaming: true }));
      if (e.settledLive) {
        // The snapshot settled this turn too early; it is still streaming.
        e.parts.pop();
        e.live = e.settledLive;
        e.settledLive = '';
        e.streaming = true;
        m.status.busy = true;
      }
      e.live = text(e.live) + text(ev.delta);
    } else if (kind === 'assistant_message') {
      const e = entryFor(m, `turn:${ev.turn_id}`, () => ({ role: 'desk', turn: text(ev.turn_id), inputID: text(ev.input_id), seq, at: ev.at, parts: [], live: '' }));
      // The final text replaces any streamed text the snapshot settled.
      if (e.settledLive) { e.parts = []; e.settledLive = ''; }
      const body = stripToolLines(ev.text);
      if (body) e.parts.push(body);
      e.live = '';
      if (ev.error) e.error = true;
    } else if (kind === 'tool_start' || kind === 'tool_update') {
      const e = m.byKey.get(`turn:${ev.turn_id}`);
      if (e) e.tool = text(ev.tool_summary) || text(ev.tool_name);
    } else if (kind === 'tool_end') {
      const e = m.byKey.get(`turn:${ev.turn_id}`);
      if (e) e.tool = '';
    } else if (kind === 'turn_end') {
      const e = m.byKey.get(`turn:${ev.turn_id}`);
      if (e) { e.streaming = false; e.tool = ''; if (e.live && !e.parts.length) { e.parts.push(stripToolLines(e.live)); } e.live = ''; }
      m.status.busy = m.entries.some((x) => x.role === 'desk' && x.streaming);
    } else if (kind === 'session_rotated') {
      entryFor(m, `sys:${seq}`, () => ({ role: 'system', seq, at: ev.at, text: 'New context started.' }));
    } else if (kind === 'daemon_notice' && ev.error) {
      entryFor(m, `sys:${seq}`, () => ({ role: 'system', seq, at: ev.at, text: text(ev.notice) || 'Desk error.', error: true }));
    }
    return true;
  };

  const applySnapshot = (snap) => {
    const m = createModel();
    m.streamID = text(snap?.stream_id);
    const status = snap?.status || {};
    m.status = { alive: !!status.alive, busy: !!status.busy || status.phase === 'busy', phase: text(status.phase) };
    for (const ev of Array.isArray(snap?.events) ? snap.events : []) applyEvent(m, { ...ev, stream_id: m.streamID });
    m.lastSeq = Math.max(m.lastSeq, Number(snap?.last_seq) || 0);
    // A replayed turn still marked streaming is settled unless the desk says
    // it is busy on that very input.
    const active = text(status.active_input || status.in_flight_input);
    for (const e of m.entries) {
      if (e.role === 'desk' && e.streaming && !(m.status.busy && e.inputID && e.inputID === active)) {
        e.streaming = false; e.tool = '';
        // Keep the raw text: a later delta resumes it, a final message replaces it.
        if (e.live && !e.parts.length) { e.parts.push(stripToolLines(e.live)); e.settledLive = e.live; }
        e.live = '';
      }
    }
    m.status.busy = m.status.busy && m.entries.some((e) => e.role === 'desk' && e.streaming);
    for (const rec of Array.isArray(snap?.uncertain_inputs) ? snap.uncertain_inputs : []) {
      const e = m.byKey.get(`in:${rec.input_id}`);
      if (e) e.state = 'uncertain';
    }
    return m;
  };

  // The desk's direct commands (desk_route.go) must reach it unprefixed.
  const DESK_ROUTE = /^(status\??|ack|answer|close)(\s|$)/i;
  const withContext = (raw, context) => {
    const body = text(raw).trim();
    if (!context || !body || DESK_ROUTE.test(body) || body.startsWith(`${context}:`)) return body;
    return `${context}: ${body}`;
  };

  window.qmHQChatModel = { createModel, applyEvent, applySnapshot, stripToolLines, withContext };
  const root = document.getElementById('hq-chat');
  if (!root) return;

  // ---- page ----

  let model = createModel();
  const pending = new Map(); // input_id -> {text, attachments, failed}
  const attachments = []; // {id, name, url}
  let es = null;
  let backoff = 1500;
  // The task the next message is about. An explicit Ask (a Work row, a task
  // page link) pins it until sent or dismissed; otherwise it follows the
  // Decide item in view.
  let pinned = '';
  let following = '';
  let contextDismissed = '';
  const activeContext = () => { const c = pinned || following; return c && c !== contextDismissed ? c : ''; };
  let sending = false;
  const $ = (sel) => root.querySelector(sel);
  const log = $('.hq-chat-log');
  const input = $('#hq-chat-input');
  const sendBtn = $('#hq-chat-send');
  const statusEl = $('.hq-chat-status');
  const chipEl = $('.hq-chat-context');
  const attachEl = $('.hq-chat-attachments');
  const noteEl = $('.hq-chat-note');

  const resolver = window.qmDeskTaskLinks?.createTaskLinkResolver?.({ fetch: window.fetch.bind(window), onResolved: () => { nodes.clear(); render(); } }) || null;
  const md = window.qmDeskMarkdown;
  const h = (tag, cls, value) => { const el = document.createElement(tag); if (cls) el.className = cls; if (value != null) el.textContent = text(value); return el; };
  const clock = (at) => { const d = new Date(at); return Number.isNaN(d.getTime()) ? '' : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }); };
  const setNote = (msg, tone = '') => { noteEl.textContent = msg; noteEl.className = `hq-chat-note${tone ? ` ${tone}` : ''}`; };

  const renderBody = (el, body) => {
    if (md?.renderMarkdown) md.renderMarkdown(document, el, body, resolver?.markdownOptions?.() || null);
    else el.textContent = body;
  };

  // Each entry keeps its DOM node while its content is unchanged, so a
  // streaming turn does not rebuild (or clear selections in) earlier replies.
  const nodes = new Map(); // key -> {sig, el}
  const keep = (key, sig, build, used) => {
    used.add(key);
    const hit = nodes.get(key);
    if (hit && hit.sig === sig) return hit.el;
    const el = build();
    nodes.set(key, { sig, el });
    return el;
  };

  function buildUser(e) {
    const item = h('div', `hq-msg user${e.state === 'uncertain' ? ' uncertain' : ''}`);
    const b = h('div', 'hq-msg-body');
    if (resolver) resolver.renderLinkedText(document, b, text(e.text)); else b.textContent = text(e.text);
    item.append(b);
    for (const id of e.attachments || []) { const img = h('img', 'hq-msg-img'); img.alt = 'attachment'; img.src = `/desk/attachments/${encodeURIComponent(id)}`; item.append(img); }
    if (e.state === 'uncertain') item.append(uncertainControls(e));
    item.append(h('div', 'hq-msg-meta', clock(e.at)));
    return item;
  }

  function buildDesk(e, body) {
    const item = h('div', `hq-msg desk${e.error ? ' error' : ''}`);
    const b = h('div', 'hq-msg-body');
    if (body) renderBody(b, body);
    item.append(b);
    if (e.streaming) item.append(h('div', 'hq-msg-working', e.tool ? `Working: ${e.tool}` : 'Working…'));
    else item.append(h('div', 'hq-msg-meta', clock(e.at)));
    return item;
  }

  function render() {
    const atBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 60;
    const want = [];
    const used = new Set();
    for (const e of model.entries.slice(-120)) {
      if (e.role === 'user') {
        want.push(keep(`in:${e.inputID}`, JSON.stringify(['u', e.text, e.attachments, e.state, e.at]), () => buildUser(e), used));
      } else if (e.role === 'desk') {
        const body = [...(e.parts || []), e.live ? stripToolLines(e.live) : ''].filter(Boolean).join('\n\n');
        if (!body && !e.streaming) continue;
        want.push(keep(`turn:${e.turn}`, JSON.stringify(['d', body, !!e.streaming, e.tool || '', !!e.error, e.at]), () => buildDesk(e, body), used));
      } else {
        want.push(keep(`sys:${e.seq}`, JSON.stringify(['s', e.text, !!e.error]), () => h('div', `hq-msg system${e.error ? ' error' : ''}`, e.text), used));
      }
    }
    for (const [id, p] of pending) {
      if (model.byKey.has(`in:${id}`)) { pending.delete(id); continue; }
      want.push(keep(`pending:${id}`, JSON.stringify(['p', p.text, !!p.failed]), () => {
        const item = h('div', `hq-msg user pending${p.failed ? ' failed' : ''}`);
        item.append(h('div', 'hq-msg-body', p.text), h('div', 'hq-msg-meta', p.failed ? 'Not sent' : 'Sending…'));
        return item;
      }, used));
    }
    if (!want.length) want.push(keep('empty', 'empty', () => h('p', 'hq-chat-empty', 'Ask the desk to start work, check on a task, or explain a decision.'), used));
    for (const key of nodes.keys()) if (!used.has(key)) nodes.delete(key);
    // Move only what changed position; untouched nodes stay in place.
    want.forEach((el, i) => { if (log.children[i] !== el) log.insertBefore(el, log.children[i] || null); });
    while (log.children.length > want.length) log.lastElementChild.remove();
    if (atBottom) log.scrollTop = log.scrollHeight;
    renderStatus();
  }

  function renderStatus() {
    const s = model.status;
    const label = !s.alive ? 'Offline' : s.phase === 'rotating' ? 'Starting new context…' : s.busy ? 'Working' : 'Ready';
    statusEl.textContent = label;
    statusEl.className = `hq-chat-status ${!s.alive ? 'off' : s.busy ? 'busy' : 'on'}`;
    sendBtn.disabled = sending || !s.alive || (!input.value.trim() && !attachments.length);
    sendBtn.textContent = s.busy ? 'Send (joins current turn)' : 'Send';
    chipEl.replaceChildren();
    const context = activeContext();
    if (context) {
      const chip = h('span', 'hq-chip', `About ${context}`);
      const x = h('button', 'hq-chip-x', '×');
      x.type = 'button';
      x.setAttribute('aria-label', `Don't tie this message to ${context}`);
      x.addEventListener('click', () => { pinned = ''; contextDismissed = following; renderStatus(); });
      chip.append(x);
      chipEl.append(chip);
    }
    attachEl.replaceChildren(...attachments.map((a, i) => {
      const chip = h('span', 'hq-chip', a.name || 'image');
      const x = h('button', 'hq-chip-x', '×');
      x.type = 'button';
      x.setAttribute('aria-label', `Remove ${a.name || 'image'}`);
      x.addEventListener('click', () => { attachments.splice(i, 1); renderStatus(); });
      chip.append(x);
      return chip;
    }));
  }

  function uncertainControls(e) {
    const box = h('div', 'hq-msg-uncertain', 'The desk may not have received this. ');
    const resend = h('button', 'linkish', 'Edit and resend');
    resend.type = 'button';
    const dismiss = h('button', 'linkish', 'Dismiss');
    dismiss.type = 'button';
    const settle = async (restore) => {
      resend.disabled = true; dismiss.disabled = true;
      if (!(await reconcile(e.inputID))) { resend.disabled = false; dismiss.disabled = false; return; }
      if (!restore) return;
      // The timeline copy may be redacted or truncated: review it before sending.
      if (!input.value.trim()) { input.value = text(e.text); storage.set(DRAFT_KEY, input.value); }
      for (const id of e.attachments || []) if (attachments.length < 4 && !attachments.some((a) => a.id === id)) attachments.push({ id, name: 'image' });
      autosize();
      renderStatus();
      input.focus();
    };
    resend.addEventListener('click', () => void settle(true));
    dismiss.addEventListener('click', () => void settle(false));
    box.append(resend, ' · ', dismiss);
    return box;
  }

  async function postJSON(path, body) {
    const res = await window.fetch(path, { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json', Accept: 'application/json' }, body: JSON.stringify(body) });
    let json = null;
    try { json = await res.json(); } catch { /* non-JSON refusal */ }
    return { ok: res.ok, status: res.status, body: json };
  }

  async function reconcile(id) {
    let res;
    try { res = await postJSON('/desk/reconcile', { input_id: id, decision: 'acknowledged', note: 'web' }); } catch (err) { res = { ok: false, body: { error: text(err?.message) } }; }
    const e = model.byKey.get(`in:${id}`);
    if (res.ok && e) e.state = 'reconciled';
    if (!res.ok) setNote(`Could not clear it: ${res.body?.error || `HTTP ${res.status}`}`, 'err');
    render();
    return res.ok;
  }

  const clientID = () => {
    let id = storage.get(CLIENT_KEY);
    if (!id || !/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/.test(id)) { id = `hq-${randomHex(6)}`; storage.set(CLIENT_KEY, id); }
    return id;
  };

  async function submit(body, ids, inputID = newInputID()) {
    for (const [id, p] of pending) if (p.failed) pending.delete(id);
    pending.set(inputID, { text: body, attachments: ids, failed: false });
    render();
    for (let attempt = 0; attempt < 3; attempt++) {
      try {
        const payload = { input_id: inputID, client_id: clientID(), text: body };
        if (ids.length) payload.attachment_ids = ids;
        const res = await postJSON('/desk/messages', payload);
        if (res.ok) { setNote(''); render(); return true; }
        if (res.status === 409) {
          // Same id, different payload: retry once under a fresh id.
          const p = pending.get(inputID);
          pending.delete(inputID);
          inputID = newInputID();
          pending.set(inputID, p);
          continue;
        }
        throw new Error(res.body?.error || (res.status === 503 ? 'the desk is offline' : `HTTP ${res.status}`));
      } catch (err) {
        if (attempt === 2 || err?.name !== 'TypeError') {
          const p = pending.get(inputID);
          if (p) p.failed = true;
          setNote(`Not sent: ${err.message}. Your message is still in the box.`, 'err');
          render();
          return false;
        }
      }
    }
    return false;
  }

  async function send() {
    const raw = input.value.trim();
    if (sending || (!raw && !attachments.length) || !model.status.alive) return;
    const typed = input.value;
    const sent = attachments.slice();
    sending = true;
    renderStatus();
    const ok = await submit(withContext(raw, activeContext()), sent.map((a) => a.id));
    sending = false;
    if (ok) {
      // Keep anything typed or attached while the message was in flight.
      if (input.value === typed) { input.value = ''; storage.set(DRAFT_KEY, ''); }
      for (const a of sent) { const i = attachments.indexOf(a); if (i >= 0) attachments.splice(i, 1); }
      pinned = '';
      autosize();
    }
    renderStatus();
  }

  let uploading = 0;
  async function upload(file) {
    if (!file || !/^image\/(png|jpeg|webp|gif)$/.test(file.type)) { setNote('Only PNG, JPEG, WebP or GIF images can be attached.', 'err'); return; }
    if (attachments.length + uploading >= 4) { setNote('Up to 4 images per message.', 'err'); return; }
    uploading++;
    setNote(`Uploading ${file.name || 'image'}…`);
    try {
      // Multipart carries any file name; a raw header cannot (fetch rejects non-Latin-1 values).
      const form = new window.FormData();
      form.append('file', file, file.name || 'pasted-image');
      const res = await window.fetch('/desk/attachments', { method: 'POST', credentials: 'same-origin', body: form });
      const body = await res.json().catch(() => null);
      if (!res.ok || !body?.attachment?.id) throw new Error(body?.error || `HTTP ${res.status}`);
      attachments.push({ id: body.attachment.id, name: file.name || 'pasted image' });
      setNote('');
    } catch (err) {
      setNote(`Upload failed: ${err.message}`, 'err');
    } finally {
      uploading--;
    }
    renderStatus();
  }

  // ---- stream ----

  async function loadSnapshot() {
    try {
      const res = await window.fetch('/desk/snapshot?limit=200', { credentials: 'same-origin' });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const body = await res.json();
      model = applySnapshot(body?.snapshot || {});
      render();
      return true;
    } catch {
      model.status.alive = false;
      render();
      return false;
    }
  }

  const KINDS = ['input_admitted', 'input_state', 'turn_start', 'assistant_text_delta', 'assistant_thinking_delta', 'assistant_message', 'tool_start', 'tool_update', 'tool_end', 'turn_end', 'handoff_refs', 'desk_ack', 'session_rotated', 'daemon_notice'];
  let renderQueued = false;
  const queueRender = () => { if (renderQueued) return; renderQueued = true; window.requestAnimationFrame(() => { renderQueued = false; render(); }); };

  async function connect() {
    if (es) { es.close(); es = null; }
    if (!(await loadSnapshot()) || !model.status.alive) { window.setTimeout(connect, 10000); return; }
    const cursor = `${model.streamID}:${model.lastSeq}`;
    es = new window.EventSource(`/desk/events?cursor=${encodeURIComponent(cursor)}`);
    const onEvent = (msg) => {
      let ev;
      try { ev = JSON.parse(msg.data); } catch { return; }
      if (!applyEvent(model, ev)) { void connect(); return; }
      if (ev.kind === 'turn_start' || ev.kind === 'turn_end') model.status.alive = true;
      backoff = 1500;
      queueRender();
    };
    for (const k of KINDS) es.addEventListener(k, onEvent);
    es.addEventListener('reset_required', () => void connect());
    es.onerror = () => {
      if (!es || es.readyState !== window.EventSource.CLOSED) return;
      es = null;
      window.setTimeout(connect, backoff);
      backoff = Math.min(backoff * 2, 15000);
    };
  }

  // ---- input ----

  const autosize = () => { input.style.height = 'auto'; input.style.height = `${Math.min(input.scrollHeight, 200)}px`; };
  input.value = storage.get(DRAFT_KEY) || '';
  input.addEventListener('input', () => { storage.set(DRAFT_KEY, input.value); autosize(); renderStatus(); });
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); void send(); }
    if (e.key === 'Escape') input.blur();
  });
  input.addEventListener('paste', (e) => {
    for (const item of e.clipboardData?.items || []) {
      if (item.kind === 'file') { const f = item.getAsFile(); if (f) { e.preventDefault(); void upload(f); } }
    }
  });
  root.addEventListener('dragover', (e) => { if (e.dataTransfer?.types?.includes('Files')) e.preventDefault(); });
  root.addEventListener('drop', (e) => { if (!e.dataTransfer?.files?.length) return; e.preventDefault(); for (const f of e.dataTransfer.files) void upload(f); });
  sendBtn.addEventListener('click', () => void send());
  $('#hq-chat-file')?.addEventListener('change', (e) => { for (const f of e.target.files || []) void upload(f); e.target.value = ''; });
  $('#hq-chat-new')?.addEventListener('click', async () => {
    const res = await postJSON('/desk/rotate', { fresh: true, reason: 'web_ui' });
    setNote(res.ok ? 'Starting a new context…' : res.status === 409 ? 'Wait for the current turn to finish first.' : `Could not start a new context (HTTP ${res.status}).`, res.ok ? '' : 'err');
  });

  // HQ tells the chat which task is in focus; the next message is about it.
  window.qmHQChat = {
    setContext(task) { if (text(task) !== following) { following = text(task); if (!pinned) contextDismissed = ''; renderStatus(); } },
    focus(task) { if (task) { pinned = text(task); contextDismissed = ''; } renderStatus(); input.focus(); },
    seed(snap) { if (resolver?.seedFromSnapshot?.(snap)) { nodes.clear(); render(); } },
  };

  // Task pages link here as /desk?ask=<id>, or with &action=nudge to draft a
  // nudge. Nothing is sent until the operator presses Send.
  const applyAskParam = () => {
    const links = window.qmDeskTaskLinks;
    const loc = window.location;
    if (!links?.extractAskQueryParams || !loc?.search) return;
    const { askId, action } = links.extractAskQueryParams(loc.search);
    if (!askId) return;
    pinned = askId;
    contextDismissed = '';
    window.qmHQChat.openOnLoad = true; // hq.js opens the Desk tab on narrow screens
    if (action === 'nudge' && !input.value.trim()) {
      input.value = NUDGE_DRAFT;
      storage.set(DRAFT_KEY, input.value);
    }
    try { window.history.replaceState(null, '', links.stripAskQueryParams(loc)); } catch { /* keep the URL */ }
    autosize();
    renderStatus();
    input.focus();
  };

  autosize();
  applyAskParam();
  void connect();
})();
