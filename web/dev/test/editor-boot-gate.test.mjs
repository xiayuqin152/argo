// FT63-05: the editor frame waits for the visible terminal on the first start only.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createEditorBootGate, EDITOR_BOOT_CAP_MS } from '../../js/editor-boot-gate.js';

function clock() {
  const timers = [];
  return { timers, setTimeout: (fn, ms) => { timers.push({ fn, ms }); }, fire: () => { for (const t of timers.splice(0)) t.fn(); } };
}
const settled = (p) => Promise.race([p.then(() => true), new Promise((r) => setImmediate(() => r(false)))]);

test('waits until a visible terminal has its first screen', async () => {
  const c = clock();
  const gate = createEditorBootGate({ timers: c });
  const w = gate.wait();
  assert.equal(await settled(w), false, 'the editor holds');
  gate.open();
  assert.equal(await settled(w), true);
});

test('the cap releases the editor when no terminal goes live', async () => {
  const c = clock();
  const gate = createEditorBootGate({ timers: c });
  const w = gate.wait();
  assert.deepEqual(c.timers.map((t) => t.ms), [EDITOR_BOOT_CAP_MS]);
  assert.equal(EDITOR_BOOT_CAP_MS, 1500);
  c.fire();
  assert.equal(await settled(w), true);
});

test('once open, later frames never wait; opening before any wait is enough', async () => {
  const c = clock();
  const gate = createEditorBootGate({ timers: c });
  gate.open();
  assert.equal(await settled(gate.wait()), true);
  assert.equal(c.timers.length, 0, 'no cap timer once open');
  gate.open(); // a second terminal's screen changes nothing
  assert.equal(gate.opened, true);
});

