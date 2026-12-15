// The real team, model, DOM builder and error view, with fake host APIs only.
import test, { after } from 'node:test';
import assert from 'node:assert/strict';
import { readFile, writeFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { createContext, SourceTextModule, SyntheticModule } from 'node:vm';
import * as autonomy from '../../js/autonomy.js';
import * as statusWords from '../../js/status-words.js';
import * as errorModel from '../../js/error-model.js';
import * as redact from '../../js/redact.js';
import * as boardModel from '../../js/board-model.js';
import * as ledgerModel from '../../js/ledger-model.js';
import * as deliveryModel from '../../js/delivery-model.js';
import * as multisendModel from '../../js/multisend-model.js';
import * as timeText from '../../js/time-text.js';
import * as brandIcons from '../../js/cli-brand-icons.js';
import * as teamBoardModel from '../../js/team-board-model.js';
import * as teamTimelineModel from '../../js/team-timeline-model.js';
import * as drafts from '../../js/draft.js';
import * as failureDiagnostics from '../../js/failure-diagnostics-model.js';
import { workspaceKey } from '../../js/host-client.js';

const evidence = [];
after(async () => {
  if (process.env.ARGO_RECOVERY_EVIDENCE) await writeFile(process.env.ARGO_RECOVERY_EVIDENCE, JSON.stringify(evidence, null, 2) + '\n');
});
const tick = () => new Promise(setImmediate);
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };
const walk = (node) => [node, ...(node.children || []).flatMap(walk)];
const findButton = (node, label) => walk(node).find((n) => n.tagName === 'button' && n.textContent.endsWith(label));
const dom = (node) => node.tagName ? { tag: node.tagName, class: node.className, attrs: node.attrs, children: node.children.map(dom) } : node.textContent;
const gateway = (cli = 'Codex') => ({
  id: 'failed-round', taskID: 'family', latest: 'failed-round', round: 2, rounds: 2,
  state: 'failed', outcome: 'failed', cli, autonomy: 'full', workdir: '/repo', gateway: true,
  error: 'API Error: 503 no eligible upstream account is currently available; exit status 1',
  errorSummary: '任务异常结束（退出码 1）', errorCode: 'task_exit', report: null,
});
const checkFailed = () => ({ ...gateway(), state: 'done', gateway: false, outcome: 'reported_done',
  error: '', errorSummary: '', check: { state: 'failed', command: 'go test', exitCode: 1, tail: ['FAIL TestX'] } });

