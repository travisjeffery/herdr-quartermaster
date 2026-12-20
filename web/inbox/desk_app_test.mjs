import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(here, 'desk_app.js'), 'utf8');

// The desk app needs a real page to run, so this lifts its DOM insertion
// helpers out of the source and exercises them against an element that
// behaves the way a browser does: append and replaceChildren stringify a
// null child into a visible "null".
function helpers() {
  const start = source.indexOf('  function presentKids');
  const end = source.indexOf('\n', source.indexOf('const setKids', start));
  assert.ok(start >= 0 && end > start, 'desk_app.js should define presentKids/appendKids/setKids');
  const box = {};
  vm.runInNewContext(`${source.slice(start, end)}\nglobalThis.out = { presentKids, appendKids, setKids };`, box);
  return box.out;
}

const element = () => ({
  kids: [],
  append(...kids) { this.kids.push(...kids.map((k) => (k && typeof k === 'object' ? k : String(k)))); },
  replaceChildren(...kids) { this.kids = []; this.append(...kids); },
});

test('an absent conditional slot renders nothing, not "null"', () => {
  const { appendKids, setKids } = helpers();
  const bar = element();
  // The top bar with six paused tasks and no parked questions, and again
  // with neither: the absent slots are the nulls.
  setKids(bar, { n: 6, label: 'paused' }, { n: 0, label: 'need you' }, null);
  assert.deepEqual(bar.kids.map((k) => k.label), ['paused', 'need you']);
  setKids(bar, null, { n: 0, label: 'need you' }, null);
  assert.deepEqual(bar.kids.map((k) => k.label), ['need you']);

  const row = element();
  appendKids(row, { label: 'top' }, null); // an event row with no task
  appendKids(row, undefined, false, [{ label: 'sub' }, [null]]);
  assert.deepEqual(row.kids.map((k) => k.label), ['top', 'sub']);

  const strip = element();
  strip.kids = [{ label: 'old' }];
  setKids(strip);
  assert.deepEqual(strip.kids, []);
});

test('every DOM insertion in the desk app goes through the helpers', () => {
  const offenders = source.split('\n')
    .map((line, i) => [i + 1, line])
    .filter(([, line]) => /\.(append|replaceChildren|prepend)\(/.test(line) && !line.includes('presentKids'));
  assert.deepEqual(offenders, [], 'direct append/replaceChildren stringifies a null child; use appendKids/setKids');
});
