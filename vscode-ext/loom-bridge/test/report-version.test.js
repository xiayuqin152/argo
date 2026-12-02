'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { reportVersions, repoOf, checkFiles, driftTitle, git } = require('../report-version');

// BG194-01: the version a report's line numbers were read at is the reviewed
// branch head or commit, never the integration base it names after 基于.
test('reportVersions reads the line-number version fields of the first 20 lines', () => {
  const real = fs.readFileSync(path.join(__dirname, 'fixtures/bughunt_loop191-head.md'), 'utf8'); // the real loop-191 report
  const v = (text) => reportVersions(text).map((x) => [x.sha, x.label, !!x.weak]);
  for (const [text, want] of [
    [real, [['737a9b38', 'fix/ws-delete', false]]],
    ['# 第 192 轮（审 feat/task-admission 4b7b5a44（FT109-01 优先级），分支头 1bbdfdaf，未合入 next · 基于 next d69546ac）',
      [['1bbdfdaf', '分支头', false], ['4b7b5a44', 'feat/task-admission', false]]],
    ['# 第 193 轮（审 fix/int44 7b777eca（目录选择器）、feat/modal-draft 141e17ff（BG171-01），未合入 next · 基于 next d69546ac）',
      [['7b777eca', 'fix/int44', false], ['141e17ff', 'feat/modal-draft', false]]],
    ['分支 `fix/ws-delete`，提交 `a9f3308a`，基线 `613e9e5d`，工作树 x', [['a9f3308a', '提交', false]]],
    ['提交：930438ea feat(review): mark report links', [['930438ea', '提交', false]]],
    ['行号基于 5df97ef5。审 fix/a 1234abc5', [['5df97ef5', '行号基于', false]]], // the template field wins
    // only an integration base: nothing explicit (the caller infers)
    ['报告基于 5df97ef5，main 在 0cba2406', []], ['分支 feat/x，基线 e07cde40', []], ['审 fix/a（未合入）· 基于 integrate/argo-next d69546ac', []],
    // BG194-02: a date is at most a weak candidate, kept only if Git knows it
    ['基于 20261106 的数据，提交 20261106', [['20261106', '提交', true]]], ['提交 deadbeef', [['deadbeef', '提交', true]]],
    ['\n'.repeat(20) + '提交 5df97ef5', []], ['提交 5df97e', []], ['提交 5DF97EF5', []],
  ]) assert.deepEqual(v(text), want, text.slice(0, 60));
});

function repo(t) {
  const dir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-rv-')));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  fs.mkdirSync(path.join(dir, 'repo'));
  let tick = 0;
  // Commits one day apart, so --before can tell them apart.
  let at = '';
  const g = (...a) => execFileSync('git', ['-c', 'user.name=f', '-c', 'user.email=f@x', ...a], { cwd: path.join(dir, 'repo'), encoding: 'utf8',
    env: { ...process.env, GIT_COMMITTER_DATE: at || `2026-11-0${1 + tick} 10:00:00 +0000`, GIT_AUTHOR_DATE: at || `2026-11-0${1 + tick} 10:00:00 +0000` } }).trim();
  const commit = (m, date) => { at = date || ''; g('add', '-A'); g('commit', '-q', '-m', m); if (!date) tick++; at = ''; return g('rev-parse', 'HEAD'); };
  g('init', '-q', '-b', 'main');
  const put = (p, s) => { fs.mkdirSync(path.dirname(path.join(dir, 'repo', p)), { recursive: true }); fs.writeFileSync(path.join(dir, 'repo', p), s); };
  return { dir, g, put, commit, abs: (p) => path.join(dir, 'repo', p) };
}

