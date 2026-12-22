((root) => {
  'use strict';

  // Desk model: pure projections from /desk.json, the task-updates feed and
  // the live sessions feed into what the one-page desk shows. Nothing here
  // touches the DOM or the network, so every rule is testable on its own.
  //
  // The desk is built for a harness that runs without waiting: agents
  // proceed, and the operator's part is to clear the few calls only a human
  // can make. So the model answers three questions:
  //   1. What is waiting on me, and what is the fastest safe way to clear it?
  //   2. What is being worked on, and whose move is it?
  //   3. What happened without me?

  const text = (v) => (typeof v === 'string' ? v : v == null ? '' : String(v));
  const list = (v) => (Array.isArray(v) ? v : []);

  // Stable identity for a queue item. Never include a signed decision path:
  // tap tokens carry a fresh nonce on every snapshot rebuild, which would
  // reset the selection, "later" and "answered" on each poll.
  // A decision's stable ID when the server gave one; the older composite
  // key otherwise.
  const actionID = (a) => text(a?.id) || [a?.kind, a?.task, a?.hash, a?.result_id, a?.command, a?.pr_number].map(text).join('|');

  // Whether an action takes a written answer: its signed path, or, in a
  // snapshot without links, the server's flag.
  const takesText = (a) => !!(a?.free_text_path || a?.free_text);

  // The decision queue: the server's order (kind rank, stop lines first, then
  // age), minus items answered in this tab, with skipped items moved last.
  const buildQueue = (snap, later = new Set(), done = new Set()) => {
    const all = list(snap?.catchup?.actions)
      .filter((a) => a && typeof a === 'object' && (text(a.task) || text(a.id)) && !done.has(actionID(a)));
    return [...all.filter((a) => !later.has(actionID(a))), ...all.filter((a) => later.has(actionID(a)))];
  };

  // Choices the operator can answer in the page (each has a signed path).
  // `key` is the digit that picks it: its own number when that is 1–9,
  // otherwise its position (a proposal's approve / dismiss are 1 and 2).
  const choicesFor = (action) => {
    const out = [];
    const kind = text(action?.kind);
    list(action?.choices).filter((c) => c?.path || c?.linkable).forEach((c, i) => {
      const number = text(c.number);
      out.push({
        number,
        key: /^[1-9]$/.test(number) ? number : String(i + 1),
        label: text(c.label) || number,
        description: text(c.description),
        recommended: !!c.recommended || (Number(action.recommendation) > 0 && number === text(action.recommendation)),
        path: text(c.path),
      });
    });
    if (kind === 'plan' && action.path && !out.length) {
      out.push({ number: 'approve', key: '1', label: 'Approve this plan', description: '', recommended: false, path: text(action.path) });
    }
    return out.slice(0, 9);
  };

  const recommendedChoice = (action) => choicesFor(action).find((c) => c.recommended) || null;

  // What Enter does on a decision before the operator picks anything.
  // The worker's recommendation, when there is one. A stop line, a CRITICAL
  // card and a RUN command are never pre-armed: those are the calls only the
  // operator makes, so they take a deliberate pick.
  const defaultVerb = (action) => {
    if (!action) return null;
    const kind = text(action.kind);
    if (kind === 'merge') return { verb: 'merge' };
    if (kind === 'result') return action.result_id ? { verb: 'ack' } : null;
    if (kind === 'run' || kind === 'critical' || text(action.stop)) return null;
    const rec = recommendedChoice(action);
    if (rec) return { verb: 'choose', choice: rec.number };
    if (kind === 'plan' && action.path) return { verb: 'choose', choice: 'approve' };
    return null;
  };

  // One line saying exactly what confirming a verb will do.
  const describeVerb = (verb, action) => {
    if (!verb || !action) return '';
    const task = text(action.task);
    switch (verb.verb) {
      case 'choose': {
        const c = choicesFor(action).find((x) => x.number === text(verb.choice));
        if (text(action.kind) === 'plan') return `Approve the checked plan for ${task}`;
        if (text(action.kind) === 'proposal') return `${c ? c.label : verb.choice} this proposal`;
        return `Answer ${c ? `${c.key}. ${c.label}` : verb.choice}`;
      }
      case 'text': return 'Send your written answer';
      case 'merge': return `Ask the desk to merge${Number(action.pr_number) > 0 ? ` PR #${Math.floor(Number(action.pr_number))}` : ''} for ${task}`;
      case 'ack': return `Acknowledge delegation result ${text(action.result_id)}`;
      default: return '';
    }
  };

  // Closing the task drops these decisions with it: they are read from the
  // task's open state. A delegation result or a proposal outlives its task.
  const CLOSES_WITH_TASK = new Set(['prompt', 'plan', 'critical', 'decide', 'run', 'question', 'merge']);
  const closable = (a) => !!a && CLOSES_WITH_TASK.has(text(a.kind)) && text(a.task).trim() !== '';

  // ---- work ----

  const GROUPS = [
    { key: 'working', label: 'Working', hint: 'an agent is on it' },
    { key: 'shipping', label: 'Shipping', hint: 'review, merge and rollout' },
    { key: 'waiting', label: 'Waiting', hint: 'on another task or outside' },
    { key: 'idle', label: 'Idle', hint: "nobody's moving it" },
  ];

  // Group by the derived state, not catch-up's coarse next owner (which
  // reports "worker" for idle, merged and rolling-out tasks too).
  const groupKey = (line) => {
    switch (text(line?.state)) {
      case 'working': case 'checks failing': return 'working';
      case 'in review': case 'rolling out': case 'merged': case 'ready to merge': return 'shipping';
      case 'blocked': return 'waiting';
      default: return 'idle';
    }
  };

  // The newest live session per task.
  const sessionsByTask = (sessions) => {
    const out = {};
    for (const s of list(sessions)) {
      const id = text(s?.task);
      if (!id) continue;
      const at = Date.parse(s.last_at) || 0;
      if (!out[id] || at > out[id].at) {
        out[id] = { at, state: text(s.state), tool: text(s.tool) || text(s.last_tool), summary: text(s.summary), harness: text(s.harness) };
      }
    }
    return out;
  };

  const matches = (q, ...fields) => !q || fields.some((f) => text(f).toLowerCase().includes(q));

  // Every open task that is not already in the decision queue, one row each.
  const workGroups = (snap, { filter = '', sessions = [], queued = new Set() } = {}) => {
    const fleet = {};
    for (const f of list(snap?.fleet)) { const id = f?.task ?? f?.bead; if (id) fleet[id] = f; }
    const live = sessionsByTask(sessions);
    const q = text(filter).trim().toLowerCase();
    const groups = GROUPS.map((g) => ({ ...g, rows: [] }));
    const byKey = Object.fromEntries(groups.map((g) => [g.key, g]));
    for (const line of list(snap?.catchup?.running)) {
      const id = text(line?.task);
      if (!id || queued.has(id)) continue;
      const f = fleet[id] || {};
      const s = live[id] || null;
      const row = {
        id,
        title: text(line.title) || text(f.title) || id,
        state: text(line.state),
        detail: text(line.detail),
        next: text(line.next),
        agent: text(f.agent_kind),
        model: text(f.worker_model),
        age: text(f.age),
        pr: Number(f.pr_number) || 0,
        prURL: text(f.pr_url),
        checks: text(f.checks),
        profile: text(f.profile),
        stale: !!f.stale,
        quota: text(f.quota_wait?.label),
        live: s && s.state === 'working' ? (s.summary || s.tool) : '',
        liveState: s ? s.state : '',
      };
      if (!matches(q, row.id, row.title, row.state, row.detail, row.next, row.agent)) continue;
      byKey[groupKey(line)].rows.push(row);
    }
    return groups;
  };

  // One line of facts per task, without the repeats that the state and the
  // detail string both carry ("rolling out · no agent · rolling out"), and
  // without what isn't state at all: which agent kind claimed it, the profile
  // it resolves to, or a second naming of the same pull request.
  const subline = (r) => {
    const detail = text(r.detail).split(' · ')
      .map((p) => p.trim())
      .filter((p) => p && !/^agent \S+$/.test(p))
      .map((p) => (p === 'no agent' ? 'nobody on it' : p.replace(/^RUN: /, 'run: ')));
    const prNamed = r.pr && detail.some((p) => p.includes(`#${r.pr}`));
    const seen = new Set();
    const parts = [
      r.state,
      r.state === 'blocked' && r.next ? (r.next === 'external' ? 'outside' : `after ${r.next}`) : '',
      ...detail,
      r.pr && !prNamed ? `PR #${r.pr}` : '',
      r.checks && !detail.some((p) => p.toLowerCase().includes(text(r.checks).toLowerCase())) ? r.checks : '',
      r.quota,
    ];
    return parts.map((p) => text(p).trim()).filter((p) => p && !seen.has(p.toLowerCase()) && seen.add(p.toLowerCase())).join(' · ');
  };

  // What a decision is, in words. The kind is the store's name for it.
  const kindWords = (kind) => ({
    prompt: 'approval', plan: 'plan', critical: 'urgent', decide: 'decide',
    proposal: 'proposal', run: 'command', question: 'question', merge: 'merge',
    result: 'result', auto: 'ran itself',
  }[text(kind)] || text(kind).replace(/_/g, ' '));

  const statusWords = (s) => (text(s) === 'needs_me' ? 'needs you' : text(s).replace(/_/g, ' '));

  // ---- operator actions ----

  // What the page says about an action's state.
  const describeAction = (a, label) => {
    const what = text(label) || text(a?.verb) || 'Action';
    const why = text(a?.why);
    const summary = text(a?.summary);
    switch (text(a?.state)) {
      case 'queued': return { text: `${what}: queued.`, tone: '' };
      case 'running': return { text: `${what}: running…`, tone: '' };
      case 'parked': return { text: `${what}: waiting on your answer${why ? ` (${why})` : ''}.`, tone: 'warn' };
      case 'done': return { text: `${what}: done${summary ? ` — ${summary}` : ''}.`, tone: 'ok' };
      case 'needs_tj': return { text: `${what}: needs you${why ? ` — ${why}` : ''}.`, tone: 'warn' };
      case 'blocked': return { text: `${what}: blocked${why ? ` — ${why}` : ''}.`, tone: 'err' };
      default: return { text: `${what}: ${text(a?.state) || 'sent'}.`, tone: '' };
    }
  };

  // A refusal the page answers with a chat draft instead: the session or
  // browser cannot give the passkey the action needs.
  // A declined, expired or failed verification is an error, never a reason
  // to route the action around the check.
  const needsPasskeyFallback = (status, message) => {
    const m = text(message);
    if (/this browser cannot complete the passkey check/i.test(m)) return true;
    return Number(status) === 403 && /^(per-action WebAuthn assertions are only used for self-host sessions|self-host WebAuthn mode is not active)$/.test(m);
  };

  // A decision's pending deadline, in a few words.
  const describeDeadline = (d, clock = (t) => new Date(t).toISOString()) => {
    const at = Date.parse(d?.at);
    if (!at) return '';
    const when = clock(at);
    if (text(d.on_timeout) === 'recommend') {
      const pick = Number(d.default) > 0 ? `takes ${d.default}${text(d.default_label) ? ` (${text(d.default_label)})` : ''}` : 'takes the recommendation';
      return `${pick} at ${when}`;
    }
    return `parks at ${when}`;
  };

  // A routine question held for a [decisions] batch, in a few words.
  const describeHeld = (at, clock = (t) => new Date(t).toISOString()) => {
    const t = Date.parse(at);
    if (!t) return '';
    return `held until ${clock(t)}`;
  };

  // ---- what happened without me ----

  // One decided or changed item as the server structures it.
  const catchupEvent = (e) => ({
    id: text(e?.id),
    task: text(e?.task),
    kind: text(e?.kind),
    stop: text(e?.stop),
    text: text(e?.text),
    answer: text(e?.answer),
    by: text(e?.by),
    via: text(e?.via),
    at: Date.parse(e?.at) || 0,
  });

  const feed = (snap, updates, readAt = 0) => {
    const items = list(updates)
      .filter((u) => u && text(u.change))
      .map((u) => ({ id: text(u.id), task: text(u.task), change: text(u.change), urgent: !!u.urgent, at: Date.parse(u.at) || 0 }))
      .sort((a, b) => b.at - a.at)
      .map((u) => ({ ...u, unread: u.at > readAt }));
    const decided = list(snap?.catchup?.decided_items).map(catchupEvent).filter((e) => e.text);
    const changes = list(snap?.catchup?.changed_items).map(catchupEvent).filter((e) => e.text);
    return { items, decided, changes, unread: items.filter((u) => u.unread).length + decided.length + changes.length };
  };

  // ---- the navigator ----

  // The one list the operator moves through. Every row carries a stable key
  // (selection survives a refresh) and, where it has one, the task it is
  // about, which is what the focus pane and the chat follow.
  const navRows = ({ snap, updates = [], sessions = [], filter = '', lens = 'work', later = new Set(), done = new Set(), readAt = 0, collapsed = new Set() } = {}) => {
    const rows = [];
    const q = text(filter).trim().toLowerCase();
    const section = (key, label, items, hint = '') => {
      rows.push({ type: 'header', key: `h:${key}`, group: key, label, hint, count: items.length, collapsed: collapsed.has(key) });
      if (!collapsed.has(key)) rows.push(...items);
    };
    if (lens === 'updates') {
      const f = feed(snap, updates, readAt);
      const event = (kind, e, i) => {
        // A recorded answer says what was chosen, by whom and how.
        const answered = kind === 'auto' && e.kind !== 'auto';
        const shown = answered ? [e.text, e.by && `by ${e.by}`, e.via && `via ${e.via}`].filter(Boolean).join(' · ') : e.text;
        const raw = [e.task, shown].filter(Boolean).join(' ');
        return { type: 'event', key: `e:${kind}:${e.id || i}:${raw}`, task: e.task, stop: e.stop, text: shown, raw, kind: answered ? 'answered' : kind, at: e.at, unread: true };
      };
      const auto = f.decided.map((e, i) => event('auto', e, i)).filter((r) => matches(q, r.raw));
      const changed = f.changes.map((e, i) => event('change', e, i)).filter((r) => matches(q, r.raw));
      const recent = f.items
        .map((u) => ({ type: 'event', key: `e:update:${u.id || `${u.task}:${u.at}`}`, task: u.task, stop: '', text: u.change, raw: `${u.task} ${u.change}`, kind: 'update', at: u.at, unread: u.unread, urgent: u.urgent }))
        .filter((r) => matches(q, r.raw));
      section('auto', 'Ran without you', auto, 'significant steps, noted');
      section('change', 'Changed', changed, 'since you last cleared');
      section('update', 'Last 24 hours', recent, 'task updates');
      return rows;
    }
    const queue = buildQueue(snap, later, done);
    const queued = new Set(queue.map((a) => text(a.task)));
    const alerts = list(snap?.degraded_sources)
      .filter((d) => d && typeof d === 'object' && matches(q, d.source, d.state, d.last_error))
      .map((d) => ({ type: 'health', key: `health:${text(d.source)}`, source: text(d.source), degraded: d, group: 'alerts' }));
    if (alerts.length) section('alerts', 'System alerts', alerts, 'degraded or stale sources');
    const decisions = queue
      .filter((a) => matches(q, a.task, a.title, a.kind, a.question))
      .map((a) => ({ type: 'decision', key: `d:${actionID(a)}`, task: text(a.task), action: a, later: later.has(actionID(a)) }));
    section('you', 'Needs you', decisions, 'only you can clear these');
    for (const g of workGroups(snap, { filter, sessions, queued })) {
      if (!g.rows.length) continue;
      section(g.key, g.label, g.rows.map((row) => ({ type: 'task', key: `t:${row.id}`, task: row.id, row, group: g.key })), g.hint);
    }
    return rows;
  };

  const selectable = (row) => !!row && row.type !== 'header';

  // Move the selection by `delta` selectable rows from `key`, clamped.
  const moveSelection = (rows, key, delta) => {
    const items = rows.filter(selectable);
    if (!items.length) return '';
    const at = items.findIndex((r) => r.key === key);
    if (at < 0) return items[delta < 0 ? items.length - 1 : 0].key;
    return items[Math.max(0, Math.min(items.length - 1, at + delta))].key;
  };

  // The first row of the next (or previous) section.
  const moveSection = (rows, key, delta) => {
    const heads = [];
    rows.forEach((r, i) => { if (r.type === 'header' && selectable(rows[i + 1])) heads.push(i + 1); });
    if (!heads.length) return '';
    const at = rows.findIndex((r) => r.key === key);
    if (at < 0) return rows[heads[0]].key;
    const cur = heads.reduce((best, h, i) => (h <= at ? i : best), 0);
    return rows[heads[Math.max(0, Math.min(heads.length - 1, cur + delta))]].key;
  };

  // After an item leaves the list, select what took its place: the next
  // surviving row after it, else the nearest one before it.
  const selectionAfter = (before, after, key) => {
    const items = after.filter(selectable);
    if (items.some((r) => r.key === key)) return key;
    if (!items.length) return '';
    const alive = new Set(items.map((r) => r.key));
    const old = before.filter(selectable);
    const at = old.findIndex((r) => r.key === key);
    if (at >= 0) {
      for (let i = at + 1; i < old.length; i++) if (alive.has(old[i].key)) return old[i].key;
      for (let i = at - 1; i >= 0; i--) if (alive.has(old[i].key)) return old[i].key;
    }
    return items[0].key;
  };

  // The automation picture the top bar keeps in view.
  const summarize = (snap, { updates = [], readAt = 0, later = new Set(), done = new Set() } = {}) => {
    const queue = buildQueue(snap, later, done);
    const groups = workGroups(snap, { queued: new Set(queue.map((a) => text(a.task))) });
    const count = (key) => groups.find((g) => g.key === key)?.rows.length || 0;
    const f = feed(snap, updates, readAt);
    return {
      needYou: queue.length,
      working: count('working'),
      shipping: count('shipping'),
      waiting: count('waiting'),
      idle: count('idle'),
      ranWithoutYou: f.decided.filter((e) => e.kind === 'auto').length,
      unread: f.unread,
      parked: Number(snap?.catchup?.parked_count) || 0,
      breakers: list(snap?.breakers).length,
      alerts: list(snap?.degraded_sources).length,
    };
  };

  // ---- command palette ----

  // Subsequence match that rewards word starts and runs; -1 is no match.
  const fuzzyScore = (query, target) => {
    const q = text(query).toLowerCase().replace(/\s+/g, '');
    const t = text(target).toLowerCase();
    if (!q) return 0;
    let score = 0;
    let at = -1;
    let run = 0;
    for (const ch of q) {
      const next = t.indexOf(ch, at + 1);
      if (next < 0) return -1;
      const wordStart = next === 0 || /[\s\-_/:.]/.test(t[next - 1]);
      run = next === at + 1 ? run + 1 : 0;
      score += 1 + (wordStart ? 3 : 0) + run * 2 - Math.min(next - at - 1, 4) * 0.25;
      at = next;
    }
    return score - t.length * 0.01;
  };

  // A match in the title outranks one in the hidden keywords, and keywords
  // never count against a title for being long.
  const commandScore = (query, c) => Math.max(fuzzyScore(query, c?.title), c?.keywords ? fuzzyScore(query, c.keywords) - 2 : -1);
  const rankCommands = (commands, query, limit = 12) => list(commands)
    .map((c, i) => ({ c, i, s: commandScore(query, c) }))
    .filter((x) => x.s >= 0)
    .sort((a, b) => b.s - a.s || a.i - b.i)
    .slice(0, limit)
    .map((x) => x.c);

  const ago = (ms, now = Date.now()) => {
    if (!ms) return '';
    const s = Math.max(0, Math.round((now - ms) / 1000));
    if (s < 45) return 'now';
    if (s < 3600) return `${Math.round(s / 60)}m`;
    if (s < 86400) return `${Math.round(s / 3600)}h`;
    return `${Math.round(s / 86400)}d`;
  };

  // ---- staying current ----

  // GET /desk/stream says when something changed. Without it the page polls
  // at its usual rate; while it is connected the polls are only a safety net.
  const POLL = Object.freeze({ snapshot: 20000, updates: 60000 });
  const POLL_LIVE = Object.freeze({ snapshot: 120000, updates: 300000 });
  const pollEvery = (live) => (live ? POLL_LIVE : POLL);

  // Whether a poll timer's tick should fetch: the last fetch (by a poll or
  // anything else) is at least `every` old, give or take the tick.
  const pollDue = ({ now, lastAt = 0, every }) => now - lastAt >= every - 1000;

  // A `change` frame is a hint, never data: {seq, kinds, tasks, more}, where
  // `more` says the frame stands for more than it lists. Anything that does
  // not parse reads as "something changed, refresh everything".
  const EVERYTHING = Object.freeze({ seq: 0, kinds: Object.freeze([]), tasks: Object.freeze([]), more: true });
  const parseChange = (data) => {
    let v = data;
    if (typeof data === 'string') {
      try { v = JSON.parse(data); } catch { return EVERYTHING; }
    }
    if (!v || typeof v !== 'object' || Array.isArray(v)) return EVERYTHING;
    const strings = (a, max) => list(a).filter((x) => typeof x === 'string' && x).slice(0, max);
    return { seq: Number.isSafeInteger(v.seq) && v.seq > 0 ? v.seq : 0, kinds: strings(v.kinds, 32), tasks: strings(v.tasks, 128), more: !!v.more };
  };

  // Changes that arrive before the page has refetched are one refetch.
  const mergeChanges = (a, b) => {
    if (!a) return b;
    if (!b) return a;
    return { seq: Math.max(a.seq || 0, b.seq || 0), kinds: [...new Set([...list(a.kinds), ...list(b.kinds)])], tasks: [...new Set([...list(a.tasks), ...list(b.tasks)])], more: !!(a.more || b.more) };
  };

  // Whether a change may have touched what is shown for `task`.
  const changeTouches = (change, task) => !!task && !!change && (!!change.more || list(change.tasks).includes(task));

  // How long to wait before refetching the snapshot after a change: a
  // moment when the page is quiet, and never more often than `gap` while
  // changes keep coming (a busy fleet writes a note every few seconds).
  const reloadDelay = ({ now, lastLoadAt = 0, debounce = 400, gap = 4000 }) => Math.max(debounce, lastLoadAt + gap - now);

  // The server pings a quiet stream every 25 seconds. A stream that has
  // said nothing for this long is a dead connection the browser has not
  // noticed yet (a phone that changed networks): the page treats it as down.
  const STREAM_SILENT_MS = 70000;
  const streamSilent = ({ now, lastAt = 0 }) => now - lastAt > STREAM_SILENT_MS;

  // How long to wait before opening the stream again after it closed for
  // good: 2s, doubling to a minute.
  const streamBackoff = (attempt) => Math.min(60000, 2000 * 2 ** Math.max(0, Math.min(Number(attempt) || 0, 10)));

  // ---- browser notifications ----

  // The server has already coalesced everything after the cursor into at
  // most one card (desk_notifications.go). The page's only decisions are
  // whether the operator needs it and where the cursor goes next.
  //
  // A focused desk doesn't get a card about what's on screen, and its
  // cursor still advances, so looking away later doesn't replay what was
  // already seen. Quiet hours hold both the card and the cursor: the same
  // work comes back as one card when the window ends, unless the operator
  // is looking at the desk by then.
  const notificationPlan = ({ view, focused = false, cursor = 0 } = {}) => {
    const latest = Number.isSafeInteger(view?.latest_seq) && view.latest_seq > 0 ? view.latest_seq : 0;
    if (!latest) return { show: null, cursor: cursor || 0 };
    if (focused) return { show: null, cursor: latest };
    if (view.quiet) return { show: null, cursor: cursor || 0 };
    const card = view.notification;
    const show = card && text(card.title) ? {
      title: text(card.title),
      body: text(card.body),
      urgent: !!card.urgent,
      task: text(card.task),
      // One tag per level, so a later quiet card can't replace a question
      // that's still waiting on screen.
      tag: card.urgent ? 'quartermaster-needs-you' : 'quartermaster',
    } : null;
    return { show, cursor: latest };
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskModel = Object.freeze({
    actionID, takesText, catchupEvent, describeAction, describeDeadline, describeHeld, needsPasskeyFallback, buildQueue, choicesFor, recommendedChoice, defaultVerb, describeVerb,
    closable, GROUPS, groupKey, sessionsByTask, workGroups, subline, kindWords, statusWords, feed, navRows, selectable, moveSelection,
    moveSection, selectionAfter, summarize, fuzzyScore, rankCommands, ago,
    pollEvery, pollDue, parseChange, mergeChanges, changeTouches, reloadDelay, streamBackoff, streamSilent, notificationPlan,
  });
})(typeof globalThis === 'undefined' ? this : globalThis);
