// FT5-01 away summary model: which cards count, the label, presence steps.
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { awaySummary, changedSince, awayLabel, presenceStep, AWAY_FOR } from '../../js/away-model.js';

const LEFT = Date.parse('2026-11-05T09:00:00Z');
const at = (min) => new Date(LEFT + min * 60000).toISOString();

test('only done, error and waiting cards whose state started after leaving count', () => {
  const list = [
    { run: 'd1', state: 'done', stateStartedAt: at(10) },
    { run: 'd2', state: 'done', stateStartedAt: at(50) },
    { run: 'e', state: 'error', stateStartedAt: at(30) },
    { run: 'w', state: 'waiting', stateStartedAt: at(40) },
    { run: 'old-wait', state: 'waiting', stateStartedAt: at(-5) },  // already waiting before leaving
    { run: 'edge', state: 'error', stateStartedAt: at(0) },         // the leaving moment itself
    { run: 'esc', state: 'done', interrupted: true, stateStartedAt: at(20) }, // the user's own Esc
    { run: 'busy', state: 'working', stateStartedAt: at(20) },
    { run: 'zero', state: 'done', stateStartedAt: '0001-01-01T00:00:00Z' },  // Go zero time: idle
  ];
  assert.deepEqual(awaySummary(list, LEFT), { done: 2, error: 1, waiting: 1, total: 4 });
  assert.deepEqual(awaySummary(undefined, LEFT), { done: 0, error: 0, waiting: 0, total: 0 });
  assert.deepEqual(list.filter((a) => changedSince(a, LEFT, 'done')).map((a) => a.run), ['d1', 'd2']);
  assert.deepEqual(list.filter((a) => changedSince(a, LEFT)).map((a) => a.run), ['d1', 'd2', 'e', 'w']);
});

test('the away label is minutes under an hour, then hours and minutes', () => {
  for (const [min, want] of [[0, '不到 1 分钟'], [1, '1 分钟'], [25, '25 分钟'], [59, '59 分钟'], [60, '1 小时'], [72, '1 小时 12 分'], [600, '10 小时']]) {
    assert.equal(awayLabel(min * 60000 + 59000), want, `${min} min`);
  }
});

test('leaving keeps the first moment; only a return after 20 minutes offers a summary', () => {
  const cases = [
    // [leftAt, here, now] -> [leftAt, since]
    [[0, true, 1000], [0, 0]],                          // here and never left
    [[0, false, 1000], [1000, 0]],                      // leaves
    [[1000, false, 5000], [1000, 0]],                   // hidden after blur: still the first moment
    [[1000, true, 1000 + AWAY_FOR - 1], [0, 0]],        // back too soon
    [[1000, true, 1000 + AWAY_FOR], [0, 1000]],         // back after exactly 20 minutes
  ];
  for (const [[leftAt, here, now], [wantLeft, wantSince]] of cases) {
    assert.deepEqual(presenceStep(leftAt, here, now), { leftAt: wantLeft, since: wantSince }, JSON.stringify([leftAt, here, now]));
  }
});
