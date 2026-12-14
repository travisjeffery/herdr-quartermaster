import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const keybindsSource = fs.readFileSync(path.join(__dirname, 'keybinds.js'), 'utf8');

const loadKeybindsModule = () => {
  const win = {};
  const ctx = vm.createContext({
    window: win,
    Object,
    Array,
    String,
    Number,
    Boolean,
    RegExp,
    Math,
    Set,
    parseInt,
  });
  vm.runInContext(keybindsSource, ctx);
  assert.ok(win.qmDeskKeybinds, 'keybinds.js must export window.qmDeskKeybinds');
  return win.qmDeskKeybinds;
};

const kb = loadKeybindsModule();

const makeHarness = (opts = {}) => {
  let buf = {
    value: opts.value ?? '',
    selectionStart: opts.pos ?? (opts.value ?? '').length,
    selectionEnd: opts.end ?? opts.pos ?? (opts.value ?? '').length,
  };
  const engine = kb.createKeybindEngine({
    mode: opts.mode,
    vimMode: opts.vimMode ?? 'insert',
    initialValue: buf.value,
  });

  const press = (ev) => {
    const res = engine.handleKeyDown(buf, typeof ev === 'string' ? { key: ev } : ev);
    if (res.handled && typeof res.value === 'string') {
      buf = {
        value: res.value,
        selectionStart: res.selectionStart,
        selectionEnd: res.selectionEnd,
      };
    }
    return res;
  };

  const typeInsert = (text) => {
    const prev = { ...buf };
    const nextValue = buf.value.slice(0, buf.selectionStart) + text + buf.value.slice(buf.selectionEnd);
    const nextPos = buf.selectionStart + text.length;
    buf = { value: nextValue, selectionStart: nextPos, selectionEnd: nextPos };
    engine.onExternalInput(buf, prev);
  };

  const paste = (text) => {
    const prev = { ...buf };
    engine.onBeforePaste(prev);
    const nextValue = buf.value.slice(0, buf.selectionStart) + text + buf.value.slice(buf.selectionEnd);
    const nextPos = buf.selectionStart + text.length;
    buf = { value: nextValue, selectionStart: nextPos, selectionEnd: nextPos };
    engine.onExternalInput(buf, prev);
  };

  return {
    engine,
    press,
    typeInsert,
    paste,
    get buf() {
      return buf;
    },
    setPos(pos, end = pos) {
      buf = { ...buf, selectionStart: pos, selectionEnd: end };
    },
  };
};

test('mode normalization and localStorage persistence default to emacs with opt-in vim/standard', () => {
  assert.equal(kb.KEYBIND_MODE_KEY, 'qm_desk_keybind_mode_v1');
  assert.equal(kb.DEFAULT_MODE, 'emacs');
  assert.deepEqual([...kb.MODES], ['emacs', 'vim', 'standard']);
  assert.equal(kb.normalizeMode(undefined), 'emacs');
  assert.equal(kb.normalizeMode(null), 'emacs');
  assert.equal(kb.normalizeMode(''), 'emacs');
  assert.equal(kb.normalizeMode('unknown'), 'emacs');
  assert.equal(kb.normalizeMode('  EMACS '), 'emacs');
  assert.equal(kb.normalizeMode('Vim'), 'vim');
  assert.equal(kb.normalizeMode('Standard'), 'standard');

  // Engine defaults to Emacs when no mode option is specified.
  const defaultEngine = kb.createKeybindEngine({ initialValue: 'hello world' });
  assert.equal(defaultEngine.getState().mode, 'emacs');
  const defaultCtrlA = defaultEngine.handleKeyDown(
    { value: 'hello world', selectionStart: 11, selectionEnd: 11 },
    { key: 'a', ctrlKey: true },
  );
  assert.equal(defaultCtrlA.handled, true);
  assert.equal(defaultCtrlA.selectionStart, 0);

  const map = new Map();
  const storage = {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
  };
  assert.equal(kb.loadKeybindMode(storage), 'emacs');
  assert.equal(kb.saveKeybindMode(storage, 'vim'), 'vim');
  assert.equal(kb.loadKeybindMode(storage), 'vim');
  assert.equal(kb.saveKeybindMode(storage, 'standard'), 'standard');
  assert.equal(kb.loadKeybindMode(storage), 'standard');
  assert.equal(kb.saveKeybindMode(storage, 'bogus'), 'emacs');
  assert.equal(kb.loadKeybindMode(storage), 'emacs');

  const brokenStorage = {
    getItem() {
      throw new Error('blocked');
    },
    setItem() {
      throw new Error('quota');
    },
  };
  assert.equal(kb.loadKeybindMode(brokenStorage), 'emacs');
  assert.equal(kb.saveKeybindMode(brokenStorage, 'vim'), 'vim');
});

