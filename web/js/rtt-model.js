// FT37-03: the link's round trip over time. The Mac shell already reports
// the RTT every ~2 s (loom:native {type:"rtt"}); the page keeps those
// samples for 10 minutes (no new measurement) so a jittery link — mostly
// 85 ms, every so often 290 — reads differently from a steady one.

export const RTT_WINDOW_MS = 10 * 60_000;
export const JITTER_FACTOR = 3; // 「抖」 when p95 is more than 3 × the median

// createRttLog is a bounded time window of samples.
export function createRttLog({ now = () => Date.now(), windowMs = RTT_WINDOW_MS, cap = 600 } = {}) {
  let pts = []; // [at, ms]
  const prune = () => {
    const from = now() - windowMs;
    let i = 0;
    while (i < pts.length && pts[i][0] < from) i++;
    if (i) pts = pts.slice(i);
    if (pts.length > cap) pts = pts.slice(pts.length - cap);
  };
  return {
    push(ms) {
      if (typeof ms !== 'number' || !Number.isFinite(ms) || ms < 0) return;
      pts.push([now(), Math.round(ms)]);
      prune();
    },
    points() { prune(); return pts.slice(); },
    values() { prune(); return pts.map((p) => p[1]); },
  };
}

// rttStats uses nearest-rank percentiles; null without samples.
export function rttStats(values) {
  if (!values.length) return null;
  const s = [...values].sort((a, b) => a - b);
  const rank = (p) => s[Math.max(0, Math.ceil(p * s.length) - 1)];
  const median = rank(0.5), p95 = rank(0.95);
  return { median, p95, max: s[s.length - 1], n: s.length, jitter: p95 > JITTER_FACTOR * median };
}

export function rttSummary(st) {
  if (!st) return '';
  return `近 10 分钟：中位 ${st.median} ms · p95 ${st.p95} ms · 最大 ${st.max} ms${st.jitter ? ' · 抖动大' : ''}`;
}
