import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { HOST_UNKNOWN, HostScopedMap, workspaceKey } from '../../js/host-client.js';
import { fixture as combinationFixture } from './support/agents-combination-review-fixture.mjs';
import { prepareAgentMembers, workerCounts, memberSnapshotKey } from '../../js/agent-members-model.js';

const source = fs.readFileSync(new URL('../../js/agents.js', import.meta.url), 'utf8');
const apiSource = fs.readFileSync(new URL('../../js/api.js', import.meta.url), 'utf8');
const utilSource = fs.readFileSync(new URL('../../js/util.js', import.meta.url), 'utf8');
const tick = () => new Promise(setImmediate);
const clone = (value) => JSON.parse(JSON.stringify(value));

// Execute the production methods and the actual HTTP in-flight dedupe, with
// deferred HTTP answers so an event can land after the server took a snapshot.
function harness() {
  // Member selection reads focus and containment even when render is observed.
  const { document } = combinationFixture();
  const requests = [], publications = [], notices = [], followed = [], confirms = [], leafWrites = [], timers = new Map();
  const state = { hostID: 'a' }, listeners = new Map();
  const app = {
    wsId: 'w1', workspaces: [{ id: 'w1' }, { id: 'w2' }], ui: { follow: {} },
    agentsByWs: new HostScopedMap(() => state.hostID), agents: new HostScopedMap(() => state.hostID),
  };
  const catalogs = new Map([['a', { workspaces: app.workspaces }], ['b', { workspaces: app.workspaces }]]);
  const context = vm.createContext({
    document, app, workspaceKey, HostScopedMap, HOST_UNKNOWN, AbortController, prepareAgentMembers, activeHostID: () => state.hostID,
    hostFocused: (hostID) => state.hostID === hostID, catalogOf: (hostID) => catalogs.get(hostID),
    stampHost: (rows, hostID) => rows.map((row) => ({ ...row, hostID })), keepUnread: (rows) => rows,
    noteAutoResume() {}, confirmAgents: (wsId) => confirms.push(wsId), autoLimitNotified: { bound: () => new Map() },
    updateBadge() {}, scheduleExpiry() {}, startClock() {}, feed: null, feedHost: null,
    followSeen: new HostScopedMap(), followSynced: new HostScopedMap(), followLoading: new HostScopedMap(), modelDrafts: new HostScopedMap(),
    inspector: { onAgents: (runs) => notices.push(runs === undefined ? null : [...runs]) },
    loadFollowDetail: (run) => followed.push(run),
    bus: { on: (name, fn) => listeners.set(name, fn), emit: (event, payload) => publications.push({ event, payload, rows: clone([...app.agentsByWs.bound(payload?.hostID || state.hostID).entries()]) }) },
    setTimeout(fn) { const id = timers.size + 1; timers.set(id, fn); return id; }, clearTimeout: (id) => timers.delete(id),
  });
  vm.runInContext(apiSource.slice(apiSource.indexOf('const inflightReads'), apiSource.indexOf('// One GET attempt')) + '\nthis.dedupeRead=dedupeRead;', context);
  function request(hostID, type, run, id, fallback, signal) {
    const send = () => {
      if (fallback !== undefined) { requests.push({ hostID, type, run, id }); return Promise.resolve(fallback); }
      return new Promise((resolve, reject) => requests.push({ hostID, type, run, id, resolve, reject, ...(signal && { signal }) }));
    };
    // api.request does not share a GET with a caller-supplied AbortSignal.
    return signal ? send() : context.dedupeRead(JSON.stringify([hostID, type, run, id]), send);
  }
  const detail = { id: 'lead', members: Array.from({ length: 20 }, (_, i) => ({ id: `m${i}` })) };
  const service = { detail, detailError: null, holdDetail: false, holdArtifacts: false };
  // agent304: host+ws keys whose next validator-bearing read answers 304,
  // mirroring loomd's ETag contract. agentForce304 answers 304 even when the
  // request carried no validator, to exercise the no-local-cache guard.
  // agentValidators records the If-None-Match value production sent on each read.
  const agent304 = new Set();
  const agentForce304 = new Set();
  const agentValidators = [];
  const apiFor = (hostID) => ({
    agents: (wsID, opts) => {
      const key = `${hostID}:${wsID}`;
      const sent = opts?.conditional?.etag || '';
      agentValidators.push(sent);
      return request(hostID, 'agents', wsID, undefined, undefined, opts?.signal).then((data) => {
        if ((agent304.has(key) && sent) || agentForce304.has(key)) return { notModified: true, etag: sent || `etag-${key}-forced`, data: null };
        return { notModified: false, etag: `etag-${key}-${agentValidators.length}`, data };
      });
    },
    agent: async (run, options) => {
      const ws = app.wsId;
      const data = service.detailError ? await Promise.reject(service.detailError) : await request(hostID, 'detail', run, undefined, service.holdDetail ? undefined : service.detail);
      const detail = { ...data, run, ws };
      return options?.conditional ? { notModified: false, etag: '', data: detail } : detail;
    },
    artifacts: (wsID, run) => request(hostID, 'artifacts', run, wsID, service.holdArtifacts ? undefined : []),
    member: async (run, id, options) => {
      const data = await request(hostID, 'member', run, id);
      return options?.conditional ? { notModified: false, etag: '', data } : data;
    },
  });
  context.apiFor = apiFor;
  context.api = { member: (...args) => apiFor(state.hostID).member(...args) };
  vm.runInContext(utilSource.slice(utilSource.indexOf('export const soon ='), utilSource.indexOf('\n', utilSource.indexOf('export const soon ='))).replace('export ', ''), context);
  vm.runInContext(source.slice(source.indexOf('const pendingRuns'), source.indexOf('async function loadFollowDetail')).replace(/^export /gm, '') + '\nthis.refresh=refreshWs;this.queue=queueAgentEvent;this.invalidate=invalidateAgentListing;this.clearHost=clearHostAgentListings;', context);
  Object.assign(context, { follow() {}, relatedRuns: () => new Set(), isLeader: () => false, cliLabel: String,
    savePaneLeaf: (key, fields) => leafWrites.push([key, { ...fields }]) });
  vm.runInContext(source.slice(source.indexOf('function clearAskReply'), source.indexOf('function askReply(p')), context);
  vm.runInContext(source.slice(source.indexOf('function leadRecord'), source.indexOf("setAgentRename((p, title)")) + '\nthis.Pane=SessionInfo;', context);
  function pane() {
    const draws = [];
    const p = Object.assign(Object.create(context.Pane.prototype), {
      run: 'r', key: 'agent-session:r@team', seq: 0, memberSeq: 0, selected: null, detail: null, member: null,
      // This focused-method fixture bypasses the constructor; keep its
      // per-pane reading state just as the production constructor creates it.
      memberReadings: new Map(), readingLeaf: {}, newOut: document.createElement('button'), offReadingSave() {},
      detailConditional: null, detailPatchSeq: 0,
      disposed: false, loading: false, needsRefresh: false, agent: { run: 'r' },
      body: document.createElement('div'),
      updateHeader() {},
      render() { draws.push({ state: this.selected === null ? 'team' : this.member?.data ? 'content' : this.member?.error ? 'error' : 'spinner', data: this.member?.data, error: this.member?.error }); },
    });
    document.body.append(p.body);
    return { p, draws };
  }
  return { app, state, catalogs, context, listeners, requests, publications, notices, followed, confirms, leafWrites, timers, service, pane, refresh: context.refresh, queue: context.queue, invalidate: context.invalidate, clearHost: context.clearHost, agent304, agentForce304, agentValidators };
}

