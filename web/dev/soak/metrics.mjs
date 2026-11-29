// Page and process observations for the soak monkey. Everything here is
// read-only: the page is instrumented before its modules load (WebSocket and
// timer ledgers, uncaught error capture), then each sample asks the page for
// one plain-object snapshot.

import fs from 'node:fs';
import http from 'node:http';

// Runs before any app module. Nothing in the application is changed; the
// subclasses only keep exact counts of what is still open or pending.
export const INSTRUMENT = `(() => {
  const W = window;
  const rec = W.__soak = {
    wsOpen: 0, wsTotal: 0, wsByKind: {}, sockets: new Set(),
    timeouts: new Set(), intervals: new Set(), errors: [],
  };
  const capError = (kind, detail) => {
    if (rec.errors.length < 60) rec.errors.push({ kind, detail: String(detail || '').slice(0, 2000), at: Date.now() });
  };
  W.addEventListener('unhandledrejection', (e) => capError('unhandledrejection', e.reason?.stack || e.reason?.message || e.reason));
  W.addEventListener('error', (e) => capError('error', e.error?.stack || e.message));
  const NativeWS = W.WebSocket;
  W.WebSocket = class SoakWebSocket extends NativeWS {
    constructor(url, protocols) {
      super(url, protocols);
      const u = String(url);
      const kind = (u.match(/\\/api\\/([^/?]+)/) || [])[1] || 'other';
      rec.wsOpen++; rec.wsTotal++;
      rec.wsByKind[kind] = (rec.wsByKind[kind] || 0) + 1;
      rec.sockets.add(this);
      this.addEventListener('close', () => {
        rec.wsOpen--; rec.sockets.delete(this);
        rec.wsByKind[kind] = (rec.wsByKind[kind] || 0) - 1;
      });
    }
  };
  // A transport loss as the page sees it: close every socket and let the app
  // run its own reconnect policy.
  W.__soakDropSockets = () => {
    const open = [...rec.sockets];
    for (const ws of open) { try { ws.close(); } catch {} }
    return open.length;
  };
  const st = W.setTimeout.bind(W), ct = W.clearTimeout.bind(W);
  W.setTimeout = (fn, ms, ...a) => {
    if (typeof fn !== 'function') return st(fn, ms, ...a);
    let id;
    const run = (...x) => { rec.timeouts.delete(id); fn(...x); };
    id = st(run, ms, ...a);
    rec.timeouts.add(id);
    return id;
  };
  W.clearTimeout = (id) => { rec.timeouts.delete(id); return ct(id); };
  const si = W.setInterval.bind(W), ci = W.clearInterval.bind(W);
  W.setInterval = (fn, ms, ...a) => {
    if (typeof fn !== 'function') return si(fn, ms, ...a);
    const id = si(fn, ms, ...a);
    rec.intervals.add(id);
    return id;
  };
  W.clearInterval = (id) => { rec.intervals.delete(id); return ci(id); };
})()`;

