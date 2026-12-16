import * as taskModel from '../../js/bgtasks-model.js';
// Regression tests for R38 Slice W2 bugs:
// #28 VS Code iframe retirement on host removal / workspace deletion + visibilitychange online guard
// #47 Team task search / report search morph input keying + toolbar { hold: 'none' }
// #48 W8 sidebar groups cache invalidation on pressSelect for remote hosts & cross-project children
// #49 agentTerminalCache in-place mutation validator invalidation & 304 race recovery
// #50 seen-all.js { match } forwarding for Persona sidebar >30m unread-done cards
// #51 Editor Focus Mode rightPanel save/restore, hideFrames on exit, and focusCode panel switch
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { resolve } from 'node:path';
import * as contexts from '../../js/contexts.js';
import * as unload from '../../js/editor-unload-model.js';
import * as model from '../../js/sidebar-model.js';
import * as subagents from '../../js/sidebar-subagents-model.js';
import * as states from '../../js/agentstate.js';
import * as times from '../../js/time-text.js';
import * as insight from '../../js/agent-insight-model.js';
import { HostScopedMap } from '../../js/host-client.js';
import { workspaceLineage, visibleLineage } from '../../js/workspace-lineage-model.js';
import { orderedProjects, pinnedItems } from '../../js/project-layout-model.js';
import { leadBadge, workerCounts } from '../../js/lead-badge-model.js';
import { cliIcon } from '../../js/clis.js';
import { CLI_BRAND_PATHS } from '../../js/cli-brand-icons.js';
import { statusShape } from '../../js/status-words.js';
import { startClock } from '../../js/name-tags.js';
import { cacheSoonText } from '../../js/usage.js';
import { riskyTip } from '../../js/effects-model.js';
import { terminalContinueText } from '../../js/terminal-continue-model.js';
import { earlyEnd, endReason } from '../../js/end-reason-model.js';
import { askText, unmanagedAgents } from '../../js/manual-agents.js';
import { captureFocusTarget, findFocusTarget } from '../../js/focus.js';
import { sparseRoots, sparseLabel, sparseTitle } from '../../js/sparse-model.js';
import { hasDetails, detailsText } from '../../js/workspace-notes-model.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { createDOM } from './support/overlay-dom.mjs';

const noop = () => {};
const readJs = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const stripEsm = (src) => src.replace(/^import [^;]*;\n/gm, '').replace(/^export \{[^\n]*\n/gm, '').replace(/^export /gm, '');

// ---------- Bug #28: VS Code iframe retirement & visibilitychange guard ----------

class FakeCodeEl {
  constructor(tag, props = {}, children = []) {
    this.tag = tag;
    this.children = [];
    this.attrs = {};
    this.style = {};
    this.dataset = {};
    this.listeners = new Map();
    this.hidden = false;
    this.src = '';
    this.removed = false;
    Object.assign(this, props);
    this.classList = { toggle: noop, add: noop, remove: noop };
    this.append(...children);
  }
  append(...children) {
    for (const c of children.flat(Infinity)) {
      if (c instanceof FakeCodeEl) { c.parentElement = this; this.children.push(c); }
    }
  }
  prepend(child) {
    if (child instanceof FakeCodeEl) { child.parentElement = this; this.children.unshift(child); }
  }
  replaceChildren(...children) { this.children = []; this.append(...children); }
  remove() {
    this.removed = true;
    if (this.parentElement) this.parentElement.children = this.parentElement.children.filter((c) => c !== this);
    this.parentElement = null;
  }
  replaceWith(child) { this.parentElement?.append(child); this.remove(); }
  querySelector(sel) {
    const all = this.children.flatMap((c) => [c, ...c.descendants()]);
    if (sel.startsWith('.')) return all.find((c) => c.tag.split('.').includes(sel.slice(1))) || null;
    if (sel === '[aria-selected="true"]') return all.find((c) => c['aria-selected'] === 'true') || null;
    return null;
  }
  descendants() { return this.children.flatMap((c) => [c, ...c.descendants()]); }
  addEventListener(type, fn) { this.listeners.set(type, fn); }
  setAttribute(k, v) { this.attrs[k] = v; }
  removeAttribute(k) { delete this.attrs[k]; }
  scrollIntoView() {}
  focus() {}
}

function loadCodeFixture() {
  let activeHost = 'host-local';
  const hostOnline = { 'host-local': true, 'host-remote': true };
  const hostEditorOrigin = {};
  const workspacesByHost = {
    'host-local': [
      { id: 'ws-a', roots: [{ path: '/repo/a' }] },
      { id: 'ws-b', roots: [{ path: '/repo/b' }] },
    ],
    'host-remote': [
      { id: 'ws-r1', roots: [{ path: '/remote/r1' }] },
      { id: 'ws-r2', roots: [{ path: '/remote/r2' }] },
    ],
  };
  const uiByScope = new Map();
  const uiFor = (hostID, wsId, ctx) => {
    const k = `${hostID}|${wsId}`;
    if (!uiByScope.has(k)) uiByScope.set(k, { ctx, codeHidden: false, editorTabs: { tabs: [], active: null } });
    return uiByScope.get(k);
  };
  const app = {
    wsId: 'ws-a',
    settings: { rightPanel: 'editor', performanceMode: 'eco' },
    get workspaces() { return workspacesByHost[activeHost] || []; },
    get ws() { return this.workspaces.find((w) => w.id === this.wsId) || null; },
    ui: uiFor('host-local', 'ws-a', 'root:/repo/a'),
  };
  let nextID = 0;
  let nextTimer = 0;
  const timers = new Map();
  const docListeners = new Map();
  const busListeners = new Map();
  const toasts = [];
  const storeData = new Map();
  const ensureCalls = [];
  const forgottenSessions = [];
  const cachedSessions = new Map();
  let ensureDeferred = null;

  const h = (tag, props, ...children) => {
    if (!props || typeof props !== 'object' || props instanceof FakeCodeEl || Array.isArray(props)) {
      return new FakeCodeEl(tag, {}, [props, ...children]);
    }
    return new FakeCodeEl(tag, props, children);
  };
  const bus = {
    on: (name, fn) => { const list = busListeners.get(name) || []; list.push(fn); busListeners.set(name, list); return noop; },
    emit: (name, ...args) => { for (const fn of busListeners.get(name) || []) fn(...args); },
  };
  const doc = {
    visibilityState: 'visible',
    querySelector: () => null,
    querySelectorAll: () => [],
    head: h('head'),
    addEventListener: (ev, fn) => {
      const list = docListeners.get(ev) || [];
      list.push(fn);
      docListeners.set(ev, list);
    },
  };
  const deps = {
    ...contexts, ...unload, app, h, bus,
    morph: (parent, nodes) => parent.replaceChildren(...(Array.isArray(nodes) ? nodes : [nodes]).filter(Boolean)),
    store: { get: (k, fb) => (storeData.has(k) ? storeData.get(k) : fb), set: (k, v) => storeData.set(k, v) },
    activeHostID: () => activeHost,
    pageHostID: () => 'host-local',
    pageOrigin: () => 'http://127.0.0.1:4200',
    clientFor: (hostID) => ({ hostID, leaf: hostID === 'host-local' }),
    hostView: (hostID) => (hostID in hostOnline ? {
      id: hostID,
      online: hostOnline[hostID],
      ...(hostEditorOrigin[hostID] ? { editorOrigin: hostEditorOrigin[hostID] } : {}),
    } : null),
    inNativeShell: () => true,
    editorFrameURL: (origin, url) => `${origin}${url}`,
    focusRef: () => ({ hostID: activeHost, wsID: app.wsId }),
    stillFocused: (ref) => ref.hostID === activeHost && ref.wsID === app.wsId,
    hasCap: () => true, CAP: { editor: 'editor' }, boot: { vscode: true },
    ensureEditorTabs: () => app.ui.editorTabs,
    newEditorTabID: () => `id-${++nextID}`,
    saveUi: noop,
    apiFor: (hostID) => ({
      vscodeUrl: async (ws, _ctx, folders, seed) => ({
        url: `/vscode/?workspace=${encodeURIComponent(`/private/${hostID}/${ws}/${seed}.code-workspace`)}`,
        scope: `/private/${hostID}/${ws}/${seed}`,
        folders,
        ready: true,
        since: 0,
        server: `srv-${hostID}`,
      }),
      editorWindow: async () => ({ dirty: 0, closed: true, appearance: 'dark' }),
    }),
    asset: (p) => p, icon: () => h('svg'), basename: (p) => p.split('/').at(-1),
    EditorSessions: class {
      ensure(hostID) {
        ensureCalls.push(hostID);
        if (ensureDeferred) return ensureDeferred.promise;
        const s = { origin: hostEditorOrigin[hostID] || 'http://127.0.0.1:5000', renewAt: Date.now() + 300_000, hostID };
        cachedSessions.set(hostID, s);
        return Promise.resolve(s);
      }
      forget(hostID) { forgottenSessions.push(hostID); cachedSessions.delete(hostID); }
      peek(hostID) { return cachedSessions.get(hostID) || null; }
      ack() {}
    },
    editorBootGate: { wait: async () => {} },
    ensureEditorKey: async () => true, keyPath: (p) => p, keyHeaders: () => ({}),
    effectiveAppearance: () => 'dark',
    toast: (msg, kind) => toasts.push({ msg, kind }),
    toastError: (prefix, err) => toasts.push({ msg: prefix + (err?.message || err), kind: 'err' }),
    registerRelease: noop, deferRender: () => false,
    expectWindow: noop, expectWindowPending: noop, clearExpectedWindow: noop,
    expectedWindowID: () => null, sendToCode: (_m, cb) => cb?.(true), onBridge: noop, onWindowsChange: noop,
    connectionForScope: () => null,
    SLOW_READ_TIMEOUT_MS: 60000,
    MAX_EDITOR_TABS: 12,
    MAX_EDITOR_FRAMES: 12,
    editorLimits: () => ({ tabs: 12, frames: 12 }),
  };

  const original = readJs('vscode.js');
  const names = new Set();
  for (const line of original.match(/^import .*$/gm) || []) {
    for (const part of line.match(/\{([^}]+)\}/)?.[1].split(',') || []) names.add(part.trim().split(/\s+as\s+/).at(-1));
  }
  const imports = Object.fromEntries([...names].map((n) => [n, n in deps ? deps[n] : noop]));
  const body = original.replace(/^import .*$/gm, '').replace(/^export /gm, '');
  const code = vm.runInNewContext(
    `(function({${[...names].join(',')}}) { ${body}\nreturn { initCode, selectRoot, show, dropOtherWorkspaces, retireHost, retireWorkspace, frames, shownAt, cleanUnloaded, dismissed, renewTimers, reviewPending, exitReview, setEditorHealth, getEditorHealthHost: () => editorHealthHost, getUnloadTimer: () => unloadTimer, renew, hasLiveRemoteFrame }; })(imports)`,
    {
      imports,
      document: doc,
      window: { addEventListener: noop },
      navigator: {
        locks: {
          request: (_name, _opts, cb) => {
            cb();
            return Promise.resolve();
          },
        },
      },
      ResizeObserver: class { observe() {} disconnect() {} },
      AbortController, AbortSignal, performance, URL, console,
      setTimeout: (fn, ms) => { const id = ++nextTimer; timers.set(id, { fn, ms }); return id; },
      clearTimeout: (id) => { timers.delete(id); },
    },
    { filename: 'web/js/vscode.js' },
  );
  code.initCode(h('section'));

  const switchTo = (hostID, wsId, ctx) => {
    activeHost = hostID;
    app.wsId = wsId;
    app.ui = uiFor(hostID, wsId, ctx);
    code.dropOtherWorkspaces();
  };
  return {
    app, code, bus, doc, docListeners, timers, toasts, storeData, ensureCalls, forgottenSessions, cachedSessions,
    hostOnline, hostEditorOrigin, workspacesByHost, switchTo,
    setEnsureDeferred: (d) => { ensureDeferred = d; },
  };
}

