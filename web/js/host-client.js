// Host-bound client for every page request (U133/D41 P0).
//
// A client is bound to one immutable host id and is the only place in web/js
// that touches a network primitive: fetch, WebSocket, EventSource and
// XMLHttpRequest. The page's own daemon (`self`, or the Mac shell's stable
// host UUID) keeps the existing leaf paths byte for byte, so a single-host
// page sends exactly the URLs it always sent. Another host the local serve has
// registered maps `/api/<rest>` to `/api/hosts/<id>/<rest>`.
//
// Nothing falls back: an unknown host is `host_unknown`, an offline one is
// `host_offline`, and neither is ever redirected to the local daemon or to
// `location.host`. Only a bound client may use a bare resource id; maps and
// events elsewhere carry the host (HostScopedMap, resourceKey, workspaceKey).
//
// The module reads `globalThis` lazily and imports no DOM module, so
// `node --test` can drive it.

export const SELF_HOST = 'self';
export const HOST_UNKNOWN = 'host_unknown';
export const HOST_OFFLINE = 'host_offline';
export const HOST_MISSING = 'host_missing';
export const HOST_UNREACHABLE = 'host_unreachable';

const SEP = '\u0000';
const HOST_ID = /^[A-Za-z0-9_-]{1,64}$/;
const API_ROOT = '/api/';
const API_HOSTS_END = API_ROOT.length + 5;
const ROUTE_LEAF = Object.freeze({ leaf: true });
const ROUTE_REMOTE = Object.freeze({ leaf: false });
const APPROVAL_RE = /^\/api\/agent-approvals\/([A-Za-z0-9_-]{1,128})\/(approve|reject)$/;

// Lightweight hooks registered by page-key.js so host-client.js stays free of
// circular imports while attaching X-Loom-Session on every /api/ fetch and
// ?mk= on EventSource URLs.
let pageKeyHeadersFn = null;
export function setPageKeyHeaders(fn) { pageKeyHeadersFn = typeof fn === 'function' ? fn : null; }
let mediaURLFn = null;
export function setMediaURL(fn) { mediaURLFn = typeof fn === 'function' ? fn : null; }

function hasHeader(headers, name) {
  const target = name.toLowerCase();
  if (!headers) return false;
  if (typeof Headers !== 'undefined' && headers instanceof Headers) return headers.has(name);
  if (Array.isArray(headers)) return headers.some(([k]) => typeof k === 'string' && k.toLowerCase() === target);
  if (typeof headers === 'object') return Object.keys(headers).some((k) => k.toLowerCase() === target);
  return false;
}

function mergePageKeyHeaders(headers) {
  const extra = pageKeyHeadersFn?.();
  if (!extra || typeof extra !== 'object') return headers;
  const missing = Object.entries(extra).filter(([k, v]) => v !== undefined && v !== null && v !== '' && !hasHeader(headers, k));
  if (!missing.length) return headers;
  if (typeof Headers !== 'undefined' && headers instanceof Headers) {
    const next = new Headers(headers);
    for (const [k, v] of missing) next.set(k, v);
    return next;
  }
  if (Array.isArray(headers)) return [...headers, ...missing];
  const next = headers && typeof headers === 'object' ? { ...headers } : {};
  for (const [k, v] of missing) next[k] = v;
  return next;
}

function withPageKeyInit(init) {
  const nextHeaders = mergePageKeyHeaders(init?.headers);
  if (nextHeaders === init?.headers) return init;
  return init ? { ...init, headers: nextHeaders } : { headers: nextHeaders };
}

// A page-local computation worker, independent of terminal host routing.
// Keep the only Worker constructor here and use the page's content URLs.
// Inject util.asset to keep this module independent of DOM helpers. Module
// workers receive dependency URLs separately; no host API/resource URL is accepted.
export function createTerminalSearchWorker(asset) {
  return new globalThis.Worker(asset('/js/termsrch-worker.js'),
    { type: 'module', name: 'terminal-search' });
}

export class ApiError extends Error {
  // `remoteHost` is the router's `X-Loom-Remote-Host` response header: a 401
  // carrying this host's own id came from that dev machine; a 401 without it
  // is the local router refusing the page's token (R4).
  constructor(status, message, body, request = '', remoteHost = null) {
    super(message); this.name = 'ApiError'; this.status = status; this.body = body; this.remoteHost = remoteHost;
    this.request = request;
    this.detail = typeof body?.detail === 'string' && body.detail ? body.detail : request;
    this.code = typeof body?.code === 'string' ? body.code : '';
  }
}

