// OVF-ALL: the 「总览」 host scope, cross-host identity and aggregation
// (overview-model.js). Pure model tests: two hosts may return the same run,
// workspace and terminal ids; a host that is offline or fails keeps its own row
// without clearing the others; a response that arrives after a newer request
// generation (or after the page moved host) is dropped.
// node --test web/dev/test/overview-hosts.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  HOST_SEP, HOST_SCOPE_CURRENT, HOST_SCOPE_ALL, HOST_SCOPE_KEY, HOST_CONCURRENCY,
  sanitizeHostScope, loadOverviewHostScope, saveOverviewHostScope,
  agentKey, projectKey, splitProjectKey, mergeHostCards, capHostCards, hostResultCurrent, mapLimit,
  groupByWorkspace, filterCards, filterCounts, projectOptions, hostOptions,
} from '../../js/overview-model.js';
import { markAllSeen } from '../../js/seen-all-model.js';

const H1 = '11111111-1111-4111-8111-111111111111';
const H2 = '22222222-2222-4222-8222-222222222222';

test('host scope: 当前主机 is the default and the only persisted value is 全部主机', () => {
  assert.equal(sanitizeHostScope('all'), HOST_SCOPE_ALL);
  assert.equal(sanitizeHostScope('bogus'), HOST_SCOPE_CURRENT);
  assert.equal(sanitizeHostScope(undefined), HOST_SCOPE_CURRENT);
  const mem = new Map();
  const storage = {
    getItem: (k) => (mem.has(k) ? mem.get(k) : null),
    setItem: (k, v) => mem.set(k, String(v)),
    removeItem: (k) => mem.delete(k),
  };
  assert.equal(loadOverviewHostScope(storage), HOST_SCOPE_CURRENT, 'a new window starts on the current host');
  saveOverviewHostScope(storage, HOST_SCOPE_ALL);
  assert.equal(mem.get(HOST_SCOPE_KEY), HOST_SCOPE_ALL);
  assert.equal(loadOverviewHostScope(storage), HOST_SCOPE_ALL);
  saveOverviewHostScope(storage, HOST_SCOPE_CURRENT);
  assert.equal(mem.has(HOST_SCOPE_KEY), false, 'the default is stored as nothing');
  assert.equal(loadOverviewHostScope(undefined), HOST_SCOPE_CURRENT);
  const broken = { getItem() { throw new Error('denied'); }, setItem() { throw new Error('denied'); }, removeItem() { throw new Error('denied'); } };
  assert.equal(loadOverviewHostScope(broken), HOST_SCOPE_CURRENT);
  assert.doesNotThrow(() => saveOverviewHostScope(broken, HOST_SCOPE_ALL));
});

test('identity: the same run/workspace id on two hosts is two keys', () => {
  assert.notEqual(agentKey({ hostID: H1, run: 'dup' }), agentKey({ hostID: H2, run: 'dup' }));
  assert.equal(agentKey({ hostID: H1, run: 'dup' }), agentKey({ hostID: H1.toUpperCase(), run: 'dup' }), 'host ids compare normalized');
  assert.notEqual(projectKey(H1, 'ws'), projectKey(H2, 'ws'));
  assert.deepEqual(splitProjectKey(projectKey(H2, 'ws')), { hostID: H2, wsID: 'ws' });
  assert.deepEqual(splitProjectKey(projectKey(H1, '')), { hostID: H1, wsID: '' }, 'a card without a workspace is still host-scoped');
  assert.equal(splitProjectKey('legacy-ws'), null, 'a bare workspace id cannot name a host');
  assert.ok(projectKey(H1, 'ws').includes(HOST_SEP));
  // The project chips keep two equal workspace names apart, in first-seen order.
  const opts = projectOptions([{ hostID: H1, ws: 'ws' }, { hostID: H2, ws: 'ws' }], (hostID) => hostID);
  assert.deepEqual(opts.map((p) => [p.hostID, p.wsID, p.label]), [[H1, 'ws', H1], [H2, 'ws', H2]]);
});

