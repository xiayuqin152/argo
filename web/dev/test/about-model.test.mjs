// 设置 › 关于 (UD-03): the row wording for each component state.
import test from 'node:test';
import assert from 'node:assert/strict';
import { aboutRows, aboutSummary } from '../../js/about-model.js';

test('rows say which components run an older build and what can be done', () => {
  const rows = aboutRows([
    { name: 'supervise', label: '看护进程', pids: [7], build: '0.1.0-c8f937e6', current: false, restart: 'idle', why: '和服务一起重启' },
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '0.1.0-557ac640', current: false, deleted: true, restart: 'idle', pending: true, waiting: '还有 3 个终端' },
    { name: 'vscode', label: '编辑器守护进程', pids: [9], build: 'x', current: false, restart: 'idle', pending: true, error: '10 秒内没有退出' },
    { name: 'agents', label: 'Agent 包装进程', pids: [10, 11], build: '0.1.0-557ac640', current: false, why: '续接后用新版本' },
    { name: 'serve', label: 'Argo 服务', pids: [1], build: '0.2.0-abcdef12', current: true },
  ]);
  assert.deepEqual(rows.map((r) => [r.title, r.state, r.action]), [
    ['看护进程', '仍在旧版本', 'restart'],
    ['终端守护进程', '等空闲后重启：还有 3 个终端', 'cancel'],
    ['编辑器守护进程', '重启失败：10 秒内没有退出', 'cancel'],
    ['Agent 包装进程（2 个）', '仍在旧版本', null],
    ['Argo 服务', '当前版本', null],
  ]);
  assert.equal(rows[3].why, '续接后用新版本');
  assert.match(aboutSummary(rows), /^4 个组件仍在运行旧版本/);
  assert.equal(aboutSummary(rows.slice(4)), '所有组件都在运行当前版本。');
  assert.deepEqual(aboutRows(undefined), []);
});

test('a stale binary that was pruned says so', () => {
  const [row] = aboutRows([{ name: 'ptyd', label: '终端守护进程', pids: [8], current: false, deleted: true }]);
  assert.equal(row.state, '仍在旧版本（二进制已被删除）');
  assert.equal(row.build, '未知');
});

test('gaveUp component exposes one-click retry without duplicating error prefix', () => {
  const rows = aboutRows([
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '0.1.0', current: false, restart: 'idle', pending: false, gaveUp: true, error: '重启失败 3 次，已放弃：10 秒内没有退出' },
    { name: 'supervise', label: '看护进程', pids: [7], build: '0.1.0', current: false, restart: 'idle', pending: false, gaveUp: true, error: '端口占用' },
  ]);
  assert.deepEqual(rows.map((r) => [r.title, r.state, r.action, r.gaveUp]), [
    ['终端守护进程', '重启失败 3 次，已放弃：10 秒内没有退出', 'restart', true],
    ['看护进程', '重启失败：端口占用', 'restart', true],
  ]);
});

test('lossless hot-restart ptyd row distinguishes hot mode, active state, transient launch wait, and retry error backoff', () => {
  const rows = aboutRows([
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74-adbd641d', current: false, restart: 'hot', why: '热交接升级终端守护进程，现有终端与 Agent 会话保持不断连' },
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74-adbd641d', current: false, restart: 'hot', pending: true, waiting: '' },
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74-adbd641d', current: false, restart: 'hot', pending: true, waiting: '有 1 个终端正在等待目录信任确认' },
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74-adbd641d', current: false, restart: 'hot', pending: true, error: '瞬态失败' },
  ]);
  assert.deepEqual(rows.map((r) => [r.state, r.action, r.restartMode, r.waiting, r.hasError]), [
    ['仍在旧版本', 'restart', 'hot', false, false],
    ['正在无损重启', 'cancel', 'hot', false, false],
    ['等待就绪后重启：有 1 个终端正在等待目录信任确认', 'cancel', 'hot', true, false],
    ['重启失败：瞬态失败', 'cancel', 'hot', false, true],
  ]);
});