// A routing failure. It is an ApiError, so callers that read `.status` and
// `.body` keep working, but it names the host and carries a stable code: an
// unknown host is not a business 404.
export class HostError extends ApiError {
  constructor(code, message, hostID, status = 0) {
    super(status, message, { hostID, code, message });
    this.name = 'HostError';
    this.code = code;
    this.hostID = hostID;
  }
}

export const isHostID = (value) => typeof value === 'string' && HOST_ID.test(value);

// Accepts a host id or a `{hostID}` ref. An absent identity is host_missing;
// nothing is guessed.
export function hostOf(ref) {
  const id = typeof ref === 'string' ? ref : ref && typeof ref === 'object' ? ref.hostID : undefined;
  if (typeof id === 'string' && isHostID(id)) return id;
  throw new HostError(HOST_MISSING, id === undefined ? '缺少宿主标识' : `宿主标识无效：${String(id)}`, String(id ?? ''), 400);
}

// ---------- composite identity ----------

// Host ids are UUIDs written lowercased by the shell and the desktop registry
// (`internal/desktop/register.go`); a page may still meet an upper-case one in
// a hand-written focus request or an older saved value. Every comparison uses
// this one normalized form.
export const normHostID = (id) => String(id || '').toLowerCase();
export const sameHostID = (a, b) => normHostID(a) === normHostID(b);

export const workspaceRef = (hostID, wsID) => Object.freeze({ hostID: hostOf(hostID), wsID: String(wsID || '') });
export const sameWorkspace = (a, b) => !!a && !!b && a.hostID === b.hostID && a.wsID === b.wsID;

export const resourceKey = (hostID, kind, id) => `${hostOf(hostID)}${SEP}${String(kind || '')}${SEP}${String(id || '')}`;
export const workspaceKey = (hostID, wsID) => `${hostOf(hostID)}${SEP}${String(wsID || '')}`;

// ---------- host directory ----------

function cleanEntry(raw) {
  if (!raw || typeof raw !== 'object' || !isHostID(raw.id)) return null;
  return {
    id: raw.id,
    name: typeof raw.name === 'string' && raw.name ? raw.name : raw.id,
    kind: raw.kind === 'remote' ? 'remote' : 'local',
    state: raw.state === 'offline' ? 'offline' : 'online',
    capabilities: Array.isArray(raw.capabilities) ? raw.capabilities.filter((x) => typeof x === 'string') : [],
  };
}

export class HostDirectory {
  constructor(list = []) {
    this._byId = new Map();
    for (const item of Array.isArray(list) ? list : []) {
      const entry = cleanEntry(item);
      if (entry && !this._byId.has(entry.id)) this._byId.set(entry.id, entry);
    }
  }
  get(id) { return this._byId.get(id) || null; }
  has(id) { return this._byId.has(id); }
  list() { return [...this._byId.values()]; }
}

const localEntry = (id) => ({ id, name: id === SELF_HOST ? '当前服务端' : id, kind: 'local', state: 'online', capabilities: [] });

// The page's own daemon. The Mac shell injects its stable host UUID before any
// page script; a direct browser page is `self` (the server it was loaded from,
// not the machine the browser runs on).
let pageHost = (() => {
  const id = globalThis.window?.loomNative?.hostID;
  return isHostID(id) ? id : SELF_HOST;
})();
let directory = new HostDirectory([localEntry(pageHost)]);
let active = pageHost;
const clients = new Map();

export const pageHostID = () => pageHost;
// The origin that serves this page. Host-client is the only module allowed to
// read `location`.
export const pageOrigin = () => (typeof globalThis.location?.origin === 'string' ? globalThis.location.origin : '');
export const activeHostID = () => active;
export const hostDirectory = () => directory;

// The directory always contains the page's own daemon. `/api/hosts` entries
// (local serve) add the other registered hosts.
export function setHostDirectory(list) {
  const next = new HostDirectory(list);
  directory = next.has(pageHost) ? next : new HostDirectory([localEntry(pageHost), ...next.list()]);
  return directory;
}

