import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/quick-open-dom.mjs';
import { HostScopedMap as ScopedMap } from '../../js/host-client.js';

// Real overlay, dispatcher, IME and focus modules; APIs and terminal writes
// stay in memory. Reuses the original eight scout scenarios.
const web = fileURLToPath(new URL('../../js/', import.meta.url));
const settle = () => new Promise(resolve => setTimeout(resolve, 0));
function gate() {
  let release, enter;
  const promise = new Promise(resolve => { release = resolve; });
  const entered = new Promise(resolve => { enter = resolve; });
  return { promise, entered, release, enter };
}

async function page({ commandsList = null, profileGate = null } = {}) {
  const dom = createDOM();
  dom.document.head = dom.document.createElement('head');
  dom.document.prepend(dom.document.head);
  dom.window.localStorage = dom.storage;
  const writes = [], ran = [], errors = [], saved = [], profileReads = [];
  const scope = { hostID: 'self', wsID: 'w1' };
  const app = {
    ws: { id: 'w1', name: '工作区甲', projectId: 'p1', path: '/fixture', hostID: 'self' }, wsId: 'w1',
    ui: { ctx: 'root:/fixture' }, settings: {}, profiles: [],
    projects: [{ id: 'p1', name: 'Fixture', path: '/fixture' }],
    workspaces: [], agentsByWs: new Map(),
  };
  const terminal = dom.document.createElement('textarea');
  terminal.setAttribute('aria-label', 'fixture terminal');
  dom.document.body.append(terminal);
  const terminalDestination = dom.document.createElement('textarea');
  terminalDestination.setAttribute('aria-label', 'terminal action destination');
  dom.document.body.append(terminalDestination);
  terminal.focus();
  const pane = { id: 'terminal-fixture', kind: 'terminal', info: { alive: true, cwd: '/fixture' }, agent: null, hostID: 'self', card: () => null };
  let currentPane = pane, currentHost = 'self', messagePane = null, readGate = null, floatingUnderlying = null;
  const panes = new ScopedMap(() => currentHost, [[pane.id, pane]]), reads = [];
  const launches = [], creations = [], deliveries = [], dispatches = [];
  const imports = new Map(), catalogs = new Map();
  let terminalGate = null, writeGate = null, deliveryResult = { ok: true }, sendResult = { ok: true };
  const hostNames = { self: '本地', 'host-a': '甲研发主机完整名称', 'host-b': '乙研发主机完整名称' };
  const focusModel = () => floatingUnderlying && !dom.document.activeElement?.closest?.('.floating-terminal') ? floatingUnderlying : currentPane;
  const noop = () => {};
  class HostScopedMap extends ScopedMap { constructor() { super(() => currentHost); } }
  const items = commandsList || ['A', 'B', 'C'].map(id => ({
    id, name: '命令' + id, kind: 'shell', command: 'fixture-' + id,
    appendEnter: true, target: 'current', cwd: { kind: 'project' },
  }));
  const stub = {
    'clis.js': { cliIcon: () => null },
    'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop },
    'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'time-text.js': Object.fromEntries(['whenText', 'relText', 'waitText', 'fullText', 'overnight'].map(k => [k, String])),
    'profiles-cache.js': { refreshProfiles: () => { profileReads.push({ ...scope }); return profileGate ? profileGate.promise : Promise.resolve([]); } },
    'state.js': { app, hostIdentity: () => scope.hostID,
      focusRef: () => ({ hostID: scope.hostID, wsID: app.wsId }),
      stillFocused: ref => !!ref && ref.hostID === scope.hostID && ref.wsID === app.wsId },
    'host-client.js': { activeHostID: () => currentHost, HostScopedMap },
    'hosts.js': { hostView: id => ({ id, name: hostNames[id] || '远程主机', kind: id === 'self' ? 'local' : 'remote' }) },
    'api.js': { api: {}, apiFor: hostID => ({
      quickCommands: async () => {
        reads.push(hostID);
        const view = catalogs.get(hostID) || { global: items, project: [] };
        if (readGate) await readGate;
        return view;
      },
      createQuickCommand: async (body) => { saved.push({ hostID, body }); return { id: 'created-' + saved.length, ...body }; },
    }), writesPaused: () => false, failureDetails: () => [] },
    'error-detail.js': { errorView: noop, showError: noop },
    'error-model.js': { copyText: String },
    'disk-banner-model.js': { isDiskCode: () => false },
    'draft.js': { trackFields: () => ({ dirty: () => false, changes: () => [] }), drafted: () => null, keepDraft: noop, dropDraft: noop },
    'bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    'settings.js': { settingCommands: () => [] },
    'whats-new.js': { newDot: () => null },
    'sidebar.js': { currentTree: () => [], agentTerminals: () => [] },
    'terminals.js': {
      addMenuSnapshots: [], addMenuProviders: [], setBlockRerun: noop,
      allPanes: () => [], focusedPane: focusModel, paneOf: (id, hostID = currentHost) => panes.bound(hostID).get(id) || null,
      targetTerminal: () => messagePane,
      quickSend: async (id, data, submit, opts = {}) => {
        dispatches.push({ id, opts });
        if (writeGate) { writeGate.enter(); await writeGate.promise; }
        if (opts.valid && !opts.valid()) return { ok: false, notSent: true, cancelled: true };
        writes.push({ id, data, submit, host: opts.hostID || currentHost, ws: app.wsId, paneHost: currentPane?.hostID });
        return sendResult;
      },
      writeTo: async (id, data, hostID = currentHost, valid = () => true) => {
        dispatches.push({ id, opts: { hostID, valid } });
        if (writeGate) { writeGate.enter(); await writeGate.promise; }
        if (!valid()) return false;
        writes.push({ id, data, host: hostID, ws: app.wsId });
        return true;
      },
      newAgent: async (cli, cwd, opts) => {
        launches.push({ cli, cwd, opts, host: currentHost, ws: app.wsId, ctx: app.ui.ctx });
        return { id: 'fixture-new-agent' };
      },
      newTerminal: async cwd => {
        const focus = { host: currentHost, ws: app.wsId, ctx: app.ui.ctx };
        creations.push({ cwd, ...focus });
        if (terminalGate) { terminalGate.enter(); await terminalGate.promise; }
        // The real newTerminal binds its request to host/workspace, and drops
        // a reply after either changed. Context is deliberately not in that check.
        if (focus.host !== currentHost || focus.ws !== app.wsId) return false;
        const info = { id: 'fixture-new-terminal', alive: true, cwd };
        panes.set(info.id, { id: info.id, kind: 'terminal', hostID: currentHost, ctx: focus.ctx, info });
        return info;
      },
      focusTerminal: () => terminalDestination.focus(),
      statusEl: noop, floatingTerminalState: () => null, recentTerminals: () => [], currentTerminalId: () => currentPane?.id || null,
    },
    'contexts.js': { CTX_MRU_KEY: 'fixture-mru', switcherContexts: () => [], searchContexts: () => [], rankSwitcher: () => [], switcherKey: noop, contextLabel: noop, contextRoots: () => [app.ws.path] },
    'command-meta.js': { KEYWORDS: {}, whyText: () => '', matchEntry: (q, title, _words, id) => !q || title.includes(q) || id.includes(q) ? { score: 1, pos: [] } : null },
    'switcher-agents.js': { recentTerminalRows: () => [] },
    'press.js': { deferRender: () => false },
    'host-storage.js': { activeSlot: v => v },
    'link.js': { LINK_WAIT_MS: 20000, newAttemptID: () => 'fixture-attempt' },
    'code-context.js': { currentEditorRef: () => null },
    'delivery.js': { deliver: async opts => { deliveries.push(opts); return deliveryResult; } },
    'taskflow-model.js': { taskBrief: () => null, briefPrompt: (_brief, text) => text },
    'agentstate.js': { uiStatus: card => card?.state || 'idle' },
    'multisend-model.js': { loadHistory: () => ({}), historyKey: () => 'fixture-history', messageSuggestions: () => [], messageDraft: text => ({ text }) },
  };
  const context = vm.createContext({
    ...dom, console: { ...console, warn: (...args) => errors.push(args.map(String)) },
    navigator: { platform: 'MacIntel' }, localStorage: dom.storage, sessionStorage: dom.storage,
    AbortController, TextEncoder, TextDecoder, setTimeout, clearTimeout, queueMicrotask, requestAnimationFrame: fn => setTimeout(fn, 0),
    innerWidth: 1200, innerHeight: 900, URL, URLSearchParams,
  });
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    const rel = path.relative(web, file);
    let module;
    if (Object.hasOwn(stub, rel)) {
      const values = stub[rel];
      module = new vm.SyntheticModule(Object.keys(values), function () {
        for (const [key, value] of Object.entries(values)) this.setExport(key, value);
      }, { context, identifier: file });
    } else module = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file,
      importModuleDynamically: async (specifier, owner) => {
        const pending = imports.get(specifier);
        if (pending) { pending.enter(); await pending.promise; }
        const imported = moduleFor(path.resolve(path.dirname(owner.identifier), specifier));
        if (imported.status === 'unlinked') await imported.link((dep, parent) => moduleFor(path.resolve(path.dirname(parent.identifier), dep)));
        if (imported.status === 'linked') await imported.evaluate();
        return imported;
      } });
    modules.set(file, module);
    return module;
  }
  const entry = new vm.SourceTextModule([
    "import * as util from './util.js';",
    "import * as ui from './ui.js';",
    "import * as commands from './commands.js';",
    "import * as palette from './palette.js';",
    "import * as quick from './quickcommands.js';",
    "import * as blockUI from './cmdblocks.js';",
    "import * as recipeContext from './recipe-context.js';",
    'export { util, ui, commands, palette, quick, blockUI, recipeContext };',
  ].join('\n'), { context, identifier: path.join(web, '__overlay_scout_fixture__.js') });
  await entry.link((specifier, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), specifier)));
  await entry.evaluate();
  const p = { ...dom, ...entry.namespace, writes, ran, errors, terminal, terminalDestination,
    saved, profileReads, pane, app, scope, focusRef: () => ({ hostID: scope.hostID, wsID: app.wsId }), reads, hostNames,
    launches, creations, deliveries, dispatches, term: stub['terminals.js'] };
  p.control = {
    setHost(id) { currentHost = id; scope.hostID = id; },
    setPane(next) { currentPane = next; panes.set(next.id, next); },
    setMessagePane(next) { messagePane = next; if (next) panes.set(next.id, next); },
    useFloatingFocus(underlying) {
      floatingUnderlying = underlying;
      panes.set(underlying.id, underlying);
      terminal.classList.add('floating-terminal');
      terminal.focus();
    },
    focusModel,
    deferRead() { readGate = new Promise(resolve => { p.control.releaseRead = () => { readGate = null; resolve(); }; }); },
    releaseRead() {},
    setList(view) { catalogs.set(currentHost, view); },
    deferImport(specifier) { const pending = gate(); imports.set(specifier, pending); return pending; },
    deferRecipe() {
      const pending = gate();
      p.recipeContext.setMrProvider(() => { pending.enter(); return pending.promise; });
      return pending;
    },
    deferTerminal() { return terminalGate = gate(); },
    deferWrite() { return writeGate = gate(); },
    setDeliveryResult(result) { deliveryResult = result; },
    setSendResult(result) { sendResult = result; },
  };
  p.commands.register('commandPalette', { title: '命令面板', key: 'Mod+Shift+P', run: () => p.palette.openPalette('commands', 'scoutSafeAction') });
  p.commands.register('scoutSafeAction', { title: 'scoutSafeAction', run: () => ran.push('upper-action') });
  p.commands.register('closeTab', { title: '关闭窗格', key: 'Mod+W', run: () => ran.push('closed-underlying-pane') });
  p.commands.installKeys();
  return p;
}