test('standard mode handles Cmd/Ctrl+Enter send and leaves editing native', () => {
  const h = makeHarness({ mode: 'standard', value: 'hello world', pos: 5 });

  const plainEnter = h.press({ key: 'Enter' });
  assert.equal(plainEnter.handled, false);
  assert.equal(plainEnter.preventDefault, false);

  const ctrlA = h.press({ key: 'a', ctrlKey: true });
  assert.equal(ctrlA.handled, false);

  const esc = h.press({ key: 'Escape' });
  assert.equal(esc.handled, false);

  const cmdSend = h.press({ key: 'Enter', metaKey: true });
  assert.equal(cmdSend.handled, true);
  assert.equal(cmdSend.preventDefault, true);
  assert.equal(cmdSend.action, 'send');

  const ctrlSend = h.press({ key: 'Enter', ctrlKey: true });
  assert.equal(ctrlSend.handled, true);
  assert.equal(ctrlSend.action, 'send');
});

test('emacs navigation: Ctrl-A/E/B/F/P/N and Alt-B/F (including macOS Option codes)', () => {
  const h = makeHarness({ mode: 'emacs', value: 'abcdefgh\nhi\n12345678', pos: 6 });

  // Ctrl-N keeps preferred column across short middle line.
  let res = h.press({ key: 'n', ctrlKey: true });
  assert.equal(res.handled, true);
  assert.equal(res.changed, false);
  assert.equal(h.buf.selectionStart, 11); // end of "hi"

  res = h.press({ key: 'n', ctrlKey: true });
  assert.equal(h.buf.selectionStart, 18); // col 6 of "12345678" ('7')

  // Ctrl-N on last line stays put but still prevents default browser action.
  res = h.press({ key: 'n', ctrlKey: true });
  assert.equal(res.handled, true);
  assert.equal(res.preventDefault, true);
  assert.equal(h.buf.selectionStart, 18);

  // Ctrl-P climbs back preserving column.
  h.press({ key: 'p', ctrlKey: true });
  assert.equal(h.buf.selectionStart, 11);
  h.press({ key: 'p', ctrlKey: true });
  assert.equal(h.buf.selectionStart, 6);

  // Ctrl-P on first line prevents browser print dialog.
  res = h.press({ key: 'p', ctrlKey: true });
  assert.equal(res.handled, true);
  assert.equal(res.preventDefault, true);
  assert.equal(h.buf.selectionStart, 6);

  // Ctrl-A / Ctrl-E / Ctrl-B / Ctrl-F.
  h.press({ key: 'a', ctrlKey: true });
  assert.equal(h.buf.selectionStart, 0);
  h.press({ key: 'e', ctrlKey: true });
  assert.equal(h.buf.selectionStart, 8);
  h.press({ key: 'b', ctrlKey: true });
  assert.equal(h.buf.selectionStart, 7);
  h.press({ key: 'f', ctrlKey: true });
  assert.equal(h.buf.selectionStart, 8);

  // Alt-B / Alt-F across punctuation and macOS Option key/code.
  const w = makeHarness({ mode: 'emacs', value: 'alpha-beta gamma', pos: 16 });
  w.press({ key: 'b', altKey: true });
  assert.equal(w.buf.selectionStart, 11); // start of "gamma"
  w.press({ key: '∫', code: 'KeyB', altKey: true }); // macOS Option+B
  assert.equal(w.buf.selectionStart, 6); // start of "beta"
  w.press({ key: 'b', altKey: true });
  assert.equal(w.buf.selectionStart, 0); // start of "alpha"

  w.press({ key: 'f', altKey: true });
  assert.equal(w.buf.selectionStart, 5); // after "alpha"
  w.press({ key: 'ƒ', code: 'KeyF', altKey: true }); // macOS Option+F
  assert.equal(w.buf.selectionStart, 10); // after "beta"
  w.press({ key: 'f', altKey: true });
  assert.equal(w.buf.selectionStart, 16); // after "gamma"
});

