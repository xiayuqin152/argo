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
  const state = { read: null, terminalsRead: null, title: 'initial', failTerminals: false };
  const calls = [], counts = new Map(), errors = [];
  context.console = { ...console, warn: e => errors.push(e), error: e => errors.push(e) };
  const card = hostID => ({ run: 'same-run', title: state.title, ws: 'ws', state: 'working', profile: 'Codex',
    stateStartedAt: '2026-11-17T00:00:00Z', hostID });
  const apiFor = hostID => ({
    agents: async (_ws, options) => { calls.push({ kind: 'agents', hostID, options }); return state.read ? state.read(hostID, options) : [card(hostID)]; },
    terminals: async (_ws, _ctx, options) => { calls.push({ kind: 'terminals', hostID, options }); if (state.failTerminals) throw new Error('fixture terminal failure'); return state.terminalsRead ? state.terminalsRead(hostID, options) : []; },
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
  const entry = new vm.SourceTextModule("import * as overview from './overview.js'; import * as util from './util.js'; export { overview, util };",
    { context, identifier: path.join(JS, '__overview_lifecycle__.js') });
  await entry.link((s, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), s))); await entry.evaluate();
  const { overview, util } = entry.namespace;
  const { bus } = util;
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
  return { ...dom, overview, util, bus, app, entries, state, calls, clock, hide, snapshot, viewTimers, card };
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

for (const mode of ['close', 'hide']) test(`${mode} stops queued hosts from an old batch`, async t => {
  const f = await fixture(t, { hosts: 6, all: true }), reply = deferred();
  f.state.read = () => reply.promise;
  f.overview.openOverview(); await flush();
  assert.equal(f.calls.filter(call => call.kind === 'agents').length, 4, 'existing host concurrency bounds the first batch');
  assert.equal(f.calls.filter(call => call.kind === 'terminals').length, 4, 'agents and terminals start concurrently per active host');
  assert.equal(new Set(f.calls.map(call => call.hostID)).size, 4, 'queued hosts 5 and 6 have not started');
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
  await flush(); assert.equal(f.calls.length, 8, 'return does not overlap the unfinished batch (4 active hosts × 2 parallel reads)');
  f.state.read = null; f.state.title = 'fresh-return';
  reply.resolve([{ ...f.card('old'), title: 'obsolete-reply' }]); await flush();
  assert.equal(f.calls.length, 20, 'four original active hosts (8 reads) plus one new six-host snapshot (12 reads)');
  assert.equal(f.calls.filter(call => call.kind === 'terminals').length, 10, 'old batch started 4 concurrent terminal reads + 6 fresh terminal reads');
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
  assert.equal(new Set(f.calls.map(call => call.hostID)).size, 4, 'only the four hosts already started are allowed to finish');
  assert.equal(f.calls.length, 8, 'only the requests already started are allowed to finish');
  assert.equal(f.viewTimers(), 0);
});

test('BUG-1: rapid 200ms agent events during a 300ms fetch never starve initial paint or follow-up refresh', async t => {
  const f = await fixture(t);
  let attempt = 0;
  const first = deferred(), second = deferred();
  f.state.read = (hostID) => {
    attempt++;
    if (attempt === 1) return first.promise;
    if (attempt === 2) return second.promise;
    return [f.card(hostID)];
  };
  f.overview.openOverview(); await flush();
  assert.equal(attempt, 1);
  // Fire agents event after 200ms while fetch #1 (300ms) is still in flight.
  f.bus.emit('agents');
  await f.clock.advance(200);
  assert.equal(attempt, 1, 'in-flight fetch coalesces without starting a second concurrent read');
  // Fetch #1 resolves at 300ms: MUST commit and paint instead of being discarded!
  first.resolve([{ ...f.card('host-0'), title: 'first-paint' }]);
  await flush();
  assert.equal(f.document.querySelectorAll('.ov-card').length, 1, 'first fetch commits and paints cards');
  assert.match(f.document.querySelector('.ov-card').textContent, /first-paint/);
  assert.equal(attempt, 2, 'pending event triggers exactly one follow-up refresh');
  second.resolve([{ ...f.card('host-0'), title: 'follow-up-paint' }]);
  await flush();
  assert.match(f.document.querySelector('.ov-card').textContent, /follow-up-paint/);
  assert.equal(attempt, 2, 'no extra refresh after pending drains');
});

