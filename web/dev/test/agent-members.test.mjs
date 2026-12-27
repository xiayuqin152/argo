import test from 'node:test';
import assert from 'node:assert/strict';
import { prepareAgentMembers, workerCounts, memberSnapshotKey } from '../../js/agent-members-model.js';
import { agentRows, sidebarGroupItem, agentDisplayStatus, childRunLines } from '../../js/sidebar-model.js';
import { acknowledgeWaiting } from '../../js/agentstate.js';

const zero = '0001-01-01T00:00:00Z';
const task = (id, state = 'running', fields = {}) => ({ id: 'task:' + id, status: 'active', ended: zero,
  task: { id, taskID: id, latest: id, state, ...fields } });
const card = (members) => ({ run: 'r', terminal: 't', ws: 'w', title: 'Lead', leader: true, state: 'working', members });
const publish = (a, previous = []) => { prepareAgentMembers([a], previous); return a; };
const key = (a) => JSON.stringify(agentRows('w', [a]).map(sidebarGroupItem));

test('unchanged published snapshots reuse counts and signatures; all nested execution changes invalidate', () => {
  const old = task('old', 'running', { taskID: 'old', latest: 'latest' });
  const latest = task('latest', 'running', { taskID: 'old', latest: 'latest' });
  let current = publish(card([old, latest]));
  assert.equal(workerCounts(current).running, 1);
  const counts = workerCounts(current), signature = key(current);
  const repeated = publish(structuredClone(current), [current]);
  assert.equal(repeated.members, current.members);
  assert.equal(workerCounts(repeated), counts);
  assert.equal(key(repeated), signature);
  assert.equal(repeated.members.length, 2, 'keep every execution');
  assert.throws(() => { repeated.members[1].task.state = 'done'; }, TypeError, 'published nested data cannot silently stale the cache');
  for (const [state, fields, expected] of [
    ['done', { outcome: 'blocked', report: { status: 'blocked', blockers: ['need approval'] } }, [0,1]],
    ['done', { autoPending: true }, [0,0]],
    ['starting', {}, [0,0]],
    ['queued', {}, [0,0]],
    ['running', { question: { question: { text: 'which input?' } } }, [0,1]],
    ['running', { question: null, report: null, autoPending: false, outcome: 'running' }, [1,0]],
    ['unknown-server-state', {}, [0,0]],
    ['done', { outcome: 'reported_done' }, [0,0]],
  ]) {
    const next = structuredClone(current);
    Object.assign(next.members[1].task, { state, ...fields });
    publish(next, [current]);
    assert.notEqual(next.members, current.members);
    assert.notEqual(key(next), key(current));
    assert.deepEqual([workerCounts(next).running, workerCounts(next).waiting], expected);
    assert.equal(workerCounts(next).starting, state === 'starting' ? 1 : 0);
    assert.equal(workerCounts(next).queued, state === 'queued' ? 1 : 0);
    current = next;
  }
  const retry = structuredClone(current);
  for (const member of retry.members) member.task.latest = 'retry';
  retry.members.push(task('retry', 'running', { taskID: 'old' }));
  publish(retry, [current]);
  assert.equal(workerCounts(retry).running, 1);
  const historical = structuredClone(retry);
  historical.members[0].name = 'renamed old execution';
  publish(historical, [retry]);
  assert.notEqual(key(historical), key(retry), 'history changes reach cached row handlers too');
  assert.equal(historical.members[0].name, 'renamed old execution');
  const missing = publish(card(null), [historical]);
  assert.equal(workerCounts(missing), null, 'a missing response is unknown, not stale or zero');
  assert.notEqual(key(missing), key(historical));
  const restored = publish(card(structuredClone(historical.members)), [missing]);
  assert.equal(workerCounts(restored).running, 1);
});

test('live receipt, error, title and model fields are never hidden by the member identity', () => {
  const a = publish({ ...card([task('worker')]), state: 'waiting', unread: true, waitingIDs: ['q'],
    asks: [{ questionID: 'q', unread: true }], usage: { model: 'gpt-6-astra' } });
  const members = a.members, counts = workerCounts(a);
  let previous = key(a);
  acknowledgeWaiting(a, ['q']);
  assert.notEqual(key(a), previous);
  assert.equal(a.unread, false);
  for (const update of [() => { a.state = 'error'; a.error = 'backend refused'; },
    () => { a.usage.model = 'unknown-recorded-model'; }, () => { a.title = 'renamed'; }]) {
    previous = key(a); update(); assert.notEqual(key(a), previous);
  }
  assert.equal(a.members, members);
  assert.equal(workerCounts(a), counts);
});

