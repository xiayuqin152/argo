import test from 'node:test';
import assert from 'node:assert/strict';
import { approvalHarness, pending, flush, deferred, button, find } from './approval-harness.mjs';

async function fixture() {
  const h = approvalHarness([pending()]), chat = h.chat();
  h.page.sock().up(); h.page.frame('agent-approvals', '', pending()); await flush();
  chat.input.value = 'keep draft'; chat.notice.textContent = 'current notice';
  return { h, chat, body: chat.approvals.children[0], notification: h.pendingCards()[0].body };
}
const status = (body) => find(body, '.agent-approval-status').textContent;
const error = (body) => find(body, '.agent-approval-error').textContent;

test('Chat and notification share a whole-card lock, preserve controls and show executed receipt', async () => {
  const { h, chat, body, notification } = await fixture(), post = deferred();
  h.setDecide(() => post.promise);
  find(body, 'details').open = true;
  const writing = button(body, '确认执行').click();
  assert.equal(status(body), '正在提交决定…');
  for (const card of [body, notification]) {
    assert.equal(button(card, '确认执行').disabled, true); assert.equal(button(card, '拒绝').disabled, true);
    await button(card, '确认执行').onclick(); await button(card, '拒绝').onclick();
  }
  assert.equal(h.posts.length, 1); assert.equal(chat.approvals.children[0], body);
  post.resolve({ ...pending(), status: 'executed' }); await writing;
  assert.equal(status(body), '已执行'); assert.equal(status(notification), '已执行');
  assert.equal(button(body, '拒绝').hidden, true); assert.equal(find(body, 'details').open, true);
  assert.equal(chat.notice.textContent, 'current notice'); assert.equal(chat.input.value, 'keep draft');
});

test('rejection retains an explicit rejected receipt', async () => {
  const { h, body, notification } = await fixture();
  await button(notification, '拒绝').click();
  assert.equal(h.posts.length, 1); assert.equal(h.posts[0].approve, false);
  assert.equal(status(body), '已拒绝'); assert.equal(status(notification), '已拒绝');
  assert.equal(h.toasts[0].timeout, 5000);
  await button(body, '确认执行').onclick(); assert.equal(h.posts.length, 1);
});

test('the existing session-trash undo remains available once for an executed decision', async () => {
  const { h, body } = await fixture();
  h.setDecide(async () => ({ ...pending(), status: 'executed', result: { trash: 'fixture-trash' } }));
  await button(body, '确认执行').click();
  const undo = h.toasts.find((card) => card.options?.action?.label === '撤销');
  assert.ok(undo); await undo.options.action.run();
  assert.deepEqual(h.restores, [{ hostID: 'self', id: 'fixture-trash' }]);
  h.page.frame('agent-approvals', '', { ...pending(), status: 'executed', result: { trash: 'fixture-trash' } });
  assert.equal(h.toasts.filter((card) => card.options?.action?.label === '撤销').length, 1);
});

test('403 retains the original request and inline error, reads pending, and needs an explicit retry', async () => {
  const { h, chat, body } = await fixture();
  h.setDecide(async () => { throw Error('HTTP 403: fixture user refusal'); });
  await button(body, '确认执行').click();
  assert.match(error(body), /403/); assert.equal(status(body), '待确认');
  assert.equal(h.gets.length, 1); assert.equal(h.gets[0].id, 'ap-old'); assert.equal(h.posts.length, 1);
  assert.equal(button(body, '拒绝').disabled, false); assert.equal(chat.notice.textContent, 'current notice');
  h.setDecide(async () => ({ ...pending(), status: 'executed' }));
  await button(body, '确认执行').click();
  assert.equal(h.posts.length, 2); assert.equal(status(body), '已执行'); assert.equal(error(body), '');
});

for (const [name, finalStatus] of [['409 conflict', 'rejected'], ['lost response', 'executed']]) test(`${name} reads the original decision without replaying POST`, async () => {
  const { h, body } = await fixture();
  h.setDecide(async () => { throw Error(name); });
  h.setDetail(async () => ({ ...pending(), status: finalStatus }));
  await button(body, '确认执行').click();
  assert.equal(h.posts.length, 1); assert.equal(h.gets.length, 1);
  assert.equal(body.dataset.status, finalStatus); assert.equal(error(body), '');
  await button(body, '拒绝').onclick(); assert.equal(h.posts.length, 1);
});