async function selectedPane(h, id = 'm1') {
  const out = h.pane();
  await out.p.load();
  out.p.openMember(id);
  h.requests.at(-1).resolve({ id, text: 'old' });
  await tick();
  out.draws.length = h.requests.length = 0;
  return out;
}

test('summary publication reuses identical members and publishes a changed latest execution', async () => {
  const h = harness();
  const body = [{ run: 'r', ws: 'w1', state: 'working', members: [
    { id: 'task:old', task: { id: 'old', taskID: 'old', latest: 'next', state: 'running' } },
    { id: 'task:next', task: { id: 'next', taskID: 'old', latest: 'next', state: 'running' } },
  ] }];
  const first = h.refresh('w1'); h.requests.at(-1).resolve(clone(body)); await first;
  const a = h.app.agents.get('r'), identity = memberSnapshotKey(a.members), counts = workerCounts(a);
  const same = h.refresh('w1'); h.requests.at(-1).resolve(clone(body)); await same;
  const b = h.app.agents.get('r');
  assert.equal(b.members, a.members);
  assert.equal(workerCounts(b), counts);
  body[0].members[1].task.state = 'done';
  const changed = h.refresh('w1'); h.requests.at(-1).resolve(clone(body)); await changed;
  const c = h.app.agents.get('r');
  assert.notEqual(memberSnapshotKey(c.members), identity);
  assert.equal(workerCounts(c).running, 0);
  assert.equal(c.members.length, 2);
  const background = h.refresh('w1', undefined, 'b');
  h.requests.at(-1).resolve(clone(body)); await background;
  assert.notEqual(h.app.agentsByWs.bound('b').get('w1')[0].members, c.members);
  assert.equal(h.app.agents.get('r'), c);
});

for (const final of ['waiting', 'done']) test(`last ${final} event during the working GET forces a fresh snapshot`, async (t) => {
  const h = harness();
  const old = h.refresh('w1', new Set(['r']));
  h.queue('a', 'w1', { run: 'r' });
  for (const fn of h.timers.values()) fn();
  h.timers.clear();
  assert.equal(h.requests.length, 1);
  h.requests[0].resolve([{ run: 'r', state: 'working' }]);
  await tick();
  assert.equal(h.requests.length, 2, 'the final event needs a GET started after the old response');
  h.requests[1].resolve([{ run: 'r', state: final }]);
  assert.equal(await old, true);
  assert.equal(h.app.agentsByWs.get('w1')[0].state, final);
  assert.equal(h.publications.length, 2, 'one publication per distinct HTTP answer');
  assert.deepEqual(h.notices, [['r'], ['r']]);
  t.diagnostic(JSON.stringify({ httpGets: h.requests.length, publishes: h.publications.length, rereads: h.requests.length - 1, final }));
});

