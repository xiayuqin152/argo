// Actual pane/renderer/h/morph with the accepted inert DOM and in-memory APIs.
import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

async function ready(t, leader = true) {
  const members = sampleMembers(2, 0).slice(0, 2);
  members[1].task.artifacts = [{ path: '/fixture/worker-b.md', label: '成员 B 工件' }];
  const f = await teamFixture({ members }); f.card.leader = leader;
  f.state.agent = async (_run, options) => ({ ...f.detail(), leader, ...(options?.kit ? { kit: {} } : {}) });
  f.state.member = async (id) => memberDetail(members.find((m) => m.id === id));
  const p = f.createPane(); t.after(() => p.dispose()); await settle(); await settle();
  if (p.selected !== null) { p.back(); await settle(); await settle(); }
  assert.equal(p.selected, null);
  f.agents.drawerSections.push((_a, detail) => f.util.h('p.fixture-artifacts', (detail.artifacts || []).map((a) => a.path).join(' ')));
  p.renderSummary();
  let draws = 0;
  const render = p.renderSummary.bind(p);
  p.renderSummary = () => { draws++; return render(); };
  const reads = [];
  const read = () => {
    const response = deferred();
    const promise = p.loadArtifacts({ artifacts: (ws, run) => { reads.push([ws, run]); return response.promise; } },
      { hostID: f.state.hostID, wsID: f.app.wsId, run: p.run, seq: p.seq });
    return { ...response, promise };
  };
  return { ...f, p, members, read, reads, draws: () => draws };
}

test('selected member: run artifact success/failure stores replies without redrawing, Lead retry remains live', async (t) => {
  const f = await ready(t), { p } = f;
  p.openMember(f.members[0].id); await settle();
  const content = p.body.querySelector('[data-key="member-content"]'), outline = p.body.querySelector('[data-key="team-outline"]');
  const before = f.draws(), calls = f.calls.length;
  const success = f.read(), data = [{ path: '/fixture/run-result.md' }];
  success.resolve(data); await success.promise;
  assert.equal(f.draws(), before, 'run artifacts have no consumer in the selected member workspace');
  assert.equal(p.detail.artifacts, data);
  const failed = f.read(); failed.reject(new Error('run-artifacts-503')); await failed.promise;
  assert.equal(f.draws(), before);
  assert.equal(p.detail.artifactsError, 'run-artifacts-503');
  assert.equal(p.body.querySelector('[data-key="member-content"]'), content);
  assert.equal(p.body.querySelector('[data-key="team-outline"]'), outline);
  assert.doesNotMatch(p.body.textContent, /run-artifacts-503/);
  assert.equal(f.calls.length, calls, 'artifact completion does not trigger any new member/team reads');
  p.back();
  assert.match(p.body.textContent, /产物列表读取失败：run-artifacts-503/);
  const retry = f.read(), beforeRetry = f.draws();
  retry.resolve([{ path: '/fixture/retried-result.md' }]); await retry.promise;
  assert.equal(f.draws(), beforeRetry + 1);
  assert.doesNotMatch(p.body.textContent, /run-artifacts-503/);
  assert.match(p.body.querySelector('.fixture-artifacts').textContent, /retried-result.md/);
  assert.deepEqual(f.reads, Array.from({ length: 3 }, () => ['fixture-ws', 'lead']), 'every artifact request still executes');
});

test('artifact completion uses current selection after Lead/member and A/B transitions', async (t) => {
  const f = await ready(t), { p } = f;
  const fromLead = f.read();
  p.openMember(f.members[0].id); await settle();
  const selectedDraws = f.draws();
  fromLead.reject(new Error('late-lead-artifacts')); await fromLead.promise;
  assert.equal(f.draws(), selectedDraws, 'a request started on Lead does not repaint a now-selected member');
  p.back(); assert.match(p.body.textContent, /late-lead-artifacts/);

  p.openMember(f.members[0].id); await settle();
  const fromMember = f.read(); p.back();
  const leadDraws = f.draws();
  fromMember.resolve([{ path: '/fixture/current-lead.md' }]); await fromMember.promise;
  assert.equal(f.draws(), leadDraws + 1, 'a request started on a member refreshes the now-visible Lead');
  assert.match(p.body.querySelector('.fixture-artifacts').textContent, /current-lead.md/);
  assert.doesNotMatch(p.body.textContent, /late-lead-artifacts/);

  p.openMember(f.members[0].id); await settle();
  const fromA = f.read(); p.openMember(f.members[1].id); await settle();
  const contentB = p.body.querySelector('[data-key="member-content"]'), drawsB = f.draws();
  assert.equal(p.member.data.id, f.members[1].id);
  assert.match(contentB.textContent, /成员 B 工件/);
  fromA.resolve([{ path: '/fixture/run-after-b.md' }]); await fromA.promise;
  assert.equal(f.draws(), drawsB);
  assert.equal(p.body.querySelector('[data-key="member-content"]'), contentB);
  assert.match(contentB.textContent, /成员 B 工件/, 'member-owned artifacts remain driven by the fresh member response');
  assert.equal(p.detail.artifacts[0].path, '/fixture/run-after-b.md');
  assert.equal(f.reads.length, 3);
});

for (const leader of [true, false]) test(`${leader ? 'Lead' : 'session'}: unselected artifact content, error and retry still repaint`, async (t) => {
  const f = await ready(t, leader), { p } = f;
  const failure = f.read(), before = f.draws();
  failure.reject(new Error('visible-artifacts-503')); await failure.promise;
  assert.equal(f.draws(), before + 1);
  assert.match(p.body.textContent, /产物列表读取失败：visible-artifacts-503/);
  const retry = f.read();
  retry.resolve([{ path: '/fixture/visible-artifact.md' }]); await retry.promise;
  assert.equal(f.draws(), before + 2);
  assert.doesNotMatch(p.body.textContent, /visible-artifacts-503/);
  assert.match(p.body.querySelector('.fixture-artifacts').textContent, /visible-artifact.md/);
  assert.equal(f.reads.length, 2);
});
