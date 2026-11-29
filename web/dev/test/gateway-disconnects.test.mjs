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
