((root) => {
  'use strict';

  const SIDEBAR_STORAGE_KEY = 'qm_desk_sidebar_v1';
  const DESKTOP_BREAKPOINT = 1360;

  const SECTIONS = Object.freeze([
    Object.freeze({
      id: 'desk',
      href: '#desk',
      pillId: 'qm-desk-pill',
      countId: 'qm-desk-pill-state',
      tab: 'desk',
      group: 'desk',
      label: 'Desk',
    }),
    Object.freeze({
      id: 'prompts',
      href: '#prompts',
      pillId: 'qm-prompts-pill',
      countId: 'qm-prompts-count',
      tab: 'inbox',
      group: 'needs-you',
      label: 'Prompts',
      countsField: 'prompts',
    }),
    Object.freeze({
      id: 'questions',
      href: '#questions',
      pillId: 'qm-questions-pill',
      countId: 'qm-questions-count',
      tab: 'inbox',
      group: 'needs-you',
      label: 'Questions',
      countsField: 'questions',
    }),
    Object.freeze({
      id: 'parked',
      href: '#parked',
      pillId: 'qm-parked-pill',
      countId: 'qm-parked-count',
      tab: 'inbox',
      group: 'needs-you',
      label: 'Parked',
      countsField: 'parked_questions',
      hideWhenZero: true,
    }),
    Object.freeze({
      id: 'plans',
      href: '#plans',
      pillId: 'qm-plans-pill',
      countId: 'qm-plans-count',
      tab: 'inbox',
      group: 'needs-you',
      label: 'Plans',
      countsField: 'plans',
    }),
    Object.freeze({
      id: 'proposals',
      href: '#proposals',
      pillId: 'qm-proposals-pill',
      countId: 'qm-proposals-count',
      tab: 'inbox',
      group: 'needs-you',
      label: 'Proposals',
      countsField: 'proposals',
    }),
    Object.freeze({
      id: 'ready',
      href: '#ready',
      pillId: 'qm-ready-pill',
      countId: 'qm-ready-count',
      tab: 'inbox',
      group: 'needs-you',
      label: 'Ready to Merge',
      countsField: 'ready_to_merge',
    }),
    Object.freeze({
      id: 'in-progress',
      href: '#in-progress',
      pillId: 'qm-in-progress-pill',
      countId: 'qm-in-progress-count',
      tab: 'fleet',
      group: 'fleet',
      label: 'In Progress',
    }),
    Object.freeze({
      id: 'stale-triage',
      href: '#stale-triage',
      pillId: 'qm-stale-pill',
      countId: 'qm-stale-count',
      tab: 'fleet',
      group: 'fleet',
      label: 'Stale / Triage',
    }),
    Object.freeze({
      id: 'delegations',
      href: '#delegations',
      pillId: 'qm-delegations-pill',
      countId: 'qm-delegations-count',
      tab: 'fleet',
      group: 'fleet',
      label: 'Delegations',
    }),
    Object.freeze({
      id: 'fleet',
      href: '#fleet',
      pillId: 'qm-fleet-pill',
      countId: 'qm-fleet-count',
      tab: 'fleet',
      group: 'fleet',
      label: 'Fleet',
    }),
  ]);

  const SECTION_TO_TAB = Object.freeze(
    SECTIONS.reduce((acc, sec) => {
      acc[sec.href] = sec.tab;
      return acc;
    }, Object.create(null)),
  );

  const NEEDS_YOU_SECTIONS = Object.freeze(
    SECTIONS.filter((sec) => sec.group === 'needs-you' && !sec.hideWhenZero),
  );

  const normalizeSidebarPref = (raw) => {
    if (typeof raw !== 'string') return 'open';
    const v = raw.trim().toLowerCase();
    if (v === 'collapsed' || v === 'closed' || v === '0' || v === 'false') return 'collapsed';
    if (v === 'open' || v === 'expanded' || v === '1' || v === 'true') return 'open';
    return 'open';
  };

  const loadSidebarPref = (storage) => {
    if (!storage || typeof storage.getItem !== 'function') return 'open';
    try {
      return normalizeSidebarPref(storage.getItem(SIDEBAR_STORAGE_KEY));
    } catch {
      return 'open';
    }
  };

  const saveSidebarPref = (storage, pref) => {
    const normalized = normalizeSidebarPref(pref);
    if (!storage || typeof storage.setItem !== 'function') return normalized;
    try {
      storage.setItem(SIDEBAR_STORAGE_KEY, normalized);
    } catch {
      // Ignore storage quota or private-browsing failures.
    }
    return normalized;
  };

  const sectionTabForHref = (href) => {
    if (typeof href !== 'string') return '';
    const key = href.trim();
    return Object.prototype.hasOwnProperty.call(SECTION_TO_TAB, key) ? SECTION_TO_TAB[key] : '';
  };

  const requiredLayoutForSection = (href, currentLayout) => {
    const tab = sectionTabForHref(href);
    if (!tab) return null;
    const layout =
      currentLayout === 'split' || currentLayout === 'chat' || currentLayout === 'inbox'
        ? currentLayout
        : 'split';
    if (tab === 'desk' && layout === 'inbox') return 'split';
    if ((tab === 'inbox' || tab === 'fleet') && layout === 'chat') return 'split';
    return null;
  };

  const nonNegInt = (v) => {
    const n = Number(v);
    if (!Number.isFinite(n) || n <= 0) return 0;
    return Math.trunc(n);
  };

  const computeNeedsYouCount = (counts) => {
    if (!counts || typeof counts !== 'object') return 0;
    return (
      nonNegInt(counts.prompts) +
      nonNegInt(counts.questions) +
      nonNegInt(counts.plans) +
      nonNegInt(counts.proposals) +
      nonNegInt(counts.ready_to_merge)
    );
  };

  const isEditableTarget = (target) => {
    if (!target || typeof target !== 'object') return false;
    const tag = String(target.tagName || '').toUpperCase();
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
    if (target.isContentEditable) return true;
    if (typeof target.getAttribute === 'function') {
      const ce = target.getAttribute('contenteditable');
      if (ce !== null && String(ce).toLowerCase() !== 'false') return true;
    }
    return false;
  };

  const findDescendantByClass = (rootNode, cls) => {
    if (!rootNode) return null;
    for (const child of rootNode.childNodes || rootNode.children || []) {
      if (!child || child.nodeType !== 1) continue;
      if (child.classList?.contains?.(cls)) return child;
      const found = findDescendantByClass(child, cls);
      if (found) return found;
    }
    return null;
  };

  const createNoopController = () => ({
    isOpen: () => false,
    isDocked: () => false,
    open() {},
    close() {},
    toggle() {},
    jumpToSection() {},
    setActiveSection() {},
    syncNeedsYouBadge() {},
    updateFromSnapshot() {},
    destroy() {},
  });

  const createSidebarController = (opts = {}) => {
    const win = opts.window || (typeof window !== 'undefined' ? window : null);
    const doc = opts.document || (typeof document !== 'undefined' ? document : null);
    if (!win || !doc) return createNoopController();

    const workspace = doc.getElementById?.('qm-workspace') || null;
    const sidebar = doc.getElementById?.('qm-sidebar') || null;
    const nav = doc.getElementById?.('qm-sidebar-nav') || null;
    const toggleBtn = doc.getElementById?.('qm-sidebar-toggle') || null;
    const toggleBadge = doc.getElementById?.('qm-sidebar-toggle-badge') || null;
    const closeBtn = doc.getElementById?.('qm-sidebar-close') || null;
    const backdrop = doc.getElementById?.('qm-sidebar-backdrop') || null;
    const shell = doc.getElementById?.('qm-shell') || null;

    if (!sidebar && !toggleBtn) return createNoopController();

    const storage =
      Object.prototype.hasOwnProperty.call(opts, 'storage') ? opts.storage : win.localStorage;
    const setTab = typeof opts.setTab === 'function' ? opts.setTab : () => {};
    const setLayout = typeof opts.setLayout === 'function' ? opts.setLayout : () => {};
    const getLayout =
      typeof opts.getLayout === 'function'
        ? opts.getLayout
        : () => shell?.getAttribute?.('data-layout') || 'split';
    const onLayoutChange =
      typeof opts.onLayoutChange === 'function' ? opts.onLayoutChange : () => {};

    const desktopMediaQuery = `(min-width: ${DESKTOP_BREAKPOINT}px)`;
    let mql = null;
    if (typeof win.matchMedia === 'function') {
      try {
        mql = win.matchMedia(desktopMediaQuery);
      } catch {
        mql = null;
      }
    }

    const isWideDesktop = () => {
      if (mql && typeof mql.matches === 'boolean') return mql.matches;
      if (typeof win.innerWidth === 'number' && Number.isFinite(win.innerWidth)) {
        return win.innerWidth >= DESKTOP_BREAKPOINT;
      }
      return false;
    };

    const prefersReducedMotion = () => {
      if (typeof win.matchMedia !== 'function') return false;
      try {
        return Boolean(win.matchMedia('(prefers-reduced-motion: reduce)')?.matches);
      } catch {
        return false;
      }
    };

    const isAutonomyPopoverOpen = () => {
      const pop = doc.getElementById?.('qm-autonomy-popover');
      if (!pop) return false;
      if (pop.hidden) return false;
      if (pop.classList?.contains?.('hidden')) return false;
      return true;
    };

    const getNavLinks = () => {
      const found = [];
      const seen = new Set();
      if (nav && typeof nav.querySelectorAll === 'function') {
        for (const link of nav.querySelectorAll('a[href^="#"]')) {
          if (link && !seen.has(link)) {
            seen.add(link);
            found.push(link);
          }
        }
      }
      if (found.length === 0 && typeof doc.querySelectorAll === 'function') {
        for (const link of doc.querySelectorAll('.qm-sidebar-nav a[href^="#"]')) {
          if (link && !seen.has(link)) {
            seen.add(link);
            found.push(link);
          }
        }
      }
      if (found.length === 0) {
        for (const sec of SECTIONS) {
          const link = doc.getElementById?.(sec.pillId);
          if (link && !seen.has(link)) {
            seen.add(link);
            found.push(link);
          }
        }
      }
      return found;
    };

    const isVisibleFocusable = (el) => {
      if (!el) return false;
      if (el.disabled || el.hidden) return false;
      if (el.classList?.contains?.('hidden')) return false;
      return true;
    };

    const getSidebarFocusables = () => {
      const items = [];
      if (closeBtn && isVisibleFocusable(closeBtn)) items.push(closeBtn);
      for (const link of getNavLinks()) {
        if (isVisibleFocusable(link)) items.push(link);
      }
      return items;
    };

    let docked = isWideDesktop();
    let desktopOpen = loadSidebarPref(storage) !== 'collapsed';
    let overlayOpen = false;
    let activeHref = sectionTabForHref(win.location?.hash || '') ? win.location.hash.trim() : '';
    let destroyed = false;

    const isOpen = () => (docked ? desktopOpen : overlayOpen);

    const setActiveSection = (rawHref) => {
      const href = sectionTabForHref(rawHref) ? rawHref.trim() : '';
      activeHref = href;
      for (const link of getNavLinks()) {
        const match = Boolean(href) && link.getAttribute?.('href') === href;
        link.classList?.toggle?.('active', match);
        if (match) {
          link.setAttribute?.('aria-current', 'location');
        } else {
          link.removeAttribute?.('aria-current');
        }
      }
    };

    const syncFocusableTabIndex = (open) => {
      const targets = [];
      if (closeBtn) targets.push(closeBtn);
      for (const link of getNavLinks()) targets.push(link);
      for (const el of targets) {
        if (open) {
          el.removeAttribute?.('tabindex');
        } else {
          el.setAttribute?.('tabindex', '-1');
        }
      }
    };

    const syncUI = () => {
      const open = isOpen();
      const mode = docked ? 'docked' : 'overlay';
      const showOverlay = !docked && open;

      if (workspace) {
        workspace.setAttribute?.('data-sidebar-mode', mode);
        workspace.setAttribute?.('data-sidebar-open', open ? 'true' : 'false');
      }
      if (sidebar) {
        sidebar.setAttribute?.('data-sidebar-mode', mode);
        sidebar.setAttribute?.('data-sidebar-open', open ? 'true' : 'false');
        sidebar.setAttribute?.('aria-hidden', open ? 'false' : 'true');
        if (showOverlay) {
          sidebar.setAttribute?.('role', 'dialog');
          sidebar.setAttribute?.('aria-modal', 'true');
        } else {
          sidebar.removeAttribute?.('role');
          sidebar.removeAttribute?.('aria-modal');
        }
        if ('inert' in sidebar) {
          try {
            sidebar.inert = !open;
          } catch {
            // Ignore read-only inert shims.
          }
        }
      }
      syncFocusableTabIndex(open);

      if (toggleBtn) {
        toggleBtn.setAttribute?.('aria-expanded', open ? 'true' : 'false');
        toggleBtn.classList?.toggle?.('active', open);
      }

      if (closeBtn) {
        closeBtn.setAttribute?.(
          'aria-label',
          docked ? 'Collapse workspace sections sidebar' : 'Close workspace sections sidebar',
        );
        closeBtn.setAttribute?.('title', docked ? 'Collapse sidebar ([)' : 'Close sidebar (Esc)');
      }

      if (backdrop) {
        backdrop.hidden = !showOverlay;
        backdrop.classList?.toggle?.('open', showOverlay);
        backdrop.setAttribute?.('aria-hidden', 'true');
      }

      if (doc.body?.classList?.toggle) {
        doc.body.classList.toggle('qm-sidebar-overlay-open', showOverlay);
      }
    };

    const focusSidebarEntry = () => {
      const links = getNavLinks().filter(isVisibleFocusable);
      const activeLink = activeHref
        ? links.find((l) => l.getAttribute?.('href') === activeHref)
        : null;
      const target = activeLink || links[0] || (isVisibleFocusable(closeBtn) ? closeBtn : null);
      if (target && typeof target.focus === 'function') {
        target.focus();
      }
    };

    const restoreToggleFocus = () => {
      if (toggleBtn && typeof toggleBtn.focus === 'function') {
        toggleBtn.focus();
      }
    };

    const setOpen = (nextOpen, options = {}) => {
      const targetOpen = Boolean(nextOpen);
      const focusFirst = Boolean(options.focusFirst);
      const restoreFocus = Boolean(options.restoreFocus);

      if (docked) {
        const changed = desktopOpen !== targetOpen;
        desktopOpen = targetOpen;
        saveSidebarPref(storage, desktopOpen ? 'open' : 'collapsed');
        syncUI();
        if (changed) onLayoutChange();
        if (!desktopOpen && restoreFocus) restoreToggleFocus();
        return;
      }

      overlayOpen = targetOpen;
      syncUI();
      if (overlayOpen && focusFirst) {
        focusSidebarEntry();
      } else if (!overlayOpen && restoreFocus) {
        restoreToggleFocus();
      }
    };

    const open = (options = {}) => {
      setOpen(true, { focusFirst: !docked && options.focusFirst !== false });
    };

    const close = (options = {}) => {
      setOpen(false, { restoreFocus: Boolean(options.restoreFocus) });
    };

    const toggle = () => {
      if (isOpen()) {
        setOpen(false, { restoreFocus: false });
      } else {
        setOpen(true, { focusFirst: !docked });
      }
    };

    const jumpToSection = (rawHref, options = {}) => {
      const tab = sectionTabForHref(rawHref);
      if (!tab) return false;
      const href = rawHref.trim();

      setTab(tab);
      const curLayout = getLayout();
      const nextLayout = requiredLayoutForSection(href, curLayout);
      if (nextLayout) {
        setLayout(nextLayout);
      }

      let targetEl = doc.getElementById?.(href.slice(1)) || null;
      if (href === '#parked') {
        if (targetEl && String(targetEl.tagName || '').toUpperCase() === 'DETAILS') {
          targetEl.open = true;
        } else if (!targetEl) {
          targetEl = doc.getElementById?.('questions') || null;
        }
      }

      setActiveSection(href);

      if (!docked && overlayOpen) {
        setOpen(false, { restoreFocus: false });
      }

      if (options.updateHash !== false && win.history && typeof win.history.replaceState === 'function') {
        try {
          const basePath = `${win.location?.pathname || ''}${win.location?.search || ''}`;
          win.history.replaceState(null, '', `${basePath}${href}`);
        } catch {
          // Ignore restricted history state updates.
        }
      }

      if (options.scroll !== false && targetEl && typeof targetEl.scrollIntoView === 'function') {
        targetEl.scrollIntoView({
          behavior: prefersReducedMotion() ? 'auto' : 'smooth',
          block: 'start',
        });
      }

      onLayoutChange();
      return true;
    };

    const readCountFromDOM = (sec) => {
      const countEl = doc.getElementById?.(sec.countId);
      if (countEl) return nonNegInt(countEl.textContent);
      const pillEl = doc.getElementById?.(sec.pillId);
      if (pillEl) {
        const n = findDescendantByClass(pillEl, 'n');
        if (n) return nonNegInt(n.textContent);
      }
      return 0;
    };

    const syncNeedsYouBadge = (explicitTotal) => {
      if (!toggleBadge) return 0;
      let total = 0;
      if (typeof explicitTotal === 'number' && Number.isFinite(explicitTotal)) {
        total = nonNegInt(explicitTotal);
      } else {
        for (const sec of NEEDS_YOU_SECTIONS) {
          total += readCountFromDOM(sec);
        }
      }
      toggleBadge.textContent = String(total);
      toggleBadge.setAttribute?.('data-needs-you-count', String(total));
      toggleBadge.setAttribute?.(
        'aria-label',
        `${total} ${total === 1 ? 'item' : 'items'} needing attention`,
      );
      toggleBadge.classList?.toggle?.('hidden', total <= 0);
      return total;
    };

    const updateFromSnapshot = (body) => {
      if (!body || !body.counts || typeof body.counts !== 'object') return;
      const counts = body.counts;
      const hasAnyCount = SECTIONS.some(
        (sec) =>
          Boolean(sec.countsField) &&
          typeof counts[sec.countsField] === 'number' &&
          Number.isFinite(counts[sec.countsField]),
      );
      if (!hasAnyCount) return;

      let anyUpdated = false;
      for (const sec of SECTIONS) {
        if (!sec.countsField) continue;
        const rawVal = counts[sec.countsField];
        let val;
        if (typeof rawVal === 'number' && Number.isFinite(rawVal)) {
          val = nonNegInt(rawVal);
        } else if (sec.hideWhenZero && rawVal === undefined) {
          // Go omits zero-valued parked_questions via json:"...,omitempty".
          val = 0;
        } else {
          continue;
        }
        anyUpdated = true;
        const pillEl = doc.getElementById?.(sec.pillId);
        const countEl =
          doc.getElementById?.(sec.countId) || (pillEl ? findDescendantByClass(pillEl, 'n') : null);
        if (countEl) countEl.textContent = String(val);
        if (pillEl) {
          if (sec.hideWhenZero) {
            pillEl.classList?.toggle?.('hidden', val === 0);
          } else {
            pillEl.classList?.toggle?.('has', val > 0);
          }
        }
      }
      if (anyUpdated) {
        const hasAllActive = NEEDS_YOU_SECTIONS.every(
          (sec) => typeof counts[sec.countsField] === 'number' && Number.isFinite(counts[sec.countsField]),
        );
        syncNeedsYouBadge(hasAllActive ? computeNeedsYouCount(counts) : undefined);
      }
    };

    const handleViewportChange = () => {
      if (destroyed) return;
      const nextDocked = isWideDesktop();
      if (nextDocked === docked) return;
      docked = nextDocked;
      overlayOpen = false;
      syncUI();
      onLayoutChange();
    };

    const onToggleClick = () => toggle();
    const onCloseClick = () => close({ restoreFocus: true });
    const onBackdropClick = () => {
      if (!docked && overlayOpen) close({ restoreFocus: true });
    };

    const handleNavLinkClick = (link, ev) => {
      const href = link?.getAttribute?.('href');
      if (!href || !sectionTabForHref(href)) return;
      if (ev?.metaKey || ev?.ctrlKey || ev?.shiftKey || ev?.altKey) return;
      if (typeof ev?.button === 'number' && ev.button !== 0) return;
      if (typeof ev?.preventDefault === 'function') ev.preventDefault();
      jumpToSection(href, { updateHash: true, scroll: true });
    };

    const onDocKeyDown = (ev) => {
      if (destroyed || !ev) return;
      if (ev.defaultPrevented || ev.isComposing) return;

      if (ev.key === 'Escape') {
        if (!docked && overlayOpen && !isAutonomyPopoverOpen()) {
          if (typeof ev.preventDefault === 'function') ev.preventDefault();
          close({ restoreFocus: true });
        }
        return;
      }

      if (ev.key === 'Tab' && !docked && overlayOpen) {
        const focusables = getSidebarFocusables();
        if (focusables.length === 0) return;
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        const active = doc.activeElement;
        if (ev.shiftKey) {
          if (active === first || !focusables.includes(active)) {
            if (typeof ev.preventDefault === 'function') ev.preventDefault();
            last.focus?.();
          }
        } else if (active === last || !focusables.includes(active)) {
          if (typeof ev.preventDefault === 'function') ev.preventDefault();
          first.focus?.();
        }
        return;
      }

      if (
        ev.key === '[' &&
        !ev.ctrlKey &&
        !ev.metaKey &&
        !ev.altKey &&
        !isEditableTarget(ev.target) &&
        !isAutonomyPopoverOpen()
      ) {
        if (typeof ev.preventDefault === 'function') ev.preventDefault();
        toggle();
      }
    };

    const onHashChange = () => {
      const hash = String(win.location?.hash || '').trim();
      if (sectionTabForHref(hash)) {
        jumpToSection(hash, { updateHash: false, scroll: false });
      }
    };

    toggleBtn?.addEventListener?.('click', onToggleClick);
    closeBtn?.addEventListener?.('click', onCloseClick);
    backdrop?.addEventListener?.('click', onBackdropClick);
    const boundLinks = getNavLinks().map((link) => {
      const listener = (ev) => handleNavLinkClick(link, ev);
      link.addEventListener?.('click', listener);
      return { link, listener };
    });
    doc.addEventListener?.('keydown', onDocKeyDown);
    win.addEventListener?.('resize', handleViewportChange);
    win.addEventListener?.('hashchange', onHashChange);
    if (mql) {
      if (typeof mql.addEventListener === 'function') {
        mql.addEventListener('change', handleViewportChange);
      } else if (typeof mql.addListener === 'function') {
        mql.addListener(handleViewportChange);
      }
    }

    if (activeHref) {
      const nextLayout = requiredLayoutForSection(activeHref, getLayout());
      if (nextLayout) setLayout(nextLayout);
      if (activeHref === '#parked') {
        const parkedEl = doc.getElementById?.('parked');
        if (parkedEl && String(parkedEl.tagName || '').toUpperCase() === 'DETAILS') {
          parkedEl.open = true;
        }
      }
      setActiveSection(activeHref);
    }
    syncUI();

    const destroy = () => {
      if (destroyed) return;
      destroyed = true;
      toggleBtn?.removeEventListener?.('click', onToggleClick);
      closeBtn?.removeEventListener?.('click', onCloseClick);
      backdrop?.removeEventListener?.('click', onBackdropClick);
      for (const entry of boundLinks) {
        entry.link.removeEventListener?.('click', entry.listener);
      }
      doc.removeEventListener?.('keydown', onDocKeyDown);
      win.removeEventListener?.('resize', handleViewportChange);
      win.removeEventListener?.('hashchange', onHashChange);
      if (mql) {
        if (typeof mql.removeEventListener === 'function') {
          mql.removeEventListener('change', handleViewportChange);
        } else if (typeof mql.removeListener === 'function') {
          mql.removeListener(handleViewportChange);
        }
      }
    };

    return {
      isOpen,
      isDocked: () => docked,
      open,
      close,
      toggle,
      jumpToSection,
      setActiveSection,
      syncNeedsYouBadge,
      updateFromSnapshot,
      destroy,
    };
  };

  root.qmDeskSidebar = Object.freeze({
    SIDEBAR_STORAGE_KEY,
    DESKTOP_BREAKPOINT,
    SECTIONS,
    SECTION_TO_TAB,
    normalizeSidebarPref,
    loadSidebarPref,
    saveSidebarPref,
    sectionTabForHref,
    requiredLayoutForSection,
    computeNeedsYouCount,
    isEditableTarget,
    createSidebarController,
  });
})(typeof window !== 'undefined' ? window : globalThis);
