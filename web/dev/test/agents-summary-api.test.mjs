import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };
const { createApi } = await import('../../js/api.js');

test('frontend agent lists opt in to member summaries; detail reads keep their URLs and options', async () => {
  const requests = [];
  const api = createApi({
    hostID: '00000000-0000-4000-8000-00000000000a',
    async fetch(path, init) {
      requests.push({ path, init });
      return new Response(JSON.stringify(path.split('?')[0] === '/api/agents' ? [] : {}), {
        headers: { 'Content-Type': 'application/json' },
      });
    },
  });
  const controller = new AbortController();
  await api.agents('ws /?&', { signal: controller.signal, quiet: true, headers: { 'X-Test': 'list' } });
  await api.agents();
  await api.agent('lead/id');
  await api.agent('lead/id', { kit: true });
  await api.member('lead/id', 'task:member');

  const list = new URL(requests[0].path, 'http://localhost');
  assert.equal(list.pathname, '/api/agents');
  assert.deepEqual([...list.searchParams], [['ws', 'ws /?&'], ['members', 'summary']]);
  assert.equal(requests[1].path, '/api/agents?members=summary');
  assert.deepEqual(requests.slice(2).map(r => r.path), [
    '/api/agents/lead%2Fid?images=0', '/api/agents/lead%2Fid?kit=1&images=0', '/api/agents/lead%2Fid/members/task%3Amember?images=0',
  ]);
  await api.agent('lead/id', { images: true });
  await api.member('lead/id', 'task:member', { images: true });
  assert.deepEqual(requests.slice(5).map(r => r.path), [
    '/api/agents/lead%2Fid', '/api/agents/lead%2Fid/members/task%3Amember',
  ], 'views that display process images can opt into the full payload');
  assert.equal(requests[0].init.signal.aborted, false);
  assert.equal(requests[0].init.headers['X-Test'], 'list');
  controller.abort();
  assert.equal(requests[0].init.signal.aborted, true, 'list request keeps the caller abort signal');
  assert.ok(requests.every(r => r.init.method === 'GET'));
});