async function fixture() {
  class Node {}
  class Text extends Node { constructor(text) { super(); this.textContent = String(text); } }
  class Element extends Node {
    constructor(tag) {
      super(); this.tagName = tag; this.children = []; this.attrs = {}; this.events = {}; this.dataset = {}; this.style = {};
      this.className = ''; this.isConnected = true;
      this.classList = { add: (...names) => { this.className = [...new Set([...this.className.split(' ').filter(Boolean), ...names])].join(' '); } };
    }
    append(...kids) { this.children.push(...kids.map((n) => n instanceof Node ? n : new Text(n))); }
    replaceChildren(...kids) { this.children = []; this.append(...kids); }
    setAttribute(key, value) { this.attrs[key] = String(value); }
    addEventListener(key, fn) { this.events[key] = fn; }
    set textContent(text) { this.children = [new Text(text)]; }
    get textContent() { return this.children.map((n) => n.textContent).join(''); }
    get value() { return this._value ?? this.attrs.value ?? (this.tagName === 'textarea' ? this.textContent : ''); }
    set value(value) { this._value = value; }
    set innerHTML(_) { assert.fail('task text entered an HTML sink'); }
    focus() {}
  }
  const context = createContext({ Node, console, navigator: { platform: 'Linux' },
    document: { createElement: (tag) => new Element(tag), createTextNode: (s) => new Text(s) },
    setTimeout, clearTimeout, setInterval, clearInterval });
  const synthetic = (exports) => new SyntheticModule(Object.keys(exports), function () {
    for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
  }, { context });
  const source = async (name) => readFile(process.env.ARGO_TEAM_SOURCE_DIR && ['team.js', 'team-model.js'].includes(name)
    ? resolve(process.env.ARGO_TEAM_SOURCE_DIR, name) : new URL('../../js/' + name, import.meta.url), 'utf8');
  const util = new SourceTextModule(await source('util.js'), { context });
  await util.link((path) => synthetic(path === './time-text.js' ? timeText : path === './cli-brand-icons.js' ? brandIcons
    : path === './perf.js' ? { count() {} } : path === './page-state.js' ? { hydratePageState() {}, mirrorWrite() {} } : { cliIcon() {}, fuzzy() {} }));
  await util.evaluate();
  const { h, put, bus, basename } = util.namespace;
  const model = new SourceTextModule(await source('team-model.js'), { context });
  await model.link((path) => synthetic(path === './autonomy.js' ? autonomy : path === './redact.js' ? redact : statusWords));
  await model.evaluate();
  const errors = new SourceTextModule(await source('error-detail.js'), { context });
  await errors.link((path) => path === './util.js' ? util : synthetic(errorModel));
  await errors.evaluate();

  const extras = [], dialogs = [], requests = [], toasts = [];
  const state = { hostID: 'A', sendError: null, sendWait: null, fixWait: null };
  const app = { wsId: 'ws1', settings: {}, agents: new Map(), agentsByWs: new Map(), profiles: [] };
  const apiFor = (hostID) => ({
    sendTask: async (id, text) => {
      requests.push({ method: 'sendTask', hostID, id, text });
      if (state.sendWait) await state.sendWait.promise;
      if (state.sendError) throw state.sendError;
      return { id: 'successor' };
    },
    taskCheckFix: async (id) => {
      requests.push({ method: 'taskCheckFix', hostID, id });
      if (state.fixWait) await state.fixWait.promise;
      return { text: '按复核结果修复 TestX：go test，退出码 1' };
    },
  });
  const deps = {
    '/vendor/xterm/xterm.mjs': { Terminal: class {} }, './termsrch-addon.js': { SearchAddon: class {} },
    './term-fit.js': { OverlayScrollbarFitAddon: class {} }, './termsrch.js': { closeTerminalSearch() {} },
    './termsrch-model.js': { HIGHLIGHT_LIMIT: 1000 }, './navigation.js': { navigationIntent: () => () => true },
    './util.js': { h, put, bus, basename, icon: () => h('span'), cliLogo: () => h('span') },
    './api.js': { apiFor }, './host-client.js': { activeHostID: () => state.hostID, workspaceKey },
    './profiles-cache.js': { refreshProfiles: async () => [], editProfile: async () => [] },
    './state.js': { app, focusRef: () => ({ hostID: state.hostID, wsID: app.wsId }), stillFocused: (scope) => scope.hostID === state.hostID && scope.wsID === app.wsId },
    './term-scheme.js': { bindXtermTheme() {}, transcriptTheme() {} }, './settings.js': { addSettingsSection() {} },
    './agents.js': { memberExtras: extras, memberOrder: [], teamHeaderExtras: [], contextOfRun: () => 'root:/repo', openChange() {} },
    './changes-model.js': { openAction() {}, reportedScope() {} },
    './terminals.js': { registerPaneType() {}, addPane() {}, revealPane() {}, notePaneFocus() {}, paneOf() {}, allPanes: () => [], focusTerminal() {}, openTerminal() {}, visiblePane() {}, closePane() {} },
    './pane-close.js': { createPaneCloseButton() {} },
    './ui.js': { toast: (text, tone) => toasts.push({ text, tone }), toastError: (prefix, error) => toasts.push({ text: prefix + errorModel.errorLine(error), tone: 'err' }),
      modal: (options) => {
        const result = deferred();
        const d = { options, closed: false, close: (value) => {
          if (d.closed) return;
          d.closed = true; options.onDispose?.(value); result.resolve(value);
        } };
        dialogs.push(d); options.init?.({ close: d.close, box: new Element('div') });
        return result.promise;
      }, confirmDialog() {}, contextMenu() {} },
    './clis.js': { sourceLabel() {}, sessionHomeLabel() {}, levelBlocked() {} }, './add-cli.js': { addCliDialog() {} },
    './caps.js': { hasCap: () => false, CAP: {} }, './images.js': { previewArtifact() {} },
    './delivery-model.js': deliveryModel, './multisend-model.js': multisendModel, './board-model.js': boardModel, './ledger-model.js': ledgerModel,
    './sessions.js': { openSessions() {} }, './delivery.js': { deliver() {} }, './autonomy.js': autonomy,
    './error-model.js': errorModel, './tasks.js': { progressExtras: [] }, './seen-all.js': { unseenIn: () => [], markSeen() {} },
    './team-board-model.js': teamBoardModel, './team-timeline-model.js': teamTimelineModel, './draft.js': drafts, './failure-diagnostics-model.js': failureDiagnostics,
    './polling.js': { createVisiblePoller() {}, bindPageVisibility() {} }, './model-tiers.js': {},
    './clipboard.js': { copyText: async () => true },
  };
  const memberSnapshots = new SourceTextModule(await source('agent-members-model.js'), { context });
  await memberSnapshots.link((path) => path === './team-model.js' ? model : assert.fail('unexpected dependency ' + path));
  await memberSnapshots.evaluate();
  const counts = new SourceTextModule(await source('lead-badge-model.js'), { context });
  await counts.link((path) => path === './agent-members-model.js' ? memberSnapshots : assert.fail('unexpected dependency ' + path));
  await counts.evaluate();
  const workspace = new SourceTextModule(await source('team-workspace.js'), { context });
  await workspace.link((path) => path === './util.js' ? util : path === './team-model.js' ? model : path === './lead-badge-model.js' ? counts
    : synthetic(deps[path] || assert.fail('unexpected dependency ' + path)));
  await workspace.evaluate();
  const comparison = new SourceTextModule(await source('task-report-comparison.js'), { context });
  await comparison.link((path) => path === './util.js' ? util : path === './team-model.js' ? model
    : synthetic(deps[path] || assert.fail('unexpected dependency ' + path)));
  await comparison.evaluate();
  const team = new SourceTextModule(await source('team.js'), { context });
  await team.link((path) => path === './team-model.js' ? model : path === './team-workspace.js' ? workspace : path === './error-detail.js' ? errors
    : path === './task-report-comparison.js' ? comparison : synthetic(deps[path] || assert.fail('unexpected dependency ' + path)));
  await team.evaluate();
  const owner = { hostID: 'A', ws: 'ws1', run: 'lead', terminal: 'term' };
  const render = (task = gateway(), options = {}) => extras[0]({ task, history: !!options.history }, options.owner || owner,
    { detail: options.detail !== false, open() {} });
  const click = (button) => { assert.ok(button, 'expected recovery action on latest failed gateway member'); return button.events.click({ stopPropagation() {} }); };
  const open = async (task = gateway(), label = '在原会话续跑') => { click(findButton(render(task), label)); await tick(); return dialogs.at(-1); };
  const submit = async (d) => {
    const result = await d.options.buttons.find((b) => b.label === '发送').onClick();
    if (result !== false) d.close(result);
    await tick(); return result;
  };
  const switchTo = (hostID, wsId) => {
    const hostChanged = hostID !== state.hostID, wsChanged = wsId !== app.wsId;
    state.hostID = hostID; app.wsId = wsId;
    if (hostChanged) bus.emit('host');
    if (wsChanged) bus.emit('workspace');
  };
  return { render, open, click, submit, dialogs, requests, toasts, state, app, switchTo };
}