test('checkFiles compares each file with the named versions', async (t) => {
  const { dir, g, put, commit, abs } = repo(t);
  for (const p of ['a.go', 'same.go', 'r[1]*.go', 'dirty.go', 'gone.go', 'other.go']) put(p, `${p} v1\n`);
  const base = commit('base');
  put('a.go', 'inserted\na.go v1\n'); put('r[1]*.go', 'changed\n'); put('new.go', 'new\n'); put('other.go', 'other v2\n');
  const later = commit('later');
  put('dirty.go', 'uncommitted\n');
  fs.symlinkSync(path.join(dir, 'repo'), path.join(dir, 'link')); // /tmp → /private/tmp on macOS
  g('worktree', 'add', '-q', path.join(dir, 'wt')); // a .git file
  fs.writeFileSync(path.join(dir, 'outside.go'), 'x\n');
  fs.mkdirSync(path.join(dir, '.git')); // an empty .git (this host has one in /tmp) is no checkout
  const files = ['a.go', 'same.go', 'r[1]*.go', 'new.go', 'dirty.go', 'gone.go'].map(abs).concat(path.join(dir, 'link', 'same.go'), path.join(dir, 'wt', 'a.go'), path.join(dir, 'outside.go'));
  fs.rmSync(abs('gone.go')); // BG194-03: deleted after the links were drawn; the others still compare
  put('locked.go', 'x\n'); fs.chmodSync(abs('locked.go'), 0); // unreadable: hash-object fails for it alone
  files.push(abs('locked.go'));
  const got = await checkFiles({ versions: [{ sha: base.slice(0, 8), label: '提交' }] }, files);
  const row = (p) => got.get(p) && [got.get(p).rel, got.get(p).same, !!got.get(p).gone];
  assert.deepEqual(files.map(row), [['a.go', false, false], ['same.go', true, false], ['r[1]*.go', false, false], ['new.go', false, false],
    ['dirty.go', false, false], ['gone.go', false, true], ['same.go', true, false], ['a.go', false, false], undefined, ['locked.go', false, false]]);
  assert.equal(got.get(abs('locked.go')).unknown, true);
  assert.deepEqual([got.get(abs('a.go')).versions, got.get(abs('a.go')).head], [[{ commit: base, label: '提交' }], later]);
  assert.equal(got.get(path.join(dir, 'wt', 'a.go')).root, path.join(dir, 'wt'));
  // Two named versions: a file matching either still lines up.
  const two = await checkFiles({ versions: [{ sha: base, label: 'fix/a' }, { sha: later, label: 'fix/b' }] }, [abs('other.go'), abs('a.go')]);
  assert.deepEqual([two.get(abs('other.go')).same, two.get(abs('a.go')).same, two.get(abs('a.go')).versions.length], [true, true, 2]);
  // The checkout does not have the named commit: nothing says the lines match.
  const none = await checkFiles({ versions: [{ sha: 'abcdef12', label: '提交' }] }, [abs('same.go')]);
  assert.deepEqual([none.get(abs('same.go')).versions, none.get(abs('same.go')).missing, none.get(abs('same.go')).same], [[], 'abcdef12', false]);
  // A Git failure mid-check rejects (the caller asks again later) and passes the literal object names.
  const asked = [];
  await assert.rejects(checkFiles({ versions: [{ sha: base, label: '提交' }] }, [abs('r[1]*.go')], (root, args, input) => {
    asked.push([args[0], input]);
    return args[0] === 'cat-file' ? Promise.reject(new Error('fixture: git died')) : git(root, args, input);
  }), /git died/);
  assert.deepEqual(asked.at(-1), ['cat-file', `${base}:r[1]*.go\n`]);
});

test('checkFiles infers the version from the report time when none is named', async (t) => {
  const { g, put, commit, abs } = repo(t);
  put('a.go', 'v1\n'); put('b.go', 'b\n'); put('c.go', 'c\n');
  const first = commit('first'); // 11-01
  // The report was about an unmerged branch: its commits count too.
  g('checkout', '-q', '-b', 'side'); put('c.go', 'c side\n');
  const side = commit('side', '2026-11-02 11:00:00 +0000');
  g('checkout', '-q', 'main');
  put('a.go', 'v2\n');
  const second = commit('second'); // 11-02
  put('a.go', 'v3\n');
  commit('after the report'); // 11-03
  const before = Date.parse('2026-11-02T12:00:00Z'); // the report was written on 11-02
  const got = await checkFiles({ before }, [abs('a.go'), abs('b.go')]);
  assert.deepEqual(got.get(abs('a.go')).versions, [{ commit: second, label: '推断', inferred: true }]);
  assert.equal(got.get(abs('a.go')).same, false);
  assert.deepEqual([got.get(abs('b.go')).versions[0].commit, got.get(abs('b.go')).same], [first, true]);
  const branch = await checkFiles({ before }, [abs('c.go')]);
  assert.deepEqual([branch.get(abs('c.go')).versions[0].commit, branch.get(abs('c.go')).same], [side, false]);
  // BG194-02: a weak candidate (a date) Git does not know falls back to the inference.
  const weak = await checkFiles({ versions: [{ sha: '20261106', label: '提交', weak: true }], before }, [abs('a.go')]);
  assert.deepEqual(weak.get(abs('a.go')).versions, [{ commit: second, label: '推断', inferred: true }]);
  // Nothing before the report touched the file: no version to compare with.
  const early = await checkFiles({ before: Date.parse('2026-10-01T00:00:00Z') }, [abs('a.go')]);
  assert.deepEqual([early.get(abs('a.go')).versions, early.get(abs('a.go')).same], [[], false]);
});

