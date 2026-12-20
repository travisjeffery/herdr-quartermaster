((root) => {
  'use strict';

  const MARKDOWN_KEY = 'qm_desk_markdown_v1';
  const DESK_CSRF_HEADER = 'X-Quartermaster-Desk';
  const DESK_CSRF_VALUE = '1';
  const NOTE_MAX_CHARS = 2000;
  // Reject ASCII controls except tab, line feed and carriage return.
  const CONTROL_CHAR_RE = /[^\t\n\r\x20-\x7e\u0080-\uffff]/;

  const cleanText = (v) => (typeof v === 'string' ? v.trim() : '');

  const storageGet = (store, key) => {
    try {
      return store?.getItem?.(key) ?? null;
    } catch {
      return null;
    }
  };

  const storageSet = (store, key, val) => {
    try {
      store?.setItem?.(key, val);
    } catch {
      // Ignore storage failures in restricted contexts.
    }
  };

  const clearChildren = (node) => {
    while (node?.firstChild) {
      node.removeChild(node.firstChild);
    }
  };

  const el = (doc, tag, cls, text) => {
    const node = doc.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  };

  const normalizeNoteText = (raw) => {
    const text = typeof raw === 'string' ? raw : '';
    if (CONTROL_CHAR_RE.test(text)) {
      return {
        ok: false,
        text: '',
        error: 'Note text contains invalid control characters.',
      };
    }
    const normalized = text.trim().replace(/\s+/g, ' ');
    if (!normalized) {
      return {
        ok: false,
        text: '',
        error: 'Note text is required.',
      };
    }
    if (Array.from(normalized).length > NOTE_MAX_CHARS) {
      return {
        ok: false,
        text: normalized,
        error: `Note text exceeds ${NOTE_MAX_CHARS} characters.`,
      };
    }
    return { ok: true, text: normalized, error: '' };
  };

  const buildNoteRequestPayload = ({ text, challengeId, assertion } = {}) => {
    const payload = { text: typeof text === 'string' ? text : '' };
    if (cleanText(challengeId)) {
      payload.webauthn_challenge_id = cleanText(challengeId);
    }
    if (assertion && typeof assertion === 'object') {
      payload.webauthn_assertion = assertion;
    }
    return payload;
  };

  const b64urlToBytes = (raw) => {
    let s = String(raw || '').replace(/-/g, '+').replace(/_/g, '/');
    while (s.length % 4 !== 0) s += '=';
    if (typeof atob === 'function') {
      const bin = atob(s);
      const out = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i += 1) out[i] = bin.charCodeAt(i);
      return out;
    }
    return new Uint8Array(Buffer.from(s, 'base64'));
  };

  const bytesToB64url = (buf) => {
    const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
    if (typeof btoa === 'function') {
      let bin = '';
      for (let i = 0; i < bytes.length; i += 1) bin += String.fromCharCode(bytes[i]);
      return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
    }
    return Buffer.from(bytes)
      .toString('base64')
      .replace(/\+/g, '-')
      .replace(/\//g, '_')
      .replace(/=+$/g, '');
  };

  const prepareRequestOptions = (pubKey) => {
    const out = { ...pubKey, challenge: b64urlToBytes(pubKey.challenge) };
    if (Array.isArray(pubKey.allowCredentials)) {
      out.allowCredentials = pubKey.allowCredentials.map((c) => ({
        ...c,
        id: b64urlToBytes(c.id),
      }));
    }
    return out;
  };

  const serializeAssertion = (cred) => {
    const resp = cred.response || {};
    return {
      id: cred.id,
      rawId: bytesToB64url(cred.rawId),
      type: cred.type,
      response: {
        clientDataJSON: bytesToB64url(resp.clientDataJSON),
        authenticatorData: bytesToB64url(resp.authenticatorData),
        signature: bytesToB64url(resp.signature),
        userHandle: resp.userHandle ? bytesToB64url(resp.userHandle) : '',
      },
    };
  };

  const taskStatusTone = (status) => {
    switch (cleanText(status).toLowerCase()) {
      case 'closed':
        return 'ok';
      case 'needs_me':
        return 'high';
      case 'blocked':
        return 'crit';
      case 'in_progress':
        return 'med';
      case 'paused':
        return 'warn';
      default:
        return '';
    }
  };

  const walkElements = (node, visit) => {
    if (!node || !node.childNodes) return;
    for (const child of node.childNodes) {
      if (child && child.nodeType === 1) {
        visit(child);
        walkElements(child, visit);
      }
    }
  };

  const findByAttr = (container, attr) => {
    const out = [];
    walkElements(container, (node) => {
      if (typeof node.getAttribute === 'function' && node.getAttribute(attr) !== null) {
        out.push(node);
      }
    });
    return out;
  };

  const createTaskDetailController = (options = {}) => {
    const doc = options.document || (typeof document === 'undefined' ? null : document);
    const win = options.window || (typeof window === 'undefined' ? root : window);
    const shell = doc?.getElementById?.('qm-shell');
    const taskId = cleanText(options.taskId || shell?.getAttribute?.('data-task-id'));
    if (!doc || !shell || !taskId) return null;

    const fetchFn =
      options.fetch ||
      (typeof win?.fetch === 'function' ? win.fetch.bind(win) : globalThis.fetch);
    const mdApi = options.markdownApi || win?.qmDeskMarkdown || root?.qmDeskMarkdown || null;
    const taskLinksApi = options.taskLinksApi || win?.qmDeskTaskLinks || root?.qmDeskTaskLinks || null;
    const triageApi = options.triageApi || win?.qmDeskTriageActions || root?.qmDeskTriageActions || null;

    const dom = {
      shell,
      notice: doc.getElementById?.('task-detail-notice'),
      statusBadge: doc.getElementById?.('task-status-badge'),
      closeBtn: doc.getElementById?.('task-close-btn'),
      closeReasonBox: doc.getElementById?.('task-close-reason-box'),
      closeReasonText: doc.getElementById?.('task-close-reason-text'),
      heroCard: doc.getElementById?.('task-hero-card'),
      formatMdBtn: doc.getElementById?.('task-format-md-btn'),
      formatRawBtn: doc.getElementById?.('task-format-raw-btn'),
      notesList: doc.getElementById?.('task-notes-list'),
      notesCount: doc.getElementById?.('task-notes-count'),
      rawNotes: doc.getElementById?.('task-raw-notes'),
      noteForm: doc.getElementById?.('task-add-note-form'),
      noteInput: doc.getElementById?.('task-note-input'),
      noteSubmit: doc.getElementById?.('task-note-submit'),
      noteStatus: doc.getElementById?.('task-note-status'),
    };

    const selfHost = shell.getAttribute('data-self-host') === '1';
    const state = {
      taskId,
      renderMarkdown: storageGet(win?.localStorage, MARKDOWN_KEY) !== 'raw',
      submittingNote: false,
    };

    const showNotice = (msg, tone) => {
      if (!dom.notice) return;
      const text = cleanText(msg);
      if (!text) {
        dom.notice.textContent = '';
        dom.notice.className = 'task-detail-notice hidden';
        return;
      }
      dom.notice.textContent = text;
      dom.notice.className = tone ? `task-detail-notice ${tone}` : 'task-detail-notice';
    };

    const setNoteStatus = (msg, tone) => {
      if (!dom.noteStatus) return;
      dom.noteStatus.textContent = cleanText(msg);
      dom.noteStatus.className = tone ? `inline-close-status ${tone}` : 'inline-close-status';
    };

    const postJSON = async (path, payload) => {
      const resp = await fetchFn(path, {
        method: 'POST',
        credentials: 'same-origin',
        headers: {
          'Content-Type': 'application/json',
          Accept: 'application/json',
          [DESK_CSRF_HEADER]: DESK_CSRF_VALUE,
        },
        body: JSON.stringify(payload),
      });
      const raw = await resp.text();
      let body = null;
      try {
        body = JSON.parse(raw);
      } catch {
        body = null;
      }
      return { ok: resp.ok, status: resp.status, body, raw };
    };

    let renderRichContent = () => {};

    const taskLinkResolver = taskLinksApi
      ? taskLinksApi.createTaskLinkResolver({
          fetch: fetchFn,
          debounceMs: options.resolveDebounceMs,
          onResolved: () => renderRichContent(),
          onUnauthorized: () =>
            showNotice('Session locked (401) — reload to unlock with passkey.', 'err'),
        })
      : null;

    taskLinkResolver?.seedFromDOM?.(doc);

    const renderMarkdownOrRawNode = (node, rawText, isBlock) => {
      clearChildren(node);
      node.textContent = '';
      const text = String(rawText ?? '');
      if (isBlock) {
        if (state.renderMarkdown && mdApi && typeof mdApi.renderMarkdown === 'function') {
          node.classList?.remove?.('msg-raw');
          node.classList?.add?.('md-body');
          mdApi.renderMarkdown(doc, node, text, taskLinkResolver?.markdownOptions?.());
        } else {
          node.classList?.remove?.('md-body');
          node.classList?.add?.('msg-raw');
          if (taskLinkResolver) {
            taskLinkResolver.renderLinkedText(doc, node, text, { useTextContentWhenPlain: true });
          } else {
            node.textContent = text;
          }
        }
        return;
      }
      if (taskLinkResolver) {
        taskLinkResolver.renderLinkedText(doc, node, text, { useTextContentWhenPlain: true });
      } else {
        node.textContent = text;
      }
    };

    renderRichContent = () => {
      for (const node of findByAttr(shell, 'data-task-md')) {
        const raw = node.getAttribute('data-task-raw') ?? '';
        renderMarkdownOrRawNode(node, raw, true);
      }
      for (const node of findByAttr(shell, 'data-task-raw')) {
        if (node.getAttribute('data-task-md') !== null) continue;
        const raw = node.getAttribute('data-task-raw') ?? '';
        renderMarkdownOrRawNode(node, raw, false);
      }
    };

    const syncFormatControls = () => {
      const mdOn = state.renderMarkdown;
      if (dom.formatMdBtn) {
        dom.formatMdBtn.classList?.toggle?.('active', mdOn);
        dom.formatMdBtn.setAttribute('aria-pressed', mdOn ? 'true' : 'false');
      }
      if (dom.formatRawBtn) {
        dom.formatRawBtn.classList?.toggle?.('active', !mdOn);
        dom.formatRawBtn.setAttribute('aria-pressed', mdOn ? 'false' : 'true');
      }
      shell.setAttribute('data-format-mode', mdOn ? 'markdown' : 'raw');
    };

    const setMarkdownMode = (enabled) => {
      const next = Boolean(enabled);
      if (state.renderMarkdown === next) return;
      state.renderMarkdown = next;
      storageSet(win?.localStorage, MARKDOWN_KEY, next ? 'markdown' : 'raw');
      syncFormatControls();
      renderRichContent();
    };

    // History arrives in plain words from the server (plainnotes.go): a
    // sentence per step, routine runs folded, detail on request. The raw
    // notes keep their own folded section, which a refresh leaves alone.
    const renderNotesList = (history, noteCount) => {
      if (!dom.notesList) return;
      const list = Array.isArray(history) ? history : [];
      if (dom.notesCount && noteCount !== undefined) dom.notesCount.textContent = String(noteCount);
      clearChildren(dom.notesList);
      if (list.length === 0) {
        dom.notesList.appendChild(el(doc, 'div', 'sec-empty', 'Nothing has happened yet.'));
        return;
      }
      for (const e of list) {
        if (!e || typeof e !== 'object' || !cleanText(e.text)) continue;
        if (e.routine) {
          const fold = el(doc, 'details', 'task-history-routine');
          fold.appendChild(el(doc, 'summary', '', [e.text, e.when].filter(Boolean).join(' · ')));
          fold.appendChild(el(doc, 'div', 'task-history-detail', String(e.detail ?? '')));
          dom.notesList.appendChild(fold);
          continue;
        }
        const card = el(doc, 'article', `task-note-card task-history-${cleanText(e.kind) || 'note'}`);
        if (e.when) {
          const meta = el(doc, 'div', 'task-note-meta');
          const t = el(doc, 'time', '', e.when);
          if (e.at) t.setAttribute('datetime', e.at);
          meta.appendChild(t);
          card.appendChild(meta);
        }
        const bodyEl = el(doc, 'div', 'task-note-body');
        if (e.link) {
          const a = el(doc, 'a', '', `${e.text} ↗`);
          a.setAttribute('href', e.link);
          a.setAttribute('target', '_blank');
          a.setAttribute('rel', 'noopener noreferrer');
          bodyEl.appendChild(a);
        } else {
          renderMarkdownOrRawNode(bodyEl, e.text, false);
        }
        card.appendChild(bodyEl);
        if (e.detail) {
          const more = el(doc, 'details', 'task-history-more');
          more.appendChild(el(doc, 'summary', '', 'Detail'));
          more.appendChild(el(doc, 'div', 'task-history-detail', String(e.detail)));
          card.appendChild(more);
        }
        dom.notesList.appendChild(card);
      }
    };

    // The raw section refreshes with the history, so its count never
    // promises a record that isn't there. Whether the operator had it
    // open is theirs to keep.
    const renderRawNotes = (notes) => {
      const list = (Array.isArray(notes) ? notes : []).filter((n) => n && String(n.body ?? '').trim());
      let box = dom.rawNotes;
      if (!list.length) { box?.remove?.(); dom.rawNotes = null; return; }
      if (!box) {
        if (!dom.notesList?.parentNode) return;
        box = el(doc, 'details', 'task-raw-notes');
        box.id = 'task-raw-notes';
        dom.notesList.parentNode.appendChild(box);
        dom.rawNotes = box;
      }
      const wasOpen = Boolean(box.open);
      clearChildren(box);
      const summary = el(doc, 'summary');
      summary.appendChild(doc.createTextNode ? doc.createTextNode('Raw notes (') : el(doc, 'span', '', 'Raw notes ('));
      const count = el(doc, 'span', '', String(list.length));
      count.id = 'task-notes-count';
      dom.notesCount = count;
      summary.appendChild(count);
      summary.appendChild(doc.createTextNode ? doc.createTextNode(') — the markers and hashes agents read') : el(doc, 'span', '', ') — the markers and hashes agents read'));
      box.appendChild(summary);
      for (const n of list) {
        const card = el(doc, 'article', 'task-note-card');
        if (n.seq !== undefined) card.setAttribute('data-note-seq', String(n.seq));
        if (n.actor || n.created_at) {
          const meta = el(doc, 'div', 'task-note-meta');
          if (n.actor) meta.appendChild(el(doc, 'span', 'tag mono', n.actor));
          if (n.created_at) {
            const t = el(doc, 'time', '', n.created_at);
            t.setAttribute('datetime', n.created_at);
            meta.appendChild(t);
          }
          card.appendChild(meta);
        }
        const bodyEl = el(doc, 'div', 'task-note-body task-md-block');
        bodyEl.setAttribute('data-task-md', 'note');
        bodyEl.setAttribute('data-task-raw', String(n.body));
        renderMarkdownOrRawNode(bodyEl, String(n.body), true);
        card.appendChild(bodyEl);
        box.appendChild(card);
      }
      box.open = wasOpen;
    };

    let closed = false;
    const applySnapshotUpdate = (snap) => {
      if (!snap || typeof snap !== 'object') return;
      taskLinkResolver?.seedFromSnapshot?.(snap);
      const t = snap.task;
      if (t && typeof t === 'object') {
        if (dom.statusBadge && cleanText(t.status)) {
          const st = cleanText(t.status);
          const tone = taskStatusTone(st);
          dom.statusBadge.textContent = st === 'needs_me' ? 'needs you' : st.replace(/_/g, ' ');
          dom.statusBadge.className = tone ? `tag ${tone}` : 'tag';
        }
        if (cleanText(t.close_reason)) {
          if (dom.closeReasonText) {
            dom.closeReasonText.setAttribute('data-task-raw', t.close_reason);
            renderMarkdownOrRawNode(dom.closeReasonText, t.close_reason, false);
          } else if (dom.heroCard) {
            const box = el(doc, 'div', 'task-close-reason');
            box.id = 'task-close-reason-box';
            box.appendChild(el(doc, 'strong', '', 'Close reason: '));
            const span = el(doc, 'span', 'task-md-inline');
            span.id = 'task-close-reason-text';
            span.setAttribute('data-task-raw', t.close_reason);
            renderMarkdownOrRawNode(span, t.close_reason, false);
            box.appendChild(span);
            dom.heroCard.appendChild(box);
            dom.closeReasonBox = box;
            dom.closeReasonText = span;
          }
        }
        closed = cleanText(t.status) === 'closed';
        if (dom.closeBtn) {
          const disabled = closed || snap.can_close !== true;
          dom.closeBtn.classList.toggle('hidden', disabled);
          dom.closeBtn.disabled = disabled;
          if (disabled) triageActions?.retireCloseDrafts(taskId);
        }
        if (closed) {
          for (const id of ['task-question-section', 'task-prompt-section', 'task-plans-section', 'task-nudge-link']) {
            doc.getElementById(id)?.remove();
          }
        }
      }
      if (Array.isArray(snap.history)) {
        renderNotesList(snap.history, Array.isArray(snap.notes) ? snap.notes.length : undefined);
      }
      if (Array.isArray(snap.notes)) renderRawNotes(snap.notes);
    };

    const refreshTaskSnapshot = async (manual = false) => {
      if (!fetchFn) return null;
      try {
        const resp = await fetchFn(`/desk/tasks/${encodeURIComponent(taskId)}.json`, {
          method: 'GET',
          credentials: 'same-origin',
          headers: { Accept: 'application/json' },
          cache: 'no-store',
        });
        if (resp.status === 401) {
          showNotice('Session locked (401) — reload to unlock with passkey.', 'err');
          return null;
        }
        if (!resp.ok) throw new Error('Task refresh failed');
        const raw = await resp.text();
        const body = JSON.parse(raw);
        // A late read must never undo a confirmed Close. A failed or partial
        // refresh is not evidence that an open draft lost eligibility.
        if (body?.task?.id !== taskId || !cleanText(body.task.status) ||
            typeof body.can_close !== 'boolean') throw new Error('Incomplete task snapshot');
        if (closed && body.task.status !== 'closed') return null;
        applySnapshotUpdate(body);
        if (manual) {
          if (closed) showNotice('Task is closed.');
          else showNotice(body.can_close ? 'Task status and notes refreshed.' : 'Close unavailable.');
        }
        return body;
      } catch {
        if (manual && !closed) showNotice('Could not refresh. Your close draft is unchanged.', 'err');
        return null;
      }
    };

    const triageActions = triageApi
      ? triageApi.createTriageActionsController({
          document: doc,
          window: win,
          fetch: fetchFn,
          onClosed: (body) => {
            applySnapshotUpdate({
              can_close: false,
              task: { status: 'closed', close_reason: body.reason },
            });
            refreshTaskSnapshot();
          },
          onUnauthorized: () => {
            showNotice('Session locked (401) — reload to unlock with passkey.', 'err');
          },
          onNotice: (msg, tone) => {
            showNotice(msg, tone);
          },
        })
      : null;
    triageActions?.hydrateFromDOM?.();

    // During an inline Close, refresh in place rather than navigating away
    // from the operator's reason. Never persist drafts in browser storage.
    doc.getElementById('task-refresh')?.addEventListener('click', (ev) => {
      if (!triageActions?.hasOpenClose() || ev.ctrlKey || ev.metaKey || ev.shiftKey || ev.altKey) return;
      ev.preventDefault();
      showNotice('Refreshing task status and notes…');
      refreshTaskSnapshot(true);
    });

    const requestSelfHostNoteAssertion = async (normalizedText) => {
      const nav = win?.navigator || globalThis.navigator;
      setNoteStatus('Requesting passkey challenge for note…', '');
      const optRes = await postJSON(
        `/desk/tasks/${encodeURIComponent(taskId)}/note/assertion/options`,
        { text: normalizedText },
      );
      if (optRes.status === 401) {
        const err = new Error('Passkey session locked (401) — reload to unlock.');
        err.unauthorized = true;
        throw err;
      }
      // The server says when the unlocked session is enough.
      if (optRes.ok && optRes.body?.needs_passkey === false) return { challengeId: '', assertion: null };
      if (!optRes.ok || !optRes.body?.publicKey || !optRes.body?.challenge_id) {
        throw new Error(
          optRes.body?.error || `Could not start passkey verification (HTTP ${optRes.status}).`,
        );
      }
      if (!win?.PublicKeyCredential || !nav?.credentials) {
        throw new Error('WebAuthn passkeys are not available in this browser context (requires HTTPS).');
      }
      setNoteStatus('Verify with your passkey to authorize saving this note…', '');
      const cred = await nav.credentials.get({
        publicKey: prepareRequestOptions(optRes.body.publicKey),
      });
      if (!cred) {
        throw new Error('Passkey verification cancelled (note not saved).');
      }
      return {
        challengeId: optRes.body.challenge_id,
        assertion: serializeAssertion(cred),
      };
    };

    const submitNote = async () => {
      if (!dom.noteInput || state.submittingNote) return false;
      const check = normalizeNoteText(dom.noteInput.value);
      if (!check.ok) {
        setNoteStatus(check.error, 'err');
        dom.noteInput.focus?.();
        return false;
      }
      state.submittingNote = true;
      dom.noteInput.disabled = true;
      if (dom.noteSubmit) {
        dom.noteSubmit.disabled = true;
        dom.noteSubmit.textContent = 'Saving…';
      }
      setNoteStatus('Saving note…', '');

      try {
        let challengeId = '';
        let assertion = null;
        if (selfHost) {
          const auth = await requestSelfHostNoteAssertion(check.text);
          challengeId = auth.challengeId;
          assertion = auth.assertion;
        }
        const payload = buildNoteRequestPayload({
          text: check.text,
          challengeId,
          assertion,
        });
        const res = await postJSON(
          `/desk/tasks/${encodeURIComponent(taskId)}/note`,
          payload,
        );
        if (res.status === 401) {
          setNoteStatus('Session locked (401) — reload to unlock with passkey.', 'err');
          showNotice('Session locked (401) — reload to unlock with passkey.', 'err');
          return false;
        }
        if (!res.ok || !res.body?.ok) {
          setNoteStatus(res.body?.error || `Could not save note (HTTP ${res.status}).`, 'err');
          return false;
        }
        dom.noteInput.value = '';
        setNoteStatus('Note saved.', '');
        showNotice(res.body.message || `Added note to ${taskId}.`, '');
        const refreshed = await refreshTaskSnapshot();
        if (!refreshed && res.body.note && dom.notesList) {
          // The refresh didn't answer, so show the note in the operator's
          // own words rather than the stored marker line.
          if (dom.notesList.firstChild?.className === 'sec-empty') clearChildren(dom.notesList);
          const card = el(doc, 'article', 'task-note-card task-history-operator');
          card.appendChild(el(doc, 'div', 'task-note-body', `You noted: ${check.text}`));
          dom.notesList.appendChild(card);
        }
        return true;
      } catch (err) {
        setNoteStatus((err && err.message) || 'Network error saving note.', 'err');
        return false;
      } finally {
        state.submittingNote = false;
        dom.noteInput.disabled = false;
        if (dom.noteSubmit) {
          dom.noteSubmit.disabled = false;
          dom.noteSubmit.textContent = 'Add Note';
        }
      }
    };

    const fallbackCopy = (text, onDone) => {
      try {
        if (!doc.body || typeof doc.execCommand !== 'function') return;
        const ta = doc.createElement('textarea');
        ta.value = text;
        ta.setAttribute('readonly', '');
        ta.className = 'sr-only-copy';
        doc.body.appendChild(ta);
        ta.select?.();
        doc.execCommand('copy');
        doc.body.removeChild(ta);
        onDone();
      } catch {
        // Clipboard fallback unavailable.
      }
    };

    const setupCopyButtons = () => {
      for (const btn of findByAttr(doc.body || shell, 'data-copy')) {
        if (btn.getAttribute('data-copy-bound') === '1') continue;
        btn.setAttribute('data-copy-bound', '1');
        btn.addEventListener('click', () => {
          const nav = win?.navigator || globalThis.navigator;
          const text = btn.getAttribute('data-copy') || '';
          const done = () => {
            const old = btn.textContent;
            btn.textContent = 'Copied';
            setTimeout(() => {
              btn.textContent = old;
            }, 1500);
          };
          if (nav?.clipboard?.writeText) {
            nav.clipboard.writeText(text).then(done, () => fallbackCopy(text, done));
          } else {
            fallbackCopy(text, done);
          }
        });
      }
    };

    dom.formatMdBtn?.addEventListener('click', () => setMarkdownMode(true));
    dom.formatRawBtn?.addEventListener('click', () => setMarkdownMode(false));
    dom.noteForm?.addEventListener('submit', (ev) => {
      ev?.preventDefault?.();
      submitNote();
    });

    setupCopyButtons();
    syncFormatControls();
    renderRichContent();

    return {
      getState: () => ({ ...state }),
      setMarkdownMode,
      renderRichContent,
      refreshTaskSnapshot,
      submitNote,
      resolver: taskLinkResolver,
      triageActions,
      destroy: () => {
        taskLinkResolver?.destroy?.();
      },
    };
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskTaskDetail = Object.freeze({
    DESK_CSRF_HEADER,
    DESK_CSRF_VALUE,
    NOTE_MAX_CHARS,
    normalizeNoteText,
    buildNoteRequestPayload,
    createTaskDetailController,
  });

  if (typeof document !== 'undefined' && document.getElementById?.('qm-shell')?.getAttribute?.('data-task-id')) {
    createTaskDetailController();
  }
})(typeof globalThis === 'undefined' ? this : globalThis);