for (const cli of ['Codex', 'Kimi']) {
  test(`${cli}: gateway category leads list/detail, raw 503 remains accessible`, async () => {
    const f = await fixture(), task = gateway(cli);
    const list = f.render(task, { detail: false }), detail = f.render(task);
    evidence.push({ case: cli + ' DOM', list: dom(list), detail: dom(detail), requests: f.requests });
    assert.match(list.attrs.title, /^上游\/网关错误：任务异常结束/);
    const summary = walk(detail).find((n) => n.className?.split(' ').includes('err-summary'));
    assert.match(summary?.textContent || '', /^上游\/网关错误：/);
    assert.ok(walk(detail).some((n) => n.tagName === 'pre' && n.textContent === task.error));
    assert.doesNotMatch(list.textContent, /额度|配额/);
    assert.equal(findButton(list, '在原会话续跑'), undefined);
    assert.equal(f.requests.length, 0);
  });
  test(`${cli}: recovery previews editable instructions and sends only explicit edited text`, async () => {
    const f = await fixture(), d = await f.open(gateway(cli));
    assert.ok(d, 'click opens recovery editor');
    const area = walk(d.options.body).find((n) => n.tagName === 'textarea');
    assert.match(area.value, /先检查.*已经执行.*工作树/);
    assert.match(area.value, /不要重复/);
    assert.equal(f.requests.length, 0, 'opening the dialog is read-only');
    const preview = area.value;
    area.value = '已检查 diff；只完成剩余修复 <script>原样文本</script>';
    await f.submit(d);
    assert.deepEqual(f.requests, [{ method: 'sendTask', hostID: 'A', id: 'failed-round', text: area.value }]);
    evidence.push({ case: cli + ' explicit fake send', preview, requests: f.requests, toasts: f.toasts });
    assert.ok(d.closed);
  });
}

