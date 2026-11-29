import test from 'node:test';
import assert from 'node:assert/strict';
import { opOf, opText, continueCommand, abortConfirm, backupText, agentText, opsOf, agentsInRoot } from '../../js/git-op-model.js';
import { deliverableAgents } from '../../js/manual-agents.js';

const rebase = { kind: 'rebase', step: 3, total: 7, conflicts: 2, files: ['/r/a.go', '/r/d/b*[?].go'], truncated: false };

test('FT30-01 status entry → op: unmerged files, count, truncation; none without operation', () => {
  const files = [{ path: '/r/a.go', status: 'U' }, { path: '/r/x', status: 'M' }];
  assert.equal(opOf({ root: '/r', files }), null);
  assert.deepEqual(opOf({ root: '/r', files, operation: { kind: 'merge' }, conflicts: 1, truncated: true }),
    { kind: 'merge', conflicts: 1, files: ['/r/a.go'], truncated: true });
});

test('FT30-01 badge text for each shape', () => {
  for (const [op, want] of [
    [rebase, 'rebase 中 3/7 · 2 个冲突'],
    [{ kind: 'rebase', step: 0, total: 0, conflicts: 0 }, 'rebase 中'],
    [{ kind: 'merge', conflicts: 1, truncated: true }, '合并中 · 1+ 个冲突'],
    [{ kind: 'cherry-pick', conflicts: 0 }, 'cherry-pick 中'],
    [{ kind: 'am', step: 1, total: 2, conflicts: 0 }, 'git am 中 1/2'],
  ]) assert.equal(opText(op), want);
  assert.equal(opText(rebase, { compact: true }), 'rebase 3/7 · 2 冲突');
  assert.equal(opText({ kind: 'merge', conflicts: 1 }, { compact: true }), '合并中 · 1 冲突');
});

test('FT30-01 actions: continue command, abort confirm, Agent message', () => {
  assert.equal(continueCommand('merge'), 'git merge --continue');
  // BG35-01: no promise that unrelated changes survive; what goes is said per kind.
  assert.deepEqual(abortConfirm({ kind: 'merge' }, '/r', { backup: ['notes.txt'], unstaged: false }), {
    title: '中止合并？',
    body: '会在 /r 执行 git merge --abort，回到开始合并之前的状态：已解决的冲突和这次合并里已经完成的步骤都会丢掉；已暂存（git add）的改动会被重置，没有暂存的改动和未跟踪的文件保留。',
    backup: '下面 1 个文件里的改动不属于这次合并，会先备份，中止后可以恢复：',
    ok: '中止合并',
  });
  const r = abortConfirm(rebase, '/r', { backup: [], unstaged: true });
  assert.equal(r.title, '中止 rebase？');
  assert.equal(r.backup, '');
  assert.match(r.body, /回到开始 rebase 之前的状态：这次 rebase 里已经完成的步骤和所有已跟踪文件的未提交改动（暂存的和没暂存的）都会丢掉；未跟踪的文件保留。$/);
  assert.deepEqual(backupText({ kind: 'merge' }, { ref: 'refs/argo/abort-backup/1', paths: ['a', 'b'] }), {
    body: '2 个不属于这次合并的改动已备份。恢复会把它们写回工作区（不暂存）：',
    later: '以后也可以在仓库根目录执行：git diff --binary refs/argo/abort-backup/1~ refs/argo/abort-backup/1 | git apply',
  });
  assert.equal(agentText(rebase, '/r'), [
    '仓库 /r 的 git rebase 停在第 3/7 个提交。', '有 2 个冲突文件：', '- a.go', '- d/b*[?].go',
    '请解决这些冲突，只 git add 这些冲突文件（不要 git add -A 或 git add .，以免把无关的改动一起暂存），之后执行 git rebase --continue，直到操作完成，再汇报结果。',
    '如果无法安全解决，说明原因并停下，不要执行 git rebase --abort。'].join('\n'));
  assert.match(agentText({ kind: 'merge', conflicts: 0, files: [] }, '/r'), /停在半路。\n没有冲突文件，请检查后执行 git merge --continue/);
});

test('FT30-01 opsOf keeps only roots in an operation, in order', () => {
  const git = new Map([['/a', { op: rebase }], ['/b', { op: null }], ['/c', { op: { kind: 'merge' } }]]);
  assert.deepEqual(opsOf(git, ['/c', '/b', '/a', '/missing']).map((x) => x.root), ['/c', '/a']);
});

// U12: 「让 Agent 解决」 lists the Agents working in the repository, hand-started
// CLIs included (they have no run, so the old `a.run &&` filter dropped them).
test('agentsInRoot: managed and hand-started Agents in the root, the pane\'s own first', () => {
  const terms = new Map([
    ['t1', { id: 't1', ws: 'w', alive: true }],
    ['t2', { id: 't2', ws: 'w', alive: true }],
    ['t3', { id: 't3', ws: 'w', alive: true, unmanaged: { engine: 'codex', name: 'trae-codex', cwd: '/r/a/pkg' } }],
    ['t4', { id: 't4', ws: 'w', alive: true, unmanaged: { engine: 'claude', cwd: '/r/b' } }],
  ]);
  const managed = [{ run: 'r1', terminal: 't1', cwd: '/r/a' }, { run: 'r2', terminal: 't2', cwd: '/r/b' }];
  const list = deliverableAgents(terms, managed, 'w');
  const ctxOf = (a) => (a.cwd.startsWith('/r/a') ? 'root:/r/a' : 'root:/r/b');
  assert.deepEqual(agentsInRoot(list, 'root:/r/a', ctxOf).map((a) => a.terminal), ['t1', 't3']);
  assert.deepEqual(agentsInRoot(list, 'root:/r/b', ctxOf).map((a) => a.terminal), ['t2', 't4']);
  assert.deepEqual(agentsInRoot(list, 'root:/r/a', ctxOf, 'terminal:t3').map((a) => a.terminal), ['t3', 't1'], 'a hand-started pane\'s own Agent leads');
  assert.deepEqual(agentsInRoot(list, 'root:/r/a', ctxOf, 'r1').map((a) => a.terminal), ['t1', 't3']);
  assert.deepEqual(agentsInRoot(list, 'root:/r/c', ctxOf), []);
});
