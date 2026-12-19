(() => {
  'use strict';

  const CSRF_HEADER = 'X-Quartermaster-Desk';
  const CSRF_VALUE = '1';
  const DEFAULT_LEASE_OPTIONS = Object.freeze(['1h', '4h', '8h']);

  const firstText = (...vals) => {
    for (const v of vals) {
      if (typeof v === 'string') {
        const trimmed = v.trim();
        if (trimmed) return trimmed;
      }
    }
    return '';
  };

  const toIntOrNull = (val) => {
    if (typeof val === 'number' && Number.isInteger(val)) return val;
    if (typeof val === 'string' && /^-?\d+$/.test(val.trim())) {
      const parsed = Number.parseInt(val.trim(), 10);
      return Number.isInteger(parsed) ? parsed : null;
    }
    return null;
  };

  const el = (doc, tag, className, text) => {
    const node = doc.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  };

  const clearChildren = (node) => {
    while (node?.firstChild) {
      node.removeChild(node.firstChild);
    }
  };

  const findDescendantsByAttr = (root, attr, out = []) => {
    if (!root?.childNodes) return out;
    for (const child of root.childNodes) {
      if (typeof child?.getAttribute === 'function' && child.getAttribute(attr) !== null) {
        out.push(child);
      }
      findDescendantsByAttr(child, attr, out);
    }
    return out;
  };

  const parseJSONMaybe = (raw) => {
    if (!raw) return null;
    if (typeof raw === 'object') return raw;
    if (typeof raw !== 'string') return null;
    try {
      const parsed = JSON.parse(raw);
      return parsed && typeof parsed === 'object' ? parsed : null;
    } catch {
      return null;
    }
  };

  const parseAutonomyCatalog = (raw) => {
    const src = parseJSONMaybe(raw);
    if (!src) return null;
    const rawLevels = Array.isArray(src.levels) ? src.levels : [];
    const levels = [];
    for (const item of rawLevels) {
      if (!item || typeof item !== 'object') continue;
      const lvl = toIntOrNull(item.level);
      if (lvl === null || lvl < 0 || lvl > 9) continue;
      levels.push({
        level: lvl,
        impact_class: firstText(item.impact_class) || `C${lvl}`,
        title: firstText(item.title) || `Level ${lvl}`,
        summary: firstText(item.summary),
        lease_required: Boolean(item.lease_required || lvl >= 8),
        default_lease: firstText(item.default_lease),
      });
    }
    levels.sort((a, b) => a.level - b.level);

    const leaseOptions =
      Array.isArray(src.lease_options) && src.lease_options.length > 0
        ? src.lease_options.map((s) => firstText(s)).filter(Boolean)
        : DEFAULT_LEASE_OPTIONS.slice();

    const defaultLeases = Object.create(null);
    if (src.default_leases && typeof src.default_leases === 'object') {
      for (const [k, v] of Object.entries(src.default_leases)) {
        const clean = firstText(v);
        if (clean) defaultLeases[String(k)] = clean;
      }
    }
    for (const spec of levels) {
      if (spec.default_lease && !defaultLeases[String(spec.level)]) {
        defaultLeases[String(spec.level)] = spec.default_lease;
      }
    }

    const globalLevel = toIntOrNull(src.global_level);
    const globalRaw = toIntOrNull(src.global_raw_level);
    const maxStanding = toIntOrNull(src.max_standing);
    const configMax = toIntOrNull(src.config_max);

    return {
      global_level: globalLevel !== null ? globalLevel : 0,
      global_raw_level: globalRaw !== null ? globalRaw : globalLevel !== null ? globalLevel : 0,
      global_capped_by: firstText(src.global_capped_by),
      max_standing: maxStanding !== null ? maxStanding : 7,
      config_max: configMax !== null ? configMax : 7,
      stopped: Boolean(src.stopped),
      self_host: Boolean(src.self_host),
      lease_options: leaseOptions,
      default_leases: defaultLeases,
      levels,
    };
  };

  const parseTaskAutonomy = (raw) => {
    const src = parseJSONMaybe(raw);
    if (!src) return null;
    const eff = toIntOrNull(src.effective_level);
    const own = toIntOrNull(src.own_level);
    const globalLvl = toIntOrNull(src.global_level);
    const blockedClass = toIntOrNull(src.blocked_class);
    const unblockLevel = toIntOrNull(src.unblock_level);
    const resumeClass = toIntOrNull(src.resume_class);
    const mergeClass = toIntOrNull(src.merge_class);
    const leaseLevel = toIntOrNull(src.lease_level);
    const prNum = toIntOrNull(src.pr_number);
    const rolloutClass = toIntOrNull(src.rollout_class);
    const leaseActive = Boolean(src.lease_active);
    const leaseRemaining = firstText(src.lease_remaining);
    const effVal = eff !== null ? eff : 0;

    return {
      effective_level: effVal,
      own_level: own,
      has_override: Boolean(src.has_override || own !== null),
      global_level: globalLvl !== null ? globalLvl : effVal,
      capped_by: firstText(src.capped_by),
      mark:
        firstText(src.mark) ||
        (leaseActive && leaseRemaining ? `L${effVal} · ${leaseRemaining}` : `L${effVal}`),
      lease_active: leaseActive,
      lease_level: leaseLevel !== null ? leaseLevel : 0,
      lease_until: firstText(src.lease_until),
      lease_remaining: leaseRemaining,
      lease_scope: firstText(src.lease_scope),
      stopped: Boolean(src.stopped),
      breaker_reason: firstText(src.breaker_reason),
      blocked_class: blockedClass,
      blocked_reason: firstText(src.blocked_reason),
      blocked_summary: firstText(src.blocked_summary),
      merge_class: mergeClass !== null && mergeClass > 0 ? mergeClass : 0,
      unblock_level: unblockLevel,
      can_resume_wait: Boolean(src.can_resume_wait),
      resume_class: resumeClass,
      repo: firstText(src.repo),
      status: firstText(src.status),
      stage: firstText(src.stage),
      pr_number: prNum !== null && prNum > 0 ? prNum : 0,
      has_pr: Boolean(src.has_pr || (prNum !== null && prNum > 0)),
      ready_to_merge: Boolean(src.ready_to_merge),
      rollout_target: firstText(src.rollout_target),
      rollout_class: rolloutClass !== null && rolloutClass > 0 ? rolloutClass : 0,
    };
  };

  const formatBadgeLabel = (taskCtx, fallbackLevel) => {
    if (taskCtx && firstText(taskCtx.mark)) return firstText(taskCtx.mark);
    if (taskCtx && Number.isInteger(taskCtx.effective_level)) {
      if (taskCtx.lease_active && firstText(taskCtx.lease_remaining)) {
        return `L${taskCtx.effective_level} · ${firstText(taskCtx.lease_remaining)}`;
      }
      return `L${taskCtx.effective_level}`;
    }
    return firstText(fallbackLevel);
  };

  const badgeClassName = (taskCtx) => {
    const parts = ['tag', 'autonomy-badge-btn'];
    if (!taskCtx) return parts.join(' ');
    if (taskCtx.lease_active) {
      parts.push('warn');
    } else if (taskCtx.breaker_reason || taskCtx.stopped) {
      parts.push('crit');
    } else if (
      Number.isInteger(taskCtx.unblock_level) &&
      taskCtx.unblock_level > taskCtx.effective_level
    ) {
      parts.push('high');
    } else if (taskCtx.has_override) {
      parts.push('med');
    }
    return parts.join(' ');
  };

  const defaultLeaseForLevel = (level, catalog) => {
    if (!Number.isInteger(level) || level < 8) return '';
    const configured = catalog?.default_leases?.[String(level)];
    if (firstText(configured)) return firstText(configured);
    return level === 9 ? '1h' : '4h';
  };

  const simulateEffectiveLevel = (level, catalog) => {
    if (!Number.isInteger(level) || level < 0) return 0;
    const stopped = Boolean(catalog?.stopped);
    const configMax =
      Number.isInteger(catalog?.config_max) ? catalog.config_max : 7;
    let limit = level >= 8 ? level : configMax;
    if (stopped && limit > 2) {
      limit = 2;
    }
    return Math.min(level, limit);
  };

  // Client-side mirror of the server-side resume_coordinator safety rule:
  // shown ONLY when raising autonomy clears an above_level structured wait
  // (never RUN:, CRITICAL, layer2_dialog, above_max_class, or unstructured).
  const canShowResumeCheckbox = (taskCtx, selectedLevel, isReset, catalog) => {
    if (isReset || !taskCtx || !Number.isInteger(selectedLevel) || selectedLevel < 0 || selectedLevel > 9) {
      return false;
    }
    if (!taskCtx.can_resume_wait || taskCtx.blocked_reason !== 'above_level') {
      return false;
    }
    if (!Number.isInteger(taskCtx.resume_class) || taskCtx.resume_class < 0) {
      return false;
    }
    const effective = simulateEffectiveLevel(selectedLevel, catalog);
    return effective >= taskCtx.resume_class;
  };

  const describeNonBypassWait = (reason) => {
    switch (reason) {
      case 'run_command':
        return 'RUN: command';
      case 'critical':
        return 'CRITICAL card';
      case 'layer2_dialog':
        return 'Layer 2 dialog';
      case 'not_structured':
      case 'no_recommendation':
      case 'no_class':
        return 'unstructured needs_me card';
      default:
        return '';
    }
  };

  const buildTaskBanner = (taskCtx, catalog) => {
    if (!taskCtx) return null;
    if (taskCtx.stopped || catalog?.stopped) {
      return {
        tone: 'crit',
        text: 'Autonomy is globally off (capped at L2). Changes save to this task but remain capped until autonomy is turned back on.',
      };
    }
    if (taskCtx.breaker_reason) {
      return {
        tone: 'crit',
        text: `Circuit breaker active (${taskCtx.breaker_reason}). Saving an explicit level as operator lifts this task's breaker.`,
      };
    }
    if (taskCtx.blocked_reason === 'above_level' && Number.isInteger(taskCtx.blocked_class)) {
      const minLvl = Number.isInteger(taskCtx.unblock_level)
        ? taskCtx.unblock_level
        : taskCtx.blocked_class;
      return {
        tone: 'high',
        text: `Blocked at C${taskCtx.blocked_class} (above current L${taskCtx.effective_level}). Minimum level to unblock this task: L${minLvl}.`,
      };
    }
    if (taskCtx.blocked_reason === 'above_max_class' && Number.isInteger(taskCtx.blocked_class)) {
      return {
        tone: 'high',
        text: `Pending C${taskCtx.blocked_class} decision exceeds standing max (L${catalog?.max_standing ?? 7}). Confirm via card or use a time-boxed L${taskCtx.blocked_class} lease; never auto-answered.`,
      };
    }
    const nonBypass = describeNonBypassWait(taskCtx.blocked_reason);
    if (nonBypass) {
      return {
        tone: 'warn',
        text: `Waiting on ${nonBypass} — changing autonomy will NOT execute, bypass, or auto-answer this wait.`,
      };
    }
    if (taskCtx.blocked_reason === 'plan_above_level' && Number.isInteger(taskCtx.blocked_class)) {
      const label = taskCtx.blocked_summary || 'Pending checked plan';
      return {
        tone: 'high',
        text: `${label} requires C${taskCtx.blocked_class} (above current L${taskCtx.effective_level}). Minimum level to cover: L${taskCtx.blocked_class}.`,
      };
    }
    if (taskCtx.rollout_target && taskCtx.rollout_class > 0) {
      if (taskCtx.rollout_class > taskCtx.effective_level) {
        return {
          tone: 'high',
          text: `Rollout target ${taskCtx.rollout_target} requires C${taskCtx.rollout_class} (above current L${taskCtx.effective_level}).`,
        };
      }
      return {
        tone: 'ok',
        text: `Rollout target ${taskCtx.rollout_target} (C${taskCtx.rollout_class}) is covered by L${taskCtx.effective_level}.`,
      };
    }
    if (taskCtx.has_pr && taskCtx.merge_class > 0) {
      const prLabel = taskCtx.pr_number > 0 ? `PR #${taskCtx.pr_number}` : 'this PR';
      if (taskCtx.merge_class > taskCtx.effective_level) {
        return {
          tone: 'high',
          text: `Merging ${prLabel} requires C${taskCtx.merge_class} (above current L${taskCtx.effective_level}). Raising to L${taskCtx.merge_class} enables merge once approved and green.`,
        };
      }
      return {
        tone: 'ok',
        text: `Merging ${prLabel} (C${taskCtx.merge_class}) is covered by current L${taskCtx.effective_level}.`,
      };
    }
    return null;
  };

  const explainLevelForTask = (levelSpec, taskCtx, catalog) => {
    if (!levelSpec || !taskCtx) return '';
    const n = levelSpec.level;
    const eff = simulateEffectiveLevel(n, catalog);
    const configMax = Number.isInteger(catalog?.config_max) ? catalog.config_max : 7;

    if ((taskCtx.stopped || catalog?.stopped) && n > 2) {
      return 'Saved on this task, but remains capped at L2 while autonomy is globally off.';
    }
    if (n < 8 && n > configMax) {
      return `Standing levels above [autonomy] max (${configMax}) remain capped at L${configMax}; use an L8/L9 lease if higher reach is needed.`;
    }
    const nonBypass = describeNonBypassWait(taskCtx.blocked_reason);
    if (nonBypass) {
      return `Applies to subsequent steps only — does NOT bypass or auto-answer this ${nonBypass}.`;
    }
    if (taskCtx.blocked_reason === 'above_level' && Number.isInteger(taskCtx.blocked_class)) {
      const cls = taskCtx.blocked_class;
      if (eff < cls) {
        return `Still below this task's blocked C${cls} wait — stays waiting on human.`;
      }
      if (n === cls) {
        return `Minimum level that covers this task's C${cls} wait.`;
      }
      return `Covers this task's C${cls} wait and authorizes actions up to C${eff}.`;
    }
    if (taskCtx.blocked_reason === 'above_max_class' && Number.isInteger(taskCtx.blocked_class)) {
      const cls = taskCtx.blocked_class;
      if (eff < cls) {
        return `Below C${cls}; still requires human confirmation.`;
      }
      return `Time-boxed lease covering C${cls} steps on this task (existing card still needs explicit confirmation).`;
    }
    if (taskCtx.blocked_reason === 'plan_above_level' && Number.isInteger(taskCtx.blocked_class)) {
      const cls = taskCtx.blocked_class;
      if (eff < cls) {
        return `Still below pending plan class C${cls} — plan approval stays gated on human.`;
      }
      if (n === cls) {
        return `Minimum level matching pending plan class C${cls}.`;
      }
      return `Covers pending plan class C${cls} and actions up to C${eff}.`;
    }
    if (taskCtx.rollout_target && taskCtx.rollout_class > 0) {
      if (eff < taskCtx.rollout_class) {
        return `Gates rollout target ${taskCtx.rollout_target} (requires C${taskCtx.rollout_class}) on human.`;
      }
      if (n === taskCtx.rollout_class) {
        return `Minimum level covering rollout target ${taskCtx.rollout_target} (C${taskCtx.rollout_class}) once gate plan passes.`;
      }
      return `Covers rollout target ${taskCtx.rollout_target} (C${taskCtx.rollout_class}) and actions up to C${eff}.`;
    }
    if (taskCtx.has_pr && taskCtx.merge_class > 0) {
      const prLabel = taskCtx.pr_number > 0 ? `PR #${taskCtx.pr_number}` : 'this PR';
      if (eff < 2) {
        return `Gates pushes and updates on ${prLabel} (requires L2) and blocks merge (C${taskCtx.merge_class}).`;
      }
      if (eff < taskCtx.merge_class) {
        return `Allows pushing and updating ${prLabel}, but gates merge (C${taskCtx.merge_class}) on human.`;
      }
      if (n === taskCtx.merge_class) {
        return `Minimum level to merge ${prLabel} (C${taskCtx.merge_class}) once approved and green.`;
      }
      return `Covers merging ${prLabel} (C${taskCtx.merge_class}) plus actions up to C${eff}.`;
    }
    if (n === taskCtx.effective_level) {
      if (taskCtx.lease_active && taskCtx.lease_remaining) {
        return `Current effective level for this task (lease ${taskCtx.lease_remaining}).`;
      }
      return taskCtx.has_override
        ? 'Current task-specific effective level.'
        : `Current effective level (inherited from global L${taskCtx.global_level}).`;
    }
    if (n < taskCtx.effective_level) {
      return `Lowers this task from L${taskCtx.effective_level} to L${eff} (gates C${eff + 1}+ steps on human).`;
    }
    return `Raises this task from L${taskCtx.effective_level} to L${eff} for its remaining work.`;
  };

  const buildAutonomyRequestPayload = (opts) => {
    const action = opts.action === 'reset' ? 'reset' : 'set';
    const body = {
      task: firstText(opts.bead),
      bead: firstText(opts.bead),
      action,
    };
    if (action === 'set') {
      body.level = opts.level;
      if (opts.level >= 8 && firstText(opts.leaseDuration)) {
        body.lease_duration = firstText(opts.leaseDuration);
      }
      if (opts.resumeCoordinator) {
        body.resume_coordinator = true;
      }
    }
    if (firstText(opts.challengeId) && opts.assertion) {
      body.webauthn_challenge_id = firstText(opts.challengeId);
      body.webauthn_assertion = opts.assertion;
    }
    return body;
  };

  const b64urlToBytes = (str) => {
    const clean = String(str || '').replace(/-/g, '+').replace(/_/g, '/');
    const pad = clean.length % 4 === 0 ? '' : '='.repeat(4 - (clean.length % 4));
    const bin = atob(clean + pad);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i += 1) {
      out[i] = bin.charCodeAt(i);
    }
    return out;
  };

  const bytesToB64url = (buf) => {
    const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
    let bin = '';
    for (let i = 0; i < bytes.length; i += 1) {
      bin += String.fromCharCode(bytes[i]);
    }
    return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  };

  const prepareRequestOptions = (opts) => {
    const pk = {
      challenge: b64urlToBytes(opts.challenge),
      rpId: opts.rpId,
      timeout: opts.timeout || 120000,
      userVerification: opts.userVerification || 'preferred',
    };
    if (Array.isArray(opts.allowCredentials) && opts.allowCredentials.length > 0) {
      pk.allowCredentials = opts.allowCredentials.map((c) => ({
        type: c.type || 'public-key',
        id: b64urlToBytes(c.id),
      }));
    }
    return pk;
  };

  const serializeAssertion = (cred) => {
    const resp = cred.response;
    const out = {
      id: cred.id,
      rawId: bytesToB64url(cred.rawId),
      type: cred.type,
      response: {
        authenticatorData: bytesToB64url(resp.authenticatorData),
        clientDataJSON: bytesToB64url(resp.clientDataJSON),
        signature: bytesToB64url(resp.signature),
      },
    };
    if (resp.userHandle && resp.userHandle.byteLength > 0) {
      out.response.userHandle = bytesToB64url(resp.userHandle);
    }
    return out;
  };

  const formatClockTime = (iso) => {
    if (!iso) return '';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return '';
    return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  };

  const createAutonomyMenuController = (opts = {}) => {
    const doc = opts.document || globalThis.document;
    const win = opts.window || globalThis.window;
    const fetchFn = opts.fetch || (typeof fetch === 'function' ? fetch.bind(globalThis) : null);
    const onApplied = typeof opts.onApplied === 'function' ? opts.onApplied : () => {};
    const onUnauthorized = typeof opts.onUnauthorized === 'function' ? opts.onUnauthorized : () => {};
    const onNotice = typeof opts.onNotice === 'function' ? opts.onNotice : () => {};

    let catalog = null;
    const tasksByTask = Object.create(null);
    let openState = null;

    // Single persistent popover host mounted on document.body so SSE / /desk.json
    // list re-renders never destroy it or drop active focus/selections.
    const popover = el(doc, 'div', 'autonomy-popover hidden');
    popover.id = 'qm-autonomy-popover';
    popover.setAttribute('role', 'dialog');
    popover.setAttribute('aria-modal', 'false');
    popover.setAttribute('aria-labelledby', 'qm-autonomy-popover-title');

    const headEl = el(doc, 'div', 'autonomy-pop-head');
    const headLeft = el(doc, 'div', 'autonomy-pop-head-left');
    const titleEl = el(doc, 'h3', 'autonomy-pop-title', 'Task Autonomy');
    titleEl.id = 'qm-autonomy-popover-title';
    const subMetaEl = el(doc, 'div', 'autonomy-pop-meta');
    headLeft.appendChild(titleEl);
    headLeft.appendChild(subMetaEl);
    const closeBtn = el(doc, 'button', 'btn btn-xs autonomy-pop-close', '×');
    closeBtn.type = 'button';
    closeBtn.setAttribute('aria-label', 'Close autonomy menu');
    headEl.appendChild(headLeft);
    headEl.appendChild(closeBtn);
    popover.appendChild(headEl);

    const bannerEl = el(doc, 'div', 'autonomy-pop-banner hidden');
    popover.appendChild(bannerEl);

    const listEl = el(doc, 'div', 'autonomy-level-list');
    listEl.setAttribute('role', 'radiogroup');
    listEl.setAttribute('aria-label', 'Select task autonomy level');
    popover.appendChild(listEl);

    const leaseBox = el(doc, 'div', 'autonomy-lease-box hidden');
    const leaseLabelRow = el(doc, 'div', 'autonomy-lease-head');
    leaseLabelRow.appendChild(el(doc, 'span', 'autonomy-lease-title', 'Time-boxed lease duration'));
    const leaseButtonsWrap = el(doc, 'div', 'autonomy-lease-pills');
    leaseButtonsWrap.setAttribute('role', 'group');
    leaseButtonsWrap.setAttribute('aria-label', 'Lease duration');
    leaseLabelRow.appendChild(leaseButtonsWrap);
    leaseBox.appendChild(leaseLabelRow);
    const leaseNoticeEl = el(doc, 'div', 'autonomy-lease-notice');
    leaseBox.appendChild(leaseNoticeEl);
    popover.appendChild(leaseBox);

    const resumeWrap = el(doc, 'label', 'autonomy-resume-row hidden');
    const resumeCheckbox = el(doc, 'input', 'autonomy-resume-cb');
    resumeCheckbox.type = 'checkbox';
    resumeCheckbox.id = 'qm-autonomy-resume-cb';
    const resumeTextEl = el(doc, 'span', 'autonomy-resume-text', 'Resume / notify coordinator');
    resumeWrap.appendChild(resumeCheckbox);
    resumeWrap.appendChild(resumeTextEl);
    popover.appendChild(resumeWrap);

    const statusEl = el(doc, 'div', 'autonomy-pop-status hidden');
    statusEl.setAttribute('role', 'status');
    statusEl.setAttribute('aria-live', 'polite');
    popover.appendChild(statusEl);

    const footerEl = el(doc, 'div', 'autonomy-pop-footer');
    const resetBtn = el(doc, 'button', 'btn btn-sm autonomy-reset-btn hidden', 'Reset to default');
    resetBtn.type = 'button';
    const footerRight = el(doc, 'div', 'autonomy-pop-footer-right');
    const cancelBtn = el(doc, 'button', 'btn btn-sm autonomy-cancel-btn', 'Cancel');
    cancelBtn.type = 'button';
    const applyBtn = el(doc, 'button', 'btn btn-sm btn-primary autonomy-apply-btn', 'Apply');
    applyBtn.type = 'button';
    footerRight.appendChild(cancelBtn);
    footerRight.appendChild(applyBtn);
    footerEl.appendChild(resetBtn);
    footerEl.appendChild(footerRight);
    popover.appendChild(footerEl);

    const levelRowsByNum = new Map();
    const leaseButtonsByLabel = new Map();
    let renderedLadderSig = '';
    let renderedLeaseSig = '';

    if (doc?.body?.appendChild) {
      doc.body.appendChild(popover);
    }

    const postJSON = async (path, payload) => {
      if (!fetchFn) {
        return { ok: false, status: 0, body: { error: 'fetch unavailable' } };
      }
      const resp = await fetchFn(path, {
        method: 'POST',
        credentials: 'same-origin',
        headers: {
          'Content-Type': 'application/json',
          Accept: 'application/json',
          [CSRF_HEADER]: CSRF_VALUE,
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

    const allBadgeButtons = () => {
      if (typeof doc.querySelectorAll === 'function') {
        try {
          const list = doc.querySelectorAll('[data-autonomy-bead]');
          if (list && list.length > 0) return Array.from(list);
        } catch {
          // Fall back to DOM walk on minimal mock documents.
        }
      }
      return findDescendantsByAttr(doc.body || doc, 'data-autonomy-bead');
    };

    const findAnchorButton = (task, section) => {
      const btns = allBadgeButtons();
      let fallback = null;
      for (const b of btns) {
        if (firstText(b.getAttribute('data-autonomy-bead')) !== task) continue;
        if (!fallback) fallback = b;
        if (!section || firstText(b.getAttribute('data-autonomy-section')) === section) {
          return b;
        }
      }
      return fallback;
    };

    const syncExpandedAttributes = () => {
      for (const btn of allBadgeButtons()) {
        const isTarget =
          Boolean(openState) &&
          firstText(btn.getAttribute('data-autonomy-bead')) === openState.bead &&
          (!openState.section ||
            firstText(btn.getAttribute('data-autonomy-section')) === openState.section);
        btn.setAttribute('aria-expanded', isTarget ? 'true' : 'false');
        btn.classList?.toggle('active', isTarget);
      }
    };

    const positionPopover = (anchorBtn) => {
      if (!anchorBtn || typeof anchorBtn.getBoundingClientRect !== 'function') return;
      const vw = Number(win?.innerWidth) || 0;
      const vh = Number(win?.innerHeight) || 0;
      if (vw > 0 && vw < 960) {
        if (popover.style) {
          popover.style.top = '';
          popover.style.left = '';
        }
        return;
      }
      const rect = anchorBtn.getBoundingClientRect();
      const popW = Math.min(420, Math.max(320, (vw || 1024) - 24));
      const popH = Math.min(540, Math.max(320, (vh || 800) - 32));
      let left = rect.left;
      if (vw > 0 && left + popW > vw - 12) {
        left = Math.max(12, vw - popW - 12);
      }
      let top = rect.bottom + 6;
      if (vh > 0 && top + popH > vh - 12) {
        top = Math.max(12, rect.top - popH - 6);
        if (top < 12) top = Math.max(12, vh - popH - 12);
      }
      if (popover.style) {
        popover.style.top = `${Math.round(top)}px`;
        popover.style.left = `${Math.round(left)}px`;
      }
    };

    const ensureLadderDOM = () => {
      const levels = catalog?.levels || [];
      const sig = levels.map((s) => `${s.level}|${s.impact_class}|${s.title}|${s.summary}`).join('\n');
      if (sig === renderedLadderSig && levelRowsByNum.size === levels.length) return;
      renderedLadderSig = sig;
      levelRowsByNum.clear();
      clearChildren(listEl);

      for (const spec of levels) {
        const row = el(doc, 'button', 'autonomy-level-opt');
        row.type = 'button';
        row.setAttribute('role', 'radio');
        row.setAttribute('data-autonomy-level', String(spec.level));
        row.setAttribute('aria-checked', 'false');

        const top = el(doc, 'div', 'autonomy-level-top');
        top.appendChild(el(doc, 'span', 'autonomy-level-code mono', `L${spec.level}`));
        top.appendChild(el(doc, 'span', 'autonomy-level-class mono', spec.impact_class));
        top.appendChild(el(doc, 'span', 'autonomy-level-title', spec.title));
        const tagsWrap = el(doc, 'span', 'autonomy-level-tags');
        top.appendChild(tagsWrap);
        row.appendChild(top);

        const summaryEl = el(doc, 'div', 'autonomy-level-summary', spec.summary);
        row.appendChild(summaryEl);

        const taskNoteEl = el(doc, 'div', 'autonomy-level-task-note');
        row.appendChild(taskNoteEl);

        row.addEventListener('click', () => {
          if (!openState || openState.submitting) return;
          selectLevel(spec.level);
        });
        row.addEventListener('keydown', (ev) => {
          if (!openState || openState.submitting) return;
          if (ev.key === 'ArrowDown' || ev.key === 'ArrowRight') {
            ev.preventDefault?.();
            const next = Math.min(9, spec.level + 1);
            selectLevel(next);
            levelRowsByNum.get(next)?.row?.focus?.();
          } else if (ev.key === 'ArrowUp' || ev.key === 'ArrowLeft') {
            ev.preventDefault?.();
            const prev = Math.max(0, spec.level - 1);
            selectLevel(prev);
            levelRowsByNum.get(prev)?.row?.focus?.();
          }
        });

        levelRowsByNum.set(spec.level, { row, tagsWrap, taskNoteEl, spec });
        listEl.appendChild(row);
      }
    };

    const ensureLeaseButtonsDOM = () => {
      const options = catalog?.lease_options || DEFAULT_LEASE_OPTIONS;
      const sig = options.join(',');
      if (sig === renderedLeaseSig && leaseButtonsByLabel.size === options.length) return;
      renderedLeaseSig = sig;
      leaseButtonsByLabel.clear();
      clearChildren(leaseButtonsWrap);

      for (const dur of options) {
        const btn = el(doc, 'button', 'filter-chip autonomy-lease-btn', dur);
        btn.type = 'button';
        btn.setAttribute('data-autonomy-lease', dur);
        btn.setAttribute('aria-pressed', 'false');
        btn.addEventListener('click', () => {
          if (!openState || openState.submitting) return;
          openState.selectedLease = dur;
          if (openState.selectedLevel >= 8) {
            openState.leaseByLevel[openState.selectedLevel] = dur;
          }
          syncPopoverState();
        });
        leaseButtonsByLabel.set(dur, btn);
        leaseButtonsWrap.appendChild(btn);
      }
    };

    const selectLevel = (lvl) => {
      if (!openState) return;
      openState.selectedLevel = lvl;
      if (lvl >= 8) {
        openState.selectedLease =
          openState.leaseByLevel[lvl] || defaultLeaseForLevel(lvl, catalog);
      }
      openState.statusMsg = '';
      openState.statusTone = '';
      syncPopoverState();
    };

    const syncPopoverState = () => {
      if (!openState) {
        popover.classList.add('hidden');
        syncExpandedAttributes();
        return;
      }
      const taskCtx = tasksByTask[openState.bead] || {
        effective_level: catalog?.global_level ?? 0,
        global_level: catalog?.global_level ?? 0,
        mark: `L${catalog?.global_level ?? 0}`,
      };
      ensureLadderDOM();
      ensureLeaseButtonsDOM();

      popover.classList.remove('hidden');
      popover.setAttribute('data-open-bead', openState.bead);
      titleEl.textContent = `Autonomy · ${openState.bead}`;

      // Update header metadata pills in place without touching interactive controls.
      clearChildren(subMetaEl);
      subMetaEl.appendChild(el(doc, 'span', 'tag med mono', `Current: ${formatBadgeLabel(taskCtx)}`));
      if (taskCtx.lease_active && taskCtx.lease_until) {
        const expText = formatClockTime(taskCtx.lease_until);
        if (expText) {
          subMetaEl.appendChild(el(doc, 'span', 'tag warn', `expires ${expText}`));
        }
      }
      const globalLvl = Number.isInteger(catalog?.global_level)
        ? catalog.global_level
        : taskCtx.global_level;
      subMetaEl.appendChild(
        el(
          doc,
          'span',
          'tag',
          taskCtx.has_override ? `Task override (global L${globalLvl})` : `Inherited (global L${globalLvl})`,
        ),
      );
      if (taskCtx.capped_by) {
        subMetaEl.appendChild(el(doc, 'span', 'tag warn', `capped: ${taskCtx.capped_by}`));
      }

      const banner = buildTaskBanner(taskCtx, catalog);
      if (banner) {
        bannerEl.className = `autonomy-pop-banner ${banner.tone}`;
        bannerEl.textContent = banner.text;
      } else {
        bannerEl.className = 'autonomy-pop-banner hidden';
        bannerEl.textContent = '';
      }

      const unblockLvl =
        Number.isInteger(taskCtx.unblock_level) && taskCtx.unblock_level > taskCtx.effective_level
          ? taskCtx.unblock_level
          : null;

      for (const [lvl, entry] of levelRowsByNum.entries()) {
        const selected = openState.selectedLevel === lvl;
        const isCurrent = taskCtx.effective_level === lvl;
        const isUnblock = unblockLvl === lvl;
        entry.row.classList.toggle('selected', selected);
        entry.row.classList.toggle('current', isCurrent);
        entry.row.classList.toggle('unblock', isUnblock);
        entry.row.setAttribute('aria-checked', selected ? 'true' : 'false');
        entry.row.disabled = openState.submitting;

        clearChildren(entry.tagsWrap);
        if (isCurrent) {
          entry.tagsWrap.appendChild(el(doc, 'span', 'tag ok', 'Current'));
        }
        if (lvl === globalLvl) {
          entry.tagsWrap.appendChild(el(doc, 'span', 'tag', 'Global'));
        }
        if (isUnblock) {
          const blkCls = Number.isInteger(taskCtx.blocked_class)
            ? taskCtx.blocked_class
            : taskCtx.rollout_class > taskCtx.effective_level
              ? taskCtx.rollout_class
              : taskCtx.merge_class;
          entry.tagsWrap.appendChild(el(doc, 'span', 'tag high', `Unblocks C${blkCls}`));
        } else if (taskCtx.has_pr && taskCtx.merge_class === lvl) {
          entry.tagsWrap.appendChild(el(doc, 'span', 'tag med', `Merge C${taskCtx.merge_class}`));
        }
        if (entry.spec.lease_required) {
          entry.tagsWrap.appendChild(el(doc, 'span', 'tag warn', 'Lease'));
        }

        entry.taskNoteEl.textContent = explainLevelForTask(entry.spec, taskCtx, catalog);
      }

      const needsLease = openState.selectedLevel >= 8;
      leaseBox.classList.toggle('hidden', !needsLease);
      if (needsLease) {
        const dur = openState.selectedLease || defaultLeaseForLevel(openState.selectedLevel, catalog);
        openState.selectedLease = dur;
        for (const [lbl, btn] of leaseButtonsByLabel.entries()) {
          const active = lbl === dur;
          btn.classList.toggle('active', active);
          btn.setAttribute('aria-pressed', active ? 'true' : 'false');
          btn.disabled = openState.submitting;
        }
        leaseNoticeEl.textContent =
          `Time-boxed lease: L${openState.selectedLevel} expires automatically after ${dur} and reverts to this task's previous level. Scoped only to ${openState.bead} (never modifies global autonomy).`;
      }

      const showResume = canShowResumeCheckbox(taskCtx, openState.selectedLevel, false, catalog);
      if (!showResume) {
        openState.resumeChecked = false;
      }
      resumeWrap.classList.toggle('hidden', !showResume);
      resumeCheckbox.checked = showResume && Boolean(openState.resumeChecked);
      resumeCheckbox.disabled = openState.submitting || !showResume;
      if (showResume) {
        resumeTextEl.textContent = `Resume / notify coordinator after raising autonomy (clears above_level C${taskCtx.resume_class} wait)`;
      }

      if (openState.statusMsg) {
        statusEl.className = openState.statusTone
          ? `autonomy-pop-status ${openState.statusTone}`
          : 'autonomy-pop-status';
        statusEl.textContent = openState.statusMsg;
      } else {
        statusEl.className = 'autonomy-pop-status hidden';
        statusEl.textContent = '';
      }

      resetBtn.classList.toggle('hidden', !taskCtx.has_override);
      resetBtn.disabled = openState.submitting;
      resetBtn.textContent = `Reset to default (L${globalLvl})`;
      closeBtn.disabled = openState.submitting;
      cancelBtn.disabled = openState.submitting;

      const sameEffectiveNoLease =
        openState.selectedLevel === taskCtx.effective_level &&
        openState.selectedLevel < 8 &&
        !taskCtx.breaker_reason &&
        taskCtx.own_level === openState.selectedLevel;
      applyBtn.disabled = openState.submitting || sameEffectiveNoLease;
      if (openState.submitting) {
        applyBtn.textContent = 'Saving…';
      } else if (needsLease) {
        applyBtn.textContent = `Apply L${openState.selectedLevel} (${openState.selectedLease})`;
      } else {
        applyBtn.textContent = `Apply L${openState.selectedLevel}`;
      }

      syncExpandedAttributes();
    };

    const closePopover = (restoreFocus) => {
      if (!openState) return;
      const prevTask = openState.bead;
      const prevSection = openState.section;
      openState = null;
      popover.classList.add('hidden');
      popover.setAttribute('data-open-bead', '');
      syncExpandedAttributes();
      if (restoreFocus) {
        const anchor = findAnchorButton(prevTask, prevSection);
        anchor?.focus?.();
      }
    };

    const openPopoverFor = (task, section, anchorBtn) => {
      const id = firstText(task);
      if (!id) return;
      if (openState && openState.submitting) return;
      if (openState && openState.bead === id && openState.section === firstText(section)) {
        closePopover(false);
        return;
      }
      const taskCtx = tasksByTask[id] || {
        effective_level: catalog?.global_level ?? 0,
        global_level: catalog?.global_level ?? 0,
      };
      const initialLevel =
        Number.isInteger(taskCtx.unblock_level) && taskCtx.unblock_level > taskCtx.effective_level
          ? taskCtx.unblock_level
          : taskCtx.effective_level;
      const leaseByLevel = {
        8: defaultLeaseForLevel(8, catalog),
        9: defaultLeaseForLevel(9, catalog),
      };
      openState = {
        bead: id,
        section: firstText(section),
        selectedLevel: initialLevel,
        selectedLease: leaseByLevel[initialLevel] || defaultLeaseForLevel(initialLevel, catalog),
        leaseByLevel,
        resumeChecked: false,
        submitting: false,
        statusMsg: '',
        statusTone: '',
      };
      syncPopoverState();
      positionPopover(anchorBtn || findAnchorButton(id, openState.section));
      levelRowsByNum.get(openState.selectedLevel)?.row?.focus?.();
    };

    const requestSelfHostAssertion = async (actionPayload) => {
      openState.statusMsg = 'Requesting target-bound passkey challenge…';
      openState.statusTone = '';
      syncPopoverState();

      const optRes = await postJSON('/desk/autonomy/assertion/options', actionPayload);
      if (optRes.status === 401) {
        onUnauthorized();
        throw new Error('Passkey session locked (401) — reload to unlock.');
      }
      // The server says when the unlocked session is enough.
      if (optRes.ok && optRes.body?.needs_passkey === false) return { challengeId: '', assertion: null };
      if (!optRes.ok || !optRes.body?.publicKey || !optRes.body?.challenge_id) {
        throw new Error(optRes.body?.error || `Could not start passkey verification (HTTP ${optRes.status}).`);
      }
      if (!win?.PublicKeyCredential || !globalThis.navigator?.credentials) {
        throw new Error('WebAuthn passkeys are not available in this browser context (requires HTTPS).');
      }

      openState.statusMsg = 'Verify with your passkey to authorize this autonomy change…';
      openState.statusTone = '';
      syncPopoverState();

      const cred = await globalThis.navigator.credentials.get({
        publicKey: prepareRequestOptions(optRes.body.publicKey),
      });
      if (!cred) {
        throw new Error('Passkey verification cancelled (autonomy unchanged).');
      }
      return {
        challengeId: optRes.body.challenge_id,
        assertion: serializeAssertion(cred),
      };
    };

    const syncBadgeButtonWithMeta = (btn, task, meta) => {
      if (btn.className === meta.cls && btn.getAttribute('data-autonomy-ctx') === meta.encoded) {
        return;
      }
      btn.className = meta.cls;
      btn.setAttribute('data-autonomy-ctx', meta.encoded);
      btn.setAttribute('aria-label', `Autonomy ${meta.label} for ${task} — click to adjust`);
      const txt = btn.childNodes?.[0];
      if (txt && txt.classList?.contains?.('autonomy-badge-text')) {
        txt.textContent = meta.label;
      } else {
        clearChildren(btn);
        btn.appendChild(el(doc, 'span', 'autonomy-badge-text', meta.label));
        const caret = el(doc, 'span', 'autonomy-caret', '▾');
        caret.setAttribute('aria-hidden', 'true');
        btn.appendChild(caret);
      }
      // Keep parent filter attribute synced when present.
      let p = btn.parentNode;
      while (p && p !== doc.body) {
        if (typeof p.getAttribute === 'function' && p.getAttribute('data-filter-item') === '1') {
          p.setAttribute('data-filter-level', meta.label);
          break;
        }
        p = p.parentNode;
      }
    };

    const syncBadgesInDOM = (task, taskCtx) => {
      const meta = {
        label: formatBadgeLabel(taskCtx),
        cls: badgeClassName(taskCtx),
        encoded: JSON.stringify(taskCtx),
      };
      for (const btn of allBadgeButtons()) {
        if (firstText(btn.getAttribute('data-autonomy-bead')) !== task) continue;
        syncBadgeButtonWithMeta(btn, task, meta);
      }
    };

    const submitAutonomyChange = async (action) => {
      if (!openState || openState.submitting) return;
      const task = openState.bead;
      const isReset = action === 'reset';
      const level = isReset ? null : openState.selectedLevel;
      const leaseDuration = !isReset && level >= 8 ? openState.selectedLease : '';
      const taskCtx = tasksByTask[task];
      const resumeCoordinator =
        !isReset &&
        Boolean(openState.resumeChecked) &&
        canShowResumeCheckbox(taskCtx, level, false, catalog);

      openState.submitting = true;
      openState.statusMsg = isReset ? 'Resetting task autonomy…' : `Applying L${level}…`;
      openState.statusTone = '';
      syncPopoverState();

      try {
        const basePayload = buildAutonomyRequestPayload({
          bead: task,
          action,
          level,
          leaseDuration,
          resumeCoordinator,
        });
        let challengeId = '';
        let assertion = null;
        if (catalog?.self_host) {
          const auth = await requestSelfHostAssertion(basePayload);
          challengeId = auth.challengeId;
          assertion = auth.assertion;
        }
        const fullPayload = buildAutonomyRequestPayload({
          bead: task,
          action,
          level,
          leaseDuration,
          resumeCoordinator,
          challengeId,
          assertion,
        });
        const res = await postJSON('/desk/autonomy', fullPayload);
        if (res.status === 401) {
          if (openState) {
            openState.submitting = false;
            openState.statusMsg = 'Session locked (401) — reload to unlock with passkey.';
            openState.statusTone = 'err';
            syncPopoverState();
          }
          onUnauthorized();
          return;
        }
        if (!res.ok || !res.body?.ok) {
          if (openState) {
            openState.submitting = false;
            openState.statusMsg =
              res.body?.error || `Autonomy update failed (HTTP ${res.status}).`;
            openState.statusTone = 'err';
            syncPopoverState();
          }
          return;
        }
        const updated = parseTaskAutonomy(res.body.autonomy);
        if (updated) {
          tasksByTask[task] = updated;
          syncBadgesInDOM(task, updated);
        }
        const noticeMsg = res.body.coordinator_notified
          ? `${task} updated to ${res.body.level || formatBadgeLabel(updated)} (${res.body.coordinator_note || 'coordinator notified'}).`
          : `${task} autonomy updated to ${res.body.level || formatBadgeLabel(updated)}.`;
        closePopover(true);
        onNotice(noticeMsg, res.body.warning ? 'warn' : '');
        onApplied(res.body);
      } catch (err) {
        if (!openState) return;
        openState.submitting = false;
        openState.statusMsg = (err && err.message) || 'Network error updating task autonomy.';
        openState.statusTone = 'err';
        syncPopoverState();
      }
    };

    const bindBadgeButton = (btn, skipCtxParse) => {
      if (!btn) return;
      if (!skipCtxParse) {
        const task = firstText(btn.getAttribute('data-autonomy-bead'));
        const rawCtx = btn.getAttribute('data-autonomy-ctx');
        if (task && rawCtx) {
          const parsed = parseTaskAutonomy(rawCtx);
          if (parsed) tasksByTask[task] = parsed;
        }
      }
      if (btn.getAttribute('data-autonomy-bound') === '1') return;
      btn.setAttribute('data-autonomy-bound', '1');
      btn.addEventListener('click', (ev) => {
        ev.stopPropagation?.();
        const id = firstText(btn.getAttribute('data-autonomy-bead'));
        const sec = firstText(btn.getAttribute('data-autonomy-section'));
        if (id) openPopoverFor(id, sec, btn);
      });
    };

    const buildBadgeButton = (section, task, fallbackLevel, rawTaskCtx) => {
      const id = firstText(task);
      const parsed = parseTaskAutonomy(rawTaskCtx);
      if (id && parsed) {
        tasksByTask[id] = parsed;
      }
      const ctx = parsed || tasksByTask[id] || null;
      const label = formatBadgeLabel(ctx, fallbackLevel);
      if (!id || !label) return null;

      const btn = el(doc, 'button', badgeClassName(ctx));
      btn.type = 'button';
      btn.setAttribute('data-autonomy-bead', id);
      btn.setAttribute('data-autonomy-section', firstText(section));
      if (ctx) {
        btn.setAttribute('data-autonomy-ctx', JSON.stringify(ctx));
      }
      btn.setAttribute('aria-haspopup', 'dialog');
      const isOpenHere =
        Boolean(openState) &&
        openState.bead === id &&
        (!openState.section || openState.section === firstText(section));
      btn.setAttribute('aria-expanded', isOpenHere ? 'true' : 'false');
      if (isOpenHere) btn.classList.add('active');
      btn.setAttribute('aria-label', `Autonomy ${label} for ${id} — click to adjust`);

      btn.appendChild(el(doc, 'span', 'autonomy-badge-text', label));
      const caret = el(doc, 'span', 'autonomy-caret', '▾');
      caret.setAttribute('aria-hidden', 'true');
      btn.appendChild(caret);

      bindBadgeButton(btn, true);
      return btn;
    };

    const hydrateFromDOM = () => {
      const shell = doc.getElementById?.('qm-shell');
      if (shell) {
        const parsedCat = parseAutonomyCatalog(shell.getAttribute('data-autonomy-catalog'));
        if (parsedCat) catalog = parsedCat;
      }
      for (const btn of allBadgeButtons()) {
        bindBadgeButton(btn);
      }
    };

    const updateFromSnapshot = (body) => {
      if (!body || typeof body !== 'object') return;
      if (body.autonomy) {
        const parsedCat = parseAutonomyCatalog(body.autonomy);
        if (parsedCat) catalog = parsedCat;
      }
      const touched = new Set();
      for (const list of [
        body.questions,
        body.parked_questions,
        body.ready_to_merge,
        body.in_progress,
        body.fleet,
      ]) {
        if (!Array.isArray(list)) continue;
        for (const item of list) {
          if (!item || typeof item !== 'object') continue;
          const task = firstText(item.task ?? item.bead);
          if (!task || !item.autonomy) continue;
          const parsed = parseTaskAutonomy(item.autonomy);
          if (parsed) {
            tasksByTask[task] = parsed;
            touched.add(task);
          }
        }
      }
      if (touched.size > 0) {
        const btns = allBadgeButtons();
        const metaCache = Object.create(null);
        for (const btn of btns) {
          const task = firstText(btn.getAttribute('data-autonomy-bead'));
          if (!task || !touched.has(task)) continue;
          const taskCtx = tasksByTask[task];
          if (!taskCtx) continue;
          let meta = metaCache[task];
          if (!meta) {
            meta = {
              label: formatBadgeLabel(taskCtx),
              cls: badgeClassName(taskCtx),
              encoded: JSON.stringify(taskCtx),
            };
            metaCache[task] = meta;
          }
          syncBadgeButtonWithMeta(btn, task, meta);
        }
      }
      if (openState) {
        // Refresh read-only task context in place without clobbering user draft
        // selection, lease duration, resume toggle, or active keyboard focus.
        syncPopoverState();
        const anchor = findAnchorButton(openState.bead, openState.section);
        if (anchor) {
          positionPopover(anchor);
        }
      }
    };

    resumeCheckbox.addEventListener('change', () => {
      if (!openState) return;
      openState.resumeChecked = Boolean(resumeCheckbox.checked);
    });
    closeBtn.addEventListener('click', () => {
      if (openState && !openState.submitting) closePopover(true);
    });
    cancelBtn.addEventListener('click', () => {
      if (openState && !openState.submitting) closePopover(true);
    });
    applyBtn.addEventListener('click', () => submitAutonomyChange('set'));
    resetBtn.addEventListener('click', () => submitAutonomyChange('reset'));

    doc.addEventListener?.('keydown', (ev) => {
      if (ev.key === 'Escape' && openState && !openState.submitting) {
        ev.preventDefault?.();
        closePopover(true);
      }
    });

    const isInsideElement = (target, container) => {
      let cur = target;
      while (cur) {
        if (cur === container) return true;
        cur = cur.parentNode;
      }
      return false;
    };

    doc.addEventListener?.('click', (ev) => {
      if (!openState || openState.submitting) return;
      const target = ev.target;
      if (!target) return;
      if (isInsideElement(target, popover)) return;
      let cur = target;
      while (cur) {
        if (typeof cur.getAttribute === 'function' && cur.getAttribute('data-autonomy-bead')) {
          return;
        }
        cur = cur.parentNode;
      }
      closePopover(false);
    });

    return {
      hydrateFromDOM,
      updateFromSnapshot,
      bindBadgeButton,
      buildBadgeButton,
      openPopoverFor,
      closePopover,
      isOpen: () => Boolean(openState),
      getOpenState: () => (openState ? { ...openState } : null),
      getCatalog: () => catalog,
      getTaskAutonomy: (task) => tasksByTask[firstText(task)] || null,
      popover,
    };
  };

  window.qmDeskAutonomyMenu = {
    CSRF_HEADER,
    CSRF_VALUE,
    parseAutonomyCatalog,
    parseTaskAutonomy,
    formatBadgeLabel,
    badgeClassName,
    defaultLeaseForLevel,
    simulateEffectiveLevel,
    canShowResumeCheckbox,
    buildTaskBanner,
    explainLevelForTask,
    buildAutonomyRequestPayload,
    prepareRequestOptions,
    serializeAssertion,
    createAutonomyMenuController,
  };
})();
