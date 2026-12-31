import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { pageEvents } from './events-harness.mjs';
import { classifyListError, MAX_AUTO_FAILURES } from '../../js/workspace-load.js';
import { ReconnectCycle } from '../../js/reconnect-policy.js';

// Exercise the shipped list publisher, feed lifecycle and batched Agent reads.
// Only transport, HTTP completion, workspace navigation and rendering are fakes.
const mainFile = process.env.ARGO_FEED_MAIN_SOURCE || new URL('../../js/main.js', import.meta.url);
const source = Object.fromEntries(['main', 'agents', 'util'].map((name) =>
  [name, readFileSync(name === 'main' ? mainFile : new URL(`../../js/${name}.js`, import.meta.url), 'utf8')]));
function section(name, start, end) {
  const from = source[name].indexOf(start), to = source[name].indexOf(end, from + start.length);
  assert.ok(from >= 0 && to > from, `${name}: production section ${start}`);
  return source[name].slice(from, to).replace(/^export /gm, '');
}
function deferred() {
  let resolve;
  const promise = new Promise((done) => { resolve = done; });
  return { promise, resolve };
}
const settle = async () => { for (let i = 0; i < 8; i++) await Promise.resolve(); };
const rows = (...ids) => ids.map((id) => ({ id, projectId: 'p0', roots: [] }));

function fixture() {
  let hostID = 'alpha';
  const clients = new Map(), replies = new Map();
  const clientFor = (ref) => {
    if (typeof ref !== 'string') return ref;
    if (!clients.has(ref)) clients.set(ref, { hostID: ref });
    return clients.get(ref);
  };
  const p = pageEvents([{ file: 'agents-feed.js', names: ['agentEventsFeed', 'retireEvents', 'setTimeout', 'clearTimeout'] }], {
    globals: { activeHostID: () => hostID, activeClient: () => clientFor(hostID), clientFor },
  });
  const app = { wsId: null, projects: [], workspaces: [], agentsByWs: new Map() };
  const log = { reads: [], publications: [], opened: [], notices: [] };
  const catalogs = new Map();
  p.bus.on('workspace-lists', () => log.publications.push({ hostID, ids: app.workspaces.map((w) => w.id) }));
  const c = vm.createContext({
    ...p, app, clientFor, AbortController, activeHostID: () => hostID, hostFocused: (id) => id === hostID,
    workspaceKey: (host, ws) => `${host}/${ws}`,
    followSynced: { bound: () => ({ clear() {} }) }, updateBadge() {}, scheduleExpiry() {},
    async readWorkspaceAgents(wsID, runs, host) {
      log.reads.push({ hostID: host, wsID, runs: runs ? [...runs] : null });
      return true;
    },
    catalogOf: (id) => catalogs.get(id),
    navigationIntent: () => () => true, linkUnknown: () => false,
    apiFor: (id) => ({
      workspaces: async () => { const value = replies.get(id); if (value instanceof Error) throw value; return value; },
      projects: async () => [{ id: 'p0' }], projectLayout: async () => ({ groups: [], pinnedWorkspaces: [] }),
    }),
    stampHost: (list, host) => list.map((w) => ({ ...w, hostID: host })),
    noteCatalog: (id, projects, workspaces) => catalogs.set(id, { projects, workspaces }),
    applyLayout() {}, sidebar: { setLoadError() {} }, settleNoWorkspace() {},
    document: { documentElement: { dataset: { ready: '1' } } },
    pageHostID: () => 'page', store: { get: () => null }, storageSlot: () => 'slot', LAYOUT_LAST_WS: 'last',
    switchWorkspace(id) { log.opened.push(id); app.wsId = id; },
    classifyListError, ReconnectCycle, MAX_AUTO_FAILURES,
    errorLine: (error) => error.message, toast: (message) => log.notices.push(message),
  });
  const soon = source.util.split('\n').find((line) => line.startsWith('export const soon =')).replace('export ', '');
  const invalidate = source.main.split('\n').find((line) => line.trim() === 'wsSeq++; wsListSeq++; wsListLoading = false;');
  assert.ok(invalidate, 'production host move invalidates old workspace-list requests');
  vm.runInContext(`
    let feed = null, feedHost = null, feedGeneration = 0, wsSeq = 0, wsListLoading = false, wsListTimer = 0, wsListSeq = 0;
    let wsListPermanentStop = false, wantWs = null;
    const listsRead = new Set(), wsListCycle = new ReconnectCycle(MAX_AUTO_FAILURES);
    ${soon}
    ${section('agents', 'export function syncWorkspaces()', 'async function readWorkspaceAgents(')}
    const agents = { syncWorkspaces };
    ${section('main', 'async function readWorkspaces(', '// What a page script error')}
    this.read = readWorkspaces;
    this.sync = syncWorkspaces;
    this.retire = retireHost;
    this.invalidate = () => { ${invalidate} };
  `, c);
  return {
    ...p, app, log, read: c.read, sync: c.sync, retire: c.retire,
    reply: (id, value) => replies.set(id, value),
    restore(id) { hostID = id; }, // boot restore changes host without moveToHost/retireEvents.
    move(id) {
      const old = p.sock();
      // The existing fake transport lacks close(); model that transport call.
      old.close = () => { old.closed = true; old.open = false; };
      p.retireEvents(hostID);
      c.retire(hostID);
      hostID = id;
      c.invalidate(); // same request invalidation as moveToHost
      Object.assign(app, { wsId: null, projects: [], workspaces: [], agentsByWs: new Map() });
    },
  };
}

