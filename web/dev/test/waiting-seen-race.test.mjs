import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { waitingSeenRead } from '../../js/waiting-seen-reads.js';
import { unmanagedAgents } from '../../js/manual-agents.js';
import { prepareAgentMembers } from '../../js/agent-members-model.js';

globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };

const { apiFor } = await import('../../js/api.js');
const { app, hostFocused, stampHost } = await import('../../js/state.js');
const { markAgentSeen, markTerminalSeen, questionAnswered } = await import('../../js/agent-seen.js');
const { setActiveHost, setHostDirectory, HostScopedMap, workspaceKey } = await import('../../js/host-client.js');
const { hostAgentSummary } = await import('../../js/statusbar-agents-model.js');
const { isNeedsYou, acknowledgeWaiting } = await import('../../js/agentstate.js');
const { attentionCounts } = await import('../../js/overview-model.js');
const { agentRows } = await import('../../js/sidebar-model.js');
const { keepUnread } = await import('../../js/seen-all-model.js');

const A = '00000000-0000-4000-8000-00000000000a';
const B = '00000000-0000-4000-8000-00000000000b';
const question = (ids = ['q1']) => ({ run: 'same-run', ws: 'other-project', terminal: 'same-terminal', state: 'waiting',
  stateStartedAt: '2026-11-13T03:00:00Z', unread: true, attention: 5, waitingIDs: [...ids],
  ask: { questionID: ids[0], text: 'Continue?', kind: 'permission', unread: true } });
const terminal = (manual, ids = ['q1']) => ({ id: 'same-terminal', ws: 'other-project', alive: true,
  [manual ? 'unmanaged' : 'agent']: { ...question(ids), engine: 'codex' } });
const stateAt = new Date().toISOString();
const finished = (extra = {}) => ({ ...question([]), ask: null, state: 'done', stateStartedAt: stateAt, attention: 2, ...extra });
const json = (body, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };

function setup(t, fetcher) {
  setHostDirectory([A, B].map((id) => ({ id, name: id, kind: 'remote', state: 'online' })));
  setActiveHost(A);
  app.workspaces = [{ id: 'other-project' }, { id: 'next-project' }];
  app.wsId = 'other-project';
  for (const host of [A, B]) {
    app.agents.bound(host).clear();
    app.agentsByWs.bound(host).clear();
    const card = question();
    app.agents.bound(host).set(card.run, card);
    app.agentsByWs.bound(host).set(card.ws, [card]);
  }
  app.terms.clear();
  t.mock.method(globalThis, 'fetch', fetcher);
}

const managedReads = [
  ['workspace agents', (api) => api.agents('other-project'), (card) => [card], (v) => v[0]],
  ['all-project agents', (api) => api.agents(), (card) => [card], (v) => v[0]],
  ['team view', (api) => api.agent('same-run'), (card) => ({ ...card, asks: card.ask ? [card.ask] : [] }), (v) => v],
  ['all terminals', (api) => api.allTerminals(), (card) => [{ ...terminal(false), agent: card }], (v) => v[0].agent],
  ['workspace terminals', (api) => api.terminals('other-project'), (card) => [{ ...terminal(false), agent: card }], (v) => v[0].agent],
  ['terminal view', (api) => api.terminal('same-terminal'), (card) => ({ ...terminal(false), agent: card }), (v) => v.agent],
];
for (const [name, read, payload, cardOf] of managedReads) {
  test(`a late ${name} response does not revive a viewed question across project/host moves`, async (t) => {
    const old = deferred();
    setup(t, (url, init) => init.method === 'POST' ? Promise.resolve(json({ ...question([]), unread: false })) : old.promise);
    const stale = payload(question());
    const reading = read(apiFor(A));
    await markAgentSeen(app.agents.bound(A).get('same-run'), A);
    setActiveHost(B);
    old.resolve(json(stale));
    const card = cardOf(await reading);
    assert.equal(isNeedsYou(card), false, 'a response captured before seen must retain the receipt');
    assert.equal(card.state, 'waiting', 'viewing keeps business state');
    assert.equal(card.ask.text, 'Continue?', 'viewing keeps the original question');
    if (card.asks) assert.equal(card.asks[0].unread, false, 'team question and aggregate agree');
    assert.equal(isNeedsYou(app.agents.get('same-run')), true, 'equal ids on the focused host stay unread');
    assert.equal(isNeedsYou(hostAgentSummary(new Map([['other-project', [card]]])).cards[0]), false);
  });
}

