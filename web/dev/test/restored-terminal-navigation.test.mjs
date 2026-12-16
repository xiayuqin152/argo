import { beginNavigation } from '../../js/navigation.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { HostScopedMap } from '../../js/host-client.js';
import { contextExists, contextOf } from '../../js/contexts.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const terminals = read('terminals.js'), sidebar = read('sidebar.js');
const section = (source, start, end) => {
  const from = source.indexOf(start), to = source.indexOf(end, from);
  assert.ok(from >= 0 && to > from, start);
  return source.slice(from, to).replace(/^export /gm, '');
};
const root = 'root:/repo';

// Execute the shipped focus/adopt/addPane and sidebar navigation functions.
// Only transport, DOM rendering and the PTY view itself are substituted.
function fixture() {
  let host = 'alpha', saves = 0, ready = 'ready', settling = false;
  const ws = id => ({ id, hostID: host, path: '/repo', roots: [{ path: '/repo' }, { path: '/other' }], tasks: [] });
  const app = { wsId: 'w1', workspaces: [ws('w1'), ws('w2')], ui: { ctx: root, contexts: {} },
    terms: new HostScopedMap(() => host), get ws() { return this.workspaces.find(w => w.id === this.wsId); } };
  const panes = new HostScopedMap(() => host), termCtx = new HostScopedMap(() => host);
  const requests = [], focused = [], notices = [], events = [], created = [], launches = [], resumeChecks = [], forgotten = [];
  const backend = new Map();
  const info = (id, extra = {}) => ({ id, hostID: host, ws: app.wsId, context: root, cwd: '/repo', alive: true, ...extra });
  let fetch = async id => {
    if (!backend.has(id)) throw Object.assign(new Error('终端不存在'), { status: 404 });
    return backend.get(id);
  };
  let resume = async () => { throw new Error('unexpected session launch'); };
  const ctxUi = ctx => app.ui.contexts[ctx] ||= { tabs: [], active: null };
  const keys = tree => !tree ? [] : tree.k ? [`${tree.k}:${tree.id}`] : [...keys(tree.a), ...keys(tree.b)];
  const tabOf = (ctx, key) => ctxUi(ctx).tabs.find(tab => keys(tab.tree).includes(key));
  let pick = async (id, ctx) => { app.wsId = id; if (ctx) app.ui.ctx = ctx; };
  const sandbox = vm.createContext({ app, beginNavigation, panes, termCtx, contextExists, contextOf,
    activeHostID: () => host, sameHostID: (a, b) => a === b,
    focusRef: () => ({ hostID: host, wsID: app.wsId }),
    stillFocused: ref => ref.hostID === host && ref.wsID === app.wsId,
    cur: () => app.ui.ctx, T: () => ctxUi(app.ui.ctx), ctxUi, tabOf,
    paneKey: leaf => `${leaf.k}:${leaf.id}`, termKey: id => `terminal:${id}`,
    withHost: value => ({ ...value, hostID: value.hostID || host }),
    paneOf: (id, hostID = host) => panes.bound(hostID).get(`terminal:${id}`),
    isFloating: () => false, floating: null,
    apiFor: hostID => ({ terminal: id => { requests.push([hostID, id]); return fetch(id); },
      resumeCheck: async (id, body) => { resumeChecks.push([hostID, id, body]); return { leader: false }; },
      resumeSession: (id, body) => { launches.push([hostID, id]); return resume(id, body); } }),
    workspaceStatus: () => ready, workspaceSettling: () => settling, forgetTerminal: (id, hostID) => forgotten.push([id, hostID]),
    saveUiNow: () => { saves++; }, renderContext() {}, renderTab() {}, renderSoon() {},
    activate: id => { ctxUi(app.ui.ctx).active = id; },
    focusNextFrame: (fn, options) => { if (!options?.valid || options.valid()) fn(); },
    document: { activeElement: null, contains: () => false },
    toast: message => notices.push(message), toastError: (prefix, e) => notices.push(prefix + e.message),
    bus: { emit: (name, value) => { events.push([name, value]); if (name === 'want-context') app.ui.ctx = value; } },
    hooks: { pick: (...args) => pick(...args) },
    switchWorkspace: (...args) => pick(...args),
    isFocusedWs: w => w.id === app.wsId && w.hostID === host,
    PANE_TYPES: new Map([['terminal', { create: leaf => {
      const value = app.terms.get(leaf.id);
      const pane = { ...value, info: value, kind: 'terminal', key: `terminal:${leaf.id}`,
        el: { isConnected: true }, get ctx() { return termCtx.get(this.id); }, focus() { focused.push(this.id); } };
      created.push(pane);
      return pane;
    } }]]),
  });
  vm.runInContext(section(terminals, 'export function focusTerminal(', '// N7:'), sandbox);
  vm.runInContext(section(terminals, 'export function addPane(', '// Move one pane'), sandbox);
  vm.runInContext(section(terminals, 'export function adoptTerminal(', '// Reuse existing panes'), sandbox);
  vm.runInContext(section(terminals, 'export function revealPane(', 'export const tabOfPane'), sandbox);
  vm.runInContext(`let navSeq = 0, landing = null; ${section(sidebar, 'async function openAgentRow(', '// N5:')}`, sandbox);
  sandbox.term = { openTerminal: sandbox.openTerminal, focusTerminal: sandbox.focusTerminal,
    workspaceSettling: () => settling };
  vm.runInContext(section(read('main.js'), 'async function openAgentCard(', '\noverview.initOverview'), sandbox);
  vm.runInContext(section(read('sessions.js'), 'export async function launchNativeSession(', '// History is'), sandbox);
  const row = (id, extra = {}) => sandbox.openAgentRow(app.ws, { terminalId: id, context: root, ...extra });
  return { app, sandbox, panes, backend, info, row, ctxUi, requests, focused, notices, events, created, launches, resumeChecks, forgotten,
    saves: () => saves, fetch: fn => { fetch = fn; }, host: id => { host = id; },
    pick: fn => { pick = fn; }, status: value => { ready = value; },
    resume: fn => { resume = fn; }, settling: value => { settling = value; } };
}

