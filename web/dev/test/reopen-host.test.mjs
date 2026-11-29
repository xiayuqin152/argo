// Actual batch/single reopen lifecycle with deferred fake API replies.
// No terminal process, service, session record or user configuration is read.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { HostScopedMap } from '../../js/host-client.js';
import { storageSlot } from '../../js/host-storage.js';
import * as closed from '../../js/termclosed-model.js';

const A = '00000000-0000-0000-0000-00000000000a';
const B = '00000000-0000-0000-0000-00000000000b';
const plain = value => JSON.parse(JSON.stringify(value));
const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const treeHelpers = source.match(/^export const paneKey = .*$/m)[0].replace('export ', '')
  + '\n' + source.match(/^const leaves = .*$/m)[0] + '\n' + source.match(/^const leafKeys = .*$/m)[0];
const body = source.slice(source.indexOf('function adoptReopened('), source.indexOf('// FT110-02 在此重新打开:')).replace(/^export /gm, '');
const capture = source.slice(source.indexOf('function closeRecordOf('), source.indexOf('// A deleted workspace\'s ended terminals'));
const storage = source.slice(source.indexOf('const closedKey ='), source.indexOf('function closeRecordOf('))
  + source.slice(source.indexOf('function forgetClosed('), source.indexOf('const closedKindLabel ='));

function fixture() {
  let host = A;
  const ui = () => ({ tabs: [], active: null });
  const layouts = new Map([[A, ui()], [B, ui()]]), data = new Map();
  const panes = new HostScopedMap(() => host), termCtx = new HostScopedMap(() => host);
  const app = { agents: new Map(), wsId: 'same-workspace', ws: { roots: [{ path: '/repo' }] }, terms: new HostScopedMap(() => host) };
  const requests = [], changes = [], warnings = [];
  const document = { activeElement: null, body: {} };
  const hooks = { renderContext: null };
  const recs = [1, 2].map(i => ({ id: 'closed-' + i, kind: 'shell', cwd: '/repo', title: 'shell ' + i, context: 'root:/repo', pane: 'terminal:old-' + i, batch: 'batch' }));
  for (const id of [A, B]) data.set(storageSlot('loom.closed', id, app.wsId), recs.map(rec => ({ ...rec })));
  const focusRef = () => ({ hostID: host, wsID: app.wsId });
  const stillFocused = ref => ref.hostID === host && ref.wsID === app.wsId;
  const pending = (hostID, method, args) => new Promise((resolve, reject) => requests.push({ hostID, method, args, resolve, reject }));
  const sandbox = {
    ...closed, storageSlot, app, panes, termCtx, document, tabOf: () => null, activeHostID: () => host, focusRef, stillFocused,
    store: { get: (key, fallback) => data.get(key) ?? fallback, set: (key, value) => data.set(key, value) },
    withHost: (info, hostID = info?.hostID || host) => ({ ...info, hostID }),
    termKey: id => 'terminal:' + id,
    contextExists: () => true, contextOf: () => 'root:/repo', cur: () => 'root:/repo', size: () => ({ cols: 80, rows: 24 }),
    apiFor: hostID => ({ createTerminal: args => pending(hostID, 'create', args), resumeSession: (id, args) => pending(hostID, 'resume', { id, ...args }) }),
    PANE_TYPES: new Map([['terminal', { create: ({ id }) => ({ id, key: 'terminal:' + id, info: app.terms.get(id) }) }]]),
    ctxUi: () => layouts.get(host),
    saveUiNow: () => changes.push(['save', host]),
    renderContext: () => { changes.push(['context', host]); hooks.renderContext?.(); },
    renderTabs: () => changes.push(['tabs', host]), focusTerminal: id => { changes.push(['focus', host, id]); return true; },
    focusActive: () => { changes.push(['focus-active', host]); return true; },
    bus: { emit: name => changes.push([name, host]) },
    toast: message => warnings.push(message), toastError: (prefix, error) => warnings.push(prefix + error?.message),
    errorLine: error => error.message, basename: path => path.split('/').at(-1),
  };
  const api = vm.runInNewContext(`${treeHelpers}\n${storage}\n${capture}\n${body}\n({reopenBatch,reopenClosed,readClosed,recordClosedPane})`, sandbox);
  return { ...api, app, recs, requests, changes, warnings, layouts, panes, data, document, hooks,
    host: id => { host = id; },
    reply: (i, id = 'same-terminal') => requests[i].resolve({ id, ws: requests[i].args.ws, context: 'root:/repo', cwd: '/repo', alive: true }),
  };
}

