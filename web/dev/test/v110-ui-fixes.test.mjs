// Regression coverage for v1.0.110 multi-host & lifecycle UI fixes:
// 1. config-transfer.js: pinned hostApi, host-switch abort/dismissal, and
//    resetting section choices (including BG58-01 executable sections) on machine switch.
// 2. board.js & board-model.js: host-pinned taskBoard/taskPreflight/mergeTask,
//    host-scoped mergeInto storage & preflightLines, and stillFocused review queue.
// 3. commit-links.js: host-pinned gitObjects, host-keyed probe cache, and
//    host/workspace guard before emitting commit-review.
// 4. worktreesetup.js: trial AbortController bound to modal onDispose + hostApi
//    passed to waitForSetup + post-await abort check.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import * as M from '../../js/config-transfer-model.js';
import * as B from '../../js/board-model.js';
import * as polling from '../../js/polling.js';
import * as time from '../../js/time-text.js';
import * as errors from '../../js/error-model.js';
import { findCommitTokens } from '../../js/linkage.js';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

const HOST_A = 'aaaaaaaa-0000-4000-8000-000000000001';
const HOST_B = 'bbbbbbbb-0000-4000-8000-000000000002';

test('board-model: rememberPreflight and preflightLines isolate identical family IDs across hosts', () => {
  const rowsA = [{ family: 'fam-shared', name: 'Worker A' }];
  const rowsB = [{ family: 'fam-shared', name: 'Worker B' }];
  B.rememberPreflight({
    supported: true,
    rows: [{ family: 'fam-shared', head: '1111', into: 'main', error: '', conflicts: ['a.go'] }],
    pairs: [],
  }, rowsA, HOST_A);
  B.rememberPreflight({
    supported: true,
    rows: [{ family: 'fam-shared', head: '2222', into: 'main', error: '', conflicts: [] }],
    pairs: [],
  }, rowsB, HOST_B);

  const linesA = B.preflightLines('fam-shared', HOST_A);
  const linesB = B.preflightLines('fam-shared', HOST_B);
  assert.equal(linesA.length, 1);
  assert.equal(linesA[0].tone, 'bad');
  assert.match(linesA[0].text, /a\.go/);
  assert.equal(linesB.length, 1);
  assert.equal(linesB[0].tone, 'ok');
  assert.match(linesB[0].text, /可以干净合并到 main/);
});

