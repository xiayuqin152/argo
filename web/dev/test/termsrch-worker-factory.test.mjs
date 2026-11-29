import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

// Only Node builtins load above: exercise host-client before util/perf can
// initialize it, and give canonical util.asset its page before its first call.
test('host client imports and constructs a scoped map without DOM or Worker globals', async () => {
  assert.equal(typeof globalThis.document, 'undefined');
  assert.equal(typeof globalThis.Worker, 'undefined');
  const { HostScopedMap } = await import('../../js/host-client.js');
  const map = new HostScopedMap();
  map.set('terminal', 'local');
  assert.equal(map.get('terminal'), 'local');
});

test('default search Worker factory shares the actual asset resolver and version URL', async (t) => {
  const before = new Map(['document', 'Worker'].map((key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)]));
  t.after(() => { for (const [key, descriptor] of before) { if (descriptor) Object.defineProperty(globalThis, key, descriptor); else delete globalThis[key]; } });
  const workerPath = '/js/termsrch-worker.js';
  // static.go uses the first twelve SHA256 bytes of each shipped file.
  const hash = createHash('sha256').update(readFileSync(new URL('../../js/termsrch-worker.js', import.meta.url))).digest('hex').slice(0, 24);
  const versionURL = `${workerPath}?v=${hash}`;
  let mapReads = 0;
  Object.defineProperty(globalThis, 'document', { configurable: true, value: { querySelector(selector) {
    assert.equal(selector, 'script[type="importmap"]');
    mapReads++;
    return { textContent: JSON.stringify({ imports: { [workerPath]: versionURL } }) };
  } } });
  const calls = [];
  Object.defineProperty(globalThis, 'Worker', { configurable: true, value: class {
    constructor(url, options) { calls.push({ url, options, worker: this }); }
    postMessage(request) {
      this.request = request;
      queueMicrotask(() => this.onmessage({ data: { id: request.id, result: { range: [0, 6] } } }));
    }
    terminate() { this.terminated = true; }
  } });
  const { SearchWorkerClient } = await import('../../js/termsrch-client.js');
  const { asset } = await import('../../js/util.js');
  // Match page startup: other assets may have populated the shared map first.
  assert.equal(asset(workerPath), versionURL);
  for (let i = 0; i < 2; i++) {
    const client = new SearchWorkerClient();
    t.after(() => client.dispose());
    const request = { kind: 'buffer', text: 'needle', query: 'needle' };
    assert.deepEqual(await client.run(request), { range: [0, 6] });
    assert.deepEqual(calls[i].worker.request, { ...request, id: 1 });
    assert.equal(client.timer, null);
    client.dispose();
    assert.equal(calls[i].worker.terminated, true);
  }
  assert.deepEqual(calls.map(({ url, options }) => [url, options]), [
    [versionURL, { type: 'module', name: 'terminal-search' }],
    [versionURL, { type: 'module', name: 'terminal-search' }],
  ]);
  assert.equal(mapReads, 1, 'factory reuses the actual util.asset cache across clients');
});