for (const state of ['done', 'error']) for (const [name, read, payload, cardOf] of managedReads) {
  test(`a late ${name} response retains a viewed ${state} identity`, async (t) => {
    const old = deferred(), card = finished({ state, attention: state === 'error' ? 4 : 2, ...(state === 'error' ? { errorAt: stateAt } : {}) });
    setup(t, (url, init) => init.method === 'POST' ? Promise.resolve(json({ ...card, unread: false })) : old.promise);
    const reading = read(apiFor(A));
    await markAgentSeen(card, A);
    setActiveHost(B);
    old.resolve(json(payload({ ...card, unread: true })));
    const got = cardOf(await reading);
    assert.equal(got.unread, false);
    assert.equal(got.state, state);
    assert.equal(got.attention, card.attention, 'the receipt only clears unread for non-waiting states');
    assert.equal(app.agents.get(card.run).unread, true, 'the focused host keeps its own equal run id');
  });
}

// Use the production cache/badge consumer with the real API and state models;
// only pane rendering, scheduling and HTTP are replaced.
function workspaceRefresh() {
  const source = fs.readFileSync(new URL('../../js/agents.js', import.meta.url), 'utf8');
  const start = source.indexOf('function hasAgentWorkspace('), end = source.indexOf('async function loadFollowDetail(', start);
  assert.ok(start >= 0 && end > start);
  const badges = [];
  const read = vm.runInNewContext(`${source.slice(start, end)}\nreadWorkspaceAgents;`, {
    app, apiFor, hostFocused, stampHost, HostScopedMap, prepareAgentMembers,
    workspaceKey, agentsEtags: new Map(),
    catalogOf: () => ({ workspaces: app.workspaces }),
    keepUnread: (list) => keepUnread(new Map(), list),
    autoLimitNotified: new HostScopedMap(), noteAutoResume() {}, allPanes: () => [], confirmAgents() {}, scheduleExpiry() {},
    bus: { emit() {} }, updateBadge: () => badges.push(attentionCounts([...app.agentsByWs.values()].flat())),
  });
  return { read, badges };
}

for (const [name, makeCard] of [
  ['waiting control', question], ['done', finished], ['done asking', () => finished({ endsAsking: 'Continue?' })],
  ['error', () => finished({ state: 'error', errorAt: stateAt, attention: 4 })],
]) test(`the workspace refresh keeps ${name} seen after the user leaves`, async (t) => {
  const old = deferred(), requested = deferred(), card = makeCard(), viewedIDs = [...card.waitingIDs];
  let server = structuredClone(card);
  setup(t, async (url, init) => {
    if (init.method === 'POST') {
      assert.deepEqual(JSON.parse(init.body).waitingIDs, viewedIDs);
      server.unread = false;
      server.waitingIDs = [];
      delete server.endsAsking;
      return json(server);
    }
    const snapshot = structuredClone(server);
    requested.resolve();
    await old.promise;
    return json([snapshot]);
  });
  app.agents.set(card.run, card);
  app.agentsByWs.set(card.ws, [structuredClone(card)]);
  app.terms.set(card.terminal, { id: card.terminal, agent: structuredClone(card) });
  const consumer = workspaceRefresh(), reading = consumer.read(card.ws, undefined, A);
  await requested.promise;
  await markAgentSeen(card, A);
  for (const copy of [card, app.agentsByWs.get(card.ws)[0], app.terms.get(card.terminal).agent]) assert.equal(copy.unread, false);
  app.wsId = 'next-project';
  app.agents.clear();
  old.resolve();
  assert.equal(await reading, true);
  const got = app.agentsByWs.bound(A).get(card.ws)[0];
  assert.equal(server.unread, false, 'the successful POST changed the server snapshot');
  assert.equal(got.unread, false, 'an older GET cannot restore the unread mark');
  assert.equal(agentRows(card.ws, [got])[0].unread, false);
  assert.equal(consumer.badges.at(-1).waiting, 0);
  assert.equal(app.agents.size, 0, 'the old workspace is cached without replacing the current workspace');
});

