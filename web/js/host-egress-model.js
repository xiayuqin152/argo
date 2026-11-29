// Which actions the ports popover may offer for the focused host (N1).
//
// `localhost:<port>` only means the machine that resolves it. For a dev machine
// that is true only when its Argo browser egresses through the dev machine
// (BrowserEgress: `browserViaDevMachine`, sent in the shell's host row). With
// the switch off, or when the shell does not say (an older shell), opening the
// port in the Argo browser would land on the Mac's port of the same number —
// the dev machine's request must not be handed to this Mac.
//
// Pure: `node --test` drives it.

const isDevMachine = (view, hostID, pageHostID) => !!hostID && hostID !== pageHostID
  && (view ? view.kind === 'remote' : true); // no view for a non-page host: treat as a dev machine

// A URL whose host only means the machine that resolves it. A dev machine's
// terminal link to `localhost` must not be handed to this Mac's browser when
// that dev machine's browser egresses directly (R2). The host is normalized
// first, because WebKit and the URL parser see different spellings of the same
// address (X1): a trailing dot is the DNS root, `::`/`::1` are loopback, and a
// v4-mapped IPv6 address is loopback exactly when its IPv4 part is 127/8 or
// 0.0.0.0. Numeric IPv4 forms (`2130706433`, `0x7f.0.0.1`) are already
// canonicalized by `new URL`, matching the shell's pre-check.
const IPV4_LOOPBACK = /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/;

function ipv6Bytes(host) {
  let text = host;
  const tail = text.match(/(\d{1,3}(?:\.\d{1,3}){3})$/);
  if (tail) {
    const parts = tail[1].split('.').map(Number);
    if (parts.length !== 4 || parts.some((n) => !Number.isInteger(n) || n < 0 || n > 255)) return null;
    text = text.slice(0, -tail[1].length)
      + (((parts[0] << 8) | parts[1]).toString(16)) + ':' + (((parts[2] << 8) | parts[3]).toString(16));
  }
  const halves = text.split('::');
  if (halves.length > 2) return null;
  const left = halves[0] ? halves[0].split(':') : [];
  const right = halves.length === 2 && halves[1] ? halves[1].split(':') : [];
  let groups;
  if (halves.length === 1) {
    if (left.length !== 8) return null;
    groups = left;
  } else {
    const fill = 8 - left.length - right.length;
    if (fill < 0) return null;
    groups = [...left, ...Array(fill).fill('0'), ...right];
  }
  if (groups.length !== 8) return null;
  const bytes = [];
  for (const group of groups) {
    if (!/^[0-9a-f]{1,4}$/.test(group)) return null;
    const value = parseInt(group, 16);
    bytes.push((value >> 8) & 0xff, value & 0xff);
  }
  return bytes;
}

function ipv6Loopback(bytes) {
  if (bytes.every((b) => b === 0)) return true; // ::
  if (bytes.slice(0, 15).every((b) => b === 0) && bytes[15] === 1) return true; // ::1
  if (!bytes.slice(0, 10).every((b) => b === 0) || bytes[10] !== 0xff || bytes[11] !== 0xff) return false;
  return bytes[12] === 127 || (bytes[12] === 0 && bytes[13] === 0 && bytes[14] === 0 && bytes[15] === 0);
}

export function isLoopbackHost(raw) {
  // NFKC maps full-width Latin/digits and circled letters; the ideographic
  // full stop is a DNS dot in the WHATWG/IDNA form (N4).
  let host = String(raw || '').normalize('NFKC').replace(/。/g, '.').trim().toLowerCase();
  if (host.startsWith('[') && host.endsWith(']')) host = host.slice(1, -1);
  while (host.endsWith('.')) host = host.slice(0, -1);
  if (!host) return false;
  if (host === 'localhost' || host.endsWith('.localhost')) return true;
  if (host.includes(':')) {
    const bytes = ipv6Bytes(host);
    return bytes ? ipv6Loopback(bytes) : false;
  }
  return host === '0.0.0.0' || IPV4_LOOPBACK.test(host);
}

