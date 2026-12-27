// Real launch/resume/restart handlers and production modal over the existing
// overlay fixture. HTTP and unrelated panes are isolated test seams.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { overlayPage } from './support/overlay-page.mjs';
import { HostScopedMap } from '../../js/host-client.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { canSwitchGroup } from '../../js/profile-switch-model.js';
import { beginNavigation } from '../../js/navigation.js';
import { restartBlock, busyNow, batchText } from '../../js/restart-model.js';
import { interruptBlock } from '../../js/interrupt-model.js';
import { taskLaunches, taskAgentPrompt, claimPending, startedPaths } from '../../js/taskflow-model.js';
import { failureContext } from '../../js/failure-diagnostics-model.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const code = source => source.replace(/^import [^;]+;\n/gm, '').replace(/^export /gm, '');
const section = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, start);
  return code(source.slice(a, b));
};
const flush = () => new Promise(setImmediate);
const json = value => JSON.parse(JSON.stringify(value));
const noop = () => {};
const click = (p, label) => {
  const button = p.document.querySelectorAll('button').find(b => b.dataset.itemLabel === label || b.textContent === label);
  assert.ok(button, label);
  // The existing fixture dispatches addEventListener; menu rows use the
  // native onclick property, so invoke that unchanged production handler.
  // The fixture dispatches the same trusted pointer chain as the page capture.
  p.dispatch(button, 'pointerdown', { isTrusted: true, button: 0 });
  if (button.onclick) button.onclick(); else button.click();
};
const inputs = p => p.document.querySelectorAll('.dialog input');
const key = (p, name, extra = {}) => p.dispatch(p.document.activeElement, 'keydown', { key: name, code: name, keyCode: name === 'Enter' ? 13 : 0, isTrusted: true, ...extra });

async function fixture() {
  const p = await overlayPage();
  p.app.ws.roots = [{ path: '/repo', name: 'repo' }];
  p.app.settings = {}; p.app.git = new Map();
  const calls = [], adopted = [], errors = [];
  const focusRef = () => ({ hostID: p.app.hostID, wsID: p.app.wsId });
  const stillFocused = f => f.hostID === p.app.hostID && f.wsID === p.app.wsId;
  const backend = {
    profiles: async () => [{ name: 'codex', engine: 'codex' }, { name: 'Codex fixture', engine: 'codex' }],
    createAgent: async body => ({ id: 'new', ws: body.ws }),
    resumeCheck: async () => ({ leader: true, codexContext: { windowTokens: 1200, autoCompactTokens: 900 } }),
    resumeSession: async (_id, body) => ({ id: 'resumed', ws: body.ws }),
    forkSession: async (_id, body) => ({ id: 'forked', ws: body.ws }),
    agent: async () => ({ codexContext: { windowTokens: 1200 } }),
    restartAgent: async () => ({ terminal: { id: 'restarted' } }),
    launchHints: async () => ({}),
  };
  const apiFor = host => Object.fromEntries(Object.keys(backend).map(name => [name, async (...args) => {
    calls.push({ host, name, args: json(args) }); return backend[name](...args);
  }]));
  Object.assign(p.context, {
    h: p.util.h, modal: p.ui.modal, createImeGuard, bindImeGuard, app: p.app, focusRef, stillFocused, apiFor, failureContext, beginNavigation,
    cachedProfiles: () => null, refreshProfiles: host => apiFor(host).profiles(),
    bus: { emit: noop, on: noop }, toast: (...args) => errors.push(args), toastError: (...args) => errors.push(args),
    cur: () => 'root:/repo', defaultRoot: () => '/repo', useCLI: noop, size: () => ({ cols: 80, rows: 24 }),
    addTab: info => { adopted.push(info); return info; }, addTabColumn: info => info, addPaneColumn: noop,
    store: { get: (_key, fallback) => fallback, set: () => true }, SEEN: 'seen', showPermNote: () => false,
    adoptTerminal: info => { adopted.push(info); return { key: info.id }; }, revealPane: noop,
    placePaneTabBefore: noop, openTerminal: async () => true,
    allPanes: () => [], swapTerminal: (...args) => adopted.push(args), defaultSize: () => ({ cols: 80, rows: 24 }),
    restartBlock, busyNow, batchText, interruptBlock, interruptAgent: async () => ({ stopped: true }),
    register: noop, titleOf: a => a.title || a.run,
    ApiError: class extends Error {},
  });
  const terminal = read('terminals.js');
  vm.runInContext('let userMoved = false;\n' + section(read('main.js'), "for (const ev of ['pointerdown', 'keydown'])", '// Capabilities and home directory'), p.context);
  vm.runInContext(section(terminal, 'let launchBudget =', '\n// v1.3: the new pane'), p.context);
  vm.runInContext(code(read('sessions.js')), p.context);
  vm.runInContext(code(read('restart.js')), p.context);
  return Object.assign(p, { calls, adopted, errors, backend, dialog: options => p.context.codexContextDialog(options) });
}

