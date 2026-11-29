// Trend gate for web/dev/soak-web.mjs (pure, no I/O).
//
// Samples alternate between two legitimate page states (for example a
// deferred settings/agent render that lands between two CDP reads). A
// monotone-share test alone reads A,B,A,B as "80% non-decreasing" and a
// positive least-squares slope, which is a false leak. Smooth the series with
// a trailing minimum first: alternation collapses to the lower state, while a
// real per-round leak keeps rising in every window. The gate then requires the
// smoothed line to rise materially, be mostly monotone, and explain the data
// (R²).
import { fit, monotoneShare } from './soak-trend.mjs';

// Trailing minimum over `window` samples. window=3 keeps the lower of any
// A,B alternation and still rises with a real leak.
export function rollingMin(values, window = 3) {
  const out = [];
  for (let i = 0; i < values.length; i++) {
    const start = Math.max(0, i - window + 1);
    let m = Infinity;
    for (let j = start; j <= i; j++) m = Math.min(m, values[j]);
    out.push(m);
  }
  return out;
}

// values: per-round samples in order. allowance: the same materiality floor
// as the settled final check (unraised). Returns rising=true only for a real
// trend, never for A,B alternation or a one-off spike.
export function trendVerdict(values, { allowance = 0, window = 3 } = {}) {
  if (!Array.isArray(values) || values.length < 3) {
    return { rising: false, reason: '样本不足', slope: 0, r2: 0, monotone: 1, projected: 0, smoothed: [] };
  }
  const smoothed = rollingMin(values, window);
  const xs = smoothed.map((_, i) => i);
  const { slope, r2 } = fit(xs, smoothed);
  const monotone = monotoneShare(smoothed);
  const projected = slope * (smoothed.length - 1);
  const floor = Math.max(allowance, 1);
  const rising = projected > floor && monotone >= 0.75 && r2 >= 0.6;
  const reason = rising
    ? `斜率 ${slope.toFixed(3)}/采样，投影 ${projected.toFixed(1)}，单调比例 ${monotone.toFixed(2)}，R²=${r2.toFixed(2)}`
    : `未达增长门槛（投影 ${projected.toFixed(1)} ≤ ${floor} 或单调/R² 不足）`;
  return { rising, reason, slope, r2, monotone, projected, smoothed };
}