async function openQuick(p) {
  assert.equal(p.commands.run('quickCommands'), true);
  await settle();
  assert.equal(p.document.querySelectorAll('#qc-pal-list [role=option]').length, 3);
  return p.document.activeElement;
}

function watchRecent(p) {
  const writes = [];
  const original = p.util.store.set;
  p.util.store.set = (key, value) => {
    if (key.startsWith('loom.quickCommands.recent.')) writes.push(value);
    return original(key, value);
  };
  return writes;
}

function openSecond(p, target) {
  const chord = p.dispatch(target, 'keydown', { key: 'P', code: 'KeyP', metaKey: true, shiftKey: true });
  assert.equal(chord.defaultPrevented, true);
  assert.equal(p.palette.paletteOpen(), false, 'the lower modal consumes the global palette shortcut');
  assert.equal(p.document.activeElement, target);
  // A registered modal may be placed above it programmatically; subsequent
  // keys belong exclusively to that layer.
  assert.equal(p.palette.openPalette('commands', 'scoutSafeAction'), true);
  assert.equal(p.palette.paletteOpen(), true);
  return p.document.activeElement;
}

const key = (p, target, value, init = {}) => p.dispatch(target, 'keydown', { key: value, code: value, keyCode: value === 'Enter' ? 13 : 27, ...init });
function observed(t, p, extra) {
  assert.deepEqual(p.errors, []);
  t.diagnostic('OBSERVED ' + JSON.stringify({
    quickOpen: !!p.document.querySelector('#qc-pal-list'), commandOpen: p.palette.paletteOpen(),
    registeredDialog: p.ui.dialogOpen(), focus: p.document.activeElement.getAttribute('aria-label') || p.document.activeElement.tagName,
    writes: p.writes, ran: p.ran, ...extra,
  }));
}

