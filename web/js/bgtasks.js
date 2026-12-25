// Cache the workspace task list for the sidebar, task history and status bar.
// Refresh while visible, or when the workspace changes. Open tasks read-only.
import { apiFor } from './api.js';
import { app } from './state.js';
import { bus } from './util.js';
import { addPane, revealPane, allPanes } from './terminals.js';
import { toast, toastError } from './ui.js';

const REFRESH_MS = 10000;

// One in-memory representation, scoped to the bound host and the complete
// tasks query (currently only ws). Switching scope discards its validator too.
let current = null;
let seq = 0;
const activeReads = new Set();
let activeScope = '';
let activeController = null;
let inflightRead = null;
const T0_DEFER_MS = 150;
function createAbort() {
  if (typeof AbortController === 'function') return new AbortController();
  const listeners = new Set();
  const signal = {
    aborted: false,
    addEventListener(type, fn) { if (type === 'abort') listeners.add(fn); },
    removeEventListener(type, fn) { if (type === 'abort') listeners.delete(fn); },
  };
  return { signal, abort() { if (signal.aborted) return; signal.aborted = true; for (const fn of [...listeners]) fn(); } };
}
const abortActiveRead = () => {
  for (const ctl of activeReads) ctl.abort?.();
  activeReads.clear();
  activeScope = '';
  activeController = null;
  inflightRead = null;
};
function readController(host, ws) {
  const scope = `${host}\u0000${ws}`;
  if (activeController && activeScope === scope && !activeController.signal?.aborted) return activeController;
  if (activeController) { activeController.abort?.(); activeReads.delete(activeController); }
  const ctl = createAbort();
  activeScope = scope;
  activeController = ctl;
  activeReads.add(ctl);
  return ctl;
}
const matches = (wsId) => current?.host === app.hostId && current?.ws === wsId;

const EMPTY_TASKS = Object.freeze([]);
export const bgTasks = (wsId) => (matches(wsId) ? current.data.tasks : EMPTY_TASKS);
export const hasRunTasks = (host, ws, run) => !!run && app.hostId === host && matches(ws) && current.runs.has(run);
// FT89-01: the machine-wide task limits that came with the list.
export const bgCapacity = () => matches(app.wsId) ? current.data.capacity || null : null;
export const bgTasksMore = (wsId) => (matches(wsId) ? Number(current.data.more) || 0 : 0);

function refresh() {
  const ws = app.wsId;
  if (!ws || document.hidden) return Promise.resolve();
  const host = app.hostId;
  const scope = `${host}\u0000${ws}`;
  if (inflightRead && inflightRead.scope === scope) return inflightRead.promise;
  const promise = runRefresh(ws, host);
  inflightRead = { scope, promise };
  const done = () => { if (inflightRead?.promise === promise) inflightRead = null; };
  promise.then(done, done);
  return promise;
}
async function runRefresh(ws, host) {
  const cached = matches(ws) ? current : null;
  const my = ++seq;
  const ctl = readController(host, ws);
  try {
    const t0 = app.terminalsLoadingPromise;
    if (t0 && typeof t0.then === 'function') {
      const timeout = typeof setTimeout === 'function' ? new Promise((resolve) => setTimeout(resolve, T0_DEFER_MS)) : Promise.resolve();
      const aborted = ctl ? new Promise((resolve) => {
        if (ctl.signal.aborted) resolve();
        else ctl.signal.addEventListener?.('abort', resolve, { once: true });
      }) : Promise.resolve();
      await Promise.race([t0.catch(() => {}), timeout, aborted]);
      if (ctl?.signal.aborted || my !== seq || app.hostId !== host || app.wsId !== ws) return;
    }
    const r = await apiFor(host).tasks(ws, { etag: cached?.etag || '', ...(ctl ? { signal: ctl.signal } : {}) });
    if (ctl?.signal.aborted || my !== seq || app.hostId !== host || app.wsId !== ws) return;
    if (r.notModified && !cached) throw new Error('后台任务返回 304，本页尚未读取对应列表；请重试');
    const data = r.notModified ? cached.data : r.data;
    if (!Array.isArray(data?.tasks)) throw new Error('后台任务列表响应格式异常');
    const cap = data.capacity || null;
    // A short 「保持满员」 CLI repaints every tick: its reminder waits on how
    // long the lead has been at its prompt, not on the list changing.
    const short = cap?.rows?.some((x) => x.keepFull && x.free > 0);
    if (r.notModified) {
      if (short) bus.emit('bgtasks');
      return;
    }
    current = { host, ws, data, etag: r.etag, runs: new Set(data.tasks.map(t => t.run)) };
    if (!short && cached && Number(cached.data.more || 0) === Number(data.more || 0) && JSON.stringify(cached.data.tasks) === JSON.stringify(data.tasks) && JSON.stringify(cached.data.capacity || null) === JSON.stringify(cap)) return;
    bus.emit('bgtasks');
  } catch (e) {
    if (!ctl?.signal.aborted && my === seq && app.hostId === host && app.wsId === ws) toastError('读取后台任务失败：', e);
  } finally {
    if (activeController === ctl && ctl.signal?.aborted) {
      activeReads.delete(ctl);
      activeController = null;
      activeScope = '';
    }
  }
}

// After a settings change, without waiting for the next tick.
export const refreshBgTasks = () => refresh();

// The transcript pane of a task, in the current context.
export function openBgTask(id) {
  const key = 'transcript:' + id;
  if (allPanes().some((p) => p.key === key)) { revealPane(key); return; }
  if (!addPane({ k: 'transcript', id }, { focus: false })) toast('先打开一个工作目录，再查看任务过程', 'warn');
}

export function initBgTasks() {
  bus.on('workspace', () => { abortActiveRead(); ++seq; current = null; refresh(); });
  bus.on('host', () => { abortActiveRead(); ++seq; current = null; });
  document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
  setInterval(refresh, REFRESH_MS);
  refresh();
}
