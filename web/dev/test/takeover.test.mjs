// node --test web/dev/test/ - FT81-01 「转为托管」 for a CLI typed by hand.
import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs';
import { takeoverOffer, takeoverHint, takeoverWhenIdle, takeoverConfirmText } from '../../js/takeover-model.js';

const claude = (extra = {}) => ({ engine: 'claude', name: 'claude', state: 'done', session: { engine: 'claude', id: '6a0c6a7e-3333' }, ...extra });

test('the offer follows the bound session and the CLI state', () => {
  assert.equal(takeoverOffer(null), null);
  assert.deepEqual(takeoverOffer(claude()), { kind: 'ready', label: '交给 Argo 托管（在这里续接这个会话）' });
  assert.deepEqual(takeoverOffer(claude({ session: undefined })), { kind: 'none', label: '没认出它的会话，无法转托管' });
  // An engine without an exit command Argo knows has no takeover either.
  assert.equal(takeoverOffer({ engine: 'other', name: 'gemini', session: { engine: 'gemini', id: 'g' } }).kind, 'none');
  for (const state of ['working', 'waiting']) assert.deepEqual(takeoverOffer(claude({ state })), { kind: 'wait', label: '等它停下后再转' });
  assert.equal(takeoverOffer(claude({ engine: 'codex', name: 'codex', session: { engine: 'codex', id: 'c' } })).kind, 'ready');
});

test('the one-time hint: once per session, only when on and offerable', () => {
  const seen = new Set();
  assert.equal(takeoverHint(claude(), seen, false), false);
  assert.equal(takeoverHint(claude({ session: undefined }), seen, true), false);
  assert.equal(takeoverHint(claude({ state: 'working' }), seen, true), true);
  assert.equal(takeoverHint(claude(), seen, true), false);
  assert.equal(takeoverHint(claude({ session: { engine: 'claude', id: 'other' } }), seen, true), true);
});

test('「等它停下后再转」 prompts once, when it stopped', () => {
  assert.equal(takeoverWhenIdle(true, claude({ state: 'working' })), false);
  assert.equal(takeoverWhenIdle(true, claude({ state: 'waiting' })), false);
  assert.equal(takeoverWhenIdle(true, claude()), true);
  assert.equal(takeoverWhenIdle(false, claude()), false);
  assert.equal(takeoverWhenIdle(true, null), false);
});

// Execute the production action without a daemon, terminal input or native UI.
const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const actionFrom = terminalSource.indexOf('async function takeOver(pane)');
const actionTo = terminalSource.indexOf('// swapPaneTerminal puts terminal info', actionFrom);
assert.ok(actionFrom >= 0 && actionTo > actionFrom);
const takeOverSource = terminalSource.slice(actionFrom, actionTo);
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };

function actionHarness({ floating = false } = {}) {
  let host = 'host-a', confirmImpl = async () => true, requestImpl = async () => ({ id: 'managed-terminal' });
  const app = { wsId: 'workspace-a' };
  const pane = {
    id: 'terminal-a', key: 'terminal:terminal-a', hostID: 'host-a', ws: 'workspace-a', ctx: 'root:/repo-a',
    floating, released: false, agent: null, info: { unmanaged: claude() },
  };
  const panes = new Map([[pane.key, pane]]);
  const calls = { confirm: [], adopt: [], warnings: [], swap: [], adoptTerminal: [], events: [], focus: [] };
  const context = {
    app, activeHostID: () => host,
    apiFor: (hostID) => ({ takeOverTerminal: async (id, body) => {
      calls.adopt.push({ host: hostID, id, body: { ...body } });
      return requestImpl();
    } }),
    takeoverOffer, takeoverConfirmText, cliLabel: (x) => x,
    panes: { get: (key) => panes.get(key) || null },
    confirmDialog: async (...args) => { calls.confirm.push(args); return confirmImpl(); },
    size: () => ({ cols: 80, rows: 24 }),
    toast: (message, kind) => calls.warnings.push({ message, kind }),
    toastError: (prefix, error) => calls.warnings.push({ message: prefix + error.message, kind: 'err' }),
    focusTerminal: (id) => { calls.focus.push({ hostID: host, ws: app.wsId, id }); return true; },
    adoptTerminal: (info) => calls.adoptTerminal.push(info),
    swapPaneTerminal: (old, info) => calls.swap.push({ old, info }),
    bus: { emit: (name) => calls.events.push(name) },
  };
  vm.createContext(context);
  vm.runInContext('let takingOver = false;\n' + takeOverSource + '\nglobalThis.takeOver = takeOver;', context);
  return {
    pane, calls,
    run: () => context.takeOver(pane),
    setConfirm: (fn) => { confirmImpl = fn; },
    setRequest: (fn) => { requestImpl = fn; },
    change(kind) {
      if (kind === 'workspace') { app.wsId = 'workspace-b'; panes.clear(); }
      else if (kind === 'host') { host = 'host-b'; panes.clear(); }
      else if (kind === 'pane') panes.set(pane.key, { ...pane, id: 'replacement' });
    },
  };
}

const expiredWarning = [{ message: '页面或终端已切换，请回到原终端再转为托管', kind: 'warn' }];

