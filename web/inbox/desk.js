(() => {
  'use strict';

  const DRAFT_KEY = 'qm_desk_draft_v1';
  const CLIENT_ID_KEY = 'qm_desk_client_id_v1';
  const LAYOUT_KEY = 'qm_inbox_layout_v1';
  const TAB_KEY = 'qm_inbox_tab_v1';
  const AUTOREFRESH_KEY = 'qm_inbox_autorefresh';
  const MARKDOWN_KEY = 'qm_desk_markdown_v1';
  const ACTIVITY_MODE_KEY = 'qm_desk_activity_mode_v1';
  const FOLLOW_SCROLL_KEY = 'qm_desk_follow_scroll_v1';
  const KEYBIND_MODE_KEY = 'qm_desk_keybind_mode_v1';
  const COMPOSER_PLACEHOLDERS = Object.freeze({
    standard: 'Message desk… (Cmd/Ctrl+Enter to send)',
    emacs: 'Message desk… (Emacs keys · Cmd/Ctrl+Enter to send)',
    vimInsert: 'Message desk… (Vim INSERT · Esc NORMAL · Cmd/Ctrl+Enter send)',
    vimNormal: 'Vim NORMAL · i/a edit · J/K or Ctrl-U/D scroll · Cmd/Ctrl+Enter send',
  });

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

  const loadMarkdownPreference = () => storageGet(window.localStorage, MARKDOWN_KEY) !== 'raw';

  const normalizeActivityMode = (raw) =>
    typeof raw === 'string' && raw.trim().toLowerCase() === 'all' ? 'all' : 'responses';

  const loadResponsesOnlyPreference = () =>
    normalizeActivityMode(storageGet(window.localStorage, ACTIVITY_MODE_KEY)) === 'responses';

  const normalizeFollowScroll = (raw) => {
    if (typeof raw !== 'string') return true;
    const norm = raw.trim().toLowerCase();
    if (norm === 'off' || norm === 'false' || norm === '0') return false;
    return true;
  };

  const loadFollowScrollPreference = (store = window.localStorage, key = FOLLOW_SCROLL_KEY) =>
    normalizeFollowScroll(storageGet(store, key));

  const resolveGlobalWin = (explicitWin) => {
    if (explicitWin !== undefined) return explicitWin;
    return typeof window !== 'undefined' ? window : null;
  };

  const resolveBoundFn = (explicitFn, winObj, propName, fallbackFn) => {
    if (explicitFn !== undefined) return explicitFn;
    if (winObj && typeof winObj[propName] === 'function') {
      return winObj[propName].bind(winObj);
    }
    return typeof fallbackFn === 'function' ? fallbackFn : null;
  };

  const resolveConstructor = (explicitCtor, winObj, propName, fallbackCtor) => {
    if (explicitCtor !== undefined) return explicitCtor;
    if (winObj && typeof winObj[propName] === 'function') return winObj[propName];
    return typeof fallbackCtor === 'function' ? fallbackCtor : null;
  };

  const formatFollowTitle = (mode) => {
    if (mode === 'following') return 'Auto-follow latest messages is on (click to disable)';
    if (mode === 'paused') {
      return 'Auto-follow paused while scrolled up (click to jump to latest and resume)';
    }
    return 'Auto-follow latest messages is off (click to enable and jump to latest)';
  };

  const createScrollFollowController = (opts = {}) => {
    const timeline = opts.timeline || null;
    const jumpBtn = opts.jumpBtn || null;
    const followBtn = opts.followBtn || null;
    const win = resolveGlobalWin(opts.window);
    const storage = opts.storage !== undefined ? opts.storage : win?.localStorage;
    const storageKey = opts.storageKey || FOLLOW_SCROLL_KEY;
    const nearBottomPx = Math.max(12, Number(opts.nearBottomPx) || 60);
    const subpixelEpsilon = Math.max(0.5, Number(opts.subpixelEpsilon) || 2);
    const userIntentWindowMs = Math.max(50, Number(opts.userIntentWindowMs) || 350);
    const programmaticWindowMs = Math.max(20, Number(opts.programmaticWindowMs) || 150);
    const now = typeof opts.now === 'function' ? opts.now : () => Date.now();
    const requestRaf = resolveBoundFn(
      opts.requestAnimationFrame,
      win,
      'requestAnimationFrame',
      typeof requestAnimationFrame === 'function' ? requestAnimationFrame : null,
    );
    const cancelRaf = resolveBoundFn(
      opts.cancelAnimationFrame,
      win,
      'cancelAnimationFrame',
      typeof cancelAnimationFrame === 'function' ? cancelAnimationFrame : null,
    );
    const scheduleTimer = resolveBoundFn(
      opts.setTimeout,
      null,
      '',
      typeof setTimeout === 'function' ? setTimeout : null,
    );
    const clearTimer = resolveBoundFn(
      opts.clearTimeout,
      null,
      '',
      typeof clearTimeout === 'function' ? clearTimeout : null,
    );
    const onStateChange = typeof opts.onStateChange === 'function' ? opts.onStateChange : null;

    const readScrollHeight = (elNode) => Math.max(0, Number(elNode?.scrollHeight) || 0);
    const readClientHeight = (elNode) => Math.max(0, Number(elNode?.clientHeight) || 0);
    const readScrollTop = (elNode) => Math.max(0, Number(elNode?.scrollTop) || 0);
    const readMaxScroll = (elNode) => Math.max(0, readScrollHeight(elNode) - readClientHeight(elNode));
    const isLayoutCollapsed = (elNode) =>
      !elNode || (readClientHeight(elNode) === 0 && readScrollHeight(elNode) === 0);
    const nearBottomThreshold = (maxScroll) =>
      maxScroll > 0 ? Math.min(nearBottomPx, Math.max(12, Math.floor(maxScroll * 0.5))) : nearBottomPx;
    const distanceFromBottom = (elNode, scrollTopOverride) => {
      if (!elNode) return 0;
      const maxScroll = readMaxScroll(elNode);
      const top =
        scrollTopOverride !== undefined
          ? Math.max(0, Number(scrollTopOverride) || 0)
          : readScrollTop(elNode);
      return Math.max(0, maxScroll - top);
    };
    const isNearBottom = (scrollTopOverride) => {
      if (!timeline || isLayoutCollapsed(timeline)) return true;
      const maxScroll = readMaxScroll(timeline);
      return distanceFromBottom(timeline, scrollTopOverride) < nearBottomThreshold(maxScroll);
    };

    const applyInstantScrollTop = (targetTop) => {
      if (!timeline) return 0;
      const clamped = Math.max(0, Number(targetTop) || 0);
      if (typeof timeline.scrollTo === 'function') {
        try {
          timeline.scrollTo({ top: clamped, behavior: 'instant' });
        } catch {
          timeline.scrollTop = clamped;
        }
      } else {
        timeline.scrollTop = clamped;
      }
      return readScrollTop(timeline);
    };

    const scrollElementToBottom = () => {
      if (!timeline) return { targetTop: 0, postScrollTop: 0, maxScroll: 0 };
      const maxScroll = readMaxScroll(timeline);
      let postScrollTop = applyInstantScrollTop(maxScroll);
      // Real browsers under fractional DPI scaling can round scrollHeight/clientHeight
      // slightly short of the true bottom; bump only when near maxScroll (not when lagged).
      const distAfter = distanceFromBottom(timeline, postScrollTop);
      if (
        maxScroll > 0 &&
        distAfter > 0.5 &&
        distAfter <= 4 &&
        typeof timeline.scrollTo === 'function'
      ) {
        postScrollTop = applyInstantScrollTop(readScrollHeight(timeline));
      }
      return { targetTop: maxScroll, postScrollTop, maxScroll };
    };

    let followEnabled = loadFollowScrollPreference(storage, storageKey);
    let pinned = followEnabled;
    let programmaticDepth = 0;
    let programmaticSeq = 0;
    let pendingProgrammatic = null;
    let pendingRafId = null;
    let pendingRaf2Id = null;
    let pendingSettleTimer = null;
    let lastObservedScrollTop = readScrollTop(timeline);
    let lastObservedMaxScroll = readMaxScroll(timeline);
    let lastUserIntent = null;
    let touchStartY = null;
    let resizeObserver = null;
    let destroyed = false;

    const getMode = () => {
      if (!followEnabled) return 'off';
      return pinned ? 'following' : 'paused';
    };
    const shouldAutoFollow = () => followEnabled && pinned;

    const hasActiveUpIntent = () => {
      if (!lastUserIntent) return false;
      return now() - lastUserIntent.at <= userIntentWindowMs && lastUserIntent.direction === 'up';
    };

    const cancelPendingTimers = () => {
      if (pendingRafId !== null && typeof cancelRaf === 'function') {
        cancelRaf(pendingRafId);
      }
      pendingRafId = null;
      if (pendingRaf2Id !== null && typeof cancelRaf === 'function') {
        cancelRaf(pendingRaf2Id);
      }
      pendingRaf2Id = null;
      if (pendingSettleTimer !== null && typeof clearTimer === 'function') {
        clearTimer(pendingSettleTimer);
      }
      pendingSettleTimer = null;
    };

    const cancelPendingProgrammatic = () => {
      cancelPendingTimers();
      pendingProgrammatic = null;
    };

    const syncJumpButton = (scrollTopOverride) => {
      if (!jumpBtn) return;
      if (!timeline || isLayoutCollapsed(timeline)) {
        jumpBtn.classList?.add?.('hidden');
        return;
      }
      const maxScroll = readMaxScroll(timeline);
      if (maxScroll <= 0 || (followEnabled && pinned)) {
        jumpBtn.classList?.add?.('hidden');
        return;
      }
      if (isNearBottom(scrollTopOverride)) {
        jumpBtn.classList?.add?.('hidden');
      } else {
        jumpBtn.classList?.remove?.('hidden');
      }
    };

    const syncFollowControls = () => {
      const mode = getMode();
      if (followBtn) {
        followBtn.classList?.toggle?.('active', mode === 'following');
        followBtn.classList?.toggle?.('paused', mode === 'paused');
        followBtn.setAttribute?.('aria-pressed', followEnabled ? 'true' : 'false');
        followBtn.setAttribute?.('data-desk-follow', followEnabled ? 'on' : 'off');
        followBtn.setAttribute?.('data-desk-follow-state', mode);
        followBtn.setAttribute?.('title', formatFollowTitle(mode));
      }
      if (timeline) {
        timeline.setAttribute?.('data-follow-scroll', followEnabled ? 'on' : 'off');
        timeline.setAttribute?.('data-follow-state', mode);
      }
      if (onStateChange) {
        onStateChange({ followEnabled, pinned, mode });
      }
    };

    const scheduleSettle = (seq, onFirstRaf) => {
      if (typeof requestRaf === 'function') {
        pendingRafId = requestRaf(() => {
          pendingRafId = null;
          if (destroyed || !pendingProgrammatic || pendingProgrammatic.seq !== seq) return;
          if (typeof onFirstRaf === 'function') onFirstRaf();
          if (destroyed || !pendingProgrammatic || pendingProgrammatic.seq !== seq) return;
          pendingRaf2Id = requestRaf(() => {
            pendingRaf2Id = null;
            if (pendingProgrammatic && pendingProgrammatic.seq === seq) {
              pendingProgrammatic = null;
            }
          });
        });
      }
      if (typeof scheduleTimer === 'function') {
        pendingSettleTimer = scheduleTimer(() => {
          pendingSettleTimer = null;
          if (pendingProgrammatic && pendingProgrammatic.seq === seq) {
            pendingProgrammatic = null;
          }
        }, programmaticWindowMs);
      }
    };

    const pinToBottom = () => {
      if (destroyed || !timeline) return;
      cancelPendingTimers();
      if (isLayoutCollapsed(timeline)) {
        syncJumpButton();
        syncFollowControls();
        return;
      }
      let metrics;
      programmaticDepth += 1;
      try {
        metrics = scrollElementToBottom();
      } finally {
        programmaticDepth = Math.max(0, programmaticDepth - 1);
      }
      const seq = ++programmaticSeq;
      lastObservedScrollTop = metrics.postScrollTop;
      lastObservedMaxScroll = metrics.maxScroll;
      pendingProgrammatic = {
        seq,
        kind: 'pin',
        targetTop: metrics.targetTop,
        postScrollTop: metrics.postScrollTop,
        maxScroll: metrics.maxScroll,
        expiresAt: now() + programmaticWindowMs,
      };
      syncJumpButton(metrics.targetTop);
      syncFollowControls();

      scheduleSettle(seq, () => {
        if (!followEnabled || !pinned || isLayoutCollapsed(timeline) || hasActiveUpIntent()) return;
        const curMax = readMaxScroll(timeline);
        const curDist = distanceFromBottom(timeline);
        if (curDist > subpixelEpsilon || curMax !== metrics.maxScroll) {
          let nextMetrics;
          programmaticDepth += 1;
          try {
            nextMetrics = scrollElementToBottom();
          } finally {
            programmaticDepth = Math.max(0, programmaticDepth - 1);
          }
          lastObservedScrollTop = nextMetrics.postScrollTop;
          lastObservedMaxScroll = nextMetrics.maxScroll;
          pendingProgrammatic = {
            seq,
            kind: 'pin',
            targetTop: nextMetrics.targetTop,
            postScrollTop: nextMetrics.postScrollTop,
            maxScroll: nextMetrics.maxScroll,
            expiresAt: now() + programmaticWindowMs,
          };
          syncJumpButton(nextMetrics.targetTop);
        }
      });
    };

    const restoreScrollTop = (targetTop) => {
      if (destroyed || !timeline) return;
      cancelPendingTimers();
      const maxScroll = readMaxScroll(timeline);
      const clamped = Math.max(0, Math.min(maxScroll, Number(targetTop) || 0));
      let postTop;
      programmaticDepth += 1;
      try {
        postTop = applyInstantScrollTop(clamped);
      } finally {
        programmaticDepth = Math.max(0, programmaticDepth - 1);
      }
      const seq = ++programmaticSeq;
      lastObservedScrollTop = postTop;
      lastObservedMaxScroll = maxScroll;
      pendingProgrammatic = {
        seq,
        kind: 'restore',
        targetTop: clamped,
        postScrollTop: postTop,
        maxScroll,
        expiresAt: now() + programmaticWindowMs,
      };
      syncJumpButton(clamped);
      syncFollowControls();
      scheduleSettle(seq, null);
    };

    const jumpToLatest = () => {
      if (destroyed || !timeline) return;
      lastUserIntent = null;
      if (followEnabled) {
        pinned = true;
        pinToBottom();
        return;
      }
      // Follow OFF: jump once on demand without re-enabling Follow or live pinning.
      cancelPendingTimers();
      if (isLayoutCollapsed(timeline)) {
        syncJumpButton();
        syncFollowControls();
        return;
      }
      let metrics;
      programmaticDepth += 1;
      try {
        metrics = scrollElementToBottom();
      } finally {
        programmaticDepth = Math.max(0, programmaticDepth - 1);
      }
      const seq = ++programmaticSeq;
      lastObservedScrollTop = metrics.postScrollTop;
      lastObservedMaxScroll = metrics.maxScroll;
      pendingProgrammatic = {
        seq,
        kind: 'jump',
        targetTop: metrics.targetTop,
        postScrollTop: metrics.postScrollTop,
        maxScroll: metrics.maxScroll,
        expiresAt: now() + programmaticWindowMs,
      };
      syncJumpButton(metrics.targetTop);
      syncFollowControls();

      scheduleSettle(seq, () => {
        if (followEnabled || isLayoutCollapsed(timeline) || hasActiveUpIntent()) return;
        // Settle only if browser lagged applying this single jump; never chase new growth when Follow is OFF.
        if (readScrollTop(timeline) < metrics.targetTop - subpixelEpsilon) {
          let postTop;
          programmaticDepth += 1;
          try {
            postTop = applyInstantScrollTop(metrics.targetTop);
          } finally {
            programmaticDepth = Math.max(0, programmaticDepth - 1);
          }
          lastObservedScrollTop = postTop;
          lastObservedMaxScroll = readMaxScroll(timeline);
          syncJumpButton(postTop);
        }
      });
    };

    const setFollowEnabled = (enabled) => {
      if (destroyed) return;
      const next = Boolean(enabled);
      followEnabled = next;
      storageSet(storage, storageKey, next ? 'on' : 'off');
      lastUserIntent = null;
      if (next) {
        pinned = true;
        pinToBottom();
      } else {
        pinned = false;
        cancelPendingProgrammatic();
        syncJumpButton();
        syncFollowControls();
      }
    };

    const resumePinning = () => {
      if (destroyed || !followEnabled) return;
      lastUserIntent = null;
      pinned = true;
      pinToBottom();
    };

    const toggleFollow = () => {
      if (destroyed) return;
      if (!followEnabled) {
        setFollowEnabled(true);
        return;
      }
      if (!pinned) {
        resumePinning();
        return;
      }
      setFollowEnabled(false);
    };

    const onMessageSent = () => {
      if (destroyed || !followEnabled) return;
      resumePinning();
    };

    const observeTargets = () => {
      if (!resizeObserver || !timeline || destroyed) return;
      try {
        resizeObserver.disconnect();
        resizeObserver.observe(timeline);
        const kids = timeline.children;
        if (kids && kids.length > 0) {
          for (let i = 0; i < kids.length; i += 1) {
            if (kids[i]?.nodeType === 1) resizeObserver.observe(kids[i]);
          }
        }
      } catch {
        // Ignore detached or mock DOM ResizeObserver failures.
      }
    };

    const handleContainerOrContentResize = () => {
      if (destroyed || !timeline || isLayoutCollapsed(timeline)) return;
      const curMax = readMaxScroll(timeline);
      if (followEnabled && pinned) {
        if (hasActiveUpIntent()) return;
        if (distanceFromBottom(timeline) > subpixelEpsilon || curMax !== lastObservedMaxScroll) {
          pinToBottom();
        }
        return;
      }
      lastObservedMaxScroll = curMax;
      lastObservedScrollTop = readScrollTop(timeline);
      if (followEnabled && !pinned && !hasActiveUpIntent() && curMax <= 0) {
        pinned = true;
      }
      syncJumpButton();
      syncFollowControls();
    };

    const onLayoutChange = () => {
      if (destroyed || !timeline) return;
      handleContainerOrContentResize();
      if (followEnabled && pinned && typeof requestRaf === 'function') {
        requestRaf(() => {
          if (!destroyed && followEnabled && pinned) {
            handleContainerOrContentResize();
          }
        });
      }
    };

    const updateTimelineDom = (mutateFn) => {
      if (!timeline) {
        if (typeof mutateFn === 'function') mutateFn();
        return;
      }
      const shouldPin = shouldAutoFollow();
      const prevScrollTop = readScrollTop(timeline);
      const prevMaxScroll = lastObservedMaxScroll;
      let res;
      programmaticDepth += 1;
      try {
        res = typeof mutateFn === 'function' ? mutateFn() : null;
      } finally {
        programmaticDepth = Math.max(0, programmaticDepth - 1);
      }

      observeTargets();

      if (res && res.empty) {
        const curMax = readMaxScroll(timeline);
        if (curMax === 0) {
          programmaticDepth += 1;
          try {
            applyInstantScrollTop(0);
          } finally {
            programmaticDepth = Math.max(0, programmaticDepth - 1);
          }
        }
        lastObservedScrollTop = readScrollTop(timeline);
        lastObservedMaxScroll = curMax;
        syncJumpButton();
        syncFollowControls();
        return;
      }

      if (shouldPin) {
        pinToBottom();
        return;
      }

      const maxScroll = readMaxScroll(timeline);
      const clamped = Math.min(prevScrollTop, maxScroll);
      restoreScrollTop(clamped);
      const contentShrank = maxScroll < prevMaxScroll - subpixelEpsilon;
      if (
        followEnabled &&
        !hasActiveUpIntent() &&
        (maxScroll <= 0 || (contentShrank && isNearBottom(clamped)))
      ) {
        pinned = true;
        syncJumpButton(clamped);
        syncFollowControls();
      }
    };

    const scrollBy = (delta) => {
      if (destroyed || !timeline) return;
      const numericDelta = Number(delta) || 0;
      const maxScroll = readMaxScroll(timeline);
      const nextTop = Math.max(0, Math.min(maxScroll, readScrollTop(timeline) + numericDelta));
      cancelPendingTimers();
      let postTop;
      programmaticDepth += 1;
      try {
        postTop = applyInstantScrollTop(nextTop);
      } finally {
        programmaticDepth = Math.max(0, programmaticDepth - 1);
      }
      const seq = ++programmaticSeq;
      lastObservedScrollTop = postTop;
      lastObservedMaxScroll = maxScroll;
      let scrollDir = 'unknown';
      if (numericDelta < 0) scrollDir = 'up';
      else if (numericDelta > 0) scrollDir = 'down';
      lastUserIntent = {
        kind: 'key',
        direction: scrollDir,
        at: now(),
      };
      pendingProgrammatic = {
        seq,
        kind: 'restore',
        targetTop: nextTop,
        postScrollTop: postTop,
        maxScroll,
        expiresAt: now() + programmaticWindowMs,
      };
      if (followEnabled) {
        const near = isNearBottom(nextTop);
        if (numericDelta < 0 && !near) {
          pinned = false;
        } else if (near && (numericDelta > 0 || maxScroll <= 0)) {
          pinned = true;
        } else if (!near) {
          pinned = false;
        }
      } else {
        pinned = false;
      }
      syncJumpButton(nextTop);
      syncFollowControls();
      scheduleSettle(seq, null);
    };

    const handleScroll = () => {
      if (destroyed || !timeline) return;
      if (programmaticDepth > 0) return;
      if (isLayoutCollapsed(timeline)) return;

      const curTop = readScrollTop(timeline);
      const curMax = readMaxScroll(timeline);
      const curDist = Math.max(0, curMax - curTop);
      const ts = now();

      if (pendingProgrammatic && ts > pendingProgrammatic.expiresAt) {
        pendingProgrammatic = null;
      }

      const activeUserIntent =
        lastUserIntent && ts - lastUserIntent.at <= userIntentWindowMs ? lastUserIntent : null;
      const userIntendsUp = Boolean(activeUserIntent && activeUserIntent.direction === 'up');

      if (!followEnabled) {
        if (
          pendingProgrammatic &&
          Math.abs(curTop - pendingProgrammatic.targetTop) <= subpixelEpsilon
        ) {
          pendingProgrammatic = null;
        }
        lastObservedScrollTop = curTop;
        lastObservedMaxScroll = curMax;
        syncJumpButton(curTop);
        return;
      }

      if (!pinned) {
        if (
          pendingProgrammatic &&
          pendingProgrammatic.kind === 'restore' &&
          Math.abs(curTop - pendingProgrammatic.targetTop) <= subpixelEpsilon
        ) {
          lastObservedScrollTop = curTop;
          lastObservedMaxScroll = curMax;
          syncJumpButton(curTop);
          return;
        }
        const movedUp = curTop < lastObservedScrollTop - subpixelEpsilon;
        const movedDown = curTop > lastObservedScrollTop + subpixelEpsilon;
        lastObservedScrollTop = curTop;
        lastObservedMaxScroll = curMax;
        if (curMax <= 0) {
          pinned = true;
          cancelPendingProgrammatic();
          syncJumpButton(curTop);
          syncFollowControls();
          return;
        }
        if (
          isNearBottom(curTop) &&
          (movedDown || (!movedUp && !userIntendsUp && (curDist <= subpixelEpsilon || !activeUserIntent)))
        ) {
          pinned = true;
          lastUserIntent = null;
          cancelPendingProgrammatic();
          syncJumpButton(curTop);
          syncFollowControls();
          return;
        }
        syncJumpButton(curTop);
        return;
      }

      const threshold = nearBottomThreshold(curMax);
      if (curDist < threshold) {
        if (
          pendingProgrammatic &&
          pendingProgrammatic.kind === 'pin' &&
          Math.abs(curTop - pendingProgrammatic.targetTop) <= subpixelEpsilon
        ) {
          pendingProgrammatic = null;
        }
        lastObservedScrollTop = curTop;
        lastObservedMaxScroll = curMax;
        syncJumpButton(curTop);
        return;
      }

      const movedUpFromObserved = curTop < lastObservedScrollTop - subpixelEpsilon;
      const maxScrollGrew = curMax > lastObservedMaxScroll + subpixelEpsilon;
      const isDomGrowth = !userIntendsUp && !movedUpFromObserved && maxScrollGrew;

      const isProgrammaticPinSettle = Boolean(
        pendingProgrammatic &&
          pendingProgrammatic.kind === 'pin' &&
          !userIntendsUp &&
          !movedUpFromObserved &&
          (Math.abs(curTop - pendingProgrammatic.targetTop) <= subpixelEpsilon ||
            Math.abs(curTop - pendingProgrammatic.postScrollTop) <= subpixelEpsilon ||
            (pendingProgrammatic.postScrollTop < pendingProgrammatic.targetTop - subpixelEpsilon &&
              curTop >= pendingProgrammatic.postScrollTop - subpixelEpsilon &&
              curTop <= pendingProgrammatic.targetTop + subpixelEpsilon)),
      );

      if (isDomGrowth || isProgrammaticPinSettle) {
        pinToBottom();
        return;
      }

      pinned = false;
      cancelPendingProgrammatic();
      lastObservedScrollTop = curTop;
      lastObservedMaxScroll = curMax;
      syncJumpButton(curTop);
      syncFollowControls();
    };

    const onWheel = (ev) => {
      if (destroyed || !timeline || !ev) return;
      const dy = Number(ev.deltaY) || 0;
      const dx = Number(ev.deltaX) || 0;
      if (dy === 0 || Math.abs(dy) < Math.abs(dx)) return;
      const curMax = readMaxScroll(timeline);
      if (dy < 0) {
        lastUserIntent = { kind: 'wheel', direction: 'up', at: now() };
        if (followEnabled && pinned && curMax > 0) {
          pinned = false;
          cancelPendingProgrammatic();
          syncJumpButton();
          syncFollowControls();
        }
      } else {
        lastUserIntent = { kind: 'wheel', direction: 'down', at: now() };
        if (followEnabled && !pinned && isNearBottom()) {
          pinned = true;
          cancelPendingProgrammatic();
          syncJumpButton();
          syncFollowControls();
        }
      }
    };

    const onTouchStart = (ev) => {
      if (destroyed || !timeline) return;
      const y = ev?.touches?.[0]?.clientY;
      touchStartY = typeof y === 'number' ? y : null;
      lastUserIntent = { kind: 'touch', direction: 'unknown', at: now() };
    };

    const onTouchMove = (ev) => {
      if (destroyed || !timeline) return;
      const y = ev?.touches?.[0]?.clientY;
      if (typeof y === 'number' && touchStartY !== null) {
        const dy = y - touchStartY;
        if (dy > 4) {
          touchStartY = y;
          lastUserIntent = { kind: 'touch', direction: 'up', at: now() };
          if (followEnabled && pinned && readMaxScroll(timeline) > 0) {
            pinned = false;
            cancelPendingProgrammatic();
            syncJumpButton();
            syncFollowControls();
          }
        } else if (dy < -4) {
          touchStartY = y;
          lastUserIntent = { kind: 'touch', direction: 'down', at: now() };
          if (followEnabled && !pinned && isNearBottom()) {
            pinned = true;
            cancelPendingProgrammatic();
            syncJumpButton();
            syncFollowControls();
          }
        }
      } else {
        lastUserIntent = { kind: 'touch', direction: 'unknown', at: now() };
      }
    };

    const onTouchEnd = () => {
      touchStartY = null;
    };

    const onPointerDown = () => {
      if (destroyed || !timeline) return;
      lastUserIntent = { kind: 'pointer', direction: 'unknown', at: now() };
    };

    const onTimelineKeyDown = (ev) => {
      if (destroyed || !timeline || !ev) return;
      const key = ev.key;
      const curMax = readMaxScroll(timeline);
      if (key === 'PageUp' || key === 'ArrowUp' || key === 'Home' || (key === ' ' && ev.shiftKey)) {
        lastUserIntent = { kind: 'key', direction: 'up', at: now() };
        if (followEnabled && pinned && curMax > 0) {
          pinned = false;
          cancelPendingProgrammatic();
          syncJumpButton();
          syncFollowControls();
        }
      } else if (
        key === 'PageDown' ||
        key === 'ArrowDown' ||
        key === 'End' ||
        (key === ' ' && !ev.shiftKey)
      ) {
        lastUserIntent = { kind: 'key', direction: 'down', at: now() };
        if (followEnabled && !pinned && isNearBottom()) {
          pinned = true;
          cancelPendingProgrammatic();
          syncJumpButton();
          syncFollowControls();
        }
      }
    };

    const onWindowResize = () => {
      handleContainerOrContentResize();
    };

    if (timeline && typeof timeline.addEventListener === 'function') {
      timeline.addEventListener('scroll', handleScroll, { passive: true });
      timeline.addEventListener('wheel', onWheel, { passive: true });
      timeline.addEventListener('touchstart', onTouchStart, { passive: true });
      timeline.addEventListener('touchmove', onTouchMove, { passive: true });
      timeline.addEventListener('touchend', onTouchEnd, { passive: true });
      timeline.addEventListener('pointerdown', onPointerDown, { passive: true });
      timeline.addEventListener('mousedown', onPointerDown, { passive: true });
      timeline.addEventListener('keydown', onTimelineKeyDown);
    }
    if (jumpBtn && typeof jumpBtn.addEventListener === 'function') {
      jumpBtn.addEventListener('click', jumpToLatest);
    }
    if (followBtn && typeof followBtn.addEventListener === 'function') {
      followBtn.addEventListener('click', toggleFollow);
    }
    if (win && typeof win.addEventListener === 'function') {
      win.addEventListener('resize', onWindowResize, { passive: true });
    }

    const ResizeObs = resolveConstructor(
      opts.ResizeObserver,
      win,
      'ResizeObserver',
      typeof ResizeObserver === 'function' ? ResizeObserver : null,
    );
    if (typeof ResizeObs === 'function' && timeline) {
      try {
        resizeObserver = new ResizeObs(() => {
          handleContainerOrContentResize();
        });
        observeTargets();
      } catch {
        resizeObserver = null;
      }
    }

    syncFollowControls();
    syncJumpButton();

    const destroy = () => {
      if (destroyed) return;
      destroyed = true;
      cancelPendingProgrammatic();
      if (resizeObserver) {
        try {
          resizeObserver.disconnect();
        } catch {
          // Ignore ResizeObserver cleanup errors.
        }
        resizeObserver = null;
      }
      if (timeline && typeof timeline.removeEventListener === 'function') {
        timeline.removeEventListener('scroll', handleScroll);
        timeline.removeEventListener('wheel', onWheel);
        timeline.removeEventListener('touchstart', onTouchStart);
        timeline.removeEventListener('touchmove', onTouchMove);
        timeline.removeEventListener('touchend', onTouchEnd);
        timeline.removeEventListener('pointerdown', onPointerDown);
        timeline.removeEventListener('mousedown', onPointerDown);
        timeline.removeEventListener('keydown', onTimelineKeyDown);
      }
      if (jumpBtn && typeof jumpBtn.removeEventListener === 'function') {
        jumpBtn.removeEventListener('click', jumpToLatest);
      }
      if (followBtn && typeof followBtn.removeEventListener === 'function') {
        followBtn.removeEventListener('click', toggleFollow);
      }
      if (win && typeof win.removeEventListener === 'function') {
        win.removeEventListener('resize', onWindowResize);
      }
    };

    return {
      getState: () => ({ followEnabled, pinned, mode: getMode() }),
      isFollowEnabled: () => followEnabled,
      isPinned: () => pinned,
      shouldAutoFollow,
      isNearBottom,
      setFollowEnabled,
      toggleFollow,
      resumePinning,
      jumpToLatest,
      pinToBottom,
      restoreScrollTop,
      updateTimelineDom,
      scrollBy,
      onMessageSent,
      onContentResize: handleContainerOrContentResize,
      onLayoutChange,
      syncUI: () => {
        syncFollowControls();
        syncJumpButton();
      },
      destroy,
    };
  };

  if (typeof window !== 'undefined') {
    window.qmDeskScrollFollow = Object.freeze({
      FOLLOW_SCROLL_KEY,
      normalizeFollowScroll,
      loadFollowScrollPreference,
      createScrollFollowController,
    });
  }

  const loadDraftState = () => {
    const raw = storageGet(window.localStorage, DRAFT_KEY);
    if (!raw) {
      return { text: '', pendingInputId: '', pendingText: '', pendingSig: '' };
    }
    try {
      const parsed = JSON.parse(raw);
      return {
        text: typeof parsed.text === 'string' ? parsed.text : '',
        pendingInputId: typeof parsed.pendingInputId === 'string' ? parsed.pendingInputId : '',
        pendingText: typeof parsed.pendingText === 'string' ? parsed.pendingText : '',
        pendingSig: typeof parsed.pendingSig === 'string' ? parsed.pendingSig : '',
      };
    } catch {
      return { text: '', pendingInputId: '', pendingText: '', pendingSig: '' };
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
        pendingSig: draft.pendingSig || '',
      }),
    );
  };

  const el = (tag, className, text) => {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  };

  const FENCE_OPEN_RE = /^[ ]{0,3}(`{3,}|~{3,})([^\n]*)$/;
  const TOOL_CALL_LINE_RE = /^\[tool call: [^\r\n]*\]$/;

  const matchFenceLine = (line) => {
    const m = FENCE_OPEN_RE.exec(line);
    if (!m) return null;
    const fence = m[1];
    if (fence[0] === '`' && m[2].includes('`')) return null;
    return { ch: fence[0], len: fence.length };
  };

  const isClosingFenceLine = (line, ch, minLen) => {
    const trimmed = line.replace(/^[ ]{0,3}/, '').replace(/[ \t]*$/, '');
    if (trimmed.length < minLen) return false;
    for (let i = 0; i < trimmed.length; i += 1) {
      if (trimmed[i] !== ch) return false;
    }
    return true;
  };

  const stripDaemonToolCallLines = (raw) => {
    if (typeof raw !== 'string' || !raw.includes('[tool call: ')) return raw || '';
    const lines = raw.split('\n');
    const kept = [];
    let fence = null;
    let strippedAny = false;
    for (const rawLine of lines) {
      const line = rawLine.endsWith('\r') ? rawLine.slice(0, -1) : rawLine;
      if (fence) {
        kept.push(rawLine);
        if (isClosingFenceLine(line, fence.ch, fence.len)) {
          fence = null;
        }
        continue;
      }
      const opened = matchFenceLine(line);
      if (opened) {
        fence = opened;
        kept.push(rawLine);
        continue;
      }
      if (TOOL_CALL_LINE_RE.test(line)) {
        strippedAny = true;
        continue;
      }
      kept.push(rawLine);
    }
    if (!strippedAny) return raw;
    let start = 0;
    let end = kept.length;
    while (start < end && kept[start].replace(/\r$/, '') === '') start += 1;
    while (end > start && kept[end - 1].replace(/\r$/, '') === '') end -= 1;
    return kept.slice(start, end).join('\n');
  };

  const visibleAssistantText = (seg, responsesOnly) => {
    const raw = typeof seg?.text === 'string' ? seg.text : '';
    return responsesOnly ? stripDaemonToolCallLines(raw) : raw;
  };

  const hasVisibleTextSegment = (seg, responsesOnly) => {
    if (!seg || seg.kind !== 'text' || typeof seg.text !== 'string') return false;
    if (!responsesOnly) return Boolean(seg.text);
    return visibleAssistantText(seg, true).trim().length > 0;
  };

  const isHiddenActivityEvent = (ev) =>
    Boolean(
      ev &&
        (ev.kind === 'assistant_thinking_delta' ||
          ev.kind === 'tool_start' ||
          ev.kind === 'tool_update' ||
          ev.kind === 'tool_end'),
    );

  const buildWorkingIndicatorBubble = () => {
    const working = el('div', 'msg-bubble msg-working');
    working.setAttribute('data-desk-working', 'true');
    working.setAttribute('role', 'status');
    working.setAttribute('aria-live', 'polite');
    const dot = el('span', 'working-dot');
    dot.setAttribute('aria-hidden', 'true');
    working.appendChild(dot);
    working.appendChild(el('span', 'working-label', 'Working…'));
    return working;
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

  const inputStateRank = (raw) => {
    switch (raw) {
      case 'admitted':
        return 1;
      case 'inflight':
        return 2;
      case 'accepted':
        return 3;
      case 'uncertain':
        return 4;
      case 'completed':
      case 'rejected':
      case 'reconciled':
        return 5;
      default:
        return 0;
    }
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

  const firstText = (...vals) => {
    for (const v of vals) {
      if (typeof v === 'string') {
        const trimmed = v.trim();
        if (trimmed) return trimmed;
      }
    }
    return '';
  };

  const isResultRefKind = (kind) =>
    kind === 'delegation_done' ||
    kind === 'delegation_failed' ||
    kind === 'delegation_blocked' ||
    kind === 'delegation_needs_tj';

  const isActionableHandoffRef = (ref) =>
    Boolean(ref && typeof ref === 'object' && firstText(ref.id) && isResultRefKind(ref.kind));

  const TERMINAL_DELEGATION_BADGES = Object.assign(Object.create(null), {
    done: { label: 'done', tone: 'ok' },
    blocked: { label: 'blocked', tone: 'crit' },
    needs_tj: { label: 'needs_tj', tone: 'high' },
    canceled: { label: 'canceled', tone: 'crit' },
    failed: { label: 'failed', tone: 'crit' },
  });

  const KIND_DELEGATION_BADGES = Object.assign(Object.create(null), {
    delegation_done: { label: 'done', tone: 'ok' },
    delegation_blocked: { label: 'blocked', tone: 'crit' },
    delegation_needs_tj: { label: 'needs_tj', tone: 'high' },
    delegation_failed: { label: 'failed', tone: 'crit' },
  });

  const DELEGATION_FALLBACK_TITLES = Object.assign(Object.create(null), {
    done: 'Delegation completed',
    blocked: 'Delegation blocked',
    needs_tj: 'Delegation needs decision',
    canceled: 'Delegation canceled',
    failed: 'Delegation failed',
  });

  const isTerminalDelegationState = (raw) =>
    Boolean(TERMINAL_DELEGATION_BADGES[firstText(raw).toLowerCase()]);

  const mapDelegationResultBadge = (kind, rawState) =>
    TERMINAL_DELEGATION_BADGES[firstText(rawState).toLowerCase()] ||
    KIND_DELEGATION_BADGES[kind] || { label: kind || 'result', tone: 'med' };

  const fallbackDelegationResultTitle = (kind, label) =>
    DELEGATION_FALLBACK_TITLES[label] ||
    (kind === 'delegation_done' ? 'Delegation completed' : 'Delegation failed');

  const resolveDelegationDisplay = (ref, meta) => {
    const id = firstText(ref?.id);
    const refState = isTerminalDelegationState(ref?.state) ? ref.state : '';
    const metaState = isTerminalDelegationState(meta?.state) ? meta.state : '';
    const badge = mapDelegationResultBadge(ref?.kind, firstText(refState, metaState));
    const bead = firstText(ref?.bead, ref?.subject, meta?.bead);
    let title = firstText(ref?.title, ref?.goal, meta?.title);
    let summary = firstText(ref?.summary, meta?.summary);
    let errText = firstText(ref?.error, meta?.error);
    const hasCopy = Boolean(title || summary || errText);

    if (errText === summary) errText = '';
    if (!title) {
      if (summary) {
        title = summary;
        summary = '';
      } else if (errText) {
        title = errText;
        errText = '';
      } else {
        title = fallbackDelegationResultTitle(ref?.kind, badge.label);
      }
    }
    if (summary === title) summary = '';
    if (errText === title || errText === summary) errText = '';

    const staleState = Boolean(meta?.state) && !isTerminalDelegationState(meta.state);
    return {
      id,
      kind: ref?.kind || '',
      badge,
      bead,
      title,
      summary,
      error: errText,
      needsMetaRefresh: (Boolean(id) && !hasCopy) || staleState,
    };
  };

  const findFirstDescendantByClass = (root, cls) => {
    if (!root?.childNodes) return null;
    for (const child of root.childNodes) {
      if (child?.classList?.contains?.(cls)) return child;
      const nested = findFirstDescendantByClass(child, cls);
      if (nested) return nested;
    }
    return null;
  };

  const findDescendantsByAttr = (root, attr, out = []) => {
    if (!root?.childNodes) return out;
    for (const child of root.childNodes) {
      if (typeof child?.getAttribute === 'function' && child.getAttribute(attr)) {
        out.push(child);
      }
      findDescendantsByAttr(child, attr, out);
    }
    return out;
  };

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
    if (!shell) return { ensureDeskVisible() {}, onDeskVisible() {}, onLayoutChange() {}, sidebar: null };

    const mobileTabs = document.querySelectorAll('[data-tab-target]');
    const layoutBtns = document.querySelectorAll('[data-layout-mode]');
    const deskVisibleListeners = [];
    const layoutChangeListeners = [];
    const notifyDeskVisible = () => {
      for (const fn of deskVisibleListeners) {
        try {
          fn();
        } catch {
          // Ignore layout listener failures.
        }
      }
    };
    const notifyLayoutChange = () => {
      for (const fn of layoutChangeListeners) {
        try {
          fn();
        } catch {
          // Ignore layout listener failures.
        }
      }
    };
    const hashToTab = {
      '#desk': 'desk',
      '#activity': 'inbox',
      '#prompts': 'inbox',
      '#questions': 'inbox',
      '#parked': 'inbox',
      '#plans': 'inbox',
      '#proposals': 'inbox',
      '#ready': 'inbox',
      '#delegations': 'fleet',
      '#in-progress': 'fleet',
      '#stale-triage': 'fleet',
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
      if (tab === 'desk') notifyDeskVisible();
    };

    const getLayout = () => shell.getAttribute('data-layout') || 'split';

    const setLayout = (rawMode) => {
      const mode = rawMode === 'split' || rawMode === 'chat' || rawMode === 'inbox' ? rawMode : 'split';
      shell.setAttribute('data-layout', mode);
      storageSet(window.localStorage, LAYOUT_KEY, mode);
      for (const btn of layoutBtns) {
        const active = btn.getAttribute('data-layout-mode') === mode;
        btn.classList.toggle('active', active);
        btn.setAttribute('aria-pressed', active ? 'true' : 'false');
      }
      if (mode !== 'inbox') notifyDeskVisible();
      notifyLayoutChange();
    };

    for (const btn of mobileTabs) {
      btn.addEventListener('click', () => setTab(btn.getAttribute('data-tab-target')));
    }
    for (const btn of layoutBtns) {
      btn.addEventListener('click', () => setLayout(btn.getAttribute('data-layout-mode')));
    }

    setLayout(storageGet(window.localStorage, LAYOUT_KEY) || 'split');
    const initialHashTab = hashToTab[window.location.hash];
    const savedTab = storageGet(window.sessionStorage, TAB_KEY);
    const activity = document.getElementById('activity');
    const defaultTab = activity ? 'inbox' : shell.getAttribute('data-default-tab') || 'inbox';
    const syncActivityNavigation = () => {
      const hash = window.location.hash;
      if (!activity || (hash !== '#activity' && !hash.startsWith('#run-') && hash !== '#parked' && hash !== '#delegations-pending' && (hash || activity.dataset.scope === 'all'))) return false;
      setTab('inbox');
      if (getLayout() === 'chat') setLayout('inbox');
      return true;
    };
    if (!syncActivityNavigation()) setTab(initialHashTab || (activity && savedTab === 'fleet' ? 'inbox' : savedTab) || defaultTab);
    if (activity) {
      window.addEventListener('hashchange', syncActivityNavigation);
      // Selecting Desk doesn't change the URL. A second tap on the current
      // Activity shortcut must show its pane even without a hashchange.
      for (const link of document.querySelectorAll('a[href$="#activity"]')) {
        link.addEventListener('click', event => {
          if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
          if (link.href === window.location.href) syncActivityNavigation();
        });
      }
    }

    const sidebarApi = window.qmDeskSidebar;
    const sidebar =
      sidebarApi && typeof sidebarApi.createSidebarController === 'function'
        ? sidebarApi.createSidebarController({
            window,
            document,
            storage: window.localStorage,
            setTab,
            setLayout,
            getLayout,
            onLayoutChange: notifyLayoutChange,
          })
        : null;

    if (!sidebar) {
      for (const link of document.querySelectorAll('.qm-sidebar-nav a[href^="#"], .badges a[href^="#"]')) {
        link.addEventListener('click', () => {
          const href = link.getAttribute('href');
          if (href && hashToTab[href]) setTab(hashToTab[href]);
        });
      }
      window.addEventListener('hashchange', () => {
        const mapped = hashToTab[window.location.hash];
        if (mapped) setTab(mapped);
      });
    }

    const ensureDeskVisible = () => {
      setTab('desk');
      if (shell.getAttribute('data-layout') === 'inbox') {
        setLayout('split');
      }
    };

    return {
      ensureDeskVisible,
      onDeskVisible(fn) {
        if (typeof fn === 'function') deskVisibleListeners.push(fn);
      },
      onLayoutChange(fn) {
        if (typeof fn === 'function') layoutChangeListeners.push(fn);
      },
      sidebar,
    };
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

  const initDeskChat = (shellControls) => {
    const panel = document.getElementById('desk-panel');
    if (!panel) return;

    const clientId = getClientId();
    const draft = loadDraftState();

    const dom = {
      headerDot: document.getElementById('qm-desk-dot'),
      headerPill: document.getElementById('qm-desk-pill'),
      headerPillState: document.getElementById('qm-desk-pill-state'),
      inProgressPill: document.getElementById('qm-in-progress-pill'),
      inProgressCount: document.getElementById('qm-in-progress-count'),
      inProgressHeadCount: document.getElementById('in-progress-head-count'),
      inProgressList: document.getElementById('in-progress-list'),
      catchupHeadline: document.getElementById('catchup-headline'),
      catchupActions: document.getElementById('catchup-actions'),
      catchupDecided: document.getElementById('catchup-decided'),
      catchupChanges: document.getElementById('catchup-changes'),
      catchupClear: document.getElementById('catchup-clear'),
      catchupRunning: document.getElementById('catchup-running'),
      stalePill: document.getElementById('qm-stale-pill'),
      staleCount: document.getElementById('qm-stale-count'),
      staleHeadCount: document.getElementById('stale-triage-head-count'),
      staleList: document.getElementById('stale-triage-list'),
      delegationsPill: document.getElementById('qm-delegations-pill'),
      delegationsCount: document.getElementById('qm-delegations-count'),
      delegationsHeadCount: document.getElementById('delegations-head-count'),
      delegationsSummary: document.getElementById('delegations-summary'),
      delegationsPending: document.getElementById('delegations-pending'),
      delegationsList: document.getElementById('delegations-list'),
      fleetPill: document.getElementById('qm-fleet-pill'),
      fleetCount: document.getElementById('qm-fleet-count'),
      fleetHeadCount: document.getElementById('fleet-head-count'),
      fleetSummary: document.getElementById('fleet-summary'),
      fleetList: document.getElementById('fleet-list'),
      mobileFleetBadge: document.getElementById('qm-mobile-fleet-badge'),
      statusTag: document.getElementById('desk-status-tag'),
      sessionTag: document.getElementById('desk-session-tag'),
      formatMdBtn: document.getElementById('desk-format-md-btn'),
      formatRawBtn: document.getElementById('desk-format-raw-btn'),
      activityAllBtn: document.getElementById('desk-activity-all-btn'),
      activityResponsesBtn: document.getElementById('desk-activity-responses-btn'),
      followBtn: document.getElementById('desk-follow-btn'),
      rotateBtn: document.getElementById('desk-rotate-btn'),
      reconnectBtn: document.getElementById('desk-reconnect-btn'),
      banners: document.getElementById('desk-banners'),
      timeline: document.getElementById('desk-timeline'),
      jumpBtn: document.getElementById('desk-jump-latest'),
      form: document.getElementById('desk-composer'),
      attachPreview: document.getElementById('desk-attachments-preview'),
      attachInput: document.getElementById('desk-attach-input'),
      attachBtn: document.getElementById('desk-attach-btn'),
      input: document.getElementById('desk-input'),
      sendBtn: document.getElementById('desk-send-btn'),
      statusText: document.getElementById('desk-composer-status'),
      draftMeta: document.getElementById('desk-draft-meta'),
    };

    const filtersApi = window.qmDeskFilters;
    const autonomyApi = window.qmDeskAutonomyMenu;
    const triageApi = window.qmDeskTriageActions;
    const taskLinksApi = window.qmDeskTaskLinks;
    const attachmentsApi = window.qmDeskAttachments;
    let autonomyMenu = null;
    let triageActions = null;
    let taskLinkResolver = null;
    let attachmentsCtrl = null;
    const userBubbleText = new WeakMap();
    const ackBtnOrigLabel = new WeakMap();

    const kbApi = window.qmDeskKeybinds;
    const initialKeybindMode =
      kbApi && typeof kbApi.loadKeybindMode === 'function'
        ? kbApi.loadKeybindMode(window.localStorage)
        : 'emacs';
    const keybindEngine =
      kbApi && typeof kbApi.createKeybindEngine === 'function'
        ? kbApi.createKeybindEngine({
            mode: initialKeybindMode,
            initialValue: draft.text || '',
          })
        : null;

    const ensureKeybindControls = () => {
      let emacsBtn = document.getElementById('desk-keybind-emacs-btn');
      let vimBtn = document.getElementById('desk-keybind-vim-btn');
      let stdBtn = document.getElementById('desk-keybind-standard-btn');
      if (!emacsBtn && !vimBtn && !stdBtn) {
        const headActions = findFirstDescendantByClass(panel, 'desk-head-actions');
        if (headActions) {
          const seg = el('div', 'desk-seg desk-keybind-seg');
          seg.id = 'desk-keybind-seg';
          seg.setAttribute('role', 'group');
          seg.setAttribute('aria-label', 'Editor keybindings');

          const mkModeBtn = (id, modeKey, label, title, isDefault) => {
            const btn = el('button', isDefault ? 'desk-seg-btn active' : 'desk-seg-btn', label);
            btn.type = 'button';
            btn.id = id;
            btn.setAttribute('data-desk-keybind', modeKey);
            btn.setAttribute('aria-pressed', isDefault ? 'true' : 'false');
            btn.setAttribute('title', title);
            return btn;
          };

          emacsBtn = mkModeBtn(
            'desk-keybind-emacs-btn',
            'emacs',
            'Emacs',
            'Emacs composer keybindings (default: Ctrl-A/E/B/F/P/N/K/U/W/Y/D/H/T, Alt-B/F/D)',
            true,
          );
          vimBtn = mkModeBtn(
            'desk-keybind-vim-btn',
            'vim',
            'Vim',
            'Vim modal composer editing (opt-in: Esc/Ctrl-[ for NORMAL, Cmd/Ctrl+Enter to send)',
            false,
          );
          stdBtn = mkModeBtn(
            'desk-keybind-standard-btn',
            'standard',
            'Standard',
            'Standard browser text editing (opt-in)',
            false,
          );
          seg.appendChild(emacsBtn);
          seg.appendChild(vimBtn);
          seg.appendChild(stdBtn);

          if (
            dom.rotateBtn &&
            typeof headActions.insertBefore === 'function' &&
            dom.rotateBtn.parentNode === headActions
          ) {
            headActions.insertBefore(seg, dom.rotateBtn);
          } else {
            headActions.appendChild(seg);
          }
        }
      }

      let vimBadge = document.getElementById('desk-vim-badge');
      if (!vimBadge && dom.form) {
        const composerStatus = findFirstDescendantByClass(dom.form, 'composer-status');
        if (composerStatus) {
          vimBadge = el('span', 'tag mono desk-vim-badge hidden', 'INSERT');
          vimBadge.id = 'desk-vim-badge';
          vimBadge.setAttribute('role', 'status');
          vimBadge.setAttribute('aria-live', 'polite');
          vimBadge.setAttribute('data-vim-mode', '');
          if (
            dom.statusText &&
            typeof composerStatus.insertBefore === 'function' &&
            dom.statusText.parentNode === composerStatus
          ) {
            composerStatus.insertBefore(vimBadge, dom.statusText);
          } else {
            composerStatus.appendChild(vimBadge);
          }
        }
      }

      return { stdBtn, emacsBtn, vimBtn, vimBadge };
    };

    const kbControls = ensureKeybindControls();
    dom.keybindStdBtn = kbControls.stdBtn;
    dom.keybindEmacsBtn = kbControls.emacsBtn;
    dom.keybindVimBtn = kbControls.vimBtn;
    dom.vimBadge = kbControls.vimBadge;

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
      activeInputId: '',
      items: [],
      inputsById: Object.create(null),
      pendingEchoes: new Set(),
      turnsById: Object.create(null),
      uncertain: [],
      handoffRefs: [],
      handoffOverflow: 0,
      ssrHandoffRefs: [],
      delegationsById: Object.create(null),
      activeDelegationsCount: 0,
      inboxMetaSeq: 0,
      deskJSONETag: '',
      lastDeskJSONRaw: '',
      catchupHydrated: false,
      lastLiveResults: null,
      inflightMetaPromise: null,
      sectionStore: Object.create(null),
      sectionLimits: Object.create(null),
      pendingOverflowReconcile: false,
      ackedIds: Object.create(null),
      liveAckedIds: Object.create(null),
      optimisticAckedIds: Object.create(null),
      expandedHandoffs: Object.create(null),
      renderedPendingSig: null,
      pendingAckError: '',
      pendingAckErrorSeq: 0,
      ackEventSeq: 0,
      pendingListScrollTop: 0,
      openThinking: Object.create(null),
      expandedRows:
        filtersApi && typeof filtersApi.loadExpandedRows === 'function'
          ? filtersApi.loadExpandedRows(window.sessionStorage)
          : new Set(),
      filterControllers: Object.create(null),
      renderMarkdown: loadMarkdownPreference(),
      responsesOnly: loadResponsesOnlyPreference(),
      keybindMode: initialKeybindMode,
      textBubbleRefs: [],
      renderedTurnIds: Object.create(null),
      sending: false,
      rotating: false,
      abortCtrl: null,
      reconnectTimer: null,
      backoffMs: 1500,
    };

    const scrollFollow = createScrollFollowController({
      timeline: dom.timeline,
      jumpBtn: dom.jumpBtn,
      followBtn: dom.followBtn,
      storage: window.localStorage,
      storageKey: FOLLOW_SCROLL_KEY,
    });
    shellControls?.onDeskVisible?.(() => scrollFollow.onLayoutChange());
    shellControls?.onLayoutChange?.(() => scrollFollow.onLayoutChange());

    if (dom.input && draft.text) {
      dom.input.value = draft.text;
    }

    const readComposerBuffer = () => {
      if (!dom.input) return { value: '', selectionStart: 0, selectionEnd: 0 };
      const value = String(dom.input.value ?? '');
      const start =
        typeof dom.input.selectionStart === 'number' ? dom.input.selectionStart : value.length;
      const end = typeof dom.input.selectionEnd === 'number' ? dom.input.selectionEnd : start;
      return { value, selectionStart: start, selectionEnd: end };
    };

    let lastKnownInputBuf = readComposerBuffer();

    const setInputPlaceholder = (text) => {
      if (!dom.input) return;
      dom.input.placeholder = text;
      dom.input.setAttribute('placeholder', text);
    };

    const syncKeybindControls = () => {
      const kbState = keybindEngine
        ? keybindEngine.getState()
        : { mode: state.keybindMode, vimMode: 'insert', pending: '' };
      state.keybindMode = kbState.mode;
      const buttons = [
        [dom.keybindEmacsBtn, 'emacs'],
        [dom.keybindVimBtn, 'vim'],
        [dom.keybindStdBtn, 'standard'],
      ];
      for (const [btn, modeKey] of buttons) {
        if (!btn) continue;
        const active = kbState.mode === modeKey;
        btn.classList.toggle('active', active);
        btn.setAttribute('aria-pressed', active ? 'true' : 'false');
      }
      panel.setAttribute('data-keybind-mode', kbState.mode);
      if (dom.form) {
        dom.form.setAttribute('data-keybind-mode', kbState.mode);
        dom.form.setAttribute('data-vim-mode', kbState.mode === 'vim' ? kbState.vimMode : '');
      }
      if (dom.vimBadge) {
        if (kbState.mode === 'vim') {
          const isNormal = kbState.vimMode === 'normal';
          dom.vimBadge.className = isNormal
            ? 'tag mono desk-vim-badge vim-normal'
            : 'tag mono desk-vim-badge vim-insert';
          dom.vimBadge.textContent = isNormal
            ? kbState.pending
              ? `NORMAL · ${kbState.pending}`
              : 'NORMAL'
            : 'INSERT';
          dom.vimBadge.setAttribute('data-vim-mode', kbState.vimMode);
          dom.vimBadge.setAttribute('data-vim-pending', kbState.pending || '');
        } else {
          dom.vimBadge.className = 'tag mono desk-vim-badge hidden';
          dom.vimBadge.textContent = '';
          dom.vimBadge.setAttribute('data-vim-mode', '');
          dom.vimBadge.setAttribute('data-vim-pending', '');
        }
      }
      if (dom.input) {
        const isVimNormal = kbState.mode === 'vim' && kbState.vimMode === 'normal';
        dom.input.classList.toggle('vim-normal', isVimNormal);
        dom.input.setAttribute('data-keybind-mode', kbState.mode);
        dom.input.setAttribute('data-vim-mode', kbState.mode === 'vim' ? kbState.vimMode : '');
        if (kbState.mode === 'vim') {
          setInputPlaceholder(
            isVimNormal ? COMPOSER_PLACEHOLDERS.vimNormal : COMPOSER_PLACEHOLDERS.vimInsert,
          );
        } else if (kbState.mode === 'emacs') {
          setInputPlaceholder(COMPOSER_PLACEHOLDERS.emacs);
        } else {
          setInputPlaceholder(COMPOSER_PLACEHOLDERS.standard);
        }
      }
    };

    const setKeybindMode = (rawMode) => {
      const normalized =
        kbApi && typeof kbApi.saveKeybindMode === 'function'
          ? kbApi.saveKeybindMode(window.localStorage, rawMode)
          : (() => {
              const v =
                typeof rawMode === 'string' && (rawMode === 'standard' || rawMode === 'vim')
                  ? rawMode
                  : 'emacs';
              storageSet(window.localStorage, KEYBIND_MODE_KEY, v);
              return v;
            })();
      state.keybindMode = normalized;
      keybindEngine?.setMode(normalized, readComposerBuffer());
      syncKeybindControls();
    };

    const currentDraftSignature = (text) => {
      const attSig = attachmentsCtrl?.payloadSignature?.() || '';
      return attSig ? `${text}\u0000${attSig}` : text;
    };

    const storedPendingSignature = () => draft.pendingSig || draft.pendingText || '';

    const clearPendingDraft = () => {
      draft.pendingInputId = '';
      draft.pendingText = '';
      draft.pendingSig = '';
    };

    const updateDraftMeta = () => {
      if (!dom.draftMeta) return;
      const curText = dom.input ? dom.input.value : '';
      const attCount = attachmentsCtrl?.count?.() || 0;
      const curSig = currentDraftSignature(curText);
      const pendingSig = storedPendingSignature();
      const retryReady = Boolean(draft.pendingInputId && pendingSig && curSig === pendingSig);
      if (retryReady) {
        dom.draftMeta.textContent = `Retry ready (${shortId(draft.pendingInputId)})`;
        if (dom.sendBtn) dom.sendBtn.textContent = state.sending ? 'Sending…' : 'Retry send';
      } else if (draft.text && attCount > 0) {
        dom.draftMeta.textContent = `Draft saved · ${attCount} image${attCount === 1 ? '' : 's'} attached`;
        if (dom.sendBtn) dom.sendBtn.textContent = state.sending ? 'Sending…' : 'Send';
      } else if (attCount > 0) {
        dom.draftMeta.textContent = `${attCount} image${attCount === 1 ? '' : 's'} attached`;
        if (dom.sendBtn) dom.sendBtn.textContent = state.sending ? 'Sending…' : 'Send';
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

    const syncFormatControls = () => {
      const mdOn = state.renderMarkdown;
      if (dom.formatMdBtn) {
        dom.formatMdBtn.classList.toggle('active', mdOn);
        dom.formatMdBtn.setAttribute('aria-pressed', mdOn ? 'true' : 'false');
      }
      if (dom.formatRawBtn) {
        dom.formatRawBtn.classList.toggle('active', !mdOn);
        dom.formatRawBtn.setAttribute('aria-pressed', mdOn ? 'false' : 'true');
      }
      if (dom.timeline) {
        dom.timeline.setAttribute('data-format-mode', mdOn ? 'markdown' : 'raw');
      }
    };

    const syncActivityControls = () => {
      const responsesOnly = state.responsesOnly;
      if (dom.activityAllBtn) {
        dom.activityAllBtn.classList.toggle('active', !responsesOnly);
        dom.activityAllBtn.setAttribute('aria-pressed', responsesOnly ? 'false' : 'true');
      }
      if (dom.activityResponsesBtn) {
        dom.activityResponsesBtn.classList.toggle('active', responsesOnly);
        dom.activityResponsesBtn.setAttribute('aria-pressed', responsesOnly ? 'true' : 'false');
      }
      if (dom.timeline) {
        dom.timeline.setAttribute('data-activity-mode', responsesOnly ? 'responses' : 'all');
      }
    };

    const syncControls = () => {
      syncFormatControls();
      syncActivityControls();
      scrollFollow.syncUI();
      syncKeybindControls();
      const view = computeStatusView(state);
      if (dom.headerDot) dom.headerDot.className = view.dotClass;
      if (dom.headerPillState) dom.headerPillState.textContent = view.label;
      if (dom.headerPill) {
        const isLive = Boolean(state.alive && state.uncertain.length === 0);
        const isWarn = Boolean(state.alive && state.uncertain.length > 0);
        dom.headerPill.classList.add('pill');
        dom.headerPill.classList.add('desk-pill');
        dom.headerPill.classList.toggle('live', isLive);
        dom.headerPill.classList.toggle('warn', isWarn);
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

      const hasPendingAtt = Boolean(attachmentsCtrl?.hasPending?.());
      const canSend =
        state.alive &&
        !state.revoked &&
        !state.sending &&
        (Boolean(dom.input?.value.trim()) || hasPendingAtt);
      if (dom.sendBtn) dom.sendBtn.disabled = !canSend;
      attachmentsCtrl?.setEnabled?.(!state.revoked && !state.sending);

      const canRotate =
        state.alive && !state.revoked && !state.busy && !state.rotating && state.phase !== 'rotating';
      if (dom.rotateBtn) {
        dom.rotateBtn.disabled = !canRotate;
        dom.rotateBtn.textContent = state.rotating || state.phase === 'rotating' ? 'Rotating…' : 'New context';
      }
      for (const btn of document.querySelectorAll('[data-desk-ack]')) {
        const id = btn.getAttribute('data-desk-ack');
        if (!ackBtnOrigLabel.has(btn) && btn.textContent && btn.textContent !== 'Acked') {
          ackBtnOrigLabel.set(btn, btn.textContent);
        }
        if (
          id &&
          (state.ackedIds[id] || state.liveAckedIds[id] || state.optimisticAckedIds[id])
        ) {
          btn.textContent = 'Acked';
          btn.disabled = true;
        } else {
          const orig = ackBtnOrigLabel.get(btn);
          if (orig && btn.textContent === 'Acked') btn.textContent = orig;
          btn.disabled = !state.alive || state.revoked;
        }
      }
      syncPendingButtonStates(getVisiblePendingRefs().length);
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
        const copyDraftBtn = el('button', 'btn btn-sm', 'Copy text to draft');
        copyDraftBtn.type = 'button';
        copyDraftBtn.addEventListener('click', () => {
          if (!dom.input || state.revoked) return;
          if (state.sending) {
            setComposerNotice('Wait for the current send to finish before copying text.', 'warn');
            return;
          }
          if (attachmentsCtrl?.hasPending()) {
            setComposerNotice('Send or remove the staged images before copying text to this draft.', 'warn');
            return;
          }
          const prevBuf = readComposerBuffer();
          dom.input.value = rec.text;
          const nextBuf = readComposerBuffer();
          keybindEngine?.onExternalInput(nextBuf, prevBuf);
          lastKnownInputBuf = nextBuf;
          draft.text = rec.text;
          clearPendingDraft();
          saveDraftState(draft);
          syncControls();
          dom.input.focus();
          setComposerNotice('Text copied. Reattach any original images before sending.', '');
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
            'Activity and its decision cards remain available. ' +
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

    const upsertDelegationMeta = (entry) => {
      const id = typeof entry?.id === 'string' ? entry.id.trim() : '';
      if (!id) return;
      const prev = state.delegationsById[id] || {};
      state.delegationsById[id] = {
        id,
        kind: (entry.kind || prev.kind || '').trim(),
        state: (entry.state || prev.state || '').trim(),
        bead: (entry.bead || entry.subject || prev.bead || '').trim(),
        title: (entry.title || entry.goal || prev.title || '').trim(),
        summary: (entry.summary || prev.summary || '').trim(),
        error: (entry.error || prev.error || '').trim(),
        needsAck: entry.needsAck !== undefined ? Boolean(entry.needsAck) : Boolean(prev.needsAck),
      };
    };

    const hydrateDelegationsFromDOM = () => {
      if (dom.delegationsSummary) {
        const activeAttr = parseNonNegInt(dom.delegationsSummary.getAttribute('data-active-count'));
        if (activeAttr !== null) state.activeDelegationsCount = activeAttr;
      }
      for (const row of findDescendantsByAttr(dom.delegationsPending, 'data-handoff-id')) {
        const id = (row.getAttribute('data-handoff-id') || '').trim();
        const kind = (row.getAttribute('data-handoff-kind') || '').trim();
        if (!id || !isResultRefKind(kind)) continue;
        const bead = (row.getAttribute('data-handoff-bead') || '').trim();
        const st = (row.getAttribute('data-handoff-state') || '').trim();
        const titleNode = findFirstDescendantByClass(row, 'handoff-title');
        const errNode = findFirstDescendantByClass(row, 'handoff-error');
        const summaryNode = findFirstDescendantByClass(row, 'handoff-summary');
        const title = (titleNode?.textContent || '').trim();
        const summary =
          summaryNode && summaryNode !== errNode ? (summaryNode.textContent || '').trim() : '';
        const errText = (errNode?.textContent || '').trim();
        upsertDelegationMeta({
          id,
          kind,
          state: st,
          bead,
          title,
          summary,
          error: errText,
          needsAck: true,
        });
        state.ssrHandoffRefs.push({
          kind,
          id,
          subject: bead,
          state: st,
          title,
          summary,
          error: errText,
          fromSSR: true,
        });
      }
      if (state.ssrHandoffRefs.length > 0 && state.handoffRefs.length === 0) {
        mergeActionableHandoffRefs(state.ssrHandoffRefs);
      }

      const dlgSection = document.getElementById('delegations');
      for (const card of findDescendantsByAttr(dlgSection, 'data-delegation-id')) {
        const id = (card.getAttribute('data-delegation-id') || '').trim();
        if (!id) continue;
        const st = (card.getAttribute('data-delegation-state') || '').trim();
        const bead = (card.getAttribute('data-delegation-bead') || '').trim();
        const needsAck = card.getAttribute('data-delegation-needs-ack') === '1';
        const titleNode = findFirstDescendantByClass(card, 'dlg-goal');
        const errNode = findFirstDescendantByClass(card, 'dlg-error');
        const summaryNode = findFirstDescendantByClass(card, 'dlg-summary');
        const title = (titleNode?.textContent || '').trim();
        const summary =
          summaryNode && summaryNode !== errNode ? (summaryNode.textContent || '').trim() : '';
        const errText = (errNode?.textContent || '').trim();
        upsertDelegationMeta({
          id,
          state: st,
          bead,
          title,
          summary,
          error: errText,
          needsAck,
        });
      }
    };

    const normalizeActionableRef = (ref) => {
      if (!isActionableHandoffRef(ref)) return null;
      const normalized = {
        kind: ref.kind,
        id: ref.id.trim(),
        subject: typeof ref.subject === 'string' ? ref.subject.trim() : '',
        bead: typeof ref.bead === 'string' ? ref.bead.trim() : '',
        state: typeof ref.state === 'string' ? ref.state.trim() : '',
        title: typeof ref.title === 'string' ? ref.title.trim() : '',
        goal: typeof ref.goal === 'string' ? ref.goal.trim() : '',
        summary: typeof ref.summary === 'string' ? ref.summary.trim() : '',
        error: typeof ref.error === 'string' ? ref.error.trim() : '',
        fromSSR: Boolean(ref.fromSSR),
      };
      if (
        normalized.title ||
        normalized.goal ||
        normalized.summary ||
        normalized.error ||
        normalized.state
      ) {
        upsertDelegationMeta(normalized);
      }
      return normalized;
    };

    const mergeActionableHandoffRefs = (incoming) => {
      if (!Array.isArray(incoming) || incoming.length === 0) return false;
      let changed = false;
      const indexById = Object.create(null);
      for (let i = 0; i < state.handoffRefs.length; i += 1) {
        indexById[state.handoffRefs[i].id] = i;
      }
      for (const raw of incoming) {
        const ref = normalizeActionableRef(raw);
        if (!ref || state.liveAckedIds[ref.id]) continue;
        const existingIdx = indexById[ref.id];
        if (existingIdx !== undefined) {
          const prev = state.handoffRefs[existingIdx];
          state.handoffRefs[existingIdx] = {
            ...prev,
            kind: ref.kind || prev.kind,
            subject: ref.subject || prev.subject,
            bead: ref.bead || prev.bead,
            state: ref.state || prev.state,
            title: ref.title || prev.title,
            goal: ref.goal || prev.goal,
            summary: ref.summary || prev.summary,
            error: ref.error || prev.error,
            fromSSR: prev.fromSSR && ref.fromSSR,
          };
          changed = true;
        } else {
          indexById[ref.id] = state.handoffRefs.length;
          state.handoffRefs.push(ref);
          changed = true;
        }
      }
      return changed;
    };

    const resolveDelegationResult = (ref) => {
      const id = firstText(ref?.id);
      return resolveDelegationDisplay(ref, (id && state.delegationsById[id]) || null);
    };

    const getVisiblePendingRefs = () =>
      state.handoffRefs.filter(
        (ref) =>
          isActionableHandoffRef(ref) &&
          !state.liveAckedIds[ref.id] &&
          !state.optimisticAckedIds[ref.id],
      );

    const syncDelegationsPillHighlight = (visibleCount) => {
      if (!dom.delegationsPill) return;
      const pendingCount =
        typeof visibleCount === 'number' ? visibleCount : getVisiblePendingRefs().length;
      dom.delegationsPill.classList.toggle(
        'has',
        state.activeDelegationsCount > 0 || pendingCount > 0,
      );
    };

    const setHandoffRowExpanded = (row, id, expanded) => {
      if (!row || !id) return;
      if (expanded) {
        state.expandedHandoffs[id] = true;
      } else {
        delete state.expandedHandoffs[id];
      }
      row.classList.toggle('expanded', expanded);
      const toggleBtn = findFirstDescendantByClass(row, 'handoff-expand-btn');
      if (toggleBtn) {
        toggleBtn.setAttribute('aria-expanded', expanded ? 'true' : 'false');
        toggleBtn.textContent = expanded ? 'Show less' : 'Show more';
        toggleBtn.setAttribute(
          'aria-label',
          expanded ? `Collapse summary for ${id}` : `Expand summary for ${id}`,
        );
      }
    };

    const bindHandoffRowExpand = (row, id) => {
      if (!row || !id) return;
      const toggleBtn = findFirstDescendantByClass(row, 'handoff-expand-btn');
      if (toggleBtn && toggleBtn.getAttribute('data-handoff-expand-bound') !== '1') {
        toggleBtn.setAttribute('data-handoff-expand-bound', '1');
        toggleBtn.addEventListener('click', (ev) => {
          if (typeof ev?.stopPropagation === 'function') ev.stopPropagation();
          setHandoffRowExpanded(row, id, !row.classList.contains('expanded'));
        });
      }
      const summaryBody = findFirstDescendantByClass(row, 'handoff-summary-body');
      if (summaryBody && summaryBody.getAttribute('data-handoff-summary-bound') !== '1') {
        summaryBody.setAttribute('data-handoff-summary-bound', '1');
        summaryBody.addEventListener('click', (ev) => {
          const target = ev?.target;
          if (target && (target.tagName === 'A' || target.tagName === 'BUTTON')) return;
          const sel = typeof window.getSelection === 'function' ? window.getSelection() : null;
          if (sel && String(sel.toString?.() || '').length > 0) return;
          setHandoffRowExpanded(row, id, !row.classList.contains('expanded'));
        });
      }
    };

    const buildHandoffResultRow = (ref, allowAck, isAcked, opts) => {
      const info = resolveDelegationResult(ref);
      const collapsible = Boolean(opts?.collapsible);
      const idPrefix = firstText(opts?.idPrefix) || 'handoff';
      const rowIdx = typeof opts?.index === 'number' ? opts.index : 0;
      const isExpanded = collapsible && Boolean(info.id && state.expandedHandoffs[info.id]);

      const row = el('div', isExpanded ? 'handoff-row expanded' : 'handoff-row');
      if (info.id) row.setAttribute('data-handoff-id', info.id);
      if (info.kind) row.setAttribute('data-handoff-kind', info.kind);
      if (info.badge.label) row.setAttribute('data-handoff-state', info.badge.label);
      if (info.bead) row.setAttribute('data-handoff-bead', info.bead);

      const body = el('div', 'handoff-body');
      const meta = el('div', 'handoff-meta');
      meta.appendChild(
        el('span', info.badge.tone ? `tag ${info.badge.tone}` : 'tag', info.badge.label),
      );
      if (info.bead) meta.appendChild(buildTaskBadgeNode(info.bead, 'tag mono'));
      if (info.id) meta.appendChild(el('span', 'handoff-id mono', info.id));
      body.appendChild(meta);

      if (info.title) body.appendChild(el('div', 'handoff-title', info.title));
      if (info.summary || info.error) {
        if (collapsible) {
          const summaryDomId = `${idPrefix}-summary-${rowIdx}`;
          const wrap = el('div', 'handoff-summary-wrap');
          const summaryBody = el('div', 'handoff-summary-body');
          summaryBody.id = summaryDomId;
          if (info.summary) {
            summaryBody.appendChild(
              el('div', 'handoff-summary handoff-summary-clamped', info.summary),
            );
          }
          if (info.error) {
            summaryBody.appendChild(
              el('div', 'handoff-summary handoff-error err handoff-summary-clamped', info.error),
            );
          }
          wrap.appendChild(summaryBody);

          const expandBtn = el(
            'button',
            'handoff-expand-btn',
            isExpanded ? 'Show less' : 'Show more',
          );
          expandBtn.type = 'button';
          expandBtn.setAttribute('data-handoff-expand', info.id || String(rowIdx));
          expandBtn.setAttribute('aria-expanded', isExpanded ? 'true' : 'false');
          expandBtn.setAttribute('aria-controls', summaryDomId);
          expandBtn.setAttribute(
            'aria-label',
            isExpanded
              ? `Collapse summary for ${info.id || 'delegation result'}`
              : `Expand summary for ${info.id || 'delegation result'}`,
          );
          wrap.appendChild(expandBtn);
          body.appendChild(wrap);
        } else {
          if (info.summary) body.appendChild(el('div', 'handoff-summary', info.summary));
          if (info.error) {
            body.appendChild(el('div', 'handoff-summary handoff-error err', info.error));
          }
        }
      }
      row.appendChild(body);

      if (allowAck && info.id) {
        if (isAcked) {
          row.appendChild(el('span', 'tag', 'Acked'));
        } else {
          const ackBtn = el('button', 'btn btn-sm handoff-ack-btn', 'Ack');
          ackBtn.type = 'button';
          ackBtn.setAttribute('data-desk-ack', info.id);
          ackBtn.setAttribute('aria-label', `Acknowledge ${info.id}`);
          ackBtn.disabled = !state.alive || state.revoked;
          ackBtn.addEventListener('click', () => ackResultIds([info.id], ackBtn));
          row.appendChild(ackBtn);
        }
      }
      if (collapsible && info.id && (info.summary || info.error)) {
        bindHandoffRowExpand(row, info.id);
      }
      return row;
    };

    const buildHandoffRow = (ref, allowAck, isAcked) => {
      if (isActionableHandoffRef(ref)) {
        return buildHandoffResultRow(ref, allowAck, isAcked, { collapsible: false });
      }
      const row = el('div', 'handoff-row');
      const meta = el('div', 'handoff-meta');
      meta.appendChild(el('span', 'tag med', ref.kind));
      meta.appendChild(el('span', 'mono', ref.id));
      if (ref.subject) meta.appendChild(el('span', 'card-sub ms-at', ref.subject));
      if (ref.expect_hash) meta.appendChild(el('span', 'tag', `[${ref.expect_hash}]`));
      row.appendChild(meta);
      return row;
    };

    const syncPendingButtonStates = (pendingVisibleCount) => {
      const count =
        typeof pendingVisibleCount === 'number'
          ? pendingVisibleCount
          : getVisiblePendingRefs().length;
      const seenAckAll = new Set();
      for (const btn of document.querySelectorAll('[data-desk-ack-all]')) {
        seenAckAll.add(btn);
        btn.disabled = !state.alive || state.revoked || count === 0;
      }
      if (dom.delegationsPending) {
        for (const btn of findDescendantsByAttr(dom.delegationsPending, 'data-desk-ack-all')) {
          if (seenAckAll.has(btn)) continue;
          btn.disabled = !state.alive || state.revoked || count === 0;
        }
        for (const btn of findDescendantsByAttr(dom.delegationsPending, 'data-desk-ack')) {
          const id = btn.getAttribute('data-desk-ack');
          if (
            id &&
            (state.ackedIds[id] || state.liveAckedIds[id] || state.optimisticAckedIds[id])
          ) {
            btn.disabled = true;
          } else {
            btn.disabled = !state.alive || state.revoked;
          }
        }
      }
    };

    const syncPendingErrorBanner = () => {
      if (!dom.delegationsPending) return;
      let banner = findFirstDescendantByClass(dom.delegationsPending, 'delegations-pending-status');
      const msg = firstText(state.pendingAckError);
      if (!msg) {
        if (banner && banner.parentNode) banner.parentNode.removeChild(banner);
        return;
      }
      if (!banner) {
        banner = el('div', 'delegations-pending-status err', msg);
        banner.setAttribute('role', 'alert');
        const list = findFirstDescendantByClass(dom.delegationsPending, 'delegations-pending-list');
        if (
          list &&
          list.parentNode === dom.delegationsPending &&
          typeof dom.delegationsPending.insertBefore === 'function'
        ) {
          dom.delegationsPending.insertBefore(banner, list);
        } else {
          dom.delegationsPending.appendChild(banner);
        }
      } else {
        banner.textContent = msg;
      }
    };

    const computePendingSignature = (resolvedList) => {
      if (!resolvedList || resolvedList.length === 0) return '';
      const parts = [];
      for (let i = 0; i < resolvedList.length; i += 1) {
        const info = resolvedList[i];
        const meta = info.bead ? taskLinkResolver?.getMeta?.(info.bead) || null : null;
        const hasTaskLink = Boolean(
          info.bead && taskLinksApi && typeof taskLinksApi.createTaskLinkElement === 'function',
        );
        parts.push(
          JSON.stringify([
            info.id,
            info.kind,
            info.badge.label,
            info.badge.tone,
            info.bead,
            hasTaskLink ? 1 : 0,
            meta?.title || '',
            meta?.status || '',
            info.title,
            info.summary,
            info.error,
          ]),
        );
      }
      return parts.join('\n');
    };

    const markDelegationListCardsAcked = (ids) => {
      if (!ids || ids.length === 0) return;
      const idSet = new Set(ids);
      const syncCardNode = (card) => {
        if (!card || typeof card.getAttribute !== 'function') return;
        const cid = firstText(card.getAttribute('data-delegation-id'));
        if (!cid || !idSet.has(cid)) return;
        if (typeof card.removeAttribute === 'function') {
          card.removeAttribute('data-delegation-needs-ack');
          card.removeAttribute('data-filter-needs-ack');
        }
        const unackedTag = findFirstDescendantByClass(card, 'dlg-unacked-tag');
        if (unackedTag && unackedTag.parentNode) {
          unackedTag.parentNode.removeChild(unackedTag);
        }
      };
      if (dom.delegationsList) {
        for (const card of findDescendantsByAttr(dom.delegationsList, 'data-delegation-id')) {
          syncCardNode(card);
        }
      }
      const store = state.sectionStore.delegations;
      if (store) {
        if (Array.isArray(store.items)) {
          for (const item of store.items) {
            if (item && idSet.has(firstText(item.id))) item.needs_ack = false;
          }
        }
        if (Array.isArray(store.normItems)) {
          for (const norm of store.normItems) {
            if (norm && idSet.has(firstText(norm.id))) norm.needsAck = false;
          }
        }
        if (store.cardCache) {
          for (const k of Object.keys(store.cardCache)) {
            syncCardNode(store.cardCache[k]);
          }
        }
      }
    };

    const renderPendingDelegations = () => {
      const visible = getVisiblePendingRefs();
      syncDelegationsPillHighlight(visible.length);
      if (!dom.delegationsPending) return;

      const existingList = findFirstDescendantByClass(
        dom.delegationsPending,
        'delegations-pending-list',
      );
      if (
        existingList &&
        typeof existingList.scrollTop === 'number' &&
        Number.isFinite(existingList.scrollTop)
      ) {
        state.pendingListScrollTop = existingList.scrollTop;
      }

      if (visible.length === 0) {
        state.pendingAckError = '';
        if (Object.keys(state.optimisticAckedIds).length === 0) {
          state.pendingListScrollTop = 0;
        }
        if (
          state.renderedPendingSig === '' &&
          dom.delegationsPending.classList.contains('hidden') &&
          dom.delegationsPending.childNodes.length === 0
        ) {
          return;
        }
        clearChildren(dom.delegationsPending);
        dom.delegationsPending.classList.add('hidden');
        state.renderedPendingSig = '';
        return;
      }

      const resolved = [];
      for (let i = 0; i < visible.length; i += 1) {
        resolved.push(resolveDelegationResult(visible[i]));
      }
      const nextSig = computePendingSignature(resolved);
      if (
        state.renderedPendingSig === nextSig &&
        !dom.delegationsPending.classList.contains('hidden') &&
        existingList
      ) {
        syncPendingButtonStates(visible.length);
        syncPendingErrorBanner();
        return;
      }

      const prevScrollTop = state.pendingListScrollTop || 0;

      clearChildren(dom.delegationsPending);
      dom.delegationsPending.classList.remove('hidden');

      const head = el('div', 'delegations-pending-head');
      const title = el('div', 'delegations-pending-title');
      title.appendChild(el('span', '', 'Pending delegation results'));
      const badge = el('span', 'tag warn delegations-pending-badge', String(visible.length));
      badge.id = 'delegations-pending-count';
      badge.setAttribute('data-pending-count', String(visible.length));
      title.appendChild(badge);
      head.appendChild(title);

      const ackAllBtn = el('button', 'btn btn-xs delegations-ack-all-btn', 'Ack all');
      ackAllBtn.type = 'button';
      ackAllBtn.setAttribute('data-desk-ack-all', '1');
      ackAllBtn.setAttribute('data-desk-ack-all-bound', '1');
      ackAllBtn.setAttribute(
        'aria-label',
        `Acknowledge all ${visible.length} pending delegation results`,
      );
      ackAllBtn.disabled = !state.alive || state.revoked;
      ackAllBtn.addEventListener('click', () => {
        const ids = getVisiblePendingRefs().map((ref) => ref.id);
        if (ids.length > 0) ackResultIds(ids, ackAllBtn);
      });
      head.appendChild(ackAllBtn);
      dom.delegationsPending.appendChild(head);

      const errMsg = firstText(state.pendingAckError);
      if (errMsg) {
        const errBanner = el('div', 'delegations-pending-status err', errMsg);
        errBanner.setAttribute('role', 'alert');
        dom.delegationsPending.appendChild(errBanner);
      }

      const list = el('div', 'handoff-list delegations-pending-list');
      for (let i = 0; i < visible.length; i += 1) {
        list.appendChild(
          buildHandoffResultRow(visible[i], true, false, {
            collapsible: true,
            idPrefix: 'delegations-pending',
            index: i,
          }),
        );
      }
      dom.delegationsPending.appendChild(list);
      if (prevScrollTop > 0) {
        list.scrollTop = prevScrollTop;
      }
      state.renderedPendingSig = nextSig;
    };

    const safeExternalURL = (raw) => {
      if (typeof raw !== 'string') return '';
      const trimmed = raw.trim();
      if (!trimmed || typeof URL !== 'function') return '';
      try {
        const parsed = new URL(trimmed);
        if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return '';
        return parsed.href;
      } catch {
        return '';
      }
    };

    const stageBadgeTone = (stage) => {
      switch (firstText(stage).toLowerCase()) {
        case 'coding':
        case 'ci':
          return 'med';
        case 'review':
          return 'warn';
        case 'rollout':
          return 'high';
        case 'ready':
        case 'merged':
          return 'ok';
        case 'failing':
          return 'crit';
        default:
          return '';
      }
    };

    const triageSignalTone = (signal) => {
      const s = firstText(signal);
      if (s === 'close?') return 'warn';
      if (s === 'prioritize') return 'high';
      return '';
    };

    const safeWidthBucket = (raw) => {
      const n = Number(raw);
      if (!Number.isFinite(n) || n <= 0) return 0;
      if (n >= 100) return 100;
      const b = Math.round(n / 10) * 10;
      return Math.max(0, Math.min(100, b));
    };

    const buildProgressBarEl = (prog) => {
      if (!prog || typeof prog !== 'object') return null;
      const total = Number(prog.total);
      const done = Number(prog.done);
      if (!Number.isFinite(total) || total <= 0) return null;
      const safeDone = Number.isFinite(done) ? Math.max(0, Math.min(total, done)) : 0;
      const label = firstText(prog.label) || `${safeDone}/${total}`;
      const bucket =
        typeof prog.width_bucket === 'number'
          ? safeWidthBucket(prog.width_bucket)
          : safeWidthBucket(safeDone <= 0 ? 0 : safeDone >= total ? 100 : (safeDone * 100) / total);

      const wrap = el('div', 'vis-prog');
      wrap.appendChild(el('span', 'vis-prog-label mono', `${label} done`));
      const bar = el('span', 'vis-bar');
      bar.setAttribute('role', 'progressbar');
      bar.setAttribute('aria-valuenow', String(safeDone));
      bar.setAttribute('aria-valuemin', '0');
      bar.setAttribute('aria-valuemax', String(total));
      bar.setAttribute('aria-label', `Child task progress ${label}`);
      bar.appendChild(el('span', `vis-bar-fill w-${bucket}`));
      wrap.appendChild(bar);
      return wrap;
    };

    const appendPRLink = (container, prNum, prURL) => {
      const num = Number(prNum);
      if (!Number.isFinite(num) || num <= 0) return;
      const safe = safeExternalURL(prURL);
      if (safe) {
        const a = el('a', '', `PR #${num} ↗`);
        a.setAttribute('href', safe);
        a.setAttribute('target', '_blank');
        a.setAttribute('rel', 'noopener noreferrer');
        container.appendChild(a);
      } else {
        container.appendChild(el('span', '', `PR #${num}`));
      }
    };

    const milestoneTone = (status) => {
      switch (firstText(status).toLowerCase()) {
        case 'ok':
          return 'ok';
        case 'warn':
          return 'warn';
        case 'blocked':
          return 'crit';
        default:
          return 'info';
      }
    };

    const fleetGroupBadgeTone = (group) => {
      switch (firstText(group).toLowerCase()) {
        case 'needs you':
        case 'needs_you':
          return 'high';
        case 'failing':
        case 'checks failing':
        case 'blocked':
          return 'crit';
        case 'ready':
        case 'ready to merge':
        case 'merged':
          return 'ok';
        case 'working':
        case 'rolling out':
        case 'review':
          return 'med';
        default:
          return '';
      }
    };

    const delegationStateTone = (rawState, canceled) => {
      if (canceled) return 'crit';
      switch (firstText(rawState).toLowerCase()) {
        case 'running':
          return 'med';
        case 'parked':
          return 'warn';
        case 'done':
          return 'ok';
        case 'needs_tj':
          return 'high';
        case 'blocked':
          return 'crit';
        default:
          return '';
      }
    };

    const expandKeyFor = (section, bead) => {
      if (filtersApi && typeof filtersApi.makeExpandKey === 'function') {
        return filtersApi.makeExpandKey(section, bead);
      }
      const s = firstText(section);
      const b = firstText(bead);
      return s && b ? `${s}:${b}` : '';
    };

    const persistExpandedRows = () => {
      if (filtersApi && typeof filtersApi.saveExpandedRows === 'function') {
        filtersApi.saveExpandedRows(window.sessionStorage, state.expandedRows);
      }
    };

    const setRowExpandedVisual = (card, btn, details, expanded) => {
      card?.classList?.toggle('expanded', expanded);
      if (btn) {
        btn.setAttribute('aria-expanded', expanded ? 'true' : 'false');
        btn.textContent = expanded ? 'Hide ▴' : 'Details ▾';
      }
      if (details) {
        details.classList.toggle('hidden', !expanded);
      }
    };

    const bindRowExpandToggle = (card, btn, details, section, bead, onFirstExpand) => {
      if (!btn || !details) return;
      const key = expandKeyFor(section, bead);
      const isOpen = Boolean(key && state.expandedRows.has(key));
      let populated = false;
      const ensurePopulated = () => {
        if (!populated && typeof onFirstExpand === 'function') {
          populated = true;
          onFirstExpand();
        }
      };
      if (isOpen) ensurePopulated();
      setRowExpandedVisual(card, btn, details, isOpen);
      if (btn.getAttribute('data-expand-bound') === '1') return;
      btn.setAttribute('data-expand-bound', '1');
      btn.addEventListener('click', () => {
        if (!key) return;
        const next = !state.expandedRows.has(key);
        if (next) {
          ensurePopulated();
          state.expandedRows.add(key);
        } else {
          state.expandedRows.delete(key);
        }
        persistExpandedRows();
        setRowExpandedVisual(card, btn, details, next);
      });
    };

    const composeAskText = (currentText, taskId) => {
      if (filtersApi && typeof filtersApi.composeAskDraft === 'function') {
        return filtersApi.composeAskDraft(currentText, taskId);
      }
      const existing = typeof currentText === 'string' ? currentText : '';
      const id = firstText(taskId);
      if (!id) return { value: existing, cursor: existing.length, changed: false };
      const prefix = `${id}: `;
      if (!existing.trim()) {
        return { value: prefix, cursor: prefix.length, changed: existing !== prefix };
      }
      const trimmedLead = existing.replace(/^[ \t]+/, '');
      if (trimmedLead.startsWith(prefix)) {
        return { value: existing, cursor: existing.length, changed: false };
      }
      if (trimmedLead === `${id}:`) {
        const next = `${existing} `;
        return { value: next, cursor: next.length, changed: true };
      }
      if (trimmedLead.startsWith(`${id}:`)) {
        return { value: existing, cursor: existing.length, changed: false };
      }
      const next = `${prefix}${trimmedLead}`;
      return { value: next, cursor: next.length, changed: true };
    };

    const applyComposerShortcut = (transformFn, noticeMsg) => {
      if (!dom.input || typeof transformFn !== 'function') return;
      shellControls?.ensureDeskVisible?.();
      const prevBuf = readComposerBuffer();
      const res = transformFn(prevBuf.value);
      if (!res || typeof res.value !== 'string') return;
      if (res.changed) {
        dom.input.value = res.value;
        draft.text = res.value;
        if (draft.pendingInputId && currentDraftSignature(res.value) !== storedPendingSignature()) {
          clearPendingDraft();
        }
        saveDraftState(draft);
      }
      if (typeof dom.input.focus === 'function') {
        dom.input.focus();
      }
      const cursor = typeof res.cursor === 'number' ? res.cursor : String(dom.input.value ?? '').length;
      if (typeof dom.input.setSelectionRange === 'function') {
        try {
          dom.input.setSelectionRange(cursor, cursor);
        } catch {
          // Ignore selection errors on detached inputs.
        }
      } else {
        dom.input.selectionStart = cursor;
        dom.input.selectionEnd = cursor;
      }
      if (typeof dom.input.scrollIntoView === 'function') {
        try {
          dom.input.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
        } catch {
          dom.input.scrollIntoView();
        }
      }
      const nextBuf = {
        value: String(dom.input.value ?? ''),
        selectionStart: cursor,
        selectionEnd: cursor,
      };
      if (res.changed) {
        keybindEngine?.onExternalInput(nextBuf, prevBuf);
      }
      if (keybindEngine && keybindEngine.getState?.().mode === 'vim') {
        keybindEngine.setVimMode('insert', nextBuf);
      }
      lastKnownInputBuf = nextBuf;
      syncControls();
      if (noticeMsg) setComposerNotice(noticeMsg, '');
    };

    const handleAskBead = (rawBead) => {
      const bead = firstText(rawBead);
      if (!bead) return;
      applyComposerShortcut(
        (currentText) => composeAskText(currentText, bead),
        `Ready to ask about ${bead} — review and send when ready.`,
      );
    };

    const formatWorkerModelText = (provider, model) => {
      if (triageApi && typeof triageApi.formatWorkerModelLabel === 'function') {
        return triageApi.formatWorkerModelLabel(provider, model);
      }
      const p = firstText(provider);
      const m = firstText(model);
      if (!p && !m) return '';
      if (!p) return m;
      if (!m) return p;
      if (m.toLowerCase().startsWith(`${p.toLowerCase()}/`)) return m;
      return `${p}/${m}`;
    };

    const quotaWaitTone = (qw) => {
      if (triageApi && typeof triageApi.quotaWaitBadgeTone === 'function') {
        return triageApi.quotaWaitBadgeTone(qw);
      }
      const kind = firstText(qw?.kind).toLowerCase();
      return kind === 'rate_limit' || kind === 'quota' ? 'high' : 'warn';
    };

    const appendWorkerRuntimeBadges = (container, item) => {
      const modelLabel = formatWorkerModelText(item?.worker_provider, item?.worker_model);
      if (modelLabel) {
        const tag = el('span', 'tag mono worker-model-tag', modelLabel);
        tag.setAttribute('title', 'Active worker model');
        container.appendChild(tag);
      }
      const qw = item?.quota_wait && typeof item.quota_wait === 'object' ? item.quota_wait : null;
      const qwLabel = firstText(qw?.label);
      if (qwLabel) {
        const tone = quotaWaitTone(qw);
        const tag = el('span', tone ? `tag ${tone} worker-quota-tag` : 'tag worker-quota-tag', qwLabel);
        const qwReason = firstText(qw?.reason);
        if (qwReason) tag.setAttribute('title', qwReason);
        container.appendChild(tag);
      }
    };

    const buildTaskBadgeNode = (bead, className) => {
      if (taskLinksApi && typeof taskLinksApi.createTaskLinkElement === 'function') {
        const link = taskLinksApi.createTaskLinkElement(document, bead, {
          className,
          meta: taskLinkResolver?.getMeta?.(bead) || null,
        });
        if (link) return link;
      }
      return el('span', className, bead);
    };

    const populateUserTextBubble = (bubble, text) => {
      clearChildren(bubble);
      bubble.textContent = '';
      const val = String(text ?? '');
      userBubbleText.set(bubble, val);
      if (taskLinkResolver && typeof taskLinkResolver.renderLinkedText === 'function') {
        taskLinkResolver.renderLinkedText(document, bubble, val, {
          useTextContentWhenPlain: true,
        });
      } else {
        bubble.textContent = val;
      }
    };

    const bindAskButton = (btn) => {
      if (!btn || btn.getAttribute('data-ask-bound') === '1') return;
      btn.setAttribute('data-ask-bound', '1');
      btn.addEventListener('click', () => {
        const bead = firstText(btn.getAttribute('data-ask-bead'));
        if (bead) handleAskBead(bead);
      });
    };

    const buildAskButton = (bead) => {
      const btn = el('button', 'btn btn-xs row-ask-btn', 'Ask');
      btn.type = 'button';
      btn.setAttribute('data-ask-bead', bead);
      btn.setAttribute('aria-label', `Ask desk about ${bead}`);
      bindAskButton(btn);
      return btn;
    };

    const applyFilterAttrs = (card, attrs) => {
      card.setAttribute('data-filter-item', '1');
      for (const [k, v] of Object.entries(attrs)) {
        if (v !== undefined && v !== null && v !== '') {
          card.setAttribute(`data-filter-${k}`, String(v));
        }
      }
    };

    const LIST_WINDOW_STEP = 40;

    const parseNonNegInt = (val) => {
      if (val === undefined || val === null) return null;
      const text = String(val).trim();
      if (!/^\d+$/.test(text)) return null;
      const num = Number(text);
      return Number.isSafeInteger(num) && num >= 0 ? num : null;
    };

    const WINDOWED_SECTIONS = Object.assign(Object.create(null), {
      'in-progress': {
        list: () => dom.inProgressList,
        itemAttr: 'data-vis-bead',
        headCount: () => dom.inProgressHeadCount,
        count: () => dom.inProgressCount,
      },
      fleet: {
        list: () => dom.fleetList,
        itemAttr: 'data-fleet-bead',
        headCount: () => dom.fleetHeadCount,
        count: () => dom.fleetCount,
      },
      delegations: {
        list: () => dom.delegationsList,
        itemAttr: 'data-delegation-id',
        headCount: () => dom.delegationsHeadCount,
        count: () => dom.delegationsCount,
      },
      'stale-triage': {
        list: () => dom.staleList,
        itemAttr: 'data-triage-bead',
        headCount: () => dom.staleHeadCount,
        count: () => dom.staleCount,
      },
    });

    const getSectionAfterRender = (section) => {
      if (section === 'stale-triage') {
        return () => {
          triageActions?.reconcileSection?.('stale-triage', dom.staleList);
        };
      }
      return null;
    };

    const getSSRWindowMoreEl = (rootEl, section) => {
      if (!rootEl) return null;
      for (const node of findDescendantsByAttr(rootEl, 'data-window-more')) {
        const sec = firstText(node.getAttribute('data-window-more'));
        if (!section || sec === section) return node;
      }
      return null;
    };

    const getSSRSectionTotal = (section) => {
      const cfg = WINDOWED_SECTIONS[section];
      if (!cfg) return null;
      const listEl = cfg.list();
      if (listEl) {
        const direct = parseNonNegInt(listEl.getAttribute('data-total-count'));
        if (direct !== null) return direct;
        const moreEl = getSSRWindowMoreEl(listEl, section);
        if (moreEl) {
          const fromMore =
            parseNonNegInt(moreEl.getAttribute('data-window-total')) ??
            parseNonNegInt(moreEl.getAttribute('data-total-count'));
          if (fromMore !== null) return fromMore;
        }
      }
      const headEl = cfg.headCount();
      if (headEl) {
        const fromHead = parseNonNegInt(headEl.textContent);
        if (fromHead !== null) return fromHead;
      }
      const countEl = cfg.count();
      if (countEl) {
        const fromCount = parseNonNegInt(countEl.textContent);
        if (fromCount !== null) return fromCount;
      }
      return null;
    };

    const isSSRSectionTruncated = (section) => {
      if (state.sectionStore[section]) return false;
      const cfg = WINDOWED_SECTIONS[section];
      if (!cfg) return false;
      const listEl = cfg.list();
      if (!listEl) return false;
      if (
        findDescendantsByAttr(listEl, 'data-window-expand').length > 0 ||
        findDescendantsByAttr(listEl, 'data-window-more').length > 0
      ) {
        return true;
      }
      const total = getSSRSectionTotal(section);
      if (total !== null && total > 0) {
        const rendered = findDescendantsByAttr(listEl, cfg.itemAttr).length;
        if (total > rendered) return true;
      }
      return false;
    };

    const hasAnyTruncatedSSRSection = () => {
      for (const sec of Object.keys(WINDOWED_SECTIONS)) {
        if (isSSRSectionTruncated(sec)) return true;
      }
      for (const btn of document.querySelectorAll('[data-window-expand]')) {
        const sec = firstText(btn.getAttribute('data-window-expand'));
        if (sec && !state.sectionStore[sec]) return true;
      }
      return false;
    };

    const makeFragment = () =>
      typeof document.createDocumentFragment === 'function' ? document.createDocumentFragment() : null;

    const clearDeskJSONCache = () => {
      state.deskJSONETag = '';
      state.lastDeskJSONRaw = '';
      state.lastLiveResults = null;
    };

    const getStoreCard = (store, idx) => {
      if (!store.cardCache) store.cardCache = Object.create(null);
      let card = store.cardCache[idx];
      if (!card) {
        card = store.buildCard(store.items[idx], idx);
        store.cardCache[idx] = card;
      } else {
        card.classList.remove('hidden');
      }
      return card;
    };

    const buildWindowMoreFooter = (section, shown, total, onExpand) => {
      const remaining = Math.max(0, total - shown);
      const wrap = el('div', 'list-window-more');
      wrap.setAttribute('data-window-more', section);
      wrap.setAttribute('data-window-shown', String(shown));
      wrap.setAttribute('data-window-total', String(total));
      wrap.appendChild(el('span', 'list-window-status', `Showing ${shown} of ${total}`));
      const btn = el('button', 'btn btn-sm list-window-btn', `Show more (${remaining} remaining)`);
      btn.type = 'button';
      btn.setAttribute('data-window-expand', section);
      btn.setAttribute('data-window-expand-bound', '1');
      btn.addEventListener('click', () => {
        if (typeof onExpand === 'function') onExpand();
      });
      wrap.appendChild(btn);
      return wrap;
    };

    const appendNextWindow = (section, store, onAfterAppend) => {
      if (!store || !store.listEl) return;
      const prev = typeof store.renderedCount === 'number' ? store.renderedCount : 0;
      store.limit += LIST_WINDOW_STEP;
      state.sectionLimits[section] = store.limit;
      const total = store.items.length;
      const next = Math.min(total, store.limit);
      const last = store.listEl.lastChild;
      if (
        last &&
        typeof last.getAttribute === 'function' &&
        last.getAttribute('data-window-more') === section
      ) {
        store.listEl.removeChild(last);
      }
      const frag = makeFragment();
      const target = frag || store.listEl;
      for (let j = prev; j < next; j += 1) {
        target.appendChild(getStoreCard(store, j));
      }
      store.renderedCount = next;
      if (next < total) {
        target.appendChild(
          buildWindowMoreFooter(section, next, total, () =>
            appendNextWindow(section, store, onAfterAppend),
          ),
        );
      }
      if (frag) store.listEl.appendChild(frag);
      if (next >= total) {
        store.renderedMode = 'all';
        store.cardNodes = null;
      }
      if (typeof onAfterAppend === 'function') onAfterAppend();
    };

    const renderSectionStoreFallback = (section, onAfterRender) => {
      const store = state.sectionStore[section];
      if (!store || !store.listEl) return;
      const total = store.items.length;
      clearChildren(store.listEl);
      if (total === 0) {
        store.listEl.appendChild(el('div', 'sec-empty', store.emptyText));
        store.renderedCount = 0;
        store.renderedMode = 'empty';
        if (typeof onAfterRender === 'function') onAfterRender();
        return;
      }
      const cap = Math.min(total, store.limit);
      const frag = makeFragment();
      const target = frag || store.listEl;
      for (let i = 0; i < cap; i += 1) {
        target.appendChild(getStoreCard(store, i));
      }
      store.renderedCount = cap;
      if (cap < total) {
        target.appendChild(
          buildWindowMoreFooter(section, cap, total, () =>
            appendNextWindow(section, store, onAfterRender),
          ),
        );
        store.renderedMode = 'window';
      } else {
        store.renderedMode = 'all';
      }
      if (frag) store.listEl.appendChild(frag);
      if (typeof onAfterRender === 'function') onAfterRender();
    };

    const populateRowDetailsEl = (details, item) => {
      let hasAny = false;
      const target = makeFragment() || details;

      const workerSummary =
        firstText(item.worker_summary) ||
        firstText(`${firstText(item.agent_kind)} ${firstText(item.agent_status)}`.trim());
      const modelLabel = formatWorkerModelText(item.worker_provider, item.worker_model);
      const qw = item.quota_wait && typeof item.quota_wait === 'object' ? item.quota_wait : null;
      const qwLabel = firstText(qw?.label);
      if (workerSummary || modelLabel || qwLabel) {
        hasAny = true;
        const blk = el('div', 'row-detail-block');
        blk.appendChild(el('div', 'row-detail-label', 'Worker'));
        if (workerSummary) blk.appendChild(el('div', 'row-detail-text', workerSummary));
        if (modelLabel || qwLabel) {
          const metaRow = el('div', 'row-detail-pr');
          if (modelLabel) metaRow.appendChild(el('span', 'tag mono worker-model-tag', modelLabel));
          if (qwLabel) {
            const tone = quotaWaitTone(qw);
            metaRow.appendChild(
              el('span', tone ? `tag ${tone} worker-quota-tag` : 'tag worker-quota-tag', qwLabel),
            );
            if (firstText(qw?.reason)) {
              metaRow.appendChild(el('span', 'row-detail-text', firstText(qw.reason)));
            }
          }
          blk.appendChild(metaRow);
        }
        target.appendChild(blk);
      }

      const prChecks = item.pr_checks && typeof item.pr_checks === 'object' ? item.pr_checks : null;
      const prNum = Number(item.pr_number);
      const checksText = firstText(prChecks?.summary, item.checks);
      if (prChecks || checksText || (Number.isFinite(prNum) && prNum > 0)) {
        hasAny = true;
        const blk = el('div', 'row-detail-block');
        blk.appendChild(el('div', 'row-detail-label', 'PR & Checks'));
        const prRow = el('div', 'row-detail-pr');
        appendPRLink(prRow, item.pr_number, item.pr_url);
        if (prChecks) {
          if (firstText(prChecks.state)) prRow.appendChild(el('span', 'tag', firstText(prChecks.state)));
          if (prChecks.draft) prRow.appendChild(el('span', 'tag', 'draft'));
          if (firstText(prChecks.review_state)) {
            prRow.appendChild(el('span', 'tag', firstText(prChecks.review_state)));
          }
          if (prChecks.auto_merge) prRow.appendChild(el('span', 'tag', 'auto-merge'));
        }
        if (checksText) prRow.appendChild(el('span', 'row-detail-text', checksText));
        blk.appendChild(prRow);
        target.appendChild(blk);
      }

      if (Array.isArray(item.milestones) && item.milestones.length > 0) {
        const ul = el('ul', 'row-detail-list');
        for (const ms of item.milestones) {
          if (!ms || typeof ms !== 'object') continue;
          const summary = firstText(ms.summary);
          const phase = firstText(ms.phase);
          if (!summary && !phase) continue;
          const li = el('li', 'ms-item');
          li.appendChild(el('span', `ms-dot ${milestoneTone(ms.status)}`));
          if (phase) li.appendChild(el('strong', '', phase));
          if (summary) li.appendChild(el('span', '', summary));
          if (firstText(ms.at)) li.appendChild(el('span', 'card-sub ms-at', firstText(ms.at)));
          ul.appendChild(li);
        }
        if (ul.childNodes.length > 0) {
          hasAny = true;
          const blk = el('div', 'row-detail-block');
          blk.appendChild(el('div', 'row-detail-label', 'Recent Milestones'));
          blk.appendChild(ul);
          target.appendChild(blk);
        }
      }

      if (Array.isArray(item.recent_notes) && item.recent_notes.length > 0) {
        const ul = el('ul', 'row-detail-list row-notes-list');
        for (const note of item.recent_notes) {
          const text = firstText(note);
          if (!text) continue;
          ul.appendChild(el('li', 'row-note-item', text));
        }
        if (ul.childNodes.length > 0) {
          hasAny = true;
          const blk = el('div', 'row-detail-block');
          blk.appendChild(el('div', 'row-detail-label', 'Recent Notes'));
          blk.appendChild(ul);
          target.appendChild(blk);
        }
      }

      if (!hasAny) {
        target.appendChild(
          el(
            'div',
            'row-detail-empty',
            'No recent milestones, notes, worker status, or PR checks recorded.',
          ),
        );
      }
      if (target !== details) details.appendChild(target);
    };

    const createRowDetailsShell = (domId) => {
      const details = el('div', 'row-details hidden');
      details.id = domId;
      details.setAttribute('data-row-details', '1');
      return details;
    };

    const SECTION_LABELS = Object.assign(Object.create(null), {
      'in-progress': 'In Progress',
      fleet: 'Fleet Threads',
      questions: 'Questions',
      delegations: 'Delegations',
    });

    const applySectionFilter = (section, opts) => {
      const ctrl = state.filterControllers[section];
      if (ctrl) ctrl.apply(opts);
    };

    const setupSectionFilterBar = (section) => {
      if (!filtersApi) return null;
      const sectionEl = document.getElementById(section);
      const hostEl = document.getElementById(`${section}-filter`);
      if (!sectionEl || !hostEl) return null;

      let filterState = filtersApi.loadSectionFilter(window.localStorage, section);
      const label = SECTION_LABELS[section] || section;

      clearChildren(hostEl);
      const bar = el('div', 'sec-filter');
      bar.setAttribute('data-filter-bar', section);

      const topRow = el('div', 'sec-filter-row');
      const searchInput = el('input', 'filter-search-input');
      searchInput.type = 'search';
      searchInput.setAttribute('data-filter-search', section);
      searchInput.setAttribute('aria-label', `Filter ${label}`);
      searchInput.setAttribute('placeholder', 'Filter ID, title, #PR, repo, stage, status…');
      searchInput.setAttribute('autocomplete', 'off');
      searchInput.setAttribute('spellcheck', 'false');
      searchInput.value = filterState.query;
      topRow.appendChild(searchInput);

      const meta = el('div', 'sec-filter-meta hidden');
      meta.setAttribute('data-filter-meta', section);
      const countEl = el('span', 'filter-count');
      countEl.setAttribute('data-filter-count', section);
      countEl.setAttribute('role', 'status');
      countEl.setAttribute('aria-live', 'polite');
      const clearBtn = el('button', 'btn btn-xs filter-clear-btn', 'Clear');
      clearBtn.type = 'button';
      clearBtn.setAttribute('data-filter-clear', section);
      meta.appendChild(countEl);
      meta.appendChild(clearBtn);
      topRow.appendChild(meta);
      bar.appendChild(topRow);

      const chipsRow = el('div', 'sec-filter-chips');
      chipsRow.setAttribute('role', 'group');
      chipsRow.setAttribute('aria-label', `Filter ${label} by stage or repo`);

      const stageButtons = new Map();
      for (const chip of filtersApi.STAGE_CHIPS) {
        const btn = el('button', 'filter-chip', chip.label);
        btn.type = 'button';
        btn.setAttribute('data-filter-stage-chip', chip.id);
        btn.setAttribute('aria-pressed', 'false');
        btn.addEventListener('click', () => {
          filterState = filtersApi.toggleStageChip(filterState, chip.id);
          filtersApi.saveSectionFilter(window.localStorage, section, filterState);
          apply();
        });
        stageButtons.set(chip.id, btn);
        chipsRow.appendChild(btn);
      }

      const repoWrap = el('span', 'filter-repo-chips hidden');
      repoWrap.setAttribute('data-filter-repos', section);
      chipsRow.appendChild(repoWrap);
      bar.appendChild(chipsRow);

      const emptyNotice = el('div', 'sec-empty filter-no-match hidden');
      emptyNotice.setAttribute('data-filter-empty', section);
      bar.appendChild(emptyNotice);

      hostEl.appendChild(bar);

      let lastRepoSig = '';
      let lastRepoItemsRef = null;
      let lastRepoActiveKey = '';

      const syncStageButtons = () => {
        for (const [chipId, btn] of stageButtons.entries()) {
          const pressed = filterState.stages.includes(chipId);
          btn.classList.toggle('active', pressed);
          btn.setAttribute('aria-pressed', pressed ? 'true' : 'false');
        }
      };

      const syncRepoButtons = (items, useRefCache) => {
        const activeKey = filterState.repos.join(',');
        if (useRefCache && items === lastRepoItemsRef && activeKey === lastRepoActiveKey) {
          return;
        }
        const chips = filtersApi.deriveRepoChips(items, section, filterState.repos);
        lastRepoItemsRef = useRefCache ? items : null;
        lastRepoActiveKey = activeKey;
        const sig = chips
          .map((c) => `${c.id}|${c.label}|${filterState.repos.includes(c.id) ? 1 : 0}`)
          .join('\n');
        if (sig === lastRepoSig) return;
        lastRepoSig = sig;
        clearChildren(repoWrap);
        if (chips.length === 0) {
          repoWrap.classList.add('hidden');
          return;
        }
        repoWrap.classList.remove('hidden');
        for (const chip of chips) {
          const pressed = filterState.repos.includes(chip.id);
          const btn = el('button', pressed ? 'filter-chip filter-chip-repo active' : 'filter-chip filter-chip-repo', chip.label);
          btn.type = 'button';
          btn.setAttribute('data-filter-repo-chip', chip.id);
          btn.setAttribute('aria-pressed', pressed ? 'true' : 'false');
          btn.addEventListener('click', () => {
            filterState = filtersApi.toggleRepoChip(filterState, chip.id);
            filtersApi.saveSectionFilter(window.localStorage, section, filterState);
            apply();
          });
          repoWrap.appendChild(btn);
        }
      };

      const apply = (opts) => {
        const forceRender = Boolean(opts && opts.forceRender);
        const prepared =
          typeof filtersApi.prepareFilterState === 'function'
            ? filtersApi.prepareFilterState(filterState)
            : null;
        const active = prepared ? prepared.active : filtersApi.hasActiveFilter(filterState);
        const store = state.sectionStore[section];

        if (store && store.listEl && typeof store.buildCard === 'function') {
          const normItems = store.normItems;
          const total = store.items.length;

          syncStageButtons();
          syncRepoButtons(normItems, true);

          if (total === 0) {
            if (forceRender || store.renderedMode !== 'empty') {
              clearChildren(store.listEl);
              store.listEl.appendChild(el('div', 'sec-empty', store.emptyText));
              store.cardNodes = [];
              store.renderedMode = 'empty';
            }
            bar.classList.toggle('hidden', !active);
            meta.classList.toggle('hidden', !active);
            countEl.textContent = active ? 'Showing 0 of 0' : '';
            emptyNotice.classList.add('hidden');
            emptyNotice.textContent = '';
            return;
          }

          let shown = 0;
          if (total <= store.limit) {
            if (forceRender || store.renderedMode !== 'all' || !store.cardNodes) {
              clearChildren(store.listEl);
              const frag = makeFragment();
              const target = frag || store.listEl;
              const nodes = new Array(total);
              for (let i = 0; i < total; i += 1) {
                const card = getStoreCard(store, i);
                nodes[i] = card;
                target.appendChild(card);
              }
              if (frag) store.listEl.appendChild(frag);
              store.cardNodes = nodes;
              store.renderedMode = 'all';
            }
            for (let i = 0; i < total; i += 1) {
              const match =
                !active ||
                (prepared
                  ? filtersApi.matchesPreparedFilter(normItems[i], prepared, section)
                  : filtersApi.matchesFilter(normItems[i], filterState, section));
              store.cardNodes[i].classList.toggle('hidden', !match);
              if (match) shown += 1;
            }
          } else if (!active) {
            if (forceRender || store.renderedMode !== 'window') {
              clearChildren(store.listEl);
              const cap = Math.min(total, store.limit);
              const frag = makeFragment();
              const target = frag || store.listEl;
              for (let i = 0; i < cap; i += 1) {
                target.appendChild(getStoreCard(store, i));
              }
              store.renderedCount = cap;
              if (cap < total) {
                target.appendChild(
                  buildWindowMoreFooter(section, cap, total, () =>
                    appendNextWindow(section, store, null),
                  ),
                );
              }
              if (frag) store.listEl.appendChild(frag);
              store.cardNodes = null;
              store.renderedMode = 'window';
            }
            shown = total;
          } else {
            const matchedIdx = [];
            for (let i = 0; i < total; i += 1) {
              const match = prepared
                ? filtersApi.matchesPreparedFilter(normItems[i], prepared, section)
                : filtersApi.matchesFilter(normItems[i], filterState, section);
              if (match) matchedIdx.push(i);
            }
            shown = matchedIdx.length;
            clearChildren(store.listEl);
            const cap = Math.min(shown, store.filterLimit);
            const frag = makeFragment();
            const target = frag || store.listEl;
            for (let k = 0; k < cap; k += 1) {
              const origIdx = matchedIdx[k];
              target.appendChild(getStoreCard(store, origIdx));
            }
            if (cap < shown) {
              target.appendChild(
                buildWindowMoreFooter(section, cap, shown, () => {
                  store.filterLimit += LIST_WINDOW_STEP;
                  apply({ forceRender: true });
                }),
              );
            }
            if (frag) store.listEl.appendChild(frag);
            store.cardNodes = null;
            store.renderedMode = 'filtered';
          }

          bar.classList.toggle('hidden', total === 0 && !active);
          meta.classList.toggle('hidden', !active);
          countEl.textContent = active ? `Showing ${shown} of ${total}` : '';
          const noMatch = active && total > 0 && shown === 0;
          emptyNotice.classList.toggle('hidden', !noMatch);
          emptyNotice.textContent = noMatch ? `No matching items (0 of ${total}).` : '';
          return;
        }

        const cards = findDescendantsByAttr(sectionEl, 'data-filter-item');
        const items = cards.map((card) => filtersApi.readFilterItemFromElement(card, section));
        const ssrTruncated = isSSRSectionTruncated(section);
        const ssrTotal = getSSRSectionTotal(section);
        const moreEl = getSSRWindowMoreEl(sectionEl, section);

        syncStageButtons();
        syncRepoButtons(items, false);

        let shown = 0;
        for (let i = 0; i < cards.length; i += 1) {
          const match =
            !active ||
            (prepared
              ? filtersApi.matchesPreparedFilter(items[i], prepared, section)
              : filtersApi.matchesFilter(items[i], filterState, section));
          cards[i].classList.toggle('hidden', !match);
          if (match) shown += 1;
        }

        if (moreEl) {
          moreEl.classList.toggle('hidden', active);
        }

        if (section === 'questions') {
          const parkedEl = document.getElementById('parked');
          if (parkedEl) {
            const parkedCards = findDescendantsByAttr(parkedEl, 'data-filter-item');
            const parkedVisible = parkedCards.some((c) => !c.classList.contains('hidden'));
            parkedEl.classList.toggle('hidden', active && !parkedVisible);
          }
        }

        const total = ssrTotal !== null && ssrTotal > cards.length ? ssrTotal : cards.length;
        bar.classList.toggle('hidden', total === 0 && !active);
        meta.classList.toggle('hidden', !active);
        countEl.textContent = active ? `Showing ${shown} of ${total}` : '';
        const noMatch = active && total > 0 && shown === 0;
        emptyNotice.classList.toggle('hidden', !noMatch);
        emptyNotice.textContent = noMatch ? `No matching items (0 of ${total}).` : '';

        if (active && ssrTruncated) {
          ensureSectionStoreHydrated(section);
        }
      };

      searchInput.addEventListener('input', () => {
        filterState = filtersApi.normalizeFilterState({
          query: searchInput.value,
          stages: filterState.stages,
          repos: filterState.repos,
        });
        filtersApi.saveSectionFilter(window.localStorage, section, filterState);
        apply();
      });

      searchInput.addEventListener('keydown', (ev) => {
        if (ev.key === 'Escape' && searchInput.value) {
          if (typeof ev.preventDefault === 'function') ev.preventDefault();
          searchInput.value = '';
          filterState = filtersApi.normalizeFilterState({
            query: '',
            stages: filterState.stages,
            repos: filterState.repos,
          });
          filtersApi.saveSectionFilter(window.localStorage, section, filterState);
          apply();
        }
      });

      clearBtn.addEventListener('click', () => {
        filterState = filtersApi.emptyFilterState();
        searchInput.value = '';
        filtersApi.saveSectionFilter(window.localStorage, section, filterState);
        apply();
        if (typeof searchInput.focus === 'function') searchInput.focus();
      });

      const controller = { apply, searchInput, bar, getState: () => filterState };
      state.filterControllers[section] = controller;
      apply();
      return controller;
    };

    const bindSSRWindowExpandButton = (btn) => {
      if (!btn || btn.getAttribute('data-window-expand-bound') === '1') return;
      btn.setAttribute('data-window-expand-bound', '1');
      btn.addEventListener('click', () => {
        const section = firstText(btn.getAttribute('data-window-expand'));
        if (!section) return;
        const existingStore = state.sectionStore[section];
        if (existingStore) {
          appendNextWindow(section, existingStore, getSectionAfterRender(section));
          return;
        }
        if (btn.disabled) return;
        const cfg = WINDOWED_SECTIONS[section];
        const listEl = cfg?.list?.();
        const moreEl = listEl ? getSSRWindowMoreEl(listEl, section) : null;
        const shownAttr = parseNonNegInt(moreEl?.getAttribute?.('data-window-shown'));
        const renderedCards = listEl && cfg ? findDescendantsByAttr(listEl, cfg.itemAttr).length : 0;
        const currentShown = Math.max(shownAttr ?? 0, renderedCards, LIST_WINDOW_STEP);
        const prevLimit = state.sectionLimits[section];
        const desired = Math.max(currentShown, prevLimit || LIST_WINDOW_STEP) + LIST_WINDOW_STEP;
        state.sectionLimits[section] = desired;
        const origText = btn.textContent;
        btn.disabled = true;
        btn.textContent = 'Loading…';

        ensureSectionStoreHydrated(section)
          .then((ok) => {
            const store = state.sectionStore[section];
            if (!ok || !store) {
              if (prevLimit === undefined) delete state.sectionLimits[section];
              else state.sectionLimits[section] = prevLimit;
              btn.disabled = false;
              btn.textContent = origText;
              return;
            }
            if (store.limit < desired) {
              store.limit = desired;
              state.sectionLimits[section] = desired;
              if (state.filterControllers[section]) {
                applySectionFilter(section, { forceRender: true });
              } else {
                renderSectionStoreFallback(section, getSectionAfterRender(section));
              }
            }
          })
          .catch(() => {
            if (prevLimit === undefined) delete state.sectionLimits[section];
            else state.sectionLimits[section] = prevLimit;
            btn.disabled = false;
            btn.textContent = origText;
          });
      });
    };

    const hydrateSSRInteractiveRows = () => {
      for (const secId of ['questions', 'ready', 'delegations', 'in-progress', 'fleet']) {
        const secEl = document.getElementById(secId);
        if (!secEl) continue;
        for (const btn of findDescendantsByAttr(secEl, 'data-ask-bead')) {
          bindAskButton(btn);
        }
      }
      for (const btn of document.querySelectorAll('[data-ask-bead]')) {
        bindAskButton(btn);
      }
      for (const btn of document.querySelectorAll('[data-window-expand]')) {
        bindSSRWindowExpandButton(btn);
      }
      if (taskLinksApi && typeof taskLinksApi.bindTaskLinkStopPropagation === 'function') {
        for (const link of document.querySelectorAll('[data-task-link]')) {
          taskLinksApi.bindTaskLinkStopPropagation(link);
        }
      }

      if (dom.delegationsPending) {
        for (const row of findDescendantsByAttr(dom.delegationsPending, 'data-handoff-id')) {
          const id = firstText(row.getAttribute('data-handoff-id'));
          if (id) bindHandoffRowExpand(row, id);
        }
      }

      for (const [secName, listEl] of [
        ['in-progress', dom.inProgressList],
        ['fleet', dom.fleetList],
      ]) {
        if (!listEl) continue;
        for (const card of findDescendantsByAttr(listEl, 'data-expand-bead')) {
          if (card.tagName !== 'ARTICLE') continue;
          const bead = firstText(card.getAttribute('data-expand-bead'));
          const btn = findFirstDescendantByClass(card, 'row-expand-btn');
          const details = findFirstDescendantByClass(card, 'row-details');
          if (bead && btn && details) {
            bindRowExpandToggle(card, btn, details, secName, bead);
          }
        }
      }
    };

    const buildInProgressCard = (item, idx) => {
      const bead = firstText(item.bead);
      const card = el('article', 'fleet-row vis-card');
      if (bead) {
        card.setAttribute('data-vis-bead', bead);
        card.setAttribute('data-expand-section', 'in-progress');
        card.setAttribute('data-expand-bead', bead);
      }
      applyFilterAttrs(card, {
        id: bead,
        bead,
        title: firstText(item.title),
        repo: firstText(item.repo),
        stage: firstText(item.stage),
        status: firstText(item.status) || 'in_progress',
        group: firstText(item.group),
        'agent-kind': firstText(item.agent_kind),
        'agent-status': firstText(item.agent_status),
        'pr-number': Number(item.pr_number) > 0 ? Number(item.pr_number) : '',
        'pr-url': safeExternalURL(item.pr_url),
        checks: firstText(item.checks),
        'review-state': firstText(item.review_state),
        level: firstText(item.level),
      });

      const domId = `row-details-in-progress-${idx}`;

      const head = el('div', 'fleet-row-head');
      if (bead) head.appendChild(buildTaskBadgeNode(bead, 'bead'));
      const prio = typeof item.priority === 'number' && Number.isFinite(item.priority) ? item.priority : 0;
      head.appendChild(el('span', 'tag prio-tag', `P${prio}`));
      const prog = item.child_progress;
      if (prog && Number(prog.total) > 0) {
        const lbl = firstText(prog.label) || `${Number(prog.done) || 0}/${Number(prog.total)}`;
        head.appendChild(el('span', 'tag med mono', lbl));
      } else if (firstText(item.stage)) {
        const stage = firstText(item.stage);
        const tone = stageBadgeTone(stage);
        head.appendChild(el('span', tone ? `tag ${tone}` : 'tag', stage));
      }
      if (firstText(item.age)) {
        const ageEl = el('span', 'tag age-tag', firstText(item.age));
        const openAge = firstText(item.open_age);
        if (openAge && openAge !== firstText(item.age)) {
          ageEl.setAttribute('title', `Waiting ${firstText(item.age)} · open ${openAge}`);
        }
        head.appendChild(ageEl);
      }
      if (firstText(item.agent_kind)) {
        head.appendChild(
          el('span', 'tag', `${firstText(item.agent_kind)} ${firstText(item.agent_status)}`.trim()),
        );
      }
      appendWorkerRuntimeBadges(head, item);

      let expandBtn = null;
      if (bead) {
        const rowActions = el('span', 'row-head-actions');
        rowActions.appendChild(buildAskButton(bead));
        const nudgeBtn = triageActions?.buildNudgeButton?.(bead, {
          quotaWaitLabel: firstText(item.quota_wait?.label),
        });
        if (nudgeBtn) rowActions.appendChild(nudgeBtn);
        expandBtn = el('button', 'btn btn-xs row-expand-btn', 'Details ▾');
        expandBtn.type = 'button';
        expandBtn.setAttribute('data-expand-section', 'in-progress');
        expandBtn.setAttribute('data-expand-bead', bead);
        expandBtn.setAttribute('aria-expanded', 'false');
        expandBtn.setAttribute('aria-controls', domId);
        expandBtn.setAttribute('aria-label', `Toggle details for ${bead}`);
        rowActions.appendChild(expandBtn);
        head.appendChild(rowActions);
      }
      card.appendChild(head);

      if (firstText(item.title)) {
        card.appendChild(el('div', 'fleet-row-title', firstText(item.title)));
      }
      const barEl = buildProgressBarEl(prog);
      if (barEl) card.appendChild(barEl);

      const sub = el('div', 'fleet-row-sub');
      const ipAutoBtn = autonomyMenu?.buildBadgeButton('in-progress', bead, item.level, item.autonomy);
      if (ipAutoBtn) {
        sub.appendChild(ipAutoBtn);
      } else if (firstText(item.level)) {
        sub.appendChild(el('span', '', firstText(item.level)));
      }
      appendPRLink(sub, item.pr_number, item.pr_url);
      if (firstText(item.checks)) sub.appendChild(el('span', '', firstText(item.checks)));
      if (firstText(item.review_state)) sub.appendChild(el('span', '', firstText(item.review_state)));
      if (sub.childNodes.length > 0) card.appendChild(sub);

      const details = createRowDetailsShell(domId);
      card.appendChild(details);
      if (bead && expandBtn) {
        bindRowExpandToggle(card, expandBtn, details, 'in-progress', bead, () =>
          populateRowDetailsEl(details, item),
        );
      }
      return card;
    };

    const renderCatchupSection = (catchup) => {
      if (!catchup || !dom.catchupHeadline) return;
      if (dom.catchupActions) state.catchupHydrated = true;
      dom.catchupHeadline.textContent = String(catchup.headline || '');
      const line = (parent, text, cls) => {
        if (!text) return;
        const el = document.createElement('div');
        if (cls) el.className = cls;
        el.textContent = text;
        parent.append(el);
      };
      const renderHistory = (root, lines, label) => {
        if (!root) return;
        root.replaceChildren();
        const values = Array.isArray(lines) ? lines.filter(Boolean) : [];
        if (!values.length) return;
        const details = document.createElement('details');
        details.className = 'catchup-history';
        const summary = document.createElement('summary');
        summary.textContent = `${label} (${values.length})`;
        details.append(summary);
        values.forEach((value) => line(details, value));
        root.append(details);
      };
      renderHistory(dom.catchupDecided, catchup.decided, 'Decided without you');
      renderHistory(dom.catchupChanges, catchup.changes, 'Changes');
      if (dom.catchupClear) {
        dom.catchupClear.hidden = !catchup.clear_path;
        if (catchup.clear_path) dom.catchupClear.dataset.catchupClear = String(catchup.clear_path);
      }
      if (dom.catchupActions && window.qmBacklogDecision?.renderQueue) {
        window.qmBacklogDecision.renderQueue(dom.catchupActions, catchup);
      } else if (dom.catchupActions) {
        dom.catchupActions.replaceChildren();
        for (const a of Array.isArray(catchup.actions) ? catchup.actions : []) {
          if (!a || typeof a !== 'object') continue;
          const card = document.createElement('article');
          card.className = 'card';
          card.setAttribute('data-catchup-task', String(a.task || ''));
          line(card, `${a.task || ''} · ${a.kind || ''}${typeof a.class === 'number' && a.class >= 0 ? ` · C${a.class}` : ''}`, 'card-meta');
          line(card, a.title, 'fleet-row-title');
          line(card, a.question);
          if (Array.isArray(a.options) && a.options.length) {
            line(card, a.options.map((o, i) => `${i + 1} ${o}`).join(' · '));
          }
          if (Number(a.recommendation) > 0) {
            line(card, `pick: ${a.recommendation}${a.recommendation_label ? ` — ${a.recommendation_label}` : ''}`);
          }
          line(card, a.command ? `run: ${a.command}` : '');
          line(card, a.evidence);
          line(card, a.answer);
          dom.catchupActions.append(card);
        }
      }
      if (dom.catchupRunning) {
        dom.catchupRunning.replaceChildren();
        const groups = Array.isArray(catchup.running_groups) ? catchup.running_groups : [];
        if (groups.length) {
          for (const g of groups) {
            if (!g || typeof g !== 'object') continue;
            const group = document.createElement('div');
            group.className = 'catchup-running-group';
            const head = document.createElement('strong');
            head.textContent = `${g.next || 'nobody'} · ${g.count || 0}`;
            group.append(head);
            for (const r of Array.isArray(g.tasks) ? g.tasks : []) {
              line(group, `${r.task || ''} · ${r.state || ''}${r.detail ? ` · ${r.detail}` : ''}`);
            }
            if (Number(g.count) > (g.tasks || []).length) {
              line(group, `+${Number(g.count) - (g.tasks || []).length} more below`, 'catchup-group-note');
            }
            dom.catchupRunning.append(group);
          }
        } else {
          for (const r of Array.isArray(catchup.running) ? catchup.running : []) {
            if (!r || typeof r !== 'object') continue;
            line(dom.catchupRunning, `${r.task || ''} · ${r.state || ''} · next: ${r.next || ''}${r.detail ? ` · ${r.detail}` : ''}`);
          }
        }
        if (Number(catchup.parked_count) > 0) {
          line(dom.catchupRunning, `${catchup.parked_count} parked not shown.`);
        }
      }
    };

    const renderInProgressSection = (items) => {
      if (!dom.inProgressList) return;
      const list = Array.isArray(items) ? items : [];
      if (dom.inProgressCount) dom.inProgressCount.textContent = String(list.length);
      if (dom.inProgressHeadCount) dom.inProgressHeadCount.textContent = String(list.length);
      if (dom.inProgressPill) dom.inProgressPill.classList.toggle('has', list.length > 0);
      const valid = list.filter((item) => item && typeof item === 'object');
      dom.inProgressList.setAttribute('data-total-count', String(valid.length));
      const normItems = filtersApi
        ? valid.map((item) => filtersApi.normalizeFilterItem(item, 'in-progress'))
        : [];
      const prev = state.sectionStore['in-progress'];
      const limit = prev ? prev.limit : state.sectionLimits['in-progress'] || LIST_WINDOW_STEP;
      state.sectionStore['in-progress'] = {
        listEl: dom.inProgressList,
        items: valid,
        normItems,
        emptyText: 'No beads currently in progress.',
        limit,
        filterLimit: prev ? prev.filterLimit : LIST_WINDOW_STEP,
        renderedCount: 0,
        buildCard: buildInProgressCard,
        cardNodes: null,
        renderedMode: '',
      };
      if (state.filterControllers['in-progress']) {
        applySectionFilter('in-progress', { forceRender: true });
      } else {
        renderSectionStoreFallback('in-progress', null);
      }
    };

    const buildFleetCard = (item, idx) => {
      const bead = firstText(item.bead);
      const card = el('article', 'fleet-row');
      if (bead) {
        card.setAttribute('data-fleet-bead', bead);
        card.setAttribute('data-expand-section', 'fleet');
        card.setAttribute('data-expand-bead', bead);
      }
      applyFilterAttrs(card, {
        id: bead,
        bead,
        title: firstText(item.title),
        repo: firstText(item.repo),
        stage: firstText(item.stage),
        status: firstText(item.status),
        group: firstText(item.group),
        'state-kind': firstText(item.state_kind),
        waiting: firstText(item.waiting),
        gate: firstText(item.gate),
        'agent-kind': firstText(item.agent_kind),
        'agent-status': firstText(item.agent_status),
        'pr-number': Number(item.pr_number) > 0 ? Number(item.pr_number) : '',
        'pr-url': safeExternalURL(item.pr_url),
        checks: firstText(item.checks),
        'review-state': firstText(item.review_state),
        level: firstText(item.level),
      });

      const domId = `row-details-fleet-${idx}`;

      const head = el('div', 'fleet-row-head');
      if (bead) head.appendChild(buildTaskBadgeNode(bead, 'bead'));
      const grp = firstText(item.group);
      if (grp) {
        const gTone = fleetGroupBadgeTone(grp);
        head.appendChild(el('span', gTone ? `tag ${gTone}` : 'tag', grp));
      }
      const prog = item.child_progress;
      if (prog && Number(prog.total) > 0) {
        const lbl = firstText(prog.label) || `${Number(prog.done) || 0}/${Number(prog.total)}`;
        head.appendChild(el('span', 'tag med mono', lbl));
      } else if (firstText(item.stage)) {
        const stage = firstText(item.stage);
        const sTone = stageBadgeTone(stage);
        head.appendChild(el('span', sTone ? `tag ${sTone}` : 'tag', stage));
      }
      if (firstText(item.age)) head.appendChild(el('span', 'tag age-tag', firstText(item.age)));
      if (firstText(item.agent_kind)) {
        head.appendChild(
          el('span', 'tag', `${firstText(item.agent_kind)} ${firstText(item.agent_status)}`.trim()),
        );
      }
      appendWorkerRuntimeBadges(head, item);
      if (item.stale) head.appendChild(el('span', 'tag warn', 'stale'));

      let expandBtn = null;
      if (bead) {
        const rowActions = el('span', 'row-head-actions');
        rowActions.appendChild(buildAskButton(bead));
        const nudgeBtn = triageActions?.buildNudgeButton?.(bead, {
          quotaWaitLabel: firstText(item.quota_wait?.label),
        });
        if (nudgeBtn) rowActions.appendChild(nudgeBtn);
        expandBtn = el('button', 'btn btn-xs row-expand-btn', 'Details ▾');
        expandBtn.type = 'button';
        expandBtn.setAttribute('data-expand-section', 'fleet');
        expandBtn.setAttribute('data-expand-bead', bead);
        expandBtn.setAttribute('aria-expanded', 'false');
        expandBtn.setAttribute('aria-controls', domId);
        expandBtn.setAttribute('aria-label', `Toggle details for ${bead}`);
        rowActions.appendChild(expandBtn);
        head.appendChild(rowActions);
      }
      card.appendChild(head);

      if (firstText(item.title)) {
        card.appendChild(el('div', 'fleet-row-title', firstText(item.title)));
      }
      const barEl = buildProgressBarEl(prog);
      if (barEl) card.appendChild(barEl);

      const sub = el('div', 'fleet-row-sub');
      const fleetAutoBtn = autonomyMenu?.buildBadgeButton('fleet', bead, item.level, item.autonomy);
      if (fleetAutoBtn) {
        sub.appendChild(fleetAutoBtn);
      } else if (firstText(item.level)) {
        sub.appendChild(el('span', '', firstText(item.level)));
      }
      appendPRLink(sub, item.pr_number, item.pr_url);
      if (firstText(item.checks)) sub.appendChild(el('span', '', firstText(item.checks)));
      if (firstText(item.review_state)) sub.appendChild(el('span', '', firstText(item.review_state)));
      if (sub.childNodes.length > 0) card.appendChild(sub);

      const details = createRowDetailsShell(domId);
      card.appendChild(details);
      if (bead && expandBtn) {
        bindRowExpandToggle(card, expandBtn, details, 'fleet', bead, () =>
          populateRowDetailsEl(details, item),
        );
      }
      return card;
    };

    const renderFleetSection = (items, counts) => {
      if (!dom.fleetList) return;
      const list = Array.isArray(items) ? items : [];
      const total = typeof counts?.total_threads === 'number' ? counts.total_threads : list.length;
      if (dom.fleetCount) dom.fleetCount.textContent = String(total);
      if (dom.fleetHeadCount) dom.fleetHeadCount.textContent = String(total);
      if (dom.mobileFleetBadge) dom.mobileFleetBadge.textContent = String(total);
      if (dom.fleetPill) dom.fleetPill.classList.toggle('has', Boolean(counts?.working > 0));

      if (dom.fleetSummary) {
        clearChildren(dom.fleetSummary);
        const badges = [
          ['waiting', 'Waiting', 'high'],
          ['working', 'Working', 'med'],
          ['ready', 'Ready', 'ok'],
          ['failing', 'Failing', 'crit'],
          ['review', 'Review', 'med'],
          ['blocked', 'Blocked', 'crit'],
          ['queued', 'Queued', ''],
        ];
        let anyBadge = false;
        if (counts && total > 0) {
          for (const [field, lbl, tone] of badges) {
            const n = Number(counts[field]);
            if (Number.isFinite(n) && n > 0) {
              anyBadge = true;
              dom.fleetSummary.appendChild(el('span', tone ? `tag ${tone}` : 'tag', `${lbl} ${n}`));
            }
          }
        }
        dom.fleetSummary.classList.toggle('hidden', !anyBadge);
      }

      const valid = list.filter((item) => item && typeof item === 'object');
      dom.fleetList.setAttribute('data-total-count', String(valid.length));
      const normItems = filtersApi
        ? valid.map((item) => filtersApi.normalizeFilterItem(item, 'fleet'))
        : [];
      const prev = state.sectionStore.fleet;
      const limit = prev ? prev.limit : state.sectionLimits.fleet || LIST_WINDOW_STEP;
      state.sectionStore.fleet = {
        listEl: dom.fleetList,
        items: valid,
        normItems,
        emptyText: 'No active fleet threads.',
        limit,
        filterLimit: prev ? prev.filterLimit : LIST_WINDOW_STEP,
        renderedCount: 0,
        buildCard: buildFleetCard,
        cardNodes: null,
        renderedMode: '',
      };
      if (state.filterControllers.fleet) {
        applySectionFilter('fleet', { forceRender: true });
      } else {
        renderSectionStoreFallback('fleet', null);
      }
    };

    const buildDelegationCard = (d) => {
      const id = firstText(d.id);
      const bead = firstText(d.bead);
      const beads = Array.isArray(d.beads) ? d.beads.map((b) => firstText(b)).filter(Boolean) : [];
      const askBead = bead || beads[0] || '';
      const st = d.canceled ? 'canceled' : firstText(d.state);
      const needsAck = Boolean(d.needs_ack) && !state.ackedIds[id] && !state.liveAckedIds[id];

      const card = el('article', 'fleet-row');
      if (id) card.setAttribute('data-delegation-id', id);
      if (st) card.setAttribute('data-delegation-state', st);
      if (bead) card.setAttribute('data-delegation-bead', bead);
      if (needsAck) card.setAttribute('data-delegation-needs-ack', '1');
      applyFilterAttrs(card, {
        id,
        bead,
        beads: beads.join(','),
        title: firstText(d.goal),
        subtitle: firstText(d.summary, d.error),
        repo: firstText(d.repo),
        'pr-number': Number(d.pr_number) > 0 ? Number(d.pr_number) : '',
        'pr-url': safeExternalURL(d.pr_url),
        status: st,
        'needs-ack': needsAck ? '1' : '',
        canceled: d.canceled ? '1' : '',
      });

      const head = el('div', 'fleet-row-head');
      if (id) head.appendChild(el('span', 'bead', id));
      if (st) {
        const tone = delegationStateTone(d.state, d.canceled);
        head.appendChild(el('span', tone ? `tag ${tone}` : 'tag', st));
      }
      if (bead) head.appendChild(buildTaskBadgeNode(bead, 'tag mono'));
      if (needsAck) head.appendChild(el('span', 'tag warn dlg-unacked-tag', 'unacked'));
      if (askBead) {
        const rowActions = el('span', 'row-head-actions');
        rowActions.appendChild(buildAskButton(askBead));
        head.appendChild(rowActions);
      }
      card.appendChild(head);

      if (firstText(d.goal)) card.appendChild(el('div', 'dlg-goal', firstText(d.goal)));
      if (firstText(d.summary)) card.appendChild(el('div', 'dlg-summary', firstText(d.summary)));
      if (firstText(d.error)) card.appendChild(el('div', 'dlg-summary dlg-error', firstText(d.error)));

      const sub = el('div', 'fleet-row-sub');
      const updated = formatShortTime(d.updated_at);
      if (updated) sub.appendChild(el('span', '', `Updated ${updated}`));
      if (beads.length > 0) {
        const beadsSpan = el('span', '', '');
        beadsSpan.appendChild(document.createTextNode('Beads: '));
        for (let bi = 0; bi < beads.length; bi += 1) {
          if (bi > 0) beadsSpan.appendChild(document.createTextNode(', '));
          beadsSpan.appendChild(buildTaskBadgeNode(beads[bi], 'mono'));
        }
        sub.appendChild(beadsSpan);
      }
      if (sub.childNodes.length > 0) card.appendChild(sub);

      if (needsAck && id) {
        const actions = el('div', 'actions');
        const ackBtn = el('button', 'btn btn-sm', 'Ack result');
        ackBtn.type = 'button';
        ackBtn.setAttribute('data-desk-ack', id);
        ackBtn.disabled = !state.alive || state.revoked;
        ackBtn.addEventListener('click', () => ackResultIds([id], ackBtn));
        actions.appendChild(ackBtn);
        card.appendChild(actions);
      }
      return card;
    };

    const renderDelegationsSection = (items, counts) => {
      if (!dom.delegationsList) return;
      const list = Array.isArray(items) ? items : [];
      const activeD = Number(counts?.active_delegations) || 0;
      const parkedD = Number(counts?.parked_delegations) || 0;
      const recentD = Number(counts?.recent_delegations) || 0;
      const total = activeD + parkedD + recentD || list.length;
      state.activeDelegationsCount = activeD;
      if (dom.delegationsCount) dom.delegationsCount.textContent = String(total);
      if (dom.delegationsHeadCount) dom.delegationsHeadCount.textContent = String(total);
      syncDelegationsPillHighlight();

      if (dom.delegationsSummary) {
        dom.delegationsSummary.setAttribute('data-active-count', String(activeD));
        clearChildren(dom.delegationsSummary);
        if (total > 0) {
          dom.delegationsSummary.appendChild(el('span', 'tag med', `Active ${activeD}`));
          dom.delegationsSummary.appendChild(el('span', 'tag warn', `Parked ${parkedD}`));
          dom.delegationsSummary.appendChild(el('span', 'tag', `Recent ${recentD}`));
          dom.delegationsSummary.classList.remove('hidden');
        } else {
          dom.delegationsSummary.classList.add('hidden');
        }
      }

      const valid = list.filter((d) => d && typeof d === 'object');
      dom.delegationsList.setAttribute('data-total-count', String(valid.length));
      const normItems = filtersApi
        ? valid.map((d) => {
            const id = firstText(d.id);
            const needsAck = Boolean(d.needs_ack) && !state.ackedIds[id] && !state.liveAckedIds[id];
            return filtersApi.normalizeFilterItem(
              {
                ...d,
                state: d.canceled ? 'canceled' : firstText(d.state),
                needs_ack: needsAck,
              },
              'delegations',
            );
          })
        : [];
      const prev = state.sectionStore.delegations;
      const limit = prev ? prev.limit : state.sectionLimits.delegations || LIST_WINDOW_STEP;
      state.sectionStore.delegations = {
        listEl: dom.delegationsList,
        items: valid,
        normItems,
        emptyText: 'No active, parked, or recent delegations.',
        limit,
        filterLimit: prev ? prev.filterLimit : LIST_WINDOW_STEP,
        renderedCount: 0,
        buildCard: buildDelegationCard,
        cardNodes: null,
        renderedMode: '',
      };
      if (state.filterControllers.delegations) {
        applySectionFilter('delegations', { forceRender: true });
      } else {
        renderSectionStoreFallback('delegations', null);
      }
    };

    const buildStaleTriageCard = (item) => {
      const bead = firstText(item.bead);
      const signal = firstText(item.signal) || 'prioritize';
      const reason = firstText(item.reason);
      const card = el('article', 'fleet-row vis-card triage-card');
      if (bead) card.setAttribute('data-triage-bead', bead);
      card.setAttribute('data-triage-signal', signal);
      if (reason) card.setAttribute('data-triage-reason', reason);

      const head = el('div', 'fleet-row-head');
      if (bead) head.appendChild(buildTaskBadgeNode(bead, 'bead'));
      const prio = typeof item.priority === 'number' && Number.isFinite(item.priority) ? item.priority : 0;
      head.appendChild(el('span', 'tag prio-tag', `P${prio}`));
      const tone = triageSignalTone(signal);
      head.appendChild(el('span', tone ? `tag ${tone}` : 'tag', signal));
      if (firstText(item.age)) {
        const ageEl = el('span', 'tag age-tag', firstText(item.age));
        const openAge = firstText(item.open_age);
        if (openAge && openAge !== firstText(item.age)) {
          ageEl.setAttribute('title', `Waiting ${firstText(item.age)} · open ${openAge}`);
        }
        head.appendChild(ageEl);
      }
      if (firstText(item.group)) {
        head.appendChild(el('span', 'tag', firstText(item.group)));
      }
      if (bead) {
        const closeBtn = triageActions?.buildCloseButton?.('stale-triage', bead, {
          signal,
          reason,
        });
        if (closeBtn) {
          const rowActions = el('span', 'row-head-actions');
          rowActions.appendChild(closeBtn);
          head.appendChild(rowActions);
        }
      }
      card.appendChild(head);

      if (firstText(item.title)) {
        card.appendChild(el('div', 'fleet-row-title', firstText(item.title)));
      }
      const sub = el('div', 'fleet-row-sub');
      if (reason) sub.appendChild(el('span', '', reason));
      appendPRLink(sub, item.pr_number, item.pr_url);
      if (sub.childNodes.length > 0) card.appendChild(sub);
      return card;
    };

    const renderStaleTriageSection = (items) => {
      if (!dom.staleList) return;
      triageActions?.captureActiveFocus?.(dom.staleList);
      const list = Array.isArray(items) ? items : [];
      if (dom.staleCount) dom.staleCount.textContent = String(list.length);
      if (dom.staleHeadCount) dom.staleHeadCount.textContent = String(list.length);
      if (dom.stalePill) dom.stalePill.classList.toggle('has-warn', list.length > 0);
      const valid = list.filter((item) => item && typeof item === 'object');
      dom.staleList.setAttribute('data-total-count', String(valid.length));
      const prev = state.sectionStore['stale-triage'];
      let limit = prev ? prev.limit : state.sectionLimits['stale-triage'] || LIST_WINDOW_STEP;
      if (triageActions?.hasOpenClose?.() && valid.length > limit) {
        for (let i = limit; i < valid.length; i += 1) {
          const b = firstText(valid[i]?.bead);
          if (b && triageActions.getOpenDraft?.('stale-triage', b)?.open) {
            limit = i + 1;
          }
        }
      }
      state.sectionStore['stale-triage'] = {
        listEl: dom.staleList,
        items: valid,
        normItems: [],
        emptyText: 'No items open or waiting longer than 7 days.',
        limit,
        filterLimit: LIST_WINDOW_STEP,
        renderedCount: 0,
        buildCard: buildStaleTriageCard,
        cardNodes: null,
        renderedMode: '',
      };
      renderSectionStoreFallback('stale-triage', () => {
        triageActions?.reconcileSection?.('stale-triage', dom.staleList);
      });
    };

    const removeClosedBeadCardsFromDOM = (closedBead) => {
      const bead = firstText(closedBead);
      if (!bead) return;
      clearDeskJSONCache();

      if (dom.staleList) {
        const staleStore = state.sectionStore['stale-triage'];
        let removedStale = false;
        let remainingStale = 0;
        let renderedRemaining = 0;
        if (staleStore && Array.isArray(staleStore.items)) {
          const beforeLen = staleStore.items.length;
          staleStore.items = staleStore.items.filter((item) => firstText(item?.bead) !== bead);
          staleStore.cardCache = null;
          remainingStale = staleStore.items.length;
          if (remainingStale < beforeLen) {
            removedStale = true;
            for (const card of findDescendantsByAttr(dom.staleList, 'data-triage-bead')) {
              if (firstText(card.getAttribute('data-triage-bead')) === bead) {
                card.parentNode?.removeChild?.(card);
                if (staleStore.renderedCount > 0) staleStore.renderedCount -= 1;
              }
            }
          }
        } else {
          const ssrTotal = getSSRSectionTotal('stale-triage');
          const staleCards = findDescendantsByAttr(dom.staleList, 'data-triage-bead');
          let removedCount = 0;
          for (const card of staleCards) {
            if (firstText(card.getAttribute('data-triage-bead')) === bead) {
              card.parentNode?.removeChild?.(card);
              removedCount += 1;
            } else {
              renderedRemaining += 1;
            }
          }
          if (removedCount > 0) {
            removedStale = true;
            if (ssrTotal !== null && ssrTotal > staleCards.length) {
              remainingStale = Math.max(renderedRemaining, ssrTotal - removedCount);
            } else {
              remainingStale = renderedRemaining;
            }
          }
        }
        if (removedStale) {
          dom.staleList.setAttribute('data-total-count', String(remainingStale));
          if (dom.staleCount) dom.staleCount.textContent = String(remainingStale);
          if (dom.staleHeadCount) dom.staleHeadCount.textContent = String(remainingStale);
          if (dom.stalePill) dom.stalePill.classList.toggle('has-warn', remainingStale > 0);
          if (remainingStale === 0) {
            clearChildren(dom.staleList);
            dom.staleList.appendChild(
              el('div', 'sec-empty', 'No items open or waiting longer than 7 days.'),
            );
            if (staleStore) staleStore.renderedCount = 0;
          } else if (staleStore) {
            const last = dom.staleList.lastChild;
            if (
              last &&
              typeof last.getAttribute === 'function' &&
              last.getAttribute('data-window-more') === 'stale-triage'
            ) {
              dom.staleList.removeChild(last);
            }
            if (staleStore.renderedCount === 0) {
              renderSectionStoreFallback('stale-triage', () => {
                triageActions?.reconcileSection?.('stale-triage', dom.staleList);
              });
            } else if (staleStore.renderedCount < remainingStale) {
              dom.staleList.appendChild(
                buildWindowMoreFooter('stale-triage', staleStore.renderedCount, remainingStale, () =>
                  appendNextWindow('stale-triage', staleStore, () => {
                    triageActions?.reconcileSection?.('stale-triage', dom.staleList);
                  }),
                ),
              );
            }
          } else {
            const moreEl = getSSRWindowMoreEl(dom.staleList, 'stale-triage');
            if (moreEl) {
              if (renderedRemaining < remainingStale) {
                const remHidden = remainingStale - renderedRemaining;
                moreEl.setAttribute('data-window-shown', String(renderedRemaining));
                moreEl.setAttribute('data-window-total', String(remainingStale));
                const statusEl = findFirstDescendantByClass(moreEl, 'list-window-status');
                if (statusEl) {
                  statusEl.textContent = `Showing ${renderedRemaining} of ${remainingStale}`;
                }
                const expandBtn = findDescendantsByAttr(moreEl, 'data-window-expand')[0];
                if (expandBtn && !expandBtn.disabled) {
                  expandBtn.textContent = `Show more (${remHidden} remaining)`;
                }
              } else {
                moreEl.parentNode?.removeChild?.(moreEl);
              }
            }
            if (renderedRemaining === 0 && remainingStale > 0) {
              ensureSectionStoreHydrated('stale-triage');
            }
          }
        }
      }

      const questionsSec = document.getElementById('questions');
      if (questionsSec) {
        let removedQ = false;
        for (const card of findDescendantsByAttr(questionsSec, 'data-question-bead')) {
          if (firstText(card.getAttribute('data-question-bead')) === bead) {
            card.parentNode?.removeChild?.(card);
            removedQ = true;
          }
        }
        if (removedQ) {
          const qList = document.getElementById('questions-list');
          const activeLeft = qList ? findDescendantsByAttr(qList, 'data-question-bead').length : 0;
          if (qList && activeLeft === 0) {
            clearChildren(qList);
            qList.appendChild(
              el('div', 'sec-empty', 'No active beads waiting on a human decision or command.'),
            );
          }
          const parkedEl = document.getElementById('parked');
          const parkedCards = parkedEl ? findDescendantsByAttr(parkedEl, 'data-question-bead') : [];
          const parkedLeft = parkedCards.length;
          if (parkedEl) {
            if (parkedLeft === 0) {
              parkedEl.classList.add('hidden');
            } else {
              let summaryEl = null;
              for (const child of parkedEl.childNodes || []) {
                if (child && child.nodeType === 1 && child.tagName === 'SUMMARY') {
                  summaryEl = child;
                  break;
                }
              }
              if (summaryEl) {
                let snoozed = 0;
                let dormant = 0;
                for (const card of parkedCards) {
                  const meta = findFirstDescendantByClass(card, 'card-meta');
                  let kind = '';
                  for (const node of meta?.childNodes || []) {
                    if (node && node.nodeType === 1 && node.classList?.contains?.('tag')) {
                      const txt = firstText(node.textContent).toLowerCase();
                      if (txt.startsWith('snoozed')) {
                        kind = 'snoozed';
                        break;
                      }
                      if (txt.startsWith('dormant')) {
                        kind = 'dormant';
                        break;
                      }
                    }
                  }
                  if (kind === 'snoozed') snoozed += 1;
                  else if (kind === 'dormant') dormant += 1;
                }
                const parts = [];
                if (snoozed > 0) parts.push(`${snoozed} snoozed`);
                if (dormant > 0) parts.push(`${dormant} dormant`);
                const breakdown =
                  snoozed + dormant === parkedLeft && parts.length > 0
                    ? `${parkedLeft}: ${parts.join(', ')}`
                    : String(parkedLeft);
                summaryEl.textContent = `Parked / Dormant (${breakdown})`;
              }
            }
          }
          const secHead = findFirstDescendantByClass(questionsSec, 'sec-head');
          if (secHead) {
            let heading = null;
            for (const child of secHead.childNodes || []) {
              if (child && child.nodeType === 1 && child.tagName === 'H2') {
                heading = child;
                break;
              }
            }
            const target = heading || secHead.firstChild;
            if (target) {
              target.textContent =
                parkedLeft > 0
                  ? `Needs-Me Questions & Cards — Active (${activeLeft})`
                  : `Needs-Me Questions & Cards (${activeLeft})`;
            }
          }
          for (const link of document.querySelectorAll(
            '.qm-sidebar-nav a[href="#questions"], .badges a[href="#questions"]',
          )) {
            link.classList.toggle('has', activeLeft > 0);
            const cnt = findFirstDescendantByClass(link, 'n');
            if (cnt) cnt.textContent = String(activeLeft);
          }
          for (const link of document.querySelectorAll(
            '.qm-sidebar-nav a[href="#parked"], .badges a[href="#parked"]',
          )) {
            link.classList.toggle('hidden', parkedLeft === 0);
            const cnt = findFirstDescendantByClass(link, 'n');
            if (cnt) cnt.textContent = String(parkedLeft);
          }
          shellControls?.sidebar?.syncNeedsYouBadge?.();
          applySectionFilter('questions');
        }
      }
    };

    const collectInboxResultsFromPayload = (body) => {
      const liveResults = [];
      if (Array.isArray(body?.handoff_results)) {
        for (const hr of body.handoff_results) {
          if (!hr?.id) continue;
          const kind = hr.kind || (hr.state === 'done' ? 'delegation_done' : 'delegation_failed');
          const rec = {
            kind,
            id: hr.id,
            subject: hr.bead || '',
            state: hr.state || '',
            title: hr.title || '',
            summary: hr.summary || '',
            error: hr.error || '',
            needsAck: true,
          };
          upsertDelegationMeta(rec);
          liveResults.push(rec);
        }
      }
      if (Array.isArray(body?.delegations)) {
        for (const d of body.delegations) {
          if (!d?.id) continue;
          const st = d.canceled ? 'canceled' : d.state || '';
          const rec = {
            kind: st === 'done' ? 'delegation_done' : 'delegation_failed',
            id: d.id,
            subject: d.bead || '',
            state: st,
            title: d.goal || '',
            summary: d.summary || '',
            error: d.error || '',
            needsAck: Boolean(d.needs_ack),
          };
          upsertDelegationMeta(rec);
          if (d.needs_ack) liveResults.push(rec);
        }
      }
      return liveResults;
    };

    const applyOverflowReconcile = (liveResults) => {
      const merged = [];
      const seen = Object.create(null);
      for (const raw of liveResults || []) {
        const norm = normalizeActionableRef(raw);
        if (!norm || state.liveAckedIds[norm.id] || seen[norm.id]) continue;
        seen[norm.id] = true;
        merged.push(norm);
      }
      for (const ref of state.handoffRefs) {
        if (!ref || ref.fromSSR || state.liveAckedIds[ref.id] || seen[ref.id]) continue;
        seen[ref.id] = true;
        merged.push(ref);
      }
      state.handoffRefs = merged;
      state.ssrHandoffRefs = merged.map((ref) => ({ ...ref, fromSSR: true }));
    };

    const refreshDelegationMetadata = (reconcileOverflow) => {
      if (state.revoked) return Promise.resolve(false);
      if (reconcileOverflow) state.pendingOverflowReconcile = true;
      const reqSeq = ++state.inboxMetaSeq;
      let promise;
      promise = (async () => {
        try {
          const headers = { Accept: 'application/json' };
          if (state.deskJSONETag && Array.isArray(state.lastLiveResults)) {
            headers['If-None-Match'] = state.deskJSONETag;
          }
          const resp = await fetch('/desk.json', {
            method: 'GET',
            credentials: 'same-origin',
            headers,
            cache: 'no-store',
          });
          if (resp.status === 403 || resp.status === 401) {
            state.revoked = true;
            state.connection = 'revoked';
            cancelStream();
            renderAll();
            return false;
          }
          const respETag =
            typeof resp.headers?.get === 'function'
              ? firstText(resp.headers.get('etag') || resp.headers.get('ETag'))
              : '';
          if (resp.status === 304) {
            if (state.revoked || reqSeq !== state.inboxMetaSeq) return false;
            if (respETag) state.deskJSONETag = respETag;
            if (state.pendingOverflowReconcile && Array.isArray(state.lastLiveResults)) {
              state.pendingOverflowReconcile = false;
              applyOverflowReconcile(state.lastLiveResults);
              renderPendingDelegations();
            }
            return true;
          }
          const raw = await resp.text();
          if (state.revoked || reqSeq !== state.inboxMetaSeq || !resp.ok) {
            return false;
          }
          const shouldReconcile = state.pendingOverflowReconcile;
          if (raw && raw === state.lastDeskJSONRaw && Array.isArray(state.lastLiveResults)) {
            if (respETag) state.deskJSONETag = respETag;
            if (shouldReconcile) {
              state.pendingOverflowReconcile = false;
              applyOverflowReconcile(state.lastLiveResults);
              renderPendingDelegations();
            }
            return true;
          }
          let body = null;
          try {
            body = JSON.parse(raw);
          } catch {
            return false;
          }
          if (!body) return false;
          state.lastDeskJSONRaw = raw;
          if (respETag) state.deskJSONETag = respETag;
          state.pendingOverflowReconcile = false;
          const liveResults = collectInboxResultsFromPayload(body);
          state.lastLiveResults = liveResults;
          if (body.catchup) {
            renderCatchupSection(body.catchup);
          }
          if (
            Object.prototype.hasOwnProperty.call(body, 'in_progress') ||
            body.fleet_counts
          ) {
            renderInProgressSection(body.in_progress);
          }
          if (
            Object.prototype.hasOwnProperty.call(body, 'stale_triage') ||
            body.fleet_counts
          ) {
            renderStaleTriageSection(body.stale_triage);
          }
          if (
            dom.fleetList &&
            (Object.prototype.hasOwnProperty.call(body, 'fleet') || body.fleet_counts)
          ) {
            renderFleetSection(body.fleet, body.fleet_counts);
          }
          if (
            dom.delegationsList &&
            (Object.prototype.hasOwnProperty.call(body, 'delegations') || body.fleet_counts)
          ) {
            renderDelegationsSection(body.delegations, body.fleet_counts);
          }
          applySectionFilter('questions');
          autonomyMenu?.updateFromSnapshot?.(body);
          triageActions?.updateFromSnapshot?.(body);
          taskLinkResolver?.seedFromSnapshot?.(body);
          shellControls?.sidebar?.updateFromSnapshot?.(body);
          if (shouldReconcile) {
            applyOverflowReconcile(liveResults);
          }
          renderPendingDelegations();
          scrollFollow.onLayoutChange();
          return true;
        } catch {
          // Best-effort metadata enrichment; fallback labels remain visible.
          return false;
        } finally {
          if (state.inflightMetaPromise === promise) {
            state.inflightMetaPromise = null;
          }
        }
      })();
      state.inflightMetaPromise = promise;
      return promise;
    };
    window.qmDeskRefreshCatchup = () => refreshDelegationMetadata(false);
    // The Catch-up queue reuses the existing merge-draft and ack flows for
    // its ready-PR and delegation-result items. Both resolve lazily, so the
    // queue can render before the triage controller exists.
    window.qmDeskQueueHooks = {
      merge: (bead, pr) => { triageActions?.buildReadyMergeButton?.(bead, pr)?.click(); },
      ack: (id, btn) => ackResultIds([id], btn),
      acked: (id) => !!(state.ackedIds[id] || state.liveAckedIds[id]),
    };

    const ensureSectionStoreHydrated = async (section) => {
      if (state.revoked) return false;
      if (section && state.sectionStore[section]) return true;
      if (!section && !hasAnyTruncatedSSRSection()) return true;
      if (state.inflightMetaPromise) {
        while (state.inflightMetaPromise) {
          await state.inflightMetaPromise;
          if (section ? state.sectionStore[section] : !hasAnyTruncatedSSRSection()) {
            return true;
          }
        }
      }
      if (state.revoked) return false;
      await refreshDelegationMetadata(false);
      while (state.inflightMetaPromise) {
        await state.inflightMetaPromise;
      }
      return section ? Boolean(state.sectionStore[section]) : !hasAnyTruncatedSSRSection();
    };

    const ensureInputEntry = (input, source = input.kind) => {
      const { input_id: inputId, text, attachments } = input;
      const record = source === 'snapshot' || source === 'post';
      // A state event dates the transition, never the prompt.
      const at = input.admitted_at || (source === 'input_admitted' && input.at);
      const stateStr = record ? input.state : input.input_state;
      const errMsg = record ? input.error : input.error && input.notice;
      const existing = state.inputsById[inputId];
      if (existing) {
        if (text && !existing.text) existing.text = text;
        if (Array.isArray(attachments) && attachments.length > 0) {
          existing.attachments = attachments;
        }
        if (
          stateStr &&
          (source === 'snapshot' || inputStateRank(stateStr) >= inputStateRank(existing.state))
        ) {
          existing.state = stateStr;
        }
        if (errMsg) existing.error = errMsg;
        if (at && (record || !existing.at)) existing.at = at;
        if (source === 'input_admitted' && state.pendingEchoes.delete(existing)) {
          state.items.push(existing);
        }
        return existing;
      }
      const entry = {
        type: 'user',
        inputId,
        text: text || '',
        attachments: Array.isArray(attachments) ? attachments : [],
        state: stateStr || 'admitted',
        error: errMsg || '',
        at: at || '',
      };
      state.inputsById[inputId] = entry;
      // A POST may beat earlier stream events. Show it immediately, but let
      // input_admitted place the same bubble at its actual sequence position.
      if (source === 'post') state.pendingEchoes.add(entry);
      else state.items.push(entry);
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
        streaming: true,
        segments: [],
        blockStart: 0,
        toolsById: Object.create(null),
        at: ev.at || '',
      };
      state.turnsById[key] = entry;
      state.items.push(entry);
      return entry;
    };

    const closeTurnOpenSegments = (turn, markToolsStopped) => {
      turn.streaming = false;
      for (const seg of turn.segments) {
        if (seg.kind === 'text' || seg.kind === 'thinking') {
          seg.streaming = false;
        } else if (markToolsStopped && seg.kind === 'tool' && !seg.tool.done) {
          seg.tool.done = true;
          seg.tool.error = true;
        }
      }
    };

    const appendTurnSegment = (turn, ev, segment) => {
      // A busy turn can span several prompts. Leave earlier content in place
      // and start a new display block at the first event of the next segment.
      // The live turn still owns all segments for tool updates and settlement.
      if (state.items.at(-1) !== turn) {
        const index = state.items.indexOf(turn);
        const segments = turn.segments.slice(turn.blockStart);
        if (segments.length) {
          state.items[index] = { ...turn, segments, blockStart: 0, streaming: false };
        } else {
          state.items.splice(index, 1); // Empty turn_start placeholder.
        }
        turn.blockStart = turn.segments.length;
        turn.at = ev.at || '';
        state.items.push(turn);
      }
      turn.segments.push(segment);
    };

    const appendThinkingDelta = (turn, ev) => {
      const delta = ev.delta;
      if (!delta) return;
      const last = turn.segments[turn.segments.length - 1];
      if (last && last.kind === 'thinking' && last.streaming) {
        last.text += delta;
        return;
      }
      appendTurnSegment(turn, ev, {
        kind: 'thinking',
        id: `${turn.turnId}:seg-${turn.segments.length}`,
        text: delta,
        streaming: true,
      });
    };

    const appendTextDelta = (turn, ev) => {
      const delta = ev.delta;
      if (!delta) return;
      const last = turn.segments[turn.segments.length - 1];
      if (last && last.kind === 'text' && last.streaming) {
        last.text += delta;
        return;
      }
      appendTurnSegment(turn, ev, {
        kind: 'text',
        text: delta,
        streaming: true,
        error: false,
      });
    };

    const finalizeAssistantMessage = (turn, ev) => {
      let openText = null;
      for (let i = turn.segments.length - 1; i >= 0; i -= 1) {
        const seg = turn.segments[i];
        if (seg.kind === 'thinking' && seg.streaming) {
          seg.streaming = false;
        } else if (seg.kind === 'text' && seg.streaming && !openText) {
          openText = seg;
        }
      }
      const msgText = ev.text || '';
      if (openText) {
        openText.text = msgText || openText.text;
        openText.streaming = false;
        openText.error = Boolean(ev.error);
      } else if (msgText) {
        appendTurnSegment(turn, ev, {
          kind: 'text',
          text: msgText,
          streaming: false,
          error: Boolean(ev.error),
        });
      }
      if (ev.at) turn.at = ev.at;
    };

    const settleTurnsForInput = (inputId, settleAll) => {
      for (const item of state.items) {
        if (item.type !== 'assistant' || !item.streaming) continue;
        if (settleAll || !inputId || item.inputId === inputId) {
          closeTurnOpenSegments(item, settleAll);
        }
      }
    };

    const applyInputStateEvent = (ev, fromSnapshot) => {
      const entry = ensureInputEntry(ev);
      // A prompt queued during a busy turn is accepted into that turn, and
      // the daemon then reports it as the active input.
      const steeredTurn = ev.turn_id ? state.turnsById[ev.turn_id] : null;
      if (steeredTurn && ev.input_id && ev.input_state === 'accepted') {
        (steeredTurn.steeredInputIds ||= new Set()).add(ev.input_id);
      }
      if (fromSnapshot) return;

      if (ev.input_state === 'inflight' || ev.input_state === 'accepted') {
        state.activeInputId = ev.input_id || state.activeInputId;
        state.busy = true;
        state.phase = 'busy';
      } else if (
        ev.input_state === 'rejected' ||
        ev.input_state === 'uncertain' ||
        ev.input_state === 'completed'
      ) {
        if (!state.activeInputId || state.activeInputId === ev.input_id) {
          state.activeInputId = '';
          state.busy = false;
          if (state.alive && state.phase === 'busy') state.phase = 'idle';
        }
        if (ev.input_state === 'uncertain') {
          settleTurnsForInput(ev.input_id, true);
        } else if (ev.input_state === 'rejected') {
          settleTurnsForInput(ev.input_id, false);
        }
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
      const callId = ev.tool_call_id || `tool-${ev.seq || tTool.segments.length}`;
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
        appendTurnSegment(tTool, ev, { kind: 'tool', tool });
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
        if (ev.stream_id) state.streamId = ev.stream_id;
        if (typeof ev.seq === 'number' && ev.seq > state.lastSeq) {
          state.lastSeq = ev.seq;
          if (state.streamId) state.cursor = `${state.streamId}:${state.lastSeq}`;
        }
        if (ev.session_id) state.sessionId = ev.session_id;
        if (ev.generation) state.generation = ev.generation;
      }

      switch (ev.kind) {
        case 'input_admitted':
          ensureInputEntry(ev);
          break;
        case 'input_state':
          applyInputStateEvent(ev, fromSnapshot);
          break;
        case 'turn_start': {
          if (!fromSnapshot) {
            state.busy = true;
            state.phase = 'busy';
            if (ev.input_id) state.activeInputId = ev.input_id;
          }
          const turn = ensureTurnEntry(ev.turn_id, ev);
          turn.streaming = true;
          break;
        }
        case 'assistant_thinking_delta': {
          const turn = ensureTurnEntry(ev.turn_id, ev);
          appendThinkingDelta(turn, ev);
          break;
        }
        case 'assistant_text_delta': {
          const turn = ensureTurnEntry(ev.turn_id, ev);
          appendTextDelta(turn, ev);
          break;
        }
        case 'assistant_message': {
          const turn = ensureTurnEntry(ev.turn_id, ev);
          finalizeAssistantMessage(turn, ev);
          break;
        }
        case 'tool_start':
        case 'tool_update':
        case 'tool_end':
          applyToolEvent(ev);
          break;
        case 'turn_end': {
          if (!fromSnapshot) {
            state.busy = false;
            if (state.alive && state.phase === 'busy') state.phase = 'idle';
            if (ev.input_id && ev.input_id === state.activeInputId) state.activeInputId = '';
          }
          const turn = state.turnsById[ev.turn_id];
          if (turn) closeTurnOpenSegments(turn, false);
          break;
        }
        case 'handoff_refs':
          state.items.push({
            type: 'handoff',
            at: ev.at || '',
            refs: Array.isArray(ev.refs) ? ev.refs : [],
            overflow: ev.refs_overflow || 0,
          });
          if (!fromSnapshot && Array.isArray(ev.refs)) {
            const hasOverflow = (ev.refs_overflow || 0) > 0;
            const mergedAny = mergeActionableHandoffRefs(ev.refs);
            if (hasOverflow) {
              refreshDelegationMetadata(true);
            } else if (mergedAny) {
              const needsMeta = state.handoffRefs.some(
                (ref) => !state.liveAckedIds[ref.id] && resolveDelegationResult(ref).needsMetaRefresh,
              );
              if (needsMeta) {
                refreshDelegationMetadata(false);
              }
            }
          }
          break;
        case 'desk_ack': {
          const ids = Array.isArray(ev.ack_ids) ? ev.ack_ids : [];
          for (const id of ids) {
            state.ackedIds[id] = true;
            if (!fromSnapshot) {
              state.liveAckedIds[id] = true;
              delete state.optimisticAckedIds[id];
              delete state.expandedHandoffs[id];
            }
          }
          if (!fromSnapshot && ids.length > 0) {
            state.handoffRefs = state.handoffRefs.filter((ref) => !state.liveAckedIds[ref.id]);
            state.ssrHandoffRefs = state.ssrHandoffRefs.filter((ref) => !state.liveAckedIds[ref.id]);
            markDelegationListCardsAcked(ids);
            clearDeskJSONCache();
          }
          state.items.push({
            type: 'notice',
            at: ev.at || '',
            text: ev.notice || `Acknowledged ${ids.join(', ')}`,
            error: false,
          });
          break;
        }
        case 'session_rotated':
          if (!fromSnapshot) {
            const wasRotating = state.rotating || state.phase === 'rotating';
            state.rotating = false;
            if (ev.new_session_id) state.sessionId = ev.new_session_id;
            if (state.alive && state.phase === 'rotating') state.phase = 'idle';
            if (wasRotating) setComposerNotice('Model context rotated. Earlier timeline preserved.', '');
          }
          state.items.push({
            type: 'rotated',
            at: ev.at || '',
            oldSessionId: ev.old_session_id || '',
            newSessionId: ev.new_session_id || '',
            reason: ev.reason || '',
          });
          break;
        case 'daemon_notice':
          if (!fromSnapshot && ev.error && (state.rotating || state.phase === 'rotating')) {
            state.rotating = false;
            if (state.alive && state.phase === 'rotating') state.phase = 'idle';
          }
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

    const reconcileReplayedTurns = (st) => {
      const activeTurnInput = st.active_input || st.in_flight_input || '';
      let keepTurn = null;
      if (st.alive && st.busy) {
        for (let i = state.items.length - 1; i >= 0; i -= 1) {
          const item = state.items[i];
          if (item.type !== 'assistant' || !item.streaming) continue;
          if (
            !activeTurnInput ||
            item.inputId === activeTurnInput ||
            item.steeredInputIds?.has(activeTurnInput)
          ) {
            keepTurn = item;
            break;
          }
        }
      }
      for (const item of state.items) {
        if (item.type === 'assistant' && item.streaming && item !== keepTurn) {
          closeTurnOpenSegments(item, true);
        }
      }
    };

    const applySnapshot = (snap) => {
      if (!snap || typeof snap !== 'object') return;
      state.items = [];
      state.inputsById = Object.create(null);
      state.pendingEchoes.clear();
      state.turnsById = Object.create(null);
      state.ackedIds = Object.create(null);
      state.liveAckedIds = Object.create(null);

      // Events are a contiguous tail. A transition without its admission
      // belongs before that tail, in the daemon's original admission order.
      // Keep unrelated, older completed inputs outside the history window.
      const events = Array.isArray(snap.events) ? snap.events : [];
      const inputs = Array.isArray(snap.inputs) ? snap.inputs : [];
      const admitted = new Set();
      const updated = new Set();
      for (const ev of events) {
        if (ev?.kind === 'input_admitted') admitted.add(ev.input_id);
        if (ev?.kind === 'input_state') updated.add(ev.input_id);
      }
      const isPending = (rec) => ['admitted', 'inflight', 'accepted', 'uncertain'].includes(rec.state);
      const tailStart = Date.parse(events[0]?.at);
      for (const rec of inputs) {
        if (!rec?.input_id || admitted.has(rec.input_id)) continue;
        if (updated.has(rec.input_id) || (isPending(rec) && Date.parse(rec.admitted_at) <= tailStart)) {
          ensureInputEntry(rec, 'snapshot');
        }
      }
      for (const ev of events) applyEvent(ev, true);

      // Overlay authoritative durable state without changing stream order.
      for (const rec of inputs) {
        if (rec?.input_id && (state.inputsById[rec.input_id] || isPending(rec))) {
          ensureInputEntry(rec, 'snapshot');
        }
      }

      // Apply authoritative live status, cursor, uncertain inputs, and handoff refs LAST
      // so historical events never clobber current live state.
      const st = snap.status || {};
      state.alive = Boolean(st.alive);
      state.phase = st.phase || 'none';
      state.busy = Boolean(st.busy);
      state.rotating = state.phase === 'rotating';
      state.sessionId = st.session_id || '';
      state.generation = st.generation || '';
      state.activeInputId = st.active_input || st.in_flight_input || '';
      state.streamId = snap.stream_id || st.stream_id || '';
      state.lastSeq = typeof snap.last_seq === 'number' ? snap.last_seq : 0;
      state.cursor = snap.cursor || (state.streamId ? `${state.streamId}:${state.lastSeq}` : '');
      state.uncertain = Array.isArray(snap.uncertain_inputs) ? snap.uncertain_inputs.slice() : [];
      state.inboxMetaSeq += 1;
      state.pendingOverflowReconcile = false;
      state.handoffOverflow = snap.handoff_overflow || 0;
      state.handoffRefs = [];
      if (Array.isArray(snap.handoff_refs)) {
        mergeActionableHandoffRefs(snap.handoff_refs);
      }
      if (state.handoffOverflow > 0 && state.ssrHandoffRefs.length > 0) {
        mergeActionableHandoffRefs(state.ssrHandoffRefs.map((ref) => ({ ...ref, fromSSR: true })));
      }

      reconcileReplayedTurns(st);

      // Never overwrite dom.input.value: unsent drafts remain strictly client-owned.
      state.connection = state.alive ? 'connecting' : 'offline';
      renderAll();

      const needsMeta = state.handoffRefs.some(
        (ref) => !state.liveAckedIds[ref.id] && resolveDelegationResult(ref).needsMetaRefresh,
      );
      if (state.handoffOverflow > 0 || needsMeta) {
        refreshDelegationMetadata(state.handoffOverflow > 0);
      } else if (dom.catchupActions && !state.catchupHydrated) {
        // The server renders every backlog card as a no-JS fallback. Fetch
        // the same snapshot once on startup so it becomes the interactive
        // one-at-a-time queue instead of leaving its links to the panel's
        // still-empty client state.
        refreshDelegationMetadata(false);
      } else if (hasAnyTruncatedSSRSection()) {
        ensureSectionStoreHydrated();
      }
    };

    const populateAssistantTextBubble = (bubble, seg) => {
      clearChildren(bubble);
      bubble.textContent = '';
      const text = visibleAssistantText(seg, state.responsesOnly);
      const md = window.qmDeskMarkdown;
      if (state.renderMarkdown && md && typeof md.renderMarkdown === 'function') {
        bubble.className = seg.error ? 'msg-bubble err md-body' : 'msg-bubble md-body';
        md.renderMarkdown(document, bubble, text, taskLinkResolver?.markdownOptions?.());
      } else {
        bubble.className = seg.error ? 'msg-bubble err msg-raw' : 'msg-bubble msg-raw';
        if (taskLinkResolver && typeof taskLinkResolver.renderLinkedText === 'function') {
          taskLinkResolver.renderLinkedText(document, bubble, text, {
            useTextContentWhenPlain: true,
          });
        } else {
          bubble.textContent = text;
        }
      }
    };

    const rerenderAssistantTextBubbles = () => {
      if (!dom.timeline) return;
      scrollFollow.updateTimelineDom(() => {
        for (const ref of state.textBubbleRefs) {
          populateAssistantTextBubble(ref.node, ref.seg);
        }
      });
    };

    const setMarkdownMode = (enabled) => {
      const next = Boolean(enabled);
      if (state.renderMarkdown === next) return;
      state.renderMarkdown = next;
      storageSet(window.localStorage, MARKDOWN_KEY, next ? 'markdown' : 'raw');
      syncFormatControls();
      rerenderAssistantTextBubbles();
    };

    const setResponsesOnlyMode = (enabled) => {
      const next = Boolean(enabled);
      if (state.responsesOnly === next) return;
      state.responsesOnly = next;
      storageSet(window.localStorage, ACTIVITY_MODE_KEY, next ? 'responses' : 'all');
      syncActivityControls();
      renderTimeline();
    };

    const renderAssistantTurn = (item) => {
      const responsesOnly = state.responsesOnly;
      const wrap = el('div', 'msg msg-assistant');
      if (item.turnId) wrap.setAttribute('data-turn-id', item.turnId);
      let renderedContent = false;
      for (let i = item.blockStart; i < item.segments.length; i += 1) {
        const seg = item.segments[i];
        if (seg.kind === 'thinking') {
          if (responsesOnly) continue;
          renderedContent = true;
          const details = el('details', 'msg-thinking');
          if (state.openThinking[seg.id]) details.open = true;
          details.addEventListener('toggle', () => {
            state.openThinking[seg.id] = details.open;
            scrollFollow.onContentResize();
          });
          details.appendChild(el('summary', '', seg.streaming ? 'Thinking…' : 'Thinking'));
          details.appendChild(el('pre', '', seg.text));
          wrap.appendChild(details);
        } else if (seg.kind === 'tool') {
          if (responsesOnly) continue;
          renderedContent = true;
          const tool = seg.tool;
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
          const toolsBox = el('div', 'msg-tools');
          toolsBox.appendChild(chip);
          wrap.appendChild(toolsBox);
        } else if (hasVisibleTextSegment(seg, responsesOnly)) {
          renderedContent = true;
          const bubble = el('div', 'msg-bubble');
          populateAssistantTextBubble(bubble, seg);
          state.textBubbleRefs.push({ node: bubble, seg });
          wrap.appendChild(bubble);
        }
      }
      if (!renderedContent) {
        if (item.streaming) {
          wrap.appendChild(
            responsesOnly ? buildWorkingIndicatorBubble() : el('div', 'msg-bubble', '…'),
          );
        } else if (responsesOnly) {
          return null;
        }
      }
      const meta = el('div', 'msg-meta');
      if (item.streaming) meta.appendChild(el('span', 'tag med', 'streaming'));
      if (item.model) meta.appendChild(el('span', '', item.model));
      if (item.at) meta.appendChild(el('span', '', formatShortTime(item.at)));
      if (meta.childNodes.length > 0) wrap.appendChild(meta);
      return wrap;
    };

    const renderTimelineItem = (item) => {
      if (item.type === 'user') {
        const wrap = el('div', 'msg msg-user');
        const hasAttachments = Array.isArray(item.attachments) && item.attachments.length > 0;
        if (item.text || !hasAttachments) {
          const userBubble = el('div', 'msg-bubble');
          userBubble.setAttribute('data-user-msg-bubble', '1');
          populateUserTextBubble(userBubble, item.text);
          wrap.appendChild(userBubble);
        }
        if (
          hasAttachments &&
          attachmentsApi &&
          typeof attachmentsApi.renderTimelineAttachments === 'function'
        ) {
          const attNode = attachmentsApi.renderTimelineAttachments(document, item.attachments);
          if (attNode) wrap.appendChild(attNode);
        }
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
        return renderAssistantTurn(item);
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
          const acked = Boolean(state.ackedIds[ref.id] || state.liveAckedIds[ref.id]);
          list.appendChild(buildHandoffRow(ref, true, acked));
        }
        box.appendChild(list);
        return box;
      }

      return el('div', item.error ? 'timeline-notice err' : 'timeline-notice', item.text);
    };

    const renderTimeline = () => {
      if (!dom.timeline) return;
      scrollFollow.updateTimelineDom(() => {
        state.textBubbleRefs = [];
        state.renderedTurnIds = Object.create(null);
        clearChildren(dom.timeline);

        const items = state.pendingEchoes.size ? [...state.items, ...state.pendingEchoes] : state.items;
        if (items.length === 0) {
          const emptyMsg = state.alive
            ? 'Connected to the supervised desk daemon. Send a message below to start a turn.'
            : 'No desk chat history yet.';
          dom.timeline.appendChild(el('div', 'desk-empty', emptyMsg));
          return { empty: true };
        }

        let renderedCount = 0;
        for (const item of items) {
          const node = renderTimelineItem(item);
          if (node) {
            dom.timeline.appendChild(node);
            renderedCount += 1;
            if (item.type === 'assistant' && item.turnId) {
              state.renderedTurnIds[item.turnId] = true;
            }
          }
        }

        if (renderedCount === 0) {
          const hiddenMsg = state.responsesOnly
            ? 'No assistant responses yet — thinking and tool activity hidden. Switch to All to view.'
            : state.alive
              ? 'Connected to the supervised desk daemon. Send a message below to start a turn.'
              : 'No desk chat history yet.';
          dom.timeline.appendChild(el('div', 'desk-empty', hiddenMsg));
          return { empty: true };
        }
        return { empty: false };
      });
    };

    const renderAll = () => {
      syncControls();
      renderBanners();
      renderPendingDelegations();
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
        const resp = await fetch('/desk/snapshot?limit=200', {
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
          const prevSessionId = state.sessionId;
          const turnKey = typeof parsed?.turn_id === 'string' ? parsed.turn_id : '';
          const existingTurn = turnKey ? state.turnsById[turnKey] : null;
          const skipTimelineRebuild =
            state.responsesOnly &&
            isHiddenActivityEvent(parsed) &&
            Boolean(existingTurn) &&
            Boolean(state.renderedTurnIds[turnKey]) &&
            (!parsed.model || parsed.model === existingTurn.model);
          const lastItem = state.items.at(-1);
          applyEvent(parsed, false);
          // Hidden activity can still start a new display block below a
          // queued prompt, which moves the turn and closes its earlier block.
          if (skipTimelineRebuild && state.items.at(-1) === lastItem) {
            if (state.sessionId !== prevSessionId) syncControls();
          } else {
            renderAll();
          }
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
      let url = '/desk/events';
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
      if (!ok && !state.revoked && hasAnyTruncatedSSRSection()) {
        ensureSectionStoreHydrated();
      }
      if (ok && state.alive && !state.revoked) {
        openSSEStream();
      } else if (!state.revoked) {
        scheduleReconnect(10000, true);
      }
    };

    const submitMessage = async () => {
      if (!dom.input || state.sending || !state.alive || state.revoked) return;
      const text = dom.input.value;
      const hasAttachments = Boolean(attachmentsCtrl?.hasPending?.());
      if ((!text || !text.trim()) && !hasAttachments) {
        setComposerNotice('Message cannot be empty.', 'warn');
        return;
      }

      const curSig = currentDraftSignature(text);
      const prevSig = storedPendingSignature();
      let inputId;
      if (draft.pendingInputId && prevSig === curSig) {
        inputId = draft.pendingInputId;
      } else {
        inputId = newInputId();
        draft.pendingInputId = inputId;
        draft.pendingText = text;
        draft.pendingSig = curSig;
        draft.text = text;
        saveDraftState(draft);
      }

      state.sending = true;
      scrollFollow.onMessageSent();
      setComposerNotice(
        hasAttachments ? `Uploading images & submitting ${shortId(inputId)}…` : `Submitting ${shortId(inputId)}…`,
        '',
      );
      syncControls();

      let attachmentIds = [];
      let submittedLocalIds = [];
      if (hasAttachments && attachmentsCtrl) {
        const up = await attachmentsCtrl.uploadPending();
        if (!up.ok) {
          state.sending = false;
          setComposerNotice(up.error || 'Image upload failed.', up.status === 0 ? 'warn' : 'err');
          if (up.status === 401) {
            renderAll();
          } else {
            syncControls();
          }
          return;
        }
        attachmentIds = up.ids;
        submittedLocalIds = Array.isArray(up.localIds) ? up.localIds : [];
        draft.pendingSig = currentDraftSignature(text);
        saveDraftState(draft);
      }

      try {
        const payload = {
          input_id: inputId,
          client_id: clientId,
          text,
        };
        if (attachmentIds.length > 0) {
          payload.attachment_ids = attachmentIds;
        }
        const res = await postJSON('/desk/messages', payload);
        state.sending = false;

        if (res.status === 401) {
          state.revoked = true;
          state.connection = 'revoked';
          setComposerNotice('Session locked (401) — reload to unlock with passkey. Draft preserved.', 'err');
          renderAll();
          return;
        }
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
          clearPendingDraft();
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

        clearPendingDraft();
        if (submittedLocalIds.length > 0) {
          attachmentsCtrl?.clearSubmitted?.(submittedLocalIds);
        }
        if (dom.input.value === text) {
          dom.input.value = '';
          draft.text = '';
          keybindEngine?.resetAfterSend();
        } else {
          draft.text = dom.input.value;
        }
        lastKnownInputBuf = readComposerBuffer();
        saveDraftState(draft);

        if (res.body?.input) {
          ensureInputEntry(res.body.input, 'post');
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
        const res = await postJSON('/desk/rotate', {
          fresh: true,
          reason: 'web_ui',
        });
        if (res.status === 409) {
          state.rotating = false;
          const msg = res.body?.error || 'Cannot rotate while a turn or input is active.';
          setComposerNotice(msg, 'warn');
          syncControls();
          return;
        }
        if (res.status === 503) {
          state.rotating = false;
          state.alive = false;
          state.connection = 'offline';
          setComposerNotice('Desk daemon is offline.', 'warn');
          renderAll();
          return;
        }
        if (!res.ok) {
          state.rotating = false;
          const errMsg = res.body?.error || `Rotate failed (HTTP ${res.status}).`;
          setComposerNotice(errMsg, 'err');
          syncControls();
          return;
        }
        const rotStatus = res.body?.status;
        if (rotStatus?.session_id) {
          state.sessionId = rotStatus.session_id;
        }
        if (rotStatus?.phase) {
          state.phase = rotStatus.phase;
        }
        state.rotating = rotStatus?.phase === 'rotating';
        setComposerNotice(
          state.rotating
            ? 'Rotating model context (timeline preserved)…'
            : 'Model context rotated. Earlier timeline preserved.',
          '',
        );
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
        const res = await postJSON('/desk/reconcile', {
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
      const targetIds = [];
      const seen = Object.create(null);
      for (const raw of ids || []) {
        const id = firstText(raw);
        if (!id || seen[id] || state.optimisticAckedIds[id] || state.liveAckedIds[id]) continue;
        seen[id] = true;
        targetIds.push(id);
      }
      if (targetIds.length === 0) return;

      // Optimistically hide acked pending results immediately; roll back on error.
      const reqStartSeq = ++state.ackEventSeq;
      state.pendingAckError = '';
      for (const id of targetIds) {
        state.optimisticAckedIds[id] = true;
      }
      if (btn) btn.disabled = true;
      syncControls();
      renderPendingDelegations();

      try {
        const res = await postJSON('/desk/ack', { ids: targetIds });
        if (res.status === 401) {
          for (const id of targetIds) {
            delete state.optimisticAckedIds[id];
          }
          state.revoked = true;
          state.connection = 'revoked';
          cancelStream();
          const errMsg =
            res.body?.error || 'Session locked (401) — reload to unlock with passkey.';
          state.pendingAckError = errMsg;
          state.pendingAckErrorSeq = ++state.ackEventSeq;
          setComposerNotice(errMsg, 'err');
          renderAll();
          return;
        }
        if (!res.ok) {
          for (const id of targetIds) {
            delete state.optimisticAckedIds[id];
          }
          const errMsg = res.body?.error || `Ack failed (HTTP ${res.status}).`;
          state.pendingAckError = errMsg;
          state.pendingAckErrorSeq = ++state.ackEventSeq;
          syncControls();
          renderPendingDelegations();
          setComposerNotice(errMsg, 'err');
          return;
        }
        if (state.pendingAckErrorSeq < reqStartSeq) {
          state.pendingAckError = '';
        }
        for (const id of targetIds) {
          delete state.optimisticAckedIds[id];
          delete state.expandedHandoffs[id];
          state.ackedIds[id] = true;
          state.liveAckedIds[id] = true;
        }
        clearDeskJSONCache();
        state.handoffRefs = state.handoffRefs.filter((ref) => !state.liveAckedIds[ref.id]);
        state.ssrHandoffRefs = state.ssrHandoffRefs.filter((ref) => !state.liveAckedIds[ref.id]);
        markDelegationListCardsAcked(targetIds);
        syncControls();
        renderPendingDelegations();
        renderTimeline();
      } catch {
        for (const id of targetIds) {
          delete state.optimisticAckedIds[id];
        }
        const errMsg = 'Network error acknowledging result.';
        state.pendingAckError = errMsg;
        state.pendingAckErrorSeq = ++state.ackEventSeq;
        syncControls();
        renderPendingDelegations();
        setComposerNotice(errMsg, 'err');
      }
    };

    if (autonomyApi && typeof autonomyApi.createAutonomyMenuController === 'function') {
      autonomyMenu = autonomyApi.createAutonomyMenuController({
        document,
        window,
        onApplied: () => {
          clearDeskJSONCache();
          refreshDelegationMetadata(false);
        },
        onUnauthorized: () => {
          state.revoked = true;
          state.connection = 'revoked';
          cancelStream();
          renderAll();
        },
        onNotice: (msg, tone) => {
          setComposerNotice(msg, tone);
        },
      });
    }

    if (triageApi && typeof triageApi.createTriageActionsController === 'function') {
      triageActions = triageApi.createTriageActionsController({
        document,
        window,
        onComposeDraft: (transformFn, noticeMsg) => {
          applyComposerShortcut(transformFn, noticeMsg);
        },
        onClosed: (resp) => {
          removeClosedBeadCardsFromDOM(resp?.bead);
          refreshDelegationMetadata(false);
        },
        onUnauthorized: () => {
          state.revoked = true;
          state.connection = 'revoked';
          cancelStream();
          renderAll();
        },
        onNotice: (msg, tone) => {
          setComposerNotice(msg, tone);
        },
      });
    }

    const rerenderTaskLinkedBubbles = () => {
      const mutate = () => {
        for (const ref of state.textBubbleRefs) {
          populateAssistantTextBubble(ref.node, ref.seg);
        }
        if (dom.timeline) {
          for (const node of findDescendantsByAttr(dom.timeline, 'data-user-msg-bubble')) {
            const text = userBubbleText.get(node);
            if (typeof text === 'string') {
              populateUserTextBubble(node, text);
            }
          }
        }
      };
      if (typeof scrollFollow?.updateTimelineDom === 'function') {
        scrollFollow.updateTimelineDom(mutate);
      } else {
        mutate();
      }
    };

    if (attachmentsApi && typeof attachmentsApi.createAttachmentsController === 'function') {
      attachmentsCtrl = attachmentsApi.createAttachmentsController({
        document,
        window,
        previewEl: dom.attachPreview,
        formEl: dom.form,
        fileInputEl: dom.attachInput,
        attachBtnEl: dom.attachBtn,
        textInputEl: dom.input,
        fetch: (...args) => fetch(...args),
        onChange: () => {
          const curSig = currentDraftSignature(dom.input ? dom.input.value : '');
          const prevSig = storedPendingSignature();
          if (draft.pendingInputId && curSig !== prevSig) {
            clearPendingDraft();
            saveDraftState(draft);
          }
          syncControls();
          scrollFollow.onLayoutChange();
        },
        onNotice: (msg, tone) => {
          setComposerNotice(msg, tone);
        },
        onUnauthorized: () => {
          state.revoked = true;
          state.connection = 'revoked';
          cancelStream();
          renderAll();
        },
      });
    }

    if (taskLinksApi && typeof taskLinksApi.createTaskLinkResolver === 'function') {
      taskLinkResolver = taskLinksApi.createTaskLinkResolver({
        fetch: (...args) => fetch(...args),
        onResolved: () => {
          rerenderTaskLinkedBubbles();
        },
        onUnauthorized: () => {
          state.revoked = true;
          state.connection = 'revoked';
          cancelStream();
          renderAll();
        },
      });
      taskLinkResolver.seedFromDOM(document);
    }

    const applyInitialAskQueryParam = () => {
      if (!taskLinksApi || typeof taskLinksApi.extractAskQueryParams !== 'function') return;
      const loc = window.location;
      if (!loc || typeof loc.search !== 'string' || !loc.search) return;
      const { askId, action } = taskLinksApi.extractAskQueryParams(loc.search);
      if (!askId) return;
      if (action === 'nudge' && triageApi && typeof triageApi.composeNudgeDraft === 'function') {
        let quotaWaitLabel = '';
        for (const btn of document.querySelectorAll('[data-nudge-bead]')) {
          if (firstText(btn.getAttribute('data-nudge-bead')) === askId) {
            quotaWaitLabel = firstText(btn.getAttribute('data-nudge-wait'));
            if (quotaWaitLabel) break;
          }
        }
        applyComposerShortcut(
          (currentText) => triageApi.composeNudgeDraft(currentText, askId, { quotaWaitLabel }),
          `Drafted nudge for ${askId} — review and send when ready.`,
        );
      } else {
        handleAskBead(askId);
      }
      if (
        typeof taskLinksApi.stripAskQueryParams === 'function' &&
        window.history &&
        typeof window.history.replaceState === 'function'
      ) {
        try {
          window.history.replaceState(null, '', taskLinksApi.stripAskQueryParams(loc));
        } catch {
          // Ignore restricted history state updates.
        }
      }
    };

    hydrateDelegationsFromDOM();
    hydrateSSRInteractiveRows();
    autonomyMenu?.hydrateFromDOM?.();
    triageActions?.hydrateFromDOM?.();
    applyInitialAskQueryParam();
    for (const sec of ['in-progress', 'fleet', 'questions', 'delegations']) {
      setupSectionFilterBar(sec);
    }

    for (const btn of document.querySelectorAll('[data-desk-ack]')) {
      btn.addEventListener('click', () => {
        const id = btn.getAttribute('data-desk-ack');
        if (id) ackResultIds([id], btn);
      });
    }
    const bindAckAllBtn = (btn) => {
      if (!btn || btn.getAttribute('data-desk-ack-all-bound') === '1') return;
      btn.setAttribute('data-desk-ack-all-bound', '1');
      btn.addEventListener('click', () => {
        const ids = getVisiblePendingRefs().map((ref) => ref.id);
        if (ids.length > 0) ackResultIds(ids, btn);
      });
    };
    for (const btn of document.querySelectorAll('[data-desk-ack-all]')) {
      bindAckAllBtn(btn);
    }
    if (dom.delegationsPending) {
      for (const btn of findDescendantsByAttr(dom.delegationsPending, 'data-desk-ack-all')) {
        bindAckAllBtn(btn);
      }
    }

    const applyComposerBuffer = (nextValue, selStart, selEnd, changed) => {
      if (!dom.input) return;
      if (changed) {
        dom.input.value = nextValue;
      }
      if (typeof dom.input.setSelectionRange === 'function') {
        try {
          dom.input.setSelectionRange(selStart, selEnd);
        } catch {
          // Ignore selection errors on detached or unsupported inputs.
        }
      } else {
        dom.input.selectionStart = selStart;
        dom.input.selectionEnd = selEnd;
      }
      if (changed) {
        draft.text = dom.input.value;
        if (draft.pendingInputId && currentDraftSignature(dom.input.value) !== storedPendingSignature()) {
          clearPendingDraft();
        }
        saveDraftState(draft);
        syncControls();
      } else {
        syncKeybindControls();
      }
    };

    const scrollTimelineBy = (spec) => {
      if (!dom.timeline || !spec) return;
      const count = Math.max(1, Number(spec.count) || 1);
      const step =
        spec.amount === 'half-page'
          ? Math.max(120, Math.floor((dom.timeline.clientHeight || 300) * 0.5))
          : 72;
      const delta = (spec.direction === 'up' ? -1 : 1) * step * count;
      scrollFollow.scrollBy(delta);
    };

    if (dom.input) {
      dom.input.addEventListener('mousedown', () => {
        keybindEngine?.onPointerInteraction?.();
      });
      dom.input.addEventListener('compositionstart', () => {
        keybindEngine?.setComposing(true);
      });
      dom.input.addEventListener('compositionend', () => {
        keybindEngine?.setComposing(false);
      });
      dom.input.addEventListener('paste', () => {
        const curBuf = readComposerBuffer();
        lastKnownInputBuf = curBuf;
        keybindEngine?.onBeforePaste(curBuf);
      });
      dom.input.addEventListener('input', () => {
        const nextBuf = readComposerBuffer();
        keybindEngine?.onExternalInput(nextBuf, lastKnownInputBuf);
        lastKnownInputBuf = nextBuf;
        draft.text = dom.input.value;
        if (draft.pendingInputId && currentDraftSignature(dom.input.value) !== storedPendingSignature()) {
          clearPendingDraft();
        }
        saveDraftState(draft);
        syncControls();
      });
      dom.input.addEventListener('keydown', (ev) => {
        if (!keybindEngine) {
          if ((ev.metaKey || ev.ctrlKey) && !ev.altKey && ev.key === 'Enter') {
            ev.preventDefault();
            submitMessage();
          }
          return;
        }
        const curBuf = readComposerBuffer();
        const res = keybindEngine.handleKeyDown(curBuf, ev);
        if (res.preventDefault && typeof ev.preventDefault === 'function') {
          ev.preventDefault();
        }
        if (!res.handled) {
          syncKeybindControls();
          return;
        }
        if (res.action === 'send') {
          syncKeybindControls();
          submitMessage();
          return;
        }
        if (res.action === 'scroll') {
          scrollTimelineBy(res.scroll);
          syncKeybindControls();
          return;
        }
        if (
          (res.action === 'edit' || res.action === 'move' || res.action === 'mode') &&
          typeof res.value === 'string'
        ) {
          applyComposerBuffer(res.value, res.selectionStart, res.selectionEnd, res.changed);
          lastKnownInputBuf = readComposerBuffer();
          return;
        }
        syncKeybindControls();
      });
    }

    dom.form?.addEventListener('submit', (ev) => {
      ev.preventDefault();
      submitMessage();
    });
    dom.formatMdBtn?.addEventListener('click', () => setMarkdownMode(true));
    dom.formatRawBtn?.addEventListener('click', () => setMarkdownMode(false));
    dom.activityAllBtn?.addEventListener('click', () => setResponsesOnlyMode(false));
    dom.activityResponsesBtn?.addEventListener('click', () => setResponsesOnlyMode(true));
    dom.keybindStdBtn?.addEventListener('click', () => setKeybindMode('standard'));
    dom.keybindEmacsBtn?.addEventListener('click', () => setKeybindMode('emacs'));
    dom.keybindVimBtn?.addEventListener('click', () => setKeybindMode('vim'));
    dom.rotateBtn?.addEventListener('click', rotateContext);
    dom.reconnectBtn?.addEventListener('click', () => {
      setComposerNotice('Refreshing desk snapshot…', '');
      connectFresh();
    });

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
            const activeEl = document.activeElement;
            const typing =
              (dom.input && activeEl === dom.input && dom.input.value.length > 0) ||
              Boolean(
                activeEl &&
                  typeof activeEl.getAttribute === 'function' &&
                  (activeEl.getAttribute('data-filter-search') ||
                    activeEl.getAttribute('data-close-reason-input') === '1'),
              );
            const autonomyOpen = Boolean(autonomyMenu?.isOpen?.());
            const closeOpen = Boolean(triageActions?.hasOpenClose?.());
            const sidebarOverlayOpen = Boolean(
              shellControls?.sidebar &&
                !shellControls.sidebar.isDocked?.() &&
                shellControls.sidebar.isOpen?.(),
            );
            const hasPendingAttachments = Boolean(attachmentsCtrl?.hasPending?.());
            const reviewingDecision = document.getElementById('ga-decision-panel')?.open === true;
            if (!state.busy && !state.sending && !typing && !autonomyOpen && !closeOpen && !sidebarOverlayOpen && !hasPendingAttachments && !reviewingDecision) {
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

    window.addEventListener('beforeunload', event => {
      // Images are deliberately memory-only. Let the operator stay on this
      // document rather than silently losing staged files on a scope change.
      if (!attachmentsCtrl?.hasPending?.()) return;
      event.preventDefault();
      event.returnValue = true;
    });
    window.addEventListener('pagehide', event => {
      if (event.persisted) return; // A restored page still owns its draft.
      cancelStream();
      attachmentsCtrl?.destroy?.();
      taskLinkResolver?.destroy?.();
      shellControls?.sidebar?.destroy?.();
      scrollFollow.destroy();
    });

    syncControls();
    connectFresh();
  };

  setupCopyButtons();
  const shellControls = setupResponsiveShell();
  initDeskChat(shellControls);
})();
