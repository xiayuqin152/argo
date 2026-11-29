// One manual reconnect entry shared by the status bar and the terminal pane's
// exhausted link marker. In the Mac shell the tunnel owns the host connection,
// so ask it for one new user-initiated cycle of that host (the focused one
// unless the caller names another); page sockets reset their budgets and wait
// for the link to become live. `manual-reconnect` lets other surfaces (browser
// tabs, workspace/terminal list loaders) resume with the same intent.
import { retryAllSockets } from './api.js';
import { inNativeShell } from './bridge.js';
import { bus } from './util.js';
import { activeHostID } from './host-client.js';
import { hostAction } from './hosts.js';
import { linkExhausted, linkUnknown } from './link.js';

// Also an onclick handler as is (it then receives the event, not a host id).
export function manualReconnect(hostID) {
  const id = typeof hostID === 'string' && hostID ? hostID : activeHostID();
  if (inNativeShell() && (linkExhausted(id) || linkUnknown(id))) hostAction('reconnect', id);
  retryAllSockets();
  bus.emit('manual-reconnect');
}