for (const phase of ['before', 'during']) test(`a stale source is rejected ${phase} confirmation`, async (t) => {
  for (const change of ['workspace', 'host', 'pane']) await t.test(change, async () => {
    const h = actionHarness();
    if (phase === 'before') h.change(change);
    else h.setConfirm(() => { h.change(change); return true; });
    await h.run();
    assert.equal(h.calls.confirm.length, phase === 'before' ? 0 : 1);
    assert.equal(h.calls.adopt.length, 0);
    assert.equal(h.calls.swap.length, 0);
    assert.deepEqual(h.calls.warnings, expiredWarning);
  });
});

test('a valid same-scope takeover uses its captured source and replaces the pane once', async () => {
  const h = actionHarness();
  await h.run();
  assert.equal(h.calls.confirm.length, 1);
  assert.deepEqual(h.calls.adopt, [{ host: 'host-a', id: 'terminal-a', body: { ws: 'workspace-a', context: 'root:/repo-a', cols: 80, rows: 24 } }]);
  assert.equal(h.calls.swap.length, 1);
  assert.equal(h.calls.swap[0].old, h.pane);
  assert.deepEqual(h.calls.events, ['agents-changed']);
  assert.deepEqual(h.calls.warnings, []);
});

test('a floating request keeps its source but never adopts the response into a replacement scope', async () => {
  const h = actionHarness({ floating: true });
  h.setConfirm(() => { h.change('workspace'); h.change('host'); return true; });
  await h.run();
  assert.equal(h.calls.confirm.length, 1);
  assert.deepEqual(h.calls.adopt, [{ host: 'host-a', id: 'terminal-a', body: { ws: 'workspace-a', context: 'root:/repo-a', cols: 80, rows: 24 } }]);
  assert.equal(h.calls.swap.length, 0);
  assert.equal(h.calls.adoptTerminal.length, 0);
  assert.deepEqual(h.calls.warnings, []);
});

test('a same-workspace replacement after the request still adopts the returned managed terminal', async () => {
  const h = actionHarness(), entered = deferred(), answer = deferred();
  h.setRequest(async () => { entered.resolve(); await answer.promise; return { id: 'managed-terminal' }; });
  const running = h.run();
  await entered.promise;
  h.change('pane');
  answer.resolve();
  await running;
  assert.equal(h.calls.adopt.length, 1);
  assert.deepEqual(h.calls.adoptTerminal.map((x) => x.id), ['managed-terminal']);
  assert.equal(h.calls.swap.length, 0);
});

test('a scope change after the request does not adopt the response into the replacement scope', async () => {
  const h = actionHarness(), entered = deferred(), answer = deferred();
  h.setRequest(async () => { entered.resolve(); await answer.promise; return { id: 'managed-terminal' }; });
  const running = h.run();
  await entered.promise;
  h.change('workspace');
  answer.resolve();
  await running;
  assert.equal(h.calls.adopt.length, 1);
  assert.equal(h.calls.adoptTerminal.length, 0);
  assert.equal(h.calls.swap.length, 0);
});

for (const change of ['host-and-workspace', 'host-only-same-workspace']) test(`a floating late 409 never navigates or reports in a replacement scope: ${change}`, async () => {
  const h = actionHarness({ floating: true }), entered = deferred(), answer = deferred();
  h.setRequest(async () => {
    entered.resolve(); await answer.promise;
    throw Object.assign(new Error('session already running on host A'), { status: 409, body: { terminal: 'managed-terminal' } });
  });
  const running = h.run();
  await entered.promise;
  if (change === 'host-and-workspace') h.change('workspace');
  h.change('host');
  answer.resolve();
  await running;
  assert.equal(h.calls.adopt.length, 1);
  assert.equal(h.calls.adopt[0].host, 'host-a');
  assert.equal(h.calls.adopt[0].body.ws, 'workspace-a');
  assert.deepEqual(h.calls.focus, []);
  assert.deepEqual(h.calls.warnings, []);
  assert.equal(h.calls.swap.length, 0);
  assert.equal(h.calls.adoptTerminal.length, 0);
});

test('a same-scope 409 keeps the existing focus and notification behavior', async () => {
  const h = actionHarness({ floating: true });
  h.setRequest(async () => { throw Object.assign(new Error('session already running'), { status: 409, body: { terminal: 'managed-terminal' } }); });
  await h.run();
  assert.deepEqual(h.calls.focus, [{ hostID: 'host-a', ws: 'workspace-a', id: 'managed-terminal' }]);
  assert.deepEqual(h.calls.warnings.map((x) => x.message), ['这个会话已在运行，已切到它的终端']);
  assert.equal(h.calls.swap.length, 0);
  assert.equal(h.calls.adoptTerminal.length, 0);
});

test('the action keeps the trusted native-session requirement before confirmation', async () => {
  const h = actionHarness();
  h.pane.info.unmanaged = claude({ session: undefined });
  await h.run();
  assert.equal(h.calls.confirm.length, 0);
  assert.equal(h.calls.adopt.length, 0);
  assert.deepEqual(h.calls.warnings, []);
});