test('restored alive terminal absent from the page opens its existing PTY in one tab', async () => {
  const f = fixture(), value = f.info('restored');
  f.backend.set(value.id, value);
  await f.row(value.id);
  assert.equal(f.panes.get('terminal:restored')?.id, value.id);
  assert.equal(f.ctxUi(root).tabs.length, 1);
  assert.deepEqual(f.focused, [value.id]);
  assert.deepEqual(f.notices, []);
  assert.deepEqual(f.requests, [['alpha', value.id]]);
  await f.row(value.id);
  assert.equal(f.ctxUi(root).tabs.length, 1, 'repeated navigation reuses the tab');
  assert.equal(f.created.length, 1, 'one view attaches to the original terminal id');
});

test('an existing terminal pane keeps its tab and view without another request', async () => {
  const f = fixture(), value = f.info('existing');
  const pane = f.sandbox.adoptTerminal(value), tab = f.ctxUi(root).tabs[0];
  await f.row(value.id);
  assert.equal(f.panes.get(pane.key), pane);
  assert.equal(f.ctxUi(root).tabs[0], tab);
  assert.equal(f.ctxUi(root).tabs.length, 1);
  assert.deepEqual(f.requests, []);
  assert.deepEqual(f.focused, [value.id]);
});

test('backend metadata opens the terminal in its actual context', async () => {
  const f = fixture(), value = f.info('moved', { context: 'root:/other', cwd: '/other', hostID: undefined });
  f.backend.set(value.id, value);
  await f.row(value.id);
  assert.equal(f.app.ui.ctx, 'root:/other');
  assert.equal(f.ctxUi('root:/other').tabs[0].tree.id, value.id);
  assert.equal(f.panes.get('terminal:moved').hostID, 'alpha');
  assert.deepEqual(f.focused, [value.id]);
});

