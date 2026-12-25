import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/overlay-dom.mjs';
import * as deliveryModel from '../../js/delivery-model.js';
import * as ime from '../../js/ime.js';
import * as quote from '../../js/agent-chat-quote.js';
import * as drop from '../../js/drop-format.js';
import * as clip from '../../js/clip-model.js';
import * as xfer from '../../js/xfer-format.js';
import * as usage from '../../js/usage.js';
import * as chatModelModel from '../../js/chat-model-model.js';
import { chatModelOptions, chatModelBlock, chatModelNameOK, mergeChatModelCandidates, modelSourceLabel } from '../../js/chat-model-model.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { messageQuote } from '../../js/quote-model.js';
import { MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import {
  CHAT_WORKING_ENTER_KEY, readWorkingEnterMode, writeWorkingEnterMode,
  isSlashCommandText, chatSlashMatches, resolveChatSendMode,
  reconcileChatReceipts, CHAT_DELIVERED_GRACE_MS,
  chatReceiptStatus, capChatReceipts, chatScope, nearChatBottom,
} from '../../js/agent-chat-model.js';

const webJs = fileURLToPath(new URL('../../js/', import.meta.url));
const readJS = (name) => fs.readFileSync(path.join(webJs, name), 'utf8');
const unmodule = (src) => src.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
const flush = async (n = 8) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

// ---------------------------------------------------------------------------
// session-start.js: new-session model display, switching, custom input and
// launch(model) payload.
// ---------------------------------------------------------------------------

async function loadSessionStart({ profiles, hostID = 'host-a', wsID = 'ws-a', loadModelCandidates = null, refreshProfiles = null }) {
  const dom = createDOM();
  dom.window.localStorage = dom.storage;
  dom.document.head = dom.document.createElement('head');
  dom.document.prepend(dom.document.head);
  const context = vm.createContext({
    ...dom, console, URL, URLSearchParams, Map, Set, Array, JSON, Promise, String, Boolean, Math, WeakRef,
    setTimeout, clearTimeout, setInterval: () => 0, clearInterval: () => {},
    navigator: { platform: 'MacIntel', userAgent: '' },
    localStorage: dom.storage,
    requestAnimationFrame: (fn) => setTimeout(fn, 0), cancelAnimationFrame: (id) => clearTimeout(id),
  });
  const stubs = {
    'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: () => {} },
    'page-state.js': { hydratePageState: () => {}, mirrorWrite: () => {} },
    'time-text.js': Object.fromEntries(['whenText', 'relText', 'waitText', 'fullText', 'overnight'].map((k) => [k, String])),
    'host-client.js': { activeHostID: () => hostID, sameHostID: (a, b) => String(a || '').toLowerCase() === String(b || '').toLowerCase() },
    'state.js': { app: { workspaces: [] } },
    'profiles-cache.js': { cachedProfiles: () => profiles, refreshProfiles: refreshProfiles || (async () => profiles) },
    'ime.js': { bindImeGuard() {}, createImeGuard: () => ({ composing: false, ownsKeyDown: () => false }) },
    'clip-model.js': { PASTE_IMAGE_TYPES: ['image/png', 'image/jpeg', 'image/gif', 'image/webp'], PASTE_IMAGE_MAX: 4 },
    'delivery-model.js': { cleanText: String },
    'images.js': { viewImage() {} },
  };
  const modules = new Map();
  const moduleFor = (file) => {
    if (modules.has(file)) return modules.get(file);
    const base = path.basename(file);
    let mod;
    if (Object.hasOwn(stubs, base)) {
      const values = stubs[base];
      mod = new vm.SyntheticModule(Object.keys(values), function () {
        for (const [k, v] of Object.entries(values)) this.setExport(k, v);
      }, { context, identifier: file });
    } else {
      mod = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    }
    modules.set(file, mod);
    return mod;
  };
  const entry = new vm.SourceTextModule(
    "import { sessionStart } from './session-start.js'; export { sessionStart };",
    { context, identifier: path.join(webJs, '__session_start_test__.js') },
  );
  await entry.link((spec, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), spec)));
  await entry.evaluate();
  return { dom, context, sessionStart: entry.namespace.sessionStart, loadModelCandidates };
}

function sessionStartFixture({ profiles, tiers = [], hostID, wsID, launch, loadModelCandidates, refreshProfiles } = {}) {
  return loadSessionStart({ profiles, hostID, wsID, loadModelCandidates: loadModelCandidates || (async () => tiers), refreshProfiles }).then((loaded) => {
    const launched = [];
    const box = loaded.sessionStart({
      hostID: hostID || 'host-a', wsID: wsID || 'ws-a', ctx: 'root:/repo', cwd: '/repo', recent: [],
      loadModelCandidates: loaded.loadModelCandidates,
      launch: launch || (async (...args) => { launched.push(args); return true; }),
      valid: () => true, done() {}, configure() {},
    });
    loaded.dom.document.body.append(box);
    const q = (sel) => box.querySelector(sel);
    const dispatch = loaded.dom.dispatch;
    return {
      ...loaded, box, launched, dispatch, q,
      modelBtn: q('.start-model'), modelLabel: q('.start-model-label'), modelMenu: q('.start-model-menu'),
      cli: q('.start-cli'), text: q('.start-input'), send: q('.start-submit'),
      click: (el) => dispatch(el, 'click'),
      change: (el) => dispatch(el, 'change'),
      input: (el) => dispatch(el, 'input'),
      menuOptions: () => q('.start-model-menu').querySelectorAll('.start-model-option'),
    };
  });
}

