import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as M from '../../js/delivery-model.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const delivery = read('delivery.js'), api = read('api.js'), agents = read('agents.js'), util = read('util.js');
function part(source, start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b).replace(/^export /gm, '');
}
const deferred = () => { let resolve; const promise = new Promise(r => { resolve = r; }); return { promise, resolve }; };
const settle = async () => { for (let i = 0; i < 20; i++) await new Promise(setImmediate); };
const native = (id, state = 'accepted') => ({ id, text: `fixture ${id}`, source: 'ios', target: { session: 'fixture-thread' }, native: { state, note: `fixture ${state}` } });
const pending = id => ({ id, text: `fixture ${id}`, source: 'composer' });
const view = (run, items) => ({ run, ws: 'ws', identity: { run, engine: 'codex', session: 'fixture-thread' }, items, pending: items.filter(x => !x.native).length, nativeHistory: items.filter(x => x.native).length, later: [], state: 'working', hold: '' });
class ApiError extends Error {
  constructor(status, message, data, request) { super(message); this.status = status; this.data = data; this.request = request; }
}

// Execute the complete production dialog, API read dedupe and agents feed.
// Only DOM, HTTP and host/event transport boundaries are synthetic.
function page() {
  const dom = createDOM(), { document, Node } = dom;
  Node.prototype.insertBefore = function(node, before) {
    if (!before) return this.append(node);
    const at = this.childNodes.indexOf(before); assert.ok(at >= 0);
    node.remove(); this.childNodes.splice(at, 0, node); node.parentNode = this;
  };
  let host = 'host-a', confirm = false, holdNextQueue = false, failedReads = 0, failHide = false;
  let confirmGate = null;
  const handlers = new Map(), feeds = new Map(), states = new Map(), clients = new Map(), controllers = [], calls = [], held = [], notices = [];
  const bus = {
    on(type, fn) { if (!handlers.has(type)) handlers.set(type, new Set()); handlers.get(type).add(fn); return () => handlers.get(type).delete(fn); },
    emit(type, ...args) { for (const fn of [...(handlers.get(type) || [])]) fn(...args); },
  };
  class MapStub extends Map { constructor(_host, entries) { super(entries); } }
  const caches = new Map();
  const agentsByWs = {
    bound(id) { if (!caches.has(id)) caches.set(id, new Map()); return caches.get(id); },
    [Symbol.iterator]() { return this.bound(host)[Symbol.iterator](); },
    delete(id) { return this.bound(host).delete(id); },
  };
  const app = { agents: new Map(), agentsByWs, workspaces: [{ id: 'ws' }], wsId: 'ws', ui: {}, terms: new Map() };
  const panes = [false, true].map(chat => {
    const el = document.createElement('section'), head = document.createElement('header'); head.className = 'pane-head'; el.append(head); document.body.append(el);
    return { kind: 'terminal', id: String(chat), chat, agent: { run: 'run-a' }, el, head };
  });
  function setQueue(hostID, run, v) {
    if (!states.has(hostID)) states.set(hostID, new Map());
    states.get(hostID).set(run, structuredClone(v));
  }
  const queue = (hostID, run) => structuredClone(states.get(hostID)?.get(run) || view(run, []));
  const response = (v, status = 200) => ({ ok: status >= 200 && status < 300, status, headers: { get: () => '' }, text: async () => JSON.stringify(v) });
  const queueRoute = path => path.split('?')[0];
  function payload(hostID, path) {
    const route = queueRoute(path);
    if (/\/queue$/.test(route)) return queue(hostID, decodeURIComponent(route.split('/')[3]));
    const item = route.match(/^\/api\/agents\/([^/]+)\/queue\/([^/]+)$/);
    if (item) {
      const v = queue(hostID, decodeURIComponent(item[1]));
      return { ...v, item: v.items.find(x => x.id === decodeURIComponent(item[2])), later: false };
    }
    assert.match(route, /^\/api\/agents$/);
    return [...(states.get(hostID) || [])].map(([run, v]) => ({ run, terminal: 'term-' + run, queued: v.pending, nativeHistory: v.nativeHistory, state: 'working' }));
  }
  function event(hostID, run) { feeds.get(hostID)?.onData({ ws: 'ws', run }); }
  function clientFor(hostID) {
    if (!clients.has(hostID)) clients.set(hostID, { hostID, async fetch(path, init) {
      // Preserve the original URL for signal/identity checks; route matching
      // and legacy counters ignore only the bounded representation query.
      const route = queueRoute(path);
      calls.push({ hostID, method: init.method, path: route, url: path });
      let match = route.match(/^\/api\/agents\/([^/]+)\/queue\/([^/]+)\/native$/);
      if (match && init.method === 'DELETE') {
        if (failHide) { failHide = false; return response({ error: 'fixture hide refused' }, 409); }
        const run = decodeURIComponent(match[1]), id = decodeURIComponent(match[2]), old = queue(hostID, run);
        setQueue(hostID, run, view(run, old.items.filter(x => x.id !== id)));
        event(hostID, run);
        return response(queue(hostID, run));
      }
      match = route.match(/^\/api\/agents\/([^/]+)\/queue\/native$/);
      if (match && init.method === 'DELETE') {
        const run = decodeURIComponent(match[1]), body = JSON.parse(init.body || '{}'), ids = body.ids || [], old = queue(hostID, run);
        calls.at(-1).body = body;
        assert.ok(ids.length > 0 && ids.every(id => old.items.find(x => x.id === id)?.native?.state === 'accepted'), 'bulk native hide only accepts nativeAccepted IDs');
        setQueue(hostID, run, view(run, old.items.filter(x => !ids.includes(x.id))));
        event(hostID, run);
        return response(queue(hostID, run));
      }
      match = route.match(/^\/api\/agents\/([^/]+)\/queue\/([^/]+)$/);
      if (match && init.method === 'DELETE') {
        const run = decodeURIComponent(match[1]), id = decodeURIComponent(match[2]), old = queue(hostID, run);
        assert.ok(!old.items.find(x => x.id === id)?.native, 'ordinary withdraw cannot hide a native row');
        setQueue(hostID, run, view(run, old.items.filter(x => x.id !== id)));
        event(hostID, run);
        return response(queue(hostID, run));
      }
      match = route.match(/^\/api\/agents\/([^/]+)\/queue\/([^/]+)\/send$/);
      if (match && init.method === 'POST') {
        const run = decodeURIComponent(match[1]), id = decodeURIComponent(match[2]), old = queue(hostID, run);
        assert.ok(old.items.some(x => x.id === id && !x.native));
        setQueue(hostID, run, view(run, old.items.filter(x => x.id !== id)));
        event(hostID, run);
        return response({ delivered: true, queue: queue(hostID, run) });
      }
      assert.fail(`unexpected write ${init.method} ${path}`);
    } });
    return clients.get(hostID);
  }
  const sandbox = {
    ...dom, M, app, bus, performance, Blob, FormData, console, Date, AbortController, AbortSignal,
    REQUEST_TIMEOUT_MS: 1000, READ_IDLE_MS: 1000, enc: encodeURIComponent,
    keyHeaders: x => x, writesPaused: () => false, transportUp() {}, transportDown() {}, clearAuthFailed() {},
    waitingSeenRead: (_host, fn) => fn(), URLSearchParams,
    ApiError, HostError: class extends Error {}, ReadStall: class extends Error {},
    noted: x => x, isDiskCode: () => false, reportUnauthorized() {}, pageHostID: () => host,
    readOnce: async (client, path, _init, signal) => {
      const route = queueRoute(path);
      calls.push({ hostID: client.hostID, method: 'GET', path: route, url: path, signal });
      const data = payload(client.hostID, route), isQueue = /\/queue$/.test(route);
      if (holdNextQueue && isQueue) {
        holdNextQueue = false; const gate = deferred(); held.push(gate); await gate.promise;
      }
      if (isQueue && failedReads) { failedReads--; throw new ApiError(503, 'fixture read failure', null, `GET ${path}`); }
      return { res: response(data), text: JSON.stringify(data) };
    },
    activeHostID: () => host, hostFocused: id => id === host, clientFor,
    workspaceKey: (hostID, wsID) => `${hostID}\0${wsID}`,
    catalogOf: () => ({ workspaces: [{ id: 'ws' }] }), keepUnread: x => x, stampHost: x => x, prepareAgentMembers() {},
    HostScopedMap: MapStub, autoLimitNotified: { bound: () => new Map() }, noteAutoResume() {}, confirmAgents() {}, updateBadge() {}, scheduleExpiry() {}, loadFollowDetail() {},
    followSynced: { bound: () => new Set() },
    subscribeFeed: (_src, _ws, _params, h) => { feeds.set(h.client.hostID, h); return h; }, unsubscribeFeed() {},
    soon: fn => { let pending = false; return () => { if (!pending) { pending = true; setImmediate(() => { pending = false; fn(); }); } }; },
    deferRender: () => false, count() {}, renderSidebar() {}, agentName: run => run,
    inspector: null, allPanes: () => panes, composers: new Map(), drawerExtras: [], addAgentRowExtra() {}, icon: () => '',
    toast: x => notices.push(x), toastError: (prefix, e) => notices.push(`${prefix}${e.message}`), errorView: e => e.message, errorLine: e => e.message,
    confirmDialog: async (_title, text) => { assert.match(text, /不会撤回/); return confirmGate ? confirmGate.promise : confirm; },
  };
  const ctx = vm.createContext(sandbox);
  const code = [
    part(util, 'export function h(', '// put('), part(util, 'function listen(', 'const OPAQUE'),
    part(api, 'const inflightReads =', '// One GET attempt'), part(api, 'async function request(', '// loomd\'s error answer'),
    part(api, 'function refusal(', 'export const qs ='), part(api, 'export const qs =', 'const enc ='),
    part(api, 'export function createApi(', 'const bound ='),
    read('agents-feed.js').replace(/^import .*;\n/gm, '').replace(/^export /gm, ''),
    part(agents, 'let feed =', '// D54:'), part(agents, 'export function syncWorkspaces()', 'async function loadFollowDetail('),
    part(delivery, 'const queuedOf =', '// deliver('), part(delivery, 'function setQueued(', '// Pane headers:'),
    part(delivery, 'function render() {', '// ---------- queue dialog'),
    part(delivery, 'let dialog = null;', '// ---------- composer'),
    'globalThis.exports = { h, createApi, syncWorkspaces, openQueue };',
  ].join('\n');
  vm.runInContext(code, ctx, { filename: 'production-queue-dialog.js' });
  const apis = new Map();
  ctx.apiFor = id => { if (!apis.has(id)) apis.set(id, ctx.exports.createApi(clientFor(id))); return apis.get(id); };
  const h = ctx.exports.h;
  ctx.modal = opts => {
    const gate = deferred(), foot = h('footer'), box = h('section', opts.body, foot);
    for (const b of opts.buttons) foot.append(h('button.btn', { onclick: () => b.onClick?.() }, b.label));
    document.body.append(box);
    const ctl = { box, close: () => { box.remove(); opts.onDispose?.(); gate.resolve(null); } };
    controllers.push(ctl); opts.init(ctl); return gate.promise;
  };
  const current = () => controllers.findLast(x => x.box.isConnected)?.box;
  const button = label => {
    const found = [...current().querySelectorAll('button')].find(b => b.textContent === label);
    assert.ok(found, `button ${label}`); return found;
  };
  return {
    app, panes, calls, held, notices, setQueue, queue, current, event,
    readQueue(run = 'run-a') { return ctx.apiFor(host).queue(run); },
    async boot() { ctx.exports.syncWorkspaces(); feeds.get(host).onState('open'); await settle(); },
    async open(run = 'run-a') { void ctx.exports.openQueue(run); await settle(); },
    hold() { holdNextQueue = true; },
    confirm(value) { confirm = value; },
    holdConfirm() { confirmGate = deferred(); return confirmGate; },
    failReads(count = 1) { failedReads = count; },
    failHide() { failHide = true; },
    async hide() { await button('移除 Argo 记录')._on.click(); await settle(); },
    async click(label) { await button(label)._on.click(); await settle(); },
    async clickSend() { const b = current().querySelector('.dq-send-now'); assert.ok(b); await b._on.click(); await settle(); },
    async switchHost(id) { host = id; for (const ctl of controllers) ctl.close(); ctx.exports.syncWorkspaces(); feeds.get(host).onState('open'); await settle(); },
    async switchWorkspace(id) { app.wsId = id; bus.emit('workspace'); await settle(); },
    close() { for (const ctl of controllers) ctl.close(); },
    queueGETs(hostID = 'host-a') { return calls.filter(x => x.hostID === hostID && x.method === 'GET' && /\/queue(?:\?|$)/.test(x.path)).length; },
  };
}

