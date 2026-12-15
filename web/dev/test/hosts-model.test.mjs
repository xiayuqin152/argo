// U133/D41 P2: what the page knows about every host, and which workspace opens
// first. node --test web/dev/test/hosts-model.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  ambiguousProjectNames, ageText, cleanShellHosts, directoryOf, makeCatalog, mergeHosts, parseCatalog,
  sameViews, startupTarget, stateText, statusLine, summarize,
} from '../../js/hosts-model.js';

const LOCAL = '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11';
const DEV = '11111111-2222-4333-8444-555555555555';
const DEV2 = '22222222-3333-4444-8555-666666666666';
const shellHost = (id, state, extra = {}) => ({ id, name: id === LOCAL ? '本地' : 'SG 远程', kind: id === LOCAL ? 'local' : 'remote', state, ...extra });
const routed = (id, state = 'online') => ({ id, name: id, kind: id === LOCAL ? 'local' : 'remote', state, capabilities: ['terminals.flow'] });

test('the shell list is authoritative for order and state; a host needs its route to count as online', () => {
  const shell = cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'online'), shellHost(DEV2, 'online')]);
  const views = mergeHosts({ shell, router: [routed(DEV)], pageHost: LOCAL });
  assert.deepEqual(views.map((v) => v.id), [LOCAL, DEV, DEV2], 'saved order');
  assert.equal(views[0].online, true, 'the daemon that served the page is reached directly');
  assert.equal(views[1].online, true);
  assert.equal(views[2].state, 'connecting', 'the shell says online but no route is registered yet: still connecting');
  assert.equal(views[2].online, false);
  assert.deepEqual(views[1].capabilities, ['terminals.flow']);
});

test('every not-online state names the one action that helps, and only the interactive ones may ask the user', () => {
  const shell = cleanShellHosts([
    shellHost(DEV, 'deferred'), shellHost(DEV2, 'needs-pairing'),
    shellHost('d3', 'offline', { attempt: 1 }), shellHost('d4', 'stopped'), shellHost('d5', 'connecting'),
  ]);
  const views = mergeHosts({ shell, router: [], pageHost: LOCAL });
  const by = Object.fromEntries(views.map((v) => [v.id, v]));
  assert.deepEqual([by[DEV].action.op, by[DEV].action.interactive], ['connect', true]);
  assert.deepEqual([by[DEV2].action.op, by[DEV2].action.interactive], ['pair', true]);
  assert.deepEqual([by.d3.action.op, by.d3.action.interactive], ['reconnect', false]);
  assert.deepEqual([by.d4.action.op, by.d4.action.interactive], ['reconnect', false]);
  assert.equal(by.d5.action, null, 'connecting needs nothing from the user');
  assert.equal(stateText(by.d3), '连接中断（重连 1/3）');
  assert.equal(stateText(by.d4), '重连已停止（3/3）');
  assert.equal(stateText(by[DEV2]), '需重新配对');
  assert.equal(statusLine(by[DEV]), 'SG 远程 · 待连接');
});

test('a plain browser has no shell: the router alone decides, and the page host is always listed first', () => {
  const views = mergeHosts({ shell: null, router: [routed(DEV), routed(DEV2, 'offline')], pageHost: 'self' });
  assert.deepEqual(views.map((v) => [v.id, v.state]), [['self', 'online'], [DEV, 'online'], [DEV2, 'offline']]);
  assert.equal(views[2].action, null, 'a plain browser has no shell to connect or reconnect anything, so it offers no button');
});

test('an unknown shell state is kept as 状态未知; malformed entries are still dropped', () => {
  const clean = cleanShellHosts([shellHost(DEV, 'online'), { id: DEV2, state: 'weird' }, { id: '../x', state: 'online' }, null, shellHost(DEV, 'offline')]);
  // A shell newer than this page must not make its host disappear: the host
  // stays listed (and keeps its saved catalog) as 「状态未知」.
  assert.deepEqual(clean.map((h) => [h.id, h.state]), [[DEV, 'online'], [DEV2, 'unknown']], 'bad id and duplicates are dropped; the first wins');
  assert.equal(stateText({ state: 'unknown' }), '状态未知');
  assert.equal(cleanShellHosts('nope'), null);
});