test('unknown members, empty teams, raw mutable inputs and native child clocks keep their semantics', () => {
  const unknown = publish(card(undefined)), empty = publish(card([]), [unknown]);
  assert.equal(workerCounts(unknown), null);
  assert.deepEqual(workerCounts(empty), { running: 0, starting: 0, queued: 0, waiting: 0 });
  assert.notEqual(key(unknown), key(empty));
  const now = Date.parse('2026-11-16T01:00:00Z');
  const a = { ...card([{ id: 'native', name: 'child', status: 'active', started: '2026-11-16T00:59:00Z', ended: zero }]), state: 'done' };
  assert.equal(agentDisplayStatus(a), 'working');
  assert.deepEqual(childRunLines(a, now), ['child · 已 1 分钟']);
  a.members[0].started = '2026-11-16T00:58:00Z';
  assert.deepEqual(childRunLines(a, now), ['child · 已 2 分钟'], 'mutable non-published callers are not cached');
  publish(a);
  assert.deepEqual(childRunLines(a, now + 60000), ['child · 已 3 分钟'], 'wall-clock labels remain live after publication');
  const waiting = structuredClone(a); waiting.members[0].status = 'waiting';
  publish(waiting, [a]); assert.equal(agentDisplayStatus(waiting), 'idle', 'a native child waits for the lead, not the user');
  const ended = structuredClone(waiting); ended.members[0].ended = '2026-11-16T00:59:00Z';
  publish(ended, [waiting]); assert.notEqual(agentDisplayStatus(ended), 'waiting');
  const raw = card([task('mutable')]);
  assert.equal(workerCounts(raw).running, 1);
  raw.members[0].task.state = 'done'; assert.equal(workerCounts(raw).running, 0);
  const shallow = card(Object.freeze([task('shallow')]));
  publish(shallow);
  assert.throws(() => { shallow.members[0].task.state = 'done'; }, TypeError, 'a shallow-frozen input still needs nested immutability');
});

test('scope lists and same-id runs do not share an identity by run name', () => {
  const a = publish(card([task('worker')]));
  const b = publish(structuredClone(a)); // another host/workspace, no prior scoped list
  assert.notEqual(memberSnapshotKey(a.members), memberSnapshotKey(b.members));
  const bChanged = structuredClone(b); bChanged.members[0].task.state = 'done';
  publish(bChanged, [b]);
  assert.equal(workerCounts(a).running, 1);
  assert.equal(workerCounts(bChanged).running, 0);
});

test('warm labels and signature stop traversing historical executions and allocating counts', () => {
  let reads = 0, enumerations = 0;
  const history = Array.from({ length: 480 }, (_, i) => task('ended-' + i, 'done'));
  const all = [...Array.from({ length: 24 }, (_, i) => task('live-' + i)), ...history]
    .map(m => new Proxy(m, { ownKeys(value) { enumerations++; return Reflect.ownKeys(value); } }));
  const members = new Proxy(all, { get(value, field, receiver) {
    if (typeof field === 'string' && /^\d+$/.test(field)) reads++;
    return Reflect.get(value, field, receiver);
  } });
  const a = publish(card(members)), counts = workerCounts(a);
  const signature = key(a);
  reads = enumerations = 0;
  for (let i = 0; i < 100; i++) {
    assert.equal(workerCounts(a), counts, 'no new count result allocation');
    assert.equal(key(a), signature);
    assert.deepEqual(childRunLines(a), []);
  }
  assert.equal(reads, 0);
  assert.equal(enumerations, 0);
  assert.equal(members.length, 504);
  assert.ok(signature.length < 1000, 'signature does not retain a second encoded copy of history');
});

test('retired snapshots are collectable after caches have been populated', { skip: typeof globalThis.gc !== 'function' }, async () => {
  const weak = (() => {
    const a = publish(card([task('collect')]));
    workerCounts(a); key(a);
    return new WeakRef(a.members);
  })();
  for (let i = 0; i < 8; i++) {
    await new Promise(setImmediate);
    globalThis.gc();
    await new Promise(setImmediate);
    if (!weak.deref()) return;
  }
  assert.fail('retired members retained');
});
