// FT17-01 复制摘要: the Markdown built from the session pane's data.
import test from 'node:test';
import assert from 'node:assert/strict';
import { summaryMarkdown, clipChars, codeSpan, checkStep, verifySteps, GOAL_CHARS, MAX_FILES } from '../../js/worksummary-model.js';

// Shapes as loomd sends them: process steps are model.Entry (Go field names).
const detail = {
  userTurns: [{ nativeId: 'u1', text: '修复登录失败\n顺便补测试' }, { nativeId: 'u2', text: '第二条不算目标' }],
  plan: { items: [{ text: '定位', status: 'done' }, { text: '修复', status: 'in_progress' }, { text: '补测试', status: 'pending' }] },
  changes: [{ path: '/r/internal/auth/login.go', rel: 'internal/auth/login.go', kind: 'update', added: 12, removed: 3 }, { rel: 'old.go', kind: 'delete', added: 0, removed: 40 }],
  process: [
    { type: 'message', role: 'user', text: '修复登录失败' },
    { type: 'steps', steps: [{ Text: '读 login.go', ended: true }, { Text: '跑测试 ./internal/auth', ended: true, failed: true }, { Text: '改 login.go', ended: true }] },
    { type: 'steps', steps: [{ Text: '跑测试 ./internal/auth', ended: true }, { Text: '$ ninja -C out', ended: true, failed: true }, { Text: '编译' }] },
  ],
};

test('the summary lists goal, plan, files, commits and checks in order', () => {
  const commits = { repo: '/r', earlier: true, items: [{ sha: '0123456789abcdef0123456789abcdef01234567', subject: 'fix(auth): retry token', action: 'amend', others: [{ run: 'r2', title: '别的 Agent' }] },
    { sha: 'fedcba9876543210fedcba9876543210fedcba98', subject: 'test: login', action: 'commit' }] };
  const md = summaryMarkdown({ title: '修复 | 登录失败', detail: { ...detail, commits }, plan: detail.plan });
  assert.equal(md, `# 修复 | 登录失败

## 目标

> 修复登录失败
> 顺便补测试

## 计划（1/3）

- ✓ 定位
- ✗ 修复（进行中）
- ✗ 补测试

## 改动文件（2）

- \`internal/auth/login.go\` +12 −3
- \`old.go\` +0 −40（删除）

## 提交

- \`012345678\` fix(auth): retry token（已修改提交，可能是 别的 Agent 的）
- \`fedcba987\` test: login
- 更早的提交未计入：只读了最近 200 条 reflog

## 验证

- 跑测试 ./internal/auth ×2：通过（之前失败 1 次）
- $ ninja -C out：失败
- 编译：结果未记录

（结果未记录：命令还在运行，或这个 CLI 不报告命令结果）
`);
});

test('sections without data are left out; a failed commit read says so', () => {
  assert.equal(summaryMarkdown({ title: '', detail: { commits: { repo: '/r', items: [] } } }), '# Agent 工作摘要\n');
  assert.match(summaryMarkdown({ title: 't', detail: { commits: { repo: '/r', items: [], error: '读不到 /r 的\ngit 目录' } } }), /## 提交\n\n- 提交记录读取失败：读不到 \/r 的 git 目录\n$/);
});

test("the goal is the user's own first message, not Argo's automatic 继续", () => {
  const detail = { userTurns: [{ nativeId: 'a', text: '继续', by: 'argo', reason: 'error_resume' }, { nativeId: 'u', text: '修复登录' }] };
  assert.match(summaryMarkdown({ title: 't', detail }), /## 目标\n\n> 修复登录\n/);
  assert.doesNotMatch(summaryMarkdown({ title: 't', detail: { userTurns: [detail.userTurns[0]] } }), /## 目标/);
});

test('the goal keeps whole characters at the 200-character cut', () => {
  const emoji = '😀'.repeat(GOAL_CHARS + 1); // two UTF-16 units each
  assert.equal(clipChars(emoji, GOAL_CHARS), '😀'.repeat(GOAL_CHARS) + '…');
  assert.equal(clipChars('中'.repeat(GOAL_CHARS), GOAL_CHARS), '中'.repeat(GOAL_CHARS));
  assert.equal(clipChars(null, 5), '');
});

test('more than 20 files fold into 另 N 个; odd file names stay literal code', () => {
  const changes = Array.from({ length: MAX_FILES + 3 }, (_, i) => ({ rel: i ? `f${i}.go` : 'a*b?[c].go', added: 1, removed: 0 }));
  const md = summaryMarkdown({ title: 't', detail: { changes } });
  assert.match(md, /## 改动文件（23）\n\n- `a\*b\?\[c\]\.go` \+1 −0\n/);
  assert.equal((md.match(/^- `/gm) || []).length, MAX_FILES);
  assert.match(md, /- 另 3 个文件\n$/);
  for (const [raw, want] of [['a`b', '``a`b``'], ['`x', '`` `x ``'], ['plain', '`plain`']]) assert.equal(codeSpan(raw), want);
});

test('check steps: argo descriptions and raw build/test commands only', () => {
  for (const t of ['跑测试', '跑测试 ./x', '编译', '检查代码', '$ ctest -j4', '$ cd out && ninja', '$ npm run lint', '$ python3 -m pytest -q']) assert.ok(checkStep(t), t);
  for (const t of ['读 make.go', '改 a.go', '$ ls', '$ git status', '编译器说明', '', undefined]) assert.equal(checkStep(t), false, String(t));
});

test('without process blocks the recent steps (newest first, grouped) are used', () => {
  const steps = [{ text: '编译', count: 1 }, { text: '跑测试 ./a', count: 2 }, { text: '读 a.go', count: 1 }];
  assert.deepEqual(verifySteps({ steps }), [{ text: '跑测试 ./a', count: 2, failures: 0, result: '' }, { text: '编译', count: 1, failures: 0, result: '' }]);
  assert.deepEqual(verifySteps({ process: [{ type: 'message' }], steps: [] }), []);
});

test('FT175-01: a workspace-root lead lists its commits per repository', () => {
  const sha = (c) => c.repeat(40);
  const md = summaryMarkdown({ title: 't', detail: { commits: { repo: '', items: [], groups: [
    { repo: '/ws/repos/pack/main', name: 'pack/main', items: [{ sha: sha('a'), subject: 'idl fix', action: 'commit' }] },
    { repo: '/ws/repos/style/main', name: 'style/main', items: [], error: '读不到' },
  ] } } });
  assert.match(md, /## 提交\n\n- pack\/main：`aaaaaaa\w*` idl fix\n- style\/main：提交记录读取失败：读不到\n$/);
});
