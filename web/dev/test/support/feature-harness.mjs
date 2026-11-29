// Offline module/DOM harness for the failure-diagnostics candidate. It loads
// the real modified error-detail/ui/failure-diagnostics modules and the real
// existing modal, with only host APIs and unrelated surfaces stubbed.
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './overlay-dom.mjs';
import { redactText } from '../../../js/redact.js';

const WEB = fileURLToPath(new URL('../../../', import.meta.url));
const JS = path.join(WEB, 'js');
const healthResponse = hostID => ({ version: '1.2.3', commit: `commit-${hostID}`, build: `v-${hostID}` });
const redactResponse = text => {
  const masked = redactText(text);
  return { text: masked, masked: masked !== text };
};

export async function featurePage({ clipboardError = null, health = healthResponse, redact = redactResponse } = {}) {
  const dom = createDOM();
  Object.defineProperty(dom.Node.prototype, 'attributes', { get() { return [...this.attrs].map(([name, value]) => ({ name, value, namespaceURI: null, localName: name })); } });
  dom.Node.prototype.hasAttribute = function(k) { return this.attrs.has(k); };
  dom.Node.prototype.getAttributeNS = function(_ns, name) { return this.getAttribute(name); };
  dom.Node.prototype.setAttributeNS = function(_ns, name, value) { this.setAttribute(name, value); };
  dom.Node.prototype.hasAttributeNS = function(_ns, name) { return this.hasAttribute(name); };
  dom.Node.prototype.removeAttributeNS = function(_ns, name) { this.removeAttribute(name); };
  Object.defineProperty(dom.Node.prototype, 'nodeValue', { get() { return this._text; }, set(value) { this._text = String(value); } });
  dom.Node.prototype.select = function() { this.selectionStart = 0; this.selectionEnd = String(this.value || '').length; };
  const calls = { health: [], redact: [], clipboard: [] };
  const focus = { hostID: 'alpha' };
  const context = vm.createContext({ ...dom, console,
    navigator: { platform: 'MacIntel', clipboard: { writeText: async text => { calls.clipboard.push(text); if (clipboardError) throw clipboardError; } } },
    localStorage: dom.storage, sessionStorage: dom.storage, AbortController,
    setTimeout, clearTimeout, requestAnimationFrame: fn => setTimeout(fn, 0),
    innerWidth: 1200, innerHeight: 900, URL, URLSearchParams,
  });
  const client = hostID => ({
    health: async options => {
      calls.health.push({ hostID, ...options });
      return health(hostID, options);
    },
    redact: async text => {
      calls.redact.push({ hostID, text });
      return redact(text, hostID);
    },
    healRules: async () => ({ rules: [], defaults: [], views: [], builtin: true }),
    healLatest: async () => ({}),
    healRun: async () => { throw new Error('not used'); },
  });
  const noop = () => {};
  const app = { hostID: 'self', ws: { id: 'w1', projectId: 'p1' }, wsId: 'w1', ui: { ctx: 'root:/repo' }, roots: ['/repo'], workspaces: [], projects: [{ id: 'p1' }], agentsByWs: new Map() };
  const stub = {
    'clis.js': { cliIcon: noop, CLI_BRAND_PATHS: {} }, 'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop }, 'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'time-text.js': Object.fromEntries(['whenText', 'relText', 'waitText', 'fullText', 'overnight'].map(k => [k, String])),
    'state.js': { app },
    'host-client.js': { activeHostID: () => focus.hostID, normHostID: x => x || 'self', sameHostID: (a, b) => a === b,
      HostScopedMap: class { constructor() { this.data = new Map(); } bound() { return this; } get(k) { return this.data.get(k); } set(k, v) { this.data.set(k, v); return this; } delete(k) { this.data.delete(k); } } },
    'healrules.js': { matchingHealRules: () => [], commandsToText: String, textToCommands: () => [], ruleError: () => '', cardRules: () => [], sameErrorAgents: () => [] },
    'resume-claim.js': { claimResume: async () => ({ sent: false }) }, 'usage.js': { resumeRefusal: String },
    'api.js': { api: {}, apiFor: client, failureDetails: () => [] },
    'toast-log.js': { createToastLog: () => ({ add: noop, list: () => [], take: noop, update: noop }) },
    'disk-banner-model.js': { isDiskCode: () => false },
    'bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    'settings.js': { settingCommands: () => [] }, 'whats-new.js': { newDot: () => null },
    'contexts.js': { switcherContexts: () => [], searchContexts: () => [], rankSwitcher: x => x, switcherKey: noop, CTX_MRU_KEY: 'mru', contextLabel: () => ({}), contextRoots: () => app.roots },
    'sidebar.js': { currentTree: () => [], agentTerminals: () => [] },
    'terminals.js': { statusEl: noop, floatingTerminalState: () => null, recentTerminals: () => [], currentTerminalId: () => null, focusedPane: () => null, allPanes: () => [], visiblePane: () => false, writeTo: noop, focusTerminal: noop },
    'switcher-agents.js': { recentTerminalRows: () => [] }, 'press.js': { deferRender: () => false },
    'host-storage.js': { activeSlot: x => x },
    'file-view.js': { openFileView: noop }, 'file-api-error.js': { fileApiErrorMessage: String },
  };
  const modules = new Map();
  const linkModule = (specifier, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), specifier));
  const importDynamic = async (specifier, owner) => {
    const module = linkModule(specifier, owner);
    if (module.status === 'unlinked') await module.link(linkModule);
    if (module.status === 'linked') await module.evaluate();
    return module;
  };
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    const rel = path.relative(JS, file);
    let module;
    if (Object.hasOwn(stub, rel)) {
      const values = stub[rel];
      module = new vm.SyntheticModule(Object.keys(values), function() { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context, identifier: file });
    } else {
      module = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file, importModuleDynamically: importDynamic });
    }
    modules.set(file, module); return module;
  }
  const entry = new vm.SourceTextModule(`
    import * as util from './util.js';
    import * as ui from './ui.js';
    import { errorView, errorDetails } from './error-detail.js';
    import { openFailureDiagnostics } from './failure-diagnostics.js';
    import { healCard } from './heal.js';
    export { util, ui, errorView, errorDetails, openFailureDiagnostics, healCard };
  `, { context, identifier: path.join(JS, '__failure_diagnostics_test__.js'), importModuleDynamically: importDynamic });
  await entry.link(linkModule);
  await entry.evaluate();
  return { ...dom, context, app, calls, focus, ...entry.namespace };
}

export const flush = async () => { await new Promise(setImmediate); await new Promise(setImmediate); await new Promise(setImmediate); };
export async function until(fn, limit = 30) {
  for (let i = 0; i < limit; i++) { if (fn()) return; await new Promise(setImmediate); }
  throw new Error('condition did not become true');
}
export const button = (root, label, cls = '') => root.querySelectorAll('button').find(n => n.textContent === label && (!cls || n.classList.contains(cls)));
