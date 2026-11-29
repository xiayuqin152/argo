// 「总览」card wall model: attention counts, ordering, workspace grouping.
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { attentionCounts, sortForAttention, groupByWorkspace, filterAgents, usageLine, sortCards, cardClock, matchesQuery, nextMatching, spatialTarget } from '../../js/overview-model.js';

const ws1 = { id: 'w1', name: 'web' };
const ws2 = { id: 'w2', name: 'api' };

test('attention counts: waiting/error make the total; stuck and finished-unseen counted apart (FT171-02)', () => {
  const now = Date.parse('2026-11-06T10:00:00Z');
  const at = (min) => new Date(now - min * 60_000).toISOString();
  const list = [
    { run: 'a', state: 'waiting' },
    { run: 'b', state: 'error' },
    { run: 'c', state: 'error' },
    { run: 'd', state: 'working' },
    { run: 's', state: 'working', stuck: { suspected: true } },
    { run: 'u', state: 'done', unread: true, stateStartedAt: at(5) },
    { run: 'old', state: 'done', unread: true, stateStartedAt: at(45) },
    { run: 'e', state: 'done' },
  ];
  assert.deepEqual(attentionCounts(list, now), { waiting: 1, error: 2, stuck: 1, unread: 1, total: 3 });
  assert.deepEqual(attentionCounts(undefined), { waiting: 0, error: 0, stuck: 0, unread: 0, total: 0 });
});

// What loomd really returns: a permission request keeps the raw lead status
// `active` while the card is waiting; a reset error keeps the raw status
// `error` while the card is done.
test('the derived card state wins over the raw status', () => {
  const list = [
    { run: 'permission', status: 'active', state: 'waiting', attention: 4 },
    { run: 'reset', status: 'error', state: 'done', attention: 0 },
  ];
  assert.deepEqual(attentionCounts(list), { waiting: 1, error: 0, stuck: 0, unread: 0, total: 1 });
});

test('higher server attention first; ties keep the server order', () => {
  const list = [
    { run: 'working', attention: 1 },
    { run: 'error', attention: 3 },
    { run: 'waiting-1', attention: 4 },
    { run: 'waiting-2', attention: 4 },
    { run: 'idle', attention: 0 },
    { run: 'unseen', attention: 2 },
  ];
  assert.deepEqual(sortForAttention(list).map((a) => a.run), ['waiting-1', 'waiting-2', 'error', 'unseen', 'working', 'idle']);
});

test('groups follow the workspace list; agents sort inside each group', () => {
  const agents = [
    { run: 'w1-working', ws: 'w1', state: 'working', attention: 1 },
    { run: 'w2-error', ws: 'w2', state: 'error', attention: 3 },
    { run: 'w1-waiting', ws: 'w1', state: 'waiting', attention: 4 },
    { run: 'w2-waiting', ws: 'w2', state: 'waiting', attention: 4 },
  ];
  const groups = groupByWorkspace(agents, [ws1, ws2]);
  assert.deepEqual(groups.map((g) => g.wsId), ['w1', 'w2']);
  assert.deepEqual(groups[0].agents.map((a) => a.run), ['w1-waiting', 'w1-working']);
  assert.deepEqual([groups[0].waiting, groups[0].error, groups[0].total], [1, 0, 1]);
  assert.deepEqual([groups[1].waiting, groups[1].error, groups[1].total], [1, 1, 2]);
});

test('workspaces without agents are dropped; an unknown workspace goes last', () => {
  const groups = groupByWorkspace([
    { run: 'a', ws: 'gone', state: 'error' },
    { run: 'b', ws: 'w2', state: 'working' },
  ], [ws1, ws2]);
  assert.deepEqual(groups.map((g) => g.wsId), ['w2', 'gone']);
  assert.equal(groups[1].ws, null);
  assert.deepEqual(groupByWorkspace([], [ws1]), []);
});

