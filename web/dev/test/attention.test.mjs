import { beginNavigation } from '../../js/navigation.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { focusAttention, attentionQueue, nextInQueue, jumpOrigin, handledNotice } from '../../js/attention.js';

const target = { ws: 'other-ws', run: 'run', terminal: 'term' };

test('hand-started Agent attention opens its terminal and never reads a managed run', async () => {
  const t = { ...target, run: 'unmanaged:term' };
  const { io, calls } = fakeIO({ terminal: async () => ({ ws: t.ws, alive: true, unmanaged: { engine: 'codex' } }) });
  assert.equal(await focusAttention(t, io), true);
  assert.deepEqual(calls, [['workspace', t.ws], ['focus', t.terminal]]);
  for (const changed of [{ ws: t.ws, alive: true }, { ws: t.ws, alive: false, unmanaged: { engine: 'codex' } }, { ws: 'elsewhere', alive: true, unmanaged: { engine: 'codex' } }]) {
    const { io: closed } = fakeIO({ terminal: async () => changed });
    await assert.rejects(focusAttention(t, closed), /已结束/);
  }
});

test('the attention queue merges hand-started CLIs across workspaces by terminal id', () => {
  const terms = [{ id: 'hand', ws: 'other', alive: true, unmanaged: { engine: 'codex', state: 'waiting' } },
    { id: 'managed', ws: 'ws', alive: true, unmanaged: { engine: 'codex', state: 'waiting' } },
    { id: 'shell', ws: 'ws', alive: true }];
  const queue = attentionQueue(new Map([['ws', [{ run: 'r', terminal: 'managed', state: 'waiting' }]]]), [], Date.now(), terms);
  assert.deepEqual(queue.map((a) => a.run), ['r', 'unmanaged:hand']);
});

test('the attention queue drops superseded released/exited managed cards in favor of live unmanaged CLIs without mutating input', () => {
  const now = Date.now();
  const at = new Date(now - 60_000).toISOString();
  for (const marker of [{ released: true }, { endReason: 'exit' }, { exitCode: 1 }]) {
    const managedList = [
      { run: 'r-superseded', terminal: 't-rel', state: 'error', stateStartedAt: at, ...marker },
      { run: 'r-active', terminal: 't-act', state: 'waiting', stateStartedAt: at },
    ];
    const byWs = new Map([['ws', managedList]]);
    const terms = [
      { id: 't-rel', ws: 'ws', alive: true, unmanaged: { engine: 'claude', state: 'waiting', stateAt: at } },
      { id: 't-act', ws: 'ws', alive: true, unmanaged: { engine: 'codex', state: 'waiting', stateAt: at } },
    ];
    const queue = attentionQueue(byWs, [{ id: 'ws' }], now, terms);
    assert.deepEqual(queue.map((a) => a.run), ['r-active', 'unmanaged:t-rel'], JSON.stringify(marker));
    assert.equal(byWs.get('ws').length, 2, 'byWs input list is never mutated');
  }
});
function fakeIO(overrides = {}) {
  const calls = [];
  let ws = 'current-ws';
  const io = {
    beginNavigation,
    agent: async (run) => { calls.push(['agent', run]); return { ...target }; },
    switchWorkspace: async (next) => { calls.push(['workspace', next]); ws = next; },
    focusRef: () => ({ hostID: 'host-a', wsID: ws }),
    stillFocused: (ref) => ref.hostID === 'host-a' && ref.wsID === ws,
    refreshAgents: async (next) => { calls.push(['refresh', next]); return [{ ...target }]; },
    focusTerminal: (id) => { calls.push(['focus', id]); return true; },
    openDrawer: (run) => { calls.push(['drawer', run]); },
    openRace: async (id) => { calls.push(['race', id]); },
    ...overrides,
  };
  return { io, calls };
}

test('notification click waits for workspace loading before focusing its terminal and question', async () => {
  const { io, calls } = fakeIO();
  assert.equal(await focusAttention(target, io), true);
  assert.deepEqual(calls, [['agent', 'run'], ['workspace', 'other-ws'], ['refresh', 'other-ws'], ['focus', 'term'], ['drawer', 'run']]);
});

