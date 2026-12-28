// UD-08: the text of 设置 › 网络 › 网关 › Mac 断线记录 from GET /api/gateway/disconnects.
import test from 'node:test';
import assert from 'node:assert/strict';
import { disconnectNotes, disconnectRows, dropDuration } from '../../js/gateway-disconnects.js';

test('durations', () => {
  for (const [ms, want] of [[0, '不到 1 秒'], [999, '不到 1 秒'], [42000, '42 秒'], [60000, '1 分'], [510000, '8 分 30 秒'],
    [7500000, '2 小时 5 分'], [7200000, '2 小时'], [undefined, '不到 1 秒']]) assert.equal(dropDuration(ms), want, String(ms));
});

test('a row says why, how long, and what each side saw', () => {
  const now = new Date(2026, 10, 6, 12, 0, 0);
  const at = new Date(2026, 10, 6, 11, 30, 0).toISOString();
  const [sleep, quiet, unknown] = disconnectRows([
    { device: 'd', macAt: 1, name: 'MacBook Pro', at, offlineMs: 1803000, sleptMs: 1770000, reason: 'sleep', cause: 'heartbeat_timeout', server: 'heartbeat_timeout', detail: '心跳超时' },
    { device: 'd', macAt: 2, at, offlineMs: 3600000, sleptMs: 3600000, reason: 'network_error', cause: 'network_error' },
    { device: 'd', macAt: 3, at, offlineMs: 1000, reason: 'future_kind', server: 'new_close' },
  ], now);
  assert.deepEqual(sleep, { key: 'd-1', time: '11:30:00', reason: 'Mac 睡眠', duration: '断开 30 分 3 秒',
    detail: '本地：心跳超时 · 远程：心跳超时 · MacBook Pro', error: '心跳超时' });
  assert.equal(quiet.reason, '网络错误');
  assert.equal(quiet.detail, '其中睡眠 1 小时', 'sleep after the drop is shown, the cause is not repeated');
  assert.equal(unknown.reason, 'future_kind');
  assert.equal(unknown.detail, '远程：new_close');
  assert.deepEqual(disconnectRows(undefined), []);
});

test('an unreadable log is said, with whether new drops are saved', () => {
  assert.equal(disconnectNotes({ disconnects: [] }).notice, '');
  assert.match(disconnectNotes({ disconnects: [] }).empty, /^还没有断线记录/);
  const kept = disconnectNotes({ unreadable: 'Mac 断线记录无法读取：权限不足', notSaved: true });
  assert.equal(kept.notice, '断线记录读不了，新的断线不会保存（只留到 Argo 重启）：Mac 断线记录无法读取：权限不足');
  assert.equal(kept.empty, '本次启动以来没有新的断线。', 'not "never dropped"');
  assert.match(disconnectNotes({ unreadable: 'x' }).notice, /^之前的断线记录读不了，已移到一旁，新的断线照常保存：x$/);
});

