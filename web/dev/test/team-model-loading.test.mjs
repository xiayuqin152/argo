import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const selected = p => p.body;

test('summary and search use observed models before requested ones and never mislabel the CLI', async () => {
  const f = await teamFixture();
  const model = f.workspace.memberModel;
  assert.equal(model({model: 'gpt-6.1-terra', task: {model: 'requested-model'}}), 'gpt-6.1-terra');
  assert.equal(model({task: {model: 'kimi-k2.5'}}), 'kimi-k2.5');
  assert.equal(model({model: 'unknown', cli: 'Codex', task: {model: 'Codex'}}), '模型未知');
  assert.equal(model({model: 'configured'}, {usage: {model: 'live'}}), 'live');
});

test('a loaded member refreshes without waiting for a hanging or failed full run', async () => {
  const f = await teamFixture(), p = f.createPane({ memberId: f.card.members[0].id }); await settle(); await settle();
  const id = p.selected, old = p.member.data, full = deferred(), member = deferred();
  const count = f.calls.filter(c => c[0] === 'member').length;
  f.state.agent = () => full.promise; f.state.member = () => member.promise;
  const loading = p.load(); await settle();
  assert.equal(f.calls.filter(c => c[0] === 'member').length, count + 1, 'refresh the selected member immediately');
  member.resolve({ ...old, activity: 'fresh member action', model: 'gpt-6.1-sol' }); await settle();
  assert.equal(p.member.data.activity, 'fresh member action'); assert.equal(p.loading, true);
  full.reject(new Error('request timed out')); await loading;
  assert.equal(p.detailError, 'request timed out');
  assert.doesNotMatch(selected(p).textContent, /会话详情读取失败/, 'Lead failure is scoped to Lead');
  p.back(); await settle();
  assert.match(selected(p).textContent, /会话详情读取失败：request timed out/);
  f.state.agent = async () => ({ ...f.detail(), kit: {} });
  await p.load(); await settle(); assert.equal(p.detailError, '');
  assert.doesNotMatch(selected(p).textContent, /request timed out/); assert.equal(p.selected, null); p.dispose();
});

test('run generations do not invalidate an in-flight member read for the same scope', async () => {
  const f = await teamFixture(), member = deferred(), full = deferred(); let signal;
  f.state.member = (_id, options) => { signal = options?.signal; return member.promise; };
  const p = f.createPane({ memberId: f.card.members[0].id }); await settle();
  const id = p.selected; f.state.agent = () => full.promise;
  const refresh = p.load(); await settle();
  member.resolve({ ...memberDetail(f.card.members.find(m => m.id === id)), activity: 'survives Lead refresh' }); await settle();
  assert.equal(p.member.data?.activity, 'survives Lead refresh');
  assert.equal(signal?.aborted, false); assert.equal(p.member.loading, false);
  full.resolve(f.detail()); await refresh; p.dispose();
});

test('a stale cancelled member response cannot overwrite the newly selected member success', async () => {
  const f = await teamFixture(), reads = [];
  f.state.member = (id, options) => { const pending = deferred(); reads.push({ id, signal: options?.signal, ...pending }); return pending.promise; };
  const p = f.createPane({ memberId: f.card.members[0].id }); await settle();
  const target = f.card.members[0]; p.openMember(target.id); await settle();
  assert.equal(reads[0].signal?.aborted, true);
  reads[1].resolve({ ...memberDetail(target), activity: 'current success' }); await settle();
  reads[0].reject(new DOMException('old request aborted', 'AbortError')); await settle();
  assert.equal(p.member.data.activity, 'current success'); assert.equal(p.member.error, '');
  assert.equal(p.member.loading, false); p.dispose();
});

for (const scope of ['host', 'workspace']) {
  test(`a settled member read releases loading after leaving its ${scope} scope`, async (t) => {
    const f = await teamFixture(), p = f.createPane({ memberId: f.card.members[0].id }); t.after(() => p.dispose());
    await settle(); await settle();
    const id = p.selected, previous = p.member.data, reads = [];
    f.state.member = (_id, options) => {
      const pending = deferred(); reads.push({ signal: options?.signal, ...pending }); return pending.promise;
    };
    const oldRead = p.loadMember(id);
    const state = scope === 'host' ? f.state : f.app, key = scope === 'host' ? 'hostID' : 'wsId';
    const home = state[key]; state[key] = 'other-' + scope;
    if (scope === 'host') reads[0].resolve({ ...previous, activity: 'foreign host response' });
    else reads[0].reject(new Error('foreign workspace failure'));
    await oldRead;
    assert.equal(p.member.data, previous, 'a foreign response preserves the previous member data');
    assert.equal(p.member.error, '', 'a foreign failure cannot publish an error');
    assert.equal(p.member.loading, false, 'a settled read must release its loading flag before returning');
    assert.equal(p.memberAbort, null, 'the settled current generation releases its controller');
    state[key] = home;
    const count = reads.length, retry = p.loadMember(id);
    assert.equal(reads.length, count + 1, `${scope} return retry must issue a fresh member request`);
    assert.equal(p.member.data, previous, 'retry retains the last usable data');
    reads.at(-1).resolve({ ...previous, activity: scope + ' returned' }); await retry;
    assert.equal(p.member.data.activity, scope + ' returned');
    assert.equal(p.member.loading, false); assert.equal(p.memberAbort, null);
  });
}

