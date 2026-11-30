// Shared time-series chart (D71: one chart component, SVG drawn here, no
// chart library). Used by the machine monitor (hostmon.js) and meant for the
// Token speed tab next.
//
//   const c = createChart({ mini: false });
//   parent.append(c.el);
//   c.update({
//     title: 'CPU',                 // accessible name, start of the summary
//     unit: 'percent',              // 'percent' | 'bytes' | 'rate' | 'number' | 'value' | 'tokens'
//     unitLabel: 'tok/s',           // optional: override the axis unit label
//     x: [ms, ms, …],               // ascending timestamps, one per point
//     series: [{ key: 'cpu', label: '占用', color: 'var(--data-1)', values: [n|null, …], area: true }],
//     refs: [{ value: 64, label: '64 核' }],   // optional horizontal reference lines
//     yMax: 100,                    // optional fixed top (percent, total memory)
//     fit: true,                    // optional: y axis fits [min, max] instead of starting at 0
//     from, to,                     // optional x window (default first/last x)
//     gap: 90_000,                  // optional: a wider time gap breaks the line
//     notes: ['…', …],              // optional x-aligned text shown under the readout
//   });
//   c.destroy();
//
// Geometry: the SVG uses a fixed 1000 × 100 viewBox stretched to the box
// (preserveAspectRatio none) with non-scaling strokes, so a resize needs no
// re-render and the frame paints in the first frame. Axis labels, the
// crosshair, dots and the tooltip are HTML positioned in percent on top.
//
// Accessibility: the chart is role="img" with a text summary (title, range,
// latest/max/average of every series, reference lines) as its name; two or
// more series always get a legend with line keys, so identity never depends
// on color. The chart is focusable: ←/→/Home/End move the readout, leaving
// it hides it. Text uses text tokens; only marks wear the series color (--data-*).
import { h, put, asset, ensureStylesheet } from './util.js';
import { yScale, yFrac, timeTicks, clockText, linePath, lonePoints, nearestIndex, readout, summary, seriesMax, seriesMin } from './chart-model.js';

const NS = 'http://www.w3.org/2000/svg';
const W = 1000, H = 100;

function svg(tag, attrs = {}) {
  const el = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) if (v !== undefined && v !== null) el.setAttribute(k, v);
  return el;
}

