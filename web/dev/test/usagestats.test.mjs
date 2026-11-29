import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  totalOf, usageIndicatorText, usageIndicatorTitle, formatCost, todayOf,
  dayBars, rankRows, pricingNote, pricingAction, pricingRows, pricingPayload, blankPricingRow,
  coverageText, freshOf, metricOf, cacheHitPercent, panelDays, emptyUsage,
} from '../../js/usagestats-model.js';

const bucket = (input, output, cacheRead, cacheWrite, requests = 1, extra = {}) => ({
  input, output, cacheRead, cacheWrite, requests,
  total: input + output + cacheRead + cacheWrite, ...extra,
});

test('totalOf prefers the server total and falls back to the four counters', () => {
  assert.equal(totalOf(bucket(1, 2, 3, 4)), 10);
  assert.equal(totalOf({ input: 1, output: 2, cacheRead: 3, cacheWrite: 4 }), 10);
  assert.equal(totalOf(null), 0);
});

test('status-bar text distinguishes unknown, zero and a real figure', () => {
  assert.equal(usageIndicatorText(null), '今日 …');
  assert.equal(usageIndicatorText({ scanning: true, totals: bucket(0, 0, 0, 0, 0) }), '今日 …');
  assert.equal(usageIndicatorText({ scanning: false, today: bucket(0, 0, 0, 0, 0) }), '今日 0');
  // 默认口径含缓存读：1000+500+3000+2000=6500；3000 / 6000 of the prompt.
  assert.equal(usageIndicatorText({ scanning: false, today: bucket(1000, 500, 3000, 2000, 1) }), '今日 6500 · 缓存 50%');
  assert.equal(usageIndicatorText({ scanning: false, today: bucket(2500, 800, 3500, 2000, 2) }), '今日 8800 · 缓存 44%');
});

test('US-03: a cache-heavy day reads as its real spend plus the cache share', () => {
  // The 11-05 kiro day: input 0, cache reads 17.1亿, cache writes 7555万, output 302万.
  const day = bucket(0, 3_025_421, 1_713_429_520, 75_554_760, 9066);
  const text = usageIndicatorText({ scanning: false, today: day });
  assert.equal(text, '今日 17.9亿 · 缓存 96%');
  // 含缓存读的总量在缓存重的日子达到亿级，中文「万/亿」是预期单位；只禁用英文 M/MB/G。
  assert.doesNotMatch(text, /MB|GB|[0-9]M\b|[0-9]G\b/);
  // Input alone would claim 100%: the prompt includes the cache writes.
  assert.equal(cacheHitPercent(bucket(0, 0, 100, 0)), 100);
  assert.equal(cacheHitPercent(bucket(0, 0, 0, 0)), null);
});

test('indicator title names both figures, the counters, the hit share and an estimate', () => {
  const summary = { scanning: false, today: bucket(1000, 500, 3000, 2000, 1, { cost: 0.0189 }), pricing: { currency: 'USD' } };
  const title = usageIndicatorTitle(summary);
  assert.match(title, /今日 Token 6500（未缓存输入 \+ 输出 \+ 缓存读 \+ 缓存写，含缓存读）· 1 次请求/);
  assert.match(title, /不含缓存读的实际新消耗 3500/);
  assert.match(title, /未缓存输入 1000 · 输出 500 · 缓存读 3000 · 缓存写 2000/);
  assert.match(title, /缓存命中 50%/);
  assert.match(title, /估算花费 \$0\.019/);
});

test('freshOf leaves cache reads out; metricOf switches to the four-counter total', () => {
  assert.equal(freshOf(bucket(1, 2, 300, 4)), 7);
  assert.equal(metricOf(bucket(1, 2, 300, 4)), 7);
  assert.equal(metricOf(bucket(1, 2, 300, 4), true), 307);
  assert.equal(freshOf(null), 0);
});