test('an empty open feed reads a late workspace list and then its new workspace events', async () => {
  const h = fixture(), delayed = deferred();
  h.reply('alpha', delayed.promise);
  const reading = h.read({ background: true });
  h.sync(); h.sock().up(); // bootDown: the feed opens before the list answers
  assert.deepEqual(h.log.reads, []);
  delayed.resolve(rows('w0', 'w1', 'w2'));
  assert.equal(await reading, true);
  await settle();
  assert.deepEqual(h.log.publications, [{ hostID: 'alpha', ids: ['w0', 'w1', 'w2'] }]);
  assert.deepEqual(h.log.reads, ['w0', 'w1', 'w2'].map((wsID) => ({ hostID: 'alpha', wsID, runs: null })),
    'successful late publication must sync the already-open feed');
  assert.deepEqual(h.log.opened, ['w0']);
  h.frame('agents', undefined, { ws: 'w1', run: 'r1' });
  h.frame('agents', undefined, { ws: 'unknown', run: 'ignored' });
  h.advance(200); await settle();
  assert.deepEqual(h.log.reads.at(-1), { hostID: 'alpha', wsID: 'w1', runs: ['r1'] });
  assert.equal(h.log.reads.length, 4, 'only the newly known workspace event triggers a batched read');
  assert.equal(await h.read(), true);
  assert.equal(h.log.reads.length, 4, 'an unchanged authoritative list does not reread known IDs');
  assert.equal(h.sockets.length, 1);
  assert.equal(h.subscribes().length, 1, 'publication reuses the subscription');
});

test('a first background list failure can recover after the feed opened on an empty list', async () => {
  const h = fixture();
  h.reply('alpha', new Error('fixture unreachable'));
  assert.equal(await h.read({ background: true }), false);
  assert.deepEqual(h.log.publications, []);
  h.sync(); h.sock().up();
  assert.deepEqual(h.log.reads, []);
  h.reply('alpha', rows('w0', 'w1'));
  h.advance(1000); // run the production background retry timer
  await settle();
  assert.deepEqual(h.log.reads.map((r) => r.wsID), ['w0', 'w1'], 'background recovery must populate the existing feed');
  assert.equal(h.subscribes().length, 1);
});

test('late replies and events from a retired host cannot populate the new host feed', async () => {
  const h = fixture(), alpha = deferred(), beta = deferred();
  h.reply('alpha', alpha.promise);
  const oldReading = h.read({ background: true });
  h.sync(); h.sock().up();
  const oldSocket = h.sock(), oldSub = h.subOf('agents');
  h.move('beta');
  h.reply('beta', beta.promise);
  const newReading = h.read({ background: true });
  h.sync(); h.sock().up();
  alpha.resolve(rows('shared', 'alpha-only'));
  assert.equal(await oldReading, false);
  assert.deepEqual(h.log.publications, []);
  assert.deepEqual(h.log.reads, []);
  beta.resolve(rows('shared', 'beta-only'));
  assert.equal(await newReading, true);
  await settle();
  assert.deepEqual(h.log.reads, ['shared', 'beta-only'].map((wsID) => ({ hostID: 'beta', wsID, runs: null })));
  oldSocket.receive({ src: 'agents', sub: oldSub, data: { ws: 'shared', run: 'old' } });
  h.frame('agents', undefined, { ws: 'shared', run: 'new' });
  h.advance(200); await settle();
  assert.deepEqual(h.log.reads.at(-1), { hostID: 'beta', wsID: 'shared', runs: ['new'] });
  assert.equal(h.log.reads.length, 3);
  assert.equal(oldSocket.closed, true);
  assert.equal(h.sockets.length, 2, 'the stale list does not recreate a retired host socket');
});

