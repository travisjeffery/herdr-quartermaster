((root) => {
  'use strict';

  const FILTER_STORAGE_PREFIX = 'qm_desk_filter_v1_';
  const EXPAND_STORAGE_KEY = 'qm_desk_expanded_v1';
  const FILTER_SECTIONS = Object.freeze(['in-progress', 'fleet', 'questions', 'delegations']);
  const MAX_QUERY_LEN = 200;
  const MAX_REPO_CHIPS = 8;
  const MAX_EXPANDED_KEYS = 100;

  const STAGE_CHIPS = Object.freeze([
    Object.freeze({ id: 'working', label: 'Working' }),
    Object.freeze({ id: 'review', label: 'Review' }),
    Object.freeze({ id: 'blocked', label: 'Blocked' }),
    Object.freeze({ id: 'needs_you', label: 'Needs You' }),
    Object.freeze({ id: 'has_pr', label: 'Has PR' }),
  ]);

  const VALID_STAGE_IDS = new Set(STAGE_CHIPS.map((c) => c.id));
  const STAGE_ORDER = new Map(STAGE_CHIPS.map((c, idx) => [c.id, idx]));

  const cleanText = (v) => (typeof v === 'string' ? v.trim() : '');

  const lowerText = (v) => cleanText(v).toLowerCase();

  const emptyFilterState = () => ({
    query: '',
    stages: [],
    repos: [],
  });

  const normalizeFilterState = (raw) => {
    if (!raw || typeof raw !== 'object') return emptyFilterState();
    const rawQuery = typeof raw.query === 'string' ? raw.query : '';
    const query = rawQuery.length > MAX_QUERY_LEN ? rawQuery.slice(0, MAX_QUERY_LEN) : rawQuery;

    const stageSet = new Set();
    if (Array.isArray(raw.stages)) {
      for (const s of raw.stages) {
        const key = lowerText(s);
        if (VALID_STAGE_IDS.has(key)) stageSet.add(key);
      }
    }
    const stages = [...stageSet].sort(
      (a, b) => (STAGE_ORDER.get(a) ?? 99) - (STAGE_ORDER.get(b) ?? 99),
    );

    const repoSet = new Set();
    if (Array.isArray(raw.repos)) {
      for (const r of raw.repos) {
        const key = lowerText(r);
        if (key) repoSet.add(key);
      }
    }
    const repos = [...repoSet];

    return { query, stages, repos };
  };

  const hasActiveFilter = (rawState) => {
    const st = normalizeFilterState(rawState);
    return Boolean(st.query.trim() || st.stages.length > 0 || st.repos.length > 0);
  };

  const sectionStorageKey = (section) => `${FILTER_STORAGE_PREFIX}${cleanText(section)}`;

  const loadSectionFilter = (storage, section) => {
    const key = sectionStorageKey(section);
    if (!key || !storage || typeof storage.getItem !== 'function') {
      return emptyFilterState();
    }
    try {
      const raw = storage.getItem(key);
      if (!raw) return emptyFilterState();
      return normalizeFilterState(JSON.parse(raw));
    } catch {
      return emptyFilterState();
    }
  };

  const saveSectionFilter = (storage, section, rawState) => {
    const normalized = normalizeFilterState(rawState);
    const key = sectionStorageKey(section);
    if (!key || !storage) return normalized;
    try {
      if (!hasActiveFilter(normalized)) {
        if (typeof storage.removeItem === 'function') {
          storage.removeItem(key);
        }
      } else if (typeof storage.setItem === 'function') {
        storage.setItem(key, JSON.stringify(normalized));
      }
    } catch {
      // Ignore storage quota or private-browsing failures.
    }
    return normalized;
  };

  const toggleStageChip = (rawState, chipId) => {
    const st = normalizeFilterState(rawState);
    const key = lowerText(chipId);
    if (!VALID_STAGE_IDS.has(key)) return st;
    const next = new Set(st.stages);
    if (next.has(key)) next.delete(key);
    else next.add(key);
    return normalizeFilterState({
      query: st.query,
      stages: [...next],
      repos: st.repos,
    });
  };

  const toggleRepoChip = (rawState, repoId) => {
    const st = normalizeFilterState(rawState);
    const key = lowerText(repoId);
    if (!key) return st;
    const next = new Set(st.repos);
    if (next.has(key)) next.delete(key);
    else next.add(key);
    return normalizeFilterState({
      query: st.query,
      stages: st.stages,
      repos: [...next],
    });
  };

  const parseSafeHTTPURL = (raw) => {
    const trimmed = cleanText(raw);
    if (!trimmed || typeof URL !== 'function') return null;
    try {
      const parsed = new URL(trimmed);
      if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null;
      return parsed;
    } catch {
      return null;
    }
  };

  const stripGitSuffix = (name) => {
    const trimmed = cleanText(name);
    if (trimmed.toLowerCase().endsWith('.git')) {
      return trimmed.slice(0, -4);
    }
    return trimmed;
  };

  const extractPRPartsFromURL = (rawUrl) => {
    const parsed = parseSafeHTTPURL(rawUrl);
    if (!parsed) return { repo: '', number: 0 };
    const segs = parsed.pathname.split('/').filter(Boolean);
    for (let i = 1; i < segs.length; i += 1) {
      const seg = segs[i].toLowerCase();
      if (seg === 'pull' || seg === 'pulls' || seg === 'merge_requests') {
        const repo = stripGitSuffix(segs[i - 1]);
        let number = 0;
        if (i + 1 < segs.length) {
          const n = Number(segs[i + 1]);
          if (Number.isInteger(n) && n > 0) number = n;
        }
        return { repo, number };
      }
    }
    return { repo: '', number: 0 };
  };

  const extractRepoFromPRURL = (rawUrl) => extractPRPartsFromURL(rawUrl).repo;

  const extractPRNumberFromURL = (rawUrl) => extractPRPartsFromURL(rawUrl).number;

  const extractBeadPrefix = (rawId) => {
    const s = cleanText(rawId);
    if (!s) return '';
    if (s.toLowerCase().startsWith('dlg-')) return '';
    const dotIdx = s.indexOf('.');
    const root = dotIdx >= 0 ? s.slice(0, dotIdx) : s;
    const dashIdx = root.lastIndexOf('-');
    if (dashIdx <= 0) return '';
    return root.slice(0, dashIdx);
  };

  const deriveItemRepo = (item) => {
    if (!item || typeof item !== 'object') return '';
    const explicit = cleanText(item.repo);
    if (explicit) return stripGitSuffix(explicit);
    const prUrl = cleanText(item.prUrl || item.pr_url || item.evidence?.pr_url);
    const fromPR = extractRepoFromPRURL(prUrl);
    if (fromPR) return fromPR;
    const primaryBead =
      cleanText(item.bead) ||
      (Array.isArray(item.beads) && item.beads.length > 0 ? cleanText(item.beads[0]) : '');
    const fromBead = extractBeadPrefix(primaryBead);
    if (fromBead) return fromBead;
    return extractBeadPrefix(cleanText(item.id));
  };

  const normalizeFilterItem = (raw, section) => {
    const src = raw && typeof raw === 'object' ? raw : {};
    const prUrl = cleanText(src.prUrl || src.pr_url || src.evidence?.pr_url);
    const prParts = prUrl ? extractPRPartsFromURL(prUrl) : { repo: '', number: 0 };
    const rawNum = Number(src.prNumber ?? src.pr_number);
    const prNumber = Number.isInteger(rawNum) && rawNum > 0 ? rawNum : prParts.number;
    const bead = cleanText(src.bead);
    let beads = [];
    if (Array.isArray(src.beads)) {
      if (src.beads.length > 0) beads = src.beads.map(cleanText).filter(Boolean);
    } else if (typeof src.beads === 'string' && src.beads) {
      beads = src.beads.split(',').map(cleanText).filter(Boolean);
    }
    const id = cleanText(src.id) || bead;
    const explicitRepo = cleanText(src.repo);
    const prRepo = prParts.repo;
    const primaryBead = bead || (beads.length > 0 ? beads[0] : '');
    const prefix = extractBeadPrefix(primaryBead) || extractBeadPrefix(id);
    const repo = explicitRepo ? stripGitSuffix(explicitRepo) : prRepo || prefix;
    const sec = cleanText(section);
    const status = lowerText(src.status || src.state) || (sec === 'in-progress' ? 'in_progress' : '');
    const canceled = Boolean(src.canceled) || status === 'canceled';
    return {
      section: sec,
      id,
      bead,
      beads,
      title: cleanText(src.title || src.goal || src.question),
      subtitle: cleanText(src.subtitle || src.summary || src.details || src.error || src.reason),
      repo,
      repoLower: repo.toLowerCase(),
      prefix,
      prRepo,
      prNumber,
      prUrl,
      hasPR: Boolean(prNumber > 0 || prUrl),
      stage: lowerText(src.stage),
      status,
      group: lowerText(src.group),
      signal: lowerText(src.signal),
      stateKind: lowerText(src.stateKind || src.state_kind),
      waiting: lowerText(src.waiting),
      gate: lowerText(src.gate),
      agentKind: lowerText(src.agentKind || src.agent_kind),
      agentStatus: lowerText(src.agentStatus || src.agent_status),
      checks: cleanText(src.checks || src.pr_checks?.summary),
      reviewState: lowerText(src.reviewState || src.review_state || src.pr_checks?.review_state),
      level: cleanText(src.level),
      kind: lowerText(src.kind),
      needsAck: Boolean(src.needsAck ?? src.needs_ack),
      canceled,
      parked: Boolean(src.parked),
      _searchText: null,
    };
  };

  const readFilterItemFromElement = (node, section) => {
    if (!node || typeof node.getAttribute !== 'function') {
      return normalizeFilterItem(null, section);
    }
    const attr = (name) => node.getAttribute(name) || '';
    const beadsAttr = attr('data-filter-beads');
    return normalizeFilterItem(
      {
        id: attr('data-filter-id') || attr('data-vis-bead') || attr('data-question-bead') || attr('data-delegation-id') || attr('data-fleet-bead'),
        bead: attr('data-filter-bead') || attr('data-vis-bead') || attr('data-question-bead') || attr('data-delegation-bead') || attr('data-fleet-bead'),
        beads: beadsAttr ? beadsAttr.split(',') : [],
        title: attr('data-filter-title'),
        subtitle: attr('data-filter-subtitle'),
        repo: attr('data-filter-repo'),
        stage: attr('data-filter-stage'),
        status: attr('data-filter-status') || attr('data-delegation-state'),
        group: attr('data-filter-group'),
        stateKind: attr('data-filter-state-kind'),
        waiting: attr('data-filter-waiting'),
        gate: attr('data-filter-gate'),
        agentKind: attr('data-filter-agent-kind'),
        agentStatus: attr('data-filter-agent-status'),
        prNumber: attr('data-filter-pr-number'),
        prUrl: attr('data-filter-pr-url'),
        checks: attr('data-filter-checks'),
        reviewState: attr('data-filter-review-state'),
        level: attr('data-filter-level'),
        kind: attr('data-filter-kind'),
        needsAck: attr('data-filter-needs-ack') === '1' || attr('data-delegation-needs-ack') === '1',
        canceled: attr('data-filter-canceled') === '1',
        parked: attr('data-filter-parked') === '1',
      },
      section,
    );
  };

  const itemMatchesStageChip = (rawItem, chipId, section) => {
    const item =
      rawItem && typeof rawItem === 'object' && Object.prototype.hasOwnProperty.call(rawItem, 'repoLower')
        ? rawItem
        : normalizeFilterItem(rawItem, section);
    const sec = cleanText(section || item.section);
    const chip = lowerText(chipId);

    switch (chip) {
      case 'has_pr':
        return Boolean(item.hasPR || item.prNumber > 0 || item.prUrl);
      case 'working':
        if (sec === 'delegations') {
          return !item.canceled && item.status === 'running';
        }
        return (
          item.stage === 'coding' ||
          item.stage === 'ci' ||
          item.stage === 'rollout' ||
          item.group === 'working' ||
          item.group === 'rolling out' ||
          item.stateKind === 'working' ||
          item.agentStatus === 'working'
        );
      case 'review':
        return (
          item.stage === 'review' ||
          item.group === 'review' ||
          item.gate === 'review' ||
          item.status === 'review'
        );
      case 'blocked':
        if (sec === 'delegations') {
          return item.canceled || item.status === 'blocked' || item.status === 'failed';
        }
        return (
          item.group === 'blocked' ||
          item.group === 'checks failing' ||
          item.stateKind === 'blocked' ||
          item.gate === 'failing' ||
          item.stage === 'failing' ||
          item.status === 'blocked' ||
          item.agentStatus === 'blocked'
        );
      case 'needs_you':
        if (sec === 'questions') {
          return true;
        }
        if (sec === 'delegations') {
          return item.status === 'needs_tj' || item.needsAck;
        }
        return (
          item.group === 'needs you' ||
          item.stateKind === 'waiting' ||
          item.status === 'needs_me' ||
          Boolean(item.waiting)
        );
      default:
        return false;
    }
  };

  const buildSearchHaystack = (item) => {
    let out = '';
    const add = (v) => {
      if (v) out = out ? `${out} ${v}` : v;
    };
    add(item.id);
    if (item.bead && item.bead !== item.id) add(item.bead);
    if (item.beads && item.beads.length > 0) {
      for (let i = 0; i < item.beads.length; i += 1) add(item.beads[i]);
    }
    add(item.title);
    add(item.subtitle);
    add(item.repo);
    add(item.prefix);
    add(item.prRepo);
    add(item.stage);
    add(item.status);
    add(item.group);
    add(item.signal);
    add(item.stateKind);
    add(item.waiting);
    add(item.gate);
    add(item.agentKind);
    add(item.agentStatus);
    add(item.checks);
    add(item.reviewState);
    add(item.level);
    add(item.kind);
    if (item.prNumber > 0) {
      const n = String(item.prNumber);
      add(`#${n} pr #${n} pr${n} ${n}`);
    }
    if (item.needsAck) add('unacked needs_ack');
    if (item.canceled) add('canceled');
    if (item.parked) add('parked');
    return out.toLowerCase();
  };

  const getSearchHaystack = (item) => {
    if (item._searchText !== null && item._searchText !== undefined) {
      return item._searchText;
    }
    const text = buildSearchHaystack(item);
    item._searchText = text;
    return text;
  };

  const prepareFilterState = (rawState) => {
    const st = normalizeFilterState(rawState);
    const q = lowerText(st.query);
    const queryTokens = q ? q.split(/\s+/).filter(Boolean) : [];
    const wantHasPR = st.stages.includes('has_pr');
    const stageGroup = wantHasPR ? st.stages.filter((s) => s !== 'has_pr') : st.stages;
    const repoSet = st.repos.length > 0 ? new Set(st.repos) : null;
    const active = Boolean(queryTokens.length > 0 || st.stages.length > 0 || st.repos.length > 0);
    return {
      state: st,
      active,
      queryTokens,
      wantHasPR,
      stageGroup,
      repoSet,
    };
  };

  const matchesPreparedFilter = (rawItem, prepared, section) => {
    if (!prepared || !prepared.active) return true;
    const item =
      rawItem && typeof rawItem === 'object' && Object.prototype.hasOwnProperty.call(rawItem, 'repoLower')
        ? rawItem
        : normalizeFilterItem(rawItem, section);
    const sec = cleanText(section || item.section);

    if (prepared.repoSet) {
      if (!item.repoLower || !prepared.repoSet.has(item.repoLower)) return false;
    }

    if (prepared.wantHasPR && !itemMatchesStageChip(item, 'has_pr', sec)) {
      return false;
    }
    if (prepared.stageGroup.length > 0) {
      let stageHit = false;
      for (let i = 0; i < prepared.stageGroup.length; i += 1) {
        if (itemMatchesStageChip(item, prepared.stageGroup[i], sec)) {
          stageHit = true;
          break;
        }
      }
      if (!stageHit) return false;
    }

    if (prepared.queryTokens.length > 0) {
      const haystack = getSearchHaystack(item);
      for (let i = 0; i < prepared.queryTokens.length; i += 1) {
        if (!haystack.includes(prepared.queryTokens[i])) return false;
      }
    }

    return true;
  };

  const itemMatchesQuery = (rawItem, rawQuery, section) => {
    const q = lowerText(rawQuery);
    if (!q) return true;
    const item =
      rawItem && typeof rawItem === 'object' && Object.prototype.hasOwnProperty.call(rawItem, 'repoLower')
        ? rawItem
        : normalizeFilterItem(rawItem, section);
    const haystack = getSearchHaystack(item);
    const tokens = q.split(/\s+/).filter(Boolean);
    for (let i = 0; i < tokens.length; i += 1) {
      if (!haystack.includes(tokens[i])) return false;
    }
    return true;
  };

  const matchesFilter = (rawItem, rawState, section) => {
    const prepared = prepareFilterState(rawState);
    if (!prepared.active) return true;
    return matchesPreparedFilter(rawItem, prepared, section);
  };

  const filterItems = (rawItems, rawState, section) => {
    const list = Array.isArray(rawItems) ? rawItems : [];
    const prepared = prepareFilterState(rawState);
    const active = prepared.active;
    if (!active) {
      return {
        matched: list.slice(),
        total: list.length,
        shown: list.length,
        active: false,
      };
    }
    const matched = [];
    for (let i = 0; i < list.length; i += 1) {
      if (matchesPreparedFilter(list[i], prepared, section)) {
        matched.push(list[i]);
      }
    }
    return {
      matched,
      total: list.length,
      shown: matched.length,
      active: true,
    };
  };

  const deriveRepoChips = (rawItems, section, activeRepos) => {
    const list = Array.isArray(rawItems) ? rawItems : [];
    const activeList = Array.isArray(activeRepos)
      ? [...new Set(activeRepos.map(lowerText).filter(Boolean))]
      : [];
    const counts = new Map();
    const labels = new Map();
    let withRepo = 0;

    for (const raw of list) {
      const item =
        raw && typeof raw === 'object' && Object.prototype.hasOwnProperty.call(raw, 'repoLower')
          ? raw
          : normalizeFilterItem(raw, section);
      if (!item.repoLower) continue;
      withRepo += 1;
      counts.set(item.repoLower, (counts.get(item.repoLower) || 0) + 1);
      if (!labels.has(item.repoLower)) {
        labels.set(item.repoLower, item.repo);
      }
    }

    const meaningful =
      counts.size >= 2 || (counts.size === 1 && withRepo < list.length);
    if (!meaningful && activeList.length === 0) {
      return [];
    }

    const sorted = [...counts.entries()]
      .sort((a, b) => {
        if (b[1] !== a[1]) return b[1] - a[1];
        return a[0].localeCompare(b[0]);
      })
      .slice(0, MAX_REPO_CHIPS)
      .map(([id, count]) => ({
        id,
        label: labels.get(id) || id,
        count,
      }));

    const seen = new Set(sorted.map((c) => c.id));
    for (const activeId of activeList) {
      if (!seen.has(activeId)) {
        seen.add(activeId);
        sorted.push({
          id: activeId,
          label: labels.get(activeId) || activeId,
          count: counts.get(activeId) || 0,
        });
      }
    }

    return sorted;
  };

  const makeExpandKey = (section, bead) => {
    const sec = cleanText(section);
    const id = cleanText(bead);
    if (!sec || !id) return '';
    return `${sec}:${id}`;
  };

  const loadExpandedRows = (storage) => {
    const out = new Set();
    if (!storage || typeof storage.getItem !== 'function') return out;
    try {
      const raw = storage.getItem(EXPAND_STORAGE_KEY);
      if (!raw) return out;
      const parsed = JSON.parse(raw);
      if (!Array.isArray(parsed)) return out;
      for (const entry of parsed) {
        const key = cleanText(entry);
        if (key && key.includes(':')) {
          out.add(key);
          if (out.size >= MAX_EXPANDED_KEYS) break;
        }
      }
    } catch {
      // Ignore corrupt or unavailable storage.
    }
    return out;
  };

  const saveExpandedRows = (storage, keys) => {
    if (!storage) return;
    const arr = [];
    if (keys && typeof keys[Symbol.iterator] === 'function') {
      for (const entry of keys) {
        const key = cleanText(entry);
        if (key && key.includes(':')) {
          arr.push(key);
          if (arr.length >= MAX_EXPANDED_KEYS) break;
        }
      }
    }
    try {
      if (arr.length === 0) {
        if (typeof storage.removeItem === 'function') {
          storage.removeItem(EXPAND_STORAGE_KEY);
        }
      } else if (typeof storage.setItem === 'function') {
        storage.setItem(EXPAND_STORAGE_KEY, JSON.stringify(arr));
      }
    } catch {
      // Ignore storage quota or private-browsing failures.
    }
  };

  const composeAskDraft = (currentText, rawTaskId) => {
    const existing = typeof currentText === 'string' ? currentText : '';
    const taskId = cleanText(rawTaskId);
    if (!taskId) {
      return { value: existing, cursor: existing.length, changed: false };
    }
    const prefix = `${taskId}: `;
    if (!existing.trim()) {
      return { value: prefix, cursor: prefix.length, changed: existing !== prefix };
    }
    const trimmedLead = existing.replace(/^[ \t]+/, '');
    if (trimmedLead.startsWith(prefix)) {
      return { value: existing, cursor: existing.length, changed: false };
    }
    if (trimmedLead === `${taskId}:`) {
      const next = `${existing} `;
      return { value: next, cursor: next.length, changed: true };
    }
    if (trimmedLead.startsWith(`${taskId}:`)) {
      return { value: existing, cursor: existing.length, changed: false };
    }
    const next = `${prefix}${trimmedLead}`;
    return { value: next, cursor: next.length, changed: true };
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskFilters = Object.freeze({
    FILTER_STORAGE_PREFIX,
    EXPAND_STORAGE_KEY,
    FILTER_SECTIONS,
    STAGE_CHIPS,
    emptyFilterState,
    normalizeFilterState,
    hasActiveFilter,
    loadSectionFilter,
    saveSectionFilter,
    toggleStageChip,
    toggleRepoChip,
    extractRepoFromPRURL,
    extractPRNumberFromURL,
    extractBeadPrefix,
    deriveItemRepo,
    normalizeFilterItem,
    readFilterItemFromElement,
    itemMatchesStageChip,
    itemMatchesQuery,
    prepareFilterState,
    matchesPreparedFilter,
    matchesFilter,
    filterItems,
    deriveRepoChips,
    makeExpandKey,
    loadExpandedRows,
    saveExpandedRows,
    composeAskDraft,
  });
})(typeof globalThis === 'undefined' ? this : globalThis);
