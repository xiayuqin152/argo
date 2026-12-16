// The status bar retains host-scoped live announcements and the capacity
// item's attention target after removal of its visible all-project counts.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';
import { agentSummary, hostAgentSummary, hostAgentCards } from '../../js/statusbar-agents-model.js';
import { HostScopedMap } from '../../js/host-client.js';
import { setAskingCounts } from '../../js/agentstate.js';
import { createAnnouncer } from '../../js/announce-model.js';
import { createDOM } from './support/overlay-dom.mjs';

const now = Date.UTC(2026, 10, 6, 9, 0);
const ago = (min) => new Date(now - min * 60000).toISOString();
const card = (run, state, extra = {}) => ({ run, title: run, state, stateStartedAt: ago(1), ...extra });
test('the capacity item lands on the Agent needing attention most', () => {
  const cards = [
    card('idle', 'done'),
    card('work', 'working', { title: '跑单测' }),
    card('seen', 'done', { unread: true, title: '改文档' }),
    card('stuck', 'working', { stuck: { suspected: true, reason: 'loop' }, title: '修构建' }),
    card('fail', 'error', { title: '发布' }),
    card('ask', 'waiting', { title: '选方案' }),
  ];
  const manual = [{ terminal: 't1', engine: 'codex', title: '', name: '', state: 'unknown', stateText: '未托管，状态未知' }];
  const s = agentSummary(cards, manual, now);
  assert.equal(s.top, 'ask');
  assert.equal(agentSummary([card('w', 'working')], [], now).top, 'w');
  assert.equal(agentSummary([], manual, now).top, 'unmanaged:t1');
  assert.equal(agentSummary([], [], now).top, null);
});

test('a hand-started Agent waiting for input outranks a managed idle Agent', () => {
  const s = agentSummary([card('idle', 'done')], [{ terminal: 'manual', title: '手动 Codex', state: 'waiting', stateText: '等你回答', attention: 5 }], now);
  assert.equal(s.top, 'unmanaged:manual');
});

test('equal attention keeps the existing landing target', () => {
  const cards = Array.from({ length: 15 }, (_, i) => card('r' + i, 'working'));
  const s = agentSummary(cards, [], now);
  assert.equal(s.top, 'r0');
});

test('host summary spans every workspace and deduplicates managed/manual terminals', () => {
  const working = card('build-api', 'working', { ws: 'api', terminal: 'managed' });
  const done = card('review-web', 'done', { ws: 'web', unread: true });
  const byWs = new Map([['api', [working]], ['web', [done]], ['empty', []]]);
  const cli = (id, ws, state, alive = true) => ({ id, ws, alive, unmanaged: { engine: 'codex', state } });
  const s = hostAgentSummary(byWs, [
    cli('managed', 'api', 'working'), // the managed card owns its terminal
    cli('manual', 'web', 'waiting'),
    cli('unknown', 'third-workspace', 'unknown'),
    cli('ended', 'web', 'working', false),
    { id: 'shell', ws: 'empty', alive: true },
  ], now);
  assert.deepEqual(s.cards, [working, done]);
  assert.deepEqual(s.manual.map((a) => a.terminal), ['manual', 'unknown']);
  assert.equal(s.top, 'unmanaged:manual');
  assert.equal(byWs.get('api')[0], working, 'the shared card remains the live object');
  assert.deepEqual(hostAgentSummary(new Map(), [], now), { cards: [], manual: [], top: null });
});