test('LD form keeps inheritance, validates exact positive integers and sends explicit clear', async () => {
  const p = await fixture();
  let pending = p.dialog();
  assert.equal(inputs(p).length, 2);
  assert.equal(inputs(p)[0].value, '');
  assert.match(p.document.querySelector('.dialog').textContent, /仅当前 Codex LD.*恢复后保留.*新进程/);
  click(p, '保存'); assert.deepEqual(json(await pending), {});

  for (const raw of ['0', '-1', '1.5', '1e3', '12abc', '１２３', '9007199254740992']) {
    pending = p.dialog(); inputs(p)[0].value = raw; click(p, '保存');
    assert.equal(p.ui.dialogOpen(), true, raw);
    assert.match(p.document.querySelector('[role=alert]').textContent, /整数/);
    click(p, '取消'); assert.equal(await pending, undefined);
  }
  pending = p.dialog(); inputs(p)[0].value = '1200'; inputs(p)[1].value = '900';
  click(p, '保存'); assert.deepEqual(json(await pending), { codexContext: { windowTokens: 1200, autoCompactTokens: 900 } });
  pending = p.dialog({ initial: { windowTokens: 1200 } });
  click(p, '保存'); assert.deepEqual(json(await pending), {});
  pending = p.dialog({ initial: { windowTokens: 1200 } }); inputs(p)[0].value = '';
  click(p, '保存'); assert.deepEqual(json(await pending), { codexContext: null });
  pending = p.dialog(); click(p, '清空并恢复默认');
  assert.deepEqual(json(await pending), { codexContext: null });
});

test('production modal keeps IME candidate Enter/Escape and allows the following deliberate submit', async () => {
  const p = await fixture(), pending = p.dialog();
  const input = inputs(p)[0]; input.value = '1200';
  p.dispatch(input, 'compositionstart');
  key(p, 'Enter', { isComposing: true }); key(p, 'Escape', { isComposing: true });
  assert.equal(p.ui.dialogOpen(), true);
  p.dispatch(input, 'compositionend');
  assert.equal(key(p, 'Enter').defaultPrevented, true);
  assert.equal(p.ui.dialogOpen(), true, 'WebKit redispatch does not submit');
  key(p, 'Enter');
  assert.deepEqual(json(await pending), { codexContext: { windowTokens: 1200 } });
  const next = p.dialog(); p.dispatch(inputs(p)[0], 'compositionstart');
  inputs(p)[1].focus(); click(p, '保存');
  assert.deepEqual(json(await next), {}, 'leaving a composition does not stick the form');
});

test('actual create request carries values only when selected; default omits and clear sends null', async () => {
  const p = await fixture();
  for (const options of [{ leader: true }, { leader: true, codexContext: { windowTokens: 1200 } }, { leader: true, codexContext: null }, {}]) {
    await p.context.newAgent('codex', '/repo', options);
    const call = p.calls.at(-1); assert.equal(call.name, 'createAgent');
    assert.equal(Object.hasOwn(call.args[0], 'codexContext'), Object.hasOwn(options, 'codexContext'));
    if (Object.hasOwn(options, 'codexContext')) assert.deepEqual(call.args[0].codexContext, options.codexContext);
  }
});

