import test from 'node:test';
import assert from 'node:assert/strict';
import { all, settle } from './support/settings-fixture.mjs';

const { herdrCoreSettings } = await import('../../js/herdr-core-settings.js');

function findButton(root, label) {
  return all(root).find((el) => el.tagName === 'BUTTON' && el.textContent.trim() === label);
}

test('herdrCoreSettings renders runtime status without null/undefined text and supports latest & versioned updates', async () => {
  const calls = [];
  let statusPayload = {
    running: true,
    version: '0.1.22',
    pid: 4321,
    uptimeMs: 3600_000,
    live: 2,
    finished: 0,
    socket: '/tmp/test-hc.sock',
    owned: false,
    holders: [{ pid: 4322, instance: 'i1', current: true, terminals: 2 }],
    binaryPath: '/usr/local/bin/herdr-core',
    binaryVersion: '0.1.22',
    seedVersion: '0.1.22',
  };

  const fakeApi = {
    herdrCoreRuntime: async () => {
      calls.push({ op: 'status' });
      return statusPayload;
    },
    updateHerdrCoreRuntime: async (body) => {
      calls.push({ op: 'update', body });
      statusPayload = { ...statusPayload, version: body.version || '0.1.23', binaryVersion: body.version || '0.1.23' };
      return {
        previousVersion: '0.1.22',
        version: body.version || '0.1.23',
        restarted: true,
        live: 2,
      };
    },
  };

  const root = herdrCoreSettings({ api: fakeApi });
  await settle();

  assert.equal(calls.length, 1);
  assert.equal(calls[0].op, 'status');
  const text = root.textContent;
  assert.match(text, /终端运行时（herdr-core）/);
  assert.match(text, /运行中/);
  assert.match(text, /v0\.1\.22/);
  assert.match(text, /PID 4321/);
  assert.doesNotMatch(text, /\b(null|undefined)\b/);
  assert.doesNotMatch(text, /\b(loomd|Loom)\b/);

  // Invalid version is rejected client-side without calling POST.
  const versionInput = all(root).find((el) => el.tagName === 'INPUT' && el.getAttribute('type') === 'text');
  const applyBtn = findButton(root, '安装 / 切换');
  assert.ok(versionInput && applyBtn);
  versionInput.value = 'bad/version';
  applyBtn.click();
  await settle();
  assert.equal(calls.length, 1);
  const feedback = all(root).find((el) => el.classList.contains('hc-feedback'));
  assert.equal(feedback.hidden, false);
  assert.equal(feedback.dataset.kind, 'error');

  // Valid version + force calls POST /api/runtime/herdr-core/update and refreshes status.
  const forceBox = all(root).find((el) => el.tagName === 'INPUT' && el.getAttribute('type') === 'checkbox');
  versionInput.value = 'v0.1.21';
  forceBox.checked = true;
  applyBtn.click();
  await settle();

  const updCall = calls.find((c) => c.op === 'update');
  assert.deepEqual(updCall, { op: 'update', body: { version: '0.1.21', force: true } });
  assert.equal(versionInput.value, '');
  assert.equal(forceBox.checked, false);
  assert.match(root.textContent, /v0\.1\.21/);

  // Update-to-latest button sends empty body {}.
  const latestBtn = findButton(root, '更新到最新');
  assert.ok(latestBtn);
  latestBtn.click();
  await settle();
  assert.deepEqual(calls.filter((c) => c.op === 'update')[1], { op: 'update', body: {} });
  assert.match(root.textContent, /v0\.1\.23/);
});

test('herdrCoreSettings handles empty {} payload and status fetch errors gracefully', async () => {
  const rootEmpty = herdrCoreSettings({
    api: {
      herdrCoreRuntime: async () => ({}),
      updateHerdrCoreRuntime: async () => ({}),
    },
  });
  await settle();
  assert.match(rootEmpty.textContent, /未启动/);
  assert.doesNotMatch(rootEmpty.textContent, /\b(null|undefined)\b/);

  const rootErr = herdrCoreSettings({
    api: {
      herdrCoreRuntime: async () => { throw new Error('network unavailable'); },
      updateHerdrCoreRuntime: async () => ({}),
    },
  });
  await settle();
  assert.match(rootErr.textContent, /读取失败/);
  assert.match(rootErr.textContent, /network unavailable/);
  assert.doesNotMatch(rootErr.textContent, /\b(null|undefined)\b/);
});
