import test from 'node:test';
import assert from 'node:assert/strict';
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

test('isTransientDisconnectError distinguishes link handover drops from HTTP 4xx/5xx refusals', () => {
  assert.equal(isTransientDisconnectError(Object.assign(new Error('offline'), { code: 'host_offline', status: 503 })), true);
  assert.equal(isTransientDisconnectError(Object.assign(new Error('paused'), { code: 'LINK_WRITE_REFUSED' })), true);
  assert.equal(isTransientDisconnectError(Object.assign(new Error('bad gateway'), { status: 502 })), true);
  assert.equal(isTransientDisconnectError(new TypeError('Failed to fetch')), true);
  assert.equal(isTransientDisconnectError(Object.assign(new Error('另一个升级正在进行'), { status: 409 })), false);
  assert.equal(isTransientDisconnectError(Object.assign(new Error('禁止访问'), { status: 403 })), false);
  assert.equal(isTransientDisconnectError(Object.assign(new Error('磁盘已满'), { status: 507 })), false);
});

test('argoRuntimeCardView covers current, available, blockedByRollback, unsupervised, and checkError states', () => {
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

  const unsup = argoRuntimeCardView({
    status: { ...base, supervised: false, canUpdate: false, reason: 'argo serve 未受看护' },
    phase: 'idle',
  });
  assert.equal(unsup.updateButton, null);
  assert.equal(unsup.note.text, 'argo serve 未受看护');

  const chkErr = argoRuntimeCardView({
    status: { ...base, checked: true, checkError: 'dial tcp timeout' },
    phase: 'idle',
  });
  assert.equal(chkErr.checkButton.label, '重试检查');
  assert.equal(chkErr.note.tone, 'bad');
});

test('createArgoUpdater completes supervised upgrade across transient offline polls and detects supervisor rollback', async () => {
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
        // Settle window: old serve still draining with updating=true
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
        // Tunnel reconnecting
        throw Object.assign(new Error('离线'), { code: 'host_offline', status: 503 });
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
    updateArgoRuntime: async () => ({
      status: 'restarted',
      current: { version: '1.0.105', build: 5262 },
      target: { version: '1.0.106', build: 5263 },
      sha256: 'aaaa1111',
      restarted: true,
    }),
  };

  const updater = createArgoUpdater({
    getApi: () => fakeApi,
    onToast: (msg, kind) => toasts.push([msg, kind]),
    setTimer: (fn) => { timers.push(fn); return timers.length; },
    clearTimer: () => {},
  });

  await updater.load('dev-1');
  assert.equal(updater.get('dev-1').status.current.build, 5262);

  await updater.check('dev-1');
  assert.equal(updater.get('dev-1').status.available, true);

  await updater.update('dev-1', 'SG 开发机');
  assert.equal(updater.get('dev-1').phase, 'reconnecting');

  while (timers.length) {
    const fn = timers.shift();
    fn();
    await new Promise((r) => setImmediate(r));
  }

  assert.equal(updater.get('dev-1').phase, 'idle');
  assert.equal(updater.get('dev-1').status.current.build, 5263);
  assert.match(updater.get('dev-1').summary.text, /v1\.0\.106（build 5263）/);
  assert.deepEqual(toasts, [['SG 开发机：Argo 服务端已升级到 v1.0.106', 'ok']]);

  // Rollback scenario: POST cuts link (502), daemon comes back on 5262 with rolledBack sha match.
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
  assert.equal(rbUpdater.get('dev-2').phase, 'reconnecting');
  while (timers.length) {
    timers.shift()();
    await new Promise((r) => setImmediate(r));
  }
  assert.equal(rbUpdater.get('dev-2').phase, 'idle');
  assert.match(rbUpdater.get('dev-2').error, /看护进程已自动回滚.*启动崩溃退出 7/);
});
