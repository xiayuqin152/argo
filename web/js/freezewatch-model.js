// Pure parts of the freeze watchdog's page half (freezewatch.js, freeze_s): the busy-ratio meter,
// "which counters grew fastest" and the shape of the two reports loomd stores. No DOM, so node
// tests cover them.

export const BUSY_TICK_MS = 250;            // the lateness probe's cadence (4 wakeups a second while idle)
export const BUSY_WINDOW_MS = 30000;        // how long the main thread must stay blocked
export const BUSY_RATIO = 0.8;              // ... for this share of that time
export const BUSY_COOLDOWN_MS = 10 * 60000; // at most one automatic report per cooldown
export const SUSPEND_MS = 10000;            // a tick this late is sleep / suspension, not load
export const TOP_COUNTERS = 10;

const round = (x, d = 1) => Math.round(x * 10 ** d) / 10 ** d;

// How much of the last `windowMs` the page's main thread spent blocked, judged by how late a
// 250 ms timer fires: a tick due at t and run at t + late was blocked for `late`. Fires once the
// whole window has been observed without a break and its blocked share reaches `ratio`.
//
// A hidden page (timers are throttled on purpose) or a tick that is `suspendMs` late (sleep,
// a stopped debugger) restarts the observation: neither says anything about load. A hang that
// long is the shell watchdog's to record.
export class BusyMeter {
  constructor({ windowMs = BUSY_WINDOW_MS, ratio = BUSY_RATIO, cooldownMs = BUSY_COOLDOWN_MS, suspendMs = SUSPEND_MS } = {}) {
    Object.assign(this, { windowMs, ratio, cooldownMs, suspendMs });
    this.reset();
    this.firedAt = -Infinity;
  }

  reset() {
    this.ticks = [];        // {t, late} inside the window
    this.since = null;      // first tick of the current uninterrupted observation
    this.lastRatio = null;
  }

  // `t`: performance.now() at the tick; `late`: ms past its due time; `visible`: the page is shown.
  // Returns null, or {ratio, busyMs, windowMs} when the threshold is reached.
  tick(t, late, visible = true) {
    if (!visible || late >= this.suspendMs) { this.reset(); return null; }
    if (this.since === null) this.since = t;
    this.ticks.push({ t, late: Math.max(0, late) });
    const from = t - this.windowMs;
    while (this.ticks.length && this.ticks[0].t <= from) this.ticks.shift();
    if (t - this.since < this.windowMs) return null;
    const busyMs = Math.min(this.windowMs, this.ticks.reduce((a, x) => a + x.late, 0));
    this.lastRatio = busyMs / this.windowMs;
    if (this.lastRatio < this.ratio || t - this.firedAt < this.cooldownMs) return null;
    this.firedAt = t;
    return { ratio: round(this.lastRatio, 3), busyMs: Math.round(busyMs), windowMs: this.windowMs };
  }
}

// The `n` counters that grew most between two snapshots: [{name, delta, perSec}].
export function topGrowth(before = {}, after = {}, seconds = 1, n = TOP_COUNTERS) {
  const rows = [];
  for (const k of new Set([...Object.keys(before), ...Object.keys(after)])) {
    const delta = (after[k] || 0) - (before[k] || 0);
    if (delta > 0) rows.push({ name: k, delta, perSec: round(delta / Math.max(seconds, 0.001)) });
  }
  return rows.sort((a, b) => b.delta - a.delta || (a.name < b.name ? -1 : 1)).slice(0, n);
}

const pct = (x) => `${Math.round(x * 100)}%`;
const iso = (ms) => new Date(ms).toISOString();

