import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { overlayPage } from './support/overlay-page.mjs';
import { HostScopedMap } from '../../js/host-client.js';
import * as quickModel from '../../js/quickcommands-model.js';
import { extractVars } from '../../js/recipe-model.js';
import { taskBrief, briefPrompt } from '../../js/taskflow-model.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const code = source => source.replace(/^import [^;]+;\n/gm, '').replace(/^export /gm, '');
const flush = () => new Promise(setImmediate);
function gate() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}
const command = (extra = {}) => ({ id: 'saved', name: '同名命令', kind: 'shell', command: 'fixture-old', target: 'current', cwd: { kind: 'project' }, ...extra });
const button = (p, label) => p.document.querySelectorAll('[role^="menuitem"]').find(el => el.dataset.itemLabel === label);

async function page(cached = command()) {
  const p = await overlayPage();
  p.document.head = p.document.createElement('head');
  p.document.prepend(p.document.head);
  Object.assign(p.app.ws, { path: '/repo', roots: [{ path: '/repo', name: 'repo' }] });
  p.app.projects = [{ id: 'p1', path: '/repo' }];
  p.app.settings = {}; p.app.profiles = []; p.app.git = new Map();
  const writes = [], launches = [], menus = [], warnings = [], order = [];
  const profiles = gate(), hints = gate(), fresh = gate();
  const pane = { id: 'fixture-terminal', kind: 'terminal', info: { alive: true, cwd: '/repo' } };
  const providers = [], snapshots = [];
  let primed = false, hintChanged;
  const noop = () => {};
  const term = {
    addMenuSnapshots: snapshots, addMenuProviders: providers, setBlockRerun: noop,
    allPanes: () => [], focusedPane: () => pane, paneOf: () => pane,
    quickSend: async (id, data, submit) => { writes.push({ id, data, submit }); return { ok: true }; },
    newAgent: async (cli, cwd, opts) => { launches.push({ cli, cwd, prompt: opts.prompt }); return { id: 'fixture-agent' }; },
    focusTerminal: noop,
  };
  const api = {
    quickCommands: async () => {
      if (!primed) { primed = true; return { global: [cached], project: [] }; }
      order.push('commands-request');
      return fresh.promise;
    },
    launchHints: () => hints.promise.then(view => { order.push('hints'); return view; }),
  };
  Object.assign(p.context, {
    ...p.util, app: p.app, term, M: quickModel, HostScopedMap, extractVars, taskBrief, briefPrompt,
    activeHostID: () => p.app.hostID, hostIdentity: () => p.app.hostID, hostFocused: host => host === p.app.hostID,
    // Mirror state.js: a focus ref is the (host, workspace) pair captured at
    // selection time; stillFocused answers only while that pair stays current.
    focusRef: () => ({ hostID: p.app.hostID, wsID: p.app.wsId }),
    stillFocused: ref => !!ref && ref.hostID === p.app.hostID && ref.wsID === p.app.wsId,
    apiFor: () => api, api: {}, writesPaused: () => false, LINK_WAIT_MS: 20000, newAttemptID: () => 'fixture-attempt',
    register: noop, cur: () => p.app.ui.ctx, defaultRoot: () => '/repo', contextRoots: () => ['/repo'],
    contextMenu: (...args) => {
      const menu = p.ui.contextMenu(...args), setItems = menu._setItems;
      menu.updates = 0;
      menu._setItems = items => { menu.updates++; setItems(items); };
      menus.push(menu); return menu;
    },
    closeMenu: p.ui.closeMenu, modal: p.ui.modal, toast: p.ui.toast,
    confirmDialog: p.ui.confirmDialog, asset: p.util.asset,
    cachedProfiles: () => [], refreshProfiles: () => profiles.promise.then(list => { order.push('profiles'); return list; }),
    groupProfiles: () => [], RECENT_CLIS: () => 'fixture-recent', PANE_TYPES: new Map(),
    addMenuSnapshots: snapshots, addMenuProviders: providers, taskRepos: () => [],
    codexRulesOf: new HostScopedMap(() => p.app.hostID), checkCodexRules: (_ws, _root, changed) => { hintChanged = changed; },
    checkoutNote: () => '', launchBudget: null, shortcutOf: () => '',
    console: { ...console, warn: (...args) => warnings.push(args.map(String)) },
  });
  // Full production quickcommands module (imports injected above) registers
  // the real snapshots/providers. Only external effects are memory sinks.
  vm.runInContext(code(read('quickcommands.js')), p.context, { filename: 'quickcommands.js' });
  const terminals = read('terminals.js');
  const start = terminals.indexOf('export async function openAddMenu(');
  const end = terminals.indexOf('\nexport const closeAddMenu', start);
  assert.ok(start >= 0 && end > start);
  vm.runInContext(code(terminals.slice(start, end)), p.context, { filename: 'terminals-openAddMenu.js' });
  await vm.runInContext("loadMessageCommands('p1')", p.context); // warm the real cache
  await p.context.openAddMenu(p.terminal);
  return Object.assign(p, {
    writes, launches, menus, warnings, order, profiles, hints, fresh,
    noChange: () => hintChanged(),
    async settleCatalogs() { profiles.resolve([]); hints.resolve({}); await flush(); },
    async settleCommands(item) { fresh.resolve({ global: [item], project: [] }); await flush(); },
    click(label) {
      const row = button(p, label); assert.ok(row, label);
      p.dispatch(row, 'pointerdown');
      // fillMenuItem uses the DOM onclick property; the shared fake DOM's
      // dispatch models addEventListener, so invoke that actual handler.
      row.onclick();
    },
  });
}

