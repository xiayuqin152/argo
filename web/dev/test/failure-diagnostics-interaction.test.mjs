import test from 'node:test';
import assert from 'node:assert/strict';
import { featurePage, flush, until, button } from './support/feature-harness.mjs';
import { failureContext } from '../../js/failure-diagnostics-model.js';
import { redactText } from '../../js/redact.js';

const secret = 'synthetic-not-a-real-secret';
const source = (hostID = 'alpha') => failureContext({ hostID, workspace: `ws-${hostID}`, run: `run-${hostID}`, task: `task-${hostID}`, terminal: `term-${hostID}`, state: 'failed', exitCode: 17, errorCode: 'task_failed', gateway: true });
const failure = () => ({
  message: '启动 Agent 失败', detail: `token=${secret}; connection refused`, code: 'task_failed', status: 500,
  request: `POST /api/agents?token=${secret}&mode=team`, prompt: '会话正文不得复制', cwd: '/private/work', headers: { authorization: `Bearer ${secret}` }, body: { prompt: 'request body 不得复制' },
});
const open = p => p.document.querySelector('.failure-diagnostics-text');
function deferred() {
  let resolve;
  const promise = new Promise(yes => { resolve = yes; });
  return { promise, resolve };
}
const version = hostID => ({ version: '1.2.3', commit: `commit-${hostID}`, build: `v-${hostID}` });
const redacted = text => {
  const masked = redactText(text);
  return { text: masked, masked: masked !== text };
};

test('actual error detail keeps source across a host switch and copy is masked and query-free', async () => {
  const p = await featurePage();
  const view = p.errorView(failure(), '启动 Agent 失败：', source('alpha'));
  p.document.body.append(view);
  const detail = view.querySelector('details.err-detail');
  assert.ok(detail.querySelector('.failure-diagnostics-open'));
  assert.equal(view.querySelector(':scope > .failure-diagnostics-open'), null, 'entry stays inside the existing detail, not a new main row');
  p.focus.hostID = 'beta';
  detail.querySelector('.failure-diagnostics-open').click();
  await until(() => open(p)?.value.includes('Build：v-alpha'));
  assert.equal(p.ui.dialogOpen(), true);
  const area = open(p);
  assert.ok(area);
  assert.deepEqual(p.calls.health.map(x => x.hostID), ['alpha']);
  assert.equal(p.calls.health[0].quiet, true);
  assert.equal(p.calls.health[0].signal.aborted, false);
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha', 'alpha']);
  for (const expected of ['主机：alpha', '工作区：ws-alpha', 'Run：run-alpha', '任务：task-alpha', '终端：term-alpha', 'Build：v-alpha', '请求：POST /api/agents\n']) assert.ok(area.value.includes(expected), expected);
  for (const forbidden of [secret, 'connection refused', '原文：', '会话正文不得复制', 'request body 不得复制', '/private/work', 'authorization', 'mode=team', '?token=']) assert.equal(area.value.includes(forbidden), false, forbidden);
  assert.equal(p.calls.clipboard.length, 0, 'opening the preview never writes the clipboard');
  button(p.document.body, '复制', 'primary').click();
  await flush();
  assert.equal(p.calls.clipboard.length, 1);
  assert.equal(p.calls.clipboard[0], area.value);
  assert.equal(p.ui.dialogOpen(), false);

  // A second card keeps its own identity; no state from alpha leaks into beta.
  const pending = p.openFailureDiagnostics({ error: failure(), prefix: '启动 Agent 失败：', context: source('beta') });
  await flush();
  const second = open(p);
  assert.ok(second.value.includes('主机：beta'));
  assert.ok(second.value.includes('Run：run-beta'));
  assert.ok(second.value.includes('Build：v-beta'));
  assert.deepEqual(p.calls.health.map(x => x.hostID), ['alpha', 'beta']);
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha', 'alpha', 'beta', 'beta']);
  assert.equal(p.calls.redact.at(-1).hostID, 'beta');
  button(p.document.body, '取消').click();
  assert.equal(await pending, null);
  assert.equal(p.calls.clipboard.length, 1, 'cancel remains a zero-write action');
});

