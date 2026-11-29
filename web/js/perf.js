// Always-on counters behind 性能诊断 (perfdiag.js) and the regression tests:
// how often each module redraws, how many events and bridge messages passed,
// and what every terminal received and wrote. A counter is one Map increment;
// nothing here schedules work, reads layout or allocates per call.
import { HostScopedMap } from './host-client.js';

const counters = new Map();
const terms = new HostScopedMap(); // per host: terminal id -> {msgs, bytes, writes, writeBytes}

export function count(name, n = 1) { counters.set(name, (counters.get(name) || 0) + n); }
export const snapshot = () => Object.fromEntries(counters);

// Per-terminal traffic: `msgs`/`bytes` arrive on the WebSocket, `writes`/
// `writeBytes` go into xterm (they differ while a hidden pane is not drawn
// but still parses).
export function termStat(id, hostID) {
  const mine = terms.bound(hostID);
  let s = mine.get(id);
  if (!s) mine.set(id, s = { msgs: 0, bytes: 0, writes: 0, writeBytes: 0 });
  return s;
}
export const forgetTerm = (id, hostID) => { terms.bound(hostID).delete(id); };
// The focused host's terminals: what the diagnosis is looking at.
export const termSnapshot = () => Object.fromEntries([...terms].map(([id, s]) => [id, { ...s }]));

export function reset() { counters.clear(); for (const hostID of terms.hosts()) terms.bound(hostID).clear(); }
