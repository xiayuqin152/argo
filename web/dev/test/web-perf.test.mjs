// W6 + W3 request semantics. node --test web/dev/test/web-perf.test.mjs
import test, { mock } from 'node:test';
import assert from 'node:assert/strict';
import { api, ApiError, REQUEST_TIMEOUT_MS, READ_IDLE_MS, SLOW_READ_TIMEOUT_MS, failureDetails } from '../../js/api.js';

const realFetch = globalThis.fetch;

// A request that never answers on its own: only an abort can settle it.
function hangingFetch(init) {
  const s = init.signal;
  return new Promise((_, reject) => {
    if (!s) return;
    if (s.aborted) { reject(s.reason); return; }
    s.addEventListener('abort', () => reject(s.reason), { once: true });
  });
}

const json = (body, status = 200) => new Response(body, { status, headers: { 'content-type': 'application/json' } });
const tick = () => new Promise((r) => setImmediate(r));

// A response whose body is produced by `script(push, end)` over time, and which
// is torn down when the request's signal aborts (as a real fetch body is).
function streamed(init, script) {
  const enc = new TextEncoder();
  let ctl;
  const stream = new ReadableStream({ start(c) { ctl = c; } });
  init.signal?.addEventListener('abort', () => { try { ctl.error(init.signal.reason); } catch { /* closed */ } }, { once: true });
  script((s) => ctl.enqueue(enc.encode(s)), () => ctl.close());
  return new Response(stream, { status: 200, headers: { 'content-type': 'application/json' } });
}

test('the window constants are what the docs promise', () => {
  assert.equal(REQUEST_TIMEOUT_MS, 15000, 'GET: time to response headers');
  assert.equal(READ_IDLE_MS, 30000, 'GET: longest gap between body bytes');
});

