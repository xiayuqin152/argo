// User-owned workspace board state. These pure helpers never infer a manual
// transition from Agent or MR state: those facts only produce a hint.
import { queryTerms, matchesTerms, stateBucket } from './overview-model.js';

export const WORKSPACE_STATUSES = Object.freeze([
  { key: '', label: '无状态' },
  { key: 'todo', label: '待办' },
  { key: 'in-progress', label: '进行中' },
  { key: 'in-review', label: '待审' },
  { key: 'completed', label: '已完成' },
]);
const STATUS_KEYS = new Set(WORKSPACE_STATUSES.map((x) => x.key));
export const normalizeWorkspaceStatus = (value) => STATUS_KEYS.has(value) ? value : '';
export const workspaceStatusLabel = (value) => WORKSPACE_STATUSES.find((x) => x.key === normalizeWorkspaceStatus(value)).label;
export const isWorkspaceStatus = (value) => STATUS_KEYS.has(value);

// Radio rows shared by the sidebar, overview cards and details popover.
export function workspaceStatusMenuItems({ own = '', onPick } = {}) {
  const current = normalizeWorkspaceStatus(own);
  return [
    { header: '人工状态（不会随 Agent / MR 自动改变）' },
    ...WORKSPACE_STATUSES.map(({ key, label }) => ({
      label, checked: current === key,
      onClick: () => { if (current !== key) onPick(key); },
    })),
  ];
}

export function sanitizeWorkspaceBoardFilters(raw) {
  const take = (v) => Array.isArray(v) ? v : [];
  return {
    projects: [...new Set(take(raw?.projects).filter((x) => typeof x === 'string'))],
    statuses: [...new Set(take(raw?.statuses).filter((x) => isWorkspaceStatus(x)))],
  };
}
export const hasWorkspaceBoardFilters = (f) => !!(f?.projects?.length || f?.statuses?.length);

// Single-pass filtering and faceted counts for the workspace board. Accepts
// optional `hostOf` + `hosts` (normalized host filter values) so multi-host
// boards compute `shown` and `counts.{projects,statuses,hosts}` in one pass.
export function filterAndCountWorkspaces(list, options = {}) {
  const f = sanitizeWorkspaceBoardFilters(options);
  const pSet = f.projects.length ? new Set(f.projects) : null;
  const sSet = f.statuses.length ? new Set(f.statuses) : null;
  const hostOf = typeof options.hostOf === 'function' ? options.hostOf : null;
  const rawHosts = options.hosts ? [...options.hosts].filter((x) => typeof x === 'string' && x).map(normHost) : [];
  const hSet = rawHosts.length ? new Set(rawHosts) : null;
  const terms = queryTerms(options.query);
  const projectName = options.projectName || ((id) => id);
  const shown = [];
  const counts = { projects: {}, statuses: {}, hosts: {} };
  for (const ws of list || []) {
    if (terms.length) {
      const fields = [ws.name, projectName(ws.projectId), ...(ws.roots || []).map((r) => `${r.name || ''}\n${r.path || ''}`)];
      if (!matchesTerms(fields, terms)) continue;
    }
    const project = ws.projectId || '';
    const status = normalizeWorkspaceStatus(ws.status);
    const host = hostOf ? normHost(hostOf(ws)) : '';
    const pOk = !pSet || pSet.has(project);
    const sOk = !sSet || sSet.has(status);
    const hOk = !hSet || hSet.has(host);
    if (pOk && sOk && hOk) shown.push(ws);
    if (hOk && sOk) counts.projects[project] = (counts.projects[project] || 0) + 1;
    if (hOk && pOk) counts.statuses[status] = (counts.statuses[status] || 0) + 1;
    if (host && pOk && sOk) counts.hosts[host] = (counts.hosts[host] || 0) + 1;
  }
  return { shown, counts };
}

// Filtering never treats an unset status as an Agent state. An explicitly
// selected '' matches only workspaces whose manual status is unset.
export function filterWorkspaces(list, options = {}) {
  return filterAndCountWorkspaces(list, options).shown;
}

// Facet counts answer what clicking a chip would show with every other current
// condition kept. Empty lanes remain renderable as drag targets.
export function workspaceBoardCounts(list, options = {}) {
  const { projects, statuses } = filterAndCountWorkspaces(list, options).counts;
  return { projects, statuses };
}

