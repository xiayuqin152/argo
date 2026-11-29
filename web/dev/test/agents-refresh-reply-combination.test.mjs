import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, installClock, tick, enter } from './support/agents-combination-review-fixture.mjs';

const question = { questionID: 'q1', agent: 'agent', count: 1, options: ['允许', '拒绝'], text: '保持同一个问题' };
const get = (f, type, index = 0) => f.requests.filter(r => r.type === type)[index];
async function loaded(f, changes = {}) {
  const view = f.render('q1', changes);
  await f.p.load(); await tick();
  return { ...f.view(), original: view };
}
async function finalFeed(f, first, final) {
  const pending = f.refresh('workspace', new Set(['run']));
  f.queue('host', 'workspace', { run: 'run' }); f.advance(200);
  const gets = f.requests.filter(r => r.type === 'agents');
  assert.equal(gets.length, 1);
  gets[0].resolve([first]); await tick();
  const reread = f.requests.filter(r => r.type === 'agents');
  assert.equal(reread.length, 2, 'the final event requires a fresh GET after the old one settles');
  reread[1].resolve([final]); await pending;
  f.advance(500); await tick();
}
async function retryableMember(f) {
  await loaded(f);
  f.server.holdMember = true;
  f.p.openMember('member');
  get(f, 'member').reject(Object.assign(Error('temporary member outage'), { status: 503 }));
  await tick();
  assert.equal(f.p.member.error, 'temporary member outage');
  const retry = f.p.body.querySelectorAll('button').find(button => button.textContent === '重试');
  assert.ok(retry, 'the member error offers a retry action');
  return retry;
}

test('final feed reread coexists with the live selection and WebKit IME carry', async () => {
  const f = installClock(fixture()), view = await loaded(f, { ask: question });
  f.edit(view, '组合草稿😀'); view.input.setSelectionRange(1, 4, 'backward');
  view.input.dispatch('compositionstart');
  view.input.value = '尚未派发 input 的中文😀';
  enter(view.input, { isComposing: true, keyCode: 229 });
  const base = { ...f.p.agent };
  await finalFeed(f, { ...base, activity: '旧活动' }, { ...base, activity: '最终活动', ask: { ...question, text: '最终问题文本' } });
  const current = f.view();
  assert.equal(current.input, view.input);
  assert.equal(f.document.activeElement, view.input);
  assert.equal(current.input.value, '尚未派发 input 的中文😀');
  assert.deepEqual([current.input.selectionStart, current.input.selectionEnd, current.input.selectionDirection], [1, 4, 'backward']);
  assert.equal(f.p.body.querySelector('.q').textContent, '最终问题文本');
  assert.equal(f.p.agent.activity, '最终活动');
  assert.equal(f.p.askReply.ime.composing, true);
  view.input.dispatch('compositionend'); view.input.dispatch('input');
  assert.equal(enter(view.input).defaultPrevented, true); assert.equal(f.calls.length, 0);
  enter(view.input); assert.equal(f.calls.length, 1);
  f.response.resolve({ status: 'sent' }); await tick();
});

for (const first of ['free', 'option']) test(`final feed and repeated member selection keep the pending question lock (${first})`, async () => {
  const f = installClock(fixture()), view = await loaded(f, { ask: question });
  f.edit(view, '发送期间保留的草稿');
  const sending = first === 'free' ? view.button.onclick() : f.p.body.querySelector('.ask-opt').onclick();
  const reply = f.p.askReply;
  f.p.openMember('member'); await tick();
  const base = { ...f.p.agent };
  await finalFeed(f, { ...base, activity: '旧' }, { ...base, activity: '最终' });
  assert.equal(f.p.selected, 'member'); assert.equal(f.p.askReply, reply); assert.equal(reply.pending, true);
  f.p.back(); const current = f.view();
  assert.equal(current.input, view.input); assert.equal(current.button.disabled, true);
  await current.button.onclick(); await f.p.body.querySelector('.ask-opt').onclick();
  assert.equal(f.calls.length, 1);
  f.response.reject(Error('fixture retryable refusal')); await sending;
  assert.equal(current.button.disabled, false); assert.equal(current.input.value, '发送期间保留的草稿');
  assert.equal(f.leafWrites.filter(w => w.memberId === 'member').length, 1);
});

