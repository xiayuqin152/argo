// Freeze watchdog, page half (freeze_s). The Mac shell pings the page once a second with
// window.loomPing(); a page that does not answer within 3 s is recorded by the shell, and after
// 10 s the shell shows 「页面无响应 · 重新载入」. This module is what the shell talks to:
//
//  - window.loomPing() answers at once with a small JSON summary of the page (is the editor shown,
//    how many browser panes and terminals): what the shell writes into the incident, so a hang
//    report says what the window held. It must stay cheap and never read layout.
//  - loom:native {type:"hangReports"}: the incidents the shell kept (the page recovered, or the
//    window was rebuilt, or the app was restarted). Each becomes a report stored by loomd at
//    <state dir>/diag/perf-<time>.json (POST /api/diag/perf, "kind":"page-hang"); the page
//    answers {type:"hangReportsAck", ids} so the shell forgets them.
//  - the page also watches itself: a 250 ms timer that is late for most of 30 s in a row means the
//    main thread is saturated (a loop, a runaway redraw). That stores a "page-busy" report with the
//    ten perf.js counters that grew fastest in the window, which names the code that kept it awake.
import { apiFor } from './api.js';
import { pageHostID } from './host-client.js';
import { app } from './state.js';
import { post, inNativeShell } from './bridge.js';
import { toast } from './ui.js';
import { snapshot } from './perf.js';
import { allPanes } from './terminals.js';
import { frameCount } from './vscode.js';
import { paneCount } from './browser.js';
import { BusyMeter, BUSY_TICK_MS, buildBusyReport, buildHangReport } from './freezewatch-model.js';

const RING_EVERY_MS = 5000;
const RING_KEEP = 9; // 40 s of 5 s counter snapshots, enough to cover the 30 s window

// Both reports describe this page, and the shell that records a hang is the one
// paired with the daemon that serves it: send them to the page host, not to
// whichever host the page happens to be showing (one window shows every host).
const diag = () => apiFor(pageHostID());

let meter = new BusyMeter();
let tickMs = BUSY_TICK_MS;
let ring = [];            // [{t, snap}] oldest first
let reporting = false;
const uploading = new Set();

export function pageState() {
  const frames = frameCount();
  return {
    ws: app.wsId || null,
    ctx: app.ui?.ctx || null,
    visible: document.visibilityState,
    uptimeMs: Math.round(performance.now()),
    editor: { shown: !app.ui?.codeHidden && frames > 0, frames },
    browserPanes: paneCount(),
    terminals: allPanes().filter((p) => p.kind === 'terminal').length,
    busyPct: meter.lastRatio == null ? null : Math.round(meter.lastRatio * 100),
  };
}
window.loomPing = () => JSON.stringify(pageState());

async function environment() {
  let layout = null, panes = null;
  try {
    const { panesNow, layoutNow } = await import('./perfdiag.js');
    layout = layoutNow();
    panes = panesNow();
  } catch { /* stale asset 404 after daemon upgrade or transient load error; still send busy report */ }
  return {
    userAgent: navigator.userAgent, native: inNativeShell(), visibility: document.visibilityState, focused: document.hasFocus(),
    layout, panes, dom: { nodes: document.getElementsByTagName('*').length, canvases: document.getElementsByTagName('canvas').length },
    heap: performance.memory ? { used: performance.memory.usedJSHeapSize, total: performance.memory.totalJSHeapSize } : null,
  };
}

async function reportBusy(hit, t) {
  if (reporting) return;
  reporting = true;
  try {
    const old = ring[0];
    const report = buildBusyReport({
      now: Date.now(), busy: hit, seconds: old ? (t - old.t) / 1000 : hit.windowMs / 1000,
      counters: { before: old?.snap || {}, after: snapshot() }, state: pageState(), extra: await environment(),
    });
    const res = await diag().perfDiag(report);
    toast(`页面主线程持续忙碌，已自动保存性能诊断：${res.path}`, '', 12000);
  } catch { /* an older loomd has no /api/diag/perf; the shell's hang record still exists */ } finally { reporting = false; }
}

function start() {
  let prev = performance.now();
  const loop = () => setTimeout(() => {
    const t = performance.now();
    const late = Math.max(0, t - prev - tickMs);
    prev = t;
    if (!ring.length || t - ring.at(-1).t >= RING_EVERY_MS) { ring.push({ t, snap: snapshot() }); if (ring.length > RING_KEEP) ring.shift(); }
    const hit = meter.tick(t, late, document.visibilityState === 'visible');
    if (hit) void reportBusy(hit, t);
    loop();
  }, tickMs);
  loop();
}
start();

// ---- incidents the shell kept
async function uploadHangReports(reports) {
  const done = [];
  for (const r of reports.slice(0, 20)) {
    if (!r || typeof r.id !== 'string' || uploading.has(r.id)) continue;
    uploading.add(r.id);
    try {
      await diag().perfDiag(buildHangReport(r, { counters: snapshot(), uptimeMs: performance.now(), state: pageState(), extra: { reportedAt: new Date().toISOString() } }));
      done.push(r.id);
    } catch (e) {
      // A report loomd refuses for what it is (400/413) would be redelivered for ever; one it could
      // not take for now (no such route on an older loomd, network) stays with the shell.
      if (e?.status === 400 || e?.status === 413) done.push(r.id);
    } finally { uploading.delete(r.id); }
  }
  if (done.length) post({ type: 'hangReportsAck', ids: done });
}
window.addEventListener('loom:native', (e) => {
  const m = e.detail;
  if (m?.type === 'hangReports' && Array.isArray(m.reports)) void uploadHangReports(m.reports);
});

// Tests shorten the window and the cadence; nothing else changes either.
export function configure({ windowMs, ratio, cooldownMs, tick } = {}) {
  meter = new BusyMeter({ ...(windowMs && { windowMs }), ...(ratio && { ratio }), ...(cooldownMs !== undefined && { cooldownMs }) });
  if (tick) tickMs = tick;
}
export const _meter = () => meter;
