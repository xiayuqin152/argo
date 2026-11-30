// Offline DOM only. Real palette/model/contexts/IME/dispatcher/focus and the
// shipped main.js switchWorkspace function; transport and pane views are fakes.
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './overlay-dom.mjs';
import { buildTree } from '../../../js/contexts.js';

const source = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../../..');
const read = name => fs.readFileSync(path.join(source, name), 'utf8');
export async function workspacePage() {
  const dom = createDOM(), noop = () => {};
  const picked = [], created = [], ran = [], errors = [], loads = [];
  const app = { projects: [{ id: 'p1', name: '支付团队', hostID: 'alpha' }, { id: 'p2', name: '搜索平台', hostID: 'alpha' }],
    workspaces: [{ id: 'w1', projectId: 'p1', name: '默认', hostID: 'alpha', roots: [{ path: '/one', name: 'one', branch: 'main' }], focus: ['/one'], tasks: [] },
      { id: 'w2', projectId: 'p2', name: '默认', hostID: 'alpha', roots: [{ path: '/two', name: 'two', branch: 'main' }], focus: ['/two'], tasks: [] }],
    wsId: 'w1', ui: { ctx: 'root:/one', contexts: {} }, settings: {}, agentsByWs: new Map(),
    get ws() { return this.workspaces.find(w => w.id === this.wsId); } };
  const savedTwo = { ctx: 'root:/two', contexts: { 'root:/two': { tabs: [
    { id: 'other', tree: { k: 'terminal', id: 'old' }, focus: 'terminal:old' },
    { id: 'saved-split', tree: { d: 'h', r: .3, a: { k: 'terminal', id: 'left' }, b: { k: 'terminal', id: 'right' } }, focus: 'terminal:right' },
  ], active: 'saved-split' } } };
  const terminal = dom.document.createElement('textarea'), destination = dom.document.createElement('textarea');
  terminal.setAttribute('aria-label', 'original terminal'); destination.setAttribute('aria-label', 'restored terminal');
  dom.document.body.append(terminal, destination); terminal.focus();
  const stub = {
    'clis.js': { cliIcon: () => null }, 'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop }, 'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'state.js': { app },
    'api.js': { api: {}, apiFor: () => { throw new Error('unexpected transport'); }, failureDetails: () => [] },
    'toast-log.js': { createToastLog: () => ({ add: noop, list: () => [], take: noop, update: noop }) },
    'error-detail.js': { errorView: noop, showError: noop }, 'error-model.js': { copyText: String },
    'disk-banner-model.js': { isDiskCode: () => false },
    'bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    'settings.js': { settingCommands: () => [] }, 'whats-new.js': { newDot: () => null },
    'sidebar.js': { currentTree: ws => buildTree(ws, { focus: new Set(ws.focus || []), git: new Map((ws.roots || []).map(root => [root.path, { branch: root.branch }])) }), agentTerminals: () => [] },
    'terminals.js': { statusEl: noop, floatingTerminalState: () => null, recentTerminals: () => [], currentTerminalId: () => null },
    'switcher-agents.js': { recentTerminalRows: () => [] }, 'press.js': { deferRender: () => false },
    'host-storage.js': { activeSlot: x => x },
  };
  const context = vm.createContext({ ...dom, console: { ...console, warn: (...args) => errors.push(args.map(String)) },
    navigator: { platform: 'MacIntel' }, localStorage: dom.storage, sessionStorage: dom.storage,
    AbortController, TextEncoder, TextDecoder, setTimeout, clearTimeout,
    requestAnimationFrame: fn => setTimeout(fn, 0), innerWidth: 1200, innerHeight: 900, URL, URLSearchParams });
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    const name = path.relative(path.join(source, 'web/js'), file);
    let module;
    if (Object.hasOwn(stub, name)) {
      const values = stub[name];
      module = new vm.SyntheticModule(Object.keys(values), function () { for (const [key, value] of Object.entries(values)) this.setExport(key, value); }, { context, identifier: file });
    } else module = new vm.SourceTextModule(read('web/js/' + name), { context, identifier: file });
    modules.set(file, module); return module;
  }
  const entry = new vm.SourceTextModule(`
    import * as palette from './palette.js'; import * as model from './palette-model.js';
    import * as util from './util.js'; import * as commands from './commands.js';
    import * as hosts from './host-client.js'; import * as contexts from './contexts.js';
    import { beginNavigation } from './navigation.js';
    export { palette, model, util, commands, hosts, contexts, beginNavigation };
  `, { context, identifier: path.join(source, 'web/js/__workspace_fixture__.js') });
  await entry.link((specifier, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), specifier)));
  await entry.evaluate();
  const ns = entry.namespace;
  ns.hosts.setHostDirectory([{ id: 'alpha', state: 'online' }, { id: 'beta', state: 'online' }]);
  ns.hosts.setActiveHost('alpha');
  Object.assign(context, { app, beginNavigation: ns.beginNavigation, contextExists: ns.contexts.contextExists, firstContext: ns.contexts.firstContext,
    sidebar: { revealWorkspace: noop }, closeMenu: noop, closeTabSearch: noop, closeSettingsForNavigation: noop,
    term: { workspaceStatus: () => 'ready', leaveWorkspace: noop, workspaceSettling: () => false, showContext: noop,
      newTerminal: (...args) => { created.push(args); throw new Error('must not create a terminal'); } },
    prefetch: { claim: () => null }, saveUiNow: noop, rememberWorkspace: noop, rememberFocus: noop,
    loadUi: id => structuredClone(id === 'w2' ? savedTwo : { ctx: 'root:/one', contexts: {} }),
    HostScopedMap: ns.hosts.HostScopedMap, applyLayout: noop, activeHostID: ns.hosts.activeHostID,
    loadWorkspaceTerminals: async id => { loads.push(id); }, linkUnknown: () => false,
    bus: ns.util.bus, showNoWorkspace: noop, connectBridge: noop, bridgeHandlers: {}, connectUiEvents: noop, uiHooks: {},
    code: { dropOtherWorkspaces: noop, show: noop }, initEditorStates: noop, collapseEditorWhenNarrow: noop,
    window: Object.assign(dom.window, { innerWidth: 1200 }),
    switchContext: ctx => { app.ui.ctx = ctx; }, focusHere: () => destination.focus(),
    setPicker: fn => ns.palette.setPicker((...args) => { picked.push(args); return fn(...args); }),
    focusSwitcherTerminal: () => { throw new Error('workspace jump must use the saved workspace path'); },
  });
  const main = read('web/js/main.js');
  const start = main.indexOf('async function switchWorkspace('), end = main.indexOf('// Same-workspace switch:', start);
  const pickerStart = main.indexOf('setPicker((wsId, ctx, target)'), pickerEnd = main.indexOf("\n// The sidebar's", pickerStart);
  if (start < 0 || end < 0 || pickerStart < 0 || pickerEnd < 0) throw new Error('R5 navigation boundaries changed');
  vm.runInContext('let wsSeq = 0, codeFocusReturn = null, listRead = null;\n' + main.slice(start, end) + '\n' + main.slice(pickerStart, pickerEnd), context);
  ns.commands.register('switchContext', { title: '切换上下文', key: 'Mod+K', run: () => ns.palette.openPalette() });
  ns.commands.register('fixtureCommand', { title: '安全命令', run: () => ran.push('command') });
  ns.commands.installKeys();
  return { ...dom, ...ns, app, picked, created, ran, errors, loads, terminal, destination, savedTwo, modules, entry, context };
}