const SNAPSHOT = `(() => {
  const all = (root, sel) => [...(root || document).querySelectorAll(sel)];
  const nodeCount = () => {
    let n = 0;
    const walker = document.createTreeWalker(document, NodeFilter.SHOW_ALL);
    while (walker.nextNode()) n++;
    return n;
  };
  const byWs = [];
  for (const [ws, list] of __loom.app.agentsByWs || []) {
    for (const a of list || []) byWs.push({ ws, run: a.run, terminal: a.terminal, state: a.state, unread: !!a.unread, leader: !!a.leader });
  }
  const bus = __loom.bus.m instanceof Map ? __loom.bus.m : new Map();
  let busListeners = 0;
  for (const set of bus.values()) busListeners += set.size;
  const visible = (el) => !!el && !el.hidden && el.offsetParent !== null;
  const settings = document.getElementById('settings');
  const wsNotice = document.querySelector('.ws-notice');
  const drawerLoading = all(document, '.pane.agent-session-pane .dr-now').map((e) => e.textContent).filter(Boolean);
  const status = document.getElementById('statusbar')?.innerText?.replace(/\\s+/g, ' ').trim() || '';
  return {
    ws: __loom.app.wsId,
    ctx: __loom.app.ui.ctx,
    ready: document.documentElement.dataset.ready === '1',
    workspaceStatus: typeof __loom.term.workspaceStatus === 'function' ? __loom.term.workspaceStatus() : '',
    wsNotice: wsNotice ? wsNotice.textContent.replace(/\\s+/g, ' ').trim().slice(0, 300) : '',
    status,
    settingsOpen: !!settings && !settings.hidden,
    dialogs: all(document, '.dialog, .palette, .menu, .backdrop').length,
    drawerLoading,
    browserSpin: all(document, '.bw-spin').filter(visible).length,
    browserPanes: all(document, '.pane.bw-pane').length,
    browserTabs: all(document, '.bw-tab').length,
    domNodes: nodeCount(),
    elements: document.getElementsByTagName('*').length,
    attached: {
      sidebar: document.getElementById('sidebar')?.querySelectorAll('*').length || 0,
      center: document.getElementById('center')?.querySelectorAll('*').length || 0,
      statusbar: document.getElementById('statusbar')?.querySelectorAll('*').length || 0,
      overlays: document.getElementById('overlays')?.querySelectorAll('*').length || 0,
      code: document.getElementById('code')?.querySelectorAll('*').length || 0,
    },
    uiAgents: byWs,
    uiTerminals: [...(__loom.app.terms?.keys?.() || [])],
    paneTerms: all(document, '.pane[data-term]').map((e) => e.dataset.term),
    tabTerms: all(document, '.term-tabview .pane[data-term]').map((e) => e.dataset.term),
    internalPaneTerms: __loom.term.allPanes().filter((p) => p.kind === 'terminal').map((p) => p.id),
    layoutTerms: (() => {
      const walk = (n) => !n ? [] : (n.k === 'terminal' ? ['terminal:' + n.id] : n.d ? [...walk(n.a), ...walk(n.b)] : []);
      const out = [];
      for (const c of Object.values(__loom.app.ui.contexts || {})) for (const tab of c.tabs || []) for (const leaf of walk(tab.tree)) out.push(leaf.slice('terminal:'.length));
      return out;
    })(),
    sidebarAgents: all(document, '#sidebar .agent-row[data-id^="agent:"]').map((e) => ({
      ws: e.dataset.ws || '', terminal: e.dataset.id.slice('agent:'.length), selected: e.getAttribute('aria-selected') === 'true',
    })),
    focusedTerm: document.querySelector('.pane.focused[data-term]')?.dataset.term || '',
    xtermLive: __loom.term.termPool?.live?.().length ?? 0,
    xtermPanes: __loom.term.termPool?.panes?.size ?? 0,
    xtermDom: all(document, '.xterm').length,
    panes: __loom.term.allPanes().length,
    agentsMapSize: __loom.app.agents?.size ?? 0,
    wsOpen: __soak.wsOpen,
    wsTotal: __soak.wsTotal,
    wsByKind: { ...__soak.wsByKind },
    timeouts: __soak.timeouts.size,
    intervals: __soak.intervals.size,
    busEvents: bus.size,
    busListeners,
    errors: __soak.errors.slice(-20),
    native: (window.__nativeMessages || []).slice(-40).map((m) => ({ type: m.type, op: m.op, action: m.action, tab: m.tab, url: m.url, query: m.query })),
    heapBytes: (typeof performance !== 'undefined' && performance.memory) ? performance.memory.usedJSHeapSize : null,
    now: Date.now(),
  };
})()`;