// A lane's ＋ creates a workspace with that lane's manual status already set
// (the new-workspace dialog the sidebar uses). The board has no project of its
// own: with exactly one project chip selected the new workspace goes there,
// otherwise to the open workspace's project, as the sidebar's ＋ does.
export const laneAddProject = (filters, fallback) => (filters?.projects?.length === 1 ? filters.projects[0] : fallback);
export const laneAddTitle = (label) => `在「${label}」新建工作区`;
export const newWorkspaceStatusHint = (status) => (normalizeWorkspaceStatus(status) ? `创建后人工状态：${workspaceStatusLabel(status)}` : '');

export function groupWorkspaceLanes(list = []) {
  const lanes = new Map(WORKSPACE_STATUSES.map((s) => [s.key, { ...s, workspaces: [] }]));
  for (const ws of list || []) lanes.get(normalizeWorkspaceStatus(ws.status)).workspaces.push(ws);
  return [...lanes.values()];
}

// A hint is display-only evidence for the user's next action. Completed manual
// lanes need no hint; mixed/unknown Agent states produce no completion claim.
export function workspaceCompletionHint(ws, agents = [], mrInfos = []) {
  if (normalizeWorkspaceStatus(ws?.status) === 'completed') return '';
  if ((mrInfos || []).some((info) => info?.at && !info.error && info.mr?.status === 'merged')) return 'MR 已合并，可标为已完成';
  const mine = (agents || []).filter((a) => a?.ws === ws?.id && !a.unmanaged);
  if (mine.length && mine.every((a) => stateBucket(a) === 'done')) return 'Agent 已完成，可标为已完成';
  return '';
}

// HTML5 drag data is namespaced so an ordinary file/text drag is never treated
// as a workspace status change. IDs are bounded before any state lookup. A
// workspace belongs to a host: the host rides in a second namespaced entry, so
// the same workspace id on two hosts is two draggable cards and the drop writes
// to the card's own host.
export const WORKSPACE_STATUS_DRAG_TYPE = 'application/x-argo-workspace-id';
export const WORKSPACE_STATUS_DRAG_HOST_TYPE = 'application/x-argo-workspace-host';
const HOST_ID = /^[A-Za-z0-9_-]{1,64}$/;
const normHost = (id) => String(id || '').toLowerCase();
export function writeWorkspaceDrag(dataTransfer, id, hostID = '') {
  if (typeof id !== 'string' || !id || id.length > 256) return false;
  if (hostID !== '' && (typeof hostID !== 'string' || !HOST_ID.test(hostID))) return false;
  dataTransfer.effectAllowed = 'move';
  dataTransfer.setData(WORKSPACE_STATUS_DRAG_TYPE, id);
  dataTransfer.setData('text/plain', id);
  if (hostID) dataTransfer.setData(WORKSPACE_STATUS_DRAG_HOST_TYPE, hostID);
  return true;
}
export function hasWorkspaceDrag(dataTransfer) {
  return Array.from(dataTransfer?.types || []).includes(WORKSPACE_STATUS_DRAG_TYPE);
}
export function readWorkspaceDrag(dataTransfer) {
  if (!hasWorkspaceDrag(dataTransfer)) return null;
  const id = dataTransfer.getData(WORKSPACE_STATUS_DRAG_TYPE);
  return typeof id === 'string' && id && id.length <= 256 ? id : null;
}
// '' when the source card did not name a host (an older payload or the current
// host's single-host board).
export function readWorkspaceDragHost(dataTransfer) {
  if (!hasWorkspaceDrag(dataTransfer)) return '';
  const hostID = dataTransfer.getData(WORKSPACE_STATUS_DRAG_HOST_TYPE);
  return typeof hostID === 'string' && HOST_ID.test(hostID) ? hostID : '';
}

// The drop target is a manual lane, not an Agent state bucket. Missing cards,
// unknown lanes, same-lane drops and a host mismatch are no-ops; everything
// else returns the exact write the UI may issue after the user's drop.
export function workspaceDropPlan(workspaces, id, targetStatus, hostID = '') {
  if (!isWorkspaceStatus(targetStatus) || typeof id !== 'string') return null;
  const host = normHost(hostID);
  const ws = (workspaces || []).find((w) => w.id === id && (!host || normHost(w.hostID) === host));
  if (!ws) return null;
  const from = normalizeWorkspaceStatus(ws.status);
  return from === targetStatus ? null : { id, from, status: targetStatus };
}