test('#28: hosts-removed and workspace-deleted evict VS Code frames, clear state/timers/seeds, and visibilitychange guards offline hosts', async () => {
  const f = loadCodeFixture();

  // Open a local frame on ws-a and ws-b.
  await f.code.selectRoot('root:/repo/a', '/repo/a');
  await f.code.show();
  f.switchTo('host-local', 'ws-b', 'root:/repo/b');
  await f.code.selectRoot('root:/repo/b', '/repo/b');
  await f.code.show();

  // Switch to remote host and open frames on ws-r1 and ws-r2.
  f.switchTo('host-remote', 'ws-r1', 'root:/remote/r1');
  await f.code.selectRoot('root:/remote/r1', '/remote/r1');
  const r1Frame = await f.code.show();
  f.code.setEditorHealth({ vscode: true });
  assert.equal(f.code.getEditorHealthHost(), 'host-remote');
  // Start a pending reviewExit on r1Frame (creates a 20s timeout timer).
  f.code.exitReview(r1Frame);
  assert.equal(f.code.reviewPending.has(r1Frame.token), true);

  f.switchTo('host-remote', 'ws-r2', 'root:/remote/r2');
  await f.code.selectRoot('root:/remote/r2', '/remote/r2');
  await f.code.show();
  assert.equal(f.code.frames.size, 4);

  // Mark remote offline and fire visibilitychange -> must NOT call sessions.ensure('host-remote').
  f.hostOnline['host-remote'] = false;
  f.ensureCalls.length = 0;
  for (const fn of f.docListeners.get('visibilitychange') || []) fn();
  assert.deepEqual(f.ensureCalls, [], 'offline host must not be probed by visibilitychange');

  // Mark remote online and fire visibilitychange with an in-flight renew(), then retireHost before it resolves.
  f.hostOnline['host-remote'] = true;
  let resolveDeferred;
  f.setEnsureDeferred({ promise: new Promise((r) => { resolveDeferred = r; }) });
  for (const fn of f.docListeners.get('visibilitychange') || []) fn();
  assert.deepEqual(f.ensureCalls, ['host-remote'], 'online remote host renews on visibilitychange');

  // Seed tracking before retirement.
  const seedsBefore = f.storeData.get('loom.editorSeeds') || {};
  assert.ok(Object.keys(seedsBefore).some((k) => k.startsWith('host-remote|')));
  assert.ok(Object.keys(seedsBefore).some((k) => k.startsWith('host-local|ws-a|')));
  f.code.cleanUnloaded.add('host-remote|ws-r1|stale-tab');
  f.code.dismissed.add('host-remote');

  // Emit hosts-removed for host-remote while renew is in flight.
  delete f.hostOnline['host-remote'];
  f.bus.emit('hosts-removed', ['host-remote']);
  resolveDeferred({ origin: 'http://127.0.0.1:5000', renewAt: Date.now() + 300_000, hostID: 'host-remote' });
  await new Promise((r) => setImmediate(r));

  assert.equal(f.code.frames.size, 2, 'all host-remote frames evicted, local frames kept');
  assert.equal([...f.code.frames.values()].some((x) => x.hostID === 'host-remote'), false);
  assert.equal(f.code.reviewPending.size, 0, 'evicted frame reviewPending cleared without toast');
  assert.equal(f.toasts.length, 0);
  assert.equal([...f.code.shownAt.keys()].some((k) => k.startsWith('host-remote|')), false);
  assert.equal([...f.code.cleanUnloaded].some((k) => k.startsWith('host-remote|')), false);
  assert.equal(f.code.dismissed.has('host-remote'), false);
  assert.equal(f.code.renewTimers.has('host-remote'), false, 'no zombie renew timer after retireHost');
  assert.equal(f.code.getEditorHealthHost(), null, 'editorHealthHost cleared for retired host');
  assert.ok(f.forgottenSessions.includes('host-remote'));
  const seedsAfterHost = f.storeData.get('loom.editorSeeds') || {};
  assert.equal(Object.keys(seedsAfterHost).some((k) => k.startsWith('host-remote|')), false, 'host-remote seeds wiped');
  assert.ok(Object.keys(seedsAfterHost).some((k) => k.startsWith('host-local|ws-a|')), 'local seeds preserved');

  // Emit workspace-deleted for host-local / ws-a: evicts ws-a frame & metadata, preserves E-01 seed!
  f.code.cleanUnloaded.add('host-local|ws-a|unloaded-tab');
  f.bus.emit('workspace-deleted', { hostID: 'host-local', wsID: 'ws-a' });
  assert.equal(f.code.frames.size, 1);
  assert.equal([...f.code.frames.values()][0].ws, 'ws-b');
  assert.equal([...f.code.shownAt.keys()].some((k) => k.startsWith('host-local|ws-a|')), false);
  assert.equal([...f.code.cleanUnloaded].some((k) => k.startsWith('host-local|ws-a|')), false);
  const seedsAfterWsDel = f.storeData.get('loom.editorSeeds') || {};
  assert.ok(Object.keys(seedsAfterWsDel).some((k) => k.startsWith('host-local|ws-a|')), 'workspace-deleted keeps E-01 seed for restore');

  // Authoritative workspace-list-read without ws-b prunes ws-b externally deleted frame and clears unload timer.
  f.bus.emit('workspace-list-read', { hostID: 'host-local', workspaces: [] });
  assert.equal(f.code.frames.size, 0, 'workspace-list-read prunes missing workspace frames');
  assert.equal(f.code.getUnloadTimer(), 0, 'unload timer stops once all frames are evicted');

  // Also verify main.js wires code.retireHost(id) in hosts-removed.
  const mainSrc = readJs('main.js');
  const hostsRemovedStart = mainSrc.indexOf("bus.on('hosts-removed'");
  const hostsRemovedEnd = mainSrc.indexOf('});', hostsRemovedStart);
  assert.match(mainSrc.slice(hostsRemovedStart, hostsRemovedEnd), /code\.retireHost\(id\)/);
});

