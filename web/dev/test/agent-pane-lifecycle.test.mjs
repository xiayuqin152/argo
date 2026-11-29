import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };

// Advance only this VM's timers. No browser, real tasks, network or wall-clock sleep.
function installClock(context) {
  const timers = new Map();
  let now = 0, next = 0, intervals = 0;
  const add = (fn, ms, repeat) => { const id = ++next; timers.set(id, { fn, at: now + ms, ms, repeat }); return id; };
  context.setTimeout = (fn, ms = 0) => add(fn, ms, false);
  context.setInterval = (fn, ms) => add(fn, ms, true);
  context.clearTimeout = context.clearInterval = id => timers.delete(id);
  return {
    timers, intervals: () => intervals,
    async advance(ms) {
      const end = now + ms;
      for (let turns = 0; ; turns++) {
        const due = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
        if (!due) break;
        assert.ok(turns < 1000, 'bounded virtual-time work');
        const [id, timer] = due; now = timer.at;
        if (timer.repeat) { timer.at += timer.ms; intervals++; } else timers.delete(id);
        timer.fn(); await flush();
      }
      now = end;
    },
  };
}

async function fixture(t) {
  const f = await teamFixture({ members: sampleMembers(1, 0) });
  const clock = installClock(f.context);
  let nodes = 0;
  for (const method of ['createElement', 'createElementNS']) {
    const original = f.context.document[method];
    f.context.document[method] = (...args) => { nodes++; return original(...args); };
  }
  const p = f.createPane();
  t.after(async () => {
    p.dispose(); await clock.advance(1000);
    assert.equal(clock.timers.size, 0, 'all pane timers are reaped');
  });
  await flush();
  return { ...f, p, clock, nodes: () => nodes };
}

function visibility(f, mode, visible) {
  if (mode === 'page') {
    f.context.document.hidden = !visible;
    f.context.document.visibilityState = visible ? 'visible' : 'hidden';
    f.context.document.dispatchEvent({ type: 'visibilitychange' });
  } else if (mode === 'detached') f.p.el.isConnected = visible;
  else f.p.el.offsetParent = visible ? {} : null;
  f.p.refit();
}

for (const mode of ['pane', 'page', 'detached']) test(`${mode}: hidden events retain waiting state without projection or clock work`, async t => {
  const f = await fixture(t), { p, clock } = f;
  await clock.advance(2000);
  assert.equal(clock.intervals(), 2, 'visible elapsed time keeps ticking');
  visibility(f, mode, false);
  const before = { nodes: f.nodes(), reads: f.calls.length, intervals: clock.intervals() };
  for (let i = 0; i < 12; i++) {
    f.app.agents.set('lead', { ...f.card, title: `waiting-update-${i}`, state: 'waiting' });
    p.onAgents(new Set(['lead']));
  }
  await clock.advance(30000);
  const counts = { mode, events: 12, seconds: 30, nodes: f.nodes() - before.nodes,
    reads: f.calls.length - before.reads, intervals: clock.intervals() - before.intervals, timers: clock.timers.size };
  t.diagnostic(JSON.stringify(counts));
  assert.equal(p.agent.state, 'waiting', 'real waiting updates remain in the model');
  assert.equal(p.needsRefresh, true);
  assert.equal(counts.reads, 0);
  assert.equal(counts.nodes, 0, 'hidden headers and bodies must not construct DOM');
  assert.equal(counts.intervals, 0, 'hidden pane clock must stop');
  assert.equal(counts.timers, 0);
  visibility(f, mode, true);
  p.ensureOpen(); await flush();
  assert.equal(f.calls.slice(before.reads).filter(c => c[0] === 'agent').length, 1, 'one fresh read consumes all hidden events');
  assert.equal(f.calls.slice(before.reads).filter(c => c[0] === 'member').length, 1);
  assert.match(p.nameEl.textContent, /waiting-update-11/);
  const resumed = clock.intervals(); await clock.advance(2000);
  assert.equal(clock.intervals() - resumed, 2, 'a visible pane restarts its clock');
});

test('an in-flight hidden Lead updates its model without starting secondary reads', async t => {
  const f = await fixture(t), { p } = f, reply = deferred();
  f.state.agent = () => reply.promise;
  const reading = p.load(); await flush();
  visibility(f, 'pane', false);
  const before = f.calls.length;
  reply.resolve({ ...f.detail(), title: 'accepted-in-flight' });
  await reading; await flush();
  const secondaryReads = f.calls.slice(before).filter(c => ['agent', 'member', 'artifacts'].includes(c[0])).length;
  t.diagnostic(JSON.stringify({ hiddenFlight: true, secondaryReads }));
  assert.equal(p.detail.title, 'accepted-in-flight', 'hide does not discard the request already in flight');
  assert.equal(secondaryReads, 0, 'secondary work waits for a visible pane');
  f.state.agent = null;
  visibility(f, 'pane', true); await flush();
  assert.equal(f.calls.slice(before).filter(c => c[0] === 'agent').length, 1);
  assert.equal(f.calls.slice(before).filter(c => c[0] === 'artifacts').length, 1);
});

test('dispose cancels the clock, queued refresh and reads; late answers stay retired', async t => {
  const f = await fixture(t), { p, clock } = f;
  const lead = deferred(), member = deferred(), signals = [];
  f.state.agent = (_run, options) => { signals.push(options.signal); return lead.promise; };
  f.state.member = (_id, options) => { signals.push(options.signal); return member.promise; };
  const reading = p.load(); p.scheduleReload();
  const previous = p.detail, before = f.calls.length;
  p.dispose();
  const pendingTimers = clock.timers.size;
  lead.resolve({ ...f.detail(), title: 'retired-lead' });
  member.resolve({ ...memberDetail(f.card.members[0]), assigned: 'retired-member' });
  await reading; await flush(); await clock.advance(30000);
  t.diagnostic(JSON.stringify({ disposed: true, pendingTimers, laterReads: f.calls.length - before, timersAfter: clock.timers.size }));
  assert.equal(pendingTimers, 0, 'dispose releases the shared clock when its last pane leaves');
  assert.equal(signals.length, 2); assert.ok(signals.every(signal => signal.aborted));
  assert.equal(f.calls.length, before); assert.equal(p.detail, previous);
  assert.doesNotMatch(p.body.textContent, /retired-lead|retired-member/);
});

test('one hidden pane cannot stop another visible pane clock, and a clean reveal resumes it', async t => {
  const f = await fixture(t), second = f.createPane();
  try {
    await flush(); visibility(f, 'pane', false);
    await f.clock.advance(2000); assert.equal(f.clock.intervals(), 2);
    second.dispose(); await f.clock.advance(1000);
    const paused = f.clock.intervals();
    await f.clock.advance(10000); assert.equal(f.clock.intervals(), paused);
    // No feed event or dirty body: ensureOpen must still restart elapsed time.
    visibility(f, 'pane', true);
    await f.clock.advance(2000); assert.equal(f.clock.intervals() - paused, 2);
  } finally { second.dispose(); }
});

test('a CSS-only hide retires after at most one clock callback', async t => {
  const f = await fixture(t), before = f.clock.intervals();
  f.p.el.offsetParent = null; // no refit or visibility event
  await f.clock.advance(30000);
  assert.equal(f.clock.intervals() - before, 1);
  assert.equal(f.clock.timers.size, 0);
  f.p.el.offsetParent = {}; f.p.ensureOpen();
  await f.clock.advance(2000); assert.equal(f.clock.intervals() - before, 3);
});