test('permission and unrelated errors retain their real category and text', async () => {
  const f = await fixture();
  for (const [index, message] of ['没有执行权限：/u/bin/claude', '磁盘写入失败', 'API Error: 503 unclassified'].entries()) {
    const id = 'non-gateway-' + index;
    const task = { ...gateway('Kimi'), id, latest: id, gateway: false, error: message, errorSummary: message };
    const list = f.render(task, { detail: false }), detail = f.render(task);
    assert.equal(list.attrs.title, message);
    assert.ok(detail.textContent.includes(message));
    const before = f.requests.length;
    assert.equal(findButton(list, '在原会话续跑'), undefined);
    f.click(findButton(detail, '在原会话续跑')); await tick();
    assert.equal(f.requests.length, before, 'non-gateway recovery is manual; opening never sends');
    const d = f.dialogs.at(-1), area = walk(d.options.body).find((n) => n.tagName === 'textarea');
    assert.ok(area); assert.equal(area.attrs.readonly, undefined);
    area.value = '已检查原错误；仅继续执行 ' + id;
    await f.submit(d);
    assert.deepEqual(f.requests.at(-1), { method: 'sendTask', hostID: 'A', id, text: area.value });
    assert.equal(f.requests.length, before + 1, 'only the explicit submit sends this exact execution');
    evidence.push({ case: 'non-gateway', message, list: dom(list), detail: dom(detail) });
  }
});

test('only latest ended nonautomatic member detail offers manual recovery', async () => {
  const f = await fixture();
  assert.ok(findButton(f.render(), '在原会话续跑'));
  const crashed = { ...gateway(), id: 'crashed-round', latest: 'crashed-round', state: 'crashed' };
  const d = await f.open(crashed), area = walk(d.options.body).find((n) => n.tagName === 'textarea');
  assert.equal(f.requests.length, 0, 'opening a crashed execution never resumes automatically');
  assert.ok(area); assert.equal(area.attrs.readonly, undefined);
  area.value = '确认原崩溃现场后继续'; await f.submit(d);
  assert.deepEqual(f.requests, [{ method: 'sendTask', hostID: 'A', id: crashed.id, text: area.value }]);
  for (const [task, options] of [
    [{ ...gateway(), latest: 'newer' }, {}], [gateway(), { history: true }], [gateway(), { detail: false }],
    [{ ...gateway(), autoPending: true }, {}], [{ ...gateway(), autoNext: 'automatic-successor' }, {}],
    [{ ...gateway(), latest: '' }, {}], [{ ...gateway(), state: 'running' }, {}],
    [{ ...gateway(), state: 'queued' }, {}], [{ ...gateway(), state: 'starting' }, {}],
    [{ ...gateway(), next: ['successor'] }, {}], [{ ...gateway(), retries: ['retry'] }, {}],
    [{ ...gateway(), question: { id: 'q1', question: { text: '待用户答复' } } }, {}],
  ]) assert.equal(findButton(f.render(task, options), '在原会话续跑'), undefined, JSON.stringify({ task, options }));
  assert.equal(f.requests.length, 1, 'ineligible records never send');
});

