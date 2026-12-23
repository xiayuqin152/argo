// Real team card/menu, modal/draft/IME and HTTP client; only host transport and
// unrelated views are inert. No browser, native task, terminal or tab is opened.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import vm from 'node:vm';
import { overlayPage } from './support/overlay-page.mjs';
import * as teamModel from '../../js/team-model.js';
import * as autonomy from '../../js/autonomy.js';
import * as boardModel from '../../js/board-model.js';
import * as ledger from '../../js/ledger-model.js';
import * as delivery from '../../js/delivery-model.js';
import * as multisend from '../../js/multisend-model.js';
import * as errors from '../../js/error-model.js';
import * as failure from '../../js/failure-diagnostics-model.js';

globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };
const { createApi } = await import('../../js/api.js');
const tick = () => new Promise(setImmediate);
const flush = async () => { await tick(); await tick(); };
const deferred = () => { let resolve; const promise = new Promise(r => { resolve = r; }); return { promise, resolve }; };
const button = (root, label) => root.querySelectorAll('button').find(b => b.textContent === label);

async function fixture(t) {
  const p = await overlayPage({ mac: false });
  // The shared inert DOM covers addEventListener; these standard DOM seams are
  // also used by the real contextMenu and trackFields.restore paths below.
  Object.defineProperty(p.Node.prototype, 'onclick', {
    get() { return this._onclick; },
    set(fn) { if (this._onclick) this.removeEventListener('click', this._onclick); this._onclick = fn; if (fn) this.addEventListener('click', fn); },
  });
  p.Node.prototype.dispatchEvent = function (event) { return !p.dispatch(this, event.type).defaultPrevented; };
  p.context.Event = Event;
  const create = p.document.createElement;
  p.document.createElement = tag => {
    const el = create(tag);
    if (tag === 'textarea') { delete el.value; Object.defineProperty(el, 'value', {
      get() { return this._value ?? this.textContent; }, set(value) { this._value = String(value); },
    }); }
    return el;
  };
  Object.assign(p.app, { hostID: 'A', settings: {}, agents: new Map(), profiles: [] });
  const requests = [], opened = [], notices = [], extras = [], state = { pending: null };
  const clients = new Map();
  const apiFor = hostID => {
    if (!clients.has(hostID)) clients.set(hostID, createApi({ hostID, fetch: async (path, init) => {
      requests.push({ hostID, path, method: init.method, body: JSON.parse(init.body) });
      if (state.pending) await state.pending.promise;
      return new Response(JSON.stringify({ id: 'exact-successor', status: 'queued' }), { headers: { 'Content-Type': 'application/json' } });
    } }));
    return clients.get(hostID);
  };
  const synthetic = values => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [key, value] of Object.entries(values)) this.setExport(key, value);
  }, { context: p.context });
  const source = file => readFile(process.env.ARGO_TEAM_SOURCE_DIR && file === 'team.js'
    ? resolve(process.env.ARGO_TEAM_SOURCE_DIR, file) : new URL('../../js/' + file, import.meta.url), 'utf8');
  const drafts = new vm.SourceTextModule(await source('draft.js'), { context: p.context });
  await drafts.link(() => assert.fail('draft has no imports')); await drafts.evaluate();
  const navigation = new vm.SourceTextModule(await source('navigation.js'), { context: p.context });
  await navigation.link(() => assert.fail('navigation has no imports')); await navigation.evaluate();
  const deps = {
    '/vendor/xterm/xterm.mjs': { Terminal: class {} }, './termsrch-addon.js': { SearchAddon: class {} },
    './term-fit.js': { OverlayScrollbarFitAddon: class {} }, './termsrch.js': { closeTerminalSearch() {} },
    './termsrch-model.js': { HIGHLIGHT_LIMIT: 1000 }, './util.js': p.util, './api.js': { apiFor },
    './host-client.js': { activeHostID: () => p.app.hostID },
    './profiles-cache.js': { refreshProfiles: async () => [], editProfile: async () => [] },
    './state.js': { app: p.app, focusRef: () => ({ hostID: p.app.hostID, wsID: p.app.wsId }),
      stillFocused: scope => scope.hostID === p.app.hostID && scope.wsID === p.app.wsId },
    './navigation.js': navigation.namespace, './term-scheme.js': { bindXtermTheme() {} }, './settings.js': { addSettingsSection() {} },
    './agents.js': { memberExtras: extras, memberOrder: [], teamHeaderExtras: [], contextOfRun: () => 'root:/repo', openChange() {} },
    './clipboard.js': { copyText() {} },
    './team-search-model.js': { memberModel: m => m.task.model, teamMembers: () => [], teamExecutionById() {} },
    './changes-model.js': { openAction() {}, reportedScope() {} },
    './terminals.js': { registerPaneType() {}, addPane() { assert.fail('unexpected pane'); }, revealPane() {}, notePaneFocus() {}, paneOf() {}, allPanes: () => [],
      focusTerminal() { assert.fail('unexpected terminal focus'); }, openTerminal() { assert.fail('unexpected terminal'); }, visiblePane() {}, closePane() {} },
    './pane-close.js': { createPaneCloseButton() {} }, './ui.js': { ...p.ui, toast: (...args) => notices.push(args), toastError: (...args) => notices.push(args) },
    './clis.js': { sourceLabel() {}, sessionHomeLabel() {}, levelBlocked() {} }, './add-cli.js': { addCliDialog() {} },
    './caps.js': { hasCap: () => false, CAP: {} }, './images.js': { previewArtifact() { assert.fail('unexpected preview'); } },
    './delivery-model.js': delivery, './multisend-model.js': multisend, './team-model.js': teamModel,
    './task-report-comparison.js': { memberReportComparison: () => null }, './board-model.js': boardModel, './ledger-model.js': ledger,
    './sessions.js': { openSessions() {} }, './delivery.js': { deliver() {} }, './autonomy.js': autonomy,
    './error-detail.js': { showError: (el, e) => { el.textContent = e.message; }, errorView: () => p.util.h('div') },
    './error-model.js': errors, './draft.js': drafts.namespace, './failure-diagnostics-model.js': failure,
    './tasks.js': { progressExtras: [] }, './seen-all.js': { unseenIn: () => [], markSeen() { assert.fail('unexpected ack'); } },
    './polling.js': { createVisiblePoller() {}, bindPageVisibility() {} }, './model-tiers.js': {},
  };
  const team = new vm.SourceTextModule(await source('team.js'), { context: p.context });
  await team.link(name => synthetic(deps[name] || assert.fail('unexpected import ' + name))); await team.evaluate();
  const members = Array.from({ length: 25 }, (_, i) => ({ id: `task:execution-${i}`, name: `成员 ${i}`, task: {
    id: `execution-${i}`, taskID: `family-${i}`, latest: `execution-${i}`, round: 2, rounds: 2,
    state: 'done', outcome: 'reported_done', cli: 'Codex', engine: 'codex', profile: 'Codex',
    model: 'gpt-6.1-sol', autonomy: 'readonly', workdir: '/repo', sessionID: `native-${i}`,
  } }));
  const pane = { run: 'lead', selected: members[7].id, member: { data: members[7] }, render() {}, load() {} };
  const owner = { hostID: 'A', ws: 'w1', run: 'lead', terminal: 'original-terminal' };
  const cards = [];
  const render = index => {
    cards[index]?.remove();
    cards[index] = extras[0](members[index], owner, { detail: true, pane, open: id => opened.push(id) });
    p.document.body.append(cards[index]); return cards[index];
  };
  members.forEach((_, i) => render(i));
  const choose = async (index = 7, label = '继续这项任务…') => {
    pane.selected = members[index].id; pane.member.data = members[index];
    p.dispatch(render(index).querySelector('.tc-more'), 'click');
    const item = p.document.querySelectorAll('[role=menuitem]').find(el => el.dataset.itemLabel === label);
    assert.ok(item, 'expected exact task menu entry');
    p.dispatch(item, 'click'); await flush(); return p.document.querySelector('.check-fix-dialog');
  };
  const fill = (el, value) => { el.focus(); el.value = value; p.dispatch(el, 'input', { isTrusted: true }); };
  const move = kind => {
    if (kind === 'host') { p.app.hostID = 'B'; p.util.bus.emit('host'); p.app.hostID = 'A'; p.util.bus.emit('host'); }
    if (kind === 'workspace') { p.app.wsId = 'w2'; p.util.bus.emit('workspace'); p.app.wsId = 'w1'; p.util.bus.emit('workspace'); }
    if (kind === 'selection') { pane.selected = members[8].id; p.util.bus.emit('layout-saving'); pane.selected = members[7].id; }
  };
  t.after(() => { state.pending?.resolve(); p.ui.closeDialogs(); p.ui.closeMenu(); });
  return { ...p, requests, opened, notices, state, members, pane, cards, render, choose, fill, move, apiFor };
}