test('control: standalone quick palette keeps its IME confirm and escape', async t => {
  const p = await page();
  const input = await openQuick(p);
  p.dispatch(input, 'compositionstart');
  key(p, input, 'Enter', { isComposing: true, keyCode: 229 });
  key(p, input, 'Escape', { isComposing: true, keyCode: 229 });
  assert.equal(p.document.querySelector('#qc-pal-list') !== null, true);
  p.dispatch(input, 'compositionend');
  key(p, input, 'Enter');
  assert.equal(p.writes.length, 0);
  assert.equal(p.document.querySelector('#qc-pal-list') !== null, true);
  key(p, input, 'Escape');
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.document.activeElement, p.terminal);
  observed(t, p, { control: true });
});

test('negative: quick palette must register modal shortcut ownership', async t => {
  const p = await page();
  await openQuick(p);
  observed(t, p, {});
  assert.equal(p.ui.dialogOpen(), true, 'quick command palette must own the shared modal stack');
});

test('negative: Enter in the upper palette must not run a lower shell preset', async t => {
  const p = await page();
  const input = await openQuick(p);
  const upper = openSecond(p, input);
  key(p, upper, 'Enter');
  await settle();
  observed(t, p, {});
  assert.equal(p.writes.length, 0, 'upper Enter must not send the lower shell preset');
  assert.deepEqual(p.ran, ['upper-action'], 'the upper command runs exactly once');
  assert.notEqual(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.palette.paletteOpen(), false);
});

test('negative: one Escape closes only the top overlay and returns focus to lower input', async t => {
  const p = await page();
  const lower = await openQuick(p);
  const upper = openSecond(p, lower);
  key(p, upper, 'Escape');
  await settle();
  observed(t, p, { lowerConnected: lower.isConnected, focusReturnedToLower: p.document.activeElement === lower });
  assert.equal(lower.isConnected, true, 'one Escape must leave the lower palette mounted');
  assert.equal(p.document.activeElement, lower);
  assert.equal(p.palette.paletteOpen(), false);
  key(p, lower, 'Escape');
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(p.document.activeElement, p.terminal);
});

test('control: upper marked IME Enter and redispatch preserve both palettes', async t => {
  const p = await page();
  const lower = await openQuick(p);
  const upper = openSecond(p, lower);
  p.dispatch(upper, 'compositionstart');
  key(p, upper, 'Enter', { isComposing: true, keyCode: 229 });
  p.dispatch(upper, 'compositionend');
  const replay = key(p, upper, 'Enter');
  await settle();
  observed(t, p, { replayPrevented: replay.defaultPrevented });
  assert.equal(p.writes.length, 0, 'upper IME redispatch must not send a lower shell preset');
  assert.equal(p.palette.paletteOpen(), true);
  assert.notEqual(p.document.querySelector('#qc-pal-list'), null);
  key(p, upper, 'Enter');
  assert.deepEqual(p.ran, ['upper-action'], 'the next deliberate Enter selects only the upper command');
  assert.equal(p.writes.length, 0);
});

