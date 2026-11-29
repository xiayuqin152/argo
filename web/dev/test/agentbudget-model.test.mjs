// node --test web/dev/test/ - budget guard formatting and validation.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  budgetOf, budgetRows, budgetRatio, budgetChip, chipTitle, budgetSummary, thresholdInput,
  parseThreshold, budgetFromInputs, noticeActions, budgetNoticeKey,
  costLine, budgetHints, budgetSavedText,
} from '../../js/agentbudget-model.js';

const view = {
  minutes: 30, tokens: 1000000, cost: 2, currency: 'USD', since: '2026-11-10T08:00:00Z',
  elapsedSeconds: 15 * 60, tokensUsed: 400000, tokensTotal: 900000, tokensKnown: true,
  costUsed: 0.5, costKnown: true, model: 'claude-sonnet-4-5', exceeded: [], notified: [],
};

test('budgetOf needs one positive threshold', () => {
  assert.equal(budgetOf(null), null);
  assert.equal(budgetOf({ budget: { minutes: 0, tokens: 0, cost: 0 } }), null);
  assert.equal(budgetOf({ budget: { minutes: -1 } }), null);
  assert.equal(budgetOf({ budget: view }), view);
});

test('budgetRows shows each threshold with its own measured share', () => {
  const rows = budgetRows(view);
  assert.deepEqual(rows.map((r) => r.kind), ['minutes', 'tokens', 'cost']);
  assert.equal(rows[0].pct, 0.5);
  assert.equal(rows[0].usedText, '15 分');
  assert.equal(rows[1].pct, 0.4);
  assert.equal(rows[1].limitText, '100万');
  assert.equal(rows[2].pct, 0.25);
  assert.equal(rows[2].usedText, '$0.500');
  // Unknown live token usage stays unknown rather than 0%.
  const unknown = budgetRows({ tokens: 1000, tokensKnown: false });
  assert.equal(unknown[0].pct, null);
  assert.equal(unknown[0].usedText, '—');
  assert.equal(budgetRatio({ tokens: 1000, tokensKnown: false }), null);
  // The closest threshold drives the chip.
  assert.equal(budgetRatio(view), 0.5);
});

test('budgetChip names the closest share and warns only when over', () => {
  assert.equal(budgetChip(view).text, '预算 50%');
  assert.equal(budgetChip(view).warn, false);
  const over = budgetChip({ ...view, exceeded: ['minutes'] });
  assert.equal(over.text, '预算超了');
  assert.equal(over.warn, true);
  assert.equal(budgetChip({ minutes: 30, elapsedSeconds: 0 }).text, '预算 0%');
  assert.match(chipTitle({ ...view, tokensKnown: true, notice: { text: '已运行 31 分钟，超过 30 分钟预算' } }), /已运行/);
  assert.match(chipTitle(view), /含缓存读共 90万 Token/);
});

test('budgetSummary is the menu row subtitle', () => {
  assert.equal(budgetSummary(null), '不设置');
  assert.equal(budgetSummary(view), '30 分钟 · 100万 Token · $2.00');
  assert.equal(budgetSummary({ tokens: 5000000 }), '500万 Token');
});

test('parseThreshold accepts units and rejects nonsense', () => {
  assert.deepEqual(parseThreshold('minutes', ''), { value: 0 });
  assert.deepEqual(parseThreshold('minutes', '30'), { value: 30 });
  assert.deepEqual(parseThreshold('tokens', '500万'), { value: 5000000 });
  assert.deepEqual(parseThreshold('tokens', '1.2亿'), { value: 120000000 });
  assert.deepEqual(parseThreshold('cost', '2.5'), { value: 2.5 });
  assert.equal(parseThreshold('minutes', '2.5').error, '要填整数');
  assert.equal(parseThreshold('minutes', '-1').error, '要填非负整数');
  assert.equal(parseThreshold('cost', 'abc').error, '费用要填数字（可带小数）');
});

test('budgetFromInputs validates the whole form', () => {
  assert.deepEqual(budgetFromInputs({ minutes: '30', tokens: '500万', cost: '' }).budget, { minutes: 30, tokens: 5000000, cost: 0 });
  assert.deepEqual(budgetFromInputs({ minutes: '', tokens: '', cost: '' }).budget, { minutes: 0, tokens: 0, cost: 0 });
  assert.equal(budgetFromInputs({ minutes: '525601' }).error, '时间预算最多 525600 分钟（一年）');
  assert.equal(thresholdInput(0), '');
  assert.equal(thresholdInput(30), '30');
});

test('notice actions follow the run state and the identity is stable', () => {
  assert.equal(noticeActions({ state: 'working' }).interrupt.disabled, false);
  assert.equal(noticeActions({ state: 'done' }).interrupt.disabled, true);
  assert.equal(budgetNoticeKey({ notice: { kind: 'minutes', at: '2026-11-10T08:30:00Z' } }), 'minutes@2026-11-10T08:30:00Z');
  assert.equal(budgetNoticeKey({}), null);
});

test('an unknown cost names the reason the panel cannot estimate it', () => {
  assert.equal(costLine(view), '估算 $0.500');
  assert.match(costLine({ ...view, costKnown: false, costUsed: null, costUnknown: 'noTokens' }), /没有实时累计 Token/);
  assert.match(costLine({ costKnown: false, costUnknown: 'noPrice' }), /没有配置价格/);
  assert.match(costLine({ costKnown: false, costUnknown: 'noModel' }), /还不知道使用的模型/);
  assert.match(costLine({ costKnown: false, costUnknown: 'noPriceTable' }), /没有配置价格表/);
  assert.match(costLine({ costKnown: false }), /费用无法估算/);
});

test('without live tokens only the time budget can fire, and a cost threshold says so', () => {
  const noTokens = { ...view, tokensTotal: 400000, tokensKnown: false, costKnown: false, costUsed: null, costUnknown: 'noTokens' };
  const hints = budgetHints(noTokens);
  assert.equal(hints.length, 1);
  assert.match(hints[0], /Token 和费用预算都不会触发，只有时间预算可用/);
  // Live tokens but no price: only cost is out, Token and time still work.
  const noPrice = { ...view, tokensTotal: 400000, costKnown: false, costUsed: null, costUnknown: 'noPrice' };
  assert.equal(budgetHints(noPrice).length, 1);
  assert.match(budgetHints(noPrice)[0], /没有配置价格.*费用预算不会触发.*Token 和时间预算可用/);
  // Without a cost threshold there is nothing to warn about.
  assert.deepEqual(budgetHints({ ...noPrice, cost: 0, tokensTotal: 400000 }), []);
  assert.match(budgetSavedText({ cost: 2 }, noPrice), /费用阈值不会触发/);
  assert.equal(budgetSavedText({ cost: 2 }, view), '预算提醒：$2.00');
  assert.equal(budgetSavedText({ minutes: 30 }, null), '预算提醒：30 分钟');
  // A run with no budget yet has no budget view, but its card still knows
  // there are no live token counters: the first cost threshold warns too.
  assert.match(budgetSavedText({ cost: 2 }, null, { usage: {} }), /没有实时累计 Token.*费用阈值不会触发/);
  assert.match(budgetSavedText({ cost: 2 }, null, { usage: { telemetry: null } }), /没有实时累计 Token/);
  assert.equal(budgetSavedText({ cost: 2 }, null, { usage: { telemetry: { requests: 1 } } }), '预算提醒：$2.00');
});
