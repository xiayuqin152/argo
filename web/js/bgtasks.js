// Background tasks of the current workspace for the sidebar's 「后台任务」
// group (UT-01): GET /api/tasks?ws= (read-only) while the page is visible,
// every 10 s and on a workspace switch. Opening a task shows its transcript
// in the read-only pane team.js registers; nothing here starts or stops a
// task.
import { apiFor } from './api.js';
import { app } from './state.js';
import { bus, store } from './util.js';
import { addPane, revealPane, allPanes } from './terminals.js';
import { toast, toastError } from './ui.js';

const REFRESH_MS = 10000;
// Workspaces whose group the user opened; the default is collapsed (U157).
const EXPANDED_KEY = 'loom.sidebar.tasks.expanded';
const expanded = new Set(store.get(EXPANDED_KEY, []));

// One in-memory representation, scoped to the bound host and the complete
// tasks query (currently only ws). Switching scope discards its validator too.
let current = null;
let seq = 0;
const matches = (wsId) => current?.host === app.hostId && current?.ws === wsId;

export const bgTasks = (wsId) => (matches(wsId) ? current.data.tasks : []);
// FT89-01: the machine-wide task limits that came with the list.
export const bgCapacity = () => matches(app.wsId) ? current.data.capacity || null : null;
export const bgTasksMore = (wsId) => (matches(wsId) ? Number(current.data.more) || 0 : 0);
export const bgTasksOpen = (wsId) => expanded.has(wsId);
export function toggleBgTasks(wsId) {
  if (expanded.has(wsId)) expanded.delete(wsId); else expanded.add(wsId);
  store.set(EXPANDED_KEY, [...expanded]);
  bus.emit('bgtasks');
}

async function refresh() {
  const ws = app.wsId;
  if (!ws || document.hidden) return;
  const host = app.hostId;
  const cached = matches(ws) ? current : null;
  const my = ++seq;
  try {
    const r = await apiFor(host).tasks(ws, { etag: cached?.etag || '' });
    if (my !== seq || app.hostId !== host || app.wsId !== ws) return;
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
    current = { host, ws, data, etag: r.etag };
    if (!short && cached && Number(cached.data.more || 0) === Number(data.more || 0) && JSON.stringify(cached.data.tasks) === JSON.stringify(data.tasks) && JSON.stringify(cached.data.capacity || null) === JSON.stringify(cap)) return;
    bus.emit('bgtasks');
  } catch (e) {
    if (my === seq && app.hostId === host && app.wsId === ws) toastError('读取后台任务失败：', e);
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
  bus.on('workspace', () => { ++seq; current = null; refresh(); });
  bus.on('host', () => { ++seq; current = null; });
  document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
  setInterval(refresh, REFRESH_MS);
  refresh();
}
