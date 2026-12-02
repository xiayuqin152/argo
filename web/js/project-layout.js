// Workspace pins: menu actions for the display-only model.
import { app, hostFocused } from './state.js';
import { activeHostID } from './host-client.js';
import { apiFor } from './api.js';
import { bus } from './util.js';
import { toastError } from './ui.js';
import { moveID } from './project-layout-model.js';

// Every mutation applies the server's post-write snapshot, not a local guess.
// A response for a host the page has since left never changes this page.
async function mutate(run, prefix) {
  const hostID = activeHostID();
  try {
    const layout = await run(apiFor(hostID));
    if (!hostFocused(hostID)) return false;
    app.projectLayout = layout;
    bus.emit('workspace-layout');
    return true;
  } catch (e) { toastError(prefix, e); return false; }
}

function moveWorkspacePin(ws, delta) {
  const ids = app.projectLayout.pinnedWorkspaces || [], from = ids.indexOf(ws.id);
  const next = moveID(ids, ws.id, delta), to = next.indexOf(ws.id);
  if (from < 0 || from === to) return;
  const beforeId = next[to + 1] || '';
  void mutate((api) => api.setWorkspacePinned(ws.id, true, beforeId), '调整固定顺序失败：');
}

export function workspacePinItems(ws) {
  const ids = app.projectLayout.pinnedWorkspaces || [], pinned = ids.includes(ws.id), index = ids.indexOf(ws.id);
  return [
    { label: pinned ? '取消固定' : '固定到顶部', icon: 'pin', onClick: () => mutate((api) => api.setWorkspacePinned(ws.id, !pinned), pinned ? '取消固定失败：' : '固定工作区失败：') },
    pinned ? { label: '固定区上移', icon: 'chevron', disabled: index <= 0, onClick: () => moveWorkspacePin(ws, -1) } : null,
    pinned ? { label: '固定区下移', icon: 'chevron', disabled: index < 0 || index === ids.length - 1, onClick: () => moveWorkspacePin(ws, 1) } : null,
  ].filter(Boolean);
}

function moveProjectPin(project, delta) {
  const ids = app.projectLayout.pinnedProjects || [], from = ids.indexOf(project.id);
  const next = moveID(ids, project.id, delta), to = next.indexOf(project.id);
  if (from < 0 || from === to) return;
  const beforeId = next[to + 1] || '';
  void mutate((api) => api.setProjectPinned(project.id, true, beforeId), '调整置顶顺序失败：');
}

export function toggleProjectPin(project) {
  const pinned = (app.projectLayout.pinnedProjects || []).includes(project.id);
  return mutate((api) => api.setProjectPinned(project.id, !pinned), pinned ? '取消置顶项目失败：' : '置顶项目失败：');
}

export function projectPinItems(project) {
  const ids = app.projectLayout.pinnedProjects || [], pinned = ids.includes(project.id), index = ids.indexOf(project.id);
  return [
    { label: pinned ? '取消置顶项目' : '置顶项目', icon: 'pin', onClick: () => toggleProjectPin(project) },
    pinned ? { label: '置顶顺序上移', icon: 'chevron', disabled: index <= 0, onClick: () => moveProjectPin(project, -1) } : null,
    pinned ? { label: '置顶顺序下移', icon: 'chevron', disabled: index < 0 || index === ids.length - 1, onClick: () => moveProjectPin(project, 1) } : null,
  ].filter(Boolean);
}
