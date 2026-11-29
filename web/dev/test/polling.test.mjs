import test from 'node:test';
import assert from 'node:assert/strict';
import { createVisiblePoller, bindPageVisibility } from '../../js/polling.js';

const flush = () => new Promise((resolve) => setImmediate(resolve));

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

test('visible poller: hidden start is idle, resume reads now, pause clears the timer', async () => {
  const clock = fakeClock();
  let visible = false, calls = 0;
  const p = createVisiblePoller({
    load: async () => { calls++; return { ok: true }; },
    onData: () => 1200,
    onError: () => 1200,
    isVisible: () => visible,
    ...clock,
  });
  await p.start();
  assert.equal(calls, 0);
  assert.equal(clock.count(), 0);

  visible = true;
  await p.resume();
  assert.equal(calls, 1);
  assert.deepEqual(clock.delays(), [1200]);

  visible = false;
  p.pause();
  assert.equal(clock.count(), 0);
  clock.fire();
  await flush();
  assert.equal(calls, 1);
  p.stop();
});

test('visible poller: refreshes share one request; a hidden answer starts no cycle', async () => {
  const clock = fakeClock();
  const pending = [];
  let visible = true, calls = 0, active = 0, maxActive = 0;
  const p = createVisiblePoller({
    load: () => {
      calls++; active++; maxActive = Math.max(maxActive, active);
      return new Promise((resolve) => pending.push(() => { active--; resolve({ call: calls }); }));
    },
    onData: () => 1000,
    onError: () => 1000,
    isVisible: () => visible,
    ...clock,
  });
  const first = p.start();
  await flush();
  assert.equal(calls, 1);
  p.refresh(); p.refresh();
  assert.equal(calls, 1, 'explicit refreshes never overlap the active request');

  visible = false; p.pause();
  visible = true; p.resume();
  assert.equal(calls, 1);
  pending.shift()();
  await flush();
  assert.equal(calls, 2, 'a resume during the old read triggers one immediate fresh read');
  assert.equal(maxActive, 1);

  visible = false; p.pause();
  pending.shift()();
  await first;
  await flush();
  assert.equal(clock.count(), 0, 'the answer that landed hidden is not re-armed');
  assert.equal(calls, 2);

  visible = true;
  p.resume();
  await flush();
  assert.equal(calls, 3);
  pending.shift()();
  await flush();
  p.stop();
});

test('default visibility also honors a document with only hidden', async (t) => {
  const previous = globalThis.document;
  globalThis.document = { hidden: true };
  t.after(() => { if (previous === undefined) delete globalThis.document; else globalThis.document = previous; });
  let calls = 0;
  const p = createVisiblePoller({ load: async () => { calls++; }, onData: () => null, onError: () => null });
  await p.start();
  assert.equal(calls, 0);
  p.stop();
});

test('data validation errors reach the error handler and keep the retry delay', async () => {
  const clock = fakeClock();
  const errors = [];
  const p = createVisiblePoller({
    load: async () => ({}),
    onData: () => { throw new Error('bad payload'); },
    onError: (error) => { errors.push(error.message); return 1500; },
    ...clock,
  });
  await p.start();
  assert.deepEqual(errors, ['bad payload']);
  assert.deepEqual(clock.delays(), [1500]);
  p.stop();
});

test('visibility binder owns listener cleanup and the poller lifetime', async () => {
  const clock = fakeClock();
  const listeners = new Set();
  let hidden = false, calls = 0;
  const doc = {
    get visibilityState() { return hidden ? 'hidden' : 'visible'; },
    addEventListener(name, fn) { if (name === 'visibilitychange') listeners.add(fn); },
    removeEventListener(name, fn) { listeners.delete(fn); },
    emit() { for (const fn of listeners) fn(); },
  };
  const p = createVisiblePoller({ load: async () => { calls++; }, onData: () => 1000, onError: () => 1000, ...clock });
  const unbind = bindPageVisibility(p, doc);
  await p.start();
  assert.equal(calls, 1);
  hidden = true; doc.emit();
  assert.equal(clock.count(), 0);
  hidden = false; doc.emit();
  await flush();
  assert.equal(calls, 2);
  unbind();
  assert.equal(listeners.size, 0);
  assert.equal(p.live, false);
  assert.equal(clock.count(), 0);
});

test('reschedule changes the next timer without another read', async () => {
  const clock = fakeClock();
  let calls = 0;
  const p = createVisiblePoller({ load: async () => { calls++; }, onData: () => 5000, onError: () => 5000, ...clock });
  await p.start();
  assert.equal(calls, 1);
  assert.deepEqual(clock.delays(), [5000]);
  p.reschedule(10000);
  assert.equal(calls, 1);
  assert.deepEqual(clock.delays(), [10000]);
  p.stop();
});

test('stop then start drops the old answer but still runs the requested fresh read', async () => {
  const clock = fakeClock();
  const pending = [], applied = [];
  let calls = 0;
  const p = createVisiblePoller({
    load: () => { calls++; return new Promise((resolve) => pending.push(resolve)); },
    onData: (value) => { applied.push(value); return null; },
    onError: () => null,
    ...clock,
  });
  p.start();
  await flush();
  p.stop();
  p.start();
  pending.shift()('old');
  await flush();
  assert.equal(calls, 2);
  assert.deepEqual(applied, []);
  pending.shift()('new');
  await flush();
  assert.deepEqual(applied, ['new']);
  p.stop();
});
