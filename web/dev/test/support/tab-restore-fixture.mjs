// Offline acceptance: production restore/state/store/native-layout modules;
// transport, clock and generic DOM are isolated. No browser or server.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './overlay-dom.mjs';

const root = process.env.ARGO_TAB_RESTORE_SOURCE || fileURLToPath(new URL('../../../../', import.meta.url));
const js = path.join(root, 'web/js');
const clone = value => JSON.parse(JSON.stringify(value));
const ctx = 'root:/repo';
const leaf = id => ({ k: 'terminal', id });
const tab = id => ({ id: 'tab-' + id, tree: leaf(id), focus: 'terminal:' + id });
const savedContexts = () => ({ [ctx]: { tabs: [tab('b'), { id: 'split', tree: { d: 'h', r: .3, a: leaf('a'), b: leaf('c') }, focus: 'terminal:c' }], active: 'split' } });
const entries = ids => ({ terminals: ids.map(id => ({ id, ws: 'w1', context: ctx, cwd: '/repo', kind: 'shell' })) });
const mappings = () => [{ from: 'a', id: 'A' }, { from: 'b', id: 'B' }, { from: 'c', id: 'C' }];
const expected = () => ({ [ctx]: { tabs: [{ id: 'tab-b', tree: leaf('B'), focus: 'terminal:B' }, { id: 'split', tree: { d: 'h', r: .3, a: leaf('A'), b: leaf('C') }, focus: 'terminal:C' }], active: 'split' } });
const deferred = () => { let resolve, reject; const promise = new Promise((yes, no) => { resolve = yes; reject = no; }); return { promise, resolve, reject }; };
const tick = async () => { for (let n = 0; n < 16; n++) await Promise.resolve(); };