test('unknown transport outcome disables both decisions and offers a read-only status check', async () => {
  const { h, body } = await fixture();
  h.setDecide(async () => { throw Error('disconnected'); });
  h.setDetail(async () => { throw Error('still offline'); });
  await button(body, '拒绝').click();
  assert.equal(status(body), '状态待核实'); assert.match(error(body), /still offline/);
  assert.equal(button(body, '确认执行').disabled, true); assert.equal(button(body, '拒绝').disabled, true);
  await button(body, '确认执行').onclick(); assert.equal(h.posts.length, 1);
  const read = deferred(); h.setDetail(() => read.promise);
  const checking = button(body, '核实状态').click();
  await button(body, '核实状态').onclick(); assert.equal(h.gets.length, 2);
  read.resolve(pending()); await checking;
  assert.equal(status(body), '待确认'); assert.equal(button(body, '拒绝').disabled, false);
  assert.equal(h.posts.length, 1); assert.equal(error(body), '');
});

test('a failed operation is a terminal receipt with its own error and feedback disposition', async () => {
  const { h, body, notification } = await fixture();
  h.setDecide(async () => ({ ...pending(), status: 'failed', result: { error: 'fixture disk full' }, feedbackError: '结果不自动回传：原会话已变更' }));
  await button(body, '确认执行').click();
  for (const card of [body, notification]) {
    assert.equal(status(card), '执行失败'); assert.equal(error(card), 'fixture disk full');
    assert.equal(card.children.find((child) => child?.textContent?.includes('原会话')).hidden, false);
    assert.equal(button(card, '确认执行').disabled, true);
  }
  await button(body, '拒绝').onclick(); assert.equal(h.posts.length, 1);
});

test('accepted and executed feed states win over late approved or pending HTTP answers', async () => {
  const { h, body } = await fixture(), post = deferred(); h.setDecide(() => post.promise);
  const writing = button(body, '确认执行').click();
  h.page.frame('agent-approvals', '', { ...pending(), status: 'approved' });
  assert.equal(status(body), '已确认 · 执行中');
  h.page.frame('agent-approvals', '', { ...pending(), status: 'executed' });
  h.page.frame('agent-approvals', '', { ...pending(), status: 'executed', feedbackError: '结果不自动回传：原会话已变更' });
  post.resolve({ ...pending(), status: 'approved' }); await writing;
  assert.equal(status(body), '已执行');
  assert.ok(body.children.some((child) => child?.textContent?.includes('原会话已变更')));
  h.page.frame('agent-approvals', '', pending());
  assert.equal(status(body), '已执行'); assert.equal(h.pendingCards().length, 0);
});

test('a live final decision wins over an older recovery GET', async () => {
  const { h, body } = await fixture(), read = deferred();
  h.setDecide(async () => { throw Error('response lost'); }); h.setDetail(() => read.promise);
  const writing = button(body, '确认执行').click(); await flush();
  h.page.frame('agent-approvals', '', { ...pending(), status: 'executed' });
  read.resolve(pending()); await writing;
  assert.equal(status(body), '已执行'); assert.equal(error(body), ''); assert.equal(h.posts.length, 1);
});

test('a live accepted decision resolves uncertainty even when an older recovery read fails', async () => {
  const { h, body } = await fixture(), read = deferred();
  h.setDecide(async () => { throw Error('response lost'); }); h.setDetail(() => read.promise);
  const writing = button(body, '确认执行').click(); await flush();
  h.page.frame('agent-approvals', '', { ...pending(), status: 'approved' });
  read.reject(Error('old read timeout')); await writing;
  assert.equal(status(body), '已确认 · 执行中'); assert.equal(error(body), '');
  assert.equal(button(body, '确认执行').disabled, true); assert.equal(h.posts.length, 1);
});