// Boot and tests only: the identity of the daemon serving this page.
export function setPageHost(id) {
  const next = hostOf(id);
  if (active === pageHost) active = next;
  pageHost = next;
  directory = new HostDirectory([localEntry(next), ...directory.list().filter((h) => h.id !== next)]);
  return pageHost;
}

// The host whose workspace the page currently shows. A host that is not in the
// directory is refused; an offline one is allowed so the page can say so.
export function setActiveHost(id) {
  const next = hostOf(id);
  if (!directory.has(next)) throw new HostError(HOST_UNKNOWN, `未知宿主：${next}；重新读取远程目录后再试`, next, 404);
  active = next;
  return active;
}

// An immutable client for one host. Routing is decided per call from the
// current directory, never from a "current host".
export function client(hostRef) {
  if (typeof hostRef === 'string') {
    const cached = clients.get(hostRef);
    if (cached) return cached;
  }
  const id = hostOf(hostRef);
  let c = clients.get(id);
  if (!c) { c = new HostClient(id); clients.set(id, c); }
  return c;
}
export const clientFor = client;
export const activeClient = () => client(active);

// ---------- host-scoped collections ----------

// A Map keyed by the current host. Call sites keep bare resource ids: two hosts
// may return the same terminal id, agent run, browser tab or absolute path
// without colliding, and every read, write, iteration and `clear()` sees only
// the selected host's entries. `bound(hostID)` is the explicit view for work
// that started under another host and finishes after the page moved.
const EMPTY = new Map();
export class HostScopedMap {
  constructor(host = activeHostID, entries = null, byHost = new Map(), boundCache = new Map()) {
    this._hostFn = typeof host === 'function' ? host : null;
    this._hostId = this._hostFn ? null : host;
    this._byHost = byHost;
    this._bound = boundCache;
    if (entries) for (const [k, v] of entries) this.set(k, v);
  }
  _read() { return this._byHost.get(this._hostFn ? this._hostFn() : this._hostId) || EMPTY; }
  _write() {
    const id = this._hostFn ? this._hostFn() : this._hostId;
    let m = this._byHost.get(id);
    if (!m) { m = new Map(); this._byHost.set(id, m); }
    return m;
  }
  get size() { return this._read().size; }
  get(key) { return this._read().get(key); }
  has(key) { return this._read().has(key); }
  set(key, value) { this._write().set(key, value); return this; }
  delete(key) { return this._read().delete(key); }
  clear() { this._read().clear(); }
  keys() { return this._read().keys(); }
  values() { return this._read().values(); }
  entries() { return this._read().entries(); }
  forEach(fn, thisArg) { this._read().forEach((v, k) => fn.call(thisArg, v, k, this)); }
  [Symbol.iterator]() { return this._read().entries(); }
  bound(hostID) {
    if (typeof hostID === 'string') {
      const cached = this._bound.get(hostID);
      if (cached) return cached;
    }
    const id = hostOf(hostID);
    let view = this._bound.get(id);
    if (!view) {
      view = new HostScopedMap(id, null, this._byHost, this._bound);
      this._bound.set(id, view);
    }
    return view;
  }
  hosts() { return [...this._byHost.keys()]; }
}

export class HostScopedSet {
  constructor(host = activeHostID, values = null, byHost = new Map(), boundCache = new Map()) {
    this._hostFn = typeof host === 'function' ? host : null;
    this._hostId = this._hostFn ? null : host;
    this._byHost = byHost;
    this._bound = boundCache;
    if (values) for (const v of values) this.add(v);
  }
  _read() { return this._byHost.get(this._hostFn ? this._hostFn() : this._hostId) || EMPTY; }
  _write() {
    const id = this._hostFn ? this._hostFn() : this._hostId;
    let s = this._byHost.get(id);
    if (!s) { s = new Set(); this._byHost.set(id, s); }
    return s;
  }
  get size() { return this._read().size; }
  has(key) { return this._read().has(key); }
  add(key) { this._write().add(key); return this; }
  delete(key) { return this._read().delete(key); }
  clear() { this._read().clear(); }
  values() { return this._read().keys(); }
  keys() { return this._read().keys(); }
  [Symbol.iterator]() { return this._read().keys(); }
  bound(hostID) {
    if (typeof hostID === 'string') {
      const cached = this._bound.get(hostID);
      if (cached) return cached;
    }
    const id = hostOf(hostID);
    let view = this._bound.get(id);
    if (!view) {
      view = new HostScopedSet(id, null, this._byHost, this._bound);
      this._bound.set(id, view);
    }
    return view;
  }
  hosts() { return [...this._byHost.keys()]; }
}