test('exited and missing terminals give a history recovery hint without creating a view', async t => {
  for (const missing of [false, true]) await t.test(missing ? '404' : 'alive=false', async () => {
    const f = fixture(), value = f.info('ended', { alive: false });
    f.app.terms.set(value.id, { ...value, alive: true }); // stale page metadata
    if (!missing) f.backend.set(value.id, value);
    await f.row(value.id);
    assert.deepEqual(f.forgotten, missing ? [[value.id, f.sandbox.activeHostID()]] : []);
    assert.equal(f.created.length, 0);
    assert.equal(f.saves(), 0);
    assert.deepEqual(f.focused, []);
    assert.match(f.notices[0], /已经(退出|关闭).*历史会话恢复/);
    assert.equal(f.requests.length, 1);
  });
});

test('a retained exited pane remains viewable, while alive-only navigation rejects it', async () => {
  const f = fixture(), value = f.info('ended', { alive: false });
  const pane = f.sandbox.adoptTerminal(value);
  assert.equal(await f.sandbox.openTerminal(value.id), true);
  assert.equal(await f.sandbox.openTerminal(value.id, { requireAlive: true }), false);
  assert.equal(f.panes.get(pane.key), pane);
  assert.deepEqual(f.focused, [value.id]);
  assert.deepEqual(f.requests, []);
});

test('403 and failed reads surface their error once without attaching or retrying', async t => {
  for (const status of [403, 500]) await t.test(String(status), async () => {
    const f = fixture();
    f.fetch(async () => { throw Object.assign(new Error(`HTTP ${status}`), { status }); });
    assert.equal(await f.sandbox.openTerminal('denied'), false);
    assert.deepEqual(f.requests, [['alpha', 'denied']]);
    assert.equal(f.created.length, 0);
    assert.equal(f.app.terms.size, 0);
    assert.match(f.notices[0], new RegExp(`HTTP ${status}`));
  });
});

test('wrong-host and wrong-workspace responses never enter this layout', async t => {
  for (const extra of [{ hostID: 'beta' }, { ws: 'w2' }]) await t.test(JSON.stringify(extra), async () => {
    const f = fixture();
    f.backend.set('target', f.info('target', extra));
    assert.equal(await f.sandbox.openTerminal('target'), false);
    assert.equal(f.created.length, 0);
    assert.equal(f.saves(), 0);
    assert.equal(f.app.terms.size, 0);
    assert.match(f.notices[0], /不属于/);
  });
});

test('malformed successful responses leave the layout intact and report invalid metadata', async t => {
  for (const value of [null, { id: 'other', alive: true }, { id: 'target', ws: 'w1' }]) await t.test(JSON.stringify(value), async () => {
    const f = fixture();
    f.fetch(async () => value);
    assert.equal(await f.sandbox.openTerminal('target'), false);
    assert.equal(f.created.length, 0);
    assert.equal(f.saves(), 0);
    assert.match(f.notices[0], /信息无效/);
  });
});

test('a saved tab without its pane is reused, and an orphaned pane gets one tab', async t => {
  for (const orphan of [false, true]) await t.test(orphan ? 'orphaned pane' : 'saved tab', async () => {
    const f = fixture(), value = f.info('restored');
    let pane, tab;
    if (orphan) {
      pane = f.sandbox.adoptTerminal(value);
      f.ctxUi(root).tabs.length = 0;
    } else {
      tab = { id: 'original-tab', tree: { k: 'terminal', id: value.id }, focus: 'terminal:restored' };
      f.ctxUi(root).tabs.push(tab);
    }
    f.backend.set(value.id, value);
    assert.equal(await f.sandbox.openTerminal(value.id), true);
    assert.equal(f.ctxUi(root).tabs.length, 1);
    assert.equal(f.created.length, 1);
    if (pane) assert.equal(f.panes.get(pane.key), pane);
    if (tab) assert.equal(f.ctxUi(root).tabs[0], tab);
    assert.deepEqual(f.focused, [value.id]);
  });
});

