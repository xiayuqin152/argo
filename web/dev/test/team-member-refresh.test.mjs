import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const count = (f, type) => f.calls.filter(c => c[0] === type).length;
const selection = p => p.body.querySelector('.team-selection');

// The audit's deterministic clock: each timer turn also settles the fixture's
// HTTP promises, matching separate browser tasks without wall-clock sleeps.
function installClock(f) {
  let now = 0, serial = 0;
  const timers = new Map();
  f.context.setTimeout = (fn, ms = 0) => {
    const id = ++serial; timers.set(id, { fn, at: now + Number(ms) }); return id;
  };
  f.context.clearTimeout = id => timers.delete(id);
  return { timers, advance: async ms => {
    const end = now + ms;
    for (;;) {
      const due = [...timers].filter(([, timer]) => timer.at <= end)
        .sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
      if (!due) break;
      const [id, timer] = due; timers.delete(id); now = timer.at; timer.fn(); await settle();
    }
    now = end; await settle();
  } };
}

async function ready(t) {
  const members = sampleMembers(20, 0).slice(0, 20);
  const f = await teamFixture({ members }), clock = installClock(f);
  let version = 0;
  f.state.member = async id => ({ ...memberDetail(members.find(m => m.id === id)), activity: `MEMBER_${version}` });
  const p = f.createPane({ memberId: members[0].id });
  t.after(() => { p.dispose(); assert.equal(clock.timers.size, 0, 'dispose clears every private timer'); });
  await settle(); await settle();
  assert.equal(p.member.data.activity, 'MEMBER_0');
  return { ...f, ...clock, p, members, version: value => { version = value; } };
}

async function holdLead(t, f) {
  const full = deferred();
  f.state.agent = () => full.promise;
  const loading = f.p.load();
  t.after(async () => { f.p.dispose(); full.resolve(f.detail()); await loading; await settle(); });
  await settle(); await settle();
  assert.equal(f.p.loading, true);
  assert.equal(f.p.member.loading, false, 'the independent member has already completed');
  return async () => {
    f.state.agent = async () => f.detail();
    full.resolve(f.detail()); await loading; await settle(); await settle();
  };
}

test('selected member continues event refreshes for 12 seconds while Lead GET is held', async t => {
  const f = await ready(t), { p } = f, releaseLead = await holdLead(t, f);
  const before = count(f, 'member'), leads = count(f, 'agent'), signal = p.detailAbort.signal;
  const id = p.selected, pane = selection(p), outline = p.body.querySelector('.team-outline');
  pane.scrollTop = 120; outline.scrollTop = 31; p.body.scrollTop = 81;
  for (let i = 1; i <= 12; i++) {
    f.version(i); p.onAgents(new Set(['lead'])); await f.advance(1000);
  }
  assert.equal(count(f, 'member') - before, 12, 'every spaced event refreshes the completed member before Lead returns');
  assert.equal(p.member.data.activity, 'MEMBER_12');
  assert.equal(p.loading, true); assert.equal(p.needsRefresh, true);
  assert.equal(count(f, 'agent'), leads, 'member events do not replace the held Lead request');
  assert.equal(signal.aborted, false);
  assert.equal(p.selected, id); assert.equal(selection(p), pane);
  assert.equal(pane.scrollTop, 120); assert.equal(outline.scrollTop, 31); assert.equal(p.body.scrollTop, 81);

  await releaseLead();
  assert.equal(count(f, 'agent'), leads + 1, 'Lead consumes its pending events with one catch-up');
  assert.equal(count(f, 'member'), before + 13);
  assert.equal(p.member.data.activity, 'MEMBER_12');
  assert.equal(p.loading, false); assert.equal(p.needsRefresh, false);
  f.version(13); p.onAgents(new Set(['lead'])); await f.advance(499);
  assert.equal(count(f, 'member'), before + 13);
  await f.advance(1);
  assert.equal(count(f, 'member'), before + 14, 'ordinary events retain the 500ms refresh');
  assert.equal(p.member.data.activity, 'MEMBER_13');
});

test('held Lead member bursts debounce and in-flight events queue exactly one catch-up', async t => {
  const f = await ready(t), { p } = f, releaseLead = await holdLead(t, f), reads = [];
  f.state.member = (_id, options) => {
    const pending = deferred(); reads.push({ ...pending, signal: options.signal }); return pending.promise;
  };
  t.after(async () => { p.dispose(); for (const read of reads) read.resolve(memberDetail(f.members[0])); await settle(); });
  for (let i = 0; i < 12; i++) p.onAgents(new Set(['lead']));
  assert.equal(f.timers.size, 1); await f.advance(499); assert.equal(reads.length, 0);
  await f.advance(1); assert.equal(reads.length, 1);
  for (let i = 0; i < 12; i++) p.onAgents(new Set(['lead']));
  await f.advance(12000);
  assert.equal(reads.length, 1, 'events never issue parallel member reads');
  assert.equal(reads[0].signal.aborted, false);
  reads[0].resolve({ ...memberDetail(f.members[0]), activity: 'intermediate member' }); await settle();
  assert.equal(p.member.data.activity, 'intermediate member', 'the first answer stays readable during catch-up');
  assert.equal(reads.length, 2);
  reads[1].resolve({ ...memberDetail(f.members[0]), activity: 'latest member' }); await settle();
  await f.advance(5000);
  assert.equal(reads.length, 2, 'a quiet member does not self-poll after its catch-up');
  assert.equal(p.member.data.activity, 'latest member');
  f.state.member = async () => p.member.data;
  await releaseLead();
});