test('negative: native closeTab must not close an underlying pane while quick palette is open', async t => {
  const p = await page();
  await openQuick(p);
  assert.equal(p.window.loom.command('closeTab'), true);
  observed(t, p, {});
  assert.deepEqual(p.ran, [], 'native closeTab must be consumed by the overlay');
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(p.document.activeElement, p.terminal);
});

test('control: a generic modal restores the original opener after Escape', async t => {
  const p = await page();
  const modal = p.ui.modal({ title: 'Fixture modal', body: p.util.h('input', { 'aria-label': 'modal field' }) });
  assert.equal(p.document.activeElement.getAttribute('aria-label'), 'modal field');
  key(p, p.document.activeElement, 'Escape');
  await modal;
  assert.equal(p.document.activeElement, p.terminal);
  observed(t, p, {});
});

test('negative: cancelling the create-command successor returns focus to the original opener', async t => {
  const p = await page({ commandsList: [] });
  assert.equal(p.commands.run('quickCommands'), true);
  await settle();
  assert.equal(p.document.querySelectorAll('#qc-pal-list [role=option]').length, 1);
  key(p, p.document.activeElement, 'Enter');
  await settle();
  assert.equal(p.document.activeElement.getAttribute('aria-label'), '名称');
  key(p, p.document.activeElement, 'Escape');
  await settle();
  observed(t, p, { focusReturnedToOpener: p.document.activeElement === p.terminal });
  assert.equal(p.document.activeElement === p.terminal, true, 'successor must preserve the original focus return target');
});

test('a registered Enter shortcut selects once and preserves the terminal action focus', async t => {
  const p = await page();
  p.commands.register('overlapEnter', { title: 'Other command', key: 'Mod+Enter', run: () => p.ran.push('wrong-global-command') });
  const input = await openQuick(p);
  const enter = key(p, input, 'Enter', { metaKey: true });
  await settle();
  assert.equal(enter.defaultPrevented, true);
  assert.equal(p.writes.length, 1);
  assert.equal(p.writes[0].data.startsWith('fixture-A'), true);
  assert.deepEqual(p.ran, []);
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.ui.dialogOpen(), false);
  assert.equal(p.document.activeElement, p.terminalDestination);
  observed(t, p, {});
});

async function waitFor(read) {
  for (let i = 0; i < 20; i++) {
    const value = read();
    if (value) return value;
    await settle();
  }
  assert.fail('等待离线交互状态超时');
}

function openBlockSave(p, { command, cwd = '/fixture', agent = false }) {
  const { pane } = p;
  pane.isAgentPane = agent;
  const record = { b: { seq: 7, state: 'done', exit: 0, command, commandTextState: 'complete', cwd }, marks: {} };
  pane.blocks = { recs: new Map([[7, record]]), select() {}, current: () => record };
  let items = [];
  const reruns = [], deliveries = [];
  p.blockUI.installCommandBlocks({
    register() {}, isMac: true, focused: () => pane, focusRef: p.focusRef,
    targets: () => [], deliver: async (o) => { deliveries.push(o); return {}; }, focusTerminal() {}, toast() {},
    contextMenu: (_x, _y, rows) => { items = rows; }, copy() {}, rerun: (_pane, text) => reruns.push(text),
  })(pane)(7, 0, 0);
  return { item: items.find((row) => row.label === '存为常用命令…'), reruns, deliveries };
}

const field = (p, label) => p.document.querySelector(`[aria-label="${label}"]`);
const button = (p, label) => p.document.querySelectorAll('button').find((el) => el.textContent === label);

test('命令块点击后预填引号换行中文与目录，确认才走现有保存且不投递终端', async () => {
  const p = await page();
  const command = String.raw`printf '%s\n' "中文 '单引号' \"双引号\""
第二行`;
  const cwd = '/fixture/中文 目录';
  const { item, reruns, deliveries } = openBlockSave(p, { command, cwd });
  assert.equal(item.disabled, false);
  const pending = item.onClick();
  await waitFor(() => p.document.querySelector('.qc-dialog'));
  assert.equal(field(p, '类型').value, 'shell');
  assert.equal(field(p, '作用域').value, 'p1');
  assert.equal(field(p, '命令内容').value, command);
  assert.equal(field(p, '运行目录').value, 'path');
  assert.equal(field(p, '具体目录路径').value, cwd);
  const expectedName = Array.from(command);
  const prefilledName = expectedName.length > 40 ? expectedName.slice(0, 40).join('') + '…' : command;
  assert.equal(field(p, '名称').value, prefilledName);
  assert.equal(p.saved.length, 0);
  assert.equal(p.writes.length, 0);
  assert.deepEqual(reruns, []);
  assert.deepEqual(deliveries, []);

  button(p, '保存').click();
  await pending;
  assert.equal(p.saved.length, 1);
  assert.equal(p.saved[0].hostID, 'self');
  assert.deepEqual(JSON.parse(JSON.stringify(p.saved[0].body)), {
    scope: 'project', projectId: 'p1', name: prefilledName,
    kind: 'shell', cwd: { kind: 'path', path: cwd }, command, appendEnter: true, target: 'current',
  });
  assert.equal(p.saved[0].body.command, command);
  assert.equal(p.writes.length, 0, '保存配置不得向终端投递');
  assert.deepEqual(reruns, []);
  assert.deepEqual(deliveries, []);
  assert.equal(p.ui.dialogOpen(), false);
  assert.deepEqual(p.errors, []);
});

test('命令块表单取消没有任何保存或终端写入', async () => {
  const p = await page();
  const { item, reruns, deliveries } = openBlockSave(p, { command: 'echo "取消"' });
  const pending = item.onClick();
  await waitFor(() => p.document.querySelector('.qc-dialog'));
  button(p, '取消').click();
  await pending;
  assert.equal(p.saved.length, 0);
  assert.equal(p.writes.length, 0);
  assert.deepEqual(reruns, []);
  assert.deepEqual(deliveries, []);
  assert.equal(p.ui.dialogOpen(), false);
});

