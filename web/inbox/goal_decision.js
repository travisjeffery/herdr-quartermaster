// Presentation only. No bearer links, challenges, assertions or choices are
// attached to the trail. Only a matching issued passkey card gets a form.
(() => {
  const activity = document.getElementById('activity');
  if (!activity) return;
  const el = (tag, text, cls) => {
    const node = document.createElement(tag);
    if (text != null) node.textContent = text;
    if (cls) node.className = cls;
    return node;
  };
  const dialog = el('dialog', null, 'ga-decision');
  if (typeof dialog.showModal !== 'function') return;  // retain the read-only trail disclosure
  dialog.id = 'ga-decision-panel';
  const title = el('h2', 'Decision');
  title.id = 'ga-decision-title';
  dialog.setAttribute('aria-labelledby', title.id);
  const dismiss = el('button', 'Close', 'btn');
  dismiss.type = 'button';
  const head = el('div', null, 'ga-decision-head');
  head.append(title, dismiss);
  const subject = el('p', '', 'ga-decision-sub');
  const body = el('div', null, 'ga-decision-body');
  const status = el('p', '', 'ga-decision-status');
  status.setAttribute('role', 'status');
  dialog.append(head, subject, body, status);
  document.body.append(dialog);
  let current;
  const active = s => current === s && !s.abort.signal.aborted;
  const close = () => {
    if (!current || current.posting) return;
    const s = current;
    current = null;
    s.abort.abort();
    s.marker.classList.remove('ga-decision-anchor');
    s.marker.setAttribute('aria-expanded', 'false');
    dialog.close();
    body.replaceChildren();  // release the on-demand canonical form
    (s.focus?.isConnected ? s.focus : activity).focus({preventScroll: true});
    if (s.restoreScroll) window.scrollTo(s.restoreScroll.x, s.restoreScroll.y);
  };
  dismiss.addEventListener('click', close);
  dialog.addEventListener('cancel', event => {
    event.preventDefault();
    close();
  });
  dialog.addEventListener('click', event => {
    if (event.target !== dialog) return;
    const r = dialog.getBoundingClientRect();
    if (event.clientX < r.left || event.clientX > r.right || event.clientY < r.top ||
        event.clientY > r.bottom)
      close();
  });
  const formMedia = 'application/vnd.quartermaster.marked-form+json';
  const resultMedia = 'application/vnd.quartermaster.tap-result+json';
  const rowMedia = 'application/vnd.quartermaster.activity-row+json';
  const get = async (path, type, s) => {
    const res = await fetch(path, {
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
      signal: AbortSignal.any ? AbortSignal.any([s.abort.signal, AbortSignal.timeout(15000)]) :
                                s.abort.signal,
      headers: {Accept: type}
    });
    if (!res.ok || !(res.headers.get('Content-Type') || '').startsWith(type))
      throw Error('unavailable');
    return res;
  };
  const rows = doc => Array.from(doc.querySelectorAll('#activity [data-goal-row]'));
  const group = row => row.closest('[data-goal-group]')?.dataset.goalGroup;
  // Retire only the card whose marked issuance actually committed. Never
  // remove by task alone: a replacement may already be on screen. This is
  // independent of the optional network refresh and preserves other forms.
  const reconcileCard = (s, fresh) => {
    const list = activity.querySelector('#questions-list');
    let removed = false;
    for (const card of list?.querySelectorAll('[data-question-bead][data-question-revision]') ||
         []) {
      if (card.dataset.questionBead !== s.task || card.dataset.questionRevision !== s.revision)
        continue;
      const draft = card.querySelector('[data-inline-close-panel]');
      if (draft) {
        // This separate Close operation isn't the answered question. Keep
        // its original nodes/listeners, but retire the card and all tap links.
        card.dataset.activityCloseDraft = s.task;
        card.classList.remove('hidden');  // no longer subject to the active question filter
        card.removeAttribute('data-question-bead');
        card.removeAttribute('data-question-revision');
        card.removeAttribute('data-filter-item');
        card.dataset.closeDraftOnly = '1';
        card.replaceChildren(
            el('p', 'Question answered. Your separate close draft is unchanged.'), draft);
      } else
        card.remove();
      removed = true;
    }
    const shown = list?.querySelectorAll('[data-question-bead]').length;
    const count = fresh?.active_questions ?? shown;
    if (list && (removed || fresh)) {
      const heading = activity.querySelector('#questions .sec-head h2');
      if (heading) heading.textContent = `Needs-Me Questions & Cards (${count})`;
      if (shown === 0) {
        const empty = list.querySelector('.sec-empty') || el('div', null, 'sec-empty');
        empty.textContent =
            count === 0 ? 'No active questions.' : 'Reload Activity to see new questions.';
        if (!empty.isConnected) list.append(empty);
      }
    }
    if ((!removed && !fresh) || !Number.isInteger(count) || count < 0) return;
    const counter = document.getElementById('qm-questions-count');
    const previous = counter ? Number(counter.textContent) : NaN;
    if (counter) counter.textContent = String(count);
    document.getElementById('qm-questions-pill')?.classList.toggle('has', count > 0);
    const badge = document.getElementById('qm-sidebar-toggle-badge');
    const total = fresh?.attention_total ?? (Number(badge?.textContent) + count - previous);
    if (Number.isInteger(total) && total >= 0) {
      if (badge) {
        badge.textContent = String(total);
        badge.dataset.needsYouCount = String(total);
        badge.setAttribute(
            'aria-label', `${total} ${total === 1 ? 'item' : 'items'} needing attention`);
        badge.classList.toggle('hidden', total === 0);
      }
      const mobile = document.querySelector('[data-tab-target="inbox"] .tab-badge');
      if (mobile) mobile.textContent = String(total);
    }
    if (removed)
      activity.querySelector('[data-filter-search="questions"]')?.dispatchEvent(new Event('input'));
  };
  // A posting dialog cannot be dismissed by Close. Keep its answer outcome,
  // but don't let a racing row read restore the task or stale counts.
  document.addEventListener('qm-task-closed', ({detail: id}) => {
    if (current?.posting && current.task === id) current.taskClosed = true;
  });
  const refresh = async s => {
    if (s.taskClosed) return;
    const url = new URL(location.href);
    url.searchParams.set('activity_row', s.task);
    const fresh = await (await get(url.pathname + url.search, rowMedia, s)).json();
    if (!active(s) || s.taskClosed || fresh.task !== s.task) return;
    const {scrollX, scrollY} = window;
    reconcileCard(s, fresh);
    const next = fresh.row;
    const closed = fresh.closed === true || next?.state === 'closed';
    const matching = rows(document).filter(r => r.dataset.goalRow === s.task);
    const origin = s.marker.closest('[data-goal-row]');
    if (closed) document.dispatchEvent(new CustomEvent('qm-task-closed', {detail: s.task}));
    for (const row of matching) {
      if (!next || !fresh.groups?.includes(group(row))) {
        const parent = row.closest('[data-goal-group]');
        const draft = row.querySelector('[data-inline-close-panel]');
        if (!closed && draft) {
          // This task left the filter or page. Keep its independent editor
          // mounted, not the stale row, worker controls or answered marker.
          row.removeAttribute('data-goal-row');
          row.dataset.activityCloseDraft = s.task;
          row.replaceChildren(el('p', 'Task left this view. Your close draft is unchanged.'), draft);
          parent.before(row);
          if (row === origin) s.focus = draft.querySelector('input');
        } else row.remove();
        if (parent && !parent.querySelector('[data-goal-row]')) parent.remove();
        continue;
      }
      const summary = row.querySelector('.ga-row-summary');
      if (row === origin) s.focus = summary;
      if (closed) continue;
      const head = summary.querySelector('.taskhead');
      (head.querySelector('h4 a') || head.querySelector('h4')).textContent = next.title;
      head.querySelector('.state').textContent = next.state;
      const sub = el('p', s.task, 'sub');
      if (next.blocker) sub.append(' · ', el('strong', next.blocker));
      summary.replaceChildren(head, sub);
      if (next.milestone) summary.append(el('p', `Milestone · ${next.milestone}`, 'last'));
      if (next.marks.length) {
        const trail = el('div', null, 'trail');
        trail.setAttribute('role', 'group');
        trail.setAttribute('aria-label', `Timeline for ${next.title}`);
        for (const m of next.marks) {
          const btn = el('button', m.label, 'marker');
          btn.type = 'button';
          btn.setAttribute('aria-expanded', 'false');
          Object.assign(btn.dataset, {kind: m.kind, time: m.time, context: m.context});
          if (m.review_kind) btn.dataset.reviewKind = m.review_kind;
          if (m.revision) btn.dataset.reviewRevision = m.revision;
          trail.append(btn);
        }
        const detail = el('div', null, 'inspector');
        detail.hidden = true;
        detail.setAttribute('role', 'status');
        summary.append(trail, detail);
        window.qmGoalBindTrails(summary);
        if (next.marks.length === 1 && next.marks[0].kind === 'created')
          summary.append(el('p', 'No later activity mapped.', 'sub'));
      } else
        summary.append(el('p', 'No dated activity or mapped history available.', 'empty'));
    }
    window.scrollTo(scrollX, scrollY);
  };
  // Called only by the canonical marked-card binder after a fresh assertion.
  // Use its exact action and fields; never retry an uncertain POST.
  const send = async (s, form) => {
    if (!active(s) || s.posting) return;
    s.posting = true;
    s.restoreScroll = {x: window.scrollX, y: window.scrollY};
    dismiss.disabled = true;
    const data = new URLSearchParams(new FormData(form));
    const path = form.action;
    body.replaceChildren();
    status.textContent = 'Recording your confirmed answer…';
    try {
      const res = await fetch(path, {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        redirect: 'error',
        signal: AbortSignal.timeout?.(30000),
        headers: {Accept: resultMedia},
        body: data
      });
      if (!res.ok || res.headers.get('X-Quartermaster-Tap-Outcome') !== 'answered')
        throw Error('unconfirmed');
      // The header is emitted only on confirmed success. Optional rendering
      // or refresh failures must never turn it back into an uncommitted result.
      title.textContent = 'Answer recorded';
      status.textContent = 'Your answer was recorded.';
      // A stale answer link must not survive even if the optional reads fail.
      try {
        reconcileCard(s);
      } catch { /* the write is already confirmed */
      }
      try {
        const result = await res.json();
        if (result.outcome === 'answered') body.append(el('p', result.message));
      } catch { /* the canonical success header is sufficient */
      }
      try {
        await refresh(s);
      } catch {
        status.textContent = 'Answer recorded. Reload Activity to refresh this row.';
      }
    } catch {
      status.textContent =
          'No confirmed outcome received. Check the task before attempting another answer.';
    } finally {
      s.posting = false;
      dismiss.disabled = false;
      dismiss.focus({preventScroll: true});
    }
  };
  const mount = (s, view, path) => {
    if (view.task !== s.task || view.revision !== s.revision || typeof view.text !== 'string' ||
        !Array.isArray(view.options) || !Number.isInteger(view.max_chars) ||
        location.protocol !== 'https:' || !window.isSecureContext || !window.PublicKeyCredential ||
        !navigator.credentials || !window.qmBindMarkedConfirmation)
      throw Error('unavailable');
    // A transient representation of the canonical marked free-text form. Its
    // existing binder handles the target/choice/text assertion and hidden fields.
    const form = el('form');
    form.method = 'post';
    form.action = path;
    Object.assign(form.dataset, {
      passkeyCard: '',
      webauthnApproval: 'tap',
      webauthnChoice: 'text',
      webauthnToken: path.slice(5)
    });
    const choices = el('fieldset');
    choices.append(el('legend', 'Choose your answer'));
    const text = el('textarea');
    text.rows = 2;
    text.name = 'text';
    text.maxLength = view.max_chars;
    text.id = 'ga-decision-note';
    const noteLabel = el('label', 'Your answer or optional note');
    noteLabel.htmlFor = text.id;
    form.append(noteLabel, text);
    let selected;
    const buttons = [];
    const addChoice = (value, label) => {
      const pick = el('input');
      pick.type = 'radio';
      pick.name = 'ga-review-choice';
      const item = el('label');
      item.append(pick, document.createTextNode(label));
      choices.append(item);
      const btn = el('button', `Confirm: ${label}`);
      btn.type = 'submit';
      btn.name = 'choice';
      btn.value = value;
      btn.hidden = true;
      buttons.push(btn);
      form.append(btn);
      pick.addEventListener('change', () => {
        selected = btn;
        text.required = value === 'text';
        for (const b of buttons) b.hidden = b !== btn;
      });
    };
    addChoice('text', 'Send free-text answer');
    for (const o of view.options) addChoice(String(o.number), `Answer ${o.number}. ${o.label}`);
    form.addEventListener('submit', e => {
      if (!active(s) || !selected || e.submitter !== selected || choices.disabled) {
        e.preventDefault();
        e.stopImmediatePropagation();
      }
    }, true);
    const bound = window.qmBindMarkedConfirmation(form, status, {
      signal: s.abort.signal,
      setBusy: busy => {
        choices.disabled = busy;
      },
      refuse: () => {
        body.replaceChildren(el('pre', view.text));
        status.textContent = 'Read only. This exact choice could not be confirmed.';
        dismiss.focus({preventScroll: true});
      },
      submit: f => send(s, f),
    });
    if (!bound) throw Error('unavailable');
    body.replaceChildren(el('pre', view.text), choices, form);
    status.textContent = 'A fresh passkey confirmation is required for the selected answer.';
  };
  const resolve = async s => {
    const snapshot = await (await get('/desk.json', 'application/json', s)).json();
    if (!active(s)) return;
    if (s.kind === 'plan') {
      const path = `/desk/plan/${s.revision}`;
      const plan = snapshot.plans?.find(
          p => p.bead === s.task && p.digest === s.revision && p.approve_path === path);
      if (!plan || !/^[a-f0-9]{64}$/.test(s.revision)) throw Error('unavailable');
      const link = el('a', 'Review this checked plan', 'btn');
      link.href = path;
      body.replaceChildren(el('p', plan.why || 'This plan has its own confirmation page.'), link);
      status.textContent = 'No plan is approved by opening this panel.';
      return;
    }
    const matches = snapshot.questions?.filter(
        q => q.bead === s.task && q.review_revision === s.revision && q.tappable && !q.parked &&
            q.kind !== 'run');
    const path = matches?.length === 1 ? matches[0].free_text?.path : '';
    if (!/^\/tap\/[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(path || '')) throw Error('unavailable');
    const view = await (await get(path, formMedia, s)).json();
    if (active(s)) mount(s, view, path);
  };
  const open = marker => {
    if (current || !marker.isConnected) return;
    const s = {
      marker,
      focus: marker,
      task: marker.closest('[data-goal-row]').dataset.goalRow,
      kind: marker.dataset.reviewKind,
      revision: marker.dataset.reviewRevision,
      abort: new AbortController(),
      posting: false
    };
    current = s;
    marker.classList.add('ga-decision-anchor');
    marker.setAttribute('aria-expanded', 'true');
    title.textContent = marker.textContent;
    subject.textContent = `${s.task} · ${marker.dataset.time}`;
    body.replaceChildren(el('p', marker.dataset.context));
    const canAttest = location.protocol === 'https:' && window.isSecureContext &&
        window.PublicKeyCredential && navigator.credentials;
    const canResolve = (s.kind === 'plan' && /^[a-f0-9]{64}$/.test(s.revision || '')) ||
        (s.kind === 'marked-question' && canAttest && /^pk1-[a-f0-9]{64}$/.test(s.revision || ''));
    status.textContent =
        'Read only. This marker has no independently verifiable issuance. It cannot submit an answer.';
    if (s.kind === 'marked-question' && !canAttest)
      status.textContent =
          'Read only. Confirming this issuance requires HTTPS and a passkey-capable browser.';
    if (s.kind === 'run')
      status.textContent = 'Read only. RUN instructions are never executed from a marker.';
    if (canResolve) status.textContent = 'Checking the exact decision…';
    dialog.showModal();
    dismiss.focus({preventScroll: true});
    if (canResolve)
      resolve(s).catch(() => {
        if (active(s)) {
          status.textContent =
              'Read only. This exact decision is no longer available to confirm here.';
        }
      });
  };
  const markerAt = target => target.closest?.('.trail button[data-kind="decision"]');
  let hold, timer, suppressClick = false;
  const cancelHold = () => {
    clearTimeout(timer);
    hold = null;
  };
  document.addEventListener('pointerdown', e => {
    cancelHold();
    suppressClick = false;
    const m = markerAt(e.target);
    if (!m || current || e.button !== 0 || !e.isPrimary) return;
    hold = {id: e.pointerId, x: e.clientX, y: e.clientY};
    timer = setTimeout(() => {
      if (hold && m.isConnected) {
        suppressClick = true;
        open(m);
      }
    }, 550);
  }, true);
  const cancelGesture = () => {
    if (hold) suppressClick = true;
    cancelHold();
  };
  document.addEventListener('pointermove', e => {
    if (hold && hold.id === e.pointerId && Math.hypot(e.clientX - hold.x, e.clientY - hold.y) > 8)
      cancelGesture();
  }, true);
  document.addEventListener('pointerup', cancelHold, true);
  for (const event of ['pointercancel', 'lostpointercapture', 'scroll'])
    document.addEventListener(event, cancelGesture, true);
  document.addEventListener('keydown', e => {
    if (e.key === 'Enter' || e.key === ' ') suppressClick = false;
  }, true);
  document.addEventListener('contextmenu', e => {
    if (markerAt(e.target) && (hold || suppressClick)) e.preventDefault();
  });
  document.addEventListener('click', e => {
    if (suppressClick) {
      suppressClick = false;
      e.preventDefault();
      e.stopImmediatePropagation();
      return;
    }
    const m = markerAt(e.target);
    if (m) {
      e.preventDefault();
      open(m);
    }
  }, true);
})();
