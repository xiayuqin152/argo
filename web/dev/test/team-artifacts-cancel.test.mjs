import test from 'node:test';
import assert from 'node:assert/strict';
import { api } from '../../js/api.js';

test('artifact cancellation is forwarded and does not cancel another pane reading the same run', async (context) => {
  const requests = [];
  context.mock.method(globalThis, 'fetch', (path, options) => new Promise((resolve, reject) => {
    requests.push({ path, resolve, signal: options.signal });
    options.signal.addEventListener('abort', () => reject(new DOMException('cancelled', 'AbortError')), { once: true });
  }));
  const left = new AbortController(), right = new AbortController();
  const first = api.artifacts('workspace', 'run', { signal: left.signal });
  const second = api.artifacts('workspace', 'run', { signal: right.signal });
  const cancelled = assert.rejects(first, { name: 'AbortError' });
  await new Promise(setImmediate);
  assert.equal(requests.length, 2);
  left.abort();
  requests[1].resolve({ ok: true, text: async () => '[{"path":"synthetic-result.md"}]' });
  await cancelled;
  assert.deepEqual(await second, [{ path: 'synthetic-result.md' }]);
  assert.equal(requests[0].signal.aborted, true);
  assert.equal(requests[1].signal.aborted, false);
  assert.equal(requests[0].path, '/api/artifacts?ws=workspace&run=run');
});
