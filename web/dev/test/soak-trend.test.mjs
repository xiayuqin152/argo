import test from 'node:test';
import assert from 'node:assert/strict';
import { analyze, judge, fit, measureState, monotoneShare, parseCsv, METRICS } from '../soak-trend.mjs';

const GOR = METRICS.find((m) => m.key === 'loomd_goroutines');
const RSS = METRICS.find((m) => m.key === 'loomd_rss_kb');

// A run with 4 warm, 8 churn and 12 settle samples, 30 s apart. `at(i, phase)`
// gives the metric value of sample i.
function run(at, key = 'loomd_goroutines') {
  const rows = [];
  const phases = [...Array(4).fill('warm'), ...Array(8).fill('churn'), ...Array(12).fill('settle')];
  phases.forEach((phase, i) => rows.push({ t: i * 30, phase, [key]: at(i, phase) }));
  return rows;
}

test('fit recovers slope and r2 of a line, and r2 0 of a constant', () => {
  const line = fit([0, 1, 2, 3], [5, 7, 9, 11]);
  assert.equal(line.slope, 2);
  assert.ok(Math.abs(line.r2 - 1) < 1e-12);
  assert.deepEqual(fit([0, 1, 2], [4, 4, 4]), { slope: 0, r2: 0 });
  assert.deepEqual(fit([1], [1]), { slope: 0, r2: 0 });
});

test('monotoneShare is 1 for a series that never falls', () => {
  assert.equal(monotoneShare([1, 1, 2, 5]), 1);
  assert.equal(monotoneShare([5, 4, 3, 2]), 0);
  assert.equal(monotoneShare([1, 2, 1, 2, 3]), 0.75);
});

test('a flat run is steady', () => {
  const r = judge(run(() => 100), GOR);
  assert.equal(r.verdict, '平稳');
  assert.equal(r.baseline, 100);
});

test('a spike during churn that is released after it is steady', () => {
  const r = judge(run((i, phase) => (phase === 'churn' ? 400 : 100 + (i % 2))), GOR);
  assert.equal(r.verdict, '平稳', JSON.stringify(r));
  assert.equal(r.peak, 400);
});

test('a level that churn raised and never released is growth', () => {
  const r = judge(run((i, phase) => (phase === 'warm' ? 100 : 100 + (phase === 'churn' ? (i - 3) * 25 : 200))), GOR);
  assert.equal(r.verdict, '增长');
  assert.match(r.note, /没有回到基线/);
});

test('a metric still rising after the load stopped is growth', () => {
  const r = judge(run((i, phase) => (phase === 'settle' ? 100 + (i - 12) * 3 : 100)), GOR);
  assert.equal(r.verdict, '增长');
  assert.match(r.note, /仍在上升/);
});

test('noise below the materiality floor is steady', () => {
  const r = judge(run((i) => 100 + (i % 3)), GOR);
  assert.equal(r.verdict, '平稳');
  const mem = judge(run((i) => 200_000 + (i % 5) * 2_000, 'loomd_rss_kb'), RSS);
  assert.equal(mem.verdict, '平稳');
});

test('memory that falls well below the warm level is reported as falling', () => {
  const r = judge(run((i, phase) => (phase === 'settle' ? 150_000 : 400_000), 'loomd_rss_kb'), RSS);
  assert.equal(r.verdict, '回落');
});

test('a column that was never collected has no verdict', () => {
  const results = analyze(run(() => 1));
  assert.equal(results.find((r) => r.key === 'js_heap').verdict, '无数据');
  assert.equal(results.find((r) => r.key === 'loomd_goroutines').verdict, '平稳');
});

test('parseCsv keeps text columns and blanks', () => {
  const rows = parseCsv('t,phase,js_heap\n0,warm,\n30,settle,12\n');
  assert.deepEqual(rows, [{ t: '0', phase: 'warm', js_heap: '' }, { t: '30', phase: 'settle', js_heap: '12' }]);
  assert.equal(judge(rows, METRICS.find((m) => m.key === 'js_heap')).verdict, '无数据');
});