test('hostOptions lists hosts first-seen once, normalized, and skips cards without one', () => {
  const list = [{ hostID: H1 }, { hostID: H2 }, { hostID: H1 }, { hostID: '' }, {}];
  assert.deepEqual(hostOptions(list, (id) => id).map((x) => x.id), [H1, H2]);
  assert.deepEqual(hostOptions([], (id) => id), []);
});

test('mergeHostCards: every host keeps its own status; a failed host contributes no cards and blocks none', () => {
  const results = [
    { hostID: H1, name: '本机', status: 'ok', agents: [{ run: 'dup', ws: 'ws' }] },
    { hostID: H2, name: '远程 B', status: 'error', error: '请求超时', agents: [{ run: 'ghost' }] },
    { hostID: '33333333-3333-4333-8333-333333333333', name: '离线 C', status: 'offline', error: '主机离线', agents: [] },
    { hostID: '44444444-4444-4444-8444-444444444444', name: '部分 D', status: 'partial', error: '终端列表读取失败', agents: [{ run: 'dup' }], truncated: 2 },
  ];
  const { agents, hosts } = mergeHostCards(results);
  assert.deepEqual(agents.map((a) => [a.hostID, a.run]), [[H1, 'dup'], ['44444444-4444-4444-8444-444444444444', 'dup']], 'same run on two hosts stays two cards');
  assert.equal(agents[0].hostName, '本机');
  assert.deepEqual(hosts.map((h) => [h.hostID, h.status, h.count, h.truncated]), [
    [H1, 'ok', 1, 0],
    [H2, 'error', 1, 0],
    ['33333333-3333-4333-8333-333333333333', 'offline', 0, 0],
    ['44444444-4444-4444-8444-444444444444', 'partial', 1, 2],
  ]);
  assert.equal(hosts[1].error, '请求超时');
  assert.deepEqual(mergeHostCards([]), { agents: [], hosts: [] });
  assert.deepEqual(mergeHostCards([null, {}, { hostID: '' }]), { agents: [], hosts: [] }, 'a result without a host is not a row');
});

test('the result size cap truncates one host and reports how many were dropped', () => {
  const list = Array.from({ length: 7 }, (_, i) => ({ run: 'r' + i }));
  assert.deepEqual(capHostCards(list, 5), { agents: list.slice(0, 5), dropped: 2 });
  assert.deepEqual(capHostCards(list), { agents: list, dropped: 0 }, 'under the default limit nothing is dropped');
  assert.deepEqual(capHostCards(null, 5), { agents: [], dropped: 0 });
  assert.deepEqual(capHostCards(list, 0), { agents: [], dropped: 7 });
});

test('hostResultCurrent: a late response is dropped by host + request generation', () => {
  const base = { gen: 7, loadGen: 7, hostID: H1, scope: HOST_SCOPE_ALL, hosts: [H1, H2] };
  assert.equal(hostResultCurrent(base), true);
  assert.equal(hostResultCurrent({ ...base, gen: 6 }), false, 'an older generation never lands');
  assert.equal(hostResultCurrent({ ...base, loadGen: 8 }), false);
  assert.equal(hostResultCurrent({ ...base, hosts: [H2] }), false, 'a host removed from the scope is dropped');
  assert.equal(hostResultCurrent({ ...base, hostID: H1.toUpperCase() }), true, 'normalized host comparison');
  // 当前主机: a response from the host the page just left is dropped even
  // when its generation still matches (the page moved after the request).
  const cur = { gen: 3, loadGen: 3, hostID: H2, scope: HOST_SCOPE_CURRENT, activeHostID: H1 };
  assert.equal(hostResultCurrent(cur), false);
  assert.equal(hostResultCurrent({ ...cur, activeHostID: H2 }), true);
  assert.equal(hostResultCurrent({ ...base, hostID: '' }), false, 'no host identity, no result');
});

test('mapLimit bounds the in-flight hosts and keeps the directory order', async () => {
  let active = 0, peak = 0;
  const items = Array.from({ length: 10 }, (_, i) => i);
  const out = await mapLimit(items, 3, async (x) => {
    active++; peak = Math.max(peak, active);
    await new Promise((r) => setTimeout(r, 5));
    active--;
    return x * 2;
  });
  assert.equal(peak, 3);
  assert.equal(peak <= 3, true);
  assert.deepEqual(out, items.map((x) => x * 2));
  assert.equal(HOST_CONCURRENCY, 4, 'the wall default is four hosts at once');
  assert.deepEqual(await mapLimit([], 4, () => { throw new Error('never called'); }), []);
});

