// v1.22 Agent usage card and 卡住检测 formatting (node --test web/dev/test/).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import {
  formatTokens, usagePercent, usageMetrics, usageText, loopNudge, loopRecent, usageTooltip, usageHead, elapsed, busyText, stuckText, stuckLabel, isStuck, STUCK_AFTER_SECONDS, STUCK_GRACE_SECONDS, clock,
  AUTO_RESUME_DEFAULT, resumeRefusal, errorIdentity, memberResumeCard, limitResetText, limitText, dayClock, cacheChip, nextCacheChange, CACHE_COLD_FOR, fallbackText,
  quotaNote, quotaResetAt,
  patrolOf, patrolText, nextPatrolChange, coldSend, nextColdSend, recacheNote, consumptionRows,
  UNKNOWN_WINDOW_SOURCE, UNKNOWN_WINDOW_NOTE, UNKNOWN_WINDOW_WARN_TOKENS, UNKNOWN_WINDOW_BAD_TOKENS,
} from '../../js/usage.js';
import { setUserZone, userZone } from '../../js/time-text.js';

const NOW = Date.UTC(2026, 9, 31, 12, 0, 0);
const ago = (seconds) => new Date(NOW - seconds * 1000).toISOString();

test('quota reset uses local time, tomorrow across midnight, and hover below 100%', () => {
  const now = new Date(2026, 10, 3, 23, 40).getTime();
  const limit = { percent: 100, resetsAt: new Date(2026, 10, 4, 0, 5).toISOString() };
  assert.equal(limitResetText(limit, now), '明天 00:05 重置');
  assert.equal(limitText(limit, { now }), '100% · 明天 00:05 重置');
  limit.percent = 99.6;
  assert.equal(limitText(limit, { now }), '100%', 'rounded percent does not imply exhaustion');
  limit.percent = 75;
  assert.equal(limitText(limit, { now }), '75%');
  assert.equal(limitText(limit, { now, tooltip: true }), '75% · 明天 00:05 重置');
  limit.resetsAt = new Date(2026, 10, 3, 23, 59).toISOString();
  assert.equal(limitResetText(limit, now), '23:59 重置');
  limit.resetsAt = new Date(2026, 10, 9, 8, 3).toISOString();
  assert.equal(limitResetText(limit, now), '11 月 9 日 08:03 重置');
  for (const resetsAt of [undefined, '', 'not-a-date']) {
    assert.equal(limitText({ percent: 100, resetsAt }, { now }), '100%');
  }
  assert.equal(limitText(null, { now }), '—');
  assert.match(usageTooltip({ limits: [{ percent: 75, kind: 'five_hour', resetsAt: limit.resetsAt }] }), /重置/);
});

test('token counts use Chinese magnitudes and never look like bytes', () => {
  assert.equal(formatTokens(950), '950');
  assert.equal(formatTokens(9_999), '9999');
  assert.equal(formatTokens(10_000), '1万');
  assert.equal(formatTokens(12_000), '1.2万');
  assert.equal(formatTokens(152_000), '15.2万');
  assert.equal(formatTokens(1_240_000), '124万');
  assert.equal(formatTokens(99_999_999), '1亿', 'rounding up across 万/亿 is shown as 亿');
  assert.equal(formatTokens(100_000_000), '1亿');
  assert.equal(formatTokens(2_853_200_000), '28.5亿');
  assert.equal(formatTokens(10_000_000_000), '100亿');
  assert.equal(formatTokens(0), null);
  assert.equal(formatTokens(-1), null);
  assert.equal(formatTokens(NaN), null);
  assert.equal(formatTokens(Infinity), null);
  assert.equal(usagePercent({ context: 80, window: 100 }), 80);
  assert.equal(usagePercent({ percent: 81, context: 81, window: 100 }), 81);
  assert.equal(usagePercent({ context: 10 }), null);
});

test('usage fields: missing data is a placeholder, never a fake zero', () => {
  const m = usageMetrics({
    context: 152_000, window: 200_000, percent: 76, compactions: 2,
    cache: { hitRatio: 0.82, warm: true }, limits: [{ kind: 'five_hour', percent: 84 }],
  });
  assert.deepEqual([m.context, m.window, m.percent, m.compactions, m.cacheHit, m.fiveHour], ['15.2万', '20万', 76, 2, 82, 84]);
  assert.equal(m.contextWarn, false);
  assert.equal(m.fiveHourWarn, true);

  const empty = usageMetrics({});
  assert.equal(empty.percent, null);
  assert.equal(empty.context, null);
  assert.equal(empty.compactions, null, 'missing compactions must stay unknown');
  assert.equal(empty.cacheHit, null);
  assert.equal(empty.fiveHour, null);
  assert.equal(empty.consumption, null);
  assert.equal(usageText({}), '上下文占用 — · 压缩 — 次 · 缓存命中 — · 5 小时额度 —');
});

test('compactions: known zero remains zero, invalid values stay unknown', () => {
  assert.equal(usageMetrics({ compactions: 0 }).compactions, 0);
  assert.equal(usageMetrics({ compactions: 3 }).compactions, 3);
  for (const bad of [undefined, null, NaN, Infinity, -1, '2', {}]) {
    assert.equal(usageMetrics({ compactions: bad }).compactions, null, `compactions=${String(bad)}`);
  }
  // A percentage without reported token counts still uses the unknown dash.
  assert.match(usageText({ percent: 4 }), /上下文占用 —\/—（4%）/);
  assert.doesNotMatch(usageText({ percent: 4 }), /\?/);
  assert.match(usageTooltip({ percent: 4 }), /上下文占用：— \/ —（4%）/);
  assert.doesNotMatch(usageTooltip({ percent: 4 }), /\?/);
  assert.equal(usageMetrics(undefined).compactions, null);
  assert.match(usageText({ compactions: 0 }), /压缩 0 次/);
  assert.match(usageText({}), /压缩 — 次/);
});

