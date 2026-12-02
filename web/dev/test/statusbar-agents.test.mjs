// The status bar retains host-scoped live announcements and the capacity
// item's attention target after removal of its visible all-project counts.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { agentSummary, hostAgentSummary } from '../../js/statusbar-agents-model.js';
import { HostScopedMap } from '../../js/host-client.js';
import { setAskingCounts } from '../../js/agentstate.js';
import { createAnnouncer } from '../../js/announce-model.js';

const now = Date.UTC(2026, 10, 6, 9, 0);
const ago = (min) => new Date(now - min * 60000).toISOString();
const card = (run, state, extra = {}) => ({ run, title: run, state, stateStartedAt: ago(1), ...extra });
test('the capacity item lands on the Agent needing attention most', () => {
  const cards = [
    card('idle', 'done'),
    card('work', 'working', { title: '跑单测' }),
    card('seen', 'done', { unread: true, title: '改文档' }),
    card('stuck', 'working', { stuck: { suspected: true, reason: 'loop' }, title: '修构建' }),
    card('fail', 'error', { title: '发布' }),
    card('ask', 'waiting', { title: '选方案' }),
  ];
  const manual = [{ terminal: 't1', engine: 'codex', title: '', name: '', state: 'unknown', stateText: '未托管，状态未知' }];
  const s = agentSummary(cards, manual, now);
  assert.equal(s.top, 'ask');
  assert.equal(agentSummary([card('w', 'working')], [], now).top, 'w');
  assert.equal(agentSummary([], manual, now).top, 'unmanaged:t1');
  assert.equal(agentSummary([], [], now).top, null);
});

test('a hand-started Agent waiting for input outranks a managed idle Agent', () => {
  const s = agentSummary([card('idle', 'done')], [{ terminal: 'manual', title: '手动 Codex', state: 'waiting', stateText: '等你回答', attention: 5 }], now);
  assert.equal(s.top, 'unmanaged:manual');
});

test('equal attention keeps the existing landing target', () => {
  const cards = Array.from({ length: 15 }, (_, i) => card('r' + i, 'working'));
  const s = agentSummary(cards, [], now);
  assert.equal(s.top, 'r0');
});

test('host summary spans every workspace and deduplicates managed/manual terminals', () => {
  const working = card('build-api', 'working', { ws: 'api', terminal: 'managed' });
  const done = card('review-web', 'done', { ws: 'web', unread: true });
  const byWs = new Map([['api', [working]], ['web', [done]], ['empty', []]]);
  const cli = (id, ws, state, alive = true) => ({ id, ws, alive, unmanaged: { engine: 'codex', state } });
  const s = hostAgentSummary(byWs, [
    cli('managed', 'api', 'working'), // the managed card owns its terminal
    cli('manual', 'web', 'waiting'),
    cli('unknown', 'third-workspace', 'unknown'),
    cli('ended', 'web', 'working', false),
    { id: 'shell', ws: 'empty', alive: true },
  ], now);
  assert.deepEqual(s.cards, [working, done]);
  assert.deepEqual(s.manual.map((a) => a.terminal), ['manual', 'unknown']);
  assert.equal(s.top, 'unmanaged:manual');
  assert.equal(byWs.get('api')[0], working, 'the shared card remains the live object');
  assert.deepEqual(hostAgentSummary(new Map(), [], now), { cards: [], manual: [], top: null });
});

test('host-scoped caches isolate equal workspace, run and terminal ids when focus moves', () => {
  let host = 'a';
  const byWs = new HostScopedMap(() => host);
  const terminals = new HostScopedMap(() => host);
  byWs.set('same-workspace', [card('same-run', 'working', { terminal: 'same-terminal' })]);
  terminals.set('all', [{ id: 'manual', alive: true, unmanaged: { engine: 'codex', state: 'waiting' } }]);
  host = 'b';
  assert.deepEqual(hostAgentSummary(byWs, terminals.get('all'), now), { cards: [], manual: [], top: null });
  byWs.set('same-workspace', [card('same-run', 'error', { terminal: 'same-terminal' })]);
  terminals.set('all', [{ id: 'same-terminal', alive: true, unmanaged: { engine: 'codex', state: 'working' } }]);
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).top, 'same-run');
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).manual.length, 0);
  host = 'a';
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).top, 'unmanaged:manual');
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).cards[0].state, 'working');
});

test('completed questions share the existing waiting rule, including its user switch', () => {
  const asking = card('question', 'done', { unread: true, endsAsking: '继续吗？' });
  const failed = card('failed', 'error');
  assert.equal(agentSummary([failed, asking], [], now).top, 'question');
  try {
    setAskingCounts(false);
    assert.equal(agentSummary([failed, asking], [], now).top, 'failed');
  } finally { setAskingCounts(true); }
  assert.equal(agentSummary([failed, { ...asking, interrupted: true }], [], now).top, 'failed');
  assert.equal(agentSummary([failed, { ...asking, unread: false }], [], now).top, 'failed');
});

test('host-wide managed and manual transitions remain available for live announcements', () => {
  const working = card('build', 'working', { ws: 'background' });
  const terminals = [{ id: 'manual', alive: true, unmanaged: { engine: 'codex', state: 'working' } }];
  const byWs = new Map([['background', [working]]]);
  const announce = createAnnouncer();
  const snapshot = () => {
    const { cards, manual } = hostAgentSummary(byWs, terminals, now);
    return { conn: 'ok', agents: [
      ...cards.map((a) => ({ key: a.run, name: a.title, state: a.state })),
      ...manual.map((a) => ({ key: a.terminal, name: a.engine, state: a.state })),
    ] };
  };
  assert.deepEqual(announce(snapshot(), now), []);
  working.state = 'done';
  terminals[0].unmanaged.state = 'waiting';
  assert.deepEqual(announce(snapshot(), now + 1), ['build 完成', 'codex 等你回答']);
});

test('host summary drops superseded released/exited managed cards when a live unmanaged CLI takes the terminal', () => {
  for (const marker of [{ released: true }, { endReason: 'exit' }, { exitCode: 0 }]) {
    const superseded = card('old-run', 'error', { ws: 'api', terminal: 't-shared', ...marker });
    const active = card('live-run', 'working', { ws: 'api', terminal: 't-active' });
    const byWs = new Map([['api', [superseded, active]]]);
    const terminals = [
      { id: 't-shared', ws: 'api', alive: true, unmanaged: { engine: 'claude', state: 'waiting', attention: 5 } },
      { id: 't-active', ws: 'api', alive: true, unmanaged: { engine: 'codex', state: 'waiting', attention: 5 } },
    ];
    const s = hostAgentSummary(byWs, terminals, now);
    assert.deepEqual(s.cards.map((a) => a.run), ['live-run'], JSON.stringify(marker));
    assert.deepEqual(s.manual.map((a) => a.terminal), ['t-shared'], JSON.stringify(marker));
    assert.equal(s.top, 'unmanaged:t-shared');
  }
});
