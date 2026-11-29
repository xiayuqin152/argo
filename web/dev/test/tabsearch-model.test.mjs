// node --test web/dev/test/tabsearch-model.test.mjs
//
// The query rules behind the searchable 「更多标签」 list. The view itself is
// exercised by e2e-tab-search.mjs against a real Chromium; here the pure
// matching, ranking, empty-result and live-refresh rules get exhaustive
// coverage without a DOM.
import test from 'node:test';
import assert from 'node:assert/strict';
import { rowHaystack, substringMatch, matchTabRow, filterTabRows } from '../../js/tabsearch-model.js';

const rows = [
  { id: 't1', title: 'build worker', tag: 'repo-a', words: '', active: true },
  { id: 't2', title: '部署脚本', tag: 'repo-a · build', words: '等你回答', active: false },
  { id: 't3', title: 'alpha shell', tag: '', words: '出错', active: false },
  { id: 't4', title: 'beta shell', tag: '', words: '未读', active: false },
  { id: 't5', title: 'BUILD 流水线', tag: 'other', words: '出错 · 未读', active: false },
];

test('an empty query keeps the strip order and returns every row', () => {
  const r = filterTabRows(rows, '');
  assert.equal(r.total, rows.length);
  assert.deepEqual(r.items.map((x) => x.row.id), ['t1', 't2', 't3', 't4', 't5']);
  assert.deepEqual(r.items.map((x) => x.pos), rows.map(() => []));
  assert.equal(filterTabRows(rows, '   ').total, rows.length);
});

test('title substring match is case-insensitive and trims whitespace', () => {
  const r = filterTabRows(rows, '  build ');
  // t1/t5 hit their titles; t2 only hits its tag 'repo-a · build', so it
  // joins after the title hits (ranking is asserted in its own test below).
  assert.deepEqual(r.items.map((x) => x.row.id), ['t1', 't5', 't2']);
  // t5's title starts with BUILD: positions index its own title correctly.
  const t5 = r.items.find((x) => x.row.id === 't5');
  assert.deepEqual(t5.pos, [0, 1, 2, 3, 4]);
});

test('the workspace tag and the displayed status words are searchable', () => {
  assert.deepEqual(filterTabRows(rows, 'repo-a').items.map((x) => x.row.id), ['t1', 't2']);
  assert.deepEqual(filterTabRows(rows, '等你回答').items.map((x) => x.row.id), ['t2']);
  assert.deepEqual(filterTabRows(rows, '未读').items.map((x) => x.row.id), ['t4', 't5']);
  assert.deepEqual(filterTabRows(rows, '出错').items.map((x) => x.row.id), ['t3', 't5']);
});

test('multiple terms are AND-ed across a row\'s fields', () => {
  // "build" alone hits t1, t2 (tag), t5; "未读" narrows it to t5.
  assert.deepEqual(filterTabRows(rows, 'build 未读').items.map((x) => x.row.id), ['t5']);
  // One term can hit the title while another hits the status words.
  assert.deepEqual(filterTabRows(rows, 'alpha 出错').items.map((x) => x.row.id), ['t3']);
  // Any missing term removes the row entirely.
  assert.equal(filterTabRows(rows, 'build nope').total, 0);
  assert.equal(filterTabRows(rows, 'shell 等你回答').total, 0);
});

test('a title hit outranks a tag or status-word hit, and ties keep strip order', () => {
  // "build": t1 and t5 hit their titles; t2 only its tag, so it lands last.
  const r = filterTabRows(rows, 'build');
  assert.deepEqual(r.items.map((x) => x.row.id), ['t1', 't5', 't2']);
  // Equal field (both status-word hits) keeps the original strip order.
  assert.deepEqual(filterTabRows(rows, '未读').items.map((x) => x.row.id), ['t4', 't5']);
  // A title hit beats a status-word hit even when the status row comes first.
  const oneTitle = [
    { id: 'a', title: 'zzz needle', tag: '', words: 'needle' },
    { id: 'b', title: 'other', tag: '', words: 'needle' },
  ];
  assert.deepEqual(filterTabRows(oneTitle, 'needle').items.map((x) => x.row.id), ['a', 'b']);
});

test('an unmatched query yields an explicit empty result, not the full list', () => {
  const r = filterTabRows(rows, '不存在的标签');
  assert.equal(r.total, 0);
  assert.deepEqual(r.items, []);
  assert.notEqual(matchTabRow('build', rows[0]), null);
  assert.equal(matchTabRow('不存在的标签', rows[0]), null);
});

test('the list reads whatever rows it is given, so a close or rename is reflected', () => {
  const q = 'shell';
  const before = filterTabRows(rows, q);
  // Both titles contain 'shell'; the earlier occurrence (beta, index 5)
  // outscores the later one (alpha, index 6).
  assert.deepEqual(before.items.map((x) => x.row.id), ['t4', 't3']);
  // t4 was closed: the provider now supplies the remaining live rows.
  const afterClose = filterTabRows(rows.filter((r) => r.id !== 't4'), q);
  assert.deepEqual(afterClose.items.map((x) => x.row.id), ['t3']);
  // t4 was renamed: the new title matches, the old one no longer does.
  const renamed = rows.map((r) => (r.id === 't4' ? { ...r, title: 'renamed pane' } : r));
  assert.deepEqual(filterTabRows(renamed, q).items.map((x) => x.row.id), ['t3']);
  assert.deepEqual(filterTabRows(renamed, 'renamed').items.map((x) => x.row.id), ['t4']);
});

test('haystack composes title, tag and words only from the row\'s displayed text', () => {
  assert.deepEqual(rowHaystack({ title: 'a', tag: 'b', words: 'c' }), { title: 'a', tag: 'b', words: 'c' });
  assert.deepEqual(rowHaystack(null), { title: '', tag: '', words: '' });
});

test('substringMatch reports contiguous positions and rejects misses', () => {
  assert.equal(substringMatch('abc', 'x'), null);
  const m = substringMatch('bc', 'abcd');
  assert.deepEqual(m.pos, [1, 2]);
  // whitespace inside the query is ignored, so it still matches contiguously.
  assert.deepEqual(substringMatch('a c', 'ac').pos, [0, 1]);
});

test('matchTabRow highlights only the title and names a non-title field via via', () => {
  const titleHit = matchTabRow('build', rows[0]);
  assert.ok(titleHit.pos.length > 0);
  assert.equal(titleHit.via, '');
  const tagHit = matchTabRow('repo-a', rows[1]);
  assert.deepEqual(tagHit.pos, []);
  assert.equal(tagHit.via, '工作区标记');
  const wordHit = matchTabRow('出错', rows[2]);
  assert.deepEqual(wordHit.pos, []);
  assert.equal(wordHit.via, '状态');
});
