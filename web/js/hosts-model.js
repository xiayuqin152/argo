// What the page knows about every host it can show (U133/D41 P2). Pure data and
// text, no DOM and no network, so `node --test` drives it.
//
// Two sources describe a host:
//   - the Mac shell pushes the saved hosts in their saved order with the state
//     of each connection (`loom:native` type "hosts", also `loomNative.hosts`):
//     name, local or remote, connecting / online / deferred / offline / stopped /
//     needs-pairing, the recovery attempt and the one action that helps;
//   - the local serve's router (`GET /api/hosts`) lists the hosts it can route
//     to, with their capabilities.
// A host is usable only when both agree: the shell says it is online and the
// router has it. A plain browser has no shell, so the router alone decides.
//
// Nothing here picks a host for the user and nothing falls back to another one.

export const HOST_STATE = Object.freeze({
  connecting: 'connecting',
  online: 'online',
  deferred: 'deferred',
  offline: 'offline',
  stopped: 'stopped',
  needsPairing: 'needs-pairing',
  // D64: the host's loomd is below MIN_HOST_API (api-protocol.js); it is not
  // connected and only an upgrade helps.
  needsUpgrade: 'needs-upgrade',
  // A state this page does not know (the shell may be newer). The host stays in
  // the list and keeps its snapshot; it is simply not known to be usable.
  unknown: 'unknown',
});
const STATES = new Set(Object.values(HOST_STATE));

export const HOST_STATE_LABEL = Object.freeze({
  connecting: '连接中',
  online: '已连接',
  deferred: '待连接',
  offline: '连接中断',
  stopped: '重连已停止',
  'needs-pairing': '需重新配对',
  'needs-upgrade': '需要升级',
  unknown: '状态未知',
});

// The one thing the user can do about a host that is not online. `interactive`
// actions may ask the user something (keychain, pairing code), so they only run
// from a click, never on their own.
const ACTIONS = Object.freeze({
  deferred: { op: 'connect', label: '连接', interactive: true },
  offline: { op: 'reconnect', label: '重连', interactive: false },
  stopped: { op: 'reconnect', label: '重连', interactive: false },
  'needs-pairing': { op: 'pair', label: '重新配对', interactive: true },
  // A remote runtime is updated on that machine. Only recheck it here.
  'needs-upgrade': { op: 'reconnect', label: '更新后重连', interactive: true },
});

const ID = /^[A-Za-z0-9_-]{1,64}$/;
const text = (v, max = 400) => (typeof v === 'string' ? v.slice(0, max) : '');
const count = (v, dflt) => (Number.isInteger(v) && v >= 0 ? v : dflt);

// One host from the shell. A state this page does not know becomes 「状态未知」,
// keeping the host and its snapshot instead of making it disappear (L5).
export function cleanShellHost(raw) {
  if (!raw || typeof raw !== 'object' || typeof raw.id !== 'string' || !ID.test(raw.id)) return null;
  const state = typeof raw.state === 'string' && raw.state ? (STATES.has(raw.state) ? raw.state : HOST_STATE.unknown) : null;
  if (!state) return null;
  return {
    id: raw.id,
    name: text(raw.name, 120) || raw.id,
    kind: raw.kind === 'remote' ? 'remote' : 'local',
    state,
    message: text(raw.message),
    attempt: count(raw.attempt, 0),
    max: Math.max(1, count(raw.max, 3)),
    address: text(raw.address, 200),
    // N1: the shell's real browser-egress switch. Absent (an older shell) is
    // "not confirmed", and a dev machine's localhost is then not opened in the
    // page's browser (see host-egress-model.js).
    ...(typeof raw.browserViaDevMachine === 'boolean' ? { browserViaDevMachine: raw.browserViaDevMachine } : {}),
  };
}

export function cleanShellHosts(list) {
  if (!Array.isArray(list)) return null;
  const seen = new Set();
  const out = [];
  for (const raw of list) {
    const host = cleanShellHost(raw);
    if (host && !seen.has(host.id)) { seen.add(host.id); out.push(host); }
  }
  return out;
}