test('an orphaned pane in another context reattaches its original PTY before switching context', async () => {
  const f = fixture(), targetContext = 'root:/other';
  const value = f.info('restored', { context: targetContext, cwd: '/other' });
  const pane = f.sandbox.adoptTerminal(value);
  f.ctxUi(targetContext).tabs.length = 0;
  let readContext;
  f.fetch(async () => { readContext = f.app.ui.ctx; return value; });
  const opened = await f.sandbox.openTerminal(value.id);
  assert.deepEqual({ opened, readContext, context: f.app.ui.ctx,
    tabs: f.ctxUi(targetContext).tabs.length, focused: f.focused, notices: f.notices },
  { opened: true, readContext: root, context: targetContext, tabs: 1, focused: [value.id], notices: [] });
  assert.equal(f.panes.get(pane.key), pane, 'reuse the existing PTY view');
  assert.equal(f.created.length, 1);
  assert.deepEqual(f.requests, [['alpha', value.id]]);
  assert.deepEqual(f.launches, [], 'navigation must not relaunch the terminal');
  assert.equal(await f.sandbox.openTerminal(value.id), true);
  assert.equal(f.ctxUi(targetContext).tabs.length, 1);
  assert.equal(f.requests.length, 1, 'the attached tab needs no second metadata lookup');
});

test('a floating pane without a tab still opens without switching context or reattaching', async () => {
  const f = fixture(), value = f.info('floating', { context: 'root:/other', cwd: '/other' });
  const pane = f.sandbox.adoptTerminal(value);
  f.ctxUi(value.context).tabs.length = 0;
  let shown = 0;
  f.sandbox.isFloating = p => p === pane;
  f.sandbox.floating = { show: () => { shown++; return true; } };
  assert.equal(await f.sandbox.openTerminal(value.id), true);
  assert.equal(shown, 1);
  assert.equal(f.app.ui.ctx, root);
  assert.equal(f.ctxUi(value.context).tabs.length, 0);
  assert.deepEqual(f.events.filter(([name]) => name === 'want-context'), []);
  assert.deepEqual(f.requests, []);
  assert.deepEqual(f.launches, []);
  assert.equal(f.created.length, 1);
});

test('a superseding context or workspace change during sidebar navigation wins', async t => {
  for (const change of ['context', 'workspace']) await t.test(change, async () => {
    const f = fixture();
    let finish;
    f.pick(() => new Promise(resolve => { finish = resolve; }));
    const pending = f.row('restored');
    if (change === 'context') f.app.ui.ctx = 'root:/other';
    else f.app.wsId = 'w2';
    finish();
    await pending;
    assert.deepEqual(f.requests, []);
    assert.deepEqual(f.focused, []);
    assert.deepEqual(f.notices, []);
  });
});

test('overview and timeline Agent-card navigation attach the restored terminal', async () => {
  const f = fixture(), value = f.info('restored');
  f.backend.set(value.id, value);
  assert.equal(await f.sandbox.openAgentCard({ ...value, terminal: value.id }), true);
  assert.deepEqual(f.focused, [value.id]);
  assert.equal(f.ctxUi(root).tabs.length, 1);
});

test('a card on another host opens that host PTY without touching a same-id local pane', async () => {
  const f = fixture(), local = f.sandbox.adoptTerminal(f.info('same'));
  const value = f.info('same', { hostID: 'beta', ws: 'w2' });
  f.backend.set(value.id, value);
  f.sandbox.hostView = () => ({ online: true });
  f.sandbox.openWorkspace = async (id, context, hostID) => {
    f.host(hostID); f.app.wsId = id;
    f.app.ui = { ctx: context, contexts: {} };
    return true;
  };
  assert.equal(await f.sandbox.openAgentCard({ ...value, terminal: value.id }), true);
  assert.deepEqual(f.requests, [['beta', value.id]]);
  assert.equal(f.panes.get(local.key).hostID, 'beta');
  assert.equal(f.panes.bound('alpha').get(local.key), local);
  assert.equal(f.app.terms.bound('alpha').get(value.id), local.info);
});

test('a sidebar row switches workspace before attaching that workspace terminal', async () => {
  const f = fixture(), value = f.info('restored', { ws: 'w2' });
  f.backend.set(value.id, value);
  f.pick(async (id, ctx) => { f.app.wsId = id; f.app.ui = { ctx, contexts: {} }; });
  await f.sandbox.openAgentRow(f.app.workspaces[1], { terminalId: value.id, context: root });
  assert.equal(f.panes.get('terminal:restored').ws, 'w2');
  assert.equal(f.ctxUi(root).tabs.length, 1);
  assert.deepEqual(f.focused, [value.id]);
});