for (const [name, read, cardOf] of [
  ['all terminals', (api) => api.allTerminals(), (v) => v[0]],
  ['workspace terminals', (api) => api.terminals('other-project'), (v) => v[0]],
  ['terminal view', (api) => api.terminal('same-terminal'), (v) => v],
]) {
  test(`a late manual ${name} response retains the exact viewed question`, async (t) => {
    const old = deferred();
    setup(t, (url, init) => init.method === 'POST' ? Promise.resolve(json(terminal(true, []))) : old.promise);
    const info = terminal(true);
    app.terms.set(info.id, info);
    const reading = read(apiFor(A));
    await markTerminalSeen(info, A);
    const stale = terminal(true);
    old.resolve(json(name === 'terminal view' ? stale : [stale]));
    const got = cardOf(await reading);
    assert.equal(isNeedsYou(got.unmanaged), false);
    assert.equal(got.unmanaged.ask.text, 'Continue?');
    assert.equal(isNeedsYou(hostAgentSummary(new Map(), [got]).manual[0]), false);
  });
}

test('a reply acknowledges one exact question in a late response and preserves a new approval', async (t) => {
  const old = deferred();
  setup(t, () => old.promise);
  const reading = apiFor(A).agents();
  questionAnswered('same-run', { id: 'q1', status: 'sent' }, A);
  old.resolve(json([question(['q1', 'new-permission'])]));
  const [got] = await reading;
  assert.deepEqual(got.waitingIDs, ['new-permission']);
  assert.equal(got.unread, true);
  assert.equal(got.ask.unread, false);
});

test('reads begun while seen is pending retain the mark; a failed write rearms the question', async (t) => {
  const writing = deferred();
  let getCount = 0;
  setup(t, (url, init) => init.method === 'POST' ? writing.promise : Promise.resolve(json([question([`pending-${getCount++ ? 'other' : 'q'}`])])));
  const card = question(['pending-q']);
  const seen = markAgentSeen(card, A);
  const [during] = await apiFor(A).agents();
  assert.equal(during.unread, false, 'a read started during the write also uses the optimistic receipt');
  writing.resolve(json({ error: 'fixture write failed' }, 500));
  await seen;
  // A subsequent authoritative read must be allowed to remind after failure.
  globalThis.fetch.mock.mockImplementation(() => Promise.resolve(json([question(['pending-q'])])));
  const [retry] = await apiFor(A).agents();
  assert.equal(retry.unread, true);
});

