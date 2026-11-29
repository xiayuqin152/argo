import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.window = { addEventListener() {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible' };
const { apiFor } = await import('../../js/api.js');
const { setHostDirectory, setActiveHost } = await import('../../js/host-client.js');

test('approval readback and decisions keep their bound host and encoded request id after navigation', async (t) => {
  setHostDirectory(['fixture-a', 'fixture-b'].map((id) => ({ id, name: id, kind: 'remote', state: 'online' })));
  setActiveHost('fixture-a');
  const api = apiFor('fixture-a'), requests = [];
  t.mock.method(globalThis, 'fetch', async (path, init) => {
    requests.push({ path, method: init.method, credentials: init.credentials });
    return new Response(JSON.stringify({ id: 'fixture/id', status: 'pending' }), { status: 200 });
  });
  setActiveHost('fixture-b');
  assert.equal((await api.agentApproval('fixture/id')).id, 'fixture/id');
  await api.approveAgentRequest('fixture/id'); await api.rejectAgentRequest('fixture/id');
  assert.deepEqual(requests, [
    { path: '/api/hosts/fixture-a/agent-approvals/fixture%2Fid', method: 'GET', credentials: 'same-origin' },
    { path: '/api/hosts/fixture-a/agent-approvals/fixture%2Fid/approve', method: 'POST', credentials: 'same-origin' },
    { path: '/api/hosts/fixture-a/agent-approvals/fixture%2Fid/reject', method: 'POST', credentials: 'same-origin' },
  ]);
});
