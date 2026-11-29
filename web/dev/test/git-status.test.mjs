import test from 'node:test';
import assert from 'node:assert/strict';
import { applyGitStatus, gitErrorText, unpushedBadge } from '../../js/git-status.js';

test('审计 #4：读取失败保留上次结果，不当作干净，并只报一次新错误', () => {
  const map = new Map([['/r', { branch: 'main', dirty: true }]]);
  let fresh = applyGitStatus(map, [{ root: '/r', files: [], error: 'git status: bad config' }]);
  assert.deepEqual(map.get('/r'), { branch: 'main', dirty: true, error: 'git status: bad config', timedOut: false });
  assert.equal(fresh.length, 1);
  assert.match(gitErrorText(fresh[0]), /读取失败（r）：git status: bad config/);
  fresh = applyGitStatus(map, [{ root: '/r', files: [], error: 'git status: bad config' }]);
  assert.equal(fresh.length, 0, 'same error is not announced twice');
  fresh = applyGitStatus(map, [{ root: '/r', branch: 'main', files: [] }]);
  assert.deepEqual(map.get('/r'), { branch: 'main', dirty: false, unpushed: 0, op: null }, 'recovery clears the error');
  assert.equal(fresh.length, 0);
});

test('超时单独标记', () => {
  const map = new Map();
  const [e] = applyGitStatus(map, [{ root: '/a/big', files: [], error: 'deadline', timedOut: true }]);
  assert.equal(e.timedOut, true);
  assert.match(gitErrorText(e), /读取超时（big），显示的是上次结果/);
});

test('err_proto：摘要进提示，git 原文作为详情带上', () => {
  const map = new Map();
  const [e] = applyGitStatus(map, [{ root: '/x/r', files: [], error: 'Git 不信任这个仓库目录（属主不是当前用户）', detail: "git rev-parse: fatal: detected dubious ownership in repository at '/x/r'", code: 'git_dubious_ownership' }]);
  assert.match(gitErrorText(e), /读取失败（r）：Git 不信任这个仓库目录/);
  assert.equal(e.detail, "git rev-parse: fatal: detected dubious ownership in repository at '/x/r'");
});

test('FT30-01 an operation is kept with its conflicts, and through a failed read', () => {
  const map = new Map();
  applyGitStatus(map, [{ root: '/r', branch: '', files: [{ path: '/r/a', status: 'U' }], operation: { kind: 'rebase', step: 3, total: 7 }, conflicts: 1 }]);
  const op = { kind: 'rebase', step: 3, total: 7, conflicts: 1, files: ['/r/a'], truncated: false };
  assert.deepEqual(map.get('/r').op, op);
  applyGitStatus(map, [{ root: '/r', files: [], error: 'timeout', timedOut: true }]);
  assert.deepEqual(map.get('/r').op, op);
});

test('WF-18：未推送数按目录显示，任务行合计各仓库', () => {
  const map = new Map();
  applyGitStatus(map, [
    { root: '/a/wt', branch: 't', files: [], unpushed: 2 },
    { root: '/b/wt', branch: 't', files: [], unpushed: 1 },
    { root: '/c/main', branch: 'main', files: [], unpushed: 0 },
  ]);
  assert.deepEqual(unpushedBadge(map, { kind: 'root', path: '/a/wt' }), { n: 2, text: '未推送 2', label: '2 个提交未推送' });
  assert.equal(unpushedBadge(map, { kind: 'root', path: '/c/main' }), null);
  assert.equal(unpushedBadge(map, { kind: 'root', path: '/unknown' }), null);
  const task = unpushedBadge(map, { kind: 'task', children: [{ path: '/a/wt' }, { path: '/b/wt' }, { path: '/c/main' }] });
  assert.deepEqual(task, { n: 3, text: '未推送 3', label: '3 个提交未推送（多个仓库合计）' });
  // A read error keeps the last count (never shown as pushed by accident).
  applyGitStatus(map, [{ root: '/a/wt', files: [], error: 'x' }]);
  assert.equal(unpushedBadge(map, { kind: 'root', path: '/a/wt' }).n, 2);
});

test('2026-11 部分检出：sparse 只在非空时进入状态，恢复后清掉', () => {
  const map = new Map();
  applyGitStatus(map, [{ root: '/r', branch: 'feat', files: [], sparse: ['src', 'docs'] }]);
  assert.deepEqual(map.get('/r').sparse, ['src', 'docs']);
  assert.deepEqual(map.get('/r'), { branch: 'feat', dirty: false, unpushed: 0, op: null, sparse: ['src', 'docs'] });
  // A full checkout keeps the old shape (other rows and tests rely on it).
  applyGitStatus(map, [{ root: '/r', branch: 'feat', files: [] }]);
  assert.deepEqual(map.get('/r'), { branch: 'feat', dirty: false, unpushed: 0, op: null });
});
