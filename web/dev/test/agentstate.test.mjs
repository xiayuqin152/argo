// Public attention (web/js/agentstate.js) must match loomd's card ordering:
// waiting > error > stuck working > done unseen < 30 min > working > idle.
import test from 'node:test';
import assert from 'node:assert/strict';
import { attention, UNREAD_FOR, maxAttention, topAgent, autoResumeNote, modelChoices, modelIdOK, visibleRuns, failLine, quotaResetAt, quotaResetText, asking, stateLabel, setAskingCounts, isNeedsYou, wakeupOf, wakeupText, wakeupPlaceholder } from '../../js/agentstate.js';

const NOW = Date.UTC(2026, 9, 31, 12, 0, 0);
const ago = (ms) => new Date(NOW - ms).toISOString();
const overdue = { tool: 'Bash', activity: 'go test ./...', since: ago(11 * 60 * 1000), seconds: 660 };

test('attention: waiting 5 > error 4 > stuck working 3 > done unread 2 > working 1 > idle 0', () => {
  assert.equal(attention({ state: 'waiting' }, NOW), 5);
  assert.equal(attention({ state: 'error' }, NOW), 4);
  assert.equal(attention({ state: 'working', busy: overdue }, NOW), 3);
  assert.equal(attention({ state: 'done', unread: true, stateStartedAt: ago(60 * 1000) }, NOW), 2);
  assert.equal(attention({ state: 'working' }, NOW), 1);
  assert.equal(attention({ state: 'done', unread: false, stateStartedAt: ago(60 * 1000) }, NOW), 0);
  assert.equal(attention({ state: 'idle' }, NOW), 0);
  assert.equal(attention(null, NOW), 0);
});

test('a working agent only rises when it is actually stuck', () => {
  // A fresh timed call is still ordinary working.
  assert.equal(attention({ state: 'working', busy: { tool: 'Bash', since: ago(30 * 1000), seconds: 30 } }, NOW), 1);
  // An untimed hand-off is never 「疑似卡住」, even after an hour.
  assert.equal(attention({ state: 'working', busy: { tool: 'Agent', activity: '派出 审查', since: ago(60 * 60 * 1000), seconds: 3600, untimed: true } }, NOW), 1);
  // The server's suspected flag wins even before the local timer reaches 10m.
  assert.equal(attention({ state: 'working', stuck: { suspected: true, reason: 'tool', since: ago(30 * 1000), seconds: 30 } }, NOW), 3);
  // waiting and error stay above a stuck working card.
  assert.equal(attention({ state: 'waiting', busy: overdue }, NOW), 5);
  assert.equal(attention({ state: 'error', busy: overdue }, NOW), 4);
});

test('done unseen expires after 30 minutes; unread recent cards rank 2', () => {
  assert.equal(attention({ state: 'done', unread: true, stateStartedAt: ago(UNREAD_FOR - 1000) }, NOW), 2);
  assert.equal(attention({ state: 'done', unread: true, stateStartedAt: ago(UNREAD_FOR) }, NOW), 0);
  assert.equal(attention({ state: 'done', unread: true, stateStartedAt: ago(UNREAD_FOR + 60 * 1000) }, NOW), 0);
  // The same rule flows through the shared helpers.
  const list = [
    { state: 'working' },
    { state: 'done', unread: true, stateStartedAt: ago(UNREAD_FOR + 60 * 1000) },
    { state: 'error' },
  ];
  assert.equal(maxAttention(list, NOW), 4);
  assert.equal(topAgent(list, NOW), list[2]);
});

test('FT154-01: the card reports what argo did with the error it shows, and nothing for another one', () => {
  const at = '2026-11-06T03:05:00.123456789Z';
  const card = (status, reason, error = at, state = 'error') => ({ state, errorAt: '2026-11-06T03:05:00.123456789Z', continue: { error: { enabled: true, status, reason, error } } });
  assert.deepEqual(autoResumeNote(card('needs-you', 'Agent 正在等你确认或回答（画面上有对话框），没有写入')),
    { text: '自动续跑没有发送：Agent 正在等你确认或回答（画面上有对话框），没有写入', stopped: false, key: at });
  assert.deepEqual(autoResumeNote(card('stopped', '已连续自动续跑 3 次仍失败，已停止，请手动处理')),
    { text: '已连续自动续跑 3 次仍失败，已停止，请手动处理', stopped: true, key: at });
  assert.equal(autoResumeNote(card('failed', 'pty')).text, '自动续跑失败：pty');
  assert.equal(autoResumeNote(card('sent', '')), null, 'a sent resume is the next turn, not a note');
  assert.equal(autoResumeNote(card('stopped', 'x', '2026-11-06T02:00:00Z')), null, 'an earlier error');
  assert.equal(autoResumeNote(card('stopped', 'x', at, 'working')), null);
  assert.equal(autoResumeNote({ state: 'error', errorAt: at }), null);
});