async function page(initial, { storage = {}, shell = false } = {}) {
  const dom = createDOM();
  dom.Node.prototype.insertBefore = function(node, reference) {
    if (node === reference) return node;
    node.remove(); const at = reference === null ? this.childNodes.length : this.childNodes.indexOf(reference);
    assert.ok(at >= 0); this.childNodes.splice(at, 0, node); node.parentNode = this; return node;
  };
  dom.Node.prototype.getAttributeNS = function(ns, key) { return this.getAttribute(key); };
  dom.Node.prototype.setAttributeNS = function(ns, key, value) { this.setAttribute(key, value); };
  dom.Node.prototype.hasAttributeNS = function(ns, key) { return this.attrs.has(key); };
  dom.Node.prototype.removeAttributeNS = function(ns, key) { this.removeAttribute(key); };
  Object.defineProperties(dom.Node.prototype, {
    attributes: { get() { return [...this.attrs].map(([name, value]) => ({ name, localName: name, value, namespaceURI: null })); } },
    nodeValue: { get() { return this._text; }, set(value) { this._text = value; } },
  });
  dom.window.localStorage = dom.storage;
  dom.window.loomNative = { hostID: 'alpha' };
  const posts = [];
  if (shell) {
    dom.window.loom = { shell: { build: 1, caps: ['layout.patch'] } };
    dom.window.webkit = { messageHandlers: { loom: { postMessage: value => posts.push(clone(value)) } } };
  }
  for (const [key,value] of Object.entries(storage)) dom.storage.setItem(key,value);
  const calls = [], commands = new Map(), timers = new Map(), pending = [];
  let timerID = 0, now = 1000;
  class ClockDate extends Date { static now() { return now; } }
  const context = vm.createContext({ ...dom, localStorage: dom.storage, navigator: { platform: 'Linux' }, console,
    setTimeout: (fn, ms) => { const id = ++timerID; timers.set(id, { fn, ms }); return id; }, clearTimeout: id => timers.delete(id),
    URL, URLSearchParams, TextEncoder, TextDecoder, Uint8Array, AbortController, queueMicrotask, Date: ClockDate,
  });
  function request(host, method, ws, body) {
    const d = deferred(); const call = { host, method, ws, body, ...d }; calls.push(call); pending.push(call); return d.promise;
  }
  const apiFor = host => ({
    restoreList: ws => request(host, 'list', ws), restoreEnded: async () => ({ agents: [] }),
    restoreRun: body => request(host, 'run', body.ws, body), restoreDismiss: body => request(host, 'dismiss', body.ws, body),
    restoreEndedRun: body => request(host, 'endedRun', body.ws, body),
    saveWorkspaceLayout: async () => ({}), workspaceLayouts: async () => ({ devices: [] }),
  });
  const noop = () => {};
  const stubs = {
    'api.js': { apiFor, api: apiFor('alpha') },
    'ui.js': { toast: noop, toastError: noop, modal: async () => null },
    'terminals.js': { focusTerminal: noop },
    'commands.js': { register: (name, item) => commands.set(name, item) }, 'heal.js': { editHealRulesDialog: noop },
  };
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    const name = path.relative(js, file), stub = stubs[name];
    const mod = stub ? new vm.SyntheticModule(Object.keys(stub), function() { for (const [key, value] of Object.entries(stub)) this.setExport(key, value); }, { context, identifier: file })
      : new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    modules.set(file, mod); return mod;
  }
  // Full modules, unchanged, including the actual storage read/write guards.
  const entry = new vm.SourceTextModule("import * as state from './state.js'; import * as restore from './restore.js'; import * as util from './util.js'; import * as hosts from './host-client.js'; import * as native from './native-layout.js'; import * as model from './restore-model.js'; export {state,restore,util,hosts,native,model};", { context, identifier: path.join(js, '__tab_restore_test__.js') });
  await entry.link((s, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), s)));
  await entry.evaluate();
  const { state, restore, util, hosts } = entry.namespace;
  hosts.setHostDirectory([{ id: 'alpha' }, { id: 'beta' }]);
  const terminals = fs.readFileSync(path.join(js, 'terminals.js'), 'utf8');
  const section = (start, end) => { const a = terminals.indexOf(start), b = terminals.indexOf(end, a); assert.ok(a >= 0 && b > a, start); return terminals.slice(a, b); };
  // The real reconciliation and tree functions, without PTY/DOM rendering.
  const reconcile = new vm.SourceTextModule(`
    import { app, ctxUi, saveUiNow } from './state.js'; import { bus } from './util.js';
    import { HostScopedMap } from './host-client.js'; import { contextExists, contextOf } from './contexts.js';
    const termCtx = new HostScopedMap(); const termKey = id => 'terminal:' + id; const paneKey = n => n.k + ':' + n.id;
    const PANE_TYPES = new Map([['terminal', {}], ['browser', {}], ['team', {}]]); const pruneMissingBroadcasts = () => {};
    ${section('const leaves =', '\nconst tabOf =')}
    ${section('function reconcile(list)', '\n// Replace the placeholder leaf')}
    export function accept(list) { termCtx.clear(); reconcile(list); saveUiNow(); }
  `, { context, identifier: path.join(js, '__reconcile_test__.js') });
  await reconcile.link((s, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), s)));
  await reconcile.evaluate();
  function seed(host, ws, contexts = savedContexts()) { util.store.set(`loom.ws.${host}.${ws}`, { ...clone(state.defaultUi()), ctx, contexts: clone(contexts) }); }
  function open(host, ws, { emit = true } = {}) {
    if (state.app.wsId) state.saveUiNow();
    const changed = hosts.activeHostID() !== host;
    hosts.setActiveHost(host);
    if (changed) util.bus.emit('host', host);
    state.app.wsId = ws;
    state.app.workspaces = [{ id: ws, roots: [{ path: '/repo' }], tasks: [] }];
    state.app.ui = state.loadUi(ws);
    if (emit) util.bus.emit('workspace');
  }
  function reply(method, value, { host, ws } = {}) {
    const at = pending.findIndex(c => c.method === method && (host === undefined || c.host === host) && (ws === undefined || c.ws === ws));
    assert.ok(at >= 0, `missing ${method} ${host || ''}/${ws || ''}`);
    const [call] = pending.splice(at, 1); call.resolve(clone(value)); return call;
  }
  function accept(ids) { reconcile.namespace.accept(ids.map(id => ({ id, ws: state.app.wsId, context: ctx, cwd: '/repo' }))); }
  function clickRestore() { const button = dom.document.querySelector('.restore-bar .primary'); assert.ok(button, 'restore button'); return button._on.click({}); }
  for (const [host, ws, contexts] of initial || [['alpha', 'w1', savedContexts()]]) seed(host, ws, contexts);
  return { ...dom, ...entry.namespace, calls, pending, commands, seed, open, reply, accept, clickRestore, posts,
    ui: (host, ws) => clone(state.loadUi(ws, host)), snapshot: (host = 'alpha', ws = 'w1') => clone(util.store.get(`loom.restore.${host}.${ws}`, null)),
    setTime(value) { now = value; },
    advance(ms) { for (const [id, t] of [...timers]) if (t.ms <= ms) { timers.delete(id); t.fn(); } },
  };
}

async function offer(p) { p.reply('list', entries(['a','b','c']), { host:p.hosts.activeHostID(), ws:p.state.app.wsId }); await tick(); }
async function finish(p, done) {
  p.reply('run',{restored:mappings()}); await tick();
  for (const call of p.pending.filter(c=>c.method==='list')) call.resolve(entries([]));
  await tick(); await done;
}
async function beginRestore(p) { await offer(p); const done = p.clickRestore(); await tick(); return { done }; }
function assertRestored(p, host = 'alpha', ws = 'w1') {
  const got = p.ui(host,ws).contexts[ctx];
  assert.deepEqual(got.tabs.map(t => t.tree), expected()[ctx].tabs.map(t => t.tree), 'saved tab order and split');
  assert.equal(got.active, 'split', 'selected tab');
  assert.equal(got.tabs[1].focus, 'terminal:C', 'selected split leaf');
}

export const read = name => fs.readFileSync(path.join(js, name), 'utf8');
export { page, clone, ctx, leaf, tab, savedContexts, entries, mappings, expected, tick, offer, finish, beginRestore, assertRestored };