test('BUG-1: setHostScope cancels committing stale-scope in-flight responses', async t => {
  const f = await fixture(t, { hosts: 2 });
  const stale = deferred();
  f.state.read = () => stale.promise;
  f.overview.openOverview(); await flush();
  const scopeSelect = f.document.querySelector('.ov-scope');
  scopeSelect.value = 'all';
  f.state.read = (hostID) => [{ ...f.card(hostID), title: `all-${hostID}` }];
  scopeSelect._on?.change ? scopeSelect._on.change({ currentTarget: scopeSelect }) : scopeSelect.onchange?.({ currentTarget: scopeSelect });
  stale.resolve([{ ...f.card('host-0'), title: 'stale-current-scope' }]);
  await flush();
  assert.doesNotMatch(f.document.querySelector('#overview').textContent, /stale-current-scope/);
  assert.equal(f.document.querySelectorAll('.ov-card').length, 2, 'all-host scope commits both hosts cleanly');
});

test('r10-web-ov-03: 304 conditional responses skip re-render and local ticks do not storm healthy remote hosts', async t => {
  const f = await fixture(t, { hosts: 3, all: true });
  f.state.read = (hostID, options) => {
    if (options?.conditional?.etag === `a-${hostID}`) return { notModified: true, etag: `a-${hostID}`, data: null };
    return { notModified: false, etag: `a-${hostID}`, data: [f.card(hostID)] };
  };
  f.state.terminalsRead = (hostID, options) => {
    if (options?.conditional?.etag === `t-${hostID}`) return { notModified: true, etag: `t-${hostID}`, data: null };
    return { notModified: false, etag: `t-${hostID}`, data: [] };
  };
  f.overview.openOverview(); await flush();
  assert.equal(f.document.querySelectorAll('.ov-card').length, 3);
  const afterInitial = f.snapshot();
  // Local 200ms agents tick in 全部主机 mode refreshes only the active host (host-0), not healthy remote hosts.
  f.bus.emit('agents');
  await f.clock.advance(200);
  const newCalls = f.calls.slice(afterInitial.reads);
  assert.deepEqual([...new Set(newCalls.map(c => c.hostID))], ['host-0'], 'healthy remote hosts are not hammered on 200ms local ticks');
  assert.equal(newCalls.find(c => c.kind === 'agents').options.conditional.etag, 'a-host-0', 'sends cached agents ETag');
  assert.equal(newCalls.find(c => c.kind === 'terminals').options.conditional.etag, 't-host-0', 'sends cached terminals ETag');
  assert.equal(f.snapshot().renders - afterInitial.renders, 0, 'all-304 response skips render');
});