// FT62-01: a waiting Agent is answered in its terminal; opening its session
// tab would cover that terminal. Other states still open the session.
test('a waiting Agent ends with its terminal focused and no session tab; others open the session', async () => {
  for (const [state, drawer] of [['waiting', false], ['error', true], ['done', true]]) {
    const { io, calls } = fakeIO({ agent: async (run) => { calls.push(['agent', run]); return { ...target, state }; },
      refreshAgents: async (next) => { calls.push(['refresh', next]); return [{ ...target, state }]; } });
    assert.equal(await focusAttention(target, io), true);
    assert.equal(calls.some(([op]) => op === 'drawer'), drawer, state);
    if (!drawer) assert.deepEqual(calls.at(-1), ['focus', 'term'], 'the terminal is the last thing focused');
  }
});

test('a stale or mismatched target never focuses the current terminal', async () => {
  for (const current of [{ ...target, terminal: 'replacement' }, { ...target, ws: 'another' }]) {
    const { io, calls } = fakeIO({ agent: async () => current });
    await assert.rejects(focusAttention(target, io), /已改变/);
    assert.deepEqual(calls, []);
  }
  const { io, calls } = fakeIO({ focusTerminal: () => false });
  await assert.rejects(focusAttention(target, io), /已关闭/);
  assert.equal(calls.some(([op]) => op === 'drawer'), false);
});

test('workspace switches cancel navigation; invalid or missing targets report an error', async () => {
  const { io } = fakeIO({ stillFocused: () => false });
  assert.equal(await focusAttention(target, io), false);
  await assert.rejects(focusAttention({ run: 'run' }, io), /信息不完整/);
  const { io: gone } = fakeIO({ agent: async () => { throw new Error('Agent 已结束'); } });
  await assert.rejects(focusAttention(target, gone), /已结束/);
});

test('FT21-02: the 「换 CLI 接着做…」 notification action opens the fork dialog once the run is located', async () => {
  const opened = [];
  const { io, calls } = fakeIO({ openFork: (target) => { opened.push(target); return true; } });
  assert.equal(await focusAttention({ ...target, action: 'fork' }, io), true);
  assert.deepEqual(calls.at(-1), ['drawer', 'run']);
  assert.deepEqual(opened, [{ ...target, hostID: 'host-a', action: 'fork' }]);
  await focusAttention(target, io);
  assert.equal(opened.length, 1, 'a plain click only locates');
  const { io: closed } = fakeIO({ focusTerminal: () => false, openFork: (run) => opened.push(run) });
  await assert.rejects(focusAttention({ ...target, action: 'fork' }, closed), /已关闭/);
  assert.equal(opened.length, 1);
});

// FT47-03: the grouped error notice names a view, not a run.
test('an errors-view target opens the overview on the failed Agents only', async () => {
  const opened = [];
  const { io, calls } = fakeIO({ openOverview: (o) => { opened.push(o); return true; } });
  assert.equal(await focusAttention({ ws: '', run: '', terminal: '', view: 'errors' }, io), true);
  assert.deepEqual(opened, [{ only: 'error' }]);
  assert.deepEqual(calls, []);
});

test('FT74-01: grouped exits open the overview on ended Agents; a lost run opens its workspace\'s session library', async () => {
  const views = [];
  const { io, calls } = fakeIO({ openOverview: (o) => { views.push(o); return true; }, openSessions: () => { calls.push(['sessions']); } });
  assert.equal(await focusAttention({ view: 'exited' }, io), true);
  assert.deepEqual(views, [{ only: 'exited' }]);
  assert.equal(await focusAttention({ view: 'sessions', ws: 'other-ws', run: 'r', terminal: '' }, io), true);
  assert.deepEqual(calls, [['workspace', 'other-ws'], ['sessions']]);
  const stuck = fakeIO({ stillFocused: () => false, openSessions: () => { throw new Error('opened'); } });
  assert.equal(await focusAttention({ view: 'sessions', ws: 'other-ws' }, stuck.io), false);
});