function documentListeners(dom, type) {
  return (dom.document.listeners.get(type) || []).length;
}

const START_PROFILES = [
  { name: 'claude-a', engine: 'claude', available: true, args: ['--model', 'claude-args-model'], defaultModel: 'claude-default-model', models: ['claude-model-a', 'wild*'], fallbackModels: ['claude-fallback'] },
  { name: 'codex-a', engine: 'codex', available: true, args: ['-m', 'gpt-args-model'] },
  { name: 'plain-a', engine: 'other', available: true, args: [] },
];
const START_TIERS = [
  { cli: 'claude-a', profile: 'claude-a', engine: 'claude', model: 'claude-tier-1', available: true },
  { cli: 'claude-a', profile: 'claude-a', engine: 'claude', model: 'claude-tier-unavailable', available: false },
  { cli: 'codex-a', profile: 'codex-a', engine: 'codex', model: 'gpt-tier-1', available: true },
  { cli: 'other-cli', profile: 'other-cli', engine: 'claude', model: 'other-profile-model', available: true },
];

test('start-box shows the selected CLI effective default model (defaultModel, args --model/-m, fallback)', async () => {
  const f = await sessionStartFixture({ profiles: START_PROFILES, tiers: START_TIERS, hostID: 'host-default', wsID: 'ws-default' });
  assert.equal(f.cli.value, 'claude-a');
  assert.equal(f.modelLabel.textContent, 'claude-default-model', 'profile defaultModel is preferred over args');
  assert.match(f.modelBtn.title, /CLI 默认模型：claude-default-model/);

  f.cli.value = 'codex-a';
  f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'gpt-args-model', 'Codex -m parsed when defaultModel is absent');

  f.cli.value = 'plain-a';
  f.change(f.cli);
  assert.equal(f.modelLabel.textContent, '默认模型');
});

test('start-box model menu lists same-profile candidates, supports custom input, and switching CLI resets an explicit choice', async () => {
  const f = await sessionStartFixture({ profiles: START_PROFILES, tiers: START_TIERS, hostID: 'host-menu', wsID: 'ws-menu' });
  f.modelBtn.click();
  await flush();
  assert.equal(f.modelMenu.hidden, false);
  const ids = f.menuOptions().map((el) => el.dataset.model);
  for (const expected of ['claude-model-a', 'claude-fallback', 'claude-tier-1']) assert.ok(ids.includes(expected), `candidate ${expected} listed`);
  for (const excluded of ['claude-tier-unavailable', 'gpt-tier-1', 'other-profile-model', 'wild*']) assert.equal(ids.includes(excluded), false, `candidate ${excluded} excluded`);

  const tierOption = f.menuOptions().find((el) => el.dataset.model === 'claude-tier-1');
  f.click(tierOption);
  assert.equal(f.modelMenu.hidden, true);
  assert.equal(f.modelLabel.textContent, 'claude-tier-1');
  assert.equal(f.modelBtn.dataset.explicit, 'true');

  // Explicit choice is bound to the CLI profile; switching away resets it.
  f.cli.value = 'codex-a';
  f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'gpt-args-model', 'switching CLI resets the previous profile model');
  f.cli.value = 'claude-a';
  f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'claude-default-model', 'returning to the earlier CLI follows its default again');

  // Custom input validates and applies a model ID.
  f.modelBtn.click();
  await flush();
  const input = f.modelMenu.querySelector('.start-model-input');
  input.value = 'bad model';
  f.menuOptions().length; // menu remains open until submit/cancel
  const apply = f.modelMenu.querySelector('.start-model-apply');
  f.click(apply);
  assert.match(f.modelMenu.querySelector('.start-model-error').textContent, /完整模型 ID/);
  assert.equal(f.modelLabel.textContent, 'claude-default-model');
  input.value = 'provider/custom-model';
  f.click(apply);
  assert.equal(f.modelMenu.hidden, true);
  assert.equal(f.modelLabel.textContent, 'provider/custom-model');
  assert.equal(f.modelBtn.dataset.explicit, 'true');
});