test('real press click microtask and util release keep the final feed notice and draft', async () => {
  const f = installClock(fixture()), view = await loaded(f, { ask: question });
  f.edit(view, '旧问题的草稿');
  await f.documentEvent('pointerdown', view.button);
  f.context.sessionNotices.push(() => f.context.h('div.combination-notice', '最后事件的提示'));
  const base = { ...f.p.agent };
  await finalFeed(f, base, { ...base, activity: '最后事件活动', ask: { ...question, text: '最后事件问题' } });
  assert.equal(f.p.body.querySelector('.combination-notice'), null);
  await f.documentEvent('click', view.button);
  assert.equal(f.p.body.querySelector('.combination-notice')?.textContent, '最后事件的提示');
  f.advance(0);
  assert.equal(f.p.body.querySelector('.combination-notice')?.textContent, '最后事件的提示');
  assert.equal(f.p.body.querySelector('.q').textContent, '最后事件问题');
  assert.equal(f.p.body._morph, undefined);
  assert.equal(f.view().input, view.input); assert.equal(view.input.value, '旧问题的草稿');
});

for (const change of ['host', 'workspace', 'run']) test(`old detail/member/reply responses cannot enter the changed ${change} scope`, async () => {
  const f = installClock(fixture()), view = await loaded(f, { ask: question });
  f.edit(view, '原 scope 的回答'); const sending = view.button.onclick();
  f.server.holdDetail = true; f.server.holdMember = true;
  const before = f.p.detail;
  const loading = f.p.load(); f.p.openMember('member');
  const detail = f.requests.findLast(r => r.type === 'detail'), member = f.requests.findLast(r => r.type === 'member');
  if (change === 'host') f.setHost('host-two');
  if (change === 'workspace') f.context.app.wsId = 'workspace-two';
  if (change === 'run') f.p.run = 'run-two';
  f.p.selected = null;
  const current = f.render('q2'); f.edit(current, '新 scope 草稿');
  detail.resolve({ id: 'old-lead', members: [] }); member.resolve({ id: 'member', name: 'old-member' });
  f.response.resolve({ status: 'sent' }); await loading; await sending; await tick();
  assert.equal(f.p.detail, before); assert.equal(f.p.member?.data?.name, undefined);
  assert.equal(current.input.value, '新 scope 草稿'); assert.equal(f.focused.length, 0);
  assert.equal(f.requests.filter(r => r.type === 'artifacts').length, 1, 'old detail never starts secondary data in the new scope');
});

test('a transient member failure has a keyboard-focusable retry that dedupes clicks and recovers', async () => {
  const f = installClock(fixture()), retry = await retryableMember(f);
  assert.equal(retry.tagName, 'BUTTON');
  assert.equal(retry.getAttribute('type'), 'button');
  assert.equal(retry.disabled, false);
  assert.equal(retry.matches(f.context.FOCUSABLE), true);
  retry.focus();
  assert.equal(f.document.activeElement, retry);
  const pending = retry.onclick();
  const duplicate = retry.onclick();
  assert.equal(f.requests.filter(r => r.type === 'member').length, 2, 'the initial read and one retry are the only requests');
  get(f, 'member', 1).resolve({ id: 'member', name: '恢复成员', changes: [] });
  await pending; await duplicate; await tick();
  assert.equal(f.p.member.loading, false);
  assert.equal(f.p.member.error, '');
  assert.equal(f.p.member.data.name, '恢复成员');
  assert.match(f.p.body.textContent, /恢复成员/);
});

for (const change of ['member', 'host', 'workspace', 'dispose']) test(`a late member retry cannot overwrite the changed ${change} scope`, async () => {
  const f = installClock(fixture()), retry = await retryableMember(f);
  const pending = retry.onclick(), request = get(f, 'member', 1);
  const before = f.p.member;
  let current;
  if (change === 'member') current = f.p.openMember('member-two');
  if (change === 'host') { f.setHost('host-two'); current = f.p.loadMember('member'); }
  if (change === 'workspace') { f.context.app.wsId = 'workspace-two'; current = f.p.openMember('member-two'); }
  if (change === 'dispose') f.p.dispose();
  if (change !== 'dispose') {
    const id = change === 'member' || change === 'workspace' ? 'member-two' : 'member';
    get(f, 'member', 2).resolve({ id, name: '当前成员', changes: [] });
    await current; await tick();
  }
  request.resolve({ id: 'member', name: '旧重试成员', changes: [] });
  await pending; await tick();
  if (change === 'dispose') {
    assert.equal(f.p.member, before, 'dispose leaves the abandoned state untouched');
    assert.equal(f.p.member.data, null);
  } else {
    assert.equal(f.p.member.data.id, change === 'member' || change === 'workspace' ? 'member-two' : 'member');
    assert.equal(f.p.member.data.name, '当前成员');
  }
});

