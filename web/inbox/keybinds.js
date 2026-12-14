((root) => {
  'use strict';

  const KEYBIND_MODE_KEY = 'qm_desk_keybind_mode_v1';
  const DEFAULT_MODE = 'emacs';
  const MODES = Object.freeze(['emacs', 'vim', 'standard']);
  const MAX_COUNT = 10000;
  const MAX_UNDO = 200;
  const EMACS_WORD_RE = /[\p{L}\p{N}]/u;
  const VIM_WORD_RE = /[\p{L}\p{N}_]/u;
  const MODIFIER_KEYS = new Set(['Shift', 'Control', 'Alt', 'Meta', 'CapsLock', 'AltGraph', 'Dead']);
  const VIM_PASSTHROUGH_KEYS = new Set([
    'Tab',
    'ArrowLeft',
    'ArrowRight',
    'ArrowUp',
    'ArrowDown',
    'Home',
    'End',
    'PageUp',
    'PageDown',
    'F1',
    'F2',
    'F3',
    'F4',
    'F5',
    'F6',
    'F7',
    'F8',
    'F9',
    'F10',
    'F11',
    'F12',
  ]);

  const normalizeMode = (raw) => {
    if (typeof raw !== 'string') return DEFAULT_MODE;
    const v = raw.trim().toLowerCase();
    return v === 'standard' || v === 'vim' || v === 'emacs' ? v : DEFAULT_MODE;
  };

  const loadKeybindMode = (storage) => {
    try {
      return normalizeMode(storage?.getItem?.(KEYBIND_MODE_KEY));
    } catch {
      return DEFAULT_MODE;
    }
  };

  const saveKeybindMode = (storage, mode) => {
    const normalized = normalizeMode(mode);
    try {
      storage?.setItem?.(KEYBIND_MODE_KEY, normalized);
    } catch {
      // Ignore storage quota or private-browsing failures.
    }
    return normalized;
  };

  const clampInt = (n, min, max) => {
    if (!Number.isFinite(n)) return min;
    return Math.max(min, Math.min(max, Math.trunc(n)));
  };

  const normalizeBuffer = (buf) => {
    const value = typeof buf?.value === 'string' ? buf.value : String(buf?.value ?? '');
    const len = value.length;
    const rawStart = typeof buf?.selectionStart === 'number' ? buf.selectionStart : len;
    const rawEnd = typeof buf?.selectionEnd === 'number' ? buf.selectionEnd : rawStart;
    const a = clampInt(rawStart, 0, len);
    const b = clampInt(rawEnd, 0, len);
    return {
      value,
      selectionStart: Math.min(a, b),
      selectionEnd: Math.max(a, b),
    };
  };

  const lineStart = (text, pos) => {
    const p = clampInt(pos, 0, text.length);
    if (p === 0) return 0;
    const idx = text.lastIndexOf('\n', p - 1);
    return idx === -1 ? 0 : idx + 1;
  };

  const lineEnd = (text, pos) => {
    const p = clampInt(pos, 0, text.length);
    const idx = text.indexOf('\n', p);
    return idx === -1 ? text.length : idx;
  };

  const isHighSurrogate = (code) => code >= 0xd800 && code <= 0xdbff;
  const isLowSurrogate = (code) => code >= 0xdc00 && code <= 0xdfff;

  const alignCodePoint = (text, pos) => {
    const p = clampInt(pos, 0, text.length);
    if (
      p > 0 &&
      p < text.length &&
      isLowSurrogate(text.charCodeAt(p)) &&
      isHighSurrogate(text.charCodeAt(p - 1))
    ) {
      return p - 1;
    }
    return p;
  };

  const prevCharPos = (text, pos, minPos = 0) => {
    const p = clampInt(pos, minPos, text.length);
    if (p <= minPos) return minPos;
    if (
      p - 2 >= minPos &&
      isLowSurrogate(text.charCodeAt(p - 1)) &&
      isHighSurrogate(text.charCodeAt(p - 2))
    ) {
      return p - 2;
    }
    return p - 1;
  };

  const nextCharPos = (text, pos, maxPos = text.length) => {
    const p = clampInt(pos, 0, maxPos);
    if (p >= maxPos) return maxPos;
    if (
      p + 1 < maxPos &&
      isHighSurrogate(text.charCodeAt(p)) &&
      isLowSurrogate(text.charCodeAt(p + 1))
    ) {
      return p + 2;
    }
    return p + 1;
  };

  const stepBackwardChars = (text, pos, count, minPos = 0) => {
    let p = alignCodePoint(text, pos);
    for (let i = 0; i < count && p > minPos; i += 1) {
      p = prevCharPos(text, p, minPos);
    }
    return p;
  };

  const stepForwardChars = (text, pos, count, maxPos = text.length) => {
    let p = alignCodePoint(text, pos);
    for (let i = 0; i < count && p < maxPos; i += 1) {
      p = nextCharPos(text, p, maxPos);
    }
    return p;
  };

  const firstNonBlank = (text, ls, le) => {
    let i = ls;
    while (i < le && (text[i] === ' ' || text[i] === '\t')) i += 1;
    if (i >= le) return le > ls ? prevCharPos(text, le, ls) : ls;
    return i;
  };

  const clampNormalPos = (text, pos) => {
    const p = alignCodePoint(text, pos);
    const ls = lineStart(text, p);
    const le = lineEnd(text, p);
    if (le > ls && p >= le) return prevCharPos(text, le, ls);
    return p;
  };

  const getLineRanges = (text) => {
    const ranges = [];
    let start = 0;
    for (let i = 0; i <= text.length; i += 1) {
      if (i === text.length || text[i] === '\n') {
        ranges.push({ start, end: i });
        start = i + 1;
      }
    }
    return ranges;
  };

  const findLineIndex = (ranges, pos) => {
    for (let i = 0; i < ranges.length; i += 1) {
      if (pos <= ranges[i].end) return i;
    }
    return ranges.length - 1;
  };

  const isHorizontalWS = (ch) => ch === ' ' || ch === '\t';
  const isWhitespace = (ch) => ch === ' ' || ch === '\t' || ch === '\n' || ch === '\r';
  const isEmacsWordChar = (ch) => Boolean(ch) && EMACS_WORD_RE.test(ch);

  const vimCharClass = (ch) => {
    if (!ch || isWhitespace(ch)) return 0;
    if (VIM_WORD_RE.test(ch)) return 1;
    return 2;
  };

  const emacsBackwardWord = (text, pos) => {
    let i = clampInt(pos, 0, text.length);
    while (i > 0 && !isEmacsWordChar(text[i - 1])) i -= 1;
    while (i > 0 && isEmacsWordChar(text[i - 1])) i -= 1;
    return i;
  };

  const emacsForwardWord = (text, pos) => {
    let i = clampInt(pos, 0, text.length);
    while (i < text.length && !isEmacsWordChar(text[i])) i += 1;
    while (i < text.length && isEmacsWordChar(text[i])) i += 1;
    return i;
  };

  const unixBackwardWord = (text, pos) => {
    let i = clampInt(pos, 0, text.length);
    while (i > 0 && isWhitespace(text[i - 1])) i -= 1;
    while (i > 0 && !isWhitespace(text[i - 1])) i -= 1;
    return i;
  };

  const vimForwardWordOnce = (text, pos) => {
    let i = clampInt(pos, 0, text.length);
    if (i >= text.length) return text.length;
    if (text[i] === '\n') {
      i += 1;
      while (i < text.length && isHorizontalWS(text[i])) i += 1;
      return i;
    }
    const cls = vimCharClass(text[i]);
    if (cls !== 0) {
      while (i < text.length && text[i] !== '\n' && vimCharClass(text[i]) === cls) i += 1;
    }
    while (i < text.length && vimCharClass(text[i]) === 0) {
      if (text[i] === '\n') {
        i += 1;
        while (i < text.length && isHorizontalWS(text[i])) i += 1;
        break;
      }
      i += 1;
    }
    return i;
  };

  const vimBackwardWordOnce = (text, pos) => {
    let i = clampInt(pos, 0, text.length);
    if (i <= 0) return 0;
    i -= 1;
    while (i > 0 && vimCharClass(text[i]) === 0) i -= 1;
    const cls = vimCharClass(text[i]);
    if (cls === 0) return 0;
    while (i > 0 && vimCharClass(text[i - 1]) === cls) i -= 1;
    return i;
  };

  const vimWordEndOnce = (text, pos) => {
    if (!text.length) return 0;
    const p = alignCodePoint(text, pos);
    if (p >= text.length) return text.length;
    let i = nextCharPos(text, p, text.length);
    while (i < text.length && vimCharClass(text[i]) === 0) {
      i = nextCharPos(text, i, text.length);
    }
    if (i >= text.length) {
      const ls = lineStart(text, p);
      const le = lineEnd(text, p);
      if (ls === le) return p;
      return clampNormalPos(text, Math.max(p, prevCharPos(text, text.length, p)));
    }
    const cls = vimCharClass(text[i]);
    while (true) {
      const next = nextCharPos(text, i, text.length);
      if (next >= text.length || vimCharClass(text[next]) !== cls) break;
      i = next;
    }
    return i;
  };

  const vimDeleteWordEnd = (text, pos, count) => {
    let i = clampInt(pos, 0, text.length);
    for (let step = 0; step < count; step += 1) {
      if (i >= text.length) break;
      if (step < count - 1) {
        i = vimForwardWordOnce(text, i);
        continue;
      }
      if (text[i] === '\n') {
        if (step > 0) i += 1;
        break;
      }
      const le = lineEnd(text, i);
      const cls = vimCharClass(text[i]);
      if (cls !== 0) {
        while (i < le && vimCharClass(text[i]) === cls) i += 1;
      }
      while (i < le && isHorizontalWS(text[i])) i += 1;
    }
    return i;
  };

  const vimChangeWordEnd = (text, pos, count) => {
    let i = clampInt(pos, 0, text.length);
    for (let step = 0; step < count; step += 1) {
      if (i >= text.length) break;
      if (step < count - 1) {
        i = vimForwardWordOnce(text, i);
        continue;
      }
      const le = lineEnd(text, i);
      if (i >= le) break;
      const cls = vimCharClass(text[i]);
      if (cls === 0) {
        while (i < le && isHorizontalWS(text[i])) i += 1;
      } else {
        while (i < le && vimCharClass(text[i]) === cls) i += 1;
      }
    }
    return i;
  };

  const deleteLinesRange = (text, startLineIdx, endLineIdx) => {
    const ranges = getLineRanges(text);
    const fromIdx = clampInt(startLineIdx, 0, ranges.length - 1);
    const toIdx = clampInt(endLineIdx, fromIdx, ranges.length - 1);
    const deletedText = text.slice(ranges[fromIdx].start, ranges[toIdx].end);

    let nextValue;
    let cursorLineIdx;
    if (fromIdx === 0 && toIdx === ranges.length - 1) {
      nextValue = '';
      cursorLineIdx = 0;
    } else if (toIdx < ranges.length - 1) {
      nextValue = text.slice(0, ranges[fromIdx].start) + text.slice(ranges[toIdx].end + 1);
      cursorLineIdx = fromIdx;
    } else {
      nextValue = text.slice(0, ranges[fromIdx].start - 1);
      cursorLineIdx = fromIdx - 1;
    }

    const nextRanges = getLineRanges(nextValue);
    const target = nextRanges[clampInt(cursorLineIdx, 0, nextRanges.length - 1)];
    const nextPos = firstNonBlank(nextValue, target.start, target.end);
    return { nextValue, nextPos, deletedText };
  };

  const changeLinesRange = (text, startLineIdx, endLineIdx) => {
    const ranges = getLineRanges(text);
    const fromIdx = clampInt(startLineIdx, 0, ranges.length - 1);
    const toIdx = clampInt(endLineIdx, fromIdx, ranges.length - 1);
    const deletedText = text.slice(ranges[fromIdx].start, ranges[toIdx].end);
    const nextValue = text.slice(0, ranges[fromIdx].start) + text.slice(ranges[toIdx].end);
    const nextPos = ranges[fromIdx].start;
    return { nextValue, nextPos, deletedText };
  };

  const transposeAt = (value, rawPos) => {
    const pos = alignCodePoint(value, rawPos);
    if (value.length < 2 || pos === 0) return null;
    const atEol = pos === value.length || value[pos] === '\n';
    if (atEol) {
      const secondStart = prevCharPos(value, pos, 0);
      const firstStart = prevCharPos(value, secondStart, 0);
      if (
        firstStart < secondStart &&
        value[secondStart] !== '\n' &&
        value[firstStart] !== '\n'
      ) {
        const first = value.slice(firstStart, secondStart);
        const second = value.slice(secondStart, pos);
        return {
          nextValue: value.slice(0, firstStart) + second + first + value.slice(pos),
          nextPos: pos,
        };
      }
      if (pos < value.length) {
        const prevStart = prevCharPos(value, pos, 0);
        const nextEnd = nextCharPos(value, pos, value.length);
        const prevCh = value.slice(prevStart, pos);
        const nextCh = value.slice(pos, nextEnd);
        return {
          nextValue: value.slice(0, prevStart) + nextCh + prevCh + value.slice(nextEnd),
          nextPos: nextEnd,
        };
      }
      return null;
    }
    const prevStart = prevCharPos(value, pos, 0);
    const nextEnd = nextCharPos(value, pos, value.length);
    const prevCh = value.slice(prevStart, pos);
    const nextCh = value.slice(pos, nextEnd);
    return {
      nextValue: value.slice(0, prevStart) + nextCh + prevCh + value.slice(nextEnd),
      nextPos: nextEnd,
    };
  };

  const isSendShortcut = (ev) =>
    Boolean((ev.metaKey || ev.ctrlKey) && !ev.altKey && ev.key === 'Enter');

  const isEscOrCtrlBracket = (ev) => {
    if (ev.altKey || ev.metaKey) return false;
    if (!ev.ctrlKey && ev.key === 'Escape') return true;
    return Boolean(ev.ctrlKey && !ev.shiftKey && (ev.key === '[' || ev.code === 'BracketLeft'));
  };

  const isAsciiPrintable = (key) =>
    typeof key === 'string' && key.length === 1 && key.charCodeAt(0) >= 0x20 && key.charCodeAt(0) <= 0x7e;

  const matchAltLetter = (ev, letter) => {
    if (!ev.altKey || ev.ctrlKey || ev.metaKey || ev.shiftKey) return false;
    const low = letter.toLowerCase();
    if (typeof ev.key === 'string' && ev.key.toLowerCase() === low) return true;
    if (!isAsciiPrintable(ev.key)) {
      return ev.code === `Key${letter.toUpperCase()}`;
    }
    return false;
  };

  const createKeybindEngine = (options = {}) => {
    let mode = normalizeMode(options.mode ?? DEFAULT_MODE);
    let vimMode = options.vimMode === 'normal' ? 'normal' : 'insert';
    let composing = false;
    let preferredCol = null;
    let killBuffer = '';
    let lastCommandWasKill = false;
    let vimRegister = { text: '', linewise: false };
    let pendingCount = '';
    let pendingOp = '';
    let pendingMotionCount = '';
    let undoStack = [];
    let insertBaseSnapshot =
      typeof options.initialValue === 'string'
        ? {
            value: options.initialValue,
            selectionStart: options.initialValue.length,
            selectionEnd: options.initialValue.length,
          }
        : null;
    let insertDirty = false;

    const getPendingDisplay = () => `${pendingCount}${pendingOp}${pendingMotionCount}`;

    const clearPending = () => {
      pendingCount = '';
      pendingOp = '';
      pendingMotionCount = '';
    };

    const pushUndo = (snap) => {
      const normalized = normalizeBuffer(snap);
      const top = undoStack[undoStack.length - 1];
      if (top && top.value === normalized.value) {
        return;
      }
      undoStack.push(normalized);
      if (undoStack.length > MAX_UNDO) {
        undoStack.shift();
      }
    };

    const parseCount = (str, fallback = 1) => {
      if (!str) return fallback;
      const parsed = Number.parseInt(str, 10);
      if (!Number.isFinite(parsed) || parsed <= 0) return fallback;
      return Math.min(parsed, MAX_COUNT);
    };

    const effectiveCount = () => {
      const hasOuter = pendingCount.length > 0;
      const hasInner = pendingMotionCount.length > 0;
      if (!hasOuter && !hasInner) return { explicit: false, count: 1 };
      const c1 = parseCount(pendingCount, 1);
      const c2 = parseCount(pendingMotionCount, 1);
      return { explicit: true, count: Math.min(c1 * c2, MAX_COUNT) };
    };

    const makeResult = (overrides = {}) => ({
      handled: false,
      preventDefault: false,
      action: null,
      changed: false,
      mode,
      vimMode,
      pending: mode === 'vim' && vimMode === 'normal' ? getPendingDisplay() : '',
      ...overrides,
    });

    const emitNoop = () => makeResult({ handled: true, preventDefault: true, action: 'noop' });

    const emitMove = (value, pos, extra = {}) => {
      const p = clampInt(pos, 0, value.length);
      return makeResult({
        handled: true,
        preventDefault: true,
        action: 'move',
        value,
        selectionStart: p,
        selectionEnd: p,
        changed: false,
        ...extra,
      });
    };

    const emitEdit = (prevValue, nextValue, pos, extra = {}) => {
      const p = clampInt(pos, 0, nextValue.length);
      return makeResult({
        handled: true,
        preventDefault: true,
        action: 'edit',
        value: nextValue,
        selectionStart: p,
        selectionEnd: p,
        changed: nextValue !== prevValue,
        ...extra,
      });
    };

    const recordKill = (killed, direction) => {
      if (!killed) return;
      if (lastCommandWasKill) {
        killBuffer = direction === 'backward' ? killed + killBuffer : killBuffer + killed;
      } else {
        killBuffer = killed;
      }
      lastCommandWasKill = true;
    };

    const moveVertical = (text, pos, deltaLines, isVimNormal) => {
      const ranges = getLineRanges(text);
      const curIdx = findLineIndex(ranges, pos);
      if (preferredCol === null) {
        preferredCol = pos - ranges[curIdx].start;
      }
      const nextIdx = clampInt(curIdx + deltaLines, 0, ranges.length - 1);
      if (nextIdx === curIdx) {
        return isVimNormal ? clampNormalPos(text, pos) : pos;
      }
      const target = ranges[nextIdx];
      const lineLen = target.end - target.start;
      const maxCol = isVimNormal ? Math.max(0, lineLen - 1) : lineLen;
      const candidate = target.start + Math.min(preferredCol, maxCol);
      return isVimNormal ? clampNormalPos(text, candidate) : alignCodePoint(text, candidate);
    };

    const enterInsertMode = (buf, nextPos) => {
      vimMode = 'insert';
      insertBaseSnapshot = { value: buf.value, selectionStart: buf.selectionStart, selectionEnd: buf.selectionEnd };
      insertDirty = false;
      return emitMove(buf.value, nextPos, { action: 'mode' });
    };

    const enterInsertWithEdit = (buf, nextValue, nextPos) => {
      if (nextValue !== buf.value) {
        pushUndo(buf);
        vimMode = 'insert';
        insertBaseSnapshot = null;
        insertDirty = true;
        return emitEdit(buf.value, nextValue, nextPos);
      }
      return enterInsertMode(buf, nextPos);
    };

    const handleEmacsAlt = (buf, ev) => {
      const { value, selectionStart, selectionEnd } = buf;
      const hasSelection = selectionStart !== selectionEnd;
      const pos = selectionStart;

      if (matchAltLetter(ev, 'b')) {
        preferredCol = null;
        lastCommandWasKill = false;
        return emitMove(value, emacsBackwardWord(value, pos));
      }
      if (matchAltLetter(ev, 'f')) {
        preferredCol = null;
        lastCommandWasKill = false;
        return emitMove(value, emacsForwardWord(value, hasSelection ? selectionEnd : pos));
      }
      if (matchAltLetter(ev, 'd')) {
        preferredCol = null;
        const delEnd = hasSelection ? selectionEnd : emacsForwardWord(value, pos);
        if (delEnd <= pos) return emitNoop();
        recordKill(value.slice(pos, delEnd), 'forward');
        return emitEdit(value, value.slice(0, pos) + value.slice(delEnd), pos);
      }
      if (!ev.shiftKey && (ev.key === 'Backspace' || ev.code === 'Backspace')) {
        preferredCol = null;
        const delStart = hasSelection ? selectionStart : emacsBackwardWord(value, pos);
        const delEnd = hasSelection ? selectionEnd : pos;
        if (delEnd <= delStart) return emitNoop();
        recordKill(value.slice(delStart, delEnd), 'backward');
        return emitEdit(value, value.slice(0, delStart) + value.slice(delEnd), delStart);
      }
      return makeResult();
    };

    const handleEmacsCtrlKillOrEdit = (buf, k) => {
      const { value, selectionStart, selectionEnd } = buf;
      const hasSelection = selectionStart !== selectionEnd;
      const pos = selectionStart;
      preferredCol = null;

      if (k === 'd') {
        lastCommandWasKill = false;
        if (hasSelection) return emitEdit(value, value.slice(0, selectionStart) + value.slice(selectionEnd), selectionStart);
        if (pos >= value.length) return emitNoop();
        const delEnd = nextCharPos(value, pos, value.length);
        return emitEdit(value, value.slice(0, pos) + value.slice(delEnd), pos);
      }
      if (k === 'h') {
        lastCommandWasKill = false;
        if (hasSelection) return emitEdit(value, value.slice(0, selectionStart) + value.slice(selectionEnd), selectionStart);
        if (pos <= 0) return emitNoop();
        const delStart = prevCharPos(value, pos, 0);
        return emitEdit(value, value.slice(0, delStart) + value.slice(pos), delStart);
      }
      if (k === 'k') {
        const eol = lineEnd(value, pos);
        const delEnd = pos < eol ? eol : pos < value.length && value[pos] === '\n' ? pos + 1 : pos;
        if (delEnd <= pos) return emitNoop();
        recordKill(value.slice(pos, delEnd), 'forward');
        return emitEdit(value, value.slice(0, pos) + value.slice(delEnd), pos);
      }
      if (k === 'u') {
        const endPos = hasSelection ? selectionEnd : pos;
        const bol = lineStart(value, selectionStart);
        if (endPos <= bol) return emitNoop();
        recordKill(value.slice(bol, endPos), 'backward');
        return emitEdit(value, value.slice(0, bol) + value.slice(endPos), bol);
      }
      if (k === 'w') {
        const delStart = hasSelection ? selectionStart : unixBackwardWord(value, pos);
        const delEnd = hasSelection ? selectionEnd : pos;
        if (delEnd <= delStart) return emitNoop();
        recordKill(value.slice(delStart, delEnd), 'backward');
        return emitEdit(value, value.slice(0, delStart) + value.slice(delEnd), delStart);
      }
      if (k === 'y') {
        lastCommandWasKill = false;
        if (!killBuffer) return emitNoop();
        const nextValue = value.slice(0, selectionStart) + killBuffer + value.slice(selectionEnd);
        return emitEdit(value, nextValue, selectionStart + killBuffer.length);
      }
      if (k === 't') {
        lastCommandWasKill = false;
        const swapped = transposeAt(value, pos);
        return swapped ? emitEdit(value, swapped.nextValue, swapped.nextPos) : emitNoop();
      }
      return null;
    };

    const handleEmacsCtrl = (buf, k) => {
      const { value, selectionStart, selectionEnd } = buf;
      const hasSelection = selectionStart !== selectionEnd;
      const pos = selectionStart;

      if (k === 'a' || k === 'e' || k === 'b' || k === 'f') {
        preferredCol = null;
        lastCommandWasKill = false;
        if (k === 'a') return emitMove(value, lineStart(value, pos));
        if (k === 'e') return emitMove(value, lineEnd(value, hasSelection ? selectionEnd : pos));
        if (k === 'b') return emitMove(value, hasSelection ? selectionStart : prevCharPos(value, pos, 0));
        return emitMove(value, hasSelection ? selectionEnd : nextCharPos(value, pos, value.length));
      }
      if (k === 'p') {
        lastCommandWasKill = false;
        return emitMove(value, moveVertical(value, pos, -1, false));
      }
      if (k === 'n') {
        lastCommandWasKill = false;
        return emitMove(value, moveVertical(value, hasSelection ? selectionEnd : pos, 1, false));
      }
      return handleEmacsCtrlKillOrEdit(buf, k);
    };

    const handleEmacsKeyDown = (buf, ev) => {
      if (ev.metaKey) return makeResult();
      if (ev.altKey && !ev.ctrlKey) return handleEmacsAlt(buf, ev);
      if (ev.ctrlKey && !ev.altKey && !ev.shiftKey && typeof ev.key === 'string') {
        const res = handleEmacsCtrl(buf, ev.key.toLowerCase());
        if (res) return res;
      }
      if (!MODIFIER_KEYS.has(ev.key)) {
        preferredCol = null;
        lastCommandWasKill = false;
      }
      return makeResult();
    };

    const applyOperatorRange = (buf, op, rangeStart, rangeEnd, linewise, lineRange) => {
      const { value } = buf;
      if (linewise && lineRange) {
        const [fromLine, toLine] = lineRange;
        if (op === 'y') {
          const ranges = getLineRanges(value);
          const a = clampInt(fromLine, 0, ranges.length - 1);
          const b = clampInt(toLine, a, ranges.length - 1);
          vimRegister = { text: value.slice(ranges[a].start, ranges[b].end), linewise: true };
          return emitNoop();
        }
        if (op === 'd') {
          const res = deleteLinesRange(value, fromLine, toLine);
          if (res.nextValue === value) return emitNoop();
          vimRegister = { text: res.deletedText, linewise: true };
          pushUndo(buf);
          return emitEdit(value, res.nextValue, res.nextPos);
        }
        if (op === 'c') {
          const res = changeLinesRange(value, fromLine, toLine);
          vimRegister = { text: res.deletedText, linewise: true };
          return enterInsertWithEdit(buf, res.nextValue, res.nextPos);
        }
      }

      const start = clampInt(Math.min(rangeStart, rangeEnd), 0, value.length);
      const end = clampInt(Math.max(rangeStart, rangeEnd), 0, value.length);
      if (op === 'y') {
        if (end > start) vimRegister = { text: value.slice(start, end), linewise: false };
        return emitNoop();
      }
      if (op === 'c') {
        if (end > start) vimRegister = { text: value.slice(start, end), linewise: false };
        const nextValue = value.slice(0, start) + value.slice(end);
        return enterInsertWithEdit(buf, nextValue, start);
      }
      if (op === 'd') {
        if (end <= start) return emitNoop();
        pushUndo(buf);
        vimRegister = { text: value.slice(start, end), linewise: false };
        const nextValue = value.slice(0, start) + value.slice(end);
        return emitEdit(value, nextValue, clampNormalPos(nextValue, start));
      }
      return emitNoop();
    };

    const handleVimPendingReplace = (buf, ev, pos) => {
      if (ev.ctrlKey || ev.altKey) {
        clearPending();
        return emitNoop();
      }
      const keyStr = typeof ev.key === 'string' ? ev.key : '';
      const repChar = keyStr === 'Enter' ? '\n' : [...keyStr].length === 1 ? keyStr : '';
      const { count } = effectiveCount();
      clearPending();
      preferredCol = null;
      if (!repChar) return emitNoop();
      const le = lineEnd(buf.value, pos);
      if (pos >= le) return emitNoop();
      let repEnd = pos;
      let taken = 0;
      while (taken < count && repEnd < le) {
        repEnd = nextCharPos(buf.value, repEnd, le);
        taken += 1;
      }
      if (taken < count) return emitNoop();
      pushUndo(buf);
      const inserted = repChar.repeat(count);
      const nextValue = buf.value.slice(0, pos) + inserted + buf.value.slice(repEnd);
      const nextPos =
        repChar === '\n'
          ? firstNonBlank(nextValue, pos + inserted.length, lineEnd(nextValue, pos + inserted.length))
          : prevCharPos(nextValue, pos + inserted.length, pos);
      return emitEdit(buf.value, nextValue, clampNormalPos(nextValue, nextPos));
    };

    const handleVimPendingG = (buf, ev, pos) => {
      const op = pendingOp.length === 2 ? pendingOp[0] : '';
      const { explicit, count } = effectiveCount();
      clearPending();
      preferredCol = null;
      if (ev.key !== 'g') return emitNoop();
      const ranges = getLineRanges(buf.value);
      const targetLineIdx = explicit ? clampInt(count - 1, 0, ranges.length - 1) : 0;
      if (op) {
        const curIdx = findLineIndex(ranges, pos);
        return applyOperatorRange(buf, op, 0, 0, true, [
          Math.min(curIdx, targetLineIdx),
          Math.max(curIdx, targetLineIdx),
        ]);
      }
      const target = ranges[targetLineIdx];
      return emitMove(buf.value, firstNonBlank(buf.value, target.start, target.end));
    };

    const handleVimPendingOperator = (buf, ev, pos) => {
      const op = pendingOp;
      const { explicit, count } = effectiveCount();
      if (ev.key === 'g') {
        pendingOp = `${op}g`;
        return emitNoop();
      }

      clearPending();
      preferredCol = null;
      const { value } = buf;
      const ranges = getLineRanges(value);
      const curIdx = findLineIndex(ranges, pos);
      const { start: ls, end: le } = ranges[curIdx];

      if (ev.key === op) {
        return applyOperatorRange(buf, op, 0, 0, true, [
          curIdx,
          clampInt(curIdx + count - 1, curIdx, ranges.length - 1),
        ]);
      }
      if (ev.key === 'w') {
        const endPos =
          op === 'c' ? vimChangeWordEnd(value, pos, count) : vimDeleteWordEnd(value, pos, count);
        return applyOperatorRange(buf, op, pos, endPos, false, null);
      }
      if (ev.key === 'b') {
        let p = pos;
        for (let i = 0; i < count; i += 1) p = vimBackwardWordOnce(value, p);
        return applyOperatorRange(buf, op, p, pos, false, null);
      }
      if (ev.key === 'e') {
        if (pos >= value.length) return emitNoop();
        let p = pos;
        for (let i = 0; i < count; i += 1) p = vimWordEndOnce(value, p);
        if (p < pos || (p === pos && value[pos] === '\n')) return emitNoop();
        const endPos = nextCharPos(value, p, value.length);
        return applyOperatorRange(buf, op, pos, endPos, false, null);
      }
      if (ev.key === '$') {
        const endLineIdx = clampInt(curIdx + count - 1, curIdx, ranges.length - 1);
        return applyOperatorRange(buf, op, pos, ranges[endLineIdx].end, false, null);
      }
      if (ev.key === '0') return applyOperatorRange(buf, op, ls, pos, false, null);
      if (ev.key === '^') return applyOperatorRange(buf, op, firstNonBlank(value, ls, le), pos, false, null);
      if (ev.key === 'h') return applyOperatorRange(buf, op, stepBackwardChars(value, pos, count, ls), pos, false, null);
      if (ev.key === 'l') return applyOperatorRange(buf, op, pos, stepForwardChars(value, pos, count, le), false, null);
      if (ev.key === 'j') {
        return applyOperatorRange(buf, op, 0, 0, true, [
          curIdx,
          clampInt(curIdx + count, curIdx, ranges.length - 1),
        ]);
      }
      if (ev.key === 'k') {
        return applyOperatorRange(buf, op, 0, 0, true, [clampInt(curIdx - count, 0, curIdx), curIdx]);
      }
      if (ev.key === 'G') {
        const targetIdx = explicit ? clampInt(count - 1, 0, ranges.length - 1) : ranges.length - 1;
        return applyOperatorRange(buf, op, 0, 0, true, [
          Math.min(curIdx, targetIdx),
          Math.max(curIdx, targetIdx),
        ]);
      }
      return emitNoop();
    };

    const handleVimPut = (buf, pos, ls, le, count, before) => {
      if (!vimRegister.text && !vimRegister.linewise) return emitNoop();
      const { value } = buf;
      if (vimRegister.linewise) {
        const block = Array(count).fill(vimRegister.text).join('\n');
        if (!value.length) {
          if (!block.length) return emitNoop();
          pushUndo(buf);
          const nextRanges = getLineRanges(block);
          return emitEdit(value, block, firstNonBlank(block, nextRanges[0].start, nextRanges[0].end));
        }
        pushUndo(buf);
        if (before) {
          const nextValue = `${value.slice(0, ls)}${block}\n${value.slice(ls)}`;
          return emitEdit(value, nextValue, firstNonBlank(nextValue, ls, lineEnd(nextValue, ls)));
        }
        const nextValue = `${value.slice(0, le)}\n${block}${value.slice(le)}`;
        const insStart = le + 1;
        return emitEdit(value, nextValue, firstNonBlank(nextValue, insStart, lineEnd(nextValue, insStart)));
      }
      const inserted = vimRegister.text.repeat(count);
      if (!inserted.length) return emitNoop();
      pushUndo(buf);
      const insAt = before ? pos : pos < le ? nextCharPos(value, pos, le) : pos;
      const nextValue = value.slice(0, insAt) + inserted + value.slice(insAt);
      const nextPos = prevCharPos(nextValue, insAt + inserted.length, insAt);
      return emitEdit(value, nextValue, clampNormalPos(nextValue, nextPos));
    };

    const handleVimMotion = (value, key, pos, ranges, curIdx, count, explicit) => {
      const { start: ls, end: le } = ranges[curIdx];
      if (key === 'Enter') {
        const target = ranges[clampInt(curIdx + count, 0, ranges.length - 1)];
        return emitMove(value, firstNonBlank(value, target.start, target.end));
      }
      if (key === 'h' || key === 'Backspace') return emitMove(value, stepBackwardChars(value, pos, count, ls));
      if (key === 'l') {
        if (le <= ls) return emitMove(value, ls);
        const lastChar = prevCharPos(value, le, ls);
        return emitMove(value, Math.min(lastChar, stepForwardChars(value, pos, count, le)));
      }
      if (key === '0') return emitMove(value, ls);
      if (key === '^') return emitMove(value, firstNonBlank(value, ls, le));
      if (key === '$') {
        const target = ranges[clampInt(curIdx + count - 1, curIdx, ranges.length - 1)];
        return emitMove(
          value,
          target.end > target.start ? prevCharPos(value, target.end, target.start) : target.start,
        );
      }
      if (key === 'w') {
        let p = pos;
        for (let i = 0; i < count; i += 1) p = vimForwardWordOnce(value, p);
        return emitMove(value, clampNormalPos(value, p));
      }
      if (key === 'b') {
        let p = pos;
        for (let i = 0; i < count; i += 1) p = vimBackwardWordOnce(value, p);
        return emitMove(value, clampNormalPos(value, p));
      }
      if (key === 'e') {
        let p = pos;
        for (let i = 0; i < count; i += 1) p = vimWordEndOnce(value, p);
        return emitMove(value, clampNormalPos(value, p));
      }
      if (key === 'G') {
        const target = ranges[explicit ? clampInt(count - 1, 0, ranges.length - 1) : ranges.length - 1];
        return emitMove(value, firstNonBlank(value, target.start, target.end));
      }
      return null;
    };

    const handleVimNormalEditOrInsert = (buf, key, pos, ranges, curIdx, count) => {
      const { value } = buf;
      const { start: ls, end: le } = ranges[curIdx];

      if (key === 'i') return enterInsertMode(buf, pos);
      if (key === 'a') return enterInsertMode(buf, pos < le ? nextCharPos(value, pos, le) : pos);
      if (key === 'I') return enterInsertMode(buf, le > ls ? firstNonBlank(value, ls, le) : ls);
      if (key === 'A') return enterInsertMode(buf, le);
      if (key === 'o') return enterInsertWithEdit(buf, `${value.slice(0, le)}\n${value.slice(le)}`, le + 1);
      if (key === 'O') return enterInsertWithEdit(buf, `${value.slice(0, ls)}\n${value.slice(ls)}`, ls);

      if (key === 'x' || key === 'Delete') {
        if (pos >= le) return emitNoop();
        const delEnd = stepForwardChars(value, pos, count, le);
        pushUndo(buf);
        vimRegister = { text: value.slice(pos, delEnd), linewise: false };
        const nextValue = value.slice(0, pos) + value.slice(delEnd);
        return emitEdit(value, nextValue, clampNormalPos(nextValue, pos));
      }
      if (key === 'X') {
        if (pos <= ls) return emitNoop();
        const delStart = stepBackwardChars(value, pos, count, ls);
        pushUndo(buf);
        vimRegister = { text: value.slice(delStart, pos), linewise: false };
        const nextValue = value.slice(0, delStart) + value.slice(pos);
        return emitEdit(value, nextValue, clampNormalPos(nextValue, delStart));
      }
      if (key === 'D' || key === 'C' || key === 'Y') {
        const endIdx = clampInt(curIdx + count - 1, curIdx, ranges.length - 1);
        if (key === 'Y') return applyOperatorRange(buf, 'y', 0, 0, true, [curIdx, endIdx]);
        return applyOperatorRange(buf, key.toLowerCase(), pos, ranges[endIdx].end, false, null);
      }
      if (key === 'p' || key === 'P') {
        return handleVimPut(buf, pos, ls, le, count, key === 'P');
      }
      if (key === 'u') {
        if (undoStack.length === 0) return emitNoop();
        let snap = null;
        for (let i = 0; i < count && undoStack.length > 0; i += 1) {
          snap = undoStack.pop();
        }
        return snap ? emitEdit(value, snap.value, clampNormalPos(snap.value, snap.selectionStart)) : emitNoop();
      }
      return null;
    };

    const handleVimCtrlNormal = (ev, hasSelection) => {
      const low = typeof ev.key === 'string' ? ev.key.toLowerCase() : '';
      if (!ev.shiftKey && (low === 'u' || low === 'd')) {
        const { count } = effectiveCount();
        clearPending();
        return makeResult({
          handled: true,
          preventDefault: true,
          action: 'scroll',
          scroll: { direction: low === 'u' ? 'up' : 'down', amount: 'half-page', count },
        });
      }
      if (!ev.shiftKey && low === 'c') {
        if (hasSelection) return makeResult();
        clearPending();
        preferredCol = null;
        return makeResult({ handled: true, preventDefault: true, action: 'mode' });
      }
      return makeResult();
    };

    const consumeCountDigit = (key) => {
      if (/^[1-9]$/.test(key)) {
        if (pendingOp) {
          if (pendingMotionCount.length < 5) pendingMotionCount += key;
        } else if (pendingCount.length < 5) {
          pendingCount += key;
        }
        return true;
      }
      if (key === '0' && (pendingOp ? pendingMotionCount.length > 0 : pendingCount.length > 0)) {
        if (pendingOp) {
          if (pendingMotionCount.length < 5) pendingMotionCount += '0';
        } else if (pendingCount.length < 5) {
          pendingCount += '0';
        }
        return true;
      }
      return false;
    };

    const handleVimInsertKeyDown = (buf, ev) => {
      if (isEscOrCtrlBracket(ev)) {
        const { value, selectionStart } = buf;
        const ls = lineStart(value, selectionStart);
        const nextPos = selectionStart > ls ? prevCharPos(value, selectionStart, ls) : selectionStart;
        vimMode = 'normal';
        clearPending();
        preferredCol = null;
        insertBaseSnapshot = null;
        insertDirty = false;
        return emitMove(value, clampNormalPos(value, nextPos), { action: 'mode' });
      }
      return makeResult();
    };

    const handleVimNormalKeyDown = (buf, ev) => {
      const { value, selectionStart, selectionEnd } = buf;
      const pos = clampNormalPos(value, selectionStart);

      if (MODIFIER_KEYS.has(ev.key) || ev.metaKey) return makeResult();
      if (isEscOrCtrlBracket(ev)) {
        clearPending();
        preferredCol = null;
        return emitMove(value, pos, { action: 'mode' });
      }
      if (pendingOp === 'r') return handleVimPendingReplace(buf, ev, pos);
      if (ev.ctrlKey && !ev.altKey) return handleVimCtrlNormal(ev, selectionStart !== selectionEnd);
      if (ev.altKey) return makeResult();
      if (VIM_PASSTHROUGH_KEYS.has(ev.key)) {
        clearPending();
        return makeResult();
      }
      if (pendingOp === 'g' || pendingOp === 'dg' || pendingOp === 'cg' || pendingOp === 'yg') {
        return handleVimPendingG(buf, ev, pos);
      }
      if (consumeCountDigit(ev.key)) return emitNoop();
      if (pendingOp === 'd' || pendingOp === 'c' || pendingOp === 'y') {
        return handleVimPendingOperator(buf, ev, pos);
      }
      if (ev.key === 'd' || ev.key === 'c' || ev.key === 'y' || ev.key === 'g' || ev.key === 'r') {
        pendingOp = ev.key;
        return emitNoop();
      }

      const { explicit, count } = effectiveCount();
      clearPending();
      if (ev.key === 'j') return emitMove(value, moveVertical(value, pos, count, true));
      if (ev.key === 'k') return emitMove(value, moveVertical(value, pos, -count, true));
      preferredCol = null;

      if (ev.key === 'J' || ev.key === 'K') {
        return makeResult({
          handled: true,
          preventDefault: true,
          action: 'scroll',
          scroll: { direction: ev.key === 'J' ? 'down' : 'up', amount: 'line', count },
        });
      }

      const ranges = getLineRanges(value);
      const curIdx = findLineIndex(ranges, pos);
      const moved = handleVimMotion(value, ev.key, pos, ranges, curIdx, count, explicit);
      if (moved) return moved;

      const edited = handleVimNormalEditOrInsert(buf, ev.key, pos, ranges, curIdx, count);
      if (edited) return edited;

      if (typeof ev.key === 'string' && [...ev.key].length === 1) return emitNoop();
      return makeResult();
    };

    const handleKeyDown = (rawBuf, rawEv) => {
      const ev = rawEv || {};
      if (composing || ev.isComposing === true || ev.key === 'Process' || ev.keyCode === 229) {
        return makeResult();
      }
      if (isSendShortcut(ev)) {
        clearPending();
        return makeResult({ handled: true, preventDefault: true, action: 'send' });
      }
      const buf = normalizeBuffer(rawBuf);
      if (mode === 'standard') return makeResult();
      if (mode === 'emacs') return handleEmacsKeyDown(buf, ev);
      if (mode === 'vim') {
        return vimMode === 'normal'
          ? handleVimNormalKeyDown(buf, ev)
          : handleVimInsertKeyDown(buf, ev);
      }
      return makeResult();
    };

    const setMode = (nextMode, currentBuf) => {
      const normalized = normalizeMode(nextMode);
      const changed = mode !== normalized;
      mode = normalized;
      clearPending();
      preferredCol = null;
      lastCommandWasKill = false;
      if (changed) {
        undoStack = [];
      }
      if (mode === 'vim') {
        if (changed) {
          vimMode = 'insert';
          insertDirty = false;
          insertBaseSnapshot = currentBuf ? normalizeBuffer(currentBuf) : insertBaseSnapshot;
        }
      } else {
        insertBaseSnapshot = null;
        insertDirty = false;
      }
      return getState();
    };

    const setVimMode = (nextVimMode, currentBuf) => {
      vimMode = nextVimMode === 'normal' ? 'normal' : 'insert';
      clearPending();
      preferredCol = null;
      if (vimMode === 'insert') {
        insertDirty = false;
        insertBaseSnapshot = currentBuf ? normalizeBuffer(currentBuf) : null;
      } else {
        insertBaseSnapshot = null;
        insertDirty = false;
      }
      return getState();
    };

    const setComposing = (active) => {
      composing = Boolean(active);
    };

    const onBeforePaste = (rawBuf) => {
      if (mode !== 'vim') {
        lastCommandWasKill = false;
        preferredCol = null;
        return;
      }
      const buf = normalizeBuffer(rawBuf);
      if (vimMode === 'normal') {
        pushUndo(buf);
      } else if (!insertDirty) {
        insertBaseSnapshot = insertBaseSnapshot || buf;
      }
    };

    const onExternalInput = (rawNextBuf, rawPrevBuf) => {
      preferredCol = null;
      lastCommandWasKill = false;
      if (mode !== 'vim') return;
      const nextBuf = normalizeBuffer(rawNextBuf);
      if (vimMode === 'insert') {
        if (!insertDirty) {
          const base = insertBaseSnapshot || (rawPrevBuf ? normalizeBuffer(rawPrevBuf) : null);
          if (base && base.value !== nextBuf.value) {
            pushUndo(base);
            insertDirty = true;
            insertBaseSnapshot = null;
          }
        }
      } else if (rawPrevBuf) {
        const prevBuf = normalizeBuffer(rawPrevBuf);
        if (prevBuf.value !== nextBuf.value) {
          pushUndo(prevBuf);
        }
      }
    };

    const resetAfterSend = () => {
      clearPending();
      preferredCol = null;
      lastCommandWasKill = false;
      undoStack = [];
      if (mode === 'vim') {
        vimMode = 'insert';
        insertBaseSnapshot = { value: '', selectionStart: 0, selectionEnd: 0 };
        insertDirty = false;
      } else {
        insertBaseSnapshot = null;
        insertDirty = false;
      }
      return getState();
    };

    const onPointerInteraction = () => {
      preferredCol = null;
      lastCommandWasKill = false;
    };

    const getState = () => ({
      mode,
      vimMode,
      composing,
      pending: mode === 'vim' && vimMode === 'normal' ? getPendingDisplay() : '',
      killBuffer,
      vimRegister: { text: vimRegister.text, linewise: vimRegister.linewise },
      undoDepth: undoStack.length,
    });

    return {
      handleKeyDown,
      setMode,
      setVimMode,
      setComposing,
      onBeforePaste,
      onExternalInput,
      onPointerInteraction,
      resetAfterSend,
      getState,
    };
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskKeybinds = Object.freeze({
    KEYBIND_MODE_KEY,
    DEFAULT_MODE,
    MODES,
    normalizeMode,
    loadKeybindMode,
    saveKeybindMode,
    createKeybindEngine,
  });
})(typeof globalThis === 'undefined' ? this : globalThis);
