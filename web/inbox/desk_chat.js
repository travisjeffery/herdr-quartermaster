(() => {
  if (typeof window === 'undefined' || typeof document === 'undefined') return;
  const C = window.qmDeskChatModel;
  const root = document.getElementById('pane-chat');
  if (!C || !root || !document.body?.classList?.contains('desk')) return;

  // The desk chat pane. The desk agent is the operator's delegate, so the
  // conversation shows what was asked and what it answered; thinking and tool
  // calls collapse into one live line on the turn in progress. Any message
  // can be replied to: the reply names it (and the selected part of it) and
  // the desk daemon quotes it for the model, see desk_chat_model.js.
  //
  // The chat can only send messages. It never answers a decision, approves a
  // plan; those go through their own signed routes.
  //
  // `/parallel <message>`, Alt+Enter or "Run alongside" sends a message to a
  // parallel lane of its own, which starts at once beside the desk's current
  // turn; lane messages and turns carry a lane badge.

  const DRAFT_KEY = 'qm_desk_draft_v1';
  const CLIENT_KEY = 'qm_hq_client_v1';
  const NUDGE_DRAFT = 'check worker status and nudge if idle or stalled.';
  const MAX_IMAGES = 4;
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
  const h = (tag, cls, value) => { const el = document.createElement(tag); if (cls) el.className = cls; if (value != null) el.textContent = text(value); return el; };
  const button = (cls, label, onclick) => { const b = h('button', cls, label); b.type = 'button'; if (onclick) b.addEventListener('click', onclick); return b; };
  const dateOf = (at) => { const d = new Date(at); return Number.isNaN(d.getTime()) ? null : d; };
  const clock = (at) => dateOf(at)?.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) || '';
  // A reply reference shows a plain 24-hour time, whatever the locale.
  const hhmm = (at) => { const d = dateOf(at); return d ? `${d.getHours()}:${String(d.getMinutes()).padStart(2, '0')}` : ''; };
  const firstLine = (v) => text(v).split('\n').map((l) => l.trim()).find(Boolean) || '';
  // A lane's badge: "parallel" and the end of its id, enough to tell lanes apart.
  const laneBadge = (lane) => { const b = h('span', 'lane-badge', `parallel · ${text(lane).replace(/^lane-/, '').slice(0, 4)}`); b.title = `Ran in parallel lane ${text(lane)}, beside the main conversation`; return b; };

  const log = root.querySelector('#chat-log');
  const input = root.querySelector('#chat-input');
  const sendBtn = root.querySelector('#chat-send');
  const alongsideBtn = root.querySelector('#chat-alongside');
  const statusEl = root.querySelector('#chat-status');
  const chipsEl = root.querySelector('#chips');
  const noteEl = root.querySelector('#chat-note');

  let model = C.createModel();
  let hooks = {};
  const pending = new Map(); // input_id -> {text, reply, failed}
  const attachments = []; // {id, name}
  let es = null;
  let backoff = 1500;
  let sending = false;
  let uploading = 0;
  let locked = false;
  // The task the next message is about. An explicit ask pins it until sent
  // or dismissed; otherwise it follows the selection.
  let pinned = '';
  let following = '';
  let contextDismissed = '';
  const activeContext = () => { const c = pinned || following; return c && c !== contextDismissed ? c : ''; };
  // The message being replied to, and the message the keyboard cursor is on.
  let reply = null; // {key, target}
  let cursor = '';
  let order = []; // keys in the order the log shows them

  const resolver = window.qmDeskTaskLinks?.createTaskLinkResolver?.({ fetch: window.fetch.bind(window), onResolved: () => { nodes.clear(); render(); } }) || null;
  const md = window.qmDeskMarkdown;
  const setNote = (msg, tone = '') => { noteEl.textContent = msg; noteEl.className = `note${tone ? ` ${tone}` : ''}`; };
  const linkText = (el, body) => { if (resolver) resolver.renderLinkedText(document, el, text(body)); else el.textContent = text(body); };

  // ---- replies ----

  const selectionWithin = (el) => {
    const s = window.getSelection?.();
    if (!el || !s || s.isCollapsed || !s.rangeCount) return '';
    return el.contains(s.getRangeAt(0).commonAncestorContainer) ? s.toString().trim() : '';
  };
  const replyable = (e) => !!e && (e.role === 'user' || e.role === 'desk') && !!C.refOf(e) && !!C.entryText(e);

  function setReply(e, quote = '') {
    const target = replyable(e) ? C.replyTarget(e, { quote, time: hhmm(e.at) }) : null;
    reply = target ? { key: e.key, target } : null;
    paint();
    renderChips();
  }
  function startReply(e, quote = '') {
    if (!replyable(e)) return false;
    setReply(e, quote || selectionWithin(nodes.get(e.key)?.el));
    hooks.zone?.('chat');
    input.focus();
    return true;
  }
  // Step the reply target through the conversation from the composer.
  function cycleReply(delta) {
    const keys = order.filter((k) => replyable(model.byKey.get(k)));
    if (!keys.length) return;
    let at = reply ? keys.indexOf(reply.key) : keys.length;
    at += delta;
    if (at >= keys.length) { setReply(null); return; }
    const e = model.byKey.get(keys[Math.max(0, at)]);
    setReply(e);
    nodes.get(e.key)?.el.scrollIntoView({ block: 'nearest' });
  }
  function jumpTo(key) {
    const el = nodes.get(key)?.el;
    if (!el) { setNote('That message is no longer in the loaded history.'); return; }
    el.scrollIntoView({ block: 'center', behavior: 'smooth' });
    el.classList.remove('flash');
    void el.offsetWidth; // restart the animation
    el.classList.add('flash');
  }

  // ---- log ----

  // Each entry keeps its DOM node while its content is unchanged, so a
  // streaming turn does not rebuild (or clear selections in) earlier replies.
  const nodes = new Map(); // key -> {sig, el}
  const keep = (key, sig, build, used) => {
    used.add(key);
    const hit = nodes.get(key);
    if (hit && hit.sig === sig) return hit.el;
    const el = build();
    el.dataset.key = key;
    nodes.set(key, { sig, el });
    return el;
  };

  const replyButton = (e) => {
    const b = button('msg-act', 'Reply');
    b.title = 'Reply to this message (r)';
    // Read the selection before the click can clear it.
    let picked = '';
    b.addEventListener('mousedown', () => { picked = selectionWithin(nodes.get(e.key)?.el); });
    b.addEventListener('click', (ev) => { ev.stopPropagation(); startReply(e, picked); });
    return b;
  };
  const replyRef = (rep) => {
    const b = button('msg-reply', null, (ev) => { ev.stopPropagation(); jumpTo(rep.key); });
    const who = rep.who === 'you' ? 'you' : rep.who === 'system' ? 'update' : 'desk';
    const when = rep.time || hhmm(rep.at);
    b.append(h('b', '', `↩ ${who}${when ? ` ${when}` : ''}`), ` ${firstLine(rep.quote)}`);
    b.title = rep.quote;
    return b;
  };

  function buildUser(e) {
    if (e.origin === 'system') {
      const item = h('div', 'msg auto');
      item.title = 'Automated update to the desk. Click to expand.';
      const body = h('div', 'msg-body');
      body.append(h('span', 'chip auto', 'auto'), ` ${text(e.text)}`);
      item.append(body);
      item.addEventListener('click', () => { if (!window.getSelection?.()?.toString()) item.classList.toggle('open'); });
      if (replyable(e)) item.append(replyButton(e));
      return item;
    }
    const item = h('div', `msg user${e.state === 'uncertain' ? ' uncertain' : ''}`);
    if (e.lane) item.append(laneBadge(e.lane));
    const rep = C.replyOf(e);
    if (rep) item.append(replyRef(rep));
    const body = h('div', 'msg-body plain');
    linkText(body, C.entryText(e));
    item.append(body);
    for (const id of e.attachments || []) { const img = h('img', 'msg-img'); img.alt = 'attachment'; img.src = `/desk/attachments/${encodeURIComponent(id)}`; item.append(img); }
    if (e.state === 'uncertain') item.append(uncertainControls(e));
    item.append(h('div', 'msg-meta', clock(e.at)));
    if (replyable(e)) item.append(replyButton(e));
    return item;
  }

  function buildDesk(e, body) {
    // An error pi is retrying is not a failed turn yet, so it isn't red.
    const item = h('div', `msg desk${e.error && !e.retry ? ' error' : ''}`);
    if (e.lane) item.append(laneBadge(e.lane));
    const b = h('div', 'msg-body md');
    if (body) { if (md?.renderMarkdown) md.renderMarkdown(document, b, body, resolver?.markdownOptions?.() || null); else b.textContent = body; }
    item.append(b);
    if (e.streaming) item.append(h('div', 'msg-working', e.retry
      ? `Retrying…${e.retry.attempt ? ` (retry ${e.retry.attempt}${e.retry.max ? ` of ${e.retry.max}` : ''})` : ''}`
      : e.tool ? `Working: ${e.tool}` : e.thinking ? 'Thinking…' : 'Working…'));
    else item.append(h('div', 'msg-meta', [clock(e.at), e.coded ? 'no model call' : ''].filter(Boolean).join(' · ')));
    if (replyable(e)) item.append(replyButton(e));
    return item;
  }

  function buildPending(p) {
    const item = h('div', `msg user pending${p.failed ? ' failed' : ''}`);
    if (p.parallel) item.append(h('span', 'lane-badge', 'parallel'));
    if (p.reply) item.append(replyRef(p.reply));
    item.append(h('div', 'msg-body plain', p.text), h('div', 'msg-meta', p.failed ? 'Not sent' : 'Sending…'));
    return item;
  }

  // Cursor and reply-target marks change far more often than content, so
  // they are painted onto the kept nodes instead of rebuilding them.
  function paint() {
    for (const [key, { el }] of nodes) {
      el.classList.toggle('cursor', key === cursor);
      el.classList.toggle('target', !!reply && key === reply.key);
    }
  }

  function render() {
    const atBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 60;
    const want = [];
    const used = new Set();
    order = [];
    for (const e of C.visibleEntries(model)) {
      order.push(e.key);
      if (e.role === 'user') {
        want.push(keep(e.key, JSON.stringify(['u', e.text, e.attachments, e.state, e.at, e.origin, e.reply, e.lane]), () => buildUser(e), used));
      } else if (e.role === 'desk') {
        const body = C.entryText(e);
        want.push(keep(e.key, JSON.stringify(['d', body, !!e.streaming, e.tool || '', !!e.thinking, !!e.error, e.retry || null, e.at, e.lane]), () => buildDesk(e, body), used));
      } else {
        want.push(keep(e.key, JSON.stringify(['s', e.text, !!e.error]), () => h('div', `msg system${e.error ? ' error' : ''}`, e.text), used));
      }
    }
    for (const [id, p] of pending) {
      if (model.byKey.has(`in:${id}`)) { pending.delete(id); continue; }
      want.push(keep(`pending:${id}`, JSON.stringify(['p', p.text, p.reply, !!p.failed, !!p.parallel]), () => buildPending(p), used));
    }
    if (!want.length) {
      want.push(keep('empty', locked ? 'locked' : 'empty', () => h('p', 'chat-empty', locked
        ? 'Session locked. Unlock the desk to see the conversation.'
        : 'Tell the desk what you want done. It plans the work, starts agents and reports back here.'), used));
    }
    for (const key of nodes.keys()) if (!used.has(key)) nodes.delete(key);
    if (cursor && !used.has(cursor)) cursor = '';
    if (reply && !used.has(reply.key)) reply = { ...reply, key: '' };
    // Move only what changed position; untouched nodes stay in place.
    want.forEach((el, i) => { if (log.children[i] !== el) log.insertBefore(el, log.children[i] || null); });
    while (log.children.length > want.length) log.lastElementChild.remove();
    paint();
    if (atBottom) log.scrollTop = log.scrollHeight;
    renderStatus();
  }

  const pill = (cls, label, title, onRemove, removeLabel) => {
    const p = h('span', `pill${cls ? ` ${cls}` : ''}`);
    const t = h('span', 'pill-text', label);
    if (title) t.title = title;
    const x = button('pill-x', '×', onRemove);
    x.setAttribute('aria-label', removeLabel);
    p.append(t, x);
    return p;
  };

  function renderChips() {
    const out = [];
    if (reply) {
      const t = reply.target;
      const who = t.who === 'you' ? 'your message' : t.who === 'system' ? 'an update' : 'the desk';
      out.push(pill('reply', `↩ Replying to ${who}${t.time ? ` · ${t.time}` : ''}: ${firstLine(t.quote)}`, t.quote, () => { setReply(null); input.focus(); }, 'Cancel the reply'));
    }
    const context = activeContext();
    if (context) out.push(pill('', `About ${context}`, 'Your message is sent as about this task', () => { pinned = ''; contextDismissed = following; renderStatus(); }, `Don't tie this message to ${context}`));
    attachments.forEach((a, i) => out.push(pill('', a.name || 'image', '', () => { attachments.splice(i, 1); renderStatus(); }, `Remove ${a.name || 'image'}`)));
    chipsEl.replaceChildren(...out);
  }

  function renderStatus() {
    const s = model.status;
    const lanes = C.lanesRunning(model);
    const label = locked ? 'Locked' : !s.alive ? 'Offline' : s.phase === 'rotating' ? 'Starting new context…' : s.busy ? (C.mainRetrying(model) ? 'Retrying' : 'Working') : 'Ready';
    statusEl.textContent = lanes && s.alive && !locked ? `${label} · ${lanes} parallel` : label;
    statusEl.className = `chat-status ${locked || !s.alive ? 'off' : s.busy || lanes ? 'busy' : 'on'}`;
    const empty = !input.value.trim() && !attachments.length;
    sendBtn.disabled = sending || !s.alive || empty;
    const typedParallel = C.parseParallel(input.value).parallel;
    sendBtn.textContent = typedParallel ? 'Send (runs alongside)' : s.busy ? 'Send (joins this turn)' : 'Send';
    // Offered while the desk is busy on another task than this message's.
    if (alongsideBtn) {
      alongsideBtn.hidden = typedParallel || !s.alive || locked || !C.offerAlongside(model, activeContext());
      alongsideBtn.disabled = sending || empty;
    }
    renderChips();
    hooks.status?.({ alive: !!s.alive && !locked, busy: !!s.busy });
  }

  function uncertainControls(e) {
    const box = h('div', 'msg-uncertain', 'The desk may not have received this. ');
    const resend = button('linkish', 'Edit and resend');
    const dismiss = button('linkish', 'Dismiss');
    const settle = async (restore) => {
      resend.disabled = true; dismiss.disabled = true;
      if (!(await reconcile(e.inputID))) { resend.disabled = false; dismiss.disabled = false; return; }
      if (!restore) return;
      // The timeline copy may be redacted or truncated: review it before sending.
      if (!input.value.trim()) {
        input.value = C.entryText(e);
        storage.set(DRAFT_KEY, input.value);
        // A reply is restored as a reply to the same message while that
        // message is still in the loaded history.
        const to = e.reply ? model.byKey.get(e.reply.key) : null;
        if (!reply && replyable(to)) setReply(to, e.reply.quote);
      }
      for (const id of e.attachments || []) if (attachments.length < MAX_IMAGES && !attachments.some((a) => a.id === id)) attachments.push({ id, name: 'image' });
      autosize();
      renderStatus();
      input.focus();
    };
    resend.addEventListener('click', (ev) => { ev.stopPropagation(); void settle(true); });
    dismiss.addEventListener('click', (ev) => { ev.stopPropagation(); void settle(false); });
    box.append(resend, ' · ', dismiss);
    return box;
  }

  // ---- network ----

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

  // `message` is what composeMessage built: the text, and the reply_to it is
  // sent under. `shown` is the reply reference to draw until it is admitted.
  async function submit(message, ids, shown = null, inputID = newInputID()) {
    for (const [id, p] of pending) if (p.failed) pending.delete(id);
    pending.set(inputID, { text: message.text, reply: shown, failed: false, parallel: message.mode === 'parallel' });
    render();
    log.scrollTop = log.scrollHeight;
    for (let attempt = 0; attempt < 3; attempt++) {
      try {
        const payload = { input_id: inputID, client_id: clientID(), ...message };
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
          setNote(`Not sent: ${err.message}.`, 'err');
          render();
          return false;
        }
      }
    }
    return false;
  }

  // `parallel` runs the message in a lane of its own (Alt+Enter, "Run
  // alongside"); a `/parallel ` prefix does too and is dropped.
  async function send(parallel = false) {
    const parsed = C.parseParallel(input.value);
    const raw = parsed.body;
    if (sending || (!raw && !attachments.length) || !model.status.alive) return;
    const typed = input.value;
    const sent = attachments.slice();
    const replied = reply;
    sending = true;
    renderStatus();
    const message = C.composeMessage({ body: raw, context: activeContext(), reply: replied?.target, parallel: parallel || parsed.parallel });
    const ok = await submit(message, sent.map((a) => a.id), message.reply_to ? { ...replied.target, key: replied.key } : null);
    sending = false;
    if (ok) {
      // Keep anything typed or attached while the message was in flight.
      if (input.value === typed) { input.value = ''; storage.set(DRAFT_KEY, ''); }
      for (const a of sent) { const i = attachments.indexOf(a); if (i >= 0) attachments.splice(i, 1); }
      pinned = '';
      if (reply === replied) reply = null;
      autosize();
      paint();
    }
    renderStatus();
  }

  async function upload(file) {
    if (!file || !/^image\/(png|jpeg|webp|gif)$/.test(file.type)) { setNote('Only PNG, JPEG, WebP or GIF images can be attached.', 'err'); return; }
    if (attachments.length + uploading >= MAX_IMAGES) { setNote(`Up to ${MAX_IMAGES} images per message.`, 'err'); return; }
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

  async function rotate() {
    let res;
    try { res = await postJSON('/desk/rotate', { fresh: true, reason: 'web_ui' }); } catch { res = { ok: false, status: 0 }; }
    setNote(res.ok ? 'Starting a new context…' : res.status === 409 ? 'Wait for the current turn to finish first.' : `Could not start a new context (HTTP ${res.status}).`, res.ok ? '' : 'err');
    return res.ok;
  }

  // ---- stream ----

  async function loadSnapshot() {
    try {
      const res = await window.fetch('/desk/snapshot?limit=200', { credentials: 'same-origin' });
      locked = res.status === 401;
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const body = await res.json();
      model = C.applySnapshot(body?.snapshot || {});
      render();
      return true;
    } catch {
      model.status.alive = false;
      render();
      return false;
    }
  }

  const KINDS = ['input_admitted', 'input_state', 'turn_start', 'assistant_text_delta', 'assistant_thinking_delta', 'assistant_message', 'tool_start', 'tool_update', 'tool_end', 'turn_retry', 'turn_end', 'handoff_refs', 'desk_ack', 'session_rotated', 'daemon_notice'];
  let renderQueued = false;
  const queueRender = () => { if (renderQueued) return; renderQueued = true; window.requestAnimationFrame(() => { renderQueued = false; render(); }); };

  async function connect() {
    if (es) { es.close(); es = null; }
    if (!(await loadSnapshot()) || !model.status.alive) { window.setTimeout(connect, 10000); return; }
    const at = `${model.streamID}:${model.lastSeq}`;
    es = new window.EventSource(`/desk/events?cursor=${encodeURIComponent(at)}`);
    const onEvent = (msg) => {
      let ev;
      try { ev = JSON.parse(msg.data); } catch { return; }
      if (!C.applyEvent(model, ev)) { void connect(); return; }
      if (ev.kind === 'turn_start' || ev.kind === 'turn_end') model.status.alive = true;
      // A finished turn may have changed tasks; let the page re-read them.
      if (ev.kind === 'turn_end') hooks.turnEnd?.();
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

  // A hidden textarea measures zero: on a phone the chat pane starts as
  // display:none behind the Queue tab, so sizing at load used to pin the
  // composer to 0px and leave a clipped sliver until the first keystroke.
  // Measure only what is on screen, and measure again whenever the pane
  // appears or changes width (tab switch, rotation, keyboard).
  const autosize = () => {
    if (!input.getClientRects?.().length) { input.style.height = ''; return; }
    input.style.height = 'auto';
    if (input.scrollHeight > 0) input.style.height = `${Math.min(input.scrollHeight, 200)}px`;
  };
  if (typeof window.ResizeObserver === 'function') {
    let paneW = -1;
    new window.ResizeObserver((entries) => {
      const w = Math.round(entries[0]?.contentRect?.width || 0);
      if (w !== paneW) { paneW = w; if (w > 0) autosize(); }
    }).observe(root);
  }
  window.addEventListener?.('resize', autosize);
  window.addEventListener?.('orientationchange', autosize);
  input.value = storage.get(DRAFT_KEY) || '';
  input.addEventListener('input', () => { storage.set(DRAFT_KEY, input.value); autosize(); renderStatus(); });
  input.addEventListener('focus', () => { autosize(); hooks.zone?.('chat'); });
  input.addEventListener('keydown', (e) => {
    // Safari reports the Enter that commits an IME composition as keyCode 229.
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229) { e.preventDefault(); void send(e.altKey); return; }
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      if (reply) { setReply(null); return; }
      input.blur();
      hooks.leave?.();
      return;
    }
    // Pick the message to reply to without leaving the composer.
    const up = e.key === 'ArrowUp';
    if ((up || e.key === 'ArrowDown') && !e.shiftKey && (e.altKey || (!input.value && (up || reply)))) {
      e.preventDefault();
      cycleReply(up ? -1 : 1);
    }
  });
  input.addEventListener('paste', (e) => {
    for (const item of e.clipboardData?.items || []) {
      if (item.kind === 'file') { const f = item.getAsFile(); if (f) { e.preventDefault(); void upload(f); } }
    }
  });
  root.addEventListener('dragover', (e) => { if (e.dataTransfer?.types?.includes('Files')) e.preventDefault(); });
  root.addEventListener('drop', (e) => { if (!e.dataTransfer?.files?.length) return; e.preventDefault(); for (const f of e.dataTransfer.files) void upload(f); });
  sendBtn.addEventListener('click', () => void send());
  alongsideBtn?.addEventListener('click', () => void send(true));
  root.querySelector('#chat-file')?.addEventListener('change', (e) => { for (const f of e.target.files || []) void upload(f); e.target.value = ''; });
  root.querySelector('#chat-new')?.addEventListener('click', () => void rotate());
  log.addEventListener('click', (e) => {
    const el = e.target.closest?.('.msg');
    if (el?.dataset.key && model.byKey.has(el.dataset.key) && !window.getSelection?.()?.toString()) { cursor = el.dataset.key; paint(); }
  });

  // ---- keyboard: the message cursor ----

  function moveCursor(delta, absolute = false) {
    if (!order.length) return;
    let at = order.indexOf(cursor);
    if (absolute) at = delta < 0 ? 0 : order.length - 1;
    else at = at < 0 ? order.length - 1 : Math.max(0, Math.min(order.length - 1, at + delta));
    cursor = order[at];
    paint();
    nodes.get(cursor)?.el.scrollIntoView({ block: 'nearest' });
  }

  // Keys while the chat zone has the keyboard and nothing is being typed.
  function key(e) {
    const k = e.key;
    const entry = () => model.byKey.get(cursor) || null;
    if (k === 'j' || k === 'ArrowDown') { moveCursor(1); return true; }
    if (k === 'k' || k === 'ArrowUp') { moveCursor(-1); return true; }
    if (k === 'g') { moveCursor(-1, true); return true; }
    if (k === 'G') { moveCursor(1, true); return true; }
    if (k === 'r' || k === 'Enter') {
      if (!startReply(entry())) { const last = C.lastDeskEntry(model); if (!startReply(last)) input.focus(); }
      return true;
    }
    if (k === 'y') {
      const body = C.entryText(entry());
      if (body) { void navigator.clipboard?.writeText(body); hooks.toast?.('Message copied.'); }
      return true;
    }
    if (k === 'c' || k === 'i') { input.focus(); return true; }
    return false;
  }

  window.qmDeskChat = {
    setHooks(next) { hooks = next || {}; renderStatus(); },
    // The page tells the chat which task is in view; the next message is about it.
    setContext(task) { if (text(task) !== following) { following = text(task); if (!pinned) contextDismissed = ''; renderStatus(); } },
    // Focus the composer, optionally pinned to a task and with a drafted message.
    // `detached` drops the task context: the message is about no task.
    focus(task, draft, detached = false) {
      if (task) { pinned = text(task); contextDismissed = ''; }
      if (detached) { pinned = ''; contextDismissed = following; }
      if (draft && !input.value.trim()) { input.value = draft; storage.set(DRAFT_KEY, input.value); autosize(); }
      renderStatus();
      input.focus();
      input.setSelectionRange?.(input.value.length, input.value.length);
    },
    seed(snap) { if (resolver?.seedFromSnapshot?.(snap)) { nodes.clear(); render(); } },
    // Send a message the page composed (a merge request, `status`) at once.
    async send(body) {
      if (!model.status.alive) { setNote('The desk is offline.', 'err'); return false; }
      return submit({ text: text(body) }, []);
    },
    replyLast() { const last = C.lastDeskEntry(model); if (!startReply(last)) input.focus(); },
    enterLog() { if (!cursor || !order.includes(cursor)) moveCursor(1, true); else paint(); log.focus({ preventScroll: true }); },
    leaveLog() { cursor = ''; paint(); },
    key,
    rotate,
    status: () => ({ alive: !!model.status.alive && !locked, busy: !!model.status.busy }),
    NUDGE_DRAFT,
  };

  autosize();
  void connect();
})();