test('formatCost uses the configured unit and enough precision', () => {
  assert.equal(formatCost(0.02165, 'USD'), '$0.022');
  assert.equal(formatCost(1.2, 'USD'), '$1.20');
  assert.equal(formatCost(12.5, 'CNY'), 'CNY 12.50');
  assert.equal(formatCost(0, 'USD'), '$0.00');
  assert.equal(formatCost(NaN), '');
});

test('dayBars scales the tallest day to 100% and keeps zero days at baseline', () => {
  const bars = dayBars({ daily: [
    { date: '2026-10-27', ...bucket(0, 0, 0, 0, 0) },
    { date: '2026-11-02', ...bucket(100, 100, 0, 0, 2) },
  ] });
  assert.equal(bars.length, 2);
  assert.equal(bars[0].height, 2);
  assert.equal(bars[1].height, 100);
  assert.equal(bars[1].label, '11-02');
  assert.equal(bars[1].tokens, '200');
});

test('US-10: 30-day bars label every fifth day back from today; the range choice is validated', () => {
  const daily = Array.from({ length: 30 }, (_, i) => ({ date: `2026-10-${String(i + 1).padStart(2, '0')}`, ...bucket(1, 0, 0, 0) }));
  const labels = dayBars({ daily }).filter((b) => b.label).map((b) => b.label);
  assert.deepEqual(labels, ['10-05', '10-10', '10-15', '10-20', '10-25', '10-30']);
  assert.deepEqual([1, 7, 30, 31, 'x', undefined].map(panelDays), [1, 7, 30, 7, 7, 7]);
});

test('dayBars scale by the shown figure', () => {
  const daily = [
    { date: '2026-11-01', ...bucket(100, 0, 0, 0) },
    { date: '2026-11-02', ...bucket(10, 0, 900, 0) },
  ];
  assert.deepEqual(dayBars({ daily }).map((b) => b.height), [100, 10]);
  assert.deepEqual(dayBars({ daily }, true).map((b) => b.height), [11, 100]);
});

test('rankRows limits to five and computes relative bars', () => {
  const rows = Array.from({ length: 7 }, (_, i) => ({ name: 'm' + i, ...bucket(10 * (7 - i), 0, 0, 0, 1) }));
  const out = rankRows(rows);
  assert.equal(out.length, 5);
  assert.equal(out[0].name, 'm0');
  assert.equal(out[0].share, 100);
  assert.equal(out[1].share, 86);
});

test('US-03: rankings order by the shown figure, not the server total', () => {
  // The server orders by the four-counter total: deepseek first on cache reads.
  const rows = [
    { name: 'deepseek', ...bucket(100, 10, 10_000, 0) },
    { name: 'opus', ...bucket(0, 300, 1_000, 500) },
  ];
  assert.deepEqual(rankRows(rows).map((r) => [r.name, r.total, r.share]), [['opus', 800, 100], ['deepseek', 110, 14]]);
  assert.deepEqual(rankRows(rows, 5, true).map((r) => [r.name, r.total]), [['deepseek', 10_110], ['opus', 1_800]]);
});

test('rankRows keeps the server row (declared, run) and shows all rows on demand', () => {
  const rows = Array.from({ length: 7 }, (_, i) => ({ name: 'r' + i, run: 'run-' + i, declared: i === 0, ...bucket(10 - i, 0, 0, 0) }));
  const all = rankRows(rows, Infinity);
  assert.equal(all.length, 7);
  assert.equal(all[0].row.run, 'run-0');
  assert.equal(all[0].row.declared, true);
});