test('host-scoped caches isolate equal workspace, run and terminal ids when focus moves', () => {
  let host = 'a';
  const byWs = new HostScopedMap(() => host);
  const terminals = new HostScopedMap(() => host);
  byWs.set('same-workspace', [card('same-run', 'working', { terminal: 'same-terminal' })]);
  terminals.set('all', [{ id: 'manual', alive: true, unmanaged: { engine: 'codex', state: 'waiting' } }]);
  host = 'b';
  assert.deepEqual(hostAgentSummary(byWs, terminals.get('all'), now), { cards: [], manual: [], top: null });
  byWs.set('same-workspace', [card('same-run', 'error', { terminal: 'same-terminal' })]);
  terminals.set('all', [{ id: 'same-terminal', alive: true, unmanaged: { engine: 'codex', state: 'working' } }]);
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).top, 'same-run');
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).manual.length, 0);
  host = 'a';
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).top, 'unmanaged:manual');
  assert.equal(hostAgentSummary(byWs, terminals.get('all'), now).cards[0].state, 'working');
});

test('completed questions share the existing waiting rule, including its user switch', () => {
  const asking = card('question', 'done', { unread: true, endsAsking: '继续吗？' });
  const failed = card('failed', 'error');
  assert.equal(agentSummary([failed, asking], [], now).top, 'question');
  try {
    setAskingCounts(false);
    assert.equal(agentSummary([failed, asking], [], now).top, 'failed');
  } finally { setAskingCounts(true); }
  assert.equal(agentSummary([failed, { ...asking, interrupted: true }], [], now).top, 'failed');
  assert.equal(agentSummary([failed, { ...asking, unread: false }], [], now).top, 'failed');
});

test('host-wide managed and manual transitions remain available for live announcements', () => {
  const working = card('build', 'working', { ws: 'background' });
  const terminals = [{ id: 'manual', alive: true, unmanaged: { engine: 'codex', state: 'working' } }];
  const byWs = new Map([['background', [working]]]);
  const announce = createAnnouncer();
  const snapshot = () => {
    const { cards, manual } = hostAgentSummary(byWs, terminals, now);
    return { conn: 'ok', agents: [
      ...cards.map((a) => ({ key: a.run, name: a.title, state: a.state })),
      ...manual.map((a) => ({ key: a.terminal, name: a.engine, state: a.state })),
    ] };
  };
  assert.deepEqual(announce(snapshot(), now), []);
  working.state = 'done';
  terminals[0].unmanaged.state = 'waiting';
  assert.deepEqual(announce(snapshot(), now + 1), ['build 完成', 'codex 等你回答']);
});

test('host summary drops superseded released/exited managed cards when a live unmanaged CLI takes the terminal', () => {
  for (const marker of [{ released: true }, { endReason: 'exit' }, { exitCode: 0 }]) {
    const superseded = card('old-run', 'error', { ws: 'api', terminal: 't-shared', ...marker });
    const active = card('live-run', 'working', { ws: 'api', terminal: 't-active' });
    const byWs = new Map([['api', [superseded, active]]]);
    const terminals = [
      { id: 't-shared', ws: 'api', alive: true, unmanaged: { engine: 'claude', state: 'waiting', attention: 5 } },
      { id: 't-active', ws: 'api', alive: true, unmanaged: { engine: 'codex', state: 'waiting', attention: 5 } },
    ];
    const s = hostAgentSummary(byWs, terminals, now);
    assert.deepEqual(s.cards.map((a) => a.run), ['live-run'], JSON.stringify(marker));
    assert.deepEqual(s.manual.map((a) => a.terminal), ['t-shared'], JSON.stringify(marker));
    assert.equal(s.top, 'unmanaged:t-shared');
  }
});