test('board.js: pins hostApi, scopes mergeInto per host, and guards taskBoardNext across host switches', async (t) => {
  const row = {
    family: 'fam-1', name: '切片一', latest: 'fam-1-r1', rounds: 1,
    state: 'done', outcome: 'reported_done', summary: 'ok', durationSec: 2,
    worktree: {
      repo: '/r', branch: 'feat/slice-1', base: 'main', baseCommit: 'base-1', commits: 1,
      total: { files: 1, added: 3, deleted: 0 },
      committed: { files: 1, added: 3, deleted: 0 },
      uncommitted: { files: 0, added: 0, deleted: 0 },
    },
  };
  const f = await teamFixture({ members: [], editor: true });
  f.context.document.head = new f.Element('head');
  const stored = new Map();
  f.context.localStorage = {
    getItem: (k) => stored.get(k) ?? null,
    setItem: (k, v) => stored.set(k, v),
    removeItem: (k) => stored.delete(k),
  };
  f.app.ws.roots = [{ path: '/r' }];
  f.app.wsId = 'ws-a';
  let currentHost = HOST_A;
  const calls = [];
  const opens = [];
  const toasts = [];
  const dialogs = [];
  const commands = new Map();
  const timers = new Map();

  let boardRows = [row];
  const apiByHost = (id) => ({
    taskBoard: async (run) => {
      calls.push({ host: id, op: 'taskBoard', run });
      return { rows: boardRows, unreadable: [] };
    },
    taskPreflight: async (run, into) => {
      calls.push({ host: id, op: 'taskPreflight', run, into });
      return { supported: true, rows: [{ family: 'fam-1', head: 'abcd', into: 'main', error: '', conflicts: [] }], pairs: [] };
    },
    mergeTask: async (taskId, target) => {
      calls.push({ host: id, op: 'mergeTask', taskId, target });
      return { branch: 'feat/slice-1', target, commit: 'deadbeef12345678' };
    },
  });

  const stillFocused = (ref) => currentHost === ref.hostID && f.app.wsId === ref.wsID;
  const dependencies = {
    './util.js': f.util,
    './api.js': { apiFor: (id) => apiByHost(id) },
    './host-client.js': { activeHostID: () => currentHost },
    './state.js': { app: f.app, hostFocused: (id) => currentHost === id, stillFocused },
    './host-storage.js': { storageSlot: (prefix, id) => `${prefix}.${id}` },
    './commands.js': { register: (id, cmd) => commands.set(id, cmd), shortcutOf: () => 'Ctrl+P' },
    './ui.js': {
      modal: (options) => new Promise((resolve) => {
        const ctl = { box: f.util.h('div'), close: resolve };
        options.init?.(ctl);
        dialogs.push({ ...options, close: (v) => { options.onDispose?.(); resolve(v); } });
        f.context.document.body.append(options.body);
      }),
      toast: (msg, tone) => toasts.push({ msg, tone }),
      toastError: (_p, e) => assert.fail(e.message),
    },
    './error-model.js': errors,
    './time-text.js': time,
    './agents.js': { teamHeaderExtras: [], contextOfRun: () => 'root:/r' },
    './team.js': { openTranscript() {} },
    './press.js': { deferRender: () => false },
    './images.js': { previewArtifact: async () => {} },
    './board-model.js': B,
    './polling.js': {
      createVisiblePoller: (options) => polling.createVisiblePoller({
        ...options,
        setTimer: (fn) => { const id = {}; timers.set(id, fn); return id; },
        clearTimer: (id) => timers.delete(id),
      }),
      bindPageVisibility: (p) => polling.bindPageVisibility(p, f.context.document),
    },
  };
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context: f.context });
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/board.js', import.meta.url), 'utf8'), {
    context: f.context,
    importModuleDynamically: async (name) => {
      assert.equal(name, './review.js');
      const rev = synthetic({ openReview: async (ctx, fields) => { opens.push({ ctx, ...fields }); return true; } });
      await rev.link(() => {});
      await rev.evaluate();
      return rev;
    },
  });
  await mod.link((name) => { assert.ok(dependencies[name], 'unexpected ' + name); return synthetic(dependencies[name]); });
  await mod.evaluate();

  await mod.namespace.openBoard({ run: 'lead-a', hostID: HOST_A, ws: 'ws-a' });
  t.after(async () => { for (const d of dialogs) d.close(null); await settle(); });

  // Switch activeHostID to HOST_B while HOST_A's board dialog is still open:
  // mergeTask must still go to HOST_A and write loom.board.mergeInto.<HOST_A>.
  currentHost = HOST_B;
  const boardBody = dialogs[0].body;
  const mergeBtn = boardBody.querySelectorAll('button').find((b) => b.textContent === '合并到…');
  assert.ok(mergeBtn);
  const mergeClick = f.dispatch(mergeBtn, 'click');
  await settle();
  const mergeModal = dialogs[1];
  const intoInput = mergeModal.body.querySelector('input');
  intoInput.value = '/r/worktrees/integrate-a';
  const confirmMerge = mergeModal.buttons.find((b) => b.primary);
  const res = await confirmMerge.onClick();
  mergeModal.close(res);
  await mergeClick;
  await settle();

  assert.ok(calls.some((c) => c.op === 'mergeTask' && c.host === HOST_A && c.target === '/r/worktrees/integrate-a'));
  assert.equal(calls.some((c) => c.host === HOST_B), false, 'no board request leaked to HOST_B');
  assert.deepEqual(JSON.parse(stored.get(`loom.board.mergeInto.${HOST_A}`)), { '/r': '/r/worktrees/integrate-a' });
  assert.equal(stored.get(`loom.board.mergeInto.${HOST_B}`) ?? null, null);

  // Queue two items on HOST_A, then switch to HOST_B before running taskBoardNext:
  // the second item must stay unconsumed until switching back to HOST_A.
  currentHost = HOST_A;
  const row2 = { ...row, family: 'fam-2', name: '切片二', latest: 'fam-2-r1', worktree: { ...row.worktree, branch: 'feat/slice-2' } };
  calls.length = 0;
  boardRows = [row, row2];
  await mod.namespace.openBoard({ run: 'lead-a2', hostID: HOST_A, ws: 'ws-a' });
  const body2 = dialogs.at(-1).body;
  const queueBtn = body2.querySelectorAll('button').find((b) => b.textContent.startsWith('依次打开改动'));
  await f.dispatch(queueBtn, 'click');
  await settle();
  assert.equal(opens.length, 1);
  assert.equal(opens[0].head, 'feat/slice-1');

  currentHost = HOST_B;
  const nextCmd = commands.get('taskBoardNext');
  assert.equal(nextCmd.enabled(), false);
  await nextCmd.run();
  assert.equal(opens.length, 1, 'host-switched taskBoardNext must not consume or open foreign item');

  currentHost = HOST_A;
  assert.equal(nextCmd.enabled(), true);
  await nextCmd.run();
  assert.equal(opens.length, 2);
  assert.equal(opens[1].head, 'feat/slice-2');
});

