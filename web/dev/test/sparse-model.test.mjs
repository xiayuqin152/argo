// Sparse checkout (部分检出) model decisions: the create dialogs' choices,
// the settings editor's validation and the card/manager labels. Pure
// functions only.
import test from 'node:test';
import assert from 'node:assert/strict';
import * as S from '../../js/sparse-model.js';

test('parseDirs splits lines and commas, dropping blanks and duplicates', () => {
  assert.deepEqual(S.parseDirs(''), []);
  assert.deepEqual(S.parseDirs(' src \n\ndocs, src\n'), ['src', 'docs']);
  assert.deepEqual(S.parseDirs('a,b,c'), ['a', 'b', 'c']);
});

test('dirsError mirrors the daemon rules', () => {
  assert.equal(S.dirsError(['src', 'internal/worktreesetup']), '');
  assert.match(S.dirsError(['/etc']), /绝对路径/);
  assert.match(S.dirsError(['C:\\repo']), /绝对路径/);
  assert.match(S.dirsError(['a/../b']), /仓库外/);
  assert.match(S.dirsError(['..']), /仓库外/);
  assert.match(S.dirsError(['.git']), /\.git/);
  assert.match(S.dirsError(['src/*']), /保留字符/);
  assert.match(S.dirsError(['!src']), /保留字符/);
});

test('commonPresetNames keeps only names every repository defines', () => {
  const a = { sparsePresets: [{ name: 'go', paths: ['src'] }, { name: 'web', paths: ['web'] }] };
  const b = { sparsePresets: [{ name: 'go', paths: ['pkg'] }] };
  assert.deepEqual(S.commonPresetNames([a, b]), ['go']);
  assert.deepEqual(S.commonPresetNames([a]), ['go', 'web']);
  assert.deepEqual(S.commonPresetNames([]), []);
  assert.deepEqual(S.commonPresetNames([a, {}]), []);
  assert.deepEqual(S.commonPresetNames([a, null]), []);
});

test('presetPaths returns the saved set or nothing', () => {
  const cfg = { sparsePresets: [{ name: 'go', paths: ['src', 'pkg'] }] };
  assert.deepEqual(S.presetPaths(cfg, 'go'), ['src', 'pkg']);
  assert.deepEqual(S.presetPaths(cfg, 'nope'), []);
  assert.deepEqual(S.presetPaths(null, 'go'), []);
});

test('sparseRoots reads the git status map', () => {
  const git = new Map([
    ['/a', { sparse: ['src', 'docs'] }],
    ['/b', { branch: 'main' }],
    ['/c', { sparse: [] }],
  ]);
  assert.deepEqual(S.sparseRoots(git, ['/a', '/b', '/c']), [{ root: '/a', dirs: ['src', 'docs'] }]);
  assert.deepEqual(S.sparseRoots(git, ['/missing']), []);
  assert.deepEqual(S.sparseRoots(null, ['/a']), []);
});

test('sparseLabel and sparseTitle name the set without flooding the row', () => {
  assert.equal(S.sparseLabel([]), '');
  assert.equal(S.sparseLabel([{ root: '/a', dirs: ['src', 'docs'] }]), '部分检出：src、docs');
  assert.equal(S.sparseLabel([{ root: '/a', dirs: ['src', 'docs', 'web'] }]), '部分检出：src、docs…等 3 个');
  assert.equal(S.sparseLabel([{ root: '/a', dirs: ['src'] }, { root: '/b', dirs: ['pkg'] }]), '部分检出：src（另有 1 个仓库）');
  assert.equal(S.sparseTitle([{ root: '/a', dirs: ['src', 'docs'] }, { root: '/b', dirs: ['pkg'] }]), '/a：src、docs\n/b：pkg');
});
