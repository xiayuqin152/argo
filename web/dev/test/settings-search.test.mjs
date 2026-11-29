// FT52-01 settings search: the matching rules (the DOM side runs in
// e2e-settings-nav.mjs sections 4–5).
import test from 'node:test';
import assert from 'node:assert/strict';
import { queryWords, matchesAll, hitRanges } from '../../js/settings-search.js';

test('every word must be a substring of title, notes or keywords', () => {
  const row = ['出错后自动续跑', '向刚出错的 Agent 发送「继续」', 'resume'];
  for (const [q, want] of [
    ['续跑', true],
    ['自动 继续', true],          // words may hit different texts
    ['AGENT', true],              // case-insensitive
    ['Resume', true],             // keywords count
    ['自续', false],              // no subsequence: 自动续跑 has 自…续, not 「自续」
    ['续跑 检查点', false],       // AND, not OR
    ['*', false], ['[', false], ['?', false], // literal, never a pattern
  ]) assert.equal(matchesAll(queryWords(q), ...row), want, q);
  assert.equal(matchesAll(queryWords('a*b'), 'x a*b y'), true);
  assert.deepEqual(queryWords('  通知 \t Agent  '), ['通知', 'agent']);
});

test('hit ranges cover each occurrence, merged where words overlap', () => {
  assert.deepEqual(hitRanges('自动续跑，续跑次数', ['续跑']), [[2, 4], [5, 7]]);
  assert.deepEqual(hitRanges('Agent 自动续跑', ['自动', '动续']), [[6, 9]]);
  assert.deepEqual(hitRanges('Token 速度', ['token']), [[0, 5]]);
  // Lower-casing İ changes the length: no ranges rather than wrong ones.
  assert.deepEqual(hitRanges('İstanbul 设置', ['设置']), []);
});
