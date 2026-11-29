// M2: the status bar describes the host on screen. A parked host's socket may
// be retrying or exhausted; that must not turn the focused host's connection
// red, and a host removed from the list closes what it left behind.
// node --test web/dev/test/host-health.test.mjs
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

const { setHostDirectory, setActiveHost, SELF_HOST } = await import('../../js/host-client.js');
const { LiveSocket, connection, connectionDetail, closeHostSockets } = await import('../../js/api.js');

const A = '00000000-0000-0000-0000-00000000000a';
const B = '00000000-0000-0000-0000-00000000000b';
const entry = (id) => ({ id, name: id, kind: 'remote', state: 'online', capabilities: [] });

// A socket whose transport never opens. Its state is driven directly, which is
// what the reconnect cycle does when it gives up.
function socket(hostID) {
  const fake = { readyState: 0, close() { this.closed = true; }, binaryType: '' };
  const client = { hostID, openSocket: () => fake };
  return new LiveSocket('/api/agents/events?ws=w1', { client, core: true });
}

test('a parked host that is exhausted does not change the focused host\'s connection', (t) => {
  setHostDirectory([entry(A), entry(B)]);
  setActiveHost(B);
  const a = socket(A);
  const b = socket(B);
  t.after(() => { a.close(); b.close(); setActiveHost(SELF_HOST); });

  b.ws.readyState = 1; b.ws.onopen();
  a._notify('exhausted', { message: '自动重连已停止（3/3）：A 断线' });
  assert.equal(connection(), 'ok', 'the focused host is healthy');
  assert.equal(connectionDetail().state, 'ok');
  assert.equal(connectionDetail().failures, 0, 'the parked host\'s failures are not counted');

  // The focused host's own failure is still reported.
  b._notify('retry', { message: '已断开，1 秒后重连（1/3）', delay: 1000, attempt: 1, max: 3 });
  assert.equal(connection(), 'retry');
  assert.equal(connectionDetail().failures, 0);
  b._notify('open');
  assert.equal(connection(), 'ok');
});

test('removing a host closes the sockets it left behind and no other host\'s', (t) => {
  setHostDirectory([entry(A), entry(B)]);
  setActiveHost(B);
  const a = socket(A);
  const b = socket(B);
  t.after(() => { a.close(); b.close(); setActiveHost(SELF_HOST); });
  closeHostSockets(A);
  assert.equal(a.closed, true, 'the removed host\'s socket is closed');
  assert.equal(b.closed, false, 'the focused host\'s socket stays');
});
