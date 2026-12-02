// Unmanaged Agent CLI merge (web/js/manual-agents.js): managed and unmanaged
// are merged by terminal id, unknown unmanaged states never become running or
// error, and dead/plain shells never count.
import test from 'node:test';
import assert from 'node:assert/strict';
import { isSupersededByUnmanaged, unmanagedAgents, deliverableAgents, targetKey, keyTerminal } from '../../js/manual-agents.js';
import { cardClock } from '../../js/overview-model.js';

const term = (id, extra = {}) => [id, { id, ws: 'w1', alive: true, ...extra }];
const terms = (...items) => new Map(items);
const managed = (run, terminal, state) => ({ run, terminal, state });

test('manual agents keep the user-pinned terminal name in shared views', () => {
  const [agent] = unmanagedAgents(terms(term('manual', {
    pinned: true, title: '自定义任务名', unmanaged: { engine: 'codex', title: '原生会话旧名' },
  })));
  assert.equal(agent.title, '自定义任务名');
});

test('only live unmanaged terminals count; plain shells do not', () => {
  const list = unmanagedAgents(terms(
    term('shell'),
    term('dead', { alive: false, unmanaged: { engine: 'codex' } }),
    term('codex', { unmanaged: { engine: 'codex', process: 'codex', cwd: '/repo' } }),
  ));
  assert.deepEqual(list.map((a) => a.terminal), ['codex']);
  assert.equal(list[0].engine, 'codex');
  assert.equal(list[0].cwd, '/repo');
  assert.equal(list[0].state, 'unknown');
});

test('a terminal already owned by a managed card is never counted twice', () => {
  const list = unmanagedAgents(terms(
    term('t1', { unmanaged: { engine: 'claude' } }),
    term('t2', { unmanaged: { engine: 'codex' } }),
  ), [managed('r1', 't1', 'working')]);
  assert.deepEqual(list.map((a) => a.terminal), ['t2']);
});

test('two CLIs in the same cwd stay separate by terminal id', () => {
  const list = unmanagedAgents(terms(
    term('t1', { unmanaged: { engine: 'codex', cwd: '/repo', session: { engine: 'codex', id: 'a', binding: 'process-fd' } } }),
    term('t2', { unmanaged: { engine: 'codex', cwd: '/repo', session: { engine: 'codex', id: 'b', binding: 'process-fd' } } }),
  ));
  assert.equal(list.length, 2);
  assert.deepEqual(list.map((a) => a.session.id), ['a', 'b']);
});

test('generic terminal states count as working and waiting', () => {
  const list = unmanagedAgents(terms(
    term('t1', { unmanaged: { engine: 'other', name: 'OpenCode', state: 'working', stateText: '运行中', attention: 1 } }),
    term('t2', { unmanaged: { engine: 'claude', name: '', state: 'waiting', stateText: '等你回答', attention: 5 } }),
    term('t3', { unmanaged: { engine: 'other', state: 'done', stateText: '空闲' } }),
  ));
  assert.deepEqual(list.map((a) => [a.state, a.stateText, a.attention]), [
    ['working', '运行中', 1], ['waiting', '等你回答', 5], ['done', '空闲', 0],
  ]);
  assert.equal(list[0].name, 'OpenCode');
});

test('another workspace is never carried across a switch', () => {
  const list = unmanagedAgents(terms(
    term('a1', { ws: 'w1', unmanaged: { engine: 'codex' } }),
    term('b1', { ws: 'w2', unmanaged: { engine: 'claude' } }),
  ), [], 'w1');
  assert.deepEqual(list.map((a) => a.terminal), ['a1']);
});

test('native title/session/usage are passed through unchanged', () => {
  const usage = { context: 1234, window: 8000 };
  const list = unmanagedAgents(terms(
    term('t1', {
      cwdNow: '/now',
      unmanaged: {
        engine: 'claude', process: 'claude', title: '手动会话',
        session: { engine: 'claude', id: 'uuid', binding: 'argv-session' }, usage,
      },
    }),
  ));
  assert.equal(list[0].title, '手动会话');
  assert.equal(list[0].session.binding, 'argv-session');
  assert.equal(list[0].usage, usage);
});

// U12: every menu that picks Agents reads this one list, so a hand-started
// CLI is a target like a managed card; it is addressed by its terminal.
test('deliverableAgents: managed cards, then hand-started CLIs as run-less cards (one list for every Agent menu)', () => {
  const cards = [managed('r1', 't1', 'working'), managed('r2', 't2', 'done')];
  const list = deliverableAgents(terms(
    term('t1', { unmanaged: { engine: 'claude' } }), // owned by r1: not twice
    term('t3', { unmanaged: { engine: 'codex', name: 'trae-codex', cwd: '/repo', state: 'done', stateText: '空闲' }, title: '我的 Codex' }),
    term('sh'),
    term('t4', { alive: false, unmanaged: { engine: 'codex' } }),
  ), cards, 'w1');
  assert.deepEqual(list.map(targetKey), ['r1', 'r2', 'terminal:t3']);
  const [, , manual] = list;
  assert.equal(manual.run, '');
  assert.equal(manual.terminal, 't3');
  assert.equal(manual.profile, 'trae-codex', 'the CLI name is the card profile');
  assert.equal(manual.cwd, '/repo');
  assert.equal(manual.stateText, '空闲');
  assert.deepEqual(list.slice(0, 2), cards, 'managed cards pass through untouched');
});