// The router's entries, as `HostDirectory` cleans them (id, name, kind, state,
// capabilities). Passed in already cleaned.
//
// `shell` is null in a plain browser. `pageHost` is the daemon that served the
// page: it needs no route, so it is online whenever the shell says so.
export function mergeHosts({ shell, router, pageHost }) {
  const routed = new Map((router || []).map((entry) => [entry.id, entry]));
  const views = [];
  const push = (base, entry) => {
    const isPage = base.id === pageHost;
    let state = base.state;
    // The shell has the connection up, but the router has not registered the
    // route yet (or lost it): the host cannot serve a request, so it is still
    // connecting. The page's own daemon is reached directly.
    if (state === HOST_STATE.online && !isPage && !(entry && entry.state === 'online')) state = HOST_STATE.connecting;
    views.push({
      ...base,
      state,
      online: state === HOST_STATE.online,
      // Only the shell can connect, reconnect or pair; a plain browser has no one to ask.
      action: shell && ACTIONS[state] ? { ...ACTIONS[state] } : null,
      capabilities: entry?.capabilities || [],
    });
  };
  if (shell) {
    for (const host of shell) push(host, routed.get(host.id));
    for (const entry of router || []) {
      if (!shell.some((h) => h.id === entry.id)) push(fromRouter(entry), entry);
    }
  } else {
    // No shell: the only local daemon a page can have is the one that served it,
    // so a router entry of kind local under another id is that same daemon.
    for (const entry of router || []) {
      if (entry.kind === 'local' && entry.id !== pageHost) continue;
      push(fromRouter(entry), entry);
    }
  }
  if (!views.some((v) => v.id === pageHost)) {
    // The daemon serving the page is always a host, listed first.
    views.unshift({
      id: pageHost, name: '本地', kind: 'local', state: HOST_STATE.online, message: '', attempt: 0, max: 3, address: '',
      online: true, action: null, capabilities: [],
    });
  }
  return views;
}

function fromRouter(entry) {
  return {
    id: entry.id,
    name: entry.name,
    kind: entry.kind,
    state: entry.state === 'online' ? HOST_STATE.online : HOST_STATE.offline,
    message: '',
    attempt: 0,
    max: 3,
    address: '',
  };
}

// The directory `HostClient` routes by: only id, name, kind and whether the
// route is up.
export function directoryOf(views) {
  return views.map((v) => ({
    id: v.id, name: v.name, kind: v.kind, state: v.online ? 'online' : 'offline',
    capabilities: v.capabilities,
  }));
}

function sameCaps(a = [], b = []) {
  const sa = new Set(a);
  const sb = new Set(b);
  return sa.size === sb.size && [...sa].every((c) => sb.has(c));
}

// A change worth a redraw: same hosts, same order, same visible facts.
export function sameViews(a, b) {
  if (a.length !== b.length) return false;
  return a.every((x, i) => {
    const y = b[i];
    return x.id === y.id && x.name === y.name && x.kind === y.kind && x.state === y.state && x.message === y.message
      && x.attempt === y.attempt && x.max === y.max && x.browserViaDevMachine === y.browserViaDevMachine
      && (!(x.online && y.online) || sameCaps(x.capabilities, y.capabilities));
  });
}

// "连接中断（重连 1/3）", "重连已停止（3/3）", "需重新配对"
export function stateText(view) {
  const label = HOST_STATE_LABEL[view.state] || view.state;
  if (view.state === HOST_STATE.offline && view.attempt > 0) return `${label}（重连 ${view.attempt}/${view.max}）`;
  if (view.state === HOST_STATE.stopped) return `${label}（${view.max}/${view.max}）`;
  return label;
}

// The one line a host gets in the sidebar and in menus.
export function statusLine(view) {
  return `${view.name} · ${stateText(view)}`;
}

// The status bar item for all hosts: how many remote machines are up, or the
// worst thing that needs the user.
export function summarize(views) {
  const remote = views.filter((v) => v.kind === 'remote');
  const total = remote.length;
  if (!total) return null;
  const online = remote.filter((v) => v.online).length;
  const needs = remote.filter((v) => v.state === HOST_STATE.needsPairing || v.state === HOST_STATE.needsUpgrade || v.state === HOST_STATE.stopped || v.state === HOST_STATE.deferred);
  const connecting = remote.some((v) => v.state === HOST_STATE.connecting || (v.state === HOST_STATE.offline && v.attempt > 0));
  const tone = online === total ? 'ok' : connecting ? 'busy' : needs.length ? 'warn' : 'down';
  const label = online === total ? `${total} 台远程` : `远程 ${online}/${total}`;
  return { total, online, tone, label };
}

