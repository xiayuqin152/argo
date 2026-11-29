// MAC-04 / N11: while the Mac shell reconnects, a loaded page stays readable,
// shows the shell's status in a title-bar strip, and refuses writes until the
// link is live. node --test web/dev/test/shell-status.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { shellStrip, INPUT_HINT } from '../../js/shell-status-model.js';

const listeners = [];
globalThis.window = { addEventListener: (ev, fn) => { if (ev === 'loom:native') listeners.push(fn); }, loomNative: {} };
globalThis.document = { visibilityState: 'visible', addEventListener() {} };
const native = (detail) => { for (const fn of listeners) fn({ detail }); };
const fetches = [];
globalThis.fetch = async (path, init) => {
  fetches.push([init?.method, path]);
  return { ok: true, status: 200, text: async () => '{}', body: null };
};

const link = await import('../../js/link.js');
const { api, ApiError, LINK_WRITE_REFUSED } = await import('../../js/api.js');
link.initLink();

test('strip: the overlay sentence, first line, input hint while the link is down', () => {
  assert.equal(shellStrip(null), null);
  assert.equal(shellStrip({ text: '  ' }), null);
  const busy = shellStrip({ text: '与远程的连接断开（1/3），自动重连中…\n心跳超时', busy: true }, { unknown: true });
  assert.deepEqual(busy, {
    kind: 'busy', text: `与远程的连接断开（1/3），自动重连中… · ${INPUT_HINT}`,
    title: `与远程的连接断开（1/3），自动重连中…\n心跳超时\n${INPUT_HINT}`, retry: false, immediate: false,
  });
  const stopped = shellStrip({ text: '自动重连已停止（3/3）。', retry: true }, { unknown: true });
  assert.equal(stopped.kind, 'stopped');
  assert.equal(stopped.retry, true);
  assert.equal(stopped.immediate, true, 'a stopped link needs the user: no delay');
  assert.equal(shellStrip({ text: '正在打开 Argo…', busy: true }).text, '正在打开 Argo…', 'no hint once live');
});

test('link: shellStatus is stored, cleared by the shell, and cleared by a live link', () => {
  native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  native({ type: 'shellStatus', text: '正在连接 dev…', busy: true, retry: false });
  assert.deepEqual(link.linkShell(), { text: '正在连接 dev…', busy: true, retry: false });
  native({ type: 'shellStatus', text: null });
  assert.equal(link.linkShell(), null);
  native({ type: 'shellStatus', text: '自动重连已停止（3/3）', busy: false, retry: true });
  native({ type: 'connection', state: 'unknown', exhausted: true, attempt: 3, max: 3 });
  assert.equal(link.linkShell()?.retry, true, 'an unknown update keeps the strip');
  native({ type: 'connection', state: 'live' });
  assert.equal(link.linkShell(), null, 'live ends the reconnect status');
});

test('writes are refused at once while the native link is not live; reads still go out', async () => {
  native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  fetches.length = 0;
  await assert.rejects(api.terminalInput('t1', 'ls\r', true), (e) => e instanceof ApiError && e.status === 0 && e.message === LINK_WRITE_REFUSED);
  await assert.rejects(api.enqueue('run-1', { text: '继续' }), (e) => e.message === LINK_WRITE_REFUSED);
  assert.deepEqual(fetches, [], 'nothing was sent behind the dead link');
  await api.health();
  assert.deepEqual(fetches.map((f) => f[0]), ['GET'], 'reads keep the old screen fresh when they can');
  native({ type: 'connection', state: 'live' });
  fetches.length = 0;
  await api.terminalInput('t1', 'ls\r', true);
  assert.deepEqual(fetches.map((f) => f[0]), ['POST'], 'live link: writes go out again');
});