test('命令块表单异步打开期间切换host与工作区不会串用新scope', async () => {
  let release;
  const profileGate = { promise: new Promise((resolve) => { release = resolve; }) };
  const p = await page({ profileGate });
  const { item, reruns, deliveries } = openBlockSave(p, { command: 'echo scope' });
  const pending = item.onClick();
  await waitFor(() => p.profileReads.length === 1);
  p.scope.hostID = 'other';
  p.scope.wsID = 'w2';
  p.app.wsId = 'w2';
  p.app.ws = { id: 'w2', projectId: 'p2', path: '/other' };
  release([]);
  await pending;
  assert.equal(p.document.querySelector('.qc-dialog'), null);
  assert.equal(p.saved.length, 0);
  assert.equal(p.writes.length, 0);
  assert.deepEqual(reruns, []);
  assert.deepEqual(deliveries, []);
  assert.deepEqual(p.profileReads, [{ hostID: 'self', wsID: 'w1' }]);
});

test('缺失命令与Agent命令块不开放常用命令预填', async () => {
  const p = await page();
  const agent = openBlockSave(p, { command: 'echo agent', agent: true });
  assert.equal(agent.item, undefined);
  const empty = openBlockSave(p, { command: '' });
  assert.equal(empty.item.disabled, true);
  assert.equal(empty.item.onClick(), false);
  await settle();
  assert.equal(p.document.querySelector('.qc-dialog'), null);
  assert.equal(p.saved.length, 0);
  assert.equal(p.writes.length, 0);
});

test('target context uses the existing input line and only explicit execution records recent use', async t => {
  const p = await page();
  const recent = watchRecent(p);
  const longName = '工作区名称非常长🙂用于确认中文与emoji完整语义不会丢失';
  p.app.ws.name = longName;
  const input = await openQuick(p);
  assert.equal(input.getAttribute('title'), `当前目标：${longName}`);
  assert.equal(input.getAttribute('aria-label'), `运行常用命令，当前目标 ${longName}`);
  const placeholder = input.getAttribute('placeholder');
  const prefix = '运行常用命令：';
  assert.ok(placeholder.startsWith(prefix));
  assert.ok(Array.from(placeholder.slice(prefix.length)).length <= 24);
  assert.ok(placeholder.endsWith('…'));
  assert.ok(!placeholder.includes(longName));
  assert.ok(!placeholder.includes('terminal-fixture'));
  assert.equal(p.document.querySelector('.pinput').children.length, 2, 'no new row or panel section');
  key(p, input, 'Escape');
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.writes.length, 0);
  assert.equal(recent.length, 0, 'open and cancel do not record execution');
  const reopened = await openQuick(p);
  key(p, reopened, 'Enter');
  await settle();
  assert.equal(p.writes.length, 1);
  assert.deepEqual(p.writes[0], { id: 'terminal-fixture', data: 'fixture-A\r', submit: false, host: 'self', ws: 'w1', paneHost: 'self' });
  assert.equal(recent.length, 1);
  observed(t, p, { placeholder, recentWrites: recent.length });
});

test('workspace and target-terminal changes close pending palettes without reviving them', async () => {
  const p = await page();
  const recent = watchRecent(p);
  p.control.deferRead();
  assert.equal(p.commands.run('quickCommands'), true);
  const stale = p.document.activeElement;
  p.app.wsId = 'w2';
  p.app.ws = { ...p.app.ws, id: 'w2', name: '工作区乙' };
  p.util.bus.emit('workspace', 'w2');
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  p.control.releaseRead();
  await settle();
  assert.equal(p.document.querySelector('#qc-pal-list'), null, 'late list response cannot reopen the old palette');
  assert.equal(p.writes.length, 0);
  assert.equal(recent.length, 0);

  await openQuick(p);
  const other = { id: 'terminal-other', kind: 'terminal', info: { alive: true, cwd: '/fixture/other' }, agent: null, hostID: 'self' };
  p.control.setPane(other);
  p.util.bus.emit('terminal-focus', 'terminal:terminal-other');
  assert.equal(p.document.querySelector('#qc-pal-list'), null, 'changing the target terminal closes the old palette');
  key(p, stale, 'Enter');
  await settle();
  assert.equal(p.writes.length, 0);
  assert.equal(recent.length, 0);
  const floating = { id: 'terminal-floating', kind: 'terminal', info: { alive: true, cwd: '/fixture/floating' }, agent: null, hostID: 'self' };
  await openQuick(p);
  p.util.bus.emit('terminal-will-focus', 'terminal:terminal-floating');
  p.control.setPane(floating);
  await Promise.resolve();
  await settle();
  assert.deepEqual(p.errors, [], 'scope listener must not throw');
  assert.equal(p.document.querySelector('#qc-pal-list'), null, 'floating focus intent closes after the new target lands');
  assert.equal(p.writes.length, 0);
  assert.equal(recent.length, 0);
  const current = await openQuick(p);
  key(p, current, 'Enter');
  await settle();
  assert.equal(p.writes.length, 1);
  assert.deepEqual(p.writes[0], { id: 'terminal-floating', data: 'fixture-A\r', submit: false, host: 'self', ws: 'w2', paneHost: 'self' });
  assert.equal(recent.length, 1);
});