test('successful native hide invalidates an older in-flight queue snapshot', async () => {
  const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('hidden-original')])); await p.boot(); await p.open();
  p.hold(); p.event('host-a', 'run-a'); await settle(); assert.equal(p.held.length, 1);
  p.confirm(true); await p.hide();
  assert.equal(p.current().querySelectorAll('details').length, 0, 'write acknowledgement clears the DOM');
  assert.equal(p.queueGETs(), 2, 'the follow-up cannot start before the old read ends');
  p.held[0].resolve(); await settle();
  assert.equal(p.current().querySelectorAll('details').length, 0, 'the old read cannot resurrect the hidden row');
  assert.equal(p.queue('host-a', 'run-a').items.length, 0);
  assert.equal(p.app.agents.get('run-a').nativeHistory, 0);
  assert.equal(p.queueGETs(), 3, 'the old read settles before one necessary follow-up');
  p.close();
});

test('events during a deduped read retain one dirty follow-up and show the native transition', async () => {
  const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('changing', 'unknown')])); await p.boot(); await p.open();
  p.hold(); p.event('host-a', 'run-a'); await settle(); assert.equal(p.held.length, 1);
  p.setQueue('host-a', 'run-a', view('run-a', [native('changing', 'accepted')]));
  p.event('host-a', 'run-a'); p.event('host-a', 'run-a'); p.event('host-a', 'run-a'); await settle();
  assert.equal(p.queueGETs(), 2, 'consecutive events join the active read without a parallel request');
  p.held[0].resolve(); await settle();
  assert.equal(p.current().querySelector('strong').textContent, 'Codex 已接收');
  assert.equal(p.queue('host-a', 'run-a').items[0].native.state, 'accepted');
  assert.equal(p.queueGETs(), 3, 'initial read + old read + one coalesced follow-up');
  p.close();
});

