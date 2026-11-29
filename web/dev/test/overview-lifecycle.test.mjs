import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/overlay-dom.mjs';

const JS = fileURLToPath(new URL('../../js/', import.meta.url));
const flush = async () => { await new Promise(setImmediate); await new Promise(setImmediate); };
const deferred = () => { let resolve; const promise = new Promise(r => { resolve = r; }); return { promise, resolve }; };

// Only this VM's time advances; no browser, service, sleep or external task.
function virtualClock() {
  let now = 0, next = 0, intervals = 0;
  const timers = new Map();
  const add = (fn, ms = 0, repeat = false) => { const id = ++next; timers.set(id, { fn, ms, at: now + ms, repeat }); return id; };
  return {
    timers, intervals: () => intervals,
    setTimeout: (fn, ms) => add(fn, ms), setInterval: (fn, ms) => add(fn, ms, true),
    clearTimeout: id => timers.delete(id), clearInterval: id => timers.delete(id),
    async advance(ms) {
      const end = now + ms;
      for (let turns = 0; ; turns++) {
        const due = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
        if (!due) break;
        assert.ok(turns < 1000, 'bounded timer work');
        const [id, timer] = due; now = timer.at;
        if (timer.repeat) { timer.at += timer.ms; if (timer.ms === 1000) intervals++; } else timers.delete(id);
        timer.fn(); await flush();
      }
      now = end;
    },
  };
}

async function fixture(t, { hosts = 1, all = false } = {}) {
  const dom = createDOM(), clock = virtualClock();
  // The existing overlay DOM needs the standard node operations used by morph.
  Object.defineProperties(dom.Node.prototype, {
    attributes: { get() { return [...this.attrs].map(([name, value]) => ({ name, value, namespaceURI: null, localName: name })); } },
    nodeValue: { get() { return this._text; }, set(v) { this._text = String(v); } },
    parentElement: { get() { return this.parentNode; } },
  });
  dom.Node.prototype.hasAttribute = function(k) { return this.getAttribute(k) !== null; };
  dom.Node.prototype.getAttributeNS = function(_ns, k) { return this.getAttribute(k); };
  dom.Node.prototype.setAttributeNS = function(_ns, k, v) { this.setAttribute(k, v); };
  dom.Node.prototype.removeAttributeNS = function(_ns, k) { this.removeAttribute(k); };
  dom.Node.prototype.hasAttributeNS = function(_ns, k) { return this.hasAttribute(k); };
  dom.Node.prototype.toggleAttribute = function(k, on) { on ? this.setAttribute(k, '') : this.removeAttribute(k); };
  dom.Node.prototype.insertBefore = function(node, ref) {
    if (node.parentNode) node.remove();
    const at = ref ? this.childNodes.indexOf(ref) : -1;
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node); node.parentNode = this;
  };
  dom.document.hidden = false; dom.document.visibilityState = 'visible';
  if (all) dom.storage.setItem('loom.overview.hostScope', 'all');
  let nodes = 0;
  for (const method of ['createElement', 'createElementNS']) {
    const create = dom.document[method];
    dom.document[method] = (...args) => { nodes++; return create(...args); };
  }
  const context = vm.createContext({ ...dom, ...clock, console, navigator: { platform: 'Linux' },
    localStorage: dom.storage, sessionStorage: dom.storage, AbortController, CSS: { escape: String } });
  const entries = Array.from({ length: hosts }, (_, i) => ({ id: `host-${i}`, name: `Host ${i}`, state: 'online' }));
  const app = { hostID: entries[0].id, wsId: 'ws', ws: { id: 'ws' }, settings: {},
    workspaces: [{ id: 'ws', name: 'Workspace', projectId: 'project', roots: [] }], projects: [{ id: 'project', name: 'Project' }] };
  const state = { read: null, title: 'initial', failTerminals: false };
  const calls = [], counts = new Map(), errors = [];
  context.console = { ...console, warn: e => errors.push(e), error: e => errors.push(e) };
  const card = hostID => ({ run: 'same-run', title: state.title, ws: 'ws', state: 'working', profile: 'Codex',
    stateStartedAt: '2026-11-17T00:00:00Z', hostID });
  const apiFor = hostID => ({
    agents: async (_ws, options) => { calls.push({ kind: 'agents', hostID, options }); return state.read ? state.read(hostID, options) : [card(hostID)]; },
    terminals: async (_ws, _ctx, options) => { calls.push({ kind: 'terminals', hostID, options }); if (state.failTerminals) throw new Error('fixture terminal failure'); return []; },
  });
  const noop = () => {};
  const stubs = {
    'api.js': { apiFor }, 'state.js': { app },
    'host-client.js': { activeHostID: () => app.hostID, hostDirectory: () => ({ list: () => entries }), sameHostID: (a, b) => a === b, normHostID: x => x || 'self' },
    'hosts.js': { catalogOf: () => ({ workspaces: app.workspaces, projects: app.projects }) },
    'seen-all.js': { markSeen: noop, keepUnread: list => list },
    'ui.js': { contextMenu: noop, toast: noop }, 'terminals.js': { openAddMenu: noop },
    'sidebar.js': { closeAgentTerminal: noop, newWorkspace: noop },
    'interrupt.js': { interruptAgent: noop, interruptItem: noop, openInterruptPicker: noop },
    'terminal-continue.js': { terminalContinueChip: noop },
    'workspace-notes.js': { openWorkspaceDetails: noop },
    'workspace-status.js': { workspaceStatusItems: () => [], workspaceStatusMark: noop, setWorkspaceStatus: noop },
    'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'perf.js': { count: key => counts.set(key, (counts.get(key) || 0) + 1) },
  };
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    const values = stubs[path.relative(JS, file)];
    const mod = values ? new vm.SyntheticModule(Object.keys(values), function() {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context, identifier: file }) : new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    modules.set(file, mod); return mod;
  }
  const entry = new vm.SourceTextModule("import * as overview from './overview.js'; import { bus } from './util.js'; export { overview, bus };",
    { context, identifier: path.join(JS, '__overview_lifecycle__.js') });
  await entry.link((s, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), s))); await entry.evaluate();
  const { overview, bus } = entry.namespace;
  overview.initOverview({ host: dom.document.body });
  // util owns an unrelated window-wide minute timer; count only view resources.
  const windowTimers = new Set(clock.timers.keys());
  const viewTimers = () => [...clock.timers.keys()].filter(id => !windowTimers.has(id)).length;
  const hide = hidden => { dom.document.hidden = hidden; dom.document.visibilityState = hidden ? 'hidden' : 'visible'; dom.dispatch(dom.document, 'visibilitychange'); };
  const snapshot = () => ({ reads: calls.length, nodes, renders: counts.get('render.overview') || 0, intervals: clock.intervals() });
  t.after(async () => {
    overview.closeOverview({ restore: false }); await clock.advance(1000);
    assert.equal(viewTimers(), 0, 'view resources reaped');
    assert.deepEqual(errors, [], 'no swallowed event-handler errors');
  });
  return { ...dom, overview, bus, app, entries, state, calls, clock, hide, snapshot, viewTimers, card };
}

