// FT68-01 hook failure / restart, FT70-03 handed-back result. node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { hookFailureTitle, restartBlock, retryResume, restartFailText, foldResult, resultQuote, RESULT_LINES, saidParts, workflowLine, runningWorkflows, orderWorkflowMembers, workflowGroup, memberDuration, TASK_LINES } from '../../js/agent-insight-model.js';

test('resultQuote masks credentials before adding Markdown quote markers', () => {
  const secret = 'SyntheticAa1234567890Zz0987654321';
  const pem = '-----BEGIN PRIVATE KEY-----\n' + 'a'.repeat(64) + '\n-----END PRIVATE KEY-----';
  const text = resultQuote('password=' + secret, { text: pem, partial: true, reason: 'password=' + secret });
  assert.ok(!text.includes(secret));
  assert.ok(!text.includes('a'.repeat(64)));
  assert.ok(text.includes('***'));
});

test('the hook failure line names the event, time and stderr', () => {
  assert.equal(hookFailureTitle({ event: 'Stop', at: 'T', stderr: 'argo: not found' }, (t) => `@${t}`), 'Stop 钩子失败（@T）：argo: not found');
  assert.equal(hookFailureTitle(null), '');
});

test('restart needs a live terminal, a resumable engine, a native session and its CLI', () => {
  const card = { terminal: 't', engine: 'claude' };
  const d = { session: 's', profile: 'Mycc' };
  const profiles = [{ name: 'mycc', command: 'mycc', available: true }, { name: 'Gone', command: 'gone', available: false }];
  for (const [c, dd, want] of [
    [card, d, ''],
    [card, { ...d, profile: 'MYCC' }, ''],
    [{ ...card, engine: 'codex' }, d, ''],
    [{ ...card, terminal: '' }, d, '终端已关闭，请用「重新打开」'],
    [{ ...card, engine: 'gemini' }, d, '只能重启 Claude Code、Codex 和它们的包装器'],
    [card, { ...d, session: '' }, '还没有可接着的原生会话'],
    [card, { ...d, profile: 'Gone' }, 'CLI 配置「Gone」已经不在或不可用'],
    [card, { ...d, profile: 'deleted' }, 'CLI 配置「deleted」已经不在或不可用'],
  ]) assert.equal(restartBlock(c, dd, profiles), want);
});

test('BG99-01: only the closed run still writing the session is waited for', () => {
  assert.equal(retryResume({ status: 409, body: { run: 'r1' } }, 'r1'), true);
  for (const e of [
    { status: 409, body: { error: 'Orca 占着' } },        // outside Argo
    { status: 409, body: { run: 'r2' } },                 // another run
    { status: 409, body: { terminal: 't9', run: 'r1' } }, // jump there instead
    { status: 404 },
  ]) assert.equal(retryResume(e, 'r1'), false);
});

test('BG99-02: a failure after the kill says the session can be resumed again', () => {
  assert.equal(restartFailText('调研', '没有这个会话'), '重启「调研」失败：没有这个会话。Agent 已结束，会话还在，可以再次恢复');
});

test('a result folds past 20 lines and opens whole', () => {
  const lines = (n) => Array.from({ length: n }, (_, i) => `第 ${i + 1} 行`).join('\n');
  assert.deepEqual(foldResult(lines(RESULT_LINES) + '\n\n', false), { text: lines(RESULT_LINES), hidden: 0 });
  assert.deepEqual(foldResult(lines(25), false), { text: lines(20), hidden: 5 });
  assert.deepEqual(foldResult(lines(25), true), { text: lines(25), hidden: 0 });
});

test('the quote says where it came from and quotes every line', () => {
  assert.equal(resultQuote('调研', { text: '结论\n\n细节\n' }), '子 Agent「调研」交回的结果：\n> 结论\n>\n> 细节\n\n');
  assert.equal(resultQuote('调研', { text: '半句', partial: true, reason: '被中断' }), '子 Agent「调研」交回的结果（未完成：被中断）：\n> 半句\n\n');
});

test('FT97-01: 「说：…」 only while working, with its age', () => {
  const now = Date.parse('2026-11-06T03:10:00Z');
  const said = { text: '根因已确认，接下来补测试', at: '2026-11-06T03:07:00Z' };
  assert.deepEqual(saidParts(said, true, now), { text: '说：根因已确认，接下来补测试', ago: '3 分钟前' });
  assert.equal(saidParts(said, false, now), null);
  assert.equal(saidParts(null, true, now), null);
});

