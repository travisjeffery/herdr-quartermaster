((root) => {
  'use strict';

  const MAX_BLOCK_DEPTH = 16;
  const MAX_INLINE_DEPTH = 8;
  const HTTP_SCHEME_RE = /^https?:\/\//i;
  const AUTHORITY_FALLBACK_RE = /^https?:\/\/([^/?#\\@\s]+(?:@[^/?#\\@\s]+)?)(?:[/?#]|$)/i;
  const BARE_URL_RE = /^https?:\/\/[^\s<>`"'\\]+/i;
  const BARE_URL_BOUNDARY_RE = /[\s([{]/;
  const PUNCT_RE = /[!"#$%&'()*+,\-./:;<=>?@[\\\]^_`{|}~]/;
  const ESCAPABLE_RE = /^[!"#$%&'()*+,\-./:;<=>?@[\\\]^_`{|}~]/;
  const FENCE_OPEN_RE = /^[ ]{0,3}(`{3,}|~{3,})([^\n]*)$/;
  const HEADING_RE = /^[ ]{0,3}(#{1,6})(?:[ \t]+(.*?))?[ \t]*$/;
  const HR_RE = /^[ ]{0,3}(?:(-[ \t]*){3,}|(\*[ \t]*){3,}|(_[ \t]*){3,})$/;
  const BLOCKQUOTE_RE = /^[ ]{0,3}>[ ]?(.*)$/;
  const UL_ITEM_RE = /^([ \t]*)([-*+])[ \t]+(.*)$/;
  const OL_ITEM_RE = /^([ \t]*)(\d{1,9})([.)])[ \t]+(.*)$/;
  const TABLE_SEP_CELL_RE = /^:?-+:?$/;
  const LANG_TOKEN_RE = /^[a-zA-Z0-9_.+-]{1,32}$/;
  const OPEN_BRACKET_FOR = { ')': '(', ']': '[', '}': '{' };

  const makeEl = (doc, tag, className, text) => {
    const node = doc.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  };

  const appendText = (doc, parent, text) => {
    if (!text) return;
    parent.appendChild(doc.createTextNode(text));
  };

  const hasControlOrSpace = (s) => {
    for (let i = 0; i < s.length; i += 1) {
      const code = s.charCodeAt(i);
      if (code <= 0x20 || code === 0x7f) return true;
    }
    return false;
  };

  const isEscapedAt = (s, idx) => {
    let slashes = 0;
    for (let k = idx - 1; k >= 0 && s[k] === '\\'; k -= 1) {
      slashes += 1;
    }
    return slashes % 2 === 1;
  };

  const sanitizeUrl = (raw) => {
    if (typeof raw !== 'string') return null;
    const trimmed = raw.trim();
    if (!trimmed || hasControlOrSpace(trimmed)) return null;
    if (!HTTP_SCHEME_RE.test(trimmed)) return null;

    const afterScheme = trimmed.slice(trimmed.indexOf(':') + 3);
    const authEnd = afterScheme.search(/[/?#]/);
    const authority = authEnd === -1 ? afterScheme : afterScheme.slice(0, authEnd);
    if (!authority || authority.includes('\\')) return null;

    if (typeof URL === 'function') {
      try {
        const parsed = new URL(trimmed);
        if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null;
        if (!parsed.hostname) return null;
        return parsed.href;
      } catch {
        return null;
      }
    }
    if (!AUTHORITY_FALLBACK_RE.test(trimmed)) return null;
    return trimmed;
  };

  const trimBareUrl = (raw) => {
    let url = raw;
    while (url.length > 0) {
      const last = url[url.length - 1];
      if ('.,;:!?\'"*_~'.includes(last)) {
        url = url.slice(0, -1);
        continue;
      }
      const open = OPEN_BRACKET_FOR[last];
      if (open) {
        let opens = 0;
        let closes = 0;
        for (let i = 0; i < url.length; i += 1) {
          if (url[i] === open) opens += 1;
          else if (url[i] === last) closes += 1;
        }
        if (closes > opens) {
          url = url.slice(0, -1);
          continue;
        }
      }
      break;
    }
    return url;
  };

  const findClosingBackticks = (src, from, tickCount) => {
    let i = from;
    while (i < src.length) {
      if (src[i] === '`') {
        let j = i;
        while (j < src.length && src[j] === '`') j += 1;
        if (j - i === tickCount) return i;
        i = j;
      } else {
        i += 1;
      }
    }
    return -1;
  };

  const findMatchingBracket = (src, start) => {
    let i = start + 1;
    let depth = 1;
    while (i < src.length && depth > 0) {
      const ch = src[i];
      if (ch === '\\' && i + 1 < src.length) {
        i += 2;
        continue;
      }
      if (ch === '`') {
        let j = i;
        while (j < src.length && src[j] === '`') j += 1;
        const closeTicks = findClosingBackticks(src, j, j - i);
        i = closeTicks === -1 ? j : closeTicks + (j - i);
        continue;
      }
      if (ch === '[') {
        depth += 1;
        if (depth > 16) return -1;
      } else if (ch === ']') {
        depth -= 1;
        if (depth === 0) return i;
      }
      i += 1;
    }
    return -1;
  };

  const parseLinkDestination = (src, start) => {
    let pos = start;
    while (pos < src.length && (src[pos] === ' ' || src[pos] === '\t')) pos += 1;

    if (src[pos] === '<') {
      pos += 1;
      const destStart = pos;
      while (pos < src.length && src[pos] !== '>' && src[pos] !== '\n' && src[pos] !== '<') {
        if (src[pos] === '\\' && pos + 1 < src.length) {
          pos += 2;
          continue;
        }
        pos += 1;
      }
      if (src[pos] !== '>') return null;
      return { dest: src.slice(destStart, pos), nextPos: pos + 1 };
    }

    let dest = '';
    let parenDepth = 0;
    while (pos < src.length) {
      const ch = src[pos];
      if (ch === '\n' || ch === '\r' || ch === ' ' || ch === '\t') break;
      if (ch === '\\' && pos + 1 < src.length && '()\\'.includes(src[pos + 1])) {
        dest += src[pos + 1];
        pos += 2;
        continue;
      }
      if (ch === '(') {
        parenDepth += 1;
        if (parenDepth > 32) return null;
      } else if (ch === ')') {
        if (parenDepth === 0) break;
        parenDepth -= 1;
      }
      dest += ch;
      pos += 1;
    }
    if (parenDepth !== 0) return null;
    return { dest, nextPos: pos };
  };

  const parseLinkTitle = (src, start) => {
    let pos = start;
    while (pos < src.length && (src[pos] === ' ' || src[pos] === '\t')) pos += 1;
    if (src[pos] !== '"' && src[pos] !== "'") {
      return { title: '', nextPos: pos };
    }
    const quote = src[pos];
    pos += 1;
    let title = '';
    while (pos < src.length && src[pos] !== quote && src[pos] !== '\n') {
      if (src[pos] === '\\' && pos + 1 < src.length) {
        title += src[pos + 1];
        pos += 2;
        continue;
      }
      title += src[pos];
      pos += 1;
    }
    if (src[pos] !== quote) return null;
    pos += 1;
    while (pos < src.length && (src[pos] === ' ' || src[pos] === '\t')) pos += 1;
    return { title, nextPos: pos };
  };

  const parseMarkdownLink = (src, start) => {
    if (src[start] !== '[') return null;
    const closeBracket = findMatchingBracket(src, start);
    if (closeBracket === -1 || src[closeBracket + 1] !== '(') return null;

    const destRes = parseLinkDestination(src, closeBracket + 2);
    if (!destRes) return null;

    const titleRes = parseLinkTitle(src, destRes.nextPos);
    if (!titleRes || src[titleRes.nextPos] !== ')') return null;

    return {
      label: src.slice(start + 1, closeBracket),
      dest: destRes.dest,
      title: titleRes.title,
      end: titleRes.nextPos + 1,
      raw: src.slice(start, titleRes.nextPos + 1),
    };
  };

  const pushTextToken = (tokens, text) => {
    if (!text) return;
    const prev = tokens[tokens.length - 1];
    if (prev && prev.type === 'text') {
      prev.value += text;
    } else {
      tokens.push({ type: 'text', value: text });
    }
  };

  const tryAngleAutolink = (src, start) => {
    let close = start + 1;
    while (close < src.length && src[close] !== '>' && src[close] !== '<' && !/\s/.test(src[close])) {
      close += 1;
    }
    if (close >= src.length || src[close] !== '>') return null;
    const candidate = src.slice(start + 1, close);
    if (!HTTP_SCHEME_RE.test(candidate)) return null;
    const safeHref = sanitizeUrl(candidate);
    if (!safeHref) return null;
    return { token: { type: 'autolink', href: safeHref, text: candidate }, nextPos: close + 1 };
  };

  const isBareUrlBoundary = (src, start) => {
    let pos = start;
    while (pos > 0 && '*_~'.includes(src[pos - 1])) {
      pos -= 1;
    }
    if (pos === 0) return true;
    const prevCh = src[pos - 1];
    if (BARE_URL_BOUNDARY_RE.test(prevCh)) return true;
    if (prevCh === '"' || prevCh === "'") {
      return pos === 1 || /\s/.test(src[pos - 2]);
    }
    return false;
  };

  const tryBareUrl = (src, start) => {
    if (!isBareUrlBoundary(src, start)) return null;
    const match = BARE_URL_RE.exec(src.slice(start));
    if (!match) return null;
    const candidate = trimBareUrl(match[0]);
    const safeHref = sanitizeUrl(candidate);
    if (!safeHref) return null;
    return { token: { type: 'autolink', href: safeHref, text: candidate }, nextPos: start + candidate.length };
  };

  const classifyDelimiter = (src, start, endRun, ch) => {
    const len = endRun - start;
    const before = start > 0 ? src[start - 1] : '';
    const after = endRun < src.length ? src[endRun] : '';
    const beforeWS = before === '' || /\s/.test(before);
    const afterWS = after === '' || /\s/.test(after);
    const beforePunct = before !== '' && PUNCT_RE.test(before);
    const afterPunct = after !== '' && PUNCT_RE.test(after);

    const leftFlanking = !afterWS && (!afterPunct || beforeWS || beforePunct);
    const rightFlanking = !beforeWS && (!beforePunct || afterWS || afterPunct);

    let canOpen = false;
    let canClose = false;
    if (ch === '*') {
      canOpen = leftFlanking;
      canClose = rightFlanking;
    } else if (ch === '_') {
      canOpen = leftFlanking && (!rightFlanking || beforePunct);
      canClose = rightFlanking && (!leftFlanking || afterPunct);
    } else if (ch === '~' && len === 2) {
      canOpen = leftFlanking;
      canClose = rightFlanking;
    }

    if (!canOpen && !canClose) return null;
    return { type: 'delim', ch, len, origLen: len, canOpen, canClose };
  };

  const tokenizeInline = (src, inLink) => {
    const tokens = [];
    let i = 0;

    while (i < src.length) {
      const ch = src[i];

      if (ch === '\n') {
        tokens.push({ type: 'br' });
        i += 1;
        continue;
      }

      if (ch === '\\' && i + 1 < src.length) {
        const next = src[i + 1];
        if (next === '\n') {
          tokens.push({ type: 'br' });
          i += 2;
          continue;
        }
        if (ESCAPABLE_RE.test(next)) {
          pushTextToken(tokens, next);
          i += 2;
          continue;
        }
      }

      if (ch === '`') {
        let endRun = i;
        while (endRun < src.length && src[endRun] === '`') endRun += 1;
        const tickCount = endRun - i;
        const closePos = findClosingBackticks(src, endRun, tickCount);
        if (closePos !== -1) {
          let code = src.slice(endRun, closePos).replace(/\n/g, ' ');
          if (code.length >= 2 && code[0] === ' ' && code[code.length - 1] === ' ' && /[^ ]/.test(code)) {
            code = code.slice(1, -1);
          }
          tokens.push({ type: 'code', value: code });
          i = closePos + tickCount;
          continue;
        }
        pushTextToken(tokens, src.slice(i, endRun));
        i = endRun;
        continue;
      }

      if (ch === '[' && !inLink) {
        const link = parseMarkdownLink(src, i);
        if (link) {
          const safeHref = sanitizeUrl(link.dest);
          if (safeHref) {
            tokens.push({ type: 'link', label: link.label, href: safeHref, title: link.title });
          } else {
            pushTextToken(tokens, link.raw);
          }
          i = link.end;
          continue;
        }
      }

      if (ch === '<' && !inLink) {
        const auto = tryAngleAutolink(src, i);
        if (auto) {
          tokens.push(auto.token);
          i = auto.nextPos;
          continue;
        }
      }

      if ((ch === 'h' || ch === 'H') && !inLink) {
        const bare = tryBareUrl(src, i);
        if (bare) {
          tokens.push(bare.token);
          i = bare.nextPos;
          continue;
        }
      }

      if (ch === '*' || ch === '_' || ch === '~') {
        let endRun = i;
        while (endRun < src.length && src[endRun] === ch) endRun += 1;
        const delim = classifyDelimiter(src, i, endRun, ch);
        if (delim) {
          tokens.push(delim);
        } else {
          pushTextToken(tokens, src.slice(i, endRun));
        }
        i = endRun;
        continue;
      }

      pushTextToken(tokens, ch);
      i += 1;
    }

    return tokens;
  };

  const canMatchDelimiter = (opener, closer) => {
    if (!opener || opener.type !== 'delim' || !opener.canOpen || opener.len === 0) return false;
    if (opener.ch !== closer.ch) return false;
    if (closer.ch === '~') {
      return opener.len === 2 && closer.len === 2;
    }
    if ((opener.canOpen && opener.canClose) || (closer.canOpen && closer.canClose)) {
      if (
        (opener.origLen + closer.origLen) % 3 === 0 &&
        (opener.origLen % 3 !== 0 || closer.origLen % 3 !== 0)
      ) {
        return false;
      }
    }
    return true;
  };

  const resolveDelimiters = (nodes) => {
    const openersBottom = Object.create(null);
    let closerIdx = 0;

    while (closerIdx < nodes.length) {
      const closer = nodes[closerIdx];
      if (!closer || closer.type !== 'delim' || !closer.canClose || closer.len === 0) {
        closerIdx += 1;
        continue;
      }

      const bottomKey = `${closer.ch}:${closer.origLen % 3}:${closer.canOpen ? 1 : 0}`;
      const minIdx = openersBottom[bottomKey] ?? -1;

      let openerIdx = -1;
      for (let j = closerIdx - 1; j > minIdx; j -= 1) {
        if (j + 1 < closerIdx && canMatchDelimiter(nodes[j], closer)) {
          openerIdx = j;
          break;
        }
      }

      if (openerIdx === -1) {
        openersBottom[bottomKey] = closerIdx - 1;
        closerIdx += 1;
        continue;
      }

      const opener = nodes[openerIdx];
      let use = 1;
      let tag = 'em';
      if (closer.ch === '~') {
        use = 2;
        tag = 'del';
      } else if (opener.len >= 2 && closer.len >= 2) {
        use = 2;
        tag = 'strong';
      }

      const inner = nodes.slice(openerIdx + 1, closerIdx).map((tok) =>
        tok.type === 'delim' ? { type: 'text', value: tok.ch.repeat(tok.len) } : tok,
      );

      opener.len -= use;
      closer.len -= use;

      const replacement = [];
      if (opener.len > 0) replacement.push(opener);
      replacement.push({ type: 'elem', tag, children: inner });
      if (closer.len > 0) replacement.push(closer);

      const removeCount = closerIdx - openerIdx + 1;
      const delta = removeCount - replacement.length;
      nodes.splice(openerIdx, removeCount, ...replacement);
      for (const k of Object.keys(openersBottom)) {
        const b = openersBottom[k];
        if (b >= closerIdx) {
          openersBottom[k] = b - delta;
        } else if (b >= openerIdx) {
          openersBottom[k] = openerIdx - 1;
        }
      }
      closerIdx = closer.len > 0 ? openerIdx + replacement.length - 1 : openerIdx + replacement.length;
    }

    return nodes;
  };

  const renderInlineTokens = (doc, parent, tokens, depth, inLink = false, opts = null) => {
    const taskTextFn = !inLink && opts && typeof opts.renderTaskText === 'function' ? opts.renderTaskText : null;
    const taskCodeFn = !inLink && opts && typeof opts.renderTaskCode === 'function' ? opts.renderTaskCode : null;
    for (const tok of tokens) {
      if (tok.type === 'text') {
        if (taskTextFn) {
          taskTextFn(doc, parent, tok.value);
        } else {
          appendText(doc, parent, tok.value);
        }
      } else if (tok.type === 'delim') {
        appendText(doc, parent, tok.ch.repeat(tok.len));
      } else if (tok.type === 'br') {
        parent.appendChild(doc.createElement('br'));
      } else if (tok.type === 'code') {
        if (taskCodeFn) {
          taskCodeFn(doc, parent, tok.value);
        } else {
          parent.appendChild(makeEl(doc, 'code', '', tok.value));
        }
      } else if (tok.type === 'autolink') {
        const a = doc.createElement('a');
        a.setAttribute('href', tok.href);
        a.setAttribute('target', '_blank');
        a.setAttribute('rel', 'noopener noreferrer');
        a.textContent = tok.text;
        parent.appendChild(a);
      } else if (tok.type === 'link') {
        const a = doc.createElement('a');
        a.setAttribute('href', tok.href);
        a.setAttribute('target', '_blank');
        a.setAttribute('rel', 'noopener noreferrer');
        if (tok.title) a.setAttribute('title', tok.title);
        renderInline(doc, a, tok.label, true, depth + 1, opts);
        parent.appendChild(a);
      } else if (tok.type === 'elem') {
        const node = doc.createElement(tok.tag);
        renderInlineTokens(doc, node, tok.children, depth + 1, inLink, opts);
        parent.appendChild(node);
      }
    }
  };

  const renderInline = (doc, parent, text, inLink = false, depth = 0, opts = null) => {
    if (!text) return;
    if (depth >= MAX_INLINE_DEPTH) {
      appendText(doc, parent, text);
      return;
    }
    const tokens = resolveDelimiters(tokenizeInline(text, inLink));
    renderInlineTokens(doc, parent, tokens, depth, inLink, opts);
  };

  const countIndent = (line) => {
    let cols = 0;
    for (let i = 0; i < line.length; i += 1) {
      if (line[i] === ' ') cols += 1;
      else if (line[i] === '\t') cols += 4 - (cols % 4);
      else break;
    }
    return cols;
  };

  const stripIndent = (line, colsToStrip) => {
    let cols = 0;
    let i = 0;
    while (i < line.length && cols < colsToStrip) {
      if (line[i] === ' ') {
        cols += 1;
        i += 1;
      } else if (line[i] === '\t') {
        const step = 4 - (cols % 4);
        cols += step;
        i += 1;
        if (cols > colsToStrip) {
          return ' '.repeat(cols - colsToStrip) + line.slice(i);
        }
      } else {
        break;
      }
    }
    return line.slice(i);
  };

  const matchFenceOpen = (line) => {
    const m = FENCE_OPEN_RE.exec(line);
    if (!m) return null;
    const fence = m[1];
    const info = m[2].trim();
    if (fence[0] === '`' && info.includes('`')) return null;
    const rawLang = info.split(/\s+/)[0] || '';
    const lang = LANG_TOKEN_RE.test(rawLang) ? rawLang : '';
    return { ch: fence[0], len: fence.length, lang };
  };

  const isFenceClose = (line, ch, minLen) => {
    const trimmed = line.replace(/^[ ]{0,3}/, '').replace(/[ \t]*$/, '');
    if (trimmed.length < minLen) return false;
    for (let i = 0; i < trimmed.length; i += 1) {
      if (trimmed[i] !== ch) return false;
    }
    return true;
  };

  const matchHeading = (line) => {
    const m = HEADING_RE.exec(line);
    if (!m) return null;
    let content = (m[2] || '').trim();
    content = content.replace(/[ \t]+#+$/, '').trim();
    return { level: m[1].length, text: content };
  };

  const isHorizontalRule = (line) => HR_RE.test(line);

  const matchListMarker = (line) => {
    if (isHorizontalRule(line)) return null;
    let m = UL_ITEM_RE.exec(line);
    if (m) {
      const indent = countIndent(m[1]);
      return {
        type: 'ul',
        indent,
        contentIndent: indent + m[2].length + 1,
        start: 1,
        text: m[3],
      };
    }
    m = OL_ITEM_RE.exec(line);
    if (m) {
      const indent = countIndent(m[1]);
      const parsedStart = parseInt(m[2], 10);
      return {
        type: 'ol',
        indent,
        contentIndent: indent + m[2].length + m[3].length + 1,
        start: Number.isNaN(parsedStart) ? 1 : parsedStart,
        text: m[4],
      };
    }
    return null;
  };

  const splitTableRow = (line) => {
    let s = line.trim();
    if (s.startsWith('|')) s = s.slice(1);
    if (s.endsWith('|') && !isEscapedAt(s, s.length - 1)) s = s.slice(0, -1);

    const cells = [];
    let cur = '';
    let i = 0;
    while (i < s.length) {
      const ch = s[i];
      if (ch === '\\' && i + 1 < s.length) {
        if (s[i + 1] === '\\') {
          cur += '\\\\';
          i += 2;
          continue;
        }
        if (s[i + 1] === '|') {
          cur += '|';
          i += 2;
          continue;
        }
      }
      if (ch === '`') {
        let endRun = i;
        while (endRun < s.length && s[endRun] === '`') endRun += 1;
        const closePos = findClosingBackticks(s, endRun, endRun - i);
        if (closePos !== -1) {
          const endSpan = closePos + (endRun - i);
          cur += s.slice(i, endSpan);
          i = endSpan;
          continue;
        }
        cur += s.slice(i, endRun);
        i = endRun;
        continue;
      }
      if (ch === '|') {
        cells.push(cur.trim());
        cur = '';
        i += 1;
        continue;
      }
      cur += ch;
      i += 1;
    }
    cells.push(cur.trim());
    return cells;
  };

  const parseTableStart = (lines, idx) => {
    if (idx + 1 >= lines.length) return null;
    const headLine = lines[idx];
    const sepLine = lines[idx + 1];
    if (!headLine.includes('|') || !sepLine.includes('|')) return null;

    const headers = splitTableRow(headLine);
    const sepCells = splitTableRow(sepLine);
    if (headers.length === 0 || headers.length !== sepCells.length) return null;
    if (headers.length === 1 && !(headLine.trim().startsWith('|') && headLine.trim().endsWith('|'))) {
      return null;
    }

    const aligns = [];
    for (const rawCell of sepCells) {
      const cell = rawCell.trim();
      if (!TABLE_SEP_CELL_RE.test(cell)) return null;
      const left = cell.startsWith(':');
      const right = cell.endsWith(':');
      if (left && right) aligns.push('center');
      else if (right) aligns.push('right');
      else if (left) aligns.push('left');
      else aligns.push('');
    }
    return { headers, aligns };
  };

  const startsNewBlock = (lines, idx) => {
    const line = lines[idx];
    if (!line || !line.trim()) return true;
    if (matchFenceOpen(line)) return true;
    if (matchHeading(line)) return true;
    if (isHorizontalRule(line)) return true;
    if (BLOCKQUOTE_RE.test(line)) return true;
    if (matchListMarker(line)) return true;
    if (parseTableStart(lines, idx)) return true;
    return false;
  };

  const renderFenceBlock = (doc, parent, lines, startIdx, fence) => {
    const codeLines = [];
    let closed = false;
    let i = startIdx + 1;
    while (i < lines.length) {
      if (isFenceClose(lines[i], fence.ch, fence.len)) {
        closed = true;
        i += 1;
        break;
      }
      codeLines.push(lines[i]);
      i += 1;
    }
    const cls = closed ? 'md-code-block' : 'md-code-block md-code-streaming';
    const box = makeEl(doc, 'div', cls);
    if (fence.lang) {
      box.appendChild(makeEl(doc, 'div', 'md-code-lang', fence.lang));
    }
    const pre = makeEl(doc, 'pre', 'md-pre');
    pre.appendChild(makeEl(doc, 'code', '', codeLines.join('\n')));
    box.appendChild(pre);
    parent.appendChild(box);
    return i;
  };

  const renderTableBlock = (doc, parent, lines, startIdx, tableSpec, opts) => {
    let i = startIdx + 2;
    const bodyRows = [];
    while (i < lines.length) {
      const rowLine = lines[i];
      if (!rowLine.trim() || !rowLine.includes('|')) break;
      if (
        matchFenceOpen(rowLine) ||
        matchHeading(rowLine) ||
        isHorizontalRule(rowLine) ||
        BLOCKQUOTE_RE.test(rowLine) ||
        matchListMarker(rowLine)
      ) {
        break;
      }
      bodyRows.push(splitTableRow(rowLine));
      i += 1;
    }

    const wrap = makeEl(doc, 'div', 'md-table-wrap');
    const table = makeEl(doc, 'table', 'md-table');
    const thead = doc.createElement('thead');
    const headRow = doc.createElement('tr');
    for (let c = 0; c < tableSpec.headers.length; c += 1) {
      const alignCls = tableSpec.aligns[c] ? `md-align-${tableSpec.aligns[c]}` : '';
      const th = makeEl(doc, 'th', alignCls);
      renderInline(doc, th, tableSpec.headers[c], false, 0, opts);
      headRow.appendChild(th);
    }
    thead.appendChild(headRow);
    table.appendChild(thead);

    if (bodyRows.length > 0) {
      const tbody = doc.createElement('tbody');
      for (const cells of bodyRows) {
        const tr = doc.createElement('tr');
        for (let c = 0; c < tableSpec.headers.length; c += 1) {
          const alignCls = tableSpec.aligns[c] ? `md-align-${tableSpec.aligns[c]}` : '';
          const td = makeEl(doc, 'td', alignCls);
          renderInline(doc, td, cells[c] || '', false, 0, opts);
          tr.appendChild(td);
        }
        tbody.appendChild(tr);
      }
      table.appendChild(tbody);
    }
    wrap.appendChild(table);
    parent.appendChild(wrap);
    return i;
  };

  const itemLinesHaveSubBlocks = (itemLines) =>
    itemLines.some((ln, idx) => {
      if (!ln.trim()) return true;
      if (idx === 0) {
        return Boolean(
          matchFenceOpen(ln) ||
            matchHeading(ln) ||
            isHorizontalRule(ln) ||
            BLOCKQUOTE_RE.test(ln) ||
            matchListMarker(ln) ||
            parseTableStart(itemLines, idx),
        );
      }
      return startsNewBlock(itemLines, idx);
    });

  const renderListBlock = (doc, parent, lines, startIdx, listFirst, depth, opts) => {
    const listType = listFirst.type;
    const baseIndent = listFirst.indent;
    const listEl = makeEl(doc, listType, listType === 'ol' ? 'md-ol' : 'md-ul');
    if (listType === 'ol' && listFirst.start !== 1) {
      listEl.setAttribute('start', String(listFirst.start));
    }

    const items = [];
    let curItem = null;
    let itemFence = null;
    let i = startIdx;

    while (i < lines.length) {
      const curLine = lines[i];

      if (itemFence) {
        const stripped = curItem.childIndent > 0 ? stripIndent(curLine, curItem.childIndent) : curLine;
        curItem.lines.push(stripped);
        if (isFenceClose(stripped, itemFence.ch, itemFence.len)) {
          itemFence = null;
        }
        i += 1;
        continue;
      }

      if (!curLine.trim()) {
        let look = i;
        while (look < lines.length && !lines[look].trim()) look += 1;
        if (look >= lines.length) break;
        const nextLine = lines[look];
        const nextMarker = matchListMarker(nextLine);
        if (
          (nextMarker && nextMarker.indent === baseIndent && nextMarker.type === listType) ||
          countIndent(nextLine) > baseIndent
        ) {
          curItem.lines.push('');
          i = look;
          continue;
        }
        break;
      }

      const marker = matchListMarker(curLine);
      if (marker && marker.indent === baseIndent && marker.type === listType) {
        curItem = { contentIndent: marker.contentIndent, childIndent: 0, lines: [marker.text] };
        items.push(curItem);
        i += 1;
        continue;
      }

      const lineIndent = countIndent(curLine);
      if (curItem && lineIndent > baseIndent) {
        if (curItem.childIndent === 0) {
          curItem.childIndent = Math.min(lineIndent, curItem.contentIndent);
        }
        const stripped = stripIndent(curLine, curItem.childIndent);
        curItem.lines.push(stripped);
        const opened = matchFenceOpen(stripped);
        if (opened) itemFence = opened;
        i += 1;
        continue;
      }

      if ((marker && (marker.indent < baseIndent || marker.type !== listType)) || startsNewBlock(lines, i)) {
        break;
      }

      if (!curItem) break;
      curItem.lines.push(curLine.trim());
      i += 1;
    }

    for (const item of items) {
      const li = doc.createElement('li');
      while (item.lines.length > 0 && !item.lines[item.lines.length - 1].trim()) {
        item.lines.pop();
      }
      if (itemLinesHaveSubBlocks(item.lines)) {
        renderBlocks(doc, li, item.lines, depth + 1, opts);
      } else {
        renderInline(doc, li, item.lines.join('\n'), false, 0, opts);
      }
      listEl.appendChild(li);
    }

    parent.appendChild(listEl);
    return i;
  };

  const renderBlocks = (doc, parent, lines, depth, opts) => {
    if (depth >= MAX_BLOCK_DEPTH) {
      const joined = lines.join('\n').trim();
      if (joined) {
        const p = makeEl(doc, 'p', 'md-p');
        renderInline(doc, p, joined, false, 0, opts);
        parent.appendChild(p);
      }
      return;
    }

    let i = 0;
    while (i < lines.length) {
      const line = lines[i];
      if (!line.trim()) {
        i += 1;
        continue;
      }

      const fence = matchFenceOpen(line);
      if (fence) {
        i = renderFenceBlock(doc, parent, lines, i, fence);
        continue;
      }

      const heading = matchHeading(line);
      if (heading) {
        const h = makeEl(doc, `h${heading.level}`, `md-h md-h${heading.level}`);
        renderInline(doc, h, heading.text, false, 0, opts);
        parent.appendChild(h);
        i += 1;
        continue;
      }

      if (isHorizontalRule(line)) {
        parent.appendChild(makeEl(doc, 'hr', 'md-hr'));
        i += 1;
        continue;
      }

      if (BLOCKQUOTE_RE.test(line)) {
        const quoteLines = [];
        while (i < lines.length) {
          const qm = BLOCKQUOTE_RE.exec(lines[i]);
          if (!qm) break;
          quoteLines.push(qm[1]);
          i += 1;
        }
        const bq = makeEl(doc, 'blockquote', 'md-quote');
        renderBlocks(doc, bq, quoteLines, depth + 1, opts);
        parent.appendChild(bq);
        continue;
      }

      const tableSpec = parseTableStart(lines, i);
      if (tableSpec) {
        i = renderTableBlock(doc, parent, lines, i, tableSpec, opts);
        continue;
      }

      const listFirst = matchListMarker(line);
      if (listFirst) {
        i = renderListBlock(doc, parent, lines, i, listFirst, depth, opts);
        continue;
      }

      const paraLines = [];
      while (i < lines.length) {
        if (i > 0 && paraLines.length > 0 && startsNewBlock(lines, i)) break;
        if (!lines[i].trim()) break;
        paraLines.push(lines[i]);
        i += 1;
      }
      if (paraLines.length > 0) {
        const joined = paraLines
          .map((ln, idx) => (idx < paraLines.length - 1 ? ln.replace(/[ \t]+$/, '') : ln))
          .join('\n');
        const p = makeEl(doc, 'p', 'md-p');
        renderInline(doc, p, joined, false, 0, opts);
        parent.appendChild(p);
      }
    }
  };

  const renderMarkdown = (doc, container, text, opts = null) => {
    if (!doc || !container) return container;
    const normalized = String(text ?? '').replace(/\r\n?/g, '\n');
    if (!normalized) return container;
    renderBlocks(doc, container, normalized.split('\n'), 0, opts);
    return container;
  };

  const target = typeof window === 'undefined' ? root : window;
  target.qmDeskMarkdown = Object.freeze({
    renderMarkdown,
    sanitizeUrl,
  });
})(typeof globalThis === 'undefined' ? this : globalThis);
