import test from 'node:test';
import assert from 'node:assert/strict';
import { createPaintGate, TERMINAL_PAINT_CAP_MS } from '../../js/terminal-paint.js';

function clock() {
  const timers = [];
  return { timers, setTimeout: (fn, ms) => { timers.push({ fn, ms }); }, fire: () => { for (const t of timers.splice(0)) t.fn(); } };
}
const settled = (p) => Promise.race([p.then(() => true), new Promise((r) => setImmediate(() => r(false)))]);

test('waits until a visible terminal has its first screen', async () => {
  const c = clock();
  const gate = createPaintGate({ timers: c });
  const w = gate.wait();
  assert.equal(await settled(w), false, 'the editor holds');
  gate.open();
  assert.equal(await settled(w), true);
});

test('the cap releases background work when no terminal goes live', async () => {
  const c = clock();
  const gate = createPaintGate({ timers: c });
  const w = gate.wait();
  assert.deepEqual(c.timers.map((t) => t.ms), [TERMINAL_PAINT_CAP_MS]);
  assert.equal(TERMINAL_PAINT_CAP_MS, 1500);
  c.fire();
  assert.equal(await settled(w), true);
});

test('once open, later callers never wait; opening before any wait is enough', async () => {
  const c = clock();
  const gate = createPaintGate({ timers: c });
  gate.open();
  assert.equal(await settled(gate.wait()), true);
  assert.equal(c.timers.length, 0, 'no cap timer once open');
  gate.open(); // a second terminal's screen changes nothing
  assert.equal(gate.opened, true);
});