export const LIGHT_SNAPSHOT = `(() => {
  const all = (root, sel) => [...(root || document).querySelectorAll(sel)];
  const byWs = [];
  for (const [ws, list] of __loom.app.agentsByWs || []) {
    for (const a of list || []) byWs.push({ ws, run: a.run, terminal: a.terminal, state: a.state, unread: !!a.unread, leader: !!a.leader });
  }
  let nodeCount = 0;
  const walker = document.createTreeWalker(document, NodeFilter.SHOW_ALL);
  while (walker.nextNode()) nodeCount++;
  const visible = (el) => !!el && !el.hidden && el.offsetParent !== null;
  const wsRow = all(document, '.t-row.ws-row').find((x) => x.dataset.ws === __loom.app.wsId);
  const settings = document.getElementById('settings');
  return {
    ws: __loom.app.wsId,
    ctx: __loom.app.ui.ctx,
    ready: document.documentElement.dataset.ready === '1',
    workspaceStatus: typeof __loom.term.workspaceStatus === 'function' ? __loom.term.workspaceStatus() : '',
    wsNotice: document.querySelector('.ws-notice')?.textContent.replace(/\\s+/g, ' ').trim().slice(0, 300) || '',
    status: document.getElementById('statusbar')?.innerText?.replace(/\\s+/g, ' ').trim() || '',
    settingsOpen: !!settings && !settings.hidden,
    dialogs: all(document, '.dialog, .palette, .menu, .backdrop').length,
    drawerLoading: all(document, '.pane.agent-session-pane .dr-now').map((e) => e.textContent).filter(Boolean),
    browserSpin: all(document, '.bw-spin').filter(visible).length,
    browserPanes: all(document, '.pane.bw-pane').length,
    browserTabs: all(document, '.bw-tab').length,
    domNodes: nodeCount,
    wsExpanded: wsRow ? wsRow.getAttribute('aria-expanded') : null,
    uiAgents: byWs,
    uiTerminals: [...(__loom.app.terms?.keys?.() || [])],
    paneTerms: all(document, '.pane[data-term]').map((e) => e.dataset.term),
    tabTerms: all(document, '.term-tabview .pane[data-term]').map((e) => e.dataset.term),
    internalPaneTerms: __loom.term.allPanes().filter((p) => p.kind === 'terminal').map((p) => p.id),
    layoutTerms: (() => {
      const walk = (n) => !n ? [] : (n.k === 'terminal' ? ['terminal:' + n.id] : n.d ? [...walk(n.a), ...walk(n.b)] : []);
      const out = [];
      for (const c of Object.values(__loom.app.ui.contexts || {})) for (const tab of c.tabs || []) for (const leaf of walk(tab.tree)) out.push(leaf.slice('terminal:'.length));
      return out;
    })(),
    sidebarAgents: all(document, '#sidebar .agent-row[data-id^="agent:"]').map((e) => ({
      ws: e.dataset.ws || '', terminal: e.dataset.id.slice('agent:'.length), selected: e.getAttribute('aria-selected') === 'true',
    })),
    focusedTerm: document.querySelector('.pane.focused[data-term]')?.dataset.term || '',
    xtermLive: __loom.term.termPool?.live?.().length ?? 0,
    xtermPanes: __loom.term.termPool?.panes?.size ?? 0,
    panes: __loom.term.allPanes().length,
    agentsMapSize: __loom.app.agents?.size ?? 0,
    wsOpen: __soak.wsOpen,
    wsTotal: __soak.wsTotal,
    wsByKind: { ...__soak.wsByKind },
    busListeners: (() => { let n = 0; for (const set of __loom.bus.m.values()) n += set.size; return n; })(),
    errors: __soak.errors.slice(-20),
    native: (window.__nativeMessages || []).slice(-40).map((m) => ({ type: m.type, op: m.op, action: m.action, tab: m.tab, url: m.url, query: m.query })),
    now: Date.now(),
  };
})()`;

export async function collectPage(page, cdp = null) {
  // A Chromium CDP session gives exact heap and listener counts. WebKit has
  // no CDP; the snapshot's TreeWalker count and timer/WebSocket ledgers are
  // the engine-neutral part.
  let heapBytes = null;
  let domNodes = null;
  let jsListeners = null;
  if (cdp) {
    try { await cdp.send('HeapProfiler.collectGarbage'); } catch { /* not every engine */ }
    try {
      const h = await cdp.send('Runtime.getHeapUsage');
      heapBytes = h.usedSize;
    } catch { /* optional */ }
    try {
      const m = Object.fromEntries((await cdp.send('Performance.getMetrics')).metrics.map((x) => [x.name, x.value]));
      domNodes = m.Nodes ?? null;
      jsListeners = m.JSEventListeners ?? null;
    } catch { /* optional */ }
  }
  const snap = await page.evaluate(SNAPSHOT);
  return {
    ...snap,
    heapBytes: heapBytes ?? snap.heapBytes,
    domNodes: domNodes ?? snap.domNodes,
    jsListeners,
  };
}