test('the errors filter keeps only failed cards; no filter keeps all', () => {
  const list = [{ run: 'a', state: 'error' }, { run: 'b', state: 'waiting' }, { run: 'c', state: 'error' }];
  assert.deepEqual(filterAgents(list, 'error').map((a) => a.run), ['a', 'c']);
  assert.equal(filterAgents(list, null), list);
});

test('FT79-01: a turn ending with a question counts and sorts with waiting', () => {
  const list = [{ run: 'a', state: 'working', attention: 1 }, { run: 'b', state: 'done', unread: true, attention: 2, endsAsking: '继续吗？', stateStartedAt: new Date().toISOString() }, { run: 'c', state: 'waiting', attention: 5 }];
  assert.deepEqual(attentionCounts(list), { waiting: 2, error: 0, stuck: 0, unread: 0, total: 2 }, 'the asking turn is waiting, not finished-unseen');
  assert.deepEqual(sortForAttention(list).map((a) => a.run), ['b', 'c', 'a']);
});

test('FT74-01: the exited filter keeps the Agents whose CLI ended unexpectedly', () => {
  const list = [{ run: 'a', state: 'error', endReason: 'signal:9' }, { run: 'b', state: 'done', endReason: 'user_close' },
    { run: 'c', state: 'done', interrupted: true, endReason: 'exit', exitCode: 3 }, { run: 'd', state: 'done' }, { run: 'e', state: 'done', endReason: 'oom' },
    { run: 'f', state: 'done', endReason: 'exit', exitCode: 0 }, { run: 'g', state: 'done', endReason: 'exit' }]; // BG105-01: exit 0 is a normal end
  assert.deepEqual(filterAgents(list, 'exited').map((a) => a.run), ['a', 'c', 'e']);
});

// FT36-03: the shapes loomd sends (usageView): percent -1 when the window is
// unknown, compactions always present, telemetry only after OTel.
test('usage line shows only reported positive fields', () => {
  const cases = [
    [{ context: 156000, window: 200000, percent: 78, compactions: 3, telemetry: { inputTokens: 12_000_000 } }, '上下文 78% · 累计未缓存输入 1200万 · 压缩 3 次'],
    [{ context: 0, window: 200000, percent: 0, compactions: 0 }, ''],
    [{ context: 5000, window: 0, percent: -1, compactions: 0, telemetry: { inputTokens: 0, outputTokens: 9 } }, '输出 9'],
    [{ context: 5000, window: 0, percent: -1, compactions: 2 }, '压缩 2 次'],
    // B11: 输出量与缓存命中率也进入卡片信息行（缓存读 60 / prompt(20+60+20)=100 → 60%）
    [{ context: 5000, window: 0, percent: -1, compactions: 0, telemetry: { inputTokens: 20, outputTokens: 10, cacheReadTokens: 60, cacheCreationTokens: 20 } }, '累计未缓存输入 20 · 输出 10 · 缓存 60%'],
    [undefined, ''],
  ];
  for (const [u, want] of cases) assert.equal(usageLine(u), want, JSON.stringify(u));
});

test('usage sorts put the largest first, unknown last, ties in attention order', () => {
  const list = [
    { run: 'idle-big', attention: 0, usage: { context: 180000, window: 200000, percent: 90, telemetry: { inputTokens: 1e6 } } },
    { run: 'unknown', attention: 5, usage: { context: 0, window: 0, percent: -1 } },
    { run: 'error-small', attention: 4, usage: { context: 20000, window: 200000, percent: 10, telemetry: { inputTokens: 9e6 } } },
    { run: 'working-small', attention: 1, usage: { context: 20000, window: 200000, percent: 10 } },
  ];
  assert.deepEqual(sortCards(list, 'context').map((a) => a.run), ['idle-big', 'error-small', 'working-small', 'unknown']);
  assert.deepEqual(sortCards(list, 'spend').map((a) => a.run), ['error-small', 'idle-big', 'unknown', 'working-small']);
  assert.deepEqual(sortCards(list, 'attention').map((a) => a.run), ['unknown', 'error-small', 'working-small', 'idle-big']);
});