test('usage tooltip separates context occupancy from accumulated consumption', () => {
  const u = {
    context: 43_000, window: 1_000_000, percent: 4, compactions: 0,
    telemetry: { requests: 12, inputTokens: 1_200_000, outputTokens: 0, cacheReadTokens: 500_000, cacheCreationTokens: 20_000 },
    cache: { hitRatio: 0.8, warm: true }, limits: [{ kind: 'five_hour', percent: 5 }],
  };
  const m = usageMetrics(u);
  assert.deepEqual(m.consumption, { requests: 12, input: 1_200_000, output: 0, cacheRead: 500_000, cacheCreation: 20_000 });
  const text = usageTooltip(u);
  assert.match(text, /上下文占用：4\.3万 \/ 100万（4%）/);
  // Fresh input and output on one line; the cache reads and writes on their
  // own lines with what they are, never folded into the input.
  assert.match(text, /累计消耗（整个会话，不是当前上下文占用）：未缓存输入 120万 · 输出 0$/m);
  assert.match(text, /^缓存读：50万 · 12 次请求（每次请求都会重复读入已有上下文，这里是各次累计，不是新增内容；单价远低于输入）$/m);
  assert.match(text, /^缓存写：2万（首次写入缓存的内容，单价略高于输入）$/m);
  assert.match(text, /压缩：0 次/);
  // No telemetry: cumulative consumption is unknown, not zero.
  const unknown = usageTooltip({ compactions: 0 });
  assert.match(unknown, /累计消耗（整个会话，不是当前上下文占用）：—/);
  assert.match(unknown, /压缩：0 次/);
});

// The user's real Codex session at the time of the 「哪有 1 亿 token」 question:
// 283.7万 fresh input, 21.5万 output, about 1亿 cache reads over 514 requests.
test('cumulative rows name fresh input, output and cache reads apart, in plain words', () => {
  const codex = { source: 'codex', context: 73_898, window: 475_000, telemetry: { requests: 514, inputTokens: 2_836_830, outputTokens: 214_600, cacheReadTokens: 104_414_592, cacheCreationTokens: 0 } };
  const rows = consumptionRows(usageMetrics(codex));
  assert.deepEqual(rows.map((r) => [r.label, r.value]), [['未缓存输入', '283.7万'], ['输出', '21.5万'], ['缓存读', '1亿 · 514 次请求']]);
  assert.match(rows[2].note, /每次请求都会重复读入已有上下文/);
  assert.match(rows[2].note, /单价远低于输入/);
  // Claude reports cache writes too; Codex's zero is not listed.
  assert.equal(consumptionRows(usageMetrics({ telemetry: { inputTokens: 1, outputTokens: 2, cacheReadTokens: 3, cacheCreationTokens: 4 } })).map((r) => r.label).join(), '未缓存输入,输出,缓存读,缓存写');
  assert.deepEqual(consumptionRows(usageMetrics({})), []);
  // No internal terms reach the user.
  const everything = usageTooltip(codex) + rows.map((r) => r.note).join('');
  assert.doesNotMatch(everything, /input_tokens|token_count|cached_input|telemetry/i);
});

test('the share says whose figure it reproduces, only where it is reproduced', () => {
  const codex = usageMetrics({ source: 'codex', context: 73_898, window: 475_000 });
  assert.equal(codex.percent, 13);
  assert.match(codex.contextNote, /与 Codex 底栏一致.*1\.2 万固定内容/);
  assert.match(usageTooltip({ source: 'codex', context: 73_898, window: 475_000 }), /占比口径：与 Codex 底栏一致/);
  assert.match(usageMetrics({ source: 'statusline', context: 15_500, window: 200_000 }).contextNote, /与 Claude Code 一致，只算输入侧/);
  // No share known (a transcript without a window): no claim either.
  assert.equal(usageMetrics({ source: 'codex', context: 5 }).contextNote, '');
  assert.equal(usageMetrics({ context: 5, window: 10 }).contextNote, '');
});

test('unknown compactions carry the progress reason when the server sends one', () => {
  const note = '会话记录较大，正在分段统计压缩次数（已读 40%）';
  const m = usageMetrics({ compactions: -1, compactionNote: note });
  assert.equal(m.compactions, null);
  assert.equal(m.compactionNote, note);
  assert.match(usageTooltip({ compactions: -1, compactionNote: note }), new RegExp(`压缩：— 次（${note.replace(/[（）]/g, '\\$&')}）`));
  // Without a note the compression line is a clean dash.
  const clean = usageTooltip({ compactions: -1 }).split('\n').find((line) => line.startsWith('压缩：'));
  assert.equal(clean, '压缩：— 次');
});

// The same cases the server's usage() is held to
// (internal/server/agent_usage_test.go): the page's fallback for a server that
// sends no percent must give the figure the server would.
test('context percent fallback matches each CLI: Codex 12k baseline, Claude input side', () => {
  const { cases } = JSON.parse(fs.readFileSync(new URL('../../../internal/server/testdata/context-percent.json', import.meta.url), 'utf8'));
  assert.ok(cases.length >= 8);
  for (const c of cases) {
    assert.equal(usagePercent({ source: c.source, context: c.context, window: c.window }), c.percent, c.name);
  }
  // A server-provided percent always wins over the local fallback.
  assert.equal(usagePercent({ source: 'codex', percent: 13, context: 73898, window: 475000 }), 13);
});