// ---------- R13: renew() and visibilitychange guard offline and dead-origin remote frames ----------

test('R13: hasLiveRemoteFrame stops renew() and visibilitychange from re-arming timers for offline or dead-origin remote frames', async () => {
  const f = loadCodeFixture();
  f.hostEditorOrigin['host-remote'] = 'http://127.0.0.1:5000';
  f.switchTo('host-remote', 'ws-r1', 'root:/remote/r1');
  await f.code.selectRoot('root:/remote/r1', '/remote/r1');
  const frame = await f.code.show();
  frame.loaded = true;
  assert.equal(frame.editorOrigin, 'http://127.0.0.1:5000');
  assert.equal(f.code.hasLiveRemoteFrame('host-remote'), true);

  // 1. In-flight renew() settles AFTER host goes offline (resolve): must NOT re-arm renewTimers!
  let resolveOffline;
  f.setEnsureDeferred({ promise: new Promise((r) => { resolveOffline = r; }) });
  const pResolve = f.code.renew('host-remote');
  f.hostOnline['host-remote'] = false;
  f.bus.emit('hosts'); // sets f.offline = 'offline' and calls clearRenew
  assert.ok(frame.offline && frame.offlineKind === 'offline');
  assert.equal(f.code.renewTimers.has('host-remote'), false);
  resolveOffline({ origin: 'http://127.0.0.1:5000', renewAt: Date.now() + 300_000, hostID: 'host-remote' });
  await pResolve;
  assert.equal(f.code.renewTimers.has('host-remote'), false, 'offline host must not re-arm renewal timer on resolve');

  // 2. Host reconnects on a new editorOrigin (f.offlineKind === 'changed'): visibilitychange & renew() must skip it!
  f.hostOnline['host-remote'] = true;
  f.hostEditorOrigin['host-remote'] = 'http://127.0.0.1:6000';
  f.bus.emit('hosts');
  assert.ok(frame.offline && frame.offlineKind === 'changed');
  assert.equal(f.code.hasLiveRemoteFrame('host-remote'), false);
  f.ensureCalls.length = 0;
  f.setEnsureDeferred(null);
  for (const fn of f.docListeners.get('visibilitychange') || []) fn();
  await f.code.renew('host-remote');
  assert.deepEqual(f.ensureCalls, [], 'dead-origin frame must not request cookies on visibilitychange or renew()');
  assert.equal(f.code.renewTimers.has('host-remote'), false);

  // 3. Even before hostStateChanged marks f.offline, a mismatched view.editorOrigin or mismatched session.origin blocks renewal!
  frame.offline = null;
  frame.offlineKind = null;
  assert.equal(f.code.hasLiveRemoteFrame('host-remote'), false, 'view.editorOrigin mismatch returns false');
  f.hostEditorOrigin['host-remote'] = 'http://127.0.0.1:5000';
  assert.equal(f.code.hasLiveRemoteFrame('host-remote'), true);
  assert.equal(f.code.hasLiveRemoteFrame('host-remote', 'http://127.0.0.1:6000'), false, 'origin mismatch returns false');

  // 4. In-flight renew() rejecting while host transitions offline must NOT arm 15s retry timer!
  let rejectOffline;
  f.setEnsureDeferred({ promise: new Promise((_, rej) => { rejectOffline = rej; }) });
  const pReject = f.code.renew('host-remote');
  f.hostOnline['host-remote'] = false;
  f.bus.emit('hosts');
  rejectOffline(new Error('offline'));
  await pReject;
  assert.equal(f.code.renewTimers.has('host-remote'), false, 'offline host must not arm retry timer on reject');

  // 5. Retry timer armed while online checks hasLiveRemoteFrame(hostID, cached.origin) when it fires.
  frame.offline = null;
  frame.offlineKind = null;
  f.hostOnline['host-remote'] = true;
  f.hostEditorOrigin['host-remote'] = 'http://127.0.0.1:5000';
  let rejectTransient;
  f.setEnsureDeferred({ promise: new Promise((_, rej) => { rejectTransient = rej; }) });
  const pRetry = f.code.renew('host-remote');
  rejectTransient(new Error('transient'));
  await pRetry;
  assert.equal(f.code.renewTimers.has('host-remote'), true, 'live host arms retry timer on transient failure');
  const retryTimerId = f.code.renewTimers.get('host-remote');
  // Before retry fires, cached session rotates to a new origin (dead for this frame).
  f.cachedSessions.set('host-remote', { origin: 'http://127.0.0.1:6000', renewAt: Date.now() + 300_000, hostID: 'host-remote' });
  f.timers.get(retryTimerId).fn();
  assert.equal(f.code.renewTimers.has('host-remote'), false, 'retry callback does not schedule renewal for mismatched cached origin');
});

// ---------- Bug #47: Team search input keying & toolbar { hold: 'none' } ----------