test('a failed queue read stops without spinning and a later event recovers', async () => {
  const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('after-recovery')])); await p.boot();
  p.failReads(); await p.open();
  assert.match(p.current().querySelector('.dq-empty').textContent, /fixture read failure/);
  assert.equal(p.queueGETs(), 1);
  await settle(); await settle();
  assert.equal(p.queueGETs(), 1, 'a failure does not schedule itself again');
  p.event('host-a', 'run-a'); await settle();
  assert.equal(p.queueGETs(), 2);
  assert.match(p.current().querySelector('summary.dq-text').textContent, /after-recovery/);
  p.close();
});

test('cancelled and failed hide do not invalidate the existing native row as a successful write does', async () => {
  for (const outcome of ['cancel', 'failure']) {
    const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('still-present')])); await p.boot(); await p.open();
    p.hold(); p.event('host-a', 'run-a'); await settle(); assert.equal(p.held.length, 1);
    p.confirm(outcome === 'failure'); if (outcome === 'failure') p.failHide();
    await p.hide();
    assert.equal(p.calls.filter(x => x.method === 'DELETE').length, outcome === 'failure' ? 1 : 0);
    p.held[0].resolve(); await settle();
    assert.match(p.current().querySelector('summary.dq-text').textContent, /still-present/);
    assert.equal(p.app.agents.get('run-a').nativeHistory, 1);
    assert.equal(p.queueGETs(), outcome === 'failure' ? 3 : 2);
    if (outcome === 'failure') assert.ok(p.notices.some(x => /fixture hide refused/.test(x)));
    p.close();
  }
});

