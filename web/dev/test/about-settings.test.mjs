import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settle } from './support/settings-fixture.mjs';

const { aboutSettings } = await import('../../js/about-settings.js');
const { bus } = await import('../../js/util.js');

test('aboutSettings handles supervise stack-restart reconnect, 4xx errors, gaveUp retry, and server self-update', async () => {
  const timers = [];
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
      if (compMode === 'offline') {
        throw new TypeError('Failed to fetch');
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
        throw Object.assign(new Error('组件忙碌拒绝重启'), { status: 400 });
      }
      // Simulate immediate disconnect as _restart-stack tears down serve
      compMode = 'offline';
      throw new TypeError('Failed to fetch');
    },
    cancelComponentRestart: async () => ({}),
  };

  const box = new El('div');
  aboutSettings(box, {
    api: fakeApi,
    argoUpdate: true,
    setTimer: (fn) => { timers.push(fn); return timers.length; },
    clearTimer: () => {},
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

  // 400 error surfaces via setActError and re-enables button instead of entering reconnect loop
  retryPtydBtn.click();
  await settle();
  assert.equal(retryPtydBtn.disabled, false);
  assert.match(box.textContent, /组件忙碌拒绝重启/);

  // Clicking supervise ("空闲时重启") matches 'supervise' (not 'supervisor'), enters reconnect loop, and recovers!
  const supBtn = all(box).find((n) => n.tagName === 'BUTTON' && n.textContent === '空闲时重启');
  assert.ok(supBtn);
  supBtn.click();
  await settle();
  assert.match(box.textContent, /看护进程与服务正在重启，重连后自动刷新/);
  assert.ok(timers.length > 0, 'scheduled supervisor reconnect timer');

  // First reconnect poll still offline -> reschedules
  timers.shift()();
  await settle();
  assert.ok(timers.length > 0);

  // Second reconnect poll succeeds -> renders all components current
  compMode = 'reconnected';
  timers.shift()();
  await settle();
  assert.match(box.textContent, /所有组件都在运行当前版本/);
  assert.deepEqual(restartedNames, ['ptyd', 'supervise']);

  // Closing settings stops any future timers
  bus.emit('settings-visibility', false);
});