test('#47: toggling Team task search and report search unmounts dirty input immediately even during active pointer press', async () => {
  // Minimal browser-faithful DOM with HTML input dirty-value-flag semantics and pointerdown press tracking.
  class DirtyNode {
    contains(n) { for (let p = n; p; p = p.parentNode) if (p === this) return true; return false; }
    remove() {
      if (!this.parentNode) return;
      const i = this.parentNode.childNodes.indexOf(this);
      if (i >= 0) this.parentNode.childNodes.splice(i, 1);
      this.parentNode = this.parentElement = null;
    }
  }
  class DirtyText extends DirtyNode {
    constructor(v) { super(); this.nodeType = 3; this.nodeName = '#text'; this.nodeValue = String(v); this.parentNode = this.parentElement = null; }
    get textContent() { return this.nodeValue; }
    set textContent(v) { this.nodeValue = String(v); }
  }
  const dataAttr = (k) => 'data-' + k.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase());
  const dataKey = (a) => a.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
  class DirtyEl extends DirtyNode {
    constructor(tag) {
      super();
      this.nodeType = 1;
      this.tagName = this.nodeName = tag.toUpperCase();
      this.attrs = {};
      this.childNodes = [];
      this.events = {};
      this.parentNode = this.parentElement = null;
      this.isConnected = true;
      this.scrollTop = 0;
      this.scrollLeft = 0;
      this.style = { setProperty(k, v) { this[k] = v; } };
      this._dirtyValue = false;
      this._value = '';
      this.data = {};
      this.dataset = new Proxy(this.data, {
        set: (o, k, v) => { o[k] = String(v); this.attrs[dataAttr(k)] = String(v); return true; },
        deleteProperty: (o, k) => { delete o[k]; delete this.attrs[dataAttr(k)]; return true; },
      });
      this.className = '';
      this.classList = {
        values: new Set(),
        add: (...ns) => { for (const n of ns) this.classList.values.add(n); this.className = [...this.classList.values].join(' '); this.attrs.class = this.className; },
        contains: (n) => this.classList.values.has(n),
        toggle: (n, f) => { if (f ?? !this.classList.values.has(n)) this.classList.values.add(n); else this.classList.values.delete(n); this.className = [...this.classList.values].join(' '); this.attrs.class = this.className; },
      };
    }
    get children() { return this.childNodes.filter((c) => c.nodeType === 1); }
    get value() { return this._value; }
    set value(v) { this._dirtyValue = true; this._value = String(v); }
    get attributes() { return Object.entries(this.attrs).map(([name, value]) => ({ name, localName: name, namespaceURI: null, value })); }
    setAttribute(k, v) {
      this.attrs[k] = String(v);
      // Real HTML spec: setting the `value` content attribute does NOT update `.value` once dirty!
      if (k === 'value' && this.tagName === 'INPUT' && !this._dirtyValue) this._value = String(v);
      if (k.startsWith('data-')) this.data[dataKey(k)] = String(v);
      if (k === 'class') { this.className = String(v); this.classList.values = new Set(this.className.split(/\s+/).filter(Boolean)); }
    }
    setAttributeNS(_ns, k, v) { this.setAttribute(k, v); }
    getAttribute(k) { return this.attrs[k] ?? null; }
    getAttributeNS(_ns, k) { return this.getAttribute(k); }
    hasAttributeNS(_ns, k) { return this.getAttribute(k) !== null; }
    removeAttribute(k) { delete this.attrs[k]; if (k.startsWith('data-')) delete this.data[dataKey(k)]; }
    removeAttributeNS(_ns, k) { this.removeAttribute(k); }
    append(...kids) { for (const k of kids) this.insertBefore(k instanceof DirtyNode ? k : new DirtyText(k), null); }
    replaceChildren(...kids) { for (const c of this.childNodes) c.parentNode = c.parentElement = null; this.childNodes = []; this.append(...kids); }
    insertBefore(node, ref) {
      if (node.parentNode) node.remove();
      node.parentNode = node.parentElement = this;
      const i = ref ? this.childNodes.indexOf(ref) : -1;
      if (i < 0) this.childNodes.push(node); else this.childNodes.splice(i, 0, node);
      return node;
    }
    addEventListener(t, fn) { (this.events[t] ||= []).push(fn); }
    matches(sel) {
      return sel.split(',').some((s) => {
        s = s.trim();
        if (s.startsWith('.')) return this.classList.contains(s.slice(1));
        const dm = s.match(/^\[data-([a-z-]+)="([^"]*)"\]$/);
        if (dm) return this.dataset[dataKey('data-' + dm[1])] === dm[2];
        return this.tagName === s.toUpperCase();
      });
    }
    querySelectorAll(sel) {
      const walk = (n) => [n, ...(n.childNodes || []).flatMap(walk)];
      return walk(this).slice(1).filter((n) => n instanceof DirtyEl && n.matches(sel));
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
    focus() { doc.activeElement = this; }
    scrollIntoView() {}
    click() {
      for (const fn of docEvents.get('click') || []) fn({ target: this, button: 0 });
      for (const fn of this.events.click || []) fn({ target: this, currentTarget: this, preventDefault() {}, stopPropagation() {} });
    }
    set innerHTML(v) { this._raw = v; this.replaceChildren(); }
    set textContent(v) { this.replaceChildren(new DirtyText(v)); }
    get textContent() { return this.childNodes.map((c) => c.textContent).join(''); }
  }
  const docEvents = new Map();
  const doc = {
    activeElement: null,
    createElement: (tag) => new DirtyEl(tag),
    createElementNS: (_ns, tag) => new DirtyEl(tag),
    createTextNode: (t) => new DirtyText(t),
    addEventListener: (t, fn) => {
      let list = docEvents.get(t);
      if (!list) { list = []; docEvents.set(t, list); }
      list.push(fn);
    },
  };
  const ctx = vm.createContext({
    document: doc,
    window: { addEventListener() {} },
    navigator: { platform: 'Linux' },
    Node: DirtyNode,
    Element: DirtyEl,
    CSS: { escape: (s) => s },
    console, setTimeout, clearTimeout, AbortController,
    performance: { now: () => 0 },
  });
  const base = fileURLToPath(new URL('../../js', import.meta.url));
  const cache = new Map();
  const synth = (spec, exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context: ctx, identifier: spec });
  const stubs = {
    './api.js': { apiFor: () => ({ teamReportSearch: async () => ({ workspace: 'w1', run: 'lead', query: '', history: false, rows: [], total: 0 }) }) },
    './host-client.js': { activeHostID: () => 'host-a', workspaceKey: (h, w) => `${h}:${w}`, hostOf: () => 'host-a', isHostID: () => true },
    './page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    './clipboard.js': { copyText: async () => {} },
    './state.js': { app: { wsId: 'w1', ws: { id: 'w1', roots: [] }, ui: { ctx: 'root:/r' } } },
    './images.js': { previewArtifact: async () => {} },
    './ui.js': { toastError: noop, toast: noop },
    './perf.js': { count: noop },
    './caps.js': { hasCap: () => false, CAP: { editor: 'editor' } },
  };
  const resolveMod = (spec, ref) => {
    if (stubs[spec]) {
      if (!cache.has(spec)) cache.set(spec, synth(spec, stubs[spec]));
      return cache.get(spec);
    }
    const file = resolve(ref ? resolve(new URL(ref).pathname, '..') : base, spec);
    const id = pathToFileURL(file).href;
    if (cache.has(id)) return cache.get(id);
    const mod = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context: ctx, identifier: id });
    cache.set(id, mod);
    return mod;
  };
  const load = async (spec) => {
    const mod = resolveMod(spec, null);
    if (mod.status === 'unlinked') await mod.link((s, r) => resolveMod(s, r.identifier));
    if (mod.status === 'linked') await mod.evaluate();
    return mod.namespace;
  };

  const wsMod = await load('./team-workspace.js');
  const rsMod = await load('./team-report-search.js');

  const pane = {
    run: 'lead',
    disposed: false,
    teamQuery: '',
    teamStateFilter: 'all',
    teamViewMode: 'tree',
    teamLayout: 'list',
    teamCollapsed: new Set(),
    teamModelCollapsed: new Set(),
    teamHistoryOpen: false,
    teamReportSearch: null,
    teamSearchComposing: false,
    selected: null,
    body: doc.createElement('div'),
    agent: { run: 'lead', title: 'Lead', state: 'working', context: 'root:/r' },
    back() {},
    openMember() {},
    renderSummary() {
      const wrap = doc.createElement('div');
      wsMod.renderTeamWorkspace(pane, wrap, {
        name: 'Lead',
        renderLead: () => doc.createElement('div'),
        renderMember: () => doc.createElement('div'),
        fileContext: () => 'root:/r',
        createReportSearch: () => new rsMod.TeamReportSearch(pane),
      });
      const next = wrap.children[0];
      if (!pane.body.children.length) {
        pane.body.append(next);
      } else {
        wsMod.reconcileTeamWorkspace(pane.body.children[0], next);
      }
    },
  };
  pane.renderSummary();

  // 1. User types "auth" into task search (sets dirty value flag on <input>).
  const taskInput = pane.body.querySelector('[data-key="team-search"]');
  assert.equal(taskInput._key, 'team-search');
  taskInput.value = 'auth';
  for (const fn of taskInput.events.input || []) fn({ currentTarget: taskInput });
  assert.equal(pane.teamQuery, 'auth');
  // Re-rendering in the same mode keeps the exact same <input> DOM element (IME/focus safe).
  pane.renderSummary();
  assert.equal(pane.body.querySelector('[data-key="team-search"]'), taskInput, 'same-mode render preserves input node');

  // 2. User mouse-clicks 「汇报与文件」 (pointerdown sets util.js `press` before click runs).
  const toggleBtn = pane.body.querySelector('[data-key="team-report-mode"]');
  for (const fn of docEvents.get('pointerdown') || []) fn({ button: 0, target: toggleBtn });
  toggleBtn.click();

  const reportInput = pane.body.querySelector('[data-key="team-report-query"]');
  assert.ok(reportInput, 'report search input mounted immediately during mouse click (not deferred by press hold)');
  assert.notEqual(reportInput, taskInput, 'dirty task input unmounted instead of reused');
  assert.equal(reportInput._key, 'team-report-query');
  assert.equal(reportInput.getAttribute('inert'), null, 'no transient inert shell');
  assert.equal(reportInput.value, '', 'report search input starts clean, not stuck with "auth"');
  assert.equal(doc.activeElement, reportInput, 'report search input receives focus immediately');

  // 3. User types "foo" in report search and presses Escape -> returns to task search with "auth", never "foo".
  reportInput.value = 'foo';
  for (const fn of reportInput.events.input || []) fn({ currentTarget: reportInput });
  assert.equal(pane.teamReportSearch.query, 'foo');
  for (const fn of reportInput.events.keydown || []) fn({ key: 'Escape', preventDefault() {} });

  const restoredTaskInput = pane.body.querySelector('[data-key="team-search"]');
  assert.ok(restoredTaskInput);
  assert.notEqual(restoredTaskInput, reportInput);
  assert.equal(restoredTaskInput.value, 'auth', 'task search shows p.teamQuery, never leaked report query "foo"');
  assert.equal(doc.activeElement, restoredTaskInput);
});

// ---------- Bug #48: W8 sidebar groups cache invalidation on pressSelect ----------