test('start-box launch receives the explicitly selected model and restores it from the draft', async () => {
  const hostID = 'host-launch', wsID = 'ws-launch';
  let rejectLaunch = true;
  const launches = [];
  const f = await sessionStartFixture({
    profiles: START_PROFILES, tiers: START_TIERS, hostID, wsID,
    launch: async (...args) => { launches.push(args); return rejectLaunch ? false : true; },
  });
  f.modelBtn.click();
  await flush();
  f.click(f.menuOptions().find((el) => el.dataset.model === 'claude-model-a'));
  f.text.value = 'hello';
  f.input(f.text);
  assert.equal(f.send.disabled, false);
  f.click(f.send);
  await flush();
  assert.equal(launches.length, 1);
  assert.equal(launches[0][0], 'claude-a');
  assert.equal(launches[0][2], 'hello');
  assert.equal(launches[0][4], 'claude-model-a', 'explicit model is sent as launch argument');

  // The failed launch kept the draft; reopening in the same module restores the chosen model.
  const reopenedBox = f.sessionStart({
    hostID, wsID, ctx: 'root:/repo', cwd: '/repo', recent: [],
    loadModelCandidates: async () => START_TIERS,
    launch: async () => true,
    valid: () => true, done() {}, configure() {},
  });
  f.dom.document.body.append(reopenedBox);
  assert.equal(reopenedBox.querySelector('.start-model-label').textContent, 'claude-model-a');
  assert.equal(reopenedBox.querySelector('.start-model').dataset.explicit, 'true');
  rejectLaunch = false;
});

test('start-box async model-tier refresh preserves custom input, draft and focus', async () => {
  const tiers = deferred();
  const f = await sessionStartFixture({
    profiles: START_PROFILES, hostID: 'host-async', wsID: 'ws-async',
    loadModelCandidates: () => tiers.promise,
  });
  f.modelBtn.click();
  const input = f.modelMenu.querySelector('.start-model-input');
  input.value = 'typed-custom-model';
  input.focus();
  assert.equal(f.modelMenu.hidden, false);
  assert.equal(f.dom.document.activeElement, input);

  tiers.resolve(START_TIERS);
  await flush();
  assert.equal(f.modelMenu.hidden, false, 'menu stays open when tier candidates arrive');
  assert.equal(f.modelMenu.querySelector('.start-model-input'), input, 'input node is not replaced');
  assert.equal(input.value, 'typed-custom-model', 'typed draft is preserved');
  assert.equal(f.dom.document.activeElement, input, 'focus stays in the input');
  assert.ok(f.menuOptions().some((el) => el.dataset.model === 'claude-tier-1'), 'refreshed candidate options paint');
});

test('start-box profileArgsModel parses Codex compact -cmodel=, -c model= and --config=model=', async () => {
  const profiles = [
    { name: 'codex-compact', engine: 'codex', available: true, args: ['-cmodel=gpt-5-compact'] },
    { name: 'codex-config', engine: 'codex', available: true, args: ['-c', 'model=gpt-5-next'] },
    { name: 'codex-inline', engine: 'codex', available: true, args: ['--config=model="gpt-5-inline"'] },
    { name: 'claude-inline', engine: 'claude', available: true, args: ['--model=claude-inline-model'] },
  ];
  const f = await sessionStartFixture({ profiles, hostID: 'host-args', wsID: 'ws-args' });
  f.cli.value = 'codex-compact'; f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'gpt-5-compact');
  f.cli.value = 'codex-config'; f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'gpt-5-next');
  f.cli.value = 'codex-inline'; f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'gpt-5-inline');
  f.cli.value = 'claude-inline'; f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'claude-inline-model');
});

test('start-box model menu closes on focusout/outside/Escape and releases document listeners on close and dispose', async () => {
  const f = await sessionStartFixture({ profiles: START_PROFILES, hostID: 'host-listeners', wsID: 'ws-listeners' });
  const wrap = f.q('.start-model-wrap');
  const baseDown = documentListeners(f.dom, 'pointerdown');
  const baseKey = documentListeners(f.dom, 'keydown');
  const baseWrapFocusout = (wrap.listeners.get('focusout') || []).length;

  f.modelBtn.click(); await flush();
  assert.equal(f.modelMenu.hidden, false);
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown + 1);
  assert.equal(documentListeners(f.dom, 'keydown'), baseKey + 1);
  assert.equal((wrap.listeners.get('focusout') || []).length, baseWrapFocusout + 1);

  const input = f.modelMenu.querySelector('.start-model-input');
  input.focus();
  f.dispatch(input, 'focusout', { relatedTarget: f.text });
  assert.equal(f.modelMenu.hidden, true, 'focus leaving the menu closes it');
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown);
  assert.equal(documentListeners(f.dom, 'keydown'), baseKey);
  assert.equal((wrap.listeners.get('focusout') || []).length, baseWrapFocusout);

  // Outside pointerdown also closes and releases listeners.
  f.modelBtn.click(); await flush();
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown + 1);
  f.dispatch(f.dom.document, 'pointerdown', { target: f.text });
  assert.equal(f.modelMenu.hidden, true);
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown);

  // Document Escape closes the menu and stops the page Escape handler.
  f.modelBtn.click(); await flush();
  const ev = f.dispatch(f.dom.document, 'keydown', { key: 'Escape' });
  assert.equal(ev.defaultPrevented, true);
  assert.equal(f.modelMenu.hidden, true);
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown);
  assert.equal(documentListeners(f.dom, 'keydown'), baseKey);

  // Disposing a detached form removes any open-menu listeners too.
  f.modelBtn.click(); await flush();
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown + 1);
  f.box._dispose?.();
  assert.equal(f.modelMenu.hidden, true);
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown);
  assert.equal(documentListeners(f.dom, 'keydown'), baseKey);
  assert.equal((wrap.listeners.get('focusout') || []).length, baseWrapFocusout);
});