test('cancel and empty input never send; concurrent submits send once', async () => {
  const f = await fixture(), cancelled = await f.open();
  cancelled.close(null); await tick();
  assert.equal(await f.submit(cancelled), false, 'a cancelled editor cannot submit later');
  const d = await f.open(), area = walk(d.options.body).find((n) => n.tagName === 'textarea');
  area.value = '  ';
  assert.equal(await f.submit(d), false);
  assert.equal(f.requests.length, 0);
  assert.match(d.options.body.textContent, /内容为空/);
  area.value = '先检查当前操作，然后继续'; f.state.sendWait = deferred();
  const first = f.submit(d);
  assert.equal(await f.submit(d), false);
  assert.equal(f.requests.length, 1);
  f.state.sendWait.resolve(); await first;
});

test('no session, deleted profile and same-family successor return readable 409 without retry', async () => {
  const f = await fixture();
  for (const [message, detail] of [
    ['无法续接原会话', 'task failed-round has no native session to resume (it never started one); use --again'],
    ['无法续接原会话', 'task has no recorded profile; this historical record cannot be resumed'],
    ['任务记录的 CLI 配置「Kimi」已不可用', 'recorded profile "Kimi" is unavailable'],
    ['无法续接原会话', 'task failed-round already has successor newer; continue from that execution'],
  ]) {
    const d = await f.open();
    f.state.sendError = { status: 409, message, detail };
    const before = f.requests.length;
    assert.equal(await f.submit(d), false);
    assert.equal(d.closed, false);
    const alert = walk(d.options.body).find((n) => n.attrs?.role === 'alert');
    assert.ok(alert.textContent.includes(message));
    assert.ok(alert.textContent.includes(detail));
    assert.equal(f.requests.length, before + 1, 'one explicit attempt, no automatic retry or handoff');
    evidence.push({ case: '409', detail, dialog: dom(d.options.body), request: f.requests.at(-1) });
    d.close(null); await tick();
  }
});

test('original check-fix retains server text and reuses the exact successful receipt', async () => {
  const f = await fixture(), d = await f.open(checkFailed(), '让它按复核结果接着修');
  const area = walk(d.options.body).find((n) => n.tagName === 'textarea');
  assert.equal(d.options.title, '让它按复核结果接着修');
  assert.equal(area.attrs.id, 'check-fix-text');
  assert.match(area.value, /go test，退出码 1/);
  area.value += '\n先看 TestX'; await f.submit(d);
  assert.deepEqual(f.requests.map((r) => [r.method, r.hostID]), [['taskCheckFix', 'A'], ['sendTask', 'A']]);
  assert.equal(f.requests[1].text, area.value);
  const dialogCount = f.dialogs.length, requestCount = f.requests.length;
  await f.open(checkFailed(), '让它按复核结果接着修');
  assert.equal(f.dialogs.length, dialogCount, 'the same host/workspace/execution reuses its receipt');
  assert.equal(f.requests.length, requestCount, 'a successful receipt never sends or reloads text again');
  assert.ok(f.toasts.some((t) => t.text.includes('已续接：successor')));
  assert.equal(await f.submit(d), false, 'the old editor cannot post after successful completion');
  assert.equal(findButton(f.render({ ...checkFailed(), latest: 'newer' }), '让它按复核结果接着修'), undefined);
  evidence.push({ case: 'original check-fix', requests: f.requests });
});

