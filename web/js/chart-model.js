// Pure parts of the shared SVG chart (web/js/chart.js): value formats per
// unit, "nice" y ticks, time ticks, line/area paths with gaps, the hover
// readout and the text summary used as the chart's accessible name. No DOM
// here, so node tests drive every rule directly.
import { clockText } from './time-text.js';
import { formatTokens } from './usage.js';

// Units a chart's y axis can be in. `bytes` and `rate` (bytes per second) use
// 1024 steps like the rest of the page (hostres.js formatBytes) with the
// labels people read in system monitors: KB, MB, GB.
// `value` is a metric's raw number with 5 significant digits (0.99712).
// `tokens` is a token count in the page's compact Chinese magnitudes (1.2万).
export const UNITS = ['percent', 'bytes', 'rate', 'number', 'value', 'tokens'];

const BYTE_STEPS = [['B', 1], ['KB', 1024], ['MB', 1024 ** 2], ['GB', 1024 ** 3], ['TB', 1024 ** 4]];

function trim(v, digits) {
  // 12.0 → "12", 1.50 → "1.5": a format never shows precision it does not have.
  return String(Number(v.toFixed(digits)));
}

// byteStep picks the largest step the value reaches (at least B).
function byteStep(v) {
  let pick = BYTE_STEPS[0];
  for (const s of BYTE_STEPS) if (Math.abs(v) >= s[1]) pick = s;
  return pick;
}

// formatValue is the tooltip/KPI text of one value: 45.2%, 12.3 GB,
// 850 KB/s, 1.25. A token count uses the page's compact magnitudes (1.2万).
// null/NaN is 「—」, never 0.
export function formatValue(v, unit) {
  if (v === null || v === undefined || !Number.isFinite(v)) return '—';
  if (unit === 'percent') return `${trim(v, v >= 10 ? 0 : 1)}%`;
  if (unit === 'value') return String(Number(v.toPrecision(5)));
  if (unit === 'tokens') return formatTokens(v) || '0';
  if (unit === 'bytes' || unit === 'rate') {
    const [label, size] = byteStep(v);
    const n = v / size;
    const text = trim(n, size === 1 || n >= 100 ? 0 : 1);
    return `${text} ${label}${unit === 'rate' ? '/s' : ''}`;
  }
  return trim(v, Math.abs(v) >= 100 ? 0 : 2);
}

function niceStep(raw) {
  if (!(raw > 0)) return 1;
  const p = 10 ** Math.floor(Math.log10(raw));
  const f = raw / p;
  const n = f <= 1 ? 1 : f <= 2 ? 2 : f <= 2.5 ? 2.5 : f <= 5 ? 5 : 10;
  return n * p;
}

// yScale returns the axis for values up to `max`: ticks from 0 in clean
// steps of the unit the axis is labelled in (0 / 2 / 4 / 6 GB, not
// 0 / 2.15 / 4.3 GB) up to a nice top. `fixedMax` (100 for percent, total
// memory) pins the top instead; ticks then stop at the last clean step below
// it. A finite `min` fits the axis to [min, max] instead of starting at 0, so
// a 0.3% dip on a 99% line is visible (metric pane, FT35-02). At most
// `count` + 1 ticks.
export function yScale(max, unit, { fixedMax = null, count = 4, min = null } = {}) {
  const fixed = Number.isFinite(fixedMax) && fixedMax > 0;
  const fit = !fixed && Number.isFinite(min) && Number.isFinite(max);
  const top = fixed ? fixedMax : fit ? max : Math.max(Number.isFinite(max) ? max : 0, 0);
  const [label, size] = unit === 'bytes' || unit === 'rate' ? byteStep(Math.max(Math.abs(top), fit ? Math.abs(min) : 0) || 1) : ['', 1];
  const scaled = top / size;
  let lo = 0, end, step;
  if (fit) {
    const low = min / size;
    // A flat line still gets an axis around it.
    const span = scaled - low || Math.abs(scaled) * 0.1 || 1;
    step = niceStep(span / count);
    lo = Math.floor(low / step + 1e-9) * step;
    end = Math.max(Math.ceil(scaled / step - 1e-9) * step, lo + step);
  } else {
    step = scaled > 0 ? niceStep(scaled / count) : 1;
    end = fixed ? scaled : Math.max(Math.ceil(scaled / step - 1e-9) * step, step);
  }
  const ticks = [];
  for (let k = 0; lo + k * step <= end + step * 1e-6; k++) ticks.push((lo + k * step) * size);
  const digits = Number.isInteger(step) ? 0 : Math.min((String(step).split('.')[1] || '').length, 3);
  return {
    min: lo * size,
    max: end * size,
    ticks,
    // The axis unit is printed once (unitLabel); tick labels are bare numbers,
    // except percent, which reads better as 50% on every tick.
    unitLabel: unit === 'rate' ? `${label}/s` : unit === 'bytes' ? label : '',
    tickText: (v) => unit === 'tokens' ? (formatTokens(v) || '0') : trim(v / size, digits) + (unit === 'percent' ? '%' : ''),
  };
}

// yFrac is v's height in [min, max] as 0–1, clamped.
export function yFrac(v, min, max) {
  return max > min ? (Math.min(Math.max(v, min), max) - min) / (max - min) : 0;
}

