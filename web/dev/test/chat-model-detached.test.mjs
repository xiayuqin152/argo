// Execute the real terminal-list removal, model retry and pane adoption against
// private in-memory DOM/transport adapters; never create a terminal or browser.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { pathToFileURL } from 'node:url';
import { removeEven } from '../../js/split-model.js';
import { sameLogicalFocusTarget } from '../../js/focus.js';

const read = name => fs.readFileSync(path.join(process.cwd(), name), 'utf8');
const load = name => import(pathToFileURL(path.join(process.cwd(), 'web/js', name)));
const { HostScopedMap, activeHostID, resourceKey, setActiveHost, setHostDirectory } = await load('host-client.js');
const { validTerminalList } = await load('layout-model.js');
const { revisitList } = await load('revisit-model.js');
const model = await load('chat-model-model.js');
const delivery = await load('delivery-model.js');
const drop = await load('drop-format.js');
const quote = await load('agent-chat-quote.js');
const clip = await load('clip-model.js');
const xfer = await load('xfer-format.js');
setHostDirectory([{ id: 'host-a', kind: 'local', state: 'online' }, { id: 'host-b', kind: 'local', state: 'online' }]);
setActiveHost('host-a');

const terminalSource = read('web/js/terminals.js');
const section = (start, end) => {
  const from = terminalSource.indexOf(start), to = terminalSource.indexOf(end, from);
  assert.ok(from >= 0 && to > from, start);
  return terminalSource.slice(from, to).replace(/^export /gm, '');
};
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
function element(selector = '', attrs, ...children) {
  if (attrs == null || typeof attrs !== 'object' || attrs.selector) { children.unshift(attrs); attrs = {}; }
  return { selector, attrs, children, textContent: '', value: attrs.value || '', disabled: false,
    selectionStart: 0, selectionEnd: 0, isConnected: true, classList: { add() {}, remove() {}, toggle() {} }, listeners: new Map(),
    addEventListener(name, fn) { this.listeners.set(name, fn); }, contains() { return false; },
    setAttribute() {}, replaceChildren(...nodes) { this.children = nodes; },
    focus() {}, blur() {}, setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; }, remove() {} };
}