test('a hidden overview coalesces updates until one fresh visible snapshot', async t => {
  const f = await fixture(t);
  f.overview.openOverview(); await flush();
  assert.equal(f.document.querySelectorAll('.ov-card').length, 1);
  await f.clock.advance(2000); assert.equal(f.clock.intervals(), 2);
  f.hide(true);
  const before = f.snapshot();
  for (let i = 0; i < 12; i++) {
    f.state.title = `hidden-${i}`; f.bus.emit('agents'); f.bus.emit('terminals-changed');
    f.bus.emit('workspace'); f.bus.emit('mr-badges'); await f.clock.advance(250);
  }
  await f.clock.advance(27000);
  const after = f.snapshot(), counts = Object.fromEntries(Object.keys(before).map(k => [k, after[k] - before[k]]));
  t.diagnostic(JSON.stringify({ scenario: 'hidden', events: 12, seconds: 30, ...counts, timers: f.viewTimers() }));
  assert.deepEqual(counts, { reads: 0, nodes: 0, renders: 0, intervals: 0 });
  assert.equal(f.viewTimers(), 0);
  f.hide(false); await flush(); await f.clock.advance(250);
  assert.equal(f.calls.length - after.reads, 2, 'one Agent + terminal snapshot on reveal');
  assert.match(f.document.querySelector('.ov-card').textContent, /hidden-11/);
  const ticks = f.clock.intervals(); await f.clock.advance(2000); assert.equal(f.clock.intervals() - ticks, 2);
});

for (const mode of ['close', 'hide']) test(`${mode} stops queued hosts and secondary terminal reads from an old batch`, async t => {
  const f = await fixture(t, { hosts: 6, all: true }), reply = deferred();
  f.state.read = () => reply.promise;
  f.overview.openOverview(); await flush();
  assert.equal(f.calls.length, 4, 'existing host concurrency bounds the first batch');
  const before = f.snapshot();
  if (mode === 'close') f.overview.closeOverview({ restore: false }); else f.hide(true);
  reply.resolve([f.card('old')]); await flush();
  await f.clock.advance(30000);
  const counts = { laterReads: f.calls.length - before.reads, nodes: f.snapshot().nodes - before.nodes, timers: f.viewTimers() };
  t.diagnostic(JSON.stringify({ scenario: `batch-${mode}`, ...counts }));
  assert.deepEqual(counts, { laterReads: 0, nodes: 0, timers: 0 });
  f.state.read = null;
  if (mode === 'close') f.overview.openOverview(); else f.hide(false);
  await flush();
  assert.equal(f.calls.length - before.reads, 12, 'reopening reads all six hosts exactly once');
  assert.equal(f.document.querySelectorAll('.ov-card').length, 6, 'same run IDs retain host identity');
});