test('successful receipts are isolated by execution, host and workspace', async () => {
  for (const [hostID, wsId] of [['B', 'ws1'], ['A', 'ws2']]) {
    const f = await fixture(), task = checkFailed();
    await f.submit(await f.open(task, '让它按复核结果接着修'));
    f.switchTo(hostID, wsId);
    const owner = { hostID, ws: wsId, run: 'lead', terminal: 'term' };
    f.click(findButton(f.render(task, { owner }), '让它按复核结果接着修')); await tick();
    assert.equal(f.dialogs.length, 2, 'another scope has no receipt for this execution');
    await f.submit(f.dialogs.at(-1));
    assert.deepEqual(f.requests.filter((r) => r.method === 'sendTask').map((r) => [r.hostID, r.id]),
      [['A', task.id], [hostID, task.id]]);
  }
  const f = await fixture();
  await f.submit(await f.open(checkFailed(), '让它按复核结果接着修'));
  const next = { ...checkFailed(), id: 'next-round', latest: 'next-round' };
  await f.submit(await f.open(next, '让它按复核结果接着修'));
  assert.deepEqual(f.requests.filter((r) => r.method === 'sendTask').map((r) => r.id), ['failed-round', 'next-round']);
});

test('a first check-fix submit that meets a successor 409 stays readable without retry', async () => {
  const f = await fixture(), refused = await f.open(checkFailed(), '让它按复核结果接着修');
  const area = walk(refused.options.body).find((n) => n.tagName === 'textarea');
  assert.match(area.value, /go test，退出码 1/);
  area.value += '\n先检查已有后继';
  f.state.sendError = { status: 409, message: '已有后继', detail: 'already has successor newer' };
  assert.equal(await f.submit(refused), false);
  assert.equal(refused.closed, false);
  assert.match(refused.options.body.textContent, /already has successor/);
  assert.deepEqual(f.requests, [{ method: 'taskCheckFix', hostID: 'A', id: 'failed-round' },
    { method: 'sendTask', hostID: 'A', id: 'failed-round', text: area.value }]);
  await tick(); await tick();
  assert.equal(f.requests.length, 2, 'a 409 never retries automatically');
  refused.close(null); await tick();
});

for (const next of [['B', 'ws1'], ['A', 'ws2']]) {
  test(`scope switch ${next.join('/')}: stale buttons and open dialogs cannot send, even after returning`, async () => {
    const f = await fixture(), stale = findButton(f.render(), '在原会话续跑');
    assert.ok(stale);
    f.switchTo(...next); f.click(stale); await tick();
    assert.equal(f.dialogs.length, 0, 'stale card does not open another scope');
    f.switchTo('A', 'ws1');
    const d = await f.open(); f.switchTo(...next); await tick();
    assert.ok(d.closed, 'scope change cancels pending dialog');
    f.switchTo('A', 'ws1');
    await f.submit(d);
    assert.equal(f.requests.length, 0, 'returning to origin does not resurrect cancelled intent');
  });
  test(`scope switch ${next.join('/')}: delayed check text cannot open or send at the new scope`, async () => {
    const f = await fixture(); f.state.fixWait = deferred();
    f.click(findButton(f.render(checkFailed()), '让它按复核结果接着修'));
    f.switchTo(...next); f.switchTo('A', 'ws1'); f.state.fixWait.resolve(); await tick();
    assert.deepEqual(f.requests.map((r) => [r.method, r.hostID]), [['taskCheckFix', 'A']]);
    assert.equal(f.dialogs.length, 0, 'expired async preparation stays cancelled');
  });
}

test('in-flight send stays on its original host and drops stale success UI after a switch', async () => {
  const f = await fixture(), d = await f.open(); f.state.sendWait = deferred();
  const sent = f.submit(d); f.switchTo('B', 'ws1'); f.state.sendWait.resolve(); await sent;
  assert.deepEqual(f.requests.map((r) => [r.method, r.hostID]), [['sendTask', 'A']]);
  assert.equal(f.toasts.filter((t) => t.text.includes('successor')).length, 0);
  evidence.push({ case: 'in-flight original scope', requests: f.requests, toasts: f.toasts });
});