test('pricing and coverage notes report missing configuration honestly', () => {
  assert.equal(pricingNote({ pricing: { configured: false } }), '未配置价格表，仅显示 token。');
  assert.equal(pricingNote({ pricing: { configured: true, unpricedModels: ['x', 'y'] } }), '金额按你填的单价估算。');
  assert.deepEqual(pricingAction({ pricing: { configured: false } }).label, '填写价格');
  assert.equal(pricingAction({ pricing: { configured: false, unpricedModels: ['a', 'b'] } }).label, '未定价模型 2 个');
  assert.deepEqual(pricingAction({ pricing: { configured: true, unpricedModels: ['x', 'y'] } }).label, '未定价模型 2 个');
  assert.deepEqual(pricingAction({ pricing: { configured: true } }).label, '编辑价格表');
  for (const configured of [false, true]) {
    const missing = { pricing: { configured, unpricedModels: ['', '未知', 'unknown'] } };
    assert.equal(pricingAction(missing).label, '未定价模型 3 个');
    assert.match(pricingAction(missing).title, /未记录模型（原生模型 ID 为空）、未知、unknown/);
    assert.match(pricingNote(missing), /未记录模型.*无法填写价格.*检查原生调用记录/);
    assert.doesNotMatch(pricingNote({ pricing: { configured, unpricedModels: ['未知'] } }), /未记录模型/);
  }
  assert.match(coverageText({ coverage: { sources: [{ files: 2 }, { files: 3 }] } }), /2 个原生目录中的 5 个 transcript/);
  assert.match(coverageText({}), /没有可读取/);
});

test('pricingRows lists saved prices, then the unpriced models with usage', () => {
  const table = { pricing: {
    'gpt-5-codex': { input: 1, output: 4, cache_read: 0.1 },
    'claude-sonnet-4-5': { input: 3, output: 15, cache_read: 0.3, cache_write: 0 },
  } };
  const summary = { pricing: { configured: true, unpricedModels: ['vendor/x'] }, byModel: [] };
  assert.deepEqual(pricingRows(table, summary).map((r) => [r.model, r.input, r.output, r.cacheRead, r.cacheWrite, r.saved]), [
    ['claude-sonnet-4-5', '3', '15', '0.3', '0', true],
    ['gpt-5-codex', '1', '4', '0.1', '', true],
    ['vendor/x', '', '', '', '', false],
  ]);
  // The summary reports raw unpriced IDs even without a configured table.
  assert.deepEqual(pricingRows({ pricing: {} }, { pricing: { configured: false, unpricedModels: ['a', 'b'] }, byModel: [{ name: 'a' }, { name: 'b' }] }).map((r) => r.model), ['a', 'b']);
  assert.deepEqual(pricingRows(null, null), [blankPricingRow()]);
  assert.deepEqual(pricingRows(table, { pricing: { configured: true }, byModel: [{ name: 'claude-sonnet-4-5-20250929' }] }).map((r) => r.model),
    ['claude-sonnet-4-5', 'gpt-5-codex'], 'a priced version suffix must not become another unpriced row');
  const raw = `model:vendor/a+b &=?%#"' /中文`;
  for (const configured of [false, true]) {
    const empty = { pricing: { configured, unpricedModels: [''] }, byModel: [{ name: '未知' }] };
    assert.deepEqual(pricingRows(null, empty), [blankPricingRow()], 'empty ID cannot propose a literal 未知 price');
    const missing = { pricing: { configured, unpricedModels: ['', '未知', 'unknown', raw] },
      byModel: [{ name: '未知' }, { name: 'display label that is not a model ID' }] };
    const rows = pricingRows({ pricing: { saved: { input: 1 } } }, missing);
    assert.deepEqual(rows.map((r) => r.model), ['saved', '未知', 'unknown', raw]);
    assert.ok(rows.slice(1).every((r) => !r.saved && r.input === '' && r.output === '' && r.cacheRead === '' && r.cacheWrite === ''));
    assert.deepEqual(Object.keys(pricingPayload(rows, 'USD').pricing), ['saved'], 'opening a hint never invents a price');
    rows[1].input = '2';
    assert.equal(pricingPayload(rows, 'USD').pricing['未知'].input, 2, 'explicit input edits the literal ID only');
    assert.equal(Object.hasOwn(pricingPayload(rows, 'USD').pricing, ''), false);
  }
});

