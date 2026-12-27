import { beginNavigation } from '../../js/navigation.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';
import { resourceKey } from '../../js/host-client.js';
import { focusAttention } from '../../js/attention.js';
import { stateOf, stateLabel } from '../../js/external-sessions-model.js';

function page() {
  const p = pageEvents([{ file: 'external-sessions-feed.js', names: ['externalSessionFeed', 'externalRows'] }], { globals: { resourceKey } });
  const seen = [];
  const feed = p.externalSessionFeed({ client: { hostID: 'self' }, ws: 'w1', onData: (v) => seen.push(v) });
  return { ...p, seen, feed };
}

test('external feed is dormant until expanded; close unsubscribes and drops stale data', () => {
  const p = page();
  assert.equal(p.sockets.length, 0);
  p.advance(60000);
  assert.equal(p.sockets.length, 0, 'no polling timer opens a subscription');
  p.feed.open(); p.sock().up(); p.feed.open();
  assert.equal(p.subscribes().length, 1);
  assert.equal(p.subscribes()[0].src, 'external');
  assert.equal(p.subscribes()[0].ws, 'w1');
  const sub = p.subOf('external', 'w1');
  p.frame('external', 'w1', { sessions: [{ id: 's1' }] });
  assert.equal(p.seen.length, 1);
  p.feed.close();
  assert.equal(p.sock().sent.at(-1).type, 'unsubscribe');
  p.frame('external', 'w1', { sessions: [{ id: 'late' }] }, sub);
  assert.equal(p.seen.length, 1);
  p.advance(60000);
  assert.equal(p.subscribes().length, 1, 'a collapsed view stays unsubscribed');
  p.feed.open();
  p.frame('external', 'w1', { sessions: [{ id: 'old' }] }, sub);
  assert.equal(p.seen.length, 1, 'a replaced subscription cannot redraw');
  p.frame('external', 'w1', { sessions: [{ id: 'fresh' }] });
  assert.equal(p.seen.at(-1).sessions[0].id, 'fresh');
});

test('external rows include host, engine, and optional source in their identity', () => {
  const p = page();
  const snapshot = {
    sessions: [
      { engine: 'claude', id: 'same' },
      { engine: 'codex', id: 'same' },
      { engine: 'claude', id: 'dup', source: '/home/a/.claude/s1.jsonl' },
      { engine: 'claude', id: 'dup', source: '/home/b/.claude/s1.jsonl' },
    ],
  };
  const a = p.externalRows(snapshot, 'host-a'), b = p.externalRows(snapshot, 'host-b');
  assert.equal(new Set([...a, ...b].map((r) => r.key)).size, 8);
  assert.equal(a[0].hostID, 'host-a');
  assert.equal(a[0].key, resourceKey('host-a', 'external', JSON.stringify(['claude', 'same'])));
  assert.notEqual(a[2].key, a[3].key, 'multi-home sessions with distinct source get distinct keys');
});

test('external waiting notification opens only the read-only session view', async () => {
  const log = [];
  const run = 'external:["claude","session-1"]';
  const opened = await focusAttention({ ws: 'w1', run, terminal: run }, {
    beginNavigation,
    switchWorkspace: async (ws) => log.push(['workspace', ws]),
    focusRef: () => ({ hostID: 'host-a', wsID: 'w1' }),
    stillFocused: (ref) => ref.hostID === 'host-a' && ref.wsID === 'w1',
    openExternalSession: (s) => { log.push(['transcript', s.engine, s.id]); return true; },
    agent: () => assert.fail('external identities are not managed run ids'),
    focusTerminal: () => assert.fail('reading a transcript does not attach a terminal'),
  });
  assert.equal(opened, true);
  assert.deepEqual(log, [['workspace', 'w1'], ['transcript', 'claude', 'session-1']]);
});