test('FT99-01: a running Workflow shows its phase, a finished one its name', () => {
  const w = { id: 'wf_1', name: 'empty-trace', status: 'running', phases: ['Facts', 'Simulate', 'Design', 'Critique'], phase: 2, agents: 9, done: 3, failed: 1 };
  assert.deepEqual(workflowLine(w), { text: '工作流 · 阶段 2/4 Simulate', title: 'empty-trace · 运行中 · 阶段 2/4 Simulate · 3/9 个 Agent 完成 · 1 个出错', counts: '3/9 个 Agent 完成 · 1 个出错' });
  assert.equal(workflowLine({ ...w, phase: 0 }).text, '工作流 empty-trace');
  assert.equal(workflowLine({ ...w, status: 'killed' }).title.split(' · ')[1], '已停止');
  assert.equal(workflowLine({ ...w, status: 'killed' }).text, '工作流 empty-trace'); // an ended run is named, not phased
  assert.deepEqual(runningWorkflows([w, { ...w, id: 'wf_0', status: 'completed' }]).map((x) => x.id), ['wf_1']);
});

test('FT99-01: Workflow members group by run and phase; an ended phase folds', () => {
  const workflows = [{ id: 'wf_1', name: 'trace', status: 'running', phases: ['Facts', 'Simulate'], phase: 2 }];
  const lead = { id: 'lead' };
  const plain = { id: 'p' };
  const f1 = { id: 'f1', workflow: 'wf_1', phase: 'Facts', status: 'complete' };
  const s1 = { id: 's1', workflow: 'wf_1', phase: 'Simulate', status: 'active' };
  const f2 = { id: 'f2', workflow: 'wf_1', phase: 'Facts', status: 'error' };
  const records = orderWorkflowMembers([lead, s1, f1, plain, f2], workflows);
  assert.deepEqual(records.map((m) => m.id), ['lead', 'p', 'f1', 'f2', 's1']);
  assert.deepEqual(workflowGroup(f1, records, workflows), { key: 'wf:wf_1#Facts', label: '工作流 trace · 阶段 1/2 Facts', count: '2/2', folded: true });
  assert.deepEqual(workflowGroup(s1, records, workflows), { key: 'wf:wf_1#Simulate', label: '工作流 trace · 阶段 2/2 Simulate', count: '0/1', folded: false });
  assert.equal(workflowGroup(plain, records, workflows), null);
});

test('FT70-01: a member row says how long it runs or ran', () => {
  const now = Date.parse('2026-11-06T04:00:00Z');
  const ago = (min) => new Date(now - min * 60e3).toISOString();
  const zero = '0001-01-01T00:00:00Z';
  const done = (min) => ({ status: 'complete', started: ago(min + 1), ended: ago(1) });
  assert.deepEqual(memberDuration({ status: 'active', started: ago(12), ended: zero }, [], now), { text: '已 12 分钟', warn: false, since: ago(12) });
  assert.deepEqual(memberDuration({ status: 'complete', started: ago(9), ended: ago(1) }, [], now), { text: '用时 8 分钟', warn: false, since: '' });
  assert.equal(memberDuration({ status: 'active', started: ago(0.5), ended: zero }, [], now).text, '已 不到 1 分钟');
  assert.equal(memberDuration({ status: 'active', started: ago(65), ended: zero }, [], now).text, '已 1 小时 5 分钟');
  assert.equal(memberDuration({ status: 'active', started: zero, ended: zero }, [], now), null);
  // Over three times the median of the lead's completed members: warn.
  // A failed or running sibling's time does not count.
  const siblings = [done(2), done(3), done(10), { status: 'active', started: ago(100), ended: zero }, { status: 'error', started: ago(200), ended: ago(1) }];
  assert.equal(memberDuration({ status: 'active', started: ago(10), ended: zero }, siblings, now).warn, true);
  assert.equal(memberDuration({ status: 'active', started: ago(9), ended: zero }, siblings, now).warn, false);
  assert.equal(memberDuration({ status: 'complete', started: ago(60), ended: ago(1) }, siblings, now).warn, false);
});

test('FT70-02: a task description folds past 12 lines', () => {
  const lines = (n) => Array.from({ length: n }, (_, i) => `第 ${i + 1} 行`).join('\n');
  assert.deepEqual(foldResult(lines(15), false, TASK_LINES), { text: lines(12), hidden: 3 });
  assert.deepEqual(foldResult(lines(12), false, TASK_LINES), { text: lines(12), hidden: 0 });
});