// ---------- client ----------

export class HostClient {
  constructor(hostID) {
    this.hostID = hostOf(hostID);
  }

  // `{leaf}` for the page's own daemon (and any local entry the directory
  // names); a remote host must be known and online. Throws, never guesses.
  get route() {
    const id = this.hostID;
    if (id === pageHost) return ROUTE_LEAF;
    const entry = directory.get(id);
    if (!entry) throw new HostError(HOST_UNKNOWN, `未知宿主：${id}；重新读取远程目录后再试`, id, 404);
    if (entry.kind === 'local') return ROUTE_LEAF;
    if (entry.state === 'offline') throw new HostError(HOST_OFFLINE, `宿主离线：${entry.name}；在侧栏该宿主行点「重连」`, id, 503);
    return ROUTE_REMOTE;
  }
  get leaf() { return this.route.leaf; }

  _validateLeaf(leaf) {
    if (typeof leaf !== 'string' || !leaf.startsWith(API_ROOT)) {
      throw new HostError(HOST_MISSING, `只接受 /api/ 路径：${String(leaf)}`, this.hostID, 400);
    }
    // Browser URL resolution strips ASCII controls (TAB/CR/LF) and normalizes
    // dot segments and backslashes; /api/x/.\t./hosts would otherwise become
    // /api/hosts after normalization. Validate the raw and once-decoded path
    // (not query values); %252e decodes to the literal %2e, not a dot segment.
    const queryAt = leaf.search(/[?#]/);
    const pathname = queryAt >= 0 ? leaf.slice(0, queryAt) : leaf;
    let decodedPath;
    try { decodedPath = decodeURIComponent(pathname); } catch { decodedPath = null; }
    const unsafePath = (p) => /[\x00-\x1f\x7f]/.test(p) || /\\/.test(p) || /(?:^|\/)\.\.?(?:\/|$)/.test(p);
    if (decodedPath === null || unsafePath(pathname) || unsafePath(decodedPath)) {
      throw new HostError(HOST_MISSING, `非法路径：${String(leaf)}`, this.hostID, 400);
    }
    if (leaf.startsWith('hosts', API_ROOT.length)) {
      const ch = leaf.length === API_HOSTS_END ? 0 : leaf.charCodeAt(API_HOSTS_END);
      if (ch === 0 || ch === 47 || ch === 63 || ch === 35) { // end, '/', '?', '#'
        throw new HostError(HOST_MISSING, '宿主登记路由不能通过宿主客户端访问', this.hostID, 400);
      }
    }
    return leaf;
  }

  // The URL path for an `/api/...` leaf path on this host. The daemon's own
  // host registry (`/api/hosts…`) is never reachable through a host client.
  path(leaf) {
    const { leaf: leafRoute } = this.route;
    const direct = this._validateLeaf(leaf);
    if (leafRoute) return direct;
    const rest = direct.slice(API_ROOT.length - 1); // keeps the leading slash
    return `/api/hosts/${this.hostID}${rest}`;
  }

  // The leaf URL of a resource on this host, never prefixed. Native messages
  // name the host separately (`hostID`) and the shell routes by it; it expects
  // `/api/image`/`/api/artifact`, not a router path. The same validation as
  // `path()` applies (only an `/api/` resource, never the host registry).
  leafPath(leaf) {
    // The same routing decision as `path()`: an unknown or offline host must
    // fail here, not be handed to the shell and time out after 8 s (N9).
    this.route;
    return this._validateLeaf(leaf);
  }

  // A failed routing decision rejects like any other failed request.
  fetch(leaf, init) {
    let url;
    try { url = this.path(leaf); } catch (e) { return Promise.reject(Object.assign(e, { notSent: true })); }
    if (init?.method === 'POST') {
      const native = globalThis.window?.webkit?.messageHandlers?.loomApproval;
      const approval = native ? APPROVAL_RE.exec(leaf) : null;
      if (approval) {
        const signal = init.signal;
        if (signal?.aborted) return Promise.reject(new DOMException('Aborted', 'AbortError'));
        // WebKit binds the reply to this message/document. The native handler
        // validates the actual main-frame origin and resolves this exact host;
        // no HTTP-token-derived session can enter that channel.
        return new Promise((resolve, reject) => {
          let settled = false;
          const onAbort = () => {
            if (settled) return;
            settled = true;
            signal?.removeEventListener?.('abort', onAbort);
            reject(new DOMException('Aborted', 'AbortError'));
          };
          const cleanup = () => signal?.removeEventListener?.('abort', onAbort);
          signal?.addEventListener?.('abort', onAbort, { once: true });
          Promise.resolve().then(() => {
            if (settled) return;
            return native.postMessage({ hostID: this.hostID, approvalID: approval[1], action: approval[2] });
          }).then((reply) => {
            if (settled) return;
            settled = true;
            cleanup();
            try {
              if (!Number.isInteger(reply?.status) || reply.status < 200 || reply.status > 599 || typeof reply.text !== 'string') {
                reject(new HostError(HOST_UNREACHABLE, '原生审批响应无效，请回读审批状态', this.hostID, 502));
                return;
              }
              resolve(new Response(reply.text, { status: reply.status, headers: { 'Content-Type': 'application/json', ...(reply.status === 401 ? { 'X-Loom-Remote-Host': this.hostID } : {}) } }));
            } catch (error) { reject(error); }
          }, (error) => {
            if (settled) return;
            settled = true;
            cleanup();
            reject(error);
          });
        });
      }
    }
    return globalThis.fetch(url, withPageKeyInit(init));
  }

  // fetchRouted fetches a URL this client already produced with path(): the
  // page's own /api/... or this host's /api/hosts/<id>/... route. A URL of
  // another host, the host registry, or a hand-built one is rejected, never
  // redirected. Used for resources whose URL is an <img> source as well.
  fetchRouted(url, init) {
    const isLeaf = this.leaf;
    const prefix = isLeaf ? API_ROOT : `/api/hosts/${this.hostID}/`;
    if (typeof url !== 'string' || !url.startsWith(prefix) || (isLeaf && url.startsWith('/api/hosts'))) {
      return Promise.reject(new HostError(HOST_MISSING, `不是这个宿主的资源：${String(url)}`, this.hostID, 400));
    }
    return globalThis.fetch(url, withPageKeyInit(init));
  }

  wsUrl(leaf) {
    const path = this.path(leaf);
    const loc = globalThis.location;
    if (!loc?.host) throw new HostError(HOST_MISSING, '页面没有可用的服务端地址', this.hostID, 0);
    return `${loc.protocol === 'https:' ? 'wss' : 'ws'}://${loc.host}${path}`;
  }

  // `Impl` is a test seam for the socket constructor.
  openSocket(leaf, Impl = globalThis.WebSocket) { return new Impl(this.wsUrl(leaf)); }
  openEventSource(leaf) {
    const url = this.path(leaf);
    return new globalThis.EventSource(mediaURLFn ? mediaURLFn(url) : url);
  }

  // An opened XMLHttpRequest, kept for upload progress and cancel.
  openXHR(method, leaf) {
    const url = this.path(leaf);
    const xhr = new globalThis.XMLHttpRequest();
    xhr.open(method, url);
    return xhr;
  }
}

// A path made absolute against the page, for the native shell (drag-out, Quick
// Look). The path already carries its host route.
export function absoluteURL(path) {
  if (typeof globalThis.location?.href !== 'string') throw new HostError(HOST_MISSING, '没有页面地址，无法生成绝对地址', '', 400);
  return new URL(path, globalThis.location.href).href;
}

// ---------- discovery ----------

// A local serve answers `/api/hosts` with its registry; any other daemon
// returns 404 and the page is its own single host. This is the only request
// outside a bound client's path: it asks the page's own daemon who else exists.
// The page reads it once at start and then through hosts.js. A failed read is an
// error, not "no other hosts": the caller keeps the directory it has.
export async function discoverHosts() {
  const response = await globalThis.fetch('/api/hosts', withPageKeyInit({ method: 'GET', credentials: 'same-origin', headers: { Accept: 'application/json' } }));
  if (response.status === 404) return [];
  if (!response.ok) throw new HostError(HOST_UNREACHABLE, `读取宿主目录失败（HTTP ${response.status}）`, '', response.status);
  const list = await response.json();
  if (!Array.isArray(list)) throw new HostError(HOST_UNREACHABLE, '宿主目录格式不对', '', 502);
  return list;
}
