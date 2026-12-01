import test from 'node:test';
import assert from 'node:assert/strict';
import { writeFile } from 'node:fs/promises';
import { teamFixture, settle, deferred, serialize } from '../team-workspace-fixture.mjs';

const evidence = [];
const byLabel = (el, label) => el.querySelector(`[aria-label="${label}"]`);
const button = (el, name) => el.querySelectorAll('button').find((b) => b.textContent === name);
const todos = [
  { id: '1', status: 'open', summary: '修复导出', text: '修复导出 <script>literal</script>' },
  { id: '2', status: 'open', summary: '验证中文文件名', text: '验证中文文件名' },
];
const receipt = (extra = {}) => ({ associated: true, execution: {
  id: 'dispatch-exec', family: 'dispatch-family', role: 'configured-coder', cli: 'Configured CLI', model: 'model-from-real-config', state: 'queued',
}, ...extra });

async function fixture() {
  const f = await teamFixture(), p = f.createPane(); await settle(); await settle();
  const requests = [], opened = [], linked = [];
  const state = { waiting: null, error: null, result: receipt() };
  const api = {
    roles: async () => ({ roles: [{ name: 'configured-coder', autonomy: 'workspace-shell', desc: '修复并验证明确范围内代码' }] }),
    modelTiers: async () => ({ tiers: [
      { id: 'configured-tier', cli: 'Configured CLI', model: 'model-from-real-config', available: true },
      { id: 'unavailable', cli: 'Missing CLI', model: 'not-selectable', available: false },
    ] }),
    dispatchLedgerTask: async (ws, run, body, attempt) => {
      requests.push({ type: 'dispatch', ws, run, body: structuredClone(body), attempt });
      if (state.waiting) await state.waiting.promise;
      if (state.error) throw state.error;
      return structuredClone(state.result);
    },
    linkLedgerTask: async (ws, run, execution, items) => {
      requests.push({ type: 'link', ws, run, execution, items: [...items] });
      return receipt();
    },
  };
  const handlers = {
    onLinked: () => linked.push(true),
    openExecution: (task) => { opened.push(task); p.openMember('task:' + task.id); },
  };
  const form = f.team.ledgerDispatchForm(p, todos, api, handlers);
  f.context.document.body.append(form); await settle();
  const fill = () => {
    byLabel(form, 'Worker执行指令').value = '只修复导出并验证中文文件名';
    byLabel(form, 'Worker角色').value = 'configured-coder';
    f.dispatch(byLabel(form, 'Worker角色'), 'change');
    byLabel(form, 'Worker模型档位').value = 'configured-tier';
    byLabel(form, '确认执行指令与角色权限').checked = true;
  };
  const click = (name) => f.dispatch(button(form, name), 'click');
  return { ...f, hostAPI: f.api, p, form, api, handlers, requests, opened, linked, sendState: state, fill, click };
}

test('production dispatch form previews multiple originals and requires an explicit instruction and confirmation', async () => {
  const f = await fixture();
  assert.equal(f.requests.length, 0, 'opening and reading configuration never dispatches');
  assert.equal(byLabel(f.form, 'Worker执行指令').value, '');
  assert.ok(f.form.textContent.includes('<script>literal</script>'));
  assert.equal(f.form.querySelector('script'), null);
  const choices = byLabel(f.form, 'Worker模型档位').querySelectorAll('option').map((o) => o.getAttribute('value'));
  assert.deepEqual(choices, ['', 'configured-tier']);
  await f.click('确认并派发');
  assert.equal(f.requests.length, 0);
  f.fill(); byLabel(f.form, '确认执行指令与角色权限').checked = false;
  await f.click('确认并派发'); assert.equal(f.requests.length, 0);
  evidence.push({ case: 'before-confirmation', requests: f.requests.length, dom: serialize(f.form) });
  f.p.dispose();
});