test('batch completion after host switch cannot overwrite same-id terms, panes or layout', async () => {
  const f = fixture();
  const pending = f.reopenBatch({ recs: f.recs });
  assert.equal(f.requests.length, 2);
  assert.ok(f.requests.every(request => request.hostID === A));
  f.host(B);
  const info = { id: 'same-terminal', hostID: B, ws: f.app.wsId, title: 'B terminal', alive: true };
  f.app.terms.set(info.id, info);
  f.panes.set('terminal:' + info.id, { key: 'terminal:' + info.id, info });
  const before = plain(f.layouts.get(B));
  f.reply(0); f.reply(1, 'second-terminal');
  const completed = await pending;
  assert.equal(f.app.terms.get(info.id), info);
  assert.equal(f.panes.get('terminal:' + info.id).info, info);
  assert.equal(f.app.terms.size, 1);
  assert.equal(f.panes.size, 1);
  assert.deepEqual(plain(f.layouts.get(B)), before);
  assert.deepEqual(f.changes, []);
  assert.equal(f.readClosed(f.app.wsId, A).length, 0, 'successful source restores are consumed once');
  assert.equal(f.readClosed(f.app.wsId, B).length, 2, 'destination history is untouched');
  f.host(A);
  assert.equal(f.readClosed().length, 0, 'returning to source offers no replay of restored shells');
  assert.equal(completed, false);
});

test('a same-id running conflict on the destination never consumes its closed history', async () => {
  const f = fixture();
  const pending = f.reopenBatch({ recs: f.recs });
  f.host(B); f.app.terms.set('same-terminal', { id: 'same-terminal', hostID: B });
  f.reply(0);
  f.requests[1].reject({ status: 409, body: { terminal: 'same-terminal' }, message: 'already running on A' });
  const completed = await pending;
  assert.equal(f.readClosed(f.app.wsId, A).length, 1, 'only the completed source restore is consumed');
  assert.equal(f.readClosed(f.app.wsId, B).length, 2);
  assert.deepEqual(f.changes, []);
  assert.equal(completed, false);
});

test('same-host successful batch restores tabs once and preserves partial failures for retry', async () => {
  const f = fixture();
  const pending = f.reopenBatch({ recs: f.recs });
  assert.equal(await f.reopenBatch({ recs: f.recs }), false, 'double press cannot create another batch');
  f.reply(0);
  f.requests[1].reject(new Error('fixture failure'));
  assert.equal(await pending, true);
  assert.equal(f.app.terms.size, 1);
  assert.equal(f.panes.size, 1);
  assert.equal(f.layouts.get(A).tabs.length, 1);
  assert.equal(f.readClosed().length, 1);
  assert.ok(f.warnings.at(-1).includes('1 个未能打开'));
  const retry = f.reopenBatch({ recs: f.readClosed() });
  assert.equal(f.requests.length, 3);
  f.reply(2, 'second-terminal');
  assert.equal(await retry, true);
  assert.equal(f.layouts.get(A).tabs.length, 2);
  assert.equal(f.readClosed().length, 0);
});

test('single reopen still consumes its source success and does not adopt it on another host', async () => {
  const f = fixture();
  const pending = f.reopenClosed(f.recs[0]);
  f.host(B); f.reply(0);
  assert.equal(await pending, false);
  assert.equal(f.app.terms.size, 0);
  assert.equal(f.panes.size, 0);
  assert.equal(f.readClosed(f.app.wsId, A).length, 1);
  assert.equal(f.readClosed(f.app.wsId, B).length, 2);
});