test('a 404 retry returns to the team empty state without automatic retries', async () => {
  const f = installClock(fixture()), retry = await retryableMember(f);
  const pending = retry.onclick();
  get(f, 'member', 1).reject(Object.assign(Error('gone'), { status: 404 }));
  await pending; await tick();
  assert.equal(f.p.selected, null);
  assert.equal(f.p.member, null);
  assert.equal(f.p.body.querySelectorAll('button').some(button => button.textContent === '重试'), false);
  f.advance(5000); await tick();
  assert.equal(f.requests.filter(r => r.type === 'member').length, 2);
});

for (const entry of ['tab', 'pane-body']) test(`${entry} rename merges the current final-feed card while preserving its reply draft`, async () => {
  const f = installClock(fixture()), view = await loaded(f, { ask: question });
  f.edit(view, '重命名时保留的草稿'); view.input.setSelectionRange(2, 5, 'backward');
  const pending = entry === 'tab' ? f.p.rename('new title') : f.renameFromPane();
  if (entry === 'pane-body') { await tick(); f.prompt.resolve('new title'); await tick(); }
  const rename = get(f, 'rename'), base = { ...f.p.agent };
  await finalFeed(f, base, { ...base, activity: '最终活动' });
  const current = f.context.app.agents.get('run');
  rename.resolve({ title: 'new title' }); await pending;
  assert.equal(f.p.agent, current); assert.equal(current.title, 'new title');
  const reread = f.requests.filter(r => r.type === 'agents').at(-1);
  reread.resolve([{ ...current }]); await tick();
  f.advance(500); await tick();
  assert.equal(f.p.agent.title, 'new title'); assert.equal(f.view().input, view.input);
  assert.equal(view.input.value, '重命名时保留的草稿');
  assert.deepEqual([view.input.selectionStart, view.input.selectionEnd, view.input.selectionDirection], [2, 5, 'backward']);
});

test('pane-body rename leaves a removed card and disposed pane untouched', async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent, pending = f.renameFromPane();
  await tick(); f.prompt.resolve('new title'); await tick();
  const rename = get(f, 'rename'); assert.equal(rename.hostID, 'host');
  f.putCard(null); f.p.disposed = true; const headers = f.headerUpdates.length;
  rename.resolve({ title: 'new title' }); await pending;
  assert.equal(f.context.app.agents.size, 0);
  assert.equal(f.p.agent, null, 'the removed card stays removed from the pane');
  assert.equal(old.title, 'old title'); assert.equal(f.headerUpdates.length, headers);
  assert.equal(f.focused.length, 0);
});

test('pane-body rename preserves the current refreshed card and its newer manual title', async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent, pending = f.renameFromPane();
  await tick(); f.prompt.resolve('new title'); await tick();
  const snapshot = { ...old, activity: 'fresh card', title: 'newer title' };
  const reading = f.refresh('workspace', new Set(['run']));
  get(f, 'agents').resolve([snapshot]); await reading;
  const current = f.context.app.agents.get('run');
  get(f, 'rename').resolve({ title: 'new title' }); await pending;
  assert.equal(f.context.app.agents.get('run'), current); assert.equal(current.title, 'newer title');
  assert.equal(f.p.agent, current); assert.equal(f.p.agent.activity, 'fresh card');
  assert.equal(old.title, 'old title');
});