test('commit-links.js: caches per host, probes via apiFor(hostID), and blocks cross-host commit-review', async () => {
  let currentHost = HOST_A;
  const currentApp = { wsId: 'ws-shared' };
  const gitObjectCalls = [];
  const emitted = [];
  const toasts = [];
  const context = vm.createContext({ Date, Map, Set, Promise, Number });
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context });
  const deps = {
    './util.js': { bus: { emit: (ev, data) => emitted.push({ ev, data }) } },
    './api.js': {
      apiFor: (id) => ({
        gitObjects: async (payload) => {
          gitObjectCalls.push({ host: id, payload });
          if (id === HOST_A) {
            return { commits: [{ token: 'abcdef1234', sha: 'abcdef1234567890abcdef1234567890abcdef12', base: '0000', title: 'Host A commit', author: 'A', time: '' }] };
          }
          return { commits: [] };
        },
      }),
    },
    './host-client.js': {
      activeHostID: () => currentHost,
      normHostID: (x) => String(x || '').toLowerCase(),
      sameHostID: (a, b) => String(a || '').toLowerCase() === String(b || '').toLowerCase(),
    },
    './state.js': { app: currentApp },
    './ui.js': { contextMenu: () => ({}), toast: (msg, tone) => toasts.push({ msg, tone }) },
    './clipboard.js': { copyText() {} },
    './time-text.js': { whenText: () => '' },
    './linkage.js': { findCommitTokens },
  };
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/commit-links.js', import.meta.url), 'utf8'), { context });
  await mod.link((name) => { assert.ok(deps[name], 'unexpected ' + name); return synthetic(deps[name]); });
  await mod.evaluate();

  const resA = await mod.namespace.probeCommits({ hostID: HOST_A, ws: 'ws-shared', dir: '/repo' }, ['abcdef1234']);
  const resB = await mod.namespace.probeCommits({ hostID: HOST_B, ws: 'ws-shared', dir: '/repo' }, ['abcdef1234']);
  assert.equal(resA.has('abcdef1234'), true, 'Host A confirmed commit');
  assert.equal(resB.has('abcdef1234'), false, 'Host B with identical ws/dir must not reuse Host A cache');
  assert.deepEqual(gitObjectCalls.map((c) => c.host), [HOST_A, HOST_B]);

  const commit = resA.get('abcdef1234');
  let left = 0;
  const items = mod.namespace.commitMenuItems(commit, { hostID: HOST_A, ws: 'ws-shared', dir: '/repo', ctx: 'root:/repo', leave: () => { left++; } });
  const reviewItem = items.find((it) => it.label === '审阅这个提交');
  assert.ok(reviewItem);

  // Switch activeHostID to HOST_B before clicking: must block and NOT call leave() or emit commit-review.
  currentHost = HOST_B;
  reviewItem.onClick();
  assert.equal(left, 0);
  assert.equal(emitted.length, 0);
  assert.equal(toasts.length, 1);

  // Switch back to HOST_A: now review proceeds cleanly.
  currentHost = HOST_A;
  reviewItem.onClick();
  assert.equal(left, 1);
  assert.equal(emitted.length, 1);
});