test('the directory the client routes by marks a host online only when it is usable', () => {
  const views = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'offline'), shellHost(DEV2, 'online')]), router: [routed(DEV2)], pageHost: LOCAL });
  const dir = Object.fromEntries(directoryOf(views).map((e) => [e.id, e.state]));
  assert.deepEqual(dir, { [LOCAL]: 'online', [DEV]: 'offline', [DEV2]: 'online' });
});

test('a redraw happens exactly when something a user can see changed', () => {
  const a = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'offline', { attempt: 1 })]), router: [], pageHost: LOCAL });
  const b = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'offline', { attempt: 1 })]), router: [routed(DEV, 'offline')], pageHost: LOCAL });
  assert.equal(sameViews(a, b), true, 'capabilities of an offline host are not something the page redraws for');
  const c = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'offline', { attempt: 2 })]), router: [], pageHost: LOCAL });
  assert.equal(sameViews(a, c), false, 'the attempt counter is shown');
});

test('the shell egress flag is kept only when it is a boolean, and a flip is visible', () => {
  const one = (extra) => cleanShellHosts([shellHost(DEV, 'online', extra)])[0];
  assert.equal(one({ browserViaDevMachine: true }).browserViaDevMachine, true);
  assert.equal(one({ browserViaDevMachine: false }).browserViaDevMachine, false);
  assert.equal('browserViaDevMachine' in one({ browserViaDevMachine: 'true' }), false, 'a non-boolean is not guessed');
  assert.equal('browserViaDevMachine' in one({}), false, 'an older shell says nothing');
  const view = (flag) => mergeHosts({
    shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'online', { browserViaDevMachine: flag })]),
    router: [routed(DEV)], pageHost: LOCAL,
  });
  const off = view(false), on = view(true);
  assert.equal(off[1].browserViaDevMachine, false, 'mergeHosts carries the field into the view');
  assert.equal(on[1].browserViaDevMachine, true);
  assert.equal(sameViews(off, on), false, 'turning egress on/off is a redraw');
});

test('a changed editor origin is a visible host change', () => {
  const view = (origin) => mergeHosts({
    shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'online')]),
    router: [{ ...routed(DEV), editorOrigin: origin }], pageHost: LOCAL,
  });
  const a = view('http://127.0.0.1:52001');
  assert.equal(a[1].editorOrigin, 'http://127.0.0.1:52001');
  assert.equal(sameViews(a, view('http://127.0.0.1:52001')), true);
  assert.equal(sameViews(a, view('http://127.0.0.1:52002')), false, 'a re-registered host gets a new E_host');
});

test('the status bar summary counts remote hosts only and picks the worst state worth showing', () => {
  const mk = (...states) => mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), ...states.map((s, i) => shellHost(`h${i}`, s))]), router: states.map((_, i) => routed(`h${i}`)), pageHost: LOCAL });
  assert.equal(summarize(mk()), null, 'no remote host, nothing to show');
  assert.deepEqual(summarize(mk('online', 'online')), { total: 2, online: 2, tone: 'ok', label: '2 台远程' });
  assert.deepEqual(summarize(mk('online', 'connecting')), { total: 2, online: 1, tone: 'busy', label: '远程 1/2' });
  assert.equal(summarize(mk('online', 'needs-pairing')).tone, 'warn');
  assert.equal(summarize(mk('stopped')).label, '远程 0/1');
});

// D64: a host whose loomd is below the page protocol is shown as needing an
// upgrade, is never online, and its one action retries the handshake.
test('an incompatible host can reconnect after a server-side update', () => {
  const views = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'needs-upgrade')]), router: [routed(DEV)], pageHost: LOCAL });
  const v = views.find((x) => x.id === DEV);
  assert.equal(v.state, 'needs-upgrade');
  assert.equal(v.online, false);
  assert.deepEqual(v.action, { op: 'reconnect', label: '更新后重连', interactive: true });
  assert.equal(stateText(v), '需要升级');
  assert.equal(summarize(views).tone, 'warn');
});