test('old responses cannot pollute a dialog after a host or run change', async () => {
  for (const change of ['host', 'run']) {
    const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('OLD-A')])); await p.boot(); p.hold(); await p.open();
    assert.equal(p.held.length, 1);
    if (change === 'host') {
      p.setQueue('host-b', 'run-a', view('run-a', [native('CURRENT-B'), native('B-SECOND')]));
      await p.switchHost('host-b'); await p.open();
    } else {
      p.setQueue('host-a', 'run-b', view('run-b', [native('CURRENT-B')])); await p.open('run-b');
    }
    p.held[0].resolve(); await settle();
    assert.match(p.current().querySelector('summary.dq-text').textContent, /CURRENT-B/);
    assert.doesNotMatch(p.current().textContent, /OLD-A/);
    if (change === 'host') assert.equal(p.app.agents.get('run-a').nativeHistory, 2);
    p.close();
  }
});

test('ordinary withdraw and send-now receipts keep native state and queue counts correct', async () => {
  for (const action of ['withdraw', 'send']) {
    const p = page();
    p.setQueue('host-a', 'run-a', view('run-a', [pending('pending-1'), native('native-1', 'accepted')]));
    await p.boot(); await p.open();
    if (action === 'withdraw') await p.click('撤回'); else await p.clickSend();
    assert.equal(p.calls.filter(x => x.method !== 'GET').length, 1);
    assert.equal(p.current().querySelectorAll('details').length, 1);
    assert.equal(p.current().querySelector('strong').textContent, 'Codex 已接收');
    assert.equal(p.current().querySelectorAll('.dq-send-now').length, 0);
    assert.deepEqual(p.queue('host-a', 'run-a').items.map(x => x.id), ['native-1']);
    assert.equal(p.app.agents.get('run-a').queued, 0);
    assert.equal(p.app.agents.get('run-a').nativeHistory, 1);
    p.close();
  }
});

