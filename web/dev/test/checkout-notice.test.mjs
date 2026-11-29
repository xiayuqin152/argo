// Checkout notices (FT33-03/04). node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { noticeText, currentNotice, rememberSeen } from '../../js/checkout-notice-model.js';

const A = { run: 'a', title: '修复 | 登录' }, B = { run: 'b', title: 'B' };
const at = new Date(2026, 10, 6, 0, 41).toISOString();

test('each kind says what happened, who did it and when', (t) => {
  t.mock.timers.enable({ apis: ['Date'], now: new Date(2026, 10, 6, 12) });
  const sha = 'a'.repeat(40);
  const files = ['h [1]*.go', 'x.go'];
  for (const [n, short, title, action] of [
    [{ kind: 'commit', self: true, owner: B, commit: sha, files, at }, '提交含 B 的 2 个文件', /^你的提交 aaaaaaa 带走了「B」改过的 2 个文件：h \[1\]\*\.go、x\.go（00:41）\n点击查看这次提交$/, 'commit'],
    [{ kind: 'commit', by: A, commit: sha, files, at }, '修复 | 登录 提交了你的 2 个文件', /^「修复 \| 登录」的提交 aaaaaaa 带走了你改过的 2 个文件/, 'commit'],
    [{ kind: 'branch', by: A, from: 'feat/x', to: 'master', at }, '分支 → master', /^分支从 feat\/x 切到了 master（由「修复 \| 登录」执行，00:41）/, 'dismiss'],
    [{ kind: 'stash', by: null, at }, '改动被暂存', /执行者未知，00:41/, 'dismiss'],
    [{ kind: 'reset', to: 'HEAD~1', at }, '工作区被重置', /^工作区被重置到 HEAD~1（执行者未知，00:41）/, 'dismiss'],
    [{ kind: 'discard', by: A, files, at }, '修复 | 登录 撤销了你的 2 个文件', /^「修复 \| 登录」执行了撤销改动（git checkout \/ restore，00:41），你改过的 2 个文件回到了 HEAD：h \[1\]\*\.go、x\.go。这些改动没有提交过\n/, 'dismiss'],
    [{ kind: 'discard', self: true, owner: B, files: [], unchecked: ['x.go'], at }, '撤销了 B 的 1 个文件（部分未核对）', /部分文件未核对（git 查询超时，可能没有被撤销）：x\.go/, 'dismiss'],
    [{ kind: 'update', op: 'pull', by: A, at }, '代码被 pull 更新', /^工作区的代码被 git pull 改了（由「修复 \| 登录」执行，00:41）/, 'dismiss'],
  ]) {
    const t = noticeText(n);
    assert.equal(t.short, short);
    assert.match(t.title, title);
    assert.equal(t.action, action);
  }
  const partial = noticeText({ kind: 'commit', by: A, commit: sha, files: ['x.go'], unchecked: ['y.go'], at });
  assert.equal(partial.short, '修复 | 登录 提交了你的 2 个文件（部分未核对）'); // BG67-01
  assert.match(partial.title, /2 个文件：x\.go、y\.go.*部分文件未核对（git 查询超时，可能已经提交过）：y\.go/);
  assert.equal(noticeText({ kind: 'rebase' }), null);
  const many = noticeText({ kind: 'commit', by: A, commit: sha, files: Array.from({ length: 8 }, (_, i) => `f${i}`), at });
  assert.match(many.title, /f5 等 8 个/);
});

test('the newest unseen notice is shown; seen ids are bounded', () => {
  const list = [{ id: '1', kind: 'branch', from: 'a', to: 'b', at }, { id: '2', kind: 'stash', at }, { id: '3', kind: 'unknown' }];
  assert.equal(currentNotice(list, new Set()).id, '2');
  assert.equal(currentNotice(list, new Set(['2'])).id, '1');
  assert.equal(currentNotice(list, new Set(['1', '2'])), null);
  assert.equal(currentNotice(undefined, new Set()), null);
  assert.deepEqual(rememberSeen(['a', 'b', 'c'], 'b', 3), ['a', 'c', 'b']);
  assert.deepEqual(rememberSeen(['a', 'b', 'c'], 'd', 3), ['b', 'c', 'd']);
});
