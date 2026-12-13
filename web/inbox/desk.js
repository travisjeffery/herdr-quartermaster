(() => {
  'use strict';

  const DRAFT_KEY = 'qm_desk_draft_v1';
  const CLIENT_ID_KEY = 'qm_desk_client_id_v1';
  const LAYOUT_KEY = 'qm_inbox_layout_v1';
  const TAB_KEY = 'qm_inbox_tab_v1';
  const AUTOREFRESH_KEY = 'qm_inbox_autorefresh';

  const storageGet = (store, key) => {
    try {
      return store.getItem(key);
    } catch {
      return null;
    }
  };

  const storageSet = (store, key, val) => {
    try {
      store.setItem(key, val);
    } catch {
      // Ignore storage quota or private-browsing failures.
    }
  };

  const storageRemove = (store, key) => {
    try {
      store.removeItem(key);
    } catch {
      // Ignore storage failures.
    }
  };

  const randomHex = (byteCount) => {
    const arr = new Uint8Array(byteCount);
    if (window.crypto && typeof window.crypto.getRandomValues === 'function') {
      window.crypto.getRandomValues(arr);
    } else {
      for (let i = 0; i < arr.length; i += 1) {
        arr[i] = Math.floor(Math.random() * 256);
      }
    }
    let out = '';
    for (const byte of arr) {
      out += byte.toString(16).padStart(2, '0');
    }
    return out;
  };

  const getClientId = () => {
    const existing = storageGet(window.localStorage, CLIENT_ID_KEY);
    if (existing && /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/.test(existing)) {
      return existing;
    }
    const id = `web-${randomHex(6)}`;
    storageSet(window.localStorage, CLIENT_ID_KEY, id);
    return id;
  };

  const newInputId = () => {
    const ts = Date.now().toString(36);
    return `web-${ts}-${randomHex(6)}`;
  };

  const loadDraftState = () => {
    const raw = storageGet(window.localStorage, DRAFT_KEY);
    if (!raw) {
      return { text: '', pendingInputId: '', pendingText: '' };
    }
    try {
      const parsed = JSON.parse(raw);
      return {
        text: typeof parsed.text === 'string' ? parsed.text : '',
        pendingInputId: typeof parsed.pendingInputId === 'string' ? parsed.pendingInputId : '',
        pendingText: typeof parsed.pendingText === 'string' ? parsed.pendingText : '',
      };
    } catch {
      return { text: '', pendingInputId: '', pendingText: '' };
    }
  };

  const saveDraftState = (draft) => {
    if (!draft.text && !draft.pendingInputId) {
      storageRemove(window.localStorage, DRAFT_KEY);
      return;
    }
    storageSet(
      window.localStorage,
      DRAFT_KEY,
      JSON.stringify({
        text: draft.text || '',
        pendingInputId: draft.pendingInputId || '',
        pendingText: draft.pendingText || '',
      }),
    );
  };

  const el = (tag, className, text) => {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  };

  const clearChildren = (node) => {
    while (node?.firstChild) {
      node.removeChild(node.firstChild);
    }
  };

  const formatShortTime = (iso) => {
    if (!iso) return '';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return '';
    return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  };

  const shortId = (id) => {
    if (!id) return '';
    return id.length > 14 ? id.slice(0, 14) : id;
  };

  const mapInputState = (raw) => {
    switch (raw) {
      case 'admitted':
        return { label: 'admitted', tone: 'med' };
      case 'inflight':
      case 'accepted':
        return { label: 'running', tone: 'med' };
      case 'completed':
        return { label: 'done', tone: 'ok' };
      case 'rejected':
        return { label: 'failed', tone: 'crit' };
      case 'uncertain':
        return { label: 'uncertain', tone: 'warn' };
      case 'reconciled':
        return { label: 'reconciled', tone: 'ok' };
      default:
        return { label: raw || 'pending', tone: '' };
    }
  };

  const isResultRefKind = (kind) =>
    kind === 'delegation_done' ||
    kind === 'delegation_failed' ||
    kind === 'delegation_blocked' ||
    kind === 'delegation_needs_tj';

  const fallbackCopy = (text, onDone) => {
    try {
      const ta = document.createElement('textarea');
      ta.value = text;
      ta.setAttribute('readonly', '');
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      document.execCommand('copy');
      document.body.removeChild(ta);
      onDone();
    } catch {
      // Clipboard fallback unavailable.
    }
  };

  const setupCopyButtons = () => {
    for (const btn of document.querySelectorAll('[data-copy]')) {
      btn.addEventListener('click', () => {
        const text = btn.getAttribute('data-copy') || '';
        const done = () => {
          const old = btn.textContent;
          btn.textContent = 'Copied';
          setTimeout(() => {
            btn.textContent = old;
          }, 1500);
        };
        if (navigator.clipboard?.writeText) {
          navigator.clipboard.writeText(text).then(done, () => fallbackCopy(text, done));
        } else {
          fallbackCopy(text, done);
        }
      });
    }
  };

  const setupResponsiveShell = () => {
    const shell = document.getElementById('qm-shell');
    if (!shell) return;

    const mobileTabs = document.querySelectorAll('[data-tab-target]');
    const layoutBtns = document.querySelectorAll('[data-layout-mode]');
    const hashToTab = {
      '#desk': 'desk',
      '#prompts': 'inbox',
      '#questions': 'inbox',
      '#parked': 'inbox',
      '#plans': 'inbox',
      '#proposals': 'inbox',
      '#ready': 'inbox',
      '#delegations': 'fleet',
      '#fleet': 'fleet',
    };

    const setTab = (rawTab) => {
      const tab = rawTab === 'desk' || rawTab === 'inbox' || rawTab === 'fleet' ? rawTab : 'inbox';
      shell.setAttribute('data-active-tab', tab);
      storageSet(window.sessionStorage, TAB_KEY, tab);
      for (const btn of mobileTabs) {
        const active = btn.getAttribute('data-tab-target') === tab;
        btn.classList.toggle('active', active);
        btn.setAttribute('aria-selected', active ? 'true' : 'false');
      }
    };

    const setLayout = (rawMode) => {
      const mode = rawMode === 'split' || rawMode === 'chat' || rawMode === 'inbox' ? rawMode : 'split';
      shell.setAttribute('data-layout', mode);
      storageSet(window.localStorage, LAYOUT_KEY, mode);
      for (const btn of layoutBtns) {
        const active = btn.getAttribute('data-layout-mode') === mode;
        btn.classList.toggle('active', active);
        btn.setAttribute('aria-pressed', active ? 'true' : 'false');
      }
    };

    for (const btn of mobileTabs) {
      btn.addEventListener('click', () => setTab(btn.getAttribute('data-tab-target')));
    }
    for (const btn of layoutBtns) {
      btn.addEventListener('click', () => setLayout(btn.getAttribute('data-layout-mode')));
    }
    for (const link of document.querySelectorAll('.badges a[href^="#"]')) {
      link.addEventListener('click', () => {
        const href = link.getAttribute('href');
        if (href && hashToTab[href]) setTab(hashToTab[href]);
      });
    }

    setLayout(storageGet(window.localStorage, LAYOUT_KEY) || 'split');
    const initialHashTab = hashToTab[window.location.hash];
    const savedTab = storageGet(window.sessionStorage, TAB_KEY);
    const defaultTab = shell.getAttribute('data-default-tab') || 'inbox';
    setTab(initialHashTab || savedTab || defaultTab);

    window.addEventListener('hashchange', () => {
      const mapped = hashToTab[window.location.hash];
      if (mapped) setTab(mapped);
    });
  };

  const parseJSONResponse = async (resp) => {
    const raw = await resp.text();
    try {
      return { status: resp.status, ok: resp.ok, body: JSON.parse(raw), raw };
    } catch {
      return { status: resp.status, ok: resp.ok, body: null, raw };
    }
  };

  const postJSON = async (path, payload) => {
    const resp = await fetch(path, {
      method: 'POST',
      credentials: 'same-origin',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json',
      },
      body: JSON.stringify(payload),
    });
    return parseJSONResponse(resp);
  };

  const computeStatusView = (state) => {
    if (state.revoked || state.connection === 'revoked') {
      return { dotClass: 'brand-dot err', label: 'Unauthorized', tone: 'tag crit' };
    }
    if (!state.alive || state.connection === 'offline') {
      return { dotClass: 'brand-dot', label: 'Offline (opt-in)', tone: 'tag' };
    }
    if (state.uncertain.length > 0) {
      const label = state.busy ? 'Busy · Uncertain' : `Uncertain (${state.uncertain.length})`;
      return { dotClass: 'brand-dot warn', label, tone: 'tag warn' };
    }
    if (state.connection === 'reconnecting') {
      return { dotClass: 'brand-dot warn', label: 'Reconnecting…', tone: 'tag warn' };
    }
    if (state.busy || state.phase === 'busy') {
      return { dotClass: 'brand-dot busy', label: 'Streaming', tone: 'tag med' };
    }
    if (state.phase === 'rotating') {
      return { dotClass: 'brand-dot warn', label: 'Rotating…', tone: 'tag warn' };
    }
    return { dotClass: 'brand-dot live', label: 'Live', tone: 'tag ok' };
  };

  const initDeskChat = () => {
    const panel = document.getElementById('desk-panel');
    if (!panel) return;

    const clientId = getClientId();
    const draft = loadDraftState();

    const dom = {
      headerDot: document.getElementById('qm-desk-dot'),
      headerPill: document.getElementById('qm-desk-pill'),
      headerPillState: document.getElementById('qm-desk-pill-state'),
      statusTag: document.getElementById('desk-status-tag'),
      sessionTag: document.getElementById('desk-session-tag'),
      rotateBtn: document.getElementById('desk-rotate-btn'),
      reconnectBtn: document.getElementById('desk-reconnect-btn'),
      banners: document.getElementById('desk-banners'),
      handoffWrap: document.getElementById('desk-handoff-strip'),
      timeline: document.getElementById('desk-timeline'),
      jumpBtn: document.getElementById('desk-jump-latest'),
      form: document.getElementById('desk-composer'),
      input: document.getElementById('desk-input'),
      sendBtn: document.getElementById('desk-send-btn'),
      statusText: document.getElementById('desk-composer-status'),
      draftMeta: document.getElementById('desk-draft-meta'),
    };

    const state = {
      alive: false,
      phase: 'none',
      busy: false,
      revoked: false,
      connection: 'connecting',
      streamId: '',
      lastSeq: 0,
      cursor: '',
      sessionId: '',
      generation: '',
      items: [],
      inputsById: {},
      turnsById: {},
      uncertain: [],
      handoffRefs: [],
      handoffOverflow: 0,
      ackedIds: {},
      openThinking: {},
      sending: false,
      rotating: false,
      abortCtrl: null,
      reconnectTimer: null,
      backoffMs: 1500,
      stickToBottom: true,
    };

    if (dom.input && draft.text) {
      dom.input.value = draft.text;
    }

    const updateDraftMeta = () => {
      if (!dom.draftMeta) return;
      const retryReady =
        draft.pendingInputId &&
        draft.pendingText &&
        dom.input &&
        dom.input.value === draft.pendingText;
      if (retryReady) {
        dom.draftMeta.textContent = `Retry ready (${shortId(draft.pendingInputId)})`;
        if (dom.sendBtn) dom.sendBtn.textContent = state.sending ? 'Sending…' : 'Retry send';
      } else if (draft.text) {
        dom.draftMeta.textContent = 'Draft saved locally';
        if (dom.sendBtn) dom.sendBtn.textContent = state.sending ? 'Sending…' : 'Send';
      } else {
        dom.draftMeta.textContent = '';
        if (dom.sendBtn) dom.sendBtn.textContent = state.sending ? 'Sending…' : 'Send';
      }
    };

    const setComposerNotice = (msg, tone) => {
      if (!dom.statusText) return;
      dom.statusText.textContent = msg || '';
      dom.statusText.className = tone || '';
    };

    const syncControls = () => {
      const view = computeStatusView(state);
      if (dom.headerDot) dom.headerDot.className = view.dotClass;
      if (dom.headerPillState) dom.headerPillState.textContent = view.label;
      if (dom.headerPill) {
        let pillState = '';
        if (state.alive) {
          pillState = state.uncertain.length > 0 ? ' warn' : ' live';
        }
        dom.headerPill.className = `pill desk-pill${pillState}`;
      }
      if (dom.statusTag) {
        dom.statusTag.textContent = view.label;
        dom.statusTag.className = view.tone;
      }
      if (dom.sessionTag) {
        if (state.sessionId) {
          dom.sessionTag.textContent = `session ${shortId(state.sessionId)}`;
          dom.sessionTag.classList.remove('hidden');
        } else {
          dom.sessionTag.classList.add('hidden');
        }
      }

      const canSend =
        state.alive && !state.revoked && !state.sending && Boolean(dom.input?.value.trim());
      if (dom.sendBtn) dom.sendBtn.disabled = !canSend;

      const canRotate =
        state.alive && !state.revoked && !state.busy && !state.rotating && state.phase !== 'rotating';
      if (dom.rotateBtn) {
        dom.rotateBtn.disabled = !canRotate;
        dom.rotateBtn.textContent = state.rotating ? 'Rotating…' : 'New context';
      }
      updateDraftMeta();
    };

    const buildUncertainItem = (rec) => {
      const item = el('div', 'uncertain-item');
      const head = el('div', 'uncertain-head');
      head.appendChild(el('span', 'mono', rec.input_id));
      const logLabel = rec.session_confirmed ? 'seen in session log' : 'not confirmed in session log';
      head.appendChild(el('span', 'tag warn', logLabel));
      item.appendChild(head);

      if (rec.text) {
        const preview = rec.text.length > 260 ? `${rec.text.slice(0, 260)}…` : rec.text;
        item.appendChild(el('div', 'uncertain-text', preview));
      }
      if (rec.error) {
        item.appendChild(el('div', 'desk-banner-body', rec.error));
      }

      const actions = el('div', 'uncertain-actions');
      const ackBtn = el('button', 'btn btn-sm btn-warn', 'Acknowledge & clear');
      ackBtn.type = 'button';
      ackBtn.disabled = !state.alive || state.revoked;
      ackBtn.addEventListener('click', () => reconcileUncertain(rec.input_id, ackBtn));
      actions.appendChild(ackBtn);

      if (rec.text) {
        const copyDraftBtn = el('button', 'btn btn-sm', 'Copy to draft');
        copyDraftBtn.type = 'button';
        copyDraftBtn.addEventListener('click', () => {
          if (!dom.input) return;
          dom.input.value = rec.text;
          draft.text = rec.text;
          draft.pendingInputId = '';
          draft.pendingText = '';
          saveDraftState(draft);
          syncControls();
          dom.input.focus();
          setComposerNotice('Copied to draft with a new input ID (review before sending).', '');
        });
        actions.appendChild(copyDraftBtn);
      }

      item.appendChild(actions);
      return item;
    };

    const renderBanners = () => {
      if (!dom.banners) return;
      clearChildren(dom.banners);

      if (state.revoked || state.connection === 'revoked') {
        const rev = el('div', 'desk-banner error');
        rev.appendChild(el('div', 'desk-banner-title', 'Device access revoked or unauthorized'));
        rev.appendChild(
          el(
            'div',
            'desk-banner-body',
            'Streaming stopped. Verify this device is still listed in [tap] devices and reload.',
          ),
        );
        dom.banners.appendChild(rev);
      } else if (!state.alive) {
        const off = el('div', 'desk-banner offline');
        const offTitle = el('div', 'desk-banner-title');
        offTitle.appendChild(el('span', '', 'Background desk daemon is offline (opt-in)'));
        const retryBtn = el('button', 'btn btn-sm', 'Check again');
        retryBtn.type = 'button';
        retryBtn.addEventListener('click', () => {
          setComposerNotice('Checking daemon status…', '');
          connectFresh();
        });
        offTitle.appendChild(retryBtn);
        off.appendChild(offTitle);
        off.appendChild(
          el(
            'div',
            'desk-banner-body',
            'Needs You decision cards and Delegations & Fleet remain fully active. ' +
              'Start the opt-in daemon with `quartermaster desk daemon start` to enable live streaming chat. ' +
              'Any unsent draft stays saved locally in this browser.',
          ),
        );
        dom.banners.appendChild(off);
      }

      if (state.uncertain.length > 0) {
        const unc = el('div', 'desk-banner uncertain');
        unc.appendChild(
          el(
            'div',
            'desk-banner-title',
            `Uncertain inputs awaiting explicit reconciliation (${state.uncertain.length})`,
          ),
        );
        unc.appendChild(
          el(
            'div',
            'desk-banner-body',
            'These prompts were in flight when the daemon or model session stopped. They are never auto-resent.',
          ),
        );
        for (const rec of state.uncertain) {
          unc.appendChild(buildUncertainItem(rec));
        }
        dom.banners.appendChild(unc);
      }
    };

    const buildHandoffRow = (ref, allowAck) => {
      const row = el('div', 'handoff-row');
      const meta = el('div', 'handoff-meta');
      meta.appendChild(el('span', 'tag med', ref.kind));
      meta.appendChild(el('span', 'mono', ref.id));
      if (ref.subject) meta.appendChild(el('span', 'card-sub ms-at', ref.subject));
      if (ref.expect_hash) meta.appendChild(el('span', 'tag', `[${ref.expect_hash}]`));
      row.appendChild(meta);

      if (allowAck && isResultRefKind(ref.kind) && !state.ackedIds[ref.id]) {
        const ackBtn = el('button', 'btn btn-sm', 'Ack');
        ackBtn.type = 'button';
        ackBtn.disabled = !state.alive || state.revoked;
        ackBtn.addEventListener('click', () => ackResultIds([ref.id], ackBtn));
        row.appendChild(ackBtn);
      }
      return row;
    };

    const renderHandoffStrip = () => {
      if (!dom.handoffWrap) return;
      clearChildren(dom.handoffWrap);
      const visible = state.handoffRefs.filter((ref) => !state.ackedIds[ref.id]);
      if (visible.length === 0) {
        dom.handoffWrap.classList.add('hidden');
        return;
      }
      dom.handoffWrap.classList.remove('hidden');
      const overflowSuffix = state.handoffOverflow > 0 ? ` +${state.handoffOverflow} more` : '';
      const title = el('div', 'desk-handoff-title');
      title.appendChild(
        el('span', '', `Pending handoff references (${visible.length}${overflowSuffix})`),
      );
      dom.handoffWrap.appendChild(title);

      const list = el('div', 'handoff-list');
      for (const ref of visible) {
        list.appendChild(buildHandoffRow(ref, true));
      }
      dom.handoffWrap.appendChild(list);
    };

    const ensureInputEntry = (inputId, text, at, stateStr, errMsg) => {
      const existing = state.inputsById[inputId];
      if (existing) {
        if (text && !existing.text) existing.text = text;
        if (stateStr) existing.state = stateStr;
        if (errMsg) existing.error = errMsg;
        if (at && !existing.at) existing.at = at;
        return existing;
      }
      const entry = {
        type: 'user',
        inputId,
        text: text || '',
        state: stateStr || 'admitted',
        error: errMsg || '',
        at: at || '',
      };
      state.inputsById[inputId] = entry;
      state.items.push(entry);
      return entry;
    };

    const ensureTurnEntry = (turnId, ev) => {
      const key = turnId || `turn-seq-${ev.seq || state.items.length}`;
      const existing = state.turnsById[key];
      if (existing) {
        if (ev.provider) existing.provider = ev.provider;
        if (ev.model) existing.model = ev.model;
        if (ev.input_id) existing.inputId = ev.input_id;
        return existing;
      }
      const entry = {
        type: 'assistant',
        turnId: key,
        inputId: ev.input_id || '',
        provider: ev.provider || '',
        model: ev.model || '',
        thinking: '',
        text: '',
        finalized: false,
        streaming: true,
        tools: [],
        toolsById: {},
        at: ev.at || '',
      };
      state.turnsById[key] = entry;
      state.items.push(entry);
      return entry;
    };

    const applyInputStateEvent = (ev) => {
      const entry = ensureInputEntry(
        ev.input_id,
        ev.text,
        ev.at,
        ev.input_state,
        ev.error ? ev.notice : '',
      );
      if (ev.input_state === 'inflight' || ev.input_state === 'accepted') {
        state.busy = true;
        state.phase = 'busy';
      }
      if (ev.input_state === 'uncertain') {
        const exists = state.uncertain.some((u) => u.input_id === ev.input_id);
        if (!exists) {
          state.uncertain.push({
            input_id: ev.input_id,
            text: entry.text || '',
            state: 'uncertain',
            error: ev.notice || '',
          });
        }
      } else if (ev.input_state === 'reconciled') {
        state.uncertain = state.uncertain.filter((u) => u.input_id !== ev.input_id);
      }
    };

    const applyToolEvent = (ev) => {
      const tTool = ensureTurnEntry(ev.turn_id, ev);
      const callId = ev.tool_call_id || `tool-${ev.seq || tTool.tools.length}`;
      let tool = tTool.toolsById[callId];
      if (!tool) {
        tool = {
          id: callId,
          name: ev.tool_name || 'tool',
          summary: '',
          done: false,
          error: false,
        };
        tTool.toolsById[callId] = tool;
        tTool.tools.push(tool);
      }
      if (ev.tool_name) tool.name = ev.tool_name;
      if (ev.tool_summary) tool.summary = ev.tool_summary;
      if (ev.kind === 'tool_end') {
        tool.done = true;
        tool.error = Boolean(ev.error);
      }
    };

    const applyEvent = (ev, fromSnapshot) => {
      if (!ev || typeof ev !== 'object') return;
      if (!fromSnapshot) {
        if (ev.stream_id && state.streamId && ev.stream_id !== state.streamId) return;
        if (typeof ev.seq === 'number' && ev.seq <= state.lastSeq) return;
      }
      if (ev.stream_id) state.streamId = ev.stream_id;
      if (typeof ev.seq === 'number' && ev.seq > state.lastSeq) {
        state.lastSeq = ev.seq;
        if (state.streamId) state.cursor = `${state.streamId}:${state.lastSeq}`;
      }
      if (ev.session_id) state.sessionId = ev.session_id;
      if (ev.generation) state.generation = ev.generation;

      switch (ev.kind) {
        case 'input_admitted':
          ensureInputEntry(ev.input_id, ev.text, ev.at, ev.input_state || 'admitted', '');
          break;
        case 'input_state':
          applyInputStateEvent(ev);
          break;
        case 'turn_start': {
          state.busy = true;
          state.phase = 'busy';
          const turn = ensureTurnEntry(ev.turn_id, ev);
          turn.streaming = true;
          break;
        }
        case 'assistant_thinking_delta': {
          const turn = ensureTurnEntry(ev.turn_id, ev);
          turn.thinking += ev.delta || '';
          break;
        }
        case 'assistant_text_delta': {
          const turn = ensureTurnEntry(ev.turn_id, ev);
          if (!turn.finalized) turn.text += ev.delta || '';
          break;
        }
        case 'assistant_message': {
          const turn = ensureTurnEntry(ev.turn_id, ev);
          turn.text = ev.text || turn.text;
          turn.finalized = true;
          turn.streaming = false;
          if (ev.at) turn.at = ev.at;
          break;
        }
        case 'tool_start':
        case 'tool_update':
        case 'tool_end':
          applyToolEvent(ev);
          break;
        case 'turn_end': {
          state.busy = false;
          if (state.alive && state.phase === 'busy') state.phase = 'idle';
          const turn = state.turnsById[ev.turn_id];
          if (turn) {
            turn.streaming = false;
            turn.finalized = true;
          }
          break;
        }
        case 'handoff_refs':
          state.items.push({
            type: 'handoff',
            at: ev.at || '',
            refs: Array.isArray(ev.refs) ? ev.refs : [],
            overflow: ev.refs_overflow || 0,
          });
          if (Array.isArray(ev.refs)) {
            state.handoffRefs = ev.refs;
            state.handoffOverflow = ev.refs_overflow || 0;
          }
          break;
        case 'desk_ack': {
          const ids = Array.isArray(ev.ack_ids) ? ev.ack_ids : [];
          for (const id of ids) state.ackedIds[id] = true;
          state.items.push({
            type: 'notice',
            at: ev.at || '',
            text: ev.notice || `Acknowledged ${ids.join(', ')}`,
            error: false,
          });
          break;
        }
        case 'session_rotated':
          state.rotating = false;
          if (ev.new_session_id) state.sessionId = ev.new_session_id;
          if (state.alive) state.phase = 'idle';
          state.items.push({
            type: 'rotated',
            at: ev.at || '',
            oldSessionId: ev.old_session_id || '',
            newSessionId: ev.new_session_id || '',
            reason: ev.reason || '',
          });
          break;
        case 'daemon_notice':
          state.items.push({
            type: 'notice',
            at: ev.at || '',
            text: ev.notice || 'Daemon notice',
            error: Boolean(ev.error),
          });
          break;
        default:
          break;
      }
    };

    const applySnapshot = (snap) => {
      if (!snap || typeof snap !== 'object') return;
      state.items = [];
      state.inputsById = {};
      state.turnsById = {};
      state.ackedIds = {};

      const st = snap.status || {};
      state.alive = Boolean(st.alive);
      state.phase = st.phase || 'none';
      state.busy = Boolean(st.busy);
      state.sessionId = st.session_id || '';
      state.generation = st.generation || '';
      state.streamId = snap.stream_id || st.stream_id || '';
      state.lastSeq = typeof snap.last_seq === 'number' ? snap.last_seq : 0;
      state.cursor = snap.cursor || (state.streamId ? `${state.streamId}:${state.lastSeq}` : '');
      state.uncertain = Array.isArray(snap.uncertain_inputs) ? snap.uncertain_inputs.slice() : [];
      state.handoffRefs = Array.isArray(snap.handoff_refs) ? snap.handoff_refs.slice() : [];
      state.handoffOverflow = snap.handoff_overflow || 0;

      if (Array.isArray(snap.events)) {
        for (const ev of snap.events) applyEvent(ev, true);
      }

      if (Array.isArray(snap.inputs)) {
        for (const rec of snap.inputs) {
          if (!rec?.input_id) continue;
          if (state.inputsById[rec.input_id]) {
            state.inputsById[rec.input_id].state = rec.state;
            if (rec.error) state.inputsById[rec.input_id].error = rec.error;
          } else if (
            rec.state === 'admitted' ||
            rec.state === 'inflight' ||
            rec.state === 'accepted' ||
            rec.state === 'uncertain'
          ) {
            ensureInputEntry(rec.input_id, rec.text, rec.admitted_at, rec.state, rec.error);
          }
        }
      }

      // Never overwrite dom.input.value: unsent drafts remain strictly client-owned.
      state.connection = state.alive ? 'connecting' : 'offline';
      renderAll();
    };

    const isNearBottom = () => {
      if (!dom.timeline) return true;
      return dom.timeline.scrollHeight - dom.timeline.scrollTop - dom.timeline.clientHeight < 60;
    };

    const scrollToBottom = () => {
      if (!dom.timeline) return;
      dom.timeline.scrollTop = dom.timeline.scrollHeight;
      state.stickToBottom = true;
      dom.jumpBtn?.classList.add('hidden');
    };

    const renderTimelineItem = (item) => {
      if (item.type === 'user') {
        const wrap = el('div', 'msg msg-user');
        wrap.appendChild(el('div', 'msg-bubble', item.text));
        const meta = el('div', 'msg-meta');
        const badge = mapInputState(item.state);
        meta.appendChild(el('span', badge.tone ? `tag ${badge.tone}` : 'tag', badge.label));
        if (item.inputId) meta.appendChild(el('span', 'mono', shortId(item.inputId)));
        if (item.at) meta.appendChild(el('span', '', formatShortTime(item.at)));
        wrap.appendChild(meta);
        if (item.error) wrap.appendChild(el('div', 'msg-meta err', item.error));
        return wrap;
      }

      if (item.type === 'assistant') {
        const wrap = el('div', 'msg msg-assistant');
        if (item.thinking) {
          const details = el('details', 'msg-thinking');
          if (state.openThinking[item.turnId]) details.open = true;
          details.addEventListener('toggle', () => {
            state.openThinking[item.turnId] = details.open;
          });
          details.appendChild(el('summary', '', item.streaming ? 'Thinking…' : 'Thinking'));
          details.appendChild(el('pre', '', item.thinking));
          wrap.appendChild(details);
        }
        if (item.tools.length > 0) {
          const toolsBox = el('div', 'msg-tools');
          for (const tool of item.tools) {
            const chip = el('div', 'tool-chip');
            let dotCls = 'tool-dot';
            let suffix = ' (running…)';
            if (tool.done) {
              dotCls = tool.error ? 'tool-dot err' : 'tool-dot ok';
              suffix = tool.error ? ' (error)' : ' (done)';
            }
            chip.appendChild(el('span', dotCls));
            const body = el('div', 'tool-body');
            body.appendChild(el('div', 'tool-name', `${tool.name}${suffix}`));
            if (tool.summary) body.appendChild(el('div', 'tool-summary', tool.summary));
            chip.appendChild(body);
            toolsBox.appendChild(chip);
          }
          wrap.appendChild(toolsBox);
        }
        if (item.text || item.streaming) {
          wrap.appendChild(el('div', 'msg-bubble', item.text || '…'));
        }
        const meta = el('div', 'msg-meta');
        if (item.streaming) meta.appendChild(el('span', 'tag med', 'streaming'));
        if (item.model) meta.appendChild(el('span', '', item.model));
        if (item.at) meta.appendChild(el('span', '', formatShortTime(item.at)));
        if (meta.childNodes.length > 0) wrap.appendChild(meta);
        return wrap;
      }

      if (item.type === 'rotated') {
        let label = 'Model context rotated';
        if (item.oldSessionId || item.newSessionId) {
          label += ` · ${shortId(item.oldSessionId || 'prev')} → ${shortId(item.newSessionId || 'new')}`;
        }
        if (item.reason) label += ` (${item.reason})`;
        return el('div', 'timeline-divider', label);
      }

      if (item.type === 'handoff') {
        const box = el('div', 'timeline-handoff');
        const extra = item.overflow > 0 ? ` +${item.overflow} more` : '';
        box.appendChild(el('div', 'desk-handoff-title', `Handoff update (${item.refs.length}${extra})`));
        const list = el('div', 'handoff-list');
        for (const ref of item.refs) {
          list.appendChild(buildHandoffRow(ref, true));
        }
        box.appendChild(list);
        return box;
      }

      return el('div', item.error ? 'timeline-notice err' : 'timeline-notice', item.text);
    };

    const renderTimeline = () => {
      if (!dom.timeline) return;
      const shouldStick = state.stickToBottom || isNearBottom();
      clearChildren(dom.timeline);

      if (state.items.length === 0) {
        const emptyMsg = state.alive
          ? 'Connected to the supervised desk daemon. Send a message below to start a turn.'
          : 'No desk chat history yet.';
        dom.timeline.appendChild(el('div', 'desk-empty', emptyMsg));
        return;
      }

      for (const item of state.items) {
        dom.timeline.appendChild(renderTimelineItem(item));
      }

      if (shouldStick) {
        scrollToBottom();
      } else {
        dom.jumpBtn?.classList.remove('hidden');
      }
    };

    const renderAll = () => {
      syncControls();
      renderBanners();
      renderHandoffStrip();
      renderTimeline();
    };

    const cancelStream = () => {
      if (state.reconnectTimer) {
        clearTimeout(state.reconnectTimer);
        state.reconnectTimer = null;
      }
      if (state.abortCtrl) {
        state.abortCtrl.abort();
        state.abortCtrl = null;
      }
    };

    const scheduleReconnect = (delayMs, reloadSnapshot) => {
      if (state.revoked) return;
      if (state.reconnectTimer) clearTimeout(state.reconnectTimer);
      state.reconnectTimer = setTimeout(() => {
        state.reconnectTimer = null;
        if (reloadSnapshot) {
          connectFresh();
        } else {
          openSSEStream();
        }
      }, delayMs);
    };

    const loadSnapshot = async () => {
      try {
        const resp = await fetch('/inbox/desk/snapshot?limit=200', {
          method: 'GET',
          credentials: 'same-origin',
          headers: { Accept: 'application/json' },
          cache: 'no-store',
        });
        const res = await parseJSONResponse(resp);
        if (res.status === 403 || res.status === 401) {
          state.revoked = true;
          state.connection = 'revoked';
          renderAll();
          return false;
        }
        if (!res.ok || !res.body?.snapshot) {
          state.alive = false;
          state.connection = 'offline';
          renderAll();
          return false;
        }
        applySnapshot(res.body.snapshot);
        return true;
      } catch {
        state.connection = 'reconnecting';
        renderAll();
        return false;
      }
    };

    const consumeSSEBody = async (body, signal) => {
      const reader = body.getReader();
      const decoder = new TextDecoder('utf-8');
      let buf = '';
      let evType = 'message';
      let evId = '';
      let evData = [];

      const dispatchFrame = () => {
        if (evData.length === 0) {
          evType = 'message';
          evId = '';
          return false;
        }
        const payloadText = evData.join('\n');
        const frameType = evType;
        const frameId = evId;
        evType = 'message';
        evId = '';
        evData = [];

        if (frameType === 'reset_required') {
          setComposerNotice('Stream reset required — reloading snapshot…', '');
          cancelStream();
          connectFresh();
          return true;
        }

        try {
          const parsed = JSON.parse(payloadText);
          if (frameId && parsed && !parsed.stream_id && frameId.includes(':')) {
            state.cursor = frameId;
          }
          applyEvent(parsed, false);
          renderAll();
        } catch {
          // Ignore malformed event payloads.
        }
        return false;
      };

      const processChunk = (chunk) => {
        buf += chunk;
        const lines = buf.split(/\r?\n/);
        buf = lines.pop() || '';
        for (const line of lines) {
          if (line === '') {
            if (dispatchFrame()) return true;
            continue;
          }
          if (line.startsWith(':')) continue;
          const colon = line.indexOf(':');
          const field = colon === -1 ? line : line.slice(0, colon);
          let value = colon === -1 ? '' : line.slice(colon + 1);
          if (value.startsWith(' ')) value = value.slice(1);
          if (field === 'event') evType = value;
          else if (field === 'id') evId = value;
          else if (field === 'data') evData.push(value);
        }
        return false;
      };

      while (!signal.aborted) {
        const res = await reader.read();
        if (signal.aborted) return;
        if (res.value) {
          if (processChunk(decoder.decode(res.value, { stream: true }))) return;
        }
        if (res.done) {
          processChunk(decoder.decode());
          return;
        }
      }
    };

    const openSSEStream = async () => {
      if (state.revoked) return;
      if (!state.alive) {
        scheduleReconnect(10000, true);
        return;
      }
      cancelStream();
      const ctrl = new AbortController();
      state.abortCtrl = ctrl;

      const headers = { Accept: 'text/event-stream' };
      let url = '/inbox/desk/events';
      if (state.cursor) {
        headers['Last-Event-ID'] = state.cursor;
        url += `?cursor=${encodeURIComponent(state.cursor)}`;
      }

      try {
        const resp = await fetch(url, {
          method: 'GET',
          credentials: 'same-origin',
          headers,
          cache: 'no-store',
          signal: ctrl.signal,
        });
        if (ctrl.signal.aborted) return;

        if (resp.status === 403 || resp.status === 401) {
          state.revoked = true;
          state.connection = 'revoked';
          renderAll();
          return;
        }
        if (resp.status === 410) {
          setComposerNotice('Cursor expired — resyncing timeline snapshot…', '');
          connectFresh();
          return;
        }
        if (resp.status === 503) {
          state.alive = false;
          state.phase = 'none';
          state.connection = 'offline';
          renderAll();
          scheduleReconnect(10000, true);
          return;
        }
        if (!resp.ok || !resp.body) {
          state.connection = 'reconnecting';
          renderAll();
          const wait = state.backoffMs;
          state.backoffMs = Math.min(state.backoffMs * 2, 15000);
          scheduleReconnect(wait, true);
          return;
        }

        state.connection = 'live';
        state.backoffMs = 1500;
        syncControls();
        setComposerNotice('', '');

        await consumeSSEBody(resp.body, ctrl.signal);
        if (!ctrl.signal.aborted && !state.revoked) {
          state.connection = 'reconnecting';
          syncControls();
          const wait = state.backoffMs;
          state.backoffMs = Math.min(state.backoffMs * 2, 15000);
          scheduleReconnect(wait, false);
        }
      } catch (err) {
        if (ctrl.signal.aborted || err?.name === 'AbortError') return;
        state.connection = 'reconnecting';
        syncControls();
        const wait = state.backoffMs;
        state.backoffMs = Math.min(state.backoffMs * 2, 15000);
        scheduleReconnect(wait, true);
      }
    };

    const connectFresh = async () => {
      cancelStream();
      const ok = await loadSnapshot();
      if (ok && state.alive && !state.revoked) {
        openSSEStream();
      } else if (!state.revoked) {
        scheduleReconnect(10000, true);
      }
    };

    const submitMessage = async () => {
      if (!dom.input || state.sending || !state.alive || state.revoked) return;
      const text = dom.input.value;
      if (!text || !text.trim()) {
        setComposerNotice('Message cannot be empty.', 'warn');
        return;
      }

      let inputId;
      if (draft.pendingInputId && draft.pendingText === text) {
        inputId = draft.pendingInputId;
      } else {
        inputId = newInputId();
        draft.pendingInputId = inputId;
        draft.pendingText = text;
        draft.text = text;
        saveDraftState(draft);
      }

      state.sending = true;
      state.stickToBottom = true;
      setComposerNotice(`Submitting ${shortId(inputId)}…`, '');
      syncControls();

      try {
        const res = await postJSON('/inbox/desk/messages', {
          input_id: inputId,
          client_id: clientId,
          text,
        });
        state.sending = false;

        if (res.status === 403) {
          setComposerNotice('Request refused (403 same-origin or device check). Draft preserved.', 'err');
          syncControls();
          return;
        }
        if (res.status === 503) {
          state.alive = false;
          state.connection = 'offline';
          setComposerNotice('Desk daemon is offline — draft preserved for safe retry.', 'warn');
          renderAll();
          return;
        }
        if (res.status === 409) {
          draft.pendingInputId = '';
          draft.pendingText = '';
          saveDraftState(draft);
          const conflictMsg =
            res.body?.error || 'Input ID conflict — click Send again to submit with a new ID.';
          setComposerNotice(conflictMsg, 'err');
          syncControls();
          return;
        }
        if (!res.ok) {
          const errMsg = res.body?.error || `Submit failed (HTTP ${res.status}). Click Retry send.`;
          setComposerNotice(errMsg, 'err');
          syncControls();
          return;
        }

        draft.pendingInputId = '';
        draft.pendingText = '';
        if (dom.input.value === text) {
          dom.input.value = '';
          draft.text = '';
        } else {
          draft.text = dom.input.value;
        }
        saveDraftState(draft);

        if (res.body?.input) {
          const rec = res.body.input;
          ensureInputEntry(rec.input_id, rec.text, rec.admitted_at, rec.state, rec.error);
        }
        setComposerNotice(res.body?.deduped ? 'Already admitted (deduped).' : '', '');
        renderAll();
      } catch {
        state.sending = false;
        setComposerNotice('Network error — draft & input ID preserved for safe retry.', 'warn');
        syncControls();
      }
    };

    const rotateContext = async () => {
      if (state.rotating || !state.alive || state.revoked) return;
      state.rotating = true;
      setComposerNotice('Rotating model context (timeline preserved)…', '');
      syncControls();

      try {
        const res = await postJSON('/inbox/desk/rotate', {
          fresh: true,
          reason: 'web_ui',
        });
        state.rotating = false;
        if (res.status === 409) {
          const msg = res.body?.error || 'Cannot rotate while a turn or input is active.';
          setComposerNotice(msg, 'warn');
          syncControls();
          return;
        }
        if (res.status === 503) {
          state.alive = false;
          state.connection = 'offline';
          setComposerNotice('Desk daemon is offline.', 'warn');
          renderAll();
          return;
        }
        if (!res.ok) {
          const errMsg = res.body?.error || `Rotate failed (HTTP ${res.status}).`;
          setComposerNotice(errMsg, 'err');
          syncControls();
          return;
        }
        if (res.body?.status?.session_id) {
          state.sessionId = res.body.status.session_id;
        }
        setComposerNotice('Model context rotated. Earlier timeline preserved.', '');
        syncControls();
      } catch {
        state.rotating = false;
        setComposerNotice('Network error while rotating model context.', 'err');
        syncControls();
      }
    };

    const reconcileUncertain = async (inputId, btn) => {
      if (!inputId || !state.alive || state.revoked) return;
      if (btn) btn.disabled = true;
      try {
        const res = await postJSON('/inbox/desk/reconcile', {
          input_id: inputId,
          decision: 'acknowledged',
          note: 'acknowledged via web ui',
        });
        if (!res.ok) {
          if (btn) btn.disabled = false;
          setComposerNotice(res.body?.error || `Reconcile failed (HTTP ${res.status}).`, 'err');
          return;
        }
        state.uncertain = state.uncertain.filter((u) => u.input_id !== inputId);
        if (state.inputsById[inputId]) state.inputsById[inputId].state = 'reconciled';
        setComposerNotice(`Reconciled ${shortId(inputId)}.`, '');
        renderAll();
      } catch {
        if (btn) btn.disabled = false;
        setComposerNotice('Network error reconciling input.', 'err');
      }
    };

    const ackResultIds = async (ids, btn) => {
      if (!ids?.length) return;
      if (btn) btn.disabled = true;
      try {
        const res = await postJSON('/inbox/desk/ack', { ids });
        if (!res.ok) {
          if (btn) btn.disabled = false;
          setComposerNotice(res.body?.error || `Ack failed (HTTP ${res.status}).`, 'err');
          return;
        }
        for (const id of ids) state.ackedIds[id] = true;
        if (btn) {
          btn.textContent = 'Acked';
          btn.disabled = true;
        }
        renderHandoffStrip();
        renderTimeline();
      } catch {
        if (btn) btn.disabled = false;
        setComposerNotice('Network error acknowledging result.', 'err');
      }
    };

    for (const btn of document.querySelectorAll('[data-desk-ack]')) {
      btn.addEventListener('click', () => {
        const id = btn.getAttribute('data-desk-ack');
        if (id) ackResultIds([id], btn);
      });
    }

    if (dom.input) {
      dom.input.addEventListener('input', () => {
        draft.text = dom.input.value;
        if (draft.pendingInputId && dom.input.value !== draft.pendingText) {
          draft.pendingInputId = '';
          draft.pendingText = '';
        }
        saveDraftState(draft);
        syncControls();
      });
      dom.input.addEventListener('keydown', (ev) => {
        if ((ev.metaKey || ev.ctrlKey) && ev.key === 'Enter') {
          ev.preventDefault();
          submitMessage();
        }
      });
    }

    dom.form?.addEventListener('submit', (ev) => {
      ev.preventDefault();
      submitMessage();
    });
    dom.rotateBtn?.addEventListener('click', rotateContext);
    dom.reconnectBtn?.addEventListener('click', () => {
      setComposerNotice('Refreshing desk snapshot…', '');
      connectFresh();
    });
    dom.timeline?.addEventListener('scroll', () => {
      state.stickToBottom = isNearBottom();
      if (state.stickToBottom) dom.jumpBtn?.classList.add('hidden');
    });
    dom.jumpBtn?.addEventListener('click', scrollToBottom);

    const cb = document.getElementById('qm-autorefresh');
    if (cb) {
      cb.checked = storageGet(window.sessionStorage, AUTOREFRESH_KEY) === '1';
      let refreshTimer = null;
      const syncRefresh = () => {
        if (refreshTimer) {
          clearInterval(refreshTimer);
          refreshTimer = null;
        }
        if (cb.checked) {
          refreshTimer = setInterval(() => {
            const typing =
              dom.input && document.activeElement === dom.input && dom.input.value.length > 0;
            if (!state.busy && !state.sending && !typing) {
              window.location.reload();
            }
          }, 30000);
        }
      };
      cb.addEventListener('change', () => {
        storageSet(window.sessionStorage, AUTOREFRESH_KEY, cb.checked ? '1' : '0');
        syncRefresh();
      });
      syncRefresh();
    }

    document.addEventListener('visibilitychange', () => {
      if (document.visibilityState === 'visible' && !state.revoked && state.connection !== 'live') {
        connectFresh();
      }
    });

    window.addEventListener('beforeunload', cancelStream);

    syncControls();
    connectFresh();
  };

  setupCopyButtons();
  setupResponsiveShell();
  initDeskChat();
})();
