import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };

async function ready(t) {
  const members = sampleMembers(2, 0).slice(0, 2);
  const f = await teamFixture({ members });
  const p = f.createPane();
  t.after(() => p.dispose());
  await flush();
  assert.equal(p.selected, members[0].id);
  return { ...f, p, members };
}

function elementCounter(f) {
  let count = 0;
  for (const name of ['createElement', 'createElementNS']) {
    const original = f.context.document[name];
    f.context.document[name] = (...args) => { count++; return original(...args); };
  }
  return () => count;
}

test('隐藏成员响应保留模型和视图状态，恢复可见后提交最新内容', async (t) => {
  const f = await ready(t), { p, members } = f;
  p.teamHistoryOpen = true;
  p.renderSummary();
  const outline = p.body.querySelector('[data-key="team-outline"]');
  p.teamCollapsed.add('fixture-collapse');
  p.body.scrollTop = 96;
  outline.scrollTop = 31;
  p.el.offsetParent = null;
  const nodes = elementCounter(f);
  const response = deferred();
  f.state.member = () => response.promise;
  const reading = p.loadMember(p.selected);
  response.resolve({ ...memberDetail(members[0]), assigned: 'hidden-reply-latest', activity: 'worker-state-latest' });
  await reading;
  assert.equal(nodes(), 0, '隐藏时不构建团队 DOM');
  assert.equal(p.member.data.assigned, 'hidden-reply-latest');
  assert.equal(p.member.data.activity, 'worker-state-latest');
  assert.doesNotMatch(p.body.textContent, /hidden-reply-latest/);
  assert.equal(p.selected, members[0].id);
  assert.equal(p.body.scrollTop, 96);
  assert.equal(outline.scrollTop, 31);
  assert.ok(p.teamCollapsed.has('fixture-collapse'));

  p.el.offsetParent = {};
  p.ensureOpen();
  await flush();
  assert.match(p.body.textContent, /hidden-reply-latest/);
  assert.equal(p.selected, members[0].id);
  assert.equal(p.body.scrollTop, 96);
  assert.equal(p.body.querySelector('[data-key="team-outline"]'), outline);
  assert.equal(outline.scrollTop, 31);
  assert.ok(p.teamCollapsed.has('fixture-collapse'));

  const visible = deferred();
  f.state.member = () => visible.promise;
  const visibleReading = p.loadMember(p.selected);
  const beforeVisible = nodes();
  visible.resolve({ ...memberDetail(members[0]), assigned: 'visible-reply-latest' });
  await visibleReading;
  assert.ok(nodes() > beforeVisible, '当前可见团队的响应仍真实渲染');
  assert.match(p.body.textContent, /visible-reply-latest/);
});

test('隐藏时切换选中且旧响应迟到，恢复后仍只显示最新选中成员', async (t) => {
  const f = await ready(t), { p, members } = f;
  p.el.offsetParent = null;
  const nodes = elementCounter(f);
  const requests = new Map();
  f.state.member = (id) => {
    const request = deferred();
    requests.set(id, request);
    return request.promise;
  };
  p.openMember(members[1].id);
  p.openMember(members[0].id);
  assert.equal(requests.size, 2);
  requests.get(members[0].id).resolve({ ...memberDetail(members[0]), assigned: 'latest-selected-a' });
  await flush();
  // 这个 deferred 故意忽略 abort，验证 memberSeq 对迟到响应的既有保护。
  requests.get(members[1].id).resolve({ ...memberDetail(members[1]), assigned: 'stale-selected-b' });
  await flush();
  assert.equal(nodes(), 0);
  assert.equal(p.selected, members[0].id);
  assert.equal(p.member.data.assigned, 'latest-selected-a');
  assert.doesNotMatch(p.body.textContent, /latest-selected-a|stale-selected-b/);

  p.el.offsetParent = {};
  p.ensureOpen();
  await flush();
  assert.equal(p.selected, members[0].id);
  assert.match(p.body.textContent, /latest-selected-a/);
  assert.doesNotMatch(p.body.textContent, /stale-selected-b/);

  f.state.member = null;
  p.openMember(members[1].id);
  await flush();
  assert.equal(p.selected, members[1].id);
  assert.equal(p.member.data.id, members[1].id);
  assert.match(p.body.textContent, new RegExp(members[1].name));
});
