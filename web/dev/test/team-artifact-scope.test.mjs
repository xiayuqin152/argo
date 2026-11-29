import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, settle } from '../team-workspace-fixture.mjs';

const previews = f => f.calls.filter(c => c[0] === 'previewArtifact').map(c => c[1]);
const buttons = (root, f, label) => f.walk(root).filter(n => n.tagName === 'button' && n.textContent === label);

async function fixture(t, { remote, absolute, aligned = true }) {
  const [member] = sampleMembers(0, 1);
  const workdir = remote ? '/remote/work tree' : '/local/work tree';
  const relative = 'research/结果 空格.md';
  member.task.workdir = workdir;
  member.task.reportFile = absolute ? `${workdir}/${relative}` : relative;
  member.task.artifacts = [{ path: absolute ? `${workdir}/${relative}` : relative, label: 'artifact-label' }];
  Object.assign(member.task, { state: 'failed', outcome: 'failed', error: 'fixture failure', errorSummary: 'fixture failure' });
  const f = await teamFixture({ members: [member] });
  f.state.hostID = aligned || !remote ? 'self' : 'current-host';
  f.app.wsId = aligned || !remote ? (remote ? 'worker-ws' : 'local-ws') : 'current-ws';
  if (aligned && remote) f.state.hostID = 'worker-host';
  f.card.hostID = remote ? 'worker-host' : '';
  f.card.ws = remote ? 'worker-ws' : 'local-ws';
  const p = f.createPane({ memberId: member.id });
  t.after(() => p.dispose());
  await settle(); await settle();
  return { f, p, member, workdir, relative };
}

function resumeButton(f, p) {
  return f.walk(p.body).find(n => n.tagName === 'button' && n.textContent === '在原会话续跑');
}

for (const remote of [false, true]) for (const absolute of [false, true]) {
  if (!remote && !absolute) continue;
  test(`${remote ? 'remote' : 'local'} ${absolute ? 'absolute' : 'relative'} report and artifact previews retain exact path/host/ws at all three entries`, async (t) => {
    const { f, p, member, workdir, relative } = await fixture(t, { remote, absolute });
    const path = `${workdir}/${relative}`;
    f.dispatch(f.walk(p.body).find(n => n.tagName === 'button' && n.getAttribute('aria-label') === `打开任务 ${member.task.id} 的报告文件`), 'click');
    f.dispatch(buttons(p.body, f, 'artifact-label')[0], 'click');
    const resume = resumeButton(f, p);
    assert.ok(resume, `resume action exists: ${JSON.stringify(f.walk(p.body).filter(n => n.tagName === 'button').map(n => n.textContent))}`);
    f.dispatch(resume, 'click');
    await settle();
    const dialog = f.dialogs.at(-1).options.body;
    f.dispatch(buttons(dialog, f, '报告文件')[0], 'click');
    f.dispatch(buttons(dialog, f, 'artifact-label')[0], 'click');
    await settle();
    const hostID = remote ? 'worker-host' : 'self', ws = remote ? 'worker-ws' : 'local-ws';
    assert.deepEqual(previews(f).map(file => ({ path: file.path, hostID: file.hostID, ws: file.ws })), Array(4).fill({ path, hostID, ws }));
  });
}

test('late clicks retain the local identity, while a cancelled resume cannot open a replacement scope', async (t) => {
  const { f, p, member, workdir, relative } = await fixture(t, { remote: false, absolute: false, aligned: false });
  const report = f.walk(p.body).find(n => n.tagName === 'button' && n.getAttribute('aria-label') === `打开任务 ${member.task.id} 的报告文件`);
  const resume = resumeButton(f, p);
  assert.ok(resume, `resume action exists: ${JSON.stringify(f.walk(p.body).filter(n => n.tagName === 'button').map(n => n.textContent))}`);
  f.dispatch(resume, 'click');
  await settle();
  const evidence = f.dialogs.at(-1).options.body;
  const resumeReport = buttons(evidence, f, '报告文件')[0];
  f.state.hostID = 'other-active-host';
  f.app.wsId = 'other-active-ws';
  f.util.bus.emit('host');

  f.dispatch(report, 'click');
  await settle();
  const path = `${workdir}/${relative}`;
  assert.deepEqual(previews(f).map(file => ({ path: file.path, hostID: file.hostID, ws: file.ws })), [{ path, hostID: 'self', ws: 'local-ws' }]);
  f.dispatch(resumeReport, 'click');
  await settle();
  assert.equal(previews(f).length, 1, 'the cancelled resume must not open a report in the new scope');
});

test('a late remote report click keeps the worker host rather than the newly active host', async (t) => {
  const { f, p, member, workdir, relative } = await fixture(t, { remote: true, absolute: false, aligned: false });
  const report = f.walk(p.body).find(n => n.tagName === 'button' && n.getAttribute('aria-label') === `打开任务 ${member.task.id} 的报告文件`);
  f.state.hostID = 'other-active-host';
  f.app.wsId = 'other-active-ws';
  f.util.bus.emit('host');
  f.dispatch(report, 'click');
  await settle();
  assert.deepEqual(previews(f).map(file => ({ path: file.path, hostID: file.hostID, ws: file.ws })),
    [{ path: `${workdir}/${relative}`, hostID: 'worker-host', ws: 'worker-ws' }]);
});