// Summary: known/missing data, sleep-subtracted time, attribution, server
// close cross-tab; sleep and manual/local-stop are not counted as faults.
test('summary mixes known, partial, sleep and missing samples', async () => {
  const { disconnectSummary, MAX_DISCONNECTS } = await import('../../js/gateway-disconnects.js');
  assert.equal(MAX_DISCONNECTS, 20);
  const t = '2026-11-06T11:30:00.000Z';
  const back = '2026-11-06T12:00:00.000Z';
  const list = [
    { device: 'd1', macAt: 1, at: t, back, offlineMs: 1803000, sleptMs: 1770000, reason: 'sleep', cause: 'heartbeat_timeout', server: 'heartbeat_timeout', name: 'MacBook Pro' },
    { device: 'd1', macAt: 2, at: t, back, offlineMs: 10000, sleptMs: 0, reason: 'network', cause: 'probe_timeout', server: 'heartbeat_timeout' },
    { device: 'd1', macAt: 3, at: t, back, offlineMs: 40000, sleptMs: 0, reason: 'heartbeat_timeout', cause: 'heartbeat_timeout', server: 'heartbeat_timeout' },
    { device: 'd1', macAt: 4, at: t, back, offlineMs: 20000, sleptMs: 5000, reason: 'manual', cause: 'manual', server: 'client_close' },
    { device: 'd1', macAt: 5, at: t, back, offlineMs: 3600000, sleptMs: 3000000, reason: 'network_error', cause: 'network_error' },
    { device: 'd2', macAt: 6, at: t, back }, // old/malformed: no duration, no reason, no server
  ];
  const s = disconnectSummary(list);
  assert.equal(s.count, 6);
  assert.equal(s.duplicates, 0);
  assert.equal(s.known, 5);
  assert.equal(s.unknown, 1);
  assert.equal(s.offlineMs, 5473000);
  assert.equal(s.sleptMs, 4775000);
  assert.equal(s.awakeMs, 698000);
  assert.deepEqual(s.counts, { sleep: 1, network: 1, heartbeat: 1, probe: 0, networkError: 1, serverClosed: 0, protocolError: 0, user: 1, other: 0, missing: 1 });
  assert.deepEqual(s.server, { counts: { heartbeat_timeout: 3, client_close: 1 }, missing: 2, heartbeatBy: { sleep: 1, network: 1, timeout: 1, user: 0, other: 0 } });
  const [scope, duration, attribution, impact, server] = s.lines;
  assert.match(scope, /最近 6 条断线记录（最多保留 20 条）。旧版 Mac 不上报/);
  assert.match(duration, /5 条共断开 1 小时 31 分，其中睡眠 1 小时 19 分，扣除睡眠 11 分 38 秒/);
  assert.match(duration, /另 1 条缺少有效时长，未计入/);
  assert.equal(attribution, 'Mac 上报 · 睡眠 1 · 网络切换 1 · 心跳超时 1 · 网络错误 1 · 主动断开 1 · 原因缺失 1');
  assert.match(impact, /除睡眠和主动断开外还有 4 条，其中 3 条扣除睡眠共 10 分 50 秒/);
  assert.match(impact, /含后台空闲时间/);
  assert.match(server, /服务端 · Mac 关闭了连接 1 · 心跳超时 3/);
  assert.match(server, /其中 3 次心跳超时对应 Mac 上报的睡眠 1、网络切换 1、心跳\/探活超时 1/);
  assert.match(server, /2 条没有服务端原因/);
  assert.doesNotMatch(attribution, /故障/);
});

test('summary is order-independent, merges duplicate reports and keeps reconnects apart', async () => {
  const { disconnectSummary, disconnectRows } = await import('../../js/gateway-disconnects.js');
  const t = '2026-11-06T11:30:00.000Z';
  const a = { device: 'd1', macAt: 1, at: t, back: '2026-11-06T11:31:00.000Z', offlineMs: 60000, sleptMs: 0, reason: 'network_error', server: 'heartbeat_timeout' };
  const b = { device: 'd1', macAt: 2, at: t, back: '2026-11-06T11:32:00.000Z', offlineMs: 120000, sleptMs: 60000, reason: 'sleep', server: 'heartbeat_timeout' };
  const c = { device: 'd1', macAt: 3, at: t, back: '2026-11-06T11:33:00.000Z', offlineMs: 30000, sleptMs: 0, reason: 'manual', server: 'client_close' };
  const s1 = disconnectSummary([a, b, c]);
  const s2 = disconnectSummary([c, a, b]);
  assert.deepEqual(s2, s1, 'same sample in any order');
  assert.equal(s1.count, 3, 'same device reconnects stay separate drops');
  assert.equal(s1.awakeMs, 60000 + 60000 + 30000);
  // The Mac repeated the same drop (same device + macAt) with a longer
  // duration and the server reason: count it once, keeping the newer data.
  const repeat = { ...a, back: '2026-11-06T11:35:00.000Z', offlineMs: 90000, server: 'heartbeat_timeout' };
  const s3 = disconnectSummary([a, repeat, b, c]);
  assert.equal(s3.count, 3);
  assert.equal(s3.duplicates, 1);
  assert.equal(s3.offlineMs, s1.offlineMs + 30000);
  assert.match(s3.lines[0], /已合并重复上报 1 条/);
  const rows = disconnectRows([a, repeat, b, c]);
  assert.equal(rows.length, 3, 'duplicate row collapsed, reconnects kept');
  assert.equal(new Set(rows.map((r) => r.key)).size, 3);
  assert.equal(rows.find((r) => r.key === 'd1-1').duration, '断开 1 分 30 秒');
});