for (const alreadyMounted of [false, true]) test(`terminal-list removal retry focuses Chat across a late sibling close (${alreadyMounted ? 'replacement already mounted in background' : 'new replacement control'})`, async () => {
  const identity = { engine: 'codex', run: 'run-A', session: 'native-A' };
  const oldInfo = { id: 'old-terminal', hostID: 'host-a', ws: 'shared', context: 'root:/repo', cwd: '/repo', alive: true };
  const newInfo = { ...oldInfo, id: 'new-terminal' };
  const values = new Map(), events = [], toasts = [], adoptions = [], focused = [], created = [];
  const storage = { getItem: key => values.get(key) || null, setItem: (key, value) => values.set(key, value) };
  const agent = { run: 'run-A', engine: 'codex', profile: 'Saved profile', state: 'done', usage: { model: 'observed' }, modelSelection: 'old' };
  const app = {
    get hostId() { return activeHostID(); }, wsId: 'shared',
    ws: { id: 'shared', roots: [{ path: '/repo' }] },
    terms: new HostScopedMap(undefined, [['old-terminal', oldInfo]]),
    ui: { ctx: 'root:/repo', contexts: { 'root:/repo': { active: 'tab-old', tabs: [{ id: 'tab-old', tree: { k: 'terminal', id: 'old-terminal' }, focus: 'terminal:old-terminal' }] } } },
    agents: { bound: () => new Map([['run-A', agent]]) },
  };
  const panes = new HostScopedMap(), termCtx = new HostScopedMap();
  const oldPane = { key: 'terminal:old-terminal', kind: 'terminal', hostID: 'host-a', ws: 'shared', id: 'old-terminal', ctx: 'root:/repo', info: oldInfo,
    agent: { run: 'run-A', engine: 'codex' }, released: false, el: element(), observeTerminal(info) { this.info = info; },
    dispose() { this.released = true; } };
  const pool = { panes: new Map([[resourceKey('host-a', 'terminal', 'old-terminal'), oldPane]]), get(key) { return this.panes.get(key) || null; } };
  const bus = { emit: (...args) => events.push(args) };
  const spaces = new Map(), frames = new Map();
  let frameId = 0;
  const flushFrames = () => {
    for (const [id, frame] of [...frames]) { frames.delete(id); frame(); }
  };
  const space = ctx => {
    if (!spaces.has(ctx)) spaces.set(ctx, { tabEls: new Map(), order: [] });
    return spaces.get(ctx);
  };
  let replacement = null;
  const scope = vm.createContext({
    // activate() records tab-switch timing; this fixture asserts focus and pane
    // ownership, not the performance marker, so the timing hook is a no-op stub.
    noteTabSwitch() {},
    ...model, ...delivery, ...drop, ...quote, ...clip, ...xfer, FormData, clearTimeout, setTimeout, AbortController,
    HostScopedMap, activeHostID, resourceKey, validTerminalList, revisitList, removeEven, sameLogicalFocusTarget,
    document: { querySelector: () => true, removeEventListener() {}, activeElement: null, body: element(), contains: () => false },
    window: { localStorage: storage, removeEventListener() {} },
    app, panes, termCtx, pool, bus,
    workspaceState: 'ready', settling: false, settlingIds: new Set(),
    contextExists: (_ws, ctx) => ctx === 'root:/repo', contextOf: () => 'root:/repo',
    ctxUi(key) { return app.ui.contexts[key] ||= { tabs: [], active: null, lastRoot: null }; },
    pruneMissingBroadcasts() {}, clearWorkspaceView() { panes.clear(); termCtx.clear(); }, carryFloatingLayout() {}, applyBroadcast() {}, reconcileBroadcast() {},
    renderWorkspaceNotice() {}, connectShown() {}, connectNext() {}, bgPump() {}, saveUiNow() {}, renderTabs() {},
    floating: null, spaces, space, isFloating: () => false, pendingNewTab: null, pendingNewTabs: new Map(),
    renderTab(ctx, tab) {
      const els = space(ctx).tabEls;
      if (!els.has(tab.id)) els.set(tab.id, element());
      els.get(tab.id).hidden = app.ui.contexts[ctx].active !== tab.id;
    },
    syncPaneCloseButtons() {}, renderEmpty() {},
    requestAnimationFrame(fn) { frames.set(++frameId, fn); return frameId; },
    cancelAnimationFrame(id) { frames.delete(id); },
    focusRef: () => ({ hostID: activeHostID(), wsID: app.wsId }),
    stillFocused: ref => ref.hostID === activeHostID() && ref.wsID === app.wsId,
    asksBeforeClose: () => false, closeRecordOf: () => null, forgetTerminal() {},
    broadcasts: new Set(), broadcastMeta: new Map(), broadcastWs: new Map(),
    PANE_TYPES: new Map([['terminal', { create(leaf, ctx) {
      assert.equal(leaf.id, newInfo.id);
      created.push(leaf.id);
      const p = { key: 'terminal:new-terminal', kind: 'terminal', hostID: 'host-a', ws: 'shared', id: newInfo.id, ctx, info: newInfo,
        agent: { run: 'run-A', engine: 'codex' }, el: element(), markSeen() {}, ensureOpen() {}, refit() {},
        focus() { focused.push(this.chat?.active ? 'input' : 'terminal'); if (this.chat?.active) this.chat.focus(); } };
      const c = Object.create(scope.AgentChat.prototype);
      Object.assign(c, { p, identity: { ...identity }, pending: [], attachments: [], draftCaret: null,
        input: Object.assign(element('textarea'), { focus() { focused.push('input'); scope.document.activeElement = this; } }),
        notice: element(), draftWarning: element(), terminalBtn: element(), chatBtn: element(), el: element(),
        navigation: { resume() {}, updateReady() {} }, renderAttachments() {}, resizeInput() {}, renderQuestion() {}, renderApprovals() {}, poll() {},
      });
      p.chat = c; replacement = c;
      pool.panes.set(resourceKey('host-a', 'terminal', p.id), p);
      return p;
    } }]]),
    h: element, icon: () => element(), visiblePane: () => true,
    toast: (...args) => { toasts.push(args); return element(); },
  });
  const helpers = ['const cur =', 'const T =', 'const poolKey =', 'const termKey =', 'const withHost =', 'const paneKey =', 'const leaves =', 'const leafKeys =', 'const treeHasKey =', 'const tabOf ='].map(start => {
    const from = terminalSource.indexOf(start), to = terminalSource.indexOf('\n', from);
    assert.ok(from >= 0 && to > from, start);
    return terminalSource.slice(from, to + 1);
  }).join('\n');
  vm.runInContext(helpers, scope);
  vm.runInContext(section('const visited =', '// The current workspace is shown from `visited`'), scope);
  vm.runInContext(section('function removeLeaf', '// saved layouts from before pane types'), scope);
  vm.runInContext(section('function migrate', 'const tabOf ='), scope);
  vm.runInContext(section('export function leaveWorkspace', '// N4: the list for a workspace shown from `visited` arrived.'), scope);
  vm.runInContext(section('function reconcile(', '// Replace the placeholder leaf'), scope);
  vm.runInContext(section('function tidyTabs', '// Replace the placeholder leaf of launch'), scope);
  vm.runInContext(section('export function addPane(', '// Move one pane'), scope);
  vm.runInContext(section('export function adoptTerminal(', '// Reuse existing panes'), scope);
  vm.runInContext(section('export function revealPane(', 'export const tabOfPane'), scope);
  vm.runInContext(section('function refitRevealedTab(', 'function mountedNode(')
    + section('function renderContext(', '// ---------- deferred focus ownership'), scope);
  vm.runInContext(section('let pendingFocusFrames =', '// Focus a terminal anywhere'), scope);
  vm.runInContext(section('async function closePane(', '// FT13-02')
    + section('function dropClosedPane(', '// FT16-02')
    + section('async function closeBatch(', 'const batchClosedToast'), scope);
  const realAdopt = scope.adoptTerminal;
  scope.adoptTerminal = (info, options) => { adoptions.push({ info, options }); return realAdopt(info, options); };
  const swapStart = terminalSource.indexOf('export function swapTerminal(');
  const swapEnd = terminalSource.indexOf('// The terminal is gone on the server:', swapStart);
  assert.ok(swapStart >= 0 && swapEnd > swapStart);
  vm.runInContext(terminalSource.slice(swapStart, swapEnd).replace('export function', 'function'), scope);
  vm.runInContext(terminalSource.match(/^export const allPanes = .*;$/m)[0].replace('export const', 'const') + '\nglobalThis.allPanes = allPanes;', scope);

  const chatSource = read('web/js/agent-chat.js').replace(/^import .*;\n/gm, '')
    .replace('export class AgentChat', 'class AgentChat').replace(/export function /g, 'function ')
    .replace("await import('./chat-model.js')", 'await globalThis.loadChatModel()');
  vm.runInContext(chatSource + '\nglobalThis.AgentChat = AgentChat;', scope);
  const chat = Object.create(scope.AgentChat.prototype);
  Object.assign(chat, {
    p: oldPane, identity, pending: [], attachments: [], uploading: 0,
    input: Object.assign(element('textarea'), { value: 'private draft', selectionStart: 3, disabled: false }),
    composer: element(), notice: element(), draftWarning: element(), modelBtn: element(), sendBtn: element(), attachBtn: element(),
    navigation: { updateReady() {}, dispose() {} }, seq: 0, toggle: element(), el: element(),
    observer: { disconnect() {} }, resizeObserver: { disconnect() {} },
    unbindIme() {}, unsub() {}, unsubApproval() {}, resizeInput() {}, renderAttachments() { this.updateComposer(); }, focus() {},
  });
  oldPane.chat = chat;
  panes.set(oldPane.key, oldPane);
  termCtx.set(oldPane.id, oldPane.ctx);
  const response = deferred(), entered = deferred();
  chat.api = {
    agent: async () => agent,
    modelTiers: async () => ({ tiers: [] }),
    restartAgent: async () => { entered.resolve(); return response.promise; },
  };
  scope.modal = async () => 'fixture-new-model';
  scope.defaultSize = () => ({ cols: 80, rows: 24 });
  const modelSource = read('web/js/chat-model.js').replace(/^import .*;\n/gm, '').replace('export async function', 'async function');
  vm.runInContext(modelSource + '\nglobalThis.switchChatModel = switchChatModel;', scope);
  scope.loadChatModel = async () => ({ switchChatModel: scope.switchChatModel });

  const first = chat.changeModel();
  await entered.promise;
  assert.equal(scope.showWorkspace([]), true, 'the authoritative empty list applies');
  assert.equal(panes.get(oldPane.key), undefined, 'the old pane is detached by the real list path');
  assert.equal(app.ui.contexts['root:/repo'].tabs.length, 0, 'its old leaf is removed');
  response.reject(Error('fixture launch failed'));
  await first;
  assert.equal(chat.failedModelSwitch.model, 'fixture-new-model');
  assert.equal(toasts.length, 1, 'the detached Chat exposes the failure outside its removed pane');
  assert.equal(toasts[0][1], 'err');
  assert.equal(toasts[0][2].action.label, '重试');

  const layout = app.ui.contexts[app.ui.ctx];
  layout.tabs.push({ id: 'tab-other', tree: { k: 'terminal', id: 'other-terminal' }, focus: 'terminal:other-terminal' });
  layout.active = 'tab-other';
  scope.renderContext(app.ui.ctx);
  let posts = 0;
  chat.api.agent = async () => { throw Object.assign(Error('detail gone'), { status: 404 }); };
  chat.api.restartAgent = async (run, body) => {
    posts++; assert.equal(run, 'run-A'); assert.equal(body.model, 'fixture-new-model'); assert.equal(body.target, identity);
    if (alreadyMounted) {
      // The terminal event arrives before the POST response. Background
      // adoption and repeated default adoption must not select this tab.
      const mounted = realAdopt(newInfo, { placement: 'tab', focus: false });
      assert.equal(realAdopt(newInfo), mounted);
      assert.equal(layout.active, 'tab-other');
      assert.equal(space(app.ui.ctx).tabEls.get('tab-terminal-new-terminal').hidden, true);
      assert.equal(focused.length, 0);
    }
    return { terminal: newInfo, resumed: true };
  };
  for (const boundary of ['host', 'workspace', 'native']) {
    if (boundary === 'host') setActiveHost('host-b');
    if (boundary === 'workspace') app.wsId = 'other';
    if (boundary === 'native') chat.identity = { ...identity, session: 'other-native' };
    await toasts[0][2].action.run();
    assert.equal(posts, 0, `${boundary} cannot restart through the old action`);
    assert.equal(adoptions.length, 0, `${boundary} cannot adopt or steal focus`);
    assert.equal(focused.length, 0);
    if (boundary === 'host') setActiveHost('host-a');
    if (boundary === 'workspace') app.wsId = 'shared';
    if (boundary === 'native') chat.identity = identity;
  }
  // A sibling close started with the old keyboard owner. While its DELETE
  // awaits, the real retry adopts/reveals Chat and gives the new composer focus.
  const closing = deferred(), closeEntered = deferred();
  const sibling = { id: 'other-terminal', key: 'terminal:other-terminal', kind: 'terminal',
    ctx: app.ui.ctx, hostID: 'host-a', info: { alive: false }, el: element(),
    dispose() { this.el.isConnected = false; }, ensureOpen() {}, refit() {} };
  panes.set(sibling.key, sibling);
  scope.document.activeElement = sibling.el;
  scope.apiFor = () => ({ deleteTerminal: async id => {
    assert.equal(id, sibling.id); closeEntered.resolve(); await closing.promise;
  } });
  const pendingClose = scope.closeBatch([sibling.key], 'tab');
  await closeEntered.promise;
  try {
    await toasts[0][2].action.run();
    flushFrames(); // The ordinary adopt/reveal frame may focus its own Chat.
  } finally { closing.resolve(); await pendingClose; }
  const focusBeforeCloseFrame = [...focused];
  replacement.input.setSelectionRange(2, 7);
  flushFrames();
  assert.deepEqual(focused, focusBeforeCloseFrame, 'late close cannot refocus the newly adopted Chat composer');
  assert.equal(scope.document.activeElement, replacement.input);
  assert.deepEqual([replacement.input.selectionStart, replacement.input.selectionEnd], [2, 7]);
  assert.equal(panes.has(sibling.key), false);
  assert.equal(posts, 1);
  assert.equal(chat.failedModelSwitch, null);
  assert.equal(adoptions.length, 1);
  assert.deepEqual({ ...adoptions[0].options }, { placement: 'tab', focus: true });
  assert.equal(scope.allPanes().some(p => p.id === newInfo.id), true, 'the successful terminal is mounted');
  assert.equal(scope.allPanes().some(p => p.id === oldPane.id), false);
  assert.deepEqual(created, [newInfo.id], 'the event/POST race reuses one pane');
  const selected = layout.tabs.find(tab => tab.id === layout.active);
  assert.equal(selected?.tree?.id, newInfo.id, 'successful retry selects the replacement tab before focusing Chat');
  assert.equal(selected.focus, 'terminal:new-terminal');
  assert.equal(layout.tabs.length, 1, 'closing the sibling leaves exactly one adopted tab');
  assert.equal(space(app.ui.ctx).tabEls.get(selected.id).hidden, false, 'the replacement tab is visible');
  assert.equal(space(app.ui.ctx).tabEls.has('tab-other'), false, 'the closed sibling tab is removed');
  assert.ok(replacement, 'adoption creates the replacement Chat');
  assert.equal(replacement.pending, chat.pending);
  assert.equal(replacement.resumedDraft.text, 'private draft');
  assert.equal(replacement.resumedDraft.session, identity.session);
  assert.match(replacement.notice.textContent, /已按 fixture-new-model 恢复原会话/);
  assert.equal(replacement.active, true);
  assert.equal(scope.document.activeElement, replacement.input, 'keyboard focus reaches the new composer');
  assert.equal(focused.at(-1), 'input');
  replacement.restoreDraft();
  assert.equal(replacement.input.value, 'private draft', 'the original owner draft restores in the new Chat');
  assert.equal(events.filter(([name]) => name === 'agents-changed').length, 2, 'retry and sibling close each publish their existing refresh');

  await toasts[0][2].action.run();
  assert.equal(posts, 1, 'replaying the consumed failure action never restarts again');
  assert.equal(toasts.length, 1);
});