test('trusted history modal pointer, input, keyboard, clear and cancel preserve the correct launch outcome', async () => {
  for (const action of ['pointer', 'keyboard', 'clear', 'cancel', 'escape', 'backdrop']) {
    const p = await fixture(), session = { id: 'session-' + action, engine: 'codex', context: 'root:/repo' };
    const pending = p.context.launchNativeSession(session, 'resume');
    await flush(); assert.equal(p.ui.dialogOpen(), true, action);
    if (action === 'keyboard') {
      inputs(p)[0].value = '2000'; inputs(p)[0].focus(); key(p, 'Enter');
    } else if (action === 'escape') key(p, 'Escape');
    else if (action === 'backdrop') {
      const back = p.document.querySelector('.backdrop');
      p.dispatch(back, 'pointerdown', { isTrusted: true }); p.dispatch(back, 'mousedown', { isTrusted: true });
    } else click(p, action === 'pointer' ? '恢复' : action === 'clear' ? '清空并恢复默认' : '取消');
    const cancelled = ['cancel', 'escape', 'backdrop'].includes(action);
    assert.equal(await pending, cancelled ? 'stale' : 'done', action);
    const resumes = p.calls.filter(c => c.name === 'resumeSession');
    assert.equal(resumes.length, cancelled ? 0 : 1, action);
    if (action === 'keyboard') assert.deepEqual(resumes[0].args[1].codexContext, { windowTokens: 2000, autoCompactTokens: 900 });
    if (action === 'clear') assert.equal(resumes[0].args[1].codexContext, null);
  }
});

test('external navigation during the history modal keeps a later trusted confirmation stale', async () => {
  const p = await fixture(), pending = p.context.launchNativeSession({ id: 'session', engine: 'codex', context: 'root:/repo' }, 'resume');
  await flush(); assert.equal(p.ui.dialogOpen(), true);
  p.dispatch(p.terminal, 'pointerdown', { isTrusted: true, button: 0 });
  p.app.hostID = 'other'; p.app.hostID = 'self';
  click(p, '清空并恢复默认');
  assert.equal(await pending, 'stale');
  assert.equal(p.calls.some(c => c.name === 'resumeSession'), false);
});

test('unowned modal and palette inputs still cancel an older navigation', async () => {
  const p = await fixture(), input = p.util.h('input');
  const modal = p.ui.modal({ title: 'unrelated', body: input, buttons: [{ label: 'close', value: null }] });
  const modalIntent = p.context.beginNavigation();
  key(p, 'a', input); assert.equal(modalIntent(), false);
  p.ui.closeDialogs(); assert.equal(await modal, null);
  p.palette.openPalette('commands');
  const paletteInput = p.document.querySelector('.palette input'), paletteIntent = p.context.beginNavigation();
  assert.ok(paletteInput); key(p, 'a', paletteInput); assert.equal(paletteIntent(), false);
  p.palette.closePalette();
});

for (const abandon of [false, true]) test(`nested dirty confirmation ${abandon ? 'abandons' : 'continues'} the owning launch`, async () => {
  const p = await fixture(), pending = p.context.launchNativeSession({ id: 'session', engine: 'codex', context: 'root:/repo' }, 'resume');
  await flush(); const input = inputs(p)[0];
  input.value = '2400'; p.dispatch(input, 'input', { isTrusted: true }); key(p, 'Escape', input); await flush();
  assert.equal(p.document.querySelectorAll('.backdrop').length, 2);
  const top = p.document.querySelectorAll('.dialog').at(-1);
  const choice = p.document.querySelectorAll('button').find(b => b.closest('.dialog') === top && b.textContent === (abandon ? '放弃' : '继续编辑'));
  assert.ok(choice); p.dispatch(choice, 'pointerdown', { isTrusted: true }); choice.click(); await flush();
  if (!abandon) { assert.equal(p.document.querySelectorAll('.backdrop').length, 1); key(p, 'Enter', input); }
  assert.equal(await pending, abandon ? 'stale' : 'done');
  assert.equal(p.calls.filter(c => c.name === 'resumeSession').length, abandon ? 0 : 1);
});