test('emacs editing: Ctrl-D/H/K/U/W/Y/T, Alt-Backspace, Alt-D, kill accumulation, and send', () => {
  // Ctrl-D and Ctrl-H.
  const h = makeHarness({ mode: 'emacs', value: 'abcd', pos: 2 });
  let res = h.press({ key: 'd', ctrlKey: true });
  assert.equal(res.changed, true);
  assert.equal(h.buf.value, 'abd');
  assert.equal(h.buf.selectionStart, 2);

  res = h.press({ key: 'h', ctrlKey: true });
  assert.equal(res.changed, true);
  assert.equal(h.buf.value, 'ad');
  assert.equal(h.buf.selectionStart, 1);

  // Ctrl-K kills to EOL, then kills newline, accumulating in kill buffer; Ctrl-Y yanks.
  const k = makeHarness({ mode: 'emacs', value: 'one two\nthree', pos: 4 });
  k.press({ key: 'k', ctrlKey: true });
  assert.equal(k.buf.value, 'one \nthree');
  assert.equal(k.engine.getState().killBuffer, 'two');
  k.press({ key: 'k', ctrlKey: true });
  assert.equal(k.buf.value, 'one three');
  assert.equal(k.engine.getState().killBuffer, 'two\n');
  k.press({ key: 'e', ctrlKey: true });
  k.press({ key: 'y', ctrlKey: true });
  assert.equal(k.buf.value, 'one threetwo\n');

  // Ctrl-U kills to BOL without eating previous line's newline; no-op at BOL.
  const u = makeHarness({ mode: 'emacs', value: 'first\nsecond line', pos: 12 });
  res = u.press({ key: 'u', ctrlKey: true });
  assert.equal(res.changed, true);
  assert.equal(u.buf.value, 'first\n line');
  assert.equal(u.buf.selectionStart, 6);
  assert.equal(u.engine.getState().killBuffer, 'second');
  res = u.press({ key: 'u', ctrlKey: true });
  assert.equal(res.changed, false);
  assert.equal(u.buf.value, 'first\n line');

  // Ctrl-W (unix word rubout) vs Alt-Backspace (word boundary) + consecutive backward kill prepend.
  const w = makeHarness({ mode: 'emacs', value: 'foo-bar baz', pos: 11 });
  w.press({ key: 'w', ctrlKey: true });
  assert.equal(w.buf.value, 'foo-bar ');
  w.press({ key: 'w', ctrlKey: true });
  assert.equal(w.buf.value, '');
  assert.equal(w.engine.getState().killBuffer, 'foo-bar baz');
  w.press({ key: 'y', ctrlKey: true });
  assert.equal(w.buf.value, 'foo-bar baz');

  const ab = makeHarness({ mode: 'emacs', value: 'foo-bar', pos: 7 });
  ab.press({ key: 'Backspace', altKey: true });
  assert.equal(ab.buf.value, 'foo-');
  assert.equal(ab.engine.getState().killBuffer, 'bar');

  // Alt-D kills forward word (including macOS Option+D code) and appends on consecutive kill.
  const ad = makeHarness({ mode: 'emacs', value: 'foo-bar baz', pos: 0 });
  ad.press({ key: '∂', code: 'KeyD', altKey: true });
  assert.equal(ad.buf.value, '-bar baz');
  ad.press({ key: 'd', altKey: true });
  assert.equal(ad.buf.value, ' baz');
  assert.equal(ad.engine.getState().killBuffer, 'foo-bar');
  ad.press({ key: 'y', ctrlKey: true });
  assert.equal(ad.buf.value, 'foo-bar baz');

  // Ctrl-T transposes mid-line and at EOL/EOF, no-op at BOF.
  const t = makeHarness({ mode: 'emacs', value: 'abc', pos: 0 });
  assert.equal(t.press({ key: 't', ctrlKey: true }).changed, false);
  t.setPos(1);
  assert.equal(t.press({ key: 't', ctrlKey: true }).changed, true);
  assert.equal(t.buf.value, 'bac');
  assert.equal(t.buf.selectionStart, 2);
  t.setPos(3); // EOF
  assert.equal(t.press({ key: 't', ctrlKey: true }).changed, true);
  assert.equal(t.buf.value, 'bca');
  assert.equal(t.buf.selectionStart, 3);

  // Meta shortcuts (Cmd+C/V/A) pass through; Cmd/Ctrl+Enter sends.
  assert.equal(t.press({ key: 'v', metaKey: true }).handled, false);
  assert.equal(t.press({ key: 'c', metaKey: true }).handled, false);
  assert.equal(t.press({ key: 'Enter', metaKey: true }).action, 'send');
  assert.equal(t.press({ key: 'Enter', ctrlKey: true }).action, 'send');
});