test('the actual Agent error card supplies its own run/terminal after a focus switch', async () => {
  const p = await featurePage();
  const card = p.healCard({ state: 'error', hostID: 'alpha', ws: 'agent-ws', run: 'agent-run', terminal: 'agent-term', stateStartedAt: '2026-11-14T00:00:00Z', exitCode: 17, errorCode: 'agent_failed', upstream: true, error: `token=${secret}; upstream failure` });
  p.document.body.append(card);
  p.focus.hostID = 'beta';
  card.querySelector('.failure-diagnostics-open').click();
  await until(() => p.calls.redact.length === 2);
  assert.deepEqual(p.calls.health.map(x => x.hostID), ['alpha']);
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha', 'alpha']);
  const area = open(p);
  for (const expected of ['工作区：agent-ws', 'Run：agent-run', '终端：agent-term', '退出码：17', '错误码：agent_failed', '上游错误：是']) assert.ok(area.value.includes(expected), expected);
  assert.equal(area.value.includes(secret), false);
  assert.equal(area.value.includes('upstream failure'), false);
  button(p.document.body, '取消').click();
  await flush();
  assert.equal(p.calls.clipboard.length, 0);
});

test('the original raw-copy button is unchanged and does not invoke diagnostics', async () => {
  const p = await featurePage();
  const view = p.errorView(failure(), '启动 Agent 失败：', source('alpha'));
  p.document.body.append(view);
  view.querySelector('.err-copy').click();
  await flush();
  assert.equal(p.calls.clipboard.length, 1);
  assert.ok(p.calls.clipboard[0].includes(`token=${secret}`));
  assert.equal(p.calls.health.length, 0);
  assert.equal(p.calls.redact.length, 0);
});

test('morphed execution details copy and diagnose the current source, not the replaced one', async () => {
  const p = await featurePage();
  const root = p.document.createElement('div');
  p.document.body.append(root);
  const view = id => p.errorView({ message: '报告格式错误', detail: `raw-${id}` }, '', source(id), { compact: true, copyDetail: `raw-${id}` });
  root.append(view('alpha'));
  p.util.morph(root, [view('beta')]);
  assert.match(root.textContent, /raw-beta/);

  root.querySelector('.err-copy').click();
  await flush();
  const copied = p.calls.clipboard.at(-1);
  root.querySelector('.failure-diagnostics-open').click();
  await until(() => open(p));
  const diagnosis = open(p).value;
  assert.deepEqual({ copied, beta: diagnosis.includes('任务：task-beta') && diagnosis.includes('Build：v-beta'), alpha: diagnosis.includes('任务：task-alpha') }, {
    copied: '报告格式错误\n\nraw-beta', beta: true, alpha: false,
  });
  button(p.document.body, '取消').click();
});

test('users may explicitly add free text and a late version never replaces their edits before copying', async () => {
  const health = deferred();
  const p = await featurePage({ health: () => health.promise });
  const pending = p.openFailureDiagnostics({ error: failure(), prefix: '启动 Agent 失败：', context: source('alpha') });
  await flush();
  const area = open(p);
  assert.equal(area.value.includes(secret), false);
  assert.ok(area.value.includes('Build：未知'));
  area.value += `\n用户自行补充：token=${secret}`;
  const edited = area.value;
  health.resolve(version('alpha'));
  await flush();
  assert.equal(p.calls.health.length, 1);
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha', 'alpha']);
  assert.ok(p.calls.redact[1].text.includes('Build：v-alpha'));
  assert.equal(area.value, edited, 'late versions preserve the editable text');
  button(p.document.body, '复制', 'primary').click();
  assert.equal(await pending, true);
  assert.equal(p.calls.clipboard.length, 1);
  assert.equal(p.calls.clipboard[0], edited);
  assert.ok(p.calls.clipboard[0].includes(`用户自行补充：token=${secret}`));
});

test('copy failure keeps the masked editable text selected in the same modal', async () => {
  const p = await featurePage({ clipboardError: new Error('denied') });
  const pending = p.openFailureDiagnostics({ error: failure(), prefix: '启动 Agent 失败：', context: source('alpha') });
  await flush();
  const area = open(p);
  const before = area.value;
  button(p.document.body, '复制', 'primary').click();
  await flush();
  assert.equal(p.ui.dialogOpen(), true);
  assert.equal(area.value, before);
  assert.equal(area.selectionStart, 0);
  assert.equal(area.selectionEnd, before.length);
  assert.match(p.document.querySelector('.failure-diagnostics-fallback').textContent, /已选中文本.*手动复制/);
  assert.equal(before.includes(secret), false);
  assert.equal(p.calls.clipboard.length, 1);
  button(p.document.body, '取消').click();
  assert.equal(await pending, null);
});