test('confirmed double click starts once, retains multiple links and opens the real execution in the team renderer', async () => {
  const f = await fixture(); f.fill();
  f.sendState.waiting = deferred();
  const submit = button(f.form, '确认并派发');
  const first = f.dispatch(submit, 'click');
  f.dispatch(submit, 'click');
  assert.equal(f.requests.length, 1);
  assert.equal(submit.disabled, true);
  assert.equal(byLabel(f.form, 'Worker执行指令').disabled, true);
  assert.deepEqual(f.requests[0].body.items, ['1', '2']);
  assert.equal(f.requests[0].body.role, 'configured-coder');
  assert.equal(f.requests[0].body.tier, 'configured-tier');
  assert.equal(f.requests[0].body.worktree, true);
  assert.equal(f.requests[0].ws, 'fixture-ws');
  assert.equal(f.requests[0].run, 'lead');
  f.sendState.waiting.resolve(); await first;
  assert.equal(f.linked.length, 1);
  assert.match(f.form.textContent, /Configured CLI.*model-from-real-config.*排队中/);
  f.card.members.push({ id: 'task:dispatch-exec', parentId: 'root', status: 'active', name: '派发后的真实任务回执', task: {
    id: 'dispatch-exec', taskID: 'dispatch-family', state: 'queued', cli: 'Configured CLI', model: 'model-from-real-config',
  } });
  f.p.onAgents(new Set(['lead']));
  await f.click('查看过程'); await settle();
  assert.equal(f.p.selected, 'task:dispatch-exec');
  assert.ok(f.calls.some((c) => c[0] === 'member' && c[3] === 'task:dispatch-exec'));
  evidence.push({ case: 'confirmed-success', requests: f.requests, form: serialize(f.form), team: serialize(f.p.body) });
  f.p.dispose();
});

test('a failed request preserves the draft; a transport retry uses the same payload and attempt', async () => {
  const f = await fixture(); f.fill();
  f.sendState.error = new Error('connection interrupted');
  await f.click('确认并派发');
  assert.match(f.form.textContent, /connection interrupted/);
  assert.equal(f.p.ledgerDispatchDraft.items.length, 2);
  assert.equal(byLabel(f.form, 'Worker执行指令').value, '只修复导出并验证中文文件名');
  f.sendState.error = null;
  await f.click('重试原请求');
  assert.equal(f.requests[1].attempt, f.requests[0].attempt);
  assert.deepEqual(f.requests[1].body, f.requests[0].body);
  evidence.push({ case: 'transport-retry', requests: f.requests });
  f.p.dispose();
});

test('an accepted execution with a link failure exposes process and repairs only the association', async () => {
  const f = await fixture(); f.fill();
  f.sendState.result = receipt({ associated: false, associationError: 'ledger disk is read-only' });
  await f.click('确认并派发');
  assert.match(f.form.textContent, /已派发.*ledger disk is read-only/);
  assert.equal(button(f.form, '仅补关联').hidden, false);
  assert.ok(button(f.form, '查看过程'));
  assert.equal(f.p.ledgerDispatchDraft.receipt.execution.id, 'dispatch-exec');
  const restored = f.team.ledgerDispatchForm(f.p, [], f.api, f.handlers);
  assert.equal(restored, f.form, 'reopening retains the execution and cannot make another start form');
  await f.click('仅补关联');
  assert.deepEqual(f.requests.map((r) => r.type), ['dispatch', 'link']);
  assert.equal(f.requests[1].execution, 'dispatch-exec');
  assert.deepEqual(f.requests[1].items, ['1', '2']);
  assert.equal(f.linked.length, 1);
  evidence.push({ case: 'accepted-link-failure-and-repair', requests: f.requests, dom: serialize(f.form) });
  f.p.dispose();
});

test('host or workspace change refuses submission before any effect', async () => {
  const f = await fixture(); f.fill(); f.state.hostID = 'other';
  await f.click('确认并派发');
  assert.equal(f.requests.length, 0);
  assert.match(f.form.textContent, /主机已切换/);
  f.state.hostID = 'fixture'; f.app.wsId = 'other';
  await f.click('确认并派发'); assert.equal(f.requests.length, 0);
  f.p.dispose();
});

