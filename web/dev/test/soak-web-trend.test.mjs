import test from 'node:test';
import assert from 'node:assert/strict';
import { rollingMin, trendVerdict } from '../soak-web-trend.mjs';

const alternation = (a, b, n) => Array.from({ length: n }, (_, i) => (i % 2 ? b : a));

test('rollingMin keeps the lower state of an A,B alternation', () => {
  assert.deepEqual(rollingMin([2, 1, 2, 1, 2], 3), [2, 1, 1, 1, 1]);
});

test('alternation between two legitimate states is not growth', () => {
  const r = trendVerdict(alternation(2291, 2522, 12), { allowance: 50 });
  assert.equal(r.rising, false, JSON.stringify(r));
  assert.equal(r.slope, 0);
});

test('a one-off spike is not growth', () => {
  const r = trendVerdict([100, 100, 100, 500, 100, 100], { allowance: 0 });
  assert.equal(r.rising, false, JSON.stringify(r));
});

test('a real per-round attached leak is growth', () => {
  // One 22-node row per round, as the injected leak does.
  const r = trendVerdict(Array.from({ length: 12 }, (_, i) => 2286 + i * 22), { allowance: 50 });
  assert.equal(r.rising, true, JSON.stringify(r));
  assert.ok(r.projected > 50);
  assert.equal(r.monotone, 1);
});

test('a real detached leak is growth', () => {
  const r = trendVerdict(Array.from({ length: 12 }, (_, i) => 250 + i * 10), { allowance: 50 });
  assert.equal(r.rising, true, JSON.stringify(r));
});

test('a leak smaller than the materiality floor stays green', () => {
  const r = trendVerdict(Array.from({ length: 12 }, (_, i) => 1000 + i * 2), { allowance: 50 });
  assert.equal(r.rising, false, JSON.stringify(r));
});

test('too few samples never claims growth', () => {
  assert.equal(trendVerdict([100, 200]).rising, false);
  assert.equal(trendVerdict([]).rising, false);
});

test('the real prefix mutation series is growth', () => {
  // From the round-1 50-round mutation on the unregistered blink manager.
  const r = trendVerdict([2540, 2730, 2931, 3403, 4022, 4521, 4884, 5298, 5588, 5988, 6052], { allowance: 50 });
  assert.equal(r.rising, true, JSON.stringify(r));
});