test('leaving cancels scheduled refreshes and repeated open/close adds no listeners', async t => {
  const f = await fixture(t);
  const listenerCounts = () => JSON.stringify([
    [...f.document.listeners].filter(([, v]) => v.length).map(([k, v]) => [k, v.length]),
    [...f.bus.m].map(([k, v]) => [k, v.size]),
  ]);
  const initial = listenerCounts();
  for (let i = 0; i < 12; i++) {
    f.overview.openOverview(); await flush();
    f.bus.emit('agents'); f.bus.emit('terminals-changed'); f.bus.emit('hosts'); f.bus.emit('workspace');
    f.overview.closeOverview({ restore: false });
    assert.equal(f.viewTimers(), 0, 'close cancels debounced reads and renders immediately');
    assert.equal(listenerCounts(), initial);
  }
  const before = f.snapshot();
  for (const event of ['agents', 'hosts', 'terminals-changed', 'workspace', 'workspace-updated', 'workspace-lists', 'hosts-catalog', 'mr-badges']) f.bus.emit(event);
  f.hide(true); f.hide(false); await f.clock.advance(30000);
  assert.deepEqual(f.snapshot(), before, 'closed overview ignores background events and page visibility');
});

test('visible Agent and terminal events share one refresh, with failure recovery intact', async t => {
  const f = await fixture(t, { hosts: 2, all: true });
  f.state.failTerminals = true;
  f.overview.openOverview(); await flush();
  assert.equal(f.document.querySelectorAll('.ov-host-row.partial').length, 2);
  assert.equal(f.document.querySelectorAll('.ov-card').length, 2, 'managed cards survive partial terminal failure');
  f.state.failTerminals = false; f.state.title = 'recovered';
  const before = f.calls.length;
  for (let i = 0; i < 12; i++) { f.bus.emit('agents'); f.bus.emit('terminals-changed'); }
  await f.clock.advance(200);
  assert.equal(f.calls.length - before, 4, 'one snapshot per host for the whole burst');
  assert.equal(f.document.querySelectorAll('.ov-host-row.partial').length, 0);
  assert.ok(f.document.querySelectorAll('.ov-card').every(card => card.textContent.includes('recovered')));
});

for (const mode of ['close', 'hide']) test(`${mode} then immediate return waits for the old batch without reviving it`, async t => {
  const f = await fixture(t, { hosts: 6, all: true }), reply = deferred();
  f.state.read = () => reply.promise;
  f.overview.openOverview(); await flush();
  if (mode === 'close') { f.overview.closeOverview({ restore: false }); f.overview.openOverview(); }
  else { f.hide(true); f.hide(false); }
  await flush(); assert.equal(f.calls.length, 4, 'return does not overlap the unfinished batch');
  f.state.read = null; f.state.title = 'fresh-return';
  reply.resolve([{ ...f.card('old'), title: 'obsolete-reply' }]); await flush();
  assert.equal(f.calls.length, 16, 'four original Agent reads plus one new six-host snapshot');
  assert.equal(f.calls.filter(call => call.kind === 'terminals').length, 6, 'old replies trigger no secondary reads');
  assert.equal(f.document.querySelectorAll('.ov-card').length, 6);
  assert.doesNotMatch(f.document.querySelector('#overview').textContent, /obsolete-reply/);
  assert.ok(f.document.querySelectorAll('.ov-card').every(card => card.textContent.includes('fresh-return')));
});

test('an initially hidden overview reads only the current host on reveal', async t => {
  const f = await fixture(t, { hosts: 2 });
  f.hide(true); f.overview.openOverview();
  const before = f.snapshot();
  f.app.hostID = f.entries[1].id; f.bus.emit('host'); f.bus.emit('hosts');
  await f.clock.advance(30000);
  assert.deepEqual(f.snapshot(), before);
  assert.equal(f.calls.length, 0);
  f.hide(false); await flush();
  assert.equal(f.calls.length, 2);
  assert.ok(f.calls.every(call => call.hostID === f.entries[1].id));
  assert.equal(f.document.querySelector('.ov-card').dataset.host, f.entries[1].id);
});

test('in-flight timeout after close drains without reading the remaining hosts', async t => {
  const f = await fixture(t, { hosts: 6, all: true });
  f.state.read = (_hostID, { signal }) => new Promise((_resolve, reject) => {
    signal.addEventListener('abort', () => reject(Object.assign(new Error('fixture timeout'), { name: 'AbortError' })), { once: true });
  });
  f.overview.openOverview(); await flush();
  f.overview.closeOverview({ restore: false });
  await f.clock.advance(10000);
  assert.equal(f.calls.length, 4, 'only the requests already started are allowed to finish');
  assert.equal(f.viewTimers(), 0);
});
