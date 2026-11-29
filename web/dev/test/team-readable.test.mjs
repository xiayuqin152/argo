import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, settle } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };
const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
// Native details expose only their summary while closed. This checks the
// disclosure boundary in the inert DOM, not browser layout or pixel output.
function visibleText(node) {
  if (!node.tagName) return node.textContent;
  if (node.tagName === 'details' && !node.open) return visibleText(node.querySelector('summary'));
  return node.children.map(visibleText).join('');
}

test('board state appears once; long names, execution, role and distinct findings remain available', async t => {
  const members = sampleMembers(3, 0).slice(0, 3);
  members[0].name = 'integrate-final-tab-ui-approval-and-test-' + 'long-unbroken-title'.repeat(8);
  members[0].task = { ...members[0].task, state: 'done', outcome: 'partial', role: 'reviewer', rounds: 3, round: 3,
    progress: '', reportError: 'worker 部分完成' };
  members[1].task = { ...members[1].task, outcome: 'protocol_error', role: 'coder', protocolError: 'P1：结果缺少验收记录' };
  members[2].task = { ...members[2].task, state: 'done', outcome: 'reported_done', report: { status: 'done', summary: '完成验收，等待独审' } };
  const f = await teamFixture({ members }), p = f.createPane({ teamLayout: 'board' });
  t.after(() => p.dispose()); await flush();
  const card = byKey(p, 'member:' + members[0].id);
  for (const text of [card.textContent, card.getAttribute('aria-label')]) {
    assert.equal(text.split('worker 部分完成').length - 1, 1);
    assert.ok(text.includes(members[0].name));
    assert.match(text, /L1 · reviewer/);
  }
  const name = card.querySelector('.team-worker-name'), round = card.querySelector('.team-worker-round');
  assert.equal(name.parentElement, card, 'title uses the card width rather than sharing it with the round');
  assert.notEqual(round.parentElement, name.parentElement);
  assert.equal(name.title, members[0].name, 'unclipped name is available without selecting the card');
  assert.equal(card.title, `执行：${members[0].task.id}\n${members[0].task.reportError}`, 'preserve the existing report-error tooltip');
  const warning = byKey(p, 'member:' + members[1].id);
  assert.match(warning.textContent, /执行中/); assert.match(warning.textContent, /协议错误/);
  assert.match(warning.textContent, /P1：结果缺少验收记录/);
  assert.match(warning.getAttribute('aria-label'), /P1：结果缺少验收记录/);
  assert.match(byKey(p, 'member:' + members[2].id).textContent, /未验收 · 未合并/);
  f.dispatch(card, 'keydown', { key: 'Enter' }); await flush();
  assert.equal(p.selected, members[0].id);
  assert.equal(p.member.data.task.id, members[0].task.id);
});