test('named follow-up among 25 members sends the exact execution once through the real HTTP client', async t => {
  const f = await fixture(t), before = JSON.stringify(f.members), dialog = await f.choose();
  f.fill(dialog.querySelector('#task-round-name'), '实现与补验收');
  f.fill(dialog.querySelector('textarea'), '保留既有成果，继续新目标');
  f.state.pending = deferred();
  const send = button(dialog, '发送'); f.dispatch(send, 'click'); f.dispatch(send, 'click');
  await flush();
  assert.deepEqual(f.requests, [{ hostID: 'A', path: '/api/tasks/execution-7/send', method: 'POST',
    body: { text: '保留既有成果，继续新目标', roundName: '实现与补验收' } }]);
  f.state.pending.resolve(); await flush();
  assert.deepEqual(f.opened, ['task:exact-successor']);
  assert.equal(f.notices.filter(n => n[0].startsWith('已发给 worker')).length, 1);
  assert.equal(JSON.stringify(f.members), before, 'all existing member identities and names remain unchanged');
});

test('empty name retains the legacy payload and a name alone cannot submit', async t => {
  const f = await fixture(t), dialog = await f.choose(), name = dialog.querySelector('#task-round-name');
  f.fill(name, '只有名称'); f.dispatch(button(dialog, '发送'), 'click'); await flush();
  assert.equal(f.requests.length, 0); assert.match(dialog.textContent, /内容为空/);
  f.fill(name, ''); f.fill(dialog.querySelector('textarea'), '继续原目标');
  f.dispatch(button(dialog, '发送'), 'click'); await flush();
  assert.deepEqual(f.requests[0].body, { text: '继续原目标' });
  await f.apiFor('A').sendTask('legacy/id', '原有调用');
  assert.equal(f.requests[1].path, '/api/tasks/legacy%2Fid/send');
  assert.deepEqual(f.requests[1].body, { text: '原有调用' });
});

