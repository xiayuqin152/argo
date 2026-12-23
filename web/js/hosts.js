// Every host the page can show, and what each one has (U133/D41 P2).
//
// The sidebar lists the projects of all hosts at once, so a host that is not the
// focused one still needs its projects and workspaces: this module keeps one
// catalog per host. The focused host's lists stay in `app.projects` /
// `app.workspaces` (main.js reads and writes them as it always did) and are
// copied here whenever they are read, so leaving a host does not blank it.
// A catalog is also saved in localStorage: a host that is down, or one that has
// not connected yet at startup, still shows its projects with their age.
//
// Host state comes from the Mac shell (`loom:native` "hosts") and the router
// (`GET /api/hosts`, only from a daemon whose health says `desktop.router`: an
// ordinary serve is never asked); see hosts-model.js. A host's catalog is read when the host
// becomes usable and then every 30 s while the page is visible. Reads follow
// U049: three failures stop the automatic reads of that host until it
// reconnects or the user asks again. Nothing is read from, or written to, a host
// that is not up, and nothing falls back to another host.
import { bus, store } from './util.js';
import { apiFor } from './api.js';
import { post, inNativeShell } from './bridge.js';
import { activeHostID, discoverHosts, HostDirectory, pageHostID, setHostDirectory } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { setHostGate } from './link.js';
import { markAuthFailed } from './host-auth.js';
import { forgetHostStorage } from './native-layout.js';
import { ReconnectCycle } from './reconnect-policy.js';
import {
  cleanProjectLayout, cleanShellHosts, directoryOf, makeCatalog, mergeHosts, parseCatalog, sameViews,
} from './hosts-model.js';

const CATALOG_KEY = 'loom.hostCatalog';
export const FOCUS_KEY = 'loom.focus';
const CATALOG_REFRESH_MS = 30000;

let shell = null; // cleaned shell hosts, or null in a plain browser
let router = []; // cleaned router entries
let routerOn = false; // the page's daemon says it is the desktop router
let views = [];
let started = false;
const catalogs = new Map(); // hostID -> {hostID, projects, workspaces, fetchedAt}
const issues = new Map(); // hostID -> {message, exhausted}
const cycles = new Map(); // hostID -> ReconnectCycle for catalog reads
const loading = new Map(); // hostID -> read sequence in flight
const timers = new Map(); // hostID -> retry timer
let sequence = 0;

const cycleOf = (id) => {
  let c = cycles.get(id);
  if (!c) { c = new ReconnectCycle(); cycles.set(id, c); }
  return c;
};

export const hostViews = () => views;
export const hostView = (id) => views.find((v) => v.id === id) || null;
// Remote hosts exist (or did): the page shows host marks and the host list.
export const multiHost = () => views.length > 1;
export const catalogOf = (id) => catalogs.get(id) || null;
export const catalogIssue = (id) => issues.get(id) || null;
export const catalogMap = () => catalogs;

// The workspace the user was last in, and on which host.
export function lastFocus() {
  const v = store.get(FOCUS_KEY, null);
  return v && typeof v.hostID === 'string' && typeof v.wsID === 'string' ? v : null;
}
export const rememberFocus = (hostID, wsID) => { if (hostID && wsID) store.set(FOCUS_KEY, { hostID, wsID }); };

function readSnapshot(id) {
  const raw = store.get(storageSlot(CATALOG_KEY, id), null);
  return parseCatalog(raw, id);
}
function saveSnapshot(c) {
  store.set(storageSlot(CATALOG_KEY, c.hostID), makeCatalog(c.hostID, c.projects, c.workspaces, c.fetchedAt, c.projectLayout));
}

const stamp = (rows, hostID) => rows.map((row) => ({ ...row, hostID }));

const stripHostStamp = (rows) => rows.map((row) => {
  if (!row || typeof row !== 'object' || !('hostID' in row)) return row;
  const { hostID: _ignored, ...rest } = row;
  return rest;
});

