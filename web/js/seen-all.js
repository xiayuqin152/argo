// FT51-02 「全部标为已看」 in the page: the overview header, the team card
// header and the status bar's Agent item call markSeen with their list
// (seen-all-model.js decides what is marked). The marks 「撤销」 put back live
// only in this page; every read of the cards (agents.js, overview.js) passes
// through keepUnread so they survive it, until the Agent is looked at.
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID, HostScopedMap, sameHostID } from './host-client.js';
import { bus } from './util.js';
import { toast } from './ui.js';
import { waitingSeenReceipt } from './waiting-seen-reads.js';
import { unseenOf, markAllSeen, keepUnread as keep } from './seen-all-model.js';

const live = (run, a, hostID = activeHostID()) => {
  // A background host's cache may predate a fresh all-host overview read.
  // Only the host being observed when the action starts supplies live cards.
  if (!sameHostID(a?.hostID || hostID, hostID)) return null;
  for (const list of app.agentsByWs.bound(hostID).values()) {
    const card = list.find((x) => x.run === run);
    if (card) return card;
  }
  return app.agents.bound(hostID).get(run);
};
const kept = new HostScopedMap();
bus.on('agent-seen', ({ run, hostID }) => kept.bound(hostID).delete(run));

export const unseenIn = (list, opts) => unseenOf(list, live, Date.now(), opts?.match);
export const keepUnread = (list, hostID = activeHostID()) => keep(kept.bound(hostID), list);
// A wall card may belong to another host (the overview's 全部主机 scope): its
// seen request and restored mark use its own host; the focused host's live
// copy stays bound to the action's starting host if focus moves mid-request.
export const markSeen = (list, opts) => {
  const hostID = activeHostID();
  return markAllSeen(list, {
    live: (run, a) => live(run, a, hostID),
    seen: async (run, a) => {
      const cur = live(run, a, hostID) || a;
      const targetHost = cur?.hostID || hostID;
      const settle = waitingSeenReceipt(targetHost, [], cur);
      try {
        await apiFor(targetHost).agentSeen(run, [], { stateStartedAt: cur?.stateStartedAt });
        settle(true);
      } catch (e) {
        settle(false);
        throw e;
      }
    },
    emit: () => bus.emit('agents'),
    say: toast,
    kept: { set: (run, at, a) => kept.bound(a?.hostID || hostID).set(run, at) },
    onMarked: (items) => {
      const stamped = items.map((x) => ({ ...x, hostID: x.hostID || hostID }));
      for (const x of stamped) kept.bound(x.hostID).delete(x.run);
      bus.emit('seen-marked', { items: stamped });
    },
    onUndo: (restored) => {
      const items = restored.map((a) => {
        const targetHost = a?.hostID || hostID;
        return { run: a?.run, hostID: targetHost, at: kept.bound(targetHost).get(a?.run) ?? a?.stateStartedAt };
      });
      const hostIDs = [...new Set(items.map((x) => x.hostID))];
      bus.emit('seen-undone', { hostIDs, items });
    },
    match: opts?.match,
  });
};
