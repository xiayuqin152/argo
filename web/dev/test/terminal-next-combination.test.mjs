import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { teamFixture } from '../team-workspace-fixture.mjs';
import * as history from '../../js/agent-history-model.js';
import { vaultKey } from '../../js/session-vault-model.js';
import * as closed from '../../js/termclosed-model.js';
import { removeEven } from '../../js/split-model.js';
import { sameLogicalFocusTarget } from '../../js/focus.js';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { SearchAddon } from '../../js/termsrch-addon.js';
import { SearchCancelled } from '../../js/termsrch-client.js';
import { TermFlow } from '../../js/termflow.js';
import { NodeSearchWorker } from '../termsrch-worker-node.mjs';
import { stubSelection } from '../termsrch-selection-stub.mjs';
import * as chatModel from '../../js/chat-model-model.js';

const source = fs.readFileSync(process.env.LOOM_TERMINAL_COMBINATION_SOURCE || new URL('../../js/terminals.js', import.meta.url), 'utf8');
const historySource = fs.readFileSync(new URL('../../js/agent-history.js', import.meta.url), 'utf8');
const section = (code, start, end) => {
  const from = code.indexOf(start), to = code.indexOf(end, from);
  assert.ok(from >= 0 && to > from, start);
  return code.slice(from, to).replace(/^export /gm, '');
};
const write = (term, text) => new Promise(resolve => term.write(text, resolve));
const options = { caseSensitive: true, decorations: { matchBackground: '#ff0', activeMatchBackground: '#f00' } };
const workers = [];
const factory = () => { const worker = new NodeSearchWorker(); workers.push(worker); return worker; };

function terminal(t) {
  const term = new Terminal({ cols: 40, rows: 4, allowProposedApi: true });
  stubSelection(term);
  const owned = [];
  const addon = new SearchAddon({ deadline: 1500, workerFactory: () => { const worker = factory(); owned.push(worker); return worker; } });
  term.loadAddon(addon);
  t.after(async () => {
    term.dispose();
    for (const worker of owned) {
      assert.equal(worker.terminated, true);
      await worker.exited;
    }
  });
  return { term, addon };
}

