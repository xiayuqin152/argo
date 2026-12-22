// FT18-01 entry points: the pane head menu, the sidebar Agent row, the
// workspace menu and ⌘K. The level lives on the run (or the workspace) in
// loomd; the shell and the off-machine targets read it from there.
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID, sameHostID } from './host-client.js';
import { catalogOf } from './hosts.js';
import { toast, toastError } from './ui.js';
import { register } from './commands.js';
import { levelLabel, levelMenuItems } from './agentnotify-model.js';

function workspacesForHost(hostID = activeHostID()) {
  if (sameHostID(hostID, activeHostID())) return app.workspaces || [];
  return catalogOf(hostID)?.workspaces || [];
}

function cardForHost(run, hostID = activeHostID(), wsId = null) {
  if (!run) return null;
  const byWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
  if (byWs) {
    if (wsId && byWs.has?.(wsId)) {
      const hit = (byWs.get(wsId) || []).find((a) => a.run === run);
      if (hit) return hit;
    }
    for (const list of byWs.values?.() || []) {
      const hit = (list || []).find((a) => a.run === run);
      if (hit) return hit;
    }
  }
  if (sameHostID(hostID, activeHostID())) return app.agents?.get?.(run) || null;
  return app.agents?.bound?.(hostID)?.get?.(run) || null;
}

export const workspaceLevel = (wsId, hostID = activeHostID()) => workspacesForHost(hostID).find((w) => w.id === wsId)?.notify || '';

// The menu rows for one managed Agent; [] for a terminal without a run.
export function agentNotifyItems(run, wsId, { hostID = activeHostID(), card: passedCard = null } = {}) {
  if (!run) return [];
  const card = passedCard || cardForHost(run, hostID, wsId);
  const ws = wsId || card?.ws;
  return levelMenuItems({
    own: card?.notify || '',
    wsLevel: workspaceLevel(ws, hostID),
    onPick: (level) => setAgentLevel(run, level, { hostID, ws, card }),
  });
}

export function workspaceNotifyItems(ws) {
  const hostID = ws?.hostID || activeHostID();
  return levelMenuItems({ own: ws.notify || '', scope: 'workspace', onPick: (level) => setWorkspaceLevel(ws, level, hostID) });
}

export async function setAgentLevel(run, level, { hostID = activeHostID(), ws = null, card: passedCard = null } = {}) {
  try {
    const res = await apiFor(hostID).setAgentNotify(run, level);
    const live = cardForHost(run, hostID, ws);
    if (live) live.notify = res.notify || '';
    if (passedCard && passedCard !== live) passedCard.notify = res.notify || '';
    toast(`这个 Agent：${levelLabel(res.notify || '')}`);
  } catch (e) { toastError('设置通知失败：', e); }
}

async function setWorkspaceLevel(ws, level, hostID = ws?.hostID || activeHostID()) {
  try {
    const res = await apiFor(hostID).setWorkspaceNotify(ws.id, level);
    const saved = workspacesForHost(hostID).find((w) => w.id === ws.id);
    if (saved) saved.notify = res.notify || '';
    if (ws && ws !== saved) ws.notify = res.notify || '';
    toast(`「${ws.name}」的 Agent：${levelLabel(res.notify || '')}`);
  } catch (e) { toastError('设置通知失败：', e); }
}

// ⌘K: the three levels for the Agent in the focused pane.
export function registerAgentNotifyCommands(focusedTarget) {
  for (const [level, id] of [['', 'agentNotifyFollow'], ['all', 'agentNotifyAll'], ['needs', 'agentNotifyNeeds']]) {
    register(id, {
      title: `当前 Agent 通知：${levelLabel(level)}`, icon: 'bell', category: 'Agent',
      enabled: () => !!focusedTarget(),
      run: () => {
        const target = focusedTarget();
        if (!target) return false;
        const { run, hostID, ws } = typeof target === 'string' ? { run: target, hostID: activeHostID(), ws: null } : target;
        if (!run) return false;
        setAgentLevel(run, level, { hostID: hostID || activeHostID(), ws });
        return true;
      },
    });
  }
}