test('#48: pressSelect invalidates W8 groups cache for remote host rows and cross-project child workspaces', () => {
  const dom = createDOM();
  const counts = {};
  Object.defineProperty(dom.Node.prototype, 'attributes', {
    get() {
      const attrs = new Map(this.attrs);
      for (const [k, v] of Object.entries(this.dataset)) attrs.set('data-' + k.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase()), v);
      return [...attrs].map(([name, value]) => ({ name, value }));
    },
  });
  dom.Node.prototype.hasAttribute = function (n) { return this.getAttribute(n) !== null; };
  dom.Node.prototype.isEqualNode = function (o) {
    return this.nodeType === o.nodeType && this.tagName === o.tagName && this._text === o._text
      && this.innerHTML === o.innerHTML && this.attributes.length === o.attributes.length
      && this.attributes.every(({ name, value }) => o.getAttribute(name) === value)
      && this.childNodes.length === o.childNodes.length && this.childNodes.every((n, i) => n.isEqualNode(o.childNodes[i]));
  };
  dom.Node.prototype.insertBefore = function (node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    this.childNodes.splice(at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.hidden = false;

  const app = {
    wsId: 'ws-root',
    settings: { sidebarFollowOnPress: false },
    projectLayout: { groups: [], pinnedWorkspaces: [] },
    projects: [
      { id: 'p-root', name: 'RootProj', path: '/root' },
      { id: 'p-child', name: 'ChildProj', path: '/child' },
      { id: 'p-other', name: 'OtherProj', path: '/other' },
    ],
    workspaces: [
      { id: 'ws-root', projectId: 'p-root', name: 'Root WS', path: '/root/w', roots: [] },
      // Cross-project child workspace: projectId is p-child, parentId is ws-root (cached under host-local|p-root!).
      { id: 'ws-xchild', projectId: 'p-child', parentId: 'ws-root', name: 'Cross Child WS', path: '/child/w', roots: [] },
      { id: 'ws-other', projectId: 'p-other', name: 'Other WS', path: '/other/w', roots: [] },
    ],
    agentsByWs: new Map(),
    git: new Map(),
    restorePending: new Map(),
    ui: { ctx: 'root:/root', selected: [] },
  };
  app.ws = app.workspaces[0];

  const remoteCatalog = {
    projects: [{ id: 'p-rem', name: 'RemoteProj', path: '/rem' }],
    workspaces: [{ id: 'ws-rem', projectId: 'p-rem', name: 'Remote WS', path: '/rem/w', roots: [] }],
  };
  const termSrc = readJs('terminals.js');
  const statusSrc = termSrc.slice(termSrc.indexOf('const STATUS_CLASS = {'), termSrc.indexOf('export { statusText }'));

  const sandbox = {
    ...dom, ...model, ...subagents, ...states, ...times, ...insight, app, console,
    navigator: { platform: 'Linux' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => 'host-local'); } },
    activeHostID: () => 'host-local',
    hostFocused: (id) => id === 'host-local',
    stampHost: (r) => r,
    hostViews: () => [
      { id: 'host-local', name: 'Local', kind: 'local', online: true },
      { id: 'host-remote', name: 'Remote', kind: 'remote', online: true },
    ],
    catalogOf: (id) => (id === 'host-remote' ? remoteCatalog : null),
    catalogIssue: () => null, authFailed: () => false, stateText: () => '', ageText: () => '',
    workspaceLineage, visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText, earlyEnd, endReason,
    askText, unmanagedAgents, captureFocusTarget, findFocusTarget, createImeGuard, bindImeGuard,
    toggleProjectPin: noop, projectPinItems: () => [],
    count: (k) => { counts[k] = (counts[k] || 0) + 1; },
    hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: () => 1, clearTimeout: noop, setInterval: () => 1, clearInterval: noop,
    storageSlot: (b, h) => `${b}:${h}`, setRunTags: noop,
    currentTerminalId: () => null, terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: noop, showOnPress: noop,
    sameHostID: (a, b) => a === b, isFocusedWs: (w) => w.id === app.wsId, workspaceSettling: () => false,
    openTerminal: async () => true, focusPaths: (w) => w.roots.map((r) => r.path),
    opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: noop, workspaceStatusLabel: (s) => s,
    planOf: noop, continueChip: noop, scheduledText: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, bgTasks: () => [], bgTasksOpen: () => false, ...taskModel, awayTip: noop, shortcutOf: () => '',
    externalSessionsGroup: () => dom.document.createElement('details'),
    apiFor: () => ({ allTerminals: async () => [] }),
    openFocusPicker: noop, unseenIn: () => [], markSeen: async () => 0,
  };
  const context = vm.createContext(sandbox);
  vm.runInContext(
    stripEsm(readJs('util.js')) + '\n' + stripEsm(statusSrc) + '\n' + stripEsm(readJs('sidebar.js')) + `
      this.api = {
        init: () => { const n = h('aside'); document.body.append(n); initSidebar(n, { pick: () => {} }); },
        render, getTree: () => treeEl,
      };
    `,
    context,
    { filename: 'r38-sidebar-w8.fixture.js' },
  );
  sandbox.api.init();
  sandbox.api.render();

  const tree = sandbox.api.getTree();
  const findWsRow = (wsID) => tree.querySelector(`.ws-card[data-ws-card="${wsID}"] .ws-row`);

  // Case 1: Remote host workspace row pressed, click fails/no-ops (hooks.pick doesn't switch), next render must revert aria-selected.
  const remoteRow = findWsRow('ws-rem');
  const rootRow = findWsRow('ws-root');
  assert.equal(rootRow.getAttribute('aria-selected'), 'true');
  assert.equal(remoteRow.getAttribute('aria-selected'), 'false');

  dom.dispatch(remoteRow, 'pointerdown', { pointerType: 'mouse', button: 0 });
  assert.equal(remoteRow.getAttribute('aria-selected'), 'true', 'pressSelect highlights remote row');
  // Simulate release click clearing `pressed` while hooks.pick cancels/fails.
  dom.dispatch(remoteRow, 'click', { detail: 1 });
  for (const k of Object.keys(counts)) delete counts[k];
  sandbox.api.render();
  assert.equal(findWsRow('ws-rem').getAttribute('aria-selected'), 'false', 'remote row does not keep stale aria-selected');
  assert.equal(findWsRow('ws-root').getAttribute('aria-selected'), 'true', 'actual active row restores aria-selected');
  assert.ok((counts['patch.sidebarGroupKept'] || 0) >= 1, 'unrelated project groups still hit W8 cache');

  // Case 2: Cross-project child workspace row (ws.projectId='p-child', cached in W8 under host-local|p-root).
  const xchildRow = findWsRow('ws-xchild');
  assert.ok(xchildRow, 'cross-project child workspace rendered under root project');
  dom.dispatch(xchildRow, 'pointerdown', { pointerType: 'mouse', button: 0 });
  assert.equal(xchildRow.getAttribute('aria-selected'), 'true');
  dom.dispatch(xchildRow, 'click', { detail: 1 });
  sandbox.api.render();
  assert.equal(findWsRow('ws-xchild').getAttribute('aria-selected'), 'false', 'cross-project child does not keep stale aria-selected');
  assert.equal(findWsRow('ws-root').getAttribute('aria-selected'), 'true');
});

// ---------- R14: unpress() invalidates W8 caches and triggers renderSoon() after intervening render ----------