test('ptyd accounts for the bounded buffers of live terminals', async (t) => {
  const heap = METRICS.find((m) => m.key === 'ptyd_heap_inuse');
  const base = 20 << 20;
  // server.go: 1 MiB replay; file_grant.go: <=601 output stamps, including
  // slice capacity and allocator rounding in a 64 KiB metadata allowance.
  const perTerminal = (1 << 20) + (64 << 10);
  const series = (end, terminals = 12) => run((i, phase) => phase === 'warm' ? base : end, heap.key)
    .map((r) => ({ ...r, terminals: r.phase === 'churn' ? 40 : terminals }));

  await t.test('filling buffers within capacity is steady', () => {
    const r = judge(series(base + 12 * perTerminal), heap);
    assert.equal(r.verdict, '平稳', JSON.stringify(r));
    assert.equal(r.allowance, 12 * perTerminal);
    assert.match(r.note, /缓冲/);
  });
  await t.test('a plateau above live capacity is retained growth', () => {
    const r = judge(series(base + 12 * perTerminal + (12 << 20)), heap);
    assert.equal(r.verdict, '增长', JSON.stringify(r));
    assert.match(r.note, /超出.*缓冲/);
  });
  await t.test('deleted churn terminals do not enlarge the allowance', () => {
    const r = judge(series(base + 12 * perTerminal + (12 << 20), 3), heap);
    assert.equal(r.allowance, 3 * perTerminal);
    assert.equal(r.verdict, '增长');
  });
  await t.test('zero live terminals get no buffer allowance', () => {
    const r = judge(series(base + (12 << 20), 0), heap);
    assert.equal(r.allowance, 0);
    assert.equal(r.verdict, '增长');
  });
  await t.test('continued filling below capacity is steady', () => {
    const rows = run((i, phase) => phase === 'settle' ? base + (i - 11) * (1 << 20) : base, heap.key)
      .map((r) => ({ ...r, terminals: 12 }));
    assert.equal(judge(rows, heap).verdict, '平稳');
  });
  await t.test('RSS uses the same buffer capacity in KiB', () => {
    const rss = METRICS.find((m) => m.key === 'ptyd_rss_kb');
    const rows = series(base + 12 * perTerminal).map((r) => ({ ...r, [rss.key]: r[heap.key] / 1024 }));
    assert.equal(judge(rows, rss).allowance, 12 * perTerminal / 1024);
  });
});

test('state accounts only for bounded fixture history and rejects excess bytes in each run', () => {
  const runs = new Map([['live', true], ['churn', false]]);
  const files = [
    ['usage-stats.json', 2000],
    ['sessions/live/events.jsonl', 3000],
    ['sessions/live/observer/hooks/hooks.json', 2500],
    ['sessions/churn/manifest.json', 512],
    ['sessions/churn/events.jsonl', 760],
    ['sessions/unknown/events.jsonl', 800],
    ['sessions/live/tmp.bin', 100],
    ['ordinary.bin', 250],
  ];
  assert.deepEqual(measureState(files, runs, 3, 2), {
    state_bytes: 9922, run_count: 2, run_bytes: 3012, event_bytes: 3760, index_bytes: 2000, state_other_bytes: 1150,
  });
  const excess = measureState([
    ['sessions/live/kit.json', 8193], ['sessions/churn/kit.json', 300],
    ['sessions/live/events.jsonl', 1930], ['sessions/churn/events.jsonl', 793],
    ['usage-stats.json', 1100],
  ], runs, 0, 0);
  assert.equal(excess.state_other_bytes, 1 + 10 + 25 + 76);
});

test('durable runs do not hide growth in temporary files or the same run', () => {
  const runs = new Map(Array.from({ length: 400 }, (_, i) => [String(i), false]));
  const files = [...runs.keys()].map(id => [`sessions/${id}/observer/hooks/hooks.json`, 3000]);
  const verdict = extra => analyze(run((i, phase) => 0).map(({ t, phase }) => ({
    t, phase, ...measureState(phase === 'warm' ? [] : [...files, ...extra], runs, t, 0),
  }))).find(m => m.key === 'state_other_bytes').verdict;
  assert.equal(verdict([]), '平稳');
  for (const file of ['sessions/7/kit.json', 'sessions/7/events.jsonl', 'usage-stats.json', 'unknown']) {
    assert.equal(verdict([[file, 2 << 20]]), '增长', file);
  }
  assert.equal(judge(run((i, phase) => phase === 'warm' ? 0 : 2 << 20, 'state_bytes'),
    METRICS.find(m => m.key === 'state_bytes')).verdict, '增长', 'unclassified samples count all state');
});
