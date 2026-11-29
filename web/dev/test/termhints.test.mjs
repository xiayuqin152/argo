// node --test web/dev/test/ — EX1-08 terminal link hints: which visible links
// get a label, the labels, and what each key does.
import test from 'node:test';
import assert from 'node:assert/strict';
import { hintLabels, pickHints, keyLetter, hintKey, HINT_ALPHABET } from '../../js/termhints-model.js';

const press = () => {};
const link = (id, sx, sy, ex, ey, extra = {}) => ({ id, range: { start: { x: sx, y: sy }, end: { x: ex, y: ey } }, press, copy: id, ...extra });
const view = { top: 10, bottom: 40 };

test('labels are home row first and never a prefix of one another', () => {
  assert.deepEqual(hintLabels(4), ['a', 's', 'd', 'f']);
  assert.equal(hintLabels(26).join(''), HINT_ALPHABET);
  const many = hintLabels(27);
  assert.equal(many.length, 27);
  assert.ok(many.every((l) => l.length === 2), 'past 26 links every label is two letters');
  assert.equal(new Set(many).size, 27);
  assert.equal(hintLabels(26 * 26 + 5).length, 26 * 26, 'capped at the two-letter space');
});

test('pickHints labels each clickable link once, in reading order', () => {
  const osc = link('osc', 6, 12, 12, 12);
  const url = link('url', 6, 20, 40, 20);
  const wrapped = link('wrap', 30, 14, 10, 15); // a link over two rows
  const hints = pickHints([
    osc,
    link('time', 1, 11, 20, 11, { press: undefined }), // hover-only (zoned time): no action
    url,
    wrapped,
    link('wrap again', 30, 14, 10, 15), // reported again by its second row
    link('logid inside url', 10, 20, 30, 20), // the click on these cells opens the URL
    link('osc label path', 8, 12, 9, 12), // OSC 8 wins over a path in its label
    link('above', 1, 2, 5, 2), // outside the view
    link('below', 1, 41, 5, 41),
  ], view);
  assert.deepEqual(hints.map((h) => [h.label, h.link.id]), [['a', 'osc'], ['s', 'wrap'], ['d', 'url']]);
  assert.deepEqual(hints[1].at, { x: 30, y: 14 });
});

test('a link wrapped in from above the view is labelled at the first visible cell', () => {
  const [h] = pickHints([link('from above', 50, 9, 20, 10)], view);
  assert.deepEqual(h.at, { x: 1, y: 10 });
});

test('keyLetter reads the letter on any layout', () => {
  for (const [e, want] of [
    [{ key: 'a', code: 'KeyA' }, 'a'],
    [{ key: 'A', code: 'KeyA', shiftKey: true }, 'a'],
    [{ key: 'ф', code: 'KeyA' }, 'a'], // Cyrillic layout: the physical key
    [{ key: '1', code: 'Digit1' }, ''],
    [{ key: 'Enter', code: 'Enter' }, ''],
  ]) assert.equal(keyLetter(e), want, JSON.stringify(e));
});

test('hintKey: click, ⇧ copy, two-letter prefix, Esc and pass-through', () => {
  const one = pickHints([link('x', 1, 10, 5, 10), link('y', 1, 11, 5, 11)], view);
  const two = pickHints(Array.from({ length: 30 }, (_, i) => link('l' + i, 1, 10 + i, 3, 10 + i)), view);
  const k = (key, mods = {}) => ({ key, code: /^[a-z]$/i.test(key) ? 'Key' + key.toUpperCase() : key, ...mods });
  const cases = [
    ['letter clicks', one, '', k('s'), { type: 'run', id: 'y', copy: false }],
    ['⇧ copies', one, '', k('S', { shiftKey: true }), { type: 'run', id: 'y', copy: true }],
    ['unknown letter is ignored', one, '', k('z'), { type: 'ignore' }],
    ['Shift alone is ignored', one, '', k('Shift', { shiftKey: true }), { type: 'ignore' }],
    ['Esc leaves', one, '', k('Escape'), { type: 'exit' }],
    ['Enter leaves (never reaches the shell)', one, '', k('Enter'), { type: 'exit' }],
    ['⌘ chord passes to the page', one, '', k('k', { metaKey: true }), { type: 'pass' }],
    ['Ctrl chord passes', one, '', k('c', { ctrlKey: true }), { type: 'pass' }],
    ['first of two letters', two, '', k('a'), { type: 'typed', typed: 'a' }],
    ['second letter runs', two, 'a', k('s'), { type: 'run', id: 'l1', copy: false }],
    ['Backspace drops a letter', two, 'a', k('Backspace'), { type: 'typed', typed: '' }],
  ];
  for (const [name, hints, typed, e, want] of cases) {
    const got = hintKey(e, hints, typed);
    const flat = got.type === 'run' ? { type: 'run', id: got.hint.link.id, copy: got.copy } : got;
    assert.deepEqual(flat, want, name);
  }
});