test('R14: unpress() invalidates row/card/group W8 caches and reconciles via renderSoon() when a render occurred during press', () => {
  const dom = createDOM();
  const counts = {};
  const scheduled = [];
  let nextTimer = 0;
  Object.defineProperty(dom.Node.prototype, 'attributes', {
    get() {
      const attrs = new Map(this.attrs);
      for (const [k, v] of Object.entries(this.dataset)) attrs.set('data-' + k.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase()), v);
      return [...attrs].map(([name, value]) => ({ name, value }));
    },
  });
  dom.Node.prototype.hasAttribute = function (n) { return this.getAttribute(n) !== null; };
  dom.Node.prototype.isEqualNode = function (o) {
    return this.nodeType === o.nodeType && this.tagName === o.tagName && this._text === o._text
      && this.innerHTML === o.innerHTML && this.attributes.length === o.attributes.length
      && this.attributes.every(({ name, value }) => o.getAttribute(name) === value)
      && this.childNodes.length === o.childNodes.length && this.childNodes.every((n, i) => n.isEqualNode(o.childNodes[i]));
  };
  dom.Node.prototype.insertBefore = function (node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    this.childNodes.splice(at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.hidden = false;

  const app = {
    wsId: 'ws-1',
    settings: { sidebarFollowOnPress: false },
    projectLayout: { groups: [], pinnedWorkspaces: [] },
    projects: [
      { id: 'p-1', name: 'Proj1', path: '/p1' },
      { id: 'p-2', name: 'Proj2', path: '/p2' },
      { id: 'p-3', name: 'Proj3', path: '/p3' },
    ],
    workspaces: [
      { id: 'ws-1', projectId: 'p-1', name: 'WS 1', path: '/p1/w', roots: [] },
      { id: 'ws-2', projectId: 'p-2', name: 'WS 2', path: '/p2/w', roots: [] },
      { id: 'ws-3', projectId: 'p-3', name: 'WS 3', path: '/p3/w', roots: [] },
    ],
    agentsByWs: new Map(),
    git: new Map(),
    restorePending: new Map(),
    ui: { ctx: 'root:/p1', selected: [] },
  };
  app.ws = app.workspaces[0];

  const termSrc = readJs('terminals.js');
  const statusSrc = termSrc.slice(termSrc.indexOf('const STATUS_CLASS = {'), termSrc.indexOf('export { statusText }'));
  const sandbox = {
    ...dom, ...model, ...subagents, ...states, ...times, ...insight, app, console,
    navigator: { platform: 'Linux' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => 'host-local'); } },
    activeHostID: () => 'host-local',
    hostFocused: (id) => id === 'host-local',
    stampHost: (r) => r,
    hostViews: () => [{ id: 'host-local', name: 'Local', kind: 'local', online: true }],
    catalogOf: () => null, catalogIssue: () => null, authFailed: () => false,
    stateText: () => '', ageText: () => '',
    workspaceLineage, visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText, earlyEnd, endReason,
    askText, unmanagedAgents, captureFocusTarget, findFocusTarget, createImeGuard, bindImeGuard,
    toggleProjectPin: noop, projectPinItems: () => [],
    count: (k) => { counts[k] = (counts[k] || 0) + 1; },
    hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: (fn) => { const id = ++nextTimer; scheduled.push({ id, fn }); return id; },
    clearTimeout: (id) => { const i = scheduled.findIndex((t) => t.id === id); if (i >= 0) scheduled.splice(i, 1); },
    setInterval: () => 1, clearInterval: noop,
    storageSlot: (b, h) => `${b}:${h}`, setRunTags: noop,
    currentTerminalId: () => null, terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: noop, showOnPress: noop,
    sameHostID: (a, b) => a === b, isFocusedWs: (w) => w.id === app.wsId, workspaceSettling: () => false,
    openTerminal: async () => true, focusPaths: (w) => w.roots.map((r) => r.path),
    opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: noop, workspaceStatusLabel: (s) => s,
    planOf: noop, continueChip: noop, scheduledText: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, bgTasks: () => [], bgTasksOpen: () => false, ...taskModel, awayTip: noop, shortcutOf: () => '',
    externalSessionsGroup: () => dom.document.createElement('details'),
    apiFor: () => ({ allTerminals: async () => [] }),
    openFocusPicker: noop, unseenIn: () => [], markSeen: async () => 0,
  };
  const context = vm.createContext(sandbox);
  vm.runInContext(
    stripEsm(readJs('util.js')) + '\n' + stripEsm(statusSrc) + '\n' + stripEsm(readJs('sidebar.js')) + `
      this.api = {
        init: () => { const n = h('aside'); document.body.append(n); initSidebar(n, { pick: () => {} }); },
        render, getTree: () => treeEl,
      };
    `,
    context,
    { filename: 'r38-sidebar-r14.fixture.js' },
  );
  sandbox.api.init();
  sandbox.api.render();

  const tree = sandbox.api.getTree();
  const rowOf = (id) => tree.querySelector(`.ws-card[data-ws-card="${id}"] .ws-row`);
  const flushSoon = () => { while (scheduled.length) scheduled.shift().fn(); };

  // Scenario 1: >600ms long press — render() runs while pressed after model switched ws-1 -> ws-3, then pointercancel fires.
  const r1 = rowOf('ws-1');
  const r2 = rowOf('ws-2');
  dom.dispatch(r2, 'pointerdown', { pointerType: 'mouse', button: 0 });
  dom.dispatch(r2, 'focusin', {});
  assert.equal(r1.getAttribute('aria-selected'), 'false');
  assert.equal(r2.getAttribute('aria-selected'), 'true');
  // Model changes to ws-3 and an intervening render() runs (re-populating W8 caches while keeping connected r1 in place).
  app.wsId = 'ws-3';
  app.ws = app.workspaces[2];
  sandbox.api.render();
  assert.equal(rowOf('ws-1'), r1, 'r1 stayed connected across intervening render');
  assert.equal(r1.getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-3').getAttribute('aria-selected'), 'true');
  scheduled.length = 0;

  // pointercancel triggers unpress(): mutates r1 back, invalidates W8 caches, and schedules renderSoon()!
  dom.dispatch(dom.document, 'pointercancel', {});
  assert.ok(scheduled.length > 0, 'unpress() schedules renderSoon() when an intervening render occurred');
  flushSoon();
  assert.equal(rowOf('ws-1').getAttribute('aria-selected'), 'false', 'duplicate aria-selected on ws-1 reconciled immediately');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-3').getAttribute('aria-selected'), 'true');

  // Scenario 2: Model switched to the pressed row (ws-3 -> ws-2) before intervening render, then pointercancel fires.
  const r2b = rowOf('ws-2');
  dom.dispatch(r2b, 'pointerdown', { pointerType: 'mouse', button: 0 });
  dom.dispatch(r2b, 'focusin', {});
  app.wsId = 'ws-2';
  app.ws = app.workspaces[1];
  sandbox.api.render();
  scheduled.length = 0;
  dom.dispatch(dom.document, 'pointercancel', {});
  assert.ok(scheduled.length > 0, 'unpress() schedules renderSoon() to repair inverted selection');
  flushSoon();
  assert.equal(rowOf('ws-1').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'true', 'active ws-2 selection restored after unpress()');
  assert.equal(rowOf('ws-3').getAttribute('aria-selected'), 'false');

  // Scenario 3: Normal press + cancel with NO intervening render does NOT schedule an extra renderSoon().
  const r1b = rowOf('ws-1');
  dom.dispatch(r1b, 'pointerdown', { pointerType: 'mouse', button: 0 });
  dom.dispatch(r1b, 'focusin', {});
  scheduled.length = 0;
  dom.dispatch(dom.document, 'pointercancel', {});
  assert.equal(scheduled.length, 0, 'no redundant renderSoon() when no render ran during press');
  assert.equal(rowOf('ws-1').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'true');
});

// ---------- Bug #49: agentTerminalCache validator invalidation & 304 race ----------

test('#49: in-place mutations clear _etag/_json and refreshAgentTerminals recovers from in-flight 304', async () => {
  const sidebarSrc = readJs('sidebar.js');
  const listenersStart = sidebarSrc.indexOf("  bus.on('terminal-title'");
  const listenersEnd = sidebarSrc.indexOf('  setInterval(', listenersStart);
  const refreshStart = sidebarSrc.indexOf('export async function refreshAgentTerminals()');
  const refreshEnd = sidebarSrc.indexOf('export function currentTree', refreshStart);
  assert.ok(listenersStart > 0 && listenersEnd > listenersStart);
  assert.ok(refreshStart > 0 && refreshEnd > refreshStart);

  const host = 'host-1';
  const listeners = new Map();
  const emitted = [];
  const sentEtags = [];
  const cache = new HostScopedMap(() => host);
  let renders = 0;
  let responder;

  const sandbox = {
    document: { hidden: false },
    activeHostID: () => host,
    hostFocused: () => true,
    treeEl: {},
    renderSoon: () => { renders++; },
    stampHost: (rows) => rows,
    agentTerminalCache: cache,
    acknowledgeWaiting: states.acknowledgeWaiting,
    bus: {
      on: (ev, fn) => listeners.set(ev, fn),
      emit: (ev, ...args) => emitted.push([ev, ...args]),
    },
    apiFor: () => ({
      allTerminals: async (opts) => {
        sentEtags.push(opts?.conditional?.etag || '');
        return responder(opts);
      },
    }),
  };
  vm.runInNewContext(
    `'use strict';\nlet terminalSeq=0, terminalRead=null, terminalMissed=false;\n(() => {\n${sidebarSrc.slice(listenersStart, listenersEnd)}\n})();\n`
    + sidebarSrc.slice(refreshStart, refreshEnd).replace('export ', '')
    + '\nthis.refreshAgentTerminals = refreshAgentTerminals;',
    sandbox,
  );

  const serverRow = () => ([
    { id: 't1', title: 'Server Title', agent: { run: 'r1', state: 'done', stateStartedAt: '2026-11-01T00:00:00Z', unread: true } },
    { id: 't2', title: 'CLI', unmanaged: { engine: 'claude', state: 'done', unread: true } },
  ]);

  // 1. Initial 200 OK caches _etag and configurable _json.
  responder = async () => ({ notModified: false, etag: '"e1"', data: serverRow() });
  await sandbox.refreshAgentTerminals();
  assert.equal(cache.get('all')._etag, '"e1"');
  assert.equal(typeof cache.get('all')._json, 'string');

  // 2. Optimistic agent-seen mutates in place and clears both _etag and _json without throwing in strict mode.
  listeners.get('agent-seen')({ hostID: host, run: 'r1', state: 'done', stateStartedAt: '2026-11-01T00:00:00Z' });
  assert.equal(cache.get('all')[0].agent.unread, false);
  assert.equal(cache.get('all')._etag, undefined);
  assert.equal(cache.get('all')._json, undefined);

  // 3. Next refresh sends empty etag (no 304) and reconciles back to server's unread: true (POST /seen failed).
  sentEtags.length = 0;
  responder = async () => ({ notModified: false, etag: '"e1"', data: serverRow() });
  await sandbox.refreshAgentTerminals();
  assert.deepEqual(sentEtags, [''], 'invalidated cache does not send stale If-None-Match');
  assert.equal(cache.get('all')[0].agent.unread, true, 'server snapshot reconciles failed optimistic seen');

  // 4. terminal-title and terminal-seen also clear _etag and _json.
  listeners.get('terminal-title')({ hostID: host, id: 't1', title: 'Local Title' });
  assert.equal(cache.get('all')._etag, undefined);
  assert.equal(cache.get('all')._json, undefined);
  await sandbox.refreshAgentTerminals();
  assert.equal(cache.get('all')[0].title, 'Server Title', 'reconciles title against server');

  listeners.get('terminal-seen')({ hostID: host, id: 't2', waitingIDs: [] });
  assert.equal(cache.get('all')[1].unmanaged.unread, false);
  assert.equal(cache.get('all')._etag, undefined);
  assert.equal(cache.get('all')._json, undefined);
  await sandbox.refreshAgentTerminals();
  assert.equal(cache.get('all')[1].unmanaged.unread, true, 'reconciles unmanaged seen against server');

  // 5. In-flight 304 race: agent-seen mutates cache while conditional GET ("e1") is in flight.
  sentEtags.length = 0;
  let resolveFirst;
  let calls = 0;
  responder = () => {
    calls++;
    if (calls === 1) return new Promise((r) => { resolveFirst = r; });
    return Promise.resolve({ notModified: false, etag: '"e1"', data: serverRow() });
  };
  const inflight = sandbox.refreshAgentTerminals();
  // Mutate while GET #1 (sent with "e1") is in flight.
  listeners.get('agent-seen')({ hostID: host, run: 'r1', state: 'done', stateStartedAt: '2026-11-01T00:00:00Z' });
  assert.equal(cache.get('all')[0].agent.unread, false);
  // Server answers 304 Not Modified to GET #1 -> must immediately issue unconditional recovery GET #2!
  resolveFirst({ notModified: true, etag: '"e1"' });
  await inflight;
  assert.deepEqual(sentEtags, ['"e1"', ''], 'in-flight 304 triggers immediate unconditional recovery read');
  assert.equal(cache.get('all')[0].agent.unread, true, 'recovery read restores authoritative server state');
  assert.ok(renders > 0);
});