test('Codex cache: no 未预热, says it has no expiry; a missing field says why (FT48-01)', () => {
  const codex = { source: 'codex', context: 265_278, telemetry: { requests: 4, inputTokens: 443_566, outputTokens: 80_748, cacheReadTokens: 15_893_120 }, cache: { hitRatio: 0.97, warm: false, observed: true, requests: 4, misses: 1 } };
  const m = usageMetrics(codex);
  assert.equal(m.cacheCold, false);
  assert.match(usageTooltip(codex), /缓存命中：97% · Codex 不提供过期时间$/m);
  assert.match(usageTooltip({ source: 'codex', context: 1 }), /累计消耗.*：—（Codex 的会话记录里没有这一项）/);
  // Claude's statusLine reports warmth: a cold cache still says so.
  assert.equal(usageMetrics({ cache: { hitRatio: 0.5, warm: false } }).cacheCold, true);
  assert.match(usageTooltip({ context: 1 }), /缓存命中：—（还没有收到这一项的数据）/);
});

test('over 80% is a warning for context and the 5-hour window', () => {
  assert.equal(usageMetrics({ percent: 80 }).contextWarn, false);
  assert.equal(usageMetrics({ percent: 81 }).contextWarn, true);
  assert.equal(usageMetrics({ percent: 80, level: 1 }).contextWarn, true); // 80.x% rounded down
  // WOW-09 meter colour: the backend level first, the rounded percentage
  // for an older server; 95% is near compaction.
  for (const [u, want] of [
    [{ percent: 80 }, ''], [{ percent: 81 }, 'warn'], [{ percent: 94 }, 'warn'], [{ percent: 95 }, 'bad'],
    [{ percent: 94, level: 2 }, 'bad'], [{ percent: 80, level: 1 }, 'warn'], [{ context: 190000, window: 200000 }, 'bad'], [null, ''],
  ]) assert.equal(usageMetrics(u).contextLevel, want, JSON.stringify(u));
  assert.equal(usageHead({ context: 172000, window: 200000, percent: 86, level: 1 }).level, 'warn');
  assert.equal(usageMetrics({ limits: [{ kind: 'five_hour', percent: 80 }] }).fiveHourWarn, false);
  assert.equal(usageMetrics({ limits: [{ kind: 'five_hour', percent: 81 }] }).fiveHourWarn, true);
});

