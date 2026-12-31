// node --test web/dev/test/ — quick-switch + sidebar Agent previews:
// reply/ask/said/activity precedence, one-line truncation and hover text,
// latestTitle hint, optional unreadReplies, waiting time, old cards without
// new fields, and multi-host same-id isolation. Pure, no requests.
import test from 'node:test';
import assert from 'node:assert/strict';
import { agentRows, agentPreview, unreadReplyCount, EMPTY_PREVIEW } from '../../js/sidebar-model.js';
import { switcherAgentRows, recentTerminalRows } from '../../js/switcher-agents.js';

const NOW = Date.parse('2026-12-28T08:00:00Z');
const ago = (ms) => new Date(NOW - ms).toISOString();
const rowOf = (card, extra = {}) => agentRows('w', [card], [], NOW)[0];
const previewOf = (card, extra = {}) => {
  const row = rowOf({ created: ago(60 * 60e3), ...card });
  return agentPreview(row, { now: NOW, ...extra });
};

test('preview precedence: explicit ask > finished reply > working said > working activity', () => {
  const base = { run: 'r', terminal: 't', title: '我的任务', profile: 'claude', engine: 'claude', created: ago(60 * 60e3) };
  assert.equal(previewOf({ ...base, state: 'waiting', ask: { text: '要发布吗？', kind: 'question' }, reply: '旧回复', activity: '读文件' }).kind, 'ask');
  assert.equal(previewOf({ ...base, state: 'waiting', ask: { text: '要发布吗？' }, reply: '旧回复' }).text, '要发布吗？');
  assert.equal(previewOf({ ...base, state: 'done', unread: true, stateStartedAt: ago(0), endsAsking: '要继续吗？', reply: '已完成' }).kind, 'ask');
  assert.equal(previewOf({ ...base, state: 'done', unread: true, stateStartedAt: ago(0), endsAsking: '要继续吗？', reply: '已完成' }).text, '要继续吗？');
  const reply = previewOf({ ...base, state: 'done', reply: '本轮完成摘要' });
  assert.equal(reply.kind, 'reply');
  assert.equal(reply.text, '本轮完成摘要');
  const said = previewOf({ ...base, state: 'working', said: { text: '正在跑测试', at: ago(1000) }, activity: '运行单测', reply: '旧回复' });
  assert.equal(said.kind, 'said');
  assert.equal(said.text, '正在跑测试');
  const activity = previewOf({ ...base, state: 'working', activity: '运行单测', reply: '旧回复' });
  assert.equal(activity.kind, 'activity');
  assert.equal(activity.text, '运行单测');
  const interrupted = previewOf({ ...base, state: 'done', interrupted: true, reply: '中断前的回复' });
  assert.equal(interrupted.kind, 'reply');
  // A hand-started CLI's ask is an explicit question too.
  const term = { id: 'tu', ws: 'w', alive: true, title: '手启', created: ago(60e3), unmanaged: { engine: 'codex', state: 'waiting', stateAt: ago(2 * 60e3), ask: { text: '选哪个？' } } };
  const [urow] = agentRows('w', [], [term], NOW);
  const upv = agentPreview(urow, { now: NOW });
  assert.equal(upv.kind, 'ask');
  assert.equal(upv.text, '选哪个？');
});

test('preview is one readable line, truncated with a longer hover title, and avoids repeats', () => {
  const long = '第一行\n\t  第二行 ' + '很长的回复内容'.repeat(40);
  const card = { run: 'r', terminal: 't', title: '自定义名称', profile: 'claude', engine: 'claude', state: 'done', reply: long, created: ago(60e3) };
  const pv = previewOf(card);
  assert.equal(pv.kind, 'reply');
  assert.ok(!/[\r\n\t]/.test(pv.text) && !/\s{2,}/.test(pv.text));
  assert.ok(Array.from(pv.text).length <= 64 && pv.text.endsWith('…'));
  assert.ok(pv.full.length > pv.text.length, 'full hover text is longer than the clipped line');
  assert.ok(Array.from(pv.full).length <= 240);
  // Same as the title, state text or hint: never shown twice.
  assert.equal(previewOf({ ...card, reply: '自定义名称' }).text, '');
  assert.equal(previewOf({ ...card, reply: ' a b  c\u0001\u001f d\u00a0\u3000e\n ' }).text, 'a b c d e');
  assert.equal(previewOf({ ...card, reply: ' a b c d e ' }).text, 'a b c d e');
  assert.equal(previewOf({ ...card, reply: '已完成', stateText: '已完成' }).text, '');
  // latestTitle appears only when it differs from the custom title/preview.
  const withHint = previewOf({ ...card, title: '我的名称', latestTitle: '修复 | 新一轮任务', reply: '完成了' });
  assert.equal(withHint.hint, '修复 | 新一轮任务');
  assert.equal(withHint.hintFull, '修复 | 新一轮任务');
  assert.equal(previewOf({ ...card, title: '我的名称', latestTitle: '我的名称', reply: '完成了' }).hint, '');
  assert.equal(previewOf({ ...card, title: '我的名称', latestTitle: '完成了', reply: '完成了' }).hint, '', 'hint equals preview');
  const repeated = '同一段文字'.repeat(32);
  assert.equal(previewOf({ ...card, latestTitle: repeated, reply: repeated }).hint, '', 'compare before clipping the hint for hover');
  assert.equal(previewOf({ ...card, title: '我的名称', latestTitle: 'x'.repeat(80) }).hint.endsWith('…'), true);
});