// EX1-04: the same thresholds as the Agent pane (usage.js), live by `now`.
test('card clock: running time, stuck by flag or by an overdue call, nothing otherwise', () => {
  const now = Date.parse('2026-11-06T10:40:00Z');
  const ago = (s) => new Date(now - s * 1000).toISOString();
  const cases = [
    [{ state: 'working', stateStartedAt: ago(40 * 60) }, { stuck: false, text: '运行 40 分' }],
    [{ state: 'working', stateStartedAt: '0001-01-01T00:00:00Z' }, null],
    [{ state: 'working', stateStartedAt: ago(60), busy: { tool: 'Bash', activity: 'npm test', since: ago(11 * 60), seconds: 0 } }, { stuck: true, text: '疑似卡住 npm test · 已用 11 分' }],
    [{ state: 'working', busy: { tool: 'Task', activity: '派给 explorer', since: ago(30 * 60), untimed: true }, stateStartedAt: ago(30 * 60) }, { stuck: false, text: '运行 30 分' }],
    [{ state: 'working', stuck: { suspected: true, reason: 'silent', agent: 'explorer', since: ago(12 * 60) } }, { stuck: true, text: 'explorer：疑似卡住 · 12 分没有 hook 也没有输出' }],
    [{ state: 'waiting', stateStartedAt: ago(600) }, null],
    // FT173-01: a 巡视 replaces 「运行 N」; stuck still wins.
    [{ state: 'working', stateStartedAt: ago(3 * 3600), patrol: { waits: 24, since: ago(2 * 3600 + 5 * 60 + 30), seconds: 0 } }, { stuck: false, text: '巡视中 · 第 24 次等待 · 已 2 小时 5 分' }],
    [{ state: 'working', patrol: { waits: 9, since: ago(20 * 60) }, busy: { tool: 'Bash', activity: 'npm test', since: ago(11 * 60) } }, { stuck: true, text: '疑似卡住 npm test · 已用 11 分' }],
  ];
  for (const [a, want] of cases) assert.deepEqual(cardClock(a, now), want, JSON.stringify(a));
});

test('filter terms must all match title, workspace, context or activity', () => {
  const fields = ['修复登录', 'web', 'main · feat/x', '正在 npm test'];
  for (const [q, want] of [['', true], ['登录', true], ['WEB npm', true], ['feat/x 登录', true], ['登录 api', false]]) {
    assert.equal(matchesQuery(fields, q), want, q);
  }
});

test('next matching card wraps after the current one and cycles', () => {
  const list = ['error', 'working', 'waiting', 'error'].map((state) => ({ state }));
  const isError = (c) => c.state === 'error';
  assert.equal(nextMatching(list, -1, isError), 0);
  assert.equal(nextMatching(list, 0, isError), 3);
  assert.equal(nextMatching(list, 3, isError), 0);
  assert.equal(nextMatching(list, 2, (c) => c.state === 'waiting'), 2);
  assert.equal(nextMatching(list, 1, (c) => c.state === 'done'), -1);
});

// Two groups: a 3-column row, then a lone row, then a second group's row.
test('up/down pick the nearest drawn row, then the closest column', () => {
  const r = (left, top) => ({ left, top, right: left + 100, bottom: top + 80 });
  const rects = [r(0, 0), r(110, 0), r(220, 0), r(0, 90), r(0, 230), r(110, 230)];
  assert.equal(spatialTarget(rects, 2, 'down'), 3);
  assert.equal(spatialTarget(rects, 3, 'down'), 4);
  assert.equal(spatialTarget(rects, 5, 'up'), 3);
  assert.equal(spatialTarget(rects, 3, 'up'), 0);
  assert.equal(spatialTarget(rects, 1, 'up'), -1);
  assert.equal(spatialTarget(rects, 5, 'down'), -1);
});