// The focused host's lists, as main.js has just read or changed them.
// `fetchedAt` is when they were actually read: leaving a host must not make its
// cache look fresh (L3). A re-save on the way out also must not clear a read
// issue the host may still have.
export function noteCatalog(hostID, projects, workspaces, { persist = true, fetchedAt = Date.now(), clearIssue = true, projectLayout } = {}) {
  const prev = catalogs.get(hostID);
  const nextLayout = cleanProjectLayout(projectLayout) ?? prev?.projectLayout ?? null;
  const hadIssue = clearIssue && issues.has(hostID);
  if (prev && !hadIssue
    && JSON.stringify(stripHostStamp(prev.projects)) === JSON.stringify(stripHostStamp(projects))
    && JSON.stringify(stripHostStamp(prev.workspaces)) === JSON.stringify(stripHostStamp(workspaces))
    && JSON.stringify(prev.projectLayout || null) === JSON.stringify(nextLayout)) {
    prev.fetchedAt = fetchedAt;
    return;
  }
  const c = {
    hostID, projects: stamp(projects, hostID), workspaces: stamp(workspaces, hostID), fetchedAt,
    ...(nextLayout ? { projectLayout: nextLayout } : {}),
  };
  catalogs.set(hostID, c);
  if (clearIssue) issues.delete(hostID);
  if (persist) saveSnapshot(c);
  bus.emit('hosts-catalog', hostID);
}

// A project that was just created on a host that is not focused.
export function appendCatalog(hostID, project, workspace) {
  const c = catalogs.get(hostID) || { projects: [], workspaces: [] };
  noteCatalog(hostID, [...c.projects, project], [...c.workspaces, workspace]);
}

// ---------- host list ----------

function applyShell(list) {
  const clean = cleanShellHosts(list);
  if (!clean) return;
  shell = clean;
  rebuild();
  // The shell's list changed (a host connected, dropped, was added): the
  // router learns it a moment later.
  scheduleRouterRead({ reset: true });
}

// Re-reads which hosts the router can route to (also after a focus request, the
// registry may have changed since the last read). A failure is kept and shown
// (status bar and the host menu) instead of passing the old directory off as a
// successful read (L4); the old directory stays usable meanwhile.
let routerIssue = '';
const routerCycle = new ReconnectCycle();
let routerTimer = 0;
let routerInFlight = 0;
let routerSeq = 0;
let routerLastOk = true;
let routerFollowUp = false;
let routerPausedRetry = false;
const isHidden = () => typeof document !== 'undefined' && document.visibilityState === 'hidden';
function clearRouterTimer() {
  if (routerTimer) { clearTimeout(routerTimer); routerTimer = 0; }
}
function hasUnroutedOnlineRemote() {
  if (!shell) return false;
  const pageHost = pageHostID();
  const routed = new Map(router.map((entry) => [entry.id, entry]));
  return shell.some((h) => h.id !== pageHost && h.state === 'online' && routed.get(h.id)?.state !== 'online');
}
export const routerProblem = () => routerIssue;
export async function readRouter({ skipCatalog = null, retry = false } = {}) {
  if (!retry) {
    routerCycle.reset();
    routerPausedRetry = false;
    clearRouterTimer();
  }
  if (retry && routerCycle.isExhausted) return false;
  const my = ++routerSeq;
  routerInFlight++;
  try {
    const list = await discoverHosts();
    if (my === routerSeq) {
      router = new HostDirectory(list).list();
      routerLastOk = true;
      if (routerIssue) { routerIssue = ''; bus.emit('hosts-catalog'); }
    }
    return true;
  } catch (e) {
    if (my === routerSeq) {
      routerLastOk = false;
      routerIssue = e?.message || '读取远程目录失败';
      bus.emit('hosts-catalog');
    }
    return false;
  } finally {
    routerInFlight--;
    rebuild(skipCatalog);
    if (routerInFlight === 0 && routerOn) {
      if (routerFollowUp) {
        routerFollowUp = false;
        routerCycle.reset();
        if (isHidden()) routerPausedRetry = true;
        else scheduleRouterRead({ delay: 120, retry: false });
      } else if (!routerLastOk || hasUnroutedOnlineRemote()) {
        const failure = routerCycle.recordFailure();
        if (!failure.exhausted) {
          if (isHidden()) routerPausedRetry = true;
          else scheduleRouterRead({ delay: failure.delay, retry: true });
        }
      } else {
        routerCycle.reset();
        routerPausedRetry = false;
      }
    }
  }
}
function scheduleRouterRead({ delay = 120, retry = false, reset = false } = {}) {
  if (!routerOn) return;
  if (reset) {
    routerCycle.reset();
    routerPausedRetry = false;
  }
  if (routerInFlight > 0) {
    if (!retry) routerFollowUp = true;
    if (isHidden()) routerPausedRetry = true;
    return;
  }
  if (isHidden()) {
    routerPausedRetry = true;
    return;
  }
  if (routerTimer) {
    if (retry) return;
    clearRouterTimer();
  }
  routerPausedRetry = false;
  routerTimer = setTimeout(() => { routerTimer = 0; void readRouter({ retry }); }, delay);
}