test('same workspace and terminal IDs on two hosts cannot deliver to the old host', async () => {
  const p = await page();
  const recent = watchRecent(p);
  p.control.setHost('host-a');
  p.hostNames['host-a'] = 'shared-development-cluster-with-a-long-display-name';
  p.app.wsId = 'shared-ws';
  p.app.ws = { id: 'shared-ws', name: 'PAYMENTS', projectId: 'p1', path: '/fixture', hostID: 'host-a' };
  p.control.setPane({ id: 'terminal-shared', kind: 'terminal', info: { alive: true, cwd: '/fixture' }, agent: null, hostID: 'host-a' });
  p.control.deferRead();
  assert.equal(p.commands.run('quickCommands'), true);
  const stale = p.document.activeElement;
  assert.equal(stale.getAttribute('title'), '当前目标：shared-development-cluster-with-a-long-display-name · PAYMENTS');
  assert.ok(stale.getAttribute('placeholder').includes('PAYMENTS'), 'long host cannot consume the workspace segment');
  assert.ok(!stale.getAttribute('placeholder').includes('host-a'));

  p.control.setHost('host-b');
  p.app.ws = { ...p.app.ws, hostID: 'host-b' };
  p.control.setPane({ id: 'terminal-shared', kind: 'terminal', info: { alive: true, cwd: '/fixture' }, agent: null, hostID: 'host-b' });
  p.util.bus.emit('host', 'host-b');
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  key(p, stale, 'Enter');
  p.control.releaseRead();
  await settle();
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.writes.length, 0);
  assert.equal(recent.length, 0);

  const current = await openQuick(p);
  assert.equal(current.getAttribute('title'), '当前目标：乙研发主机完整名称 · PAYMENTS');
  key(p, current, 'Enter');
  await settle();
  assert.equal(p.writes.length, 1);
  assert.deepEqual(p.writes[0], { id: 'terminal-shared', data: 'fixture-A\r', submit: false, host: 'host-b', ws: 'shared-ws', paneHost: 'host-b' });
  assert.equal(recent.length, 1);
  assert.deepEqual(p.reads, ['host-a', 'host-b']);
});

test('floating palette keeps query and IME on an unrelated terminal update', async () => {
  const p = await page();
  const recent = watchRecent(p);
  p.control.useFloatingFocus({ id: 'underlying', kind: 'terminal', info: { alive: true, cwd: '/fixture' }, agent: null, hostID: 'self' });
  const input = await openQuick(p);
  input.value = 'Che';
  p.dispatch(input, 'input');
  p.dispatch(input, 'compositionstart');
  assert.equal(p.control.focusModel().id, 'underlying', 'palette DOM focus falls back to the underlying tab');
  p.util.bus.emit('terminals-changed', { terminalListChanged: false });
  assert.strictEqual(p.document.activeElement, input, 'unrelated update must not close the floating-origin palette');
  assert.equal(input.value, 'Che');
  assert.ok(input.isConnected);
  assert.equal(p.writes.length, 0);
  assert.equal(recent.length, 0);
  assert.deepEqual(p.errors, []);
  p.dispatch(input, 'compositionend');
  key(p, input, 'Escape');
  assert.equal(p.document.querySelector('#qc-pal-list'), null);
  assert.equal(p.writes.length, 0);
  assert.equal(recent.length, 0);
});

// Gates pause external seams; quickcommands/ui/recipe modules stay real.
// No shell, Agent, network request or visible window is created here.
const preset = (extra = {}) => ({ id: 'ownership', name: '归属探针', kind: 'shell', command: 'fixture-only', cwd: { kind: 'project' }, ...extra });
const recipe = () => preset({ kind: 'agent', cli: 'fixture-cli', prompt: 'Review {workspace}: {mr}' });
function navigate(p, axis) {
  if (axis === 'host') {
    p.control.setHost('host-b');
    p.control.setPane({ ...p.pane, hostID: 'host-b', agent: null });
    p.ui.closeMenu();
    p.ui.closeDialogs(); // main.focusHost closes dialogs before emitting host
    p.util.bus.emit('host', 'host-b');
  } else if (axis === 'workspace') {
    p.app.wsId = 'w2';
    p.app.ws = { ...p.app.ws, id: 'w2', projectId: 'p2', name: '工作区乙' };
    p.ui.closeMenu();
    p.util.bus.emit('workspace', 'w2');
  } else {
    p.app.ui.ctx = 'root:/other';
    p.util.bus.emit('context', p.app.ui.ctx);
  }
}

for (const axis of ['host', 'workspace', 'context']) {
  test(`async ownership: recipe collection cancels after ${axis} navigation`, async () => {
    const p = await page();
    const recent = watchRecent(p);
    const hold = p.control.deferRecipe();
    const pending = p.quick.runQuickCommand(recipe());
    await hold.entered;
    navigate(p, axis);
    hold.release('fixture-mr');
    await settle();
    const preview = button(p, '启动 Agent');
    preview?.click(); // reap base even when it shows a stale preview
    const ok = await pending;
    assert.equal(!!preview, false, 'old context must not produce a new preview');
    assert.equal(ok, false);
    assert.equal(p.launches.length, 0);
    assert.equal(recent.length, 0);
  });
}

test('async ownership: even a plain opening prompt cannot resume in another context', async () => {
  const p = await page();
  const pending = p.quick.runQuickCommand(preset({ kind: 'agent', cli: 'fixture-cli', prompt: 'literal prompt' }));
  navigate(p, 'context');
  assert.equal(await pending, false);
  assert.deepEqual(p.launches, []);
});