test('r10-web-ov-02: card memoChildren hits across 1s elapsed-time changes, seenEl reuses button, and filter typing skips cards scan', async t => {
  const f = await fixture(t);
  const startedAt = new Date(Date.now() - 12_000).toISOString();
  let stateStartedAt = startedAt;
  f.state.read = (hostID) => [
    { ...f.card(hostID), run: 'work-1', state: 'working', stateStartedAt },
    { ...f.card(hostID), run: 'done-1', state: 'done', unread: true, stateStartedAt: new Date(Date.now() - 60_000).toISOString() },
  ];
  f.overview.openOverview(); await flush();
  const cardEl = f.document.querySelector('.ov-card[data-run="work-1"]');
  const clockEl = cardEl.querySelector('[data-clock]');
  const seenBtn = f.document.querySelector('.ov-seen');
  assert.ok(cardEl && clockEl && seenBtn);
  const firstClockText = clockEl.textContent;
  // Advance card start time by 5s -> elapsed text changes, but card memoChildren MUST hit and patch clockEl in place!
  stateStartedAt = new Date(Date.now() - 17_000).toISOString();
  const before = f.snapshot();
  f.bus.emit('agents');
  await f.clock.advance(200);
  assert.equal(f.document.querySelector('.ov-card[data-run="work-1"]'), cardEl, 'card button node is preserved');
  assert.equal(cardEl.querySelector('[data-clock]'), clockEl, 'clock node is preserved by memoChildren hit');
  assert.notEqual(clockEl.textContent, firstClockText, 'clock text updates in place');
  assert.equal(f.document.querySelector('.ov-seen'), seenBtn, 'seen-all button is morphed in place instead of recreated');
  assert.ok(f.snapshot().nodes - before.nodes < 40, 'memo hit avoids rebuilding card child trees');

  // Typing a normal character in filterEl does not scan .ov-card DOM nodes.
  const filterEl = f.document.querySelector('.ov-filter');
  const bodyEl = f.document.querySelector('.ov-body');
  let cardScans = 0;
  const origQSA = bodyEl.querySelectorAll.bind(bodyEl);
  bodyEl.querySelectorAll = (sel) => { if (sel === '.ov-card') cardScans++; return origQSA(sel); };
  f.document.activeElement = filterEl;
  f.dispatch(f.document, 'keydown', { key: 'a', target: filterEl, metaKey: false, ctrlKey: false, altKey: false, preventDefault() {}, stopPropagation() {} });
  assert.equal(cardScans, 0, 'typing in filterEl skips cards() scan');
});

test('aborts in-flight hung fetches immediately on host switch, scope switch, and close/reopen without 10-30s freeze or false 还没有 Agent', async t => {
  const f = await fixture(t, { hosts: 2 });
  const aborted = [];
  const hangOnSignal = (hostID, { signal }) => new Promise((_resolve, reject) => {
    assert.ok(signal, 'load passes AbortSignal to host reads');
    signal.addEventListener('abort', () => {
      aborted.push(hostID);
      reject(Object.assign(new Error('aborted'), { name: 'AbortError' }));
    }, { once: true });
  });

  // 1. Hung current-host fetch is aborted immediately on close/reopen (no 10-30s freeze).
  f.state.read = hangOnSignal;
  f.overview.openOverview(); await flush();
  assert.doesNotMatch(f.document.querySelector('#overview').textContent, /还没有 Agent/, 'no false empty state before initial load');
  f.overview.closeOverview({ restore: false });
  assert.deepEqual(aborted, ['host-0'], 'pauseOverview aborts in-flight current-host load immediately');
  f.state.read = (hostID) => [{ ...f.card(hostID), title: `reopened-${hostID}` }];
  f.overview.openOverview(); await flush();
  assert.match(f.document.querySelector('.ov-card').textContent, /reopened-host-0/, 'reopen loads immediately without waiting for timeout');

  // 2. Host switch while hung aborts old load and does NOT flash 还没有 Agent before new host loads.
  aborted.length = 0;
  f.state.read = hangOnSignal;
  f.bus.emit('agents');
  await f.clock.advance(200);
  const nextHostReply = deferred();
  f.app.hostID = 'host-1';
  f.state.read = () => nextHostReply.promise;
  f.bus.emit('host');
  await flush();
  assert.deepEqual(aborted, ['host-0'], 'bus.on("host") aborts hung load immediately');
  assert.doesNotMatch(f.document.querySelector('#overview').textContent, /还没有 Agent/, 'host switch must not show false 还没有 Agent while loading');
  nextHostReply.resolve([]);
  await flush();
  assert.match(f.document.querySelector('#overview').textContent, /还没有 Agent/, 'empty host shows 还没有 Agent once loaded');

  // 3. Switching scope from empty current host to uncached all-hosts must NOT flash 还没有 Agent, and aborts hung all-hosts read on switch back.
  const allReply = deferred();
  f.state.read = (hostID, opts) => (hostID === 'host-0' ? hangOnSignal(hostID, opts) : allReply.promise);
  const scopeSelect = f.document.querySelector('.ov-scope');
  const triggerScope = (value) => {
    scopeSelect.value = value;
    scopeSelect._on?.change ? scopeSelect._on.change({ currentTarget: scopeSelect }) : scopeSelect.onchange?.({ currentTarget: scopeSelect });
  };
  triggerScope('all');
  await flush();
  assert.doesNotMatch(f.document.querySelector('#overview').textContent, /还没有 Agent/, 'switching to uncached all-hosts must not flash 还没有 Agent');
  assert.equal(f.document.querySelectorAll('.ov-card').length, 0);

  aborted.length = 0;
  f.state.read = (hostID) => [{ ...f.card(hostID), title: `back-${hostID}` }];
  triggerScope('current');
  allReply.resolve([]);
  await flush();
  assert.deepEqual(aborted, ['host-0'], 'setHostScope aborts hung loadOneHost immediately');
  assert.match(f.document.querySelector('.ov-card').textContent, /back-host-1/, 'switching back loads immediately without waiting for 10s host timeout');
});

