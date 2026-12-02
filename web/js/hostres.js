// Host resources behind the status bar's one machine reading (D71; docs/api.md
// v1.26 item 6): CPU, load, memory, disk, the RSS of loomd/ptyd/VS Code and
// the code index counters of every connected dev machine. A plain browser
// reads the page's own loomd through /api/host/resources. Inside the Mac
// shell the page only reaches its own host, so the shell aggregates the other
// open tunnels and pushes the rows (loom:native type "hostResources") in the
// user's saved host order. The same push carries one read-only `local` sample
// of the Mac itself; a plain browser has no `local` key and therefore never
// pretends to know the Mac's numbers. The bar text is hostmon-model.js
// barReading; the details live in the 「监控」 popover (monitor.js).
//
// Update policy: one request when the page starts and then every 30 s
// *only while the page is visible*. A visibilitychange to hidden pauses the
// timer; coming back refreshes immediately. This is the "visible-only" option
// in v1.26. No background polling happens here, and a hidden page never asks
// the Mac shell to read any host (including the local one).

export const REFRESH_MS = 30000;

// createHostres is the timer/visibility state machine, with its clock and
// loader injected so node tests can drive it without a DOM.
export function createHostres({
  load,
  isVisible = () => true,
  onUpdate,
  setTimer = (fn, ms) => setTimeout(fn, ms),
  clearTimer = (t) => clearTimeout(t),
  every = REFRESH_MS,
} = {}) {
  let latest = null;
  let inflight = null;
  let timer = null;
  let stopped = true;

  function cancel() {
    if (timer !== null) { clearTimer(timer); timer = null; }
  }
  function schedule() {
    if (stopped || !isVisible() || timer !== null) return;
    timer = setTimer(() => {
      timer = null;
      refresh();
      schedule();
    }, every);
  }
  function apply(s) {
    if (!s) return;
    latest = s;
    onUpdate?.(s);
  }
  function refresh() {
    if (stopped || !isVisible()) return Promise.resolve(latest);
    if (inflight) return inflight; // one request at a time, no pile-up
    inflight = Promise.resolve()
      .then(load)
      .then((s) => { apply(s); return latest; })
      .catch(() => latest) // a failed read keeps the last numbers
      .finally(() => { inflight = null; });
    return inflight;
  }
  function pause() { cancel(); }
  function resume() {
    if (stopped || !isVisible()) return;
    refresh();
    schedule();
  }
  function start() {
    if (!stopped) return;
    stopped = false;
    resume();
  }
  function stop() { stopped = true; cancel(); }

  return {
    start, stop, pause, resume, refresh, apply,
    get latest() { return latest; },
    get pending() { return inflight !== null; },
    get scheduled() { return timer !== null; },
  };
}

// The page singleton, created by main.js with the authenticated API client
// (or the native request path) and the event callback. statusbar.js and
// monitor.js read the latest snapshot from here.
let singleton = null;

export function initHostres({ load, onUpdate, start = true } = {}) {
  if (singleton) return singleton;
  if (typeof load !== 'function') throw new TypeError('initHostres 需要 load 函数');
  const doc = typeof document === 'undefined' ? null : document;
  singleton = createHostres({
    load,
    onUpdate,
    isVisible: () => !doc || doc.visibilityState !== 'hidden',
  });
  doc?.addEventListener('visibilitychange', () => {
    if (doc.visibilityState === 'hidden') singleton.pause();
    else singleton.resume();
  });
  if (start) singleton.start();
  return singleton;
}

// applyHostResources feeds the Mac shell's push (loom:native
// type "hostResources") into the same controller, so the 30 s timer keeps
// driving the native request and a late push still updates the bar.
export function applyHostResources(payload) {
  if (!singleton || !payload) return;
  const hosts = Array.isArray(payload) ? payload : payload.hosts;
  const hasLocal = !Array.isArray(payload) && Object.prototype.hasOwnProperty.call(payload, 'local');
  if (Array.isArray(hosts)) {
    const next = { hosts };
    if (hasLocal) next.local = payload.local;
    singleton.apply(next);
  } else if (hasLocal) {
    singleton.apply({ hosts: [], local: payload.local });
  }
}

export const hostResources = () => singleton?.latest || null;

// FT25-02: a local-project window inside the Mac shell shows the shell's Mac
// sample, which carries no levels; its levels are this page's own loomd's,
// read from /api/host/resources with the same visible-only cadence.
let own = null;
export const ownLevels = () => own;
export function setOwnLevels(levels) { own = levels || null; }
