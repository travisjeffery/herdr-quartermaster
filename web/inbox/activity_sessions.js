// Sessions panel on the Activity view: each harness session's state, task,
// pane, current tool and age, from GET /desk/activity/sessions and kept live
// by the /desk/activity/sessions/stream Server-Sent Events stream (polling
// the JSON when the stream is unavailable). It renders text nodes only; its
// one action is a row's Open button, which asks this host to show that
// task's session in a herdr pane (POST /desk/activity/sessions/open).
(() => {
  const STATES = {
    waiting_on_user: 'Waiting on you',
    working: 'Working',
    stale: 'Quiet',
    idle: 'Idle',
    ended: 'Ended',
  };
  const POLL_MS = 15000;
  const DESK_CSRF_HEADER = 'X-Quartermaster-Desk';
  const DESK_CSRF_VALUE = '1';

  // openSession asks the desk host to open task's session in a pane and
  // resolves to the message to show.
  const openSession = async (fetchFn, url, task) => {
    try {
      const res = await fetchFn(url, {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: {'Content-Type': 'application/json', Accept: 'application/json', [DESK_CSRF_HEADER]: DESK_CSRF_VALUE},
        body: JSON.stringify({task}),
      });
      let body = {};
      try { body = await res.json(); } catch { /* an empty body keeps the status text */ }
      if (!res.ok) return {ok: false, message: body.reason || body.error || `Could not open (${res.status})`};
      return {ok: true, message: body.message || 'Opened'};
    } catch {
      return {ok: false, message: 'Could not reach the desk'};
    }
  };
  const MAX_STREAM_FAILURES = 3;

  const formatAge = secs => {
    const s = Math.max(0, Math.floor(Number(secs) || 0));
    if (s < 60) return `${s}s`;
    if (s < 3600) return `${Math.floor(s / 60)}m`;
    if (s < 172800) return `${Math.floor(s / 3600)}h`;
    return `${Math.floor(s / 86400)}d`;
  };

  // ageOf is a session's age now: its age when the snapshot was generated
  // plus the time since the snapshot arrived.
  const ageOf = (session, receivedAt, now) =>
    (Number(session.age_seconds) || 0) + Math.max(0, Math.floor((now - receivedAt) / 1000));

  const el = (doc, tag, cls, text) => {
    const node = doc.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined) node.textContent = String(text);
    return node;
  };

  const rowFor = (doc, s, receivedAt, now, root) => {
    const li = el(doc, 'li', 'ga-session');
    li.dataset.state = s.state || 'working';
    li.dataset.session = s.session_id || '';
    const head = el(doc, 'div', 'ga-session-head');
    head.append(
      el(doc, 'span', 'ga-session-state', STATES[s.state] || s.state || 'Working'),
      el(doc, 'span', 'ga-session-task', s.task || 'No task'),
      el(doc, 'span', 'ga-session-age', formatAge(ageOf(s, receivedAt, now))),
    );
    if (s.task && typeof root?.qmOpen === 'function') {
      const open = el(doc, 'button', 'ga-session-open', 'Open');
      open.type = 'button';
      open.dataset.task = s.task;
      open.title = 'Show this session in a herdr pane';
      open.onclick = () => root.qmOpen(s.task, open);
      head.append(open);
    }
    const meta = [s.harness, s.pane].filter(Boolean).join(' · ');
    const tool = s.tool ? `Running ${s.tool}` : (s.last_tool ? `Last ${s.last_tool}` : '');
    const detail = [tool, s.summary].filter(Boolean).join(' — ');
    li.append(head, el(doc, 'p', 'sub ga-session-meta', meta));
    if (detail) li.append(el(doc, 'p', 'ga-session-detail', detail));
    return li;
  };

  // render replaces the panel's rows with snapshot doc's sessions.
  const render = (root, snapshot, receivedAt = Date.now(), now = Date.now()) => {
    const doc = root.ownerDocument;
    const list = root.querySelector('.ga-sessions-list');
    const empty = root.querySelector('.empty');
    const sessions = Array.isArray(snapshot?.sessions) ? snapshot.sessions : [];
    list.replaceChildren(...sessions.map(s => rowFor(doc, s, receivedAt, now, root)));
    if (empty.dataset.text === undefined) empty.dataset.text = empty.textContent;
    empty.textContent = snapshot?.error || empty.dataset.text;
    empty.hidden = sessions.length > 0 && !snapshot?.error;
    root.hidden = false;
    return sessions.length;
  };

  // updateAges refreshes only the age text, so rows aren't rebuilt each second.
  const updateAges = (root, snapshot, receivedAt, now) => {
    const sessions = Array.isArray(snapshot?.sessions) ? snapshot.sessions : [];
    const rows = root.querySelectorAll('.ga-session-age');
    sessions.forEach((s, i) => {
      if (rows[i]) rows[i].textContent = formatAge(ageOf(s, receivedAt, now));
    });
  };

  const setLive = (root, mode) => {
    const badge = root.querySelector('.ga-sessions-live');
    if (!badge) return;
    badge.dataset.live = mode;
    badge.textContent = mode === 'live' ? 'Live' : (mode === 'polling' ? 'Updating every 15s' : '');
  };

  // start wires root to the JSON and the stream. deps are injectable for
  // tests: fetch, EventSource, setInterval, clearInterval, now.
  const start = (root, deps = {}) => {
    const fetchFn = deps.fetch || globalThis.fetch;
    const ES = deps.EventSource === undefined ? globalThis.EventSource : deps.EventSource;
    const every = deps.setInterval || globalThis.setInterval;
    const stopEvery = deps.clearInterval || globalThis.clearInterval;
    const now = deps.now || Date.now;
    const state = {snapshot: null, receivedAt: 0, source: null, poll: null, tick: null, failures: 0};
    if (root.dataset.open) {
      root.qmOpen = async (task, button) => {
        button.disabled = true;
        const result = await openSession(fetchFn, root.dataset.open, task);
        button.disabled = false;
        button.dataset.result = result.ok ? 'ok' : 'error';
        button.title = result.message;
        return result;
      };
    }

    const apply = snapshot => {
      state.snapshot = snapshot;
      state.receivedAt = now();
      render(root, snapshot, state.receivedAt, state.receivedAt);
    };
    const load = async () => {
      try {
        const res = await fetchFn(root.dataset.src, {credentials: 'same-origin', cache: 'no-store', headers: {Accept: 'application/json'}});
        if (!res.ok) return false;
        apply(await res.json());
        return true;
      } catch {
        return false;
      }
    };
    const poll = () => {
      if (state.poll) return;
      setLive(root, 'polling');
      state.poll = every(load, POLL_MS);
    };
    const stream = () => {
      if (!ES || !root.dataset.stream) {
        poll();
        return;
      }
      const source = new ES(root.dataset.stream, {withCredentials: true});
      state.source = source;
      source.addEventListener('sessions', ev => {
        try {
          apply(JSON.parse(ev.data));
          state.failures = 0;
          setLive(root, 'live');
        } catch { /* a malformed frame waits for the next one */ }
      });
      source.addEventListener('error', () => {
        state.failures += 1;
        if (state.failures >= MAX_STREAM_FAILURES) {
          source.close();
          state.source = null;
          poll();
        }
      });
    };
    // Ages keep counting between snapshots.
    state.tick = every(() => {
      if (state.snapshot) updateAges(root, state.snapshot, state.receivedAt, now());
    }, 1000);
    const ready = load().then(() => stream());
    return {
      state,
      ready,
      stop: () => {
        state.source?.close();
        if (state.poll) stopEvery(state.poll);
        if (state.tick) stopEvery(state.tick);
      },
    };
  };

  const api = {formatAge, ageOf, render, updateAges, start, openSession, STATES};
  if (typeof window !== 'undefined') window.qmActivitySessions = api;
  const root = typeof document !== 'undefined' && document.getElementById ? document.getElementById('ga-sessions') : null;
  if (root) start(root);
})();