test('vim mode transitions: Esc and Ctrl-[ switch INSERT -> NORMAL without blurring', () => {
  const h = makeHarness({ mode: 'vim', value: 'hello', pos: 5 });
  assert.equal(h.engine.getState().vimMode, 'insert');

  // Plain Enter in INSERT passes through to insert newline.
  assert.equal(h.press({ key: 'Enter' }).handled, false);

  // Esc enters NORMAL and steps back onto last char.
  let res = h.press({ key: 'Escape' });
  assert.equal(res.handled, true);
  assert.equal(res.preventDefault, true);
  assert.equal(res.action, 'mode');
  assert.equal(res.changed, false);
  assert.equal(res.vimMode, 'normal');
  assert.equal(h.buf.selectionStart, 4);

  // `a` re-enters INSERT after cursor; Ctrl-[ returns to NORMAL.
  res = h.press('a');
  assert.equal(res.vimMode, 'insert');
  assert.equal(h.buf.selectionStart, 5);

  res = h.press({ key: '[', ctrlKey: true });
  assert.equal(res.handled, true);
  assert.equal(res.preventDefault, true);
  assert.equal(res.vimMode, 'normal');
  assert.equal(h.buf.selectionStart, 4);

  // BracketLeft code also triggers Ctrl-[, while Ctrl+Shift+[ does not.
  h.press('a');
  assert.equal(h.press({ key: '{', code: 'BracketLeft', ctrlKey: true, shiftKey: true }).handled, false);
  assert.equal(h.engine.getState().vimMode, 'insert');
  assert.equal(h.press({ key: 'Unidentified', code: 'BracketLeft', ctrlKey: true }).vimMode, 'normal');

  // Esc in NORMAL cancels pending count/operator without leaving NORMAL.
  h.press('2');
  h.press('d');
  assert.equal(h.engine.getState().pending, '2d');
  res = h.press({ key: 'Escape' });
  assert.equal(res.preventDefault, true);
  assert.equal(res.vimMode, 'normal');
  assert.equal(res.pending, '');
});

test('vim NORMAL motions: h/j/k/l, w/b/e, 0/^/$, gg/G, counts, and Enter', () => {
  const text = '  alpha beta gamma delta\nhi\n    last line';
  const h = makeHarness({ mode: 'vim', vimMode: 'normal', value: text, pos: 0 });

  // ^ jumps to first non-blank, 0 to col 0, $ to last char of line.
  h.press('^');
  assert.equal(h.buf.selectionStart, 2); // 'a' of alpha
  h.press('0');
  assert.equal(h.buf.selectionStart, 0);
  h.press('$');
  assert.equal(h.buf.selectionStart, 23); // 'a' of delta

  // h / l with count.
  h.press('3');
  h.press('h');
  assert.equal(h.buf.selectionStart, 20);
  h.press('2');
  h.press('l');
  assert.equal(h.buf.selectionStart, 22);

  // 3w from start of line 0.
  h.press('0');
  h.press('^');
  h.press('3');
  h.press('w');
  assert.equal(h.buf.selectionStart, 19); // 'd' of delta

  // b moves back word by word; e moves to word end.
  h.press('b');
  assert.equal(h.buf.selectionStart, 13); // 'g' of gamma
  h.press('2');
  h.press('b');
  assert.equal(h.buf.selectionStart, 2); // 'a' of alpha
  h.press('e');
  assert.equal(h.buf.selectionStart, 6); // 'a' at end of alpha

  // j / k preserve preferred column across short line "hi".
  h.press('j');
  assert.equal(h.buf.selectionStart, 26); // 'i' of hi
  h.press('j');
  assert.equal(h.buf.selectionStart, 34); // col 6 of line 2 ('s' of last)
  h.press('k');
  assert.equal(h.buf.selectionStart, 26);
  h.press('k');
  assert.equal(h.buf.selectionStart, 6);

  // G jumps to last line first non-blank; gg jumps to first line first non-blank; counted 2G / 3gg.
  h.press('G');
  assert.equal(h.buf.selectionStart, 32); // 'l' of "    last line"
  h.press('g');
  assert.equal(h.engine.getState().pending, 'g');
  h.press('g');
  assert.equal(h.buf.selectionStart, 2); // 'a' of "  alpha..."
  h.press('2');
  h.press('G');
  assert.equal(h.buf.selectionStart, 25); // 'h' of "hi"
  h.press('3');
  h.press('g');
  h.press('g');
  assert.equal(h.buf.selectionStart, 32);

  // Plain Enter in NORMAL moves to next line first non-blank without mutating or sending.
  h.press('g');
  h.press('g');
  const enterRes = h.press({ key: 'Enter' });
  assert.equal(enterRes.handled, true);
  assert.equal(enterRes.action, 'move');
  assert.equal(enterRes.changed, false);
  assert.equal(h.buf.selectionStart, 25);

  // Cmd/Ctrl+Enter ALWAYS sends in NORMAL mode (even with pending operator).
  h.press('d');
  const sendRes = h.press({ key: 'Enter', metaKey: true });
  assert.equal(sendRes.action, 'send');
  assert.equal(sendRes.pending, '');
});