test('unreadReplies is optional, only used when > 0 and unread, and old cards stay compatible', () => {
  const base = { run: 'r', terminal: 't', title: '任务', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: ago(5 * 60e3), created: ago(10 * 60e3) };
  const old = previewOf({ ...base });
  assert.equal(old.unreadReplies, 0);
  assert.deepEqual(old.meta, '等了 5 分钟');
  assert.equal(old.text, '');
  const fresh = previewOf({ ...base, unreadReplies: 3, reply: '新回复' });
  assert.equal(fresh.unreadReplies, 3);
  assert.equal(fresh.meta, '3 条新回复 · 等了 5 分钟');
  assert.match(fresh.wait, /等了 5 分钟/);
  assert.equal(previewOf({ ...base, unreadReplies: 2, unread: false }).unreadReplies, 0);
  for (const bad of [0, -2, NaN, Infinity, '2', null, undefined]) assert.equal(unreadReplyCount({ unread: true, unreadReplies: bad }), 0, String(bad));
  assert.equal(previewOf({ ...base, unreadReplies: 150 }).meta.startsWith('99+ 条新回复'), true);
  // Old cards without any new field produce an empty, non-leaking preview.
  const none = previewOf({ run: 'r', terminal: 't', title: '任务', profile: 'claude', engine: 'claude', state: 'working' });
  assert.equal(none, EMPTY_PREVIEW);
  // Working rows have no waiting time; waiting/done-unseen ones do.
  assert.equal(previewOf({ ...base, state: 'working', unread: false, stateStartedAt: ago(5 * 60e3) }).wait, '');
  assert.match(previewOf({ ...base, state: 'waiting' }).wait, /^等了 /);
});

test('preview caps long Unicode questions without splitting emoji or repeating the same title', () => {
  const card = { run: 'r', terminal: 't', state: 'waiting', title: '项目' };
  for (const n of [63, 64, 65, 239, 240, 241, 32768]) {
    const text = '🚀'.repeat(n);
    const p = previewOf({ ...card, ask: { text }, latestTitle: text });
    assert.equal(p.text, n > 64 ? '🚀'.repeat(63) + '…' : text);
    assert.equal(p.full, n > 240 ? '🚀'.repeat(239) + '…' : text);
    assert.equal(p.hint, '', 'compare before clipping the question');
  }
  const p = previewOf({ ...card, ask: { text: '开始 ' + '🚀'.repeat(512) }, latestTitle: '开始 ' + '🚀'.repeat(511) + '新' });
  assert.ok(p.hint, 'a different ending still distinguishes two long lines');
});

test('building a preview never mutates the card or changes unread state', () => {
  const card = Object.freeze({
    run: 'r', terminal: 't', title: '任务', profile: 'claude', engine: 'claude', state: 'done', unread: true,
    unreadReplies: 2, reply: '可以看的回复', stateStartedAt: ago(60e3), created: ago(2 * 60e3), waitingIDs: ['q1'],
  });
  const row = rowOf({ ...card });
  const pv = agentPreview(Object.freeze({ ...row, agent: card }), { now: NOW });
  assert.equal(pv.unreadReplies, 2);
  assert.equal(card.unread, true);
  assert.deepEqual([...card.waitingIDs], ['q1']);
  assert.equal(card.reply, '可以看的回复');
});