// ---------- catalog snapshots ----------

// What an offline host still shows: its projects and workspaces as last read.
// The snapshot is display data only; nothing is replayed from it.
export const CATALOG_VERSION = 1;

const cleanIds = (v) => (Array.isArray(v) ? v.filter((x) => typeof x === 'string' && x !== '') : []);

export function cleanProjectLayout(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const groups = Array.isArray(raw.groups)
    ? raw.groups.filter((g) => g && typeof g === 'object').map((g) => ({
        ...(typeof g.id === 'string' ? { id: g.id } : {}),
        ...(typeof g.name === 'string' ? { name: g.name } : {}),
        projects: cleanIds(g.projects),
      }))
    : [];
  return {
    groups,
    pinnedProjects: cleanIds(raw.pinnedProjects),
    pinnedWorkspaces: cleanIds(raw.pinnedWorkspaces),
  };
}

export function makeCatalog(hostID, projects, workspaces, fetchedAt = Date.now(), projectLayout = null) {
  const cleanLayout = cleanProjectLayout(projectLayout);
  return {
    v: CATALOG_VERSION, hostID, fetchedAt, projects, workspaces,
    ...(cleanLayout ? { projectLayout: cleanLayout } : {}),
  };
}

const rowOk = (row) => !!row && typeof row === 'object' && typeof row.id === 'string' && row.id !== '';

export function parseCatalog(value, hostID) {
  if (!value || typeof value !== 'object' || value.v !== CATALOG_VERSION || value.hostID !== hostID) return null;
  if (!Array.isArray(value.projects) || !Array.isArray(value.workspaces)) return null;
  const projects = value.projects.filter(rowOk);
  const workspaces = value.workspaces.filter(rowOk).filter((w) => Array.isArray(w.roots));
  const cleanLayout = cleanProjectLayout(value.projectLayout);
  return {
    hostID, fetchedAt: Number.isFinite(value.fetchedAt) ? value.fetchedAt : 0, projects, workspaces,
    ...(cleanLayout ? { projectLayout: cleanLayout } : {}),
  };
}

export function ageText(fetchedAt, now = Date.now()) {
  if (!fetchedAt) return '';
  const s = Math.max(0, Math.round((now - fetchedAt) / 1000));
  if (s < 60) return '刚刚';
  const m = Math.round(s / 60);
  if (m < 60) return `${m} 分钟前`;
  const hrs = Math.round(m / 60);
  if (hrs < 48) return `${hrs} 小时前`;
  return `${Math.round(hrs / 24)} 天前`;
}

// ---------- which workspace opens first ----------

// The page opens the workspace the user was last in, on the host it belongs to,
// even when that host is not up yet: the cached projects and layout show at
// once and the terminal area says the state is unknown until the host
// connects. `last` is `{hostID, wsID}` as remembered. Without a remembered
// workspace that can be shown, the first usable host in order opens its own
// first workspace; a host that is not up is never replaced by another one for
// a remembered workspace, it is waited for (`waiting`).
export function startupTarget({ last, views, catalogs, pageHost }) {
  const has = (hostID, wsID) => !!catalogs.get(hostID)?.workspaces?.some((w) => w.id === wsID);
  if (last?.hostID && last?.wsID && views.some((v) => v.id === last.hostID)) {
    if (has(last.hostID, last.wsID)) return { hostID: last.hostID, wsID: last.wsID, waiting: false };
  }
  const order = [pageHost, ...views.map((v) => v.id).filter((id) => id !== pageHost)];
  for (const hostID of order) {
    const view = views.find((v) => v.id === hostID);
    const first = catalogs.get(hostID)?.workspaces?.[0];
    if (view?.online && first) {
      // A remembered workspace on a host that has no cached catalog yet is
      // opened when that host's list arrives, if the user has not moved on.
      const waiting = !!(last?.hostID && last.hostID !== hostID && views.some((v) => v.id === last.hostID));
      return { hostID, wsID: first.id, waiting };
    }
  }
  return null;
}