test('cancel, IME confirmation and ordinary Enter in the name do not send', async t => {
  const f = await fixture(t), dialog = await f.choose(), name = dialog.querySelector('#task-round-name');
  assert.equal(name.value, ''); assert.equal(name.getAttribute('placeholder'), '留空沿用当前名称');
  assert.equal(dialog.querySelector('label').getAttribute('for'), 'task-round-name');
  f.fill(dialog.querySelector('textarea'), '中文指令'); f.fill(name, '中文轮次');
  f.dispatch(name, 'compositionstart');
  f.dispatch(name, 'keydown', { key: 'Enter', code: 'Enter', isComposing: true, keyCode: 229 });
  f.dispatch(name, 'compositionend');
  f.dispatch(name, 'keydown', { key: 'Enter', code: 'Enter', keyCode: 13 });
  f.dispatch(name, 'keydown', { key: 'Enter', code: 'Enter', keyCode: 13 });
  f.dispatch(dialog.querySelector('textarea'), 'keydown', { key: 'Enter', code: 'Enter', keyCode: 13 });
  await flush(); assert.equal(f.requests.length, 0);
  f.dispatch(button(dialog, '取消'), 'click'); await flush();
  assert.equal(f.ui.dialogOpen(), false); assert.equal(f.requests.length, 0);
  const reopened = await f.choose();
  assert.equal(reopened.querySelector('#task-round-name').value, '');
});