test('visible runs: only the Agent whose terminal is on screen, in stable order', () => {
  const agents = [
    { run: 'b', terminal: 'term-b' },
    { run: 'a', terminal: 'term-a' },
    { run: 'c', terminal: '' },       // a run without a terminal is never "on screen"
  ];
  assert.deepEqual(visibleRuns(agents, (t) => t === 'term-a'), ['a']);
  assert.deepEqual(visibleRuns(agents, () => true), ['a', 'b']);
  assert.deepEqual(visibleRuns(agents, () => false), []);
  // The focused window and its document decide outside this pure helper, so
  // an empty answer means the shell must not suppress anything.
  assert.deepEqual(visibleRuns([], () => true), []);
});

test('FT100-02: model and policy errors say why on the card', () => {
  const model = { state: 'error', upstream: false, failKind: 'model', failNote: '模型不可用：gemini-4-argon-high' };
  const policy = { state: 'error', upstream: false, failKind: 'policy', failNote: '被模型安全策略拦下，原样继续通常还会被拦；可以改写上一句或换模型' };
  assert.equal(failLine(model), '模型不可用：gemini-4-argon-high');
  assert.equal(failLine(policy), policy.failNote);
  assert.equal(failLine({ state: 'error', upstream: true, quota: true, resetsClock: '19:22' }), '', 'a quota says when in its label');
  assert.equal(failLine({ state: 'error', upstream: true, quota: true }), '');
  assert.equal(failLine({ ...model, state: 'working' }), '', 'only while the error is the state');
});

test('FT100-05: the 「模型不可用」 card offers the models other Agents of the engine run here, not the failed one', () => {
  const a = { run: 'r1', engine: 'claude', state: 'error', failKind: 'model', failNote: '模型不可用：gemini-4-argon-high', usage: { model: 'gemini-4-argon-high' } };
  const agents = [
    a,
    { run: 'r2', engine: 'claude', state: 'working', usage: { model: 'gemini-3.8-flash-high' } },
    { run: 'r3', engine: 'claude', state: 'done', usage: { model: 'claude-sonnet-5-5' } },
    { run: 'r4', engine: 'claude', state: 'done', usage: { model: 'claude-sonnet-5-5' } },          // once
    { run: 'r5', engine: 'codex', state: 'done', usage: { model: 'gpt-5.5' } },                       // another CLI
    { run: 'r6', engine: 'claude', state: 'error', failKind: 'model', usage: { model: 'old-model' } }, // failing too
    { run: 'r7', engine: 'claude', state: 'done', usage: { model: 'gemini-4-argon-high' } },          // the failed one
    { run: 'r8', engine: 'claude', state: 'done', usage: { model: 'x; rm -rf ~' } },                  // not a model id
  ];
  assert.deepEqual(modelChoices(a, agents), { arg: true, models: ['claude-sonnet-5-5', 'gemini-3.8-flash-high'], failed: 'gemini-4-argon-high' });
  assert.deepEqual(modelChoices({ ...a, engine: 'codex' }, agents), { arg: false, models: [], failed: 'gemini-4-argon-high' }, 'Codex only gets its picker');
  assert.equal(modelChoices({ ...a, failKind: 'policy' }, agents), null);
  assert.equal(modelChoices({ ...a, state: 'working' }, agents), null);
  assert.ok(modelIdOK('kiro/claude-opus-5-5[1m]') && !modelIdOK('a b') && !modelIdOK('') && !modelIdOK('x'.repeat(81)));
});

