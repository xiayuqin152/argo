// node --test web/dev/test/ — ⌘1…⌘9 pick a tab of the current context
// (FT58-04): ⌘1–⌘8 the Nth, ⌘9 the last, like Chrome, Orca and iTerm.
import test from 'node:test';
import assert from 'node:assert/strict';
import { tabIndexForDigit, digitForTab } from '../../js/tabkeys-model.js';

test('tabIndexForDigit: ⌘1–⌘8 the Nth tab, ⌘9 the last, nothing past the end', () => {
  for (const [n, count, want] of [
    [1, 3, 0], [3, 3, 2], [4, 3, -1], [8, 12, 7],
    [9, 3, 2], [9, 9, 8], [9, 12, 11], [9, 0, -1], [1, 0, -1],
  ]) assert.equal(tabIndexForDigit(n, count), want, `⌘${n} of ${count}`);
});

test('digitForTab: the hint each tab shows; the last of more than 8 shows ⌘9', () => {
  assert.deepEqual([0, 1, 2].map((i) => digitForTab(i, 3)), [1, 2, 3]);
  assert.deepEqual([7, 8, 10, 11].map((i) => digitForTab(i, 12)), [8, null, null, 9]);
  assert.equal(digitForTab(8, 9), 9);
});