test('morph() preserves _childrenSignature and skips held registration on no-op hovers while deferring genuine structural changes', async t => {
  const f = await fixture(t);
  const { h, morph, memoChildren } = f.util;

  // 1. Hovered overview card keeps _childrenSignature across clock/text ticks and registers zero ancestors in held.
  let stateStartedAt = new Date(Date.now() - 15_000).toISOString();
  f.state.read = (hostID) => [{ ...f.card(hostID), run: 'hover-1', state: 'working', stateStartedAt }];
  f.overview.openOverview(); await flush();
  const cardEl = f.document.querySelector('.ov-card[data-run="hover-1"]');
  const bodyEl = f.document.querySelector('.ov-body');
  assert.ok(cardEl && bodyEl);
  const initialSig = cardEl._childrenSignature;
  assert.ok(initialSig !== undefined, 'card has memoChildren signature');

  // Hover the card, then trigger an agent refresh (clock/text tick only, zero structural change).
  f.dispatch(cardEl, 'pointermove');
  stateStartedAt = new Date(Date.now() - 25_000).toISOString();
  f.bus.emit('agents');
  await f.clock.advance(200);
  assert.equal(cardEl._childrenSignature, initialSig, 'hovered card retains _childrenSignature when no structural change was deferred');
  assert.equal(cardEl._morph, undefined, 'unchanged hovered card is not registered in held');
  assert.equal(bodyEl._morph, undefined, 'unchanged ancestor container is not registered in held');
  // Subsequent pointermove events must trigger zero re-morphs/node creations.
  const beforeMove = f.snapshot();
  for (let i = 0; i < 10; i++) f.dispatch(cardEl, 'pointermove');
  assert.equal(f.snapshot().nodes, beforeMove.nodes, 'pointermove triggers zero re-morphs when nothing was deferred');

  // 2. Genuine above-pin insertion under hold:'hover' still defers and replays on release.
  const list = h('div.test-list');
  f.document.body.append(list);
  let rowBuilds = 0;
  const row = (id, label, prev = null) => memoChildren(h('div.row', { key: id }), prev, `sig:${id}:${label}`, () => { rowBuilds++; return [h('span', label)]; });
  morph(list, [row('r1', 'one'), row('r2', 'two')], { hold: 'hover' });
  const r2 = list.children[1];
  f.dispatch(r2, 'pointermove');
  // No-op re-morph under hover: r2 retains _childrenSignature, build skips, and list is NOT held.
  const buildsBefore = rowBuilds;
  morph(list, [row('r1', 'one', list.children[0]), row('r2', 'two', r2)], { hold: 'hover' });
  assert.equal(rowBuilds, buildsBefore, 'memoChildren build callback skipped on no-op hover');
  assert.equal(list._morph, undefined, 'no-op morph under hover does not hold list');
  assert.equal(r2._childrenSignature, 'sig:r2:two', 'memoChildren signature preserved under no-op hover');

  // Insert r0 above hovered r2: MUST hold list and keep [r1, r2] until release!
  morph(list, [row('r0', 'zero'), row('r1', 'one', list.children[0]), row('r2', 'two', r2)], { hold: 'hover' });
  assert.deepEqual(list.children.map((c) => c._key), ['r1', 'r2'], 'above-pin insertion is deferred while hovering r2');
  assert.ok(Array.isArray(list._morph), 'list registered in held for genuine deferral');

  // Pointer leaves page -> release replays deferred insertion.
  f.dispatch(f.document, 'pointerout', { relatedTarget: null });
  assert.deepEqual(list.children.map((c) => c._key), ['r0', 'r1', 'r2'], 'release applies deferred insertion');
  assert.equal(list._morph, undefined, 'list removed from held after release');

  // 3. Nested freeze:'all' deferral (including olds.length === 0 && frozen) holds only on real structural diff.
  const host = h('div.freeze-host');
  f.document.body.append(host);
  const box = (text, extraKids = [], prev = null) => memoChildren(
    h('div.box', { key: 'b1' }),
    prev,
    `box:${text}:${extraKids.length}`,
    () => [
      h('span.txt', { key: 't' }, text),
      h('div.slot', { key: 's' }, ...extraKids),
    ],
  );
  morph(host, [box('v1')], { hold: 'hover', freeze: 'all' });
  const b1 = host.children[0];
  const slot = b1.children[1];
  assert.equal(slot.children.length, 0);

  f.dispatch(b1, 'pointermove');
  // Text-only update under freeze:'all' -> patched in place, ZERO structural deferral, host not held, signature kept!
  morph(host, [box('v2', [], b1)], { hold: 'hover', freeze: 'all' });
  assert.equal(b1.children[0].textContent, 'v2', 'matched text still patches in place under freeze:all');
  assert.equal(host._morph, undefined, 'text-only update under freeze:all does not register in held');
  assert.equal(b1._childrenSignature, 'box:v2:0', 'no-op freeze:all preserves _childrenSignature');

  // Structural addition inside empty nested slot under freeze:'all' -> olds.length === 0 && frozen returns true!
  morph(host, [box('v2', [h('em', { key: 'e1' }, 'new')], b1)], { hold: 'hover', freeze: 'all' });
  assert.equal(slot.children.length, 0, 'nested addition inside empty slot is frozen while hovered');
  assert.ok(Array.isArray(host._morph), 'nested freeze:all deferral registers top host in held');
  assert.equal(b1._childrenSignature, undefined, 'deferred subtree clears _childrenSignature');

  // Release replays and mounts the deferred nested child.
  f.dispatch(f.document, 'pointerout', { relatedTarget: null });
  assert.equal(slot.children.length, 1, 'release mounts deferred nested freeze:all child');
  assert.equal(slot.children[0].textContent, 'new');
  assert.equal(host._morph, undefined);

  list.remove();
  host.remove();
});