async function fixture(t) {
  const dom = await teamFixture({ members: [] });
  const { h, morph } = dom.util, { document } = dom.context;
  const list = h('div.ahp-list'); document.body.append(list);
  const requests = [], events = [], frames = new Map(), deletes = [];
  const ui = { active: 'tab', tabs: [{ id: 'tab', tree: { k: 'terminal', id: 'keep' }, focus: 'terminal:keep' }] };
  const panes = new Map();
  const keep = h('div.keep'); document.body.append(keep);
  panes.set('terminal:keep', { key: 'terminal:keep', kind: 'terminal', ctx: 'ctx', el: keep, focus: () => keep.focus() });
  let historyRecords = [], deleteHook = async () => {};
  const context = {
    ...history, ...closed, sameLogicalFocusTarget, removeEven, h, morph, vaultKey, document, listEl: list,
    rows: [], sort: 'updated', selectedKey: '', collapsed: new Set(), resultQuery: 'needle',
    currentHost: () => 'host-a', hostIsActive: () => true, sessionDragAttrs: () => ({}),
    sessionFavoriteButton: () => null, timeTag: () => null, cliLogo: () => '', icon: () => '',
    bus: { emit: (...args) => events.push(args) }, showMore() {}, resumeSession() {}, emptyNode: () => h('p', 'Empty'),
    panes, spaces: new Map(), termCtx: new Map(), app: { wsId: 'ws', agents: new Map(), terms: new Map() },
    apiFor: host => ({
      resumeSession: async (id, body) => { requests.push({ host, id, body }); return { id: 'reopened-' + requests.length, unmanaged: { engine: body.engine, session: { id, source: body.source } } }; },
      deleteTerminal: async id => { deletes.push(id); await deleteHook(id); },
    }),
    forgetClosed: rec => { historyRecords = historyRecords.filter(item => item.id !== rec.id); },
    recordClosedPane: (pane, key, rec) => { historyRecords = closed.recordClosed(historyRecords, rec); },
    activeHostID: () => 'host-a', withHost: (info, hostID) => ({ ...info, hostID }), size: () => ({ cols: 40, rows: 4 }),
    errorLine: error => error.message, raceOfRun: () => '', placementOf: () => null,
    tabOf: () => ui.tabs[0], ctxUi: () => ui, T: () => ui, cur: () => 'ctx',
    paneKey: leaf => `${leaf.k}:${leaf.id}`, focusRef: () => ({ hostID: 'host-a', wsID: 'ws' }), stillFocused: () => true,
    asksBeforeClose: () => false, forgetTerminal() {}, broadcasts: new Set(), broadcastMeta: new Map(), broadcastWs: new Map(),
    saveUiNow() {}, reconcileBroadcast() {}, renderContext() {}, focusEmpty() {},
    requestAnimationFrame: callback => { const id = frames.size + 1; frames.set(id, callback); return id; },
    cancelAnimationFrame: id => frames.delete(id), newClosedId: () => 'batch',
  };
  vm.runInNewContext(
    section(historySource, 'function rowAction(', '\nfunction emptyNode(')
    + section(historySource, 'function paintRows(', '\nfunction paintLive(')
    + section(source, 'function closeRecordOf(', '\nfunction recordClosedPane(')
    + section(source, 'async function startReopen(', '\n// The list button and the shortcut')
    + section(source, 'const leaves =', 'function replaceLeaf')
    + section(source, 'let pendingFocusFrames =', 'export const focusCurrent')
    + section(source, 'async function closePane(', '// FT13-02')
    + section(source, 'function dropClosedPane(', '// FT16-02')
    + section(source, 'async function closeBatch(', 'const batchClosedToast')
    + '\nObject.assign(this, { paintRows, closeRecordOf, startReopen, closePane, closeBatch, focusActive });', context);
  return { ...dom, document, list, context, requests, events, deletes, ui, panes, keep,
    render(rows) { context.rows = rows; context.paintRows(); },
    records: () => historyRecords,
    setDeleteHook(hook) { deleteHook = hook; },
    flushFrames() { for (const callback of frames.values()) callback(); frames.clear(); },
  };
}

