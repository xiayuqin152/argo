// Shared user actions for the manual workspace status. Writes are serialized
// per host/workspace so two quick menu/select actions cannot repaint an older
// response after a newer one. Only these explicit handlers call the status API.
import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { toast, toastError } from './ui.js';
import { catalogOf, noteCatalog } from './hosts.js';
import { isWorkspaceStatus, normalizeWorkspaceStatus, workspaceStatusLabel, workspaceStatusMenuItems } from './workspace-status-model.js';

const writes = new Map();

export function workspaceStatusItems(ws, hostID = ws?.hostID || activeHostID()) {
  return workspaceStatusMenuItems({ own: ws?.status, onPick: (status) => setWorkspaceStatus(ws, status, hostID) });
}

export function workspaceStatusMark(ws) {
  const status = normalizeWorkspaceStatus(ws?.status);
  if (!status) return null;
  const label = workspaceStatusLabel(status);
  return h('span.ws-manual-status', { dataset: { status }, title: `人工状态：${label}（由用户显式设置）`, 'aria-label': `人工状态：${label}` },
    h('i', { 'aria-hidden': 'true' }), label);
}

export async function setWorkspaceStatus(ws, status, hostID = ws?.hostID || activeHostID()) {
  if (!ws?.id || !hostID || !isWorkspaceStatus(status)) return false;
  const key = hostID + '/' + ws.id;
  const previous = writes.get(key) || Promise.resolve();
  const task = previous.catch(() => {}).then(async () => {
    const list = activeHostID() === hostID ? app.workspaces : (catalogOf(hostID)?.workspaces || []);
    const current = list.find((x) => x.id === ws.id && (!x.hostID || x.hostID === hostID));
    if (normalizeWorkspaceStatus((current || ws).status) === status) return true;
    try {
      const saved = await apiFor(hostID).setWorkspaceStatus(ws.id, status);
      const updated = { ...ws, ...saved, hostID };
      if (activeHostID() === hostID) {
        const i = app.workspaces.findIndex((x) => x.id === ws.id);
        const next = { ...(i >= 0 ? app.workspaces[i] : ws), ...saved, hostID };
        if (i >= 0) app.workspaces[i] = next;
        bus.emit('workspace-updated', { ws: next });
        toast(`「${next.name || ws.name}」人工状态：${workspaceStatusLabel(next.status)}`);
      } else {
        // A card of 全部主机 writes to its own host; the focused page's lists
        // are untouched, and that host's catalog (the board's source) keeps
        // the new status so the card repaints without another read.
        const cat = catalogOf(hostID);
        if (cat) noteCatalog(hostID, cat.projects, cat.workspaces.map((x) => (x.id === ws.id ? { ...x, ...saved, hostID } : x)));
        toast(`「${updated.name || ws.name}」人工状态：${workspaceStatusLabel(updated.status)}`);
      }
      bus.emit('workspace-status', { hostID, wsId: ws.id, status: updated.status || '' });
      return true;
    } catch (e) {
      toastError('设置人工状态失败：', e);
      return false;
    }
  });
  writes.set(key, task);
  try { return await task; } finally { if (writes.get(key) === task) writes.delete(key); }
}
