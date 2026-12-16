(() => {
  const activity = document.getElementById('activity');
  if (!activity) return;
  // Fragments never reach Go. Only translate known navigation aliases, not
  // credentials, signed decision paths, arbitrary fragments, or composer input.
  const legacy = new Map(Object.entries({inbox:'attention', 'needs-you':'attention', fleet:'fleet', prompts:'prompts', questions:'questions', parked:'parked', plans:'plans', proposals:'proposals', ready:'ready', delegations:'delegations', 'in-progress':'in-progress', 'stale-triage':'stale-triage', 'delegations-pending':'delegations'}));
  const route = () => {
    const url = new URL(location.href);
    if (url.searchParams.has('ask')) return;
    const hash = url.hash.slice(1);
    const scope = legacy.get(hash) || (hash.startsWith('run-') ? 'questions' : undefined);
    const exact = hash.startsWith('run-') || hash === 'parked' || hash === 'delegations-pending';
    if (scope && (activity.dataset.scope !== scope || !exact)) {
      // Legacy section fragments leave search. In particular, keeping the
      // find flag on an exact #parked or #run- link would redirect forever.
      if (activity.dataset.scope === 'find') {
        for (const key of ['find', 'q', 'attention', 'goal', 'state']) url.searchParams.delete(key);
      }
      url.searchParams.set('scope', scope);
      url.searchParams.delete('page');
      if (!exact) url.hash = 'activity';
      location.replace(url.href);
    } else if (hash.startsWith('run-')) {
      const target = document.getElementById(hash);
      const ancestor = target?.closest('details');
      if (ancestor) ancestor.open = true;
      target?.scrollIntoView({block:'center'});
    } else if (hash === 'parked' || activity.dataset.scope === 'parked') {
      const parked = document.getElementById('parked');
      if (parked) parked.open = true;
    }
  };
  route();
  window.addEventListener('hashchange', route);
  // The ordinary task rows are a paged snapshot, not part of the live
  // Questions/Parked and Stale lists. Retire every matching presentation in
  // place even if the subsequent metadata read fails. Keep the detail link.
  document.addEventListener('qm-task-closed', ({detail: id}) => {
    if (!id) return;
    // Desk clears the active list when the last question closes. Keep
    // independent editors from answered questions in the same section.
    const list = activity.querySelector('#questions-list');
    if (list && !Array.from(list.querySelectorAll('[data-question-bead]')).some(
        card => card.dataset.questionBead !== id)) {
      const focused = document.activeElement;
      for (const card of list.querySelectorAll('[data-activity-close-draft]')) {
        list.before(card);
        if (card.contains(focused)) focused.focus({preventScroll: true});
      }
    }
    for (const row of activity.querySelectorAll('[data-goal-row]')) {
      if (row.dataset.goalRow !== id) continue;
      // A decision may have opened while Close was in flight. Request
      // dismissal through the dialog's normal cancel handler, and only
      // when this row owns its anchor.
      if (row.querySelector('.ga-decision-anchor')) {
        document.getElementById('ga-decision-panel')?.dispatchEvent(new Event('cancel', {cancelable: true}));
      }
      const summary = row.querySelector('.ga-row-summary');
      const head = summary.querySelector('.taskhead');
      head.querySelector('.row-close-btn')?.remove();
      head.querySelector('.state').textContent = 'closed';
      const sub = summary.querySelector('.sub');
      sub.textContent = id;
      summary.replaceChildren(head, sub);
      row.replaceChildren(summary);
    }
    // Search shows one hit per task. Its embedded cards were issued for the
    // open task, so retire them with Close; keep the title and detail link.
    for (const hit of activity.querySelectorAll('[data-find-task]')) {
      if (hit.dataset.findTask !== id) continue;
      const head = hit.querySelector('.taskhead');
      head.querySelector('.row-close-btn')?.remove();
      const state = head.querySelector('.state');
      if (state) state.textContent = 'closed';
      for (const card of hit.querySelectorAll('.ga-find-card')) card.remove();
      if (document.activeElement === document.body) head.querySelector('h3 a')?.focus();
    }
    for (const group of activity.querySelectorAll('[data-goal-group]')) {
      if (group.dataset.goalGroup !== id) continue;
      const label = group.querySelector('.grouphead .sub');
      if (label) label.textContent = 'Parent · closed';
    }
    // Match only a card's own badge, never a related task in its text.
    for (const badge of activity.querySelectorAll(
        ':is(#prompts, #plans, #ready) > article > .card-meta > .bead[data-task-link]')) {
      if (badge.dataset.taskLink !== id) continue;
      const section = badge.closest('section');
      badge.closest('article').remove();
      const count = section.querySelectorAll(':scope > article').length;
      if (!count) section.hidden = true;
      const heading = section.querySelector('.sec-head h2');
      heading.textContent = heading.textContent.replace(/\(\d+\)$/, `(${count})`);
      const counter = document.getElementById(`qm-${section.id}-count`);
      if (counter) counter.textContent = String(count);
      document.getElementById(`qm-${section.id}-pill`)?.classList.toggle('has', count > 0);
    }
  });

  let trailSeq = 0;
  const bindTrails = root => {
  for (const trail of root.querySelectorAll('.trail')) {
    if (trail.dataset.goalTrailBound) continue;
    trail.dataset.goalTrailBound = '1';
    const i = trailSeq++;
    const marks = Array.from(trail.querySelectorAll('.marker'));
    const detail = trail.nextElementSibling;
    detail.id = `goal-context-${i}`;
    let selected = null;
    const clear = () => {
      selected?.setAttribute('aria-expanded', 'false');
      selected = null;
      detail.replaceChildren();
      detail.hidden = true;
    };
    for (const mark of marks) {
      if (mark.dataset.kind === 'decision' && document.getElementById('ga-decision-panel')) {
        mark.setAttribute('aria-haspopup', 'dialog');
        mark.setAttribute('aria-controls', 'ga-decision-panel');
        continue;
      }
      mark.setAttribute('aria-controls', detail.id);
      mark.addEventListener('click', () => {
        const close = selected === mark;
        clear();
        if (close) return;
        selected = mark;
        mark.setAttribute('aria-expanded', 'true');
        const label = document.createElement('strong');
        label.textContent = `${mark.textContent} · ${mark.dataset.time}`;
        detail.hidden = false;
        detail.append(label, document.createTextNode(mark.dataset.context));
      });
    }
    if (marks.length <= 5) continue;
    const middle = marks.slice(2, -2);
    const more = document.createElement('button');
    more.type = 'button';
    middle[0].before(more);
    middle.forEach((mark, n) => { mark.id = `goal-middle-${i}-${n}`; });
    more.setAttribute('aria-controls', middle.map(mark => mark.id).join(' '));
    const expand = open => {
      if (!open && middle.includes(selected)) clear();
      for (const mark of middle) mark.hidden = !open;
      more.textContent = open ? 'Show less' : `+${middle.length}`;
      more.setAttribute('aria-label', open ? 'Collapse timeline' : `Show ${middle.length} more events`);
      more.setAttribute('aria-expanded', String(open));
    };
    expand(false);
    more.addEventListener('click', () => expand(more.getAttribute('aria-expanded') === 'false'));
  }
  };
  window.qmGoalBindTrails = bindTrails;
  bindTrails(activity);
})();