test('real ledger entry selects open items; linked items expose process instead of another dispatch choice', async () => {
  const f = await fixture(); f.p.ledgerDispatchDraft = null;
  const linked = { id: '3', status: 'doing', summary: '已派发的需求', assignment: { family: 'old-family', execution: 'old-exec' } };
  Object.assign(f.api, { ledger: async () => ({ items: [...todos, linked], open: 3 }) });
  // The pane's production host API is the existing fixture API; install only
  // its fake ledger/configuration methods for this integration path.
  Object.assign(f.hostAPI, f.api);
  const opened = f.team.openLedger(f.p); await settle();
  const d = f.dialogs.at(-1), body = d.options.body;
  const one = byLabel(body, '选择台账 1'), two = byLabel(body, '选择台账 2');
  assert.equal(byLabel(body, '选择台账 3'), null);
  assert.ok(button(body, '任务 old-family · 查看过程'));
  one.checked = true; f.dispatch(one, 'change'); two.checked = true; f.dispatch(two, 'change');
  f.dispatch(button(body, '分派给 worker…'), 'click'); await settle();
  assert.deepEqual([...f.p.ledgerDispatchDraft.items], ['1', '2']);
  evidence.push({ case: 'ledger-multiselect-entry', dom: serialize(body) });
  f.dispatch(button(body, '任务 old-family · 查看过程'), 'click');
  assert.ok(f.calls.some((c) => c[0] === 'addPane' && c[1].k === 'transcript' && c[1].id === 'old-exec'),
    'a real execution opens through the existing transcript pane before the Agent feed catches up');
  await opened; f.p.dispose();
});

test('openLedger updateAssignments picks latest round in one pass preserving tie order and skips unchanged text writes', async () => {
  const f = await fixture(); f.p.ledgerDispatchDraft = null;
  f.card.members.push(
    { id: 'task:fam-r1', status: 'done', task: { id: 'fam-r1', taskID: 'fam', round: 1, role: 'coder', cli: 'Codex', model: 'm1', state: 'done' } },
    { id: 'task:fam-r2-first', status: 'active', task: { id: 'fam-r2-first', taskID: 'fam', round: 2, role: 'reviewer', cli: 'Claude', model: 'm2a', state: 'running' } },
    { id: 'task:fam-r2-second', status: 'active', task: { id: 'fam-r2-second', taskID: 'fam', round: 2, role: 'coder', cli: 'Codex', model: 'm2b', state: 'queued' } },
  );
  const linked = { id: '3', status: 'doing', summary: '已派发的需求', assignment: { family: 'fam', execution: 'fam-r1' } };
  Object.assign(f.api, { ledger: async () => ({ items: [linked], open: 1 }) });
  Object.assign(f.hostAPI, f.api);
  const opened = f.team.openLedger(f.p); await settle();
  const d = f.dialogs.at(-1), body = d.options.body;
  const assignBtn = body.querySelector('.ledger-assignment');
  assert.ok(assignBtn);
  assert.match(assignBtn.textContent, /reviewer \/ Claude · m2a/, 'picks highest round and preserves first member on equal round');

  let writes = 0;
  const proto = Object.getPrototypeOf(assignBtn);
  const desc = Object.getOwnPropertyDescriptor(proto, 'textContent');
  Object.defineProperty(assignBtn, 'textContent', {
    get() { return desc.get.call(this); },
    set(v) { writes++; desc.set.call(this, v); },
    configurable: true,
  });
  f.p.ledgerView.update();
  assert.equal(writes, 0, 'unchanged assignment label skips DOM write');

  f.card.members.push({ id: 'task:fam-r3', status: 'done', task: { id: 'fam-r3', taskID: 'fam', round: 3, role: 'coder', cli: 'Codex', model: 'm3', state: 'done' } });
  f.p.ledgerView.update();
  assert.equal(writes, 1, 'higher round writes updated label once');
  assert.match(assignBtn.textContent, /coder \/ Codex · m3/);

  f.p.ledgerView.close();
  await opened; f.p.dispose();
});

test.after(async () => {
  if (process.env.ARGO_DISPATCH_EVIDENCE) await writeFile(process.env.ARGO_DISPATCH_EVIDENCE, JSON.stringify(evidence, null, 2) + '\n');
});