test('groups are host + workspace: the same workspace id on two hosts is two groups', () => {
  const agents = [
    { hostID: H1, run: 'a', ws: 'ws', state: 'working' },
    { hostID: H2, run: 'b', ws: 'ws', state: 'waiting' },
  ];
  const workspaces = [{ id: 'ws', name: 'demo', hostID: H1 }, { id: 'ws', name: 'demo', hostID: H2 }];
  const groups = groupByWorkspace(agents, workspaces);
  assert.equal(groups.length, 2);
  assert.deepEqual(groups.map((g) => [g.hostID, g.wsId, g.agents.map((a) => a.run)]), [[H1, 'ws', ['a']], [H2, 'ws', ['b']]]);
  assert.notEqual(groups[0].key, groups[1].key);
});

test('filters: the host facet narrows the wall; project/state/MR still combine across hosts', () => {
  const cards = [
    { hostID: H1, run: 'a', ws: 'same', state: 'waiting', title: '本机等待' },
    { hostID: H2, run: 'a', ws: 'same', state: 'waiting', title: '远程等待' },
    { hostID: H2, run: 'b', ws: 'same', state: 'working', title: '远程运行' },
  ];
  const fields = (a) => [a.title];
  const mr = (a) => (a.run === 'b' ? { mr: { status: 'open' }, at: '2026-11-10T10:00:00Z', error: '' } : null);
  const runs = (list) => list.map((a) => a.run + '@' + a.hostID.slice(0, 4));
  assert.deepEqual(runs(filterCards(cards, { fields, filters: { hosts: [H2] } })), ['a@2222', 'b@2222']);
  assert.deepEqual(runs(filterCards(cards, { fields, filters: { projects: [projectKey(H1, 'same')] } })), ['a@1111'], 'equal workspace ids do not collide');
  assert.deepEqual(runs(filterCards(cards, { fields, filters: { hosts: [H2], states: ['working'] } })), ['b@2222']);
  assert.deepEqual(runs(filterCards(cards, { fields, mr, filters: { hosts: [H2], mrs: ['open'] } })), ['b@2222']);
  assert.deepEqual(runs(filterCards(cards, { fields, filters: { hosts: [H1], states: ['working'] } })), [], 'state and host combine');
  const counts = filterCounts(cards, { fields, filters: {} });
  assert.deepEqual(counts.hosts, { [H1]: 1, [H2]: 2 });
  assert.deepEqual(counts.states, { waiting: 2, working: 1 });
  const narrowed = filterCounts(cards, { fields, filters: { hosts: [H1] } });
  assert.deepEqual(narrowed.states, { waiting: 1 }, 'each chip counts what clicking it would show');
});

test('markAllSeen hands each card to its host\'s read, write and undo slot', async () => {
  const at = new Date().toISOString();
  const cards = [
    { hostID: H1, run: 'seen-1', state: 'done', unread: true, stateStartedAt: at },
    { hostID: H2, run: 'seen-2', state: 'done', unread: true, stateStartedAt: at },
  ];
  const seen = [], kept = [], emitted = [];
  let undo = null;
  const n = await markAllSeen(cards, {
    live: (run, a) => { assert.ok(a.hostID); return null; },
    seen: (run, a) => { seen.push([a.hostID, run]); return Promise.resolve(); },
    emit: () => emitted.push(1),
    say: (text, kind, opts) => { undo = opts?.action?.run || null; },
    kept: { set: (run, at, a) => kept.push([a.hostID, run, at]) },
  });
  assert.equal(n, 2);
  assert.deepEqual(seen, [[H1, 'seen-1'], [H2, 'seen-2']], 'each POST names its own host');
  assert.equal(emitted.length, 1, 'one toast/redraw for the whole list');
  assert.equal(typeof undo, 'function');
  undo();
  assert.deepEqual(kept, [[H1, 'seen-1', at], [H2, 'seen-2', at]], '撤销 puts each mark back in its host\'s slot');
});
