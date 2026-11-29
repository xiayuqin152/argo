import test from 'node:test';
import assert from 'node:assert/strict';
import {
  consultCandidates, readonlyAgent, nonReadonly, consultMarker, consultMessage, followupMessage,
  locateReply, answerReady, replyWithTimeout, replyPatchBody, consultProgress, consultMarkdown, mergeConsult, CONSULT_TIMEOUT_MS,
} from '../../js/consult-model.js';
import { deliverEach, sendTargets } from '../../js/multisend-model.js';

const liveTerms = new Map(['t1', 't2', 't3', 't4'].map((t) => [t, { alive: true }]));
const agents = [
  { run: 'a', terminal: 't1', engine: 'claude', title: '甲', autonomy: 'full' },
  { run: 'b', terminal: 't2', engine: 'codex', title: '乙', autonomy: 'readonly' },
  { run: 'c', terminal: 't3', engine: 'claude', title: '丙', permission: 'readonly' },
  { run: 'd', terminal: 't4', engine: 'other', title: '不可收集' },
];

test('consult candidates reuse live multi-send rules and only native-answer runs', () => {
  const list = consultCandidates({ ws: { roots: [], tasks: [] }, agents, terms: liveTerms });
  assert.deepEqual(list.map((a) => a.run), ['a', 'b', 'c']);
  const gone = new Map(liveTerms); gone.set('t2', { alive: false });
  assert.deepEqual(consultCandidates({ ws: {}, agents, terms: gone }).map((a) => a.run), ['a', 'c']);
});

test('readonly confirmation names every non-readonly target without changing its level', () => {
  assert.equal(readonlyAgent(agents[0]), false);
  assert.equal(readonlyAgent(agents[1]), true);
  assert.equal(readonlyAgent(agents[2]), true);
  assert.deepEqual(nonReadonly(agents).map((a) => a.run), ['a', 'd']);
  assert.equal(agents[0].autonomy, 'full');
});

test('delivery goes only to the picked Agents and keeps independent failures', async () => {
  const targets = sendTargets([...new Set(['a', 'c'])], { run: '', terminal: '' });
  const sent = [];
  const all = await deliverEach(new Map(), targets, async (t) => {
    sent.push(t.run);
    return t.run === 'a' ? { ok: false, notSent: true, error: '发送前准备失败' } : { ok: true, delivered: true };
  });
  assert.deepEqual(sent, ['a', 'c']);
  assert.deepEqual(all.map((x) => [x.key, x.r.ok]), [['a', false], ['c', true]]);
});

test('message carries one stable marker, question, evidence and no-winner boundary', () => {
  const marker = consultMarker('co1', 'r1');
  const text = consultMessage({ question: ' 哪个稳？ ', evidence: ' 选区原文 ', consult: 'co1', reply: 'r1' });
  assert.ok(text.startsWith(marker));
  assert.ok(text.includes('问题：哪个稳？'));
  assert.ok(text.includes('引用 / 证据：\n选区原文'));
  assert.ok(text.includes('不要创建 worktree'));
  assert.ok(text.includes('不要选择“胜者”'));
  const follow = followupMessage({ question: '依据呢？', consult: 'co1', reply: 'r2' });
  assert.ok(follow.includes('【只读会诊 co1/r2】'));
  assert.ok(follow.includes('继续只读分析'));
});

