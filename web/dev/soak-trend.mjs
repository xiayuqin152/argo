// Trend judgement for web/dev/soak.mjs (pure, no I/O). A soak run records one
// row per sample; `phase` is "warm" (steady load only), "churn" (create/delete
// rounds), "flood" (one big output) or "settle" (steady load again). A resource
// that was released must come back to its warm level once the churn and the
// flood are over, so the verdict compares the settle window with the warm
// baseline and also fits a line through the settle window: a metric that is
// still rising after the load went away is a leak. Known bounded buffers may
// fill after warm-up: only growth beyond their live-entity capacity counts.

// internal/ptyd/server.go ReplaySize = 1 MiB. file_grant.go keeps <=601
// 40-byte outputStamp values on 64-bit hosts; 64 KiB covers backing-slice
// growth and allocator rounding. This is per LIVE terminal, never churn total.
const PTYD_BUFFER_BYTES = (1 << 20) + (64 << 10);

// kind "count": goroutines, fds, processes. kind "bytes": memory and disk.
// minAbs is the smallest absolute change worth reporting, in the metric's unit.
export const METRICS = [
  { key: 'loomd_rss_kb', label: 'argo RSS (KiB)', kind: 'bytes', minAbs: 32 * 1024 },
  { key: 'ptyd_rss_kb', label: 'ptyd RSS (KiB)', kind: 'bytes', minAbs: 32 * 1024, bufferPerTerminal: PTYD_BUFFER_BYTES / 1024 },
  { key: 'loomd_goroutines', label: 'argo goroutines', kind: 'count', minAbs: 5 },
  { key: 'ptyd_goroutines', label: 'ptyd goroutines', kind: 'count', minAbs: 5 },
  { key: 'loomd_fds', label: 'argo fds', kind: 'count', minAbs: 5 },
  { key: 'ptyd_fds', label: 'ptyd fds', kind: 'count', minAbs: 5 },
  { key: 'loomd_heap_inuse', label: 'argo Go heap in use (bytes)', kind: 'bytes', minAbs: 8 << 20 },
  { key: 'ptyd_heap_inuse', label: 'ptyd Go heap in use (bytes)', kind: 'bytes', minAbs: 8 << 20, bufferPerTerminal: PTYD_BUFFER_BYTES },
  { key: 'state_bytes', label: 'state directory (bytes)', kind: 'bytes', minAbs: 1 << 20 },
  { key: 'procs', label: 'processes of this run', kind: 'count', minAbs: 3 },
  { key: 'js_heap', label: 'page JS heap (bytes)', kind: 'bytes', minAbs: 8 << 20 },
  { key: 'dom_nodes', label: 'page DOM nodes', kind: 'count', minAbs: 200 },
  { key: 'js_listeners', label: 'page JS event listeners', kind: 'count', minAbs: 50 },
];

export const mean = (xs) => (xs.length ? xs.reduce((a, b) => a + b, 0) / xs.length : NaN);

// Ordinary least squares of y over x. r2 is 0 for a constant series.
export function fit(xs, ys) {
  const n = xs.length;
  if (n < 2) return { slope: 0, r2: 0 };
  const mx = mean(xs), my = mean(ys);
  let sxx = 0, sxy = 0, syy = 0;
  for (let i = 0; i < n; i++) {
    sxx += (xs[i] - mx) ** 2;
    sxy += (xs[i] - mx) * (ys[i] - my);
    syy += (ys[i] - my) ** 2;
  }
  if (sxx === 0) return { slope: 0, r2: 0 };
  const slope = sxy / sxx;
  return { slope, r2: syy === 0 ? 0 : (sxy * sxy) / (sxx * syy) };
}

// Fraction of consecutive steps that did not fall: 1 for a series that only
// ever rises or stays put.
export function monotoneShare(ys) {
  if (ys.length < 2) return 1;
  let up = 0;
  for (let i = 1; i < ys.length; i++) if (ys[i] >= ys[i - 1]) up++;
  return up / (ys.length - 1);
}

const column = (rows, key) => rows.map((r) => Number(r[key])).filter((v) => Number.isFinite(v));

