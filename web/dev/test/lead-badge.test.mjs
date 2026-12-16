import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as sidebar from '../../js/sidebar-model.js';
import { HostScopedMap, activeHostID, workspaceKey } from '../../js/host-client.js';
import { Emitter } from '../../js/util.js';
import { leadBadge, workerCounts } from '../../js/lead-badge-model.js';
import { teamSize } from '../../js/bgtasks-model.js';
import { prepareAgentMembers } from '../../js/agent-members-model.js';
import { uiStatus, stateLabel } from '../../js/agentstate.js';
import { sanitizeUi } from '../../js/layout-model.js';
import { leafKeys } from '../../js/termclosed-model.js';
import { statusText, statusShape } from '../../js/status-words.js';
import { riskyTip } from '../../js/effects-model.js';
import { terminalContinueText } from '../../js/terminal-continue-model.js';
import { terminalCreatorLines } from '../../js/terminal-creator-model.js';
import { cliIcon } from '../../js/clis.js';
import { CLI_BRAND_PATHS } from '../../js/cli-brand-icons.js';
import { askText } from '../../js/manual-agents.js';
import { createDOM } from './support/overlay-dom.mjs';
import { captureFocusTarget, findFocusTarget } from '../../js/focus.js';

const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const sidebarSource = fs.readFileSync(new URL('../../js/sidebar.js', import.meta.url), 'utf8');
const mainSource = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
const agentsSource = fs.readFileSync(new URL('../../js/agents.js', import.meta.url), 'utf8');
const utilSource = fs.readFileSync(new URL('../../js/util.js', import.meta.url), 'utf8');
const noop = () => null;
const live = (id) => ({ id, status: 'active', ended: '0001-01-01T00:00:00Z' });
const card = (n, extra = {}) => ({ run: 'lead', ws: 'w', terminal: 'term', title: '用户手动标题', leader: true,
  state: 'working', members: Array.from({ length: n }, (_, i) => live(`native-${i}`)), ...extra });
const task = (id, state = 'running', extra = {}, member = {}) => ({ ...live(`task:${id}`), ...member,
  task: { id, taskID: id, state, latest: id, ...extra } });

// Execute the actual render functions; only DOM/platform primitives are fake.
function h(selector, ...args) {
  const props = args[0] && typeof args[0] === 'object' && !args[0].selector ? args.shift() : {};
  return { selector, props, children: args.flat().filter((x) => x != null),
    addEventListener: noop, setAttribute(key, value) { this.props[key] = value; },
    replaceChildren(...children) { this.children = children; } };
}
const nodes = (node) => !node || typeof node !== 'object' ? [] : [node, ...(node.children || []).flatMap(nodes)];
const text = (node) => node?.nodeType ? node.textContent : typeof node === 'string' || typeof node === 'number' ? String(node) : (node?.children || []).map(text).join('');
const hasClass = (node, name) => node.classList?.contains(name) || node.selector?.split('.').includes(name);
const marker = (node) => nodes(node).find((x) => hasClass(x, 'agent-lead'));
const teamEntry = (node) => nodes(node).find((x) => hasClass(x, 'agent-team-entry'));

function assertWorkers(rendered, count) {
  if (rendered.selector === 'row') {
    const entry = teamEntry(rendered);
    assert.ok(entry, 'the sidebar has a team entry even with zero or unknown workers');
    assert.equal(entry.getAttribute('type'), 'button');
    assert.equal(entry.getAttribute('tabindex'), '-1', 'ArrowRight, not another Tab stop, enters the row action');
    assert.equal(entry.querySelectorAll('svg').length, 1);
    const number = entry.querySelector('.agent-team-count');
    assert.ok(number);
    assert.equal(text(number), count == null ? '?' : count > 99 ? '99+' : String(count));
    assert.equal(number.getAttribute('aria-hidden'), 'true');
    assert.doesNotMatch(text(entry), /LD|Lead|×/);
    assert.ok(entry.getAttribute('aria-label').startsWith('查看团队：'));
    for (const label of [entry.getAttribute('aria-label'), entry.getAttribute('title')]) {
      assert.ok(label.includes(rendered.querySelector(':scope > .st').getAttribute('aria-label')));
      assert.match(label, count == null ? /成员统计待同步/ : new RegExp(`运行中${count}个，启动中\\d+个，排队\\d+个，待回复\\d+个`));
    }
  } else {
    const badge = marker(rendered);
    assert.ok(badge);
    assert.equal(badge.children.length, 2);
    assert.equal(badge.children[0].selector, 'span.agent-lead-label');
    assert.equal(text(badge.children[0]), 'Lead');
    assert.equal(badge.children[1].selector, 'span.agent-lead-count');
    assert.equal(text(badge.children[1]), String(count ?? '?'));
    assert.doesNotMatch(text(badge), /LD|×/);
    assert.equal(badge.props['aria-hidden'], 'true', 'the parent exposes the count once');
  }
}