// What the page said about itself (window.loomPing), as short words for the findings.
function describeState(s) {
  if (!s || typeof s !== 'object') return null;
  const bits = [];
  if (s.editor) bits.push(s.editor.shown ? `编辑器显示中（${s.editor.frames} 个窗口）` : s.editor.frames ? `编辑器已隐藏（${s.editor.frames} 个窗口还在）` : '没有编辑器');
  if (Number.isFinite(s.browserPanes)) bits.push(`浏览器面板 ${s.browserPanes} 个`);
  if (Number.isFinite(s.terminals)) bits.push(`终端窗格 ${s.terminals} 个`);
  return bits.length ? bits.join('，') : null;
}

// The report loomd stores when the page's main thread stayed busy: what was measured, then the
// counters that moved most in that window, which names the code that kept the page awake.
export function buildBusyReport({ now, busy, counters, seconds, state, extra = {} }) {
  const top = topGrowth(counters?.before, counters?.after, seconds);
  const findings = [`页面主线程在连续 ${Math.round(busy.windowMs / 1000)} s 里有 ${pct(busy.ratio)} 的时间被占住（定时器迟到累计 ${busy.busyMs} ms）`];
  if (top.length) findings.push(`同一窗口里增长最快的计数器：${top.slice(0, 3).map((x) => `${x.name} ${x.perSec}/s`).join('、')}`);
  const where = describeState(state);
  if (where) findings.push(`当时页面里：${where}`);
  return {
    schema: 1, kind: 'page-busy', startedAt: iso(now - busy.windowMs), durationMs: busy.windowMs,
    findings, busyPct: round(busy.ratio * 100), busyMs: busy.busyMs,
    topCounters: top, counters: { after: counters?.after || {} },
    page: state || null, ...extra,
  };
}

// The report for one incident the Mac shell recorded: the shell's own facts (when, how long, what
// its window looked like) plus, from the page that is reporting it, the counters' rates since that
// page loaded (a loop that has been running for minutes tops that list).
export function buildHangReport(incident, { counters, uptimeMs, state, extra = {} } = {}) {
  const top = topGrowth({}, counters, Math.max(1, (uptimeMs || 0) / 1000));
  const findings = [];
  if (incident.recovered) findings.push(`壳在 ${iso(incident.startedAtMs)} 起约 ${round((incident.durationMs || 0) / 1000)} s 没有收到页面的回复，之后页面恢复了`);
  else if (incident.endedAtMs) findings.push(`壳在 ${iso(incident.startedAtMs)} 起 ${round((incident.durationMs || 0) / 1000)} s 没有收到页面的回复，页面没有恢复就被换掉或窗口关闭`);
  else findings.push(`壳在 ${iso(incident.startedAtMs)} 起一直没有收到页面的回复，之后 Argo 退出或窗口被重建，页面没有恢复`);
  if (incident.reloadedByUser) findings.push('用户点了「重新载入」');
  const where = describeState(incident.pageState);
  if (where) findings.push(`页面最后一次回复时：${where}`);
  const w = incident.window;
  if (w) findings.push(`窗口 ${w.visible ? '可见' : '不可见'}${w.key ? '、是主窗口' : ''}，WKWebView ${w.webView?.w}×${w.webView?.h}，壳里有 ${w.nativeBrowserViews} 个原生浏览器视图`);
  return {
    schema: 1, kind: 'page-hang', findings,
    id: incident.id, startedAt: iso(incident.startedAtMs),
    lastAliveAt: incident.lastAliveAtMs ? iso(incident.lastAliveAtMs) : null,
    endedAt: incident.endedAtMs ? iso(incident.endedAtMs) : null,
    durationMs: incident.durationMs ?? null, recovered: !!incident.recovered, prompted: !!incident.prompted,
    reloadedByUser: !!incident.reloadedByUser, shellWindow: w || null, appVersion: incident.appVersion || null,
    pageStateAtHang: incident.pageState || null,
    // the page that is reporting (the same one if it recovered, a new one if the window was rebuilt)
    reportingPage: { uptimeMs: Math.round(uptimeMs || 0), state: state || null, hotCountersSinceLoad: top },
    ...extra,
  };
}