for (const layout of ['board', 'list']) test(`${layout}: result, decisions and verification precede folded instructions and file inventory`, async t => {
  const members = sampleMembers(1, 0).slice(0, 1), member = members[0];
  const assigned = ('完整任务目标与共用调度规则。\n'.repeat(1200)) + '<script>literal goal only</script>';
  member.task = { ...member.task, state: 'done', outcome: 'partial', unacked: 2, verifyMismatch: 1,
    question: { id: 'question-exact-round', question: { text: '请 Lead 决定 P1 修复范围' } },
    blockers: ['P2：等待上游答复'], reportFile: '/fixture/argo/research/report.md',
    artifacts: [{ path: 'research/result.md', label: '结果产物' }],
    guard: { summary: '新增 1 处跳过测试', total: 1, hits: [{ path: 'case.test.mjs', line: 3, text: 'test.skip' }] },
    check: { state: 'failed', command: 'node check.mjs', exitCode: 1, tail: ['P1 check assertion failed'] },
    crosscheck: [{ found: 'unknown' }, { found: 'failed', exitCode: 1 }],
    report: { status: 'partial', summary: 'P1：仍需独审；P2：保留失败证据。',
      changed: Array.from({ length: 40 }, (_, i) => `src/changed-${i}.js`),
      verified: [{ cmd: 'node offline-check.mjs', ok: true }, { cmd: 'node original-red.mjs', ok: false }],
      blockers: ['P2 报告阻塞未解决'], assumptions: ['仅离线 DOM 验证'] },
  };
  const f = await teamFixture({ members, editor: true });
  f.state.member = async () => ({ ...memberDetail(member), assigned,
    process: [{ type: 'steps', steps: [{ Text: '读取源码与旧证据' }, { Text: '运行离线验收' }] }] });
  const p = f.createPane({ memberId: member.id, teamLayout: layout });
  t.after(() => p.dispose()); await flush();
  const detail = byKey(p, 'team-selection'), content = byKey(p, 'member-content');
  const card = content.querySelector('.task-card'), goal = content.querySelector('.team-member-goal');
  const process = content.querySelector('.team-member-process'), files = card.querySelector('.tc-files');
  const verify = card.querySelector('[aria-label="验收命令"]');
  for (const folded of [goal, process, files, card.querySelector('.tc-execution')]) {
    assert.equal(folded.tagName, 'details'); assert.ok(!folded.open);
    assert.equal(folded.children[0].tagName, 'summary', 'native keyboard-accessible disclosure');
    assert.ok(folded.dataset.key); assert.ok(folded.children[0].dataset.key, 'reading/focus retention keys');
  }
  assert.ok(content.children.indexOf(card) < content.children.indexOf(goal));
  assert.ok(content.children.indexOf(card) < content.children.indexOf(process));
  assert.ok(card.children.indexOf(verify) < card.children.indexOf(files));
  const visible = visibleText(detail);
  assert.equal(content.querySelector('.dr-assigned'), null, 'workspace has one copy of the assigned goal');
  for (const expected of ['worker 汇报：' + member.task.report.summary, '请 Lead 决定 P1 修复范围',
    'P2：等待上游答复', 'P2 报告阻塞未解决', 'Argo 复核：失败', '累计工作树：待复核文本匹配',
    '未确认 2', '自报与过程不一致 1 条', 'node offline-check.mjs', 'node original-red.mjs',
    '无法核对', '过程里找到 · 失败', '报告文件', '结果产物']) assert.ok(visible.includes(expected), expected);
  assert.equal(visible.split('worker 部分完成').length - 1, 1, 'only current state is expanded');
  assert.ok(!visible.includes('完整任务目标与共用调度规则'));
  assert.ok(!visible.includes('changed-39.js'));
  assert.equal(goal.querySelector('p').textContent, assigned, 'full raw goal is preserved verbatim');
  assert.equal(goal.querySelector('script'), null, 'instructions stay literal text');
  goal.open = true; files.open = true; process.open = true;
  assert.ok(visibleText(detail).includes(assigned));
  assert.equal(files.querySelectorAll('.list-row').length, 40);
  assert.match(visibleText(process), /读取源码与旧证据/);
  const ack = card.querySelectorAll('.tc-badge').find(node => node.textContent === '未确认 2');
  assert.match(ack.title, /收件不代表验收/);
  const calls = f.calls.length;
  p.renderSummary();
  assert.equal(byKey(p, 'member-content'), content, 'display changes preserve the retained full member');
  for (const folded of [goal, files, process]) assert.equal(folded.open, true);
  assert.equal(f.calls.length, calls, 'reading disclosures sends no request or acknowledgement');
  f.dispatch(card.querySelectorAll('button').find(node => node.textContent === '结果产物'), 'click'); await flush();
  assert.equal(f.calls.at(-1)[0], 'previewArtifact');
  assert.equal(f.calls.at(-1)[1].path, '/fixture/argo/research/result.md');
  assert.equal(member.task.unacked, 2);
  await p.loadMember(member.id); await flush();
  const refreshed = byKey(p, 'member-content');
  assert.notEqual(refreshed, content);
  for (const selector of ['.team-member-goal', '.team-member-process', '.tc-files']) {
    assert.equal(refreshed.querySelector(selector).open, true, 'a fresh response retains same-execution disclosure state');
  }
});

test('ordinary member detail still displays its assigned task through the original extension', async t => {
  const f = await teamFixture({ members: sampleMembers(1, 0).slice(0, 1) });
  f.card.leader = false;
  f.state.agent = async () => ({ ...f.detail(), leader: false });
  f.state.member = async () => ({ ...memberDetail(f.card.members[0]), assigned: '原有普通成员任务说明', assignedTask: 'native-task' });
  const p = f.createPane({ memberId: f.card.members[0].id });
  t.after(() => p.dispose()); await flush();
  const assigned = p.body.querySelector('.dr-assigned');
  assert.ok(assigned); assert.match(assigned.textContent, /原有普通成员任务说明/);
  assert.match(assigned.textContent, /native-task/);
  assert.equal(p.body.querySelector('.team-member-goal'), null);
});

test('live progress stays outside retained disclosures when the full member refresh fails', async t => {
  const members = sampleMembers(1, 0).slice(0, 1);
  const f = await teamFixture({ members }), p = f.createPane({ memberId: members[0].id, teamLayout: 'board' });
  t.after(() => p.dispose()); await flush();
  const content = byKey(p, 'member-content'), goal = content.querySelector('.team-member-goal');
  goal.open = true;
  f.card.members = [{ ...members[0], task: { ...members[0].task, progress: '最新进展：等待 P2 决定' } }];
  p.onAgents(new Set(['lead']));
  f.state.member = async () => { throw new Error('fixture refresh unavailable'); };
  await p.loadMember(members[0].id); await flush();
  assert.equal(byKey(p, 'member-content'), content);
  assert.equal(goal.open, true);
  const visible = visibleText(byKey(p, 'team-selection'));
  assert.match(visible, /最新进展：等待 P2 决定/);
  assert.match(visible, /fixture refresh unavailable/);
});