for (const axis of ['workspace', 'context']) {
  test(`async ownership: confirming a recipe after ${axis} navigation does not launch`, async () => {
    const p = await page();
    p.recipeContext.setMrProvider(() => 'fixture-mr');
    const pending = p.quick.runQuickCommand(recipe());
    await settle();
    const start = button(p, '启动 Agent');
    assert.ok(start, 'the original context produced its preview');
    navigate(p, axis);
    start.click();
    assert.equal(await pending, false);
    assert.deepEqual(p.launches, []);
  });
}

test('ownership repair: same-scope context refresh preserves a recipe preview and its confirmation', async () => {
  const p = await page();
  const recent = watchRecent(p);
  p.recipeContext.setMrProvider(() => 'fixture-mr');
  const pending = p.quick.runQuickCommand(recipe());
  await settle();
  const start = button(p, '启动 Agent');
  assert.ok(start);
  p.util.bus.emit('context', p.app.ui.ctx); // main's force:true, passive:true redraw
  start.click();
  assert.equal(await pending, true);
  assert.equal(p.launches.length, 1);
  assert.equal(p.launches[0].opts.prompt, 'Review 工作区甲: fixture-mr');
  assert.equal(p.launches[0].cwd, '/fixture');
  assert.equal(p.launches[0].ctx, 'root:/fixture');
  assert.equal(p.launches[0].opts.valid(), true);
  assert.equal(recent.length, 1);
});

test('ownership repair: same-scope refresh preserves cached menu actions while context ABA retires them', async () => {
  const p = await page();
  await p.quick.loadMessageCommands('p1');
  const menu = p.ui.contextMenu(10, 10, p.quick.cachedAddMenuItems('p1'));
  const selected = menu.querySelectorAll('button').find(el => el.dataset.itemLabel === '命令A');
  assert.ok(selected);
  for (const event of ['host', 'workspace', 'context']) p.util.bus.emit(event);
  assert.equal(menu.isConnected, true);
  selected.onclick();
  await settle();
  assert.equal(p.writes.length, 1);
  assert.equal(p.writes[0].data, 'fixture-A\r');
  navigate(p, 'context');
  p.app.ui.ctx = 'root:/fixture';
  p.util.bus.emit('context', p.app.ui.ctx);
  selected.onclick();
  await settle();
  assert.equal(p.writes.length, 1, 'returning to equal IDs must not revive the old menu');
});

test('async ownership control: recipe cancel, missing values and confirmed prompt keep their semantics', async () => {
  const p = await page();
  assert.equal(await p.quick.runQuickCommand(recipe()), false);
  assert.deepEqual(p.launches, []);
  p.recipeContext.setMrProvider(() => 'fixture-mr');
  const cancelled = p.quick.runQuickCommand(recipe());
  await settle();
  button(p, '取消').click();
  assert.equal(await cancelled, false);
  const confirmed = p.quick.runQuickCommand(recipe());
  await settle();
  button(p, '启动 Agent').click();
  assert.equal(await confirmed, true);
  assert.equal(p.launches.length, 1);
  assert.equal(p.launches[0].opts.prompt, 'Review 工作区甲: fixture-mr');
  assert.equal(p.launches[0].ctx, 'root:/fixture');
});

for (const axis of ['host', 'workspace', 'context']) {
  test(`async ownership: message import after ${axis} navigation does not call delivery`, async () => {
    const p = await page();
    p.pane.agent = { run: 'fixture-run' };
    const hold = p.control.deferImport('./delivery.js');
    const pending = p.quick.runQuickCommand(preset({ kind: 'message', text: 'fixture message' }));
    await hold.entered;
    navigate(p, axis);
    hold.release();
    assert.equal(await pending, false);
    assert.equal(p.deliveries.length, 0);
    assert.equal(p.writes.length, 0);
  });
}

test('async ownership: replacing an Agent pane with a shell during import cancels the message', async () => {
  const p = await page();
  p.pane.agent = { run: 'fixture-run' };
  const hold = p.control.deferImport('./delivery.js');
  const pending = p.quick.runQuickCommand(preset({ kind: 'message', text: 'fixture message' }));
  await hold.entered;
  p.control.setPane({ ...p.pane, agent: null });
  hold.release();
  assert.equal(await pending, false);
  assert.equal(p.deliveries.length, 0);
});

test('async ownership control: messages keep delivery results and bind the later dispatch guard', async () => {
  const p = await page();
  assert.equal(await p.quick.runQuickCommand(preset({ kind: 'message', text: 'fixture message' })), false);
  assert.equal(p.writes.length, 0, 'a shell is never a message destination');
  p.pane.agent = { run: 'fixture-run' };
  p.control.setDeliveryResult({ ok: false, notSent: true });
  assert.equal(await p.quick.runQuickCommand(preset({ kind: 'message', text: 'fixture message' })), false);
  p.control.setDeliveryResult({ ok: true, unknown: true });
  assert.equal(await p.quick.runQuickCommand(preset({ kind: 'message', text: 'fixture message' })), true);
  const opts = p.deliveries[1];
  assert.equal(opts.terminal, p.pane.id);
  assert.equal(opts.hostID, 'self');
  assert.equal(opts.submit, true);
  assert.equal(opts.source, 'quick-command');
  assert.equal(typeof opts.valid, 'function');
  assert.equal(opts.valid(), true);
  navigate(p, 'context');
  assert.equal(opts.valid(), false, 'deliver also guards confirmHanded/enqueue waits');
});

