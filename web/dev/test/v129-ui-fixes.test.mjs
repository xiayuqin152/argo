import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm, { SourceTextModule, SyntheticModule } from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const read = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const noop = () => {};

function makeH(document) {
  return function h(spec, ...args) {
    const [tag, ...classes] = spec.split('.');
    const el = document.createElement(tag);
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (Array.isArray(arg)) { for (const child of arg) if (child) el.append(child); }
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'disabled') el.disabled = !!v;
          else if (k === 'style') Object.assign(el.style, v);
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

function makeBus() {
  const listeners = new Map();
  return {
    on(name, fn) {
      let set = listeners.get(name);
      if (!set) listeners.set(name, set = new Set());
      set.add(fn);
      return () => set.delete(fn);
    },
    emit(name, ...args) {
      for (const fn of [...(listeners.get(name) || [])]) fn(...args);
    },
  };
}

test('launches.js LaunchPane.dispose stops post-await act() from restarting setInterval or watchSetup pollers', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  const { HostScopedMap } = await import('../../js/host-client.js');
  let activeIntervals = 0;
  let activeWatchers = 0;
  let resolveRetry = null;
  let createLaunchPane = null;

  const context = vm.createContext({
    document: dom.document,
    AbortController,
    Set, Map, Promise, Object, Array, String, Boolean, Number, Date,
    setInterval: () => { activeIntervals++; return activeIntervals; },
    clearInterval: (id) => { if (id) activeIntervals--; },
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { h, bus, basename: (p) => p, cliLogo: () => h('svg'), debounce: (fn) => fn },
    './api.js': {
      ApiError: class ApiError extends Error {},
      apiFor: () => ({
        launches: async () => [],
        retryLaunch: () => new Promise((resolve) => { resolveRetry = resolve; }),
      }),
    },
    './host-client.js': { activeHostID: () => 'host-a', HostScopedMap },
    './state.js': {
      app: { wsId: 'ws-1', ws: { id: 'ws-1', roots: [] }, ui: { ctx: 'root:/repo', contexts: {} } },
      hostFocused: () => true,
    },
    './terminals.js': {
      registerPaneType: (_k, def) => { createLaunchPane = def.create; },
      addPane: noop, addPaneColumn: () => null, closePane: noop, notePaneFocus: noop, revealPane: noop,
      launchStarted: () => false, dropLaunch: noop,
      watchSetup: () => { activeWatchers++; return () => { activeWatchers--; }; },
      statusEl: () => h('span'), workspaceStatus: () => 'ready', leafKeysOf: () => [],
    },
    './pane-close.js': { createPaneCloseButton: () => h('button') },
    './contexts.js': { contextExists: () => true, contextOf: () => 'root:/repo' },
    './ui.js': { toast: noop },
    './launches-model.js': await import('../../js/launches-model.js'),
  };
  const mod = new SourceTextModule(read('launches.js'), { context, identifier: 'launches.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  bus.emit('launch-pending', {
    launch: { id: 'L1', ws: 'ws-1', cwd: '/repo', worktree: '/repo/wt', profile: 'Claude', state: 'blocked', setup: { state: 'failed', error: 'err' } },
    ctx: 'root:/repo', hostID: 'host-a',
  });
  const pane = createLaunchPane({ id: 'L1', cli: 'Claude', cwd: '/repo' }, 'root:/repo');
  const retryPromise = pane.act('retry');
  // Workspace switch disposes the pane while retryLaunch is in flight
  pane.dispose();
  assert.equal(activeIntervals, 0);
  assert.equal(activeWatchers, 0);

  // retryLaunch resolves back into 'waiting' phase after dispose
  resolveRetry({ id: 'L1', ws: 'ws-1', cwd: '/repo', worktree: '/repo/wt', profile: 'Claude', state: 'waiting', setup: { state: 'running' } });
  await retryPromise;
  assert.equal(activeIntervals, 0, 'disposed LaunchPane must not restart 1s timer');
  assert.equal(activeWatchers, 0, 'disposed LaunchPane must not restart watchSetup poller');
});

test('file-view.js purges textDrafts on workspace-deleted, workspace-lists, and workspace-list-read for matching host only', () => {
  const src = read('file-view.js');
  assert.match(src, /bus\.on\('workspace-deleted',\s*\(\{\s*hostID,\s*wsID\s*\}\s*=\s*\{\}\)\s*=>/);
  assert.match(src, /bus\.on\('workspace-lists',\s*\(\)\s*=>\s*pruneDraftWorkspaces\(activeHostID\(\),\s*app\.workspaces\)\)/);
  assert.match(src, /bus\.on\('workspace-list-read',\s*\(\{\s*hostID,\s*workspaces\s*\}\s*=\s*\{\}\)\s*=>\s*pruneDraftWorkspaces\(hostID,\s*workspaces\)\)/);
});

test('main.js, agents.js, and terminals.js clear departed app.agents/app.terms, guard newTerminalIn/newAgentIn, and clear renameLatestEl', () => {
  const mainSrc = read('main.js');
  const agentsSrc = read('agents.js');
  const termsSrc = read('terminals.js');

  assert.match(agentsSrc, /export function syncWorkspaceAgents\(/);
  assert.match(mainSrc, /agents\.syncWorkspaceAgents\(id\)/);
  assert.match(mainSrc, /agents\.syncWorkspaceAgents\(null\)/);
  assert.match(termsSrc, /app\.terms = .*new HostScopedMap\(\)/);

  const ntIdx = mainSrc.indexOf('const newTerminalIn =');
  const ntBlock = mainSrc.slice(ntIdx, ntIdx + 650);
  assert.match(ntBlock, /stillFocused\(\{\s*hostID,\s*wsID:\s*wsId\s*\}\)/);
  assert.match(ntBlock, /term\.workspaceStatus\(\)\s*!==\s*'ready'/);

  assert.match(termsSrc, /function clearRenameLatest\(\)/);
  assert.match(termsSrc, /if \(!t\) \{[^}]*clearRenameLatest\(\)/);
});
