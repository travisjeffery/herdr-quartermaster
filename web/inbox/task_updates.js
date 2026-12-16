// A disclosure on the authenticated Activity pane, not another task timeline.
// Persist only an opt-in and opaque read cursors; always re-authorize the data.
(() => {
  'use strict';
  const anchor = document.querySelector('#activity .ga-head');
  if (!anchor || document.getElementById('task-updates')) return;
  const node = (tag, text) => {
    const el = document.createElement(tag);
    if (text) el.textContent = text;
    return el;
  };
  const get = key => { try { return localStorage.getItem(key); } catch { return null; } };
  const put = (key, v) => { try { localStorage.setItem(key, v); } catch { /* private browsing */ } };
  const pref = 'qm-task-updates-v1';
  const panel = node('details'); panel.id = 'task-updates';
  const title = node('summary', 'Task updates · off in this browser');
  const info = node('p', 'Last 24 hours · up to 12 attention updates and 12 routine updates. Close to turn off live catch-up in this browser.');
  const status = node('p'); status.setAttribute('role', 'status');
  const rows = node('div');
  const read = node('button', 'Mark catch-up read'); read.type = 'button'; read.className = 'btn'; read.disabled = true;
  const background = node('p');
  const help = node('details'); const how = node('summary', 'Set up private desktop notices');
  help.append(how, node('p', 'On the ticker machine, set enabled = false under [desktop], then private_desktop = true under [notify] with outbound delivery enabled. Restart the ticker to load the configuration. A local user notification session is required. Check quartermaster notify status for the last attempt. This page does not change settings or send a test.'), node('p', 'Only urgent changes request a generic local notice. Routine updates stay here. No browser push, phone push or fallback destination. Other configured alerts are independent.'));
  panel.append(title, info, status, rows, read, background, help);
  anchor.after(panel);
  const backgrounds = {
    off: 'Private desktop: off. No background notices from this feature.',
    configured: 'Private desktop: configured on the ticker host; delivery not confirmed.',
    queued: 'Private desktop: waiting for dispatch. No submission yet for the queued notice.',
    submitted: 'Private desktop: last submission accepted. Display and readback are unknown.',
    unconfirmed: 'Private desktop: last delivery unconfirmed. Check ticker session and notify status.',
  };
  let view, marker, scopeKey, timer, request, generation = 0, lastRender = '';
  // Remember late arrivals independently of ordering. Compact old IDs into a
  // time floor only at the hard limit; never retain captions or task IDs.
  const loadMarker = () => {
    try {
      const m = JSON.parse(get(scopeKey));
      if (m && Number.isFinite(m.floor) && m.seen && typeof m.seen === 'object') return m;
    } catch { /* unavailable or corrupt storage */ }
    return marker || {floor:0, seen:{}};
  };
  const unread = u => Date.parse(u.at) > marker.floor && !Object.hasOwn(marker.seen, u.id);
  const validTask = id => typeof id === 'string' && /^[a-z\d][\w.-]{0,127}$/i.test(id) && !/[\r\n]|\.\.|\.$|\.json$/i.test(id) && !/^(global|resolve)$/i.test(id);
  const clear = msg => {
    view = null; lastRender = ''; rows.replaceChildren(); status.textContent = msg; read.disabled = true; background.textContent = '';
    title.textContent = panel.open ? 'Task updates' : 'Task updates · off in this browser';
  };
  const render = () => {
    const signature = JSON.stringify([view.updates, view.partial, view.limited, view.desktop, marker]); if (signature === lastRender) return;
    lastRender = signature;
    const updates = view.updates.filter(u => validTask(u.task));
    const n = updates.filter(unread).length;
    const urgent = updates.filter(u => u.urgent && unread(u)).length;
    title.textContent = 'Task updates · ' + n + ' unread';
    read.disabled = !n;
    const message = (urgent ? urgent + ' unread requiring attention. ' : '') + (view.partial ? 'Some update sources are unavailable. ' : '') + (view.limited ? 'Newest updates shown; older changes omitted. ' : '') + (updates.length ? '' : 'No recent updates.');
    if (message !== status.textContent) status.textContent = message;
    background.textContent = backgrounds[view.desktop] || 'Private desktop: status unavailable.';
    const content = [];
    for (const lane of [true, false]) {
      const groups = new Map();
      for (const u of updates.filter(u => Boolean(u.urgent) === lane)) {
        if (!groups.has(u.task)) groups.set(u.task, []);
        groups.get(u.task).push(u);
      }
      if (!groups.size) continue;
      content.push(node('h3', lane ? 'Attention requested' : 'Routine summary'));
      const list = node('ul');
      for (const [task, items] of groups) {
        const li = node('li'); const link = node('a', task); link.href = '/desk/tasks/' + encodeURIComponent(task);
        const changes = [...new Set(items.map(u => u.change))].join(' · ');
        const count = items.filter(unread).length;
        const time = node('time', new Date(items[0].at).toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'})); time.dateTime = items[0].at; time.title = new Date(items[0].at).toLocaleString();
        li.append(link, node('span', changes + (lane ? ' — review task' : '')), time, node('small', count ? count + ' unread' : 'Read'));
        list.append(li);
      }
      content.push(list);
    }
    const focused = rows.contains(document.activeElement) ? document.activeElement.getAttribute('href') : null;
    rows.replaceChildren(...content);
    if (focused) [...rows.querySelectorAll('a')].find(a => a.getAttribute('href') === focused)?.focus({preventScroll:true});
  };
  const stop = () => { generation++; clearTimeout(timer); request?.abort(); request = null; };
  const refresh = async () => {
    if (!panel.open || document.hidden || request) return;
    clearTimeout(timer);
    const gen = generation; request = new AbortController();
    const controller = request;
    const deadline = setTimeout(() => controller.abort(), 15000);
    try {
      const res = await fetch('/desk.json?view=task-updates', {credentials:'same-origin', cache:'no-store', redirect:'error', signal:request.signal});
      if (gen !== generation) return;
      if (res.status === 401 || res.status === 403) {
        stop(); clear('Access unavailable. Unlock or reopen Desk to see updates.'); return;
      }
      if (!res.ok) throw new Error();
      const v = await res.json();
      if (gen !== generation) return;
      if (v.version !== 1 || !/^[0-9a-f]{32}$/.test(v.scope) || !Array.isArray(v.updates) || v.updates.length > 24) throw new Error();
      const key = pref + '.' + v.scope;
      if (key !== scopeKey) { marker = null; scopeKey = key; }
      marker = loadMarker(); view = v; render();
    } catch { if (gen === generation) clear('Updates unavailable. Retrying while Desk is open.'); }
    finally { clearTimeout(deadline); if (gen === generation) { request = null; timer = setTimeout(refresh, 20000); } }
  };
  read.addEventListener('click', () => {
    if (!view) return;
    marker = loadMarker();
    for (const u of view.updates) marker.seen[u.id] = Date.parse(u.at);
    const times = Object.values(marker.seen).sort((a,b) => b-a);
    if (times.length > 128) {
      marker.floor = Math.max(marker.floor, times[128]);
      marker.seen = Object.fromEntries(Object.entries(marker.seen).filter(([,t]) => t > marker.floor));
    }
    put(scopeKey, JSON.stringify(marker)); render();
  });
  panel.addEventListener('toggle', () => {
    put(pref, panel.open ? '1' : '0'); stop(); clear(panel.open ? 'Checking for updates…' : '');
    if (panel.open) refresh();
  });
  document.addEventListener('visibilitychange', () => {
    stop(); clear('Checking for updates…'); if (!document.hidden) refresh();
  });
  window.addEventListener('pagehide', () => { stop(); clear(''); });
  window.addEventListener('pageshow', e => { if (e.persisted) refresh(); });
  panel.open = get(pref) === '1';
})();