test('vim insert entry: i/a/I/A/o/O', () => {
  const h = makeHarness({ mode: 'vim', vimMode: 'normal', value: '  hello', pos: 4 });

  h.press('i');
  assert.equal(h.engine.getState().vimMode, 'insert');
  assert.equal(h.buf.selectionStart, 4);
  h.press('Escape');

  h.setPos(4);
  h.press('a');
  assert.equal(h.engine.getState().vimMode, 'insert');
  assert.equal(h.buf.selectionStart, 5);
  h.press('Escape');

  h.press('I');
  assert.equal(h.engine.getState().vimMode, 'insert');
  assert.equal(h.buf.selectionStart, 2);
  h.press('Escape');

  h.press('A');
  assert.equal(h.engine.getState().vimMode, 'insert');
  assert.equal(h.buf.selectionStart, 7);
  h.press('Escape');

  const oRes = h.press('o');
  assert.equal(oRes.changed, true);
  assert.equal(h.engine.getState().vimMode, 'insert');
  assert.equal(h.buf.value, '  hello\n');
  assert.equal(h.buf.selectionStart, 8);
  h.press('Escape');

  h.press('g');
  h.press('g');
  const ORes = h.press('O');
  assert.equal(ORes.changed, true);
  assert.equal(h.engine.getState().vimMode, 'insert');
  assert.equal(h.buf.value, '\n  hello\n');
  assert.equal(h.buf.selectionStart, 0);
});

test('vim operators & edits: x/X, dd/2dd/dw/d$/D, cc/cw/c$/C, yy/p/P, r<c>, and u undo', () => {
  // x / X + characterwise p (classic xp swap).
  const x = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'abcd', pos: 0 });
  x.press('x');
  assert.equal(x.buf.value, 'bcd');
  x.press('p');
  assert.equal(x.buf.value, 'bacd');
  x.setPos(3);
  x.press('X');
  assert.equal(x.buf.value, 'bad');
  assert.equal(x.buf.selectionStart, 2);

  // dd and 2dd + linewise p / P + undo.
  const d = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'one\ntwo\nthree\nfour', pos: 0 });
  d.press('2');
  d.press('d');
  assert.equal(d.engine.getState().pending, '2d');
  d.press('d');
  assert.equal(d.buf.value, 'three\nfour');
  assert.equal(d.buf.selectionStart, 0);
  d.press('p');
  assert.equal(d.buf.value, 'three\none\ntwo\nfour');
  d.press('u');
  assert.equal(d.buf.value, 'three\nfour');
  d.press('u');
  assert.equal(d.buf.value, 'one\ntwo\nthree\nfour');

  // dw, 2dw, d$, D (including Shift modifier before $).
  const dw = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'one two three four', pos: 0 });
  dw.press('2');
  dw.press('d');
  dw.press('w');
  assert.equal(dw.buf.value, 'three four');
  dw.press('d');
  dw.press({ key: 'Shift' }); // must NOT cancel pending 'd'
  assert.equal(dw.engine.getState().pending, 'd');
  dw.press({ key: '$', shiftKey: true });
  assert.equal(dw.buf.value, '');
  dw.press('u');
  assert.equal(dw.buf.value, 'three four');
  dw.setPos(6);
  dw.press('D');
  assert.equal(dw.buf.value, 'three ');

  // cc, cw (normal and 1-char word), c$, C + atomic undo after typing.
  const c = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'a two three\nsecond', pos: 0 });
  c.press('c');
  c.press('w');
  assert.equal(c.engine.getState().vimMode, 'insert');
  assert.equal(c.buf.value, ' two three\nsecond');
  c.typeInsert('one');
  assert.equal(c.buf.value, 'one two three\nsecond');
  c.press('Escape');
  c.press('u');
  assert.equal(c.buf.value, 'a two three\nsecond');

  c.setPos(2);
  c.press('c');
  c.press('$');
  assert.equal(c.engine.getState().vimMode, 'insert');
  assert.equal(c.buf.value, 'a \nsecond');
  c.press('Escape');
  c.press('j');
  c.press('c');
  c.press('c');
  assert.equal(c.engine.getState().vimMode, 'insert');
  assert.equal(c.buf.value, 'a \n');
  c.typeInsert('updated');
  c.press('Escape');
  c.setPos(3);
  c.press('C');
  assert.equal(c.engine.getState().vimMode, 'insert');
  assert.equal(c.buf.value, 'a \n');

  // yy + p + P.
  const y = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'alpha\nbeta', pos: 0 });
  const yyRes = y.press('y');
  assert.equal(yyRes.changed, false);
  const yyDone = y.press('y');
  assert.equal(yyDone.changed, false);
  y.press('p');
  assert.equal(y.buf.value, 'alpha\nalpha\nbeta');
  y.press('P');
  assert.equal(y.buf.value, 'alpha\nalpha\nalpha\nbeta');

  // r<c> including Shift before uppercase, count 3rX, and cancel with Esc.
  const r = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello', pos: 0 });
  r.press('r');
  r.press({ key: 'Shift' });
  r.press({ key: 'H', shiftKey: true });
  assert.equal(r.buf.value, 'Hello');
  r.setPos(1);
  r.press('3');
  r.press('r');
  r.press('a');
  assert.equal(r.buf.value, 'Haaao');
  assert.equal(r.buf.selectionStart, 3);
  // Count exceeding line length is a safe no-op.
  r.press('9');
  r.press('r');
  assert.equal(r.press('z').changed, false);
  assert.equal(r.buf.value, 'Haaao');
  // r + Esc cancels cleanly.
  r.press('r');
  r.press('Escape');
  assert.equal(r.engine.getState().pending, '');
  assert.equal(r.buf.value, 'Haaao');

  // Empty insert session (i then Esc without typing) does not pollute undo stack.
  const u2 = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello', pos: 0 });
  u2.press('x');
  assert.equal(u2.buf.value, 'ello');
  u2.press('i');
  u2.press('Escape');
  u2.press('u');
  assert.equal(u2.buf.value, 'hello');
});