for (const hidden of ['pane', 'document']) test(`${hidden} visibility pauses held-Lead member events and reopening catches up`, async t => {
  const f = await ready(t), { p } = f, releaseLead = await holdLead(t, f);
  const before = count(f, 'member');
  p.onAgents(new Set(['unrelated-run'])); await f.advance(1000);
  assert.equal(count(f, 'member'), before, 'unrelated runs do not read the selected member');
  p.onAgents(new Set(['lead'])); // Hide after scheduling, before the callback.
  if (hidden === 'pane') p.el.offsetParent = null;
  else f.context.document.hidden = true;
  f.version(1); await f.advance(1000);
  for (let i = 0; i < 12; i++) p.onAgents(new Set(['lead']));
  await f.advance(12000);
  assert.equal(count(f, 'member'), before); assert.equal(p.needsRefresh, true);
  if (hidden === 'pane') p.el.offsetParent = {};
  else f.context.document.hidden = false;
  f.state.agent = async () => f.detail(); p.ensureOpen(); await settle(); await settle();
  assert.equal(count(f, 'member'), before + 1); assert.equal(p.member.data.activity, 'MEMBER_1');
  await releaseLead();
  assert.equal(count(f, 'member'), before + 1, 'late superseded Lead cannot restart member reads');
});

for (const scope of ['host', 'workspace', 'run']) test(`a scheduled member refresh respects a changed ${scope} scope`, async t => {
  const f = await ready(t), { p } = f, releaseLead = await holdLead(t, f);
  const old = p.detailAbort.signal;
  p.onAgents(new Set(['lead'])); await f.advance(250);
  if (scope === 'host') f.state.hostID = 'other-host';
  else if (scope === 'workspace') f.app.wsId = 'other-workspace';
  else p.run = 'other-run';
  f.state.agent = async () => f.detail(); f.version(1);
  await f.advance(250);
  const expected = `${f.state.hostID}:${f.app.wsId}\0${p.run}`;
  assert.equal(p.detailScope, expected, 'scope changes go through a full pane load');
  assert.equal(p.member.scope, expected); assert.equal(p.member.data.activity, 'MEMBER_1');
  assert.equal(old.aborted, true);
  const data = p.member.data; await releaseLead();
  assert.equal(p.member.data, data, 'the old Lead generation cannot overwrite current member data');
});

test('queued refresh follows the current member and dispose cancels pending work', async t => {
  const f = await ready(t), { p } = f;
  await holdLead(t, f);
  const pending = deferred(), target = f.members[1];
  f.state.member = () => pending.promise;
  t.after(async () => { p.dispose(); pending.resolve(memberDetail(target)); await settle(); });
  const before = count(f, 'member');
  p.onAgents(new Set(['lead'])); p.openMember(target.id);
  await f.advance(500);
  assert.equal(count(f, 'member'), before + 1, 'a new selection owns its single in-flight read');
  pending.resolve(memberDetail(target)); await settle();
  assert.equal(p.selected, target.id); assert.equal(p.member.data.id, target.id);
  p.onAgents(new Set(['lead'])); assert.equal(f.timers.size, 1);
  p.dispose(); await f.advance(1000);
  assert.equal(f.timers.size, 0); assert.equal(count(f, 'member'), before + 1);
});

test('held-Lead conditional member refresh reuses the 304 object and mounted content', async t => {
  const f = await ready(t), { p } = f;
  const original = f.api.member;
  f.api.member = async (...args) => ({ ...await original(...args), etag: '"member-v1"' });
  const releaseLead = await holdLead(t, f);
  const data = p.member.data, content = p.body.querySelector('[data-key="member-content"]');
  const pane = selection(p), requests = [];
  pane.scrollTop = 97;
  let returns304 = 0;
  f.api.member = async (run, id, options) => {
    requests.push({ run, id, conditional: options.conditional });
    returns304++;
    return { notModified: true, etag: '"member-v1"' };
  };
  // loadMember catches API errors. Keep every assertion outside its mock so
  // a caught assertion cannot masquerade as a successful conditional read.
  const check304 = expected => {
    assert.equal(returns304, expected, 'successful 304 returns');
    assert.equal(requests.length, expected);
    for (const request of requests) {
      assert.equal(request.run, p.run); assert.equal(request.id, p.selected);
      assert.deepEqual({ ...request.conditional }, { etag: '"member-v1"' });
    }
    assert.equal(p.member.error, ''); assert.equal(p.member.etag, '"member-v1"');
    assert.equal(p.member.data, data);
    assert.equal(p.body.querySelector('[data-key="member-content"]'), content);
    assert.equal(selection(p), pane); assert.equal(pane.scrollTop, 97);
  };
  p.onAgents(new Set(['lead'])); await f.advance(500);
  check304(1);
  await releaseLead();
  check304(2);
});

test('held-Lead member read failure retains content with an error and no reusable validator', async t => {
  const f = await ready(t), { p } = f;
  const original = f.api.member;
  f.api.member = async (...args) => ({ ...await original(...args), etag: '"member-v1"' });
  await holdLead(t, f);
  const data = p.member.data, content = p.body.querySelector('[data-key="member-content"]'), requests = [];
  f.api.member = async (run, id, options) => {
    requests.push({ run, id, conditional: options.conditional });
    throw new Error('fixture member GET failed before returning 304');
  };
  p.onAgents(new Set(['lead'])); await f.advance(500);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].run, p.run); assert.equal(requests[0].id, p.selected);
  assert.deepEqual({ ...requests[0].conditional }, { etag: '"member-v1"' });
  assert.equal(p.member.error, 'fixture member GET failed before returning 304');
  assert.equal(p.member.etag, '', 'cached content after a failed GET is not a successful 304');
  assert.equal(p.member.data, data);
  assert.equal(p.body.querySelector('[data-key="member-content"]'), content);
});
