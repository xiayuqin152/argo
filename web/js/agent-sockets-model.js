// Pure decisions for a host's Agent event socket (M3). No DOM and no sockets,
// so `node --test` can drive them.

// A socket that reconnects may have missed events for its own workspace. That
// is only the page's business while its host is the one on screen: a parked
// host's socket must not reload the focused host's terminal area. Returns true
// when the page should resync, false when the event belongs to a background
// host.
export function reconnectAffectsPage(hostID, focusedHostID) {
  return typeof hostID === 'string' && hostID !== '' && hostID === focusedHostID;
}