test('version failure keeps preview available and redaction failure never falls back to raw text', async () => {
  const versionDown = await featurePage({ health: () => { throw new Error('health unavailable'); } });
  const pending = versionDown.openFailureDiagnostics({ error: failure(), prefix: '启动 Agent 失败：', context: source('alpha') });
  await flush();
  assert.ok(open(versionDown).value.includes('版本：未知（读取失败）'));
  assert.match(versionDown.document.querySelector('.failure-diagnostics-version').textContent, /版本信息读取失败/);
  assert.deepEqual(versionDown.calls.health.map(x => x.hostID), ['alpha']);
  assert.equal(versionDown.calls.health[0].quiet, true);
  assert.deepEqual(versionDown.calls.redact.map(x => x.hostID), ['alpha', 'alpha']);
  button(versionDown.document.body, '复制', 'primary').click();
  assert.equal(await pending, true);
  assert.equal(versionDown.calls.clipboard.length, 1);

  const redactDown = await featurePage({ redact: () => { throw new Error('redactor refused'); } });
  const refused = redactDown.openFailureDiagnostics({ error: failure(), prefix: '启动 Agent 失败：', context: source('alpha') });
  await flush();
  assert.equal(open(redactDown), null);
  assert.match(redactDown.document.body.textContent, /脱敏失败：redactor refused/);
  assert.equal(redactDown.document.body.textContent.includes(`token=${secret}`), false);
  assert.equal(redactDown.calls.clipboard.length, 0);
  assert.equal(redactDown.calls.health.length, 0, 'version reads start only after a safe preview');
  assert.equal(redactDown.calls.redact.length, 1);
  button(redactDown.document.body, '关闭').click();
  assert.equal(await refused, false);
});

test('a successful health response without usable version metadata explicitly says unknown', async () => {
  const p = await featurePage({ health: () => ({}) });
  const pending = p.openFailureDiagnostics({ error: failure(), prefix: '启动 Agent 失败：', context: source('alpha') });
  await flush();
  assert.ok(open(p).value.includes('版本：未知'));
  assert.equal(open(p).value.includes('版本：未知（读取失败）'), false);
  assert.ok(open(p).value.includes('Commit：未知'));
  assert.ok(open(p).value.includes('Build：未知'));
  assert.equal(p.calls.health.length, 1);
  assert.equal(p.calls.redact.length, 2);
  button(p.document.body, '取消').click();
  assert.equal(await pending, null);
  assert.equal(p.calls.clipboard.length, 0);
});

test('missing source host fails closed without a preview or clipboard write', async () => {
  const p = await featurePage();
  const pending = p.openFailureDiagnostics({ error: failure(), context: failureContext({ workspace: 'w1' }) });
  await flush();
  assert.match(p.document.body.textContent, /缺少失败来源主机/);
  assert.equal(p.calls.health.length, 0);
  assert.equal(p.calls.redact.length, 0);
  assert.equal(p.calls.clipboard.length, 0);
  button(p.document.body, '关闭').click();
  assert.equal(await pending, false);
});

test('the initial preview stays usable while health waits and late versions are redacted before display', async () => {
  const health = deferred();
  const p = await featurePage({ health: () => health.promise });
  const pending = p.openFailureDiagnostics({ error: failure(), context: source('alpha') });
  await flush();
  const area = open(p), initial = area.value;
  assert.equal(p.ui.dialogOpen(), true);
  assert.ok(initial.includes('Build：未知'));
  assert.deepEqual(p.calls.health.map(x => x.hostID), ['alpha']);
  assert.equal(p.calls.health[0].quiet, true);
  assert.equal(p.calls.health[0].signal.aborted, false);
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha']);
  assert.equal(p.calls.clipboard.length, 0);
  health.resolve({ ...version('alpha'), commit: `token=${secret}` });
  await until(() => area.value.includes('Build：v-alpha'));
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha', 'alpha']);
  assert.ok(p.calls.redact[1].text.includes(secret), 'late metadata reaches the real redactor');
  assert.equal(area.value.includes(secret), false, 'only the redacted version reaches the preview');
  for (const expected of ['主机：alpha', '工作区：ws-alpha', 'Run：run-alpha', '任务：task-alpha', '终端：term-alpha']) assert.ok(area.value.includes(expected), expected);
  assert.equal(area.value.match(/^生成时间：.+$/m)[0], initial.match(/^生成时间：.+$/m)[0]);
  button(p.document.body, '复制', 'primary').click();
  assert.equal(await pending, true);
  assert.deepEqual(p.calls.clipboard, [area.value]);
});

