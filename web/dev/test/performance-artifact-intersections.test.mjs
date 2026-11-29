import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, settle } from '../team-workspace-fixture.mjs';

const button = (f, root, label) => f.walk(root).find(n => n.tagName === 'button' && n.textContent === label);
const reportButton = (f, root, id) => f.walk(root).find(n => n.getAttribute?.('aria-label') === `打开任务 ${id} 的报告文件`);
const previews = f => f.calls.filter(c => c[0] === 'previewArtifact').map(([, file]) => ({ path: file.path, hostID: file.hostID, ws: file.ws }));

// Combine the published member cache and keyed hidden/reveal rendering with
// PR106's report scope. All pane/render/model code is real; preview is inert.
for (const remote of [false, true]) test(`published ${remote ? 'remote list' : 'local board'} reveal keeps worker artifact identity through morph and cancelled resume`, async t => {
  const [member] = sampleMembers(0, 1);
  Object.assign(member.task, {
    state: 'failed', outcome: 'failed', error: 'fixture failure', errorSummary: 'fixture failure', unacked: 2,
    workdir: '/stale/list-directory', reportFile: 'research/旧报告.md',
    artifacts: [{ path: 'research/旧报告.md', label: 'artifact-label' }],
  });
  const f = await teamFixture({ members: [member] });
  const hostID = remote ? 'worker-host' : 'self', ws = remote ? 'worker-ws' : 'local-ws';
  f.state.hostID = hostID; f.app.wsId = ws;
  f.card.hostID = remote ? hostID : ''; f.card.ws = remote ? ws : '';
  const workdir = remote ? '/remote/work tree' : '/local/work tree';
  let detail = memberDetail({ ...member, task: { ...member.task, workdir } });
  f.state.member = async () => detail;
  f.memberSnapshots.prepareAgentMembers([f.card]);
  const members = f.card.members, counts = f.memberSnapshots.workerCounts(f.card);
  const p = f.createPane({ teamLayout: remote ? 'list' : 'board', memberId: member.id });
  t.after(() => p.dispose());
  await settle(); await settle();
  assert.equal(p.member.data, detail);
  const content = p.body.querySelector('[data-key="member-content"]');
  const selection = p.body.querySelector('.team-selection');
  assert.ok(content);
  assert.match(content.querySelector('.tc-attention').textContent, /未确认 2/);
  p.renderSummary();
  assert.ok(p.body.querySelector('[data-key="member-content"]') === content, 'unchanged detail keeps its live body');
  f.dispatch(reportButton(f, p.body, member.task.id), 'click');
  assert.deepEqual(previews(f), [{ path: `${workdir}/research/旧报告.md`, hostID, ws }]);

  p.el.offsetParent = null; p.refit();
  let nodes = 0;
  for (const method of ['createElement', 'createElementNS']) {
    const original = f.context.document[method];
    f.context.document[method] = (...args) => { nodes++; return original(...args); };
  }
  const readCount = f.calls.length, text = p.body.textContent;
  for (let i = 0; i < 3; i++) {
    const previous = { ...f.card };
    f.card.members = structuredClone(members); f.card.title = `updated-${i}`;
    f.memberSnapshots.prepareAgentMembers([f.card], [previous]);
    p.onAgents(new Set(['lead']));
    assert.equal(f.card.members, members);
    assert.equal(f.memberSnapshots.workerCounts(f.card), counts);
  }
  assert.equal(nodes, 0); assert.equal(f.calls.length, readCount);
  assert.equal(p.body.textContent, text);
  assert.ok(Object.isFrozen(members[0].task));

  const relative = 'research/更新 结果.md';
  detail = { ...detail, task: { ...detail.task, reportFile: relative, artifacts: [{ path: relative, label: 'artifact-label' }] } };
  p.el.offsetParent = {}; p.refit(); await settle(); await settle();
  assert.equal(p.selected, member.id); assert.equal(p.member.data, detail);
  assert.ok(p.body.querySelector('.team-selection') === selection, 'the workspace selection container survives reveal');
  const refreshedContent = p.body.querySelector('[data-key="member-content"]');
  assert.ok(refreshedContent !== content, 'a changed 200 detail replaces its body under the existing contract');
  assert.equal(refreshedContent._member.data, detail);
  assert.match(refreshedContent.querySelector('.tc-attention').textContent, /未确认 2/);
  assert.equal(f.card.members, members); assert.equal(f.memberSnapshots.workerCounts(f.card), counts);
  assert.equal(members[0].task.reportFile, 'research/旧报告.md', 'detail refresh does not mutate the published list');
  const report = reportButton(f, p.body, member.task.id), artifact = button(f, p.body, 'artifact-label');
  f.dispatch(report, 'click'); f.dispatch(artifact, 'click');
  f.dispatch(button(f, p.body, '在原会话续跑'), 'click'); await settle();
  const dialog = f.dialogs.at(-1);
  t.after(() => dialog.close(null));
  const evidenceReport = button(f, dialog.options.body, '报告文件');
  f.dispatch(evidenceReport, 'click');
  f.dispatch(button(f, dialog.options.body, 'artifact-label'), 'click');
  const expected = { path: `${workdir}/${relative}`, hostID, ws };
  assert.deepEqual(previews(f).slice(1), Array(4).fill(expected));

  f.state.hostID = 'new-active-host'; f.app.wsId = 'new-active-ws'; f.util.bus.emit('host');
  f.dispatch(report, 'click'); f.dispatch(artifact, 'click');
  const count = previews(f).length;
  f.dispatch(evidenceReport, 'click'); await settle();
  assert.equal(previews(f).length, count, 'a cancelled resume cannot preview after the host switch');
  assert.deepEqual(previews(f).slice(-2), [expected, expected]);
  assert.equal(f.memberSnapshots.workerCounts(f.card), counts);
  assert.equal(f.calls.some(c => c[0] === 'replyAgent' || c[0] === 'addPane'), false);
  t.diagnostic(JSON.stringify({ remote, hiddenUpdates: 3, hiddenDOM: 0, hiddenReads: 0, previews: count, workerPath: expected.path, hostID, ws }));
});