test('bursts merge runs into one reread per flight, then stop without polling', async () => {
  const h = harness();
  const reads = [h.refresh('w1', new Set(['r']))];
  for (let i = 0; i < 100; i++) reads.push(h.refresh('w1', new Set([`m${i}`])));
  assert.equal(h.requests.length, 1);
  h.requests[0].resolve([{ run: 'r', state: 'working' }]);
  await tick();
  assert.equal(h.requests.length, 2);
  for (let i = 0; i < 100; i++) reads.push(h.refresh('w1', new Set([`last${i}`])));
  h.requests[1].resolve([{ run: 'r', state: 'waiting' }]);
  await tick();
  assert.equal(h.requests.length, 3);
  h.requests[2].resolve([{ run: 'r', state: 'done' }]);
  await Promise.all(reads);
  await tick();
  assert.equal(h.requests.length, 3);
  assert.equal(h.publications.length, 3);
  assert.deepEqual(h.notices.map((runs) => runs.length), [1, 100, 100]);
  assert.equal(h.timers.size, 0);
});

test('a full refresh wins over partial runs; empty run sets remain empty', async () => {
  const h = harness();
  h.app.ui.follow.r = true;
  const first = h.refresh('w1', new Set(['r']));
  h.refresh('w1', new Set(['m1']));
  h.refresh('w1');
  h.refresh('w1', new Set(['m2']));
  h.requests[0].resolve([{ run: 'r' }]);
  await tick();
  h.requests[1].resolve([{ run: 'r' }]);
  await first;
  assert.deepEqual(h.notices, [['r'], null]);
  h.notices.length = h.followed.length = 0;
  const empty = h.refresh('w1', new Set());
  h.refresh('w1', new Set());
  h.requests[2].resolve([{ run: 'r' }]);
  await tick();
  h.requests[3].resolve([{ run: 'r' }]);
  await empty;
  assert.deepEqual(h.notices, [[], []]);
  assert.deepEqual(h.followed, []);
});

test('concurrent hosts and workspaces only update their own caches and current panes', async () => {
  const h = harness();
  const a1 = h.refresh('w1', new Set(['r']), 'a');
  const a2 = h.refresh('w2', new Set(['r']), 'a');
  const b1 = h.refresh('w1', new Set(['r']), 'b');
  assert.equal(h.requests.length, 3);
  h.state.hostID = 'b';
  h.requests[2].resolve([{ run: 'r', state: 'waiting' }]);
  await b1;
  h.requests[1].resolve([{ run: 'r', state: 'done' }]);
  h.requests[0].resolve([{ run: 'r', state: 'working' }]);
  await Promise.all([a1, a2]);
  assert.equal(h.app.agentsByWs.bound('a').get('w1')[0].state, 'working');
  assert.equal(h.app.agentsByWs.bound('a').get('w2')[0].state, 'done');
  assert.equal(h.app.agentsByWs.bound('b').get('w1')[0].state, 'waiting');
  assert.equal(h.app.agents.get('r').state, 'waiting');
  assert.deepEqual(h.notices, [['r']]);
  assert.deepEqual(h.publications.map((p) => p.event), ['agents', 'agents-host', 'agents-host']);
});

test('leaving a workspace keeps its cache scoped; a removed workspace drops pending rereads', async () => {
  const h = harness();
  const first = h.refresh('w1', new Set(['r']));
  h.app.wsId = 'w2';
  h.requests[0].resolve([{ run: 'r', state: 'waiting' }]);
  await first;
  assert.equal(h.app.agentsByWs.get('w1')[0].state, 'waiting');
  assert.deepEqual(h.notices, []);
  const removed = h.refresh('w1', new Set(['r']));
  h.refresh('w1', new Set(['r']));
  h.app.workspaces = [{ id: 'w2' }];
  h.app.agentsByWs.delete('w1');
  h.requests[1].resolve([{ run: 'r', state: 'working' }]);
  assert.equal(await removed, false);
  assert.equal(h.requests.length, 2, 'removed workspaces cannot keep a pending read alive');
  assert.equal(h.app.agentsByWs.has('w1'), false);
});

for (const name of ['Error', 'AbortError']) test(`${name} settles and releases refresh ownership without self-retry`, async () => {
  const h = harness();
  const first = h.refresh('w1', new Set(['r']));
  h.requests[0].reject(Object.assign(new Error('read failed'), { name }));
  assert.equal(await first, false);
  await tick();
  assert.equal(h.requests.length, 1);
  assert.equal(h.publications.length, 0);
  const next = h.refresh('w1', new Set(['r']));
  h.requests[1].resolve([{ run: 'r', state: 'done' }]);
  assert.equal(await next, true);
});

test('an event pending at a failed read still gets exactly one new attempt', async () => {
  const h = harness();
  const first = h.refresh('w1', new Set(['r']));
  h.refresh('w1', new Set(['r']));
  h.requests[0].reject(new Error('offline'));
  await tick();
  assert.equal(h.requests.length, 2);
  h.requests[1].reject(new Error('still offline'));
  assert.equal(await first, false);
  await tick();
  assert.equal(h.requests.length, 2);
});

