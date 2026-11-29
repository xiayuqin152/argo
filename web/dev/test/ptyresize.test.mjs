// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { createResizeGate, WINDOW_RESIZE_DELAY } from '../../js/ptyresize.js';

function harness() {
  let dragging = false, now = 0, seq = 0;
  const timers = new Map();
  const gate = createResizeGate({
    isDragging: () => dragging,
    setTimer: (fn, ms) => { const id = ++seq; timers.set(id, { fn, at: now + ms }); return id; },
    clearTimer: (id) => timers.delete(id),
  });
  const advance = (ms) => {
    now += ms;
    for (const [id, t] of [...timers]) if (t.at <= now) { timers.delete(id); t.fn(); }
  };
  const pane = (name, log) => ({ refit: () => log.push(name) });
  return { gate, advance, setDragging: (v) => { dragging = v; }, pane };
}

test('resizes go out at once when nothing is in progress', () => {
  const { gate, pane } = harness();
  assert.equal(gate.allow(pane('a', [])), true);
  assert.equal(gate.held, 0);
});

test('a drag holds every resize; each held pane refits once when it ends (TM-04)', () => {
  const { gate, setDragging, pane } = harness();
  const log = [];
  const a = pane('a', log), b = pane('b', log);
  setDragging(true);
  for (let i = 0; i < 60; i++) { assert.equal(gate.allow(a), false); assert.equal(gate.allow(b), false); }
  assert.equal(gate.held, 2);
  gate.dragEnded(); // body class changed but still dragging
  assert.deepEqual(log, []);
  setDragging(false);
  gate.dragEnded();
  assert.deepEqual(log, ['a', 'b']);
  assert.equal(gate.held, 0);
  gate.dragEnded();
  assert.deepEqual(log, ['a', 'b'], 'nothing left to flush');
  assert.equal(gate.allow(a), true);
});

test('window resize: trailing debounce after the last resize event', () => {
  const { gate, advance, pane } = harness();
  const log = [];
  const a = pane('a', log);
  assert.equal(WINDOW_RESIZE_DELAY, 150);
  for (let i = 0; i < 30; i++) { gate.windowResized(); assert.equal(gate.allow(a), false); advance(16); }
  assert.deepEqual(log, []);
  advance(WINDOW_RESIZE_DELAY - 17);
  assert.deepEqual(log, [], 'not before the delay since the last event');
  advance(1);
  assert.deepEqual(log, ['a']);
  assert.equal(gate.allow(a), true);
});

test('a window resize during a drag waits for both to end', () => {
  const { gate, advance, setDragging, pane } = harness();
  const log = [];
  const a = pane('a', log);
  setDragging(true);
  gate.windowResized();
  gate.allow(a);
  advance(200);
  assert.deepEqual(log, [], 'timer ended but the drag goes on');
  setDragging(false);
  gate.windowResized();
  gate.dragEnded();
  assert.deepEqual(log, [], 'drag ended but a window resize is in progress');
  advance(150);
  assert.deepEqual(log, ['a']);
});

test('take: a held resize sent by input is not sent again', () => {
  const { gate, setDragging, pane } = harness();
  const log = [];
  const a = pane('a', log);
  setDragging(true);
  gate.allow(a);
  assert.equal(gate.take(a), true);
  assert.equal(gate.take(a), false);
  setDragging(false);
  gate.dragEnded();
  assert.deepEqual(log, []);
});