test('multi-host same id: previews never pull a foreign host card or terminal', () => {
  const card = (hostID, reply) => ({
    run: 'same-run', terminal: 'same-term', title: '同名任务', profile: 'claude', engine: 'claude',
    state: 'done', unread: true, unreadReplies: 2, reply, latestTitle: '最近任务 ' + hostID,
    stateStartedAt: ago(60e3), created: ago(2 * 60e3), hostID,
  });
  const workspaces = [{ id: 'w', name: 'W', hostID: 'host-a', context: 'root:/a' }];
  const terminalsA = [{ id: 'same-term', ws: 'w', hostID: 'host-a', alive: true, agent: { run: 'same-run' }, context: 'root:/a' }];
  const mismatched = { ...terminalsA[0], agent: card('host-b', '其他主机的回复') };
  assert.equal(agentRows('w', [], [mismatched], NOW).length, 0, 'foreign metadata cannot become a local row or seen target');
  const [same] = agentRows('w', [], [{ ...terminalsA[0], agent: card('HOST-A', '同一主机') }], NOW);
  assert.equal(same.agent.hostID, 'host-a');
  const mixed = new Map([['w', [card('host-b', '其他主机的回复')]]]);
  const rowsA = switcherAgentRows({ q: '同名', workspaces, wsId: 'w', agentsByWs: mixed, terminals: terminalsA, hostID: 'host-a', now: NOW });
  assert.equal(rowsA.length, 1);
  assert.deepEqual(rowsA[0].preview, EMPTY_PREVIEW, 'foreign host card is not preview evidence');
  assert.ok(!JSON.stringify(rowsA).includes('其他主机的回复'));
  // The same id on this host still shows its own preview.
  const own = new Map([['w', [card('host-a', '本机回复')]]]);
  const rowsOwn = switcherAgentRows({ q: '同名', workspaces, wsId: 'w', agentsByWs: own, terminals: terminalsA, hostID: 'host-a', now: NOW });
  assert.equal(rowsOwn[0].preview.text, '本机回复');
  assert.equal(rowsOwn[0].preview.unreadReplies, 2);
  // Recent-terminal rows filter same-id cards by host before joining.
  const mixedRecent = new Map([['w', [card('host-b', '其他主机的回复'), card('host-a', '本机回复')]]]);
  const recents = recentTerminalRows({
    hostID: 'host-a', workspaces, agentsByWs: mixedRecent, terminals: terminalsA,
    recent: [{ hostID: 'host-a', id: 'same-term', ws: 'w' }], now: NOW,
  });
  assert.equal(recents.length, 1);
  assert.equal(recents[0].preview.text, '本机回复');
  assert.ok(!JSON.stringify(recents).includes('其他主机的回复'));
  // Direct preview helper refuses a mismatched host as well.
  const row = rowOf({ ...card('host-b', '其他主机的回复'), hostID: 'host-a' });
  assert.deepEqual(agentPreview(row, { trusted: false, now: NOW }), EMPTY_PREVIEW);
  assert.deepEqual(agentPreview({ ...row, agent: { ...card('host-b', '其他主机的回复') }, hostID: 'host-a' }, { now: NOW }), EMPTY_PREVIEW);
});

test('switcher search and recent rows carry the preview; plain terminals stay preview-free', () => {
  const ws = [{ id: 'w', name: '项目', hostID: 'host-a' }];
  const card = {
    run: 'r1', terminal: 't1', ws: 'w', hostID: 'host-a', title: '自定义会话', latestTitle: '修复 | 账单',
    profile: 'claude', engine: 'claude', state: 'done', unread: true, unreadReplies: 1,
    reply: '已修复并验证', stateStartedAt: ago(3 * 60e3), created: ago(10 * 60e3),
  };
  const terminals = [
    { id: 't1', ws: 'w', hostID: 'host-a', alive: true, agent: { run: 'r1' }, context: 'root:/a', cwd: '/repo' },
    { id: 't2', ws: 'w', hostID: 'host-a', alive: true, title: '普通终端', context: 'root:/a', cwd: '/repo' },
  ];
  const agentsByWs = new Map([['w', [card]]]);
  const rows = switcherAgentRows({ q: '自定义', workspaces: ws, wsId: 'w', agentsByWs, terminals, hostID: 'host-a', now: NOW });
  assert.equal(rows.length, 1);
  assert.equal(rows[0].preview.kind, 'reply');
  assert.equal(rows[0].preview.text, '已修复并验证');
  assert.equal(rows[0].preview.hint, '修复 | 账单');
  assert.equal(rows[0].preview.meta, '1 条新回复 · 等了 3 分钟');
  const plain = switcherAgentRows({ q: '普通', workspaces: ws, wsId: 'w', agentsByWs, terminals, hostID: 'host-a', now: NOW });
  assert.equal(plain[0].kind, 'terminal');
  assert.deepEqual(plain[0].preview, EMPTY_PREVIEW);
  const recent = recentTerminalRows({
    hostID: 'host-a', workspaces: ws, agentsByWs, terminals,
    recent: [{ hostID: 'host-a', id: 't1', ws: 'w' }, { hostID: 'host-a', id: 't2', ws: 'w' }], now: NOW,
  });
  assert.equal(recent[0].preview.text, '已修复并验证');
  assert.equal(recent[1].preview, EMPTY_PREVIEW);
});