test('history preflight offers saved options only to a Codex LD; clear, omit, fork and cancel requests differ', async () => {
  const p = await fixture(), session = { id: 'session', engine: 'codex', context: 'root:/repo' };
  let pending = p.context.launchNativeSession(session, 'resume'); await flush();
  assert.equal(inputs(p)[0].value, '1200'); assert.equal(inputs(p)[1].value, '900');
  click(p, '恢复'); assert.equal(await pending, 'done');
  assert.equal(Object.hasOwn(p.calls.at(-1).args[1], 'codexContext'), false);
  pending = p.context.launchNativeSession(session, 'resume'); await flush();
  click(p, '清空并恢复默认'); assert.equal(await pending, 'done');
  assert.equal(p.calls.at(-1).args[1].codexContext, null);
  pending = p.context.launchNativeSession(session, 'resume'); await flush();
  inputs(p)[0].value = '2000'; inputs(p)[1].value = ''; click(p, '恢复'); await pending;
  assert.deepEqual(p.calls.at(-1).args[1].codexContext, { windowTokens: 2000 });
  p.calls.length = 0;
  pending = p.context.launchNativeSession(session, 'resume'); await flush();
  click(p, '取消'); assert.equal(await pending, 'stale');
  assert.deepEqual(p.calls.map(c => c.name), ['resumeCheck']);
  p.backend.resumeCheck = async () => ({ leader: false, codexContext: null });
  await p.context.launchNativeSession(session, 'resume'); assert.equal(p.ui.dialogOpen(), false);
  assert.equal(p.calls.at(-1).name, 'resumeSession');
  p.calls.length = 0; await p.context.launchNativeSession(session, 'fork');
  assert.deepEqual(p.calls.map(c => c.name), ['forkSession']);
  p.calls.length = 0; await p.context.launchNativeSession({ ...session, engine: 'claude' }, 'resume');
  assert.deepEqual(p.calls.map(c => c.name), ['resumeSession']);
});

test('resume and restart dialogs cannot send saved choices to another host or workspace', async () => {
  for (const action of ['resume', 'restart']) for (const scope of ['hostID', 'wsId']) {
    const p = await fixture();
    const pending = action === 'resume'
      ? p.context.launchNativeSession({ id: 'same', engine: 'codex' }, 'resume')
      : p.context.restartAgent({ run: 'same', engine: 'codex', leader: true, terminal: 'old', ws: 'w1' });
    await flush(); assert.equal(p.ui.dialogOpen(), true);
    p.app[scope] = 'another'; click(p, '清空并恢复默认'); await pending;
    assert.equal(p.calls.some(c => ['resumeSession', 'restartAgent'].includes(c.name)), false, `${action}/${scope}`);
  }
});

test('late preflight/detail responses and a card of another host cannot open an LD options dialog', async () => {
  for (const action of ['resume', 'restart']) {
    const p = await fixture();
    let release;
    const response = new Promise(resolve => { release = resolve; });
    p.backend[action === 'resume' ? 'resumeCheck' : 'agent'] = () => response;
    const pending = action === 'resume'
      ? p.context.launchNativeSession({ id: 'same', engine: 'codex' }, 'resume')
      : p.context.restartAgent({ run: 'same', engine: 'codex', leader: true, terminal: 'old' });
    await flush(); p.app.hostID = 'another';
    release({ leader: true, codexContext: { windowTokens: 1200 } }); await pending;
    assert.equal(p.ui.dialogOpen(), false);
    assert.equal(p.calls.some(c => ['resumeSession', 'restartAgent'].includes(c.name)), false);
  }
  const p = await fixture();
  await p.context.restartAgent({ run: 'same', hostID: 'foreign', engine: 'codex', leader: true, terminal: 'old' });
  assert.deepEqual(p.calls, []);
});

test('direct LD restart carries values and clear; ordinary and batch restart retain omission', async () => {
  const p = await fixture(), a = { run: 'run', engine: 'codex', leader: true, terminal: 'old', ws: 'w1' };
  let pending = p.context.restartAgent(a); await flush();
  inputs(p)[0].value = '2000'; click(p, '按此选项重启'); await pending;
  assert.deepEqual(p.calls.at(-1).args[1].codexContext, { windowTokens: 2000 });
  pending = p.context.restartAgent(a); await flush(); click(p, '清空并恢复默认'); await pending;
  assert.equal(p.calls.at(-1).args[1].codexContext, null);
  p.calls.length = 0; await p.context.restartAgent({ ...a, leader: false });
  assert.deepEqual(p.calls.map(c => c.name), ['restartAgent']);
  assert.equal(Object.hasOwn(p.calls[0].args[1], 'codexContext'), false);
  p.calls.length = 0; await p.context.restartMany([a]);
  assert.deepEqual(p.calls.map(c => c.name), ['restartAgent']);
  assert.equal(Object.hasOwn(p.calls[0].args[1], 'codexContext'), false);
});