// ---------- Bug #50: seen-all.js { match } forwarding ----------

test('#50: seen-all.js unseenIn and markSeen forward optional { match } predicate while keeping default 30m cutoff', async () => {
  const host = 'host-a';
  const oldAt = new Date(Date.now() - 120 * 60e3).toISOString();
  const oldCard = { run: 'r-old', state: 'done', unread: true, stateStartedAt: oldAt, hostID: host };
  const seenCalls = [];
  const agentsByWs = new HostScopedMap(() => host);
  agentsByWs.set('w1', [oldCard]);
  const agents = new HostScopedMap(() => host);

  const ctx = vm.createContext({ console, Date, Map, Set, Object, Array, Promise });
  const base = fileURLToPath(new URL('../../js', import.meta.url));
  const cache = new Map();
  const synth = (spec, exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context: ctx, identifier: spec });
  const stubs = {
    './state.js': { app: { agentsByWs, agents } },
    './api.js': { apiFor: () => ({ agentSeen: async (run) => { seenCalls.push(run); } }) },
    './host-client.js': { activeHostID: () => host, HostScopedMap, sameHostID: (a, b) => a === b },
    './util.js': { bus: { on: noop, emit: noop } },
    './ui.js': { toast: noop },
  };
  const resolveMod = (spec, ref) => {
    if (stubs[spec]) {
      if (!cache.has(spec)) cache.set(spec, synth(spec, stubs[spec]));
      return cache.get(spec);
    }
    const file = resolve(ref ? resolve(new URL(ref).pathname, '..') : base, spec);
    const id = pathToFileURL(file).href;
    if (cache.has(id)) return cache.get(id);
    const mod = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context: ctx, identifier: id });
    cache.set(id, mod);
    return mod;
  };
  const load = async (spec) => {
    const mod = resolveMod(spec, null);
    if (mod.status === 'unlinked') await mod.link((s, r) => resolveMod(s, r.identifier));
    if (mod.status === 'linked') await mod.evaluate();
    return mod.namespace;
  };

  const seenAll = await load('./seen-all.js');
  // Without match: default 30m cutoff excludes 120m-old card.
  assert.deepEqual(seenAll.unseenIn([oldCard]), []);
  assert.equal(await seenAll.markSeen([oldCard]), 0);
  assert.deepEqual(seenCalls, []);

  // With custom match predicate: includes and marks 120m-old card.
  const match = (a) => !!a && a.state === 'done' && a.unread === true;
  assert.deepEqual(seenAll.unseenIn([oldCard], { match }), [oldCard]);
  assert.equal(await seenAll.markSeen([oldCard], { match }), 1);
  assert.deepEqual(seenCalls, ['r-old']);
  assert.equal(oldCard.unread, false);
});

// ---------- Bug #51: Editor Focus Mode rightPanel, hideFrames & focusCode ----------

