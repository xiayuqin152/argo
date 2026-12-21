// Regression tests for Stage 16 (v1.0.122) Web UI fixes:
// 1. config-transfer.js: host-scoped loom.agent.recent.<hostID> in export, preview, backup, and import.
// 2. config-transfer.js: runImport applies only imported setting keys without clobbering transientSettings
//    or failing agentRecent-only imports when loom.settings is unreadable.
// 3. skills.js: updateProfiles matches (p.skillCLI || p.engine) === cli.value for Gemini CLI profiles.
// 4. broadcast.js, terminal-broadcast.js, terminals.js: plainShell excludes floating panes and
//    claimOnActivity clears stale wanted grid for zoomed-out active broadcast targets.
// 5. terminals.js: settleWorkspace, splitDivider, and equalizeTab rebind live post-reconcile tabs/splits.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import * as M from '../../js/config-transfer-model.js';
import * as time from '../../js/time-text.js';
import { plainShell, selectBroadcastTargets } from '../../js/broadcast.js';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');
const HOST_A = 'aaaaaaaa-0000-4000-8000-000000000001';
const HOST_B = 'bbbbbbbb-0000-4000-8000-000000000002';

test('config-transfer.js: scopes loom.agent.recent per host and preserves transient/unchanged settings on import', async (t) => {
  const f = await teamFixture({ members: [], editor: true });
  f.context.document.head = new f.Element('head');
  const rawStore = new Map([
    [`loom.agent.recent.${HOST_A}`, ['claude']],
    [`loom.agent.recent.${HOST_B}`, ['codex']],
  ]);
  let settingsUnreadable = false;
  const customStore = {
    get: (k, fb) => (rawStore.has(k) ? structuredClone(rawStore.get(k)) : fb),
    set: (k, v) => { rawStore.set(k, structuredClone(v)); return true; },
    unreadable: (k) => k === 'loom.settings' && settingsUnreadable,
  };

  let currentHost = HOST_A;
  let pickedFile = null;
  let savedCount = 0;
  const assignedKeys = [];
  const transientValues = new Map([['checkpointAuto', true]]);
  const backingSettings = { termFont: 14, termScrollback: 5000, checkpointAuto: true };
  const settingsProxy = new Proxy(backingSettings, {
    get(target, prop) { return target[prop]; },
    set(target, prop, value) {
      assignedKeys.push(String(prop));
      transientValues.delete(String(prop));
      target[prop] = value;
      return true;
    },
  });

  const importCalls = [];
  const downloads = [];
  const dialogs = [];
  f.context.Blob = Blob;
  f.context.URL = {
    createObjectURL: (blob) => { downloads.push(blob); return 'blob:cfg'; },
    revokeObjectURL() {},
  };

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

  const apiByHost = (id) => ({
    health: async () => ({ host: 'HostA' }),
    configExport: async () => ({ host: 'HostA', sections: {} }),
    configPreview: async () => ({ sections: [] }),
    configImport: async (payload) => { importCalls.push({ host: id, payload }); return { results: [], backup: '/tmp/bak.json' }; },
  });

  const deps = {
    './time-text.js': time,
    './util.js': { ...f.util, store: customStore },
    './state.js': { app: { settings: settingsProxy }, saveSettings() { savedCount++; } },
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
  const [exportBtn, importBtn] = footer.querySelectorAll('button');

  // 1. Export reads loom.agent.recent.<HOST_A>, not unscoped loom.agent.recent.
  await f.dispatch(exportBtn, 'click');
  await settle();
  assert.equal(downloads.length, 1);
  const exported = JSON.parse(await downloads[0].text());
  assert.deepEqual(exported.page.agentRecent, ['claude']);
  assert.equal(rawStore.has('loom.agent.recent'), false);

  // 2. Import changing only termFont assigns ONLY termFont on app.settings (preserving transient checkpointAuto)
  //    and writes agentRecent under loom.agent.recent.<HOST_A> when overwrite=true.
  const importDoc = M.buildFile({
    page: { settings: { termFont: 16, termScrollback: 5000 }, agentRecent: ['claude', 'gemini'] },
    macHosts: null,
    machines: [{ name: 'HostA', current: true, host: 'HostA', sections: {} }],
  });
  pickedFile = { name: 'import.json', text: async () => JSON.stringify(importDoc) };
  const dlgPromise = f.dispatch(importBtn, 'click');
  await settle();
  await settle();
  const dlg = dialogs.at(-1);
  t.after(() => dlg.close(null));
  const overSel = dlg.body.querySelectorAll('select').find((el) => el.classList.contains('ct-over'));
  overSel.value = 'overwrite';
  await f.dispatch(overSel, 'change');
  const confirmBtn = dlg.buttons.find((b) => b.primary);
  assert.equal(await confirmBtn.onClick({ close: dlg.close }), true);
  dlg.close(true);
  await dlgPromise;

  assert.deepEqual(assignedKeys, ['termFont'], 'only actually imported setting keys touch trackedSettings proxy');
  assert.equal(transientValues.get('checkpointAuto'), true, 'transient host-owned setting stays protected');
  assert.equal(savedCount, 1);
  assert.deepEqual(rawStore.get(`loom.agent.recent.${HOST_A}`), ['claude', 'gemini']);
  assert.deepEqual(rawStore.get(`loom.agent.recent.${HOST_B}`), ['codex'], 'other host agentRecent untouched');
  assert.equal(rawStore.has('loom.agent.recent'), false, 'unscoped loom.agent.recent never written');
  assert.ok(`loom.agent.recent.${HOST_A}` in importCalls[0].payload.page, 'server backup carries host-scoped key');

  // 3. Importing ONLY agentRecent succeeds even when loom.settings is marked unreadable.
  settingsUnreadable = true;
  rawStore.delete(`loom.agent.recent.${HOST_A}`);
  const recentOnlyDoc = M.buildFile({
    page: { settings: {}, agentRecent: ['codex'] },
    macHosts: null,
    machines: [{ name: 'HostA', current: true, host: 'HostA', sections: {} }],
  });
  pickedFile = { name: 'recent-only.json', text: async () => JSON.stringify(recentOnlyDoc) };
  const dlg2Promise = f.dispatch(importBtn, 'click');
  await settle();
  await settle();
  const dlg2 = dialogs.at(-1);
  assert.equal(await dlg2.buttons.find((b) => b.primary).onClick({ close: dlg2.close }), true);
  dlg2.close(true);
  await dlg2Promise;
  assert.deepEqual(rawStore.get(`loom.agent.recent.${HOST_A}`), ['codex'], 'agentRecent-only import succeeds despite unreadable loom.settings');
  assert.equal(savedCount, 1, 'saveSettings not called when no settings keys were imported');
});

test('skills.js, broadcast.js & terminals.js: Gemini skillCLI filter, floating broadcast exclusion, and live split rebinding', () => {
  const skillsSrc = readText('../../js/skills.js');
  assert.match(skillsSrc, /\(p\.skillCLI \|\| p\.engine\) === cli\.value/);

  // Floating panes are excluded from plainShell and createBroadcastController.
  assert.equal(plainShell({ key: 'terminal:1', kind: 'terminal', alive: true, agent: false, agentCli: false, floating: false }), true);
  assert.equal(plainShell({ key: 'terminal:2', kind: 'terminal', alive: true, agent: false, agentCli: false, floating: true }), false);
  const targets = selectBroadcastTargets([
    { key: 'terminal:1', kind: 'terminal', alive: true, agent: false, agentCli: false, floating: false },
    { key: 'terminal:2', kind: 'terminal', alive: true, agent: false, agentCli: false, floating: true },
    { key: 'terminal:3', kind: 'terminal', alive: true, agent: false, agentCli: false, floating: false },
  ], 'terminal:1');
  assert.deepEqual(targets.map((t) => t.key), ['terminal:3']);

  const bcastSrc = readText('../../js/terminal-broadcast.js');
  assert.match(bcastSrc, /isFloating = \(\) => false/);
  assert.match(bcastSrc, /floating: !!isFloating\(p\)/);

  const termSrc = readText('../../js/terminals.js');
  assert.match(termSrc, /isActiveBroadcastTarget\(\)/);
  assert.match(termSrc, /\(this\.isOnScreen\(\) \|\| this\.isActiveBroadcastTarget\?\.\(\)\)/);
  assert.match(termSrc, /ondblclick: \(e\) => equalizeTab\(e\?\.currentTarget\?\.closest\?\.\('\.term-tabview'\)\?\._tab \|\| tab\)/);
  assert.match(termSrc, /const live = typeof ctxUi === 'function' \? ctxUi\(ctx\)\?\.tabs\?\.find\(\(t\) => t\.id === tab\.id\) : tab;/);
  assert.match(termSrc, /!syncMountedSplit\(tab, tab\.tree, el\._treeRoot\)/);
});
