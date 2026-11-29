// Pure-model tests for the parallel-worktree merge precheck (featscan4 #5).
import test from 'node:test';
import assert from 'node:assert/strict';
import { mergeBadge, sameFileHints, sameFileBadge, precheckSummary, warningsFor } from '../../js/worktree-precheck-model.js';

const precheck = {
  supported: true,
  merges: [
    { path: '/r/a', branch: 'feat/a', head: 'h1', base: 'main', supported: true, clean: false, conflicts: ['shared.txt', 'other.txt'] },
    { path: '/r/b', branch: 'feat/b', head: 'h2', base: 'main', supported: true, clean: true, conflicts: [] },
    { path: '/r/c', branch: 'feat/c', head: 'h3', base: 'main', supported: true, clean: false, error: '目标基准分支无法解析' },
  ],
  sameFiles: [
    { path: 'shared.txt', worktrees: ['/r/a', '/r/b'] },
    { path: 'solo.txt', worktrees: ['/r/a'] },
  ],
};

test('mergeBadge flags predicted conflicts with the file count', () => {
  const bad = mergeBadge({ path: '/r/a' }, precheck);
  assert.equal(bad.tone, 'warn');
  assert.match(bad.text, /合并冲突 2/);
  assert.match(bad.title, /shared\.txt/);
  const clean = mergeBadge({ path: '/r/b' }, precheck);
  assert.equal(clean.tone, 'ok');
  assert.match(clean.text, /合并干净/);
});

test('mergeBadge reports an unreadable row as a warning, not a clean merge', () => {
  const b = mergeBadge({ path: '/r/c' }, precheck);
  assert.equal(b.tone, 'warn');
  assert.match(b.text, /预检不可用/);
});

test('mergeBadge is null for unknown paths and an unsupported git', () => {
  assert.equal(mergeBadge({ path: '/r/nope' }, precheck), null);
  const old = { supported: false, merges: [{ path: '/r/a', supported: false, clean: false }] };
  assert.equal(mergeBadge({ path: '/r/a' }, old), null);
});

test('sameFileHints lists only the overlaps naming this worktree', () => {
  const hints = sameFileHints('/r/a', precheck);
  assert.equal(hints.length, 2);
  const shared = hints.find((h) => h.file === 'shared.txt');
  assert.deepEqual(shared.others, ['/r/b']);
  assert.deepEqual(shared.worktrees, ['/r/a', '/r/b']);
  // /r/b only shares shared.txt, not the single-owner solo.txt.
  assert.deepEqual(sameFileHints('/r/b', precheck).map((h) => h.file), ['shared.txt']);
  assert.deepEqual(sameFileHints('/r/zzz', precheck), []);
});

test('sameFileBadge counts the overlapping files', () => {
  const b = sameFileBadge('/r/a', precheck);
  assert.equal(b.tone, 'warn');
  assert.match(b.text, /同改 2/);
  assert.match(b.title, /shared\.txt/);
  assert.equal(sameFileBadge('/r/zzz', precheck), null);
});

test('precheckSummary counts conflicting worktrees and same-file sets', () => {
  const text = precheckSummary(precheck);
  assert.match(text, /预测冲突的工作树 1 个/);
  assert.match(text, /同改文件 2 个/);
  const unsupported = precheckSummary({ supported: false, merges: [], sameFiles: [] });
  assert.match(unsupported, /未做合并预测/);
});

test('warningsFor names only the rows whose path is in the warning', () => {
  const withWarnings = {
    ...precheck,
    warnings: [
      '工作树 /r/a 的分支改动未计入同改预警，只剩未提交改动（git diff 失败）：boom',
      '工作树 /r/b 的未提交改动未计入同改预警，只剩分支改动（git status 失败）：boom',
    ],
  };
  assert.deepEqual(warningsFor('/r/a', withWarnings), [withWarnings.warnings[0]]);
  assert.deepEqual(warningsFor('/r/b', withWarnings), [withWarnings.warnings[1]]);
  assert.deepEqual(warningsFor('/r/c', withWarnings), []);
  assert.deepEqual(warningsFor('/r/a', { warnings: undefined }), []);
  assert.deepEqual(warningsFor('/r/a', null), []);
});
