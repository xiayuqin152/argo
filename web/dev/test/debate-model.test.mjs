import test from 'node:test';
import assert from 'node:assert/strict';
import { DEFAULTS, configValues, authorRef, latestFor, progressText, tokenText } from '../../js/debate-model.js';

test('debate settings preserve all per-start overrides and reject unusable limits', () => {
  assert.deepEqual(configValues(DEFAULTS), { maxRounds: 3, quietRounds: 1, argueSuggestions: false, tokenBudget: 0 });
  assert.deepEqual(configValues({ maxRounds: '2', quietRounds: '3', argueSuggestions: true, tokenBudget: '12000' }), { maxRounds: 2, quietRounds: 3, argueSuggestions: true, tokenBudget: 12000 });
  assert.equal(configValues({ ...DEFAULTS, tokenBudget: '' }).tokenBudget, 0);
  for (const patch of [{ maxRounds: 0 }, { maxRounds: 2.5 }, { quietRounds: 0 }, { quietRounds: 'x' }, { tokenBudget: 999 }, { tokenBudget: -1 }, { tokenBudget: 1000000001 }]) assert.throws(() => configValues({ ...DEFAULTS, ...patch }));
});
test('managed and hand-started authors use their actual terminal identity', () => {
  assert.deepEqual(authorRef({ agent: { run: 'r1' }, id: 't1' }), { run: 'r1' });
  assert.deepEqual(authorRef({ id: 't2' }), { terminal: 't2' });
  const first = { author: { terminal: 'a' }, reviewer: { terminal: 'b' } };
  const last = { author: { terminal: 'a' }, reviewer: { terminal: 'c' } };
  assert.equal(latestFor([first, last], 'a'), last);
  assert.equal(latestFor([first, last], 'b'), first);
  assert.equal(latestFor([first], 'other'), undefined);
});
test('status bar exposes round, turn and combined usage with budget ratio', () => {
  const d = { status: 'running', round: 2, turn: 'reviewer', config: { ...DEFAULTS, tokenBudget: 10000 }, tokensTotal: 2500 };
  assert.equal(progressText(d), '运行中 · 第 2/3 轮 · 轮到审阅方');
  assert.match(tokenText(d), /2,500 \/ 10,000（25%）/);
  assert.doesNotMatch(progressText({ ...d, status: 'stopped' }), /轮到/);
  assert.equal(tokenText({ ...d, config: DEFAULTS, tokensTotal: 0 }), 'token 0');
});