test('same-label shell refresh updates the actual menu callback without moving focus', async () => {
  const p = await page();
  await p.settleCatalogs();
  const menu = p.menus[0], selected = button(p, '同名命令');
  selected.focus(); p.dispatch(selected, 'pointerdown');
  const before = menu.updates;
  await p.settleCommands(command({ command: 'fixture-new' }));
  const after = menu.updates;
  const identityKept = button(p, '同名命令') === selected;
  const focusKept = p.document.activeElement === selected;
  const title = selected.title;
  p.noChange(); p.noChange();
  const unchangedUpdates = menu.updates;
  p.click('同名命令'); await flush();
  console.log('raw1', JSON.stringify({ order: p.order, before, after, unchangedUpdates, identityKept, focusKept, title, writes: p.writes }));
  assert.equal(p.writes.length, 1);
  assert.equal(p.writes[0].data, 'fixture-new\r', 'fresh command must replace the cached closure');
  assert.equal(title, 'fixture-new');
  assert.equal(identityKept, true);
  assert.equal(focusKept, true);
  assert.equal(after, before + 1);
  assert.equal(unchangedUpdates, after, 'unchanged hint refreshes keep the existing no-op');
});

test('same-label agent refresh replaces an opening prompt even when every visible field is equal', async () => {
  const cached = command({ kind: 'agent', cli: 'fixture-cli', prompt: 'old opening' });
  const p = await page(cached);
  await p.settleCatalogs();
  const selected = button(p, '同名命令');
  const title = selected.title, text = selected.textContent;
  await p.settleCommands({ ...cached, prompt: 'new opening' });
  p.click('同名命令'); await flush();
  console.log('callback-only', JSON.stringify({ launches: p.launches, visibleEqual: title === selected.title && text === selected.textContent }));
  assert.equal(p.launches.length, 1);
  assert.equal(p.launches[0].prompt, 'new opening');
  assert.equal(selected.title, title);
  assert.equal(selected.textContent, text);
});

test('failed provider keeps the cached menu usable and unchanged refreshes do not redraw it', async () => {
  const p = await page();
  await p.settleCatalogs();
  const menu = p.menus[0], before = menu.updates;
  p.fresh.reject(new Error('fixture read refused'));
  await flush();
  p.noChange();
  assert.equal(menu.updates, before);
  assert.equal(p.warnings.length, 1);
  p.click('同名命令'); await flush();
  assert.equal(p.writes[0].data, 'fixture-old\r');
});

test('a closed menu stays retired when its provider answers', async () => {
  const p = await page();
  await p.settleCatalogs();
  const menu = p.menus[0], before = menu.updates;
  p.ui.closeMenu(); // host/workspace navigation already uses this production path
  await p.settleCommands(command({ command: 'fixture-new' }));
  assert.equal(menu.isConnected, false);
  assert.equal(menu.updates, before);
  assert.equal(p.ui.menuOpen(), false);
  assert.equal(p.writes.length, 0);
  assert.equal(p.launches.length, 0);
});