test('FT56-03: a race notice opens its comparison in its workspace, never a terminal', async () => {
  const { io, calls } = fakeIO();
  assert.equal(await focusAttention({ ws: 'other-ws', run: '', terminal: '', race: 'race-1' }, io), true);
  assert.deepEqual(calls, [['workspace', 'other-ws'], ['race', 'race-1']]);
  const { io: here, calls: hereCalls } = fakeIO(); // no workspace named: the current one
  await focusAttention({ ws: '', run: '', terminal: '', race: 'race-2' }, here);
  assert.deepEqual(hereCalls, [['race', 'race-2']]);
  const { io: moved, calls: movedCalls } = fakeIO({ stillFocused: () => false });
  assert.equal(await focusAttention({ ws: 'other-ws', race: 'race-1' }, moved), false);
  assert.equal(movedCalls.some(([op]) => op === 'race'), false);
});

test('a background job target attaches in its workspace and never reads an Argo run', async () => {
  const run = 'background:["Claude Code","ask1"]';
  const bg = { ws: 'other-ws', run, terminal: run };
  const { io, calls } = fakeIO({ attachBackground: async (body) => { calls.push(['attach', body]); return true; } });
  assert.equal(await focusAttention(bg, io), true);
  assert.deepEqual(calls, [['workspace', 'other-ws'], ['attach', { ws: 'other-ws', profile: 'Claude Code', id: 'ask1' }]]);
  for (const bad of ['background:nope', 'background:["only"]', 'background:[1,"x"]']) {
    const { io: io2, calls: c2 } = fakeIO({ attachBackground: async () => assert.fail('attached a malformed target') });
    await assert.rejects(focusAttention({ ...bg, run: bad }, io2), /信息不完整/);
    assert.deepEqual(c2, []);
  }
  const { io: switched } = fakeIO({ stillFocused: () => false, attachBackground: async () => assert.fail('attached after a switch') });
  assert.equal(await focusAttention(bg, switched), false);
  const { io: late } = fakeIO({ attachBackground: async () => false });
  await assert.rejects(focusAttention(bg, late), /工作区已切换/);
});

test('a debate target switches workspace and focuses its terminal without querying io.agent', async () => {
  const debate = { ws: 'other-ws', run: 'debate:d-42', terminal: 'term-author' };
  const { io, calls } = fakeIO({ agent: async () => assert.fail('debate target must never query io.agent') });
  assert.equal(await focusAttention(debate, io), true);
  assert.deepEqual(calls, [['workspace', 'other-ws'], ['focus', 'term-author']]);

  // Terminal omitted or empty: still switches workspace and succeeds without focusing a terminal.
  for (const noTerm of [{ ws: 'other-ws', run: 'debate:d-42', terminal: '' }, { ws: 'other-ws', run: 'debate:d-42' }]) {
    const { io: ioNoTerm, calls: cNoTerm } = fakeIO({
      agent: async () => assert.fail('debate target must never query io.agent'),
      focusTerminal: () => assert.fail('absent terminal must not call focusTerminal'),
    });
    assert.equal(await focusAttention(noTerm, ioNoTerm), true);
    assert.deepEqual(cNoTerm, [['workspace', 'other-ws']]);
  }

  // Closed author terminal reports an explicit error.
  const { io: closed } = fakeIO({
    agent: async () => assert.fail('debate target must never query io.agent'),
    focusTerminal: () => false,
  });
  await assert.rejects(focusAttention(debate, closed), /已关闭/);

  // Navigation cancelled during workspace switch stops before focusing terminal.
  const { io: moved } = fakeIO({
    agent: async () => assert.fail('debate target must never query io.agent'),
    stillFocused: () => false,
    focusTerminal: () => assert.fail('cancelled debate must not focus terminal'),
  });
  assert.equal(await focusAttention(debate, moved), false);

  // Malformed debate targets reject cleanly.
  for (const bad of [{ ws: '', run: 'debate:d-42', terminal: 't1' }, { ws: 'other-ws', run: 'debate:', terminal: 't1' }]) {
    const { io: badIO } = fakeIO({ agent: async () => assert.fail('malformed debate must not query io.agent') });
    await assert.rejects(focusAttention(bad, badIO), /信息不完整/);
  }
});