test('A/B/A late cancellations cannot release the current member loading or controller', async (t) => {
  const f = await teamFixture(), reads = [];
  f.state.member = (id, options) => {
    const pending = deferred(); reads.push({ id, signal: options?.signal, ...pending }); return pending.promise;
  };
  const p = f.createPane({ memberId: f.card.members[0].id }); t.after(() => p.dispose()); await settle();
  const a = reads[0].id, other = f.card.members.find((m) => m.id !== a);
  p.openMember(other.id); p.openMember(a);
  assert.equal(reads.length, 3);
  const current = p.memberAbort;
  assert.equal(reads[0].signal.aborted, true); assert.equal(reads[1].signal.aborted, true);
  reads[0].reject(new DOMException('old A cancelled', 'AbortError'));
  reads[1].resolve({ ...memberDetail(other), activity: 'stale B response' }); await settle();
  assert.equal(p.member.loading, true, 'settling old generations cannot release the pending current read');
  assert.equal(p.memberAbort, current); assert.equal(reads[2].signal.aborted, false);
  assert.equal(p.member.data, null); assert.equal(p.member.error, '');
  reads[2].resolve({ ...memberDetail(f.card.members.find((m) => m.id === a)), activity: 'current A response' }); await settle();
  assert.equal(p.member.data.activity, 'current A response');
  assert.equal(p.member.loading, false); assert.equal(p.memberAbort, null); assert.equal(p.member.error, '');
});

test('a superseded run cancellation cannot replace current success and dispose aborts remaining reads', async () => {
  const f = await teamFixture(), reads = [];
  f.state.agent = (_run, options) => { const pending = deferred(); reads.push({ signal: options?.signal, ...pending }); return pending.promise; };
  const p = f.createPane({ memberId: f.card.members[0].id }); await settle(); const newer = p.load(); await settle();
  assert.equal(reads[0].signal?.aborted, true);
  reads[1].resolve({ ...f.detail(), title: 'current snapshot' }); await newer;
  reads[0].reject(new DOMException('old request aborted', 'AbortError')); await settle();
  assert.equal(p.detail.title, 'current snapshot'); assert.equal(p.detailError, ''); assert.equal(p.loading, false);
  const member = deferred(); let signal;
  f.state.member = (_id, options) => { signal = options?.signal; return member.promise; };
  const last = p.load(); await settle(); p.dispose();
  assert.equal(reads[2].signal.aborted, true); assert.equal(signal.aborted, true);
  reads[2].resolve(f.detail()); member.resolve(memberDetail(f.card.members[0])); await last;
});

test('a member failure can recover while the independent Lead request remains failed', async () => {
  const f = await teamFixture(); f.state.agent = async () => { throw new Error('Lead timeout'); };
  f.state.member = async () => { throw new Error('member temporarily unavailable'); };
  const p = f.createPane({ memberId: f.card.members[0].id }); await settle(); await settle();
  assert.match(selected(p).textContent, /member temporarily unavailable/);
  f.state.member = null; await p.loadMember(p.selected);
  assert.equal(p.member.error, ''); assert.ok(p.member.data);
  assert.doesNotMatch(selected(p).textContent, /详情读取失败/);
  assert.equal(p.detailError, 'Lead timeout'); p.dispose();
});

test('an event during a member read queues one fresh read without discarding the first answer', async () => {
  const f = await teamFixture(), reads = [];
  f.state.member = () => { const pending = deferred(); reads.push(pending); return pending.promise; };
  const p = f.createPane({ memberId: f.card.members[0].id }); await settle(); const rec = memberDetail(f.card.members.find(m => m.id === p.selected));
  p.onAgents(new Set(['lead'])); p.onAgents(new Set(['lead']));
  reads[0].resolve({ ...rec, activity: 'first answer' }); await settle();
  assert.equal(p.member.data?.activity, 'first answer'); assert.equal(reads.length, 2);
  reads[1].resolve({ ...rec, activity: 'final event answer' }); await settle();
  assert.equal(p.member.data.activity, 'final event answer'); assert.equal(reads.length, 2); p.dispose();
});

test('an outdated member 404 cannot clear the selection before a queued fresh answer', async () => {
  const f = await teamFixture(), p = f.createPane({ memberId: f.card.members[0].id }); await settle(); await settle();
  const id = p.selected, rec = p.member.data, reads = [];
  f.state.member = () => { const pending = deferred(); reads.push(pending); return pending.promise; };
  const old = p.loadMember(id); p.onAgents(new Set(['lead']));
  reads[0].reject(Object.assign(new Error('old missing snapshot'), { status: 404 })); await old;
  assert.equal(p.selected, id); assert.equal(reads.length, 2);
  assert.equal(p.member.data, rec, 'keep the current record during the queued refresh');
  reads[1].resolve({ ...rec, activity: 'latest record still exists' }); await settle();
  assert.equal(p.selected, id); assert.equal(p.member.error, '');
  assert.equal(f.leaves.length, 0, 'dialog selection never persists a layout leaf');
  assert.equal(p.member.data.activity, 'latest record still exists'); p.dispose();
});
