import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/delivery-model.js';
import { chatReceiptStatus } from '../../js/agent-chat-model.js';
import { deliverEach, sendSummary } from '../../js/multisend-model.js';

const source = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
function section(start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b);
}
function h(selector, ...parts) {
  const props = parts[0] && typeof parts[0] === 'object' && !parts[0].selector ? parts.shift() : {};
  return { selector, props, dataset: props.dataset || {}, children: parts.filter(x => x != null) };
}
function find(node, predicate) {
  if (node && typeof node === 'object') {
    if (predicate(node)) return node;
    for (const child of node.children || []) { const result = find(child, predicate); if (result) return result; }
  }
  return null;
}
const textOf = node => typeof node === 'string' ? node : (node?.children || []).map(textOf).join('');

test('raw terminal and AgentChat pane headers expose separate pending/history counts through the existing queue entry', () => {
  const opened = [], agent = { queued: 1, nativeHistory: 2 }, panes = [];
  for (const chat of [false, true]) {
    const head = { badge: null, querySelector: s => s === '.dq-badge' ? head.badge : null, insertBefore: node => { head.badge = node; } };
    panes.push({ id: String(chat), kind: 'terminal', agent: { run: 'same-run' }, chat, el: { querySelector: () => head }, head });
  }
  const render = vm.runInNewContext(`${section('function badge(', '\naddAgentRowExtra')}
    ${section('function render() {', '\nconst renderSoon')}; render`, {
    M, h, icon: () => '', agentName: () => 'Codex', queuedOf: () => agent.queued, historyOf: () => agent.nativeHistory, historyErrorOf: () => agent.nativeSourcesError || '',
    openQueue: run => opened.push(run), allPanes: () => panes, deferRender: () => false, count() {}, composers: new Map(),
  });
  render();
  for (const p of panes) {
    assert.equal(textOf(p.head.badge), '排队 1 条 · 交接 2 条');
    assert.match(p.head.badge.props['aria-label'], /排队 1 条.*交接 2 条/);
    p.head.badge.props.onclick({ stopPropagation() {} });
  }
  assert.deepEqual(opened, ['same-run', 'same-run']);
  agent.queued = 0;
  // A rebuilt pane after a host refresh must still have a reachable history entry.
  for (const p of panes) p.head.badge = null;
  render();
  for (const p of panes) assert.equal(textOf(p.head.badge), '交接 2 条');
  agent.nativeHistory = 0;
  agent.nativeSourcesError = '部分续接前交接记录暂不可读，请修复来源后刷新';
  for (const p of panes) p.head.badge = null;
  render();
  for (const p of panes) {
    assert.equal(textOf(p.head.badge), '历史读取异常');
    p.head.badge.props.onclick({ stopPropagation() {} });
  }
  assert.deepEqual(opened.slice(-2), ['same-run', 'same-run']);
});

test('native rows delegate full reads and offer only an explicitly confirmed hide operation', async () => {
  for (const state of ['accepted', 'unknown', 'future-state']) {
    const calls = []; let confirm = false;
    const nativeItem = vm.runInNewContext(`${section('  function nativeItem(it) {', '\n  function item(')}; nativeItem`, {
      M, h, run: 'original-run', revision: 1, writeRevision: 0, actionRowCurrent: () => true,
      fullText: it => h('details', h('summary', M.preview(it.text, 240)), '按需读取全文'), confirmDialog: async (_title, body) => { assert.match(body, /不会撤回/); return confirm; },
      act: fn => fn(), hostApi: { hideNativeQueued: async (...args) => { calls.push(args); } },
    });
    const body = 'first line <script>literal text</script>\n' + '原文'.repeat(300);
    const row = nativeItem({ id: 'original-id', text: body, source: 'ios', target: { session: 'original-thread' }, native: { state, note: 'synthetic status note' } });
    const full = find(row, n => n.selector === 'pre.dq-text');
    assert.equal(full, null, 'a preview row does not embed a pretend full body');
    assert.match(textOf(row), /按需读取全文/);
    assert.equal(textOf(find(row, n => n.selector === 'strong')), state === 'accepted' ? 'Codex 已接收' : '接收结果未知');
    assert.match(textOf(row), /original-thread/);
    assert.equal(find(row, n => /send-now|dq-edit/.test(n.selector)), null);
    const button = find(row, n => n.selector.startsWith('button'));
    assert.equal(textOf(button), '移除 Argo 记录');
    await button.props.onclick(); assert.equal(calls.length, 0);
    confirm = true;
    await button.props.onclick(); assert.deepEqual(calls, [['original-run', 'original-id']]);
  }
});

