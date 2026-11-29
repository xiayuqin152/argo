import test from 'node:test';
import assert from 'node:assert/strict';
import { client, setPageHost, setHostDirectory, setActiveHost } from '../../js/host-client.js';

const MAC = '00000000-0000-0000-0000-000000000001';
const A = '00000000-0000-0000-0000-000000000002';
const B = '00000000-0000-0000-0000-000000000003';
const leaf = (action = 'approve') => `/api/agent-approvals/request1/${action}`;
const reply = (status = 200, state = 'executed') => ({ status, text: JSON.stringify({ id: 'request1', status: state }) });

function setup(t, postMessage) {
  const previous = globalThis.window;
  globalThis.window = { webkit: { messageHandlers: { loomApproval: { postMessage } } } };
  t.after(() => { globalThis.window = previous; });
  setPageHost(MAC);
  setHostDirectory([{ id: MAC, kind: 'local' }, { id: A, kind: 'remote' }, { id: B, kind: 'remote', state: 'offline' }]);
  setActiveHost(A);
}

test('native decisions carry only exact host/id/action and retain the original host across navigation', async (t) => {
  let finish;
  const calls = [];
  setup(t, (body) => { calls.push(body); return new Promise((resolve) => { finish = resolve; }); });
  const fetch = t.mock.method(globalThis, 'fetch', () => { throw new Error('HTTP approval must not run'); });
  const pending = client(A).fetch(leaf(), { method: 'POST', body: '{"token":"local-secret","path":"/other"}', headers: { Authorization: 'Bearer local-secret' } });
  setActiveHost(MAC);
  await Promise.resolve();
  assert.deepEqual(calls, [{ hostID: A, approvalID: 'request1', action: 'approve' }]);
  finish(reply());
  const response = await pending;
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), { id: 'request1', status: 'executed' });
  assert.equal(fetch.mock.callCount(), 0);
});

test('local native rejection uses the same bound bridge and returns the handler status', async (t) => {
  const calls = [];
  setup(t, async (body) => { calls.push(body); return reply(200, 'rejected'); });
  const response = await client(MAC).fetch(leaf('reject'), { method: 'POST' });
  assert.deepEqual(calls, [{ hostID: MAC, approvalID: 'request1', action: 'reject' }]);
  assert.equal((await response.json()).status, 'rejected');
});

test('ordinary API/method/suffix and plain browsers retain their HTTP transport', async (t) => {
  let nativeCalls = 0;
  setup(t, () => { nativeCalls++; return reply(); });
  const fetch = t.mock.method(globalThis, 'fetch', async () => new Response('{}'));
  for (const [path, method] of [[leaf(), 'GET'], [leaf(), 'PUT'], [leaf() + '/extra', 'POST'], ['/api/roles', 'POST']]) {
    await client(A).fetch(path, { method });
  }
  delete globalThis.window.webkit.messageHandlers.loomApproval;
  await client(A).fetch(leaf(), { method: 'POST' });
  assert.equal(nativeCalls, 0);
  assert.equal(fetch.mock.callCount(), 5);
  assert.equal(fetch.mock.calls[4].arguments[0], `/api/hosts/${A}/agent-approvals/request1/approve`);
});

test('unknown/offline/aborted requests never reach the native handler', async (t) => {
  let calls = 0;
  setup(t, async () => { calls++; return reply(); });
  await assert.rejects(client(B).fetch(leaf(), { method: 'POST' }), { code: 'host_offline' });
  await assert.rejects(client('unknown').fetch(leaf(), { method: 'POST' }), { code: 'host_unknown' });
  await assert.rejects(client(A).fetch(leaf(), { method: 'POST', signal: AbortSignal.abort() }), { name: 'AbortError' });
  assert.equal(calls, 0);
});

test('native refusal, malformed reply and lost reply never retry or fall back to HTTP', async (t) => {
  let calls = 0;
  const responses = [reply(403, 'pending'), { status: 200 }, Promise.reject(new Error('native connection lost'))];
  // Delay rejecting the final promise until the matching request consumes it.
  responses[2].catch(() => {});
  setup(t, () => responses[calls++]);
  const fetch = t.mock.method(globalThis, 'fetch', () => { throw new Error('no HTTP fallback'); });
  assert.equal((await client(A).fetch(leaf(), { method: 'POST' })).status, 403);
  await assert.rejects(client(A).fetch(leaf(), { method: 'POST' }), { code: 'host_unreachable' });
  await assert.rejects(client(A).fetch(leaf(), { method: 'POST' }), /native connection lost/);
  assert.equal(calls, 3);
  assert.equal(fetch.mock.callCount(), 0);
});
