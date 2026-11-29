// FT37-03: the round trip the Mac shell reports every ~2 s, kept for 10
// minutes in the page: median / p95 / max, and 「抖」 when p95 > 3 × median.
import test from 'node:test';
import assert from 'node:assert/strict';
import { createRttLog, rttStats, rttSummary, RTT_WINDOW_MS } from '../../js/rtt-model.js';

test('stats: nearest-rank median and p95, jitter when p95 is over 3 × median', () => {
  for (const [samples, want] of [
    [[], null],
    [[80], { median: 80, p95: 80, max: 80, n: 1, jitter: false }],
    [[80, 82, 85, 84, 83, 81, 86, 85, 84, 82], { median: 83, p95: 86, max: 86, n: 10, jitter: false }],
    // The case from the backlog: mostly 85 ms, a tenth of samples near 290.
    [[...Array(18).fill(85), 260, 290], { median: 85, p95: 260, max: 290, n: 20, jitter: true }],
    [[...Array(9).fill(20), 120, 150, 290], { median: 20, p95: 290, max: 290, n: 12, jitter: true }],
  ]) assert.deepEqual(rttStats(samples), want, JSON.stringify(samples));
  assert.equal(rttSummary(rttStats([...Array(9).fill(20), 120, 150, 290])), '近 10 分钟：中位 20 ms · p95 290 ms · 最大 290 ms · 抖动大');
  assert.equal(rttSummary(null), '');
});

test('the log keeps 10 minutes, bounded, repeated values included', () => {
  let now = 0;
  const log = createRttLog({ now: () => now, cap: 5 });
  for (const ms of [80, 80, 80]) { log.push(ms); now += 2000; }
  assert.equal(log.values().length, 3, 'the same value twice is two samples');
  for (let i = 0; i < 10; i++) { log.push(90 + i); now += 1000; }
  assert.deepEqual(log.values(), [95, 96, 97, 98, 99], 'never more than cap');
  now += RTT_WINDOW_MS;
  log.push(70);
  assert.deepEqual(log.values(), [70], 'older than 10 minutes is dropped');
  assert.deepEqual(log.points().map((p) => p[1]), [70]);
  for (const bad of [-1, NaN, 'x']) log.push(bad);
  assert.deepEqual(log.values(), [70]);
});
