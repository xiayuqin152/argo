import test from 'node:test';
import assert from 'node:assert/strict';
import { ApiError, LINK_WRITE_REFUSED } from '../../js/api.js';
import {
  argoRuntimeCardView,
  createArgoUpdater,
  formatArgoVersion,
  isTransientDisconnectError,
} from '../../js/argo-update-model.js';

test('formatArgoVersion normalizes semver and dev builds cleanly', () => {
  assert.equal(formatArgoVersion({ version: '1.0.106', build: 5263 }), 'v1.0.106');
  assert.equal(formatArgoVersion({ version: 'v1.0.106', build: 5263 }, { withBuild: true }), 'v1.0.106（build 5263）');
  assert.equal(formatArgoVersion({ version: 'dev', build: 0 }, { withBuild: true }), 'dev');
  assert.equal(formatArgoVersion(null), '');
});

test('isTransientDisconnectError matches real api.js ApiError(0) drops and rejects HTTP 4xx/5xx refusals', () => {
  assert.equal(isTransientDisconnectError(new ApiError(0, '无法连接 Argo', null, 'POST /api/runtime/argo/update')), true);
  assert.equal(isTransientDisconnectError(new ApiError(0, '请求超时（15 秒内没有收到响应）', null, 'GET /api/runtime/argo')), true);
  assert.equal(isTransientDisconnectError(new ApiError(0, '响应中断（30 秒没有收到新数据）', null, 'GET /api/runtime/argo')), true);
  assert.equal(isTransientDisconnectError(new ApiError(0, LINK_WRITE_REFUSED, null)), true);
  assert.equal(isTransientDisconnectError(Object.assign(new Error('offline'), { code: 'host_offline', status: 503 })), true);
  assert.equal(isTransientDisconnectError(Object.assign(new Error('bad gateway'), { status: 502 })), true);
  assert.equal(isTransientDisconnectError(new TypeError('Failed to fetch')), true);
  assert.equal(isTransientDisconnectError(new ApiError(409, '另一个升级正在进行', { error: '另一个升级正在进行' })), false);
  assert.equal(isTransientDisconnectError(new ApiError(403, '禁止访问', { error: '禁止访问' })), false);
  assert.equal(isTransientDisconnectError(new ApiError(507, '磁盘已满', { error: '磁盘已满' })), false);
});

test('argoRuntimeCardView covers current, available, blockedByRollback, unsupervised, checkError, and error-over-updating priority', () => {
  const base = {
    supported: true,
    supervised: true,
    canUpdate: true,
    updating: false,
    current: { version: '1.0.105', build: 5262 },
    rolledBack: [],
  };
  const idle = argoRuntimeCardView({ status: base, phase: 'idle' });
  assert.equal(idle.versionDetail, 'v1.0.105（build 5262）');
  assert.equal(idle.checkButton.label, '检查更新');
  assert.equal(idle.updateButton, null);
  assert.equal(idle.note, null);

  const avail = argoRuntimeCardView({
    status: { ...base, checked: true, status: 'available', available: true, latest: { version: '1.0.106', build: 5263 } },
    phase: 'idle',
  });
  assert.equal(avail.updateButton.label, '升级到 v1.0.106');
  assert.equal(avail.updateButton.primary, true);
  assert.match(avail.note.text, /终端与运行中会话不会中断/);

  const rb = argoRuntimeCardView({
    status: {
      ...base,
      canUpdate: false,
      checked: true,
      status: 'rolled_back',
      blockedByRollback: true,
      rollbackReason: '健康检查失败',
      latest: { version: '1.0.106', build: 5263 },
    },
    phase: 'idle',
  });
  assert.equal(rb.updateButton, null);
  assert.match(rb.note.text, /argo rollbacks clear/);

  // Unsupervised Linux daemon omits dead Check Update button and shows guidance
  const unsup = argoRuntimeCardView({
    status: { ...base, supervised: false, canUpdate: false, reason: 'argo serve 未受看护' },
    phase: 'idle',
  });
  assert.equal(unsup.checkButton, null);
  assert.equal(unsup.updateButton, null);
  assert.equal(unsup.note.text, 'argo serve 未受看护');

  // Timeout error takes precedence over stale status.updating=true so retry remains enabled
  const errOverUpdating = argoRuntimeCardView({
    status: { ...base, updating: true },
    phase: 'idle',
    error: '服务端升级耗时超过预期',
  });
  assert.equal(errOverUpdating.checkButton.disabled, false);
  assert.equal(errOverUpdating.note.tone, 'bad');
});