test('20-member refresh retains selected content until the new answer and draws once', async (t) => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const old = p.member.data;
  await p.load();
  assert.equal(p.member.data, old, 'the member remains readable while HTTP is pending');
  assert.deepEqual(draws, [], 'unchanged content needs no intermediate body rebuild');
  assert.deepEqual(h.requests.map((r) => r.type), ['detail', 'artifacts', 'member']);
  h.requests.at(-1).resolve({ id: 'm1', text: 'new' });
  await tick();
  assert.deepEqual(draws.map((d) => d.state), ['content']);
  assert.equal(p.member.data.text, 'new');
  t.diagnostic(JSON.stringify({ members: 20, httpGets: h.requests.length, bodyRenders: draws.length, states: draws.map((d) => d.state) }));
});

test('switching members renders one loading state and ignores the old member response', async () => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const old = p.loadMember('m1');
  p.openMember('m2');
  assert.equal(p.member.data, null);
  assert.deepEqual(draws.map((d) => d.state), ['spinner']);
  h.requests[0].resolve({ id: 'm1', text: 'stale' });
  await old;
  assert.equal(p.member.id, 'm2');
  assert.equal(p.member.data, null);
  h.requests[1].resolve({ id: 'm2', text: 'selected' });
  await tick();
  assert.deepEqual(draws.map((d) => d.state), ['spinner', 'content']);
  assert.equal(p.member.data.text, 'selected');
});

test('back and dispose discard outstanding member responses', async () => {
  for (const action of ['back', 'dispose']) {
    const h = harness();
    const { p, draws } = await selectedPane(h);
    const request = p.loadMember('m1');
    p[action]();
    const before = draws.length;
    h.requests[0].resolve({ id: 'm1', text: 'stale' });
    await request;
    assert.equal(draws.length, before);
    if (action === 'back') assert.equal(p.member, null);
  }
});

for (const target of ['host', 'workspace', 'run']) test(`a member response alone cannot cross a changed ${target}`, async () => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const old = p.member.data;
  const read = p.loadMember('m1');
  if (target === 'host') h.state.hostID = 'b';
  if (target === 'workspace') h.app.wsId = 'w2';
  if (target === 'run') p.run = 'new-run';
  h.requests[0].resolve({ id: 'm1', text: 'stale' });
  await read;
  assert.equal(p.member.data, old);
  assert.deepEqual(draws, []);
});

for (const target of ['host', 'workspace', 'run']) test(`member and detail responses cannot cross a changed ${target}`, async () => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const old = p.member.data;
  const member = p.loadMember('m1');
  h.service.holdDetail = true;
  const detail = p.load();
  if (target === 'host') h.state.hostID = 'b';
  if (target === 'workspace') h.app.wsId = 'w2';
  if (target === 'run') p.run = 'new-run';
  h.requests[0].resolve({ id: 'm1', text: 'stale member' });
  h.requests[1].resolve({ id: 'stale-lead', members: [] });
  await Promise.all([member, detail]);
  assert.notEqual(p.detail?.id, 'stale-lead');
  assert.equal(h.requests.length, 2, 'a stale detail cannot start its artifacts request');
  assert.equal(p.loading, false);
  assert.equal(p.member?.data, old);
  assert.deepEqual(draws, []);
  h.service.holdDetail = false;
  await p.load();
  assert.equal(p.member.data, null, 'the new scope cannot retain the old member data');
  assert.equal(h.requests.at(-1).hostID, h.state.hostID);
  h.requests.at(-1).resolve({ id: 'm1', text: 'new scope' });
  await tick();
  assert.equal(p.member.data.text, 'new scope');
});

test('leaving while artifacts are pending preserves the already committed detail', async () => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const old = p.detail, oldMember = p.member.data;
  h.service.detail = { id: 'new-lead', members: [] };
  h.service.holdArtifacts = true;
  const read = p.load();
  await tick();
  assert.deepEqual(h.requests.map((r) => r.type), ['detail', 'artifacts', 'member'], 'artifacts do not block the selected member read');
  const committed = p.detail, beforeLeave = draws.length;
  assert.notEqual(committed, old);
  assert.equal(committed.id, 'new-lead');
  h.state.hostID = 'b';
  h.requests.find((r) => r.type === 'artifacts').resolve([]);
  h.requests.find((r) => r.type === 'member').resolve({ id: 'm1', text: 'departed member' });
  await read;
  await tick();
  assert.equal(p.detail, committed);
  assert.equal(p.loading, false);
  assert.equal(draws.length, beforeLeave, 'late artifacts cannot render in the departed scope');
  assert.equal(p.member.data, oldMember, 'late member data cannot cross the departed scope');
  assert.equal(h.requests.length, 3, 'no additional request is launched for a departed pane');
});

test('events pending in the parent read coalesce without clearing selected content', async () => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const old = p.member.data;
  h.service.holdDetail = true;
  const read = p.load();
  for (let i = 0; i < 20; i++) p.onAgents(new Set(['r']));
  h.requests[0].resolve(h.service.detail);
  await read;
  assert.deepEqual(h.requests.map((r) => r.type), ['detail', 'detail']);
  assert.equal(p.member.data, old);
  assert.deepEqual(draws, []);
  h.requests[1].resolve(h.service.detail);
  await tick();
  assert.deepEqual(h.requests.map((r) => r.type), ['detail', 'detail', 'artifacts', 'member']);
  h.requests.at(-1).resolve({ id: 'm1', text: 'final' });
  await tick();
  assert.deepEqual(draws.map((d) => d.state), ['content']);
  assert.equal(p.member.data.text, 'final');
  assert.equal(p.needsRefresh, false);
});

