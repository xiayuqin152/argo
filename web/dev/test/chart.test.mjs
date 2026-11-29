// Shared SVG chart (web/js/chart.js) without a DOM: unit formats, y ticks,
// time ticks, gap-aware paths, the hover snap and readout, the text summary.
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  formatValue, yScale, timeTicks, clockText, linePath, lonePoints, nearestIndex, readout, summary, seriesMax,
} from '../../js/chart-model.js';

const GB = 1024 ** 3, MB = 1024 ** 2, KB = 1024;

test('values format per unit and never show a missing value as 0', () => {
  assert.equal(formatValue(45.24, 'percent'), '45%');
  assert.equal(formatValue(4.56, 'percent'), '4.6%');
  assert.equal(formatValue(0, 'percent'), '0%');
  assert.equal(formatValue(12.34 * GB, 'bytes'), '12.3 GB');
  assert.equal(formatValue(512 * MB, 'bytes'), '512 MB');
  assert.equal(formatValue(850 * KB, 'rate'), '850 KB/s');
  assert.equal(formatValue(2.5 * MB, 'rate'), '2.5 MB/s');
  assert.equal(formatValue(900, 'rate'), '900 B/s');
  assert.equal(formatValue(1.25, 'number'), '1.25');
  assert.equal(formatValue(26, 'number'), '26');
  // Token counts use the page's compact Chinese magnitudes.
  assert.equal(formatValue(12400, 'tokens'), '1.2万');
  assert.equal(formatValue(0, 'tokens'), '0');
  assert.equal(formatValue(350, 'tokens'), '350');
  for (const v of [null, undefined, NaN, Infinity]) assert.equal(formatValue(v, 'percent'), '—');
});

test('y ticks are clean steps in the axis unit from 0 to a nice top', () => {
  const pctAxis = yScale(37, 'percent', { fixedMax: 100 });
  assert.deepEqual(pctAxis.ticks, [0, 25, 50, 75, 100]);
  assert.equal(pctAxis.max, 100);
  assert.deepEqual(pctAxis.ticks.map(pctAxis.tickText), ['0%', '25%', '50%', '75%', '100%']);

  const load = yScale(26.3, 'number');
  assert.deepEqual(load.ticks, [0, 10, 20, 30]);
  assert.equal(load.max, 30);

  const net = yScale(3.4 * MB, 'rate');
  assert.equal(net.unitLabel, 'MB/s');
  assert.deepEqual(net.ticks.map(net.tickText), ['0', '1', '2', '3', '4']);

  const small = yScale(0.7, 'number');
  assert.deepEqual(small.ticks.map(small.tickText), ['0', '0.2', '0.4', '0.6', '0.8']);
  const quarter = yScale(9, 'number');
  assert.deepEqual(quarter.ticks.map(quarter.tickText), ['0', '2.5', '5', '7.5', '10']);

  // A token axis keeps its clean steps but writes them compactly.
  const tokens = yScale(240000, 'tokens');
  assert.deepEqual(tokens.ticks.map(tokens.tickText), ['0', '10万', '20万', '30万']);
  assert.equal(tokens.unitLabel, '');

  // Memory pinned to the total: ticks stop at the last clean step below it,
  // the top is the total itself.
  const mem = yScale(40 * GB, 'bytes', { fixedMax: 125 * GB });
  assert.equal(mem.unitLabel, 'GB');
  assert.equal(mem.max, 125 * GB);
  assert.deepEqual(mem.ticks.map(mem.tickText), ['0', '50', '100']);

  // No data at all still gives a usable axis.
  const empty = yScale(0, 'rate');
  assert.ok(empty.max > 0);
  assert.equal(empty.ticks[0], 0);
});

test('a fitted axis spans the data so a small dip is visible', () => {
  const rate = yScale(99.8, 'value', { min: 99.4 });
  assert.deepEqual(rate.ticks.map(rate.tickText), ['99.4', '99.5', '99.6', '99.7', '99.8']);
  assert.deepEqual([rate.min, rate.max].map(rate.tickText), ['99.4', '99.8']);
  // The lowest value is drawn at the bottom of the box, not 99% of the way up.
  assert.equal(linePath([0, 1], [99.4, 99.8], { from: 0, to: 1, min: rate.min, max: rate.max, w: 10, h: 10 }), 'M0 10L10 0');
  const flat = yScale(5, 'value', { min: 5 });
  assert.ok(flat.min <= 5 && flat.max > 5, `flat line axis ${flat.min}–${flat.max}`);
  const neg = yScale(3, 'value', { min: -2 });
  assert.ok(neg.min <= -2 && neg.ticks.includes(0), `negative axis ${neg.ticks}`);
});

