(() => {
  if (typeof window === 'undefined' || typeof document === 'undefined') return;

  const FORM_MEDIA = 'application/vnd.quartermaster.backlog-form+json';
  const RESULT_MEDIA = 'application/vnd.quartermaster.backlog-result+json';
  const state = {
    root: null,
    catchup: null,
    actions: [],
    index: 0,
    currentID: '',
    later: new Set(),
    cleared: 0,
    focusCurrent: false,
    anchor: null,
    abort: null,
    posting: false,
    sending: false,
    view: null,
    path: '',
    action: null,
  };
  let dialog, titleEl, bodyEl, statusEl, dismissEl;

  const text = (v) => (typeof v === 'string' ? v : v == null ? '' : String(v));
  const make = (tag, cls, value) => {
    const el = document.createElement(tag);
    if (cls) el.className = cls;
    if (value != null) el.textContent = text(value);
    return el;
  };
  // Signed paths carry a fresh nonce on every snapshot, so they never belong
  // in an item's identity: "Later" and the current item must survive a refresh.
  const actionID = (a) => [a?.kind, a?.task, a?.hash, a?.result_id, a?.command, a?.pr_number].map(text).join('|');
  const hooks = () => window.qmDeskQueueHooks || {};
  const decidable = (a) => !!(a.path || a.free_text_path || a.command || (Array.isArray(a.choices) && a.choices.some((c) => c?.path)));
  // Every waiting item stays in the queue, since Attention no longer repeats
  // the source panels below it. An item with no in-page control links to its
  // task instead of disappearing.
  const actionable = (a) => !!a && typeof a === 'object' && !!text(a.task)
    && (a.kind !== 'result' || (!!a.result_id && !hooks().acked?.(a.result_id)));
  const taskHref = (id) => window.qmDeskTaskLinks?.taskHref?.(text(id)) || '';
  const orderedActions = () => {
    const all = (Array.isArray(state.catchup?.actions) ? state.catchup.actions : []).filter(actionable);
    return [...all.filter((a) => !state.later.has(actionID(a))), ...all.filter((a) => state.later.has(actionID(a)))];
  };

  const choiceLink = (choice, action) => {
    const a = make('a', 'opt-btn' + (choice.recommended ? ' rec-opt' : ''));
    a.href = choice.path;
    a.dataset.backlogPath = choice.path;
    a.dataset.backlogChoice = text(choice.number);
    a.dataset.backlogTask = text(action.task);
    const top = make('span', 'opt-top');
    top.append(make('span', '', `${choice.number}. ${choice.label}`));
    if (choice.recommended) top.append(make('span', 'tag med', 'Recommended'));
    a.append(top);
    if (choice.description) a.append(make('span', 'opt-desc', choice.description));
    return a;
  };

  const renderQueue = (root, catchup) => {
    if (!root || !catchup) return;
    state.root = root;
    state.catchup = catchup;
    state.actions = orderedActions();
    const at = state.actions.findIndex((a) => actionID(a) === state.currentID);
    state.index = at >= 0 ? at : Math.min(state.index, Math.max(0, state.actions.length - 1));
    state.currentID = state.actions[state.index] ? actionID(state.actions[state.index]) : '';
    root.replaceChildren();

    if (!state.actions.length) {
      root.append(make('div', 'catchup-clear-state', 'Backlog clear — nothing needs you.'));
      return;
    }
    const action = state.actions[state.index];
    const progress = make('div', 'catchup-progress');
    progress.setAttribute('aria-live', 'polite');
    progress.textContent = `${state.index + 1} of ${state.actions.length} in queue${state.cleared ? ` · ${state.cleared} cleared this session` : ''}`;
    root.append(progress);

    const card = make('article', 'card catchup-current');
    card.dataset.catchupTask = text(action.task);
    const meta = make('div', 'card-meta');
    meta.append(make('span', 'tag mono', action.task), make('span', 'tag', action.kind));
    if (typeof action.class === 'number' && action.class >= 0) meta.append(make('span', 'tag', `C${action.class}`));
    card.append(meta);
    const heading = make('div', 'fleet-row-title', action.title);
    heading.tabIndex = -1;
    card.append(heading);
    if (action.question) card.append(make('div', 'catchup-question', action.question));
    if (action.evidence) card.append(make('div', 'catchup-evidence', action.evidence));

    const opts = make('div', 'opts');
    for (const choice of Array.isArray(action.choices) ? action.choices : []) {
      if (choice?.path) opts.append(choiceLink(choice, action));
    }
    // A recommended choice button already carries its own tag, so the
    // separate recommendation line only appears when no choice shows it.
    const tagged = (action.choices || []).some((c) => c?.path && c.recommended);
    if (Number(action.recommendation) > 0 && !tagged) {
      card.append(make('div', 'rec', `Recommendation: ${action.recommendation}${action.recommendation_label ? ` — ${action.recommendation_label}` : ''}`));
    }
    if (action.path && action.kind === 'plan') {
      const a = make('a', 'opt-btn', 'Review & approve plan');
      a.href = action.path;
      a.dataset.backlogPath = action.path;
      opts.append(a);
    }
    if (action.free_text_path) {
      const a = make('a', 'opt-btn', 'Answer…');
      a.href = action.free_text_path;
      a.dataset.backlogPath = action.free_text_path;
      opts.append(a);
    }
    if (action.kind === 'merge') {
      const merge = make('button', 'btn btn-primary', 'Ask Desk to merge / roll out');
      merge.type = 'button';
      merge.addEventListener('click', () => hooks().merge?.(text(action.task), Number(action.pr_number)));
      opts.append(merge);
      if (/^https:\/\/github\.com\//.test(text(action.pr_url))) {
        const gh = make('a', 'btn', 'Open on GitHub ↗');
        gh.href = action.pr_url;
        gh.target = '_blank';
        gh.rel = 'noopener noreferrer';
        opts.append(gh);
      }
    }
    if (action.kind === 'result') {
      const ack = make('button', 'btn btn-primary', 'Ack result');
      ack.type = 'button';
      ack.addEventListener('click', async () => {
        try { await hooks().ack?.(action.result_id, ack); } catch { return; }
        if (hooks().acked?.(action.result_id)) {
          state.cleared++;
          state.currentID = '';
          renderQueue(root, catchup);
        }
      });
      opts.append(ack);
    }
    if (!decidable(action) && action.kind !== 'merge' && action.kind !== 'result' && taskHref(action.task)) {
      const open = make('a', 'opt-btn', 'Open task');
      open.href = taskHref(action.task);
      opts.append(open);
    }
    if (opts.childNodes.length) card.append(opts);
    if (action.command) {
      const box = make('div', 'run-box');
      box.append(make('pre', '', action.command));
      const copy = make('button', 'btn copy-btn', 'Copy command');
      copy.type = 'button';
      copy.dataset.copy = action.command;
      box.append(copy);
      card.append(box);
    }
    if (!opts.childNodes.length && action.answer) card.append(make('div', 'details', action.answer));
    // The worker's full Details block is written for agents and audits; the
    // operator decides from the title, question, evidence and choices, and
    // opens the rest only on demand.
    if (action.details) {
      const more = make('details', 'catchup-more');
      more.append(make('summary', '', 'Full context'), make('div', 'details', action.details));
      card.append(more);
    }

    const nav = make('div', 'catchup-nav');
    if (state.index > 0) {
      const prev = make('button', 'btn btn-sm', 'Previous');
      prev.type = 'button';
      prev.addEventListener('click', () => { state.index--; state.currentID = ''; state.focusCurrent = true; renderQueue(root, catchup); });
      nav.append(prev);
    }
    if (state.actions.length > 1) {
      const later = make('button', 'btn btn-sm', 'Later');
      later.type = 'button';
      later.addEventListener('click', () => {
        state.later.add(actionID(action));
        state.index = 0;
        state.currentID = '';
        state.focusCurrent = true;
        renderQueue(root, catchup);
      });
      nav.append(later);
    }
    if (nav.childNodes.length) card.append(nav);
    root.append(card);

    if (state.actions.length > 1) {
      const details = make('details', 'catchup-queue-list');
      details.append(make('summary', '', `Queue (${state.actions.length})`));
      state.actions.forEach((item, i) => {
        const b = make('button', 'catchup-queue-item', `${i + 1}. ${item.title || item.task}`);
        b.type = 'button';
        b.dataset.catchupTask = text(item.task);
        b.dataset.catchupKind = text(item.kind);
        b.setAttribute('aria-current', i === state.index ? 'true' : 'false');
        b.addEventListener('click', () => { state.index = i; state.currentID = ''; state.focusCurrent = true; renderQueue(root, catchup); });
        details.append(b);
      });
      root.append(details);
    }
    if (state.focusCurrent) {
      state.focusCurrent = false;
      heading.focus({ preventScroll: true });
    }
  };

  const ensureDialog = () => {
    if (dialog) return dialog;
    dialog = make('dialog', 'qm-backlog-decision');
    dialog.setAttribute('aria-labelledby', 'qm-backlog-decision-title');
    const head = make('div', 'qm-backlog-head');
    titleEl = make('strong', '', 'Decision');
    titleEl.id = 'qm-backlog-decision-title';
    dismissEl = make('button', 'btn btn-sm', 'Close');
    dismissEl.type = 'button';
    dismissEl.addEventListener('click', () => closePanel());
    head.append(titleEl, dismissEl);
    bodyEl = make('div', 'qm-backlog-body');
    statusEl = make('p', 'qm-backlog-status');
    statusEl.setAttribute('role', 'status');
    statusEl.setAttribute('aria-live', 'polite');
    dialog.append(head, bodyEl, statusEl);
    dialog.addEventListener('cancel', (event) => {
      if (state.posting) event.preventDefault();
    });
    dialog.addEventListener('close', () => {
      state.abort?.abort();
      state.abort = null;
      state.posting = false;
      state.sending = false;
      state.anchor?.focus?.();
    });
    document.body.append(dialog);
    return dialog;
  };

  const openDialog = (anchor) => {
    ensureDialog();
    state.anchor = anchor || document.activeElement;
    if (!dialog.open) {
      try { dialog.showModal(); } catch { dialog.setAttribute('open', ''); }
    }
  };
  const closePanel = () => {
    if (!dialog || state.posting) return;
    if (dialog.open) dialog.close();
  };
  const setStatus = (value) => { if (statusEl) statusEl.textContent = text(value); };
  const showText = (title, body) => {
    dismissEl.hidden = false;
    titleEl.textContent = title;
    bodyEl.replaceChildren();
    if (body) bodyEl.append(make('pre', 'qm-backlog-text', body));
    setStatus('');
  };

  const sameOriginPath = (raw) => {
    try {
      const url = new URL(raw, window.location.href);
      return url.origin === window.location.origin ? url : null;
    } catch {
      return null;
    }
  };
  const decisionPath = (raw) => {
    const url = sameOriginPath(raw);
    if (!url) return null;
    const p = url.pathname;
    const ok = p.startsWith('/tap/') || /^\/(?:desk|inbox)\/plan\/[^/]+$/.test(p) || /^\/(?:desk|inbox)\/distill\/[^/]+\/(?:approve|dismiss)$/.test(p);
    return ok ? url : null;
  };

  const getForm = async (path, signal) => {
    let url = path;
    for (let hop = 0; hop < 4; hop++) {
      const response = await window.fetch(url, { headers: { Accept: FORM_MEDIA }, redirect: 'manual', signal });
      if ([301, 302, 303, 307, 308].includes(response.status)) {
        const next = decisionPath(response.headers.get('location') || '');
        if (!next) throw new Error('redirected outside the decision routes');
        url = next.pathname + next.search;
        continue;
      }
      const type = response.headers.get('content-type') || '';
      if (!response.ok || !type.startsWith(FORM_MEDIA)) throw new Error('decision unavailable');
      return { view: await response.json(), path: url };
    }
    throw new Error('too many redirects');
  };

  const removeAnsweredCards = (path, view) => {
    document.querySelectorAll('#activity a[href]').forEach((a) => {
      const url = sameOriginPath(a.getAttribute('href'));
      if (url && url.pathname + url.search === path) a.closest('article')?.remove();
    });
    if ((view.kind === 'question' || view.kind === 'prompt') && view.task) {
      document.querySelector(`#activity article[data-question-bead="${CSS.escape(view.task)}"]`)?.remove();
    }
  };

  const refreshAfterAnswer = async () => {
    if (state.action && state.catchup && state.root) {
      const id = actionID(state.action);
      state.catchup = { ...state.catchup, actions: state.catchup.actions.filter((a) => actionID(a) !== id) };
      renderQueue(state.root, state.catchup);
    }
    try { await window.qmDeskRefreshCatchup?.(); } catch { /* the local queue already advanced */ }
  };

  const refusePanel = (message) => {
    const current = state.view;
    showText('Decision unavailable', current?.text || '');
    setStatus(message || 'This exact decision is no longer available here. Reload /desk to re-read it.');
    dismissEl?.focus();
  };

  const panelAPI = (form) => ({
    signal: state.abort?.signal,
    setBusy(busy) {
      state.posting = !!busy;
      form.querySelector('fieldset')?.toggleAttribute('disabled', !!busy);
      if (dismissEl) dismissEl.disabled = !!busy;
      if (busy) setStatus('Working…');
    },
    submit: (f, submitter) => sendForm(f, submitter),
    refuse: () => refusePanel(),
  });

  async function sendForm(form, submitter) {
    // The passkey binder marks the panel busy (posting) before it calls
    // submit, so the POST itself needs its own in-flight guard.
    if (state.sending) return;
    const view = state.view;
    const path = state.path;
    const ordered = orderedActions();
    const at = state.action ? ordered.findIndex((a) => actionID(a) === actionID(state.action)) : -1;
    const next = at >= 0 ? ordered.slice(at + 1).find(Boolean) || ordered.find((a) => actionID(a) !== actionID(state.action)) : null;
    state.sending = true;
    state.posting = true;
    dismissEl.disabled = true;
    setStatus('Working…');
    // A disabled fieldset keeps the passkey ceremony from being edited, but
    // FormData omits disabled controls. Re-enable it only for the synchronous
    // snapshot of the exact fields the assertion was bound to.
    const fieldset = form.querySelector('fieldset');
    const fieldsetDisabled = !!fieldset?.disabled;
    if (fieldsetDisabled) fieldset.disabled = false;
    const body = new URLSearchParams(new FormData(form, submitter));
    if (fieldsetDisabled) fieldset.disabled = true;
    try {
      const response = await window.fetch(form.action, {
        method: 'POST',
        headers: { Accept: RESULT_MEDIA },
        body,
        redirect: 'manual',
      });
      const outcome = response.headers.get('x-quartermaster-tap-outcome') || '';
      const type = response.headers.get('content-type') || '';
      let message = '';
      if (type.startsWith(RESULT_MEDIA) || type.includes('application/json')) {
        try { message = text((await response.clone().json())?.message); } catch { /* ignored below */ }
      }
      if (!response.ok || !['answered', 'approved', 'dismissed'].includes(outcome)) throw new Error('unconfirmed');
      state.cleared++;
      state.sending = false;
      state.posting = false;
      dismissEl.disabled = false;
      removeAnsweredCards(path, view);
      await refreshAfterAnswer();
      showText('Decision recorded', message || 'The decision was recorded.');
      if (next) {
        const nextBtn = make('button', 'btn btn-primary', 'Next decision');
        nextBtn.type = 'button';
        nextBtn.addEventListener('click', () => openAction(next, dismissEl));
        bodyEl.append(nextBtn);
        nextBtn.focus();
      } else {
        dismissEl.focus();
      }
    } catch {
      state.sending = false;
      state.posting = false;
      dismissEl.disabled = false;
      showText('No confirmed outcome', view?.text || '');
      setStatus('No confirmed outcome was reported, so this panel will not retry the same answer. Close it and re-read the decision before acting again.');
      dismissEl.focus();
    }
  }

  // A decision whose answer is already chosen (a choice tapped on the card,
  // or a link bound to one answer) confirms with one line of what it will
  // do and Yes/Cancel; the full decision text stays behind a disclosure.
  const firstLine = (v, max = 160) => {
    const line = text(v).split('\n').map((l) => l.trim()).find(Boolean) || '';
    return line.length > max ? `${line.slice(0, max - 1)}…` : line;
  };
  const confirmSummary = (view, preselect = '') => {
    const options = Array.isArray(view?.options) ? view.options : [];
    const picked = text(preselect || (view?.choice_locked ? view.choice : ''));
    const option = picked && picked !== 'text' ? options.find((o) => text(o.number) === picked) : null;
    if (!option) return null;
    const task = text(view.task);
    const label = text(option.label) || picked;
    const context = firstLine(view.summary) || firstLine(view.text);
    switch (view.kind) {
      case 'plan': {
        const digest = text(view.target).slice(0, 12);
        return { choice: picked, title: 'Approve this plan?', effect: `Runs plan ${digest}${task ? ` for ${task}` : ''}.`, context, button: 'Approve' };
      }
      case 'proposal': {
        const dismiss = (view.action || picked) === 'dismiss';
        return { choice: picked, title: dismiss ? 'Dismiss this proposal?' : 'Approve this proposal?', effect: dismiss ? 'Dismisses the proposal; nothing changes.' : 'Applies the proposed change.', context, button: dismiss ? 'Dismiss' : 'Approve' };
      }
      case 'prompt':
        return { choice: picked, title: task ? `Reply for ${task}?` : 'Reply to this prompt?', effect: `${picked}. ${label}`, context, button: `Yes, reply ${picked}` };
      default:
        return { choice: picked, title: task ? `Answer ${task}?` : 'Send this answer?', effect: `${picked}. ${label}`, context, button: `Yes, answer ${picked}` };
    }
  };

  const mountForm = (view, path, preselect = '', full = false) => {
    state.view = view;
    state.path = path;
    const confirm = full ? null : confirmSummary(view, preselect);
    titleEl.textContent = confirm?.title || view.title || 'Decision';
    dismissEl.hidden = !!confirm; // Cancel sits beside the confirm button
    bodyEl.replaceChildren();
    setStatus('');
    if (confirm) {
      bodyEl.append(make('p', 'qm-backlog-effect', confirm.effect));
      if (confirm.context) bodyEl.append(make('p', 'qm-backlog-context', confirm.context));
    } else if (view.summary) {
      bodyEl.append(make('p', 'qm-backlog-context', firstLine(view.summary)));
    }
    let details = null;
    if (view.text) {
      details = make('details', 'qm-backlog-details');
      details.append(make('summary', '', 'Full decision'), make('pre', 'qm-backlog-text', view.text));
    }
    if (view.passkey && !window.PublicKeyCredential) {
      setStatus('This browser cannot complete the passkey check, so the decision is read-only here.');
      const a = make('a', 'btn', 'Open the standalone decision page');
      a.href = path;
      bodyEl.append(a);
      if (details) bodyEl.append(details);
      dismissEl.hidden = false;
      dismissEl.focus();
      return;
    }
    const form = make('form', 'qm-backlog-form');
    form.method = 'post';
    form.action = path;
    const fields = make('fieldset');
    form.append(fields);
    const addHidden = (name, value) => {
      const input = make('input');
      input.type = 'hidden';
      input.name = name;
      input.value = text(value);
      fields.append(input);
    };
    if (view.token) addHidden('token', view.token);
    if (view.passkey) {
      addHidden('webauthn_challenge_id', '');
      addHidden('webauthn_assertion', '');
    }

    const options = Array.isArray(view.options) ? view.options : [];
    const submits = [];
    let textArea = null;
    let confirmActions = null;
    if (confirm) {
      const actions = make('div', 'qm-backlog-actions');
      // The confirm button carries the choice itself, as the passkey binder
      // signs the submitter's choice.
      const yes = make('button', 'btn btn-primary qm-backlog-yes', confirm.button);
      yes.type = 'submit';
      yes.name = 'choice';
      yes.value = confirm.choice;
      const no = make('button', 'btn', 'Cancel');
      no.type = 'button';
      no.addEventListener('click', () => closePanel());
      actions.append(yes, no);
      if (!view.choice_locked && (options.length > 1 || view.free_text)) {
        const other = make('button', 'linkish qm-backlog-other', 'Other answers…');
        other.type = 'button';
        other.addEventListener('click', () => mountForm(view, path, '', true));
        actions.append(other);
      }
      confirmActions = actions;
    }
    const selectChoice = () => {
      const chosen = form.querySelector('input[name="choice"]:checked')?.value || '';
      submits.forEach(({ number, button }) => { button.hidden = number !== chosen; });
      if (textArea) textArea.required = chosen === 'text';
    };
    const addOption = (number, label, submitLabel) => {
      const value = text(number);
      const row = make('label', 'qm-backlog-choice');
      const input = make('input');
      input.type = 'radio';
      input.name = 'choice';
      input.value = value;
      input.checked = value === (preselect || view.choice);
      input.disabled = !!view.choice_locked && value !== view.choice;
      input.addEventListener('change', selectChoice);
      row.append(input, make('span', '', label));
      fields.append(row);
      const button = make('button', 'btn btn-primary qm-backlog-submit', submitLabel || `Submit ${value}`);
      button.type = 'submit';
      fields.append(button);
      submits.push({ number: value, button });
    };
    if (!confirm) {
      options.forEach((o) => addOption(o.number, o.label, view.kind === 'plan' || view.kind === 'proposal' ? o.label : `Submit ${o.number}`));
      if (view.free_text && view.kind === 'question' && !view.choice_locked) addOption('text', 'Free text', 'Submit free text');
      if (!options.length) {
        const button = make('button', 'btn btn-primary', 'Submit');
        button.type = 'submit';
        fields.append(button);
      }
    }
    if (view.free_text && !confirm) {
      const label = make('label', 'qm-backlog-field', view.kind === 'question' ? 'Details or free-text answer' : 'Text');
      const area = make('textarea');
      textArea = area;
      area.name = 'text';
      area.rows = 4;
      if (view.max_chars) area.maxLength = view.max_chars;
      label.append(area);
      fields.append(label);
    }
    if (view.reason) {
      const label = make('label', 'qm-backlog-field', 'Dismissal reason (optional)');
      const area = make('textarea');
      area.name = 'reason';
      area.rows = 3;
      if (view.max_chars) area.maxLength = view.max_chars;
      label.append(area);
      fields.append(label);
    }
    if (confirmActions) fields.append(confirmActions);

    const panel = panelAPI(form);
    let bound = false;
    if (view.passkey && view.passkey_card) {
      form.setAttribute('data-passkey-card', '');
      form.setAttribute('data-webauthn-approval', 'tap');
      form.setAttribute('data-webauthn-token', path.split('/tap/')[1] || '');
      form.setAttribute('data-webauthn-choice', view.choice || '');
      bound = !!window.qmBindMarkedConfirmation?.(form, statusEl, panel);
    } else if (view.passkey) {
      if (view.kind === 'plan') {
        form.setAttribute('data-webauthn-approval', 'plan');
        form.setAttribute('data-webauthn-digest', view.target || '');
      } else if (view.kind === 'proposal') {
        form.setAttribute('data-webauthn-approval', 'distill');
        form.setAttribute('data-webauthn-proposal-id', view.target || '');
        form.setAttribute('data-webauthn-action', view.action || view.choice || '');
      } else {
        form.setAttribute('data-webauthn-approval', 'tap');
        form.setAttribute('data-webauthn-token', path.split('/tap/')[1] || '');
        form.setAttribute('data-webauthn-choice', view.choice || '');
      }
      bound = !!window.qmBindTapConfirmation?.(form, statusEl, panel);
    }
    if (view.passkey && !bound) {
      refusePanel('The passkey binder is unavailable, so this decision is read-only here.');
      return;
    }
    if (!view.passkey) {
      form.addEventListener('submit', (event) => {
        event.preventDefault();
        void sendForm(form, event.submitter);
      });
    }
    bodyEl.append(form);
    if (details) bodyEl.append(details);
    if (!confirm) selectChoice();
    (form.querySelector('button[type="submit"]:not([hidden])') || form.querySelector('input,textarea'))?.focus();
  };

  async function openPath(path, anchor, action = null, preselect = '') {
    const url = decisionPath(path);
    if (!url) return false;
    openDialog(anchor);
    state.abort?.abort();
    state.abort = new AbortController();
    state.action = action;
    state.view = null;
    showText('Decision', 'Loading the live decision…');
    dismissEl.focus();
    try {
      const got = await getForm(url.pathname + url.search, state.abort.signal);
      mountForm(got.view, got.path, preselect);
    } catch (err) {
      if (err?.name === 'AbortError') return true;
      refusePanel();
    }
    return true;
  }

  const openLocal = (action, anchor) => {
    openDialog(anchor);
    state.action = action;
    state.view = null;
    showText(action.title || 'Decision', [action.question, action.details, action.evidence, action.command, action.answer].filter(Boolean).join('\n\n'));
    if (action.command) {
      const copy = make('button', 'btn copy-btn', 'Copy command');
      copy.type = 'button';
      copy.dataset.copy = action.command;
      bodyEl.append(copy);
      setStatus('Run this yourself; the browser cannot execute it or mark it done.');
    }
    dismissEl.focus();
  };

  function openAction(action, anchor, preselect = '') {
    if (!action) return;
    const choice = (action.choices || []).find((c) => text(c.number) === text(preselect));
    const path = action.kind === 'question'
      ? action.free_text_path || action.path || choice?.path || action.choices?.[0]?.path
      : choice?.path || action.path || action.free_text_path;
    if (!path) {
      openLocal(action, anchor);
      return;
    }
    void openPath(path, anchor, action, preselect);
  }

  const markCaughtUp = async (button) => {
    const path = button.dataset.catchupClear;
    if (!path || button.disabled) return;
    button.disabled = true;
    try {
      const response = await window.fetch(path, { method: 'POST', headers: { Accept: RESULT_MEDIA } });
      if (!response.ok || response.headers.get('x-quartermaster-tap-outcome') !== 'caught_up') throw new Error('clear failed');
      await window.qmDeskRefreshCatchup?.();
    } catch {
      // The button below is re-enabled either way: on failure so the operator
      // can retry, and on success so later changes can be marked caught up.
    } finally {
      button.disabled = false;
    }
  };

  document.addEventListener('click', (event) => {
    const clear = event.target.closest?.('[data-catchup-clear]');
    if (clear) {
      event.preventDefault();
      void markCaughtUp(clear);
      return;
    }
    if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    // Any decision link on /desk opens the sheet, not only Activity links;
    // decisionPath still limits this to signed decision paths. The sheet's
    // own standalone-page fallback link must keep navigating.
    const a = event.target.closest?.('a[href]');
    if (!a || a.closest('.qm-backlog-decision')) return;
    const url = decisionPath(a.getAttribute('href'));
    if (!url) return;
    event.preventDefault();
    event.stopPropagation();
    const path = url.pathname + url.search;
    let action = state.actions.find((item) => item.path === path || item.free_text_path === path || (item.choices || []).some((c) => c.path === path)) || null;
    if (a.closest('#catchup-actions')) {
      action = state.actions[state.index] || action;
      openAction(action, a, a.dataset.backlogChoice || '');
      return;
    }
    void openPath(path, a, action, a.dataset.backlogChoice || '');
  }, true);

  window.qmBacklogDecision = { renderQueue, openAction, openPath, confirmSummary };
})();