test('start-box CLI refresh closes stale menu on CLI change and repaints candidates when CLI stays', async () => {
  const refresh = deferred();
  const f = await sessionStartFixture({
    profiles: START_PROFILES, hostID: 'host-refresh-cli', wsID: 'ws-refresh-cli',
    refreshProfiles: () => refresh.promise,
  });
  const baseDown = documentListeners(f.dom, 'pointerdown');
  const baseKey = documentListeners(f.dom, 'keydown');
  f.modelBtn.click(); await flush();
  assert.equal(f.modelMenu.hidden, false);
  refresh.resolve([{ name: 'codex-a', engine: 'codex', available: true, args: ['-m', 'gpt-args-model'] }]);
  await flush();
  assert.equal(f.cli.value, 'codex-a');
  assert.equal(f.modelMenu.hidden, true, 'menu closes when refreshed CLI list changes the selected CLI');
  assert.equal(f.modelLabel.textContent, 'gpt-args-model');
  assert.equal(documentListeners(f.dom, 'pointerdown'), baseDown);
  assert.equal(documentListeners(f.dom, 'keydown'), baseKey);

  const sameRefresh = deferred();
  const g = await sessionStartFixture({
    profiles: [{ name: 'claude-a', engine: 'claude', available: true, models: ['old-model'] }],
    hostID: 'host-refresh-same', wsID: 'ws-refresh-same', tiers: [],
    refreshProfiles: () => sameRefresh.promise,
  });
  g.modelBtn.click(); await flush();
  const input = g.modelMenu.querySelector('.start-model-input');
  input.value = 'typed-model'; input.focus();
  sameRefresh.resolve([{ name: 'claude-a', engine: 'claude', available: true, models: ['refreshed-model'] }]);
  await flush();
  assert.equal(g.modelMenu.hidden, false);
  assert.equal(g.modelMenu.querySelector('.start-model-input'), input);
  assert.equal(input.value, 'typed-model');
  assert.equal(g.dom.document.activeElement, input);
  assert.ok(g.menuOptions().some((el) => el.dataset.model === 'refreshed-model'));
  assert.equal(g.menuOptions().some((el) => el.dataset.model === 'old-model'), false);
});

test('start-box binds a custom model entered before the CLI catalog arrives, then resets on CLI switch', async () => {
  const refresh = deferred();
  const f = await sessionStartFixture({
    profiles: null, hostID: 'host-pre-catalog', wsID: 'ws-pre-catalog',
    refreshProfiles: () => refresh.promise,
  });
  assert.equal(f.cli.value, '');
  f.modelBtn.click();
  const input = f.modelMenu.querySelector('.start-model-input');
  input.value = 'provider/pre-cli-model';
  f.click(f.modelMenu.querySelector('.start-model-apply'));
  assert.equal(f.modelMenu.hidden, true);

  refresh.resolve(START_PROFILES);
  await flush();
  assert.equal(f.cli.value, 'claude-a');
  assert.equal(f.modelLabel.textContent, 'provider/pre-cli-model', 'custom model is safely bound to the settled CLI');
  assert.equal(f.modelBtn.dataset.explicit, 'true');
  f.cli.value = 'codex-a';
  f.change(f.cli);
  assert.equal(f.modelLabel.textContent, 'gpt-args-model', 'later CLI switch resets the bound model');
});

test('terminals.newAgent forwards an explicit start-box model as POST /api/agents model field', async () => {
  const source = readJS('terminals.js');
  const start = source.indexOf('export async function newAgent(');
  const end = source.indexOf('// v1.3: the new pane', start);
  assert.ok(start >= 0 && end > start);
  const posts = [];
  const profiles = [{ name: 'claude-a', engine: 'claude', available: true }];
  const context = vm.createContext({
    focusRef: () => ({ hostID: 'host', wsID: 'ws' }), cur: () => 'root:/repo', defaultRoot: () => '/repo',
    useCLI() {}, size: () => ({ cols: 80, rows: 24 }),
    cachedProfiles: () => profiles, refreshProfiles: async () => profiles,
    stillFocused: () => true, bus: { emit() {} },
    apiFor: () => ({ createAgent: async (body, opts) => { posts.push(body); opts?.onDispatch?.(); return { id: 'term-1', agent: { run: 'run-1' } }; } }),
    addTab: (res) => ({ id: res.id }), addTabColumn: (res) => ({ id: res.id }),
    store: { get: () => ({}), set: () => true },
    SEEN: 'seen', showPermNote: () => false, PERM_NOTE_KEY: 'perm', PERM_NOTE: 'note',
    toastError: () => {}, taskBrief: () => null, failureContext: (x) => x,
    ApiError: class extends Error {},
  });
  const newAgent = vm.runInContext(`${source.slice(start, end).replace('export ', '')}\nnewAgent`, context);
  await newAgent('claude-a', '/repo', { ctx: 'root:/repo', model: 'claude-chosen' });
  await newAgent('claude-a', '/repo', { ctx: 'root:/repo' });
  assert.equal(posts.length, 2);
  assert.equal(posts[0].profile, 'claude-a');
  assert.equal(posts[0].model, 'claude-chosen');
  assert.equal(Object.hasOwn(posts[1], 'model'), false, 'omitted model does not add a field');
});

