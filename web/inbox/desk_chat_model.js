((root) => {
  'use strict';

  // Desk chat model: the pure reducer behind the conversation with the desk
  // agent, and what a reply to one specific message sends and shows.
  //
  // Protocol: /desk/snapshot for the tail, then SSE /desk/events from its
  // cursor. Events are deduplicated by seq, and an assistant_message replaces
  // the streamed deltas of the same turn.
  //
  // A reply is sent as a `reply_to` field naming the message by the id the
  // timeline has for it (a desk message's turn, an input's id), with the
  // selected part when only part was picked. The text stays what was typed.
  // The desk daemon checks the reference and writes the header and quote the
  // model reads, since a disposable model session cannot see a message by
  // its id; the admitted event carries the resolved reference back, and it
  // is drawn from that. Messages sent before this carried the header and
  // quote in their text, and those are still read for the history.
  //
  // Parallel lanes: a message sent with mode "parallel" runs at once in a
  // lane of its own beside the main conversation. Its events carry `lane`;
  // its turn is an entry like any other, badged with the lane, and only the
  // main lane's turns make the desk "busy" (what a plain message joins).

  const text = (v) => (typeof v === 'string' ? v : v == null ? '' : String(v));
  const list = (v) => (Array.isArray(v) ? v : []);

  const TOOL_LINE = /^\s*\[tool call: [^\]]*\]\s*$/;
  // Drop the daemon's "[tool call: …]" lines outside code fences.
  const stripToolLines = (s) => {
    let fence = false;
    return text(s).split('\n').filter((line) => {
      if (/^\s*(```|~~~)/.test(line)) fence = !fence;
      return fence || !TOOL_LINE.test(line);
    }).join('\n').replace(/\n{3,}/g, '\n\n').trim();
  };

  // Stored failures from before the daemon deduplicated them carry the
  // provider error twice, plain and behind "Internal error:". Keep the
  // plain line and drop any line that only repeats another.
  const errorOnce = (s) => {
    const lines = text(s).split('\n');
    return lines.filter((line, i) => {
      const t = line.trim();
      return !t || !lines.some((other, j) => j !== i && other.trim() && (other.trim() === t ? j < i : t.includes(other.trim())));
    }).join('\n').trim();
  };

  const createModel = () => ({ streamID: '', lastSeq: 0, entries: [], byKey: new Map(), status: { alive: false, busy: false, phase: '', parallelCap: 0 } });

  // The main lane is busy while one of its turns streams; lane turns run beside it.
  const mainBusy = (m) => m.entries.some((x) => x.role === 'desk' && x.streaming && !x.lane);
  // How many lane turns are in progress.
  const lanesRunning = (m) => m.entries.filter((x) => x.role === 'desk' && x.streaming && x.lane).length;
  // Whether the main lane is waiting out a retry backoff rather than working.
  const mainRetrying = (m) => m.entries.some((x) => x.role === 'desk' && x.streaming && x.retry && !x.lane);

  // New activity in a turn pi is retrying means the next attempt is running,
  // so the failed attempt's error stops being what the turn shows.
  const clearRetry = (e) => { if (e?.retry) { e.retry = null; e.error = false; e.errorText = ''; } };

  const entryFor = (m, key, make) => {
    let e = m.byKey.get(key);
    if (!e) { e = make(); e.key = key; m.byKey.set(key, e); m.entries.push(e); }
    return e;
  };

  // Inputs the system admits on its own (delegation results, wakeups) share
  // the timeline with the operator's messages but are not theirs.
  const originOf = (ev) => (/^quartermaster-/.test(text(ev.client_id)) || /^(handoff|wake)-/.test(text(ev.input_id)) ? 'system' : 'you');

  const deskEntry = (ev, seq) => ({ role: 'desk', turn: text(ev.turn_id), inputID: text(ev.input_id), lane: text(ev.lane), seq, at: ev.at, parts: [], live: '' });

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
      e.reply = sentReply(ev.reply_to);
      e.origin = originOf(ev);
      e.attachments = list(ev.attachments).map((a) => text(a?.id ?? a)).filter(Boolean);
      e.lane = text(ev.lane);
      e.state = 'admitted';
    } else if (kind === 'input_state') {
      const e = m.byKey.get(`in:${ev.input_id}`);
      if (e) { e.state = text(ev.input_state); e.notice = text(ev.notice || ev.reason); }
      if (ev.input_state === 'uncertain' || ev.input_state === 'rejected') {
        for (const t of m.entries) if (t.role === 'desk' && t.inputID === ev.input_id) { t.streaming = false; t.tool = ''; t.thinking = false; t.retry = null; }
      }
    } else if (kind === 'turn_start') {
      // Daemons before turn_retry named each retry a fresh turn and never
      // ended the failed attempt, so stored history has a red card per
      // attempt. An unsettled turn for the same input is this turn: keep
      // what it said, drop the attempt's error, and follow the new id.
      const open = text(ev.input_id) && !m.byKey.has(`turn:${ev.turn_id}`)
        ? m.entries.find((t) => t.role === 'desk' && t.streaming && t.inputID === text(ev.input_id)) : null;
      let e;
      if (open) {
        m.byKey.delete(open.key);
        e = open;
        e.key = `turn:${ev.turn_id}`; e.turn = text(ev.turn_id);
        e.error = false; e.errorText = ''; e.retry = null; e.live = ''; e.tool = ''; e.thinking = false;
        m.byKey.set(e.key, e);
      } else {
        e = entryFor(m, `turn:${ev.turn_id}`, () => deskEntry(ev, seq));
        e.inputID = e.inputID || text(ev.input_id);
      }
      e.streaming = true;
      e.coded = text(ev.reason) === 'handled_without_model';
      if (!e.lane) m.status.busy = true;
    } else if (kind === 'assistant_thinking_delta') {
      const e = m.byKey.get(`turn:${ev.turn_id}`);
      if (e && e.streaming) { clearRetry(e); e.thinking = true; }
    } else if (kind === 'assistant_text_delta') {
      const e = entryFor(m, `turn:${ev.turn_id}`, () => ({ ...deskEntry(ev, seq), streaming: true }));
      if (e.settledLive) {
        // The snapshot settled this turn too early; it is still streaming.
        e.parts.pop();
        e.live = e.settledLive;
        e.settledLive = '';
        e.streaming = true;
        if (!e.lane) m.status.busy = true;
      }
      clearRetry(e);
      e.thinking = false;
      e.live = text(e.live) + text(ev.delta);
    } else if (kind === 'assistant_message') {
      const e = entryFor(m, `turn:${ev.turn_id}`, () => deskEntry(ev, seq));
      // The final text replaces any streamed text the snapshot settled.
      if (e.settledLive) { e.parts = []; e.settledLive = ''; }
      clearRetry(e);
      const body = stripToolLines(ev.text);
      // A failure is held apart from the turn's parts: pi may retry it away,
      // and four attempts at one limit are still one error.
      if (ev.error) { if (body) e.errorText = errorOnce(body); e.error = true; }
      else { if (body) e.parts.push(body); e.error = false; e.errorText = ''; }
      e.live = '';
      e.thinking = false;
      if (ev.model) e.model = text(ev.model);
    } else if (kind === 'tool_start' || kind === 'tool_update') {
      const e = m.byKey.get(`turn:${ev.turn_id}`);
      if (e) { clearRetry(e); e.tool = text(ev.tool_summary) || text(ev.tool_name); e.thinking = false; }
    } else if (kind === 'tool_end') {
      const e = m.byKey.get(`turn:${ev.turn_id}`);
      if (e) e.tool = '';
    } else if (kind === 'turn_retry') {
      const e = entryFor(m, `turn:${ev.turn_id}`, () => ({ ...deskEntry(ev, seq), streaming: true }));
      e.streaming = true; e.tool = ''; e.thinking = false; e.live = '';
      if (!e.errorText) e.errorText = stripToolLines(ev.notice);
      if (e.errorText) e.error = true;
      e.retry = { attempt: Number(ev.attempt) || 0, max: Number(ev.max_attempts) || 0 };
      if (!e.lane) m.status.busy = true;
    } else if (kind === 'turn_end') {
      const e = m.byKey.get(`turn:${ev.turn_id}`);
      if (e) {
        e.streaming = false; e.tool = ''; e.thinking = false; e.retry = null;
        if (e.live && !e.parts.length && !e.errorText) e.parts.push(stripToolLines(e.live));
        e.live = '';
      }
      m.status.busy = mainBusy(m);
    } else if (kind === 'session_rotated') {
      // Disposable desks rotate after every turn; only a rotation someone
      // asked for is worth a line.
      if (text(ev.reason) !== 'disposable') entryFor(m, `sys:${seq}`, () => ({ role: 'system', seq, at: ev.at, text: 'New context started.' }));
    } else if (kind === 'daemon_notice' && ev.error) {
      entryFor(m, `sys:${seq}`, () => ({ role: 'system', seq, at: ev.at, text: text(ev.notice) || 'Desk error.', error: true }));
    }
    return true;
  };

  const applySnapshot = (snap) => {
    const m = createModel();
    m.streamID = text(snap?.stream_id);
    const status = snap?.status || {};
    m.status = { alive: !!status.alive, busy: !!status.busy || status.phase === 'busy', phase: text(status.phase), parallelCap: Number(status.parallel_cap) || 0 };
    for (const ev of list(snap?.events)) applyEvent(m, { ...ev, stream_id: m.streamID });
    m.lastSeq = Math.max(m.lastSeq, Number(snap?.last_seq) || 0);
    // A replayed turn still marked streaming is settled unless the desk says
    // it is busy on that very input.
    const active = text(status.active_input || status.in_flight_input);
    const lanes = new Set(list(status.parallel_inputs).map(text));
    for (const e of m.entries) {
      const running = e.lane ? lanes.has(e.inputID) : m.status.busy && e.inputID && e.inputID === active;
      if (e.role === 'desk' && e.streaming && !running) {
        e.streaming = false; e.tool = ''; e.thinking = false; e.retry = null;
        // Keep the raw text: a later delta resumes it, a final message replaces it.
        if (e.live && !e.parts.length) { e.parts.push(stripToolLines(e.live)); e.settledLive = e.live; }
        e.live = '';
      }
    }
    m.status.busy = m.status.busy && mainBusy(m);
    for (const rec of list(snap?.uncertain_inputs)) {
      const e = m.byKey.get(`in:${rec.input_id}`);
      if (e) e.state = 'uncertain';
    }
    return m;
  };

  // ---- replies ----

  // The header and quote older messages carried in their text.
  const REPLY = /^\[replying to (the desk's message|my message|an automated update)(?: from ([0-9]{1,2}:[0-9]{2}))? \(([A-Za-z0-9][A-Za-z0-9._:-]{0,127})\)\]\n((?:>[^\n]*\n?)+)\n?([\s\S]*)$/;
  const WHO_BACK = { "the desk's message": 'desk', 'my message': 'you', 'an automated update': 'system' };
  // A selection longer than this says no more than its start does.
  const SELECTION_MAX = 4000;

  // The part of a message worth quoting: enough to stand on its own for a
  // model that has never seen the original, short enough to stay a reference.
  // The desk daemon bounds the quote it writes the same way.
  const excerpt = (raw, { maxChars = 600, maxLines = 8 } = {}) => {
    const lines = text(raw).replace(/\r\n?/g, '\n').trim().replace(/\n{3,}/g, '\n\n').split('\n');
    let out = lines.slice(0, maxLines).join('\n');
    let cut = lines.length > maxLines;
    if (out.length > maxChars) { out = out.slice(0, maxChars).replace(/\s+\S*$/, ''); cut = true; }
    return cut ? `${out.trimEnd()} …` : out;
  };

  const decodeReply = (raw) => {
    const m = text(raw).match(REPLY);
    if (!m) return null;
    const quote = m[4].split('\n').filter((l) => l.startsWith('>')).map((l) => l.replace(/^> ?/, '')).join('\n').trim();
    return { who: WHO_BACK[m[1]] || 'desk', time: m[2] || '', ref: m[3], quote, body: m[5].trim() };
  };

  // What the operator wrote, without any reply header it was sent under.
  const bodyOf = (raw) => decodeReply(raw)?.body ?? text(raw);

  // A reply target is addressed by the ID the timeline already has for it.
  const refOf = (e) => (e?.role === 'desk' ? text(e.turn) : e?.role === 'user' ? text(e.inputID) : '');
  const keyOfRef = (ref) => (/^(turn|code)-/.test(text(ref)) ? `turn:${ref}` : `in:${ref}`);

  // The reference the daemon resolved for an admitted reply.
  const sentReply = (r) => {
    const turn = text(r?.turn_id);
    const ref = turn || text(r?.input_id);
    if (!ref) return null;
    const who = ['desk', 'you', 'system'].includes(r.who) ? r.who : turn ? 'desk' : 'you';
    return { key: turn ? `turn:${ref}` : `in:${ref}`, ref, who, at: r.at || '', time: '', quote: text(r.quote) };
  };

  // The message a message replies to: {key, ref, who, at, time, quote}, with
  // `at` a timestamp (a resolved reference) or `time` an HH:MM (an older
  // in-text header).
  const replyOf = (e) => {
    if (e?.role !== 'user') return null;
    if (e.reply) return e.reply;
    const old = decodeReply(e.text);
    return old ? { key: keyOfRef(old.ref), ref: old.ref, who: old.who, at: '', time: old.time, quote: old.quote } : null;
  };

  const entryText = (e) => {
    if (!e) return '';
    if (e.role === 'desk') return [...list(e.parts), e.live ? stripToolLines(e.live) : '', text(e.errorText)].filter(Boolean).join('\n\n');
    if (e.role === 'user') return e.reply ? text(e.text) : bodyOf(e.text);
    return text(e.text);
  };

  // `quote` is shown while composing; `selected` is the part the operator
  // picked, sent for the daemon to quote instead of its own excerpt.
  const replyTarget = (e, { quote = '', time = '' } = {}) => {
    const ref = refOf(e);
    if (!ref) return null;
    const who = e.role === 'desk' ? 'desk' : e.origin === 'system' ? 'system' : 'you';
    const selected = text(quote).trim().slice(0, SELECTION_MAX);
    const picked = excerpt(selected) || excerpt(entryText(e));
    return picked ? { ref, who, time: /^[0-9]{1,2}:[0-9]{2}$/.test(time) ? time : '', quote: picked, selected } : null;
  };

  // A desk message is addressed by its turn, an input by its input id.
  const replyTo = (target) => {
    const ref = text(target?.ref);
    if (!ref) return null;
    const out = target.who === 'desk' ? { turn_id: ref } : { input_id: ref };
    if (text(target.selected)) out.quote = text(target.selected);
    return out;
  };

  // The desk's direct commands (desk_route.go) must reach it exactly as
  // typed: no task prefix and no reply reference.
  const DESK_ROUTE = /^(status\??|ack|answer|close)(\s|$)/i;
  const withContext = (raw, context) => {
    const body = text(raw).trim();
    if (!context || !body || DESK_ROUTE.test(body) || body.startsWith(`${context}:`)) return body;
    return `${context}: ${body}`;
  };

  // `/parallel <message>` (or Alt+Enter) sends a message to a lane of its
  // own; the prefix is not part of the message.
  const PARALLEL = /^\/parallel(?=\s|$)\s*/i;
  const parseParallel = (raw) => {
    const t = text(raw).trim();
    return PARALLEL.test(t) ? { body: t.replace(PARALLEL, ''), parallel: true } : { body: t, parallel: false };
  };

  // What POST /desk/messages is sent for a message: its text, the message
  // it replies to, and mode "parallel" for a lane of its own.
  const composeMessage = ({ body = '', context = '', reply = null, parallel = false } = {}) => {
    const b = text(body).trim();
    const out = DESK_ROUTE.test(b) ? { text: b } : { text: withContext(b, context) };
    if (!DESK_ROUTE.test(b)) {
      const to = replyTo(reply);
      if (to) out.reply_to = to;
    }
    if (parallel) out.mode = 'parallel';
    return out;
  };

  // The task a message is about: the `<id>: ` prefix the task chip adds.
  const TASK_PREFIX = /^([A-Za-z][A-Za-z0-9_-]*(?:\.[0-9]+)*):\s/;
  const taskOf = (raw) => text(raw).match(TASK_PREFIX)?.[1] || '';

  // The task of the main lane's running turn ('' when it names none or
  // nothing runs).
  const runningTask = (m) => {
    const entries = list(m?.entries);
    let turn = null;
    for (let i = entries.length - 1; i >= 0 && !turn; i--) if (entries[i].role === 'desk' && entries[i].streaming && !entries[i].lane) turn = entries[i];
    if (!turn) return '';
    const sent = m.byKey.get(`in:${turn.inputID}`);
    return sent ? taskOf(sent.text) : '';
  };

  // Whether to offer running a message about `context` alongside the main
  // lane: the desk is busy on something else and lanes are on.
  const offerAlongside = (m, context) => !!(m?.status?.busy && m.status.parallelCap > 0 && text(context) && runningTask(m) !== text(context));

  // The entries the log shows, in order; the message cursor moves over these.
  const visibleEntries = (m, limit = 160) => list(m?.entries)
    .filter((e) => e.role !== 'desk' || e.streaming || entryText(e))
    .slice(-limit);

  const lastDeskEntry = (m) => {
    const shown = visibleEntries(m);
    for (let i = shown.length - 1; i >= 0; i--) if (shown[i].role === 'desk' && entryText(shown[i])) return shown[i];
    return null;
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskChatModel = Object.freeze({
    createModel, applyEvent, applySnapshot, stripToolLines, withContext, composeMessage, excerpt, decodeReply, bodyOf,
    entryText, refOf, keyOfRef, replyOf, replyTarget, visibleEntries, lastDeskEntry,
    parseParallel, taskOf, runningTask, offerAlongside, lanesRunning, mainRetrying,
  });
})(typeof globalThis === 'undefined' ? this : globalThis);