test('driftTitle names the version, the checkout, a missing commit, an inference or a deleted file', () => {
  const v = (label, inferred) => ({ commit: '5df97ef5aaaa', label, inferred });
  assert.equal(driftTitle({ same: true, versions: [v('提交')], head: 'h' }), '');
  assert.equal(driftTitle({ same: false, versions: [v('fix/ws-delete')], head: '0cba2406bbbb' }), '报告的行号基于 5df97ef5（fix/ws-delete），这个检出在 0cba2406，行号可能已变');
  assert.equal(driftTitle({ same: false, versions: [v('推断', true)], head: '0cba2406bbbb' }), '按报告写成的时间推断行号基于 5df97ef5（推断），这个检出在 0cba2406，行号可能已变');
  assert.equal(driftTitle({ same: false, versions: [], missing: '5df97ef5', head: '0cba2406bbbb' }), '报告的行号基于 5df97ef5，这个仓库里没有这个提交，行号可能已变');
  assert.equal(driftTitle({ same: false, versions: [{ commit: 'c1aaaaaa', label: '提交' }], head: 'c1aaaaaa' }), '报告的行号基于 c1aaaaaa（提交），这个文件在检出里有未提交的改动，行号可能已变');
  assert.equal(driftTitle({ same: false, gone: true, versions: [v('提交')], head: 'h' }), '这个文件已不在检出里');
  assert.equal(driftTitle({ same: false, versions: [], head: 'h' }), ''); // nothing to compare with
});

test('repoOf caches directory lookups and checkFiles batches inferred git log with bounded fallback concurrency', async (t) => {
  const { dir, put, commit, abs } = repo(t);
  const names = Array.from({ length: 12 }, (_, i) => `pkg/sub/f${i}.go`);
  for (const p of names) put(p, `${p}\n`);
  commit('init');
  fs.symlinkSync(path.join(dir, 'repo'), path.join(dir, 'alias'));
  fs.writeFileSync(path.join(dir, 'outside.go'), 'x\n');

  const cache = new Map();
  const r1 = repoOf(abs(names[0]), cache);
  assert.equal(r1.rel, 'pkg/sub/f0.go');
  assert.equal(cache.get(path.dirname(abs(names[0]))), path.join(dir, 'repo'));
  assert.equal(repoOf(path.join(dir, 'outside.go'), cache), null);
  assert.equal(cache.get(dir), null);

  // Batched lookup resolves all 12 files + symlink alias in a single git log subprocess.
  const logCalls = [];
  const allFiles = names.map(abs).concat(path.join(dir, 'alias', names[0]));
  const got = await checkFiles({ before: Date.parse('2026-11-05T00:00:00Z') }, allFiles, async (root, args, input) => {
    if (args[0] === 'log') logCalls.push(args);
    return git(root, args, input);
  });
  assert.equal(logCalls.length, 1, '12 files + symlink alias resolve in 1 batched git log');
  assert.ok(logCalls[0].indexOf('--exclude=refs/argo/*') >= 0 && logCalls[0].indexOf('--exclude=refs/argo/*') < logCalls[0].indexOf('--all'),
    '--exclude=refs/argo/* precedes --all');
  assert.equal(got.get(abs(names[0])).same, true);
  assert.equal(got.get(path.join(dir, 'alias', names[0])).same, true);

  // Fallback bounded concurrency when batch walk fails or stops at -n 500 with unresolved older files.
  let active = 0, maxActive = 0;
  const fallbackRels = [];
  const gotFallback = await checkFiles({ before: Date.parse('2026-11-05T00:00:00Z') }, allFiles, async (root, args, input) => {
    if (args[0] === 'log' && args.includes('--name-only')) throw new Error('simulate batch overflow');
    if (args[0] === 'log') {
      fallbackRels.push(args.at(-1));
      active++;
      if (active > maxActive) maxActive = active;
      await new Promise((r) => setTimeout(r, 15));
      active--;
    }
    return git(root, args, input);
  });
  assert.equal(fallbackRels.length, names.length, 'symlink alias shares per-file fallback with real path');
  assert.ok(maxActive >= 2 && maxActive <= 6, `bounded fallback concurrency: got maxActive=${maxActive}`);
  assert.equal(gotFallback.get(abs(names[0])).same, true);
});

