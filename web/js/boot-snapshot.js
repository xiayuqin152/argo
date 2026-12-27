// Writes the boot snapshot (boot-snapshot-model.js) for the workspace on
// screen. Step 1 of N1: write only. Nothing reads the record for display yet.
//
// A section counts as confirmed only after a live read for the current
// workspace: the terminal list once showWorkspace accepted it, the Agent rows
// once the workspace's /api/agents answered, the Project/Workspace lists once
// they were read. A workspace switch withdraws the first two until the new
// workspace's reads arrive (app.terms still holds the previous workspace's
// list until then).
import { bus } from './util.js';
import { activeHostID } from './host-client.js';
import { app, hostIdentity, layoutBlockStatus, onLayoutFlush } from './state.js';
import { createBootSnapshotWriter, confirmedSnapshotInput, agentStructureSig } from './boot-snapshot-model.js';

const confirmed = { host: '', lists: false, terminals: null, agents: null };
let lastInputAt = 0;
let lastAgentSig = '';
const pinnedTitles = new Map();

function syncPinnedTitles() {
  pinnedTitles.clear();
  for (const t of app.terms.values()) {
    if (t?.pinned === true && typeof t.title === 'string' && t.title) pinnedTitles.set(t.id, t.title);
  }
}

function resetHostConfirmations(host = activeHostID()) {
  confirmed.host = host;
  confirmed.lists = false;
  confirmed.terminals = null;
  confirmed.agents = null;
  shownWs = null;
  lastAgentSig = '';
  pinnedTitles.clear();
}

const collect = () => {
  const host = activeHostID();
  const hostID = hostIdentity();
  const scoped = confirmed.host === host ? {
    lists: confirmed.lists === true ? hostID : false,
    terminals: confirmed.terminals?.host === host ? { hostID, wsId: confirmed.terminals.wsId } : null,
    agents: confirmed.agents?.host === host ? { hostID, wsId: confirmed.agents.wsId } : null,
  } : {};
  return confirmedSnapshotInput({
    hostID, wsId: app.wsId, blocked: !!layoutBlockStatus(), confirmed: scoped,
    projects: app.projects, workspaces: app.workspaces, terms: app.terms, agentsByWs: app.agentsByWs,
  });
};

const writer = createBootSnapshotWriter({
  storage: localStorage, collect, lastInputAt: () => lastInputAt, measure: () => performance.now(),
});

// Confirmed by a live read.
function confirmLists() {
  const host = activeHostID();
  if (confirmed.host !== host) resetHostConfirmations(host);
  confirmed.lists = true;
  writer.mark();
}
export function confirmTerminals(wsId, host = activeHostID()) {
  if (!wsId || wsId !== app.wsId || host !== activeHostID()) return;
  if (confirmed.host !== host) resetHostConfirmations(host);
  confirmed.terminals = { host, wsId };
  syncPinnedTitles();
  writer.mark();
}
export function confirmAgents(wsId, host = activeHostID()) {
  if (!wsId || wsId !== app.wsId || host !== activeHostID()) return;
  if (confirmed.host !== host) resetHostConfirmations(host);
  confirmed.agents = { host, wsId };
  lastAgentSig = agentStructureSig(app.agentsByWs.get(wsId), wsId);
  writer.mark();
}
export const readBootSnapshot = (wsId) => writer.read(hostIdentity(), wsId);
export const pruneBootSnapshot = (wsId) => writer.prune(hostIdentity(), wsId);
export const bootSnapshotStats = () => writer.stats();
export const flushBootSnapshot = () => writer.flush();

bus.on('workspace-lists', confirmLists);
// Switching hosts withdraws every confirmation so the new host's unconfirmed
// catalog can never be persisted under its boot snapshot key.
let shownWs = null;
bus.on('host', () => { resetHostConfirmations(activeHostID()); });
bus.on('hosts-removed', (ids) => {
  if (Array.isArray(ids) && (ids.includes(confirmed.host) || ids.includes(activeHostID()))) {
    resetHostConfirmations(activeHostID());
  }
});
// `workspace` also fires for list changes that keep the current workspace
// (a workspace created or removed elsewhere); only an actual switch withdraws
// the confirmations, including a return to a workspace confirmed earlier.
bus.on('workspace', () => {
  if (app.wsId === shownWs) return;
  shownWs = app.wsId;
  confirmed.terminals = null; confirmed.agents = null;
  lastAgentSig = '';
  pinnedTitles.clear();
});
// Live changes to confirmed data: terminals added/closed/renamed, Agent rows,
// workspace metadata. The writer ignores them while a section is unconfirmed.
bus.on('terminals-changed', () => { syncPinnedTitles(); writer.mark(); });
bus.on('workspace-updated', () => { writer.mark(); });
bus.on('terminal-title', (d) => {
  if (d?.hostID && d.hostID !== activeHostID()) return;
  if (!d || typeof d.id !== 'string') { writer.mark(); return; }
  if (d.pinned === true && typeof d.title === 'string' && d.title) {
    if (pinnedTitles.get(d.id) === d.title) return;
    pinnedTitles.set(d.id, d.title);
    writer.mark();
    return;
  }
  // Ignore unpinned OSC titles unless clearing a previously pinned title.
  if (pinnedTitles.delete(d.id)) writer.mark();
});
bus.on('agents', (d) => {
  const host = activeHostID();
  if (d?.hostID && d.hostID !== host) return;
  if (d?.wsID && d.wsID !== app.wsId) return;
  if (confirmed.host !== host || confirmed.agents?.host !== host || confirmed.agents?.wsId !== app.wsId) return;
  const sig = agentStructureSig(app.agentsByWs.get(app.wsId), app.wsId);
  if (sig === lastAgentSig) return;
  lastAgentSig = sig;
  writer.mark();
});
addEventListener('keydown', () => { lastInputAt = Date.now(); }, { capture: true, passive: true });
onLayoutFlush(() => writer.flush());