test('reopened dialogs read independently of a cancelled old snapshot, including late errors', async t => {
  for (const hide of [false, true]) for (const failure of [false, true]) await t.test(`${hide ? 'hide' : 'accepted'}/${failure ? 'error' : 'success'}`, async () => {
    const p = page();
    p.setQueue('host-a', 'run-a', view('run-a', [pending('keep-entry'), native('changing', 'unknown')]));
    await p.boot(); await p.open();
    const first = p.calls.find(x => x.path === '/api/agents/run-a/queue');
    const details = p.current().querySelector('.dq-native details');
    details.open = true; await details._on.toggle();
    assert.equal(p.calls.find(x => x.path === '/api/agents/run-a/queue/changing').signal, first.signal, 'full reads belong to the same dialog');
    p.hold(); p.event('host-a', 'run-a'); await settle();
    assert.equal(p.held.length, 1);
    if (hide) { p.confirm(true); await p.hide(); }
    else { p.setQueue('host-a', 'run-a', view('run-a', [pending('keep-entry'), native('changing', 'accepted')])); p.event('host-a', 'run-a'); await settle(); }
    p.close();
    assert.equal(first.signal.aborted, true, 'closing synchronously cancels owned reads');
    await p.open();
    // 旧挂起GET与新dialog首次GET独立；取消请求仍计入全部GET。
    assert.equal(p.queueGETs(), 3);
    const newest = p.calls.filter(x => x.path === '/api/agents/run-a/queue').at(-1);
    assert.notEqual(newest.signal, first.signal);
    assert.equal(newest.signal.aborted, false);
    const check = () => {
      assert.equal(p.current().querySelectorAll('.dq-native').length, hide ? 0 : 1);
      if (!hide) assert.equal(p.current().querySelector('strong').textContent, 'Codex 已接收');
      assert.equal(p.app.agents.get('run-a').nativeHistory, hide ? 0 : 1);
      assert.equal(p.queue('host-a', 'run-a').items.filter(x => x.native).length, hide ? 0 : 1);
      assert.equal(p.current().querySelectorAll('.dq-send-now').length, 1, 'ordinary pending stays reachable');
    };
    check();
    if (failure) p.failReads();
    // HTTP deliberately ignores cancellation and completes the old response.
    p.held[0].resolve(); await settle(); check();
    assert.equal(p.queueGETs(), 3, 'a closed owner does not follow its dirty read');
    p.close(); assert.equal(newest.signal.aborted, true);
  });
});

