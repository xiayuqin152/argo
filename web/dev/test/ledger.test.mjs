// Requirement ledger model (docs/api.md v1.33). node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import * as L from '../../js/ledger-model.js';

test('status labels and compact field sets', () => {
  assert.equal(L.ledgerStatusLabel('open'), '待办');
  assert.equal(L.ledgerStatusLabel('superseded'), '被取代');
  assert.deepEqual(L.ledgerFields('done'), ['evidence', 'task']);
  assert.deepEqual(L.ledgerFields('declined'), ['reason']);
  assert.deepEqual(L.ledgerFields('superseded'), ['reason', 'supersededBy']);
  assert.deepEqual(L.ledgerFields('doing'), []);
});

test('done needs evidence text or a task id', () => {
  assert.throws(() => L.ledgerChange('done', { evidence: '  ' }), /证据/);
  assert.deepEqual(L.ledgerChange('done', { evidence: ' go test ./... ' }), { status: 'done', evidence: 'go test ./...', task: '' });
  assert.deepEqual(L.ledgerChange('done', { task: ' t-1 ' }), { status: 'done', evidence: '', task: 't-1' });
});

test('declined and superseded need a reason; superseded names the replacement', () => {
  assert.throws(() => L.ledgerChange('declined', {}), /原因/);
  assert.throws(() => L.ledgerChange('superseded', { reason: '重复' }), /取代/);
  assert.deepEqual(L.ledgerChange('superseded', { reason: ' 重复 ', supersededBy: ' 2 ' }), { status: 'superseded', reason: '重复', supersededBy: '2' });
});

test('open/doing need no extra fields and unknown statuses are rejected', () => {
  assert.deepEqual(L.ledgerChange('doing', { evidence: 'ignored' }), { status: 'doing' });
  assert.throws(() => L.ledgerChange('later', {}), /未知/);
});

// FT159-02: the split box starts with the original cut at 、；。 (one part per
// line), sends the non-empty lines, and a done item is not offered a split.
test('split draft and parts', () => {
  assert.equal(L.splitDraft('监控做到底栏、TPS 要比 kaboo 准；用量统计可做可不做。'), '监控做到底栏\nTPS 要比 kaboo 准\n用量统计可做可不做');
  assert.equal(L.splitDraft('只有一件事'), '只有一件事');
  assert.equal(L.splitDraft('第一行\n第二行'), '第一行\n第二行');
  assert.deepEqual(L.splitParts(' a \n\n b\r\n'), ['a', 'b']);
  assert.equal(L.splitRefusal({ status: 'done' }), '已标完成的台账项不能拆分，先把状态改回待办');
  assert.equal(L.splitRefusal({ status: 'open' }), '');
  assert.equal(L.splitRefusal({ status: 'open' }, ['只有一条']), '至少要拆成两条，每行一条');
});

// FT159-01: 「定位原话」 finds the item's native record among the rail's turns;
// the search for 「在历史会话里打开」 is the original's first words.
test('locate an item in the lead terminal', () => {
  const turns = [{ nativeId: 'u1' }, { nativeId: 'u2' }];
  assert.equal(L.turnIndexOf(turns, { nativeId: 'u2' }), 1);
  assert.equal(L.turnIndexOf(turns, { nativeId: 'u9' }), -1);
  assert.equal(L.turnIndexOf(turns, {}), -1, 'no id, no guess');
  assert.equal(L.historyQuery({ text: '这个也按 orca 的来做吧\n升级本地的 mac 之后再看', summary: 's' }), '这个也按 orca 的来做吧 升级本地的');
});

test('不是需求 is one field-free action that records who dismissed it', () => {
  assert.equal(L.ledgerStatusLabel('dismissed'), '不是需求');
  assert.deepEqual(L.ledgerFields('dismissed'), []);
  assert.deepEqual(L.ledgerChange('dismissed', { reason: 'stale declined reason' }), { status: 'dismissed', reason: '用户标记：不是需求' });
});
