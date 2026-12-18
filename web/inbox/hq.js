(() => {
  if (typeof window === 'undefined' || typeof document === 'undefined') return;

  // Desk HQ: one page for the operator's three jobs.
  //   Decide  — everything only a human can do, one at a time, keyboard first.
  //   Work    — every open task on one line, grouped by whose move it is.
  //   Updates — what changed and what ran without you, behind one read cursor.
  // All state comes from /desk.json and the task-updates feed; every answer
  // goes through the existing signed decision routes and passkey binder.

  const READ_KEY = 'qm_hq_read_at_v1';
  const CLIENT_KEY = 'qm_hq_client_v1';
  const VIEW_KEY = 'qm_hq_view_v1';
  const RESULT_MEDIA = 'application/vnd.quartermaster.backlog-result+json';
  const POLL_MS = 20000;
  const UPDATES_POLL_MS = 60000;

  const text = (v) => (typeof v === 'string' ? v : v == null ? '' : String(v));
  const storage = {
    get(k) { try { return window.localStorage?.getItem(k) ?? null; } catch { return null; } },
    set(k, v) { try { window.localStorage?.setItem(k, v); } catch { /* per-viewer convenience only */ } },
  };
  const randomHex = (n) => {
    const a = new Uint8Array(n);
    try { window.crypto.getRandomValues(a); } catch { for (let i = 0; i < n; i++) a[i] = Math.floor(Math.random() * 256); }
    return Array.from(a, (b) => b.toString(16).padStart(2, '0')).join('');
  };

  // ---- pure projections (exported for tests) ----

  // Stable identity for a queue item. Never include a signed decision path:
  // tap tokens carry a fresh random nonce on every snapshot rebuild, which
  // would reset "later", "answered" and the current item on each poll.
  const actionID = (a) => [a?.kind, a?.task, a?.hash, a?.result_id, a?.command, a?.pr_number].map(text).join('|');

  // The decision queue: the server's Catch-up actions (decisions, ready PRs,
  // delegation results), minus ones answered in this tab, with deferred
  // ("later") items moved to the end.
  const buildQueue = (snap, later = new Set(), done = new Set()) => {
    const all = (Array.isArray(snap?.catchup?.actions) ? snap.catchup.actions : [])
      .filter((a) => a && typeof a === 'object' && text(a.task) && !done.has(actionID(a)));
    return [...all.filter((a) => !later.has(actionID(a))), ...all.filter((a) => later.has(actionID(a)))];
  };

  const autonomyByTask = (snap) => {
    const out = {};
    for (const list of [snap?.questions, snap?.fleet, snap?.in_progress, snap?.ready_to_merge]) {
      for (const item of Array.isArray(list) ? list : []) {
        const id = text(item?.bead);
        if (id && item.autonomy && !out[id]) out[id] = item.autonomy;
      }
    }
    return out;
  };

  // "Let it decide": the lowest level that clears this wait and lets the
  // coordinator take the recommendation. Mirrors the server's
  // resume_coordinator eligibility (above_level wait, a class, a
  // recommendation, not critical/RUN/card); the server re-checks it.
  const letItDecide = (action, ctx, catalog) => {
    if (!action || !ctx || !ctx.can_resume_wait || ctx.blocked_reason !== 'above_level') return null;
    if (action.kind === 'critical' || action.kind === 'run' || action.kind === 'merge' || action.kind === 'result') return null;
    if (!(Number(action.recommendation) > 0)) return null;
    const need = Math.max(Number.isInteger(ctx.unblock_level) ? ctx.unblock_level : -1, Number.isInteger(ctx.resume_class) ? ctx.resume_class : -1);
    if (need < 0 || need > 9 || need <= (ctx.effective_level ?? -1)) return null;
    const menu = window.qmDeskAutonomyMenu;
    if (menu?.canShowResumeCheckbox && !menu.canShowResumeCheckbox(ctx, need, false, catalog)) return null;
    const lease = need >= 8 ? (menu?.defaultLeaseForLevel?.(need, catalog) || (need === 9 ? '1h' : '4h')) : '';
    return { level: need, lease };
  };

  const OWNER_GROUPS = [
    { key: 'worker', label: 'Agents working', open: true },
    { key: 'shipping', label: 'Shipping: review, merge and rollout', open: true },
    { key: 'task', label: 'Waiting on another task', open: false },
    { key: 'external', label: 'Waiting outside', open: false },
    { key: 'nobody', label: "Idle: nobody's moving it", open: false },
    { key: 'you', label: 'Waiting on you', open: false },
  ];
  // Group by the derived state, not catch-up's coarse next owner (which
  // reports "worker" for idle, merged and rolling-out tasks too).
  const ownerKey = (line) => {
    switch (text(line?.state)) {
      case 'working': case 'checks failing': return 'worker';
      case 'in review': case 'rolling out': case 'merged': return 'shipping';
      case 'ready to merge': return 'you';
      case 'blocked': return text(line.next) && text(line.next) !== 'external' ? 'task' : 'external';
      default: return 'nobody';
    }
  };

  const workGroups = (snap, filter = '') => {
    const fleet = {};
    for (const f of Array.isArray(snap?.fleet) ? snap.fleet : []) if (f?.bead) fleet[f.bead] = f;
    const q = text(filter).trim().toLowerCase();
    const groups = OWNER_GROUPS.map((g) => ({ ...g, rows: [] }));
    const byKey = Object.fromEntries(groups.map((g) => [g.key, g]));
    for (const line of Array.isArray(snap?.catchup?.running) ? snap.catchup.running : []) {
      const id = text(line?.task);
      if (!id) continue;
      const f = fleet[id] || {};
      const row = {
        id, title: text(line.title) || text(f.title) || id, state: text(line.state), detail: text(line.detail),
        next: text(line.next), agent: text(f.agent_kind), age: text(f.age), pr: Number(f.pr_number) || 0,
        checks: text(f.checks), updated: text(f.updated_at),
      };
      if (q && ![row.id, row.title, row.state, row.detail, row.next].some((s) => s.toLowerCase().includes(q))) continue;
      byKey[ownerKey(line)].rows.push(row);
    }
    return groups;
  };

  // One feed: timestamped task updates, plus the Catch-up record of steps
  // that ran without the operator and what changed since the last clear.
  const feed = (snap, updates, readAt = 0) => {
    const items = (Array.isArray(updates) ? updates : [])
      .filter((u) => u && text(u.change))
      .map((u) => ({ id: text(u.id), task: text(u.task), change: text(u.change), urgent: !!u.urgent, at: Date.parse(u.at) || 0 }))
      .sort((a, b) => b.at - a.at)
      .map((u) => ({ ...u, unread: u.at > readAt }));
    const decided = (Array.isArray(snap?.catchup?.decided) ? snap.catchup.decided : []).map(text).filter(Boolean);
    const changes = (Array.isArray(snap?.catchup?.changes) ? snap.catchup.changes : []).map(text).filter(Boolean);
    return { items, decided, changes, unread: items.filter((u) => u.unread).length + decided.length + changes.length };
  };

  // One line of facts per task, without the repeats the detail string and
  // state carry (e.g. "rolling out · no agent · rolling out").
  const subline = (r, key) => {
    const seen = new Set();
    const parts = [r.state, key === 'task' ? `after ${r.next}` : '', ...text(r.detail).split(' · '), r.pr ? `PR #${r.pr}` : '', r.checks, r.agent, r.age];
    return parts.map((p) => text(p).trim()).filter((p) => p && !seen.has(p.toLowerCase()) && seen.add(p.toLowerCase())).join(' · ');
  };

  // Closing the task drops these decisions with it: they are read from the
  // task's open state. A delegation result or a proposal outlives its task,
  // so those keep their own Acknowledge / Dismiss instead.
  const CLOSES_WITH_TASK = new Set(['prompt', 'plan', 'critical', 'decide', 'run', 'question', 'merge']);
  // The server validates the ID and refuses Layer 2 targets.
  const closable = (a) => !!a && CLOSES_WITH_TASK.has(text(a.kind)) && text(a.task).trim() !== '';

  window.qmHQ = { actionID, buildQueue, autonomyByTask, letItDecide, workGroups, feed, ownerKey, subline, closable };
  if (!document.body?.classList?.contains('hq')) return;

  // ---- page ----

  const state = {
    // A task page's Ask Desk link opens the chat on narrow screens.
    view: window.qmHQChat?.openOnLoad && window.matchMedia?.('(max-width: 1099px)').matches ? 'chat'
      : ['decide', 'work', 'updates', 'chat'].includes(storage.get(VIEW_KEY)) ? storage.get(VIEW_KEY) : 'decide',
    snap: null,
    etag: '',
    updates: [],
    index: 0,
    currentID: '',
    later: new Set(),
    done: new Set(),
    pendingDone: '',
    armed: null,
    full: false,
    filter: '',
    notice: '',
    noticeTone: '',
    busy: false,
    locked: false,
  };
  const $ = (id) => document.getElementById(id);
  const h = (tag, attrs = {}, ...kids) => {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'text') el.textContent = text(v);
      else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
      else el.setAttribute(k, v === true ? '' : text(v));
    }
    for (const kid of kids.flat()) if (kid != null && kid !== false) el.append(kid.nodeType ? kid : document.createTextNode(text(kid)));
    return el;
  };
  const taskHref = (id) => window.qmDeskTaskLinks?.taskHref?.(text(id)) || '';
  const taskLink = (id, label) => {
    const href = taskHref(id);
    return href ? h('a', { href, class: 'hq-task' }, label || id) : h('span', { class: 'hq-task' }, label || id);
  };
  const clock = (ms) => (ms ? new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '');
  const readAt = () => Number(storage.get(READ_KEY)) || 0;
  const setNotice = (msg, tone = '') => { state.notice = msg; state.noticeTone = tone; };
  // Steps that act at once (a merge request, an ack, an autonomy raise) take
  // two presses on the same item: the first says exactly what will happen.
  const ARM_MS = 6000;
  const armedFor = (a, act) => !!state.armed && state.armed.id === actionID(a) && state.armed.act === act && state.armed.until > Date.now();
  const armOrRun = (a, act, warning, run) => {
    if (armedFor(a, act)) { state.armed = null; return run(); }
    state.armed = { id: actionID(a), act, until: Date.now() + ARM_MS };
    setNotice(warning, 'warn');
    render();
    return undefined;
  };

  const headers = (extra = {}) => ({ 'Content-Type': 'application/json', Accept: 'application/json', 'X-Quartermaster-Desk': '1', ...extra });
  const postJSON = async (path, body) => {
    const res = await window.fetch(path, { method: 'POST', credentials: 'same-origin', headers: headers(), body: JSON.stringify(body) });
    let json = null;
    try { json = await res.json(); } catch { /* empty body */ }
    return { ok: res.ok, status: res.status, body: json };
  };

  async function load(force = false) {
    try {
      const res = await window.fetch('/desk.json', { credentials: 'same-origin', headers: force || !state.etag ? {} : { 'If-None-Match': state.etag } });
      if (res.status === 401) { state.locked = true; render(); return; }
      if (res.status === 304) return;
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      state.etag = res.headers.get('ETag') || '';
      state.snap = await res.json();
      state.locked = false;
      // Forget local "answered" marks once the server no longer lists them.
      const live = new Set((state.snap?.catchup?.actions || []).map(actionID));
      for (const id of state.done) if (!live.has(id)) state.done.delete(id);
      $('hq-dot').className = 'hq-dot ok';
      window.qmHQChat?.seed?.(state.snap);
    } catch (err) {
      $('hq-dot').className = 'hq-dot err';
      setNotice(`Could not refresh: ${err.message}`, 'err');
    }
    render();
  }

  async function loadUpdates() {
    try {
      const res = await window.fetch('/desk.json?view=task-updates', { credentials: 'same-origin' });
      if (!res.ok) return;
      const body = await res.json();
      state.updates = Array.isArray(body?.updates) ? body.updates : [];
      render();
    } catch { /* the feed is best-effort; Decide and Work don't depend on it */ }
  }

  // The decision sheet reports a confirmed answer by calling this.
  window.qmDeskRefreshCatchup = async () => {
    if (state.pendingDone) state.done.add(state.pendingDone);
    state.pendingDone = '';
    setNotice('Recorded.', 'ok');
    await load(true);
  };

  const queue = () => buildQueue(state.snap, state.later, state.done);
  const current = () => {
    const q = queue();
    const at = q.findIndex((a) => actionID(a) === state.currentID);
    state.index = at >= 0 ? at : Math.min(state.index, Math.max(0, q.length - 1));
    const a = q[state.index] || null;
    state.currentID = a ? actionID(a) : '';
    return a;
  };
  const move = (delta) => {
    const q = queue();
    if (!q.length) return;
    state.index = (state.index + delta + q.length) % q.length;
    state.currentID = actionID(q[state.index]);
    state.full = false;
    render();
  };

  function answer(action, choice, anchor) {
    if (!window.qmBacklogDecision?.openAction) return;
    state.pendingDone = actionID(action);
    window.qmBacklogDecision.openAction(action, anchor, text(choice));
  }

  async function takeRecommendation(action, anchor) {
    const rec = Number(action?.recommendation) > 0 ? text(action.recommendation) : '';
    if (action.kind === 'merge') return confirmMerge(action);
    if (action.kind === 'result') return confirmAck(action);
    if (!rec && !(action.choices || []).length && !action.path) {
      const href = taskHref(action.task);
      if (href) window.location.href = href;
      return;
    }
    answer(action, rec, anchor);
  }

  async function letDecide(action) {
    const ctx = autonomyByTask(state.snap)[action.task];
    const plan = letItDecide(action, ctx, state.snap?.autonomy);
    if (!plan || state.busy) return;
    state.busy = true;
    setNotice(`Raising ${action.task} to L${plan.level}…`);
    render();
    try {
      const body = { bead: action.task, action: 'set', level: plan.level, resume_coordinator: true };
      if (plan.lease) body.lease_duration = plan.lease;
      if (state.snap?.autonomy?.self_host) {
        const opt = await postJSON('/desk/autonomy/assertion/options', body);
        if (!opt.ok || !opt.body?.publicKey) throw new Error(opt.body?.error || `passkey challenge failed (HTTP ${opt.status})`);
        const menu = window.qmDeskAutonomyMenu;
        const cred = await navigator.credentials.get({ publicKey: menu.prepareRequestOptions(opt.body.publicKey) });
        if (!cred) throw new Error('passkey cancelled; autonomy unchanged');
        body.webauthn_challenge_id = opt.body.challenge_id;
        body.webauthn_assertion = menu.serializeAssertion(cred);
      }
      const res = await postJSON('/desk/autonomy', body);
      if (!res.ok) throw new Error(res.body?.error || `HTTP ${res.status}`);
      state.done.add(actionID(action));
      setNotice(`${action.task} is now L${plan.level}${plan.lease ? ` for ${plan.lease}` : ''}; the coordinator takes the recommendation.`, 'ok');
    } catch (err) {
      setNotice(`Not handed off: ${err.message}`, 'err');
    } finally {
      state.busy = false;
      await load(true);
    }
  }

  // Close the task behind a decision (POST /desk/close). A dialog, not an
  // inline form, so the 20-second refresh cannot wipe the reason.
  let closeDialog = null;
  function openClose(action, anchor) {
    if (!closable(action) || state.busy) return;
    closeDialog?.remove();
    const dlg = h('dialog', { class: 'qm-backlog-decision hq-close-dialog', 'aria-labelledby': 'hq-close-title' });
    const status = h('p', { class: 'qm-backlog-status', role: 'status', 'aria-live': 'polite' });
    const reason = h('input', { type: 'text', class: 'hq-close-reason', maxlength: '500', required: true, 'aria-label': 'Close reason', value: 'Dropped from the desk' });
    const yes = h('button', { type: 'submit', class: 'btn btn-primary' }, 'Yes, close task');
    const dismiss = () => {
      if (dlg.open) dlg.close();
      if (!dlg.isConnected) return;
      dlg.remove();
      if (closeDialog === dlg) closeDialog = null;
      anchor?.focus?.();
    };
    const no = h('button', { type: 'button', class: 'btn', onclick: dismiss }, 'Cancel');
    const form = h('form', { class: 'qm-backlog-form', onsubmit: (e) => { e.preventDefault(); void closeTask(action, reason.value, { dlg, status, yes, no, reason, dismiss }); } },
      h('label', { class: 'qm-backlog-field' }, 'Reason', reason),
      h('div', { class: 'qm-backlog-actions' }, yes, no));
    dlg.append(
      h('div', { class: 'qm-backlog-head' }, h('strong', { id: 'hq-close-title', text: `Close ${action.task}?` })),
      h('p', { class: 'qm-backlog-effect', text: 'Closes the task and drops this decision; nothing is answered.' }),
      h('p', { class: 'qm-backlog-context', text: action.title || action.question || '' }),
      form, status);
    dlg.addEventListener('cancel', (e) => { if (dlg.dataset.busy) e.preventDefault(); });
    dlg.addEventListener('close', dismiss);
    document.body.append(dlg);
    closeDialog = dlg;
    try { dlg.showModal(); } catch { dlg.setAttribute('open', ''); }
    reason.focus();
    reason.select();
  }

  async function closeTask(action, rawReason, ui) {
    const reason = text(rawReason).replace(/\s+/g, ' ').trim();
    if (!reason) { ui.status.textContent = 'Give a reason for closing the task.'; ui.reason.focus(); return; }
    if (ui.dlg.dataset.busy) return;
    ui.dlg.dataset.busy = '1';
    ui.yes.disabled = true; ui.no.disabled = true; ui.reason.readOnly = true;
    ui.status.textContent = `Closing ${action.task}…`;
    try {
      const body = { bead: action.task, reason };
      if (state.snap?.autonomy?.self_host) {
        ui.status.textContent = 'Verify with your passkey to close the task…';
        const opt = await postJSON('/desk/close/assertion/options', body);
        if (!opt.ok || !opt.body?.publicKey) throw new Error(opt.body?.error || `passkey challenge failed (HTTP ${opt.status})`);
        const menu = window.qmDeskAutonomyMenu;
        const cred = await navigator.credentials.get({ publicKey: menu.prepareRequestOptions(opt.body.publicKey) });
        if (!cred) throw new Error('passkey cancelled; the task stays open');
        body.webauthn_challenge_id = opt.body.challenge_id;
        body.webauthn_assertion = menu.serializeAssertion(cred);
      }
      const res = await postJSON('/desk/close', body);
      if (res.status === 401) { state.locked = true; throw new Error('session locked; reload to unlock'); }
      if (!res.ok || !res.body?.ok) throw new Error(res.body?.error || `HTTP ${res.status}`);
      state.done.add(actionID(action));
      delete ui.dlg.dataset.busy;
      ui.dismiss();
      setNotice(`Closed ${action.task}.${res.body.warning ? ` ${res.body.warning}` : ''}`, res.body.warning ? 'warn' : 'ok');
      await load(true);
    } catch (err) {
      delete ui.dlg.dataset.busy;
      ui.yes.disabled = false; ui.no.disabled = false; ui.reason.readOnly = false;
      ui.status.textContent = `Not closed: ${err?.message || 'network error'}`;
    }
  }

  async function askMerge(action) {
    if (state.busy) return;
    state.busy = true;
    try {
      let client = storage.get(CLIENT_KEY);
      if (!client || !/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/.test(client)) { client = `hq-${randomHex(6)}`; storage.set(CLIENT_KEY, client); }
      const pr = Number(action.pr_number) > 0 ? ` PR #${Math.floor(Number(action.pr_number))}` : '';
      const res = await postJSON('/desk/messages', { input_id: `web-${Date.now().toString(36)}-${randomHex(6)}`, client_id: client, text: `${action.task}: merge / roll out${pr}` });
      if (!res.ok) throw new Error(res.body?.error || `HTTP ${res.status}`);
      state.done.add(actionID(action));
      setNotice(`Asked the desk to merge${pr} for ${action.task}.`, 'ok');
    } catch (err) {
      setNotice(`Merge request not sent: ${err.message}`, 'err');
    } finally {
      state.busy = false;
      render();
    }
  }

  async function ack(action) {
    if (state.busy) return;
    state.busy = true;
    try {
      const res = await postJSON('/desk/ack', { ids: [action.result_id] });
      if (!res.ok) throw new Error(res.body?.error || `HTTP ${res.status}`);
      state.done.add(actionID(action));
      setNotice(`Acknowledged ${action.result_id}.`, 'ok');
    } catch (err) {
      setNotice(`Ack failed: ${err.message}`, 'err');
    } finally {
      state.busy = false;
      render();
    }
  }

  async function markRead() {
    const f = feed(state.snap, state.updates, readAt());
    const newest = f.items.reduce((m, u) => Math.max(m, u.at), Date.now());
    storage.set(READ_KEY, String(newest));
    try {
      await window.fetch('/desk/catchup/clear', { method: 'POST', credentials: 'same-origin', headers: { Accept: RESULT_MEDIA } });
    } catch { /* the local cursor already moved */ }
    await load(true);
  }

  // ---- render ----

  function renderDecide(root) {
    const q = queue();
    const a = current();
    if (!a) {
      const working = workGroups(state.snap).find((g) => g.key === 'worker')?.rows.length || 0;
      root.append(h('div', { class: 'hq-empty' }, h('h2', { text: 'Nothing needs you.' }), h('p', { text: `${working} agents working. New decisions appear here.` })));
      return;
    }
    const ctx = autonomyByTask(state.snap)[a.task];
    const plan = letItDecide(a, ctx, state.snap?.autonomy);

    const list = h('ol', { class: 'hq-list', 'aria-label': 'Decision queue' });
    q.forEach((item, i) => {
      list.append(h('li', {}, h('button', {
        type: 'button', class: 'hq-item', 'aria-current': i === state.index ? 'true' : 'false',
        onclick: () => { state.index = i; state.currentID = actionID(item); state.full = false; render(); },
      }, h('span', { class: `hq-kind k-${text(item.kind)}`, text: item.kind }), item.class >= 0 ? h('span', { class: 'hq-class', text: `C${item.class}` }) : null,
      h('span', { class: 'hq-item-title', text: item.title || item.task }), state.later.has(actionID(item)) ? h('span', { class: 'hq-later', text: 'later' }) : null)));
    });

    const card = h('article', { class: 'hq-card', 'aria-live': 'polite' });
    card.append(h('div', { class: 'hq-meta' }, taskLink(a.task), h('span', { class: `hq-kind k-${text(a.kind)}`, text: a.kind }),
      a.class >= 0 ? h('span', { class: 'hq-class', text: `C${a.class}` }) : null, h('span', { class: 'hq-pos', text: `${state.index + 1} of ${q.length}` })));
    card.append(h('h2', { class: 'hq-title', text: a.title || a.task }));
    if (a.question) card.append(h('p', { class: 'hq-question', text: a.question }));
    if (a.evidence) card.append(h('p', { class: 'hq-evidence', text: a.evidence }));
    if (ctx?.blocked_summary) card.append(h('p', { class: 'hq-why', text: `Why you: ${ctx.blocked_summary}` }));

    const choices = h('div', { class: 'hq-choices' });
    (a.choices || []).filter((c) => c?.path).forEach((c) => {
      choices.append(h('button', { type: 'button', class: `hq-choice${c.recommended ? ' rec' : ''}`, onclick: (e) => answer(a, c.number, e.currentTarget) },
        h('kbd', { text: c.number }), h('span', { text: c.label }), c.recommended ? h('span', { class: 'hq-rec', text: 'Recommended · Enter' }) : null));
    });
    if (choices.childNodes.length) card.append(choices);
    if (a.command) card.append(h('div', { class: 'hq-run' }, h('code', { text: a.command }), h('button', { type: 'button', class: 'btn btn-sm', onclick: () => navigator.clipboard?.writeText(a.command) }, 'Copy')));

    const acts = h('div', { class: 'hq-actions' });
    const hasRec = Number(a.recommendation) > 0 && !(a.choices || []).some((c) => c?.path && c.recommended);
    if (a.kind === 'merge') acts.append(h('button', { type: 'button', class: 'btn btn-primary', onclick: () => confirmMerge(a) }, armedFor(a, 'merge') ? 'Confirm: send merge request ' : 'Ask desk to merge ', h('kbd', { text: 'Enter' })));
    if (a.kind === 'result') acts.append(h('button', { type: 'button', class: 'btn btn-primary', onclick: () => confirmAck(a) }, armedFor(a, 'ack') ? 'Confirm: acknowledge ' : 'Acknowledge ', h('kbd', { text: 'Enter' })));
    if (hasRec) acts.append(h('button', { type: 'button', class: 'btn btn-primary', onclick: (e) => takeRecommendation(a, e.currentTarget) }, `Take recommendation ${a.recommendation} `, h('kbd', { text: 'Enter' })));
    if (a.kind === 'plan' || a.kind === 'proposal' || (a.free_text_path && !(a.choices || []).length)) {
      acts.append(h('button', { type: 'button', class: 'btn', onclick: (e) => answer(a, '', e.currentTarget) }, a.kind === 'plan' ? 'Review plan' : a.kind === 'proposal' ? 'Review proposal' : 'Answer…'));
    }
    if (plan) acts.append(h('button', { type: 'button', class: `btn${armedFor(a, 'decide') ? ' btn-primary' : ''}`, disabled: state.busy, title: `Raises this task to L${plan.level} for its remaining steps and hands this call to the coordinator, which re-checks the wait and takes the recommendation`, onclick: () => confirmLetDecide(a) },
      `${armedFor(a, 'decide') ? 'Confirm: raise' : 'Let it decide →'} L${plan.level}${plan.lease ? ` for ${plan.lease}` : ''} `, h('kbd', { text: 'A' })));
    if (a.kind === 'merge' && /^https:\/\/github\.com\//.test(text(a.pr_url))) acts.append(h('a', { class: 'btn', href: a.pr_url, target: '_blank', rel: 'noopener noreferrer' }, 'PR ↗'));
    if (q.length > 1) acts.append(h('button', { type: 'button', class: 'btn', onclick: () => deferCurrent() }, 'Later ', h('kbd', { text: 'L' })));
    if (taskHref(a.task)) acts.append(h('a', { class: 'btn', href: taskHref(a.task) }, 'Open task ', h('kbd', { text: 'O' })));
    if (closable(a)) acts.append(h('button', { type: 'button', class: 'btn hq-close-task', disabled: state.busy, title: `Close ${a.task} and drop this decision`, onclick: (e) => openClose(a, e.currentTarget) }, 'Close task ', h('kbd', { text: 'X' })));
    card.append(acts);

    if (a.details) {
      const more = h('details', { class: 'hq-more', open: state.full, ontoggle: (e) => { state.full = e.currentTarget.open; } });
      more.append(h('summary', {}, 'Full context ', h('kbd', { text: 'F' })), h('div', { class: 'hq-details', text: a.details }));
      card.append(more);
    }
    root.append(h('div', { class: 'hq-decide' }, list, card));
  }

  const confirmMerge = (a) => armOrRun(a, 'merge', `Press Enter again (or click) to ask the desk to merge${Number(a.pr_number) > 0 ? ` PR #${a.pr_number}` : ''} for ${a.task}.`, () => askMerge(a));
  const confirmAck = (a) => armOrRun(a, 'ack', `Press Enter again (or click) to acknowledge delegation result ${a.result_id}.`, () => ack(a));
  const confirmLetDecide = (a) => {
    const plan = letItDecide(a, autonomyByTask(state.snap)[a.task], state.snap?.autonomy);
    if (!plan) return undefined;
    return armOrRun(a, 'decide', `Press A again (or click) to raise ${a.task} to L${plan.level}${plan.lease ? ` for ${plan.lease}` : ''}. It applies to this task's later steps up to C${plan.level}${plan.lease ? ' until the lease ends' : ' until you lower it'}; the coordinator then takes the recommendation.`, () => letDecide(a));
  };

  const askAbout = (task) => {
    if (window.matchMedia?.('(max-width: 1099px)').matches) setView('chat');
    window.qmHQChat?.focus?.(task);
  };

  function deferCurrent() {
    const a = current();
    if (!a || queue().length < 2) return;
    state.later.add(actionID(a));
    state.currentID = '';
    state.index = 0;
    state.full = false;
    render();
  }

  function renderWork(root) {
    const search = h('input', { type: 'search', id: 'hq-filter', class: 'hq-filter', placeholder: 'Filter tasks  /', value: state.filter, 'aria-label': 'Filter tasks' });
    search.addEventListener('input', () => { state.filter = search.value; renderBody(); });
    root.append(h('div', { class: 'hq-work-head' }, search));
    const body = h('div', { id: 'hq-work-body' });
    root.append(body);
    const renderBody = () => {
      body.replaceChildren();
      for (const g of workGroups(state.snap, state.filter)) {
        if (!g.rows.length) continue;
        const det = h('details', { class: `hq-group g-${g.key}`, open: g.open || !!state.filter });
        det.append(h('summary', {}, h('span', { text: g.label }), h('span', { class: 'hq-count', text: g.rows.length })));
        if (g.key === 'you') det.append(h('p', { class: 'hq-hint' }, 'These are in ', h('button', { type: 'button', class: 'linkish', onclick: () => setView('decide') }, 'Decide'), '.'));
        const ul = h('ul', { class: 'hq-rows' });
        for (const r of g.rows) {
          ul.append(h('li', { class: 'hq-row' },
            h('div', { class: 'hq-row-main' }, taskLink(r.id, r.title), h('span', { class: 'hq-id', text: r.id }),
              h('button', { type: 'button', class: 'linkish hq-ask', 'aria-label': `Ask the desk about ${r.id}`, onclick: () => askAbout(r.id) }, 'Ask')),
            h('div', { class: 'hq-row-sub' }, subline(r, g.key))));
        }
        det.append(ul);
        body.append(det);
      }
      if (!body.childNodes.length) body.append(h('p', { class: 'hq-empty-line', text: state.filter ? 'No task matches.' : 'No open tasks.' }));
    };
    renderBody();
  }

  function renderUpdates(root) {
    const f = feed(state.snap, state.updates, readAt());
    root.append(h('div', { class: 'hq-updates-head' }, h('span', { text: f.unread ? `${f.unread} unread` : 'All caught up' }),
      h('button', { type: 'button', class: 'btn btn-sm', onclick: markRead, disabled: !f.unread }, 'Mark all read')));
    if (f.decided.length) {
      const det = h('details', { class: 'hq-group', open: true });
      det.append(h('summary', {}, h('span', { text: 'Ran without you' }), h('span', { class: 'hq-count', text: f.decided.length })));
      det.append(h('ul', { class: 'hq-rows' }, f.decided.map((line) => h('li', { class: 'hq-row hq-auto-line', text: line, title: 'Click to expand', onclick: (e) => e.currentTarget.classList.toggle('open') }))));
      root.append(det);
    }
    if (f.changes.length) {
      const det = h('details', { class: 'hq-group', open: true });
      det.append(h('summary', {}, h('span', { text: 'Changed since you last cleared' }), h('span', { class: 'hq-count', text: f.changes.length })));
      det.append(h('ul', { class: 'hq-rows' }, f.changes.map((line) => h('li', { class: 'hq-row', text: line }))));
      root.append(det);
    }
    const ul = h('ul', { class: 'hq-rows hq-feed' });
    for (const u of f.items) {
      ul.append(h('li', { class: `hq-row${u.unread ? ' unread' : ''}${u.urgent ? ' urgent' : ''}` },
        h('span', { class: 'hq-time', text: clock(u.at) }), taskLink(u.task), h('span', { text: u.change })));
    }
    root.append(h('h3', { class: 'hq-sub', text: 'Last 24 hours' }), ul.childNodes.length ? ul : h('p', { class: 'hq-empty-line', text: 'No task updates in the last 24 hours.' }));
  }

  function renderTop() {
    const snap = state.snap;
    const q = queue();
    const groups = workGroups(snap);
    const working = groups.find((g) => g.key === 'worker')?.rows.length || 0;
    const open = groups.reduce((n, g) => n + g.rows.length, 0);
    const f = feed(snap, state.updates, readAt());
    $('count-decide').textContent = q.length;
    $('count-work').textContent = open;
    $('count-updates').textContent = f.unread;
    document.title = q.length ? `(${q.length}) Quartermaster` : 'Quartermaster';
    const cat = snap?.autonomy || {};
    const auto = $('hq-auto');
    auto.replaceChildren(
      h('span', { class: `hq-level${cat.stopped ? ' stopped' : ''}`, title: 'Global autonomy level; per-task levels can be higher' }, cat.stopped ? 'Stopped' : `L${cat.global_level ?? '?'}`),
      h('span', { text: `${f.decided.length} ran without you · ${working} working · ${q.length} need you` }),
    );
    for (const btn of document.querySelectorAll('.hq-tabs [data-view]')) btn.setAttribute('aria-selected', btn.dataset.view === state.view ? 'true' : 'false');
  }

  function render() {
    const status = $('hq-status');
    if (state.locked) {
      status.replaceChildren('Session locked. ', h('a', { href: '/desk' }, 'Unlock on the desk'), ', then come back.');
      status.className = 'hq-status err';
      return;
    }
    status.textContent = state.snap || state.notice ? state.notice : 'Loading…';
    status.className = `hq-status${state.noticeTone ? ` ${state.noticeTone}` : ''}`;
    if (!state.snap) return;
    renderTop();
    document.body.dataset.view = state.view;
    window.qmHQChat?.setContext?.(state.view === 'decide' ? text(current()?.task) : '');
    for (const v of ['decide', 'work', 'updates']) {
      const root = $(`view-${v}`);
      root.hidden = v !== state.view;
      if (v !== state.view) continue;
      const keepFilterFocus = v === 'work' && document.activeElement?.id === 'hq-filter';
      root.replaceChildren();
      if (v === 'decide') renderDecide(root);
      if (v === 'work') renderWork(root);
      if (v === 'updates') renderUpdates(root);
      if (keepFilterFocus) { const el = $('hq-filter'); el?.focus(); el?.setSelectionRange?.(el.value.length, el.value.length); }
    }
  }

  function setView(v) {
    state.view = v;
    storage.set(VIEW_KEY, v);
    setNotice('');
    render();
  }

  // ---- input ----

  document.querySelector('.hq-tabs')?.addEventListener('click', (e) => {
    const btn = e.target.closest?.('[data-view]');
    if (btn) setView(btn.dataset.view);
  });

  document.addEventListener('keydown', (e) => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || e.repeat) return;
    if (document.querySelector('dialog[open]')) return;
    const tag = e.target?.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || e.target?.isContentEditable) {
      if (e.key === 'Escape') e.target.blur();
      return;
    }
    const k = e.key.length === 1 ? e.key.toLowerCase() : e.key;
    if (k === 'd') return setView('decide');
    if (k === 'w') return setView('work');
    if (k === 'u') return setView('updates');
    if (k === 'c') { e.preventDefault(); askAbout(state.view === 'decide' ? text(current()?.task) : ''); return; }
    if (k === '/' && state.view === 'work') { e.preventDefault(); $('hq-filter')?.focus(); return; }
    if (state.view !== 'decide') return;
    const a = current();
    if (!a) return;
    if (k === 'j' || k === 'ArrowDown') { e.preventDefault(); move(1); return; }
    if (k === 'k' || k === 'ArrowUp') { e.preventDefault(); move(-1); return; }
    if (k === 'l') return deferCurrent();
    if (k === 'f') { state.full = !state.full; render(); return; }
    if (k === 'o') { const href = taskHref(a.task); if (href) window.location.href = href; return; }
    if (k === 'a') { void confirmLetDecide(a); return; }
    if (k === 'x' && closable(a)) { e.preventDefault(); openClose(a, document.activeElement); return; }
    // Enter on a focused control (a link, a tab, a button) keeps its own
    // meaning; it takes the recommendation only from the page itself.
    if (k === 'Enter' && e.target?.closest?.('a,button,summary,input,select,textarea,[role=tab],[tabindex]')) return;
    if (k === 'Enter') {
      e.preventDefault();
      const recChoice = (a.choices || []).find((c) => c?.path && c.recommended);
      if (recChoice) answer(a, recChoice.number, document.activeElement);
      else void takeRecommendation(a, document.activeElement);
      return;
    }
    if (/^[1-9]$/.test(k)) {
      const c = (a.choices || []).find((x) => x?.path && text(x.number) === k);
      if (c) answer(a, c.number, document.activeElement);
    }
  });

  document.addEventListener('close', () => load(true), true);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) { void load(); void loadUpdates(); } });
  window.setInterval(() => { if (!document.hidden && !state.busy) void load(); }, POLL_MS);
  window.setInterval(() => { if (!document.hidden) void loadUpdates(); }, UPDATES_POLL_MS);
  void load(true);
  void loadUpdates();
})();