test('20 hidden panes only update their headers and defer relevant detail work', () => {
  const h = harness();
  let headers = 0;
  for (let i = 0; i < 20; i++) {
    const { p } = h.pane();
    p.run = `r${i}`;
    p.detail = {};
    p.body.remove();
    p.updateHeader = () => headers++;
    p.onAgents(new Set(['r0']));
    assert.equal(p.needsRefresh, i === 0);
  }
  assert.equal(headers, 20);
  assert.equal(h.requests.length, 0);
});

test('a new parent generation rejects old member replies and keeps existing data while rereading', async () => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const old = p.member.data;
  const stale = p.loadMember('m1');
  h.service.holdDetail = true;
  const load = p.load();
  assert.equal(p.member.data, old);
  h.requests[0].resolve({ id: 'm1', text: 'stale' });
  await stale;
  assert.equal(p.member.data, old);
  h.requests[1].resolve(h.service.detail);
  await load;
  h.requests.at(-1).resolve({ id: 'm1', text: 'current' });
  await tick();
  assert.deepEqual(draws.map((d) => d.state), ['content']);
  assert.equal(p.member.data.text, 'current');
});

test('member 404 invalidates old content, including the lead; transient errors stay explicit', async () => {
  for (const id of ['m1', 'lead']) {
    const h = harness();
    const { p, draws } = await selectedPane(h, id);
    const read = p.loadMember(id);
    h.requests[0].reject(Object.assign(new Error('gone'), { status: 404 }));
    await read;
    assert.equal(p.selected, null);
    assert.equal(p.member, null);
    assert.deepEqual(h.leafWrites, [], 'selection stays local to the dialog');
    assert.deepEqual(draws.map((d) => d.state), ['team']);
  }
  const h = harness();
  const { p } = await selectedPane(h);
  const read = p.loadMember('m1');
  h.requests[0].reject(new Error('offline'));
  await read;
  assert.equal(p.member.data.text, 'old');
  assert.equal(p.member.error, 'offline');
  assert.equal(p.member.loading, false);
});

test('a missing parent invalidates selected data and late member reads', async () => {
  const h = harness();
  const { p, draws } = await selectedPane(h);
  const member = p.loadMember('m1');
  h.service.detailError = Object.assign(new Error('gone'), { status: 404 });
  await p.load();
  assert.equal(p.detail, null);
  assert.equal(p.member.data, null);
  assert.match(p.member.error, /已经不存在/);
  h.requests[0].resolve({ id: 'm1', text: 'stale' });
  await member;
  assert.equal(p.member.data, null);
  assert.deepEqual(draws.map((d) => d.state), ['error']);
});

test('a 304 skips the list broadcast but still drives detail consumers and boot confirmation', async () => {
  const h = harness();
  const first = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  await first;
  assert.equal(h.agentValidators[0], '', 'the first read has no validator');
  const cached = h.app.agentsByWs.get('w1');
  const publishes = h.publications.length;
  const notices = h.notices.length;
  const confirms = h.confirms.length;
  h.agent304.add('a:w1');
  const second = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  assert.equal(await second, true);
  assert.equal(h.agentValidators[1], 'etag-a:w1-1', 'the reread sends the returned validator');
  assert.equal(h.publications.length, publishes, 'a 304 skips the list broadcast');
  assert.equal(h.app.agentsByWs.get('w1'), cached, 'the cached cards are reused by identity');
  // P1: a summary 304 cannot mean the detail is unchanged (members=summary has
  // no revision/process/result), so open panes and follow details still update.
  assert.deepEqual(h.notices[notices], ['r'], 'a 304 still notifies the open session pane with the changed runs');
  // P2-③: a returning worker whose listing answers 304 must still confirm the
  // snapshot so boot-snapshot can write it.
  assert.deepEqual(h.confirms.slice(confirms), ['w1'], 'a 304 confirms the cached workspace for boot-snapshot');
});

test('a 200 after a 304 publishes the changed listing and advances the validator', async () => {
  const h = harness();
  const first = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  await first;
  h.agent304.add('a:w1');
  const idle = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  await idle;
  assert.equal(h.app.agentsByWs.get('w1')[0].state, 'working');
  h.agent304.delete('a:w1');
  const changed = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'done' }]);
  await changed;
  assert.equal(h.app.agentsByWs.get('w1')[0].state, 'done');
  h.agent304.add('a:w1');
  const again = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'done' }]);
  await again;
  assert.equal(h.agentValidators[3], 'etag-a:w1-3', 'each 200 answer becomes the next validator');
});