export function isLoopbackUrl(raw) {
  let host;
  try { host = new URL(raw).hostname; } catch { return false; }
  return isLoopbackHost(host);
}

// A system-browser open of a dev machine's loopback: the shell forwards this
// port through the tunnel, so keep the link's path, query and https scheme
// (X3). The caller validates the path again before building a URL.
export function forwardTarget(raw) {
  let url;
  try { url = new URL(raw); } catch { return null; }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') return null;
  const port = url.port ? Number(url.port) : (url.protocol === 'https:' ? 443 : 80);
  return {
    port,
    path: `${url.pathname || '/'}${url.search || ''}`,
    secure: url.protocol === 'https:',
  };
}

// The shell's actual egress state. Absent is not "on": only an explicit true
// confirms that localhost resolves on the dev machine.
export const devBrowserEgress = (view) => view?.browserViaDevMachine === true;

// `{ argo, copy, system }` for one host.
//   argo:   'allow' | 'blocked-egress' | 'hidden'
//   copy:   whether the localhost URL is meaningful to copy
//   system: 'shell' (the shell tunnels) | 'plain' (this page can open it) | 'blocked'
export function portOpenModel({ view, hostID, pageHostID, inShell }) {
  const dev = isDevMachine(view, hostID, pageHostID);
  if (!dev) {
    return { argo: 'allow', copy: true, system: inShell ? 'shell' : 'plain' };
  }
  if (!inShell) {
    // A plain Web page cannot reach a dev machine's localhost at all, and the
    // popover must not offer the Argo browser for it (N1).
    return { argo: 'hidden', copy: false, system: 'blocked' };
  }
  return {
    argo: devBrowserEgress(view) ? 'allow' : 'blocked-egress',
    copy: false,
    system: 'shell',
  };
}

// The words the page uses when Argo cannot be used for a dev machine's port.
export const EGRESS_BLOCKED_MESSAGE = '这台远程的浏览器没有经远程出网，Argo 浏览器打不开远程的端口；可以用系统浏览器打开（经隧道转发）';

// N2: one refusal notice per host+URL, merged for 3 s while it is still on
// screen; a new refusal increments the same notice instead of stacking a modal.
// Pure so `node --test` drives the merge rule.
export function refusalNotice(previous, { key, message, now, visible = true, windowMs = 3000 }) {
  if (previous && previous.key === key && visible && now - previous.at < windowMs) {
    const count = previous.count + 1;
    return { action: 'merge', key, text: `${previous.text}（另有 ${count} 次被拒）`, count, at: now };
  }
  return { action: 'create', key, text: message, count: 0, at: now };
}

// U159: one decision for every page-side way to open a link (terminal and Agent
// reply links in either browser, the Argo browser pane's address bar and its
// 「系统浏览器打开」, links the shell or an Agent hands to the page). A loopback
// URL means the machine of the project it was opened in: the page's own host
// opens it on this Mac; a remote host's goes to that host (its Argo browser when
// that egresses through it, otherwise the tunnel), and is refused when neither
// can reach it. It never falls back to this Mac.
//   want:  'argo' | 'system'
//   →      'open'          not a remote loopback: open as asked
//          'argo'          the remote host's Argo browser reaches its own loopback
//          'tunnel'        the shell forwards the remote port (system browser)
//          'offer-system'  Argo was asked but cannot reach it; offer the tunnel
//          'refuse'        nothing can reach it from this page; say why
export const LOOPBACK_UNREACHABLE = '这个链接指向远程本地的地址，这个页面不在 Mac 版 Argo 里，没法经隧道打开；不会在这台电脑上打开同一个端口';
export function loopbackOpenPlan({ url, want, view, hostID, pageHostID, inShell }) {
  if (!isLoopbackUrl(url) || !isDevMachine(view, hostID, pageHostID)) return 'open';
  if (!inShell) return 'refuse';
  if (want === 'argo') return devBrowserEgress(view) ? 'argo' : 'offer-system';
  return forwardTarget(url) ? 'tunnel' : 'refuse';
}