test('rename dialog keeps its original host and pane scope after focus changes', async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent, pending = f.renameFromPane(); await tick();
  f.setHost('host-two'); f.context.app.wsId = 'workspace-two';
  const other = { ...old, hostID: 'host-two', ws: 'workspace-two', title: 'other host title' };
  f.putCard(other); const headers = f.headerUpdates.length;
  f.prompt.resolve('new title'); await tick();
  const rename = get(f, 'rename');
  assert.equal(rename.hostID, 'host'); assert.equal(rename.run, 'run');
  rename.resolve({ title: 'new title' }); await pending;
  assert.equal(old.title, 'new title'); assert.equal(other.title, 'other host title');
  assert.equal(f.p.agent, other); assert.equal(f.headerUpdates.length, headers);
  assert.equal(f.focused.length, 0);
  assert.deepEqual(f.publications.map(([event]) => event), ['agents-host']);
  assert.equal(f.notices.length, 0);
});

for (const entry of ['pane-body', 'sidebar']) test(`${entry} rename snapshots fallback host/workspace/run before loading slash commands`, async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent;
  delete old.hostID; delete old.ws;
  old.latestTitle = 'original suggestion';
  let commands;
  f.context.slashTable = () => new Promise(resolve => { commands = resolve; });
  const pending = entry === 'pane-body' ? f.renameFromPane() : f.context.renameAgentDialog(old);
  f.setHost('host-two'); f.context.app.wsId = 'workspace-two'; f.p.run = 'run-two';
  const other = { ...old, hostID: 'host-two', ws: 'workspace-two', run: 'run-two', title: 'other title', latestTitle: 'other suggestion' };
  f.putCard(other); const headers = f.headerUpdates.length;
  commands([]); await tick();
  assert.equal(f.prompt.args[1].value, 'old title');
  assert.equal(f.prompt.args[1].suggest.value, 'original suggestion');
  f.prompt.resolve('new title'); await tick();
  const rename = get(f, 'rename');
  assert.deepEqual([rename.hostID, rename.run], ['host', 'run']);
  rename.resolve({ title: 'new title' });
  assert.equal(await pending, false, 'the new scope needs no caller redraw');
  assert.equal(old.title, 'new title'); assert.equal(other.title, 'other title');
  assert.equal(f.p.agent, other); assert.equal(f.headerUpdates.length, headers);
  assert.equal(f.focused.length, 0); assert.equal(f.notices.length, 0);
  assert.deepEqual(f.publications.map(([event]) => event), ['agents-host']);
});

for (const change of ['host', 'workspace', 'run']) test(`pane-body rename receipt leaves the changed ${change} scope and focus intact`, async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent, pending = f.renameFromPane();
  await tick(); f.prompt.resolve('new title'); await tick();
  const current = { ...old, activity: 'fresh original activity' };
  f.putCard(current);
  if (change === 'host') f.setHost('host-two');
  if (change === 'workspace') f.context.app.wsId = 'workspace-two';
  if (change === 'run') f.p.run = 'run-two';
  const view = f.render('q2', { title: 'other title' }); f.edit(view, 'new scope draft');
  const other = f.p.agent;
  if (change === 'run') {
    // Both runs remain in this workspace while the pane shows the second.
    f.context.app.agentsByWs.bound('host').set('workspace', [current, other]);
    f.context.app.agents.set(current.run, current);
  }
  const headers = f.headerUpdates.length;
  get(f, 'rename').resolve({ title: 'new title' }); await pending;
  assert.equal(current.title, 'new title'); assert.equal(current.activity, 'fresh original activity');
  assert.equal(old.title, 'old title'); assert.equal(other.title, 'other title');
  assert.equal(f.p.agent, other); assert.equal(f.headerUpdates.length, headers);
  assert.equal(f.view().input, view.input); assert.equal(view.input.value, 'new scope draft');
  assert.equal(f.document.activeElement, view.input);
  assert.equal(f.focused.length, 0); assert.equal(f.notices.length, 0);
});

for (const first of ['tab', 'pane-body']) test(`tab and pane-body rename share reply ordering when ${first} starts first`, async () => {
  const f = installClock(fixture()); f.render();
  const one = first === 'tab' ? f.p.rename('first title') : f.renameFromPane();
  if (first === 'pane-body') { await tick(); f.prompt.resolve('first title'); await tick(); }
  const two = first === 'tab' ? f.renameFromPane() : f.p.rename('second title');
  if (first === 'tab') { await tick(); f.prompt.resolve('second title'); await tick(); }
  get(f, 'rename', 1).resolve({ title: 'second title' }); await two;
  const current = f.p.agent, headers = f.headerUpdates.length;
  get(f, 'rename').resolve({ title: 'first title' }); await one;
  assert.equal(current.title, 'second title'); assert.equal(f.p.agent, current);
  assert.equal(f.headerUpdates.length, headers);
  assert.equal(f.publications.filter(([event]) => event === 'agents-changed').length, 1);
});

