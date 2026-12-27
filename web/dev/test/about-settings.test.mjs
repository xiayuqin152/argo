import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settle } from './support/settings-fixture.mjs';
import { ApiError } from '../../js/api.js';
import { setCaps } from '../../js/caps.js';
import { setHostDirectory } from '../../js/host-client.js';

const { aboutSettings, activeHostSupportsArgoUpdate } = await import('../../js/about-settings.js');
const { bus } = await import('../../js/util.js');

test('activeHostSupportsArgoUpdate does not bleed page-host capability onto remote hosts without capabilities', () => {
  setCaps(['runtime.argo-update']);
  setHostDirectory([
    { id: 'self', name: '本地', kind: 'local', state: 'online', capabilities: [] },
    { id: 'rem-legacy', name: '旧远程', kind: 'remote', state: 'online', capabilities: [] },
    { id: 'rem-modern', name: '新远程', kind: 'remote', state: 'online', capabilities: ['runtime.argo-update'] },
  ]);
  assert.equal(activeHostSupportsArgoUpdate('self'), true);
  assert.equal(activeHostSupportsArgoUpdate('rem-legacy'), false);
  assert.equal(activeHostSupportsArgoUpdate('rem-modern'), true);
  setCaps([]);
});

test('aboutSettings handles supervise pre-Tick 202 + ApiError(0) disconnect reconnect, 4xx errors, gaveUp retry, and host-switch disposal', async () => {
  const timers = new Map();
  let nextTimerID = 1;
  let compMode = 'initial';
  let restartedNames = [];

  const fakeApi = {
    argoRuntime: async ({ check = false } = {}) => ({
      supported: true,
      supervised: true,
      canUpdate: true,
      updating: false,
      current: { version: '1.0.105', build: 5262 },
      checked: check,
      ...(check ? {
        status: 'current',
        available: false,
        latest: { version: '1.0.105', build: 5262 },
      } : {}),
      rolledBack: [],
    }),
    updateArgoRuntime: async () => ({ status: 'current', restarted: false }),
    components: async () => {
      if (compMode === 'pre-tick') {
        return {
          components: [
            { name: 'supervise', label: '看护进程', pids: [7], build: '1.0.90', current: false, restart: 'idle', pending: true, waiting: '' },
            { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.105', current: true },
          ],
        };
      }
      if (compMode === 'offline') {
        throw new ApiError(0, '无法连接 Argo', null, 'GET /api/components');
      }
      if (compMode === 'reconnected') {
        return {
          components: [
            { name: 'supervise', label: '看护进程', pids: [10], build: '1.0.105', current: true },
            { name: 'serve', label: 'Argo 服务', pids: [11], build: '1.0.105', current: true },
          ],
        };
      }
      return {
        components: [
          { name: 'supervise', label: '看护进程', pids: [7], build: '1.0.90', current: false, restart: 'idle', why: '和服务一起重启' },
          { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74', current: false, restart: 'idle', pending: false, gaveUp: true, error: '重启失败 3 次，已放弃：忙碌' },
          { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.105', current: true },
        ],
      };
    },
    restartComponent: async (name) => {
      restartedNames.push(name);
      if (name === 'ptyd') {
        throw new ApiError(400, '组件忙碌拒绝重启', { error: '组件忙碌拒绝重启' });
      }
      // Match real 202 response from POST /api/components/supervise/restart before 10s Board.Tick!
      compMode = 'pre-tick';
      return {
        components: [
          { name: 'supervise', label: '看护进程', pids: [7], build: '1.0.90', current: false, restart: 'idle', pending: true, waiting: '' },
          { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.105', current: true },
        ],
      };
    },
    cancelComponentRestart: async () => ({}),
  };

  const runNextTimer = () => {
    const first = timers.entries().next().value;
    assert.ok(first, 'expected scheduled timer');
    timers.delete(first[0]);
    first[1]();
  };

  const box = new El('div');
  const dispose = aboutSettings(box, {
    api: fakeApi,
    argoUpdate: true,
    setTimer: (fn) => { const id = nextTimerID++; timers.set(id, fn); return id; },
    clearTimer: (id) => { timers.delete(id); },
  });
  await settle();

  assert.doesNotMatch(box.textContent, /\b(null|undefined|loomd|Loom)\b/);
  assert.match(box.textContent, /Argo 服务端更新/);
  assert.match(box.textContent, /v1\.0\.105（build 5262）/);

  // gaveUp row shows one-click retry button ("重试重启") without duplicate "重启失败：" prefix
  assert.match(box.textContent, /重启失败 3 次，已放弃：忙碌/);
  assert.doesNotMatch(box.textContent, /重启失败：重启失败/);
  const retryPtydBtn = all(box).find((n) => n.tagName === 'BUTTON' && n.textContent === '重试重启');
  assert.ok(retryPtydBtn);

  // 400 error surfaces via setActError and re-enables button
  retryPtydBtn.click();
  await settle();
  assert.equal(retryPtydBtn.disabled, false);
  assert.match(box.textContent, /组件忙碌拒绝重启/);

  // Clicking supervise ("空闲时重启") stays in reconnect mode across pre-Tick 200 AND ApiError(0) drop!
  const supBtn = all(box).find((n) => n.tagName === 'BUTTON' && n.textContent === '空闲时重启');
  assert.ok(supBtn);
  supBtn.click();
  await settle();
  assert.match(box.textContent, /看护进程与服务正在重启，重连后自动刷新/);
  assert.ok(timers.size > 0);

  // Poll 1: pre-Tick HTTP 200 (supervise still pending:true, waiting:'') -> stays in reconnect loop!
  runNextTimer();
  await settle();
  assert.match(box.textContent, /看护进程与服务正在重启，重连后自动刷新/);
  assert.ok(timers.size > 0);

  // Poll 2: _restart-stack tears down serve -> ApiError(0, '无法连接 Argo') -> stays in reconnect loop!
  compMode = 'offline';
  runNextTimer();
  await settle();
  assert.ok(timers.size > 0);

  // Poll 3: new serve comes up -> supervise current:true!
  compMode = 'reconnected';
  runNextTimer();
  await settle();
  assert.match(box.textContent, /所有组件都在运行当前版本/);
  assert.deepEqual(restartedNames, ['ptyd', 'supervise']);

  dispose();
  assert.equal(timers.size, 0);
  bus.emit('settings-visibility', false);
});

test('aboutSettings renders 无损重启 button for hot ptyd and fast-polls at 600ms until current', async () => {
  const timers = new Map();
  let nextTimerID = 1;
  let lastDelay = 0;
  let phase = 'stale';

  const fakeApi = {
    argoRuntime: async () => ({ supported: false }),
    components: async () => ({
      components: phase === 'current'
        ? [
          { name: 'ptyd', label: '终端守护进程', pids: [20], build: '1.0.170', current: true },
          { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.170', current: true },
        ]
        : [
          { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74-adbd641d', current: false, restart: 'hot', why: '热交接升级终端守护进程，现有终端与 Agent 会话保持不断连' },
          { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.170', current: true },
        ],
    }),
    restartComponent: async (name) => {
      assert.equal(name, 'ptyd');
      return {
        components: [
          { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74-adbd641d', current: false, restart: 'hot', pending: true, waiting: '' },
          { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.170', current: true },
        ],
      };
    },
    cancelComponentRestart: async () => ({}),
  };

  const box = new El('div');
  const dispose = aboutSettings(box, {
    api: fakeApi,
    argoUpdate: false,
    setTimer: (fn, ms) => { lastDelay = ms; const id = nextTimerID++; timers.set(id, fn); return id; },
    clearTimer: (id) => { timers.delete(id); },
  });
  await settle();

  const hotBtn = all(box).find((n) => n.tagName === 'BUTTON' && n.textContent === '无损重启');
  assert.ok(hotBtn, 'expected 无损重启 button for restart:hot ptyd');
  hotBtn.click();
  await settle();

  assert.match(box.textContent, /正在无损重启/);
  assert.equal(lastDelay, 600, 'active hot restart should fast-poll at 600ms instead of 5000ms');

  // If attempt 1 errored (pending:true, error:'...', waiting:''), backoff uses 5000ms instead of 600ms!
  phase = 'errored';
  fakeApi.components = async () => ({
    components: phase === 'errored'
      ? [
        { name: 'ptyd', label: '终端守护进程', pids: [8], build: '1.0.74-adbd641d', current: false, restart: 'hot', pending: true, waiting: '', error: '暂时忙碌' },
        { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.170', current: true },
      ]
      : [
        { name: 'ptyd', label: '终端守护进程', pids: [20], build: '1.0.170', current: true },
        { name: 'serve', label: 'Argo 服务', pids: [9], build: '1.0.170', current: true },
      ],
  });
  let [, fn] = timers.entries().next().value;
  timers.clear();
  fn();
  await settle();
  assert.equal(lastDelay, 5000, 'errored pending row should back off to 5000ms instead of 600ms');

  phase = 'current';
  [, fn] = timers.entries().next().value;
  timers.clear();
  fn();
  await settle();
  assert.match(box.textContent, /所有组件都在运行当前版本/);

  dispose();
});

