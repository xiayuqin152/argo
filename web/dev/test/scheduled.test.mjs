import test from 'node:test';
import assert from 'node:assert/strict';
import {
  CRON_PRESETS, ScheduledNotices, continueOffer, cronLabel, demoReplayItem, formProblem, hostPrecheckFailure, itemTags, nextRunText, precheckSummary, readOnlyText, runTarget, runText,
} from '../../js/scheduled-model.js';

test('form validation mirrors the daemon requirements without claiming cron validity', () => {
  const base = { name: '巡检', cron: 'bad', projectId: 'p', workspaceId: 'w', dir: '/tmp/x', mode: 'agent', role: 'coder', prompt: '检查' };
  assert.equal(formProblem(base), '', 'cron validity belongs to the daemon parser');
  assert.equal(formProblem({ ...base, name: ' ' }), '请填写名称');
  assert.equal(formProblem({ ...base, cron: '' }), '请填写 cron 表达式');
  assert.equal(formProblem({ ...base, workspaceId: '' }), '请选择工作区');
  assert.equal(formProblem({ ...base, role: '' }), '请选择角色或 CLI');
  assert.equal(formProblem({ ...base, prompt: '' }), '请填写提示词');
  assert.equal(formProblem({ ...base, mode: 'shell', role: '', prompt: '', command: '' }), '请填写要运行的命令');
  assert.equal(formProblem({ ...base, mode: 'shell', role: '', prompt: '', command: 'echo ok' }), '');
});

test('next run and run targets render machine-local state', () => {
  assert.equal(nextRunText({ enabled: false }), '已停用');
  assert.equal(nextRunText({ enabled: true, invalid: true, invalidReason: '这个时间表在 5 年内不会触发' }), '无效，不会运行');
  assert.equal(nextRunText({ enabled: true, nextRun: null }), '没有下次运行时间');
  assert.match(nextRunText({ enabled: true, nextRun: new Date().toISOString() }), /^下次 /);
  assert.deepEqual(runTarget({ taskId: 't1' }), { kind: 'task', id: 't1' });
  assert.deepEqual(runTarget({ terminalId: 'x1' }), { kind: 'terminal', id: 'x1' });
  assert.equal(runTarget({}), null);
  assert.match(runText({ plan: new Date().toISOString(), status: 'done', summary: '全绿' }), /完成 · 全绿$/);
  assert.match(runText({ plan: new Date().toISOString(), status: 'failed', error: '退出码 2' }), /失败 · 退出码 2$/);
  assert.match(runText({ plan: new Date().toISOString(), status: 'unknown', error: '读取状态失败，请手动检查' }), /状态未知 · 读取状态失败，请手动检查$/);
});

test('precheck list hints keep failures and mark later directory/CLI changes', () => {
  assert.equal(precheckSummary({ precheck: { ok: true, checks: [] } }), null);
  assert.equal(precheckSummary({ precheck: { ok: true, checks: [{ label: 'Agent 凭据', status: 'warning' }] } }), null, 'credential warnings do not become list failures');
  const failed = precheckSummary({ precheck: { ok: false, checks: [
    { label: '目标主机', status: 'passed' },
    { label: 'Agent 凭据', status: 'failed', fix: '登录后重试' },
  ] } });
  assert.equal(failed.tone, 'bad');
  assert.match(failed.text, /上次预检失败：Agent 凭据；登录后重试/);
  const stale = precheckSummary({ precheck: { ok: true, stale: true, checks: [] } });
  assert.equal(stale.tone, 'warn');
  assert.match(stale.text, /目录或 CLI 已变化；修改执行内容或运行前会重新检查/);
});

test('host routing failures become an actionable host precheck, not a task run', () => {
  assert.equal(hostPrecheckFailure(new Error('ordinary failure')), null);
  const result = hostPrecheckFailure({ code: 'host_offline', message: '宿主离线：dev-1' });
  assert.equal(result.ok, false);
  assert.equal(result.checks.length, 1);
  assert.equal(result.checks[0].id, 'host');
  assert.match(result.checks[0].fix, /重连/);
});

test('existing readonly bypass schedules need attention before any precheck or round', () => {
  const profiles = [{ name: 'Fake wrapper', command: 'fake-cc', engine: 'claude', fixedPermission: 'Fake wrapper 启动时自带 --dangerously-skip-permissions，选低权限档不会生效' }, { name: 'Codex', command: 'codex', engine: 'codex' }];
  const roles = [{ name: 'researcher', cli: 'Fake wrapper', command: 'fake-cc' }];
  const item = { mode: 'agent', role: 'researcher', autonomy: 'readonly' };
  const hint = precheckSummary(item, roles, profiles);
  assert.equal(hint.tone, 'bad');
  assert.match(hint.text, /^需处理：.*--dangerously-skip-permissions/);
  assert.equal(precheckSummary({ ...item, autonomy: 'full' }, roles, profiles), null);
  assert.equal(precheckSummary({ ...item, cli: 'Codex' }, roles, profiles), null, 'explicit CLI wins over role');
  assert.equal(precheckSummary({ mode: 'shell' }, roles, profiles), null);
});