test('external state requires a reported busy/shell status before counting work', () => {
  const p = { stateOf, stateLabel };
  const rows = [
    [{ engine: 'codex', live: true }, 'unknown', '状态未知'],
    [{ engine: 'codex', live: true, status: '' }, 'unknown', '状态未知'],
    [{ engine: 'claude', live: true }, 'unknown', '状态未知'],
    [{ engine: 'claude', live: true, status: 'idle' }, 'idle', '空闲'],
    [{ engine: 'claude', live: true, status: 'waiting' }, 'waiting', '等你回答'],
    [{ engine: 'claude', live: true, status: 'busy' }, 'working', '运行中'],
    [{ engine: 'claude', live: true, status: 'shell' }, 'working', '后台任务中'],
    [{ engine: 'codex', live: false }, 'exited', '已退出'],
    [{ engine: 'claude', live: false, endedError: '异常结束：503' }, 'error', '异常结束：503'],
    [{ engine: 'claude', live: true, status: 'busy', turnState: 'done' }, 'working', '运行中'],
    [{ engine: 'claude', live: true, status: 'waiting', turnState: 'done' }, 'waiting', '等你回答'],
    [{ engine: 'claude', live: true, status: 'shell', turnState: 'done' }, 'working', '后台任务中'],
  ];
  for (const [row, state, label] of rows) {
    assert.equal(p.stateOf(row), state, JSON.stringify(row));
    assert.equal(p.stateLabel(row), label, JSON.stringify(row));
  }
  assert.equal(rows.filter(([row]) => p.stateOf(row) === 'working').length, 4, 'unknown rows do not inflate the sidebar busy count');
});

test('external answer routing pins source identity and forwards a redacted quote', async () => {
  const { answerQuote } = await import('../../js/quote-model.js');
  let host = 'host-a', resolve;
  const app = { wsId: 'w1', ui: { ctx: 'root:/fixture' }, agents: new Map() }, calls = [], quotes = [];
  const api = { sessionAnswer: async (id, q) => { calls.push([id, q]); return { text: 'Answer token=secret-value' }; } };
  const p = pageEvents([{ file: 'agent-answer.js', names: ['readAnswer', 'forwardAnswer'] }], { globals: {
    app, api, activeHostID: () => host, answerQuote, answerable: () => false,
    chooseQuoteTarget: (q, args) => quotes.push([q, args]), toastError: () => {}, toast: () => {},
  } });
  const src = { hostID: 'host-a', ws: 'w1', session: { engine: 'codex', id: 'session-a' }, external: true, title: 'Worker A · codex · session-a' };
  await p.forwardAnswer(src);
  assert.equal(calls[0][0], 'session-a');
  assert.equal(calls[0][1].engine, 'codex');
  assert.equal(calls[0][1].external, '1');
  assert.ok(quotes[0][0].text.includes('Worker A'));
  assert.ok(!quotes[0][0].text.includes('secret-value'), 'redact before forwarding');
  api.sessionAnswer = () => new Promise((r) => { resolve = r; });
  const pending = p.readAnswer(src);
  host = 'host-b'; resolve({ text: 'old host' });
  await assert.rejects(pending, /主机或工作区已切换/);
  await p.forwardAnswer(src, { view: { text: 'must not forward' } });
  assert.equal(quotes.length, 1, 'a changed source cannot be forwarded');
});

test('external resume command pins host and only reads before copying', async () => {
  let host = 'host-a', resolve;
  const calls = [];
  const p = pageEvents([{ file: 'external-sessions.js', names: ['externalResumeCommand'] }], { globals: {
    app: { wsId: 'w1', ui: { ctx: 'root:/fixture' } }, activeHostID: () => host,
    checkAnswerSource: (s) => { if (s.hostID !== host) throw new Error('host changed'); },
    api: { sessionResumeCommand: (id, q) => { calls.push([id, q]); return new Promise((r) => { resolve = r; }); } },
  } });
  const pending = p.externalResumeCommand({ hostID: 'host-a', engine: 'codex', id: 's1' });
  host = 'host-b'; resolve({ command: 'codex resume s1' });
  await assert.rejects(pending, /host changed/);
  assert.equal(calls.length, 1);
  assert.equal(calls[0][1].external, '1');
});
