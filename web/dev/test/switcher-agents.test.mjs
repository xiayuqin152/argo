// node --test web/dev/test/ — UX-C02: ⌘K finds Agents and plain terminals
// (switcher-agents.js), grouped by workspace (the current one first), with
// their status; `rank` is where OR-026's attention order plugs in.
import test from 'node:test';
import assert from 'node:assert/strict';
import { switcherAgentRows, attentionRank, recentTerminalRows } from '../../js/switcher-agents.js';

const ws = [{ id: 'w1', name: 'alpha' }, { id: 'w2', name: 'beta' }];
const agentsByWs = new Map([
  ['w1', [{ run: 'r1', terminal: 't1', title: '账单改成分', profile: 'claude', engine: 'claude', state: 'idle', context: 'root:/a', created: '2026-11-06T01:00:00Z' }]],
  ['w2', [{ run: 'r2', terminal: 't2', title: '修账单测试', profile: 'codex', engine: 'codex', state: 'waiting', context: 'root:/b', created: '2026-11-06T02:00:00Z', stateStartedAt: '2026-11-06T03:00:00Z' }]],
]);
const terminals = [
  { id: 't1', ws: 'w1', alive: true, agent: { run: 'r1' } },
  { id: 't2', ws: 'w2', alive: true, agent: { run: 'r2' } },
  { id: 't3', ws: 'w1', alive: true, title: 'go test 账单', cwd: '/a', context: 'root:/a' },
  { id: 't4', ws: 'w2', alive: false, title: '账单 旧终端', context: 'root:/b' },
  { id: 't5', ws: 'w2', alive: true, title: 'claude', unmanaged: { engine: 'claude', name: 'Claude', state: 'working' }, context: 'root:/b' },
];
const rows = (q, extra = {}) => switcherAgentRows({ q, workspaces: ws, wsId: 'w2', agentsByWs, terminals, ...extra });

test('no query lists nothing: browsing ⌘K stays the context list', () => {
  assert.deepEqual(rows(''), []);
});

test('matches Agents and live plain terminals by title, grouped with the current workspace first', () => {
  const r = rows('账单');
  assert.deepEqual(r.map((x) => [x.group, x.kind, x.terminal]), [['beta', 'agent', 't2'], ['alpha', 'agent', 't1'], ['alpha', 'terminal', 't3']]);
  assert.equal(r[0].status, 'waiting');
  assert.ok(r[0].pos.length > 0, 'title highlight positions');
  assert.equal(r[2].status, null, 'a plain shell has no Agent status');
  assert.ok(!r.some((x) => x.terminal === 't4'), 'an exited terminal is not offered');
});

test('an Agent is also found by its CLI name, a hand-started CLI is an Agent row', () => {
  assert.deepEqual(rows('codex').map((x) => x.terminal), ['t2']);
  const c = rows('Claude');
  assert.deepEqual(c.map((x) => [x.terminal, x.kind]), [['t5', 'agent'], ['t1', 'agent']]);
  assert.equal(c[0].status, 'working');
});

test('matches existing state text, state values and exact run or terminal IDs case-insensitively', () => {
  for (const query of ['working', 'WORKING']) assert.deepEqual(rows(query).map((x) => x.terminal), ['t5'], query);
  const managed = new Map(agentsByWs);
  managed.set('w2', [...managed.get('w2'), { run: 'r6', terminal: 't6', title: '独立 worker', profile: 'codex', engine: 'codex', state: 'working', context: 'root:/b' }]);
  const managedRows = (q) => switcherAgentRows({ q, workspaces: ws, wsId: 'w2', agentsByWs: managed, terminals });
  assert.deepEqual(managedRows('运行中').map((x) => x.terminal), ['t6']);
  for (const query of ['r2', 'R2']) assert.deepEqual(rows(query).map((x) => x.terminal), ['t2'], query);
  for (const query of ['t3', 'T3']) assert.deepEqual(rows(query).map((x) => x.terminal), ['t3'], query);
  assert.deepEqual(rows('missing-run-or-terminal'), []);

  const sameTitle = new Map(agentsByWs);
  sameTitle.set('w1', [
    { run: 'alpha-run', terminal: 't1', title: 'same title', profile: 'codex', engine: 'codex', state: 'working', context: 'root:/a' },
    { run: 'beta-run', terminal: 't6', title: 'same title', profile: 'codex', engine: 'codex', state: 'working', context: 'root:/a' },
  ]);
  const lookup = (q) => switcherAgentRows({ q, workspaces: ws, wsId: 'w2', agentsByWs: sameTitle, terminals });
  assert.deepEqual(lookup('alpha-run').map((x) => x.terminal), ['t1']);
  assert.deepEqual(lookup('beta-run').map((x) => x.terminal), ['t6']);
  assert.deepEqual(rows('账单').map((x) => x.terminal), ['t2', 't1', 't3'], 'ordinary title matching stays unchanged');
});

test('rank orders each workspace group (OR-026 joint point) and limit caps the list', () => {
  const reversed = rows('账单', { rank: (list) => [...list].reverse() });
  assert.deepEqual(reversed.map((x) => x.terminal), ['t2', 't3', 't1']);
  assert.equal(rows('账单', { limit: 2 }).length, 2);
});

// OR-026 is on the line now: inside a workspace group the Agents that need
// the user come in ⌃⌘J's order (attentionQueue), the rest keep theirs.
test('attentionRank puts queued Agents first in queue order, others unchanged', () => {
  const rank = attentionRank([{ run: 'r3' }, { run: 'r1' }]);
  const rows = [{ run: 'r1' }, { run: 'r2' }, { run: '' , terminal: 't9' }, { run: 'r3' }];
  assert.deepEqual(rank(rows).map((r) => r.run || r.terminal), ['r3', 'r1', 'r2', 't9']);
  assert.deepEqual(attentionRank([])(rows), rows);
});

