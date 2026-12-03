import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { applySyncLayout, syncLayout } from '../../js/layout-sync-model.js';

const mainSource = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
function sliceMain(start, end) {
  const i = mainSource.indexOf(start);
  const j = mainSource.indexOf(end, i + start.length);
  assert.ok(i >= 0 && j > i, `missing main.js slice ${start} .. ${end}`);
  return mainSource.slice(i, j);
}

function relayoutFixture({ status = 'ready' } = {}) {
  const calls = [];
  const toasts = [];
  let wsStatus = status;
  let wsSeq = 1;
  const ws = { id: 'ws-1', roots: [{ path: '/a' }, { path: '/b' }] };
  const app = {
    wsId: 'ws-1',
    ws,
    terms: new Map([
      ['t1', { id: 't1', ws: 'ws-1', context: 'root:/a' }],
      ['t2', { id: 't2', ws: 'ws-1', context: 'root:/a' }],
      ['t3', { id: 't3', ws: 'ws-1', context: 'root:/b' }],
    ]),
    ui: {
      ctx: 'root:/a',
      contexts: {
        'root:/a': {
          active: 'tab-1',
          tabs: [{ id: 'tab-1', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 't1' }, b: { k: 'terminal', id: 't2' } }, focus: 'terminal:t1' }],
        },
        'root:/b': {
          active: 'tab-b',
          tabs: [{ id: 'tab-b', tree: { k: 'terminal', id: 't3' }, focus: 'terminal:t3' }],
        },
      },
    },
  };
  const sandbox = vm.createContext({
    app,
    applySyncLayout,
    wsSeq,
    contextExists: (w, ctx) => !!w && (ctx === 'root:/a' || ctx === 'root:/b'),
    stillFocused: (ref) => ref.wsID === app.wsId,
    toast: (msg, kind, opts) => toasts.push({ msg, kind, opts }),
    saveUiNow: () => calls.push(['saveUiNow']),
    rebaseLayoutSync: (hostID, id) => calls.push(['rebaseLayoutSync', hostID, id]),
    terminalCycleFor: (id, manual) => { calls.push(['terminalCycleFor', id, manual]); return { isExhausted: false }; },
    loadWorkspaceTerminals: (id, my, opts) => { calls.push(['loadWorkspaceTerminals', id, my, opts]); return true; },
    switchContext: (ctx, opts) => { calls.push(['switchContext', ctx, opts, JSON.parse(JSON.stringify(app.ui.contexts))]); return true; },
    sidebar: { render: () => calls.push(['sidebar.render']) },
    term: {
      workspaceStatus: () => wsStatus,
      showWorkspace: (list, opts) => {
        calls.push(['term.showWorkspace', list.map((t) => t.id), opts, JSON.parse(JSON.stringify(app.ui.contexts)), app.ui.ctx]);
        return true;
      },
      showContext: (ctx) => calls.push(['term.showContext', ctx]),
    },
  });
  const code = sliceMain('function relayoutWorkspace(', '// The page with nothing focused:');
  vm.runInContext(code, sandbox, { filename: 'web/js/main.js#relayout' });
  return {
    app, calls, toasts, sandbox,
    setStatus: (s) => { wsStatus = s; },
  };
}

test('takeOtherMacLayout applies split and context changes directly via showWorkspace + switchContext and undo restores them', () => {
  const f = relayoutFixture({ status: 'ready' });
  const beforeContexts = JSON.parse(JSON.stringify(f.app.ui.contexts));
  const otherMacLayout = syncLayout({
    ctx: 'root:/b',
    contexts: {
      'root:/a': {
        active: 'tab-1',
        tabs: [{ id: 'tab-1', tree: { d: 'v', r: 0.7, a: { k: 'terminal', id: 't2' }, b: { k: 'terminal', id: 't1' } }, focus: 'terminal:t2' }],
      },
      'root:/b': {
        active: 'tab-b',
        tabs: [{ id: 'tab-b', tree: { k: 'terminal', id: 't3' }, focus: 'terminal:t3' }],
      },
    },
  });

  f.sandbox.takeOtherMacLayout({ hostID: 'host-a', wsID: 'ws-1' }, { layout: otherMacLayout });

  const plain = (v) => JSON.parse(JSON.stringify(v));
  // Must NOT call loadWorkspaceTerminals with keep: true when workspace is ready.
  assert.equal(f.calls.some((c) => c[0] === 'loadWorkspaceTerminals'), false);
  const showCall = f.calls.find((c) => c[0] === 'term.showWorkspace');
  assert.ok(showCall, 'calls term.showWorkspace with live app.terms');
  assert.deepEqual(plain(showCall[1]), ['t1', 't2', 't3']);
  assert.deepEqual(plain(showCall[2]), { save: true, prune: true });
  assert.equal(showCall[3]['root:/a'].tabs[0].tree.d, 'v', 'new vertical split is in place before showWorkspace');
  assert.equal(showCall[3]['root:/a'].tabs[0].tree.r, 0.7, 'new split ratio is applied');
  assert.equal(showCall[4], 'root:/b', 'new active context is applied');

  const switchCall = f.calls.find((c) => c[0] === 'switchContext');
  assert.ok(switchCall, 'calls switchContext(app.ui.ctx, { force: true, passive: true })');
  assert.equal(switchCall[1], 'root:/b');
  assert.deepEqual(plain(switchCall[2]), { force: true, passive: true });

  // Undo restores the original split/context directly via showWorkspace + switchContext.
  f.calls.length = 0;
  const undo = f.toasts.at(-1)?.opts?.action?.run;
  assert.equal(typeof undo, 'function');
  undo();
  assert.equal(f.calls[0][0], 'rebaseLayoutSync');
  const undoShow = f.calls.find((c) => c[0] === 'term.showWorkspace');
  assert.ok(undoShow);
  assert.deepEqual(plain(undoShow[3]), beforeContexts, 'undo restores original split tree');
  assert.equal(undoShow[4], 'root:/a', 'undo restores original context');
  const undoSwitch = f.calls.find((c) => c[0] === 'switchContext');
  assert.equal(undoSwitch[1], 'root:/a');
  assert.deepEqual(plain(undoSwitch[2]), { force: true, passive: true });
});

test('relayoutWorkspace falls back to keep:false loadWorkspaceTerminals when workspaceStatus !== ready', () => {
  const plain = (v) => JSON.parse(JSON.stringify(v));
  const f = relayoutFixture({ status: 'unknown' });
  const ok = f.sandbox.relayoutWorkspace('ws-1', f.app.ui.contexts, 'root:/b');
  assert.equal(ok, true);
  assert.equal(f.calls.some((c) => c[0] === 'term.showWorkspace'), false);
  const loadCall = f.calls.find((c) => c[0] === 'loadWorkspaceTerminals');
  assert.ok(loadCall, 'falls back to loadWorkspaceTerminals');
  assert.equal(loadCall[1], 'ws-1');
  assert.deepEqual(plain(loadCall[3]), { resetCycle: true, keep: false });

  // Ordinary retryWorkspaceTerminals keeps its default keep: true.
  f.calls.length = 0;
  f.sandbox.retryWorkspaceTerminals('ws-1', { manual: true });
  const retryLoad = f.calls.find((c) => c[0] === 'loadWorkspaceTerminals');
  assert.deepEqual(plain(retryLoad[3]), { resetCycle: true, keep: true });
});
