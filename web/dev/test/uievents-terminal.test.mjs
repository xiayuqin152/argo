import test from 'node:test';
import assert from 'node:assert/strict';
import { pageEvents } from './events-harness.mjs';
import { HostScopedSet } from '../../js/host-client.js';
import { eventWorkspace, switchesWorkspace } from '../../js/uievents-model.js';

function page() {
  const calls = [];
  const app = { wsId: 'w1', workspaces: [{ id: 'w1' }, { id: 'w2' }], agents: new Map() };
  const terminal = {};
  const client = {
    terminal: async () => terminal,
    renameTerminal: async (id, title) => { calls.push(['rename', id, title]); return { title, pinned: !!title }; },
    renameAgent: async (run, title) => { calls.push(['renameAgent', run, title]); return { title: title || '原生会话标题' }; },
  };
  let host = 'self';
  const toasts = [];
  const globals = {
    HostScopedSet, app, eventWorkspace, switchesWorkspace,
    hostFocused: (id) => id === host,
    stillFocused: ({ hostID, wsID }) => hostID === host && wsID === app.wsId,
    apiFor: () => client,
    shouldReportPresent: () => false, PRESENT_EVERY: 30000,
    within: () => true, contextRoots: () => [], contextOf: () => 'ctx',
    toast: (...args) => toasts.push(args),
    document: { visibilityState: 'visible', hasFocus: () => true, addEventListener: () => {} },
    setInterval: () => 0,
  };
  const p = pageEvents([{ file: 'uievents.js', names: ['connectUiEvents', 'perform'] }], { globals });
  p.bus.on('agents-changed', () => calls.push(['emit', 'agents-changed']));
  const hooks = {
    switchWorkspace: async (ws) => { calls.push(['workspace', ws]); app.wsId = ws; },
    paneCtx: (id) => id === 'target' ? 'ctx' : null,
    focusTerminal: (id) => { calls.push(['focus', id]); return id === 'target'; },
    splitTerminal: async (id, dir) => { calls.push(['split', id, dir]); return true; },
    terminalTitle: (id, info) => calls.push(['title', id, info.title]),
    size: () => ({ cols: 80, rows: 24 }),
  };
  p.connectUiEvents('w1', hooks);
  const perform = (op, extra = {}) => p.perform({ op, ws: 'w1', targetTerminal: 'target', ...extra }, 'self');
  return { perform, calls, hooks, app, terminal, client, toasts, setHost: (id) => { host = id; } };
}

test('terminal UI events reuse focus, split and persisted title actions', async () => {
  const p = page();
  await p.perform('terminal.focus');
  await p.perform('terminal.split', { direction: 'down' });
  await p.perform('terminal.split', { direction: 'right' });
  await p.perform('terminal.set-title', { title: '标题' });
  await p.perform('terminal.set-title', { title: '' });
  assert.deepEqual(p.calls, [['focus', 'target'], ['split', 'target', 'down'], ['split', 'target', 'right'],
    ['rename', 'target', '标题'], ['title', 'target', '标题'], ['rename', 'target', ''], ['title', 'target', '']]);
});

test('managed title events rename the Agent and clear back to the native title', async () => {
  const p = page();
  p.terminal.agent = { run: 'run1' };
  p.app.agents.set('run1', { title: '原生会话标题' });
  await p.perform('terminal.set-title', { title: 'argo' });
  assert.equal(p.app.agents.get('run1').title, 'argo');
  await p.perform('terminal.set-title', { title: '' });
  assert.equal(p.app.agents.get('run1').title, '原生会话标题');
  assert.deepEqual(p.calls, [['renameAgent', 'run1', 'argo'], ['emit', 'agents-changed'],
    ['renameAgent', 'run1', ''], ['emit', 'agents-changed']]);
});

test('terminal UI events switch to target workspace and reject stale or failed targets', async () => {
  const p = page();
  await p.perform('terminal.focus', { ws: 'w2' });
  assert.deepEqual(p.calls, [['workspace', 'w2'], ['focus', 'target']]);
  p.calls.length = 0;
  await assert.rejects(p.perform('terminal.focus', { targetTerminal: 'missing' }), /目标终端/);
  await assert.rejects(p.perform('terminal.split', { direction: 'diagonal' }), /拆分方向/);
  await assert.rejects(p.perform('terminal.set-title'), /缺少 title/);
  p.hooks.splitTerminal = async () => false;
  await assert.rejects(p.perform('terminal.split', { direction: 'down' }), /拆分终端失败/);
  p.hooks.focusTerminal = () => false;
  await assert.rejects(p.perform('terminal.focus'), /无法聚焦/);
  // Native metadata lookup adds an await before the rename: changing hosts
  // during that read must leave the old host's title alone.
  p.client.terminal = async () => { p.setHost('other'); return p.terminal; };
  await assert.rejects(p.perform('terminal.set-title', { title: 'stale' }), /页面已切换/);
  assert.equal(p.calls.some((call) => call[0] === 'renameAgent' || call[0] === 'rename'), false);
  p.setHost('other');
  await assert.rejects(p.perform('terminal.focus'), /另一台主机/);
});

