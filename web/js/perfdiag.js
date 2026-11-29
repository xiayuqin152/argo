// 性能诊断 (command palette): sample this page for 20 s while the user keeps
// working, then have loomd store the result as
// <state dir>/diag/perf-<time>.json (docs/api.md, POST /api/diag/perf), then
// show the result: the report's findings and key numbers, 「复制报告」 and
// 「保存到本地」 (FT155-01; the path alone is on the dev machine for a remote
// project). What is measured: how late a 20 ms timer fires and how long
// animation frames take (main-thread jank), long tasks where the engine has
// them, how many times each surface redrew and how many events/bridge messages
// passed (perf.js), what every terminal received and wrote, the DOM size, the
// page's own size next to the Mac shell's window/web view size and each browser
// tab's page scale (the shell answers a ping every 2 s, which also times its
// main thread), and the local
import { apiFor, api } from './api.js';
import { pageHostID } from './host-client.js';
// resource sample the shell last pushed.
// resource sample the shell last pushed, and every click split into input
// delay / processing / presentation (clicktiming.js, N6).
import { app } from './state.js';
import { post, inNativeShell } from './bridge.js';
import { h } from './util.js';
import { toast, toastError, modal } from './ui.js';
import { copyText } from './clipboard.js';
import { snapshot, termSnapshot } from './perf.js';
import { allPanes, termPool, downloadText } from './terminals.js';
import { hostResources } from './hostres.js';
import * as clickTiming from './clicktiming.js';
import { SAMPLE_MS, TIMER_MS, NATIVE_PING_MS, buildReport, resultOf, terminalBufferSnapshot } from './perfdiag-model.js';
import { editorTiming } from './vscode.js';
import { pageIdentity } from './page-identity.js';

let running = null;

const size = (w, h) => ({ w: Math.round(w), h: Math.round(h) });
const rectOf = (el) => {
  if (!el) return null;
  const r = el.getBoundingClientRect();
  return { x: Math.round(r.x), y: Math.round(r.y), w: Math.round(r.width), h: Math.round(r.height) };
};

export function layoutNow() {
  const de = document.documentElement;
  return {
    inner: size(innerWidth, innerHeight),
    outer: size(outerWidth, outerHeight),
    client: size(de.clientWidth, de.clientHeight),
    visual: window.visualViewport ? size(visualViewport.width, visualViewport.height) : null,
    dpr: devicePixelRatio,
    screen: size(screen.width, screen.height),
    app: rectOf(document.getElementById('app')),
    body: rectOf(document.body),
  };
}

export function panesNow() {
  return allPanes().map((p) => ({
    key: p.key, kind: p.kind, id: p.id ?? null,
    visible: !!p.el?.offsetParent, opened: !!p.opened, webgl: !!p.webgl,
  }));
}

// The existing pool includes hidden terminals from other workspaces/hosts.
// No open/revive/touch: sampling must not change the pool or the instances.
export function terminalBuffersNow() {
  const target = app.settings.termScrollback;
  return Array.from(termPool.panes.values(), (p) => terminalBufferSnapshot({
    hostID: p.hostID, id: p.id, key: p.key, ws: p.ws,
    visible: !!p.el?.offsetParent, opened: p.opened, released: p.released, term: p.term,
  }, target));
}