for (const [kind, makeCard] of [['waiting', question], ['done', finished], ['error', () => finished({ state: 'error', errorAt: stateAt })]])
for (const scope of ['current', 'all', 'partial']) test(`${scope}-host overview retains a ${kind} receipt across its separate Agent and terminal reads`, async (t) => {
  const terms = deferred(), cardsReady = deferred();
  const card = makeCard();
  setup(t, async (url, init) => {
    if (init.method === 'POST') return json({ ...card, waitingIDs: [], unread: false });
    if (String(url).includes('/terminals')) return terms.promise;
    return json([card]);
  });
  app.agents.set(card.run, card);
  const hostApi = apiFor(A), results = new Map();
  const original = hostApi.agents;
  t.mock.method(hostApi, 'agents', async (...args) => {
    const value = await original(...args);
    cardsReady.resolve();
    return value;
  });
  const source = fs.readFileSync(new URL('../../js/overview.js', import.meta.url), 'utf8');
  const fn = scope === 'current' ? 'loadCurrentHost' : 'loadOneHost';
  const start = source.indexOf(`async function ${fn}(`);
  const end = source.indexOf(scope === 'current' ? '// One host of' : 'async function loadAllHosts(', start);
  const load = vm.runInNewContext(`${source.slice(start, end)}\n${fn};`, {
    seq: 1, error: '', visible: () => true, activeHostID: () => A, apiFor: () => hostApi, hostResultCurrent: () => true,
    HOST_SCOPE_CURRENT: 'current', HOST_SCOPE_ALL: 'all', HOST_TIMEOUT_MS: 2000,
    AbortController, setTimeout, clearTimeout, hostResults: results, hostNameOf: () => 'A',
    keepUnread: (v) => v, unmanagedAgents, capHostCards: (v) => ({ agents: v, dropped: 0 }), waitingSeenRead,
  });
  const loading = scope === 'current' ? load(1) : load({ id: A, name: 'A' }, 1, [A]);
  await cardsReady.promise;
  await markAgentSeen(app.agents.get('same-run'), A);
  terms.resolve(scope === 'partial' ? json({ error: 'fixture terminal read failed' }, 500) : json([terminal(false)]));
  await loading;
  assert.equal(results.get(A).agents[0].unread, false, 'the whole host snapshot, including the completed Agent GET, keeps the receipt');
  assert.equal(results.get(A).status, scope === 'partial' ? 'partial' : 'ok');
});

test('a state receipt preserves a new turn, state, error, question and another run', async (t) => {
  const done = finished(), error = finished({ state: 'error', errorAt: stateAt });
  const nextAt = new Date(Date.parse(stateAt) + 1000).toISOString();
  for (const [name, seen, incoming] of [
    ['new done turn', done, { ...done, stateStartedAt: nextAt }],
    ['new error turn', error, { ...error, stateStartedAt: nextAt }],
    ['new state at the same time', done, error],
    ['new error evidence at the same state time', error, { ...error, errorAt: nextAt }],
    ['new waiting question at the same time', done, { ...question(['new-q']), stateStartedAt: stateAt }],
    ['another run at the same time', done, { ...done, run: 'other-run' }],
  ]) await t.test(name, async (t) => {
    const old = deferred();
    setup(t, (url, init) => init.method === 'POST' ? Promise.resolve(json({})) : old.promise);
    // A newer copy already in the cache must also remain unread.
    app.agents.set(incoming.run, structuredClone(incoming));
    const reading = apiFor(A).agents();
    await markAgentSeen({ ...seen }, A);
    const localUnread = app.agents.get(incoming.run).unread;
    old.resolve(json([incoming]));
    const [got] = await reading;
    assert.equal(localUnread, true);
    assert.equal(got.unread, true);
    if (got.state === 'waiting') assert.equal(isNeedsYou(got), true);
  });
});

for (const state of ['done', 'error']) test(`a failed ${state} seen write retracts its optimistic in-flight receipt`, async (t) => {
  const old = deferred(), writing = deferred(), card = finished({ state, ...(state === 'error' ? { errorAt: stateAt } : {}) });
  let gets = 0;
  setup(t, (url, init) => init.method === 'POST' ? writing.promise : gets++ ? Promise.resolve(json([card])) : old.promise);
  const before = apiFor(A).agents();
  const seen = markAgentSeen({ ...card }, A);
  const during = (await apiFor(A).agents(card.ws))[0].unread;
  writing.resolve(json({ error: 'fixture write failed' }, 500));
  await seen;
  old.resolve(json([card]));
  assert.equal((await before)[0].unread, true, 'a failed write retracts the mark from older pending reads');
  assert.equal(during, false, 'reads begun during a pending write use its receipt');
  assert.equal((await apiFor(A).agents())[0].unread, true, 'the next server read can remind again');
});

