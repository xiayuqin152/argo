// 页面脚本错误 (FT27-02): every uncaught error and unhandled rejection of this
// page goes into a 50-entry ring (pageerrors-model.js: redacted message, the
// first 20 stack lines, build, view, time; a repeat within a minute only
// counts). Nothing is shown when it happens. 「页面脚本错误」 in the command
// palette shows the ring; inside the Mac shell each record is also handed to
// the shell ({type:'pageError', error}), which appends it to
// ~/Library/Logs/Argo/page-errors.jsonl for the Mac 体检. A folded repeat
// reaches the shell once, when its minute is over (or the page goes away).
// Outside the shell the ring lives in memory only.
//
// main.js imports this module first, so the listeners are in place before any
// other module's top-level code runs; it depends on nothing that touches the DOM.
import { post, inNativeShell } from './bridge.js';
import { ErrorRing, describe, plain, REPEAT_MS } from './pageerrors-model.js';

const ring = new ErrorRing();
const folded = new Map(); // record id -> timer that sends its final count
let context = () => ({});

// `fn` returns {build, view}; main.js sets it once health has answered.
export function setPageErrorContext(fn) { context = fn; }
export const pageErrors = () => ring.list().map(plain);

function where() {
  try {
    const c = context() || {};
    return { build: c.build ? String(c.build).slice(0, 80) : null, view: c.view ? String(c.view).slice(0, 80) : null };
  } catch {
    return { build: null, view: null };
  }
}

const send = (r) => post({ type: 'pageError', error: plain(r) });

// Exported for tests; the listeners below are the only callers.
export function record(kind, value, message, now = Date.now()) {
  try {
    const { record: r, isNew } = ring.add({ kind, ...describe(value, message), ...where() }, now);
    if (!inNativeShell()) return r;
    if (isNew) send(r);
    else if (!folded.has(r.id)) {
      folded.set(r.id, setTimeout(() => { folded.delete(r.id); send(r); }, Math.max(0, r.at + REPEAT_MS - now)));
    }
    return r;
  } catch {
    return null; // recording must never become an error of its own
  }
}

function flushFolded() {
  for (const [id, timer] of folded) {
    clearTimeout(timer);
    const r = ring.list().find((x) => x.id === id);
    if (r) send(r);
  }
  folded.clear();
}

// Bubble phase: resource load failures (img, script src) do not bubble to
// window, so only script errors (ErrorEvent) arrive here.
window.addEventListener('error', (e) => { if (e instanceof ErrorEvent) record('error', e.error, e.message); });
window.addEventListener('unhandledrejection', (e) => { record('rejection', e.reason, ''); });
window.addEventListener('pagehide', flushFolded);
