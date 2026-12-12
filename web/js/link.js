// Link to each dev machine as the Mac shell sees it (docs/api.md v1.10
// 「远程」): the shell evaluates a script that stores the latest values per host
// in window.loomNative.links[hostID] = {connection, attempt, max, exhausted,
// message, rtt} and dispatches CustomEvent "loom:native" with
// {type:"connection", hostID, state:"unknown"|"live"} or {type:"rtt", hostID, ms}.
// A message without a hostID is about the daemon that served the page. While a
// host's state is unknown, its terminals show 「状态未知」 rather than 「已退出」;
// the status bar shows the RTT of the focused host. Outside the shell nothing
// arrives and every host stays unset.
import { bus } from './util.js';
import { activeHostID, pageHostID, HostScopedMap } from './host-client.js';

const links = new Map(); // hostID -> {state, rtt, attempt, max, exhausted, message, mismatch}
const fresh = () => ({ state: null, rtt: null, attempt: null, max: 3, exhausted: false, message: '', mismatch: null });
const entry = (hostID) => links.get(hostID) || fresh();
const of = (hostID) => hostID || activeHostID();

// A host the shell lists but has not connected (connecting, waiting for the
// user, dropped, stopped, needing pairing) is unknown even when no connection
// message has arrived for it yet. hosts.js installs the test.
let gate = () => false;
export const setHostGate = (fn) => { gate = typeof fn === 'function' ? fn : () => false; };
const stateOf = (id) => (gate(id) ? 'unknown' : entry(id).state);

// null (no shell) | 'live' | 'unknown'
export const linkState = (hostID) => stateOf(of(hostID));
export const linkRtt = (hostID) => entry(of(hostID)).rtt; // ms or null
export const linkUnknown = (hostID) => stateOf(of(hostID)) === 'unknown';
export const linkExhausted = (hostID) => !!entry(of(hostID)).exhausted;
/// The persistent dev-machine/loomd version warning the shell is showing for
/// a host: {short, title, downgrade} or null. `downgrade` enables the status
/// bar's 「降级…」 entry (K-3/K-10).
export const linkMismatch = (hostID) => entry(of(hostID)).mismatch;
export const linkMismatchDowngrade = (hostID) => !!entry(of(hostID)).mismatch?.downgrade;
export const linkDetail = (hostID) => ({ ...entry(of(hostID)), state: stateOf(of(hostID)) });
import { createRttLog } from './rtt-model.js';
const rttLogs = new HostScopedMap();
const rttLogFor = (id = activeHostID()) => { let log = rttLogs.bound(id).get('rtt'); if (!log) rttLogs.bound(id).set('rtt', log = createRttLog()); return log; };
export const rttPoints = () => rttLogFor().points();
export const rttValues = () => rttLogFor().values();
export const linkMismatchReplace = (hostID) => !!entry(of(hostID)).mismatch?.replace;
export const linkShell = (hostID) => entry(of(hostID)).shell || null;

// Resolves once (immediately when already live/not in a native shell). Used by
// list loaders to pause during a native tunnel outage without polling.
export function waitForLinkLive(hostID) {
  const id = of(hostID);
  if (stateOf(id) !== 'unknown') return Promise.resolve();
  const followsFocus = arguments.length === 0;
  return new Promise((resolve) => {
    let offLink = null, offHost = null;
    const finish = () => { offLink?.(); offHost?.(); resolve(); };
    offLink = bus.on('link', () => {
      if (stateOf(id) !== 'unknown') finish();
    });
    // Only the no-argument form follows focus (main.js's list loaders). An
    // explicit hostID stays bound even when that host was focused at call time.
    if (followsFocus) offHost = bus.on('host', () => { if (activeHostID() !== id) finish(); });
  });
}

// FT37-01: a whole message sent while the link is unknown waits this long for
// it to come back before it fails — the same limit as the Mac attention
// panel's replies (AttentionCenter.reply).
export const LINK_WAIT_MS = 20_000;

// waitLinkLive resolves true once the link is live (at once when it is, or
// outside the Mac shell), false after ms or when signal aborts.
export function waitLinkLive(ms = LINK_WAIT_MS, signal = null, hostID = activeHostID()) {
  if (linkState(hostID) !== 'unknown') return Promise.resolve(true);
  return new Promise((resolve) => {
    let off = null, timer = 0;
    const finish = (ok) => { off?.(); clearTimeout(timer); signal?.removeEventListener?.('abort', abort); resolve(ok); };
    const abort = () => finish(false);
    off = bus.on('link', () => { if (linkState(hostID) !== 'unknown') finish(true); });
    timer = setTimeout(() => finish(false), ms);
    if (signal?.aborted) finish(false); else signal?.addEventListener?.('abort', abort);
  });
}