test('a live accepted decision resolves an earlier unknown transport outcome', async () => {
  const { h, body } = await fixture();
  h.setDecide(async () => { throw Error('response lost'); }); h.setDetail(async () => { throw Error('offline'); });
  await button(body, '确认执行').click(); assert.equal(status(body), '状态待核实');
  h.page.frame('agent-approvals', '', { ...pending(), status: 'approved' });
  assert.equal(status(body), '已确认 · 执行中'); assert.equal(error(body), '');
});

for (const failure of [false, true]) test(`late ${failure ? 'failed' : 'successful'} decision cannot change another host with the same request id`, async () => {
  const { h, body } = await fixture(), post = deferred(); h.setDecide(() => post.promise);
  const writing = button(body, '确认执行').click();
  h.setActive({ hostID: 'other' }); h.page.bus.emit('host', 'other');
  const current = pending('ap-old', { run: 'new-run' }); h.setItems([current]);
  const otherChat = h.chat({ hostID: 'other', agent: { run: 'new-run', engine: 'claude' } });
  h.page.sock().up(); h.page.frame('agent-approvals', '', current); await flush();
  otherChat.notice.textContent = 'other host notice';
  if (failure) post.reject(Error('old host error')); else post.resolve({ ...pending(), status: 'executed' });
  await writing;
  assert.equal(status(otherChat.approvals.children[0]), '待确认'); assert.equal(otherChat.notice.textContent, 'other host notice');
  assert.equal(h.pendingCards().length, 1); assert.equal(h.posts[0].hostID, 'self'); assert.equal(h.errors.length, 0);
});

test('a new run in a reused terminal hides old requests and invalidates detached actions', async () => {
  const { h, chat, body } = await fixture(), post = deferred(); h.setDecide(() => post.promise);
  const writing = button(body, '确认执行').click();
  chat.p.agent = { run: 'new-run', engine: 'claude' }; chat.update();
  h.page.frame('agent-approvals', '', pending('new-request', { run: 'new-run' }));
  const current = chat.approvals.children[0]; assert.equal(current.dataset.approval, 'new-request');
  chat.notice.textContent = 'new run notice';
  const toastsBefore = h.toasts.length;
  post.resolve({ ...pending(), status: 'executed', result: { trash: 'fixture-old-trash' } }); await writing;
  assert.equal(chat.approvals.children.length, 1); assert.equal(status(current), '待确认');
  assert.equal(chat.notice.textContent, 'new run notice');
  assert.equal(h.toasts.length, toastsBefore, 'an old run cannot open a new undo notice');
  await button(body, '确认执行').onclick(); assert.equal(h.posts.length, 1);
});

for (const change of ['identity', 'disposed', 'hidden']) test(`a stale ${change} card action sends no request`, async () => {
  const { h, chat, body } = await fixture();
  if (change === 'identity') chat.identity = { ...chat.identity, session: 'new-native' };
  if (change === 'disposed') chat.disposed = true;
  if (change === 'hidden') chat.active = false;
  await button(body, '确认执行').onclick(); await button(body, '拒绝').onclick();
  assert.equal(h.posts.length, 0);
});

test('workspace, managed run and unmanaged terminal matching keep unrelated requests out of Chat', async () => {
  const { h, chat } = await fixture();
  for (const item of [pending('foreign-workspace', { workspace: 'foreign' }), pending('old-run', { run: 'retired-run' }), pending('unmanaged', { run: '' })]) h.page.frame('agent-approvals', '', item);
  assert.deepEqual(chat.approvals.children.map((card) => card.dataset.approval), ['ap-old']);
  const unmanaged = h.chat({ agent: null });
  h.page.frame('agent-approvals', '', pending('own-terminal', { run: '' }));
  h.page.frame('agent-approvals', '', pending('other-terminal', { run: '', terminal: 'foreign' }));
  assert.deepEqual(unmanaged.approvals.children.map((card) => card.dataset.approval), ['own-terminal']);
});