// Run the actual frame startup/show functions with in-memory DOM/transport.
// Browser pixels are outside this harness; visibility assignments are observed.
const startupSource = fs.readFileSync(new URL('../../js/vscode.js', import.meta.url), 'utf8');
// Load the real module and let the engine preserve createApi's nested braces;
// this harness still injects only the request transport below.
globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };
const { createApi, SLOW_READ_TIMEOUT_MS } = await import('../../js/api.js');
const apiFactory = createApi.toString();
const sourceBetween = (a, b) => {
  const start = startupSource.indexOf(a), end = startupSource.indexOf(b, start);
  assert.ok(start >= 0 && end > start, a);
  return startupSource.slice(start, end).replace(/^export /gm, '');
};
const walkStartup = n => n && typeof n === 'object' ? [n, ...(n.children || []).flatMap(walkStartup)] : [];
const retryButton = f => walkStartup(f.wrap).find(n => n.tag?.startsWith('button') && n.children.includes('重试'));
export function startupPage({ remote = false, ignoreAbort = false } = {}) {
  const events = new Map(), timers = new Map(), requests = [], errors = [], assignments = [];
  let nextTimer = 0, nextID = 0;
  const bus = { on(event, fn) { if (!events.has(event)) events.set(event, new Set()); events.get(event).add(fn); return () => events.get(event).delete(fn); },
    emit(event, ...args) { for (const fn of [...events.get(event) || []]) fn(...args); } };
  const detach = n => { if (n.parentNode) { n.parentNode.children.splice(n.parentNode.children.indexOf(n), 1); n.parentNode = null; } };
  const insert = (parent, kids, prepend = false) => {
    const children = kids.flat(Infinity).filter(n => n !== null && n !== undefined && n !== false);
    for (const n of children) if (typeof n === 'object') { detach(n); n.parentNode = parent; n.removed = false; }
    parent.children[prepend ? 'unshift' : 'push'](...children);
  };
  const node = (tag = 'div') => ({ tag, style: {}, hidden: false, events: new Map(), children: [], parentNode: null, removed: false,
    append(...kids) { insert(this, kids); }, prepend(...kids) { insert(this, kids, true); },
    replaceChildren(...kids) { for (const n of [...this.children]) if (typeof n === 'object') detach(n); this.children = []; this.append(...kids); },
    replaceWith(other) {
      this.replaced = other;
      if (!this.parentNode) return;
      detach(other);
      const parent = this.parentNode;
      parent.children.splice(parent.children.indexOf(this), 1, other); other.parentNode = parent; this.parentNode = null;
    },
    querySelector(selector) { return walkStartup(this).slice(1).find(n => selector.startsWith('.') ? n.tag?.split('.').slice(1).includes(selector.slice(1)) : n.tag?.split('.')[0] === selector) || null; },
    removeAttribute(name) { delete this[name]; }, remove() { detach(this); this.removed = true; },
    addEventListener(event, fn) { this.events.set(event, fn); } });
  const h = (tag, props = {}, ...kids) => {
    const n = node(tag);
    if (props && (typeof props !== 'object' || props.tag || Array.isArray(props))) kids.unshift(props);
    else Object.assign(n, props);
    n.append(...kids);
    if (tag === 'iframe') Object.defineProperty(n, 'src', { get() { return this._src; }, set(value) { assignments.push({ value, visibility: n.style.visibility }); this._src = value; } });
    return n;
  };
  const tab = { id: 'tab', title: 'repo', context: 'root:/repo', roots: ['/repo'] };
  const ws = { id: 'w', roots: [{ path: '/repo' }] };
  const frames = new Map();
  const api = { vscodeUrl: async () => ({ url: '/vscode/?workspace=private', scope: '/private/workspace', folders: ['/repo'], ready: true }),
    editorWindow(body, options) {
      if (ctx.editorWindow) return ctx.editorWindow(body, options);
      return new Promise((resolve, reject) => {
        requests.push({ body, options, resolve, reject });
        if (!ignoreAbort) options.signal.addEventListener('abort', () => reject(new DOMException('cancelled', 'AbortError')), { once: true });
      });
    } };
  const ctx = { console, Promise, AbortController, bus, frames, shown: null, mode: 'light', host: 'h', tab,
    app: { wsId: 'w', ws, workspaces: [ws], settings: { rightPanel: 'editor' }, ui: { codeHidden: false } },
    connection: { window: 'window-1', host: 'extension-host-1' },
    activeHostID: () => ctx.host, effectiveAppearance: () => ctx.mode,
    focusRef: () => ({ hostID: ctx.host, wsID: ctx.app.wsId }),
    stillFocused: ref => !!ref && ref.hostID === ctx.host && ref.wsID === ctx.app.wsId,
    SLOW_READ_TIMEOUT_MS,
    frameKey: (host, ws, tab) => `${host}|${ws}|${tab.id}`,
    frameKeyFor: f => `${f.hostID}|${f.ws}|${f.tab.id}`,
    connectionForScope: (_ctx, scope, _roots, _since, host) => scope && (!host || host === ctx.connection?.host) ? ctx.connection : null,
    apiFor: () => api, clientFor: () => ({ leaf: !remote }),
    hasEditor: () => true, allowed: () => true, activeTab: () => tab, MAX_EDITOR_TABS: 6,
    renderBar() {}, toast() {}, setEditorHealth() {}, notInstalled: () => false,
    bodyEl: node(), offEl: node(), editorHealthHost: 'h', editorHealth: null,
    newEditorTabID: () => `frame-${++nextID}`, editorBootGate: { wait: async () => {} }, frameSeed: async () => 'seed',
    ensureEditorKey: async () => true, keyPath: value => '/key' + value, inNativeShell: () => true,
    sessions: { ensure: async () => ({ origin: 'https://remote.example' }), forget() {} }, editorFrameURL: (origin, url) => origin + url, scheduleRenewal() {}, clearRenew() {},
    expectWindow() { if (ctx.reenterShow) { ctx.reenterShow = false; ctx.reentered = ctx.show(); } }, expectWindowPending() {}, clearExpectedWindow() {},
    reviews: new Map(), closing: new Set(), shownAt: new Map(), cleanUnloaded: new Set(), markHidden() {}, scheduleUnload() {},
    toastError: (_prefix, error) => errors.push(error.message),
    dismissed: new Set(), saveUi() {},
    setTimeout: (fn, ms) => { const id = ++nextTimer; timers.set(id, { fn, ms }); return id; }, clearTimeout: id => timers.delete(id), h,
  };
  // Preserve the real editorWindow options pass-through to the host transport.
  const methods = new Function('request', apiFactory + '; return createApi({});')((_host, method, path, body, options) => {
    assert.equal(method, 'POST'); assert.equal(path, '/api/vscode/editor');
    return api.editorWindow(body, options);
  });
  ctx.apiFor = () => ({ ...api, editorWindow: methods.editorWindow });
  vm.createContext(ctx);
  vm.runInContext([
    sourceBetween('function createEditorTiming()', 'const closing ='),
    sourceBetween('const EDITOR_APPEARANCE_TIMEOUT_MS', '// End startup appearance handling.'),
    sourceBetween('function dropFailedFrame(f)', '// The credential is rotated'),
    sourceBetween('function changed()', 'export const editorTab'),
    sourceBetween('function evict(key)', '// The editor of the focused host.'),
    sourceBetween('async function ensureFrame(', 'export async function ensure('),
    sourceBetween('function hideFrames()', 'export function focus()'),
    'globalThis.testStartup = { beginFrameAppearance, stopFrameAppearance, presentFrame, hideFrames, evict };',
  ].join('\n'), ctx);
  return { ctx, frames, requests, errors, assignments, bus, timers,
    frame: () => [...frames.values()][0],
    async show() { return ctx.show(); },
    load(f = [...frames.values()][0]) { f.iframe.events.get('load')(); },
    mode(mode) { ctx.mode = mode; bus.emit('appearance', mode); },
    deadline() { for (const [id, timer] of [...timers]) if (timer.ms === 15000 || timer.ms === SLOW_READ_TIMEOUT_MS) { timers.delete(id); timer.fn(); } },
    listeners: () => events.get('vscode-windows')?.size || 0,
  };
}
const flushStartup = async () => { for (let i = 0; i < 4; i++) await new Promise(resolve => setImmediate(resolve)); };

