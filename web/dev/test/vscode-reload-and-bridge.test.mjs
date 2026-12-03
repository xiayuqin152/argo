import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as contexts from '../../js/contexts.js';
import * as unload from '../../js/editor-unload-model.js';

const noop = () => {};

class FakeEl {
  constructor(tag, props = {}, children = []) {
    this.tag = tag;
    this.children = [];
    this.attrs = {};
    this.style = {};
    this.dataset = {};
    this.listeners = new Map();
    this.hidden = false;
    this.src = '';
    Object.assign(this, props);
    this.classList = { toggle: noop, add: noop, remove: noop };
    this.append(...children);
  }
  append(...children) {
    for (const c of children.flat(Infinity)) {
      if (c instanceof FakeEl) { c.parentElement = this; this.children.push(c); }
    }
  }
  prepend(child) {
    if (child instanceof FakeEl) { child.parentElement = this; this.children.unshift(child); }
  }
  replaceChildren(...children) { this.children = []; this.append(...children); }
  remove() {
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

const h = (tag, props, ...children) => {
  if (!props || typeof props !== 'object' || props instanceof FakeEl || Array.isArray(props)) {
    return new FakeEl(tag, {}, [props, ...children]);
  }
  return new FakeEl(tag, props, children);
};

function loadModule(filename, extraExports, deps) {
  const original = fs.readFileSync(new URL('../../js/' + filename, import.meta.url), 'utf8');
  const names = new Set();
  for (const line of original.match(/^import .*$/gm) || []) {
    for (const part of line.match(/\{([^}]+)\}/)?.[1].split(',') || []) names.add(part.trim().split(/\s+as\s+/).at(-1));
    const ns = line.match(/\* as (\w+)/);
    if (ns) names.add(ns[1]);
  }
  const imports = Object.fromEntries([...names].map((n) => [n, n in deps ? deps[n] : noop]));
  const code = original.replace(/^import .*$/gm, '').replace(/^export /gm, '');
  return vm.runInNewContext(`(function({${[...names].join(',')}}) { ${code}\nreturn {${extraExports.join(',')}}; })(imports)`, {
    imports,
    document: { querySelector: () => null, querySelectorAll: () => [], head: h('head'), addEventListener: noop },
    window: { addEventListener: noop },
    ResizeObserver: class { observe() {} disconnect() {} },
    AbortController, AbortSignal, performance, URL, console,
    setTimeout: () => 0, clearTimeout: noop,
  }, { filename: 'web/js/' + filename });
}

function createFixture() {
  let activeHost = 'host-a';
  const workspacesByHost = {
    'host-a': [
      { id: 'ws-1', roots: [{ path: '/repo/a' }, { path: '/repo/b' }] },
      { id: 'ws-2', roots: [{ path: '/repo/c' }] },
    ],
    'host-b': [
      { id: 'ws-1', roots: [{ path: '/repo/a' }] },
    ],
  };
  const uiByScope = new Map();
  const uiFor = (hostID, wsId, ctx) => {
    const k = `${hostID}|${wsId}`;
    if (!uiByScope.has(k)) uiByScope.set(k, { ctx, codeHidden: false, editorTabs: { tabs: [], active: null } });
    return uiByScope.get(k);
  };
  const app = {
    wsId: 'ws-1',
    settings: { rightPanel: 'editor' },
    get workspaces() { return workspacesByHost[activeHost]; },
    get ws() { return this.workspaces.find((w) => w.id === this.wsId) || null; },
    ui: uiFor('host-a', 'ws-1', 'root:/repo/a'),
  };
  let nextID = 0;
  let feed = null;
  let feedHost = null;
  const listeners = new Map();
  const toasts = [];
  const editorWindowCalls = [];
  const forgottenSessions = [];
  const storeData = new Map();
  let editorWindowHandler = async () => ({ dirty: 0, closed: true, appearance: 'dark' });
  let serverIdByHost = { 'host-a': 'srv-a-1', 'host-b': 'srv-b-1' };

  const bus = {
    on: (name, fn) => { const list = listeners.get(name) || []; list.push(fn); listeners.set(name, list); return noop; },
    emit: (name, ...args) => { for (const fn of listeners.get(name) || []) fn(...args); },
  };
  const deps = {
    ...contexts, ...unload, app, h, bus,
    morph: (parent, nodes) => parent.replaceChildren(...(Array.isArray(nodes) ? nodes : [nodes]).filter(Boolean)),
    store: { get: (k, fb) => storeData.get(k) ?? fb, set: (k, v) => storeData.set(k, v) },
    activeHostID: () => activeHost,
    pageHostID: () => 'host-a',
    pageOrigin: () => 'http://127.0.0.1:4200',
    activeClient: () => ({ hostID: activeHost, leaf: activeHost === 'host-a' }),
    clientFor: (hostID) => ({ hostID, leaf: hostID === 'host-a', editor: async () => ({ origin: `http://127.0.0.1:5000`, renewAt: Date.now() + 300_000 }) }),
    inNativeShell: () => true,
    editorFrameURL: (origin, url) => `${origin}${url}`,
    focusRef: () => ({ hostID: activeHost, wsID: app.wsId }),
    stillFocused: (ref) => ref.hostID === activeHost && ref.wsID === app.wsId,
    hasCap: () => true, CAP: { editor: 'editor' }, boot: { vscode: true },
    ensureEditorTabs: () => app.ui.editorTabs,
    newEditorTabID: () => `id-${++nextID}`,
    saveUi: noop,
    apiFor: (hostID) => ({
      vscodeUrl: async (ws, context, folders, seed) => ({
        url: `/vscode/?workspace=${encodeURIComponent(`/private/${hostID}/${ws}/${seed}.code-workspace`)}`,
        scope: `/private/${hostID}/${ws}/${seed}`,
        folders,
        ready: true,
        since: 0,
        server: serverIdByHost[hostID] || 'srv-default',
      }),
      editorWindow: async (body) => {
        editorWindowCalls.push({ hostID, ...body });
        return editorWindowHandler(hostID, body);
      },
    }),
    asset: (p) => p, icon: () => h('svg'), basename: (p) => p.split('/').at(-1),
    EditorSessions: class {
      ensure(hostID) { return Promise.resolve({ origin: `http://127.0.0.1:5000`, renewAt: Date.now() + 300_000, hostID }); }
      forget(hostID) { forgottenSessions.push(hostID); }
      peek() { return null; }
      ack() {}
    },
    editorBootGate: { wait: async () => {} },
    ensureEditorKey: async () => true, keyPath: (p) => p, keyHeaders: () => ({}),
    effectiveAppearance: () => 'dark',
    toast: (msg, kind) => toasts.push({ msg, kind }),
    toastError: (prefix, err) => toasts.push({ msg: prefix + (err?.message || err), kind: 'err' }),
    registerRelease: noop, deferRender: () => false,
    subscribeFeed: (_name, _ws, _args, callbacks) => { feed = callbacks; feedHost = callbacks.client?.hostID; },
    unsubscribeFeed: () => { feed = null; },
    feedIsOpen: () => true,
    sendFeed: () => true,
    SLOW_READ_TIMEOUT_MS: 60000,
    MAX_EDITOR_TABS: 6,
  };

  const bridge = loadModule('vsbridge.js', [
    'connectBridge', 'sendToCode', 'onBridge', 'onWindowsChange',
    'expectWindow', 'expectWindowPending', 'clearExpectedWindow',
    'expectedWindowID', 'connectionForScope', 'pendingFor',
  ], deps);
  Object.assign(deps, bridge);

  const code = loadModule('vscode.js', [
    'initCode', 'selectRoot', 'activateTab', 'show', 'closeTab', 'reload',
    'reloadHost', 'closeWindow', 'frameOpenError', 'frames', 'reviews',
    'reviewPending', 'exitReview', 'dropOtherWorkspaces', 'frameKeyFor',
  ], deps);
  code.initCode(h('section'));

  const connect = () => bridge.connectBridge(app.wsId, {
    onWindows: () => bus.emit('vscode-windows'),
    needWindow: () => { void code.show(); },
  });
  connect();

  const switchTo = (hostID, wsId, ctx) => {
    activeHost = hostID;
    app.wsId = wsId;
    app.ui = uiFor(hostID, wsId, ctx);
    code.dropOtherWorkspaces();
    connect();
  };

  return {
    app, bridge, code, bus, toasts, editorWindowCalls, forgottenSessions,
    setEditorWindowHandler: (fn) => { editorWindowHandler = fn; },
    setServerId: (hostID, id) => { serverIdByHost[hostID] = id; },
    emitBridge: (msg) => feed.onData(msg),
    switchTo,
    get feedHost() { return feedHost; },
  };
}

test('unpresented failed frame is not wedged and can be closed and reloaded cleanly', async () => {
  const f = createFixture();
  await f.code.selectRoot('root:/repo/a', '/repo/a');
  const frame = await f.code.show();
  assert.ok(frame?.url, 'frame loaded URL');
  assert.equal(frame.presented, undefined);

  // Simulate startup/appearance failure before presentation (clears expected window).
  f.code.frameOpenError(frame, new Error('VS Code 配色初始化超时，请重试'));
  assert.equal(frame.failed, true);
  assert.equal(f.bridge.expectedWindowID(frame.ctx), null);

  // Reload must succeed without throwing "编辑器连接未就绪".
  const reloaded = await f.code.reload();
  assert.equal(reloaded, true, 'reload succeeds on unpresented failed frame');
  const fresh = [...f.code.frames.values()][0];
  await fresh.ready;
  assert.ok(fresh && fresh !== frame, 'evicted failed frame and created a fresh one');

  // Fail the new frame before presentation and closeTab must also succeed.
  f.code.frameOpenError(fresh, new Error('startup timeout'));
  const closed = await f.code.closeTab(fresh.tab.id);
  assert.equal(closed, true, 'closeTab succeeds on unpresented failed frame');
  assert.equal(f.code.frames.size, 0);
});

test('reloadHost atomically refuses when a background tab is dirty and cleanly reloads multi-tab + multi-workspace frames when clean', async () => {
  const f = createFixture();

  // Open ws-2 frame on host-a (another workspace on the same host), connected as win-ws2.
  f.switchTo('host-a', 'ws-2', 'root:/repo/c');
  await f.code.selectRoot('root:/repo/c', '/repo/c');
  const ws2Frame = await f.code.show();
  ws2Frame.presented = true;
  ws2Frame.loaded = true;
  f.emitBridge({
    type: 'windows',
    windows: [{ context: ws2Frame.ctx, window: 'win-ws2', workspaceFile: ws2Frame.scope, folders: ws2Frame.roots, seq: 1 }],
  });
  assert.equal(ws2Frame.window, 'win-ws2');

  // Switch to ws-1 on host-a and open TWO tabs: /repo/a (background) and /repo/b (shown).
  f.switchTo('host-a', 'ws-1', 'root:/repo/a');
  await f.code.selectRoot('root:/repo/a', '/repo/a');
  const bgFrame = await f.code.show();
  await f.code.selectRoot('root:/repo/b', '/repo/b');
  const fgFrame = await f.code.show();
  bgFrame.presented = true; bgFrame.loaded = true;
  fgFrame.presented = true; fgFrame.loaded = true;

  // Report both ws-1 windows on bridge, then clear bgFrame.window to prove connectionForScope fallback works.
  f.emitBridge({
    type: 'windows',
    windows: [
      { context: bgFrame.ctx, window: 'win-bg', workspaceFile: bgFrame.scope, folders: bgFrame.roots, seq: 1 },
      { context: fgFrame.ctx, window: 'win-fg', workspaceFile: fgFrame.scope, folders: fgFrame.roots, seq: 2 },
    ],
  });
  bgFrame.window = null;

  // 1. Atomic refusal: background ws-2 frame is dirty -> NOTHING is evicted and sessions are NOT forgotten.
  f.setEditorWindowHandler(async (_hostID, body) => {
    if (body.window === 'win-ws2' && body.action === 'status') return { dirty: 1, appearance: 'dark' };
    return { dirty: 0, closed: true, appearance: 'dark' };
  });
  const refused = await f.code.reloadHost('host-a');
  assert.equal(refused, false, 'reloadHost refuses when a background frame is dirty');
  assert.equal(f.code.frames.size, 3, 'all 3 frames preserved atomically on refusal');
  assert.equal(f.forgottenSessions.length, 0, 'sessions not forgotten on refusal');

  // 2. Clean reloadHost: closes ws-2 background, ws-1 background (via connectionForScope), and ws-1 shown, then evicts all and re-shows fg tab.
  f.editorWindowCalls.length = 0;
  f.toasts.length = 0;
  f.setEditorWindowHandler(async () => ({ dirty: 0, closed: true, appearance: 'dark' }));
  const ok = await f.code.reloadHost('host-a');
  assert.equal(ok, true, `reloadHost succeeds across multiple tabs and workspaces: ${JSON.stringify(f.toasts)}`);
  assert.deepEqual(f.toasts, []);
  const closedWindows = f.editorWindowCalls.filter((c) => c.action === 'close').map((c) => c.window).sort();
  assert.deepEqual(closedWindows, ['win-bg', 'win-fg', 'win-ws2']);
  assert.deepEqual(f.forgottenSessions, ['host-a']);
  assert.equal(f.code.frames.size, 1, 'old frames evicted and active tab re-opened by show()');
  const reopened = [...f.code.frames.values()][0];
  assert.equal(reopened.ctx, 'root:/repo/b');
  assert.notEqual(reopened, fgFrame);
});

test('cross-host onBridge vscodeServer, conflict, and reviewExit messages are filtered by subscribed hostID', async () => {
  const f = createFixture();

  // Open live frame on host-a with server srv-a-1 and window win-shared.
  await f.code.selectRoot('root:/repo/a', '/repo/a');
  const frameA = await f.code.show();
  frameA.presented = true;
  frameA.loaded = true;
  frameA.iframe.src = frameA.url;
  f.emitBridge({
    type: 'windows',
    windows: [{ context: frameA.ctx, window: 'win-shared', workspaceFile: frameA.scope, folders: frameA.roots, seq: 1 }],
  });
  assert.equal(frameA.hostID, 'host-a');
  assert.equal(frameA.server, 'srv-a-1');
  assert.equal(frameA.window, 'win-shared');

  // Register a pending review exit on host-a's frame.
  let reviewExitFinished = 0;
  f.code.reviewPending.set(frameA.token, {
    requestId: 'req-1',
    frame: frameA,
    finish: () => { reviewExitFinished++; },
  });

  // Switch to host-b and open host-b's frame.
  f.switchTo('host-b', 'ws-1', 'root:/repo/a');
  await f.code.selectRoot('root:/repo/a', '/repo/a');
  const frameB = await f.code.show();
  frameB.presented = true;
  frameB.loaded = true;
  frameB.iframe.src = frameB.url;
  f.emitBridge({
    type: 'windows',
    windows: [{ context: frameB.ctx, window: 'win-shared', workspaceFile: frameB.scope, folders: frameB.roots, seq: 1 }],
  });

  // Host-b sends vscodeServer, conflict, and reviewExit — NONE may poison host-a's frame!
  f.emitBridge({ type: 'vscodeServer', server: 'srv-b-1' });
  assert.equal(frameA.stale, undefined, 'host-b vscodeServer must not mark host-a frame stale');

  f.emitBridge({ type: 'conflict', window: 'win-shared', context: 'root:/repo/a', path: '/repo/a/file.js', on: true });
  assert.equal(frameA.conflicts?.size || 0, 0, 'host-b conflict must not attach to host-a frame');
  assert.equal(frameB.conflicts?.has('/repo/a/file.js'), true, 'host-b conflict attaches to host-b frame');

  f.emitBridge({ type: 'reviewExit', requestId: 'req-1', context: 'root:/repo/a' });
  assert.equal(reviewExitFinished, 0, 'host-b reviewExit must not resolve host-a pending review');

  // Host-b's own server restart marks only host-b's frame stale (and reloads it), leaving host-a untouched.
  f.setServerId('host-b', 'srv-b-2');
  f.emitBridge({ type: 'vscodeServer', server: 'srv-b-2' });
  assert.equal(frameA.stale, undefined, 'host-b restart leaves host-a untouched');
  assert.equal(frameB.stale, true, 'host-b restart marks host-b frame stale');

  // Switching back to host-a: host-a's own reviewExit and vscodeServer DO apply to host-a.
  f.switchTo('host-a', 'ws-1', 'root:/repo/a');
  f.emitBridge({ type: 'reviewExit', requestId: 'req-1', context: 'root:/repo/a' });
  assert.equal(reviewExitFinished, 1, 'host-a reviewExit resolves host-a pending review');

  f.emitBridge({ type: 'vscodeServer', server: 'srv-a-2' });
  assert.equal(frameA.stale, true, 'host-a server restart marks host-a frame stale');
});