test('config-transfer.js: resets BG58-01 executable choices on machine switch and closes dialog on host switch', async (t) => {
  const f = await teamFixture({ members: [], editor: true });
  f.context.document.head = new f.Element('head');
  let currentHost = HOST_A;
  let pickedFile = null;
  const previewCalls = [];
  const importCalls = [];
  const dialogs = [];

  const filePayload = M.buildFile({
    page: { settings: { termFont: 15 }, agentRecent: [] },
    machines: [
      { name: 'SafeMachine', host: 'safe-1', current: true, sections: { worktreeSetup: { a: 1 } } },
      { name: 'ExecMachine', host: 'exec-1', sections: { worktreeSetup: { b: 1 } } },
    ],
    now: new Date(0),
  });

  const apiByHost = (id) => ({
    health: async () => ({ host: 'safe-1' }),
    configPreview: async (machine) => {
      previewCalls.push({ host: id, machine: machine.name });
      if (machine.name === 'SafeMachine') {
        // Non-executable worktreeSetup (copy only, no runs -> defaultOn === true)
        return { sections: [{ id: 'worktreeSetup', label: '工作树初始化', token: 'tok-safe', items: [{ key: '/r1', label: 'r1', status: 'new' }] }] };
      }
      // Executable worktreeSetup (has runs -> BG58-01 requires defaultOn === false!)
      return { sections: [{ id: 'worktreeSetup', label: '工作树初始化', token: 'tok-exec', items: [{ key: '/r2', label: 'r2', status: 'new', runs: [{ label: '初始化脚本', text: 'rm -rf /tmp/x' }] }] }] };
    },
    configImport: async (payload) => {
      importCalls.push({ host: id, payload });
      return { results: [], backup: '/tmp/bak' };
    },
    configExport: async () => ({ host: 'safe-1', sections: {} }),
  });

  const origCreateElement = f.context.document.createElement.bind(f.context.document);
  f.context.document.createElement = (tag) => {
    const el = origCreateElement(tag);
    if (tag === 'input') {
      el.click = () => {
        if ((el.type === 'file' || el.getAttribute?.('type') === 'file') && pickedFile) {
          el.files = [pickedFile];
          f.dispatch(el, 'change');
        }
      };
    }
    return el;
  };

  const deps = {
    './time-text.js': time,
    './util.js': f.util,
    './state.js': { app: { settings: { termFont: 14 } }, saveSettings() {} },
    './api.js': { apiFor: (id) => apiByHost(id) },
    './host-client.js': { activeHostID: () => currentHost },
    './host-storage.js': { storageSlot: (prefix, id) => `${prefix}.${id}` },
    './ui.js': {
      modal: (options) => new Promise((resolve) => {
        const ctl = { box: f.util.h('div'), close: resolve };
        options.init?.(ctl);
        dialogs.push({ ...options, close: resolve });
        f.context.document.body.append(options.body);
      }),
      toast() {},
      toastError: (_p, e) => assert.fail(e.message),
    },
    './bridge.js': { inNativeShell: () => false, post: () => false, shellHas: () => false, shellUpgradeToast: () => '', SHELL_CAP: {} },
    './config-transfer-model.js': M,
    './settings.js': { closeSettings() {}, openSettings() {}, settingsOpen: () => false },
  };
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context: f.context });
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/config-transfer.js', import.meta.url), 'utf8'), { context: f.context });
  await mod.link((name) => { assert.ok(deps[name], 'unexpected ' + name); return synthetic(deps[name]); });
  await mod.evaluate();

  const footer = mod.namespace.configTransferFooter();
  const importBtn = footer.querySelectorAll('button').find((b) => b.textContent === '导入配置…');
  pickedFile = { name: 'argo-config.json', text: async () => JSON.stringify(filePayload) };

  const dialogDone = f.dispatch(importBtn, 'click');
  await settle();
  await settle();
  assert.equal(dialogs.length, 1);
  const dlg = dialogs[0];
  t.after(() => dlg.close(null));

  // Initially SafeMachine is selected: worktreeSetup has no runs, so checkbox starts checked.
  const wtCheckboxBefore = dlg.body.querySelectorAll('input').find((el) => el.getAttribute('id') === 'ct-sec-worktreeSetup');
  assert.equal(wtCheckboxBefore.checked, true);

  // Switch source machine to ExecMachine (which has executable runs):
  // choices must reset so BG58-01 starts unchecked!
  const sourceSelect = dlg.body.querySelectorAll('select').find((el) => el.classList.contains('ct-source'));
  sourceSelect.value = '1';
  await f.dispatch(sourceSelect, 'change');
  await settle();

  const wtCheckboxAfter = dlg.body.querySelectorAll('input').find((el) => el.getAttribute('id') === 'ct-sec-worktreeSetup');
  assert.equal(wtCheckboxAfter.checked, false, 'BG58-01: executable section on newly selected machine must start unchecked');
  assert.equal(dlg.body.querySelector('.ct-exec-box').children.length, 0);

  // Switching host emits bus 'host' and closes the dialog automatically without importing into HOST_B.
  currentHost = HOST_B;
  f.util.bus.emit('host', HOST_B);
  await dialogDone;
  assert.equal(importCalls.length, 0);
});