// ---------------------------------------------------------------------------
// AgentChat: Phase 2 first-frame model display for 0-turn / waiting / fresh.
// ---------------------------------------------------------------------------

const CLAUDE_SLASH_TABLE = [
  { name: 'compact', desc: '压缩上下文' }, { name: 'clear', aliases: ['reset', 'new'], desc: '清空上下文' },
  { name: 'model', desc: '选择模型', picker: true }, { name: 'effort', desc: '调整推理强度', picker: true },
];
const CODEX_SLASH_TABLE = [
  { name: 'new', desc: '开始新的对话' }, { name: 'clear', desc: '清屏并开始新对话' },
  { name: 'model', desc: '选择模型和推理强度', picker: true },
];

function createChatFixture(t, { managed = true, engine = 'claude' } = {}) {
  const dom = createDOM();
  const { document, window, Node } = dom;
  Node.prototype.insertBefore = function (node, before) {
    if (node === before) return node;
    node.remove();
    const at = before == null ? this.childNodes.length : this.childNodes.indexOf(before);
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  Node.prototype.replaceWith = function (node) { this.parentNode.insertBefore(node, this); this.remove(); };
  Node.prototype.after = function (node) { this.parentNode.insertBefore(node, this.parentNode.childNodes[this.parentNode.childNodes.indexOf(this) + 1] || null); };
  Object.defineProperty(Node.prototype, 'ownerDocument', { get: () => document });
  Object.defineProperty(Node.prototype, 'childElementCount', { get: () => this.children.length });
  document.head = document.createElement('head'); document.prepend(document.head);
  document.getSelection = () => null;
  window.localStorage = dom.storage;

  const utilSrc = readJS('util.js');
  const slice = (text, from, to) => text.slice(text.indexOf(from), text.indexOf(to, text.indexOf(from)));
  const helpers = unmodule(slice(utilSrc, 'export function h(', '// put(el,'))
    + slice(utilSrc, 'function listen(', '\nconst OPAQUE')
    + unmodule(slice(utilSrc, 'export class Emitter', '\nexport const bus'));

  let pageData = { identity: { engine, session: 's-1', ...(managed ? { run: 'run-1' } : { pid: 101, start: '100', started: '2026-01-01T00:00:00Z' }) }, source: 'src-1', items: [], start: 0, end: 0, newer: false };
  const cards = new Map();
  const api = {
    terminalChat: async (_id, q = {}) => (q.identity ? { identity: pageData.identity, end: pageData.end ?? 0 } : structuredClone(pageData)),
    agentApprovals: async () => ({ items: [] }),
    queue: async () => ({ run: 'run-1', items: [], later: [], sent: [] }),
    replyAgent: async () => ({ status: 'sent' }),
    switchModel: async (_run, model) => ({ switched: true, model }),
    terminalModel: async (_id, body) => ({ switched: true, model: body.model }),
    cancelTerminalDialog: async () => ({ sent: true }),
  };
  class Observer { observe() {} disconnect() {} }
  const context = vm.createContext({
    ...dom, ...deliveryModel, ...ime, ...quote, ...drop, ...clip, ...xfer, ...usage, ...chatModelModel,
    CHAT_WORKING_ENTER_KEY, readWorkingEnterMode, writeWorkingEnterMode,
    isSlashCommandText, chatSlashMatches, resolveChatSendMode,
    reconcileChatReceipts, CHAT_DELIVERED_GRACE_MS, chatReceiptStatus, capChatReceipts, chatScope, nearChatBottom,
    projectChat, ChatWindow, askChoices, askLabels, messageQuote, MAX_CODE_CONTEXTS,
    slashTable: async (eng) => (eng === 'codex' ? CODEX_SLASH_TABLE : CLAUDE_SLASH_TABLE),
    chatElapsed: () => '12 秒', resolveToolFile: (_it, p) => ({ path: p, open: true }),
    chatToolNode: (it) => context.h('div.chat-tool', it.text || ''),
    renderMarkdown: (text) => [context.h('p', text)],
    isImage: () => false, fileURL: () => '', extractChatImagePaths: (t) => ({ paths: [], displayText: t }), chatImageURL: () => '',
    viewImage() {}, openLocalPath() {}, questionAnswered() {},
    copyText: () => {}, toast: () => {}, newAttemptID: () => 'att-1', LINK_WAIT_MS: 1,
    apiFor: () => api, approvalSnapshotVersion: () => 0, agentApprovalCard: () => context.h('div'),
    activeHostID: () => 'host-1', visiblePane: () => true, isMac: true, asset: (v) => v,
    app: { wsId: 'ws-1', home: '/home/dev', agents: { bound: () => cards } },
    IntersectionObserver: Observer, ResizeObserver: Observer,
    AbortController, FormData, URL, console, setTimeout, clearTimeout,
    requestAnimationFrame: (fn) => setTimeout(fn, 0), cancelAnimationFrame: (id) => clearTimeout(id),
    ChatNavigation: class { constructor() { this.el = context.h('div.nav'); this.panel = { hidden: true }; this.ime = ime.createImeGuard(); } reset() {} updateReady() {} pause() {} resume() {} dispose() {} open() {} },
    ChatRail: null,
  });
  vm.runInContext(`${helpers}\nglobalThis.bus = new Emitter(); globalThis.icon = (n, cls='') => h('span', { class: cls ? 'i ' + cls : 'i', dataset: { icon: n } });`, context);
  const chatSrc = readJS('agent-chat.js')
    .replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat')
    .replace(/export function /g, 'function ')
    .replace("await import('./chat-model.js')", 'globalThis.chatModelModule');
  vm.runInContext(`${chatSrc}\nglobalThis.AgentChat = AgentChat; globalThis.setChatDelivery = setChatDelivery;`, context);
  context.setChatDelivery(async () => ({ ok: true, delivered: true }));

  const pane = {
    hostID: 'host-1', ws: 'ws-1', id: 'pane-1', key: 'terminal:pane-1', ctx: 'root:/repo',
    agent: managed ? { run: 'run-1', engine } : null,
    info: {
      id: 'pane-1', cwd: '/repo/demo',
      unmanaged: managed ? null : { engine, state: 'done', effort: 'medium', usage: {}, session: { engine, id: 's-1', source: 'src-1', identity: pageData.identity } },
    },
    el: context.h('section.pane-term'), head: context.h('header', context.h('div.acts')), host: context.h('div'),
    markSeen() {}, flushOutbox() {}, ensureOpen() {}, refit() {}, focus() {},
  };
  pane.el.append(pane.head, pane.host);
  document.body.append(pane.el);
  const chat = new context.AgentChat(pane);
  chat.visible = true;
  chat.setActive(true, false);
  t.after(() => { if (!chat.disposed) chat.dispose(); });
  return {
    dom, context, pane, chat, cards,
    setPage: (p) => { pageData = p; },
  };
}

test('AgentChat managed Claude 0-turn waiting/fresh response shows defaultModel on first paint with CLI 尚未报告 title', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  f.cards.clear();
  f.pane.agent = { run: 'run-1', engine: 'claude' };
  f.chat.applyWaitingPage({ waiting: '正在等待当前 CLI 的原生会话记录', fresh: true, engine: 'claude', run: 'run-1', defaultModel: 'claude-sonnet-default', items: [] });
  assert.equal(f.chat.modelBtn.textContent, 'claude-sonnet-default');
  assert.match(f.chat.modelBtn.title, /默认配置模型：claude-sonnet-default · CLI 尚未报告/);

  // A fresh page with a bound identity records defaultModel before render.
  f.setPage({ identity: { engine: 'claude', run: 'run-1', session: 's-fresh' }, source: 'src-fresh', fresh: true, defaultModel: 'claude-fresh-default', items: [], start: 0, end: 0, newer: false });
  await f.chat.load('latest');
  assert.equal(f.chat.modelBtn.textContent, 'claude-fresh-default');
  assert.match(f.chat.modelBtn.title, /默认配置模型：claude-fresh-default · CLI 尚未报告/);

  // p.agent metadata from POST /api/agents shows before /api/agents polling arrives.
  f.chat.invalidateSession();
  assert.equal(f.chat.modelBtn.textContent, '选择模型');
  f.pane.agent = { run: 'run-2', engine: 'claude', defaultModel: 'claude-post-default' };
  f.chat.applyWaitingPage({ waiting: '正在等待原生会话记录', engine: 'claude', run: 'run-2', items: [] });
  assert.equal(f.chat.modelBtn.textContent, 'claude-post-default');
  assert.match(f.chat.modelBtn.title, /默认配置模型：claude-post-default · CLI 尚未报告/);

  // Explicit launch selection still keeps the established 预选 contract.
  f.pane.agent = { run: 'run-2', engine: 'claude', defaultModel: 'claude-post-default', modelSelection: 'claude-preselected' };
  f.chat.applyWaitingPage({ waiting: '正在等待原生会话记录', engine: 'claude', run: 'run-2', items: [] });
  assert.equal(f.chat.modelBtn.textContent, '预选 claude-preselected');
  assert.match(f.chat.modelBtn.title, /CLI 尚未报告.*启动选择 claude-preselected/);
});