test('copy can finish before health and the late response cannot reopen or copy again', async () => {
  const health = deferred();
  const p = await featurePage({ health: () => health.promise });
  const pending = p.openFailureDiagnostics({ error: failure(), context: source('alpha') });
  await flush();
  const initial = open(p).value;
  assert.ok(initial.includes('Build：未知'));
  button(p.document.body, '复制', 'primary').click();
  assert.equal(await pending, true);
  assert.equal(p.calls.health[0].signal.aborted, true);
  health.resolve(version('alpha'));
  await flush();
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(open(p), null);
  assert.deepEqual(p.calls.clipboard, [initial]);
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha']);
});

test('a failed late redaction preserves the initial safe preview and its copy action', async () => {
  let redactions = 0;
  const p = await featurePage({
    health: () => ({ ...version('alpha'), commit: `token=${secret}` }),
    redact: text => {
      if (++redactions === 2) throw new Error('late redactor refused');
      return redacted(text);
    },
  });
  const pending = p.openFailureDiagnostics({ error: failure(), context: source('alpha') });
  await flush();
  const area = open(p);
  assert.deepEqual(p.calls.health.map(x => x.hostID), ['alpha']);
  assert.equal(p.calls.redact.length, 2);
  assert.ok(p.calls.redact[1].text.includes(secret));
  assert.equal(area.value, redacted(p.calls.redact[0].text).text);
  assert.equal(area.value.includes(secret), false);
  assert.ok(area.value.includes('Build：未知'));
  assert.match(p.document.querySelector('.failure-diagnostics-version').textContent, /版本信息读取失败/);
  button(p.document.body, '复制', 'primary').click();
  assert.equal(await pending, true);
  assert.deepEqual(p.calls.clipboard, [area.value]);
});

test('cancelled alpha health cannot update a new beta preview after a host switch', async () => {
  const alpha = deferred();
  const p = await featurePage({ health: hostID => hostID === 'alpha' ? alpha.promise : version(hostID) });
  const first = p.openFailureDiagnostics({ error: failure(), context: source('alpha') });
  await flush();
  assert.ok(open(p).value.includes('主机：alpha'));
  p.ui.closeDialogs();
  p.focus.hostID = 'beta';
  p.util.bus.emit('host', 'beta');
  assert.equal(await first, null);
  assert.equal(p.calls.health[0].signal.aborted, true);
  const second = p.openFailureDiagnostics({ error: failure(), context: source('beta') });
  await until(() => open(p)?.value.includes('Build：v-beta'));
  const beta = open(p).value;
  alpha.resolve(version('alpha'));
  await flush();
  assert.equal(open(p).value, beta);
  assert.ok(beta.includes('主机：beta'));
  assert.ok(beta.includes('Run：run-beta'));
  assert.equal(beta.includes('alpha'), false);
  assert.deepEqual(p.calls.health.map(x => x.hostID), ['alpha', 'beta']);
  assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha', 'beta', 'beta']);
  assert.equal(p.calls.clipboard.length, 0);
  button(p.document.body, '取消').click();
  assert.equal(await second, null);
});

test('navigation during the initial redaction cannot open a stale preview', async t => {
  for (const event of ['host', 'workspace', 'context']) await t.test(event, async () => {
    const gate = deferred();
    const p = await featurePage({ redact: async text => { await gate.promise; return redacted(text); } });
    const pending = p.openFailureDiagnostics({ error: failure(), context: source('alpha') });
    await flush();
    assert.equal(open(p), null);
    assert.equal(p.calls.redact.length, 1);
    p.focus.hostID = 'beta';
    p.util.bus.emit(event);
    gate.resolve();
    assert.equal(await pending, false);
    assert.equal(p.ui.dialogOpen(), false);
    assert.equal(open(p), null);
    assert.equal(p.calls.health.length, 0);
    assert.equal(p.calls.clipboard.length, 0);
    const next = p.openFailureDiagnostics({ error: failure(), context: source('beta') });
    await until(() => open(p)?.value.includes('Build：v-beta'));
    assert.deepEqual(p.calls.health.map(x => x.hostID), ['beta']);
    assert.deepEqual(p.calls.redact.map(x => x.hostID), ['alpha', 'beta', 'beta']);
    button(p.document.body, '取消').click();
    assert.equal(await next, null);
  });
});
