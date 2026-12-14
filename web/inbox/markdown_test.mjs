import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const markdownSource = fs.readFileSync(path.join(__dirname, 'markdown.js'), 'utf8');

class MockTextNode {
  constructor(text) {
    this.nodeType = 3;
    this.textContent = String(text);
    this.children = [];
  }
}

class MockElement {
  constructor(tag) {
    this.nodeType = 1;
    this.tagName = String(tag).toUpperCase();
    this.attrs = Object.create(null);
    this.children = [];
    this.className = '';
    this._text = '';
  }

  get textContent() {
    if (this.children.length === 0) return this._text;
    return this._text + this.children.map((c) => c.textContent).join('');
  }

  set textContent(val) {
    this.children = [];
    this._text = String(val ?? '');
  }

  get firstChild() {
    return this.children[0] || null;
  }

  appendChild(child) {
    this.children.push(child);
    return child;
  }

  removeChild(child) {
    const idx = this.children.indexOf(child);
    if (idx >= 0) this.children.splice(idx, 1);
    return child;
  }

  setAttribute(name, value) {
    this.attrs[String(name)] = String(value);
  }

  getAttribute(name) {
    return Object.prototype.hasOwnProperty.call(this.attrs, name) ? this.attrs[name] : null;
  }
}

const makeDoc = () => ({
  createElement: (tag) => new MockElement(tag),
  createTextNode: (text) => new MockTextNode(text),
});

const loadMarkdownModule = () => {
  const win = {};
  const ctx = vm.createContext({
    window: win,
    URL,
    Object,
    Array,
    String,
    Number,
    Boolean,
    RegExp,
    Math,
    parseInt,
  });
  vm.runInContext(markdownSource, ctx);
  assert.ok(win.qmDeskMarkdown, 'markdown.js must export window.qmDeskMarkdown');
  return win.qmDeskMarkdown;
};

const { renderMarkdown, sanitizeUrl } = loadMarkdownModule();

const render = (src) => {
  const doc = makeDoc();
  const root = doc.createElement('div');
  renderMarkdown(doc, root, src);
  return root;
};

const walkElements = (node, out = []) => {
  if (node.nodeType === 1) {
    out.push(node);
    for (const child of node.children) walkElements(child, out);
  }
  return out;
};

const findAll = (root, tagName) =>
  walkElements(root).filter((el) => el.tagName === tagName.toUpperCase());