test('scheduled notices keep target fields and dedupe history, reconnects and reloads', () => {
  const sent = [], saved = [];
  const n = { id: 'n1', title: '定时任务「巡检」完成', body: '全绿', taskId: 't1', runId: 'r1', ws: 'w1' };
  const inbox = new ScheduledNotices({ notify: (x) => sent.push(x), save: (ids) => saved.push(ids) });
  inbox.receive({ type: 'history', notices: [n] });
  inbox.receive({ type: 'notice', notice: n });
  inbox.receive({ type: 'history', notices: [n] });
  assert.deepEqual(sent, [n]);
  assert.equal(sent[0].taskId, 't1');
  new ScheduledNotices({ seen: saved.at(-1), notify: () => assert.fail('reload repeated notice') }).receive({ type: 'history', notices: [n] });
  inbox.receive({ type: 'notice', notice: { ...n, id: 'n2', terminalId: 'x1', taskId: '' } });
  assert.equal(sent.at(-1).terminalId, 'x1');
  inbox.receive({ type: 'history', notices: null });
  inbox.receive({ type: 'notice', notice: { id: 'invalid' } });
  assert.equal(sent.length, 2);
});

test('a refused dedupe save warns once and keeps in-memory dedupe', () => {
  let warned = 0;
  const sent = [];
  const inbox = new ScheduledNotices({ notify: (n) => sent.push(n.id), save: () => false, warn: () => { warned += 1; } });
  inbox.receive({ type: 'notice', notice: { id: 'n1', title: '巡检', body: '一' } });
  inbox.receive({ type: 'notice', notice: { id: 'n2', title: '巡检', body: '二' } });
  inbox.receive({ type: 'notice', notice: { id: 'n1', title: '巡检', body: '一' } });
  assert.deepEqual(sent, ['n1', 'n2'], 'duplicate ids still stay deduped in memory');
  assert.equal(warned, 1, 'the storage warning is shown once per page session');
});

test('FT55-03: a round task offers 接着问 only once ended with a session; a sessionless one says why', () => {
  const none = { button: false, hint: '' };
  assert.deepEqual(continueOffer(null), none);
  assert.deepEqual(continueOffer({ ended: false, continue: true }), none, 'a running task gets no button');
  assert.deepEqual(continueOffer({ ended: true, continue: true }), { button: true, hint: '' });
  assert.deepEqual(continueOffer({ ended: true, noContinue: '这个任务没有记下原生会话，不能接着问' }), { button: false, hint: '这个任务没有记下原生会话，不能接着问' });
});

test('catch-up rounds and non-default notify levels are labelled', () => {
  assert.deepEqual(itemTags({ notify: 'failure' }), [], 'a new item\'s defaults add no chip');
  assert.deepEqual(itemTags({ notify: 'off', catchUp: true }), ['错过补跑', '不通知']);
  assert.deepEqual(itemTags({ notify: 'always' }), ['每次通知'], 'argo upgrades version 1 items to always');
  assert.match(runText({ plan: new Date().toISOString(), status: 'running', trigger: 'catchup' }), /补跑 · 运行中$/);
});

test('a read-only state file shows why scheduled tasks are paused', () => {
  assert.equal(readOnlyText({ items: [] }), '');
  assert.match(readOnlyText({ readOnly: '定时任务记录由更新版本的 Argo 写入…' }), /^定时任务已暂停（不会运行，也不能保存）：定时任务记录由更新版本/);
});

test('cron presets fill a plain expression and name it back (FT55-04)', () => {
  assert.deepEqual(CRON_PRESETS.map((p) => p.label), ['每 30 分钟', '每小时', '每天 9:00', '工作日 9:30', '每周一 10:00']);
  assert.equal(cronLabel(' 30  9 * * 1-5 '), '工作日 9:30', 'spacing does not matter');
  assert.equal(cronLabel('30 9 * * 1-6'), '', 'only the presets are named; no free parsing');
});

test('a library demo becomes a shell replay round, refused while it needs variables (FT127-03)', () => {
  const ok = demoReplayItem({ id: 'd1234abcd', name: '样式预览冒烟', vars: [] }, 'w_1');
  assert.deepEqual(ok.draft, { name: '回放 · 样式预览冒烟', cron: '0 9 * * *', mode: 'shell', notify: 'failure', workspaceId: 'w_1',
    command: 'argo browser --workspace w_1 replay demo:d1234abcd' });
  assert.match(demoReplayItem({ id: 'd1234abcd', vars: ['password', 'otp'] }, 'w_1').error, /\{\{password\}\}、\{\{otp\}\}/);
  for (const [demo, ws] of [[{ id: 'd1234abcd; rm -rf ~' }, 'w_1'], [{ id: 'd1234abcd' }, 'w 1'], [null, 'w_1']]) {
    assert.ok(demoReplayItem(demo, ws).error, `refused: ${JSON.stringify([demo, ws])}`);
  }
});