test('async ownership: Agent confirmation and busy-new choice do not target a changed context', async () => {
  const p = await page();
  p.pane.agent = { run: 'fixture-run' };
  const confirming = p.quick.runQuickCommand(preset());
  navigate(p, 'workspace');
  button(p, '发送').click();
  const confirmed = await confirming;
  const firstWrites = p.writes.length;
  p.pane.agent = null;
  p.pane.blocks = { recs: new Map([[1, { b: { state: 'running', command: 'fixture-busy' } }]]) };
  const busy = p.quick.runQuickCommand(preset());
  navigate(p, 'context');
  button(p, '新终端里运行').click();
  assert.equal(await busy, false);
  assert.equal(confirmed, false);
  assert.equal(firstWrites, 0);
  assert.equal(p.creations.length, 0);
  assert.equal(p.writes.length, 0);
});

for (const axis of ['host', 'workspace', 'context']) {
  test(`async ownership: new-terminal response after ${axis} navigation does not type`, async () => {
    const p = await page();
    const hold = p.control.deferTerminal();
    const pending = p.quick.runQuickCommand(preset({ target: 'new' }));
    await hold.entered;
    navigate(p, axis);
    hold.release();
    assert.equal(await pending, false);
    assert.equal(p.writes.length, 0);
    assert.equal(p.creations.length, 1, 'the original terminal request already started');
  });
}

test('async ownership: returning to equal context IDs does not revive a queued shell write', async () => {
  const p = await page();
  const hold = p.control.deferWrite();
  const pending = p.quick.runQuickCommand(preset());
  await hold.entered;
  navigate(p, 'context');
  p.app.ui.ctx = 'root:/fixture';
  p.util.bus.emit('context', p.app.ui.ctx);
  hold.release();
  assert.equal(await pending, false);
  assert.equal(p.writes.length, 0);
});

test('async ownership control: current and new shell commands preserve exact paste bytes', async () => {
  const p = await page();
  p.pane.bracketedMode = true;
  assert.equal(await p.quick.runQuickCommand(preset({ appendEnter: false })), true);
  assert.equal(p.writes[0].data, '\x1b[200~fixture-only\x1b[201~');
  assert.equal(p.writes[0].submit, false);
  assert.equal(await p.quick.runQuickCommand(preset({ target: 'new' })), true);
  assert.equal(p.writes[1].data, 'fixture-only\r');
});

test('async ownership control: shell refusal and unknown results retain their retry semantics', async () => {
  const p = await page();
  p.control.setSendResult({ ok: false, code: 'fixture-error', message: 'fixture refusal' });
  assert.equal(await p.quick.runQuickCommand(preset()), false);
  assert.ok(p.document.body.textContent.includes('写入终端失败：fixture refusal'));
  p.control.setSendResult({ ok: false, unknown: true });
  assert.equal(await p.quick.runQuickCommand(preset()), true);
  assert.ok(p.document.body.textContent.includes('接收结果未知'));
});

test('async ownership: guard retry keeps its original route and cancels after navigation', async () => {
  const p = await page();
  p.pane.agent = { run: 'fixture-run' };
  p.pane.card = () => ({ state: 'working' });
  p.control.setSendResult({ ok: false, code: 'dialog', message: 'fixture dialog' });
  async function refused() {
    const pending = p.quick.runQuickCommand(preset());
    button(p, '发送').click();
    assert.equal(await pending, false);
    return p.document.querySelectorAll('button.toast-action').findLast(el => el.textContent === '答完后自动发');
  }
  const current = await refused();
  assert.ok(current);
  current.click();
  await settle();
  assert.equal(p.deliveries.length, 1);
  assert.equal(p.deliveries[0].run, 'fixture-run');
  assert.equal(p.deliveries[0].when, 'queue');
  assert.equal(p.deliveries[0].text, 'fixture-only');
  assert.equal(p.deliveries[0].focus, false);
  const stale = await refused();
  navigate(p, 'context');
  stale.click();
  await settle();
  assert.equal(p.deliveries.length, 1);
});

test('async ownership: a real cached menu button cannot run an old selection after context navigation', async () => {
  const p = await page();
  await p.quick.loadMessageCommands('p1');
  const rows = p.quick.cachedAddMenuItems('p1');
  const menu = p.ui.contextMenu(10, 10, rows);
  const selected = menu.querySelectorAll('button').find(el => el.dataset.itemLabel === '命令A');
  assert.ok(selected);
  navigate(p, 'context'); // main.switchContext leaves this menu connected
  assert.equal(menu.isConnected, true);
  selected.onclick(); // ui.fillMenuItem's actual DOM property handler
  await settle();
  assert.equal(p.writes.length, 0);
});

test('async ownership: a late add-menu provider cannot bind old rows to a successor context', async () => {
  const p = await page();
  p.control.deferRead();
  const pending = p.term.addMenuProviders[0]({ ws: p.app.ws });
  navigate(p, 'context');
  p.control.releaseRead();
  const rows = await pending;
  const menu = p.ui.contextMenu(10, 10, rows);
  const selected = menu.querySelectorAll('button').find(el => el.dataset.itemLabel === '命令A');
  selected?.onclick();
  await settle();
  assert.equal(p.writes.length, 0);
});

test('async ownership control: a late list fills only its original host cache and composer rereads the current cache', async () => {
  const p = await page();
  p.control.setList({ global: [preset({ kind: 'message', text: 'from A' })], project: [] });
  p.control.deferRead();
  const pending = p.quick.loadMessageCommands('p1');
  navigate(p, 'host');
  p.control.releaseRead();
  assert.equal(await pending, null, 'the actual composer ignores this return value');
  assert.equal(p.quick.messageCommands('p1'), null);
  p.control.setList({ global: [preset({ kind: 'message', text: 'from B' })], project: [] });
  await p.quick.loadMessageCommands('p1');
  assert.equal(p.quick.messageCommands('p1')[0].text, 'from B');
  p.control.setHost('self');
  assert.equal(p.quick.messageCommands('p1')[0].text, 'from A');
});