test('r10-web-sb-07: statusbar updates rtt/hostres in place via patch.same fast-path, skips visual render on agents/agent-terminals ticks, and computes top lazily on click', async () => {
  const dom = createDOM();
  dom.Node.prototype.after = function (...nodes) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    for (const n of nodes) { parent.childNodes.splice(at + 1, 0, n); n.parentNode = parent; }
  };
  dom.Node.prototype.insertBefore = function (node, ref) {
    if (node.parentNode) node.remove();
    const at = ref ? this.childNodes.indexOf(ref) : -1;
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  let isEqualCalls = 0;
  dom.Node.prototype.isEqualNode = function () { isEqualCalls++; return false; };
  const counts = new Map();
  let rtt = 25, cpu = 18;
  const overviewCalls = [];
  let summaryTopCalls = 0;
  const app = { wsId: 'w1', ws: { id: 'w1', name: 'Workspace', roots: [] }, ui: { ctx: 'root:/r' }, git: new Map(), agentsByWs: new Map([['w1', [card('r1', 'working')]]]), pageHostName: 'local' };
  const bar = dom.document.createElement('footer');
  dom.document.body.append(bar);
  const context = vm.createContext({
    ...dom, console, navigator: { platform: 'Linux' }, CSS: { escape: String },
    setTimeout: (fn) => { fn(); return 0; }, clearTimeout() {}, setInterval: () => 0, clearInterval() {},
  });
  const utilSrc = await fs.readFile(new URL('../../js/util.js', import.meta.url), 'utf8');
  const sbSrc = await fs.readFile(new URL('../../js/statusbar.js', import.meta.url), 'utf8');
  const noop = () => {};
  const modules = new Map();
  const special = {
    './state.js': { app },
    './host-client.js': { activeHostID: () => 'h1', hostDirectory: () => ({ list: () => [] }), pageHostID: () => 'h1' },
    './hosts.js': { hostViews: () => [], hostView: () => null, hostAction: noop, readRouter: noop, routerProblem: () => '' },
    './host-auth.js': { authFailed: () => false },
    './hosts-model.js': { stateText: () => '', summarize: () => null, statusLine: () => '' },
    './api.js': { connection: () => 'ok', connectionDetail: () => ({ state: 'ok' }), api: {} },
    './bridge.js': { post: noop },
    './link.js': { linkRtt: () => rtt, linkUnknown: () => false, linkExhausted: () => false, linkDetail: () => ({}), rttValues: () => [rtt] },
    './rtt-model.js': { rttStats: () => null, rttSummary: () => '' },
    './terminals.js': { broadcastSummary: () => null, focusedPane: () => null },
    './statusbar-agents-model.js': {
      hostAgentCards,
      agentSummary: (...args) => { summaryTopCalls++; return agentSummary(...args); },
    },
    './overview.js': { openOverview: (opts) => overviewCalls.push(opts), overviewOpen: () => false, closeOverview: noop },
    './commands.js': { run: noop },
    './contexts.js': { contextLabel: () => ({ name: 'main' }), contextRoots: () => [], parseKey: () => ({}) },
    './index-warning.js': { indexWarning: () => null, indexReady: () => ({ text: '', title: '' }) },
    './hostres.js': { hostResources: () => ({ cpu }), ownLevels: () => ({}) },
    './hostmon-model.js': { barReading: (hr) => ({ text: `CPU ${hr.cpu}%`, title: `CPU ${hr.cpu}%`, level: '' }), hostChoicesForPage: () => [], hostChoiceFor: () => null },
    './monitor.js': { openMonitor: noop },
    './ports.js': { portsItem: () => null },
    './press.js': { deferRender: () => false },
    './perf.js': { count: (k) => counts.set(k, (counts.get(k) || 0) + 1) },
    './usagestats.js': { usageIndicator: () => null },
    './health-warnings.js': { healthWarnings: () => [], warningMenuItems: () => [], retryWarning: noop, retriesInFlight: () => false },
    './digest.js': { digestHintItem: () => null },
    './ui.js': { contextMenu: noop, toast: noop, backgroundJobs: () => [] },
    './git-op.js': { gitOpBadge: () => null },
    './reconnect.js': { manualReconnect: noop },
    './bgtasks.js': { bgTasks: () => [], openBgTask: noop, bgCapacity: () => ({ active: 1, max: 4 }) },
    './bgtasks-model.js': { waitingItem: () => null, capacityText: () => '后台 1/4' },
    './leave.js': { leaveItem: () => null },
    './announce-model.js': { createAnnouncer },
    './presentation.js': { presenting: () => false, setPresenting: noop },
    './sidebar.js': { agentTerminals: () => [] },
    './keep-awake.js': { setKeepAwakeMode: noop },
    './keep-awake-model.js': { keepAwakeState: () => null, keepAwakeStatusText: () => '' },
    './page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    './clis.js': { cliIcon: () => '' },
    './cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    './fuzzy.js': { fuzzy: noop },
    './time-text.js': { whenText: () => '', relText: () => '', waitText: () => '', fullText: () => '', overnight: () => false },
  };
  async function load(spec) {
    if (modules.has(spec)) return modules.get(spec);
    let mod;
    if (spec === './statusbar.js') mod = new vm.SourceTextModule(sbSrc, { context, identifier: 'statusbar.js' });
    else if (spec === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: 'util.js' });
    else {
      const vals = special[spec] || {};
      mod = new vm.SyntheticModule(Object.keys(vals), function () { for (const [k, v] of Object.entries(vals)) this.setExport(k, v); }, { context, identifier: spec });
    }
    modules.set(spec, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const sb = await load('./statusbar.js');
  await sb.evaluate();
  const { bus } = modules.get('./util.js').namespace;
  sb.namespace.initStatusbar(bar);

  const rttNode = bar.querySelector('[data-key="rtt"]');
  const hostmonNode = bar.querySelector('[data-key="hostmon"]');
  const capNode = bar.querySelector('.sb-cap');
  assert.ok(rttNode && hostmonNode && capNode);
  assert.equal(summaryTopCalls, 0, 'initial render does not run agentSummary()');

  // Focus rtt button; rtt and hostres ticks update in place with zero isEqualNode collisions and zero focus loss.
  dom.document.activeElement = rttNode;
  counts.clear();
  isEqualCalls = 0;
  rtt = 42;
  bus.emit('rtt');
  cpu = 55;
  bus.emit('hostres');
  assert.equal(bar.querySelector('[data-key="rtt"]'), rttNode, 'rtt button stays same DOM node');
  assert.equal(rttNode.textContent, '42 ms');
  assert.equal(bar.querySelector('[data-key="hostmon"]'), hostmonNode, 'hostmon button stays same DOM node');
  assert.equal(hostmonNode.textContent, 'CPU 55%');
  assert.equal(dom.document.activeElement, rttNode, 'focus stays on persistent rtt button');
  assert.equal(isEqualCalls, 0, 'zero isEqualNode bucket collisions on rtt/hostres ticks');
  assert.equal(counts.get('patch.swapped') || 0, 0);
  assert.ok((counts.get('patch.same') || 0) > 0, 'patchChildren hits exact-identity fast path');

  // agents and agent-terminals events announce changes WITHOUT rebuilding visual bar items or calling agentSummary().
  const visualRendersBefore = counts.get('render.statusbar') || 0;
  app.agentsByWs.get('w1')[0].state = 'waiting';
  bus.emit('agents');
  bus.emit('agent-terminals');
  assert.equal(counts.get('render.statusbar') || 0, visualRendersBefore, 'agents/agent-terminals skip visual statusbar render');
  assert.equal(summaryTopCalls, 0, 'agents ticks do not compute agentSummary().top');
  assert.match(dom.document.querySelector('#sb-live').textContent, /等你回答/, 'live region still speaks agent transitions');

  // Clicking capacity item computes top lazily on demand.
  capNode._on?.click ? capNode._on.click({ currentTarget: capNode }) : capNode.onclick?.({ currentTarget: capNode });
  assert.equal(summaryTopCalls, 1, 'openAgentsOverview computes top lazily on click');
  assert.deepEqual(overviewCalls.map((x) => ({ focus: x.focus, allProjects: x.allProjects })), [{ focus: 'r1', allProjects: true }]);
});

test('statusbar refreshes broadcast slot on context/workspace switches and cap slot on workspace switches', async () => {
  const dom = createDOM();
  dom.Node.prototype.after = function (...nodes) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    for (const n of nodes) { parent.childNodes.splice(at + 1, 0, n); n.parentNode = parent; }
  };
  dom.Node.prototype.insertBefore = function (node, ref) {
    if (node.parentNode) node.remove();
    const at = ref ? this.childNodes.indexOf(ref) : -1;
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.Node.prototype.isEqualNode = function () { return false; };

  const pane = { info: { cwd: '/a' } };
  let broadcast = { count: 2, total: 2, note: '' };
  let capacity = { active: 2, max: 4 };
  const app = { wsId: 'w1', ws: { id: 'w1', name: 'WS 1', roots: [] }, ui: { ctx: 'root:/a' }, git: new Map(), agentsByWs: new Map(), pageHostName: 'local' };
  const bar = dom.document.createElement('footer');
  dom.document.body.append(bar);
  const context = vm.createContext({
    ...dom, console, navigator: { platform: 'Linux' }, CSS: { escape: String },
    setTimeout: (fn) => { fn(); return 0; }, clearTimeout() {}, setInterval: () => 0, clearInterval() {},
  });
  const utilSrc = await fs.readFile(new URL('../../js/util.js', import.meta.url), 'utf8');
  const sbSrc = await fs.readFile(new URL('../../js/statusbar.js', import.meta.url), 'utf8');
  const noop = () => {};
  const modules = new Map();
  const special = {
    './state.js': { app },
    './host-client.js': { activeHostID: () => 'h1', hostDirectory: () => ({ list: () => [] }), pageHostID: () => 'h1' },
    './hosts.js': { hostViews: () => [], hostView: () => null, hostAction: noop, readRouter: noop, routerProblem: () => '' },
    './host-auth.js': { authFailed: () => false },
    './hosts-model.js': { stateText: () => '', summarize: () => null, statusLine: () => '' },
    './api.js': { connection: () => 'ok', connectionDetail: () => ({ state: 'ok' }), api: {} },
    './bridge.js': { post: noop },
    './link.js': { linkRtt: () => null, linkUnknown: () => false, linkExhausted: () => false, linkDetail: () => ({}), rttValues: () => [] },
    './rtt-model.js': { rttStats: () => null, rttSummary: () => '' },
    './terminals.js': { broadcastSummary: () => broadcast, focusedPane: () => pane },
    './statusbar-agents-model.js': { hostAgentCards, agentSummary },
    './overview.js': { openOverview: noop, overviewOpen: () => false, closeOverview: noop },
    './commands.js': { run: noop },
    './contexts.js': { contextLabel: (_ws, ctx) => ({ name: ctx || 'main' }), contextRoots: () => [], parseKey: ctx => ({path: ctx.split(':')[1], type: ctx.split(':')[0]}) },
    './index-warning.js': { indexWarning: () => null, indexReady: () => ({ text: '', title: '' }) },
    './hostres.js': { hostResources: () => ({ cpu: 10 }), ownLevels: () => ({}) },
    './hostmon-model.js': { barReading: () => ({ text: 'CPU 10%', title: 'CPU 10%', level: '' }), hostChoicesForPage: () => [], hostChoiceFor: () => null },
    './monitor.js': { openMonitor: noop },
    './ports.js': { portsItem: () => null },
    './press.js': { deferRender: () => false },
    './perf.js': { count: noop },
    './usagestats.js': { usageIndicator: () => null },
    './health-warnings.js': { healthWarnings: () => [], warningMenuItems: () => [], retryWarning: noop, retriesInFlight: () => false },
    './digest.js': { digestHintItem: () => null },
    './ui.js': { contextMenu: noop, toast: noop, backgroundJobs: () => [] },
    './git-op.js': { gitOpBadge: () => null },
    './reconnect.js': { manualReconnect: noop },
    './bgtasks.js': { bgTasks: () => [], openBgTask: noop, bgCapacity: () => capacity },
    './bgtasks-model.js': { waitingItem: () => null, capacityText: (c) => (c ? `后台 ${c.active}/${c.max}` : '') },
    './leave.js': { leaveItem: () => null },
    './announce-model.js': { createAnnouncer },
    './presentation.js': { presenting: () => false, setPresenting: noop },
    './sidebar.js': { agentTerminals: () => [] },
    './keep-awake.js': { setKeepAwakeMode: noop },
    './keep-awake-model.js': { keepAwakeState: () => null, keepAwakeStatusText: () => '' },
    './page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    './clis.js': { cliIcon: () => '' },
    './cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    './fuzzy.js': { fuzzy: noop },
    './time-text.js': { whenText: () => '', relText: () => '', waitText: () => '', fullText: () => '', overnight: () => false },
  };
  async function load(spec) {
    if (modules.has(spec)) return modules.get(spec);
    let mod;
    if (spec === './statusbar.js') mod = new vm.SourceTextModule(sbSrc, { context, identifier: 'statusbar.js' });
    else if (spec === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: 'util.js' });
    else {
      const vals = special[spec] || {};
      mod = new vm.SyntheticModule(Object.keys(vals), function () { for (const [k, v] of Object.entries(vals)) this.setExport(k, v); }, { context, identifier: spec });
    }
    modules.set(spec, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const sb = await load('./statusbar.js');
  await sb.evaluate();
  const { bus } = modules.get('./util.js').namespace;
  sb.namespace.initStatusbar(bar);

  assert.match(bar.querySelector('[data-key="broadcast"]').textContent, /广播 2\/2 个终端/);
  assert.equal(bar.querySelector('.sb-cap').textContent, '后台 2/4');

  const label = () => bar.querySelector('[data-key="context"]').textContent;
  assert.match(label(), /root:\/a/);
  app.settings = { workspaceMode: 'session' };
  bus.emit('settings');
  assert.equal(label(), 'WS 1', 'the chat footer already shows the selected directory');
  pane.info.cwdNow = '/elsewhere';
  bus.emit('terminals-changed');
  assert.match(label(), /root:\/a/, 'retain selected root when the shell moves');
  pane.info.cwdNow = '/a';
  bus.emit('terminal-focus');
  assert.equal(label(), 'WS 1');
  app.ui.ctx = 'task:/a';
  bus.emit('context');
  assert.match(label(), /任务/, 'a task identifies more than its current directory');

  // Switch to Context B (not broadcasting): only 'context' fires.
  app.ui.ctx = 'root:/b';
  broadcast = null;
  bus.emit('context');
  assert.equal(bar.querySelector('[data-key="broadcast"]'), null, 'broadcast badge clears on context switch');

  // Switch back to Context A (broadcasting): only 'context' fires.
  app.ui.ctx = 'root:/a';
  broadcast = { count: 2, total: 2, note: '' };
  bus.emit('context');
  assert.match(bar.querySelector('[data-key="broadcast"]').textContent, /广播 2\/2 个终端/, 'broadcast badge returns on context switch');

  // Switch workspace (or clear wsId): only 'workspace' fires; both broadcast and cap update.
  app.wsId = null;
  app.ws = null;
  broadcast = null;
  capacity = null;
  bus.emit('workspace');
  assert.equal(bar.querySelector('[data-key="broadcast"]'), null, 'broadcast badge clears on workspace switch');
  assert.equal(bar.querySelector('.sb-cap'), null, 'capacity badge clears on workspace switch');

  // Switching into another workspace restores cap when workspace fires.
  app.wsId = 'w2';
  app.ws = { id: 'w2', name: 'WS 2', roots: [] };
  capacity = { active: 1, max: 3 };
  bus.emit('workspace');
  assert.equal(bar.querySelector('.sb-cap').textContent, '后台 1/3', 'capacity badge updates on workspace switch');
});

