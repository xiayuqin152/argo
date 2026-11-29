import test from 'node:test';
import assert from 'node:assert/strict';
import { projectRootRemovalText } from '../../js/project-root-model.js';

test('directory unregistration confirmation names every registration impact and preservation boundary', () => {
  const text = projectRootRemovalText({
    path: '/repo/main', context: 'root:/repo/main', defaultPath: '/repo/main', nextDefaultPath: '/repo/next',
    workspaces: [{ id: 'w1', name: '需求甲', focus: ['/repo/next'] }],
    tasks: [{ name: 'feat-a', path: '/repo/main/.worktrees/feat-a', context: 'task:feat-a', workspaces: [{ id: 'w1', name: '需求甲' }, { id: 'w2', name: '需求乙' }] }],
    terminals: [], writers: [],
  });
  assert.equal(text.blocked, false);
  assert.equal(text.ok, '解除登记');
  const body = text.body.join('\n');
  for (const expected of [
    '默认目录将从 /repo/main 改为 /repo/next', '1 个工作区的关注目录', '需求甲',
    '任务「feat-a」：/repo/main/.worktrees/feat-a（task:feat-a）', '需求甲」、「需求乙',
    '跨仓库任务的其他目录保留', '原目录上下文 root:/repo/main',
    '物理目录、文件和 Git 不会删除或修改', '历史任务、会话记录、其他项目均不变',
  ]) assert.ok(body.includes(expected), expected);
  assert.ok(!body.includes('活跃写入者'));
});

test('active writers make the plan read-only and identify the terminals to end', () => {
  const text = projectRootRemovalText({
    path: '/repo/main', context: 'root:/repo/main', defaultPath: '/repo/main', nextDefaultPath: '',
    workspaces: [], tasks: [], writers: ['构建 Agent'],
    terminals: [{ id: 't1', title: '构建终端', cwdNow: '/repo/main/src' }],
  });
  assert.equal(text.blocked, true);
  const body = text.body.join('\n');
  assert.ok(body.includes('默认目录 /repo/main 将清空；项目及其工作区保留'));
  assert.ok(body.includes('有 1 个活跃写入者，不能解除登记：「构建 Agent」'));
  assert.ok(body.includes('活跃终端「构建终端」：/repo/main/src'));
  assert.ok(body.includes('先结束对应终端、Agent 或任务'));
});

test('nested worktrees kept by another registration are shown as retained, not removed', () => {
  const text = projectRootRemovalText({
    path: '/repo/main', context: 'root:/repo/main', defaultPath: '/repo/main', nextDefaultPath: '/repo/next',
    workspaces: [], tasks: [{ name: 'nested', path: '/repo/main/worktrees/nested', context: 'task:nested', retained: true, workspaces: [{ id: 'w', name: '需求' }] }],
    terminals: [], writers: [],
  });
  const body = text.body.join('\n');
  assert.ok(body.includes('任务 worktree 位于选中目录或由其派生'));
  assert.ok(body.includes('仍由单独登记或其他仓库保留，不会因本次操作解除'));
});

test('terminal-only plans still block and an untouched default is not announced as changed', () => {
  const text = projectRootRemovalText({
    path: '/repo/extra', context: 'root:/repo/extra', defaultPath: '/repo/main', nextDefaultPath: '/repo/main',
    workspaces: [], tasks: [], writers: [], terminals: [{ id: 't2', title: '', cwd: '/repo/extra' }],
  });
  assert.equal(text.blocked, true);
  const body = text.body.join('\n');
  assert.ok(body.includes('「t2」'));
  assert.ok(!body.includes('默认目录将从'));
});