test('startup appearance: real local/remote show and load retain wrong first frame until native confirmation', async () => {
  for (const remote of [false, true]) {
    const p = startupPage({ remote });
    p.ctx.reenterShow = true;
    await p.show(); await p.ctx.reentered;
    const f = p.frame();
    assert.equal(await settled(f.ready), true, 'URL ready does not wait on itself through needWindow/show');
    assert.equal(p.requests.length, 1, 'reentrant show reuses the same generation');
    assert.equal(p.assignments[0].visibility, 'hidden', 'visibility is set before src');
    assert.ok(p.assignments[0].value.startsWith(remote ? 'https://remote.example/' : '/key/'));
    p.load();
    assert.equal(f.iframe.style.visibility, 'hidden', 'load is not evidence of correct theme');
    assert.equal(f.skel.removed, false);
    assert.deepEqual(JSON.parse(JSON.stringify(p.requests[0].body)), { ws: 'w', context: 'root:/repo', window: 'window-1', folders: ['/repo'], action: 'status', appearance: 'light' });
    p.requests[0].resolve({ appearance: 'light', dirty: 0 }); await flushStartup();
    assert.equal(f.iframe.style.visibility, ''); assert.equal(f.skel.removed, true);
    assert.equal(p.listeners(), 0); assert.equal(p.timers.size, 0);
    p.mode('dark'); await p.show();
    assert.equal(p.requests.length, 1, 'running theme changes are never gated');
  }
});
test('startup appearance: Light/Dark/Light generations discard late answers even when modes become equal', async () => {
  const p = startupPage({ ignoreAbort: true }); await p.show(); p.load();
  p.mode('dark'); p.mode('light');
  assert.equal(p.requests.length, 3);
  assert.equal(p.requests[0].options.signal.aborted, true); assert.equal(p.requests[1].options.signal.aborted, true);
  p.requests[0].resolve({ appearance: 'light' }); p.requests[1].resolve({ appearance: 'dark' }); await flushStartup();
  assert.equal(p.frame().iframe.style.visibility, 'hidden');
  p.requests[2].resolve({ appearance: 'light' }); await flushStartup();
  assert.equal(p.frame().iframe.style.visibility, ''); assert.equal(p.listeners(), 0);
});
test('startup appearance: hide, evict, workspace and host changes cancel waits; showing again starts fresh', async () => {
  for (const action of ['hide', 'evict', 'workspace', 'host']) {
    const p = startupPage({ ignoreAbort: true }); await p.show(); p.load();
    const f = p.frame(), request = p.requests[0];
    if (action === 'hide') p.ctx.testStartup.hideFrames();
    if (action === 'evict') p.ctx.testStartup.evict(p.ctx.frameKeyFor(f));
    if (action === 'workspace') { p.ctx.app.wsId = 'other'; p.bus.emit('workspace'); }
    if (action === 'host') { p.ctx.host = 'other'; p.bus.emit('host'); }
    assert.equal(request.options.signal.aborted, true, action); assert.equal(p.listeners(), 0, action);
    request.resolve({ appearance: 'light' }); await flushStartup();
    assert.equal(f.iframe.style.visibility, 'hidden', action);
    if (action === 'hide') {
      await p.show(); assert.equal(p.requests.length, 2);
      p.requests[1].resolve({ appearance: 'light' }); await flushStartup();
      assert.equal(f.iframe.style.visibility, '');
    }
  }
});
test('startup appearance: missing connection, timeout, mismatch, replacement and failure remain visible errors with retry', async () => {
  for (const action of ['missing', 'timeout', 'mismatch', 'replacement', 'disconnect', 'failure']) {
    const p = startupPage(); if (action === 'missing') p.ctx.connection = null;
    await p.show(); p.load();
    const f = p.frame();
    if (action === 'missing' || action === 'timeout') p.deadline();
    if (action === 'mismatch') p.requests[0].resolve({ appearance: 'dark' });
    if (action === 'replacement') { p.ctx.connection = { window: 'window-2', host: 'extension-host-1' }; p.bus.emit('vscode-windows'); }
    if (action === 'disconnect') { p.ctx.connection = null; p.bus.emit('vscode-windows'); }
    if (action === 'failure') p.requests[0].reject(new Error('native failed'));
    await flushStartup();
    assert.equal(f.iframe.style.visibility, 'hidden', action);
    assert.equal(f.failed, true, action); assert.equal(p.errors.length, 1, action);
    assert.ok(f.skel.children.some(child => child?.type === 'button'), action + ': visible retry action');
    assert.equal(p.listeners(), 0); assert.equal(p.timers.size, 0);
  }
});
test('startup appearance: correct confirmation before document load waits for both conditions', async () => {
  const p = startupPage(); await p.show();
  p.requests[0].resolve({ appearance: 'light' }); await flushStartup();
  assert.equal(p.frame().iframe.style.visibility, 'hidden');
  p.mode('dark'); p.load();
  assert.equal(p.requests.length, 2); assert.equal(p.frame().iframe.style.visibility, 'hidden');
  p.requests[1].resolve({ appearance: 'dark' }); await flushStartup();
  assert.equal(p.frame().iframe.style.visibility, '');
});
test('startup appearance: opposite windows have independent requests and visibility', async () => {
  const a = startupPage(), b = startupPage(); b.mode('dark');
  await a.show(); await b.show(); a.load(); b.load();
  b.requests[0].resolve({ appearance: 'dark' }); await flushStartup();
  assert.equal(b.frame().iframe.style.visibility, ''); assert.equal(a.frame().iframe.style.visibility, 'hidden');
  a.ctx.testStartup.hideFrames();
  assert.equal(b.requests[0].options.signal.aborted, true, 'completed request cleaned up');
  assert.equal(b.frame().presented, true);
});