test('AgentChat Codex unboundWritable 0-turn shows defaultModel and never leaks an old session snapshot', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'codex' });
  f.cards.clear();
  f.pane.agent = { run: 'run-1', engine: 'codex' };
  f.setPage({ waiting: '正在等待当前 CLI 的原生会话记录', writable: true, fresh: true, engine: 'codex', run: 'run-1', defaultModel: 'gpt-5.4-default', items: [] });
  await f.chat.load('latest');
  assert.ok(f.chat.unboundWritable);
  assert.equal(f.chat.identity ?? null, null);
  assert.equal(f.chat.modelBtn.textContent, 'gpt-5.4-default');
  assert.match(f.chat.modelBtn.title, /默认配置模型：gpt-5.4-default · CLI 尚未报告/);
  assert.equal(f.chat.input.disabled, false);

  // Card-owned defaultModel on the current launch is accepted when no identity binds yet.
  f.cards.set('run-1', { run: 'run-1', terminal: 'pane-1', engine: 'codex', defaultModel: 'gpt-card-default' });
  f.chat.renderModel(f.chat.currentCard());
  assert.equal(f.chat.modelBtn.textContent, 'gpt-card-default');

  // A card with a different native session ID must not supply its defaultModel.
  f.cards.set('run-1', { run: 'run-1', terminal: 'pane-1', id: 'old-session', engine: 'codex', defaultModel: 'gpt-old-session-default' });
  f.setPage({ identity: { engine: 'codex', run: 'run-1', session: 'new-session' }, source: 'src-new', fresh: true, items: [], start: 0, end: 0, newer: false });
  await f.chat.load('latest');
  assert.equal(f.chat.identity.session, 'new-session');
  assert.doesNotMatch(f.chat.modelBtn.textContent, /gpt-old-session-default/);
  assert.equal(f.chat.modelBtn.textContent, '选择模型');

  // Binding the new session's own snapshot shows its observed model instead.
  f.cards.set('run-1', { run: 'run-1', terminal: 'pane-1', id: 'new-session', engine: 'codex', defaultModel: 'gpt-old-session-default', usage: { model: 'gpt-observed-new' } });
  f.chat.renderModel(f.chat.currentCard());
  assert.equal(f.chat.modelBtn.textContent, 'gpt-observed-new');
});

