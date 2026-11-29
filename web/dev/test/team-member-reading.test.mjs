import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };
const region = p => p.body.querySelector('.team-selection');
const execution = p => p.body.querySelector('.tc-execution');
const usage = p => p.body.querySelector('.team-member-usage');
const history = p => p.body.querySelector('.team-round-history');
const expanded = el => !!el.open;

async function ready(t, layout = 'board') {
  const members = sampleMembers(2, 0).slice(0, 2);
  members[0].task.round = members[0].task.rounds = 2;
  const old = { ...members[0], id: 'task:fixture-old', name: '同任务的历史轮次',
    task: { ...members[0].task, id: 'fixture-old', round: 1 } };
  members.push(old);
  const f = await teamFixture({ members });
  const p = f.createPane({ memberId: members[0].id, teamLayout: layout });
  t.after(() => p.dispose()); await flush();
  return { f, p, a: members[0], b: members[1], old };
}

for (const layout of ['board', 'list']) test(`${layout}: returning to a worker restores open and closed details before its scroll anchor`, async t => {
  const { f, p, a, b } = await ready(t, layout);
  execution(p).open = true; usage(p).open = true; history(p).open = true;
  region(p).scrollTop = 93;
  const reads = f.calls.filter(c => c[0] === 'member').length;
  const select = async id => {
    f.dispatch(p.body.querySelector(`[data-key="member:${id}"]`), 'click'); await flush();
  };
  await select(b.id);
  assert.equal(expanded(execution(p)), false, 'a different worker starts with its own state');
  assert.equal(expanded(usage(p)), false);
  // The inert DOM supplies geometry only: restoring the saved top must see
  // the restored disclosures, as it would before layout in a browser.
  let top = 0;
  const atSavedTop = [];
  Object.defineProperty(region(p), 'scrollTop', { configurable: true,
    get: () => top, set: value => {
      top = value;
      if (value === 93) atSavedTop.push([expanded(execution(p)), expanded(usage(p)), expanded(history(p))]);
    } });
  await select(a.id);
  assert.equal(p.member.data.task.id, a.task.id);
  assert.equal(expanded(execution(p)), true, 'return restores this execution disclosure');
  assert.equal(expanded(usage(p)), true);
  assert.equal(expanded(history(p)), true, 'outer history disclosure is restored too');
  assert.equal(region(p).scrollTop, 93);
  assert.deepEqual(atSavedTop.at(-1), [true, true, true], 'expand before restoring reading position');
  execution(p).open = false; usage(p).open = false; history(p).open = false;
  await select(b.id); await select(a.id);
  assert.equal(expanded(execution(p)), false, 'an explicit close replaces the earlier open state');
  assert.equal(expanded(usage(p)), false); assert.equal(expanded(history(p)), false);
  assert.equal(f.calls.filter(c => c[0] === 'member').length - reads, 4, 'one read per explicit selection');
  assert.ok(f.calls.every(c => ['agent', 'member', 'artifacts'].includes(c[0])), 'reading adds no task writes or terminal actions');
});

test('historical executions retain independent disclosure choices within one task family', async t => {
  const { f, p, a, old } = await ready(t);
  execution(p).open = true; history(p).open = true;
  f.dispatch(history(p).querySelector('button'), 'click'); await flush();
  assert.equal(p.member.data.task.id, old.task.id);
  assert.equal(expanded(execution(p)), false);
  usage(p).open = true;
  assert.equal(p.openPreviousMember(), true); await flush();
  assert.equal(p.member.data.task.id, a.task.id);
  assert.equal(expanded(execution(p)), true);
  assert.equal(expanded(usage(p)), false);
  f.dispatch(history(p).querySelector('button'), 'click'); await flush();
  assert.equal(p.member.data.task.id, old.task.id);
  assert.equal(expanded(execution(p)), false);
  assert.equal(expanded(usage(p)), true);
});

test('restoration waits through a failed read and retry, and a superseded reply cannot change the current worker', async t => {
  const { f, p, a, b } = await ready(t);
  execution(p).open = true;
  p.openMember(b.id); await flush();
  f.state.member = async () => { throw new Error('fixture read unavailable'); };
  p.openMember(a.id); await flush();
  assert.match(p.member.error, /fixture read unavailable/);
  assert.ok(p.memberReadingRestore, 'failure keeps the unconsumed reading');
  const read = deferred();
  f.state.member = () => read.promise;
  const retry = p.loadMember(a.id);
  t.after(async () => { read.resolve(memberDetail(a)); await retry; });
  read.resolve(memberDetail(a)); await retry; await flush();
  assert.equal(expanded(execution(p)), true);
  assert.equal(p.memberReadingRestore, null);

  f.state.member = async id => memberDetail(id === a.id ? a : b);
  p.openMember(b.id); await flush();
  const late = deferred();
  f.state.member = () => late.promise;
  p.openMember(a.id); await flush();
  const signal = p.memberAbort.signal;
  f.state.member = async id => memberDetail(id === a.id ? a : b);
  p.openMember(b.id); await flush();
  late.resolve(memberDetail(a)); await flush();
  assert.equal(signal.aborted, true);
  assert.equal(p.member.data.task.id, b.task.id);
  assert.equal(expanded(execution(p)), false);
});

test('wheel input while a member loads cancels both pending disclosure and scroll restoration', async t => {
  const { f, p, a, b } = await ready(t);
  execution(p).open = true; region(p).scrollTop = 88;
  p.openMember(b.id); await flush();
  const read = deferred();
  f.state.member = () => read.promise;
  p.openMember(a.id); await flush();
  assert.ok(p.memberReadingRestore);
  f.dispatch(p.el, 'wheel', { target: region(p) });
  assert.equal(p.memberReadingRestore, null);
  read.resolve(memberDetail(a)); await flush();
  assert.equal(expanded(execution(p)), false);
  assert.equal(region(p).scrollTop, 0);
});

for (const scope of ['host', 'workspace', 'run']) test(`${scope} changes discard the previous scope's disclosure choices`, async t => {
  const { f, p, a, b } = await ready(t);
  execution(p).open = true;
  p.openMember(b.id); await flush();
  assert.equal(p.memberReadings.size, 1);
  if (scope === 'host') f.state.hostID = 'other-host';
  if (scope === 'workspace') f.app.wsId = 'other-workspace';
  if (scope === 'run') { p.run = 'other-run'; f.app.agents.set(p.run, { ...f.card, run: p.run }); }
  await p.load(); await flush();
  assert.equal(p.memberReadings.size, 0);
  p.openMember(a.id); await flush();
  assert.equal(p.member.data.task.id, a.task.id);
  assert.equal(expanded(execution(p)), false);
});

test('a remounted leaf and subsequent member navigation retain disclosures, while a separate pane starts fresh', async t => {
  const { f, p, a, b } = await ready(t);
  execution(p).open = true; usage(p).open = true;
  const leaf = p.readingLeaf;
  p.dispose();
  const remounted = f.createPane(leaf), separate = f.createPane({ memberId: a.id });
  t.after(() => { remounted.dispose(); separate.dispose(); }); await flush();
  assert.equal(expanded(execution(remounted)), true);
  assert.equal(expanded(usage(remounted)), true);
  assert.equal(expanded(execution(separate)), false, 'independent panes do not share reading state');
  remounted.openMember(b.id); await flush();
  remounted.openMember(a.id); await flush();
  assert.equal(expanded(execution(remounted)), true, 'navigation retains the remounted choice');
  assert.equal(expanded(usage(remounted)), true);
});
