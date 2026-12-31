// Apply exact read markers to every existing copy on the source host. A focus
// switch during the request must never mark the same run id on another host.
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { bus } from './util.js';
import { acknowledgeWaiting } from './agentstate.js';
import { waitingSeenReceipt } from './waiting-seen-reads.js';

function copies(run, hostID, card) {
  const found = new Set(card ? [card] : []);
  const live = app.agents.bound(hostID).get(run);
  if (live) found.add(live);
  for (const list of app.agentsByWs.bound(hostID).values()) {
    for (const a of list) if (a.run === run) found.add(a);
  }
  if (hostID === activeHostID()) for (const t of app.terms.values()) if (t.agent?.run === run) found.add(t.agent);
  return found;
}

// A single reply can also submit Claude's review. Reconcile both IDs
// before notifying the UI so it never observes a half-applied receipt.
export function questionAnswered(run, { id, submittedID }, hostID) {
  const ids = submittedID ? [id, submittedID] : [id];
  waitingSeenReceipt(hostID, ids)(true);
  for (const a of copies(run, hostID)) acknowledgeWaiting(a, ids);
  bus.emit('agent-seen', { run, hostID, waitingIDs: ids, state: 'waiting' });
  if (hostID !== activeHostID()) {
    bus.emit('agents-host', { hostID });
    return;
  }
  bus.emit('agents');
  bus.emit('agents-changed');
}

export function markAgentSeen(card, hostID = activeHostID()) {
  const ids = [...(card.waitingIDs || [])];
  const settled = waitingSeenReceipt(hostID, ids, card);
  for (const a of copies(card.run, hostID, card)) {
    if (a.state === 'waiting') acknowledgeWaiting(a, ids);
    else if (a.state === card.state && a.stateStartedAt === card.stateStartedAt
        && (a.state !== 'error' || a.errorAt === card.errorAt)) a.unread = false;
  }
  bus.emit('agent-seen', { run: card.run, hostID, waitingIDs: ids, state: card.state, stateStartedAt: card.stateStartedAt, errorAt: card.errorAt });
  bus.emit('agents');
  return apiFor(hostID).agentSeen(card.run, ids, { stateStartedAt: card.stateStartedAt }).then((value) => { settled(true); return value; }, () => { settled(false); bus.emit('agents-changed'); });
}

export function markTerminalSeen(info, hostID) {
  const ids = [...(info.unmanaged?.waitingIDs || [])];
  const stateStartedAt = info.unmanaged?.stateAt || info.unmanaged?.stateStartedAt || '';
  const settled = waitingSeenReceipt(hostID, ids);
  for (const t of new Set([info, hostID === activeHostID() ? app.terms.get(info.id) : null])) {
    const u = t?.unmanaged;
    if (!u) continue;
    // The optimistic clear belongs to the round the user just looked at: an
    // older seen call must not clear a newer finished turn still in cache.
    if ((u.stateAt || u.stateStartedAt || '') !== stateStartedAt) continue;
    if (u.state === 'waiting') acknowledgeWaiting(u, ids);
    else if (u.state !== 'working') u.unread = false;
  }
  bus.emit('terminal-seen', { hostID, id: info.id, waitingIDs: ids, stateStartedAt });
  bus.emit('agents');
  return apiFor(hostID).terminalSeen(info.id, ids, { stateStartedAt }).then((value) => { settled(true); return value; }, () => { settled(false); bus.emit('agents-changed'); });
}