for (const change of ['host', 'workspace', 'run', 'identity', 'disposed']) for (const failure of [false, true]) test(`late approval list ${failure ? 'error' : 'result'} after ${change} preserves current state`, async () => {
  const { chat } = await fixture(), read = deferred(); chat.api.agentApprovals = () => read.promise;
  const reading = chat.loadApprovals();
  if (change === 'host') chat.p.hostID = 'other';
  if (change === 'workspace') chat.p.ws = 'other';
  if (change === 'run') { chat.p.agent.run = 'new-run'; chat.identity = { run: 'new-run' }; }
  if (change === 'identity') chat.identity = { ...chat.identity, session: 'new-native' };
  if (change === 'disposed') chat.disposed = true;
  const current = new Map([['new', pending('new')]]); chat.approvalItems = current; chat.notice.textContent = 'current state';
  if (failure) read.reject(Error('old list error')); else read.resolve({ items: [] }); await reading;
  assert.equal(chat.approvalItems, current); assert.equal(chat.notice.textContent, 'current state');
});

test('an older Chat list failure cannot erase a newer live receipt or replace its notice', async () => {
  const { h, chat, body } = await fixture(), read = deferred(); chat.api.agentApprovals = () => read.promise;
  const reading = chat.loadApprovals();
  h.page.frame('agent-approvals', '', { ...pending(), status: 'executed' });
  read.reject(Error('old list error')); await reading;
  assert.equal(chat.approvalItems.get('ap-old').status, 'executed');
  assert.equal(status(body), '已执行'); assert.equal(chat.notice.textContent, 'current notice');
});

for (const finalStatus of ['executed', 'rejected', 'failed']) test(`reconnect reads the exact ${finalStatus} receipt for a missing pending item`, async () => {
  const { h, body } = await fixture();
  h.setItems([]); h.setDetail(async () => ({ ...pending(), status: finalStatus, error: finalStatus === 'failed' ? 'fixture failure' : '' }));
  h.page.sock().down(); h.page.sock().up(); await flush();
  assert.equal(body.dataset.status, finalStatus); assert.equal(h.gets.length, 1); assert.equal(h.gets[0].id, 'ap-old');
  assert.equal(h.posts.length, 0); assert.equal(h.pendingCards().length, 0);
});

for (const finalStatus of ['approved', 'executed', 'rejected', 'failed']) test(`a remounted Chat cannot revive ${finalStatus} as pending from a stale list`, async () => {
  const { h } = await fixture();
  h.page.frame('agent-approvals', '', { ...pending(), status: finalStatus });
  const remounted = h.chat(); remounted.api.agentApprovals = async () => ({ items: [pending()] });
  await remounted.loadApprovals();
  const body = remounted.approvals.children[0];
  assert.equal(body.dataset.status, finalStatus); assert.equal(button(body, '确认执行').disabled, true);
  await button(body, '确认执行').onclick(); assert.equal(h.posts.length, 0);
});

test('reconnect re-reads an accepted execution and retains uncertainty inline when a read fails', async () => {
  const { h, body } = await fixture();
  h.page.frame('agent-approvals', '', { ...pending(), status: 'approved' }); h.setItems([]);
  h.setDetail(async () => { throw Error('fixture read timeout'); });
  h.page.sock().down(); h.page.sock().up(); await flush();
  assert.equal(status(body), '状态待核实'); assert.match(error(body), /timeout/); assert.equal(h.errors.length, 0);
  h.setDetail(async () => ({ ...pending(), status: 'executed' }));
  h.page.sock().down(); h.page.sock().up(); await flush();
  assert.equal(status(body), '已执行'); assert.equal(error(body), ''); assert.equal(h.posts.length, 0);
});

test('a live final receipt wins over an in-flight reconnect readback', async () => {
  const { h, body } = await fixture(), read = deferred();
  h.setItems([]); h.setDetail(() => read.promise);
  h.page.sock().down(); h.page.sock().up(); await flush();
  assert.equal(h.gets.length, 1);
  h.page.frame('agent-approvals', '', { ...pending(), status: 'executed' });
  read.resolve(pending()); await flush();
  assert.equal(status(body), '已执行'); assert.equal(h.pendingCards().length, 0);
});

