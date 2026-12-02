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
import { app, hostIdentity, layoutBlockStatus, onLayoutFlush } from './state.js';
import { createBootSnapshotWriter, confirmedSnapshotInput } from './boot-snapshot-model.js';

const confirmed = { lists: false, terminals: null, agents: null };
let lastInputAt = 0;

const collect = () => confirmedSnapshotInput({
  hostID: hostIdentity(), wsId: app.wsId, blocked: !!layoutBlockStatus(), confirmed,
  projects: app.projects, workspaces: app.workspaces, terms: app.terms, agentsByWs: app.agentsByWs,
});

const writer = createBootSnapshotWriter({
  storage: localStorage, collect, lastInputAt: () => lastInputAt, measure: () => performance.now(),
});

// Confirmed by a live read.
function confirmLists() { confirmed.lists = true; writer.mark(); }
export function confirmTerminals(wsId) { if (wsId === app.wsId) { confirmed.terminals = wsId; writer.mark(); } }
export function confirmAgents(wsId) { if (wsId === app.wsId) { confirmed.agents = wsId; writer.mark(); } }
export const readBootSnapshot = (wsId) => writer.read(hostIdentity(), wsId);
export const pruneBootSnapshot = (wsId) => writer.prune(hostIdentity(), wsId);
export const bootSnapshotStats = () => writer.stats();
export const flushBootSnapshot = () => writer.flush();

bus.on('workspace-lists', confirmLists);
// `workspace` also fires for list changes that keep the current workspace
// (a workspace created or removed elsewhere); only an actual switch withdraws
// the confirmations, including a return to a workspace confirmed earlier.
let shownWs = null;
bus.on('workspace', () => {
  if (app.wsId === shownWs) return;
  shownWs = app.wsId;
  confirmed.terminals = null; confirmed.agents = null;
});
// Live changes to confirmed data: terminals added/closed/renamed, Agent rows,
// workspace metadata. The writer ignores them while a section is unconfirmed.
for (const ev of ['terminals-changed', 'terminal-title', 'agents', 'workspace-updated']) bus.on(ev, (d) => { if (ev === 'agents' && d?.wsID && d.wsID !== app.wsId) return; writer.mark(); });
addEventListener('keydown', () => { lastInputAt = Date.now(); }, { capture: true, passive: true });
onLayoutFlush(() => writer.flush());