function rebuild(skipCatalog = null) {
  const next = mergeHosts({ shell, router, pageHost: pageHostID() });
  const prev = views;
  const same = sameViews(prev, next);
  views = next;
  setHostDirectory(directoryOf(next));
  // Sockets and loaders of a host that went down wait; ones of a host that came
  // up try again. The link module answers by asking the gate below.
  for (const v of next) {
    const was = prev.find((p) => p.id === v.id);
    if (was && was.online !== v.online) {
      cancelCatalogLoad(v.id);
      if (issues.delete(v.id)) bus.emit('hosts-catalog', v.id);
      bus.emit('link', { hostID: v.id });
    }
  }
  for (const v of next) if (!catalogs.has(v.id)) { const s = readSnapshot(v.id); if (s) catalogs.set(v.id, s); }
  // A host that just became usable starts a new read cycle.
  for (const v of next) {
    const was = prev.find((p) => p.id === v.id);
    if (v.online && (!was || !was.online)) {
      cancelCatalogLoad(v.id);
      issues.delete(v.id);
      cycleOf(v.id).reset();
      if (v.id !== skipCatalog) void loadCatalog(v.id);
    }
  }
  // A host that left the list is gone from memory. Its saved snapshot is only
  // removed when the shell's own list says so: the shell's saved hosts are
  // authoritative, the router list is not (a restarted router forgets routes).
  // Every host that was listed before counts, even one whose catalog was never
  // read (F9 must not depend on a successful catalog load).
  const gone = prev.filter((p) => !next.some((v) => v.id === p.id)).map((p) => p.id);
  const known = new Set([...catalogs.keys(), ...prev.map((p) => p.id)]);
  for (const id of known) {
    if (!next.some((v) => v.id === id)) forget(id, { snapshot: !!shell });
  }
  if (gone.length) bus.emit('hosts-removed', gone);
  if (!same) bus.emit('hosts', views);
}

function cancelCatalogLoad(id) {
  const inflight = loading.get(id);
  if (inflight) {
    loading.delete(id);
    inflight.ctl?.abort?.();
  }
  clearTimeout(timers.get(id));
  timers.delete(id);
}

function forget(id, { snapshot }) {
  cancelCatalogLoad(id);
  catalogs.delete(id); issues.delete(id); cycles.delete(id);
  if (!snapshot) return;
  // F9: the shell's saved-host list no longer has it, so the page's own
  // records for that host (layout, drafts, recents, catalog) go too. A router
  // list that is briefly missing an entry never reaches here.
  forgetHostStorage(id);
  try { localStorage.removeItem(storageSlot(CATALOG_KEY, id)); } catch { /* storage unavailable */ }
}

// ---------- catalogs of hosts that are not focused ----------

export async function loadCatalog(hostID, { manual = false } = {}) {
  if (!manual && typeof document !== 'undefined' && document.visibilityState === 'hidden') return false;
  const view = hostView(hostID);
  if (!view || !view.online || hostID === activeHostID()) return false; // the focused host's lists are main.js's
  const cycle = cycleOf(hostID);
  if (manual) {
    cycle.reset();
    const prev = loading.get(hostID);
    if (prev) { loading.delete(hostID); prev.ctl?.abort?.(); }
  } else {
    if (cycle.isExhausted) return false;
    if (loading.has(hostID)) return false;
  }
  const my = ++sequence;
  const ctl = typeof AbortController === 'function' ? new AbortController() : null;
  loading.set(hostID, { seq: my, ctl });
  clearTimeout(timers.get(hostID)); timers.delete(hostID);
  try {
    const bound = apiFor(hostID);
    const opts = ctl ? { signal: ctl.signal } : undefined;
    const layoutReq = typeof bound.projectLayout === 'function' ? bound.projectLayout(opts).catch(() => undefined) : Promise.resolve(undefined);
    const [projects, workspaces, projectLayout] = await Promise.all([bound.projects(opts), bound.workspaces(opts), layoutReq]);
    if (loading.get(hostID)?.seq !== my || !hostView(hostID)?.online) return false;
    if (!Array.isArray(projects) || !Array.isArray(workspaces)) throw new Error('项目或工作区列表格式异常');
    cycle.reset();
    bus.emit('workspace-list-read', { hostID, workspaces });
    if (hostID !== activeHostID()) noteCatalog(hostID, projects, workspaces, projectLayout ? { projectLayout } : undefined);
    return true;
  } catch (e) {
    if (loading.get(hostID)?.seq !== my || hostID === activeHostID() || !hostView(hostID)?.online) return false;
    // A dev machine that refuses the shell's credential needs pairing again;
    // the row says so even after a reload (the verdict is re-learned here).
    // Only a 401 that carries this host's own id came from that host: a bare
    // 401 is the local router refusing the page's token (R4).
    if (e?.status === 401 && e?.remoteHost === hostID) markAuthFailed(hostID);
    const failure = cycle.recordFailure();
    const message = `读取项目失败：${e?.message || '未知错误'}`;
    issues.set(hostID, { message, exhausted: failure.exhausted, failures: failure.failures, max: failure.max });
    if (!failure.exhausted) {
      timers.set(hostID, setTimeout(() => { timers.delete(hostID); void loadCatalog(hostID); }, failure.delay));
    }
    bus.emit('hosts-catalog', hostID);
    return false;
  } finally {
    if (loading.get(hostID)?.seq === my) loading.delete(hostID);
  }
}