test('native acceptance/ambiguity stays distinct from pending and cannot enter multi-send retry', async () => {
  const accepted = { id: 'a', text: 'same body', native: { state: 'accepted', note: 'accepted note' } };
  const unknown = { id: 'b', text: 'same body', native: { state: 'unknown', note: 'unknown note' } };
  const queue = { items: [accepted, { id: 'pending' }, unknown], later: [{ id: 'scheduled' }] };
  assert.deepEqual(M.queueCounts(queue), { pending: 2, history: 2 });
  assert.equal(M.queuedPosition({ item: accepted, queue }), 0);
  assert.equal(M.queuedPosition({ item: queue.items[1], queue }), 1);
  assert.equal(M.queuedActions(unknown).readonly, true);
  const done = new Map(), targets = [{ key: 'a' }, { key: 'b' }]; let calls = 0;
  const send = async ({ key }) => { calls++; return { ok: true, delivered: false, queued: false, item: key === 'a' ? accepted : unknown }; };
  const all = await deliverEach(done, targets, send);
  await deliverEach(done, targets, send);
  assert.equal(calls, 2, 'each explicit target/attempt handed over at most once');
  const sum = sendSummary(all, x => x);
  assert.equal(sum.state, '1 个 Codex 已接收，1 个接收结果未知');
  assert.deepEqual(sum.queued, []);
  assert.equal(sum.retry, '');
  assert.equal(chatReceiptStatus(all[0].r), 'Codex 已接收');
  assert.equal(chatReceiptStatus(all[1].r), '接收结果未知 · 请查看原会话');
});

test('UX-04: badge marks accepted-only history as quiet and re-renders when nativeUnknown transitions', () => {
  const agent = { queued: 0, nativeHistory: 3, nativeUnknown: 0, nativeSourcesError: '' };
  const head = { badge: null, querySelector: s => s === '.dq-badge' ? head.badge : null, insertBefore: node => { head.badge = node; } };
  const pane = { id: 'p1', kind: 'terminal', agent: { run: 'run-q' }, el: { querySelector: () => head }, head };
  const hWithRemove = (...args) => ({ ...h(...args), remove() { if (head.badge === this) head.badge = null; } });
  const render = vm.runInNewContext(`${section('function badge(', '\naddAgentRowExtra')}
    ${section('function render() {', '\nconst renderSoon')}; render`, {
    M, h: hWithRemove, icon: () => '', agentName: () => 'Codex',
    queuedOf: () => agent.queued, historyOf: () => agent.nativeHistory, unknownOf: () => agent.nativeUnknown, historyErrorOf: () => agent.nativeSourcesError,
    openQueue() {}, allPanes: () => [pane], deferRender: () => false, count() {}, composers: new Map(),
  });
  render();
  assert.equal(head.badge.dataset.quiet, '1', 'accepted-only history is quiet');
  assert.equal(head.badge.dataset.n, '0:3:0:');
  agent.nativeUnknown = 1;
  render();
  assert.equal(head.badge.dataset.quiet, undefined, 'nativeUnknown clears quiet styling');
  assert.equal(head.badge.dataset.n, '0:3:1:');
  agent.nativeUnknown = 0;
  agent.queued = 1;
  render();
  assert.equal(head.badge.dataset.quiet, undefined, 'pending queued clears quiet styling');
  assert.equal(head.badge.dataset.n, '1:3:0:');
  agent.queued = 0;
  render();
  assert.equal(head.badge.dataset.quiet, '1', 'returning to accepted-only restores quiet styling');
});