test('listing validators stay scoped per host and workspace', async () => {
  const h = harness();
  const w1 = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r' }]);
  await w1;
  const w2 = h.refresh('w2', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r' }]);
  await w2;
  assert.deepEqual(h.agentValidators, ['', ''], 'each workspace starts without a validator');
  h.agent304.add('a:w1');
  const reread = h.refresh('w2', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r' }]);
  await reread;
  assert.equal(h.agentValidators[2], 'etag-a:w2-2', 'w2 keeps its own validator and still answers 200');
  assert.equal(h.publications.at(-1).event, 'agents');
});

test('no validator is sent and an unsolicited 304 is rejected while the listing has no local cache', async () => {
  const h = harness();
  h.app.agentsByWs.delete('w1'); // simulate a workspace whose cache was pruned
  h.agentForce304.add('a:w1'); // a 304 even though production sent no If-None-Match
  const guarded = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  assert.equal(await guarded, false, 'a 304 with nothing local to preserve fails the read');
  assert.equal(h.agentValidators.at(-1), '', 'no If-None-Match is sent without a local representation');
  assert.equal(h.app.agentsByWs.has('w1'), false, 'the failed guard leaves no half-published cache');
  // The next ordinary 200 (after the keep-awake/feed retries) starts clean and publishes.
  h.agentForce304.delete('a:w1');
  const recovered = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  assert.equal(await recovered, true);
  assert.equal(h.app.agentsByWs.get('w1')[0].state, 'working');
});

test('workspace and host validator invalidation tracks the cache lifetime', async () => {
  const h = harness();
  const seed = (wsID) => {
    const r = h.refresh(wsID, new Set(['r']));
    h.requests.at(-1).resolve([{ run: 'r' }]);
    return r;
  };
  await seed('w1'); // first read: no local cache, no validator
  await seed('w2'); // first read: no local cache, no validator
  assert.deepEqual(h.agentValidators, ['', ''], 'each workspace starts without a validator');
  const w2Etag = 'etag-a:w2-2'; // the 200 validator w2 cached on its first read
  // A keep-awake style prune of one workspace drops only that validator.
  h.app.agentsByWs.delete('w1');
  h.invalidate('a', 'w1');
  const reread1 = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r' }]);
  await reread1;
  assert.equal(h.agentValidators.at(-1), '', 'the pruned workspace re-reads without a validator');
  const reread2 = h.refresh('w2', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r' }]);
  await reread2;
  assert.equal(h.agentValidators.at(-1), w2Etag, 'the surviving workspace keeps its validator');
  // Leaving a host clears every validator it owns, even before its feed tears down.
  h.clearHost('a');
  const afterHost = h.refresh('w2', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r' }]);
  await afterHost;
  assert.equal(h.agentValidators.at(-1), '', 'host retirement clears the host-scoped validators');
});

test('a followed agent re-reads its detail on a 304 even though the summary is unchanged', async () => {
  const h = harness();
  h.app.ui.follow.r = true;
  const first = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  await first;
  assert.deepEqual(h.followed, ['r'], 'the first read loads the followed detail once');
  h.agent304.add('a:w1');
  const idle = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  await idle;
  assert.deepEqual(h.followed, ['r', 'r'], 'a 304 still refreshes the followed detail, which carries its own revision');
  assert.equal(h.publications.length, 1, 'no list broadcast is added by the 304');
});

test('200 broadcasts workspace scope and 304 passes summaryChanged: false to session panes', async () => {
  const h = harness();
  const calls = [];
  h.context.inspector = { onAgents: (runs, opts) => calls.push({ runs: runs ? [...runs] : null, opts }) };
  const first = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  await first;
  assert.deepEqual({ ...h.publications.at(-1).payload }, { wsID: 'w1', hostID: 'a' });
  assert.deepEqual(calls.at(-1), { runs: ['r'], opts: undefined });

  h.agent304.add('a:w1');
  const second = h.refresh('w1', new Set(['r']));
  h.requests.at(-1).resolve([{ run: 'r', state: 'working' }]);
  await second;
  assert.deepEqual({ runs: calls.at(-1).runs, opts: { ...calls.at(-1).opts } }, { runs: ['r'], opts: { summaryChanged: false } });
});

test('SessionInfo.onAgents skips DOM rebuilds on 304 while preserving detail reloads and stale-agent recovery', () => {
  const h = harness();
  h.context.isLeader = () => true;
  const card = { run: 'r', state: 'working', leader: true };
  h.app.agents.set('r', card);
  const { p } = h.pane();
  p.agent = card;
  let headers = 0, summaries = 0, ledgers = 0, reloads = 0;
  p.updateHeader = () => { headers++; };
  p.renderSummary = () => { summaries++; };
  p.ledgerView = { update: () => { ledgers++; } };
  p.scheduleReload = () => { reloads++; };

  // Irrelevant 304 with unchanged agent: early return, zero work.
  p.onAgents(new Set(['other']), { summaryChanged: false });
  assert.deepEqual({ headers, summaries, ledgers, reloads }, { headers: 0, summaries: 0, ledgers: 0, reloads: 0 });

  // Relevant 304 with unchanged agent: skips header/ledger/summary, still marks memberNeedsRefresh and schedules reload.
  p.member = { id: 'm1', loading: true };
  p.onAgents(new Set(['r']), { summaryChanged: false });
  assert.deepEqual({ headers, summaries, ledgers, reloads }, { headers: 0, summaries: 0, ledgers: 0, reloads: 1 });
  assert.equal(p.memberNeedsRefresh, true);

  // Hidden relevant 304 marks needsRefresh without rebuilding.
  p.body.remove();
  p.needsRefresh = false;
  p.onAgents(new Set(['r']), { summaryChanged: false });
  assert.equal(p.needsRefresh, true);
  assert.deepEqual({ headers, summaries, ledgers, reloads }, { headers: 0, summaries: 0, ledgers: 0, reloads: 1 });

  // Stale this.agent on 304 (e.g. after reconnect): detected as changed and updates header/ledger/summary + schedules reload.
  h.context.document.body.append(p.body);
  const newerCard = { run: 'r', state: 'waiting', leader: true };
  h.app.agents.set('r', newerCard);
  p.onAgents(new Set(['r']), { summaryChanged: false });
  assert.equal(p.agent, newerCard);
  assert.deepEqual({ headers, summaries, ledgers, reloads }, { headers: 1, summaries: 1, ledgers: 1, reloads: 2 });
});

test('scheduleExpiry pauses while hidden and emits agents on visibility restore', () => {
  const docListeners = new Map();
  const timers = new Map();
  const emitted = [];
  let nextId = 0;
  const doc = {
    hidden: false,
    addEventListener: (type, fn) => { docListeners.set(type, fn); },
  };
  const ctx = vm.createContext({
    document: doc,
    app: { agentsByWs: new Map([['w1', [{ run: 'r' }]]]), wsId: 'w1' },
    bus: { on() {}, emit: (ev, d) => emitted.push([ev, d]) },
    nextExpiry: (_cards, now) => now + 5000,
    nextFreshExpiry: () => null,
    nextCacheChange: () => null,
    nextColdSend: () => null,
    nextPatrolChange: () => null,
    expireResultVisits() {},
    startClock() {},
    publishVisible() {},
    setTimeout: (fn, ms) => { const id = ++nextId; timers.set(id, { fn, ms }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
  });
  const visSrc = source.slice(source.indexOf("document.addEventListener('visibilitychange'"), source.indexOf("for (const event of ['agents'"));
  const expSrc = source.slice(source.indexOf('let expiryTimer ='), source.indexOf('const followSeen ='));
  const schedSrc = source.slice(source.indexOf('function scheduleExpiry()'), source.indexOf('export const rescheduleAttention'));
  ctx.inspector = null;
  vm.runInContext(`${expSrc}\n${schedSrc}\n${visSrc}\nthis.scheduleExpiry = scheduleExpiry;`, ctx);

  ctx.scheduleExpiry();
  assert.equal(timers.size, 1, 'schedules timer while visible');
  doc.hidden = true;
  docListeners.get('visibilitychange')();
  assert.equal(timers.size, 0, 'clears timer when page becomes hidden');
  ctx.scheduleExpiry();
  assert.equal(timers.size, 0, 'does not schedule new timer while hidden');
  assert.equal(emitted.length, 0);

  doc.hidden = false;
  docListeners.get('visibilitychange')();
  assert.equal(timers.size, 1, 'reschedules expiry when page becomes visible');
  assert.deepEqual(emitted, [['agents', undefined]], 're-emits agents on visibility restore after paused expiry');
});

test('readWorkspaceAgents prunes only removed runs from autoLimitNotified', async () => {
  const h = harness();
  const notified = new Set(['keep', 'gone']);
  h.context.autoLimitNotified = { bound: () => notified };
  const first = h.refresh('w1');
  h.requests.at(-1).resolve([{ run: 'keep', state: 'working' }, { run: 'gone', state: 'working' }]);
  await first;
  assert.deepEqual([...notified].sort(), ['gone', 'keep']);
  const second = h.refresh('w1');
  h.requests.at(-1).resolve([{ run: 'keep', state: 'done' }]);
  await second;
  assert.deepEqual([...notified], ['keep']);
});

test('durationNode ticks with null siblings without re-sorting', async () => {
  const { memberDuration } = await import('../../js/agent-insight-model.js');
  const calls = [];
  const durationStart = source.indexOf('// FT70-01:');
  const durationEnd = source.indexOf('// foldText:', durationStart);
  const liveStart = source.indexOf('function liveStatus(');
  const liveEnd = source.indexOf('\n}\n', liveStart) + 3;
  const ctx = vm.createContext({
    h: (_sel, _attrs, text) => ({ dataset: {}, textContent: text }),
    memberDuration: (m, siblings, now) => { calls.push(siblings); return memberDuration(m, siblings, now); },
  });
  const durationNode = vm.runInContext(
    source.slice(durationStart, durationEnd) + '\n' + source.slice(liveStart, liveEnd) + '\ndurationNode',
    ctx,
  );
  const started = new Date(Date.now() - 10 * 60e3).toISOString();
  const sibling = { status: 'complete', started: '2026-01-01T00:00:00Z', ended: '2026-01-01T00:01:00Z' };
  const node = durationNode({ status: 'active', started }, [sibling]);
  assert.equal(calls.length, 1);
  assert.deepEqual(calls[0], [sibling]);
  node._tick(Date.now() + 60e3);
  assert.equal(calls.length, 2);
  assert.equal(calls[1], null, '1s tick callback passes null siblings');
});


for (const batch of [false, true]) test('re-pairing a host owns a fresh ' + (batch ? 'summary' : 'workspace') + ' read', async () => {
  const h = harness();
  const read = host => batch ? h.context.refreshAllWorkspaces(['w1'], host) : h.refresh('w1', undefined, host);
  const first = read('b'), local = read('a');
  h.context.closeHost('b');
  h.listeners.get('hosts')([{ id: 'a' }, { id: 'b' }]);
  const latest = read('b');
  assert.equal(h.requests.length, 3, 'a new pairing must not join the old HTTP snapshot');
  const [old, other, fresh] = h.requests;
  assert.equal(old.signal.aborted, true);
  assert.equal(other.signal.aborted, false);
  // A transport may resolve despite aborting. A late old read also must
  // not release the new pairing's in-flight lock.
  old.resolve([{ run: 'removed', ws: 'w1', state: 'waiting' }]);
  await first;
  assert.equal(h.app.agentsByWs.bound('b').size, 0);
  const repeat = read('b');
  assert.equal(h.requests.length, 3);
  other.resolve([{ run: 'local', ws: 'w1' }]);
  await local;
  fresh.resolve([{ run: 'current', ws: 'w1' }]);
  await tick();
  if (!batch) {
    assert.equal(h.requests.length, 4, 'one fresh read for the queued workspace event');
    h.requests[3].resolve([{ run: 'current', ws: 'w1' }]);
  } else assert.equal(h.requests.length, 3, 'catalog readers share one in-flight summary');
  await Promise.all([latest, repeat]);
  assert.equal(h.app.agentsByWs.bound('b').get('w1')[0].run, 'current');
  assert.equal(h.app.agents.get('local').hostID, 'a');
  assert.equal(h.publications.some(p => JSON.stringify(p.rows).includes('removed')), false);
});

test('a removed host cannot invalidate the new summary validator when its old read finishes last', async () => {
  const h = harness();
  const read = () => h.context.refreshAllWorkspaces(['w1'], 'b');
  const first = read();
  h.context.closeHost('b');
  h.listeners.get('hosts')([{ id: 'b' }]);
  const next = read();
  assert.equal(h.requests.length, 2);
  h.requests[1].resolve([{ run: 'new', ws: 'w1' }]);
  await next;
  h.requests[0].resolve([{ run: 'old', ws: 'w1' }]);
  await first;
  assert.equal(h.app.agentsByWs.bound('b').get('w1')[0].run, 'new');
  const final = read();
  assert.ok(h.agentValidators.at(-1));
  h.requests[2].resolve([]);
  await final;
});

for (const first of ['workspace', 'summary']) test('a repeated catalog read cannot promote a pre-event snapshot: ' + first + ' finishes first', async () => {
  const h = harness();
  const catalog = () => h.context.refreshAllWorkspaces(['w1', 'w2'], 'b');
  const initial = catalog();
  const workspace = h.refresh('w1', new Set(['r']), 'b');
  if (first === 'workspace') {
    h.requests[1].resolve([{ run: 'r', ws: 'w1', state: 'waiting' }]);
    await workspace;
  }
  const follow = catalog();
  h.requests[0].resolve([{ run: 'r', ws: 'w1', state: 'working' }]);
  await initial;
  if (first === 'summary') {
    h.requests[1].resolve([{ run: 'r', ws: 'w1', state: 'waiting' }]);
    await workspace;
  }
  h.requests[2]?.resolve([{ run: 'r', ws: 'w1', state: 'waiting' }]);
  await follow;
  assert.equal(h.app.agentsByWs.bound('b').get('w1')[0].state, 'waiting');
  assert.equal(h.publications.some(p => JSON.stringify(p.rows).includes('working')), false);
});

test('disjoint catalogs opening concurrently keep their own workspace coverage', async () => {
  const h = harness();
  const a = h.context.refreshAllWorkspaces(['w1'], 'b');
  const b = h.context.refreshAllWorkspaces(['w2'], 'b');
  h.requests[0].resolve([{ run: 'first', ws: 'w1' }]);
  h.requests[1]?.resolve([{ run: 'other', ws: 'w2' }]);
  await Promise.all([a, b]);
  assert.equal(h.app.agentsByWs.bound('b').get('w1')[0]?.run, 'first');
  assert.equal(h.app.agentsByWs.bound('b').get('w2')[0]?.run, 'other');
});

for (const stale304 of [true, false]) test('an older catalog response keeps the latest validator, 304=' + stale304, async () => {
  const h = harness();
  const read = () => h.context.refreshAllWorkspaces(['w1'], 'b');
  const prime = read();
  h.requests[0].resolve([{ run: 'r', ws: 'w1', state: 'working' }]);
  await prime;
  const older = read();
  h.invalidate('b', 'w1');
  const newer = read();
  h.requests[2].resolve([{ run: 'r', ws: 'w1', state: 'waiting' }]);
  await newer;
  if (stale304) h.agent304.add('b:undefined');
  h.requests[1].resolve([{ run: 'r', ws: 'w1', state: 'working' }]);
  await tick();
  assert.equal(h.requests.length, 3, 'no recovery read after a superseding summary');
  await older;
  assert.equal(h.app.agentsByWs.bound('b').get('w1')[0].state, 'waiting');
  const next = read();
  assert.equal(h.agentValidators.at(-1), 'etag-b:undefined-3');
  h.requests[3].resolve([]);
  await next;
});