export function createChart({ mini = false } = {}) {
  ensureStylesheet('monitor', asset('/css/monitor.css'));
  const plotSvg = svg('svg', { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: 'none', 'aria-hidden': 'true', focusable: 'false' });
  const yAxis = h('div.chart-y', { 'aria-hidden': 'true' });
  const xAxis = h('div.chart-x', { 'aria-hidden': 'true' });
  const cross = h('div.chart-cross', { hidden: true });
  const dots = h('div.chart-dots', { 'aria-hidden': 'true' });
  const tip = h('div.chart-tip', { hidden: true, 'aria-hidden': 'true' });
  const refLabels = h('div.chart-refs', { 'aria-hidden': 'true' });
  // Lone points (no neighbour to draw a line to) as 8 px dots.
  const marks = h('div.chart-marks', { 'aria-hidden': 'true' });
  const plot = h('div.chart-plot', plotSvg, marks, refLabels, cross, dots, tip);
  const legend = h('div.chart-legend', { 'aria-hidden': 'true' });
  const unitEl = h('span.chart-unit', { 'aria-hidden': 'true' });
  const el = mini
    ? h('div.chart.mini', { 'aria-hidden': 'true' }, plot)
    : h('div.chart', { role: 'img', tabindex: '0' }, h('div.chart-head', legend, unitEl), h('div.chart-frame', yAxis, plot, h('span'), xAxis));

  let data = null;
  let view = null; // {from, to, min, max}
  let hover = -1;
  // R14: signature of the data the chart currently renders. The host feed
  // polls every 5 s but minute-level series usually do not change between
  // polls; rebuilding the SVG on identical data is what made the panel jump.
  let lastSig = '';
  // Only fields that change what is painted participate in the signature;
  // transient hover state is excluded so moving the cursor never forces a
  // full redraw path via this check.
  const signature = (d) => JSON.stringify({
    x: d?.x, from: d?.from, to: d?.to, unit: d?.unit, unitLabel: d?.unitLabel, yMax: d?.yMax, fit: d?.fit, gap: d?.gap,
    series: (d?.series || []).map((s) => ({ label: s.label, color: s.color, area: s.area, values: s.values })),
    refs: (d?.refs || []).map((r) => [r.label, r.value]),
  });

  function hide() {
    hover = -1;
    cross.hidden = true; tip.hidden = true;
    dots.replaceChildren();
  }

  function show(i) {
    if (mini || !data || i < 0 || i >= data.x.length) { hide(); return; }
    hover = i;
    const r = readout(data, i);
    const left = ((data.x[i] - view.from) / (view.to - view.from || 1)) * 100;
    cross.hidden = false;
    cross.style.left = `${left}%`;
    dots.replaceChildren(...data.series.map((s) => {
      const v = s.values[i];
      if (!Number.isFinite(v)) return null;
      const top = 100 - yFrac(v, view.min, view.max) * 100;
      return h('i.chart-dot', { style: { left: `${left}%`, top: `${top}%`, background: s.color } });
    }).filter(Boolean));
    put(tip,
      h('div.chart-tip-time', r.time),
      ...r.rows.map((row) => h('div.chart-tip-row',
        h('i.chart-key', { style: { background: row.color } }),
        h('b', row.text), h('span', row.label))),
      r.note ? h('div.chart-tip-note', r.note) : null,
    );
    tip.hidden = false;
    // Keep the tooltip inside the plot: right of the line in the left half,
    // left of it in the right half.
    tip.classList.toggle('flip', left > 55);
    tip.style.left = `${left}%`;
  }

  function onMove(e) {
    if (!data || !data.x.length) return;
    const rect = plot.getBoundingClientRect();
    if (!rect.width) return;
    const t = view.from + ((e.clientX - rect.left) / rect.width) * (view.to - view.from);
    const i = nearestIndex(data.x, t);
    if (i !== hover) show(i);
  }

  if (!mini) {
    plot.addEventListener('pointermove', onMove);
    plot.addEventListener('pointerdown', onMove);
    plot.addEventListener('pointerleave', hide);
    el.addEventListener('focus', () => { if (data?.x.length) show(hover >= 0 ? hover : data.x.length - 1); });
    el.addEventListener('blur', hide);
    el.addEventListener('keydown', (e) => {
      if (!data?.x.length) return;
      const last = data.x.length - 1;
      const at = hover >= 0 ? hover : last;
      const next = { ArrowLeft: at - 1, ArrowRight: at + 1, Home: 0, End: last }[e.key];
      if (next !== undefined) { e.preventDefault(); show(Math.min(Math.max(next, 0), last)); }
    });
  }

  function update(next) {
    data = next;
    // R14: skip all SVG/DOM rebuilds when the rendered data is unchanged.
    // Minute-level points rarely move between 5 s polls, so this keeps the
    // panel still; hover state is preserved because `data` is still refreshed.
    const sig = signature(next);
    if (sig === lastSig) return;
    lastSig = sig;
    const xs = data.x;
    const from = Number.isFinite(data.from) ? data.from : xs[0] ?? 0;
    const to = Number.isFinite(data.to) ? data.to : xs[xs.length - 1] ?? 0;
    const scale = yScale(seriesMax(data), data.unit, { fixedMax: data.yMax ?? null, count: mini ? 2 : 4, min: data.fit ? seriesMin(data) : null });
    view = { from, to, min: scale.min, max: scale.max };
    const frac = (v) => yFrac(v, scale.min, scale.max);
    const kids = [];
    if (!mini) {
      for (const v of scale.ticks) {
        const y = H - frac(v) * H;
        kids.push(svg('path', { class: v === scale.min ? 'chart-base' : 'chart-grid', d: `M0 ${y}H${W}`, 'vector-effect': 'non-scaling-stroke' }));
      }
    }
    for (const s of data.series) {
      const opts = { from, to, min: scale.min, max: scale.max, w: W, h: H, gap: data.gap ?? Infinity };
      if (s.area) kids.push(svg('path', { class: 'chart-area', d: linePath(xs, s.values, { ...opts, area: true }), style: `fill: ${s.color}` }));
      kids.push(svg('path', { class: 'chart-line', d: linePath(xs, s.values, opts), style: `stroke: ${s.color}`, 'vector-effect': 'non-scaling-stroke' }));
    }
    const opts = { from, to, min: scale.min, max: scale.max, gap: data.gap ?? Infinity };
    marks.replaceChildren(...data.series.flatMap((s) => lonePoints(xs, s.values, opts).map(([x, y]) =>
      h('i.chart-dot', { style: { left: `${x * 100}%`, top: `${y * 100}%`, background: s.color } }))));
    const refs = (data.refs || []).filter((r) => Number.isFinite(r.value) && r.value >= scale.min && r.value <= scale.max);
    for (const r of refs) {
      const y = H - frac(r.value) * H;
      kids.push(svg('path', { class: 'chart-ref', d: `M0 ${y}H${W}`, 'vector-effect': 'non-scaling-stroke' }));
    }
    plotSvg.replaceChildren(...kids);
    if (mini) return;
    refLabels.replaceChildren(...refs.map((r) => h('span.chart-ref-label', { style: { top: `${100 - frac(r.value) * 100}%` } }, r.label)));
    yAxis.replaceChildren(...scale.ticks.map((v) => h('span', { style: { top: `${100 - frac(v) * 100}%` } }, scale.tickText(v))));
    xAxis.replaceChildren(...timeTicks(from, to, { count: 5 }).map((t) => h('span', { style: { left: `${((t - from) / (to - from || 1)) * 100}%` } }, clockText(t))));
    unitEl.textContent = data.unitLabel || scale.unitLabel;
    legend.replaceChildren(...(data.series.length > 1 ? data.series.map((s) => h('span.chart-legend-item', h('i.chart-key', { style: { background: s.color } }), s.label)) : []));
    el.setAttribute('aria-label', summary(data));
    if (hover >= 0) show(Math.min(hover, xs.length - 1));
  }

  return {
    el,
    update,
    destroy() { hide(); el.remove(); data = null; },
    get hoverIndex() { return hover; },
  };
}