test('46 × 47 × 30: source A refresh/detail/reopen and batch close retain search focus', async t => {
  const f = await fixture(t);
  const session = source => ({ engine: 'codex', id: 'shared', source, ws: 'ws', project: 'p', title: source, messages: 1 });
  const first = session('source-A'), second = session('source-B');
  f.render([first, second]);
  const rowA = f.list.querySelectorAll('.ahp-row')[0];
  f.dispatch(rowA, 'click');
  f.render([{ ...second, title: 'B latest' }, { ...first, title: 'A latest' }]);
  assert.equal(f.list.querySelectorAll('.ahp-row').find(node => node.textContent.includes('A latest')), rowA);
  f.dispatch(rowA, 'keydown', { key: 'Enter' });
  const opened = f.events.at(-1)[1];
  assert.equal(opened.session.source, 'source-A');
  assert.equal(opened.session.title, 'A latest');
  assert.equal(opened.query, 'needle');
  const stale = rowA.querySelectorAll('button').find(node => node.getAttribute('aria-label') === '查看记录');
  f.render([{ ...second, title: 'B only' }]);
  f.dispatch(stale, 'click');
  assert.equal(f.events.at(-1)[1].session.source, 'source-A');
  f.dispatch(f.list.querySelector('.ahp-row'), 'keydown', { key: 'Enter' });
  assert.equal(f.events.at(-1)[1].session.source, 'source-B');

  const live = terminal(t);
  await write(live.term, 'needle from source A');
  assert.equal(await live.addon.findNext('needle', options), true);
  assert.equal(live.term.getSelection(), 'needle');
  const makePane = (id, selected) => ({ kind: 'terminal', id, key: 'terminal:' + id, ctx: 'ctx', hostID: 'host-a',
    info: { alive: false, cwd: '/fixture', unmanaged: { engine: selected.engine, session: { id: selected.id, source: selected.source } } },
    label: () => selected.title, dispose() { this.disposed = true; if (id === 'A') live.term.dispose(); } });
  const paneA = makePane('A', opened.session), paneB = makePane('B', second);
  for (const pane of [paneA, paneB]) f.panes.set(pane.key, pane);
  f.ui.tabs[0].tree = { d: 'h', a: { k: 'terminal', id: 'A' }, b: { d: 'h', a: { k: 'terminal', id: 'B' }, b: { k: 'terminal', id: 'keep' } } };
  const captured = f.context.closeRecordOf(paneA, paneA.key);
  assert.equal(captured.source, 'source-A');
  let release;
  f.setDeleteHook(() => new Promise(resolve => { release = resolve; }));
  const oldClose = f.context.closePane(paneA.key, { ask: false });
  const replacement = makePane('A', second);
  f.panes.set(paneA.key, replacement);
  release(); await oldClose;
  assert.equal(f.panes.get(paneA.key), replacement);
  assert.equal(replacement.disposed, undefined);
  assert.equal(f.records()[0].source, 'source-A');
  f.panes.set(paneA.key, paneA);
  f.setDeleteHook(async () => {});
  await f.context.closePane(paneA.key, { ask: false });
  const rec = f.records()[0];
  assert.equal(rec.source, 'source-A');
  const reopened = await f.context.startReopen(rec, 'ws', 'ctx', 'host-a');
  assert.equal(f.requests[0].body.source, 'source-A');
  assert.equal(f.requests[0].id, 'shared');
  const fresh = terminal(t);
  assert.notEqual(fresh.addon.client, live.addon.client);
  assert.equal(fresh.addon.lastRead, undefined);
  assert.equal(await fresh.addon.findNext('needle', options), false);
  const again = makePane(reopened.info.id, first); f.panes.set(again.key, again);
  f.ui.tabs[0].tree = { d: 'h', a: { k: 'terminal', id: again.id }, b: f.ui.tabs[0].tree };
  const search = f.util.h('input.search'); f.document.body.append(search);
  f.keep.focus();
  f.setDeleteHook(async id => { if (id === again.id) search.focus(); });
  assert.equal(await f.context.closeBatch([again.key, paneB.key], 'others'), 2);
  f.flushFrames();
  assert.equal(f.document.activeElement, search);
  assert.equal(f.panes.get('terminal:keep').el, f.keep);
  assert.deepEqual(new Set(f.records().map(rec => rec.source)), new Set(['source-A', 'source-B']));
});

async function exitOnlyLifecycle(t, event) {
  assert.equal(event.type, 'exit'); assert.equal(event.code, 17);
  const f = await fixture(t), live = terminal(t);
  await write(live.term, 'retained safe needle');
  assert.equal(await live.addon.findNext('needle', options), true);
  const pending = live.addon.findNext('needle', options);
  const rejection = assert.rejects(pending, SearchCancelled);
  let callbacks;
  const sandbox = {
    LiveSocket: class { constructor(path, handlers) { callbacks = handlers; } }, clientFor: () => ({}),
    hostRoute: value => value, withHost: value => value, activeHostID: () => 'host-a',
    termStat: () => ({ msgs: 0 }), unmanagedSignature: value => value ? 'manual' : '',
    renderTabs() {}, reconcileBroadcast() {}, tabOf: () => null, bus: { emit() {} },
  };
  const methods = vm.runInNewContext('({' + section(source, '  connect() {', '  // Writes into xterm') + '})', sandbox);
  const flow = new TermFlow({ write() { assert.fail('exit-only cannot write bytes'); }, ack() {}, reset() {}, resize() {}, ready() {} });
  const pane = { term: live.term, searchAddon: live.addon, flow, id: 'old', hostID: 'host-a', ctx: 'ctx', syncing: true,
    info: { alive: true, unmanaged: { engine: 'codex', session: { id: 'shared', source: 'source-A' } } },
    showBanner() {}, update() {}, label: () => 'A' };
  methods.connect.call(pane);
  callbacks.onOpen();
  callbacks.onText(event);
  await rejection;
  assert.equal(pane.info.alive, false);
  assert.equal(pane.syncing, false);
  assert.equal(pane.searchAddon.client.pending, null);
  assert.equal(pane.searchAddon.reader, null);
  assert.equal(pane.searchAddon._decorationManager._highlightDecorations.length, 0);
  assert.equal(await live.addon.findNext('UNSAFE_NEEDLE', options), false);
  const rec = f.context.closeRecordOf(pane, 'terminal:old');
  assert.equal(rec.source, 'source-A');
  const reopened = await f.context.startReopen(rec, 'ws', 'ctx', 'host-a');
  assert.equal(reopened.info.unmanaged.session.source, 'source-A');
  live.term.dispose();
  const fresh = terminal(t);
  const freshFlow = new TermFlow({ write(bytes, done) { fresh.term.write(bytes, done); },
    ack() {}, reset() { fresh.term.reset(); }, resize() {}, ready() {} });
  freshFlow.open();
  assert.notEqual(freshFlow, flow);
  assert.equal(freshFlow.since(), null);
  assert.equal(freshFlow.snapshot({ offset: 0, end: 0, cols: 40, rows: 4 }), true);
  await write(fresh.term, '');
  assert.equal(freshFlow.stats.resumes, 0);
  assert.equal(await fresh.addon.findNext('needle', options), false);
  await write(fresh.term, 'fresh source A');
  assert.equal(await fresh.addon.findNext('fresh', options), true);
  assert.notEqual(fresh.addon.client.worker, live.addon.client.worker);
}

