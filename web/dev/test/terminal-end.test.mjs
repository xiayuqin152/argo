import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { earlyEnd, endReason } from '../../js/end-reason-model.js';

function terminalPage({ visible = true, close = null, read = null } = {}) {
  const src = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const start = src.indexOf('export async function endTerminal('), end = src.indexOf('export function closeTerminal(', start);
  assert.ok(start >= 0 && end > start);
  const info = { id: 't-failed', ws: 'w1', alive: false, agent: { run: 'failed' } };
  const card = { run: 'failed', terminal: 't-failed', ws: 'w1', state: 'done', fork: { run: 'source' }, earlyEnd: { seconds: 0 }, endReason: 'exit', exitCode: 0 };
  const pane = { id: info.id, hostID: 'host-a', ws: 'w1', agent: { run: 'failed' }, info: { alive: true } };
  const table = new Map(visible ? [['terminal:t-failed', pane]] : []), calls = [];
  class ApiError extends Error { constructor(status) { super(String(status)); this.status = status; } }
  const page = {
    host: 'host-a', ws: 'w1', earlyEnd, endReason, ApiError,
    activeHostID: () => page.host, termKey: (id) => 'terminal:' + id,
    focusRef: () => ({ hostID: page.host, wsID: page.ws }), stillFocused: (ref) => ref.hostID === page.host && ref.wsID === page.ws,
    paneOf: (id, host) => host === 'host-a' ? table.get('terminal:' + id) : undefined,
    panes: { get: (key) => table.get(key), has: (key) => table.has(key), bound: (host) => { assert.equal(host, 'host-a'); return table; } },
    apiFor: (host) => ({
      terminal: async (id) => { calls.push(['terminal', host, id]); await read?.('terminal'); return info; },
      agent: async (run) => { calls.push(['agent', host, run]); await read?.('agent'); return card; },
      deleteTerminal: async (id) => { calls.push(['delete', host, id]); },
    }),
    closePane: async (key, opts) => { calls.push(['close', key, opts]); await close?.(); table.delete(key); },
  };
  const endTerminal = vm.runInNewContext(src.slice(start, end).replace(/^export /gm, '') + '\nendTerminal', page);
  const expected = { hostID: 'host-a', failedFork: { run: 'failed', ws: 'w1', terminal: 't-failed' } };
  return { page, info, card, pane, table, calls, expected, endTerminal };
}
const mutations = (h) => h.calls.filter((c) => c[0] === 'close' || c[0] === 'delete');

test('retry cleanup closes only the freshly confirmed ended fork, even with cached alive pane data', async (t) => {
  await t.test('waits for the normal pane removal and skips confirmation only after the server reads', async () => {
    let finish;
    const h = terminalPage({ close: () => new Promise((resolve) => { finish = resolve; }) });
    let done = false;
    const pending = h.endTerminal('t-failed', h.expected).then((value) => { done = true; return value; });
    await new Promise(setImmediate);
    assert.equal(done, false);
    assert.deepEqual(h.calls.slice(0, 2).map((c) => c.slice(0, 2)), [['terminal', 'host-a'], ['agent', 'host-a']]);
    assert.equal(h.calls.find((c) => c[0] === 'close')?.[2]?.ask, false);
    finish();
    assert.equal(await pending, true);
    assert.equal(h.table.size, 0);
  });
  await t.test('a terminal in another workspace without a visible pane uses the same verified host', async () => {
    const h = terminalPage({ visible: false });
    h.info.ws = h.card.ws = h.expected.failedFork.ws = 'w2';
    assert.equal(await h.endTerminal('t-failed', h.expected), true);
    assert.deepEqual(mutations(h), [['delete', 'host-a', 't-failed']]);
  });
  await t.test('a released shell that has now exited is identified by its current run card', async () => {
    const h = terminalPage();
    delete h.info.agent;
    delete h.pane.agent;
    assert.equal(await h.endTerminal('t-failed', h.expected), true);
    assert.equal(h.table.size, 0);
  });
  await t.test('an early fork ending in error can also have its dead PTY removed', async () => {
    const h = terminalPage(); h.card.state = 'error'; h.card.exitCode = 3;
    assert.equal(await h.endTerminal('t-failed', h.expected), true);
  });
  const cases = [
    ['live terminal with a done historical card', (h) => { h.info.alive = true; }],
    ['terminal belongs to another run', (h) => { h.info.agent.run = 'other'; }],
    ['terminal belongs to another workspace', (h) => { h.info.ws = 'w2'; }],
    ['terminal response names another incarnation', (h) => { h.info.id = 't-new'; }],
    ['current run was restarted into another terminal', (h) => { h.card.terminal = 't-new'; }],
    ['current card belongs to another run', (h) => { h.card.run = 'other'; }],
    ['current run is working', (h) => { h.card.state = 'working'; }],
    ['current run is waiting for input', (h) => { h.card.state = 'waiting'; }],
    ['current run has no end reason', (h) => { h.card.endReason = ''; }],
    ['current run is no longer an early fork end', (h) => { delete h.card.earlyEnd; }],
    ['current run names another workspace', (h) => { h.card.ws = 'w2'; }],
    ['pane now belongs to another run', (h) => { h.pane.agent.run = 'other'; }],
    ['pane now belongs to another host', (h) => { h.pane.hostID = 'host-b'; }],
    ['pane now belongs to another workspace', (h) => { h.pane.ws = 'w2'; }],
  ];
  for (const [name, change] of cases) await t.test(name, async () => {
    const h = terminalPage(); change(h);
    assert.equal(await h.endTerminal('t-failed', h.expected), false);
    assert.deepEqual(mutations(h), [], 'new work and changed identity are retained');
    assert.equal(h.table.size, 1);
  });
  await t.test('host or workspace switches during the server read leave both pages alone', async () => {
    for (const field of ['host', 'ws']) {
      const h = terminalPage({ read: async () => { h.page[field] = 'other'; } });
      assert.equal(await h.endTerminal('t-failed', h.expected), false);
      assert.deepEqual(mutations(h), []);
    }
  });
  await t.test('a replaced pane during the read is retained', async () => {
    const h = terminalPage({ read: async () => { h.table.set('terminal:t-failed', { ...h.pane }); } });
    assert.equal(await h.endTerminal('t-failed', h.expected), false);
    assert.deepEqual(mutations(h), []);
  });
  await t.test('failed identity reads report the error without deleting', async () => {
    const h = terminalPage({ read: async () => { throw new Error('host unavailable'); } });
    await assert.rejects(h.endTerminal('t-failed', h.expected), /host unavailable/);
    assert.deepEqual(mutations(h), []);
  });
});

test('ordinary user-confirmed endTerminal keeps its existing close behavior', async () => {
  const h = terminalPage();
  h.info.alive = true;
  assert.equal(await h.endTerminal('t-failed'), true);
  assert.equal(h.calls.length, 1);
  assert.equal(h.calls[0][0], 'close');
  assert.equal(h.calls[0][2].ask, false);
});