// The user asked this host to try again: a fresh budget.
export function retryCatalog(hostID) { return loadCatalog(hostID, { manual: true }); }

function refreshAll() {
  if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return;
  for (const v of views) if (v.online && v.id !== activeHostID()) void loadCatalog(v.id);
}

// ---------- actions the shell performs ----------

// connect: the first, possibly interactive, attempt of a deferred host;
// reconnect: a new recovery cycle; pair: pairing again; add: pairing a new host.
// A plain browser has no shell to ask.
export function hostAction(op, hostID = '') {
  if (!inNativeShell()) return false;
  if (op === 'reconnect' || op === 'connect') { if (hostID) cycleOf(hostID).reset(); }
  return post({ type: 'hostAction', op, hostID });
}

// ---------- start ----------

// `router`: the page's own daemon is the desktop router (its health says so), so
// the host directory is worth reading; otherwise nothing is requested.
export async function initHosts({ router: isRouter = false, skipCatalog = null } = {}) {
  if (started) return;
  started = true;
  routerOn = !!isRouter;
  setHostGate((id) => shell !== null && id !== pageHostID() && !hostView(id)?.online);
  const initial = typeof window !== 'undefined' ? window.loomNative?.hosts : null;
  if (Array.isArray(initial)) shell = cleanShellHosts(initial);
  if (typeof window !== 'undefined') {
    window.addEventListener('loom:native', (e) => {
      const m = e.detail;
      if (m?.type === 'hosts') applyShell(m.hosts);
      else if (m?.type === 'focusHost' && typeof m.hostID === 'string') bus.emit('focus-host', { hostID: m.hostID, wsID: typeof m.ws === 'string' ? m.ws : null });
      else if (m?.type === 'openSettings') bus.emit('open-settings', typeof m.section === 'string' && m.section ? m.section : undefined);
    });
  }
  rebuild(skipCatalog);
  if (routerOn) await readRouter({ skipCatalog });
  setInterval(refreshAll, CATALOG_REFRESH_MS);
  const onRouterReconnect = ({ manual = false } = {}) => {
    if (!routerOn) return;
    routerCycle.reset();
    clearRouterTimer();
    if (routerInFlight > 0) {
      routerFollowUp = true;
      if (!manual && isHidden()) routerPausedRetry = true;
      return;
    }
    if (!manual && isHidden()) { routerPausedRetry = true; return; }
    routerPausedRetry = false;
    void readRouter();
  };
  bus.on('host', (id) => { if (typeof id === 'string') cancelCatalogLoad(id); });
  bus.on('manual-reconnect', () => onRouterReconnect({ manual: true }));
  bus.on('transport-reconnect', () => onRouterReconnect({ manual: false }));
  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', () => {
      if (document.visibilityState === 'hidden') {
        if (routerTimer) { clearRouterTimer(); routerPausedRetry = true; }
        return;
      }
      routerPausedRetry = false;
      if (!routerCycle.isExhausted && routerInFlight === 0) {
        scheduleRouterRead({ delay: 120, retry: routerCycle.failureCount > 0 });
      }
      refreshAll();
    });
  }
}