test('same-host batch running conflicts consume only their source closed records', async () => {
  const f = fixture();
  f.app.terms.set('running', { id: 'running', hostID: A });
  const pending = f.reopenBatch({ recs: f.recs });
  f.reply(0);
  f.requests[1].reject({ status: 409, body: { terminal: 'running' }, message: 'already running on A' });
  assert.equal(await pending, true);
  assert.equal(f.readClosed('same-workspace', A).length, 0);
  assert.equal(f.readClosed('same-workspace', B).length, 2);
  assert.ok(f.warnings.at(-1).includes('1 个会话已在运行'));
});

test('same-host workspace navigation still cancels batch UI adoption after server success', async () => {
  const f = fixture();
  const pending = f.reopenBatch({ recs: f.recs });
  f.app.wsId = 'another-workspace';
  f.reply(0); f.reply(1, 'second-terminal');
  assert.equal(await pending, false);
  assert.equal(f.app.terms.size, 0);
  assert.deepEqual(f.changes, []);
  assert.equal(f.readClosed('same-workspace', A).length, 0);
});

test('batch reopen restores focus after rebuilding the current split tab', async () => {
  const f = fixture(), c = f.layouts.get(A);
  c.active = 'T';
  c.tabs = [{ id: 'T', tree: { k: 'terminal', id: 'keep' }, focus: 'terminal:keep' }];
  const slotT = { tree: { d: 'h', r: 2 / 3,
    a: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'old-a' }, b: { k: 'terminal', id: 'old-b' } },
    b: { k: 'terminal', id: 'keep' } }, prev: [] };
  const slotU = { tree: { k: 'terminal', id: 'old-d' }, prev: ['T'] };
  const rec = (id, tabId, slot) => ({ id: 'closed-' + id, kind: 'shell', cwd: '/repo', title: id,
    context: 'root:/repo', pane: 'terminal:' + id, tabId, batch: 'batch', why: 'tidy', slot });
  // Newest first, as recordClosed returns the batch: T has A/B closed and keeps
  // the focused C; U's D closes in the same tidy action.
  const recs = [rec('old-d', 'U', slotU), rec('old-b', 'T', slotT), rec('old-a', 'T', slotT)];
  let focuses = 0;
  const owner = { isConnected: true, getClientRects: () => [{}], focus() {
    focuses++;
    f.document.activeElement = owner;
    c.tabs.find(tab => tab.id === 'T').focus = 'terminal:keep';
  } };
  f.document.activeElement = owner;
  f.hooks.renderContext = () => {
    const active = c.tabs.find(tab => tab.id === c.active);
    // renderTab keeps an unchanged lone pane mounted, but T is a split again:
    // buildNode re-parents its existing panes and the browser drops focus.
    if (active && !active.tree.k) f.document.activeElement = f.document.body;
  };
  const pending = f.reopenBatch({ recs });
  assert.equal(f.requests.length, 3);
  f.reply(0, 'new-d'); f.reply(1, 'new-b'); f.reply(2, 'new-a');
  assert.equal(await pending, true);
  assert.equal(c.active, 'T', 'several restored tabs keep the current tab active');
  assert.equal(c.tabs.length, 2);
  assert.equal(c.tabs[0].tree.k, undefined, 'T is a split again');
  assert.equal(focuses, 1, 'the surviving terminal regains the keyboard after re-parenting');
  assert.equal(f.document.activeElement, owner);
  assert.equal(c.tabs[0].focus, 'terminal:keep');
  assert.deepEqual(f.changes.filter(([name]) => name === 'focus' || name === 'focus-active'), []);
});

function closedUserPane(kind, pinned = true) {
  return { ctx: 'root:/repo', hostID: A, label: () => '我的排查',
    info: { cwd: '/repo', pinned,
      ...(kind === 'unmanaged' ? { unmanaged: { engine: 'claude', name: 'Claude Code', session: { id: 'native-1' } } } : {}),
    } };
}