test('locateReply finds our marker behind a newer turn then pins its native id', async () => {
  const views = {
    1: { turn: 1, turns: 3, prompt: { nativeId: 'u1', text: 'old' } },
    2: { turn: 2, turns: 3, prompt: { nativeId: 'u2', text: 'xx 【只读会诊 co/r】 yy' } },
    3: { turn: 3, turns: 3, prompt: { nativeId: 'u3', text: 'newer' } },
  };
  const calls = [];
  const api = { agentAnswer: async (run, pick = {}) => { calls.push(pick); return pick.prompt ? views[2] : views[pick.turn || 3]; } };
  const found = await locateReply(api, 'a', { fromTurn: 1 }, '【只读会诊 co/r】');
  assert.equal(found.prompt, 'u2');
  assert.equal(found.view.prompt.nativeId, 'u2');
  const pinned = await locateReply(api, 'a', { prompt: found.prompt }, '【只读会诊 co/r】');
  assert.equal(pinned.view.prompt.nativeId, 'u2');
  assert.equal(calls.at(-1).prompt, 'u2');
  assert.equal((await locateReply(api, 'a', { prompt: 'u2' }, 'another-marker')).missing, true);
});

test('answerReady waits for a finished native turn, not just any assistant text', () => {
  const view = { text: '结论', final: true, turn: 2, turns: 2 };
  assert.equal(answerReady(view, { state: 'working' }), false);
  assert.equal(answerReady(view, { state: 'done' }), true);
  assert.equal(answerReady({ ...view, turn: 1 }, { state: 'working' }), true);
  assert.equal(answerReady({ ...view, final: false }, { state: 'done' }), false);
  assert.equal(answerReady({ ...view, text: '' }, { state: 'done' }), false);
});

test('partial completion and per-column timeout never block another answer', () => {
  const now = Date.parse('2026-11-10T12:00:00Z');
  assert.equal(replyWithTimeout({ status: 'queued', updated: '2026-11-10T00:00:00Z' }, now), 'queued');
  assert.equal(replyWithTimeout({ status: 'waiting', updated: '2026-11-10T11:00:00Z' }, now), 'timeout');
  assert.equal(replyWithTimeout({ status: 'waiting', updated: '2026-11-10T11:59:59Z' }, now, CONSULT_TIMEOUT_MS), 'waiting');
  const record = { id: 'co', question: '根因？', targets: [
    { run: 'a', name: '甲', replies: [{ id: 'a1', status: 'answered', answer: '是缓存', question: '' }] },
    { run: 'b', name: '乙', replies: [{ id: 'b1', status: 'timeout', error: '等待回答超时' }] },
    { run: 'c', name: '丙', replies: [{ id: 'c1', status: 'waiting' }] },
  ] };
  assert.deepEqual(consultProgress(record), { answered: 1, failed: 1, pending: 1, total: 3 });
  const md = consultMarkdown(record);
  assert.ok(md.includes('甲 · 根因？'));
  assert.ok(md.includes('是缓存'));
  assert.ok(md.includes('乙 · 根因？'));
  assert.ok(md.includes('【超时】'));
  assert.ok(md.includes('丙 · 根因？'));
});

test('a collector write carries the revision it read', () => {
  const reply = { id: 'r1', status: 'waiting', error: '', updated: '2026-11-10T08:00:00.123456789Z' };
  assert.deepEqual(replyPatchBody(reply, { status: 'answered', answer: '结论' }), {
    status: 'answered', error: '', updated: '2026-11-10T08:00:00.123456789Z', answer: '结论',
  });
  // A patch field wins over the snapshot; an untouched error stays as read.
  assert.equal(replyPatchBody({ ...reply, error: '旧' }, { status: 'timeout', error: '超时' }).error, '超时');
  assert.equal(replyPatchBody(reply, { status: 'waiting' }).error, '');
  // No revision (an older record) means no precondition, never `undefined`.
  assert.equal('updated' in replyPatchBody({ id: 'r2', status: 'waiting' }, {}), false);
});

test('reopening merges a saved record once and preserves other columns', () => {
  const a = { id: 'co', targets: [{ run: 'a', replies: [{ answer: 'old' }] }] };
  const b = { id: 'co', targets: [{ run: 'a', replies: [{ answer: 'new' }] }, { run: 'b', replies: [] }] };
  const merged = mergeConsult([a], b);
  assert.equal(merged.length, 1);
  assert.equal(merged[0], b);
  assert.equal(merged[0].targets[1].run, 'b');
});