test('WPBV-03: --exclude=refs/argo/* ignores checkpoint/rescue refs while resolving unmerged branches', async (t) => {
  const { g, put, commit, abs } = repo(t);
  put('a.go', 'v1\n'); put('b.go', 'b1\n');
  const base = commit('base'); // 11-01
  // Create a commit on an unmerged branch (should be seen) and an Argo checkpoint ref (must be ignored).
  g('checkout', '-q', '-b', 'feat/branch');
  put('b.go', 'b2\n');
  const feat = commit('feat', '2026-11-02 09:00:00 +0000');
  g('checkout', '-q', 'main');
  g('checkout', '-q', '--orphan', 'tmp-ckpt');
  put('a.go', 'checkpoint-only\n');
  const ckpt = commit('checkpoint', '2026-11-02 10:00:00 +0000');
  g('update-ref', 'refs/argo/checkpoints/r1', ckpt);
  g('checkout', '-q', 'main');
  g('branch', '-D', 'tmp-ckpt');

  const before = Date.parse('2026-11-02T12:00:00Z');
  const got = await checkFiles({ before }, [abs('a.go'), abs('b.go')]);
  assert.equal(got.get(abs('a.go')).versions[0].commit, base, 'refs/argo/checkpoints/* is excluded');
  assert.equal(got.get(abs('b.go')).versions[0].commit, feat, 'unmerged feature branch commit is still resolved');
});

test('batched inferred git log passes --cc so conflict-resolving and amended merges resolve accurately', async (t) => {
  const { g, put, commit, abs } = repo(t);
  put('a.go', 'v1\n'); put('b.go', 'b1\n');
  commit('base'); // 11-01

  // Side branch modifies a.go (will conflict) and b.go (clean merge).
  g('checkout', '-q', '-b', 'side');
  put('a.go', 'side-a\n'); put('b.go', 'side-b\n');
  const sideCommit = commit('side'); // 11-02

  // Main modifies a.go so merging side creates a conflict.
  g('checkout', '-q', 'main');
  put('a.go', 'main-a\n');
  commit('main-a'); // 11-03

  // Conflict-resolving merge that resolves a.go and introduces c.go.
  try { g('merge', '--no-commit', 'side'); } catch { /* expected merge conflict */ }
  put('a.go', 'resolved-a\n');
  put('c.go', 'added-in-merge\n');
  const mergeCommit = commit('merge-conflict'); // 11-04

  // Clean merge of disjoint files d.go and e.go: clean merge commit must stay omitted.
  g('checkout', '-q', '-b', 'clean-side');
  put('d.go', 'd1\n');
  const cleanSide = commit('clean-side'); // 11-05
  g('checkout', '-q', 'main');
  put('e.go', 'e1\n');
  const mainE = commit('main-e'); // 11-06
  g('merge', '--no-ff', '-q', '-m', 'clean-merge', 'clean-side');

  const logCalls = [];
  const before = Date.parse('2026-11-10T00:00:00Z');
  const files = ['a.go', 'b.go', 'c.go', 'd.go', 'e.go'].map(abs);
  const got = await checkFiles({ before }, files, async (root, args, input) => {
    if (args[0] === 'log') logCalls.push(args);
    return git(root, args, input);
  });

  assert.equal(logCalls.length, 1, 'multiple files resolve in 1 batched git log call');
  assert.ok(logCalls[0].includes('--cc'), 'batched git log includes --cc for merge commits');
  assert.equal(got.get(abs('a.go')).versions[0].commit, mergeCommit, 'conflict-resolved file resolves to merge commit');
  assert.equal(got.get(abs('a.go')).same, true, 'unchanged conflict-resolved file has no false drift warning');
  assert.equal(got.get(abs('c.go')).versions[0].commit, mergeCommit, 'file introduced in merge commit resolves to merge commit');
  assert.equal(got.get(abs('c.go')).same, true);
  assert.equal(got.get(abs('b.go')).versions[0].commit, sideCommit, 'non-conflicting file from merged branch resolves to side commit');
  assert.equal(got.get(abs('b.go')).same, true);
  assert.equal(got.get(abs('d.go')).versions[0].commit, cleanSide, 'clean merge omits unchanged d.go and resolves to clean-side');
  assert.equal(got.get(abs('e.go')).versions[0].commit, mainE, 'clean merge omits unchanged e.go and resolves to main-e');
});