test('deliverableAgents reads an iterator of cards once and keeps another workspace out', () => {
  const cards = new Map([['r1', managed('r1', 't1', 'done')]]);
  const list = deliverableAgents(terms(
    term('t1', { unmanaged: { engine: 'claude' } }),
    term('t2', { ws: 'w2', unmanaged: { engine: 'codex' } }),
    term('t3', { unmanaged: { engine: 'codex' } }),
  ), cards.values(), 'w1');
  assert.deepEqual(list.map(targetKey), ['r1', 'terminal:t3']);
  assert.deepEqual(deliverableAgents(terms(), undefined), []);
});

test('targetKey / keyTerminal: a run is its own key, a hand-started CLI is terminal:<id>', () => {
  assert.equal(targetKey({ run: 'r9', terminal: 't9' }), 'r9');
  assert.equal(targetKey({ run: '', terminal: 't9' }), 'terminal:t9');
  assert.equal(targetKey({ terminal: 't9' }), 'terminal:t9');
  assert.equal(keyTerminal('terminal:t9'), 't9');
  assert.equal(keyTerminal('r9'), '');
  assert.equal(keyTerminal(undefined), '');
});

// gaps.md 3: loomd reads a hand-started CLI's native tool results like a
// managed Agent's, so its card says 「疑似原地打转」 or 「巡视中」 in the same
// words, from the same fields.
test('a hand-started CLI carries its loop and patrol to the card clock', () => {
  const now = Date.parse('2026-11-11T05:00:00Z');
  const stuck = { suspected: true, reason: 'loop', since: '2026-11-11T04:50:00Z', action: '跑测试 ./x', failures: 6 };
  const patrol = { waits: 7, since: '2026-11-11T04:40:00Z', seconds: 1200 };
  const [a, b, c] = unmanagedAgents(terms(
    term('loop', { unmanaged: { engine: 'codex', state: 'working', stuck } }),
    term('patrol', { unmanaged: { engine: 'codex', state: 'working', patrol } }),
    term('plain', { unmanaged: { engine: 'codex', state: 'working' } }),
  ));
  assert.deepEqual(a.stuck, stuck);
  assert.deepEqual(cardClock(a, now), { stuck: true, text: '疑似原地打转 · 跑测试 ./x 失败 6 次' });
  assert.equal(b.stuck, null);
  assert.deepEqual(cardClock(b, now), { stuck: false, text: '巡视中 · 第 7 次等待 · 已 20 分' });
  assert.equal(c.stuck, null);
  assert.equal(c.patrol, null);
});

test('superseded released managed cards yield to live unmanaged CLIs without duplicates (Map and Array inputs)', () => {
  const liveTerm = { id: 't1', ws: 'w1', alive: true, unmanaged: { engine: 'claude', name: 'Claude Code', state: 'working', stateText: '运行中' } };
  const idleShell = { id: 't2', ws: 'w1', alive: true };
  const deadTerm = { id: 't3', ws: 'w1', alive: false, unmanaged: { engine: 'claude' } };
  const activeManagedTerm = { id: 't4', ws: 'w1', alive: true, agent: { run: 'r4' }, unmanaged: { engine: 'claude' } };

  for (const variant of [
    { run: 'r1', terminal: 't1', state: 'done', released: true },
    { run: 'r1', terminal: 't1', state: 'done', endReason: 'exit' },
    { run: 'r1', terminal: 't1', state: 'done', exitCode: 0 },
  ]) {
    assert.equal(isSupersededByUnmanaged(variant, liveTerm), true);
    assert.equal(isSupersededByUnmanaged(variant, idleShell), false);
    assert.equal(isSupersededByUnmanaged(variant, deadTerm), false);
    assert.equal(isSupersededByUnmanaged(variant, activeManagedTerm), false);

    const activeCard = managed('r-active', 't-active', 'working');
    const idleCard = { run: 'r2', terminal: 't2', state: 'done', released: true };
    const cards = [variant, activeCard, idleCard];
    const termArray = [liveTerm, idleShell, deadTerm, { id: 't-active', ws: 'w1', alive: true, unmanaged: { engine: 'codex' } }];
    const termMap = new Map(termArray.map((t) => [t.id, t]));

    for (const input of [termMap, termArray]) {
      const manual = unmanagedAgents(input, cards, 'w1');
      assert.deepEqual(manual.map((a) => a.terminal), ['t1']);
      const delivered = deliverableAgents(input, cards, 'w1');
      assert.deepEqual(delivered.map(targetKey), ['r-active', 'r2', 'terminal:t1']);
      assert.equal(delivered.filter((a) => a.terminal === 't1').length, 1, 'superseded terminal must not appear twice');
    }
  }
  assert.equal(isSupersededByUnmanaged(managed('r1', 't1', 'working'), liveTerm), false, 'active managed card still wins');
});
