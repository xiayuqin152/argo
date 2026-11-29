// M1/N8 wiring: the request layer decides from the router's X-Loom-Remote-Host
// marker whether a 401 is the dev machine's refusal or the page's own token.
// node --test web/dev/test/host-401.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

const storage = new Map();
globalThis.localStorage ??= {
  getItem: (k) => (storage.has(k) ? storage.get(k) : null),
  setItem: (k, v) => { storage.set(k, String(v)); },
  removeItem: (k) => { storage.delete(k); },
  key: (i) => [...storage.keys()][i] ?? null,
  get length() { return storage.size; },
};
globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };

const hc = await import('../../js/host-client.js');
const { apiFor } = await import('../../js/api.js');
const { authFailed, clearAuthFailed } = await import('../../js/host-auth.js');
const { bus } = await import('../../js/util.js');

const DEV = '22222222-2222-4222-8222-222222222222';
hc.setHostDirectory([{ id: DEV, name: '远端远程', kind: 'remote', state: 'online', capabilities: [] }]);

const denied = (header) => ({
  ok: false, status: 401,
  headers: { get: (name) => (String(name).toLowerCase() === 'x-loom-remote-host' ? header : null) },
  text: async () => JSON.stringify({ error: 'denied' }),
});

test('a marked remote 401 is that host\'s pairing problem', async (t) => {
  clearAuthFailed(DEV);
  t.mock.method(globalThis, 'fetch', async () => denied(DEV));
  await assert.rejects(apiFor(DEV).projects());
  assert.equal(authFailed(DEV), true);
});

test('an unmarked 401 is the page\'s credential, even when aimed at a dev machine', async (t) => {
  clearAuthFailed(DEV);
  let unauthorized = 0;
  const off = bus.on('unauthorized', () => { unauthorized += 1; });
  t.after(off);
  t.mock.method(globalThis, 'fetch', async () => denied(null));
  await assert.rejects(apiFor(DEV).projects());
  assert.equal(authFailed(DEV), false);
  assert.equal(unauthorized, 1, 'the page token dialog is the right next step');
});