// newAttemptID names one whole message for loomd's duplicate check (the
// X-Loom-Attempt header); plain-HTTP pages have no crypto.randomUUID.
export function newAttemptID() {
  const b = new Uint8Array(12);
  crypto.getRandomValues(b);
  return 'a' + [...b].map((x) => x.toString(16).padStart(2, '0')).join('');
}

function apply(m) {
  if (!m || typeof m !== 'object') return;
  const id = typeof m.hostID === 'string' && m.hostID ? m.hostID : pageHostID();
  const link = links.get(id) || fresh();
  if (m.type === 'connection' && (m.state === 'unknown' || m.state === 'live')) {
    const next = {
      state: m.state,
      attempt: Number.isInteger(m.attempt) ? Math.max(0, m.attempt) : (m.state === 'live' ? 0 : link.attempt),
      max: Number.isInteger(m.max) ? Math.max(1, m.max) : 3,
      exhausted: m.state === 'live' ? false : !!m.exhausted,
      message: m.state === 'live' ? '' : (typeof m.message === 'string' ? m.message : link.message),
    };
    // A live link ends whatever the shell was saying about the reconnect.
    const shell = m.state === 'live' ? null : link.shell;
    const changed = link.state !== next.state || link.attempt !== next.attempt || link.max !== next.max || link.exhausted !== next.exhausted || link.message !== next.message || link.shell !== shell;
    links.set(id, Object.assign(link, next, { shell }));
    if (changed) bus.emit('link', { hostID: id, ...link });
  } else if (m.type === 'rtt' && Number.isFinite(m.ms) && m.ms >= 0) {
    rttLogFor(id).push(m.ms);
    const rounded = Math.round(m.ms);
    const changed = link.rtt !== rounded;
    if (changed) {
      link.rtt = rounded;
      links.set(id, link);
    }
    bus.emit('rtt', { hostID: id, ms: link.rtt, changed });
  } else if (m.type === 'shellStatus') {
    const next = typeof m.text === 'string' && m.text.trim()
      ? { text: m.text, busy: !!m.busy, retry: !!m.retry } : null;
    if (JSON.stringify(link.shell) === JSON.stringify(next)) return;
    link.shell = next;
    links.set(id, link); bus.emit('link', { hostID: id, ...link });
  } else if (m.type === 'loomdMismatch') {
    // The shell pushes the same warning on every hello; only a change rebuilds
    // the status bar. No short text means the two match again.
    const short = typeof m.short === 'string' && m.short ? m.short
      : (typeof m.text === 'string' && m.text ? m.text : null);
    const next = short ? {
      short,
      title: typeof m.title === 'string' && m.title ? m.title : short,
      downgrade: !!m.downgrade,
      replace: !!m.replace,
    } : null;
    if (JSON.stringify(link.mismatch) === JSON.stringify(next)) return;
    link.mismatch = next;
    links.set(id, link);
    bus.emit('link', { hostID: id, ...link });
  }
}

export function initLink() {
  window.addEventListener('loom:native', (e) => apply(e.detail));
  const n = window.loomNative; // values set before this module loaded
  if (!n || typeof n !== 'object') return;
  for (const [hostID, l] of Object.entries(n.links && typeof n.links === 'object' ? n.links : {})) {
    if (!l || typeof l !== 'object') continue;
    if (l.shellStatus !== undefined) apply({ type: 'shellStatus', hostID, ...(l.shellStatus && typeof l.shellStatus === 'object' ? l.shellStatus : { text: l.shellStatus }) });
    if (l.connection) apply({ type: 'connection', hostID, state: l.connection, attempt: l.attempt, max: l.max, exhausted: l.exhausted, message: l.message });
    if (l.rtt !== undefined) apply({ type: 'rtt', hostID, ms: l.rtt });
    if (l.mismatch !== undefined) apply({ type: 'loomdMismatch', hostID, short: l.mismatch,
      title: l.mismatchTitle, downgrade: l.mismatchDowngrade, replace: l.mismatchReplace });
  }
}