test('manual shell and unmanaged titles survive close storage and the production reopen request', async () => {
  for (const kind of ['shell', 'unmanaged']) {
    const f = fixture();
    f.recordClosedPane(closedUserPane(kind), 'terminal:closed-user');
    const [rec] = f.readClosed();
    assert.equal(rec.pinned, true, `${kind}: close record preserves the user pin`);
    assert.equal(rec.title, '我的排查');
    const pending = f.reopenClosed(rec);
    const request = f.requests[0];
    assert.equal(request.hostID, A);
    assert.equal(request.args.title, '我的排查', `${kind}: recreate/resume must carry the user name`);
    assert.equal(request.args.ws, 'same-workspace');
    assert.equal(request.args.context, 'root:/repo');
    if (kind === 'shell') {
      assert.equal(request.method, 'create');
      assert.equal(request.args.cwd, '/repo');
    } else {
      assert.equal(request.method, 'resume');
      assert.equal(request.args.id, 'native-1');
      assert.equal(request.args.engine, 'claude');
      assert.equal(request.args.profile, '', 'a display label must never become a CLI profile');
    }
    f.reply(0);
    assert.equal(await pending, true);
    assert.equal(f.readClosed().some(r => r.id === rec.id), false);
    assert.equal(f.app.terms.size, 1);
  }
});

test('automatic labels legacy records and managed titles do not become explicit resume names', async () => {
  for (const rec of [
    { kind: 'shell', pinned: false }, { kind: 'unmanaged', pinned: false },
    { kind: 'shell' }, { kind: 'unmanaged' },
    { kind: 'shell', pinned: 'true' }, { kind: 'unmanaged', pinned: true, title: '   ' },
    { kind: 'agent', pinned: true, profile: 'actual-profile', leader: true },
  ]) {
    const f = fixture();
    const record = { ...f.recs[0], session: 'native-1', engine: 'claude', ...rec };
    const pending = f.reopenClosed(record);
    assert.equal(Object.hasOwn(f.requests[0].args, 'title'), false, JSON.stringify(rec));
    if (rec.kind === 'agent') {
      assert.equal(f.requests[0].args.profile, '');
      assert.equal(Object.hasOwn(f.requests[0].args, 'leader'), false, 'cached LD mode is a restore default, not a new selection');
    }
    f.reply(0);
    assert.equal(await pending, true);
  }
});

test('pinned restore after a host switch consumes only the source record without destination writes', async () => {
  for (const kind of ['shell', 'unmanaged']) {
    const f = fixture();
    f.recordClosedPane(closedUserPane(kind), 'terminal:closed-user');
    const [rec] = f.readClosed();
    const pending = f.reopenClosed(rec);
    assert.equal(f.requests[0].args.title, '我的排查');
    f.host(B);
    f.reply(0);
    assert.equal(await pending, false);
    assert.equal(f.requests[0].hostID, A);
    assert.equal(f.readClosed(f.app.wsId, A).some(r => r.id === rec.id), false);
    assert.equal(f.readClosed(f.app.wsId, B).length, 2);
    assert.equal(f.app.terms.size, 0);
    assert.deepEqual(f.changes, []);
  }
});

test('pinned restore in a partial batch keeps failed member metadata for retry', async () => {
  const f = fixture();
  const recs = f.recs.map((r, i) => ({ ...r, ...(i ? { kind: 'unmanaged', engine: 'claude', session: 'native-1', profile: 'Claude Code' } : {}),
    pinned: true, title: i ? 'CLI排查' : 'shell排查' }));
  for (const hostID of [A, B]) f.data.set(storageSlot('loom.closed', hostID, f.app.wsId), recs);
  const pending = f.reopenBatch({ recs: f.readClosed() });
  assert.deepEqual(f.requests.map(r => r.args.title), ['shell排查', 'CLI排查']);
  f.reply(0);
  f.requests[1].reject(new Error('offline fixture'));
  assert.equal(await pending, true);
  const [failed] = f.readClosed();
  assert.equal(failed.title, 'CLI排查');
  assert.equal(failed.pinned, true);
  assert.equal(failed.session, 'native-1');
  const retry = f.reopenClosed(failed);
  assert.equal(f.requests[2].args.title, 'CLI排查');
  assert.equal(f.requests[2].args.profile, '');
  assert.equal(f.requests[2].args.id, 'native-1');
  f.reply(2, 'retried');
  assert.equal(await retry, true);
  assert.equal(f.readClosed().length, 0);
  assert.equal(f.readClosed(f.app.wsId, B).length, 2);
});