test('vim NORMAL timeline scrolling (Ctrl-U/Ctrl-D and J/K) without mutating draft', () => {
  const h = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'line1\nline2', pos: 0 });

  let res = h.press({ key: 'u', ctrlKey: true });
  assert.equal(res.handled, true);
  assert.equal(res.preventDefault, true);
  assert.equal(res.action, 'scroll');
  assert.equal(res.changed, false);
  assert.deepEqual({ ...res.scroll }, { direction: 'up', amount: 'half-page', count: 1 });
  assert.equal(h.buf.value, 'line1\nline2');

  h.press('2');
  res = h.press({ key: 'd', ctrlKey: true });
  assert.equal(res.action, 'scroll');
  assert.deepEqual({ ...res.scroll }, { direction: 'down', amount: 'half-page', count: 2 });

  h.press('3');
  res = h.press({ key: 'J', shiftKey: true });
  assert.equal(res.action, 'scroll');
  assert.deepEqual({ ...res.scroll }, { direction: 'down', amount: 'line', count: 3 });

  res = h.press({ key: 'K', shiftKey: true });
  assert.equal(res.action, 'scroll');
  assert.deepEqual({ ...res.scroll }, { direction: 'up', amount: 'line', count: 1 });

  // Lowercase j/k still move inside the multiline draft, never scrolling timeline.
  res = h.press('j');
  assert.equal(res.action, 'move');
  assert.equal(h.buf.selectionStart, 6);
});

test('IME composition safety, paste safety, and unbound key swallowing in Vim NORMAL', () => {
  // IME isComposing / Process / keyCode 229 / compositionstart never intercepted in Vim or Emacs.
  for (const mode of ['emacs', 'vim']) {
    const h = makeHarness({ mode, vimMode: 'insert', value: 'abc', pos: 3 });
    assert.equal(h.press({ key: 'Escape', isComposing: true }).handled, false);
    assert.equal(h.press({ key: 'a', ctrlKey: true, isComposing: true }).handled, false);
    assert.equal(h.press({ key: 'Process', keyCode: 229 }).handled, false);

    h.engine.setComposing(true);
    assert.equal(h.press({ key: 'Escape' }).handled, false);
    assert.equal(h.press({ key: 'Enter', ctrlKey: true }).handled, false);
    h.engine.setComposing(false);
  }

  // Paste safety in Vim NORMAL and INSERT + undo restores pre-paste buffer.
  const p = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello', pos: 5 });
  assert.equal(p.press({ key: 'v', metaKey: true }).handled, false);
  assert.equal(p.press({ key: 'v', ctrlKey: true }).handled, false);
  p.paste(' world');
  assert.equal(p.buf.value, 'hello world');
  p.press('u');
  assert.equal(p.buf.value, 'hello');

  // Unbound printable characters in NORMAL are swallowed so they do not leak into textarea; Tab passes through.
  const sw = p.press('q');
  assert.equal(sw.handled, true);
  assert.equal(sw.preventDefault, true);
  assert.equal(sw.changed, false);
  assert.equal(p.press({ key: 'Tab' }).handled, false);

  // resetAfterSend returns Vim to INSERT mode with empty undo stack.
  const st = p.engine.resetAfterSend();
  assert.equal(st.vimMode, 'insert');
  assert.equal(st.undoDepth, 0);
});