// One metric. rows are the samples of the whole run, in time order, with
// numeric `t` (seconds) and the metric column (blank/NaN when not collected).
export function judge(rows, metric) {
  const have = rows.filter((r) => r[metric.key] !== '' && r[metric.key] != null && Number.isFinite(Number(r[metric.key])));
  const warm = have.filter((r) => r.phase === 'warm');
  const settle = have.filter((r) => r.phase === 'settle');
  if (warm.length < 1 || settle.length < 2) return { key: metric.key, label: metric.label, verdict: '无数据', note: `warm=${warm.length} settle=${settle.length} 个样本` };
  const baseline = mean(column(warm.slice(-3), metric.key));
  const tail = settle.slice(-Math.max(2, Math.ceil(settle.length / 3)));
  const settled = mean(column(tail, metric.key));
  const { slope, r2 } = fit(settle.map((r) => Number(r.t) / 60), column(settle, metric.key));
  const windowMin = (Number(settle.at(-1).t) - Number(settle[0].t)) / 60;
  const drift = settled - baseline;
  const rel = drift / Math.max(Math.abs(baseline), 1);
  const bounded = metric.bufferPerTerminal != null && tail.every((r) => r.terminals !== '' && r.terminals != null && Number.isFinite(Number(r.terminals)));
  const allowance = bounded ? mean(column(tail, 'terminals')) * metric.bufferPerTerminal : 0;
  const excess = drift - allowance;
  const peak = Math.max(...column(have, metric.key));
  const projected = slope * windowMin; // growth the settle-window line adds over the window
  const material = (v) => Math.abs(v) >= metric.minAbs;
  const relLimit = metric.kind === 'count' ? 0.1 : 0.3;
  const stillRising = excess > 0 && slope > 0 && r2 >= 0.7 && material(projected) && projected / Math.max(Math.abs(baseline), 1) > (metric.kind === 'count' ? 0.05 : 0.1);
  const notRecovered = excess > 0 && material(excess) && (bounded || rel > relLimit);
  const monotone = monotoneShare(column(have, metric.key));
  let verdict = '平稳';
  if (notRecovered || stillRising) verdict = '增长';
  else if (drift < 0 && material(drift) && -rel > relLimit) verdict = '回落';
  const reasons = [];
  if (bounded) reasons.push(`活跃终端缓冲容量 ${fmt(allowance)}（终端数 × 每终端 ${fmt(metric.bufferPerTerminal)}）`);
  if (notRecovered) reasons.push(bounded
    ? `超出 warm 基线及终端缓冲容量 ${fmt(excess)}，没有回到基线`
    : `稳态均值比 warm 基线高 ${fmt(drift)}（${(rel * 100).toFixed(0)}%），没有回到基线`);
  if (stillRising) reasons.push(`稳态窗口内仍在上升：斜率 ${fmt(slope)}/分钟，R²=${r2.toFixed(2)}`);
  return {
    key: metric.key, label: metric.label, verdict, baseline, settled, peak, drift, rel, allowance,
    slopePerMin: slope, r2, monotone, samples: have.length, note: reasons.join('；'),
  };
}

const fmt = (v) => (Math.abs(v) >= 1000 ? Math.round(v).toLocaleString('en-US') : Number(v.toFixed(2)).toString());

// These are the durable outputs of the two synthetic CLI scripts. Count
// only runs we actually launched. Unknown files, excess bytes in any one
// run and all other state remain subject to the ordinary growth check.
const runMetadata = new Set([
  'manifest.json', 'kit.json', 'binding.json', 'runtime.json', 'review-base.json',
  'statusline-settings.json', 'agent-env.json', 'fg-bin/claude', 'fg.sid', 'otel-token',
  'observer/hooks/hooks.json', 'observer/.claude-plugin/plugin.json',
]);

export function measureState(files, runs, seconds, sessions) {
  const sizes = new Map();
  let total = 0, metadata = 0, events = 0, index = 0;
  for (const [file, bytes] of files) {
    total += bytes;
    if (file === 'usage-stats.json') index = bytes;
    const match = /^sessions\/([^/]+)\/(.+)$/.exec(file);
    if (!match || !runs.has(match[1])) continue;
    const [, id, name] = match;
    if (name === 'events.jsonl') {
      // One SessionStart, then four hooks per three seconds. The short
      // fixture emits at most one extra hook. Actual lines are 300–340 B.
      const count = runs.get(id) ? 1 + 4 * (1 + Math.floor(seconds / 3)) : 2;
      events += Math.min(bytes, count * 384);
    } else if (runMetadata.has(name)) {
      sizes.set(id, (sizes.get(id) || 0) + bytes);
    }
  }
  // ~6 KiB per run and ~350 B per synthetic transcript on disk. Never
  // offset excess data for one run with unused space from a different one.
  for (const bytes of sizes.values()) metadata += Math.min(bytes, 8192);
  index = Math.min(index, (sessions + runs.size) * 512);
  return { state_bytes: total, run_count: sizes.size, run_bytes: metadata, event_bytes: events,
    index_bytes: index, state_other_bytes: total - metadata - events - index };
}

export function analyze(rows) {
  return METRICS.map(m => {
    if (m.key !== 'state_bytes' || !rows.some(r => r.state_other_bytes != null)) return judge(rows, m);
    const result = judge(rows, { ...m, key: 'state_other_bytes', label: 'state excluding bounded history (bytes)' });
    const peak = Math.max(...column(rows, 'state_bytes'));
    result.note = [`目录总量峰值 ${fmt(peak)} B`, result.note].filter(Boolean).join('；');
    return result;
  });
}

export function growing(results) {
  return results.filter((r) => r.verdict === '增长');
}

// Plain-text table for the console and summary.md.
export function table(results) {
  const head = ['指标', '判断', 'warm 基线', '稳态均值', '峰值', '稳态斜率/分钟', 'R²', '备注'];
  const lines = [head.join(' | '), head.map(() => '---').join(' | ')];
  for (const r of results) {
    if (r.verdict === '无数据') { lines.push([r.label, r.verdict, '', '', '', '', '', r.note].join(' | ')); continue; }
    lines.push([r.label, r.verdict, fmt(r.baseline), fmt(r.settled), fmt(r.peak), fmt(r.slopePerMin), r.r2.toFixed(2), r.note].join(' | '));
  }
  return lines.join('\n');
}

export function parseCsv(text) {
  const [head, ...lines] = text.trim().split('\n');
  const cols = head.split(',');
  return lines.map((line) => Object.fromEntries(line.split(',').map((v, i) => [cols[i], v])));
}