// FT79-01: a done, unseen turn that ended with a question ranks and reads
// like a question; the state itself stays done. The 「需要你时通知」 sub-switch
// turns it off; seeing the run (unread false) clears it at once.
test('a turn that ends with a question ranks with waiting and says so', () => {
  const card = { state: 'done', unread: true, stateStartedAt: ago(60 * 1000), endsAsking: '要我 push 吗？' };
  assert.equal(asking(card), true);
  assert.equal(attention(card, NOW), 5);
  assert.equal(stateLabel(card), '已完成 · 在问你');
  assert.equal(isNeedsYou(card), true);
  for (const other of [{ ...card, unread: false }, { ...card, interrupted: true }, { ...card, state: 'working' }, { ...card, endsAsking: '' }]) {
    assert.equal(asking(other), false, JSON.stringify(other));
  }
  setAskingCounts(false);
  try {
    assert.equal(asking(card), false);
    assert.equal(attention(card, NOW), 2);
    assert.equal(stateLabel(card), '已完成');
    assert.equal(isNeedsYou(card), false);
  } finally { setAskingCounts(true); }
  assert.equal(isNeedsYou({ state: 'waiting' }), true);
  assert.equal(isNeedsYou({ state: 'error' }), false);
});

// FT99-02: a done turn that agreed to come back (loomd's wakeup) reads 「约好
// HH:MM 继续」, ranks like working until then, and like stuck once loomd
// says it is overdue; the composer warns that a message wakes it early.
test('a turn that agreed to come back says when, and is not 「完成」 meanwhile', () => {
  const at = new Date(NOW + 28 * 60 * 1000 + 30 * 1000);
  const hm = `${String(at.getHours()).padStart(2, '0')}:${String(at.getMinutes()).padStart(2, '0')}`;
  const card = { state: 'done', unread: false, stateStartedAt: ago(1000), wakeup: { at: at.toISOString(), prompt: '检查测试结果' } };
  assert.ok(wakeupOf(card));
  assert.equal(stateLabel(card), `约好 ${hm} 继续`);
  assert.equal(wakeupText(card, NOW), `约好 ${hm} 继续（还有 29 分钟）· 检查测试结果`);
  assert.equal(wakeupText(card, at.getTime() + 1000), `约好 ${hm} 继续 · 检查测试结果`);
  assert.equal(wakeupPlaceholder(card), `它约好 ${hm} 自己继续，现在发会提前叫醒`);
  assert.equal(attention(card, NOW), 1);
  assert.equal(isNeedsYou(card), false);
  const overdue = { ...card, wakeup: { ...card.wakeup, overdue: true }, stuck: { suspected: true, reason: 'wakeup', since: at.toISOString() } };
  assert.equal(attention(overdue, NOW), 3);
  assert.equal(stateLabel(overdue), `约好 ${hm} 继续 · 已超时`);
  for (const other of [{ ...card, state: 'working' }, { ...card, interrupted: true }, { ...card, wakeup: null }, { ...card, wakeup: { at: 'x' } }]) {
    assert.equal(wakeupOf(other), null, JSON.stringify(other));
    assert.equal(wakeupPlaceholder(other), '');
  }
});

test('an exhausted quota says when it resets (cli_gaps 缺口 4; argo continues it then, FT154-01)', () => {
  const at = '2026-11-05T07:00:00Z';
  const t = Date.parse(at);
  const q = { state: 'error', upstream: true, quota: true, quotaResetsAt: at, stateText: '额度用尽' };
  assert.equal(quotaResetAt(q), t);
  assert.equal(quotaResetAt({ quota: false, quotaResetsAt: at }), null);
  assert.equal(quotaResetAt({ quota: true, quotaResetsAt: 'nope' }), null);
  // The card says when it resets, with the date when not today.
  const d = new Date(t);
  const hm = `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
  assert.equal(quotaResetText(q, t - 60_000), `${hm} 重置`);
  assert.match(quotaResetText(q, t - 3 * 86400_000), new RegExp(`^${d.getMonth() + 1} 月 ${d.getDate()} 日 ${hm} 重置$`));
  assert.equal(quotaResetText(q, t), '');
  // loomd's clock in the user's zone wins over this browser's (FT100-03).
  assert.equal(quotaResetText({ ...q, resetsClock: '11-06 19:22' }, t - 60_000), '11-06 19:22 重置');
  assert.equal(stateLabel(q, t - 60_000), `额度用尽 · ${hm} 重置`);
  assert.equal(stateLabel(q, t + 1), '额度用尽');
  assert.equal(stateLabel({ state: 'error', stateText: '上游出错', upstream: true }, t), '上游出错');
});