test('dialog ownership leaves unrelated unsignaled API read dedupe intact', async () => {
  const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('changing', 'unknown')]));
  await p.boot(); p.hold();
  const a = p.readQueue(), b = p.readQueue(); await settle();
  assert.equal(p.queueGETs(), 1, 'unowned same-URL callers share one request');
  p.setQueue('host-a', 'run-a', view('run-a', [native('changing', 'accepted')])); await p.open();
  assert.equal(p.queueGETs(), 2, 'dialog does not join the shared old read');
  assert.equal(p.current().querySelector('strong').textContent, 'Codex 已接收');
  p.held[0].resolve(); await Promise.all([a, b]); await settle();
  assert.equal(p.queueGETs(), 2);
  assert.equal(p.current().querySelector('strong').textContent, 'Codex 已接收'); p.close();
});

test('a pending refresh does not silently cancel confirmation for an unchanged native action row', async () => {
  const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('retired')])); await p.boot(); await p.open();
  const confirm = p.holdConfirm(), action = p.hide(); await settle();
  p.hold(); p.event('host-a', 'run-a'); await settle();
  confirm.resolve(true); await action;
  assert.equal(p.calls.filter(x => x.method === 'DELETE').length, 1);
  assert.equal(p.current().querySelectorAll('.dq-native').length, 0);
  assert.equal(p.notices.some(x => x.includes('未移除记录')), false);
  p.held[0].resolve(); await settle();
  assert.equal(p.queueGETs(), 3);
  assert.equal(p.app.agents.get('run-a').nativeHistory, 0); p.close();
});

test('a replaced action row rejects a late hide confirmation and reports that nothing was removed', async t => {
  for (const change of ['state', 'identity', 'row', 'removed']) await t.test(change, async () => {
    const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [pending('keep-entry'), native('same-id', 'unknown')]));
    await p.boot(); await p.open(); const confirm = p.holdConfirm(), action = p.hide(); await settle();
    const replacement = native('same-id', change === 'state' ? 'accepted' : 'unknown');
    if (change === 'row') replacement.text = 'fixture same-id updated';
    if (change === 'identity') replacement.target.session = 'replacement-thread';
    const v = view('run-a', change === 'removed' ? [pending('keep-entry')] : [pending('keep-entry'), replacement]);
    if (change === 'identity') v.identity.session = 'replacement-thread';
    p.setQueue('host-a', 'run-a', v); p.event('host-a', 'run-a'); await settle();
    confirm.resolve(true); await action;
    assert.equal(p.calls.filter(x => x.method === 'DELETE').length, 0);
    assert.ok(p.notices.some(x => x.includes('未移除记录')));
    assert.equal(p.app.agents.get('run-a').nativeHistory, change === 'removed' ? 0 : 1);
    if (change === 'state') assert.equal(p.current().querySelector('strong').textContent, 'Codex 已接收');
    if (change === 'identity') assert.match(p.current().textContent, /replacement-thread/);
    p.close();
  });
});

test('host, run, workspace and close changes cancel owned reads and reject late hide confirmation', async t => {
  for (const change of ['host', 'run', 'workspace', 'close']) await t.test(change, async () => {
    const p = page(); p.setQueue('host-a', 'run-a', view('run-a', [native('OLD')])); await p.boot(); await p.open();
    const oldRead = p.calls.find(x => x.path === '/api/agents/run-a/queue');
    const confirm = p.holdConfirm(), action = p.hide(); await settle();
    if (change === 'host') { p.setQueue('host-b', 'run-a', view('run-a', [native('CURRENT')])); await p.switchHost('host-b'); await p.open(); }
    else if (change === 'run') { p.setQueue('host-a', 'run-b', view('run-b', [native('CURRENT')])); await p.open('run-b'); }
    else if (change === 'workspace') await p.switchWorkspace('other');
    else p.close();
    assert.equal(oldRead.signal.aborted, true);
    const reads = p.queueGETs(); confirm.resolve(true); await action;
    assert.equal(p.calls.filter(x => x.method === 'DELETE').length, 0);
    assert.equal(p.queueGETs(), reads, 'old confirmation cannot restart an old owner');
    assert.ok(p.notices.some(x => x.includes('未移除记录')));
    assert.equal(p.queue('host-a', 'run-a').items[0].id, 'OLD');
    if (change === 'host' || change === 'run') assert.match(p.current().textContent, /CURRENT/);
    else assert.equal(p.current(), undefined);
    p.close();
  });
});

