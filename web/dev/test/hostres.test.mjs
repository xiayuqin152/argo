// v1.26 host resources behind the status bar's machine reading: the
// visible-only refresh state machine (no background polling while the page is
// hidden) and the Mac push. The bar text is tested in hostmon.test.mjs.
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  REFRESH_MS, createHostres, initHostres, applyHostResources, hostResources,
} from '../../js/hostres.js';

const flush = () => new Promise((r) => setImmediate(r));

function fakeClock() {
  let next = 1;
  const timers = new Map();
  return {
    setTimer(fn, ms) { const id = next++; timers.set(id, { fn, ms }); return id; },
    clearTimer(id) { timers.delete(id); },
    fire() { const all = [...timers.values()]; timers.clear(); for (const t of all) t.fn(); },
    count() { return timers.size; },
    delays() { return [...timers.values()].map((t) => t.ms); },
  };
}

const sample = {
  host: 'devbox',
  load: { one: 0.5, five: 0.25, fifteen: 0.1 },
  memory: { totalBytes: 2048, usedBytes: 1024, availableBytes: 1024, usedPercent: 50 },
  disk: { path: '/', totalBytes: 4096, usedBytes: 2500, availableBytes: 1596, usedPercent: 61.04 },
  processes: [
    { name: 'loomd', pid: 100, rssBytes: 1024, processCount: 1, running: true },
    { name: 'ptyd', pid: 0, rssBytes: 0, processCount: 0, running: false },
    { name: 'vscode', pid: 300, rssBytes: 3 * 1024 * 1024, processCount: 4, running: true },
  ],
  index: {
    sharedProcess: true, rssBytes: null, roots: 2, files: 12, symbols: 345,
    estimatedBytes: 34567, estimate: '索引运行在 Argo 进程内，/proc 无法单列它的真实 RSS。',
  },
};

test('hidden page: start does not read and schedules nothing', async () => {
  const clock = fakeClock();
  let visible = false, calls = 0;
  const c = createHostres({ load: async () => { calls++; return sample; }, isVisible: () => visible, ...clock });
  c.start();
  await flush();
  assert.equal(calls, 0);
  assert.equal(clock.count(), 0);
  assert.equal(c.scheduled, false);
  // An explicit refresh while hidden is a no-op too.
  await c.refresh();
  assert.equal(calls, 0);
});

test('visible page: one read now, one every 30 s, paused while hidden', async () => {
  const clock = fakeClock();
  let visible = true, calls = 0;
  const c = createHostres({ load: async () => { calls++; return sample; }, isVisible: () => visible, ...clock });
  c.start();
  await flush();
  assert.equal(calls, 1);
  assert.deepEqual(clock.delays(), [REFRESH_MS]);
  assert.equal(c.latest, sample);

  clock.fire();
  await flush();
  assert.equal(calls, 2);
  assert.deepEqual(clock.delays(), [REFRESH_MS], 'the timer is re-armed, not duplicated');

  visible = false;
  c.pause();
  assert.equal(c.scheduled, false);
  clock.fire();
  await flush();
  assert.equal(calls, 2, 'hidden: no timer, no request');

  visible = true;
  c.resume();
  await flush();
  assert.equal(calls, 3, 'coming back refreshes immediately');
  assert.equal(c.scheduled, true);
  c.stop();
  assert.equal(c.scheduled, false);
});

test('concurrent refreshes share one request', async () => {
  const clock = fakeClock();
  let calls = 0, resolve;
  const pending = new Promise((r) => { resolve = r; });
  const c = createHostres({ load: () => { calls++; return pending; }, isVisible: () => true, ...clock });
  c.start();
  await flush();
  assert.equal(calls, 1);
  const a = c.refresh(), b = c.refresh();
  assert.equal(calls, 1);
  assert.equal(a, b);
  resolve(sample);
  await a;
  assert.equal(c.latest, sample);
  c.stop();
});

test('a failed read keeps the previous numbers', async () => {
  const clock = fakeClock();
  let fail = false;
  const c = createHostres({
    load: async () => { if (fail) throw new Error('network'); return sample; },
    isVisible: () => true,
    ...clock,
  });
  c.start();
  await flush();
  assert.equal(c.latest, sample);
  fail = true;
  clock.fire();
  await flush();
  assert.equal(c.latest, sample);
  c.stop();
});

test('the Mac push updates the same controller the native timer drives', async () => {
  let updates = 0;
  const c = initHostres({ load: async () => null, onUpdate: () => { updates++; } });
  try {
    await flush();
    assert.equal(c.latest, null, 'the native load only sends a request; data arrives by push');
    applyHostResources({
      type: 'hostResources',
      hosts: [{ id: 'a', name: '主远程', current: true, connected: true, resources: sample }],
    });
    assert.equal(updates, 1);
    assert.deepEqual(hostResources().hosts.map((x) => x.name), ['主远程']);
    assert.equal(c.scheduled, true, 'the visible-only 30 s timer keeps running');
  } finally {
    c.stop();
  }
});

test('native push keeps local on success and explicit null on failure', async () => {
  const c = initHostres({ load: async () => null, onUpdate: () => {} });
  try {
    applyHostResources({
      type: 'hostResources',
      hosts: [],
      local: {
        cpu: { percent: 12.5 },
        memory: { usedPercent: 37.5, usedBytes: 6000, totalBytes: 16000, availableBytes: 10000 },
        argo: { pid: 42, cpuPercent: 2.5, rssBytes: 123456 },
      },
    });
    assert.equal(hostResources().local.cpu.percent, 12.5);
    assert.deepEqual(hostResources().hosts, []);

    applyHostResources({ type: 'hostResources', hosts: [], local: null });
    assert.equal(hostResources().local, null, 'null is kept, not treated as absent');
  } finally {
    c.stop();
  }
});