// D81: the page's queue for one host is the shell's cross-host queue (LoomKit
// AttentionQueue) restricted to that host; both read the same fixture.
const Q = JSON.parse(fs.readFileSync(new URL('../../../mac/Tests/LoomKitTests/Fixtures/attention-queue.json', import.meta.url), 'utf8'));
const NOW = Date.parse(Q.now);
const card = (x) => ({ run: x.run, ws: x.ws, terminal: x.terminal, state: x.state, stateStartedAt: x.at, unread: !!x.unread, ...(x.stuck ? { stuck: { suspected: true } } : {}), ...(x.asking ? { endsAsking: x.asking } : {}) });
function hostQueue(host) {
  const byWs = new Map(Q.workspaces[host].map((ws) => [ws, Q.agents.filter((x) => x.host === host && x.ws === ws).map(card)]));
  return attentionQueue(byWs, Q.workspaces[host].map((id) => ({ id })), NOW);
}

test('queue: waiting > error > stuck > done-unread, longest-waiting first, per host as in the shared fixture', () => {
  for (const host of Q.hosts) {
    const want = Q.order.filter((run) => Q.agents.find((x) => x.run === run).host === host);
    assert.deepEqual(hostQueue(host).map((a) => a.run), want, host);
  }
});

test('cursor: anchor on the focused Agent, else the last jump; wrap; restart when both left', () => {
  const q = hostQueue('A'); // w4 w1 w3 e1 s1
  for (const [current, last, want] of [
    [null, null, 'w4'], [null, 'w4', 'w1'], [null, 's1', 'w4'],
    ['e1', 'w1', 's1'], ['s2', 'w3', 'e1'], ['gone', 'gone-too', 'w4'],
  ]) assert.equal(nextInQueue(q, { current, last }).run, want, `${current}/${last}`);
  assert.equal(nextInQueue([], { last: 'w1' }), null);
});

// FT62-04: 「回到刚才」 returns to where a walk of questions began.
test('origin: the first place of a jump chain; a jump from elsewhere starts a new chain', () => {
  const A = { ws: 'A', ctx: 'c', terminal: 'ta' }, j1 = { ws: 'B', terminal: 'tb' }, j2 = { ws: 'C', terminal: 'tc' };
  const o1 = jumpOrigin(null, A, null);
  assert.deepEqual(o1, A);
  assert.deepEqual(jumpOrigin(o1, { ws: 'B', ctx: 'x', terminal: 'tb' }, j1), A, 'still on the last jump: keep the start');
  assert.deepEqual(jumpOrigin(A, { ws: 'D', ctx: 'y', terminal: 'td' }, j2), { ws: 'D', ctx: 'y', terminal: 'td' }, 'moved elsewhere: new start');
  assert.equal(jumpOrigin(null, { ws: null, terminal: null }, null), null);
});

test('handled notice: only while still on the answered terminal; next count, app return or none; back only to another place', () => {
  const target = { ws: 'B', terminal: 'tb' }, here = { ws: 'B', terminal: 'tb' }, origin = { ws: 'A', terminal: 'ta' };
  const n = (o) => handledNotice({ target, here, origin, nextKey: '⌃⌘J', ...o });
  assert.deepEqual(n({ remaining: 2 }), { text: '已处理 · ⌃⌘J 下一个（还剩 2）', back: origin });
  assert.equal(n({ app: '飞书' }).text, '已处理 · 都处理完了，⌃⌥Space 回到「飞书」');
  assert.equal(n({}).text, '已处理 · 没有其他等你处理的 Agent');
  assert.equal(n({ here: { ws: 'B', terminal: 'other' } }), null, 'the user moved on: say nothing');
  assert.equal(n({ origin: { ws: 'B', terminal: 'tb' } }).back, null, 'no way back to the same place');
});