test('terminal.focus opens an absent pane through the scoped hook and waits for its result', async () => {
  const p = page();
  p.hooks.paneCtx = () => null;
  let finish, received, complete = false;
  p.hooks.focusTerminal = (id, scope) => {
    received = { id, ...scope };
    return new Promise(resolve => { finish = resolve; });
  };
  const pending = p.perform('terminal.focus').then(result => { complete = true; return result; });
  assert.deepEqual(JSON.parse(JSON.stringify(received)), { id: 'target', hostID: 'self', ws: 'w1' });
  assert.equal(complete, false);
  finish(false);
  await assert.rejects(pending, /无法聚焦/);
  p.hooks.focusTerminal = async () => true;
  assert.equal((await p.perform('terminal.focus')).terminal, 'target');
  await assert.rejects(p.perform('terminal.split', { direction: 'right' }), /目标终端不在页面中/);
  await assert.rejects(p.perform('terminal.set-title', { title: 'x' }), /目标终端不在页面中/);
});

// BG481-01 / 防后台乱开 Tab：terminal.new 只在页面仍聚焦目标工作区时落到一个
// 可见 Tab；迟到或用户已切走的事件只允许 toast 提示，绝不能自动 addTerminal。
test('terminal.new only adds a tab while the target workspace stays focused', async () => {
  const p = page();
  const created = [];
  p.client.createTerminal = async (body) => {
    created.push(body);
    return { id: 'term-new', ws: body.ws, cwd: body.cwd, context: 'ctx' };
  };
  p.hooks.addTerminal = (info, ctx, { focus }) => p.calls.push(['addTerminal', info.id, ctx, focus]);
  p.hooks.showTerminal = (...args) => p.calls.push(['showTerminal', ...args]);

  // Focused workspace: one create, one tab add, no toast.
  const focused = await p.perform('terminal.new', { cwd: '/repo/a', title: 'agent shell', focus: true });
  assert.equal(focused.terminal, 'term-new');
  assert.equal(created.length, 1);
  assert.deepEqual(p.calls.filter(([k]) => k === 'addTerminal'), [['addTerminal', 'term-new', 'ctx', true]]);
  assert.equal(p.toasts.length, 0);

  // The reply lands after the user switched workspaces: the server create still
  // happened (the id is returned as a receipt), but no visible tab is allocated
  // in the new workspace — only a toast offers to view it on demand.
  const late = page();
  late.client.createTerminal = async (body) => ({ id: 'term-late', ws: body.ws, cwd: body.cwd, context: 'ctx' });
  late.hooks.addTerminal = () => assert.fail('a late terminal.new must not add a tab');
  late.hooks.showTerminal = (...args) => late.calls.push(['showTerminal', ...args]);
  const inFlight = late.perform('terminal.new', { cwd: '/repo/a' });
  late.app.wsId = 'w2'; // user navigates away while the create is in flight
  const lateResult = await inFlight;
  assert.equal(lateResult.terminal, 'term-late');
  assert.deepEqual(late.calls, []); // showTerminal stays inside the toast action
  assert.equal(late.toasts.length, 1); // 「查看」offer only, no auto tab
});

// A non-focus terminal.new never steals the active tab: addTerminal is called
// with focus:false so the keyboard stays where the user is.
test('terminal.new without focus adds a background tab without stealing focus', async () => {
  const p = page();
  p.client.createTerminal = async (body) => ({ id: 'term-bg', ws: body.ws, cwd: body.cwd, context: 'ctx' });
  p.hooks.addTerminal = (info, ctx, { focus }) => p.calls.push(['addTerminal', info.id, ctx, focus]);
  const result = await p.perform('terminal.new', { cwd: '/repo/a', focus: false });
  assert.equal(result.terminal, 'term-bg');
  assert.deepEqual(p.calls, [['addTerminal', 'term-bg', 'ctx', false]]);
});