test('the worktree task launch forwards the chosen session options to interactive LD launches', async () => {
  const p = await fixture();
  Object.assign(p.context, { taskLaunches, taskAgentPrompt, taskKey: name => `task:${name}`, basename: path => path.split('/').at(-1), AGENT_STAGGER_MS: 0 });
  vm.runInContext(section(read('tasks.js'), 'export async function launchTaskAgents(', '\n// WF-01: 「添加仓库'), p.context);
  await p.context.launchTaskAgents('new-task', [{ root: '/repo', path: '/repo/worktree' }], {
    profiles: { '/repo': 'Codex fixture' }, leader: true, codexContext: { autoCompactTokens: 900 },
  });
  const request = p.calls.find(c => c.name === 'createAgent').args[0];
  assert.deepEqual(request.codexContext, { autoCompactTokens: 900 });
  assert.equal(request.context, 'task:new-task'); assert.equal(request.leader, true);
});

async function taskLaunchPage() {
  const p = await fixture();
  const messages = [], events = new Map(), sent = [];
  const repos = ['first', 'middle', 'last'].map(name => ({ name, path: '/work/' + name, root: '/' + name }));
  const task = { name: 'batch', nonce: 'original', roots: repos.map(x => x.path) };
  const ws = { id: 'shared', tasks: [task], roots: repos.map(x => ({ path: x.path, repo: x.root })) };
  p.app.wsId = ws.id;
  p.app.hostID = 'local';
  const launch = { profiles: Object.fromEntries(repos.map(x => [x.root, 'Codex fixture'])) };
  const backend = p.backend;
  const saved = new Map();
  Object.assign(backend, {
    workspaces: async () => [ws], launches: async () => [], terminals: async () => [],
    createAgent: async body => { sent.push(body.cwd); return { id: 't'+sent.length, ws: body.ws }; },
  });
  Object.assign(p.context, {
    taskLaunches, taskAgentPrompt, startedPaths, claimPending, taskKey: name => 'task:' + name,
    activeHostID: () => p.app.hostID, hostFocused: host => host === p.app.hostID,
    basename: path => path.split('/').at(-1), AGENT_STAGGER_MS: 0,
    toast: (...args) => messages.push(args), refreshProjectViews: noop, hintWorktreeSetup: noop,
    bus: {
      on(name, listener) { events.set(name, listener); return () => events.delete(name); },
      emit(name, data) { return events.get(name)?.(data); },
    },
    sessionStorage: {
      getItem: k => saved.get(k), setItem: (k, v) => saved.set(k, v), removeItem: k => saved.delete(k),
    },
  });
  vm.runInContext(section(read('tasks.js'), 'export async function launchTaskAgents(', '\n// WF-01: 「添加仓库'), p.context);
  const load = rows => {
    saved.set('loom.task.pendingCreates', JSON.stringify(rows));
    vm.runInContext(section(read('tasks.js'), 'async function applied(', 'function freshen('), p.context);
  };
  return { ...p, repos, ws, task, launch, saved, load, sent, messages, events };
}

test('a host switch after the first accepted launch pauses the batch, then skips running and pending worktrees', async () => {
  const p = await taskLaunchPage();
  const create = p.backend.createAgent;
  p.backend.createAgent = async body => {
    const reply = await create(body);
    p.app.hostID = 'other';
    return reply;
  };
  await p.context.launchTaskAgents('batch', p.repos, p.launch, { nonce: 'original' });
  assert.deepEqual(p.sent, ['/work/first']);
  assert.match(p.messages.at(-1)[0], /还有 2 个/);
  p.backend.createAgent = create;
  p.backend.launches = async () => [{ cwd: '/work/middle' }];
  p.events.set('open-in-workspace', async ({ hostID, ws, then }) => {
    assert.equal(hostID, 'local');
    assert.equal(ws, 'shared');
    p.app.hostID = hostID;
    await then();
  });
  await p.messages.at(-1)[2].action.run();
  assert.deepEqual(p.sent, ['/work/first', '/work/last']);
  assert.equal(p.calls.every(c => c.host === 'local'), true);
});

test('clicking a held launch cannot start agents in a same-named replacement task', async () => {
  const p = await taskLaunchPage();
  p.task.nonce = 'replacement';
  await p.context.launchTaskAgents('batch', p.repos, p.launch, { nonce: 'original', recheck: true });
  assert.deepEqual(p.sent, []);
  assert.match(p.messages.at(-1)[0], /工作树已变化/);
});

