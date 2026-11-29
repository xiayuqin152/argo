// FT18-01 entry points: the pane head menu, the sidebar Agent row, the
// workspace menu and ⌘K. The level lives on the run (or the workspace) in
// loomd; the shell and the off-machine targets read it from there.
import { app } from './state.js';
import { api } from './api.js';
import { toast, toastError } from './ui.js';
import { register } from './commands.js';
import { levelLabel, levelMenuItems } from './agentnotify-model.js';

export const workspaceLevel = (wsId) => app.workspaces?.find((w) => w.id === wsId)?.notify || '';

// The menu rows for one managed Agent; [] for a terminal without a run.
export function agentNotifyItems(run, wsId) {
  if (!run) return [];
  const card = app.agents?.get(run);
  return levelMenuItems({ own: card?.notify || '', wsLevel: workspaceLevel(wsId || card?.ws), onPick: (level) => setAgentLevel(run, level) });
}

export function workspaceNotifyItems(ws) {
  return levelMenuItems({ own: ws.notify || '', scope: 'workspace', onPick: (level) => setWorkspaceLevel(ws, level) });
}

export async function setAgentLevel(run, level) {
  try {
    const res = await api.setAgentNotify(run, level);
    const card = app.agents?.get(run);
    if (card) card.notify = res.notify || '';
    toast(`这个 Agent：${levelLabel(res.notify || '')}`);
  } catch (e) { toastError('设置通知失败：', e); }
}

async function setWorkspaceLevel(ws, level) {
  try {
    const res = await api.setWorkspaceNotify(ws.id, level);
    const saved = app.workspaces?.find((w) => w.id === ws.id);
    if (saved) saved.notify = res.notify || '';
    toast(`「${ws.name}」的 Agent：${levelLabel(res.notify || '')}`);
  } catch (e) { toastError('设置通知失败：', e); }
}

// ⌘K: the three levels for the Agent in the focused pane.
export function registerAgentNotifyCommands(focusedRun) {
  for (const [level, id] of [['', 'agentNotifyFollow'], ['all', 'agentNotifyAll'], ['needs', 'agentNotifyNeeds']]) {
    register(id, {
      title: `当前 Agent 通知：${levelLabel(level)}`, icon: 'bell', category: 'Agent',
      enabled: () => !!focusedRun(),
      run: () => { const run = focusedRun(); if (!run) return false; setAgentLevel(run, level); return true; },
    });
  }
}
