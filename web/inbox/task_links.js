((root) => {
  'use strict';

  const DESK_CSRF_HEADER = 'X-Quartermaster-Desk';
  const DESK_CSRF_VALUE = '1';
  const MAX_RESOLVE_BATCH = 64;
  const DEFAULT_DEBOUNCE_MS = 80;
  const DEFAULT_NEGATIVE_TTL_MS = 30000;
  const ERROR_BACKOFF_TTL_MS = 5000;

  const TASK_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;
  const CANDIDATE_RE = /[A-Za-z0-9][A-Za-z0-9_]*(?:-[A-Za-z0-9_]+)+(?:\.[A-Za-z0-9_]+)*/g;
  const URL_SPAN_RE = /(?:https?|ftp|ssh|git|wss?|file):\/\/[^\s<>`"'\\]+/gi;
  const MAILTO_SPAN_RE = /\bmailto:[^\s<>`"'\\]+/gi;
  const EMAIL_SPAN_RE = /[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+/g;
  const HTML_TAG_ATTR_RE = /<[A-Za-z][A-Za-z0-9:-]*\s+[^>\n]*=[^>\n]*>/g;
  const LEFT_FORBIDDEN_RE = /[A-Za-z0-9_@/.:\\-]/;
  const RIGHT_FORBIDDEN_RE = /[A-Za-z0-9_@/-]/;
  const PURE_NUMERIC_HYPHEN_RE = /^\d+(?:-\d+)+(?:\.\d+)*$/;
  const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
  const NON_TASK_EXT_RE =
    /\.(?:com|org|net|io|dev|edu|gov|app|co|uk|de|fr|jp|ca|au|local|internal|lan|ts|js|mjs|cjs|go|py|rs|md|json|yaml|yml|toml|css|html|htm|xml|svg|png|jpg|jpeg|gif|webp|sh|bash|zsh|txt|log|lock|sql|csv|pdf|zip|gz|tar)$/i;

  const RESERVED_TASK_IDS = new Set(['global', '-', '*', 'resolve']);

  const cleanText = (v) => (typeof v === 'string' ? v.trim() : '');

  const isValidTaskId = (raw) => {
    if (typeof raw !== 'string') return false;
    if (!raw || raw !== raw.trim() || raw.length > 128) return false;
    if (raw.includes('..') || raw.endsWith('.')) return false;
    if (!TASK_ID_RE.test(raw)) return false;
    if (RESERVED_TASK_IDS.has(raw.toLowerCase())) return false;
    return true;
  };

  const taskHref = (id) => {
    if (!isValidTaskId(id)) return '';
    return `/desk/tasks/${encodeURIComponent(id)}`;
  };

  const findExcludedSpans = (text) => {
    const spans = [];
    const collect = (re) => {
      re.lastIndex = 0;
      let m;
      while ((m = re.exec(text)) !== null) {
        if (m[0].length === 0) {
          re.lastIndex += 1;
          continue;
        }
        spans.push([m.index, m.index + m[0].length]);
      }
    };
    collect(URL_SPAN_RE);
    collect(MAILTO_SPAN_RE);
    collect(EMAIL_SPAN_RE);
    collect(HTML_TAG_ATTR_RE);
    if (spans.length <= 1) return spans;
    spans.sort((a, b) => a[0] - b[0]);
    const merged = [spans[0]];
    for (let i = 1; i < spans.length; i += 1) {
      const prev = merged[merged.length - 1];
      const cur = spans[i];
      if (cur[0] <= prev[1]) {
        if (cur[1] > prev[1]) prev[1] = cur[1];
      } else {
        merged.push(cur);
      }
    }
    return merged;
  };

  const overlapsExcluded = (spans, start, end) => {
    for (const [s, e] of spans) {
      if (e <= start) continue;
      if (s >= end) break;
      return true;
    }
    return false;
  };

  const scanTaskCandidates = (rawText, knownSet) => {
    if (typeof rawText !== 'string' || !rawText || !rawText.includes('-')) return [];
    const excluded = findExcludedSpans(rawText);
    const out = [];
    CANDIDATE_RE.lastIndex = 0;
    let m;
    while ((m = CANDIDATE_RE.exec(rawText)) !== null) {
      const id = m[0];
      const start = m.index;
      const end = start + id.length;
      if (overlapsExcluded(excluded, start, end)) continue;

      if (start > 0 && LEFT_FORBIDDEN_RE.test(rawText[start - 1])) continue;
      if (end < rawText.length) {
        const next = rawText[end];
        if (RIGHT_FORBIDDEN_RE.test(next)) continue;
        if (rawText.slice(end, end + 3) === '://') continue;
        if (next === '.' && end + 1 < rawText.length && /[A-Za-z0-9_]/.test(rawText[end + 1])) {
          continue;
        }
      }

      if (!isValidTaskId(id)) continue;
      const alreadyKnown = Boolean(knownSet && typeof knownSet.has === 'function' && knownSet.has(id));
      if (!alreadyKnown) {
        if (PURE_NUMERIC_HYPHEN_RE.test(id)) continue;
        if (UUID_RE.test(id)) continue;
        if (NON_TASK_EXT_RE.test(id)) continue;
      }
      out.push({ start, end, id });
    }
    return out;
  };

  const parseTaskIndexJSON = (raw) => {
    const empty = { knownIds: [], prefixes: [] };
    if (!raw) return empty;
    let parsed = raw;
    if (typeof raw === 'string') {
      try {
        parsed = JSON.parse(raw);
      } catch {
        return empty;
      }
    }
    if (!parsed || typeof parsed !== 'object') return empty;
    const knownIds = Array.isArray(parsed.known_ids)
      ? parsed.known_ids.filter((id) => isValidTaskId(id))
      : [];
    const prefixes = Array.isArray(parsed.prefixes)
      ? parsed.prefixes.filter((p) => typeof p === 'string' && p.trim().length > 0)
      : [];
    return { knownIds, prefixes };
  };

  const extractAskQueryParams = (search) => {
    if (typeof search !== 'string' || !search) return { askId: '', action: '' };
    try {
      const params = new URLSearchParams(search);
      const rawAsk = cleanText(params.get('ask'));
      if (!isValidTaskId(rawAsk)) {
        return { askId: '', action: '' };
      }
      const rawAction = cleanText(params.get('action')).toLowerCase();
      const action = rawAction === 'nudge' ? 'nudge' : '';
      return { askId: rawAsk, action };
    } catch {
      return { askId: '', action: '' };
    }
  };

  const stripAskQueryParams = (loc) => {
    if (!loc || typeof loc.pathname !== 'string') return '/desk';
    try {
      const params = new URLSearchParams(loc.search || '');
      params.delete('ask');
      params.delete('action');
      const qs = params.toString();
      const hash = typeof loc.hash === 'string' ? loc.hash : '';
      return `${loc.pathname}${qs ? `?${qs}` : ''}${hash}`;
    } catch {
      return loc.pathname || '/desk';
    }
  };

  const formatTaskLinkTitle = (id, meta) => {
    if (meta && typeof meta === 'object') {
      const title = cleanText(meta.title);
      const status = cleanText(meta.status);
      if (title && status) return `${id} (${status}) — ${title}`;
      if (title) return `${id} — ${title}`;
      if (status) return `${id} (${status})`;
    }
    return `Open task ${id}`;
  };

  const bindTaskLinkStopPropagation = (anchor) => {
    if (!anchor || typeof anchor.addEventListener !== 'function') return anchor;
    if (anchor.getAttribute?.('data-task-link-bound') === '1') return anchor;
    anchor.setAttribute?.('data-task-link-bound', '1');
    anchor.addEventListener('click', (ev) => {
      if (ev && typeof ev.stopPropagation === 'function') {
        ev.stopPropagation();
      }
    });
    return anchor;
  };

  const createTaskLinkElement = (doc, id, opts = {}) => {
    const href = taskHref(id);
    if (!doc || !href) return null;
    const a = doc.createElement('a');
    const extraCls = cleanText(opts.className);
    a.className = extraCls ? `${extraCls} task-id-link` : 'task-id-link';
    a.setAttribute('href', href);
    a.setAttribute('data-task-link', id);
    a.setAttribute('title', formatTaskLinkTitle(id, opts.meta));
    if (opts.childNode) {
      a.appendChild(opts.childNode);
    } else {
      a.textContent = opts.label !== undefined ? String(opts.label) : id;
    }
    bindTaskLinkStopPropagation(a);
    return a;
  };

  const createTaskLinkResolver = (options = {}) => {
    const fetchFn =
      typeof options.fetch === 'function'
        ? options.fetch
        : typeof globalThis.fetch === 'function'
          ? globalThis.fetch.bind(globalThis)
          : null;
    const resolveEndpoint = cleanText(options.resolveEndpoint) || '/desk/tasks/resolve';
    const debounceMs =
      typeof options.debounceMs === 'number' && options.debounceMs >= 0
        ? options.debounceMs
        : DEFAULT_DEBOUNCE_MS;
    const negativeTtlMs =
      typeof options.negativeTtlMs === 'number' && options.negativeTtlMs >= 0
        ? options.negativeTtlMs
        : DEFAULT_NEGATIVE_TTL_MS;
    const maxBatchSize =
      typeof options.maxBatchSize === 'number' && options.maxBatchSize > 0
        ? Math.min(options.maxBatchSize, MAX_RESOLVE_BATCH)
        : MAX_RESOLVE_BATCH;
    const nowFn = typeof options.now === 'function' ? options.now : () => Date.now();
    const onResolved = typeof options.onResolved === 'function' ? options.onResolved : () => {};
    const onUnauthorized =
      typeof options.onUnauthorized === 'function' ? options.onUnauthorized : () => {};

    const known = new Map();
    const absent = new Map();
    const pending = new Set();
    const inFlight = new Set();
    let flushTimer = null;
    let destroyed = false;
    let unauthorized = false;

    const upsertKnown = (id, meta) => {
      if (!isValidTaskId(id)) return false;
      const existed = known.has(id);
      const prev = known.get(id) || { id, path: taskHref(id) };
      const next = {
        id,
        path: taskHref(id),
        title: cleanText(meta?.title) || prev.title || '',
        status: cleanText(meta?.status) || prev.status || '',
      };
      known.set(id, next);
      absent.delete(id);
      pending.delete(id);
      return !existed;
    };

    const seedKnownIds = (ids) => {
      let added = false;
      if (!ids) return false;
      for (const id of ids) {
        if (upsertKnown(id, null)) added = true;
      }
      return added;
    };

    const seedKnownTasks = (tasksMap) => {
      let added = false;
      if (!tasksMap || typeof tasksMap !== 'object') return false;
      for (const [key, val] of Object.entries(tasksMap)) {
        const id = isValidTaskId(val?.id) ? val.id : key;
        if (upsertKnown(id, val)) added = true;
      }
      return added;
    };

    const seedFromSnapshot = (snap) => {
      if (!snap || typeof snap !== 'object') return false;
      let added = false;
      if (snap.task_index) {
        const idx = parseTaskIndexJSON(snap.task_index);
        if (seedKnownIds(idx.knownIds)) added = true;
      }
      if (Array.isArray(snap.known_task_ids)) {
        if (seedKnownIds(snap.known_task_ids)) added = true;
      }
      if (snap.task && isValidTaskId(snap.task.id)) {
        if (upsertKnown(snap.task.id, snap.task)) added = true;
      }
      for (const list of [
        snap.prompts,
        snap.questions,
        snap.parked_questions,
        snap.plans,
        snap.ready_to_merge,
        snap.in_progress,
        snap.stale_triage,
        snap.fleet,
      ]) {
        if (!Array.isArray(list)) continue;
        for (const item of list) {
          if (!item || typeof item !== 'object') continue;
          const itemTask = item.task ?? item.bead;
          if (isValidTaskId(itemTask)) {
            if (upsertKnown(itemTask, { title: item.title, status: item.status })) added = true;
          }
        }
      }
      if (Array.isArray(snap.delegations)) {
        for (const d of snap.delegations) {
          if (!d || typeof d !== 'object') continue;
          const dTask = d.task ?? d.bead;
          if (isValidTaskId(dTask) && upsertKnown(dTask, null)) added = true;
          const dTasks = d.tasks ?? d.beads;
          if (Array.isArray(dTasks)) {
            for (const bid of dTasks) {
              if (isValidTaskId(bid) && upsertKnown(bid, null)) added = true;
            }
          }
        }
      }
      if (Array.isArray(snap.handoff_results)) {
        for (const hr of snap.handoff_results) {
          { const hrTask = hr?.task ?? hr?.bead; if (hr && isValidTaskId(hrTask) && upsertKnown(hrTask, null)) added = true; }
        }
      }
      if (Array.isArray(snap.proposals)) {
        for (const pr of snap.proposals) {
          const prTasks = pr?.source_tasks ?? pr?.source_beads;
          if (pr && Array.isArray(prTasks)) {
            for (const bid of prTasks) {
              if (isValidTaskId(bid) && upsertKnown(bid, null)) added = true;
            }
          }
        }
      }
      if (added) onResolved();
      return added;
    };

    const seedFromDOM = (doc) => {
      if (!doc) return false;
      let added = false;
      const shell = doc.getElementById?.('qm-shell');
      if (shell && typeof shell.getAttribute === 'function') {
        const idx = parseTaskIndexJSON(shell.getAttribute('data-task-index'));
        if (seedKnownIds(idx.knownIds)) added = true;
        const singleId = cleanText(shell.getAttribute('data-task-id'));
        if (isValidTaskId(singleId) && upsertKnown(singleId, null)) added = true;
      }
      if (typeof doc.querySelectorAll === 'function') {
        const attrs = [
          'data-task-link',
          'data-filter-bead',
          'data-question-bead',
          'data-triage-bead',
          'data-ready-bead',
          'data-fleet-bead',
          'data-vis-bead',
        ];
        for (const attr of attrs) {
          let nodes = [];
          try {
            nodes = doc.querySelectorAll(`[${attr}]`);
          } catch {
            nodes = [];
          }
          for (const node of nodes || []) {
            const val = cleanText(node?.getAttribute?.(attr));
            if (isValidTaskId(val) && upsertKnown(val, null)) added = true;
          }
        }
      }
      return added;
    };

    const scheduleFlush = () => {
      if (destroyed || unauthorized || !fetchFn || pending.size === 0 || flushTimer !== null) {
        return;
      }
      flushTimer = setTimeout(() => {
        flushTimer = null;
        flush();
      }, debounceMs);
    };

    const flush = async () => {
      if (destroyed || unauthorized || !fetchFn || pending.size === 0) return false;
      if (flushTimer !== null) {
        clearTimeout(flushTimer);
        flushTimer = null;
      }
      const batch = [];
      for (const id of pending) {
        if (batch.length >= maxBatchSize) break;
        if (known.has(id) || inFlight.has(id)) {
          pending.delete(id);
          continue;
        }
        batch.push(id);
      }
      if (batch.length === 0) return false;
      for (const id of batch) {
        pending.delete(id);
        inFlight.add(id);
      }

      let foundNew = false;
      try {
        const resp = await fetchFn(resolveEndpoint, {
          method: 'POST',
          credentials: 'same-origin',
          headers: {
            'Content-Type': 'application/json',
            Accept: 'application/json',
            [DESK_CSRF_HEADER]: DESK_CSRF_VALUE,
          },
          body: JSON.stringify({ ids: batch }),
        });
        if (resp.status === 401 || resp.status === 403) {
          unauthorized = resp.status === 401;
          for (const id of batch) {
            inFlight.delete(id);
            absent.set(id, nowFn() + ERROR_BACKOFF_TTL_MS);
          }
          if (resp.status === 401) onUnauthorized();
          return false;
        }
        if (!resp.ok) {
          const until = nowFn() + ERROR_BACKOFF_TTL_MS;
          for (const id of batch) {
            inFlight.delete(id);
            absent.set(id, until);
          }
          return false;
        }
        const raw = await resp.text();
        let body = null;
        try {
          body = JSON.parse(raw);
        } catch {
          body = null;
        }
        const tasks = body && typeof body.tasks === 'object' && body.tasks ? body.tasks : {};
        const negUntil = nowFn() + negativeTtlMs;
        for (const id of batch) {
          inFlight.delete(id);
          const hit = tasks[id];
          if (hit && typeof hit === 'object') {
            if (upsertKnown(id, hit)) foundNew = true;
          } else if (!known.has(id)) {
            absent.set(id, negUntil);
          }
        }
      } catch {
        const until = nowFn() + ERROR_BACKOFF_TTL_MS;
        for (const id of batch) {
          inFlight.delete(id);
          if (!known.has(id)) absent.set(id, until);
        }
        return false;
      }

      if (foundNew && !destroyed) {
        onResolved();
      }
      if (pending.size > 0 && !destroyed && !unauthorized) {
        scheduleFlush();
      }
      return foundNew;
    };

    const lookup = (id) => {
      if (!isValidTaskId(id)) return null;
      if (known.has(id)) return known.get(id);
      if (destroyed || unauthorized || !fetchFn) return null;
      if (inFlight.has(id) || pending.has(id)) return null;
      const negUntil = absent.get(id);
      if (typeof negUntil === 'number' && nowFn() < negUntil) return null;
      pending.add(id);
      scheduleFlush();
      return null;
    };

    const renderLinkedText = (doc, parent, rawText, opts = {}) => {
      if (!doc || !parent) return false;
      const text = String(rawText ?? '');
      if (!text) return false;
      const candidates = scanTaskCandidates(text, known);
      if (candidates.length === 0) {
        if (opts.useTextContentWhenPlain && (!parent.childNodes || parent.childNodes.length === 0)) {
          parent.textContent = text;
        } else {
          parent.appendChild(doc.createTextNode(text));
        }
        return false;
      }

      const matches = [];
      for (const cand of candidates) {
        const meta = lookup(cand.id);
        if (meta) {
          matches.push({ start: cand.start, end: cand.end, id: cand.id, meta });
        }
      }

      if (matches.length === 0) {
        if (opts.useTextContentWhenPlain && (!parent.childNodes || parent.childNodes.length === 0)) {
          parent.textContent = text;
        } else {
          parent.appendChild(doc.createTextNode(text));
        }
        return false;
      }

      let pos = 0;
      for (const hit of matches) {
        if (hit.start > pos) {
          parent.appendChild(doc.createTextNode(text.slice(pos, hit.start)));
        }
        const a = createTaskLinkElement(doc, hit.id, { meta: hit.meta });
        if (a) {
          parent.appendChild(a);
        } else {
          parent.appendChild(doc.createTextNode(text.slice(hit.start, hit.end)));
        }
        pos = hit.end;
      }
      if (pos < text.length) {
        parent.appendChild(doc.createTextNode(text.slice(pos)));
      }
      return true;
    };

    const renderLinkedInlineCode = (doc, parent, codeText) => {
      if (!doc || !parent) return;
      const text = String(codeText ?? '');
      const trimmed = text.trim();
      if (
        trimmed &&
        trimmed === text &&
        isValidTaskId(trimmed) &&
        (known.has(trimmed) ||
          (trimmed.includes('-') &&
            !PURE_NUMERIC_HYPHEN_RE.test(trimmed) &&
            !UUID_RE.test(trimmed) &&
            !NON_TASK_EXT_RE.test(trimmed)))
      ) {
        const meta = lookup(trimmed);
        if (meta) {
          const codeEl = doc.createElement('code');
          codeEl.textContent = text;
          const a = createTaskLinkElement(doc, trimmed, {
            meta,
            className: 'task-id-code-link',
            childNode: codeEl,
          });
          if (a) {
            parent.appendChild(a);
            return;
          }
        }
        const plainCode = doc.createElement('code');
        plainCode.textContent = text;
        parent.appendChild(plainCode);
        return;
      }
      const codeEl = doc.createElement('code');
      renderLinkedText(doc, codeEl, text, { useTextContentWhenPlain: true });
      parent.appendChild(codeEl);
    };

    const markdownOptions = () => ({
      renderTaskText: (doc, parent, text) => renderLinkedText(doc, parent, text),
      renderTaskCode: (doc, parent, codeText) => renderLinkedInlineCode(doc, parent, codeText),
    });

    if (options.knownIds) seedKnownIds(options.knownIds);
    if (options.knownTasks) seedKnownTasks(options.knownTasks);

    return {
      seedKnownIds,
      seedKnownTasks,
      seedFromSnapshot,
      seedFromDOM,
      isKnown: (id) => known.has(id),
      getMeta: (id) => known.get(id) || null,
      pendingCount: () => pending.size,
      lookup,
      flush,
      renderLinkedText,
      renderLinkedInlineCode,
      markdownOptions,
      destroy: () => {
        destroyed = true;
        if (flushTimer !== null) {
          clearTimeout(flushTimer);
          flushTimer = null;
        }
        pending.clear();
        inFlight.clear();
      },
    };
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskTaskLinks = Object.freeze({
    DESK_CSRF_HEADER,
    DESK_CSRF_VALUE,
    MAX_RESOLVE_BATCH,
    TASK_ID_RE,
    isValidTaskId,
    taskHref,
    scanTaskCandidates,
    parseTaskIndexJSON,
    extractAskQueryParams,
    stripAskQueryParams,
    bindTaskLinkStopPropagation,
    createTaskLinkElement,
    createTaskLinkResolver,
  });
})(typeof globalThis === 'undefined' ? this : globalThis);
