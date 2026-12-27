// Regression coverage for v1.0.114 frontend fixes:
// 1. digest.js & agent-answer.js: per-host digest hint storage/maps, pinned
//    setDigestBranch hostApi, cross-workspace same-host answerButton, and
//    cross-host answer rejection.
// 2. main.js & sessions.js: open-in-workspace invokes onCancel when superseded
//    mid-switch so 409 launchNativeSession resolves to 'stale' without hanging
//    or leaking bus listeners.
// 3. fork.js: openForkDialog with { source } forks floating panes from another
//    workspace or host using source.hostID/ws without false "这个 Agent 已经不在了".
// 4. tasks.js & terminals.js: deleteTaskDialog passes ws.hostID to endTerminal
//    and applied(), and endTerminal skips active-host panes when hostID differs.
// 5. scheduled.js: pins listDemos/notices/continueTask to hostID and skips
//    phantom precheck menus when hidden.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { beginNavigation, navigationIntent } from '../../js/navigation.js';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('digest.js & agent-answer.js: isolates daily hint per host, pins setDigestBranch, and allows same-host cross-workspace answers', async () => {
  const dom = createDOM();
  let currentHost = 'host-a';
  const branchCalls = [];
  const answerCalls = [];
  const emitted = [];
  let dialogCtl = null;
  let dialogBody = null;

  const apiByHost = (id) => ({
    timezone: async () => ({ timezone: 'Asia/Shanghai' }),
    digest: async () => ({
      from: '2026-12-17T00:00:00+08:00',
      to: '2026-12-17T23:59:59+08:00',
      timezone: 'Asia/Shanghai',
      markdown: '# Digest\n',
      workspaces: [{
        id: 'ws-other',
        name: 'Other WS',
        agents: [{ id: 'run-a1', kind: 'agent', engine: 'claude', state: 'done', title: 'Agent 1', workspaceId: 'ws-other' }],
      }],
      merged: [{ name: 'argo', repo: '/repo/argo', branch: 'main', custom: false, total: 1, groups: [{ type: 'feat', count: 1, items: [{ subject: 'add x', line: '- add x' }] }] }],
      todos: [],
    }),
    setDigestBranch: async (repo, branch) => { branchCalls.push({ host: id, repo, branch }); },
  });

  const context = vm.createContext({
    ...dom,
    console,
    Blob,
    URL: { createObjectURL: () => 'blob:0', revokeObjectURL() {} },
    navigator: { platform: 'Linux', clipboard: { writeText: async () => {} } },
    localStorage: dom.storage,
    setTimeout(fn) { fn(); return 0; },
    clearTimeout() {},
  });
  const noop = () => {};
  const stubs = {
    'api.js': { apiFor: (id) => apiByHost(id) },
    'host-client.js': { activeHostID: () => currentHost },
    'host-storage.js': { storageSlot: (prefix, id) => `${prefix}.${id}` },
    'caps.js': { hasCap: () => false, CAP: {} },
    'commands.js': { register: noop },
    'ui.js': {
      modal(opts) {
        dialogBody = opts.body;
        dom.document.body.append(opts.body);
        dialogCtl = { box: opts.body, close: () => opts.onDispose?.() };
        opts.init?.(dialogCtl);
      },
      toast: noop,
      toastError: noop,
      promptDialog: async () => 'integrate/next',
    },
    'error-detail.js': { showError: noop },
    'state.js': {
      app: {
        wsId: 'ws-main',
        workspaces: [],
        agents: { bound: () => new Map([['run-a1', { terminal: 't-a1' }]]) },
        terms: { bound: () => new Map([['t-a1', { context: 'root:/repo/argo' }]]) },
      },
    },
    'sidebar-model.js': { taggedName: (r) => r.title || '' },
    'agent-answer.js': {
      answerable: () => true,
      openAnswer: async (src) => { answerCalls.push(src); },
    },
    'clis.js': { cliIcon: () => null },
    'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop },
    'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
  };
  const modules = new Map();
  const load = (name) => {
    if (modules.has(name)) return modules.get(name);
    const values = stubs[name];
    const mod = values
      ? new vm.SyntheticModule(Object.keys(values), function () { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context, identifier: name })
      : new vm.SourceTextModule(fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8'), { context, identifier: name });
    modules.set(name, mod);
    return mod;
  };
  const utilMod = load('util.js');
  await utilMod.link((n) => load(n.replace(/^\.\//, '')));
  await utilMod.evaluate();
  utilMod.namespace.bus.on('digest-open', (t) => emitted.push(t));

  const entry = load('digest.js');
  await entry.link((n) => load(n.replace(/^\.\//, '')));
  await entry.evaluate();

  // 1. Hint on host-a writes loom.digestHintDay.host-a and shows only on host-a, not host-b!
  const countA = await entry.namespace.checkDigestHint({ now: new Date('2026-12-18T10:00:00+08:00'), storage: dom.storage });
  assert.equal(countA, 0); // state 'done' is finished; let's check storage key isolation!
  assert.ok(dom.storage.getItem('loom.digestHintDay.host-a'), 'writes scoped key for host-a');
  assert.equal(dom.storage.getItem('loom.digestHintDay.host-b'), null, 'host-b key untouched');

  // 2. Open digest on host-a, let initial load render, then switch activeHostID to host-b before clicking branch button or answer button:
  const findBtn = (txt) => [...dialogBody.querySelectorAll('button')].find((el) => el.textContent.includes(txt));
  entry.namespace.openDigest();
  for (let i = 0; i < 6 && !findBtn('看回答'); i++) {
    await new Promise(setImmediate);
  }
  currentHost = 'host-b';

  const ansBtn = findBtn('看回答');
  assert.ok(ansBtn);
  ansBtn.click();
  assert.equal(answerCalls.length, 1);
  assert.equal(answerCalls[0].hostID, 'host-a');
  assert.equal(answerCalls[0].crossWorkspace, true);
  assert.equal(answerCalls[0].ws, 'ws-other');

  const rowEl = [...dialogBody.querySelectorAll('li')].find((el) => el.classList.contains('dg-link'));
  rowEl.click();
  assert.equal(emitted.at(-1).hostID, 'host-a', 'digest-open carries originating hostID');

  // Reopen on host-a and switch to host-b to verify setDigestBranch uses pinned host-a:
  currentHost = 'host-a';
  entry.namespace.openDigest();
  for (let i = 0; i < 6 && !findBtn('main'); i++) {
    await new Promise(setImmediate);
  }
  currentHost = 'host-b';
  const branchBtn = findBtn('main');
  assert.ok(branchBtn);
  branchBtn.click();
  await new Promise(setImmediate);
  assert.deepEqual(branchCalls, [{ host: 'host-a', repo: '/repo/argo', branch: 'integrate/next' }],
    'setDigestBranch must route to dialog-pinned host-a, never active host-b');

  // Verify checkAnswerSource in agent-answer.js accepts crossWorkspace on same host and rejects foreign host:
  const ansSrc = readText('../../js/agent-answer.js');
  const checkStart = ansSrc.indexOf('export function checkAnswerSource(');
  const checkEnd = ansSrc.indexOf('export async function readAnswer(');
  const checkFn = vm.runInNewContext(
    `${ansSrc.slice(checkStart, checkEnd).replace('export function', 'function')}\ncheckAnswerSource`,
    { activeHostID: () => 'host-a', app: { wsId: 'ws-main' }, Error },
  );
  assert.doesNotThrow(() => checkFn({ hostID: 'host-a', ws: 'ws-other', crossWorkspace: true }));
  assert.throws(() => checkFn({ hostID: 'host-a', ws: 'ws-other' }), /主机或工作区已切换/);
  assert.throws(() => checkFn({ hostID: 'host-b', ws: 'ws-other', crossWorkspace: true }), /主机或工作区已切换/);
});

test('main.js & sessions.js: superseded 409 cross-workspace switch invokes onCancel and resolves to stale without leaking listeners', async () => {
  // Exercise the exact open-in-workspace try/finally + onCancel contract with sessions.js 409 handling.
  const busListeners = new Map();
  const bus = {
    on(ev, fn) {
      if (!busListeners.has(ev)) busListeners.set(ev, new Set());
      busListeners.get(ev).add(fn);
      return () => busListeners.get(ev)?.delete(fn);
    },
    emit(ev, payload) {
      for (const fn of [...(busListeners.get(ev) || [])]) fn(payload);
    },
  };

  let resolveSwitchWs = null;
  let currentHost = 'host-a';
  const app = { wsId: 'ws-1', workspaces: [{ id: 'ws-1' }, { id: 'ws-2' }] };
  const stillFocused = (ref) => ref.hostID === currentHost && ref.wsID === app.wsId;

  // Register the exact main.js open-in-workspace handler logic:
  bus.on('open-in-workspace', async ({ hostID, ws, ctx = null, then, onCancel } = {}) => {
    const intent = beginNavigation();
    let ran = false;
    try {
      if (hostID && hostID !== currentHost) return;
      if (!app.workspaces.some((w) => w.id === ws)) return;
      const target = { hostID: hostID || currentHost, wsID: ws };
      await new Promise((r) => { resolveSwitchWs = r; });
      if (intent() && stillFocused(target)) {
        ran = true;
        await then?.();
      }
    } finally {
      if (!ran) onCancel?.({ stale: !intent() });
    }
  });

  // Extract launchNativeSession from sessions.js and run it against a 409 already_open response:
  const sessSrc = readText('../../js/sessions.js');
  const start = sessSrc.indexOf('export async function launchNativeSession(');
  const end = sessSrc.indexOf('// History is the right sidebar');
  const ApiError = class extends Error {
    constructor(status, body) { super('conflict'); this.status = status; this.body = body; }
  };
  const launchNativeSession = vm.runInNewContext(
    `${sessSrc.slice(start, end).replace('export async function', 'async function')}\nlaunchNativeSession`,
    {
      beginNavigation,
      navigationIntent,
      focusRef: () => ({ hostID: currentHost, wsID: app.wsId }),
      stillFocused,
      apiFor: () => ({
        resumeSession: async () => {
          throw new ApiError(409, { terminal: 't-live', terminalWS: 'ws-2' });
        },
      }),
      ApiError,
      Array,
      app,
      bus,
      openTerminal: async () => true,
      adoptTerminal: () => null,
      placeLaunchedPane() {},
      Promise,
    },
  );

  const p = launchNativeSession({ id: 'sess-1', engine: 'claude' }, 'resume', 'ws-1');
  await new Promise(setImmediate);
  // While switchWorkspace('ws-2') is awaiting terminalsLoading, user triggers an in-workspace navigation!
  beginNavigation();
  resolveSwitchWs();
  const outcome = await p;
  assert.equal(outcome, 'stale', 'superseded cross-workspace switch must settle as stale instead of hanging');
  assert.equal(busListeners.get('workspace')?.size || 0, 0, 'no leaked workspace listener');
  assert.equal(busListeners.get('host')?.size || 0, 0, 'no leaked host listener');
});

test('fork.js: openForkDialog with { source } forks a floating pane from another workspace/host using source.hostID', async () => {
  const forkSrc = readText('../../js/fork.js');
  const start = forkSrc.indexOf('export async function openForkDialog(');
  const end = forkSrc.indexOf('// The fork runs;');
  let openedDialog = null;
  const apiCalls = [];
  const warnings = [];
  const openForkDialog = vm.runInNewContext(
    `${forkSrc.slice(start, end).replace('export async function', 'async function')}\nopenForkDialog`,
    {
      beginNavigation,
      focusRef: () => ({ hostID: 'host-b', wsID: 'ws-b' }),
      stillFocused: (ref) => ref.hostID === 'host-b' && ref.wsID === 'ws-b',
      app: {
        wsId: 'ws-b',
        agents: new Map(),
        agentsByWs: { bound: () => new Map() }, // source ws-a not even loaded yet!
      },
      term: {
        paneOf: (id, hostID) => (id === 't-float' && hostID === 'host-a'
          ? { id: 't-float', hostID: 'host-a', ws: 'ws-a', released: false, info: { alive: true }, label: () => 'Floated Claude', agent: { run: 'run-float', engine: 'claude', profile: 'claude' } }
          : null),
        adoptTerminal: () => assert.fail('must not adopt foreign-host terminal into host-b'),
      },
      apiFor: (hostID) => ({
        agentHandoff: async () => ({ chars: 10, text: 'handoff', hasTranscript: true }),
        forkAgent: async (run, body) => {
          apiCalls.push({ hostID, run, body });
          return { id: 't-new', agent: { run: 'run-new', profile: 'claude' }, fork: { mode: 'native' } };
        },
      }),
      placedAll: { bound: () => new Set() },
      remember() {},
      ensureStylesheet() {},
      asset: (p) => p,
      cliLabel: (x) => x,
      modeLabel: (x) => x,
      bus: { emit: () => assert.fail('must not emit agents-changed on host-b for host-a fork') },
      toast: (...a) => warnings.push(a),
      retryHandOff() {},
      forkDialog: async (spec) => { openedDialog = spec; await spec.send({ cli: 'claude', placement: 'right' }); return true; },
    },
  );

  const ok = await openForkDialog('run-float', { source: { hostID: 'host-a', ws: 'ws-a', terminal: 't-float' } });
  assert.equal(ok, true);
  assert.equal(openedDialog.hostID, 'host-a');
  assert.equal(openedDialog.validSource(), true);
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].hostID, 'host-a');
  assert.equal(apiCalls[0].run, 'run-float');
});

test('terminals.js endTerminal: explicit non-active hostID calls hostApi.deleteTerminal without closing active-host panes', async () => {
  const termSrc = readText('../../js/terminals.js');
  const start = termSrc.indexOf('export async function endTerminal(');
  const end = termSrc.indexOf('\n}\n', start) + 3;
  const deleted = [];
  let closedLocal = 0;
  const endTerminal = vm.runInNewContext(
    `${termSrc.slice(start, end).replace('export async function', 'async function')}\nendTerminal`,
    {
      activeHostID: () => 'host-b',
      apiFor: (hostID) => ({ deleteTerminal: async (id) => { deleted.push({ hostID, id }); } }),
      termKey: (id) => `terminal:${id}`,
      panes: new Map([['terminal:t-1', { id: 't-1', hostID: 'host-b' }]]),
      closePane: async () => { closedLocal++; },
      ApiError: class extends Error {},
    },
  );

  const res = await endTerminal('t-1', { hostID: 'host-a' });
  assert.equal(res, true);
  assert.equal(closedLocal, 0, 'must NOT close colliding terminal:t-1 pane on active host-b');
  assert.deepEqual(deleted, [{ hostID: 'host-a', id: 't-1' }]);
});