test('the history vault jump reuses the scoped open path for an API-created terminal', async () => {
  const f = fixture(), value = f.info('running');
  f.backend.set(value.id, value);
  f.sandbox.safe = () => true;
  f.sandbox.at = { hostID: 'alpha' };
  vm.runInContext(section(read('session-vault.js'), '  const navigate =', '  const jumpWorkspace =') + '\nthis.navigate = navigate;', f.sandbox);
  f.sandbox.navigate({ ws: 'w1', terminal: value.id });
  const [, target] = f.events.find(([name]) => name === 'open-in-workspace');
  await target.then();
  assert.deepEqual(f.requests, [['alpha', value.id]]);
  assert.deepEqual(f.focused, [value.id]);
  assert.equal(f.ctxUi(root).tabs.length, 1);
});

test('Agent-card navigation discards a superseding context switch during its workspace read', async () => {
  const f = fixture(), value = f.info('restored');
  let finish;
  f.pick(() => new Promise(resolve => { finish = resolve; }));
  const pending = f.sandbox.openAgentCard({ ...value, terminal: value.id });
  f.app.ui.ctx = 'root:/other';
  finish();
  assert.equal(await pending, false);
  assert.deepEqual(f.requests, []);
  assert.deepEqual(f.focused, []);
});

test('history resume already-running response attaches that PTY without relaunching it', async () => {
  const f = fixture(), value = f.info('running');
  f.backend.set(value.id, value);
  f.resume(async () => { throw Object.assign(new Error('already running'), { status: 409, body: { terminal: value.id } }); });
  assert.equal(await f.sandbox.launchNativeSession({ id: 'native', engine: 'codex', context: root }, 'resume'), 'running');
  assert.deepEqual(JSON.parse(JSON.stringify(f.resumeChecks)), [['alpha', 'native', { ws: 'w1', engine: 'codex', context: root }]]);
  assert.deepEqual(f.launches, [['alpha', 'native']]);
  assert.deepEqual(f.requests, [['alpha', value.id]]);
  assert.deepEqual(f.focused, [value.id]);
  assert.equal(f.created.length, 1);
});

test('a newer history launch wins when an older launch response arrives last', async () => {
  const f = fixture(), replies = new Map();
  f.resume(id => new Promise(resolve => replies.set(id, resolve)));
  const older = f.sandbox.launchNativeSession({ id: 'older-native', engine: 'claude', context: root }, 'resume');
  const newer = f.sandbox.launchNativeSession({ id: 'newer-native', engine: 'claude', context: root }, 'resume');
  replies.get('newer-native')(f.info('newer-terminal'));
  assert.equal(await newer, 'done');
  replies.get('older-native')(f.info('older-terminal'));
  assert.equal(await older, 'stale');
  assert.deepEqual(f.focused, ['newer-terminal']);
  assert.deepEqual(f.created.map(p => p.id), ['newer-terminal']);
});

test('a host/workspace round trip does not revive an older history launch', async () => {
  const f = fixture();
  let finish;
  f.resume(() => new Promise(resolve => { finish = resolve; }));
  const pending = f.sandbox.launchNativeSession({ id: 'older-native', engine: 'claude', context: root }, 'resume');
  f.sandbox.beginNavigation();
  f.host('beta'); f.app.wsId = 'w2';
  f.host('alpha'); f.app.wsId = 'w1';
  finish(f.info('older-terminal'));
  assert.equal(await pending, 'stale');
  assert.deepEqual(f.focused, []);
  assert.deepEqual(f.created, []);
});

test('a late already-running refusal cannot reopen the old terminal after navigation', async () => {
  const f = fixture(), value = f.info('running');
  f.backend.set(value.id, value);
  let fail;
  f.resume(() => new Promise((resolve, reject) => { fail = reject; }));
  const pending = f.sandbox.launchNativeSession({ id: 'older-native', engine: 'claude', context: root }, 'resume');
  f.sandbox.beginNavigation();
  f.host('beta'); f.app.wsId = 'w2';
  f.host('alpha'); f.app.wsId = 'w1';
  fail(Object.assign(new Error('already running'), { status: 409, body: { terminal: value.id } }));
  assert.equal(await pending, 'stale');
  assert.deepEqual(f.focused, []);
  assert.deepEqual(f.created, []);
});

