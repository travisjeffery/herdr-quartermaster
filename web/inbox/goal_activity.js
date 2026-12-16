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
