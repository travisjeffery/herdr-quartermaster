(() => {
  if (typeof window === 'undefined' || typeof document === 'undefined') return;
  const M = window.qmDeskModel;
  if (!M || !document.body?.classList?.contains('desk')) return;

  // The desk: one page for an operator whose agents run without waiting.
  //
  //   navigator  what needs you, then every open task by whose move it is
  //   focus      the selected item: its decision, the task, and its actions
  //   desk       the conversation with the desk agent
  //
  // One selection drives all three: the focus pane shows it and the next
  // chat message is about it. Every operation happens here; nothing
  // navigates away. State comes from /desk.json, the task-updates feed, the
  // live sessions stream and /desk/tasks/<id>.json, and every answer goes
  // through the same signed decision routes, passkey binder and autonomy
  // endpoint as before. The page never answers anything on its own: each
  // answer is an explicit Enter or click on an action it has spelled out.

  const chat = window.qmDeskChat || null;
  const menu = window.qmDeskAutonomyMenu || null;
  const links = window.qmDeskTaskLinks || null;
  const md = window.qmDeskMarkdown || null;

  const READ_KEY = 'qm_hq_read_at_v1';
  const LENS_KEY = 'qm_desk_lens_v1';
  const FOLD_KEY = 'qm_desk_folded_v1';
  const THEME_KEY = 'qm_desk_theme_v1';
  const FORM_MEDIA = 'application/vnd.quartermaster.backlog-form+json';
  const RESULT_MEDIA = 'application/vnd.quartermaster.backlog-result+json';
  // How often the poll timer looks at whether a poll is due (desk_model.js
  // pollEvery: 20s and 60s, or 120s and 300s while the stream is connected).
  const POLL_TICK_MS = 5000;
  const DETAIL_TTL_MS = 15000;
  // After the selection moves on its own (an answer advanced the queue, a
  // refresh dropped the row), Enter waits this long before it confirms.
  const SETTLE_MS = 700;

  const text = (v) => (typeof v === 'string' ? v : v == null ? '' : String(v));
  const list = (v) => (Array.isArray(v) ? v : []);
  const storage = {
    get(k) { try { return window.localStorage?.getItem(k) ?? null; } catch { return null; } },
    set(k, v) { try { if (v) window.localStorage?.setItem(k, v); else window.localStorage?.removeItem(k); } catch { /* per-viewer convenience only */ } },
  };
  const $ = (id) => document.getElementById(id);
  const h = (tag, attrs, ...kids) => {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'text') el.textContent = text(v);
      else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
      else el.setAttribute(k, v === true ? '' : text(v));
    }
    for (const kid of kids.flat(Infinity)) if (kid != null && kid !== false) el.append(kid.nodeType ? kid : document.createTextNode(text(kid)));
    return el;
  };
  const kbd = (k) => h('kbd', { text: k });
  // Safari reports the Enter that commits an IME composition as keyCode 229
  // with isComposing already false.
  const composing = (e) => e.isComposing || e.keyCode === 229;
  const act = (label, key, onclick, cls = '') => h('button', { type: 'button', class: `ghost${cls ? ` ${cls}` : ''}`, onclick }, label, key ? ' ' : null, key ? kbd(key) : null);
  const narrow = (px) => !!window.matchMedia?.(`(max-width: ${px}px)`).matches;
  const firstLine = (v) => text(v).split('\n').map((l) => l.trim()).find(Boolean) || '';
  const when = (iso) => { const t = Date.parse(iso); return t > 946684800000 ? t : 0; };
  const stamp = (ms) => (ms ? new Date(ms).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' }) : '');
  const clock = (ms) => (ms ? new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '');

  const navList = $('nav-list');
  const focusEl = $('focus');
  const stripEl = $('strip');
  const filterEl = $('filter');

  const state = {
    snap: null,
    etag: '',
    started: false,
    updates: [],
    sessions: [],
    lens: storage.get(LENS_KEY) === 'updates' ? 'updates' : 'work',
    filter: '',
    collapsed: new Set(text(storage.get(FOLD_KEY)).split(',').filter(Boolean)),
    later: new Set(),
    done: new Set(),
    // Actions sent to /desk/actions, by ID, as last read.
    actions: new Map(),
    rows: [],
    sel: '',
    peek: '', // a task opened from a link that has no row in the list
    zone: 'nav',
    armed: null, // {id, verb}: the operator's own pick, over the default
    settleUntil: 0, // Enter confirms nothing before this time
    full: false,
    details: new Map(), // task -> {data, sig, at, error, loading}
    prompt: null, // the open strip: {kind, abort, busy}
    busy: false,
    locked: false,
    online: true,
  };

  const resolver = links?.createTaskLinkResolver?.({ fetch: window.fetch.bind(window), onResolved: () => { focusSig = ''; renderFocus(); } }) || null;
  const linked = (el, value) => { if (resolver) resolver.renderLinkedText(document, el, text(value)); else el.textContent = text(value); return el; };
  const mdBlock = (value) => {
    const el = h('div', { class: 'md' });
    if (md?.renderMarkdown) md.renderMarkdown(document, el, text(value), resolver?.markdownOptions?.() || null); else el.textContent = text(value);
    return el;
  };
  const safeURL = (raw) => md?.sanitizeUrl?.(text(raw)) || '';
  const readAt = () => Number(storage.get(READ_KEY)) || 0;
  const catalog = () => state.snap?.autonomy || null;
  const selfHost = () => !!catalog()?.self_host;
  const ctxFor = (task) => state.details.get(task)?.data?.autonomy || M.autonomyByTask(state.snap)[task] || null;
  const currentRow = () => state.rows.find((r) => r.key === state.sel) || null;
  const currentAction = () => { const r = state.peek ? null : currentRow(); return r?.type === 'decision' ? r.action : null; };
  const focusTask = () => state.peek || text(currentRow()?.task);

  // ---- toasts ----

  function toast(message, tone = '') {
    if (!message) return;
    const el = h('div', { class: `toast${tone ? ` ${tone}` : ''}`, text: message });
    $('toasts').append(el);
    while ($('toasts').children.length > 4) $('toasts').firstElementChild.remove();
    window.setTimeout(() => el.remove(), tone === 'err' ? 9000 : tone === 'warn' ? 6000 : 3200);
  }

  // ---- network ----

  const postJSON = async (path, body) => {
    const res = await window.fetch(path, { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json', Accept: 'application/json', 'X-Quartermaster-Desk': '1' }, body: JSON.stringify(body) });
    let json = null;
    try { json = await res.json(); } catch { /* empty body */ }
    return { ok: res.ok, status: res.status, body: json };
  };

  // A human-gated change. A passkey session first gets a fresh challenge
  // bound to this exact request and signs it; the server verifies it again.
  async function mutate(path, body, optionsPath) {
    let payload = body;
    if (selfHost() && optionsPath) {
      const opt = await postJSON(optionsPath, body);
      if (opt.status === 401) { state.locked = true; throw new Error('session locked'); }
      // The server says when the unlocked session is enough: no challenge.
      if (opt.ok && opt.body?.needs_passkey === false) return postChecked(path, payload);
      if (!opt.ok || !opt.body?.publicKey) {
        const err = new Error(opt.body?.error || `passkey challenge failed (HTTP ${opt.status})`);
        err.status = opt.status;
        throw err;
      }
      if (!menu?.prepareRequestOptions || !navigator.credentials) throw new Error('this browser cannot complete the passkey check');
      const cred = await navigator.credentials.get({ publicKey: menu.prepareRequestOptions(opt.body.publicKey) });
      if (!cred) throw new Error('passkey cancelled; nothing changed');
      payload = { ...body, webauthn_challenge_id: opt.body.challenge_id, webauthn_assertion: menu.serializeAssertion(cred) };
    }
    return postChecked(path, payload);
  }

  async function postChecked(path, payload) {
    const res = await postJSON(path, payload);
    if (res.status === 401) { state.locked = true; throw new Error('session locked'); }
    if (!res.ok || res.body?.ok === false) {
      const err = new Error(res.body?.error || res.body?.why || `HTTP ${res.status}`);
      err.status = res.status;
      err.body = res.body;
      throw err;
    }
    return res.body || {};
  }

  // ---- operator actions (POST /desk/actions) ----

  // Run one action through the desk's action endpoint and follow it to its
  // outcome: queued, running, done, or blocked with the reason. A refusal
  // for want of a passkey session falls back to a chat draft for the desk,
  // when one is given; nothing is sent to the desk without the operator
  // pressing Enter on it.
  const actionKey = () => `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
  async function runAction(verb, target, args, { label, fallback } = {}) {
    const body = { verb, target: target || '', args: args || {}, key: actionKey() };
    let res;
    try {
      res = await mutate('/desk/actions', body, '/desk/actions/assertion/options');
    } catch (err) {
      if (fallback && M.needsPasskeyFallback(err.status, err.message)) {
        toast(`${label || verb} needs a passkey session here; drafted it for the desk instead.`, 'warn');
        compose(fallback.task || '', fallback.draft, !fallback.task);
        return null;
      }
      if (err.body?.state) { reportAction(err.body, label); return err.body; }
      throw new Error(`${label || verb} refused: ${err.message}`);
    }
    reportAction(res, label);
    if (!res.terminal) followAction(res.id, label);
    else void load(true);
    return res;
  }

  function reportAction(a, label) {
    state.actions.set(text(a.id), a);
    const line = M.describeAction(a, label || text(a.verb));
    toast(line.text, line.tone);
    render();
  }

  // Follow a queued action until it finishes: the ticker runs it, each
  // step lands on /desk/stream, and this reads it by ID.
  function followAction(id, label, tries = 0) {
    if (!id || tries > 200) return;
    window.setTimeout(async () => {
      let a = null;
      try {
        const res = await window.fetch(`/desk/actions/${encodeURIComponent(id)}`, { credentials: 'same-origin', headers: { Accept: 'application/json' } });
        if (res.ok) a = await res.json();
      } catch { /* try again */ }
      const before = state.actions.get(id);
      if (a && (!before || before.state !== a.state)) reportAction(a, label);
      if (a?.terminal) { void load(true); return; }
      followAction(id, label, tries + 1);
    }, tries < 10 ? 1500 : 5000);
  }

  function setOnline(ok) {
    state.online = ok;
    $('dot').className = `dot ${ok ? 'ok' : 'err'}`;
    $('dot').title = ok ? 'Live' : 'Could not reach the desk; retrying';
  }

  // Only the newest request may replace the snapshot: a slow poll that
  // started before an answer must not bring the answered item back.
  let loadSeq = 0;
  let lastLoadAt = 0;
  async function load(force = false) {
    const mine = ++loadSeq;
    lastLoadAt = Date.now();
    try {
      const res = await window.fetch('/desk.json?links=0', { credentials: 'same-origin', headers: force || !state.etag ? {} : { 'If-None-Match': state.etag } });
      if (mine !== loadSeq) return;
      if (res.status === 401) { state.locked = true; render(); return; }
      if (res.status === 304) { setOnline(true); return; }
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const next = await res.json();
      if (mine !== loadSeq) return;
      state.etag = res.headers.get('ETag') || '';
      const known = new Set(M.buildQueue(state.snap).map(M.actionID));
      state.snap = next;
      state.locked = false;
      // Forget local marks once the server no longer lists the item.
      const live = new Set(list(state.snap?.catchup?.actions).map(M.actionID));
      for (const id of state.done) if (!live.has(id)) state.done.delete(id);
      for (const id of state.later) if (!live.has(id)) state.later.delete(id);
      setOnline(true);
      chat?.seed?.(state.snap);
      resolver?.seedFromSnapshot?.(state.snap);
      const queue = M.buildQueue(state.snap, state.later, state.done);
      if (!state.started) {
        state.started = true;
        refreshRows();
        const first = state.rows.find((r) => r.type === 'decision');
        if (first && !state.peek) moved(first.key);
      } else {
        const fresh = queue.filter((a) => !known.has(M.actionID(a)));
        if (fresh.length) toast(`Needs you: ${fresh[0].title || fresh[0].task}${fresh.length > 1 ? ` (+${fresh.length - 1} more)` : ''}`, 'warn');
        // Nothing in view: show the new call at once rather than wait to be found.
        if (fresh.length && !state.sel && !state.peek && !state.prompt && state.lens === 'work') { refreshRows(); moved(`d:${M.actionID(fresh[0])}`); }
      }
      const task = focusTask();
      if (task) wantDetail(task);
    } catch {
      if (mine !== loadSeq) return;
      setOnline(false);
    }
    render();
  }

  let lastUpdatesAt = 0;
  async function loadUpdates() {
    lastUpdatesAt = Date.now();
    try {
      const res = await window.fetch('/desk.json?view=task-updates', { credentials: 'same-origin' });
      if (!res.ok) return;
      const body = await res.json();
      state.updates = list(body?.updates);
      render();
    } catch { /* the feed is best-effort; decisions and work don't depend on it */ }
  }

  // What each agent is doing right now, pushed as it changes.
  let sessionsES = null;
  function connectSessions() {
    if (sessionsES || document.hidden || !window.EventSource) return;
    sessionsES = new window.EventSource('/desk/activity/sessions/stream');
    sessionsES.addEventListener('sessions', (msg) => {
      try { state.sessions = list(JSON.parse(msg.data)?.sessions); } catch { return; }
      scheduleRender();
    });
    sessionsES.onerror = () => {
      if (!sessionsES || sessionsES.readyState !== window.EventSource.CLOSED) return;
      sessionsES = null;
      window.setTimeout(connectSessions, 15000);
    };
  }

  // Something changed, pushed as it happens (GET /desk/stream). A frame is
  // only a hint: the page refetches what it shows. While the stream is up
  // the polls below are a safety net; without it they run at their usual
  // rate.
  let changeES = null;
  let live = false;
  let streamAttempt = 0;
  let lastStreamAt = 0;
  let pendingChange = null;
  let changeTimer = 0;
  function onChange(change) {
    pendingChange = M.mergeChanges(pendingChange, change);
    if (changeTimer) return;
    changeTimer = window.setTimeout(applyChange, M.reloadDelay({ now: Date.now(), lastLoadAt }));
  }
  function applyChange() {
    changeTimer = 0;
    const change = pendingChange;
    if (!change) return;
    if (document.hidden) { pendingChange = null; return; } // a hidden page refetches when it is shown again
    // An answer is on its way: its own refresh follows, and a snapshot
    // fetched now could bring the answered item back.
    if (state.busy || state.prompt?.busy) { changeTimer = window.setTimeout(applyChange, 1000); return; }
    pendingChange = null;
    void load();
    void loadUpdates();
    const task = focusTask();
    if (M.changeTouches(change, task)) wantDetail(task, true);
  }
  function connectChanges() {
    if (changeES || document.hidden || !window.EventSource) return;
    const es = new window.EventSource('/desk/stream');
    changeES = es;
    es.onopen = () => {
      live = true;
      streamAttempt = 0;
      lastStreamAt = Date.now();
      // The stream announces what changes from here on. Whatever changed
      // before it opened (while it was down, or between the first snapshot
      // and this moment) was never announced, so look once now.
      onChange(M.parseChange(null));
    };
    es.addEventListener('ping', () => { lastStreamAt = Date.now(); });
    es.addEventListener('change', (msg) => { lastStreamAt = Date.now(); onChange(M.parseChange(msg.data)); });
    es.onerror = () => {
      live = false;
      // Still open or reconnecting on its own (the stream ends itself every
      // few minutes): nothing to do. Closed for good: try again later.
      if (changeES !== es || es.readyState !== window.EventSource.CLOSED) return;
      changeES = null;
      window.setTimeout(connectChanges, M.streamBackoff(streamAttempt++));
    };
  }
  function disconnectChanges() {
    changeES?.close();
    changeES = null;
    live = false;
  }

  // ---- task detail ----

  const detailSig = (d) => JSON.stringify([d?.task, d?.relations, d?.execution, d?.autonomy, list(d?.pending_plans).map((p) => [p.digest, p.status]), d?.delegations, d?.milestones, d?.notes, d?.can_close, d?.can_add_note, d?.warnings]);
  let detailTimer = 0;
  function wantDetail(id, force = false) {
    if (!id || !links?.isValidTaskId?.(id)) return;
    const hit = state.details.get(id);
    if (!force && hit && (hit.loading || Date.now() - hit.at < DETAIL_TTL_MS)) return;
    // A delegation result, a proposal and a plan's own queue item are named
    // by their own IDs, which are not tasks: there is nothing to fetch.
    const item = M.buildQueue(state.snap).find((a) => text(a.task) === id);
    if (item && ['result', 'proposal', 'plan'].includes(text(item.kind)) && resolver && !resolver.isKnown(id)) {
      state.details.set(id, { data: null, sig: '', at: Date.now(), error: 'none', loading: false });
      return;
    }
    window.clearTimeout(detailTimer);
    // A short pause while the selection is still moving.
    detailTimer = window.setTimeout(() => void loadDetail(id), hit?.data || force ? 0 : 90);
  }
  async function loadDetail(id) {
    const entry = state.details.get(id) || { data: null, sig: '', at: 0, error: '' };
    entry.loading = true;
    state.details.set(id, entry);
    try {
      const res = await window.fetch(`/desk/tasks/${encodeURIComponent(id)}.json`, { credentials: 'same-origin', headers: { Accept: 'application/json' } });
      if (res.status === 401) { state.locked = true; throw new Error('session locked'); }
      if (res.status === 404) { entry.data = null; entry.sig = ''; entry.error = 'none'; } else {
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        entry.data = await res.json();
        entry.sig = detailSig(entry.data);
        entry.error = '';
        resolver?.seedFromSnapshot?.(entry.data);
      }
    } catch (err) {
      entry.error = text(err?.message) || 'network error';
    }
    entry.loading = false;
    entry.at = Date.now();
    if (state.details.size > 60) state.details.delete(state.details.keys().next().value);
    if (focusTask() === id) { renderFocus(); renderHints(); }
  }

  // ---- selection ----

  const computeRows = () => M.navRows({ snap: state.snap, updates: state.updates, sessions: state.sessions, filter: state.filter, lens: state.lens, later: state.later, done: state.done, readAt: readAt(), collapsed: state.collapsed });
  // The selection changed without the operator choosing the new row.
  function moved(key) {
    state.sel = key;
    state.armed = null;
    state.settleUntil = Date.now() + SETTLE_MS;
  }
  function refreshRows() {
    const before = state.rows;
    state.rows = computeRows();
    if (!state.sel || state.rows.some((r) => r.key === state.sel)) return;
    // The row changed kind (a task that now has a question): follow the task.
    const old = before.find((r) => r.key === state.sel);
    const same = old?.task ? state.rows.find((r) => M.selectable(r) && r.task === old.task) : null;
    moved(same ? same.key : M.selectionAfter(before, state.rows, state.sel));
  }

  function select(key, { show = false } = {}) {
    if (!key) return;
    if (state.prompt && !state.prompt.busy) closeStrip(false);
    if (state.prompt) return;
    state.sel = key;
    state.peek = '';
    state.armed = null;
    state.settleUntil = 0;
    state.full = false;
    if (show && narrow(759)) setPane('focus');
    const task = focusTask();
    if (task) wantDetail(task);
    render();
  }
  const clearSelection = () => { state.sel = ''; state.peek = ''; state.armed = null; render(); };

  function openTask(id) {
    if (!links?.isValidTaskId?.(id)) return;
    let row = state.rows.find((r) => M.selectable(r) && r.task === id);
    if (!row && (state.lens !== 'work' || state.filter)) {
      state.lens = 'work'; state.filter = ''; filterEl.value = '';
      refreshRows();
      row = state.rows.find((r) => M.selectable(r) && r.task === id);
    }
    if (row) { select(row.key, { show: true }); return; }
    if (state.prompt && !state.prompt.busy) closeStrip(false);
    state.peek = id;
    state.armed = null;
    if (narrow(759)) setPane('focus');
    wantDetail(id);
    render();
  }

  function setLens(lens) {
    state.lens = lens === 'updates' ? 'updates' : 'work';
    storage.set(LENS_KEY, state.lens);
    document.body.dataset.lens = state.lens;
    state.sel = '';
    state.peek = '';
    refreshRows();
    if (state.lens === 'work') moved(state.rows.find((r) => r.type === 'decision')?.key || '');
    setZone('nav');
    render();
  }

  function toggleFold(group) {
    if (!group) return;
    if (state.collapsed.has(group)) state.collapsed.delete(group); else state.collapsed.add(group);
    storage.set(FOLD_KEY, [...state.collapsed].join(','));
    render();
  }

  function setPane(pane) { document.body.dataset.pane = pane; }
  function setZone(zone, { focus = true } = {}) {
    state.zone = zone === 'chat' ? 'chat' : 'nav';
    document.body.dataset.zone = state.zone;
    if (state.zone === 'chat') { if (narrow(1179)) setPane('chat'); } else {
      chat?.leaveLog?.();
      if (document.body.dataset.pane === 'chat') setPane(narrow(759) ? 'nav' : 'focus');
      if (focus && !state.prompt) navList.focus({ preventScroll: true });
    }
    renderHints();
  }

  // ---- decisions ----

  // The same item as it stands now: its signed paths are reminted on every refresh.
  const liveAction = (action) => { const a = currentAction(); return a && M.actionID(a) === M.actionID(action) ? a : null; };
  const armedVerb = (action) => (state.armed && state.armed.id === M.actionID(action) ? state.armed.verb : M.defaultVerb(action, ctxFor(action.task), catalog()));

  // Pick a verb. Picking never sends anything: only Enter or the Confirm
  // button does, on the action the page has spelled out.
  function arm(action, verb) {
    if (state.busy || state.prompt) return;
    state.armed = { id: M.actionID(action), verb };
    render();
  }

  // An answered item leaves the queue and the next decision takes its place,
  // or nothing does once the queue is clear. Its task may stay listed under
  // Work (a PR waiting to merge); the selection does not follow it there.
  function markDone(action) {
    const key = `d:${M.actionID(action)}`;
    const order = state.rows.filter((r) => r.type === 'decision').map((r) => r.key);
    const selected = state.sel === key && !state.peek;
    state.done.add(M.actionID(action));
    state.armed = null;
    if (!selected) { refreshRows(); return; }
    state.rows = computeRows();
    const open = new Set(state.rows.filter((r) => r.type === 'decision').map((r) => r.key));
    const at = order.indexOf(key);
    moved([...order.slice(at + 1), ...order.slice(0, Math.max(0, at))].find((k) => open.has(k)) || '');
    const task = focusTask();
    if (task) wantDetail(task);
  }

  async function confirmVerb(action, verb) {
    if (!action || !verb || state.busy || state.prompt) return;
    if (Date.now() < state.settleUntil) { toast('The selection just changed. Check it, then confirm again.', 'warn'); return; }
    if (verb.verb === 'choose') return runAnswer(action, text(verb.choice), '');
    if (verb.verb === 'delegate') return runDelegate(action, verb);
    if (verb.verb === 'merge') return runMerge(action);
    if (verb.verb === 'ack') return runAck(action);
    return undefined;
  }

  async function busyWhile(label, fn) {
    if (state.busy) return;
    state.busy = true;
    if (label) toast(label);
    render();
    try { await fn(); } catch (err) { toast(text(err?.message) || 'Something went wrong.', 'err'); } finally {
      state.busy = false;
      render();
    }
  }

  const runDelegate = (action, plan) => busyWhile(selfHost() ? 'Verify with your passkey to hand this off…' : '', async () => {
    const body = { bead: action.task, action: 'set', level: plan.level, resume_coordinator: true };
    if (plan.lease) body.lease_duration = plan.lease;
    let res;
    try { res = await mutate('/desk/autonomy', body, '/desk/autonomy/assertion/options'); } catch (err) { throw new Error(`Not handed off: ${err.message}`); }
    markDone(action);
    toast(`${action.task} is now L${plan.level}${plan.lease ? ` for ${plan.lease}` : ''}; the coordinator takes the recommendation.${res.warning ? ` ${res.warning}` : ''}`, res.warning ? 'warn' : 'ok');
    void load(true);
  });

  const runMerge = (action) => busyWhile(selfHost() ? 'Verify with your passkey to merge…' : '', async () => {
    const pr = Number(action.pr_number) > 0 ? ` PR #${Math.floor(Number(action.pr_number))}` : '';
    const target = text(action.pr_url) || text(action.task);
    await runAction('MERGE', target, {}, { label: `Merge${pr} for ${action.task}`, fallback: { task: action.task, draft: `${action.task}: merge / roll out${pr}` } });
  });

  const runAck = (action) => busyWhile('', async () => {
    const res = await postJSON('/desk/ack', { ids: [action.result_id] });
    if (!res.ok) throw new Error(`Not acknowledged: ${res.body?.error || `HTTP ${res.status}`}`);
    markDone(action);
    toast(`Acknowledged ${action.result_id}.`, 'ok');
    void load(true);
  });

  // Only the signed decision routes can be read or posted to from here.
  const decisionPath = (raw) => {
    try {
      const url = new URL(raw, window.location.href);
      if (url.origin !== window.location.origin) return null;
      const p = url.pathname;
      return p.startsWith('/tap/') || /^\/(?:desk|inbox)\/plan\/[^/]+$/.test(p) || /^\/(?:desk|inbox)\/distill\/[^/]+\/(?:approve|dismiss)$/.test(p) ? url : null;
    } catch { return null; }
  };

  // Re-read the exact decision behind a signed link, following only
  // redirects that stay on the decision routes.
  async function getForm(path, signal) {
    let url = path;
    for (let hop = 0; hop < 4; hop++) {
      const res = await window.fetch(url, { headers: { Accept: FORM_MEDIA }, redirect: 'manual', signal, credentials: 'same-origin' });
      if ([301, 302, 303, 307, 308].includes(res.status)) {
        const next = decisionPath(res.headers.get('location') || '');
        if (!next) throw new Error('the decision moved somewhere this page cannot follow');
        url = next.pathname + next.search;
        continue;
      }
      if (res.status === 401) { state.locked = true; throw new Error('session locked'); }
      const type = res.headers.get('content-type') || '';
      if (!res.ok || !type.startsWith(FORM_MEDIA)) {
        let reason = '';
        try { reason = text((await res.json())?.error); } catch { /* not JSON */ }
        throw new Error(reason || 'this decision is no longer open');
      }
      return { view: await res.json(), path: url };
    }
    throw new Error('too many redirects');
  }

  async function postDecision(form, submitter) {
    // A disabled fieldset keeps the passkey ceremony from being edited, but
    // FormData omits disabled controls: enable it only to read the fields.
    const fieldset = form.querySelector('fieldset');
    const was = !!fieldset?.disabled;
    if (fieldset) fieldset.disabled = false;
    const body = new URLSearchParams(submitter ? new FormData(form, submitter) : new FormData(form));
    if (fieldset) fieldset.disabled = was;
    const res = await window.fetch(form.action, { method: 'POST', headers: { Accept: RESULT_MEDIA }, body, redirect: 'manual', credentials: 'same-origin' });
    const outcome = res.headers.get('x-quartermaster-tap-outcome') || '';
    let message = '';
    try { const json = await res.json(); message = text(json?.message || json?.error); } catch { /* not JSON */ }
    if (!res.ok || !['answered', 'approved', 'dismissed'].includes(outcome)) {
      const err = new Error(message || 'no confirmed outcome');
      err.unconfirmed = true;
      throw err;
    }
    return message;
  }

  // The live form behind one answer. Its fields and data attributes are what
  // the shared passkey binder (webauthn.js) signs, so they mirror the
  // standalone confirmation page exactly.
  function decisionForm(view, path, choice, answer, label) {
    const fields = h('fieldset');
    const hidden = (name, value) => fields.append(h('input', { type: 'hidden', name, value: text(value) }));
    if (view.token) hidden('token', view.token);
    if (view.passkey) { hidden('webauthn_challenge_id', ''); hidden('webauthn_assertion', ''); }
    if (answer || choice === 'text') {
      const area = h('textarea', { name: 'text', hidden: true, readonly: true });
      area.value = answer;
      fields.append(area);
    }
    const yes = h('button', { type: 'submit', name: 'choice', value: choice }, `Confirm: ${label}`);
    const no = h('button', { type: 'button', onclick: () => closeStrip() }, 'Cancel');
    fields.append(yes, no);
    const form = h('form', { method: 'post', action: path }, fields);
    if (view.passkey) {
      if (view.kind === 'plan') {
        form.setAttribute('data-webauthn-approval', 'plan');
        form.setAttribute('data-webauthn-digest', text(view.target));
      } else if (view.kind === 'proposal') {
        form.setAttribute('data-webauthn-approval', 'distill');
        form.setAttribute('data-webauthn-proposal-id', text(view.target));
        form.setAttribute('data-webauthn-action', text(view.action || view.choice));
      } else {
        if (view.passkey_card) form.setAttribute('data-passkey-card', '');
        form.setAttribute('data-webauthn-approval', 'tap');
        form.setAttribute('data-webauthn-token', path.split('/tap/')[1] || '');
        form.setAttribute('data-webauthn-choice', text(view.choice));
      }
    }
    return { form, yes };
  }

  // Answer a decision in place: re-read it, then post the one answer the
  // operator confirmed. A passkey session signs that exact answer first.
  async function runAnswer(action, choice, answer) {
    if (state.busy) return;
    const picked = M.choicesFor(action).find((c) => c.number === choice);
    const known = choice === 'text' ? text(action.free_text_path) : text(picked?.path);
    if (!known && !(text(action.id) && (choice === 'text' ? M.takesText(action) : picked))) { toast('That answer has no live link. Refreshing.', 'warn'); void load(true); return; }
    const label = choice === 'text' ? 'your written answer' : M.describeVerb({ verb: 'choose', choice }, action);
    const shell = openStrip({ kind: 'confirm' }, label, ['Esc cancels']);
    if (!shell) return;
    const status = h('div', { class: 'strip-status', role: 'status', 'aria-live': 'polite', text: 'Re-reading the live decision…' });
    const host = h('div');
    shell.append(host, status);
    const prompt = state.prompt;
    const fail = (message) => {
      if (state.prompt !== prompt) return;
      prompt.busy = false;
      prompt.sending = false;
      status.textContent = message;
      status.className = 'strip-status err';
      host.replaceChildren(h('button', { type: 'button', class: 'ghost', onclick: () => closeStrip() }, 'Close ', kbd('Esc')));
      host.firstElementChild.focus();
      void load(true);
    };
    try {
      // The snapshot carries no signed links: mint the one for exactly this
      // answer now, from the live decision.
      let raw = known;
      if (!raw) {
        const minted = await postJSON(`/desk/decisions/${encodeURIComponent(text(action.id))}/link`, { choice });
        if (minted.status === 401) { state.locked = true; throw new Error('session locked'); }
        if (!minted.ok || !minted.body?.path) throw new Error(text(minted.body?.error) || `HTTP ${minted.status}`);
        raw = text(minted.body.path);
      }
      if (state.prompt !== prompt) return;
      const url = decisionPath(raw);
      if (!url) throw new Error('that answer has no live link');
      const got = await getForm(url.pathname + url.search, prompt.abort.signal);
      if (state.prompt !== prompt) return;
      const view = got.view || {};
      if (view.choice_locked && choice !== 'text' && text(view.choice) !== choice) { fail('This decision changed since it was shown. Nothing was sent.'); return; }
      if (view.passkey && !window.PublicKeyCredential) { fail('This browser cannot complete the passkey check, so nothing was sent.'); return; }
      const { form, yes } = decisionForm(view, got.path, choice, answer, label);
      host.replaceChildren(form);
      const send = async (submitter) => {
        if (prompt.sent) return;
        // From here the answer is on its way: it is never sent again, and the
        // strip cannot be closed until the outcome is known.
        prompt.sent = true;
        prompt.sending = true;
        prompt.busy = true;
        form.querySelector('fieldset')?.setAttribute('disabled', '');
        status.textContent = 'Sending…';
        status.className = 'strip-status';
        try {
          const message = await postDecision(form, submitter);
          prompt.sending = false;
          if (state.prompt === prompt) closeStrip(false);
          markDone(action);
          toast(message || 'Recorded.', 'ok');
          // The next decision is already selected: keep going.
          render();
          navList.focus({ preventScroll: true });
          void load(true);
        } catch (err) {
          // Never resend on an unconfirmed outcome: the nonce may be spent.
          fail(`${text(err?.message) || 'No confirmed outcome'}. Nothing will be resent; the decision is being re-read.`);
        }
      };
      if (view.passkey) {
        const panel = {
          signal: prompt.abort.signal,
          setBusy(busy) { prompt.busy = !!busy; form.querySelector('fieldset')?.toggleAttribute('disabled', !!busy); },
          submit: () => send(null),
          refuse: () => fail('The passkey challenge was refused. Nothing was sent.'),
        };
        const bound = view.passkey_card ? window.qmBindMarkedConfirmation?.(form, status, panel) : window.qmBindTapConfirmation?.(form, status, panel);
        if (!bound) { fail('The passkey binder is unavailable, so nothing was sent.'); return; }
      } else {
        form.addEventListener('submit', (e) => { e.preventDefault(); void send(e.submitter || yes); });
      }
      status.textContent = view.passkey ? 'Verify with your passkey to confirm this exact answer.' : 'Sending…';
      yes.focus();
      // The operator already confirmed with Enter on the spelled-out action.
      form.requestSubmit(yes);
    } catch (err) {
      if (err?.name === 'AbortError') return;
      fail(`Could not open this decision: ${text(err?.message) || 'network error'}.`);
    }
  }

  function skip(action) {
    if (!action || M.buildQueue(state.snap, state.later, state.done).length < 2) return;
    const before = state.rows;
    state.later.add(M.actionID(action));
    state.armed = null;
    state.rows = computeRows();
    const order = before.filter((r) => r.type === 'decision');
    const next = order[order.findIndex((r) => r.key === state.sel) + 1] || state.rows.find((r) => r.type === 'decision');
    if (next) state.sel = next.key;
    render();
  }

  // ---- strip: typed input, one at a time, without leaving the page ----

  // Returns null when a strip cannot open: another action is still running.
  function openStrip(prompt, title, keys = []) {
    closeStrip(false);
    if (state.prompt || state.busy) { toast('Wait for the current action to finish.', 'warn'); return null; }
    state.prompt = { ...prompt, abort: new AbortController(), busy: false };
    const inner = h('div', { class: 'strip-inner' }, h('div', { class: 'strip-label' }, h('span', { text: title }), h('span', { class: 'strip-keys', text: keys.join(' · ') })));
    stripEl.replaceChildren(inner);
    stripEl.hidden = false;
    renderHints();
    return inner;
  }
  function closeStrip(refocus = true) {
    if (!state.prompt) return;
    // An answer in flight cannot be abandoned: its outcome decides what happens next.
    if (state.prompt.sending) return;
    if (state.prompt.busy && state.prompt.kind !== 'confirm') return;
    state.prompt.abort?.abort();
    state.prompt = null;
    stripEl.hidden = true;
    stripEl.replaceChildren();
    if (refocus) navList.focus({ preventScroll: true });
    renderHints();
  }

  // A one-field prompt: Enter submits, Escape cancels, errors stay in place.
  function promptLine({ kind, title, value = '', placeholder = '', max = 500, multiline = false, enter = '', busyLabel, submit }) {
    const inner = openStrip({ kind }, title, [enter || (multiline ? 'Enter sends · Shift+Enter new line' : 'Enter saves'), 'Esc cancels']);
    if (!inner) return;
    const field = multiline ? h('textarea', { rows: '3', maxlength: max, placeholder, 'aria-label': title }) : h('input', { type: 'text', maxlength: max, placeholder, 'aria-label': title });
    field.value = value;
    const status = h('div', { class: 'strip-status', role: 'status', 'aria-live': 'polite' });
    inner.append(field, status);
    const prompt = state.prompt;
    const go = async () => {
      const typed = multiline ? field.value.trim() : field.value.replace(/\s+/g, ' ').trim();
      if (!typed) { status.textContent = 'Nothing written yet.'; status.className = 'strip-status err'; return; }
      if (prompt.busy) return;
      prompt.busy = true;
      field.readOnly = true;
      status.textContent = busyLabel;
      status.className = 'strip-status';
      try {
        await submit(typed);
      } catch (err) {
        if (state.prompt !== prompt) return;
        prompt.busy = false;
        field.readOnly = false;
        status.textContent = text(err?.message) || 'network error';
        status.className = 'strip-status err';
        field.focus();
      }
    };
    field.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' && !e.shiftKey && !composing(e)) { e.preventDefault(); void go(); }
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); closeStrip(); }
    });
    field.focus();
    field.select?.();
  }

  function promptNote(task) {
    if (!task) return;
    promptLine({
      kind: 'note', title: `Note on ${task}`, max: 2000, placeholder: 'A note for the worker and the record',
      busyLabel: selfHost() ? 'Verify with your passkey to add the note…' : 'Saving…',
      submit: async (value) => {
        const path = `/desk/tasks/${encodeURIComponent(task)}/note`;
        try { await mutate(path, { text: value }, `${path}/assertion/options`); } catch (err) { throw new Error(`Not saved: ${err.message}`); }
        state.prompt.busy = false;
        closeStrip();
        toast(`Note added to ${task}.`, 'ok');
        wantDetail(task, true);
      },
    });
  }

  const cancelDeadline = (action) => busyWhile('', async () => {
    const res = await postJSON(`/desk/decisions/${encodeURIComponent(text(action.id))}/deadline`, { action: 'cancel' });
    if (res.status === 401) { state.locked = true; throw new Error('session locked'); }
    if (!res.ok) throw new Error(`Deadline not canceled: ${res.body?.error || `HTTP ${res.status}`}`);
    toast('Deadline canceled: this decision waits for you.', 'ok');
    void load(true);
  });

  function promptCreateTask() {
    promptLine({
      kind: 'create', title: 'New task title', max: 200, placeholder: 'What should be built',
      busyLabel: selfHost() ? 'Verify with your passkey to create the task…' : 'Creating…',
      submit: async (title) => {
        const res = await runAction('CREATE_TASK', '', { title }, { label: 'New task', fallback: { draft: `Create a task: ${title}` } });
        state.prompt.busy = false;
        // A null result drafted the request in the chat: leave focus there.
        closeStrip(res !== null);
        if (res?.task) openTask(res.task);
      },
    });
  }

  function promptGlobalLevel() {
    promptLine({
      kind: 'level', title: 'Global autonomy level: 0 up to [autonomy] max, or 8 with a lease ("8 4h")', max: 8,
      busyLabel: selfHost() ? 'Verify with your passkey to set the level…' : 'Setting…',
      submit: async (value) => {
        const want = M.parseGlobalLevel(value);
        if (!want) throw new Error('Give a level 0–8; level 8 takes a lease of 1h, 4h or 8h.');
        const res = await runAction('SET_LEVEL', '', want, { label: `Global level ${want.level}`, fallback: { draft: `Set the global autonomy level to L${want.level}` } });
        state.prompt.busy = false;
        closeStrip(res !== null);
      },
    });
  }

  function promptClose(task) {
    if (!task) return;
    promptLine({
      kind: 'close', title: `Close ${task}? Reason:`, value: 'Dropped from the desk', enter: `Enter closes ${task}`,
      busyLabel: selfHost() ? 'Verify with your passkey to close the task…' : `Closing ${task}…`,
      submit: async (reason) => {
        let res;
        try { res = await mutate('/desk/close', { bead: task, reason }, '/desk/close/assertion/options'); } catch (err) { throw new Error(`Not closed: ${err.message}`); }
        // Closing the task drops the decisions that live on it.
        for (const a of M.buildQueue(state.snap)) if (text(a.task) === task && M.closable(a)) state.done.add(M.actionID(a));
        state.prompt.busy = false;
        closeStrip();
        state.details.delete(task);
        toast(`Closed ${task}.${res.warning ? ` ${res.warning}` : ''}`, res.warning ? 'warn' : 'ok');
        refreshRows();
        render();
        void load(true);
      },
    });
  }

  function promptText(action) {
    if (!M.takesText(action) || state.busy) return;
    promptLine({
      kind: 'text', title: `Your answer for ${action.task}`, multiline: true, max: Number(action.free_text_max) > 0 ? Number(action.free_text_max) : 2000,
      placeholder: 'Answer in your own words', busyLabel: 'Opening the decision…',
      submit: async (value) => { state.prompt.busy = false; await runAnswer(action, 'text', value); },
    });
  }

  // The autonomy dial for one task: how far it may go without asking.
  function promptLevel(task) {
    if (!task) return;
    const cat = menu?.parseAutonomyCatalog?.(catalog());
    if (!cat) { toast('The autonomy levels have not loaded yet.', 'warn'); return; }
    const ctx = menu.parseTaskAutonomy(ctxFor(task));
    const pick = { level: ctx ? ctx.effective_level : cat.global_level, reset: false, lease: '', resume: true };
    const inner = openStrip({ kind: 'level' }, `Autonomy for ${task}`, ['0–9 picks', 'r inherits the global level', 'Enter applies', 'Esc cancels']);
    if (!inner) return;
    const levels = h('div', { class: 'levels', role: 'group', 'aria-label': 'Level' });
    const explain = h('div', { class: 'strip-explain' });
    const extra = h('div', { class: 'levels' });
    const status = h('div', { class: 'strip-status', role: 'status', 'aria-live': 'polite' });
    const box = h('div', { tabindex: '-1' }, levels, explain, extra, status);
    inner.append(box);
    const prompt = state.prompt;
    const resumable = () => !pick.reset && !!ctx && menu.canShowResumeCheckbox(ctx, pick.level, false, cat);
    const paint = () => {
      levels.replaceChildren(...Array.from({ length: 10 }, (_, n) => h('button', {
        type: 'button', 'aria-pressed': !pick.reset && pick.level === n ? 'true' : 'false', class: ctx && ctx.effective_level === n ? 'current' : null,
        title: cat.levels.find((l) => l.level === n)?.title, onclick: () => { pick.level = n; pick.reset = false; paint(); },
      }, `L${n}`)), h('button', { type: 'button', 'aria-pressed': pick.reset ? 'true' : 'false', onclick: () => { pick.reset = true; paint(); } }, 'Inherit'));
      const spec = cat.levels.find((l) => l.level === pick.level);
      explain.textContent = pick.reset
        ? `Removes this task's own level; it follows the global L${cat.global_level}.`
        : [spec ? `L${pick.level} ${spec.title}.` : `L${pick.level}.`, spec && ctx ? menu.explainLevelForTask(spec, ctx, cat) : text(spec?.summary)].filter(Boolean).join(' ');
      const bits = [];
      if (!pick.reset && pick.level >= 8) {
        if (!cat.lease_options.includes(pick.lease)) pick.lease = menu.defaultLeaseForLevel(pick.level, cat);
        for (const opt of cat.lease_options) bits.push(h('button', { type: 'button', 'aria-pressed': pick.lease === opt ? 'true' : 'false', title: 'Lease length ([ and ] change it)', onclick: () => { pick.lease = opt; paint(); } }, opt));
      }
      if (resumable()) bits.push(h('button', { type: 'button', 'aria-pressed': pick.resume ? 'true' : 'false', title: 'Space toggles it', onclick: () => { pick.resume = !pick.resume; paint(); } }, 'Also hand the waiting call to the coordinator'));
      extra.replaceChildren(...bits);
    };
    const apply = async () => {
      if (prompt.busy) return;
      prompt.busy = true;
      status.textContent = selfHost() ? 'Verify with your passkey to change the level…' : 'Saving…';
      status.className = 'strip-status';
      const body = menu.buildAutonomyRequestPayload({ bead: task, action: pick.reset ? 'reset' : 'set', level: pick.level, leaseDuration: pick.lease, resumeCoordinator: resumable() && pick.resume });
      try {
        const res = await mutate('/desk/autonomy', body, '/desk/autonomy/assertion/options');
        prompt.busy = false;
        closeStrip();
        toast(`${text(res.message) || `${task} autonomy updated.`}${res.warning ? ` ${res.warning}` : ''}`, res.warning ? 'warn' : 'ok');
        wantDetail(task, true);
        void load(true);
      } catch (err) {
        if (state.prompt !== prompt) return;
        prompt.busy = false;
        status.textContent = `Not changed: ${text(err?.message) || 'network error'}`;
        status.className = 'strip-status err';
        box.focus();
      }
    };
    box.addEventListener('keydown', (e) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const k = e.key;
      const handled = () => { e.preventDefault(); e.stopPropagation(); };
      if (/^[0-9]$/.test(k)) { handled(); pick.level = Number(k); pick.reset = false; paint(); return; }
      if (k === 'r') { handled(); pick.reset = true; paint(); return; }
      if (k === ' ' && resumable()) { handled(); pick.resume = !pick.resume; paint(); return; }
      if ((k === '[' || k === ']') && !pick.reset && pick.level >= 8) {
        handled();
        const at = cat.lease_options.indexOf(pick.lease) + (k === ']' ? 1 : -1);
        pick.lease = cat.lease_options[Math.max(0, Math.min(cat.lease_options.length - 1, at))];
        paint();
        return;
      }
      if (k === 'Enter') { handled(); void apply(); return; }
      if (k === 'Escape') { handled(); closeStrip(); }
    });
    paint();
    box.focus();
  }

  // ---- other task actions ----

  const prURLFor = (task) => {
    // A task opened from a link has no row: only its own detail names its PR.
    const row = state.peek ? null : currentRow();
    const mine = row && text(row.task) === task ? row : null;
    const prs = list(state.details.get(task)?.data?.execution?.prs);
    return safeURL(mine?.action?.pr_url) || safeURL(mine?.row?.prURL) || safeURL(prs[0]?.url);
  };
  function openPR(task) {
    const url = prURLFor(task);
    if (!url) { toast('No pull request is linked to this task.', 'warn'); return; }
    window.open(url, '_blank', 'noopener,noreferrer');
  }
  async function openSession(task) {
    if (!task) return;
    try {
      const res = await postJSON('/desk/activity/sessions/open', { task });
      if (!res.ok) throw new Error(res.body?.error || `HTTP ${res.status}`);
      toast(text(res.body?.message) || `Opened the session for ${task}.`, 'ok');
    } catch (err) {
      toast(`Could not open the session: ${err.message}`, 'err');
    }
  }
  function copy(value, what) {
    if (!value) return;
    const done = () => toast(`${what} copied.`);
    if (navigator.clipboard?.writeText) navigator.clipboard.writeText(value).then(done, () => toast(`Could not copy the ${what.toLowerCase()}.`, 'err'));
  }
  // `detached` writes to the desk about nothing in particular, whatever is selected.
  function compose(task, draft, detached = false) {
    setZone('chat', { focus: false });
    chat?.focus?.(task || '', draft || '', detached);
  }
  async function markRead() {
    const f = M.feed(state.snap, state.updates, readAt());
    storage.set(READ_KEY, String(f.items.reduce((m, u) => Math.max(m, u.at), Date.now())));
    try { await window.fetch('/desk/catchup/clear', { method: 'POST', credentials: 'same-origin', headers: { Accept: RESULT_MEDIA } }); } catch { /* the local cursor already moved */ }
    toast('Marked as read.', 'ok');
    await load(true);
  }
  function toggleTheme() {
    const rootEl = document.documentElement;
    const dark = rootEl.dataset.theme ? rootEl.dataset.theme === 'dark' : !window.matchMedia?.('(prefers-color-scheme: light)').matches;
    rootEl.dataset.theme = dark ? 'light' : 'dark';
    storage.set(THEME_KEY, rootEl.dataset.theme);
  }
  function nextDecision(delta) {
    if (state.lens !== 'work') setLens('work');
    const items = state.rows.filter((r) => r.type === 'decision');
    if (!items.length) { toast('Nothing needs you.', 'ok'); return; }
    const at = items.findIndex((r) => r.key === state.sel);
    const next = at < 0 ? (delta > 0 ? 0 : items.length - 1) : (at + delta + items.length) % items.length;
    select(items[next].key, { show: true });
  }

  // ---- render: top bar ----

  function renderBar() {
    const s = M.summarize(state.snap, { updates: state.updates, readAt: readAt(), later: state.later, done: state.done });
    const stat = (n, label, cls, title, onclick) => h('button', { type: 'button', class: `stat ${cls}${n ? '' : ' zero'}`, title, onclick }, h('span', { class: 'n', text: n }), label);
    const jump = (group) => () => { if (state.lens !== 'work') setLens('work'); const row = state.rows.find((r) => M.selectable(r) && (r.group === group || (group === 'you' && r.type === 'decision'))); if (row) select(row.key, { show: true }); };
    $('posture').replaceChildren(
      h('span', {
        class: `lvl${s.stopped ? ' stopped' : ''}`,
        title: s.stopped ? 'Autonomy is off everywhere: every task is capped at L2.' : `Global autonomy level${s.cappedBy ? ` (capped by ${s.cappedBy})` : ''}. Steps at or below it run without asking; a task can carry its own level.`,
      }, s.stopped ? 'Stopped' : s.level == null ? 'L?' : `L${s.level}`),
      stat(s.needYou, 'need you', 'you', 'Go to the first decision (n)', jump('you')),
      stat(s.working, 'working', '', 'Agents working', jump('working')),
      stat(s.shipping, 'shipping', '', 'In review, merging or rolling out', jump('shipping')),
      stat(s.waiting, 'waiting', '', 'Waiting on another task or outside', jump('waiting')),
      stat(s.idle, 'idle', '', "Nobody's moving these", jump('idle')),
      stat(s.ranWithoutYou, 'ran without you', 'auto', 'Steps the dial covered since you last cleared (u)', () => setLens('updates')),
      s.parked ? h('span', { class: 'stat zero', title: 'Parked questions: snoozed, or with no agent for a while' }, h('span', { class: 'n', text: s.parked }), 'parked') : null,
    );
    const unread = $('unread');
    unread.hidden = !s.unread;
    unread.textContent = s.unread;
    const tab = $('tab-count');
    tab.hidden = !s.needYou;
    tab.textContent = s.needYou;
    document.title = s.needYou ? `(${s.needYou}) Quartermaster` : 'Quartermaster';
    for (const b of document.querySelectorAll('.lens [data-lens]')) b.setAttribute('aria-selected', b.dataset.lens === state.lens ? 'true' : 'false');
  }

  // ---- render: navigator ----

  let navSig = '';
  let navShown = '';
  function renderNav() {
    const rows = state.rows;
    const sig = JSON.stringify([state.sel, state.peek, state.lens, state.locked, !!state.snap, rows.map((r) => (r.type === 'header' ? [r.key, r.count, r.collapsed]
      : r.type === 'decision' ? [r.key, r.later, r.action.title, r.action.class, r.action.question]
        : r.type === 'task' ? [r.key, r.row.title, M.subline(r.row), r.row.live, r.row.level]
          : [r.key, r.unread, r.text]))]);
    if (sig === navSig) return;
    navSig = sig;
    const out = [];
    let active = '';
    rows.forEach((r, i) => {
      if (r.type === 'header') {
        out.push(h('button', { type: 'button', class: `sec g-${r.group}${r.collapsed ? ' folded' : ''}${r.count ? '' : ' zero'}`, 'aria-expanded': r.collapsed ? 'false' : 'true', title: 'Fold or unfold (z)', onclick: () => toggleFold(r.group) },
          h('span', { class: 'sec-label', text: r.label }), h('span', { class: 'sec-count', text: r.count }), h('span', { class: 'sec-hint', text: r.hint })));
        if (!r.count && !r.collapsed) {
          out.push(h('div', { class: 'empty', text: r.group === 'you' ? (state.filter ? 'No decision matches.' : 'Nothing needs you.') : 'Nothing here.' }));
        }
        return;
      }
      const id = `row-${i}`;
      const selected = r.key === state.sel && !state.peek;
      if (selected) active = id;
      const el = h('div', { class: `row${r.later ? ' later' : ''}${r.unread ? ' unread' : ''}${r.urgent ? ' urgent' : ''}`, id, role: 'option', 'aria-selected': selected ? 'true' : 'false', onclick: () => { setZone('nav', { focus: false }); select(r.key, { show: true }); navList.focus({ preventScroll: true }); } });
      if (r.type === 'decision') {
        const a = r.action;
        el.append(
          h('div', { class: 'row-top' }, h('span', { class: `chip k-${text(a.kind)}`, text: a.kind }), a.class >= 0 ? h('span', { class: 'cls', text: `C${a.class}` }) : null,
            h('span', { class: 'row-title', text: a.title || a.task }), h('span', { class: 'row-end', text: r.later ? 'later' : M.ago(when(a.updated_at)) })),
          h('div', { class: 'row-sub', text: [a.task, firstLine(a.question)].filter(Boolean).join(' · ') }));
      } else if (r.type === 'task') {
        const t = r.row;
        el.append(
          h('div', { class: 'row-top' }, t.state === 'checks failing' ? h('span', { class: 'chip s-bad', text: 'failing' }) : null, h('span', { class: 'row-title', text: t.title }), h('span', { class: 'row-end', text: [t.level, t.age].filter(Boolean).join(' ') })),
          h('div', { class: 'row-sub' }, t.live ? h('span', { class: 'live', text: t.live }) : `${t.id} · ${M.subline(t)}`));
      } else {
        el.append(
          h('div', { class: 'row-top' }, r.kind === 'auto' ? h('span', { class: 'chip auto', text: r.cls ? `C${r.cls}` : 'auto' }) : null, h('span', { class: 'row-title', text: r.text }), h('span', { class: 'row-end', text: r.at ? clock(r.at) : '' })),
          r.task ? h('div', { class: 'row-sub', text: r.task }) : null);
      }
      out.push(el);
    });
    if (!state.snap) out.push(h('div', { class: 'empty', text: state.locked ? 'Session locked.' : 'Loading…' }));
    const top = navList.scrollTop;
    navList.replaceChildren(...out);
    navList.scrollTop = top;
    if (active) navList.setAttribute('aria-activedescendant', active); else navList.removeAttribute('aria-activedescendant');
    if (active && navShown !== state.sel) $(active)?.scrollIntoView({ block: 'nearest' });
    navShown = state.sel;
  }

  // ---- render: focus ----

  const taskChip = (id) => {
    const href = links?.taskHref?.(text(id));
    return href ? h('a', { class: 'task-link', href, 'data-task-link': id, title: 'Open this task here' }, id) : h('span', { class: 'id', text: id });
  };

  function choiceButton({ key, label, desc, tag, tagClass, cls, armed, onclick }) {
    return h('button', { type: 'button', class: `choice${cls ? ` ${cls}` : ''}${armed ? ' armed' : ''}`, 'aria-pressed': armed ? 'true' : 'false', disabled: state.busy, onclick },
      kbd(key), h('span', { class: 'choice-label' }, label, desc ? h('span', { class: 'choice-desc', text: desc }) : null), tag ? h('span', { class: `tag${tagClass ? ` ${tagClass}` : ''}`, text: tag }) : null);
  }

  function decisionCard(action) {
    const queue = state.rows.filter((r) => r.type === 'decision');
    const at = queue.findIndex((r) => r.key === state.sel);
    const ctx = ctxFor(action.task);
    const armed = armedVerb(action);
    const plan = M.delegatePlan(action, ctx, catalog());
    const choices = M.choicesFor(action);
    const card = h('article', { class: `card k-${text(action.kind)}` });
    const expires = when(action.expires);
    card.append(h('div', { class: 'card-meta' },
      h('span', { class: `chip k-${text(action.kind)}`, text: action.kind }),
      action.class >= 0 ? h('span', { class: 'cls', text: `C${action.class}`, title: `Impact class ${action.class}` }) : null,
      taskChip(action.task),
      expires ? h('span', { text: expires > Date.now() ? `expires ${clock(expires)}` : 'expired' }) : null,
      action.deadline ? h('span', { class: 'deadline', text: M.describeDeadline(action.deadline, stamp), title: 'A [decisions] deadline: palette › Cancel the deadline' }) : null,
      h('span', { class: 'pos', text: at >= 0 ? `${at + 1} of ${queue.length}` : '' })));
    card.append(h('h2', { class: 'title', text: action.title || action.task }));
    if (action.question) card.append(linked(h('p', { class: 'question' }), action.question));
    if (action.evidence) card.append(h('p', { class: 'evidence', text: action.evidence }));
    if (ctx?.blocked_summary) card.append(h('p', { class: 'why', text: ctx.blocked_summary }));

    const box = h('div', { class: 'choices' });
    if (plan) {
      box.append(choiceButton({
        key: 'a', cls: 'delegate', tag: 'hands it back', tagClass: 'auto', armed: armed?.verb === 'delegate',
        label: `Let the coordinator decide at L${plan.level}${plan.lease ? ` for ${plan.lease}` : ''}`,
        desc: `Raises ${action.task} to L${plan.level} for its remaining steps${plan.lease ? ' until the lease ends' : ''}. The coordinator re-checks this wait and takes the recommendation.`,
        onclick: () => arm(action, { verb: 'delegate', level: plan.level, lease: plan.lease }),
      }));
    }
    for (const c of choices) {
      box.append(choiceButton({ key: c.key, label: c.label, desc: c.description, tag: c.recommended ? 'Recommended' : '', armed: armed?.verb === 'choose' && text(armed.choice) === c.number, onclick: () => arm(action, { verb: 'choose', choice: c.number }) }));
    }
    if (M.takesText(action)) box.append(choiceButton({ key: 't', label: 'Answer in your own words', onclick: () => promptText(liveAction(action)) }));
    if (box.childNodes.length) card.append(box);
    if (action.command) {
      card.append(h('div', { class: 'run' }, h('code', { text: action.command }), act('Copy', 'Y', () => copy(action.command, 'Command'))));
    }
    if (!box.childNodes.length && action.answer) card.append(h('p', { class: 'evidence', text: action.answer }));

    const effect = armed ? M.describeVerb(armed, action) : '';
    const idle = action.kind === 'run' ? 'Only you can run this. Run it, then the worker carries on.'
      : choices.length ? `Pick an answer: ${choices.map((c) => c.key).join(', ')}, then Enter.`
        : M.takesText(action) ? 'Press t to answer in your own words.' : 'Tell the desk how to proceed (c).';
    card.append(h('div', { class: `armed-bar${effect ? '' : ' none'}` },
      h('span', { class: 'effect', text: effect || idle }),
      effect ? h('button', { type: 'button', class: 'primary', disabled: state.busy, title: selfHost() ? 'Your passkey confirms it' : null, onclick: () => { const a = liveAction(action); if (a) void confirmVerb(a, armedVerb(a)); } }, 'Confirm ', kbd('↵')) : null));

    const acts = h('div', { class: 'actions' });
    if (queue.length > 1) acts.append(act('Skip for now', 's', () => skip(action)));
    acts.append(act('Ask the desk', 'c', () => compose(action.task)));
    if (prURLFor(action.task)) acts.append(act('PR ↗', 'o', () => openPR(action.task)));
    if (M.closable(action)) acts.append(act('Close task', 'x', () => promptClose(action.task), 'danger'));
    card.append(acts);
    if (action.details) {
      const more = h('details', { class: 'more', open: state.full, ontoggle: (e) => { state.full = e.currentTarget.open; } });
      more.append(h('summary', {}, 'Full context ', kbd('f')), linked(h('div', { class: 'pre' }), action.details));
      card.append(more);
    }
    return card;
  }

  const section = (title, ...kids) => h('section', { class: 'section' }, h('h3', { text: title }), kids);
  const fact = (dl, label, value) => { if (value) dl.append(h('dt', { text: label }), h('dd', {}, value)); };
  const relList = (items) => h('ul', { class: 'rel' }, items.map(([kind, t]) => h('li', {}, h('span', { class: 'rel-kind', text: kind }), taskChip(t.id), h('span', { class: 'rel-title', text: [t.status, t.title].filter(Boolean).join(' · ') }))));

  function taskDetail(id, underDecision) {
    const out = [];
    const entry = state.details.get(id);
    const d = entry?.data;
    if (!d) {
      if (entry?.error === 'none') { if (!underDecision) out.push(h('p', { class: 'loading', text: `${id} has no task record.` })); return out; }
      out.push(h('p', { class: 'loading', text: entry?.error ? `Could not load ${id}: ${entry.error}` : `Loading ${id}…` }));
      return out;
    }
    const t = d.task || {};
    const x = d.execution || {};
    const auto = d.autonomy || null;
    const live = M.sessionsByTask(state.sessions)[id];
    const closed = text(t.status) === 'closed';
    out.push(h('div', { class: 'task-head' },
      taskChip(id), h('span', { class: `chip${closed ? '' : ' k-plan'}`, text: text(t.status).replace('_', ' ') }),
      Number.isInteger(t.priority) ? h('span', { class: 'cls', text: `P${t.priority}` }) : null,
      t.issue_type ? h('span', { text: t.issue_type }) : null,
      t.repo ? h('span', { text: t.repo }) : null,
      auto ? h('span', { class: 'chip auto', title: 'Autonomy for this task (l changes it)', text: text(auto.mark) || `L${auto.effective_level}` }) : null,
      list(t.labels).filter((l) => !/^(repo|autonomy):/.test(l)).map((l) => h('span', { class: 'chip', text: l }))));
    if (!underDecision) out.push(h('h2', { class: 'title', text: t.title || id }));
    const banner = auto && menu ? menu.buildTaskBanner(menu.parseTaskAutonomy(auto), menu.parseAutonomyCatalog(catalog() || d.autonomy_catalog)) : null;
    if (banner) out.push(h('div', { class: `banner tone-${banner.tone}`, text: banner.text }));
    for (const w of list(d.warnings)) out.push(h('div', { class: 'banner tone-warn', text: w }));

    const acts = h('div', { class: 'actions' });
    if (!underDecision) acts.append(act('Ask the desk', 'c', () => compose(id)));
    if (d.can_add_note) acts.append(act('Note', 'e', () => promptNote(id)));
    if (auto) acts.append(act('Level', 'l', () => promptLevel(id)));
    if (x.has_worker) acts.append(act('Nudge', 'b', () => compose(id, chat?.NUDGE_DRAFT)), act('Open session', 'O', () => void openSession(id)));
    if (!underDecision && prURLFor(id)) acts.append(act('PR ↗', 'o', () => openPR(id)));
    acts.append(act('Copy ID', 'y', () => copy(id, 'Task ID')));
    if (d.can_close && !underDecision) acts.append(act('Close task', 'x', () => promptClose(id), 'danger'));
    out.push(acts);

    const now = h('dl', { class: 'facts' });
    fact(now, 'State', [x.group, x.stage, x.waiting && `waiting on ${x.waiting}`, x.gate && `gate ${x.gate}`, x.rolling_out && 'rolling out', x.stale && 'stale'].filter(Boolean).join(' · '));
    fact(now, 'Worker', x.has_worker || x.agent_kind ? [x.agent_kind, x.agent_status, x.worker_model, x.agent_host, x.agent_backend].filter(Boolean).join(' · ') : '');
    fact(now, 'Doing', live && live.state === 'working' ? (live.summary || live.tool) : text(x.worker_summary));
    fact(now, 'Quota', text(x.quota_wait?.label));
    fact(now, 'Progress', t.child_progress ? text(t.child_progress.label) || `${t.child_progress.done}/${t.child_progress.total}` : '');
    fact(now, 'Assignee', text(t.assignee));
    fact(now, 'Updated', [t.age && `${t.age} ago`, stamp(when(t.updated_at))].filter(Boolean).join(' · '));
    fact(now, 'Opened', [t.open_age, stamp(when(t.created_at))].filter(Boolean).join(' · '));
    fact(now, 'Closed', closed ? [stamp(when(t.closed_at)), t.close_reason].filter(Boolean).join(' · ') : '');
    if (now.childNodes.length) out.push(section('Now', now));

    const prs = list(x.prs);
    if (prs.length) {
      out.push(section('Pull requests', prs.map((p) => {
        const url = safeURL(p.url);
        const name = `#${p.number || '?'} ${text(p.title || p.name)}`.trim();
        return h('div', { class: 'pr' }, url ? h('a', { href: url, target: '_blank', rel: 'noopener noreferrer' }, `${name} ↗`) : h('span', { text: name }),
          h('span', { class: 'pr-sub', text: [p.draft ? 'draft' : p.state, p.checks_summary, list(p.checks_failing).length ? `failing: ${p.checks_failing.join(', ')}` : '', p.review_state || p.review_decision, p.auto_merge ? 'auto-merge on' : '', p.short_sha].filter(Boolean).join(' · ') }));
      })));
    }
    const r = d.relations || {};
    const rel = [
      ...(r.parent ? [['parent', r.parent]] : []),
      ...list(r.blocked_by).map((v) => ['blocked by', v]), ...list(r.blocks).map((v) => ['blocks', v]),
      ...list(r.children).map((v) => ['child', v]), ...list(r.related).map((v) => ['related', v]),
    ].filter(([, v]) => v?.id);
    if (rel.length) out.push(section('Related tasks', relList(rel)));
    for (const p of list(d.pending_plans)) {
      out.push(section(`Plan ${text(p.short_digest)} · C${p.class} · ${text(p.status)}`, p.why ? h('p', { class: 'evidence', text: p.why }) : null,
        h('ol', { class: 'md-ol' }, list(p.steps).map((s) => h('li', { text: [s.op, s.target, s.text, s.iac?.summary].filter(Boolean).join(' ') })))));
    }
    const dlg = list(d.delegations);
    if (dlg.length) out.push(section('Delegations', dlg.map((g) => h('div', { class: 'pr' }, h('span', { class: 'id', text: g.id }), h('span', { class: 'chip', text: g.state }), h('span', { class: 'pr-sub', text: firstLine(g.summary || g.error || g.goal) })))));
    const miles = list(d.milestones);
    if (miles.length) out.push(section('Milestones', h('ul', { class: 'rel' }, miles.slice(-8).reverse().map((m) => h('li', {}, h('span', { class: 'rel-kind', text: text(m.phase) || 'milestone' }), h('span', { class: 'rel-title', text: [m.status, m.summary].filter(Boolean).join(' · ') }))))));
    if (t.description) out.push(section('Description', mdBlock(t.description)));
    if (t.acceptance_criteria) out.push(section('Acceptance', mdBlock(t.acceptance_criteria)));
    if (t.design) out.push(section('Design', mdBlock(t.design)));
    const notes = list(d.notes);
    if (notes.length) {
      const shown = notes.slice(-40).reverse();
      out.push(section(`Notes · ${notes.length}${notes.length > shown.length ? ` (latest ${shown.length})` : ''}`, h('ul', { class: 'notes' }, shown.map((n) => {
        const body = text(n.body);
        const cls = /^AUTO:/.test(body) ? ' auto' : /^NOTE \[/.test(body) ? ' human' : '';
        return h('li', { class: `note-item${cls}` }, h('div', { class: 'note-meta', text: [n.actor, stamp(when(n.created_at))].filter(Boolean).join(' · ') }), mdBlock(body));
      }))));
    }
    return out;
  }

  function hero() {
    if (state.locked) {
      return h('div', { class: 'hero' }, h('h2', { text: 'Session locked' }), h('p', { text: 'Unlock with your passkey to carry on. Nothing you typed is lost.' }),
        h('p', {}, h('button', { type: 'button', class: 'primary', onclick: () => window.location.reload() }, 'Unlock')));
    }
    if (!state.snap) return h('p', { class: 'loading', text: state.online ? 'Loading…' : 'Could not reach the desk. Retrying…' });
    const s = M.summarize(state.snap, { updates: state.updates, readAt: readAt(), later: state.later, done: state.done });
    const moving = [s.working && `${s.working} working`, s.shipping && `${s.shipping} shipping`, s.waiting && `${s.waiting} waiting`, s.idle && `${s.idle} idle`].filter(Boolean).join(' · ');
    return h('div', { class: 'hero' },
      s.needYou ? null : h('span', { class: 'big', text: '✓', 'aria-hidden': 'true' }),
      h('h2', { text: s.needYou ? `${s.needYou} ${s.needYou === 1 ? 'call needs' : 'calls need'} you` : 'Nothing needs you' }),
      h('p', { text: moving || 'No open tasks.' }),
      s.ranWithoutYou ? h('p', { text: `${s.ranWithoutYou} ${s.ranWithoutYou === 1 ? 'step' : 'steps'} ran without you.` }) : null,
      h('p', {}, kbd('j'), ' ', kbd('k'), ' move · ', kbd('n'), ' next decision · ', kbd('c'), ' tell the desk · ', kbd('?'), ' all keys'));
  }

  let focusSig = '';
  let focusShown = '';
  function renderFocus() {
    const row = state.peek ? null : currentRow();
    const action = row?.type === 'decision' ? row.action : null;
    const task = focusTask();
    const entry = task ? state.details.get(task) : null;
    const shown = state.peek ? `peek:${state.peek}` : text(row?.key);
    const live = task ? M.sessionsByTask(state.sessions)[task] : null;
    const sig = JSON.stringify([
      shown, state.locked, state.busy, state.full, !!state.snap, state.online,
      action ? [M.actionID(action), action.title, action.question, action.evidence, action.details, action.command, action.answer, action.expires, M.choicesFor(action).map((c) => [c.number, c.label, c.description, c.recommended]), armedVerb(action), ctxFor(action.task), M.takesText(action)] : null,
      row?.type === 'event' ? row.raw : null,
      entry ? [entry.sig, entry.error, entry.loading && !entry.data] : null,
      live ? [live.state, live.summary, live.tool] : null,
      shown ? null : M.summarize(state.snap, { updates: state.updates, readAt: readAt(), later: state.later, done: state.done }),
      state.rows.filter((r) => r.type === 'decision').length,
    ]);
    if (sig === focusSig) return;
    focusSig = sig;
    const inner = h('div', { class: 'focus-inner' });
    if (state.locked || (!row && !state.peek)) inner.append(hero());
    else {
      if (action) inner.append(decisionCard(action));
      if (row?.type === 'event') inner.append(h('article', { class: 'card' }, h('div', { class: 'card-meta' }, h('span', { class: `chip${row.kind === 'auto' ? ' auto' : ''}`, text: row.kind === 'auto' ? 'ran without you' : row.kind === 'answered' ? 'answered' : row.kind === 'change' ? 'changed' : 'update' }), row.cls ? h('span', { class: 'cls', text: `C${row.cls}` }) : null, row.at ? h('span', { text: stamp(row.at) }) : null), linked(h('p', { class: 'question' }), row.text)));
      if (task) inner.append(...taskDetail(task, !!action));
    }
    const top = focusShown === shown ? focusEl.scrollTop : 0;
    focusShown = shown;
    focusEl.replaceChildren(inner);
    focusEl.scrollTop = top;
  }

  // ---- render: hints ----

  function renderHints() {
    const hint = (keys, label) => h('span', {}, keys.map((k) => kbd(k)), label);
    const out = [];
    const action = currentAction();
    if (state.prompt) out.push(hint(['↵'], 'submit'), hint(['Esc'], 'cancel'));
    else if (document.activeElement?.id === 'chat-input') out.push(hint(['↵'], 'send'), hint(['Shift ↵'], 'new line'), hint(['↑'], 'pick a message to reply to'), hint(['Esc'], 'back'));
    else if (state.zone === 'chat') out.push(hint(['j', 'k'], 'message'), hint(['r'], 'reply'), hint(['y'], 'copy'), hint(['c'], 'write'), hint(['Esc'], 'back to the list'));
    else if (action) {
      out.push(hint(['↵'], 'confirm'), hint(['1', '…'], 'pick'));
      if (M.delegatePlan(action, ctxFor(action.task), catalog())) out.push(hint(['a'], 'hand it back'));
      if (M.takesText(action)) out.push(hint(['t'], 'write'));
      out.push(hint(['s'], 'skip'), hint(['x'], 'close task'), hint(['e'], 'note'), hint(['l'], 'level'), hint(['c'], 'ask the desk'));
    } else if (focusTask()) out.push(hint(['e'], 'note'), hint(['l'], 'level'), hint(['x'], 'close'), hint(['b'], 'nudge'), hint(['O'], 'session'), hint(['c'], 'ask the desk'), hint(['n'], 'next decision'));
    else out.push(hint(['j', 'k'], 'move'), hint(['n'], 'next decision'), hint(['c'], 'tell the desk'));
    out.push(hint(['m'], 'messages'), hint(['Ctrl K'], 'commands'), hint(['?'], 'keys'));
    $('hints').replaceChildren(...out);
  }

  let renderQueued = false;
  const scheduleRender = () => { if (renderQueued) return; renderQueued = true; window.requestAnimationFrame(() => { renderQueued = false; render(); }); };
  function render() {
    refreshRows();
    const shown = focusTask();
    if (shown && !state.details.has(shown)) wantDetail(shown);
    renderBar();
    renderNav();
    renderFocus();
    renderHints();
    chat?.setContext?.(focusTask() && links?.isValidTaskId?.(focusTask()) && state.details.get(focusTask())?.error !== 'none' ? focusTask() : '');
  }

  // ---- command palette: every operation, by name ----

  function commands() {
    const out = [];
    const add = (title, run, keys = '', keywords = '') => out.push({ title, run, keys, keywords });
    const action = currentAction();
    const task = focusTask();
    if (action) {
      const armed = armedVerb(action);
      if (armed) add(`Confirm: ${M.describeVerb(armed, action)}`, () => void confirmVerb(action, armed), '↵');
      const plan = M.delegatePlan(action, ctxFor(action.task), catalog());
      if (plan) add(`Hand back: let the coordinator decide ${action.task} at L${plan.level}`, () => arm(action, { verb: 'delegate', level: plan.level, lease: plan.lease }), 'a', 'delegate let it decide');
      for (const c of M.choicesFor(action)) add(`Pick ${c.key}. ${c.label}`, () => arm(action, { verb: 'choose', choice: c.number }), c.key, 'answer choose');
      if (M.takesText(action)) add('Answer in your own words', () => promptText(action), 't', 'free text write');
      if (action.command) add('Copy the command to run', () => copy(action.command, 'Command'), 'Y');
      add('Skip this decision for now', () => skip(action), 's', 'later');
      if (action.deadline && action.id) add('Cancel the deadline on this decision', () => void cancelDeadline(action), '', 'timeout default keep waiting');
    }
    if (task) {
      add(`Ask the desk about ${task}`, () => compose(task), 'c', 'chat message');
      add(`Add a note to ${task}`, () => promptNote(task), 'e');
      add(`Set the autonomy level for ${task}`, () => promptLevel(task), 'l', 'dial');
      add(`Nudge ${task}`, () => compose(task, chat?.NUDGE_DRAFT), 'b', 'resume stalled');
      add(`Stop the worker on ${task}`, () => void busyWhile(selfHost() ? 'Verify with your passkey…' : '', () => runAction('STOP', task, {}, { label: `Stop ${task}`, fallback: { task, draft: `${task}: stop the worker` } })), '', 'halt exit');
      add(`Resume ${task}`, () => void busyWhile(selfHost() ? 'Verify with your passkey…' : '', () => runAction('RESUME', task, {}, { label: `Resume ${task}`, fallback: { task, draft: `${task}: resume` } })), '', 'restart worker');
      add(`Open the worker session for ${task}`, () => void openSession(task), 'O', 'pane herdr');
      if (prURLFor(task)) add(`Open the pull request for ${task}`, () => openPR(task), 'o', 'github');
      add(`Close ${task}`, () => promptClose(task), 'x');
      add(`Copy ${task}`, () => copy(task, 'Task ID'), 'y');
    }
    add('Go to the next decision', () => nextDecision(1), 'n', 'needs you queue');
    add('Reply to the desk\'s last message', () => { setZone('chat', { focus: false }); chat?.replyLast?.(); }, 'r');
    add('Browse messages', () => { setZone('chat', { focus: false }); chat?.enterLog?.(); }, 'm', 'chat history');
    add('New task', () => promptCreateTask(), '', 'create start work');
    add('Desk status', () => void chat?.send?.('status'), '', 'overview');
    // Proposals are not in the queue unless [distill] decisions puts them
    // there; this is the page's way to them otherwise.
    const proposals = list(state.snap?.proposals).length;
    if (proposals && !M.buildQueue(state.snap).some((a) => text(a.kind) === 'proposal')) add(`Review distillation proposals (${proposals}, asks the desk)`, () => compose('', 'List the pending distill proposals (quartermaster distill list) and what each one would change.', true), '', 'distill suggestions');
    add('Set the global autonomy level', () => promptGlobalLevel(), '', 'dial');
    add('Stop autonomy everywhere', () => void busyWhile(selfHost() ? 'Verify with your passkey…' : '', () => runAction('AUTONOMY_OFF', '', {}, { label: 'Autonomy off', fallback: { draft: 'Turn autonomy off everywhere (quartermaster autonomy off).' } })), '', 'halt pause');
    add('Turn autonomy back on', () => void busyWhile(selfHost() ? 'Verify with your passkey…' : '', () => runAction('AUTONOMY_ON', '', {}, { label: 'Autonomy on', fallback: { draft: 'Turn autonomy back on (quartermaster autonomy on).' } })), '', 'resume');
    add('Show work', () => setLens('work'), 'w');
    if (state.collapsed.size) add('Unfold every section', () => { state.collapsed.clear(); storage.set(FOLD_KEY, ''); render(); }, '', 'expand');
    add('Show updates', () => setLens('updates'), 'u', 'ran without you changes feed');
    add('Mark updates as read', () => void markRead(), 'U', 'caught up clear');
    add('Start a new desk context', () => void chat?.rotate?.(), '', 'rotate session');
    add('Refresh now', () => void load(true), 'R');
    add('Switch light and dark', toggleTheme, '', 'theme');
    add('Keyboard shortcuts', openHelp, '?', 'help');
    if ($('qm-lock-btn')) add('Lock this session', () => $('qm-lock-btn').click(), '', 'passkey sign out');
    const seen = new Set();
    for (const r of M.navRows({ snap: state.snap, sessions: state.sessions, later: state.later, done: state.done })) {
      if (!M.selectable(r) || !r.task || seen.has(r.task)) continue;
      seen.add(r.task);
      add(`Go to ${r.task}: ${r.type === 'decision' ? r.action.title : r.row.title}`, () => openTask(r.task), '', 'task open');
    }
    return out;
  }

  const palette = { dialog: $('palette'), input: $('palette-input'), list: $('palette-list'), items: [], at: 0 };
  function renderPalette() {
    const q = palette.input.value.trim();
    palette.items = M.rankCommands(commands(), q, 14);
    if (q) palette.items.push({ title: `Tell the desk: ${q}`, run: () => void chat?.send?.(q), keys: '' });
    palette.at = Math.max(0, Math.min(palette.at, palette.items.length - 1));
    palette.list.replaceChildren(...(palette.items.length ? palette.items.map((c, i) => h('button', { type: 'button', class: 'cmd', role: 'option', 'aria-selected': i === palette.at ? 'true' : 'false', onclick: () => runPalette(i) },
      h('span', { class: 'cmd-title', text: c.title }), c.keys ? kbd(c.keys) : null)) : [h('div', { class: 'cmd-none', text: 'No command matches.' })]));
    palette.list.children[palette.at]?.scrollIntoView({ block: 'nearest' });
  }
  function runPalette(i) {
    const cmd = palette.items[i];
    palette.dialog.close();
    if (cmd) cmd.run();
  }
  function openPalette() {
    if (palette.dialog.open) { palette.dialog.close(); return; }
    document.querySelector('dialog[open]')?.close();
    palette.input.value = '';
    palette.at = 0;
    palette.dialog.showModal();
    renderPalette();
    palette.input.focus();
  }
  palette.input.addEventListener('input', () => { palette.at = 0; renderPalette(); });
  palette.input.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown' || (e.ctrlKey && e.key === 'n')) { e.preventDefault(); palette.at = Math.min(palette.items.length - 1, palette.at + 1); renderPalette(); }
    if (e.key === 'ArrowUp' || (e.ctrlKey && e.key === 'p')) { e.preventDefault(); palette.at = Math.max(0, palette.at - 1); renderPalette(); }
    if (e.key === 'Enter' && !composing(e)) { e.preventDefault(); runPalette(palette.at); }
  });
  palette.dialog.addEventListener('click', (e) => { if (e.target === palette.dialog) palette.dialog.close(); });

  // ---- keyboard ----

  const KEYS = [
    ['Move', [['j / k', 'Next / previous row'], ['J / K', 'Next / previous section'], ['g / G', 'First / last row'], ['n / N', 'Next / previous decision'], ['z', 'Fold the section'], ['w / u', 'Work / updates'], ['/', 'Filter the list'], ['Space', 'Scroll the detail'], ['Esc', 'Back out one step']]],
    ['Decide', [['Enter', 'Confirm the highlighted action'], ['1 – 9', 'Pick that answer'], ['a', 'Hand it back to the coordinator'], ['t', 'Answer in your own words'], ['s', 'Skip for now'], ['f', 'Full context'], ['Y', 'Copy the command to run']]],
    ['Task', [['e', 'Add a note'], ['l', 'Autonomy level'], ['x', 'Close the task'], ['b', 'Nudge the worker'], ['O', 'Open the worker session'], ['o', 'Open the pull request'], ['y', 'Copy the task ID']]],
    ['Desk chat', [['c', 'Write to the desk about the selection'], ['r', 'Reply to a message'], ['m', 'Browse messages'], ['↑ / Alt ↑ ↓', 'Choose the message to reply to, from the box'], ['Enter', 'Send'], ['Shift Enter', 'New line']]],
    ['Everything else', [['Ctrl K', 'Every command, by name'], ['U', 'Mark updates as read'], ['R', 'Refresh now'], ['?', 'This list']]],
  ];
  function openHelp() {
    const dialog = $('help');
    $('help-body').replaceChildren(...KEYS.map(([title, rows]) => h('div', { class: 'help-group' }, h('h4', { text: title }),
      rows.map(([keys, label]) => h('div', { class: 'help-row' }, h('span', { text: label }), h('span', { class: 'keys' }, keys.split(' / ').map((k, i) => [i ? ' ' : null, kbd(k)])))))));
    if (!dialog.open) dialog.showModal();
  }
  $('help-close').addEventListener('click', () => $('help').close());
  $('help').addEventListener('click', (e) => { if (e.target === $('help')) $('help').close(); });

  function navKey(e, k) {
    const row = currentRow();
    const action = currentAction();
    const task = focusTask();
    const move = (key) => { if (key) select(key); };
    switch (k) {
      case 'j': case 'ArrowDown': move(M.moveSelection(state.rows, state.peek ? '' : state.sel, 1)); return true;
      case 'k': case 'ArrowUp': move(M.moveSelection(state.rows, state.peek ? '' : state.sel, -1)); return true;
      case 'J': move(M.moveSection(state.rows, state.sel, 1)); return true;
      case 'K': move(M.moveSection(state.rows, state.sel, -1)); return true;
      case 'g': move(state.rows.find(M.selectable)?.key); return true;
      case 'G': move(state.rows.filter(M.selectable).pop()?.key); return true;
      case 'z': toggleFold(row?.type === 'decision' ? 'you' : row?.group || row?.kind); return true;
      case ' ': focusEl.scrollBy({ top: (e.shiftKey ? -0.8 : 0.8) * focusEl.clientHeight, behavior: 'smooth' }); return true;
      case 'e': if (task) promptNote(task); return true;
      case 'l': if (task) promptLevel(task); return true;
      case 'x': if (task) promptClose(task); return true;
      case 'b': if (task) compose(task, chat?.NUDGE_DRAFT); return true;
      case 'o': if (task) openPR(task); return true;
      case 'O': if (task) void openSession(task); return true;
      case 'y': if (task) copy(task, 'Task ID'); return true;
      case 'Enter':
        if (action) { const armed = armedVerb(action); if (armed) void confirmVerb(action, armed); else toast('Pick an answer first.', 'warn'); } else if (row && narrow(759)) setPane('focus');
        return true;
      default:
    }
    if (!action) return false;
    if (/^[1-9]$/.test(k)) {
      const c = M.choicesFor(action).find((x) => x.key === k);
      if (c) arm(action, { verb: 'choose', choice: c.number });
      return true;
    }
    switch (k) {
      case 'a': {
        const plan = M.delegatePlan(action, ctxFor(action.task), catalog());
        if (plan) arm(action, { verb: 'delegate', level: plan.level, lease: plan.lease });
        else toast('This one cannot be handed back: it needs your own answer.', 'warn');
        return true;
      }
      case 't': if (M.takesText(action)) promptText(action); else toast('This decision takes one of its listed answers.', 'warn'); return true;
      case 's': skip(action); return true;
      case 'f': state.full = !state.full; focusSig = ''; renderFocus(); return true;
      case 'Y': if (action.command) copy(action.command, 'Command'); return true;
      default: return false;
    }
  }

  document.addEventListener('keydown', (e) => {
    if (e.defaultPrevented || composing(e)) return;
    const mod = e.metaKey || e.ctrlKey;
    if (mod && !e.altKey && !e.shiftKey && e.key.toLowerCase() === 'k') { e.preventDefault(); openPalette(); return; }
    if (document.querySelector('dialog[open]')) return;
    const t = e.target;
    const typing = t?.tagName === 'INPUT' || t?.tagName === 'TEXTAREA' || t?.tagName === 'SELECT' || t?.isContentEditable;
    if (typing || mod || e.altKey) return;
    const k = e.key;
    if (state.prompt) { if (k === 'Escape') { e.preventDefault(); closeStrip(); } return; }
    if (e.repeat && !['j', 'k', 'ArrowDown', 'ArrowUp', ' '].includes(k)) return;
    // Enter on a focused control keeps its own meaning.
    if ((k === 'Enter' || k === ' ') && t?.closest?.('button,a,summary,select')) return;
    const handled = () => e.preventDefault();
    if (k === 'Escape') {
      handled();
      if (state.zone === 'chat') setZone('nav');
      else if (state.armed) { state.armed = null; render(); } else if (state.filter) { state.filter = ''; filterEl.value = ''; render(); } else clearSelection();
      return;
    }
    if (k === '?') { handled(); openHelp(); return; }
    if (state.zone === 'chat' && chat?.key?.(e)) { handled(); return; }
    switch (k) {
      case 'c': handled(); compose(focusTask()); return;
      case 'r': handled(); setZone('chat', { focus: false }); chat?.replyLast?.(); return;
      case 'm': handled(); setZone('chat', { focus: false }); chat?.enterLog?.(); return;
      case 'w': handled(); setLens('work'); return;
      case 'u': handled(); setLens('updates'); return;
      case 'U': handled(); void markRead(); return;
      case 'R': handled(); void load(true); void loadUpdates(); toast('Refreshing…'); return;
      case 'n': handled(); nextDecision(1); return;
      case 'N': handled(); nextDecision(-1); return;
      case '/': handled(); setZone('nav', { focus: false }); if (narrow(759)) setPane('nav'); filterEl.focus(); filterEl.select(); return;
      default:
    }
    if (state.zone === 'chat') return;
    if (navKey(e, k)) handled();
  });

  // ---- pointer and form wiring ----

  filterEl.addEventListener('input', () => { state.filter = filterEl.value; render(); });
  filterEl.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); if (filterEl.value) { filterEl.value = ''; state.filter = ''; render(); } navList.focus({ preventScroll: true }); }
    if (e.key === 'Enter' || e.key === 'ArrowDown') { e.preventDefault(); navList.focus({ preventScroll: true }); if (!currentRow()) { const first = state.rows.find(M.selectable); if (first) select(first.key); } }
  });
  document.querySelector('.lens')?.addEventListener('click', (e) => { const b = e.target.closest?.('[data-lens]'); if (b) setLens(b.dataset.lens); });
  $('tabs').addEventListener('click', (e) => {
    const b = e.target.closest?.('[data-pane]');
    if (!b) return;
    if (b.dataset.pane === 'chat') setZone('chat', { focus: false }); else { setZone('nav', { focus: false }); setPane(b.dataset.pane); }
  });
  $('btn-palette').addEventListener('click', openPalette);
  $('btn-help').addEventListener('click', openHelp);
  navList.addEventListener('focus', () => { if (state.zone !== 'nav') setZone('nav', { focus: false }); });
  for (const type of ['focus', 'blur']) $('chat-input').addEventListener(type, () => window.setTimeout(renderHints, 0));
  // A click on a control in the focus pane should not strand the keyboard there.
  focusEl.addEventListener('click', (e) => {
    if (e.target.closest?.('button') && !state.prompt && !document.querySelector('dialog[open]')) navList.focus({ preventScroll: true });
  });

  // Task links open the task here; a modified click still opens its own page.
  const taskFromHref = (href) => { const m = text(href).match(/^\/desk\/tasks\/([^/?#]+)$/); try { return m ? decodeURIComponent(m[1]) : ''; } catch { return ''; } };
  document.addEventListener('click', (e) => {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    const a = e.target.closest?.('a[href]');
    if (!a) return;
    const id = a.getAttribute('data-task-link') || taskFromHref(a.getAttribute('href'));
    if (!id || !links?.isValidTaskId?.(id)) return;
    e.preventDefault();
    e.stopPropagation();
    if (document.querySelector('dialog[open]')) document.querySelector('dialog[open]').close();
    openTask(id);
  }, true);

  chat?.setHooks?.({
    zone: (z) => { if (state.zone !== z) { state.zone = z; document.body.dataset.zone = z; renderHints(); } },
    leave: () => setZone('nav'),
    turnEnd: () => window.setTimeout(() => void load(true), 600),
    toast,
    status: () => {},
  });

  // A task page's "Ask Desk" and "Nudge" links land here as /desk?ask=<id>.
  function applyAskParam() {
    const loc = window.location;
    if (!links?.extractAskQueryParams || !loc?.search) return;
    const { askId, action } = links.extractAskQueryParams(loc.search);
    if (!askId) return;
    try { window.history.replaceState(null, '', links.stripAskQueryParams(loc)); } catch { /* keep the URL */ }
    state.peek = askId;
    wantDetail(askId);
    compose(askId, action === 'nudge' ? chat?.NUDGE_DRAFT : '');
  }

  const theme = storage.get(THEME_KEY);
  if (theme === 'light' || theme === 'dark') document.documentElement.dataset.theme = theme;
  document.body.dataset.lens = state.lens;
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) { sessionsES?.close(); sessionsES = null; disconnectChanges(); return; }
    void load();
    void loadUpdates();
    connectSessions();
    connectChanges();
  });
  window.setInterval(() => {
    if (document.hidden) return;
    const now = Date.now();
    // A connection that died without an error (a phone that changed
    // networks) still looks open. The server pings a quiet stream, so one
    // that has said nothing is down: poll at the usual rate and reopen it.
    if (changeES && live && M.streamSilent({ now, lastAt: lastStreamAt })) { disconnectChanges(); connectChanges(); }
    const every = M.pollEvery(live);
    if (!state.busy && !state.prompt?.busy && M.pollDue({ now, lastAt: lastLoadAt, every: every.snapshot })) void load();
    if (M.pollDue({ now, lastAt: lastUpdatesAt, every: every.updates })) void loadUpdates();
  }, POLL_TICK_MS);
  window.qmDeskApp = { state, openTask, select, load };

  applyAskParam();
  render();
  if (state.zone === 'nav' && document.activeElement === document.body) navList.focus({ preventScroll: true });
  void load(true);
  void loadUpdates();
  connectSessions();
  connectChanges();
})();