test('summary handles empty, old, missing and invalid samples', async () => {
  const { disconnectRows, disconnectSummary } = await import('../../js/gateway-disconnects.js');
  assert.equal(disconnectSummary([]), null);
  assert.equal(disconnectSummary(undefined), null);
  assert.equal(disconnectSummary([null, 'x', 3]), null);

  const t = '2026-11-06T11:30:00.000Z';
  // An old record with only the required basics; sleptMs omitted means 0.
  const old = { device: 'd', macAt: 9, at: t, offlineMs: 60000, reason: 'sleep' };
  const so = disconnectSummary([old]);
  assert.equal(so.known, 1);
  assert.equal(so.sleptMs, 0);
  assert.equal(so.awakeMs, 60000);
  assert.match(so.lines[4], /1 条均缺少服务端关闭原因/);
  const now = new Date(2026, 10, 6, 12, 0, 0);
  const localAt = new Date(2026, 10, 6, 11, 30, 0).toISOString();
  const [rowOld] = disconnectRows([{ ...old, at: localAt }], now);
  assert.equal(rowOld.time, '11:30:00');
  assert.equal(rowOld.reason, 'Mac 睡眠');
  assert.equal(rowOld.duration, '断开 1 分');
  assert.equal(rowOld.detail, '');

  // Missing offlineMs: shown as unknown, not as 不到 1 秒.
  const noTime = { device: 'd', macAt: 10, at: t, reason: 'network' };
  const sn = disconnectSummary([noTime]);
  assert.equal(sn.known, 0);
  assert.equal(sn.unknown, 1);
  assert.match(sn.lines[1], /^1 条记录都缺少有效时长/);
  const [rowNoTime] = disconnectRows([noTime]);
  assert.equal(rowNoTime.duration, '断开时长未知');
  assert.equal(rowNoTime.reason, '网络切换');

  // Missing reason/cause and invalid duration: named as missing, never a fault.
  const broken = { device: 'd', macAt: 11, offlineMs: -5, reason: 42, server: 'new_close' };
  const sb = disconnectSummary([broken]);
  assert.equal(sb.unknown, 1);
  assert.equal(sb.counts.missing, 1);
  assert.match(sb.lines[2], /原因缺失 1/);
  assert.match(sb.lines[4], /new_close 1/);
  const [rowBroken] = disconnectRows([broken], now);
  assert.equal(rowBroken.time, '时间未知');
  assert.equal(rowBroken.reason, '其他');
  assert.equal(rowBroken.duration, '断开时长未知');
  const noAt = disconnectRows([{ device: 'd', reason: 'sleep' }]);
  assert.equal(noAt[0].time, '时间未知');
  assert.equal(noAt[0].key, 'd-0');
  assert.equal(disconnectRows([{ device: 'd', reason: 'sleep' }, { device: 'd', reason: 'manual' }]).length, 2,
    'entries without macAt are not merged');
});

test('summary clamps sleep, excludes sleep/user from faults, and marks the sample cap', async () => {
  const { disconnectSummary } = await import('../../js/gateway-disconnects.js');
  const t = '2026-11-06T11:30:00.000Z';
  const s = disconnectSummary([
    { device: 'd', macAt: 1, at: t, offlineMs: 1000, sleptMs: 5000, reason: 'sleep' },
    { device: 'd', macAt: 2, at: t, offlineMs: 5000, sleptMs: 0, reason: 'local_stop' },
  ]);
  assert.equal(s.sleptMs, 1000, 'sleep longer than outage is clamped');
  assert.equal(s.awakeMs, 5000, 'slept is clamped to the outage, leaving 0 awake for the first drop');
  assert.equal(s.counts.sleep, 1);
  assert.equal(s.counts.user, 1);
  assert.match(s.lines[3], /全部为睡眠或主动断开/);
  // 20 records reach the retention limit; 19 do not.
  const many = (n) => Array.from({ length: n }, (_, i) => ({ device: 'd', macAt: i + 1, at: t, offlineMs: 1000, reason: 'network' }));
  assert.match(disconnectSummary(many(20)).lines[0], /已达上限/);
  assert.doesNotMatch(disconnectSummary(many(19)).lines[0], /已达上限/);
});