test('explicit drafts restore both fields and historical draft viewing keeps both read-only', async t => {
  const f = await fixture(t), first = await f.choose();
  f.fill(first.querySelector('#task-round-name'), '下一目标'); f.fill(first.querySelector('textarea'), '目标正文');
  f.dispatch(button(first, '暂存并关闭'), 'click'); await flush();
  assert.equal(f.ui.dialogOpen(), false); assert.equal(f.requests.length, 0);
  const other = await f.choose(8);
  assert.equal(other.querySelector('#task-round-name').value, '');
  assert.equal(button(other, '恢复上次没提交的内容'), undefined, 'the draft belongs to execution 7 only');
  f.dispatch(button(other, '取消'), 'click'); await flush();
  const second = await f.choose();
  f.dispatch(button(second, '恢复上次没提交的内容'), 'click'); await flush();
  assert.equal(second.querySelector('#task-round-name').value, '下一目标');
  assert.equal(second.querySelector('textarea').value, '目标正文');
  assert.equal(f.requests.length, 0);
  f.dispatch(button(second, '暂存并关闭'), 'click'); await flush();
  f.members[7].task.latest = 'newer-execution'; f.members[7].history = true;
  const historical = await f.choose(7, '查看暂存要求…');
  assert.equal(historical.querySelector('#task-round-name').value, '下一目标');
  assert.notEqual(historical.querySelector('#task-round-name').getAttribute('readonly'), null);
  assert.equal(historical.querySelector('textarea').value, '目标正文');
  assert.notEqual(historical.querySelector('textarea').getAttribute('readonly'), null);
  assert.equal(button(historical, '发送'), undefined); assert.equal(f.requests.length, 0);
});

for (const kind of ['host', 'workspace', 'selection']) for (const stage of ['before send', 'pending receipt']) {
  test(`${kind} round trip retires the original named follow-up ${stage}`, async t => {
    const f = await fixture(t), dialog = await f.choose();
    f.fill(dialog.querySelector('#task-round-name'), '原目标'); f.fill(dialog.querySelector('textarea'), '原正文');
    const send = button(dialog, '发送');
    if (stage === 'pending receipt') { f.state.pending = deferred(); f.dispatch(send, 'click'); await flush(); }
    f.move(kind); await flush();
    if (stage === 'before send') f.dispatch(send, 'click');
    else f.state.pending.resolve();
    await flush();
    assert.equal(f.requests.length, stage === 'before send' ? 0 : 1);
    if (f.requests.length) assert.deepEqual(f.requests[0], { hostID: 'A', path: '/api/tasks/execution-7/send', method: 'POST', body: { text: '原正文', roundName: '原目标' } });
    assert.deepEqual(f.opened, []); assert.equal(f.ui.dialogOpen(), false);
    assert.equal(f.notices.some(n => n[0].startsWith('已发给 worker')), false);
  });
}

test('running and historical executions cannot use normal follow-up; failure recovery keeps its original editor', async t => {
  const f = await fixture(t);
  f.members[7].task.state = 'running';
  f.dispatch(f.render(7).querySelector('.tc-more'), 'click');
  assert.equal(f.document.querySelectorAll('[role=menuitem]').some(el => el.dataset.itemLabel === '继续这项任务…'), false);
  f.ui.closeMenu(); f.members[7].task.state = 'done'; f.members[7].task.latest = 'newer-execution';
  f.dispatch(f.render(7).querySelector('.tc-more'), 'click');
  const old = f.document.querySelectorAll('[role=menuitem]').find(el => el.dataset.itemLabel === '继续这项任务…');
  assert.equal(old.getAttribute('aria-disabled'), 'true'); f.dispatch(old, 'click');
  assert.equal(f.ui.dialogOpen(), false); assert.equal(f.requests.length, 0);
  f.ui.closeMenu(); Object.assign(f.members[7].task, { state: 'failed', outcome: 'failed', latest: 'execution-7' });
  f.dispatch(button(f.render(7), '在原会话续跑'), 'click'); await flush();
  const recovery = f.document.querySelector('.check-fix-dialog');
  assert.ok(recovery); assert.equal(recovery.querySelector('#task-round-name'), null);
});