function terminalTeamEntry({ leader = true, members = [{}], usage = null, managed = true, editor = false } = {}) {
  const events = [], menus = [];
  const summary = { run: 'owner-run', ws: 'owner-ws', title: 'argo', leader, members, usage };
  const app = { settings: { workspaceMode: 'terminal' }, agentsByWs: new HostScopedMap(() => 'other-active-host') };
  app.agentsByWs.bound('owner-host').set('owner-ws', [summary]);
  app.agentsByWs.set('owner-ws', [{ ...summary, run: 'unrelated-run', leader: false, members: [] }]);
  const node = () => Object.assign(h('span'), { dataset: {}, classList: { toggle: noop } });
  const sandbox = {
    app, h, teamSize, icon: () => h('span.icon'), stamp: x => x,
    patchChildren: (parent, children) => { parent.children = children; },
    permissionMark: () => ({ text: '只读', title: '只读', level: 'readonly' }),
    setText: (node, value) => { node.textContent = value; },
    usageHead: value => ({ known: !!value, text: '用量', percent: 12 }),
    usageMetrics: () => ({ model: '' }), cacheChip: noop, hasCap: () => editor, CAP: { editor: 'editor' },
    interruptChip: noop, usagePop: null, usagePane: null, paintCtxMeter: noop, usageTooltip: () => 'usage detail',
    interruptItem: noop, restartItem: noop, answerable: () => false, takeoverItem: noop, paneMenuItems: [],
    agentNotifyItems: () => [], agentBudgetItems: () => [],
    contextMenu: (_x, _y, items) => menus.push(items),
    bus: { emit: (name, payload) => events.push({ name, payload }) },
  };
  const pane = {
    hostID: 'owner-host', ws: 'owner-ws', info: { alive: true, agent: managed ? { run: 'owner-run' } : null },
    get agent() { return this.info.agent; }, usageOf: () => usage, renderCheck: noop,
    permEl: node(), modelEl: node(), usageEl: node(), cacheEl: node(), changeBtn: node(), moreBtn: node(),
    stopChip: node(), usageFull: node(), usageMini: node(), usageContext: node(), usageMeter: node(),
  };
  const cardMethod = terminalSource.match(/^  card\(\) \{[^\n]+/m)[0];
  pane.card = vm.runInNewContext(`({ ${cardMethod} }).card`, sandbox);
  const button = terminalSource.split('\n').find(line => line.trimStart().startsWith('this.membersBtn = '));
  vm.runInNewContext(`(function () { ${button} })`, sandbox).call(pane);
  const start = terminalSource.indexOf('  updateAgentInfo() {');
  const end = terminalSource.indexOf('\n  renderCheck(', start);
  const update = vm.runInNewContext(`({ ${terminalSource.slice(start, end)} }).updateAgentInfo`, sandbox);
  const menuStart = terminalSource.indexOf('function openPaneMenu(');
  const menuEnd = terminalSource.indexOf('\nfunction setText(', menuStart);
  const menu = vm.runInNewContext(terminalSource.slice(menuStart, menuEnd) + '\nopenPaneMenu', sandbox);
  return { pane, events, menus, summary, update: () => update.call(pane),
    menu: () => menu(pane, { getBoundingClientRect: () => ({ left: 0, bottom: 10 }), setAttribute: noop }) };
}

test('terminal team entry survives missing usage for a leader or an Agent with members', () => {
  // The audit's original negative: leader=true, members=[{}], usage=null.
  for (const options of [{}, { leader: true, members: [] }, { leader: false, members: [{}] }]) {
    const f = terminalTeamEntry(options); f.update();
    assert.equal(f.pane.membersBtn.hidden, false);
    assert.equal(text(f.pane.membersBtn), '团队');
    assert.equal(f.pane.membersBtn.props['aria-label'], '打开团队');
    assert.equal(f.pane.usageEl.hidden, true, 'unknown usage retains its existing visibility');
    assert.equal(f.pane.changeBtn.hidden, true, 'editor capability stays enforced');
  }
});

test('team entry counts task families once alongside native agents and uses server coverage', () => {
  const f = terminalTeamEntry({ members: [
    { id: 'child' }, { task: { id: 'task1', taskID: 'family' } }, { task: { id: 'task2', taskID: 'family' } },
  ] });
  f.update();
  assert.equal(f.pane.memberCount.textContent, '2');
  f.summary.memberRetention = { total: 12, retained: 3, omittedHistory: 32 };
  f.update();
  assert.equal(f.pane.memberCount.textContent, '12');
});

test('terminal team entry keeps a plain label with normal usage and 138 historical executions', () => {
  for (const leader of [true, false]) {
    const f = terminalTeamEntry({ leader, members: Array.from({ length: 138 }, () => ({})), usage: {}, editor: true });
    f.update(); f.menu();
    assert.equal(f.pane.membersBtn.hidden, false);
    assert.equal(f.pane.usageEl.hidden, false);
    assert.equal(f.pane.changeBtn.hidden, false);
    assert.equal(text(f.pane.membersBtn), '团队');
    assert.equal(f.pane.membersBtn.title, '打开团队');
    assert.equal(f.menus[0][0].label, '团队');
  }
});

test('terminal team entry stays hidden without explicit leadership or members', () => {
  for (const usage of [null, {}]) for (const managed of [true, false]) {
    const f = terminalTeamEntry({ leader: false, members: [], usage, managed });
    f.summary.title = 'Lead 团队 138';
    f.update(); f.menu();
    assert.equal(f.pane.membersBtn.hidden, true);
    assert.equal(f.menus.length, 0, 'a title never creates a team menu');
  }
});

test('terminal team entry clicks keep the owning pane run in the header and menu', () => {
  const f = terminalTeamEntry(); f.update();
  f.pane.membersBtn.props.onclick();
  f.menu(); f.menus[0][0].onClick();
  assert.deepEqual(f.events.map(({ name, payload }) => ({ name, payload: { ...payload } })), [
    { name: 'agent-session-view', payload: { run: 'owner-run', view: 'team' } },
    { name: 'agent-session-view', payload: { run: 'owner-run', view: 'team' } },
  ]);
});

function tabPage(initial, createPane = null) {
  let host = 'host-a';
  const app = { wsId: 'w', ui: sanitizeUi({ contexts: { 'root:/repo': { tabs: [] } } }),
    agents: new HostScopedMap(() => host), agentsByWs: new HostScopedMap(() => host) };
  app.agentsByWs.set('w', [initial]);
  app.agents.set(initial.run, initial);
  const pane = createPane ? createPane(app, () => host) : { key: 'terminal:term', id: 'term', kind: 'terminal', hostID: host, ws: 'w', agent: initial,
    info: { cwd: '/repo', title: initial.title }, logo: () => h('span.logo'), update: noop,
    status() { return this.agent ? uiStatus(this.card()) : null; } };
  const tab = { id: 'tab', focus: pane.key, tree: { k: pane.kind, id: pane.id } };
  const tabsEl = { children: [], querySelector: noop };
  const sandbox = {
    app, activeHostID: () => host, leadBadge, tabsEl, paintTileJoin: noop, syncSessionTitle: noop, deferRender: () => false, count: noop,
    T: () => ({ active: tab.id, tabs: [tab] }), renaming: null, panes: new Map([[pane.key, pane]]),
    document: { activeElement: null }, workspaceTags: () => new Map(), overlapSummary: noop,
    pendingNewTab: null, pendingNewTabs: new Map(), broadcasts: new Set(), canRename: () => false,
    digitForTab: noop, h, icon: noop, statusEl: (st) => h('span.st.' + st), planChip: noop, continueChip: noop,
    stamp: (node) => node, patchChildren: (parent, children) => { parent.children = children; },
    scrollIntoStrip: noop, fadeTabs: noop, syncRenameLatest: noop, tabsSignature: '',
    leafKeys, stateLabel, statusText, terminalCreatorLines, linkUnknown: () => false,
    terminalFocusPending: () => false,
  };
  if (!createPane) {
    const method = terminalSource.match(/^  card\(\) \{[^\n]+/m)?.[0];
    assert.ok(method);
    pane.card = vm.runInNewContext(`({ ${method} }).card`, sandbox);
    const labelStart = terminalSource.indexOf('  label() {\n    const a = this.agent');
    const labelEnd = terminalSource.indexOf('  update() {', labelStart);
    assert.ok(labelStart >= 0 && labelEnd > labelStart);
    pane.label = vm.runInNewContext(`({ ${terminalSource.slice(labelStart, labelEnd)} }).label`, sandbox);
  }
  const start = terminalSource.indexOf('function renderTabs()');
  const end = terminalSource.indexOf('\n// FT67-03:', start);
  assert.ok(start >= 0 && end > start);
  const stateStart = terminalSource.indexOf('function tabState(');
  assert.ok(stateStart >= 0 && stateStart < start);
  const render = vm.runInNewContext(terminalSource.slice(stateStart, end) + '\nrenderTabs', sandbox);
  sandbox.renderTabs = render;
  const refreshStart = terminalSource.indexOf('export function refreshAgentState()');
  const refreshEnd = terminalSource.indexOf('export function visiblePane(', refreshStart);
  assert.ok(refreshStart >= 0 && refreshEnd > refreshStart);
  const refresh = vm.runInNewContext(terminalSource.slice(refreshStart, refreshEnd).replace('export ', '') + '\nrefreshAgentState', sandbox);
  let onAgents, renderedRow;
  const listener = mainSource.match(/^bus.on\('agents',.*$/m)?.[0];
  assert.ok(listener);
  vm.runInNewContext(listener, {
    bus: { on: (_event, fn) => { onAgents = fn; } }, refreshAgentStateSoon: refresh,
    sidebar: { renderSoon: () => { renderedRow = sidebarRow(app.agents.get(pane.agent.run)); } },
  });
  return { app, pane, tab, sandbox, render: () => { render(); return tabsEl.children[0]; },
    event() { app.agentsByWs.bound(host).set(app.wsId, [...app.agents.values()]); onAgents(); return [tabsEl.children[0], renderedRow]; },
    switchHost(id) { host = pane.hostID = id; } };
}

// Fresh opens and saved layouts both use the registered production factory.
function sessionFactory(app, host = activeHostID) {
  let create;
  const sandbox = { app, h: (...args) => Object.assign(h(...args), { isConnected: true, offsetParent: {} }),
    uiStatus, displayName: (run) => app.agents.get(run)?.title || run,
    activeHostID: host, workspaceKey, bus: new Emitter(), document: { hidden: false },
    icon: (name, cls = '') => h(`svg.${cls}`, { icon: name }), cliLogo: (name) => h('svg.logo', { cli: name }),
    createPaneCloseButton: noop, stClass: (st) => st, stIcon: () => [],
    registerPaneType: (_kind, def) => { create = def.create; },
  };
  const constants = agentsSource.slice(agentsSource.indexOf("const SESSION_VIEW = 'team';"), agentsSource.indexOf('function activeSessionPane()'));
  const start = agentsSource.indexOf('class AgentSessionPane {');
  const registration = agentsSource.indexOf("\nregisterPaneType('agent-session'", start);
  const end = agentsSource.indexOf('\n', registration + 1);
  assert.ok(start >= 0 && registration > start && end > registration);
  const Pane = vm.runInNewContext(constants + agentsSource.slice(start, end) + '\nAgentSessionPane', sandbox);
  Pane.prototype.load = noop; // Rendering a title needs no server or body.
  Pane.prototype.renderSummary = noop;
  Pane.prototype.scheduleReload = noop;
  return create;
}

function sidebarPage(agent, terminal = null, selected = false, nameTag = '') {
  const dom = createDOM(), calls = [], events = [];
  const ws = { id: agent?.ws || terminal.ws, hostID: 'owner-host' };
  const item = sidebar.agentRows(ws.id, agent ? [agent] : [], terminal ? [terminal] : [])[0];
  item.nameTag = nameTag;
  const sandbox = { ...dom, ...sidebar, leadBadge, workerCounts, cliIcon, CLI_BRAND_PATHS, statusShape,
    agentTitle: (r) => r.titleSource, fullText: () => '',
    earlyEnd: noop, endReason: noop, navExtras: [], saidParts: noop, runningWorkflows: () => [],
    rowCacheText: () => '', planOf: noop, scheduledText: noop, rowWord: noop, rowModel: noop, rowAge: noop,
    riskyTip, scheduledChip: noop, terminalContinueText, askText,
    asking: () => false, wakeupOf: noop, planChip: noop, continueChip: noop, liveCard: noop,
    stamp: (node) => node, MENU_KEY: 'menu', agentMenu: noop, render: noop,
    app: { settings: { sidebarFollowOnPress: true } },
    openAgentRow: () => calls.push(['terminal']),
    hooks: { pick: async (...args) => calls.push(['pick', ...args]) },
    beginNavigation: () => () => true, isFocusedWs: () => true,
    bus: { emit: (...args) => events.push(args) }, toastError: () => assert.fail('unexpected navigation error'),
    rows: () => [rendered],
  };
  const section = (source, first, last) => {
    const start = source.indexOf(first), end = source.indexOf(last, start);
    assert.ok(start >= 0 && end > start);
    return source.slice(start, end).replace(/\bexport /g, '');
  };
  vm.runInNewContext([
    'let navSeq = 0, pickedAgent = null;',
    section(utilSource, 'export function h(', '// put(el,'),
    section(utilSource, 'function listen(', 'const OPAQUE'),
    section(utilSource, 'const P = {', '// ---------- paths'),
    section(terminalSource, 'const STATUS_CLASS = {', 'export { statusText }'),
    section(sidebarSource, 'const groupSig = ', '// The rows each cached group'),
    section(sidebarSource, 'const navExtraSig = ', '// A badge source changed'),
    section(sidebarSource, 'const SIDEBAR_MODELS = {', 'const RETRY_FORK'),
    section(sidebarSource, 'function row({', 'function keyContextMenu('),
    section(sidebarSource, 'function onTreeKey(', 'function ctxMenu('),
    'this.renderRow = agentRowEl; this.keyRow = onTreeKey;',
  ].join('\n'), sandbox);
  const rendered = sandbox.renderRow(ws, item, 1, selected);
  dom.document.body.append(rendered);
  // Existing cross-surface assertions share the real row's accessible fields.
  rendered.selector = 'row';
  rendered.props = { 'aria-label': rendered.getAttribute('aria-label'), title: rendered.getAttribute('title'),
    cls: rendered.className, expanded: rendered.getAttribute('aria-expanded') ?? undefined };
  return { ...dom, sandbox, calls, events, rendered };
}
const sidebarRow = (agent) => sidebarPage(agent).rendered;

for (const published of [false, true]) test(`${published ? 'published snapshot ' : ''}sidebar team badge keeps 1/19/99+ compact while its name, model and accessible count remain complete`, () => {
  for (const count of [1, 19, 99, 100, 138]) for (const engine of ['codex', 'claude']) for (const selected of [false, true]) {
    const name = '很长的 Agent 名称用于检查窄侧栏而不丢失原始标题';
    const model = 'provider/a-very-long-custom-model-name';
    const agent = card(count, { title: name, profile: engine, engine, usage: { model } });
    if (published) prepareAgentMembers([agent]);
    const page = sidebarPage(agent, null, selected);
    const row = page.rendered;
    assert.equal(row.getAttribute('aria-selected'), String(selected));
    assertWorkers(row, count);
    assert.equal(row.querySelectorAll('.agent-team-entry').length, 1);
    assert.equal(row.querySelectorAll(':scope > .logo').length, 1);
    assert.equal(row.querySelector('.agent-title-topic').textContent, name);
    assert.equal(row.querySelector('.agent-model').textContent, model);
    assert.equal(row.querySelector('.agent-model').getAttribute('title'), model);
    assert.ok(row.getAttribute('aria-label').includes(name));
    assert.ok(row.getAttribute('title').includes(model));
    if (count === 19 && engine === 'codex' && selected) console.log('SIDEBAR_DOM_SAMPLE ' + JSON.stringify(row.children.map(node => ({
      tag: node.tagName, cls: node.className, text: node.textContent, aria: node.getAttribute('aria-label'),
    }))));
    page.document.body.replaceChildren();
  }
});

test('terminal badges and sidebar team icons expose 0/1/9/16/20 workers and preserve the title', () => {
  for (const n of [0, 1, 9, 16, 20]) {
    const agent = card(n);
    for (const rendered of [tabPage(agent).render(), sidebarRow(agent)]) {
      assertWorkers(rendered, n);
      assert.match(rendered.props['aria-label'], /用户手动标题/);
      assert.ok(rendered.props['aria-label'].includes(`运行中${n}个`));
      assert.match(rendered.props.title, /排队0个.*待回复0个/);
      if (teamEntry(rendered)) {
        assert.ok(teamEntry(rendered).getAttribute('aria-label').includes(leadBadge(agent).title));
        assert.ok(teamEntry(rendered).getAttribute('title').includes(leadBadge(agent).title));
      }
    }
  }
});

test('a Lead row keeps its name and opens the owning team once from its icon button', async () => {
  const agent = card(20, { title: 'argo', profile: 'codex', engine: 'codex', state: 'waiting' });
  const page = sidebarPage(agent), rendered = page.rendered;
  assert.doesNotMatch(rendered.props.cls, /has-children/);
  assert.equal(rendered.props.expanded, undefined);
  const buttons = rendered.querySelectorAll('.agent-team-entry');
  assert.equal(buttons.length, 1);
  assertWorkers(rendered, 20);
  for (const label of [buttons[0].getAttribute('aria-label'), buttons[0].getAttribute('title')]) {
    assert.ok(label.includes('查看团队：argo'));
    assert.ok(label.includes(leadBadge(agent).title));
    assert.match(label, /等你回答/);
  }
  assert.equal(buttons[0].querySelector('svg').innerHTML, page.sandbox.icon('agents').innerHTML);
  assert.ok(rendered.props['aria-label'].includes(leadBadge(agent).title));
  assert.ok(rendered.props.title.includes('argo'));
  page.dispatch(buttons[0].querySelector('svg'), 'click');
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(page.calls.length, 1, 'the button never opens the terminal row');
  assert.deepEqual(page.calls[0].slice(0, 4), ['pick', 'w', null, 'owner-host']);
  assert.equal(page.events.length, 1);
  assert.equal(page.events[0][0], 'agent-session-view');
  const target = page.events[0][1];
  assert.equal(target.run, 'lead');
  assert.equal(target.view, 'team');
  assert.equal(target.member, null);
  assert.equal(target.intent(), true);
});

test('sidebar managed and manual CLI rows retain shipped logos, status and the reported model', () => {
  const profiles = [
    ['Codex', 'codex', 'codex'], ['Claude Code', 'claude', 'claude'],
    ['Gemini CLI', 'other', '/vendor/icons/gemini-color.svg'], ['Kiro CLI', 'other', '/vendor/icons/kiro-color.svg'],
    ['kimicc', 'claude', 'claude'], ['altcc', 'claude', 'claude'],
    ['wrapper', 'codex', 'codex'], ['', 'codex', 'codex'], ['custom', 'other', 'terminal'],
  ];
  for (const [index, [profile, engine, expected]] of profiles.entries()) {
    const [state, shape] = [['working', 'active'], ['waiting', 'waiting'], ['error', 'error'], ['done', 'seen']][index % 4];
    const model = index % 2 ? 'long-unknown-model-kept-exactly' : 'gpt-6-astra';
    const row = sidebarRow(card(0, { leader: false, profile, engine, state,
      stateStartedAt: '2026-11-15T11:00:00Z', usage: { model } }));
    const logos = row.querySelectorAll(':scope > .logo');
    assert.equal(logos.length, 1, profile || engine);
    const logo = logos[0];
    assert.equal(logo.getAttribute('aria-hidden'), 'true');
    if (expected.startsWith('/')) {
      assert.equal(logo.tagName, 'IMG');
      assert.equal(logo.getAttribute('src'), expected);
      assert.ok(fs.existsSync(new URL('../../' + expected.slice(1), import.meta.url)));
    } else if (expected === 'terminal') {
      assert.equal(logo.tagName, 'SVG');
      assert.match(logo.innerHTML, /<rect/);
    } else {
      assert.equal(logo.tagName, 'SVG');
      assert.equal(logo.getAttribute('class'), 'logo cli-brand');
      assert.equal(logo.getAttribute('viewBox'), '0 0 24 24');
      assert.equal(logo.dataset.cli, expected);
      assert.equal(logo.innerHTML, CLI_BRAND_PATHS[expected === 'codex' ? 'codex-color' : 'claudecode-color']);
      assert.match(logo.innerHTML, /<path\b[^>]*\bd="[^"]+"/);
    }
    assert.ok(row.querySelector(`:scope > .st.${shape}`));
    assert.equal(teamEntry(row), undefined);
    assert.equal(row.querySelector('.agent-model').getAttribute('title'), model);
    assert.equal(row.querySelector('.agent-model').textContent, model === 'gpt-6-astra' ? 'astra' : model);
    assert.ok(row.props['aria-label'].includes(model));
  }
  for (const engine of ['claude', 'codex', 'gemini']) {
    const { rendered } = sidebarPage(null, { id: 'manual', ws: 'w', alive: true, title: '手动会话', unmanaged: { engine } });
    assert.equal(rendered.querySelectorAll(':scope > .logo').length, 1);
    assert.ok(rendered.querySelector(':scope > .st'));
    assert.equal(teamEntry(rendered), undefined);
    assert.match(rendered.props['aria-label'], /手动启动/);
  }

  // Persona four-state sidebar distinction: working (.active), needs-you (.waiting
  // including unseen endsAsking), finished & unseen (.complete.unread-done even past
  // 30m until actually viewed), and finished & seen (.seen).
  const unseenOldDone = sidebarRow(card(0, {
    leader: false, state: 'done', unread: true,
    stateStartedAt: '2026-11-10T00:00:00Z',
  }));
  assert.ok(unseenOldDone.querySelector(':scope > .st.complete.unread-done'), 'unseen done row keeps unread-done icon past 30m');
  assert.ok(unseenOldDone.classList.contains('unread'));

  const seenDone = sidebarRow(card(0, {
    leader: false, state: 'done', unread: false,
    stateStartedAt: '2026-11-15T11:59:00Z',
  }));
  assert.ok(seenDone.querySelector(':scope > .st.seen'), 'viewed done row renders calm seen check');
  assert.ok(!seenDone.classList.contains('unread'));

  const doneAsking = sidebarRow(card(0, {
    leader: false, state: 'done', unread: true,
    endsAsking: '需要我现在发包吗？',
    stateStartedAt: '2026-11-15T11:59:00Z',
  }));
  assert.ok(doneAsking.querySelector(':scope > .st.waiting'), 'unseen done-asking row promotes to waiting icon');
});

test('long Lead names and unknown models stay complete for assistive technology while their visual fields yield', () => {
  const title = '非常长的 Lead 会话名称'.repeat(20), model = 'ark/unknown-model-'.repeat(12);
  const row = sidebarRow(card(20, { title, profile: 'codex', engine: 'codex', usage: { model } }));
  assert.ok(row.props['aria-label'].includes(title));
  assert.ok(row.props['aria-label'].includes(model));
  assert.ok(teamEntry(row).getAttribute('aria-label').includes(title));
  assert.equal(row.querySelector('.agent-title-topic').textContent, title);
  assert.equal(row.querySelector('.agent-model').textContent, model);
  assert.equal(teamEntry(row).querySelector('.agent-team-count').textContent, '20');
  const topic = tabCssCascade(['.t-row.agent-row .agent-title-topic']);
  assert.equal(topic['min-width'], 'min(1em, 100%)');
  assert.equal(topic.overflow, 'hidden');
  assert.equal(topic['text-overflow'], 'ellipsis');
  assert.equal(topic['white-space'], 'nowrap');
});

test('automatic sidebar titles preserve the actual topic, type and duplicate tag in accessible text', () => {
  for (const leader of [false, true]) for (const count of [1, 19, 99, 100]) for (const engine of ['codex', 'claude']) {
    for (const [title, type, topic, tag] of [
      ['修复 | 主题', '修复', '主题', ''],
      ['修复 | 修复侧栏人数徽标 - 自动标题的完整主题', '修复', '修复侧栏人数徽标 - 自动标题的完整主题', ''],
      ['修复 | 同名任务的完整主题', '修复', '同名任务的完整主题', 'repo/worktree'],
    ]) {
      const model = 'provider/a-very-long-custom-model-name';
      const page = sidebarPage(card(count, { leader, title, profile: engine, engine, usage: { model } }), null, true, tag);
      const row = page.rendered;
      assert.equal(row.querySelector('.agent-title-field').textContent, type);
      assert.equal(row.querySelector('.agent-title-topic').textContent, topic);
      assert.equal(row.querySelector('.agent-title-tag')?.textContent || '', tag ? '· ' + tag : '');
      assert.ok(row.getAttribute('aria-label').includes(title));
      assert.ok(row.getAttribute('title').includes(title));
      if (tag) assert.ok(row.getAttribute('aria-label').includes(tag));
      assert.equal(row.querySelector('.agent-model').getAttribute('title'), model);
      assert.equal(row.querySelector(':scope > .logo').dataset.cli, engine);
      if (leader) assertWorkers(row, count);
      else assert.equal(row.querySelector('.agent-team-entry'), null);
      page.dispatch(row.querySelector('.agent-title-topic'), 'click');
      assert.deepEqual(page.calls, [['terminal']]);
      assert.equal(page.events.length, 0);
    }
  }
});

test('automatic sidebar topic keeps one em inside the title before its type or duplicate tag', () => {
  // The review's unchanged outer boundary is 22.704px, not the topic width.
  // This is flex arithmetic with CJK=1em, Latin=.6em, space=.3em; no pixel claim.
  const advance = (text, font) => [...text].reduce((sum, ch) => sum + font * (ch === ' ' ? .3 : ch.charCodeAt(0) > 255 ? 1 : .6), 0);
  for (const scale of [1, 2]) for (const width of [22.704, 60, 140]) for (const tagged of [false, true]) {
    const font = 11 * scale;
    const row = sidebarPage(card(100, { title: '修复 | 修复侧栏人数徽标 - 自动标题的完整主题' }), null, false, tagged ? 'repo/worktree' : '').rendered;
    const title = tabCssCascade(['.t-row.agent-row .agent-title']);
    const field = tabCssCascade(['.t-row.agent-row .agent-title-field']);
    const topic = tabCssCascade(['.t-row.agent-row .agent-title-topic', ...(tagged ? ['.t-row.agent-row .agent-title.tagged .agent-title-topic'] : [])]);
    const tag = tabCssCascade(['.t-row.agent-row .agent-title-tag']);
    const minimum = topic['min-width'] === '0' ? 0 : Math.min(font, width);
    assert.equal(topic['min-width'], 'min(1em, 100%)', 'the actual topic, including tagged titles, owns the minimum');
    const items = [
      { name: 'type', basis: advance(row.querySelector('.agent-title-field').textContent + ' ', font), min: 0, shrink: +field['flex-shrink'] },
      { name: 'topic', basis: advance(row.querySelector('.agent-title-topic').textContent, font), min: minimum, shrink: +topic['flex-shrink'] },
      ...(tagged ? [{ name: 'tag', basis: Math.min(width * .45, advance(' · repo/worktree', font)), min: 0, shrink: +tag['flex-shrink'] }] : []),
    ];
    for (const item of items) item.width = item.basis;
    const available = width - (items.length - 1) * parseFloat(title.gap);
    // Distribute negative free space, freezing each item at its CSS minimum.
    for (let pass = 0; pass < items.length; pass++) {
      const deficit = items.reduce((sum, item) => sum + item.width, 0) - available;
      if (deficit <= 1e-9) break;
      const active = items.filter(item => item.width > item.min && item.shrink > 0);
      const weight = active.reduce((sum, item) => sum + item.shrink * item.basis, 0);
      if (!weight) break;
      for (const item of active) item.width = Math.max(item.min, item.width - deficit * item.shrink * item.basis / weight);
    }
    const actual = items.find(item => item.name === 'topic');
    assert.ok(actual.width >= font, 'AUTOMATIC_TOPIC_MUST_RETAIN_ELLIPSIS');
    assert.ok(items.reduce((sum, item) => sum + item.width, 0) <= available + 1e-9, 'metadata must yield inside the title, not be clipped over the topic');
  }
});

test('sidebar keyboard focus reaches the team entry and returns without opening it', () => {
  const page = sidebarPage(card(0)), row = page.rendered;
  row.focus();
  page.sandbox.keyRow({ target: row, key: 'ArrowRight', preventDefault() {} });
  const button = teamEntry(row);
  assert.equal(page.document.activeElement, button);
  for (const key of ['Escape', 'ArrowLeft']) {
    button.focus();
    page.sandbox.keyRow({ target: button, key, preventDefault() {} });
    assert.equal(page.document.activeElement, row);
  }
  assert.equal(page.calls.length, 0);
  assert.equal(page.events.length, 0);
});

test('workspace Agent disclosure keeps keyboard focus and native click semantics across folding', () => {
  const page = sidebarPage(card(1));
  const source = sidebarSource.match(/stamp\(h\('button\.ws-agents-toggle',[\s\S]*?items\.length, agentOpen\)/)?.[0];
  assert.ok(source, 'execute the production disclosure construction');
  const build = (agentOpen) => {
    const calls = [];
    const toggle = vm.runInNewContext(source, { ...page.sandbox,
      sidebarStyle: 'persona', items: [{}], agentOpen, ws: { id: 'w' }, hostID: 'owner-host', multi: true,
      rid: (kind, id) => `${kind}:owner-host:${id}`, toggleWorkspace: () => calls.push(agentOpen), stamp: (node) => node,
    });
    return { toggle, calls };
  };
  const before = build(true);
  page.document.body.append(before.toggle);
  assert.equal(before.toggle.tagName, 'BUTTON');
  assert.equal(before.toggle.getAttribute('type'), 'button');
  assert.equal(before.toggle.getAttribute('aria-expanded'), 'true');
  before.toggle.focus();
  const target = captureFocusTarget(before.toggle);
  assert.deepEqual(target, { attr: 'data-key', value: 'agents:ws:owner-host:w', inner: -1 });

  const after = build(false);
  page.document.body.replaceChildren(after.toggle);
  const restored = findFocusTarget(target, page.document);
  assert.equal(restored, after.toggle);
  restored.focus();
  assert.equal(page.document.activeElement, after.toggle);
  assert.equal(after.toggle.getAttribute('aria-expanded'), 'false');
  after.toggle.click();
  assert.deepEqual(after.calls, [false], 'one native click toggles once; no duplicate key handler is needed');
});

test('missing members stay unknown until the authoritative empty or populated summary arrives', () => {
  for (const members of [undefined, null]) {
    const agent = card(0, { members });
    assert.equal(workerCounts(agent), null);
    for (const rendered of [tabPage(agent).render(), sidebarRow(agent)]) {
      assertWorkers(rendered, null);
      assert.match(rendered.props['aria-label'], /成员统计待同步/);
    }
  }
  assert.equal(leadBadge(card(0)).count, 0);
});

test('tab and sidebar read the same host/workspace/run summary instead of incomplete terminal metadata', () => {
  const page = tabPage(card(0, { members: undefined, title: 'Codex' }));
  const summary = card(12, { title: 'argo' });
  page.app.agentsByWs.set('w', [summary, card(7, { run: 'unrelated' })]);
  // Deliberately leave the active-only index and embedded metadata incomplete.
  for (const rendered of [page.render(), sidebarRow(summary)]) {
    assertWorkers(rendered, 12);
    assert.match(rendered.props['aria-label'], /argo/);
  }
  page.app.agentsByWs.bound('host-b').set('w', [card(3)]);
  assertWorkers(page.render(), 12);
  page.app.agentsByWs.set('w', [card(7, { run: 'unrelated' })]);
  assertWorkers(page.render(), null); // another run never supplies the count
  page.app.agentsByWs.set('w', [card(0, { title: 'argo' })]);
  assertWorkers(page.render(), 0); // a proven empty summary is zero
});

test('only leader=true marks a tab or row, even when a normal Agent has workers', () => {
  for (const leader of [false, undefined, 'true']) {
    const agent = card(9, { leader });
    assert.equal(leadBadge(agent), null);
    for (const rendered of [tabPage(agent).render(), sidebarRow(agent)]) {
      assert.equal(marker(rendered), undefined);
      assert.equal(teamEntry(rendered), undefined);
      assert.doesNotMatch(rendered.props['aria-label'], /LD|Lead|运行中9个/);
    }
  }
});

test('counts native children and CLI tasks by current lifecycle, not history or the lead', () => {
  const members = [live('native-live'), task('cli-live'),
    ...['done', 'complete', 'stopped', 'error', 'unknown'].map((status) => ({ ...live(status), status })),
    { ...live('native-ended'), ended: '2026-11-13T09:00:00Z' },
    ...['done', 'failed', 'crashed', 'cancelled'].map((state) => task(state, state, { question: {} })),
    task('ended-cli', 'running', {}, { ended: '2026-11-13T09:00:00Z' }),
  ];
  const agent = card(0, { members, tasks: 300, done: 100 });
  assert.deepEqual(workerCounts(agent), { running: 2, starting: 0, queued: 0, waiting: 0 });
  assert.equal(leadBadge(agent).count, 2);
  assert.deepEqual(workerCounts({ ...agent, state: 'done' }), workerCounts(agent), 'the root never counts');
});

test('queued, starting, waiting and dependency blocks stay distinct from running', () => {
  const agent = card(1, { members: [live('running'), task('running-cli'),
    task('starting', 'starting'), task('queued', 'queued'), task('dependency', 'queued', { blockedReason: '等依赖' }),
    // ended(a) is the last state timestamp for waiting/pending too, not
    // exclusively terminal lifecycle states (agent_view.go).
    { ...live('native-queued'), status: 'pending', ended: '2026-11-13T09:00:00Z' },
    { ...live('native-waiting'), status: 'waiting', ended: '2026-11-13T09:00:00Z' }, { ...live('native-ask'), ask: true },
    task('question', 'running', { question: { question: { text: '继续吗' } } }),
    task('cli-ask', 'running', {}, { ask: true }),
    task('blocked-round', 'done', { outcome: 'blocked', blockers: ['等答复'] }),
    task('old-question', 'done', { outcome: 'reported_done', question: {} }),
    task('auto', 'done', { outcome: 'blocked', question: {}, autoPending: true }),
    task('continued', 'done', { outcome: 'blocked', question: {}, autoNext: 'next' }),
  ] });
  assert.deepEqual(workerCounts(agent), { running: 2, starting: 1, queued: 3, waiting: 5 });
  for (const rendered of [tabPage(agent).render(), sidebarRow(agent)]) {
    assertWorkers(rendered, 2);
    for (const detail of ['运行中2个', '启动中1个', '排队3个', '待回复5个']) {
      assert.ok(rendered.props['aria-label'].includes(detail));
      assert.ok(rendered.props.title.includes(detail));
      if (teamEntry(rendered)) {
        assert.ok(teamEntry(rendered).getAttribute('aria-label').includes(detail));
        assert.ok(teamEntry(rendered).getAttribute('title').includes(detail));
      }
    }
  }
});

test('task continuations and retries count only their latest family execution in any order', () => {
  const older = task('old', 'running', { taskID: 'family', latest: 'new', round: 1, rounds: 2 });
  const newer = task('new', 'running', { taskID: 'family', latest: 'new', prev: 'old', round: 2, rounds: 2 });
  for (const members of [[older, newer], [newer, older]]) {
    assert.equal(workerCounts(card(0, { members })).running, 1);
    for (const state of ['done', 'cancelled']) {
      assert.equal(workerCounts(card(0, { members: [older, { ...newer, task: { ...newer.task, state } }] })).running, 0);
    }
  }
  const retry = task('retry', 'queued', { taskID: 'family', latest: 'retry', again: 'new', round: 3, rounds: 3 });
  const history = [older, newer].map((m) => ({ ...m, task: { ...m.task, latest: 'retry', rounds: 3 } }));
  assert.deepEqual(workerCounts(card(0, { members: [retry, ...history, live('other')] })),
    { running: 1, starting: 0, queued: 1, waiting: 0 });
});

test('existing Agent events update both surfaces when workers finish, queue or resume', () => {
  const page = tabPage(card(9));
  const check = (n) => {
    for (const rendered of page.event()) assertWorkers(rendered, n);
  };
  check(9);
  page.app.agents.set('lead', card(1)); check(1);
  page.app.agents.set('lead', card(0, { members: [task('queued', 'queued')] })); check(0);
  page.app.agents.set('lead', card(0, { members: [task('queued')] })); check(1);
  page.app.agents.set('lead', card(0)); check(0);
});

test('published latest and blocked summaries update both surfaces and keep the owning team entry', async () => {
  let previous = card(0, { members: undefined });
  const page = tabPage(previous);
  for (const rendered of page.event()) assertWorkers(rendered, null);
  const older = task('older', 'running', { taskID: 'older', latest: 'latest' });
  for (const [state, extra, running, waiting] of [
    ['running', {}, 1, 0],
    ['done', { outcome: 'blocked', report: { status: 'blocked', blockers: ['need input'] } }, 0, 1],
    ['done', { outcome: 'reported_done' }, 0, 0],
  ]) {
    const next = card(0, { members: [structuredClone(older), task('latest', state, { taskID: 'older', ...extra })] });
    prepareAgentMembers([next], [previous]);
    page.app.agents.set(next.run, next);
    for (const rendered of page.event()) {
      assertWorkers(rendered, running);
      assert.ok(rendered.props['aria-label'].includes(`待回复${waiting}个`));
    }
    const row = sidebarPage(next);
    row.dispatch(teamEntry(row.rendered), 'click');
    await new Promise(setImmediate);
    assert.deepEqual(row.calls[0].slice(0, 4), ['pick', 'w', null, 'owner-host']);
    assert.equal(row.events[0][1].run, next.run);
    assert.equal(row.events[0][1].view, 'team');
    assert.equal(next.members.length, 2, 'the original history remains available to the team');
    previous = next;
  }
});

test('host and workspace switches never aggregate workers from another Agent card', () => {
  const page = tabPage(card(1));
  page.app.agents.bound('host-b').set('lead', card(9));
  for (const rendered of page.event()) assertWorkers(rendered, 1);
  page.switchHost('host-b');
  for (const rendered of page.event()) assertWorkers(rendered, 9);
  page.app.agents.bound('host-a').set('lead', card(0));
  for (const rendered of page.event()) assertWorkers(rendered, 9);
  page.switchHost('host-a');
  for (const rendered of page.event()) assertWorkers(rendered, 0);
  const other = card(1, { ws: 'other', run: 'other-lead' });
  page.app.wsId = page.pane.ws = 'other';
  page.pane.agent = other;
  page.app.agents.set(other.run, other);
  page.app.agents.set('unrelated', card(9, { run: 'unrelated' }));
  for (const rendered of page.event()) assertWorkers(rendered, 1);
});

test('team tabs put their type first and reuse the team icon without renaming argo', () => {
  const agent = card(9, { title: 'argo', profile: 'codex' });
  const page = tabPage(agent, (app, host) => sessionFactory(app, host)({ k: 'agent-session', id: 'lead@team', run: 'lead' }, 'root:/repo'));
  assert.equal(page.pane.label(), '团队 · argo');
  assert.equal(page.pane.logo().props.icon, 'agents');
  assert.equal(page.pane.nameEl.textContent, 'argo');
  assert.equal(page.pane.el.props['aria-label'], '团队 · argo');
  assert.equal(agent.title, 'argo');
  const rendered = page.render();
  assert.match(rendered.props['aria-label'], /^团队 · argo/);
  assert.match(rendered.props.title, /^团队 · argo/);
  assert.equal(text(nodes(rendered).find((n) => n.selector?.includes('label-prefix'))), '团队 · ');
  assert.equal(text(nodes(rendered).find((n) => n.selector?.includes('label-title'))), 'argo');
  assert.equal(marker(rendered), undefined, 'the team view is identified by its prefix; Lead stays on the terminal');
  const terminal = tabPage(agent).render();
  assert.match(terminal.props['aria-label'], /^argo，/);
  assertWorkers(terminal, 9);
});

test('ordinary Agent session tabs keep their name, CLI logo and session-info label', () => {
  const agent = card(1, { title: 'argo', profile: 'codex', leader: false });
  const page = tabPage(agent, (app, host) => sessionFactory(app, host)({ k: 'agent-session', id: 'lead@team', run: 'lead' }, 'root:/repo'));
  assert.equal(page.pane.label(), 'argo · 会话信息');
  assert.equal(page.pane.logo().props.cli, 'codex');
  const rendered = page.render();
  assert.match(rendered.props.title, /^argo · 会话信息/);
  assert.equal(nodes(rendered).some((n) => n.selector?.includes('label-prefix')), false);
  assert.equal(marker(rendered), undefined);
});

test('Agent title updates reach team tab/header while detail titles never replace a manual name', () => {
  const agent = card(1, { title: 'argo', profile: 'codex' });
  const page = tabPage(agent, (app, host) => sessionFactory(app, host)({ k: 'agent-session', id: 'lead@team', run: 'lead' }, 'root:/repo'));
  page.pane.detail = { leader: true, title: '自动生成的旧标题' };
  page.pane.onAgents(new Set(['lead']));
  assert.equal(page.pane.label(), '团队 · argo');
  assert.equal(page.pane.nameEl.title, '团队 · argo');
  assert.equal(agent.title, 'argo');
  const renamed = { ...agent, title: 'argo 手动更新' };
  page.app.agents.set('lead', renamed);
  const [rendered] = page.event();
  assert.equal(page.pane.label(), '团队 · argo 手动更新');
  assert.equal(page.pane.nameEl.textContent, renamed.title);
  assert.equal(page.pane.nameEl.title, page.pane.label());
  assert.equal(page.pane.el.props['aria-label'], page.pane.label());
  assert.equal(page.pane.logoEl.children[0].props.icon, 'agents');
  assert.match(rendered.props.title, /^团队 · argo 手动更新/);
  assert.equal(page.app.agents.get('lead').title, renamed.title);
});

test('saved team leaves restore through the same factory with a separate prefix and full long name', () => {
  const name = 'argo ' + '很长的会话名称'.repeat(20);
  for (const leaf of [
    { k: 'agent-session', id: 'lead@team', run: 'lead', view: 'team' },
    { k: 'agent-session', id: 'lead@team', view: 'team', title: 'argo · 团队' },
  ]) {
    const layout = sanitizeUi({ contexts: { 'root:/repo': { tabs: [{ id: 'saved', tree: leaf }] } } });
    const saved = layout.contexts['root:/repo'].tabs[0].tree;
    const before = JSON.stringify(layout);
    const page = tabPage(card(9, { title: name }), (app, host) => {
      app.ui = layout;
      return sessionFactory(app, host)(saved, 'root:/repo');
    });
    assert.equal(page.pane.label(), `团队 · ${name}`);
    const rendered = page.render();
    const label = nodes(rendered).find((n) => n.selector === 'span.label.prefixed');
    assert.ok(label, 'the prefix has its own flex item outside the ellipsized name');
    assert.equal(text(label.children[0]), '团队 · ');
    assert.equal(text(label.children[1]), name);
    assert.ok(rendered.props['aria-label'].startsWith(`团队 · ${name}`));
    assert.ok(rendered.props.title.startsWith(`团队 · ${name}`));
    assert.equal(JSON.stringify(layout), before, 'restoring only derives a display name');
  }
});

test('a restored session receives the team prefix as soon as its Agent summary arrives', () => {
  const app = { wsId: 'w', ui: sanitizeUi({ contexts: { 'root:/repo': { tabs: [] } } }), agents: new Map() };
  const pane = sessionFactory(app)({ k: 'agent-session', id: 'lead@team', view: 'team' }, 'root:/repo');
  app.agents.set('lead', card(1, { title: 'argo' }));
  pane.onAgents(new Set(['lead']));
  assert.equal(pane.label(), '团队 · argo');
  assert.equal(pane.nameEl.title, '团队 · argo');
  assert.equal(pane.logoEl.children[0].props.icon, 'agents');
  assert.equal(app.agents.get('lead').title, 'argo');
});

test('split tab badges, tooltip and aria follow the named focused pane in either tree order', () => {
  const lead = card(1, { title: 'Lead' });
  const normal = card(0, { run: 'normal', title: '普通 Agent', leader: false });
  for (const leadFirst of [true, false]) {
    const page = tabPage(lead);
    const sibling = { ...page.pane, key: 'terminal:normal', id: 'normal', agent: normal,
      info: { cwd: '/repo', title: normal.title } };
    page.app.agents.set(normal.run, normal);
    page.sandbox.panes.set(sibling.key, sibling);
    const ordered = leadFirst ? [page.pane, sibling] : [sibling, page.pane];
    page.tab.tree = { d: 'h', a: { k: 'terminal', id: ordered[0].id }, b: { k: 'terminal', id: ordered[1].id } };
    for (const focused of [sibling, page.pane]) {
      page.tab.focus = focused.key;
      const rendered = page.render();
      assert.ok(rendered.props['aria-label'].startsWith(focused.agent.title));
      assert.ok(rendered.props.title.startsWith(focused.agent.title));
      if (focused === page.pane) {
        assertWorkers(rendered, 1);
        assert.equal(marker(rendered).props.title, leadBadge(lead).title);
        assert.ok(rendered.props['aria-label'].includes(leadBadge(lead).title));
        assert.ok(rendered.props.title.includes(leadBadge(lead).title));
      } else {
        assert.equal(marker(rendered), undefined);
        assert.doesNotMatch(rendered.props['aria-label'], /LD|Lead|运行中1个/);
        assert.doesNotMatch(rendered.props.title, /LD|Lead|运行中1个/);
      }
    }
    // A plain shell (and a missing focused card) never borrows its sibling's Lead badge.
    sibling.agent = null;
    sibling.info.title = 'shell';
    page.tab.focus = sibling.key;
    let rendered = page.render();
    assert.equal(marker(rendered), undefined);
    assert.match(rendered.props['aria-label'], /^shell/);
    assert.doesNotMatch(rendered.props.title, /LD|Lead/);
    sibling.agent = { run: 'missing' };
    sibling.card = () => null;
    rendered = page.render();
    assert.equal(marker(rendered), undefined);
    assert.doesNotMatch(rendered.props['aria-label'], /LD|Lead/);
    assert.doesNotMatch(rendered.props.title, /LD|Lead/);
  }
});

// Resolve the matching class-only rules of a plain tab fixture, including
// :not() argument specificity, source order and the flex shorthand. Read the
// actual stylesheet; no browser or preset style values are involved.
function tabCssCascade(selectors) {
  const css = fs.readFileSync(new URL('../../css/app.css', import.meta.url), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
  const values = new Map();
  for (const rule of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    for (const selector of rule[1].split(',').map((s) => s.trim()).filter((s) => selectors.includes(s))) {
      const specificity = (selector.match(/\.[\w-]+/g) || []).length;
      for (const declaration of rule[2].split(';')) {
        const colon = declaration.indexOf(':');
        if (colon < 0) continue;
        const name = declaration.slice(0, colon).trim(), value = declaration.slice(colon + 1).trim();
        const entries = name === 'flex'
          ? (value === 'none' ? ['0', '0', 'auto'] : value === '1' ? ['1', '1', '0%'] : value.split(/\s+/))
            .map((v, i) => [['flex-grow', 'flex-shrink', 'flex-basis'][i], v])
          : [[name, value]];
        for (const [property, v] of entries) {
          if (!values.has(property) || specificity >= values.get(property).specificity) values.set(property, { value: v, specificity });
        }
      }
    }
  }
  return Object.fromEntries([...values].map(([name, { value }]) => [name, value]));
}

test('tab and sidebar CSS keep their markers compact and titles readable', () => {
  const badge = tabCssCascade(['.tabs .tab .agent-lead', '.tab > :not(.close):not(.label)']);
  assert.equal(badge['flex-shrink'], '0');
  assert.equal(badge['min-width'], 'max-content');
  assert.equal(badge.display, 'inline-flex');
  assert.equal(badge['align-items'], 'center');
  assert.equal(badge['white-space'], 'nowrap');
  const leadCount = tabCssCascade(['.tabs .tab .agent-lead-count']);
  assert.equal(leadCount.display, 'inline-flex');
  assert.equal(leadCount['align-items'], 'center');
  assert.equal(leadCount['align-self'], 'stretch');
  assert.equal(leadCount['border-inline-start'], '1px solid var(--border)');
  assert.equal(leadCount['font-variant-numeric'], 'tabular-nums');
  const title = tabCssCascade(['.tab .label']);
  assert.equal(title['flex-grow'], '1');
  assert.equal(title['min-width'], '0');
  assert.equal(title.overflow, 'hidden');
  assert.equal(title['text-overflow'], 'ellipsis');
  const close = tabCssCascade(['.tab .close']);
  assert.equal(close['flex-shrink'], '0');
  assert.equal(close.width, '20px');
  const entry = tabCssCascade(['.t-row.agent-row .agent-team-entry']);
  assert.equal(entry['flex-shrink'], '0');
  assert.equal(entry['min-width'], '24px');
  assert.equal(entry['min-height'], '24px');
  assert.equal(entry.height, 'auto');
  assert.equal(entry['white-space'], 'nowrap');
  const count = tabCssCascade(['.t-row.agent-row .agent-team-count']);
  assert.notEqual(count.position, 'absolute', 'the count participates in inline layout');
  assert.match(count.font, /var\(--fs-xs\)/);
  assert.equal(count['white-space'], 'nowrap');
  assert.equal(tabCssCascade(['.t-row.agent-row'])['align-items'], 'center');
  const logo = tabCssCascade(['.logo', '.t-row.agent-row > .logo']);
  assert.equal(logo.width, '13px');
  assert.equal(logo.height, '13px');
  assert.equal(logo.display, 'block');
  assert.equal(logo['object-fit'], 'contain');
  assert.equal(logo['flex-shrink'], '0');
  assert.equal(logo['align-self'], 'center');
  const css = fs.readFileSync(new URL('../../css/app.css', import.meta.url), 'utf8');
  const start = css.indexOf('@container sidebar (max-width: 232px)');
  const narrow = css.slice(start, css.indexOf('/* ---------- agent status indicator', start));
  assert.ok(start >= 0);
  assert.match(narrow, /\.ws-card > \.t-row\.agent-row\s*\{\s*gap:\s*3px/);
  assert.doesNotMatch(narrow, /\.(?:logo|agent-team-entry|agent-model)[^{}]*\{[^}]*display:\s*none/);
});

test('Agent controls reflow at 200% text without badge collisions or narrow-sidebar overflow', () => {
  const entry = tabCssCascade(['.t-row.agent-row .agent-team-entry']);
  const glyph = tabCssCascade(['.t-row.agent-row .agent-team-entry > svg']);
  const count = tabCssCascade(['.t-row.agent-row .agent-team-count']);
  assert.equal(entry.display, 'inline-grid');
  assert.equal(entry['grid-template-columns'], '12px auto');
  assert.equal(entry['align-content'], 'center');
  assert.equal(entry['align-items'], 'center');
  assert.equal(count['align-self'], 'center', 'the number and SVG share the same vertical center');
  assert.notEqual(glyph.position, 'absolute');
  assert.notEqual(count.position, 'absolute');

  // SF Mono's tabular digits are 0.6em wide. At 200%, three digits are
  // 36px wide; inline layout puts them after, never on top of, the 12px icon.
  const digit = 20 * 0.6, digits = 3, gap = parseFloat(entry.gap), padding = parseFloat(entry.padding), border = parseFloat(entry.border);
  const glyphWidth = parseFloat(glyph.width), countWidth = digits * digit;
  const countLeft = border + padding + glyphWidth + gap;
  const entryWidth = Math.max(parseFloat(entry['min-width']), countLeft + countWidth + padding + border);
  assert.equal(countLeft - (border + padding + glyphWidth), 2);
  assert.ok(entryWidth >= countLeft + countWidth + padding + border);
  const entryHeight = Math.max(parseFloat(entry['min-height']), 2 * (padding + border) + Math.max(parseFloat(glyph.height), 20));
  assert.ok(entryHeight >= 24);

  // A 200px sidebar leaves 141.5px inside the Agent row after the actual
  // tree/card/row margins, borders and padding. Both text fields may yield;
  // the 54px three-digit badge, status, logo and four 4px gaps still fit.
  const rowContent = 141.5;
  const fixed = 10 + 13 + entryWidth + 4 * 4;
  assert.ok(rowContent - fixed >= 0, `fixed controls exceed the row: ${fixed}`);
  const model = tabCssCascade(['.t-row.agent-row .agent-model']);
  assert.equal(model['min-width'], '0');
  assert.equal(model['flex-shrink'], '1');
  assert.equal(model['flex-grow'], '2');
  assert.equal(model['flex-basis'], '0');
  assert.equal(model['text-align'], 'right');
  const title = tabCssCascade(['.t-row.agent-row .agent-title']);
  assert.equal(title['min-width'], '0');
  assert.equal(title['flex-grow'], '3');
  assert.equal(title['flex-basis'], '0');
  const nestedRemaining = 129.5 - (10 + 13 + entryWidth + 4 * 3);
  assert.ok(nestedRemaining * 3 / 5 >= 22, 'even the nested long name retains an ellipsis at 200%');
  assert.ok(nestedRemaining * 2 / 5 >= digit, 'the long model retains an ellipsis beside 99+');

  const lineHeight = (value, fontSize) => {
    value = value.trim();
    if (value.startsWith('max(')) return Math.max(...value.slice(4, -1).split(',').map((part) => lineHeight(part, fontSize)));
    return value.endsWith('px') ? parseFloat(value) : parseFloat(value) * fontSize;
  };
  const titleLine = lineHeight(title['line-height'], 22);
  const agentRow = tabCssCascade(['.t-row.agent-row']);
  assert.equal(agentRow.height, 'auto');
  assert.equal(agentRow['min-height'], '28px');
  assert.ok(titleLine >= 22);
  assert.equal(Math.max(28, Math.max(titleLine, entryHeight) + 4), 35.9, 'include button, 2px card padding and 2px borders');
  const modelLine = lineHeight(model.font.match(/var\(--fs-xs\)\/(.+)\s+var\(--font-mono\)/)[1], 20);
  assert.ok(modelLine >= 20);

  const disclosure = tabCssCascade(['.ws-agents-toggle']);
  assert.equal(disclosure.height, 'auto');
  assert.equal(disclosure['min-height'], '24px');
  assert.ok(lineHeight(disclosure['line-height'], 22) >= 22);
});

test('ordinary, hovered and selected sidebar rows keep the same field and badge geometry', () => {
  const rowRules = ['.t-row', '.t-row.agent-row'];
  const entryRule = '.t-row.agent-row .agent-team-entry';
  const geometry = ['height', 'min-height', 'display', 'gap', 'padding', 'padding-block', 'align-items', 'grid-template-columns'];
  const baseRow = tabCssCascade(rowRules), baseEntry = tabCssCascade([entryRule]);
  for (const suffix of [':hover', '[aria-selected="true"]', '[aria-selected="true"]:hover']) {
    const row = tabCssCascade([...rowRules, '.t-row.agent-row' + suffix]);
    for (const key of geometry) assert.equal(row[key], baseRow[key], `${suffix}: row ${key}`);
    const entry = tabCssCascade([entryRule, entryRule + ':hover', entryRule + ':focus-visible']);
    for (const key of geometry) assert.equal(entry[key], baseEntry[key], `${suffix}: badge ${key}`);
    for (const part of ['field', 'sep', 'topic', 'tag']) {
      const selector = '.t-row.agent-row .agent-title-' + part;
      const base = tabCssCascade([selector]);
      const styled = tabCssCascade([selector, `.t-row.agent-row${suffix} .agent-title-${part}`]);
      for (const key of ['flex-grow', 'flex-shrink', 'min-width', 'max-width', 'overflow']) {
        assert.equal(styled[key], base[key], `${suffix}: ${part} ${key}`);
      }
    }
  }
});