test('worktreesetup.js: waitForSetup stops immediately on abort without post-await onUpdate, and modal dispose aborts trial', async (t) => {
  const f = await teamFixture({ members: [], editor: true });
  f.context.document.head = new f.Element('head');
  let statusCalls = 0;
  let resolvePoll = null;
  const updates = [];
  const hostApi = {
    worktreeSetup: async () => ({
      supported: true, repo: '/repo', portBase: 20000,
      config: { copy: [], init: 'make setup', timeoutSeconds: 60 },
    }),
    saveWorktreeSetup: async () => ({}),
    runWorktreeSetup: async () => ({}),
    worktreeSetupStatus: () => {
      statusCalls++;
      return new Promise((r) => { resolvePoll = r; });
    },
  };
  const dialogs = [];
  const toasts = [];
  const deps = {
    './util.js': f.util,
    './api.js': { apiFor: () => hostApi },
    './host-client.js': { activeHostID: () => HOST_A },
    './state.js': { app: { ws: {}, ui: { ctx: '' } } },
    './commands.js': { register() {} },
    './ui.js': {
      modal: (options) => new Promise((resolve) => {
        dialogs.push({ ...options, dispose: () => { options.onDispose?.(); resolve(null); } });
      }),
      toast: (msg) => toasts.push(msg),
      toastError: (_p, e) => assert.fail(e.message),
    },
    './error-detail.js': { showError() {} },
    './contexts.js': { contextRoots: () => ['/repo', '/repo/wt1'] },
    './worktreesetup-model.js': await import('../../js/worktreesetup-model.js'),
    './sparse-model.js': await import('../../js/sparse-model.js'),
  };
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context: f.context });
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/worktreesetup.js', import.meta.url), 'utf8'), { context: f.context });
  await mod.link((name) => { assert.ok(deps[name], 'unexpected ' + name); return synthetic(deps[name]); });
  await mod.evaluate();

  // Direct waitForSetup abort while poll is in flight:
  const ctl = new AbortController();
  const waitP = mod.namespace.waitForSetup('/repo/wt1', {
    hostApi, signal: ctl.signal, interval: 60000,
    onUpdate: (s) => updates.push(s),
  });
  await settle();
  assert.equal(statusCalls, 1);
  ctl.abort();
  resolvePoll({ state: 'running', logTail: 'step 1' });
  const res = await waitP;
  assert.equal(res, null);
  assert.equal(updates.length, 0, 'aborted in-flight poll must not invoke onUpdate');

  // Modal trial run aborts cleanly when modal is disposed:
  const openP = mod.namespace.openWorktreeSetup('/repo', { worktree: '/repo/wt1' });
  await settle();
  assert.equal(dialogs.length, 1);
  const trialBtn = dialogs[0].body.querySelector('.wt-trial').querySelector('button');
  const clickP = f.dispatch(trialBtn, 'click');
  await settle();
  assert.equal(statusCalls, 2);
  toasts.length = 0; // clear '工作树初始化设置已保存'
  dialogs[0].dispose();
  resolvePoll({ state: 'succeeded', logTail: 'done' });
  await clickP;
  await openP;
  assert.equal(toasts.length, 0, 'disposed dialog trial must not emit late completion toast');
});