const recentRows = (extra = {}) => recentTerminalRows({ hostID: 'alpha', workspaces: ws, agentsByWs,
  terminals: terminals.map((t) => ({ ...t, hostID: 'alpha' })),
  recent: ['t3', 't2', 't1', 't5'].map((id) => ({ hostID: 'alpha', id, ws: ['t2', 't5'].includes(id) ? 'w2' : 'w1', ctx: 'old-context' })), ...extra });

test('recent rows keep focus order across workspaces and join managed/manual metadata once each', () => {
  const rows = recentRows();
  assert.deepEqual(rows.map((r) => [r.terminal, r.kind, r.ws]), [
    ['t3', 'terminal', 'w1'], ['t2', 'agent', 'w2'], ['t1', 'agent', 'w1'], ['t5', 'agent', 'w2'],
  ]);
  assert.equal(rows[1].status, 'waiting');
  assert.equal(rows[0].context, 'root:/a', 'the live terminal supplies its current context');
  const duplicate = recentRows({ recent: [...['t1', 't1', 't5', 't5'].map((id) => ({ hostID: 'alpha', id, ws: id === 't1' ? 'w1' : 'w2' }))] });
  assert.deepEqual(duplicate.map((r) => r.terminal), ['t1', 't5']);
});

test('current, closed, moved, missing-workspace and foreign-host entries cannot become recent rows', () => {
  const recent = [
    { hostID: 'beta', id: 't3', ws: 'w1' },
    { hostID: 'alpha', id: 't4', ws: 'w2' },
    { hostID: 'alpha', id: 't1', ws: 'gone' },
    { hostID: 'alpha', id: 't2', ws: 'w1' },
    { hostID: 'alpha', id: 't3', ws: 'w1' },
    { hostID: 'alpha', id: 't5', ws: 'w2' },
  ];
  assert.deepEqual(recentRows({ recent, current: 't3' }).map((r) => r.terminal), ['t5']);
  assert.deepEqual(recentRows({ terminals: terminals.map((t) => ({ ...t, hostID: 'beta' })) }), [], 'same ids in foreign metadata are not joined');
  assert.deepEqual(recentRows({ workspaces: ws.map((w) => ({ ...w, hostID: 'beta' })) }), []);
});

test('recent rows are capped at six after filtering and read updated titles/statuses each time', () => {
  const live = Array.from({ length: 9 }, (_, n) => ({ id: 's' + n, ws: 'w1', hostID: 'alpha', alive: true, title: 'shell ' + n }));
  const recent = [{ hostID: 'alpha', id: 'gone', ws: 'w1' }, ...live.map((t) => ({ hostID: t.hostID, id: t.id, ws: t.ws }))];
  assert.deepEqual(recentRows({ recent, terminals: live }).map((r) => r.terminal), live.slice(0, 6).map((t) => t.id));
  const cards = new Map(agentsByWs);
  cards.set('w2', [{ ...agentsByWs.get('w2')[0], title: 'renamed agent', state: 'working' }]);
  const updated = recentRows({ agentsByWs: cards, terminals: terminals.map((t) => ({ ...t, hostID: 'alpha', ...(t.id === 't3' ? { title: 'renamed shell' } : {}) })) });
  assert.equal(updated[0].title, 'renamed shell');
  assert.equal(updated[1].title, 'renamed agent');
  assert.equal(updated[1].status, 'working');
});

test('switcher finds Agents by trusted latest task without highlighting the title', () => {
  const w = [{ id: 'w', name: '项目', hostID: 'host-a' }];
  const card = {
    run: 'r1', terminal: 't1', ws: 'w', hostID: 'host-a', title: '自定义会话',
    latestTitle: '修复 | 账单链路…', profile: 'claude', engine: 'claude', state: 'done',
    reply: '秘密回复词', created: '2026-11-06T01:00:00Z',
  };
  const terms = [{ id: 't1', ws: 'w', hostID: 'host-a', alive: true, agent: { run: 'r1' } }];
  const lookup = (q, extra = {}) => switcherAgentRows({ q, workspaces: w, wsId: 'w', agentsByWs: new Map([['w', [card]]]), terminals: terms, hostID: 'host-a', ...extra });
  const hit = lookup(' 账单链路 ');
  assert.equal(lookup(card.latestTitle)[0].run, card.run);
  assert.deepEqual(hit.map((r) => r.terminal), ['t1']);
  assert.deepEqual(hit[0].pos, [], 'a latest-task hit keeps the no-position highlight semantics');
  assert.equal(lookup('秘密回复').length, 0, 'reply text does not match');
  assert.ok(lookup('自定义')[0].pos.length > 0, 'ordinary title matching still highlights');
  const english = lookup('export billing', { agentsByWs: new Map([['w', [{ ...card, latestTitle: 'Feature | Export Billing' }]]]) });
  assert.deepEqual(english.map((r) => [r.terminal, r.pos]), [['t1', []]]);
  // Same-id card from another host never matches.
  const foreign = new Map([['w', [{ ...card, hostID: 'host-b', latestTitle: '其他主机任务' }]]]);
  assert.equal(lookup('其他主机', { agentsByWs: foreign }).length, 0);
  assert.equal(lookup('账单链路', { terminals: [{ ...terms[0], hostID: 'host-b' }] }).length, 0);
  // Old cards without latestTitle still match by title only.
  const old = new Map([['w', [{ ...card, latestTitle: undefined }]]]);
  assert.equal(lookup('自定义', { agentsByWs: old }).length, 1);
  assert.equal(lookup('账单链路', { agentsByWs: old }).length, 0);
});