// timeTicks picks round local wall-clock times (every 5/10/15/30/60 minutes)
// inside [from, to], at most `count` of them.
export function timeTicks(from, to, { count = 6 } = {}) {
  if (!(to > from)) return [];
  const span = to - from;
  const minute = 60_000;
  const step = [1, 2, 5, 10, 15, 30, 60, 120, 180, 360].map((m) => m * minute).find((s) => span / s <= count) || 720 * minute;
  // Local minutes, so the labels sit on :00/:15 of the clock the user reads.
  const offset = new Date(from).getTimezoneOffset() * minute;
  const first = Math.ceil((from - offset) / step) * step + offset;
  const out = [];
  for (let t = first; t <= to; t += step) out.push(t);
  return out;
}

export { clockText };

// segments splits a series into runs of drawable points in a w × h box (y
// grows downwards). A null value, or a time gap wider than `gap` ms, ends a
// run instead of drawing a line across data that does not exist.
function segments(xs, ys, { from, to, min = 0, max, w, h, gap = Infinity }) {
  const sx = (t) => (to > from ? ((t - from) / (to - from)) * w : 0);
  const sy = (v) => h - yFrac(v, min, max) * h;
  const segs = [];
  let cur = [];
  for (let i = 0; i < xs.length; i++) {
    const v = ys[i];
    if (v === null || v === undefined || !Number.isFinite(v)) { if (cur.length) segs.push(cur); cur = []; continue; }
    if (cur.length && xs[i] - xs[i - 1] > gap) { segs.push(cur); cur = []; }
    cur.push([sx(xs[i]), sy(v)]);
  }
  if (cur.length) segs.push(cur);
  return segs;
}

// linePath is the SVG `d` of the runs with two or more points; `area` closes
// each run down to the baseline. A lone point has no line: lonePoints lists
// those so the chart draws them as dots.
export function linePath(xs, ys, opts) {
  const f = (n) => String(Math.round(n * 10) / 10);
  const h = opts.h;
  return segments(xs, ys, opts).filter((s) => s.length > 1).map((s) => {
    const line = s.map(([x, y], i) => `${i ? 'L' : 'M'}${f(x)} ${f(y)}`).join('');
    return opts.area ? `${line}L${f(s[s.length - 1][0])} ${f(h)}L${f(s[0][0])} ${f(h)}Z` : line;
  }).join('');
}

// lonePoints are the points with no neighbour to draw a line to, as
// fractions of the box (0–1), for dots positioned in percent.
export function lonePoints(xs, ys, opts) {
  return segments(xs, ys, { ...opts, w: 1, h: 1 }).filter((s) => s.length === 1).map((s) => s[0]);
}

// nearestIndex is the hover snap: the index whose time is closest to t.
// xs is sorted ascending. -1 for an empty series.
export function nearestIndex(xs, t) {
  if (!xs.length) return -1;
  let lo = 0, hi = xs.length - 1;
  while (hi - lo > 1) {
    const mid = (lo + hi) >> 1;
    if (xs[mid] <= t) lo = mid; else hi = mid;
  }
  return Math.abs(xs[hi] - t) < Math.abs(t - xs[lo]) ? hi : lo;
}

// readout is the tooltip at index i: the time and every series' value there
// (values lead, labels follow), reference lines last.
export function readout(data, i) {
  if (i < 0 || i >= data.x.length) return null;
  return {
    time: clockText(data.x[i]),
    note: data.notes?.[i] || '',
    rows: data.series.map((s) => ({ key: s.key, label: s.label, color: s.color, text: formatValue(s.values[i], data.unit) })),
  };
}

function stats(values) {
  const v = values.filter((x) => Number.isFinite(x));
  if (!v.length) return null;
  return { last: v[v.length - 1], max: Math.max(...v), avg: v.reduce((a, b) => a + b, 0) / v.length };
}

// summary is the chart's accessible name: what it shows, the time range and
// each series' latest, highest and average value, so nothing depends on the
// colors or on hovering.
export function summary(data) {
  const n = data.x.length;
  if (!n) return `${data.title}：暂无数据`;
  const range = `${clockText(data.x[0])}–${clockText(data.x[n - 1])}`;
  const parts = data.series.map((s) => {
    const st = stats(s.values);
    if (!st) return `${s.label} 无数据`;
    return `${s.label} 最新 ${formatValue(st.last, data.unit)}，最高 ${formatValue(st.max, data.unit)}，平均 ${formatValue(st.avg, data.unit)}`;
  });
  const refs = (data.refs || []).map((r) => r.label).filter(Boolean);
  return `${data.title}，${range}：${parts.join('；')}${refs.length ? `；参考线 ${refs.join('、')}` : ''}`;
}

// seriesMin is the smallest value any series reaches (null when none has one).
export function seriesMin(data) {
  let m = Infinity;
  for (const s of data.series) for (const v of s.values) if (Number.isFinite(v) && v < m) m = v;
  return Number.isFinite(m) ? m : null;
}

// seriesMax is the largest value any series or reference line reaches.
export function seriesMax(data) {
  let m = 0;
  for (const s of data.series) for (const v of s.values) if (Number.isFinite(v) && v > m) m = v;
  for (const r of data.refs || []) if (Number.isFinite(r.value) && r.value > m) m = r.value;
  return m;
}
