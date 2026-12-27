// The Agent events of every workspace (OR-014): one "agents" subscription of
// the window socket (events.js), not one socket per workspace. Each event
// names its ws and is handed to that workspace. The focused feed is core: its
// failure shows in the status bar and it is retried with the window socket,
// whose reconnect is the page's one 'transport-reconnect'.
import { subscribeFeed, unsubscribeFeed } from './events.js';

// h: {workspaces() → [ws id], read(ws), onEvent(m), onRename(m), onLaunch(m),
// onTerminalState(m), onOpen(), core?}. Background keep-awake feeds pass core:false so their link
// state is not attributed to the focused host's status bar.
// Every (re)subscription ('open' is told once per subscribe frame sent, also
// on a new socket after the back/forward cache, where the state never left
// 'open') reads each workspace once (the stream missed what changed
// meanwhile, a removed run included) and calls onOpen; a workspace
// that appears later is read when sync() sees it. An event for a workspace
// that has not been read yet is dropped: the read covers it.
export function agentEventsFeed(h) {
  const known = new Set();
  let state = '';
  const readNew = () => {
    const added = [];
    for (const id of h.workspaces()) if (!known.has(id)) { known.add(id); added.push(id); }
    if (!added.length) return;
    if (added.length > 1 && typeof h.readAll === 'function') h.readAll(added);
    else for (const id of added) h.read(id);
  };
  const subscription = subscribeFeed('agents', '', {}, {
    core: h.core !== false, client: h.client,
    onState: (next) => {
      state = next;
      if (next !== 'open') return;
      known.clear();
      h.onOpen?.();
      readNew();
    },
    onData: (m) => {
      if (!m || typeof m.ws !== 'string' || !known.has(m.ws)) return;
      if (m.terminalState) h.onTerminalState?.(m);
      else if (m.wakes) h.onWakes?.(m);
      else if (m.launch) h.onLaunch?.(m);
      else if (m.run) h.onEvent?.(m);
      else if (m.terminal) h.onRename?.(m);
    },
  });
  return {
    // The workspace list changed: forget removed workspaces, read new ones.
    sync() {
      const ids = new Set(h.workspaces());
      for (const id of known) if (!ids.has(id)) known.delete(id);
      if (state === 'open') readNew();
    },
    // A background host's keep-awake feed closes on ownership transfer/removal.
    close() { unsubscribeFeed('agents', subscription); },
  };
}