test('43 × 30 × 46: synthetic exit-only lifecycle unit test cancels search and reopens fresh', async t => {
  await exitOnlyLifecycle(t, { type: 'exit', code: 17 });
});

if (process.env.LOOM_TERMINAL_BRIDGE_OUT) {
  test('43 × 30 × 46: real Go JSON exit-only bridge cancels search and reopens fresh', async t => {
    const event = JSON.parse(fs.readFileSync(process.env.LOOM_TERMINAL_BRIDGE_OUT, 'utf8'));
    await exitOnlyLifecycle(t, event);
  });
}

test('source reopen Chat keeps target identity and rejects an old same-ID action after rebinding', async t => {
  const f = await fixture(t);
  const identity = { engine: 'codex', run: 'run-A', session: 'shared' };
  const agentChatSource = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8');
  const methods = vm.runInNewContext('(class {' + section(agentChatSource, '  sessionContext()', '  resetSessionActions()') + '}).prototype');
  const chat = Object.assign(Object.create(methods), { identity, p: { hostID: 'host-a', ws: 'ws', agent: { run: 'run-A' } },
    pending: [], uploading: 0, notice: {}, modelBtn: f.util.h('button'), modelDraftOwner: context => context,
    invalidateSession() { this.identity = null; } });
  const context = chat.sessionContext();
  const requests = [];
  const sentinel = Error('fixture rejects before any CLI launch');
  chat.api = {
    agent: async () => ({ profile: 'fixture', engine: 'codex' }), modelTiers: async () => ({ tiers: [] }),
    restartAgent: async (run, body) => { requests.push({ run, body }); throw sentinel; },
  };
  let rebind = true;
  const sandbox = { ...chatModel, activeHostID: () => 'host-a', app: { wsId: 'ws', agents: { bound: () => new Map() } },
    h: f.util.h, icon: () => '', defaultSize: () => ({ cols: 40, rows: 4 }),
    modal: async () => {
      if (rebind) { chat.identity = { engine: 'codex', run: 'run-B', session: 'shared' }; chat.p.agent.run = 'run-B'; }
      return 'fixture-model';
    } };
  const modelSource = fs.readFileSync(new URL('../../js/chat-model.js', import.meta.url), 'utf8');
  vm.runInNewContext(modelSource.replace(/^import .*;\n/gm, '').replace('export async function', 'async function')
    + '\nthis.switchModel = switchChatModel;', sandbox);
  await sandbox.switchModel(chat, context);
  assert.equal(requests.length, 0);
  rebind = false; chat.identity = identity; chat.p.agent.run = 'run-A';
  await assert.rejects(sandbox.switchModel(chat, context), error => error === sentinel);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].body.target, identity);
  assert.equal(requests[0].body.force, false);
  assert.equal(chat.failedModelSwitch.context.identity, identity);
  fs.writeFileSync(new URL('../../../research/terminal-next-combination/chat-target.json', import.meta.url), JSON.stringify(requests[0]) + '\n');
});