test('AgentChat waiting page with a different run suppresses stale pane.agent model metadata', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  f.cards.clear();
  f.pane.agent = { run: 'old-run', engine: 'claude', defaultModel: 'old-pane-default', modelSelection: 'old-pane-selection' };
  f.chat.applyWaitingPage({ waiting: '正在等待当前 CLI 的原生会话记录', engine: 'claude', run: 'new-run', defaultModel: 'new-run-default', items: [] });
  assert.doesNotMatch(f.chat.modelBtn.textContent, /old-pane/);
  assert.equal(f.chat.modelBtn.textContent, 'new-run-default');
  assert.match(f.chat.modelBtn.title, /默认配置模型：new-run-default · CLI 尚未报告/);

  // Without a page default, the stale pane model must still stay hidden.
  f.pane.agent = { run: 'old-run', engine: 'claude', defaultModel: 'old-pane-default', modelSelection: 'old-pane-selection' };
  f.chat.applyWaitingPage({ waiting: '正在等待当前 CLI 的原生会话记录', engine: 'claude', run: 'new-run', items: [] });
  assert.equal(f.chat.modelBtn.textContent, '选择模型');
  assert.doesNotMatch(f.chat.modelBtn.title, /old-pane/);

  // A stale card from the old run is suppressed while the waiting page names a newer run.
  f.cards.set('old-run', { run: 'old-run', terminal: 'pane-1', engine: 'claude', defaultModel: 'old-card-default', modelSelection: 'old-card-selection' });
  f.chat.renderModel(f.chat.currentCard());
  assert.equal(f.chat.modelBtn.textContent, '选择模型');
  assert.doesNotMatch(f.chat.modelBtn.title, /old-card|old-pane/);
});

test('AgentChat waiting invalidation clears the previous session default model', async (t) => {
  const f = createChatFixture(t, { managed: true, engine: 'claude' });
  f.cards.clear();
  f.pane.agent = { run: 'run-1', engine: 'claude' };
  f.chat.applyWaitingPage({ waiting: '正在等待当前 CLI 的原生会话记录', engine: 'claude', run: 'run-1', defaultModel: 'claude-old-waiting', items: [] });
  assert.equal(f.chat.modelBtn.textContent, 'claude-old-waiting');
  f.chat.invalidateSession();
  assert.equal(f.chat.modelBtn.textContent, '选择模型');
  assert.doesNotMatch(f.chat.modelBtn.title, /claude-old-waiting|CLI 尚未报告.*默认配置模型/);
  assert.equal(f.chat.waitingDefaultModel, '');

  // Non-managed CLI new session (no p.agent) gets defaultModel from /chat waiting.
  const manual = createChatFixture(t, { managed: false, engine: 'claude' });
  manual.cards.clear();
  manual.chat.applyWaitingPage({ waiting: '正在等待当前 CLI 的原生会话记录', fresh: true, engine: 'claude', defaultModel: 'claude-manual-default', items: [] });
  assert.equal(manual.chat.modelBtn.textContent, 'claude-manual-default');
  assert.match(manual.chat.modelBtn.title, /默认配置模型：claude-manual-default · CLI 尚未报告/);
});