test('a reload recovers only recent tasks on the host that created them and checks the live workspace before launching', async () => {
  const p = await taskLaunchPage();
  const entry = { name: 'batch', nonce: 'original', ws: 'shared', hostID: 'local', launch: p.launch, at: Date.now() };
  p.app.hostID = 'other';
  p.app.workspaces = [];
  let resolve;
  p.backend.workspaces = () => new Promise(r => { resolve = r; });
  p.load([entry, { ...entry, nonce: 'expired', at: Date.now() - 121000 }]);
  assert.deepEqual(JSON.parse(p.saved.get('loom.task.pendingCreates')), [entry]);
  p.events.get('workspace')();
  assert.equal(p.calls.length, 0);
  p.app.hostID = 'local';
  p.events.get('workspace')();
  assert.equal(p.calls[0].name, 'workspaces');
  p.app.hostID = 'other';
  resolve([p.ws]);
  await flush();
  assert.deepEqual(p.sent, []);
  assert.equal(p.calls.every(c => c.host === 'local'), true);
  assert.match(p.messages.at(-1)[0], /还有 3 个/);
  assert.equal(p.events.has('workspace'), false);
  assert.equal(p.saved.has('loom.task.pendingCreates'), false);
});

test('actual add menu preserves this launch selection across the form and forwards it to Codex LD only', async () => {
  const p = await fixture();
  const profiles = [{ name: 'Codex fixture', engine: 'codex', available: true }, { name: 'Claude fixture', engine: 'claude', available: true }];
  Object.assign(p.context, {
    activeHostID: () => p.app.hostID, hostFocused: h => h === p.app.hostID,
    cachedProfiles: () => profiles, refreshProfiles: async () => profiles,
    canSwitchGroup, groupProfiles: items => [{ header: 'CLIs', items }], RECENT_CLIS: () => 'recent',
    contextRoots: () => ['/repo'], taskRepos: () => [], taskBrief: () => null, briefPrompt: () => '',
    codexRulesOf: new HostScopedMap(() => p.app.hostID), checkCodexRules: noop, contextMenu: p.ui.contextMenu, closeMenu: p.ui.closeMenu,
    AUTONOMY: [], levelOf: () => ({ label: '完全自主', short: '' }), levelBlocked: () => '',
    newDot: noop, newMarks: { used: noop }, profileSubtitle: () => '', profileTitle: () => '', sourceLabel: () => '',
    webSearchHint: () => '', cliLoad: () => ({ sub: '' }), cliLabel: x => x, cliLogo: () => null,
    checkoutNote: () => '', lastCLI: () => null, launchBudgetSummary: () => '',
    ctxUi: () => ({}), saveUiNow: noop, sameCheckoutNote: () => null,
    openBudgetPanel: ({ onSaved }) => onSaved({ tokens: 10 }),
  });
  vm.runInContext(section(read('terminals.js'), 'export async function openAddMenu(', '\nexport const closeAddMenu'), p.context);
  await p.context.openAddMenu(p.terminal, { agentsOnly: true, leader: true }); await flush();
  click(p, 'Codex LD 上下文选项…'); await flush();
  assert.equal(p.ui.menuOpen(), false, 'menu closes while modal owns keyboard');
  inputs(p)[0].value = '2000'; click(p, '保存'); await flush();
  assert.equal(p.ui.menuOpen(), true);
  click(p, '预算提醒'); await flush();
  click(p, 'Codex fixture'); await flush();
  assert.deepEqual(p.calls.find(c => c.name === 'createAgent').args[0].codexContext, { windowTokens: 2000 });
  assert.equal(p.calls.find(c => c.name === 'createAgent').args[0].budget.tokens, 10);
  p.calls.length = 0;
  await p.context.openAddMenu(p.terminal, { agentsOnly: true, leader: true }); await flush();
  click(p, 'Codex LD 上下文选项…'); await flush(); inputs(p)[0].value = '3000'; click(p, '保存'); await flush();
  click(p, 'Claude fixture'); await flush();
  assert.equal(Object.hasOwn(p.calls.find(c => c.name === 'createAgent').args[0], 'codexContext'), false);
});