test('startup appearance: real remote retry recovers timeout/request failure in place and ignores stale replies', async () => {
  for (const failure of ['timeout-late-success', 'timeout-late-error', 'request-failure']) {
    const p = startupPage({ remote: true, ignoreAbort: true }); await p.show(); p.load();
    const f = p.frame(), first = p.requests[0], firstCheck = f.appearanceCheck;
    const identity = { iframe: f.iframe, src: f.iframe.src, scope: f.scope, token: f.token, host: f.host, window: f.window, roots: f.roots };
    if (failure === 'request-failure') first.reject(new Error('native failed'));
    else p.deadline();
    await flushStartup();
    assert.equal(f.failed, true); assert.equal(f.iframe.style.visibility, 'hidden');
    assert.equal(first.options.signal.aborted, true); assert.equal(p.listeners(), 0); assert.equal(p.timers.size, 0);
    const problem = f.problem, retry = retryButton(f);
    assert.equal(problem.parentNode, f.wrap); assert.equal(f.skel.parentNode, null);
    assert.ok(retry?.onclick, failure + ': actual editorProblem button');
    retry.onclick(); retry.onclick(); await flushStartup();
    assert.equal(p.requests.length, 2, failure + ': repeated clicks reuse the fresh confirmation');
    assert.equal(p.frame(), f); assert.equal(f.failed, false); assert.equal(f.problem, null);
    assert.equal(f.iframe, identity.iframe); assert.equal(f.iframe.src, identity.src); assert.equal(p.assignments.length, 1, 'no iframe reload');
    for (const key of ['scope', 'token', 'host', 'window', 'roots']) assert.equal(f[key], identity[key], key);
    assert.deepEqual(p.requests[1].body, first.body, 'same window, folders, context and appearance');
    assert.notEqual(f.appearanceCheck, firstCheck);
    assert.equal(problem.parentNode, null); assert.equal(f.skel.parentNode, f.wrap);
    assert.match(f.skel.querySelector('.msg').children[0], /正在打开 VS Code/);
    assert.equal(retryButton(f), undefined, 'the old error UI is detached');
    assert.equal(p.listeners(), 1);
    assert.deepEqual([...p.timers.values()].map(timer => timer.ms).sort((a, b) => a - b), [15000, SLOW_READ_TIMEOUT_MS]);
    if (failure === 'timeout-late-success') first.resolve({ appearance: 'light' });
    if (failure === 'timeout-late-error') first.reject(new Error('late native failure'));
    await flushStartup();
    assert.equal(f.iframe.style.visibility, 'hidden', 'stale success cannot release the fresh wait');
    assert.equal(f.failed, false, 'stale error cannot replace the fresh loading view');
    p.requests[1].resolve({ appearance: 'light', dirty: 1 }); await flushStartup();
    assert.equal(f.iframe.style.visibility, ''); assert.equal(f.presented, true);
    assert.equal(f.skel.parentNode, null); assert.equal(problem.parentNode, null);
    assert.equal(p.listeners(), 0); assert.equal(p.timers.size, 0);
    retry.onclick(); await flushStartup();
    assert.equal(p.requests.length, 2, 'a detached late click cannot restart a presented frame');
  }
});