test('#51 / R09: setCodeFocus preserves/restores rightPanel, clears codeFocused on rightPanel switch, and keeps toggleCode/focusCode/toggleCodeFocus consistent', async () => {
  const mainSrc = readJs('main.js');
  const emitStart = mainSrc.indexOf('let lastCodeVisible = null;');
  const emitEnd = mainSrc.indexOf('let refitRaf = 0;', emitStart);
  const toggleStart = mainSrc.indexOf('function toggleCode(force)');
  const toggleEnd = mainSrc.indexOf('// ---------- settings page', toggleStart);
  const rightPanelStart = mainSrc.indexOf("bus.on('right-panel'");
  const rightPanelEnd = mainSrc.indexOf("bus.on('toggle-code-focus'", rightPanelStart);
  const focusCmdLine = mainSrc.match(/C\('focusCode'[^\n]+/)?.[0];
  assert.ok(emitStart > 0 && emitEnd > emitStart);
  assert.ok(toggleStart > 0 && toggleEnd > toggleStart);
  assert.ok(rightPanelStart > 0 && rightPanelEnd > rightPanelStart);
  assert.ok(focusCmdLine);

  const codeFixture = loadCodeFixture();
  const app = codeFixture.app;
  app.projects = [{ id: 'p1', name: 'P1' }];
  app.ui = {
    ctx: 'root:/repo/a',
    codeHidden: false,
    codeFocused: false,
    codeFocusRestore: null,
    sidebarHidden: false,
    sizes: { sidebar: 240, code: 0.45 },
    editorTabs: { tabs: [], active: null },
  };
  app.settings.rightPanel = 'files';

  const makeEl = () => ({
    hidden: false,
    clientWidth: 1200,
    style: { setProperty() {} },
    attrs: {},
    classes: new Set(),
    classList: { toggle(k, v) { if (v) this.classes.add(k); else this.classes.delete(k); } },
    setAttribute(k, v) { this.attrs[k] = v; },
    tabIndex: 0,
  });
  const el = () => {
    const n = makeEl();
    n.classList.classes = n.classes;
    return n;
  };
  const emittedCodeVis = [];
  const emittedFocus = [];
  let codeFocusCalls = 0;
  let askEditorCalls = 0;
  let termFocusCalls = 0;
  let refitRaf = 0;

  codeFixture.bus.on('code-visibility', (v) => emittedCodeVis.push(v));
  codeFixture.bus.on('code-focus', (v) => emittedFocus.push(v));

  const files = {
    rightPanel: () => app.settings.rightPanel || 'files',
    setRightPanel: (mode) => {
      app.settings.rightPanel = mode;
      codeFixture.bus.emit('right-panel', mode);
    },
  };
  const commands = new Map();
  const sandbox = {
    app,
    files,
    bus: codeFixture.bus,
    hasCap: () => true,
    CAP: { editor: 'editor' },
    ensureEditorTabs: () => app.ui.editorTabs,
    codeColumnVisible: (u, projects) => projects > 0 && !u.codeHidden,
    setSidebarWidth: noop,
    sideWidth: () => 240,
    settings: { settingsOpen: () => false, closeSettings: noop },
    term: { terminalHasFocus: () => false, focusCurrent: () => { termFocusCalls++; }, refitAll: noop },
    captureFocusTarget: () => null,
    findFocusTarget: () => null,
    saveUiNow: noop,
    askEditor: () => { askEditorCalls++; },
    code: {
      show: () => codeFixture.code.show(),
      focus: () => { codeFocusCalls++; return true; },
    },
    mainEl: Object.assign(el(), { dataset: {} }),
    sideEl: el(),
    codeEl: el(),
    fileEl: el(),
    openEditor: el(),
    filesPane: el(),
    historyPane: el(),
    sashFiles: el(),
    sashLeft: el(),
    sashCode: el(),
    delegatesPane: el(),
    panelTabs: ['files', 'history', 'delegates'].map(panel => Object.assign(el(), { dataset: { panel } })),
    document: { body: el(), activeElement: null },
    requestAnimationFrame: (fn) => { fn(); return 1; },
    setTimeout: (fn) => { fn(); return 1; },
    C: (id, _title, runFn) => commands.set(id, runFn),
    needWs: () => !!app.ws,
    refitRaf,
  };
  vm.runInNewContext(
    mainSrc.slice(emitStart, emitEnd) + '\n'
    + mainSrc.slice(toggleStart, toggleEnd) + '\n'
    + mainSrc.slice(rightPanelStart, rightPanelEnd) + '\n'
    + focusCmdLine + '\n'
    + 'this.run = { applyLayout, toggleCode, setCodeFocus, toggleCodeFocus };',
    sandbox,
    { filename: 'r38-main-focus.fixture.js' },
  );

  // Open an editor tab so vscode.js creates a real frame when shown.
  await codeFixture.code.selectRoot('root:/repo/a', '/repo/a');
  // Start in default rightPanel: 'files', codeHidden: false.
  files.setRightPanel('files');
  emittedCodeVis.length = 0;

  // 1. Enter focus mode from rightPanel: 'files'.
  assert.equal(sandbox.run.setCodeFocus(true), true);
  assert.equal(files.rightPanel(), 'editor');
  assert.deepEqual({ ...app.ui.codeFocusRestore }, { codeHidden: false, sidebarHidden: false, rightPanel: 'files' });
  const frame = [...codeFixture.code.frames.values()][0];
  await frame.ready;
  assert.equal(frame.wrap.hidden, false, 'frame visible in focus mode');
  assert.equal(frame.hiddenAt, null, 'frame hiddenAt cleared while shown');

  // 1b (R09): toggleCode(true) while focused MUST keep the focused editor visible (never restore back.rightPanel 'files').
  assert.equal(sandbox.run.toggleCode(true), true);
  assert.equal(files.rightPanel(), 'editor', 'toggleCode(true) in focus mode keeps rightPanel on editor');
  assert.equal(app.ui.codeFocused, true, 'toggleCode(true) in focus mode stays focused');
  assert.equal(frame.wrap.hidden, false, 'frame stays visible');

  // 2. Exit focus mode -> restores rightPanel to 'files', emits code-visibility: false (never true), hides frame!
  emittedCodeVis.length = 0;
  assert.equal(sandbox.run.setCodeFocus(false), true);
  assert.equal(files.rightPanel(), 'files', 'prior rightPanel ("files") restored');
  assert.deepEqual(emittedCodeVis, [false], 'emits code-visibility false, no false true trailing emission');
  assert.equal(frame.wrap.hidden, true, 'VS Code frame hidden via hideFrames()');
  assert.equal(typeof frame.hiddenAt, 'number', 'frame marked hiddenAt for idle eviction');

  // 3. Enter from rightPanel: 'history' and exit -> restores 'history'.
  files.setRightPanel('history');
  sandbox.run.setCodeFocus(true);
  assert.equal(files.rightPanel(), 'editor');
  sandbox.run.setCodeFocus(false);
  assert.equal(files.rightPanel(), 'history', 'prior rightPanel ("history") restored');
  assert.equal(frame.wrap.hidden, true);

  // 4. Enter from rightPanel: 'editor' with codeHidden: true -> exit restores codeHidden: true AND hides frame!
  files.setRightPanel('editor');
  app.ui.codeHidden = true;
  sandbox.run.setCodeFocus(true);
  await new Promise((r) => setImmediate(r));
  assert.equal(app.ui.codeHidden, false);
  assert.equal(frame.wrap.hidden, false);
  assert.equal(frame.hiddenAt, null);
  emittedCodeVis.length = 0;
  sandbox.run.setCodeFocus(false);
  assert.equal(app.ui.codeHidden, true);
  assert.equal(files.rightPanel(), 'editor');
  assert.deepEqual(emittedCodeVis, [false]);
  assert.equal(frame.wrap.hidden, true, 'codeHidden: true exit hides frame via code.show() -> hideFrames()');
  assert.equal(typeof frame.hiddenAt, 'number');

  // 5 (R09): Switching rightPanel away from 'editor' while focused clears codeFocused without stealing focus,
  // and immediately allows focusCode, toggleCode(true), toggleCode(), toggleCodeFocus(), and setRightPanel('editor').
  files.setRightPanel('none');
  app.ui.codeHidden = false;
  app.ui.sidebarHidden = true;
  sandbox.run.setCodeFocus(true);
  await new Promise((r) => setImmediate(r));
  assert.equal(app.ui.codeFocused, true);
  termFocusCalls = 0;
  emittedFocus.length = 0;
  files.setRightPanel('files'); // e.g. editor toolbar 「浏览工作区文件」 or focusFileSearch
  assert.equal(app.ui.codeFocused, false, 'right-panel switch away from editor clears codeFocused');
  assert.equal(app.ui.codeFocusRestore, null, 'right-panel switch clears codeFocusRestore');
  assert.equal(app.ui.sidebarHidden, true, 'right-panel switch restores pre-focus sidebarHidden');
  assert.deepEqual(emittedFocus, [false], 'right-panel switch emits code-focus false');
  assert.equal(termFocusCalls, 0, 'right-panel switch does not steal input focus to terminal');
  assert.equal(frame.wrap.hidden, true);
  // focusCode immediately opens & focuses editor!
  codeFocusCalls = 0; askEditorCalls = 0;
  commands.get('focusCode')();
  await new Promise((r) => setImmediate(r));
  assert.equal(files.rightPanel(), 'editor');
  assert.equal(app.ui.codeFocused, false);
  assert.equal(frame.wrap.hidden, false);
  assert.equal(askEditorCalls, 1);
  assert.equal(codeFocusCalls, 1);

  // Switch away from focus mode -> toggleCode(true) immediately opens editor!
  sandbox.run.setCodeFocus(true);
  files.setRightPanel('history');
  assert.equal(app.ui.codeFocused, false);
  sandbox.run.toggleCode(true);
  assert.equal(files.rightPanel(), 'editor');
  assert.equal(app.ui.codeFocused, false);

  // Switch away from focus mode -> toggleCode() (Mod+B) immediately opens editor!
  sandbox.run.setCodeFocus(true);
  files.setRightPanel('files');
  sandbox.run.toggleCode();
  assert.equal(files.rightPanel(), 'editor');
  assert.equal(app.ui.codeHidden, false);

  // Switch away from focus mode -> toggleCodeFocus() (Mod+Shift+E) immediately enters focus mode!
  sandbox.run.setCodeFocus(true);
  files.setRightPanel('files');
  sandbox.run.toggleCodeFocus();
  assert.equal(app.ui.codeFocused, true);
  assert.equal(files.rightPanel(), 'editor');

  // Switch away from focus mode -> setRightPanel('editor') returns to normal split mode (NOT fullscreen focus)!
  files.setRightPanel('files');
  assert.equal(app.ui.codeFocused, false);
  files.setRightPanel('editor');
  assert.equal(app.ui.codeFocused, false);
  assert.equal(sandbox.mainEl.classes.has('code-focus'), false);

  // 6 (R09): Stale cross-workspace / settings-external codeFocused: true while rightPanel !== 'editor' or codeHidden: true.
  app.settings.rightPanel = 'files'; // bypass 'right-panel' event (like workspace switch or settings-external)
  app.ui.codeFocused = true;
  app.ui.codeFocusRestore = { codeHidden: false, sidebarHidden: false, rightPanel: 'files' };
  sandbox.run.toggleCode(true);
  assert.equal(app.ui.codeFocused, false);
  assert.equal(files.rightPanel(), 'editor');
  assert.equal(app.ui.codeHidden, false);

  app.settings.rightPanel = 'editor';
  app.ui.codeHidden = true;
  app.ui.codeFocused = true;
  app.ui.codeFocusRestore = { codeHidden: false, sidebarHidden: false, rightPanel: 'editor' };
  sandbox.run.toggleCode();
  assert.equal(app.ui.codeFocused, false);
  assert.equal(files.rightPanel(), 'editor');
  assert.equal(app.ui.codeHidden, false, 'toggleCode() opens editor even when stale codeFocusRestore had codeHidden: false');

  app.settings.rightPanel = 'files';
  app.ui.codeFocused = true;
  app.ui.codeFocusRestore = { codeHidden: false, sidebarHidden: false, rightPanel: 'files' };
  sandbox.run.toggleCodeFocus();
  assert.equal(app.ui.codeFocused, true, 'toggleCodeFocus() recovers stale codeFocused and enters focus mode');
  assert.equal(files.rightPanel(), 'editor');
});