export function readProc(pid, name) {
  try { return fs.readFileSync(`/proc/${pid}/${name}`); } catch { return null; }
}

export function rssKb(pid) {
  const s = readProc(pid, 'status')?.toString();
  const m = s && /VmRSS:\s+(\d+) kB/.exec(s);
  return m ? Number(m[1]) : null;
}

export function fdCount(pid) {
  try { return fs.readdirSync(`/proc/${pid}/fd`).length; } catch { return null; }
}

export function alivePid(pid) {
  if (!pid) return false;
  try { process.kill(pid, 0); return true; } catch { return false; }
}

export function debugGet(socketPath, path, timeoutMs = 15000) {
  return new Promise((resolve, reject) => {
    const req = http.get({ socketPath, path, timeout: timeoutMs }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => (res.statusCode === 200 ? resolve(Buffer.concat(chunks)) : reject(new Error(`${path}: HTTP ${res.statusCode}`))));
    });
    req.on('error', reject);
    req.on('timeout', () => req.destroy(new Error(`${path}: timeout`)));
  });
}

export async function collectServerStats({ stateDir, pids }) {
  const out = {};
  for (const who of ['loomd', 'ptyd']) {
    const pid = pids[who];
    out[`${who}_pid`] = pid || 0;
    out[`${who}_rss_kb`] = pid ? rssKb(pid) : null;
    out[`${who}_fds`] = pid ? fdCount(pid) : null;
    out[`${who}_goroutines`] = null;
    out[`${who}_heap_inuse`] = null;
    out[`${who}_gc`] = null;
    if (!pid) continue;
    const sock = `${stateDir}/debug-${who === 'loomd' ? 'serve' : 'ptyd'}.sock`;
    try {
      const s = JSON.parse((await debugGet(sock, '/debug/stats?gc=1')).toString());
      out[`${who}_goroutines`] = s.goroutines ?? null;
      out[`${who}_heap_inuse`] = s.heapInuse ?? null;
      out[`${who}_gc`] = s.numGC ?? null;
    } catch { /* debug pprof disabled or socket not ready */ }
  }
  return out;
}

export function dirBytes(dir) {
  let total = 0;
  const stack = [dir];
  while (stack.length) {
    const d = stack.pop();
    let entries;
    try { entries = fs.readdirSync(d, { withFileTypes: true }); } catch { continue; }
    for (const e of entries) {
      const p = `${d}/${e.name}`;
      try {
        if (e.isDirectory()) stack.push(p);
        else if (e.isFile()) total += fs.statSync(p).size;
      } catch { /* removed meanwhile */ }
    }
  }
  return total;
}

// Incrementally scan a log for panic/fatal/error-level lines. The caller
// supplies the previous byte offset so a restart's re-open does not rescan.
export class LogTail {
  constructor(file) {
    this.file = file;
    this.offset = 0;
    this.partial = '';
    try { this.offset = fs.statSync(file).size; } catch { /* created later */ }
  }
  read() {
    let st;
    try { st = fs.statSync(this.file); } catch { return []; }
    if (st.size < this.offset) { this.offset = 0; this.partial = ''; } // rotation / recreate
    if (st.size === this.offset) return [];
    const fd = fs.openSync(this.file, 'r');
    let buf;
    try {
      buf = Buffer.alloc(st.size - this.offset);
      fs.readSync(fd, buf, 0, buf.length, this.offset);
    } finally { fs.closeSync(fd); }
    this.offset = st.size;
    const text = this.partial + buf.toString('utf8');
    const lines = text.split('\n');
    this.partial = lines.pop() || '';
    return lines.filter(Boolean);
  }
}