// Unknown window (window=0, percent=-1): the fixed 20万/50万 input thresholds
// are named as estimates, never dressed up as an unknown percentage or as a
// window about to run out, and manual compaction stays available.
test('unknown window: fixed input thresholds are named, never an invented share', () => {
  assert.equal(UNKNOWN_WINDOW_WARN_TOKENS, 200_000);
  assert.equal(UNKNOWN_WINDOW_BAD_TOKENS, 500_000);
  const cases = [
    [0, '', false],
    [90_000, '', false],
    [199_999, '', false],
    [200_000, 'warn', true],
    [250_000, 'warn', true],
    [499_999, 'warn', true],
    [500_000, 'bad', true],
    [750_000, 'bad', true],
  ];
  for (const [context, level, warn] of cases) {
    const u = { context, window: 0, percent: -1, level: level === '' ? 0 : level === 'warn' ? 1 : 2 };
    const m = usageMetrics(u);
    assert.equal(m.percent, null, `no percentage at ${context}`);
    assert.equal(m.contextLevel, level, `level at ${context}`);
    assert.equal(m.contextWarn, warn, `warn at ${context}`);
    assert.equal(m.contextEstimate, context > 0 || level !== '', `estimate at ${context}`);
    if (context > 0) {
      assert.ok(m.contextEstimateLabel.includes(UNKNOWN_WINDOW_SOURCE));
      assert.ok(m.contextEstimateLabel.includes('20万') && m.contextEstimateLabel.includes('50万'));
      assert.equal(m.contextEstimateNote, UNKNOWN_WINDOW_NOTE);
      assert.doesNotMatch(m.contextEstimateNote, /即将耗尽|（\d+%）/);
      const head = usageHead(u);
      assert.equal(head.percent, null);
      assert.equal(head.level, level);
      assert.match(head.text, /（估算）/);
      assert.doesNotMatch(head.text, /%|跳/);
      const tip = usageTooltip(u);
      assert.ok(tip.includes(`上下文占用：${formatTokens(context)}\n`));
      assert.ok(tip.includes(`估算口径：${UNKNOWN_WINDOW_NOTE}`));
      assert.doesNotMatch(tip, /上下文占用：.*\//);
      assert.doesNotMatch(tip, /（\d+%）|即将耗尽/);
      const text = usageText(u);
      assert.ok(text.includes(`上下文占用 ${formatTokens(context)}（${UNKNOWN_WINDOW_NOTE}）`));
      assert.doesNotMatch(text, /（\d+%）|即将耗尽/);
    }
  }
  // A payload without the server's level still uses the same fixed thresholds.
  for (const [context, level] of [[199_999, ''], [200_000, 'warn'], [499_999, 'warn'], [500_000, 'bad']]) {
    assert.equal(usageMetrics({ context, window: 0, percent: -1 }).contextLevel, level, `fallback at ${context}`);
  }
  // Manual compaction's gate (contextWarn) stays true on the estimate.
  assert.equal(usageMetrics({ context: 200_000, window: 0, percent: -1, level: 0 }).contextWarn, true);
  // With no context yet the old empty state is unchanged.
  assert.equal(usageMetrics({ window: 0, percent: -1, level: 0 }).contextEstimate, false);
  assert.equal(usageMetrics({ percent: -1 }).contextWarn, false);
});

// Known windows keep the exact backend thresholds (over 80%, from 95%),
// including the rounding edge where 94.9995% displays as 95% and Codex's
// 12k baseline. Server-supplied levels remain authoritative.
test('known window: exact 80% / 95% thresholds match the server', () => {
  for (const [u, level] of [
    [{ context: 160_000, window: 200_000 }, ''],
    [{ context: 160_001, window: 200_000, percent: 80 }, 'warn'],
    [{ context: 189_999, window: 200_000, percent: 95 }, 'warn'], // rounded 95%, exact below 95
    [{ context: 189_999, window: 200_000, percent: 95, level: 1 }, 'warn'],
    [{ context: 190_000, window: 200_000 }, 'bad'],
    [{ context: 190_000, window: 200_000, percent: 95, level: 2 }, 'bad'],
  ]) assert.equal(usageMetrics(u).contextLevel, level, JSON.stringify(u));
  for (const [context, window, level] of [
    [73_898, 475_000, ''],
    [400_000, 475_000, 'warn'],
    [452_000, 475_000, 'bad'],
    [12_000, 12_000, 'bad'],
  ]) assert.equal(usageMetrics({ source: 'codex', context, window }).contextLevel, level, `codex ${context}/${window}`);
  const { cases } = JSON.parse(fs.readFileSync(new URL('../../../internal/server/testdata/context-percent.json', import.meta.url), 'utf8'));
  for (const c of cases) {
    const want = c.level >= 2 ? 'bad' : c.level > 0 ? 'warn' : '';
    assert.equal(usageMetrics({ source: c.source, context: c.context, window: c.window }).contextLevel, want, c.name);
  }
  assert.equal(usageMetrics({ context: 100_000, window: 0, percent: -1 }).contextLevel, '');
});

test('elapsed and busy/stuck text', () => {
  assert.equal(elapsed(45), '45 秒');
  assert.equal(elapsed(200), '3 分 20 秒');
  assert.equal(elapsed(3900), '1 小时 5 分');
  const busy = { tool: 'Bash', activity: '跑测试', since: ago(59), seconds: 59 };
  assert.equal(busyText(busy, NOW), '正在 跑测试 · 已用 59 秒');
  assert.equal(isStuck({ busy }, NOW), false);
  const old = { tool: 'Bash', activity: '跑测试', since: ago(STUCK_AFTER_SECONDS), seconds: STUCK_AFTER_SECONDS };
  assert.equal(busyText(old, NOW), '疑似卡住 跑测试 · 已用 10 分');
  assert.equal(isStuck({ busy: old }, NOW), true);
  // The backend flag wins even before the local clock says ten minutes.
  assert.equal(isStuck({ busy: { since: ago(30) }, stuck: { suspected: true, reason: 'tool', since: ago(30) } }, NOW), true);
  assert.equal(stuckText({ reason: 'silent', since: ago(660), seconds: 660 }, NOW), '疑似卡住 · 11 分没有 hook 也没有输出');
  assert.equal(stuckText({ reason: 'tool', since: ago(660), seconds: 660 }, NOW), '疑似卡住 · 已用 11 分');
});

test('自动续跑: default off, and its identity is the error the card shows', () => {
  assert.equal(AUTO_RESUME_DEFAULT, false, 'default off');
  // loomd keys the atomic claim by this identity; a second failure gets a new
  // errorAt even when the UI never saw the working state in between.
  assert.equal(errorIdentity({ errorAt: ago(3), stateStartedAt: ago(5) }), ago(3));
  assert.equal(errorIdentity({ stateStartedAt: ago(5) }), ago(5));
  assert.equal(errorIdentity({}), '');
  assert.notEqual(errorIdentity({ errorAt: ago(5) }), errorIdentity({ errorAt: ago(1) }));
});

test('a long hand-off (member, question) is shown but never 疑似卡住', () => {
  const handoff = { tool: 'Agent', activity: '派出 审查', since: ago(STUCK_AFTER_SECONDS + 300), seconds: STUCK_AFTER_SECONDS + 300, untimed: true };
  assert.equal(isStuck({ status: 'active', busy: handoff }, NOW), false);
  assert.match(busyText(handoff, NOW), /^正在 派出 审查 · 已用 15 分$/);
  const tool = { ...handoff, tool: 'Bash', activity: '跑测试', untimed: undefined };
  assert.equal(isStuck({ status: 'active', busy: tool }, NOW), true);
  assert.match(busyText(tool, NOW), /^疑似卡住 跑测试/);
});

test('EX1-02: a declared wait counts down and is suspected only past its time + grace', () => {
  const sleep = { tool: 'Bash', activity: '等待 5 分', since: ago(48), seconds: 48, sleep: 300, expect: 300 };
  assert.equal(busyText(sleep, NOW), '等待 · 还剩 4:12');
  assert.equal(busyText({ ...sleep, since: ago(310) }, NOW), '正在 等待 5 分 · 已用 5 分 10 秒');
  const wait = { tool: 'Bash', activity: '等 worker t1', since: ago(20 * 60), seconds: 1200, expect: 1800 };
  assert.equal(busyText(wait, NOW), '正在 等 worker t1 · 已用 20 分 · 最长 30 分');
  assert.equal(isStuck({ busy: wait }, NOW), false);
  assert.equal(isStuck({ busy: { ...wait, since: ago(1800 + STUCK_GRACE_SECONDS - 1) } }, NOW), false);
  const over = { ...wait, since: ago(1800 + STUCK_GRACE_SECONDS) };
  assert.equal(isStuck({ busy: over }, NOW), true);
  assert.equal(busyText(over, NOW), '疑似卡住 等 worker t1 · 已用 31 分');
  // a short declared limit keeps the ten-minute floor
  assert.equal(isStuck({ busy: { ...wait, expect: 60, since: ago(STUCK_AFTER_SECONDS - 1), seconds: 0 } }, NOW), false);
  assert.equal(clock(3725), '1:02:05');
});

test('FT7-03: a loop names the failing action and how often', () => {
  const loop = { suspected: true, reason: 'loop', since: ago(1200), seconds: 1200, action: '跑测试 ./x', failures: 8 };
  const busy = { tool: 'Bash', activity: '跑测试 ./x', since: ago(5), seconds: 5 };
  assert.equal(stuckText(loop, NOW, busy), '疑似原地打转 · 跑测试 ./x 失败 8 次');
  assert.equal(stuckLabel({ stuck: loop }), '疑似原地打转');
  assert.equal(stuckLabel({ stuck: { suspected: true, reason: 'tool' } }), '疑似卡住');
  assert.equal(isStuck({ stuck: loop, busy }, NOW), true);
});

test('a stuck tool names the call it waits on', () => {
  const busy = { tool: 'Bash', activity: '$ make e2e', since: ago(720), seconds: 720, agent: 'worker' };
  assert.equal(stuckText({ suspected: true, reason: 'tool', agent: 'worker', since: ago(720), seconds: 720 }, NOW, busy), '疑似卡住 $ make e2e · 已用 12 分');
  // another agent's call is not this stuck agent's
  assert.equal(stuckText({ suspected: true, reason: 'tool', agent: 'other', since: ago(720), seconds: 720 }, NOW, busy), '疑似卡住 · 已用 12 分');
});

test('只给 lead 提供主 Agent 续跑，失败子成员不显示', () => {
  const leadCard = { run: 'run-main', state: 'error', errorAt: ago(5), terminal: 'term-main' };
  const failedChild = { lead: false, status: 'error', run: 'run-main', state: 'error', errorAt: null };
  assert.equal(memberResumeCard(failedChild, leadCard), null);
  // The lead detail gets the main card itself, not a copy of the member.
  assert.equal(memberResumeCard({ lead: true, status: 'error' }, leadCard), leadCard);
  assert.equal(memberResumeCard({ lead: true }, null), null);
  const target = memberResumeCard({ lead: true }, leadCard);
  assert.equal(target.run, 'run-main');
  assert.equal(target.state, 'error');
  assert.equal(target.errorAt, leadCard.errorAt);
  assert.equal(target.terminal, 'term-main');
  assert.equal(errorIdentity(target), leadCard.errorAt);
});

test('pane-head usage text appears only after real data and has no dashes (OR-020)', () => {
  // No report yet: the header must stay empty instead of 「上下文 — · 压缩 —」.
  assert.deepEqual(usageHead(null), { text: '', known: false, percent: null, warn: false, level: '' });
  assert.deepEqual(usageHead({}), { text: '', known: false, percent: null, warn: false, level: '' });
  assert.deepEqual(usageHead({ percent: -1 }), { text: '', known: false, percent: null, warn: false, level: '' });
  // Context known, compactions not reported yet: no 「压缩 —」.
  assert.equal(usageHead({ context: 12345, window: 200000, percent: 6 }).text, '上下文 1.2万 / 20万');
  assert.equal(usageHead({ context: 12345, window: 200000, percent: 6 }).known, true);
  // Both fields known.
  assert.equal(usageHead({ context: 12345, window: 200000, percent: 6, compactions: 0 }).text, '上下文 1.2万 / 20万 · 压缩 0');
  // Only compactions known (older report): show just that.
  assert.equal(usageHead({ compactions: 2 }).text, '压缩 2');
});

test('quotaNote: an exhausted window says when it resets (AG-10)', () => {
  const now = new Date(2026, 10, 5, 20, 0).getTime();
  const at = (h, m, d = 5) => new Date(2026, 10, d, h, m).toISOString();
  for (const [name, limits, want] of [
    ['five-hour window ran out', [{ kind: 'five_hour', percent: 100, resetsAt: at(21, 30) }], '额度用尽，约 21:30 重置'],
    ['seven-day window ran out, tomorrow', [{ kind: 'five_hour', percent: 40, resetsAt: at(22, 0) }, { kind: 'seven_day', percent: 100, resetsAt: at(9, 5, 6) }], '额度用尽，约 明天 09:05 重置'],
    ['no reset time reported', [{ kind: 'five_hour', percent: 100 }], '额度用尽，重置时间未知'],
    ['no usage at all', undefined, '额度用尽，重置时间未知'],
  ]) assert.equal(quotaNote(limits && { limits }, now), want, name);
});

// FT23-02: 「额度重置后」 sends after the window that ran out resets; with
// none exhausted, the five-hour window's next reset; never a past time.
test('quotaResetAt picks the exhausted window, else the five-hour one', () => {
  const now = new Date(2026, 10, 5, 20, 0).getTime();
  const at = (h, m, d = 5) => new Date(2026, 10, d, h, m).toISOString();
  for (const [name, limits, want] of [
    ['seven-day ran out', [{ kind: 'five_hour', percent: 40, resetsAt: at(22, 0) }, { kind: 'seven_day', percent: 100, resetsAt: at(9, 5, 6) }], at(9, 5, 6)],
    ['nothing ran out', [{ kind: 'five_hour', percent: 40, resetsAt: at(22, 0) }], at(22, 0)],
    ['reset already past', [{ kind: 'five_hour', percent: 100, resetsAt: at(19, 0) }], null],
    ['no reset time', [{ kind: 'five_hour', percent: 100 }], null],
  ]) assert.equal(quotaResetAt({ limits }, now), want && new Date(want).getTime(), name);
  assert.equal(quotaResetAt(undefined, now), null);
});

// cli_more 缺口 2: the latest call's model is shown once loomd reports it
// (statusLine model.id, else the native record); unknown stays absent.
test('usage model name is shown only when reported', () => {
  assert.equal(usageMetrics({ model: 'deepseek-v4.1-flash' }).model, 'deepseek-v4.1-flash');
  assert.equal(usageMetrics({}).model, null);
  assert.equal(usageMetrics({ model: '' }).model, null);
  assert.match(usageTooltip({ model: 'kimi-k3', context: 1000 }), /^模型：kimi-k3\n上下文占用/);
  assert.doesNotMatch(usageTooltip({ context: 1000 }), /模型/);
});

test('FT7-01: a waiting or finished Agent shows how long its prompt cache stays warm', () => {
  const now = new Date(2026, 10, 6, 14, 0, 0).getTime();
  const at = (ms) => new Date(now + ms).toISOString();
  const card = (state, expiresAt) => ({ state, usage: { context: 1000, cache: { warm: true, observed: true, hitRatio: 0.9, expiresAt } } });
  // minute grain, rounded up; the last minute warns
  assert.deepEqual(cacheChip(card('waiting', at(4 * 60_000 + 1)), now), { text: '缓存 5 分', warn: false, cold: false, title: '提示缓存 14:04 过期，在那之前回复，这一问直接读缓存' });
  assert.equal(cacheChip(card('done', at(4 * 60_000)), now).text, '缓存 4 分');
  assert.deepEqual([cacheChip(card('done', at(60_000)), now).text, cacheChip(card('done', at(60_000)), now).warn], ['缓存 1 分', true]);
  // cold for ten minutes, then gone
  const cold = cacheChip(card('waiting', at(-60_000)), now);
  assert.deepEqual([cold.text, cold.cold, cold.warn], ['缓存已过期', true, false]);
  assert.match(cold.title, /13:59 过期.*重新读整个上下文/);
  assert.equal(cacheChip(card('waiting', at(-CACHE_COLD_FOR)), now), null);
  // only while it waits for you; no expiry, no chip
  for (const a of [card('working', at(60_000)), card('error', at(60_000)), card('waiting', null), card('waiting', 'not-a-date'), { state: 'waiting' }, null]) {
    assert.equal(cacheChip(a, now), null);
  }
  // the next moment any chip changes: a minute boundary, expiry, the end of cold
  assert.equal(nextCacheChange([card('done', at(4 * 60_000 + 1000)), card('working', at(1000))], now), now + 4 * 60_000 + 1000 - 4 * 60_000);
  assert.equal(nextCacheChange([card('done', at(30_000))], now), now + 30_000);
  assert.equal(nextCacheChange([card('done', at(-60_000))], now), now - 60_000 + CACHE_COLD_FOR);
  assert.equal(nextCacheChange([card('working', at(30_000))], now), null);
  // the usage tooltip names the expiry time
  assert.match(usageTooltip(card('done', at(4 * 60_000)).usage, now), /缓存命中：90% · 14:04 过期/);
  assert.match(usageTooltip(card('done', at(-60_000)).usage, now), /缓存命中：90% · 已于 13:59 过期/);
  // Once expired the daemon reports warm false; the expiry says it, not 「未预热」.
  const expired = { context: 1000, cache: { warm: false, observed: true, hitRatio: 0.9, expiresAt: at(-60_000) } };
  assert.match(usageTooltip(expired, now), /缓存命中：90% · 已于 13:59 过期$/m);
});

test('FT99-02: past an agreed wakeup with nothing new, the stuck line says so', () => {
  const now = Date.UTC(2026, 10, 6, 6, 0, 0);
  const since = new Date(now - 7 * 60 * 1000).toISOString();
  assert.equal(stuckText({ suspected: true, reason: 'wakeup', since }, now), '约好的时间已过 7 分，还没有新的记录');
});

test('FT129-01: a loop offers its last failures and a sentence to stop and think', () => {
  const stuck = { suspected: true, reason: 'loop', action: '跑测试 ./internal/x', failures: 8, since: '2026-11-06T10:00:00Z',
    recent: [{ at: '2026-11-06T10:20:00Z', error: '--- FAIL: TestA' }, { at: '2026-11-06T10:25:00Z', error: '' }, { at: 'x', error: 'panic: nil map' }] };
  assert.equal(loopNudge(stuck), '你已经重复跑「跑测试 ./internal/x」失败 8 次了，先停下来，说明你认为的根因和下一步打算，等我确认再改');
  assert.deepEqual(loopRecent(stuck).map((r) => r.error), ['--- FAIL: TestA', '（没有输出）', 'panic: nil map']);
  assert.equal(loopRecent(stuck)[2].at, null);
  assert.equal(loopNudge({ reason: 'tool' }), '');
  assert.deepEqual(loopRecent({ reason: 'loop' }), []);
});

// FT173-01: 巡视 shows on a working card that is not stuck; the count and the
// time are lower bounds when the patrol began before the kept results, and the
// text changes at each whole minute of it.
test('patrol: shown while working and not stuck, minute text, lower bound', () => {
  const p = { waits: 5, since: ago(25 * 60 + 10), seconds: 0 };
  const cases = [
    [{ state: 'working', patrol: p }, '巡视中 · 第 5 次等待 · 已 25 分'],
    [{ state: 'working', patrol: { ...p, waits: 64, more: true } }, '巡视中 · 第 64 次以上等待 · 已超过 25 分'],
    [{ state: 'working', patrol: { waits: 5, since: 'bad', seconds: 40 } }, '巡视中 · 第 5 次等待 · 已 40 秒'],
    [{ state: 'done', patrol: p }, null],
    [{ state: 'working', patrol: p, stuck: { suspected: true, reason: 'silent', since: ago(700) } }, null],
    [{ state: 'working' }, null],
  ];
  for (const [a, want] of cases) {
    const got = patrolOf(a, NOW);
    assert.equal(got ? patrolText(got, NOW) : null, want, JSON.stringify(a));
  }
  assert.equal(nextPatrolChange([{ state: 'working', patrol: p }, { state: 'done', patrol: { ...p, since: ago(5) } }], NOW), NOW + 50_000);
  assert.equal(nextPatrolChange([{ state: 'working' }], NOW), null);
});

test('FT150-01 fallback line names both models and the trigger', () => {
  assert.equal(fallbackText(null), '');
  assert.equal(fallbackText({ from: 'opus', to: '' }), '');
  assert.equal(fallbackText({ from: 'opus', to: 'sonnet', trigger: 'overloaded' }), '已改用备用模型 sonnet（opus 过载），下一轮开头会再试主模型');
  assert.equal(fallbackText({ from: 'opus', to: 'sonnet', trigger: 'server_error' }), '已改用备用模型 sonnet（opus 不可用），下一轮开头会再试主模型');
});

test('BG222-02: a 续跑 argo did not send says why, the same for the button and the heal card', () => {
  assert.equal(resumeRefusal({ sent: false, reason: 'duplicate' }), '这个错误已经续跑过了');
  assert.equal(resumeRefusal({ sent: false, reason: 'exited' }), 'Agent 终端已退出，不能续跑');
  assert.equal(resumeRefusal({ sent: false, reason: 'stale' }), '状态已变化，没有发送');
  assert.equal(resumeRefusal({ sent: false, reason: 'needs-you', message: 'Agent 正在等你确认或回答（画面上有对话框），没有写入' }), '续跑失败：Agent 正在等你确认或回答（画面上有对话框），没有写入');
});

// FT44-03: the composer's line when the next message re-reads a big context.
test('FT44-03 cold send: over 200k, an expired cache, or no expiry and idle over an hour', () => {
  const card = (o) => ({ run: 'r1', state: 'done', stateStartedAt: ago(o.idle ?? 120), usage: { context: o.context ?? 480_000, ...(o.expires !== undefined ? { cache: { expiresAt: ago(-o.expires) } } : {}), ...(o.recache ? { recache: o.recache } : {}) } });
  const text = (o) => coldSend(card(o), NOW)?.text ?? null;
  assert.equal(text({ expires: -60 }), '缓存已过期，这条消息会重读约 48万 上下文');
  assert.equal(text({ expires: 60, idle: 7200 }), null, 'a known warm cache wins over the idle time');
  assert.equal(text({ idle: 3601 }), '闲置 1 小时，缓存可能已过期，这条消息会重读约 48万 上下文', 'no expiry (Codex): idle time');
  assert.equal(text({ idle: 3599 }), null);
  assert.equal(text({ context: 200_000, expires: -60 }), null, 'only over 200k');
  assert.equal(text({ recache: { at: ago(60), expired: true } }), '缓存已过期，这条消息会重读约 48万 上下文', 'the resume said so, nothing happened since');
  assert.equal(text({ idle: 30, recache: { at: ago(60), expired: true } }), null, 'it worked after that resume');
  assert.equal(coldSend({ ...card({ expires: -60 }), state: 'working' }, NOW), null, 'never while it works');
  assert.equal(coldSend({ ...card({ expires: -60 }), stateStartedAt: '0001-01-01T00:00:00Z' }, NOW), null, 'never ran');
  assert.equal(coldSend(card({ expires: -60 }), NOW).key, 'r1@' + Date.parse(ago(120)), 'one key per idle stint');
  // The idle hour is crossed by time alone: the page wakes for it.
  assert.equal(nextColdSend([card({ idle: 600 })], NOW), NOW + 3000_000 + 1);
  assert.equal(nextColdSend([card({ idle: 600, expires: 60 }), card({ idle: 7200 })], NOW), null, 'expiry moments are nextCacheChange\'s');
});

test('FT149-03 the resume line says what this resume re-caches', () => {
  assert.equal(recacheNote({ at: ago(1), idleSeconds: 7205, tokens: 480240, expired: true, usd: 1.8009 }), '这次恢复约需重新缓存 48万 token（闲置 2 小时，约 $1.80）');
  assert.equal(recacheNote({ at: ago(1), idleSeconds: 2, tokens: 480240, expired: false, usd: 1.8009 }), '这次恢复时缓存仍有效（闲置 2 秒）');
  assert.equal(recacheNote({ at: ago(1), tokens: 480240 }), '这次恢复带回约 48万 token 上下文', 'an older CLI without the expiry');
  assert.equal(recacheNote({ at: ago(1) }), '');
  assert.equal(recacheNote(null), '');
});

test('dayClock caches per minute-bucket and zone, isolates 0 vs "0", and usageHead/usageText/usageMetrics avoid redundant formatToParts', () => {
  const prevZone = userZone();
  const origFormatToParts = Intl.DateTimeFormat.prototype.formatToParts;
  let formatCalls = 0;
  Intl.DateTimeFormat.prototype.formatToParts = function (...args) {
    formatCalls++;
    return origFormatToParts.apply(this, args);
  };
  try {
    setUserZone('Asia/Shanghai');
    const at = '2026-11-06T00:05:00+08:00';
    const beforeMidnight = Date.parse('2026-11-05T23:59:10+08:00');
    const sameMinute = Date.parse('2026-11-05T23:59:50+08:00');
    const afterMidnight = Date.parse('2026-11-06T00:00:00+08:00');

    // First call formats; second call within same minute bucket hits cache.
    formatCalls = 0;
    assert.equal(dayClock(at, beforeMidnight), '明天 00:05');
    assert.equal(formatCalls, 2);
    assert.equal(dayClock(at, sameMinute), '明天 00:05');
    assert.equal(formatCalls, 2, 'same minute bucket reuses cached value');

    // Crossing midnight invalidates bucket and produces today clock.
    assert.equal(dayClock(at, afterMidnight), '00:05');
    assert.equal(formatCalls, 4, 'minute transition refreshes cache');

    // setUserZone invalidates immediately at the same timestamp.
    setUserZone('UTC');
    assert.equal(dayClock(at, afterMidnight), '16:05');
    assert.equal(formatCalls, 6, 'zone change invalidates cache');

    // Numeric 0 vs string '0' do not collide in cache.
    const numZero = dayClock(0, afterMidnight);
    const strZero = dayClock('0', afterMidnight);
    assert.equal(numZero, '1970-01-01');
    assert.notEqual(strZero, numZero, '0 and "0" use distinct type-prefixed cache keys');
    // Non-finite now or invalid at bypasses cache safely.
    assert.equal(dayClock(at, NaN), dayClock(at, Date.now()));
    assert.equal(dayClock(null, afterMidnight), '');

    // usageHead and usageText (<100% quota) perform 0 formatToParts calls.
    const sample = {
      context: 152_000, window: 200_000, percent: 76, compactions: 2,
      cache: { hitRatio: 0.82, warm: true },
      limits: [
        { kind: 'five_hour', percent: 45, resetsAt: '2026-11-06T05:00:00Z' },
        { kind: 'seven_day', percent: 30, resetsAt: '2026-11-12T05:00:00Z' },
      ],
    };
    formatCalls = 0;
    const head = usageHead(sample);
    assert.deepEqual(head, { text: '上下文 15.2万 / 20万 · 压缩 2', known: true, percent: 76, warn: false, level: '' });
    assert.equal(formatCalls, 0, 'usageHead incurs 0 formatToParts calls');

    const text = usageText(sample);
    assert.equal(text, '上下文占用 15.2万/20万（76%） · 压缩 2 次 · 缓存命中 82% · 5 小时额度 45%');
    assert.equal(formatCalls, 0, 'usageText with <100% quota incurs 0 formatToParts calls');

    // usageMetrics computes both text and title with at most 1 limitResetText call per limit,
    // and repeated calls in the same minute hit dayClock cache (0 additional formatToParts calls).
    formatCalls = 0;
    const m1 = usageMetrics(sample);
    const firstCalls = formatCalls;
    assert.equal(firstCalls, 4, 'cold usageMetrics formats five_hour + seven_day once each (2 parts each)');
    assert.equal(m1.fiveHourText, '45%');
    assert.match(m1.fiveHourTitle, /^45% · .* 重置$/);
    assert.equal(m1.sevenDayText, '30%');
    assert.match(m1.sevenDayTitle, /^30% · .* 重置$/);
    assert.equal(usageHead(sample).text, '上下文 15.2万 / 20万 · 压缩 2');
    assert.equal(usageText(sample), '上下文占用 15.2万/20万（76%） · 压缩 2 次 · 缓存命中 82% · 5 小时额度 45%');

    const m2 = usageMetrics(sample);
    assert.deepEqual(m2, m1);
    assert.equal(formatCalls, firstCalls, 'warm usageMetrics hits dayClock cache with 0 extra formatToParts calls');

    // Exhausted quota (>=100%) still renders reset time in both usageText and usageMetrics.
    const exhausted = {
      ...sample,
      limits: [{ kind: 'five_hour', percent: 100, resetsAt: '2026-11-06T05:00:00Z' }],
    };
    const mEx = usageMetrics(exhausted);
    assert.equal(mEx.fiveHourText, mEx.fiveHourTitle);
    assert.match(mEx.fiveHourText, /^100% · .* 重置$/);
    assert.equal(usageText(exhausted), `上下文占用 15.2万/20万（76%） · 压缩 2 次 · 缓存命中 82% · 5 小时额度 ${mEx.fiveHourText}`);
  } finally {
    Intl.DateTimeFormat.prototype.formatToParts = origFormatToParts;
    setUserZone(prevZone);
  }
});
