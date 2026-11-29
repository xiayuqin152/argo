// node --test web/dev/test/ — 「按旧设置启动的 Agent」 (FT52-02, web/js/tool-drift-model.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { driftOn, driftNote, restartReason } from '../../js/tool-drift-model.js';

const B = 'argo_browser', P = 'argo_phone';
const d = { agents: [
  { run: 'b', tools: [{ name: B, registered: false }] },
  { run: 'p', tools: [{ name: P, registered: true }] },
  { run: 'old', noRecord: true },
  { run: 'bad', error: 'unexpected EOF' },
] };

test('each switch lists the Agents drifted on its tool, plus unknown launches', () => {
  assert.deepEqual(driftOn(d, B).map((a) => a.run), ['b', 'old', 'bad']);
  assert.deepEqual(driftOn(d, P).map((a) => a.run), ['p', 'old', 'bad']);
  assert.deepEqual(driftOn(null, B), []);
});

test('the note says what the launch had', () => {
  assert.equal(driftNote(d.agents[0], B), '启动时没有浏览器工具');
  assert.equal(driftNote(d.agents[1], P), '启动时有手机工具，设置现在关了');
  assert.match(driftNote(d.agents[2], P), /不确定有没有手机工具/);
  assert.match(driftNote(d.agents[3], B), /unexpected EOF/);
});

test('restart is offered between turns only; the live card and a refusal win over the list', () => {
  const a = { engine: 'claude', terminal: 't1', state: 'done' };
  assert.equal(restartReason(a, null), '');
  assert.match(restartReason(a, { ...a, state: 'working' }), /正在运行这一轮/); // turned working after the list
  assert.equal(restartReason({ ...a, state: 'working' }, { ...a, state: 'done' }), ''); // ended since
  assert.match(restartReason(a, null, '旧终端已结束'), /旧终端已结束/);
  assert.match(restartReason({ ...a, state: 'waiting' }, null), /在等你回答/);
  assert.match(restartReason({ ...a, engine: 'gemini' }, null), /只能重启/);
});