test('digest resume does not revive after navigation during its Agent refresh', async () => {
  const f = fixture();
  let digest, finish;
  f.sandbox.bus.on = (name, fn) => { assert.equal(name, 'digest-open'); digest = fn; };
  f.sandbox.agents = { refreshWs: () => new Promise(resolve => { finish = resolve; }) };
  f.sandbox.app.agents = new Map();
  vm.runInContext(section(read('main.js'), "bus.on('digest-open'", '// FT126-03'), f.sandbox);
  const pending = digest({ id: 'older-run', session: 'older-native', engine: 'claude', ws: 'w1' });
  f.sandbox.beginNavigation();
  f.host('beta'); f.app.wsId = 'w2';
  f.host('alpha'); f.app.wsId = 'w1';
  finish();
  await pending;
  assert.deepEqual(f.launches, []);
  assert.deepEqual(f.focused, []);
  assert.deepEqual(f.created, []);
});

test('a request for a different host/workspace cannot focus even a same-id pane', async t => {
  for (const target of [{ hostID: 'beta' }, { ws: 'w2' }]) await t.test(JSON.stringify(target), async () => {
    const f = fixture(), pane = f.sandbox.adoptTerminal(f.info('same'));
    assert.equal(await f.sandbox.openTerminal('same', target), false);
    assert.equal(f.panes.get(pane.key), pane);
    assert.deepEqual(f.focused, []);
    assert.deepEqual(f.requests, []);
  });
});

test('pending terminal reads are discarded across host/workspace/context changes', async t => {
  for (const change of ['host', 'workspace', 'context', 'workspace round trip']) await t.test(change, async () => {
    const f = fixture(), value = f.info('target');
    let finish;
    f.fetch(() => new Promise(resolve => { finish = resolve; }));
    const pending = f.sandbox.openTerminal(value.id);
    if (change === 'host') f.host('beta');
    if (change === 'workspace') f.app.wsId = 'w2';
    if (change === 'context') f.app.ui.ctx = 'root:/other';
    if (change === 'workspace round trip') f.app.ui = { ctx: root, contexts: {} };
    finish(value);
    assert.equal(await pending, false);
    assert.equal(f.created.length, 0);
    assert.equal(f.app.terms.size, 0);
    assert.equal(f.saves(), 0);
    assert.deepEqual(f.focused, []);
    assert.deepEqual(f.notices, []);
    assert.deepEqual(f.requests, [['alpha', value.id]]);
  });
});

test('a newer navigation wins when an older terminal lookup finishes last', async () => {
  const f = fixture();
  let finish;
  f.fetch(id => id === 'older' ? new Promise(resolve => { finish = resolve; }) : Promise.resolve(f.info(id)));
  const older = f.sandbox.openTerminal('older');
  assert.equal(await f.sandbox.openTerminal('newer'), true);
  finish(f.info('older'));
  assert.equal(await older, false);
  assert.deepEqual(f.focused, ['newer']);
  assert.equal(f.created.length, 1);
});

test('focusing an existing tab cancels an older pending open in the same context', async () => {
  const f = fixture();
  f.sandbox.adoptTerminal(f.info('existing'));
  let finish;
  f.fetch(() => new Promise(resolve => { finish = resolve; }));
  const pending = f.sandbox.openTerminal('older');
  assert.equal(f.sandbox.focusTerminal('existing'), true);
  finish(f.info('older'));
  assert.equal(await pending, false);
  assert.deepEqual(f.focused, ['existing']);
  assert.equal(f.created.length, 1);
});

test('unconfirmed workspace lists and changed target contexts leave the layout intact', async () => {
  const f = fixture();
  f.status('unknown');
  assert.equal(await f.sandbox.openTerminal('target'), false);
  assert.deepEqual(f.requests, []);
  f.status('ready');
  f.backend.set('target', f.info('target', { context: 'root:/other' }));
  assert.equal(await f.sandbox.openTerminal('target', { context: root }), false);
  assert.equal(f.created.length, 0);
  assert.equal(f.saves(), 0);
});
