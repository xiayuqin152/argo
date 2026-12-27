import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, settle, deferred, sampleMembers, memberDetail } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const button = (p, label) => p.body.querySelectorAll('button').find((el) => el.textContent.includes(label));
test('opening a large session reads only its summary until a member is requested', async t => {
  const f = await teamFixture({ members: sampleMembers(20, 400) });
  const pending = deferred();
  f.state.agent = () => pending.promise;
  const p = f.createPane(); t.after(() => p.dispose()); await settle();
  assert.equal(p.selected, null);
  assert.equal(f.calls.filter(c => c[0] === 'member').length, 0);
  pending.resolve(f.detail()); await settle(); await settle();
  assert.equal(p.selected, null);
  assert.equal(f.calls.filter(c => c[0] === 'member').length, 0);
  assert.equal(f.leaves.length, 0);
});

test('disposed or foreign-scope reads cannot publish late artifacts or member data', async () => {
  const f = await teamFixture(), artifact = deferred(), member = deferred();
  f.state.artifacts = () => artifact.promise; f.state.member = () => member.promise;
  const p = f.createPane({ memberId: f.card.members[0].id }); await settle();
  const before = p.detail, beforeMember = p.member;
  f.state.hostID = 'other'; artifact.resolve([{ path: 'foreign' }]); member.resolve(memberDetail(f.card.members[0]));
  await settle();
  assert.equal(p.detail, before); assert.equal(p.member, beforeMember);
  p.dispose();
});

test('a session failure cannot cancel the independent selected-member request', async () => {
  const f = await teamFixture(), member = deferred();
  f.state.agent = async () => { throw new Error('session unavailable'); };
  f.state.member = () => member.promise;
  const p = f.createPane({ memberId: f.card.members.at(-1).id }); await settle();
  member.resolve(memberDetail(f.card.members.at(-1))); await settle();
  assert.equal(p.member.data.id, p.selected);
  assert.match(byKey(p, 'member-content').textContent, /完成授权范围内/);
  p.dispose();
});

test('Lead reply keeps its live input and IME guard across workspace refreshes', async () => {
  const f = await teamFixture();
  Object.assign(f.card, { state: 'waiting', terminal: 'term', ask: { questionID: 'q1', agent: 'root', count: 1, text: '确认验收', options: ['允许', '拒绝'] } });
  const p = f.createPane(); await settle(); await settle(); p.back();
  const reply = p.askReply, input = reply.input;
  input.value = '中文回复'; input.selectionStart = 2; input.selectionEnd = 4;
  f.dispatch(input, 'input'); reply.ime.start();
  p.render();
  assert.equal(p.body.querySelector('.ask-reply'), input);
  assert.equal(p.askReply, reply); assert.equal(reply.ime.composing, true);
  assert.equal(input.value, '中文回复'); assert.equal(input.selectionStart, 2);
  f.dispatch(input, 'keydown', { key: 'Enter', keyCode: 229, isComposing: true });
  reply.ime.end();
  f.dispatch(input, 'keydown', { key: 'Enter' }); await settle();
  assert.equal(f.calls.filter((c) => c[0] === 'replyAgent').length, 0);
  assert.equal(p.body.querySelector('.ask-reply'), input);
  p.dispose();
});

test('manual names survive workspace rendering and hidden panes do not refetch', async () => {
  const f = await teamFixture(), p = f.createPane(); await settle(); await settle();
  f.card.title = '预览手动标题'; p.onAgents(new Set(['other']));
  assert.match(p.dialog.box.querySelector('header > h2').textContent, /预览手动标题/);
  const reads = f.calls.length;
  p.body.isConnected = false; p.onAgents(new Set(['lead']));
  assert.equal(f.calls.length, reads);
  assert.equal(p.needsRefresh, true);
  p.dispose();
});

test('shared pane keeps the ordinary nonleader member view and failure handling', async () => {
  const f = await teamFixture(); f.card.leader = false;
  f.state.agent = async () => ({ ...f.detail(), leader: false });
  const p = f.createPane({ memberId: 'task:fixture-0' }); await settle(); await settle();
  assert.equal(p.body.querySelector('.team-workspace'), null);
  assert.equal(p.member.data.id, 'task:fixture-0');
  assert.ok(button(p, '返回'));
  f.state.agent = async () => { throw new Error('ordinary failure'); };
  await p.load();
  assert.equal(p.detail, null); assert.equal(p.member.data, null);
  assert.match(p.body.textContent, /ordinary failure/);
  p.dispose();
});