// Runs one sample. `ms` is only shortened by tests.
async function sampleReport({ ms = SAMPLE_MS } = {}) {
  const startedAt = Date.now();
  const t0 = performance.now();
  const end = t0 + ms;
  const c0 = snapshot(), term0 = termSnapshot();
  const timers = [], frames = [], tasks = [], rtt = [];
  let timer = 0, raf = 0, pinger = 0, expected = t0 + TIMER_MS, lastFrame = 0, sent = 0, answered = 0;
  let nativeFrames = null;

  const tick = () => {
    const now = performance.now();
    timers.push(Math.max(0, now - expected));
    expected = now + TIMER_MS;
    if (now < end) timer = setTimeout(tick, TIMER_MS);
  };
  const frame = (now) => {
    if (lastFrame) frames.push(now - lastFrame);
    lastFrame = now;
    if (now < end) raf = requestAnimationFrame(frame);
  };

  let observer = null;
  try {
    observer = new PerformanceObserver((list) => { for (const e of list.getEntries()) tasks.push(e.duration); });
    observer.observe({ entryTypes: ['longtask'] });
  } catch { observer = null; } // WebKit has no long task entries

  const pings = new Map();
  const onNative = (e) => {
    const m = e.detail;
    if (m?.type !== 'perfSnapshot') return;
    const at = pings.get(m.id);
    if (at === undefined) return;
    pings.delete(m.id);
    answered++;
    rtt.push(performance.now() - at);
    nativeFrames = m;
  };
  if (inNativeShell()) {
    window.addEventListener('loom:native', onNative);
    const ping = () => {
      if (performance.now() > end - 1000) return; // its answer could not arrive inside the window
      const id = ++sent;
      pings.set(id, performance.now());
      post({ type: 'perfSnapshot', id });
    };
    ping();
    pinger = setInterval(ping, NATIVE_PING_MS);
  }

  const clicks = clickTiming.start();
  timer = setTimeout(tick, TIMER_MS);
  raf = requestAnimationFrame(frame);
  await new Promise((r) => setTimeout(r, ms));
  clearTimeout(timer); cancelAnimationFrame(raf); clearInterval(pinger);
  // A ping still unanswered here is a reply the shell has not given in time.
  window.removeEventListener('loom:native', onNative);
  observer?.disconnect();
  const clickReport = clicks.stop();
  const editor = editorTiming.stop();

  const mem = performance.memory;
  const report = buildReport({
    startedAt, ms: performance.now() - t0,
    page: {
      identity: pageIdentity(),
      userAgent: navigator.userAgent, native: inNativeShell(), visibility: document.visibilityState,
      focused: document.hasFocus(), cores: navigator.hardwareConcurrency || null, wsId: app.wsId || null,
    },
    layout: layoutNow(),
    timers, frames,
    longtasks: { supported: !!observer, n: tasks.length, totalMs: Math.round(tasks.reduce((a, b) => a + b, 0)), maxMs: Math.round(Math.max(0, ...tasks)) },
    nativeRtt: inNativeShell() ? { sent, answered, rtt } : null,
    native: nativeFrames && {
      window: nativeFrames.window, content: nativeFrames.content, webView: nativeFrames.webView,
      scale: nativeFrames.scale, screen: nativeFrames.screen, key: nativeFrames.key, occluded: nativeFrames.occluded,
      browserViews: nativeFrames.browserViews, diagnostics: nativeFrames.diagnostics,
    },
    counters: { before: c0, after: snapshot() },
    terminals: { before: term0, after: termSnapshot() },
    dom: { nodes: document.getElementsByTagName('*').length, canvases: document.getElementsByTagName('canvas').length },
    heap: mem ? { used: mem.usedJSHeapSize, total: mem.totalJSHeapSize } : null,
    local: hostResources()?.local ?? null,
    panes: panesNow(),
    terminalBuffers: terminalBuffersNow(),
    clicks: clickReport,
  });
  report.editor = editor;
  return report;
}

export async function sample(options) {
  editorTiming.start();
  try { return await sampleReport(options); }
  finally { editorTiming.stop(); }
}

// The result dialog. `text` is the file loomd stored (server part included);
// both buttons use it as it is, so a report pruned on the dev machine after
// the dialog opened is still the one copied or saved. The dialog stays open
// after either button.
function showResult(report, res) {
  const r = resultOf(report);
  const name = res.path.split('/').pop();
  const text = res.text || JSON.stringify(report, null, 2);
  const body = h('div.perf-result',
    h('ul', r.findings.map((f) => h('li', f))),
    h('dl', r.numbers.flatMap(([k, v]) => [h('dt', k), h('dd', v)])),
    h('p.hint', { 'data-perf-path': res.path, title: res.path }, `已保存在 Argo 主机上：${res.path}`));
  return modal({
    title: '性能诊断结果', body,
    buttons: [
      { label: '复制报告', onClick: () => { void copyText(text, '已复制性能诊断报告'); return false; } },
      { label: '保存到本地', onClick: () => { downloadText(name, text); return false; } },
      { label: '关闭', value: null, primary: true },
    ],
  });
}

// The command: one run at a time; progress is toasted, the result opens a dialog.
export function run({ ms = SAMPLE_MS } = {}) {
  if (running) { toast('性能诊断正在采样，请稍等', 'warn'); return running; }
  toast(`性能诊断：开始采样 ${Math.round(ms / 1000)} 秒，请照常使用（卡顿时最有价值）`);
  running = sample({ ms })
    .then(async (report) => ({ report, res: await apiFor(pageHostID()).perfDiag(report) }))
    .then(({ report, res }) => {
      void showResult(report, res);
      return res;
    })
    .catch((e) => {
      if (e?.status === 404) toast('性能诊断需要更新的 Argo（当前版本没有这个接口）', 'err');
      else toastError('性能诊断失败：', e);
      return null;
    })
    .finally(() => { editorTiming.stop(); running = null; });
  return running;
}
