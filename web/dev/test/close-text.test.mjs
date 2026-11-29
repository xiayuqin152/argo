// OR-013: closing an Agent says the conversation can be resumed; only a plain
// shell keeps the 「无法恢复」 warning.
import test from 'node:test';
import assert from 'node:assert/strict';
import { closePaneText, closeTabText, atPrompt, closeNeedsConfirm, queueNote } from '../../js/close-text.js';

test('an Agent pane explains that its conversation is resumable', () => {
  const agent = closePaneText('账单排查', true);
  assert.equal(agent.title, '关闭终端？');
  assert.match(agent.body, /Agent「账单排查」还在运行/);
  assert.match(agent.body, /对话保存在会话库，可随时续接/);
  assert.doesNotMatch(agent.body, /无法恢复/);
});

test('a plain shell keeps the unrecoverable warning', () => {
  const shell = closePaneText('svc-api', false);
  assert.match(shell.body, /「svc-api」里的进程还在运行/);
  assert.match(shell.body, /无法恢复/);
  assert.doesNotMatch(shell.body, /可随时续接/);
});

test('closing a tab distinguishes all-Agent, mixed and shell-only tabs', () => {
  const agents = closeTabText('「A」、「B」', 2, 2);
  assert.equal(agents.title, '关闭标签？');
  assert.match(agents.body, /这些 Agent 进程/);
  assert.match(agents.body, /可随时续接/);
  assert.doesNotMatch(agents.body, /无法恢复/);
  const one = closeTabText('「A」', 1, 1);
  assert.match(one.body, /这个 Agent 进程/);
  const mixed = closeTabText('「A」、「shell」', 2, 1);
  assert.match(mixed.body, /Agent 的对话保存在会话库，可随时续接，普通终端无法恢复/);
  const shell = closeTabText('「shell」', 1, 0);
  assert.match(shell.body, /这个终端，无法恢复/);
  assert.doesNotMatch(shell.body, /可随时续接/);
});

// D70 / ST-08: a shell at its prompt closes without asking.
const recs = (...states) => new Map(states.map((state, i) => [i + 1, { b: { seq: i + 1, state } }]));
test('a plain shell at its prompt closes without asking', () => {
  assert.equal(closeNeedsConfirm({ alive: true, recs: recs('done', 'prompt') }), false);
  assert.equal(closeNeedsConfirm({ alive: true, recs: recs('done') }), false, 'a finished command is back at the prompt');
});
test('a running command, an Agent, a CLI or a shell without blocks still asks', () => {
  assert.equal(closeNeedsConfirm({ alive: true, recs: recs('done', 'running') }), true);
  assert.equal(closeNeedsConfirm({ alive: true, recs: new Map() }), true, 'no blocks: fish and other shells without integration');
  assert.equal(closeNeedsConfirm({ alive: true, recs: null }), true);
  assert.equal(closeNeedsConfirm({ alive: true, agent: true, recs: recs('prompt') }), true);
  assert.equal(closeNeedsConfirm({ alive: true, cli: true, recs: recs('prompt') }), true);
  assert.equal(closeNeedsConfirm({ alive: false, recs: recs('running') }), false, 'an exited terminal has nothing to end');
});
test('the newest block decides, by sequence, not by insertion order', () => {
  const m = new Map([[3, { b: { state: 'running' } }], [1, { b: { state: 'done' } }]]);
  assert.equal(atPrompt(m), false);
  m.set(4, { b: { state: 'prompt' } });
  assert.equal(atPrompt(m), true);
});

// FT16-02: closing an Agent with queued messages says they are not lost and
// names the first two; without a readable list the count alone is said.
test('queued messages are named in the close question', () => {
  for (const tc of [
    { n: 0, texts: [], want: '' },
    { n: 1, texts: ['做完跑单测'], want: '还有 1 条排队消息没送达，续接后会继续送达：「做完跑单测」。' },
    { n: 3, texts: ['引用 a.go#L1-2\n第二行', '审阅意见：' + '长'.repeat(40), '第三条'], want: `还有 3 条排队消息没送达，续接后会继续送达：「引用 a.go#L1-2 第二行」、「审阅意见：${'长'.repeat(18)}…」等。` },
    { n: 2, texts: [], want: '还有 2 条排队消息没送达，续接后会继续送达。' },
  ]) assert.equal(queueNote(tc.n, tc.texts), tc.want);
  assert.match(closePaneText('A', true, null, queueNote(1, ['x'])).body, /可随时续接。.*还有 1 条排队消息/);
  assert.match(closeTabText('「A」', 1, 1, null, queueNote(1, ['x'])).body, /还有 1 条排队消息/);
});

// FT120-02: an Agent that left commands running in the background says that
// closing ends them too, names the first ones, and the button says so.
test('closing an Agent with background commands names them and what closing does', () => {
  const one = closePaneText('账单排查', true, { count: 3, names: ['go test ./...', 'make build', 'npm run dev', 'x'] });
  assert.match(one.body, /还有 3 个后台命令在跑：go test \.\/\.\.\.、make build 等/);
  assert.match(one.body, /关闭会一起结束它们，续接也拿不回来/);
  assert.equal(one.ok, '仍然关闭');
  assert.match(closePaneText('A', true, { count: 1, names: [] }).body, /还有 1 个后台命令在跑。关闭会一起结束它/);
  assert.equal(closePaneText('A', true).ok, '结束并关闭');
  assert.equal(closePaneText('A', true, { count: 0, names: ['x'] }).ok, '结束并关闭');
  const tab = closeTabText('「A」、「B」', 2, 2, { count: 2, names: ['go test', 'make build'] });
  assert.match(tab.body, /还有 2 个后台命令在跑：go test、make build。关闭会一起结束它们/);
  assert.equal(tab.ok, '仍然关闭');
  assert.equal(closeTabText('「A」', 1, 1).ok, '结束并关闭');
  // FT16-02 × FT120-02: both sentences, the queue's last.
  assert.match(closePaneText('A', true, { count: 1, names: ['x'] }, queueNote(1, ['y'])).body, /后台命令在跑：x。.*可随时续接。.*还有 1 条排队消息/);
  assert.match(closeTabText('「A」', 1, 1, { count: 1, names: ['x'] }, queueNote(1, ['y'])).body, /后台命令在跑：x。.*还有 1 条排队消息/);
});