test('a late list does not read or reopen a closed transport; reconnect reads the new IDs', async () => {
  const h = fixture(), delayed = deferred();
  h.reply('alpha', delayed.promise);
  const reading = h.read({ background: true });
  h.sync(); h.sock().up();
  h.sock().down('closed');
  delayed.resolve(rows('w0', 'w1'));
  assert.equal(await reading, true);
  await settle();
  assert.equal(h.app.workspaces.length, 2);
  assert.deepEqual(h.log.reads, []);
  assert.equal(h.subscribes().length, 1);
  assert.equal(h.sockets.length, 1);
  assert.equal(h.sock().open, false);
  h.sock().up(); await settle();
  assert.deepEqual(h.log.reads.map((r) => r.wsID), ['w0', 'w1']);
});

test('malformed list publication does not sync or turn failed data into an empty list', async () => {
  const h = fixture();
  h.sync(); h.sock().up();
  h.reply('alpha', null);
  assert.equal(await h.read(), false);
  assert.deepEqual(h.log.publications, []);
  assert.deepEqual(h.log.reads, []);
  assert.equal(h.log.notices.length, 1);
  assert.match(h.log.notices[0], /格式异常/);
  assert.equal(h.subscribes().length, 1);
});

test('boot host restore closes and rebinds the Agent feed without replaying old callbacks', async () => {
  const h = fixture();
  h.app.workspaces = rows('shared');
  h.reply('alpha', rows('shared'));
  h.sync(); h.sock().up(); await settle();
  assert.equal(h.log.reads.at(-1).hostID, 'alpha');
  const oldSocket = h.sock(), oldSub = h.subOf('agents');
  h.restore('beta');
  h.reply('beta', rows('shared'));
  h.sync(); h.sock().up(); await settle();
  assert.equal(oldSocket.sent.at(-1).type, 'unsubscribe');
  assert.equal(h.log.reads.at(-1).hostID, 'beta');
  assert.equal(h.subscribes().length, 1, 'the restored host gets one fresh Agent subscription');
  oldSocket.receive({ src: 'agents', sub: oldSub, data: { ws: 'shared', run: 'old' } });
  h.advance(200); await settle();
  assert.equal(h.log.reads.some((r) => r.runs?.includes('old')), false, 'closed generations cannot publish old host data');

  const restored = h.sock();
  h.retire('beta'); h.retire('beta');
  assert.equal(restored.sent.filter((m) => m.type === 'unsubscribe').length, 1, 'retire closes once and is idempotent');
  h.restore('alpha'); h.reply('alpha', rows('shared'));
  h.sync(); h.sock().up(); await settle();
  assert.equal(h.log.reads.at(-1).hostID, 'alpha');
  h.restore('beta');
  h.sync(); h.sock().up(); await settle();
  assert.equal(h.log.reads.at(-1).hostID, 'beta', 'repeated host switches always bind the active host');
});

test('review same-host workspace edits reuse the feed and forget removed IDs', async () => {
  const h = fixture();
  h.app.workspaces = rows('w0');
  h.reply('alpha', rows('w0', 'w1'));
  h.sync(); h.sock().up(); await settle();
  const socket = h.sock(), sub = h.subOf('agents'), subscriptions = h.subscribes().length;
  h.app.workspaces = rows('w0', 'w1');
  h.sync(); await settle();
  assert.equal(h.log.reads.at(-1).wsID, 'w1');
  assert.equal(h.sock(), socket);
  assert.equal(h.subscribes().length, subscriptions);
  h.app.agentsByWs = new Map([['w0', [{ run: 'old' }]], ['w1', []]]);
  h.app.workspaces = rows('w1');
  h.sync();
  assert.equal(h.app.agentsByWs.has('w0'), false);
  socket.receive({ src: 'agents', sub, data: { ws: 'w0', run: 'removed' } });
  h.advance(200); await settle();
  assert.equal(h.log.reads.some((r) => r.runs?.includes('removed')), false);
  assert.equal(h.subscribes().length, subscriptions);
  assert.equal(socket.sent.some((m) => m.type === 'unsubscribe'), false);
});

test('review pre-sync host restore invalidates an old launch callback', async () => {
  const h = fixture();
  h.app.workspaces = rows('shared');
  h.reply('alpha', rows('shared'));
  h.sync(); h.sock().up(); await settle();
  const oldSocket = h.sock(), oldSub = h.subOf('agents'), launches = [];
  h.bus.on('launches-changed', (m) => launches.push(m));
  h.restore('beta'); // production boot sets active host before its final sync.
  oldSocket.receive({ src: 'agents', sub: oldSub, data: { ws: 'shared', launch: { id: 'old' } } });
  assert.deepEqual(launches, []);
});