test('concurrent state reads retain a successful receipt across a failed write and isolate hosts', async (t) => {
  const old = deferred(), writes = [deferred(), deferred()], card = finished({ state: 'error', errorAt: stateAt });
  let n = 0;
  setup(t, (url, init) => init.method === 'POST' ? writes[n++].promise : old.promise.then(() => json(String(url).endsWith('/same-run?images=0') ? card : [card])));
  const list = apiFor(A).agents(), detail = apiFor(A).agent(card.run), remote = apiFor(B).agents();
  const success = markAgentSeen({ ...card }, A), failure = markAgentSeen({ ...card }, A);
  writes[0].resolve(json({}));
  await success;
  writes[1].resolve(json({ error: 'fixture write failed' }, 500));
  await failure;
  old.resolve();
  const [[a], d, [b]] = await Promise.all([list, detail, remote]);
  assert.equal(a.unread, false);
  assert.equal(d.unread, false);
  assert.equal(b.unread, true);
  assert.equal((await apiFor(A).agents())[0].unread, true, 'settled reads leave future server values authoritative');
});

test('the existing receipt registry releases hosts after read and write settlement, including rejected reads', async () => {
  const source = fs.readFileSync(new URL('../../js/waiting-seen-reads.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const { waitingSeenRead: read, waitingSeenReceipt: receipt, hosts } = vm.runInNewContext(`${source}\n({waitingSeenRead, waitingSeenReceipt, hosts});`, { acknowledgeWaiting });
  for (const writeFirst of [false, true]) for (const ok of [false, true]) {
    const old = deferred(), reading = read(A, () => old.promise), settle = receipt(A, [], finished());
    assert.equal(hosts.size, 1);
    if (writeFirst) settle(ok);
    old.resolve(finished());
    await reading;
    if (!writeFirst) {
      assert.equal(hosts.size, 1, 'the still-pending write owns the entry');
      settle(ok);
    }
    assert.equal(hosts.size, 0);
  }
  const settle = receipt(A, [], finished());
  await assert.rejects(read(A, () => Promise.reject(new Error('read failed'))), /read failed/);
  assert.equal(hosts.get(A).reads.size, 0);
  settle(false);
  assert.equal(hosts.size, 0);
});

test('equal question ids on another host are isolated in simultaneous HTTP reads', async (t) => {
  const old = deferred();
  setup(t, (url, init) => init.method === 'POST' ? Promise.resolve(json({})) : old.promise.then(() => json([question()])));
  const local = apiFor(A).agents(), remote = apiFor(B).agents();
  await markAgentSeen(app.agents.get('same-run'), A);
  old.resolve();
  const [[a], [b]] = await Promise.all([local, remote]);
  assert.equal(a.unread, false);
  assert.equal(b.unread, true);
});

test('a failed concurrent receipt does not retract a successful receipt; future reads remain authoritative', async (t) => {
  const old = deferred(), writes = [deferred(), deferred()];
  let n = 0;
  setup(t, (url, init) => init.method === 'POST' ? writes[n++].promise : old.promise);
  const reading = apiFor(A).agents();
  const success = markAgentSeen(question(['overlap']), A), failure = markAgentSeen(question(['overlap']), A);
  writes[0].resolve(json({}));
  await success;
  writes[1].resolve(json({ error: 'fixture write failed' }, 500));
  await failure;
  old.resolve(json([question(['overlap'])]));
  assert.equal((await reading)[0].unread, false);
  globalThis.fetch.mock.mockImplementation(() => Promise.resolve(json([question(['overlap'])])));
  assert.equal((await apiFor(A).agents())[0].unread, true, 'no page-long blacklist survives after pending reads settle');
});

test('manual process replacement and managed upgrade retain their new question identities', async (t) => {
  const old = deferred();
  setup(t, (url, init) => init.method === 'POST' ? Promise.resolve(json({})) : old.promise);
  const reading = apiFor(A).allTerminals();
  await markTerminalSeen(terminal(true, ['old-process-question']), A);
  const replacement = terminal(true, ['new-process-question']);
  const upgraded = terminal(false, ['managed-launch-question']);
  upgraded.agent.run = 'managed-run';
  old.resolve(json([replacement, upgraded]));
  const [manual, managed] = await reading;
  assert.equal(manual.unmanaged.unread, true);
  assert.equal(managed.agent.unread, true);
  assert.deepEqual(hostAgentSummary(new Map([['other-project', [managed.agent]]]), [manual, managed]).manual, [], 'the managed terminal owns its identity and suppresses the old manual projection');
  assert.deepEqual(hostAgentSummary(new Map(), [{ ...manual, alive: false }]).manual, []);
});

for (const [name, call, payload, cardOf] of [
  ['agents', (api) => api.agents('other-project', { conditional: { etag: '' } }), () => [question(['etag-q'])], (d) => d[0]],
  ['allTerminals', (api) => api.allTerminals({ conditional: { etag: '' } }), () => [terminal(false, ['etag-q'])], (d) => d[0].agent],
  ['terminals', (api) => api.terminals('other-project', undefined, { conditional: { etag: '' } }), () => [terminal(false, ['etag-q'])], (d) => d[0].agent],
]) {
  test(`cross-2: conditional ${name} overlapping waitingSeenReceipt clears pre-seen ETag and clones data`, async (t) => {
    const old = deferred(), write = deferred();
    setup(t, (_url, init) => init.method === 'POST' ? write.promise : old.promise);
    const reading = call(apiFor(A));
    const seen = markAgentSeen(question(['etag-q']), A);
    old.resolve(new Response(JSON.stringify(payload()), {
      status: 200,
      headers: { 'Content-Type': 'application/json', ETag: '"strong-pre-seen-etag"' },
    }));
    const reply = await reading;
    assert.equal(reply.notModified, false);
    assert.equal(reply.etag, '', 'pre-seen ETag must be cleared so a failed POST /seen never validates a stale 304');
    assert.equal(isNeedsYou(cardOf(reply.data)), false, 'optimistic receipt still applies to cloned data');
    write.resolve(json({ error: 'fixture seen failure' }, 500));
    await seen;
  });
}

for (const foreground of [true, false]) test('one review receipt updates only its host and refreshes once, foreground=' + foreground, async t => {
  const { bus } = await import('../../js/util.js');
  const old = deferred();
  setup(t, () => old.promise);
  const reading = apiFor(A).agents();
  const card = question(['q1', 'review', 'q2']);
  app.agents.set(card.run, card);
  const changes = [], seen = [];
  t.after(bus.on('agent-seen', data => seen.push(data)));
  for (const name of ['agents-changed', 'agents-host']) t.after(bus.on(name, data => changes.push([name, data?.hostID])));
  if (!foreground) setActiveHost(B);
  questionAnswered(card.run, { status: 'sent', id: 'q1', submittedID: 'review' }, A);
  old.resolve(json([question(['q1', 'review', 'q2'])]));
  const [late] = await reading;
  assert.deepEqual(card.waitingIDs, ['q2']);
  assert.deepEqual(late.waitingIDs, ['q2']);
  assert.deepEqual(app.agents.bound(B).get(card.run).waitingIDs, ['q1']);
  assert.deepEqual(seen, [{ run: card.run, hostID: A, waitingIDs: ['q1', 'review'], state: 'waiting' }]);
  assert.deepEqual(changes, foreground ? [['agents-changed', undefined]] : [['agents-host', A]]);
});
