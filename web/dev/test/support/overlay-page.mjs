// Load production modules unchanged; only API, host and unrelated views are fakes.
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './overlay-dom.mjs';

const candidate = process.env.ARGO_OVERLAY_CANDIDATE || fileURLToPath(new URL('../../../../', import.meta.url));
export async function overlayPage({ mac = true, fileList, controlAlignment = false } = {}) {
  const dom = createDOM();
  if (controlAlignment) { dom.document.head = dom.document.createElement('head'); dom.document.prepend(dom.document.head); }
  const opened = [], calls = [];
  const destination = dom.document.createElement('input');
  destination.setAttribute('aria-label', 'opened file');
  dom.document.body.append(destination);
  const app = { hostID: 'self', ws: { id: 'w1', projectId: 'p1' }, wsId: 'w1', ui: { ctx: 'root:/repo' }, roots: ['/repo'], workspaces: [], projects: [{ id: 'p1' }], agentsByWs: new Map() };
  const context = vm.createContext({ ...dom, console, navigator: { platform: mac ? 'MacIntel' : 'Linux x86_64' },
    localStorage: dom.storage, sessionStorage: dom.storage, AbortController,
    setTimeout, clearTimeout, requestAnimationFrame: fn => setTimeout(fn, 0),
    innerWidth: 1200, innerHeight: 900, URL, URLSearchParams,
  });
  const noop = () => {};
  const stub = {
    'clis.js': { cliIcon: () => null }, 'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop }, 'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'time-text.js': Object.fromEntries(['whenText','relText','waitText','fullText','overnight'].map(k => [k, String])),
    'state.js': {
      app,
      focusRef: () => ({ hostID: app.hostID, wsID: app.wsId }),
      stillFocused: (ref) => ref?.hostID === app.hostID && ref?.wsID === app.wsId,
      hostFocused: () => true,
      whileRemovingRoots: async (_paths, run) => run(),
      refreshProjectViews: async () => {},
    },
    'host-client.js': { activeHostID: () => app.hostID, normHostID: x => x || 'self', sameHostID: (a, b) => a === b },
    'hosts.js': { catalogOf: () => null },
    'api.js': {
      api: { agents: async () => [
        { run: 'unsupported-first', title: 'Gemini first', profile: 'gemini', engine: 'other', state: 'working', ws: 'w1' },
        { run: 'supported-second', title: 'Codex second', profile: 'codex', engine: 'codex', state: 'working', ws: 'w1' },
      ] },
      apiFor: () => ({
        agents: async () => [
          { run: 'unsupported-first', title: 'Gemini first', profile: 'gemini', engine: 'other', state: 'working', ws: 'w1' },
          { run: 'supported-second', title: 'Codex second', profile: 'codex', engine: 'codex', state: 'working', ws: 'w1' },
        ],
        fileQuickList: fileList || (async () => ({ data: { items: [{ path: '/repo/中文.txt' }] } })),
        worktrees: async () => ({ worktrees: [], warnings: [], repos: [], rescued: [], external: [], scanRoots: [] }),
        worktreePrecheck: async () => ({}),
      }),
      failureDetails: () => [],
    },
    'toast-log.js': { createToastLog: () => ({ add: noop, list: () => [], take: noop, update: noop }) },
    'error-detail.js': { errorView: noop, showError: noop }, 'error-model.js': { copyText: String, errorLine: String },
    'disk-banner-model.js': { isDiskCode: () => false },
    'bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    'settings.js': { settingCommands: () => [] }, 'whats-new.js': { newDot: () => null },
    'contexts.js': { switcherContexts: () => [], searchContexts: () => [], rankSwitcher: x => x, switcherKey: noop, CTX_MRU_KEY: 'mru', contextLabel: () => ({}), contextRoots: () => app.roots, rootKey: () => 'root' },
    'sidebar.js': { currentTree: () => [], agentTerminals: () => [], extendSidebar: noop },
    'terminals.js': { statusEl: noop, floatingTerminalState: () => null, recentTerminals: () => [], currentTerminalId: () => null, focusedPane: () => null, allPanes: () => [], visiblePane: () => false,
      adoptTerminal: noop, swapTerminal: noop, defaultSize: () => ({ cols: 80, rows: 24 }) },
    'switcher-agents.js': { recentTerminalRows: () => [] }, 'press.js': { deferRender: () => false },
    'host-storage.js': { activeSlot: x => x, storageSlot: (...parts) => parts.join(':'), LAYOUT_WS: 'layout-ws' },
    'file-view.js': { openFileView: x => { opened.push(x); destination.focus(); } }, 'file-api-error.js': { fileApiErrorMessage: String },
  };
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    let m;
    const rel = path.relative(path.join(candidate, 'web/js'), file);
    if (Object.hasOwn(stub, rel)) {
      const values = stub[rel];
      m = new vm.SyntheticModule(Object.keys(values), function() { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context, identifier: file });
    } else m = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    modules.set(file, m); return m;
  }
  const entry = new vm.SourceTextModule(`
    import * as util from './util.js'; import * as commands from './commands.js';
    import * as ui from './ui.js'; import * as palette from './palette.js';
    import * as quick from './quick-open.js'; import * as interrupt from './interrupt.js';
    export {util, commands, ui, palette, quick, interrupt};
    ${controlAlignment ? "import * as chatModel from './chat-model.js'; import * as worktrees from './worktrees.js'; export {chatModel, worktrees};" : ''}
  `, { context, identifier: path.join(candidate, 'web/js/__overlay_test__.js') });
  await entry.link((s, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), s)));
  await entry.evaluate();
  const p = { ...dom, ...entry.namespace, context, app, calls, opened, destination };
  const terminal = p.util.h('textarea', { 'aria-label': 'terminal helper' });
  const terminalPane = p.util.h('div.xterm', { 'data-id': 'terminal-fixture' }, terminal);
  p.document.body.append(terminalPane); terminal.focus(); p.terminal = terminal;
  p.commands.installKeys();
  return p;
}