test('sidebar rename merges the refreshed card and preserves a newer manual title', async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent, pending = f.context.renameAgentDialog(old);
  await tick(); f.prompt.resolve('new title'); await tick();
  const current = { ...old, title: 'newer title', activity: 'fresh activity' };
  f.putCard(current);
  get(f, 'rename').resolve({ title: 'new title' });
  assert.equal(await pending, false);
  assert.equal(f.p.agent, current); assert.equal(current.title, 'newer title');
  assert.equal(current.activity, 'fresh activity'); assert.equal(old.title, 'old title');
  assert.equal(f.publications.length, 0); assert.equal(f.notices.length, 0);
});

for (const first of ['tab', 'pane-body', 'sidebar']) test(`a later sidebar clear wins over an older ${first} rename even when it restores the initial title`, async () => {
  const f = installClock(fixture()); f.render();
  const card = f.p.agent;
  const one = first === 'tab' ? f.p.rename('first title') : first === 'pane-body' ? f.renameFromPane() : f.context.renameAgentDialog(card);
  if (first !== 'tab') { await tick(); f.prompt.resolve('first title'); await tick(); }
  const two = f.context.renameAgentDialog(card); await tick();
  f.prompt.resolve(''); await tick();
  get(f, 'rename', 1).resolve({ title: 'old title' }); await two;
  const headers = f.headerUpdates.length, publications = f.publications.length, notices = f.notices.length;
  get(f, 'rename').resolve({ title: 'first title' }); await one;
  assert.equal(card.title, 'old title', 'the latest clear owns the resulting automatic title');
  assert.equal(f.p.agent, card); assert.equal(f.headerUpdates.length, headers);
  assert.equal(f.publications.length, publications); assert.equal(f.notices.length, notices);
});

for (const [value, checked] of [['native title', true], ['local title', false], ['', true]]) test(`rename dialog preserves native checkbox semantics (${value || 'clear'}, ${checked})`, async () => {
  const f = installClock(fixture()); f.render();
  f.context.slashTable = async () => [{ name: 'rename' }];
  const pending = f.renameFromPane(); await tick();
  assert.equal(f.prompt.args[1].check.label, '同时让 CLI 记住这个名字');
  f.prompt.resolve({ value, checked }); await tick();
  const rename = get(f, 'rename');
  assert.equal(rename.native, checked && !!value);
  const resolved = value || 'automatic title';
  rename.resolve({ title: resolved, native: checked && value ? '已排队' : undefined });
  assert.equal(await pending, true); assert.equal(f.p.agent.title, resolved);
  assert.equal(f.notices.at(-1)[0], checked && value ? '已重命名；已排队' : '已重命名');
});

test('cancelled rename sends no request and leaves the card unchanged', async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent, pending = f.renameFromPane(); await tick();
  f.prompt.resolve(null); assert.equal(await pending, false);
  assert.equal(get(f, 'rename'), undefined); assert.equal(old.title, 'old title');
  assert.equal(f.publications.length, 0); assert.equal(f.notices.length, 0);
});

for (const background of [false, true]) test(`rename failure keeps the current card and scopes its feedback (background ${background})`, async () => {
  const f = installClock(fixture()); f.render();
  const old = f.p.agent, pending = f.renameFromPane();
  await tick(); f.prompt.resolve('new title'); await tick();
  if (background) { f.setHost('host-two'); f.context.app.wsId = 'workspace-two'; }
  get(f, 'rename').reject(Error('rename refused'));
  assert.equal(await pending, false); assert.equal(old.title, 'old title');
  assert.equal(f.publications.length, 0); assert.equal(f.focused.length, 0);
  assert.equal(f.notices.length, background ? 0 : 1);
  if (!background) assert.equal(f.notices[0][0], '重命名失败：');
});