test('vim operator-motion combinations, multi-undo, empty lines, and huge count clamping', () => {
  // d2w and 2d2d (operator count * motion count).
  const h = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'a b c d\nl2\nl3\nl4\nl5', pos: 0 });
  h.press('d');
  h.press('2');
  h.press('w');
  assert.equal(h.buf.value, 'c d\nl2\nl3\nl4\nl5');
  h.press('2');
  h.press('d');
  h.press('2');
  h.press('d');
  assert.equal(h.buf.value, 'l5');
  h.press('2');
  h.press('u');
  assert.equal(h.buf.value, 'a b c d\nl2\nl3\nl4\nl5');

  // dG, dgg, yw, y$, d0, db, de, r<Enter>.
  const m = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'one two\nthree four\nfive six', pos: 8 });
  m.press('d');
  m.press('G');
  assert.equal(m.buf.value, 'one two');
  m.press('u');
  assert.equal(m.buf.value, 'one two\nthree four\nfive six');
  m.setPos(8);
  m.press('d');
  m.press('g');
  m.press('g');
  assert.equal(m.buf.value, 'five six');
  m.press('y');
  m.press('w');
  m.press('$');
  m.press('p');
  assert.equal(m.buf.value, 'five sixfive ');
  m.setPos(4);
  m.press('r');
  m.press({ key: 'Enter' });
  assert.equal(m.buf.value, 'five\nsixfive ');

  // Single-line dd + linewise p on empty buffer, plus dd no-op on already-empty buffer.
  const s = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'only line', pos: 0 });
  s.press('d');
  s.press('d');
  assert.equal(s.buf.value, '');
  assert.equal(s.engine.getState().undoDepth, 1);
  // Repeating dd on empty buffer does not push redundant undo entries.
  s.press('d');
  const emptyDd = s.press('d');
  assert.equal(emptyDd.changed, false);
  assert.equal(s.engine.getState().undoDepth, 1);
  s.press('p');
  assert.equal(s.buf.value, 'only line');

  // Huge count prefix is bounded and stays fast.
  const big = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'alpha beta', pos: 0 });
  for (const ch of '99999') big.press(ch);
  big.press('w');
  assert.equal(big.buf.selectionStart, 9);
});

test('vim e/de/ce on trailing empty lines never jump or delete backwards', () => {
  // Simulate `o` + `Esc` leaving cursor on trailing empty line (pos === value.length).
  const h = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello', pos: 4 });
  h.press('o');
  h.press('Escape');
  assert.equal(h.buf.value, 'hello\n');
  assert.equal(h.buf.selectionStart, 6);

  // `e` on trailing empty line stays at pos 6 rather than jumping back to line 0.
  let res = h.press('e');
  assert.equal(res.changed, false);
  assert.equal(h.buf.selectionStart, 6);

  // `de` on trailing empty line is a no-op and does not delete the preceding newline.
  h.press('d');
  res = h.press('e');
  assert.equal(res.changed, false);
  assert.equal(h.buf.value, 'hello\n');
  assert.equal(h.buf.selectionStart, 6);

  // `ce` on trailing empty line is a no-op and remains in NORMAL mode.
  h.press('c');
  res = h.press('e');
  assert.equal(res.changed, false);
  assert.equal(h.engine.getState().vimMode, 'normal');
  assert.equal(h.buf.value, 'hello\n');
  assert.equal(h.buf.selectionStart, 6);

  // Empty middle line followed only by empty trailing line also stays safe.
  const m = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello\n\n', pos: 6 });
  m.press('e');
  assert.equal(m.buf.selectionStart, 6);
  m.press('d');
  m.press('e');
  assert.equal(m.buf.value, 'hello\n\n');

  // `de` on the last char before trailing newline still deletes that char cleanly.
  const lastChar = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello\n', pos: 4 });
  lastChar.press('d');
  lastChar.press('e');
  assert.equal(lastChar.buf.value, 'hell\n');
});