test('GET: no response headers in 15 s retries once on a fresh request, then reports the reason', async () => {
  const calls = [];
  globalThis.fetch = (path, init) => { calls.push({ path, method: init.method }); return hangingFetch(init); };
  mock.timers.enable({ apis: ['setTimeout'] });
  try {
    const p = api.health().catch((e) => e);
    await tick();
    mock.timers.tick(REQUEST_TIMEOUT_MS - 1);
    await tick();
    assert.equal(calls.length, 1, 'still waiting one ms before the window ends');
    mock.timers.tick(1);
    await tick();
    assert.equal(calls.length, 2, 'the retry is a second request');
    mock.timers.tick(REQUEST_TIMEOUT_MS);
    const e = await p;
    assert.ok(e instanceof ApiError, 'the page keeps its ApiError path');
    // FT73-03: the reason only; which request it was is in detail, for 复制.
    assert.equal(e.message, '请求超时（15 秒内没有收到响应，已重试一次）');
    assert.equal(e.detail, 'GET /api/health');
    assert.deepEqual(calls.map((c) => c.method), ['GET', 'GET'], 'the GET was issued exactly twice');
    assert.deepEqual(calls.map((c) => c.path), ['/api/health', '/api/health'], 'the retry is a fresh request for the same URL');
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

test('GET: a retry that gets its headers succeeds (a lost first request is recovered)', async () => {
  let calls = 0;
  globalThis.fetch = (path, init) => { calls += 1; return calls === 1 ? hangingFetch(init) : Promise.resolve(json('{"ok":true}')); };
  mock.timers.enable({ apis: ['setTimeout'] });
  try {
    const p = api.health();
    await tick();
    mock.timers.tick(REQUEST_TIMEOUT_MS);
    assert.deepEqual(await p, { ok: true });
    assert.equal(calls, 2);
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

test('GET: headers that arrive are not cut by total time; a body at 1 KB/s for 20 s completes', async () => {
  const calls = [];
  globalThis.fetch = (path, init) => {
    calls.push(path);
    return Promise.resolve(streamed(init, (push, end) => {
      push('["');
      let n = 0;
      const t = setInterval(() => {
        push('x'.repeat(1024));
        if (++n === 20) { clearInterval(t); push('"]'); end(); }
      }, 1000);
    }));
  };
  mock.timers.enable({ apis: ['setTimeout', 'setInterval'] });
  try {
    const p = api.health();
    await tick();
    for (let i = 0; i < 20; i++) { mock.timers.tick(1000); await tick(); }
    const body = await p;
    assert.equal(body[0].length, 20 * 1024, 'all 20 KB arrived');
    assert.equal(calls.length, 1, '20 s of body is neither a timeout nor a retry');
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

test('GET: 30 s without a new byte is a stall; it retries once, then reports the body stall', async () => {
  const calls = [];
  globalThis.fetch = (path, init) => { calls.push(path); return Promise.resolve(streamed(init, (push) => push('["'))); };
  mock.timers.enable({ apis: ['setTimeout'] });
  try {
    const p = api.health().catch((e) => e);
    await tick();
    mock.timers.tick(READ_IDLE_MS - 1);
    await tick();
    assert.equal(calls.length, 1, 'one ms short of the idle window');
    mock.timers.tick(1);
    await tick();
    assert.equal(calls.length, 2, 'the stalled read is retried once');
    mock.timers.tick(READ_IDLE_MS);
    const e = await p;
    assert.ok(e instanceof ApiError);
    assert.equal(e.message, '响应中断（30 秒没有收到新数据，已重试一次）');
    assert.equal(e.detail, 'GET /api/health');
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

// FT73-03: callers put e.message into their own toast text; the toast finds
// which requests failed with that reason, so 复制 can carry them.
test('failureDetails names the recent requests behind a toast text', async () => {
  globalThis.fetch = (path) => Promise.resolve(json(JSON.stringify({ error: '定时任务不存在' }), 404));
  try {
    const e = await api.scheduledRun('r-1').catch((err) => err);
    assert.equal(e.message, '定时任务不存在');
    assert.equal(e.detail, 'GET /api/scheduled/runs/r-1');
    assert.deepEqual(failureDetails('读取运行记录失败：' + e.message), ['GET /api/scheduled/runs/r-1']);
    assert.deepEqual(failureDetails('已保存'), []);
    assert.deepEqual(failureDetails('读取运行记录失败：' + e.message, Date.now() + 60_000), [], 'old failures are not attached');
  } finally { globalThis.fetch = realFetch; }
});

test('GET: headers that arrive and then nothing at all: the stall is judged at 30 s, not at the 15 s header window', async () => {
  const calls = [];
  globalThis.fetch = (path, init) => { calls.push(path); return Promise.resolve(streamed(init, () => {})); };
  mock.timers.enable({ apis: ['setTimeout'] });
  try {
    const p = api.health().catch((e) => e);
    await tick();
    mock.timers.tick(REQUEST_TIMEOUT_MS + 1000);
    await tick();
    assert.equal(calls.length, 1, 'headers are in: the 15 s window no longer applies');
    mock.timers.tick(READ_IDLE_MS - REQUEST_TIMEOUT_MS - 1000);
    await tick();
    assert.equal(calls.length, 2, 'the silent body is retried at 30 s');
    mock.timers.tick(READ_IDLE_MS);
    assert.match((await p).message, /响应中断/);
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

test('GET: every byte re-arms the idle window', async () => {
  globalThis.fetch = (path, init) => Promise.resolve(streamed(init, (push, end) => {
    push('["');
    let n = 0;
    const t = setInterval(() => { push('y'); if (++n === 5) { clearInterval(t); push('"]'); end(); } }, 25000);
  }));
  mock.timers.enable({ apis: ['setTimeout', 'setInterval'] });
  try {
    const p = api.health();
    await tick();
    for (let i = 0; i < 5; i++) { mock.timers.tick(25000); await tick(); }
    assert.deepEqual(await p, ['yyyyy'], 'five 25 s gaps add up to 125 s without a stall');
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

test('GET: a slow-bounded read (git status) has the longer window', async () => {
  const calls = [];
  globalThis.fetch = (path, init) => { calls.push(path); return hangingFetch(init); };
  mock.timers.enable({ apis: ['setTimeout'] });
  try {
    const p = api.gitStatus('w1', []).catch((e) => e);
    await tick();
    mock.timers.tick(REQUEST_TIMEOUT_MS * 4);
    await tick();
    assert.equal(calls.length, 1, 'the server may take up to 20 s per root to answer; 60 s is not a timeout');
    mock.timers.tick(SLOW_READ_TIMEOUT_MS - REQUEST_TIMEOUT_MS * 4);
    await tick();
    assert.equal(calls.length, 2, 'but a dead link is still noticed');
    mock.timers.tick(SLOW_READ_TIMEOUT_MS);
    const e = await p;
    assert.match(e.message, /请求超时（120 秒内没有收到响应，已重试一次）/);
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

test('GET: stat forwards an optional caller signal without changing the default call', async () => {
  const calls = [];
  globalThis.fetch = (path, init) => { calls.push({ path, signal: init.signal }); return Promise.resolve(json('{"size":1,"mtime":2}')); };
  try {
    const ctl = new AbortController();
    assert.deepEqual(await api.stat('w1', 'a.txt', ctl.signal), { size: 1, mtime: 2 });
    assert.deepEqual(await api.stat('w1', 'a.txt'), { size: 1, mtime: 2 });
    assert.equal(calls.length, 2);
    ctl.abort();
    assert.equal(calls[0].signal.aborted, true, 'the caller abort reaches the transport');
    assert.equal(calls[1].signal.aborted, false, 'a stat without a caller signal keeps its own lifetime');
  } finally { globalThis.fetch = realFetch; }
});

// The audit (web_perf_a r2): which page GETs wait on business work the server
// bounds above 15 s (or by the data's size), and so get the long header window;
// every other GET keeps 15 s + one retry. The slow set is what the Mac proxy
// exempts by name (docs/api.md D41, internal/desktop/timeout.go).
const SLOW_GETS = {
  gitStatus: () => api.gitStatus('w1', []),
  worktrees: () => api.worktrees('p1'),
  sessions: () => api.sessions('w1', ''),
  digest: () => api.digest(0, 1, 'w1'),
  browse: () => api.browse('/tmp'),
  stat: () => api.stat('w1', 'a.txt'),
  roles: () => api.roles(),
  modelTiers: () => api.modelTiers(),
  storage: () => api.storage(),
  deviceTools: () => api.deviceTools(),
  artifacts: () => api.artifacts('w1', 'r1'),
  restoreList: () => api.restoreList('w1'),
  hostResources: () => api.hostResources(),
};
const FAST_GETS = {
  health: () => api.health(),
  workspaces: () => api.workspaces(),
  terminals: () => api.terminals('w1'),
  terminal: () => api.terminal('t1'),
  agents: () => api.agents('w1'),
  agent: () => api.agent('r1'),
  taskTranscript: () => api.taskTranscript('t1', 0, 0),
  race: () => api.race('r1'),
  checkpoints: () => api.checkpoints('w1'),
  taskChanges: () => api.taskChanges('w1', 'n'),
  indexSymbols: () => api.indexSymbols('w1', ['/repo'], 'Name'),
  sourceContent: () => api.sourceContent('w1', '/repo/main.go'),
  workspacePorts: () => api.workspacePorts('w1'),
};

for (const [group, table, retriedAt15s] of [['slow', SLOW_GETS, false], ['default', FAST_GETS, true]]) {
  for (const [name, call] of Object.entries(table)) {
    test(`GET window audit: ${name} is a ${group} read`, async () => {
      const calls = [];
      globalThis.fetch = (path, init) => { calls.push(path); return hangingFetch(init); };
      mock.timers.enable({ apis: ['setTimeout'] });
      try {
        const p = call().catch((e) => e);
        await tick();
        mock.timers.tick(REQUEST_TIMEOUT_MS);
        await tick();
        assert.equal(calls.length, retriedAt15s ? 2 : 1, `${name}: ${retriedAt15s ? 'retried at 15 s' : 'still waiting at 15 s'}`);
        mock.timers.tick(SLOW_READ_TIMEOUT_MS * 2);
        await tick();
        mock.timers.tick(SLOW_READ_TIMEOUT_MS * 2);
        assert.ok((await p) instanceof ApiError, `${name}: a dead link is still reported`);
      } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
    });
  }
}

test('GET: an HTTP error status is answered, not retried', async () => {
  let calls = 0;
  globalThis.fetch = () => { calls += 1; return Promise.resolve(json('{"error":"没有这个接口"}', 404)); };
  try {
    await assert.rejects(api.health(), (e) => e instanceof ApiError && e.status === 404 && e.message === '没有这个接口');
    assert.equal(calls, 1);
  } finally { globalThis.fetch = realFetch; }
});

test('non-GET: the page never aborts it; a POST that takes 20 s succeeds', async () => {
  const seen = [];
  globalThis.fetch = (path, init) => {
    seen.push({ method: init.method, signal: init.signal });
    return new Promise((resolve) => setTimeout(() => resolve(json('{"done":true}')), 20000));
  };
  mock.timers.enable({ apis: ['setTimeout'] });
  try {
    // Even an explicit timeoutMs (the old knob) must not put a deadline on a write.
    const p = api.phoneAction({}, { timeoutMs: 25 });
    await tick();
    mock.timers.tick(20000);
    assert.deepEqual(await p, { done: true });
    assert.equal(seen.length, 1, 'one request, no retry');
    assert.ok(!seen[0].signal, 'no signal: nothing the page could abort it with');
  } finally { mock.timers.reset(); globalThis.fetch = realFetch; }
});

test('non-GET: a caller that cancels still cancels; a dead transport is reported as such', async () => {
  const ctl = new AbortController();
  globalThis.fetch = (path, init) => hangingFetch(init);
  try {
    const p = api.phoneAction({}, { signal: ctl.signal });
    ctl.abort();
    await assert.rejects(p, (e) => e?.name === 'AbortError');
    globalThis.fetch = () => Promise.reject(new TypeError('network error'));
    await assert.rejects(api.phoneAction({}), (e) => e instanceof ApiError && e.status === 0 && e.message === '无法连接 Argo');
  } finally { globalThis.fetch = realFetch; }
});

test('caller cancellation is not a timeout: no retry, the AbortError is rethrown', async () => {
  const calls = [];
  const ctl = new AbortController();
  globalThis.fetch = (path, init) => { calls.push(path); return hangingFetch(init); };
  try {
    const p = api.health({ signal: ctl.signal, timeoutMs: 5000 });
    ctl.abort();
    await assert.rejects(p, (e) => e?.name === 'AbortError');
    assert.equal(calls.length, 1, 'a cancelled read is not retried');
  } finally { globalThis.fetch = realFetch; }
});

test('idempotent reads with the same key share one in-flight request', async () => {
  let calls = 0;
  let release;
  globalThis.fetch = () => {
    calls += 1;
    return new Promise((resolve) => {
      release = () => resolve(new Response('[]', { status: 200, headers: { 'content-type': 'application/json' } }));
    });
  };
  try {
    const a = api.allTerminals();
    const b = api.allTerminals();
    assert.equal(calls, 1, 'two identical in-flight GETs ask once');
    release();
    assert.deepEqual(await a, []);
    assert.deepEqual(await b, []);
    // A caller signal opts out: its abort must not cancel someone else's read.
    let signalled = 0;
    globalThis.fetch = (path, init) => { signalled += 1; return hangingFetch(init); };
    const ctl1 = new AbortController();
    const ctl2 = new AbortController();
    const p1 = api.health({ signal: ctl1.signal, timeoutMs: 5000 }).catch((e) => e);
    const p2 = api.health({ signal: ctl2.signal, timeoutMs: 5000 }).catch((e) => e);
    assert.equal(signalled, 2, 'signal-carrying reads keep their own lifecycle');
    ctl1.abort(); ctl2.abort();
    assert.equal((await p1)?.name, 'AbortError');
    assert.equal((await p2)?.name, 'AbortError');
  } finally { globalThis.fetch = realFetch; }
});