test('only a project name that exists on more than one host is told apart in words', () => {
  const by = new Map([[LOCAL, [{ name: 'loom' }, { name: 'docs' }]], [DEV, [{ name: 'Loom ' }, { name: 'api' }]]]);
  assert.deepEqual([...ambiguousProjectNames(by)], ['loom'], 'case and padding do not make a different project');
});

test('a catalog snapshot only restores rows that can be shown, and only for its own host', () => {
  const c = makeCatalog(DEV, [{ id: 'p1', name: 'a' }, { name: 'no id' }], [{ id: 'w1', roots: [] }, { id: 'w2' }], 1000);
  const back = parseCatalog(JSON.parse(JSON.stringify(c)), DEV);
  assert.deepEqual(back.projects.map((p) => p.id), ['p1']);
  assert.deepEqual(back.workspaces.map((w) => w.id), ['w1'], 'a workspace without roots cannot be rendered');
  assert.equal(parseCatalog(JSON.parse(JSON.stringify(c)), DEV2), null, 'another host\'s snapshot is not this host\'s');
  assert.equal(parseCatalog({ ...c, v: 99 }, DEV), null);
  assert.equal(parseCatalog(null, DEV), null);
});

test('age text is coarse and never claims freshness it does not have', () => {
  const now = 10_000_000;
  assert.equal(ageText(now - 5_000, now), '刚刚');
  assert.equal(ageText(now - 5 * 60_000, now), '5 分钟前');
  assert.equal(ageText(now - 3 * 3600_000, now), '3 小时前');
  assert.equal(ageText(0, now), '');
});

test('startup opens the last workspace on its own host, even a host that is still connecting', () => {
  const views = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'connecting')]), router: [], pageHost: LOCAL });
  const catalogs = new Map([[LOCAL, { workspaces: [{ id: 'w1' }] }], [DEV, { workspaces: [{ id: 'w9' }, { id: 'w10' }] }]]);
  assert.deepEqual(startupTarget({ last: { hostID: DEV, wsID: 'w10' }, views, catalogs, pageHost: LOCAL }), { hostID: DEV, wsID: 'w10', waiting: false });
});

test('with nothing remembered the page host opens first; with no project there it moves to the first host that has one', () => {
  const views = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'online')]), router: [routed(DEV)], pageHost: LOCAL });
  const both = new Map([[LOCAL, { workspaces: [{ id: 'l1' }] }], [DEV, { workspaces: [{ id: 'd1' }] }]]);
  assert.equal(startupTarget({ last: null, views, catalogs: both, pageHost: LOCAL }).hostID, LOCAL);
  const onlyDev = new Map([[LOCAL, { workspaces: [] }], [DEV, { workspaces: [{ id: 'd1' }] }]]);
  assert.deepEqual(startupTarget({ last: null, views, catalogs: onlyDev, pageHost: LOCAL }), { hostID: DEV, wsID: 'd1', waiting: false });
});

test('a remembered workspace that is not cached yet is waited for, and is not replaced by another host\'s workspace for good', () => {
  const views = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'connecting')]), router: [], pageHost: LOCAL });
  const catalogs = new Map([[LOCAL, { workspaces: [{ id: 'l1' }] }]]);
  const t = startupTarget({ last: { hostID: DEV, wsID: 'w10' }, views, catalogs, pageHost: LOCAL });
  assert.deepEqual(t, { hostID: LOCAL, wsID: 'l1', waiting: true }, 'shown meanwhile, marked as waiting for the remembered host');
  assert.equal(startupTarget({ last: null, views: [], catalogs: new Map(), pageHost: LOCAL }), null);
});

test('a host that is down is never a startup target of its own accord', () => {
  const views = mergeHosts({ shell: cleanShellHosts([shellHost(LOCAL, 'online'), shellHost(DEV, 'offline')]), router: [], pageHost: LOCAL });
  const catalogs = new Map([[LOCAL, { workspaces: [] }], [DEV, { workspaces: [{ id: 'd1' }] }]]);
  assert.equal(startupTarget({ last: null, views, catalogs, pageHost: LOCAL }), null, 'the cached workspace of a down host opens only when it was the remembered one');
});
