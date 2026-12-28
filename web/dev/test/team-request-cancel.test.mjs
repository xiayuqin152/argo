import test from 'node:test';
import assert from 'node:assert/strict';
import { api, REQUEST_TIMEOUT_MS } from '../../js/api.js';

test('report comparison timeout leaves retry to the user', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  let calls = 0;
  t.mock.method(globalThis, 'fetch', (_path, options) => new Promise((_resolve, reject) => {
    calls++;
    options.signal.addEventListener('abort', () => reject(new DOMException('cancelled', 'AbortError')), { once: true });
  }));
  const pending = api.taskReportComparison('run', 'current', { ws: 'workspace', signal: new AbortController().signal });
  const rejected = assert.rejects(pending, e => e.attempts === 1 && /请求超时/.test(e.message) && !/已重试/.test(e.message));
  await new Promise(setImmediate); t.mock.timers.tick(REQUEST_TIMEOUT_MS); await rejected;
  t.mock.timers.tick(REQUEST_TIMEOUT_MS * 3); await new Promise(setImmediate);
  assert.equal(calls, 1);
});

test('exact task report API uses the narrow route and forwards independent cancellation', async (t) => {
  const requests = [];
  t.mock.method(globalThis, 'fetch', (path, options) => new Promise((resolve, reject) => {
    requests.push({ path, resolve, signal: options.signal });
    options.signal.addEventListener('abort', () => reject(new DOMException('cancelled', 'AbortError')), { once: true });
  }));
  const left = new AbortController(), right = new AbortController();
  const a = api.taskReportComparison('run', 'exact:execution', { ws: 'workspace', signal: left.signal });
  const b = api.taskReportComparison('run', 'exact:execution', { ws: 'workspace', signal: right.signal });
  const cancelled = assert.rejects(a, { name: 'AbortError' });
  await new Promise(setImmediate);
  assert.equal(requests.length, 2);
  assert.equal(requests[0].path, '/api/agents/run/task-reports/exact%3Aexecution/previous?ws=workspace');
  left.abort(); requests[1].resolve({ ok: true, text: async () => '{"current":{"execution_id":"exact:execution"}}' });
  await cancelled; assert.equal((await b).current.execution_id, 'exact:execution');
  assert.equal(requests[1].signal.aborted, false);
});

test('agent and member API reads forward caller cancellation to the real transport', async (t) => {
  const requests = [];
  t.mock.method(globalThis, 'fetch', (path, options) => new Promise((_resolve, reject) => {
    requests.push({ path, signal: options.signal });
    options.signal.addEventListener('abort', () => reject(new DOMException('cancelled', 'AbortError')), { once: true });
  }));
  const run = new AbortController(), member = new AbortController();
  const a = api.agent('run', { kit: true, signal: run.signal });
  const b = api.member('run', 'task:one', { signal: member.signal });
  const checks = [assert.rejects(a, { name: 'AbortError' }), assert.rejects(b, { name: 'AbortError' })];
  await new Promise(setImmediate);
  assert.equal(requests.length, 2); run.abort(); member.abort(); await Promise.all(checks);
  assert.equal(requests[0].signal.aborted, true); assert.equal(requests[1].signal.aborted, true);
  assert.equal(requests[0].path, '/api/agents/run?kit=1&images=0');
  assert.equal(requests[1].path, '/api/agents/run/members/task%3Aone?images=0');
});

test('a cancelled pane read does not cancel another reader of the same run', async (t) => {
  const requests = [];
  t.mock.method(globalThis, 'fetch', (path, options) => new Promise((resolve, reject) => {
    requests.push({ path, resolve, signal: options.signal });
    options.signal.addEventListener('abort', () => reject(new DOMException('cancelled', 'AbortError')), { once: true });
  }));
  const left = new AbortController(), right = new AbortController();
  const a = api.agent('shared-run', { signal: left.signal }), b = api.agent('shared-run', { signal: right.signal });
  const cancelled = assert.rejects(a, { name: 'AbortError' }); await new Promise(setImmediate);
  assert.equal(requests.length, 2); left.abort();
  requests[1].resolve({ ok: true, text: async () => '{"id":"current"}' });
  await cancelled; assert.deepEqual(await b, { id: 'current' }); assert.equal(requests[1].signal.aborted, false);
});