test('time ticks sit on round local minutes inside the window', () => {
  const end = new Date(2026, 10, 6, 1, 17, 0).getTime();
  const ticks = timeTicks(end - 3600_000, end, { count: 5 });
  assert.deepEqual(ticks.map(clockText), ['00:30', '00:45', '01:00', '01:15']);
  assert.ok(ticks.every((t) => t >= end - 3600_000 && t <= end));
  assert.deepEqual(timeTicks(end, end), []);
});

test('paths break at missing values and at time gaps; a lone point stays visible', () => {
  const x = [0, 60, 120, 180, 300, 360].map((s) => s * 1000);
  const y = [10, 20, null, 30, 40, 50];
  const d = linePath(x, y, { from: 0, to: 360_000, max: 100, w: 360, h: 100, gap: 90_000 });
  // [0,60], then [300,360]; the lone 180 (null before it, a 120 s gap after
  // it) has no line and is listed as a dot instead.
  assert.equal(d, 'M0 90L60 80M300 60L360 50');
  assert.deepEqual(lonePoints(x, y, { from: 0, to: 360_000, max: 100, gap: 90_000 }), [[0.5, 0.7]]);
  assert.deepEqual(lonePoints([0], [25], { from: 0, to: 60_000, max: 100 }), [[0, 0.75]], 'the first point after start is visible');
  const area = linePath([0, 60_000], [50, 50], { from: 0, to: 60_000, max: 100, w: 60, h: 100, area: true });
  assert.equal(area, 'M0 50L60 50L60 100L0 100Z');
  // Values above the axis top are clamped to the frame, negatives to the base.
  assert.equal(linePath([0, 1], [200, -5], { from: 0, to: 1, max: 100, w: 10, h: 100 }), 'M0 0L10 100');
  assert.equal(linePath([], [], { from: 0, to: 1, max: 1, w: 1, h: 1 }), '');
});

test('hover snaps to the nearest point and lists every series there', () => {
  const x = [1000, 2000, 3000, 4000];
  assert.equal(nearestIndex(x, 0), 0);
  assert.equal(nearestIndex(x, 2400), 1);
  assert.equal(nearestIndex(x, 2600), 2);
  assert.equal(nearestIndex(x, 99999), 3);
  assert.equal(nearestIndex([], 5), -1);
  const at = new Date(2026, 10, 6, 1, 5).getTime();
  const data = {
    unit: 'percent', x: [at],
    series: [
      { key: 'cpu', label: '占用', color: 'var(--data-1)', values: [37.4] },
      { key: 'iowait', label: 'I/O 等待', color: 'var(--data-2)', values: [null] },
    ],
  };
  assert.deepEqual(readout(data, 0), {
    time: '01:05', note: '',
    rows: [
      { key: 'cpu', label: '占用', color: 'var(--data-1)', text: '37%' },
      { key: 'iowait', label: 'I/O 等待', color: 'var(--data-2)', text: '—' },
    ],
  });
  assert.equal(readout(data, 5), null);
  // notes[i] (x-aligned text, e.g. who used the CPU) ride along; none: ''.
  assert.equal(readout({ ...data, notes: ['主要占用：go 41%'] }, 0).note, '主要占用：go 41%');
  assert.equal(readout(data, 0).note, '');
});

test('the summary names range, latest, highest and average of every series', () => {
  const t0 = new Date(2026, 10, 6, 0, 10).getTime();
  const data = {
    title: '平均负载', unit: 'number', x: [t0, t0 + 60_000, t0 + 120_000],
    series: [{ key: 'one', label: '1 分钟', values: [10, 30, 20] }, { key: 'five', label: '5 分钟', values: [null, null, null] }],
    refs: [{ value: 64, label: '64 核' }],
  };
  assert.equal(summary(data), '平均负载，00:10–00:12：1 分钟 最新 20，最高 30，平均 20；5 分钟 无数据；参考线 64 核');
  assert.equal(summary({ title: 'CPU', x: [], series: [] }), 'CPU：暂无数据');
  assert.equal(seriesMax(data), 64, 'a reference line above the data is kept on the axis');
});