// ---------------------------------------------------------------------------
// chat-model.js: catalog.current.default is explained and highlighted first.
// ---------------------------------------------------------------------------

function modelDialogFixture(catalog) {
  const source = fs.readFileSync(path.join(webJs, 'chat-model.js'), 'utf8')
    .replace(/^import .*;\n/gm, '').replace('export async function', 'async function');
  const dialogs = [];
  const agent = { run: 'run', terminal: 'term', id: 's1', profile: 'Claude', engine: 'claude', state: 'done', usage: {}, modelSelection: '' };
  const identity = { run: 'run', engine: 'claude', session: 's1' };
  const chat = {
    p: { hostID: 'host', ws: 'ws', id: 'term', agent: { run: 'run', engine: 'claude' }, info: {} },
    identity, pending: [], attachments: [], input: { value: '', selectionStart: 0 }, notice: {}, modelBtn: { disabled: false, focus() {}, blur() {} },
    holdControlFocus: () => () => {}, poll() {}, sameSession: () => true, saveDraft() {},
    modelDraftOwner: (o) => o, handoffModelDraft: () => ({}),
    api: {
      agent: async () => agent,
      terminalChatModels: async () => catalog,
      switchModel: async () => ({ switched: true }),
      terminalModel: async () => ({ switched: true }),
      restartAgent: async () => ({ terminal: { id: 'next' } }),
    },
  };
  const scope = {
    h: (selector, attrs, ...children) => {
      if (!attrs || typeof attrs !== 'object' || attrs.selector) { children.unshift(attrs); attrs = {}; }
      return { selector, value: attrs.value || '', attrs, children, focus() {} };
    },
    app: { wsId: 'ws', agents: { bound: () => new Map([['run', agent]]) } },
    activeHostID: () => 'host',
    modal: async (options) => { dialogs.push(options); return null; },
    allPanes: () => [], adoptTerminal() {}, swapTerminal: () => true, defaultSize: () => ({ cols: 80, rows: 24 }),
    bus: { emit() {} },
    chatModelOptions, chatModelBlock, chatModelNameOK, mergeChatModelCandidates, modelSourceLabel,
  };
  vm.runInNewContext(`${source}\nglobalThis.switchModel = switchChatModel;`, scope);
  return { chat, dialogs, scope, context: { hostID: 'host', ws: 'ws', run: 'run', identity } };
}

function walk(node) {
  return node && typeof node === 'object' ? [node, ...(node.children || []).flatMap(walk)] : [];
}

test('chat model dialog shows and highlights catalog.current.default when observed and selection are empty', async () => {
  const catalog = {
    engine: 'claude', managed: true, profile: 'Claude',
    current: { observed: '', selection: '', default: 'claude-config-default', effort: '' },
    canSwitchInPlace: true, canRestartFresh: false,
    candidates: [
      { id: 'claude-config-default', sources: ['profile'] },
      { id: 'claude-other', sources: ['settings'] },
    ],
    profiles: [],
  };
  const f = modelDialogFixture(catalog);
  await f.scope.switchModel(f.chat, f.context);
  assert.equal(f.dialogs.length, 1);
  const bodyText = JSON.stringify(f.dialogs[0].body);
  assert.match(bodyText, /默认配置模型：claude-config-default/);
  const input = walk(f.dialogs[0].body).find((n) => n.selector === 'input.text');
  assert.equal(input.value, 'claude-config-default', 'default config model prefills the picker');
  const select = walk(f.dialogs[0].body).find((n) => n.selector === 'select.text');
  assert.equal(select.value, 'claude-config-default', 'matching configured candidate is selected');
  const chips = walk(f.dialogs[0].body).filter((n) => n.selector === 'button.btn.sm.chat-model-chip');
  assert.equal(chips.find((c) => c.attrs.dataset?.model === 'claude-config-default')?.attrs.dataset?.current, 'true');
  assert.equal(chips.find((c) => c.attrs.dataset?.model === 'claude-other')?.attrs.dataset?.current, undefined);

  // An observed model keeps precedence; the default is only an empty-state hint.
  const observedCatalog = { ...catalog, current: { observed: 'claude-observed', selection: '', default: 'claude-config-default', effort: '' } };
  const observed = modelDialogFixture(observedCatalog);
  await observed.scope.switchModel(observed.chat, observed.context);
  const observedBody = JSON.stringify(observed.dialogs[0].body);
  assert.doesNotMatch(observedBody, /默认配置模型：claude-config-default/);
  assert.match(observedBody, /最近报告模型：claude-observed/);

  // An invalid default ID is never prefilled or shown.
  const invalidCatalog = { ...catalog, current: { observed: '', selection: '', default: 'bad model!', effort: '' }, candidates: [] };
  const invalid = modelDialogFixture(invalidCatalog);
  await invalid.scope.switchModel(invalid.chat, invalid.context);
  const invalidBody = JSON.stringify(invalid.dialogs[0].body);
  assert.doesNotMatch(invalidBody, /bad model!/);
  assert.equal(walk(invalid.dialogs[0].body).find((n) => n.selector === 'input.text').value, '');
});