test('BUG-7: a live approval event for another Agent before first Chat open does not skip loading pre-existing pending approvals', async () => {
  const existing = pending('ap-existing', { run: 'run-a', terminal: 'term-a' });
  const other = pending('ap-other', { run: 'run-b', terminal: 'term-b' });
  const h = approvalHarness([existing]);
  const chatA = h.chat({ id: 'term-a', agent: { run: 'run-a', engine: 'claude' } });
  chatA.active = false;
  // A single live event for Agent B arrives on the same host before Chat A opens.
  h.page.bus.emit('agent-approval', { hostID: 'self', item: other, live: true });
  assert.equal(chatA.approvalItems?.size, 1, 'live event initialized approvalItems Map');
  assert.equal(chatA.approvalsLoaded, false, 'single live event must not mark host snapshot hydrated');
  // Opening Chat A runs showWindow -> MUST still call GET /api/agent-approvals and render existing!
  chatA.active = true;
  const readsBefore = h.reads();
  chatA.showWindow('latest', true, true);
  await flush();
  assert.equal(h.reads() - readsBefore, 1, 'showWindow fetches GET /api/agent-approvals despite prior live event');
  assert.equal(chatA.approvalsLoaded, true);
  assert.deepEqual(chatA.approvals.children.map((c) => c.dataset.approval), ['ap-existing']);

  // Failed initial load with a concurrent live event keeps approvalsLoaded=false so the next window retries.
  const chatC = h.chat({ id: 'term-c', agent: { run: 'run-c', engine: 'claude' } });
  const pendingRead = deferred();
  chatC.api.agentApprovals = () => pendingRead.promise;
  const firstAttempt = chatC.loadApprovals();
  h.page.bus.emit('agent-approval', { hostID: 'self', item: other, live: true });
  pendingRead.reject(Error('transient failure'));
  await firstAttempt;
  assert.equal(chatC.approvalsLoaded, false, 'failed load keeps approvalsLoaded=false even when live event arrived mid-request');
  let retried = 0;
  chatC.api.agentApprovals = async () => { retried++; return { items: [pending('ap-c', { run: 'run-c', terminal: 'term-c' })] }; };
  chatC.showWindow('tail', false, false);
  await flush();
  assert.equal(retried, 1, 'next showWindow retries GET /api/agent-approvals');
  assert.deepEqual(chatC.approvals.children.map((c) => c.dataset.approval), ['ap-c']);
});

test('global snapshot during in-flight loadApprovals preserves approvalVersions guards for live events', async () => {
  const existing = pending('ap-old');
  const fresh = pending('ap-new');
  const h = approvalHarness([existing]);
  const globalRefresh = deferred();
  h.setRead(() => globalRefresh.promise);
  // Opening the socket starts refresh() with state.request = 1 while HTTP is still in flight.
  h.page.sock().up();
  const chat = h.chat();
  const chatRead = deferred();
  chat.api.agentApprovals = () => chatRead.promise;
  // loadApprovals() captures snapshot = 1 (from in-flight refresh()) and seq = 0.
  const loading = chat.loadApprovals();
  // Mid-flight live events: ap-new arrives pending, ap-old is decided executed.
  h.page.frame('agent-approvals', '', fresh);
  h.page.frame('agent-approvals', '', { ...existing, status: 'executed' });
  // Global refresh #1 finishes and emits snapshot = 1 while loadApprovals() is still in flight.
  globalRefresh.resolve({ items: [existing, fresh] });
  await flush();
  assert.equal(chat.approvalGlobalSnapshot, 1);
  // Stale loadApprovals() HTTP response arrives: still has ap-old as pending and lacks ap-new.
  chatRead.resolve({ items: [existing] });
  await loading;
  assert.equal(chat.approvalItems.get('ap-new')?.status, 'pending', 'newly arrived live pending approval survives stale HTTP load');
  assert.equal(chat.approvalItems.get('ap-old')?.status, 'executed', 'newly decided approval is not reverted to pending by stale HTTP load');
  // Once no loadApprovals() is in flight, a newer global snapshot clears approvalVersions cleanly.
  h.page.bus.emit('agent-approval', { hostID: 'self', live: false, snapshot: 2, items: [fresh] });
  assert.equal(chat.approvalVersions?.size || 0, 0, 'global snapshot clears approvalVersions when idle');
});