test('UX-04: bulk 清除已接收记录 clears only accepted native rows and preserves unknown/pending', async () => {
  const p = page();
  p.setQueue('host-a', 'run-a', view('run-a', [pending('p1'), native('acc-1', 'accepted'), native('unk-1', 'unknown'), native('acc-2', 'accepted')]));
  await p.boot(); await p.open();
  const clearBtn = [...p.current().querySelectorAll('button')].find(b => b.textContent === '清除已接收记录');
  assert.ok(clearBtn);
  assert.equal(clearBtn.hidden, false);
  assert.equal(clearBtn.disabled, false);
  p.confirm(false);
  await p.click('清除已接收记录');
  assert.equal(p.calls.filter(x => x.method === 'DELETE').length, 0, 'cancelled bulk hide sends no DELETE');
  p.confirm(true);
  await p.click('清除已接收记录');
  const deletes = p.calls.filter(x => x.method === 'DELETE');
  assert.equal(deletes.length, 1);
  assert.equal(deletes[0].path, '/api/agents/run-a/queue/native');
  assert.deepEqual(deletes[0].body, { ids: ['acc-1', 'acc-2'] });
  assert.deepEqual(p.queue('host-a', 'run-a').items.map(x => x.id), ['p1', 'unk-1']);
  assert.equal(clearBtn.hidden, true, 'button hides once no accepted records remain');
  p.close();
});

test('UX-19: identical-JSON and header-only refreshes preserve DOM rows/details/confirmations while updating blocked controls in place', async () => {
  const p = page();
  p.setQueue('host-a', 'run-a', view('run-a', [pending('p1'), native('acc-1', 'accepted')]));
  await p.boot(); await p.open();
  const rowBefore = p.current().querySelector('.dq-item');
  const nativeRowBefore = p.current().querySelector('.dq-native');
  const details = rowBefore.querySelector('details');
  details.open = true;
  // Header-only state/hold update (e.g. countdown tick or waiting transition) must NOT rebuild list.
  const waiting = { ...p.queue('host-a', 'run-a'), state: 'waiting', hold: 'Agent 正在等你回答（3 秒后）' };
  p.setQueue('host-a', 'run-a', waiting);
  p.event('host-a', 'run-a'); await settle();
  assert.equal(p.current().querySelector('.dq-item'), rowBefore, 'list row node is preserved across header-only refresh');
  assert.equal(p.current().querySelector('.dq-native'), nativeRowBefore);
  assert.equal(details.open, true, 'expanded details stays open');
  const sendBtn = p.current().querySelector('.dq-send-now');
  const flushBtn = [...p.current().querySelectorAll('button')].find(b => b.textContent === '全部立即发送');
  assert.equal(sendBtn.disabled, true, 'AG-03: tracked send-now button disabled in place on waiting state');
  assert.equal(flushBtn.disabled, true);
  assert.match(p.current().querySelector('.dq-hold').textContent, /3 秒后/);
  // Confirming 移除 Argo 记录 survives an identical-JSON background refresh!
  const confirm = p.holdConfirm(), hiding = p.hide(); await settle();
  p.event('host-a', 'run-a'); await settle();
  confirm.resolve(true); await hiding;
  assert.equal(p.calls.filter(x => x.method === 'DELETE').length, 1, 'hide succeeds after identical-JSON background refresh');
  assert.equal(p.current().querySelectorAll('.dq-native').length, 0);
  p.close();
});
