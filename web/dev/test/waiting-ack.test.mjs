import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { acknowledgeWaiting, attention, isNeedsYou, uiStatus } from '../../js/agentstate.js';
import { attentionCounts, stateBucket } from '../../js/overview-model.js';
import { hostAgentSummary } from '../../js/statusbar-agents-model.js';
import { attentionQueue } from '../../js/attention.js';
import { agentRows, agentWaiting, agentDisplayStatus } from '../../js/sidebar-model.js';
import { unmanagedAgents } from '../../js/manual-agents.js';
import { HostScopedMap } from '../../js/host-client.js';
import { waitingSeenReceipt } from '../../js/waiting-seen-reads.js';

const question = (ids = ['q1']) => ({ run: 'r', terminal: 't', ws: 'w', state: 'waiting', unread: true, attention: 5,
  stateStartedAt: '2026-11-13T03:00:00Z', waitingIDs: [...ids], ask: { questionID: ids[0], text: 'Same question?', unread: true } });

test('viewing stops reminders while retaining waiting status and the question', () => {
  const card = question();
  acknowledgeWaiting(card, ['q1']);
  assert.equal(isNeedsYou(card), false);
  assert.equal(attention(card), 0);
  assert.equal(uiStatus(card), 'waiting');
  assert.equal(stateBucket(card), 'waiting');
  assert.equal(card.ask.text, 'Same question?');
  assert.equal(attentionCounts([card]).waiting, 0);
  assert.deepEqual(attentionQueue(new Map([['w', [card]]])), []);
  assert.equal(agentRows('w', [card])[0].attention, 0);
});

test('an exact reply leaves another member and a new same-time question reminding', () => {
  const card = question(['q1', 'member-q2']);
  acknowledgeWaiting(card, ['q1']);
  assert.deepEqual(card.waitingIDs, ['member-q2']);
  assert.equal(isNeedsYou(card), true);
  assert.equal(attentionCounts([card]).waiting, 1);
  const next = { ...question(['q3']), stateStartedAt: card.stateStartedAt };
  acknowledgeWaiting(next, ['q1']);
  assert.equal(next.unread, true);
  assert.deepEqual(next.waitingIDs, ['q3']);
  assert.equal(next.ask.text, card.ask.text);
});

test('hand-started CLIs share live-region, queue and sidebar acknowledgement', () => {
  const info = { id: 'manual', ws: 'w', alive: true, unmanaged: { ...question(['manual-q1']), engine: 'codex', stateAt: '2026-11-13T03:00:00Z' } };
  const terms = new Map([[info.id, info]]);
  assert.equal(isNeedsYou(hostAgentSummary(new Map(), terms).manual[0]), true);
  acknowledgeWaiting(info.unmanaged, ['manual-q1']);
  assert.equal(isNeedsYou(hostAgentSummary(new Map(), terms).manual[0]), false);
  assert.deepEqual(attentionQueue(new Map(), [], Date.now(), terms), []);
  assert.equal(agentRows('w', [], [info])[0].attention, 0);
  assert.equal(info.unmanaged.state, 'waiting');
  const managed = question(['managed-q']);
  const agents = () => [managed, ...unmanagedAgents(terms)];
  assert.equal(agents().filter(agentWaiting).length, 1);
  acknowledgeWaiting(managed, ['managed-q']);
  assert.equal(agents().filter(agentWaiting).length, 0, 'workspace/project counts omit viewed managed and manual questions');
  assert.deepEqual(agents().map(agentDisplayStatus), ['waiting', 'waiting']);
});

test('read and reply updates stay on their source host through a focus switch', async () => {
  let host = 'A', resolve;
  const pending = new Promise((r) => { resolve = r; });
  const requests = [], events = [];
  const terminals = new Map();
  const app = { agents: new HostScopedMap(() => host), agentsByWs: new HostScopedMap(() => host), terms: new Map() };
  for (const h of ['A', 'B']) {
    app.agents.bound(h).set('r', question(['q1', 'q2']));
    app.agentsByWs.bound(h).set('w', [question(['q1', 'q2'])]);
    terminals.set(h, new Map([['t', { id: 't', agent: question(['q1', 'q2']) }]]));
  }
  app.terms = terminals.get('A');
  const source = fs.readFileSync(new URL('../../js/agent-seen.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const seen = vm.runInNewContext(`${source}\n({markAgentSeen, questionAnswered});`, { app, acknowledgeWaiting, waitingSeenReceipt, activeHostID: () => host,
    bus: { emit: (...args) => events.push(args) }, apiFor: (h) => ({ agentSeen: (run, ids) => { requests.push([h, run, [...ids]]); return pending; } }) });
  const first = seen.markAgentSeen(app.agents.bound('A').get('r'), 'A');
  host = 'B';
  app.terms = terminals.get('B');
  resolve({ unread: false, waitingIDs: [] });
  await first;
  assert.deepEqual(requests, [['A', 'r', ['q1', 'q2']]]);
  for (const a of [app.agents.bound('A').get('r'), ...app.agentsByWs.bound('A').get('w'), terminals.get('A').get('t').agent]) assert.equal(a.unread, false);
  assert.equal(app.agents.get('r').unread, true);
  seen.questionAnswered('r', { status: 'sent', id: 'q1' }, 'B');
  assert.deepEqual(app.agents.get('r').waitingIDs, ['q2']);
  assert.equal(app.agents.get('r').unread, true);
  assert.ok(events.some(([name]) => name === 'agents'), 'summary refreshes immediately');
});
