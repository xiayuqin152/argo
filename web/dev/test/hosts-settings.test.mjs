import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, settle } from './support/settings-fixture.mjs';

const { renderHostsSettings } = await import('../../js/hosts-settings.js');
const { createArgoUpdater } = await import('../../js/argo-update-model.js');

test('renderHostsSettings shows legacy hint on older remote and one-click upgrade on capable remote across redraws', async () => {
  const LOCAL = 'local-mac';
  const OLD_REM = 'old-linux';
  const NEW_REM = 'new-linux';

  let newRemOnline = true;
  let currentBuild = { version: '1.0.105', build: 5262 };
  const timers = [];

  const views = () => [
    { id: LOCAL, name: '本地', kind: 'local', state: 'online', online: true, address: '', capabilities: ['desktop.router'], action: null },
    { id: OLD_REM, name: '旧版开发机', kind: 'remote', state: 'online', online: true, address: '198.51.100.1:3432', capabilities: ['agents.attention'], action: null },
    {
      id: NEW_REM,
      name: '主力开发机',
      kind: 'remote',
      state: newRemOnline ? 'online' : 'connecting',
      online: newRemOnline,
      address: '198.51.100.2:3432',
      capabilities: ['agents.attention', 'runtime.argo-update'],
      action: null,
    },
  ];

  const box = new El('div');
  const updater = createArgoUpdater({
    getApi: (id) => {
      assert.equal(id, NEW_REM, 'only the capable remote host is queried');
      return {
        argoRuntime: async ({ check = false } = {}) => ({
          supported: true,
          supervised: true,
          canUpdate: true,
          updating: false,
          current: currentBuild,
          checked: check,
          ...(check ? {
            status: 'available',
            available: true,
            latest: { version: '1.0.106', build: 5263 },
            latestSha256: '1234abcd',
          } : {}),
          rolledBack: [],
        }),
        updateArgoRuntime: async () => {
          newRemOnline = false;
          return {
            status: 'restarted',
            current: { version: '1.0.105', build: 5262 },
            target: { version: '1.0.106', build: 5263 },
            sha256: '1234abcd',
            restarted: true,
          };
        },
      };
    },
    onChange: () => render(),
    setTimer: (fn) => { timers.push(fn); return timers.length; },
    clearTimer: () => {},
  });

  function render() {
    renderHostsSettings(box, {
      getViews: views,
      inNativeShell: true,
      authFailed: () => false,
      hostAction: () => {},
      updater,
    });
  }

  render();
  await settle();

  const cards = () => all(box).filter((n) => n.classList.contains('host-card'));
  assert.equal(cards().length, 3);
  assert.doesNotMatch(box.textContent, /\b(null|undefined|loomd|Loom)\b/);

  // Local Mac has no server update controls; old remote shows one-time CLI upgrade guidance.
  assert.doesNotMatch(cards()[0].textContent, /检查更新|argo update/);
  assert.match(cards()[1].textContent, /执行一次 argo update/);

  // Capable Linux remote displays running version and check button.
  assert.match(cards()[2].textContent, /v1\.0\.105（build 5262）/);
  const checkBtn = all(cards()[2]).find((n) => n.tagName === 'BUTTON' && n.textContent === '检查更新');
  assert.ok(checkBtn);
  checkBtn.click();
  await settle();

  const upBtn = all(cards()[2]).find((n) => n.tagName === 'BUTTON' && n.textContent === '升级到 v1.0.106');
  assert.ok(upBtn);
  upBtn.click();
  await settle();

  // Even while newRemOnline is false ('connecting') during restart, reconnecting status stays visible!
  assert.match(cards()[2].textContent, /等待重连…/);
  assert.match(cards()[2].textContent, /服务端正在切换到 v1\.0\.106/);

  newRemOnline = true;
  currentBuild = { version: '1.0.106', build: 5263 };
  while (timers.length) {
    timers.shift()();
    await settle();
  }

  assert.match(cards()[2].textContent, /v1\.0\.106（build 5263）/);
  assert.match(cards()[2].textContent, /已升级到 v1\.0\.106（build 5263）/);
});
