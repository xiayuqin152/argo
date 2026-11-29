// Machine monitor data (U164): one subscription per open monitor and host.
//
//   const off = subscribeHostMetrics(source, (state) => …);   off();
//
// state = { metrics, history, error, loading }: `metrics` is the newest
// GET /api/host/metrics answer (current reading, host, cores, unsupported
// fields), `history` the merged minute points, oldest first, never more than
// the server's `keep` (so a monitor left open for a day holds the same 90
// points as one opened a minute ago).
//
// Transport today: one GET with the whole history, then a GET every
// refreshSec (5 s) with ?since=<newest point> while the subscription lives and
// the page is visible. No socket is opened for it. When the window socket
// (/api/events, fix/perf-mux) is on this line, a "hostmetrics" src replaces
// the poll behind the same subscribe/unsubscribe call; callers do not change.
// Unsubscribing stops every timer at once: a closed monitor costs nothing.
//
// Sources: { kind: 'api' } is this page's own loomd; { kind: 'native', host }
// is another dev machine, read by the Mac shell through that host's tunnel
// (bridge message hostMetrics → loom:native hostMetrics).
import { apiFor } from './api.js';
import { pageHostID } from './host-client.js';
import { post, shellHas, SHELL_CAP, shellUpgradeToast } from './bridge.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';

export const REFRESH_MS = 5000;
const NATIVE_TIMEOUT_MS = 10_000;

// mergeHistory appends points newer than the newest one held and keeps the
// last `keep`. Points are identified by their time.
export function mergeHistory(held, incoming, keep) {
  const last = held.length ? Date.parse(held[held.length - 1].at) : -Infinity;
  const fresh = (incoming || []).filter((p) => Date.parse(p.at) > last);
  const all = fresh.length ? held.concat(fresh) : held;
  return keep > 0 && all.length > keep ? all.slice(all.length - keep) : all;
}

// createFeed is the poll state machine with its clock, visibility and loader
// injected, so node tests drive it without a DOM. `reduce(state, answer)`
// folds one answer into the state; `ask(state)` is the argument of the next
// load. An answer that lands after stop is dropped.
export function createFeed({
  load, reduce, ask = () => undefined, onData, isVisible = () => true,
  setTimer = (fn, ms) => setTimeout(fn, ms), clearTimer = (t) => clearTimeout(t),
  every = REFRESH_MS, empty = '没有读到数据', initial = {},
  // pace(data): ms to the next poll; by default the server's refreshSec.
  pace = (data) => (data?.refreshSec ? data.refreshSec * 1000 : every),
} = {}) {
  let state = { ...initial, data: null, error: '', loading: true };
  function emit() { onData?.(state); }
  const poller = createVisiblePoller({
    isVisible, setTimer, clearTimer,
    load: () => load(ask(state)),
    onData: (m) => {
      if (!m || typeof m !== 'object') throw new Error(empty);
      state = { ...reduce(state, m), data: m, error: '', loading: false };
      emit();
      return pace(state.data);
    },
    onError: (e) => {
      // The last numbers stay on screen; the error says they are not fresh.
      state = { ...state, error: e?.message || String(e), loading: false };
      emit();
      return pace(state.data);
    },
  });
  return {
    start() { if (poller.live) return; emit(); return poller.start(); },
    stop: poller.stop,
    pause: poller.pause,
    resume: poller.resume,
    get state() { return state; },
    get scheduled() { return poller.scheduled; },
    get live() { return poller.live; },
  };
}

// The machine tab's feed: history merged by time, bounded by the server's
// keep; each poll asks for points newer than the last one held.
export function createMetricsFeed(opts) {
  return createFeed({
    ...opts,
    empty: '没有读到机器数据',
    initial: { metrics: null, history: [] },
    ask: (st) => (st.history?.length ? Date.parse(st.history[st.history.length - 1].at) : undefined),
    reduce: (st, m) => ({ metrics: m, history: mergeHistory(st.history, m.history, m.keep) }),
  });
}

// FT25-01: 6 / 24 hours. One GET of the whole window in the range's step
// (5-minute buckets) each minute; each answer replaces the history.
export const RANGE_REFRESH_MS = 60_000;
export function createRangeFeed({ range, now = () => Date.now(), ...opts }) {
  return createFeed({
    ...opts,
    empty: '没有读到机器数据',
    initial: { metrics: null, history: [] },
    pace: () => RANGE_REFRESH_MS,
    ask: () => ({ since: now() - range.hours * 3600_000, step: range.stepSec }),
    reduce: (st, m) => ({ metrics: m, history: m.history || [] }),
  });
}

// Native requests: one pending promise per host and kind; the shell answers
// with loom:native {type:'hostMetrics', host, what, metrics|null, error}.
const pendingNative = new Map();
let nativeListening = false;
function listenNative() {
  if (nativeListening || typeof window === 'undefined') return;
  nativeListening = true;
  window.addEventListener('loom:native', (e) => {
    const m = e.detail;
    if (m?.type !== 'hostMetrics') return;
    const p = pendingNative.get(m.requestID);
    if (!p || p.host !== m.host || p.what !== (m.what || 'metrics')) return;
    pendingNative.delete(m.requestID);
    clearTimeout(p.timer);
    if (m.metrics && typeof m.metrics === 'object') p.resolve(m.metrics);
    else p.reject(new Error(m.error || '这台主机没有返回数据'));
  });
}

function nativeLoad(host, what, since, step) {
  if (!shellHas(SHELL_CAP.hostMetricsRequest)) return Promise.reject(new Error(shellUpgradeToast('读取其他主机的资源')));
  listenNative();
  const requestID = crypto.randomUUID();
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      pendingNative.delete(requestID);
      reject(new Error('读取这台主机的数据超时'));
    }, NATIVE_TIMEOUT_MS);
    pendingNative.set(requestID, { host, what, resolve, reject, timer });
    if (!post({ type: 'hostMetrics', requestID, host, what, since: since || 0, ...(step ? { step } : {}) })) {
      clearTimeout(timer);
      pendingNative.delete(requestID);
      reject(new Error('Mac 壳不可用'));
    }
  });
}

function subscribe(feed) {
  const unbind = bindPageVisibility(feed);
  feed.start();
  return unbind;
}
const visible = () => typeof document === 'undefined' || document.visibilityState !== 'hidden';

export function subscribeHostMetrics(source, onData, range = null) {
  const hostApi = source?.kind === 'native' ? null : apiFor(source?.host || pageHostID());
  const read = source?.kind === 'native' ? (since, step) => nativeLoad(source.host, 'metrics', since, step) : (since, step) => hostApi.hostMetrics(since, step);
  if (range && range.hours > 1) {
    return subscribe(createRangeFeed({ range, load: (q) => read(q.since, q.step), onData, isVisible: visible }));
  }
  return subscribe(createMetricsFeed({ load: (since) => read(since), onData, isVisible: visible }));
}

// The resources tab (U166): GET /api/host/processes every 5 s while open;
// `reduce`/`initial` keep each row's short CPU history for its sparkline.
export function subscribeHostProcesses(source, { reduce, initial }, onData) {
  const hostApi = source?.kind === 'native' ? null : apiFor(source?.host || pageHostID());
  const load = source?.kind === 'native' ? () => nativeLoad(source.host, 'processes') : () => hostApi.hostProcesses();
  return subscribe(createFeed({ load, reduce, initial, onData, isVisible: visible, empty: '没有读到进程数据' }));
}