test('pricingPayload skips blank new rows, counts saved blanks as 0 and validates', () => {
  const payload = pricingPayload([
    { model: ' a ', input: '1', output: '2', cacheRead: '', cacheWrite: '0.5', saved: false },
    { model: 'saved', input: '', output: '', cacheRead: '', cacheWrite: '', saved: true },
    blankPricingRow(),
  ], ' CNY ');
  assert.deepEqual(JSON.parse(JSON.stringify(payload)), {
    currency: 'CNY',
    pricing: {
      a: { input: 1, output: 2, cache_read: 0, cache_write: 0.5 },
      saved: { input: 0, output: 0, cache_read: 0, cache_write: 0 },
    },
  });
  assert.throws(() => pricingPayload([{ model: 'm', input: '-1' }], 'USD'), /单价必须是 0 或正数/);
  assert.throws(() => pricingPayload([{ model: 'm', input: 'abc' }], 'USD'), /单价必须是 0 或正数/);
  assert.throws(() => pricingPayload([{ model: '', input: '1' }], 'USD'), /没填模型名/);
  assert.throws(() => pricingPayload([{ model: 'm', input: '1' }, { model: 'm', input: '2' }], 'USD'), /重复/);
  assert.equal(JSON.parse(JSON.stringify(pricingPayload([{ model: '__proto__', input: '1' }], 'USD'))).pricing.__proto__.input, 1,
    'model names are data, including JavaScript property names');
});

test('todayOf falls back to the last daily row', () => {
  const today = bucket(1, 1, 0, 0, 1);
  assert.equal(todayOf({ daily: [{ ...bucket(0, 0, 0, 0, 0) }, today] }).total, 2);
});

// FT143-03: an 按 Agent row shows loomd's same-name suffix after the name.
test('rankRows: a run with a nameTag reads name · tag', () => {
  const rows = rankRows([{ name: 'fix-card', nameTag: 'dscc · 07:41', total: 2 }, { name: 'fix-card', nameTag: 'codex · 07:41', total: 1 }, { name: 'gw_ban', total: 1 }], 5);
  assert.deepEqual(rows.map((r) => r.name), ['fix-card · dscc · 07:41', 'fix-card · codex · 07:41', 'gw_ban']);
});

test('WOW-08: only a finished scan with no token in the range is the empty state, and it says why', () => {
  const zero = bucket(0, 0, 0, 0, 0);
  const claude = { home: '/h/.claude', engine: 'claude', label: 'Claude Code' };
  const sum = (extra) => ({ scanning: false, days: 7, totals: zero, ...extra });
  for (const [name, s] of [
    ['no answer', null],
    ['scanning', sum({ scanning: true })],
    ['tokens in range', sum({ totals: bucket(0, 1, 0, 0, 1) })],
    ['requests without tokens', sum({ totals: bucket(0, 0, 0, 0, 2) })],
    ['no totals (old server)', { scanning: false, days: 7 }],
  ]) assert.equal(emptyUsage(s), null, name);
  for (const [name, s, title, reason] of [
    ['no directory', sum({}), '近 7 天还没有读到 Token 记录', /没有找到可读取的原生 transcript 目录/],
    ['directory without files', sum({ coverage: { sources: [{ ...claude, files: 0 }] } }), '近 7 天还没有读到 Token 记录', /^找过下面的目录，里面还没有 transcript。$/],
    ['files, none today', sum({ days: 1, coverage: { sources: [{ ...claude, files: 2 }, { home: '/h/.codex', engine: 'codex', files: 1 }] } }), '今天还没有读到 Token 记录', /^找过下面的目录，共 3 个 transcript，今天没有调用记录。$/],
  ]) {
    const e = emptyUsage(s);
    assert.equal(e.title, title, name);
    assert.match(e.reason, reason, name);
  }
  const u = [{ name: 'Gemini CC', reason: '未声明 native_home' }];
  const e = emptyUsage(sum({ coverage: { sources: [{ home: '/h/.codex', engine: 'codex', files: 1 }], uncovered: u } }));
  assert.deepEqual(e.sources, [{ label: 'codex', home: '/h/.codex', files: 1 }]);
  assert.deepEqual(e.uncovered, u);
});
