// 设置 › 关于 (UD-03): the row wording for each component state.
import test from 'node:test';
import assert from 'node:assert/strict';
import { aboutRows, aboutSummary, aboutCoordination, aboutHandoff } from '../../js/about-model.js';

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


test('ptyd hot restart is blocked while supervise is stale and shows the ordered plan', () => {
  const rows = aboutRows([
    { name: 'supervise', label: '看护进程', pids: [7], build: '1.0.169-aaaaaaaa', current: false, restart: 'idle', why: '和服务一起重启' },
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.169-bbbbbbbb', current: false, restart: 'hot', why: '热交接升级终端守护进程', blockedBy: 'supervise', blockedReason: '旧版看护进程不识别无损交接标记，会误报终端已结束；请先重启看护进程并确认已是当前版本，再重启终端守护进程' },
    { name: 'serve', label: 'Argo 服务', pids: [1], build: '1.0.170-cccccccc', current: true },
  ]);
  assert.equal(rows[1].state, '等待先重启看护进程');
  assert.equal(rows[1].action, null);
  assert.match(rows[1].why, /旧版看护进程不识别无损交接标记/);
  const plan = aboutCoordination(rows);
  assert.ok(plan);
  assert.deepEqual(plan.steps.map((s) => s.state), ['current', 'pending', 'blocked']);
  assert.match(plan.steps[0].text, /不会强制关闭工作中的 Agent/);
  assert.match(plan.steps[2].text, /真实终端 ID 与 Agent 运行/);

  const doneSup = aboutRows([
    { name: 'supervise', label: '看护进程', pids: [1], current: true, build: '1.0.170-cccccccc' },
    { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.169-bbbbbbbb', current: false, restart: 'hot', why: '热交接升级终端守护进程' },
  ]);
  assert.equal(doneSup[1].action, 'restart');
  assert.deepEqual(aboutCoordination(doneSup).steps.map((s) => s.state), ['done', 'done', 'current']);
  assert.equal(aboutCoordination(aboutRows([{ name: 'ptyd', pids: [8], current: true }])), null);
});

test('handoff report wording is accurate for preserved, partial, unknown, canceled and failed', () => {
  assert.deepEqual(aboutHandoff({
    status: 'preserved', beforeTerminals: 19, keptTerminals: 19, beforeAgents: 4, keptAgents: 4,
  }), { tone: 'ok', text: '无损交接完成：保留 19/19 个终端、4/4 个 Agent。' });
  assert.deepEqual(aboutHandoff({
    status: 'preserved', beforeTerminals: 0, keptTerminals: 0, beforeAgents: 0, keptAgents: 0,
  }), { tone: 'ok', text: '无损交接完成：交接前没有终端或 Agent。' });
  const partial = aboutHandoff({
    status: 'partial', beforeTerminals: 19, keptTerminals: 17, beforeAgents: 4, keptAgents: 3,
  });
  assert.equal(partial.tone, 'warn');
  assert.match(partial.text, /保留 17\/19 个终端、3\/4 个 Agent/);
  assert.match(partial.text, /2 个终端、1 个 Agent 未确认保留/);
  const unknown = aboutHandoff({
    status: 'unknown', beforeTerminals: 19, beforeAgents: 4, reason: '交接后无法确认终端列表：仍有终端等待接管',
  });
  assert.equal(unknown.tone, 'warn');
  assert.match(unknown.text, /无法确认无损交接的保留情况/);
  assert.match(unknown.text, /交接前 19 个终端、4 个 Agent/);
  assert.doesNotMatch(unknown.text, /全部终端已结束|全部结束/);
  assert.deepEqual(aboutHandoff({ status: 'canceled' }), { tone: 'info', text: '已取消无损重启，终端守护进程未重启。' });
  const failed = aboutHandoff({ status: 'failed', reason: '未执行无损交接：有 1 个终端正在等待界面就绪' });
  assert.equal(failed.tone, 'bad');
  assert.match(failed.text, /无损重启未完成：未执行无损交接/);
  assert.deepEqual(aboutHandoff({ status: 'queued' }), { tone: 'info', text: '已请求无损重启终端守护进程，等待执行…' });
  assert.match(aboutHandoff({ status: 'running' }).text, /交接后核对同主机终端与 Agent 保留情况/);
  assert.equal(aboutHandoff(null), null);
});