test('startup appearance: a retried remote confirmation still cancels on hide and connection replacement', async () => {
  for (const action of ['hide', 'connection']) {
    const p = startupPage({ remote: true, ignoreAbort: true }); await p.show(); p.load();
    const f = p.frame(); p.deadline(); await flushStartup();
    retryButton(f).onclick(); await flushStartup();
    const request = p.requests[1];
    if (action === 'hide') p.ctx.testStartup.hideFrames();
    else { p.ctx.connection = { window: 'window-2', host: 'extension-host-1' }; p.bus.emit('vscode-windows'); }
    assert.equal(request.options.signal.aborted, true, action); assert.equal(p.listeners(), 0); assert.equal(p.timers.size, 0);
    request.resolve({ appearance: 'light' }); await flushStartup();
    assert.equal(f.iframe.style.visibility, 'hidden', action + ': cancelled reply cannot release the frame');
    if (action === 'hide') await p.show();
    else { assert.equal(f.failed, true); retryButton(f).onclick(); await flushStartup(); }
    assert.equal(p.frame(), f); assert.equal(p.assignments.length, 1); assert.equal(p.requests.length, 3);
    assert.equal(p.requests[2].body.window, action === 'hide' ? 'window-1' : 'window-2');
    assert.deepEqual([...p.requests[2].body.folders], ['/repo']); assert.equal(f.host, 'extension-host-1');
    p.requests[2].resolve({ appearance: 'light' }); await flushStartup();
    assert.equal(f.iframe.style.visibility, ''); assert.equal(p.listeners(), 0); assert.equal(p.timers.size, 0);
  }
});

test('startup appearance: real remote retry without a URL still replaces the unopened frame', async () => {
  const p = startupPage({ remote: true });
  p.ctx.sessions.ensure = async () => { throw new Error('session unavailable'); };
  await p.show(); const failed = p.frame();
  assert.equal(failed.failed, true); assert.equal(failed.url, null); assert.equal(p.requests.length, 0);
  const retry = retryButton(failed); assert.ok(retry?.onclick);
  p.ctx.sessions.ensure = async () => ({ origin: 'https://remote.example' });
  retry.onclick(); await flushStartup();
  const f = p.frame();
  assert.notEqual(f, failed); assert.notEqual(f.token, failed.token);
  assert.equal(failed.iframe.src, 'about:blank'); assert.equal(failed.wrap.hidden, true);
  assert.equal(f.hostID, failed.hostID); assert.equal(f.ws, failed.ws); assert.equal(p.requests.length, 1);
  p.load(); p.requests[0].resolve({ appearance: 'light' }); await flushStartup();
  assert.equal(f.iframe.style.visibility, ''); assert.equal(p.listeners(), 0);
});