test('non-QWERTY Alt bindings, mode-switch undo reset, pointer reset, and paste undo deduplication', () => {
  // Colemak/Dvorak Alt+T on physical KeyF must NOT misfire Alt-F; Alt+F on physical KeyE MUST match.
  const alt = makeHarness({ mode: 'emacs', value: 'alpha beta', pos: 0 });
  assert.equal(alt.press({ key: 't', code: 'KeyF', altKey: true }).handled, false);
  assert.equal(alt.buf.selectionStart, 0);
  assert.equal(alt.press({ key: 'f', code: 'KeyE', altKey: true }).handled, true);
  assert.equal(alt.buf.selectionStart, 5);
  // macOS Option+B producing non-ASCII '∫' still falls back to KeyB.
  assert.equal(alt.press({ key: '∫', code: 'KeyB', altKey: true }).handled, true);
  assert.equal(alt.buf.selectionStart, 0);

  // Pointer interaction resets Emacs kill accumulation and preferredCol.
  const ptr = makeHarness({ mode: 'emacs', value: 'one two\nthree', pos: 4 });
  ptr.press({ key: 'k', ctrlKey: true });
  assert.equal(ptr.engine.getState().killBuffer, 'two');
  ptr.engine.onPointerInteraction();
  ptr.setPos(0);
  ptr.press({ key: 'k', ctrlKey: true });
  assert.equal(ptr.engine.getState().killBuffer, 'one ');

  // Leaving Vim, editing in Emacs, and returning to Vim clears stale Vim undo history.
  const sw = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello', pos: 0 });
  sw.press('x');
  assert.equal(sw.buf.value, 'ello');
  assert.equal(sw.engine.getState().undoDepth, 1);
  sw.engine.setMode('emacs', sw.buf);
  sw.press({ key: 'k', ctrlKey: true });
  assert.equal(sw.buf.value, '');
  sw.engine.setMode('vim', sw.buf);
  assert.equal(sw.engine.getState().undoDepth, 0);
  sw.press('Escape');
  sw.press('u');
  assert.equal(sw.buf.value, '');

  // Pasting in Vim NORMAL after cursor movement does not push duplicate identical-text undo snapshots.
  const dup = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'hello', pos: 4 });
  dup.press('x');
  assert.equal(dup.buf.value, 'hell');
  // Simulate cursor moving to 0 before paste while stale prevBuf still had pos 3.
  const prePaste = { value: 'hell', selectionStart: 0, selectionEnd: 0 };
  const stalePrev = { value: 'hell', selectionStart: 3, selectionEnd: 3 };
  dup.engine.onBeforePaste(prePaste);
  dup.engine.onExternalInput({ value: '!hell', selectionStart: 1, selectionEnd: 1 }, stalePrev);
  dup.setPos(0);
  // Simulate buffer updated to '!hell' and press `u` twice: first restores 'hell', second restores 'hello'.
  let res = dup.engine.handleKeyDown({ value: '!hell', selectionStart: 1, selectionEnd: 1 }, { key: 'u' });
  assert.equal(res.value, 'hell');
  res = dup.engine.handleKeyDown({ value: 'hell', selectionStart: 0, selectionEnd: 0 }, { key: 'u' });
  assert.equal(res.value, 'hello');
});

test('surrogate-pair emoji safety in Emacs and Vim single-char motions and edits', () => {
  // Emacs: Ctrl-F/B/D/H/T never split '🚀' (UTF-16 length 2).
  const e = makeHarness({ mode: 'emacs', value: 'a🚀b', pos: 0 });
  e.press({ key: 'f', ctrlKey: true });
  assert.equal(e.buf.selectionStart, 1);
  e.press({ key: 'f', ctrlKey: true });
  assert.equal(e.buf.selectionStart, 3);
  e.press({ key: 'b', ctrlKey: true });
  assert.equal(e.buf.selectionStart, 1);
  // Transpose '🚀' and 'b' at pos 3.
  e.setPos(3);
  e.press({ key: 't', ctrlKey: true });
  assert.equal(e.buf.value, 'ab🚀');
  assert.equal(e.buf.selectionStart, 4);
  // Ctrl-H deletes entire '🚀'.
  e.press({ key: 'h', ctrlKey: true });
  assert.equal(e.buf.value, 'ab');

  // Ctrl-D deletes entire '🚀'.
  const ed = makeHarness({ mode: 'emacs', value: 'a🚀b', pos: 1 });
  ed.press({ key: 'd', ctrlKey: true });
  assert.equal(ed.buf.value, 'ab');

  // Vim: l/h/$/a/Esc/x/p/r<c>/X preserve surrogate pairs cleanly.
  const v = makeHarness({ mode: 'vim', vimMode: 'normal', value: 'a🚀b', pos: 0 });
  v.press('l');
  assert.equal(v.buf.selectionStart, 1);
  v.press('l');
  assert.equal(v.buf.selectionStart, 3);
  v.press('h');
  assert.equal(v.buf.selectionStart, 1);
  v.press('a');
  assert.equal(v.buf.selectionStart, 3); // after '🚀', not splitting it
  v.press('Escape');
  assert.equal(v.buf.selectionStart, 1); // back on '🚀'
  v.press('x');
  assert.equal(v.buf.value, 'ab');
  v.press('p');
  assert.equal(v.buf.value, 'ab🚀');
  assert.equal(v.buf.selectionStart, 2); // on '🚀'
  v.press('r');
  v.press('Z');
  assert.equal(v.buf.value, 'abZ');
  v.press('r');
  v.press('🔥');
  assert.equal(v.buf.value, 'ab🔥');
  v.press('$');
  assert.equal(v.buf.selectionStart, 2);
});

test('keybinds.js contains zero unsafe DOM sinks or external URL references', () => {
  for (const banned of [
    'innerHTML',
    'outerHTML',
    'insertAdjacentHTML',
    'document.write',
    'eval(',
    'new Function',
    'DOMParser',
    'createContextualFragment',
    'srcdoc',
    '</script',
    'http://',
    'https://',
  ]) {
    assert.equal(keybindsSource.includes(banned), false, `keybinds.js must not contain ${banned}`);
  }
});