const assertZeroUnsafeDom = (root) => {
  const forbiddenTags = new Set(['SCRIPT', 'IMG', 'SVG', 'IFRAME', 'STYLE', 'OBJECT', 'EMBED', 'LINK', 'META']);
  for (const el of walkElements(root)) {
    assert.equal(forbiddenTags.has(el.tagName), false, `unexpected forbidden element <${el.tagName}>`);
    for (const [k, v] of Object.entries(el.attrs)) {
      const low = k.toLowerCase();
      assert.equal(low.startsWith('on'), false, `unexpected event handler attribute ${k}`);
      assert.notEqual(low, 'style', `unexpected inline style attribute: ${v}`);
      if (low === 'href') {
        assert.match(v, /^https?:\/\//i, `href must strictly be http/https: ${v}`);
      }
    }
  }
};

test('headings # through ###### and non-headings', () => {
  const root = render([
    '# Heading One',
    '## Heading **Two** `code` ##',
    '### C#',
    '#### Four',
    '##### Five',
    '###### Six',
    '####### Seven stays paragraph',
    '#NoSpace stays paragraph',
  ].join('\n'));

  assertZeroUnsafeDom(root);
  assert.equal(findAll(root, 'h1')[0].textContent, 'Heading One');
  const h2 = findAll(root, 'h2')[0];
  assert.equal(h2.textContent, 'Heading Two code');
  assert.equal(findAll(h2, 'strong')[0].textContent, 'Two');
  assert.equal(findAll(h2, 'code')[0].textContent, 'code');
  assert.equal(findAll(root, 'h3')[0].textContent, 'C#');
  assert.equal(findAll(root, 'h4')[0].textContent, 'Four');
  assert.equal(findAll(root, 'h5')[0].textContent, 'Five');
  assert.equal(findAll(root, 'h6')[0].textContent, 'Six');
  const ps = findAll(root, 'p');
  assert.equal(ps.length, 1);
  assert.ok(ps[0].textContent.includes('####### Seven stays paragraph'));
  assert.ok(ps[0].textContent.includes('#NoSpace stays paragraph'));
});

test('bold, italic, combined emphasis, inline code, escapes, and snake_case preservation', () => {
  const root = render([
    'Here is **bold**, __also bold__, *italic*, _also italic_, ***bold italic***, and ~~strike~~.',
    'Nested: **bold with *italic* and `code` inside** plus *italic with **bold** inside*.',
    'Identifiers: foo_bar_baz, my_first_var and my_second_var, foo__bar__baz, MAX_RETRY_COUNT, 2 * 3 * 4.',
    'Code spans: `**not bold** _not italic_` and ``code with `tick` inside``.',
    'Escapes: \\*literal\\* and \\_kept\\_ and streaming **unclosed bold',
  ].join('\n\n'));

  assertZeroUnsafeDom(root);
  const strongs = findAll(root, 'strong').map((n) => n.textContent);
  const ems = findAll(root, 'em').map((n) => n.textContent);
  const dels = findAll(root, 'del').map((n) => n.textContent);
  const codes = findAll(root, 'code').map((n) => n.textContent);

  assert.ok(strongs.includes('bold'));
  assert.ok(strongs.includes('also bold'));
  assert.ok(strongs.includes('bold italic'));
  assert.ok(strongs.includes('bold with italic and code inside'));
  assert.ok(ems.includes('italic'));
  assert.ok(ems.includes('also italic'));
  assert.ok(ems.includes('bold italic'));
  assert.ok(ems.includes('italic with bold inside'));
  assert.deepEqual(dels, ['strike']);
  assert.ok(codes.includes('code'));
  assert.ok(codes.includes('**not bold** _not italic_'));
  assert.ok(codes.includes('code with `tick` inside'));

  const snakePara = findAll(root, 'p')[2];
  assert.equal(findAll(snakePara, 'em').length, 0, 'snake_case must never trigger italics');
  assert.equal(findAll(snakePara, 'strong').length, 0, 'snake_case must never trigger bold');
  assert.equal(
    snakePara.textContent,
    'Identifiers: foo_bar_baz, my_first_var and my_second_var, foo__bar__baz, MAX_RETRY_COUNT, 2 * 3 * 4.',
  );

  const escapePara = findAll(root, 'p')[4];
  assert.equal(findAll(escapePara, 'em').length, 0);
  assert.equal(findAll(escapePara, 'strong').length, 0);
  assert.equal(escapePara.textContent, 'Escapes: *literal* and _kept_ and streaming **unclosed bold');
});

test('fenced code blocks: closed, tilde, nested fences, inline triple backticks, and streaming-unclosed', () => {
  const closedRoot = render([
    '```go',
    'fmt.Println("<script>alert(1)</script>")',
    '```',
    '',
    '~~~',
    'a < b && c > d',
    '~~~',
    '',
    '````markdown',
    '```js',
    'const x = 1;',
    '```',
    '````',
    '',
    'Use ```inline code``` on one line.',
  ].join('\n'));

  assertZeroUnsafeDom(closedRoot);
  const pres = findAll(closedRoot, 'pre');
  assert.equal(pres.length, 3);
  assert.equal(findAll(closedRoot, 'div').filter((d) => d.className === 'md-code-lang').map((d) => d.textContent).join(','), 'go,markdown');
  assert.equal(findAll(pres[0], 'code')[0].textContent, 'fmt.Println("<script>alert(1)</script>")');
  assert.equal(findAll(pres[1], 'code')[0].textContent, 'a < b && c > d');
  assert.equal(findAll(pres[2], 'code')[0].textContent, '```js\nconst x = 1;\n```');
  const p = findAll(closedRoot, 'p')[0];
  assert.equal(findAll(p, 'code')[0].textContent, 'inline code');

  const streamingRoot = render('Working on patch:\n```js\nconst a = 1;\n<script>alert(1)</script>');
  assertZeroUnsafeDom(streamingRoot);
  const streamPres = findAll(streamingRoot, 'pre');
  assert.equal(streamPres.length, 1);
  assert.equal(findAll(streamPres[0], 'code')[0].textContent, 'const a = 1;\n<script>alert(1)</script>');
  assert.ok(findAll(streamingRoot, 'div').some((d) => d.className.includes('md-code-streaming')));

  const headerOnlyStream = render('```python');
  assertZeroUnsafeDom(headerOnlyStream);
  assert.equal(findAll(headerOnlyStream, 'pre').length, 1);
  assert.equal(findAll(headerOnlyStream, 'code')[0].textContent, '');
});

test('unordered and ordered lists including nested items and fenced code in items', () => {
  const root = render([
    '- Top one',
    '  - Child A',
    '    1. Grandchild 1',
    '    2. Grandchild 2',
    '  - Child B',
    '- Top two with code:',
    '  ```bash',
    '  echo hi',
    '  - not a sibling item',
    '  ```',
    '',
    '3. Ordered start three',
    '4. Ordered four',
    '',
    '2026.12.14 is not a list.',
  ].join('\n'));

  assertZeroUnsafeDom(root);
  const uls = findAll(root, 'ul');
  const ols = findAll(root, 'ol');
  assert.equal(uls.length, 2, 'outer ul + nested ul');
  assert.equal(ols.length, 2, 'nested ol + second top-level ol');
  assert.equal(ols[1].getAttribute('start'), '3');
  assert.equal(uls[0].children.length, 2, 'code block line starting with dash must not split outer list');
  const nestedCode = findAll(uls[0].children[1], 'code')[0];
  assert.equal(nestedCode.textContent, 'echo hi\n- not a sibling item');
  assert.ok(findAll(root, 'p').some((p) => p.textContent === '2026.12.14 is not a list.'));
});

test('blockquotes and horizontal rules', () => {
  const root = render([
    '> First quote line',
    '>',
    '> > Nested **quote**',
    '> > - Quoted item',
    '',
    '---',
    '',
    '***',
    '',
    '___',
    '',
    '- - -',
  ].join('\n'));

  assertZeroUnsafeDom(root);
  const quotes = findAll(root, 'blockquote');
  assert.equal(quotes.length, 2);
  assert.equal(findAll(quotes[1], 'strong')[0].textContent, 'quote');
  assert.equal(findAll(quotes[1], 'li')[0].textContent, 'Quoted item');
  assert.equal(findAll(root, 'hr').length, 4);
});

test('basic GFM tables with alignment, inline code pipes, escaped pipes, and non-table pipe text', () => {
  const root = render([
    '| Service | Status | Count |',
    '| :--- | :---: | ---: |',
    '| `a | b` | **ok** | 42 |',
    '| x \\| y | [docs](https://example.com/docs) | 7 |',
    '',
    'plain | pipes | without separator',
  ].join('\n'));

  assertZeroUnsafeDom(root);
  const wraps = findAll(root, 'div').filter((d) => d.className === 'md-table-wrap');
  assert.equal(wraps.length, 1);
  const ths = findAll(root, 'th');
  assert.deepEqual(ths.map((th) => th.textContent), ['Service', 'Status', 'Count']);
  assert.deepEqual(ths.map((th) => th.className), ['md-align-left', 'md-align-center', 'md-align-right']);

  const tds = findAll(root, 'td');
  assert.equal(tds.length, 6);
  assert.equal(findAll(tds[0], 'code')[0].textContent, 'a | b');
  assert.equal(findAll(tds[1], 'strong')[0].textContent, 'ok');
  assert.equal(tds[2].textContent, '42');
  assert.equal(tds[3].textContent, 'x | y');
  const tableLink = findAll(tds[4], 'a')[0];
  assert.equal(tableLink.getAttribute('href'), 'https://example.com/docs');
  assert.equal(tableLink.getAttribute('target'), '_blank');
  assert.equal(tableLink.getAttribute('rel'), 'noopener noreferrer');

  assert.ok(findAll(root, 'p').some((p) => p.textContent === 'plain | pipes | without separator'));
});

test('safe links, balanced parens, bare URLs with trailing punctuation stripping, and link formatting', () => {
  const root = render([
    'See [Docs](https://example.com/docs "Reference") and [Go](https://en.wikipedia.org/wiki/Go_(programming_language)).',
    'Formatted: [**Bold** `code`](https://example.com/a_b) and **[Wrapped](http://example.com:8080/x?y=1#z)**.',
    'Bare: visit https://example.com/foo_bar_baz., (https://en.wikipedia.org/wiki/Foo_(bar).), and <https://example.com/angle>.',
    'Not links: `https://example.com/in-code` and arr[i](val).',
  ].join('\n\n'));

  assertZeroUnsafeDom(root);
  const links = findAll(root, 'a');
  assert.equal(links.length, 7);
  for (const a of links) {
    assert.equal(a.getAttribute('target'), '_blank');
    assert.equal(a.getAttribute('rel'), 'noopener noreferrer');
  }
  assert.equal(links[0].getAttribute('href'), 'https://example.com/docs');
  assert.equal(links[0].getAttribute('title'), 'Reference');
  assert.equal(links[1].getAttribute('href'), 'https://en.wikipedia.org/wiki/Go_(programming_language)');
  assert.equal(findAll(links[2], 'strong')[0].textContent, 'Bold');
  assert.equal(findAll(links[2], 'code')[0].textContent, 'code');
  assert.equal(links[3].getAttribute('href'), 'http://example.com:8080/x?y=1#z');
  assert.equal(links[4].getAttribute('href'), 'https://example.com/foo_bar_baz');
  assert.equal(links[4].textContent, 'https://example.com/foo_bar_baz');
  assert.equal(links[5].getAttribute('href'), 'https://en.wikipedia.org/wiki/Foo_(bar)');
  assert.equal(links[5].textContent, 'https://en.wikipedia.org/wiki/Foo_(bar)');
  assert.equal(links[6].getAttribute('href'), 'https://example.com/angle');

  const barePara = findAll(root, 'p')[2];
  assert.equal(findAll(barePara, 'em').length, 0, 'underscores inside bare URLs must not italicize');
  assert.ok(barePara.textContent.includes('https://example.com/foo_bar_baz., (https://en.wikipedia.org/wiki/Foo_(bar).),'));

  const notLinkPara = findAll(root, 'p')[3];
  assert.equal(findAll(notLinkPara, 'a').length, 0);
  assert.equal(findAll(notLinkPara, 'code')[0].textContent, 'https://example.com/in-code');
  assert.ok(notLinkPara.textContent.includes('arr[i](val).'));
});

test('strict XSS and unsafe URL scheme rejection renders strictly as plain text', () => {
  const unsafeUrls = [
    'javascript:alert(1)',
    'JAVASCRIPT:alert(1)',
    'java\tscript:alert(1)',
    'java\nscript:alert(1)',
    '  javascript:alert(1)',
    'data:text/html,<script>alert(1)</script>',
    'data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==',
    'vbscript:msgbox(1)',
    'file:///etc/passwd',
    '//evil.example/hijack',
    'http:evil.example',
    'https://',
    'https:///no-host',
    'https://\\evil.example',
    '/relative/path',
  ];
  for (const bad of unsafeUrls) {
    assert.equal(sanitizeUrl(bad), null, `sanitizeUrl must reject ${JSON.stringify(bad)}`);
  }

  const payload = [
    '# <script>alert("h1")</script>',
    '',
    'Inline <script>alert(1)</script><img src=x onerror=alert(2)><svg onload=alert(3)><iframe src="https://evil.example"></iframe>',
    '',
    'Bad links: [js](javascript:alert(1)) [JS](JAVASCRIPT:alert(2)) [data](data:text/html,<script>alert(3)</script>) [vbs](vbscript:msgbox(1)) [file](file:///etc/passwd) [proto](//evil.example/x) [rel](/inbox) <javascript:alert(4)> javascript:https://example.com',
    '',
    '> <img src=x onerror=alert("quote")>',
    '',
    '- <svg onload=alert("list")>',
    '',
    '| <script>alert("th")</script> | [x](javascript:alert("td")) |',
    '| --- | --- |',
    '| <img src=x onerror=alert("cell")> | <a href="javascript:alert(5)">raw</a> |',
  ].join('\n');

  const root = render(payload);
  assertZeroUnsafeDom(root);
  assert.equal(findAll(root, 'a').length, 0, 'zero <a> links may be created for unsafe/rejected URLs');
  assert.ok(root.textContent.includes('<script>alert(1)</script>'));
  assert.ok(root.textContent.includes('<img src=x onerror=alert(2)>'));
  assert.ok(root.textContent.includes('[js](javascript:alert(1))'));
  assert.ok(root.textContent.includes('[proto](//evil.example/x)'));
  assert.ok(root.textContent.includes('javascript:https://example.com'));
});

test('bare URLs wrapped in emphasis and strikethrough preserve formatting and clean hrefs', () => {
  const root = render([
    '**Deploy URL: https://example.com/app**',
    '**(https://example.com/docs)**',
    '**See https://example.com**',
    '*see https://example.com/docs*',
    '**https://example.com/app**',
    '_see https://example.com/foo_bar_baz_',
    '~~https://example.com/old~~',
    '**See https://example.com/docs.**',
    'Rejected: foo_https://example.com javascript:https://example.com javascript:**https://example.com**',
  ].join('\n\n'));

  assertZeroUnsafeDom(root);
  const ps = findAll(root, 'p');
  assert.equal(ps.length, 9);

  const checkSingleLink = (p, wrapTag, wantHref, wantText) => {
    const wrapped = findAll(p, wrapTag);
    assert.equal(wrapped.length, 1, `expected <${wrapTag}> in ${p.textContent}`);
    const links = findAll(wrapped[0], 'a');
    assert.equal(links.length, 1, `expected single <a> inside <${wrapTag}>`);
    assert.equal(links[0].getAttribute('href'), wantHref);
    assert.equal(links[0].textContent, wantText);
    assert.equal(links[0].getAttribute('target'), '_blank');
    assert.equal(links[0].getAttribute('rel'), 'noopener noreferrer');
  };

  checkSingleLink(ps[0], 'strong', 'https://example.com/app', 'https://example.com/app');
  checkSingleLink(ps[1], 'strong', 'https://example.com/docs', 'https://example.com/docs');
  assert.equal(ps[1].textContent, '(https://example.com/docs)');
  checkSingleLink(ps[2], 'strong', 'https://example.com/', 'https://example.com');
  checkSingleLink(ps[3], 'em', 'https://example.com/docs', 'https://example.com/docs');
  checkSingleLink(ps[4], 'strong', 'https://example.com/app', 'https://example.com/app');
  checkSingleLink(ps[5], 'em', 'https://example.com/foo_bar_baz', 'https://example.com/foo_bar_baz');
  checkSingleLink(ps[6], 'del', 'https://example.com/old', 'https://example.com/old');
  checkSingleLink(ps[7], 'strong', 'https://example.com/docs', 'https://example.com/docs');
  assert.equal(ps[7].textContent, 'See https://example.com/docs.');

  assert.equal(findAll(ps[8], 'a').length, 0, 'non-boundary and javascript: prefixes must not linkify');
});

test('delimiter resolution keeps working after earlier spans with unmatched delimiters shrink token list', () => {
  const root = render([
    '**Check `a` `b` foo_** _note_',
    '_a `x` `y` b* c_ *hello*',
    '**a `x` `y` b~~ c** ~~strike~~',
    'foo_ **a `x` `y` b** _after_',
  ].join('\n\n'));

  assertZeroUnsafeDom(root);
  const ps = findAll(root, 'p');

  assert.equal(findAll(ps[0], 'strong').length, 1);
  assert.deepEqual(findAll(ps[0], 'em').map((n) => n.textContent), ['note']);

  assert.deepEqual(findAll(ps[1], 'em').map((n) => n.textContent), ['a x y b* c', 'hello']);

  assert.equal(findAll(ps[2], 'strong').length, 1);
  assert.deepEqual(findAll(ps[2], 'del').map((n) => n.textContent), ['strike']);

  assert.equal(findAll(ps[3], 'strong').length, 1);
  assert.deepEqual(findAll(ps[3], 'em').map((n) => n.textContent), ['after']);
});

test('table escaped backslash before pipe and ordered list start 0 are handled accurately', () => {
  const root = render([
    '| Col A | Col B |',
    '| --- | --- |',
    '| a \\\\| b |',
    '| a \\| b | c |',
    '| a \\\\\\| b | d |',
    '',
    '0. Zero item',
    '1. One item',
  ].join('\n'));

  assertZeroUnsafeDom(root);
  const rows = findAll(root, 'tbody')[0].children;
  assert.equal(rows.length, 3);
  assert.deepEqual(rows[0].children.map((td) => td.textContent), ['a \\', 'b']);
  assert.deepEqual(rows[1].children.map((td) => td.textContent), ['a | b', 'c']);
  assert.deepEqual(rows[2].children.map((td) => td.textContent), ['a \\| b', 'd']);

  const ol = findAll(root, 'ol')[0];
  assert.equal(ol.getAttribute('start'), '0', 'ordered list starting at 0 must preserve start="0"');
  assert.deepEqual(findAll(ol, 'li').map((li) => li.textContent), ['Zero item', 'One item']);
});

test('GFM table alignment CSS selectors outrank default .md-table cell text-align', () => {
  const css = fs.readFileSync(path.join(__dirname, 'inbox.css'), 'utf8');
  assert.ok(css.includes('.md-table .md-align-left{text-align:left}'));
  assert.ok(css.includes('.md-table .md-align-center{text-align:center}'));
  assert.ok(css.includes('.md-table .md-align-right{text-align:right}'));
});

test('deep nesting and pathological delimiter inputs remain bounded and fast', () => {
  const start = Date.now();
  const deepQuote = render(`${'> '.repeat(40)}deep text`);
  assertZeroUnsafeDom(deepQuote);
  assert.ok(deepQuote.textContent.includes('deep text'));

  const adversarial = [
    '*'.repeat(4000),
    ' a*'.repeat(1500),
    '('.repeat(1500),
    '['.repeat(1500),
  ].join('\n\n');
  const advRoot = render(adversarial);
  assertZeroUnsafeDom(advRoot);
  assert.ok(Date.now() - start < 2000, 'adversarial Markdown parsing must stay fast');
});
