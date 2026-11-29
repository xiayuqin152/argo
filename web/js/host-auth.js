// Who refused the page's credential (M1). The page has one credential dialog,
// and it is for the daemon that served this page; a dev machine answering 401
// means that machine no longer accepts the shell's pairing, so its row offers
// pairing again instead. Pure state and one event, no DOM.
import { bus } from './util.js';
import { isHostID } from './host-client.js';

const failed = new Set();

export const authFailed = (hostID) => failed.has(hostID);

// The host answered 401. `remoteHeader` is the router's X-Loom-Remote-Host
// marker: only a response that carries the host's own id came from that dev
// machine; a 401 without it is the local router refusing the page's token, so
// it keeps the page-level dialog even when the request was aimed at a remote.
export function reportUnauthorized(hostID, pageHostID, { remoteHeader = null } = {}) {
  if (!isHostID(hostID)) return;
  if (remoteHeader && remoteHeader === hostID && hostID !== pageHostID) { markAuthFailed(hostID); return; }
  bus.emit('unauthorized');
}

export function markAuthFailed(hostID) {
  if (!isHostID(hostID) || failed.has(hostID)) return;
  failed.add(hostID);
  bus.emit('hosts-auth', hostID);
}

// A request that was not refused proves the credential works again.
export function clearAuthFailed(hostID) {
  if (failed.delete(hostID)) bus.emit('hosts-auth', hostID);
}

// The shell removed the host (or paired it again): forget its verdict.
export function forgetAuthFailure(hostID) {
  failed.delete(hostID);
}
