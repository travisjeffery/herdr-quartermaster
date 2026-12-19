(() => {
  'use strict';

  const root = typeof globalThis === 'undefined' ? window : globalThis;

  const CLOSE_MAX_REASON_CHARS = 500;
  const DESK_CSRF_HEADER = 'X-Quartermaster-Desk';
  const DESK_CSRF_VALUE = '1';
  // Reject ASCII controls except tab, line feed and carriage return.
  const CONTROL_CHAR_RE = /[^\t\n\r\x20-\x7e\u0080-\uffff]/;

  const cleanText = (v) => (typeof v === 'string' ? v.trim() : '');

  const truncateChars = (text, maxChars) => {
    const chars = Array.from(cleanText(text));
    if (chars.length <= maxChars) return chars.join('');
    return chars.slice(0, Math.max(0, maxChars)).join('').trimEnd();
  };

  const guidedCloseReason = (rawSignal, rawReason) => {
    const signal = cleanText(rawSignal).toLowerCase();
    const reason = cleanText(rawReason).replace(/\s+/g, ' ');
    if (signal !== 'close?' || !reason) return '';
    if (CONTROL_CHAR_RE.test(reason)) return '';
    const prefixed = /^stale triage:/i.test(reason) ? reason : `Stale triage: ${reason}`;
    return truncateChars(prefixed, CLOSE_MAX_REASON_CHARS);
  };

  const normalizeCloseReason = (raw) => {
    const text = typeof raw === 'string' ? raw : '';
    if (CONTROL_CHAR_RE.test(text)) {
      return {
        ok: false,
        reason: '',
        error: 'Close reason contains invalid control characters.',
      };
    }
    const normalized = text.trim().replace(/\s+/g, ' ');
    if (!normalized) {
      return {
        ok: false,
        reason: '',
        error: 'Close reason is required before confirming.',
      };
    }
    if (Array.from(normalized).length > CLOSE_MAX_REASON_CHARS) {
      return {
        ok: false,
        reason: normalized,
        error: `Close reason exceeds ${CLOSE_MAX_REASON_CHARS} characters.`,
      };
    }
    return { ok: true, reason: normalized, error: '' };
  };

  const buildCloseRequestPayload = ({ bead: task, reason, challengeId, assertion } = {}) => {
    const payload = {
      task: cleanText(task),
      bead: cleanText(task),
      reason: typeof reason === 'string' ? reason : '',
    };
    if (cleanText(challengeId)) {
      payload.webauthn_challenge_id = cleanText(challengeId);
    }
    if (assertion && typeof assertion === 'object') {
      payload.webauthn_assertion = assertion;
    }
    return payload;
  };

  const formatWorkerModelLabel = (rawProvider, rawModel) => {
    const provider = cleanText(rawProvider);
    const model = cleanText(rawModel);
    if (!provider && !model) return '';
    if (!provider) return model;
    if (!model) return provider;
    if (model.toLowerCase().startsWith(`${provider.toLowerCase()}/`)) {
      return model;
    }
    return `${provider}/${model}`;
  };

  const quotaWaitBadgeTone = (rawWait) => {
    const kind = cleanText(typeof rawWait === 'string' ? rawWait : rawWait?.kind).toLowerCase();
    if (kind === 'rate_limit' || kind === 'quota') return 'high';
    return 'warn';
  };

  const mergePromptWithDraft = (currentText, taskId, prompt) => {
    const existing = typeof currentText === 'string' ? currentText : '';
    const trimmed = existing.trim();
    if (!trimmed) {
      return { value: prompt, cursor: prompt.length, changed: existing !== prompt };
    }
    if (trimmed === `${taskId}:` || trimmed === taskId) {
      return { value: prompt, cursor: prompt.length, changed: existing !== prompt };
    }
    if (existing.includes(prompt)) {
      return { value: existing, cursor: existing.length, changed: false };
    }
    const sep = existing.endsWith('\n') ? '' : '\n';
    const next = `${existing}${sep}${prompt}`;
    return { value: next, cursor: next.length, changed: true };
  };

  const composeNudgeDraft = (currentText, rawTaskId, opts = {}) => {
    const existing = typeof currentText === 'string' ? currentText : '';
    const taskId = cleanText(rawTaskId);
    if (!taskId) {
      return { value: existing, cursor: existing.length, changed: false };
    }
    const waitLabel = cleanText(opts?.quotaWaitLabel);
    const prompt = waitLabel
      ? `${taskId}: check worker status (${waitLabel}) and nudge once ready.`
      : `${taskId}: check worker status and nudge if idle or stalled.`;
    return mergePromptWithDraft(existing, taskId, prompt);
  };

  const composeReadyMergeDraft = (currentText, rawTaskId, rawPRNumber) => {
    const existing = typeof currentText === 'string' ? currentText : '';
    const taskId = cleanText(rawTaskId);
    if (!taskId) {
      return { value: existing, cursor: existing.length, changed: false };
    }
    const prNum = Number(rawPRNumber);
    const prompt =
      Number.isFinite(prNum) && prNum > 0
        ? `${taskId}: merge / roll out PR #${Math.floor(prNum)}`
        : `${taskId}: merge / roll out`;
    return mergePromptWithDraft(existing, taskId, prompt);
  };

  const el = (doc, tag, cls, text) => {
    const node = doc.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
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

  const findDescendantsByAttr = (container, attr) => {
    const out = [];
    walkElements(container, (node) => {
      if (typeof node.getAttribute === 'function' && node.getAttribute(attr) !== null) {
        out.push(node);
      }
    });
    return out;
  };

  const isDescendant = (node, container) => {
    let cur = node;
    while (cur) {
      if (cur === container) return true;
      cur = cur.parentNode;
    }
    return false;
  };

  const findDirectInlinePanel = (card) => {
    if (!card || !card.childNodes) return null;
    for (const child of card.childNodes) {
      if (
        child &&
        child.nodeType === 1 &&
        typeof child.getAttribute === 'function' &&
        child.getAttribute('data-inline-close-panel') === '1'
      ) {
        return child;
      }
    }
    return null;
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

  const parseSelfHostFromDOM = (doc) => {
    const shell = doc.getElementById?.('qm-shell');
    if (!shell || typeof shell.getAttribute !== 'function') return false;
    if (shell.getAttribute('data-self-host') === '1') return true;
    const rawCat = shell.getAttribute('data-autonomy-catalog');
    if (rawCat) {
      try {
        const parsed = JSON.parse(rawCat);
        if (parsed && typeof parsed === 'object' && parsed.self_host) return true;
      } catch {
        // Ignore malformed catalog attribute.
      }
    }
    return false;
  };

  const draftKey = (section, task) => `${cleanText(section)}:${cleanText(task)}`;

  const createTriageActionsController = (options = {}) => {
    const doc = options.document || (typeof document === 'undefined' ? null : document);
    const win = options.window || (typeof window === 'undefined' ? root : window);
    const fetchFn =
      options.fetch ||
      (typeof win?.fetch === 'function' ? win.fetch.bind(win) : globalThis.fetch);
    const onComposeDraft = typeof options.onComposeDraft === 'function' ? options.onComposeDraft : () => {};
    const onClosed = typeof options.onClosed === 'function' ? options.onClosed : () => {};
    const onUnauthorized = typeof options.onUnauthorized === 'function' ? options.onUnauthorized : () => {};
    const onNotice = typeof options.onNotice === 'function' ? options.onNotice : () => {};

    let selfHost = doc ? parseSelfHostFromDOM(doc) : false;
    const closeDrafts = new Map();
    const closed = new Set();
    // Drafts belong to presentations; a confirmation is exclusive to the task.
    const isSubmitting = (task) =>
      [...closeDrafts.values()].some((d) => d.bead === task && d.submitting);
    const syncOtherDrafts = (entry) => {
      for (const draft of closeDrafts.values()) {
        if (draft !== entry && draft.bead === entry.bead) draft.syncPanel?.();
      }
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
      return { status: resp.status, ok: resp.ok, body, raw };
    };

    const isDraftOnly = (card) => card?.getAttribute?.('data-close-draft-only') === '1';

    const questionsHeading = () => {
      let found = null;
      walkElements(doc?.getElementById?.('questions'), (node) => {
        if (!found && node.tagName === 'H2' && node.parentNode?.classList?.contains?.('sec-head')) {
          found = node;
        }
      });
      return found;
    };

    const findCardFor = (section, task, container) => {
      // An answered question or filtered row may retain only its editor.
      // Keep that exact panel, even if the active list has been cleared.
      const mounted = closeDrafts.get(draftKey(section, task))?.card;
      if (mounted?.dataset?.activityCloseDraft === task &&
          isDescendant(mounted, container || doc.getElementById('activity')) &&
          findDirectInlinePanel(mounted)) return mounted;
      // Each goal can present the same task. Never remount on a sibling
      // goal or a question with the same ID after a failed confirmation.
      // Search hits are one presentation per task, outside any goal row.
      if (section.startsWith('activity-')) {
        const activity = container || doc.getElementById('activity');
        const attr = section === 'activity-find' ? 'data-find-task' : 'data-goal-row';
        return findDescendantsByAttr(activity, attr).find((row) =>
          row.getAttribute(attr) === task && findCloseButtonOnCard(row, section, task));
      }
      const scope =
        container ||
        (section === 'stale-triage'
          ? doc?.getElementById?.('stale-triage-list') || doc?.getElementById?.('stale-triage')
          : doc?.getElementById?.('questions')) ||
        doc?.body;
      if (!scope) return null;
      // Activity can retire a question without retiring its independent Close
      // draft. Prefer that exact mounted panel, even over a newer question.
      const retained = closeDrafts.get(draftKey(section, task))?.card;
      if (isDraftOnly(retained) && isDescendant(retained, scope) && findDirectInlinePanel(retained)) {
        return retained;
      }
      const attr = section === 'stale-triage' ? 'data-triage-bead' : 'data-question-bead';
      for (const node of findDescendantsByAttr(scope, attr)) {
        if (cleanText(node.getAttribute(attr)) === task) {
          return node;
        }
      }
      return null;
    };

    const findCloseButtonOnCard = (card, section, task) => {
      if (!card) return null;
      for (const btn of findDescendantsByAttr(card, 'data-close-bead')) {
        if (
          btn.tagName === 'BUTTON' &&
          cleanText(btn.getAttribute('data-close-bead')) === task &&
          cleanText(btn.getAttribute('data-close-section')) === section
        ) {
          return btn;
        }
      }
      return null;
    };

    const setTriggerExpanded = (card, section, task, expanded) => {
      const btn = findCloseButtonOnCard(card, section, task);
      if (!btn) return;
      btn.setAttribute('aria-expanded', expanded ? 'true' : 'false');
      btn.classList?.toggle?.('active', expanded);
    };

    const removePanelFromCard = (card, section, task) => {
      if (card.dataset?.activityCloseDraft === task) {
        const focused = card.contains(doc.activeElement);
        card.remove();
        if (focused) doc.getElementById('activity')?.focus({ preventScroll: true });
        return;
      }
      const existing = findDirectInlinePanel(card);
      if (existing && card && typeof card.removeChild === 'function') {
        card.removeChild(existing);
      }
      if (isDraftOnly(card)) {
        card.parentNode?.removeChild(card);
        return;
      }
      setTriggerExpanded(card, section, task, false);
    };

    const retireCloseDrafts = (task) => {
      for (const [key, draft] of closeDrafts) {
        if (draft.bead !== task) continue;
        const card = findCardFor(draft.section, task) || draft.card;
        if (card) removePanelFromCard(card, draft.section, task);
        draft.open = false;
        draft.card = null;
        draft.syncPanel = null;
        closeDrafts.delete(key);
      }
    };

    // A row reread can observe another actor's Close. Clear the controller
    // as well as the DOM so no ghost draft can suppress automatic refresh.
    const markClosed = (task) => {
      if (!task || closed.has(task)) return;
      closed.add(task);
      retireCloseDrafts(task);
    };
    doc?.addEventListener?.('qm-task-closed', (event) => markClosed(event.detail), true);

    const syncEntry = (entry) => {
      if (entry && typeof entry.syncPanel === 'function') {
        entry.syncPanel();
      }
    };

    const finishSubmitFailure = (entry, message, { unauthorized = false } = {}) => {
      if (!entry.open) {
        if (unauthorized) onUnauthorized();
        return;
      }
      entry.submitting = false;
      syncOtherDrafts(entry);
      entry.statusMsg = message;
      entry.statusTone = 'err';
      const liveCard = findCardFor(entry.section, entry.bead);
      if (liveCard) {
        if (entry.card === liveCard && typeof entry.syncPanel === 'function') {
          entry.syncPanel();
          // Disabling Confirm can drop keyboard focus onto the body. Don't
          // steal it if the operator has already moved to another draft.
          if (!unauthorized && isDraftOnly(liveCard) && doc.activeElement === doc.body) {
            findDescendantsByAttr(liveCard, 'data-close-reason-input')[0]?.focus?.();
          }
        } else {
          mountInlinePanel(liveCard, entry, false);
        }
      } else {
        entry.open = false;
        entry.card = null;
        entry.syncPanel = null;
        closeDrafts.delete(draftKey(entry.section, entry.bead));
        onNotice(message, 'err');
      }
      if (unauthorized) {
        onUnauthorized();
      } else if (doc.activeElement === doc.body &&
                 (entry.section.startsWith('activity-') || entry.section === 'task-detail')) {
        liveCard?.querySelector?.('[data-close-reason-input]')?.focus();
      }
    };

    const cancelInlineClose = (section, task, restoreFocus) => {
      const key = draftKey(section, task);
      const entry = closeDrafts.get(key);
      if (entry?.submitting) return;
      const card = findCardFor(section, task) || entry?.card;
      if (entry) {
        entry.open = false;
        entry.card = null;
        entry.syncPanel = null;
      }
      closeDrafts.delete(key);
      if (!card) return;
      removePanelFromCard(card, section, task);
      if (!restoreFocus) return;
      if (!isDraftOnly(card)) {
        findCloseButtonOnCard(card, section, task)?.focus?.();
        return;
      }
      // The original Close trigger left with the answered question.
      const heading = questionsHeading();
      if (heading) {
        heading.tabIndex = -1;
        heading.focus?.();
      }
    };

    const requestSelfHostCloseAssertion = async (task, reason, entry) => {
      const nav = win?.navigator || globalThis.navigator;
      entry.statusMsg = 'Checking whether close needs a passkey…';
      entry.statusTone = '';
      syncEntry(entry);

      const optRes = await postJSON('/desk/close/assertion/options', { task, bead: task, reason });
      if (optRes.status === 401) {
        const err = new Error('Passkey session locked (401) — reload to unlock.');
        err.unauthorized = true;
        throw err;
      }
      // The server says when the unlocked session is enough: no challenge.
      if (optRes.ok && optRes.body?.needs_passkey === false) {
        return { challengeId: '', assertion: null };
      }
      if (!win?.PublicKeyCredential || !nav?.credentials) {
        throw new Error('WebAuthn passkeys are not available in this browser context (requires HTTPS).');
      }
      if (!optRes.ok || !optRes.body?.publicKey || !optRes.body?.challenge_id) {
        throw new Error(optRes.body?.error || `Could not start passkey verification (HTTP ${optRes.status}).`);
      }

      entry.statusMsg = 'Verify with your passkey to authorize closing this task…';
      entry.statusTone = '';
      syncEntry(entry);

      const cred = await nav.credentials.get({
        publicKey: prepareRequestOptions(optRes.body.publicKey),
      });
      if (!cred) {
        throw new Error('Passkey verification cancelled (task left open).');
      }
      return {
        challengeId: optRes.body.challenge_id,
        assertion: serializeAssertion(cred),
      };
    };

    const mountInlinePanel = (card, entry, shouldFocus) => {
      if (!doc || !card || !entry) return null;
      const existing = findDirectInlinePanel(card);
      if (existing && typeof card.removeChild === 'function') {
        card.removeChild(existing);
      }

      const panel = el(doc, 'div', 'inline-close-panel');
      panel.setAttribute('data-inline-close-panel', '1');
      panel.setAttribute('data-close-section', entry.section);
      panel.setAttribute('data-close-bead', entry.bead);
      panel.setAttribute('role', 'region');
      panel.setAttribute('aria-label', `Close ${entry.bead}`);

      const head = el(doc, 'div', 'inline-close-head');
      head.appendChild(el(doc, 'span', 'inline-close-title', `Close ${entry.bead}`));
      head.appendChild(
        el(
          doc,
          'span',
          'inline-close-hint',
          selfHost
            ? 'Human close · passkey verification on confirm when required'
            : 'Human close · enter reason and click Confirm Close',
        ),
      );
      panel.appendChild(head);

      const inputId = `inline-close-reason-${entry.section}-${entry.bead}`;
      const label = el(doc, 'label', 'inline-close-label', 'Close reason (required)');
      label.setAttribute('for', inputId);
      panel.appendChild(label);

      const input = el(doc, 'input', 'inline-close-input');
      input.type = 'text';
      input.id = inputId;
      input.setAttribute('data-close-reason-input', '1');
      input.setAttribute('data-close-section', entry.section);
      input.setAttribute('data-close-bead', entry.bead);
      input.setAttribute('maxlength', String(CLOSE_MAX_REASON_CHARS));
      input.setAttribute('autocomplete', 'off');
      input.setAttribute(
        'placeholder',
        'Reason for closing (e.g. superseded, duplicate, already resolved)…',
      );
      input.value = entry.reason;
      panel.appendChild(input);

      const status = el(doc, 'div', 'inline-close-status');
      status.setAttribute('role', 'status');
      status.setAttribute('aria-live', 'polite');
      panel.appendChild(status);

      const actions = el(doc, 'div', 'inline-close-actions');
      const confirmBtn = el(doc, 'button', 'btn btn-sm btn-danger inline-close-confirm-btn', 'Confirm Close');
      confirmBtn.type = 'button';
      confirmBtn.setAttribute('data-close-confirm', entry.bead);
      confirmBtn.setAttribute('data-close-section', entry.section);

      const cancelBtn = el(doc, 'button', 'btn btn-sm inline-close-cancel-btn', 'Cancel');
      cancelBtn.type = 'button';
      cancelBtn.setAttribute('data-close-cancel', entry.bead);
      cancelBtn.setAttribute('data-close-section', entry.section);

      actions.appendChild(confirmBtn);
      actions.appendChild(cancelBtn);
      panel.appendChild(actions);

      const syncPanel = () => {
        const check = normalizeCloseReason(entry.reason);
        input.disabled = Boolean(entry.submitting);
        confirmBtn.disabled = isSubmitting(entry.bead) || !check.ok;
        confirmBtn.textContent = entry.submitting ? 'Closing…' : 'Confirm Close';
        cancelBtn.disabled = Boolean(entry.submitting);
        status.textContent = entry.statusMsg || '';
        status.className = entry.statusTone
          ? `inline-close-status ${entry.statusTone}`
          : 'inline-close-status';
      };

      entry.card = card;
      entry.syncPanel = syncPanel;

      const submitClose = async () => {
        if (!entry.open || entry.card !== card || isSubmitting(entry.bead)) return;
        const check = normalizeCloseReason(entry.reason);
        if (!check.ok) {
          entry.statusMsg = check.error;
          entry.statusTone = 'err';
          syncEntry(entry);
          input.focus?.();
          return;
        }
        entry.submitting = true;
        entry.statusMsg = `Closing ${entry.bead}…`;
        entry.statusTone = '';
        syncEntry(entry);
        syncOtherDrafts(entry);

        try {
          let challengeId = '';
          let assertion = null;
          if (selfHost) {
            const auth = await requestSelfHostCloseAssertion(entry.bead, check.reason, entry);
            challengeId = auth.challengeId;
            assertion = auth.assertion;
          }
          if (!entry.open) return;
          const payload = buildCloseRequestPayload({
            bead: entry.bead,
            reason: check.reason,
            challengeId,
            assertion,
          });
          const res = await postJSON('/desk/close', payload);
          if (res.status === 401) {
            finishSubmitFailure(
              entry,
              'Session locked (401) — reload to unlock with passkey.',
              { unauthorized: true },
            );
            return;
          }
          if (!res.ok || !res.body?.ok) {
            finishSubmitFailure(
              entry,
              res.body?.error || `Could not close task (HTTP ${res.status}).`,
            );
            return;
          }

          markClosed(entry.bead);
          if (win?.CustomEvent) {
            doc.dispatchEvent?.(new win.CustomEvent('qm-task-closed', { detail: entry.bead }));
          }
          const archivedSuffix =
            Number(res.body.archived_inbox) > 0
              ? ` (archived ${res.body.archived_inbox} inbox item${res.body.archived_inbox === 1 ? '' : 's'})`
              : '';
          onNotice(
            `Closed ${entry.bead}: ${res.body.reason || check.reason}${archivedSuffix}.`,
            res.body.warning ? 'warn' : '',
          );
          onClosed(res.body);
        } catch (err) {
          finishSubmitFailure(
            entry,
            (err && err.message) || 'Network error closing task.',
            { unauthorized: Boolean(err?.unauthorized) },
          );
        }
      };

      input.addEventListener('input', () => {
        entry.reason = String(input.value ?? '');
        entry.selStart = typeof input.selectionStart === 'number' ? input.selectionStart : entry.reason.length;
        entry.selEnd = typeof input.selectionEnd === 'number' ? input.selectionEnd : entry.selStart;
        if (entry.statusTone === 'err') {
          entry.statusMsg = '';
          entry.statusTone = '';
        }
        syncPanel();
      });

      input.addEventListener('keydown', (ev) => {
        if (ev.key === 'Escape') {
          ev.preventDefault?.();
          cancelInlineClose(entry.section, entry.bead, true);
          return;
        }
        if (ev.key === 'Enter') {
          // Never auto-submit on Enter; move focus to explicit Confirm Close button.
          ev.preventDefault?.();
          const check = normalizeCloseReason(entry.reason);
          if (check.ok) {
            confirmBtn.focus?.();
          } else {
            entry.statusMsg = check.error;
            entry.statusTone = 'err';
            syncPanel();
          }
        }
      });

      confirmBtn.addEventListener('click', () => {
        submitClose();
      });

      cancelBtn.addEventListener('click', () => {
        cancelInlineClose(entry.section, entry.bead, true);
      });

      syncPanel();
      card.appendChild(panel);
      setTriggerExpanded(card, entry.section, entry.bead, true);

      if (shouldFocus) {
        if (entry.focusTarget === 'confirm') {
          confirmBtn.focus?.();
        } else if (entry.focusTarget === 'cancel') {
          cancelBtn.focus?.();
        } else {
          input.focus?.();
          const start =
            typeof entry.selStart === 'number' ? entry.selStart : entry.reason.length;
          const end = typeof entry.selEnd === 'number' ? entry.selEnd : entry.reason.length;
          if (typeof input.setSelectionRange === 'function') {
            try {
              input.setSelectionRange(start, end);
            } catch {
              // Ignore selection errors on detached inputs.
            }
          } else {
            input.selectionStart = start;
            input.selectionEnd = end;
          }
        }
      }

      return panel;
    };

    const toggleInlineClose = (section, task, opts = {}) => {
      const sec = cleanText(section);
      const id = cleanText(task);
      if (!sec || !id || closed.has(id)) return;
      const key = draftKey(sec, id);
      const existing = closeDrafts.get(key);
      if (existing && existing.open) {
        if (!existing.submitting) {
          cancelInlineClose(sec, id, false);
        }
        return;
      }
      const card = opts.card || findCardFor(sec, id);
      if (!card) return;
      const prefill = guidedCloseReason(opts.signal, opts.reason);
      const entry = {
        section: sec,
        bead: id,
        open: true,
        reason: prefill,
        signal: cleanText(opts.signal),
        statusMsg: '',
        statusTone: '',
        submitting: false,
        hadFocus: false,
        focusTarget: 'input',
        selStart: 0,
        selEnd: prefill.length,
        card: null,
        syncPanel: null,
      };
      closeDrafts.set(key, entry);
      mountInlinePanel(card, entry, true);
    };

    const captureActiveFocus = (container) => {
      if (!doc || !container) return;
      for (const entry of closeDrafts.values()) {
        if (!entry.card || isDescendant(entry.card, container)) {
          entry.hadFocus = false;
        }
      }
      const active = doc.activeElement;
      if (!active || typeof active.getAttribute !== 'function') return;
      const isInput = active.getAttribute('data-close-reason-input') === '1';
      const isConfirm = cleanText(active.getAttribute('data-close-confirm')) !== '';
      const isCancel = cleanText(active.getAttribute('data-close-cancel')) !== '';
      if (!isInput && !isConfirm && !isCancel) return;
      if (!isDescendant(active, container)) return;
      const sec = cleanText(active.getAttribute('data-close-section'));
      const id = cleanText(
        active.getAttribute('data-close-bead') ||
          active.getAttribute('data-close-confirm') ||
          active.getAttribute('data-close-cancel'),
      );
      const entry = closeDrafts.get(draftKey(sec, id));
      if (!entry) return;
      entry.hadFocus = true;
      if (isInput) {
        entry.focusTarget = 'input';
        entry.reason = String(active.value ?? entry.reason);
        entry.selStart = typeof active.selectionStart === 'number' ? active.selectionStart : entry.reason.length;
        entry.selEnd = typeof active.selectionEnd === 'number' ? active.selectionEnd : entry.selStart;
      } else if (isConfirm) {
        entry.focusTarget = 'confirm';
      } else {
        entry.focusTarget = 'cancel';
      }
    };

    const reconcileSection = (section, container) => {
      const sec = cleanText(section);
      if (!sec) return;
      for (const [key, entry] of Array.from(closeDrafts.entries())) {
        if (entry.section !== sec || !entry.open) continue;
        const card = findCardFor(sec, entry.bead, container);
        if (!card) {
          entry.card = null;
          entry.syncPanel = null;
          if (!entry.submitting) {
            entry.open = false;
            closeDrafts.delete(key);
          }
          continue;
        }
        const shouldFocus = Boolean(entry.hadFocus);
        entry.hadFocus = false;
        mountInlinePanel(card, entry, shouldFocus);
      }
    };

    const bindCloseButton = (btn) => {
      if (!btn || btn.getAttribute('data-close-bound') === '1') return;
      btn.setAttribute('data-close-bound', '1');
      btn.addEventListener('click', () => {
        const task = cleanText(btn.getAttribute('data-close-bead'));
        const section = cleanText(btn.getAttribute('data-close-section'));
        const signal = cleanText(btn.getAttribute('data-close-signal'));
        const reason = cleanText(btn.getAttribute('data-close-reason'));
        if (task && section) {
          let card = btn.parentNode;
          while (card && card.tagName !== 'ARTICLE') {
            card = card.parentNode;
          }
          toggleInlineClose(section, task, { signal, reason, card });
        }
      });
    };

    const buildCloseButton = (section, task, opts = {}) => {
      if (!doc) return null;
      const id = cleanText(task);
      const sec = cleanText(section);
      if (!id || !sec || closed.has(id) || win?.qmDeskTaskLinks?.isValidTaskId?.(task) === false) return null;
      const btn = el(doc, 'button', 'btn btn-xs row-close-btn', 'Close');
      btn.type = 'button';
      btn.setAttribute('data-close-bead', id);
      btn.setAttribute('data-close-section', sec);
      if (cleanText(opts.signal)) btn.setAttribute('data-close-signal', cleanText(opts.signal));
      if (cleanText(opts.reason)) btn.setAttribute('data-close-reason', cleanText(opts.reason));
      const isOpen = Boolean(closeDrafts.get(draftKey(sec, id))?.open);
      btn.setAttribute('aria-expanded', isOpen ? 'true' : 'false');
      if (isOpen) btn.classList.add('active');
      btn.setAttribute('aria-label', `Close ${id}`);
      bindCloseButton(btn);
      return btn;
    };

    const bindNudgeButton = (btn) => {
      if (!btn || btn.getAttribute('data-nudge-bound') === '1') return;
      btn.setAttribute('data-nudge-bound', '1');
      btn.addEventListener('click', () => {
        const task = cleanText(btn.getAttribute('data-nudge-bead'));
        if (!task) return;
        const quotaWaitLabel = cleanText(btn.getAttribute('data-nudge-wait'));
        onComposeDraft(
          (currentText) => composeNudgeDraft(currentText, task, { quotaWaitLabel }),
          `Drafted nudge for ${task} — review and send when ready.`,
        );
      });
    };

    const buildNudgeButton = (task, opts = {}) => {
      if (!doc) return null;
      const id = cleanText(task);
      if (!id) return null;
      const btn = el(doc, 'button', 'btn btn-xs row-nudge-btn', 'Nudge');
      btn.type = 'button';
      btn.setAttribute('data-nudge-bead', id);
      if (cleanText(opts.quotaWaitLabel)) {
        btn.setAttribute('data-nudge-wait', cleanText(opts.quotaWaitLabel));
      }
      btn.setAttribute('aria-label', `Nudge worker for ${id} via Desk`);
      bindNudgeButton(btn);
      return btn;
    };

    const bindReadyMergeButton = (btn) => {
      if (!btn || btn.getAttribute('data-ready-merge-bound') === '1') return;
      btn.setAttribute('data-ready-merge-bound', '1');
      btn.addEventListener('click', () => {
        const task = cleanText(btn.getAttribute('data-ready-merge-bead'));
        const prNum = Number(btn.getAttribute('data-ready-merge-pr'));
        if (!task) return;
        const prSuffix = Number.isFinite(prNum) && prNum > 0 ? ` (PR #${Math.floor(prNum)})` : '';
        onComposeDraft(
          (currentText) => composeReadyMergeDraft(currentText, task, prNum),
          `Drafted merge / rollout request for ${task}${prSuffix} — review and send when ready.`,
        );
      });
    };

    const buildReadyMergeButton = (task, prNumber) => {
      if (!doc) return null;
      const id = cleanText(task);
      if (!id) return null;
      const prNum = Number(prNumber);
      const btn = el(doc, 'button', 'btn btn-primary ready-merge-btn', 'Ask Desk to merge / roll out');
      btn.type = 'button';
      btn.setAttribute('data-ready-merge-bead', id);
      if (Number.isFinite(prNum) && prNum > 0) {
        btn.setAttribute('data-ready-merge-pr', String(Math.floor(prNum)));
        btn.setAttribute('aria-label', `Ask Desk to merge or roll out PR #${Math.floor(prNum)} for ${id}`);
      } else {
        btn.setAttribute('aria-label', `Ask Desk to merge or roll out ${id}`);
      }
      bindReadyMergeButton(btn);
      return btn;
    };

    const hydrateFromDOM = () => {
      if (!doc) return;
      selfHost = parseSelfHostFromDOM(doc);
      for (const btn of findDescendantsByAttr(doc.body, 'data-close-bead')) {
        if (btn.tagName === 'BUTTON') bindCloseButton(btn);
      }
      for (const btn of findDescendantsByAttr(doc.body, 'data-nudge-bead')) {
        if (btn.tagName === 'BUTTON') bindNudgeButton(btn);
      }
      for (const btn of findDescendantsByAttr(doc.body, 'data-ready-merge-bead')) {
        if (btn.tagName === 'BUTTON') bindReadyMergeButton(btn);
      }
    };

    const updateFromSnapshot = (body) => {
      if (!body || typeof body !== 'object') return;
      if (typeof body.viewer?.self_host === 'boolean') {
        selfHost = body.viewer.self_host;
      } else if (typeof body.autonomy?.self_host === 'boolean') {
        selfHost = body.autonomy.self_host;
      }
    };

    const hasOpenClose = () => {
      for (const entry of closeDrafts.values()) {
        if (entry.open) return true;
      }
      return false;
    };

    return {
      hydrateFromDOM,
      updateFromSnapshot,
      captureActiveFocus,
      reconcileSection,
      toggleInlineClose,
      cancelInlineClose,
      retireCloseDrafts,
      bindCloseButton,
      buildCloseButton,
      bindNudgeButton,
      buildNudgeButton,
      bindReadyMergeButton,
      buildReadyMergeButton,
      hasOpenClose,
      getOpenDraft: (section, task) => {
        const e = closeDrafts.get(draftKey(section, task));
        if (!e) return null;
        return {
          section: e.section,
          bead: e.bead,
          open: e.open,
          reason: e.reason,
          signal: e.signal,
          statusMsg: e.statusMsg,
          statusTone: e.statusTone,
          submitting: e.submitting,
          hadFocus: e.hadFocus,
          focusTarget: e.focusTarget,
          selStart: e.selStart,
          selEnd: e.selEnd,
        };
      },
      isSelfHost: () => selfHost,
    };
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskTriageActions = Object.freeze({
    CLOSE_MAX_REASON_CHARS,
    DESK_CSRF_HEADER,
    DESK_CSRF_VALUE,
    guidedCloseReason,
    normalizeCloseReason,
    buildCloseRequestPayload,
    formatWorkerModelLabel,
    quotaWaitBadgeTone,
    composeNudgeDraft,
    composeReadyMergeDraft,
    createTriageActionsController,
  });
})(typeof globalThis === 'undefined' ? this : globalThis);