test('Escape respects upper popovers/dialogs, external sidebar controls, IME, and hidden background dialogs; seen-undone invalidates 304 ETag', async t => {
  const f = await fixture(t);
  const { h } = f.util;
  const recentDone = new Date(Date.now() - 5 * 60_000).toISOString();
  let etag = 'etag-seen-1';
  let serverUnread = false;
  f.state.read = (hostID, opts) => {
    if (opts?.conditional?.etag === etag) return { notModified: true, etag };
    return {
      notModified: false,
      etag,
      data: [{ ...f.card(hostID), run: 'done-run', state: 'done', unread: serverUnread, stateStartedAt: recentDone }],
    };
  };
  f.overview.openOverview();
  await flush();
  const ov = f.document.querySelector('#overview');
  const filter = ov.querySelector('.ov-filter');
  assert.equal(ov.hidden, false);

  // 1. Open .ws-details-pop[role="dialog"] in #overlays: Escape must NOT close Overview!
  const wsPop = h('div.ws-details-pop', { role: 'dialog', tabindex: '-1' }, h('button.pop-btn', 'ok'));
  f.document.getElementById('overlays').append(wsPop);
  let popClosed = false;
  const popKey = (e) => { if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); popClosed = true; } };
  f.document.addEventListener('keydown', popKey, true);
  wsPop.querySelector('.pop-btn').focus();
  f.dispatch(wsPop.querySelector('.pop-btn'), 'keydown', { key: 'Escape' });
  assert.equal(popClosed, true, 'popover owns Escape');
  assert.equal(ov.hidden, false, 'Overview remains open while .ws-details-pop handles Escape');
  f.document.removeEventListener('keydown', popKey, true);
  wsPop.remove();

  // 2. External #sidebar input: Escape must NOT close Overview!
  const sidebar = h('aside#sidebar', h('input.sb-search', { value: 'abc' }));
  f.document.body.append(sidebar);
  const sbInput = sidebar.querySelector('.sb-search');
  let sbEsc = false;
  sbInput.addEventListener('keydown', (e) => { if (e.key === 'Escape') sbEsc = true; });
  sbInput.focus();
  f.dispatch(sbInput, 'keydown', { key: 'Escape' });
  assert.equal(sbEsc, true, 'sidebar input receives Escape without Overview consuming it');
  assert.equal(ov.hidden, false, 'Overview stays open when Escape is pressed inside #sidebar');
  sidebar.remove();

  // 3. IME-owned Escape on a non-filter target inside Overview must NOT close Overview!
  const cardEl = ov.querySelector('.ov-card');
  cardEl.focus();
  f.dispatch(cardEl, 'keydown', { key: 'Escape', isComposing: true });
  assert.equal(ov.hidden, false, 'IME-owned Escape does not close Overview');
  f.dispatch(cardEl, 'keydown', { key: 'Escape', keyCode: 229 });
  assert.equal(ov.hidden, false, 'keyCode 229 Escape does not close Overview');

  // 4. Process / keyCode 229 on .ov-card still focuses .ov-filter!
  cardEl.focus();
  f.dispatch(cardEl, 'keydown', { key: 'Process', keyCode: 229 });
  assert.equal(f.document.activeElement, filter, 'CJK IME start on card still focuses filter input');

  // 5. Hidden or #terminal-grid [role="dialog"] under Overview does NOT block Overview's own Escape!
  const termGrid = h('div#terminal-grid',
    h('div.chat-selection-bar', { role: 'dialog' }),
    h('div.chat-effort-popover', { role: 'dialog', hidden: true }),
  );
  f.document.body.append(termGrid);

  // 6. seen-undone clears cached agentsEtag so a 304 server response does not strand undone unread state.
  // Verify that before seen-undone, emitting 'agents' hits 304 short-circuit; after seen-undone, ETag is cleared and 200 reloads!
  const readsBefore = f.calls.filter((c) => c.kind === 'agents').length;
  f.bus.emit('agents');
  await f.clock.advance(200);
  assert.equal(f.calls.filter((c) => c.kind === 'agents').at(-1).options?.conditional?.etag, 'etag-seen-1');

  f.bus.emit('seen-undone', { hostIDs: [f.app.hostID] });
  f.bus.emit('agents');
  await f.clock.advance(200);
  assert.equal(f.calls.filter((c) => c.kind === 'agents').at(-1).options?.conditional?.etag, '', 'seen-undone clears cached agentsEtag');
  assert.ok(f.calls.filter((c) => c.kind === 'agents').length > readsBefore + 1);

  // Now test Overview's own Escape closes cleanly even with #terminal-grid role=dialog underneath!
  ov.focus();
  f.dispatch(ov, 'keydown', { key: 'Escape' });
  assert.equal(ov.hidden, true, 'Overview closes on Escape when focus is inside Overview');
  termGrid.remove();
});