test('createArgoUpdater handles ApiError(0) handover drops, pre-dial notSent refusals, external updating=true auto-poll, and supervisor rollback', async () => {
  const timers = [];
  const toasts = [];
  let pollStep = 0;

  const fakeApi = {
    argoRuntime: async ({ check = false } = {}) => {
      if (check) {
        return {
          supported: true,
          supervised: true,
          canUpdate: true,
          updating: false,
          current: { version: '1.0.105', build: 5262 },
          checked: true,
          status: 'available',
          available: true,
          latest: { version: '1.0.106', build: 5263 },
          latestSha256: 'aaaa1111',
          rolledBack: [],
        };
      }
      pollStep += 1;
      if (pollStep === 1) {
        return {
          supported: true,
          supervised: true,
          canUpdate: true,
          updating: false,
          current: { version: '1.0.105', build: 5262 },
          rolledBack: [],
        };
      }
      if (pollStep === 2) {
        return {
          supported: true,
          supervised: true,
          canUpdate: false,
          updating: true,
          current: { version: '1.0.105', build: 5262 },
          rolledBack: [],
        };
      }
      if (pollStep === 3) {
        throw new ApiError(0, '无法连接 Argo', null, 'GET /api/runtime/argo');
      }
      return {
        supported: true,
        supervised: true,
        canUpdate: true,
        updating: false,
        current: { version: '1.0.106', build: 5263 },
        rolledBack: [],
      };
    },
    updateArgoRuntime: async () => {
      // Simulate connection drop mid-flight as produced by api.js!
      throw Object.assign(new ApiError(0, '无法连接 Argo', null, 'POST /api/runtime/argo/update'), { mayHaveBeenDelivered: true });
    },
  };

  const updater = createArgoUpdater({
    getApi: () => fakeApi,
    onToast: (msg, kind) => toasts.push([msg, kind]),
    setTimer: (fn) => { timers.push(fn); return timers.length; },
    clearTimer: () => {},
  });

  await updater.load('dev-1');
  await updater.check('dev-1');
  await updater.update('dev-1', 'SG 开发机');
  assert.equal(updater.get('dev-1').phase, 'reconnecting');

  while (timers.length) {
    timers.shift()();
    await new Promise((r) => setImmediate(r));
  }
  assert.equal(updater.get('dev-1').phase, 'idle');
  assert.equal(updater.get('dev-1').status.current.build, 5263);
  assert.deepEqual(toasts, [['SG 开发机：Argo 服务端已升级到 v1.0.106', 'ok']]);

  // Pre-dial notSent=true (e.g. writesPaused / pre-dial host_offline) fails immediately without entering reconnecting!
  const preDialUpdater = createArgoUpdater({
    getApi: () => ({
      argoRuntime: async () => ({
        supported: true,
        supervised: true,
        canUpdate: true,
        updating: false,
        current: { version: '1.0.105', build: 5262 },
        available: true,
        latest: { version: '1.0.106', build: 5263 },
        rolledBack: [],
      }),
      updateArgoRuntime: async () => {
        throw Object.assign(new ApiError(0, LINK_WRITE_REFUSED, null), { notSent: true });
      },
    }),
    setTimer: (fn) => { timers.push(fn); return timers.length; },
    clearTimer: () => {},
  });
  await preDialUpdater.load('dev-ns');
  await preDialUpdater.update('dev-ns', 'SG 开发机');
  assert.equal(preDialUpdater.get('dev-ns').phase, 'idle');
  assert.match(preDialUpdater.get('dev-ns').error, /没有发送/);
  assert.equal(timers.length, 0);

  // External CLI upgrade (load sees updating:true) auto-polls to completion without getting stuck!
  let extStep = 0;
  const extUpdater = createArgoUpdater({
    getApi: () => ({
      argoRuntime: async () => {
        extStep += 1;
        if (extStep === 1) {
          return { supported: true, supervised: true, canUpdate: false, updating: true, current: { version: '1.0.105', build: 5262 }, rolledBack: [] };
        }
        return { supported: true, supervised: true, canUpdate: true, updating: false, current: { version: '1.0.106', build: 5263 }, rolledBack: [] };
      },
    }),
    setTimer: (fn) => { timers.push(fn); return timers.length; },
    clearTimer: () => {},
  });
  await extUpdater.load('dev-ext', 'SG 开发机');
  assert.equal(extUpdater.get('dev-ext').phase, 'reconnecting');
  while (timers.length) {
    timers.shift()();
    await new Promise((r) => setImmediate(r));
  }
  assert.equal(extUpdater.get('dev-ext').phase, 'idle');
  assert.equal(extUpdater.get('dev-ext').status.current.build, 5263);

  // Rollback scenario: POST returns 502, daemon comes back on 5263 with rolledBack sha match.
  const rbUpdater = createArgoUpdater({
    getApi: () => ({
      argoRuntime: async () => ({
        supported: true,
        supervised: true,
        canUpdate: true,
        updating: false,
        current: { version: '1.0.106', build: 5263 },
        available: true,
        latest: { version: '1.0.107', build: 5264 },
        latestSha256: 'badbad99',
        rolledBack: [{ sha256: 'badbad99', reason: '启动崩溃退出 7' }],
      }),
      updateArgoRuntime: async () => {
        throw Object.assign(new Error('Bad Gateway'), { status: 502 });
      },
    }),
    setTimer: (fn) => { timers.push(fn); return timers.length; },
    clearTimer: () => {},
  });
  await rbUpdater.load('dev-2');
  await rbUpdater.update('dev-2', 'SG 开发机');
  while (timers.length) {
    timers.shift()();
    await new Promise((r) => setImmediate(r));
  }
  assert.equal(rbUpdater.get('dev-2').phase, 'idle');
  assert.match(rbUpdater.get('dev-2').error, /看护进程已自动回滚.*启动崩溃退出 7/);
});
