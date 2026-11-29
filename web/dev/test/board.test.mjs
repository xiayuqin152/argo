// Review board model (UT-07). node --test web/dev/test/board.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import * as B from '../../js/board-model.js';

const change = (files, added, deleted) => ({ files, added, deleted });
const row = (family, extra = {}) => ({ family, name: family, latest: family, state: 'done', outcome: 'reported_done', rounds: 1, ...extra });
const tree = (extra = {}) => ({ repo: '/r', branch: 'b', base: 'main', baseCommit: 'abc', commits: 2, committed: change(1, 3, 1), uncommitted: change(1, 2, 0), total: change(2, 5, 1), ...extra });

test('cells say what the family did', () => {
  const r = row('a', { worktree: tree(), summary: '修好了' });
  assert.equal(B.changesText(r), '+5 −1');
  assert.equal(B.uncommittedText(r), '1 文件 +2 −0');
  assert.equal(B.summaryText(r), '修好了');
  assert.equal(B.uncommittedText(row('b', { worktree: tree({ uncommitted: change(0, 0, 0) }) })), '无');
  assert.equal(B.uncommittedText(row('b', { worktree: tree({ removed: true }) })), '工作树已删除');
  assert.equal(B.changesText(row('c')), '—');
  assert.equal(B.changesText(row('d', { worktree: tree(), statsError: 'x' })), '—');
  assert.equal(B.summaryText(row('d', { worktree: tree(), statsError: '目录不存在' })), '改动统计失败：目录不存在');
  assert.equal(B.summaryText(row('e', { state: 'failed', error: '503' })), '出错：503');
  assert.equal(B.summaryText(row('f', { outcome: 'unreported', reportError: '缺少 result 帧' })), '缺少 result 帧');
  assert.equal(B.summaryText(row('g', { state: 'running', outcome: 'running' })), '进行中');
  assert.equal(B.stateText(row('h')), '已完成 · 汇报完成');
});

test('the board refreshes until every family ended', () => {
  assert.equal(B.boardSettled([row('a'), row('b', { state: 'failed' })]), true);
  assert.equal(B.boardSettled([row('a'), row('b', { state: 'queued' })]), false);
});

test('the queue opens the selected reviewable rows in board order, once each', () => {
  const rows = [row('a', { worktree: tree() }), row('b'), row('c', { worktree: tree({ branch: 'c', baseCommit: '' }) }), row('d', { worktree: tree(), statsError: 'x' })];
  const items = B.queueOf(rows, new Set(['c', 'b', 'a', 'd']));
  assert.deepEqual(items.map((i) => i.family), ['a', 'c']);
  // an empty baseCommit compares from the base ref
  assert.deepEqual(items[1], { family: 'c', name: 'c', repo: '/r', base: 'main', head: 'c' });
  const q = B.reviewQueue(items);
  assert.equal(q.left, 2);
  assert.deepEqual(q.next(), { item: items[0], n: 1, total: 2 });
  assert.equal(q.next().n, 2);
  assert.equal(q.left, 0);
  assert.equal(q.next(), null);
  assert.deepEqual(B.queueOf(rows, new Set(['c'])).map((i) => i.family), ['c']);
});

test('merge preflight cells and card lines (FT30-02)', () => {
  const pf = {
    supported: true,
    rows: [
      { family: 'a', head: 'h1', into: 'next', conflicts: [] },
      { family: 'b', head: 'h2', into: 'next', conflicts: ['x.go', 'y.go', 'z.go', 'w.go'] },
      { family: 'c', head: 'h3', into: 'next', conflicts: [], error: '分支 c 不存在' },
    ],
    pairs: [{ a: 'a', b: 'b', files: ['f.js'] }],
  };
  const names = new Map([['a', '导出'], ['b', '测试']]);
  assert.deepEqual(B.preflightCell('a', null), null, 'no column before a preflight');
  assert.equal(B.preflightCell('a', pf, names).text, '与 1 个任务冲突');
  assert.match(B.preflightCell('a', pf, names).title, /与「测试」冲突：f\.js/);
  assert.equal(B.preflightCell('b', pf, names).text, '与 next 冲突 4 · 与 1 个任务冲突');
  assert.equal(B.preflightCell('c', pf, names).tone, 'bad');
  assert.equal(B.preflightCell('d', pf, names).text, '—');
  assert.equal(B.preflightCell('a', { ...pf, pairs: [] }).text, '可合并');
  assert.match(B.preflightCell('a', { supported: false, git: 'git version 2.30.1' }).title, /2\.38\+.*2\.30\.1/);

  B.rememberPreflight(pf, [{ family: 'a', name: '导出' }, { family: 'b', name: '测试' }]);
  assert.deepEqual(B.preflightLines('b').map((l) => l.text), ['合并预检：与 next 冲突：x.go、y.go、z.go 等 4 个', '合并预检：与「导出」冲突 1 个文件：f.js']);
  assert.equal(B.preflightLines('c')[0].tone, 'warn');
  assert.deepEqual(B.preflightLines('none'), []);
  B.rememberPreflight({ supported: true, rows: [{ family: 'a', head: 'h9', into: 'next', conflicts: [] }], pairs: [] }, []);
  assert.deepEqual(B.preflightLines('a'), [{ text: '合并预检：可以干净合并到 next', tone: 'ok' }], 'a newer preflight replaces the line');
});

test('review cell and mergeable rows (UT-09, UT-10)', () => {
  const tree = { branch: 'b' };
  assert.equal(B.reviewCell(row('a')).text, '待审（无记录）');
  assert.equal(B.reviewCell(row('a', { reviewError: '坏了' })).tone, 'bad');
  const c = B.reviewCell(row('a', { review: { state: 'merged', head: 'a'.repeat(40), merge: 'b'.repeat(40), into: '/i', notes: { attached: 't2' } } }));
  assert.equal(c.text, '已合入');
  assert.equal(c.title, `head ${'a'.repeat(8)}\nmerge ${'b'.repeat(8)}\n合到 /i\n审查意见已随 t2 发出`);
  assert.equal(B.reviewCell(row('a', { review: { state: 'changes', notes: {} } })).title, '审查意见待随下一次 send 发出');
  assert.equal(B.mergeable(row('a', { worktree: tree })), true);
  for (const r of [row('a'), row('a', { worktree: tree, state: 'running' }), row('a', { worktree: { removed: true } }), row('a', { worktree: tree, review: { state: 'merged' } })]) {
    assert.equal(B.mergeable(r), false, JSON.stringify(r));
  }
});
